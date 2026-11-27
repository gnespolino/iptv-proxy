package live

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/slots"
)

// Opener opens the upstream live stream of a channel (following redirects). The caller closes the body.
type Opener interface {
	Open(ctx context.Context, s catalog.Stream) (io.ReadCloser, error)
}

// ClientInfo identifies who is watching.
type ClientInfo struct {
	ProfileID int64
	Name      string // profile name, e.g. "Salotto"
	Addr      string // remote IP
}

// Key identifies "the same client" for the channel-switch rule.
func (c ClientInfo) Key() string { return strconv.FormatInt(c.ProfileID, 10) + "@" + c.Addr }

func (c ClientInfo) label() string {
	if c.Addr == "" {
		return c.Name
	}
	return fmt.Sprintf("%s (%s)", c.Name, c.Addr)
}

// Observer receives session statistics. Calls must be quick and must not block.
type Observer interface {
	SessionStarted(streamID int64)
	UpstreamBytes(streamID int64, n int, at time.Time)
	Reconnect(streamID int64, reason string)
	SubscriberOverrun(streamID int64)
	SessionEnded(streamID int64, reason string)
}

type nopObserver struct{}

func (nopObserver) SessionStarted(int64)                {}
func (nopObserver) UpstreamBytes(int64, int, time.Time) {}
func (nopObserver) Reconnect(int64, string)             {}
func (nopObserver) SubscriberOverrun(int64)             {}
func (nopObserver) SessionEnded(int64, string)          {}

// Options configures the engine. Zero durations get the defaults documented on each field.
type Options struct {
	Arbiter      *slots.Arbiter
	Opener       Opener
	DelayFunc    func(streamID int64) time.Duration // nil = always DefaultDelay
	DefaultDelay time.Duration                      // config.LiveDelay (default 10s)
	Buffer       time.Duration                      // config.LiveBuffer (default 60s)
	Linger       time.Duration                      // config.LiveLinger (default 15s)
	StallTimeout time.Duration                      // default 8s
	MaxOutage    time.Duration                      // default 60s
	Observer     Observer                           // nil = none
	Logger       *slog.Logger
}

// Engine shares one upstream connection per channel among its subscribers.
type Engine struct {
	opt    Options
	obs    Observer
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	sessions map[int64]*session
}

// ErrClosed is returned by Subscribe after Close.
var ErrClosed = errors.New("live: engine closed")

// New creates an engine. Arbiter and Opener are required.
func New(opt Options) *Engine {
	if opt.DefaultDelay <= 0 {
		opt.DefaultDelay = 10 * time.Second
	}
	if opt.Buffer <= 0 {
		opt.Buffer = 60 * time.Second
	}
	if opt.Linger <= 0 {
		opt.Linger = 15 * time.Second
	}
	if opt.StallTimeout <= 0 {
		opt.StallTimeout = 8 * time.Second
	}
	if opt.MaxOutage <= 0 {
		opt.MaxOutage = 60 * time.Second
	}
	e := &Engine{opt: opt, obs: opt.Observer, log: opt.Logger, sessions: make(map[int64]*session)}
	if e.obs == nil {
		e.obs = nopObserver{}
	}
	if e.log == nil {
		e.log = slog.New(slog.DiscardHandler)
	}
	e.ctx, e.cancel = context.WithCancel(context.Background())
	return e
}

// Close stops every session and waits for their goroutines.
func (e *Engine) Close() error {
	e.mu.Lock()
	e.closed = true
	all := make([]*session, 0, len(e.sessions))
	for _, s := range e.sessions {
		all = append(all, s)
	}
	e.mu.Unlock()
	for _, s := range all {
		s.stop("engine closed", false)
	}
	e.cancel()
	e.wg.Wait()
	return nil
}

func (e *Engine) delay(id int64) time.Duration {
	if e.opt.DelayFunc != nil {
		if d := e.opt.DelayFunc(id); d > 0 {
			return d
		}
	}
	return e.opt.DefaultDelay
}

func liveKey(id int64) string { return "live:" + strconv.FormatInt(id, 10) }

// Subscribe joins the channel's session, creating it if needed.
// It returns *slots.BusyError when no upstream connection is available.
func (e *Engine) Subscribe(ctx context.Context, st catalog.Stream, c ClientInfo) (*Subscription, error) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, ErrClosed
	}
	s, exists := e.sessions[st.ID]
	if !exists {
		s = newSession(e, st)
		e.sessions[st.ID] = s
	}
	sub := s.addSub(c, e.delay(st.ID))
	e.mu.Unlock()

	if exists {
		select {
		case <-s.started:
		case <-ctx.Done():
			sub.Close()
			return nil, ctx.Err()
		}
		if s.startErr != nil {
			sub.Close()
			return nil, s.startErr
		}
		return sub, nil
	}

	lease, err := e.opt.Arbiter.Acquire(ctx, slots.Request{
		ListID: st.ListID,
		Holder: slots.Holder{Purpose: "live", Key: liveKey(st.ID), Client: c.label(), Priority: slots.Interactive},
		Evict:  func(h slots.Holder) bool { return e.Evictable(h, c) },
	})
	if err != nil {
		s.startErr = err
		e.detach(s)
		close(s.started)
		s.cancel()
		return nil, err
	}
	s.lease = lease
	e.wg.Add(1)
	go s.run()
	close(s.started)
	return sub, nil
}

// Evictable reports whether the live session holding h may be closed to make room for client c:
// it is lingering (no subscribers) or all its subscribers are c itself (channel switch).
// Holders that are not live sessions of this engine are never evictable here.
func (e *Engine) Evictable(h slots.Holder, c ClientInfo) bool {
	idStr, ok := strings.CutPrefix(h.Key, "live:")
	if !ok {
		return false
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.sessions[id]
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		if sub.client.Key() != c.Key() {
			return false
		}
	}
	return true
}

// ReleaseFor closes the sessions that client c is free to take over (lingering ones, or ones watched only
// by c) on list, so that what c starts next (a film, another channel) finds the upstream slot free at once.
// It waits (up to 5 s) until their upstream connections are closed and the slots released, and returns how
// many sessions were stopped.
func (e *Engine) ReleaseFor(c ClientInfo, list catalog.ListID) int {
	e.mu.Lock()
	var victims []*session
	for _, s := range e.sessions {
		if s.stream.ListID != list {
			continue
		}
		s.mu.Lock()
		own := s.lease != nil
		for sub := range s.subs {
			if sub.client.Key() != c.Key() {
				own = false
				break
			}
		}
		s.mu.Unlock()
		if own {
			victims = append(victims, s)
		}
	}
	e.mu.Unlock()
	for _, s := range victims {
		s.stop("released for the same client", false)
	}
	deadline := time.After(5 * time.Second)
	for _, s := range victims {
		select {
		case <-s.done:
		case <-deadline:
			return len(victims)
		}
	}
	return len(victims)
}

// detach removes s from the engine so that new subscribers get a fresh session.
func (e *Engine) detach(s *session) {
	e.mu.Lock()
	if e.sessions[s.stream.ID] == s {
		delete(e.sessions, s.stream.ID)
	}
	e.mu.Unlock()
}

// stopIfIdle atomically detaches s if it still has no subscribers.
func (e *Engine) stopIfIdle(s *session) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.subs) > 0 || s.stopping {
		return false
	}
	if e.sessions[s.stream.ID] == s {
		delete(e.sessions, s.stream.ID)
	}
	return true
}

// SessionInfo describes a live session for the admin panel.
type SessionInfo struct {
	StreamID      int64
	Name          string
	ListID        catalog.ListID
	Since         time.Time
	Subscribers   []ClientInfo
	BufferedAhead time.Duration // head minus the position of the furthest-behind subscriber
	Reconnects    int
	State         string // "starting", "streaming", "reconnecting", "lingering"
}

// Sessions returns a snapshot of the active sessions.
func (e *Engine) Sessions() []SessionInfo {
	e.mu.Lock()
	all := make([]*session, 0, len(e.sessions))
	for _, s := range e.sessions {
		all = append(all, s)
	}
	e.mu.Unlock()
	out := make([]SessionInfo, 0, len(all))
	for _, s := range all {
		s.mu.Lock()
		info := SessionInfo{StreamID: s.stream.ID, Name: s.stream.Name, ListID: s.stream.ListID, Since: s.since,
			Reconnects: s.reconnects, State: s.state}
		head := s.ring.head()
		for sub := range s.subs {
			info.Subscribers = append(info.Subscribers, sub.client)
			if sub.started {
				if ahead := head - s.ring.mediaAt(sub.cur); ahead > info.BufferedAhead {
					info.BufferedAhead = ahead
				}
			}
		}
		s.mu.Unlock()
		out = append(out, info)
	}
	return out
}

// Subscription is one reader of a session.
type Subscription struct {
	s       *session
	client  ClientInfo
	delay   time.Duration
	created time.Time

	// guarded by s.mu
	started bool
	cur     cursor
	pending []byte // PSI to send before data
	closed  bool
	once    sync.Once
}

// addSub registers a subscriber. Requires e.mu (and takes s.mu).
func (s *session) addSub(c ClientInfo, delay time.Duration) *Subscription {
	sub := &Subscription{s: s, client: c, delay: delay, created: time.Now()}
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	if s.linger != nil {
		s.linger.Stop()
		s.linger = nil
		if s.state == "lingering" {
			s.state = "streaming"
		}
	}
	s.mu.Unlock()
	return sub
}

// Close detaches the subscriber; the session lingers when it was the last one.
func (sub *Subscription) Close() {
	sub.once.Do(func() {
		s := sub.s
		s.mu.Lock()
		sub.closed = true
		delete(s.subs, sub)
		if len(s.subs) == 0 && !s.stopping && !s.ended && s.lease != nil {
			s.startLinger()
		}
		s.wake()
		s.mu.Unlock()
	})
}

// WriteTo writes the stream to w until ctx is done, the session ends or w fails.
// If w implements http.Flusher it is flushed after every write.
func (sub *Subscription) WriteTo(ctx context.Context, w io.Writer) (int64, error) {
	fl, _ := w.(http.Flusher)
	var total int64
	for {
		chunks, err := sub.next(ctx)
		for _, c := range chunks {
			n, werr := w.Write(c)
			total += int64(n)
			if werr != nil {
				return total, werr
			}
		}
		if len(chunks) > 0 && fl != nil {
			fl.Flush()
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
	}
}

// next returns the next data to write, blocking until there is some.
// It returns io.EOF when the session is over for this subscriber.
func (sub *Subscription) next(ctx context.Context) ([][]byte, error) {
	s := sub.s
	s.mu.Lock()
	for {
		if sub.closed {
			s.mu.Unlock()
			return nil, io.EOF
		}
		if (s.stopping || s.ended) && !s.drain {
			s.mu.Unlock()
			return nil, io.EOF
		}
		var timeout <-chan time.Time
		if !sub.started {
			if !s.ring.empty() {
				head := s.ring.head()
				target := max(head-sub.delay, s.ring.oldest())
				if head-target >= sub.delay || time.Since(sub.created) >= sub.delay+startExtraWait || s.ended {
					sub.cur = s.ring.startAt(target, alignWindow)
					sub.pending = s.psi()
					sub.started = true
				}
			}
			if !sub.started {
				if s.ended {
					s.mu.Unlock()
					return nil, io.EOF
				}
				left := sub.delay + startExtraWait - time.Since(sub.created)
				timeout = time.After(max(left, 10*time.Millisecond))
			}
		}
		if sub.started {
			if sub.cur.seq < s.ring.firstSeq() {
				// Too slow: the ring moved past us. Restart from the oldest data.
				sub.cur = s.ring.startAt(s.ring.oldest(), alignWindow)
				sub.pending = s.psi()
				s.e.obs.SubscriberOverrun(s.stream.ID)
			}
			if chunks := sub.collect(); len(chunks) > 0 {
				s.mu.Unlock()
				return chunks, nil
			}
			if s.ended {
				s.mu.Unlock()
				return nil, io.EOF
			}
		}
		wake := s.notify
		s.mu.Unlock()
		select {
		case <-wake:
		case <-timeout:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		s.mu.Lock()
	}
}

// collect gathers buffered data from the cursor on, advancing it. Requires s.mu.
func (sub *Subscription) collect() [][]byte {
	var out [][]byte
	size := 0
	if len(sub.pending) > 0 {
		out = append(out, sub.pending)
		size += len(sub.pending)
		sub.pending = nil
	}
	r := sub.s.ring
	for size < maxWriteBytes {
		seg, ok := r.get(sub.cur.seq)
		if !ok {
			break
		}
		if sub.cur.off < len(seg.data) {
			d := seg.data[sub.cur.off:]
			out = append(out, d)
			size += len(d)
		}
		sub.cur = cursor{seq: sub.cur.seq + 1}
	}
	return out
}
