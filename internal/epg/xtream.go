package epg

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

const (
	xtreamTimeLayout = "2006-01-02 15:04:05"
	defaultShortLim  = 4
)

var emptyEPGJSON = json.RawMessage(`{"epg_listings":[]}`)

type epgListing struct {
	ID             string `json:"id"`
	EPGID          string `json:"epg_id"`
	Title          string `json:"title"`
	Lang           string `json:"lang"`
	Start          string `json:"start"`
	End            string `json:"end"`
	Description    string `json:"description"`
	ChannelID      string `json:"channel_id"`
	StartTimestamp string `json:"start_timestamp"`
	StopTimestamp  string `json:"stop_timestamp"`
	NowPlaying     int    `json:"now_playing"`
	HasArchive     int    `json:"has_archive"`
}

type epgResponse struct {
	EPGListings []epgListing `json:"epg_listings"`
}

// ShortEPG returns the current and upcoming EPG entries for s in Xtream JSON
// format, up to limit entries (default 4 if limit <= 0).
func (r *Refresher) ShortEPG(ctx context.Context, s catalog.Stream, limit int) (json.RawMessage, error) {
	if limit <= 0 {
		limit = defaultShortLim
	}
	return r.queryEPG(ctx, s, true, limit)
}

// SimpleDataTable returns all locally stored EPG entries for s in Xtream JSON
// format, ordered chronologically.
func (r *Refresher) SimpleDataTable(ctx context.Context, s catalog.Stream) (json.RawMessage, error) {
	return r.queryEPG(ctx, s, false, 0)
}

func (r *Refresher) queryEPG(ctx context.Context, s catalog.Stream, upcomingOnly bool, limit int) (json.RawMessage, error) {
	if s.EPGChannelID == "" || r.opt.Store == nil {
		return emptyEPGJSON, nil
	}

	now := r.now()
	nowUnix := now.Unix()

	listID := s.ListID
	if listID == 0 {
		var minID sql.NullInt64
		err := r.opt.Store.DB().QueryRowContext(ctx,
			`SELECT MIN(list_id) FROM epg_programme WHERE channel_id = ?`, s.EPGChannelID,
		).Scan(&minID)
		if err != nil {
			return nil, fmt.Errorf("epg: resolve list for channel %q: %w", s.EPGChannelID, err)
		}
		if !minID.Valid {
			return emptyEPGJSON, nil
		}
		listID = catalog.ListID(minID.Int64)
	}

	var (
		q    string
		args []any
	)
	if upcomingOnly {
		q = `SELECT id, channel_id, start, stop, title, description, lang
			FROM epg_programme
			WHERE list_id = ? AND channel_id = ? AND stop > ?
			ORDER BY start ASC, id ASC
			LIMIT ?`
		args = []any{listID, s.EPGChannelID, nowUnix, limit}
	} else {
		q = `SELECT id, channel_id, start, stop, title, description, lang
			FROM epg_programme
			WHERE list_id = ? AND channel_id = ?
			ORDER BY start ASC, id ASC`
		args = []any{listID, s.EPGChannelID}
	}

	rows, err := r.opt.Store.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("epg: query programmes for %q: %w", s.EPGChannelID, err)
	}
	defer func() { _ = rows.Close() }()

	listings := make([]epgListing, 0)
	for rows.Next() {
		var (
			rowID             int64
			chID, title, desc string
			lang              string
			startSec, stopSec int64
		)
		if err := rows.Scan(&rowID, &chID, &startSec, &stopSec, &title, &desc, &lang); err != nil {
			return nil, fmt.Errorf("epg: scan programme: %w", err)
		}
		nowPlaying := 0
		if startSec <= nowUnix && nowUnix < stopSec {
			nowPlaying = 1
		}
		listings = append(listings, epgListing{
			ID:             strconv.FormatInt(rowID, 10),
			EPGID:          "",
			Title:          base64.StdEncoding.EncodeToString([]byte(title)),
			Lang:           lang,
			Start:          time.Unix(startSec, 0).In(r.loc).Format(xtreamTimeLayout),
			End:            time.Unix(stopSec, 0).In(r.loc).Format(xtreamTimeLayout),
			Description:    base64.StdEncoding.EncodeToString([]byte(desc)),
			ChannelID:      chID,
			StartTimestamp: strconv.FormatInt(startSec, 10),
			StopTimestamp:  strconv.FormatInt(stopSec, 10),
			NowPlaying:     nowPlaying,
			HasArchive:     0,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("epg: iterate programmes: %w", err)
	}

	if len(listings) == 0 {
		return emptyEPGJSON, nil
	}

	raw, err := json.Marshal(epgResponse{EPGListings: listings})
	if err != nil {
		return nil, fmt.Errorf("epg: marshal listings: %w", err)
	}
	return json.RawMessage(raw), nil
}
