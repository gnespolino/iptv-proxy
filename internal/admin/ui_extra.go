package admin

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

// panelClient is who the admin preview counts as: never the same "client" as a TV.
func panelClient(r *http.Request) live.ClientInfo {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return live.ClientInfo{
		ProfileID: -1,
		Name:      "Pannello",
		Addr:      host,
		Capable4K: live.ParseCapable4K(r),
	}
}

func registerExtraUI(mux *http.ServeMux, u *uiHandler) {
	mux.HandleFunc("GET /ui/tally", u.handleTally)
	mux.HandleFunc("GET /play/live/{id}", u.handlePlayLive)
	mux.HandleFunc("GET /play/movie/{id}", u.handlePlayMovie)
	mux.HandleFunc("GET /play/episode/{id}", u.handlePlayEpisode)
	mux.HandleFunc("POST /ui/catalog/categories/{id}/visibility", u.handleUICategoryVisibility)
	mux.HandleFunc("GET /profiles/{id}/categories", u.handleProfileCategoriesPage)
	mux.HandleFunc("POST /ui/profiles/{id}/categories/mode", u.handleUIProfileCategoryMode)
	mux.HandleFunc("POST /ui/profiles/{id}/categories", u.handleUIProfileCategories)
	mux.HandleFunc("GET /ui/profiles/{id}/link", u.handleProfileLink)
}

// ---------- tally ----------

type tallyData struct {
	OnAir bool
	Text  string
}

func (u *uiHandler) handleTally(w http.ResponseWriter, r *http.Request) {
	names := map[string]string{}
	for _, s := range u.c.Live.Sessions() {
		names["live:"+strconv.FormatInt(s.StreamID, 10)] = s.Name
	}
	var parts []string
	snap := u.c.Arbiter.Snapshot()
	ids := make([]catalog.ListID, 0, len(snap))
	for id := range snap {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		for _, h := range snap[id] {
			what := names[h.Key]
			if what == "" {
				what = u.vodName(r, h)
			}
			who := h.Client
			if who == "" {
				who = "download"
			}
			if i := strings.Index(who, " ("); i > 0 {
				who = who[:i]
			}
			parts = append(parts, who+", "+what)
		}
	}
	d := tallyData{OnAir: len(parts) > 0, Text: strings.Join(parts, "; ")}
	u.render(w, "tally", d)
}

func (u *uiHandler) vodName(r *http.Request, h slots.Holder) string {
	key := strings.TrimPrefix(h.Key, "vod:")
	kind, idStr, ok := strings.Cut(key, ":")
	if !ok {
		return h.Purpose
	}
	id, _ := strconv.ParseInt(idStr, 10, 64)
	switch kind {
	case "m":
		if s, err := u.c.Store.GetStream(r.Context(), id); err == nil {
			return displayNameOf(s.Name, s.CustomName)
		}
	case "e":
		if e, ser, err := u.c.Store.GetEpisode(r.Context(), id); err == nil {
			return fmt.Sprintf("%s S%02dE%02d", displayNameOf(ser.Name, ser.CustomName), e.Season, e.Number)
		}
	}
	return "film"
}

func displayNameOf(name, custom string) string {
	if custom != "" {
		return custom
	}
	return name
}

// ---------- preview playback ----------

func busyText(err error) string {
	var be *slots.BusyError
	if errors.As(err, &be) && len(be.Holders) > 0 && be.Holders[0].Client != "" {
		return "Connessione occupata da " + be.Holders[0].Client
	}
	return "Connessione occupata"
}

func (u *uiHandler) handlePlayLive(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	s, err := u.c.Store.GetStream(r.Context(), id)
	if err != nil || s.Kind != catalog.KindLive {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Range") == "bytes=0-0" { // diagnostic probe from app.js: do not open a session
		if len(u.c.Arbiter.Snapshot()[s.ListID]) >= u.c.Arbiter.Capacity(s.ListID) && !u.joinable(s.ID) {
			w.Header().Set("Retry-After", "10")
			http.Error(w, busyText(&slots.BusyError{ListID: s.ListID, Holders: u.c.Arbiter.Snapshot()[s.ListID]}), http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	sub, err := u.c.Live.Subscribe(r.Context(), s, panelClient(r))
	if err != nil {
		if errors.Is(err, slots.ErrBusy) {
			w.Header().Set("Retry-After", "10")
			http.Error(w, busyText(err), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "stream unavailable", http.StatusBadGateway)
		return
	}
	defer sub.Close()
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = sub.WriteTo(r.Context(), w)
}

// joinable reports whether a live session for the stream is already running (the preview joins it for free).
func (u *uiHandler) joinable(streamID int64) bool {
	for _, s := range u.c.Live.Sessions() {
		if s.StreamID == streamID {
			return true
		}
	}
	return false
}

func (u *uiHandler) handlePlayMovie(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	s, err := u.c.Store.GetStream(r.Context(), id)
	if err != nil || s.Kind != catalog.KindMovie {
		http.NotFound(w, r)
		return
	}
	u.c.VOD.ServeMovie(w, r, s, panelClient(r))
}

func (u *uiHandler) handlePlayEpisode(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	e, ser, err := u.c.Store.GetEpisode(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	u.c.VOD.ServeEpisode(w, r, e, ser, panelClient(r))
}

// ---------- catalog: hide/show a category in place ----------

type categoryItemData struct {
	Item          categoryItemView
	ListID        catalog.ListID
	Kind          catalog.Kind
	CategoryID    int64
	IncludeHidden bool
	ShowListName  bool
	Count         int
}

func (u *uiHandler) handleUICategoryVisibility(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	hidden, ok := parseFormBool(r.FormValue("hidden"))
	if !ok {
		u.writeFlashError(w, r, http.StatusBadRequest, "valore hidden non valido")
		return
	}
	if err := u.c.Store.PatchCategory(r.Context(), id, store.Patch{Hidden: &hidden}); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	cats, err := u.c.Store.Categories(r.Context(), store.CategoryFilter{IncludeHidden: true})
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	lists, _ := u.c.Store.Lists(r.Context())
	names := listNameMap(lists)
	d := categoryItemData{ShowListName: len(lists) > 1}
	for _, c := range cats {
		if c.ID == id {
			d.Item = categoryItemView{Category: c, ListName: names[c.ListID]}
		}
	}
	if lid, err := strconv.ParseInt(r.FormValue("list_id"), 10, 64); err == nil {
		d.ListID = catalog.ListID(lid)
	}
	d.Kind = catalog.Kind(r.FormValue("kind"))
	d.CategoryID, _ = strconv.ParseInt(r.FormValue("category_id"), 10, 64)
	d.IncludeHidden, _ = parseFormBool(r.FormValue("include_hidden"))
	if counts, err := u.c.Store.CategoryCounts(r.Context(), nil); err == nil {
		d.Count = counts[id]
	}
	u.render(w, "catalog_category_item", d)
}

// ---------- profiles: which categories each TV sees ----------

type pickItem struct {
	ID       int64
	Name     string
	ListName string
	Count    int
	Visible  bool
	Locked   bool // hidden in the catalog: never visible, whatever the profile says
}

type pickGroup struct {
	Kind    catalog.Kind
	Label   string
	Items   []pickItem
	Visible int
	Total   int
}

type profileCategoriesData struct {
	pageMeta
	Profile      catalog.Profile
	Mode         catalog.CategoryMode
	Groups       []pickGroup
	ShowListName bool
}

func (u *uiHandler) buildProfileCategories(r *http.Request, id int64) (profileCategoriesData, error) {
	ctx := r.Context()
	var prof catalog.Profile
	profiles, err := u.c.Store.Profiles(ctx)
	if err != nil {
		return profileCategoriesData{}, err
	}
	found := false
	for _, p := range profiles {
		if p.ID == id {
			prof, found = p, true
		}
	}
	if !found {
		return profileCategoriesData{}, store.ErrNotFound
	}
	pc, err := u.c.Store.ProfileCategories(ctx, id)
	if err != nil {
		return profileCategoriesData{}, err
	}
	lists, err := u.c.Store.Lists(ctx)
	if err != nil {
		return profileCategoriesData{}, err
	}
	names := listNameMap(lists)
	counts, _ := u.c.Store.CategoryCounts(ctx, prof.ListIDs)
	d := profileCategoriesData{
		pageMeta:     pageMeta{Title: "Categorie di " + prof.Name, Nav: "profiles", Version: u.version, PlayerURL: u.playerURL},
		Profile:      prof,
		Mode:         pc.Mode,
		ShowListName: len(prof.ListIDs) > 1,
	}
	for _, k := range []catalog.Kind{catalog.KindLive, catalog.KindMovie, catalog.KindSeries} {
		cats, err := u.c.Store.Categories(ctx, store.CategoryFilter{ListIDs: prof.ListIDs, Kind: k, IncludeHidden: true})
		if err != nil {
			return profileCategoriesData{}, err
		}
		sort.SliceStable(cats, func(i, j int) bool {
			if cats[i].ListID != cats[j].ListID {
				return cats[i].ListID < cats[j].ListID
			}
			return cats[i].ID < cats[j].ID
		})
		g := pickGroup{Kind: k, Label: kindLabel(k)}
		for _, c := range cats {
			it := pickItem{ID: c.ID, Name: displayNameOf(c.Name, c.CustomName), ListName: names[c.ListID],
				Count: counts[c.ID], Locked: c.Hidden}
			it.Visible = !c.Hidden && pc.Allows(c.ID)
			if it.Visible {
				g.Visible++
			}
			if !it.Locked {
				g.Total++
			}
			g.Items = append(g.Items, it)
		}
		d.Groups = append(d.Groups, g)
	}
	return d, nil
}

func (u *uiHandler) handleProfileCategoriesPage(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	d, err := u.buildProfileCategories(r, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	u.render(w, "profile_categories_page", d)
}

func (u *uiHandler) handleUIProfileCategoryMode(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	mode := catalog.CategoryMode(r.FormValue("mode"))
	// Switching mode must not change what the TV sees now, only how new categories are treated:
	// rebuild the list as the complement of the old one.
	before, err := u.buildProfileCategories(r, id)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	if before.Mode == mode {
		u.render(w, "profile_categories_panel", before)
		return
	}
	if err := u.c.Store.SetProfileCategoryMode(r.Context(), id, mode); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	var keep []int64
	for _, g := range before.Groups {
		for _, it := range g.Items {
			if it.Locked {
				continue
			}
			if (mode == catalog.CategoriesSelected) == it.Visible {
				keep = append(keep, it.ID) // selected: the visible ones; all: the excluded ones
			}
		}
	}
	if err := u.c.Store.SetProfileCategories(r.Context(), id, keep, true); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	d, err := u.buildProfileCategories(r, id)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "profile_categories_panel", d)
}

// handleUIProfileCategories sets categories visible or not for the profile.
// Form: visible=1|0 and category_id (one) or category_ids (comma separated).
func (u *uiHandler) handleUIProfileCategories(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	visible, ok := parseFormBool(r.FormValue("visible"))
	if !ok {
		u.writeFlashError(w, r, http.StatusBadRequest, "valore visible non valido")
		return
	}
	var ids []int64
	raw := r.FormValue("category_ids")
	if raw == "" {
		raw = r.FormValue("category_id")
	}
	for _, s := range strings.Split(raw, ",") {
		if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil && n > 0 {
			ids = append(ids, n)
		}
	}
	pc, err := u.c.Store.ProfileCategories(r.Context(), id)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	// The list means "excluded" in mode all and "included" in mode selected.
	listed := visible == (pc.Mode == catalog.CategoriesSelected)
	if err := u.c.Store.SetProfileCategories(r.Context(), id, ids, listed); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	d, err := u.buildProfileCategories(r, id)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "profile_categories_counts", d)
}

// handleProfileLink returns one ready-to-paste URL of a profile, password included. It is fetched on click
// (never embedded in the page): what = m3u_live | m3u_all | epg | server.
func (u *uiHandler) handleProfileLink(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	profiles, err := u.c.Store.Profiles(r.Context())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var prof *catalog.Profile
	for i := range profiles {
		if profiles[i].ID == id {
			prof = &profiles[i]
		}
	}
	if prof == nil {
		http.NotFound(w, r)
		return
	}
	serverURL, _, lanURL := u.streamEndpoints(r)
	base := serverURL
	if lanURL != "" {
		base = lanURL
	}
	user, pass := url.PathEscape(prof.Username), url.PathEscape(prof.Password)
	var link string
	switch r.URL.Query().Get("what") {
	case "m3u_live":
		link = fmt.Sprintf("%s/playlist/%s/%s.m3u?kinds=live", base, user, pass)
	case "m3u_all":
		link = fmt.Sprintf("%s/playlist/%s/%s.m3u", base, user, pass)
	case "epg":
		link = fmt.Sprintf("%s/xmltv.php?username=%s&password=%s", base, url.QueryEscape(prof.Username), url.QueryEscape(prof.Password))
	case "server":
		link = base
	default:
		http.Error(w, "unknown link", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, link)
}
