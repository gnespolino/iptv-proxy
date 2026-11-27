package xtream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/dedup"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

// favoritesCategoryID is the virtual "★ Preferiti" category (0 and negatives break many clients).
const favoritesCategoryID int64 = 999999999

// scope is what a profile can see in one request.
type scope struct {
	p      catalog.Profile
	lists  map[catalog.ListID]catalog.List
	ids    []catalog.ListID
	hidden map[int64]bool            // categories hidden in the catalog (always excluded)
	cats   catalog.ProfileCategories // the profile's own choice, on top of hidden
}

// allowCat reports whether the profile may see items of category id.
func (sc scope) allowCat(id int64) bool { return !sc.hidden[id] && sc.cats.Allows(id) }

func (h *handler) scope(ctx context.Context, p catalog.Profile) (scope, error) {
	all, err := h.d.Store.Lists(ctx)
	if err != nil {
		return scope{}, err
	}
	sc := scope{p: p, lists: map[catalog.ListID]catalog.List{}}
	for _, l := range all {
		if l.Enabled && inLists(l.ID, p.ListIDs) {
			sc.lists[l.ID] = l
			sc.ids = append(sc.ids, l.ID)
		}
	}
	sort.Slice(sc.ids, func(i, j int) bool { return sc.ids[i] < sc.ids[j] })
	if sc.hidden, err = h.d.Store.HiddenCategoryIDs(ctx, sc.ids); err != nil {
		return scope{}, err
	}
	if sc.cats, err = h.d.Store.ProfileCategories(ctx, p.ID); err != nil {
		return scope{}, err
	}
	return sc, nil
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

func (h *handler) playerAPI(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, st := h.profile(r, q.Get("username"), q.Get("password"))
	switch st {
	case http.StatusTooManyRequests:
		http.Error(w, "too many failed attempts", http.StatusTooManyRequests)
		return
	case http.StatusUnauthorized:
		writeJSON(w, r, map[string]any{"user_info": map[string]any{"auth": 0}})
		return
	}
	ctx := r.Context()
	sc, err := h.scope(ctx, p)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	switch q.Get("action") {
	case "":
		h.account(w, r, sc)
	case "get_live_categories":
		h.categories(w, r, sc, catalog.KindLive)
	case "get_vod_categories":
		h.categories(w, r, sc, catalog.KindMovie)
	case "get_series_categories":
		h.categories(w, r, sc, catalog.KindSeries)
	case "get_live_streams":
		h.streams(w, r, sc, catalog.KindLive, q.Get("category_id"))
	case "get_vod_streams":
		h.streams(w, r, sc, catalog.KindMovie, q.Get("category_id"))
	case "get_series":
		h.seriesList(w, r, sc, q.Get("category_id"))
	case "get_series_info":
		h.seriesInfo(w, r, sc, q.Get("series_id"))
	case "get_vod_info":
		h.vodInfo(w, r, sc, q.Get("vod_id"))
	case "get_short_epg":
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit <= 0 {
			limit = 4
		}
		h.epg(w, r, sc, q.Get("stream_id"), func(s catalog.Stream) (json.RawMessage, error) {
			return h.d.EPG.ShortEPG(ctx, s, limit)
		})
	case "get_simple_data_table":
		h.epg(w, r, sc, q.Get("stream_id"), func(s catalog.Stream) (json.RawMessage, error) {
			return h.d.EPG.SimpleDataTable(ctx, s)
		})
	default:
		writeJSON(w, r, []any{})
	}
}

func (h *handler) account(w http.ResponseWriter, r *http.Request, sc scope) {
	now := h.d.Now()
	host, port := requestHost(r)
	maxConns := 0
	for _, id := range sc.ids {
		if h.d.Arbiter != nil {
			maxConns += h.d.Arbiter.Capacity(id)
		}
	}
	active := 0
	if h.d.Live != nil {
		for _, s := range h.d.Live.Sessions() {
			for _, c := range s.Subscribers {
				if c.ProfileID == sc.p.ID {
					active++
				}
			}
		}
	}
	writeJSON(w, r, map[string]any{
		"user_info": map[string]any{
			"username": sc.p.Username, "password": sc.p.Password, "message": "", "auth": 1, "status": "Active",
			"exp_date": nil, "is_trial": "0", "active_cons": strconv.Itoa(active),
			"created_at":      strconv.FormatInt(now.Add(-24*3600e9).Unix(), 10),
			"max_connections": strconv.Itoa(max(maxConns, 1)), "allowed_output_formats": []string{"ts"},
		},
		"server_info": map[string]any{
			"url": host, "port": port, "https_port": "", "server_protocol": "http", "rtmp_port": "",
			"timezone": "Europe/Rome", "timestamp_now": now.Unix(), "time_now": now.In(h.loc).Format("2006-01-02 15:04:05"),
			"process": true,
		},
	})
}

func (h *handler) liveDedupView(ctx context.Context, sc scope, preloaded []catalog.Stream) (dedup.ProfileView, bool, error) {
	ds, err := h.d.Store.GetDedupSettings(ctx)
	if err != nil || !ds.Enabled {
		return dedup.ProfileView{}, false, err
	}
	groups, err := h.d.Store.DedupGroups(ctx)
	if err != nil || len(groups) == 0 {
		return dedup.ProfileView{}, false, err
	}
	all := preloaded
	if all == nil {
		all, err = h.d.Store.Streams(ctx, store.StreamFilter{ListIDs: sc.ids, Kind: catalog.KindLive})
		if err != nil {
			return dedup.ProfileView{}, false, err
		}
	}
	visible := make([]catalog.Stream, 0, len(all))
	for _, s := range all {
		if sc.allowCat(s.CategoryID) {
			visible = append(visible, s)
		}
	}
	return dedup.BuildProfileView(groups, visible, nil), true, nil
}

func (h *handler) hasFavorites(ctx context.Context, sc scope, kind catalog.Kind) bool {
	if kind == catalog.KindSeries {
		s, err := h.d.Store.SeriesList(ctx, store.SeriesFilter{ListIDs: sc.ids, FavoritesOnly: true})
		for _, x := range s {
			if err == nil && sc.allowCat(x.CategoryID) {
				return true
			}
		}
		return false
	}
	if kind == catalog.KindLive {
		if pv, ok, err := h.liveDedupView(ctx, sc, nil); err == nil && ok && len(pv.RepFavorites) > 0 {
			return true
		}
	}
	s, err := h.d.Store.Streams(ctx, store.StreamFilter{ListIDs: sc.ids, Kind: kind, FavoritesOnly: true})
	for _, x := range s {
		if err == nil && sc.allowCat(x.CategoryID) {
			return true
		}
	}
	return false
}

func (h *handler) categories(w http.ResponseWriter, r *http.Request, sc scope, kind catalog.Kind) {
	ctx := r.Context()
	cats, err := h.d.Store.Categories(ctx, store.CategoryFilter{ListIDs: sc.ids, Kind: kind})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sort.SliceStable(cats, func(i, j int) bool {
		if cats[i].ListID != cats[j].ListID {
			return cats[i].ListID < cats[j].ListID
		}
		if cats[i].SortOrder != cats[j].SortOrder {
			return cats[i].SortOrder < cats[j].SortOrder
		}
		return cats[i].ID < cats[j].ID // our IDs follow the provider's order (first sync)
	})
	out := make([]map[string]any, 0, len(cats)+1)
	if len(sc.ids) > 0 && h.hasFavorites(ctx, sc, kind) {
		out = append(out, map[string]any{"category_id": idStr(favoritesCategoryID), "category_name": "★ Preferiti", "parent_id": 0})
	}
	for _, c := range cats {
		if !sc.allowCat(c.ID) {
			continue
		}
		out = append(out, map[string]any{"category_id": idStr(c.ID), "category_name": sc.catName(c), "parent_id": 0})
	}
	writeJSON(w, r, out)
}

// jsonArray streams a JSON array element by element.
type jsonArray struct {
	w     io.Writer
	n     int
	err   error
	close func()
}

func newJSONArray(w http.ResponseWriter, r *http.Request) *jsonArray {
	w.Header().Set("Content-Type", "application/json")
	out, done := compressed(w, r)
	a := &jsonArray{w: out, close: done}
	_, a.err = io.WriteString(out, "[")
	return a
}

func (a *jsonArray) add(o obj) {
	if a.err != nil {
		return
	}
	b, err := json.Marshal(o)
	if err != nil {
		return
	}
	if a.n > 0 {
		_, a.err = io.WriteString(a.w, ",")
	}
	if a.err == nil {
		_, a.err = a.w.Write(b)
	}
	a.n++
}

func (a *jsonArray) finish() {
	if a.err == nil {
		_, _ = io.WriteString(a.w, "]")
	}
	a.close()
}

func parseID(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func catIDValue(id int64) any {
	if id == 0 {
		return ""
	}
	return idStr(id)
}

func (h *handler) streams(w http.ResponseWriter, r *http.Request, sc scope, kind catalog.Kind, catParam string) {
	f := store.StreamFilter{ListIDs: sc.ids, Kind: kind}
	if cid := parseID(catParam); cid == favoritesCategoryID {
		f.FavoritesOnly = true
	} else if cid > 0 {
		f.CategoryID = cid
	}
	if len(sc.ids) == 0 {
		writeJSON(w, r, []any{})
		return
	}

	ctx := r.Context()
	var (
		items     []catalog.Stream
		pv        dedup.ProfileView
		dedupLive bool
		err       error
	)
	if kind == catalog.KindLive {
		ds, derr := h.d.Store.GetDedupSettings(ctx)
		if derr != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if ds.Enabled {
			items, err = h.d.Store.Streams(ctx, store.StreamFilter{ListIDs: sc.ids, Kind: catalog.KindLive})
			if err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			pv, dedupLive, err = h.liveDedupView(ctx, sc, items)
			if err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
		}
	}
	if items == nil {
		items, err = h.d.Store.Streams(ctx, f)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}

	arr := newJSONArray(w, r)
	defer arr.finish()
	n := 0
	for _, s := range items {
		if !sc.allowCat(s.CategoryID) {
			continue
		}
		if dedupLive {
			if pv.Suppressed[s.ID] {
				continue
			}
			if f.FavoritesOnly && !s.Favorite && !pv.RepFavorites[s.ID] {
				continue
			}
			if f.CategoryID != 0 && s.CategoryID != f.CategoryID {
				continue
			}
		}
		n++
		o := decodeObj(scrub(s.Extra, sc.lists[s.ListID]))
		o.set("num", n)
		o.set("name", displayName(s.Name, s.CustomName))
		o.set("stream_id", s.ID)
		o.set("category_id", catIDValue(s.CategoryID))
		o.set("category_ids", []int64{s.CategoryID})
		o.set("direct_source", "")
		if s.Logo != "" {
			o.set("stream_icon", s.Logo)
		}
		if kind == catalog.KindLive {
			o.set("stream_type", "live")
			o.set("epg_channel_id", s.EPGChannelID)
		} else {
			o.set("stream_type", "movie")
			o.set("container_extension", s.ContainerExt)
		}
		arr.add(o)
	}
}

func (h *handler) seriesList(w http.ResponseWriter, r *http.Request, sc scope, catParam string) {
	f := store.SeriesFilter{ListIDs: sc.ids}
	if cid := parseID(catParam); cid == favoritesCategoryID {
		f.FavoritesOnly = true
	} else if cid > 0 {
		f.CategoryID = cid
	}
	if len(sc.ids) == 0 {
		writeJSON(w, r, []any{})
		return
	}
	items, err := h.d.Store.SeriesList(r.Context(), f)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	arr := newJSONArray(w, r)
	defer arr.finish()
	n := 0
	for _, s := range items {
		if !sc.allowCat(s.CategoryID) {
			continue
		}
		n++
		o := decodeObj(scrub(s.Extra, sc.lists[s.ListID]))
		o.set("num", n)
		o.set("name", displayName(s.Name, s.CustomName))
		o.set("series_id", s.ID)
		o.set("category_id", catIDValue(s.CategoryID))
		o.set("category_ids", []int64{s.CategoryID})
		if s.Cover != "" {
			o.set("cover", s.Cover)
		}
		arr.add(o)
	}
}

func (h *handler) seriesInfo(w http.ResponseWriter, r *http.Request, sc scope, idParam string) {
	ctx := r.Context()
	ser, err := h.d.Store.GetSeries(ctx, parseID(idParam))
	if err != nil || !sc.visibleSeries(ser) {
		writeJSON(w, r, map[string]any{})
		return
	}
	eps, raw, err := h.d.Sync.SeriesInfo(ctx, ser.ID)
	if err != nil {
		if !errors.Is(err, upstream.ErrNotSupported) {
			h.log.Warn("series info", "series", ser.ID, "err", err)
		}
		writeJSON(w, r, map[string]any{"seasons": []any{}, "info": map[string]any{"name": displayName(ser.Name, ser.CustomName)}, "episodes": map[string]any{}})
		return
	}
	byUp := make(map[string]catalog.Episode, len(eps))
	for _, e := range eps {
		byUp[e.UpstreamID] = e
	}
	o := decodeObj(scrub(raw, sc.lists[ser.ListID]))
	info := decodeObj(o["info"])
	info.set("name", displayName(ser.Name, ser.CustomName))
	info.set("category_id", catIDValue(ser.CategoryID))
	o.set("info", info)

	var seasons map[string][]obj
	if err := json.Unmarshal(o["episodes"], &seasons); err != nil {
		// Some panels send an array of seasons instead of an object.
		var arr [][]obj
		if json.Unmarshal(o["episodes"], &arr) == nil {
			seasons = map[string][]obj{}
			for i, s := range arr {
				seasons[strconv.Itoa(i+1)] = s
			}
		}
	}
	out := map[string][]obj{}
	for season, list := range seasons {
		for _, ep := range list {
			up := fmt.Sprint(ep.get("id"))
			e, ok := byUp[up]
			if !ok {
				continue
			}
			ep.set("id", idStr(e.ID))
			ep.set("direct_source", "")
			if e.ContainerExt != "" {
				ep.set("container_extension", e.ContainerExt)
			}
			out[season] = append(out[season], ep)
		}
	}
	o.set("episodes", out)
	writeJSON(w, r, o)
}

func (h *handler) vodInfo(w http.ResponseWriter, r *http.Request, sc scope, idParam string) {
	ctx := r.Context()
	s, err := h.d.Store.GetStream(ctx, parseID(idParam))
	if err != nil || s.Kind != catalog.KindMovie || !sc.visibleStream(s) {
		writeJSON(w, r, map[string]any{})
		return
	}
	o := obj{}
	if raw, err := h.d.Sync.VODInfo(ctx, s.ID); err == nil {
		o = decodeObj(scrub(raw, sc.lists[s.ListID]))
	} else if !errors.Is(err, upstream.ErrNotSupported) {
		h.log.Warn("vod info", "stream", s.ID, "err", err)
	}
	if _, ok := o["info"]; !ok {
		o.set("info", map[string]any{"name": displayName(s.Name, s.CustomName), "movie_image": s.Logo})
	}
	md := decodeObj(o["movie_data"])
	md.set("stream_id", s.ID)
	md.set("name", displayName(s.Name, s.CustomName))
	md.set("category_id", catIDValue(s.CategoryID))
	md.set("container_extension", s.ContainerExt)
	md.set("direct_source", "")
	o.set("movie_data", md)
	writeJSON(w, r, o)
}

func (h *handler) epg(w http.ResponseWriter, r *http.Request, sc scope, idParam string, get func(catalog.Stream) (json.RawMessage, error)) {
	s, err := h.d.Store.GetStream(r.Context(), parseID(idParam))
	if err != nil || s.Kind != catalog.KindLive || !sc.visibleStream(s) || h.d.EPG == nil {
		writeJSON(w, r, map[string]any{"epg_listings": []any{}})
		return
	}
	raw, err := get(s)
	if err != nil || len(raw) == 0 {
		writeJSON(w, r, map[string]any{"epg_listings": []any{}})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	out, done := compressed(w, r)
	defer done()
	_, _ = out.Write(scrub(raw, sc.lists[s.ListID]))
}
