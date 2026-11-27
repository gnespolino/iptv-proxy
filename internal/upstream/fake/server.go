package fake

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultMaxConns     = 1
	defaultTokenTTL     = 30 * time.Second
	defaultInitialBurst = 8 * time.Second
	smoothChunkInterval = 100 * time.Millisecond
	defaultVODSize      = 1024 * 1024
)

// Options configures the fake Xtream server behavior.
type Options struct {
	Username, Password  string
	MaxConns            int           // default 1
	RejectNew           bool          // false (default) = close the oldest stream on a new one, like the real provider; true = 403
	TokenTTL            time.Duration // default 30s
	VODRate             int64         // bytes/s, 0 = unlimited
	XMLTVRateLimitEvery int           // 0 = never; N = return 461 on every Nth xmltv.php request
}

type edgeToken struct {
	kind      string // "live", "movie", "series"
	itemID    string
	expiresAt time.Time
}

type activeConn struct {
	id       uint64
	cancel   context.CancelFunc
	released bool
}

// Server is a fake Xtream Codes server for testing and local verification.
type Server struct {
	epoch time.Time // start of every live channel clock
	cat   Catalog
	opt   Options

	rootCtx    context.Context
	rootCancel context.CancelFunc

	mu         sync.Mutex
	httpSrv    *httptest.Server
	liveModes  map[string]DeliveryMode
	tokens     map[string]edgeToken
	conns      []*activeConn
	nextConnID uint64
	reqCounts  map[string]int
	xmltvHits  int

	bytesSent atomic.Int64

	liveByID    map[string]LiveChannel
	movieByID   map[string]Movie
	seriesByID  map[string]Series
	episodeByID map[string]Episode

	handler http.Handler
}

// New creates a new fake Xtream Server with the given catalog and options.
func New(cat Catalog, opt Options) *Server {
	if opt.MaxConns <= 0 {
		opt.MaxConns = defaultMaxConns
	}
	if opt.TokenTTL <= 0 {
		opt.TokenTTL = defaultTokenTTL
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		epoch:       time.Now().Add(-time.Hour), // channels have been on air for a while
		cat:         cat,
		opt:         opt,
		rootCtx:     ctx,
		rootCancel:  cancel,
		liveModes:   make(map[string]DeliveryMode, len(cat.Live)),
		tokens:      make(map[string]edgeToken),
		reqCounts:   make(map[string]int),
		liveByID:    make(map[string]LiveChannel, len(cat.Live)),
		movieByID:   make(map[string]Movie, len(cat.Movies)),
		seriesByID:  make(map[string]Series, len(cat.Series)),
		episodeByID: make(map[string]Episode),
	}

	for _, ch := range cat.Live {
		s.liveByID[ch.ID] = ch
		s.liveModes[ch.ID] = ch.Mode
	}
	for _, m := range cat.Movies {
		s.movieByID[m.ID] = m
	}
	for _, sr := range cat.Series {
		s.seriesByID[sr.ID] = sr
		for _, ep := range sr.Episodes {
			s.episodeByID[ep.ID] = ep
		}
	}

	s.handler = s.buildHandler()
	return s
}

// Start launches an httptest.Server backed by s.Handler() and returns its base URL.
func (s *Server) Start() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.httpSrv == nil {
		s.httpSrv = httptest.NewServer(s.handler)
	}
	return s.httpSrv.URL
}

// Close terminates all active stream connections and shuts down the httptest.Server if started.
func (s *Server) Close() {
	s.rootCancel()
	s.mu.Lock()
	srv := s.httpSrv
	s.httpSrv = nil
	s.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
}

// Handler returns the HTTP handler for use without Start().
func (s *Server) Handler() http.Handler {
	return s.handler
}

// ActiveConns returns the number of currently open stream connections.
func (s *Server) ActiveConns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// Requests returns the total number of requests received for paths starting with pathPrefix.
func (s *Server) Requests(pathPrefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for p, count := range s.reqCounts {
		if strings.HasPrefix(p, pathPrefix) {
			total += count
		}
	}
	return total
}

// BytesSent returns the total number of HTTP response body bytes written by the server.
func (s *Server) BytesSent() int64 {
	return s.bytesSent.Load()
}

// SetLiveMode updates the delivery mode for channelID during a running test.
func (s *Server) SetLiveMode(channelID string, m DeliveryMode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.liveModes[channelID] = m
}

func (s *Server) liveMode(channelID string) DeliveryMode {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveModes[channelID]
}

func (s *Server) recordRequest(path string) {
	s.mu.Lock()
	s.reqCounts[path]++
	s.mu.Unlock()
}

func (s *Server) validCreds(user, pass string) bool {
	return user == s.opt.Username && pass == s.opt.Password
}

func (s *Server) issueToken(kind, itemID string) string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	tok := hex.EncodeToString(raw[:])

	now := time.Now()
	s.mu.Lock()
	for k, v := range s.tokens {
		if !now.Before(v.expiresAt) {
			delete(s.tokens, k)
		}
	}
	s.tokens[tok] = edgeToken{
		kind:      kind,
		itemID:    itemID,
		expiresAt: now.Add(s.opt.TokenTTL),
	}
	s.mu.Unlock()
	return tok
}

func (s *Server) validateToken(tok, kind, itemID string) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	et, ok := s.tokens[tok]
	if !ok {
		return false
	}
	if !now.Before(et.expiresAt) {
		delete(s.tokens, tok)
		return false
	}
	return et.kind == kind && et.itemID == itemID
}

var errMaxConnsReached = errors.New("max connections reached")

func (s *Server) acquireConn(reqCtx context.Context) (context.Context, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.conns) >= s.opt.MaxConns {
		if s.opt.RejectNew {
			return nil, nil, errMaxConnsReached
		}
		oldest := s.conns[0]
		s.conns = s.conns[1:]
		oldest.released = true
		oldest.cancel()
	}

	ctx, cancel := context.WithCancel(s.rootCtx)
	stopWatcher := context.AfterFunc(reqCtx, cancel)

	s.nextConnID++
	conn := &activeConn{
		id:     s.nextConnID,
		cancel: cancel,
	}
	s.conns = append(s.conns, conn)

	release := func() {
		stopWatcher()
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		if conn.released {
			return
		}
		conn.released = true
		for i, c := range s.conns {
			if c.id == conn.id {
				s.conns = append(s.conns[:i], s.conns[i+1:]...)
				break
			}
		}
	}
	return ctx, release, nil
}

type countingResponseWriter struct {
	http.ResponseWriter
	counter *atomic.Int64
}

func (w *countingResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.counter.Add(int64(n))
	}
	return n, err
}

func (w *countingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /player_api.php", s.handlePlayerAPI)
	mux.HandleFunc("GET /get.php", s.handleGetM3U)
	mux.HandleFunc("GET /xmltv.php", s.handleXMLTV)

	mux.HandleFunc("GET /live/{user}/{pass}/{id}", s.handleLiveRedirect)
	mux.HandleFunc("GET /{user}/{pass}/{id}", s.handleLiveRedirect)
	mux.HandleFunc("GET /movie/{user}/{pass}/{file}", s.handleMovieRedirect)
	mux.HandleFunc("GET /series/{user}/{pass}/{file}", s.handleSeriesRedirect)

	mux.HandleFunc("GET /edge/live/play/{token}/{id}", s.handleEdgeLive)
	mux.HandleFunc("GET /edge/movie/play/{token}/{file}", s.handleEdgeMovie)
	mux.HandleFunc("GET /edge/series/play/{token}/{file}", s.handleEdgeSeries)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.recordRequest(r.URL.Path)
		cw := &countingResponseWriter{ResponseWriter: w, counter: &s.bytesSent}
		mux.ServeHTTP(cw, r)
	})
}

func (s *Server) handlePlayerAPI(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	user := q.Get("username")
	pass := q.Get("password")
	if !s.validCreds(user, pass) {
		writeJSON(w, http.StatusOK, map[string]any{
			"user_info": map[string]any{
				"username": user,
				"password": pass,
				"message":  "Invalid credentials",
				"auth":     0,
				"status":   "Disabled",
			},
		})
		return
	}

	action := q.Get("action")
	switch action {
	case "":
		s.writeAccountInfo(w, r)
	case "get_live_categories":
		writeJSON(w, http.StatusOK, categoriesJSON(s.cat.LiveCategories))
	case "get_vod_categories":
		writeJSON(w, http.StatusOK, categoriesJSON(s.cat.VODCategories))
	case "get_series_categories":
		writeJSON(w, http.StatusOK, categoriesJSON(s.cat.SeriesCategories))
	case "get_live_streams":
		s.writeLiveStreams(w, q.Get("category_id"))
	case "get_vod_streams":
		s.writeVODStreams(w, q.Get("category_id"))
	case "get_series":
		s.writeSeries(w, q.Get("category_id"))
	case "get_series_info":
		s.writeSeriesInfo(w, q.Get("series_id"))
	case "get_vod_info":
		s.writeVODInfo(w, q.Get("vod_id"))
	case "get_short_epg":
		limit, _ := strconv.Atoi(q.Get("limit"))
		s.writeShortEPG(w, q.Get("stream_id"), limit)
	default:
		writeJSON(w, http.StatusOK, []any{})
	}
}

func (s *Server) writeAccountInfo(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
		port = "80"
	}
	now := time.Now().In(romeLocation())
	writeJSON(w, http.StatusOK, map[string]any{
		"user_info": map[string]any{
			"username":               s.opt.Username,
			"password":               s.opt.Password,
			"message":                "Welcome",
			"auth":                   1,
			"status":                 "Active",
			"exp_date":               "1810114640",
			"is_trial":               "0",
			"active_cons":            strconv.Itoa(s.ActiveConns()),
			"created_at":             "1747042643",
			"max_connections":        strconv.Itoa(s.opt.MaxConns),
			"allowed_output_formats": []string{"m3u8", "ts"},
		},
		"server_info": map[string]any{
			"url":             host,
			"port":            port,
			"https_port":      "",
			"server_protocol": "http",
			"rtmp_port":       "25462",
			"timezone":        "Europe/Rome",
			"timestamp_now":   now.Unix(),
			"time_now":        now.Format("2006-01-02 15:04:05"),
			"process":         true,
		},
	})
}

func categoriesJSON(cats []Category) []map[string]any {
	out := make([]map[string]any, 0, len(cats))
	for _, c := range cats {
		out = append(out, map[string]any{
			"category_id":   c.ID,
			"category_name": c.Name,
			"parent_id":     0,
		})
	}
	return out
}

func (s *Server) writeLiveStreams(w http.ResponseWriter, categoryID string) {
	out := make([]map[string]any, 0, len(s.cat.Live))
	for i, ch := range s.cat.Live {
		if categoryID != "" && ch.CategoryID != categoryID {
			continue
		}
		directSource := ""
		if isSeparatorChannel(ch) {
			directSource = separatorExternalURL
		}
		out = append(out, map[string]any{
			"num":                 i + 1,
			"name":                ch.Name,
			"stream_type":         "live",
			"stream_id":           idJSON(ch.ID),
			"stream_icon":         ch.Logo,
			"epg_channel_id":      ch.EPGChannelID,
			"added":               "1747042643",
			"category_id":         ch.CategoryID,
			"custom_sid":          "",
			"tv_archive":          0,
			"direct_source":       directSource,
			"tv_archive_duration": 0,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) writeVODStreams(w http.ResponseWriter, categoryID string) {
	out := make([]map[string]any, 0, len(s.cat.Movies))
	for i, m := range s.cat.Movies {
		if categoryID != "" && m.CategoryID != categoryID {
			continue
		}
		ext := m.Ext
		if ext == "" {
			ext = "mp4"
		}
		out = append(out, map[string]any{
			"num":                 i + 1,
			"name":                m.Name,
			"stream_type":         "movie",
			"stream_id":           idJSON(m.ID),
			"stream_icon":         "",
			"rating":              "8.0",
			"rating_5based":       4.0,
			"added":               "1747042643",
			"category_id":         m.CategoryID,
			"container_extension": ext,
			"custom_sid":          "",
			"direct_source":       "",
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) writeSeries(w http.ResponseWriter, categoryID string) {
	out := make([]map[string]any, 0, len(s.cat.Series))
	for i, sr := range s.cat.Series {
		if categoryID != "" && sr.CategoryID != categoryID {
			continue
		}
		out = append(out, map[string]any{
			"num":           i + 1,
			"name":          sr.Name,
			"series_id":     idJSON(sr.ID),
			"cover":         sr.Cover,
			"plot":          "Fake series plot",
			"cast":          "",
			"director":      "",
			"genre":         "Drama",
			"releaseDate":   "2024-01-01",
			"last_modified": "1747042643",
			"rating":        "8",
			"rating_5based": 4,
			"category_id":   sr.CategoryID,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) writeSeriesInfo(w http.ResponseWriter, seriesID string) {
	sr, ok := s.seriesByID[seriesID]
	if !ok {
		writeJSON(w, http.StatusOK, []any{})
		return
	}

	seasonCounts := make(map[int]int)
	episodesBySeason := make(map[string][]map[string]any)
	for _, ep := range sr.Episodes {
		seasonCounts[ep.Season]++
		key := strconv.Itoa(ep.Season)
		ext := ep.Ext
		if ext == "" {
			ext = "mp4"
		}
		episodesBySeason[key] = append(episodesBySeason[key], map[string]any{
			"id":                  ep.ID,
			"episode_num":         ep.Number,
			"title":               ep.Title,
			"container_extension": ext,
			"info": map[string]any{
				"duration_secs": 2700,
				"duration":      "00:45:00",
			},
			"custom_sid":    "",
			"added":         "1747042643",
			"season":        ep.Season,
			"direct_source": "",
		})
	}

	seasonNums := make([]int, 0, len(seasonCounts))
	for sn := range seasonCounts {
		seasonNums = append(seasonNums, sn)
	}
	sort.Ints(seasonNums)

	seasons := make([]map[string]any, 0, len(seasonNums))
	for _, sn := range seasonNums {
		seasons = append(seasons, map[string]any{
			"season_number": sn,
			"name":          fmt.Sprintf("Season %d", sn),
			"episode_count": seasonCounts[sn],
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"seasons": seasons,
		"info": map[string]any{
			"name":        sr.Name,
			"cover":       sr.Cover,
			"plot":        "Fake series plot",
			"category_id": sr.CategoryID,
		},
		"episodes": episodesBySeason,
	})
}

func (s *Server) writeVODInfo(w http.ResponseWriter, vodID string) {
	m, ok := s.movieByID[vodID]
	if !ok {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	ext := m.Ext
	if ext == "" {
		ext = "mp4"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"info": map[string]any{
			"movie_image":   "",
			"tmdb_id":       "",
			"name":          m.Name,
			"o_name":        m.Name,
			"plot":          "Fake VOD plot",
			"duration_secs": 7200,
			"duration":      "02:00:00",
			"bitrate":       3000,
		},
		"movie_data": map[string]any{
			"stream_id":           idJSON(m.ID),
			"name":                m.Name,
			"added":               "1747042643",
			"category_id":         m.CategoryID,
			"container_extension": ext,
			"custom_sid":          "",
			"direct_source":       "",
		},
	})
}

func (s *Server) writeShortEPG(w http.ResponseWriter, streamID string, limit int) {
	ch, ok := s.liveByID[streamID]
	if !ok || ch.EPGChannelID == "" {
		writeJSON(w, http.StatusOK, map[string]any{"epg_listings": []any{}})
		return
	}
	if limit <= 0 {
		limit = 4
	}
	if limit > 24 {
		limit = 24
	}

	loc := romeLocation()
	base := time.Now().In(loc).Truncate(time.Hour)
	listings := make([]map[string]any, 0, limit)
	for i := range limit {
		start := base.Add(time.Duration(i) * time.Hour)
		end := start.Add(time.Hour)
		title := fmt.Sprintf("Programma %s - %s", start.Format("15:04"), ch.Name)
		desc := fmt.Sprintf("Descrizione programma su %s", ch.Name)
		nowPlaying := 0
		if i == 0 {
			nowPlaying = 1
		}
		listings = append(listings, map[string]any{
			"id":              strconv.Itoa(i + 1),
			"epg_id":          "",
			"title":           base64.StdEncoding.EncodeToString([]byte(title)),
			"lang":            "it",
			"start":           start.Format("2006-01-02 15:04:05"),
			"end":             end.Format("2006-01-02 15:04:05"),
			"description":     base64.StdEncoding.EncodeToString([]byte(desc)),
			"channel_id":      ch.EPGChannelID,
			"start_timestamp": strconv.FormatInt(start.Unix(), 10),
			"stop_timestamp":  strconv.FormatInt(end.Unix(), 10),
			"now_playing":     nowPlaying,
			"has_archive":     0,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"epg_listings": listings})
}

func (s *Server) handleGetM3U(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	user := q.Get("username")
	pass := q.Get("password")
	if !s.validCreds(user, pass) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	catName := make(map[string]string)
	for _, c := range s.cat.LiveCategories {
		catName[c.ID] = c.Name
	}
	for _, c := range s.cat.VODCategories {
		catName[c.ID] = c.Name
	}
	for _, c := range s.cat.SeriesCategories {
		catName[c.ID] = c.Name
	}

	base := "http://" + r.Host
	var buf bytes.Buffer
	buf.WriteString("#EXTM3U\n")

	for _, ch := range s.cat.Live {
		group := catName[ch.CategoryID]
		fmt.Fprintf(&buf, "#EXTINF:-1 tvg-id=%q tvg-name=%q tvg-logo=%q group-title=%q,%s\n",
			ch.EPGChannelID, ch.Name, ch.Logo, group, ch.Name)
		if isSeparatorChannel(ch) {
			buf.WriteString(separatorExternalURL + "\n")
		} else {
			fmt.Fprintf(&buf, "%s/live/%s/%s/%s.ts\n", base, user, pass, ch.ID)
		}
	}

	for _, m := range s.cat.Movies {
		group := catName[m.CategoryID]
		ext := m.Ext
		if ext == "" {
			ext = "mp4"
		}
		fmt.Fprintf(&buf, "#EXTINF:-1 tvg-id=\"\" tvg-name=%q tvg-logo=\"\" group-title=%q,%s\n",
			m.Name, group, m.Name)
		fmt.Fprintf(&buf, "%s/movie/%s/%s/%s.%s\n", base, user, pass, m.ID, ext)
	}

	for _, sr := range s.cat.Series {
		group := catName[sr.CategoryID]
		for _, ep := range sr.Episodes {
			ext := ep.Ext
			if ext == "" {
				ext = "mp4"
			}
			title := fmt.Sprintf("%s S%02dE%02d - %s", sr.Name, ep.Season, ep.Number, ep.Title)
			fmt.Fprintf(&buf, "#EXTINF:-1 tvg-id=\"\" tvg-name=%q tvg-logo=%q group-title=%q,%s\n",
				title, sr.Cover, group, title)
			fmt.Fprintf(&buf, "%s/series/%s/%s/%s.%s\n", base, user, pass, ep.ID, ext)
		}
	}

	w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleXMLTV(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !s.validCreds(q.Get("username"), q.Get("password")) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	s.mu.Lock()
	s.xmltvHits++
	hits := s.xmltvHits
	s.mu.Unlock()

	if s.opt.XMLTVRateLimitEvery > 0 && hits%s.opt.XMLTVRateLimitEvery == 0 {
		w.WriteHeader(461)
		_, _ = w.Write([]byte("rate limited\n"))
		return
	}

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if len(s.cat.XMLTV) > 0 {
		_, _ = w.Write(s.cat.XMLTV)
		return
	}
	_, _ = w.Write(s.generateXMLTV())
}

func (s *Server) generateXMLTV() []byte {
	type xmlText struct {
		Lang  string `xml:"lang,attr,omitempty"`
		Value string `xml:",chardata"`
	}
	type xmlIcon struct {
		Src string `xml:"src,attr"`
	}
	type xmlChannel struct {
		ID          string   `xml:"id,attr"`
		DisplayName string   `xml:"display-name"`
		Icon        *xmlIcon `xml:"icon,omitempty"`
	}
	type xmlProgramme struct {
		Start   string   `xml:"start,attr"`
		Stop    string   `xml:"stop,attr"`
		Channel string   `xml:"channel,attr"`
		Title   xmlText  `xml:"title"`
		Desc    *xmlText `xml:"desc,omitempty"`
	}
	type xmlTV struct {
		XMLName    xml.Name       `xml:"tv"`
		Generator  string         `xml:"generator-info-name,attr"`
		Channels   []xmlChannel   `xml:"channel"`
		Programmes []xmlProgramme `xml:"programme"`
	}

	loc := romeLocation()
	base := time.Now().In(loc).Truncate(time.Hour)
	doc := xmlTV{Generator: "fake-xtream"}

	for _, ch := range s.cat.Live {
		if ch.EPGChannelID == "" {
			continue
		}
		xc := xmlChannel{
			ID:          ch.EPGChannelID,
			DisplayName: ch.Name,
		}
		if ch.Logo != "" {
			xc.Icon = &xmlIcon{Src: ch.Logo}
		}
		doc.Channels = append(doc.Channels, xc)

		for h := range 24 {
			start := base.Add(time.Duration(h) * time.Hour)
			stop := start.Add(time.Hour)
			doc.Programmes = append(doc.Programmes, xmlProgramme{
				Start:   start.Format("20060102150405 -0700"),
				Stop:    stop.Format("20060102150405 -0700"),
				Channel: ch.EPGChannelID,
				Title:   xmlText{Lang: "it", Value: fmt.Sprintf("Programma %s - %s", start.Format("15:04"), ch.Name)},
				Desc:    &xmlText{Lang: "it", Value: fmt.Sprintf("Descrizione programma su %s", ch.Name)},
			})
		}
	}

	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	_ = enc.Encode(doc)
	return buf.Bytes()
}

func (s *Server) handleLiveRedirect(w http.ResponseWriter, r *http.Request) {
	if !s.validCreds(r.PathValue("user"), r.PathValue("pass")) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	rawID := r.PathValue("id")
	if strings.HasSuffix(rawID, ".m3u8") {
		http.NotFound(w, r)
		return
	}
	id := strings.TrimSuffix(rawID, ".ts")
	if _, ok := s.liveByID[id]; !ok {
		http.NotFound(w, r)
		return
	}
	tok := s.issueToken("live", id)
	http.Redirect(w, r, fmt.Sprintf("/edge/live/play/%s/%s", tok, id), http.StatusFound)
}

func (s *Server) handleMovieRedirect(w http.ResponseWriter, r *http.Request) {
	if !s.validCreds(r.PathValue("user"), r.PathValue("pass")) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	file := r.PathValue("file")
	id := stripExt(file)
	if _, ok := s.movieByID[id]; !ok {
		http.NotFound(w, r)
		return
	}
	tok := s.issueToken("movie", id)
	http.Redirect(w, r, fmt.Sprintf("/edge/movie/play/%s/%s", tok, file), http.StatusFound)
}

func (s *Server) handleSeriesRedirect(w http.ResponseWriter, r *http.Request) {
	if !s.validCreds(r.PathValue("user"), r.PathValue("pass")) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	file := r.PathValue("file")
	id := stripExt(file)
	if _, ok := s.episodeByID[id]; !ok {
		http.NotFound(w, r)
		return
	}
	tok := s.issueToken("series", id)
	http.Redirect(w, r, fmt.Sprintf("/edge/series/play/%s/%s", tok, file), http.StatusFound)
}

func (s *Server) handleEdgeLive(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	id := strings.TrimSuffix(r.PathValue("id"), ".ts")
	if !s.validateToken(tok, "live", id) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ch, ok := s.liveByID[id]
	if !ok {
		http.NotFound(w, r)
		return
	}

	connCtx, release, err := s.acquireConn(r.Context())
	if err != nil {
		http.Error(w, "max connections reached", http.StatusForbidden)
		return
	}
	defer release()

	mode := s.liveMode(id)
	dropCtx := connCtx
	if mode.DropAfter > 0 {
		var cancel context.CancelFunc
		dropCtx, cancel = context.WithTimeout(connCtx, mode.DropAfter)
		defer cancel()
	}

	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	_ = rc.Flush()

	initial := mode.InitialBurst
	if initial == 0 {
		initial = defaultInitialBurst
	} else if initial < 0 {
		initial = 0
	}
	// Like the real provider, every channel has one clock that keeps running across connections:
	// a new connection gets the last `initial` of media (or less right after start) and then live.
	elapsed := time.Since(s.epoch)
	startMedia := max(elapsed-initial, 0)
	ts := NewTSAt(ch.BitrateKbps, startMedia)
	if burst := elapsed - startMedia; burst > 0 {
		if !writeAndFlush(dropCtx, w, rc, ts.Next(burst)) {
			return
		}
	}

	for {
		curMode := s.liveMode(id)
		interval := curMode.Burst
		if interval <= 0 {
			interval = smoothChunkInterval
		}

		timer := time.NewTimer(interval)
		select {
		case <-dropCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		if !writeAndFlush(dropCtx, w, rc, ts.Next(interval)) {
			return
		}
	}
}

func writeAndFlush(ctx context.Context, w io.Writer, rc *http.ResponseController, data []byte) bool {
	const chunkSize = 32 * 1024
	for len(data) > 0 {
		if ctx.Err() != nil {
			return false
		}
		n := len(data)
		if n > chunkSize {
			n = chunkSize
		}
		if _, err := w.Write(data[:n]); err != nil {
			return false
		}
		data = data[n:]
	}
	_ = rc.Flush()
	return true
}

func (s *Server) handleEdgeMovie(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	file := r.PathValue("file")
	id := stripExt(file)
	if !s.validateToken(tok, "movie", id) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	m, ok := s.movieByID[id]
	if !ok {
		http.NotFound(w, r)
		return
	}
	size := m.Size
	if size <= 0 {
		size = defaultVODSize
	}
	s.serveVOD(w, r, file, size)
}

func (s *Server) handleEdgeSeries(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	file := r.PathValue("file")
	id := stripExt(file)
	if !s.validateToken(tok, "series", id) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ep, ok := s.episodeByID[id]
	if !ok {
		http.NotFound(w, r)
		return
	}
	size := ep.Size
	if size <= 0 {
		size = defaultVODSize
	}
	s.serveVOD(w, r, file, size)
}

func (s *Server) serveVOD(w http.ResponseWriter, r *http.Request, filename string, size int64) {
	connCtx, release, err := s.acquireConn(r.Context())
	if err != nil {
		http.Error(w, "max connections reached", http.StatusForbidden)
		return
	}
	defer release()

	if ct := contentTypeForFile(filename); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	rs := &vodReadSeeker{
		ctx:  connCtx,
		size: size,
		rate: s.opt.VODRate,
	}
	http.ServeContent(w, r, filename, time.Unix(1747042643, 0), rs)
}

type vodReadSeeker struct {
	ctx     context.Context
	size    int64
	pos     int64
	rate    int64
	started time.Time
	sent    int64
}

func (v *vodReadSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = v.pos + offset
	case io.SeekEnd:
		next = v.size + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if next < 0 {
		return 0, errors.New("negative position")
	}
	v.pos = next
	return next, nil
}

func (v *vodReadSeeker) Read(p []byte) (int, error) {
	if err := v.ctx.Err(); err != nil {
		return 0, err
	}
	if v.pos >= v.size {
		return 0, io.EOF
	}

	avail := v.size - v.pos
	n := int64(len(p))
	if n > avail {
		n = avail
	}

	if v.rate > 0 {
		if v.started.IsZero() {
			v.started = time.Now()
		}
		maxChunk := v.rate / 20
		if maxChunk < 1024 {
			maxChunk = 1024
		}
		if n > maxChunk {
			n = maxChunk
		}

		// Target time for v.sent + n bytes at v.rate bytes/s.
		targetElapsed := time.Duration(float64(v.sent+n) / float64(v.rate) * float64(time.Second))
		wait := targetElapsed - time.Since(v.started)
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-v.ctx.Done():
				timer.Stop()
				return 0, v.ctx.Err()
			case <-timer.C:
			}
		}
	}

	for i := int64(0); i < n; i++ {
		p[i] = deterministicByte(v.pos + i)
	}
	v.pos += n
	v.sent += n
	return int(n), nil
}

func deterministicByte(offset int64) byte {
	return byte((offset*31 + (offset >> 8) + (offset >> 16) + 0x5A) & 0xFF)
}

func stripExt(name string) string {
	if idx := strings.LastIndexByte(name, '.'); idx > 0 {
		return name[:idx]
	}
	return name
}

func contentTypeForFile(filename string) string {
	switch strings.ToLower(filename[strings.LastIndexByte(filename, '.')+1:]) {
	case "mp4":
		return "video/mp4"
	case "mkv":
		return "video/x-matroska"
	case "avi":
		return "video/x-msvideo"
	default:
		return "application/octet-stream"
	}
}

func idJSON(id string) any {
	if n, err := strconv.Atoi(id); err == nil {
		return n
	}
	return id
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func romeLocation() *time.Location {
	loc, err := time.LoadLocation("Europe/Rome")
	if err != nil {
		return time.FixedZone("Europe/Rome", 3600)
	}
	return loc
}
