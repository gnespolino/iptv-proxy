# iptv-proxy

Proxy IPTV per la casa, scritto in Go. Legge una o più liste **Xtream Codes**, le ripubblica verso le TV come un server
Xtream (lo stesso formato che usano app come IPTV Extreme) e si mette in mezzo a ogni stream per togliere il buffering.

Nasce da un problema concreto: con un abbonamento a **una sola connessione** e due TV in casa, ogni volta che una TV
apriva un canale l'altra veniva buttata fuori; e alcuni canali arrivano dal provider a blocchi di 5 secondi, troppo
poco margine per i player delle TV.

## Cosa fa

- **Una connessione, gestita**: il proxy possiede le connessioni verso il provider e decide chi le usa. Due TV sullo
  stesso canale condividono un solo flusso; una seconda TV su un canale diverso riceve un messaggio chiaro
  ("connessione occupata da Salotto") invece di far cadere la prima.
- **Live senza scatti**: ring buffer per canale, partenza con qualche secondo di margine, riconnessione trasparente
  verso il provider con eliminazione dei dati duplicati (sul PCR MPEG-TS).
- **Film e serie in cache**: download su disco mentre li guardi (seek compresi), completamento in background se il
  film lo stai davvero guardando, download programmati con scadenza, quota con LRU.
- **Più liste insieme** con ID stabili tra un aggiornamento e l'altro, ricerca su tutte le liste, guida TV (EPG) locale.
- **Pannello di amministrazione**: chi sta guardando cosa e con quanto buffer, anteprima di canali e film nel
  browser, categorie nascoste per tutte le TV o scelte per singola TV, preferiti, nomi personalizzati.
- **Metriche Prometheus** e statistiche di qualità per canale.

## Avvio rapido

### Con Docker Compose (immagine precompilata GHCR)

```bash
mkdir -p data && sudo chown 1000:1000 data
cp .env.example .env          # imposta IPTVP_ADMIN_PASSWORD e (opzionale) lista/profili
docker compose up -d
```

### Con `docker run`

```bash
mkdir -p data && sudo chown 1000:1000 data
docker run -d --name iptv-proxy --restart unless-stopped \
  -p 8095:8095 -p 127.0.0.1:8096:8096 \
  -v "$PWD/data:/data" \
  -e TZ=Europe/Rome \
  -e IPTVP_ADMIN_PASSWORD="cambia-questa-password" \
  -e IPTVP_BOOTSTRAP_LIST_URL="http://provider.invalid:8080/get.php?username=utente&password=password&type=m3u_plus&output=ts" \
  -e IPTVP_BOOTSTRAP_PROFILES="Salotto:salotto:password-tv" \
  ghcr.io/gnespolino/iptv-proxy:latest
```

- **Permessi di `./data`**: il container gira di default come `1000:1000`. Se il tuo utente ha UID/GID diverso, esegui `chown 1000:1000 ./data` oppure aggiungi `--user "$(id -u):$(id -g)"` (o `user: "<uid>:<gid>"` in `docker-compose.yml`).
- **Tipi di lista**: `IPTVP_BOOTSTRAP_LIST_URL` (e il pannello admin) supporta sia liste **Xtream Codes** sia playlist **M3U pure** (anche senza API Xtream sul provider).

### Da sorgenti (sviluppo)

```bash
cp .env.example .env          # imposta almeno IPTVP_ADMIN_PASSWORD e la lista del provider
just build
just run
```

- TV e app IPTV: `http://<ip>:8095`, tipo **Xtream Codes**, con utente e password di un profilo.
- Pannello: `http://127.0.0.1:8096` (HTTP Basic con `IPTVP_ADMIN_USER` / `IPTVP_ADMIN_PASSWORD`).

Per provarlo senza un provider vero c'è un finto server Xtream: `just fake` (porta 9999, utente e password `demo`).

Per il deploy su server domestico vedi [docs/deploy.md](docs/deploy.md); l'API del pannello è in [docs/api.md](docs/api.md).

## Configurazione

Tutto da variabili d'ambiente (`IPTVP_*`); l'elenco completo con i valori predefiniti è in
[`.env.example`](.env.example). Le più importanti:

| Variabile | A cosa serve |
|---|---|
| `IPTVP_ADMIN_PASSWORD` | password del pannello (obbligatoria) |
| `IPTVP_BOOTSTRAP_LIST_URL` | lista da creare al primo avvio (URL `get.php` del provider) |
| `IPTVP_BOOTSTRAP_PROFILES` | profili da creare al primo avvio, `Nome:utente:password,...` |
| `IPTVP_LIVE_DELAY` | margine di partenza dei canali live (default 10s) |
| `IPTVP_VOD_CACHE_GB` | spazio massimo per la cache dei film |

## Sviluppo

Le ricette del `justfile` usano `go` se è installato, altrimenti un container `golang:1.27`:

- `just build`, `just run`
- `just test` (`go test -race ./...`, compresi i test end-to-end contro il finto provider)
- `just lint` (`gofmt` e `go vet`)
- `just docker-build`, `just deploy`, `just logs`

Struttura: `internal/live` (motore live), `internal/slots` (arbitro delle connessioni), `internal/vod` (cache dei
film), `internal/xtream` (API Xtream emulata), `internal/sync` ed `internal/epg` (catalogo e guida),
`internal/admin` (pannello), `internal/store` (SQLite), `internal/upstream` (client verso il provider e finto provider).

## Componenti di terze parti

Il pannello include [htmx](https://htmx.org) (BSD-2-Clause) e [mpegts.js](https://github.com/xqq/mpegts.js)
(Apache-2.0, licenza in `internal/admin/ui/static/`).
