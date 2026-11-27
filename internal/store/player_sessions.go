package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

// sessionTouchInterval bounds how often LookupPlayerSession writes last_used_at
// so concurrent player requests do not contend on SQLite writes.
const sessionTouchInterval = time.Minute

// CreatePlayerSession stores a hashed player session token for profileID.
func (s *Store) CreatePlayerSession(ctx context.Context, tokenHash string, profileID int64, expiresAt time.Time) error {
	if tokenHash == "" {
		return errors.New("store: create player session: empty token hash")
	}
	now := time.Now().UTC().UnixNano()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO player_sessions (token_hash, profile_id, created_at, expires_at, last_used_at)
		 VALUES (?, ?, ?, ?, ?)`,
		tokenHash, profileID, now, expiresAt.UTC().UnixNano(), now,
	)
	if err != nil {
		return fmt.Errorf("store: create player session: %w", err)
	}
	return nil
}

// LookupPlayerSession resolves an active session by its SHA-256 token hash.
// It returns ErrNotFound if the session does not exist, is expired at now, or
// belongs to a disabled profile. When valid, last_used_at is refreshed lightly.
func (s *Store) LookupPlayerSession(ctx context.Context, tokenHash string, now time.Time) (catalog.Profile, error) {
	if tokenHash == "" {
		return catalog.Profile{}, fmt.Errorf("store: lookup player session: %w", ErrNotFound)
	}
	nowNS := now.UTC().UnixNano()

	var (
		p          catalog.Profile
		enabled    int
		expiresNS  int64
		lastUsedNS int64
	)
	err := s.db.QueryRowContext(ctx, `SELECT
		p.id, p.name, p.username, p.password, p.enabled,
		ps.expires_at, ps.last_used_at
		FROM player_sessions ps
		JOIN profiles p ON p.id = ps.profile_id
		WHERE ps.token_hash = ?`, tokenHash).
		Scan(&p.ID, &p.Name, &p.Username, &p.Password, &enabled, &expiresNS, &lastUsedNS)
	if errors.Is(err, sql.ErrNoRows) {
		return catalog.Profile{}, fmt.Errorf("store: lookup player session: %w", ErrNotFound)
	}
	if err != nil {
		return catalog.Profile{}, fmt.Errorf("store: lookup player session: %w", err)
	}
	p.Enabled = enabled != 0
	if !p.Enabled || expiresNS <= nowNS {
		return catalog.Profile{}, fmt.Errorf("store: lookup player session: %w", ErrNotFound)
	}

	lrows, err := s.db.QueryContext(ctx, `SELECT list_id FROM profile_lists WHERE profile_id = ? ORDER BY list_id`, p.ID)
	if err != nil {
		return catalog.Profile{}, fmt.Errorf("store: lookup player session lists: %w", err)
	}
	defer func() { _ = lrows.Close() }()
	for lrows.Next() {
		var lid catalog.ListID
		if err := lrows.Scan(&lid); err != nil {
			return catalog.Profile{}, fmt.Errorf("store: lookup player session lists: %w", err)
		}
		p.ListIDs = append(p.ListIDs, lid)
	}
	if err := lrows.Err(); err != nil {
		return catalog.Profile{}, fmt.Errorf("store: lookup player session lists: %w", err)
	}

	if nowNS-lastUsedNS >= sessionTouchInterval.Nanoseconds() {
		_, _ = s.db.ExecContext(ctx, `UPDATE player_sessions SET last_used_at = ? WHERE token_hash = ?`, nowNS, tokenHash)
	}
	return p, nil
}

// DeletePlayerSession revokes one session by token hash.
func (s *Store) DeletePlayerSession(ctx context.Context, tokenHash string) error {
	if tokenHash == "" {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM player_sessions WHERE token_hash = ?`, tokenHash); err != nil {
		return fmt.Errorf("store: delete player session: %w", err)
	}
	return nil
}

// DeletePlayerSessionsForProfile revokes all sessions belonging to profileID.
func (s *Store) DeletePlayerSessionsForProfile(ctx context.Context, profileID int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM player_sessions WHERE profile_id = ?`, profileID); err != nil {
		return fmt.Errorf("store: delete player sessions for profile %d: %w", profileID, err)
	}
	return nil
}

// PurgeExpiredPlayerSessions removes all sessions expired at or before now.
func (s *Store) PurgeExpiredPlayerSessions(ctx context.Context, now time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM player_sessions WHERE expires_at <= ?`, now.UTC().UnixNano()); err != nil {
		return fmt.Errorf("store: purge expired player sessions: %w", err)
	}
	return nil
}
