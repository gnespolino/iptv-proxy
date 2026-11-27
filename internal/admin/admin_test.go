package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/admin"
	"github.com/gnespolino/iptv-proxy/internal/app"
	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/config"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

const (
	adminUser = "admin"
	adminPass = "super-secret-admin-pass"
	upUser    = "provuser"
	upPass    = "prov-secret-pass-99"
)

type testEnv struct {
	t         *testing.T
	fake      *fake.Server
	base      string
	c         *app.Components
	adminSrv  *httptest.Server
	streamSrv *httptest.Server
	cl        *http.Client
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	f := fake.New(fake.DefaultCatalog(), fake.Options{
		Username: upUser,
		Password: upPass,
		MaxConns: 1,
	})
	base := f.Start()
	dir := t.TempDir()
	cfg := config.Config{
		DataDir:           dir,
		DBPath:            dir + "/iptv.db",
		VODCacheDir:       dir + "/vod",
		VODCacheMaxGB:     1,
		VODCompleteAfter:  time.Minute,
		VODPrefetchTTL:    72 * time.Hour,
		LiveDelay:         200 * time.Millisecond,
		LiveBuffer:        5 * time.Second,
		LiveLinger:        time.Second,
		SyncInterval:      time.Hour,
		EPGInterval:       time.Hour,
		AdminUser:         adminUser,
		AdminPassword:     adminPass,
		BootstrapListURL:  base + "/get.php?username=" + upUser + "&password=" + upPass + "&type=m3u_plus&output=ts",
		BootstrapProfiles: "Salotto:salotto:salotto-secret",
	}

	ctx := context.Background()
	c, err := app.Build(ctx, cfg, nil)
	if err != nil {
		f.Close()
		t.Fatalf("app.Build: %v", err)
	}
	if err := c.Sync.SyncNow(ctx, 1); err != nil {
		_ = c.Close()
		f.Close()
		t.Fatalf("initial sync: %v", err)
	}

	adminHandler := admin.Handler(admin.Options{
		C:        c,
		User:     adminUser,
		Password: adminPass,
		Version:  "test-1.0",
	})
	adminSrv := httptest.NewServer(adminHandler)
	streamSrv := httptest.NewServer(c.StreamHandler())

	env := &testEnv{
		t:         t,
		fake:      f,
		base:      base,
		c:         c,
		adminSrv:  adminSrv,
		streamSrv: streamSrv,
		cl:        &http.Client{Timeout: 15 * time.Second},
	}
	t.Cleanup(func() {
		streamSrv.Close()
		adminSrv.Close()
		_ = c.Close()
		f.Close()
	})
	return env
}

func (e *testEnv) do(method, path string, body any) (*http.Response, []byte) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.adminSrv.URL+path, r)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	req.SetBasicAuth(adminUser, adminPass)
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.cl.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read body %s %s: %v", method, path, err)
	}
	return resp, data
}

func assertNoSecret(t *testing.T, context string, body []byte, secrets ...string) {
	t.Helper()
	s := string(body)
	for _, secret := range secrets {
		if secret != "" && strings.Contains(s, secret) {
			t.Errorf("%s leaked secret %q in body: %s", context, secret, s)
		}
	}
}

func decodeJSON[T any](t *testing.T, data []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("unmarshal %T: %v\nbody: %s", v, err, data)
	}
	return v
}

func TestAuthAndContentTypeGuard(t *testing.T) {
	env := newTestEnv(t)

	// /healthz does not require auth.
	resp, err := env.cl.Get(env.adminSrv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
		t.Fatalf("GET /healthz = %d %q, want 200 ok", resp.StatusCode, body)
	}

	// Unauthenticated and wrong password requests must get 401.
	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/status"},
		{http.MethodGet, "/api/v1/lists"},
		{http.MethodGet, "/api/v1/profiles"},
		{http.MethodGet, "/api/v1/vod"},
		{http.MethodPost, "/api/v1/lists"},
	}
	for _, ep := range endpoints {
		// No credentials.
		req, _ := http.NewRequest(ep.method, env.adminSrv.URL+ep.path, nil)
		resp, err := env.cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s (no auth): got %d, want 401", ep.method, ep.path, resp.StatusCode)
		}
		if !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic ") {
			t.Errorf("%s %s: missing Basic WWW-Authenticate header", ep.method, ep.path)
		}

		// Wrong password.
		req2, _ := http.NewRequest(ep.method, env.adminSrv.URL+ep.path, nil)
		req2.SetBasicAuth(adminUser, "wrong-password")
		resp2, err := env.cl.Do(req2)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s (wrong pass): got %d, want 401", ep.method, ep.path, resp2.StatusCode)
		}
	}

	// Mutation without Content-Type: application/json -> 415.
	req, _ := http.NewRequest(http.MethodPost, env.adminSrv.URL+"/api/v1/lists", strings.NewReader(`{}`))
	req.SetBasicAuth(adminUser, adminPass)
	req.Header.Set("Content-Type", "text/plain")
	resp, err = env.cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("POST with text/plain: got %d, want 415", resp.StatusCode)
	}

	// Mutation with form-urlencoded without HX-Request -> 415.
	req, _ = http.NewRequest(http.MethodPost, env.adminSrv.URL+"/api/v1/lists", strings.NewReader(`name=x`))
	req.SetBasicAuth(adminUser, adminPass)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err = env.cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("POST with form-urlencoded without HX-Request: got %d, want 415", resp.StatusCode)
	}

	// Mutation with form-urlencoded WITH HX-Request passes middleware (fails JSON decoding with 400, not 415).
	req, _ = http.NewRequest(http.MethodPost, env.adminSrv.URL+"/api/v1/lists", strings.NewReader(`name=x`))
	req.SetBasicAuth(adminUser, adminPass)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	resp, err = env.cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusUnsupportedMediaType {
		t.Fatalf("POST with form-urlencoded + HX-Request was rejected with 415")
	}
}

func TestListsAndProfilesCRUDNoPasswordLeak(t *testing.T) {
	env := newTestEnv(t)

	const listPass = "list-ultra-secret-42"
	const listPass2 = "list-updated-secret-99"
	const profPass = "profile-ultra-secret-77"

	// Create list.
	resp, body := env.do(http.MethodPost, "/api/v1/lists", map[string]any{
		"name":      "SecondList",
		"base_url":  env.base,
		"username":  upUser,
		"password":  listPass,
		"max_conns": 2,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/lists: %d %s", resp.StatusCode, body)
	}
	assertNoSecret(t, "POST /lists", body, listPass, upPass, adminPass)
	created := decodeJSON[map[string]any](t, body)
	if created["has_password"] != true {
		t.Fatalf("expected has_password=true, got %v", created["has_password"])
	}
	listID := int64(created["id"].(float64))

	// List all lists.
	resp, body = env.do(http.MethodGet, "/api/v1/lists", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/lists: %d %s", resp.StatusCode, body)
	}
	assertNoSecret(t, "GET /lists", body, listPass, upPass, adminPass)

	// Get single list.
	resp, body = env.do(http.MethodGet, fmt.Sprintf("/api/v1/lists/%d", listID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/lists/%d: %d %s", listID, resp.StatusCode, body)
	}
	assertNoSecret(t, "GET /lists/{id}", body, listPass, upPass, adminPass)

	// PUT list with empty password keeps existing password.
	resp, body = env.do(http.MethodPut, fmt.Sprintf("/api/v1/lists/%d", listID), map[string]any{
		"name":      "SecondListRenamed",
		"base_url":  env.base,
		"username":  upUser,
		"password":  "",
		"max_conns": 3,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/v1/lists/%d: %d %s", listID, resp.StatusCode, body)
	}
	assertNoSecret(t, "PUT /lists/{id} empty pass", body, listPass, upPass, adminPass)
	stored, err := env.c.Store.GetList(context.Background(), catalog.ListID(listID))
	if err != nil {
		t.Fatal(err)
	}
	if stored.Password != listPass {
		t.Fatalf("PUT with empty password changed password: got %q, want %q", stored.Password, listPass)
	}

	// PUT list with new password updates it.
	resp, body = env.do(http.MethodPut, fmt.Sprintf("/api/v1/lists/%d", listID), map[string]any{
		"name":      "SecondListRenamed",
		"base_url":  env.base,
		"username":  upUser,
		"password":  listPass2,
		"max_conns": 3,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/v1/lists/%d new pass: %d %s", listID, resp.StatusCode, body)
	}
	assertNoSecret(t, "PUT /lists/{id} new pass", body, listPass, listPass2, upPass, adminPass)
	stored, _ = env.c.Store.GetList(context.Background(), catalog.ListID(listID))
	if stored.Password != listPass2 {
		t.Fatalf("PUT with new password did not update password")
	}

	// GET /api/v1/lists/1/account returns active_cons and no password.
	resp, body = env.do(http.MethodGet, "/api/v1/lists/1/account", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/lists/1/account: %d %s", resp.StatusCode, body)
	}
	assertNoSecret(t, "GET /lists/1/account", body, upPass, adminPass)
	acct := decodeJSON[map[string]any](t, body)
	if _, ok := acct["active_cons"]; !ok {
		t.Fatalf("account response missing active_cons: %s", body)
	}

	// Create profile.
	resp, body = env.do(http.MethodPost, "/api/v1/profiles", map[string]any{
		"name":     "Camera",
		"username": "camera_user",
		"password": profPass,
		"list_ids": []int64{1, listID},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/profiles: %d %s", resp.StatusCode, body)
	}
	assertNoSecret(t, "POST /profiles", body, profPass, adminPass)
	prof := decodeJSON[map[string]any](t, body)
	if prof["has_password"] != true {
		t.Fatalf("expected profile has_password=true, got %v", prof["has_password"])
	}
	profID := int64(prof["id"].(float64))

	// Duplicate username -> 409.
	resp, _ = env.do(http.MethodPost, "/api/v1/profiles", map[string]any{
		"name":     "Dup",
		"username": "camera_user",
		"password": "other-password",
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate profile username: got %d, want 409", resp.StatusCode)
	}

	// List profiles -> no password.
	resp, body = env.do(http.MethodGet, "/api/v1/profiles", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/profiles: %d %s", resp.StatusCode, body)
	}
	assertNoSecret(t, "GET /profiles", body, profPass, "salotto-secret", adminPass)

	// PUT profile with empty password keeps existing password.
	resp, body = env.do(http.MethodPut, fmt.Sprintf("/api/v1/profiles/%d", profID), map[string]any{
		"name":     "Camera Updated",
		"username": "camera_user",
		"password": "",
		"list_ids": []int64{1},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/v1/profiles/%d: %d %s", profID, resp.StatusCode, body)
	}
	assertNoSecret(t, "PUT /profiles/{id}", body, profPass, adminPass)
	if _, err := env.c.Store.ProfileByCredentials(context.Background(), "camera_user", profPass); err != nil {
		t.Fatalf("profile password should be unchanged after empty PUT: %v", err)
	}

	// DELETE profile.
	resp, _ = env.do(http.MethodDelete, fmt.Sprintf("/api/v1/profiles/%d", profID), nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /api/v1/profiles/%d: got %d, want 204", profID, resp.StatusCode)
	}

	// DELETE list.
	resp, _ = env.do(http.MethodDelete, fmt.Sprintf("/api/v1/lists/%d", listID), nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /api/v1/lists/%d: got %d, want 204", listID, resp.StatusCode)
	}
	resp, _ = env.do(http.MethodGet, fmt.Sprintf("/api/v1/lists/%d", listID), nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET deleted list: got %d, want 404", resp.StatusCode)
	}
}

func TestPatchHiddenStreamDisappearsFromXtream(t *testing.T) {
	env := newTestEnv(t)

	// Get live streams from admin API.
	resp, body := env.do(http.MethodGet, "/api/v1/streams?kind=live&limit=50", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/streams: %d %s", resp.StatusCode, body)
	}
	streams := decodeJSON[[]map[string]any](t, body)
	if len(streams) == 0 {
		t.Fatal("expected live streams after sync")
	}
	targetID := int64(streams[0]["id"].(float64))

	// Helper to check if targetID is present in Xtream get_live_streams.
	hasInXtream := func() bool {
		q := url.Values{
			"username": {"salotto"},
			"password": {"salotto-secret"},
			"action":   {"get_live_streams"},
		}
		r, err := env.cl.Get(env.streamSrv.URL + "/player_api.php?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Body.Close() }()
		b, _ := io.ReadAll(r.Body)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("xtream get_live_streams: %d %s", r.StatusCode, b)
		}
		items := decodeJSON[[]map[string]any](t, b)
		for _, it := range items {
			if int64(it["stream_id"].(float64)) == targetID {
				return true
			}
		}
		return false
	}

	if !hasInXtream() {
		t.Fatalf("stream %d not present in Xtream get_live_streams before hiding", targetID)
	}

	// Hide stream via PATCH.
	resp, body = env.do(http.MethodPatch, fmt.Sprintf("/api/v1/streams/%d", targetID), map[string]any{
		"hidden":      true,
		"custom_name": "Hidden Channel",
		"favorite":    true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/v1/streams/%d: %d %s", targetID, resp.StatusCode, body)
	}

	if hasInXtream() {
		t.Fatalf("stream %d still present in Xtream get_live_streams after PATCH hidden=true", targetID)
	}

	// Channel settings GET / PUT / reset to null.
	resp, body = env.do(http.MethodGet, fmt.Sprintf("/api/v1/streams/%d/settings", targetID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET settings: %d %s", resp.StatusCode, body)
	}
	cs := decodeJSON[map[string]any](t, body)
	if cs["delay_seconds"] != nil {
		t.Fatalf("expected nil delay_seconds initially, got %v", cs["delay_seconds"])
	}

	resp, body = env.do(http.MethodPut, fmt.Sprintf("/api/v1/streams/%d/settings", targetID), map[string]any{
		"delay_seconds": 15,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings: %d %s", resp.StatusCode, body)
	}
	cs = decodeJSON[map[string]any](t, body)
	if cs["delay_seconds"].(float64) != 15 {
		t.Fatalf("expected delay_seconds=15, got %v", cs["delay_seconds"])
	}

	resp, body = env.do(http.MethodPut, fmt.Sprintf("/api/v1/streams/%d/settings", targetID), map[string]any{
		"delay_seconds": nil,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings null: %d %s", resp.StatusCode, body)
	}
	cs = decodeJSON[map[string]any](t, body)
	if cs["delay_seconds"] != nil {
		t.Fatalf("expected nil delay_seconds after reset, got %v", cs["delay_seconds"])
	}
}

func TestVODSeasonPrefetchAndExpiry(t *testing.T) {
	env := newTestEnv(t)

	// Find a series and load its episodes via GET /api/v1/series/{id}.
	resp, body := env.do(http.MethodGet, "/api/v1/series", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/series: %d %s", resp.StatusCode, body)
	}
	seriesList := decodeJSON[[]map[string]any](t, body)
	if len(seriesList) == 0 {
		t.Fatal("expected series after sync")
	}
	seriesID := int64(seriesList[0]["id"].(float64))

	resp, body = env.do(http.MethodGet, fmt.Sprintf("/api/v1/series/%d", seriesID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/series/%d: %d %s", seriesID, resp.StatusCode, body)
	}
	detail := decodeJSON[map[string]any](t, body)
	eps := detail["episodes"].([]any)
	if len(eps) == 0 {
		t.Fatal("expected episodes in series detail")
	}
	var season1Count int
	for _, raw := range eps {
		ep := raw.(map[string]any)
		if int(ep["season"].(float64)) == 1 {
			season1Count++
		}
	}
	if season1Count < 2 {
		t.Fatalf("expected at least 2 episodes in season 1, got %d", season1Count)
	}

	// Prefetch season 1 with ttl_hours = 48.
	before := time.Now().UTC()
	resp, body = env.do(http.MethodPost, "/api/v1/vod/prefetch", map[string]any{
		"kind":      "season",
		"series_id": seriesID,
		"season":    1,
		"ttl_hours": 48,
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /api/v1/vod/prefetch season: %d %s", resp.StatusCode, body)
	}
	prefResp := decodeJSON[map[string]any](t, body)
	queued := prefResp["queued"].([]any)
	if len(queued) != season1Count {
		t.Fatalf("queued %d episodes, want %d", len(queued), season1Count)
	}

	// Inspect GET /api/v1/vod: every queued episode has the exact same expires_at (~48h from now).
	resp, body = env.do(http.MethodGet, "/api/v1/vod", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/vod: %d %s", resp.StatusCode, body)
	}
	vodState := decodeJSON[map[string]any](t, body)
	entries := vodState["entries"].([]any)
	if len(entries) != season1Count {
		t.Fatalf("vod entries = %d, want %d", len(entries), season1Count)
	}

	var firstExp string
	var firstKey string
	for _, raw := range entries {
		ent := raw.(map[string]any)
		if ent["prefetched"] != true {
			t.Errorf("entry %v: expected prefetched=true", ent["key"])
		}
		if _, ok := ent["watched_seconds"]; !ok {
			t.Errorf("entry %v: missing watched_seconds", ent["key"])
		}
		expStr, ok := ent["expires_at"].(string)
		if !ok || expStr == "" {
			t.Fatalf("entry %v: expected RFC 3339 expires_at, got %v", ent["key"], ent["expires_at"])
		}
		expTime, err := time.Parse(time.RFC3339Nano, expStr)
		if err != nil {
			t.Fatalf("parse expires_at %q: %v", expStr, err)
		}
		diff := expTime.Sub(before)
		if diff < 47*time.Hour || diff > 49*time.Hour {
			t.Fatalf("entry %v: expires_at diff = %v, want ~48h", ent["key"], diff)
		}
		if firstExp == "" {
			firstExp = expStr
			firstKey = ent["key"].(string)
		} else if expStr != firstExp {
			t.Errorf("entry %v expires_at = %q, want same as first %q", ent["key"], expStr, firstExp)
		}
	}

	// PUT /api/v1/vod/{key}/expiry with extend_hours: 24 shifts expiry forward by 24h.
	origTime, _ := time.Parse(time.RFC3339Nano, firstExp)
	resp, body = env.do(http.MethodPut, fmt.Sprintf("/api/v1/vod/%s/expiry", firstKey), map[string]any{
		"extend_hours": 24,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT expiry extend_hours: %d %s", resp.StatusCode, body)
	}
	extResp := decodeJSON[map[string]any](t, body)
	newTime, err := time.Parse(time.RFC3339Nano, extResp["expires_at"].(string))
	if err != nil {
		t.Fatalf("parse extended expires_at: %v", err)
	}
	if delta := newTime.Sub(origTime); delta < 23*time.Hour+59*time.Minute || delta > 24*time.Hour+time.Minute {
		t.Fatalf("extend_hours=24 shifted expiry by %v, want 24h", delta)
	}

	// Verify GET /api/v1/vod reflects the shifted expiry.
	resp, body = env.do(http.MethodGet, "/api/v1/vod", nil)
	vodState = decodeJSON[map[string]any](t, body)
	for _, raw := range vodState["entries"].([]any) {
		ent := raw.(map[string]any)
		if ent["key"] == firstKey {
			gotTime, _ := time.Parse(time.RFC3339Nano, ent["expires_at"].(string))
			if !gotTime.Equal(newTime) {
				t.Fatalf("GET /vod expires_at = %v, want %v", gotTime, newTime)
			}
		}
	}

	// PUT /api/v1/vod/{key}/expiry with expires_at: null removes expiry.
	resp, body = env.do(http.MethodPut, fmt.Sprintf("/api/v1/vod/%s/expiry", firstKey), map[string]any{
		"expires_at": nil,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT expiry null: %d %s", resp.StatusCode, body)
	}
	resp, body = env.do(http.MethodGet, "/api/v1/vod", nil)
	vodState = decodeJSON[map[string]any](t, body)
	for _, raw := range vodState["entries"].([]any) {
		ent := raw.(map[string]any)
		if ent["key"] == firstKey && ent["expires_at"] != nil {
			t.Fatalf("expected expires_at=null after clearing, got %v", ent["expires_at"])
		}
	}

	// PUT /api/v1/vod/{key}/pin.
	resp, body = env.do(http.MethodPut, fmt.Sprintf("/api/v1/vod/%s/pin", firstKey), map[string]any{
		"pinned": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT pin: %d %s", resp.StatusCode, body)
	}
}

func TestSyncConflict409(t *testing.T) {
	env := newTestEnv(t)

	// Wrap the fake server in a reverse proxy that blocks the first player_api.php request.
	target, _ := url.Parse(env.base)
	proxy := httputil.NewSingleHostReverseProxy(target)
	inFlight := make(chan struct{})
	release := make(chan struct{})
	var blockedOnce atomic.Bool
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/player_api.php" && blockedOnce.CompareAndSwap(false, true) {
			close(inFlight)
			<-release
		}
		proxy.ServeHTTP(w, r)
	}))
	defer slowSrv.Close()

	// Create a list pointing at slowSrv.
	resp, body := env.do(http.MethodPost, "/api/v1/lists", map[string]any{
		"name":     "SlowList",
		"base_url": slowSrv.URL,
		"username": upUser,
		"password": upPass,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /lists: %d %s", resp.StatusCode, body)
	}
	listID := int64(decodeJSON[map[string]any](t, body)["id"].(float64))

	firstDone := make(chan int, 1)
	go func() {
		r, _ := env.do(http.MethodPost, fmt.Sprintf("/api/v1/lists/%d/sync", listID), nil)
		firstDone <- r.StatusCode
	}()

	select {
	case <-inFlight:
	case <-time.After(5 * time.Second):
		t.Fatal("first sync did not reach upstream in time")
	}

	// Second sync while first is running -> 409 Conflict.
	resp2, body2 := env.do(http.MethodPost, fmt.Sprintf("/api/v1/lists/%d/sync", listID), nil)
	close(release)
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("second POST /sync: got %d (%s), want 409", resp2.StatusCode, body2)
	}

	if code := <-firstDone; code != http.StatusOK {
		t.Fatalf("first POST /sync: got %d, want 200", code)
	}
}

func TestSearchAcrossMultipleLists(t *testing.T) {
	env := newTestEnv(t)

	// Create a second list pointing at the same fake server and sync it.
	resp, body := env.do(http.MethodPost, "/api/v1/lists", map[string]any{
		"name":     "ListB",
		"base_url": env.base,
		"username": upUser,
		"password": upPass,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /lists: %d %s", resp.StatusCode, body)
	}
	list2ID := catalog.ListID(decodeJSON[map[string]any](t, body)["id"].(float64))

	resp, body = env.do(http.MethodPost, fmt.Sprintf("/api/v1/lists/%d/sync", list2ID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /lists/%d/sync: %d %s", list2ID, resp.StatusCode, body)
	}

	// Search for "rai" across all lists.
	resp, body = env.do(http.MethodGet, "/api/v1/search?q=rai", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /search?q=rai: %d %s", resp.StatusCode, body)
	}
	hits := decodeJSON[[]map[string]any](t, body)
	seenLists := map[catalog.ListID]bool{}
	for _, h := range hits {
		seenLists[catalog.ListID(h["list_id"].(float64))] = true
	}
	if !seenLists[1] || !seenLists[list2ID] {
		t.Fatalf("expected search hits from both list 1 and list %d, got lists: %v (hits=%d)", list2ID, seenLists, len(hits))
	}
}

func TestStatusEPGAndLiveTakeover(t *testing.T) {
	env := newTestEnv(t)

	// Refresh EPG for list 1.
	resp, body := env.do(http.MethodPost, "/api/v1/lists/1/epg", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /lists/1/epg: %d %s", resp.StatusCode, body)
	}
	resp, body = env.do(http.MethodGet, "/api/v1/epg", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /epg: %d %s", resp.StatusCode, body)
	}
	epgList := decodeJSON[[]map[string]any](t, body)
	if len(epgList) != 1 || int(epgList[0]["channels"].(float64)) == 0 {
		t.Fatalf("unexpected GET /epg: %s", body)
	}

	// Start a live session directly via Live.Subscribe so we can inspect sessions and trigger takeover.
	streams, err := env.c.Store.Streams(context.Background(), store.StreamFilter{Kind: catalog.KindLive, Limit: 1})
	if err != nil || len(streams) == 0 {
		t.Fatalf("load live stream: %v", err)
	}
	sub, err := env.c.Live.Subscribe(context.Background(), streams[0], live.ClientInfo{
		ProfileID: 1,
		Name:      "Salotto",
		Addr:      "192.168.1.50",
	})
	if err != nil {
		t.Fatalf("live subscribe: %v", err)
	}
	defer sub.Close()

	// Check GET /api/v1/live/sessions and GET /api/v1/status.
	resp, body = env.do(http.MethodGet, "/api/v1/live/sessions", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /live/sessions: %d %s", resp.StatusCode, body)
	}
	sessions := decodeJSON[[]map[string]any](t, body)
	if len(sessions) != 1 {
		t.Fatalf("expected 1 live session, got %d (%s)", len(sessions), body)
	}

	resp, body = env.do(http.MethodGet, "/api/v1/status", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /status: %d %s", resp.StatusCode, body)
	}
	assertNoSecret(t, "GET /status", body, upPass, adminPass, "salotto-secret")
	st := decodeJSON[map[string]any](t, body)
	if st["version"] != "test-1.0" {
		t.Fatalf("status version = %v, want test-1.0", st["version"])
	}

	// Trigger live takeover for list 1 -> preempts the live session and succeeds.
	resp, body = env.do(http.MethodPost, "/api/v1/live/takeover", map[string]any{"list_id": 1})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /live/takeover: %d %s", resp.StatusCode, body)
	}
}

func TestCatalogPaginationAndVODMovieLifecycle(t *testing.T) {
	env := newTestEnv(t)

	// Categories + PATCH category.
	resp, body := env.do(http.MethodGet, "/api/v1/categories?kind=live", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /categories: %d %s", resp.StatusCode, body)
	}
	cats := decodeJSON[[]map[string]any](t, body)
	if len(cats) < 2 {
		t.Fatalf("expected at least 2 live categories, got %d", len(cats))
	}
	catID := int64(cats[0]["id"].(float64))

	resp, body = env.do(http.MethodPatch, fmt.Sprintf("/api/v1/categories/%d", catID), map[string]any{
		"custom_name": "Preferiti Live",
		"hidden":      true,
		"sort_order":  -10,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /categories/%d: %d %s", catID, resp.StatusCode, body)
	}

	// Default excludes hidden; include_hidden=true includes it.
	resp, body = env.do(http.MethodGet, "/api/v1/categories?kind=live", nil)
	visibleCats := decodeJSON[[]map[string]any](t, body)
	if len(visibleCats) != len(cats)-1 {
		t.Fatalf("visible categories = %d, want %d", len(visibleCats), len(cats)-1)
	}
	resp, body = env.do(http.MethodGet, "/api/v1/categories?kind=live&include_hidden=true&limit=1&offset=0", nil)
	pagedCats := decodeJSON[[]map[string]any](t, body)
	if len(pagedCats) != 1 || int64(pagedCats[0]["id"].(float64)) != catID {
		t.Fatalf("expected sort_order=-10 category first in paged result, got %s", body)
	}

	// PATCH series.
	resp, body = env.do(http.MethodGet, "/api/v1/series?limit=1", nil)
	seriesList := decodeJSON[[]map[string]any](t, body)
	if len(seriesList) != 1 {
		t.Fatalf("expected 1 series, got %d", len(seriesList))
	}
	seriesID := int64(seriesList[0]["id"].(float64))
	resp, body = env.do(http.MethodPatch, fmt.Sprintf("/api/v1/series/%d", seriesID), map[string]any{
		"favorite": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /series/%d: %d %s", seriesID, resp.StatusCode, body)
	}

	// Movie prefetch with ttl_hours=0 (no expiry), set explicit RFC3339 expiry, then wait for download idle & DELETE.
	resp, body = env.do(http.MethodGet, "/api/v1/streams?kind=movie&limit=1", nil)
	movies := decodeJSON[[]map[string]any](t, body)
	if len(movies) != 1 {
		t.Fatalf("expected 1 movie, got %d", len(movies))
	}
	movieID := int64(movies[0]["id"].(float64))

	resp, body = env.do(http.MethodPost, "/api/v1/vod/prefetch", map[string]any{
		"kind":      "movie",
		"id":        movieID,
		"ttl_hours": 0,
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /vod/prefetch movie: %d %s", resp.StatusCode, body)
	}
	key := decodeJSON[map[string]any](t, body)["queued"].([]any)[0].(string)

	// Set explicit RFC 3339 expiry.
	resp, body = env.do(http.MethodPut, fmt.Sprintf("/api/v1/vod/%s/expiry", key), map[string]any{
		"expires_at": "2026-12-01T20:00:00Z",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /vod/%s/expiry: %d %s", key, resp.StatusCode, body)
	}

	// Wait until the small fake movie finishes downloading so DELETE succeeds (not 409).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, body = env.do(http.MethodGet, "/api/v1/vod", nil)
		entries := decodeJSON[map[string]any](t, body)["entries"].([]any)
		done := false
		for _, raw := range entries {
			ent := raw.(map[string]any)
			if ent["key"] == key && ent["state"] == "idle" {
				done = true
				break
			}
		}
		if done {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	resp, body = env.do(http.MethodDelete, fmt.Sprintf("/api/v1/vod/%s", key), nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /vod/%s: got %d (%s), want 204", key, resp.StatusCode, body)
	}
}

func TestHealthEndpoint(t *testing.T) {
	env := newTestEnv(t)

	// Invalid days parameter returns 400.
	for _, q := range []string{"?days=0", "?days=-5", "?days=91", "?days=abc"} {
		resp, _ := env.do(http.MethodGet, "/api/v1/health"+q, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET /api/v1/health%s: status = %d, want 400", q, resp.StatusCode)
		}
	}

	// Initially empty array.
	resp, body := env.do(http.MethodGet, "/api/v1/health?days=7", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/health: %d %s", resp.StatusCode, body)
	}
	rows := decodeJSON[[]map[string]any](t, body)
	if len(rows) != 0 {
		t.Fatalf("initial health rows = %d, want 0", len(rows))
	}

	// Record a synthetic session via Recorder and verify it appears in /api/v1/health.
	streams, err := env.c.Store.Streams(context.Background(), store.StreamFilter{Kind: catalog.KindLive})
	if err != nil || len(streams) == 0 {
		t.Fatalf("streams: %v", err)
	}
	sid := streams[0].ID
	env.c.Health.SessionStarted(sid)
	env.c.Health.UpstreamBytes(sid, 4096, time.Now())
	env.c.Health.SessionEnded(sid, "done")

	resp, body = env.do(http.MethodGet, "/api/v1/health?days=7", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/health after session: %d %s", resp.StatusCode, body)
	}
	rows = decodeJSON[[]map[string]any](t, body)
	if len(rows) != 1 {
		t.Fatalf("health rows = %d, want 1", len(rows))
	}
	if int64(rows[0]["stream_id"].(float64)) != sid {
		t.Errorf("stream_id = %v, want %d", rows[0]["stream_id"], sid)
	}
	if rows[0]["score"] == "" {
		t.Errorf("expected non-empty score in %+v", rows[0])
	}
}

func TestM3UListAdminValidationAndRedaction(t *testing.T) {
	env := newTestEnv(t)

	// Creating an M3U list without playlist_url -> 400.
	resp, body := env.do(http.MethodPost, "/api/v1/lists", map[string]any{
		"name": "MissingPlaylist",
		"kind": "m3u",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST M3U without playlist_url: got %d (%s), want 400", resp.StatusCode, body)
	}

	// Invalid scheme or invalid kind -> 400.
	resp, _ = env.do(http.MethodPost, "/api/v1/lists", map[string]any{
		"name":         "BadScheme",
		"kind":         "m3u",
		"playlist_url": "ftp://example.invalid/list.m3u",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST M3U invalid scheme: got %d, want 400", resp.StatusCode)
	}
	resp, _ = env.do(http.MethodPost, "/api/v1/lists", map[string]any{
		"name": "BadKind",
		"kind": "hls",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST invalid kind: got %d, want 400", resp.StatusCode)
	}

	const (
		m3uUser        = "m3uFakeUser77"
		m3uPass        = "m3uFakeSecret88"
		rawPlaylistURL = "http://m3u.example.invalid/" + m3uUser + "/" + m3uPass + "/playlist.m3u8"
		epgURL         = "http://epg.example.invalid/guide.xml.gz"
		ignoredPass    = "ignoredXtreamSecret"
	)

	// Valid M3U creation: ignores base_url/username/password, defaults max_conns to 1, redacts playlist_url.
	resp, body = env.do(http.MethodPost, "/api/v1/lists", map[string]any{
		"name":         "PlainM3U",
		"kind":         "m3u",
		"playlist_url": rawPlaylistURL,
		"epg_url":      epgURL,
		"base_url":     "not-a-valid-url-ignored",
		"username":     "ignoredUser",
		"password":     ignoredPass,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST M3U list: %d %s", resp.StatusCode, body)
	}
	assertNoSecret(t, "POST M3U /lists", body, rawPlaylistURL, m3uUser, m3uPass, ignoredPass)

	created := decodeJSON[map[string]any](t, body)
	if created["kind"] != "m3u" {
		t.Fatalf("kind = %v, want m3u", created["kind"])
	}
	if created["has_playlist_url"] != true {
		t.Fatalf("has_playlist_url = %v, want true", created["has_playlist_url"])
	}
	if created["has_password"] != false || created["base_url"] != "" || created["username"] != "" {
		t.Fatalf("expected base_url/username/password to be ignored, got: %v", created)
	}
	if int(created["max_conns"].(float64)) != 1 {
		t.Fatalf("max_conns = %v, want 1", created["max_conns"])
	}
	if created["epg_url"] != epgURL {
		t.Fatalf("epg_url = %v, want %q", created["epg_url"], epgURL)
	}
	if created["playlist_url"] != "http://m3u.example.invalid/***/***/playlist.m3u8" {
		t.Fatalf("redacted playlist_url = %v", created["playlist_url"])
	}

	m3uID := int64(created["id"].(float64))
	if got := env.c.Arbiter.Capacity(catalog.ListID(m3uID)); got != 1 {
		t.Fatalf("arbiter capacity = %d, want 1", got)
	}

	// GET /api/v1/lists and GET /api/v1/lists/{id} never expose rawPlaylistURL or credentials.
	resp, body = env.do(http.MethodGet, "/api/v1/lists", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/lists: %d %s", resp.StatusCode, body)
	}
	assertNoSecret(t, "GET /lists", body, rawPlaylistURL, m3uUser, m3uPass, ignoredPass)

	resp, body = env.do(http.MethodGet, fmt.Sprintf("/api/v1/lists/%d", m3uID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/lists/%d: %d %s", m3uID, resp.StatusCode, body)
	}
	assertNoSecret(t, "GET /lists/{id}", body, rawPlaylistURL, m3uUser, m3uPass, ignoredPass)

	// PUT M3U list with empty playlist_url preserves the stored unredacted URL.
	resp, body = env.do(http.MethodPut, fmt.Sprintf("/api/v1/lists/%d", m3uID), map[string]any{
		"name":         "PlainM3URenamed",
		"kind":         "m3u",
		"playlist_url": "",
		"epg_url":      epgURL,
		"max_conns":    2,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT M3U /api/v1/lists/%d: %d %s", m3uID, resp.StatusCode, body)
	}
	assertNoSecret(t, "PUT /lists/{id}", body, rawPlaylistURL, m3uUser, m3uPass)

	stored, err := env.c.Store.GetList(context.Background(), catalog.ListID(m3uID))
	if err != nil {
		t.Fatalf("GetList M3U: %v", err)
	}
	if stored.PlaylistURL != rawPlaylistURL || stored.MaxConns != 2 || stored.Name != "PlainM3URenamed" {
		t.Fatalf("stored M3U after PUT = %+v (PlaylistURL=%q)", stored, stored.PlaylistURL)
	}

	// GET /api/v1/lists/{id}/account works on M3U lists without network call.
	resp, body = env.do(http.MethodGet, fmt.Sprintf("/api/v1/lists/%d/account", m3uID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/lists/%d/account: %d %s", m3uID, resp.StatusCode, body)
	}
	acct := decodeJSON[map[string]any](t, body)
	if acct["status"] != "Active" || int(acct["max_connections"].(float64)) != 2 {
		t.Fatalf("M3U account response = %v", acct)
	}
}

func TestDedupAdminAPI(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// 1. Default settings.
	resp, body := env.do(http.MethodGet, "/api/v1/dedup/settings", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/dedup/settings = %d: %s", resp.StatusCode, body)
	}
	ds := decodeJSON[map[string]bool](t, body)
	if ds["enabled"] || !ds["merge_qualities"] || ds["prefer_4k"] {
		t.Fatalf("unexpected default dedup settings: %v", ds)
	}

	// 2. PUT settings: merge_qualities=true + prefer_4k=true, then merge_qualities=false forces prefer_4k=false.
	resp, body = env.do(http.MethodPut, "/api/v1/dedup/settings", map[string]any{
		"enabled":         true,
		"merge_qualities": true,
		"prefer_4k":       true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/v1/dedup/settings = %d: %s", resp.StatusCode, body)
	}
	ds = decodeJSON[map[string]bool](t, body)
	if !ds["enabled"] || !ds["merge_qualities"] || !ds["prefer_4k"] {
		t.Fatalf("expected all true, got %v", ds)
	}

	resp, body = env.do(http.MethodPut, "/api/v1/dedup/settings", map[string]any{
		"enabled":         true,
		"merge_qualities": false,
		"prefer_4k":       true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/v1/dedup/settings (merge=false) = %d: %s", resp.StatusCode, body)
	}
	ds = decodeJSON[map[string]bool](t, body)
	if !ds["enabled"] || ds["merge_qualities"] || ds["prefer_4k"] {
		t.Fatalf("expected prefer_4k forced false when merge_qualities=false, got %v", ds)
	}

	// Restore merge_qualities=true and seed a second list with duplicate live channels.
	resp, _ = env.do(http.MethodPut, "/api/v1/dedup/settings", map[string]any{
		"enabled":         true,
		"merge_qualities": true,
		"prefer_4k":       false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT restore settings = %d", resp.StatusCode)
	}

	l2, err := env.c.Store.CreateList(ctx, catalog.List{
		Name: "BackupList", Kind: catalog.ListM3U, PlaylistURL: "http://b.invalid/p.m3u", MaxConns: 1, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.c.Store.ApplySnapshot(ctx, l2, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "b1", Name: "IT | Sky Sport F1 FHD", SourceURL: "http://b.invalid/1.ts"},
			{Kind: catalog.KindLive, UpstreamID: "b2", Name: "Sky Sport F1 [Backup]", SourceURL: "http://b.invalid/2.ts"},
			{Kind: catalog.KindLive, UpstreamID: "b3", Name: "Canale Manuale Extra", SourceURL: "http://b.invalid/3.ts"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 3. POST /api/v1/dedup/rebuild and GET /api/v1/dedup/groups?q=...
	resp, body = env.do(http.MethodPost, "/api/v1/dedup/rebuild", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/dedup/rebuild = %d: %s", resp.StatusCode, body)
	}

	resp, body = env.do(http.MethodGet, "/api/v1/dedup/groups?q=Sky%20Sport%20F1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/dedup/groups = %d: %s", resp.StatusCode, body)
	}
	type memberResp struct {
		StreamID    int64  `json:"stream_id"`
		StreamName  string `json:"stream_name"`
		ListName    string `json:"list_name"`
		Quality     string `json:"quality"`
		ManualOrder bool   `json:"manual_order"`
	}
	type groupResp struct {
		ID              int64        `json:"id"`
		CanonKey        string       `json:"canon_key"`
		PrimaryStreamID int64        `json:"primary_stream_id"`
		Manual          bool         `json:"manual"`
		Members         []memberResp `json:"members"`
	}
	groups := decodeJSON[[]groupResp](t, body)
	if len(groups) != 1 || len(groups[0].Members) != 3 {
		t.Fatalf("expected 1 Sky Sport F1 group with 3 members, got %+v", groups)
	}
	gid := groups[0].ID

	// 4. Reorder group members via PUT /api/v1/dedup/groups/{id}/order.
	rev := []int64{groups[0].Members[2].StreamID, groups[0].Members[1].StreamID, groups[0].Members[0].StreamID}
	resp, body = env.do(http.MethodPut, fmt.Sprintf("/api/v1/dedup/groups/%d/order", gid), map[string]any{
		"stream_ids": rev,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT order = %d: %s", resp.StatusCode, body)
	}
	reordered := decodeJSON[groupResp](t, body)
	if reordered.PrimaryStreamID != rev[0] || !reordered.Members[0].ManualOrder {
		t.Fatalf("unexpected reordered group: %+v", reordered)
	}

	// 5. Split member via DELETE /api/v1/dedup/groups/{id}/members/{stream_id}, verify excluded, then clear exclusion.
	splitStream := rev[2]
	resp, body = env.do(http.MethodDelete, fmt.Sprintf("/api/v1/dedup/groups/%d/members/%d", gid, splitStream), nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE member = %d: %s", resp.StatusCode, body)
	}
	env.do(http.MethodPost, "/api/v1/dedup/rebuild", nil)
	_, body = env.do(http.MethodGet, "/api/v1/dedup/groups?q=Sky%20Sport%20F1", nil)
	afterSplit := decodeJSON[[]groupResp](t, body)
	if len(afterSplit) != 1 || len(afterSplit[0].Members) != 2 {
		t.Fatalf("expected 2 members while excluded, got %+v", afterSplit)
	}

	resp, body = env.do(http.MethodDelete, fmt.Sprintf("/api/v1/dedup/exclusions/%d", splitStream), nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE exclusion = %d: %s", resp.StatusCode, body)
	}
	env.do(http.MethodPost, "/api/v1/dedup/rebuild", nil)
	_, body = env.do(http.MethodGet, "/api/v1/dedup/groups?q=Sky%20Sport%20F1", nil)
	afterUnexclude := decodeJSON[[]groupResp](t, body)
	if len(afterUnexclude) != 1 || len(afterUnexclude[0].Members) != 3 {
		t.Fatalf("expected 3 members after clearing exclusion, got %+v", afterUnexclude)
	}

	// 6. Manual merge via POST /api/v1/dedup/groups/merge.
	allLive, err := env.c.Store.Streams(ctx, store.StreamFilter{Kind: catalog.KindLive})
	if err != nil {
		t.Fatal(err)
	}
	var rai1ID, extraID int64
	for _, s := range allLive {
		if s.Name == "Rai 1 HD" {
			rai1ID = s.ID
		}
		if s.Name == "Canale Manuale Extra" {
			extraID = s.ID
		}
	}
	resp, body = env.do(http.MethodPost, "/api/v1/dedup/groups/merge", map[string]any{
		"primary_stream_id": rai1ID,
		"stream_ids":        []int64{rai1ID, extraID},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST merge = %d: %s", resp.StatusCode, body)
	}
	mergedGrp := decodeJSON[groupResp](t, body)
	if !mergedGrp.Manual || mergedGrp.PrimaryStreamID != rai1ID || len(mergedGrp.Members) != 2 {
		t.Fatalf("unexpected merged manual group: %+v", mergedGrp)
	}
}
