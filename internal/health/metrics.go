package health

import (
	"context"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/epg"
	"github.com/gnespolino/iptv-proxy/internal/live"
	"github.com/gnespolino/iptv-proxy/internal/slots"
	catalogsync "github.com/gnespolino/iptv-proxy/internal/sync"
	"github.com/gnespolino/iptv-proxy/internal/vod"
)

// Sources supplies runtime components scraped on demand when /metrics is requested.
type Sources struct {
	Live    *live.Engine
	Arbiter *slots.Arbiter
	VOD     *vod.Cache
	Sync    *catalogsync.Syncer
	EPG     *epg.Refresher
}

// AttachSources wires the runtime components used by the Prometheus collector.
func (r *Recorder) AttachSources(src Sources) {
	r.mu.Lock()
	r.sources = src
	r.mu.Unlock()
}

// RecordVODHit increments iptvp_vod_hits_total when a VOD request is served from cache.
func (r *Recorder) RecordVODHit() {
	r.vodHits.Inc()
}

// RecordVODUpstreamBytes adds n bytes to iptvp_vod_upstream_bytes_total.
func (r *Recorder) RecordVODUpstreamBytes(n int64) {
	if n > 0 {
		r.vodUpstreamBytes.Add(float64(n))
	}
}

type stateCollector struct {
	r *Recorder

	liveSessions        *prometheus.Desc
	liveSubscribers     *prometheus.Desc
	slotsCapacity       *prometheus.Desc
	slotsInUse          *prometheus.Desc
	providerActiveConns *prometheus.Desc
	vodCacheBytes       *prometheus.Desc
	vodCacheMaxBytes    *prometheus.Desc
	syncLastSuccess     *prometheus.Desc
	epgLastSuccess      *prometheus.Desc
}

func newStateCollector(r *Recorder) *stateCollector {
	return &stateCollector{
		r: r,
		liveSessions: prometheus.NewDesc(
			"iptvp_live_sessions",
			"Number of currently active live upstream sessions.",
			nil, nil,
		),
		liveSubscribers: prometheus.NewDesc(
			"iptvp_live_subscribers",
			"Total number of currently connected live stream subscribers.",
			nil, nil,
		),
		slotsCapacity: prometheus.NewDesc(
			"iptvp_slots_capacity",
			"Configured upstream connection capacity for each list.",
			[]string{"list"}, nil,
		),
		slotsInUse: prometheus.NewDesc(
			"iptvp_slots_in_use",
			"Upstream connection slots currently held per list and priority.",
			[]string{"list", "priority"}, nil,
		),
		providerActiveConns: prometheus.NewDesc(
			"iptvp_provider_active_conns",
			"Provider-reported active connections from the latest synced AccountInfo.",
			[]string{"list"}, nil,
		),
		vodCacheBytes: prometheus.NewDesc(
			"iptvp_vod_cache_bytes",
			"Current bytes stored in the local VOD cache.",
			nil, nil,
		),
		vodCacheMaxBytes: prometheus.NewDesc(
			"iptvp_vod_cache_max_bytes",
			"Configured maximum byte quota of the local VOD cache.",
			nil, nil,
		),
		syncLastSuccess: prometheus.NewDesc(
			"iptvp_sync_last_success_timestamp",
			"Unix timestamp (seconds) of the last successful catalog sync per list.",
			[]string{"list"}, nil,
		),
		epgLastSuccess: prometheus.NewDesc(
			"iptvp_epg_last_success_timestamp",
			"Unix timestamp (seconds) of the last successful EPG refresh per list.",
			[]string{"list"}, nil,
		),
	}
}

func (c *stateCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.liveSessions
	ch <- c.liveSubscribers
	ch <- c.slotsCapacity
	ch <- c.slotsInUse
	ch <- c.providerActiveConns
	ch <- c.vodCacheBytes
	ch <- c.vodCacheMaxBytes
	ch <- c.syncLastSuccess
	ch <- c.epgLastSuccess
}

func (c *stateCollector) Collect(ch chan<- prometheus.Metric) {
	c.r.mu.Lock()
	src := c.r.sources
	c.r.mu.Unlock()

	// Live sessions & subscribers.
	var sessionCount, subCount int
	if src.Live != nil {
		sessions := src.Live.Sessions()
		sessionCount = len(sessions)
		for _, s := range sessions {
			subCount += len(s.Subscribers)
		}
	} else {
		sessionCount = c.r.activeSessionCount()
	}
	ch <- prometheus.MustNewConstMetric(c.liveSessions, prometheus.GaugeValue, float64(sessionCount))
	ch <- prometheus.MustNewConstMetric(c.liveSubscribers, prometheus.GaugeValue, float64(subCount))

	// VOD cache usage.
	var vodUsed, vodMax int64
	if src.VOD != nil {
		vodUsed, vodMax = src.VOD.Usage()
	}
	ch <- prometheus.MustNewConstMetric(c.vodCacheBytes, prometheus.GaugeValue, float64(vodUsed))
	ch <- prometheus.MustNewConstMetric(c.vodCacheMaxBytes, prometheus.GaugeValue, float64(vodMax))

	// Gather known lists from store and arbiter.
	listNames := make(map[catalog.ListID]string)
	storeSyncTS := make(map[catalog.ListID]time.Time)
	if c.r.st != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if lists, err := c.r.st.Lists(ctx); err == nil {
			for _, l := range lists {
				listNames[l.ID] = formatListLabel(l.ID, l.Name)
				if !l.SyncedAt.IsZero() && l.LastError == "" {
					storeSyncTS[l.ID] = l.SyncedAt
				}
			}
		}
		cancel()
	}

	var slotSnap map[catalog.ListID][]slots.Holder
	if src.Arbiter != nil {
		slotSnap = src.Arbiter.Snapshot()
		for id := range slotSnap {
			if _, ok := listNames[id]; !ok {
				listNames[id] = formatListLabel(id, "")
			}
		}
	}

	syncStatusByID := make(map[catalog.ListID]catalogsync.ListStatus)
	if src.Sync != nil {
		for _, st := range src.Sync.Status() {
			syncStatusByID[st.ListID] = st
			if _, ok := listNames[st.ListID]; !ok {
				listNames[st.ListID] = formatListLabel(st.ListID, "")
			}
		}
	}

	epgStatusByID := make(map[catalog.ListID]epg.ListStatus)
	if src.EPG != nil {
		for _, st := range src.EPG.Status() {
			epgStatusByID[st.ListID] = st
			if _, ok := listNames[st.ListID]; !ok {
				listNames[st.ListID] = formatListLabel(st.ListID, "")
			}
		}
	}

	// Ensure unique Prometheus label values if two lists happen to share a name.
	seenLabels := make(map[string]bool, len(listNames))
	uniqueLabel := func(id catalog.ListID) string {
		lbl := listNames[id]
		if !seenLabels[lbl] {
			seenLabels[lbl] = true
			return lbl
		}
		alt := fmt.Sprintf("%s (%d)", lbl, id)
		seenLabels[alt] = true
		return alt
	}

	for id := range listNames {
		lbl := uniqueLabel(id)

		// Slots capacity & in-use by priority.
		var capVal int
		if src.Arbiter != nil {
			capVal = src.Arbiter.Capacity(id)
		}
		ch <- prometheus.MustNewConstMetric(c.slotsCapacity, prometheus.GaugeValue, float64(capVal), lbl)

		var inUseInteractive, inUseBackground int
		for _, h := range slotSnap[id] {
			switch h.Priority {
			case slots.Interactive:
				inUseInteractive++
			case slots.Background:
				inUseBackground++
			}
		}
		ch <- prometheus.MustNewConstMetric(c.slotsInUse, prometheus.GaugeValue, float64(inUseInteractive), lbl, slots.Interactive.String())
		ch <- prometheus.MustNewConstMetric(c.slotsInUse, prometheus.GaugeValue, float64(inUseBackground), lbl, slots.Background.String())

		// Provider active connections & sync last success timestamp.
		var activeConns int
		var syncTS time.Time
		if ts, ok := storeSyncTS[id]; ok {
			syncTS = ts
		}
		if st, ok := syncStatusByID[id]; ok {
			if st.Account != nil {
				activeConns = st.Account.ActiveConns
			}
			if !st.LastRun.IsZero() && st.LastError == "" && st.LastRun.After(syncTS) {
				syncTS = st.LastRun
			}
		}
		// Remember the last known successful sync timestamp even if a subsequent sync fails.
		c.r.mu.Lock()
		if !syncTS.IsZero() && syncTS.After(c.r.lastSyncSuccess[id]) {
			c.r.lastSyncSuccess[id] = syncTS
		} else if prev := c.r.lastSyncSuccess[id]; !prev.IsZero() {
			syncTS = prev
		}
		c.r.mu.Unlock()

		ch <- prometheus.MustNewConstMetric(c.providerActiveConns, prometheus.GaugeValue, float64(activeConns), lbl)
		var syncUnix float64
		if !syncTS.IsZero() {
			syncUnix = float64(syncTS.Unix())
		}
		ch <- prometheus.MustNewConstMetric(c.syncLastSuccess, prometheus.GaugeValue, syncUnix, lbl)

		// EPG last success timestamp.
		var epgUnix float64
		if st, ok := epgStatusByID[id]; ok && !st.UpdatedAt.IsZero() {
			epgUnix = float64(st.UpdatedAt.Unix())
		}
		ch <- prometheus.MustNewConstMetric(c.epgLastSuccess, prometheus.GaugeValue, epgUnix, lbl)
	}
}
