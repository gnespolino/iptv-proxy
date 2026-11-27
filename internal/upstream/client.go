package upstream

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/redact"
)

const (
	defaultUserAgent = "IPTVExtreme"
	connectTimeout   = 10 * time.Second
	maxRedirects     = 5
)

// AccountInfo holds parsed account metadata returned by player_api.php.
type AccountInfo struct {
	Status         string
	ExpiresAt      time.Time
	MaxConnections int
	ActiveConns    int
	IsTrial        bool
	OutputFormats  []string
	ServerTimezone string
	Raw            json.RawMessage // original user_info JSON object
}

// Options configures a Client.
type Options struct {
	HTTPClient *http.Client // nil = default client with 10s connect/header timeout and no body timeout
	UserAgent  string       // "" = "IPTVExtreme"
	Logger     *slog.Logger // nil = slog.Default()
}

// StreamResponse holds an opened upstream media stream and its response metadata.
type StreamResponse struct {
	Body          io.ReadCloser
	StatusCode    int // 200 or 206
	ContentType   string
	ContentLength int64 // -1 if unknown
	ContentRange  string
	AcceptRanges  bool
	FinalURL      string // already redacted, for logs/diagnostics only
}

// Client talks to a single Xtream Codes or plain M3U upstream provider list.
type Client struct {
	list         catalog.List
	baseURL      string
	userAgent    string
	logger       *slog.Logger
	apiClient    *http.Client
	streamClient *http.Client

	mu             sync.Mutex
	playlistEPGURL string
}

// New constructs a Client for list l.
func New(l catalog.List, opt Options) *Client {
	ua := opt.UserAgent
	if ua == "" {
		ua = defaultUserAgent
	}
	lg := opt.Logger
	if lg == nil {
		lg = slog.Default()
	}

	baseClient := opt.HTTPClient
	if baseClient == nil {
		baseClient = defaultHTTPClient()
	}

	origCheckRedirect := baseClient.CheckRedirect
	streamClient := *baseClient
	streamClient.Timeout = 0
	streamClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return fmt.Errorf("upstream: stopped after %d redirects", maxRedirects)
		}
		if len(via) > 0 {
			if ua := via[0].Header.Get("User-Agent"); ua != "" && req.Header.Get("User-Agent") == "" {
				req.Header.Set("User-Agent", ua)
			}
			if rng := via[0].Header.Get("Range"); rng != "" && req.Header.Get("Range") == "" {
				req.Header.Set("Range", rng)
			}
		}
		if origCheckRedirect != nil {
			return origCheckRedirect(req, via)
		}
		return nil
	}

	return &Client{
		list:         l,
		baseURL:      strings.TrimRight(l.BaseURL, "/"),
		userAgent:    ua,
		logger:       lg,
		apiClient:    baseClient,
		streamClient: &streamClient,
	}
}

func (c *Client) isM3U() bool {
	return c.list.Kind == catalog.ListM3U
}

// PlaylistEPGURL returns the url-tvg (or x-tvg-url) attribute found in the #EXTM3U
// header during the last Snapshot call on an M3U list.
func (c *Client) PlaylistEPGURL() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.playlistEPGURL
}

func defaultHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   connectTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   connectTimeout,
		ResponseHeaderTimeout: connectTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   0,
	}
}

func (c *Client) playerAPIURL(action string, extra url.Values) string {
	q := url.Values{}
	q.Set("username", c.list.Username)
	q.Set("password", c.list.Password)
	if action != "" {
		q.Set("action", action)
	}
	for k, vals := range extra {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	return c.baseURL + "/player_api.php?" + q.Encode()
}

func (c *Client) doGet(ctx context.Context, client *http.Client, rawURL, rangeHeader string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, c.redactErr(err)
	}
	req.Header.Set("User-Agent", c.userAgent)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, c.redactErr(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		statusErr := c.statusError(resp, rawURL)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, statusErr
	}
	return resp, nil
}

// AccountInfo queries player_api.php without an action and parses user/server info.
// For plain M3U lists, it makes no network call and reports Status "Active" and MaxConnections = max(l.MaxConns, 1).
func (c *Client) AccountInfo(ctx context.Context) (AccountInfo, error) {
	if c.isM3U() {
		if err := ctx.Err(); err != nil {
			return AccountInfo{}, err
		}
		return AccountInfo{
			Status:         "Active",
			MaxConnections: max(c.list.MaxConns, 1),
		}, nil
	}
	resp, err := c.doGet(ctx, c.apiClient, c.playerAPIURL("", nil), "")
	if err != nil {
		return AccountInfo{}, err
	}
	defer resp.Body.Close()

	var env struct {
		UserInfo   json.RawMessage `json:"user_info"`
		ServerInfo struct {
			Timezone flexString `json:"timezone"`
		} `json:"server_info"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return AccountInfo{}, fmt.Errorf("upstream: decode account info: %w", c.redactErr(err))
	}

	rawUser := bytes.TrimSpace(env.UserInfo)
	if len(rawUser) == 0 || bytes.Equal(rawUser, []byte("null")) {
		return AccountInfo{}, ErrAuth
	}

	var ui struct {
		Auth                 flexBool     `json:"auth"`
		Status               flexString   `json:"status"`
		ExpDate              flexInt64    `json:"exp_date"`
		MaxConnections       flexInt      `json:"max_connections"`
		ActiveCons           flexInt      `json:"active_cons"`
		IsTrial              flexBool     `json:"is_trial"`
		AllowedOutputFormats []flexString `json:"allowed_output_formats"`
	}
	if err := json.Unmarshal(rawUser, &ui); err != nil {
		return AccountInfo{}, fmt.Errorf("upstream: decode user_info: %w", c.redactErr(err))
	}
	if !ui.Auth {
		return AccountInfo{}, ErrAuth
	}

	var formats []string
	if len(ui.AllowedOutputFormats) > 0 {
		formats = make([]string, 0, len(ui.AllowedOutputFormats))
		for _, f := range ui.AllowedOutputFormats {
			if s := string(f); s != "" {
				formats = append(formats, s)
			}
		}
	}

	return AccountInfo{
		Status:         string(ui.Status),
		ExpiresAt:      parseEpoch(ui.ExpDate),
		MaxConnections: int(ui.MaxConnections),
		ActiveConns:    int(ui.ActiveCons),
		IsTrial:        bool(ui.IsTrial),
		OutputFormats:  formats,
		ServerTimezone: string(env.ServerInfo.Timezone),
		Raw:            rawUser,
	}, nil
}

// Snapshot fetches all categories, live streams, VOD streams and series from the
// Xtream API in 6 sequential calls (or streams PlaylistURL for plain M3U lists).
func (c *Client) Snapshot(ctx context.Context) (catalog.Snapshot, error) {
	if c.isM3U() {
		return c.snapshotPlainM3U(ctx)
	}
	var snap catalog.Snapshot

	liveCats, err := c.fetchCategories(ctx, "get_live_categories", catalog.KindLive)
	if err != nil {
		return catalog.Snapshot{}, err
	}
	snap.Categories = append(snap.Categories, liveCats...)

	liveStreams, err := c.fetchLiveStreams(ctx)
	if err != nil {
		return catalog.Snapshot{}, err
	}
	snap.Streams = append(snap.Streams, liveStreams...)

	vodCats, err := c.fetchCategories(ctx, "get_vod_categories", catalog.KindMovie)
	if err != nil {
		return catalog.Snapshot{}, err
	}
	snap.Categories = append(snap.Categories, vodCats...)

	vodStreams, err := c.fetchVODStreams(ctx)
	if err != nil {
		return catalog.Snapshot{}, err
	}
	snap.Streams = append(snap.Streams, vodStreams...)

	seriesCats, err := c.fetchCategories(ctx, "get_series_categories", catalog.KindSeries)
	if err != nil {
		return catalog.Snapshot{}, err
	}
	snap.Categories = append(snap.Categories, seriesCats...)

	series, err := c.fetchSeries(ctx)
	if err != nil {
		return catalog.Snapshot{}, err
	}
	snap.Series = series

	return snap, nil
}

func (c *Client) fetchCategories(ctx context.Context, action string, kind catalog.Kind) ([]catalog.SnapCategory, error) {
	resp, err := c.doGet(ctx, c.apiClient, c.playerAPIURL(action, nil), "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out []catalog.SnapCategory
	err = decodeJSONArray(resp.Body, func(raw json.RawMessage) error {
		var item struct {
			CategoryID   flexString `json:"category_id"`
			CategoryName flexString `json:"category_name"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return err
		}
		out = append(out, catalog.SnapCategory{
			Kind:       kind,
			UpstreamID: string(item.CategoryID),
			Name:       string(item.CategoryName),
		})
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrAuth) {
			return nil, ErrAuth
		}
		return nil, fmt.Errorf("upstream: %s: %w", action, c.redactErr(err))
	}
	return out, nil
}

func (c *Client) fetchLiveStreams(ctx context.Context) ([]catalog.SnapStream, error) {
	resp, err := c.doGet(ctx, c.apiClient, c.playerAPIURL("get_live_streams", nil), "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out []catalog.SnapStream
	err = decodeJSONArray(resp.Body, func(raw json.RawMessage) error {
		var item struct {
			StreamID     flexString `json:"stream_id"`
			CategoryID   flexString `json:"category_id"`
			Name         flexString `json:"name"`
			StreamIcon   flexString `json:"stream_icon"`
			EPGChannelID flexString `json:"epg_channel_id"`
			Added        flexInt64  `json:"added"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return err
		}
		out = append(out, catalog.SnapStream{
			Kind:               catalog.KindLive,
			UpstreamID:         string(item.StreamID),
			CategoryUpstreamID: string(item.CategoryID),
			Name:               string(item.Name),
			Logo:               string(item.StreamIcon),
			EPGChannelID:       string(item.EPGChannelID),
			ContainerExt:       "ts",
			AddedAt:            parseEpoch(item.Added),
			Extra:              raw,
		})
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrAuth) {
			return nil, ErrAuth
		}
		return nil, fmt.Errorf("upstream: get_live_streams: %w", c.redactErr(err))
	}
	return out, nil
}

func (c *Client) fetchVODStreams(ctx context.Context) ([]catalog.SnapStream, error) {
	resp, err := c.doGet(ctx, c.apiClient, c.playerAPIURL("get_vod_streams", nil), "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out []catalog.SnapStream
	err = decodeJSONArray(resp.Body, func(raw json.RawMessage) error {
		var item struct {
			StreamID           flexString `json:"stream_id"`
			CategoryID         flexString `json:"category_id"`
			Name               flexString `json:"name"`
			StreamIcon         flexString `json:"stream_icon"`
			ContainerExtension flexString `json:"container_extension"`
			Added              flexInt64  `json:"added"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return err
		}
		out = append(out, catalog.SnapStream{
			Kind:               catalog.KindMovie,
			UpstreamID:         string(item.StreamID),
			CategoryUpstreamID: string(item.CategoryID),
			Name:               string(item.Name),
			Logo:               string(item.StreamIcon),
			ContainerExt:       string(item.ContainerExtension),
			AddedAt:            parseEpoch(item.Added),
			Extra:              raw,
		})
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrAuth) {
			return nil, ErrAuth
		}
		return nil, fmt.Errorf("upstream: get_vod_streams: %w", c.redactErr(err))
	}
	return out, nil
}

func (c *Client) fetchSeries(ctx context.Context) ([]catalog.SnapSeries, error) {
	resp, err := c.doGet(ctx, c.apiClient, c.playerAPIURL("get_series", nil), "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out []catalog.SnapSeries
	err = decodeJSONArray(resp.Body, func(raw json.RawMessage) error {
		var item struct {
			SeriesID   flexString `json:"series_id"`
			CategoryID flexString `json:"category_id"`
			Name       flexString `json:"name"`
			Cover      flexString `json:"cover"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return err
		}
		out = append(out, catalog.SnapSeries{
			UpstreamID:         string(item.SeriesID),
			CategoryUpstreamID: string(item.CategoryID),
			Name:               string(item.Name),
			Cover:              string(item.Cover),
			Extra:              raw,
		})
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrAuth) {
			return nil, ErrAuth
		}
		return nil, fmt.Errorf("upstream: get_series: %w", c.redactErr(err))
	}
	return out, nil
}

// SeriesInfo fetches get_series_info and returns the parsed episodes along with
// the full raw upstream JSON payload (info + seasons + episodes).
func (c *Client) SeriesInfo(ctx context.Context, upstreamSeriesID string) ([]catalog.SnapEpisode, json.RawMessage, error) {
	if c.isM3U() {
		return nil, nil, ErrNotSupported
	}
	q := url.Values{}
	q.Set("series_id", upstreamSeriesID)

	raw, err := c.fetchRawJSON(ctx, "get_series_info", q)
	if err != nil {
		return nil, nil, err
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, raw, nil
	}

	var env struct {
		Episodes json.RawMessage `json:"episodes"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, nil, fmt.Errorf("upstream: decode get_series_info: %w", c.redactErr(err))
	}

	epRaw := bytes.TrimSpace(env.Episodes)
	if len(epRaw) == 0 || epRaw[0] != '{' {
		return nil, raw, nil
	}

	var bySeason map[string][]json.RawMessage
	if err := json.Unmarshal(epRaw, &bySeason); err != nil {
		return nil, nil, fmt.Errorf("upstream: decode series episodes: %w", c.redactErr(err))
	}

	var episodes []catalog.SnapEpisode
	for seasonKey, list := range bySeason {
		fallbackSeason, _ := strconv.Atoi(seasonKey)
		for _, itemRaw := range list {
			var item struct {
				ID                 flexString `json:"id"`
				EpisodeNum         flexInt    `json:"episode_num"`
				Title              flexString `json:"title"`
				ContainerExtension flexString `json:"container_extension"`
				Season             flexInt    `json:"season"`
			}
			if err := json.Unmarshal(itemRaw, &item); err != nil {
				return nil, nil, fmt.Errorf("upstream: decode series episode: %w", c.redactErr(err))
			}
			season := int(item.Season)
			if season == 0 {
				season = fallbackSeason
			}
			episodes = append(episodes, catalog.SnapEpisode{
				UpstreamID:   string(item.ID),
				Season:       season,
				Number:       int(item.EpisodeNum),
				Title:        string(item.Title),
				ContainerExt: string(item.ContainerExtension),
				Extra:        itemRaw,
			})
		}
	}

	slices.SortFunc(episodes, func(a, b catalog.SnapEpisode) int {
		if n := cmp.Compare(a.Season, b.Season); n != 0 {
			return n
		}
		if n := cmp.Compare(a.Number, b.Number); n != 0 {
			return n
		}
		return cmp.Compare(a.UpstreamID, b.UpstreamID)
	})

	return episodes, raw, nil
}

// VODInfo fetches the raw JSON response of get_vod_info.
func (c *Client) VODInfo(ctx context.Context, upstreamVODID string) (json.RawMessage, error) {
	if c.isM3U() {
		return nil, ErrNotSupported
	}
	q := url.Values{}
	q.Set("vod_id", upstreamVODID)
	return c.fetchRawJSON(ctx, "get_vod_info", q)
}

// ShortEPG fetches the raw JSON response of get_short_epg.
func (c *Client) ShortEPG(ctx context.Context, upstreamStreamID string, limit int) (json.RawMessage, error) {
	if c.isM3U() {
		return nil, ErrNotSupported
	}
	q := url.Values{}
	q.Set("stream_id", upstreamStreamID)
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return c.fetchRawJSON(ctx, "get_short_epg", q)
}

func (c *Client) fetchRawJSON(ctx context.Context, action string, extra url.Values) (json.RawMessage, error) {
	resp, err := c.doGet(ctx, c.apiClient, c.playerAPIURL(action, extra), "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("upstream: read %s: %w", action, c.redactErr(err))
	}
	if !json.Valid(body) {
		return nil, fmt.Errorf("upstream: %s: invalid JSON response", action)
	}
	if isAuthFailureJSON(body) {
		return nil, ErrAuth
	}
	return json.RawMessage(body), nil
}

// XMLTV opens the xmltv.php response stream (or EPGURL for plain M3U lists).
// The caller must close the returned ReadCloser.
func (c *Client) XMLTV(ctx context.Context) (io.ReadCloser, error) {
	if c.isM3U() {
		epgURL := strings.TrimSpace(c.list.EPGURL)
		if epgURL == "" {
			return nil, ErrNotSupported
		}
		resp, err := c.doGet(ctx, c.apiClient, epgURL, "")
		if err != nil {
			return nil, err
		}
		return wrapXMLTVBody(resp, epgURL)
	}

	q := url.Values{}
	q.Set("username", c.list.Username)
	q.Set("password", c.list.Password)
	rawURL := c.baseURL + "/xmltv.php?" + q.Encode()

	resp, err := c.doGet(ctx, c.apiClient, rawURL, "")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

type gzipReadCloser struct {
	gz   *gzip.Reader
	body io.Closer
}

func (g *gzipReadCloser) Read(p []byte) (int, error) { return g.gz.Read(p) }

func (g *gzipReadCloser) Close() error {
	return errors.Join(g.gz.Close(), g.body.Close())
}

type readerCloser struct {
	io.Reader
	io.Closer
}

func wrapXMLTVBody(resp *http.Response, reqURL string) (io.ReadCloser, error) {
	headerGzip := strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip")
	gzPath := hasGZExt(reqURL)
	if !gzPath && resp.Request != nil && resp.Request.URL != nil {
		gzPath = hasGZExt(resp.Request.URL.String())
	}
	if !headerGzip && !gzPath {
		return resp.Body, nil
	}

	br := bufio.NewReaderSize(resp.Body, 32*1024)
	if resp.Uncompressed && !headerGzip {
		// Standard http.Transport already uncompressed Content-Encoding: gzip;
		// only gunzip again if the payload still starts with gzip magic bytes.
		magic, err := br.Peek(2)
		if err != nil || magic[0] != 0x1f || magic[1] != 0x8b {
			return readerCloser{Reader: br, Closer: resp.Body}, nil
		}
	}
	gz, err := gzip.NewReader(br)
	if err != nil {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("upstream: gunzip xmltv: %w", err)
	}
	return &gzipReadCloser{gz: gz, body: resp.Body}, nil
}

func hasGZExt(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return strings.HasSuffix(strings.ToLower(raw), ".gz")
	}
	return strings.HasSuffix(strings.ToLower(u.Path), ".gz")
}

// OpenStream opens a live channel (kind=live, ext="ts"), movie (kind=movie) or
// series episode (kind=series, upstreamID=episode id). rangeHeader "" sends no Range header.
func (c *Client) OpenStream(ctx context.Context, kind catalog.Kind, upstreamID, ext, rangeHeader string) (StreamResponse, error) {
	streamURL, err := c.streamURL(kind, upstreamID, ext)
	if err != nil {
		return StreamResponse{}, err
	}
	return c.OpenURL(ctx, streamURL, rangeHeader)
}

// OpenURL opens a direct media URL following up to 5 redirects, applying timeouts
// only to connection/headers, returning typed HTTP status errors and redacting URLs.
func (c *Client) OpenURL(ctx context.Context, rawURL, rangeHeader string) (StreamResponse, error) {
	if strings.TrimSpace(rawURL) == "" {
		return StreamResponse{}, errors.New("upstream: empty stream URL")
	}
	resp, err := c.doGet(ctx, c.streamClient, rawURL, rangeHeader)
	if err != nil {
		return StreamResponse{}, err
	}

	finalURL := rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	return StreamResponse{
		Body:          resp.Body,
		StatusCode:    resp.StatusCode,
		ContentType:   resp.Header.Get("Content-Type"),
		ContentLength: resp.ContentLength,
		ContentRange:  resp.Header.Get("Content-Range"),
		AcceptRanges:  strings.EqualFold(strings.TrimSpace(resp.Header.Get("Accept-Ranges")), "bytes"),
		FinalURL:      c.redactText(redact.URL(finalURL)),
	}, nil
}

func (c *Client) streamURL(kind catalog.Kind, upstreamID, ext string) (string, error) {
	var prefix string
	switch kind {
	case catalog.KindLive:
		prefix = "live"
		if ext == "" {
			ext = "ts"
		}
	case catalog.KindMovie:
		prefix = "movie"
	case catalog.KindSeries:
		prefix = "series"
	default:
		return "", fmt.Errorf("upstream: invalid stream kind %q", kind)
	}

	file := upstreamID
	if ext != "" {
		file += "." + strings.TrimPrefix(ext, ".")
	}
	return fmt.Sprintf("%s/%s/%s/%s/%s",
		c.baseURL,
		prefix,
		url.PathEscape(c.list.Username),
		url.PathEscape(c.list.Password),
		url.PathEscape(file),
	), nil
}

// decodeJSONArray streams a top-level JSON array from r, invoking fn for each element.
// If the response is a JSON object containing user_info.auth == 0, it returns ErrAuth.
func decodeJSONArray(r io.Reader, fn func(raw json.RawMessage) error) error {
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if tok == nil {
		return nil
	}

	delim, ok := tok.(json.Delim)
	if !ok {
		return fmt.Errorf("unexpected JSON token %v", tok)
	}
	if delim == '{' {
		return checkObjectAuthError(dec)
	}
	if delim != '[' {
		return fmt.Errorf("expected JSON array, got %q", delim)
	}

	for dec.More() {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		if err := fn(raw); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	return nil
}

func checkObjectAuthError(dec *json.Decoder) error {
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := keyTok.(string)
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return err
		}
		if key == "user_info" {
			var ui struct {
				Auth flexBool `json:"auth"`
			}
			if err := json.Unmarshal(val, &ui); err == nil && !ui.Auth {
				return ErrAuth
			}
		}
	}
	return errors.New("expected JSON array, got object")
}

func isAuthFailureJSON(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var env struct {
		UserInfo json.RawMessage `json:"user_info"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return false
	}
	rawUI := bytes.TrimSpace(env.UserInfo)
	if len(rawUI) == 0 || bytes.Equal(rawUI, []byte("null")) {
		return false
	}
	var ui struct {
		Auth flexBool `json:"auth"`
	}
	if err := json.Unmarshal(rawUI, &ui); err != nil {
		return false
	}
	return !bool(ui.Auth)
}
