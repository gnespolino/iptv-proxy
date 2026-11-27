package upstream

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
)

// SnapshotFromM3U fetches get.php (m3u_plus) and builds a catalog.Snapshot from
// the playlist. Entries whose host differs from the provider base URL (such as
// external separator lines) are discarded.
func (c *Client) SnapshotFromM3U(ctx context.Context) (catalog.Snapshot, error) {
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

	// Scan key="value" attributes in attrPart.
	i := 0
	for i < len(attrPart) {
		// Skip whitespace and leading duration token.
		for i < len(attrPart) && (attrPart[i] == ' ' || attrPart[i] == '\t') {
			i++
		}
		if i >= len(attrPart) {
			break
		}

		// Read key up to '=' or whitespace.
		keyStart := i
		for i < len(attrPart) && attrPart[i] != '=' && attrPart[i] != ' ' && attrPart[i] != '\t' {
			i++
		}
		if i >= len(attrPart) || attrPart[i] != '=' {
			// Token without '=' (e.g. duration "-1"), skip it.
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
	}

	return inf
}
