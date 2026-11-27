package admin

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gnespolino/iptv-proxy/internal/app"
	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/redact"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

//go:embed ui/templates/*.html ui/static/*
var uiFS embed.FS

const (
	accountCacheTTL    = 15 * time.Second
	accountFetchWindow = 2 * time.Second
	catalogPageSize    = 100
)

type cachedAccount struct {
	info      upstream.AccountInfo
	fetchedAt time.Time
	err       string
}

type uiHandler struct {
	a         *api
	c         *app.Components
	tmpl      *template.Template
	loc       *time.Location
	version   string
	playerURL string
	startedAt time.Time

	acctMu    sync.Mutex
	acctCache map[catalog.ListID]cachedAccount
}

type pageMeta struct {
	Title     string
	Nav       string
	Version   string
	PlayerURL string
	OIDCUser  string
	StartedAt time.Time
	Uptime    time.Duration
	Flash     string
	FlashKind string
}

func (u *uiHandler) newPageMeta(ctx context.Context, title, nav string) pageMeta {
	return pageMeta{
		Title:     title,
		Nav:       nav,
		Version:   u.version,
		PlayerURL: u.playerURL,
		OIDCUser:  oidcUserFromContext(ctx),
		StartedAt: u.startedAt,
		Uptime:    time.Since(u.startedAt),
	}
}

type flashData struct {
	Flash     string
	FlashKind string
}

// RegisterUI attaches the htmx admin UI routes and embedded static assets onto mux.
func RegisterUI(mux *http.ServeMux, opt Options) {
	u := newUI(opt)

	staticSub, err := fs.Sub(uiFS, "ui/static")
	if err != nil {
		panic(fmt.Errorf("admin ui static fs: %w", err))
	}
	staticServer := http.StripPrefix("/static/", http.FileServerFS(staticSub))
	mux.Handle("GET /static/", staticServer)

	// Full pages
	mux.HandleFunc("GET /{$}", u.handleDashboardPage)
	mux.HandleFunc("GET /lists", u.handleListsPage)
	mux.HandleFunc("GET /profiles", u.handleProfilesPage)
	mux.HandleFunc("GET /catalog", u.handleCatalogPage)
	mux.HandleFunc("GET /dedup", u.handleDedupPage)
	mux.HandleFunc("GET /vod", u.handleVODPage)

	// Dashboard partials & actions
	mux.HandleFunc("GET /ui/dashboard", u.handleDashboardPanel)
	mux.HandleFunc("POST /ui/live/takeover", u.handleUITakeover)

	// Lists partials & actions
	mux.HandleFunc("POST /ui/lists", u.handleUICreateList)
	mux.HandleFunc("POST /ui/lists/{id}", u.handleUIUpdateList)
	mux.HandleFunc("DELETE /ui/lists/{id}", u.handleUIDeleteList)
	mux.HandleFunc("POST /ui/lists/{id}/sync", u.handleUISyncList)
	mux.HandleFunc("POST /ui/lists/{id}/epg", u.handleUIRefreshEPG)

	// Profiles partials & actions
	mux.HandleFunc("POST /ui/profiles", u.handleUICreateProfile)
	mux.HandleFunc("POST /ui/profiles/{id}", u.handleUIUpdateProfile)
	mux.HandleFunc("DELETE /ui/profiles/{id}", u.handleUIDeleteProfile)

	// Catalog partials & actions
	mux.HandleFunc("GET /ui/catalog/browse", u.handleUICatalogBrowse)
	mux.HandleFunc("GET /ui/catalog/items", u.handleUICatalogItems)
	mux.HandleFunc("GET /ui/catalog/search", u.handleUICatalogSearch)
	mux.HandleFunc("GET /ui/catalog/series/{id}", u.handleUICatalogSeriesDetail)
	mux.HandleFunc("PATCH /ui/catalog/categories/{id}", u.handleUIPatchCategory)
	mux.HandleFunc("PATCH /ui/catalog/streams/{id}", u.handleUIPatchStream)
	mux.HandleFunc("PATCH /ui/catalog/series/{id}", u.handleUIPatchSeries)
	mux.HandleFunc("PUT /ui/catalog/streams/{id}/settings", u.handleUIStreamSettings)
	mux.HandleFunc("POST /ui/catalog/vod/prefetch", u.handleUIVODPrefetch)

	// VOD partials & actions
	mux.HandleFunc("GET /ui/vod/list", u.handleUIVODList)
	mux.HandleFunc("PUT /ui/vod/{key}/expiry", u.handleUIVODExpiry)
	mux.HandleFunc("PUT /ui/vod/{key}/pin", u.handleUIVODPin)
	mux.HandleFunc("DELETE /ui/vod/{key}", u.handleUIVODDelete)

	// Dedup partials & actions
	mux.HandleFunc("GET /ui/dedup/groups", u.handleUIDedupGroups)
	mux.HandleFunc("POST /ui/dedup/settings", u.handleUIDedupSettings)
	mux.HandleFunc("POST /ui/dedup/rebuild", u.handleUIDedupRebuild)
	mux.HandleFunc("POST /ui/dedup/groups/{id}/move", u.handleUIDedupMove)
	mux.HandleFunc("DELETE /ui/dedup/groups/{id}/members/{stream_id}", u.handleUIDedupSplit)

	registerExtraUI(mux, u)
}

func newUI(opt Options) *uiHandler {
	a := newAPI(opt)
	loc, err := time.LoadLocation("Europe/Rome")
	if err != nil {
		loc = time.FixedZone("CET", 3600)
	}
	playerURL := "/watch"
	if opt.C != nil && opt.C.Config.PlayerURL != "" {
		playerURL = opt.C.Config.PlayerURL
	}
	u := &uiHandler{
		a:         a,
		c:         opt.C,
		loc:       loc,
		version:   a.version,
		playerURL: playerURL,
		startedAt: a.startedAt,
		acctCache: make(map[catalog.ListID]cachedAccount),
	}

	funcs := template.FuncMap{
		"fmtBytes":    fmtBytes,
		"fmtDuration": fmtDuration,
		"since":       func(t time.Time) string { return fmtDuration(time.Since(t)) },
		"fmtTime":     u.fmtTime,
		"fmtExpiry":   u.fmtExpiry,
		"fmtFloat1":   func(v float64) string { return fmt.Sprintf("%.1f", v) },
		"pct":         calcPct,
		"redactURL":   redact.URL,
		"bufferPct": func(sec float64) int { // a full bar is 30 s of buffer
			if sec <= 0 {
				return 0
			}
			return min(100, int(sec*100/30))
		},
		"stateLabel": func(s string) string {
			switch s {
			case "starting":
				return "in avvio"
			case "reconnecting":
				return "si sta ricollegando al provider"
			case "lingering":
				return "in chiusura"
			default:
				return s
			}
		},
		"kindOptions": func() []struct {
			Kind  catalog.Kind
			Label string
		} {
			return []struct {
				Kind  catalog.Kind
				Label string
			}{{catalog.KindLive, "Canali"}, {catalog.KindMovie, "Film"}, {catalog.KindSeries, "Serie"}}
		},
		"catItem": func(ws catalogWorkspaceData, it categoryItemView) categoryItemData {
			return categoryItemData{Item: it, ListID: ws.ListID, Kind: ws.Kind, CategoryID: ws.CategoryID,
				IncludeHidden: ws.IncludeHidden, ShowListName: len(ws.Lists) > 1, Count: it.Count}
		},
		"holderLabel": func(p string) string {
			switch p {
			case "live":
				return "canale in diretta"
			case "vod":
				return "film o episodio"
			case "vod-prefetch":
				return "download programmato"
			default:
				return p
			}
		},
		"displayName": func(name, custom string) string {
			if custom != "" {
				return custom
			}
			return name
		},
		"hasList": func(ids []catalog.ListID, id catalog.ListID) bool {
			for _, x := range ids {
				if x == id {
					return true
				}
			}
			return false
		},
		"qualityLabel": func(q catalog.QualityTier) string {
			switch q {
			case catalog.Quality4K:
				return "4K"
			case catalog.QualityFHD:
				return "FHD"
			case catalog.QualityHD:
				return "HD"
			case catalog.QualitySD:
				return "SD"
			default:
				return ""
			}
		},
		"lastIdx": func(n int) int { return n - 1 },
	}

	tmpl, err := template.New("ui").Funcs(funcs).ParseFS(uiFS, "ui/templates/*.html")
	if err != nil {
		panic(fmt.Errorf("admin ui templates: %w", err))
	}
	u.tmpl = tmpl
	return u
}

func (u *uiHandler) render(w http.ResponseWriter, name string, data any) {
	u.renderStatus(w, http.StatusOK, name, data)
}

func (u *uiHandler) renderStatus(w http.ResponseWriter, status int, name string, data any) {
	var buf bytes.Buffer
	if err := u.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		u.a.log.Error("render template failed", "template", name, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

func (u *uiHandler) writeFlashError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	safe := redact.String(msg)
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Retarget", "#flash")
		w.Header().Set("HX-Reswap", "innerHTML")
		u.renderStatus(w, status, "flash_fragment", flashData{
			Flash:     safe,
			FlashKind: "error",
		})
		return
	}
	http.Error(w, safe, status)
}

func (u *uiHandler) writeMappedUIError(w http.ResponseWriter, r *http.Request, err error) {
	status, msg := u.a.mapError(err)
	u.writeFlashError(w, r, status, msg)
}

func (u *uiHandler) parseForm(w http.ResponseWriter, r *http.Request) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	return r.ParseForm()
}

func (u *uiHandler) fmtTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.In(u.loc).Format("02/01/2006 15:04:05")
}

func (u *uiHandler) fmtExpiry(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "mai"
	}
	return t.In(u.loc).Format("02/01/2006 15:04")
}

func fmtBytes(b int64) string {
	if b < 0 {
		b = 0
	}
	const (
		kiB = 1024
		miB = 1024 * kiB
		giB = 1024 * miB
		tiB = 1024 * giB
	)
	switch {
	case b >= tiB:
		return fmt.Sprintf("%.2f TiB", float64(b)/float64(tiB))
	case b >= giB:
		return fmt.Sprintf("%.2f GiB", float64(b)/float64(giB))
	case b >= miB:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(miB))
	case b >= kiB:
		return fmt.Sprintf("%.0f KiB", float64(b)/float64(kiB))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func fmtDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		m := int(d.Minutes())
		s := int(d.Seconds()) % 60
		return fmt.Sprintf("%dm %ds", m, s)
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if h >= 24 {
		days := h / 24
		h = h % 24
		return fmt.Sprintf("%dg %dh %dm", days, h, m)
	}
	return fmt.Sprintf("%dh %dm", h, m)
}

func calcPct(part, total int64) int {
	if total <= 0 || part <= 0 {
		return 0
	}
	if part >= total {
		return 100
	}
	return int(part * 100 / total)
}

func itemInitials(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "?"
	}
	r, _ := utf8.DecodeRuneInString(name)
	return strings.ToUpper(string(r))
}

func parseFormBool(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "on", "yes":
		return true, true
	case "0", "false", "off", "no":
		return false, true
	default:
		return false, false
	}
}

func parseListIDsForm(vals []string) []catalog.ListID {
	out := make([]catalog.ListID, 0, len(vals))
	for _, raw := range vals {
		id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err == nil && id > 0 {
			out = append(out, catalog.ListID(id))
		}
	}
	return out
}
