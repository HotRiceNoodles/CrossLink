#!/usr/bin/env bash
# CrossLink installer — thin wrapper around the real initializer.
#
# This script only does what the binary cannot: detect the environment
# (docker presence/permissions, port, network reachability) and get the
# images onto the machine. Secret generation stays in `crosslink init`
# (single source of truth, shared with the bare-metal path).
#
# Run from the repo root after cloning:
#
#   bash scripts/install.sh
#
# Environment overrides:
#   CROSSLINK_NO_PULL=1        skip the prebuilt-image pull, build locally
#   CL_SERVER_PORT=8080        host port for the entry point (default 80)
#
set -euo pipefail

say() { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m==>\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m==>\033[0m %s\n' "$*" >&2; exit 1; }

cd "$(dirname "$0")/.."

GHCR_GW="ghcr.io/hotricenoodles/crosslink:main"
GHCR_FE="ghcr.io/hotricenoodles/crosslink-frontend:main"
COMPOSE_FILE="deployments/docker-compose.prod.yaml"

# --- 1. docker & permissions -------------------------------------------------
command -v docker >/dev/null 2>&1 \
  || die "docker not found — install it first: https://docs.docker.com/engine/install/"
docker compose version >/dev/null 2>&1 \
  || die "docker compose plugin not found (needs Docker 23+ / Compose v2)"
if ! docker info >/dev/null 2>&1; then
  if [ "$(id -u)" -eq 0 ]; then
    die "docker daemon is unreachable"
  fi
  if id -nG 2>/dev/null | tr ' ' '\n' | grep -qx docker; then
    die "docker daemon is unreachable (is it running?)"
  fi
  die "no permission for /var/run/docker.sock — run as root, or:
    sudo usermod -aG docker $USER   # then log out and back in"
fi

# --- 2. resources ------------------------------------------------------------
mem_mb="$(awk '/MemTotal/ {print int($2/1024)}' /proc/meminfo 2>/dev/null || echo 0)"
if [ "${mem_mb:-0}" -lt 1200 ]; then
  warn "less than 1.2GB RAM detected — local builds may OOM; add swap or pull prebuilt images"
fi

port="${CL_SERVER_PORT:-80}"
if ss -tln 2>/dev/null | awk '{print $4}' | grep -qE ":${port}\$"; then
  # Re-running over a live install: the port being held by OUR frontend is
  # fine — compose up -d reconciles it. Anything else is a real conflict.
  if [ -n "$(docker ps -q --filter name=deployments-frontend-1)" ] \
     && docker port deployments-frontend-1 2>/dev/null | grep -qE "^${port}/"; then
    say "port ${port} is held by the running CrossLink frontend — continuing"
  else
    die "port ${port} is already in use — export CL_SERVER_PORT=<other-port> and retry"
  fi
fi

# --- 3. network variant ------------------------------------------------------
# Two independent probes:
#   ghcr.io    — decides whether the prebuilt-image pull is worth trying
#   goproxy.cn — the build-mirror default. goproxy.cn / npmmirror are
#                globally reachable CDNs, so CN dockerfiles are the SAFE
#                DEFAULT for local builds; "github reachable" says nothing
#                about proxy.golang.org reachability (both are flaky
#                independently), so it must not drive this choice.
# CROSSLINK_CN=0 forces the standard dockerfiles, =1 forces CN.
CN=1
if [ "${CROSSLINK_CN:-}" = "0" ]; then
  CN=0
elif [ "${CROSSLINK_CN:-}" = "1" ]; then
  :
elif timeout 6 curl -fsS -o /dev/null https://proxy.golang.org 2>/dev/null; then
  CN=0
else
  warn "proxy.golang.org unreachable — building with CN mirrors (goproxy.cn/npmmirror)"
fi

# --- 4. images: pull prebuilt, else build -------------------------------------
gw_ok=0; fe_ok=0
if [ -z "${CROSSLINK_NO_PULL:-}" ] && timeout 8 curl -fsS -o /dev/null https://ghcr.io/v2/ 2>/dev/null; then
  say "pulling prebuilt images from ghcr.io"
  if timeout 180 docker pull -q "$GHCR_GW" >/dev/null 2>&1; then
    docker tag "$GHCR_GW" crosslink:local && gw_ok=1
  else
    warn "gateway image pull failed — falling back to a local build"
  fi
  if timeout 180 docker pull -q "$GHCR_FE" >/dev/null 2>&1; then
    docker tag "$GHCR_FE" crosslink-frontend:local && fe_ok=1
  else
    warn "frontend image pull failed — falling back to a local build"
  fi
else
  warn "ghcr.io unreachable or CROSSLINK_NO_PULL set — building locally"
fi

if [ "$gw_ok" -eq 0 ]; then
  if [ "$CN" -eq 1 ]; then GW_DOCKERFILE=deployments/docker/Dockerfile.cn
  else GW_DOCKERFILE=deployments/docker/Dockerfile; fi
  say "building crosslink:local from ${GW_DOCKERFILE}"
  docker build -f "$GW_DOCKERFILE" -t crosslink:local .
fi

if [ "$fe_ok" -eq 0 ]; then
  if [ "$CN" -eq 1 ]; then export FRONTEND_DOCKERFILE=deployments/docker/Dockerfile.frontend.cn; fi
  say "building crosslink-frontend:local"
  docker build -f "${FRONTEND_DOCKERFILE:-deployments/docker/Dockerfile.frontend}" -t crosslink-frontend:local .
fi

# --- 5. one-time init (or reuse) ----------------------------------------------
pg_volume_exists() {
  docker volume ls --format '{{.Name}}' 2>/dev/null | grep -qx 'deployments_pgdata'
}

# verify_db_auth: start a throwaway postgres on the EXISTING volume and try
# the credentials from .env. A mismatch would otherwise only surface as a
# gateway SASL crash loop several layers later.
verify_db_auth() {
  # Never attach a second postgres to a volume the running stack owns —
  # two writers on one data dir corrupts it. If the stack is already up,
  # those credentials are evidently working.
  if [ -n "$(docker ps -q --filter name=deployments-postgres)" ]; then
    say "stack already running with the existing volume — skipping credential probe"
    return 0
  fi
  db_pw="$(sed -n 's/^DB_PASSWORD="\(.*\)"$/\1/p' .env | head -1)"
  [ -z "$db_pw" ] && db_pw="$(sed -n 's/^DB_PASSWORD=\(.*\)$/\1/p' .env | head -1)"
  say "verifying database credentials against the existing volume"
  cid="$(docker run -d --rm \
    -v deployments_pgdata:/var/lib/postgresql/data \
    -e POSTGRES_PASSWORD=probe-placeholder postgres:16-alpine 2>/dev/null || true)"
  [ -z "$cid" ] && { warn "could not start a probe postgres — skipping verification"; return 0; }
  for _ in $(seq 1 30); do
    docker exec "$cid" pg_isready -U crosslink >/dev/null 2>&1 && break
    sleep 1
  done
  # Connect over the container's NON-loopback address: the official postgres
  # image trusts unix sockets AND 127.0.0.1/::1, so only an eth0 connection
  # actually exercises the password (scram) the gateway will use.
  if docker exec -e PGPASSWORD="$db_pw" "$cid" \
      sh -c 'psql -h "$(hostname -i)" -U crosslink -d crosslink -tc "SELECT 1"' >/dev/null 2>&1; then
    docker rm -f "$cid" >/dev/null 2>&1
    say "database credentials verified"
    return 0
  fi
  docker rm -f "$cid" >/dev/null 2>&1
  die "the DB_PASSWORD in .env does not match the existing database volume.
  PostgreSQL keeps the password from the FIRST initialization. Restore the
  original .env, or wipe the volume and reinstall:
    docker volume rm deployments_pgdata   (WARNING: destroys all data)"
}

if [ -f .env ]; then
  say ".env already exists — reusing it (delete it to re-run init)"
  if pg_volume_exists; then
    verify_db_auth
  fi
else
  # .env missing but a database volume exists: the volume's password cannot
  # be recovered (postgres stores only a hash), so the only paths are a
  # confirmed wipe or an abort.
  if pg_volume_exists; then
    warn "an existing database volume (deployments_pgdata) was detected, but .env is missing"
    warn "the original database password cannot be recovered from the volume"
    if [ -t 0 ]; then
      read -r -p "Wipe the volume and install fresh? ALL DATA WILL BE LOST [y/N] " ans
      case "$ans" in
        y|Y)
          docker volume rm deployments_pgdata >/dev/null 2>&1 \
            || die "failed to remove deployments_pgdata (is a container using it?)"
          say "database volume wiped — starting fresh"
          ;;
        *)
          die "aborted — restore the original .env, or remove the volume manually"
          ;;
      esac
    else
      die "no TTY, no .env, existing database volume — restore the original .env,
  or re-run from a terminal to choose whether to wipe it"
    fi
  fi
  if [ ! -t 0 ]; then
    die "no TTY for the interactive installer. Re-run from a terminal, or headless:
  docker run --rm -e INIT_DB_PASSWORD=... -e INIT_REDIS_PASSWORD=... \\
    -e INIT_ADMIN_PASSWORD=... crosslink:local init -out - --non-interactive --shape docker > .env"
  fi
  say "generating .env via 'crosslink init' (interactive)"
  # NOT `init -out - > .env`: docker's -t merges container stderr into the
  # client's stdout stream, so the redirect would swallow every prompt into
  # the file and leave a blank screen. Mount the working dir instead and let
  # init write the manifest directly; --user keeps the file owned by you
  # (SUDO_* so a sudo'd script still writes as the invoking user).
  docker run --rm -it --user "${SUDO_UID:-$(id -u)}:${SUDO_GID:-$(id -g)}" \
    -v "$(pwd)":/host crosslink:local init -out /host/.env
fi

# --- 6. start + health --------------------------------------------------------
say "starting the stack"
docker compose --env-file .env -f "$COMPOSE_FILE" up -d

say "waiting for the gateway to become healthy"
health_ok=0
for _ in $(seq 1 90); do
  if curl -fsS "http://localhost:${port}/health" >/dev/null 2>&1; then health_ok=1; break; fi
  sleep 2
done
if [ "$health_ok" -eq 1 ]; then
  say "CrossLink is up: http://localhost:${port}"
else
  die "gateway did not become healthy — inspect: docker compose --env-file .env -f $COMPOSE_FILE logs gateway"
fi

say "admin login: username 'admin', password = ADMIN_PASSWORD in .env (first login forces a change)"
say "BACK UP .env — ENCRYPTION_KEY is unrecoverable if lost"
say "no provider key yet? append 'DEMO_ENABLED=true' to .env and re-run this script"
