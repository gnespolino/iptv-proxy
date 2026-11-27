package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

func TestPlayerSessionsLifecycle(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "iptv.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	listID, err := st.CreateList(ctx, catalog.List{
		Name:     "Main",
		BaseURL:  "http://provider.invalid:80",
		Username: "u",
		Password: "p",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("create list: %v", err)
	}

	profID, err := st.CreateProfile(ctx, catalog.Profile{
		Name:     "Salotto",
		Username: "salotto",
		Password: "secret1",
		Enabled:  true,
		ListIDs:  []catalog.ListID{listID},
	})
	if err != nil {
		t.Fatalf("create profile: %v", err)
	}

	now := time.Now().UTC()
	exp := now.Add(24 * time.Hour)

	if err := st.CreatePlayerSession(ctx, "hash-1", profID, exp); err != nil {
		t.Fatalf("create session 1: %v", err)
	}
	if err := st.CreatePlayerSession(ctx, "hash-2", profID, exp); err != nil {
		t.Fatalf("create session 2: %v", err)
	}

	// Valid lookup returns profile and its list IDs.
	got, err := st.LookupPlayerSession(ctx, "hash-1", now)
	if err != nil {
		t.Fatalf("lookup session 1: %v", err)
	}
	if got.ID != profID || got.Name != "Salotto" || len(got.ListIDs) != 1 || got.ListIDs[0] != listID {
		t.Fatalf("unexpected profile: %+v", got)
	}

	// Lookup after expiry fails with ErrNotFound.
	if _, err := st.LookupPlayerSession(ctx, "hash-1", exp.Add(time.Second)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired lookup = %v, want ErrNotFound", err)
	}

	// Updating profile name only preserves existing sessions.
	if err := st.UpdateProfile(ctx, catalog.Profile{
		ID:       profID,
		Name:     "Salotto TV",
		Username: "salotto",
		Password: "secret1",
		Enabled:  true,
		ListIDs:  []catalog.ListID{listID},
	}); err != nil {
		t.Fatalf("update profile name: %v", err)
	}
	if _, err := st.LookupPlayerSession(ctx, "hash-1", now.Add(2*time.Minute)); err != nil {
		t.Fatalf("session should survive name-only update: %v", err)
	}

	// Deleting one session leaves the other intact.
	if err := st.DeletePlayerSession(ctx, "hash-1"); err != nil {
		t.Fatalf("delete session 1: %v", err)
	}
	if _, err := st.LookupPlayerSession(ctx, "hash-1", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted session lookup = %v, want ErrNotFound", err)
	}
	if _, err := st.LookupPlayerSession(ctx, "hash-2", now); err != nil {
		t.Fatalf("session 2 should still exist: %v", err)
	}

	// Changing password revokes all sessions for the profile.
	if err := st.UpdateProfile(ctx, catalog.Profile{
		ID:       profID,
		Name:     "Salotto TV",
		Username: "salotto",
		Password: "secret2",
		Enabled:  true,
		ListIDs:  []catalog.ListID{listID},
	}); err != nil {
		t.Fatalf("update profile password: %v", err)
	}
	if _, err := st.LookupPlayerSession(ctx, "hash-2", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("password change must revoke session, got %v", err)
	}

	// Disabling profile revokes sessions immediately.
	if err := st.CreatePlayerSession(ctx, "hash-3", profID, exp); err != nil {
		t.Fatalf("create session 3: %v", err)
	}
	if err := st.UpdateProfile(ctx, catalog.Profile{
		ID:       profID,
		Name:     "Salotto TV",
		Username: "salotto",
		Password: "secret2",
		Enabled:  false,
		ListIDs:  []catalog.ListID{listID},
	}); err != nil {
		t.Fatalf("disable profile: %v", err)
	}
	if _, err := st.LookupPlayerSession(ctx, "hash-3", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("disabling profile must revoke session, got %v", err)
	}

	// Re-enable and test DeletePlayerSessionsForProfile and PurgeExpiredPlayerSessions.
	if err := st.UpdateProfile(ctx, catalog.Profile{
		ID:       profID,
		Name:     "Salotto TV",
		Username: "salotto",
		Password: "secret2",
		Enabled:  true,
		ListIDs:  []catalog.ListID{listID},
	}); err != nil {
		t.Fatalf("re-enable profile: %v", err)
	}
	if err := st.CreatePlayerSession(ctx, "hash-old", profID, now.Add(-time.Hour)); err != nil {
		t.Fatalf("create old session: %v", err)
	}
	if err := st.CreatePlayerSession(ctx, "hash-fresh", profID, exp); err != nil {
		t.Fatalf("create fresh session: %v", err)
	}
	if err := st.PurgeExpiredPlayerSessions(ctx, now); err != nil {
		t.Fatalf("purge expired: %v", err)
	}
	if _, err := st.LookupPlayerSession(ctx, "hash-fresh", now); err != nil {
		t.Fatalf("fresh session should remain after purge: %v", err)
	}
	if err := st.DeletePlayerSessionsForProfile(ctx, profID); err != nil {
		t.Fatalf("delete sessions for profile: %v", err)
	}
	if _, err := st.LookupPlayerSession(ctx, "hash-fresh", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("session should be gone after DeletePlayerSessionsForProfile: %v", err)
	}
}
