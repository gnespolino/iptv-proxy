package dedup

import (
	"cmp"
	"context"
	"slices"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/store"
)

// ProfileView describes which live streams are suppressed or promoted to favorite
// for a client profile when deduplication is enabled.
type ProfileView struct {
	Suppressed   map[int64]bool
	RepFavorites map[int64]bool
}

// BuildProfileView computes, for each deduplication group, the single representative
// stream visible to the profile (primary_stream_id if visible, otherwise the highest-priority
// visible member) and marks all other members of the group as suppressed.
func BuildProfileView(groups []catalog.ChannelGroup, visibleStreams []catalog.Stream, favoriteIDs map[int64]bool) ProfileView {
	pv := ProfileView{
		Suppressed:   make(map[int64]bool),
		RepFavorites: make(map[int64]bool),
	}
	if len(groups) == 0 || len(visibleStreams) == 0 {
		return pv
	}

	visible := make(map[int64]bool, len(visibleStreams))
	favs := make(map[int64]bool, len(favoriteIDs))
	for id, ok := range favoriteIDs {
		if ok {
			favs[id] = true
		}
	}
	for _, st := range visibleStreams {
		visible[st.ID] = true
		if st.Favorite {
			favs[st.ID] = true
		}
	}

	for _, g := range groups {
		var repID int64
		if visible[g.PrimaryStreamID] {
			repID = g.PrimaryStreamID
		} else {
			for _, m := range g.Members {
				if visible[m.StreamID] {
					repID = m.StreamID
					break
				}
			}
		}
		if repID == 0 {
			continue
		}
		hasFav := false
		for _, m := range g.Members {
			if favs[m.StreamID] {
				hasFav = true
			}
			if m.StreamID != repID {
				pv.Suppressed[m.StreamID] = true
			}
		}
		if hasFav {
			pv.RepFavorites[repID] = true
		}
	}
	return pv
}

type candidateItem struct {
	member catalog.ChannelGroupMember
	stream catalog.Stream
}

// OrderCandidates orders the active streams belonging to grp for live failover resolution.
// The returned slice is never empty and always contains primary.
func OrderCandidates(
	primary catalog.Stream,
	grp *catalog.ChannelGroup,
	activeByID map[int64]catalog.Stream,
	settings catalog.DedupSettings,
	capable4K bool,
) []catalog.Stream {
	if grp == nil || len(grp.Members) == 0 {
		return []catalog.Stream{primary}
	}

	items := make([]candidateItem, 0, len(grp.Members))
	hasManual := grp.Manual
	for _, m := range grp.Members {
		st, ok := activeByID[m.StreamID]
		if !ok || st.RemovedAt != nil {
			continue
		}
		if m.ManualOrder {
			hasManual = true
		}
		items = append(items, candidateItem{member: m, stream: st})
	}
	if len(items) == 0 {
		return []catalog.Stream{primary}
	}

	if hasManual {
		slices.SortStableFunc(items, func(a, b candidateItem) int {
			if !capable4K {
				a4K := a.member.Quality == catalog.Quality4K
				b4K := b.member.Quality == catalog.Quality4K
				if a4K != b4K {
					if a4K {
						return 1
					}
					return -1
				}
			}
			return cmp.Compare(a.member.Priority, b.member.Priority)
		})
	} else {
		want4K := settings.MergeQualities && settings.Prefer4K && capable4K
		slices.SortStableFunc(items, func(a, b candidateItem) int {
			ra := runtimeQualityRank(a.member.Quality, want4K, capable4K)
			rb := runtimeQualityRank(b.member.Quality, want4K, capable4K)
			if c := cmp.Compare(ra, rb); c != 0 {
				return c
			}
			if a.stream.Hidden != b.stream.Hidden {
				if !a.stream.Hidden {
					return -1
				}
				return 1
			}
			if c := cmp.Compare(a.stream.ListID, b.stream.ListID); c != 0 {
				return c
			}
			return cmp.Compare(a.stream.ID, b.stream.ID)
		})
	}

	out := make([]catalog.Stream, 0, len(items)+1)
	seenPrimary := false
	for _, it := range items {
		if it.stream.ID == primary.ID {
			seenPrimary = true
		}
		out = append(out, it.stream)
	}
	if !seenPrimary {
		out = append(out, primary)
	}
	return out
}

func runtimeQualityRank(q catalog.QualityTier, want4K, capable4K bool) int {
	if !capable4K {
		// Non-4K clients prefer FHD > HD > SD > unknown, keeping 4K only as last resort.
		switch q {
		case catalog.QualityFHD:
			return 0
		case catalog.QualityHD:
			return 1
		case catalog.QualitySD:
			return 2
		case catalog.QualityUnknown:
			return 3
		case catalog.Quality4K:
			return 4
		default:
			return 3
		}
	}
	return QualityRank(q, want4K)
}

// CanonicalLive maps a live stream that belongs to a deduplication group to the group's primary stream,
// when deduplication is enabled and the primary is visible to the caller. Every client that opens any copy
// of a channel thus joins the same live session (one upstream connection), even with an old favourite that
// still points to a secondary copy. Otherwise s is returned unchanged.
func CanonicalLive(ctx context.Context, st *store.Store, s catalog.Stream, visible func(catalog.Stream) bool) catalog.Stream {
	if st == nil || s.Kind != catalog.KindLive {
		return s
	}
	ds, err := st.GetDedupSettings(ctx)
	if err != nil || !ds.Enabled {
		return s
	}
	g, err := st.GroupForStream(ctx, s.ID)
	if err != nil || g == nil || g.PrimaryStreamID == 0 || g.PrimaryStreamID == s.ID {
		return s
	}
	p, err := st.GetStream(ctx, g.PrimaryStreamID)
	if err != nil || p.Kind != catalog.KindLive || (visible != nil && !visible(p)) {
		return s
	}
	return p
}
