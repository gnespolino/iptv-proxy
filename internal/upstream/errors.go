package upstream

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/redact"
)

const statusRateLimited = 461

var (
	// ErrAuth indicates invalid credentials or a disabled/expired upstream account.
	ErrAuth = errors.New("upstream: authentication failed")
	// ErrRateLimited indicates the upstream provider rate-limited the request (HTTP 429 or 461).
	ErrRateLimited = errors.New("upstream: rate limited")
	// ErrNotSupported indicates an operation not supported by the list kind (e.g. player_api on plain M3U).
	ErrNotSupported = errors.New("upstream: operation not supported")
)

// StatusError reports an unexpected non-2xx HTTP status from the upstream provider.
// URL is always redacted.
type StatusError struct {
	Code int
	URL  string
}

func (e *StatusError) Error() string {
	if e.URL != "" {
		return fmt.Sprintf("upstream: HTTP %d for %s", e.Code, e.URL)
	}
	return fmt.Sprintf("upstream: HTTP %d", e.Code)
}

// RateLimitError reports an HTTP 429 or 461 response, carrying RetryAfter when
// the server sent a Retry-After header. It unwraps to ErrRateLimited.
type RateLimitError struct {
	Code       int
	RetryAfter time.Duration
	URL        string
}

func (e *RateLimitError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (HTTP %d", ErrRateLimited.Error(), e.Code)
	if e.RetryAfter > 0 {
		fmt.Fprintf(&b, ", retry after %s", e.RetryAfter)
	}
	b.WriteByte(')')
	if e.URL != "" {
		b.WriteString(" for ")
		b.WriteString(e.URL)
	}
	return b.String()
}

func (e *RateLimitError) Unwrap() error {
	return ErrRateLimited
}

func parseRetryAfter(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil {
		if secs > 0 {
			return time.Duration(secs) * time.Second
		}
		return 0
	}
	if t, err := http.ParseTime(val); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

func (c *Client) redactErr(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) && err == ue {
		return &url.Error{
			Op:  ue.Op,
			URL: c.redactText(redact.URL(ue.URL)),
			Err: c.redactErr(ue.Err),
		}
	}
	raw := err.Error()
	clean := c.redactText(redact.String(raw))
	if clean == raw {
		return err
	}
	return &redactedError{msg: clean, cause: err}
}

func (c *Client) redactText(s string) string {
	if c.list.Password != "" {
		s = strings.ReplaceAll(s, c.list.Password, "***")
		if esc := url.QueryEscape(c.list.Password); esc != c.list.Password {
			s = strings.ReplaceAll(s, esc, "***")
		}
		if esc := url.PathEscape(c.list.Password); esc != c.list.Password {
			s = strings.ReplaceAll(s, esc, "***")
		}
	}
	return s
}

func (c *Client) statusError(resp *http.Response, fallbackURL string) error {
	rawURL := fallbackURL
	if resp.Request != nil && resp.Request.URL != nil {
		rawURL = resp.Request.URL.String()
	}
	safeURL := c.redactText(redact.URL(rawURL))

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: %w", ErrAuth, &StatusError{Code: resp.StatusCode, URL: safeURL})
	case http.StatusTooManyRequests, statusRateLimited:
		return &RateLimitError{
			Code:       resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			URL:        safeURL,
		}
	default:
		return &StatusError{Code: resp.StatusCode, URL: safeURL}
	}
}
