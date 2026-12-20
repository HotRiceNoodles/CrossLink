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
#   REF=v1.2.3                 ghcr tag to install (default: main)
#   CROSSLINK_IMAGE_TAG=<tag>  install an image already on this host instead
#                              of pulling/building (offline installs: docker
#                              load it first)
#   CROSSLINK_CN=0             build with the STANDARD dockerfiles instead of
#                              the CN-mirror ones (the default; the mirrors
#                              are reachable worldwide, so it costs nothing)
#   CROSSLINK_SOURCE_COMMIT=<sha>  the commit a source tree was cut from, when
#                              it has no .git (a tarball): lets upgrade.sh
#                              tell whether an update exists
#
# To upgrade an existing install use scripts/upgrade.sh instead of re-running
# this script: it scopes the change (frontend/backend/both), backs up the
# database first and can roll back.
#
set -euo pipefail

say() { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m==>\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m==>\033[0m %s\n' "$*" >&2; exit 1; }

cd "$(dirname "$0")/.."

GHCR_GW="ghcr.io/hotricenoodles/crosslink"
GHCR_FE="ghcr.io/hotricenoodles/crosslink-frontend"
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
  # Re-running over a live install: the port being held by THIS project's
  # frontend is fine — compose up -d reconciles it. Anything else is a real
  # conflict, including another CrossLink stack's frontend on the same host
  # (same image, different project): starting would fail or, worse, fight
  # over the shared image tags. Identified by the compose service label and
  # the published port, not by a guessed container name.
  own_fe=""
  for c in $(docker ps -q --filter "label=com.docker.compose.service=frontend" 2>/dev/null); do
    if docker port "$c" 2>/dev/null | grep -qE "^${port}/"; then own_fe="$c"; break; fi
  done
  if [ -n "$own_fe" ]; then
    say "port ${port} is held by the running CrossLink frontend ($(docker inspect --format '{{.Name}}' "$own_fe")) — continuing"
  else
    die "port ${port} is already in use by something else — export CL_SERVER_PORT=<other-port> and retry"
  fi
fi

# --- 3. network variant ------------------------------------------------------
# Which dockerfiles a LOCAL build uses. The CN ones (goproxy.cn, npmmirror)
# point at mirrors that are reachable from everywhere, so they are the safe
# default and cost nothing outside China; the standard ones are used only
# when asked for explicitly (CROSSLINK_CN=0).
#
# This is deliberately NOT decided by probing proxy.golang.org. Its
# reachability from a given network flaps — measured on one host as up during
# one run and down a minute later — and a wrong guess costs a build that
# hangs in `go mod download` with nothing in the log to say why. (The same
# applies to probing github.com: it says nothing about the Go proxy.)
CN=1
if [ "${CROSSLINK_CN:-}" = "0" ]; then
  CN=0
fi

# Local-build dockerfile per network variant (CN mirrors by default).
if [ "$CN" -eq 1 ]; then
  GW_DOCKERFILE="${GATEWAY_DOCKERFILE:-deployments/docker/Dockerfile.cn}"
  FRONTEND_DOCKERFILE="${FRONTEND_DOCKERFILE:-deployments/docker/Dockerfile.frontend.cn}"
else
  GW_DOCKERFILE="${GATEWAY_DOCKERFILE:-deployments/docker/Dockerfile}"
  FRONTEND_DOCKERFILE="${FRONTEND_DOCKERFILE:-deployments/docker/Dockerfile.frontend}"
fi

# --- 4. images: pull prebuilt, else build -------------------------------------
# source_identity -> the full commit the tree ON DISK is a snapshot of.
#
# Only two things may answer that: a git checkout, or the operator stating
# it for a source tarball (which has no .git). It is NOT read from the
# environment in general: scripts/upgrade.sh sources the state file, whose
# CROSSLINK_SOURCE_COMMIT is the commit of what is DEPLOYED — a different
# question. Honouring that here stamped the OLD commit onto a build of the
# NEW code, after which every check reported a pending update forever.
# Hence the opt-in flag: install.sh (which never sources the state file)
# sets it; upgrade.sh does not.
source_identity() {
  local c
  if [ "${CROSSLINK_ALLOW_ENV_COMMIT:-}" = "1" ]; then c="${CROSSLINK_SOURCE_COMMIT:-}"; else c=""; fi
  if [ -z "$c" ]; then c="$(git rev-parse HEAD 2>/dev/null)"; fi
  if [ -n "$c" ]; then echo "$c"; else echo none; fi
}
# source_date REV -> the commit's time (RFC3339), stable across rebuilds.
source_date() {
  git log -1 --format=%cI "$1" 2>/dev/null || true
}

# fetch_image GHCR_REPO LOCAL_TAG DOCKERFILE
#
# Pulls ghcr.io/<repo>:<tag> when reachable, else builds from DOCKERFILE; in
# both cases retags the result to LOCAL_TAG (crosslink:local) AND to
# <repo>:<version>, so the installed version stays addressable after :local
# moves on — that is what makes rollback possible.
#
# Prints EXACTLY the version tag on stdout (the caller captures it); every
# log line goes to stderr. Mixing the two corrupts the captured value.
#
# Version tag, most precise first:
#   <ref>            when REF names a release tag (v1.2.3)
#   git-<revision>   the image's own OCI revision label (set by CI)
#   local-<sha>      a local build in a git checkout
#   img-<digest>     anything else (a source tarball has no .git): stable
#                    for identical content, distinct for any change
# Env: REF overrides the ghcr tag (main / latest / v1.2.3).
#      CROSSLINK_IMAGE_TAG=<tag> uses an image already on this host instead
#      (offline / air-gapped installs: `docker load` the image first). The
#      version reported is that tag.
fetch_image() { # $1=image-on-ghcr  $2=local-tag  $3=dockerfile
  local repo="$1" local_tag="$2" dockerfile="$3"
  local ref="${REF:-main}" ver="" id
  local repo_local="${local_tag%:*}"
  if [ -n "${CROSSLINK_IMAGE_TAG:-}" ]; then
    # The loaded image may carry the ghcr name or the short local one.
    local src=""
    if docker image inspect "$repo:${CROSSLINK_IMAGE_TAG}" >/dev/null 2>&1; then
      src="$repo:${CROSSLINK_IMAGE_TAG}"
    elif docker image inspect "$repo_local:${CROSSLINK_IMAGE_TAG}" >/dev/null 2>&1; then
      src="$repo_local:${CROSSLINK_IMAGE_TAG}"
    else
      die "CROSSLINK_IMAGE_TAG=${CROSSLINK_IMAGE_TAG}: neither $repo:${CROSSLINK_IMAGE_TAG} nor $repo_local:${CROSSLINK_IMAGE_TAG} is on this host (docker load it first)"
    fi
    say "using the pre-loaded image $src" >&2
    docker tag "$src" "$local_tag" \
      || die "failed to tag $src as $local_tag"
    echo "${CROSSLINK_IMAGE_TAG}"
    return 0
  fi
  local why="ghcr.io unreachable"
  if [ -n "${CROSSLINK_NO_PULL:-}" ]; then why="CROSSLINK_NO_PULL"; fi
  # A reachable registry can return HTTP 401 for an anonymous /v2/ probe.
  if [ -z "${CROSSLINK_NO_PULL:-}" ] && timeout 8 curl -sS -o /dev/null https://ghcr.io/v2/ 2>/dev/null; then
    say "pulling $repo:$ref" >&2
    if timeout 300 docker pull -q "$repo:$ref" >/dev/null 2>&1; then
      docker tag "$repo:$ref" "$local_tag" || die "failed to stage $repo:$ref"
      if [ "$ref" != "main" ] && [ "$ref" != "latest" ]; then
        ver="$ref"
      else
        ver="git-$(docker inspect --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$repo:$ref" 2>/dev/null | cut -c1-12)"
      fi
    else
      warn "$repo:$ref pull failed — falling back to a local build" >&2
    fi
  else
    say "skipping the pull ($why) — building locally" >&2
  fi
  if [ -z "$ver" ]; then
    say "building $local_tag from $dockerfile" >&2
    local src_id src_date
    src_id="$(source_identity)"
    src_date="$(source_date "$src_id")"
    # COMMIT/DATE are build args so the binary depends on the source ONLY.
    # (Letting the Dockerfile run `date` made every build of the same source
    # a different image: scripts/upgrade.sh then saw a "new version" and
    # restarted the gateway although nothing had changed.)
    if [ "$src_id" = "none" ] || [ -z "$src_date" ]; then
      # Revision or commit time unknown. A FIXED date keeps identical content
      # building an identical binary, so "nothing changed" is still detected
      # by image id. The version is then named after the image itself.
      docker build -q -f "$dockerfile" -t "$local_tag" \
        --build-arg VERSION=local --build-arg COMMIT=none --build-arg DATE=1970-01-01T00:00:00Z . >/dev/null
    else
      docker build -q -f "$dockerfile" -t "$local_tag" \
        --build-arg VERSION="local-${src_id:0:12}" --build-arg COMMIT="$src_id" --build-arg DATE="$src_date" . >/dev/null
      ver="local-${src_id:0:12}"
    fi
  fi
  # Floating tag without a revision label, or a build outside git: name the
  # image by what it IS rather than where it came from.
  if [ -z "$ver" ] || [ "$ver" = "local-" ] || [ "$ver" = "git-" ]; then
    # Fail loudly: an unreadable id would otherwise produce the tag "img-",
    # a name that cannot be told apart from any other such build.
    id="$(docker inspect --format '{{.Id}}' "$local_tag" 2>/dev/null)" \
      || die "cannot read the id of $local_tag — is the docker daemon reachable?"
    ver="img-$(echo "$id" | cut -c8-19)"
  fi
  docker tag "$local_tag" "$repo_local:$ver" \
    || die "failed to tag $local_tag as $repo_local:$ver"
  echo "$ver"
}

# Images are built/pulled under a STAGING tag first. :local is what the
# running stack's compose file names, so re-pointing it before this script
# has decided to proceed (it may still abort on a missing .env or a foreign
# port) would leave `compose up` recreating a live deployment on an image
# nobody approved. :local is only moved at step 6, right before start.
cleanup_staging() { docker rmi crosslink:staging crosslink-frontend:staging >/dev/null 2>&1 || true; }
trap cleanup_staging EXIT
GW_VERSION="$(fetch_image "$GHCR_GW" crosslink:staging "${GW_DOCKERFILE:-deployments/docker/Dockerfile}")"
FE_VERSION="$(fetch_image "$GHCR_FE" crosslink-frontend:staging "${FRONTEND_DOCKERFILE:-deployments/docker/Dockerfile.frontend}")"
export GW_VERSION FE_VERSION

# --- 5. one-time init (or reuse) ----------------------------------------------
# Names are NOT hardcoded. The compose file declares a volume called
# `pgdata`; docker names it `<project>_pgdata`, where the project is the
# directory holding the compose file (here "deployments") unless
# COMPOSE_PROJECT_NAME or -p says otherwise. Guessing "deployments_pgdata"
# silently addresses the wrong volume when the tree lives in a directory
# with another name — and one of the things done with that name here is
# `docker volume rm`. So it is derived by the same rule and then CONFIRMED
# to exist; anything unexpected is "not found", never a licence to act.
#
# (`docker compose config` would be the proper source, but it needs .env to
# interpolate — and the place this matters most is when .env is gone.)
compose_project() {
  local p="${COMPOSE_PROJECT_NAME:-}"
  if [ -z "$p" ]; then p="$(basename "$(cd "$(dirname "$COMPOSE_FILE")" && pwd)")"; fi
  # How compose derives a project name from the DIRECTORY holding the
  # compose file (each case verified against `compose config`, not assumed):
  #   "CrossLink-1.2.0" -> crosslink-120     dots dropped
  #   "My Dir.Name"     -> mydirname         spaces dropped, lower-cased
  #   "under_score"     -> under_score       underlines KEPT
  # i.e. lower-case, then drop everything outside [a-z0-9_-]. (An explicit
  # -p / COMPOSE_PROJECT_NAME is stricter — it rejects upper case, dots and
  # underlines outright — so an install never runs under such a name.)
  printf '%s' "$p" | sed -e 's/[A-Z]/\l&/g' -e 's/[^a-z0-9_-]//g'
}
PG_VOLUME="$(compose_project)_pgdata"
pg_volume_exists() {
  [ -n "$PG_VOLUME" ] && docker volume inspect "$PG_VOLUME" >/dev/null 2>&1
}
# The postgres container of THIS project: the one mounting PG_VOLUME.
pg_container() {
  local cid
  for cid in $(docker ps -q --filter "label=com.docker.compose.service=postgres" 2>/dev/null); do
    if docker inspect --format '{{range .Mounts}}{{.Name}} {{end}}' "$cid" 2>/dev/null | grep -qF " $PG_VOLUME "; then
      echo "$cid"; return 0
    fi
  done
  return 1
}
# Remove the database volume — only when nothing has it mounted. The name is
# never trusted on its own: a container still using it means it is not ours
# to delete, or the stack is still up.
remove_pg_volume() {
  local users
  users="$(docker ps -a -q --filter "volume=$PG_VOLUME" 2>/dev/null | tr '\n' ' ')"
  if [ -n "$users" ]; then
    die "the database volume $PG_VOLUME is still in use by container(s):$users
Stop the stack first (docker compose --env-file .env -f $COMPOSE_FILE down), then re-run."
  fi
  docker volume rm "$PG_VOLUME" >/dev/null 2>&1 \
    || die "failed to remove the database volume $PG_VOLUME"
}

# verify_db_auth: start a throwaway postgres on the EXISTING volume and try
# the credentials from .env. A mismatch would otherwise only surface as a
# gateway SASL crash loop several layers later.
verify_db_auth() {
  # Never attach a second postgres to a volume the running stack owns —
  # two writers on one data dir corrupts it. If the stack is already up,
  # those credentials are evidently working.
  local running
  running="$(pg_container)"
  if [ -n "$running" ]; then
    say "stack already running with the existing volume — skipping credential probe"
    return 0
  fi
  local db_user db_name
  db_pw="$(sed -n 's/^DB_PASSWORD="\(.*\)"$/\1/p' .env | head -1)"
  [ -z "$db_pw" ] && db_pw="$(sed -n 's/^DB_PASSWORD=\(.*\)$/\1/p' .env | head -1)"
  db_user="$(sed -n 's/^DB_USER="\(.*\)"$/\1/p;s/^DB_USER=\(.*\)$/\1/p' .env | head -1)"; db_user="${db_user:-crosslink}"
  db_name="$(sed -n 's/^DB_NAME="\(.*\)"$/\1/p;s/^DB_NAME=\(.*\)$/\1/p' .env | head -1)"; db_name="${db_name:-crosslink}"
  say "verifying database credentials against the existing volume ($PG_VOLUME)"
  cid="$(docker run -d --rm \
    -v "$PG_VOLUME":/var/lib/postgresql/data \
    -e POSTGRES_PASSWORD=probe-placeholder postgres:16-alpine 2>/dev/null || true)"
  [ -z "$cid" ] && { warn "could not start a probe postgres — skipping verification"; return 0; }
  for _ in $(seq 1 30); do
    docker exec "$cid" pg_isready -U "$db_user" >/dev/null 2>&1 && break
    sleep 1
  done
  # Connect over the container's NON-loopback address: the official postgres
  # image trusts unix sockets AND 127.0.0.1/::1, so only an eth0 connection
  # actually exercises the password (scram) the gateway will use.
  if docker exec -e PGPASSWORD="$db_pw" "$cid" \
      sh -c 'psql -h "$(hostname -i)" -U "$1" -d "$2" -tc "SELECT 1"' _ "$db_user" "$db_name" >/dev/null 2>&1; then
    docker rm -f "$cid" >/dev/null 2>&1
    say "database credentials verified"
    return 0
  fi
  docker rm -f "$cid" >/dev/null 2>&1
  die "the DB_PASSWORD in .env does not match the existing database volume.
  PostgreSQL keeps the password from FIRST initialization. Restore the
  original .env (the running containers still hold it: scripts/upgrade.sh --recover-env),
  or start over — destroys all data:
    docker volume rm $PG_VOLUME"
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
    warn "an existing database volume ($PG_VOLUME) was detected, but .env is missing"
    warn "the original database password cannot be recovered from the volume"
    if [ -t 0 ]; then
      read -r -p "Wipe the volume and install fresh? ALL DATA WILL BE LOST [y/N] " ans
      case "$ans" in
        y|Y)
          remove_pg_volume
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
    -v "$(pwd)":/host crosslink:staging init -out /host/.env
fi

# FRESH_INIT: true only when this run creates a new admin user, i.e. when no
# database volume exists as the gateway is about to start — a brand-new
# install, a manually removed volume, or one just wiped above (so it is
# evaluated HERE, after every wipe decision, not earlier). It decides what
# the login hint at the end may claim: ADMIN_PASSWORD in .env is the INITIAL
# password, valid only until it is changed in the UI; afterwards the
# database is the sole authority and the value in .env is stale.
if pg_volume_exists; then FRESH_INIT=0; else FRESH_INIT=1; fi

# --- 6. start + health --------------------------------------------------------
# Every abort point is behind us: promote the staged images to the tag the
# compose file runs. The previously running image (if any) keeps its own
# version tag, so it stays addressable for scripts/upgrade.sh --rollback.
docker tag crosslink:staging crosslink:local
docker tag crosslink-frontend:staging crosslink-frontend:local
cleanup_staging
trap - EXIT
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
  # Installed versions — scripts/upgrade.sh reads this (rollback targets and
  # change detection). Only written once the stack is verified healthy, so
  # it never records a failed install.
  SRC_COMMIT="$(source_identity)"
  cat > .crosslink-state <<EOF
# Written by scripts/install.sh — what is installed right now.
# Do not edit by hand; scripts/upgrade.sh reads it.
CROSSLINK_GATEWAY_VERSION=$GW_VERSION
CROSSLINK_FRONTEND_VERSION=$FE_VERSION
# Commit the source tree was built from ("none" for a tarball of unknown
# revision). upgrade.sh --check compares it with upstream's head.
CROSSLINK_SOURCE_COMMIT=$SRC_COMMIT
EOF
else
  die "gateway did not become healthy — inspect: docker compose --env-file .env -f $COMPOSE_FILE logs gateway"
fi

if [ "$FRESH_INIT" -eq 1 ]; then
  say "admin login: username 'admin', password = ADMIN_PASSWORD in .env (the first login forces a change)"
  say "note: ADMIN_PASSWORD is the INITIAL password only. Once it is changed in the"
  say "      UI the database is the sole authority — editing it in .env later has"
  say "      no effect, and .env keeps the old value."
else
  say "admin login: username 'admin', with the password already set in the dashboard."
  say "note: ADMIN_PASSWORD in .env is the INITIAL password and is NOT updated when"
  say "      you change it in the UI — if that value no longer works, reset it from"
  say "      an admin session or the password-reset flow, not by editing .env."
fi
say "BACK UP .env — ENCRYPTION_KEY is unrecoverable if lost"
say "no provider key yet? append 'DEMO_ENABLED=true' to .env and re-run this script"
