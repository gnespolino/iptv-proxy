// Package redact masks credentials in URLs and log/error strings.
package redact

import (
	"net/url"
	"regexp"
	"strings"
)

const mask = "***"

var httpURLRe = regexp.MustCompile(`https?://[^\s"'<>]+`)

// URL masks userinfo, username/password query parameters, and Xtream credential
// path segments matching /<user>/<pass>/<id> and /live|movie|series/<user>/<pass>/<id>.
func URL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		// Never return an unparsable URL as-is: it may still carry credentials.
		return fallback(raw)
	}
	if u.Scheme != "" && !strings.Contains(raw, "://") {
		return raw
	}

	var b strings.Builder
	if u.Scheme != "" {
		b.WriteString(u.Scheme)
		b.WriteString("://")
	}
	if u.User != nil {
		b.WriteString(mask)
		if _, hasPass := u.User.Password(); hasPass {
			b.WriteByte(':')
			b.WriteString(mask)
		}
		b.WriteByte('@')
	}
	b.WriteString(u.Host)
	b.WriteString(redactPath(u.EscapedPath()))

	if u.ForceQuery || u.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(redactQuery(u.RawQuery))
	}
	if frag := u.EscapedFragment(); frag != "" {
		b.WriteByte('#')
		b.WriteString(frag)
	}
	return b.String()
}

// String applies URL redaction to every http(s) URL found in s.
func String(s string) string {
	return httpURLRe.ReplaceAllStringFunc(s, func(match string) string {
		trimmed := strings.TrimRight(match, ".,;:!?)]}")
		suffix := match[len(trimmed):]
		return URL(trimmed) + suffix
	})
}

func redactPath(p string) string {
	if !strings.HasPrefix(p, "/") {
		return p
	}
	trimmed := strings.TrimPrefix(p, "/")
	if trimmed == "" {
		return p
	}
	segs := strings.Split(trimmed, "/")
	switch {
	case len(segs) == 4 && isStreamPrefix(segs[0]) && segs[1] != "" && segs[2] != "" && segs[3] != "":
		segs[1] = mask
		segs[2] = mask
		return "/" + strings.Join(segs, "/")
	case len(segs) == 3 && segs[0] != "" && segs[1] != "" && segs[2] != "":
		segs[0] = mask
		segs[1] = mask
		return "/" + strings.Join(segs, "/")
	default:
		return p
	}
}

var fallbackQueryRe = regexp.MustCompile(`(?i)((?:^|[?&])(?:username|password)=)[^&#\s]*`)

// fallback masks what it can in a string that url.Parse rejected: everything
// between the scheme and the host (userinfo), credential query parameters, and
// every path segment, keeping only the scheme, host and last path segment.
func fallback(raw string) string {
	s := fallbackQueryRe.ReplaceAllString(raw, "${1}"+mask)
	scheme, rest, ok := strings.Cut(s, "://")
	if !ok {
		return mask
	}
	if at := strings.LastIndex(strings.SplitN(rest, "/", 2)[0], "@"); at >= 0 {
		rest = mask + "@" + rest[at+1:]
	}
	host, path, hasPath := strings.Cut(rest, "/")
	if !hasPath {
		return scheme + "://" + host
	}
	pathOnly, query, hasQuery := strings.Cut(path, "?")
	segs := strings.Split(pathOnly, "/")
	for i := 0; i < len(segs)-1; i++ {
		segs[i] = mask
	}
	out := scheme + "://" + host + "/" + strings.Join(segs, "/")
	if hasQuery {
		out += "?" + query
	}
	return out
}

func isStreamPrefix(seg string) bool {
	return strings.EqualFold(seg, "live") ||
		strings.EqualFold(seg, "movie") ||
		strings.EqualFold(seg, "series")
}

func redactQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	parts := strings.Split(rawQuery, "&")
	for i, part := range parts {
		k, _, hasEq := strings.Cut(part, "=")
		if !hasEq {
			continue
		}
		key, err := url.QueryUnescape(k)
		if err != nil {
			key = k
		}
		if strings.EqualFold(key, "username") || strings.EqualFold(key, "password") {
			parts[i] = k + "=" + mask
		}
	}
	return strings.Join(parts, "&")
}
