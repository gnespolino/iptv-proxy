// iptv-proxy admin: preview monitor and small helpers. No build step, no dependencies besides
// mpegts.js (live MPEG-TS in the browser) and htmx.
(function () {
  "use strict";

  var player = null;      // mpegts.js player for live channels
  var current = null;     // {kind, id, name}
  var VIEW_KEY = "iptvp.catalog.view";

  function $(id) { return document.getElementById(id); }

  function readSavedView() {
    try {
      var v = localStorage.getItem(VIEW_KEY);
      if (v === "grid" || v === "list") return v;
    } catch (e) { /* ignore */ }
    return "";
  }

  function saveView(view) {
    try { localStorage.setItem(VIEW_KEY, view); } catch (e) { /* ignore */ }
  }

  function getCatalogView() {
    var saved = readSavedView();
    if (saved) return saved;
    var input = $("cat-view");
    if (input && (input.value === "grid" || input.value === "list")) return input.value;
    return "list";
  }

  function applyCatalogView(view) {
    var v = view === "grid" ? "grid" : "list";
    ["catalog-items-list", "catalog-search-list"].forEach(function (id) {
      var list = $(id);
      if (list) list.classList.toggle("is-grid", v === "grid");
    });
    var input = $("cat-view");
    if (input) input.value = v;
    document.querySelectorAll("[data-view-set]").forEach(function (btn) {
      btn.setAttribute("aria-pressed", btn.getAttribute("data-view-set") === v ? "true" : "false");
    });
  }

  function initCatalogView() {
    var urlView = new URLSearchParams(window.location.search).get("view");
    if (urlView === "grid" || urlView === "list") saveView(urlView);
    applyCatalogView(getCatalogView());
  }

  function syncRowExpanded(row) {
    if (!row) return;
    var edit = row.querySelector(".item-edit");
    var detail = row.querySelector('[id^="series-detail-"]');
    var expanded = Boolean((edit && !edit.hidden) || (detail && !detail.hidden && detail.childElementCount > 0));
    row.classList.toggle("is-expanded", expanded);
  }

  function status(text, cls) {
    var el = $("monitor-status");
    if (!el) return;
    el.textContent = text;
    el.className = "monitor-status" + (cls ? " " + cls : "");
  }

  function markPlaying() {
    document.querySelectorAll(".item-row.is-playing").forEach(function (r) { r.classList.remove("is-playing"); });
    if (!current) return;
    document.querySelectorAll('[data-play-row="' + current.kind + ":" + current.id + '"]').forEach(function (r) {
      r.classList.add("is-playing");
    });
  }

  // On the catalog, wide screens: dock the monitor in the third column; otherwise it floats.
  function placeMonitor() {
    var mon = $("monitor"), slot = document.querySelector(".monitor-slot");
    if (!mon) return;
    var wide = window.matchMedia("(min-width: 1281px)").matches;
    if (slot && wide) {
      if (mon.parentNode !== slot) slot.appendChild(mon);
    } else if (mon.parentNode !== document.body) {
      document.body.appendChild(mon);
    }
  }

  function teardown() {
    var video = $("monitor-video");
    if (player) {
      try { player.pause(); player.unload(); player.detachMediaElement(); player.destroy(); } catch (e) { /* ignore */ }
      player = null;
    }
    if (video) {
      video.pause();
      video.removeAttribute("src");
      video.load();
    }
  }

  function stop() {
    teardown();
    current = null;
    var mon = $("monitor");
    if (mon) mon.classList.remove("is-active");
    $("monitor-name").textContent = "Nessuna anteprima";
    status("Usa la stessa connessione delle TV");
    markPlaying();
  }

  // When a stream fails, ask the server why (busy connection, not found, unsupported format).
  function explain(url, fallback) {
    fetch(url, { headers: { Range: "bytes=0-0" } }).then(function (r) {
      if (r.status === 503) {
        return r.text().then(function (t) { status(t.trim() || "Connessione occupata", "error"); });
      }
      if (r.status === 404) { status("Elemento non trovato o nascosto", "error"); return; }
      if (r.ok) { status(fallback, "error"); return; }
      status("Errore " + r.status, "error");
    }).catch(function () { status(fallback, "error"); });
  }

  function play(kind, id, name) {
    teardown();
    current = { kind: kind, id: id, name: name };
    var mon = $("monitor"), video = $("monitor-video");
    mon.classList.add("is-active");
    placeMonitor();
    $("monitor-name").textContent = name || "";
    markPlaying();
    var url = "/play/" + kind + "/" + encodeURIComponent(id);

    if (kind === "live") {
      if (!window.mpegts || !mpegts.getFeatureList().mseLivePlayback) {
        status("Questo browser non riproduce i canali live", "error");
        return;
      }
      status("Collegamento…");
      player = mpegts.createPlayer({ type: "mpegts", isLive: true, url: url },
        { enableStashBuffer: true, stashInitialSize: 384 * 1024, liveBufferLatencyChasing: false, lazyLoad: false });
      player.attachMediaElement(video);
      player.on(mpegts.Events.ERROR, function (type, detail, info) {
        if (info && info.code === 503) { explain(url, "Connessione occupata"); return; }
        if (type === mpegts.ErrorTypes.MEDIA_ERROR) {
          status("Formato non supportato dal browser (forse HEVC/H.265)", "error");
          return;
        }
        explain(url, "Il canale non risponde");
      });
      player.load();
      video.play().then(function () { status("In diretta", "live"); }).catch(function () { status("Premi play per avviare"); });
      var started = current;
      setTimeout(function () {
        if (current === started && video.readyState < 2) {
          status("Ancora nessuna immagine: il canale potrebbe usare un formato che il browser non decodifica (HEVC)", "error");
        }
      }, 12000);
      return;
    }

    status("Apertura…");
    video.src = url;
    video.onerror = function () { explain(url, "Formato non supportato dal browser (mkv o HEVC?)"); };
    video.play().then(function () { status(kind === "movie" ? "Film" : "Episodio"); })
      .catch(function () { /* onerror explains */ });
  }

  // Filter a list of labelled items as you type: <input data-filter="#list-id">.
  function filterList(input) {
    var list = document.querySelector(input.getAttribute("data-filter"));
    if (!list) return;
    var q = input.value.trim().toLowerCase();
    list.querySelectorAll("[data-label]").forEach(function (li) {
      li.hidden = q !== "" && li.getAttribute("data-label").toLowerCase().indexOf(q) < 0;
    });
  }

  document.addEventListener("click", function (ev) {
    var b = ev.target.closest("[data-play]");
    if (b) {
      ev.preventDefault();
      play(b.getAttribute("data-play"), b.getAttribute("data-id"), b.getAttribute("data-name"));
      return;
    }
    var viewBtn = ev.target.closest("[data-view-set]");
    if (viewBtn) {
      ev.preventDefault();
      var chosen = viewBtn.getAttribute("data-view-set") === "grid" ? "grid" : "list";
      saveView(chosen);
      applyCatalogView(chosen);
      return;
    }
    var editBtn = ev.target.closest("[data-edit-toggle]");
    if (editBtn) {
      ev.preventDefault();
      var editEl = $(editBtn.getAttribute("data-edit-toggle"));
      if (editEl) {
        editEl.hidden = !editEl.hidden;
        editBtn.setAttribute("aria-expanded", editEl.hidden ? "false" : "true");
        syncRowExpanded(editBtn.closest(".item-row"));
      }
      return;
    }
    var epBtn = ev.target.closest("[data-series-toggle]");
    if (epBtn) {
      var sid = epBtn.getAttribute("data-series-toggle");
      var epRow = epBtn.closest(".item-row");
      var detail = (epRow && epRow.querySelector("#series-detail-" + sid)) || $("series-detail-" + sid);
      if (detail && detail.childElementCount > 0) {
        ev.preventDefault();
        ev.stopPropagation();
        var willOpen = detail.hidden;
        detail.hidden = !willOpen;
        epBtn.setAttribute("aria-expanded", willOpen ? "true" : "false");
        syncRowExpanded(epRow);
      }
      return;
    }
    var closeBtn = ev.target.closest("[data-series-close]");
    if (closeBtn) {
      ev.preventDefault();
      var csid = closeBtn.getAttribute("data-series-close");
      var crow = closeBtn.closest(".item-row");
      var cdetail = (crow && crow.querySelector("#series-detail-" + csid)) || $("series-detail-" + csid);
      if (cdetail) cdetail.hidden = true;
      var ctoggle = (crow && crow.querySelector("[data-series-toggle]")) || document.querySelector('[data-series-toggle="' + csid + '"]');
      if (ctoggle) ctoggle.setAttribute("aria-expanded", "false");
      syncRowExpanded(crow);
      return;
    }
    if (ev.target.closest("#monitor-stop")) { stop(); }
    var copy = ev.target.closest("[data-copy-link]");
    if (copy) {
      ev.preventDefault();
      // The link carries the profile password: ask for it only now, never embed it in the page.
      fetch(copy.getAttribute("data-copy-link"), { cache: "no-store" }).then(function (r) {
        if (!r.ok) throw new Error(r.status);
        return r.text();
      }).then(function (link) {
        var label = copy.textContent;
        var done = function () { copy.textContent = "Copiato"; setTimeout(function () { copy.textContent = label; }, 1800); };
        if (navigator.clipboard && window.isSecureContext) {
          navigator.clipboard.writeText(link).then(done, function () { window.prompt("Copia il link:", link); });
        } else {
          window.prompt("Copia il link:", link);
        }
      }).catch(function () { copy.textContent = "Errore"; });
      return;
    }
    var pick = ev.target.closest("[data-check-all]");
    if (pick) {
      // Select or clear every visible checkbox of a group, then let htmx send one request.
      var group = document.querySelector(pick.getAttribute("data-check-all"));
      var on = pick.getAttribute("data-value") === "1";
      var ids = [];
      group.querySelectorAll("li:not([hidden]) input[type=checkbox]:not(:disabled)").forEach(function (cb) {
        if (cb.checked !== on) { cb.checked = on; ids.push(cb.value); }
      });
      pick.setAttribute("hx-vals", JSON.stringify({ visible: on ? "1" : "0", category_ids: ids.join(",") }));
    }
  }, true);

  // New list form: show the fields of the chosen kind (Xtream account or M3U playlist).
  function syncKindFields(form) {
    var kind = (form.querySelector('input[name="kind"]:checked') || {}).value || "xtream";
    form.querySelectorAll("[data-kind]").forEach(function (f) {
      var on = f.getAttribute("data-kind") === kind;
      f.hidden = !on;
      f.querySelectorAll("input").forEach(function (i) { i.disabled = !on; });
    });
    var conns = form.querySelector('input[name="max_conns"]');
    if (conns && kind === "m3u" && conns.value === "0") conns.value = "1";
    if (conns && kind === "xtream" && conns.value === "1") conns.value = "0";
  }
  document.addEventListener("change", function (ev) {
    var form = ev.target.closest("[data-kind-form]");
    if (form && ev.target.name === "kind") syncKindFields(form);
  });
  document.addEventListener("htmx:afterSwap", function () {
    document.querySelectorAll("[data-kind-form]").forEach(syncKindFields);
  });
  document.addEventListener("DOMContentLoaded", function () {
    document.querySelectorAll("[data-kind-form]").forEach(syncKindFields);
  });

  document.addEventListener("input", function (ev) {
    if (ev.target.matches("[data-filter]")) filterList(ev.target);
  });

  // Broken channel logos (external hosts that are down): show the initial instead.
  document.addEventListener("error", function (ev) {
    var img = ev.target;
    if (!(img instanceof HTMLImageElement) || !img.classList.contains("item-logo")) return;
    var ph = document.createElement("span");
    ph.className = "item-logo-placeholder" + (img.classList.contains("poster") ? " poster" : "");
    ph.setAttribute("aria-hidden", "true");
    var row = img.closest(".item-row");
    var name = row && row.querySelector(".item-name");
    ph.textContent = name ? name.textContent.trim().replace(/^[^\p{L}\p{N}]+/u, "").charAt(0).toUpperCase() || "·" : "·";
    img.replaceWith(ph);
  }, true);

  // The monitor may be docked inside the part of the page htmx is about to replace (a search replaces the
  // whole catalog workspace): park it in <body> first, so the player survives, then dock it again.
  document.addEventListener("htmx:beforeSwap", function (ev) {
    var mon = $("monitor"), target = ev.detail && ev.detail.target;
    if (mon && target && target !== mon && target.contains(mon)) document.body.appendChild(mon);
  });
  document.addEventListener("htmx:afterSwap", function (ev) {
    var target = ev.detail && ev.detail.target;
    if (target && target.id && target.id.indexOf("series-detail-") === 0) {
      target.hidden = false;
      var sid = target.id.slice("series-detail-".length);
      var row = target.closest(".item-row");
      var toggle = (row && row.querySelector("[data-series-toggle]")) || document.querySelector('[data-series-toggle="' + sid + '"]');
      if (toggle) toggle.setAttribute("aria-expanded", "true");
      syncRowExpanded(row);
    }
    applyCatalogView(getCatalogView());
    markPlaying();
    placeMonitor();
  });
  window.addEventListener("resize", placeMonitor);
  document.addEventListener("DOMContentLoaded", function () {
    initCatalogView();
    placeMonitor();
  });
  window.iptvPlay = play;
})();
