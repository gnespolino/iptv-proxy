package store

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

// Profiles returns all client profiles ordered by ID, together with their
// assigned ListIDs ordered by ID.
func (s *Store) Profiles(ctx context.Context) ([]catalog.Profile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, username, password, enabled FROM profiles ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: profiles: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []catalog.Profile
	idxByID := map[int64]int{}
	for rows.Next() {
		var p catalog.Profile
		var enabled int
		if err := rows.Scan(&p.ID, &p.Name, &p.Username, &p.Password, &enabled); err != nil {
			return nil, fmt.Errorf("store: profiles: %w", err)
		}
		p.Enabled = enabled != 0
		idxByID[p.ID] = len(out)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: profiles: %w", err)
	}
	_ = rows.Close()

	if len(out) == 0 {
		return nil, nil
	}

	lrows, err := s.db.QueryContext(ctx, `SELECT profile_id, list_id FROM profile_lists ORDER BY profile_id, list_id`)
	if err != nil {
		return nil, fmt.Errorf("store: profile lists: %w", err)
	}
	defer func() { _ = lrows.Close() }()

	for lrows.Next() {
		var pid int64
		var lid catalog.ListID
		if err := lrows.Scan(&pid, &lid); err != nil {
			return nil, fmt.Errorf("store: profile lists: %w", err)
		}
		if idx, ok := idxByID[pid]; ok {
			out[idx].ListIDs = append(out[idx].ListIDs, lid)
		}
	}
	if err := lrows.Err(); err != nil {
		return nil, fmt.Errorf("store: profile lists: %w", err)
	}
	return out, nil
}

// ProfileByCredentials authenticates an enabled profile by username and
// password using a constant-time password comparison. It returns ErrNotFound
// if the username does not exist, the password does not match, or the profile
// is disabled.
func (s *Store) ProfileByCredentials(ctx context.Context, user, pass string) (catalog.Profile, error) {
	givenHash := sha256.Sum256([]byte(pass))

	var p catalog.Profile
	var enabled int
	err := s.db.QueryRowContext(ctx, `SELECT id, name, username, password, enabled FROM profiles WHERE username = ?`, user).
		Scan(&p.ID, &p.Name, &p.Username, &p.Password, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		dummyHash := sha256.Sum256(nil)
		_ = subtle.ConstantTimeCompare(givenHash[:], dummyHash[:])
		return catalog.Profile{}, fmt.Errorf("store: profile credentials: %w", ErrNotFound)
	}
	if err != nil {
		return catalog.Profile{}, fmt.Errorf("store: profile credentials: %w", err)
	}
	p.Enabled = enabled != 0

	storedHash := sha256.Sum256([]byte(p.Password))
	match := subtle.ConstantTimeCompare(givenHash[:], storedHash[:]) == 1
	if !match || !p.Enabled {
		return catalog.Profile{}, fmt.Errorf("store: profile credentials: %w", ErrNotFound)
	}

	lrows, err := s.db.QueryContext(ctx, `SELECT list_id FROM profile_lists WHERE profile_id = ? ORDER BY list_id`, p.ID)
	if err != nil {
		return catalog.Profile{}, fmt.Errorf("store: profile credentials: %w", err)
	}
	defer func() { _ = lrows.Close() }()
	for lrows.Next() {
		var lid catalog.ListID
		if err := lrows.Scan(&lid); err != nil {
			return catalog.Profile{}, fmt.Errorf("store: profile credentials: %w", err)
		}
		p.ListIDs = append(p.ListIDs, lid)
	}
	if err := lrows.Err(); err != nil {
		return catalog.Profile{}, fmt.Errorf("store: profile credentials: %w", err)
	}
	return p, nil
}

// CreateProfile inserts a profile and its list associations, returning the new
// profile ID (p.ID is ignored).
func (s *Store) CreateProfile(ctx context.Context, p catalog.Profile) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("store: create profile: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `INSERT INTO profiles (name, username, password, enabled) VALUES (?, ?, ?, ?)`,
		p.Name, p.Username, p.Password, boolInt(p.Enabled))
	if err != nil {
		return 0, fmt.Errorf("store: create profile: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: create profile: %w", err)
	}
	if err := putProfileLists(ctx, tx, id, p.ListIDs); err != nil {
		return 0, fmt.Errorf("store: create profile: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: create profile: %w", err)
	}
	return id, nil
}

// UpdateProfile updates a profile and replaces its list associations. Returns
// ErrNotFound if p.ID does not exist. When the password changes or the profile
// is disabled, existing player sessions for this profile are revoked.
func (s *Store) UpdateProfile(ctx context.Context, p catalog.Profile) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: update profile %d: %w", p.ID, err)
	}
	defer func() { _ = tx.Rollback() }()

	var prevPassword string
	var prevEnabled int
	err = tx.QueryRowContext(ctx, `SELECT password, enabled FROM profiles WHERE id = ?`, p.ID).
		Scan(&prevPassword, &prevEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: update profile %d: %w", p.ID, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("store: update profile %d: %w", p.ID, err)
	}

	res, err := tx.ExecContext(ctx, `UPDATE profiles SET name = ?, username = ?, password = ?, enabled = ? WHERE id = ?`,
		p.Name, p.Username, p.Password, boolInt(p.Enabled), p.ID)
	if err != nil {
		return fmt.Errorf("store: update profile %d: %w", p.ID, err)
	}
	if err := mustAffect(res, "update profile", p.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM profile_lists WHERE profile_id = ?`, p.ID); err != nil {
		return fmt.Errorf("store: update profile %d: %w", p.ID, err)
	}
	if err := putProfileLists(ctx, tx, p.ID, p.ListIDs); err != nil {
		return fmt.Errorf("store: update profile %d: %w", p.ID, err)
	}
	if !p.Enabled || p.Password != prevPassword {
		if _, err := tx.ExecContext(ctx, `DELETE FROM player_sessions WHERE profile_id = ?`, p.ID); err != nil {
			return fmt.Errorf("store: revoke player sessions %d: %w", p.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: update profile %d: %w", p.ID, err)
	}
	return nil
}

// DeleteProfile deletes a profile and its list associations, returning
// ErrNotFound if id does not exist.
func (s *Store) DeleteProfile(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM profiles WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete profile %d: %w", id, err)
	}
	return mustAffect(res, "delete profile", id)
}

func putProfileLists(ctx context.Context, tx *sql.Tx, profileID int64, listIDs []catalog.ListID) error {
	if len(listIDs) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO profile_lists (profile_id, list_id) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, lid := range listIDs {
		if _, err := stmt.ExecContext(ctx, profileID, lid); err != nil {
			return err
		}
	}
	return nil
}
