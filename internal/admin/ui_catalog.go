package admin

import (
	"cmp"
	"context"
	"errors"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

type ttlOption struct {
	Value    string
	Label    string
	Selected bool
}

type categoryItemView struct {
	Category catalog.Category
	ListName string
	Count    int
}

type streamRowView struct {
	Stream          catalog.Stream
	ListName        string
	KindLabel       string
	Initials        string
	DelayValue      string
	DefaultDelaySec string
	TTLOptions      []ttlOption
}

type seriesRowView struct {
	Series   catalog.Series
	ListName string
	Initials string
}

type catalogItemsData struct {
	ListID           catalog.ListID
	Kind             catalog.Kind
	KindLabel        string
	CategoryID       int64
	SelectedCategory *catalog.Category
	IncludeHidden    bool
	View             string
	PageSize         int
	Offset           int
	NextOffset       int
	HasMore          bool
	Streams          []streamRowView
	Series           []seriesRowView
}

type catalogWorkspaceData struct {
	Lists         []catalog.List
	ListID        catalog.ListID
	Kind          catalog.Kind
	CategoryID    int64
	IncludeHidden bool
	View          string
	Categories    []categoryItemView
	Items         catalogItemsData
}

type searchHitView struct {
	IsSeries bool
	Stream   streamRowView
	Series   seriesRowView
}

type catalogSearchData struct {
	Query      string
	ListID     catalog.ListID
	Kind       catalog.Kind
	View       string
	Offset     int
	NextOffset int
	HasMore    bool
	Items      []searchHitView
}

type catalogPageData struct {
	pageMeta
	Lists         []catalog.List
	ListID        catalog.ListID
	Kind          catalog.Kind
	IncludeHidden bool
	View          string
	Query         string
	Workspace     catalogWorkspaceData
	Search        catalogSearchData
}

type seasonGroupView struct {
	Season   int
	Episodes []catalog.Episode
}

type seriesDetailView struct {
	SeriesID   int64
	Seasons    []seasonGroupView
	TTLOptions []ttlOption
}

func kindLabel(k catalog.Kind) string {
	switch k {
	case catalog.KindLive:
		return "Live"
	case catalog.KindMovie:
		return "Film"
	case catalog.KindSeries:
		return "Serie"
	default:
		return string(k)
	}
}

func (u *uiHandler) ttlOptions() []ttlOption {
	def := u.c.Config.VODPrefetchTTL
	opts := []ttlOption{
		{Value: "24", Label: "24 ore", Selected: def == 24*time.Hour},
		{Value: "72", Label: "3 giorni", Selected: def == 72*time.Hour},
		{Value: "168", Label: "1 settimana", Selected: def == 168*time.Hour},
		{Value: "0", Label: "nessuna scadenza", Selected: def == 0},
	}
	matched := false
	for _, o := range opts {
		if o.Selected {
			matched = true
			break
		}
	}
	if !matched && def > 0 {
		hours := strconv.FormatFloat(def.Hours(), 'f', -1, 64)
		opts = append([]ttlOption{{
			Value:    hours,
			Label:    "Default (" + fmtDuration(def) + ")",
			Selected: true,
		}}, opts...)
	}
	return opts
}

func parseCatalogView(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "grid") {
		return "grid"
	}
	return "list"
}

func parseCatalogParams(r *http.Request) (listID catalog.ListID, kind catalog.Kind, categoryID int64, includeHidden bool, offset int) {
	q := r.URL.Query()
	if raw := strings.TrimSpace(q.Get("list_id")); raw != "" {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 {
			listID = catalog.ListID(id)
		}
	}
	kind = catalog.Kind(strings.TrimSpace(q.Get("kind")))
	if !kind.Valid() {
		kind = catalog.KindLive
	}
	if raw := strings.TrimSpace(q.Get("category_id")); raw != "" {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id >= 0 {
			categoryID = id
		}
	}
	if ok, valid := parseFormBool(q.Get("include_hidden")); valid {
		includeHidden = ok
	}
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
			offset = v
		}
	}
	return listID, kind, categoryID, includeHidden, offset
}

func (u *uiHandler) handleCatalogPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	listID, kind, categoryID, includeHidden, _ := parseCatalogParams(r)
	view := parseCatalogView(r.URL.Query().Get("view"))
	query := strings.TrimSpace(r.URL.Query().Get("q"))

	lists, err := u.c.Store.Lists(ctx)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}

	data := catalogPageData{
		pageMeta: pageMeta{
			Title:     "Catalogo",
			Nav:       "catalog",
			Version:   u.version,
			PlayerURL: u.playerURL,
		},
		Lists:         lists,
		ListID:        listID,
		Kind:          kind,
		IncludeHidden: includeHidden,
		View:          view,
		Query:         query,
	}

	if query != "" {
		s, err := u.buildSearchData(ctx, query, 0)
		if err != nil {
			u.writeMappedUIError(w, r, err)
			return
		}
		s.View = view
		data.Search = s
	} else {
		ws, err := u.buildCatalogWorkspace(ctx, lists, listID, kind, categoryID, includeHidden)
		if err != nil {
			u.writeMappedUIError(w, r, err)
			return
		}
		ws.View = view
		ws.Items.View = view
		data.Workspace = ws
	}

	u.render(w, "catalog_page", data)
}

func (u *uiHandler) handleUICatalogBrowse(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	listID, kind, categoryID, includeHidden, _ := parseCatalogParams(r)
	view := parseCatalogView(r.URL.Query().Get("view"))
	lists, err := u.c.Store.Lists(ctx)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	ws, err := u.buildCatalogWorkspace(ctx, lists, listID, kind, categoryID, includeHidden)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	ws.View = view
	ws.Items.View = view
	u.render(w, "catalog_workspace", ws)
}

func (u *uiHandler) handleUICatalogItems(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	listID, kind, categoryID, includeHidden, offset := parseCatalogParams(r)
	view := parseCatalogView(r.URL.Query().Get("view"))
	lists, err := u.c.Store.Lists(ctx)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	items, err := u.buildCatalogItems(ctx, lists, listID, kind, categoryID, includeHidden, offset)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	items.View = view
	if r.URL.Query().Get("append") == "1" {
		u.render(w, "catalog_items_rows", items)
		return
	}
	u.render(w, "catalog_items_panel", items)
}

func (u *uiHandler) handleUICatalogSearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		u.handleUICatalogBrowse(w, r)
		return
	}
	_, _, _, _, offset := parseCatalogParams(r)
	view := parseCatalogView(r.URL.Query().Get("view"))
	data, err := u.buildSearchData(ctx, q, offset)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	data.View = view
	if r.URL.Query().Get("append") == "1" {
		u.render(w, "catalog_search_rows", data)
		return
	}
	u.render(w, "catalog_search_panel", data)
}

func (u *uiHandler) buildCatalogWorkspace(ctx context.Context, lists []catalog.List, listID catalog.ListID, kind catalog.Kind, categoryID int64, includeHidden bool) (catalogWorkspaceData, error) {
	listNames := listNameMap(lists)
	var listIDs []catalog.ListID
	if listID > 0 {
		listIDs = []catalog.ListID{listID}
	}

	// The sidebar always lists hidden categories too: that is where they are shown again.
	cats, err := u.c.Store.Categories(ctx, store.CategoryFilter{
		ListIDs:       listIDs,
		Kind:          kind,
		IncludeHidden: true,
	})
	if err != nil {
		return catalogWorkspaceData{}, err
	}

	counts, _ := u.c.Store.CategoryCounts(ctx, listIDs)
	sort.SliceStable(cats, func(i, j int) bool { // provider order, as the TVs see it
		if cats[i].ListID != cats[j].ListID {
			return cats[i].ListID < cats[j].ListID
		}
		return cats[i].ID < cats[j].ID
	})
	catViews := make([]categoryItemView, len(cats))
	for i, c := range cats {
		catViews[i] = categoryItemView{
			Category: c,
			ListName: listNames[c.ListID],
			Count:    counts[c.ID],
		}
	}

	items, err := u.buildCatalogItems(ctx, lists, listID, kind, categoryID, includeHidden, 0)
	if err != nil {
		return catalogWorkspaceData{}, err
	}

	return catalogWorkspaceData{
		Lists:         lists,
		ListID:        listID,
		Kind:          kind,
		CategoryID:    categoryID,
		IncludeHidden: includeHidden,
		Categories:    catViews,
		Items:         items,
	}, nil
}

func (u *uiHandler) buildCatalogItems(ctx context.Context, lists []catalog.List, listID catalog.ListID, kind catalog.Kind, categoryID int64, includeHidden bool, offset int) (catalogItemsData, error) {
	listNames := listNameMap(lists)
	var listIDs []catalog.ListID
	if listID > 0 {
		listIDs = []catalog.ListID{listID}
	}

	var selectedCat *catalog.Category
	if categoryID > 0 {
		cats, err := u.c.Store.Categories(ctx, store.CategoryFilter{
			ListIDs:       listIDs,
			Kind:          kind,
			IncludeHidden: true,
		})
		if err != nil {
			return catalogItemsData{}, err
		}
		for i := range cats {
			if cats[i].ID == categoryID {
				cp := cats[i]
				selectedCat = &cp
				break
			}
		}
	}

	data := catalogItemsData{
		ListID:           listID,
		Kind:             kind,
		KindLabel:        kindLabel(kind),
		CategoryID:       categoryID,
		SelectedCategory: selectedCat,
		IncludeHidden:    includeHidden,
		PageSize:         catalogPageSize,
		Offset:           offset,
		NextOffset:       offset + catalogPageSize,
	}

	if kind == catalog.KindSeries {
		items, err := u.c.Store.SeriesList(ctx, store.SeriesFilter{
			ListIDs:       listIDs,
			CategoryID:    categoryID,
			IncludeHidden: includeHidden,
			Limit:         catalogPageSize + 1,
			Offset:        offset,
		})
		if err != nil {
			return catalogItemsData{}, err
		}
		if len(items) > catalogPageSize {
			data.HasMore = true
			items = items[:catalogPageSize]
		}
		rows := make([]seriesRowView, len(items))
		for i, se := range items {
			rows[i] = buildSeriesRow(se, listNames)
		}
		data.Series = rows
		return data, nil
	}

	streams, err := u.c.Store.Streams(ctx, store.StreamFilter{
		ListIDs:       listIDs,
		Kind:          kind,
		CategoryID:    categoryID,
		IncludeHidden: includeHidden,
		Limit:         catalogPageSize + 1,
		Offset:        offset,
	})
	if err != nil {
		return catalogItemsData{}, err
	}
	if len(streams) > catalogPageSize {
		data.HasMore = true
		streams = streams[:catalogPageSize]
	}
	rows := make([]streamRowView, len(streams))
	ttlOpts := u.ttlOptions()
	for i, st := range streams {
		row, err := u.buildStreamRow(ctx, st, listNames, ttlOpts)
		if err != nil {
			return catalogItemsData{}, err
		}
		rows[i] = row
	}
	data.Streams = rows
	return data, nil
}

func (u *uiHandler) buildSearchData(ctx context.Context, q string, offset int) (catalogSearchData, error) {
	lists, err := u.c.Store.Lists(ctx)
	if err != nil {
		return catalogSearchData{}, err
	}
	listNames := listNameMap(lists)

	hits, err := u.c.Store.Search(ctx, q, nil, nil, offset+catalogPageSize+1)
	if err != nil {
		return catalogSearchData{}, err
	}
	hasMore := false
	if len(hits) > offset+catalogPageSize {
		hasMore = true
		hits = hits[:offset+catalogPageSize]
	}
	if offset >= len(hits) {
		hits = nil
	} else {
		hits = hits[offset:]
	}

	ttlOpts := u.ttlOptions()
	items := make([]searchHitView, 0, len(hits))
	for _, h := range hits {
		if h.Kind == catalog.KindSeries {
			se, err := u.c.Store.GetSeries(ctx, h.ID)
			if err != nil {
				continue
			}
			items = append(items, searchHitView{
				IsSeries: true,
				Series:   buildSeriesRow(se, listNames),
			})
		} else {
			st, err := u.c.Store.GetStream(ctx, h.ID)
			if err != nil {
				continue
			}
			row, err := u.buildStreamRow(ctx, st, listNames, ttlOpts)
			if err != nil {
				return catalogSearchData{}, err
			}
			items = append(items, searchHitView{
				IsSeries: false,
				Stream:   row,
			})
		}
	}

	return catalogSearchData{
		Query:      q,
		Offset:     offset,
		NextOffset: offset + catalogPageSize,
		HasMore:    hasMore,
		Items:      items,
	}, nil
}

func (u *uiHandler) buildStreamRow(ctx context.Context, st catalog.Stream, listNames map[catalog.ListID]string, ttlOpts []ttlOption) (streamRowView, error) {
	delayVal := ""
	if st.Kind == catalog.KindLive {
		cs, err := u.c.Store.ChannelSettings(ctx, st.ID)
		if err != nil {
			return streamRowView{}, err
		}
		if cs.Delay != nil {
			delayVal = strconv.FormatFloat(cs.Delay.Seconds(), 'f', -1, 64)
		}
	}
	disp := st.Name
	if st.CustomName != "" {
		disp = st.CustomName
	}
	return streamRowView{
		Stream:          st,
		ListName:        listNames[st.ListID],
		KindLabel:       kindLabel(st.Kind),
		Initials:        itemInitials(disp),
		DelayValue:      delayVal,
		DefaultDelaySec: strconv.FormatFloat(u.c.Config.LiveDelay.Seconds(), 'f', -1, 64),
		TTLOptions:      ttlOpts,
	}, nil
}

func buildSeriesRow(se catalog.Series, listNames map[catalog.ListID]string) seriesRowView {
	disp := se.Name
	if se.CustomName != "" {
		disp = se.CustomName
	}
	return seriesRowView{
		Series:   se,
		ListName: listNames[se.ListID],
		Initials: itemInitials(disp),
	}
}

func (u *uiHandler) handleUICatalogSeriesDetail(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	eps, _, err := u.c.Sync.SeriesInfo(r.Context(), id)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}

	bySeason := make(map[int][]catalog.Episode)
	var seasonNums []int
	for _, ep := range eps {
		if _, exists := bySeason[ep.Season]; !exists {
			seasonNums = append(seasonNums, ep.Season)
		}
		bySeason[ep.Season] = append(bySeason[ep.Season], ep)
	}
	slices.Sort(seasonNums)

	seasons := make([]seasonGroupView, 0, len(seasonNums))
	for _, snum := range seasonNums {
		seps := bySeason[snum]
		slices.SortFunc(seps, func(x, y catalog.Episode) int {
			if c := cmp.Compare(x.Number, y.Number); c != 0 {
				return c
			}
			return cmp.Compare(x.ID, y.ID)
		})
		seasons = append(seasons, seasonGroupView{
			Season:   snum,
			Episodes: seps,
		})
	}

	u.render(w, "catalog_series_detail", seriesDetailView{
		SeriesID:   id,
		Seasons:    seasons,
		TTLOptions: u.ttlOptions(),
	})
}

func parsePatchForm(r *http.Request) store.Patch {
	var p store.Patch
	if _, ok := r.Form["custom_name"]; ok {
		v := r.FormValue("custom_name")
		p.CustomName = &v
	}
	if _, ok := r.Form["hidden"]; ok {
		if b, valid := parseFormBool(r.FormValue("hidden")); valid {
			p.Hidden = &b
		}
	}
	if _, ok := r.Form["favorite"]; ok {
		if b, valid := parseFormBool(r.FormValue("favorite")); valid {
			p.Favorite = &b
		}
	}
	return p
}

func (u *uiHandler) handleUIPatchCategory(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	p := parsePatchForm(r)
	if err := u.c.Store.PatchCategory(r.Context(), id, p); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}

	var listID catalog.ListID
	if lid, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("list_id")), 10, 64); err == nil && lid > 0 {
		listID = catalog.ListID(lid)
	}
	kind := catalog.Kind(strings.TrimSpace(r.FormValue("kind")))
	if !kind.Valid() {
		kind = catalog.KindLive
	}
	incHidden, _ := parseFormBool(r.FormValue("include_hidden"))
	view := parseCatalogView(r.FormValue("view"))

	lists, err := u.c.Store.Lists(r.Context())
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	ws, err := u.buildCatalogWorkspace(r.Context(), lists, listID, kind, id, incHidden)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	ws.View = view
	ws.Items.View = view
	u.render(w, "catalog_workspace", ws)
}

func (u *uiHandler) handleUIPatchStream(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	if err := u.c.Store.PatchStream(r.Context(), id, parsePatchForm(r)); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	st, err := u.c.Store.GetStream(r.Context(), id)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	lists, err := u.c.Store.Lists(r.Context())
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	row, err := u.buildStreamRow(r.Context(), st, listNameMap(lists), u.ttlOptions())
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "catalog_stream_row", row)
}

func (u *uiHandler) handleUIPatchSeries(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	if err := u.c.Store.PatchSeries(r.Context(), id, parsePatchForm(r)); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	se, err := u.c.Store.GetSeries(r.Context(), id)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	lists, err := u.c.Store.Lists(r.Context())
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "catalog_series_row", buildSeriesRow(se, listNameMap(lists)))
}

func (u *uiHandler) handleUIStreamSettings(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	var delay *time.Duration
	if raw := strings.TrimSpace(r.FormValue("delay_seconds")); raw != "" {
		secs, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(secs) || math.IsInf(secs, 0) || secs < 0 {
			u.writeFlashError(w, r, http.StatusBadRequest, "il ritardo deve essere un numero non negativo")
			return
		}
		d := time.Duration(secs * float64(time.Second))
		delay = &d
	}
	if err := u.c.Store.PutChannelSettings(r.Context(), catalog.ChannelSettings{
		StreamID: id,
		Delay:    delay,
	}); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	st, err := u.c.Store.GetStream(r.Context(), id)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	lists, err := u.c.Store.Lists(r.Context())
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	row, err := u.buildStreamRow(r.Context(), st, listNameMap(lists), u.ttlOptions())
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "catalog_stream_row", row)
}

func (u *uiHandler) handleUIVODPrefetch(w http.ResponseWriter, r *http.Request) {
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	ttl := u.c.Config.VODPrefetchTTL
	if raw := strings.TrimSpace(r.FormValue("ttl_hours")); raw != "" {
		h, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(h) || math.IsInf(h, 0) || h < 0 {
			u.writeFlashError(w, r, http.StatusBadRequest, "durata cache non valida")
			return
		}
		if h == 0 {
			ttl = 0
		} else {
			ttl = time.Duration(h * float64(time.Hour))
		}
	}

	kind := strings.TrimSpace(r.FormValue("kind"))
	switch kind {
	case "movie":
		id, err := strconv.ParseInt(r.FormValue("id"), 10, 64)
		if err != nil || id <= 0 {
			u.writeFlashError(w, r, http.StatusBadRequest, "id film non valido")
			return
		}
		if _, err := u.a.prefetchMovie(r.Context(), id, ttl); err != nil {
			if errors.Is(err, errInvalidPrefetch) {
				u.writeFlashError(w, r, http.StatusBadRequest, "lo stream non è un film")
				return
			}
			u.writeMappedUIError(w, r, err)
			return
		}
		u.renderStatus(w, http.StatusAccepted, "prefetch_status", struct{ Count int }{Count: 1})

	case "episode":
		id, err := strconv.ParseInt(r.FormValue("id"), 10, 64)
		if err != nil || id <= 0 {
			u.writeFlashError(w, r, http.StatusBadRequest, "id episodio non valido")
			return
		}
		if _, err := u.a.prefetchEpisode(r.Context(), id, ttl); err != nil {
			u.writeMappedUIError(w, r, err)
			return
		}
		u.renderStatus(w, http.StatusAccepted, "prefetch_status", struct{ Count int }{Count: 1})

	case "season":
		seriesID, err1 := strconv.ParseInt(r.FormValue("series_id"), 10, 64)
		season, err2 := strconv.Atoi(r.FormValue("season"))
		if err1 != nil || seriesID <= 0 || err2 != nil || season < 0 {
			u.writeFlashError(w, r, http.StatusBadRequest, "series_id e stagione non validi")
			return
		}
		queued, err := u.a.prefetchSeason(r.Context(), seriesID, season, ttl)
		if err != nil {
			u.writeMappedUIError(w, r, err)
			return
		}
		u.renderStatus(w, http.StatusAccepted, "prefetch_status", struct{ Count int }{Count: len(queued)})

	default:
		u.writeFlashError(w, r, http.StatusBadRequest, "tipo download non valido")
	}
}

// listNameMap maps list IDs to names; with a single list the names stay empty (nothing to tell apart).
func listNameMap(lists []catalog.List) map[catalog.ListID]string {
	if len(lists) <= 1 {
		return map[catalog.ListID]string{}
	}
	m := make(map[catalog.ListID]string, len(lists))
	for _, l := range lists {
		m[l.ID] = l.Name
	}
	return m
}
