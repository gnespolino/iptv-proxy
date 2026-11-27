package player

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/redact"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/xtream"
)

const (
	sessionCookieName = "iptvp_session"
	sessionTTL        = 30 * 24 * time.Hour
	maxBodyBytes      = 1 << 20 // 1 MiB
	defaultLimit      = 100
	maxLimit          = 500
	defaultSearchLim  = 50
	maxSearchLim      = 200
	purgeInterval     = time.Hour
)

// Deps are the components required by the player web app and Client API.
type Deps struct {
	Store     *store.Store
	Live      *live.Engine
	VOD       xtream.VODServer
	Sync      xtream.InfoSource
	EPG       xtream.EPG
	Arbiter   *slots.Arbiter
	Logger    *slog.Logger
	Version   string
	PublicURL string // optional base URL for external-url (e.g. http://192.168.1.10:8095)
	Now       func() time.Time
}

type handler struct {
	d       Deps
	log     *slog.Logger
	version string
	limiter *failLimiter

	purgeMu   sync.Mutex
	lastPurge time.Time
}

// NewHandler returns an http.Handler serving /watch, /watch/... and /api/client/v1/...
func NewHandler(d Deps) http.Handler {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	ver := d.Version
	if ver == "" {
		ver = "dev"
	}
	h := &handler{
		d:       d,
		log:     d.Logger,
		version: ver,
		limiter: newFailLimiter(10, time.Minute, d.Now),
	}

	mux := http.NewServeMux()

	// Web app assets and entrypoints.
	h.registerWeb(mux)

	// Auth endpoints.
	mux.HandleFunc("POST /api/client/v1/login", h.handleLogin)
	mux.HandleFunc("POST /api/client/v1/logout", h.handleLogout)
	mux.HandleFunc("GET /api/client/v1/me", h.handleMe)

	// Catalog & EPG endpoints.
	mux.HandleFunc("GET /api/client/v1/categories", h.handleCategories)
	mux.HandleFunc("GET /api/client/v1/streams", h.handleStreams)
	mux.HandleFunc("GET /api/client/v1/series", h.handleSeriesList)
	mux.HandleFunc("GET /api/client/v1/series/{id}", h.handleSeriesDetail)
	mux.HandleFunc("GET /api/client/v1/search", h.handleSearch)
	mux.HandleFunc("POST /api/client/v1/favorites", h.handleFavorites)
	mux.HandleFunc("GET /api/client/v1/epg/now", h.handleEPGNow)

	// Playback & external URL endpoints.
	mux.HandleFunc("GET /api/client/v1/stream/live/{id}", h.handleStreamLive)
	mux.HandleFunc("GET /api/client/v1/stream/movie/{id}", h.handleStreamMovie)
	mux.HandleFunc("GET /api/client/v1/stream/episode/{id}", h.handleStreamEpisode)
	mux.HandleFunc("GET /api/client/v1/external-url/{kind}/{id}", h.handleExternalURL)

	return mux
}

// MatchPath reports whether path belongs to the dedicated web player or Client API.
func MatchPath(path string) bool {
	return path == "/watch" || strings.HasPrefix(path, "/watch/") || strings.HasPrefix(path, "/api/client/v1/")
}

// ParseCapable4K reads and validates the 4K/HEVC capability hint from the query
// string (?capable_4k=0|1) or header (X-IPTVP-Capable-4K). Query takes precedence.
func ParseCapable4K(r *http.Request) (capable bool, specified bool, err error) {
	raw := strings.TrimSpace(r.URL.Query().Get("capable_4k"))
	if raw == "" {
		raw = strings.TrimSpace(r.Header.Get("X-IPTVP-Capable-4K"))
	}
	if raw == "" {
		return false, false, nil
	}
	switch strings.ToLower(raw) {
	case "1", "true":
		return true, true, nil
	case "0", "false":
		return false, true, nil
	default:
		return false, false, fmt.Errorf("invalid capable_4k value %q: expected 0 or 1", raw)
	}
}

// ---------- auth & sessions ----------

type profileDTO struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type loginResponse struct {
	Token     string     `json:"token"`
	ExpiresAt string     `json:"expires_at"`
	Profile   profileDTO `json:"profile"`
}

func (h *handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if h.limiter.blocked(ip) {
		writeError(w, http.StatusTooManyRequests, "too many failed attempts")
		return
	}

	var req loginRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		h.limiter.fail(ip)
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	p, err := h.d.Store.ProfileByCredentials(r.Context(), req.Username, req.Password)
	if err != nil || !p.Enabled {
		h.limiter.fail(ip)
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	token, err := generateToken()
	if err != nil {
		h.log.Error("generate player session token", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	now := h.d.Now().UTC()
	expiresAt := now.Add(sessionTTL)
	if err := h.d.Store.CreatePlayerSession(r.Context(), hashToken(token), p.ID, expiresAt); err != nil {
		h.log.Error("create player session", "profile_id", p.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	h.maybePurgeExpired(r, now)

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   isSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
		Expires:  expiresAt,
		MaxAge:   int(sessionTTL / time.Second),
	})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, loginResponse{
		Token:     token,
		ExpiresAt: expiresAt.Format(time.RFC3339),
		Profile:   toProfileDTO(p),
	})
}

func (h *handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	_, tokenHash, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if err := h.d.Store.DeletePlayerSession(r.Context(), tokenHash); err != nil {
		h.log.Warn("delete player session", "err", err)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   isSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type slotHolderDTO struct {
	ListID  catalog.ListID `json:"list_id"`
	Client  string         `json:"client"`
	Purpose string         `json:"purpose"`
	Title   string         `json:"title,omitempty"`
}

type slotsStatusDTO struct {
	OnAir   bool            `json:"on_air"`
	Summary string          `json:"summary"`
	Holders []slotHolderDTO `json:"holders"`
}

type meResponse struct {
	Profile profileDTO     `json:"profile"`
	Version string         `json:"version"`
	Slots   slotsStatusDTO `json:"slots"`
}

func (h *handler) handleMe(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.authScope(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, meResponse{
		Profile: toProfileDTO(sc.p),
		Version: h.version,
		Slots:   h.buildSlotsStatus(r, sc),
	})
}

func (h *handler) buildSlotsStatus(r *http.Request, sc scope) slotsStatusDTO {
	out := slotsStatusDTO{Holders: []slotHolderDTO{}}
	if h.d.Arbiter == nil || len(sc.ids) == 0 {
		return out
	}
	liveNames := map[string]string{}
	if h.d.Live != nil {
		for _, s := range h.d.Live.Sessions() {
			liveNames["live:"+strconv.FormatInt(s.StreamID, 10)] = s.Name
		}
	}
	snap := h.d.Arbiter.Snapshot()
	ids := append([]catalog.ListID(nil), sc.ids...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var parts []string
	for _, id := range ids {
		for _, hold := range snap[id] {
			title := liveNames[hold.Key]
			if title == "" {
				title = h.vodHolderTitle(r, hold)
			}
			who := hold.Client
			if who == "" {
				who = "download"
			}
			if idx := strings.Index(who, " ("); idx > 0 {
				who = who[:idx]
			}
			out.Holders = append(out.Holders, slotHolderDTO{
				ListID:  id,
				Client:  who,
				Purpose: hold.Purpose,
				Title:   title,
			})
			if title != "" {
				parts = append(parts, who+", "+title)
			} else {
				parts = append(parts, who)
			}
		}
	}
	out.OnAir = len(out.Holders) > 0
	out.Summary = strings.Join(parts, "; ")
	return out
}

func (h *handler) vodHolderTitle(r *http.Request, hold slots.Holder) string {
	key := strings.TrimPrefix(hold.Key, "vod:")
	kind, idStr, ok := strings.Cut(key, ":")
	if !ok {
		return hold.Purpose
	}
	id, _ := strconv.ParseInt(idStr, 10, 64)
	switch kind {
	case "m":
		if s, err := h.d.Store.GetStream(r.Context(), id); err == nil {
			return displayName(s.Name, s.CustomName)
		}
	case "e":
		if e, ser, err := h.d.Store.GetEpisode(r.Context(), id); err == nil {
			return fmt.Sprintf("%s S%02dE%02d", displayName(ser.Name, ser.CustomName), e.Season, e.Number)
		}
	}
	return "film"
}

func (h *handler) authenticate(w http.ResponseWriter, r *http.Request) (catalog.Profile, string, bool) {
	token := extractToken(r)
	if token == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return catalog.Profile{}, "", false
	}
	th := hashToken(token)
	p, err := h.d.Store.LookupPlayerSession(r.Context(), th, h.d.Now())
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			h.log.Error("lookup player session", "err", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return catalog.Profile{}, "", false
		}
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return catalog.Profile{}, "", false
	}
	return p, th, true
}

func (h *handler) authScope(w http.ResponseWriter, r *http.Request) (scope, bool) {
	p, _, ok := h.authenticate(w, r)
	if !ok {
		return scope{}, false
	}
	sc, err := h.scope(r.Context(), p)
	if err != nil {
		h.log.Error("build profile scope", "profile_id", p.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return scope{}, false
	}
	return sc, true
}

func (h *handler) maybePurgeExpired(r *http.Request, now time.Time) {
	h.purgeMu.Lock()
	due := now.Sub(h.lastPurge) >= purgeInterval
	if due {
		h.lastPurge = now
	}
	h.purgeMu.Unlock()
	if due {
		_ = h.d.Store.PurgeExpiredPlayerSessions(r.Context(), now)
	}
}

func extractToken(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			if tok := strings.TrimSpace(auth[7:]); tok != "" {
				return tok
			}
		}
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		return c.Value
	}
	return ""
}

func generateToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func toProfileDTO(p catalog.Profile) profileDTO {
	return profileDTO{
		ID:       p.ID,
		Name:     p.Name,
		Username: p.Username,
	}
}

func (h *handler) clientInfo(r *http.Request, p catalog.Profile) live.ClientInfo {
	return live.ClientInfo{
		ProfileID: p.ID,
		Name:      p.Name,
		Addr:      clientIP(r),
	}
}

// clientIP returns the remote IP; X-Forwarded-For is trusted only from loopback.
func clientIP(r *http.Request) string {
	host := remoteHost(r.RemoteAddr)
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first, _, _ := strings.Cut(xff, ",")
			if f := strings.TrimSpace(first); f != "" {
				return f
			}
		}
	}
	return host
}

func remoteHost(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

func isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if ip := net.ParseIP(remoteHost(r.RemoteAddr)); ip != nil && ip.IsLoopback() {
		return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
	}
	return false
}

// ---------- rate limiter ----------

type failLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	now    func() time.Time
	hits   map[string][]time.Time
}

func newFailLimiter(maxAttempts int, window time.Duration, now func() time.Time) *failLimiter {
	return &failLimiter{max: maxAttempts, window: window, now: now, hits: make(map[string][]time.Time)}
}

func (l *failLimiter) prune(ip string) []time.Time {
	cut := l.now().Add(-l.window)
	hs := l.hits[ip]
	i := 0
	for i < len(hs) && hs[i].Before(cut) {
		i++
	}
	hs = hs[i:]
	if len(hs) == 0 {
		delete(l.hits, ip)
	} else {
		l.hits[ip] = hs
	}
	return hs
}

func (l *failLimiter) blocked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.prune(ip)) >= l.max
}

func (l *failLimiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hits[ip] = append(l.prune(ip), l.now())
}

// ---------- JSON & parsing helpers ----------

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
	return json.NewDecoder(r.Body).Decode(dst)
}

func parsePathInt64(r *http.Request, name string) (int64, error) {
	raw := r.PathValue(name)
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid " + name)
	}
	return id, nil
}

func parsePagination(r *http.Request, defLimit, capLimit int) (limit, offset int, err error) {
	q := r.URL.Query()
	limit = defLimit
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			return 0, 0, errors.New("invalid limit")
		}
		if v > 0 {
			limit = v
		}
		if limit > capLimit {
			limit = capLimit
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

func parseQueryBool(r *http.Request, key string) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func slicePage[T any](items []T, limit, offset int) []T {
	if offset >= len(items) {
		return []T{}
	}
	end := min(offset+limit, len(items))
	return items[offset:end]
}

func displayName(name, custom string) string {
	if custom != "" {
		return custom
	}
	return name
}
