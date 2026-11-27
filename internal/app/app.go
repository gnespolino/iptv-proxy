// Package app wires every component together and runs the HTTP listeners (stream, admin, metrics).
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/config"
	"github.com/gnespolino/iptv-proxy/internal/dedup"
	"github.com/gnespolino/iptv-proxy/internal/epg"
	"github.com/gnespolino/iptv-proxy/internal/health"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/player"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
	catalogsync "github.com/gnespolino/iptv-proxy/internal/sync"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
	"github.com/gnespolino/iptv-proxy/internal/vod"
	"github.com/gnespolino/iptv-proxy/internal/xtream"
)

const shutdownTimeout = 10 * time.Second

// Components are the wired parts of the service.
type Components struct {
	Config          config.Config
	Logger          *slog.Logger
	Store           *store.Store
	Arbiter         *slots.Arbiter
	Live            *live.Engine
	VOD             xtream.VODServer
	VODCache        *vod.Cache
	Sync            *catalogsync.Syncer
	Dedup           *dedup.Rebuilder
	EPG             xtream.EPG
	EPGRefresher    *epg.Refresher
	Health          *health.Recorder
	MetricsRegistry *prometheus.Registry
	Upstream        func(l catalog.List) *upstream.Client
	Player          http.Handler
}

// vodFirst frees the client's own live sessions before serving a film or an episode: with a single upstream
// connection, a channel left lingering by the same TV would otherwise make the film wait for the linger.
type vodFirst struct {
	live *live.Engine
	next xtream.VODServer
}

// releaseGrace mirrors the arbiter's default ReleaseGrace: a freed slot is usable only after it.
const releaseGrace = 550 * time.Millisecond

func (v vodFirst) release(c live.ClientInfo, list catalog.ListID) {
	if v.live.ReleaseFor(c, list) > 0 {
		time.Sleep(releaseGrace)
	}
}

func (v vodFirst) ServeMovie(w http.ResponseWriter, r *http.Request, s catalog.Stream, c live.ClientInfo) {
	v.release(c, s.ListID)
	v.next.ServeMovie(w, r, s, c)
}

func (v vodFirst) ServeEpisode(w http.ResponseWriter, r *http.Request, e catalog.Episode, ser catalog.Series, c live.ClientInfo) {
	v.release(c, ser.ListID)
	v.next.ServeEpisode(w, r, e, ser, c)
}

// clients caches one upstream client per list configuration, so HTTP connections are reused.
type clients struct {
	mu sync.Mutex
	m  map[string]*upstream.Client
	lg *slog.Logger
}

func (c *clients) get(l catalog.List) *upstream.Client {
	key := fmt.Sprintf("%d|%s|%s|%s|%s|%s|%s|%d",
		l.ID, l.Kind, l.BaseURL, l.Username, l.Password, l.PlaylistURL, l.EPGURL, l.MaxConns)
	c.mu.Lock()
	defer c.mu.Unlock()
	if cl, ok := c.m[key]; ok {
		return cl
	}
	cl := upstream.New(l, upstream.Options{Logger: c.lg})
	c.m[key] = cl
	return cl
}

type liveOpener struct {
	st *store.Store
	up func(l catalog.List) *upstream.Client
}

type liveSourceResolver struct {
	st *store.Store
}

func (r liveSourceResolver) Sources(ctx context.Context, primary catalog.Stream, capable4K bool) []catalog.Stream {
	ds, err := r.st.GetDedupSettings(ctx)
	if err != nil || !ds.Enabled {
		return []catalog.Stream{primary}
	}
	grp, err := r.st.GroupForStream(ctx, primary.ID)
	if err != nil || grp == nil || len(grp.Members) == 0 {
		return []catalog.Stream{primary}
	}
	lists, err := r.st.Lists(ctx)
	if err != nil {
		return []catalog.Stream{primary}
	}
	enabledList := make(map[catalog.ListID]bool, len(lists))
	for _, l := range lists {
		if l.Enabled {
			enabledList[l.ID] = true
		}
	}
	activeByID := make(map[int64]catalog.Stream, len(grp.Members))
	for _, m := range grp.Members {
		st, err := r.st.GetStream(ctx, m.StreamID)
		if err != nil || st.RemovedAt != nil || st.Kind != catalog.KindLive || !enabledList[st.ListID] {
			continue
		}
		activeByID[st.ID] = st
	}
	return dedup.OrderCandidates(primary, grp, activeByID, ds, capable4K)
}

func (o liveOpener) Open(ctx context.Context, s catalog.Stream) (io.ReadCloser, error) {
	l, err := o.st.GetList(ctx, s.ListID)
	if err != nil {
		return nil, err
	}
	var resp upstream.StreamResponse
	if s.SourceURL != "" {
		resp, err = o.up(l).OpenURL(ctx, s.SourceURL, "")
	} else {
		resp, err = o.up(l).OpenStream(ctx, catalog.KindLive, s.UpstreamID, "ts", "")
	}
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

type vodOpener struct {
	st      *store.Store
	up      func(l catalog.List) *upstream.Client
	onBytes func(int64)
}

func (o vodOpener) Open(ctx context.Context, it vod.Item, rangeHeader string) (upstream.StreamResponse, error) {
	l, err := o.st.GetList(ctx, it.ListID)
	if err != nil {
		return upstream.StreamResponse{}, err
	}
	var resp upstream.StreamResponse
	if it.SourceURL != "" {
		resp, err = o.up(l).OpenURL(ctx, it.SourceURL, rangeHeader)
	} else {
		resp, err = o.up(l).OpenStream(ctx, it.Kind, it.UpstreamID, it.Ext, rangeHeader)
	}
	if err != nil {
		return upstream.StreamResponse{}, err
	}
	if o.onBytes != nil && resp.Body != nil {
		resp.Body = &countingReadCloser{ReadCloser: resp.Body, onBytes: o.onBytes}
	}
	return resp, nil
}

type countingReadCloser struct {
	io.ReadCloser
	onBytes func(int64)
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if n > 0 {
		c.onBytes(int64(n))
	}
	return n, err
}

type vodMetricsServer struct {
	inner xtream.VODServer
	cache *vod.Cache
	rec   *health.Recorder
}

func (v vodMetricsServer) ServeMovie(w http.ResponseWriter, r *http.Request, st catalog.Stream, c live.ClientInfo) {
	v.recordHitIfComplete(vod.MovieItem(st).Key)
	v.inner.ServeMovie(w, r, st, c)
}

func (v vodMetricsServer) ServeEpisode(w http.ResponseWriter, r *http.Request, e catalog.Episode, se catalog.Series, c live.ClientInfo) {
	v.recordHitIfComplete(vod.EpisodeItem(e, se).Key)
	v.inner.ServeEpisode(w, r, e, se, c)
}

func (v vodMetricsServer) recordHitIfComplete(key string) {
	if v.rec == nil || v.cache == nil {
		return
	}
	for _, e := range v.cache.Entries() {
		if e.Item.Key == key && e.Complete {
			v.rec.RecordVODHit()
			return
		}
	}
}

// Build creates every component without starting listeners or background loops.
func Build(ctx context.Context, cfg config.Config, lg *slog.Logger) (*Components, error) {
	if lg == nil {
		lg = slog.New(slog.DiscardHandler)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o755); err != nil {
		return nil, fmt.Errorf("data dir: %w", err)
	}
	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	if err := catalogsync.Bootstrap(ctx, st, cfg.BootstrapListURL, cfg.BootstrapProfiles); err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("bootstrap: %w", err)
	}
	arb := slots.New(slots.Options{})
	lists, err := st.Lists(ctx)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	for _, l := range lists {
		// Conservative until the first sync reads max_connections from the account.
		arb.SetCapacity(l.ID, max(l.MaxConns, 1))
	}
	cl := &clients{m: map[string]*upstream.Client{}, lg: lg.With("component", "upstream")}
	up := cl.get

	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	rec := health.NewRecorder(st, reg, nil)

	rebuilder := dedup.NewRebuilder(st, lg.With("component", "dedup"))

	eng := live.New(live.Options{
		Arbiter:  arb,
		Opener:   liveOpener{st: st, up: up},
		Resolver: liveSourceResolver{st: st},
		DelayFunc: func(id int64) time.Duration {
			cs, err := st.ChannelSettings(context.Background(), id)
			if err != nil || cs.Delay == nil {
				return 0
			}
			return *cs.Delay
		},
		DefaultDelay: cfg.LiveDelay,
		Buffer:       cfg.LiveBuffer,
		Linger:       cfg.LiveLinger,
		Observer:     rec,
		Logger:       lg.With("component", "live"),
	})
	vodDir := cfg.VODCacheDir
	if vodDir == "" {
		vodDir = filepath.Join(cfg.DataDir, "vod")
	}
	vodCache, err := vod.New(ctx, vod.Options{
		Dir:           vodDir,
		MaxBytes:      int64(cfg.VODCacheMaxGB) << 30,
		Store:         st,
		Arbiter:       arb,
		Opener:        vodOpener{st: st, up: up, onBytes: rec.RecordVODUpstreamBytes},
		Logger:        lg.With("component", "vod"),
		CompleteAfter: cfg.VODCompleteAfter,
	})
	if err != nil {
		_ = eng.Close()
		_ = st.Close()
		return nil, fmt.Errorf("vod cache: %w", err)
	}
	syncer := catalogsync.New(catalogsync.Options{
		Store:    st,
		Arbiter:  arb,
		Factory:  func(l catalog.List) catalogsync.Upstream { return up(l) },
		Interval: cfg.SyncInterval,
		Logger:   lg.With("component", "sync"),
	})
	epgRefresher := epg.New(epg.Options{
		Store:    st,
		Sources:  func(l catalog.List) epg.Source { return up(l) },
		Interval: cfg.EPGInterval,
		Logger:   lg.With("component", "epg"),
	})
	rec.AttachSources(health.Sources{
		Live:    eng,
		Arbiter: arb,
		VOD:     vodCache,
		Sync:    syncer,
		EPG:     epgRefresher,
	})
	vodSrv := vodFirst{live: eng, next: vodMetricsServer{inner: vod.NewServer(vodCache), cache: vodCache, rec: rec}}
	playerHandler := player.NewHandler(player.Deps{
		Store:     st,
		Live:      eng,
		VOD:       vodSrv,
		Sync:      syncer,
		EPG:       epgRefresher,
		Arbiter:   arb,
		Logger:    lg.With("component", "player"),
		PublicURL: cfg.PublicURL,
	})
	return &Components{
		Config:          cfg,
		Logger:          lg,
		Store:           st,
		Arbiter:         arb,
		Live:            eng,
		VOD:             vodSrv,
		VODCache:        vodCache,
		Sync:            syncer,
		Dedup:           rebuilder,
		EPG:             epgRefresher,
		EPGRefresher:    epgRefresher,
		Health:          rec,
		MetricsRegistry: reg,
		Upstream:        up,
		Player:          playerHandler,
	}, nil
}

// StreamHandler is the client-facing handler (Xtream API + streams + /watch + /api/client/v1/* + /healthz).
func (c *Components) StreamHandler() http.Handler {
	xt := xtream.NewHandler(xtream.Deps{
		Store: c.Store, Live: c.Live, VOD: c.VOD, Sync: c.Sync, EPG: c.EPG,
		Upstream: c.Upstream, Arbiter: c.Arbiter, Logger: c.Logger.With("component", "xtream"),
	})
	if c.Player == nil {
		return xt
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if player.MatchPath(r.URL.Path) {
			c.Player.ServeHTTP(w, r)
			return
		}
		xt.ServeHTTP(w, r)
	})
}

// MetricsHandler serves Prometheus metrics on /metrics without authentication.
// It must only be bound to the dedicated metrics listener (never published on the host).
func (c *Components) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(c.MetricsRegistry, promhttp.HandlerOpts{}))
	return mux
}

// Close releases the components.
func (c *Components) Close() error {
	return errors.Join(c.Live.Close(), c.VODCache.Close(), c.Store.Close())
}

func healthMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	return mux
}

// Run builds everything, serves all three listeners (stream, admin, metrics) and blocks until ctx is cancelled.
// adminHandler may be nil (the admin listener then only answers /healthz).
func Run(ctx context.Context, cfg config.Config, lg *slog.Logger, adminHandler func(*Components) http.Handler) error {
	if lg == nil {
		lg = slog.Default()
	}
	c, err := Build(ctx, cfg, lg)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()

	streamLn, err := net.Listen("tcp", cfg.StreamAddr)
	if err != nil {
		return fmt.Errorf("listen stream %s: %w", cfg.StreamAddr, err)
	}
	adminLn, err := net.Listen("tcp", cfg.AdminAddr)
	if err != nil {
		_ = streamLn.Close()
		return fmt.Errorf("listen admin %s: %w", cfg.AdminAddr, err)
	}
	metricsLn, err := net.Listen("tcp", cfg.MetricsAddr)
	if err != nil {
		_ = adminLn.Close()
		_ = streamLn.Close()
		return fmt.Errorf("listen metrics %s: %w", cfg.MetricsAddr, err)
	}
	var admin http.Handler = healthMux()
	if adminHandler != nil {
		admin = adminHandler(c)
	}
	streamSrv := &http.Server{Handler: c.StreamHandler(), ReadHeaderTimeout: 10 * time.Second}
	adminSrv := &http.Server{Handler: admin, ReadHeaderTimeout: 10 * time.Second}
	metricsSrv := &http.Server{Handler: c.MetricsHandler(), ReadHeaderTimeout: 10 * time.Second}

	bg, stopBG := context.WithCancel(ctx)
	defer stopBG()
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		if err := c.Sync.Run(bg); err != nil && !errors.Is(err, context.Canceled) {
			lg.Error("syncer stopped", "err", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := c.EPGRefresher.Run(bg); err != nil && !errors.Is(err, context.Canceled) {
			lg.Error("epg refresher stopped", "err", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := c.Health.Run(bg); err != nil && !errors.Is(err, context.Canceled) {
			lg.Error("health recorder stopped", "err", err)
		}
	}()

	errCh := make(chan error, 3)
	for _, s := range []struct {
		name string
		srv  *http.Server
		ln   net.Listener
	}{{"stream", streamSrv, streamLn}, {"admin", adminSrv, adminLn}, {"metrics", metricsSrv, metricsLn}} {
		go func() {
			if err := s.srv.Serve(s.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("%s server: %w", s.name, err)
			}
		}()
	}
	lg.Info("servers started",
		"stream_addr", streamLn.Addr().String(),
		"admin_addr", adminLn.Addr().String(),
		"metrics_addr", metricsLn.Addr().String(),
	)

	var serveErr error
	select {
	case <-ctx.Done():
		lg.Info("shutdown signal received")
	case serveErr = <-errCh:
		lg.Error("server error, shutting down", "err", serveErr)
	}
	stopBG()
	// Live streams never end on their own: stop the engine and VOD cache first so their handlers return.
	_ = c.Live.Close()
	_ = c.VODCache.Close()
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	shutdownErr := errors.Join(streamSrv.Shutdown(sctx), adminSrv.Shutdown(sctx), metricsSrv.Shutdown(sctx))
	wg.Wait()
	lg.Info("shutdown complete")
	return errors.Join(serveErr, shutdownErr)
}
