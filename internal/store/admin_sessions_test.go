package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestAdminSessionsLifecycleAndSliding(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	ttl := 12 * time.Hour

	if err := st.CreateAdminSession(ctx, "hash-1", "alice", "id-tok-1", t0, ttl); err != nil {
		t.Fatalf("CreateAdminSession: %v", err)
	}

	// Lookup immediately: valid, not yet slid (within sessionTouchInterval).
	sess, err := st.LookupAdminSession(ctx, "hash-1", t0.Add(10*time.Second), ttl)
	if err != nil {
		t.Fatalf("LookupAdminSession: %v", err)
	}
	if sess.Username != "alice" || sess.IDToken != "id-tok-1" {
		t.Fatalf("unexpected session: %+v", sess)
	}
	if !sess.ExpiresAt.Equal(t0.Add(ttl)) {
		t.Fatalf("ExpiresAt = %v, want %v", sess.ExpiresAt, t0.Add(ttl))
	}

	// Lookup after 6 hours: slides expiration to t0 + 18h.
	t6h := t0.Add(6 * time.Hour)
	sess, err = st.LookupAdminSession(ctx, "hash-1", t6h, ttl)
	if err != nil {
		t.Fatalf("LookupAdminSession at +6h: %v", err)
	}
	if !sess.ExpiresAt.Equal(t6h.Add(ttl)) {
		t.Fatalf("slid ExpiresAt = %v, want %v", sess.ExpiresAt, t6h.Add(ttl))
	}

	// Still valid at t0 + 15h because of sliding window.
	if _, err := st.LookupAdminSession(ctx, "hash-1", t0.Add(15*time.Hour), ttl); err != nil {
		t.Fatalf("expected session valid at +15h after slide: %v", err)
	}

	// Expired well past the slid window.
	if _, err := st.LookupAdminSession(ctx, "hash-1", t0.Add(40*time.Hour), ttl); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for expired session, got %v", err)
	}

	// Purge removes expired rows.
	if err := st.PurgeExpiredAdminSessions(ctx, t0.Add(40*time.Hour)); err != nil {
		t.Fatalf("PurgeExpiredAdminSessions: %v", err)
	}
	if _, err := st.LookupAdminSession(ctx, "hash-1", t0.Add(1*time.Hour), ttl); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after purge, got %v", err)
	}

	// Delete revokes an active session.
	if err := st.CreateAdminSession(ctx, "hash-2", "bob", "", t0, ttl); err != nil {
		t.Fatalf("CreateAdminSession hash-2: %v", err)
	}
	if err := st.DeleteAdminSession(ctx, "hash-2"); err != nil {
		t.Fatalf("DeleteAdminSession: %v", err)
	}
	if _, err := st.LookupAdminSession(ctx, "hash-2", t0.Add(time.Minute), ttl); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}
