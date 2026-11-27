# API di amministrazione (`iptv-proxy`)

L'API di amministrazione gira sul listener admin (default `127.0.0.1:8096`, esposto via Tailscale Serve su HTTPS) con prefisso `/api/v1`.

## Autenticazione e convenzioni

- **HTTP Basic** con `IPTVP_ADMIN_USER` e `IPTVP_ADMIN_PASSWORD` su tutti gli endpoint **tranne** `GET /healthz`.
- **Protezione mutazioni**: le richieste `POST`, `PUT`, `PATCH` e `DELETE` richiedono `Content-Type: application/json` (oppure `application/x-www-form-urlencoded` con header `HX-Request`, usato dalla UI htmx). In caso contrario rispondono `415 Unsupported Media Type`.
- **Errori**: sempre JSON nel formato `{"error":"..."}` con codici coerenti (`400`, `401`, `404`, `409`, `415`, `502`, `503`).
- **Password e URL segreti mai esposti**: liste e profili restituiscono `"has_password": true` e non includono mai la password in chiaro. Per le liste M3U (`"kind": "m3u"`), `"playlist_url"` è sempre mascherato tramite `redact.URL` ed è accompagnato da `"has_playlist_url": true`. In `PUT`, una `password` vuota (per `xtream`) o un `playlist_url` vuoto (per `m3u`) mantiene il valore salvato.
- **Paginazione**: le collezioni grandi (`/categories`, `/streams`, `/series`, `/search`) supportano `?limit=&offset=` (default `100`, massimo `1000`).

Negli esempi seguenti assumiamo:

```bash
BASE="http://127.0.0.1:8096"
AUTH="admin:changeme"
```

---

## Elenco degli endpoint

| Metodo e path | Descrizione |
|---|---|
| `GET /healthz` | Healthcheck senza autenticazione (`ok`) |
| `GET /api/v1/status` | Versione, uptime, uso cache VOD, slot per lista, sessioni live, stato sync ed EPG |
| `GET /api/v1/lists` | Elenco liste upstream (`xtream` e `m3u`) |
| `POST /api/v1/lists` | Crea una lista upstream (`kind`: `xtream` default, oppure `m3u`) |
| `GET /api/v1/lists/{id}` | Dettaglio di una lista (`playlist_url` redatto, `has_playlist_url`) |
| `PUT /api/v1/lists/{id}` | Aggiorna una lista (`password: ""` o `playlist_url: ""` mantiene il valore esistente) |
| `DELETE /api/v1/lists/{id}` | Elimina una lista e il suo catalogo |
| `POST /api/v1/lists/{id}/sync` | Avvia subito il sync del catalogo (`409` se già in corso) |
| `POST /api/v1/lists/{id}/epg` | Avvia subito l'aggiornamento EPG della lista |
| `GET /api/v1/lists/{id}/account` | Interroga `AccountInfo` dal vivo sul provider (incluso `active_cons`) |
| `GET /api/v1/profiles` | Elenco profili client virtuali |
| `POST /api/v1/profiles` | Crea un profilo |
| `GET /api/v1/profiles/{id}` | Dettaglio di un profilo |
| `PUT /api/v1/profiles/{id}` | Aggiorna un profilo (`password: ""` mantiene quella esistente) |
| `DELETE /api/v1/profiles/{id}` | Elimina un profilo |
| `GET /api/v1/categories` | Categorie (`?kind=&list_id=&include_hidden=&limit=&offset=`) |
| `PATCH /api/v1/categories/{id}` | Personalizza categoria (`custom_name`, `hidden`, `sort_order`) |
| `GET /api/v1/streams` | Live e film (`?kind=&category_id=&list_id=&favorites=&include_hidden=&limit=&offset=`) |
| `PATCH /api/v1/streams/{id}` | Personalizza stream (`custom_name`, `hidden`, `favorite`) |
| `GET /api/v1/streams/{id}/settings` | Legge il ritardo configurato per canale (`delay_seconds`, `null` = default) |
| `PUT /api/v1/streams/{id}/settings` | Imposta o azzera (`null`) il ritardo del canale |
| `GET /api/v1/series` | Serie (`?category_id=&list_id=&favorites=&include_hidden=&limit=&offset=`) |
| `GET /api/v1/series/{id}` | Dettaglio serie con elenco episodi (caricati via `Syncer.SeriesInfo`) |
| `PATCH /api/v1/series/{id}` | Personalizza serie (`custom_name`, `hidden`, `favorite`) |
| `GET /api/v1/search` | Ricerca full-text su tutte le liste (`?q=&kinds=&list_id=&limit=&offset=`) |
| `GET /api/v1/live/sessions` | Sessioni live attive |
| `POST /api/v1/live/takeover` | Forza il rilascio di uno slot su una lista (`{"list_id":1}`) |
| `GET /api/v1/vod` | Uso quota e voci nella cache VOD (`expires_at`, `prefetched`, `watched_seconds`) |
| `POST /api/v1/vod/prefetch` | Mette in coda il download di un film, un episodio o un'intera stagione |
| `PUT /api/v1/vod/{key}/expiry` | Imposta, proroga o rimuove la scadenza di una voce VOD |
| `PUT /api/v1/vod/{key}/pin` | Fissa o sblocca una voce VOD rispetto all'eviction LRU |
| `DELETE /api/v1/vod/{key}` | Elimina una voce VOD dalla cache (`409` se in uso) |
| `GET /api/v1/epg` | Stato dell'aggiornamento EPG per lista |
| `GET /api/v1/health` | Classifica salute dei canali live (`?days=7`, max `90`) con punteggio (`ok`, `instabile`, `pessimo`) |
| `GET /api/v1/dedup/settings` | Impostazioni globali deduplica canali live (`enabled`, `merge_qualities`, `prefer_4k`) |
| `PUT /api/v1/dedup/settings` | Aggiorna le impostazioni di deduplica (se `merge_qualities=false`, forza `prefer_4k=false` e ricalcola) |
| `GET /api/v1/dedup/groups` | Gruppi di canali live deduplicati (`?q=&limit=&offset=`) |
| `POST /api/v1/dedup/rebuild` | Ricalcola subito i gruppi automatici cross-lista |
| `PUT /api/v1/dedup/groups/{id}/order` | Imposta l'ordine manuale di failover (`{"stream_ids":[...]}`) e aggiorna `primary_stream_id` |
| `DELETE /api/v1/dedup/groups/{id}/members/{stream_id}` | Separa una sorgente dal gruppo e la inserisce in `dedup_exclusions` |
| `POST /api/v1/dedup/groups/merge` | Crea o aggiorna un gruppo manuale (`{"primary_stream_id":10,"stream_ids":[10,20]}`) |
| `DELETE /api/v1/dedup/exclusions/{stream_id}` | Rimuove l'esclusione manuale di uno stream dal raggruppamento automatico |

---

## Esempi `curl`

### Stato del servizio

```bash
curl -u "$AUTH" "$BASE/api/v1/status"
```

### Liste upstream

```bash
# Crea una lista Xtream (kind: "xtream" è il default)
curl -u "$AUTH" -X POST "$BASE/api/v1/lists" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "Principale",
    "kind": "xtream",
    "base_url": "http://provider.example.invalid:80",
    "username": "demo_user",
    "password": "demo_password",
    "max_conns": 1
  }'

# Crea una lista M3U pura (base_url/username/password ignorati; max_conns predefinito 1)
curl -u "$AUTH" -X POST "$BASE/api/v1/lists" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "Lista M3U",
    "kind": "m3u",
    "playlist_url": "http://playlist.example.invalid/demo_user/demo_password/playlist.m3u8",
    "epg_url": "http://epg.example.invalid/guide.xml.gz"
  }'

# Aggiorna nome senza cambiare password
curl -u "$AUTH" -X PUT "$BASE/api/v1/lists/1" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "Lista A",
    "base_url": "http://provider.example.invalid:80",
    "username": "demo_user",
    "password": "",
    "max_conns": 1
  }'

# Sync immediato del catalogo (409 se un sync è già in corso)
curl -u "$AUTH" -X POST "$BASE/api/v1/lists/1/sync" \
  -H "Content-Type: application/json"

# Aggiornamento immediato EPG
curl -u "$AUTH" -X POST "$BASE/api/v1/lists/1/epg" \
  -H "Content-Type: application/json"

# Stato account dal vivo sul provider (active_cons, max_connections, scadenza)
curl -u "$AUTH" "$BASE/api/v1/lists/1/account"
```

### Profili client

```bash
# Crea un profilo per la TV del salotto
curl -u "$AUTH" -X POST "$BASE/api/v1/profiles" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "Salotto",
    "username": "salotto",
    "password": "tv_password_demo",
    "list_ids": [1]
  }'

# Elenco profili
curl -u "$AUTH" "$BASE/api/v1/profiles"

# Elimina un profilo
curl -u "$AUTH" -X DELETE "$BASE/api/v1/profiles/2" \
  -H "Content-Type: application/json"
```

### Catalogo, ricerca e impostazioni canale

```bash
# Categorie live di tutte le liste
curl -u "$AUTH" "$BASE/api/v1/categories?kind=live&limit=50&offset=0"

# Canali live di una categoria
curl -u "$AUTH" "$BASE/api/v1/streams?kind=live&category_id=1&limit=100"

# Ricerca su tutte le liste (live, film e serie)
curl -u "$AUTH" "$BASE/api/v1/search?q=rai&kinds=live,movie"

# Nascondi uno stream e rinominalo
curl -u "$AUTH" -X PATCH "$BASE/api/v1/streams/101" \
  -H "Content-Type: application/json" \
  -d '{"hidden": true, "custom_name": "Rai 1 (nascosto)"}'

# Imposta un ritardo di 15 secondi per un canale live (null per ripristinare il default)
curl -u "$AUTH" -X PUT "$BASE/api/v1/streams/101/settings" \
  -H "Content-Type: application/json" \
  -d '{"delay_seconds": 15}'

# Dettaglio serie con episodi
curl -u "$AUTH" "$BASE/api/v1/series/1"
```

### Live e takeover

```bash
# Sessioni live attive
curl -u "$AUTH" "$BASE/api/v1/live/sessions"

# Forza la liberazione di uno slot sulla lista 1
curl -u "$AUTH" -X POST "$BASE/api/v1/live/takeover" \
  -H "Content-Type: application/json" \
  -d '{"list_id": 1}'
```

### Cache VOD

```bash
# Stato e voci della cache VOD
curl -u "$AUTH" "$BASE/api/v1/vod"

# Prefetch di un film (ttl_hours assente = default IPTVP_VOD_PREFETCH_TTL; 0 = nessuna scadenza)
curl -u "$AUTH" -X POST "$BASE/api/v1/vod/prefetch" \
  -H "Content-Type: application/json" \
  -d '{"kind": "movie", "id": 50, "ttl_hours": 72}'

# Prefetch di un'intera stagione (tutti gli episodi con la stessa scadenza)
curl -u "$AUTH" -X POST "$BASE/api/v1/vod/prefetch" \
  -H "Content-Type: application/json" \
  -d '{"kind": "season", "series_id": 1, "season": 1, "ttl_hours": 48}'

# Proroga la scadenza di 24 ore
curl -u "$AUTH" -X PUT "$BASE/api/v1/vod/m:50/expiry" \
  -H "Content-Type: application/json" \
  -d '{"extend_hours": 24}'

# Imposta una scadenza esplicita (RFC 3339) oppure rimuovila con null
curl -u "$AUTH" -X PUT "$BASE/api/v1/vod/m:50/expiry" \
  -H "Content-Type: application/json" \
  -d '{"expires_at": null}'

# Pin di una voce VOD
curl -u "$AUTH" -X PUT "$BASE/api/v1/vod/m:50/pin" \
  -H "Content-Type: application/json" \
  -d '{"pinned": true}'

# Elimina una voce VOD dalla cache
curl -u "$AUTH" -X DELETE "$BASE/api/v1/vod/m:50" \
  -H "Content-Type: application/json"
```

### EPG

```bash
curl -u "$AUTH" "$BASE/api/v1/epg"
```

### Deduplica canali live e failover

```bash
# Legge le impostazioni di deduplica
curl -u "$AUTH" "$BASE/api/v1/dedup/settings"

# Attiva la deduplica raggruppando qualità diverse e preferendo 4K sui client compatibili
curl -u "$AUTH" -X PUT "$BASE/api/v1/dedup/settings" \
  -H "Content-Type: application/json" \
  -d '{"enabled": true, "merge_qualities": true, "prefer_4k": true}'

# Elenco gruppi deduplicati filtrato per testo
curl -u "$AUTH" "$BASE/api/v1/dedup/groups?q=sky%20sport&limit=50&offset=0"

# Forza il ricalcolo dei gruppi automatici
curl -u "$AUTH" -X POST "$BASE/api/v1/dedup/rebuild" \
  -H "Content-Type: application/json"

# Riordina manualmente le sorgenti di un gruppo (il primo elemento diventa il primario)
curl -u "$AUTH" -X PUT "$BASE/api/v1/dedup/groups/1/order" \
  -H "Content-Type: application/json" \
  -d '{"stream_ids": [102, 101, 205]}'

# Separa una sorgente da un gruppo ed escludila dal raggruppamento automatico
curl -u "$AUTH" -X DELETE "$BASE/api/v1/dedup/groups/1/members/205" \
  -H "Content-Type: application/json"

# Rimuove l'esclusione manuale di uno stream
curl -u "$AUTH" -X DELETE "$BASE/api/v1/dedup/exclusions/205" \
  -H "Content-Type: application/json"

# Unisce manualmente due o più stream live in un gruppo dedicato
curl -u "$AUTH" -X POST "$BASE/api/v1/dedup/groups/merge" \
  -H "Content-Type: application/json" \
  -d '{"primary_stream_id": 101, "stream_ids": [101, 205]}'
```
