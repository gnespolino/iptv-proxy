package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/app"
	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/config"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

// The web player API applies channel deduplication like the Xtream API, passes capable_4k to the live
// engine, and any copy of a deduplicated channel is opened as the group's primary (one shared session).
func TestDedupAppliesToPlayerAndCopiesShareOneSession(t *testing.T) {
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	serveTS := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		ts := fake.NewTS(1500)
		_, _ = w.Write(ts.Next(3 * time.Second))
		fl, _ := w.(http.Flusher)
		for {
			select {
			case <-stop:
				return
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
				if _, err := w.Write(ts.Next(100 * time.Millisecond)); err != nil {
					return
				}
				if fl != nil {
					fl.Flush()
				}
			}
		}
	}
	playlist := func(srv **httptest.Server, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ".m3u8") {
				fmt.Fprintf(w, body, (*srv).URL, (*srv).URL)
				return
			}
			serveTS(w, r)
		}
	}
	var srvA, srvB *httptest.Server
	srvA = httptest.NewServer(playlist(&srvA, "#EXTM3U\n"+
		"#EXTINF:-1 group-title=\"Sport\",Sky Sport F1 FHD\n%s/live/f1.ts\n"+
		"#EXTINF:-1 group-title=\"Nazionali\",Rai 1 HD\n%s/live/rai1.ts\n"))
	t.Cleanup(srvA.Close)
	srvB = httptest.NewServer(playlist(&srvB, "#EXTM3U\n"+
		"#EXTINF:-1 group-title=\"Sport B\",Sky Sport F1 [Backup]\n%s/live/f1b.ts\n"+
		"#EXTINF:-1 group-title=\"Sport B\",Eurosport 1\n%s/live/eu1.ts\n"))
	t.Cleanup(srvB.Close)

	dir := t.TempDir()
	cfg := config.Config{
		DataDir: dir, DBPath: dir + "/iptv.db", VODCacheDir: dir + "/vod", VODCacheMaxGB: 1,
		LiveDelay: 200 * time.Millisecond, LiveBuffer: 15 * time.Second, LiveLinger: 2 * time.Second,
		SyncInterval: time.Hour, EPGInterval: time.Hour,
		BootstrapListURL: srvA.URL + "/a.m3u8", BootstrapProfiles: "Tutto:tutto:t1",
	}
	ctx := context.Background()
	c, err := app.Build(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	listB, err := c.Store.CreateList(ctx, catalog.List{Name: "B", Kind: catalog.ListM3U, PlaylistURL: srvB.URL + "/b.m3u8", MaxConns: 1, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	c.Arbiter.SetCapacity(listB, 1)
	prof, err := c.Store.ProfileByCredentials(ctx, "tutto", "t1")
	if err != nil {
		t.Fatal(err)
	}
	prof.ListIDs = []catalog.ListID{1, listB}
	if err := c.Store.UpdateProfile(ctx, prof); err != nil {
		t.Fatal(err)
	}
	for _, id := range []catalog.ListID{1, listB} {
		if err := c.Sync.SyncNow(ctx, id); err != nil {
			t.Fatalf("sync %d: %v", id, err)
		}
	}
	if err := c.Store.SetDedupSettings(ctx, catalog.DedupSettings{Enabled: true, MergeQualities: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Dedup.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(c.StreamHandler())
	t.Cleanup(srv.Close)
	e := &env{t: t, base: srvA.URL, c: c, srv: srv, cl: &http.Client{Timeout: 20 * time.Second}, ctx: ctx}

	// Xtream API and web player API agree: 4 sources, 3 channels (F1 merged).
	xt := decode[[]item](t, e.api("tutto", "t1", "get_live_streams"))
	if len(xt) != 3 {
		t.Fatalf("xtream live channels = %d, want 3", len(xt))
	}
	resp, err := e.cl.Post(srv.URL+"/api/client/v1/login", "application/json", strings.NewReader(`{"username":"tutto","password":"t1"}`))
	if err != nil {
		t.Fatal(err)
	}
	var login struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&login)
	resp.Body.Close()
	authGet := func(path string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+login.Token)
		return e.cl.Do(req)
	}
	resp, err = authGet("/api/client/v1/streams?kind=live")
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Total int `json:"total"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&page)
	resp.Body.Close()
	if page.Total != 3 {
		t.Fatalf("player live channels = %d, want 3 (deduplicated like the Xtream API)", page.Total)
	}

	// Opening the backup copy of F1 joins the session of the group's primary.
	all, _ := c.Store.Streams(ctx, storeLiveFilter(1, listB))
	var backup int64
	for _, s := range all {
		if strings.Contains(s.Name, "Backup") {
			backup = s.ID
		}
	}
	g, err := c.Store.GroupForStream(ctx, backup)
	if err != nil || g == nil || g.PrimaryStreamID == backup {
		t.Fatalf("backup copy %d not grouped behind another primary: %+v %v", backup, g, err)
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, _ := http.NewRequestWithContext(rctx, http.MethodGet, fmt.Sprintf("%s/live/tutto/t1/%d.ts", srv.URL, backup), nil)
	lresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, lresp.Body); lresp.Body.Close() }()
	eventually(t, 5*time.Second, func() bool {
		s := c.Live.Sessions()
		return len(s) == 1 && s[0].StreamID == g.PrimaryStreamID
	}, "the backup copy did not open the group's primary session")
	cancel()
	eventually(t, 10*time.Second, func() bool { return len(c.Live.Sessions()) == 0 }, "session did not close")

	// capable_4k from the web player reaches the live engine.
	var rai int64
	for _, s := range all {
		if strings.HasPrefix(s.Name, "Rai 1") {
			rai = s.ID
		}
	}
	pctx, pcancel := context.WithCancel(ctx)
	defer pcancel()
	preq, _ := http.NewRequestWithContext(pctx, http.MethodGet, fmt.Sprintf("%s/api/client/v1/stream/live/%d?capable_4k=0", srv.URL, rai), nil)
	preq.Header.Set("Authorization", "Bearer "+login.Token)
	presp, err := http.DefaultClient.Do(preq)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, presp.Body); presp.Body.Close() }()
	eventually(t, 5*time.Second, func() bool {
		for _, s := range c.Live.Sessions() {
			for _, sub := range s.Subscribers {
				if sub.Capable4K != nil && !*sub.Capable4K {
					return true
				}
			}
		}
		return false
	}, "capable_4k=0 from the web player did not reach live.ClientInfo")
}

func storeLiveFilter(ids ...catalog.ListID) store.StreamFilter {
	return store.StreamFilter{ListIDs: ids, Kind: catalog.KindLive}
}
