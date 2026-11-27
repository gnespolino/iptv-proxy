package upstream

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"path"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

const uncategorizedGroupName = "Senza categoria"

// SnapshotFromM3U fetches get.php (m3u_plus) and builds a catalog.Snapshot from
// the playlist. Entries whose host differs from the provider base URL (such as
// external separator lines) are discarded. For plain M3U lists, it is equivalent
// to Snapshot.
func (c *Client) SnapshotFromM3U(ctx context.Context) (catalog.Snapshot, error) {
	if c.isM3U() {
		return c.Snapshot(ctx)
	}

	q := url.Values{}
	q.Set("username", c.list.Username)
	q.Set("password", c.list.Password)
	q.Set("type", "m3u_plus")
	q.Set("output", "ts")
	rawURL := c.baseURL + "/get.php?" + q.Encode()

	resp, err := c.doGet(ctx, c.apiClient, rawURL, "")
	if err != nil {
		return catalog.Snapshot{}, err
	}
	defer resp.Body.Close()

	baseParsed, err := url.Parse(c.baseURL)
	if err != nil {
		return catalog.Snapshot{}, fmt.Errorf("upstream: parse base URL: %w", c.redactErr(err))
	}

	snap, err := parseM3U(resp.Body, baseParsed.Hostname())
	if err != nil {
		return catalog.Snapshot{}, fmt.Errorf("upstream: parse M3U: %w", c.redactErr(err))
	}
	return snap, nil
}

func (c *Client) snapshotPlainM3U(ctx context.Context) (catalog.Snapshot, error) {
	plURL := strings.TrimSpace(c.list.PlaylistURL)
	if plURL == "" {
		return catalog.Snapshot{}, errors.New("upstream: empty playlist URL")
	}

	resp, err := c.doGet(ctx, c.apiClient, plURL, "")
	if err != nil {
		return catalog.Snapshot{}, err
	}
	defer resp.Body.Close()

	res, err := parsePlainM3U(resp.Body)
	if err != nil {
		return catalog.Snapshot{}, fmt.Errorf("upstream: parse M3U: %w", c.redactErr(err))
	}

	c.mu.Lock()
	c.playlistEPGURL = res.epgURL
	c.mu.Unlock()

	if res.discardedHLS > 0 {
		c.logger.Info("discarded HLS entries from M3U playlist",
			slog.Int64("list_id", int64(c.list.ID)),
			slog.Int("discarded", res.discardedHLS),
		)
	}
	return res.snap, nil
}

type plainM3UResult struct {
	snap         catalog.Snapshot
	epgURL       string
	discardedHLS int
}

func parsePlainM3U(r io.Reader) (plainM3UResult, error) {
	var res plainM3UResult
	seenCats := make(map[m3uCatKey]bool)
	seenURLs := make(map[string]bool)

	addCategory := func(kind catalog.Kind, group string) string {
		group = strings.TrimSpace(group)
		if group == "" {
			group = uncategorizedGroupName
		}
		key := m3uCatKey{kind: kind, name: group}
		if !seenCats[key] {
			seenCats[key] = true
			res.snap.Categories = append(res.snap.Categories, catalog.SnapCategory{
				Kind:       kind,
				UpstreamID: group,
				Name:       group,
			})
		}
		return group
	}

	br := bufio.NewReaderSize(r, 64*1024)
	var pending *extInf
	firstNonEmpty := true

	for {
		line, err := br.ReadString('\n')
		if err != nil && err != io.EOF {
			return plainM3UResult{}, err
		}

		// Strip any leading UTF-8 BOMs before trimming whitespace.
		line = strings.TrimLeft(line, "\uFEFF")
		trimmed := strings.TrimSpace(line)

		if trimmed != "" {
			if firstNonEmpty && hasExtM3UHeader(trimmed) {
				res.epgURL = parseExtM3UEPGURL(trimmed[len("#EXTM3U"):])
			}
			firstNonEmpty = false

			if strings.HasPrefix(trimmed, "#EXTINF:") {
				inf := parseExtInf(trimmed[len("#EXTINF:"):])
				pending = &inf
			} else if !strings.HasPrefix(trimmed, "#") && pending != nil {
				inf := pending
				pending = nil

				u, parseErr := url.Parse(trimmed)
				if parseErr == nil && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) && u.Host != "" {
					norm := normalizeEntryURL(u)
					kind, ext, isHLS := classifyPlainM3UEntry(u, norm)
					if isHLS {
						res.discardedHLS++
					} else if !seenURLs[norm] {
						seenURLs[norm] = true
						sum := sha1.Sum([]byte(norm))
						upstreamID := hex.EncodeToString(sum[:8])

						name := inf.title
						if name == "" {
							name = inf.tvgName
						}
						catID := addCategory(kind, inf.groupTitle)

						res.snap.Streams = append(res.snap.Streams, catalog.SnapStream{
							Kind:               kind,
							UpstreamID:         upstreamID,
							CategoryUpstreamID: catID,
							Name:               name,
							Logo:               inf.tvgLogo,
							EPGChannelID:       inf.tvgID,
							ContainerExt:       ext,
							SourceURL:          trimmed,
						})
					}
				}
			}
		}

		if err == io.EOF {
			break
		}
	}

	return res, nil
}

func hasExtM3UHeader(line string) bool {
	if len(line) < len("#EXTM3U") || !strings.EqualFold(line[:len("#EXTM3U")], "#EXTM3U") {
		return false
	}
	if len(line) == len("#EXTM3U") {
		return true
	}
	next := line[len("#EXTM3U")]
	return next == ' ' || next == '\t'
}

func parseExtM3UEPGURL(rest string) string {
	var urlTVG, xTVGURL string
	scanM3UAttrs(rest, func(key, val string) {
		switch key {
		case "url-tvg":
			if urlTVG == "" {
				urlTVG = strings.TrimSpace(val)
			}
		case "x-tvg-url":
			if xTVGURL == "" {
				xTVGURL = strings.TrimSpace(val)
			}
		}
	})
	chosen := urlTVG
	if chosen == "" {
		chosen = xTVGURL
	}
	if first, rem, ok := strings.Cut(chosen, ","); ok {
		remTrim := strings.TrimSpace(rem)
		if strings.HasPrefix(remTrim, "http://") || strings.HasPrefix(remTrim, "https://") {
			chosen = strings.TrimSpace(first)
		}
	}
	return chosen
}

func normalizeEntryURL(u *url.URL) string {
	cp := *u
	cp.Scheme = strings.ToLower(cp.Scheme)
	cp.Host = strings.ToLower(cp.Host)
	cp.Fragment = ""
	cp.RawFragment = ""
	return cp.String()
}

func classifyPlainM3UEntry(u *url.URL, normURL string) (kind catalog.Kind, ext string, isHLS bool) {
	_, rawExt := idAndExtFromPath(u.Path)
	ext = strings.ToLower(rawExt)
	if ext == "m3u8" || strings.HasSuffix(strings.ToLower(normURL), ".m3u8") {
		return "", "", true
	}
	lp := strings.ToLower(u.Path)
	if strings.Contains(lp, "/movie/") || strings.Contains(lp, "/series/") {
		return catalog.KindMovie, ext, false
	}
	switch ext {
	case "mp4", "mkv", "avi", "mov", "m4v":
		return catalog.KindMovie, ext, false
	default:
		return catalog.KindLive, "ts", false
	}
}

type extInf struct {
	tvgID      string
	tvgName    string
	tvgLogo    string
	groupTitle string
	title      string
}

type m3uCatKey struct {
	kind catalog.Kind
	name string
}

func parseM3U(r io.Reader, providerHost string) (catalog.Snapshot, error) {
	var snap catalog.Snapshot
	seenCats := make(map[m3uCatKey]bool)

	addCategory := func(kind catalog.Kind, group string) string {
		if group == "" {
			return ""
		}
		key := m3uCatKey{kind: kind, name: group}
		if !seenCats[key] {
			seenCats[key] = true
			snap.Categories = append(snap.Categories, catalog.SnapCategory{
				Kind:       kind,
				UpstreamID: group,
				Name:       group,
			})
		}
		return group
	}

	br := bufio.NewReaderSize(r, 64*1024)
	var pending *extInf

	for {
		line, err := br.ReadString('\n')
		if err != nil && err != io.EOF {
			return catalog.Snapshot{}, err
		}

		trimmed := strings.TrimSpace(line)
		// Strip UTF-8 BOM on the first line if present.
		trimmed = strings.TrimPrefix(trimmed, "\uFEFF")

		if trimmed != "" {
			if strings.HasPrefix(trimmed, "#EXTINF:") {
				inf := parseExtInf(trimmed[len("#EXTINF:"):])
				pending = &inf
			} else if !strings.HasPrefix(trimmed, "#") && pending != nil {
				inf := pending
				pending = nil

				u, parseErr := url.Parse(trimmed)
				if parseErr == nil && u.Hostname() != "" && strings.EqualFold(u.Hostname(), providerHost) {
					kind := kindFromM3UPath(u.Path)
					id, ext := idAndExtFromPath(u.Path)
					if id != "" {
						name := inf.title
						if name == "" {
							name = inf.tvgName
						}
						catID := addCategory(kind, inf.groupTitle)

						switch kind {
						case catalog.KindLive:
							if ext == "" {
								ext = "ts"
							}
							snap.Streams = append(snap.Streams, catalog.SnapStream{
								Kind:               catalog.KindLive,
								UpstreamID:         id,
								CategoryUpstreamID: catID,
								Name:               name,
								Logo:               inf.tvgLogo,
								EPGChannelID:       inf.tvgID,
								ContainerExt:       ext,
							})
						case catalog.KindMovie:
							snap.Streams = append(snap.Streams, catalog.SnapStream{
								Kind:               catalog.KindMovie,
								UpstreamID:         id,
								CategoryUpstreamID: catID,
								Name:               name,
								Logo:               inf.tvgLogo,
								ContainerExt:       ext,
							})
						case catalog.KindSeries:
							snap.Series = append(snap.Series, catalog.SnapSeries{
								UpstreamID:         id,
								CategoryUpstreamID: catID,
								Name:               name,
								Cover:              inf.tvgLogo,
							})
						}
					}
				}
			}
		}

		if err == io.EOF {
			break
		}
	}

	return snap, nil
}

func kindFromM3UPath(p string) catalog.Kind {
	switch {
	case strings.HasPrefix(p, "/movie/"):
		return catalog.KindMovie
	case strings.HasPrefix(p, "/series/"):
		return catalog.KindSeries
	default:
		return catalog.KindLive
	}
}

func idAndExtFromPath(p string) (string, string) {
	base := path.Base(p)
	if base == "" || base == "." || base == "/" {
		return "", ""
	}
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		return base[:dot], base[dot+1:]
	}
	return base, ""
}

// parseExtInf parses the part of an #EXTINF line after "#EXTINF:".
// It handles commas inside quoted attribute values (e.g. group-title="Film, Serie").
func parseExtInf(rest string) extInf {
	var inf extInf

	commaIdx := -1
	inQuotes := false
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '"':
			inQuotes = !inQuotes
		case ',':
			if !inQuotes {
				commaIdx = i
			}
		}
		if commaIdx >= 0 {
			break
		}
	}

	attrPart := rest
	if commaIdx >= 0 {
		attrPart = rest[:commaIdx]
		inf.title = strings.TrimSpace(rest[commaIdx+1:])
	}

	scanM3UAttrs(attrPart, func(key, val string) {
		switch key {
		case "tvg-id":
			inf.tvgID = val
		case "tvg-name":
			inf.tvgName = val
		case "tvg-logo":
			inf.tvgLogo = val
		case "group-title":
			inf.groupTitle = val
		}
	})

	return inf
}

func scanM3UAttrs(attrPart string, fn func(key, val string)) {
	i := 0
	for i < len(attrPart) {
		for i < len(attrPart) && (attrPart[i] == ' ' || attrPart[i] == '\t') {
			i++
		}
		if i >= len(attrPart) {
			break
		}

		keyStart := i
		for i < len(attrPart) && attrPart[i] != '=' && attrPart[i] != ' ' && attrPart[i] != '\t' {
			i++
		}
		if i >= len(attrPart) || attrPart[i] != '=' {
			continue
		}
		key := strings.ToLower(attrPart[keyStart:i])
		i++ // skip '='

		var val string
		if i < len(attrPart) && attrPart[i] == '"' {
			i++ // skip opening '"'
			valStart := i
			for i < len(attrPart) && attrPart[i] != '"' {
				i++
			}
			val = attrPart[valStart:i]
			if i < len(attrPart) && attrPart[i] == '"' {
				i++ // skip closing '"'
			}
		} else {
			valStart := i
			for i < len(attrPart) && attrPart[i] != ' ' && attrPart[i] != '\t' {
				i++
			}
			val = attrPart[valStart:i]
		}
		fn(key, val)
	}
}
