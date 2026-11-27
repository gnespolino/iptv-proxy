package vod

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	"github.com/gnespolino/iptv-proxy/internal/upstream"
)

// Server adapts *Cache to xtream.VODServer.
type Server struct {
	cache *Cache
}

// NewServer returns an adapter that satisfies xtream.VODServer using c.
func NewServer(c *Cache) *Server {
	return &Server{cache: c}
}

// ServeMovie serves a movie through the VOD cache.
func (s *Server) ServeMovie(w http.ResponseWriter, r *http.Request, st catalog.Stream, c live.ClientInfo) {
	s.cache.Serve(w, r, MovieItem(st), clientLabel(c))
}

// ServeEpisode serves a series episode through the VOD cache.
func (s *Server) ServeEpisode(w http.ResponseWriter, r *http.Request, e catalog.Episode, series catalog.Series, c live.ClientInfo) {
	s.cache.Serve(w, r, EpisodeItem(e, series), clientLabel(c))
}

func clientLabel(c live.ClientInfo) string {
	if c.Addr == "" {
		return c.Name
	}
	return c.Name + " (" + c.Addr + ")"
}

// Serve responds to an HTTP GET or HEAD request for item it, serving from the
// local disk cache when complete or read-through downloading when incomplete.
// If no upstream slot is available and the file is incomplete, it responds 503
// with Retry-After: 5.
func (c *Cache) Serve(w http.ResponseWriter, r *http.Request, it Item, client string) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	e, ok := c.entries[it.Key]
	if ok && e.complete {
		now := c.now()
		e.lastAccess = now
		e.activeReaders++
		if e.activeReaders == 1 {
			e.watchStart = now
		}
		ct := e.contentType
		if ct == "" {
			ct = contentTypeForExt(e.item.Ext)
		}
		path := c.filePath(e.item)
		c.mu.Unlock()

		defer c.releaseCompleteReader(e)

		f, err := os.Open(path)
		if err != nil {
			c.log.Warn("vod open complete file", "key", it.Key, "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		defer f.Close()

		w.Header().Set("Content-Type", ct)
		http.ServeContent(w, r, filepath.Base(path), time.Time{}, f)
		return
	}

	// Handle HEAD requests without starting a full download.
	if r.Method == http.MethodHead {
		if ok && e.size > 0 {
			size := e.size
			ct := e.contentType
			if ct == "" {
				ct = contentTypeForExt(e.item.Ext)
			}
			c.mu.Unlock()
			writeHeadResponse(w, r, size, ct)
			return
		}
		c.mu.Unlock()
		c.serveHeadProbe(w, r, it, client)
		return
	}

	// If cache quota is 0, go directly to pass-through mode.
	if c.maxBytes <= 0 {
		c.mu.Unlock()
		c.log.Warn("vod cache disabled (maxBytes=0), serving passthrough", "key", it.Key)
		c.servePassthrough(w, r, it, client)
		return
	}

	// Ensure an entry exists in memory for read-through streaming.
	now := c.now()
	if !ok {
		e = &entry{
			item:       it,
			lastAccess: now,
			state:      statePaused,
			readers:    make(map[*readerState]struct{}),
			notifyCh:   make(chan struct{}),
		}
		c.entries[it.Key] = e
	} else {
		e.lastAccess = now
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

	rs := &readerState{waiting: true}
	e.readers[rs] = struct{}{}
	e.activeReaders++
	if e.activeReaders == 1 {
		e.watchStart = now
	}
	c.mu.Unlock()

	fallbackPassthrough := false
	defer func() {
		c.releaseReader(e, rs)
		if fallbackPassthrough {
			c.servePassthrough(w, r, it, client)
		}
	}()

	// Step 1: Ensure we know the total file size before validating Range and writing headers.
	for {
		c.mu.Lock()
		if e.size > 0 {
			c.mu.Unlock()
			break
		}
		if e.dlErr != nil {
			err := e.dlErr
			e.dlErr = nil
			c.mu.Unlock()
			if errors.Is(err, errNoSpace) {
				fallbackPassthrough = true
				return
			}
			writeUpstreamError(w, err)
			return
		}
		if e.dlLease == nil {
			if err := c.requestInteractiveLocked(e, client, 0); err != nil {
				c.mu.Unlock()
				writeUpstreamError(w, err)
				return
			}
		}
		ch := e.notifyCh
		c.mu.Unlock()

		select {
		case <-ch:
		case <-r.Context().Done():
			return
		case <-c.closedCh:
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
	}

	// Step 2: Validate HTTP Range against known size.
	c.mu.Lock()
	size := e.size
	ct := e.contentType
	if ct == "" {
		ct = contentTypeForExt(e.item.Ext)
	}
	path := c.filePath(e.item)
	c.mu.Unlock()

	rng, isPartial, err := parseRange(r.Header.Get("Range"), size)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		http.Error(w, http.StatusText(http.StatusRequestedRangeNotSatisfiable), http.StatusRequestedRangeNotSatisfiable)
		return
	}

	c.mu.Lock()
	rs.pos = rng.start
	c.mu.Unlock()

	// Step 3: If the requested range is not fully on disk yet, make sure the downloader
	// has acquired a slot (or started) before we commit 200/206 headers.
	for {
		c.mu.Lock()
		if e.availableEndLocked(rng.start) > rng.end || e.complete || e.dlActive {
			// If downloader is active but far from rng.start, request a seek right away.
			if e.dlActive && e.availableEndLocked(rng.start) == rng.start && (rng.start < e.dlStart || rng.start-e.dlPos > seekThreshold) {
				if !e.hasSeek || e.seekTarget != rng.start {
					e.hasSeek = true
					e.seekTarget = rng.start
					if e.dlReqCancel != nil {
						e.dlReqCancel()
					}
				}
			}
			c.mu.Unlock()
			break
		}
		if e.dlErr != nil {
			err := e.dlErr
			e.dlErr = nil
			c.mu.Unlock()
			if errors.Is(err, errNoSpace) {
				fallbackPassthrough = true
				return
			}
			writeUpstreamError(w, err)
			return
		}
		if e.dlLease == nil {
			if err := c.requestInteractiveLocked(e, client, rng.start); err != nil {
				c.mu.Unlock()
				writeUpstreamError(w, err)
				return
			}
		}
		ch := e.notifyCh
		c.mu.Unlock()

		select {
		case <-ch:
		case <-r.Context().Done():
			return
		case <-c.closedCh:
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
	}

	// Step 4: Open cache file for reading and write response headers.
	f, err := os.Open(path)
	if err != nil {
		c.log.Warn("vod open cache file for read", "key", it.Key, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", ct)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(rng.end-rng.start+1, 10))
	if isPartial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rng.start, rng.end, size))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, readBufferSize)

	// Step 5: Stream [rng.start, rng.end] from disk, waiting for missing chunks.
	for pos := rng.start; pos <= rng.end; {
		c.mu.Lock()
		avail := e.availableEndLocked(pos)
		if avail > pos {
			rs.pos = pos
			rs.waiting = false
			var (
				lease       slots.Lease
				newPrio     slots.Priority
				prioChanged bool
			)
			if e.dlLease != nil {
				if wk := c.workers[e.item.ListID]; wk != nil && wk.current == e {
					newPrio, prioChanged = c.computePriorityLocked(wk, e)
					lease = e.dlLease
				}
			}
			c.mu.Unlock()

			if prioChanged && lease != nil {
				lease.SetPriority(newPrio)
			}

			want := rng.end + 1 - pos
			canRead := avail - pos
			if canRead > want {
				canRead = want
			}
			if canRead > int64(len(buf)) {
				canRead = int64(len(buf))
			}

			n, rerr := f.ReadAt(buf[:canRead], pos)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
				pos += int64(n)
			}
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				c.log.Warn("vod read cache file", "key", it.Key, "pos", pos, "err", rerr)
				return
			}
			continue
		}

		// Byte at pos is not available yet: wait for downloader.
		rs.pos = pos
		rs.waiting = true

		var (
			lease       slots.Lease
			newPrio     slots.Priority
			prioChanged bool
		)
		if e.dlActive {
			if pos < e.dlStart || pos-e.dlPos > seekThreshold {
				if !e.hasSeek || e.seekTarget != pos {
					e.hasSeek = true
					e.seekTarget = pos
					if e.dlReqCancel != nil {
						e.dlReqCancel()
					}
				}
			}
			if e.dlLease != nil {
				if wk := c.workers[e.item.ListID]; wk != nil && wk.current == e {
					newPrio, prioChanged = c.computePriorityLocked(wk, e)
					lease = e.dlLease
				}
			}
		} else if !e.complete && e.dlLease == nil {
			if e.dlErr != nil {
				c.mu.Unlock()
				return
			}
			if err := c.requestInteractiveLocked(e, client, pos); err != nil {
				c.mu.Unlock()
				return
			}
		}
		ch := e.notifyCh
		c.mu.Unlock()

		if prioChanged && lease != nil {
			lease.SetPriority(newPrio)
		}

		select {
		case <-ch:
		case <-r.Context().Done():
			return
		case <-c.closedCh:
			return
		}
	}
}

func (c *Cache) releaseCompleteReader(e *entry) {
	c.mu.Lock()
	e.activeReaders--
	var (
		save bool
		row  dbRow
	)
	if e.activeReaders == 0 {
		now := c.now()
		if !e.watchStart.IsZero() {
			if d := now.Sub(e.watchStart); d > 0 {
				e.watched += d
			}
			e.watchStart = time.Time{}
		}
		if _, ok := c.entries[e.item.Key]; ok {
			save = true
			row = e.toDBRowLocked()
		}
	}
	c.mu.Unlock()

	if save {
		_ = c.saveRow(context.Background(), row)
	}
}

func (c *Cache) releaseReader(e *entry, rs *readerState) {
	c.mu.Lock()
	delete(e.readers, rs)
	e.activeReaders--

	var (
		lease       slots.Lease
		newPrio     slots.Priority
		prioChanged bool
		save        bool
		row         dbRow
	)

	if e.activeReaders == 0 {
		now := c.now()
		if !e.watchStart.IsZero() {
			if d := now.Sub(e.watchStart); d > 0 {
				e.watched += d
			}
			e.watchStart = time.Time{}
		}

		if e.dlCancel != nil && !e.complete {
			if !e.shouldCompleteLocked(now, c.completeAfter) {
				// Client left before CompleteAfter and not prefetched: stop download.
				e.dlCancel()
			} else if e.dlLease != nil {
				if wk := c.workers[e.item.ListID]; wk != nil && wk.current == e {
					newPrio, prioChanged = c.computePriorityLocked(wk, e)
					lease = e.dlLease
				}
			}
		}

		if _, ok := c.entries[e.item.Key]; ok {
			if e.size == 0 && !e.prefetched && !e.dlActive && e.state != stateDownloading {
				delete(c.entries, e.item.Key)
			} else if e.size > 0 || e.prefetched {
				save = true
				row = e.toDBRowLocked()
			}
		}
	} else if e.dlLease != nil {
		if wk := c.workers[e.item.ListID]; wk != nil && wk.current == e {
			newPrio, prioChanged = c.computePriorityLocked(wk, e)
			lease = e.dlLease
		}
	}
	c.mu.Unlock()

	if prioChanged && lease != nil {
		lease.SetPriority(newPrio)
	}
	if save {
		_ = c.saveRow(context.Background(), row)
	}
}

func writeHeadResponse(w http.ResponseWriter, r *http.Request, size int64, contentType string) {
	rng, isPartial, err := parseRange(r.Header.Get("Range"), size)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		http.Error(w, http.StatusText(http.StatusRequestedRangeNotSatisfiable), http.StatusRequestedRangeNotSatisfiable)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(rng.end-rng.start+1, 10))
	if isPartial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rng.start, rng.end, size))
		w.WriteHeader(http.StatusPartialContent)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (c *Cache) serveHeadProbe(w http.ResponseWriter, r *http.Request, it Item, client string) {
	ctx := r.Context()
	lease, err := c.arbiter.Acquire(ctx, slots.Request{
		ListID: it.ListID,
		Holder: slots.Holder{
			Purpose:  "vod",
			Key:      "vod:" + it.Key,
			Client:   client,
			Priority: slots.Interactive,
		},
	})
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	defer lease.Release()

	resp, err := c.opener.Open(ctx, it, "bytes=0-0")
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	_ = resp.Body.Close()

	size := resp.ContentLength
	if resp.StatusCode == http.StatusPartialContent {
		if parsed := totalFromContentRange(resp.ContentRange); parsed >= 0 {
			size = parsed
		}
	}
	ct := resp.ContentType
	if ct == "" {
		ct = contentTypeForExt(it.Ext)
	}
	if size < 0 {
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		return
	}
	writeHeadResponse(w, r, size, ct)
}

func (c *Cache) servePassthrough(w http.ResponseWriter, r *http.Request, it Item, client string) {
	ctx := r.Context()
	lease, err := c.arbiter.Acquire(ctx, slots.Request{
		ListID: it.ListID,
		Holder: slots.Holder{
			Purpose:  "vod",
			Key:      "vod:" + it.Key,
			Client:   client,
			Priority: slots.Interactive,
		},
	})
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	defer lease.Release()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-lease.Preempted():
			cancel()
		case <-ctx.Done():
		}
	}()

	head := r.Method == http.MethodHead
	rng := r.Header.Get("Range")
	probe := head && rng == ""
	if probe {
		rng = "bytes=0-0"
	}

	resp, err := c.opener.Open(ctx, it, rng)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	defer resp.Body.Close()

	hd := w.Header()
	if resp.ContentType != "" {
		hd.Set("Content-Type", resp.ContentType)
	} else {
		hd.Set("Content-Type", contentTypeForExt(it.Ext))
	}
	hd.Set("Accept-Ranges", "bytes")

	status := resp.StatusCode
	if probe {
		status = http.StatusOK
		if total := totalFromContentRange(resp.ContentRange); total >= 0 {
			hd.Set("Content-Length", strconv.FormatInt(total, 10))
		} else if resp.ContentLength >= 0 {
			hd.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
		}
	} else {
		if resp.ContentRange != "" {
			hd.Set("Content-Range", resp.ContentRange)
		}
		if resp.ContentLength >= 0 {
			hd.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
		}
	}
	w.WriteHeader(status)
	if head {
		return
	}

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, readBufferSize)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			return
		}
	}
}

func writeUpstreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, slots.ErrBusy) {
		var be *slots.BusyError
		holder := "another device"
		if errors.As(err, &be) && len(be.Holders) > 0 && be.Holders[0].Client != "" {
			holder = be.Holders[0].Client
		}
		w.Header().Set("Retry-After", "5")
		http.Error(w, "upstream busy ("+holder+")", http.StatusServiceUnavailable)
		return
	}
	var se *upstream.StatusError
	if errors.As(err, &se) && se.Code >= 400 && se.Code < 500 {
		http.Error(w, http.StatusText(se.Code), se.Code)
		return
	}
	http.Error(w, "upstream error", http.StatusBadGateway)
}
