package vod

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync/atomic"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/slots"
)

type interactiveRequest struct {
	entry       *entry
	client      string
	startOffset int64
}

type listWorker struct {
	cache  *Cache
	listID catalog.ListID
	wakeCh chan struct{}

	// Guarded by cache.mu:
	current         *entry
	currentPrio     slots.Priority
	internalPreempt bool
	pending         []*interactiveRequest
}

func (c *Cache) workerLocked(listID catalog.ListID) *listWorker {
	if w, ok := c.workers[listID]; ok {
		return w
	}
	w := &listWorker{
		cache:  c,
		listID: listID,
		wakeCh: make(chan struct{}, 1),
	}
	c.workers[listID] = w
	c.wg.Add(1)
	go w.run()
	return w
}

func (w *listWorker) wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// requestInteractiveLocked requests the list worker to start downloading e with Interactive priority.
// If the worker is busy downloading another entry in Background, it preempts it internally.
// If the worker is busy downloading another entry in Interactive, it returns slots.ErrBusy.
func (c *Cache) requestInteractiveLocked(e *entry, client string, startOffset int64) error {
	w := c.workerLocked(e.item.ListID)

	if w.current == e {
		if e.dlLease != nil {
			// Already holding a lease for this entry; upgrade priority if needed.
			if prio, changed := c.computePriorityLocked(w, e); changed {
				lease := e.dlLease
				// SetPriority only locks Arbiter.mu; safe to call via goroutine or after unlock,
				// but here we set it directly since Arbiter never calls back into Cache.mu.
				lease.SetPriority(prio)
			}
			return nil
		}
		if w.currentPrio == slots.Interactive && e.dlCancel != nil {
			// Already acquiring/opening interactively for this entry.
			return nil
		}
		// The current download of this entry is winding down (cancelled, no lease any more):
		// fall through and queue a new request, otherwise a reader arriving now would wait forever.
		// Currently waiting in Background Acquire for this same entry:
		// cancel the Background Acquire and re-enqueue as Interactive.
		w.internalPreempt = true
		if e.dlCancel != nil {
			e.dlCancel()
		}
	} else if w.current != nil {
		if w.currentPrio == slots.Interactive && w.current.activeReaders > 0 {
			return &slots.BusyError{
				ListID: e.item.ListID,
				Holders: []slots.Holder{{
					Purpose:  "vod",
					Key:      "vod:" + w.current.item.Key,
					Priority: slots.Interactive,
				}},
			}
		}
		// Preempt current background download so interactive request can take over.
		w.internalPreempt = true
		if w.current.dlCancel != nil {
			w.current.dlCancel()
		}
	}

	// Avoid duplicate pending requests for the same entry.
	for _, req := range w.pending {
		if req.entry == e {
			if client != "" && req.client == "" {
				req.client = client
			}
			w.wake()
			return nil
		}
	}
	w.pending = append(w.pending, &interactiveRequest{
		entry:       e,
		client:      client,
		startOffset: startOffset,
	})
	w.wake()
	return nil
}

func (w *listWorker) run() {
	defer w.cache.wg.Done()
	c := w.cache

	for {
		var (
			target      *entry
			interactive bool
			client      string
			startHint   int64
		)

		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}

		// 1. Prefer pending interactive requests.
		for len(w.pending) > 0 {
			req := w.pending[0]
			w.pending = w.pending[1:]
			// Skip if deleted, already complete, or all readers already left and shouldn't complete.
			if _, ok := c.entries[req.entry.item.Key]; !ok || req.entry.complete {
				continue
			}
			if req.entry.activeReaders == 0 && !req.entry.shouldCompleteLocked(c.now(), c.completeAfter) {
				continue
			}
			target = req.entry
			interactive = req.entry.activeReaders > 0
			client = req.client
			startHint = req.startOffset
			break
		}

		// 2. Otherwise pick the lowest queueOrder > 0 incomplete entry on this list.
		if target == nil {
			var best *entry
			for _, e := range c.entries {
				if e.item.ListID != w.listID || e.complete || e.queueOrder <= 0 {
					continue
				}
				if best == nil || e.queueOrder < best.queueOrder {
					best = e
				}
			}
			if best != nil {
				target = best
				interactive = best.activeReaders > 0
			}
		}

		if target == nil {
			c.mu.Unlock()
			select {
			case <-c.ctx.Done():
				return
			case <-w.wakeCh:
				continue
			}
		}

		prio := slots.Background
		if interactive {
			prio = slots.Interactive
		}
		w.current = target
		w.currentPrio = prio
		w.internalPreempt = false
		if prio == slots.Background {
			target.state = stateQueued
		} else {
			target.state = stateDownloading
		}
		target.dlErr = nil
		dlCtx, dlCancel := context.WithCancel(c.ctx)
		target.dlCancel = dlCancel
		c.mu.Unlock()

		c.downloadEntry(w, dlCtx, dlCancel, target, prio, client, startHint)

		c.mu.Lock()
		w.current = nil
		w.internalPreempt = false
		c.mu.Unlock()
	}
}

func (c *Cache) downloadEntry(w *listWorker, dlCtx context.Context, dlCancel context.CancelFunc, e *entry, initPrio slots.Priority, client string, startHint int64) {
	defer dlCancel()

	purpose := "vod"
	if initPrio == slots.Background && client == "" {
		purpose = "vod-prefetch"
	}

	lease, err := c.arbiter.Acquire(dlCtx, slots.Request{
		ListID: e.item.ListID,
		Holder: slots.Holder{
			Purpose:  purpose,
			Key:      "vod:" + e.item.Key,
			Client:   client,
			Priority: initPrio,
		},
	})
	if err != nil {
		c.finishDownload(w, e, nil, false, err)
		return
	}
	defer lease.Release()

	c.mu.Lock()
	e.dlLease = lease
	e.state = stateDownloading
	c.mu.Unlock()

	var preempted atomic.Bool
	watchDone := make(chan struct{})
	go func() {
		select {
		case <-lease.Preempted():
			preempted.Store(true)
			dlCancel()
		case <-dlCtx.Done():
		case <-watchDone:
		}
	}()
	defer close(watchDone)

	var (
		file      *os.File
		firstOpen = true
		dlErr     error
	)
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()

	buf := make([]byte, writeBufferSize)

	for {
		if dlCtx.Err() != nil {
			break
		}

		// Pick the next byte offset to download.
		c.mu.Lock()
		if e.complete {
			c.mu.Unlock()
			break
		}
		var off int64
		if e.hasSeek {
			off = e.seekTarget
			e.hasSeek = false
		} else if e.size == 0 {
			off = 0
		} else if firstOpen && startHint > seekThreshold && startHint < e.size && !e.bitmap.has(int(startHint/chunkSize)) {
			off = startHint
		} else {
			chunk := e.bitmap.firstMissing(0)
			if chunk < 0 {
				e.complete = true
				e.downloaded = e.size
				e.queueOrder = 0
				c.mu.Unlock()
				break
			}
			off = int64(chunk) * chunkSize
		}
		firstOpen = false
		item := e.item

		reqCtx, reqCancel := context.WithCancel(dlCtx)
		e.dlReqCancel = reqCancel
		c.mu.Unlock()

		rangeHeader := ""
		if off > 0 {
			rangeHeader = fmt.Sprintf("bytes=%d-", off)
		}

		resp, err := c.opener.Open(reqCtx, item, rangeHeader)
		if err != nil {
			reqCancel()
			if reqCtx.Err() != nil && dlCtx.Err() == nil {
				// Cancelled for a seek; retry immediately at seekTarget.
				continue
			}
			if !preempted.Load() && dlCtx.Err() == nil {
				dlErr = err
			}
			break
		}

		totalSize := resp.ContentLength
		if resp.StatusCode == http.StatusPartialContent {
			if parsed := totalFromContentRange(resp.ContentRange); parsed >= 0 {
				totalSize = parsed
			}
		} else if off > 0 {
			// Upstream returned 200 instead of 206: stream starts at 0.
			off = 0
		}

		if totalSize <= 0 {
			_ = resp.Body.Close()
			reqCancel()
			c.log.Warn("vod upstream content length unknown, falling back to passthrough", "key", item.Key)
			dlErr = errNoSpace
			break
		}

		// Validate consistency with existing metadata and check disk quota.
		c.mu.Lock()
		invalidated := false
		if e.size > 0 && e.size != totalSize {
			c.log.Info("vod content length changed, invalidating cache entry", "key", item.Key, "old", e.size, "new", totalSize)
			invalidated = true
			e.size = 0
			e.bitmap = chunkBitmap{}
			e.downloaded = 0
			e.complete = false
		}

		evicted, fits := c.ensureQuotaLocked(e, totalSize)
		if !fits {
			c.mu.Unlock()
			_ = resp.Body.Close()
			reqCancel()
			c.log.Warn("vod cache quota full, falling back to passthrough", "key", item.Key, "size", totalSize)
			dlErr = errNoSpace
			break
		}

		if e.size == 0 {
			e.size = totalSize
			e.bitmap = newChunkBitmap(totalSize, nil)
		}
		if resp.ContentType != "" {
			e.contentType = resp.ContentType
		} else if e.contentType == "" {
			e.contentType = contentTypeForExt(e.item.Ext)
		}
		needTruncate := invalidated || file == nil
		rowInit := e.toDBRowLocked()
		c.mu.Unlock()

		if len(evicted) > 0 {
			c.removeEvicted(evicted)
		}

		if invalidated {
			if file != nil {
				_ = file.Close()
				file = nil
			}
			_ = os.Remove(c.filePath(item))
			if off > 0 {
				// Re-open from 0 after invalidation.
				_ = resp.Body.Close()
				reqCancel()
				continue
			}
		}

		if file == nil {
			f, err := os.OpenFile(c.filePath(item), os.O_RDWR|os.O_CREATE, 0o644)
			if err != nil {
				_ = resp.Body.Close()
				reqCancel()
				dlErr = fmt.Errorf("vod: open cache file: %w", err)
				break
			}
			file = f
		}
		if needTruncate {
			fi, err := file.Stat()
			if err != nil || fi.Size() != totalSize {
				if err := file.Truncate(totalSize); err != nil {
					_ = resp.Body.Close()
					reqCancel()
					dlErr = fmt.Errorf("vod: truncate cache file: %w", err)
					break
				}
			}
		}
		_ = c.saveRow(context.Background(), rowInit)

		c.mu.Lock()
		e.dlActive = true
		e.dlStart = off
		e.dlPos = off
		e.broadcastLocked()
		newPrio, prioChanged := c.computePriorityLocked(w, e)
		c.mu.Unlock()
		if prioChanged {
			lease.SetPriority(newPrio)
		}

		// Stream bytes to disk.
		curPos := off
		seekRequested := false
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := file.WriteAt(buf[:n], curPos); werr != nil {
					dlErr = fmt.Errorf("vod: write cache file: %w", werr)
					break
				}
				curPos += int64(n)

				var (
					dirtyDB bool
					row     dbRow
				)
				c.mu.Lock()
				e.dlPos = curPos
				// Mark any fully-written 4 MiB chunks in [e.dlStart, curPos).
				firstChunk := int((e.dlStart + chunkSize - 1) / chunkSize)
				if e.dlStart%chunkSize == 0 {
					firstChunk = int(e.dlStart / chunkSize)
				}
				lastChunk := int((curPos - 1) / chunkSize)
				for k := firstChunk; k <= lastChunk && k < e.bitmap.numChunks; k++ {
					cEnd := int64(k+1) * chunkSize
					if cEnd > e.size {
						cEnd = e.size
					}
					if curPos >= cEnd && e.bitmap.set(k) {
						dirtyDB = true
					}
				}
				if dirtyDB {
					e.downloaded = e.bitmap.downloadedBytes(e.size)
					if e.bitmap.allComplete() {
						e.complete = true
						e.downloaded = e.size
						e.queueOrder = 0
					}
					row = e.toDBRowLocked()
				}
				newPrio, prioChanged := c.computePriorityLocked(w, e)
				e.broadcastLocked()
				c.mu.Unlock()

				if prioChanged {
					lease.SetPriority(newPrio)
				}
				if dirtyDB {
					_ = c.saveRow(context.Background(), row)
				}
			}

			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					break
				}
				if reqCtx.Err() != nil && dlCtx.Err() == nil {
					seekRequested = true
					break
				}
				if !preempted.Load() && dlCtx.Err() == nil {
					dlErr = rerr
				}
				break
			}
		}

		_ = resp.Body.Close()
		reqCancel()

		c.mu.Lock()
		e.dlActive = false
		e.dlReqCancel = nil
		done := e.complete
		c.mu.Unlock()

		if done || dlErr != nil || dlCtx.Err() != nil {
			break
		}
		if seekRequested {
			continue
		}
		// Loop around to fill any remaining missing chunks (e.g. before a seek offset).
	}

	c.finishDownload(w, e, file, preempted.Load(), dlErr)
}

func (c *Cache) finishDownload(w *listWorker, e *entry, file *os.File, preempted bool, dlErr error) {
	if file != nil {
		_ = file.Sync()
	}

	c.mu.Lock()
	e.dlActive = false
	e.dlLease = nil
	e.dlCancel = nil
	e.dlReqCancel = nil
	e.hasSeek = false
	e.dlErr = dlErr

	now := c.now()
	switch {
	case e.complete:
		e.state = stateIdle
		e.queueOrder = 0
	case c.closed:
		// Preserve queueOrder so persisted prefetch queue resumes on restart.
		if e.queueOrder > 0 {
			e.state = stateQueued
		} else {
			e.state = statePaused
		}
	case errors.Is(dlErr, errNoSpace):
		e.queueOrder = 0
		e.state = statePaused
	case preempted || w.internalPreempt:
		if e.shouldCompleteLocked(now, c.completeAfter) || e.activeReaders > 0 {
			if e.queueOrder == 0 {
				c.nextQueueOrder++
				e.queueOrder = c.nextQueueOrder
			}
			e.state = stateQueued
		} else {
			e.queueOrder = 0
			e.state = statePaused
		}
	case dlErr != nil:
		e.queueOrder = 0
		e.state = statePaused
	default:
		// Readers may have arrived while the download was stopping (e.g. a seek right after the
		// previous client left): keep downloading for them.
		if e.shouldCompleteLocked(now, c.completeAfter) || e.activeReaders > 0 {
			if e.queueOrder == 0 {
				c.nextQueueOrder++
				e.queueOrder = c.nextQueueOrder
			}
			e.state = stateQueued
		} else {
			e.queueOrder = 0
			e.state = statePaused
		}
	}

	save := e.size > 0 || e.prefetched
	var row dbRow
	if save {
		row = e.toDBRowLocked()
	}
	needWake := e.state == stateQueued && !c.closed
	e.broadcastLocked()
	c.mu.Unlock()

	if save {
		_ = c.saveRow(context.Background(), row)
	}
	if needWake {
		w.wake()
	}
}

// computePriorityLocked determines whether the current download should be Interactive or Background.
// Caller must hold c.mu.
func (c *Cache) computePriorityLocked(w *listWorker, e *entry) (slots.Priority, bool) {
	want := slots.Background
	if e.activeReaders > 0 {
		for r := range e.readers {
			if r.waiting {
				want = slots.Interactive
				break
			}
			// If downloader is not active on the reader's region, or less than 256 MiB ahead of the reader:
			if !e.dlActive || r.pos < e.dlStart || r.pos > e.dlPos || (e.dlPos-r.pos) < aheadThreshold {
				want = slots.Interactive
				break
			}
		}
	}
	if want != w.currentPrio {
		w.currentPrio = want
		return want, true
	}
	return want, false
}
