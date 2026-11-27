package player

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/dedup"
	"github.com/gnespolino/iptv-proxy/internal/slots"
)

func busyText(err error) string {
	var be *slots.BusyError
	if errors.As(err, &be) && len(be.Holders) > 0 && be.Holders[0].Client != "" {
		return "Connessione occupata da " + be.Holders[0].Client
	}
	return "Connessione occupata da un altro dispositivo"
}

func (h *handler) joinable(streamID int64) bool {
	if h.d.Live == nil {
		return false
	}
	for _, s := range h.d.Live.Sessions() {
		if s.StreamID == streamID {
			return true
		}
	}
	return false
}

func (h *handler) handleStreamLive(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	capable4K, hasCap4K, err := ParseCapable4K(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s, err := h.d.Store.GetStream(r.Context(), id)
	if err != nil || s.Kind != catalog.KindLive || !sc.visibleStream(s) {
		http.NotFound(w, r)
		return
	}

	// Diagnostic probe from the web player (Range: bytes=0-0): do not open a live session.
	if r.Header.Get("Range") == "bytes=0-0" {
		if h.d.Arbiter != nil {
			holders := h.d.Arbiter.Snapshot()[s.ListID]
			if len(holders) >= h.d.Arbiter.Capacity(s.ListID) && !h.joinable(s.ID) {
				w.Header().Set("Retry-After", "10")
				http.Error(w, busyText(&slots.BusyError{ListID: s.ListID, Holders: holders}), http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	if h.d.Live == nil {
		http.Error(w, "live engine unavailable", http.StatusServiceUnavailable)
		return
	}

	client := h.clientInfo(r, sc.p)
	if hasCap4K { // the web player says whether this device decodes 4K: drives the 4K preference of failover
		v := capable4K
		client.Capable4K = &v
	}
	s = dedup.CanonicalLive(r.Context(), h.d.Store, s, sc.visibleStream)
	sub, err := h.d.Live.Subscribe(r.Context(), s, client)
	if err != nil {
		if errors.Is(err, slots.ErrBusy) {
			w.Header().Set("Retry-After", "10")
			http.Error(w, busyText(err), http.StatusServiceUnavailable)
			return
		}
		if r.Context().Err() == nil {
			h.log.Warn("player live subscribe", "stream", s.ID, "err", err)
			http.Error(w, "stream unavailable", http.StatusBadGateway)
		}
		return
	}
	defer sub.Close()

	h.log.Info("player live start",
		"stream", s.ID, "name", s.Name,
		"client", client.Name, "addr", client.Addr,
		"capable_4k", capable4K, "capable_4k_set", hasCap4K,
	)
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	n, err := sub.WriteTo(r.Context(), w)
	h.log.Info("player live stop", "stream", s.ID, "client", client.Name, "bytes", n, "err", err)
}

func (h *handler) handleStreamMovie(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s, err := h.d.Store.GetStream(r.Context(), id)
	if err != nil || s.Kind != catalog.KindMovie || !sc.visibleStream(s) {
		http.NotFound(w, r)
		return
	}
	if h.d.VOD == nil {
		http.Error(w, "vod server unavailable", http.StatusServiceUnavailable)
		return
	}
	h.d.VOD.ServeMovie(w, r, s, h.clientInfo(r, sc.p))
}

func (h *handler) handleStreamEpisode(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	e, ser, err := h.d.Store.GetEpisode(r.Context(), id)
	if err != nil || !sc.visibleSeries(ser) {
		http.NotFound(w, r)
		return
	}
	if h.d.VOD == nil {
		http.Error(w, "vod server unavailable", http.StatusServiceUnavailable)
		return
	}
	h.d.VOD.ServeEpisode(w, r, e, ser, h.clientInfo(r, sc.p))
}

func (h *handler) handleExternalURL(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	kind := strings.TrimSpace(r.PathValue("kind"))
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	base := strings.TrimRight(h.d.PublicURL, "/")
	if base == "" {
		scheme := "http"
		if isSecureRequest(r) {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	u := url.PathEscape(sc.p.Username)
	p := url.PathEscape(sc.p.Password)

	ctx := r.Context()
	var extURL string
	switch kind {
	case "live":
		s, err := h.d.Store.GetStream(ctx, id)
		if err != nil || s.Kind != catalog.KindLive || !sc.visibleStream(s) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		extURL = fmt.Sprintf("%s/live/%s/%s/%d.ts", base, u, p, s.ID)
	case "movie":
		s, err := h.d.Store.GetStream(ctx, id)
		if err != nil || s.Kind != catalog.KindMovie || !sc.visibleStream(s) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		file := fmt.Sprintf("%d", s.ID)
		if s.ContainerExt != "" {
			file += "." + s.ContainerExt
		}
		extURL = fmt.Sprintf("%s/movie/%s/%s/%s", base, u, p, file)
	case "episode":
		e, ser, err := h.d.Store.GetEpisode(ctx, id)
		if err != nil || !sc.visibleSeries(ser) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		file := fmt.Sprintf("%d", e.ID)
		if e.ContainerExt != "" {
			file += "." + e.ContainerExt
		}
		extURL = fmt.Sprintf("%s/series/%s/%s/%s", base, u, p, file)
	default:
		writeError(w, http.StatusBadRequest, "kind must be live, movie, or episode")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"url": extURL})
}
