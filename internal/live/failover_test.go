package live_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

type staticResolver struct {
	fn func(ctx context.Context, primary catalog.Stream, capable4K bool) []catalog.Stream
}

func (r staticResolver) Sources(ctx context.Context, primary catalog.Stream, capable4K bool) []catalog.Stream {
	return r.fn(ctx, primary, capable4K)
}

type funcOpener struct {
	mu    sync.Mutex
	opens map[int64]int
	fn    func(ctx context.Context, s catalog.Stream) (io.ReadCloser, error)
}

func newFuncOpener(fn func(ctx context.Context, s catalog.Stream) (io.ReadCloser, error)) *funcOpener {
	return &funcOpener{opens: make(map[int64]int), fn: fn}
}

func (o *funcOpener) Open(ctx context.Context, s catalog.Stream) (io.ReadCloser, error) {
	o.mu.Lock()
	o.opens[s.ID]++
	o.mu.Unlock()
	return o.fn(ctx, s)
}

func (o *funcOpener) openCount(id int64) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.opens[id]
}

type failoverRecorder struct {
	countObserver
	failovers atomic.Int32
	mu        sync.Mutex
	startedID []int64
	endedID   []int64
}

func (r *failoverRecorder) SessionStarted(id int64) {
	r.mu.Lock()
	r.startedID = append(r.startedID, id)
	r.mu.Unlock()
}

func (r *failoverRecorder) SessionEnded(id int64, _ string) {
	r.mu.Lock()
	r.endedID = append(r.endedID, id)
	r.mu.Unlock()
}

func (r *failoverRecorder) Failover(_, _, _ int64, _ string) {
	r.failovers.Add(1)
}

// streamPipe feeds generated MPEG-TS chunks in real time until ctx is cancelled or stopAfter elapses.
func streamPipe(ctx context.Context, ts *fake.TS, prefix []byte, stallAfter time.Duration) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		defer func() { _ = pw.Close() }()
		if len(prefix) > 0 {
			if _, err := pw.Write(prefix); err != nil {
				return
			}
		}
		if _, err := pw.Write(ts.Next(2 * time.Second)); err != nil {
			return
		}
		start := time.Now()
		tk := time.NewTicker(40 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				if stallAfter > 0 && time.Since(start) >= stallAfter {
					// Block silent until the engine closes the ReadCloser on stall timeout.
					<-ctx.Done()
					return
				}
				if _, err := pw.Write(ts.Next(40 * time.Millisecond)); err != nil {
					return
				}
			}
		}
	}()
	return pr
}

func TestFailoverImmediateOnHTTP502AndCooldownOnNextOpen(t *testing.T) {
	t.Parallel()

	const (
		listA catalog.ListID = 1
	)
	primary := catalog.Stream{ID: 101, ListID: listA, Kind: catalog.KindLive, UpstreamID: "101", Name: "Sky Sport F1 FHD"}
	backup := catalog.Stream{ID: 102, ListID: listA, Kind: catalog.KindLive, UpstreamID: "102", Name: "Sky Sport F1 [Backup]"}

	var clockMu sync.Mutex
	curNow := time.Now()
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	arb := slots.New(slots.Options{ReleaseGrace: -1})
	arb.SetCapacity(listA, 1)

	op := newFuncOpener(func(ctx context.Context, s catalog.Stream) (io.ReadCloser, error) {
		if s.ID == primary.ID {
			return nil, errors.New("upstream status 502 Bad Gateway")
		}
		return streamPipe(ctx, fake.NewTS(1500), nil, 0), nil
	})
	obs := &failoverRecorder{}
	eng := live.New(live.Options{
		Arbiter: arb,
		Opener:  op,
		Resolver: staticResolver{fn: func(_ context.Context, _ catalog.Stream, _ bool) []catalog.Stream {
			return []catalog.Stream{primary, backup}
		}},
		DefaultDelay:   200 * time.Millisecond,
		Linger:         100 * time.Millisecond,
		SourceCooldown: 5 * time.Minute,
		Now:            nowFn,
		Observer:       obs,
	})
	defer func() { _ = eng.Close() }()

	// First watch: primary returns 502 -> immediate switch to backup without backoff or connection drop.
	start := time.Now()
	got := watch(t, eng, primary, alice, 1500*time.Millisecond).snapshot()
	if got.bytes < 188*20 || got.unaligned || got.badSync {
		t.Fatalf("expected valid aligned MPEG-TS after 502 failover, got bytes=%d unaligned=%v badSync=%v",
			got.bytes, got.unaligned, got.badSync)
	}
	if d := got.firstByte.Sub(start); d > 700*time.Millisecond {
		t.Fatalf("first byte took %v, expected immediate failover without backoff", d)
	}
	if obs.failovers.Load() != 1 {
		t.Fatalf("failovers = %d, want 1", obs.failovers.Load())
	}
	if op.openCount(primary.ID) != 1 || op.openCount(backup.ID) != 1 {
		t.Fatalf("opens: primary=%d backup=%d, want 1 and 1", op.openCount(primary.ID), op.openCount(backup.ID))
	}

	// Wait for linger to end the first session.
	eventually(t, 2*time.Second, func() bool { return len(eng.Sessions()) == 0 }, "first session did not end")

	// Advance virtual clock by 1 minute (still inside 5m cooldown): next open must skip primary completely!
	clockMu.Lock()
	curNow = curNow.Add(time.Minute)
	clockMu.Unlock()

	got2 := watch(t, eng, primary, alice, 800*time.Millisecond).snapshot()
	if got2.bytes == 0 {
		t.Fatal("second session received no bytes")
	}
	if op.openCount(primary.ID) != 1 {
		t.Fatalf("primary was opened again while in cooldown: opens=%d, want 1", op.openCount(primary.ID))
	}
	if op.openCount(backup.ID) != 2 {
		t.Fatalf("backup opens = %d, want 2", op.openCount(backup.ID))
	}
}

func TestFailoverOnStallResetsPSIAndAcceptsIndependentPCR(t *testing.T) {
	t.Parallel()

	primary := catalog.Stream{ID: 201, ListID: 1, Kind: catalog.KindLive, UpstreamID: "201", Name: "Primary"}
	backup := catalog.Stream{ID: 202, ListID: 1, Kind: catalog.KindLive, UpstreamID: "202", Name: "Backup"}

	arb := slots.New(slots.Options{ReleaseGrace: -1})
	arb.SetCapacity(1, 1)

	// Primary starts at PCR = 2h, delivers ~150ms then stalls.
	// Backup starts at PCR = 2h - 10s (10s behind primary, within the 30s discontinuity window!),
	// prefixed by orphan non-PSI video packets so awaitPSI must skip until backup's PAT/PMT!
	orphanTS := fake.NewTSAt(1500, 2*time.Hour-12*time.Second)
	orphanChunk := orphanTS.Next(120 * time.Millisecond)
	// Strip the leading PAT+PMT (first 2 packets = 376 bytes) to leave mid-GOP video-only packets.
	var midGOPVideo []byte
	if len(orphanChunk) > 376 {
		midGOPVideo = orphanChunk[376:]
	}

	op := newFuncOpener(func(ctx context.Context, s catalog.Stream) (io.ReadCloser, error) {
		if s.ID == primary.ID {
			return streamPipe(ctx, fake.NewTSAt(1500, 2*time.Hour), nil, 120*time.Millisecond), nil
		}
		return streamPipe(ctx, fake.NewTSAt(1500, 2*time.Hour-10*time.Second), midGOPVideo, 0), nil
	})
	obs := &failoverRecorder{}
	eng := live.New(live.Options{
		Arbiter: arb,
		Opener:  op,
		Resolver: staticResolver{fn: func(_ context.Context, _ catalog.Stream, _ bool) []catalog.Stream {
			return []catalog.Stream{primary, backup}
		}},
		DefaultDelay: 150 * time.Millisecond,
		StallTimeout: 250 * time.Millisecond,
		Linger:       100 * time.Millisecond,
		Observer:     obs,
	})
	defer func() { _ = eng.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2200*time.Millisecond)
	defer cancel()
	sub, err := eng.Subscribe(ctx, primary, alice)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	var rawBuf bytes.Buffer
	var rawMu sync.Mutex
	done := make(chan error, 1)
	go func() {
		_, werr := sub.WriteTo(ctx, writerFunc(func(p []byte) (int, error) {
			rawMu.Lock()
			_, _ = rawBuf.Write(p)
			rawMu.Unlock()
			return len(p), nil
		}))
		done <- werr
	}()

	eventually(t, 2*time.Second, func() bool {
		sessions := eng.Sessions()
		return len(sessions) == 1 && sessions[0].ActiveStreamID == backup.ID && sessions[0].Failovers == 1
	}, "session did not fail over to backup after stall")

	<-done

	rawMu.Lock()
	data := rawBuf.Bytes()
	rawMu.Unlock()

	if len(data) < 188*50 || len(data)%188 != 0 {
		t.Fatalf("unexpected TS byte length %d", len(data))
	}

	// Verify packets contain PCRs from BOTH encoders: ~2h (primary) AND ~2h-10s (backup, proving s.dedup=false!).
	var sawPrimaryPCR, sawBackupPCR bool
	for off := 0; off+188 <= len(data); off += 188 {
		pkt := data[off : off+188]
		if pkt[0] != 0x47 {
			t.Fatalf("lost TS sync at byte %d", off)
		}
		if pcr, ok := fake.PacketPCR(pkt); ok {
			if pcr >= 2*time.Hour {
				sawPrimaryPCR = true
			} else if pcr >= 2*time.Hour-11*time.Second && pcr < 2*time.Hour-5*time.Second {
				sawBackupPCR = true
			}
		}
	}
	if !sawPrimaryPCR || !sawBackupPCR {
		t.Fatalf("expected PCRs from both primary (%v) and independent backup (%v)", sawPrimaryPCR, sawBackupPCR)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestFailoverCrossListReleasesSlotAAndAcquiresSlotB(t *testing.T) {
	t.Parallel()

	const (
		listA catalog.ListID = 10
		listB catalog.ListID = 20
	)
	primaryA := catalog.Stream{ID: 301, ListID: listA, Kind: catalog.KindLive, UpstreamID: "301", Name: "Ch ListA"}
	backupB := catalog.Stream{ID: 302, ListID: listB, Kind: catalog.KindLive, UpstreamID: "302", Name: "Ch ListB"}

	arb := slots.New(slots.Options{ReleaseGrace: -1})
	arb.SetCapacity(listA, 1)
	arb.SetCapacity(listB, 1)

	op := newFuncOpener(func(ctx context.Context, s catalog.Stream) (io.ReadCloser, error) {
		if s.ID == primaryA.ID {
			return nil, errors.New("status 503")
		}
		return streamPipe(ctx, fake.NewTS(1500), nil, 0), nil
	})
	eng := live.New(live.Options{
		Arbiter: arb,
		Opener:  op,
		Resolver: staticResolver{fn: func(_ context.Context, _ catalog.Stream, _ bool) []catalog.Stream {
			return []catalog.Stream{primaryA, backupB}
		}},
		DefaultDelay: 150 * time.Millisecond,
		Linger:       100 * time.Millisecond,
	})
	defer func() { _ = eng.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub, err := eng.Subscribe(ctx, primaryA, alice)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Close()

	sinkOut := newSink()
	go func() { _, _ = sub.WriteTo(ctx, sinkOut) }()

	eventually(t, 2*time.Second, func() bool { return sinkOut.snapshot().bytes > 188*10 }, "no bytes from backup list B")

	snap := arb.Snapshot()
	if len(snap[listA]) != 0 {
		t.Fatalf("expected list A slot released after failover, got holders %+v", snap[listA])
	}
	if len(snap[listB]) != 1 {
		t.Fatalf("expected list B slot held after failover, got holders %+v", snap[listB])
	}
	sessions := eng.Sessions()
	if len(sessions) != 1 || sessions[0].ActiveListID != listB || sessions[0].ActiveStreamID != backupB.ID {
		t.Fatalf("unexpected SessionInfo: %+v", sessions)
	}
}

func TestCapable4KSelectionAndHTTPParsing(t *testing.T) {
	t.Parallel()

	s4K := catalog.Stream{ID: 401, ListID: 1, Kind: catalog.KindLive, UpstreamID: "401", Name: "Sky F1 4K"}
	sFHD := catalog.Stream{ID: 402, ListID: 1, Kind: catalog.KindLive, UpstreamID: "402", Name: "Sky F1 FHD"}

	// Verify ParseCapable4K query and header priority.
	rDefault := httptest.NewRequest(http.MethodGet, "http://proxy.local/live/u/p/402.ts", nil)
	if got := live.ParseCapable4K(rDefault); got != nil {
		t.Fatalf("ParseCapable4K default = %v, want nil", *got)
	}
	rQuery0 := httptest.NewRequest(http.MethodGet, "http://proxy.local/live/u/p/402.ts?capable_4k=0", nil)
	if got := live.ParseCapable4K(rQuery0); got == nil || *got {
		t.Fatalf("ParseCapable4K ?capable_4k=0 = %v, want false", got)
	}
	rHdr1 := httptest.NewRequest(http.MethodGet, "http://proxy.local/live/u/p/402.ts", nil)
	rHdr1.Header.Set("X-IPTVP-Capable-4K", "1")
	if got := live.ParseCapable4K(rHdr1); got == nil || !*got {
		t.Fatalf("ParseCapable4K X-IPTVP-Capable-4K:1 = %v, want true", got)
	}

	arb := slots.New(slots.Options{ReleaseGrace: -1})
	arb.SetCapacity(1, 2)
	op := newFuncOpener(func(ctx context.Context, _ catalog.Stream) (io.ReadCloser, error) {
		return streamPipe(ctx, fake.NewTS(1200), nil, 0), nil
	})
	eng := live.New(live.Options{
		Arbiter: arb,
		Opener:  op,
		Resolver: staticResolver{fn: func(_ context.Context, _ catalog.Stream, capable4K bool) []catalog.Stream {
			if capable4K {
				return []catalog.Stream{s4K, sFHD}
			}
			return []catalog.Stream{sFHD, s4K}
		}},
		DefaultDelay: 100 * time.Millisecond,
		Linger:       50 * time.Millisecond,
	})
	defer func() { _ = eng.Close() }()

	// 1. capable_4k=0 chooses FHD.
	f := false
	_ = watch(t, eng, sFHD, live.ClientInfo{ProfileID: 1, Name: "Browser", Addr: "10.0.0.1", Capable4K: &f}, 400*time.Millisecond)
	if op.openCount(sFHD.ID) != 1 || op.openCount(s4K.ID) != 0 {
		t.Fatalf("capable_4k=0 opens: FHD=%d 4K=%d, want 1 and 0", op.openCount(sFHD.ID), op.openCount(s4K.ID))
	}
	eventually(t, time.Second, func() bool { return len(eng.Sessions()) == 0 }, "session 1 linger")

	// 2. capable_4k=1 (or nil TV default) chooses 4K.
	_ = watch(t, eng, sFHD, live.ClientInfo{ProfileID: 1, Name: "TV", Addr: "10.0.0.2", Capable4K: nil}, 400*time.Millisecond)
	if op.openCount(s4K.ID) != 1 {
		t.Fatalf("capable_4k=nil opens: 4K=%d, want 1", op.openCount(s4K.ID))
	}
}
