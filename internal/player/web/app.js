// iptv-proxy dedicated web player (/watch).
// Vanilla JS + embedded mpegts.min.js; zero CDN, zero build step.
(function () {
  "use strict";

  var VIEW_KEY = "iptvp.player.view";
  var PAGE_SIZE = 100;

  var state = {
    profile: null,
    section: "live", // favorites | live | movie | series | search
    categories: [],
    categoryId: 0,
    items: [],
    total: 0,
    offset: 0,
    searchQuery: "",
    viewMode: "grid", // grid | list (for movies/series; live defaults to list)
    mpegtsPlayer: null,
    current: null, // {kind, id, name, favorite, epg, seriesId, episodes, epIndex}
    activeSeries: null,
    activeSeason: 0,
    capable4K: false,
    epgTimer: null,
    meTimer: null,
    searchTimer: null,
    toastTimer: null
  };

  function $(id) { return document.getElementById(id); }

  function detectCapable4K() {
    var hasHEVC = false;
    if (window.MediaSource && typeof window.MediaSource.isTypeSupported === "function") {
      var codecs = [
        'video/mp4; codecs="hvc1.1.6.L120.90"',
        'video/mp4; codecs="hev1.1.6.L120.90"',
        'video/mp4; codecs="hvc1.1.6.L93.B0"',
        'video/mp4; codecs="hev1.1.6.L93.B0"'
      ];
      for (var i = 0; i < codecs.length; i++) {
        try {
          if (window.MediaSource.isTypeSupported(codecs[i])) {
            hasHEVC = true;
            break;
          }
        } catch (e) { /* ignore */ }
      }
    }
    var sw = (window.screen && window.screen.width) || 0;
    var sh = (window.screen && window.screen.height) || 0;
    var dpr = window.devicePixelRatio || 1;
    var effectiveMax = Math.max(sw, sh) * dpr;
    return hasHEVC && effectiveMax >= 3840;
  }

  function toast(msg) {
    var el = $("toast");
    if (!el) return;
    el.textContent = msg;
    el.hidden = false;
    clearTimeout(state.toastTimer);
    state.toastTimer = setTimeout(function () { el.hidden = true; }, 2600);
  }

  function api(path, opts) {
    var cfg = Object.assign({ credentials: "same-origin", headers: {} }, opts || {});
    if (cfg.body && typeof cfg.body === "object") {
      cfg.headers["Content-Type"] = "application/json";
      cfg.body = JSON.stringify(cfg.body);
    }
    return fetch(path, cfg).then(function (resp) {
      return resp.text().then(function (text) {
        var data = null;
        try { data = text ? JSON.parse(text) : null; } catch (e) { data = { error: text }; }
        if (!resp.ok) {
          var err = new Error((data && data.error) || ("Errore " + resp.status));
          err.status = resp.status;
          err.data = data;
          throw err;
        }
        return data;
      });
    });
  }

  function fmtHM(iso) {
    if (!iso) return "";
    var d = new Date(iso);
    if (isNaN(d.getTime())) return "";
    return d.toLocaleTimeString("it-IT", { hour: "2-digit", minute: "2-digit" });
  }

  function initials(name) {
    var s = (name || "").trim().replace(/^[^\p{L}\p{N}]+/u, "");
    return s ? s.charAt(0).toUpperCase() : "·";
  }

  function readSavedView() {
    try {
      var v = localStorage.getItem(VIEW_KEY);
      if (v === "grid" || v === "list") return v;
    } catch (e) { /* ignore */ }
    return "grid";
  }

  function saveView(v) {
    try { localStorage.setItem(VIEW_KEY, v); } catch (e) { /* ignore */ }
  }

  // ---------- Auth ----------

  function showLogin(msg) {
    stopPlayback();
    clearInterval(state.epgTimer);
    clearInterval(state.meTimer);
    state.profile = null;
    $("app-view").hidden = true;
    $("login-view").hidden = false;
    var err = $("login-error");
    if (msg) {
      err.textContent = msg;
      err.hidden = false;
    } else {
      err.hidden = true;
    }
    $("login-user").focus();
  }

  function showApp(me) {
    state.profile = me.profile;
    $("login-view").hidden = true;
    $("app-view").hidden = false;
    $("profile-name").textContent = me.profile.name || me.profile.username;
    renderSlots(me.slots);
    clearInterval(state.meTimer);
    state.meTimer = setInterval(refreshMe, 15000);
    clearInterval(state.epgTimer);
    state.epgTimer = setInterval(refreshVisibleEPG, 60000);
    switchSection("live");
  }

  function refreshMe() {
    if (!state.profile) return;
    api("/api/client/v1/me").then(function (me) {
      renderSlots(me.slots);
    }).catch(function (err) {
      if (err.status === 401) showLogin("Sessione scaduta. Accedi nuovamente.");
    });
  }

  function renderSlots(slots) {
    var pill = $("slot-pill");
    var txt = $("slot-text");
    if (!pill || !txt || !slots) return;
    pill.classList.toggle("on-air", Boolean(slots.on_air));
    txt.textContent = slots.on_air ? ("In onda: " + slots.summary) : "Connessione libera";
    pill.title = txt.textContent;
  }

  function onLoginSubmit(ev) {
    ev.preventDefault();
    var user = $("login-user").value.trim();
    var pass = $("login-pass").value;
    var errBox = $("login-error");
    var btn = $("login-submit");
    errBox.hidden = true;
    btn.disabled = true;

    api("/api/client/v1/login", { method: "POST", body: { username: user, password: pass } })
      .then(function () {
        $("login-pass").value = "";
        return api("/api/client/v1/me");
      })
      .then(showApp)
      .catch(function (err) {
        if (err.status === 429) {
          errBox.textContent = "Troppi tentativi falliti. Riprova tra un minuto.";
        } else if (err.status === 401) {
          errBox.textContent = "Utente o password non validi.";
        } else {
          errBox.textContent = err.message || "Errore durante l'accesso.";
        }
        errBox.hidden = false;
      })
      .finally(function () { btn.disabled = false; });
  }

  function onLogout() {
    api("/api/client/v1/logout", { method: "POST" }).catch(function () { /* ignore */ })
      .finally(function () { showLogin(""); });
  }

  // ---------- Navigation & Catalog ----------

  function setNavActive(sec) {
    document.querySelectorAll(".nav-tab").forEach(function (btn) {
      btn.classList.toggle("is-active", btn.getAttribute("data-section") === sec);
    });
  }

  function updateViewToggle() {
    var show = state.section === "movie" || state.section === "series" || state.section === "favorites" || state.section === "search";
    $("view-toggle").hidden = !show;
    document.querySelectorAll("#view-toggle [data-view]").forEach(function (b) {
      b.setAttribute("aria-pressed", b.getAttribute("data-view") === state.viewMode ? "true" : "false");
    });
  }

  function switchSection(sec) {
    state.section = sec;
    state.categoryId = 0;
    state.offset = 0;
    state.items = [];
    state.total = 0;
    if (sec !== "search") {
      state.searchQuery = "";
      $("search-input").value = "";
    }
    closeSeriesPanel();
    setNavActive(sec);
    updateViewToggle();

    var hasSidebar = sec === "live" || sec === "movie" || sec === "series";
    document.querySelector(".workspace").classList.toggle("no-sidebar", !hasSidebar);
    $("player-stage").classList.toggle("is-sticky", sec === "live");

    if (sec === "favorites") {
      $("catalog-heading").textContent = "Preferiti";
      loadFavorites();
      return;
    }
    if (sec === "search") {
      $("catalog-heading").textContent = 'Risultati per "' + state.searchQuery + '"';
      loadSearch(false);
      return;
    }

    var labels = { live: "TV Live", movie: "Film", series: "Serie" };
    $("catalog-heading").textContent = labels[sec] || "";
    $("cat-filter").value = "";
    loadCategories(sec);
  }

  function loadCategories(kind) {
    var list = $("cat-list");
    list.innerHTML = '<li class="muted" style="padding:10px">Caricamento…</li>';
    api("/api/client/v1/categories?kind=" + encodeURIComponent(kind)).then(function (data) {
      if (state.section !== kind) return;
      state.categories = data.categories || [];
      renderCategories();
      loadItems(false);
    }).catch(function (err) {
      if (err.status === 401) { showLogin("Sessione scaduta."); return; }
      list.innerHTML = '<li class="muted" style="padding:10px">Errore caricamento categorie</li>';
    });
  }

  function renderCategories() {
    var list = $("cat-list");
    var q = $("cat-filter").value.trim().toLowerCase();
    list.innerHTML = "";

    var allLi = document.createElement("li");
    var allBtn = document.createElement("button");
    allBtn.type = "button";
    allBtn.className = "cat-btn" + (state.categoryId === 0 ? " is-active" : "");
    allBtn.innerHTML = '<span class="cat-name">Tutte le categorie</span>';
    allBtn.onclick = function () { selectCategory(0); };
    allLi.appendChild(allBtn);
    list.appendChild(allLi);

    state.categories.forEach(function (c) {
      if (q && c.name.toLowerCase().indexOf(q) < 0) return;
      var li = document.createElement("li");
      var btn = document.createElement("button");
      btn.type = "button";
      btn.className = "cat-btn" + (state.categoryId === c.id ? " is-active" : "");
      var nameSpan = document.createElement("span");
      nameSpan.className = "cat-name";
      nameSpan.textContent = c.name;
      var countSpan = document.createElement("span");
      countSpan.className = "cat-count";
      countSpan.textContent = String(c.count || 0);
      btn.appendChild(nameSpan);
      btn.appendChild(countSpan);
      btn.onclick = function () { selectCategory(c.id); };
      li.appendChild(btn);
      list.appendChild(li);
    });
  }

  function selectCategory(id) {
    state.categoryId = id;
    state.offset = 0;
    state.items = [];
    closeSeriesPanel();
    renderCategories();
    $("sidebar").classList.remove("is-open");
    loadItems(false);
  }

  function loadItems(append) {
    var sec = state.section;
    var container = $("items-container");
    if (!append) {
      state.offset = 0;
      state.items = [];
      container.innerHTML = '<div class="empty-state">Caricamento…</div>';
    }
    var params = new URLSearchParams();
    params.set("limit", String(PAGE_SIZE));
    params.set("offset", String(state.offset));
    if (state.categoryId > 0) params.set("category_id", String(state.categoryId));

    var url;
    if (sec === "series") {
      url = "/api/client/v1/series?" + params.toString();
    } else {
      params.set("kind", sec);
      url = "/api/client/v1/streams?" + params.toString();
    }

    api(url).then(function (data) {
      if (state.section !== sec) return;
      var batch = (data.items || []).map(function (it) {
        if (sec === "series") it.kind = "series";
        return it;
      });
      state.items = append ? state.items.concat(batch) : batch;
      state.total = data.total || state.items.length;
      state.offset = state.items.length;
      renderItems();
    }).catch(function (err) {
      if (err.status === 401) { showLogin("Sessione scaduta."); return; }
      container.innerHTML = '<div class="empty-state">Errore nel caricamento del catalogo.</div>';
    });
  }

  function loadFavorites() {
    var container = $("items-container");
    container.innerHTML = '<div class="empty-state">Caricamento preferiti…</div>';
    Promise.all([
      api("/api/client/v1/streams?kind=live&favorites=1&limit=200"),
      api("/api/client/v1/streams?kind=movie&favorites=1&limit=200"),
      api("/api/client/v1/series?favorites=1&limit=200")
    ]).then(function (results) {
      if (state.section !== "favorites") return;
      var live = results[0].items || [];
      var movies = results[1].items || [];
      var series = (results[2].items || []).map(function (s) { s.kind = "series"; return s; });
      state.items = live.concat(movies, series);
      state.total = state.items.length;
      renderItems();
    }).catch(function (err) {
      if (err.status === 401) { showLogin("Sessione scaduta."); return; }
      container.innerHTML = '<div class="empty-state">Errore nel caricamento dei preferiti.</div>';
    });
  }

  function loadSearch(append) {
    var q = state.searchQuery;
    var container = $("items-container");
    if (!append) {
      state.offset = 0;
      state.items = [];
      container.innerHTML = '<div class="empty-state">Ricerca in corso…</div>';
    }
    var params = new URLSearchParams({ q: q, limit: "60", offset: String(state.offset) });
    api("/api/client/v1/search?" + params.toString()).then(function (data) {
      if (state.section !== "search" || state.searchQuery !== q) return;
      var batch = data.items || [];
      state.items = append ? state.items.concat(batch) : batch;
      state.total = data.total || state.items.length;
      state.offset = state.items.length;
      renderItems();
    }).catch(function (err) {
      if (err.status === 401) { showLogin("Sessione scaduta."); return; }
      container.innerHTML = '<div class="empty-state">Errore nella ricerca.</div>';
    });
  }

  function effectiveView() {
    if (state.section === "live") return "list";
    return state.viewMode;
  }

  function renderItems() {
    var container = $("items-container");
    var mode = effectiveView();
    container.className = "items-container view-" + mode + (state.section === "live" ? " is-live-grid" : "");
    $("catalog-count").textContent = state.total + (state.total === 1 ? " elemento" : " elementi");

    if (!state.items.length) {
      container.innerHTML = '<div class="empty-state">Nessun elemento disponibile.</div>';
      $("load-more-wrap").hidden = true;
      return;
    }

    var frag = document.createDocumentFragment();
    state.items.forEach(function (item) {
      frag.appendChild(buildItemCard(item, mode));
    });
    container.innerHTML = "";
    container.appendChild(frag);
    $("load-more-wrap").hidden = state.items.length >= state.total;
  }

  function buildItemCard(item, mode) {
    var kind = item.kind || state.section;
    var card = document.createElement("div");
    card.className = "item-card";
    card.setAttribute("data-item-key", kind + ":" + item.id);
    if (state.current && state.current.kind === kind && state.current.id === item.id) {
      card.classList.add("is-playing");
    }

    var imgUrl = item.logo || item.cover || "";
    var isPoster = kind === "movie" || kind === "series";

    var makeThumb = function () {
      if (imgUrl) {
        var img = document.createElement("img");
        img.className = "item-thumb" + (isPoster ? " is-poster" : "");
        img.loading = "lazy";
        img.alt = "";
        img.src = imgUrl;
        img.onerror = function () {
          var ph = document.createElement("span");
          ph.className = "item-placeholder";
          ph.textContent = initials(item.name);
          img.replaceWith(ph);
        };
        return img;
      }
      var ph = document.createElement("span");
      ph.className = "item-placeholder";
      ph.textContent = initials(item.name);
      return ph;
    };

    var favBtn = document.createElement("button");
    favBtn.type = "button";
    favBtn.className = "icon-btn" + (item.favorite ? " is-fav" : "") + (mode === "grid" ? " item-fav-float" : "");
    favBtn.title = item.favorite ? "Rimuovi dai preferiti" : "Aggiungi ai preferiti";
    favBtn.setAttribute("aria-label", favBtn.title);
    favBtn.innerHTML = '<svg class="icon"><use href="' + (item.favorite ? "#i-star-on" : "#i-star") + '"/></svg>';
    favBtn.onclick = function (ev) {
      ev.stopPropagation();
      toggleFavorite(kind, item.id, !item.favorite, item);
    };

    var subText = "";
    if (kind === "live" && item.epg && item.epg.now) {
      subText = fmtHM(item.epg.now.start) + " " + item.epg.now.title;
      if (item.epg.next) subText += " · Poi: " + item.epg.next.title;
    } else if (state.section === "favorites" || state.section === "search") {
      subText = kind === "live" ? "TV Live" : (kind === "movie" ? "Film" : "Serie");
    }

    if (mode === "grid") {
      var media = document.createElement("div");
      media.className = "item-media";
      media.appendChild(makeThumb());
      media.appendChild(favBtn);
      card.appendChild(media);

      var body = document.createElement("div");
      body.className = "item-body";
      var nm = document.createElement("div");
      nm.className = "item-name";
      nm.textContent = item.name;
      body.appendChild(nm);
      if (subText) {
        var sb = document.createElement("div");
        sb.className = "item-sub";
        sb.textContent = subText;
        body.appendChild(sb);
      }
      card.appendChild(body);
    } else {
      card.appendChild(makeThumb());
      var lbody = document.createElement("div");
      lbody.className = "item-body";
      var lnm = document.createElement("div");
      lnm.className = "item-name";
      if (state.section === "favorites" || state.section === "search") {
        var pill = document.createElement("span");
        pill.className = "kind-pill";
        pill.textContent = kind === "live" ? "LIVE" : (kind === "movie" ? "FILM" : "SERIE");
        lnm.appendChild(pill);
      }
      lnm.appendChild(document.createTextNode(item.name));
      lbody.appendChild(lnm);
      if (subText) {
        var lsb = document.createElement("div");
        lsb.className = "item-sub";
        lsb.setAttribute("data-epg-sub", String(item.id));
        lsb.textContent = subText;
        lbody.appendChild(lsb);
      }
      card.appendChild(lbody);

      var actions = document.createElement("div");
      actions.className = "item-actions";
      actions.appendChild(favBtn);
      card.appendChild(actions);
    }

    card.onclick = function () {
      if (kind === "series") {
        openSeries(item.id);
      } else if (kind === "live") {
        playLive(item);
      } else if (kind === "movie") {
        playMovie(item);
      }
    };
    return card;
  }

  function markPlayingCards() {
    document.querySelectorAll(".item-card.is-playing").forEach(function (el) { el.classList.remove("is-playing"); });
    document.querySelectorAll(".episode-btn.is-playing").forEach(function (el) { el.classList.remove("is-playing"); });
    if (!state.current) return;
    if (state.current.kind === "episode") {
      var epEl = document.querySelector('[data-ep-id="' + state.current.id + '"]');
      if (epEl) epEl.classList.add("is-playing");
    } else {
      var card = document.querySelector('[data-item-key="' + state.current.kind + ":" + state.current.id + '"]');
      if (card) card.classList.add("is-playing");
    }
  }

  // ---------- Series detail ----------

  function openSeries(seriesId) {
    var panel = $("series-panel");
    panel.hidden = false;
    $("series-title").textContent = "Caricamento…";
    $("series-meta").textContent = "";
    $("series-plot").textContent = "";
    $("series-cover").hidden = true;
    $("season-tabs").innerHTML = "";
    $("episode-list").innerHTML = '<div class="muted">Caricamento episodi…</div>';
    panel.scrollIntoView({ behavior: "smooth", block: "nearest" });

    api("/api/client/v1/series/" + encodeURIComponent(seriesId)).then(function (data) {
      state.activeSeries = data;
      var ser = data.series;
      $("series-title").textContent = ser.name;
      if (ser.cover) {
        $("series-cover").src = ser.cover;
        $("series-cover").hidden = false;
      }
      var metaParts = [];
      if (data.info && data.info.release_date) metaParts.push(data.info.release_date);
      if (data.info && data.info.genre) metaParts.push(data.info.genre);
      if (data.info && data.info.rating) metaParts.push("★ " + data.info.rating);
      $("series-meta").textContent = metaParts.join(" · ");
      $("series-plot").textContent = (data.info && data.info.plot) || "";
      updateSeriesFavButton(ser.favorite);

      var seasons = data.seasons || [];
      if (!seasons.length) {
        $("season-tabs").innerHTML = "";
        $("episode-list").innerHTML = '<div class="muted">Nessun episodio disponibile.</div>';
        return;
      }
      state.activeSeason = seasons[0].season;
      renderSeasons();
    }).catch(function (err) {
      if (err.status === 401) { showLogin("Sessione scaduta."); return; }
      $("episode-list").innerHTML = '<div class="muted">Errore caricamento serie.</div>';
    });
  }

  function updateSeriesFavButton(fav) {
    var btn = $("btn-series-fav");
    btn.classList.toggle("is-fav", Boolean(fav));
    $("icon-series-fav").innerHTML = '<use href="' + (fav ? "#i-star-on" : "#i-star") + '"/>';
  }

  function closeSeriesPanel() {
    state.activeSeries = null;
    $("series-panel").hidden = true;
  }

  function renderSeasons() {
    var data = state.activeSeries;
    if (!data) return;
    var tabs = $("season-tabs");
    var epList = $("episode-list");
    tabs.innerHTML = "";
    var activeEpisodes = [];

    (data.seasons || []).forEach(function (s) {
      var b = document.createElement("button");
      b.type = "button";
      b.className = "season-tab" + (s.season === state.activeSeason ? " is-active" : "");
      b.textContent = "Stagione " + s.season;
      b.onclick = function () {
        state.activeSeason = s.season;
        renderSeasons();
      };
      tabs.appendChild(b);
      if (s.season === state.activeSeason) activeEpisodes = s.episodes || [];
    });

    epList.innerHTML = "";
    var allEps = data.episodes || [];
    activeEpisodes.forEach(function (ep) {
      var btn = document.createElement("button");
      btn.type = "button";
      btn.className = "episode-btn";
      btn.setAttribute("data-ep-id", String(ep.id));
      if (state.current && state.current.kind === "episode" && state.current.id === ep.id) {
        btn.classList.add("is-playing");
      }
      var code = "S" + String(ep.season).padStart(2, "0") + "E" + String(ep.number).padStart(2, "0");
      var cSpan = document.createElement("span");
      cSpan.className = "ep-code";
      cSpan.textContent = code;
      var tSpan = document.createElement("span");
      tSpan.className = "ep-title";
      tSpan.textContent = ep.title || ("Episodio " + ep.number);
      btn.appendChild(cSpan);
      btn.appendChild(tSpan);
      btn.onclick = function () {
        var idx = allEps.findIndex(function (x) { return x.id === ep.id; });
        playEpisode(data.series, allEps, idx);
      };
      epList.appendChild(btn);
    });
  }

  // ---------- Playback ----------

  function teardownVideo() {
    var video = $("video");
    if (state.mpegtsPlayer) {
      try {
        state.mpegtsPlayer.pause();
        state.mpegtsPlayer.unload();
        state.mpegtsPlayer.detachMediaElement();
        state.mpegtsPlayer.destroy();
      } catch (e) { /* ignore */ }
      state.mpegtsPlayer = null;
    }
    video.onerror = null;
    video.onended = null;
    video.pause();
    video.removeAttribute("src");
    video.load();
  }

  function setBanner(text, showVLC) {
    var b = $("player-banner");
    if (!text) {
      b.hidden = true;
      return;
    }
    $("player-banner-text").textContent = text;
    $("banner-copy-vlc").hidden = !showVLC;
    b.hidden = false;
  }

  function setStatus(text, cls) {
    var el = $("player-status");
    el.textContent = text || "";
    el.className = "player-status" + (cls ? " " + cls : "");
  }

  function updateControlsState() {
    var has = Boolean(state.current);
    var isLive = has && state.current.kind === "live";
    var hasNextEp = has && state.current.kind === "episode" &&
      state.current.episodes && state.current.epIndex + 1 < state.current.episodes.length;

    $("player-idle").hidden = has;
    $("live-badge").hidden = !isLive;
    $("btn-prev").hidden = !isLive;
    $("btn-next").hidden = !isLive;
    $("btn-next-ep").hidden = !hasNextEp;

    $("btn-playpause").disabled = !has;
    $("btn-mute").disabled = !has;
    $("btn-full").disabled = !has;
    $("btn-vlc").disabled = !has;
    $("btn-stop").disabled = !has;
    $("btn-fav").disabled = !has || state.current.kind === "episode";

    if (has && state.current.kind !== "episode") {
      $("btn-fav").classList.toggle("is-fav", Boolean(state.current.favorite));
      $("icon-fav").innerHTML = '<use href="' + (state.current.favorite ? "#i-star-on" : "#i-star") + '"/>';
    } else {
      $("btn-fav").classList.remove("is-fav");
      $("icon-fav").innerHTML = '<use href="#i-star"/>';
    }
  }

  function renderCurrentEPG(epg) {
    var box = $("epg-box");
    if (!epg || (!epg.now && !epg.next)) {
      box.hidden = true;
      return;
    }
    box.hidden = false;
    $("epg-now").textContent = epg.now
      ? ("In onda ora (" + fmtHM(epg.now.start) + "–" + fmtHM(epg.now.stop) + "): " + epg.now.title)
      : "";
    $("epg-next").textContent = epg.next
      ? ("A seguire (" + fmtHM(epg.next.start) + "): " + epg.next.title)
      : "";
  }

  function stopPlayback() {
    teardownVideo();
    state.current = null;
    setBanner("", false);
    setStatus("", "");
    $("now-title").textContent = "Nessun contenuto in riproduzione";
    $("epg-box").hidden = true;
    updateControlsState();
    markPlayingCards();
  }

  function explainStreamError(url, fallback) {
    fetch(url, { credentials: "same-origin", headers: { Range: "bytes=0-0" } })
      .then(function (r) {
        if (r.status === 503) {
          return r.text().then(function (t) {
            var msg = t.trim() || "Connessione occupata da un altro dispositivo";
            setStatus(msg, "is-error");
            setBanner(msg, false);
          });
        }
        if (r.status === 401) { showLogin("Sessione scaduta."); return; }
        if (r.status === 404) { setStatus("Contenuto non disponibile", "is-error"); return; }
        setStatus(fallback, "is-error");
        setBanner(fallback, true);
      })
      .catch(function () {
        setStatus(fallback, "is-error");
        setBanner(fallback, true);
      });
  }

  function playLive(item) {
    teardownVideo();
    setBanner("", false);
    state.current = { kind: "live", id: item.id, name: item.name, favorite: Boolean(item.favorite), epg: item.epg || null };
    $("now-title").textContent = item.name;
    renderCurrentEPG(item.epg);
    updateControlsState();
    markPlayingCards();

    var video = $("video");
    var url = "/api/client/v1/stream/live/" + encodeURIComponent(item.id) + "?capable_4k=" + (state.capable4K ? "1" : "0");

    if (!window.mpegts || !window.mpegts.getFeatureList().mseLivePlayback) {
      var msg = "Questo browser non supporta la riproduzione MPEG-TS live. Usa un player esterno.";
      setStatus(msg, "is-error");
      setBanner(msg, true);
      return;
    }

    setStatus("Collegamento al canale…", "");
    state.mpegtsPlayer = window.mpegts.createPlayer(
      { type: "mpegts", isLive: true, url: url },
      { enableStashBuffer: true, stashInitialSize: 384 * 1024, liveBufferLatencyChasing: false, lazyLoad: false }
    );
    state.mpegtsPlayer.attachMediaElement(video);
    state.mpegtsPlayer.on(window.mpegts.Events.ERROR, function (type, detail, info) {
      if (info && info.code === 503) {
        explainStreamError(url, "Connessione occupata");
        return;
      }
      if (type === window.mpegts.ErrorTypes.MEDIA_ERROR) {
        var codecMsg = "Codec video/audio non supportato dal browser (es. HEVC/AC3). Apri con VLC.";
        setStatus(codecMsg, "is-error");
        setBanner(codecMsg, true);
        return;
      }
      explainStreamError(url, "Il canale non risponde o il formato non è supportato dal browser.");
    });
    state.mpegtsPlayer.load();
    video.play().then(function () {
      setStatus("In diretta", "is-live");
      refreshMe();
    }).catch(function () {
      setStatus("Premi play per avviare la riproduzione", "");
    });

    var started = state.current;
    setTimeout(function () {
      if (state.current === started && video.readyState < 2) {
        var warn = "Nessuna immagine ricevuta: il canale potrebbe usare un codec non decodificabile dal browser (HEVC).";
        setStatus(warn, "is-error");
        setBanner(warn, true);
      }
    }, 12000);
  }

  function playMovie(item) {
    teardownVideo();
    setBanner("", false);
    state.current = { kind: "movie", id: item.id, name: item.name, favorite: Boolean(item.favorite) };
    $("now-title").textContent = item.name;
    $("epg-box").hidden = true;
    updateControlsState();
    markPlayingCards();
    $("player-stage").scrollIntoView({ behavior: "smooth", block: "start" });

    var video = $("video");
    var url = "/api/client/v1/stream/movie/" + encodeURIComponent(item.id);
    setStatus("Apertura film…", "");
    video.src = url;
    video.onerror = function () {
      explainStreamError(url, "Formato film non supportato dal browser (.mkv / HEVC / AC3). Copia il link per VLC.");
    };
    video.play().then(function () {
      setStatus("In riproduzione", "");
      refreshMe();
    }).catch(function () { /* onerror handles errors */ });
  }

  function playEpisode(series, episodes, idx) {
    if (!episodes || idx < 0 || idx >= episodes.length) return;
    var ep = episodes[idx];
    teardownVideo();
    setBanner("", false);
    var code = "S" + String(ep.season).padStart(2, "0") + "E" + String(ep.number).padStart(2, "0");
    var title = series.name + " · " + code + (ep.title ? (" — " + ep.title) : "");
    state.current = {
      kind: "episode",
      id: ep.id,
      name: title,
      series: series,
      episodes: episodes,
      epIndex: idx
    };
    $("now-title").textContent = title;
    $("epg-box").hidden = true;
    updateControlsState();
    markPlayingCards();
    $("player-stage").scrollIntoView({ behavior: "smooth", block: "start" });

    var video = $("video");
    var url = "/api/client/v1/stream/episode/" + encodeURIComponent(ep.id);
    setStatus("Apertura episodio…", "");
    video.src = url;
    video.onerror = function () {
      explainStreamError(url, "Formato episodio non supportato dal browser. Copia il link per VLC.");
    };
    video.onended = function () {
      if (state.current && state.current.kind === "episode" && state.current.epIndex + 1 < state.current.episodes.length) {
        toast("Avvio episodio successivo…");
        playEpisode(state.current.series, state.current.episodes, state.current.epIndex + 1);
      }
    };
    video.play().then(function () {
      setStatus("In riproduzione", "");
      refreshMe();
    }).catch(function () { /* onerror handles errors */ });
  }

  function zapLive(delta) {
    if (!state.current || state.current.kind !== "live") return;
    var liveList = state.items.filter(function (it) { return (it.kind || state.section) === "live"; });
    if (!liveList.length) return;
    var idx = liveList.findIndex(function (it) { return it.id === state.current.id; });
    if (idx < 0) {
      playLive(liveList[0]);
      return;
    }
    var nextIdx = (idx + delta + liveList.length) % liveList.length;
    playLive(liveList[nextIdx]);
  }

  // ---------- Favorites & External URL ----------

  function toggleFavorite(kind, id, fav, itemRef) {
    api("/api/client/v1/favorites", { method: "POST", body: { kind: kind, id: id, favorite: fav } })
      .then(function () {
        if (itemRef) itemRef.favorite = fav;
        state.items.forEach(function (it) {
          if ((it.kind || state.section) === kind && it.id === id) it.favorite = fav;
        });
        if (state.current && state.current.kind === kind && state.current.id === id) {
          state.current.favorite = fav;
          updateControlsState();
        }
        if (state.activeSeries && kind === "series" && state.activeSeries.series.id === id) {
          state.activeSeries.series.favorite = fav;
          updateSeriesFavButton(fav);
        }
        if (state.section === "favorites" && !fav) {
          state.items = state.items.filter(function (it) { return !(it.kind === kind && it.id === id); });
          state.total = state.items.length;
        }
        renderItems();
        toast(fav ? "Aggiunto ai preferiti" : "Rimosso dai preferiti");
      })
      .catch(function (err) {
        if (err.status === 401) { showLogin("Sessione scaduta."); return; }
        toast("Impossibile aggiornare i preferiti");
      });
  }

  function copyExternalURL() {
    if (!state.current) return;
    var url = "/api/client/v1/external-url/" + encodeURIComponent(state.current.kind) + "/" + encodeURIComponent(state.current.id);
    api(url, { cache: "no-store" }).then(function (data) {
      var link = data && data.url;
      if (!link) throw new Error("URL non disponibile");
      if (navigator.clipboard && window.isSecureContext) {
        return navigator.clipboard.writeText(link).then(function () {
          toast("Link copiato per VLC / mpv");
        }, function () {
          window.prompt("Copia il link per VLC:", link);
        });
      }
      window.prompt("Copia il link per VLC:", link);
    }).catch(function () {
      toast("Errore nel recupero del link esterno");
    });
  }

  // ---------- Live EPG refresh ----------

  function refreshVisibleEPG() {
    var ids = [];
    if (state.current && state.current.kind === "live") ids.push(state.current.id);
    if (state.section === "live") {
      state.items.slice(0, 80).forEach(function (it) {
        if (ids.indexOf(it.id) < 0) ids.push(it.id);
      });
    }
    if (!ids.length) return;
    api("/api/client/v1/epg/now?ids=" + ids.join(",")).then(function (data) {
      var map = (data && data.epg) || {};
      if (state.current && state.current.kind === "live" && map[String(state.current.id)]) {
        state.current.epg = map[String(state.current.id)];
        renderCurrentEPG(state.current.epg);
      }
      state.items.forEach(function (it) {
        var entry = map[String(it.id)];
        if (!entry) return;
        it.epg = entry;
        var el = document.querySelector('[data-epg-sub="' + it.id + '"]');
        if (el && entry.now) {
          var t = fmtHM(entry.now.start) + " " + entry.now.title;
          if (entry.next) t += " · Poi: " + entry.next.title;
          el.textContent = t;
        }
      });
    }).catch(function () { /* ignore background refresh errors */ });
  }

  // ---------- Events & Init ----------

  function bindEvents() {
    $("login-form").addEventListener("submit", onLoginSubmit);
    $("btn-logout").addEventListener("click", onLogout);
    $("brand-home").addEventListener("click", function (ev) {
      ev.preventDefault();
      switchSection("live");
    });

    document.querySelectorAll(".nav-tab").forEach(function (btn) {
      btn.addEventListener("click", function () {
        switchSection(btn.getAttribute("data-section"));
      });
    });

    $("cat-filter").addEventListener("input", renderCategories);
    $("btn-cats-toggle").addEventListener("click", function () { $("sidebar").classList.toggle("is-open"); });
    $("btn-cats-close").addEventListener("click", function () { $("sidebar").classList.remove("is-open"); });

    $("search-input").addEventListener("input", function (ev) {
      clearTimeout(state.searchTimer);
      var q = ev.target.value.trim();
      state.searchTimer = setTimeout(function () {
        if (!q) {
          if (state.section === "search") switchSection("live");
          return;
        }
        state.searchQuery = q;
        switchSection("search");
      }, 300);
    });

    document.querySelectorAll("#view-toggle [data-view]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        state.viewMode = btn.getAttribute("data-view") === "list" ? "list" : "grid";
        saveView(state.viewMode);
        updateViewToggle();
        renderItems();
      });
    });

    $("btn-load-more").addEventListener("click", function () {
      if (state.section === "search") loadSearch(true);
      else loadItems(true);
    });

    var video = $("video");
    video.addEventListener("play", function () { $("icon-playpause").innerHTML = '<use href="#i-pause"/>'; });
    video.addEventListener("pause", function () { $("icon-playpause").innerHTML = '<use href="#i-play"/>'; });
    video.addEventListener("volumechange", function () {
      var muted = video.muted || video.volume === 0;
      $("icon-mute").innerHTML = '<use href="' + (muted ? "#i-mute" : "#i-vol") + '"/>';
      $("vol-slider").value = muted ? "0" : String(video.volume);
    });

    $("btn-playpause").addEventListener("click", function () {
      if (video.paused) video.play().catch(function () {});
      else video.pause();
    });
    $("btn-prev").addEventListener("click", function () { zapLive(-1); });
    $("btn-next").addEventListener("click", function () { zapLive(1); });
    $("btn-next-ep").addEventListener("click", function () {
      if (state.current && state.current.kind === "episode") {
        playEpisode(state.current.series, state.current.episodes, state.current.epIndex + 1);
      }
    });
    $("btn-mute").addEventListener("click", function () { video.muted = !video.muted; });
    $("vol-slider").addEventListener("input", function (ev) {
      video.muted = false;
      video.volume = parseFloat(ev.target.value);
    });
    $("btn-full").addEventListener("click", function () {
      var frame = $("player-frame");
      if (document.fullscreenElement) document.exitFullscreen().catch(function () {});
      else if (frame.requestFullscreen) frame.requestFullscreen().catch(function () {});
      else if (video.webkitEnterFullscreen) video.webkitEnterFullscreen();
    });
    $("btn-fav").addEventListener("click", function () {
      if (state.current && state.current.kind !== "episode") {
        toggleFavorite(state.current.kind, state.current.id, !state.current.favorite, null);
      }
    });
    $("btn-vlc").addEventListener("click", copyExternalURL);
    $("banner-copy-vlc").addEventListener("click", copyExternalURL);
    $("btn-stop").addEventListener("click", stopPlayback);

    $("btn-series-close").addEventListener("click", closeSeriesPanel);
    $("btn-series-fav").addEventListener("click", function () {
      if (state.activeSeries && state.activeSeries.series) {
        var s = state.activeSeries.series;
        toggleFavorite("series", s.id, !s.favorite, null);
      }
    });

    document.addEventListener("keydown", function (ev) {
      if (!state.profile) return;
      var tag = ev.target && ev.target.tagName;
      if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return;

      if (ev.key === "Escape" && state.activeSeries) {
        closeSeriesPanel();
        return;
      }
      if (!state.current) return;
      if (ev.key === " ") {
        ev.preventDefault();
        if (video.paused) video.play().catch(function () {});
        else video.pause();
      } else if (ev.key === "f" || ev.key === "F") {
        $("btn-full").click();
      } else if (ev.key === "m" || ev.key === "M") {
        video.muted = !video.muted;
      } else if (state.current.kind === "live" && (ev.key === "ArrowUp" || ev.key === "PageUp" || ev.key === "[")) {
        ev.preventDefault();
        zapLive(-1);
      } else if (state.current.kind === "live" && (ev.key === "ArrowDown" || ev.key === "PageDown" || ev.key === "]")) {
        ev.preventDefault();
        zapLive(1);
      }
    });
  }

  function init() {
    state.capable4K = detectCapable4K();
    state.viewMode = readSavedView();
    bindEvents();
    api("/api/client/v1/me")
      .then(showApp)
      .catch(function () { showLogin(""); });
  }

  document.addEventListener("DOMContentLoaded", init);
})();
