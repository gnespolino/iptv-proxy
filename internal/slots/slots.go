package slots

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

// Priority tells the arbiter how important a lease is.
type Priority int

const (
	// Background is a download nobody is watching right now (prefetch, cache completion).
	Background Priority = iota
	// Interactive means somebody is watching right now (live, VOD being played).
	Interactive
)

// String returns a short, human readable name for the priority.
func (p Priority) String() string {
	switch p {
	case Background:
		return "background"
	case Interactive:
		return "interactive"
	default:
		return fmt.Sprintf("priority(%d)", int(p))
	}
}

// Holder describes who holds (or asks for) an upstream connection.
type Holder struct {
	Purpose  string    // "live", "vod", "vod-prefetch"
	Key      string    // e.g. "live:123", "vod:456"
	Client   string    // e.g. "Salotto (192.168.1.50)"; "" for background downloads
	Since    time.Time // set by the arbiter when the lease is granted
	Priority Priority
}

// ErrBusy is returned (wrapped in *BusyError) when no upstream connection is available.
var ErrBusy = errors.New("slots: no upstream connection available")

// BusyError reports that a list has no connection available and who is holding them.
type BusyError struct {
	ListID  catalog.ListID
	Holders []Holder
}

// Error implements error.
func (e *BusyError) Error() string {
	if len(e.Holders) == 0 {
		return fmt.Sprintf("%s (list %d)", ErrBusy.Error(), e.ListID)
	}
	parts := make([]string, 0, len(e.Holders))
	for _, h := range e.Holders {
		s := h.Purpose + " " + h.Key
		if h.Client != "" {
			s += " by " + h.Client
		}
		parts = append(parts, s)
	}
	return fmt.Sprintf("%s (list %d, held by: %s)", ErrBusy.Error(), e.ListID, strings.Join(parts, ", "))
}

// Unwrap makes errors.Is(err, ErrBusy) true for every *BusyError.
func (e *BusyError) Unwrap() error { return ErrBusy }

// Request asks for an upstream connection on a list.
type Request struct {
	ListID catalog.ListID
	Holder Holder
	// Force (admin takeover) preempts the oldest Interactive holder if needed.
	Force bool
	// Evict is optional. When the list is full of Interactive holders, it is
	// called (without the arbiter lock held) on every Interactive holder that is
	// not already preempted; holders for which it returns true are preempted.
	// It must be a quick predicate.
	Evict func(h Holder) bool
}

// Lease is the right to keep one upstream connection open on a list.
type Lease interface {
	Holder() Holder
	// Preempted is closed when the arbiter asks to free the slot.
	// The holder must close the upstream connection and call Release.
	Preempted() <-chan struct{}
	SetPriority(p Priority)
	Release() // idempotent
}

// Options configures an Arbiter. Zero values select the defaults.
type Options struct {
	PreemptTimeout time.Duration    // default 5s
	ReleaseGrace   time.Duration    // default 500ms; negative disables the grace period
	Now            func() time.Time // injectable for tests; used for Holder.Since
}

const (
	defaultPreemptTimeout = 5 * time.Second
	defaultReleaseGrace   = 500 * time.Millisecond
)

// Arbiter owns the upstream connection slots of every list and decides who uses them.
// It is safe for concurrent use and starts no goroutines: waiting happens in the
// goroutine calling Acquire.
type Arbiter struct {
	opt Options

	mu    sync.Mutex
	lists map[catalog.ListID]*list
}

// list is the per-list state, guarded by Arbiter.mu.
type list struct {
	id       catalog.ListID
	capacity int
	holders  []*lease    // granted and not yet released, in grant order (oldest first)
	grace    []time.Time // expiry (real clock) of slots released recently
	waitI    []*waiter   // FIFO of Interactive requests waiting for a slot
	waitB    []*waiter   // FIFO of Background requests waiting for a slot
	changed  chan struct{}
}

type waiter struct {
	req   Request
	lease *lease
	err   error
}

// New returns an Arbiter. Every list starts with capacity 0 until SetCapacity is called.
func New(opt Options) *Arbiter {
	if opt.PreemptTimeout <= 0 {
		opt.PreemptTimeout = defaultPreemptTimeout
	}
	switch {
	case opt.ReleaseGrace == 0:
		opt.ReleaseGrace = defaultReleaseGrace
	case opt.ReleaseGrace < 0:
		opt.ReleaseGrace = 0
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	return &Arbiter{opt: opt, lists: make(map[catalog.ListID]*list)}
}

// SetCapacity sets how many upstream connections a list may use (max_connections
// of the account or the List.MaxConns override). Lowering it never preempts anybody:
// new requests are refused or queued until the holders drop below the new capacity.
// Capacity 0 makes the list unusable and fails every waiting request with ErrBusy.
func (a *Arbiter) SetCapacity(id catalog.ListID, n int) {
	if n < 0 {
		n = 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	l := a.list(id)
	l.capacity = n
	if n == 0 {
		for _, w := range slices.Concat(l.waitI, l.waitB) {
			w.err = l.busyError()
		}
		l.waitI, l.waitB = nil, nil
	} else {
		a.dispatch(l)
	}
	l.notify()
}

// Capacity returns the capacity of a list (0 if never set).
func (a *Arbiter) Capacity(id catalog.ListID) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if l, ok := a.lists[id]; ok {
		return l.capacity
	}
	return 0
}

// Snapshot returns the current holders of every known list, oldest first.
// Holders that were preempted but have not released yet are included: they still
// hold the upstream connection.
func (a *Arbiter) Snapshot() map[catalog.ListID][]Holder {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[catalog.ListID][]Holder, len(a.lists))
	for id, l := range a.lists {
		out[id] = l.holderList()
	}
	return out
}

// Acquire returns a lease on one upstream connection of req.ListID, following the
// rules of the arbiter:
//   - a free slot is granted at once;
//   - Interactive requests preempt Background holders, then the holders selected
//     by req.Evict, then (with req.Force) the oldest Interactive holder; if that is
//     not enough a *BusyError is returned without preempting anybody. Preempted
//     holders must Release within PreemptTimeout, otherwise a *BusyError is returned
//     and the slot stays with them;
//   - Background requests wait (FIFO) for a free slot until ctx is done.
//
// Waiting Interactive requests are served before Background ones, FIFO within the
// same priority. A cancelled ctx makes Acquire return ctx.Err().
func (a *Arbiter) Acquire(ctx context.Context, req Request) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	l := a.list(req.ListID)

	var (
		evicted   map[*lease]bool
		evictDone bool
	)
	for {
		if l.capacity == 0 {
			err := l.busyError()
			a.mu.Unlock()
			return nil, err
		}
		a.dispatch(l)
		if l.free() > 0 {
			le := a.grant(l, req)
			a.mu.Unlock()
			return le, nil
		}

		if req.Holder.Priority != Interactive {
			w := &waiter{req: req}
			l.waitB = append(l.waitB, w)
			return a.wait(ctx, l, w, time.Time{})
		}

		short := l.shortfall()
		if short > 0 && req.Evict != nil && !evictDone && short > l.count(Background, nil) {
			// Run the caller's predicate without our lock: it may need its own locks.
			cands := l.unpreempted(Interactive, nil)
			hs := make([]Holder, len(cands))
			for i, c := range cands {
				hs[i] = c.holder
			}
			a.mu.Unlock()
			evicted = make(map[*lease]bool)
			for i, h := range hs {
				if req.Evict(h) {
					evicted[cands[i]] = true
				}
			}
			a.mu.Lock()
			evictDone = true
			continue // the state may have changed meanwhile
		}

		if short > 0 {
			victims := l.planVictims(short, evicted, req.Force)
			if victims == nil {
				err := l.busyError()
				a.mu.Unlock()
				return nil, err
			}
			for _, v := range victims {
				v.preemptLocked()
			}
		}
		w := &waiter{req: req}
		l.waitI = append(l.waitI, w)
		deadline := time.Now().Add(a.opt.PreemptTimeout + a.opt.ReleaseGrace)
		return a.wait(ctx, l, w, deadline)
	}
}

// wait blocks until w is served, fails, ctx is done or the deadline (if any) passes.
// It is called with a.mu held and returns with it released.
func (a *Arbiter) wait(ctx context.Context, l *list, w *waiter, deadline time.Time) (Lease, error) {
	for {
		if w.lease != nil {
			a.mu.Unlock()
			return w.lease, nil
		}
		if w.err != nil {
			a.mu.Unlock()
			return nil, w.err
		}
		now := time.Now()
		if !deadline.IsZero() && !now.Before(deadline) {
			l.removeWaiter(w)
			a.dispatch(l)
			err := l.busyError()
			a.mu.Unlock()
			return nil, err
		}
		wake := deadline
		if g, ok := l.nextGraceExpiry(); ok && (wake.IsZero() || g.Before(wake)) {
			wake = g
		}
		changed := l.changed
		a.mu.Unlock()

		var (
			timer  *time.Timer
			timerC <-chan time.Time
		)
		if !wake.IsZero() {
			timer = time.NewTimer(wake.Sub(now))
			timerC = timer.C
		}
		select {
		case <-changed:
		case <-timerC:
		case <-ctx.Done():
		}
		if timer != nil {
			timer.Stop()
		}

		a.mu.Lock()
		if err := ctx.Err(); err != nil {
			if w.lease != nil {
				// Granted while we were giving up: hand the slot back untouched.
				a.releaseLocked(w.lease, false)
			} else {
				l.removeWaiter(w)
				a.dispatch(l)
				l.notify()
			}
			a.mu.Unlock()
			return nil, err
		}
		a.dispatch(l)
	}
}

// list returns the state of id, creating it if needed. Requires a.mu.
func (a *Arbiter) list(id catalog.ListID) *list {
	l, ok := a.lists[id]
	if !ok {
		l = &list{id: id, changed: make(chan struct{})}
		a.lists[id] = l
	}
	return l
}

// grant creates a lease for req on l. Requires a.mu and a free slot.
func (a *Arbiter) grant(l *list, req Request) *lease {
	h := req.Holder
	h.Since = a.opt.Now()
	le := &lease{a: a, l: l, holder: h, preempted: make(chan struct{})}
	l.holders = append(l.holders, le)
	return le
}

// dispatch expires grace periods and hands free slots to waiters, Interactive
// first, FIFO within each priority. Requires a.mu.
func (a *Arbiter) dispatch(l *list) {
	l.expireGrace(time.Now())
	granted := false
	for l.free() > 0 && len(l.waitI)+len(l.waitB) > 0 {
		var w *waiter
		if len(l.waitI) > 0 {
			w, l.waitI = l.waitI[0], l.waitI[1:]
		} else {
			w, l.waitB = l.waitB[0], l.waitB[1:]
		}
		w.lease = a.grant(l, w.req)
		granted = true
	}
	if granted {
		l.notify()
	}
}

// releaseLocked gives the slot of le back. Requires a.mu.
func (a *Arbiter) releaseLocked(le *lease, grace bool) {
	if le.released {
		return
	}
	le.released = true
	l := le.l
	if i := slices.Index(l.holders, le); i >= 0 {
		l.holders = slices.Delete(l.holders, i, i+1)
	}
	if grace && a.opt.ReleaseGrace > 0 {
		l.grace = append(l.grace, time.Now().Add(a.opt.ReleaseGrace))
	}
	a.dispatch(l)
	l.notify()
}

// notify wakes every goroutine waiting on l. Requires a.mu.
func (l *list) notify() {
	close(l.changed)
	l.changed = make(chan struct{})
}

func (l *list) free() int {
	return l.capacity - len(l.holders) - len(l.grace)
}

func (l *list) expireGrace(now time.Time) {
	l.grace = slices.DeleteFunc(l.grace, func(t time.Time) bool { return !now.Before(t) })
}

func (l *list) nextGraceExpiry() (time.Time, bool) {
	if len(l.grace) == 0 {
		return time.Time{}, false
	}
	return slices.MinFunc(l.grace, func(x, y time.Time) int { return x.Compare(y) }), true
}

// shortfall is how many more holders must be preempted for one more Interactive
// request to be served once every pending preemption and grace period is over,
// given the Interactive requests already queued ahead of it.
func (l *list) shortfall() int {
	return len(l.waitI) + 1 + l.count(Interactive, nil) + l.count(Background, nil) - l.capacity
}

// unpreempted returns the holders with priority p that were not asked to leave
// yet and are not in skip, oldest first.
func (l *list) unpreempted(p Priority, skip map[*lease]bool) []*lease {
	var out []*lease
	for _, le := range l.holders {
		if !le.isPreempted && le.holder.Priority == p && !skip[le] {
			out = append(out, le)
		}
	}
	return out
}

func (l *list) count(p Priority, skip map[*lease]bool) int {
	return len(l.unpreempted(p, skip))
}

// planVictims chooses the holders to preempt to cover short slots: Background
// holders first (oldest first), then every holder selected by Evict, then with
// force the oldest Interactive holders. It returns nil if short cannot be covered.
func (l *list) planVictims(short int, evicted map[*lease]bool, force bool) []*lease {
	var victims []*lease
	bg := l.unpreempted(Background, nil)
	n := min(short, len(bg))
	victims = append(victims, bg[:n]...)
	short -= n
	if short > 0 && len(evicted) > 0 {
		for _, le := range l.unpreempted(Interactive, nil) {
			if evicted[le] {
				victims = append(victims, le)
				short--
			}
		}
	}
	if short > 0 && force {
		chosen := make(map[*lease]bool, len(victims))
		for _, v := range victims {
			chosen[v] = true
		}
		in := l.unpreempted(Interactive, chosen)
		slices.SortStableFunc(in, func(x, y *lease) int { return x.holder.Since.Compare(y.holder.Since) })
		n := min(short, len(in))
		victims = append(victims, in[:n]...)
		short -= n
	}
	if short > 0 {
		return nil
	}
	return victims
}

func (l *list) removeWaiter(w *waiter) {
	l.waitI = slices.DeleteFunc(l.waitI, func(x *waiter) bool { return x == w })
	l.waitB = slices.DeleteFunc(l.waitB, func(x *waiter) bool { return x == w })
}

func (l *list) holderList() []Holder {
	out := make([]Holder, len(l.holders))
	for i, le := range l.holders {
		out[i] = le.holder
	}
	return out
}

func (l *list) busyError() *BusyError {
	return &BusyError{ListID: l.id, Holders: l.holderList()}
}

// lease implements Lease. Mutable fields are guarded by Arbiter.mu.
type lease struct {
	a           *Arbiter
	l           *list
	holder      Holder
	preempted   chan struct{}
	isPreempted bool
	released    bool
}

func (le *lease) Holder() Holder {
	le.a.mu.Lock()
	defer le.a.mu.Unlock()
	return le.holder
}

func (le *lease) Preempted() <-chan struct{} { return le.preempted }

// SetPriority changes the priority of the lease. It never preempts anybody.
func (le *lease) SetPriority(p Priority) {
	le.a.mu.Lock()
	defer le.a.mu.Unlock()
	if le.released {
		return
	}
	le.holder.Priority = p
}

func (le *lease) Release() {
	le.a.mu.Lock()
	defer le.a.mu.Unlock()
	le.a.releaseLocked(le, true)
}

// preemptLocked asks the holder to leave. Requires a.mu.
func (le *lease) preemptLocked() {
	if le.isPreempted || le.released {
		return
	}
	le.isPreempted = true
	close(le.preempted)
}
