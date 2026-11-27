package player

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/dedup"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

// scope describes what a profile is allowed to see in one request.
type scope struct {
	p      catalog.Profile
	lists  map[catalog.ListID]catalog.List
	ids    []catalog.ListID
	hidden map[int64]bool
	cats   catalog.ProfileCategories
}

func (sc scope) allowCat(id int64) bool {
	return !sc.hidden[id] && sc.cats.Allows(id)
}

func (sc scope) visibleStream(s catalog.Stream) bool {
	_, ok := sc.lists[s.ListID]
	return ok && !s.Hidden && s.RemovedAt == nil && sc.allowCat(s.CategoryID)
}

func (sc scope) visibleSeries(s catalog.Series) bool {
	_, ok := sc.lists[s.ListID]
	return ok && !s.Hidden && s.RemovedAt == nil && sc.allowCat(s.CategoryID)
}

func (sc scope) catName(c catalog.Category) string {
	n := displayName(c.Name, c.CustomName)
	if len(sc.ids) > 1 {
		n = "[" + sc.lists[c.ListID].Name + "] " + n
	}
	return n
}

func (h *handler) scope(ctx context.Context, p catalog.Profile) (scope, error) {
	all, err := h.d.Store.Lists(ctx)
	if err != nil {
		return scope{}, err
	}
	allowed := map[catalog.ListID]bool{}
	for _, id := range p.ListIDs {
		allowed[id] = true
	}
	sc := scope{p: p, lists: map[catalog.ListID]catalog.List{}}
	for _, l := range all {
		if l.Enabled && allowed[l.ID] {
			sc.lists[l.ID] = l
			sc.ids = append(sc.ids, l.ID)
		}
	}
	sort.Slice(sc.ids, func(i, j int) bool { return sc.ids[i] < sc.ids[j] })
	if len(sc.ids) > 0 {
		if sc.hidden, err = h.d.Store.HiddenCategoryIDs(ctx, sc.ids); err != nil {
			return scope{}, err
		}
	} else {
		sc.hidden = map[int64]bool{}
	}
	if sc.cats, err = h.d.Store.ProfileCategories(ctx, p.ID); err != nil {
		return scope{}, err
	}
	return sc, nil
}

// ---------- categories ----------

type categoryDTO struct {
	ID     int64          `json:"id"`
	Name   string         `json:"name"`
	Kind   catalog.Kind   `json:"kind"`
	ListID catalog.ListID `json:"list_id"`
	Count  int            `json:"count"`
}

func (h *handler) handleCategories(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	kind := catalog.Kind(strings.TrimSpace(r.URL.Query().Get("kind")))
	if !kind.Valid() {
		writeError(w, http.StatusBadRequest, "kind must be live, movie, or series")
		return
	}
	if len(sc.ids) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"categories": []categoryDTO{}})
		return
	}
	ctx := r.Context()
	cats, err := h.d.Store.Categories(ctx, store.CategoryFilter{ListIDs: sc.ids, Kind: kind})
	if err != nil {
		h.log.Error("list categories", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	counts, err := h.d.Store.CategoryCounts(ctx, sc.ids)
	if err != nil {
		h.log.Warn("category counts", "err", err)
		counts = map[int64]int{}
	}
	out := make([]categoryDTO, 0, len(cats))
	for _, c := range cats {
		if !sc.allowCat(c.ID) {
			continue
		}
		out = append(out, categoryDTO{
			ID:     c.ID,
			Name:   sc.catName(c),
			Kind:   c.Kind,
			ListID: c.ListID,
			Count:  counts[c.ID],
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"categories": out})
}

// ---------- EPG now/next ----------

type epgProgramDTO struct {
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Start       string `json:"start"`
	Stop        string `json:"stop"`
}

type epgNowNextDTO struct {
	Now  *epgProgramDTO `json:"now"`
	Next *epgProgramDTO `json:"next"`
}

func (h *handler) lookupEPGNowNext(ctx context.Context, streams []catalog.Stream) map[int64]epgNowNextDTO {
	res := make(map[int64]epgNowNextDTO, len(streams))
	if h.d.Store == nil || len(streams) == 0 {
		return res
	}
	// Group distinct EPG channel IDs by list ID.
	byList := map[catalog.ListID]map[string]struct{}{}
	for _, s := range streams {
		if s.Kind != catalog.KindLive || s.EPGChannelID == "" {
			continue
		}
		m := byList[s.ListID]
		if m == nil {
			m = map[string]struct{}{}
			byList[s.ListID] = m
		}
		m[s.EPGChannelID] = struct{}{}
	}
	if len(byList) == 0 {
		return res
	}

	type chanKey struct {
		listID catalog.ListID
		chID   string
	}
	found := map[chanKey]epgNowNextDTO{}
	nowUnix := h.d.Now().UTC().Unix()

	const batchSize = 200
	for listID, chSet := range byList {
		chIDs := make([]string, 0, len(chSet))
		for ch := range chSet {
			chIDs = append(chIDs, ch)
		}
		for i := 0; i < len(chIDs); i += batchSize {
			end := min(i+batchSize, len(chIDs))
			chunk := chIDs[i:end]
			ph := make([]string, len(chunk))
			args := make([]any, 0, len(chunk)+2)
			args = append(args, listID)
			for j, ch := range chunk {
				ph[j] = "?"
				args = append(args, ch)
			}
			args = append(args, nowUnix)
			q := `SELECT channel_id, start, stop, title, description
				FROM epg_programme
				WHERE list_id = ? AND channel_id IN (` + strings.Join(ph, ",") + `) AND stop > ?
				ORDER BY channel_id ASC, start ASC, id ASC`
			rows, err := h.d.Store.DB().QueryContext(ctx, q, args...)
			if err != nil {
				h.log.Warn("epg batch query", "list_id", listID, "err", err)
				continue
			}
			for rows.Next() {
				var (
					chID, title, desc string
					startSec, stopSec int64
				)
				if err := rows.Scan(&chID, &startSec, &stopSec, &title, &desc); err != nil {
					continue
				}
				k := chanKey{listID: listID, chID: chID}
				entry := found[k]
				if entry.Now != nil && entry.Next != nil {
					continue
				}
				prog := &epgProgramDTO{
					Title:       title,
					Description: desc,
					Start:       time.Unix(startSec, 0).UTC().Format(time.RFC3339),
					Stop:        time.Unix(stopSec, 0).UTC().Format(time.RFC3339),
				}
				if startSec <= nowUnix && nowUnix < stopSec {
					if entry.Now == nil {
						entry.Now = prog
					}
				} else if startSec >= nowUnix {
					if entry.Next == nil {
						entry.Next = prog
					}
				}
				found[k] = entry
			}
			_ = rows.Close()
		}
	}

	for _, s := range streams {
		if s.Kind != catalog.KindLive || s.EPGChannelID == "" {
			continue
		}
		if e, ok := found[chanKey{listID: s.ListID, chID: s.EPGChannelID}]; ok {
			res[s.ID] = e
		}
	}
	return res
}

func (h *handler) handleEPGNow(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("ids"))
	if raw == "" {
		writeJSON(w, http.StatusOK, map[string]any{"epg": map[string]epgNowNextDTO{}})
		return
	}
	parts := strings.Split(raw, ",")
	if len(parts) > 200 {
		parts = parts[:200]
	}
	ctx := r.Context()
	visible := make([]catalog.Stream, 0, len(parts))
	for _, p := range parts {
		id, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		s, err := h.d.Store.GetStream(ctx, id)
		if err != nil || s.Kind != catalog.KindLive || !sc.visibleStream(s) {
			continue
		}
		visible = append(visible, s)
	}
	epgMap := h.lookupEPGNowNext(ctx, visible)
	out := make(map[string]epgNowNextDTO, len(visible))
	for _, s := range visible {
		out[strconv.FormatInt(s.ID, 10)] = epgMap[s.ID]
	}
	writeJSON(w, http.StatusOK, map[string]any{"epg": out})
}

// ---------- streams ----------

type streamDTO struct {
	ID           int64          `json:"id"`
	Kind         catalog.Kind   `json:"kind"`
	ListID       catalog.ListID `json:"list_id"`
	CategoryID   int64          `json:"category_id"`
	Name         string         `json:"name"`
	Logo         string         `json:"logo"`
	Favorite     bool           `json:"favorite"`
	ContainerExt string         `json:"container_ext,omitempty"`
	StreamURL    string         `json:"stream_url"`
	EPG          *epgNowNextDTO `json:"epg,omitempty"`
}

func (h *handler) handleStreams(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	kind := catalog.Kind(strings.TrimSpace(r.URL.Query().Get("kind")))
	if kind != catalog.KindLive && kind != catalog.KindMovie {
		writeError(w, http.StatusBadRequest, "kind must be live or movie")
		return
	}
	catID, err := parseQueryInt64(r, "category_id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, offset, err := parsePagination(r, defaultLimit, maxLimit)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	favOnly := parseQueryBool(r, "favorites")

	if len(sc.ids) == 0 || (catID > 0 && !sc.allowCat(catID)) {
		writeJSON(w, http.StatusOK, map[string]any{
			"items":  []streamDTO{},
			"total":  0,
			"limit":  limit,
			"offset": offset,
		})
		return
	}

	ctx := r.Context()
	all, err := h.d.Store.Streams(ctx, store.StreamFilter{
		ListIDs:       sc.ids,
		Kind:          kind,
		CategoryID:    catID,
		FavoritesOnly: favOnly,
	})
	if err != nil {
		h.log.Error("list streams", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	filtered := make([]catalog.Stream, 0, len(all))
	for _, s := range all {
		if sc.allowCat(s.CategoryID) {
			filtered = append(filtered, s)
		}
	}
	if kind == catalog.KindLive {
		filtered = h.dedupLive(ctx, sc, filtered)
	}
	total := len(filtered)
	page := slicePage(filtered, limit, offset)

	var epgMap map[int64]epgNowNextDTO
	if kind == catalog.KindLive {
		epgMap = h.lookupEPGNowNext(ctx, page)
	}

	items := make([]streamDTO, 0, len(page))
	for _, s := range page {
		dto := streamDTO{
			ID:           s.ID,
			Kind:         s.Kind,
			ListID:       s.ListID,
			CategoryID:   s.CategoryID,
			Name:         displayName(s.Name, s.CustomName),
			Logo:         s.Logo,
			Favorite:     s.Favorite,
			ContainerExt: s.ContainerExt,
			StreamURL:    fmt.Sprintf("/api/client/v1/stream/%s/%d", s.Kind, s.ID),
		}
		if kind == catalog.KindLive {
			e := epgMap[s.ID]
			dto.EPG = &e
		}
		items = append(items, dto)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"items":  items,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

// ---------- series ----------

type seriesDTO struct {
	ID         int64          `json:"id"`
	ListID     catalog.ListID `json:"list_id"`
	CategoryID int64          `json:"category_id"`
	Name       string         `json:"name"`
	Cover      string         `json:"cover"`
	Favorite   bool           `json:"favorite"`
}

type episodeDTO struct {
	ID           int64  `json:"id"`
	Season       int    `json:"season"`
	Number       int    `json:"number"`
	Title        string `json:"title"`
	ContainerExt string `json:"container_ext,omitempty"`
	StreamURL    string `json:"stream_url"`
}

type seasonDTO struct {
	Season   int          `json:"season"`
	Episodes []episodeDTO `json:"episodes"`
}

type seriesInfoDTO struct {
	Plot        string `json:"plot,omitempty"`
	Cast        string `json:"cast,omitempty"`
	Director    string `json:"director,omitempty"`
	Genre       string `json:"genre,omitempty"`
	ReleaseDate string `json:"release_date,omitempty"`
	Rating      string `json:"rating,omitempty"`
}

func (h *handler) handleSeriesList(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	catID, err := parseQueryInt64(r, "category_id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, offset, err := parsePagination(r, defaultLimit, maxLimit)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	favOnly := parseQueryBool(r, "favorites")

	if len(sc.ids) == 0 || (catID > 0 && !sc.allowCat(catID)) {
		writeJSON(w, http.StatusOK, map[string]any{
			"items":  []seriesDTO{},
			"total":  0,
			"limit":  limit,
			"offset": offset,
		})
		return
	}

	all, err := h.d.Store.SeriesList(r.Context(), store.SeriesFilter{
		ListIDs:       sc.ids,
		CategoryID:    catID,
		FavoritesOnly: favOnly,
	})
	if err != nil {
		h.log.Error("list series", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	filtered := make([]catalog.Series, 0, len(all))
	for _, s := range all {
		if sc.allowCat(s.CategoryID) {
			filtered = append(filtered, s)
		}
	}
	total := len(filtered)
	page := slicePage(filtered, limit, offset)

	items := make([]seriesDTO, 0, len(page))
	for _, s := range page {
		items = append(items, seriesDTO{
			ID:         s.ID,
			ListID:     s.ListID,
			CategoryID: s.CategoryID,
			Name:       displayName(s.Name, s.CustomName),
			Cover:      s.Cover,
			Favorite:   s.Favorite,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":  items,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

func (h *handler) handleSeriesDetail(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	ser, err := h.d.Store.GetSeries(ctx, id)
	if err != nil || !sc.visibleSeries(ser) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	var (
		eps     []catalog.Episode
		rawInfo json.RawMessage
	)
	if h.d.Sync != nil {
		eps, rawInfo, err = h.d.Sync.SeriesInfo(ctx, ser.ID)
		if err != nil {
			h.log.Warn("series info sync", "series_id", ser.ID, "err", err)
			// Fall back to any cached episodes in store.
			eps, _ = h.d.Store.Episodes(ctx, ser.ID)
		}
	} else {
		eps, err = h.d.Store.Episodes(ctx, ser.ID)
		if err != nil {
			h.log.Error("series episodes", "series_id", ser.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
	}

	sort.Slice(eps, func(i, j int) bool {
		if eps[i].Season != eps[j].Season {
			return eps[i].Season < eps[j].Season
		}
		if eps[i].Number != eps[j].Number {
			return eps[i].Number < eps[j].Number
		}
		return eps[i].ID < eps[j].ID
	})

	epDTOs := make([]episodeDTO, 0, len(eps))
	seasonIdx := map[int]int{}
	seasons := make([]seasonDTO, 0)
	for _, e := range eps {
		dto := episodeDTO{
			ID:           e.ID,
			Season:       e.Season,
			Number:       e.Number,
			Title:        e.Title,
			ContainerExt: e.ContainerExt,
			StreamURL:    fmt.Sprintf("/api/client/v1/stream/episode/%d", e.ID),
		}
		epDTOs = append(epDTOs, dto)
		idx, exists := seasonIdx[e.Season]
		if !exists {
			idx = len(seasons)
			seasonIdx[e.Season] = idx
			seasons = append(seasons, seasonDTO{Season: e.Season})
		}
		seasons[idx].Episodes = append(seasons[idx].Episodes, dto)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"series": seriesDTO{
			ID:         ser.ID,
			ListID:     ser.ListID,
			CategoryID: ser.CategoryID,
			Name:       displayName(ser.Name, ser.CustomName),
			Cover:      ser.Cover,
			Favorite:   ser.Favorite,
		},
		"info":     parseSeriesInfo(rawInfo),
		"seasons":  seasons,
		"episodes": epDTOs,
	})
}

func parseSeriesInfo(raw json.RawMessage) seriesInfoDTO {
	if len(raw) == 0 {
		return seriesInfoDTO{}
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return seriesInfoDTO{}
	}
	if nested, ok := doc["info"].(map[string]any); ok {
		doc = nested
	}
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := doc[k]; ok && v != nil {
				s := strings.TrimSpace(fmt.Sprint(v))
				if s != "" && s != "<nil>" {
					return s
				}
			}
		}
		return ""
	}
	return seriesInfoDTO{
		Plot:        str("plot"),
		Cast:        str("cast"),
		Director:    str("director"),
		Genre:       str("genre"),
		ReleaseDate: str("releaseDate", "release_date"),
		Rating:      str("rating"),
	}
}

// ---------- search ----------

type searchHitDTO struct {
	Kind         catalog.Kind   `json:"kind"`
	ID           int64          `json:"id"`
	ListID       catalog.ListID `json:"list_id"`
	CategoryID   int64          `json:"category_id"`
	Name         string         `json:"name"`
	Logo         string         `json:"logo"`
	Favorite     bool           `json:"favorite"`
	ContainerExt string         `json:"container_ext,omitempty"`
	StreamURL    string         `json:"stream_url,omitempty"`
	EPG          *epgNowNextDTO `json:"epg,omitempty"`
}

func (h *handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	limit, offset, err := parsePagination(r, defaultSearchLim, maxSearchLim)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var kinds []catalog.Kind
	if rawKind := strings.TrimSpace(r.URL.Query().Get("kind")); rawKind != "" {
		k := catalog.Kind(rawKind)
		if !k.Valid() {
			writeError(w, http.StatusBadRequest, "kind must be live, movie, or series")
			return
		}
		kinds = []catalog.Kind{k}
	}

	if q == "" || len(sc.ids) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"items":  []searchHitDTO{},
			"total":  0,
			"limit":  limit,
			"offset": offset,
		})
		return
	}

	ctx := r.Context()
	rawHits, err := h.d.Store.Search(ctx, q, kinds, sc.ids, 0)
	if err != nil {
		h.log.Error("search", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	visible := make([]searchHitDTO, 0, len(rawHits))
	liveStreams := make([]catalog.Stream, 0)
	liveIdx := map[int64]int{}

	for _, hit := range rawHits {
		switch hit.Kind {
		case catalog.KindLive, catalog.KindMovie:
			s, err := h.d.Store.GetStream(ctx, hit.ID)
			if err != nil || !sc.visibleStream(s) {
				continue
			}
			dto := searchHitDTO{
				Kind:         s.Kind,
				ID:           s.ID,
				ListID:       s.ListID,
				CategoryID:   s.CategoryID,
				Name:         displayName(s.Name, s.CustomName),
				Logo:         s.Logo,
				Favorite:     s.Favorite,
				ContainerExt: s.ContainerExt,
				StreamURL:    fmt.Sprintf("/api/client/v1/stream/%s/%d", s.Kind, s.ID),
			}
			visible = append(visible, dto)
			if s.Kind == catalog.KindLive {
				liveIdx[s.ID] = len(visible) - 1
				liveStreams = append(liveStreams, s)
			}
		case catalog.KindSeries:
			ser, err := h.d.Store.GetSeries(ctx, hit.ID)
			if err != nil || !sc.visibleSeries(ser) {
				continue
			}
			visible = append(visible, searchHitDTO{
				Kind:       catalog.KindSeries,
				ID:         ser.ID,
				ListID:     ser.ListID,
				CategoryID: ser.CategoryID,
				Name:       displayName(ser.Name, ser.CustomName),
				Logo:       ser.Cover,
				Favorite:   ser.Favorite,
			})
		}
	}

	total := len(visible)
	page := slicePage(visible, limit, offset)

	// Attach EPG only for live channels on the returned page.
	if len(liveStreams) > 0 && len(page) > 0 {
		onPage := map[int64]int{}
		for i, it := range page {
			if it.Kind == catalog.KindLive {
				onPage[it.ID] = i
			}
		}
		if len(onPage) > 0 {
			pageStreams := make([]catalog.Stream, 0, len(onPage))
			for _, s := range liveStreams {
				if _, ok := onPage[s.ID]; ok {
					pageStreams = append(pageStreams, s)
				}
			}
			epgMap := h.lookupEPGNowNext(ctx, pageStreams)
			for id, idx := range onPage {
				e := epgMap[id]
				page[idx].EPG = &e
			}
		}
	}
	_ = liveIdx

	writeJSON(w, http.StatusOK, map[string]any{
		"items":  page,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

// ---------- favorites ----------

type favoriteRequest struct {
	Kind     catalog.Kind `json:"kind"`
	ID       int64        `json:"id"`
	Favorite bool         `json:"favorite"`
}

func (h *handler) handleFavorites(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	var req favoriteRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if !req.Kind.Valid() || req.ID <= 0 {
		writeError(w, http.StatusBadRequest, "valid kind and positive id are required")
		return
	}
	ctx := r.Context()
	fav := req.Favorite

	switch req.Kind {
	case catalog.KindLive, catalog.KindMovie:
		s, err := h.d.Store.GetStream(ctx, req.ID)
		if err != nil || s.Kind != req.Kind || !sc.visibleStream(s) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		if err := h.d.Store.PatchStream(ctx, s.ID, store.Patch{Favorite: &fav}); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			h.log.Error("patch stream favorite", "id", s.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
	case catalog.KindSeries:
		ser, err := h.d.Store.GetSeries(ctx, req.ID)
		if err != nil || !sc.visibleSeries(ser) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		if err := h.d.Store.PatchSeries(ctx, ser.ID, store.Patch{Favorite: &fav}); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			h.log.Error("patch series favorite", "id", ser.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"kind":     req.Kind,
		"id":       req.ID,
		"favorite": req.Favorite,
	})
}

// dedupLive hides the secondary copies of deduplicated channels (same rule as the Xtream API) when
// deduplication is enabled. The view is computed on every live stream the profile can see, so the
// representative of a group does not depend on the category or favourites filter of this request.
func (h *handler) dedupLive(ctx context.Context, sc scope, items []catalog.Stream) []catalog.Stream {
	ds, err := h.d.Store.GetDedupSettings(ctx)
	if err != nil || !ds.Enabled {
		return items
	}
	groups, err := h.d.Store.DedupGroups(ctx)
	if err != nil || len(groups) == 0 {
		return items
	}
	all, err := h.d.Store.Streams(ctx, store.StreamFilter{ListIDs: sc.ids, Kind: catalog.KindLive})
	if err != nil {
		return items
	}
	visible := make([]catalog.Stream, 0, len(all))
	for _, s := range all {
		if sc.allowCat(s.CategoryID) {
			visible = append(visible, s)
		}
	}
	pv := dedup.BuildProfileView(groups, visible, nil)
	out := items[:0:0]
	for _, s := range items {
		if !pv.Suppressed[s.ID] {
			out = append(out, s)
		}
	}
	return out
}
