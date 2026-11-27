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
	readChunk      = 64 << 10
	maxRingBytes   = 256 << 20 // hard cap per channel, whatever the bitrate
	alignWindow    = 2 * time.Second
	maxWriteBytes  = 1 << 20
	discontinuity  = 30 * time.Second
	dedupMaxBytes  = 8 << 20 // give up deduplicating after this much data without a usable PCR
	startExtraWait = 5 * time.Second
)

var backoffSteps = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 5 * time.Second}

// session is one upstream connection for one channel, shared by its subscribers.
type session struct {
	e      *Engine
	stream catalog.Stream
	ctx    context.Context
	cancel context.CancelFunc

	started  chan struct{} // closed when the lease is obtained (or failed)
	done     chan struct{} // closed when the run loop has finished and the lease is released
	startErr error
	lease    slots.Lease
	since    time.Time

	mu         sync.Mutex
	ring       *ring
	notify     chan struct{}
	subs       map[*Subscription]struct{}
	stopping   bool   // removed from the engine: no new subscribers
	ended      bool   // run loop finished
	drain      bool   // on end, let subscribers read what is buffered
	endReason  string // why the session ended
	state      string
	reconnects int
	linger     *time.Timer

	// PSI cache: last PAT and PMT packets, sent to every new reader first.
	pat     []byte
	pmtPIDs map[uint16]bool
	pmt     map[uint16][]byte

	// ingest state, only touched by the run goroutine
	clk      mediaClock
	al       aligner
	dedup    bool
	dedupRef time.Duration
	dedupN   int
	lastData atomic.Int64 // unix nanos of the last byte received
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

func newSession(e *Engine, s catalog.Stream) *session {
	ctx, cancel := context.WithCancel(e.ctx)
	return &session{
		e:       e,
		stream:  s,
		ctx:     ctx,
		cancel:  cancel,
		started: make(chan struct{}),
		done:    make(chan struct{}),
		since:   time.Now(),
		ring:    newRing(e.opt.Buffer, maxRingBytes),
		notify:  make(chan struct{}),
		subs:    make(map[*Subscription]struct{}),
		state:   "starting",
		pmtPIDs: make(map[uint16]bool),
		pmt:     make(map[uint16][]byte),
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
	obs := s.e.obs
	obs.SessionStarted(s.stream.ID)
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
	s.lease.Release()
	close(s.done)
	obs.SessionEnded(s.stream.ID, reason)
	s.e.log.Info("live session ended", "stream", s.stream.ID, "name", s.stream.Name, "reason", reason)
}

func (s *session) loop() string {
	go func() {
		select {
		case <-s.lease.Preempted():
			s.stop("preempted", false)
		case <-s.ctx.Done():
		}
	}()

	connected := false
	step := 0
	s.lastData.Store(time.Now().UnixNano())
	for {
		if s.ctx.Err() != nil {
			return "stopped"
		}
		body, err := s.e.opt.Opener.Open(s.ctx, s.stream)
		if err == nil {
			if connected {
				s.dedup, s.dedupRef, s.dedupN = s.clk.have, s.clk.lastPCR, 0
			}
			s.al.reset()
			s.setState("streaming")
			got, rerr := s.ingest(body)
			_ = body.Close()
			if got {
				connected, step = true, 0
			}
			err = rerr
		}
		if s.ctx.Err() != nil {
			return "stopped"
		}
		outage := time.Since(time.Unix(0, s.lastData.Load()))
		if outage > s.e.opt.MaxOutage {
			s.stop("upstream outage", true)
			return "upstream outage"
		}
		reasonText := "upstream closed"
		if err != nil {
			reasonText = err.Error()
		}
		s.mu.Lock()
		s.state = "reconnecting"
		s.reconnects++
		s.mu.Unlock()
		s.e.obs.Reconnect(s.stream.ID, reasonText)
		s.e.log.Info("live reconnect", "stream", s.stream.ID, "reason", reasonText)
		wait := backoffSteps[min(step, len(backoffSteps)-1)]
		step++
		select {
		case <-s.ctx.Done():
			return "stopped"
		case <-time.After(wait):
		}
	}
}

var errStall = errors.New("upstream stalled")

// ingest reads body until EOF, error or stall. It reports whether any data was accepted.
func (s *session) ingest(body io.ReadCloser) (bool, error) {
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
			now := time.Now()
			s.lastData.Store(now.UnixNano())
			s.e.obs.UpstreamBytes(s.stream.ID, n, now)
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

// accept processes aligned packets: PSI cache, dedup after a reconnect, media clock, ring append.
func (s *session) accept(pkts []byte) bool {
	if len(pkts) == 0 {
		return false
	}
	seg := segment{start: s.clk.media}
	from := 0
	if s.dedup {
		from = -1
	}
	s.mu.Lock()
	for off := 0; off < len(pkts); off += pktSize {
		p := pkts[off : off+pktSize]
		s.cachePSI(p)
		if from < 0 {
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

// lingerOrStop is called when the last subscriber leaves. Requires s.mu.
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
