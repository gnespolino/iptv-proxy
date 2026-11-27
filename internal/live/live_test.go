package live_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/upstream/fake"
)

const listID catalog.ListID = 1

// ---------- fixtures ----------

func fakeCatalog() fake.Catalog {
	return fake.Catalog{
		LiveCategories: []fake.Category{{ID: "1", Name: "Test"}},
		Live: []fake.LiveChannel{
			{ID: "10", CategoryID: "1", Name: "Bursty", BitrateKbps: 800, Mode: fake.DeliveryMode{Burst: 5 * time.Second}},
			{ID: "11", CategoryID: "1", Name: "Smooth", BitrateKbps: 800},
			{ID: "12", CategoryID: "1", Name: "Dropping", BitrateKbps: 800, Mode: fake.DeliveryMode{DropAfter: 20 * time.Second}},
			{ID: "13", CategoryID: "1", Name: "Smooth 2", BitrateKbps: 800},
		},
	}
}

func stream(id int64) catalog.Stream {
	return catalog.Stream{ID: id, ListID: listID, Kind: catalog.KindLive, UpstreamID: fmt.Sprint(id), Name: fmt.Sprint("ch", id)}
}

type httpOpener struct {
	base   string
	client *http.Client
	opens  atomic.Int32
}

func (o *httpOpener) Open(ctx context.Context, s catalog.Stream) (io.ReadCloser, error) {
	o.opens.Add(1)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.base+"/live/u/p/"+s.UpstreamID+".ts", nil)
	if err != nil {
		return nil, err
	}
	resp, err := o.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return resp.Body, nil
}

type countObserver struct {
	reconnects, overruns, started, ended atomic.Int32
}

func (o *countObserver) SessionStarted(int64)                {}
func (o *countObserver) UpstreamBytes(int64, int, time.Time) {}
func (o *countObserver) Reconnect(int64, string)             { o.reconnects.Add(1) }
func (o *countObserver) SubscriberOverrun(int64)             { o.overruns.Add(1) }
func (o *countObserver) SessionEnded(int64, string)          { o.ended.Add(1) }

type env struct {
	srv    *fake.Server
	op     *httpOpener
	arb    *slots.Arbiter
	eng    *live.Engine
	obs    *countObserver
	client *http.Client
}

func newEnv(t *testing.T, capacity int, opt live.Options) *env {
	t.Helper()
	srv := fake.New(fakeCatalog(), fake.Options{Username: "u", Password: "p", MaxConns: 4})
	base := srv.Start()
	client := &http.Client{Transport: &http.Transport{}}
	op := &httpOpener{base: base, client: client}
	arb := slots.New(slots.Options{})
	arb.SetCapacity(listID, capacity)
	obs := &countObserver{}
	opt.Arbiter, opt.Opener, opt.Observer = arb, op, obs
	eng := live.New(opt)
	en := &env{srv: srv, op: op, arb: arb, eng: eng, obs: obs, client: client}
	t.Cleanup(en.close)
	return en
}

func (en *env) close() {
	_ = en.eng.Close()
	en.srv.Close()
	en.client.CloseIdleConnections()
}

// sink records what a subscriber receives and simulates a player consuming media in real time.
type sink struct {
	mu        sync.Mutex
	t0        time.Time
	firstPCR  time.Duration
	lastPCR   time.Duration
	havePCR   bool
	minMargin time.Duration
	bytes     int
	writes    int
	pcrBack   bool
	unaligned bool
	badSync   bool
	pids      []uint16 // first packets' PIDs
	firstByte time.Time
}

func newSink() *sink { return &sink{minMargin: time.Hour} }

func (s *sink) Write(p []byte) (int, error) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writes == 0 {
		s.t0, s.firstByte = now, now
	} else if s.havePCR && now.Sub(s.t0) > time.Second {
		// (the first second is the initial dump of the buffer, still being counted)
		// Before this write arrived, the player had (lastPCR-firstPCR) of media and has played now-t0.
		if m := (s.lastPCR - s.firstPCR) - now.Sub(s.t0); m < s.minMargin {
			s.minMargin = m
		}
	}
	s.writes++
	s.bytes += len(p)
	if len(p)%188 != 0 {
		s.unaligned = true
	}
	for off := 0; off+188 <= len(p); off += 188 {
		pkt := p[off : off+188]
		if pkt[0] != 0x47 {
			s.badSync = true
		}
		if len(s.pids) < 2 {
			s.pids = append(s.pids, uint16(pkt[1]&0x1f)<<8|uint16(pkt[2]))
		}
		if pcr, ok := fake.PacketPCR(pkt); ok {
			if !s.havePCR {
				s.havePCR, s.firstPCR = true, pcr
			} else if pcr < s.lastPCR {
				s.pcrBack = true
			}
			s.lastPCR = pcr
		}
	}
	return len(p), nil
}

func (s *sink) snapshot() sink {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sink{minMargin: s.minMargin, bytes: s.bytes, writes: s.writes, pcrBack: s.pcrBack, unaligned: s.unaligned,
		badSync: s.badSync, pids: append([]uint16(nil), s.pids...), firstByte: s.firstByte,
		firstPCR: s.firstPCR, lastPCR: s.lastPCR, havePCR: s.havePCR}
}

// watch subscribes and reads for d (or until the subscription ends).
func watch(t *testing.T, eng *live.Engine, s catalog.Stream, c live.ClientInfo, d time.Duration) *sink {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	sub, err := eng.Subscribe(ctx, s, c)
	if err != nil {
		t.Fatalf("subscribe %d: %v", s.ID, err)
	}
	defer sub.Close()
	out := newSink()
	_, _ = sub.WriteTo(ctx, out)
	return out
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

var alice = live.ClientInfo{ProfileID: 1, Name: "Salotto", Addr: "192.168.1.50"}
var bob = live.ClientInfo{ProfileID: 2, Name: "Camera", Addr: "192.168.1.51"}

// ---------- tests ----------

// Runs first and alone (not parallel), so goleak sees only this test's goroutines.
func TestNoGoroutineLeak(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	en := newEnv(t, 1, live.Options{DefaultDelay: time.Second, Linger: 500 * time.Millisecond})
	_ = watch(t, en.eng, stream(11), alice, 3*time.Second)
	en.close()
	goleak.VerifyNone(t, ignore)
}

func TestBurstyChannelPlaysWithoutStalls(t *testing.T) {
	t.Parallel()
	en := newEnv(t, 1, live.Options{DefaultDelay: 10 * time.Second})
	got := watch(t, en.eng, stream(10), alice, 60*time.Second).snapshot()
	if !got.havePCR || got.lastPCR-got.firstPCR < 30*time.Second {
		t.Fatalf("received too little media: %v", got.lastPCR-got.firstPCR)
	}
	if got.minMargin < -time.Second {
		t.Fatalf("player would have stalled: min margin %v (want >= -1s)", got.minMargin)
	}
	if got.pcrBack {
		t.Fatal("media time went backwards")
	}
	t.Logf("bursty: min margin %v over %v of media", got.minMargin, got.lastPCR-got.firstPCR)
}

func TestReconnectIsSeamless(t *testing.T) {
	t.Parallel()
	en := newEnv(t, 1, live.Options{DefaultDelay: 10 * time.Second})
	got := watch(t, en.eng, stream(12), alice, 50*time.Second).snapshot()
	if en.obs.reconnects.Load() == 0 {
		t.Fatal("expected at least one reconnect")
	}
	if got.pcrBack {
		t.Fatal("PCR went backwards after reconnect (duplicate data not dropped)")
	}
	if got.minMargin < -time.Second {
		t.Fatalf("player would have stalled across the reconnect: min margin %v", got.minMargin)
	}
	t.Logf("reconnect: %d reconnects, min margin %v", en.obs.reconnects.Load(), got.minMargin)
}

func TestTwoSubscribersShareOneConnection(t *testing.T) {
	t.Parallel()
	en := newEnv(t, 1, live.Options{DefaultDelay: 2 * time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first, err := en.eng.Subscribe(ctx, stream(11), alice)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	a := newSink()
	go func() { _, _ = first.WriteTo(ctx, a) }()
	eventually(t, 10*time.Second, func() bool { return a.snapshot().bytes > 0 }, "first subscriber got nothing")

	start := time.Now()
	second, err := en.eng.Subscribe(ctx, stream(11), bob)
	if err != nil {
		t.Fatalf("second subscriber: %v", err)
	}
	defer second.Close()
	b := newSink()
	go func() { _, _ = second.WriteTo(ctx, b) }()
	eventually(t, 2*time.Second, func() bool { return b.snapshot().bytes > 0 }, "second subscriber got nothing")
	if d := b.snapshot().firstByte.Sub(start); d > 200*time.Millisecond {
		t.Fatalf("second subscriber first byte after %v, want <= 200ms", d)
	}
	if n := en.srv.ActiveConns(); n != 1 {
		t.Fatalf("upstream connections = %d, want 1", n)
	}
	if n := en.op.opens.Load(); n != 1 {
		t.Fatalf("upstream opens = %d, want 1", n)
	}
}

func TestChannelSwitchEvictsOwnSession(t *testing.T) {
	t.Parallel()
	en := newEnv(t, 1, live.Options{DefaultDelay: time.Second, Linger: 10 * time.Second})

	// Alice watches channel 11, then stops: the session lingers holding the only slot.
	_ = watch(t, en.eng, stream(11), alice, 2*time.Second)

	// Alice switches to channel 13 within the linger: allowed (the lingering session is evicted).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub, err := en.eng.Subscribe(ctx, stream(13), alice)
	if err != nil {
		t.Fatalf("switch within linger: %v", err)
	}
	defer sub.Close()
	go func() { _, _ = sub.WriteTo(ctx, io.Discard) }()

	// Bob wants channel 11 while Alice watches 13: busy, and the error says who holds the slot.
	_, err = en.eng.Subscribe(context.Background(), stream(11), bob)
	var busy *slots.BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("other client: got %v, want *slots.BusyError", err)
	}
	if len(busy.Holders) != 1 || busy.Holders[0].Key != "live:13" {
		t.Fatalf("busy holders = %+v", busy.Holders)
	}

	// Alice switches again without closing first (zapping): her own session is evicted.
	sub2, err := en.eng.Subscribe(ctx, stream(11), alice)
	if err != nil {
		t.Fatalf("zapping with the old channel still open: %v", err)
	}
	defer sub2.Close()
	eventually(t, 3*time.Second, func() bool { return len(en.eng.Sessions()) == 1 }, "old session not evicted")
}

func TestLingerClosesUpstream(t *testing.T) {
	t.Parallel()
	en := newEnv(t, 1, live.Options{DefaultDelay: time.Second, Linger: 2 * time.Second})
	_ = watch(t, en.eng, stream(11), alice, 2*time.Second)
	closedAt := time.Now()
	eventually(t, 4*time.Second, func() bool { return en.srv.ActiveConns() == 0 }, "upstream still open after linger")
	if d := time.Since(closedAt); d < time.Second || d > 3500*time.Millisecond {
		t.Fatalf("upstream closed after %v, want 2s +-1s", d)
	}
}

func TestOutputStartsWithPSIAndIsAligned(t *testing.T) {
	t.Parallel()
	en := newEnv(t, 1, live.Options{DefaultDelay: 2 * time.Second})
	got := watch(t, en.eng, stream(11), alice, 5*time.Second).snapshot()
	if got.bytes == 0 {
		t.Fatal("no data")
	}
	if got.unaligned || got.badSync {
		t.Fatalf("output not aligned to 188-byte packets (unaligned=%v badSync=%v)", got.unaligned, got.badSync)
	}
	if len(got.pids) < 2 || got.pids[0] != 0 {
		t.Fatalf("first packets PIDs = %v, want PAT (0) then PMT", got.pids)
	}
	if got.pids[1] == 0 {
		t.Fatalf("second packet is not the PMT: PIDs %v", got.pids)
	}
}

func TestSessionsSnapshot(t *testing.T) {
	t.Parallel()
	en := newEnv(t, 1, live.Options{DefaultDelay: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub, err := en.eng.Subscribe(ctx, stream(11), alice)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	go func() { _, _ = sub.WriteTo(ctx, io.Discard) }()
	eventually(t, 5*time.Second, func() bool {
		s := en.eng.Sessions()
		return len(s) == 1 && s[0].State == "streaming" && len(s[0].Subscribers) == 1
	}, "session snapshot not as expected")
}

func TestReleaseForFreesOwnSessions(t *testing.T) {
	t.Parallel()
	en := newEnv(t, 1, live.Options{DefaultDelay: time.Second, Linger: 10 * time.Second})
	_ = watch(t, en.eng, stream(11), alice, 2*time.Second) // lingering now
	if n := en.eng.ReleaseFor(bob, listID); n != 1 {
		// a lingering session has no subscribers: anybody may take it over
		t.Fatalf("ReleaseFor(bob) on a lingering session = %d, want 1", n)
	}
	eventually(t, 3*time.Second, func() bool { return len(en.eng.Sessions()) == 0 }, "lingering session not released")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub, err := en.eng.Subscribe(ctx, stream(11), alice)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	go func() { _, _ = sub.WriteTo(ctx, io.Discard) }()
	if n := en.eng.ReleaseFor(bob, listID); n != 0 {
		t.Fatalf("ReleaseFor(bob) on Alice's active session = %d, want 0", n)
	}
	if n := en.eng.ReleaseFor(alice, listID); n != 1 {
		t.Fatalf("ReleaseFor(alice) on her own session = %d, want 1", n)
	}
}
