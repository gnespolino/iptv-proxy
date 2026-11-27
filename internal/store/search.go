package store

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

// Search performs a full-text prefix search across live channels, movies and
// series (original and custom names), filtered by kinds (empty = all) and
// listIDs (empty = all). Hidden and removed items are excluded. A non-positive
// limit imposes no row cap.
func (s *Store) Search(ctx context.Context, q string, kinds []catalog.Kind, listIDs []catalog.ListID, limit int) ([]catalog.SearchHit, error) {
	streamKinds, wantSeries, err := splitSearchKinds(kinds)
	if err != nil {
		return nil, err
	}
	ftsQuery := buildFTSQuery(q)
	if ftsQuery == "" {
		return nil, nil
	}

	var branches []string
	var args []any

	if len(streamKinds) > 0 {
		var w whereBuilder
		w.add("streams_fts MATCH ?", ftsQuery)
		if len(streamKinds) < 2 {
			inList(&w, "s.kind", streamKinds)
		}
		inList(&w, "s.list_id", listIDs)
		w.add("s.hidden = 0")
		w.add("s.removed_at IS NULL")
		branches = append(branches, `SELECT s.kind, s.id, s.list_id, COALESCE(NULLIF(s.custom_name, ''), s.name), s.logo, bm25(streams_fts) AS rank
			FROM streams_fts
			JOIN streams s ON s.id = streams_fts.rowid`+w.sql())
		args = append(args, w.args...)
	}

	if wantSeries {
		var w whereBuilder
		w.add("series_fts MATCH ?", ftsQuery)
		inList(&w, "s.list_id", listIDs)
		w.add("s.hidden = 0")
		w.add("s.removed_at IS NULL")
		branches = append(branches, `SELECT 'series', s.id, s.list_id, COALESCE(NULLIF(s.custom_name, ''), s.name), s.cover, bm25(series_fts) AS rank
			FROM series_fts
			JOIN series s ON s.id = series_fts.rowid`+w.sql())
		args = append(args, w.args...)
	}

	if len(branches) == 0 {
		return nil, nil
	}

	sqlQuery := strings.Join(branches, " UNION ALL ") + " ORDER BY rank, id"
	if limit > 0 {
		sqlQuery += fmt.Sprintf(" LIMIT %d", limit)
	}

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []catalog.SearchHit
	for rows.Next() {
		var h catalog.SearchHit
		var kind string
		var rank float64
		if err := rows.Scan(&kind, &h.ID, &h.ListID, &h.Name, &h.Logo, &rank); err != nil {
			return nil, fmt.Errorf("store: search: %w", err)
		}
		h.Kind = catalog.Kind(kind)
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	return out, nil
}

func splitSearchKinds(kinds []catalog.Kind) (streamKinds []string, wantSeries bool, err error) {
	if len(kinds) == 0 {
		return []string{string(catalog.KindLive), string(catalog.KindMovie)}, true, nil
	}
	seenStream := map[catalog.Kind]bool{}
	for _, k := range kinds {
		switch k {
		case catalog.KindLive, catalog.KindMovie:
			if !seenStream[k] {
				seenStream[k] = true
				streamKinds = append(streamKinds, string(k))
			}
		case catalog.KindSeries:
			wantSeries = true
		default:
			return nil, false, fmt.Errorf("store: search: invalid kind %q", k)
		}
	}
	return streamKinds, wantSeries, nil
}

// buildFTSQuery extracts alphanumeric tokens from user input and turns each
// into a quoted prefix term ("token"*) so FTS5 syntax characters never cause
// parse errors while unicode61 diacritic folding still applies.
func buildFTSQuery(q string) string {
	var parts []string
	var tok strings.Builder
	flush := func() {
		if tok.Len() == 0 {
			return
		}
		parts = append(parts, `"`+tok.String()+`"*`)
		tok.Reset()
	}
	for _, r := range q {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			tok.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return strings.Join(parts, " ")
}
