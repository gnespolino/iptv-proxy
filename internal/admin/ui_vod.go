package admin

import (
	"cmp"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/gnespolino/iptv-proxy/internal/catalog"
	"github.com/gnespolino/iptv-proxy/internal/vod"
)

type vodEntryView struct {
	Entry       vod.Entry
	KindLabel   string
	ProgressPct int
}

type vodPanelData struct {
	Flash     string
	FlashKind string
	UsedBytes int64
	MaxBytes  int64
	Entries   []vodEntryView
}

type vodPageData struct {
	pageMeta
	Panel vodPanelData
}

func (u *uiHandler) handleVODPage(w http.ResponseWriter, r *http.Request) {
	u.render(w, "vod_page", vodPageData{
		pageMeta: pageMeta{
			Title:     "Film in cache",
			Nav:       "vod",
			Version:   u.version,
			PlayerURL: u.playerURL,
		},
		Panel: u.buildVODPanel("", ""),
	})
}

func (u *uiHandler) handleUIVODList(w http.ResponseWriter, _ *http.Request) {
	u.render(w, "vod_panel", u.buildVODPanel("", ""))
}

func (u *uiHandler) buildVODPanel(flash, flashKind string) vodPanelData {
	var used, maxBytes int64
	var entries []vod.Entry
	if u.c.VODCache != nil {
		used, maxBytes = u.c.VODCache.Usage()
		entries = u.c.VODCache.Entries()
	}

	slices.SortFunc(entries, func(a, b vod.Entry) int {
		// Active/queued downloads first, then newest access.
		if a.State != b.State {
			if a.State == "downloading" {
				return -1
			}
			if b.State == "downloading" {
				return 1
			}
		}
		if !a.LastAccess.Equal(b.LastAccess) {
			return b.LastAccess.Compare(a.LastAccess)
		}
		return cmp.Compare(a.Item.Title, b.Item.Title)
	})

	views := make([]vodEntryView, len(entries))
	for i, e := range entries {
		pct := 0
		if e.Complete {
			pct = 100
		} else if e.Size > 0 {
			pct = calcPct(e.Downloaded, e.Size)
		}
		kl := "Film"
		if e.Item.Kind == catalog.KindSeries {
			kl = "Episodio"
		}
		views[i] = vodEntryView{
			Entry:       e,
			KindLabel:   kl,
			ProgressPct: pct,
		}
	}

	return vodPanelData{
		Flash:     flash,
		FlashKind: flashKind,
		UsedBytes: used,
		MaxBytes:  maxBytes,
		Entries:   views,
	}
}

func (u *uiHandler) handleUIVODExpiry(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if key == "" {
		u.writeFlashError(w, r, http.StatusBadRequest, "chiave VOD non valida")
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	ext := strings.TrimSpace(r.FormValue("extend"))
	if ext == "never" {
		if err := u.c.VODCache.SetExpiry(key, nil); err != nil {
			u.writeMappedUIError(w, r, err)
			return
		}
		u.render(w, "vod_panel", u.buildVODPanel("Scadenza rimossa (mai).", "ok"))
		return
	}
	hours, err := strconv.ParseFloat(ext, 64)
	if err != nil || hours <= 0 {
		u.writeFlashError(w, r, http.StatusBadRequest, "proroga non valida")
		return
	}
	if _, err := u.a.extendVODExpiry(key, hours); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "vod_panel", u.buildVODPanel("Scadenza prorogata.", "ok"))
}

func (u *uiHandler) handleUIVODPin(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if key == "" {
		u.writeFlashError(w, r, http.StatusBadRequest, "chiave VOD non valida")
		return
	}
	if err := u.parseForm(w, r); err != nil {
		u.writeFlashError(w, r, http.StatusBadRequest, "dati form non validi")
		return
	}
	pinned, ok := parseFormBool(r.FormValue("pinned"))
	if !ok {
		u.writeFlashError(w, r, http.StatusBadRequest, "valore pin non valido")
		return
	}
	if err := u.c.VODCache.Pin(key, pinned); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	msg := "Elemento fissato in cache."
	if !pinned {
		msg = "Elemento sbloccato."
	}
	u.render(w, "vod_panel", u.buildVODPanel(msg, "ok"))
}

func (u *uiHandler) handleUIVODDelete(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if key == "" {
		u.writeFlashError(w, r, http.StatusBadRequest, "chiave VOD non valida")
		return
	}
	if err := u.c.VODCache.Delete(key); err != nil {
		u.writeMappedUIError(w, r, err)
		return
	}
	u.render(w, "vod_panel", u.buildVODPanel("Elemento eliminato dalla cache.", "ok"))
}
