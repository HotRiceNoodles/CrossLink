# Deployment

CrossLink ships with several deployment variants. Pick the one that matches your environment; the application binary is the same in all of them — only the orchestration differs.

## Prerequisites

- For the [installer](../README.md#quick-start), use Linux with Git, Bash, curl,
  Docker Engine 23+ and Compose v2. The stack includes PostgreSQL and Redis.
- For a native build, use Go 1.26.2+, PostgreSQL 14+ and Redis 7+.

## Docker Compose

### Prod (first-time deployment — start here)

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
docker build -f deployments/docker/Dockerfile -t crosslink:local .
docker run --rm -it --user "$(id -u):$(id -g)" -v "$(pwd)":/host crosslink:local init -shape docker -out /host/.env
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d
```

`crosslink init` is interactive (deployment shape, DB/Redis passwords, admin
password, billing currency, crypto mode). For headless installs use
`--non-interactive` with `INIT_*` env vars — see `internal/install`. The
gateway refuses to boot on default credentials, so `.env` is not optional.
Back it up: `ENCRYPTION_KEY` is unrecoverable if lost.

The prod compose file is tuned for production: restart policies, log
rotation, a dedicated gateway data volume, fail-fast `${VAR:?}` wiring for
every secret, a baked high-concurrency nginx config (`worker_connections
16384` + deep accept backlog — the stock 1024 capped a benchmark box at
~1000 concurrent SSE streams; see `BENCH_REPORT_2026-12-11.md`), and
`volatile-lru` Redis eviction that never drops non-TTL routing state.

Validate a generated `.env` (or an existing deployment's config) before
booting:

```bash
docker compose --env-file .env -f deployments/docker-compose.prod.yaml run --rm --no-deps gateway -preflight
```

### Upgrading an existing install

`scripts/upgrade.sh` updates an install made by `scripts/install.sh` (or the
steps above). Do not use a bare `docker compose up --build` for this: it
neither backs up nor waits for health, and has no way back if the new image
fails to start.

| Command | Action |
|---|---|
| `bash scripts/upgrade.sh --check` | Check for a newer commit without deploying it |
| `bash scripts/upgrade.sh --status` | Show running and recorded versions |
| `bash scripts/upgrade.sh` | Upgrade the frontend and backend |
| `bash scripts/upgrade.sh --frontend` | Upgrade the dashboard only, without a database backup |
| `bash scripts/upgrade.sh --backend` | Upgrade the gateway only |
| `bash scripts/upgrade.sh --rollback` | Restore the versions from before the last upgrade |
| `bash scripts/upgrade.sh --recover-env` | Rebuild a damaged `.env` from the running containers |

`.env` is verified before anything else runs. It is the one file in an
install that cannot be regenerated — lose `ENCRYPTION_KEY` and every stored
provider secret is undecipherable — and "the file exists" used to be the
only check, so a truncated or half-written `.env` passed and the damage
only showed when a container was next recreated. Every command now confirms
it is complete and the key is well-formed, and refuses (changing nothing)
otherwise. If it is damaged, `--recover-env` reads the values back from the
running gateway container, which still holds the last good ones, rewrites
`.env`, keeps the damaged file as `.env.damaged-<timestamp>`, and never
prints a value.

**How "is there an update" is decided** — two layers, cheapest first:

1. **Commit hash.** The deployed commit (recorded in `.crosslink-state`) is
   compared with upstream's head using one `git ls-remote`. Equal → the script
   returns in about a second and builds nothing.
2. **Image id.** Only if the commit moved: the new image is built on a
   `:staging` tag and compared with the running one. A commit that did not
   change the image (docs, tests) restarts nothing.

The image a local build produces depends on the source only — version,
commit and date are build arguments supplied by the script — so the same
source always yields the same image and "nothing changed" is detectable.

**Exit codes of `--check`:** `0` up to date, `10` update available, `2` cannot
tell (upstream unreachable, or the deployed revision is not recorded — the
case for a source-tarball install).

**It fetches the code itself.** A local build compiles what is on disk, so
when the checkout is behind upstream the script fast-forwards it to the new
commit first. Fast-forward only, and only on a clean checkout on a branch —
with local modifications, commits of its own or a detached HEAD it stops
(exit `3`) and leaves them to you, because that is work in progress and not
its call. This includes a hand-edited `scripts/upgrade.sh`: a script cannot
fast-forward a tree that modifies itself, so the message tells you to
`git stash push -- scripts/` first (your copy is kept; `git stash pop`
restores it). A source-tarball install (no `.git`) cannot be fetched and stops
the same way. If the upgrade then fails and the previous image is restored,
the code is put back as well, so the tree is again the code that runs.
`CROSSLINK_NO_FETCH=1` leaves the checkout alone.
To opt out of an installed revision that is unknown, set
`CROSSLINK_SOURCE_COMMIT=<full hash>` in `.crosslink-state`.

**What an upgrade does:**

1. Fast-forwards the checkout to the new commit (git installs; see
   *It fetches the code itself* above) and records the running images as
   rollback targets.
2. Fetches or builds the new image(s) onto `:staging` — the running
   containers are untouched throughout.
3. Backs up the configuration (`pg_dump` into `backups/`, newest five kept)
   — backend only, and only once a switch is certain. See
   [What the pre-upgrade backup contains](#what-the-pre-upgrade-backup-contains).
4. Moves `:local` to the new image and recreates the container.
5. Waits for health. If the gateway does not become healthy, the previous
   image is restored automatically and the failed container's state and last
   80 log lines are saved to `backups/failed-upgrade-*.log` **before** it is
   removed, so the cause survives the rollback.

**What the pre-upgrade backup contains.** A new version may run schema
migrations, and what a bad migration destroys is configuration: users,
providers, keys, rules — tables that stay small however long the gateway
runs. The bulk of a long-lived database is something else: per-request and
time-series tables that grow with traffic (`usage_logs` is never deleted —
it is the financial audit trail), and those are also the slow, expensive
part of a dump. So the pre-upgrade dump keeps **every table's structure**
and the **data of all configuration tables**, but skips the data of the
high-volume ones. Measured on a 327 MB database (300,000 `usage_logs`
rows, 2 vCPU):

| Mode | Time | Dump | Uncompressed |
|---|---|---|---|
| `config` (default) | 0.6 s | 28 KB | 286 KB |
| `full` | 19.2 s | 19 MB | 1.3 GB |

The default's time and size do not depend on how much traffic the gateway
has served. What it costs: restoring it leaves the log and metric tables
empty. It is the right recovery for "the new version's migration broke my
data", and not a substitute for a backup policy — keep a scheduled full
dump for history ([Backups](#backups)). `CROSSLINK_BACKUP_MODE=full` takes
a complete dump instead. Partitioned children are excluded with their
parent (`mcp_tool_call_logs_*`).

**What it never changes:** passwords, API keys, `.env`, the data volumes.
`ADMIN_PASSWORD` in `.env` is the *initial* admin password; once it has been
changed in the dashboard the database is the sole authority.

**Downtime:** the frontend is swapped with a brief connection blip. The
backend is a single replica, so its restart is a short outage (in-flight
streams are drained first, up to 60s); a new version may run database
migrations at startup. Rolling the image back is schema-safe
(expand-contract migrations — [rollback.md](rollback.md)).

**Environment:** `REF` (upstream tag/branch, default `main`),
`CROSSLINK_NO_PULL=1` (always build locally), `CROSSLINK_CN=0` (build with the
standard Dockerfiles instead of the CN-mirror ones, which are the default),
`CROSSLINK_BACKUP_MODE=full` (complete dump instead of configuration only),
`CROSSLINK_NO_BACKUP=1` (skip the pre-upgrade backup — not recommended),
`CROSSLINK_KEEP_BACKUPS` (default 5), `CROSSLINK_NO_FETCH=1` (do not
fast-forward the checkout; the upgrade then stops with exit `3` if it is
behind), `CROSSLINK_FORCE=1` (build even when the tree is behind upstream —
this installs the code that IS on disk, so use it only when that is what you
want).

**Limits:** one install per host — two stacks would share the image tags and
switch each other's images, so the script detects a second CrossLink stack
and refuses; the frontend switch is not zero-downtime; frontend/backend
version compatibility is not checked.

**After changing `scripts/upgrade.sh`**, run `bash scripts/upgrade.sh
--self-test`: it re-runs the script for each documented exit code in a
throwaway directory and fails if one has drifted. Those codes are what cron
jobs and CI rely on.

### Sizing a single node

Every service carries a memory cap, overridable from `.env` so one compose
file fits a 1.6GB hobby box and a 16GB node. Defaults assume ~4GB+; keep the
sum at ~70-80% of host RAM:

```bash
# .env — example for a small (2GB) box
GATEWAY_MEM_LIMIT=512m
POSTGRES_MEM_LIMIT=512m
REDIS_MEM_LIMIT=320m
REDIS_MAXMEMORY=256mb
FRONTEND_MEM_LIMIT=128m
```

Without caps the kernel OOM-killer chooses its own victim when the box
fills — usually postgres. Benchmark reference (2C/1.6GB): the gateway
peaked at 306MiB while holding 3000 concurrent streams.

### Frontend image: prerendered public pages

The frontend image prerenders `/home` and `/login` at build time, so search
engines and AI crawlers that do not execute JavaScript still read the landing
page and the project's brand facts.

- The build stage installs Chromium from the Debian archive and always runs on
  the build machine's native architecture; `dist/` is architecture-neutral, so
  arm64 images reuse it.
- If no browser is available (`pnpm build` on a machine without Chrome), the
  build prints `[prerender] skipped` and still succeeds — the two pages are then
  served as the plain SPA shell. Point `PRERENDER_BROWSER_PATH` at a browser
  executable to opt back in. Building the frontend from source needs Node 22.12+
  for the prerender step.
- If a public page comes out not indexable, the build **fails** with
  `[prerender] rejected`. That is a code regression, not an environment problem.
- The frontend image sets `PRERENDER_STRICT=1`, so inside its Docker build a
  skipped prerender fails the build too: the image is expected to carry the
  prerendered pages, and a browser crash would otherwise ship an empty landing
  page unnoticed. Builds from source keep the lenient behaviour above.
- nginx answers `/home` and `/login` with a 301 to `/home/` and `/login/`
  (`try_files $uri $uri/ /index.html`). That is expected; those are the canonical
  URLs. The redirect carries a relative `Location` (`absolute_redirect off` in
  `frontend-proxy.conf`), so the browser keeps the scheme and host it used. The
  container listens on plain :80; with nginx's default absolute redirect it would
  send visitors to `http://…` even on an HTTPS deployment.
- `--platform=$BUILDPLATFORM` needs BuildKit, the default since Docker 23.
- Check a deployment with `curl -sL https://<host>/home | grep -c data-prerendered`
  — the output should be `1`.

### Backups

All state lives in two places: the `pgdata` volume (users, keys, providers,
usage) and `.env` (the master `ENCRYPTION_KEY` — provider secrets are
undecipherable without it). Minimum viable single-node backup:

```bash
# nightly database dump (cron), 7-day retention
0 3 * * * cd /opt/crosslink && docker compose --env-file .env \
    -f deployments/docker-compose.prod.yaml exec -T postgres \
    pg_dump -U crosslink crosslink \
    | gzip > /var/backups/crosslink-$(date +\%F).sql.gz \
    && find /var/backups -name 'crosslink-*.sql.gz' -mtime +7 -delete
```

Test restores by loading a dump into a scratch container before you need
one for real.

Two different backups, for two different failures:

- **The scheduled full dump above** is your history. It is the only copy of
  `usage_logs` and the other per-request tables, so keep it whatever else
  you do.
- **The pre-upgrade dump** (`scripts/upgrade.sh`, in `backups/`) protects
  against a bad migration. It carries every table's structure and all
  configuration data but no high-volume data, which is what keeps it under
  a second on a large database. See [what it contains](#upgrading-an-existing-install).

Back up `.env` with the same schedule and keep it apart from the dumps: a
dump restores data, but the encrypted provider secrets in it are useless
without the key.

### China network

Clone through an accelerator (`https://gh-proxy.com/https://github.com/...`)
and point the prod compose at the CN Dockerfiles (Go proxy `goproxy.cn` and
npm mirror `registry.npmmirror.com` pre-configured — avoids build failures on
slow international pulls):

```bash
docker build -f deployments/docker/Dockerfile.cn -t crosslink:local .
export FRONTEND_DOCKERFILE=deployments/docker/Dockerfile.frontend.cn
docker compose --env-file .env -f deployments/docker-compose.prod.yaml up -d
```

If base-image pulls (`golang`, `node`, `postgres`, ...) time out, configure a
registry mirror in `/etc/docker/daemon.json`.

### Dev — gateway + frontend + PostgreSQL + Redis in one command

For working on the repo: builds straight from the checkout, optionally reads
`../.env`:

```bash
docker compose -f deployments/docker-compose.dev.yaml up --build
```

Frontend dashboard and API gateway are available at `http://localhost` (port 80).

## Build from source

```bash
git clone https://github.com/HotRiceNoodles/CrossLink.git
cd CrossLink
cp configs/config.example.yaml configs/config.yaml
# Edit config.yaml with your database and Redis settings
make build
./bin/crosslink
```

Build with a pinned version:

```bash
go build -ldflags "-X github.com/crosslink/internal/version.Version=v1.0.0" \
  -o bin/crosslink ./cmd/server
```

## Reverse proxy

### Nginx

Production-ready config with TLS, security headers, and SSE streaming support:

```
deployments/nginx/crosslink.conf       # backend + frontend
deployments/nginx/frontend-proxy.conf  # frontend only
```

The SSE config is important: Nginx must disable response buffering (`proxy_buffering off;`) and set a long read timeout, or streaming responses will stall.

**Request size.** The gateway has two limits, and `frontend-proxy.conf` (used by the Compose deployment) enforces the same two so that a request it lets through is one the gateway accepts:

| Paths | Limit | Set by |
|---|---|---|
| `/v1/` (model API) | 10 MB per request | `ReadBodyWithBudget(10<<20)` in `internal/app/app.go` |
| everything else (`/admin/api/`, `/mcp/`) | 50 MB | `http.MaxBytesReader` in the same file |

Nginx's own default is 1 MB. With it left unset, any request between 1 MB and the gateway's limit was rejected by nginx with an HTML `413` and never reached the gateway — so it left no trace in the dashboard. Above the limit nginx now answers with a JSON error in the shape of the API called (OpenAI-style, Anthropic-style for `/v1/messages`, admin-style for `/admin/api/`). If you run your own nginx in front instead, set `client_max_body_size` to match.

**Client address.** The gateway sits behind the frontend's nginx and reads the client address from `X-Forwarded-For` — but only from proxies it trusts. The Compose files set `CL_SERVER_TRUSTED_PROXIES` to Docker's address pool (`172.16.0.0/12`), which is safe because the gateway publishes no port and is reachable only from inside the Compose network. Without it every client has the nginx container's address: the per-address login and auth-failure limiters then count all users together, and ten failed logins by anyone lock everybody out. Override with `TRUSTED_PROXIES` (comma-separated) if your Docker daemon uses another range, and add the address of any proxy you put in front of nginx — a TLS terminator, for example — or all clients will share that proxy's address.

**Timeouts.** `proxy_read_timeout` is 900s. The gateway bounds one upstream attempt at 180s and tries the next provider after a failure, so a slow model behind a fallback chain can legitimately be silent for several times that; nginx's default of 60s cut such requests off, including the admin playground's non-streaming calls. DNS resolution of the gateway fails in 3s when its container is gone, instead of the 30s nginx waits by default.

### Caddy

A minimal `Caddyfile` (`deployments/Caddyfile`) for automatic HTTPS via Let's Encrypt.

## Systemd

For bare-metal / VM deployment:

```bash
sudo cp deployments/systemd/crosslink.service /etc/systemd/system/
sudo systemctl enable --now crosslink
```

## GM (Chinese national cryptography) deployment

For SM2/SM3/SM4 compliance — required for Chinese government and financial-sector deployments — a dedicated variant is provided:

```
deployments/gm/docker-compose.yml   # GM-aware compose
deployments/gm/nginx-gm.conf        # GmSSL/Nginx with TLCP protocol
```

Set `crypto.mode: gm` in `configs/config.yaml` to switch the application to SM3/SM2/SM4 (including HMAC-SM3 JWT signing for admin sessions). Combined with the self-hosted slider CAPTCHA (no reCAPTCHA/hCaptcha dependency), this enables fully air-gapped,信创-compliant deployments.

## Configuration

All runtime config lives in `configs/config.yaml`. Every value is overridable with the `CL_` env prefix (e.g., `CL_DATABASE_HOST`, `CL_REDIS_PORT`). See `configs/config.example.yaml` for the full list with inline comments.

Providers are seeded from `configs/providers.yaml` on first run. The Docker image
uses [providers.example.yaml](../configs/providers.example.yaml). See the
[model mapping guide](model-mapping.md) before changing client-facing names.

## Multi-instance

For horizontal scaling, run multiple CrossLink instances behind a load balancer. State is shared via Redis:

- **Provider registry sync** — Redis Pub/Sub propagates provider config changes across instances.
- **Distributed round-robin** — the `round_robin` strategy coordinates across instances so traffic is evenly distributed, not doubled per instance.
- **Shared circuit-breaker state** — health scores and `guard:limited` flags live in Redis, so one instance opening a circuit is visible to all.

Use a PostgreSQL primary with the advisory lock (`pg_advisory_lock(20260518)`) to prevent concurrent migration runs during rolling deploys.
