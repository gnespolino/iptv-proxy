package app_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/app"
	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/config"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

func TestDedupXtreamProfilesCrossListFailoverAndPrefer4K(t *testing.T) {
	var (
		failPrimaryFHD atomic.Bool
		opensFHD       atomic.Int32
		opens4K        atomic.Int32
		opensBackupM3U atomic.Int32
		stopStreams    = make(chan struct{})
	)
	t.Cleanup(func() { close(stopStreams) })

	serveTS := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		ts := fake.NewTS(2000)
		if _, err := w.Write(ts.Next(3 * time.Second)); err != nil {
			return
		}
		if fl != nil {
			fl.Flush()
		}
		tk := time.NewTicker(60 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-stopStreams:
				return
			case <-tk.C:
				if _, err := w.Write(ts.Next(60 * time.Millisecond)); err != nil {
					return
				}
				if fl != nil {
					fl.Flush()
				}
			}
		}
	}

	// List 1 (Xtream-like M3U server or plain M3U): hosts FHD, 4K, and distinct Rai 1 / Rai 2.
	var srvA *httptest.Server
	srvA = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/listA.m3u8":
			w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
			fmt.Fprintf(w, "#EXTM3U\n"+
				"#EXTINF:-1 group-title=\"Sport\",IT | Sky Sport F1 FHD\n%s/live/f1_fhd.ts\n"+
				"#EXTINF:-1 group-title=\"Sport\",Sky Sport F1 4K\n%s/live/f1_4k.ts\n"+
				"#EXTINF:-1 group-title=\"Nazionali\",Rai 1 HD\n%s/live/rai1.ts\n"+
				"#EXTINF:-1 group-title=\"Nazionali\",Rai 2 HD\n%s/live/rai2.ts\n",
				srvA.URL, srvA.URL, srvA.URL, srvA.URL,
			)
		case "/live/f1_fhd.ts":
			opensFHD.Add(1)
			if failPrimaryFHD.Load() {
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return
			}
			serveTS(w, r)
		case "/live/f1_4k.ts":
			opens4K.Add(1)
			serveTS(w, r)
		case "/live/rai1.ts", "/live/rai2.ts":
			serveTS(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srvA.Close)

	// List 2 (secondary M3U): hosts a backup copy of Sky Sport F1.
	var srvB *httptest.Server
	srvB = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/listB.m3u8":
			w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
			fmt.Fprintf(w, "#EXTM3U\n"+
				"#EXTINF:-1 group-title=\"Sport B\",Sky Sport F1 [Backup]\n%s/live/f1_bkp.ts\n",
				srvB.URL,
			)
		case "/live/f1_bkp.ts":
			opensBackupM3U.Add(1)
			serveTS(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srvB.Close)

	dir := t.TempDir()
	cfg := config.Config{
		DataDir:           dir,
		DBPath:            dir + "/iptv.db",
		VODCacheDir:       dir + "/vod",
		VODCacheMaxGB:     1,
		LiveDelay:         200 * time.Millisecond,
		LiveBuffer:        15 * time.Second,
		LiveLinger:        150 * time.Millisecond,
		SyncInterval:      time.Hour,
		EPGInterval:       time.Hour,
		BootstrapListURL:  srvA.URL + "/listA.m3u8",
		BootstrapProfiles: "Salotto:salotto:s1",
	}

	ctx := context.Background()
	c, err := app.Build(ctx, cfg, nil)
	if err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	listB, err := c.Store.CreateList(ctx, catalog.List{
		Name:        "B",
		Kind:        catalog.ListM3U,
		PlaylistURL: srvB.URL + "/listB.m3u8",
		MaxConns:    1,
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateList B: %v", err)
	}
	c.Arbiter.SetCapacity(listB, 1)

	if err := c.Sync.SyncNow(ctx, 1); err != nil {
		t.Fatalf("SyncNow 1: %v", err)
	}
	if err := c.Sync.SyncNow(ctx, listB); err != nil {
		t.Fatalf("SyncNow 2: %v", err)
	}

	// Profile "tutto" sees both lists; profile "solob" sees only list B.
	if _, err := c.Store.CreateProfile(ctx, catalog.Profile{
		Name: "Tutto", Username: "tutto", Password: "t1", ListIDs: []catalog.ListID{1, listB}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Store.CreateProfile(ctx, catalog.Profile{
		Name: "SoloB", Username: "solob", Password: "b1", ListIDs: []catalog.ListID{listB}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(c.StreamHandler())
	t.Cleanup(srv.Close)
	e := &env{t: t, base: srvA.URL, c: c, srv: srv, cl: &http.Client{Timeout: 20 * time.Second}, ctx: ctx}

	// 1. Default (enabled=false): "tutto" sees all 5 live streams (3 copies of F1 + Rai 1 + Rai 2).
	beforeAll := decode[[]item](t, e.api("tutto", "t1", "get_live_streams"))
	if len(beforeAll) != 5 {
		t.Fatalf("with dedup disabled, tutto streams = %d, want 5", len(beforeAll))
	}

	// 2. Enable dedup (merge_qualities=true, prefer_4k=false):
	//    - "tutto" sees 3 channels total: 1 Sky Sport F1 (the FHD primary) + Rai 1 + Rai 2!
	//    - "solob" (access only to list B) still sees its 1 Sky Sport F1 [Backup] channel!
	if err := c.Store.SetDedupSettings(ctx, catalog.DedupSettings{
		Enabled: true, MergeQualities: true, Prefer4K: false,
	}); err != nil {
		t.Fatal(err)
	}

	dedupAll := decode[[]item](t, e.api("tutto", "t1", "get_live_streams"))
	if len(dedupAll) != 3 {
		t.Fatalf("with dedup enabled, tutto streams = %d (%v), want 3", len(dedupAll), dedupAll)
	}
	var f1PrimaryID string
	for _, s := range dedupAll {
		if strings.Contains(s.s("name"), "Sky Sport F1") {
			f1PrimaryID = s.s("stream_id")
		}
	}
	if f1PrimaryID == "" {
		t.Fatalf("Sky Sport F1 missing from deduplicated list: %v", dedupAll)
	}

	m3uDedup := string(e.get("/get.php?username=tutto&password=t1&type=m3u_plus&output=ts"))
	if strings.Count(m3uDedup, "#EXTINF") != 3 {
		t.Fatalf("expected 3 #EXTINF entries in M3U (1 F1 + Rai 1 + Rai 2), got:\n%s", m3uDedup)
	}
	playlistDedup := string(e.get("/playlist/tutto/t1.m3u?kinds=live"))
	if strings.Count(playlistDedup, "#EXTINF") != 3 {
		t.Fatalf("expected 3 #EXTINF entries in /playlist, got:\n%s", playlistDedup)
	}

	soloBStreams := decode[[]item](t, e.api("solob", "b1", "get_live_streams"))
	if len(soloBStreams) != 1 || !strings.Contains(soloBStreams[0].s("name"), "Sky Sport F1") {
		t.Fatalf("secondary-list-only profile lost channel: %v", soloBStreams)
	}

	// 3. Turn dedup off again -> all 5 channels come back identical to before.
	if err := c.Store.SetDedupSettings(ctx, catalog.DedupSettings{
		Enabled: false, MergeQualities: true, Prefer4K: false,
	}); err != nil {
		t.Fatal(err)
	}
	restoredAll := decode[[]item](t, e.api("tutto", "t1", "get_live_streams"))
	if len(restoredAll) != 5 {
		t.Fatalf("after disabling dedup, tutto streams = %d, want 5", len(restoredAll))
	}

	// 4. Enable prefer_4k = true (with merge_qualities = true):
	//    - capable_4k=0 picks FHD;
	//    - capable_4k=1 picks 4K.
	if err := c.Store.SetDedupSettings(ctx, catalog.DedupSettings{
		Enabled: true, MergeQualities: true, Prefer4K: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.Dedup.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}

	// Primary stream ID must remain unchanged across prefer_4k change!
	after4K := decode[[]item](t, e.api("tutto", "t1", "get_live_streams"))
	var f1AfterID string
	for _, s := range after4K {
		if strings.Contains(s.s("name"), "Sky Sport F1") {
			f1AfterID = s.s("stream_id")
		}
	}
	if f1AfterID != f1PrimaryID {
		t.Fatalf("primary stream_id changed from %s to %s", f1PrimaryID, f1AfterID)
	}

	opensFHD.Store(0)
	opens4K.Store(0)
	resp, b := e.readSome("/live/tutto/t1/"+f1PrimaryID+".ts?capable_4k=0", 188*20, nil)
	if resp.StatusCode != http.StatusOK || len(b) < 188*20 {
		t.Fatalf("capable_4k=0 stream failed: status=%d len=%d", resp.StatusCode, len(b))
	}
	if opensFHD.Load() != 1 || opens4K.Load() != 0 {
		t.Fatalf("capable_4k=0 opened FHD=%d 4K=%d, want 1 and 0", opensFHD.Load(), opens4K.Load())
	}
	eventually(t, 3*time.Second, func() bool { return len(c.Live.Sessions()) == 0 }, "linger after capable_4k=0")

	resp, b = e.readSome("/live/tutto/t1/"+f1PrimaryID+".ts?capable_4k=1", 188*20, nil)
	if resp.StatusCode != http.StatusOK || len(b) < 188*20 {
		t.Fatalf("capable_4k=1 stream failed: status=%d len=%d", resp.StatusCode, len(b))
	}
	if opens4K.Load() != 1 {
		t.Fatalf("capable_4k=1 opened 4K=%d, want 1", opens4K.Load())
	}
	eventually(t, 3*time.Second, func() bool { return len(c.Live.Sessions()) == 0 }, "linger after capable_4k=1")

	// 5. Cross-list failover when primary FHD returns 502 (with prefer_4k=false, capable_4k=0 so 4K is last or using manual order [FHD, BackupM3U]):
	grp, err := c.Store.GroupForStream(ctx, mustID(t, f1PrimaryID))
	if err != nil || grp == nil {
		t.Fatalf("GroupForStream: %v", err)
	}
	var fhdID, bkpID, uhdID int64
	for _, m := range grp.Members {
		switch {
		case strings.Contains(m.StreamName, "FHD"):
			fhdID = m.StreamID
		case strings.Contains(m.StreamName, "Backup"):
			bkpID = m.StreamID
		case strings.Contains(m.StreamName, "4K"):
			uhdID = m.StreamID
		}
	}
	if err := c.Store.ReorderGroupMembers(ctx, grp.ID, []int64{fhdID, bkpID, uhdID}); err != nil {
		t.Fatalf("ReorderGroupMembers: %v", err)
	}

	failPrimaryFHD.Store(true)
	opensBackupM3U.Store(0)
	resp, b = e.readSome(fmt.Sprintf("/live/tutto/t1/%d.ts", fhdID), 188*30, nil)
	if resp.StatusCode != http.StatusOK || len(b) < 188*30 || b[0] != 0x47 {
		t.Fatalf("cross-list failover stream failed: status=%d len=%d", resp.StatusCode, len(b))
	}
	if opensBackupM3U.Load() != 1 {
		t.Fatalf("expected failover to open backup M3U once, got %d", opensBackupM3U.Load())
	}

	metricsSrv := httptest.NewServer(c.MetricsHandler())
	defer metricsSrv.Close()
	mResp, err := http.Get(metricsSrv.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	mBody, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	if !strings.Contains(string(mBody), "iptvp_live_failovers_total 1") {
		t.Fatalf("expected iptvp_live_failovers_total 1 in /metrics, got:\n%s", mBody)
	}
}

func mustID(t *testing.T, raw string) int64 {
	t.Helper()
	var v int64
	if _, err := fmt.Sscan(raw, &v); err != nil {
		t.Fatalf("parse id %q: %v", raw, err)
	}
	return v
}
