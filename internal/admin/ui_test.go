package admin_test

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/admin"
	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

func (e *testEnv) doUI(method, path string, form url.Values, hx bool) (*http.Response, string) {
	e.t.Helper()
	var bodyReader io.Reader
	if form != nil {
		bodyReader = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, e.adminSrv.URL+path, bodyReader)
	if err != nil {
		e.t.Fatalf("new UI request %s %s: %v", method, path, err)
	}
	req.SetBasicAuth(adminUser, adminPass)
	if hx {
		req.Header.Set("HX-Request", "true")
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := e.cl.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read UI response %s %s: %v", method, path, err)
	}
	return resp, string(data)
}

func assertContainsAll(t *testing.T, ctx string, html string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if !strings.Contains(html, n) {
			t.Errorf("%s: expected HTML to contain %q", ctx, n)
		}
	}
}

func TestUIAuthStaticAndNoExternalHTTP(t *testing.T) {
	env := newTestEnv(t)

	// Unauthenticated UI & static routes must return 401.
	for _, path := range []string{"/", "/lists", "/profiles", "/catalog", "/dedup", "/vod", "/static/style.css", "/static/htmx.min.js"} {
		resp, err := env.cl.Get(env.adminSrv.URL + path)
		if err != nil {
			t.Fatalf("GET %s without auth: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s without auth = %d, want 401", path, resp.StatusCode)
		}
	}

	// Embedded static assets load cleanly with auth.
	resp, js := env.doUI(http.MethodGet, "/static/htmx.min.js", nil, false)
	if resp.StatusCode != http.StatusOK || !strings.Contains(js, "htmx") {
		t.Fatalf("GET /static/htmx.min.js failed: status=%d len=%d", resp.StatusCode, len(js))
	}
	resp, css := env.doUI(http.MethodGet, "/static/style.css", nil, false)
	if resp.StatusCode != http.StatusOK || !strings.Contains(css, "prefers-color-scheme") {
		t.Fatalf("GET /static/style.css failed: status=%d", resp.StatusCode)
	}

	// Templates and CSS must not reference external http/https resources.
	err := fs.WalkDir(os.DirFS("ui"), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || strings.HasSuffix(p, ".min.js") || strings.HasSuffix(p, ".txt") { // vendored code and licenses
			return nil
		}
		b, err := os.ReadFile(filepath.Join("ui", p))
		if err != nil {
			return err
		}
		lower := strings.ToLower(string(b))
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") || strings.Contains(lower, "http") {
			t.Errorf("ui/%s contains forbidden external http reference", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk ui dir: %v", err)
	}
}

func TestUIRegisterUIContract(t *testing.T) {
	env := newTestEnv(t)
	opt := admin.Options{
		C:        env.c,
		User:     adminUser,
		Password: adminPass,
		Version:  "contract-1.0",
	}
	mux := admin.NewAPI(opt)
	admin.RegisterUI(mux, opt)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := env.cl.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET / on RegisterUI mux: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
}

func TestUIPages200KeyElementsAndNoSecrets(t *testing.T) {
	env := newTestEnv(t)

	// Start an active live session so dashboard shows subscribers & buffer ahead.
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

	// Prefetch a movie so VOD page is populated too.
	movies, err := env.c.Store.Streams(context.Background(), store.StreamFilter{Kind: catalog.KindMovie, Limit: 1})
	if err != nil || len(movies) == 0 {
		t.Fatalf("load movie: %v", err)
	}
	resp, prefetchBody := env.doUI(http.MethodPost, "/ui/catalog/vod/prefetch", url.Values{
		"kind":      {"movie"},
		"id":        {fmt.Sprintf("%d", movies[0].ID)},
		"ttl_hours": {"72"},
	}, true)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /ui/catalog/vod/prefetch = %d: %s", resp.StatusCode, prefetchBody)
	}

	// Check every full page returns 200, contains key elements, and leaks NO password.
	pages := []struct {
		path     string
		elements []string
	}{
		{
			path: "/",
			elements: []string{
				`hx-trigger="every 5s"`,
				"Connessioni verso il provider",
				"Libera la connessione",
				"hx-confirm=",
				"Canali in diretta",
				"Salotto",
				"192.168.1.50",
				"Buffer davanti",
				"Catalogo e guida TV",
				"Film in cache",
			},
		},
		{
			path: "/lists",
			elements: []string{
				"Account Xtream",
				upUser,
				"Aggiorna ora",
				"Aggiorna guida",
				"Aggiungi lista",
				"Playlist M3U",
			},
		},
		{
			path: "/profiles",
			elements: []string{
				"Scegli le categorie",
				"Salotto",
				"salotto",
				"Xtream Codes",
				":8095",
				"8095",
			},
		},
		{
			path: "/catalog",
			elements: []string{
				`hx-get="/ui/catalog/search"`,
				`delay:300ms`,
				"Intrattenimento",
				"Rai 1 HD",
				"Preferito",
				"Nascondi",
				"Salva nome",
				"Buffer di partenza (s)",
			},
		},
		{
			path: "/catalog?kind=movie",
			elements: []string{
				"La Vita è Bella",
				"Scarica",
				"24 ore",
				"3 giorni",
				"1 settimana",
				"nessuna scadenza",
				`<option value="72" selected>3 giorni</option>`,
			},
		},
		{
			path: "/vod",
			elements: []string{
				"Uso quota cache",
				"Elementi in cache",
				movies[0].Name,
				"Scade il",
				"Proroga",
				"+24 h",
				"+3 giorni",
				"nessuna scadenza",
				"Elimina",
			},
		},
	}

	for _, tc := range pages {
		resp, html := env.doUI(http.MethodGet, tc.path, nil, false)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", tc.path, resp.StatusCode)
		}
		assertContainsAll(t, tc.path, html, tc.elements...)
		assertNoSecret(t, "GET "+tc.path, []byte(html), upPass, adminPass, "salotto-secret")
	}

	// Verify dashboard external-use warning when upstream active_cons > our proxy slots.
	sub.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(env.c.Arbiter.Snapshot()[1]) == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	extResp, err := env.cl.Get(env.base + "/live/" + upUser + "/" + upPass + "/102.ts")
	if err != nil {
		t.Fatalf("open external stream on fake: %v", err)
	}
	defer func() { _ = extResp.Body.Close() }()
	buf := make([]byte, 188)
	if _, err := io.ReadFull(extResp.Body, buf); err != nil {
		t.Fatalf("read external stream packet: %v", err)
	}
	resp, dashHTML := env.doUI(http.MethodGet, "/ui/dashboard?refresh_account=1", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui/dashboard = %d", resp.StatusCode)
	}
	assertContainsAll(t, "external-warning", dashHTML, "da fuori casa", "connessioni attive")
}

func TestUIListsAndProfilesCRUDAndActions(t *testing.T) {
	env := newTestEnv(t)

	// Start a second fake upstream with its own secret password so Sync/EPG succeed on list 2 too.
	listSecret := "ui-list-secret-xyz"
	fake2 := fake.New(fake.DefaultCatalog(), fake.Options{
		Username: upUser,
		Password: listSecret,
		MaxConns: 2,
	})
	base2 := fake2.Start()
	t.Cleanup(fake2.Close)

	// Create a second list via UI form.
	resp, html := env.doUI(http.MethodPost, "/ui/lists", url.Values{
		"name":      {"Seconda"},
		"base_url":  {base2},
		"username":  {upUser},
		"password":  {listSecret},
		"max_conns": {"2"},
		"enabled":   {"1"},
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/lists = %d: %s", resp.StatusCode, html)
	}
	assertContainsAll(t, "create list", html, "Seconda", "aggiunta")
	assertNoSecret(t, "POST /ui/lists", []byte(html), listSecret, upPass, adminPass)

	// Update list 2 with empty password -> must preserve existing password.
	resp, html = env.doUI(http.MethodPost, "/ui/lists/2", url.Values{
		"name":      {"Seconda Mod"},
		"base_url":  {base2},
		"username":  {upUser},
		"password":  {""},
		"max_conns": {"2"},
		"enabled":   {"1"},
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/lists/2 = %d: %s", resp.StatusCode, html)
	}
	assertContainsAll(t, "update list", html, "Seconda Mod")
	assertNoSecret(t, "POST /ui/lists/2", []byte(html), listSecret)

	gotList, err := env.c.Store.GetList(context.Background(), 2)
	if err != nil || gotList.Password != listSecret {
		t.Fatalf("list password not preserved: got=%q err=%v", gotList.Password, err)
	}

	// Trigger Sync and EPG refresh from UI.
	resp, html = env.doUI(http.MethodPost, "/ui/lists/2/sync", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/lists/2/sync = %d: %s", resp.StatusCode, html)
	}
	assertContainsAll(t, "sync list", html, "Sincronizzazione catalogo completata", "nuovi")

	resp, html = env.doUI(http.MethodPost, "/ui/lists/2/epg", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/lists/2/epg = %d: %s", resp.StatusCode, html)
	}
	assertContainsAll(t, "epg list", html, "Aggiornamento EPG completato", "programmi su")

	// Create a profile via UI form.
	profSecret := "camera-secret-ui-99"
	resp, html = env.doUI(http.MethodPost, "/ui/profiles", url.Values{
		"name":     {"Camera"},
		"username": {"camera"},
		"password": {profSecret},
		"list_ids": {"1", "2"},
		"enabled":  {"1"},
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/profiles = %d: %s", resp.StatusCode, html)
	}
	assertContainsAll(t, "create profile", html, "Camera", "camera", "Seconda Mod")
	assertNoSecret(t, "POST /ui/profiles", []byte(html), profSecret, "salotto-secret")

	// Update profile 2 keeping password empty, keeping only list 1.
	resp, html = env.doUI(http.MethodPost, "/ui/profiles/2", url.Values{
		"name":     {"Camera Letto"},
		"username": {"camera"},
		"password": {""},
		"list_ids": {"1"},
		"enabled":  {"1"},
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/profiles/2 = %d: %s", resp.StatusCode, html)
	}
	assertContainsAll(t, "update profile", html, "Camera Letto")
	assertNoSecret(t, "POST /ui/profiles/2", []byte(html), profSecret)

	// Delete profile 2 & list 2.
	resp, html = env.doUI(http.MethodDelete, "/ui/profiles/2", nil, true)
	if resp.StatusCode != http.StatusOK || strings.Contains(html, "Camera Letto") {
		t.Fatalf("DELETE /ui/profiles/2 failed: status=%d", resp.StatusCode)
	}
	resp, html = env.doUI(http.MethodDelete, "/ui/lists/2", nil, true)
	if resp.StatusCode != http.StatusOK || strings.Contains(html, "Seconda Mod") {
		t.Fatalf("DELETE /ui/lists/2 failed: status=%d", resp.StatusCode)
	}
}

func TestUICatalogInteractionsPaginationAndVODActions(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Seed 150 live channels in a new category to verify 100-per-page pagination.
	snap := catalog.Snapshot{
		Categories: []catalog.SnapCategory{
			{Kind: catalog.KindLive, UpstreamID: "900", Name: "Categoria Grande"},
		},
	}
	for i := 1; i <= 150; i++ {
		snap.Streams = append(snap.Streams, catalog.SnapStream{
			Kind:               catalog.KindLive,
			UpstreamID:         fmt.Sprintf("9%03d", i),
			CategoryUpstreamID: "900",
			Name:               fmt.Sprintf("Canale Test %03d", i),
			ContainerExt:       "ts",
		})
	}
	if _, err := env.c.Store.ApplySnapshot(ctx, 1, snap); err != nil {
		t.Fatalf("apply large snapshot: %v", err)
	}

	cats, err := env.c.Store.Categories(ctx, store.CategoryFilter{Kind: catalog.KindLive})
	if err != nil || len(cats) == 0 {
		t.Fatalf("load categories: %v", err)
	}
	var bigCatID int64
	for _, c := range cats {
		if c.Name == "Categoria Grande" {
			bigCatID = c.ID
			break
		}
	}
	if bigCatID == 0 {
		t.Fatal("Categoria Grande not found")
	}

	// First page of 100 items must contain "Carica altri" with offset=100.
	resp, page1 := env.doUI(http.MethodGet, fmt.Sprintf("/ui/catalog/items?list_id=1&kind=live&category_id=%d", bigCatID), nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET catalog items page 1 = %d", resp.StatusCode)
	}
	assertContainsAll(t, "catalog page 1", page1, "Canale Test 001", "Canale Test 100", "Mostra altri", "offset=100")
	if strings.Contains(page1, "Canale Test 101") {
		t.Fatal("page 1 must not contain item 101")
	}

	// Second page (append=1, offset=100) must contain items 101..150 and no "Carica altri".
	resp, page2 := env.doUI(http.MethodGet, fmt.Sprintf("/ui/catalog/items?list_id=1&kind=live&category_id=%d&offset=100&append=1", bigCatID), nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET catalog items page 2 = %d", resp.StatusCode)
	}
	assertContainsAll(t, "catalog page 2", page2, "Canale Test 101", "Canale Test 150")
	if strings.Contains(page2, "Carica altri") {
		t.Fatal("page 2 must not contain Carica altri when all items fit")
	}

	// Patch stream: favorite, hidden, rename, and set delay.
	streams, err := env.c.Store.Streams(ctx, store.StreamFilter{CategoryID: bigCatID, Limit: 1})
	if err != nil || len(streams) == 0 {
		t.Fatalf("load stream: %v", err)
	}
	sid := streams[0].ID

	resp, rowHTML := env.doUI(http.MethodPatch, fmt.Sprintf("/ui/catalog/streams/%d", sid), url.Values{
		"custom_name": {"Canale Custom"},
		"favorite":    {"1"},
		"hidden":      {"1"},
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH stream = %d: %s", resp.StatusCode, rowHTML)
	}
	assertContainsAll(t, "patched stream row", rowHTML, "Canale Custom", "Togli dai preferiti", "nascosto alle TV")

	resp, rowHTML = env.doUI(http.MethodPut, fmt.Sprintf("/ui/catalog/streams/%d/settings", sid), url.Values{
		"delay_seconds": {"18.5"},
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT stream settings = %d: %s", resp.StatusCode, rowHTML)
	}
	assertContainsAll(t, "stream delay row", rowHTML, `value="18.5"`)

	// Search across lists via /ui/catalog/search.
	resp, searchHTML := env.doUI(http.MethodGet, "/ui/catalog/search?q=Canale%20Custom", nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui/catalog/search = %d", resp.StatusCode)
	}
	assertContainsAll(t, "catalog search", searchHTML, "Risultati per")

	// Series detail & season prefetch.
	// First sync again so default catalog series (present in fake) are in DB.
	if err := env.c.Sync.SyncNow(ctx, 1); err != nil {
		t.Fatalf("re-sync: %v", err)
	}
	series, err := env.c.Store.SeriesList(ctx, store.SeriesFilter{Limit: 1})
	if err != nil || len(series) == 0 {
		t.Fatalf("load series: %v", err)
	}
	resp, detailHTML := env.doUI(http.MethodGet, fmt.Sprintf("/ui/catalog/series/%d", series[0].ID), nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui/catalog/series/%d = %d: %s", series[0].ID, resp.StatusCode, detailHTML)
	}
	assertContainsAll(t, "series detail", detailHTML, "Stagione 1", "Scarica la stagione", "S01E01")

	resp, prefHTML := env.doUI(http.MethodPost, "/ui/catalog/vod/prefetch", url.Values{
		"kind":      {"season"},
		"series_id": {fmt.Sprintf("%d", series[0].ID)},
		"season":    {"1"},
		"ttl_hours": {"24"},
	}, true)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST season prefetch = %d: %s", resp.StatusCode, prefHTML)
	}
	assertContainsAll(t, "season prefetch", prefHTML, "In coda (2)")

	// Wait briefly until episode downloads finish so delete succeeds cleanly.
	entries := env.c.VODCache.Entries()
	if len(entries) == 0 {
		t.Fatal("expected VOD entries after prefetch")
	}
	key := entries[0].Item.Key
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		idle := false
		for _, e := range env.c.VODCache.Entries() {
			if e.Item.Key == key && e.State == "idle" {
				idle = true
				break
			}
		}
		if idle {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// VOD extend (+24h), set never ("mai"), pin, delete.
	resp, vodHTML := env.doUI(http.MethodPut, "/ui/vod/"+key+"/expiry", url.Values{"extend": {"24"}}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT expiry +24h = %d: %s", resp.StatusCode, vodHTML)
	}
	resp, vodHTML = env.doUI(http.MethodPut, "/ui/vod/"+key+"/expiry", url.Values{"extend": {"never"}}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT expiry never = %d: %s", resp.StatusCode, vodHTML)
	}
	assertContainsAll(t, "vod never expiry", vodHTML, "<td>mai</td>")

	resp, vodHTML = env.doUI(http.MethodPut, "/ui/vod/"+key+"/pin", url.Values{"pinned": {"1"}}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT pin = %d: %s", resp.StatusCode, vodHTML)
	}
	assertContainsAll(t, "vod pinned", vodHTML, "Fissato", "Sblocca")

	resp, vodHTML = env.doUI(http.MethodDelete, "/ui/vod/"+key, nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /ui/vod/%s = %d: %s", key, resp.StatusCode, vodHTML)
	}
	assertContainsAll(t, "vod deleted", vodHTML, "Elemento eliminato dalla cache")
}

func TestUIDashboardTakeover(t *testing.T) {
	env := newTestEnv(t)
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
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	resp, html := env.doUI(http.MethodPost, "/ui/live/takeover", url.Values{"list_id": {"1"}}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/live/takeover = %d: %s", resp.StatusCode, html)
	}
	assertContainsAll(t, "takeover flash", html, "takeover eseguito")
}

func TestProfileLinksOnDemand(t *testing.T) {
	env := newTestEnv(t)
	resp, page := env.doUI(http.MethodGet, "/profiles", nil, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /profiles = %d", resp.StatusCode)
	}
	assertContainsAll(t, "profiles", page, "Copia M3U canali", `data-copy-link="/ui/profiles/1/link?what=m3u_live"`)
	assertNoSecret(t, "GET /profiles", []byte(page), "salotto-secret")

	for what, want := range map[string]string{
		"m3u_live": "/playlist/salotto/salotto-secret.m3u?kinds=live",
		"m3u_all":  "/playlist/salotto/salotto-secret.m3u",
		"epg":      "/xmltv.php?username=salotto&password=salotto-secret",
	} {
		resp, body := env.doUI(http.MethodGet, "/ui/profiles/1/link?what="+what, nil, false)
		if resp.StatusCode != http.StatusOK || !strings.HasSuffix(body, want) {
			t.Fatalf("link %s: %d %q, want suffix %q", what, resp.StatusCode, body, want)
		}
	}
	if resp, _ := env.doUI(http.MethodGet, "/ui/profiles/999/link?what=epg", nil, false); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown profile: %d, want 404", resp.StatusCode)
	}
}

func TestUICreateM3UListWithoutLeakingTheURL(t *testing.T) {
	env := newTestEnv(t)
	form := url.Values{
		"kind":         {"m3u"},
		"name":         {"Playlist"},
		"playlist_url": {"http://playlist.invalid/u/topsecret-token/list.m3u8"},
		"epg_url":      {"http://playlist.invalid/guide.xml?password=epgsecret"},
		"max_conns":    {"1"},
		"enabled":      {"1"},
	}
	resp, html := env.doUI(http.MethodPost, "/ui/lists", form, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/lists (m3u) = %d: %s", resp.StatusCode, html)
	}
	assertContainsAll(t, "m3u list card", html, "Playlist M3U", "Playlist")
	assertNoSecret(t, "POST /ui/lists", []byte(html), "topsecret-token", "epgsecret")
	_, page := env.doUI(http.MethodGet, "/lists", nil, false)
	assertNoSecret(t, "GET /lists", []byte(page), "topsecret-token", "epgsecret")

	// Editing without touching the guide keeps it.
	lists, err := env.c.Store.Lists(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var id catalog.ListID
	for _, l := range lists {
		if l.Name == "Playlist" {
			id = l.ID
		}
	}
	resp, _ = env.doUI(http.MethodPost, fmt.Sprintf("/ui/lists/%d", id), url.Values{"kind": {"m3u"}, "name": {"Playlist 2"}, "max_conns": {"1"}, "enabled": {"1"}}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update m3u list = %d", resp.StatusCode)
	}
	l, err := env.c.Store.GetList(context.Background(), id)
	if err != nil || l.Name != "Playlist 2" || l.EPGURL == "" || l.PlaylistURL == "" {
		t.Fatalf("after edit: %+v %v", l, err)
	}
}

func TestUICatalogViewToggleSeriesCloseAndTemplates(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	if err := env.c.Sync.SyncNow(ctx, 1); err != nil {
		t.Fatalf("sync: %v", err)
	}
	series, err := env.c.Store.SeriesList(ctx, store.SeriesFilter{Limit: 1})
	if err != nil || len(series) == 0 {
		t.Fatalf("load series: %v", err)
	}
	sid := series[0].ID

	// Default catalog (live) includes the Lista/Griglia toggle and SVG sprite symbols, defaulting to list.
	resp, html := env.doUI(http.MethodGet, "/catalog", nil, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /catalog = %d", resp.StatusCode)
	}
	assertContainsAll(t, "catalog default view", html,
		`id="i-list"`,
		`id="i-grid"`,
		`data-view-set="list"`,
		`data-view-set="grid"`,
		`<div class="item-rows" id="catalog-items-list">`,
	)

	// Passing view=grid switches markup server-side on live, movie, series, and search.
	for _, tc := range []struct {
		name     string
		path     string
		hx       bool
		expected []string
	}{
		{
			name: "live grid",
			path: "/catalog?kind=live&view=grid",
			expected: []string{
				`<input type="hidden" name="view" id="cat-view" value="grid">`,
				`data-view-set="grid" aria-pressed="true"`,
				`<div class="item-rows is-grid" id="catalog-items-list">`,
				"Rai 1 HD",
			},
		},
		{
			name: "movie grid",
			path: "/catalog?kind=movie&view=grid",
			expected: []string{
				`data-view-set="grid" aria-pressed="true"`,
				`<div class="item-rows is-grid" id="catalog-items-list">`,
				"La Vita è Bella",
			},
		},
		{
			name: "series grid",
			path: "/catalog?kind=series&view=grid",
			expected: []string{
				`data-view-set="grid" aria-pressed="true"`,
				`<div class="item-rows is-grid" id="catalog-items-list">`,
				`aria-expanded="false"`,
				fmt.Sprintf(`aria-controls="series-detail-%d"`, sid),
				fmt.Sprintf(`data-series-toggle="%d"`, sid),
				fmt.Sprintf(`hx-target="#series-detail-%d"`, sid),
				fmt.Sprintf(`id="series-detail-%d"`, sid),
			},
		},
		{
			name: "search grid",
			path: "/ui/catalog/search?q=Rai&view=grid",
			hx:   true,
			expected: []string{
				`catalog-layout is-search`,
				`data-view-set="grid" aria-pressed="true"`,
				`<div class="item-rows is-grid" id="catalog-search-list">`,
				"Risultati per",
			},
		},
	} {
		resp, body := env.doUI(http.MethodGet, tc.path, nil, tc.hx)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", tc.path, resp.StatusCode, body)
		}
		assertContainsAll(t, tc.name, body, tc.expected...)
	}

	// Series episodes detail includes an explicit Chiudi button wired to the series ID.
	resp, detailHTML := env.doUI(http.MethodGet, fmt.Sprintf("/ui/catalog/series/%d", sid), nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui/catalog/series/%d = %d: %s", sid, resp.StatusCode, detailHTML)
	}
	assertContainsAll(t, "series detail close button", detailHTML,
		fmt.Sprintf(`data-series-close="%d"`, sid),
		`<use href="#i-close"/>`,
		"Chiudi",
	)
}

func TestUIDedupPageSettingsMoveSplitAndRebuild(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	l2, err := env.c.Store.CreateList(ctx, catalog.List{
		Name:        "Secondaria",
		Kind:        catalog.ListM3U,
		PlaylistURL: "http://playlist.invalid/u/dedup-secret-99/list.m3u8",
		MaxConns:    1,
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.c.Store.ApplySnapshot(ctx, l2, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "d1", Name: "IT | Sky Sport F1 FHD", SourceURL: "http://playlist.invalid/1.ts"},
			{Kind: catalog.KindLive, UpstreamID: "d2", Name: "Sky Sport F1 [Backup]", SourceURL: "http://playlist.invalid/2.ts"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Rebuild from UI.
	resp, html := env.doUI(http.MethodPost, "/ui/dedup/rebuild", url.Values{}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/dedup/rebuild = %d: %s", resp.StatusCode, html)
	}
	assertContainsAll(t, "rebuild ui", html, "Gruppi ricalcolati", "Sky Sport F1", "3 sorgenti", "Secondaria")
	assertNoSecret(t, "POST /ui/dedup/rebuild", []byte(html), "dedup-secret-99", upPass, adminPass)

	// Full /dedup page renders all three toggles and navbar active state without leaking secrets.
	resp, page := env.doUI(http.MethodGet, "/dedup", nil, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dedup = %d: %s", resp.StatusCode, page)
	}
	assertContainsAll(t, "GET /dedup", page,
		"Deduplica automatica canali live",
		"Raggruppa qualità differenti (4K, FHD, HD, SD)",
		"Preferisci 4K quando possibile",
		"Ricalcola ora",
		"Separa",
		"Su",
		"Giù",
	)
	assertNoSecret(t, "GET /dedup", []byte(page), "dedup-secret-99", upPass, adminPass)

	// Toggle settings with merge_qualities=0 and prefer_4k=1 -> prefer_4k forced off and rendered disabled.
	resp, settingsHTML := env.doUI(http.MethodPost, "/ui/dedup/settings", url.Values{
		"enabled":         {"1"},
		"merge_qualities": {"0"},
		"prefer_4k":       {"1"},
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/dedup/settings = %d: %s", resp.StatusCode, settingsHTML)
	}
	assertContainsAll(t, "merge_qualities=0 disables prefer_4k", settingsHTML, `id="dedup-prefer-4k"`, `disabled`)
	savedDS, err := env.c.Store.GetDedupSettings(ctx)
	if err != nil || !savedDS.Enabled || savedDS.MergeQualities || savedDS.Prefer4K {
		t.Fatalf("unexpected stored settings: %+v err=%v", savedDS, err)
	}

	// Re-enable merge_qualities=1 + rebuild so the 3-member group is active, then test Move and Split.
	resp, _ = env.doUI(http.MethodPost, "/ui/dedup/settings", url.Values{
		"enabled":         {"1"},
		"merge_qualities": {"1"},
		"prefer_4k":       {"1"},
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /ui/dedup/settings restore = %d", resp.StatusCode)
	}

	groups, err := env.c.Store.DedupGroups(ctx)
	if err != nil || len(groups) != 1 || len(groups[0].Members) != 3 {
		t.Fatalf("DedupGroups = %+v err=%v", groups, err)
	}
	grp := groups[0]
	secondStream := grp.Members[1].StreamID

	resp, moveHTML := env.doUI(http.MethodPost, fmt.Sprintf("/ui/dedup/groups/%d/move", grp.ID), url.Values{
		"stream_id": {fmt.Sprintf("%d", secondStream)},
		"dir":       {"up"},
	}, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST move up = %d: %s", resp.StatusCode, moveHTML)
	}
	assertContainsAll(t, "move up", moveHTML, "Ordine sorgenti aggiornato", "ordine manuale")
	afterMove, _ := env.c.Store.GroupForStream(ctx, secondStream)
	if afterMove == nil || afterMove.PrimaryStreamID != secondStream {
		t.Fatalf("expected stream %d promoted to primary, got %+v", secondStream, afterMove)
	}

	// Split third member from UI.
	thirdStream := afterMove.Members[2].StreamID
	resp, splitHTML := env.doUI(http.MethodDelete, fmt.Sprintf("/ui/dedup/groups/%d/members/%d", grp.ID, thirdStream), nil, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE member UI = %d: %s", resp.StatusCode, splitHTML)
	}
	assertContainsAll(t, "split member", splitHTML, "2 sorgenti", "Sorgente separata")
}

func TestUIPlayerLinkAndMountedWatchHandler(t *testing.T) {
	env := newTestEnv(t)

	// Admin nav includes "Guarda" link with target="_blank" pointing to /watch.
	resp, html := env.doUI(http.MethodGet, "/", nil, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / = %d", resp.StatusCode)
	}
	assertContainsAll(t, "admin nav Guarda link", html,
		`href="/watch"`,
		`target="_blank"`,
		"Guarda",
	)

	// /watch and /api/client/v1/login are served on the admin listener using profile auth (no admin Basic auth needed).
	wResp, err := env.cl.Get(env.adminSrv.URL + "/watch")
	if err != nil {
		t.Fatalf("GET /watch on admin listener: %v", err)
	}
	wBody, _ := io.ReadAll(wResp.Body)
	_ = wResp.Body.Close()
	if wResp.StatusCode != http.StatusOK || !strings.Contains(string(wBody), "/watch/assets/app.js") {
		t.Fatalf("GET /watch on admin = %d len=%d", wResp.StatusCode, len(wBody))
	}

	loginResp, err := env.cl.Post(env.adminSrv.URL+"/api/client/v1/login", "application/json", strings.NewReader(`{"username":"salotto","password":"salotto-secret"}`))
	if err != nil {
		t.Fatalf("POST /api/client/v1/login on admin: %v", err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/client/v1/login on admin = %d, want 200", loginResp.StatusCode)
	}
}
