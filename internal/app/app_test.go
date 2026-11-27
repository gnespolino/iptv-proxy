package app_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/app"
	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/config"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

const (
	upUser = "provuser"
	upPass = "provsecret"
)

type env struct {
	t     *testing.T
	fake  *fake.Server
	base  string // fake provider base URL
	c     *app.Components
	srv   *httptest.Server
	cl    *http.Client
	ctx   context.Context
	close func()
}

func newEnv(t *testing.T, fo fake.Options) *env {
	t.Helper()
	fo.Username, fo.Password = upUser, upPass
	f := fake.New(fake.DefaultCatalog(), fo)
	base := f.Start()
	dir := t.TempDir()
	cfg := config.Config{
		DataDir: dir, DBPath: dir + "/iptv.db",
		LiveDelay: time.Second, LiveBuffer: 30 * time.Second, LiveLinger: time.Second,
		SyncInterval: time.Hour, EPGInterval: time.Hour,
		BootstrapListURL:  base + "/get.php?username=" + upUser + "&password=" + upPass + "&type=m3u_plus&output=ts",
		BootstrapProfiles: "Salotto:salotto:s1,Camera:camera:c1",
	}
	ctx := context.Background()
	c, err := app.Build(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Sync.SyncNow(ctx, 1); err != nil {
		t.Fatalf("sync: %v", err)
	}
	srv := httptest.NewServer(c.StreamHandler())
	e := &env{t: t, fake: f, base: base, c: c, srv: srv, cl: &http.Client{Timeout: 30 * time.Second}, ctx: ctx}
	e.close = func() { srv.Close(); _ = c.Close(); f.Close() }
	t.Cleanup(e.close)
	return e
}

func (e *env) api(user, pass, action string, extra ...string) []byte {
	e.t.Helper()
	q := url.Values{"username": {user}, "password": {pass}}
	if action != "" {
		q.Set("action", action)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		q.Set(extra[i], extra[i+1])
	}
	return e.get("/player_api.php?" + q.Encode())
}

func (e *env) get(path string) []byte {
	e.t.Helper()
	resp, err := e.cl.Get(e.srv.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		e.t.Fatalf("GET %s: %d %s", path, resp.StatusCode, b)
	}
	return b
}

func decode[T any](t *testing.T, b []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("decode %T: %v\n%s", v, err, b)
	}
	return v
}

type item map[string]any

func (i item) s(k string) string { return fmt.Sprint(i[k]) }

// noLeak fails if a response reveals the provider credentials (and, unless allowHost, its host).
func (e *env) noLeak(what string, b []byte, allowHost bool) {
	e.t.Helper()
	body := string(b)
	for _, secret := range []string{upUser, upPass} {
		if strings.Contains(body, secret) {
			e.t.Errorf("%s contains provider credential %q", what, secret)
		}
	}
	host := strings.TrimPrefix(e.base, "http://")
	if !allowHost && strings.Contains(body, host) {
		e.t.Errorf("%s contains provider host %s", what, host)
	}
}

// readSome opens a stream and reads up to n bytes.
func (e *env) readSome(path string, n int, hdr map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.srv.URL+path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, n)
	got, _ := io.ReadFull(resp.Body, buf)
	return resp, buf[:got]
}

// ---------- tests ----------

func TestEndToEnd(t *testing.T) {
	e := newEnv(t, fake.Options{})

	acct := decode[map[string]map[string]any](t, e.api("salotto", "s1", ""))
	if fmt.Sprint(acct["user_info"]["auth"]) != "1" {
		t.Fatalf("auth = %v", acct["user_info"]["auth"])
	}
	host, _, _ := strings.Cut(strings.TrimPrefix(e.srv.URL, "http://"), ":")
	if acct["server_info"]["url"] != host {
		t.Fatalf("server_info.url = %v, want %s", acct["server_info"]["url"], host)
	}

	cats := decode[[]item](t, e.api("salotto", "s1", "get_live_categories"))
	if len(cats) == 0 {
		t.Fatal("no live categories")
	}
	for i := 1; i < len(cats); i++ { // provider order, not alphabetical
		var a, b int64
		fmt.Sscan(cats[i-1].s("category_id"), &a)
		fmt.Sscan(cats[i].s("category_id"), &b)
		if a >= b && cats[i-1].s("category_id") != "999999999" {
			t.Fatalf("categories not in provider order: %v then %v", cats[i-1], cats[i])
		}
	}
	lives := decode[[]item](t, e.api("salotto", "s1", "get_live_streams"))
	if len(lives) == 0 {
		t.Fatal("no live streams")
	}
	inCat := decode[[]item](t, e.api("salotto", "s1", "get_live_streams", "category_id", cats[0].s("category_id")))
	for _, s := range inCat {
		if s.s("category_id") != cats[0].s("category_id") {
			t.Fatalf("category filter ignored: %v", s)
		}
	}
	e.noLeak("get_live_streams", e.api("salotto", "s1", "get_live_streams"), false)

	// Live: a real TS stream through the proxy.
	var liveID string
	for _, s := range lives {
		if !strings.HasPrefix(s.s("name"), "----") {
			liveID = s.s("stream_id")
			break
		}
	}
	resp, b := e.readSome("/live/salotto/s1/"+liveID+".ts", 188*100, nil)
	if resp.StatusCode != 200 || len(b) < 188*100 || b[0] != 0x47 || b[188] != 0x47 {
		t.Fatalf("live stream: status %d, %d bytes", resp.StatusCode, len(b))
	}

	// Movie through the passthrough, with Range.
	movies := decode[[]item](t, e.api("salotto", "s1", "get_vod_streams"))
	if len(movies) == 0 {
		t.Fatal("no movies")
	}
	m := movies[0]
	e.noLeak("get_vod_streams", e.api("salotto", "s1", "get_vod_streams"), false)
	info := decode[map[string]item](t, e.api("salotto", "s1", "get_vod_info", "vod_id", m.s("stream_id")))
	if info["movie_data"].s("stream_id") != m.s("stream_id") {
		t.Fatalf("vod_info movie_data.stream_id = %v, want %v", info["movie_data"]["stream_id"], m["stream_id"])
	}
	eventually(t, 5*time.Second, func() bool { return e.fake.ActiveConns() == 0 }, "live upstream still open")
	resp, b = e.readSome(fmt.Sprintf("/movie/salotto/s1/%s.%s", m.s("stream_id"), m.s("container_extension")), 100,
		map[string]string{"Range": "bytes=100-199"})
	if resp.StatusCode != http.StatusPartialContent || len(b) != 100 || !strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes 100-199/") {
		t.Fatalf("movie range: status %d, %d bytes, Content-Range %q", resp.StatusCode, len(b), resp.Header.Get("Content-Range"))
	}

	// Series -> series info -> episode.
	series := decode[[]item](t, e.api("salotto", "s1", "get_series"))
	if len(series) == 0 {
		t.Fatal("no series")
	}
	si := decode[map[string]json.RawMessage](t, e.api("salotto", "s1", "get_series_info", "series_id", series[0].s("series_id")))
	eps := decode[map[string][]item](t, si["episodes"])
	var ep item
	for _, list := range eps {
		if len(list) > 0 {
			ep = list[0]
			break
		}
	}
	if ep == nil {
		t.Fatalf("no episodes in series info: %s", si["episodes"])
	}
	e.noLeak("get_series_info", e.api("salotto", "s1", "get_series_info", "series_id", series[0].s("series_id")), false)
	eventually(t, 5*time.Second, func() bool { return e.fake.ActiveConns() == 0 }, "movie upstream still open")
	resp, b = e.readSome(fmt.Sprintf("/series/salotto/s1/%s.%s", ep.s("id"), ep.s("container_extension")), 50,
		map[string]string{"Range": "bytes=0-49"})
	if resp.StatusCode != http.StatusPartialContent || len(b) != 50 {
		t.Fatalf("episode: status %d, %d bytes", resp.StatusCode, len(b))
	}

	// M3U and XMLTV.
	m3u := e.get("/get.php?username=salotto&password=s1&type=m3u_plus&output=ts")
	if !strings.HasPrefix(string(m3u), "#EXTM3U") || !strings.Contains(string(m3u), "/live/salotto/s1/"+liveID+".ts") {
		t.Fatalf("m3u unexpected:\n%.500s", m3u)
	}
	e.noLeak("get.php", m3u, false)
	xmltv := e.get("/xmltv.php?username=salotto&password=s1")
	if err := xml.Unmarshal(xmltv, new(struct{ XMLName xml.Name })); err != nil {
		t.Fatalf("xmltv not valid XML: %v", err)
	}
	e.noLeak("xmltv.php", xmltv, true)
}

func TestIDsStableAcrossSyncs(t *testing.T) {
	e := newEnv(t, fake.Options{})
	before := e.api("salotto", "s1", "get_live_streams")
	if err := e.c.Sync.SyncNow(e.ctx, 1); err != nil {
		t.Fatal(err)
	}
	after := e.api("salotto", "s1", "get_live_streams")
	ids := func(b []byte) string {
		var out []string
		for _, s := range decode[[]item](t, b) {
			out = append(out, s.s("stream_id"))
		}
		return strings.Join(out, ",")
	}
	if ids(before) != ids(after) {
		t.Fatalf("IDs changed across syncs:\n%s\n%s", ids(before), ids(after))
	}
}

func TestTwoListsPrefixCategories(t *testing.T) {
	e := newEnv(t, fake.Options{})
	f2 := fake.New(fake.DefaultCatalog(), fake.Options{Username: "u2", Password: "p2"})
	base2 := f2.Start()
	t.Cleanup(f2.Close)
	id2, err := e.c.Store.CreateList(e.ctx, catalog.List{Name: "B", BaseURL: base2, Username: "u2", Password: "p2", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	e.c.Arbiter.SetCapacity(id2, 1)
	if err := e.c.Sync.SyncNow(e.ctx, id2); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.Store.CreateProfile(e.ctx, catalog.Profile{Name: "Tutto", Username: "tutto", Password: "t1", ListIDs: []catalog.ListID{1, id2}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	both := decode[[]item](t, e.api("tutto", "t1", "get_live_categories"))
	one := decode[[]item](t, e.api("salotto", "s1", "get_live_categories"))
	if len(both) != 2*len(one) {
		t.Fatalf("categories: both lists %d, one list %d", len(both), len(one))
	}
	for _, c := range both {
		if n := c.s("category_name"); !strings.HasPrefix(n, "[A] ") && !strings.HasPrefix(n, "[B] ") {
			t.Fatalf("missing list prefix: %q", n)
		}
	}
	for _, c := range one {
		if strings.HasPrefix(c.s("category_name"), "[") {
			t.Fatalf("unexpected prefix with one list: %q", c.s("category_name"))
		}
	}
}

func TestHiddenStream(t *testing.T) {
	e := newEnv(t, fake.Options{})
	lives := decode[[]item](t, e.api("salotto", "s1", "get_live_streams"))
	id := lives[1].s("stream_id")
	var sid int64
	fmt.Sscan(id, &sid)
	hidden := true
	if err := e.c.Store.PatchStream(e.ctx, sid, store.Patch{Hidden: &hidden}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(e.api("salotto", "s1", "get_live_streams")), `"stream_id":`+id+",") {
		t.Fatal("hidden stream still listed")
	}
	if strings.Contains(string(e.get("/get.php?username=salotto&password=s1")), "/"+id+".ts") {
		t.Fatal("hidden stream still in M3U")
	}
	resp, _ := e.readSome("/live/salotto/s1/"+id+".ts", 1, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("hidden stream: status %d, want 404", resp.StatusCode)
	}
}

func TestBusyAnswerNamesTheHolder(t *testing.T) {
	e := newEnv(t, fake.Options{})
	lives := decode[[]item](t, e.api("salotto", "s1", "get_live_streams"))
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.srv.URL+"/live/salotto/s1/"+lives[1].s("stream_id")+".ts", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	go func() { _, _ = io.Copy(io.Discard, resp.Body) }()

	r2, err := http.Get(e.srv.URL + "/live/camera/c1/" + lives[2].s("stream_id") + ".ts")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(r2.Body)
	r2.Body.Close()
	if r2.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "Salotto") {
		t.Fatalf("second client: %d %q, want 503 naming Salotto", r2.StatusCode, body)
	}
	// A movie for the other client is busy too (passthrough uses the same single slot).
	movies := decode[[]item](t, e.api("camera", "c1", "get_vod_streams"))
	r3, err := http.Get(fmt.Sprintf("%s/movie/camera/c1/%s.%s", e.srv.URL, movies[0].s("stream_id"), movies[0].s("container_extension")))
	if err != nil {
		t.Fatal(err)
	}
	r3.Body.Close()
	if r3.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("movie while busy: %d, want 503", r3.StatusCode)
	}
}

func TestBadCredentials(t *testing.T) {
	e := newEnv(t, fake.Options{})
	v := decode[map[string]map[string]any](t, e.api("salotto", "wrong", ""))
	if fmt.Sprint(v["user_info"]["auth"]) != "0" {
		t.Fatalf("auth = %v, want 0", v["user_info"]["auth"])
	}
	for i := 0; i < 9; i++ { // 10 failures in total
		_ = e.api("salotto", "wrong", "")
	}
	// The 11th attempt is refused even with the right password.
	resp, err := http.Get(e.srv.URL + "/player_api.php?username=salotto&password=s1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("after 11 failures: %d, want 429", resp.StatusCode)
	}
}

func TestMovieClientCloseReleasesUpstream(t *testing.T) {
	e := newEnv(t, fake.Options{VODRate: 200 << 10})
	movies := decode[[]item](t, e.api("salotto", "s1", "get_vod_streams"))
	_, b := e.readSome(fmt.Sprintf("/movie/salotto/s1/%s.%s", movies[0].s("stream_id"), movies[0].s("container_extension")), 1000, nil)
	if len(b) != 1000 {
		t.Fatalf("read %d bytes", len(b))
	}
	eventually(t, 5*time.Second, func() bool { return e.fake.ActiveConns() == 0 }, "upstream still open after the client left")
	// and the slot is free again for somebody else
	resp, _ := e.readSome(fmt.Sprintf("/movie/camera/c1/%s.%s", movies[0].s("stream_id"), movies[0].s("container_extension")), 10, map[string]string{"Range": "bytes=0-9"})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("slot not released: %d", resp.StatusCode)
	}
}

func TestXMLTVPassthroughCache(t *testing.T) {
	e := newEnv(t, fake.Options{XMLTVRateLimitEvery: 2})
	if err := e.c.EPGRefresher.RefreshNow(e.ctx, 1); err != nil {
		t.Fatalf("epg refresh: %v", err)
	}
	first := e.get("/xmltv.php?username=salotto&password=s1")
	n := e.fake.Requests("/xmltv.php")
	second := e.get("/xmltv.php?username=salotto&password=s1")
	if e.fake.Requests("/xmltv.php") != n {
		t.Fatal("second xmltv.php hit the provider instead of the cache")
	}
	if string(first) != string(second) || !strings.Contains(string(first), "<programme") {
		t.Fatalf("cached xmltv differs or is empty (%d bytes)", len(first))
	}
}

func TestXMLTVEmptyWhenProviderFails(t *testing.T) {
	e := newEnv(t, fake.Options{XMLTVRateLimitEvery: 1})
	_ = e.c.EPGRefresher.RefreshNow(e.ctx, 1)
	b := e.get("/xmltv.php?username=salotto&password=s1")
	if err := xml.Unmarshal(b, new(struct{ XMLName xml.Name })); err != nil || !strings.Contains(string(b), "<tv") {
		t.Fatalf("expected an empty valid XMLTV, got %q (%v)", b, err)
	}
}

func TestShortEPGEndToEnd(t *testing.T) {
	e := newEnv(t, fake.Options{})
	if err := e.c.EPGRefresher.RefreshNow(e.ctx, 1); err != nil {
		t.Fatalf("epg refresh: %v", err)
	}
	lives := decode[[]item](t, e.api("salotto", "s1", "get_live_streams"))
	var liveID string
	for _, s := range lives {
		if s.s("epg_channel_id") != "" {
			liveID = s.s("stream_id")
			break
		}
	}
	if liveID == "" {
		t.Fatal("no live stream with epg_channel_id")
	}
	shortResp := decode[map[string][]item](t, e.api("salotto", "s1", "get_short_epg", "stream_id", liveID, "limit", "2"))
	if len(shortResp["epg_listings"]) != 2 {
		t.Fatalf("short epg listings = %d, want 2", len(shortResp["epg_listings"]))
	}
	tableResp := decode[map[string][]item](t, e.api("salotto", "s1", "get_simple_data_table", "stream_id", liveID))
	if len(tableResp["epg_listings"]) < 2 {
		t.Fatalf("simple data table listings = %d, want >= 2", len(tableResp["epg_listings"]))
	}
}

func eventually(t *testing.T, within time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestFilmRightAfterOwnLiveChannel(t *testing.T) {
	e := newEnv(t, fake.Options{})
	lives := decode[[]item](t, e.api("salotto", "s1", "get_live_streams"))
	_, b := e.readSome("/live/salotto/s1/"+lives[1].s("stream_id")+".ts", 188*50, nil) // then the channel lingers
	if len(b) == 0 {
		t.Fatal("no live data")
	}
	movies := decode[[]item](t, e.api("salotto", "s1", "get_vod_streams"))
	resp, b := e.readSome(fmt.Sprintf("/movie/salotto/s1/%s.%s", movies[0].s("stream_id"), movies[0].s("container_extension")), 100,
		map[string]string{"Range": "bytes=0-99"})
	if resp.StatusCode != http.StatusPartialContent || len(b) != 100 {
		t.Fatalf("film right after own live channel: status %d, %d bytes", resp.StatusCode, len(b))
	}
}

func TestCategoryVisibility(t *testing.T) {
	e := newEnv(t, fake.Options{})
	cats := decode[[]item](t, e.api("salotto", "s1", "get_live_categories"))
	if len(cats) < 3 {
		t.Fatalf("need 3 live categories, got %d", len(cats))
	}
	id := func(it item) int64 { var v int64; fmt.Sscan(it.s("category_id"), &v); return v }
	c0, c1, c2 := id(cats[0]), id(cats[1]), id(cats[2])
	streamsIn := func(user, pass string) map[string]bool {
		out := map[string]bool{}
		for _, s := range decode[[]item](t, e.api(user, pass, "get_live_streams")) {
			out[s.s("category_id")] = true
		}
		return out
	}
	catsOf := func(user, pass string) map[string]bool {
		out := map[string]bool{}
		for _, c := range decode[[]item](t, e.api(user, pass, "get_live_categories")) {
			out[c.s("category_id")] = true
		}
		return out
	}
	s := func(v int64) string { return fmt.Sprint(v) }

	// Catalog-wide: hidden for everybody, streams included (even without a category filter) and in the M3U.
	hidden := true
	if err := e.c.Store.PatchCategory(e.ctx, c0, store.Patch{Hidden: &hidden}); err != nil {
		t.Fatal(err)
	}
	for _, u := range [][2]string{{"salotto", "s1"}, {"camera", "c1"}} {
		if catsOf(u[0], u[1])[s(c0)] || streamsIn(u[0], u[1])[s(c0)] {
			t.Fatalf("%s still sees the hidden category %d", u[0], c0)
		}
	}
	if strings.Contains(string(e.get("/get.php?username=salotto&password=s1")), `group-title="`+cats[0].s("category_name")+`"`) {
		t.Fatal("hidden category still in the M3U")
	}

	// Per profile, "all except": Camera excludes c1; Salotto still sees it.
	prof, err := e.c.Store.ProfileByCredentials(e.ctx, "camera", "c1")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.c.Store.SetProfileCategories(e.ctx, prof.ID, []int64{c1}, true); err != nil {
		t.Fatal(err)
	}
	if catsOf("camera", "c1")[s(c1)] || streamsIn("camera", "c1")[s(c1)] {
		t.Fatal("camera still sees its excluded category")
	}
	if !catsOf("salotto", "s1")[s(c1)] {
		t.Fatal("salotto lost a category excluded only for camera")
	}

	// Per profile, "only these": Camera picks c2 only.
	if err := e.c.Store.SetProfileCategoryMode(e.ctx, prof.ID, catalog.CategoriesSelected); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Store.SetProfileCategories(e.ctx, prof.ID, []int64{c2, c0}, true); err != nil {
		t.Fatal(err)
	}
	got := catsOf("camera", "c1")
	if len(got) != 1 || !got[s(c2)] {
		t.Fatalf("camera in selected mode sees %v, want only %d (c0 is hidden in the catalog)", got, c2)
	}
	st := streamsIn("camera", "c1")
	if len(st) != 1 || !st[s(c2)] {
		t.Fatalf("camera streams from categories %v, want only %d", st, c2)
	}
	// Direct play of a stream from a category the profile does not see -> 404.
	var other string
	for _, x := range decode[[]item](t, e.api("salotto", "s1", "get_live_streams")) {
		if x.s("category_id") == s(c1) {
			other = x.s("stream_id")
			break
		}
	}
	resp, _ := e.readSome("/live/camera/c1/"+other+".ts", 1, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("stream outside the profile's categories: %d, want 404", resp.StatusCode)
	}
}

func TestPlaylistExport(t *testing.T) {
	e := newEnv(t, fake.Options{})
	viaGet := string(e.get("/get.php?username=salotto&password=s1&type=m3u_plus&output=ts"))
	viaPath := string(e.get("/playlist/salotto/s1.m3u"))
	if viaGet != viaPath {
		t.Fatal("/playlist/<u>/<p>.m3u differs from get.php")
	}
	first, _, _ := strings.Cut(viaPath, "\n")
	if !strings.HasPrefix(first, "#EXTM3U url-tvg=\"") || !strings.Contains(first, "/xmltv.php?username=salotto&password=s1") {
		t.Fatalf("header without the guide: %q", first)
	}
	if !strings.Contains(viaPath, `tvg-chno="1"`) {
		t.Fatal("live channels without tvg-chno")
	}
	liveOnly := string(e.get("/playlist/salotto/s1.m3u8?kinds=live"))
	if strings.Contains(liveOnly, "/movie/") || !strings.Contains(liveOnly, "/live/salotto/s1/") {
		t.Fatal("kinds=live still lists films, or no channels")
	}
	resp, err := http.Get(e.srv.URL + "/playlist/salotto/wrong.m3u")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d, want 401", resp.StatusCode)
	}
}

func TestPlainM3UEndToEndAndEPG(t *testing.T) {
	movieData := make([]byte, 64<<10)
	for i := range movieData {
		movieData[i] = byte((i*37 + 0xA5) & 0xFF)
	}

	now := time.Now().UTC()
	xmltvBody := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="rai1.m3u.it"><display-name>Rai 1 M3U</display-name></channel>
  <programme start="%s" stop="%s" channel="rai1.m3u.it">
    <title lang="it">Telegiornale M3U</title>
    <desc lang="it">Edizione principale</desc>
  </programme>
</tv>`,
		now.Add(-15*time.Minute).Format("20060102150405 +0000"),
		now.Add(45*time.Minute).Format("20060102150405 +0000"),
	)
	var gzXML bytes.Buffer
	gzw := gzip.NewWriter(&gzXML)
	_, _ = gzw.Write([]byte(xmltvBody))
	_ = gzw.Close()
	gzXMLBytes := gzXML.Bytes()

	stopStreams := make(chan struct{})
	var m3uSrv *httptest.Server
	m3uSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fakeuser/fakepass/playlist.m3u8":
			w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
			fmt.Fprintf(w, "\uFEFF#EXTM3U url-tvg=\"%s/guide.xml.gz\"\r\n"+
				"#EXTINF:-1 tvg-id=\"rai1.m3u.it\" tvg-logo=\"http://img.invalid/r1.png\" group-title=\"Nazionali\",Rai 1 M3U\r\n"+
				"%s/live/ch1.ts\r\n"+
				"#EXTINF:-1 tvg-id=\"rai2.m3u.it\" group-title=\"Nazionali\",Rai 2 M3U\r\n"+
				"%s/live/ch2.ts\r\n"+
				"#EXTINF:-1 group-title=\"HLS\",Scartato HLS\r\n"+
				"%s/hls/ch3.m3u8\r\n"+
				"#EXTINF:-1 tvg-logo=\"http://img.invalid/f1.jpg\" group-title=\"Cinema\",Il Postino\r\n"+
				"%s/vod/postino.mp4\r\n",
				m3uSrv.URL, m3uSrv.URL, m3uSrv.URL, m3uSrv.URL, m3uSrv.URL,
			)
		case "/guide.xml.gz":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(gzXMLBytes)
		case "/live/ch1.ts", "/live/ch2.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			ts := fake.NewTS(3000)
			if _, err := w.Write(ts.Next(4 * time.Second)); err != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
			tk := time.NewTicker(80 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-stopStreams:
					return
				case <-tk.C:
					if _, err := w.Write(ts.Next(80 * time.Millisecond)); err != nil {
						return
					}
					if fl != nil {
						fl.Flush()
					}
				}
			}
		case "/vod/postino.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "postino.mp4", time.Time{}, bytes.NewReader(movieData))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(stopStreams)
		m3uSrv.Close()
	})

	dir := t.TempDir()
	var logBuf bytes.Buffer
	lg := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg := config.Config{
		DataDir:           dir,
		DBPath:            dir + "/iptv.db",
		VODCacheDir:       dir + "/vod",
		VODCacheMaxGB:     1,
		LiveDelay:         500 * time.Millisecond,
		LiveBuffer:        15 * time.Second,
		LiveLinger:        500 * time.Millisecond,
		SyncInterval:      time.Hour,
		EPGInterval:       time.Hour,
		BootstrapListURL:  m3uSrv.URL + "/fakeuser/fakepass/playlist.m3u8",
		BootstrapProfiles: "Salotto:salotto:s1,Camera:camera:c1",
	}

	ctx := context.Background()
	c, err := app.Build(ctx, cfg, lg)
	if err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	// Bootstrap created a plain M3U list with arbiter capacity 1.
	l, err := c.Store.GetList(ctx, 1)
	if err != nil {
		t.Fatalf("GetList: %v", err)
	}
	if l.Kind != catalog.ListM3U {
		t.Fatalf("bootstrapped list Kind = %q, want %q", l.Kind, catalog.ListM3U)
	}
	if got := c.Arbiter.Capacity(1); got != 1 {
		t.Fatalf("initial arbiter capacity = %d, want 1", got)
	}

	// Sync populates catalog, keeps arbiter capacity 1, and saves url-tvg into EPGURL.
	if err := c.Sync.SyncNow(ctx, 1); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}
	if got := c.Arbiter.Capacity(1); got != 1 {
		t.Fatalf("arbiter capacity after sync = %d, want 1", got)
	}
	l, err = c.Store.GetList(ctx, 1)
	if err != nil {
		t.Fatalf("GetList after sync: %v", err)
	}
	if l.EPGURL != m3uSrv.URL+"/guide.xml.gz" {
		t.Fatalf("EPGURL after sync = %q, want %q", l.EPGURL, m3uSrv.URL+"/guide.xml.gz")
	}

	// EPGRefresher imports the gzipped XMLTV from the discovered EPGURL.
	if err := c.EPGRefresher.RefreshNow(ctx, 1); err != nil {
		t.Fatalf("EPGRefresher.RefreshNow: %v", err)
	}

	srv := httptest.NewServer(c.StreamHandler())
	t.Cleanup(srv.Close)
	e := &env{t: t, base: m3uSrv.URL, c: c, srv: srv, cl: &http.Client{Timeout: 20 * time.Second}, ctx: ctx}

	lives := decode[[]item](t, e.api("salotto", "s1", "get_live_streams"))
	if len(lives) != 2 {
		t.Fatalf("live streams = %d (%v), want 2", len(lives), lives)
	}
	movies := decode[[]item](t, e.api("salotto", "s1", "get_vod_streams"))
	if len(movies) != 1 {
		t.Fatalf("vod streams = %d (%v), want 1", len(movies), movies)
	}

	// get_vod_info returns minimal info built from stream without logging WARN.
	logBuf.Reset()
	vinfo := decode[map[string]item](t, e.api("salotto", "s1", "get_vod_info", "vod_id", movies[0].s("stream_id")))
	if vinfo["movie_data"].s("stream_id") != movies[0].s("stream_id") || vinfo["info"].s("name") != "Il Postino" {
		t.Fatalf("unexpected get_vod_info: %v", vinfo)
	}
	if strings.Contains(logBuf.String(), "level=WARN") {
		t.Fatalf("unexpected WARN on M3U get_vod_info: %s", logBuf.String())
	}

	// Full-text search and category visibility work on M3U lists too.
	hits, err := c.Store.Search(ctx, "Postino", nil, []catalog.ListID{1}, 10)
	if err != nil || len(hits) != 1 || hits[0].Name != "Il Postino" {
		t.Fatalf("Search on M3U list: hits=%v err=%v", hits, err)
	}

	// XMLTV and ShortEPG serve the imported EPG programme.
	xmlOut := e.get("/xmltv.php?username=salotto&password=s1")
	if !strings.Contains(string(xmlOut), "Telegiornale M3U") {
		t.Fatalf("expected imported programme in xmltv.php, got: %s", xmlOut)
	}
	shortEPG := decode[map[string][]item](t, e.api("salotto", "s1", "get_short_epg", "stream_id", lives[0].s("stream_id")))
	if len(shortEPG["epg_listings"]) != 1 {
		t.Fatalf("short epg listings = %d, want 1", len(shortEPG["epg_listings"]))
	}

	// Hold channel 1 open with Salotto: valid TS packets, and Camera on channel 2 gets 503.
	liveCtx, cancelLive := context.WithCancel(ctx)
	req1, _ := http.NewRequestWithContext(liveCtx, http.MethodGet, srv.URL+"/live/salotto/s1/"+lives[0].s("stream_id")+".ts", nil)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		cancelLive()
		t.Fatalf("open live ch1: %v", err)
	}
	tsBuf := make([]byte, 188*20)
	if _, err := io.ReadFull(resp1.Body, tsBuf); err != nil {
		_ = resp1.Body.Close()
		cancelLive()
		t.Fatalf("read live TS: %v", err)
	}
	if resp1.StatusCode != http.StatusOK || tsBuf[0] != 0x47 || tsBuf[188] != 0x47 {
		_ = resp1.Body.Close()
		cancelLive()
		t.Fatalf("invalid TS response: status=%d b0=%#x b188=%#x", resp1.StatusCode, tsBuf[0], tsBuf[188])
	}
	go func() { _, _ = io.Copy(io.Discard, resp1.Body) }()

	resp2, err := http.Get(srv.URL + "/live/camera/c1/" + lives[1].s("stream_id") + ".ts")
	if err != nil {
		_ = resp1.Body.Close()
		cancelLive()
		t.Fatalf("second client live ch2: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		_ = resp1.Body.Close()
		cancelLive()
		t.Fatalf("second client status = %d, want 503", resp2.StatusCode)
	}

	// Release Salotto's live stream, then request VOD movie with Range: bytes=100-199.
	cancelLive()
	_ = resp1.Body.Close()

	moviePath := fmt.Sprintf("/movie/salotto/s1/%s.mp4", movies[0].s("stream_id"))
	mResp, mBytes := e.readSome(moviePath, 100, map[string]string{"Range": "bytes=100-199"})
	if mResp.StatusCode != http.StatusPartialContent || len(mBytes) != 100 {
		t.Fatalf("movie Range status=%d len=%d, want 206 and 100", mResp.StatusCode, len(mBytes))
	}
	if !bytes.Equal(mBytes, movieData[100:200]) {
		t.Fatalf("movie Range bytes mismatch")
	}
}

func TestStreamListenerCoexistenceXtreamAndPlayer(t *testing.T) {
	e := newEnv(t, fake.Options{MaxConns: 1})

	// Xtream routes still work: player_api.php, get.php, and /{u}/{p}/{id}.ts.
	acc := decode[map[string]item](t, e.api("salotto", "s1", ""))
	if acc["user_info"].s("auth") != "1" {
		t.Fatalf("player_api.php auth = %v, want 1", acc["user_info"]["auth"])
	}
	m3u := string(e.get("/get.php?username=salotto&password=s1"))
	if !strings.Contains(m3u, "#EXTM3U") {
		t.Fatalf("get.php did not return M3U")
	}
	lives := decode[[]item](t, e.api("salotto", "s1", "get_live_streams"))
	if len(lives) == 0 {
		t.Fatal("expected live streams")
	}
	tsResp, tsBytes := e.readSome("/salotto/s1/"+lives[0].s("stream_id")+".ts", 188, nil)
	if tsResp.StatusCode != http.StatusOK || len(tsBytes) != 188 || tsBytes[0] != 0x47 {
		t.Fatalf("short live route = %d len=%d", tsResp.StatusCode, len(tsBytes))
	}

	// Player web UI and static assets work on the same :8095 listener (even 3-segment /watch/assets/app.js).
	watchHTML := string(e.get("/watch"))
	if !strings.Contains(watchHTML, "/watch/assets/app.js") {
		t.Fatalf("GET /watch missing app.js reference")
	}
	appJS := string(e.get("/watch/assets/app.js"))
	if !strings.Contains(appJS, "/api/client/v1/login") {
		t.Fatalf("GET /watch/assets/app.js unexpected content")
	}

	// Client API login + /me work on the same listener.
	loginBody := strings.NewReader(`{"username":"salotto","password":"s1"}`)
	resp, err := e.cl.Post(e.srv.URL+"/api/client/v1/login", "application/json", loginBody)
	if err != nil {
		t.Fatalf("POST /api/client/v1/login: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/client/v1/login = %d: %s", resp.StatusCode, raw)
	}
	loginRes := decode[map[string]any](t, raw)
	tok, _ := loginRes["token"].(string)
	if tok == "" {
		t.Fatalf("missing token in login response: %s", raw)
	}

	meReq, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/client/v1/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+tok)
	meResp, err := e.cl.Do(meReq)
	if err != nil {
		t.Fatalf("GET /api/client/v1/me: %v", err)
	}
	meRaw, _ := io.ReadAll(meResp.Body)
	_ = meResp.Body.Close()
	if meResp.StatusCode != http.StatusOK || !strings.Contains(string(meRaw), `"Salotto"`) {
		t.Fatalf("GET /api/client/v1/me = %d: %s", meResp.StatusCode, meRaw)
	}
}
