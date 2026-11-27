package admin

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

const dedupPageSize = 50

type dedupGroupView struct {
	Group          catalog.ChannelGroup
	PrimaryName    string
	MemberCount    int
	HasManualOrder bool
}

type dedupGroupsPanelData struct {
	Flash       string
	FlashKind   string
	Query       string
	Groups      []dedupGroupView
	TotalGroups int
	NextOffset  int
	HasMore     bool
}

type dedupPanelData struct {
	Flash     string
	FlashKind string
	Settings  catalog.DedupSettings
	Groups    dedupGroupsPanelData
}

type dedupPageData struct {
	pageMeta
	Panel dedupPanelData
}

func toDedupGroupView(g catalog.ChannelGroup) dedupGroupView {
	primaryName := g.CanonKey
	hasManual := g.Manual
	for _, m := range g.Members {
		if m.StreamID == g.PrimaryStreamID && m.StreamName != "" {
			primaryName = m.StreamName
		}
		if m.ManualOrder {
			hasManual = true
		}
	}
	if len(g.Members) > 0 && primaryName == g.CanonKey && g.Members[0].StreamName != "" {
		primaryName = g.Members[0].StreamName
	}
	return dedupGroupView{
		Group:          g,
		PrimaryName:    primaryName,
		MemberCount:    len(g.Members),
		HasManualOrder: hasManual,
	}
}

func (u *uiHandler) buildDedupGroupsPanel(ctx context.Context, q string, offset int, flash, flashKind string) (dedupGroupsPanelData, error) {
	allGroups, err := u.c.Store.DedupGroups(ctx)
	if err != nil {
		return dedupGroupsPanelData{}, err
	}
	filtered := filterDedupGroups(allGroups, q)
	if offset < 0 {
		offset = 0
	}
	limit := offset + dedupPageSize
	paged := slicePage(filtered, limit, 0)
	views := make([]dedupGroupView, len(paged))
	for i, g := range paged {
		views[i] = toDedupGroupView(g)
	}
	return dedupGroupsPanelData{
		Flash:       flash,
		FlashKind:   flashKind,
		Query:       strings.TrimSpace(q),
		Groups:      views,
		TotalGroups: len(filtered),
		NextOffset:  limit,
		HasMore:     limit < len(filtered),
	}, nil
}

func (u *uiHandler) buildDedupPanel(ctx context.Context, q string, flash, flashKind string) (dedupPanelData, error) {
	settings, err := u.c.Store.GetDedupSettings(ctx)
	if err != nil {
		return dedupPanelData{}, err
	}
	groups, err := u.buildDedupGroupsPanel(ctx, q, 0, "", "")
	if err != nil {
		return dedupPanelData{}, err
	}
	return dedupPanelData{
		Flash:     flash,
		FlashKind: flashKind,
		Settings:  settings,
		Groups:    groups,
	}, nil
}

func (u *uiHandler) handleDedupPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	panel, err := u.buildDedupPanel(r.Context(), q, "", "")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "dedup_page", dedupPageData{
		pageMeta: pageMeta{
			Title:   "Deduplica canali",
			Nav:     "dedup",
			Version: u.version,
		},
		Panel: panel,
	})
}

func (u *uiHandler) handleUIDedupGroups(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			offset = n
		}
	}
	panel, err := u.buildDedupGroupsPanel(r.Context(), q, offset, "", "")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "dedup_groups_panel", panel)
}

func parseOptionalCheckbox(r *http.Request, key string) bool {
	vals, ok := r.Form[key]
	if !ok || len(vals) == 0 {
		return false
	}
	// Check the last value so hidden=0 + checkbox=1 patterns work as well as bare checkboxes.
	b, valid := parseFormBool(vals[len(vals)-1])
	return valid && b
}

func (u *uiHandler) handleUIDedupSettings(w http.ResponseWriter, r *http.Request) {
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	ctx := r.Context()
	cur, err := u.c.Store.GetDedupSettings(ctx)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	next := catalog.DedupSettings{
		Enabled:        parseOptionalCheckbox(r, "enabled"),
		MergeQualities: parseOptionalCheckbox(r, "merge_qualities"),
		Prefer4K:       parseOptionalCheckbox(r, "prefer_4k"),
	}
	if !next.MergeQualities {
		next.Prefer4K = false
	}
	if err := u.c.Store.SetDedupSettings(ctx, next); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	if next.MergeQualities != cur.MergeQualities || next.Prefer4K != cur.Prefer4K || (next.Enabled && !cur.Enabled) {
		if err := u.a.rebuildDedup(ctx); err != nil {
			u.writeMappedUIError(w, r, err)
			return
		}
	}
	q := r.FormValue("q")
	panel, err := u.buildDedupPanel(ctx, q, "Impostazioni deduplica salvate.", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "dedup_panel", panel)
}

func (u *uiHandler) handleUIDedupRebuild(w http.ResponseWriter, r *http.Request) {
	_ = u.parseForm(w, r)
	ctx := r.Context()
	if err := u.a.rebuildDedup(ctx); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	q := r.FormValue("q")
	panel, err := u.buildDedupPanel(ctx, q, "", "")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	panel.Flash = fmt.Sprintf("Gruppi ricalcolati (%d gruppi attivi).", panel.Groups.TotalGroups)
	panel.FlashKind = "ok"
	u.render(w, "dedup_panel", panel)
}

func (u *uiHandler) handleUIDedupMove(w http.ResponseWriter, r *http.Request) {
	groupID, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	streamID, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("stream_id")), 10, 64)
	if err != nil || streamID <= 0 {
		u.writeFlashError(w, r, http.StatusBadRequest, "stream_id non valido")
		return
	}
	dir := strings.TrimSpace(r.FormValue("dir"))
	if dir != "up" && dir != "down" {
		u.writeFlashError(w, r, http.StatusBadRequest, "direzione non valida")
		return
	}

	ctx := r.Context()
	g, err := u.a.findGroupByID(ctx, groupID)
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}

	ids := make([]int64, len(g.Members))
	idx := -1
	for i, m := range g.Members {
		ids[i] = m.StreamID
		if m.StreamID == streamID {
			idx = i
		}
	}
	if idx < 0 {
		u.writeFlashError(w, r, http.StatusNotFound, "sorgente non trovata nel gruppo")
		return
	}
	if dir == "up" && idx > 0 {
		ids[idx-1], ids[idx] = ids[idx], ids[idx-1]
	} else if dir == "down" && idx < len(ids)-1 {
		ids[idx+1], ids[idx] = ids[idx], ids[idx+1]
	}

	if err := u.c.Store.ReorderGroupMembers(ctx, groupID, ids); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}

	q := r.FormValue("q")
	groups, err := u.buildDedupGroupsPanel(ctx, q, 0, "Ordine sorgenti aggiornato.", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "dedup_groups_panel", groups)
}

func (u *uiHandler) handleUIDedupSplit(w http.ResponseWriter, r *http.Request) {
	groupID, err := parsePathInt64(r, "id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	streamID, err := parsePathInt64(r, "stream_id")
	if err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	if err := u.c.Store.SplitGroupMember(ctx, groupID, streamID); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	q := r.URL.Query().Get("q")
	groups, err := u.buildDedupGroupsPanel(ctx, q, 0, "Sorgente separata ed esclusa dal raggruppamento automatico.", "ok")
	if err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "dedup_groups_panel", groups)
}
