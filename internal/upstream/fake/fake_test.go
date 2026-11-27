package fake_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

func TestTSBitrateAndPCR(t *testing.T) {
	ts := fake.NewTS(3000)
	data := ts.Next(10 * time.Second)

	if len(data) == 0 || len(data)%188 != 0 {
		t.Fatalf("expected non-empty multiple of 188 bytes, got %d", len(data))
	}

	// 3000 kbps * 10 s = 3,750,000 bytes ±2%.
	const wantBytes = 3_750_000
	minBytes := int(float64(wantBytes) * 0.98)
	maxBytes := int(float64(wantBytes) * 1.02)
	if len(data) < minBytes || len(data) > maxBytes {
		t.Fatalf("got %d bytes, want %d ±2%% [%d, %d]", len(data), wantBytes, minBytes, maxBytes)
	}

	var (
		firstPCR, lastPCR time.Duration
		hasFirst          bool
		lastCC            = make(map[uint16]uint8)
		seenPID           = make(map[uint16]bool)
		maxPCRGap         time.Duration
		prevPCR           time.Duration
	)

	for off := 0; off < len(data); off += 188 {
		pkt := data[off : off+188]
		if pkt[0] != 0x47 {
			t.Fatalf("packet at offset %d missing sync byte 0x47: %#x", off, pkt[0])
		}
		pid := (uint16(pkt[1]&0x1F) << 8) | uint16(pkt[2])
		cc := pkt[3] & 0x0F
		if seenPID[pid] {
			wantCC := (lastCC[pid] + 1) & 0x0F
			if cc != wantCC {
				t.Fatalf("PID %#x continuity counter jumped from %d to %d at offset %d", pid, lastCC[pid], cc, off)
			}
		}
		seenPID[pid] = true
		lastCC[pid] = cc

		if pcr, ok := fake.PacketPCR(pkt); ok {
			if !hasFirst {
				firstPCR = pcr
				prevPCR = pcr
				hasFirst = true
			} else {
				if pcr < prevPCR {
					t.Fatalf("PCR went backwards: %v < %v", pcr, prevPCR)
				}
				if gap := pcr - prevPCR; gap > maxPCRGap {
					maxPCRGap = gap
				}
				prevPCR = pcr
			}
			lastPCR = pcr
		}
	}

	if !hasFirst {
		t.Fatal("no PCR packets found")
	}
	if !seenPID[0x0000] || !seenPID[0x1000] || !seenPID[0x0100] {
		t.Fatalf("expected PAT, PMT, and video PIDs; got %v", seenPID)
	}
	if maxPCRGap > 50*time.Millisecond {
		t.Fatalf("max PCR gap too large: %v", maxPCRGap)
	}

	diff := lastPCR - firstPCR
	if diff < 10*time.Second-50*time.Millisecond || diff > 10*time.Second+50*time.Millisecond {
		t.Fatalf("PCR span = %v, want 10s ±50ms", diff)
	}
	if ts.MediaTime() != lastPCR {
		t.Fatalf("MediaTime() = %v, want %v", ts.MediaTime(), lastPCR)
	}

	if _, ok := fake.PacketPCR([]byte{0x47, 0x00}); ok {
		t.Fatal("PacketPCR should return false for short slice")
	}
	if _, ok := fake.PacketPCR(make([]byte, 188)); ok {
		t.Fatal("PacketPCR should return false when sync byte is missing")
	}
}

func TestTSIncrementalChunks(t *testing.T) {
	ts := fake.NewTS(2000)
	var total int
	var prev time.Duration
	for range 25 {
		chunk := ts.Next(100 * time.Millisecond)
		if len(chunk)%188 != 0 {
			t.Fatalf("chunk size %d not aligned to 188", len(chunk))
		}
		total += len(chunk)
		for off := 0; off < len(chunk); off += 188 {
			if pcr, ok := fake.PacketPCR(chunk[off : off+188]); ok {
				if pcr < prev {
					t.Fatalf("PCR went backwards across chunks: %v < %v", pcr, prev)
				}
				prev = pcr
			}
		}
	}
	// 2000 kbps * 2.5s = 625,000 bytes ±2%.
	if total < 612_500 || total > 637_500 {
		t.Fatalf("incremental total = %d bytes, want ~625000", total)
	}
}

func TestDefaultCatalog(t *testing.T) {
	cat := fake.DefaultCatalog()
	if len(cat.LiveCategories) != 3 || len(cat.VODCategories) != 3 || len(cat.SeriesCategories) != 3 {
		t.Fatalf("expected 3 categories per type, got %d/%d/%d",
			len(cat.LiveCategories), len(cat.VODCategories), len(cat.SeriesCategories))
	}
	if len(cat.Live) != 20 {
		t.Fatalf("expected 20 live channels, got %d", len(cat.Live))
	}
	if len(cat.Movies) != 20 {
		t.Fatalf("expected 20 movies, got %d", len(cat.Movies))
	}
	if len(cat.Series) != 3 {
		t.Fatalf("expected 3 series, got %d", len(cat.Series))
	}
	for _, sr := range cat.Series {
		seasons := map[int]bool{}
		for _, ep := range sr.Episodes {
			seasons[ep.Season] = true
		}
		if len(seasons) != 2 {
			t.Fatalf("series %q has %d seasons, want 2", sr.Name, len(seasons))
		}
	}
	var hasSep, hasAccent bool
	for _, ch := range cat.Live {
		if ch.Name == "----Italia----" {
			hasSep = true
		}
		if strings.ContainsAny(ch.Name, "àèéìòùÀÈÉÌÒÙ") {
			hasAccent = true
		}
	}
	if !hasSep || !hasAccent {
		t.Fatalf("expected separator (%v) and accented names (%v)", hasSep, hasAccent)
	}
}

func TestLiveBurstMode(t *testing.T) {
	cat := fake.Catalog{
		LiveCategories: []fake.Category{{ID: "1", Name: "Test"}},
		Live: []fake.LiveChannel{
			{
				ID:          "1",
				CategoryID:  "1",
				Name:        "Bursty",
				BitrateKbps: 1000,
				Mode: fake.DeliveryMode{
					Burst:        5 * time.Second,
					InitialBurst: 200 * time.Millisecond,
				},
			},
		},
	}
	srv := fake.New(cat, fake.Options{
		Username: "u",
		Password: "p",
		MaxConns: 1,
	})
	defer srv.Close()
	base := srv.Start()

	resp, err := http.Get(base + "/live/u/p/1.ts")
	if err != nil {
		t.Fatalf("GET live: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// Drain initial burst (200ms @ 1000 kbps = 25,000 bytes -> ~133 packets).
	buf := make([]byte, 64*1024)
	var initialRead int
	deadline := time.Now().Add(2 * time.Second)
	for initialRead < 20_000 && time.Now().Before(deadline) {
		n, err := resp.Body.Read(buf)
		if err != nil {
			t.Fatalf("initial read failed: %v", err)
		}
		initialRead += n
	}
	if initialRead < 20_000 {
		t.Fatalf("expected initial burst >= 20KB, got %d", initialRead)
	}

	// Wait for the next burst (~5s) and verify no bytes arrive early.
	type readResult struct {
		n   int
		at  time.Time
		err error
	}
	ch := make(chan readResult, 1)
	startWait := time.Now()
	go func() {
		b := make([]byte, 64*1024)
		n, err := resp.Body.Read(b)
		ch <- readResult{n: n, at: time.Now(), err: err}
	}()

	select {
	case res := <-ch:
		elapsed := res.at.Sub(startWait)
		if res.err != nil {
			t.Fatalf("read error waiting for burst: %v", res.err)
		}
		if elapsed < 4300*time.Millisecond || elapsed > 6200*time.Millisecond {
			t.Fatalf("burst arrived after %v, want ~5s", elapsed)
		}
		if res.n == 0 {
			t.Fatal("expected non-zero burst bytes")
		}
	case <-time.After(7 * time.Second):
		t.Fatal("timed out waiting for 5s burst")
	}
}

func TestLiveDropAfterAndSetLiveMode(t *testing.T) {
	cat := fake.Catalog{
		LiveCategories: []fake.Category{{ID: "1", Name: "Test"}},
		Live: []fake.LiveChannel{
			{
				ID:          "1",
				CategoryID:  "1",
				Name:        "Dropping",
				BitrateKbps: 1000,
				Mode: fake.DeliveryMode{
					InitialBurst: 100 * time.Millisecond,
					DropAfter:    300 * time.Millisecond,
				},
			},
		},
	}
	srv := fake.New(cat, fake.Options{Username: "u", Password: "p", MaxConns: 1})
	defer srv.Close()
	base := srv.Start()

	start := time.Now()
	resp, err := http.Get(base + "/live/u/p/1.ts")
	if err != nil {
		t.Fatalf("GET live: %v", err)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	elapsed := time.Since(start)
	if len(data) == 0 || len(data)%188 != 0 {
		t.Fatalf("expected valid TS bytes, got %d", len(data))
	}
	if elapsed < 200*time.Millisecond || elapsed > 1500*time.Millisecond {
		t.Fatalf("stream dropped after %v, want ~300ms", elapsed)
	}

	// Change mode at runtime to stop dropping and verify it stays open past 500ms.
	srv.SetLiveMode("1", fake.DeliveryMode{InitialBurst: 100 * time.Millisecond, DropAfter: 0})
	resp2, err := http.Get(base + "/live/u/p/1.ts")
	if err != nil {
		t.Fatalf("GET live 2: %v", err)
	}
	defer resp2.Body.Close()
	buf := make([]byte, 4096)
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		n, err := resp2.Body.Read(buf)
		if err != nil {
			t.Fatalf("expected stream to stay open after SetLiveMode, got err=%v n=%d", err, n)
		}
	}
}

func TestMaxConnsStealAndReject(t *testing.T) {
	cat := fake.DefaultCatalog()

	t.Run("steal by default", func(t *testing.T) {
		srv := fake.New(cat, fake.Options{
			Username: "u",
			Password: "p",
			MaxConns: 1,
		})
		defer srv.Close()
		base := srv.Start()

		resp1, err := http.Get(base + "/live/u/p/101.ts")
		if err != nil {
			t.Fatalf("open stream 1: %v", err)
		}
		defer resp1.Body.Close()

		firstPkt := make([]byte, 188)
		if _, err := io.ReadFull(resp1.Body, firstPkt); err != nil {
			t.Fatalf("read first packet: %v", err)
		}
		if srv.ActiveConns() != 1 {
			t.Fatalf("ActiveConns = %d, want 1", srv.ActiveConns())
		}

		accResp, err := http.Get(base + "/player_api.php?username=u&password=p")
		if err != nil {
			t.Fatalf("GET player_api while active: %v", err)
		}
		var acc struct {
			UserInfo struct {
				ActiveCons string `json:"active_cons"`
			} `json:"user_info"`
		}
		if err := json.NewDecoder(accResp.Body).Decode(&acc); err != nil {
			t.Fatalf("decode active_cons: %v", err)
		}
		accResp.Body.Close()
		if acc.UserInfo.ActiveCons != "1" {
			t.Fatalf("player_api active_cons = %q, want \"1\"", acc.UserInfo.ActiveCons)
		}

		// Open second stream: must close the first with EOF within 1s.
		eofCh := make(chan error, 1)
		go func() {
			_, err := io.Copy(io.Discard, resp1.Body)
			eofCh <- err
		}()

		resp2, err := http.Get(base + "/live/u/p/102.ts")
		if err != nil {
			t.Fatalf("open stream 2: %v", err)
		}
		defer resp2.Body.Close()
		if resp2.StatusCode != http.StatusOK {
			t.Fatalf("stream 2 status = %d, want 200", resp2.StatusCode)
		}

		select {
		case err := <-eofCh:
			if err != nil {
				t.Fatalf("stream 1 expected clean EOF, got %v", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("stream 1 did not close within 1s after steal")
		}

		if srv.ActiveConns() != 1 {
			t.Fatalf("ActiveConns = %d, want 1", srv.ActiveConns())
		}
	})

	t.Run("RejectNew", func(t *testing.T) {
		srv := fake.New(cat, fake.Options{
			Username:  "u",
			Password:  "p",
			MaxConns:  1,
			RejectNew: true,
		})
		defer srv.Close()
		base := srv.Start()

		resp1, err := http.Get(base + "/live/u/p/101.ts")
		if err != nil {
			t.Fatalf("open stream 1: %v", err)
		}
		defer resp1.Body.Close()

		firstPkt := make([]byte, 188)
		if _, err := io.ReadFull(resp1.Body, firstPkt); err != nil {
			t.Fatalf("read first packet: %v", err)
		}

		resp2, err := http.Get(base + "/live/u/p/102.ts")
		if err != nil {
			t.Fatalf("open stream 2: %v", err)
		}
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusForbidden {
			t.Fatalf("stream 2 status = %d, want 403", resp2.StatusCode)
		}
	})
}

func TestRedirectAndExpiredToken(t *testing.T) {
	srv := fake.New(fake.DefaultCatalog(), fake.Options{
		Username: "u",
		Password: "p",
		TokenTTL: 50 * time.Millisecond,
	})
	defer srv.Close()
	base := srv.Start()

	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	for _, path := range []string{"/u/p/101", "/live/u/p/101.ts"} {
		resp, err := noRedirect.Get(base + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("GET %s status = %d, want 302", path, resp.StatusCode)
		}
		loc := resp.Header.Get("Location")
		if !strings.HasPrefix(loc, "/edge/live/play/") {
			t.Fatalf("Location = %q, want prefix /edge/live/play/", loc)
		}

		time.Sleep(80 * time.Millisecond)
		edgeResp, err := noRedirect.Get(base + loc)
		if err != nil {
			t.Fatalf("GET expired edge %s: %v", loc, err)
		}
		edgeResp.Body.Close()
		if edgeResp.StatusCode != http.StatusForbidden {
			t.Fatalf("expired token status = %d, want 403", edgeResp.StatusCode)
		}
	}
}

func TestVODAndSeriesRangeAndRate(t *testing.T) {
	cat := fake.Catalog{
		VODCategories:    []fake.Category{{ID: "1", Name: "Movies"}},
		SeriesCategories: []fake.Category{{ID: "2", Name: "Series"}},
		Movies:           []fake.Movie{{ID: "201", CategoryID: "1", Name: "Film", Ext: "mp4", Size: 4096}},
		Series: []fake.Series{{
			ID: "301", CategoryID: "2", Name: "Show",
			Episodes: []fake.Episode{{ID: "1001", Season: 1, Number: 1, Title: "Ep1", Ext: "mkv", Size: 2048}},
		}},
	}
	srv := fake.New(cat, fake.Options{Username: "u", Password: "p", MaxConns: 2})
	defer srv.Close()
	base := srv.Start()

	// Full movie download.
	fullResp, err := http.Get(base + "/movie/u/p/201.mp4")
	if err != nil {
		t.Fatalf("GET movie: %v", err)
	}
	fullBody, err := io.ReadAll(fullResp.Body)
	fullResp.Body.Close()
	if err != nil {
		t.Fatalf("read full movie: %v", err)
	}
	if fullResp.StatusCode != http.StatusOK || len(fullBody) != 4096 {
		t.Fatalf("status=%d len=%d, want 200 and 4096", fullResp.StatusCode, len(fullBody))
	}
	if fullResp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", fullResp.Header.Get("Accept-Ranges"))
	}

	// Range request bytes=100-199.
	req, _ := http.NewRequest(http.MethodGet, base+"/movie/u/p/201.mp4", nil)
	req.Header.Set("Range", "bytes=100-199")
	rangeResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET range movie: %v", err)
	}
	rangeBody, err := io.ReadAll(rangeResp.Body)
	rangeResp.Body.Close()
	if err != nil {
		t.Fatalf("read range movie: %v", err)
	}
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status = %d, want 206", rangeResp.StatusCode)
	}
	if got := rangeResp.Header.Get("Content-Range"); got != "bytes 100-199/4096" {
		t.Fatalf("Content-Range = %q, want bytes 100-199/4096", got)
	}
	if len(rangeBody) != 100 {
		t.Fatalf("range len = %d, want 100", len(rangeBody))
	}
	if !bytes.Equal(rangeBody, fullBody[100:200]) {
		t.Fatal("range bytes do not match full movie slice [100:200]")
	}

	// Series episode range request.
	epReq, _ := http.NewRequest(http.MethodGet, base+"/series/u/p/1001.mkv", nil)
	epReq.Header.Set("Range", "bytes=0-49")
	epResp, err := http.DefaultClient.Do(epReq)
	if err != nil {
		t.Fatalf("GET series episode: %v", err)
	}
	epBody, err := io.ReadAll(epResp.Body)
	epResp.Body.Close()
	if err != nil {
		t.Fatalf("read series episode: %v", err)
	}
	if epResp.StatusCode != http.StatusPartialContent || len(epBody) != 50 {
		t.Fatalf("series status=%d len=%d, want 206 and 50", epResp.StatusCode, len(epBody))
	}
	if !bytes.Equal(epBody, fullBody[:50]) {
		t.Fatal("deterministic offset bytes mismatch")
	}
}

func TestVODRateLimit(t *testing.T) {
	cat := fake.Catalog{
		VODCategories: []fake.Category{{ID: "1", Name: "Movies"}},
		Movies:        []fake.Movie{{ID: "201", CategoryID: "1", Name: "Film", Ext: "mp4", Size: 20_000}},
	}
	srv := fake.New(cat, fake.Options{
		Username: "u",
		Password: "p",
		VODRate:  40_000, // 20 KB @ 40 KB/s ≈ 500 ms
	})
	defer srv.Close()
	base := srv.Start()

	start := time.Now()
	resp, err := http.Get(base + "/movie/u/p/201.mp4")
	if err != nil {
		t.Fatalf("GET movie: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	elapsed := time.Since(start)
	if len(body) != 20_000 {
		t.Fatalf("len = %d, want 20000", len(body))
	}
	if elapsed < 350*time.Millisecond {
		t.Fatalf("rate-limited VOD finished too fast: %v", elapsed)
	}
}

func TestPlayerAPIAuthM3UAndCounters(t *testing.T) {
	srv := fake.New(fake.DefaultCatalog(), fake.Options{
		Username: "u",
		Password: "p",
		MaxConns: 2,
	})
	defer srv.Close()
	base := srv.Start()

	// Wrong credentials on player_api.php -> auth: 0.
	resp, err := http.Get(base + "/player_api.php?username=u&password=wrong")
	if err != nil {
		t.Fatalf("GET player_api wrong creds: %v", err)
	}
	var badAuth struct {
		UserInfo struct {
			Auth int `json:"auth"`
		} `json:"user_info"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&badAuth); err != nil {
		t.Fatalf("decode badAuth: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || badAuth.UserInfo.Auth != 0 {
		t.Fatalf("status=%d auth=%d, want 200 and auth=0", resp.StatusCode, badAuth.UserInfo.Auth)
	}

	// Wrong credentials on stream -> 401.
	badStream, err := http.Get(base + "/live/u/wrong/101.ts")
	if err != nil {
		t.Fatalf("GET stream wrong creds: %v", err)
	}
	badStream.Body.Close()
	if badStream.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong stream creds status = %d, want 401", badStream.StatusCode)
	}

	// Valid account info.
	accResp, err := http.Get(base + "/player_api.php?username=u&password=p")
	if err != nil {
		t.Fatalf("GET account info: %v", err)
	}
	var acc struct {
		UserInfo struct {
			Auth           int    `json:"auth"`
			ActiveCons     string `json:"active_cons"`
			MaxConnections string `json:"max_connections"`
		} `json:"user_info"`
		ServerInfo struct {
			Timezone string `json:"timezone"`
		} `json:"server_info"`
	}
	if err := json.NewDecoder(accResp.Body).Decode(&acc); err != nil {
		t.Fatalf("decode acc: %v", err)
	}
	accResp.Body.Close()
	if acc.UserInfo.Auth != 1 || acc.UserInfo.ActiveCons != "0" || acc.UserInfo.MaxConnections != "2" {
		t.Fatalf("unexpected user_info: %+v", acc.UserInfo)
	}
	if acc.ServerInfo.Timezone != "Europe/Rome" {
		t.Fatalf("timezone = %q, want Europe/Rome", acc.ServerInfo.Timezone)
	}

	// Check list actions.
	checkArrayLen := func(action string, want int) {
		t.Helper()
		r, err := http.Get(fmt.Sprintf("%s/player_api.php?username=u&password=p&action=%s", base, action))
		if err != nil {
			t.Fatalf("action %s: %v", action, err)
		}
		defer r.Body.Close()
		var items []json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&items); err != nil {
			t.Fatalf("decode %s: %v", action, err)
		}
		if len(items) != want {
			t.Fatalf("action %s len = %d, want %d", action, len(items), want)
		}
	}
	checkArrayLen("get_live_categories", 3)
	checkArrayLen("get_live_streams", 20)
	checkArrayLen("get_vod_categories", 3)
	checkArrayLen("get_vod_streams", 20)
	checkArrayLen("get_series_categories", 3)
	checkArrayLen("get_series", 3)

	// Series info + VOD info + short EPG.
	srResp, err := http.Get(base + "/player_api.php?username=u&password=p&action=get_series_info&series_id=301")
	if err != nil {
		t.Fatalf("get_series_info: %v", err)
	}
	var srInfo struct {
		Seasons  []any                       `json:"seasons"`
		Episodes map[string][]map[string]any `json:"episodes"`
	}
	if err := json.NewDecoder(srResp.Body).Decode(&srInfo); err != nil {
		t.Fatalf("decode series_info: %v", err)
	}
	srResp.Body.Close()
	if len(srInfo.Seasons) != 2 || len(srInfo.Episodes["1"]) != 2 || len(srInfo.Episodes["2"]) != 2 {
		t.Fatalf("unexpected series_info: %+v", srInfo)
	}

	vodResp, err := http.Get(base + "/player_api.php?username=u&password=p&action=get_vod_info&vod_id=201")
	if err != nil {
		t.Fatalf("get_vod_info: %v", err)
	}
	var vodInfo struct {
		MovieData struct {
			Name string `json:"name"`
		} `json:"movie_data"`
	}
	if err := json.NewDecoder(vodResp.Body).Decode(&vodInfo); err != nil {
		t.Fatalf("decode vod_info: %v", err)
	}
	vodResp.Body.Close()
	if vodInfo.MovieData.Name != "La Vita è Bella" {
		t.Fatalf("vod_info name = %q", vodInfo.MovieData.Name)
	}

	epgResp, err := http.Get(base + "/player_api.php?username=u&password=p&action=get_short_epg&stream_id=101&limit=2")
	if err != nil {
		t.Fatalf("get_short_epg: %v", err)
	}
	var shortEPG struct {
		Listings []struct {
			Title string `json:"title"`
		} `json:"epg_listings"`
	}
	if err := json.NewDecoder(epgResp.Body).Decode(&shortEPG); err != nil {
		t.Fatalf("decode short_epg: %v", err)
	}
	epgResp.Body.Close()
	if len(shortEPG.Listings) != 2 {
		t.Fatalf("short_epg len = %d, want 2", len(shortEPG.Listings))
	}
	decodedTitle, err := base64.StdEncoding.DecodeString(shortEPG.Listings[0].Title)
	if err != nil || !strings.Contains(string(decodedTitle), "Rai 1 HD") {
		t.Fatalf("unexpected decoded EPG title: %q (err=%v)", decodedTitle, err)
	}

	// get.php M3U.
	m3uResp, err := http.Get(base + "/get.php?username=u&password=p&type=m3u_plus&output=ts")
	if err != nil {
		t.Fatalf("get.php: %v", err)
	}
	m3uBody, _ := io.ReadAll(m3uResp.Body)
	m3uResp.Body.Close()
	m3uStr := string(m3uBody)
	if !strings.HasPrefix(m3uStr, "#EXTM3U") ||
		!strings.Contains(m3uStr, "/live/u/p/101.ts") ||
		!strings.Contains(m3uStr, "/movie/u/p/201.mp4") ||
		!strings.Contains(m3uStr, "/series/u/p/1001.mp4") ||
		!strings.Contains(m3uStr, "http://external.example.invalid/separator.mp4") {
		t.Fatalf("unexpected M3U content:\n%s", m3uStr)
	}

	// Counters.
	if srv.Requests("/player_api.php") != 11 {
		t.Fatalf("Requests(/player_api.php) = %d, want 11", srv.Requests("/player_api.php"))
	}
	if srv.Requests("/get.php") != 1 {
		t.Fatalf("Requests(/get.php) = %d, want 1", srv.Requests("/get.php"))
	}
	if srv.BytesSent() <= 0 {
		t.Fatalf("BytesSent() = %d, want > 0", srv.BytesSent())
	}
}

func TestXMLTVAndRateLimit(t *testing.T) {
	srv := fake.New(fake.DefaultCatalog(), fake.Options{
		Username:            "u",
		Password:            "p",
		XMLTVRateLimitEvery: 2,
	})
	defer srv.Close()
	base := srv.Start()

	wantCodes := []int{http.StatusOK, 461, http.StatusOK, 461}
	for i, want := range wantCodes {
		resp, err := http.Get(base + "/xmltv.php?username=u&password=p")
		if err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("attempt %d status = %d, want %d", i, resp.StatusCode, want)
		}
		if want == http.StatusOK {
			var tv struct {
				Channels   []any `xml:"channel"`
				Programmes []any `xml:"programme"`
			}
			if err := xml.Unmarshal(body, &tv); err != nil {
				t.Fatalf("attempt %d invalid XML: %v", i, err)
			}
			// 19 channels have EPGChannelID (all except the separator), 24 programmes each.
			if len(tv.Channels) != 19 || len(tv.Programmes) != 19*24 {
				t.Fatalf("unexpected XMLTV counts: channels=%d programmes=%d", len(tv.Channels), len(tv.Programmes))
			}
		}
	}

	if got := srv.Requests("/xmltv.php"); got != 4 {
		t.Fatalf("Requests(/xmltv.php) = %d, want 4", got)
	}
	// Verify active_cons string conversion didn't break anything when 0.
	if strconv.Itoa(srv.ActiveConns()) != "0" {
		t.Fatalf("ActiveConns = %d, want 0", srv.ActiveConns())
	}

	// Custom XMLTV override is served verbatim.
	customXML := []byte(`<?xml version="1.0"?><tv><channel id="c1"><display-name>C1</display-name></channel></tv>`)
	cat := fake.DefaultCatalog()
	cat.XMLTV = customXML
	customSrv := fake.New(cat, fake.Options{Username: "u", Password: "p"})
	defer customSrv.Close()
	customBase := customSrv.Start()
	r, err := http.Get(customBase + "/xmltv.php?username=u&password=p")
	if err != nil {
		t.Fatalf("GET custom xmltv: %v", err)
	}
	got, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !bytes.Equal(got, customXML) {
		t.Fatalf("custom XMLTV mismatch: got %q", got)
	}
}
