package health

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

const (
	// ScoreOK indicates a reliable channel.
	ScoreOK = "ok"
	// ScoreUnstable indicates a channel with noticeable pauses, burstiness, or occasional reconnects.
	ScoreUnstable = "instabile"
	// ScorePoor indicates an unreliable channel with frequent reconnects, long stalls, or heavy burstiness.
	ScorePoor = "pessimo"

	defaultFlushInterval     = 5 * time.Minute
	defaultRetentionInterval = time.Hour
	defaultRetentionAge      = 90 * 24 * time.Hour
	persistTimeout           = 5 * time.Second

	// Scoring thresholds for Classify:
	//   - pessimo:   reconnects/hour > 2.0  OR max gap > 8s  OR zero-byte seconds > 50%
	//   - instabile: reconnects/hour > 0.5  OR max gap > 3s  OR zero-byte seconds > 20%
	//   - ok:        everything else
	poorReconnectsPerH     = 2.0
	poorMaxGap             = 8 * time.Second
	poorZeroSecondsPct     = 50.0
	unstableReconnectsPerH = 0.5
	unstableMaxGap         = 3 * time.Second
	unstableZeroSecondsPct = 20.0
)

var (
	_ live.Observer         = (*Recorder)(nil)
	_ live.FailoverObserver = (*Recorder)(nil)
)

// ChannelHealth summarizes observed stream quality for a single channel over a time window.
type ChannelHealth struct {
	StreamID       int64
	Name           string
	Sessions       int
	Hours          float64
	ZeroSecondsPct float64
	MaxGap         time.Duration
	ReconnectsPerH float64
	Score          string // "ok" | "instabile" | "pessimo"
}

type activeSession struct {
	streamID  int64
	listLabel string
	startedAt time.Time

	// Guarded by Recorder.mu.
	lastByteAt   time.Time
	bytes        int64
	zeroSecs     int64
	maxGap       time.Duration
	reconnects   int
	overruns     int
	cursorBucket int64 // highest 1-second bucket index accounted for (-1 initially)

	// Guarded by persistMu (never acquired while holding Recorder.mu).
	persistMu sync.Mutex
	dbID      int64
	finalized bool
}

type sessionRecord struct {
	streamID   int64
	startedAt  time.Time
	duration   time.Duration
	bytes      int64
	zeroSecs   int64
	maxGap     time.Duration
	reconnects int
	overruns   int
}

// Recorder observes live.Engine sessions, computes 1-second windowed stream health
// statistics in O(1) time per callback, persists records to SQLite, and exposes
// Prometheus metrics.
type Recorder struct {
	st  *store.Store
	now func() time.Time

	flushInterval     time.Duration
	retentionInterval time.Duration
	retentionAge      time.Duration

	mu         sync.Mutex
	sessions   map[int64]*activeSession
	streamList map[int64]string
	sources    Sources

	lastSyncSuccess map[catalog.ListID]time.Time

	// Prometheus counters updated directly from observer/VOD hooks.
	upstreamBytes    *prometheus.CounterVec
	liveReconnects   *prometheus.CounterVec
	liveFailovers    prometheus.Counter
	liveZeroSeconds  *prometheus.CounterVec
	vodHits          prometheus.Counter
	vodUpstreamBytes prometheus.Counter
}

// NewRecorder creates a Recorder backed by st (may be nil in unit tests) and
// registers its Prometheus metrics on reg (may be nil). If now is nil, time.Now is used.
func NewRecorder(st *store.Store, reg prometheus.Registerer, now func() time.Time) *Recorder {
	if now == nil {
		now = time.Now
	}
	r := &Recorder{
		st:                st,
		now:               now,
		flushInterval:     defaultFlushInterval,
		retentionInterval: defaultRetentionInterval,
		retentionAge:      defaultRetentionAge,
		sessions:          make(map[int64]*activeSession),
		streamList:        make(map[int64]string),
		lastSyncSuccess:   make(map[catalog.ListID]time.Time),
		upstreamBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "iptvp_upstream_bytes_total",
			Help: "Total upstream bytes received for live streams.",
		}, []string{"list"}),
		liveReconnects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "iptvp_live_reconnects_total",
			Help: "Total live upstream reconnects.",
		}, []string{"list"}),
		liveFailovers: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "iptvp_live_failovers_total",
			Help: "Total automatic source failovers across live sessions.",
		}),
		liveZeroSeconds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "iptvp_live_zero_seconds_total",
			Help: "Total 1-second windows with zero upstream bytes received during live sessions.",
		}, []string{"list"}),
		vodHits: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "iptvp_vod_hits_total",
			Help: "Total VOD requests served directly from the complete local cache.",
		}),
		vodUpstreamBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "iptvp_vod_upstream_bytes_total",
			Help: "Total bytes read from upstream for VOD downloads and passthrough.",
		}),
	}
	if reg != nil {
		reg.MustRegister(
			r.upstreamBytes,
			r.liveReconnects,
			r.liveFailovers,
			r.liveZeroSeconds,
			r.vodHits,
			r.vodUpstreamBytes,
			newStateCollector(r),
		)
	}
	return r
}

// SessionStarted implements live.Observer.
func (r *Recorder) SessionStarted(streamID int64) {
	listLabel := r.resolveListLabel(streamID)
	now := r.now()

	r.mu.Lock()
	var prev *activeSession
	var prevRec sessionRecord
	var prevZero int64
	var prevLbl string
	if existing := r.sessions[streamID]; existing != nil {
		prev = existing
		prevRec, prevZero = existing.snapshotLocked(now)
		prevLbl = existing.listLabel
	}
	r.sessions[streamID] = &activeSession{
		streamID:     streamID,
		listLabel:    listLabel,
		startedAt:    now,
		cursorBucket: -1,
	}
	r.mu.Unlock()

	if prev != nil {
		if prevZero > 0 {
			r.liveZeroSeconds.WithLabelValues(prevLbl).Add(float64(prevZero))
		}
		ctx, cancel := context.WithTimeout(context.Background(), persistTimeout)
		_ = r.persistSession(ctx, prev, prevRec, true)
		cancel()
	}

	// Initialize per-list counter series so they appear in /metrics even when zero.
	r.upstreamBytes.WithLabelValues(listLabel)
	r.liveReconnects.WithLabelValues(listLabel)
	r.liveZeroSeconds.WithLabelValues(listLabel)
}

// Failover implements live.FailoverObserver.
func (r *Recorder) Failover(_, _, _ int64, _ string) {
	r.liveFailovers.Inc()
}

// UpstreamBytes implements live.Observer.
func (r *Recorder) UpstreamBytes(streamID int64, n int, at time.Time) {
	if n <= 0 {
		return
	}
	if at.IsZero() {
		at = r.now()
	}

	r.mu.Lock()
	s := r.sessions[streamID]
	if s == nil {
		r.mu.Unlock()
		return
	}
	ref := s.lastByteAt
	if ref.IsZero() {
		ref = s.startedAt
	}
	if gap := at.Sub(ref); gap > s.maxGap {
		s.maxGap = gap
	}
	if at.After(s.lastByteAt) {
		s.lastByteAt = at
	}
	s.bytes += int64(n)

	b := bucketOf(s.startedAt, at)
	var zeroDelta int64
	if b > s.cursorBucket {
		zeroDelta = b - s.cursorBucket - 1
		if zeroDelta > 0 {
			s.zeroSecs += zeroDelta
		}
		s.cursorBucket = b
	}
	listLabel := s.listLabel
	r.mu.Unlock()

	r.upstreamBytes.WithLabelValues(listLabel).Add(float64(n))
	if zeroDelta > 0 {
		r.liveZeroSeconds.WithLabelValues(listLabel).Add(float64(zeroDelta))
	}
}

// Reconnect implements live.Observer.
func (r *Recorder) Reconnect(streamID int64, _ string) {
	r.mu.Lock()
	s := r.sessions[streamID]
	if s == nil {
		r.mu.Unlock()
		return
	}
	s.reconnects++
	listLabel := s.listLabel
	r.mu.Unlock()

	r.liveReconnects.WithLabelValues(listLabel).Inc()
}

// SubscriberOverrun implements live.Observer.
func (r *Recorder) SubscriberOverrun(streamID int64) {
	r.mu.Lock()
	if s := r.sessions[streamID]; s != nil {
		s.overruns++
	}
	r.mu.Unlock()
}

// SessionEnded implements live.Observer.
func (r *Recorder) SessionEnded(streamID int64, _ string) {
	now := r.now()

	r.mu.Lock()
	s := r.sessions[streamID]
	if s == nil {
		r.mu.Unlock()
		return
	}
	delete(r.sessions, streamID)
	rec, zeroDelta := s.snapshotLocked(now)
	listLabel := s.listLabel
	r.mu.Unlock()

	if zeroDelta > 0 {
		r.liveZeroSeconds.WithLabelValues(listLabel).Add(float64(zeroDelta))
	}

	ctx, cancel := context.WithTimeout(context.Background(), persistTimeout)
	defer cancel()
	_ = r.persistSession(ctx, s, rec, true)
}

// Run periodically flushes long-running sessions (every 5 minutes) and prunes
// records older than 90 days until ctx is cancelled.
func (r *Recorder) Run(ctx context.Context) error {
	_ = r.pruneOld(ctx)

	flushTicker := time.NewTicker(r.flushInterval)
	defer flushTicker.Stop()

	retainTicker := time.NewTicker(r.retentionInterval)
	defer retainTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			fctx, cancel := context.WithTimeout(context.Background(), persistTimeout)
			r.flushActive(fctx)
			cancel()
			return ctx.Err()
		case <-flushTicker.C:
			r.flushActive(ctx)
		case <-retainTicker.C:
			_ = r.pruneOld(ctx)
		}
	}
}

// Summary aggregates stream health records starting at or after since, returning
// channels ranked worst-first.
func (r *Recorder) Summary(ctx context.Context, since time.Time) ([]ChannelHealth, error) {
	if r.st == nil {
		return nil, nil
	}
	rows, err := r.st.DB().QueryContext(ctx, `
		SELECT
			h.stream_id,
			COALESCE(NULLIF(s.custom_name, ''), s.name, '') AS name,
			COUNT(*) AS sessions,
			COALESCE(SUM(h.duration_ns), 0) AS total_dur_ns,
			COALESCE(SUM(h.zero_seconds), 0) AS total_zero_secs,
			COALESCE(MAX(h.max_gap_ns), 0) AS max_gap_ns,
			COALESCE(SUM(h.reconnects), 0) AS total_reconnects
		FROM stream_health h
		LEFT JOIN streams s ON s.id = h.stream_id
		WHERE h.started_at >= ?
		GROUP BY h.stream_id
	`, since.UTC().UnixNano())
	if err != nil {
		return nil, fmt.Errorf("health: summary query: %w", err)
	}
	defer rows.Close()

	var out []ChannelHealth
	for rows.Next() {
		var (
			streamID        int64
			name            string
			sessions        int
			totalDurNs      int64
			totalZeroSecs   int64
			maxGapNs        int64
			totalReconnects int64
		)
		if err := rows.Scan(&streamID, &name, &sessions, &totalDurNs, &totalZeroSecs, &maxGapNs, &totalReconnects); err != nil {
			return nil, fmt.Errorf("health: summary scan: %w", err)
		}
		totalDur := time.Duration(totalDurNs)
		hours := totalDur.Hours()
		var zeroPct, reconnectsPerH float64
		if secs := totalDur.Seconds(); secs > 0 {
			zeroPct = float64(totalZeroSecs) / secs * 100.0
			if zeroPct > 100.0 {
				zeroPct = 100.0
			}
		}
		if hours > 0 {
			reconnectsPerH = float64(totalReconnects) / hours
		}
		maxGap := time.Duration(maxGapNs)
		out = append(out, ChannelHealth{
			StreamID:       streamID,
			Name:           name,
			Sessions:       sessions,
			Hours:          hours,
			ZeroSecondsPct: zeroPct,
			MaxGap:         maxGap,
			ReconnectsPerH: reconnectsPerH,
			Score:          classify(zeroPct, maxGap, reconnectsPerH),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("health: summary rows: %w", err)
	}

	slices.SortFunc(out, func(a, b ChannelHealth) int {
		if c := cmp.Compare(scoreRank(a.Score), scoreRank(b.Score)); c != 0 {
			return c
		}
		if c := cmp.Compare(b.ZeroSecondsPct, a.ZeroSecondsPct); c != 0 {
			return c
		}
		if c := cmp.Compare(b.MaxGap, a.MaxGap); c != 0 {
			return c
		}
		if c := cmp.Compare(b.ReconnectsPerH, a.ReconnectsPerH); c != 0 {
			return c
		}
		return cmp.Compare(a.StreamID, b.StreamID)
	})
	return out, nil
}

func (r *Recorder) flushActive(ctx context.Context) {
	now := r.now()

	type item struct {
		s         *activeSession
		rec       sessionRecord
		listLabel string
		zeroDelta int64
	}
	r.mu.Lock()
	items := make([]item, 0, len(r.sessions))
	for _, s := range r.sessions {
		rec, zeroDelta := s.snapshotLocked(now)
		items = append(items, item{
			s:         s,
			rec:       rec,
			listLabel: s.listLabel,
			zeroDelta: zeroDelta,
		})
	}
	r.mu.Unlock()

	for _, it := range items {
		if it.zeroDelta > 0 {
			r.liveZeroSeconds.WithLabelValues(it.listLabel).Add(float64(it.zeroDelta))
		}
		_ = r.persistSession(ctx, it.s, it.rec, false)
	}
}

func (r *Recorder) persistSession(ctx context.Context, s *activeSession, rec sessionRecord, final bool) error {
	if r.st == nil {
		return nil
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	if s.finalized {
		return nil
	}
	if final {
		s.finalized = true
	}

	db := r.st.DB()
	if s.dbID == 0 {
		res, err := db.ExecContext(ctx, `
			INSERT INTO stream_health (
				stream_id, started_at, duration_ns, bytes, zero_seconds, max_gap_ns, reconnects, overruns
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`,
			rec.streamID,
			rec.startedAt.UTC().UnixNano(),
			int64(rec.duration),
			rec.bytes,
			rec.zeroSecs,
			int64(rec.maxGap),
			rec.reconnects,
			rec.overruns,
		)
		if err != nil {
			return fmt.Errorf("health: insert stream_health: %w", err)
		}
		if id, err := res.LastInsertId(); err == nil {
			s.dbID = id
		}
		return nil
	}

	_, err := db.ExecContext(ctx, `
		UPDATE stream_health
		SET duration_ns = ?, bytes = ?, zero_seconds = ?, max_gap_ns = ?, reconnects = ?, overruns = ?
		WHERE id = ?
	`,
		int64(rec.duration),
		rec.bytes,
		rec.zeroSecs,
		int64(rec.maxGap),
		rec.reconnects,
		rec.overruns,
		s.dbID,
	)
	if err != nil {
		return fmt.Errorf("health: update stream_health: %w", err)
	}
	return nil
}

func (r *Recorder) pruneOld(ctx context.Context) error {
	if r.st == nil {
		return nil
	}
	cutoff := r.now().Add(-r.retentionAge).UTC().UnixNano()
	if _, err := r.st.DB().ExecContext(ctx, `DELETE FROM stream_health WHERE started_at < ?`, cutoff); err != nil {
		return fmt.Errorf("health: prune stream_health: %w", err)
	}
	return nil
}

func (r *Recorder) resolveListLabel(streamID int64) string {
	r.mu.Lock()
	if lbl, ok := r.streamList[streamID]; ok {
		r.mu.Unlock()
		return lbl
	}
	r.mu.Unlock()

	lbl := "unknown"
	if r.st != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if st, err := r.st.GetStream(ctx, streamID); err == nil {
			if l, err := r.st.GetList(ctx, st.ListID); err == nil {
				lbl = formatListLabel(l.ID, l.Name)
			} else {
				lbl = strconv.FormatInt(int64(st.ListID), 10)
			}
		}
	}

	r.mu.Lock()
	r.streamList[streamID] = lbl
	r.mu.Unlock()
	return lbl
}

// snapshotLocked advances completed 1-second buckets up to now and returns the
// cumulative session record and newly counted zero-byte seconds. Requires Recorder.mu.
func (s *activeSession) snapshotLocked(now time.Time) (sessionRecord, int64) {
	dur := now.Sub(s.startedAt)
	if dur < 0 {
		dur = 0
	}
	endBucket := int64(dur / time.Second)
	var zeroDelta int64
	if endBucket-1 > s.cursorBucket {
		zeroDelta = (endBucket - 1) - s.cursorBucket
		s.zeroSecs += zeroDelta
		s.cursorBucket = endBucket - 1
	}

	maxGap := s.maxGap
	ref := s.lastByteAt
	if ref.IsZero() {
		ref = s.startedAt
	}
	if tail := now.Sub(ref); tail > maxGap {
		maxGap = tail
	}

	return sessionRecord{
		streamID:   s.streamID,
		startedAt:  s.startedAt,
		duration:   dur,
		bytes:      s.bytes,
		zeroSecs:   s.zeroSecs,
		maxGap:     maxGap,
		reconnects: s.reconnects,
		overruns:   s.overruns,
	}, zeroDelta
}

func bucketOf(startedAt, at time.Time) int64 {
	d := at.Sub(startedAt)
	if d <= 0 {
		return 0
	}
	return int64(d / time.Second)
}

func classify(zeroSecondsPct float64, maxGap time.Duration, reconnectsPerH float64) string {
	if reconnectsPerH > poorReconnectsPerH || maxGap > poorMaxGap || zeroSecondsPct > poorZeroSecondsPct {
		return ScorePoor
	}
	if reconnectsPerH > unstableReconnectsPerH || maxGap > unstableMaxGap || zeroSecondsPct > unstableZeroSecondsPct {
		return ScoreUnstable
	}
	return ScoreOK
}

func scoreRank(score string) int {
	switch score {
	case ScorePoor:
		return 0
	case ScoreUnstable:
		return 1
	default:
		return 2
	}
}

func formatListLabel(id catalog.ListID, name string) string {
	if name != "" {
		return name
	}
	return strconv.FormatInt(int64(id), 10)
}

// activeSessionCount returns the number of currently active sessions tracked by the Recorder.
func (r *Recorder) activeSessionCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sessions)
}
