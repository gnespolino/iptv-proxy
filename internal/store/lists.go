package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/redact"
)

const listColumns = `id, name, kind, base_url, username, password, playlist_url, epg_url, max_conns, enabled, synced_at, last_error`

func normalizeListKind(k catalog.ListKind) catalog.ListKind {
	if k == "" {
		return catalog.ListXtream
	}
	return k
}

func scanList(sc interface{ Scan(...any) error }) (catalog.List, error) {
	var (
		l       catalog.List
		kind    string
		enabled int
		synced  sql.NullInt64
	)
	if err := sc.Scan(&l.ID, &l.Name, &kind, &l.BaseURL, &l.Username, &l.Password, &l.PlaylistURL, &l.EPGURL, &l.MaxConns, &enabled, &synced, &l.LastError); err != nil {
		return catalog.List{}, err
	}
	l.Kind = normalizeListKind(catalog.ListKind(kind))
	l.Enabled = enabled != 0
	l.SyncedAt = fromNanos(synced)
	return l, nil
}

// Lists returns all lists ordered by ID.
func (s *Store) Lists(ctx context.Context) ([]catalog.List, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+listColumns+` FROM lists ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: lists: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []catalog.List
	for rows.Next() {
		l, err := scanList(rows)
		if err != nil {
			return nil, fmt.Errorf("store: lists: %w", err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: lists: %w", err)
	}
	return out, nil
}

// GetList returns one list or ErrNotFound.
func (s *Store) GetList(ctx context.Context, id catalog.ListID) (catalog.List, error) {
	l, err := scanList(s.db.QueryRowContext(ctx, `SELECT `+listColumns+` FROM lists WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return catalog.List{}, fmt.Errorf("store: list %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return catalog.List{}, fmt.Errorf("store: list %d: %w", id, err)
	}
	return l, nil
}

// CreateList inserts a list and returns its new ID (l.ID is ignored).
// SyncedAt and LastError are stored as given.
func (s *Store) CreateList(ctx context.Context, l catalog.List) (catalog.ListID, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO lists (name, kind, base_url, username, password, playlist_url, epg_url, max_conns, enabled, synced_at, last_error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		l.Name, string(normalizeListKind(l.Kind)), l.BaseURL, l.Username, l.Password, l.PlaylistURL, l.EPGURL,
		l.MaxConns, boolInt(l.Enabled), nanos(l.SyncedAt), l.LastError)
	if err != nil {
		return 0, fmt.Errorf("store: create list: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: create list: %w", err)
	}
	return catalog.ListID(id), nil
}

// UpdateList updates the editable fields of a list (name, kind, URLs, credentials,
// MaxConns, Enabled). SyncedAt and LastError are owned by MarkListSynced.
func (s *Store) UpdateList(ctx context.Context, l catalog.List) error {
	res, err := s.db.ExecContext(ctx, `UPDATE lists SET name = ?, kind = ?, base_url = ?, username = ?, password = ?, playlist_url = ?, epg_url = ?, max_conns = ?, enabled = ?
		WHERE id = ?`,
		l.Name, string(normalizeListKind(l.Kind)), l.BaseURL, l.Username, l.Password, l.PlaylistURL, l.EPGURL,
		l.MaxConns, boolInt(l.Enabled), l.ID)
	if err != nil {
		return fmt.Errorf("store: update list %d: %w", l.ID, err)
	}
	return mustAffect(res, "update list", int64(l.ID))
}

// SetListEPGURL updates only the EPGURL field of list id.
func (s *Store) SetListEPGURL(ctx context.Context, id catalog.ListID, url string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE lists SET epg_url = ? WHERE id = ?`, url, id)
	if err != nil {
		return fmt.Errorf("store: set list %d epg url: %w", id, err)
	}
	return mustAffect(res, "set list epg url", int64(id))
}

// DeleteList deletes a list together with its whole catalog, identities,
// channel settings and profile links. Its IDs are never reused.
func (s *Store) DeleteList(ctx context.Context, id catalog.ListID) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM lists WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete list %d: %w", id, err)
	}
	if err := mustAffect(res, "delete list", int64(id)); err != nil {
		return err
	}
	// Dissolve any channel group left with fewer than 2 members after cascading stream deletes.
	_, _ = s.db.ExecContext(ctx, `DELETE FROM channel_groups WHERE id NOT IN (
		SELECT group_id FROM channel_group_members GROUP BY group_id HAVING COUNT(*) >= 2
	)`)
	return nil
}

// MarkListSynced records the outcome of a sync. On success (syncErr == nil)
// SyncedAt becomes at and LastError is cleared; on failure LastError gets the
// (credential-redacted) error text and SyncedAt keeps the time of the last
// successful sync.
func (s *Store) MarkListSynced(ctx context.Context, id catalog.ListID, at time.Time, syncErr error) error {
	var res sql.Result
	var err error
	if syncErr == nil {
		res, err = s.db.ExecContext(ctx, `UPDATE lists SET synced_at = ?, last_error = '' WHERE id = ?`, nanos(at), id)
	} else {
		l, gerr := s.GetList(ctx, id)
		if gerr != nil {
			return gerr
		}
		msg := redactErr(syncErr.Error(), l)
		res, err = s.db.ExecContext(ctx, `UPDATE lists SET last_error = ? WHERE id = ?`, msg, id)
	}
	if err != nil {
		return fmt.Errorf("store: mark list %d synced: %w", id, err)
	}
	return mustAffect(res, "mark list synced", int64(id))
}

// minSecretLen avoids mangling messages when a credential is a very short,
// common string; such values are still caught by URL redaction.
const minSecretLen = 3

func redactErr(msg string, l catalog.List) string {
	msg = redact.String(msg)
	for _, secret := range []string{l.Password, l.Username} {
		if len(secret) >= minSecretLen {
			msg = strings.ReplaceAll(msg, secret, "***")
		}
	}
	return msg
}

func mustAffect(res sql.Result, op string, id int64) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: %s %d: %w", op, id, err)
	}
	if n == 0 {
		return fmt.Errorf("store: %s %d: %w", op, id, ErrNotFound)
	}
	return nil
}
