package vod

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

type dbRow struct {
	item        Item
	size        int64
	contentType string
	chunks      []byte
	downloaded  int64
	complete    bool
	lastAccess  time.Time
	pinned      bool
	expiresAt   *time.Time
	prefetched  bool
	watched     time.Duration
	queueOrder  int64
}

func (c *Cache) loadRows(ctx context.Context) ([]dbRow, error) {
	rows, err := c.db.QueryContext(ctx, `
		SELECT key, list_id, kind, upstream_id, ext, title, source_url,
		       size, content_type, chunks, downloaded, complete,
		       last_access, pinned, expires_at, prefetched, watched_ns, queue_order
		FROM vod_cache
	`)
	if err != nil {
		return nil, fmt.Errorf("vod: load metadata: %w", err)
	}
	defer rows.Close()

	var out []dbRow
	for rows.Next() {
		var (
			r          dbRow
			listID     int64
			kind       string
			complete   int
			lastAccess int64
			pinned     int
			expiresAt  sql.NullInt64
			prefetched int
			watchedNs  int64
		)
		if err := rows.Scan(
			&r.item.Key, &listID, &kind, &r.item.UpstreamID, &r.item.Ext, &r.item.Title, &r.item.SourceURL,
			&r.size, &r.contentType, &r.chunks, &r.downloaded, &complete,
			&lastAccess, &pinned, &expiresAt, &prefetched, &watchedNs, &r.queueOrder,
		); err != nil {
			return nil, fmt.Errorf("vod: scan metadata: %w", err)
		}
		r.item.ListID = catalog.ListID(listID)
		r.item.Kind = catalog.Kind(kind)
		r.complete = complete != 0
		if lastAccess > 0 {
			r.lastAccess = time.Unix(0, lastAccess).UTC()
		}
		r.pinned = pinned != 0
		if expiresAt.Valid {
			t := time.Unix(0, expiresAt.Int64).UTC()
			r.expiresAt = &t
		}
		r.prefetched = prefetched != 0
		r.watched = time.Duration(watchedNs)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("vod: iterate metadata: %w", err)
	}
	return out, nil
}

func (c *Cache) saveRow(ctx context.Context, r dbRow) error {
	var exp any
	if r.expiresAt != nil {
		exp = r.expiresAt.UnixNano()
	}
	var lastAcc int64
	if !r.lastAccess.IsZero() {
		lastAcc = r.lastAccess.UnixNano()
	}
	_, err := c.db.ExecContext(ctx, `
		INSERT INTO vod_cache (
			key, list_id, kind, upstream_id, ext, title, source_url,
			size, content_type, chunks, downloaded, complete,
			last_access, pinned, expires_at, prefetched, watched_ns, queue_order
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			list_id = excluded.list_id,
			kind = excluded.kind,
			upstream_id = excluded.upstream_id,
			ext = excluded.ext,
			title = excluded.title,
			source_url = excluded.source_url,
			size = excluded.size,
			content_type = excluded.content_type,
			chunks = excluded.chunks,
			downloaded = excluded.downloaded,
			complete = excluded.complete,
			last_access = excluded.last_access,
			pinned = excluded.pinned,
			expires_at = excluded.expires_at,
			prefetched = excluded.prefetched,
			watched_ns = excluded.watched_ns,
			queue_order = excluded.queue_order
	`,
		r.item.Key, int64(r.item.ListID), string(r.item.Kind), r.item.UpstreamID, r.item.Ext, r.item.Title, r.item.SourceURL,
		r.size, r.contentType, r.chunks, r.downloaded, boolToInt(r.complete),
		lastAcc, boolToInt(r.pinned), exp, boolToInt(r.prefetched), int64(r.watched), r.queueOrder,
	)
	if err != nil {
		return fmt.Errorf("vod: save %s: %w", r.item.Key, err)
	}
	return nil
}

func (c *Cache) deleteRow(ctx context.Context, key string) error {
	_, err := c.db.ExecContext(ctx, `DELETE FROM vod_cache WHERE key = ?`, key)
	if err != nil {
		return fmt.Errorf("vod: delete %s: %w", key, err)
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
