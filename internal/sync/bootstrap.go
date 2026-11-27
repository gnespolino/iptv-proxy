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
			baseURL, user, pass, err := parseBootstrapListURL(listURL)
			if err != nil {
				return err
			}
			if _, err := st.CreateList(ctx, catalog.List{
				Name:     "A",
				BaseURL:  baseURL,
				Username: user,
				Password: pass,
				Enabled:  true,
			}); err != nil {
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

// parseBootstrapListURL extracts baseURL, username and password from an Xtream
// get.php URL (e.g. http://h/get.php?username=u&password=p&...) or a shorthand
// credential path URL (http://host/user/pass). Returned errors never include
// credentials.
func parseBootstrapListURL(raw string) (baseURL, user, pass string, err error) {
	u, parseErr := url.Parse(raw)
	if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", "", "", fmt.Errorf("catalogsync: bootstrap list URL %q is not a valid http(s) URL", redact.URL(raw))
	}

	q := u.Query()
	if q.Has("username") || q.Has("password") {
		user = q.Get("username")
		pass = q.Get("password")
		p := strings.TrimSuffix(u.Path, "/get.php")
		p = strings.TrimSuffix(p, "/player_api.php")
		p = strings.TrimRight(p, "/")
		baseURL = u.Scheme + "://" + u.Host + p
	} else {
		trimmed := strings.Trim(u.Path, "/")
		segs := strings.Split(trimmed, "/")
		if len(segs) == 2 && segs[0] != "" && segs[1] != "" {
			user = segs[0]
			pass = segs[1]
			baseURL = u.Scheme + "://" + u.Host
		} else if u.User != nil {
			user = u.User.Username()
			pass, _ = u.User.Password()
			p := strings.TrimRight(u.Path, "/")
			baseURL = u.Scheme + "://" + u.Host + p
		}
	}

	if user == "" || pass == "" {
		return "", "", "", fmt.Errorf("catalogsync: bootstrap list URL %q missing username or password", redact.URL(raw))
	}
	return baseURL, user, pass, nil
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
