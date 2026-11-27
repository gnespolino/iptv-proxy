package health

import (
	"context"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedStream(t *testing.T, st *store.Store, listName, streamName string) int64 {
	t.Helper()
	ctx := context.Background()
	listID, err := st.CreateList(ctx, catalog.List{
		Name:     listName,
		BaseURL:  "http://provider.invalid:8080",
		Username: "u",
		Password: "p",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("create list: %v", err)
	}
	_, err = st.ApplySnapshot(ctx, listID, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "100", Name: streamName},
		},
	})
	if err != nil {
		t.Fatalf("apply snapshot: %v", err)
	}
	streams, err := st.Streams(ctx, store.StreamFilter{ListIDs: []catalog.ListID{listID}})
	if err != nil || len(streams) == 0 {
		t.Fatalf("list streams: %v (len=%d)", err, len(streams))
	}
	return streams[0].ID
}

func TestSyntheticFiveSecondBursts(t *testing.T) {
	st := openTestStore(t)
	streamID := seedStream(t, st, "Main", "Sky Sport 1")

	base := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	now := base
	clock := func() time.Time { return now }

	reg := prometheus.NewRegistry()
	rec := NewRecorder(st, reg, clock)

	rec.SessionStarted(streamID)
	// Simulate 100 seconds with a burst every 5 seconds (20 bursts total, 80 zero-byte seconds).
	for sec := 0; sec < 100; sec += 5 {
		tBurst := base.Add(time.Duration(sec) * time.Second)
		now = tBurst
		rec.UpstreamBytes(streamID, 65536, tBurst)
		// Second packet in the same 1-second window.
		rec.UpstreamBytes(streamID, 65536, tBurst.Add(100*time.Millisecond))
	}
	now = base.Add(100 * time.Second)
	rec.SessionEnded(streamID, "linger")

	summary, err := rec.Summary(context.Background(), base.Add(-time.Hour))
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if len(summary) != 1 {
		t.Fatalf("Summary len = %d, want 1", len(summary))
	}
	ch := summary[0]
	if ch.StreamID != streamID {
		t.Errorf("StreamID = %d, want %d", ch.StreamID, streamID)
	}
	if ch.Name != "Sky Sport 1" {
		t.Errorf("Name = %q, want %q", ch.Name, "Sky Sport 1")
	}
	if ch.Sessions != 1 {
		t.Errorf("Sessions = %d, want 1", ch.Sessions)
	}
	if math.Abs(ch.ZeroSecondsPct-80.0) > 5.0 {
		t.Errorf("ZeroSecondsPct = %.2f%%, want 80%% ±5%%", ch.ZeroSecondsPct)
	}
	if ch.MaxGap < 4800*time.Millisecond || ch.MaxGap > 5200*time.Millisecond {
		t.Errorf("MaxGap = %v, want ~5s", ch.MaxGap)
	}
	if ch.Score != ScorePoor {
		t.Errorf("Score = %q, want %q", ch.Score, ScorePoor)
	}
}

func TestSmoothSessionAndScoring(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	listID, err := st.CreateList(ctx, catalog.List{
		Name:     "Main",
		BaseURL:  "http://provider.invalid:8080",
		Username: "u",
		Password: "p",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("create list: %v", err)
	}
	if _, err := st.ApplySnapshot(ctx, listID, catalog.Snapshot{
		Streams: []catalog.SnapStream{
			{Kind: catalog.KindLive, UpstreamID: "1", Name: "Rai 1"},
			{Kind: catalog.KindLive, UpstreamID: "2", Name: "Channel Unstable"},
			{Kind: catalog.KindLive, UpstreamID: "3", Name: "Channel Poor"},
		},
	}); err != nil {
		t.Fatalf("apply snapshot: %v", err)
	}
	streams, err := st.Streams(ctx, store.StreamFilter{ListIDs: []catalog.ListID{listID}})
	if err != nil || len(streams) != 3 {
		t.Fatalf("streams: %v (len=%d)", err, len(streams))
	}
	byName := map[string]int64{}
	for _, s := range streams {
		byName[s.Name] = s.ID
	}

	base := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	now := base
	rec := NewRecorder(st, nil, func() time.Time { return now })

	// 1. Smooth channel ("ok"): continuous data every 500ms for 60s.
	okID := byName["Rai 1"]
	rec.SessionStarted(okID)
	for ms := 0; ms < 60000; ms += 500 {
		tAt := base.Add(time.Duration(ms) * time.Millisecond)
		now = tAt
		rec.UpstreamBytes(okID, 32768, tAt)
	}
	now = base.Add(60 * time.Second)
	rec.SessionEnded(okID, "linger")

	// 2. Unstable channel ("instabile"): 4s max gap, 0 reconnects, low zero pct over 100s.
	unstID := byName["Channel Unstable"]
	tStart := base.Add(2 * time.Minute)
	now = tStart
	rec.SessionStarted(unstID)
	for sec := 0; sec < 100; sec++ {
		if sec >= 20 && sec <= 23 {
			continue // 4-second pause (buckets 20,21,22,23 empty -> gap 5s? wait: 19->24 is 5s, 19->23 is 4s)
		}
		tAt := tStart.Add(time.Duration(sec) * time.Second)
		now = tAt
		rec.UpstreamBytes(unstID, 16384, tAt)
	}
	now = tStart.Add(100 * time.Second)
	rec.SessionEnded(unstID, "linger")

	// 3. Poor channel ("pessimo"): 3 reconnects in 1 hour (3/h > 2/h) and a 10s stall.
	poorID := byName["Channel Poor"]
	tStart = base.Add(10 * time.Minute)
	now = tStart
	rec.SessionStarted(poorID)
	rec.UpstreamBytes(poorID, 16384, tStart)
	rec.Reconnect(poorID, "stall")
	rec.Reconnect(poorID, "eof")
	rec.Reconnect(poorID, "eof")
	rec.SubscriberOverrun(poorID)
	now = tStart.Add(time.Hour)
	rec.UpstreamBytes(poorID, 16384, tStart.Add(10*time.Second))
	rec.SessionEnded(poorID, "linger")

	summary, err := rec.Summary(ctx, base.Add(-time.Hour))
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if len(summary) != 3 {
		t.Fatalf("Summary len = %d, want 3", len(summary))
	}
	// Ranked worst-first: pessimo, instabile, ok.
	if summary[0].StreamID != poorID || summary[0].Score != ScorePoor {
		t.Errorf("summary[0] = %+v, want poor (%d)", summary[0], poorID)
	}
	if summary[1].StreamID != unstID || summary[1].Score != ScoreUnstable {
		t.Errorf("summary[1] = %+v, want instabile (%d)", summary[1], unstID)
	}
	if summary[2].StreamID != okID || summary[2].Score != ScoreOK {
		t.Errorf("summary[2] = %+v, want ok (%d)", summary[2], okID)
	}
	if summary[2].ZeroSecondsPct != 0 {
		t.Errorf("ok channel ZeroSecondsPct = %.2f, want 0", summary[2].ZeroSecondsPct)
	}
}

func TestPeriodicFlushAndRetention(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	streamID := seedStream(t, st, "Main", "Long Channel")

	base := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	curTime := base
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curTime
	}

	// Insert an old record (>90 days ago) that must be pruned by Run().
	oldTS := base.Add(-91 * 24 * time.Hour).UnixNano()
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO stream_health (stream_id, started_at, duration_ns, bytes) VALUES (?, ?, ?, ?)`,
		streamID, oldTS, int64(time.Minute), 1000,
	); err != nil {
		t.Fatalf("insert old record: %v", err)
	}

	rec := NewRecorder(st, nil, clock)
	rec.flushInterval = 20 * time.Millisecond
	rec.retentionInterval = 20 * time.Millisecond

	rec.SessionStarted(streamID)
	rec.UpstreamBytes(streamID, 10000, base)

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- rec.Run(runCtx) }()

	// Advance clock by 5 minutes and wait for periodic flush + retention prune.
	mu.Lock()
	curTime = base.Add(5 * time.Minute)
	mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var count int
		_ = st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM stream_health`).Scan(&count)
		if count == 1 {
			// Verify the remaining row is the active session (not the 91-day-old one).
			var startedAt int64
			_ = st.DB().QueryRowContext(ctx, `SELECT started_at FROM stream_health`).Scan(&startedAt)
			if startedAt == base.UnixNano() {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	// End session at 6 minutes: must UPDATE the same row (still 1 session, not 2).
	mu.Lock()
	curTime = base.Add(6 * time.Minute)
	mu.Unlock()
	rec.UpstreamBytes(streamID, 20000, base.Add(6*time.Minute))
	rec.SessionEnded(streamID, "stopped")

	cancel()
	<-done

	summary, err := rec.Summary(ctx, base.Add(-100*24*time.Hour))
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if len(summary) != 1 {
		t.Fatalf("Summary len = %d, want 1", len(summary))
	}
	if summary[0].Sessions != 1 {
		t.Errorf("Sessions = %d, want 1 (periodic flush must update, not duplicate)", summary[0].Sessions)
	}
	if math.Abs(summary[0].Hours-0.1) > 0.001 {
		t.Errorf("Hours = %.4f, want 0.1 (6 minutes)", summary[0].Hours)
	}
}

func TestConcurrentObserverCallsAndNoHighCardinalityLabels(t *testing.T) {
	st := openTestStore(t)
	streamID := seedStream(t, st, "ProviderA", "Channel 1")

	reg := prometheus.NewRegistry()
	rec := NewRecorder(st, reg, time.Now)

	var wg sync.WaitGroup
	rec.SessionStarted(streamID)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				rec.UpstreamBytes(streamID, 188*10, time.Now())
				if i%25 == 0 {
					rec.Reconnect(streamID, "test")
					rec.SubscriberOverrun(streamID)
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 20 {
			_, _ = reg.Gather()
		}
	}()
	wg.Wait()
	rec.SessionEnded(streamID, "done")

	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "stream_id" || lp.GetName() == "stream" || lp.GetName() == "channel" {
					t.Errorf("metric %s has high-cardinality label %q", mf.GetName(), lp.GetName())
				}
			}
		}
	}
}

func TestFailoverMetricAndPerSourceHealth(t *testing.T) {
	st := openTestStore(t)
	s1 := seedStream(t, st, "ListA", "Sky Sport F1 Primary")
	s2 := seedStream(t, st, "ListB", "Sky Sport F1 Backup")

	base := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	now := base
	reg := prometheus.NewRegistry()
	rec := NewRecorder(st, reg, func() time.Time { return now })

	// Source 1 starts, stalls for 9s, and fails over to Source 2.
	rec.SessionStarted(s1)
	now = base.Add(9 * time.Second)
	rec.SessionEnded(s1, "failover")
	rec.Failover(s1, s1, s2, "upstream stalled")

	// Source 2 streams smoothly for 60s.
	rec.SessionStarted(s2)
	for sec := 0; sec < 60; sec++ {
		at := base.Add(time.Duration(9+sec) * time.Second)
		now = at
		rec.UpstreamBytes(s2, 32768, at)
	}
	now = base.Add(69 * time.Second)
	rec.SessionEnded(s2, "linger")

	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var gotFailovers float64
	foundMetric := false
	for _, mf := range mfs {
		if mf.GetName() == "iptvp_live_failovers_total" {
			foundMetric = true
			gotFailovers = mf.GetMetric()[0].GetCounter().GetValue()
		}
	}
	if !foundMetric || gotFailovers != 1 {
		t.Fatalf("iptvp_live_failovers_total = %v (found=%v), want 1", gotFailovers, foundMetric)
	}

	summary, err := rec.Summary(context.Background(), base.Add(-time.Hour))
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if len(summary) != 2 {
		t.Fatalf("Summary len = %d, want 2 (separate health per source)", len(summary))
	}
	if summary[0].StreamID != s1 || summary[0].Score != ScorePoor {
		t.Errorf("summary[0] = %+v, want s1 (%d) poor", summary[0], s1)
	}
	if summary[1].StreamID != s2 || summary[1].Score != ScoreOK {
		t.Errorf("summary[1] = %+v, want s2 (%d) ok", summary[1], s2)
	}
}
