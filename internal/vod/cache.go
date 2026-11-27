package vod

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/store"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

const (
	defaultCompleteAfter = 10 * time.Minute
	defaultCleanupEvery  = time.Hour

	stateIdle        = "idle"
	stateDownloading = "downloading"
	stateQueued      = "queued"
	statePaused      = "paused"
)

var (
	// ErrInUse is returned by Delete when the entry is currently being served or downloaded.
	ErrInUse = errors.New("vod: entry is in use")
	// ErrClosed is returned when an operation is attempted on a closed Cache.
	ErrClosed = errors.New("vod: cache closed")

	errNoSpace = errors.New("vod: insufficient cache quota")
)

// Item identifies a movie or episode stored in the VOD cache.
type Item struct {
	Key        string // "m:<id>" | "e:<id>"
	ListID     catalog.ListID
	Kind       catalog.Kind // movie | series (episode)
	UpstreamID string
	Ext        string
	Title      string
	SourceURL  string
}

// MovieItem constructs a cache Item for a catalog movie stream.
func MovieItem(s catalog.Stream) Item {
	return Item{
		Key:        "m:" + strconv.FormatInt(s.ID, 10),
		ListID:     s.ListID,
		Kind:       catalog.KindMovie,
		UpstreamID: s.UpstreamID,
		Ext:        s.ContainerExt,
		Title:      s.Name,
		SourceURL:  s.SourceURL,
	}
}

// EpisodeItem constructs a cache Item for a catalog series episode.
func EpisodeItem(e catalog.Episode, series catalog.Series) Item {
	title := fmt.Sprintf("%s S%02dE%02d", series.Name, e.Season, e.Number)
	if e.Title != "" {
		title += " - " + e.Title
	}
	return Item{
		Key:        "e:" + strconv.FormatInt(e.ID, 10),
		ListID:     series.ListID,
		Kind:       catalog.KindSeries,
		UpstreamID: e.UpstreamID,
		Ext:        e.ContainerExt,
		Title:      title,
	}
}

// Opener opens an upstream VOD stream with an optional HTTP Range header.
type Opener interface {
	Open(ctx context.Context, it Item, rangeHeader string) (upstream.StreamResponse, error)
}

// Options configures a Cache.
type Options struct {
	Dir           string // config.VODCacheDir
	MaxBytes      int64  // config.VODCacheMaxGB << 30
	Store         *store.Store
	Arbiter       *slots.Arbiter
	Opener        Opener
	Logger        *slog.Logger
	CompleteAfter time.Duration    // config.VODCompleteAfter (IPTVP_VOD_COMPLETE_AFTER, default 10m; <0 = 0)
	Now           func() time.Time // injectable for tests; nil = time.Now
	CleanupEvery  time.Duration    // default 1h
}

// Entry is a point-in-time snapshot of a cached VOD item.
type Entry struct {
	Item       Item
	Size       int64
	Downloaded int64
	Complete   bool
	Pinned     bool
	LastAccess time.Time
	ExpiresAt  *time.Time // nil = never expires
	Prefetched bool
	Watched    time.Duration // cumulative watch time
	State      string        // "idle", "downloading", "queued", "paused"
}

type readerState struct {
	pos     int64
	waiting bool
}

type entry struct {
	item        Item
	size        int64
	contentType string
	bitmap      chunkBitmap
	downloaded  int64
	complete    bool
	lastAccess  time.Time
	pinned      bool
	expiresAt   *time.Time
	prefetched  bool
	watched     time.Duration
	watchStart  time.Time
	queueOrder  int64
	state       string

	activeReaders int
	readers       map[*readerState]struct{}

	dlActive    bool
	dlStart     int64
	dlPos       int64
	dlErr       error
	dlLease     slots.Lease
	dlCancel    context.CancelFunc // cancels the entire download of this entry
	dlReqCancel context.CancelFunc // cancels only the current HTTP request (for seeks)
	hasSeek     bool
	seekTarget  int64

	notifyCh chan struct{}
}

func (e *entry) broadcastLocked() {
	if e.notifyCh != nil {
		close(e.notifyCh)
	}
	e.notifyCh = make(chan struct{})
}

func (e *entry) currentWatchedLocked(now time.Time) time.Duration {
	w := e.watched
	if e.activeReaders > 0 && !e.watchStart.IsZero() {
		if d := now.Sub(e.watchStart); d > 0 {
			w += d
		}
	}
	return w
}

func (e *entry) shouldCompleteLocked(now time.Time, completeAfter time.Duration) bool {
	if e.prefetched {
		return true
	}
	return e.currentWatchedLocked(now) >= completeAfter
}

func (e *entry) toDBRowLocked() dbRow {
	var exp *time.Time
	if e.expiresAt != nil {
		t := *e.expiresAt
		exp = &t
	}
	return dbRow{
		item:        e.item,
		size:        e.size,
		contentType: e.contentType,
		chunks:      e.bitmap.cloneBytes(),
		downloaded:  e.downloaded,
		complete:    e.complete,
		lastAccess:  e.lastAccess,
		pinned:      e.pinned,
		expiresAt:   exp,
		prefetched:  e.prefetched,
		watched:     e.watched,
		queueOrder:  e.queueOrder,
	}
}

func (e *entry) toSnapshotLocked(now time.Time) Entry {
	var exp *time.Time
	if e.expiresAt != nil {
		t := *e.expiresAt
		exp = &t
	}
	return Entry{
		Item:       e.item,
		Size:       e.size,
		Downloaded: e.downloaded,
		Complete:   e.complete,
		Pinned:     e.pinned,
		LastAccess: e.lastAccess,
		ExpiresAt:  exp,
		Prefetched: e.prefetched,
		Watched:    e.currentWatchedLocked(now),
		State:      e.state,
	}
}

func (e *entry) availableEndLocked(off int64) int64 {
	if off < 0 || off >= e.size {
		return off
	}
	if e.complete {
		return e.size
	}
	end := off
	c := int(off / chunkSize)
	if e.bitmap.has(c) {
		for c < e.bitmap.numChunks && e.bitmap.has(c) {
			c++
		}
		chunkEnd := int64(c) * chunkSize
		if chunkEnd > e.size {
			chunkEnd = e.size
		}
		if chunkEnd > end {
			end = chunkEnd
		}
	}
	if e.dlActive && off >= e.dlStart && off < e.dlPos {
		if e.dlPos > end {
			end = e.dlPos
		}
		c2 := int(end / chunkSize)
		if end < e.size && e.bitmap.has(c2) {
			for c2 < e.bitmap.numChunks && e.bitmap.has(c2) {
				c2++
			}
			chunkEnd := int64(c2) * chunkSize
			if chunkEnd > e.size {
				chunkEnd = e.size
			}
			if chunkEnd > end {
				end = chunkEnd
			}
		}
	}
	return end
}

// Cache manages the read-through VOD disk cache, background prefetching,
// LRU quota eviction, and TTL expiration.
type Cache struct {
	dir           string
	maxBytes      int64
	db            *sql.DB
	arbiter       *slots.Arbiter
	opener        Opener
	log           *slog.Logger
	completeAfter time.Duration
	now           func() time.Time
	cleanupEvery  time.Duration

	ctx      context.Context
	cancel   context.CancelFunc
	closedCh chan struct{}
	wg       sync.WaitGroup

	mu             sync.Mutex
	closed         bool
	entries        map[string]*entry
	nextQueueOrder int64
	workers        map[catalog.ListID]*listWorker
}

// New initializes the VOD cache, loads persisted metadata from SQLite,
// resumes any queued prefetch downloads, and starts the periodic cleanup loop.
func New(ctx context.Context, opt Options) (*Cache, error) {
	if opt.Dir == "" {
		return nil, errors.New("vod: Dir is required")
	}
	if opt.Store == nil {
		return nil, errors.New("vod: Store is required")
	}
	if opt.Arbiter == nil {
		return nil, errors.New("vod: Arbiter is required")
	}
	if opt.Opener == nil {
		return nil, errors.New("vod: Opener is required")
	}
	if err := os.MkdirAll(opt.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("vod: create cache dir: %w", err)
	}

	completeAfter := opt.CompleteAfter
	switch {
	case completeAfter == 0:
		completeAfter = defaultCompleteAfter
	case completeAfter < 0:
		completeAfter = 0
	}
	cleanupEvery := opt.CleanupEvery
	if cleanupEvery <= 0 {
		cleanupEvery = defaultCleanupEvery
	}
	nowFn := opt.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	lg := opt.Logger
	if lg == nil {
		lg = slog.New(slog.DiscardHandler)
	}

	rootCtx, cancel := context.WithCancel(context.Background())
	c := &Cache{
		dir:           opt.Dir,
		maxBytes:      opt.MaxBytes,
		db:            opt.Store.DB(),
		arbiter:       opt.Arbiter,
		opener:        opt.Opener,
		log:           lg,
		completeAfter: completeAfter,
		now:           nowFn,
		cleanupEvery:  cleanupEvery,
		ctx:           rootCtx,
		cancel:        cancel,
		closedCh:      make(chan struct{}),
		entries:       make(map[string]*entry),
		workers:       make(map[catalog.ListID]*listWorker),
	}

	rows, err := c.loadRows(ctx)
	if err != nil {
		cancel()
		return nil, err
	}

	var toWake []catalog.ListID
	for _, r := range rows {
		e := &entry{
			item:        r.item,
			size:        r.size,
			contentType: r.contentType,
			bitmap:      newChunkBitmap(r.size, r.chunks),
			downloaded:  r.downloaded,
			complete:    r.complete,
			lastAccess:  r.lastAccess,
			pinned:      r.pinned,
			expiresAt:   r.expiresAt,
			prefetched:  r.prefetched,
			watched:     r.watched,
			queueOrder:  r.queueOrder,
			readers:     make(map[*readerState]struct{}),
			notifyCh:    make(chan struct{}),
		}
		if r.queueOrder > c.nextQueueOrder {
			c.nextQueueOrder = r.queueOrder
		}

		// Verify file presence on disk.
		path := c.filePath(e.item)
		fi, statErr := os.Stat(path)
		if e.complete {
			if statErr != nil || fi.Size() != e.size {
				// File missing or size mismatch: drop stale row.
				_ = os.Remove(path)
				_ = c.deleteRow(ctx, e.item.Key)
				continue
			}
			e.state = stateIdle
		} else {
			if statErr != nil && e.downloaded > 0 {
				e.bitmap = newChunkBitmap(e.size, nil)
				e.downloaded = 0
				_ = c.saveRow(ctx, e.toDBRowLocked())
			}
			if e.queueOrder > 0 {
				e.state = stateQueued
				toWake = append(toWake, e.item.ListID)
			} else {
				e.state = statePaused
			}
		}
		c.entries[e.item.Key] = e
	}

	// Wake workers for any lists with persisted queued items.
	c.mu.Lock()
	for _, listID := range toWake {
		w := c.workerLocked(listID)
		w.wake()
	}
	c.mu.Unlock()

	c.wg.Add(1)
	go c.cleanupLoop()

	return c, nil
}

// Close stops all background downloaders and the cleanup loop, waits for them
// to flush state and release upstream leases, and returns.
func (c *Cache) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.closedCh)
	for _, e := range c.entries {
		if e.dlCancel != nil {
			e.dlCancel()
		}
		e.broadcastLocked()
	}
	c.mu.Unlock()

	c.cancel()
	c.wg.Wait()
	return nil
}

func (c *Cache) filePath(it Item) string {
	ext := strings.TrimPrefix(strings.TrimSpace(it.Ext), ".")
	if ext != "" {
		return filepath.Join(c.dir, it.Key+"."+ext)
	}
	return filepath.Join(c.dir, it.Key)
}

func (c *Cache) cleanupLoop() {
	defer c.wg.Done()
	ticker := time.NewTicker(c.cleanupEvery)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.cleanupExpired()
		}
	}
}

func (c *Cache) cleanupExpired() {
	now := c.now()
	var toDelete []struct {
		key  string
		path string
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	for key, e := range c.entries {
		if e.expiresAt == nil || now.Before(*e.expiresAt) {
			continue
		}
		if e.activeReaders > 0 || e.dlActive || e.state == stateDownloading {
			continue
		}
		// Expiry takes precedence over pin.
		toDelete = append(toDelete, struct {
			key  string
			path string
		}{key: key, path: c.filePath(e.item)})
		delete(c.entries, key)
	}
	c.mu.Unlock()

	for _, d := range toDelete {
		_ = os.Remove(d.path)
		if err := c.deleteRow(context.Background(), d.key); err != nil {
			c.log.Warn("vod cleanup delete row", "key", d.key, "err", err)
		}
	}
}

// Prefetch enqueues an item for background download and sets its prefetch flag
// and expiry (ttl == 0 means no expiry).
func (c *Cache) Prefetch(ctx context.Context, it Item, ttl time.Duration) error {
	if it.Key == "" {
		return errors.New("vod: empty item key")
	}
	now := c.now()
	var exp *time.Time
	if ttl > 0 {
		t := now.Add(ttl)
		exp = &t
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	e, ok := c.entries[it.Key]
	if !ok {
		e = &entry{
			item:       it,
			lastAccess: now,
			state:      stateQueued,
			readers:    make(map[*readerState]struct{}),
			notifyCh:   make(chan struct{}),
		}
		c.entries[it.Key] = e
	} else {
		// Refresh item metadata if provided.
		if it.Title != "" {
			e.item.Title = it.Title
		}
		if it.Ext != "" && e.item.Ext == "" {
			e.item.Ext = it.Ext
		}
		if it.SourceURL != "" {
			e.item.SourceURL = it.SourceURL
		}
	}
	e.prefetched = true
	e.expiresAt = exp
	if !e.complete && !e.dlActive && e.queueOrder == 0 {
		c.nextQueueOrder++
		e.queueOrder = c.nextQueueOrder
		e.state = stateQueued
	}
	row := e.toDBRowLocked()
	needWake := !e.complete
	listID := e.item.ListID
	var w *listWorker
	if needWake {
		w = c.workerLocked(listID)
	}
	c.mu.Unlock()

	if err := c.saveRow(ctx, row); err != nil {
		return err
	}
	if w != nil {
		w.wake()
	}
	return nil
}

// SetExpiry sets or clears (at == nil) the expiration time of a cached entry.
func (c *Cache) SetExpiry(key string, at *time.Time) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	e, ok := c.entries[key]
	if !ok {
		c.mu.Unlock()
		return store.ErrNotFound
	}
	if at == nil {
		e.expiresAt = nil
	} else {
		t := at.UTC()
		e.expiresAt = &t
	}
	row := e.toDBRowLocked()
	c.mu.Unlock()

	return c.saveRow(context.Background(), row)
}

// Pin sets or clears the pinned flag of a cached entry.
// Pinned entries are skipped by LRU quota eviction, but still subject to expiration.
func (c *Cache) Pin(key string, pinned bool) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	e, ok := c.entries[key]
	if !ok {
		c.mu.Unlock()
		return store.ErrNotFound
	}
	e.pinned = pinned
	row := e.toDBRowLocked()
	c.mu.Unlock()

	return c.saveRow(context.Background(), row)
}

// Delete removes a cached entry's file and metadata. It returns ErrInUse if the
// entry is currently being served or downloaded.
func (c *Cache) Delete(key string) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	e, ok := c.entries[key]
	if !ok {
		c.mu.Unlock()
		return store.ErrNotFound
	}
	if e.activeReaders > 0 || e.dlActive || e.state == stateDownloading {
		c.mu.Unlock()
		return ErrInUse
	}
	path := c.filePath(e.item)
	delete(c.entries, key)
	c.mu.Unlock()

	_ = os.Remove(path)
	return c.deleteRow(context.Background(), key)
}

// Entries returns a snapshot of all entries currently tracked by the cache.
func (c *Cache) Entries() []Entry {
	now := c.now()
	c.mu.Lock()
	out := make([]Entry, 0, len(c.entries))
	for _, e := range c.entries {
		out = append(out, e.toSnapshotLocked(now))
	}
	c.mu.Unlock()

	sort.Slice(out, func(i, j int) bool { return out[i].Item.Key < out[j].Item.Key })
	return out
}

// Usage returns the total downloaded bytes currently stored in the cache and the configured maximum quota.
func (c *Cache) Usage() (used, max int64) {
	c.mu.Lock()
	for _, e := range c.entries {
		used += e.downloaded
	}
	max = c.maxBytes
	c.mu.Unlock()
	return used, max
}

// ensureQuotaLocked checks whether target (requiring totalSize bytes) fits in maxBytes,
// evicting LRU non-pinned, non-in-use, non-downloading entries as needed.
// Returns the list of evicted entries (to delete from disk/DB after unlocking) and whether it fits.
func (c *Cache) ensureQuotaLocked(target *entry, totalSize int64) (evicted []struct{ key, path string }, ok bool) {
	if c.maxBytes <= 0 || totalSize > c.maxBytes {
		return nil, false
	}

	var used int64
	for _, e := range c.entries {
		used += e.downloaded
	}
	need := totalSize - target.downloaded
	if need <= 0 || used+need <= c.maxBytes {
		return nil, true
	}

	// Collect evictable candidates: not target, not pinned, not in use, not downloading.
	var cands []*entry
	var evictable int64
	for _, e := range c.entries {
		if e == target || e.pinned || e.activeReaders > 0 || e.dlActive || e.state == stateDownloading {
			continue
		}
		if e.downloaded <= 0 && e.size <= 0 {
			continue
		}
		cands = append(cands, e)
		evictable += e.downloaded
	}

	if used-evictable+need > c.maxBytes {
		return nil, false
	}

	// Sort oldest LastAccess first (LRU).
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].lastAccess.Equal(cands[j].lastAccess) {
			return cands[i].lastAccess.Before(cands[j].lastAccess)
		}
		return cands[i].item.Key < cands[j].item.Key
	})

	for _, victim := range cands {
		if used+need <= c.maxBytes {
			break
		}
		used -= victim.downloaded
		evicted = append(evicted, struct{ key, path string }{
			key:  victim.item.Key,
			path: c.filePath(victim.item),
		})
		delete(c.entries, victim.item.Key)
	}
	return evicted, used+need <= c.maxBytes
}

func (c *Cache) removeEvicted(evicted []struct{ key, path string }) {
	for _, d := range evicted {
		_ = os.Remove(d.path)
		if err := c.deleteRow(context.Background(), d.key); err != nil {
			c.log.Warn("vod eviction delete row", "key", d.key, "err", err)
		}
	}
}
