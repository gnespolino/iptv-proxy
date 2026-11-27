package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// AdminSession represents an authenticated admin session created via OIDC.
type AdminSession struct {
	Username   string
	IDToken    string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	LastUsedAt time.Time
}

// CreateAdminSession stores a hashed admin session token with the given TTL from now.
func (s *Store) CreateAdminSession(ctx context.Context, tokenHash, username, idToken string, now time.Time, ttl time.Duration) error {
	if tokenHash == "" {
		return errors.New("store: create admin session: empty token hash")
	}
	if username == "" {
		return errors.New("store: create admin session: empty username")
	}
	nowUTC := now.UTC()
	nowNS := nowUTC.UnixNano()
	expNS := nowUTC.Add(ttl).UnixNano()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO admin_sessions (token_hash, username, id_token, created_at, expires_at, last_used_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		tokenHash, username, idToken, nowNS, expNS, nowNS,
	)
	if err != nil {
		return fmt.Errorf("store: create admin session: %w", err)
	}
	return nil
}

// LookupAdminSession resolves an active admin session by its SHA-256 token hash.
// It returns ErrNotFound if the session does not exist or is expired at now.
// When valid and last_used_at is older than sessionTouchInterval, it slides expires_at
// forward by slidingTTL (when slidingTTL > 0) and refreshes last_used_at.
func (s *Store) LookupAdminSession(ctx context.Context, tokenHash string, now time.Time, slidingTTL time.Duration) (AdminSession, error) {
	if tokenHash == "" {
		return AdminSession{}, fmt.Errorf("store: lookup admin session: %w", ErrNotFound)
	}
	nowUTC := now.UTC()
	nowNS := nowUTC.UnixNano()

	var (
		sess       AdminSession
		createdNS  int64
		expiresNS  int64
		lastUsedNS int64
	)
	err := s.db.QueryRowContext(ctx, `SELECT
		username, id_token, created_at, expires_at, last_used_at
		FROM admin_sessions
		WHERE token_hash = ?`, tokenHash).
		Scan(&sess.Username, &sess.IDToken, &createdNS, &expiresNS, &lastUsedNS)
	if errors.Is(err, sql.ErrNoRows) {
		return AdminSession{}, fmt.Errorf("store: lookup admin session: %w", ErrNotFound)
	}
	if err != nil {
		return AdminSession{}, fmt.Errorf("store: lookup admin session: %w", err)
	}
	if expiresNS <= nowNS {
		return AdminSession{}, fmt.Errorf("store: lookup admin session: %w", ErrNotFound)
	}

	if nowNS-lastUsedNS >= sessionTouchInterval.Nanoseconds() {
		newExpNS := expiresNS
		if slidingTTL > 0 {
			newExpNS = nowUTC.Add(slidingTTL).UnixNano()
		}
		if _, err := s.db.ExecContext(ctx,
			`UPDATE admin_sessions SET last_used_at = ?, expires_at = ? WHERE token_hash = ?`,
			nowNS, newExpNS, tokenHash,
		); err == nil {
			lastUsedNS = nowNS
			expiresNS = newExpNS
		}
	}

	sess.CreatedAt = time.Unix(0, createdNS).UTC()
	sess.ExpiresAt = time.Unix(0, expiresNS).UTC()
	sess.LastUsedAt = time.Unix(0, lastUsedNS).UTC()
	return sess, nil
}

// DeleteAdminSession revokes one admin session by token hash.
func (s *Store) DeleteAdminSession(ctx context.Context, tokenHash string) error {
	if tokenHash == "" {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE token_hash = ?`, tokenHash); err != nil {
		return fmt.Errorf("store: delete admin session: %w", err)
	}
	return nil
}

// PurgeExpiredAdminSessions removes all admin sessions expired at or before now.
func (s *Store) PurgeExpiredAdminSessions(ctx context.Context, now time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE expires_at <= ?`, now.UTC().UnixNano()); err != nil {
		return fmt.Errorf("store: purge expired admin sessions: %w", err)
	}
	return nil
}
