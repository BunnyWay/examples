# minicdn

A small, working CDN built on bunny.net building blocks: Magic Containers,
anycast IPs, persistent volumes and Bunny Database. It is the companion code
for a blog post, not a product.

## How it works

The whole CDN is **one Magic Containers app**: one image, one container,
scaled out to several regions. Every instance runs the same three things.

```
                         visitors                         you
                            │                              │
              anycast IP, TCP 80/443          same IP, TCP 8443 (HTTPS)
                            │                              │
        ┌───────────────────┼──────────────────────────────┼───────┐
        │  instance (one per region: DE, NY, SG, …)        │       │
        │                   ▼                              ▼       │
        │   ┌──────────────────────┐        ┌───────────────────┐  │
        │   │ nginx                │        │ control plane     │  │
        │   │ cache · TLS          │        │ admin UI · API    │  │
        │   └──────────▲───────────┘        │ certificates      │  │
        │      renders │ config, reloads    └─────────┬─────────┘  │
        │   ┌──────────┴───────────┐                  │            │
        │   │ edge agent           │                  │            │
        │   └──────────┬───────────┘                  │            │
        │   volumes: /data/conf  /data/cache          │            │
        └──────────────┼──────────────────────────────┼────────────┘
                       │ polls every 5s               │ writes zones,
                       │ heartbeats, stats            │ purges, certs
                       ▼                              ▼
                  ┌──────────────────────────────────────┐
                  │ Bunny Database (libSQL)              │
                  └──────────────────────────────────────┘
```

- **Control plane**: a password-protected UI and a JSON API to manage zones,
  purge the cache and watch the instances. It also gets Let's Encrypt
  certificates over HTTP-01. It listens on its own port of the anycast IP
  and serves HTTPS itself; nothing sits in front of it.
- **Edge agent**: starts nginx, polls the database, renders nginx config from
  it onto the config volume, tests it with `nginx -t`, and reloads. It also
  applies purges, answers certificate challenges, and reports heartbeats and
  traffic counters.
- **Database**: the only thing instances share. Zones, hostnames,
  certificates, the purge log, heartbeats and per-minute traffic. Triggers bump
  a `config_version` whenever something that affects nginx changes; instances
  compare that number.
- Each instance reports the metadata Magic Containers injects (region, zone,
  pod id, IPs), which is how the UI knows which regions are online.
- An instance that restarts while the database is unreachable serves from the
  last config on its volume. A config that fails `nginx -t` is never switched
  in.

`ROLE` selects what a process runs: `all` (default), `edge`, or
`controlplane`.

## Run it locally

Needs Docker. This starts two full instances, "DE" and "NY", plus a local
libSQL server and a demo origin.

```bash
docker compose up --build
```

| What | DE | NY |
|---|---|---|
| Admin UI and API | https://localhost:8000 | https://localhost:8001 |
| Edge, HTTP | http://localhost:8081 | http://localhost:8082 |
| Edge, HTTPS | port 8441 | port 8442 |

The password is `change-me-please`; the demo origin is http://localhost:9000.
The admin UI uses a self-signed certificate locally, so the browser warns
once and `curl` needs `-k`.

Create a zone in the UI with hostname `demo.cdn.test` and origin
`http://origin:9000`, then:

```bash
curl -si -H 'Host: demo.cdn.test' http://localhost:8081/ | grep -iE 'x-cache|x-edge|origin request'
```

The first request is `X-Cache: MISS`, the next ones `HIT`, and the origin's
request counter in the body stops moving. The demo origin has a few paths for
showing behaviour: `/nocache`, `/private`, `/slow?ms=1500`, `/status/503`,
`/img/<name>.svg`, `/stats`.

To also test certificates, add Pebble (a local ACME test server):

```bash
ACME_ENABLED=true docker compose --profile acme up --build
```

```bash
curl -ski --resolve demo.cdn.test:8441:127.0.0.1 https://demo.cdn.test:8441/ | head -5
```

The same things over the API (`API_TOKEN` defaults to `dev-api-token` locally):

```bash
curl -sk -H 'Authorization: Bearer dev-api-token' -H 'Content-Type: application/json' \
  -d '{"kind":"prefix","pattern":"/img/"}' https://localhost:8000/api/v1/zones/1/purge
```

## Zone settings

Hostnames, origin URL and Host header, cache on/off, default TTL, override
origin cache headers, ignore query string, serve stale, compression, redirect
HTTP to HTTPS, automatic certificates, custom response headers. Purge by URL,
by prefix, or the whole zone (which bumps a version number that is part of the
cache key).

## Deploy to bunny.net

The deploy uses the [bunny.net CLI](https://github.com/BunnyWay/cli). Its
`bunny apps` commands are in public preview, so they may change. These steps
were run with version 0.22 and checked against 0.25.

1. Create the database and a token:

   ```bash
   bunny db create --name minicdn --mode auto --token --no-link --template none
   ```

2. Put the secrets in a `.env.production` file in this folder (not `.env`,
   which Docker Compose would read for the local stack; both are ignored by
   git and Docker): `BUNNY_DATABASE_URL`, `BUNNY_DATABASE_AUTH_TOKEN`,
   `ADMIN_PASSWORD`, and optionally `API_TOKEN`, `ACME_EMAIL` and
   `ADMIN_HOSTNAME`. Copy the URL and token from the output of step 1.

3. Deploy from this folder. The CLI reads `bunny.jsonc`, builds the image from
   the `Dockerfile`, asks which registry to push it to, and creates the app
   in one region. `--allow-split-volumes` is needed because every instance
   gets its own pair of volumes:

   ```bash
   bunny apps deploy --allow-split-volumes
   ```

   To skip the question, pass `--registry <registry-id>`.
   `bunny apps registries` lists the registries on your account.

4. Push the secrets. The instances restart with them; until then the admin
   port answers 503:

   ```bash
   bunny apps env push .env.production
   ```

5. Find the anycast IP and set it, so the UI can show it as the DNS target:

   ```bash
   bunny apps endpoints list
   ```

   ```bash
   bunny apps env set EDGE_ANYCAST_IP <ip>
   ```

6. Open `https://<anycast-ip>:8443` for the admin UI, create a zone, and
   point an A record for each of its hostnames at the anycast IP. To test
   before changing DNS:

   ```bash
   curl -si -H 'Host: <hostname>' http://<anycast-ip>/ | grep -iE 'x-cache|x-edge'
   ```

7. Add regions once it works. `regions set` takes the whole list, so include
   the one you started with:

   ```bash
   bunny apps regions set AMS DE NY SG --allow-split-volumes
   ```

   `bunny apps regions list` shows which regions support anycast. An instance
   in a region without it never receives traffic. To use all 37 that do:

   ```bash
   bunny apps regions set AMS ASB AT BO BR BU CA CO CZ DE DEN DK ES FR GA GR HK HR IL ISR IT JH JP LA MI MX NY PL SE SG SIL SYD TR TX UA UK WA --allow-split-volumes
   ```

`bunny.jsonc` describes a new app. On an app that already exists,
`bunny apps deploy` only replaces the image. Regions, scaling, endpoints, and
environment variables change through their own commands (`regions set`,
`scale`, `endpoints`, `env`).

### The admin certificate

The app has no CDN endpoint. The admin UI and API are on port 8443 of the same
anycast IP as the traffic, and the program serves HTTPS on that port itself.

Out of the box the certificate is self-signed, so the browser warns. It is
created once and kept in the database, which means every instance presents
the same one and it survives deploys: you accept it once.

To get a real certificate, point a hostname at the anycast IP and set it:

```bash
bunny apps env set ADMIN_HOSTNAME <hostname>
```

The same worker that gets certificates for zones then gets one for the admin
hostname from Let's Encrypt, and the admin UI switches to it without a
restart. A zone cannot use that hostname.

### What a deploy does

Deploying, restarting or changing an environment variable replaces every pod
at once. Each pod gets a new id and keeps its region's volumes, so the cache
survives. A pod that is stopped removes itself from the nodes page; one that
crashes stays listed as stale, then offline, and is pruned a day later.

Expect the edge to drop requests for up to a minute while the pods are
replaced: with one instance per region there is nothing else in that region to
answer, and anycast takes a moment to move traffic to the next one.

## Configuration

| Variable | Default | |
|---|---|---|
| `ROLE` | `all` | `all`, `edge` or `controlplane` |
| `BUNNY_DATABASE_URL` | required | `libsql://…` or `http://…` |
| `BUNNY_DATABASE_AUTH_TOKEN` | | |
| `ADMIN_PASSWORD` | required | at least 8 characters |
| `API_TOKEN` | | unset disables the JSON API |
| `LISTEN_ADDR` | `:8443` | admin UI and API, always HTTPS |
| `ADMIN_HOSTNAME` | | get the admin UI a Let's Encrypt certificate for this name |
| `ACME_ENABLED` | `true` | |
| `ACME_DIRECTORY_URL` | Let's Encrypt production | |
| `ACME_EMAIL` | | |
| `ACME_INSECURE_SKIP_VERIFY` | `false` | only for a local test CA |
| `EDGE_ANYCAST_IP` | | shown in the UI as the DNS target |
| `POLL_INTERVAL` | `5s` | how often an instance checks the database |
| `CONF_DIR` | `/data/conf` | config volume |
| `CACHE_DIR` | `/data/cache` | cache volume |
| `CACHE_MAX_SIZE` | `8g` | keep below the cache volume size |
| `NODE_ID` | `BUNNYNET_MC_PODID`, else hostname | |
| `NODE_REGION` | `BUNNYNET_MC_REGION`, else `local` | |

## Tests

Most tests need a libSQL server:

```bash
docker run -d --rm --name minicdn-test-db -p 18081:8080 ghcr.io/tursodatabase/libsql-server:latest
```

```bash
MINICDN_TEST_DB_URL=http://127.0.0.1:18081 go test -p 1 ./...
```

`-p 1` matters: the store's trigger tests compare `config_version` before and
after a write, so packages must not share the database concurrently. The
concurrent-migration test wipes its database, so it only runs when
`MINICDN_TEST_EMPTY_DB_URL` points at a second, throwaway server.

## Layout

```
cmd/minicdn        the one binary
cmd/demo-origin    origin used in the local demo
internal/store     schema, validation, every database query
internal/web       UI, API, auth, charts
internal/acme      Let's Encrypt worker
internal/edge      sync loop, nginx supervision, purge, stats, heartbeat
internal/nginxconf nginx config renderer and cache key
Dockerfile         nginx + the binary
bunny.jsonc        the Magic Containers app
```

## What this does not do

Purge is a 5-second poll, not a push. There is no tiered caching or origin
shield, no cache tags, no `Vary` handling beyond nginx's own, no range/slice
caching for large files, no HTTP/3, no IPv6, no rate limiting or DDoS
protection, no health-based withdrawal of a broken instance from anycast, no
per-request logs. The admin UI shares an IP with the traffic and is open to
the internet behind one password. Certificate private keys sit in the database
in plain text, and traffic counters travel over UDP and can be lost.
