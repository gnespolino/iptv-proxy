// Package catalog defines the domain types shared by the store, the sync, the
// upstream client and the client-facing APIs. It has no dependency on the
// database or on HTTP.
package catalog

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/gnespolino/iptv-proxy/internal/redact"
)

// Kind is the type of a catalog element.
type Kind string

// Catalog element kinds.
const (
	KindLive   Kind = "live"
	KindMovie  Kind = "movie"
	KindSeries Kind = "series"
)

// Valid reports whether k is one of the known kinds.
func (k Kind) Valid() bool {
	switch k {
	case KindLive, KindMovie, KindSeries:
		return true
	}
	return false
}

// ListID identifies an upstream IPTV list.
type ListID int64

// ListKind is the type of an upstream IPTV list.
type ListKind string

// Upstream list kinds. The zero value is treated as ListXtream.
const (
	ListXtream ListKind = "xtream"
	ListM3U    ListKind = "m3u"
)

// List is an upstream Xtream Codes account or a plain M3U playlist.
type List struct {
	ID          ListID
	Name        string   // short name used as category prefix, e.g. "A"
	Kind        ListKind // "" or ListXtream | ListM3U
	BaseURL     string   // e.g. "http://provider.example:80"
	Username    string
	Password    string
	PlaylistURL string
	EPGURL      string
	MaxConns    int // 0 = use the value reported by the upstream account (or 1 for M3U)
	Enabled     bool
	SyncedAt    time.Time
	LastError   string
}

// String returns a description of the list without credentials.
func (l List) String() string {
	synced := "never"
	if !l.SyncedAt.IsZero() {
		synced = l.SyncedAt.UTC().Format(time.RFC3339)
	}
	kind := l.Kind
	if kind == "" {
		kind = ListXtream
	}
	return fmt.Sprintf("List{ID:%d Name:%q Kind:%q BaseURL:%q PlaylistURL:%q EPGURL:%q MaxConns:%d Enabled:%t SyncedAt:%s}",
		l.ID, l.Name, kind, redact.URL(l.BaseURL), redact.URL(l.PlaylistURL), redact.URL(l.EPGURL), l.MaxConns, l.Enabled, synced)
}

// GoString keeps credentials out of %#v as well.
func (l List) GoString() string { return l.String() }

// Category groups live channels, movies or series of one list.
type Category struct {
	ID         int64
	ListID     ListID
	Kind       Kind
	UpstreamID string
	Name       string
	CustomName string
	Hidden     bool
	SortOrder  int
	RemovedAt  *time.Time
}

// Stream is a live channel or a movie.
type Stream struct {
	ID           int64
	ListID       ListID
	Kind         Kind // KindLive | KindMovie
	UpstreamID   string
	CategoryID   int64 // our ID, 0 if the upstream category is unknown
	Name         string
	CustomName   string
	Logo         string
	EPGChannelID string // tvg-id / epg_channel_id
	ContainerExt string // "ts" for live, "mp4"/"mkv"/... for movies
	SourceURL    string // direct media URL for plain M3U lists; empty for Xtream
	AddedAt      time.Time
	Hidden       bool
	Favorite     bool
	RemovedAt    *time.Time
	Extra        json.RawMessage // original upstream JSON object
}

// Series is a TV series; its episodes are loaded lazily.
type Series struct {
	ID         int64
	ListID     ListID
	UpstreamID string
	CategoryID int64
	Name       string
	CustomName string
	Cover      string
	Hidden     bool
	Favorite   bool
	RemovedAt  *time.Time
	Extra      json.RawMessage
}

// Episode is one episode of a series.
type Episode struct {
	ID           int64
	SeriesID     int64
	UpstreamID   string
	Season       int
	Number       int
	Title        string
	ContainerExt string
	Extra        json.RawMessage
}

// Snapshot is what the upstream client produces and the catalog sync
// applies. IDs here are upstream IDs; CategoryUpstreamID links elements to
// categories of the matching kind.
type Snapshot struct {
	Categories []SnapCategory
	Streams    []SnapStream
	Series     []SnapSeries
}

// SnapCategory is an upstream category.
type SnapCategory struct {
	Kind             Kind
	UpstreamID, Name string
}

// SnapStream is an upstream live channel or movie.
type SnapStream struct {
	Kind                                                                   Kind
	UpstreamID, CategoryUpstreamID, Name, Logo, EPGChannelID, ContainerExt string
	SourceURL                                                              string
	AddedAt                                                                time.Time
	Extra                                                                  json.RawMessage
}

// SnapSeries is an upstream series.
type SnapSeries struct {
	UpstreamID, CategoryUpstreamID, Name, Cover string
	Extra                                       json.RawMessage
}

// SnapEpisode is an upstream episode.
type SnapEpisode struct {
	UpstreamID          string
	Season, Number      int
	Title, ContainerExt string
	Extra               json.RawMessage
}

// SyncStats summarizes an ApplySnapshot run (categories, streams and series
// together).
type SyncStats struct {
	Added, Updated, Removed, Restored int
	Duration                          time.Duration
}

// Profile is a virtual user that clients use to connect.
type Profile struct {
	ID       int64
	Name     string // e.g. "Salotto"
	Username string
	Password string
	ListIDs  []ListID
	Enabled  bool
}

// String returns a description of the profile without credentials.
func (p Profile) String() string {
	return fmt.Sprintf("Profile{ID:%d Name:%q ListIDs:%v Enabled:%t}",
		p.ID, p.Name, p.ListIDs, p.Enabled)
}

// GoString keeps credentials out of %#v as well.
func (p Profile) GoString() string { return p.String() }

// ChannelSettings are per-channel overrides.
type ChannelSettings struct {
	StreamID int64
	Delay    *time.Duration // nil = config default
}

// SearchHit is a full-text search result.
type SearchHit struct {
	Kind   Kind
	ID     int64 // Stream.ID or Series.ID
	ListID ListID
	Name   string
	Logo   string
}

// CategoryMode says how a profile's category list is read.
type CategoryMode string

const (
	// CategoriesAll: every category except the listed ones.
	CategoriesAll CategoryMode = "all"
	// CategoriesSelected: only the listed categories.
	CategoriesSelected CategoryMode = "selected"
)

// ProfileCategories is the per-profile category choice. Categories hidden in the catalog are never
// visible, whatever the profile says.
type ProfileCategories struct {
	Mode CategoryMode
	IDs  map[int64]bool
}

// Allows reports whether the profile choice lets category id through (catalog-wide hiding aside).
// Items without a category (id 0) are visible only in CategoriesAll mode.
func (pc ProfileCategories) Allows(id int64) bool {
	if pc.Mode == CategoriesSelected {
		return id != 0 && pc.IDs[id]
	}
	return !pc.IDs[id]
}

// QualityTier represents the resolution tier of a live channel source.
type QualityTier string

// Known live channel quality tiers.
const (
	Quality4K      QualityTier = "4k"
	QualityFHD     QualityTier = "fhd"
	QualityHD      QualityTier = "hd"
	QualitySD      QualityTier = "sd"
	QualityUnknown QualityTier = ""
)

// DedupSettings holds global live channel deduplication settings.
type DedupSettings struct {
	Enabled        bool
	MergeQualities bool
	Prefer4K       bool
}

// ChannelGroup represents a deduplicated group of live channel sources.
type ChannelGroup struct {
	ID              int64
	CanonKey        string
	PrimaryStreamID int64
	Manual          bool
	Members         []ChannelGroupMember
}

// ChannelGroupMember describes one live stream belonging to a ChannelGroup.
type ChannelGroupMember struct {
	StreamID    int64
	ListID      ListID
	StreamName  string
	ListName    string
	Quality     QualityTier
	Priority    int
	ManualOrder bool
}
