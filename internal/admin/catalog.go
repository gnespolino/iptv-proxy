package admin

import (
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

type categoryDTO struct {
	ID         int64          `json:"id"`
	ListID     catalog.ListID `json:"list_id"`
	Kind       catalog.Kind   `json:"kind"`
	UpstreamID string         `json:"upstream_id"`
	Name       string         `json:"name"`
	CustomName string         `json:"custom_name"`
	Hidden     bool           `json:"hidden"`
	SortOrder  int            `json:"sort_order"`
	RemovedAt  *time.Time     `json:"removed_at,omitempty"`
}

func toCategoryDTO(c catalog.Category) categoryDTO {
	return categoryDTO{
		ID:         c.ID,
		ListID:     c.ListID,
		Kind:       c.Kind,
		UpstreamID: c.UpstreamID,
		Name:       c.Name,
		CustomName: c.CustomName,
		Hidden:     c.Hidden,
		SortOrder:  c.SortOrder,
		RemovedAt:  c.RemovedAt,
	}
}

type streamDTO struct {
	ID           int64          `json:"id"`
	ListID       catalog.ListID `json:"list_id"`
	Kind         catalog.Kind   `json:"kind"`
	UpstreamID   string         `json:"upstream_id"`
	CategoryID   int64          `json:"category_id"`
	Name         string         `json:"name"`
	CustomName   string         `json:"custom_name"`
	Logo         string         `json:"logo"`
	EPGChannelID string         `json:"epg_channel_id"`
	ContainerExt string         `json:"container_ext"`
	AddedAt      *time.Time     `json:"added_at,omitempty"`
	Hidden       bool           `json:"hidden"`
	Favorite     bool           `json:"favorite"`
	RemovedAt    *time.Time     `json:"removed_at,omitempty"`
}

func toStreamDTO(s catalog.Stream) streamDTO {
	return streamDTO{
		ID:           s.ID,
		ListID:       s.ListID,
		Kind:         s.Kind,
		UpstreamID:   s.UpstreamID,
		CategoryID:   s.CategoryID,
		Name:         s.Name,
		CustomName:   s.CustomName,
		Logo:         s.Logo,
		EPGChannelID: s.EPGChannelID,
		ContainerExt: s.ContainerExt,
		AddedAt:      timePtr(s.AddedAt),
		Hidden:       s.Hidden,
		Favorite:     s.Favorite,
		RemovedAt:    s.RemovedAt,
	}
}

type seriesDTO struct {
	ID         int64          `json:"id"`
	ListID     catalog.ListID `json:"list_id"`
	UpstreamID string         `json:"upstream_id"`
	CategoryID int64          `json:"category_id"`
	Name       string         `json:"name"`
	CustomName string         `json:"custom_name"`
	Cover      string         `json:"cover"`
	Hidden     bool           `json:"hidden"`
	Favorite   bool           `json:"favorite"`
	RemovedAt  *time.Time     `json:"removed_at,omitempty"`
}

func toSeriesDTO(s catalog.Series) seriesDTO {
	return seriesDTO{
		ID:         s.ID,
		ListID:     s.ListID,
		UpstreamID: s.UpstreamID,
		CategoryID: s.CategoryID,
		Name:       s.Name,
		CustomName: s.CustomName,
		Cover:      s.Cover,
		Hidden:     s.Hidden,
		Favorite:   s.Favorite,
		RemovedAt:  s.RemovedAt,
	}
}

type episodeDTO struct {
	ID           int64  `json:"id"`
	SeriesID     int64  `json:"series_id"`
	UpstreamID   string `json:"upstream_id"`
	Season       int    `json:"season"`
	Number       int    `json:"number"`
	Title        string `json:"title"`
	ContainerExt string `json:"container_ext"`
}

func toEpisodeDTO(e catalog.Episode) episodeDTO {
	return episodeDTO{
		ID:           e.ID,
		SeriesID:     e.SeriesID,
		UpstreamID:   e.UpstreamID,
		Season:       e.Season,
		Number:       e.Number,
		Title:        e.Title,
		ContainerExt: e.ContainerExt,
	}
}

type seriesDetailDTO struct {
	seriesDTO
	Episodes []episodeDTO `json:"episodes"`
}

type searchHitDTO struct {
	Kind   catalog.Kind   `json:"kind"`
	ID     int64          `json:"id"`
	ListID catalog.ListID `json:"list_id"`
	Name   string         `json:"name"`
	Logo   string         `json:"logo"`
}

type patchInput struct {
	CustomName *string `json:"custom_name"`
	Hidden     *bool   `json:"hidden"`
	Favorite   *bool   `json:"favorite"`
	SortOrder  *int    `json:"sort_order"`
}

type channelSettingsDTO struct {
	StreamID     int64    `json:"stream_id"`
	DelaySeconds *float64 `json:"delay_seconds"`
}

func (a *api) handleCategories(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var kind catalog.Kind
	if raw := strings.TrimSpace(q.Get("kind")); raw != "" {
		kind = catalog.Kind(raw)
		if !kind.Valid() {
			writeError(w, http.StatusBadRequest, "invalid kind")
			return
		}
	}
	listIDs, err := parseQueryListIDs(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	includeHidden, err := parseQueryBool(r, "include_hidden")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, offset, err := parsePagination(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	cats, err := a.c.Store.Categories(r.Context(), store.CategoryFilter{
		ListIDs:       listIDs,
		Kind:          kind,
		IncludeHidden: includeHidden,
	})
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	paged := slicePage(cats, limit, offset)
	out := make([]categoryDTO, len(paged))
	for i, c := range paged {
		out[i] = toCategoryDTO(c)
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *api) handleStreams(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var kind catalog.Kind
	if raw := strings.TrimSpace(q.Get("kind")); raw != "" {
		kind = catalog.Kind(raw)
		if kind != catalog.KindLive && kind != catalog.KindMovie {
			writeError(w, http.StatusBadRequest, "invalid kind: must be live or movie")
			return
		}
	}
	catID, err := parseQueryInt64(r, "category_id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	listIDs, err := parseQueryListIDs(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	favOnly, err := parseQueryBool(r, "favorites")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	includeHidden, err := parseQueryBool(r, "include_hidden")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, offset, err := parsePagination(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	streams, err := a.c.Store.Streams(r.Context(), store.StreamFilter{
		ListIDs:       listIDs,
		Kind:          kind,
		CategoryID:    catID,
		FavoritesOnly: favOnly,
		IncludeHidden: includeHidden,
		Limit:         limit,
		Offset:        offset,
	})
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	out := make([]streamDTO, len(streams))
	for i, s := range streams {
		out[i] = toStreamDTO(s)
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *api) handleSeriesList(w http.ResponseWriter, r *http.Request) {
	catID, err := parseQueryInt64(r, "category_id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	listIDs, err := parseQueryListIDs(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	favOnly, err := parseQueryBool(r, "favorites")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	includeHidden, err := parseQueryBool(r, "include_hidden")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, offset, err := parsePagination(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	items, err := a.c.Store.SeriesList(r.Context(), store.SeriesFilter{
		ListIDs:       listIDs,
		CategoryID:    catID,
		FavoritesOnly: favOnly,
		IncludeHidden: includeHidden,
		Limit:         limit,
		Offset:        offset,
	})
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	out := make([]seriesDTO, len(items))
	for i, s := range items {
		out[i] = toSeriesDTO(s)
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *api) handleGetSeries(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	se, err := a.c.Store.GetSeries(r.Context(), id)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	eps, _, err := a.c.Sync.SeriesInfo(r.Context(), id)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	epDTOs := make([]episodeDTO, len(eps))
	for i, e := range eps {
		epDTOs[i] = toEpisodeDTO(e)
	}
	writeJSON(w, http.StatusOK, seriesDetailDTO{
		seriesDTO: toSeriesDTO(se),
		Episodes:  epDTOs,
	})
}

func (a *api) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	var kinds []catalog.Kind
	if raw := strings.TrimSpace(r.URL.Query().Get("kinds")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			k := catalog.Kind(part)
			if !k.Valid() {
				writeError(w, http.StatusBadRequest, "invalid kind in kinds: "+part)
				return
			}
			kinds = append(kinds, k)
		}
	}
	listIDs, err := parseQueryListIDs(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit, offset, err := parsePagination(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if q == "" {
		writeJSON(w, http.StatusOK, []searchHitDTO{})
		return
	}

	hits, err := a.c.Store.Search(r.Context(), q, kinds, listIDs, limit+offset)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	paged := slicePage(hits, limit, offset)
	out := make([]searchHitDTO, len(paged))
	for i, h := range paged {
		out[i] = searchHitDTO{
			Kind:   h.Kind,
			ID:     h.ID,
			ListID: h.ListID,
			Name:   h.Name,
			Logo:   h.Logo,
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *api) handlePatchCategory(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var in patchInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	err = a.c.Store.PatchCategory(r.Context(), id, store.Patch{
		CustomName: in.CustomName,
		Hidden:     in.Hidden,
		SortOrder:  in.SortOrder,
	})
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (a *api) handlePatchStream(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var in patchInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	err = a.c.Store.PatchStream(r.Context(), id, store.Patch{
		CustomName: in.CustomName,
		Hidden:     in.Hidden,
		Favorite:   in.Favorite,
	})
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (a *api) handlePatchSeries(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var in patchInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	err = a.c.Store.PatchSeries(r.Context(), id, store.Patch{
		CustomName: in.CustomName,
		Hidden:     in.Hidden,
		Favorite:   in.Favorite,
	})
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (a *api) handleGetStreamSettings(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := a.c.Store.GetStream(r.Context(), id); err != nil {
		a.writeMappedError(w, err)
		return
	}
	cs, err := a.c.Store.ChannelSettings(r.Context(), id)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	dto := channelSettingsDTO{StreamID: id}
	if cs.Delay != nil {
		secs := cs.Delay.Seconds()
		dto.DelaySeconds = &secs
	}
	writeJSON(w, http.StatusOK, dto)
}

func (a *api) handlePutStreamSettings(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var in struct {
		DelaySeconds *float64 `json:"delay_seconds"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	var delay *time.Duration
	if in.DelaySeconds != nil {
		if math.IsNaN(*in.DelaySeconds) || math.IsInf(*in.DelaySeconds, 0) || *in.DelaySeconds < 0 {
			writeError(w, http.StatusBadRequest, "delay_seconds must be a non-negative finite number")
			return
		}
		d := time.Duration(*in.DelaySeconds * float64(time.Second))
		delay = &d
	}
	if err := a.c.Store.PutChannelSettings(r.Context(), catalog.ChannelSettings{
		StreamID: id,
		Delay:    delay,
	}); err != nil {
		a.writeMappedError(w, err)
		return
	}
	dto := channelSettingsDTO{StreamID: id}
	if delay != nil {
		secs := delay.Seconds()
		dto.DelaySeconds = &secs
	}
	writeJSON(w, http.StatusOK, dto)
}
