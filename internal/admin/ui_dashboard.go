package admin

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/epg"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/redact"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	catalogsync "github.com/gnespolino/iptv-proxy/internal/sync"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

type externalWarningView struct {
	ListName    string
	ActiveConns int
	MaxConns    int
	OurSlots    int
}

type listOverviewView struct {
	List         catalog.List
	HasPassword  bool
	Capacity     int
	Holders      []slots.Holder
	Sync         catalogsync.ListStatus
	LastSync     time.Time
	SyncError    string
	HasSyncStats bool
	EPG          epg.ListStatus
	HasAccount   bool
	Account      upstream.AccountInfo
	AccountLive  bool
	AccountErr   string
	ExternalUse  bool
}

type dashboardPanelData struct {
	Flash            string
	FlashKind        string
	Lists            []listOverviewView
	ExternalWarnings []externalWarningView
	LiveSessions     []live.SessionInfo
	VODUsed          int64
	VODMax           int64
	VODCount         int
}

type dashboardPageData struct {
	pageMeta
	Panel dashboardPanelData
}

func (u *uiHandler) handleDashboardPage(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("refresh_account") == "1"
	panel, err := u.buildDashboardPanel(r.Context(), force, "", "")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "dashboard_page", dashboardPageData{
		pageMeta: pageMeta{
			Title:     "In onda",
			Nav:       "dashboard",
			Version:   u.version,
			PlayerURL: u.playerURL,
			StartedAt: u.startedAt,
			Uptime:    time.Since(u.startedAt),
		},
		Panel: panel,
	})
}

func (u *uiHandler) handleDashboardPanel(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("refresh_account") == "1"
	panel, err := u.buildDashboardPanel(r.Context(), force, "", "")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "dashboard_panel", panel)
}

func (u *uiHandler) handleUITakeover(w http.ResponseWriter, r *http.Request) {
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "richiesta non valida")
		return
	}
	rawID := r.FormValue("list_id")
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		u.writeFlashError(w, r, http.StatusBadRequest, "list_id non valido")
		return
	}
	if err := u.a.takeoverList(r.Context(), catalog.ListID(id)); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	panel, err := u.buildDashboardPanel(r.Context(), true, "Connessione upstream rilasciata (takeover eseguito).", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "dashboard_panel", panel)
}

func (u *uiHandler) buildDashboardPanel(ctx context.Context, forceAccount bool, flash, flashKind string) (dashboardPanelData, error) {
	lists, err := u.c.Store.Lists(ctx)
	if err != nil {
		return dashboardPanelData{}, err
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

	var snap map[catalog.ListID][]slots.Holder
	if u.c.Arbiter != nil {
		snap = u.c.Arbiter.Snapshot()
	}

	listViews := make([]listOverviewView, 0, len(lists))
	var warnings []externalWarningView

	for _, l := range lists {
		syncSt := syncMap[l.ID]
		epgSt := epgMap[l.ID]
		var holders []slots.Holder
		capacity := max(l.MaxConns, 1)
		if u.c.Arbiter != nil {
			holders = snap[l.ID]
			if capVal := u.c.Arbiter.Capacity(l.ID); capVal > 0 {
				capacity = capVal
			}
		}

		lastSync := syncSt.LastRun
		if lastSync.IsZero() {
			lastSync = l.SyncedAt
		}
		syncErr := syncSt.LastError
		if syncErr == "" {
			syncErr = l.LastError
		}

		acct, hasAcct, acctLive, acctErr := u.accountInfo(ctx, l, syncSt, forceAccount)
		externalUse := hasAcct && acct.ActiveConns > len(holders)
		if externalUse {
			warnings = append(warnings, externalWarningView{
				ListName:    l.Name,
				ActiveConns: acct.ActiveConns,
				MaxConns:    acct.MaxConnections,
				OurSlots:    len(holders),
			})
		}

		listViews = append(listViews, listOverviewView{
			List:         l,
			HasPassword:  l.Password != "",
			Capacity:     capacity,
			Holders:      holders,
			Sync:         syncSt,
			LastSync:     lastSync,
			SyncError:    syncErr,
			HasSyncStats: !syncSt.LastRun.IsZero(),
			EPG:          epgSt,
			HasAccount:   hasAcct,
			Account:      acct,
			AccountLive:  acctLive,
			AccountErr:   acctErr,
			ExternalUse:  externalUse,
		})
	}

	var sessions []live.SessionInfo
	if u.c.Live != nil {
		sessions = u.c.Live.Sessions()
		slices.SortFunc(sessions, func(x, y live.SessionInfo) int {
			return cmp.Compare(x.StreamID, y.StreamID)
		})
	}

	var vodUsed, vodMax int64
	var vodCount int
	if u.c.VODCache != nil {
		vodUsed, vodMax = u.c.VODCache.Usage()
		vodCount = len(u.c.VODCache.Entries())
	}

	return dashboardPanelData{
		Flash:            flash,
		FlashKind:        flashKind,
		Lists:            listViews,
		ExternalWarnings: warnings,
		LiveSessions:     sessions,
		VODUsed:          vodUsed,
		VODMax:           vodMax,
		VODCount:         vodCount,
	}, nil
}

func (u *uiHandler) accountInfo(ctx context.Context, l catalog.List, syncSt catalogsync.ListStatus, force bool) (info upstream.AccountInfo, ok, live bool, errMsg string) {
	if !l.Enabled || u.c.Upstream == nil {
		if syncSt.Account != nil {
			return *syncSt.Account, true, false, ""
		}
		return upstream.AccountInfo{}, false, false, ""
	}

	now := time.Now()
	if !force {
		u.acctMu.Lock()
		cached, found := u.acctCache[l.ID]
		u.acctMu.Unlock()
		if found && now.Sub(cached.fetchedAt) < accountCacheTTL {
			if cached.err == "" {
				return cached.info, true, true, ""
			}
			if syncSt.Account != nil {
				return *syncSt.Account, true, false, cached.err
			}
			return upstream.AccountInfo{}, false, false, cached.err
		}
	}

	fctx, cancel := context.WithTimeout(ctx, accountFetchWindow)
	defer cancel()
	fetched, err := u.c.Upstream(l).AccountInfo(fctx)
	if err != nil {
		safeErr := redact.String(err.Error())
		u.acctMu.Lock()
		u.acctCache[l.ID] = cachedAccount{fetchedAt: time.Now(), err: safeErr}
		u.acctMu.Unlock()
		if syncSt.Account != nil {
			return *syncSt.Account, true, false, safeErr
		}
		return upstream.AccountInfo{}, false, false, safeErr
	}

	u.acctMu.Lock()
	u.acctCache[l.ID] = cachedAccount{info: fetched, fetchedAt: time.Now()}
	u.acctMu.Unlock()
	return fetched, true, true, ""
}
