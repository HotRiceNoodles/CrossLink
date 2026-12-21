#!/usr/bin/env bash
# CrossLink upgrader — updates an install made by scripts/install.sh.
#
#   bash scripts/upgrade.sh                 # frontend + backend
#   bash scripts/upgrade.sh --frontend      # frontend only
#   bash scripts/upgrade.sh --backend       # backend only
#   bash scripts/upgrade.sh --version v1.2.3
#   bash scripts/upgrade.sh --rollback      # back to the previously recorded versions
#   bash scripts/upgrade.sh --rollback --frontend
#   bash scripts/upgrade.sh --status        # what is installed + is upstream newer
#   bash scripts/upgrade.sh --check         # only ask: is there a newer commit?
#   bash scripts/upgrade.sh --recover-env   # rebuild a damaged .env from the running containers
#   bash scripts/upgrade.sh --self-test     # verify the exit-code contract below
#
# --check exit codes (for cron / CI): 0 up to date, 10 update available,
# 2 cannot reach upstream. A plain upgrade exits 3 when upstream moved but
# the local source tree was not updated (fetch it first: git pull).
#
# Those codes are a contract that cron jobs and CI depend on, so --self-test
# re-runs THIS script for each case in a throwaway directory and fails if any
# code has drifted. Run it after changing this file.
#
# How "is there an update" is decided — two layers, cheapest first:
#   1. commit hash: the installed commit vs. upstream's head, one tiny
#      `git ls-remote`. Equal => done in seconds, nothing is built.
#   2. image id:    only if the commit moved. The new image is built on a
#      staging tag and compared with the running one, so a commit that did
#      not change the image (docs, tests) does not restart anything.
#
# What an upgrade does, in order: fast-forward the checkout to the new commit
# (git installs only, clean checkout only — no more `git pull` by hand) ->
# back up the database (backend only, once a switch is certain; a failed
# backup aborts) -> fetch/build the new image(s) without touching the running
# containers -> switch -> wait for health -> if the gateway never becomes
# healthy, put the previous image AND the previous code back, and save the
# failed container's logs first so the cause can be read afterwards.
#
# Downtime: the frontend is swapped with a brief connection blip. The backend
# is a single replica, so its restart is a short outage (in-flight streams
# are drained first, up to 60s); schema migrations run at boot. Rolling the
# image back is schema-safe (expand-contract migrations — docs/rollback.md).
#
# Environment: REF (same as install.sh), CROSSLINK_NO_PULL=1 to build locally,
# CROSSLINK_NO_BACKUP=1 to skip the pre-upgrade backup (not recommended),
# CROSSLINK_UPSTREAM to point at a fork, CROSSLINK_NO_FETCH=1 to leave the
# checkout alone (the upgrade then stops with exit 3 if it is behind),
# CROSSLINK_FORCE=1 to build even when the tree is behind upstream (this
# installs the code that IS on disk; use only when that is what you want).
set -euo pipefail

say() { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m==>\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m==>\033[0m %s\n' "$*" >&2; exit 1; }

# remote_commit REF -> the hash that REF points at upstream.
# `git ls-remote` first: a few hundred bytes, no API rate limit, and it
# works where a full clone does not. The REST API is the fallback.
# Prints the hash, or nothing when upstream cannot be reached.
# (Defined up here: self_test needs it before anything else runs.)
remote_commit() { # $1=ref (branch, tag or "pull/N/head")
  local ref="${1:-main}" out
  out="$(timeout 20 git ls-remote "$UPSTREAM_GIT" "$ref" 2>/dev/null \
          | awk -v r="$ref" '$2==r || $2=="refs/heads/"r || $2=="refs/tags/"r {print $1; exit}')"
  if [ -n "$out" ]; then echo "$out"; return 0; fi
  timeout 15 curl -fsS -H "Accept: application/vnd.github.sha" \
    "$UPSTREAM_API/commits/$ref" 2>/dev/null | tr -d '[:space:]'
}

# Work in the install directory this script belongs to (the repo root). The
# self-test's child processes set CROSSLINK_INSTALL_DIR instead: deriving it
# from $0 would send them straight back to the real install, and they are
# meant to run against a throwaway copy.
if [ -n "${CROSSLINK_INSTALL_DIR:-}" ]; then
  cd "$CROSSLINK_INSTALL_DIR"
else
  cd "$(dirname "$0")/.."
fi

GHCR_GW="ghcr.io/hotricenoodles/crosslink"
GHCR_FE="ghcr.io/hotricenoodles/crosslink-frontend"
# Change detection goes to git, not ghcr: ls-remote is a few hundred bytes
# and stays reachable from networks where ghcr.io is not.
UPSTREAM_GIT="${CROSSLINK_UPSTREAM:-https://github.com/HotRiceNoodles/CrossLink.git}"
UPSTREAM_API="https://api.github.com/repos/HotRiceNoodles/CrossLink"
COMPOSE_FILE="deployments/docker-compose.prod.yaml"
STATE_FILE=".crosslink-state"
BACKUP_DIR="backups"

SCOPE="both"; WANT_VERSION=""; DO_ROLLBACK=0; SHOW_STATUS=0; DO_CHECK=0; DO_RECOVER_ENV=0; DO_SELF_TEST=0
while [ $# -gt 0 ]; do
  case "$1" in
    --frontend)  SCOPE="frontend" ;;
    --backend)   SCOPE="backend" ;;
    --version)   WANT_VERSION="${2:?--version needs a value}"; shift ;;
    --version=*) WANT_VERSION="${1#--version=}" ;;
    --rollback)  DO_ROLLBACK=1 ;;
    --status)    SHOW_STATUS=1 ;;
    --check)     DO_CHECK=1 ;;
    --recover-env) DO_RECOVER_ENV=1 ;;
    --self-test) DO_SELF_TEST=1 ;;
    -h|--help)   sed -n '2,/^set -euo/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) die "unknown argument: $1 (try --help)" ;;
  esac
  shift
done

# --- self-test: the exit-code contract, checked by running this script ------
# Every case below re-runs THIS file in a throwaway directory with just the
# preconditions it needs, and asserts the code documented in the header. It
# tests the real control flow — not a re-implementation — so a later edit that
# changes a code fails here instead of in somebody's cron job.
# Exit codes of --self-test itself: 0 all pass, 1 a case failed.
self_test() {
  local self; self="$(cd "$(dirname "$0")" && pwd)/$(basename "$0")"
  local pass=0 fail=0 T out rc
  T="$(mktemp -d)"
  # run LABEL WANT_RC [ARGS...] — in $T, with the stubs set up beforehand.
  run() {
    local label="$1" want="$2"; shift 2
    # The child is EXPECTED to fail in most cases, and under `set -e` a
    # non-zero command substitution aborts the assignment's caller. `|| true`
    # keeps the parent alive; the code is taken from the child directly.
    rc=0
    out="$(cd "$T" && CROSSLINK_SELFTEST_CHILD=1 CROSSLINK_INSTALL_DIR="$T" bash "$self" "$@" 2>&1)" || rc=$?
    if [ "$rc" -eq "$want" ]; then
      pass=$((pass + 1)); printf '  ok    %-52s exit %s\n' "$label" "$rc"
    else
      fail=$((fail + 1)); printf '  FAIL  %-52s exit %s, want %s\n' "$label" "$rc" "$want"
      printf '%s\n' "$out" | sed 's/\x1b\[[0-9;]*m//g' | grep -vE '^\s*$' | head -3 | sed 's/^/          /'
    fi
  }
  # fresh [env] [broken] — an empty install dir. With "env": a syntactically
  # complete .env AND a copy of the real compose file, so that what is under
  # test is .env itself and not a missing compose file. With "broken": a
  # truncated .env, as a bad edit or an interrupted write leaves behind.
  fresh() {
    rm -rf "$T"/* "$T"/.[!.]* 2>/dev/null
    # upgrade.sh lifts shared functions out of its sibling install.sh, so
    # the copy of the install is only complete with both scripts.
    mkdir -p "$T/scripts"
    cp "$self" "$T/scripts/$(basename "$self")"
    if [ -f "$(dirname "$self")/install.sh" ]; then cp "$(dirname "$self")/install.sh" "$T/scripts/"; fi
    if [ "${1:-}" = "env" ] || [ "${1:-}" = "broken" ]; then
      mkdir -p "$T/deployments"
      cp "$(dirname "$self")/../$COMPOSE_FILE" "$T/$COMPOSE_FILE"
    fi
    if [ "${1:-}" = "env" ]; then
      printf 'ADMIN_PASSWORD="self-test-admin-pass-000000"\nJWT_SECRET="%s"\nENCRYPTION_KEY="%s"\nGATEWAY_AUTH_KEY="self-test-gateway-key-000000"\nDB_PASSWORD="x"\nREDIS_PASSWORD="x"\nBILLING_CURRENCY="CNY"\nCRYPTO_MODE="standard"\nDB_USER="crosslink"\nDB_NAME="crosslink"\n' \
        "$(head -c 48 /dev/urandom | base64 | tr -d '\n')" "$(head -c 32 /dev/urandom | base64)" > "$T/.env"
    elif [ "${1:-}" = "broken" ]; then
      printf 'DB_NAME="crosslink"\nDB_PASSWORD="x"\n' > "$T/.env"
    fi
  }
  # state COMMIT — a state file recording COMMIT as the deployed revision.
  state() { printf 'CROSSLINK_GATEWAY_VERSION=x\nCROSSLINK_FRONTEND_VERSION=x\nCROSSLINK_SOURCE_COMMIT=%s\n' "$1" > "$T/.crosslink-state"; }
  local up; up="$(remote_commit main 2>/dev/null || true)"

  echo "self-test: $(basename "$0") exit-code contract"

  fresh;        run "not an install dir (no .env)            -> 1"   1 --status
  fresh;        run "unknown argument                         -> 1"   1 --bogus
  fresh;        run "--help                                  -> 0"   0 --help
  fresh;        run "--check, upstream state irrelevant w/o .env -> 1" 1 --check

  # Everything past this point goes through assert_env_usable, which asks
  # compose to parse .env — so it needs docker. Skip, don't fake a pass.
  if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
    printf '  skip  .env validation and --check cases (docker not available here)\n'
  else
    # A valid .env and the compose file present: the one thing missing is a
    # stack, so a command that only reads state must still answer.
    fresh env;  run "--check, revision not recorded       -> 2" 2 --check
    # A truncated .env must stop every command with 1 and name the problem.
    fresh broken; run "--status with a damaged .env           -> 1" 1 --status
    fresh broken; run "--check  with a damaged .env           -> 1" 1 --check
    fresh broken; run "upgrade  with a damaged .env           -> 1" 1 --backend
    if [ -n "$up" ]; then
      fresh env; state 0000000000000000000000000000000000000000; run "--check, deployed is behind        -> 10" 10 --check
      fresh env; state "$up";                                  run "--check, deployed equals upstream  -> 0" 0 --check
    else
      printf '  skip  --check cases needing upstream (unreachable from here)\n'
    fi
  fi

  rm -rf "$T"
  echo "self-test: $pass passed, $fail failed"
  [ "$fail" -eq 0 ]
}

# --self-test runs here: after its own definition, before the docker / .env
# preconditions below — its cases deliberately include directories with no
# .env and no stack. Its result IS the exit code; nothing follows it.
if [ "$DO_SELF_TEST" -eq 1 ]; then
  self_test
  exit $?
fi

# The docker preconditions are skipped only for the child processes of
# --self-test. Without that, a case like "not an install dir -> 1" would
# pass for the wrong reason on a machine without docker (it exits 1 at
# "docker not found" instead of at "no .env"), and a green run would prove
# nothing. The env var is set by self_test's run() and nowhere else.
if [ -z "${CROSSLINK_SELFTEST_CHILD:-}" ]; then
  command -v docker >/dev/null 2>&1 || die "docker not found"
  docker compose version >/dev/null 2>&1 || die "docker compose plugin not found"
  docker info >/dev/null 2>&1 || die "no access to the docker daemon — run with sudo or join the docker group"
fi
# --recover-env is the one command meant for a broken/missing .env, so it is
# exempt from the checks below (and never uses compose(), which needs one).
[ "$DO_RECOVER_ENV" -eq 1 ] || [ -f .env ] || die "no .env here — this is not an install directory (run scripts/install.sh first)"

compose() { docker compose --env-file .env -f "$COMPOSE_FILE" "$@"; }

# --- rebuild .env from the running containers -------------------------------------
# env_line KEY VALUE -> one manifest line, quoted the way `crosslink init`
# writes them (double quotes; a value cannot contain a newline from printenv).
env_line() { printf '%s="%s"\n' "$1" "$2"; }
# A damaged .env is recoverable exactly while the old containers are still
# up: they were created with every value baked into their environment. This
# reads them back and rewrites .env in the format `crosslink init` uses.
# It is deliberately narrow:
#   - writes ONLY .env (the damaged one is kept as .env.damaged-<timestamp>)
#   - never prints a value — they are the master key, the admin password,
#     the JWT secret. A recovery that leaks them to a terminal or a log
#     would be worse than the problem it solves.
#   - refuses if the gateway container is not running (nothing to read)
recover_env() {
  # The project's own gateway, not just any gateway on the host.
  local cid
  cid="$(docker ps -q --filter "label=com.docker.compose.service=gateway" \
          --filter "label=com.docker.compose.project.config_files" | head -1)"
  local own=""
  for c in $(docker ps -q --filter "label=com.docker.compose.service=gateway"); do
    if docker inspect --format '{{index .Config.Labels "com.docker.compose.project.working_dir"}}' "$c" 2>/dev/null \
       | grep -qxF "$(cd "$(dirname "$COMPOSE_FILE")/.." && pwd)"; then
      own="$c"; break
    fi
  done
  cid="${own:-$cid}"
  if [ -z "$cid" ]; then
    die "no running gateway container found — its environment is the only source of the lost values.
Start the stack if you can, or restore .env from your own backup."
  fi
  say "reading the configuration back from the running gateway container ($(docker inspect --format '{{.Name}}' "$cid"))"
  local tmp; tmp="$(mktemp)"
  {
    printf '# CrossLink install manifest — REBUILT by scripts/upgrade.sh --recover-env\n'
    printf '# on %s, from the environment of the running gateway container.\n' "$(date -Is)"
    printf '# The comments `crosslink init` wrote are not reproduced; the values are.\n'
    env_line ADMIN_PASSWORD   "$(docker exec "$cid" printenv CL_ADMIN_PASSWORD)"
    env_line JWT_SECRET       "$(docker exec "$cid" printenv CL_ADMIN_JWT_SECRET)"
    env_line ENCRYPTION_KEY   "$(docker exec "$cid" printenv CL_ENCRYPTION_KEY)"
    env_line GATEWAY_AUTH_KEY "$(docker exec "$cid" printenv CL_GATEWAY_AUTH_KEY)"
    env_line DB_PASSWORD      "$(docker exec "$cid" printenv CL_DATABASE_PASSWORD)"
    env_line REDIS_PASSWORD   "$(docker exec "$cid" printenv CL_REDIS_PASSWORD)"
    env_line BILLING_CURRENCY "$(docker exec "$cid" printenv CL_BILLING_CURRENCY)"
    env_line CRYPTO_MODE      "$(docker exec "$cid" printenv CL_CRYPTO_MODE)"
    env_line DB_USER          "$(docker exec "$cid" printenv CL_DATABASE_USER)"
    env_line DB_NAME          "$(docker exec "$cid" printenv CL_DATABASE_DBNAME)"
    env_line DB_SSLMODE       "$(docker exec "$cid" printenv CL_DATABASE_SSLMODE)"
    # Optional settings: only written when the container has a non-empty one.
    local pair short cl v
    for pair in "DEMO_ENABLED:CL_DEMO_ENABLED" "DEMO_API_KEY:CL_DEMO_API_KEY" "DEEPSEEK_API_KEY:DEEPSEEK_API_KEY"; do
      short="${pair%%:*}"; cl="${pair#*:}"
      v="$(docker exec "$cid" printenv "$cl" 2>/dev/null || true)"
      if [ -n "$v" ]; then env_line "$short" "$v"; fi
    done
  } > "$tmp" 2>/dev/null
  # Sanity before replacing anything: every required key with a real value.
  local k
  for k in ADMIN_PASSWORD JWT_SECRET ENCRYPTION_KEY GATEWAY_AUTH_KEY DB_PASSWORD; do
    if ! grep -qE "^${k}=\".+\"" "$tmp"; then
      rm -f "$tmp"
      die "could not read $k from the running container — .env was NOT touched"
    fi
  done
  if [ -f .env ]; then
    local keep=".env.damaged-$(date +%Y%m%d-%H%M%S)"
    cp -p .env "$keep"
    say "the damaged file was kept as $keep"
  fi
  cat "$tmp" > .env
  chmod 600 .env
  rm -f "$tmp"
  say "rebuilt .env: $(grep -cE '^[A-Z_]+=' .env) settings, $(stat -c %s .env) bytes, mode 600"
  # Prove the result without revealing it.
  assert_env_usable
  say "verified: compose accepts the rebuilt .env and the encryption key is well-formed"
}

# .env is the one file in an install that cannot be regenerated: lose
# ENCRYPTION_KEY and every stored provider secret is undecipherable. Yet the
# only check anywhere was "the file exists" — a truncated or half-written
# .env (a bad edit, a full disk, init interrupted) passes that, and the
# damage only shows when a container is next recreated with the wrong key.
# So the content is verified through compose's own parsing (identical
# quoting/escaping to what the stack really runs with) before anything else.
#
# gateway_env VAR -> the value compose gives the gateway container, or ""
gateway_env() { # $1=CL_*
  compose config 2>/dev/null \
    | awk '/^  gateway:/{g=1} g&&/^  [a-z]/&&!/^  gateway:/{g=0} g' \
    | grep -E "^\s+$1:" | head -1 | sed -E 's/^[^:]+: *//; s/^"(.*)"$/\1/; s/^'"'"'(.*)'"'"'$/\1/'
}
assert_env_usable() {
  local rendered v bytes mode
  if ! rendered="$(compose config 2>&1)"; then
    die ".env cannot be used by compose:
$(printf '%s\n' "$rendered" | grep -iE 'required variable|error' | head -3)
Fix it, or rebuild it from the running containers: bash scripts/upgrade.sh --recover-env"
  fi
  local problems=()
  v="$(gateway_env CL_ENCRYPTION_KEY)"
  if [ -z "$v" ]; then
    problems+=("ENCRYPTION_KEY is missing or empty — stored provider secrets could not be decrypted")
  elif ! bytes="$(printf '%s' "$v" | base64 -d 2>/dev/null | wc -c)" || [ "$bytes" -eq 0 ]; then
    problems+=("ENCRYPTION_KEY is not valid base64")
  else
    mode="$(gateway_env CL_CRYPTO_MODE)"
    if [ "$mode" = "gm" ] && [ "$bytes" -ne 16 ]; then
      problems+=("ENCRYPTION_KEY decodes to $bytes bytes, but CRYPTO_MODE=gm needs 16")
    elif [ "$mode" != "gm" ] && [ "$bytes" -ne 32 ]; then
      problems+=("ENCRYPTION_KEY decodes to $bytes bytes, but standard mode needs 32")
    fi
  fi
  for key in ADMIN_PASSWORD JWT_SECRET GATEWAY_AUTH_KEY DB_PASSWORD; do
    grep -qE "^${key}=\".+\"|^${key}=.+" .env || problems+=("$key is missing from .env")
  done
  if [ "${#problems[@]}" -gt 0 ]; then
    die ".env is incomplete or damaged — nothing was done:
$(printf '  - %s\n' "${problems[@]}")
The running containers still hold the last good values. Rebuild .env from them:
  bash scripts/upgrade.sh --recover-env"
  fi
}

# The image tags the compose file names (crosslink:local, …) are HOST-wide,
# while containers belong to a compose project. Two installs on one host
# therefore share the tags: upgrading either moves :local for both, and the
# other stack is recreated on a foreign image the next time it restarts.
# Refuse when containers of ANOTHER compose project run an image from these
# repositories — matched by repository, not by the :local tag. :local moves
# during an upgrade, so "who uses crosslink:local right now?" misses exactly
# the stack that was left behind on the old image, which is the one at risk.
#
# "Own" is decided by the compose PROJECT label, never by comparing container
# ids: `docker ps` prints 12-character ids while `compose ps -q` prints full
# ones, so an id-by-id comparison never matches and every container — this
# install's own included — would be reported as foreign.
assert_single_install() {
  local others="" cid img proj own_project
  own_project="$(compose config --format json 2>/dev/null \
                  | sed -n 's/.*"name":[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)"
  if [ -z "$own_project" ]; then
    # Without the project name nothing can be told apart, so do not guess.
    die "cannot determine this install's compose project — refusing to check for other stacks"
  fi
  for cid in $(docker ps -aq 2>/dev/null); do
    proj="$(docker inspect --format '{{index .Config.Labels "com.docker.compose.project"}}' "$cid" 2>/dev/null)"
    [ "$proj" = "$own_project" ] && continue
    img="$(docker inspect --format '{{.Config.Image}}' "$cid" 2>/dev/null)"
    case "$img" in
      crosslink|crosslink:*|crosslink-frontend|crosslink-frontend:*|ghcr.io/hotricenoodles/crosslink|ghcr.io/hotricenoodles/crosslink:*|ghcr.io/hotricenoodles/crosslink-frontend|ghcr.io/hotricenoodles/crosslink-frontend:*) ;;
      *) continue ;;
    esac
    others="$others $(docker inspect --format '{{.Name}}' "$cid" 2>/dev/null)${proj:+ (project $proj)}"
  done
  if [ -n "$others" ]; then
    die "another CrossLink stack on this host uses the same image names:$others
  Both installs share the tags crosslink:local / crosslink-frontend:local, so
  upgrading this one would switch the other to whatever this upgrade builds.
  Run one install per host, or give the second its own image names."
  fi
}

# --- what is installed vs. what is published -------------------------------------
#
# A commit hash is the cheapest reliable change signal: one tiny request
# instead of a multi-minute build. It is a HINT, not proof — a commit that
# only touched docs is still "new" — so after building, the image-id
# comparison below decides whether a restart is actually warranted.
#
# installed_commit: the commit of the code that is DEPLOYED. Only the state
# file knows that — it records what was built and switched in. It is
# deliberately NOT `git rev-parse HEAD`: the tree moves the moment `git pull`
# finishes, long before anything is built, so reading the tree would make
# --check say "up to date" while the OLD code is still running.
# There is also no "grep the hash out of the binary" fallback: a Go binary
# holds a hundred-odd unrelated 40-hex strings (crypto constants, test
# vectors), so the first match is indistinguishable from a commit id and
# would yield a confidently wrong answer. Unknown is reported as unknown.
installed_commit() {
  local c=""
  if [ -f "$STATE_FILE" ]; then
    # shellcheck disable=SC1090
    c="$(. "$STATE_FILE" 2>/dev/null; echo "${CROSSLINK_SOURCE_COMMIT:-}")"
  fi
  case "$c" in
    none|"") return 1 ;;
    *[!0-9a-f]*) return 1 ;;
    ?*) echo "$c"; return 0 ;;
  esac
  return 1
}
# tree_commit: the commit checked out on disk right now ("" without .git).
# This is what a local build WOULD compile.
tree_commit() { git rev-parse HEAD 2>/dev/null || echo ""; }

# ghcr_unreachable: true when the images will have to be BUILT locally
# (registry not reachable, or pulls disabled) — i.e. when the source tree is
# the input. When a prebuilt image can be pulled, the tree is irrelevant.
ghcr_unreachable() {
  [ -n "${CROSSLINK_NO_PULL:-}" ] && return 0
  ! timeout 8 curl -fsS -o /dev/null https://ghcr.io/v2/ 2>/dev/null
}

# fetch_source COMMIT — bring this git checkout to COMMIT by fast-forward.
#
# The first half of an upgrade that used to be left to the operator. A local
# build compiles whatever is on disk, so the tree must reach COMMIT before
# anything is built; stopping with "run git pull first" was safe but only
# added a step — and an escape hatch (CROSSLINK_FORCE) that installs the old
# code under the new version's name.
#
# What it will and will not do:
#   - fast-forward only: no merge commit, no rebase, no conflict resolution
#   - only on a clean checkout on a branch. Local modifications, commits of
#     its own, or a detached HEAD are somebody's work in progress; the
#     script stops and says so instead of deciding for them.
#   - untracked files are left alone (.env, .crosslink-state, backups/ live
#     here) and never block the fetch
#   - records the commit it started from, so a failed upgrade puts the code
#     back next to the image it rolled back to
#
# Records the commit it started from in .git/crosslink-tree-before, so a
# failed upgrade puts the code back next to the image it rolled back to. (A
# file, not a shell variable: the value has to survive however the function
# is called — in a pipeline, a subshell, or sourced by a test harness.)
#
# Returns non-zero (after saying why) when it could not or should not fetch.
fetch_source() { # $1=commit to reach
  local want="$1" branch dirty
  if [ -n "${CROSSLINK_NO_FETCH:-}" ]; then
    warn "CROSSLINK_NO_FETCH is set: not fetching. The code on disk is $(git rev-parse --short=12 HEAD 2>/dev/null)."
    return 1
  fi
  branch="$(git rev-parse --abbrev-ref HEAD 2>/dev/null)"
  case "$branch" in ""|HEAD|"(no branch)")
    warn "this checkout is not on a branch (detached HEAD at $(git rev-parse --short=12 HEAD 2>/dev/null)), so the new code was not fetched."
    warn "Check out a branch (git checkout main) or update the tree yourself, then re-run. Nothing was done."
    return 1 ;;
  esac
  # Tracked files only: untracked ones are the install's own state.
  if [ -n "$(git status --porcelain --untracked-files=no 2>/dev/null)" ]; then
    warn "this checkout has local modifications, so the new code was not fetched:"
    git status --porcelain --untracked-files=no | head -8 | sed 's/^/    /'
    # The scripts themselves are tracked files. Replacing one by hand to get
    # a newer version is a common way to end up here — and it blocks every
    # later upgrade, because the rule that protects local work now protects
    # the hand-edited script from the very update that contains it.
    if git status --porcelain --untracked-files=no | grep -qE '^.. scripts/'; then
      warn "Among them is a file under scripts/. This script cannot fast-forward a tree"
      warn "that modifies itself. To take the published version of the scripts:"
      warn "    git stash push -- scripts/      (keeps your copy: git stash pop restores it)"
      warn "then re-run the upgrade. Nothing was done."
    else
      warn "Commit or stash them, then re-run. Nothing was done."
    fi
    return 1
  fi
  say "fetching ${want:0:12} (fast-forward on $branch)"
  if ! git fetch -q origin "$branch" 2>/dev/null; then
    warn "could not reach the git remote. Nothing was changed; retry when the network allows."
    return 1
  fi
  if [ "$(git rev-parse HEAD)" = "$want" ]; then
    say "the checkout is already at ${want:0:12}"
    return 0
  fi
  # What the remote branch has that this one does not — and the reverse.
  local behind ahead
  read -r behind ahead <<<"$(git rev-list --left-right --count "origin/$branch...HEAD" 2>/dev/null)"
  if [ "${ahead:-0}" -gt 0 ]; then
    warn "this branch has $ahead commit(s) of its own, so it was not fast-forwarded."
    warn "Rebase or merge them yourself, then re-run. Nothing was done."
    return 1
  fi
  git rev-parse HEAD > "$(git rev-parse --git-dir)/crosslink-tree-before"
  if ! git merge -q --ff-only "origin/$branch" 2>/dev/null; then
    warn "the fast-forward to origin/$branch did not apply cleanly. Nothing was built."
    warn "Resolve it by hand (git status), then re-run."
    rm -f "$(git rev-parse --git-dir)/crosslink-tree-before"
    return 1
  fi
  say "code updated: $(cut -c1-12 "$(git rev-parse --git-dir)/crosslink-tree-before") -> $(git rev-parse --short=12 HEAD)"
  [ "$(git rev-parse HEAD)" = "$want" ]
}

# restore_source — undo fetch_source after a failed upgrade, so the tree and
# the image that was rolled back to are the same code again.
#
# Only when this run moved the tree (the record file exists) and the tree is
# still clean. fetch_source was a fast-forward, so moving the branch back to
# where it was is the exact inverse; the upgrade itself never touches a
# tracked file, so a dirty tree here means the operator changed something
# during the upgrade, and that is not overwritten.
restore_source() {
  local rec before
  rec="$(git rev-parse --git-dir 2>/dev/null)/crosslink-tree-before"
  [ -s "$rec" ] || return 0
  before="$(cat "$rec")"
  if [ -n "$(git status --porcelain --untracked-files=no 2>/dev/null)" ]; then
    warn "the checkout has local modifications, so the code was left at $(git rev-parse --short=12 HEAD)"
    warn "instead of being put back to ${before:0:12}. The running image is the previous version."
    return 0
  fi
  if git reset -q --hard "$before" 2>/dev/null; then
    say "code put back to ${before:0:12}, matching the restored image"
  else
    warn "could not put the code back to ${before:0:12}; the running image is the previous version."
  fi
  rm -f "$rec"
}

# remote_commit REF -> the hash that REF points at upstream.
# `git ls-remote` first: a few hundred bytes, no API rate limit, and it
# works where a full clone does not. The REST API is the fallback.
# Prints the hash, or nothing when upstream cannot be reached.
# Move a service's :local tag to another local tag of the same repository.
promote() { # $1=gateway|frontend  $2=source tag
  case "$1" in
    gateway)  docker tag "crosslink:$2" crosslink:local ;;
    frontend) docker tag "crosslink-frontend:$2" crosslink-frontend:local ;;
    *) return 2 ;;
  esac
}

# Apply a new image to exactly the named services and nothing else.
#   --no-build  never let compose rebuild from the checkout
#   --no-deps   never (re)start postgres/redis/the other component
# Only ever call it with the services that were selected: passing an
# untouched service makes compose reconcile it against its :local tag, which
# may not be the image it is running.
#
# Usage: switch gateway[:TAG] [frontend[:TAG]]
# The service's :local tag is moved to :TAG (default: staging) IMMEDIATELY
# before its container is recreated, so :local never points at an image that
# was not approved for a running stack — not even if this script dies
# halfway. A service named without a tag is recreated on its current :local.
switch() { # services...
  local svc tag services=()
  for svc in "$@"; do
    tag="${svc#*:}"; svc="${svc%%:*}"
    if [ "$tag" != "$svc" ]; then
      promote "$svc" "$tag" || die "cannot promote the $svc image '$tag' — nothing was switched"
    fi
    services+=("$svc")
  done
  compose up -d --no-build --no-deps "${services[@]}" >/dev/null
}

# Running image ids (empty when the container does not exist).
# Container names come from compose itself, not from a hardcoded
# "<project>-<service>-1" guess: the project name defaults to the compose
# file's DIRECTORY (hence "deployments-…" here), which changes if the file is
# moved or -p is passed. Resolving it once means every lookup below targets
# the stack this directory really owns.
# compose_cid SERVICE -> container id ("" when it does not exist)
compose_cid() { compose ps -q "$1" 2>/dev/null | head -1; }
image_id() { docker inspect --format '{{.Image}}' "$(compose_cid "$1")" 2>/dev/null || true; }
# "<state>" or "<state>/<health>"; services without a healthcheck (the
# frontend) have no .State.Health key at all, so it is read separately —
# one template reading both would fail for them.
container_state() {
  local cid s h
  cid="$(compose_cid "$1")"
  if [ -z "$cid" ]; then echo "absent"; return 0; fi
  s="$(docker inspect --format '{{.State.Status}}' "$cid" 2>/dev/null)" || { echo "absent"; return 0; }
  h="$(docker inspect --format '{{.State.Health.Status}}' "$cid" 2>/dev/null)" || h=""
  if [ -n "$h" ]; then echo "$s/$h"; else echo "$s"; fi
}

# --- current / recorded versions -------------------------------------------------
# "Current" is what the containers are running right now; "previous" is what
# the state file recorded at the last successful install or upgrade. A tag
# must resolve to exactly that image id to count, so a retagged :local can
# never be mistaken for the old version.
version_of_id() { # $1=repo (crosslink | crosslink-frontend)  $2=image id
  local id t
  # Exact repository match: `docker image ls crosslink` is a prefix filter
  # and would also list crosslink-frontend's tags. :local and :staging are
  # moving/scratch tags, never versions. Specific tags (v1.2.3, git-…, img-…)
  # are preferred over the floating :main / :latest when several name the
  # same image.
  for t in $(docker image ls --format '{{.Repository}}:{{.Tag}}' \
              | awk -F: -v r="$1" '$1==r && $2!="local" && $2!="staging" {print $2}' \
              | awk '{ if ($0=="main" || $0=="latest") print "zz-" $0; else print }' | sort | sed 's/^zz-//' 2>/dev/null); do
    id="$(docker inspect --format '{{.Id}}' "$1:$t" 2>/dev/null || true)"
    if [ -n "$id" ] && [ "$id" = "$2" ]; then echo "$1:$t"; return 0; fi
  done
  return 1
}

# running_version REPO COMPONENT RECORDED
# The version a container is running, as a bare tag. The recorded version is
# trusted when it really names the running image (it is the name the upgrade
# deliberately chose); otherwise the image's tags are scanned, and an image
# with no version tag is reported by id so it is never confused with one.
running_version() { # $1=repo  $2=component  $3=recorded (may be empty)
  local id v
  id="$(image_id "$2")"
  if [ -z "$id" ]; then echo "-"; return 0; fi
  if [ -n "$3" ] && [ "$(docker inspect --format '{{.Id}}' "$1:$3" 2>/dev/null)" = "$id" ]; then
    echo "$3"; return 0
  fi
  if v="$(version_of_id "$1" "$id")"; then echo "${v#"$1":}"; return 0; fi
  echo "untagged@$(echo "$id" | cut -c8-19)"
}

read_state() { # sets STATE_GW / STATE_FE
  STATE_GW=""; STATE_FE=""
  # shellcheck disable=SC1090
  [ -f "$STATE_FILE" ] && . "$STATE_FILE"
  STATE_GW="${CROSSLINK_GATEWAY_VERSION:-}"; STATE_FE="${CROSSLINK_FRONTEND_VERSION:-}"
  CROSSLINK_GATEWAY_VERSION=""; CROSSLINK_FRONTEND_VERSION=""
  # The state file's commit is what is DEPLOYED. Leaving it in the
  # environment lets it leak into code that asks a different question —
  # source_identity() (shared with install.sh) reads this very variable,
  # and did, labelling a build of the new code with the old commit.
  CROSSLINK_SOURCE_COMMIT=""
}

show_status() {
  read_state
  local s repo v r
  printf '%-9s %-26s %-18s %s\n' SERVICE RUNNING-VERSION STATE RECORDED
  for s in gateway frontend; do
    repo="crosslink"; r="$STATE_GW"
    if [ "$s" = frontend ]; then repo="crosslink-frontend"; r="$STATE_FE"; fi
    v="$(running_version "$repo" "$s" "$r")"
    # The running image and the record disagree: somebody switched images
    # outside this script (a manual compose up / install.sh). Say so — the
    # next --rollback would otherwise act on stale information.
    if [ -n "$r" ] && [ "$v" != "$r" ]; then r="$r  (MISMATCH)"; fi
    if [ -z "$r" ]; then r="(not recorded yet)"; fi
    printf '%-9s %-26s %-18s %s\n' "$s" "$v" "$(container_state "$s")" "$r"
  done
  echo
  echo "Upgrade:   bash scripts/upgrade.sh [--frontend|--backend] [--version TAG]"
  echo "Check:     bash scripts/upgrade.sh --check        (exit 0 = latest, 10 = update, 2 = unknown)"
  echo "Rollback:  bash scripts/upgrade.sh --rollback [--frontend|--backend]"
  # Worth saying on every status: the upgrade never touches .env, and a
  # stale ADMIN_PASSWORD there is the most common "I can't log in after
  # upgrading" report. It is the INITIAL password only; the database is the
  # authority once it has been changed in the UI.
  echo "Note:      an upgrade changes images only — passwords, API keys and .env are"
  echo "           left as they are. ADMIN_PASSWORD in .env is the INITIAL admin"
  echo "           password; after it is changed in the UI, the value in .env is stale."
}

# --- fetch: reuse install.sh's logic ---------------------------------------------
# Sourcing the installer would run it, so lift fetch_image out of the file by
# line range. One implementation, no drift between install and upgrade.
load_fetch_image() {
  local fn start end
  # fetch_image is self-contained apart from these two helpers; all three are
  # lifted so install and upgrade build images exactly the same way.
  for fn in source_identity source_date fetch_image; do
    start="$(grep -n "^${fn}() {" scripts/install.sh | cut -d: -f1)"
    end="$(awk -v s="$start" 'NR>s && /^}/ {print NR; exit}' scripts/install.sh)"
    if [ -z "$start" ] || [ -z "$end" ]; then
      die "could not locate the function '$fn' in scripts/install.sh — the installer and this script are out of sync; update both from the same commit"
    fi
    eval "$(sed -n "${start},${end}p" scripts/install.sh)"
  done
}

# --- backup -----------------------------------------------------------------------
# What the pre-upgrade backup protects: the CONFIGURATION. A new version may
# run schema migrations at boot, and what a bad migration destroys is users,
# providers, keys, rules — tables that stay small no matter how long the
# gateway runs. The bulk of a long-lived database is something else entirely:
# per-request and time-series tables that grow with traffic (usage_logs alone
# is never deleted — it is the financial audit trail), which are also the
# slow and expensive part of a pg_dump.
#
# So the upgrade dump keeps every table's SCHEMA but skips the DATA of the
# high-volume tables. That makes its time and size independent of how much
# traffic the gateway has served, which is the whole point: an upgrade must
# not take an hour on a big installation.
#
# What it costs: restoring this dump leaves the log/metric tables empty. It
# is the right recovery for "the new version's migration broke my data" and
# NOT a substitute for a real backup policy — keep a scheduled full pg_dump
# (docs/deployment.md#backups) for history.
#
# CROSSLINK_BACKUP_MODE=full restores the old behaviour (everything, minus
# nothing) for installations that prefer one complete file per upgrade.
#
# High-volume tables: data excluded. Matched by prefix, so time-partitioned
# children (mcp_tool_call_logs_2026_01, …) are covered by their parent name.
CROSSLINK_VOLUME_TABLES="${CROSSLINK_VOLUME_TABLES:-usage_logs
mcp_tool_call_logs
guard_events
guard_traces
guard_ingest_tokens
guardrail_alert_logs
agent_toolset_events
behavior_anomalies
behavior_rollups
behavior_fingerprints
behavior_seen_categories
behavior_baselines
budget_alert_events
budget_snapshots
datalens_daily_metrics
datalens_hourly_metrics
datalens_tool_daily_metrics
insights
optimization_actions
compliance_incidents
upstream_bill_lines
routing_classifier_samples
routing_classifier_evals}"

backup_database() {
  if [ "${CROSSLINK_NO_BACKUP:-}" = "1" ]; then
    warn "skipping the database backup (CROSSLINK_NO_BACKUP=1)"
    return 0
  fi
  local db_user db_name out mode
  db_user="$(sed -n 's/^DB_USER="\(.*\)"$/\1/p;s/^DB_USER=\(.*\)$/\1/p' .env | head -1)"
  db_name="$(sed -n 's/^DB_NAME="\(.*\)"$/\1/p;s/^DB_NAME=\(.*\)$/\1/p' .env | head -1)"
  db_user="${db_user:-crosslink}"; db_name="${db_name:-crosslink}"
  mkdir -p "$BACKUP_DIR"
  mode="${CROSSLINK_BACKUP_MODE:-config}"
  case "$mode" in
    config|full) ;;
    *) die "CROSSLINK_BACKUP_MODE must be 'config' or 'full', got '$mode'" ;;
  esac
  out="$BACKUP_DIR/pre-upgrade-$(date +%Y%m%d-%H%M%S).sql.gz"
  local pg
  pg="$(compose_cid postgres)"
  if [ -z "$pg" ]; then
    die "the postgres container of this stack was not found — is the stack up? (docker compose ps)"
  fi
  # The stack's own postgres is the only writer, so pg_dump through it is
  # consistent; no second process touches the data volume.
  local excl=()
  if [ "$mode" = "config" ]; then
    local t
    for t in $CROSSLINK_VOLUME_TABLES; do
      excl+=("--exclude-table-data=public.${t}")
      # Trailing wildcard: partitions of a time-partitioned table.
      excl+=("--exclude-table-data=public.${t}_*")
    done
    say "backing up configuration to $out (schema of all tables + data of all but $(echo $CROSSLINK_VOLUME_TABLES | wc -w) high-volume tables)"
  else
    say "backing up the whole database to $out"
  fi
  # "${excl[@]}" alone would trip `set -u` on bash < 4.4 when the array is
  # empty (full mode); the + form expands to nothing instead.
  if ! docker exec "$pg" pg_dump -U "$db_user" "$db_name" ${excl[@]+"${excl[@]}"} | gzip > "$out"; then
    rm -f "$out"
    die "database backup failed — upgrade aborted, nothing was changed"
  fi
  # An empty or truncated dump is worse than none: fail if it looks wrong.
  if [ "$(gzip -dc "$out" | wc -c)" -lt 1000 ]; then
    rm -f "$out"
    die "database backup looks empty — upgrade aborted, nothing was changed"
  fi
  LAST_BACKUP="$out"
  LAST_BACKUP_MODE="$mode"
  # Retention: every upgrade and rollback leaves a dump here; without a cap
  # they grow without bound. Keep the newest CROSSLINK_KEEP_BACKUPS (5).
  local keep="${CROSSLINK_KEEP_BACKUPS:-5}"
  if [ "$keep" -gt 0 ] 2>/dev/null; then
    ls -1t "$BACKUP_DIR"/pre-upgrade-*.sql.gz 2>/dev/null | tail -n +"$((keep + 1))" | while read -r old; do
      rm -f "$old"
    done
  fi
}

# Restore the dump into the running postgres (rollback path, schema damage only).
restore_database() {
  [ -n "${LAST_BACKUP:-}" ] || return 0
  local db_user db_name
  db_user="$(sed -n 's/^DB_USER="\(.*\)"$/\1/p;s/^DB_USER=\(.*\)$/\1/p' .env | head -1)"
  db_name="$(sed -n 's/^DB_NAME="\(.*\)"$/\1/p;s/^DB_NAME=\(.*\)$/\1/p' .env | head -1)"
  warn "restoring the database from $LAST_BACKUP"
  local pg
  pg="$(compose_cid postgres)"
  if [ -z "$pg" ]; then
    warn "postgres container not found — cannot restore; load $LAST_BACKUP manually"
    return 0
  fi
  compose stop gateway >/dev/null 2>&1 || true
  gzip -dc "$LAST_BACKUP" | docker exec -i "$pg" \
    psql -U "${db_user:-crosslink}" -d "${db_name:-crosslink}" -v ON_ERROR_STOP=0 -q >/dev/null 2>&1 \
    || warn "database restore reported errors — inspect $LAST_BACKUP and the postgres logs"
  compose start gateway >/dev/null 2>&1 || true
}

# --- health -----------------------------------------------------------------------
# Capture why the NEW gateway failed, BEFORE rollback recreates the
# container and destroys that evidence. Without this the only hint would be
# "see the gateway logs" — which then show the healthy old version starting.
capture_failure() { # $1=path
  local p="$1" cid
  # -a: the failed container may have exited already; `ps -q` only lists
  # running ones and would then capture nothing.
  cid="$(compose ps -a -q gateway 2>/dev/null | head -1)"
  {
    echo "# gateway startup failure captured $(date -Is) — target image: ${NEW_GW:-?}"
    echo "# container state at failure:"
    docker inspect --format 'status={{.State.Status}} health={{.State.Health.Status}} restarts={{.RestartCount}} exitcode={{.State.ExitCode}} oom={{.State.OOMKilled}} started={{.State.StartedAt}}' \
      "$cid" 2>&1 | head -5
    echo "# --- last 80 log lines of the failed container ---"
    docker logs --tail 80 "$cid" 2>&1
  } > "$p" 2>/dev/null || true
  # Classify the common causes so the summary says more than "unhealthy".
  # Ordered: the first matching signature wins, so put the most specific first.
  FAILED_REASON="$(awk '
    /password authentication failed|28P01/ {print "the database rejected the configured credentials (stale DB password vs. the data volume?)"; exit}
    /syntax error|executable file not found|no such file or directory.*crosslink|permission denied/ && !/migrations/ {
      print "the container failed before the app started (entrypoint/image is broken)"; exit}
    /panic:/ {print "the gateway process panicked"; exit}
    /migration/ && /[Ff]ail|[Ee]rror|panic/ {print "a database migration failed"; exit}
    /connection refused|dial tcp|no such host|i\/o timeout|context deadline exceeded/ {print "a dependency (postgres/redis) was unreachable"; exit}
    /address already in use/ {print "the listen port is already taken"; exit}
    /invalid config|failed to load config|insecure default|refusing to start/ {print "the configuration was rejected at startup"; exit}
    /exit code|exited/ {print "the gateway process exited during startup"; exit}' "$p" 2>/dev/null)"
  [ -n "$FAILED_REASON" ] || FAILED_REASON="the gateway did not report healthy in time (no recognised error — see the log)"
}

wait_healthy() { # $1=seconds
  local i cid
  for i in $(seq 1 "$1"); do
    cid="$(compose_cid gateway)"
    if [ -n "$cid" ] \
       && curl -fsS -o /dev/null --max-time 3 "http://localhost:${CL_SERVER_PORT:-80}/health" 2>/dev/null \
       && [ "$(docker inspect --format '{{.State.Health.Status}}' "$cid" 2>/dev/null)" = "healthy" ]; then
      return 0
    fi
    sleep 2
  done
  return 1
}

# write_state GATEWAY FRONTEND [SOURCE_COMMIT]
# The third field is what change detection reads, so every writer must carry
# it: dropping it would silently turn the next --check into "unknown".
write_state() {
  cat > "$STATE_FILE" <<EOF
# Written by scripts/upgrade.sh — what is installed right now.
# Do not edit by hand; scripts/upgrade.sh reads it.
CROSSLINK_GATEWAY_VERSION=$1
CROSSLINK_FRONTEND_VERSION=$2
# Commit the running images were built from ("none" if unknown).
CROSSLINK_SOURCE_COMMIT=${3:-${SOURCE_COMMIT_AFTER:-none}}
EOF
}

#===================================================================================
load_fetch_image

# --- is there anything newer upstream? (read-only, no docker changes) -----------
# Sets UPDATE_AVAILABLE to "0" (deployed commit == upstream), "1" (upstream
# is ahead of what is deployed) or "" (cannot tell), plus UPDATE_NOTE.
# "Cannot tell" is kept distinct from "update available": it must neither
# claim an update that may not exist nor block an upgrade — the caller then
# falls back to building and comparing image ids, which needs no commit.
#
# Three revisions are in play and must not be confused:
#   installed  what is running            (state file)
#   tree       what is on disk to build   (git HEAD)
#   remote     what upstream published    (ls-remote)
# `git pull` moves "tree" only; an upgrade is what moves "installed".
check_upstream() { # $1=ref
  REMOTE_COMMIT="$(remote_commit "${1:-main}")"
  LOCAL_COMMIT="$(installed_commit)" || LOCAL_COMMIT=""
  TREE_COMMIT="$(tree_commit)"
  UPDATE_AVAILABLE=""; UPDATE_NOTE=""
  if [ -z "$REMOTE_COMMIT" ]; then
    UPDATE_NOTE="upstream unreachable"; return 0
  fi
  if [ -z "$LOCAL_COMMIT" ]; then
    UPDATE_NOTE="the deployed revision is not recorded (source-tarball install)"; return 0
  fi
  if [ "$REMOTE_COMMIT" = "$LOCAL_COMMIT" ]; then
    UPDATE_AVAILABLE=0; UPDATE_NOTE="the deployed revision equals upstream"
  else
    UPDATE_AVAILABLE=1; UPDATE_NOTE="upstream is ahead of the deployed revision"
  fi
}

# Rebuilding .env is the escape hatch for a damaged one, so it runs before
# the check that would otherwise stop the script.
if [ "$DO_RECOVER_ENV" -eq 1 ]; then
  recover_env
  exit 0
fi

# From here on every path either changes images or reports on them using
# compose, so the configuration must be whole. --check and --status are
# read-only but still need a usable .env to resolve the stack.
assert_env_usable

if [ "$SHOW_STATUS" -eq 1 ]; then
  show_status
  check_upstream "${REF:-main}"
  case "$UPDATE_AVAILABLE" in
    0) echo "Updates  : none — this install is at the latest commit (${REMOTE_COMMIT:0:12})" ;;
    1) echo "Updates  : AVAILABLE — upstream is at ${REMOTE_COMMIT:0:12}, this install at ${LOCAL_COMMIT:0:12}" ;;
    *) echo "Updates  : cannot tell — $UPDATE_NOTE" ;;
  esac
  exit 0
fi

if [ "$DO_CHECK" -eq 1 ]; then
  # Exit codes are the machine-readable answer (for cron / CI):
  #   0 = up to date   10 = update available   2 = cannot determine
  check_upstream "${REF:-main}"
  if [ "$UPDATE_AVAILABLE" = "0" ]; then
    say "up to date (${REMOTE_COMMIT:0:12})"; exit 0
  elif [ "$UPDATE_AVAILABLE" = "1" ]; then
    say "update available: installed ${LOCAL_COMMIT:0:12} -> upstream ${REMOTE_COMMIT:0:12}"; exit 10
  elif [ -z "$REMOTE_COMMIT" ]; then
    warn "cannot determine — $UPDATE_NOTE"; exit 2
  else
    warn "cannot determine — $UPDATE_NOTE (upstream is at ${REMOTE_COMMIT:0:12})."
    warn "To enable fast checks, record what this tree is — add to $STATE_FILE:"
    warn "  CROSSLINK_SOURCE_COMMIT=<full commit hash>"
    exit 2
  fi
fi

# Which dockerfiles a LOCAL build uses. The CN ones (goproxy.cn, npmmirror)
# point at mirrors that are reachable from everywhere, so they are the safe
# default; the standard ones are used only when asked for explicitly
# (CROSSLINK_CN=0). This is NOT decided by probing proxy.golang.org: its
# reachability from a given network flaps — one run of this script measured
# it as up, the next as down a minute later — and a wrong guess costs a
# build that hangs in `go mod download` with nothing in the log to say why.
BUILD_CN=1
if [ "${CROSSLINK_CN:-}" = "0" ]; then BUILD_CN=0; fi
GATEWAY_DOCKERFILE="${GATEWAY_DOCKERFILE:-deployments/docker/Dockerfile$([ "$BUILD_CN" -eq 1 ] && echo .cn)}"
FRONTEND_DOCKERFILE="${FRONTEND_DOCKERFILE:-deployments/docker/Dockerfile.frontend$([ "$BUILD_CN" -eq 1 ] && echo .cn)}"

# The running image must be addressable by a version tag BEFORE it is replaced,
# otherwise there is nothing to roll back to. Installs made before version
# tracking only carry the moving :local tag (which the upgrade is about to
# re-point), and a :local retag from an earlier run can even leave the running
# image with no tag at all. Pin it under a stable name derived from what it is:
# the image's creation time, falling back to its id.
pin_running_image() { # $1=repo  $2=component  $3=recorded (may be empty) -> echoes a version tag
  local id repo="$1" comp="$2" rec="${3:-}" created existing
  id="$(image_id "$comp")"
  if [ -z "$id" ]; then echo ""; return 0; fi
  # Prefer the recorded name when it is truthful: it is what the operator
  # saw in --status, so before/after stay comparable.
  if [ -n "$rec" ] && [ "$(docker inspect --format '{{.Id}}' "$repo:$rec" 2>/dev/null)" = "$id" ]; then
    echo "$rec"; return 0
  fi
  if existing="$(version_of_id "$repo" "$id")"; then echo "${existing#"$repo":}"; return 0; fi
  created="$(docker inspect --format '{{.Created}}' "$id" 2>/dev/null | tr -dc '0-9' | cut -c1-14)"
  if [ -z "$created" ]; then created="$(echo "$id" | cut -c8-19)"; fi
  if ! docker tag "$id" "$repo:pre-$created" 2>/dev/null; then echo ""; return 0; fi
  echo "pre-$created"
}

read_state
# The deployed commit, read once for every path below — rollback included,
# which does not go through check_upstream.
LOCAL_COMMIT="$(installed_commit)" || LOCAL_COMMIT=""
TREE_COMMIT="$(tree_commit)"
GW_RUNNING="$(pin_running_image crosslink gateway "$STATE_GW")"
FE_RUNNING="$(pin_running_image crosslink-frontend frontend "$STATE_FE")"
GW_ID_BEFORE="$(image_id gateway)"; FE_ID_BEFORE="$(image_id frontend)"

# refuse to upgrade something that is not up: a broken stack needs a diagnosis,
# and a rollback point is meaningless if "before" was already down
if [ -z "$GW_ID_BEFORE" ] || [ "$(docker inspect --format '{{.State.Running}}' "$(compose_cid gateway)" 2>/dev/null)" != "true" ]; then
  die "the gateway is not running — fix the install first (docker compose ... logs gateway), or run scripts/install.sh"
fi

# Before anything is tagged or switched: a second stack sharing these image
# tags would be moved along with this one.
assert_single_install

DO_GW=0; DO_FE=0
case "$SCOPE" in both) DO_GW=1; DO_FE=1 ;; backend) DO_GW=1 ;; frontend) DO_FE=1 ;; esac

# A running image that could not be pinned cannot be rolled back to; say so
# now rather than after the switch.
if [ -z "$GW_RUNNING" ] || { [ "$DO_FE" -eq 1 ] && [ -z "$FE_RUNNING" ]; }; then
  warn "the running image(s) could not be pinned to a version tag — this upgrade will not be reversible by --rollback"
fi

#-------------------------------------------------------------------- rollback
# TARGETS:
#   STATE_FILE                = the CURRENT versions (written after the last
#                               successful install/upgrade)
#   STATE_FILE.before-upgrade = the versions before the last upgrade
# Rollback therefore means: run what before-upgrade names. If there is no
# before-upgrade file (fresh install, or rollback already done) there is
# nothing to go back to.
if [ "$DO_ROLLBACK" -eq 1 ]; then
  [ -f "$STATE_FILE.before-upgrade" ] \
    || die "nothing to roll back to — no previous version is recorded for this install"
  # shellcheck disable=SC1090
  . "$STATE_FILE.before-upgrade"
  R_GW="${CROSSLINK_GATEWAY_VERSION:-}"; R_FE="${CROSSLINK_FRONTEND_VERSION:-}"
  CROSSLINK_GATEWAY_VERSION=""; CROSSLINK_FRONTEND_VERSION=""
  # Same reason as in read_state: never let a record of "deployed" escape
  # into code that computes "what is on disk".
  CROSSLINK_SOURCE_COMMIT=""
  # An empty entry means that component was not part of the last upgrade:
  # it is already running its previous version, so there is nothing to do.
  if [ "$DO_GW" -eq 1 ] && [ -z "$R_GW" ]; then
    DO_GW=0; say "gateway has no previous version recorded — leaving it as is"
  fi
  if [ "$DO_FE" -eq 1 ] && [ -z "$R_FE" ]; then
    DO_FE=0; say "frontend has no previous version recorded — leaving it as is"
  fi
  if [ "$DO_GW" -eq 0 ] && [ "$DO_FE" -eq 0 ]; then
    die "nothing to roll back for the selected scope"
  fi
  missing=""
  if [ "$DO_GW" -eq 1 ]; then
    docker image inspect "crosslink:$R_GW" >/dev/null 2>&1 || missing="$missing crosslink:$R_GW"
  fi
  if [ "$DO_FE" -eq 1 ]; then
    docker image inspect "crosslink-frontend:$R_FE" >/dev/null 2>&1 || missing="$missing crosslink-frontend:$R_FE"
  fi
  [ -n "$missing" ] && die "the rollback image(s) are no longer on this host:$missing
  (pruned). Re-install the wanted tag instead: REF=<tag> bash scripts/install.sh"
  say "rolling back to:$([ "$DO_GW" -eq 1 ] && echo " gateway $R_GW")$([ "$DO_FE" -eq 1 ] && echo " frontend $R_FE")"
  # Roll back ONLY the selected services, each explicitly onto its target
  # image. `compose up gateway frontend` would reconcile both against their
  # :local tags, and :local for an untouched component may point somewhere
  # other than its running image (an interrupted install, a manual retag) —
  # compose would then "fix" a component nobody asked to touch.
  ROLLBACK_TARGETS=()
  if [ "$DO_GW" -eq 1 ]; then
    backup_database
    ROLLBACK_TARGETS+=("gateway:$R_GW")
  fi
  if [ "$DO_FE" -eq 1 ]; then
    ROLLBACK_TARGETS+=("frontend:$R_FE")
  fi
  switch "${ROLLBACK_TARGETS[@]}"
  if [ "$DO_GW" -eq 1 ] && ! wait_healthy 90; then
    # Same evidence-capture as the upgrade path: restore_database restarts
    # the container, which would destroy the failure's logs.
    capture_failure "$BACKUP_DIR/failed-rollback-$(date +%Y%m%d-%H%M%S).log"
    FAILED_LOG="$(ls -1t "$BACKUP_DIR"/failed-rollback-*.log 2>/dev/null | head -1)"
    warn "the rolled-back gateway did not become healthy — $FAILED_REASON"
    warn "failure log saved to: ${FAILED_LOG:-$BACKUP_DIR}"
    warn "restoring the database from the pre-rollback backup"
    restore_database
    die "still unhealthy after restore — the stack needs attention.
  failure log : ${FAILED_LOG:-(not saved)}
  database    : restored from ${LAST_BACKUP:-no backup}
  logs        : docker compose --env-file .env -f $COMPOSE_FILE logs --tail 100 gateway"
  fi
  NG="$GW_RUNNING"; NF="$FE_RUNNING"
  if [ "$DO_GW" -eq 1 ]; then NG="$R_GW"; fi
  if [ "$DO_FE" -eq 1 ]; then NF="$R_FE"; fi
  # A rollback swaps images only; the source tree is untouched, so the
  # deployed commit stays what it was.
  write_state "$NG" "$NF" "${LOCAL_COMMIT:-none}"
  rm -f "$STATE_FILE.before-upgrade"
  say "rollback complete"
  show_status
  exit 0
fi

#-------------------------------------------------------------------- upgrade
if [ -n "$WANT_VERSION" ]; then export REF="$WANT_VERSION"; fi

# --- fast path: decide from the commit hash, before any build --------------------
# Skipped when the operator asked for something specific (a version, a
# pre-loaded image): those are explicit instructions to change the image.
if [ -z "${CROSSLINK_IMAGE_TAG:-}" ] && [ -z "${CROSSLINK_FORCE:-}" ] && [ "$WANT_VERSION" = "" ]; then
  check_upstream "${REF:-main}"
  if [ "$UPDATE_AVAILABLE" = "0" ]; then
    # deployed == upstream: there is nothing newer to install. (The tree may
    # be ahead if someone pulled unreleased work; that is not an upgrade.)
    say "up to date — ${LOCAL_COMMIT:0:12} is the latest published commit; nothing to build"
    show_status
    exit 0
  fi
  if [ "$UPDATE_AVAILABLE" = "1" ]; then
    # Upstream is ahead of what is deployed. A build compiles what is ON
    # DISK, so the tree has to be at the new commit, otherwise the
    # "upgrade" would rebuild the old code and label it as the new version.
    # The script brings a git checkout up to date itself — there is no
    # reason to make the operator run `git pull` by hand — but only as a
    # plain fast-forward, and only when the checkout is clean: local
    # changes, commits of its own, or a detached HEAD are the operator's
    # business and must not be decided for them.
    tree="${TREE_COMMIT:-$LOCAL_COMMIT}"
    if [ "$tree" != "$REMOTE_COMMIT" ] && ghcr_unreachable; then
      if [ ! -d .git ]; then
        warn "upstream is at ${REMOTE_COMMIT:0:12} but this is a source-tarball install (no .git),"
        warn "so it cannot fetch the new code itself. Download the new archive, replace this"
        warn "directory (keep .env and the data volumes), then re-run. Nothing was done."
        exit 3
      fi
      fetch_source "$REMOTE_COMMIT" || exit 3
    fi
    say "deployed ${LOCAL_COMMIT:0:12} -> building ${REMOTE_COMMIT:0:12}"
  else
    # Cannot tell from commits (upstream unreachable, or the deployed
    # revision is not recorded): fall through to building and comparing
    # image ids, which needs no commit. Never a false "up to date", never a
    # blocked upgrade.
    say "commit check inconclusive ($UPDATE_NOTE) — building and comparing images"
  fi
fi

# The commit that will be DEPLOYED by this run — what gets recorded when the
# switch succeeds. In order of certainty: the tree that was just built (a
# git checkout), else the upstream commit a prebuilt image was pulled for,
# else whatever was deployed before (rollback / unknown revision: the
# deployed code did not change).
if [ -n "$TREE_COMMIT" ] && [ "$TREE_COMMIT" = "${REMOTE_COMMIT:-}" ]; then
  SOURCE_COMMIT_AFTER="$TREE_COMMIT"
elif [ -n "${REMOTE_COMMIT:-}" ] && [ "${UPDATE_AVAILABLE:-1}" = "1" ]; then
  SOURCE_COMMIT_AFTER="$REMOTE_COMMIT"
else
  SOURCE_COMMIT_AFTER="${LOCAL_COMMIT:-none}"
fi

# :staging is scratch space. It is removed on every exit path so a stale or
# half-built image can never be mistaken for a prepared upgrade later.
cleanup_staging() { docker rmi crosslink:staging crosslink-frontend:staging >/dev/null 2>&1 || true; }
trap cleanup_staging EXIT

NEW_GW="$GW_RUNNING"; NEW_FE="$FE_RUNNING"
NEW_GW_ID="$GW_ID_BEFORE"; NEW_FE_ID="$FE_ID_BEFORE"
if [ "$DO_GW" -eq 1 ]; then
  # Everything lands on :staging. :local is the tag the running stack's
  # compose file names, so it is only moved inside switch(), at the moment
  # the container is actually recreated — never while this script may still
  # abort (a failed pull, an "already up to date", a Ctrl-C).
  NEW_GW="$(fetch_image "$GHCR_GW" crosslink:staging "${GATEWAY_DOCKERFILE:-deployments/docker/Dockerfile}")"
  NEW_GW_ID="$(docker inspect --format '{{.Id}}' crosslink:staging)"
  say "gateway image ready: $NEW_GW (running: ${GW_RUNNING#crosslink:})"
fi
if [ "$DO_FE" -eq 1 ]; then
  NEW_FE="$(fetch_image "$GHCR_FE" crosslink-frontend:staging "${FRONTEND_DOCKERFILE:-deployments/docker/Dockerfile.frontend}")"
  NEW_FE_ID="$(docker inspect --format '{{.Id}}' crosslink-frontend:staging)"
  say "frontend image ready: $NEW_FE (running: ${FE_RUNNING#crosslink-frontend:})"
fi

# Nothing to do if the fetched image is byte-identical to what runs now.
# Decide from image ids, never from tags: two builds of the same source share
# no tag, and the same tag can be re-pushed with different content.
if [ "$DO_GW" -eq 1 ] && [ "$NEW_GW_ID" = "$GW_ID_BEFORE" ]; then
  say "gateway is already up to date (${GW_RUNNING#crosslink:})"
  DO_GW=0
fi
if [ "$DO_FE" -eq 1 ] && [ "$NEW_FE_ID" = "$FE_ID_BEFORE" ]; then
  say "frontend is already up to date (${FE_RUNNING#crosslink-frontend:})"
  DO_FE=0
fi
if [ "$DO_GW" -eq 0 ] && [ "$DO_FE" -eq 0 ]; then
  show_status
  exit 0
fi

# A backend upgrade may migrate the schema, so the database is dumped BEFORE
# the first switch — but only once it is certain a switch will happen, so an
# "already up to date" run leaves no dump behind. A failed or implausibly
# small dump aborts the upgrade with nothing changed. restore_database can
# undo schema damage from this file only, so it must exist before switch().
if [ "$DO_GW" -eq 1 ]; then backup_database; fi

# The old images must survive the switch so a rollback has a target. They
# already carry their version tag (pin_running_image saw to it), so nothing
# to re-point — just record which versions are about to be replaced. An
# empty value means "not upgraded in this run"; rollback leaves it alone.
PREV_GW=""; PREV_FE=""
if [ "$DO_GW" -eq 1 ]; then PREV_GW="$GW_RUNNING"; fi
if [ "$DO_FE" -eq 1 ]; then PREV_FE="$FE_RUNNING"; fi
cat > "$STATE_FILE.before-upgrade" <<EOF
# Written by scripts/upgrade.sh — versions BEFORE the last upgrade.
# Do not edit by hand; scripts/upgrade.sh --rollback reads it.
CROSSLINK_GATEWAY_VERSION=$PREV_GW
CROSSLINK_FRONTEND_VERSION=$PREV_FE
EOF

# Backend first, then the frontend once the API is known good: the old UI
# talking to the new API for a few seconds beats a new UI on a dead API. A
# failed backend leaves the frontend untouched.
if [ "$DO_GW" -eq 1 ]; then
  say "switching gateway"
  switch "gateway:staging"
  if ! wait_healthy 120; then
    capture_failure "$BACKUP_DIR/failed-upgrade-$(date +%Y%m%d-%H%M%S).log"
    FAILED_LOG="$(ls -1t "$BACKUP_DIR"/failed-upgrade-*.log 2>/dev/null | head -1)"
    warn "gateway did not become healthy — $FAILED_REASON"
    warn "full failure log saved to: ${FAILED_LOG:-$BACKUP_DIR}"
    warn "rolling the image back automatically"
    switch "gateway:$GW_RUNNING"
    if wait_healthy 90; then
      warn ""
      warn "Your previous version is back up and healthy. Nothing was lost."
      warn "  why it failed : $FAILED_REASON"
      warn "  failure log   : ${FAILED_LOG:-(not saved)}"
      warn "  database      : still on the NEW schema, which is safe for the previous release (expand-contract) — docs/rollback.md"
      warn "  backup        : ${LAST_BACKUP:-n/a}"
      [ -n "$FAILED_LOG" ] && warn "  to investigate: less \"$FAILED_LOG\""
      # The tree goes back with the image, so what is on disk is again the
      # code that is running. The new commit stays on origin/main; nothing
      # of it is lost.
      restore_source
      rm -f "$STATE_FILE.before-upgrade"
      exit 1
    fi
    warn "previous image is unhealthy too — restoring the database from ${LAST_BACKUP:-the backup}"
    restore_database
    restore_source
    die "automatic recovery failed — the stack needs attention.
  failure log : ${FAILED_LOG:-(not saved)}
  database    : ${LAST_BACKUP:-no backup taken}
  logs        : $0 runs from the install dir; use: docker compose --env-file .env -f $COMPOSE_FILE logs --tail 100 gateway"
  fi
  say "gateway healthy on $NEW_GW"
fi
if [ "$DO_FE" -eq 1 ]; then
  say "switching frontend"
  switch "frontend:staging"
  say "frontend switched to $NEW_FE"
fi

NG="$GW_RUNNING"; NF="$FE_RUNNING"
if [ "$DO_GW" -eq 1 ]; then NG="$NEW_GW"; fi
if [ "$DO_FE" -eq 1 ]; then NF="$NEW_FE"; fi
write_state "$NG" "$NF"
# before-upgrade now names exactly what was replaced: it stays until the next
# upgrade overwrites it or --rollback consumes it.
# The tree record, by contrast, is spent: the new code is now what runs, so
# a later failure must not put it back.
rm -f "$(git rev-parse --git-dir 2>/dev/null)/crosslink-tree-before" 2>/dev/null
say "upgrade complete${LAST_BACKUP:+ (database backup: $LAST_BACKUP)}"
say "to undo: bash scripts/upgrade.sh --rollback"
show_status
