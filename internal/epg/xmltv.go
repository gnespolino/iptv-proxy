package epg

import (
	"bufio"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

const (
	epgPastWindow   = 24 * time.Hour
	epgFutureWindow = 7 * 24 * time.Hour
	xmltvTimeFormat = "20060102150405 -0700"
	xmltvBufSize    = 64 << 10
)

type xmlText struct {
	Lang  string `xml:"lang,attr,omitempty"`
	Value string `xml:",chardata"`
}

type xmlIcon struct {
	Src string `xml:"src,attr"`
}

type xmlChannel struct {
	ID           string    `xml:"id,attr"`
	DisplayNames []xmlText `xml:"display-name"`
	Icons        []xmlIcon `xml:"icon"`
}

type xmlProgramme struct {
	Start     string    `xml:"start,attr"`
	Stop      string    `xml:"stop,attr"`
	Channel   string    `xml:"channel,attr"`
	Titles    []xmlText `xml:"title"`
	SubTitles []xmlText `xml:"sub-title"`
	Descs     []xmlText `xml:"desc"`
}

type xmlOutChannel struct {
	XMLName     xml.Name `xml:"channel"`
	ID          string   `xml:"id,attr"`
	DisplayName string   `xml:"display-name"`
	Icon        *xmlIcon `xml:"icon,omitempty"`
}

type xmlOutProgramme struct {
	XMLName  xml.Name `xml:"programme"`
	Start    string   `xml:"start,attr"`
	Stop     string   `xml:"stop,attr"`
	Channel  string   `xml:"channel,attr"`
	Title    xmlText  `xml:"title"`
	SubTitle *xmlText `xml:"sub-title,omitempty"`
	Desc     *xmlText `xml:"desc,omitempty"`
}

// Import streams an XMLTV document from xmltv into SQLite for list id,
// replacing the list's existing EPG data atomically in a single transaction.
// Only programmes overlapping [now-24h, now+7d] are retained.
func (r *Refresher) Import(ctx context.Context, id catalog.ListID, xmltv io.Reader) (channels, programmes int, err error) {
	if r.opt.Store == nil {
		return 0, 0, errors.New("epg: store is nil")
	}

	now := r.now().UTC()
	winStart := now.Add(-epgPastWindow)
	winEnd := now.Add(epgFutureWindow)

	tx, err := r.opt.Store.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("epg: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM epg_programme WHERE list_id = ?`, id); err != nil {
		return 0, 0, fmt.Errorf("epg: clear programmes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM epg_channel WHERE list_id = ?`, id); err != nil {
		return 0, 0, fmt.Errorf("epg: clear channels: %w", err)
	}

	insCh, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO epg_channel (list_id, channel_id, display_name, icon) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, fmt.Errorf("epg: prepare channel insert: %w", err)
	}
	defer func() { _ = insCh.Close() }()

	insPr, err := tx.PrepareContext(ctx, `INSERT INTO epg_programme (list_id, channel_id, start, stop, title, sub_title, description, lang) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, fmt.Errorf("epg: prepare programme insert: %w", err)
	}
	defer func() { _ = insPr.Close() }()

	dec := xml.NewDecoder(bufio.NewReaderSize(xmltv, xmltvBufSize))

	var (
		ch xmlChannel
		pr xmlProgramme
	)

	for {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}

		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, 0, fmt.Errorf("epg: parse xmltv: %w", err)
		}

		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}

		switch se.Name.Local {
		case "channel":
			ch = xmlChannel{}
			if err := dec.DecodeElement(&ch, &se); err != nil {
				return 0, 0, fmt.Errorf("epg: decode channel: %w", err)
			}
			chID := strings.TrimSpace(ch.ID)
			if chID == "" {
				continue
			}
			displayName, _ := firstText(ch.DisplayNames)
			icon := firstIcon(ch.Icons)
			if _, err := insCh.ExecContext(ctx, id, chID, displayName, icon); err != nil {
				return 0, 0, fmt.Errorf("epg: insert channel %q: %w", chID, err)
			}

		case "programme":
			pr = xmlProgramme{}
			if err := dec.DecodeElement(&pr, &se); err != nil {
				return 0, 0, fmt.Errorf("epg: decode programme: %w", err)
			}
			chID := strings.TrimSpace(pr.Channel)
			if chID == "" {
				continue
			}
			startTime, err := parseXMLTVTime(pr.Start)
			if err != nil {
				continue
			}
			stopTime := startTime
			if strings.TrimSpace(pr.Stop) != "" {
				if parsedStop, err := parseXMLTVTime(pr.Stop); err == nil {
					stopTime = parsedStop
				}
			}
			if stopTime.Before(winStart) || startTime.After(winEnd) {
				continue
			}

			title, lang := firstText(pr.Titles)
			subTitle, subLang := firstText(pr.SubTitles)
			desc, descLang := firstText(pr.Descs)
			if lang == "" {
				lang = descLang
			}
			if lang == "" {
				lang = subLang
			}

			if _, err := insPr.ExecContext(ctx, id, chID, startTime.Unix(), stopTime.Unix(), title, subTitle, desc, lang); err != nil {
				return 0, 0, fmt.Errorf("epg: insert programme: %w", err)
			}
			programmes++
		}
	}

	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM epg_channel WHERE list_id = ?`, id).Scan(&channels); err != nil {
		return 0, 0, fmt.Errorf("epg: count channels: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("epg: commit: %w", err)
	}

	r.mu.Lock()
	st := r.ensureStateLocked(id)
	st.status.UpdatedAt = now
	st.status.Channels = channels
	st.status.Programmes = programmes
	st.status.LastError = ""
	r.mu.Unlock()

	return channels, programmes, nil
}

// WriteXMLTV streams a unified XMLTV document to w containing only channels
// referenced as EPGChannelID by visible streams of listIDs. When multiple lists
// define the same channel_id, the list with the smallest ListID wins.
func (r *Refresher) WriteXMLTV(ctx context.Context, w io.Writer, listIDs []catalog.ListID) error {
	bw := bufio.NewWriterSize(w, xmltvBufSize)
	if _, err := bw.WriteString(xml.Header); err != nil {
		return err
	}
	enc := xml.NewEncoder(bw)
	tvStart := xml.StartElement{
		Name: xml.Name{Local: "tv"},
		Attr: []xml.Attr{{Name: xml.Name{Local: "generator-info-name"}, Value: "iptv-proxy"}},
	}
	if err := enc.EncodeToken(tvStart); err != nil {
		return err
	}

	if len(listIDs) > 0 && r.opt.Store != nil {
		ph, args := listPlaceholders(listIDs)
		cteArgs := make([]any, 0, len(args)*2)
		cteArgs = append(cteArgs, args...)
		cteArgs = append(cteArgs, args...)

		cte := fmt.Sprintf(`
			WITH visible_ids(channel_id) AS (
				SELECT DISTINCT epg_channel_id
				FROM streams
				WHERE list_id IN (%s)
				  AND hidden = 0
				  AND removed_at IS NULL
				  AND epg_channel_id != ''
			),
			winners(channel_id, list_id) AS (
				SELECT ec.channel_id, MIN(ec.list_id)
				FROM epg_channel ec
				JOIN visible_ids v ON v.channel_id = ec.channel_id
				WHERE ec.list_id IN (%s)
				GROUP BY ec.channel_id
			)`, ph, ph)

		chQuery := cte + `
			SELECT ec.channel_id, ec.display_name, ec.icon
			FROM winners w
			JOIN epg_channel ec ON ec.list_id = w.list_id AND ec.channel_id = w.channel_id
			ORDER BY ec.channel_id`

		chRows, err := r.opt.Store.DB().QueryContext(ctx, chQuery, cteArgs...)
		if err != nil {
			return fmt.Errorf("epg: query xmltv channels: %w", err)
		}
		for chRows.Next() {
			var chID, displayName, icon string
			if err := chRows.Scan(&chID, &displayName, &icon); err != nil {
				_ = chRows.Close()
				return fmt.Errorf("epg: scan xmltv channel: %w", err)
			}
			if displayName == "" {
				displayName = chID
			}
			out := xmlOutChannel{
				ID:          chID,
				DisplayName: displayName,
			}
			if icon != "" {
				out.Icon = &xmlIcon{Src: icon}
			}
			if err := enc.Encode(out); err != nil {
				_ = chRows.Close()
				return err
			}
		}
		if err := chRows.Err(); err != nil {
			_ = chRows.Close()
			return fmt.Errorf("epg: iterate xmltv channels: %w", err)
		}
		_ = chRows.Close()

		prQuery := cte + `
			SELECT p.channel_id, p.start, p.stop, p.title, p.sub_title, p.description, p.lang
			FROM winners w
			JOIN epg_programme p ON p.list_id = w.list_id AND p.channel_id = w.channel_id
			ORDER BY p.channel_id, p.start`

		prRows, err := r.opt.Store.DB().QueryContext(ctx, prQuery, cteArgs...)
		if err != nil {
			return fmt.Errorf("epg: query xmltv programmes: %w", err)
		}
		for prRows.Next() {
			var (
				chID, title, subTitle, desc, lang string
				startSec, stopSec                 int64
			)
			if err := prRows.Scan(&chID, &startSec, &stopSec, &title, &subTitle, &desc, &lang); err != nil {
				_ = prRows.Close()
				return fmt.Errorf("epg: scan xmltv programme: %w", err)
			}
			out := xmlOutProgramme{
				Start:   time.Unix(startSec, 0).UTC().Format(xmltvTimeFormat),
				Stop:    time.Unix(stopSec, 0).UTC().Format(xmltvTimeFormat),
				Channel: chID,
				Title:   xmlText{Lang: lang, Value: title},
			}
			if subTitle != "" {
				out.SubTitle = &xmlText{Lang: lang, Value: subTitle}
			}
			if desc != "" {
				out.Desc = &xmlText{Lang: lang, Value: desc}
			}
			if err := enc.Encode(out); err != nil {
				_ = prRows.Close()
				return err
			}
		}
		if err := prRows.Err(); err != nil {
			_ = prRows.Close()
			return fmt.Errorf("epg: iterate xmltv programmes: %w", err)
		}
		_ = prRows.Close()
	}

	if err := enc.EncodeToken(tvStart.End()); err != nil {
		return err
	}
	if err := enc.Flush(); err != nil {
		return err
	}
	if err := bw.WriteByte('\n'); err != nil {
		return err
	}
	return bw.Flush()
}

func firstText(items []xmlText) (text, lang string) {
	for _, it := range items {
		v := strings.TrimSpace(it.Value)
		if v != "" {
			return v, strings.TrimSpace(it.Lang)
		}
	}
	if len(items) > 0 {
		return "", strings.TrimSpace(items[0].Lang)
	}
	return "", ""
}

func firstIcon(icons []xmlIcon) string {
	for _, ic := range icons {
		if src := strings.TrimSpace(ic.Src); src != "" {
			return src
		}
	}
	return ""
}

func listPlaceholders(ids []catalog.ListID) (string, []any) {
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = int64(id)
	}
	return strings.Join(ph, ", "), args
}

var xmltvTimeLayouts = []string{
	"20060102150405 -0700",
	"20060102150405-0700",
	"20060102150405 MST",
	"20060102150405Z0700",
	"20060102150405",
	"200601021504 -0700",
	"200601021504-0700",
	"200601021504",
}

// parseXMLTVTime parses an XMLTV timestamp (e.g. "20261126220000 +0100") and
// returns it converted to UTC.
func parseXMLTVTime(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("empty xmltv timestamp")
	}
	for _, layout := range xmltvTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid xmltv timestamp %q", raw)
}
