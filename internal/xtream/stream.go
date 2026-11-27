package xtream

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/dedup"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

// authPath authenticates a stream request from its path; on failure it writes the response.
func (h *handler) authPath(w http.ResponseWriter, r *http.Request) (scope, bool) {
	p, st := h.profile(r, r.PathValue("u"), r.PathValue("p"))
	if st != 0 {
		http.Error(w, http.StatusText(st), st)
		return scope{}, false
	}
	sc, err := h.scope(r.Context(), p)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return scope{}, false
	}
	return sc, true
}

func splitFile(file string) (id int64, ext string) {
	base, ext, _ := strings.Cut(file, ".")
	return parseID(base), ext
}

// busy writes the 503 answer for an occupied upstream connection.
func (h *handler) busy(w http.ResponseWriter, err error, what string) {
	var be *slots.BusyError
	holder := "un altro dispositivo"
	if errors.As(err, &be) && len(be.Holders) > 0 && be.Holders[0].Client != "" {
		holder = be.Holders[0].Client
	}
	h.log.Info("upstream busy", "what", what, "holder", holder)
	w.Header().Set("Retry-After", "10")
	http.Error(w, "Connessione occupata da "+holder, http.StatusServiceUnavailable)
}

func (h *handler) liveStream(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authPath(w, r)
	if !ok {
		return
	}
	id, ext := splitFile(r.PathValue("file"))
	if ext != "" && ext != "ts" {
		http.NotFound(w, r) // only MPEG-TS output (no HLS)
		return
	}
	s, err := h.d.Store.GetStream(r.Context(), id)
	if err != nil || s.Kind != catalog.KindLive || !sc.visibleStream(s) {
		http.NotFound(w, r)
		return
	}
	s = dedup.CanonicalLive(r.Context(), h.d.Store, s, sc.visibleStream)
	c := h.client(r, sc.p)
	sub, err := h.d.Live.Subscribe(r.Context(), s, c)
	if err != nil {
		if errors.Is(err, slots.ErrBusy) {
			h.busy(w, err, fmt.Sprintf("live %d %s", s.ID, s.Name))
			return
		}
		if r.Context().Err() == nil {
			h.log.Warn("live subscribe", "stream", s.ID, "err", err)
			http.Error(w, "stream unavailable", http.StatusBadGateway)
		}
		return
	}
	defer sub.Close()
	h.log.Info("live start", "stream", s.ID, "name", s.Name, "client", c.Name, "addr", c.Addr)
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	n, err := sub.WriteTo(r.Context(), w)
	h.log.Info("live stop", "stream", s.ID, "client", c.Name, "bytes", n, "err", err)
}

func (h *handler) movieStream(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authPath(w, r)
	if !ok {
		return
	}
	id, _ := splitFile(r.PathValue("file"))
	s, err := h.d.Store.GetStream(r.Context(), id)
	if err != nil || s.Kind != catalog.KindMovie || !sc.visibleStream(s) {
		http.NotFound(w, r)
		return
	}
	h.d.VOD.ServeMovie(w, r, s, h.client(r, sc.p))
}

func (h *handler) seriesStream(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authPath(w, r)
	if !ok {
		return
	}
	id, _ := splitFile(r.PathValue("file"))
	e, ser, err := h.d.Store.GetEpisode(r.Context(), id)
	if err != nil || !sc.visibleSeries(ser) {
		http.NotFound(w, r)
		return
	}
	h.d.VOD.ServeEpisode(w, r, e, ser, h.client(r, sc.p))
}

// ---------- M3U and XMLTV ----------

func m3uEscape(s string) string {
	return strings.NewReplacer(`"`, "'", "\n", " ", "\r", " ").Replace(s)
}

func (h *handler) getM3U(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	h.writeM3U(w, r, q.Get("username"), q.Get("password"))
}

// playlistM3U serves the same playlist at a URL players accept as a plain file:
// /playlist/<user>/<password>.m3u (or .m3u8), with the optional ?kinds=live,movie,series.
func (h *handler) playlistM3U(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	pass, ok := strings.CutSuffix(file, ".m3u8")
	if !ok {
		if pass, ok = strings.CutSuffix(file, ".m3u"); !ok {
			http.NotFound(w, r)
			return
		}
	}
	h.writeM3U(w, r, r.PathValue("u"), pass)
}

func (h *handler) writeM3U(w http.ResponseWriter, r *http.Request, user, pass string) {
	q := r.URL.Query()
	p, st := h.profile(r, user, pass)
	if st != 0 {
		http.Error(w, http.StatusText(st), st)
		return
	}
	ctx := r.Context()
	sc, err := h.scope(ctx, p)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	kinds := map[string]bool{"live": true, "movie": true, "series": true}
	if k := q.Get("kinds"); k != "" {
		kinds = map[string]bool{}
		for _, x := range strings.Split(k, ",") {
			kinds[strings.TrimSpace(x)] = true
		}
	}
	w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="playlist.m3u"`)
	out, done := compressed(w, r)
	defer done()
	bw := bufio.NewWriterSize(out, 64<<10)
	defer bw.Flush()
	base := baseURL(r)
	u, pw := sc.p.Username, sc.p.Password
	// The guide of the same profile, for players that read it from the playlist header.
	epgURL := fmt.Sprintf("%s/xmltv.php?username=%s&password=%s", base, url.QueryEscape(u), url.QueryEscape(pw))
	fmt.Fprintf(bw, "#EXTM3U url-tvg=\"%s\" x-tvg-url=\"%s\"\n", epgURL, epgURL)
	if len(sc.ids) == 0 {
		return
	}

	catNames := map[int64]string{}
	for _, kind := range []catalog.Kind{catalog.KindLive, catalog.KindMovie, catalog.KindSeries} {
		cats, _ := h.d.Store.Categories(ctx, store.CategoryFilter{ListIDs: sc.ids, Kind: kind})
		for _, c := range cats {
			catNames[c.ID] = sc.catName(c)
		}
	}
	chno := 0
	entry := func(tvgID, name, logo string, cat int64, link string, live bool) {
		extra := ""
		if live {
			chno++
			extra = fmt.Sprintf(" tvg-chno=\"%d\"", chno)
		}
		fmt.Fprintf(bw, "#EXTINF:-1 tvg-id=\"%s\" tvg-name=\"%s\" tvg-logo=\"%s\"%s group-title=\"%s\",%s\n%s\n",
			m3uEscape(tvgID), m3uEscape(name), m3uEscape(logo), extra, m3uEscape(catNames[cat]), strings.ReplaceAll(name, "\n", " "), link)
	}
	for _, kind := range []catalog.Kind{catalog.KindLive, catalog.KindMovie} {
		if !kinds[string(kind)] {
			continue
		}
		items, err := h.d.Store.Streams(ctx, store.StreamFilter{ListIDs: sc.ids, Kind: kind})
		if err != nil {
			continue
		}
		var (
			pv        dedup.ProfileView
			dedupLive bool
		)
		if kind == catalog.KindLive {
			pv, dedupLive, _ = h.liveDedupView(ctx, sc, items)
		}
		for _, s := range items {
			if !sc.allowCat(s.CategoryID) {
				continue
			}
			if dedupLive && pv.Suppressed[s.ID] {
				continue
			}
			name := displayName(s.Name, s.CustomName)
			if kind == catalog.KindLive {
				entry(s.EPGChannelID, name, s.Logo, s.CategoryID, fmt.Sprintf("%s/live/%s/%s/%d.ts", base, u, pw, s.ID), true)
			} else {
				file := fmt.Sprintf("%d", s.ID)
				if s.ContainerExt != "" {
					file += "." + s.ContainerExt
				}
				entry("", name, s.Logo, s.CategoryID, fmt.Sprintf("%s/movie/%s/%s/%s", base, u, pw, file), false)
			}
		}
	}
	if kinds["series"] {
		// Only episodes already known locally (episodes are loaded lazily when a series is opened).
		series, err := h.d.Store.SeriesList(ctx, store.SeriesFilter{ListIDs: sc.ids})
		if err == nil {
			for _, ser := range series {
				if !sc.allowCat(ser.CategoryID) {
					continue
				}
				eps, err := h.d.Store.Episodes(ctx, ser.ID)
				if err != nil {
					continue
				}
				for _, e := range eps {
					name := fmt.Sprintf("%s S%02dE%02d", displayName(ser.Name, ser.CustomName), e.Season, e.Number)
					entry("", name, ser.Cover, ser.CategoryID, fmt.Sprintf("%s/series/%s/%s/%d.%s", base, u, pw, e.ID, e.ContainerExt), false)
				}
			}
		}
	}
}

func (h *handler) xmltv(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, st := h.profile(r, q.Get("username"), q.Get("password"))
	if st != 0 {
		http.Error(w, http.StatusText(st), st)
		return
	}
	sc, err := h.scope(r.Context(), p)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	out, done := compressed(w, r)
	defer done()
	if h.d.EPG == nil {
		_, _ = out.Write([]byte(emptyXMLTV))
		return
	}
	if err := h.d.EPG.WriteXMLTV(r.Context(), out, sc.ids); err != nil {
		h.log.Warn("xmltv", "err", err)
	}
}

const emptyXMLTV = `<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<tv generator-info-name="iptv-proxy"></tv>` + "\n"
