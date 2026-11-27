package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

// ProfileCategories returns the category choice of a profile (mode "all" with no exclusions by default).
func (s *Store) ProfileCategories(ctx context.Context, profileID int64) (catalog.ProfileCategories, error) {
	pc := catalog.ProfileCategories{Mode: catalog.CategoriesAll, IDs: map[int64]bool{}}
	var mode string
	err := s.db.QueryRowContext(ctx, `SELECT category_mode FROM profiles WHERE id = ?`, profileID).Scan(&mode)
	if err != nil {
		return pc, mapNotFound(err, "store: profile categories")
	}
	if catalog.CategoryMode(mode) == catalog.CategoriesSelected {
		pc.Mode = catalog.CategoriesSelected
	}
	rows, err := s.db.QueryContext(ctx, `SELECT category_id FROM profile_categories WHERE profile_id = ?`, profileID)
	if err != nil {
		return pc, fmt.Errorf("store: profile categories: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return pc, fmt.Errorf("store: profile categories: %w", err)
		}
		pc.IDs[id] = true
	}
	return pc, rows.Err()
}

// SetProfileCategoryMode switches the mode. Switching keeps nothing: the listed categories meant
// "excluded" in one mode and "included" in the other, so the list is cleared.
func (s *Store) SetProfileCategoryMode(ctx context.Context, profileID int64, mode catalog.CategoryMode) error {
	if mode != catalog.CategoriesAll && mode != catalog.CategoriesSelected {
		return fmt.Errorf("store: invalid category mode %q", mode)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: set category mode: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var cur string
	if err := tx.QueryRowContext(ctx, `SELECT category_mode FROM profiles WHERE id = ?`, profileID).Scan(&cur); err != nil {
		return mapNotFound(err, "store: set category mode")
	}
	if cur == string(mode) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE profiles SET category_mode = ? WHERE id = ?`, string(mode), profileID); err != nil {
		return fmt.Errorf("store: set category mode: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM profile_categories WHERE profile_id = ?`, profileID); err != nil {
		return fmt.Errorf("store: set category mode: %w", err)
	}
	return tx.Commit()
}

// SetProfileCategories adds (listed=true) or removes category ids from the profile's list.
func (s *Store) SetProfileCategories(ctx context.Context, profileID int64, ids []int64, listed bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: set profile categories: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := `DELETE FROM profile_categories WHERE profile_id = ? AND category_id = ?`
	if listed {
		q = `INSERT OR IGNORE INTO profile_categories (profile_id, category_id) VALUES (?, ?)`
	}
	stmt, err := tx.PrepareContext(ctx, q)
	if err != nil {
		return fmt.Errorf("store: set profile categories: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, id := range ids {
		if _, err := stmt.ExecContext(ctx, profileID, id); err != nil {
			return fmt.Errorf("store: set profile categories: %w", err)
		}
	}
	return tx.Commit()
}

// HiddenCategoryIDs returns the ids of the categories hidden in the catalog for the given lists.
func (s *Store) HiddenCategoryIDs(ctx context.Context, listIDs []catalog.ListID) (map[int64]bool, error) {
	var w whereBuilder
	inList(&w, "list_id", listIDs)
	w.add("hidden = 1")
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM categories`+w.sql(), w.args...)
	if err != nil {
		return nil, fmt.Errorf("store: hidden categories: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: hidden categories: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

func mapNotFound(err error, op string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s: %w", op, ErrNotFound)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// CategoryCounts returns how many visible, not removed items (live, movies, series) each category holds.
func (s *Store) CategoryCounts(ctx context.Context, listIDs []catalog.ListID) (map[int64]int, error) {
	out := map[int64]int{}
	for _, table := range []string{"streams", "series"} {
		var w whereBuilder
		inList(&w, "list_id", listIDs)
		w.add("hidden = 0")
		w.add("removed_at IS NULL")
		rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(category_id, 0), COUNT(*) FROM `+table+w.sql()+` GROUP BY 1`, w.args...)
		if err != nil {
			return nil, fmt.Errorf("store: category counts: %w", err)
		}
		for rows.Next() {
			var id int64
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("store: category counts: %w", err)
			}
			out[id] += n
		}
		_ = rows.Close()
	}
	return out, nil
}
