package player_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/app"
	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/config"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/player"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

const (
	provUser = "provuser"
	provPass = "provsecret"
)

type playerEnv struct {
	t    *testing.T
	fake *fake.Server
	base string
	c    *app.Components
	srv  *httptest.Server
	cl   *http.Client
	ctx  context.Context
	now  time.Time
}

func newPlayerEnv(t *testing.T) *playerEnv {
	t.Helper()
	f := fake.New(fake.DefaultCatalog(), fake.Options{
		Username: provUser,
		Password: provPass,
		MaxConns: 1,
	})
	base := f.Start()
	dir := t.TempDir()
	cfg := config.Config{
		DataDir:           dir,
		DBPath:            filepath.Join(dir, "iptv.db"),
		VODCacheDir:       filepath.Join(dir, "vod"),
		VODCacheMaxGB:     1,
		LiveDelay:         200 * time.Millisecond,
		LiveBuffer:        10 * time.Second,
		LiveLinger:        300 * time.Millisecond,
		SyncInterval:      time.Hour,
		EPGInterval:       time.Hour,
		AdminUser:         "admin",
		AdminPassword:     "adminsecret",
		BootstrapListURL:  base + "/get.php?username=" + provUser + "&password=" + provPass + "&type=m3u_plus&output=ts",
		BootstrapProfiles: "Salotto:salotto:salotto-pass-99,Camera:camera:camera-pass-88",
	}
	ctx := context.Background()
	c, err := app.Build(ctx, cfg, nil)
	if err != nil {
		f.Close()
		t.Fatalf("build app: %v", err)
	}
	if err := c.Sync.SyncNow(ctx, 1); err != nil {
		_ = c.Close()
		f.Close()
		t.Fatalf("sync list 1: %v", err)
	}

	env := &playerEnv{
		t:    t,
		fake: f,
		base: base,
		c:    c,
		cl:   &http.Client{Timeout: 15 * time.Second},
		ctx:  ctx,
		now:  time.Now().UTC().Truncate(time.Second),
	}
	h := player.NewHandler(player.Deps{
		Store:   c.Store,
		Live:    c.Live,
		VOD:     c.VOD,
		Sync:    c.Sync,
		EPG:     c.EPG,
		Arbiter: c.Arbiter,
		Version: "test-1.0",
		Now:     func() time.Time { return env.now },
	})
	env.srv = httptest.NewServer(h)
	t.Cleanup(func() {
		env.srv.Close()
		_ = c.Close()
		f.Close()
	})
	return env
}

func (e *playerEnv) login(user, pass string) (*http.Response, map[string]any, string) {
	e.t.Helper()
	body, _ := json.Marshal(map[string]string{"username": user, "password": pass})
	resp, err := e.cl.Post(e.srv.URL+"/api/client/v1/login", "application/json", bytes.NewReader(body))
	if err != nil {
		e.t.Fatalf("POST login: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	tok, _ := out["token"].(string)
	return resp, out, tok
}

func (e *playerEnv) doJSON(method, path, token string, payload any) (*http.Response, []byte) {
	e.t.Helper()
	var body io.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, body)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.cl.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

func TestAuthLoginCookieBearerRateLimitRevocationAndNoLeak(t *testing.T) {
	env := newPlayerEnv(t)

	// Unauthenticated /me returns 401.
	resp, _ := env.doJSON(http.MethodGet, "/api/client/v1/me", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /me = %d, want 401", resp.StatusCode)
	}

	// Valid login returns 200, HttpOnly cookie, and Bearer token.
	loginResp, data, token := env.login("salotto", "salotto-pass-99")
	if loginResp.StatusCode != http.StatusOK || token == "" {
		t.Fatalf("login failed: status=%d data=%v", loginResp.StatusCode, data)
	}
	var sessionCookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == "iptvp_session" {
			sessionCookie = c
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected HttpOnly SameSite=Lax iptvp_session cookie, got %+v", sessionCookie)
	}

	// Bearer token works on /me and does not leak password.
	resp, raw := env.doJSON(http.MethodGet, "/api/client/v1/me", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /me with Bearer = %d: %s", resp.StatusCode, raw)
	}
	if strings.Contains(string(raw), "salotto-pass-99") || strings.Contains(string(raw), provPass) {
		t.Fatalf("/me leaked secret: %s", raw)
	}

	// Cookie auth also works on /me.
	req, _ := http.NewRequest(http.MethodGet, env.srv.URL+"/api/client/v1/me", nil)
	req.AddCookie(sessionCookie)
	cResp, err := env.cl.Do(req)
	if err != nil {
		t.Fatalf("GET /me with cookie: %v", err)
	}
	_ = cResp.Body.Close()
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /me with cookie = %d, want 200", cResp.StatusCode)
	}

	// Logout revokes session immediately.
	resp, _ = env.doJSON(http.MethodPost, "/api/client/v1/logout", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /logout = %d, want 200", resp.StatusCode)
	}
	resp, _ = env.doJSON(http.MethodGet, "/api/client/v1/me", token, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /me after logout = %d, want 401", resp.StatusCode)
	}

	// Password change revokes existing session immediately.
	_, _, token2 := env.login("salotto", "salotto-pass-99")
	profs, _ := env.c.Store.Profiles(env.ctx)
	var salotto catalog.Profile
	for _, p := range profs {
		if p.Username == "salotto" {
			salotto = p
		}
	}
	salotto.Password = "salotto-new-pass"
	if err := env.c.Store.UpdateProfile(env.ctx, salotto); err != nil {
		t.Fatalf("update password: %v", err)
	}
	resp, _ = env.doJSON(http.MethodGet, "/api/client/v1/me", token2, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /me after password change = %d, want 401", resp.StatusCode)
	}

	// Disabling profile revokes existing session immediately.
	_, _, token3 := env.login("salotto", "salotto-new-pass")
	salotto.Enabled = false
	if err := env.c.Store.UpdateProfile(env.ctx, salotto); err != nil {
		t.Fatalf("disable profile: %v", err)
	}
	resp, _ = env.doJSON(http.MethodGet, "/api/client/v1/me", token3, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /me after disable = %d, want 401", resp.StatusCode)
	}

	// Rate limiter: 10 failed logins -> 401, 11th -> 429.
	for i := 0; i < 10; i++ {
		r, _, _ := env.login("camera", "wrong-password")
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("failed attempt %d = %d, want 401", i+1, r.StatusCode)
		}
	}
	r, _, _ := env.login("camera", "camera-pass-88")
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("11th attempt = %d, want 429", r.StatusCode)
	}
}

func TestProfileIsolationEPGStreamsMoviesFavoritesAndCapable4K(t *testing.T) {
	env := newPlayerEnv(t)

	// Create a second list with its own channel, and keep Salotto on list 1 only.
	list2ID, err := env.c.Store.CreateList(env.ctx, catalog.List{
		Name:     "Lista2",
		BaseURL:  env.base,
		Username: provUser,
		Password: provPass,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("create list 2: %v", err)
	}
	if _, err := env.c.Store.ApplySnapshot(env.ctx, list2ID, catalog.Snapshot{
		Categories: []catalog.SnapCategory{{Kind: catalog.KindLive, UpstreamID: "99", Name: "Privata"}},
		Streams:    []catalog.SnapStream{{Kind: catalog.KindLive, UpstreamID: "999", CategoryUpstreamID: "99", Name: "Canale Privato", ContainerExt: "ts"}},
	}); err != nil {
		t.Fatalf("apply snap list 2: %v", err)
	}
	list2Streams, _ := env.c.Store.Streams(env.ctx, store.StreamFilter{ListIDs: []catalog.ListID{list2ID}})
	if len(list2Streams) == 0 {
		t.Fatal("expected list 2 stream")
	}
	forbiddenStreamID := list2Streams[0].ID

	// Restrict Camera profile to exclude the first live category of list 1.
	liveCats, _ := env.c.Store.Categories(env.ctx, store.CategoryFilter{ListIDs: []catalog.ListID{1}, Kind: catalog.KindLive})
	if len(liveCats) == 0 {
		t.Fatal("expected live categories")
	}
	profs, _ := env.c.Store.Profiles(env.ctx)
	var cameraID int64
	for _, p := range profs {
		if p.Username == "camera" {
			cameraID = p.ID
		}
	}
	if err := env.c.Store.SetProfileCategories(env.ctx, cameraID, []int64{liveCats[0].ID}, true); err != nil {
		t.Fatalf("exclude category for camera: %v", err)
	}

	// Seed EPG programmes (now & next) for the first live stream that has an EPGChannelID.
	liveStreams, _ := env.c.Store.Streams(env.ctx, store.StreamFilter{ListIDs: []catalog.ListID{1}, Kind: catalog.KindLive})
	if len(liveStreams) < 2 {
		t.Fatal("expected live streams")
	}
	var ch, otherCh catalog.Stream
	for _, s := range liveStreams {
		if ch.ID == 0 && s.EPGChannelID != "" {
			ch = s
		} else if otherCh.ID == 0 && s.ID != ch.ID {
			otherCh = s
		}
	}
	if ch.ID == 0 {
		t.Fatal("expected a live stream with EPGChannelID")
	}
	nowSec := env.now.Unix()
	if _, err := env.c.Store.DB().ExecContext(env.ctx,
		`INSERT INTO epg_programme (list_id, channel_id, start, stop, title, description, lang) VALUES
		 (?, ?, ?, ?, 'TG1 Sera', 'Notiziario', 'it'),
		 (?, ?, ?, ?, 'Film della Sera', 'Commedia', 'it')`,
		ch.ListID, ch.EPGChannelID, nowSec-600, nowSec+1200,
		ch.ListID, ch.EPGChannelID, nowSec+1200, nowSec+4800,
	); err != nil {
		t.Fatalf("insert epg: %v", err)
	}

	_, _, salottoTok := env.login("salotto", "salotto-pass-99")
	_, _, cameraTok := env.login("camera", "camera-pass-88")

	// Salotto cannot access list 2 stream -> 404.
	resp, _ := env.doJSON(http.MethodGet, fmt.Sprintf("/api/client/v1/stream/live/%d", forbiddenStreamID), salottoTok, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("forbidden list stream = %d, want 404", resp.StatusCode)
	}

	// Camera cannot see or stream channels in its excluded category.
	resp, raw := env.doJSON(http.MethodGet, "/api/client/v1/categories?kind=live", cameraTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("camera categories = %d", resp.StatusCode)
	}
	if strings.Contains(string(raw), liveCats[0].Name) {
		t.Fatalf("camera saw excluded category %q: %s", liveCats[0].Name, raw)
	}
	resp, _ = env.doJSON(http.MethodGet, fmt.Sprintf("/api/client/v1/stream/live/%d", ch.ID), cameraTok, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("camera excluded category stream = %d, want 404", resp.StatusCode)
	}

	// Salotto streams?kind=live includes EPG now/next and no password leak.
	resp, raw = env.doJSON(http.MethodGet, "/api/client/v1/streams?kind=live", salottoTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("streams live = %d: %s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "TG1 Sera") || !strings.Contains(string(raw), "Film della Sera") {
		t.Fatalf("expected EPG now/next in live streams response: %s", raw)
	}
	if strings.Contains(string(raw), "salotto-pass-99") || strings.Contains(string(raw), provPass) {
		t.Fatalf("streams leaked password: %s", raw)
	}

	// /epg/now?ids=... returns now/next for visible channels.
	resp, raw = env.doJSON(http.MethodGet, fmt.Sprintf("/api/client/v1/epg/now?ids=%d,%d", ch.ID, forbiddenStreamID), salottoTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("epg/now = %d: %s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "TG1 Sera") || strings.Contains(string(raw), fmt.Sprintf(`"%d"`, forbiddenStreamID)) {
		t.Fatalf("unexpected epg/now response: %s", raw)
	}

	// Favorites toggle updates state and shows up in favorites=1.
	resp, _ = env.doJSON(http.MethodPost, "/api/client/v1/favorites", salottoTok, map[string]any{
		"kind": "live", "id": ch.ID, "favorite": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST favorites = %d", resp.StatusCode)
	}
	resp, raw = env.doJSON(http.MethodGet, "/api/client/v1/streams?kind=live&favorites=1", salottoTok, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), ch.Name) {
		t.Fatalf("favorites=1 did not contain channel: %d %s", resp.StatusCode, raw)
	}

	// Invalid capable_4k returns 400.
	resp, _ = env.doJSON(http.MethodGet, fmt.Sprintf("/api/client/v1/stream/live/%d?capable_4k=maybe", ch.ID), salottoTok, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid capable_4k = %d, want 400", resp.StatusCode)
	}

	// Live stream with capable_4k=1 streams MPEG-TS and registers Salotto ClientInfo.
	liveCtx, cancelLive := context.WithCancel(env.ctx)
	req, _ := http.NewRequestWithContext(liveCtx, http.MethodGet, fmt.Sprintf("%s/api/client/v1/stream/live/%d?capable_4k=1", env.srv.URL, ch.ID), nil)
	req.Header.Set("Authorization", "Bearer "+salottoTok)
	liveResp, err := env.cl.Do(req)
	if err != nil {
		cancelLive()
		t.Fatalf("GET live stream: %v", err)
	}
	if liveResp.StatusCode != http.StatusOK {
		cancelLive()
		_ = liveResp.Body.Close()
		t.Fatalf("GET live stream = %d, want 200", liveResp.StatusCode)
	}
	buf := make([]byte, 188)
	if _, err := io.ReadFull(liveResp.Body, buf); err != nil {
		cancelLive()
		_ = liveResp.Body.Close()
		t.Fatalf("read TS packet: %v", err)
	}
	if buf[0] != 0x47 {
		cancelLive()
		_ = liveResp.Body.Close()
		t.Fatalf("first byte = 0x%x, want 0x47 (MPEG-TS sync)", buf[0])
	}

	// Verify live engine recorded profile ClientInfo.
	sessions := env.c.Live.Sessions()
	foundClient := false
	for _, s := range sessions {
		for _, sub := range s.Subscribers {
			if sub.Name == "Salotto" && sub.ProfileID > 0 {
				foundClient = true
			}
		}
	}
	if !foundClient {
		t.Errorf("expected Salotto in live subscribers, got %+v", sessions)
	}

	// Probe on a different channel while slot is busy returns 503 with holder name.
	if otherCh.ID != 0 {
		probeReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/client/v1/stream/live/%d", env.srv.URL, otherCh.ID), nil)
		probeReq.Header.Set("Authorization", "Bearer "+salottoTok)
		probeReq.Header.Set("Range", "bytes=0-0")
		probeResp, err := env.cl.Do(probeReq)
		if err != nil {
			t.Fatalf("probe busy: %v", err)
		}
		pb, _ := io.ReadAll(probeResp.Body)
		_ = probeResp.Body.Close()
		if probeResp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(pb), "Connessione occupata") {
			t.Errorf("busy probe = %d %q, want 503 busy message", probeResp.StatusCode, string(pb))
		}
	}

	cancelLive()
	_ = liveResp.Body.Close()

	// Wait briefly for live linger to release the single slot.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(env.c.Arbiter.Snapshot()[1]) == 0 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	// Movie stream with Range returns 206 Partial Content with exact bytes.
	movies, _ := env.c.Store.Streams(env.ctx, store.StreamFilter{ListIDs: []catalog.ListID{1}, Kind: catalog.KindMovie})
	if len(movies) == 0 {
		t.Fatal("expected movies")
	}
	mReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/client/v1/stream/movie/%d", env.srv.URL, movies[0].ID), nil)
	mReq.Header.Set("Authorization", "Bearer "+salottoTok)
	mReq.Header.Set("Range", "bytes=0-15")
	mResp, err := env.cl.Do(mReq)
	if err != nil {
		t.Fatalf("GET movie range: %v", err)
	}
	mBytes, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusPartialContent || len(mBytes) != 16 {
		t.Fatalf("movie range = %d len=%d, want 206 len=16", mResp.StatusCode, len(mBytes))
	}

	// External URL returns full Xtream URL with profile credentials on explicit request.
	resp, raw = env.doJSON(http.MethodGet, fmt.Sprintf("/api/client/v1/external-url/live/%d", ch.ID), salottoTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("external-url = %d: %s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), fmt.Sprintf("/live/salotto/salotto-pass-99/%d.ts", ch.ID)) {
		t.Fatalf("unexpected external-url: %s", raw)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("external-url Cache-Control = %q, want no-store", resp.Header.Get("Cache-Control"))
	}

	// Verify ParseCapable4K header fallback.
	hdrReq := httptest.NewRequest(http.MethodGet, "/api/client/v1/stream/live/1", nil)
	hdrReq.Header.Set("X-IPTVP-Capable-4K", "1")
	cap4k, spec, err := player.ParseCapable4K(hdrReq)
	if err != nil || !spec || !cap4k {
		t.Fatalf("ParseCapable4K header = (%v, %v, %v), want (true, true, nil)", cap4k, spec, err)
	}

	// Series list, series detail, episode stream, and search isolation.
	resp, raw = env.doJSON(http.MethodGet, "/api/client/v1/series", salottoTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /series = %d: %s", resp.StatusCode, raw)
	}
	var seriesRes struct {
		Items []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &seriesRes); err != nil || len(seriesRes.Items) == 0 {
		t.Fatalf("expected series items: err=%v body=%s", err, raw)
	}
	serID := seriesRes.Items[0].ID

	resp, raw = env.doJSON(http.MethodGet, fmt.Sprintf("/api/client/v1/series/%d", serID), salottoTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /series/%d = %d: %s", serID, resp.StatusCode, raw)
	}
	var detailRes struct {
		Episodes []struct {
			ID int64 `json:"id"`
		} `json:"episodes"`
	}
	if err := json.Unmarshal(raw, &detailRes); err != nil || len(detailRes.Episodes) == 0 {
		t.Fatalf("expected episodes in series detail: err=%v body=%s", err, raw)
	}

	// Stream an episode with Range.
	epReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/client/v1/stream/episode/%d", env.srv.URL, detailRes.Episodes[0].ID), nil)
	epReq.Header.Set("Authorization", "Bearer "+salottoTok)
	epReq.Header.Set("Range", "bytes=0-7")
	epResp, err := env.cl.Do(epReq)
	if err != nil {
		t.Fatalf("GET episode range: %v", err)
	}
	epBytes, _ := io.ReadAll(epResp.Body)
	_ = epResp.Body.Close()
	if epResp.StatusCode != http.StatusPartialContent || len(epBytes) != 8 {
		t.Fatalf("episode range = %d len=%d, want 206 len=8", epResp.StatusCode, len(epBytes))
	}

	// Search must respect profile category exclusions: Camera excluded liveCats[0] (containing Rai 1 HD).
	resp, raw = env.doJSON(http.MethodGet, "/api/client/v1/search?q=Rai", salottoTok, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "Rai 1 HD") {
		t.Fatalf("salotto search Rai = %d: %s", resp.StatusCode, raw)
	}
	resp, raw = env.doJSON(http.MethodGet, "/api/client/v1/search?q=Rai", cameraTok, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "Rai 1 HD") {
		t.Fatalf("camera search must exclude Rai 1 HD: %d %s", resp.StatusCode, raw)
	}
}

func TestWebAssetsAndNoExternalResources(t *testing.T) {
	env := newPlayerEnv(t)

	for _, p := range []string{"/watch", "/watch/", "/watch/assets/style.css", "/watch/assets/app.js", "/watch/assets/mpegts.min.js"} {
		resp, err := env.cl.Get(env.srv.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || len(b) == 0 {
			t.Fatalf("GET %s = %d len=%d, want 200 non-empty", p, resp.StatusCode, len(b))
		}
	}

	// Ensure no external CDN or http:// / https:// links exist in player/web assets.
	err := fs.WalkDir(os.DirFS("web"), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || strings.HasSuffix(p, ".min.js") || strings.HasSuffix(p, ".txt") {
			return nil
		}
		b, err := os.ReadFile(filepath.Join("web", p))
		if err != nil {
			return err
		}
		lower := strings.ToLower(string(b))
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			t.Errorf("web/%s contains forbidden external URL", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk web dir: %v", err)
	}

	// Keep live import used cleanly.
	_ = live.ClientInfo{}
}
