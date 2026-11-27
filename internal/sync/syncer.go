package catalogsync

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/dedup"
	"github.com/gnespolino/iptv-proxy/internal/redact"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

const (
	defaultSyncInterval     = 6 * time.Hour
	defaultInfoTTL          = 24 * time.Hour
	defaultInitialJitterMax = 30 * time.Second
	defaultPollInterval     = 30 * time.Second
	minSecretLen            = 3
)

var defaultRetryBackoffs = []time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
}

// ErrSyncRunning is returned by SyncNow when another sync is already in progress.
var ErrSyncRunning = errors.New("catalogsync: sync already running")

// UpstreamFactory creates an Upstream client for a given list.
type UpstreamFactory func(l catalog.List) Upstream

// Upstream is the subset of *upstream.Client used by Syncer.
type Upstream interface {
	AccountInfo(ctx context.Context) (upstream.AccountInfo, error)
	Snapshot(ctx context.Context) (catalog.Snapshot, error)
	SnapshotFromM3U(ctx context.Context) (catalog.Snapshot, error)
	SeriesInfo(ctx context.Context, upstreamSeriesID string) ([]catalog.SnapEpisode, json.RawMessage, error)
	VODInfo(ctx context.Context, upstreamVODID string) (json.RawMessage, error)
}

var _ Upstream = (*upstream.Client)(nil)

// Options configures a Syncer.
type Options struct {
	Store    *store.Store
	Arbiter  *slots.Arbiter
	Factory  UpstreamFactory
	Interval time.Duration // config.SyncInterval
	InfoTTL  time.Duration // default 24h
	Logger   *slog.Logger
}

// ListStatus reports the sync state of one list for the admin panel.
type ListStatus struct {
	ListID    catalog.ListID
	Running   bool
	LastRun   time.Time
	LastStats catalog.SyncStats
	LastError string
	NextRun   time.Time
	Account   *upstream.AccountInfo
}

type listState struct {
	status            ListStatus
	consecutiveErrors int
}

// Syncer keeps the local catalog store synchronized with upstream lists and
// caches lazy series/VOD info requests.
type Syncer struct {
	opt Options

	syncSem chan struct{}
	wakeup  chan struct{}

	mu     sync.Mutex
	states map[catalog.ListID]*listState

	seriesFlight flightGroup[int64, seriesInfoResult]
	vodFlight    flightGroup[int64, json.RawMessage]

	// Unexported hooks for deterministic tests.
	now              func() time.Time
	initialJitterMax time.Duration
	retryBackoffs    []time.Duration
	pollInterval     time.Duration
}

// New constructs a Syncer with the provided options.
func New(opt Options) *Syncer {
	if opt.Interval <= 0 {
		opt.Interval = defaultSyncInterval
	}
	if opt.InfoTTL <= 0 {
		opt.InfoTTL = defaultInfoTTL
	}
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	if opt.Factory == nil {
		opt.Factory = func(l catalog.List) Upstream {
			return upstream.New(l, upstream.Options{})
		}
	}
	return &Syncer{
		opt:              opt,
		syncSem:          make(chan struct{}, 1),
		wakeup:           make(chan struct{}, 1),
		states:           make(map[catalog.ListID]*listState),
		now:              time.Now,
		initialJitterMax: defaultInitialJitterMax,
		retryBackoffs:    slices.Clone(defaultRetryBackoffs),
		pollInterval:     defaultPollInterval,
	}
}

// Run periodically syncs all enabled lists until ctx is cancelled.
// Only one sync runs globally at a time.
func (s *Syncer) Run(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		lists, err := s.opt.Store.Lists(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.opt.Logger.Error("failed to list upstream accounts", slog.String("error", err.Error()))
			if err := s.wait(ctx, s.pollInterval); err != nil {
				return err
			}
			continue
		}

		due, nextWake := s.scheduleNext(lists)
		if due != nil {
			select {
			case s.syncSem <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			_ = s.syncListLocked(ctx, *due)
			<-s.syncSem
			continue
		}

		waitDur := s.pollInterval
		if !nextWake.IsZero() {
			d := nextWake.Sub(s.now())
			if d < 0 {
				d = 0
			}
			if d < waitDur {
				waitDur = d
			}
		}
		if err := s.wait(ctx, waitDur); err != nil {
			return err
		}
	}
}

// SyncNow immediately runs a sync for list id. It returns ErrSyncRunning if
// another sync is already in progress.
func (s *Syncer) SyncNow(ctx context.Context, id catalog.ListID) error {
	select {
	case s.syncSem <- struct{}{}:
	default:
		return ErrSyncRunning
	}
	defer func() { <-s.syncSem }()

	l, err := s.opt.Store.GetList(ctx, id)
	if err != nil {
		return fmt.Errorf("catalogsync: sync now %d: %w", id, err)
	}
	return s.syncListLocked(ctx, l)
}

// Status returns a snapshot of the sync state of all tracked lists, ordered by ListID.
func (s *Syncer) Status() []ListStatus {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]ListStatus, 0, len(s.states))
	for _, st := range s.states {
		cp := st.status
		if cp.Account != nil {
			acct := *cp.Account
			cp.Account = &acct
		}
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b ListStatus) int {
		return cmp.Compare(a.ListID, b.ListID)
	})
	return out
}

func (s *Syncer) scheduleNext(lists []catalog.List) (due *catalog.List, nextWake time.Time) {
	now := s.now()
	present := make(map[catalog.ListID]bool, len(lists))

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, l := range lists {
		present[l.ID] = true
		if !l.Enabled {
			continue
		}
		st := s.ensureStateLocked(l.ID)
		if st.status.NextRun.IsZero() {
			st.status.NextRun = now.Add(s.randomJitter())
		}
		if !st.status.NextRun.After(now) {
			if due == nil || st.status.NextRun.Before(s.states[due.ID].status.NextRun) {
				lCopy := l
				due = &lCopy
			}
		} else if nextWake.IsZero() || st.status.NextRun.Before(nextWake) {
			nextWake = st.status.NextRun
		}
	}

	for id := range s.states {
		if !present[id] {
			delete(s.states, id)
		}
	}
	return due, nextWake
}

func (s *Syncer) ensureStateLocked(id catalog.ListID) *listState {
	st, ok := s.states[id]
	if !ok {
		st = &listState{
			status: ListStatus{ListID: id},
		}
		s.states[id] = st
	}
	return st
}

func (s *Syncer) randomJitter() time.Duration {
	if s.initialJitterMax <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(s.initialJitterMax) + 1))
}

func (s *Syncer) wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-s.wakeup:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Syncer) notifyWakeup() {
	select {
	case s.wakeup <- struct{}{}:
	default:
	}
}

// syncListLocked performs a full sync of l. Caller must hold s.syncSem.
func (s *Syncer) syncListLocked(ctx context.Context, l catalog.List) error {
	s.mu.Lock()
	st := s.ensureStateLocked(l.ID)
	st.status.Running = true
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		if cur, ok := s.states[l.ID]; ok {
			cur.status.Running = false
		}
		s.mu.Unlock()
		s.notifyWakeup()
	}()

	if l.Kind == catalog.ListM3U {
		s.opt.Logger.Info("starting catalog sync",
			slog.Int64("list_id", int64(l.ID)),
			slog.String("list_name", l.Name),
			slog.String("kind", string(l.Kind)),
			slog.String("playlist_url", redact.URL(l.PlaylistURL)),
		)
	} else {
		s.opt.Logger.Info("starting catalog sync",
			slog.Int64("list_id", int64(l.ID)),
			slog.String("list_name", l.Name),
			slog.String("base_url", redact.URL(l.BaseURL)),
		)
	}

	up := s.opt.Factory(l)

	// Step 1: AccountInfo & capacity update.
	acct, err := up.AccountInfo(ctx)
	if err != nil {
		return s.handleFailure(ctx, l, err)
	}
	var capacity int
	if l.Kind == catalog.ListM3U {
		capacity = max(l.MaxConns, 1)
	} else {
		capacity = acct.MaxConnections
		if l.MaxConns > 0 {
			capacity = l.MaxConns
		}
	}
	if s.opt.Arbiter != nil {
		s.opt.Arbiter.SetCapacity(l.ID, capacity)
	}
	s.mu.Lock()
	acctCopy := acct
	s.ensureStateLocked(l.ID).status.Account = &acctCopy
	s.mu.Unlock()

	// Step 2: Snapshot (for Xtream, falling back to SnapshotFromM3U on non-network/ctx errors).
	snap, err := up.Snapshot(ctx)
	if err != nil {
		if l.Kind != catalog.ListM3U && !isNetworkOrCtxError(err) {
			s.opt.Logger.Warn("snapshot via player_api failed, falling back to M3U",
				slog.Int64("list_id", int64(l.ID)),
				slog.String("error", redactListError(err, l)),
			)
			snap, err = up.SnapshotFromM3U(ctx)
		}
		if err != nil {
			return s.handleFailure(ctx, l, err)
		}
	}

	if l.Kind == catalog.ListM3U && strings.TrimSpace(l.EPGURL) == "" {
		if ep, ok := up.(interface{ PlaylistEPGURL() string }); ok {
			if tvg := strings.TrimSpace(ep.PlaylistEPGURL()); tvg != "" {
				if err := s.opt.Store.SetListEPGURL(ctx, l.ID, tvg); err != nil {
					return s.handleFailure(ctx, l, err)
				}
			}
		}
	}

	// Guard: a kind that the store has but the snapshot lacks entirely is almost always a provider
	// glitch (an empty JSON array), not a real removal. Refuse the snapshot and retry later instead of
	// wiping every channel the TVs show.
	if err := s.checkSnapshotNotEmptied(ctx, l, snap); err != nil {
		return s.handleFailure(ctx, l, err)
	}

	// Step 3: ApplySnapshot & MarkListSynced.
	stats, err := s.opt.Store.ApplySnapshot(ctx, l.ID, snap)
	if err != nil {
		return s.handleFailure(ctx, l, err)
	}

	now := s.now()
	if err := s.opt.Store.MarkListSynced(ctx, l.ID, now, nil); err != nil {
		return s.handleFailure(ctx, l, err)
	}

	if err := dedup.NewRebuilder(s.opt.Store, s.opt.Logger).Rebuild(ctx); err != nil {
		s.opt.Logger.Warn("failed to rebuild channel dedup groups",
			slog.Int64("list_id", int64(l.ID)),
			slog.String("error", redactListError(err, l)),
		)
	}

	s.mu.Lock()
	cur := s.ensureStateLocked(l.ID)
	cur.consecutiveErrors = 0
	cur.status.LastRun = now
	cur.status.LastStats = stats
	cur.status.LastError = ""
	cur.status.NextRun = now.Add(s.opt.Interval)
	s.mu.Unlock()

	s.opt.Logger.Info("catalog sync complete",
		slog.Int64("list_id", int64(l.ID)),
		slog.Int("added", stats.Added),
		slog.Int("updated", stats.Updated),
		slog.Int("removed", stats.Removed),
		slog.Int("restored", stats.Restored),
		slog.Duration("duration", stats.Duration),
	)
	return nil
}

// ErrSnapshotEmptied is returned when a snapshot has no element of a kind the list currently has.
var ErrSnapshotEmptied = errors.New("catalogsync: upstream returned no elements of a kind the list has; snapshot ignored")

// minGuardedCount is the smallest current count for which an emptied kind is treated as a glitch.
const minGuardedCount = 10

func (s *Syncer) checkSnapshotNotEmptied(ctx context.Context, l catalog.List, snap catalog.Snapshot) error {
	cur, err := s.opt.Store.ActiveCounts(ctx, l.ID)
	if err != nil {
		return err
	}
	got := map[catalog.Kind]int{catalog.KindSeries: len(snap.Series)}
	for _, st := range snap.Streams {
		got[st.Kind]++
	}
	for _, k := range []catalog.Kind{catalog.KindLive, catalog.KindMovie, catalog.KindSeries} {
		if cur[k] >= minGuardedCount && got[k] == 0 {
			return fmt.Errorf("%w (%s: %d now, 0 upstream)", ErrSnapshotEmptied, k, cur[k])
		}
	}
	return nil
}

func (s *Syncer) handleFailure(ctx context.Context, l catalog.List, err error) error {
	cleanErr := sanitizeErr(err, l)
	if errors.Is(ctx.Err(), context.Canceled) {
		return cleanErr
	}

	now := s.now()
	msg := cleanErr.Error()
	if markErr := s.opt.Store.MarkListSynced(ctx, l.ID, now, cleanErr); markErr != nil {
		s.opt.Logger.Error("failed to record sync error in store",
			slog.Int64("list_id", int64(l.ID)),
			slog.String("error", redactListError(markErr, l)),
		)
	}

	s.mu.Lock()
	cur := s.ensureStateLocked(l.ID)
	cur.consecutiveErrors++
	delay := s.retryDelay(cur.consecutiveErrors)
	cur.status.LastRun = now
	cur.status.LastError = msg
	cur.status.NextRun = now.Add(delay)
	nextRun := cur.status.NextRun
	errCount := cur.consecutiveErrors
	s.mu.Unlock()

	s.opt.Logger.Error("catalog sync failed",
		slog.Int64("list_id", int64(l.ID)),
		slog.String("error", msg),
		slog.Int("consecutive_errors", errCount),
		slog.Time("next_run", nextRun),
	)
	return cleanErr
}

func (s *Syncer) retryDelay(consecutiveErrors int) time.Duration {
	if consecutiveErrors >= 1 && consecutiveErrors <= len(s.retryBackoffs) {
		return s.retryBackoffs[consecutiveErrors-1]
	}
	return s.opt.Interval
}

func isNetworkOrCtxError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, upstream.ErrAuth) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	return false
}

func redactListError(err error, l catalog.List) string {
	if err == nil {
		return ""
	}
	msg := redact.String(err.Error())
	for _, secret := range []string{l.Password, l.Username} {
		if len(secret) >= minSecretLen {
			msg = strings.ReplaceAll(msg, secret, "***")
			if esc := url.QueryEscape(secret); esc != secret {
				msg = strings.ReplaceAll(msg, esc, "***")
			}
			if esc := url.PathEscape(secret); esc != secret {
				msg = strings.ReplaceAll(msg, esc, "***")
			}
		}
	}
	return msg
}

type sanitizedError struct {
	msg   string
	cause error
}

func (e *sanitizedError) Error() string { return e.msg }
func (e *sanitizedError) Unwrap() error { return e.cause }

func sanitizeErr(err error, l catalog.List) error {
	if err == nil {
		return nil
	}
	clean := redactListError(err, l)
	if clean == err.Error() {
		return err
	}
	return &sanitizedError{msg: clean, cause: err}
}
