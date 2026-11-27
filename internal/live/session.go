package live

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/slots"
)

const (
	readChunk            = 64 << 10
	maxRingBytes         = 256 << 20 // hard cap per channel, whatever the bitrate
	alignWindow          = 2 * time.Second
	maxWriteBytes        = 1 << 20
	discontinuity        = 30 * time.Second
	dedupMaxBytes        = 8 << 20 // give up deduplicating/PSI-syncing after this much data
	startExtraWait       = 5 * time.Second
	shortEOFWindow       = 5 * time.Second
	rapidDoubleEOFWindow = 30 * time.Second
	longStableWindow     = 60 * time.Second
)

var backoffSteps = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 5 * time.Second}

// session is one upstream connection for one channel, shared by its subscribers.
type session struct {
	e          *Engine
	stream     catalog.Stream
	capable4K  bool
	initClient ClientInfo
	ctx        context.Context
	cancel     context.CancelFunc

	started  chan struct{} // closed when the initial lease is obtained (or failed)
	done     chan struct{} // closed when the run loop has finished and the lease is released
	startErr error
	since    time.Time

	// Owned by Subscribe (before go s.run) and then exclusively by s.run().
	curLease     slots.Lease
	curLeaseStop chan struct{}

	mu         sync.Mutex
	active     catalog.Stream
	running    bool
	hasLease   bool
	leaseList  catalog.ListID
	ring       *ring
	notify     chan struct{}
	subs       map[*Subscription]struct{}
	stopping   bool   // removed from the engine: no new subscribers
	ended      bool   // run loop finished
	drain      bool   // on end, let subscribers read what is buffered
	endReason  string // why the session ended
	state      string
	reconnects int
	failovers  int
	linger     *time.Timer

	// PSI cache: last PAT and PMT packets, sent to every new reader first.
	pat     []byte
	pmtPIDs map[uint16]bool
	pmt     map[uint16][]byte

	// ingest state, only touched by the run goroutine
	clk       mediaClock
	al        aligner
	dedup     bool
	dedupRef  time.Duration
	dedupN    int
	awaitPSI  bool
	awaitPSIN int
	lastData  atomic.Int64 // unix nanos of the last byte received
	obsStream int64        // stream ID currently open in Observer (0 = none)
}

// mediaClock turns PCR values into a continuous, monotonic media time.
type mediaClock struct {
	have    bool
	lastPCR time.Duration
	media   time.Duration
}

func (c *mediaClock) observe(pcr time.Duration) {
	if !c.have {
		c.have, c.lastPCR = true, pcr
		return
	}
	d := pcrDelta(c.lastPCR, pcr)
	if d < 0 || d > discontinuity {
		d = 0 // discontinuity: keep the media time continuous
	}
	c.media += d
	c.lastPCR = pcr
}

func newSession(e *Engine, s catalog.Stream, c ClientInfo) *session {
	ctx, cancel := context.WithCancel(e.ctx)
	return &session{
		e:          e,
		stream:     s,
		active:     s,
		capable4K:  c.isCapable4K(),
		initClient: c,
		ctx:        ctx,
		cancel:     cancel,
		started:    make(chan struct{}),
		done:       make(chan struct{}),
		since:      e.now(),
		ring:       newRing(e.opt.Buffer, maxRingBytes),
		notify:     make(chan struct{}),
		subs:       make(map[*Subscription]struct{}),
		state:      "starting",
		pmtPIDs:    make(map[uint16]bool),
		pmt:        make(map[uint16][]byte),
	}
}

func (s *session) attachLease(lease slots.Lease, listID catalog.ListID) {
	stop := make(chan struct{})
	s.curLease = lease
	s.curLeaseStop = stop
	s.mu.Lock()
	s.hasLease = true
	s.leaseList = listID
	s.mu.Unlock()

	s.e.wg.Add(1)
	go func() {
		defer s.e.wg.Done()
		select {
		case <-lease.Preempted():
			s.stop("preempted", false)
		case <-stop:
		case <-s.ctx.Done():
		}
	}()
}

func (s *session) releaseCurrentLease() {
	if s.curLease == nil {
		return
	}
	close(s.curLeaseStop)
	le := s.curLease
	s.curLease = nil
	s.curLeaseStop = nil
	s.mu.Lock()
	s.hasLease = false
	s.leaseList = 0
	s.mu.Unlock()
	le.Release()
}

func (s *session) repClient() ClientInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.subs) == 1 {
		for sub := range s.subs {
			return sub.client
		}
	}
	if len(s.subs) > 1 {
		for sub := range s.subs {
			return ClientInfo{Name: sub.client.Name, Addr: sub.client.Addr}
		}
	}
	return s.initClient
}

func (s *session) beginObserver(streamID int64) {
	if s.obsStream == streamID {
		return
	}
	if s.obsStream != 0 {
		s.e.obs.SessionEnded(s.obsStream, "failover")
	}
	s.obsStream = streamID
	s.e.obs.SessionStarted(streamID)
}

func (s *session) endObserver(reason string) {
	if s.obsStream != 0 {
		s.e.obs.SessionEnded(s.obsStream, reason)
		s.obsStream = 0
	}
}

// wake signals readers that something changed. Requires s.mu.
func (s *session) wake() {
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *session) setState(st string) {
	s.mu.Lock()
	s.state = st
	s.mu.Unlock()
}

// run owns the upstream connection until the session stops.
func (s *session) run() {
	defer s.e.wg.Done()
	reason := s.loop()

	s.e.detach(s)
	s.mu.Lock()
	if s.endReason == "" {
		s.endReason = reason
	}
	reason = s.endReason
	s.ended = true
	s.state = "ended"
	if s.linger != nil {
		s.linger.Stop()
	}
	s.wake()
	s.mu.Unlock()

	s.releaseCurrentLease()
	s.endObserver(reason)
	close(s.done)
	s.e.log.Info("live session ended", "stream", s.stream.ID, "name", s.stream.Name, "reason", reason)
}

func (s *session) ensureLeaseFor(target catalog.Stream) error {
	s.mu.Lock()
	sameList := s.hasLease && s.leaseList == target.ListID
	s.mu.Unlock()
	if sameList && s.curLease != nil {
		return nil
	}

	// Cross-list switch: release the previous list's lease before acquiring the new one.
	s.releaseCurrentLease()
	c := s.repClient()
	lease, err := s.e.opt.Arbiter.Acquire(s.ctx, slots.Request{
		ListID: target.ListID,
		Holder: slots.Holder{
			Purpose:  "live",
			Key:      liveKey(s.stream.ID),
			Client:   c.label(),
			Priority: slots.Interactive,
		},
		Evict: func(h slots.Holder) bool { return s.e.Evictable(h, c) },
	})
	if err != nil {
		return err
	}
	s.attachLease(lease, target.ListID)
	return nil
}

func (s *session) prepareStreamSwitch(nextID, lastOpenedID int64) {
	switch {
	case lastOpenedID == 0:
		s.dedup, s.dedupN = false, 0
		s.awaitPSI, s.awaitPSIN = false, 0
	case nextID == lastOpenedID:
		s.dedup, s.dedupRef, s.dedupN = s.clk.have, s.clk.lastPCR, 0
		s.awaitPSI, s.awaitPSIN = false, 0
	default:
		// Different encoder: independent PCR clock and potentially different PIDs.
		s.dedup, s.dedupN = false, 0
		s.clk.have = false
		s.awaitPSI, s.awaitPSIN = true, 0
		s.mu.Lock()
		s.pat = nil
		clear(s.pmtPIDs)
		clear(s.pmt)
		s.mu.Unlock()
	}
}

func (s *session) recordFailover(from, to catalog.Stream, reason string) {
	s.mu.Lock()
	s.state = "reconnecting"
	s.failovers++
	s.active = to
	s.mu.Unlock()

	if s.e.fobs != nil {
		s.e.fobs.Failover(s.stream.ID, from.ID, to.ID, reason)
	}
	s.e.log.Info("live failover",
		"stream", s.stream.ID,
		"from_stream", from.ID,
		"from_list", from.ListID,
		"to_stream", to.ID,
		"to_list", to.ListID,
		"reason", reason,
	)
}

func (s *session) loop() string {
	s.mu.Lock()
	cur := s.active
	s.mu.Unlock()

	var (
		lastOpenedID   int64
		consecutiveEOF int
		lastEOFAt      time.Time
		step           int
		roundTried     = make(map[int64]bool)
	)
	s.lastData.Store(s.e.now().UnixNano())

	for {
		if s.ctx.Err() != nil {
			return "stopped"
		}

		// Ensure we hold an upstream connection slot on cur.ListID.
		if err := s.ensureLeaseFor(cur); err != nil {
			if s.ctx.Err() != nil {
				return "stopped"
			}
			roundTried[cur.ID] = true
			if next, ok := s.pickUntried(roundTried); ok {
				s.recordFailover(cur, next, err.Error())
				cur = next
				continue
			}
			if s.outageExceeded() {
				s.stop("upstream outage", true)
				return "upstream outage"
			}
			if !s.waitBackoff(&step, err.Error(), cur, &cur, roundTried) {
				return "stopped"
			}
			continue
		}

		s.mu.Lock()
		s.active = cur
		s.mu.Unlock()
		s.beginObserver(cur.ID)
		s.prepareStreamSwitch(cur.ID, lastOpenedID)

		openedAt := s.e.now()
		body, err := s.e.opt.Opener.Open(s.ctx, cur)
		var (
			got       bool
			runDur    time.Duration
			unhealthy bool
		)
		if err == nil {
			lastOpenedID = cur.ID
			s.al.reset()
			s.setState("streaming")
			got, err = s.ingest(body, cur.ID)
			_ = body.Close()
			runDur = s.e.now().Sub(openedAt)

			if s.ctx.Err() != nil {
				return "stopped"
			}

			if err == nil && got && runDur >= shortEOFWindow {
				// Clean EOF after sustained playback: normal reconnect unless rapid double EOF.
				now := s.e.now()
				if runDur >= longStableWindow || lastEOFAt.IsZero() || now.Sub(lastEOFAt) >= rapidDoubleEOFWindow {
					consecutiveEOF = 1
				} else {
					consecutiveEOF++
				}
				lastEOFAt = now
				if consecutiveEOF >= 2 {
					unhealthy = true
					err = errors.New("rapid repeated upstream EOF")
				} else {
					step = 0
					clear(roundTried)
				}
			} else {
				unhealthy = true
				if got && runDur >= shortEOFWindow {
					// Stream delivered sustained media before stalling/failing: reset round backoff.
					step = 0
					clear(roundTried)
				}
			}
		} else {
			unhealthy = true
		}

		if s.ctx.Err() != nil {
			return "stopped"
		}
		if s.outageExceeded() {
			s.stop("upstream outage", true)
			return "upstream outage"
		}

		reasonText := "upstream closed"
		if err != nil {
			reasonText = err.Error()
		}

		if unhealthy {
			s.e.markCooldown(cur.ID)
			roundTried[cur.ID] = true
			consecutiveEOF = 0

			if next, ok := s.pickUntried(roundTried); ok && next.ID != cur.ID {
				s.recordFailover(cur, next, reasonText)
				cur = next
				continue
			}
		}

		if !s.waitBackoff(&step, reasonText, cur, &cur, roundTried) {
			return "stopped"
		}
	}
}

func (s *session) pickUntried(roundTried map[int64]bool) (catalog.Stream, bool) {
	cands := s.e.candidates(s.ctx, s.stream, s.capable4K)
	for _, c := range cands {
		if !roundTried[c.ID] {
			return c, true
		}
	}
	return catalog.Stream{}, false
}

func (s *session) outageExceeded() bool {
	outage := s.e.now().Sub(time.Unix(0, s.lastData.Load()))
	return outage > s.e.opt.MaxOutage
}

func (s *session) waitBackoff(step *int, reasonText string, cur catalog.Stream, nextOut *catalog.Stream, roundTried map[int64]bool) bool {
	s.mu.Lock()
	s.state = "reconnecting"
	s.reconnects++
	s.mu.Unlock()
	s.e.obs.Reconnect(cur.ID, reasonText)
	s.e.log.Info("live reconnect", "stream", s.stream.ID, "source", cur.ID, "reason", reasonText)

	clear(roundTried)
	cands := s.e.candidates(s.ctx, s.stream, s.capable4K)
	if len(cands) > 0 && cands[0].ID != cur.ID {
		s.recordFailover(cur, cands[0], reasonText)
		*nextOut = cands[0]
	}

	wait := backoffSteps[min(*step, len(backoffSteps)-1)]
	*step++
	select {
	case <-s.ctx.Done():
		return false
	case <-time.After(wait):
		return true
	}
}

var errStall = errors.New("upstream stalled")

// ingest reads body until EOF, error or stall. It reports whether any data was accepted.
func (s *session) ingest(body io.ReadCloser, obsStreamID int64) (bool, error) {
	var stalled atomic.Bool
	timer := time.AfterFunc(s.e.opt.StallTimeout, func() {
		stalled.Store(true)
		_ = body.Close()
	})
	defer timer.Stop()

	got := false
	buf := make([]byte, readChunk)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			timer.Reset(s.e.opt.StallTimeout)
			now := s.e.now()
			s.lastData.Store(now.UnixNano())
			s.e.obs.UpstreamBytes(obsStreamID, n, now)
			if s.accept(s.al.feed(buf[:n])) {
				got = true
			}
		}
		if err != nil {
			if stalled.Load() {
				return got, errStall
			}
			if errors.Is(err, io.EOF) {
				return got, nil
			}
			return got, fmt.Errorf("read: %w", err)
		}
	}
}

// accept processes aligned packets: PSI cache, dedup after a reconnect, PSI sync after failover,
// media clock, and ring append.
func (s *session) accept(pkts []byte) bool {
	if len(pkts) == 0 {
		return false
	}
	seg := segment{start: s.clk.media}
	from := 0
	if s.dedup || s.awaitPSI {
		from = -1
	}
	s.mu.Lock()
	for off := 0; off < len(pkts); off += pktSize {
		p := pkts[off : off+pktSize]
		s.cachePSI(p)
		if from < 0 {
			if s.awaitPSI {
				s.awaitPSIN += pktSize
				if len(s.pat) > 0 || s.awaitPSIN > dedupMaxBytes {
					from = off
					s.awaitPSI = false
				} else {
					continue
				}
			} else if s.dedup {
				pcr, ok := pktPCR(p)
				s.dedupN += pktSize
				switch {
				case ok:
					d := pcrDelta(s.dedupRef, pcr)
					if d > 0 || d < -discontinuity {
						from = off // fresh data, or a discontinuity: accept from here
						s.dedup = false
					} else {
						continue // replay of data we already have
					}
				case s.dedupN > dedupMaxBytes:
					from = off
					s.dedup = false
				default:
					continue
				}
			}
		}
		rel := off - from
		if pcr, ok := pktPCR(p); ok {
			s.clk.observe(pcr)
			seg.pcr = append(seg.pcr, rel)
			if pktRandomAccess(p) {
				seg.ra = append(seg.ra, rel)
			}
		}
	}
	if from < 0 {
		s.mu.Unlock()
		return false
	}
	seg.data = pkts[from:]
	if !s.clk.have {
		seg.start = 0
	}
	seg.end = s.clk.media
	s.ring.append(seg)
	s.wake()
	s.mu.Unlock()
	return true
}

// cachePSI remembers the last PAT and PMT packets. Requires s.mu.
func (s *session) cachePSI(p []byte) {
	pid := pktPID(p)
	if pid == pidPAT && pktPUSI(p) {
		s.pat = append(s.pat[:0], p...)
		for _, pm := range patPMTPIDs(p) {
			s.pmtPIDs[pm] = true
		}
		return
	}
	if s.pmtPIDs[pid] && pktPUSI(p) {
		s.pmt[pid] = append(s.pmt[pid][:0], p...)
	}
}

// psi returns PAT+PMT to send before the first data of a reader. Requires s.mu.
func (s *session) psi() []byte {
	if len(s.pat) == 0 {
		return nil
	}
	out := append([]byte(nil), s.pat...)
	for _, p := range s.pmt {
		out = append(out, p...)
	}
	return out
}

// stop ends the session. drain lets subscribers read what is already buffered.
func (s *session) stop(reason string, drain bool) {
	s.e.detach(s)
	s.mu.Lock()
	if !s.stopping {
		s.stopping = true
		s.endReason = reason
		s.drain = drain
	}
	s.wake()
	s.mu.Unlock()
	s.cancel()
}

// startLinger is called when the last subscriber leaves. Requires s.mu.
func (s *session) startLinger() {
	if s.linger != nil {
		s.linger.Stop()
	}
	s.state = "lingering"
	s.linger = time.AfterFunc(s.e.opt.Linger, func() {
		if s.e.stopIfIdle(s) {
			s.stop("linger", false)
		}
	})
}
