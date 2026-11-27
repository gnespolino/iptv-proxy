package epg

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/redact"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

const (
	defaultEPGInterval    = 12 * time.Hour
	defaultInitialWaitMax = 2 * time.Minute
	defaultPollInterval   = 10 * time.Second
	minSecretLen          = 3
)

var defaultBackoffs = []time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	1 * time.Hour,
}

// Source fetches an XMLTV document from an upstream list.
// It is satisfied by *upstream.Client.
type Source interface {
	XMLTV(ctx context.Context) (io.ReadCloser, error)
}

var _ Source = (*upstream.Client)(nil)

// Options configures a Refresher.
type Options struct {
	Store    *store.Store
	Sources  func(l catalog.List) Source
	Interval time.Duration  // config.EPGInterval
	Location *time.Location // default Europe/Rome
	Now      func() time.Time
	Logger   *slog.Logger
}

// ListStatus reports the EPG refresh state of one upstream list.
type ListStatus struct {
	ListID     catalog.ListID
	UpdatedAt  time.Time
	Channels   int
	Programmes int
	LastError  string
}

type listState struct {
	status            ListStatus
	consecutiveErrors int
	nextRun           time.Time
}

// Refresher periodically downloads XMLTV guides for enabled lists, stores them
// in SQLite, and serves unified XMLTV and Xtream EPG endpoints.
type Refresher struct {
	opt Options
	loc *time.Location

	refreshSem chan struct{}
	wakeup     chan struct{}

	mu     sync.Mutex
	states map[catalog.ListID]*listState

	// Unexported hooks for deterministic tests.
	initialWaitMax time.Duration
	pollInterval   time.Duration
	backoffs       []time.Duration
	waitFn         func(ctx context.Context, d time.Duration) error
}

// New constructs a Refresher with the given options.
func New(opt Options) *Refresher {
	if opt.Interval <= 0 {
		opt.Interval = defaultEPGInterval
	}
	loc := opt.Location
	if loc == nil {
		var err error
		loc, err = time.LoadLocation("Europe/Rome")
		if err != nil {
			loc = time.FixedZone("CET", 3600)
		}
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Logger == nil {
		opt.Logger = slog.New(slog.DiscardHandler)
	}
	if opt.Sources == nil {
		opt.Sources = func(l catalog.List) Source {
			return upstream.New(l, upstream.Options{})
		}
	}
	r := &Refresher{
		opt:            opt,
		loc:            loc,
		refreshSem:     make(chan struct{}, 1),
		wakeup:         make(chan struct{}, 1),
		states:         make(map[catalog.ListID]*listState),
		initialWaitMax: defaultInitialWaitMax,
		pollInterval:   defaultPollInterval,
		backoffs:       slices.Clone(defaultBackoffs),
	}
	r.waitFn = r.defaultWait
	return r
}

func (r *Refresher) now() time.Time {
	return r.opt.Now()
}

// Run periodically refreshes XMLTV for all enabled lists until ctx is cancelled.
// On startup, each list waits for its first catalog sync or at most 2 minutes.
func (r *Refresher) Run(ctx context.Context) error {
	startedAt := r.now()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		lists, err := r.opt.Store.Lists(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.opt.Logger.Error("failed to list upstream accounts", slog.String("error", err.Error()))
			if err := r.wait(ctx, r.pollInterval); err != nil {
				return err
			}
			continue
		}

		due, nextWake, waitingForSync := r.scheduleNext(lists, startedAt)
		if due != nil {
			select {
			case r.refreshSem <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			_ = r.refreshListLocked(ctx, *due)
			<-r.refreshSem
			continue
		}

		waitDur := r.pollInterval
		if !nextWake.IsZero() {
			d := nextWake.Sub(r.now())
			if d < 0 {
				d = 0
			}
			if waitingForSync {
				if d < waitDur {
					waitDur = d
				}
			} else if d < waitDur {
				waitDur = d
			}
		}
		if err := r.wait(ctx, waitDur); err != nil {
			return err
		}
	}
}

// RefreshNow immediately downloads and imports XMLTV for list id.
func (r *Refresher) RefreshNow(ctx context.Context, id catalog.ListID) error {
	select {
	case r.refreshSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-r.refreshSem }()

	l, err := r.opt.Store.GetList(ctx, id)
	if err != nil {
		return fmt.Errorf("epg: refresh list %d: %w", id, err)
	}
	return r.refreshListLocked(ctx, l)
}

// Status returns a snapshot of the EPG state of all tracked lists, ordered by ListID.
func (r *Refresher) Status() []ListStatus {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]ListStatus, 0, len(r.states))
	for _, st := range r.states {
		out = append(out, st.status)
	}
	slices.SortFunc(out, func(a, b ListStatus) int {
		return cmp.Compare(a.ListID, b.ListID)
	})
	return out
}

func (r *Refresher) scheduleNext(lists []catalog.List, startedAt time.Time) (due *catalog.List, nextWake time.Time, waitingForSync bool) {
	now := r.now()
	initDeadline := startedAt.Add(r.initialWaitMax)
	present := make(map[catalog.ListID]bool, len(lists))

	r.mu.Lock()
	defer r.mu.Unlock()

	for _, l := range lists {
		present[l.ID] = true
		if !l.Enabled {
			continue
		}
		st := r.ensureStateLocked(l.ID)
		if st.nextRun.IsZero() {
			if l.SyncedAt.IsZero() && now.Before(initDeadline) {
				waitingForSync = true
				if nextWake.IsZero() || initDeadline.Before(nextWake) {
					nextWake = initDeadline
				}
				continue
			}
			st.nextRun = now
		}

		if !st.nextRun.After(now) {
			if due == nil {
				lCopy := l
				due = &lCopy
			} else {
				dueNext := r.states[due.ID].nextRun
				if st.nextRun.Before(dueNext) || (st.nextRun.Equal(dueNext) && l.ID < due.ID) {
					lCopy := l
					due = &lCopy
				}
			}
		} else if nextWake.IsZero() || st.nextRun.Before(nextWake) {
			nextWake = st.nextRun
		}
	}

	for id := range r.states {
		if !present[id] {
			delete(r.states, id)
		}
	}
	return due, nextWake, waitingForSync
}

func (r *Refresher) ensureStateLocked(id catalog.ListID) *listState {
	st, ok := r.states[id]
	if !ok {
		st = &listState{
			status: ListStatus{ListID: id},
		}
		r.states[id] = st
	}
	return st
}

func (r *Refresher) wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	return r.waitFn(ctx, d)
}

func (r *Refresher) defaultWait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-r.wakeup:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Refresher) notifyWakeup() {
	select {
	case r.wakeup <- struct{}{}:
	default:
	}
}

// refreshListLocked downloads and imports XMLTV for l. Caller must hold r.refreshSem.
func (r *Refresher) refreshListLocked(ctx context.Context, l catalog.List) error {
	defer r.notifyWakeup()

	if l.Kind == catalog.ListM3U {
		r.opt.Logger.Info("starting epg refresh",
			slog.Int64("list_id", int64(l.ID)),
			slog.String("list_name", l.Name),
			slog.String("kind", string(l.Kind)),
			slog.String("epg_url", redact.URL(l.EPGURL)),
		)
	} else {
		r.opt.Logger.Info("starting epg refresh",
			slog.Int64("list_id", int64(l.ID)),
			slog.String("list_name", l.Name),
			slog.String("base_url", redact.URL(l.BaseURL)),
		)
	}

	rc, err := r.opt.Sources(l).XMLTV(ctx)
	if err != nil {
		if errors.Is(err, upstream.ErrNotSupported) {
			now := r.now()
			r.mu.Lock()
			st := r.ensureStateLocked(l.ID)
			st.consecutiveErrors = 0
			st.status.LastError = ""
			st.nextRun = now.Add(r.opt.Interval)
			r.mu.Unlock()
			return nil
		}
		return r.recordFailure(ctx, l, err)
	}
	defer rc.Close()

	channels, programmes, err := r.Import(ctx, l.ID, rc)
	if err != nil {
		return r.recordFailure(ctx, l, err)
	}

	now := r.now()
	r.mu.Lock()
	st := r.ensureStateLocked(l.ID)
	st.consecutiveErrors = 0
	st.nextRun = now.Add(r.opt.Interval)
	r.mu.Unlock()

	r.opt.Logger.Info("epg refresh complete",
		slog.Int64("list_id", int64(l.ID)),
		slog.Int("channels", channels),
		slog.Int("programmes", programmes),
	)
	return nil
}

func (r *Refresher) recordFailure(ctx context.Context, l catalog.List, err error) error {
	cleanErr := sanitizeErr(err, l)
	if errors.Is(ctx.Err(), context.Canceled) {
		return cleanErr
	}

	now := r.now()
	msg := cleanErr.Error()

	r.mu.Lock()
	st := r.ensureStateLocked(l.ID)
	st.consecutiveErrors++
	delay := r.retryDelay(st.consecutiveErrors, err)
	st.status.LastError = msg
	st.nextRun = now.Add(delay)
	nextRun := st.nextRun
	errCount := st.consecutiveErrors
	r.mu.Unlock()

	r.opt.Logger.Warn("epg refresh failed",
		slog.Int64("list_id", int64(l.ID)),
		slog.String("error", msg),
		slog.Int("consecutive_errors", errCount),
		slog.Duration("retry_in", delay),
		slog.Time("next_run", nextRun),
	)
	return cleanErr
}

func (r *Refresher) retryDelay(consecutiveErrors int, err error) time.Duration {
	var d time.Duration
	if len(r.backoffs) == 0 {
		d = r.opt.Interval
	} else {
		idx := consecutiveErrors - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(r.backoffs) {
			idx = len(r.backoffs) - 1
		}
		d = r.backoffs[idx]
	}

	var rl *upstream.RateLimitError
	if errors.As(err, &rl) && rl.RetryAfter > d {
		d = rl.RetryAfter
	}
	return d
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
