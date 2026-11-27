package admin

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/epg"
	"github.com/gnespolino/iptv-proxy/internal/redact"
	catalogsync "github.com/gnespolino/iptv-proxy/internal/sync"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

type listDTO struct {
	ID             catalog.ListID   `json:"id"`
	Name           string           `json:"name"`
	Kind           catalog.ListKind `json:"kind"`
	BaseURL        string           `json:"base_url"`
	Username       string           `json:"username"`
	HasPassword    bool             `json:"has_password"`
	PlaylistURL    string           `json:"playlist_url"`
	HasPlaylistURL bool             `json:"has_playlist_url"`
	EPGURL         string           `json:"epg_url"`
	MaxConns       int              `json:"max_conns"`
	Enabled        bool             `json:"enabled"`
	SyncedAt       *time.Time       `json:"synced_at"`
	LastError      string           `json:"last_error"`
}

func toListDTO(l catalog.List) listDTO {
	kind := l.Kind
	if kind == "" {
		kind = catalog.ListXtream
	}
	return listDTO{
		ID:             l.ID,
		Name:           l.Name,
		Kind:           kind,
		BaseURL:        l.BaseURL,
		Username:       l.Username,
		HasPassword:    l.Password != "",
		PlaylistURL:    redact.URL(l.PlaylistURL),
		HasPlaylistURL: l.PlaylistURL != "",
		EPGURL:         redact.URL(l.EPGURL),
		MaxConns:       l.MaxConns,
		Enabled:        l.Enabled,
		SyncedAt:       timePtr(l.SyncedAt),
		LastError:      l.LastError,
	}
}

type listInput struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	BaseURL     string `json:"base_url"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	PlaylistURL string `json:"playlist_url"`
	EPGURL      string `json:"epg_url"`
	MaxConns    int    `json:"max_conns"`
	Enabled     *bool  `json:"enabled"`
}

type listValidationError struct {
	msg string
}

func (e listValidationError) Error() string { return e.msg }

func isValidHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func resolveListKind(raw string) catalog.ListKind {
	k := catalog.ListKind(strings.TrimSpace(raw))
	if k == "" {
		return catalog.ListXtream
	}
	return k
}

func validateListInput(in listInput, requireSecret bool) error {
	if strings.TrimSpace(in.Name) == "" {
		return listValidationError{msg: "name is required"}
	}
	if in.MaxConns < 0 {
		return listValidationError{msg: "max_conns must be non-negative"}
	}
	if epgURL := strings.TrimSpace(in.EPGURL); epgURL != "" && !isValidHTTPURL(epgURL) {
		return listValidationError{msg: "epg_url must be a valid http or https URL"}
	}

	switch resolveListKind(in.Kind) {
	case catalog.ListXtream:
		if !isValidHTTPURL(strings.TrimSpace(in.BaseURL)) {
			return listValidationError{msg: "base_url must be a valid http or https URL"}
		}
		if strings.TrimSpace(in.Username) == "" {
			return listValidationError{msg: "username is required"}
		}
		if requireSecret && in.Password == "" {
			return listValidationError{msg: "password is required"}
		}
	case catalog.ListM3U:
		pl := strings.TrimSpace(in.PlaylistURL)
		if pl == "" {
			if requireSecret {
				return listValidationError{msg: "playlist_url is required"}
			}
		} else if !isValidHTTPURL(pl) {
			return listValidationError{msg: "playlist_url must be a valid http or https URL"}
		}
	default:
		return listValidationError{msg: "kind must be xtream or m3u"}
	}
	return nil
}

func (a *api) handleLists(w http.ResponseWriter, r *http.Request) {
	lists, err := a.c.Store.Lists(r.Context())
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	out := make([]listDTO, len(lists))
	for i, l := range lists {
		out[i] = toListDTO(l)
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *api) handleGetList(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	l, err := a.c.Store.GetList(r.Context(), catalog.ListID(id))
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toListDTO(l))
}

func (a *api) createList(ctx context.Context, in listInput) (catalog.List, error) {
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	kind := resolveListKind(in.Kind)
	var l catalog.List
	switch kind {
	case catalog.ListM3U:
		maxConns := in.MaxConns
		if maxConns == 0 {
			maxConns = 1
		}
		l = catalog.List{
			Name:        strings.TrimSpace(in.Name),
			Kind:        catalog.ListM3U,
			PlaylistURL: strings.TrimSpace(in.PlaylistURL),
			EPGURL:      strings.TrimSpace(in.EPGURL),
			MaxConns:    maxConns,
			Enabled:     enabled,
		}
	default:
		l = catalog.List{
			Name:     strings.TrimSpace(in.Name),
			Kind:     catalog.ListXtream,
			BaseURL:  strings.TrimRight(strings.TrimSpace(in.BaseURL), "/"),
			Username: strings.TrimSpace(in.Username),
			Password: in.Password,
			EPGURL:   strings.TrimSpace(in.EPGURL),
			MaxConns: in.MaxConns,
			Enabled:  enabled,
		}
	}
	id, err := a.c.Store.CreateList(ctx, l)
	if err != nil {
		return catalog.List{}, err
	}
	if a.c.Arbiter != nil {
		a.c.Arbiter.SetCapacity(id, max(l.MaxConns, 1))
	}
	return a.c.Store.GetList(ctx, id)
}

func (a *api) updateList(ctx context.Context, id catalog.ListID, in listInput) (catalog.List, error) {
	existing, err := a.c.Store.GetList(ctx, id)
	if err != nil {
		return catalog.List{}, err
	}
	enabled := existing.Enabled
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	kind := resolveListKind(in.Kind)
	var updated catalog.List
	switch kind {
	case catalog.ListM3U:
		playlistURL := strings.TrimSpace(in.PlaylistURL)
		if playlistURL == "" {
			if existing.PlaylistURL == "" {
				return catalog.List{}, listValidationError{msg: "playlist_url is required"}
			}
			playlistURL = existing.PlaylistURL
		}
		maxConns := in.MaxConns
		if maxConns == 0 {
			maxConns = 1
		}
		updated = catalog.List{
			ID:          existing.ID,
			Name:        strings.TrimSpace(in.Name),
			Kind:        catalog.ListM3U,
			PlaylistURL: playlistURL,
			EPGURL:      strings.TrimSpace(in.EPGURL),
			MaxConns:    maxConns,
			Enabled:     enabled,
		}
	default:
		password := existing.Password
		if in.Password != "" {
			password = in.Password
		}
		if password == "" {
			return catalog.List{}, listValidationError{msg: "password is required"}
		}
		updated = catalog.List{
			ID:       existing.ID,
			Name:     strings.TrimSpace(in.Name),
			Kind:     catalog.ListXtream,
			BaseURL:  strings.TrimRight(strings.TrimSpace(in.BaseURL), "/"),
			Username: strings.TrimSpace(in.Username),
			Password: password,
			EPGURL:   strings.TrimSpace(in.EPGURL),
			MaxConns: in.MaxConns,
			Enabled:  enabled,
		}
	}
	if err := a.c.Store.UpdateList(ctx, updated); err != nil {
		return catalog.List{}, err
	}
	if a.c.Arbiter != nil && updated.MaxConns > 0 {
		a.c.Arbiter.SetCapacity(updated.ID, updated.MaxConns)
	}
	_ = a.rebuildDedup(ctx)
	return a.c.Store.GetList(ctx, updated.ID)
}

func (a *api) deleteList(ctx context.Context, id catalog.ListID) error {
	if err := a.c.Store.DeleteList(ctx, id); err != nil {
		return err
	}
	if a.c.Arbiter != nil {
		a.c.Arbiter.SetCapacity(id, 0)
	}
	_ = a.rebuildDedup(ctx)
	return nil
}

func (a *api) handleCreateList(w http.ResponseWriter, r *http.Request) {
	var in listInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := validateListInput(in, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := a.createList(r.Context(), in)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toListDTO(created))
}

func (a *api) handleUpdateList(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var in listInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if strings.TrimSpace(in.Kind) == "" && strings.TrimSpace(in.BaseURL) == "" {
		if existing, gerr := a.c.Store.GetList(r.Context(), catalog.ListID(id)); gerr == nil && existing.Kind == catalog.ListM3U {
			in.Kind = string(catalog.ListM3U)
		}
	}
	if err := validateListInput(in, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	got, err := a.updateList(r.Context(), catalog.ListID(id), in)
	if err != nil {
		var verr listValidationError
		if errors.As(err, &verr) {
			writeError(w, http.StatusBadRequest, verr.Error())
			return
		}
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toListDTO(got))
}

func (a *api) handleDeleteList(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.deleteList(r.Context(), catalog.ListID(id)); err != nil {
		a.writeMappedError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type syncStatsDTO struct {
	Added           int     `json:"added"`
	Updated         int     `json:"updated"`
	Removed         int     `json:"removed"`
	Restored        int     `json:"restored"`
	DurationSeconds float64 `json:"duration_seconds"`
}

type syncListStatusDTO struct {
	ListID    catalog.ListID  `json:"list_id"`
	Running   bool            `json:"running"`
	LastRun   *time.Time      `json:"last_run"`
	LastStats syncStatsDTO    `json:"last_stats"`
	LastError string          `json:"last_error"`
	NextRun   *time.Time      `json:"next_run"`
	Account   *accountInfoDTO `json:"account,omitempty"`
}

func toSyncListStatusDTO(st catalogsync.ListStatus) syncListStatusDTO {
	var acct *accountInfoDTO
	if st.Account != nil {
		dto := toAccountInfoDTO(*st.Account)
		acct = &dto
	}
	return syncListStatusDTO{
		ListID:  st.ListID,
		Running: st.Running,
		LastRun: timePtr(st.LastRun),
		LastStats: syncStatsDTO{
			Added:           st.LastStats.Added,
			Updated:         st.LastStats.Updated,
			Removed:         st.LastStats.Removed,
			Restored:        st.LastStats.Restored,
			DurationSeconds: st.LastStats.Duration.Seconds(),
		},
		LastError: st.LastError,
		NextRun:   timePtr(st.NextRun),
		Account:   acct,
	}
}

func (a *api) handleSyncList(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	listID := catalog.ListID(id)
	if err := a.c.Sync.SyncNow(r.Context(), listID); err != nil {
		a.writeMappedError(w, err)
		return
	}
	for _, st := range a.c.Sync.Status() {
		if st.ListID == listID {
			writeJSON(w, http.StatusOK, toSyncListStatusDTO(st))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "list_id": listID})
}

type epgListStatusDTO struct {
	ListID     catalog.ListID `json:"list_id"`
	UpdatedAt  *time.Time     `json:"updated_at"`
	Channels   int            `json:"channels"`
	Programmes int            `json:"programmes"`
	LastError  string         `json:"last_error"`
}

func toEPGListStatusDTO(st epg.ListStatus) epgListStatusDTO {
	return epgListStatusDTO{
		ListID:     st.ListID,
		UpdatedAt:  timePtr(st.UpdatedAt),
		Channels:   st.Channels,
		Programmes: st.Programmes,
		LastError:  st.LastError,
	}
}

func (a *api) handleRefreshListEPG(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	listID := catalog.ListID(id)
	if err := a.c.EPGRefresher.RefreshNow(r.Context(), listID); err != nil {
		a.writeMappedError(w, err)
		return
	}
	for _, st := range a.c.EPGRefresher.Status() {
		if st.ListID == listID {
			writeJSON(w, http.StatusOK, toEPGListStatusDTO(st))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "list_id": listID})
}

func (a *api) handleEPGStatus(w http.ResponseWriter, _ *http.Request) {
	statuses := a.c.EPGRefresher.Status()
	out := make([]epgListStatusDTO, len(statuses))
	for i, st := range statuses {
		out[i] = toEPGListStatusDTO(st)
	}
	writeJSON(w, http.StatusOK, out)
}

type accountInfoDTO struct {
	Status         string     `json:"status"`
	ExpiresAt      *time.Time `json:"expires_at"`
	MaxConnections int        `json:"max_connections"`
	ActiveConns    int        `json:"active_cons"`
	IsTrial        bool       `json:"is_trial"`
	OutputFormats  []string   `json:"output_formats"`
	ServerTimezone string     `json:"server_timezone"`
}

func toAccountInfoDTO(info upstream.AccountInfo) accountInfoDTO {
	formats := info.OutputFormats
	if formats == nil {
		formats = []string{}
	}
	return accountInfoDTO{
		Status:         info.Status,
		ExpiresAt:      timePtr(info.ExpiresAt),
		MaxConnections: info.MaxConnections,
		ActiveConns:    info.ActiveConns,
		IsTrial:        info.IsTrial,
		OutputFormats:  formats,
		ServerTimezone: info.ServerTimezone,
	}
}

func (a *api) handleListAccount(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathInt64(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	l, err := a.c.Store.GetList(r.Context(), catalog.ListID(id))
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	info, err := a.c.Upstream(l).AccountInfo(r.Context())
	if err != nil {
		a.writeMappedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toAccountInfoDTO(info))
}
