package catalogsync

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/redact"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

type profileSpec struct {
	name string
	user string
	pass string
}

// Bootstrap creates the initial list and client profiles from config when the
// corresponding tables in st are empty. It is idempotent.
func Bootstrap(ctx context.Context, st *store.Store, listURL, profilesSpec string) error {
	if st == nil {
		return errors.New("catalogsync: bootstrap: nil store")
	}

	listURL = strings.TrimSpace(listURL)
	if listURL != "" {
		lists, err := st.Lists(ctx)
		if err != nil {
			return fmt.Errorf("catalogsync: bootstrap lists: %w", err)
		}
		if len(lists) == 0 {
			l, err := parseBootstrapList(listURL)
			if err != nil {
				return err
			}
			if _, err := st.CreateList(ctx, l); err != nil {
				return fmt.Errorf("catalogsync: bootstrap create list: %w", err)
			}
		}
	}

	profilesSpec = strings.TrimSpace(profilesSpec)
	if profilesSpec != "" {
		specs, err := parseBootstrapProfiles(profilesSpec)
		if err != nil {
			return err
		}
		profiles, err := st.Profiles(ctx)
		if err != nil {
			return fmt.Errorf("catalogsync: bootstrap profiles: %w", err)
		}
		if len(profiles) == 0 {
			lists, err := st.Lists(ctx)
			if err != nil {
				return fmt.Errorf("catalogsync: bootstrap lists for profiles: %w", err)
			}
			listIDs := make([]catalog.ListID, len(lists))
			for i, l := range lists {
				listIDs[i] = l.ID
			}
			for _, sp := range specs {
				if _, err := st.CreateProfile(ctx, catalog.Profile{
					Name:     sp.name,
					Username: sp.user,
					Password: sp.pass,
					ListIDs:  listIDs,
					Enabled:  true,
				}); err != nil {
					return fmt.Errorf("catalogsync: bootstrap create profile %q: %w", sp.name, err)
				}
			}
		}
	}

	return nil
}

// parseBootstrapList builds an Xtream list from a get.php/player_api.php URL or
// a shorthand http://host/user/pass URL; any other valid http(s) URL (such as
// one ending in .m3u/.m3u8 or lacking username/password) creates a plain M3U list.
// Returned errors never include credentials.
func parseBootstrapList(raw string) (catalog.List, error) {
	u, parseErr := url.Parse(raw)
	if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return catalog.List{}, fmt.Errorf("catalogsync: bootstrap list URL %q is not a valid http(s) URL", redact.URL(raw))
	}

	lp := strings.ToLower(u.Path)
	if strings.HasSuffix(lp, ".m3u") || strings.HasSuffix(lp, ".m3u8") {
		return catalog.List{
			Name:        "A",
			Kind:        catalog.ListM3U,
			PlaylistURL: raw,
			MaxConns:    1,
			Enabled:     true,
		}, nil
	}

	q := u.Query()
	isXtreamEndpoint := strings.HasSuffix(lp, "/get.php") || strings.HasSuffix(lp, "/player_api.php")
	if isXtreamEndpoint || q.Has("username") || q.Has("password") {
		user := q.Get("username")
		pass := q.Get("password")
		if user == "" || pass == "" {
			return catalog.List{}, fmt.Errorf("catalogsync: bootstrap list URL %q missing username or password", redact.URL(raw))
		}
		p := u.Path
		if strings.HasSuffix(lp, "/get.php") {
			p = p[:len(p)-len("/get.php")]
		} else if strings.HasSuffix(lp, "/player_api.php") {
			p = p[:len(p)-len("/player_api.php")]
		}
		p = strings.TrimRight(p, "/")
		return catalog.List{
			Name:     "A",
			Kind:     catalog.ListXtream,
			BaseURL:  u.Scheme + "://" + u.Host + p,
			Username: user,
			Password: pass,
			Enabled:  true,
		}, nil
	}

	if u.RawQuery == "" && !u.ForceQuery {
		trimmed := strings.Trim(u.Path, "/")
		segs := strings.Split(trimmed, "/")
		if len(segs) == 2 && segs[0] != "" && segs[1] != "" && u.User == nil {
			return catalog.List{
				Name:     "A",
				Kind:     catalog.ListXtream,
				BaseURL:  u.Scheme + "://" + u.Host,
				Username: segs[0],
				Password: segs[1],
				Enabled:  true,
			}, nil
		}
		if u.User != nil && trimmed == "" {
			user := u.User.Username()
			pass, _ := u.User.Password()
			if user == "" || pass == "" {
				return catalog.List{}, fmt.Errorf("catalogsync: bootstrap list URL %q missing username or password", redact.URL(raw))
			}
			return catalog.List{
				Name:     "A",
				Kind:     catalog.ListXtream,
				BaseURL:  u.Scheme + "://" + u.Host,
				Username: user,
				Password: pass,
				Enabled:  true,
			}, nil
		}
	}

	return catalog.List{
		Name:        "A",
		Kind:        catalog.ListM3U,
		PlaylistURL: raw,
		MaxConns:    1,
		Enabled:     true,
	}, nil
}

// parseBootstrapProfiles parses comma-separated "name:username:password"
// entries. Errors never echo passwords or raw entries.
func parseBootstrapProfiles(spec string) ([]profileSpec, error) {
	entries := strings.Split(spec, ",")
	out := make([]profileSpec, 0, len(entries))
	seenUsers := make(map[string]bool, len(entries))

	for i, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return nil, fmt.Errorf("catalogsync: bootstrap profiles: entry %d is empty", i+1)
		}
		parts := strings.SplitN(entry, ":", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("catalogsync: bootstrap profiles: entry %d must have format name:username:password", i+1)
		}
		name := strings.TrimSpace(parts[0])
		user := strings.TrimSpace(parts[1])
		pass := parts[2]
		if name == "" || user == "" || strings.TrimSpace(pass) == "" {
			return nil, fmt.Errorf("catalogsync: bootstrap profiles: entry %d has empty name, username, or password", i+1)
		}
		if seenUsers[user] {
			return nil, fmt.Errorf("catalogsync: bootstrap profiles: entry %d has duplicate username %q", i+1, user)
		}
		seenUsers[user] = true
		out = append(out, profileSpec{
			name: name,
			user: user,
			pass: pass,
		})
	}
	return out, nil
}
