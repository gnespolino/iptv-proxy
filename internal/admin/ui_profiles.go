package admin

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

type profileView struct {
	Profile     catalog.Profile
	HasPassword bool
	ListNames   []string
	EPGHintURL  string
	CatMode     catalog.CategoryMode
	CatListed   int // excluded (mode all) or chosen (mode selected) categories
}

type profilesPanelData struct {
	Flash        string
	FlashKind    string
	Profiles     []profileView
	AllLists     []catalog.List
	ServerURL    string
	StreamPort   string
	LANServerURL string
}

type profilesPageData struct {
	pageMeta
	Panel profilesPanelData
}

func (u *uiHandler) handleProfilesPage(w http.ResponseWriter, r *http.Request) {
	panel, err := u.buildProfilesPanel(r.Context(), r, "", "")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "profiles_page", profilesPageData{
		pageMeta: pageMeta{
			Title:     "Profili",
			Nav:       "profiles",
			Version:   u.version,
			PlayerURL: u.playerURL,
		},
		Panel: panel,
	})
}

func (u *uiHandler) buildProfilesPanel(ctx context.Context, r *http.Request, flash, flashKind string) (profilesPanelData, error) {
	profiles, err := u.c.Store.Profiles(ctx)
	if err != nil {
		return profilesPanelData{}, err
	}
	lists, err := u.c.Store.Lists(ctx)
	if err != nil {
		return profilesPanelData{}, err
	}
	listByID := make(map[catalog.ListID]string, len(lists))
	for _, l := range lists {
		listByID[l.ID] = l.Name
	}

	serverURL, streamPort, lanURL := u.streamEndpoints(r)
	epgBase := serverURL
	if lanURL != "" {
		epgBase = lanURL
	}

	views := make([]profileView, 0, len(profiles))
	for _, p := range profiles {
		names := make([]string, 0, len(p.ListIDs))
		for _, lid := range p.ListIDs {
			if n, ok := listByID[lid]; ok {
				names = append(names, n)
			}
		}
		pv := profileView{
			Profile:     p,
			HasPassword: p.Password != "",
			ListNames:   names,
			EPGHintURL:  epgBase + "/xmltv.php?username=" + url.QueryEscape(p.Username) + "&password=<password>",
			CatMode:     catalog.CategoriesAll,
		}
		if pc, err := u.c.Store.ProfileCategories(ctx, p.ID); err == nil {
			pv.CatMode, pv.CatListed = pc.Mode, len(pc.IDs)
		}
		views = append(views, pv)
	}

	return profilesPanelData{
		Flash:        flash,
		FlashKind:    flashKind,
		Profiles:     views,
		AllLists:     lists,
		ServerURL:    serverURL,
		StreamPort:   streamPort,
		LANServerURL: lanURL,
	}, nil
}

func (u *uiHandler) streamEndpoints(r *http.Request) (serverURL, port, lanURL string) {
	port = "8095"
	if addr := strings.TrimSpace(u.c.Config.StreamAddr); addr != "" {
		if _, p, err := net.SplitHostPort(addr); err == nil && p != "" {
			port = p
		}
	}

	host := strings.TrimSpace(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
		host = h
	}
	if host == "" {
		host = "127.0.0.1"
	}
	serverURL = "http://" + net.JoinHostPort(host, port)

	if pub := u.c.Config.PublicURL; pub != "" {
		if pub == serverURL {
			return serverURL, port, ""
		}
		return serverURL, port, pub
	}
	if lanIP := detectLANIPv4(); lanIP != "" && lanIP != host {
		lanURL = "http://" + net.JoinHostPort(lanIP, port)
	}
	return serverURL, port, lanURL
}

func detectLANIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	var fallback string
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil {
			continue
		}
		v4 := ipNet.IP.To4()
		if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
			continue
		}
		addr, ok := netip.AddrFromSlice(v4)
		if !ok {
			continue
		}
		// Prefer RFC1918 private LAN addresses over Tailscale CGNAT (100.64.0.0/10).
		if addr.IsPrivate() {
			return addr.String()
		}
		if fallback == "" {
			fallback = addr.String()
		}
	}
	return fallback
}

func parseProfileForm(r *http.Request) profileInput {
	en := r.FormValue("enabled") == "1"
	return profileInput{
		Name:     r.FormValue("name"),
		Username: r.FormValue("username"),
		Password: r.FormValue("password"),
		ListIDs:  parseListIDsForm(r.Form["list_ids"]),
		Enabled:  &en,
	}
}

func (u *uiHandler) handleUICreateProfile(w http.ResponseWriter, r *http.Request) {
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	in := parseProfileForm(r)
	if err := validateProfileInput(in, true); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	created, err := u.a.createProfile(r.Context(), in)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	panel, err := u.buildProfilesPanel(r.Context(), r, "Profilo \""+created.Name+"\" creato.", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "profiles_panel", panel)
}

func (u *uiHandler) handleUIUpdateProfile(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	in := parseProfileForm(r)
	if err := validateProfileInput(in, false); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := u.a.updateProfile(r.Context(), id, in)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	panel, err := u.buildProfilesPanel(r.Context(), r, "Profilo \""+updated.Name+"\" aggiornato.", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "profiles_panel", panel)
}

func (u *uiHandler) handleUIDeleteProfile(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.c.Store.DeleteProfile(r.Context(), id); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	panel, err := u.buildProfilesPanel(r.Context(), r, "Profilo eliminato.", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "profiles_panel", panel)
}
