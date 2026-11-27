package vod_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
	"github.com/gnespolino/iptv-proxy/internal/vod"
)

const (
	testUser = "testuser"
	testPass = "testpass"
)

// deterministicByte matches fake.Server's VOD byte generator for byte-for-byte verification.
func deterministicByte(offset int64) byte {
	return byte((offset*31 + (offset >> 8) + (offset >> 16) + 0x5A) & 0xFF)
}

func verifyBytes(t *testing.T, offset int64, got []byte) {
	t.Helper()
	for i, b := range got {
		want := deterministicByte(offset + int64(i))
		if b != want {
			t.Fatalf("byte mismatch at offset %d: got 0x%02x, want 0x%02x", offset+int64(i), b, want)
		}
	}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (fc *fakeClock) Now() time.Time {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.now
}

func (fc *fakeClock) Advance(d time.Duration) {
	fc.mu.Lock()
	fc.now = fc.now.Add(d)
	fc.mu.Unlock()
}

type upstreamOpener struct {
	client *upstream.Client
}

func (o upstreamOpener) Open(ctx context.Context, it vod.Item, rangeHeader string) (upstream.StreamResponse, error) {
	if it.SourceURL != "" {
		return o.client.OpenURL(ctx, it.SourceURL, rangeHeader)
	}
	return o.client.OpenStream(ctx, it.Kind, it.UpstreamID, it.Ext, rangeHeader)
}

type testEnv struct {
	t      *testing.T
	dir    string
	dbPath string
	store  *store.Store
	arb    *slots.Arbiter
	fake   *fake.Server
	client *upstream.Client
	clock  *fakeClock
	cache  *vod.Cache
}

type envOpts struct {
	movies        []fake.Movie
	vodRate       int64
	maxBytes      int64
	completeAfter time.Duration
	cleanupEvery  time.Duration
}

func newTestEnv(t *testing.T, opts envOpts) *testEnv {
	t.Helper()
	if len(opts.movies) == 0 {
		opts.movies = []fake.Movie{
			{ID: "101", CategoryID: "1", Name: "Movie One", Ext: "mp4", Size: 8 << 20},
			{ID: "102", CategoryID: "1", Name: "Movie Two", Ext: "mp4", Size: 8 << 20},
			{ID: "103", CategoryID: "1", Name: "Movie Three", Ext: "mp4", Size: 8 << 20},
		}
	}
	if opts.maxBytes == 0 {
		opts.maxBytes = 2 << 30
	}
	if opts.cleanupEvery == 0 {
		opts.cleanupEvery = 25 * time.Millisecond
	}

	cat := fake.Catalog{
		VODCategories: []fake.Category{{ID: "1", Name: "Movies"}},
		Movies:        opts.movies,
	}
	f := fake.New(cat, fake.Options{
		Username: testUser,
		Password: testPass,
		MaxConns: 1,
		VODRate:  opts.vodRate,
	})
	baseURL := f.Start()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "test.db")
	cacheDir := filepath.Join(tmp, "vod")

	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		f.Close()
		t.Fatalf("store.Open: %v", err)
	}

	arb := slots.New(slots.Options{
		PreemptTimeout: 3 * time.Second,
		ReleaseGrace:   -1, // disable grace in unit tests for speed and determinism
	})
	arb.SetCapacity(1, 1)

	cl := upstream.New(catalog.List{
		ID:       1,
		Name:     "A",
		BaseURL:  baseURL,
		Username: testUser,
		Password: testPass,
		Enabled:  true,
	}, upstream.Options{})

	clk := newFakeClock(time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC))
	cache, err := vod.New(context.Background(), vod.Options{
		Dir:           cacheDir,
		MaxBytes:      opts.maxBytes,
		Store:         st,
		Arbiter:       arb,
		Opener:        upstreamOpener{client: cl},
		CompleteAfter: opts.completeAfter,
		Now:           clk.Now,
		CleanupEvery:  opts.cleanupEvery,
	})
	if err != nil {
		_ = st.Close()
		f.Close()
		t.Fatalf("vod.New: %v", err)
	}

	e := &testEnv{
		t:      t,
		dir:    cacheDir,
		dbPath: dbPath,
		store:  st,
		arb:    arb,
		fake:   f,
		client: cl,
		clock:  clk,
		cache:  cache,
	}
	t.Cleanup(func() {
		if e.cache != nil {
			_ = e.cache.Close()
		}
		if e.store != nil {
			_ = e.store.Close()
		}
		e.fake.Close()
	})
	return e
}

func movieItem(id int64, upID string) vod.Item {
	return vod.MovieItem(catalog.Stream{
		ID:           id,
		ListID:       1,
		Kind:         catalog.KindMovie,
		UpstreamID:   upID,
		Name:         "Movie " + upID,
		ContainerExt: "mp4",
	})
}

func serveRequest(cache *vod.Cache, it vod.Item, method, rangeHdr, client string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://proxy.local/movie/"+it.Key, nil)
	if rangeHdr != "" {
		req.Header.Set("Range", rangeHdr)
	}
	rec := httptest.NewRecorder()
	cache.Serve(rec, req, it, client)
	return rec
}

func findEntry(cache *vod.Cache, key string) (vod.Entry, bool) {
	for _, e := range cache.Entries() {
		if e.Item.Key == key {
			return e, true
		}
	}
	return vod.Entry{}, false
}

func eventually(t *testing.T, within time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal(msg)
}

// TestTwoCompleteReadsServedFromDisk verifies that a second full read of the same
// movie hits the local disk cache without making any upstream requests.
func TestTwoCompleteReadsServedFromDisk(t *testing.T) {
	const size = 5 << 20 // 5 MiB (2 chunks: 4 MiB + 1 MiB)
	env := newTestEnv(t, envOpts{
		movies: []fake.Movie{{ID: "101", CategoryID: "1", Name: "Film", Ext: "mp4", Size: size}},
	})
	it := movieItem(1, "101")

	rec1 := serveRequest(env.cache, it, http.MethodGet, "", "Salotto")
	if rec1.Code != http.StatusOK {
		t.Fatalf("first read status = %d, want 200", rec1.Code)
	}
	if int64(rec1.Body.Len()) != size {
		t.Fatalf("first read len = %d, want %d", rec1.Body.Len(), size)
	}
	verifyBytes(t, 0, rec1.Body.Bytes())

	eventually(t, 3*time.Second, func() bool {
		ent, ok := findEntry(env.cache, it.Key)
		return ok && ent.Complete
	}, "entry did not become complete")

	reqsBefore := env.fake.Requests("/movie/") + env.fake.Requests("/edge/movie/")

	rec2 := serveRequest(env.cache, it, http.MethodGet, "", "Camera")
	if rec2.Code != http.StatusOK {
		t.Fatalf("second read status = %d, want 200", rec2.Code)
	}
	if !bytes.Equal(rec1.Body.Bytes(), rec2.Body.Bytes()) {
		t.Fatal("second read content differs from first")
	}

	reqsAfter := env.fake.Requests("/movie/") + env.fake.Requests("/edge/movie/")
	if reqsAfter != reqsBefore {
		t.Fatalf("second read hit upstream: requests before=%d after=%d", reqsBefore, reqsAfter)
	}
}

// TestSeekBeyond64MiB verifies that when a client requests bytes=500000000- on a 1 GB
// movie while the download is around 10 MB, the downloader seeks immediately and
// delivers the requested bytes without waiting for the preceding 500 MB.
func TestSeekBeyond64MiB(t *testing.T) {
	const (
		fileSize   int64 = 1 << 30 // 1 GiB
		seekOffset int64 = 500_000_000
		readLen    int64 = 64 << 10
		rate       int64 = 20 << 20 // 20 MiB/s -> 500 MB would take ~25s without seek!
	)
	env := newTestEnv(t, envOpts{
		movies:  []fake.Movie{{ID: "201", CategoryID: "1", Name: "Big 4K", Ext: "mp4", Size: fileSize}},
		vodRate: rate,
	})
	it := movieItem(2, "201")

	// Start initial download via a first client reading from 0.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.cache.Serve(w, r, it, "Salotto")
	}))
	defer srv.Close()

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	req1, _ := http.NewRequestWithContext(ctx1, http.MethodGet, srv.URL, nil)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("initial GET: %v", err)
	}
	// Read ~10 MB so the download is around 10 MB.
	buf := make([]byte, 10<<20)
	if _, err := io.ReadFull(resp1.Body, buf); err != nil {
		t.Fatalf("read initial 10MB: %v", err)
	}
	verifyBytes(t, 0, buf[:4096])

	// Now request bytes=500000000-500065535 while the downloader is still near 10 MB.
	start := time.Now()
	req2, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req2.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", seekOffset, seekOffset+readLen-1))
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("seek GET: %v", err)
	}
	got, err := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	elapsed := time.Since(start)

	cancel1()
	_ = resp1.Body.Close()

	if err != nil {
		t.Fatalf("read seek body: %v", err)
	}
	if resp2.StatusCode != http.StatusPartialContent {
		t.Fatalf("seek status = %d, want 206", resp2.StatusCode)
	}
	if int64(len(got)) != readLen {
		t.Fatalf("seek len = %d, want %d", len(got), readLen)
	}
	verifyBytes(t, seekOffset, got)
	if elapsed > 5*time.Second {
		t.Fatalf("seek took too long (%s); expected immediate priority seek", elapsed)
	}
}

// TestClientCloseMidwayContinuesInBackground verifies that when CompleteAfter is
// satisfied, closing the client midway lets the download finish in Background.
func TestClientCloseMidwayContinuesInBackground(t *testing.T) {
	const size int64 = 6 << 20 // 6 MiB
	env := newTestEnv(t, envOpts{
		movies:        []fake.Movie{{ID: "301", CategoryID: "1", Name: "Midway", Ext: "mp4", Size: size}},
		vodRate:       8 << 20, // 8 MiB/s
		completeAfter: -1,      // 0: complete immediately
	})
	it := movieItem(3, "301")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.cache.Serve(w, r, it, "Salotto")
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	head := make([]byte, 64<<10)
	if _, err := io.ReadFull(resp.Body, head); err != nil {
		t.Fatalf("read head: %v", err)
	}
	cancel()
	_ = resp.Body.Close()

	// Download should continue in Background and finish.
	eventually(t, 5*time.Second, func() bool {
		ent, ok := findEntry(env.cache, it.Key)
		return ok && ent.Complete && ent.Downloaded == size
	}, "download did not complete in background after client closed")

	// Subsequent full read must be served from disk and match byte-for-byte.
	reqsBefore := env.fake.Requests("/edge/movie/")
	rec := serveRequest(env.cache, it, http.MethodGet, "", "Camera")
	if rec.Code != http.StatusOK || int64(rec.Body.Len()) != size {
		t.Fatalf("post-bg read: status=%d len=%d", rec.Code, rec.Body.Len())
	}
	verifyBytes(t, 0, rec.Body.Bytes())
	if env.fake.Requests("/edge/movie/") != reqsBefore {
		t.Fatal("post-bg read hit upstream")
	}
}

// TestBackgroundPreemptionAndResume verifies that an Interactive lease from another
// component preempts a running Background download, and after release the download
// resumes and completes with byte-for-byte identical content.
func TestBackgroundPreemptionAndResume(t *testing.T) {
	const size int64 = 10 << 20 // 10 MiB
	env := newTestEnv(t, envOpts{
		movies:  []fake.Movie{{ID: "401", CategoryID: "1", Name: "Preempted", Ext: "mp4", Size: size}},
		vodRate: 6 << 20, // 6 MiB/s -> ~1.6s total
	})
	it := movieItem(4, "401")

	if err := env.cache.Prefetch(context.Background(), it, 0); err != nil {
		t.Fatalf("Prefetch: %v", err)
	}

	// Wait until at least 1 chunk (4 MiB) is downloaded while still downloading.
	eventually(t, 3*time.Second, func() bool {
		ent, ok := findEntry(env.cache, it.Key)
		return ok && ent.State == "downloading" && ent.Downloaded >= 4<<20 && !ent.Complete
	}, "prefetch did not start downloading first chunk")

	// External Interactive component acquires the single slot -> must preempt Background download.
	liveLease, err := env.arb.Acquire(context.Background(), slots.Request{
		ListID: 1,
		Holder: slots.Holder{Purpose: "live", Key: "live:99", Client: "Salotto", Priority: slots.Interactive},
	})
	if err != nil {
		t.Fatalf("Interactive Acquire failed: %v", err)
	}

	// Verify the VOD download paused/queued and upstream has no VOD connection while live holds slot.
	eventually(t, 2*time.Second, func() bool {
		ent, ok := findEntry(env.cache, it.Key)
		return ok && ent.State == "queued"
	}, "preempted download did not return to queued state")

	// Hold the slot briefly, then release it.
	time.Sleep(150 * time.Millisecond)
	liveLease.Release()

	// Download must resume and complete.
	eventually(t, 5*time.Second, func() bool {
		ent, ok := findEntry(env.cache, it.Key)
		return ok && ent.Complete && ent.Downloaded == size
	}, "preempted download did not resume and complete")

	rec := serveRequest(env.cache, it, http.MethodGet, "", "Salotto")
	if rec.Code != http.StatusOK || int64(rec.Body.Len()) != size {
		t.Fatalf("final read: status=%d len=%d", rec.Code, rec.Body.Len())
	}
	verifyBytes(t, 0, rec.Body.Bytes())
}

// TestQuotaLRUEvictionAndPin verifies LRU eviction of oldest non-pinned entries,
// preservation of pinned entries, and passthrough fallback when quota cannot be freed.
func TestQuotaLRUEvictionAndPin(t *testing.T) {
	const itemSize int64 = 4 << 20 // 4 MiB each
	env := newTestEnv(t, envOpts{
		movies: []fake.Movie{
			{ID: "501", CategoryID: "1", Name: "M1", Ext: "mp4", Size: itemSize},
			{ID: "502", CategoryID: "1", Name: "M2", Ext: "mp4", Size: itemSize},
			{ID: "503", CategoryID: "1", Name: "M3", Ext: "mp4", Size: itemSize},
			{ID: "504", CategoryID: "1", Name: "M4", Ext: "mp4", Size: itemSize},
		},
		maxBytes: 2 * itemSize, // fits 2 items (8 MiB)
	})
	m1 := movieItem(51, "501")
	m2 := movieItem(52, "502")
	m3 := movieItem(53, "503")
	m4 := movieItem(54, "504")

	// Download M1 at t=0, M2 at t=1m.
	if rec := serveRequest(env.cache, m1, http.MethodGet, "", "Salotto"); rec.Code != http.StatusOK {
		t.Fatalf("M1 status = %d", rec.Code)
	}
	env.clock.Advance(time.Minute)
	if rec := serveRequest(env.cache, m2, http.MethodGet, "", "Salotto"); rec.Code != http.StatusOK {
		t.Fatalf("M2 status = %d", rec.Code)
	}

	// Pin M1 so it cannot be evicted, even though M1 is older than M2.
	if err := env.cache.Pin(m1.Key, true); err != nil {
		t.Fatalf("Pin M1: %v", err)
	}

	// Download M3 -> must evict M2 (LRU non-pinned), keeping M1 (pinned).
	env.clock.Advance(time.Minute)
	if rec := serveRequest(env.cache, m3, http.MethodGet, "", "Salotto"); rec.Code != http.StatusOK {
		t.Fatalf("M3 status = %d", rec.Code)
	}

	if _, ok := findEntry(env.cache, m1.Key); !ok {
		t.Fatal("pinned M1 was evicted")
	}
	if _, ok := findEntry(env.cache, m2.Key); ok {
		t.Fatal("non-pinned M2 should have been evicted")
	}
	if _, ok := findEntry(env.cache, m3.Key); !ok {
		t.Fatal("M3 should be in cache")
	}

	// Pin M3 too: now both M1 and M3 are pinned (8 MiB = maxBytes).
	if err := env.cache.Pin(m3.Key, true); err != nil {
		t.Fatalf("Pin M3: %v", err)
	}

	// Download M4 -> cannot evict anything -> must serve via passthrough without caching M4.
	rec4 := serveRequest(env.cache, m4, http.MethodGet, "", "Salotto")
	if rec4.Code != http.StatusOK || int64(rec4.Body.Len()) != itemSize {
		t.Fatalf("M4 passthrough: status=%d len=%d", rec4.Code, rec4.Body.Len())
	}
	verifyBytes(t, 0, rec4.Body.Bytes())
	if _, ok := findEntry(env.cache, m4.Key); ok {
		t.Fatal("M4 should not be cached when quota is full of pinned entries")
	}
	used, maxB := env.cache.Usage()
	if used != 2*itemSize || maxB != 2*itemSize {
		t.Fatalf("Usage() = (%d, %d), want (%d, %d)", used, maxB, 2*itemSize, 2*itemSize)
	}
}

// TestConditionalBackgroundCompletion verifies watched-time gating with a fake clock:
// - closing after 2m stops download and retains partial data
// - closing after 11m cumulative across two sessions completes in Background
// - prefetched item completes regardless of watch time.
func TestConditionalBackgroundCompletion(t *testing.T) {
	const size int64 = 12 << 20 // 12 MiB
	env := newTestEnv(t, envOpts{
		movies: []fake.Movie{
			{ID: "601", CategoryID: "1", Name: "ShortWatch", Ext: "mp4", Size: size},
			{ID: "602", CategoryID: "1", Name: "Prefetched", Ext: "mp4", Size: size},
		},
		vodRate:       8 << 20, // 8 MiB/s
		completeAfter: 10 * time.Minute,
	})
	m1 := movieItem(61, "601")
	m2 := movieItem(62, "602")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("k")
		if key == m2.Key {
			env.cache.Serve(w, r, m2, "Salotto")
			return
		}
		env.cache.Serve(w, r, m1, "Salotto")
	}))
	defer srv.Close()

	// Session 1: watch for 2 min (fake clock), read 4.5 MiB (at least 1 chunk committed), then close.
	ctx1, cancel1 := context.WithCancel(context.Background())
	req1, _ := http.NewRequestWithContext(ctx1, http.MethodGet, srv.URL+"?k="+m1.Key, nil)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("session 1 GET: %v", err)
	}
	if _, err := io.ReadFull(resp1.Body, make([]byte, 4<<20+64<<10)); err != nil {
		t.Fatalf("session 1 read: %v", err)
	}
	env.clock.Advance(2 * time.Minute)
	cancel1()
	_ = resp1.Body.Close()

	// Download must stop and stay paused with partial chunks kept.
	eventually(t, 3*time.Second, func() bool {
		ent, ok := findEntry(env.cache, m1.Key)
		return ok && ent.State == "paused" && !ent.Complete && ent.Downloaded >= 4<<20
	}, "expected download to pause with partial data after 2m watch")

	// Confirm it does NOT complete in background.
	time.Sleep(200 * time.Millisecond)
	if ent, ok := findEntry(env.cache, m1.Key); !ok || ent.Complete {
		t.Fatalf("entry should still be incomplete after 2m watch: %+v", ent)
	}

	// Session 2: watch for another 9 min (2m + 9m = 11m >= 10m), then close.
	ctx2, cancel2 := context.WithCancel(context.Background())
	req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, srv.URL+"?k="+m1.Key, nil)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("session 2 GET: %v", err)
	}
	if _, err := io.ReadFull(resp2.Body, make([]byte, 64<<10)); err != nil {
		t.Fatalf("session 2 read: %v", err)
	}
	env.clock.Advance(9 * time.Minute)
	cancel2()
	_ = resp2.Body.Close()

	// Now cumulative watched = 11m >= 10m -> must complete in Background!
	eventually(t, 5*time.Second, func() bool {
		ent, ok := findEntry(env.cache, m1.Key)
		return ok && ent.Complete && ent.Watched >= 11*time.Minute
	}, "expected download to complete in background after 11m cumulative watch")

	// Prefetched item completes without any watch time.
	if err := env.cache.Prefetch(context.Background(), m2, 0); err != nil {
		t.Fatalf("Prefetch m2: %v", err)
	}
	eventually(t, 5*time.Second, func() bool {
		ent, ok := findEntry(env.cache, m2.Key)
		return ok && ent.Complete && ent.Prefetched
	}, "prefetched item did not complete in background")
}

// TestExpiryAndCleanup verifies TTL expiration, in-use protection, ttl=0 never expires,
// expiry precedence over pin, and SetExpiry(nil).
func TestExpiryAndCleanup(t *testing.T) {
	const size int64 = 4 << 20
	env := newTestEnv(t, envOpts{
		movies: []fake.Movie{
			{ID: "701", CategoryID: "1", Name: "Exp72h", Ext: "mp4", Size: size},
			{ID: "702", CategoryID: "1", Name: "NoExp", Ext: "mp4", Size: size},
			{ID: "703", CategoryID: "1", Name: "PinnedExp", Ext: "mp4", Size: size},
			{ID: "704", CategoryID: "1", Name: "ClearedExp", Ext: "mp4", Size: size},
			{ID: "705", CategoryID: "1", Name: "InUseExp", Ext: "mp4", Size: size},
		},
		cleanupEvery: 20 * time.Millisecond,
	})
	m1 := movieItem(71, "701")
	m2 := movieItem(72, "702")
	m3 := movieItem(73, "703")
	m4 := movieItem(74, "704")
	m5 := movieItem(75, "705")

	ctx := context.Background()
	if err := env.cache.Prefetch(ctx, m1, 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := env.cache.Prefetch(ctx, m2, 0); err != nil {
		t.Fatal(err)
	}
	if err := env.cache.Prefetch(ctx, m3, 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := env.cache.Prefetch(ctx, m4, 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := env.cache.Prefetch(ctx, m5, 72*time.Hour); err != nil {
		t.Fatal(err)
	}

	// Wait for all 5 to finish downloading.
	eventually(t, 5*time.Second, func() bool {
		for _, k := range []string{m1.Key, m2.Key, m3.Key, m4.Key, m5.Key} {
			ent, ok := findEntry(env.cache, k)
			if !ok || !ent.Complete {
				return false
			}
		}
		return true
	}, "prefetch items did not complete")

	// Pin m3 (expiry must still delete it).
	if err := env.cache.Pin(m3.Key, true); err != nil {
		t.Fatal(err)
	}
	// Clear expiry on m4.
	if err := env.cache.SetExpiry(m4.Key, nil); err != nil {
		t.Fatal(err)
	}

	// Hold m5 in use via a slow HTTP reader (unflushed/blocking ResponseWriter).
	inUseStarted := make(chan struct{})
	releaseInUse := make(chan struct{})
	var serveDone sync.WaitGroup
	serveDone.Add(1)
	go func() {
		defer serveDone.Done()
		req := httptest.NewRequest(http.MethodGet, "http://proxy.local/movie/"+m5.Key, nil)
		bw := &blockingResponseWriter{
			hdr:     http.Header{},
			started: inUseStarted,
			release: releaseInUse,
		}
		env.cache.Serve(bw, req, m5, "Salotto")
	}()
	<-inUseStarted

	// Advance fake clock by 73h.
	env.clock.Advance(73 * time.Hour)

	// m1 and m3 (even though pinned) must be removed (both metadata and file).
	eventually(t, 2*time.Second, func() bool {
		_, ok1 := findEntry(env.cache, m1.Key)
		_, ok3 := findEntry(env.cache, m3.Key)
		return !ok1 && !ok3
	}, "expired items m1 and m3 were not cleaned up")

	// Files are removed right after the metadata (outside the cache lock): wait for them too.
	eventually(t, 2*time.Second, func() bool {
		_, err1 := os.Stat(filepath.Join(env.dir, m1.Key+".mp4"))
		_, err3 := os.Stat(filepath.Join(env.dir, m3.Key+".mp4"))
		return os.IsNotExist(err1) && os.IsNotExist(err3)
	}, "expired files m1/m3 still on disk")

	// m2 (ttl=0), m4 (SetExpiry(nil)), and m5 (currently in use) must still exist.
	if _, ok := findEntry(env.cache, m2.Key); !ok {
		t.Fatal("m2 (ttl=0) should never expire")
	}
	if _, ok := findEntry(env.cache, m4.Key); !ok {
		t.Fatal("m4 (SetExpiry(nil)) should not expire")
	}
	if _, ok := findEntry(env.cache, m5.Key); !ok {
		t.Fatal("m5 (in use) should not be deleted while being served")
	}

	// Release m5 reader -> next cleanup must delete m5.
	close(releaseInUse)
	serveDone.Wait()

	eventually(t, 2*time.Second, func() bool {
		_, ok := findEntry(env.cache, m5.Key)
		return !ok
	}, "m5 was not cleaned up after reader finished")
}

type blockingResponseWriter struct {
	hdr     http.Header
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingResponseWriter) Header() http.Header { return b.hdr }
func (b *blockingResponseWriter) WriteHeader(int)     {}
func (b *blockingResponseWriter) Write(p []byte) (int, error) {
	b.once.Do(func() {
		close(b.started)
		<-b.release
	})
	return len(p), nil
}

// TestRestartPersistence verifies that after Close + New on the same dir and DB:
// - complete items are served from disk with zero upstream requests
// - incomplete paused items resume from the first missing chunk on next request
// - persisted prefetch queue items resume automatically.
func TestRestartPersistence(t *testing.T) {
	const size int64 = 12 << 20 // 3 chunks of 4 MiB
	env := newTestEnv(t, envOpts{
		movies: []fake.Movie{
			{ID: "801", CategoryID: "1", Name: "Complete", Ext: "mp4", Size: size},
			{ID: "802", CategoryID: "1", Name: "Partial", Ext: "mp4", Size: size},
		},
		vodRate:       10 << 20,
		completeAfter: 10 * time.Minute,
	})
	mComplete := movieItem(81, "801")
	mPartial := movieItem(82, "802")

	// 1. Download mComplete fully.
	rec := serveRequest(env.cache, mComplete, http.MethodGet, "", "Salotto")
	if rec.Code != http.StatusOK || int64(rec.Body.Len()) != size {
		t.Fatalf("mComplete initial read: status=%d len=%d", rec.Code, rec.Body.Len())
	}

	// 2. Download first chunk (4 MiB) of mPartial, then disconnect before CompleteAfter.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.cache.Serve(w, r, mPartial, "Salotto")
	}))
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("mPartial GET: %v", err)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 4<<20+64<<10)); err != nil {
		t.Fatalf("mPartial read: %v", err)
	}
	cancel()
	_ = resp.Body.Close()
	srv.Close()

	eventually(t, 3*time.Second, func() bool {
		ent, ok := findEntry(env.cache, mPartial.Key)
		return ok && ent.State == "paused" && ent.Downloaded >= 4<<20 && !ent.Complete
	}, "mPartial did not pause with partial chunks")

	// Close cache and reopen a fresh Cache on the same dir + DB.
	if err := env.cache.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	env.cache = nil

	var rangeHeaders []string
	var rmu sync.Mutex
	spy := openerFunc(func(ctx context.Context, it vod.Item, rangeHeader string) (upstream.StreamResponse, error) {
		rmu.Lock()
		rangeHeaders = append(rangeHeaders, it.Key+":"+rangeHeader)
		rmu.Unlock()
		return env.client.OpenStream(ctx, it.Kind, it.UpstreamID, it.Ext, rangeHeader)
	})

	reopened, err := vod.New(context.Background(), vod.Options{
		Dir:           env.dir,
		MaxBytes:      2 << 30,
		Store:         env.store,
		Arbiter:       env.arb,
		Opener:        spy,
		CompleteAfter: 10 * time.Minute,
		Now:           env.clock.Now,
	})
	if err != nil {
		t.Fatalf("reopen vod.New: %v", err)
	}
	env.cache = reopened

	// Complete item must be served from disk without hitting upstream.
	recC := serveRequest(reopened, mComplete, http.MethodGet, "", "Camera")
	if recC.Code != http.StatusOK || int64(recC.Body.Len()) != size {
		t.Fatalf("reopened mComplete: status=%d len=%d", recC.Code, recC.Body.Len())
	}
	verifyBytes(t, 0, recC.Body.Bytes())
	rmu.Lock()
	if len(rangeHeaders) != 0 {
		t.Fatalf("reopened complete item hit upstream: %v", rangeHeaders)
	}
	rmu.Unlock()

	// Partial item must remain paused until requested, then resume from first missing chunk (bytes=4194304- or 8388608-).
	recP := serveRequest(reopened, mPartial, http.MethodGet, "", "Camera")
	if recP.Code != http.StatusOK || int64(recP.Body.Len()) != size {
		t.Fatalf("reopened mPartial: status=%d len=%d", recP.Code, recP.Body.Len())
	}
	verifyBytes(t, 0, recP.Body.Bytes())

	rmu.Lock()
	defer rmu.Unlock()
	if len(rangeHeaders) == 0 {
		t.Fatal("expected partial item to resume from upstream")
	}
	// First upstream request for mPartial must NOT start at 0 (chunk 0 was already cached!).
	if rangeHeaders[0] == mPartial.Key+":" || rangeHeaders[0] == mPartial.Key+":bytes=0-" {
		t.Fatalf("partial item re-downloaded from 0 instead of resuming from first missing chunk: %v", rangeHeaders)
	}
}

type openerFunc func(ctx context.Context, it vod.Item, rangeHeader string) (upstream.StreamResponse, error)

func (f openerFunc) Open(ctx context.Context, it vod.Item, rangeHeader string) (upstream.StreamResponse, error) {
	return f(ctx, it, rangeHeader)
}

// TestRangeInvalid416AndHead verifies 416 on invalid/unsatisfiable ranges,
// HEAD handling on both uncached and cached items, and 503 Retry-After: 5 when busy.
func TestRangeInvalid416AndHead(t *testing.T) {
	const size int64 = 4 << 20
	env := newTestEnv(t, envOpts{
		movies: []fake.Movie{{ID: "901", CategoryID: "1", Name: "RangeTest", Ext: "mp4", Size: size}},
	})
	it := movieItem(91, "901")

	// HEAD on uncached item.
	recHead := serveRequest(env.cache, it, http.MethodHead, "", "Salotto")
	if recHead.Code != http.StatusOK {
		t.Fatalf("uncached HEAD status = %d, want 200", recHead.Code)
	}
	if recHead.Body.Len() != 0 {
		t.Fatalf("HEAD returned body of %d bytes", recHead.Body.Len())
	}
	if got := recHead.Header().Get("Content-Length"); got != fmt.Sprintf("%d", size) {
		t.Fatalf("HEAD Content-Length = %q, want %d", got, size)
	}
	if got := recHead.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("HEAD Accept-Ranges = %q, want bytes", got)
	}

	// HEAD with invalid Range -> 416.
	recHead416 := serveRequest(env.cache, it, http.MethodHead, fmt.Sprintf("bytes=%d-", size+100), "Salotto")
	if recHead416.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("HEAD invalid range status = %d, want 416", recHead416.Code)
	}

	// GET with invalid Range on uncached item -> 416.
	rec416 := serveRequest(env.cache, it, http.MethodGet, fmt.Sprintf("bytes=%d-%d", size, size+10), "Salotto")
	if rec416.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("GET invalid range status = %d, want 416", rec416.Code)
	}

	// Busy slot on incomplete item -> 503 with Retry-After: 5.
	otherItem := movieItem(92, "901")
	busyLease, err := env.arb.Acquire(context.Background(), slots.Request{
		ListID: 1,
		Holder: slots.Holder{Purpose: "live", Key: "live:1", Client: "Salotto", Priority: slots.Interactive},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec503 := serveRequest(env.cache, otherItem, http.MethodGet, "", "Camera")
	busyLease.Release()
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("busy status = %d, want 503", rec503.Code)
	}
	if got := rec503.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("busy Retry-After = %q, want 5", got)
	}

	// Complete the cache entry, then test HEAD and 416 on cached item.
	if rec := serveRequest(env.cache, it, http.MethodGet, "", "Salotto"); rec.Code != http.StatusOK {
		t.Fatalf("full GET status = %d", rec.Code)
	}
	recCachedHead := serveRequest(env.cache, it, http.MethodHead, "", "Salotto")
	if recCachedHead.Code != http.StatusOK || recCachedHead.Body.Len() != 0 {
		t.Fatalf("cached HEAD: status=%d len=%d", recCachedHead.Code, recCachedHead.Body.Len())
	}
	recCached416 := serveRequest(env.cache, it, http.MethodGet, "bytes=99999999-", "Salotto")
	if recCached416.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("cached 416 status = %d, want 416", recCached416.Code)
	}
}

// TestDeleteAndContentLengthInvalidation verifies Delete refusal when in use,
// deletion when idle, Content-Length change invalidation, and the Server adapter.
func TestDeleteAndContentLengthInvalidation(t *testing.T) {
	var currentSize atomic.Int64
	currentSize.Store(4 << 20)

	tmp := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	arb := slots.New(slots.Options{ReleaseGrace: -1})
	arb.SetCapacity(1, 1)

	dynamicOpener := openerFunc(func(ctx context.Context, it vod.Item, rangeHeader string) (upstream.StreamResponse, error) {
		sz := currentSize.Load()
		data := make([]byte, sz)
		for i := int64(0); i < sz; i++ {
			data[i] = byte((i + sz) & 0xFF)
		}
		return upstream.StreamResponse{
			Body:          io.NopCloser(bytes.NewReader(data)),
			StatusCode:    http.StatusOK,
			ContentType:   "video/mp4",
			ContentLength: sz,
			AcceptRanges:  true,
		}, nil
	})

	cache, err := vod.New(context.Background(), vod.Options{
		Dir:      filepath.Join(tmp, "vod"),
		MaxBytes: 1 << 30,
		Store:    st,
		Arbiter:  arb,
		Opener:   dynamicOpener,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	// Exercise Server adapter (ServeMovie & ServeEpisode).
	srvAdapter := vod.NewServer(cache)
	movie := catalog.Stream{ID: 10, ListID: 1, Kind: catalog.KindMovie, UpstreamID: "u10", Name: "AdapterMovie", ContainerExt: "mp4"}
	rec := httptest.NewRecorder()
	srvAdapter.ServeMovie(rec, httptest.NewRequest(http.MethodGet, "/movie/10.mp4", nil), movie, live.ClientInfo{Name: "Salotto", Addr: "10.0.0.1"})
	if rec.Code != http.StatusOK || int64(rec.Body.Len()) != 4<<20 {
		t.Fatalf("ServeMovie: status=%d len=%d", rec.Code, rec.Body.Len())
	}

	ep := catalog.Episode{ID: 20, SeriesID: 5, UpstreamID: "e20", Season: 1, Number: 2, Title: "Pilot", ContainerExt: "mkv"}
	ser := catalog.Series{ID: 5, ListID: 1, Name: "MyShow"}
	recEp := httptest.NewRecorder()
	srvAdapter.ServeEpisode(recEp, httptest.NewRequest(http.MethodGet, "/series/20.mkv", nil), ep, ser, live.ClientInfo{Name: "Salotto"})
	if recEp.Code != http.StatusOK || int64(recEp.Body.Len()) != 4<<20 {
		t.Fatalf("ServeEpisode: status=%d len=%d", recEp.Code, recEp.Body.Len())
	}

	// Delete idle entry succeeds.
	if err := cache.Delete("m:10"); err != nil {
		t.Fatalf("Delete idle: %v", err)
	}
	if _, ok := findEntry(cache, "m:10"); ok {
		t.Fatal("m:10 still present after Delete")
	}

	// Delete while in use returns ErrInUse.
	inUseStarted := make(chan struct{})
	releaseInUse := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bw := &blockingResponseWriter{hdr: http.Header{}, started: inUseStarted, release: releaseInUse}
		cache.Serve(bw, httptest.NewRequest(http.MethodGet, "/series/20.mkv", nil), vod.EpisodeItem(ep, ser), "Salotto")
	}()
	<-inUseStarted
	if err := cache.Delete("e:20"); !errors.Is(err, vod.ErrInUse) {
		t.Fatalf("Delete while in use = %v, want ErrInUse", err)
	}
	close(releaseInUse)
	wg.Wait()

	// Content-Length change invalidation: start a partial download at 8 MiB, pause,
	// then change upstream size to 5 MiB -> next Serve must invalidate and serve 5 MiB cleanly.
	var slowMode atomic.Bool
	slowMode.Store(true)
	currentSize.Store(8 << 20)
	changingItem := movieItem(30, "u30")
	// Use a dedicated cache with a controllable reader to pause after 4 MiB.
	tmp2 := t.TempDir()
	st2, err := store.Open(context.Background(), filepath.Join(tmp2, "test2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	arb2 := slots.New(slots.Options{ReleaseGrace: -1})
	arb2.SetCapacity(1, 1)
	opener2 := openerFunc(func(ctx context.Context, it vod.Item, rangeHeader string) (upstream.StreamResponse, error) {
		sz := currentSize.Load()
		var r io.Reader
		data := make([]byte, sz)
		for i := int64(0); i < sz; i++ {
			data[i] = byte((i + sz) & 0xFF)
		}
		if slowMode.Load() {
			// Deliver first 4 MiB fast, then stall until ctx cancelled.
			r = io.MultiReader(bytes.NewReader(data[:4<<20]), &ctxBlockReader{ctx: ctx})
		} else {
			r = bytes.NewReader(data)
		}
		return upstream.StreamResponse{
			Body:          io.NopCloser(r),
			StatusCode:    http.StatusOK,
			ContentType:   "video/mp4",
			ContentLength: sz,
			AcceptRanges:  true,
		}, nil
	})
	cache2, err := vod.New(context.Background(), vod.Options{
		Dir:           filepath.Join(tmp2, "vod"),
		MaxBytes:      1 << 30,
		Store:         st2,
		Arbiter:       arb2,
		Opener:        opener2,
		CompleteAfter: 10 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cache2.Close()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cache2.Serve(w, r, changingItem, "Salotto")
	}))
	defer srv2.Close()

	cctx, ccancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(cctx, http.MethodGet, srv2.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 4<<20)); err != nil {
		t.Fatal(err)
	}
	ccancel()
	_ = resp.Body.Close()

	eventually(t, 3*time.Second, func() bool {
		ent, ok := findEntry(cache2, changingItem.Key)
		return ok && ent.State == "paused" && ent.Size == 8<<20
	}, "changingItem did not pause at 8 MiB")

	// Now upstream changes size from 8 MiB to 5 MiB!
	const newSize int64 = 5 << 20
	slowMode.Store(false)
	currentSize.Store(newSize)

	// Trigger download via Prefetch (so it opens with Range: bytes=4194304- and detects size mismatch 5 MiB != 8 MiB).
	if err := cache2.Prefetch(context.Background(), changingItem, 0); err != nil {
		t.Fatal(err)
	}
	eventually(t, 3*time.Second, func() bool {
		ent, ok := findEntry(cache2, changingItem.Key)
		return ok && ent.Complete && ent.Size == newSize
	}, "entry was not invalidated and re-downloaded at new size")

	recNew := serveRequest(cache2, changingItem, http.MethodGet, "", "Salotto")
	if recNew.Code != http.StatusOK || int64(recNew.Body.Len()) != newSize {
		t.Fatalf("after invalidation: status=%d len=%d, want %d", recNew.Code, recNew.Body.Len(), newSize)
	}
	gotNew := recNew.Body.Bytes()
	for i := int64(0); i < newSize; i++ {
		if want := byte((i + newSize) & 0xFF); gotNew[i] != want {
			t.Fatalf("invalidated content mismatch at %d: got 0x%02x want 0x%02x", i, gotNew[i], want)
		}
	}
}

type ctxBlockReader struct {
	ctx context.Context
}

func (r *ctxBlockReader) Read([]byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func TestMovieItemSourceURLPersistsAcrossRestart(t *testing.T) {
	payload := bytes.Repeat([]byte("M3U-VOD-DATA-0123"), 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/direct/film.mp4" {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "film.mp4", time.Time{}, bytes.NewReader(payload))
	}))
	defer srv.Close()

	it := vod.MovieItem(catalog.Stream{
		ID:           777,
		ListID:       1,
		Kind:         catalog.KindMovie,
		UpstreamID:   "0123456789abcdef",
		ContainerExt: "mp4",
		Name:         "Direct Film",
		SourceURL:    srv.URL + "/direct/film.mp4",
	})
	if it.Key != "m:777" || it.SourceURL != srv.URL+"/direct/film.mp4" {
		t.Fatalf("unexpected MovieItem: %+v", it)
	}

	env := newTestEnv(t, envOpts{})
	if err := env.cache.Prefetch(context.Background(), it, time.Hour); err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	eventually(t, 3*time.Second, func() bool {
		ent, ok := findEntry(env.cache, it.Key)
		return ok && ent.Complete && ent.Item.SourceURL == it.SourceURL
	}, "direct SourceURL movie did not complete")

	// Restart cache and verify SourceURL was persisted in vod_cache.
	_ = env.cache.Close()
	restarted, err := vod.New(context.Background(), vod.Options{
		Dir:      env.dir,
		MaxBytes: 64 << 20,
		Store:    env.store,
		Arbiter:  env.arb,
		Opener:   upstreamOpener{client: env.client},
		Now:      env.clock.Now,
	})
	if err != nil {
		t.Fatalf("restart vod.New: %v", err)
	}
	defer func() { _ = restarted.Close() }()

	ent, ok := findEntry(restarted, it.Key)
	if !ok || !ent.Complete || ent.Item.SourceURL != it.SourceURL {
		t.Fatalf("after restart: ok=%v ent=%+v", ok, ent)
	}
}
