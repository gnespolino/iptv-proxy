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

Il pannello ascolta solo su `127.0.0.1:8096`: per raggiungerlo da altri dispositivi conviene esporlo con un reverse
proxy autenticato o, se usi Tailscale, con:

```bash
tailscale serve --bg --https=9446 http://127.0.0.1:8096
```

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
