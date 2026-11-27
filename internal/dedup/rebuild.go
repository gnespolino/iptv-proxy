package dedup

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

// QualityRank returns the sort rank (lower = higher priority) of quality tier q
// according to whether 4K sources are preferred.
func QualityRank(q catalog.QualityTier, prefer4K bool) int {
	if prefer4K {
		switch q {
		case catalog.Quality4K:
			return 0
		case catalog.QualityFHD:
			return 1
		case catalog.QualityHD:
			return 2
		case catalog.QualitySD:
			return 3
		default:
			return 4
		}
	}
	switch q {
	case catalog.QualityFHD:
		return 0
	case catalog.QualityHD:
		return 1
	case catalog.Quality4K:
		return 2
	case catalog.QualitySD:
		return 3
	default:
		return 4
	}
}

type parsedStream struct {
	stream catalog.Stream
	parsed ParsedChannel
}

// BuildAutoGroups groups active live streams across lists using conservative name
// normalization and returns groups with at least 2 active streams.
func BuildAutoGroups(streams []catalog.Stream, hiddenCategories map[int64]bool, settings catalog.DedupSettings) []store.AutoGroup {
	items := make([]parsedStream, 0, len(streams))
	langsByCanon := make(map[string]map[string]bool)

	for _, st := range streams {
		if st.Kind != catalog.KindLive || st.RemovedAt != nil {
			continue
		}
		p := ParseChannel(st.Name)
		if p.CanonName == "" {
			continue
		}
		items = append(items, parsedStream{stream: st, parsed: p})
		if p.Lang != "" {
			set := langsByCanon[p.CanonName]
			if set == nil {
				set = make(map[string]bool, 1)
				langsByCanon[p.CanonName] = set
			}
			set[p.Lang] = true
		}
	}

	// Unprefixed copies (Lang == "") adopt the language of their CanonName only when
	// all prefixed copies of that CanonName agree on a single country/language.
	uniqueLang := make(map[string]string, len(langsByCanon))
	for canon, set := range langsByCanon {
		if len(set) == 1 {
			for l := range set {
				uniqueLang[canon] = l
			}
		}
	}

	buckets := make(map[string][]parsedStream)
	for _, it := range items {
		if it.parsed.Lang == "" {
			if l, ok := uniqueLang[it.parsed.CanonName]; ok {
				it.parsed.Lang = l
			}
		}
		key := it.parsed.CanonKey(settings.MergeQualities)
		if key == "" {
			continue
		}
		buckets[key] = append(buckets[key], it)
	}

	prefer4K := settings.MergeQualities && settings.Prefer4K
	isVisible := func(st catalog.Stream) bool {
		return !st.Hidden && !hiddenCategories[st.CategoryID]
	}

	out := make([]store.AutoGroup, 0, len(buckets))
	for key, group := range buckets {
		if len(group) < 2 {
			continue
		}
		slices.SortFunc(group, func(a, b parsedStream) int {
			if c := cmp.Compare(QualityRank(a.parsed.Quality, prefer4K), QualityRank(b.parsed.Quality, prefer4K)); c != 0 {
				return c
			}
			av, bv := isVisible(a.stream), isVisible(b.stream)
			if av != bv {
				if av {
					return -1
				}
				return 1
			}
			if c := cmp.Compare(a.stream.ListID, b.stream.ListID); c != 0 {
				return c
			}
			return cmp.Compare(a.stream.ID, b.stream.ID)
		})

		members := make([]store.AutoGroupMember, len(group))
		for i, it := range group {
			members[i] = store.AutoGroupMember{
				StreamID: it.stream.ID,
				Quality:  it.parsed.Quality,
				Priority: i,
			}
		}
		out = append(out, store.AutoGroup{
			CanonKey:        key,
			PrimaryStreamID: members[0].StreamID,
			Members:         members,
		})
	}

	slices.SortFunc(out, func(a, b store.AutoGroup) int {
		return cmp.Compare(a.CanonKey, b.CanonKey)
	})
	return out
}

// Rebuilder recomputes and persists cross-list automatic channel groups in the store.
type Rebuilder struct {
	st  *store.Store
	log *slog.Logger
}

// NewRebuilder creates a Rebuilder backed by st.
func NewRebuilder(st *store.Store, log *slog.Logger) *Rebuilder {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Rebuilder{st: st, log: log}
}

// Rebuild loads all active live streams of enabled lists (excluding dedup_exclusions),
// computes conservative channel groups according to current DedupSettings, and updates
// automatic groups in the store.
func (r *Rebuilder) Rebuild(ctx context.Context) error {
	if r == nil || r.st == nil {
		return nil
	}
	settings, err := r.st.GetDedupSettings(ctx)
	if err != nil {
		return fmt.Errorf("dedup: rebuild settings: %w", err)
	}
	lists, err := r.st.Lists(ctx)
	if err != nil {
		return fmt.Errorf("dedup: rebuild lists: %w", err)
	}
	var enabledIDs []catalog.ListID
	for _, l := range lists {
		if l.Enabled {
			enabledIDs = append(enabledIDs, l.ID)
		}
	}
	if len(enabledIDs) == 0 {
		return r.st.SaveAutoGroups(ctx, nil)
	}

	streams, err := r.st.Streams(ctx, store.StreamFilter{
		ListIDs:       enabledIDs,
		Kind:          catalog.KindLive,
		IncludeHidden: true,
	})
	if err != nil {
		return fmt.Errorf("dedup: rebuild streams: %w", err)
	}
	hiddenCats, err := r.st.HiddenCategoryIDs(ctx, enabledIDs)
	if err != nil {
		return fmt.Errorf("dedup: rebuild hidden categories: %w", err)
	}
	excluded, err := r.st.DedupExclusions(ctx)
	if err != nil {
		return fmt.Errorf("dedup: rebuild exclusions: %w", err)
	}

	filtered := streams[:0]
	for _, st := range streams {
		if !excluded[st.ID] {
			filtered = append(filtered, st)
		}
	}

	groups := BuildAutoGroups(filtered, hiddenCats, settings)
	if err := r.st.SaveAutoGroups(ctx, groups); err != nil {
		return fmt.Errorf("dedup: save auto groups: %w", err)
	}
	r.log.Info("channel dedup groups rebuilt", slog.Int("groups", len(groups)))
	return nil
}
