package admin

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/epg"
	catalogsync "github.com/gnespolino/iptv-proxy/internal/sync"
)

type listsPanelData struct {
	Flash     string
	FlashKind string
	Lists     []listOverviewView
}

type listsPageData struct {
	pageMeta
	Panel listsPanelData
}

func (u *uiHandler) handleListsPage(w http.ResponseWriter, r *http.Request) {
	panel, err := u.buildListsPanel(r.Context(), "", "")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "lists_page", listsPageData{
		pageMeta: pageMeta{
			Title:     "Liste",
			Nav:       "lists",
			Version:   u.version,
			PlayerURL: u.playerURL,
		},
		Panel: panel,
	})
}

func (u *uiHandler) buildListsPanel(ctx context.Context, flash, flashKind string) (listsPanelData, error) {
	lists, err := u.c.Store.Lists(ctx)
	if err != nil {
		return listsPanelData{}, err
	}

	syncMap := make(map[catalog.ListID]catalogsync.ListStatus)
	if u.c.Sync != nil {
		for _, st := range u.c.Sync.Status() {
			syncMap[st.ListID] = st
		}
	}
	epgMap := make(map[catalog.ListID]epg.ListStatus)
	if u.c.EPGRefresher != nil {
		for _, st := range u.c.EPGRefresher.Status() {
			epgMap[st.ListID] = st
		}
	}

	views := make([]listOverviewView, 0, len(lists))
	for _, l := range lists {
		syncSt := syncMap[l.ID]
		epgSt := epgMap[l.ID]
		lastSync := syncSt.LastRun
		if lastSync.IsZero() {
			lastSync = l.SyncedAt
		}
		syncErr := syncSt.LastError
		if syncErr == "" {
			syncErr = l.LastError
		}
		views = append(views, listOverviewView{
			List:         l,
			HasPassword:  l.Password != "",
			Sync:         syncSt,
			LastSync:     lastSync,
			SyncError:    syncErr,
			HasSyncStats: !syncSt.LastRun.IsZero(),
			EPG:          epgSt,
		})
	}
	return listsPanelData{
		Flash:     flash,
		FlashKind: flashKind,
		Lists:     views,
	}, nil
}

func parseListForm(r *http.Request) (listInput, error) {
	maxConns := 0
	if raw := strings.TrimSpace(r.FormValue("max_conns")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return listInput{}, err
		}
		maxConns = n
	}
	en := r.FormValue("enabled") == "1"
	return listInput{
		Name:        r.FormValue("name"),
		Kind:        r.FormValue("kind"),
		BaseURL:     r.FormValue("base_url"),
		Username:    r.FormValue("username"),
		Password:    r.FormValue("password"),
		PlaylistURL: r.FormValue("playlist_url"),
		EPGURL:      r.FormValue("epg_url"),
		MaxConns:    maxConns,
		Enabled:     &en,
	}, nil
}

func (u *uiHandler) handleUICreateList(w http.ResponseWriter, r *http.Request) {
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	in, err := parseListForm(r)
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "max_conns deve essere un numero intero")
		return
	}
	if err := validateListInput(in, true); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	created, err := u.a.createList(r.Context(), in)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	panel, err := u.buildListsPanel(r.Context(), "Lista \""+created.Name+"\" aggiunta.", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "lists_panel", panel)
}

func (u *uiHandler) handleUIUpdateList(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	in, err := parseListForm(r)
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "max_conns deve essere un numero intero")
		return
	}
	if err := validateListInput(in, false); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	// The guide URL is never shown in the page (it may carry credentials): empty means "keep it".
	if strings.TrimSpace(in.EPGURL) == "" && r.FormValue("epg_clear") != "1" {
		if cur, err := u.c.Store.GetList(r.Context(), catalog.ListID(id)); err == nil {
			in.EPGURL = cur.EPGURL
		}
	}
	updated, err := u.a.updateList(r.Context(), catalog.ListID(id), in)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.invalidateAccountCache(catalog.ListID(id))
	panel, err := u.buildListsPanel(r.Context(), "Lista \""+updated.Name+"\" aggiornata.", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "lists_panel", panel)
}

func (u *uiHandler) handleUIDeleteList(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.a.deleteList(r.Context(), catalog.ListID(id)); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.invalidateAccountCache(catalog.ListID(id))
	panel, err := u.buildListsPanel(r.Context(), "Lista eliminata.", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "lists_panel", panel)
}

func (u *uiHandler) handleUISyncList(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	listID := catalog.ListID(id)
	if err := u.c.Sync.SyncNow(r.Context(), listID); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.invalidateAccountCache(listID)
	panel, err := u.buildListsPanel(r.Context(), "Sincronizzazione catalogo completata.", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "lists_panel", panel)
}

func (u *uiHandler) handleUIRefreshEPG(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.c.EPGRefresher.RefreshNow(r.Context(), catalog.ListID(id)); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	panel, err := u.buildListsPanel(r.Context(), "Aggiornamento EPG completato.", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "lists_panel", panel)
}

func (u *uiHandler) invalidateAccountCache(id catalog.ListID) {
	u.acctMu.Lock()
	delete(u.acctCache, id)
	u.acctMu.Unlock()
}
