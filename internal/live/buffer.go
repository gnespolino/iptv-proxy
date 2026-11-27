package live

import "time"

// segment is a run of whole TS packets appended in one go, with the media time it covers.
// Segments are immutable once appended, so readers can use their data without copying.
type segment struct {
	seq   int64
	data  []byte
	start time.Duration // media time at the first packet
	end   time.Duration // media time after the last packet (last PCR seen)
	// offsets (in data) of packets where a reader can start: random access first choice, PCR second.
	ra  []int
	pcr []int
}

// ring keeps the most recent segments within a media duration and a byte cap.
type ring struct {
	segs     []segment
	nextSeq  int64
	bytes    int
	maxDur   time.Duration
	maxBytes int
}

func newRing(maxDur time.Duration, maxBytes int) *ring {
	return &ring{maxDur: maxDur, maxBytes: maxBytes}
}

func (r *ring) empty() bool { return len(r.segs) == 0 }

func (r *ring) head() time.Duration {
	if r.empty() {
		return 0
	}
	return r.segs[len(r.segs)-1].end
}

func (r *ring) oldest() time.Duration {
	if r.empty() {
		return 0
	}
	return r.segs[0].start
}

func (r *ring) firstSeq() int64 {
	if r.empty() {
		return r.nextSeq
	}
	return r.segs[0].seq
}

func (r *ring) append(s segment) {
	s.seq = r.nextSeq
	r.nextSeq++
	r.segs = append(r.segs, s)
	r.bytes += len(s.data)
	for len(r.segs) > 1 && (r.head()-r.segs[0].end > r.maxDur || r.bytes > r.maxBytes) {
		r.bytes -= len(r.segs[0].data)
		r.segs[0] = segment{}
		r.segs = r.segs[1:]
	}
}

func (r *ring) get(seq int64) (*segment, bool) {
	i := seq - r.firstSeq()
	if i < 0 || i >= int64(len(r.segs)) {
		return nil, false
	}
	return &r.segs[i], true
}

// cursor is a reader position: segment seq + byte offset inside it.
type cursor struct {
	seq int64
	off int
}

// startAt returns an aligned cursor at or after media time t: the first random access
// packet within window after t, else the first PCR packet, else the segment start.
func (r *ring) startAt(t, window time.Duration) cursor {
	if r.empty() {
		return cursor{seq: r.nextSeq}
	}
	i := 0
	for i < len(r.segs)-1 && r.segs[i].end < t {
		i++
	}
	for j := i; j < len(r.segs) && r.segs[j].start <= t+window; j++ {
		if len(r.segs[j].ra) > 0 {
			return cursor{seq: r.segs[j].seq, off: r.segs[j].ra[0]}
		}
	}
	for j := i; j < len(r.segs) && r.segs[j].start <= t+window; j++ {
		if len(r.segs[j].pcr) > 0 {
			return cursor{seq: r.segs[j].seq, off: r.segs[j].pcr[0]}
		}
	}
	return cursor{seq: r.segs[i].seq}
}

// mediaAt returns the media time at the start of the segment holding c.
func (r *ring) mediaAt(c cursor) time.Duration {
	if s, ok := r.get(c.seq); ok {
		return s.start
	}
	return r.head()
}
