package admin

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/app"
	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/player"
	"github.com/gnespolino/iptv-proxy/internal/redact"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
	catalogsync "github.com/gnespolino/iptv-proxy/internal/sync"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
	"github.com/gnespolino/iptv-proxy/internal/vod"
)

const (
	defaultLimit = 100
	maxLimit     = 1000
	maxBodyBytes = 1 << 20 // 1 MiB
)

// Options configures the admin API and HTTP handler.
type Options struct {
	C            *app.Components
	User         string
	Password     string
	Version      string
	Logger       *slog.Logger
	OIDC         *OIDCConfig // optional; nil disables OIDC
	DisableBasic bool        // when true (only effective with OIDC enabled), Basic auth is disabled
}

type api struct {
	c         *app.Components
	version   string
	startedAt time.Time
	log       *slog.Logger
}

// NewAPI returns a ServeMux with /healthz and all /api/v1/... endpoints (without UI).
// RegisterUI attaches the htmx UI onto the same mux.
func NewAPI(opt Options) *http.ServeMux {
	a := newAPI(opt)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})

	// Status
	mux.HandleFunc("GET /api/v1/status", a.handleStatus)

	// Lists
	mux.HandleFunc("GET /api/v1/lists", a.handleLists)
	mux.HandleFunc("POST /api/v1/lists", a.handleCreateList)
	mux.HandleFunc("GET /api/v1/lists/{id}", a.handleGetList)
	mux.HandleFunc("PUT /api/v1/lists/{id}", a.handleUpdateList)
	mux.HandleFunc("DELETE /api/v1/lists/{id}", a.handleDeleteList)
	mux.HandleFunc("POST /api/v1/lists/{id}/sync", a.handleSyncList)
	mux.HandleFunc("POST /api/v1/lists/{id}/epg", a.handleRefreshListEPG)
	mux.HandleFunc("GET /api/v1/lists/{id}/account", a.handleListAccount)

	// Profiles
	mux.HandleFunc("GET /api/v1/profiles", a.handleProfiles)
	mux.HandleFunc("POST /api/v1/profiles", a.handleCreateProfile)
	mux.HandleFunc("GET /api/v1/profiles/{id}", a.handleGetProfile)
	mux.HandleFunc("PUT /api/v1/profiles/{id}", a.handleUpdateProfile)
	mux.HandleFunc("DELETE /api/v1/profiles/{id}", a.handleDeleteProfile)

	// Catalog
	mux.HandleFunc("GET /api/v1/categories", a.handleCategories)
	mux.HandleFunc("PATCH /api/v1/categories/{id}", a.handlePatchCategory)
	mux.HandleFunc("GET /api/v1/streams", a.handleStreams)
	mux.HandleFunc("PATCH /api/v1/streams/{id}", a.handlePatchStream)
	mux.HandleFunc("GET /api/v1/streams/{id}/settings", a.handleGetStreamSettings)
	mux.HandleFunc("PUT /api/v1/streams/{id}/settings", a.handlePutStreamSettings)
	mux.HandleFunc("GET /api/v1/series", a.handleSeriesList)
	mux.HandleFunc("GET /api/v1/series/{id}", a.handleGetSeries)
	mux.HandleFunc("PATCH /api/v1/series/{id}", a.handlePatchSeries)
	mux.HandleFunc("GET /api/v1/search", a.handleSearch)

	// Live
	mux.HandleFunc("GET /api/v1/live/sessions", a.handleLiveSessions)
	mux.HandleFunc("POST /api/v1/live/takeover", a.handleLiveTakeover)

	// VOD
	mux.HandleFunc("GET /api/v1/vod", a.handleVODStatus)
	mux.HandleFunc("POST /api/v1/vod/prefetch", a.handleVODPrefetch)
	mux.HandleFunc("PUT /api/v1/vod/{key}/expiry", a.handleVODSetExpiry)
	mux.HandleFunc("PUT /api/v1/vod/{key}/pin", a.handleVODPin)
	mux.HandleFunc("DELETE /api/v1/vod/{key}", a.handleVODDelete)

	// EPG
	mux.HandleFunc("GET /api/v1/epg", a.handleEPGStatus)

	// Stream health
	mux.HandleFunc("GET /api/v1/health", a.handleHealth)

	// Channel deduplication
	mux.HandleFunc("GET /api/v1/dedup/settings", a.handleGetDedupSettings)
	mux.HandleFunc("PUT /api/v1/dedup/settings", a.handlePutDedupSettings)
	mux.HandleFunc("GET /api/v1/dedup/groups", a.handleDedupGroups)
	mux.HandleFunc("POST /api/v1/dedup/rebuild", a.handleDedupRebuild)
	mux.HandleFunc("PUT /api/v1/dedup/groups/{id}/order", a.handleReorderDedupGroup)
	mux.HandleFunc("DELETE /api/v1/dedup/groups/{id}/members/{stream_id}", a.handleSplitDedupGroupMember)
	mux.HandleFunc("POST /api/v1/dedup/groups/merge", a.handleMergeDedupGroup)
	mux.HandleFunc("DELETE /api/v1/dedup/exclusions/{stream_id}", a.handleDeleteDedupExclusion)

	return mux
}

// Handler returns the complete admin HTTP handler (OIDC / Basic auth + Content-Type guard + API + UI),
// also mounting the profile-authenticated web player (/watch and /api/client/v1/*) so the "Guarda"
// link works seamlessly even when the admin is reached through a reverse proxy (e.g. Tailscale Serve).
func Handler(opt Options) http.Handler {
	mux := NewAPI(opt)
	RegisterUI(mux, opt)

	var oa *oidcAuth
	if opt.OIDC != nil {
		var st *store.Store
		if opt.C != nil {
			st = opt.C.Store
		}
		lg := opt.Logger
		if lg == nil && opt.C != nil && opt.C.Logger != nil {
			lg = opt.C.Logger.With("component", "admin")
		}
		oa = newOIDCAuth(*opt.OIDC, st, lg)
		oa.registerRoutes(mux)
	}
	basicEnabled := oa == nil || !opt.DisableBasic
	protected := withMiddleware(mux, opt.User, opt.Password, basicEnabled, oa)
	if opt.C == nil || opt.C.Player == nil {
		return protected
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if player.MatchPath(r.URL.Path) {
			opt.C.Player.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

func newAPI(opt Options) *api {
	lg := opt.Logger
	if lg == nil {
		if opt.C != nil && opt.C.Logger != nil {
			lg = opt.C.Logger.With("component", "admin")
		} else {
			lg = slog.New(slog.DiscardHandler)
		}
	}
	ver := opt.Version
	if ver == "" {
		ver = "dev"
	}
	return &api{
		c:         opt.C,
		version:   ver,
		startedAt: time.Now().UTC(),
		log:       lg,
	}
}

func withMiddleware(next http.Handler, user, password string, basicEnabled bool, oa *oidcAuth) http.Handler {
	wantUser := sha256.Sum256([]byte(user))
	wantPass := sha256.Sum256([]byte(password))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}

		if oa != nil && oa.isAuthRoute(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		authenticated := false
		if oa != nil {
			if username, ok := oa.lookupSession(w, r); ok {
				r = r.WithContext(withOIDCUser(r.Context(), username))
				authenticated = true
			}
		}
		if !authenticated && basicEnabled && checkBasicAuth(r, wantUser, wantPass) {
			authenticated = true
		}

		if !authenticated {
			if oa == nil {
				w.Header().Set("WWW-Authenticate", `Basic realm="iptv-proxy"`)
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			if strings.HasPrefix(r.URL.Path, "/api/v1/") {
				if basicEnabled {
					w.Header().Set("WWW-Authenticate", `Basic realm="iptv-proxy"`)
				}
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			if r.Header.Get("HX-Request") != "" {
				w.Header().Set("HX-Redirect", "/auth/login")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			target := "/auth/login"
			if r.Method == http.MethodGet && r.URL.Path != "/" && !strings.HasPrefix(r.URL.Path, "/ui/") && !strings.HasPrefix(r.URL.Path, "/static/") {
				nextPath := r.URL.RequestURI()
				if sanitizeReturnTo(nextPath) != "/" {
					target = "/auth/login?next=" + url.QueryEscape(nextPath)
				}
			}
			http.Redirect(w, r, target, http.StatusFound)
			return
		}

		if isMutationMethod(r.Method) && !validMutationContentType(r) {
			writeError(w, http.StatusUnsupportedMediaType, "mutations require Content-Type: application/json (or application/x-www-form-urlencoded with HX-Request)")
			return
		}

		next.ServeHTTP(w, r)
	})
}

func checkBasicAuth(r *http.Request, wantUser, wantPass [32]byte) bool {
	u, p, ok := r.BasicAuth()
	if !ok {
		return false
	}
	gotUser := sha256.Sum256([]byte(u))
	gotPass := sha256.Sum256([]byte(p))
	userMatch := subtle.ConstantTimeCompare(gotUser[:], wantUser[:])
	passMatch := subtle.ConstantTimeCompare(gotPass[:], wantPass[:])
	return (userMatch & passMatch) == 1
}

func isMutationMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

func validMutationContentType(r *http.Request) bool {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	hx := r.Header.Get("HX-Request") != ""

	if ct == "" {
		// Allow htmx requests with empty body (e.g. hx-delete / hx-post without parameters).
		return hx && r.ContentLength == 0
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	if mediaType == "application/json" {
		return true
	}
	if mediaType == "application/x-www-form-urlencoded" && hx {
		return true
	}
	return false
}

// --- JSON & HTTP helpers ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": redact.String(msg)})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func parsePathInt64(r *http.Request, name string) (int64, error) {
	raw := r.PathValue(name)
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid " + name)
	}
	return id, nil
}

func parsePagination(r *http.Request) (limit, offset int, err error) {
	q := r.URL.Query()
	limit = defaultLimit
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			return 0, 0, errors.New("invalid limit")
		}
		if v > 0 {
			limit = v
		}
		if limit > maxLimit {
			limit = maxLimit
		}
	}
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			return 0, 0, errors.New("invalid offset")
		}
		offset = v
	}
	return limit, offset, nil
}

func parseQueryBool(r *http.Request, key string) (bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return false, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, errors.New("invalid " + key)
	}
	return v, nil
}

func parseQueryListIDs(r *http.Request) ([]catalog.ListID, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("list_id"))
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]catalog.ListID, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		id, err := strconv.ParseInt(p, 10, 64)
		if err != nil || id <= 0 {
			return nil, errors.New("invalid list_id")
		}
		out = append(out, catalog.ListID(id))
	}
	return out, nil
}

func parseQueryInt64(r *http.Request, key string) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, errors.New("invalid " + key)
	}
	return v, nil
}

func slicePage[T any](items []T, limit, offset int) []T {
	if offset >= len(items) {
		return []T{}
	}
	end := min(offset+limit, len(items))
	return items[offset:end]
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// mapError maps domain errors to HTTP status codes and safe, redacted messages.
func (a *api) mapError(err error) (int, string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, "not found"
	case errors.Is(err, store.ErrInvalidGroup):
		return http.StatusBadRequest, redact.String(err.Error())
	case errors.Is(err, catalogsync.ErrSyncRunning):
		return http.StatusConflict, "sync already running"
	case errors.Is(err, vod.ErrInUse):
		return http.StatusConflict, "vod entry is in use"
	case errors.Is(err, slots.ErrBusy):
		return http.StatusServiceUnavailable, redact.String(err.Error())
	case errors.Is(err, vod.ErrClosed):
		return http.StatusServiceUnavailable, "vod cache closed"
	case errors.Is(err, upstream.ErrRateLimited):
		return http.StatusServiceUnavailable, redact.String(err.Error())
	case errors.Is(err, upstream.ErrAuth):
		return http.StatusBadGateway, redact.String(err.Error())
	case errors.Is(err, upstream.ErrNotSupported):
		return http.StatusBadRequest, redact.String(err.Error())
	default:
		msg := err.Error()
		if strings.Contains(msg, "UNIQUE constraint failed") {
			return http.StatusConflict, "resource already exists"
		}
		if strings.Contains(msg, "FOREIGN KEY constraint failed") {
			return http.StatusBadRequest, "referenced resource does not exist"
		}
		var statusErr *upstream.StatusError
		if errors.As(err, &statusErr) {
			return http.StatusBadGateway, redact.String(statusErr.Error())
		}
		a.log.Error("admin api internal error", "err", redact.String(msg))
		return http.StatusInternalServerError, "internal server error"
	}
}

// writeMappedError translates domain errors into appropriate HTTP status codes.
func (a *api) writeMappedError(w http.ResponseWriter, err error) {
	status, msg := a.mapError(err)
	writeError(w, status, msg)
}
