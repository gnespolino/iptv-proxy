package admin

import (
	"context"
	"net/http"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/dedup"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

type dedupSettingsDTO struct {
	Enabled        bool `json:"enabled"`
	MergeQualities bool `json:"merge_qualities"`
	Prefer4K       bool `json:"prefer_4k"`
}

func toDedupSettingsDTO(s catalog.DedupSettings) dedupSettingsDTO {
	return dedupSettingsDTO{
		Enabled:        s.Enabled,
		MergeQualities: s.MergeQualities,
		Prefer4K:       s.Prefer4K,
	}
}

type channelGroupMemberDTO struct {
	StreamID    int64               `json:"stream_id"`
	ListID      catalog.ListID      `json:"list_id"`
	StreamName  string              `json:"stream_name"`
	ListName    string              `json:"list_name"`
	Quality     catalog.QualityTier `json:"quality"`
	Priority    int                 `json:"priority"`
	ManualOrder bool                `json:"manual_order"`
}

type channelGroupDTO struct {
	ID              int64                   `json:"id"`
	CanonKey        string                  `json:"canon_key"`
	PrimaryStreamID int64                   `json:"primary_stream_id"`
	Manual          bool                    `json:"manual"`
	Members         []channelGroupMemberDTO `json:"members"`
}

func toChannelGroupDTO(g catalog.ChannelGroup) channelGroupDTO {
	members := make([]channelGroupMemberDTO, len(g.Members))
	for i, m := range g.Members {
		members[i] = channelGroupMemberDTO{
			StreamID:    m.StreamID,
			ListID:      m.ListID,
			StreamName:  m.StreamName,
			ListName:    m.ListName,
			Quality:     m.Quality,
			Priority:    m.Priority,
			ManualOrder: m.ManualOrder,
		}
	}
	return channelGroupDTO{
		ID:              g.ID,
		CanonKey:        g.CanonKey,
		PrimaryStreamID: g.PrimaryStreamID,
		Manual:          g.Manual,
		Members:         members,
	}
}

func (a *api) rebuildDedup(ctx context.Context) error {
	if a.c.Dedup != nil {
		return a.c.Dedup.Rebuild(ctx)
	}
	return dedup.NewRebuilder(a.c.Store, a.log).Rebuild(ctx)
}

func filterDedupGroups(groups []catalog.ChannelGroup, q string) []catalog.ChannelGroup {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return groups
	}
	var out []catalog.ChannelGroup
	for _, g := range groups {
		if strings.Contains(strings.ToLower(g.CanonKey), q) {
			out = append(out, g)
			continue
		}
		for _, m := range g.Members {
			if strings.Contains(strings.ToLower(m.StreamName), q) || strings.Contains(strings.ToLower(m.ListName), q) {
				out = append(out, g)
				break
			}
		}
	}
	return out
}

func (a *api) handleGetDedupSettings(w http.ResponseWriter, r *http.Request) {
	ds, err := a.c.Store.GetDedupSettings(r.Context())
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toDedupSettingsDTO(ds))
}

func (a *api) handlePutDedupSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled        *bool `json:"enabled"`
		MergeQualities *bool `json:"merge_qualities"`
		Prefer4K       *bool `json:"prefer_4k"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	ctx := r.Context()
	cur, err := a.c.Store.GetDedupSettings(ctx)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	next := cur
	if in.Enabled != nil {
		next.Enabled = *in.Enabled
	}
	if in.MergeQualities != nil {
		next.MergeQualities = *in.MergeQualities
	}
	if in.Prefer4K != nil {
		next.Prefer4K = *in.Prefer4K
	}
	if !next.MergeQualities {
		next.Prefer4K = false
	}

	if err := a.c.Store.SetDedupSettings(ctx, next); err != nil {
		a.writeMappedError(w, err)
		return
	}
	if next.MergeQualities != cur.MergeQualities || next.Prefer4K != cur.Prefer4K || (next.Enabled && !cur.Enabled) {
		if err := a.rebuildDedup(ctx); err != nil {
			a.writeMappedError(w, err)
			return
		}
	}
	saved, err := a.c.Store.GetDedupSettings(ctx)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toDedupSettingsDTO(saved))
}

func (a *api) handleDedupGroups(w http.ResponseWriter, r *http.Request) {
	limit, offset, err := parsePagination(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	groups, err := a.c.Store.DedupGroups(r.Context())
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	filtered := filterDedupGroups(groups, r.URL.Query().Get("q"))
	paged := slicePage(filtered, limit, offset)
	out := make([]channelGroupDTO, len(paged))
	for i, g := range paged {
		out[i] = toChannelGroupDTO(g)
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *api) handleDedupRebuild(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := a.rebuildDedup(ctx); err != nil {
		a.writeMappedError(w, err)
		return
	}
	groups, err := a.c.Store.DedupGroups(ctx)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"groups": len(groups),
	})
}

func (a *api) findGroupByID(ctx context.Context, groupID int64) (catalog.ChannelGroup, error) {
	groups, err := a.c.Store.DedupGroups(ctx)
	if err != nil {
		return catalog.ChannelGroup{}, err
	}
	for _, g := range groups {
		if g.ID == groupID {
			return g, nil
		}
	}
	return catalog.ChannelGroup{}, store.ErrNotFound
}

func (a *api) handleReorderDedupGroup(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var in struct {
		StreamIDs []int64 `json:"stream_ids"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	ctx := r.Context()
	if err := a.c.Store.ReorderGroupMembers(ctx, id, in.StreamIDs); err != nil {
		a.writeMappedError(w, err)
		return
	}
	g, err := a.findGroupByID(ctx, id)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toChannelGroupDTO(g))
}

func (a *api) handleSplitDedupGroupMember(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	streamID, err := parsePathInt64(r, "stream_id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.c.Store.SplitGroupMember(r.Context(), id, streamID); err != nil {
		a.writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *api) handleMergeDedupGroup(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PrimaryStreamID int64   `json:"primary_stream_id"`
		StreamIDs       []int64 `json:"stream_ids"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	ctx := r.Context()
	gid, err := a.c.Store.MergeStreamsManual(ctx, in.PrimaryStreamID, in.StreamIDs)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}

	g, err := a.findGroupByID(ctx, gid)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}

	// Populate parsed quality labels on members that do not yet have one stored.
	qualities := make(map[int64]catalog.QualityTier)
	for _, m := range g.Members {
		if m.Quality == catalog.QualityUnknown {
			if st, serr := a.c.Store.GetStream(ctx, m.StreamID); serr == nil {
				if p := dedup.ParseChannel(st.Name); p.Quality != catalog.QualityUnknown {
					qualities[m.StreamID] = p.Quality
				}
			}
		}
	}
	if len(qualities) > 0 {
		_ = a.c.Store.SetGroupMemberQualities(ctx, gid, qualities)
		if updated, ferr := a.findGroupByID(ctx, gid); ferr == nil {
			g = updated
		}
	}

	writeJSON(w, http.StatusOK, toChannelGroupDTO(g))
}

func (a *api) handleDeleteDedupExclusion(w http.ResponseWriter, r *http.Request) {
	streamID, err := parsePathInt64(r, "stream_id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.c.Store.DeleteDedupExclusion(r.Context(), streamID); err != nil {
		a.writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
