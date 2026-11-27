package catalogsync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func startFakeServer(t *testing.T, opt fake.Options) (*fake.Server, string) {
	t.Helper()
	srv := fake.New(fake.DefaultCatalog(), opt)
	baseURL := srv.Start()
	t.Cleanup(srv.Close)
	return srv, baseURL
}

func newBufferLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestSyncPopulatesStoreAndCapacity(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	arb := slots.New(slots.Options{})

	_, baseURL := startFakeServer(t, fake.Options{
		Username: "demo_user",
		Password: "demo_password_123",
		MaxConns: 3,
	})

	listID, err := st.CreateList(ctx, catalog.List{
		Name:     "A",
		BaseURL:  baseURL,
		Username: "demo_user",
		Password: "demo_password_123",
		MaxConns: 0, // use upstream max_connections (3)
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}

	var logBuf bytes.Buffer
	syncer := New(Options{
		Store:   st,
		Arbiter: arb,
		Logger:  newBufferLogger(&logBuf),
	})

	if err := syncer.SyncNow(ctx, listID); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}

	// Verify catalog populated from DefaultCatalog (20 live, 20 movies, 3 series).
	live, err := st.Streams(ctx, store.StreamFilter{ListIDs: []catalog.ListID{listID}, Kind: catalog.KindLive})
	if err != nil {
		t.Fatalf("Streams live: %v", err)
	}
	if len(live) != 20 {
		t.Fatalf("expected 20 live streams, got %d", len(live))
	}
	movies, err := st.Streams(ctx, store.StreamFilter{ListIDs: []catalog.ListID{listID}, Kind: catalog.KindMovie})
	if err != nil {
		t.Fatalf("Streams movies: %v", err)
	}
	if len(movies) != 20 {
		t.Fatalf("expected 20 movies, got %d", len(movies))
	}
	series, err := st.SeriesList(ctx, store.SeriesFilter{ListIDs: []catalog.ListID{listID}})
	if err != nil {
		t.Fatalf("SeriesList: %v", err)
	}
	if len(series) != 3 {
		t.Fatalf("expected 3 series, got %d", len(series))
	}

	// Verify arbiter capacity from upstream account info.
	if got := arb.Capacity(listID); got != 3 {
		t.Fatalf("arbiter capacity = %d, want 3", got)
	}

	// Verify Status() reflects success and account info.
	statuses := syncer.Status()
	if len(statuses) != 1 {
		t.Fatalf("Status() len = %d, want 1", len(statuses))
	}
	ls := statuses[0]
	if ls.ListID != listID || ls.Running || ls.LastError != "" || ls.LastRun.IsZero() || ls.Account == nil {
		t.Fatalf("unexpected ListStatus: %+v", ls)
	}
	if ls.Account.MaxConnections != 3 {
		t.Fatalf("Account.MaxConnections = %d, want 3", ls.Account.MaxConnections)
	}
	if ls.LastStats.Added == 0 {
		t.Fatalf("expected LastStats.Added > 0, got %+v", ls.LastStats)
	}

	// Verify List.MaxConns override wins over upstream max_connections.
	l, err := st.GetList(ctx, listID)
	if err != nil {
		t.Fatalf("GetList: %v", err)
	}
	l.MaxConns = 2
	if err := st.UpdateList(ctx, l); err != nil {
		t.Fatalf("UpdateList: %v", err)
	}
	if err := syncer.SyncNow(ctx, listID); err != nil {
		t.Fatalf("second SyncNow: %v", err)
	}
	if got := arb.Capacity(listID); got != 2 {
		t.Fatalf("arbiter capacity after override = %d, want 2", got)
	}

	// Ensure password never appears in logs.
	if strings.Contains(logBuf.String(), "demo_password_123") {
		t.Fatalf("password leaked into logs: %s", logBuf.String())
	}
}

func TestSyncAuthErrorMarksListAndRedactsPassword(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	arb := slots.New(slots.Options{})

	srv, baseURL := startFakeServer(t, fake.Options{
		Username: "real_user",
		Password: "real_password",
		MaxConns: 1,
	})

	const wrongPass = "super_secret_wrong_pass"
	listID, err := st.CreateList(ctx, catalog.List{
		Name:     "A",
		BaseURL:  baseURL,
		Username: "real_user",
		Password: wrongPass,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}

	var logBuf bytes.Buffer
	syncer := New(Options{
		Store:   st,
		Arbiter: arb,
		Logger:  newBufferLogger(&logBuf),
	})

	err = syncer.SyncNow(ctx, listID)
	if err == nil {
		t.Fatal("expected auth error, got nil")
	}
	if !errors.Is(err, upstream.ErrAuth) {
		t.Fatalf("expected ErrAuth, got %v", err)
	}
	if strings.Contains(err.Error(), wrongPass) {
		t.Fatalf("password leaked in returned error: %q", err.Error())
	}

	// Must not proceed past AccountInfo (only 1 request to player_api.php).
	if got := srv.Requests("/player_api.php"); got != 1 {
		t.Fatalf("expected only 1 player_api.php request on ErrAuth, got %d", got)
	}
	if got := srv.Requests("/get.php"); got != 0 {
		t.Fatalf("expected 0 get.php requests on ErrAuth, got %d", got)
	}

	// Check DB LastError.
	l, err := st.GetList(ctx, listID)
	if err != nil {
		t.Fatalf("GetList: %v", err)
	}
	if l.LastError == "" {
		t.Fatal("expected store List.LastError to be non-empty")
	}
	if strings.Contains(l.LastError, wrongPass) {
		t.Fatalf("password leaked in store LastError: %q", l.LastError)
	}

	// Check Status() LastError.
	statuses := syncer.Status()
	if len(statuses) != 1 || statuses[0].LastError == "" {
		t.Fatalf("expected Status().LastError to be non-empty, got %+v", statuses)
	}
	if strings.Contains(statuses[0].LastError, wrongPass) {
		t.Fatalf("password leaked in Status().LastError: %q", statuses[0].LastError)
	}
	if strings.Contains(logBuf.String(), wrongPass) {
		t.Fatalf("password leaked in logs: %s", logBuf.String())
	}
}

type blockingUpstream struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingUpstream) AccountInfo(ctx context.Context) (upstream.AccountInfo, error) {
	close(b.started)
	select {
	case <-b.release:
		return upstream.AccountInfo{MaxConnections: 1}, nil
	case <-ctx.Done():
		return upstream.AccountInfo{}, ctx.Err()
	}
}

func (b *blockingUpstream) Snapshot(context.Context) (catalog.Snapshot, error) {
	return catalog.Snapshot{}, nil
}

func (b *blockingUpstream) SnapshotFromM3U(context.Context) (catalog.Snapshot, error) {
	return catalog.Snapshot{}, nil
}

func (b *blockingUpstream) SeriesInfo(context.Context, string) ([]catalog.SnapEpisode, json.RawMessage, error) {
	return nil, nil, nil
}

func (b *blockingUpstream) VODInfo(context.Context, string) (json.RawMessage, error) {
	return nil, nil
}

func TestSyncNowWhileRunningReturnsErrSyncRunning(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	listID, err := st.CreateList(ctx, catalog.List{
		Name:     "A",
		BaseURL:  "http://provider.invalid",
		Username: "u",
		Password: "p",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}

	bu := &blockingUpstream{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	syncer := New(Options{
		Store: st,
		Factory: func(catalog.List) Upstream {
			return bu
		},
	})

	done := make(chan error, 1)
	go func() {
		done <- syncer.SyncNow(ctx, listID)
	}()

	<-bu.started

	if err := syncer.SyncNow(ctx, listID); !errors.Is(err, ErrSyncRunning) {
		t.Fatalf("concurrent SyncNow err = %v, want ErrSyncRunning", err)
	}

	// Status should report Running == true while in flight.
	statuses := syncer.Status()
	if len(statuses) != 1 || !statuses[0].Running {
		t.Fatalf("expected Running=true in Status(), got %+v", statuses)
	}

	close(bu.release)
	if err := <-done; err != nil {
		t.Fatalf("first SyncNow failed: %v", err)
	}
}

func TestSeriesInfoConcurrentSingleflightAndStaleWhileError(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	srv, baseURL := startFakeServer(t, fake.Options{
		Username: "u",
		Password: "p",
		MaxConns: 1,
	})

	// Wrap fake server to count get_series_info requests specifically and add a tiny delay
	// so concurrent goroutines reliably overlap in flight.
	var seriesInfoHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/player_api.php" && r.URL.Query().Get("action") == "get_series_info" {
			seriesInfoHits.Add(1)
			time.Sleep(50 * time.Millisecond)
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	defer proxy.Close()
	_ = baseURL

	listID, err := st.CreateList(ctx, catalog.List{
		Name:     "A",
		BaseURL:  proxy.URL,
		Username: "u",
		Password: "p",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}

	var mu sync.Mutex
	currentTime := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	syncer := New(Options{
		Store:   st,
		InfoTTL: 24 * time.Hour,
	})
	syncer.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return currentTime
	}

	if err := syncer.SyncNow(ctx, listID); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}

	seriesList, err := st.SeriesList(ctx, store.SeriesFilter{ListIDs: []catalog.ListID{listID}})
	if err != nil || len(seriesList) == 0 {
		t.Fatalf("SeriesList: %v (len=%d)", err, len(seriesList))
	}
	targetSeriesID := seriesList[0].ID

	// 10 concurrent SeriesInfo requests -> 1 upstream get_series_info call.
	const workers = 10
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	epCounts := make(chan int, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			eps, raw, err := syncer.SeriesInfo(ctx, targetSeriesID)
			if err != nil {
				errs <- err
				return
			}
			if len(raw) == 0 {
				errs <- errors.New("empty raw JSON")
				return
			}
			epCounts <- len(eps)
		}()
	}
	wg.Wait()
	close(errs)
	close(epCounts)

	for err := range errs {
		t.Fatalf("concurrent SeriesInfo error: %v", err)
	}
	for c := range epCounts {
		if c != 4 {
			t.Fatalf("expected 4 episodes, got %d", c)
		}
	}
	if got := seriesInfoHits.Load(); got != 1 {
		t.Fatalf("expected 1 get_series_info request, got %d", got)
	}

	// Subsequent call within TTL must hit cache without calling upstream.
	eps, raw, err := syncer.SeriesInfo(ctx, targetSeriesID)
	if err != nil {
		t.Fatalf("cached SeriesInfo: %v", err)
	}
	if len(eps) != 4 || len(raw) == 0 {
		t.Fatalf("unexpected cached SeriesInfo: eps=%d raw=%d", len(eps), len(raw))
	}
	if got := seriesInfoHits.Load(); got != 1 {
		t.Fatalf("expected still 1 get_series_info request after cache hit, got %d", got)
	}

	// Expire cache (advance clock > 24h) and take upstream down -> stale-while-error.
	mu.Lock()
	currentTime = currentTime.Add(25 * time.Hour)
	mu.Unlock()
	proxy.Close()

	staleEps, staleRaw, err := syncer.SeriesInfo(ctx, targetSeriesID)
	if err != nil {
		t.Fatalf("stale-while-error SeriesInfo failed: %v", err)
	}
	if len(staleEps) != 4 || !bytes.Equal(staleRaw, raw) {
		t.Fatalf("stale response mismatch: eps=%d", len(staleEps))
	}
}

func TestVODInfoCacheAndStaleWhileError(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	srv, _ := startFakeServer(t, fake.Options{
		Username: "u",
		Password: "p",
		MaxConns: 1,
	})

	var vodHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/player_api.php" && r.URL.Query().Get("action") == "get_vod_info" {
			vodHits.Add(1)
			time.Sleep(30 * time.Millisecond)
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	defer proxy.Close()

	listID, err := st.CreateList(ctx, catalog.List{
		Name:     "A",
		BaseURL:  proxy.URL,
		Username: "u",
		Password: "p",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}

	var mu sync.Mutex
	currentTime := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	syncer := New(Options{
		Store:   st,
		InfoTTL: 1 * time.Hour,
	})
	syncer.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return currentTime
	}

	if err := syncer.SyncNow(ctx, listID); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}

	movies, err := st.Streams(ctx, store.StreamFilter{ListIDs: []catalog.ListID{listID}, Kind: catalog.KindMovie})
	if err != nil || len(movies) == 0 {
		t.Fatalf("Streams movie: %v", err)
	}
	movieID := movies[0].ID

	// Concurrent VODInfo calls -> 1 upstream call.
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, err := syncer.VODInfo(ctx, movieID)
			if err != nil {
				errs <- err
				return
			}
			if !json.Valid(raw) {
				errs <- errors.New("invalid json")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent VODInfo error: %v", err)
	}
	if got := vodHits.Load(); got != 1 {
		t.Fatalf("expected 1 get_vod_info call, got %d", got)
	}

	// Expire cache and stop server -> stale-while-error.
	mu.Lock()
	currentTime = currentTime.Add(2 * time.Hour)
	mu.Unlock()
	proxy.Close()

	stale, err := syncer.VODInfo(ctx, movieID)
	if err != nil {
		t.Fatalf("stale VODInfo failed: %v", err)
	}
	if !json.Valid(stale) || len(stale) == 0 {
		t.Fatalf("invalid stale VODInfo: %q", string(stale))
	}
}

type fallbackUpstream struct {
	snapErr   error
	m3uCalled int
	m3uSnap   catalog.Snapshot
}

func (f *fallbackUpstream) AccountInfo(context.Context) (upstream.AccountInfo, error) {
	return upstream.AccountInfo{MaxConnections: 1}, nil
}

func (f *fallbackUpstream) Snapshot(context.Context) (catalog.Snapshot, error) {
	return catalog.Snapshot{}, f.snapErr
}

func (f *fallbackUpstream) SnapshotFromM3U(context.Context) (catalog.Snapshot, error) {
	f.m3uCalled++
	return f.m3uSnap, nil
}

func (f *fallbackUpstream) SeriesInfo(context.Context, string) ([]catalog.SnapEpisode, json.RawMessage, error) {
	return nil, nil, nil
}

func (f *fallbackUpstream) VODInfo(context.Context, string) (json.RawMessage, error) {
	return nil, nil
}

func TestSnapshotFallbackToM3U(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	listID, err := st.CreateList(ctx, catalog.List{
		Name:     "A",
		BaseURL:  "http://provider.invalid",
		Username: "u",
		Password: "p",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}

	t.Run("non-network error falls back to M3U", func(t *testing.T) {
		fu := &fallbackUpstream{
			snapErr: &upstream.StatusError{Code: 500, URL: "http://provider.invalid/player_api.php"},
			m3uSnap: catalog.Snapshot{
				Categories: []catalog.SnapCategory{{Kind: catalog.KindLive, UpstreamID: "c1", Name: "News"}},
				Streams:    []catalog.SnapStream{{Kind: catalog.KindLive, UpstreamID: "101", CategoryUpstreamID: "c1", Name: "Rai 1"}},
			},
		}
		syncer := New(Options{
			Store:   st,
			Factory: func(catalog.List) Upstream { return fu },
		})
		if err := syncer.SyncNow(ctx, listID); err != nil {
			t.Fatalf("SyncNow with M3U fallback failed: %v", err)
		}
		if fu.m3uCalled != 1 {
			t.Fatalf("expected SnapshotFromM3U to be called once, got %d", fu.m3uCalled)
		}
		streams, err := st.Streams(ctx, store.StreamFilter{ListIDs: []catalog.ListID{listID}})
		if err != nil || len(streams) != 1 {
			t.Fatalf("expected 1 stream from M3U fallback, got %d (err=%v)", len(streams), err)
		}
	})

	t.Run("network error does not fall back to M3U", func(t *testing.T) {
		fu := &fallbackUpstream{
			snapErr: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
		}
		syncer := New(Options{
			Store:   st,
			Factory: func(catalog.List) Upstream { return fu },
		})
		if err := syncer.SyncNow(ctx, listID); err == nil {
			t.Fatal("expected error on network failure")
		}
		if fu.m3uCalled != 0 {
			t.Fatalf("expected SnapshotFromM3U not to be called on network error, got %d", fu.m3uCalled)
		}
	})
}

func TestRetryBackoffSchedule(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	listID, err := st.CreateList(ctx, catalog.List{
		Name:     "A",
		BaseURL:  "http://provider.invalid",
		Username: "u",
		Password: "p",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}

	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	syncer := New(Options{
		Store:    st,
		Interval: 6 * time.Hour,
		Factory: func(catalog.List) Upstream {
			return &fallbackUpstream{
				snapErr: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("unreachable")},
			}
		},
	})
	syncer.now = func() time.Time { return now }

	wantDelays := []time.Duration{
		1 * time.Minute,
		5 * time.Minute,
		15 * time.Minute,
		6 * time.Hour,
		6 * time.Hour,
	}
	for i, want := range wantDelays {
		_ = syncer.SyncNow(ctx, listID)
		statuses := syncer.Status()
		if len(statuses) != 1 {
			t.Fatalf("step %d: expected 1 status", i)
		}
		got := statuses[0].NextRun.Sub(now)
		if got != want {
			t.Fatalf("failure %d: next run delay = %s, want %s", i+1, got, want)
		}
	}
}

func TestRunSchedulesEnabledListsAndStopsOnCancel(t *testing.T) {
	st := openTestStore(t)
	_, baseURL := startFakeServer(t, fake.Options{
		Username: "u",
		Password: "p",
		MaxConns: 1,
	})

	enabledID, err := st.CreateList(context.Background(), catalog.List{
		Name:     "A",
		BaseURL:  baseURL,
		Username: "u",
		Password: "p",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("CreateList enabled: %v", err)
	}
	disabledID, err := st.CreateList(context.Background(), catalog.List{
		Name:     "B",
		BaseURL:  baseURL,
		Username: "u",
		Password: "p",
		Enabled:  false,
	})
	if err != nil {
		t.Fatalf("CreateList disabled: %v", err)
	}

	syncer := New(Options{
		Store:    st,
		Interval: 1 * time.Hour,
	})
	syncer.initialJitterMax = 0
	syncer.pollInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- syncer.Run(ctx)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		l, err := st.GetList(context.Background(), enabledID)
		if err == nil && !l.SyncedAt.IsZero() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	if err := <-runDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v, want context.Canceled", err)
	}

	enabledList, err := st.GetList(context.Background(), enabledID)
	if err != nil || enabledList.SyncedAt.IsZero() {
		t.Fatalf("expected enabled list to be synced, got %+v (err=%v)", enabledList, err)
	}
	disabledList, err := st.GetList(context.Background(), disabledID)
	if err != nil || !disabledList.SyncedAt.IsZero() {
		t.Fatalf("expected disabled list NOT to be synced, got %+v (err=%v)", disabledList, err)
	}
}

func TestBootstrapListAndProfiles(t *testing.T) {
	ctx := context.Background()

	t.Run("get.php URL and idempotency", func(t *testing.T) {
		st := openTestStore(t)
		listURL := "http://h/get.php?username=u&password=p&type=m3u_plus&output=ts"

		if err := Bootstrap(ctx, st, listURL, ""); err != nil {
			t.Fatalf("Bootstrap 1: %v", err)
		}
		if err := Bootstrap(ctx, st, listURL, ""); err != nil {
			t.Fatalf("Bootstrap 2: %v", err)
		}

		lists, err := st.Lists(ctx)
		if err != nil {
			t.Fatalf("Lists: %v", err)
		}
		if len(lists) != 1 {
			t.Fatalf("expected 1 list, got %d", len(lists))
		}
		l := lists[0]
		if l.Name != "A" || l.BaseURL != "http://h" || l.Username != "u" || l.Password != "p" || !l.Enabled {
			t.Fatalf("unexpected bootstrapped list: %+v (user=%q pass=%q)", l, l.Username, l.Password)
		}
	})

	t.Run("shorthand host/user/pass URL", func(t *testing.T) {
		st := openTestStore(t)
		if err := Bootstrap(ctx, st, "http://provider.invalid:8080/alice/secretpass", ""); err != nil {
			t.Fatalf("Bootstrap shorthand: %v", err)
		}
		lists, err := st.Lists(ctx)
		if err != nil || len(lists) != 1 {
			t.Fatalf("Lists: %v (len=%d)", err, len(lists))
		}
		l := lists[0]
		if l.BaseURL != "http://provider.invalid:8080" || l.Username != "alice" || l.Password != "secretpass" {
			t.Fatalf("unexpected list: base=%q user=%q pass=%q", l.BaseURL, l.Username, l.Password)
		}
	})

	t.Run("profiles with all lists and idempotency", func(t *testing.T) {
		st := openTestStore(t)
		l1, err := st.CreateList(ctx, catalog.List{Name: "A", BaseURL: "http://a.invalid", Username: "u1", Password: "p1", Enabled: true})
		if err != nil {
			t.Fatalf("CreateList 1: %v", err)
		}
		l2, err := st.CreateList(ctx, catalog.List{Name: "B", BaseURL: "http://b.invalid", Username: "u2", Password: "p2", Enabled: true})
		if err != nil {
			t.Fatalf("CreateList 2: %v", err)
		}

		spec := "Salotto:salotto:a,Camera:camera:b"
		if err := Bootstrap(ctx, st, "", spec); err != nil {
			t.Fatalf("Bootstrap profiles 1: %v", err)
		}
		if err := Bootstrap(ctx, st, "", spec); err != nil {
			t.Fatalf("Bootstrap profiles 2: %v", err)
		}

		profiles, err := st.Profiles(ctx)
		if err != nil {
			t.Fatalf("Profiles: %v", err)
		}
		if len(profiles) != 2 {
			t.Fatalf("expected 2 profiles, got %d", len(profiles))
		}
		for i, want := range []struct {
			name, user, pass string
		}{
			{"Salotto", "salotto", "a"},
			{"Camera", "camera", "b"},
		} {
			p := profiles[i]
			if p.Name != want.name || p.Username != want.user || p.Password != want.pass || !p.Enabled {
				t.Fatalf("profile %d mismatch: %+v", i, p)
			}
			if len(p.ListIDs) != 2 || p.ListIDs[0] != l1 || p.ListIDs[1] != l2 {
				t.Fatalf("profile %d ListIDs = %v, want [%d %d]", i, p.ListIDs, l1, l2)
			}
		}
	})

	t.Run("malformed profile entry without password does not leak other passwords", func(t *testing.T) {
		st := openTestStore(t)
		const secretA = "SuperSecretPassAlpha99"
		cases := []string{
			fmt.Sprintf("Salotto:salotto:%s,Camera:camera", secretA),
			fmt.Sprintf("Salotto:salotto:%s,Camera:camera:", secretA),
		}
		for _, spec := range cases {
			err := Bootstrap(ctx, st, "", spec)
			if err == nil {
				t.Fatalf("Bootstrap(%q) expected error, got nil", spec)
			}
			if strings.Contains(err.Error(), secretA) {
				t.Fatalf("Bootstrap error leaked another entry's password: %q", err.Error())
			}
		}
		profiles, err := st.Profiles(ctx)
		if err != nil {
			t.Fatalf("Profiles: %v", err)
		}
		if len(profiles) != 0 {
			t.Fatalf("expected 0 profiles created on malformed spec, got %d", len(profiles))
		}
	})

	t.Run("plain M3U URLs create ListM3U", func(t *testing.T) {
		cases := []string{
			"http://m3u.example.invalid/playlist.m3u8",
			"https://m3u.example.invalid/iptv/playlist.m3u",
			"http://m3u.example.invalid/fakeuser/fakepass/playlist.m3u8",
			"http://m3u.example.invalid/playlist?token=fakesecret",
			"http://m3u.example.invalid/live-channels",
		}
		for _, u := range cases {
			st := openTestStore(t)
			if err := Bootstrap(ctx, st, u, ""); err != nil {
				t.Fatalf("Bootstrap(%q): %v", u, err)
			}
			lists, err := st.Lists(ctx)
			if err != nil || len(lists) != 1 {
				t.Fatalf("Lists(%q): %v (len=%d)", u, err, len(lists))
			}
			l := lists[0]
			if l.Kind != catalog.ListM3U || l.PlaylistURL != u || l.MaxConns != 1 || !l.Enabled {
				t.Fatalf("Bootstrap(%q) = %+v, want ListM3U with PlaylistURL=%q MaxConns=1", u, l, u)
			}
		}
	})
}

func TestSyncM3UListSetsEPGURLAndNoWarnOnErrNotSupported(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	arb := slots.New(slots.Options{})

	var playerAPIHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/player_api.php" {
			playerAPIHits.Add(1)
			http.Error(w, "unexpected player_api call", http.StatusInternalServerError)
			return
		}
		if r.URL.Path == "/playlist.m3u8" {
			_, _ = io.WriteString(w, "#EXTM3U url-tvg=\"http://epg.example.invalid/tv.xml\"\n"+
				"#EXTINF:-1 tvg-id=\"rai1.it\" group-title=\"Italia\",Rai 1\n"+
				"http://cdn.example.invalid/live/101.ts\n"+
				"#EXTINF:-1 group-title=\"Cinema\",Film Demo\n"+
				"http://cdn.example.invalid/movie/201.mp4\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	listID, err := st.CreateList(ctx, catalog.List{
		Name:        "Plain",
		Kind:        catalog.ListM3U,
		PlaylistURL: srv.URL + "/playlist.m3u8",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}

	var logBuf bytes.Buffer
	syncer := New(Options{
		Store:   st,
		Arbiter: arb,
		Logger:  newBufferLogger(&logBuf),
	})

	if err := syncer.SyncNow(ctx, listID); err != nil {
		t.Fatalf("SyncNow M3U: %v", err)
	}
	if playerAPIHits.Load() != 0 {
		t.Fatalf("player_api hits = %d, want 0", playerAPIHits.Load())
	}
	if got := arb.Capacity(listID); got != 1 {
		t.Fatalf("arbiter capacity = %d, want 1", got)
	}

	l, err := st.GetList(ctx, listID)
	if err != nil {
		t.Fatalf("GetList: %v", err)
	}
	if l.EPGURL != "http://epg.example.invalid/tv.xml" {
		t.Fatalf("EPGURL = %q, want http://epg.example.invalid/tv.xml", l.EPGURL)
	}

	// Explicit EPGURL must not be overwritten by url-tvg on subsequent syncs.
	if err := st.SetListEPGURL(ctx, listID, "http://custom.example.invalid/guide.xml"); err != nil {
		t.Fatalf("SetListEPGURL: %v", err)
	}
	if err := syncer.SyncNow(ctx, listID); err != nil {
		t.Fatalf("second SyncNow: %v", err)
	}
	l, _ = st.GetList(ctx, listID)
	if l.EPGURL != "http://custom.example.invalid/guide.xml" {
		t.Fatalf("custom EPGURL overwritten: %q", l.EPGURL)
	}

	// VODInfo on an M3U movie returns ErrNotSupported without logging WARN.
	movies, err := st.Streams(ctx, store.StreamFilter{ListIDs: []catalog.ListID{listID}, Kind: catalog.KindMovie})
	if err != nil || len(movies) != 1 {
		t.Fatalf("Streams movie: %v (len=%d)", err, len(movies))
	}
	logBuf.Reset()
	if _, err := syncer.VODInfo(ctx, movies[0].ID); !errors.Is(err, upstream.ErrNotSupported) {
		t.Fatalf("VODInfo = %v, want ErrNotSupported", err)
	}
	if strings.Contains(logBuf.String(), "level=WARN") {
		t.Fatalf("expected no WARN logs on ErrNotSupported, got: %s", logBuf.String())
	}
}
