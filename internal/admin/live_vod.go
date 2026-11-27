package admin

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/vod"
)

type slotHolderDTO struct {
	Purpose  string    `json:"purpose"`
	Key      string    `json:"key"`
	Client   string    `json:"client"`
	Since    time.Time `json:"since"`
	Priority string    `json:"priority"`
}

type listSlotsDTO struct {
	ListID   catalog.ListID  `json:"list_id"`
	Capacity int             `json:"capacity"`
	Holders  []slotHolderDTO `json:"holders"`
}

type liveClientDTO struct {
	ProfileID int64  `json:"profile_id"`
	Name      string `json:"name"`
	Addr      string `json:"addr"`
}

type liveSessionDTO struct {
	StreamID             int64           `json:"stream_id"`
	Name                 string          `json:"name"`
	ListID               catalog.ListID  `json:"list_id"`
	ActiveStreamID       int64           `json:"active_stream_id"`
	ActiveStreamName     string          `json:"active_stream_name"`
	ActiveListID         catalog.ListID  `json:"active_list_id"`
	Since                time.Time       `json:"since"`
	Subscribers          []liveClientDTO `json:"subscribers"`
	BufferedAheadSeconds float64         `json:"buffered_ahead_seconds"`
	Reconnects           int             `json:"reconnects"`
	Failovers            int             `json:"failovers"`
	State                string          `json:"state"`
}

func toLiveSessionDTO(s live.SessionInfo) liveSessionDTO {
	subs := make([]liveClientDTO, len(s.Subscribers))
	for i, c := range s.Subscribers {
		subs[i] = liveClientDTO{
			ProfileID: c.ProfileID,
			Name:      c.Name,
			Addr:      c.Addr,
		}
	}
	return liveSessionDTO{
		StreamID:             s.StreamID,
		Name:                 s.Name,
		ListID:               s.ListID,
		ActiveStreamID:       s.ActiveStreamID,
		ActiveStreamName:     s.ActiveStreamName,
		ActiveListID:         s.ActiveListID,
		Since:                s.Since.UTC(),
		Subscribers:          subs,
		BufferedAheadSeconds: s.BufferedAhead.Seconds(),
		Reconnects:           s.Reconnects,
		Failovers:            s.Failovers,
		State:                s.State,
	}
}

type vodUsageDTO struct {
	UsedBytes int64 `json:"used_bytes"`
	MaxBytes  int64 `json:"max_bytes"`
}

type statusDTO struct {
	Version       string              `json:"version"`
	StartedAt     time.Time           `json:"started_at"`
	UptimeSeconds int64               `json:"uptime_seconds"`
	VOD           vodUsageDTO         `json:"vod"`
	Slots         []listSlotsDTO      `json:"slots"`
	LiveSessions  []liveSessionDTO    `json:"live_sessions"`
	Sync          []syncListStatusDTO `json:"sync"`
	EPG           []epgListStatusDTO  `json:"epg"`
}

func (a *api) handleStatus(w http.ResponseWriter, _ *http.Request) {
	used, maxBytes := a.c.VODCache.Usage()

	snap := a.c.Arbiter.Snapshot()
	slotList := make([]listSlotsDTO, 0, len(snap))
	for id, holders := range snap {
		hs := make([]slotHolderDTO, len(holders))
		for i, h := range holders {
			hs[i] = slotHolderDTO{
				Purpose:  h.Purpose,
				Key:      h.Key,
				Client:   h.Client,
				Since:    h.Since.UTC(),
				Priority: h.Priority.String(),
			}
		}
		slotList = append(slotList, listSlotsDTO{
			ListID:   id,
			Capacity: a.c.Arbiter.Capacity(id),
			Holders:  hs,
		})
	}
	slices.SortFunc(slotList, func(x, y listSlotsDTO) int {
		return cmp.Compare(x.ListID, y.ListID)
	})

	liveSessions := a.liveSessionDTOs()

	syncStatuses := a.c.Sync.Status()
	syncDTOs := make([]syncListStatusDTO, len(syncStatuses))
	for i, st := range syncStatuses {
		syncDTOs[i] = toSyncListStatusDTO(st)
	}

	epgStatuses := a.c.EPGRefresher.Status()
	epgDTOs := make([]epgListStatusDTO, len(epgStatuses))
	for i, st := range epgStatuses {
		epgDTOs[i] = toEPGListStatusDTO(st)
	}

	writeJSON(w, http.StatusOK, statusDTO{
		Version:       a.version,
		StartedAt:     a.startedAt,
		UptimeSeconds: int64(time.Since(a.startedAt).Seconds()),
		VOD: vodUsageDTO{
			UsedBytes: used,
			MaxBytes:  maxBytes,
		},
		Slots:        slotList,
		LiveSessions: liveSessions,
		Sync:         syncDTOs,
		EPG:          epgDTOs,
	})
}

func (a *api) liveSessionDTOs() []liveSessionDTO {
	sessions := a.c.Live.Sessions()
	out := make([]liveSessionDTO, len(sessions))
	for i, s := range sessions {
		out[i] = toLiveSessionDTO(s)
	}
	slices.SortFunc(out, func(x, y liveSessionDTO) int {
		return cmp.Compare(x.StreamID, y.StreamID)
	})
	return out
}

func (a *api) handleLiveSessions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.liveSessionDTOs())
}

func (a *api) takeoverList(ctx context.Context, listID catalog.ListID) error {
	if _, err := a.c.Store.GetList(ctx, listID); err != nil {
		return err
	}
	lease, err := a.c.Arbiter.Acquire(ctx, slots.Request{
		ListID: listID,
		Holder: slots.Holder{
			Purpose:  "admin-takeover",
			Key:      fmt.Sprintf("takeover:%d", listID),
			Client:   "admin",
			Priority: slots.Interactive,
		},
		Force: true,
	})
	if err != nil {
		return err
	}
	lease.Release()
	return nil
}

func (a *api) handleLiveTakeover(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ListID catalog.ListID `json:"list_id"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if in.ListID <= 0 {
		writeError(w, http.StatusBadRequest, "list_id must be positive")
		return
	}
	if err := a.takeoverList(r.Context(), in.ListID); err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "list_id": in.ListID})
}

type vodEntryDTO struct {
	Key            string         `json:"key"`
	ListID         catalog.ListID `json:"list_id"`
	Kind           catalog.Kind   `json:"kind"`
	UpstreamID     string         `json:"upstream_id"`
	Ext            string         `json:"ext"`
	Title          string         `json:"title"`
	Size           int64          `json:"size"`
	Downloaded     int64          `json:"downloaded"`
	Complete       bool           `json:"complete"`
	Pinned         bool           `json:"pinned"`
	LastAccess     time.Time      `json:"last_access"`
	ExpiresAt      *time.Time     `json:"expires_at"`
	Prefetched     bool           `json:"prefetched"`
	WatchedSeconds float64        `json:"watched_seconds"`
	State          string         `json:"state"`
}

func toVODEntryDTO(e vod.Entry) vodEntryDTO {
	var exp *time.Time
	if e.ExpiresAt != nil {
		t := e.ExpiresAt.UTC()
		exp = &t
	}
	return vodEntryDTO{
		Key:            e.Item.Key,
		ListID:         e.Item.ListID,
		Kind:           e.Item.Kind,
		UpstreamID:     e.Item.UpstreamID,
		Ext:            e.Item.Ext,
		Title:          e.Item.Title,
		Size:           e.Size,
		Downloaded:     e.Downloaded,
		Complete:       e.Complete,
		Pinned:         e.Pinned,
		LastAccess:     e.LastAccess.UTC(),
		ExpiresAt:      exp,
		Prefetched:     e.Prefetched,
		WatchedSeconds: e.Watched.Seconds(),
		State:          e.State,
	}
}

type vodStatusDTO struct {
	UsedBytes int64         `json:"used_bytes"`
	MaxBytes  int64         `json:"max_bytes"`
	Entries   []vodEntryDTO `json:"entries"`
}

func (a *api) handleVODStatus(w http.ResponseWriter, _ *http.Request) {
	used, maxBytes := a.c.VODCache.Usage()
	entries := a.c.VODCache.Entries()
	out := make([]vodEntryDTO, len(entries))
	for i, e := range entries {
		out[i] = toVODEntryDTO(e)
	}
	writeJSON(w, http.StatusOK, vodStatusDTO{
		UsedBytes: used,
		MaxBytes:  maxBytes,
		Entries:   out,
	})
}

var errInvalidPrefetch = errors.New("invalid prefetch request")

func (a *api) prefetchMovie(ctx context.Context, id int64, ttl time.Duration) (string, error) {
	st, err := a.c.Store.GetStream(ctx, id)
	if err != nil {
		return "", err
	}
	if st.Kind != catalog.KindMovie {
		return "", fmt.Errorf("%w: stream is not a movie", errInvalidPrefetch)
	}
	item := vod.MovieItem(st)
	if err := a.c.VODCache.Prefetch(ctx, item, ttl); err != nil {
		return "", err
	}
	return item.Key, nil
}

func (a *api) prefetchEpisode(ctx context.Context, id int64, ttl time.Duration) (string, error) {
	ep, se, err := a.c.Store.GetEpisode(ctx, id)
	if err != nil {
		return "", err
	}
	item := vod.EpisodeItem(ep, se)
	if err := a.c.VODCache.Prefetch(ctx, item, ttl); err != nil {
		return "", err
	}
	return item.Key, nil
}

func (a *api) prefetchSeason(ctx context.Context, seriesID int64, season int, ttl time.Duration) ([]string, error) {
	se, err := a.c.Store.GetSeries(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	eps, _, err := a.c.Sync.SeriesInfo(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	var seasonEps []catalog.Episode
	for _, ep := range eps {
		if ep.Season == season {
			seasonEps = append(seasonEps, ep)
		}
	}
	if len(seasonEps) == 0 {
		return nil, fmt.Errorf("season %d: %w", season, store.ErrNotFound)
	}

	// Use a single shared expiration timestamp across every episode of the season.
	var sharedExp *time.Time
	if ttl > 0 {
		t := time.Now().UTC().Add(ttl)
		sharedExp = &t
	}
	queued := make([]string, 0, len(seasonEps))
	for _, ep := range seasonEps {
		item := vod.EpisodeItem(ep, se)
		if err := a.c.VODCache.Prefetch(ctx, item, ttl); err != nil {
			return nil, err
		}
		if sharedExp != nil {
			if err := a.c.VODCache.SetExpiry(item.Key, sharedExp); err != nil {
				return nil, err
			}
		}
		queued = append(queued, item.Key)
	}
	return queued, nil
}

func (a *api) extendVODExpiry(key string, extendHours float64) (*time.Time, error) {
	var found *vod.Entry
	for _, e := range a.c.VODCache.Entries() {
		if e.Item.Key == key {
			cp := e
			found = &cp
			break
		}
	}
	if found == nil {
		return nil, store.ErrNotFound
	}
	base := time.Now().UTC()
	if found.ExpiresAt != nil && found.ExpiresAt.After(base) {
		base = found.ExpiresAt.UTC()
	}
	t := base.Add(time.Duration(extendHours * float64(time.Hour))).UTC()
	if err := a.c.VODCache.SetExpiry(key, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

func (a *api) handleVODPrefetch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Kind     string   `json:"kind"`
		ID       int64    `json:"id"`
		SeriesID int64    `json:"series_id"`
		Season   *int     `json:"season"`
		TTLHours *float64 `json:"ttl_hours"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	ttl := a.c.Config.VODPrefetchTTL
	if in.TTLHours != nil {
		if math.IsNaN(*in.TTLHours) || math.IsInf(*in.TTLHours, 0) || *in.TTLHours < 0 {
			writeError(w, http.StatusBadRequest, "ttl_hours must be a non-negative finite number")
			return
		}
		if *in.TTLHours == 0 {
			ttl = 0
		} else {
			ttl = time.Duration(*in.TTLHours * float64(time.Hour))
		}
	}

	switch strings.TrimSpace(in.Kind) {
	case "movie":
		if in.ID <= 0 {
			writeError(w, http.StatusBadRequest, "id must be positive")
			return
		}
		key, err := a.prefetchMovie(r.Context(), in.ID, ttl)
		if err != nil {
			if errors.Is(err, errInvalidPrefetch) {
				writeError(w, http.StatusBadRequest, "stream is not a movie")
				return
			}
			a.writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"queued": []string{key}})

	case "episode":
		if in.ID <= 0 {
			writeError(w, http.StatusBadRequest, "id must be positive")
			return
		}
		key, err := a.prefetchEpisode(r.Context(), in.ID, ttl)
		if err != nil {
			a.writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"queued": []string{key}})

	case "season":
		if in.SeriesID <= 0 || in.Season == nil || *in.Season < 0 {
			writeError(w, http.StatusBadRequest, "series_id and non-negative season are required")
			return
		}
		queued, err := a.prefetchSeason(r.Context(), in.SeriesID, *in.Season, ttl)
		if err != nil {
			a.writeMappedError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"queued": queued})

	default:
		writeError(w, http.StatusBadRequest, "kind must be movie, episode, or season")
	}
}

func (a *api) handleVODSetExpiry(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if key == "" {
		writeError(w, http.StatusBadRequest, "invalid key")
		return
	}
	var in struct {
		ExpiresAt   json.RawMessage `json:"expires_at"`
		ExtendHours *float64        `json:"extend_hours"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	hasExpiresAt := len(bytes.TrimSpace(in.ExpiresAt)) > 0
	hasExtend := in.ExtendHours != nil
	if hasExpiresAt == hasExtend {
		writeError(w, http.StatusBadRequest, "specify exactly one of expires_at or extend_hours")
		return
	}

	var target *time.Time
	if hasExtend {
		if math.IsNaN(*in.ExtendHours) || math.IsInf(*in.ExtendHours, 0) || *in.ExtendHours <= 0 {
			writeError(w, http.StatusBadRequest, "extend_hours must be positive")
			return
		}
		t, err := a.extendVODExpiry(key, *in.ExtendHours)
		if err != nil {
			a.writeMappedError(w, err)
			return
		}
		target = t
	} else {
		raw := bytes.TrimSpace(in.ExpiresAt)
		if !bytes.Equal(raw, []byte("null")) {
			var t time.Time
			if err := json.Unmarshal(raw, &t); err != nil {
				writeError(w, http.StatusBadRequest, "expires_at must be an RFC 3339 timestamp or null")
				return
			}
			u := t.UTC()
			target = &u
		}
		if err := a.c.VODCache.SetExpiry(key, target); err != nil {
			a.writeMappedError(w, err)
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"key":        key,
		"expires_at": target,
	})
}

func (a *api) handleVODPin(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if key == "" {
		writeError(w, http.StatusBadRequest, "invalid key")
		return
	}
	var in struct {
		Pinned *bool `json:"pinned"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if in.Pinned == nil {
		writeError(w, http.StatusBadRequest, "pinned is required")
		return
	}
	if err := a.c.VODCache.Pin(key, *in.Pinned); err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"key":    key,
		"pinned": *in.Pinned,
	})
}

func (a *api) handleVODDelete(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if key == "" {
		writeError(w, http.StatusBadRequest, "invalid key")
		return
	}
	if err := a.c.VODCache.Delete(key); err != nil {
		a.writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
