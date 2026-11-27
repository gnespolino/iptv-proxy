# Deploy su un server di casa

L'immagine si costruisce sul computer di sviluppo e si trasferisce con `docker save | ssh`; i dati e i segreti restano
sul server, nella cartella `~/iptv-proxy`.

## Prima installazione

Sul server, in `~/iptv-proxy/.env` (permessi `600`):

```
IPTVP_ADMIN_PASSWORD=<password del pannello>
IPTVP_BOOTSTRAP_LIST_URL=http://<host provider>/get.php?username=<utente>&password=<password>&type=m3u_plus&output=ts
IPTVP_BOOTSTRAP_PROFILES=Salotto:salotto:<password>,Camera:camera:<password>
IPTVP_VOD_CACHE_GB=60
```

- L'URL della lista va in `http://` se il `player_api.php` del provider risponde in HTTP.
- Lista e profili si creano solo al primo avvio, con il DB vuoto (`data/iptv.db`); dopo si gestiscono dal pannello.
- `IPTVP_VOD_CACHE_GB` va scelto in base allo spazio libero: un film 4K occupa ~10 GB.

Dal computer di sviluppo (l'host ssh si sceglie con `IPTVP_DEPLOY_HOST`, default `homeserver`):

```bash
IPTVP_DEPLOY_HOST=<host ssh del server> just deploy
```

### Alternativa con immagine precompilata (GHCR)

Se non vuoi compilare e trasferire l'immagine dal computer di sviluppo con `just deploy`, puoi usare
direttamente l'immagine multi-arch (`linux/amd64`, `linux/arm64`) pubblicata su GitHub Container Registry:

- Immagine: `ghcr.io/gnespolino/iptv-proxy:latest` (oppure un tag semver, es. `:0.2.0`).
- Compose pronto all'uso nella root del repository (`docker-compose.yml`, senza rete `monitoring_monitoring`):

```bash
mkdir -p data && sudo chown 1000:1000 data
docker compose pull && docker compose up -d
```

Sull'homeserver con `deploy/docker-compose.yml` resta invece consigliato `just deploy`, che usa la rete
esterna `monitoring_monitoring` per Prometheus e `user: "1000:1001"`.

Il pannello ascolta solo su `127.0.0.1:8096`: per raggiungerlo da altri dispositivi conviene esporlo con un reverse
proxy autenticato o, se usi Tailscale, con:

```bash
tailscale serve --bg --https=9446 http://127.0.0.1:8096
```

## Accesso admin con Keycloak (OIDC)

Il pannello admin supporta il login SSO tramite OpenID Connect (Authorization Code + PKCE S256), mantenendo la
Basic auth come riserva per API o emergenze (`IPTVP_ADMIN_BASIC_AUTH=true` di default).

### Variabili `.env`

OIDC si attiva solo quando sono impostati sia `IPTVP_OIDC_ISSUER` sia `IPTVP_OIDC_CLIENT_ID`:

```
IPTVP_PUBLIC_ADMIN_URL=https://<host-admin>:9446
IPTVP_OIDC_ISSUER=https://<host-keycloak>:9444/realms/<realm>
IPTVP_OIDC_CLIENT_ID=iptv-proxy
IPTVP_OIDC_CLIENT_SECRET=<client-secret-generato-da-keycloak>
# Facoltativo: se omesso viene derivato come ${IPTVP_PUBLIC_ADMIN_URL}/auth/callback
# IPTVP_OIDC_REDIRECT_URL=https://<host-admin>:9446/auth/callback
# Almeno uno tra ALLOWED_USERS e REQUIRED_ROLE è obbligatorio:
IPTVP_OIDC_ALLOWED_USERS=utente1,utente2@example.invalid
# IPTVP_OIDC_REQUIRED_ROLE=iptv-admin
# Facoltativa: indirizzo del provider raggiungibile dal container, per discovery, chiavi e token.
# Serve quando l'indirizzo pubblico non è raggiungibile da dentro Docker (es. Keycloak dietro
# Tailscale Serve sullo stesso host). L'issuer resta quello pubblico (passato in X-Forwarded-*):
# il provider deve fidarsi di questi header (Keycloak: KC_PROXY_HEADERS=xforwarded).
# IPTVP_OIDC_INTERNAL_URL=http://keycloak:8080
# Imposta a false per disattivare del tutto la Basic auth quando OIDC è attivo:
IPTVP_ADMIN_BASIC_AUTH=true
```

### Configurazione del client in Keycloak

Nel realm scelto, crea un client OpenID Connect (`Clients → Create client`):

- **Client type**: `OpenID Connect`
- **Client ID**: `iptv-proxy`
- **Client authentication**: **On** (client confidenziale; copia il secret dalla scheda **Credentials** in `IPTVP_OIDC_CLIENT_SECRET`)
- **Authentication flow**: abilita **Standard flow** (Authorization Code); disabilita Direct access grants e Implicit flow.
- **Root URL**: `https://<host-admin>:9446`
- **Valid redirect URIs**: `https://<host-admin>:9446/auth/callback`
- **Valid post logout redirect URIs**: `https://<host-admin>:9446/*`
- **Web origins**: `https://<host-admin>:9446`
- **PKCE**: nella scheda **Advanced → Proof Key for Code Exchange Code Challenge Method**, puoi impostare `S256`.

#### Ruoli e mapper (se usi `IPTVP_OIDC_REQUIRED_ROLE`)

Il proxy legge i ruoli dall'ID token sia da `realm_access.roles` (ruoli di realm) sia da
`resource_access.<client_id>.roles` (ruoli del client). In Keycloak i ruoli non sono sempre inclusi nell'ID token di
default: verifica nella scheda **Client scopes → `roles` → Mappers** che i mapper **realm roles** e/o
**client roles** abbiano **Add to ID token** abilitato (oppure aggiungi un mapper dedicato sullo scope del client).
Assegna poi il ruolo scelto (es. `iptv-admin`) agli utenti autorizzati.

## Verifica

```bash
curl -s http://<ip-del-server>:8095/healthz
curl -s 'http://<ip-del-server>:8095/player_api.php?username=salotto&password=<password>' | head -c 300
just logs
```

Il primo sync del catalogo parte entro 30 secondi dall'avvio; prima di allora l'elenco dei canali è vuoto.

## IPTV Extreme (Android TV)

Aggiungi una playlist di tipo **Xtream Codes**:

| Campo | Valore |
|---|---|
| URL server | `http://<ip-del-server>:8095` |
| Utente | `salotto` (o `camera` sull'altra TV) |
| Password | quella del profilo in `.env` |

## Metriche

Il container espone le metriche Prometheus su `:9095`, solo nella rete Docker `monitoring_monitoring` (vedi
`deploy/docker-compose.yml` e `deploy/prometheus-scrape.yml`); la porta non è pubblicata sull'host.

## Aggiornare e tornare indietro

- Aggiornare: `just deploy` (il container si ricrea, i dati restano).
- Tornare indietro: prima del deploy `ssh <server> docker tag iptv-proxy:latest iptv-proxy:prev`; per ripristinare
  `ssh <server> 'docker tag iptv-proxy:prev iptv-proxy:latest && cd ~/iptv-proxy && docker compose up -d'`.
