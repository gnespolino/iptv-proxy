package slots

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

const (
	testList    catalog.ListID = 1
	testPreempt                = 300 * time.Millisecond
	testGrace                  = 40 * time.Millisecond
	waitLimit                  = 3 * time.Second
)

func newTestArbiter(capacity int) *Arbiter {
	a := New(Options{PreemptTimeout: testPreempt, ReleaseGrace: testGrace})
	a.SetCapacity(testList, capacity)
	return a
}

func req(key string, p Priority) Request {
	purpose := "live"
	if p == Background {
		purpose = "vod-prefetch"
	}
	return Request{ListID: testList, Holder: Holder{Purpose: purpose, Key: key, Client: "client-" + key, Priority: p}}
}

type result struct {
	lease Lease
	err   error
	at    time.Time
}

func acquireAsync(ctx context.Context, a *Arbiter, r Request) <-chan result {
	ch := make(chan result, 1)
	go func() {
		le, err := a.Acquire(ctx, r)
		ch <- result{le, err, time.Now()}
	}()
	return ch
}

func mustAcquire(t *testing.T, a *Arbiter, r Request) Lease {
	t.Helper()
	le, err := a.Acquire(context.Background(), r)
	if err != nil {
		t.Fatalf("acquire %s: %v", r.Holder.Key, err)
	}
	return le
}

func recv(t *testing.T, ch <-chan result) result {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(waitLimit):
		t.Fatal("timed out waiting for Acquire")
		return result{}
	}
}

func assertPending(t *testing.T, ch <-chan result, d time.Duration) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("Acquire returned early: lease=%v err=%v", r.lease != nil, r.err)
	case <-time.After(d):
	}
}

func waitClosed(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(waitLimit):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func assertOpen(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
		t.Fatalf("%s was closed", what)
	default:
	}
}

// waiting returns the number of queued Interactive and Background requests.
func (a *Arbiter) waiting(id catalog.ListID) (int, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	l := a.list(id)
	return len(l.waitI), len(l.waitB)
}

func waitQueued(t *testing.T, a *Arbiter, interactive, background int) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for {
		i, b := a.waiting(testList)
		if i == interactive && b == background {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue = (%d interactive, %d background), want (%d, %d)", i, b, interactive, background)
		}
		time.Sleep(time.Millisecond)
	}
}

func asBusy(t *testing.T, err error) *BusyError {
	t.Helper()
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	var be *BusyError
	if !errors.As(err, &be) {
		t.Fatalf("err = %T, want *BusyError", err)
	}
	return be
}

func hasKey(hs []Holder, key string) bool {
	for _, h := range hs {
		if h.Key == key {
			return true
		}
	}
	return false
}

func TestInteractiveBusy(t *testing.T) {
	a := newTestArbiter(1)
	la := mustAcquire(t, a, req("live:A", Interactive))
	defer la.Release()

	_, err := a.Acquire(context.Background(), req("live:B", Interactive))
	be := asBusy(t, err)
	if be.ListID != testList || len(be.Holders) != 1 || !hasKey(be.Holders, "live:A") {
		t.Fatalf("busy error = %+v, want holder live:A on list %d", be, testList)
	}
	if msg := be.Error(); !strings.Contains(msg, "live:A") || !strings.Contains(msg, "client-live:A") {
		t.Fatalf("Error() = %q, want holder details", msg)
	}
	assertOpen(t, la.Preempted(), "A preempted")
}

func TestBackgroundPreemptedByInteractive(t *testing.T) {
	a := newTestArbiter(1)
	bg := mustAcquire(t, a, req("vod:1", Background))

	ch := acquireAsync(context.Background(), a, req("live:A", Interactive))
	waitClosed(t, bg.Preempted(), "background preemption")
	assertPending(t, ch, 20*time.Millisecond)

	released := time.Now()
	bg.Release()
	r := recv(t, ch)
	if r.err != nil {
		t.Fatalf("interactive acquire: %v", r.err)
	}
	defer r.lease.Release()
	if got := r.at.Sub(released); got < testGrace {
		t.Fatalf("lease granted %v after release, want >= grace %v", got, testGrace)
	}
	if h := r.lease.Holder(); h.Key != "live:A" || h.Priority != Interactive || h.Since.IsZero() {
		t.Fatalf("holder = %+v", h)
	}
	if hs := a.Snapshot()[testList]; len(hs) != 1 || hs[0].Key != "live:A" {
		t.Fatalf("snapshot = %+v", hs)
	}
}

func TestPreemptTimeoutKeepsOldHolder(t *testing.T) {
	a := newTestArbiter(1)
	bg := mustAcquire(t, a, req("vod:1", Background))

	start := time.Now()
	_, err := a.Acquire(context.Background(), req("live:A", Interactive))
	be := asBusy(t, err)
	if time.Since(start) < testPreempt {
		t.Fatalf("gave up after %v, want >= %v", time.Since(start), testPreempt)
	}
	if !hasKey(be.Holders, "vod:1") {
		t.Fatalf("busy holders = %+v, want vod:1", be.Holders)
	}
	waitClosed(t, bg.Preempted(), "background preemption")
	if hs := a.Snapshot()[testList]; len(hs) != 1 || hs[0].Key != "vod:1" {
		t.Fatalf("slot should stay with the old holder, snapshot = %+v", hs)
	}
	waitQueued(t, a, 0, 0)

	// A newcomer waits for the pending release instead of failing or overbooking.
	ch := acquireAsync(context.Background(), a, req("live:B", Interactive))
	assertPending(t, ch, 20*time.Millisecond)
	bg.Release()
	r := recv(t, ch)
	if r.err != nil {
		t.Fatalf("acquire after late release: %v", r.err)
	}
	r.lease.Release()
}

func TestEvict(t *testing.T) {
	a := newTestArbiter(1)
	linger := mustAcquire(t, a, req("live:1", Interactive))

	// Evict false: busy, nobody preempted.
	var calls atomic.Int32
	r := req("live:2", Interactive)
	r.Evict = func(h Holder) bool { calls.Add(1); return false }
	_, err := a.Acquire(context.Background(), r)
	be := asBusy(t, err)
	if !hasKey(be.Holders, "live:1") || calls.Load() != 1 {
		t.Fatalf("busy = %+v, evict calls = %d", be, calls.Load())
	}
	assertOpen(t, linger.Preempted(), "linger preempted")

	// Evict true for the lingering session: it is preempted and the lease granted.
	r.Evict = func(h Holder) bool { return h.Key == "live:1" }
	ch := acquireAsync(context.Background(), a, r)
	waitClosed(t, linger.Preempted(), "linger preemption")
	linger.Release()
	res := recv(t, ch)
	if res.err != nil {
		t.Fatalf("acquire with evict: %v", res.err)
	}
	res.lease.Release()
}

func TestEvictOnlyWhenBackgroundNotEnough(t *testing.T) {
	a := newTestArbiter(2)
	bg := mustAcquire(t, a, req("vod:1", Background))
	in := mustAcquire(t, a, req("live:1", Interactive))
	defer in.Release()

	r := req("live:2", Interactive)
	r.Evict = func(Holder) bool {
		t.Error("Evict must not be called when a Background holder can be preempted")
		return true
	}
	ch := acquireAsync(context.Background(), a, r)
	waitClosed(t, bg.Preempted(), "background preemption")
	assertOpen(t, in.Preempted(), "interactive preempted")
	bg.Release()
	res := recv(t, ch)
	if res.err != nil {
		t.Fatalf("acquire: %v", res.err)
	}
	res.lease.Release()
}

func TestForcePreemptsOldestInteractive(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 11, 27, 20, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Minute)
		return now
	}
	a := New(Options{PreemptTimeout: testPreempt, ReleaseGrace: testGrace, Now: clock})
	a.SetCapacity(testList, 2)
	oldest := mustAcquire(t, a, req("live:1", Interactive))
	newer := mustAcquire(t, a, req("live:2", Interactive))
	defer newer.Release()
	if !oldest.Holder().Since.Before(newer.Holder().Since) {
		t.Fatal("injected clock not used for Since")
	}

	r := req("live:admin", Interactive)
	r.Force = true
	ch := acquireAsync(context.Background(), a, r)
	waitClosed(t, oldest.Preempted(), "oldest preemption")
	assertOpen(t, newer.Preempted(), "newer preempted")
	oldest.Release()
	res := recv(t, ch)
	if res.err != nil {
		t.Fatalf("forced acquire: %v", res.err)
	}
	res.lease.Release()
}

func TestContextCancelledWhileWaiting(t *testing.T) {
	a := newTestArbiter(1)
	holder := mustAcquire(t, a, req("live:1", Interactive))
	defer holder.Release()

	ctx, cancel := context.WithCancel(context.Background())
	ch := acquireAsync(ctx, a, req("vod:1", Background))
	waitQueued(t, a, 0, 1)
	cancel()
	r := recv(t, ch)
	if !errors.Is(r.err, context.Canceled) || r.lease != nil {
		t.Fatalf("err = %v, want context.Canceled", r.err)
	}
	waitQueued(t, a, 0, 0)

	// Interactive waiter (waiting for a preempted background holder) cancelled too.
	a.SetCapacity(testList, 2)
	bg := mustAcquire(t, a, req("vod:2", Background))
	ctx2, cancel2 := context.WithCancel(context.Background())
	ch2 := acquireAsync(ctx2, a, req("live:2", Interactive))
	waitClosed(t, bg.Preempted(), "background preemption")
	waitQueued(t, a, 1, 0)
	cancel2()
	r2 := recv(t, ch2)
	if !errors.Is(r2.err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", r2.err)
	}
	waitQueued(t, a, 0, 0)
	bg.Release()
}

func TestAcquireWithDoneContext(t *testing.T) {
	a := newTestArbiter(1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.Acquire(ctx, req("live:1", Interactive)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if hs := a.Snapshot()[testList]; len(hs) != 0 {
		t.Fatalf("snapshot = %+v, want empty", hs)
	}
}

func TestSetCapacityUpUnblocksWaiter(t *testing.T) {
	a := newTestArbiter(1)
	holder := mustAcquire(t, a, req("live:1", Interactive))
	defer holder.Release()

	ch := acquireAsync(context.Background(), a, req("vod:1", Background))
	waitQueued(t, a, 0, 1)
	assertPending(t, ch, 20*time.Millisecond)
	a.SetCapacity(testList, 2)
	r := recv(t, ch)
	if r.err != nil {
		t.Fatalf("acquire after capacity increase: %v", r.err)
	}
	r.lease.Release()
	if got := a.Capacity(testList); got != 2 {
		t.Fatalf("Capacity = %d, want 2", got)
	}
}

func TestSetCapacityDownDoesNotPreempt(t *testing.T) {
	a := newTestArbiter(2)
	l1 := mustAcquire(t, a, req("live:1", Interactive))
	l2 := mustAcquire(t, a, req("vod:1", Background))
	a.SetCapacity(testList, 1)
	assertOpen(t, l1.Preempted(), "l1 preempted")
	assertOpen(t, l2.Preempted(), "l2 preempted")

	// New requests are blocked while holders >= capacity.
	_, err := a.Acquire(context.Background(), req("live:2", Interactive))
	asBusy(t, err)
	ch := acquireAsync(context.Background(), a, req("vod:2", Background))
	waitQueued(t, a, 0, 1)

	l1.Release() // 1 holder left == capacity: still blocked
	assertPending(t, ch, 3*testGrace)
	l2.Release() // below capacity: unblocked after grace
	r := recv(t, ch)
	if r.err != nil {
		t.Fatalf("acquire: %v", r.err)
	}
	r.lease.Release()
}

func TestCapacityZero(t *testing.T) {
	a := New(Options{})
	if _, err := a.Acquire(context.Background(), req("live:1", Interactive)); !errors.Is(err, ErrBusy) {
		t.Fatalf("unknown list: err = %v, want ErrBusy", err)
	}
	if msg := (&BusyError{ListID: 7}).Error(); !strings.Contains(msg, "list 7") {
		t.Fatalf("Error() = %q", msg)
	}

	a = newTestArbiter(1)
	holder := mustAcquire(t, a, req("live:1", Interactive))
	ch := acquireAsync(context.Background(), a, req("vod:1", Background))
	waitQueued(t, a, 0, 1)
	a.SetCapacity(testList, -3)
	if a.Capacity(testList) != 0 {
		t.Fatalf("negative capacity not clamped to 0")
	}
	r := recv(t, ch)
	if !errors.Is(r.err, ErrBusy) {
		t.Fatalf("waiter after capacity 0: err = %v, want ErrBusy", r.err)
	}
	if _, err := a.Acquire(context.Background(), req("vod:2", Background)); !errors.Is(err, ErrBusy) {
		t.Fatalf("capacity 0: err = %v, want ErrBusy", err)
	}
	holder.Release()
	if a.Capacity(99) != 0 {
		t.Fatal("unknown list capacity should be 0")
	}
}

func TestReleaseGraceAndIdempotentRelease(t *testing.T) {
	a := newTestArbiter(1)
	le := mustAcquire(t, a, req("live:1", Interactive))
	released := time.Now()
	le.Release()
	le.Release() // idempotent: must not add a second grace slot nor panic
	le.SetPriority(Background)
	if le.Holder().Priority != Interactive {
		t.Fatal("SetPriority after Release must be a no-op")
	}

	le2, err := a.Acquire(context.Background(), req("live:2", Interactive))
	if err != nil {
		t.Fatalf("acquire during grace: %v", err)
	}
	if got := time.Since(released); got < testGrace {
		t.Fatalf("slot reused after %v, want >= %v", got, testGrace)
	}
	le2.Release()
}

func TestNoGrace(t *testing.T) {
	a := New(Options{ReleaseGrace: -1})
	a.SetCapacity(testList, 1)
	le := mustAcquire(t, a, req("live:1", Interactive))
	le.Release()
	le2 := mustAcquire(t, a, req("live:2", Interactive)) // immediate, no wait
	le2.Release()
}

func TestSetPriority(t *testing.T) {
	a := newTestArbiter(1)
	le := mustAcquire(t, a, req("vod:1", Interactive))

	// Interactive holder: busy.
	_, err := a.Acquire(context.Background(), req("live:1", Interactive))
	asBusy(t, err)

	// Demoted to Background: now preemptable.
	le.SetPriority(Background)
	if le.Holder().Priority != Background {
		t.Fatal("priority not updated")
	}
	ch := acquireAsync(context.Background(), a, req("live:2", Interactive))
	waitClosed(t, le.Preempted(), "demoted lease preemption")
	le.Release()
	r := recv(t, ch)
	if r.err != nil {
		t.Fatalf("acquire: %v", r.err)
	}
	defer r.lease.Release()

	// Promoting a lease never preempts anybody.
	a.SetCapacity(testList, 2)
	bg := mustAcquire(t, a, req("vod:2", Background))
	bg.SetPriority(Interactive)
	assertOpen(t, r.lease.Preempted(), "interactive preempted by promotion")
	assertOpen(t, bg.Preempted(), "promoted preempted")
	if hs := a.Snapshot()[testList]; len(hs) != 2 || hs[1].Priority != Interactive {
		t.Fatalf("snapshot = %+v", hs)
	}
	bg.Release()
}

func TestFIFOAndInteractiveFirst(t *testing.T) {
	a := New(Options{PreemptTimeout: waitLimit, ReleaseGrace: -1})
	a.SetCapacity(testList, 1)
	holder := mustAcquire(t, a, req("live:0", Interactive))

	var bgs []<-chan result
	for i, key := range []string{"vod:1", "vod:2", "vod:3"} {
		bgs = append(bgs, acquireAsync(context.Background(), a, req(key, Background)))
		waitQueued(t, a, 0, i+1)
	}
	// An Interactive request queued later (waiting on a preempted holder) is served first.
	bgHolder := holder
	bgHolder.SetPriority(Background)
	in := acquireAsync(context.Background(), a, req("live:9", Interactive))
	waitClosed(t, holder.Preempted(), "holder preemption")
	waitQueued(t, a, 1, 3)
	holder.Release()

	r := recv(t, in)
	if r.err != nil {
		t.Fatalf("interactive: %v", r.err)
	}
	r.lease.Release()
	for i, ch := range bgs {
		got := recv(t, ch)
		if got.err != nil {
			t.Fatalf("background %d: %v", i, got.err)
		}
		if want := []string{"vod:1", "vod:2", "vod:3"}[i]; got.lease.Holder().Key != want {
			t.Fatalf("background served out of order: got %s, want %s", got.lease.Holder().Key, want)
		}
		for _, other := range bgs[i+1:] {
			assertPending(t, other, 5*time.Millisecond)
		}
		got.lease.Release()
	}
}

func TestSnapshotAndDefaults(t *testing.T) {
	a := New(Options{})
	if a.opt.PreemptTimeout != defaultPreemptTimeout || a.opt.ReleaseGrace != defaultReleaseGrace || a.opt.Now == nil {
		t.Fatalf("defaults not applied: %+v", a.opt)
	}
	a.SetCapacity(1, 2)
	a.SetCapacity(2, 1)
	l1 := mustAcquire(t, a, Request{ListID: 1, Holder: Holder{Purpose: "live", Key: "live:1", Client: "TV", Priority: Interactive}})
	l2 := mustAcquire(t, a, Request{ListID: 1, Holder: Holder{Purpose: "vod-prefetch", Key: "vod:2", Priority: Background}})
	snap := a.Snapshot()
	if len(snap) != 2 || len(snap[2]) != 0 || len(snap[1]) != 2 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap[1][0].Key != "live:1" || snap[1][0].Client != "TV" || snap[1][1].Key != "vod:2" || snap[1][0].Since.IsZero() {
		t.Fatalf("snapshot holders = %+v", snap[1])
	}
	l1.Release()
	l2.Release()

	if Background.String() != "background" || Interactive.String() != "interactive" || Priority(5).String() != "priority(5)" {
		t.Fatal("Priority.String")
	}
}

// TestStress runs random acquire/release cycles and checks that the active
// leases never exceed the capacity.
func TestStress(t *testing.T) {
	const (
		capacity   = 2
		goroutines = 50
		iterations = 40
	)
	a := New(Options{PreemptTimeout: 20 * time.Millisecond, ReleaseGrace: time.Millisecond})
	a.SetCapacity(testList, capacity)

	var (
		active   atomic.Int32
		maxSeen  atomic.Int32
		granted  atomic.Int32
		failures atomic.Int32
		wg       sync.WaitGroup
	)
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(g), 42))
			for i := range iterations {
				p := Priority(rng.IntN(2))
				r := req("k", p)
				r.Force = p == Interactive && rng.IntN(10) == 0
				if p == Interactive && rng.IntN(3) == 0 {
					r.Evict = func(Holder) bool { return rng.IntN(2) == 0 }
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(5+rng.IntN(30))*time.Millisecond)
				le, err := a.Acquire(ctx, r)
				cancel()
				if err != nil {
					if !errors.Is(err, ErrBusy) && !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("goroutine %d iteration %d: unexpected error %v", g, i, err)
					}
					failures.Add(1)
					continue
				}
				// Critical section: this goroutine owns an upstream connection.
				n := active.Add(1)
				if n > capacity {
					t.Errorf("active leases = %d > capacity %d", n, capacity)
				}
				for {
					m := maxSeen.Load()
					if n <= m || maxSeen.CompareAndSwap(m, n) {
						break
					}
				}
				granted.Add(1)
				select {
				case <-le.Preempted():
				case <-time.After(time.Duration(rng.IntN(3000)) * time.Microsecond):
				}
				if rng.IntN(5) == 0 {
					le.SetPriority(Priority(rng.IntN(2)))
				}
				active.Add(-1)
				le.Release()
			}
		}()
	}
	wg.Wait()

	if granted.Load() == 0 {
		t.Fatal("no lease was ever granted")
	}
	if maxSeen.Load() > capacity {
		t.Fatalf("max active = %d", maxSeen.Load())
	}
	if hs := a.Snapshot()[testList]; len(hs) != 0 {
		t.Fatalf("leases left after stress: %+v", hs)
	}
	if i, b := a.waiting(testList); i != 0 || b != 0 {
		t.Fatalf("waiters left after stress: %d interactive, %d background", i, b)
	}
	t.Logf("granted=%d failed=%d max=%d", granted.Load(), failures.Load(), maxSeen.Load())
}
