package upstream_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

const (
	testUser = "testuser"
	testPass = "SuperSecretPass99!"
)

func newTestFake(t *testing.T, opt fake.Options) (*fake.Server, catalog.List) {
	t.Helper()
	if opt.Username == "" {
		opt.Username = testUser
	}
	if opt.Password == "" {
		opt.Password = testPass
	}
	srv := fake.New(fake.DefaultCatalog(), opt)
	t.Cleanup(srv.Close)
	base := srv.Start()
	return srv, catalog.List{
		ID:       1,
		Name:     "A",
		BaseURL:  base,
		Username: opt.Username,
		Password: opt.Password,
		Enabled:  true,
	}
}

func TestAccountInfo(t *testing.T) {
	_, list := newTestFake(t, fake.Options{MaxConns: 2})
	c := upstream.New(list, upstream.Options{})

	info, err := c.AccountInfo(context.Background())
	if err != nil {
		t.Fatalf("AccountInfo: %v", err)
	}
	if info.Status != "Active" {
		t.Fatalf("Status = %q, want Active", info.Status)
	}
	if info.MaxConnections != 2 {
		t.Fatalf("MaxConnections = %d, want 2", info.MaxConnections)
	}
	if info.ActiveConns != 0 {
		t.Fatalf("ActiveConns = %d, want 0", info.ActiveConns)
	}
	if info.IsTrial {
		t.Fatal("IsTrial = true, want false")
	}
	if info.ServerTimezone != "Europe/Rome" {
		t.Fatalf("ServerTimezone = %q, want Europe/Rome", info.ServerTimezone)
	}
	if info.ExpiresAt.Unix() != 1810114640 {
		t.Fatalf("ExpiresAt = %v (unix %d), want 1810114640", info.ExpiresAt, info.ExpiresAt.Unix())
	}
	if len(info.OutputFormats) != 2 || info.OutputFormats[0] != "m3u8" || info.OutputFormats[1] != "ts" {
		t.Fatalf("OutputFormats = %v, want [m3u8 ts]", info.OutputFormats)
	}
	if !json.Valid(info.Raw) {
		t.Fatalf("Raw is not valid JSON: %s", info.Raw)
	}

	// Wrong credentials -> ErrAuth.
	badList := list
	badList.Password = "WrongPass123"
	badClient := upstream.New(badList, upstream.Options{})
	_, err = badClient.AccountInfo(context.Background())
	if !errors.Is(err, upstream.ErrAuth) {
		t.Fatalf("expected ErrAuth, got %v", err)
	}
	if strings.Contains(err.Error(), badList.Password) {
		t.Fatalf("error leaked password: %v", err)
	}
}

func TestSnapshotDefaultCatalog(t *testing.T) {
	srv, list := newTestFake(t, fake.Options{})
	c := upstream.New(list, upstream.Options{})

	snap, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	// 6 API calls total: 3 category endpoints + live + vod + series.
	if got := srv.Requests("/player_api.php"); got != 6 {
		t.Fatalf("player_api.php calls = %d, want 6", got)
	}

	catCounts := map[catalog.Kind]int{}
	catIDs := map[catalog.Kind]map[string]bool{
		catalog.KindLive:   {},
		catalog.KindMovie:  {},
		catalog.KindSeries: {},
	}
	for _, cat := range snap.Categories {
		catCounts[cat.Kind]++
		catIDs[cat.Kind][cat.UpstreamID] = true
	}
	if catCounts[catalog.KindLive] != 3 || catCounts[catalog.KindMovie] != 3 || catCounts[catalog.KindSeries] != 3 {
		t.Fatalf("category counts = %v, want 3/3/3", catCounts)
	}

	var liveCount, movieCount int
	for _, st := range snap.Streams {
		if !json.Valid(st.Extra) {
			t.Fatalf("stream %s has invalid Extra JSON: %s", st.UpstreamID, st.Extra)
		}
		if !catIDs[st.Kind][st.CategoryUpstreamID] {
			t.Fatalf("stream %s (%s) has unknown CategoryUpstreamID %q", st.UpstreamID, st.Kind, st.CategoryUpstreamID)
		}
		switch st.Kind {
		case catalog.KindLive:
			liveCount++
			if st.ContainerExt != "ts" {
				t.Fatalf("live %s ContainerExt = %q, want ts", st.UpstreamID, st.ContainerExt)
			}
		case catalog.KindMovie:
			movieCount++
			if st.ContainerExt == "" {
				t.Fatalf("movie %s missing ContainerExt", st.UpstreamID)
			}
		default:
			t.Fatalf("unexpected stream kind %q", st.Kind)
		}
		if st.AddedAt.Unix() != 1747042643 {
			t.Fatalf("stream %s AddedAt = %v, want unix 1747042643", st.UpstreamID, st.AddedAt)
		}
	}
	if liveCount != 20 || movieCount != 20 {
		t.Fatalf("streams = %d live / %d movie, want 20/20", liveCount, movieCount)
	}

	if len(snap.Series) != 3 {
		t.Fatalf("series count = %d, want 3", len(snap.Series))
	}
	for _, sr := range snap.Series {
		if !json.Valid(sr.Extra) {
			t.Fatalf("series %s has invalid Extra JSON", sr.UpstreamID)
		}
		if !catIDs[catalog.KindSeries][sr.CategoryUpstreamID] {
			t.Fatalf("series %s has unknown CategoryUpstreamID %q", sr.UpstreamID, sr.CategoryUpstreamID)
		}
	}
}

func TestTolerantJSONDecoding(t *testing.T) {
	mux := http.NewServeMux()
	var maxConnPayload string
	mux.HandleFunc("GET /player_api.php", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		action := r.URL.Query().Get("action")
		switch action {
		case "":
			fmt.Fprintf(w, `{
				"user_info": {
					"auth": "1",
					"status": "Active",
					"exp_date": null,
					"is_trial": 1,
					"active_cons": 2,
					"max_connections": %s
				},
				"server_info": {}
			}`, maxConnPayload)
		case "get_live_categories":
			_, _ = w.Write([]byte(`[{"category_id": 10, "category_name": "Numeric Cat"}]`))
		case "get_live_streams":
			_, _ = w.Write([]byte(`[
				{"stream_id": "500", "name": "Null Cat Channel", "category_id": null, "added": "1700000000"},
				{"stream_id": 501, "name": "Missing Fields Channel", "category_id": 10}
			]`))
		case "get_vod_categories", "get_vod_streams", "get_series_categories":
			_, _ = w.Write([]byte(`null`))
		case "get_series":
			_, _ = w.Write([]byte(`[{"series_id": "900", "name": "Sparse Series", "category_id": null}]`))
		}
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	c := upstream.New(catalog.List{
		BaseURL:  ts.URL,
		Username: testUser,
		Password: testPass,
	}, upstream.Options{})

	// Test both string "1" and numeric 1 for max_connections.
	for _, rawVal := range []string{`"1"`, `1`} {
		maxConnPayload = rawVal
		info, err := c.AccountInfo(context.Background())
		if err != nil {
			t.Fatalf("AccountInfo(max_connections=%s): %v", rawVal, err)
		}
		if info.MaxConnections != 1 {
			t.Fatalf("max_connections=%s -> got %d, want 1", rawVal, info.MaxConnections)
		}
		if !info.IsTrial || info.ActiveConns != 2 {
			t.Fatalf("unexpected parsed fields: IsTrial=%v ActiveConns=%d", info.IsTrial, info.ActiveConns)
		}
		if !info.ExpiresAt.IsZero() {
			t.Fatalf("expected zero ExpiresAt for null exp_date, got %v", info.ExpiresAt)
		}
		if info.ServerTimezone != "" {
			t.Fatalf("expected empty ServerTimezone for missing field, got %q", info.ServerTimezone)
		}
	}

	snap, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Categories) != 1 || snap.Categories[0].UpstreamID != "10" {
		t.Fatalf("unexpected categories: %+v", snap.Categories)
	}
	if len(snap.Streams) != 2 {
		t.Fatalf("expected 2 streams, got %d", len(snap.Streams))
	}

	s0 := snap.Streams[0]
	if s0.UpstreamID != "500" || s0.CategoryUpstreamID != "" {
		t.Fatalf("s0 = %+v, want ID=500 and empty CategoryUpstreamID", s0)
	}
	if s0.AddedAt.Unix() != 1700000000 {
		t.Fatalf("s0.AddedAt = %v (unix %d), want 1700000000", s0.AddedAt, s0.AddedAt.Unix())
	}

	s1 := snap.Streams[1]
	if s1.UpstreamID != "501" || s1.CategoryUpstreamID != "10" || !s1.AddedAt.IsZero() {
		t.Fatalf("s1 = %+v, want ID=501 CategoryUpstreamID=10 zero AddedAt", s1)
	}

	if len(snap.Series) != 1 || snap.Series[0].UpstreamID != "900" || snap.Series[0].CategoryUpstreamID != "" {
		t.Fatalf("unexpected series: %+v", snap.Series)
	}
}

func TestSnapshotFromM3UFixture(t *testing.T) {
	fixture, err := os.ReadFile("testdata/sample.m3u")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	var gotUA string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		if r.URL.Path != "/get.php" {
			http.NotFound(w, r)
			return
		}
		// Rewrite the fixture's provider host to match the httptest server host
		// while leaving external.example.invalid untouched.
		host := strings.TrimPrefix(r.Host, "http://")
		body := strings.ReplaceAll(string(fixture), "provider.example.invalid:8080", host)
		w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
		_, _ = io.WriteString(w, body)
	}))
	defer ts.Close()

	c := upstream.New(catalog.List{
		BaseURL:  ts.URL,
		Username: "fakeuser",
		Password: "fakepass",
	}, upstream.Options{})

	snap, err := c.SnapshotFromM3U(context.Background())
	if err != nil {
		t.Fatalf("SnapshotFromM3U: %v", err)
	}
	if gotUA != "IPTVExtreme" {
		t.Fatalf("User-Agent = %q, want IPTVExtreme", gotUA)
	}

	// External separator entry must be discarded, along with its "Separatori" category.
	for _, cat := range snap.Categories {
		if cat.Name == "Separatori" {
			t.Fatalf("separator category should have been discarded: %+v", snap.Categories)
		}
	}
	for _, st := range snap.Streams {
		if strings.Contains(st.Name, "----Italia----") {
			t.Fatalf("separator stream should have been discarded: %+v", st)
		}
	}

	if len(snap.Categories) != 4 {
		t.Fatalf("categories = %d (%+v), want 4", len(snap.Categories), snap.Categories)
	}
	if len(snap.Streams) != 3 {
		t.Fatalf("streams = %d (%+v), want 3 (2 live + 1 movie)", len(snap.Streams), snap.Streams)
	}
	if len(snap.Series) != 1 {
		t.Fatalf("series = %d (%+v), want 1", len(snap.Series), snap.Series)
	}

	// Verify comma inside quoted group-title was handled properly.
	if snap.Streams[1].CategoryUpstreamID != "News, Società" || snap.Streams[1].Name != "Città TV" {
		t.Fatalf("unexpected quoted-comma entry: %+v", snap.Streams[1])
	}
	if snap.Streams[1].UpstreamID != "117" || snap.Streams[1].ContainerExt != "ts" {
		t.Fatalf("unexpected live entry without ext: %+v", snap.Streams[1])
	}
	if snap.Streams[2].Kind != catalog.KindMovie || snap.Streams[2].UpstreamID != "201" || snap.Streams[2].ContainerExt != "mp4" {
		t.Fatalf("unexpected movie entry: %+v", snap.Streams[2])
	}
	if snap.Series[0].UpstreamID != "1001" || snap.Series[0].CategoryUpstreamID != "Drama" {
		t.Fatalf("unexpected series entry: %+v", snap.Series[0])
	}
}

func TestSnapshotFromM3UFakeServer(t *testing.T) {
	_, list := newTestFake(t, fake.Options{})
	c := upstream.New(list, upstream.Options{})

	snap, err := c.SnapshotFromM3U(context.Background())
	if err != nil {
		t.Fatalf("SnapshotFromM3U: %v", err)
	}

	// DefaultCatalog has 20 live (1 is external separator -> 19 kept), 20 movies, 3 series * 4 episodes = 12 series entries.
	var liveCount, movieCount int
	for _, st := range snap.Streams {
		if st.Name == "----Italia----" {
			t.Fatal("external separator was not filtered out")
		}
		switch st.Kind {
		case catalog.KindLive:
			liveCount++
		case catalog.KindMovie:
			movieCount++
		}
	}
	if liveCount != 19 || movieCount != 20 || len(snap.Series) != 12 {
		t.Fatalf("M3U counts = live:%d movie:%d series:%d, want 19/20/12", liveCount, movieCount, len(snap.Series))
	}
}

func TestSeriesInfoVODInfoAndShortEPG(t *testing.T) {
	_, list := newTestFake(t, fake.Options{})
	c := upstream.New(list, upstream.Options{})

	eps, rawSeries, err := c.SeriesInfo(context.Background(), "301")
	if err != nil {
		t.Fatalf("SeriesInfo: %v", err)
	}
	if !json.Valid(rawSeries) {
		t.Fatal("rawSeries is not valid JSON")
	}
	if len(eps) != 4 {
		t.Fatalf("episodes len = %d, want 4", len(eps))
	}
	if eps[0].Season != 1 || eps[0].Number != 1 || eps[0].UpstreamID != "1001" || eps[0].ContainerExt != "mp4" {
		t.Fatalf("unexpected first episode: %+v", eps[0])
	}
	if eps[3].Season != 2 || eps[3].Number != 2 || eps[3].UpstreamID != "1004" {
		t.Fatalf("unexpected last episode: %+v", eps[3])
	}
	if !json.Valid(eps[0].Extra) {
		t.Fatal("episode Extra is not valid JSON")
	}

	// Unknown series returns empty episodes and valid JSON ([]).
	emptyEps, rawEmpty, err := c.SeriesInfo(context.Background(), "999999")
	if err != nil {
		t.Fatalf("SeriesInfo unknown: %v", err)
	}
	if len(emptyEps) != 0 || !json.Valid(rawEmpty) {
		t.Fatalf("unexpected unknown series result: len=%d raw=%s", len(emptyEps), rawEmpty)
	}

	rawVOD, err := c.VODInfo(context.Background(), "201")
	if err != nil {
		t.Fatalf("VODInfo: %v", err)
	}
	if !json.Valid(rawVOD) || !strings.Contains(string(rawVOD), "La Vita è Bella") {
		t.Fatalf("unexpected VODInfo: %s", rawVOD)
	}

	rawEPG, err := c.ShortEPG(context.Background(), "101", 2)
	if err != nil {
		t.Fatalf("ShortEPG: %v", err)
	}
	var epgDoc struct {
		Listings []any `json:"epg_listings"`
	}
	if err := json.Unmarshal(rawEPG, &epgDoc); err != nil || len(epgDoc.Listings) != 2 {
		t.Fatalf("unexpected ShortEPG (err=%v): %s", err, rawEPG)
	}
}

func TestOpenStreamLiveRedirectAndExpiredToken(t *testing.T) {
	t.Run("follows 302 and reads valid TS packets", func(t *testing.T) {
		_, list := newTestFake(t, fake.Options{})
		c := upstream.New(list, upstream.Options{UserAgent: "CustomPlayer/1.0"})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		sr, err := c.OpenStream(ctx, catalog.KindLive, "101", "ts", "")
		if err != nil {
			t.Fatalf("OpenStream live: %v", err)
		}
		defer sr.Body.Close()

		if sr.StatusCode != http.StatusOK {
			t.Fatalf("StatusCode = %d, want 200", sr.StatusCode)
		}
		if !strings.Contains(sr.FinalURL, "/edge/live/play/") {
			t.Fatalf("FinalURL = %q, expected edge redirect path", sr.FinalURL)
		}
		if strings.Contains(sr.FinalURL, testPass) {
			t.Fatalf("FinalURL leaked password: %q", sr.FinalURL)
		}

		// Read 10 MPEG-TS packets (1880 bytes) and verify sync bytes.
		buf := make([]byte, 188*10)
		if _, err := io.ReadFull(sr.Body, buf); err != nil {
			t.Fatalf("ReadFull TS: %v", err)
		}
		for off := 0; off < len(buf); off += 188 {
			if buf[off] != 0x47 {
				t.Fatalf("missing TS sync byte 0x47 at offset %d: %#x", off, buf[off])
			}
		}
	})

	t.Run("expired token returns StatusError 403", func(t *testing.T) {
		_, list := newTestFake(t, fake.Options{TokenTTL: 25 * time.Millisecond})

		delayedTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.Path, "/edge/") {
				time.Sleep(60 * time.Millisecond)
			}
			return http.DefaultTransport.RoundTrip(req)
		})

		c := upstream.New(list, upstream.Options{
			HTTPClient: &http.Client{Transport: delayedTransport},
		})

		_, err := c.OpenStream(context.Background(), catalog.KindLive, "101", "ts", "")
		if err == nil {
			t.Fatal("expected error for expired token, got nil")
		}
		var se *upstream.StatusError
		if !errors.As(err, &se) {
			t.Fatalf("expected *StatusError, got %T: %v", err, err)
		}
		if se.Code != http.StatusForbidden {
			t.Fatalf("StatusError.Code = %d, want 403", se.Code)
		}
		if strings.Contains(err.Error(), testPass) {
			t.Fatalf("error leaked password: %v", err)
		}
	})
}

func TestOpenStreamMovieRangeAndSeries(t *testing.T) {
	_, list := newTestFake(t, fake.Options{MaxConns: 2})
	c := upstream.New(list, upstream.Options{})

	sr, err := c.OpenStream(context.Background(), catalog.KindMovie, "201", "mp4", "bytes=0-99")
	if err != nil {
		t.Fatalf("OpenStream movie range: %v", err)
	}
	data, err := io.ReadAll(sr.Body)
	sr.Body.Close()
	if err != nil {
		t.Fatalf("read movie range: %v", err)
	}
	if sr.StatusCode != http.StatusPartialContent {
		t.Fatalf("StatusCode = %d, want 206", sr.StatusCode)
	}
	if len(data) != 100 {
		t.Fatalf("len(data) = %d, want 100", len(data))
	}
	if sr.ContentLength != 100 {
		t.Fatalf("ContentLength = %d, want 100", sr.ContentLength)
	}
	if !strings.HasPrefix(sr.ContentRange, "bytes 0-99/") {
		t.Fatalf("ContentRange = %q, want prefix bytes 0-99/", sr.ContentRange)
	}
	if !sr.AcceptRanges {
		t.Fatal("AcceptRanges = false, want true")
	}

	// Series episode open.
	epSR, err := c.OpenStream(context.Background(), catalog.KindSeries, "1001", "mp4", "bytes=0-49")
	if err != nil {
		t.Fatalf("OpenStream series range: %v", err)
	}
	epData, err := io.ReadAll(epSR.Body)
	epSR.Body.Close()
	if err != nil {
		t.Fatalf("read series range: %v", err)
	}
	if epSR.StatusCode != http.StatusPartialContent || len(epData) != 50 {
		t.Fatalf("series status=%d len=%d, want 206 and 50", epSR.StatusCode, len(epData))
	}
}

func TestOpenStreamCrossHostRedirectAndMaxRedirects(t *testing.T) {
	var edgeUA, edgeRange string
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		edgeUA = r.Header.Get("User-Agent")
		edgeRange = r.Header.Get("Range")
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 0-3/10")
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("abcd"))
	}))
	defer edge.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/loop.ts") {
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
			return
		}
		http.Redirect(w, r, edge.URL+"/edge/movie/play/tok/201.mp4", http.StatusFound)
	}))
	defer origin.Close()

	c := upstream.New(catalog.List{
		BaseURL:  origin.URL,
		Username: testUser,
		Password: testPass,
	}, upstream.Options{UserAgent: "MyAgent"})

	sr, err := c.OpenStream(context.Background(), catalog.KindMovie, "201", "mp4", "bytes=0-3")
	if err != nil {
		t.Fatalf("OpenStream cross-host: %v", err)
	}
	body, _ := io.ReadAll(sr.Body)
	sr.Body.Close()
	if string(body) != "abcd" {
		t.Fatalf("body = %q, want abcd", body)
	}
	if edgeUA != "MyAgent" || edgeRange != "bytes=0-3" {
		t.Fatalf("edge headers UA=%q Range=%q, want MyAgent / bytes=0-3", edgeUA, edgeRange)
	}

	// Exceeding 5 redirects must fail without leaking password.
	_, err = c.OpenStream(context.Background(), catalog.KindLive, "loop", "ts", "")
	if err == nil {
		t.Fatal("expected redirect limit error, got nil")
	}
	if strings.Contains(err.Error(), testPass) {
		t.Fatalf("redirect error leaked password: %v", err)
	}
}

func TestXMLTVAndRateLimit(t *testing.T) {
	_, list := newTestFake(t, fake.Options{XMLTVRateLimitEvery: 2})
	c := upstream.New(list, upstream.Options{})

	// 1st call succeeds.
	rc, err := c.XMLTV(context.Background())
	if err != nil {
		t.Fatalf("XMLTV 1st call: %v", err)
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("read XMLTV: %v", err)
	}
	if !strings.Contains(string(data), "<tv ") {
		t.Fatalf("unexpected XMLTV body: %s", data[:min(len(data), 100)])
	}

	// 2nd call hits 461 -> ErrRateLimited.
	_, err = c.XMLTV(context.Background())
	if !errors.Is(err, upstream.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if strings.Contains(err.Error(), testPass) {
		t.Fatalf("XMLTV rate-limit error leaked password: %v", err)
	}

	// Verify Retry-After header parsing on 429.
	rlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer rlSrv.Close()

	rlClient := upstream.New(catalog.List{
		BaseURL:  rlSrv.URL,
		Username: testUser,
		Password: testPass,
	}, upstream.Options{})

	_, err = rlClient.XMLTV(context.Background())
	if !errors.Is(err, upstream.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on 429, got %v", err)
	}
	var rle *upstream.RateLimitError
	if !errors.As(err, &rle) {
		t.Fatalf("expected *RateLimitError, got %T", err)
	}
	if rle.RetryAfter != 45*time.Second {
		t.Fatalf("RetryAfter = %v, want 45s", rle.RetryAfter)
	}
	if strings.Contains(err.Error(), testPass) {
		t.Fatalf("429 error leaked password: %v", err)
	}
}

func TestNoPasswordInAnyError(t *testing.T) {
	// 1. Auth errors on API, Snapshot, SeriesInfo, VODInfo, ShortEPG, M3U, XMLTV, OpenStream.
	_, list := newTestFake(t, fake.Options{})
	bad := list
	bad.Password = "UltraSecretLeakCheck42"
	c := upstream.New(bad, upstream.Options{})

	checkErr := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error, got nil", name)
		}
		if strings.Contains(err.Error(), bad.Password) {
			t.Fatalf("%s: error leaked password: %v", name, err)
		}
	}

	_, err := c.AccountInfo(context.Background())
	checkErr("AccountInfo bad creds", err)
	_, err = c.Snapshot(context.Background())
	checkErr("Snapshot bad creds", err)
	_, err = c.SnapshotFromM3U(context.Background())
	checkErr("SnapshotFromM3U bad creds", err)
	_, _, err = c.SeriesInfo(context.Background(), "301")
	checkErr("SeriesInfo bad creds", err)
	_, err = c.VODInfo(context.Background(), "201")
	checkErr("VODInfo bad creds", err)
	_, err = c.ShortEPG(context.Background(), "101", 2)
	checkErr("ShortEPG bad creds", err)
	_, err = c.XMLTV(context.Background())
	checkErr("XMLTV bad creds", err)
	_, err = c.OpenStream(context.Background(), catalog.KindLive, "101", "ts", "")
	checkErr("OpenStream bad creds", err)

	// 2. 404 Not Found on OpenStream.
	goodClient := upstream.New(list, upstream.Options{})
	_, err = goodClient.OpenStream(context.Background(), catalog.KindLive, "999999", "ts", "")
	if err == nil {
		t.Fatal("expected 404 error")
	}
	if strings.Contains(err.Error(), list.Password) {
		t.Fatalf("404 error leaked password: %v", err)
	}

	// 3. Network error (closed server).
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()

	downList := catalog.List{
		BaseURL:  closedURL,
		Username: testUser,
		Password: "UltraSecretLeakCheck42",
	}
	downClient := upstream.New(downList, upstream.Options{})
	_, err = downClient.AccountInfo(context.Background())
	checkErr("AccountInfo network error", err)
	_, err = downClient.OpenStream(context.Background(), catalog.KindLive, "101", "ts", "")
	checkErr("OpenStream network error", err)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestPlainM3UClientAndParser(t *testing.T) {
	fixture, err := os.ReadFile("testdata/plain.m3u")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	// Prepend UTF-8 BOM and convert LF to CRLF.
	crlfFixture := "\uFEFF" + strings.ReplaceAll(strings.ReplaceAll(string(fixture), "\r\n", "\n"), "\n", "\r\n")

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/fakeuser/fakepass/playlist.m3u8" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
		_, _ = io.WriteString(w, crlfFixture)
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	lg := slog.New(slog.NewTextHandler(&logBuf, nil))

	list := catalog.List{
		ID:          10,
		Name:        "Plain",
		Kind:        catalog.ListM3U,
		PlaylistURL: srv.URL + "/fakeuser/fakepass/playlist.m3u8",
		MaxConns:    0, // defaults to 1 in AccountInfo
		Enabled:     true,
	}
	c := upstream.New(list, upstream.Options{Logger: lg})

	// AccountInfo makes no network call.
	info, err := c.AccountInfo(context.Background())
	if err != nil {
		t.Fatalf("AccountInfo: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("AccountInfo made %d HTTP requests, want 0", hits.Load())
	}
	if info.Status != "Active" || info.MaxConnections != 1 {
		t.Fatalf("AccountInfo = %+v, want Active / MaxConnections=1", info)
	}

	// Unsupported Xtream API calls return ErrNotSupported.
	if _, _, err := c.SeriesInfo(context.Background(), "1"); !errors.Is(err, upstream.ErrNotSupported) {
		t.Fatalf("SeriesInfo = %v, want ErrNotSupported", err)
	}
	if _, err := c.VODInfo(context.Background(), "1"); !errors.Is(err, upstream.ErrNotSupported) {
		t.Fatalf("VODInfo = %v, want ErrNotSupported", err)
	}
	if _, err := c.ShortEPG(context.Background(), "1", 4); !errors.Is(err, upstream.ErrNotSupported) {
		t.Fatalf("ShortEPG = %v, want ErrNotSupported", err)
	}
	if _, err := c.XMLTV(context.Background()); !errors.Is(err, upstream.ErrNotSupported) {
		t.Fatalf("XMLTV without EPGURL = %v, want ErrNotSupported", err)
	}

	snap1, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if got := c.PlaylistEPGURL(); got != "http://epg.example.invalid/guide.xml.gz" {
		t.Fatalf("PlaylistEPGURL = %q, want http://epg.example.invalid/guide.xml.gz", got)
	}
	if !strings.Contains(logBuf.String(), "discarded=2") {
		t.Fatalf("expected log of 2 discarded HLS entries, got: %s", logBuf.String())
	}

	// SnapshotFromM3U equals Snapshot and yields identical stable IDs.
	snap2, err := c.SnapshotFromM3U(context.Background())
	if err != nil {
		t.Fatalf("SnapshotFromM3U: %v", err)
	}
	if len(snap1.Streams) != len(snap2.Streams) || len(snap1.Categories) != len(snap2.Categories) {
		t.Fatalf("Snapshot vs SnapshotFromM3U mismatch")
	}
	for i := range snap1.Streams {
		if snap1.Streams[i].UpstreamID != snap2.Streams[i].UpstreamID {
			t.Fatalf("stream %d ID changed across parses: %q vs %q", i, snap1.Streams[i].UpstreamID, snap2.Streams[i].UpstreamID)
		}
	}

	// Series slice must be empty (/series/ entries become movies).
	if len(snap1.Series) != 0 {
		t.Fatalf("expected 0 series in plain M3U snapshot, got %d", len(snap1.Series))
	}

	// Categories: Nazionali (live), Senza categoria (live), Cinema (movie), Serie TV (movie).
	wantCats := []catalog.SnapCategory{
		{Kind: catalog.KindLive, UpstreamID: "Nazionali", Name: "Nazionali"},
		{Kind: catalog.KindLive, UpstreamID: "Senza categoria", Name: "Senza categoria"},
		{Kind: catalog.KindMovie, UpstreamID: "Cinema", Name: "Cinema"},
		{Kind: catalog.KindMovie, UpstreamID: "Serie TV", Name: "Serie TV"},
	}
	if len(snap1.Categories) != len(wantCats) {
		t.Fatalf("categories = %+v, want %+v", snap1.Categories, wantCats)
	}
	for i, wc := range wantCats {
		if snap1.Categories[i] != wc {
			t.Fatalf("category[%d] = %+v, want %+v", i, snap1.Categories[i], wc)
		}
	}

	// 5 kept streams: 2 live (duplicate skipped, 2 HLS skipped) + 3 movies (path /movie/, ext .mkv, path /series/).
	if len(snap1.Streams) != 5 {
		t.Fatalf("streams count = %d (%+v), want 5", len(snap1.Streams), snap1.Streams)
	}

	seenIDs := map[string]bool{}
	for _, st := range snap1.Streams {
		if len(st.UpstreamID) != 16 {
			t.Fatalf("stream %q UpstreamID %q len = %d, want 16", st.Name, st.UpstreamID, len(st.UpstreamID))
		}
		if seenIDs[st.UpstreamID] {
			t.Fatalf("duplicate UpstreamID %q", st.UpstreamID)
		}
		seenIDs[st.UpstreamID] = true
		if st.SourceURL == "" {
			t.Fatalf("stream %q missing SourceURL", st.Name)
		}
	}

	// Verify individual stream classification and attributes.
	if s := snap1.Streams[0]; s.Kind != catalog.KindLive || s.Name != "Rai 1 HD" || s.EPGChannelID != "rai1.it" || s.ContainerExt != "ts" || s.CategoryUpstreamID != "Nazionali" {
		t.Fatalf("stream[0] = %+v", s)
	}
	if s := snap1.Streams[1]; s.Kind != catalog.KindLive || s.Name != "Rai 2 Senza Gruppo" || s.ContainerExt != "ts" || s.CategoryUpstreamID != "Senza categoria" {
		t.Fatalf("stream[1] = %+v", s)
	}
	if s := snap1.Streams[2]; s.Kind != catalog.KindMovie || s.Name != "Film Da Path" || s.ContainerExt != "mp4" || s.CategoryUpstreamID != "Cinema" {
		t.Fatalf("stream[2] = %+v", s)
	}
	if s := snap1.Streams[3]; s.Kind != catalog.KindMovie || s.Name != "Film Da Estensione" || s.ContainerExt != "mkv" || s.CategoryUpstreamID != "Cinema" {
		t.Fatalf("stream[3] = %+v", s)
	}
	if s := snap1.Streams[4]; s.Kind != catalog.KindMovie || s.Name != "Serie S01E01" || s.ContainerExt != "avi" || s.CategoryUpstreamID != "Serie TV" {
		t.Fatalf("stream[4] (/series/ as movie) = %+v", s)
	}

	// Also verify .mov and .m4v extensions classify as movies and x-tvg-url header works.
	extraM3U := "#EXTM3U x-tvg-url=\"http://epg2.example.invalid/tv.xml\"\n" +
		"#EXTINF:-1,Clip MOV\nhttp://files.example.invalid/v/clip.mov\n" +
		"#EXTINF:-1,Clip M4V\nhttp://files.example.invalid/v/clip.m4v\n"
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, extraM3U)
	}))
	defer srv2.Close()

	c2 := upstream.New(catalog.List{Kind: catalog.ListM3U, PlaylistURL: srv2.URL + "/list.m3u", MaxConns: 3}, upstream.Options{})
	info2, _ := c2.AccountInfo(context.Background())
	if info2.MaxConnections != 3 {
		t.Fatalf("MaxConnections = %d, want 3", info2.MaxConnections)
	}
	snapExtra, err := c2.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot extra: %v", err)
	}
	if c2.PlaylistEPGURL() != "http://epg2.example.invalid/tv.xml" {
		t.Fatalf("x-tvg-url = %q", c2.PlaylistEPGURL())
	}
	if len(snapExtra.Streams) != 2 || snapExtra.Streams[0].Kind != catalog.KindMovie || snapExtra.Streams[1].Kind != catalog.KindMovie {
		t.Fatalf("unexpected .mov/.m4v classification: %+v", snapExtra.Streams)
	}
}

func TestPlainM3UXMLTVGzipAndOpenURL(t *testing.T) {
	const xmlBody = `<?xml version="1.0" encoding="UTF-8"?><tv><channel id="rai1.it"><display-name>Rai 1</display-name></channel></tv>`
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write([]byte(xmlBody))
	_ = gzw.Close()
	gzBytes := gzBuf.Bytes()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/guide.xml.gz":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(gzBytes)
		case "/guide-ce.xml":
			w.Header().Set("Content-Type", "application/xml")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzBytes)
		case "/redirect/fakeuser/fakepass/film.mp4":
			http.Redirect(w, r, "/media/film.mp4", http.StatusFound)
		case "/media/film.mp4":
			if r.Header.Get("Range") == "bytes=10-19" {
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Range", "bytes 10-19/100")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte("0123456789"))
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/fakeuser/fakepass/secret.ts":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	for _, path := range []string{"/guide.xml.gz", "/guide-ce.xml"} {
		c := upstream.New(catalog.List{
			Kind:        catalog.ListM3U,
			PlaylistURL: srv.URL + "/list.m3u",
			EPGURL:      srv.URL + path,
		}, upstream.Options{})
		rc, err := c.XMLTV(context.Background())
		if err != nil {
			t.Fatalf("XMLTV(%s): %v", path, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read XMLTV(%s): %v", path, err)
		}
		if string(got) != xmlBody {
			t.Fatalf("XMLTV(%s) = %q, want %q", path, got, xmlBody)
		}
	}

	// OpenURL follows redirects, forwards Range, and redacts credentials in errors.
	c := upstream.New(catalog.List{Kind: catalog.ListM3U, PlaylistURL: srv.URL + "/list.m3u"}, upstream.Options{})
	sr, err := c.OpenURL(context.Background(), srv.URL+"/redirect/fakeuser/fakepass/film.mp4", "bytes=10-19")
	if err != nil {
		t.Fatalf("OpenURL: %v", err)
	}
	data, _ := io.ReadAll(sr.Body)
	_ = sr.Body.Close()
	if sr.StatusCode != http.StatusPartialContent || string(data) != "0123456789" {
		t.Fatalf("OpenURL status=%d body=%q", sr.StatusCode, data)
	}

	_, err = c.OpenURL(context.Background(), srv.URL+"/fakeuser/fakepass/secret.ts", "")
	if !errors.Is(err, upstream.ErrAuth) {
		t.Fatalf("OpenURL 401 = %v, want ErrAuth", err)
	}
	if strings.Contains(err.Error(), "fakeuser") || strings.Contains(err.Error(), "fakepass") {
		t.Fatalf("OpenURL error leaked credentials: %v", err)
	}
}
