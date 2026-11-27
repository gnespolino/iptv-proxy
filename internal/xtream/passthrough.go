package xtream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

// ---------- VOD passthrough ----------

type passVOD struct {
	arb   *slots.Arbiter
	up    func(l catalog.List) *upstream.Client
	st    *store.Store
	evict func(h slots.Holder, c live.ClientInfo) bool
	log   *slog.Logger
}

// NewPassthroughVOD serves movies and episodes straight from the provider, one upstream connection per
// request taken from the arbiter. evict may be nil; with the live engine it is (*live.Engine).Evictable,
// so that starting a film frees the client's own lingering live session.
func NewPassthroughVOD(a *slots.Arbiter, up func(l catalog.List) *upstream.Client, st *store.Store,
	evict func(h slots.Holder, c live.ClientInfo) bool, lg *slog.Logger) VODServer {
	if lg == nil {
		lg = slog.New(slog.DiscardHandler)
	}
	return &passVOD{arb: a, up: up, st: st, evict: evict, log: lg}
}

func (p *passVOD) ServeMovie(w http.ResponseWriter, r *http.Request, s catalog.Stream, c live.ClientInfo) {
	p.serve(w, r, s.ListID, catalog.KindMovie, s.UpstreamID, s.ContainerExt, s.SourceURL, "vod:m:"+idStr(s.ID), s.Name, c)
}

func (p *passVOD) ServeEpisode(w http.ResponseWriter, r *http.Request, e catalog.Episode, ser catalog.Series, c live.ClientInfo) {
	name := fmt.Sprintf("%s S%02dE%02d", ser.Name, e.Season, e.Number)
	p.serve(w, r, ser.ListID, catalog.KindSeries, e.UpstreamID, e.ContainerExt, "", "vod:e:"+idStr(e.ID), name, c)
}

type flushWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func (fw flushWriter) Write(b []byte) (int, error) {
	n, err := fw.w.Write(b)
	if fw.f != nil {
		fw.f.Flush()
	}
	return n, err
}

func (p *passVOD) serve(w http.ResponseWriter, r *http.Request, listID catalog.ListID, kind catalog.Kind,
	upstreamID, ext, sourceURL, key, name string, c live.ClientInfo) {
	ctx := r.Context()
	l, err := p.st.GetList(ctx, listID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	label := c.Name
	if c.Addr != "" {
		label += " (" + c.Addr + ")"
	}
	req := slots.Request{ListID: listID, Holder: slots.Holder{Purpose: "vod", Key: key, Client: label, Priority: slots.Interactive}}
	if p.evict != nil {
		req.Evict = func(h slots.Holder) bool { return p.evict(h, c) }
	}
	lease, err := p.arb.Acquire(ctx, req)
	if err != nil {
		if errors.Is(err, slots.ErrBusy) {
			var be *slots.BusyError
			holder := "un altro dispositivo"
			if errors.As(err, &be) && len(be.Holders) > 0 && be.Holders[0].Client != "" {
				holder = be.Holders[0].Client
			}
			w.Header().Set("Retry-After", "10")
			http.Error(w, "Connessione occupata da "+holder, http.StatusServiceUnavailable)
		}
		return
	}
	defer lease.Release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-lease.Preempted():
			cancel()
		case <-ctx.Done():
		}
	}()

	head := r.Method == http.MethodHead
	rng := r.Header.Get("Range")
	probe := head && rng == ""
	if probe {
		rng = "bytes=0-0" // learn the size without downloading the file
	}
	var resp upstream.StreamResponse
	if sourceURL != "" {
		resp, err = p.up(l).OpenURL(ctx, sourceURL, rng)
	} else {
		resp, err = p.up(l).OpenStream(ctx, kind, upstreamID, ext, rng)
	}
	if err != nil {
		var se *upstream.StatusError
		if errors.As(err, &se) && se.Code >= 400 && se.Code < 500 {
			http.Error(w, http.StatusText(se.Code), se.Code)
			return
		}
		if ctx.Err() == nil {
			p.log.Warn("vod upstream", "item", key, "err", err)
			http.Error(w, "upstream error", http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()

	hd := w.Header()
	if resp.ContentType != "" {
		hd.Set("Content-Type", resp.ContentType)
	}
	hd.Set("Accept-Ranges", "bytes")
	status := resp.StatusCode
	switch {
	case probe:
		// Turn the 1-byte probe back into a plain HEAD answer with the full length.
		status = http.StatusOK
		if total := totalFromContentRange(resp.ContentRange); total >= 0 {
			hd.Set("Content-Length", strconv.FormatInt(total, 10))
		} else if resp.ContentLength >= 0 {
			hd.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
		}
	default:
		if resp.ContentRange != "" {
			hd.Set("Content-Range", resp.ContentRange)
		}
		if resp.ContentLength >= 0 {
			hd.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
		}
	}
	w.WriteHeader(status)
	if head {
		return
	}
	p.log.Info("vod start", "item", key, "name", name, "client", c.Name, "range", rng)
	f, _ := w.(http.Flusher)
	buf := make([]byte, 256<<10)
	n, err := io.CopyBuffer(flushWriter{w: w, f: f}, resp.Body, buf)
	p.log.Info("vod stop", "item", key, "client", c.Name, "bytes", n, "err", err)
}

// totalFromContentRange parses "bytes 0-0/12345"; -1 if unknown.
func totalFromContentRange(cr string) int64 {
	_, total, ok := strings.Cut(cr, "/")
	if !ok || total == "*" {
		return -1
	}
	n, err := strconv.ParseInt(strings.TrimSpace(total), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// ---------- EPG passthrough ----------

const (
	xmltvTTL    = 6 * time.Hour
	shortEPGTTL = 10 * time.Minute
)

type passEPG struct {
	up    func(l catalog.List) *upstream.Client
	st    *store.Store
	dir   string
	log   *slog.Logger
	now   func() time.Time
	fetch sync.Map // list ID -> *sync.Mutex (one download at a time per list)

	mu    sync.Mutex
	cache map[string]cachedEPG
}

type cachedEPG struct {
	at  time.Time
	raw json.RawMessage
}

// NewPassthroughEPG serves the provider's guide: XMLTV of the first list of the profile, cached on disk in
// cacheDir for 6 hours (served stale when the provider rate-limits), short EPG cached in memory for 10 minutes.
func NewPassthroughEPG(up func(l catalog.List) *upstream.Client, st *store.Store, cacheDir string, lg *slog.Logger) EPG {
	if lg == nil {
		lg = slog.New(slog.DiscardHandler)
	}
	return &passEPG{up: up, st: st, dir: cacheDir, log: lg, now: time.Now, cache: map[string]cachedEPG{}}
}

func (e *passEPG) WriteXMLTV(ctx context.Context, w io.Writer, listIDs []catalog.ListID) error {
	if len(listIDs) == 0 {
		_, err := io.WriteString(w, emptyXMLTV)
		return err
	}
	path, err := e.ensureXMLTV(ctx, listIDs[0])
	if err != nil || path == "" {
		if err != nil && !errors.Is(err, upstream.ErrNotSupported) {
			e.log.Warn("xmltv passthrough", "list", listIDs[0], "err", err)
		}
		_, werr := io.WriteString(w, emptyXMLTV)
		return werr
	}
	f, err := os.Open(path)
	if err != nil {
		_, werr := io.WriteString(w, emptyXMLTV)
		return werr
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// ensureXMLTV returns the path of a cached XMLTV file for the list, refreshing it when older than xmltvTTL.
// On a failed refresh the stale file is kept; "" means there is nothing to serve.
func (e *passEPG) ensureXMLTV(ctx context.Context, id catalog.ListID) (string, error) {
	path := filepath.Join(e.dir, strconv.FormatInt(int64(id), 10)+".xml")
	mu, _ := e.fetch.LoadOrStore(id, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	defer m.Unlock()
	fi, statErr := os.Stat(path)
	if statErr == nil && e.now().Sub(fi.ModTime()) < xmltvTTL {
		return path, nil
	}
	stale := ""
	if statErr == nil {
		stale = path
	}
	l, err := e.st.GetList(ctx, id)
	if err != nil {
		return stale, err
	}
	rc, err := e.up(l).XMLTV(ctx)
	if err != nil {
		return stale, err
	}
	defer rc.Close()
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		return stale, err
	}
	tmp, err := os.CreateTemp(e.dir, ".xmltv-*")
	if err != nil {
		return stale, err
	}
	n, err := io.Copy(tmp, rc)
	cerr := tmp.Close()
	if err == nil {
		err = cerr
	}
	if err != nil || n == 0 {
		_ = os.Remove(tmp.Name())
		if err == nil {
			err = errors.New("empty xmltv")
		}
		return stale, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return stale, err
	}
	e.log.Info("xmltv refreshed", "list", id, "bytes", n)
	return path, nil
}

func (e *passEPG) short(ctx context.Context, s catalog.Stream, limit int, kind string) (json.RawMessage, error) {
	key := fmt.Sprintf("%s:%d:%d", kind, s.ID, limit)
	e.mu.Lock()
	if c, ok := e.cache[key]; ok && e.now().Sub(c.at) < shortEPGTTL {
		e.mu.Unlock()
		return c.raw, nil
	}
	e.mu.Unlock()
	l, err := e.st.GetList(ctx, s.ListID)
	if err != nil {
		return nil, err
	}
	raw, err := e.up(l).ShortEPG(ctx, s.UpstreamID, limit)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	if len(e.cache) > 5000 {
		e.cache = map[string]cachedEPG{}
	}
	e.cache[key] = cachedEPG{at: e.now(), raw: raw}
	e.mu.Unlock()
	return raw, nil
}

func (e *passEPG) ShortEPG(ctx context.Context, s catalog.Stream, limit int) (json.RawMessage, error) {
	return e.short(ctx, s, limit, "short")
}

// SimpleDataTable uses get_short_epg with a large limit: the upstream client has no full-table call.
func (e *passEPG) SimpleDataTable(ctx context.Context, s catalog.Stream) (json.RawMessage, error) {
	return e.short(ctx, s, 200, "table")
}
