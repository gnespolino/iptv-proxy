package xtream

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

// VODServer serves movies and episodes: a passthrough here, the disk cache in package vod.
type VODServer interface {
	ServeMovie(w http.ResponseWriter, r *http.Request, s catalog.Stream, c live.ClientInfo)
	ServeEpisode(w http.ResponseWriter, r *http.Request, e catalog.Episode, series catalog.Series, c live.ClientInfo)
}

// EPG provides the guide: a passthrough here, the local guide in package epg (*epg.Refresher).
type EPG interface {
	WriteXMLTV(ctx context.Context, w io.Writer, listIDs []catalog.ListID) error
	ShortEPG(ctx context.Context, s catalog.Stream, limit int) (json.RawMessage, error)
	SimpleDataTable(ctx context.Context, s catalog.Stream) (json.RawMessage, error)
}

// InfoSource provides series/movie details with our IDs; satisfied by *catalogsync.Syncer.
type InfoSource interface {
	SeriesInfo(ctx context.Context, seriesID int64) ([]catalog.Episode, json.RawMessage, error)
	VODInfo(ctx context.Context, streamID int64) (json.RawMessage, error)
}

// Deps are the components the Xtream handler needs.
type Deps struct {
	Store    *store.Store
	Live     *live.Engine
	VOD      VODServer
	Sync     InfoSource
	EPG      EPG
	Upstream func(l catalog.List) *upstream.Client
	Arbiter  *slots.Arbiter
	Logger   *slog.Logger
	Now      func() time.Time
}

type handler struct {
	d       Deps
	log     *slog.Logger
	limiter *failLimiter
	loc     *time.Location
}

// NewHandler returns the client-facing Xtream Codes emulation.
func NewHandler(d Deps) http.Handler {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	loc, err := time.LoadLocation("Europe/Rome")
	if err != nil {
		loc = time.FixedZone("CET", 3600)
	}
	h := &handler{d: d, log: d.Logger, limiter: newFailLimiter(10, time.Minute, d.Now), loc: loc}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /player_api.php", h.playerAPI)
	mux.HandleFunc("GET /get.php", h.getM3U)
	mux.HandleFunc("GET /playlist/{u}/{file}", h.playlistM3U)
	mux.HandleFunc("GET /xmltv.php", h.xmltv)
	mux.HandleFunc("GET /live/{u}/{p}/{file}", h.liveStream)
	mux.HandleFunc("GET /{u}/{p}/{file}", h.liveStream)
	mux.HandleFunc("GET /movie/{u}/{p}/{file}", h.movieStream)
	mux.HandleFunc("GET /series/{u}/{p}/{file}", h.seriesStream)
	return mux
}

// ---------- auth ----------

var errAuth = errors.New("invalid credentials")

// profile authenticates user/pass, applying the per-IP failure limit.
// It returns (profile, status): status 0 on success, 429 when rate limited, 401 on bad credentials.
func (h *handler) profile(r *http.Request, user, pass string) (catalog.Profile, int) {
	ip := clientIP(r)
	if h.limiter.blocked(ip) {
		return catalog.Profile{}, http.StatusTooManyRequests
	}
	if user == "" || pass == "" {
		h.limiter.fail(ip)
		return catalog.Profile{}, http.StatusUnauthorized
	}
	p, err := h.d.Store.ProfileByCredentials(r.Context(), user, pass)
	if err != nil || !p.Enabled {
		h.limiter.fail(ip)
		return catalog.Profile{}, http.StatusUnauthorized
	}
	return p, 0
}

func (h *handler) client(r *http.Request, p catalog.Profile) live.ClientInfo {
	return live.ClientInfo{
		ProfileID: p.ID,
		Name:      p.Name,
		Addr:      clientIP(r),
		Capable4K: live.ParseCapable4K(r),
	}
}

// clientIP returns the remote IP; X-Forwarded-For is trusted only from loopback.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first, _, _ := strings.Cut(xff, ",")
			if f := strings.TrimSpace(first); f != "" {
				return f
			}
		}
	}
	return host
}

type failLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	now    func() time.Time
	hits   map[string][]time.Time
}

func newFailLimiter(max int, window time.Duration, now func() time.Time) *failLimiter {
	return &failLimiter{max: max, window: window, now: now, hits: make(map[string][]time.Time)}
}

func (l *failLimiter) prune(ip string) []time.Time {
	cut := l.now().Add(-l.window)
	hs := l.hits[ip]
	i := 0
	for i < len(hs) && hs[i].Before(cut) {
		i++
	}
	hs = hs[i:]
	if len(hs) == 0 {
		delete(l.hits, ip)
	} else {
		l.hits[ip] = hs
	}
	return hs
}

func (l *failLimiter) blocked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.prune(ip)) >= l.max
}

func (l *failLimiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hits[ip] = append(l.prune(ip), l.now())
}

// ---------- helpers ----------

func inLists(id catalog.ListID, ids []catalog.ListID) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// compressed wraps w with gzip when the client accepts it. The returned close must be called.
func compressed(w http.ResponseWriter, r *http.Request) (io.Writer, func()) {
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		return w, func() {}
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Add("Vary", "Accept-Encoding")
	gz := gzip.NewWriter(w)
	return gz, func() { _ = gz.Close() }
}

func writeJSON(w http.ResponseWriter, r *http.Request, v any) {
	w.Header().Set("Content-Type", "application/json")
	out, done := compressed(w, r)
	defer done()
	_ = json.NewEncoder(out).Encode(v)
}

// requestHost returns host and port as the client used them (for server_info and URLs).
func requestHost(r *http.Request) (host, port string) {
	h := r.Host
	if hh, pp, err := net.SplitHostPort(h); err == nil {
		return hh, pp
	}
	return h, "80"
}

func baseURL(r *http.Request) string { return "http://" + r.Host }
