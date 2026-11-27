package admin

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	defaultHealthDays = 7
	maxHealthDays     = 90
)

type channelHealthDTO struct {
	StreamID       int64   `json:"stream_id"`
	Name           string  `json:"name"`
	Sessions       int     `json:"sessions"`
	Hours          float64 `json:"hours"`
	ZeroSecondsPct float64 `json:"zero_seconds_pct"`
	MaxGapSeconds  float64 `json:"max_gap_seconds"`
	ReconnectsPerH float64 `json:"reconnects_per_hour"`
	Score          string  `json:"score"`
}

func (a *api) handleHealth(w http.ResponseWriter, r *http.Request) {
	days := defaultHealthDays
	if raw := strings.TrimSpace(r.URL.Query().Get("days")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 || v > maxHealthDays {
			writeError(w, http.StatusBadRequest, "days must be an integer between 1 and 90")
			return
		}
		days = v
	}

	if a.c == nil || a.c.Health == nil {
		writeJSON(w, http.StatusOK, []channelHealthDTO{})
		return
	}

	since := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
	rows, err := a.c.Health.Summary(r.Context(), since)
	if err != nil {
		a.writeMappedError(w, err)
		return
	}

	out := make([]channelHealthDTO, len(rows))
	for i, h := range rows {
		out[i] = channelHealthDTO{
			StreamID:       h.StreamID,
			Name:           h.Name,
			Sessions:       h.Sessions,
			Hours:          h.Hours,
			ZeroSecondsPct: h.ZeroSecondsPct,
			MaxGapSeconds:  h.MaxGap.Seconds(),
			ReconnectsPerH: h.ReconnectsPerH,
			Score:          h.Score,
		}
	}
	writeJSON(w, http.StatusOK, out)
}
