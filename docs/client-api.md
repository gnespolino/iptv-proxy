# Client API (`iptv-proxy` — `/api/client/v1`)

La Client API alimenta il Web Player dedicato (`/watch`) e costituisce il backend stabile per la futura app Android / Android TV nativa, evitando di dover fare scraping dell'API Xtream (`player_api.php`).

È montata sia sul **listener stream** (`:8095`, HTTP su LAN/tailnet) sia sul **listener admin** (`:8096`, esposto via Tailscale Serve HTTPS su `:9446`).

---

## Autenticazione e sicurezza

- **Credenziali di profilo**: l'accesso avviene con `username` e `password` di un **Profilo** configurato in `iptv-proxy` (non con le credenziali admin).
- **Due modalità equivalenti** (su tutti gli endpoint tranne `POST /api/client/v1/login`):
  1. **Cookie di sessione** (`iptvp_session`, `HttpOnly`, `SameSite=Lax`, `Path=/`, `Secure` quando la richiesta arriva su HTTPS o da reverse proxy locale con `X-Forwarded-Proto: https`) — usato automaticamente dal Web Player `/watch`.
  2. **Bearer token** (`Authorization: Bearer <token>`) — pensato per app native (Android, TV, desktop). Se presente, ha precedenza sul cookie.
- **Durata e revoca**: ogni sessione ha TTL di **30 giorni**. Viene salvata in SQLite come hash SHA-256 (mai in chiaro). Il cambio password o la disabilitazione del profilo revoca immediatamente tutte le sessioni attive del profilo.
- **Rate limit**: `POST /api/client/v1/login` limita a **10 tentativi falliti al minuto per IP** (`429 Too Many Requests`).
- **Isolamento per profilo**: ogni endpoint restituisce **solo** le liste abilitate assegnate al profilo e le categorie consentite (`categories.hidden = 0` e regole `ProfileCategories`). L'accesso diretto a stream, serie o episodi fuori scope risponde `404`.
- **Nessuna credenziale esposta**: la password del profilo non appare mai nelle risposte JSON né negli URL di streaming (`/api/client/v1/stream/...`). Fa eccezione solo `GET /api/client/v1/external-url/{kind}/{id}`, pensato per l'apertura esplicita in player esterni (VLC, mpv, Infuse) e servito con `Cache-Control: no-store`.
- **Errori**: risposte JSON `{"error":"..."}` con codici HTTP standard (`400`, `401`, `404`, `429`, `502`, `503`). Gli endpoint di streaming live rispondono `503 Service Unavailable` con testo `"Connessione occupata da <client>"` e header `Retry-After: 10` quando lo slot upstream è occupato.

---

## Elenco degli endpoint

| Metodo e path | Auth | Descrizione |
|---|---|---|
| `POST /api/client/v1/login` | Pubblico | Autentica un profilo, imposta cookie `iptvp_session` e ritorna il Bearer token |
| `POST /api/client/v1/logout` | Sessione | Revoca la sessione corrente e cancella il cookie |
| `GET /api/client/v1/me` | Sessione | Profilo attivo, versione server e stato breve degli slot sulle liste del profilo |
| `GET /api/client/v1/categories` | Sessione | Categorie visibili al profilo (`?kind=live\|movie\|series`) con conteggio elementi |
| `GET /api/client/v1/streams` | Sessione | Canali live o film visibili (`?kind=live\|movie&category_id=&favorites=1&limit=&offset=`); i live includono EPG `now`/`next` |
| `GET /api/client/v1/series` | Sessione | Serie visibili al profilo (`?category_id=&favorites=1&limit=&offset=`) |
| `GET /api/client/v1/series/{id}` | Sessione | Dettagli serie, metadati, stagioni ed episodi |
| `GET /api/client/v1/search` | Sessione | Ricerca FTS5 filtrata sul catalogo visibile al profilo (`?q=&kind=&limit=&offset=`) |
| `POST /api/client/v1/favorites` | Sessione | Aggiunge o rimuove un preferito (`live`, `movie`, `series`) |
| `GET /api/client/v1/epg/now` | Sessione | Programma in onda e successivo per una lista di stream live (`?ids=1,2,3`) |
| `GET /api/client/v1/stream/live/{id}` | Sessione | Flusso MPEG-TS live (`?capable_4k=0\|1` o header `X-IPTVP-Capable-4K`; probe `Range: bytes=0-0`) |
| `GET /api/client/v1/stream/movie/{id}` | Sessione | Flusso film con supporto `Range` (206) e cache VOD su disco |
| `GET /api/client/v1/stream/episode/{id}` | Sessione | Flusso episodio con supporto `Range` (206) e cache VOD su disco |
| `GET /api/client/v1/external-url/{kind}/{id}` | Sessione | URL Xtream completo del profilo per aprire il flusso in VLC/mpv/Infuse (`kind`: `live\|movie\|episode`) |

---

## Dettaglio ed esempi

Negli esempi seguenti assumiamo:

```bash
BASE="http://192.168.1.10:8095"
```

### 1. Login

`POST /api/client/v1/login`

Richiesta:
```bash
curl -s -X POST "$BASE/api/client/v1/login" \
  -H "Content-Type: application/json" \
  -d '{"username":"salotto","password":"changeme"}'
```

Risposta (`200 OK`, header `Set-Cookie: iptvp_session=...; Path=/; HttpOnly; SameSite=Lax`, `Cache-Control: no-store`):
```json
{
  "token": "9f3c...64-hex-chars...",
  "expires_at": "2026-12-27T14:00:00Z",
  "profile": {
    "id": 1,
    "name": "Salotto",
    "username": "salotto"
  }
}
```

Errori:
- `401 Unauthorized` — credenziali errate o profilo disabilitato.
- `429 Too Many Requests` — superati 10 tentativi falliti in 1 minuto dallo stesso IP.

### 2. Logout

`POST /api/client/v1/logout`

```bash
curl -s -X POST "$BASE/api/client/v1/logout" \
  -H "Authorization: Bearer $TOKEN"
```

Risposta (`200 OK`):
```json
{"ok": true}
```

### 3. Profilo corrente e stato slot

`GET /api/client/v1/me`

```bash
curl -s "$BASE/api/client/v1/me" \
  -H "Authorization: Bearer $TOKEN"
```

Risposta (`200 OK`):
```json
{
  "profile": {
    "id": 1,
    "name": "Salotto",
    "username": "salotto"
  },
  "version": "dev",
  "slots": {
    "on_air": true,
    "summary": "Salotto, Rai 1 HD",
    "holders": [
      {
        "list_id": 1,
        "client": "Salotto",
        "purpose": "live",
        "title": "Rai 1 HD"
      }
    ]
  }
}
```

### 4. Categorie

`GET /api/client/v1/categories?kind=live|movie|series`

```bash
curl -s "$BASE/api/client/v1/categories?kind=live" \
  -H "Authorization: Bearer $TOKEN"
```

Risposta (`200 OK`):
```json
{
  "categories": [
    {"id": 1, "name": "Intrattenimento", "kind": "live", "list_id": 1, "count": 42},
    {"id": 2, "name": "Sport", "kind": "live", "list_id": 1, "count": 18}
  ]
}
```

### 5. Canali live e film

`GET /api/client/v1/streams?kind=live|movie&category_id=&favorites=1&limit=100&offset=0`

- `limit`: default `100`, massimo `500`.
- Per `kind=live` ogni elemento include `epg` con `now` e `next` (timestamp RFC3339 UTC, oppure `null`).

```bash
curl -s "$BASE/api/client/v1/streams?kind=live&category_id=1&limit=20" \
  -H "Authorization: Bearer $TOKEN"
```

Risposta (`200 OK`):
```json
{
  "items": [
    {
      "id": 2,
      "kind": "live",
      "list_id": 1,
      "category_id": 1,
      "name": "Rai 1 HD",
      "logo": "https://img.example.invalid/rai1.png",
      "favorite": true,
      "container_ext": "ts",
      "stream_url": "/api/client/v1/stream/live/2",
      "epg": {
        "now": {
          "title": "TG1 Sera",
          "description": "Edizione della sera",
          "start": "2026-11-27T19:00:00Z",
          "stop": "2026-11-27T19:35:00Z"
        },
        "next": {
          "title": "Cinque Minuti",
          "start": "2026-11-27T19:35:00Z",
          "stop": "2026-11-27T19:40:00Z"
        }
      }
    }
  ],
  "total": 42,
  "limit": 20,
  "offset": 0
}
```

### 6. Serie e dettaglio episodi

`GET /api/client/v1/series?category_id=&favorites=1&limit=100&offset=0`

Risposta (`200 OK`):
```json
{
  "items": [
    {
      "id": 50,
      "list_id": 1,
      "category_id": 10,
      "name": "Serie Esempio",
      "cover": "https://img.example.invalid/serie50.jpg",
      "favorite": false
    }
  ],
  "total": 1,
  "limit": 100,
  "offset": 0
}
```

`GET /api/client/v1/series/{id}`

Carica gli episodi (pigramente via `Sync.SeriesInfo` se necessario) e li restituisce sia raggruppati in `seasons` sia in elenco piatto `episodes`.

Risposta (`200 OK`):
```json
{
  "series": {
    "id": 50,
    "list_id": 1,
    "category_id": 10,
    "name": "Serie Esempio",
    "cover": "https://img.example.invalid/serie50.jpg",
    "favorite": false
  },
  "info": {
    "plot": "Sinossi della serie...",
    "genre": "Drama",
    "release_date": "2024",
    "rating": "8.4"
  },
  "seasons": [
    {
      "season": 1,
      "episodes": [
        {
          "id": 501,
          "season": 1,
          "number": 1,
          "title": "Pilota",
          "container_ext": "mp4",
          "stream_url": "/api/client/v1/stream/episode/501"
        }
      ]
    }
  ],
  "episodes": [
    {
      "id": 501,
      "season": 1,
      "number": 1,
      "title": "Pilota",
      "container_ext": "mp4",
      "stream_url": "/api/client/v1/stream/episode/501"
    }
  ]
}
```

### 7. Ricerca FTS5

`GET /api/client/v1/search?q=rai&kind=&limit=50&offset=0`

- `kind` opzionale (`live`, `movie`, `series`). Se omesso cerca su tutti e tre i tipi.
- Filtra rigorosamente liste abilitate, elementi visibili e categorie consentite al profilo.

Risposta (`200 OK`):
```json
{
  "items": [
    {
      "kind": "live",
      "id": 2,
      "list_id": 1,
      "category_id": 1,
      "name": "Rai 1 HD",
      "logo": "https://img.example.invalid/rai1.png",
      "favorite": true,
      "container_ext": "ts",
      "stream_url": "/api/client/v1/stream/live/2",
      "epg": {"now": null, "next": null}
    }
  ],
  "total": 1,
  "limit": 50,
  "offset": 0
}
```

### 8. Preferiti

`POST /api/client/v1/favorites`

```bash
curl -s -X POST "$BASE/api/client/v1/favorites" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"kind":"live","id":2,"favorite":true}'
```

Risposta (`200 OK`):
```json
{"kind": "live", "id": 2, "favorite": true}
```

### 9. Aggiornamento EPG in onda

`GET /api/client/v1/epg/now?ids=2,3,4` (massimo 200 ID)

Risposta (`200 OK`):
```json
{
  "epg": {
    "2": {
      "now": {"title": "TG1 Sera", "start": "2026-11-27T19:00:00Z", "stop": "2026-11-27T19:35:00Z"},
      "next": {"title": "Cinque Minuti", "start": "2026-11-27T19:35:00Z", "stop": "2026-11-27T19:40:00Z"}
    }
  }
}
```

### 10. Streaming live, film ed episodi

- **Live**: `GET /api/client/v1/stream/live/{id}?capable_4k=0|1`
  - Accetta il segnale di capacità 4K/HEVC anche tramite header `X-IPTVP-Capable-4K: 0|1` (il parametro query prevale sull'header; valori diversi da `0`/`1`/`true`/`false` rispondono `400`).
  - `Content-Type: video/mp2t`, `Cache-Control: no-cache`.
  - Supporta il probe diagnostico `Range: bytes=0-0`: risponde `200` (libero o già in onda) oppure `503` con `"Connessione occupata da ..."` senza aprire una nuova sessione upstream.
- **Film**: `GET /api/client/v1/stream/movie/{id}` — pieno supporto HTTP `Range` (`206 Partial Content`) servito dalla cache VOD locale.
- **Episodio**: `GET /api/client/v1/stream/episode/{id}` — pieno supporto HTTP `Range` (`206 Partial Content`) servito dalla cache VOD locale.

### 11. URL per player esterno (VLC / mpv / Infuse)

`GET /api/client/v1/external-url/{kind}/{id}` (`kind`: `live`, `movie`, `episode`)

```bash
curl -s "$BASE/api/client/v1/external-url/live/2" \
  -H "Authorization: Bearer $TOKEN"
```

Risposta (`200 OK`, `Cache-Control: no-store`):
```json
{
  "url": "http://192.168.1.10:8095/live/salotto/changeme/2.ts"
}
```

Se `IPTVP_PUBLIC_URL` è configurata, viene usata come base URL così il link funziona anche quando `/watch` è aperto tramite il listener admin (`:8096` / Tailscale Serve).
