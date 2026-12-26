#!/usr/bin/env bash
# shellcheck disable=SC2016 # the single-quoted '$...' strings run in sh inside containers or wrappers, on purpose
#
# Outside-in tests of scripts/pg-upgrade.sh (PostgreSQL 16 to 18 and back).
#
# Every scenario gets its own folder under ${TMPDIR:-/tmp} holding a copy of
# docker-compose.yml and scripts/pg-upgrade.sh from this repository, a .env with
# fake secrets, and a docker-compose.override.yml that gives the app the image
# under test (no build, no pull). Its compose project is mh-pgup-<scenario>-<pid>,
# exported as COMPOSE_PROJECT_NAME, so it never touches another stack. The script
# itself, and every command it prints, get the project the way an operator's would:
# from .env in most scenarios, from the shell (COMPOSE_PROJECT_NAME and COMPOSE_FILE)
# in the others, where each printed command must carry both. The stack
# starts on PostgreSQL 16, gets recognisable rows, and then the scenario drives
# the script the way an operator would and checks the result against the running
# app and the folders on disk. Faults are injected from outside: a docker or df
# wrapper first on PATH, a signal, a killed container, folders made in advance.
#
# Needs docker with compose, curl, jq, python3 (only for the pseudo-terminal
# scenario), timeout and sha256sum. The app image must already exist locally.
#
# Usage: test-pg-upgrade.sh <app-image> [scenario ...]   no scenario: all, in order
#        test-pg-upgrade.sh --list                       print the scenario names
# A scenario name with a slash runs one sub-case: failures/truncate, refusals/no-terminal.
# Exit 0 only when every selected scenario passed. The logs of each scenario
# stay in the folder printed at the end.
# PGUP_SCRIPT=<file> tests that copy of the script instead of scripts/pg-upgrade.sh
# (used to prove that a scenario fails when the script is broken on purpose).
set -Eeuo pipefail
shopt -s inherit_errexit

# A scrubbed environment: a shell variable overrides .env in every compose call,
# and these are the ones the compose file or the script reads.
unset COMPOSE_FILE COMPOSE_PROFILES COMPOSE_ENV_FILES COMPOSE_PROJECT_NAME DATABASE_URL \
  HOST_PORT MASTER_KEY ADMIN_TOKEN ALLOW_EMPTY_DATABASE WEBAUTHN_RP_ID WEBAUTHN_RP_ORIGINS \
  VERSION COMMIT SSH_CONNECTION
for v in $(compgen -e); do case $v in POSTGRES_*) unset "$v" ;; esac; done

readonly ADMIN_TOKEN=pgup-test-admin-token-not-a-real-secret-0000
readonly MASTER_KEY=pgup-test-master-key-not-a-real-secret-000000000000
readonly PG_PASSWORD=pgup-test-db-password-not-a-real-secret
readonly IMG16=postgres:16-alpine IMG18=postgres:18-alpine
readonly BOOT_TIMEOUT=240 SCRIPT_TIMEOUT=1800
# Rows in request_logs for the scenarios that act while the restore runs: enough
# that the restore lasts a few seconds.
readonly BULK_ROWS=200000 SEED_ROWS=2000
readonly ENV_RE='^[[:space:]]*(export[[:space:]]+)?POSTGRES_MAJOR[[:space:]]*[=:]'

SCENARIOS=(check-only refusals rollback-refusals stays-on-16 template-trap startup-guard dashboard-route upgrade
  rollback-confirm roundtrip-folder roundtrip-dump dump-damaged failures after-swap half-swap)
REFUSAL_CASES=(leftover-pg16 leftover-new leftover-container other-project linked-mount sidecar sidecar-parent no-dotenv db-image-pinned
  wal-env wal-args wal-link nested-mount tablespace db-user
  shell-major database-url old-app-image env-file app-drift locked locked-data no-terminal)
FAILURE_CASES=(kill truncate disk stuck-docker stuck-log client default-db default-db-late closed-db template-db repl-slot repl-slot-late walsender-late extra-role mismatch changed late-write damaged one-copy swap sigterm)

usage() {
  echo "::error::usage: $0 <app-image> [scenario ...] | $0 --list"
  exit 2
}

list() {
  local s c
  for s in "${SCENARIOS[@]}"; do
    echo "$s"
    case $s in
    refusals) for c in "${REFUSAL_CASES[@]}"; do echo "  $s/$c"; done ;;
    failures) for c in "${FAILURE_CASES[@]}"; do echo "  $s/$c"; done ;;
    esac
  done
}

[ $# -ge 1 ] || usage
if [ "$1" = --list ]; then
  list
  exit 0
fi
case $1 in -*) usage ;; esac
IMAGE=$1
shift
selected=("$@")
[ ${#selected[@]} -gt 0 ] || selected=("${SCENARIOS[@]}")
for n in "${selected[@]}"; do
  base=${n%%/*} ok=0
  for s in "${SCENARIOS[@]}"; do [ "$s" = "$base" ] && ok=1; done
  if [ "$n" != "$base" ]; then
    case $base in
    refusals) cases=" ${REFUSAL_CASES[*]} " ;;
    failures) cases=" ${FAILURE_CASES[*]} " ;;
    *) cases='' ;;
    esac
    [[ $cases == *" ${n#*/} "* ]] || ok=0
  fi
  [ "$ok" = 1 ] || { echo "::error::unknown scenario '$n' (see --list)"; exit 2; }
done

for t in docker curl jq python3 timeout sha256sum flock; do
  command -v "$t" >/dev/null || { echo "::error::$t is required"; exit 2; }
done
REAL_DOCKER=$(command -v docker)
docker compose version >/dev/null
docker image inspect "$IMAGE" >/dev/null 2>&1 || { echo "::error::image $IMAGE does not exist locally"; exit 2; }
REPO=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
for i in "$IMG16" "$IMG18"; do
  docker image inspect "$i" >/dev/null 2>&1 || "$REPO/scripts/ci/pull-image-with-retries.sh" "$i" >/dev/null ||
    { echo "::error::could not pull $i"; exit 2; }
done
SCRIPT_SRC=${PGUP_SCRIPT:-$REPO/scripts/pg-upgrade.sh}
[ -f "$SCRIPT_SRC" ] || { echo "::error::$SCRIPT_SRC does not exist"; exit 2; }
# Operators run the script directly, so its mode counts: the harness runs a copy and would
# not notice otherwise. Committed modes are checked too where the files are tracked.
[ -x "$SCRIPT_SRC" ] || { echo "::error::$SCRIPT_SRC is not executable (chmod 755)"; exit 2; }
if [ -z "${PGUP_SCRIPT-}" ] && git -C "$REPO" rev-parse --git-dir >/dev/null 2>&1; then
  bad_modes=$(git -C "$REPO" ls-files -s -- scripts/pg-upgrade.sh scripts/ci/test-pg-upgrade.sh | awk '$1 != "100755"')
  [ -z "$bad_modes" ] || { echo "::error::committed without the executable bit (git update-index --chmod=+x): $bad_modes"; exit 2; }
fi
TMP_ROOT=$(cd "${TMPDIR:-/tmp}" && pwd -P)
case $TMP_ROOT/ in "$REPO"/*) echo "::error::TMPDIR must be outside the repository"; exit 2 ;; esac
RUN_DIR=$(mktemp -d "$TMP_ROOT/mh-pgup-logs.XXXXXX")
: >"$RUN_DIR/fixtures"
# Where the printed commands are pasted: a folder that is not the project's, with a .env of
# its own and no compose file in it or above it.
ELSEWHERE=$RUN_DIR/elsewhere
mkdir "$ELSEWHERE"
printf 'POSTGRES_MAJOR=17\n' >"$ELSEWHERE/.env"
# What a new install gets: the .env template selects PostgreSQL 18, the compose file alone
# still means 16 (an existing install has no POSTGRES_MAJOR line).
# Read from what compose makes of the files, not from their text: a later line in the
# template or a commented image line would pass a text search.
db_image() { # ENV_FILE: the db image compose would run with that .env
  env -u POSTGRES_MAJOR -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME MASTER_KEY=x POSTGRES_PASSWORD=x \
    docker compose -f "$REPO/docker-compose.yml" --env-file "$1" config --format json | jq -r .services.db.image
}
[ "$(db_image "$REPO/.env.example")" = postgres:18-alpine ] ||
  { echo "::error::with .env.example the db image is not postgres:18-alpine: a new install would not get PostgreSQL 18"; exit 2; }
[ "$(db_image /dev/null)" = postgres:16-alpine ] ||
  { echo "::error::without POSTGRES_MAJOR the db image is not postgres:16-alpine: an existing install would change version by itself"; exit 2; }

# note_volumes [PROJECT FOLDER]: adds the Docker volumes of the project's containers
# to FOLDER/work/volumes. The 18 image declares VOLUME /var/lib/postgresql, so each
# db container on 18 gets an anonymous volume, and a switch back to 16 (or any
# recreate) leaves it behind where compose down -v no longer sees it.
note_volumes() {
  local p=${1:-$P} fx=${2:-$FX} ids
  [ -d "$fx/work" ] || return 0
  ids=$("$REAL_DOCKER" ps -aq --filter "label=com.docker.compose.project=$p") || return 0
  [ -n "$ids" ] || return 0
  # shellcheck disable=SC2086 # one id per word
  "$REAL_DOCKER" inspect -f '{{range .Mounts}}{{if eq .Type "volume"}}{{println .Name}}{{end}}{{end}}' $ids >>"$fx/work/volumes" 2>/dev/null || true
}

# teardown PROJECT FOLDER: removes one fixture's containers, networks, volumes and
# folder. Only names this run made: the project carries this run's pid. PROJECT with
# an x at its end is the "other project" of refusals/other-project: nothing may exist
# under it, and what a script that did not refuse made there is removed too.
teardown() {
  local p=$1 fx=$2 pid=${3:-$$} ids n q
  [[ $p == mh-pgup-*-$pid && $fx == "$TMP_ROOT"/mh-pgup-* ]] || return 0
  note_volumes "$p" "$fx"
  if [ -f "$fx/docker-compose.yml" ]; then
    (cd "$fx" && COMPOSE_PROJECT_NAME=$p "$REAL_DOCKER" compose down -v --remove-orphans -t 10) >/dev/null 2>&1 || true
  fi
  for q in "$p" "${p}x"; do
    ids=$({ "$REAL_DOCKER" ps -aq --filter "label=com.docker.compose.project=$q"; "$REAL_DOCKER" ps -aq --filter "name=$q-pgup-"; } | sort -u)
    if [ -n "$ids" ]; then
      # shellcheck disable=SC2086 # one id per word
      "$REAL_DOCKER" rm -f -v $ids >/dev/null 2>&1 || true
    fi
    for n in $("$REAL_DOCKER" network ls -q --filter "label=com.docker.compose.project=$q"); do
      "$REAL_DOCKER" network rm "$n" >/dev/null 2>&1 || true
    done
  done
  if [ -f "$fx/work/volumes" ]; then
    sort -u "$fx/work/volumes" | while read -r n; do
      "$REAL_DOCKER" volume rm "$n" >/dev/null 2>&1 || true
    done
  fi
  if [ -d "$fx" ]; then
    # .data belongs to uid 70 and 1000, so a one-off container deletes it.
    "$REAL_DOCKER" run --rm --network none -v "$fx:/w" --entrypoint sh "$IMG16" -c 'rm -rf /w/.data' >/dev/null 2>&1 || true
    rm -rf "$fx"
  fi
}

# sweep_stale: a run that was killed outright, or cut short by a reboot, never reached its
# trap. Its stacks are still there, and the restart policy of the compose file brings them
# back with the Docker daemon. Removes the fixtures of runs whose process is gone.
sweep_stale() {
  local p fx pid
  while IFS='|' read -r p fx; do
    pid=${p##*-}
    [[ $p == mh-pgup-*-$pid && $pid =~ ^[0-9]+$ && $fx == "$TMP_ROOT"/mh-pgup-* ]] || continue
    ! grep -qsa 'test-pg-upgrade' "/proc/$pid/cmdline" || continue
    echo "Removing what an earlier run that did not finish left behind: $p ($fx)"
    teardown "$p" "$fx" "$pid"
  done < <("$REAL_DOCKER" ps -a --filter 'label=com.docker.compose.project' \
    --format '{{.Label "com.docker.compose.project"}}|{{.Label "com.docker.compose.project.working_dir"}}' | sort -u)
}

# shellcheck disable=SC2329 # invoked via trap
cleanup_all() {
  local p fx
  while read -r p fx; do teardown "$p" "$fx"; done <"$RUN_DIR/fixtures"
}
trap cleanup_all EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

### Helpers used inside a scenario (each scenario runs in its own subshell).

declare -A INO VER
LOCKER='' SC='' SC_DIR='' FX='' QFX='' P='' TAG='' SENTINEL='' SEED_FP='' ENV_ORIG='' ENV_BASE=''
OUT='' RC=0 RUNS=0 DUMP='' SUBCASES='' WATCHER=''
PRE_INO16='' PRE_INO18='' PRE_LOGS=''
PGUP_ENV=()
# How the script learns the compose project (see fixture_up): SCRIPT_ENV is what env gets in
# front of the script, DCP the "docker compose" every printed command must start with.
SELECT_VIA=dotenv OVERRIDE_FILE=docker-compose.override.yml DCP='docker compose'
SCRIPT_ENV=()

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*"; }

# fail REASON: the first reason is kept for the PASS/FAIL line.
fail() {
  [ -e "$SC_DIR/reason" ] || printf '%s\n' "$*" >"$SC_DIR/reason"
  echo "::error::$SC: $*" >&2
  exit 1
}

# ro_sh / rw_sh ARGS...: runs the sh script on stdin in a one-off container as
# root under sh -e, with the fixture's .data at /d (read-only for ro_sh).
ro_sh() {
  "$REAL_DOCKER" run --rm -i --network none --mount "type=bind,src=$FX/.data,dst=/d,readonly" \
    --entrypoint sh "$IMG16" -es -- "$@"
}
rw_sh() {
  "$REAL_DOCKER" run --rm -i --network none --mount "type=bind,src=$FX/.data,dst=/d" \
    --entrypoint sh "$IMG16" -es -- "$@"
}

# dir_facts: INO[name] and VER[name] (PG_VERSION) of every data folder the
# script knows, "-" when it does not exist.
dir_facts() {
  local out d i v
  out=$(ro_sh <<'SH'
cd /d
for d in pgdata pgdata-pg16 pgdata-18.new pgdata-16.new pgdata-pg18-rolledback pgdata-pg16-from-dump; do
  if [ -e "$d" ] || [ -L "$d" ]; then
    printf '%s %s %s\n' "$d" "$(stat -c %i "$d")" "$(cat "$d/PG_VERSION" 2>/dev/null || echo none)"
  else
    printf '%s - -\n' "$d"
  fi
done
SH
) || fail "could not list .data through a one-off container"
  INO=() VER=()
  while read -r d i v; do
    INO[$d]=$i VER[$d]=$v
  done <<<"$out"
}

# folder_ident DIR: inode, PG_VERSION, top-level entries and the relation files
# of one data folder. Equal before and after means the folder was neither
# replaced nor rewritten (a running server may change file sizes, not this list).
# On the running db, call live_ident instead: the files of relations dropped
# since the last checkpoint (the migrations drop a few) vanish at the next one,
# which a clean shutdown makes.
folder_ident() {
  ro_sh "$1" <<'SH'
cd "/d/$1"
stat -c %i .
cat PG_VERSION
ls -A | grep -vxE 'postmaster\.(pid|opts)' | sort
find base global -type f -name '[0-9]*' ! -name '*_fsm' ! -name '*_vm' | sort
SH
}

# snapshot FILE: the state a refused run must leave alone: containers (ids,
# states, start times, restarts), networks, the config files, and every entry of
# .data with inodes, PG_VERSION, relation file lists and checksums of the dumps.
snapshot() {
  {
    echo "## containers"
    { docker ps -aq --filter "label=com.docker.compose.project=$P"; docker ps -aq --filter "name=$P-pgup-"; } |
      sort -u | while read -r id; do
      docker inspect -f '{{.Name}} {{.Id}} {{.State.Status}} {{.State.StartedAt}} {{.RestartCount}} {{.Config.Image}}' "$id"
    done | sort
    echo "## networks"
    { docker network ls --format '{{.Name}}' | grep -- "^${P}_" | sort; } || true
    echo "## files"
    (cd "$FX" && sha256sum .env docker-compose.yml "$OVERRIDE_FILE")
    echo "## data"
    ro_sh <<'SH'
cd /d
for e in $(ls -A | sort); do printf '%s %s\n' "$e" "$(stat -c '%F %i %u %a' "$e")"; done
for d in pgdata*; do
  [ -d "$d" ] || continue
  printf '%s PG_VERSION=%s files=%s\n' "$d" "$(cat "$d/PG_VERSION" 2>/dev/null)" \
    "$(cd "$d" && find base global -type f -name '[0-9]*' ! -name '*_fsm' ! -name '*_vm' 2>/dev/null | sort | sha256sum | cut -c1-16)"
done
for d in backups pg-upgrade; do
  [ -d "$d" ] && (cd "$d" && find . -type f | sort | xargs -r sha256sum)
done
true
SH
  } >"$1"
}

same_snapshot() { # BEFORE AFTER LABEL
  if ! diff -u "$1" "$2" >"$2.diff"; then
    sed 's/^/    /' "$2.diff"
    fail "$3: the state changed although nothing should have (diff in $2.diff)"
  fi
}

psql_db() {
  docker compose exec -T db sh -c 'exec psql -X -q -A -t -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"'
}

live_ident() { # the folder_ident of .data/pgdata, taken on the running db after a CHECKPOINT
  psql_db <<<'CHECKPOINT;' >/dev/null
  folder_ident pgdata
}

base_url() {
  local hp
  hp=$(docker compose port app 8080 2>/dev/null | head -n 1) || return 1
  [ -n "$hp" ] || return 1
  echo "http://127.0.0.1:${hp##*:}"
}

# api METHOD PATH [CURL ARGS...]: the body on stdout; fails on a non-2xx answer.
api() {
  local m=$1 p=$2 b
  shift 2
  b=$(base_url) || fail "the app publishes no port (is it running?)"
  curl -fsS --max-time 60 -X "$m" -H "Authorization: Bearer $ADMIN_TOKEN" "$@" "$b$p"
}

wait_health() {
  local i b
  for ((i = 0; i < BOOT_TIMEOUT / 2; i++)); do
    if b=$(base_url) && curl -fsS --max-time 5 "$b/health" >/dev/null 2>&1; then return 0; fi
    sleep 2
  done
  return 1
}

api_major() { api GET /api/system | jq -r '(.db.server_version_num // 0) / 10000 | floor'; }

has_provider() { # NAME: false only when the app answered and does not list it
  local j
  j=$(api GET /api/providers) || fail "GET /api/providers failed"
  jq -e --arg n "$1" 'any(.[]; .name == $n)' <<<"$j" >/dev/null
}

add_provider() { # NAME: a row written on the running database, then seen through the app
  psql_db <<<"INSERT INTO providers (name, base_url, enabled) VALUES ('$1', 'http://127.0.0.1:9/v1', false);"
  has_provider "$1" || fail "the app does not list the provider $1 just written"
}

# The seeded rows only (the app writes its own log rows all the time), with
# pinned session settings so 16 and 18 print the same text. seed() gives them
# the values the app's start-up backfills would set (provider_type, a final
# request state), so an app restart leaves them alone.
FP_SQL=$(
  cat <<'SQL'
SET TimeZone = 'UTC';
SET DateStyle = 'ISO, YMD';
SET IntervalStyle = 'postgres';
SET extra_float_digits = 1;
SET bytea_output = 'hex';
SELECT k, n, h FROM (
  SELECT 1 AS o, 'providers' AS k, count(*) AS n, md5(coalesce(string_agg(md5(t::text), ',' ORDER BY md5(t::text)), '')) AS h FROM providers t WHERE name LIKE 'pgup-seed-%'
  UNION ALL SELECT 2, 'models', count(*), md5(coalesce(string_agg(md5(t::text), ',' ORDER BY md5(t::text)), '')) FROM models t WHERE model_id LIKE 'pgup-seed-%'
  UNION ALL SELECT 3, 'virtual_keys', count(*), md5(coalesce(string_agg(md5(t::text), ',' ORDER BY md5(t::text)), '')) FROM virtual_keys t WHERE name LIKE 'pgup-seed-%'
  UNION ALL SELECT 4, 'settings', count(*), md5(coalesce(string_agg(md5(t::text), ',' ORDER BY md5(t::text)), '')) FROM settings t WHERE key LIKE 'pgup_seed_%'
  UNION ALL SELECT 5, 'users', count(*), md5(coalesce(string_agg(md5(t::text), ',' ORDER BY md5(t::text)), '')) FROM users t WHERE username LIKE 'pgup-seed-%'
  UNION ALL SELECT 6, 'app_logs', count(*), md5(coalesce(string_agg(md5(t::text), ',' ORDER BY md5(t::text)), '')) FROM app_logs t WHERE source = 'pgup-seed'
  UNION ALL SELECT 7, 'request_logs', count(*), md5(coalesce(string_agg(md5(t::text), ',' ORDER BY md5(t::text)), '')) FROM request_logs t WHERE model_id LIKE 'pgup-seed-%'
) s ORDER BY o;
SQL
)
seed_fp() { psql_db <<<"$FP_SQL"; }

seed() { # ROWS: request_logs rows
  TAG=$(od -An -N6 -tx1 /dev/urandom | tr -d ' \n')
  SENTINEL=pgup-seed-sentinel-$TAG
  psql_db <<SQL
BEGIN;
INSERT INTO providers (name, base_url, provider_type, enabled) VALUES ('$SENTINEL', 'http://127.0.0.1:9/v1', 'openai', false);
INSERT INTO models (provider_id, model_id, display_name, capabilities, params, enabled)
  SELECT p.id, 'pgup-seed-model-' || g, 'Seed model ' || g || ' ünïcødé ✓', '{"vision": true}'::jsonb,
    jsonb_build_object('n', g, 'f', g / 3.0), false
  FROM providers p, generate_series(1, 5) g WHERE p.name = '$SENTINEL';
INSERT INTO virtual_keys (name, key_hash, key_preview, tokens_used, last_used_at)
  SELECT 'pgup-seed-vk-' || g, md5('pgup-$TAG-' || g), 'pgup' || g, g * 1000, '2026-01-02 03:04:05.123456+00'
  FROM generate_series(1, 3) g;
INSERT INTO settings (key, value) VALUES ('pgup_seed_marker', '$TAG');
INSERT INTO users (username, display_name, email, password_hash, role, enabled)
  VALUES ('pgup-seed-user', 'Seed User ✓', 'pgup-seed@example.invalid', 'not-a-real-hash', 'user', false);
INSERT INTO app_logs (timestamp, level, source, message)
  SELECT now() - g * interval '1 second', 'info', 'pgup-seed', 'pgup seed line ' || g || E' tab\there'
  FROM generate_series(1, 50) g;
INSERT INTO request_logs (provider_id, model_id, status_code, latency_ms, tokens_prompt, tokens_completion, streaming, state, created_at)
  SELECT p.id, 'pgup-seed-model-' || (g % 5 + 1), 200, g % 1000, g % 500, g % 300, g % 2 = 0, 'completed', now() - g * interval '1 second'
  FROM providers p, generate_series(1, $1) g WHERE p.name = '$SENTINEL';
COMMIT;
SQL
  SEED_FP=$(seed_fp)
  [[ $SEED_FP == *"request_logs|$1|"* ]] || fail "seeding did not land: $SEED_FP"
  has_provider "$SENTINEL" || fail "the app does not list the seeded sentinel provider"
}

write_override() { # [APP IMAGE] [EXTRA LINES UNDER app] [EXTRA SERVICES]
  {
    printf 'services:\n  app:\n    image: "%s"\n    build: !reset null\n    pull_policy: never\n' "${1:-$IMAGE}"
    [ -z "${2:-}" ] || printf '%s\n' "$2"
    [ -z "${3:-}" ] || printf '%s\n' "$3"
  } >"$FX/$OVERRIDE_FILE"
}

# check_config: the project name is ours, the app runs the image under test, and
# the port is on loopback; read before the first command that changes state.
check_config() {
  local j
  j=$(docker compose config --format json) || fail "docker compose config failed in $FX"
  jq -e --arg p "$P" --arg img "$IMAGE" '.name == $p and .services.app.image == $img
    and (.services.app | has("build") | not) and .services.app.pull_policy == "never"
    and all(.services.app.ports[]; .host_ip == "127.0.0.1")' <<<"$j" >/dev/null ||
    fail "the compose configuration in $FX is not the expected one (project, app image, build, port)"
  # The script and the printed commands run without the harness's variables.
  if [ "$SELECT_VIA" = dotenv ]; then
    [ "$(env -u COMPOSE_PROJECT_NAME docker compose config --format json | jq -r .name)" = "$P" ] ||
      fail "without COMPOSE_PROJECT_NAME in the shell, compose does not read the project $P from .env"
  fi
}

# fixture_up [fixed16|current] [ROWS]: a stack on PostgreSQL 16 with seeded rows.
# fixed16 is the compose file of version 0.9.134 and older (literal 16 image, no PGDATA).
fixture_up() {
  local form=${1:-current}
  FX=$(mktemp -d "$TMP_ROOT/mh-pgup-$SC.XXXXXX")
  P="mh-pgup-$SC-$$"
  echo "$P $FX" >>"$RUN_DIR/fixtures"
  export COMPOSE_PROJECT_NAME=$P
  # Most deployments name nothing in the shell: the project comes from the folder or from
  # .env, and the printed commands are plain. Three scenarios select the project and a second
  # compose file through the shell instead: there every printed command must carry both, or
  # it reaches another project (and the app image of the second file is missing).
  case $SC in
  roundtrip-folder | failures | after-swap)
    SELECT_VIA=shell OVERRIDE_FILE=compose.harness.yml
    export COMPOSE_FILE=docker-compose.yml:$OVERRIDE_FILE
    DCP="env COMPOSE_PROJECT_NAME=$P COMPOSE_FILE=$COMPOSE_FILE docker compose"
    SCRIPT_ENV=()
    ;;
  *)
    SELECT_VIA=dotenv OVERRIDE_FILE=docker-compose.override.yml DCP='docker compose'
    SCRIPT_ENV=(-u COMPOSE_PROJECT_NAME)
    ;;
  esac
  QFX=$(printf %q "$FX")
  mkdir "$FX/scripts" "$FX/work"
  cp "$SCRIPT_SRC" "$FX/scripts/pg-upgrade.sh"
  chmod 755 "$FX/scripts/pg-upgrade.sh"
  cp "$REPO/docker-compose.yml" "$FX/work/compose-current.yml"
  if [ "$form" = fixed16 ]; then
    sed -e 's|image: postgres:\${POSTGRES_MAJOR:-16}-alpine|image: postgres:16-alpine|' \
      -e '/- PGDATA=\/var\/lib\/postgresql\/data/d' "$REPO/docker-compose.yml" >"$FX/docker-compose.yml"
    grep -q 'image: postgres:16-alpine$' "$FX/docker-compose.yml" || fail "could not make the compose form with a fixed 16 image"
    ! grep -qE 'PGDATA|POSTGRES_MAJOR' <<<"$(grep -vE '^[[:space:]]*#' "$FX/docker-compose.yml")" || fail "the compose form with a fixed 16 image still names PGDATA or POSTGRES_MAJOR"
  else
    cp "$REPO/docker-compose.yml" "$FX/docker-compose.yml"
  fi
  # A comment and a blank line, so "byte-identical apart from one line" means something.
  # HOST_PORT=127.0.0.1: publishes 127.0.0.1::8080, a random loopback port.
  cat >"$FX/.env" <<EOF
# Test fixture of scripts/ci/test-pg-upgrade.sh: fake values only.
MASTER_KEY=$MASTER_KEY

POSTGRES_PASSWORD=$PG_PASSWORD
ADMIN_TOKEN=$ADMIN_TOKEN
HOST_PORT=127.0.0.1:
EOF
  [ "$SELECT_VIA" != dotenv ] || printf 'COMPOSE_PROJECT_NAME=%s\n' "$P" >>"$FX/.env"
  ENV_ORIG=$FX/work/env.orig ENV_BASE=$FX/work/env.base
  cp "$FX/.env" "$ENV_ORIG"
  grep -vE "$ENV_RE" "$ENV_ORIG" >"$ENV_BASE"
  write_override
  cd "$FX"
  check_config
  # A default ACL on the data folder gives every new file its permissions and overrides
  # the umask: the script's files must be private all the same.
  case $SC in
  upgrade | roundtrip-dump)
    mkdir "$FX/.data"
    python3 - "$FX/.data" <<'PY' || fail "could not set a default ACL on the fixture's .data"
import os, struct, sys
entries = [(0x01, 7), (0x04, 5), (0x20, 6)]  # user::rwx, group::r-x, other::rw-
acl = struct.pack("<I", 2) + b"".join(struct.pack("<HHI", tag, perm, 0xFFFFFFFF) for tag, perm in entries)
os.setxattr(sys.argv[1], "system.posix_acl_default", acl)
PY
    ;;
  esac
  log "fixture $FX, project $P: starting the stack on PostgreSQL 16"
  docker compose up -d --quiet-pull >/dev/null 2>&1 || { docker compose up -d || true; fail "docker compose up failed"; }
  wait_health || fail "the app did not answer /health within ${BOOT_TIMEOUT}s on the new stack"
  [ "$(api_major)" = 16 ] || fail "the new stack does not run PostgreSQL 16"
  seed "${2:-$SEED_ROWS}"
  log "seeded: sentinel $SENTINEL"
}

# pgup LABEL ARGS...: runs the copied script in the fixture, no terminal, with
# PGUP_ENV added to its environment. Sets OUT (its output file) and RC.
pgup() {
  RUNS=$((RUNS + 1))
  OUT=$SC_DIR/$(printf %02d "$RUNS")-$1.out
  shift
  log "run: scripts/pg-upgrade.sh $* ${PGUP_ENV[*]}"
  RC=0
  note_volumes
  (cd "$FX" && exec env "${SCRIPT_ENV[@]}" "${PGUP_ENV[@]}" timeout -k 30 "$SCRIPT_TIMEOUT" ./scripts/pg-upgrade.sh "$@") </dev/null >"$OUT" 2>&1 || RC=$?
  note_volumes
  log "exit $RC ($OUT)"
  sed 's/^/    | /' "$OUT"
}

# A pseudo-terminal driver: answers are typed one by one whenever the program
# waits at a prompt (output quiet and the last line not ended), or after 5 quiet
# seconds. Exits with the program's exit code.
PTY_PY=$(
  cat <<'PY'
import os, pty, select, sys, time
args = sys.argv[1:]
i = args.index('--')
answers, cmd = args[:i], args[i + 1:]
limit = float(os.environ.get('PTY_TIMEOUT', '1800'))
pid, fd = pty.fork()
if pid == 0:
    os.execvp(cmd[0], cmd)
start = last = time.monotonic()
pending = b''
while True:
    r, _, _ = select.select([fd], [], [], 0.2)
    now = time.monotonic()
    if r:
        try:
            data = os.read(fd, 65536)
        except OSError:
            data = b''
        if not data:
            break
        sys.stdout.buffer.write(data)
        sys.stdout.buffer.flush()
        pending += data
        last = now
    elif answers and pending.strip() and (
            (not pending.endswith(b'\n') and now - last > 1.0) or now - last > 5.0):
        os.write(fd, answers.pop(0).encode() + b'\n')
        pending = b''
    if now - start > limit:
        os.kill(pid, 15)
        time.sleep(5)
        break
_, status = os.waitpid(pid, 0)
sys.exit(os.waitstatus_to_exitcode(status))
PY
)

pty_pgup() { # LABEL ANSWER... -- ARGS...
  RUNS=$((RUNS + 1))
  OUT=$SC_DIR/$(printf %02d "$RUNS")-$1.out
  shift
  log "run on a pseudo-terminal: scripts/pg-upgrade.sh (answers: $*)"
  RC=0
  note_volumes
  (cd "$FX" && exec env "${SCRIPT_ENV[@]}" "PTY_TIMEOUT=$SCRIPT_TIMEOUT" python3 -c "$PTY_PY" "$@") </dev/null >"$OUT" 2>&1 || RC=$?
  note_volumes
  log "exit $RC ($OUT)"
  sed 's/^/    | /' "$OUT"
}

expect_rc() { [ "$RC" = "$1" ] || fail "$2: exit $RC, want $1 (output in $OUT)"; }
out_has() { grep -qiE -- "$1" "$OUT" || fail "$2: the output does not match /$1/ (output in $OUT)"; }
out_lacks() { ! grep -qiE -- "$1" "$OUT" || fail "$2: the output matches /$1/ (output in $OUT)"; }

# printed_block FILE HEADER_ERE [para]: the copy-paste lines (4 spaces in) right
# after the first line that matches the header, up to the next text line; with
# "para", up to the next blank line, so text lines between the commands (the
# "First: ... delete it:" and "Then:" of an after-swap way back) are skipped.
printed_block() {
  awk -v re="$2" -v para="${3:-}" '
    f && /^    [^ ]/ { sub(/^    /, ""); print; next }
    f && para != "" && !/^$/ { next }
    f { exit }
    tolower($0) ~ tolower(re) { f = 1 }' "$1"
}
# printed_line FILE ERE: the first printed line that matches, spaces trimmed.
printed_line() { { grep -m 1 -E -- "$2" "$1" || true; } | sed 's/^ *//'; }

# run_printed: runs the commands on stdin exactly as printed, after checking each
# one only reaches this fixture. They run as in a terminal opened later, in another
# folder ($ELSEWHERE) and without the harness's COMPOSE_PROJECT_NAME and
# COMPOSE_FILE: a command that reads the current folder must go to the project
# folder itself, and a compose command must find the project by itself ($DCP).
printed_ok() { # LINE: only commands that reach nothing but this fixture
  case $1 in
  "cd $QFX && $DCP "*) ;;
  "cd $QFX && docker run --rm --mount type=bind,src=$QFX/.data,dst=/d $IMG16 "*) ;;
  "docker run --rm --mount type=bind,src=$QFX/.data,dst=/d $IMG16 "*) ;;
  *) fail "refusing to run a printed command of an unexpected shape: $1" ;;
  esac
}
# elsewhere_untouched: the folder the printed commands were pasted in has a .env of its own,
# and no printed command may change it. Its version is one the script never writes, so a
# command that set it to 16 or to 18 shows.
elsewhere_untouched() {
  printf 'POSTGRES_MAJOR=17\n' | cmp -s - "$ELSEWHERE/.env" ||
    fail "a printed command changed the .env of the folder it was pasted in, not the one of the project"
}
run_printed() {
  local line script='set -euo pipefail' n=0
  while IFS= read -r line; do
    [ -n "$line" ] || continue
    printed_ok "$line"
    script+=$'\n'$line n=$((n + 1))
  done
  [ "$n" -gt 0 ] || fail "the script printed no commands where they were expected (output in $OUT)"
  log "running the printed commands:"
  printf '%s\n' "$script" | sed 's/^/    $ /'
  note_volumes
  (cd "$ELSEWHERE" && env -u COMPOSE_PROJECT_NAME -u COMPOSE_FILE bash -c "$script") 2>&1 | sed 's/^/    > /' || fail "the printed commands failed"
  note_volumes
  elsewhere_untouched
}
# paste_printed: runs the commands on stdin one line at a time, as a paste into an
# interactive shell does: a line that fails does not stop the next. Sets PASTE_FAILED
# to the number of lines that failed.
paste_printed() {
  local line lines
  PASTE_FAILED=0
  mapfile -t lines
  [ "${#lines[@]}" -gt 0 ] || fail "no printed commands to paste"
  log "pasting the printed commands line by line:"
  for line in "${lines[@]}"; do
    [ -n "$line" ] || continue
    printed_ok "$line"
    printf '    $ %s\n' "$line"
    note_volumes
    (cd "$ELSEWHERE" && env -u COMPOSE_PROJECT_NAME -u COMPOSE_FILE bash -c "$line") </dev/null 2>&1 | sed 's/^/    > /' || PASTE_FAILED=$((PASTE_FAILED + 1))
  done
  note_volumes
  elsewhere_untouched
}

env_check() { # WANT (none|16|18) [strict|loose]
  local n
  n=$(grep -cE "$ENV_RE" "$FX/.env" || true)
  if [ "$1" = none ]; then
    [ "$n" = 0 ] || fail ".env has a POSTGRES_MAJOR line, want none"
    return 0
  fi
  [ "$n" = 1 ] || fail ".env has $n POSTGRES_MAJOR lines, want exactly one"
  grep -qx "POSTGRES_MAJOR=$1" "$FX/.env" || fail ".env does not say POSTGRES_MAJOR=$1"
  if [ "${2:-strict}" = strict ] && ! grep -vE "$ENV_RE" "$FX/.env" | cmp -s - "$ENV_BASE"; then
    fail ".env changed in more than the POSTGRES_MAJOR line"
  fi
}

no_helpers() {
  local left
  left=$(docker ps -a --filter "name=$P-pgup-" --format '{{.Names}}')
  [ -z "$left" ] || fail "helper containers left behind: $left"
  left=$({ docker network ls --format '{{.Name}}' | grep -F -- "$P" | grep -vxF "${P}_default"; } || true)
  [ -z "$left" ] || fail "networks left behind: $left"
}

# assert_on MAJOR ENVWANT [strict|loose]: the running deployment is on MAJOR,
# checked on disk, in .env, in the db container and through the app.
assert_on() {
  local img
  dir_facts
  [ "${VER[pgdata]}" = "$1" ] || fail ".data/pgdata is PostgreSQL ${VER[pgdata]}, want $1"
  env_check "$2" "${3:-strict}"
  wait_health || fail "the app does not answer /health (want it up on PostgreSQL $1)"
  [ "$(api_major)" = "$1" ] || fail "/api/system reports PostgreSQL $(api_major), want $1"
  img=$(docker inspect -f '{{.Config.Image}}' "$(docker compose ps -q db)")
  [ "$img" = "postgres:$1-alpine" ] || fail "the db container runs $img, want postgres:$1-alpine"
  has_provider "$SENTINEL" || fail "the app no longer lists the sentinel provider $SENTINEL"
  local fp
  fp=$(seed_fp)
  if [ "$fp" != "$SEED_FP" ]; then
    diff <(echo "$SEED_FP") <(echo "$fp") | sed 's/^/    /' || true
    fail "the seeded rows differ from the ones written on 16"
  fi
  log "ok: on PostgreSQL $1, sentinel and seeded rows intact"
}

pre_upgrade() {
  dir_facts
  PRE_INO16=${INO[pgdata]}
}

# assert_dump_artifacts: sets DUMP to the newest pre-upgrade dump and checks it,
# its second copy, its checksum, before/after, ROLLBACK.txt, the log and the record.
assert_dump_artifacts() {
  local res
  res=$(ro_sh <<'SH'
cd /d
d=$(ls backups 2>/dev/null | grep '^backup_.*_pre-pg18\.dump$' | sort | tail -n 1)
[ -n "$d" ] || { echo nodump; exit 0; }
echo "name=$d"
echo "mode=$(stat -c '%a %u' "backups/$d")"
sum=$(sha256sum "backups/$d" | cut -d' ' -f1)
if cmp -s "backups/$d" "pg-upgrade/$d"; then echo copy=same; fi
if [ -f "pg-upgrade/$d.sha256" ]; then echo "recorded=$(head -n 1 "pg-upgrade/$d.sha256" | cut -d' ' -f1)"; fi
echo "sum=$sum"
if cmp -s pg-upgrade/before.txt pg-upgrade/after.txt; then echo beforeafter=same; fi
if [ -s pg-upgrade/ROLLBACK.txt ]; then echo rollbacktxt=yes; fi
if ls pg-upgrade | grep -q '\.log$'; then echo log=yes; fi
echo "dirmode=$(stat -c '%a' pg-upgrade)"
for f in pg-upgrade/*; do
  if [ "$(stat -c '%a' "$f")" != 600 ]; then echo "badmode=$f $(stat -c '%a' "$f")"; fi
done
for f in pg-upgrade/*; do
  case ${f##*/} in "$d" | "$d.sha256" | before.txt | after.txt | ROLLBACK.txt | *.log | *.partial) continue ;; esac
  if [ -f "$f" ] && grep -qF "$d" "$f" && grep -qF "$sum" "$f"; then echo "record=${f##*/}"; fi
done
true
SH
) || fail "could not inspect the dumps"
  DUMP=$(sed -n 's/^name=//p' <<<"$res")
  [ -n "$DUMP" ] || fail "no backups/backup_*_pre-pg18.dump"
  grep -qx 'mode=600 1000' <<<"$res" || fail "the dump $DUMP is not mode 600 owned by uid 1000: $(grep '^mode=' <<<"$res")"
  grep -qx 'copy=same' <<<"$res" || fail "no identical second copy .data/pg-upgrade/$DUMP"
  grep -qx 'dirmode=755' <<<"$res" || fail ".data/pg-upgrade is not mode 755: $(grep '^dirmode=' <<<"$res")"
  ! grep -q '^badmode=' <<<"$res" || fail "files in .data/pg-upgrade that are not mode 600: $(grep '^badmode=' <<<"$res" | tr '\n' ' ')"
  local sum
  sum=$(sed -n 's/^sum=//p' <<<"$res")
  grep -qx "recorded=$sum" <<<"$res" || fail ".data/pg-upgrade/$DUMP.sha256 is missing or does not match the dump"
  grep -qx 'beforeafter=same' <<<"$res" || fail "before.txt and after.txt differ or are missing"
  grep -qx 'rollbacktxt=yes' <<<"$res" || fail "no ROLLBACK.txt"
  # The note an operator opens belongs to whoever ran the script, not to the owner of .data.
  [ -r "$FX/.data/pg-upgrade/ROLLBACK.txt" ] || fail "the user who ran the script cannot read ROLLBACK.txt"
  grep -qx 'log=yes' <<<"$res" || fail "no log in .data/pg-upgrade"
  grep -q '^record=' <<<"$res" || fail "no record of the completed upgrade in .data/pg-upgrade naming $DUMP and its checksum"
  api GET /api/backups | jq -e --arg d "$DUMP" 'any(.[]; .filename == $d and .origin == "manual")' >/dev/null ||
    fail "the app does not list $DUMP as a manual backup"
}

assert_upgraded() { # [strict|loose]
  expect_rc 0 "upgrade"
  dir_facts
  [ "${VER[pgdata]}" = 18 ] || fail "after the upgrade .data/pgdata is ${VER[pgdata]}, want 18"
  [ "${VER[pgdata-pg16]}" = 16 ] || fail "after the upgrade .data/pgdata-pg16 is ${VER[pgdata-pg16]}, want 16"
  [ "${INO[pgdata-pg16]}" = "$PRE_INO16" ] || fail ".data/pgdata-pg16 is not the folder that held the 16 data"
  [ "${INO[pgdata-18.new]}" = - ] || fail ".data/pgdata-18.new is left after a successful upgrade"
  assert_dump_artifacts
  no_helpers
  assert_on 18 18 "${1:-strict}"
}

pg_logs() { ro_sh <<<'ls /d/pg-upgrade 2>/dev/null | grep "\.log$" | sort || true'; }

pre_rollback() {
  dir_facts
  PRE_INO18=${INO[pgdata]} PRE_INO16=${INO[pgdata-pg16]}
  PRE_LOGS=$(pg_logs)
  if [ "$PRE_INO16" != - ]; then folder_ident pgdata-pg16 >"$FX/work/pg16.ident"; fi
}

# assert_rolled_back [--loose] folder|dump [ROW GONE...]   --loose: see env_check
assert_rolled_back() {
  local envmode=strict route r
  if [ "$1" = --loose ]; then
    envmode=loose
    shift
  fi
  route=$1
  shift
  expect_rc 0 "rollback ($route)"
  dir_facts
  [ "${VER[pgdata]}" = 16 ] || fail "after the rollback .data/pgdata is ${VER[pgdata]}, want 16"
  [ "${VER[pgdata-pg18-rolledback]}" = 18 ] || fail ".data/pgdata-pg18-rolledback is ${VER[pgdata-pg18-rolledback]}, want 18"
  [ "${INO[pgdata-pg18-rolledback]}" = "$PRE_INO18" ] || fail ".data/pgdata-pg18-rolledback is not the folder that held the 18 data"
  [ "${INO[pgdata-16.new]}" = - ] || fail ".data/pgdata-16.new is left after a successful rollback"
  if [ "$route" = folder ]; then
    [ "${INO[pgdata]}" = "$PRE_INO16" ] || fail ".data/pgdata is not the kept 16 folder"
    [ "${INO[pgdata-pg16]}" = - ] || fail ".data/pgdata-pg16 still exists after the folder rollback"
  else
    [ "${INO[pgdata]}" != "$PRE_INO16" ] || fail "the dump rollback used the kept folder"
    if [ "$PRE_INO16" != - ]; then
      folder_ident pgdata-pg16 | cmp -s - "$FX/work/pg16.ident" || fail "the dump rollback changed .data/pgdata-pg16"
    fi
  fi
  out_has 'pgdata-pg18-rolledback' "rollback output (the way to undo it)"
  [ "$(pg_logs)" != "$PRE_LOGS" ] || fail "the rollback wrote no new log in .data/pg-upgrade"
  r=$(ro_sh <<<'cd /d; for f in pg-upgrade/*; do [ "$(stat -c %a "$f")" = 600 ] || echo "$f $(stat -c %a "$f")"; done') ||
    fail "could not read the modes in .data/pg-upgrade"
  [ -z "$r" ] || fail "files in .data/pg-upgrade that are not mode 600 after the rollback: $r"
  no_helpers
  assert_on 16 16 "$envmode"
  for r in "$@"; do
    ! has_provider "$r" || fail "the row $r written on 18 is still there after the rollback"
  done
}

# Fault injection: wrappers first on PATH for the script only.
# shim_reset: an empty shim folder, so no wrapper of an earlier case is left on PATH.
shim_reset() {
  rm -rf "$FX/shim"
  mkdir "$FX/shim"
}

# docker_shim [keep]: the case body on stdin; $real, $P, $DATA and $MARK are set in it.
# With "keep" the shims already in place stay.
docker_shim() {
  [ "${1-}" = keep ] || shim_reset
  {
    echo '#!/usr/bin/env bash'
    printf 'real=%q P=%q DATA=%q MARK=%q\n' "$REAL_DOCKER" "$P" "$FX/.data" "$FX/shim/fired"
    cat
    echo 'exec "$real" "$@"'
  } >"$FX/shim/docker"
  chmod 755 "$FX/shim/docker"
  PGUP_ENV=("PATH=$FX/shim:$PATH")
}

df_shim() { # free space of 1000 KB for the script's df -P
  shim_reset
  cat >"$FX/shim/df" <<EOF
#!/usr/bin/env bash
case " \$* " in
*" -P"*)
  : >$(printf %q "$FX/shim/fired")
  printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\nfake 1048576 1047576 1000 100%% /\n'
  exit 0 ;;
esac
exec $(printf %q "$(command -v df)") "\$@"
EOF
  chmod 755 "$FX/shim/df"
  PGUP_ENV=("PATH=$FX/shim:$PATH")
}

# when_restoring CMD...: in the background, runs CMD once the side 18 server
# shows a restore (pg_restore, or a COPY backend), then marks work/fired.
when_restoring() {
  rm -f "$FX/work/fired"
  (
    for ((i = 0; i < 2400; i++)); do
      if grep -qE 'pg_restore|COPY' <<<"$(docker top "$P-pgup-pg18" 2>/dev/null || true)"; then
        "$@"
        : >"$FX/work/fired"
        exit 0
      fi
      sleep 0.25
    done
  ) &
  WATCHER=$!
}
stop_watcher() {
  kill "$WATCHER" 2>/dev/null || true
  wait "$WATCHER" 2>/dev/null || true
}

swap_shim() { # makes .data/pgdata-pg16 just before the swap container runs
  docker_shim <<'EOF'
case " $* " in
*" --name $P-pgup-swap "*)
  "$real" run --rm --network none --mount "type=bind,src=$DATA,dst=/d" --entrypoint mkdir postgres:16-alpine /d/pgdata-pg16 || exit 97
  : >"$MARK" ;;
esac
EOF
}

### Scenarios.

sc_check_only() {
  fixture_up
  snapshot "$FX/work/s0"
  pgup check --check
  snapshot "$FX/work/s1"
  expect_rc 0 "--check on a healthy 16 stack"
  out_has 'all checks passed' "--check"
  same_snapshot "$FX/work/s0" "$FX/work/s1" "--check"
  no_helpers
  assert_on 16 none
  # An override that only passes DATABASE_URL through, with nothing set in the shell: compose
  # prints it as null and the app container gets no such variable, so there is nothing to refuse.
  unset DATABASE_URL
  write_override "$IMAGE" $'    environment:\n      DATABASE_URL:'
  [ "$(docker compose config --format json | jq -r '.services.app.environment | has("DATABASE_URL") and .DATABASE_URL == null')" = true ] ||
    fail "compose does not print a passed-through, unset DATABASE_URL as null"
  # Applied, as an operator's override is: the script refuses an app container that was not
  # created from the files it reads.
  docker compose up -d
  wait_health || fail "the stack did not come up with DATABASE_URL passed through"
  pgup check-passthrough --check
  expect_rc 0 "--check with DATABASE_URL passed through and unset"
  write_override
  docker compose up -d
  wait_health || fail "the stack did not come back without the override"
  # Control: the same --check must refuse when there is something to refuse.
  rw_sh <<<'mkdir /d/pgdata-18.new'
  pgup check-control --check
  expect_rc 1 "--check with a leftover .data/pgdata-18.new"
  rw_sh <<<'rmdir /d/pgdata-18.new'
  # With the stack down, --check creates nothing either (no project network).
  docker compose down -t 30
  snapshot "$FX/work/d0"
  pgup check-down --check
  snapshot "$FX/work/d1"
  expect_rc 0 "--check with the stack down"
  same_snapshot "$FX/work/d0" "$FX/work/d1" "--check with the stack down"
  ! docker network inspect "${P}_default" >/dev/null 2>&1 || fail "--check with the stack down created the network ${P}_default"
}

refusal_case() {
  local c=$1 ere left args=(--yes)
  log "== refusal case: $c"
  case $c in
  leftover-pg16)
    rw_sh <<<'mkdir /d/pgdata-pg16'
    ere='pgdata-pg16' ;;
  leftover-new)
    rw_sh <<<'mkdir /d/pgdata-18.new'
    ere='pgdata-18\.new' ;;
  leftover-container)
    docker create --name "$P-pgup-check" "$IMG16" true >/dev/null
    ere="$P-pgup-check" ;;
  other-project)
    # The stack runs as project $P and the script is told another name, as after a lost
    # -p flag or under sudo: started there, it would run a second server on the same files.
    # With 18 named in .env, a refusal usually ends with advice to start the stack on the
    # version the data has. Here that advice would start the second server: it must not print.
    printf 'POSTGRES_MAJOR=18\n' >>"$FX/.env"
    PGUP_ENV=("COMPOSE_PROJECT_NAME=${P}x")
    ere="not part of the compose project this run reads [(]${P}x[)]: it belongs to the compose project ${P}[.]" ;;
  linked-mount)
    # A running container of another compose project on the data folder, reached through a
    # symbolic link to the install folder, as when that stack was started from another path
    # to the same folder. Docker records the path as it was written, so a search for the
    # folder's own path does not find the container.
    ln -s "$FX" "$RUN_DIR/link-$P"
    docker run -d --name "${P}x-db-1" --label "com.docker.compose.project=${P}x" --network none --entrypoint sleep \
      --mount "type=bind,src=$RUN_DIR/link-$P/.data/pgdata,dst=/x,readonly" "$IMG16" 600 >/dev/null ||
      fail "refusal $c: could not start a container on the linked data folder"
    [ "$(docker inspect -f '{{(index .Mounts 0).Source}}' "${P}x-db-1")" = "$RUN_DIR/link-$P/.data/pgdata" ] ||
      fail "refusal $c: Docker did not record the linked path, so this case proves nothing"
    ere="The container ${P}x-db-1 uses the data folder [.]data/pgdata, but it is not part of the compose project this run reads [(]${P}[)]: it belongs to the compose project ${P}x[.]" ;;
  sidecar)
    # A second service of the same compose project on the same files. The script stops only
    # the app and the database, and so do the commands it prints.
    write_override "$IMAGE" '' $'  sidecar:\n    image: postgres:16-alpine\n    entrypoint: ["sleep", "600"]\n    network_mode: none\n    stop_grace_period: 1s\n    volumes:\n      - ./.data/pgdata:/var/lib/postgresql/data:ro'
    docker compose up -d sidecar >/dev/null 2>&1 || fail "refusal $c: could not start the second service"
    ere="The container $P-sidecar-1 also uses the data folder [.]data/pgdata, and it is not the db container" ;;
  sidecar-parent)
    # A second service with the whole .data folder writable: the database files are in its
    # reach, and nothing stops it.
    write_override "$IMAGE" '' $'  sidecar:\n    image: postgres:16-alpine\n    entrypoint: ["sleep", "600"]\n    network_mode: none\n    stop_grace_period: 1s\n    volumes:\n      - ./.data:/all'
    docker compose up -d sidecar >/dev/null 2>&1 || fail "refusal $c: could not start the second service"
    ere="The container $P-sidecar-1 has the folder [.]data, which holds the database files in [.]data/pgdata, mounted writable" ;;
  no-dotenv)
    PGUP_ENV=(COMPOSE_DISABLE_ENV_FILE=1)
    ere='COMPOSE_DISABLE_ENV_FILE is set' ;;
  db-image-pinned)
    write_override "$IMAGE" '' $'  db:\n    image: postgres:16-alpine'
    ere='postgres:18-alpine' ;;
  wal-env | wal-args)
    # The db service asks for a write-ahead log outside the data folder. The one-off server
    # that builds the new database has no such mount: the log would stay behind in its
    # container, and the new database could not start after the swap.
    if [ "$c" = wal-env ]; then
      write_override "$IMAGE" '' $'  db:\n    environment:\n      POSTGRES_INITDB_WALDIR: /var/lib/postgresql/wal'
    else
      write_override "$IMAGE" '' $'  db:\n    environment:\n      POSTGRES_INITDB_ARGS: --data-checksums -X /var/lib/postgresql/wal'
    fi
    ere='asks for a write-ahead log outside the data folder' ;;
  nested-mount)
    # A mount inside the data folder, with no initdb option and no symbolic link: the
    # one-off server builds the new database without it, and the db container would lay
    # the old folder over the new pg_wal after the swap.
    write_override "$IMAGE" '' $'  db:\n    volumes:\n      - ./.data/pgup-wal:/var/lib/postgresql/data/pg_wal'
    ere='mounts something inside the data folder [(]"/var/lib/postgresql/data/pg_wal"[)]' ;;
  tablespace)
    # A tablespace keeps tables outside the data folder: pg_tblspc holds a link to it.
    docker compose exec -T -u postgres db mkdir /var/lib/postgresql/pgup-ts || fail "refusal $c: could not make a folder for the tablespace"
    psql_db <<<"CREATE TABLESPACE pgup_ts LOCATION '/var/lib/postgresql/pgup-ts';" || fail "refusal $c: could not create the tablespace"
    ere='pg_tblspc is not empty' ;;
  db-user)
    # The db container runs as another user than the one-off server that builds the new
    # database: it could not open that folder after the swap.
    write_override "$IMAGE" '' $'  db:\n    user: "70:70"'
    ere='The db service sets user: "70:70"' ;;
  wal-link)
    # The 16 database itself keeps its write-ahead log behind a symbolic link.
    docker compose stop -t 60 app db >/dev/null 2>&1 || fail "refusal $c: could not stop the stack"
    rw_sh <<<'cd /d/pgdata && mv pg_wal pg_wal_inside && ln -s pg_wal_inside pg_wal'
    ere='pg_wal is a symbolic link' ;;
  shell-major)
    PGUP_ENV=(POSTGRES_MAJOR=16)
    ere='POSTGRES_MAJOR is set in your shell' ;;
  database-url)
    write_override "$IMAGE" $'    environment:\n      DATABASE_URL: postgres://modelhotel:x@db:5432/modelhotel'
    ere='DATABASE_URL' ;;
  old-app-image)
    write_override "$IMG16"
    ere='PostgreSQL 18 client' ;;
  env-file)
    # The .env change would also change this service's settings: refused up front,
    # not after the swap.
    write_override "$IMAGE" '    env_file: .env'
    ere='reads .env with env_file:' ;;
  locked)
    # Another run holds the lock on the folder.
    (
      exec 9<"$FX"
      flock -n 9
      exec sleep 600
    ) &
    LOCKER=$!
    sleep 1
    ere='Another run of this script is going on in' ;;
  locked-data)
    # A run started from another install folder, whose .data is a link to this one, holds
    # the lock on the data folder.
    (
      exec 8<"$FX/.data"
      flock -n 8
      exec sleep 600
    ) &
    LOCKER=$!
    sleep 1
    ere='Another run of this script is going on with the data folder' ;;
  app-drift)
    # .env changed since the app container was created (here: another MASTER_KEY). The
    # "up -d" at the end of a run would create the app anew with it.
    sed -i 's/^MASTER_KEY=.*/MASTER_KEY=pgup-another-master-key-not-a-real-secret-0000000/' "$FX/.env"
    ere='REFUSED at the final checks: The app container was not created from the configuration this script reads here' ;;
  no-terminal)
    args=()
    ere='not a terminal' ;;
  esac
  snapshot "$FX/work/r-$c.0"
  pgup "refuse-$c" "${args[@]}"
  PGUP_ENV=()
  if [ "$c" = locked ] || [ "$c" = locked-data ]; then
    kill "$LOCKER"
    wait "$LOCKER" 2>/dev/null || true
  fi
  snapshot "$FX/work/r-$c.1"
  [ "$c" != app-drift ] || sed -i "s/^MASTER_KEY=.*/MASTER_KEY=$MASTER_KEY/" "$FX/.env"
  expect_rc 1 "refusal $c"
  out_has "$ere" "refusal $c"
  same_snapshot "$FX/work/r-$c.0" "$FX/work/r-$c.1" "refusal $c"
  case $c in
  leftover-pg16)
    [ -n "$(printed_line "$OUT" 'rm -rf /d/pgdata-pg16$')" ] || fail "refusal $c: no delete command printed"
    rw_sh <<<'rmdir /d/pgdata-pg16' ;;
  leftover-new)
    [ -n "$(printed_line "$OUT" 'rm -rf /d/pgdata-18\.new$')" ] || fail "refusal $c: no delete command printed"
    rw_sh <<<'rmdir /d/pgdata-18.new' ;;
  leftover-container) docker rm -f -v "$P-pgup-check" >/dev/null ;;
  other-project)
    cp "$ENV_ORIG" "$FX/.env"
    out_lacks ' up -d' "refusal $c (no advice to start the stack under the other name)"
    # The snapshot only sees this project: nothing may exist under the other name either.
    left=$(docker ps -aq --filter "label=com.docker.compose.project=${P}x")
    if [ -n "$left" ] || docker network inspect "${P}x_default" >/dev/null 2>&1; then
      fail "refusal $c: the refused run made containers or a network for the project ${P}x"
    fi ;;
  linked-mount)
    docker rm -f -v "${P}x-db-1" >/dev/null || fail "refusal $c: could not remove the container on the linked data folder"
    rm "$RUN_DIR/link-$P" ;;
  sidecar | sidecar-parent)
    docker compose rm -sf sidecar >/dev/null 2>&1 || fail "refusal $c: could not remove the second service"
    write_override ;;
  db-image-pinned | database-url | old-app-image | env-file | wal-env | wal-args | nested-mount | db-user) write_override ;;
  tablespace)
    psql_db <<<'DROP TABLESPACE pgup_ts;' || fail "refusal $c: could not drop the tablespace" ;;
  wal-link)
    rw_sh <<<'cd /d/pgdata && rm pg_wal && mv pg_wal_inside pg_wal'
    docker compose up -d >/dev/null 2>&1 || fail "refusal $c: could not start the stack again"
    wait_health || fail "refusal $c: the app did not come back on the restored data folder" ;;
  shell-major)
    # The configured version was never read: no advice to change it.
    out_lacks 'selects (a PostgreSQL version other than|another PostgreSQL version)' "refusal $c" ;;
  esac
  log "ok: refusal $c"
}

sc_refusals() {
  local c
  fixture_up
  for c in ${SUBCASES:-${REFUSAL_CASES[*]}}; do refusal_case "$c"; done
  assert_on 16 none
}

sc_stays_on_16() {
  local dbid ino
  fixture_up fixed16
  dir_facts
  ino=${INO[pgdata]}
  dbid=$(docker compose ps -q db)
  docker compose down -t 30
  cp "$FX/work/compose-current.yml" "$FX/docker-compose.yml"
  check_config
  docker compose up -d
  [ "$(docker compose ps -q db)" != "$dbid" ] || fail "the db container was not recreated"
  assert_on 16 none
  [ "${INO[pgdata]}" = "$ino" ] || fail ".data/pgdata is not the same folder after the compose file change"
}

sc_template_trap() {
  local i
  fixture_up
  live_ident >"$FX/work/ident.0"
  printf 'POSTGRES_MAJOR=18\n' >>"$FX/.env"
  docker compose up -d db
  for ((i = 0; i < 60; i++)); do
    grep -qi 'incompatible' <<<"$(docker compose logs db 2>&1)" && break
    sleep 2
  done
  grep -qi 'incompatible' <<<"$(docker compose logs db 2>&1)" || fail "PostgreSQL 18 on the 16 data logged no incompatibility message"
  [ "$(docker inspect -f '{{.Config.Image}}' "$(docker compose ps -aq db)")" = "$IMG18" ] || fail "the db container is not the 18 image"
  [ "$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{end}}' "$(docker compose ps -aq db)")" != healthy ] ||
    fail "PostgreSQL 18 reports healthy on 16 data"
  if ! folder_ident pgdata | cmp -s - "$FX/work/ident.0"; then
    folder_ident pgdata | diff "$FX/work/ident.0" - | sed 's/^/    /' || true
    fail "PostgreSQL 18 changed the 16 data folder"
  fi
  log "ok: 18 refuses the 16 data and leaves the folder alone"
  note_volumes
  cp "$ENV_ORIG" "$FX/.env"
  docker compose up -d
  assert_on 16 none
  # The upgrade script run in the trap state pins 16 for its own steps.
  printf 'POSTGRES_MAJOR=18\n' >>"$FX/.env"
  cp "$FX/.env" "$FX/work/env.with18"
  docker compose up -d db
  pre_upgrade
  pgup trap-upgrade --yes
  assert_upgraded
  cmp -s "$FX/.env" "$FX/work/env.with18" || fail ".env changed although it already said POSTGRES_MAJOR=18"
}

sc_startup_guard() {
  local i app since
  fixture_up
  docker compose stop -t 30 app db
  rw_sh <<<'cd /d; test ! -e pgdata-aside; mv pgdata pgdata-aside'
  docker compose up -d db
  since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  docker compose up -d app
  app=$(docker compose ps -aq app)
  for ((i = 0; i < 60; i++)); do
    grep -q 'ALLOW_EMPTY_DATABASE' <<<"$(docker logs --since "$since" "$app" 2>&1)" && break
    sleep 2
  done
  grep -q 'refusing to start' <<<"$(docker logs --since "$since" "$app" 2>&1)" || fail "the app logged no refusal on an empty database"
  grep -q 'ALLOW_EMPTY_DATABASE' <<<"$(docker logs --since "$since" "$app" 2>&1)" || fail "the refusal does not name ALLOW_EMPTY_DATABASE"
  for ((i = 0; i < 30; i++)); do # the refusal is logged a moment before the process exits
    [ "$(docker inspect -f '{{.RestartCount}} {{.State.ExitCode}}' "$app")" != "0 0" ] && break
    sleep 1
  done
  [ "$(docker inspect -f '{{.RestartCount}} {{.State.ExitCode}}' "$app")" != "0 0" ] || fail "the app did not exit"
  [ "$(psql_db <<<"SELECT to_regclass('public.schema_migrations') IS NULL;")" = t ] ||
    fail "the refused start created schema_migrations in the empty database"
  log "ok: the app refuses the empty database"
  printf 'ALLOW_EMPTY_DATABASE=true\n' >>"$FX/.env"
  docker compose up -d app
  wait_health || fail "with ALLOW_EMPTY_DATABASE=true the app did not start"
  [ "$(api_major)" = 16 ] || fail "the app is not on the empty 16 database"
  ! has_provider "$SENTINEL" || fail "the app still sees the old data; the empty database was not used"
}

# The guide's Route 3, step by step: a backup made in the dashboard on 16, a new empty data
# folder for 18, ALLOW_EMPTY_DATABASE for the first start, the restore through the app, and
# the way back. The script is not used.
sc_dashboard_route() {
  local status cid n i since fp
  fixture_up
  pre_upgrade
  api_backup r3                    # step 1: the backup and its signature
  add_provider "pgup-late-$TAG"    # recorded after the backup: the route loses it
  docker compose stop -t 30 app db # step 2
  # Step 3: the database gets a new, empty folder; the 16 folder stays as it is.
  sed -i 's#^\( *- \)[.]/[.]data/pgdata:/var/lib/postgresql/data$#\1./.data/pgdata18:/var/lib/postgresql/data#' "$FX/docker-compose.yml"
  grep -q '[.]/[.]data/pgdata18:/var/lib/postgresql/data' "$FX/docker-compose.yml" || fail "could not point the db service at .data/pgdata18"
  printf 'POSTGRES_MAJOR=18\nALLOW_EMPTY_DATABASE=true\n' >>"$FX/.env" # step 4
  since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  docker compose up -d # step 5
  wait_health || fail "the app did not start on the empty PostgreSQL 18 database"
  [ "$(api_major)" = 18 ] || fail "/api/system reports PostgreSQL $(api_major), want 18"
  grep -q 'startup: ALLOW_EMPTY_DATABASE is set' <<<"$(docker logs --since "$since" "$(docker compose ps -q app)" 2>&1)" ||
    fail "the app log has no ALLOW_EMPTY_DATABASE warning"
  ! has_provider "$SENTINEL" || fail "the app sees the old data before the restore: the new folder was not used"
  cid=$(docker compose ps -q app)
  n=$(docker inspect -f '{{.RestartCount}}' "$cid")
  status=$(api_restore r3) # step 6
  [ "$status" = 200 ] || fail "restoring the 16-made backup on 18 answered $status: $(cat "$FX/work/restore.json")"
  for ((i = 0; i < 120; i++)); do
    [ "$(docker inspect -f '{{.RestartCount}}' "$cid")" -gt "$n" ] && break
    sleep 1
  done
  [ "$(docker inspect -f '{{.RestartCount}}' "$cid")" -gt "$n" ] || fail "the app did not restart after the restore"
  wait_health || fail "the app did not come back after the restore"
  sed -i '/^ALLOW_EMPTY_DATABASE=/d' "$FX/.env" # step 7
  docker compose up -d
  wait_health || fail "the app did not start without ALLOW_EMPTY_DATABASE after the restore"
  # Step 8: on 18, with the data of the backup.
  [ "$(api_major)" = 18 ] || fail "/api/system reports PostgreSQL $(api_major) after the restore, want 18"
  [ "$(docker inspect -f '{{.Config.Image}}' "$(docker compose ps -q db)")" = postgres:18-alpine ] || fail "the db container does not run postgres:18-alpine"
  [ "$(ro_sh <<<'cat /d/pgdata18/PG_VERSION')" = 18 ] || fail ".data/pgdata18 is not a PostgreSQL 18 folder"
  has_provider "$SENTINEL" || fail "the sentinel provider is missing after the restore"
  ! has_provider "pgup-late-$TAG" || fail "the row written after the backup is there: nothing was restored"
  fp=$(seed_fp)
  [ "$fp" = "$SEED_FP" ] || fail "the seeded rows differ from the ones written on 16"
  dir_facts
  [ "${INO[pgdata]}" = "$PRE_INO16" ] && [ "${VER[pgdata]}" = 16 ] || fail "the 16 folder .data/pgdata was touched"
  log "ok: restored on PostgreSQL 18 through the app, the 16 folder untouched"
  # The way back: the old volume line, no POSTGRES_MAJOR.
  docker compose stop -t 30 app db
  sed -i 's#^\( *- \)[.]/[.]data/pgdata18:/var/lib/postgresql/data$#\1./.data/pgdata:/var/lib/postgresql/data#' "$FX/docker-compose.yml"
  sed -i '/^POSTGRES_MAJOR=/d' "$FX/.env"
  docker compose up -d
  assert_on 16 none
  has_provider "pgup-late-$TAG" || fail "after going back, the row written before the stop is missing"
}

sc_upgrade() {
  fixture_up
  # Lives in the 16 data folder, not in a dump: the upgrade must say it is not carried over.
  # autovacuum_naptime: the pause before a second dump is read from the server.
  psql_db <<<"ALTER SYSTEM SET work_mem = '8MB'; ALTER SYSTEM SET autovacuum_naptime = '2s'; SELECT pg_reload_conf();" >/dev/null
  pre_upgrade
  # A program changes the database once, at the moment the script stops it, when no session
  # check can see it any more: a row, an index (the schema only) and a large object. None
  # of them is in the dump just made, and the last two are in no fingerprint. The script
  # must notice the change on the stopped data and dump again, so that all three arrive.
  docker_shim <<'EOF'
case " $* " in
*" compose stop -t 300 db "*)
  if [ ! -e "$MARK" ]; then
    "$real" compose exec -T db sh -c 'exec psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' >/dev/null \
      <<<"INSERT INTO providers (name, base_url, enabled) VALUES ('pgup-late', 'http://127.0.0.1:9/v1', false); CREATE INDEX pgup_late_idx ON settings (value); SELECT lo_from_bytea(424242, 'late');" || exit 98
    : >"$MARK"
  fi ;;
esac
EOF
  pgup upgrade --yes
  [ -e "$FX/shim/fired" ] || fail "the late change never happened, so this run proves nothing about it"
  rm -rf "$FX/shim"
  PGUP_ENV=()
  out_has 'changed while it was dumped' "upgrade (a change at the moment of the stop is noticed)"
  out_has "background maintenance 2 seconds to start again" "upgrade (the pause before the second dump is the server's autovacuum_naptime)"
  assert_upgraded
  [ "$(psql_db <<<"SELECT (SELECT count(*) FROM providers WHERE name = 'pgup-late'), (SELECT count(*) FROM pg_indexes WHERE indexname = 'pgup_late_idx'), (SELECT count(*) FROM pg_largeobject_metadata WHERE oid = 424242);")" = '1|1|1' ] ||
    fail "the row, the index or the large object made at the moment of the stop did not arrive on PostgreSQL 18"
  out_has 'Set with ALTER SYSTEM on the 16 server.*work_mem' "upgrade (names the server settings it did not carry over)"
  # The printed way back, pasted without its stop line (as when the stop failed, or reached
  # another compose project): the folder command must refuse under the running server, and
  # the lines after it must leave the deployment as it is.
  snapshot "$FX/work/l0"
  paste_printed < <(printed_block "$OUT" 'The same by hand, without those checks' para | grep -v ' stop -t 300 app db$') >"$SC_DIR/live-paste.out" 2>&1
  sed 's/^/    /' "$SC_DIR/live-paste.out"
  snapshot "$FX/work/l1"
  [ "$PASTE_FAILED" = 2 ] || fail "the way back pasted without the stop: $PASTE_FAILED lines failed, want 2 (the folder command and the .env command)"
  grep -q 'Nothing was moved: PostgreSQL is running on [.]data/pgdata' "$SC_DIR/live-paste.out" ||
    fail "the folder command did not say that PostgreSQL is still running"
  grep -q '[.]env not changed' "$SC_DIR/live-paste.out" || fail "the .env command did not refuse after the folder command refused"
  same_snapshot "$FX/work/l0" "$FX/work/l1" "the way back pasted without the stop"
  assert_on 18 18
  snapshot "$FX/work/s0"
  pgup rerun --yes
  snapshot "$FX/work/s1"
  expect_rc 1 "re-run on 18"
  out_has 'already' "re-run on 18"
  out_lacks 'POSTGRES_MAJOR=16' "re-run on 18 (no advice to set 16)"
  same_snapshot "$FX/work/s0" "$FX/work/s1" "re-run on 18"
}

# The local date of the pre-upgrade backup, from its UTC name.
dump_local_day() {
  local s=${1#backup_}
  date -d "${s:0:4}-${s:4:2}-${s:6:2} ${s:9:2}:${s:11:2}:${s:13:2} UTC" +%Y-%m-%d
}

confirm_refused() { # LABEL (after a run)
  expect_rc 1 "$1"
  out_has 'lost' "$1 (the warning says data is lost)"
  grep -qF "$(dump_local_day "$DUMP")" "$OUT" || fail "$1: the warning does not name the date of the backup ($(dump_local_day "$DUMP"))"
}

sc_rollback_confirm() {
  local i=0 c
  fixture_up
  # The upgrade question on a terminal: anything but yes changes nothing.
  snapshot "$FX/work/u0"
  pty_pgup upgrade-no no -- ./scripts/pg-upgrade.sh
  snapshot "$FX/work/u1"
  expect_rc 1 "upgrade answered no on a terminal"
  out_has 'You did not type yes' "upgrade answered no on a terminal"
  same_snapshot "$FX/work/u0" "$FX/work/u1" "upgrade answered no on a terminal"
  pre_upgrade
  pty_pgup upgrade yes -- ./scripts/pg-upgrade.sh
  assert_upgraded
  # On a terminal each flag answers only its own question: --yes the first, so
  # ROLL BACK is still asked; --accept-data-loss the second, so yes is still asked.
  for c in no-terminal yes-only accept-only wrong-phrase pty-yes-only pty-accept-only; do
    snapshot "$FX/work/c$i"
    case $c in
    no-terminal) pgup rb-no-terminal --rollback ;;
    yes-only) pgup rb-yes-only --rollback --yes ;;
    accept-only) pgup rb-accept-only --rollback --accept-data-loss ;;
    wrong-phrase) pty_pgup rb-wrong-phrase yes 'roll back' -- ./scripts/pg-upgrade.sh --rollback ;;
    pty-yes-only)
      pty_pgup rb-pty-yes-only 'roll back' -- ./scripts/pg-upgrade.sh --rollback --yes
      out_has 'You did not type ROLL BACK exactly' "rollback --yes on a terminal (still asks for ROLL BACK)" ;;
    pty-accept-only)
      pty_pgup rb-pty-accept-only no -- ./scripts/pg-upgrade.sh --rollback --accept-data-loss
      out_has 'You did not type yes' "rollback --accept-data-loss on a terminal (still asks for yes)" ;;
    esac
    snapshot "$FX/work/c$i.after"
    confirm_refused "rollback $c"
    [ "$c" != yes-only ] || out_has 'accept-data-loss' "rollback with --yes only"
    same_snapshot "$FX/work/c$i" "$FX/work/c$i.after" "rollback $c"
    i=$((i + 1))
  done
  pre_rollback
  pty_pgup rb-confirmed yes 'ROLL BACK' -- ./scripts/pg-upgrade.sh --rollback
  assert_rolled_back folder
}

sc_roundtrip_folder() {
  local line
  fixture_up
  pre_upgrade
  pgup upgrade-1 --yes
  assert_upgraded
  add_provider "pgup-on18-$TAG"
  pre_rollback
  pgup rollback-1 --rollback --yes --accept-data-loss
  assert_rolled_back folder "pgup-on18-$TAG"
  out_has 'providers: 1 row then, 2 now [(]1 added, all lost[)]' "rollback warning (rows added since the upgrade)"
  out_has '[(]less than an hour ago[)]' "rollback warning (how long ago)"
  out_has 'Front Desk fleet primary, pause auto-sync' "rollback warning (Front Desk)"
  pre_upgrade
  pgup upgrade-2 --yes
  assert_upgraded
  snapshot "$FX/work/s0"
  pgup rollback-2-refused --rollback --yes --accept-data-loss
  snapshot "$FX/work/s1"
  expect_rc 1 "second rollback with .data/pgdata-pg18-rolledback in the way"
  out_has 'pgdata-pg18-rolledback' "second rollback refusal"
  same_snapshot "$FX/work/s0" "$FX/work/s1" "second rollback refusal"
  line=$(printed_line "$OUT" 'rm -rf /d/pgdata-pg18-rolledback$')
  [ -n "$line" ] || fail "the refusal printed no delete command for .data/pgdata-pg18-rolledback"
  run_printed <<<"$line"
  add_provider "pgup-on18b-$TAG"
  pre_rollback
  pgup rollback-2 --rollback --yes --accept-data-loss
  assert_rolled_back folder "pgup-on18b-$TAG"
  # The printed way to undo the rollback brings back the 18 data as it was.
  printed_block "$OUT" 'To undo this rollback and run on that PostgreSQL 18 data again' | run_printed
  assert_on 18 18 loose
  has_provider "pgup-on18b-$TAG" || fail "undoing the rollback did not bring back the row written on 18"
  dir_facts
  [ "${INO[pgdata]}" = "$PRE_INO18" ] || fail "undoing the rollback did not bring back the 18 folder"
  [ "${INO[pgdata-pg16]}" = "$PRE_INO16" ] || fail "undoing the rollback did not park the 16 folder as .data/pgdata-pg16"
  # That parked 16 folder ran after the upgrade (during rollback 2), so it no longer
  # holds the state of the backup time: a folder rollback must refuse it up front.
  snapshot "$FX/work/s2"
  pgup rollback-3-used-folder --rollback --yes --accept-data-loss
  snapshot "$FX/work/s3"
  expect_rc 1 "rollback onto a 16 folder that was started after the upgrade"
  out_has 'was started after the upgrade' "rollback onto a used 16 folder"
  out_has 'rollback --from-dump' "rollback onto a used 16 folder (points to the dump)"
  same_snapshot "$FX/work/s2" "$FX/work/s3" "rollback onto a used 16 folder"
}

# api_backup PREFIX: creates a backup, downloads it and its signature to
# work/PREFIX.{dump,sig,name}.
api_backup() {
  local name
  name=$(api POST /api/backups | jq -er .filename) || fail "creating a backup through the API failed"
  api GET "/api/backups/$name" -o "$FX/work/$1.dump"
  api GET "/api/backups/$name/signature" | jq -er .signature >"$FX/work/$1.sig"
  printf '%s' "$name" >"$FX/work/$1.name"
  log "backup through the API: $name"
}

api_restore() { # PREFIX: prints the HTTP status; the body goes to work/restore.json
  local b
  b=$(base_url) || fail "the app publishes no port"
  curl -sS --max-time 600 -o "$FX/work/restore.json" -w '%{http_code}' -X POST \
    -H "Authorization: Bearer $ADMIN_TOKEN" \
    --form-string "admin_token=$ADMIN_TOKEN" \
    --form-string "signature=$(cat "$FX/work/$1.sig")" \
    -F "dump=@$FX/work/$1.dump;filename=$(cat "$FX/work/$1.name")" \
    "$b/api/backups/restore"
}

app_state() { docker inspect -f '{{.Id}} {{.State.StartedAt}} {{.RestartCount}}' "$(docker compose ps -q app)"; }

sc_roundtrip_dump() {
  local first status cid n i line before
  fixture_up
  pre_upgrade
  pgup upgrade-1 --yes
  assert_upgraded
  first=$DUMP
  add_provider "pgup-on18-$TAG"
  api_backup b18
  add_provider "pgup-late-$TAG"
  log "taking the whole stack down and up again"
  docker compose down -t 30
  docker compose up -d
  wait_health || fail "the stack did not come back after down and up"
  has_provider "pgup-late-$TAG" || fail "the row written after the backup is missing before the restore"
  cid=$(docker compose ps -q app)
  n=$(docker inspect -f '{{.RestartCount}}' "$cid")
  status=$(api_restore b18)
  [ "$status" = 200 ] || fail "restoring the 18-made backup on 18 answered $status: $(cat "$FX/work/restore.json")"
  for ((i = 0; i < 120; i++)); do
    [ "$(docker inspect -f '{{.RestartCount}}' "$cid")" -gt "$n" ] && break
    sleep 1
  done
  [ "$(docker inspect -f '{{.RestartCount}}' "$cid")" -gt "$n" ] || fail "the app did not restart after the restore"
  wait_health || fail "the app did not come back after the restore"
  has_provider "pgup-on18-$TAG" || fail "the row written on 18 before the backup is missing after the restore"
  ! has_provider "pgup-late-$TAG" || fail "the row written after the backup survived the restore: nothing was restored"
  assert_on 18 18
  pre_rollback
  pgup rollback --rollback --from-dump --yes --accept-data-loss
  assert_rolled_back dump "pgup-on18-$TAG"
  api POST /api/backups >/dev/null || fail "creating a backup on 16 after the rollback failed"
  before=$(app_state)
  status=$(api_restore b18)
  [ "$status" = 400 ] || fail "offering the 18-made backup on 16 answered $status, want 400: $(cat "$FX/work/restore.json")"
  [ "$(jq -r '.code // empty' "$FX/work/restore.json")" = backup_newer_postgres ] ||
    fail "offering the 18-made backup on 16 answered $(cat "$FX/work/restore.json"), want code backup_newer_postgres"
  sleep 3
  [ "$(app_state)" = "$before" ] || fail "the refused restore restarted the app"
  assert_on 16 16
  snapshot "$FX/work/s0"
  pgup upgrade-2-refused --yes
  snapshot "$FX/work/s1"
  expect_rc 1 "upgrade with .data/pgdata-pg16 in the way"
  out_has 'pgdata-pg16' "upgrade refusal"
  same_snapshot "$FX/work/s0" "$FX/work/s1" "upgrade refusal"
  line=$(printed_line "$OUT" 'rm -rf /d/pgdata-pg16$')
  [ -n "$line" ] || fail "the refusal printed no delete command for .data/pgdata-pg16"
  run_printed <<<"$line"
  pre_upgrade
  pgup upgrade-2 --yes
  assert_upgraded
  [ "$DUMP" != "$first" ] || fail "the second upgrade made no new dump"
  # UNDO-ROLLBACK.txt is still the one of the first rollback: its folder is there, but
  # .data/pgdata is now another database, on 18. Pasted, the commands must change nothing.
  dir_facts
  before=${INO[pgdata]}
  ro_sh <<<'cat /d/pg-upgrade/UNDO-ROLLBACK.txt' >"$FX/work/undo-stale.txt"
  paste_printed < <(printed_block "$FX/work/undo-stale.txt" 'To undo this rollback and run on that PostgreSQL 18 data again')
  [ "$PASTE_FAILED" -gt 0 ] || fail "the undo commands of an earlier rollback ran without a refusal"
  dir_facts
  [ "${INO[pgdata]}" = "$before" ] || fail "the undo commands of an earlier rollback replaced the live 18 data"
  [ "${INO[pgdata-pg16-from-dump]}" = - ] || fail "the undo commands of an earlier rollback parked the live data as .data/pgdata-pg16-from-dump"
  [ "${VER[pgdata-pg18-rolledback]}" = 18 ] || fail "the undo commands of an earlier rollback moved .data/pgdata-pg18-rolledback"
  assert_on 18 18 loose
  # Without the kept 16 folder, a plain --rollback (no --from-dump) takes the dump.
  # The folders of the first round trip go with the delete commands the script prints.
  pgup rollback-2-refused --rollback --yes --accept-data-loss
  expect_rc 1 "rollback with .data/pgdata-pg18-rolledback in the way"
  line=$(printed_line "$OUT" 'rm -rf /d/pgdata-pg18-rolledback$')
  [ -n "$line" ] || fail "the refusal printed no delete command for .data/pgdata-pg18-rolledback"
  run_printed <<<"$line"
  rw_sh <<<'rm -rf /d/pgdata-pg16'
  pre_rollback
  pgup rollback-2 --rollback --yes --accept-data-loss
  assert_rolled_back dump
  out_has 'loaded into a new PostgreSQL 16 database' "rollback without the kept folder (says it used the dump)"
  # The printed undo brings back the 18 folder and parks the rebuilt 16 data.
  printed_block "$OUT" 'To undo this rollback and run on that PostgreSQL 18 data again' | run_printed
  assert_on 18 18 loose
  dir_facts
  [ "${INO[pgdata]}" = "$PRE_INO18" ] || fail "undoing the dump rollback did not bring back the 18 folder"
  [ "${VER[pgdata-pg16-from-dump]}" = 16 ] || fail "undoing the dump rollback did not park the rebuilt 16 data as .data/pgdata-pg16-from-dump"
}

flip_byte() { # PATH-UNDER-.data OFFSET [BYTE]: writes BYTE (default: old + 1) and prints the old byte
  rw_sh "$1" "$2" "${3:-}" <<'SH'
f=/d/$1 o=$2
b=$(dd if="$f" bs=1 skip="$o" count=1 2>/dev/null | od -An -tu1 | tr -d ' ')
n=${3:-$(((b + 1) % 256))}
printf "$(printf '\\%03o' "$n")" | dd of="$f" bs=1 seek="$o" count=1 conv=notrunc 2>/dev/null
echo "$b"
SH
}

sc_dump_damaged() {
  local size off orig line
  fixture_up
  pre_upgrade
  pgup upgrade --yes
  assert_upgraded
  size=$(ro_sh "$DUMP" <<<'stat -c %s "/d/backups/$1"')
  off=$((size / 2))
  flip_byte "backups/$DUMP" "$off" >/dev/null
  orig=$(flip_byte "pg-upgrade/$DUMP" "$off")
  snapshot "$FX/work/s0"
  pgup rollback-both-damaged --rollback --from-dump --yes --accept-data-loss
  snapshot "$FX/work/s1"
  expect_rc 1 "rollback from two damaged dumps"
  out_has 'checksum|sha-?256|damaged|does not match' "rollback from two damaged dumps"
  same_snapshot "$FX/work/s0" "$FX/work/s1" "rollback from two damaged dumps"
  flip_byte "pg-upgrade/$DUMP" "$off" "$orig" >/dev/null
  flip_byte "backups/$DUMP" "$off" "$orig" >/dev/null
  # Only the second copy damaged: said, and the first one is used.
  flip_byte "pg-upgrade/$DUMP" "$off" >/dev/null
  snapshot "$FX/work/s2"
  pgup rollback-check-second-damaged --rollback --from-dump --check
  snapshot "$FX/work/s3"
  expect_rc 0 "rollback check with the second copy damaged"
  out_has 'the second copy .* does not match its checksum .* Using the first copy' "rollback check with the second copy damaged"
  same_snapshot "$FX/work/s2" "$FX/work/s3" "rollback check with the second copy damaged"
  flip_byte "pg-upgrade/$DUMP" "$off" "$orig" >/dev/null
  # Both copies change after the checks passed, while the rollback stops the app: the
  # check right before the restore must stop the run with the 18 data untouched.
  live_ident >"$FX/work/rb18.ident"
  sha256sum <"$FX/.env" >"$FX/work/rb.env"
  docker_shim <<'EOF'
case " $* " in
*" compose stop app "*)
  if [ ! -e "$MARK" ]; then
    "$real" run --rm --network none --mount "type=bind,src=$DATA,dst=/d" --entrypoint sh postgres:16-alpine -ec '
for f in /d/backups/*_pre-pg18.dump /d/pg-upgrade/*_pre-pg18.dump; do
  b=$(dd if="$f" bs=1 skip=2000 count=1 2>/dev/null | od -An -tu1 | tr -d " ")
  printf "$(printf "\\%03o" $(((b + 1) % 256)))" | dd of="$f" bs=1 seek=2000 count=1 conv=notrunc 2>/dev/null
done' || exit 97
    : >"$MARK"
  fi ;;
esac
EOF
  pgup rollback-damaged-late --rollback --from-dump --yes --accept-data-loss
  PGUP_ENV=()
  [ -e "$FX/shim/fired" ] || fail "rollback-damaged-late: the injected fault never fired, so this case proves nothing"
  rm -rf "$FX/shim"
  expect_rc 2 "rollback with both copies damaged after the checks"
  out_has 'STOPPED at Rollback step 2: ' "rollback with both copies damaged after the checks"
  out_has 'Neither copy of the dump' "rollback with both copies damaged after the checks"
  folder_ident pgdata | cmp -s - "$FX/work/rb18.ident" || fail "rollback-damaged-late: .data/pgdata is not the same 18 folder with the same files"
  sha256sum <"$FX/.env" | cmp -s - "$FX/work/rb.env" || fail "rollback-damaged-late: .env changed"
  dir_facts
  [ "${INO[pgdata-16.new]}" = - ] || fail "rollback-damaged-late: .data/pgdata-16.new was made from a dump that failed its check"
  no_helpers
  printed_block "$OUT" 'bring the deployment back' | run_printed
  assert_on 18 18
  orig=$(flip_byte "backups/$DUMP" 2000)
  flip_byte "backups/$DUMP" 2000 "$(((orig + 255) % 256))" >/dev/null
  flip_byte "pg-upgrade/$DUMP" 2000 "$(((orig + 255) % 256))" >/dev/null
  # A rebuilt 16 that differs from the recorded fingerprint stops before the swap.
  live_ident >"$FX/work/rb18.ident"
  sha256sum <"$FX/.env" >"$FX/work/rb.env"
  docker_shim <<'EOF'
case " $* " in
*"$P-pgup-pg16"*pg_restore*)
  "$real" "$@" || exit $?
  "$real" exec -i "$P-pgup-pg16" sh -c 'exec psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
    <<<"UPDATE settings SET value = value || 'x' WHERE key = 'pgup_seed_marker';" || exit 98
  : >"$MARK"
  exit 0 ;;
esac
EOF
  pgup rollback-changed --rollback --from-dump --yes --accept-data-loss
  PGUP_ENV=()
  [ -e "$FX/shim/fired" ] || fail "rollback-changed: the injected fault never fired, so this case proves nothing"
  rm -rf "$FX/shim"
  expect_rc 2 "rollback with a rebuilt 16 that differs"
  out_has 'STOPPED at Rollback step 2: The rebuilt 16 database differs from the fingerprint recorded at the upgrade' "rollback with a rebuilt 16 that differs"
  if ! folder_ident pgdata | cmp -s - "$FX/work/rb18.ident"; then
    folder_ident pgdata | diff "$FX/work/rb18.ident" - | sed 's/^/    /' || true
    fail "rollback-changed: .data/pgdata is not the same 18 folder with the same files"
  fi
  sha256sum <"$FX/.env" | cmp -s - "$FX/work/rb.env" || fail "rollback-changed: .env changed"
  no_helpers
  printed_block "$OUT" 'bring the deployment back' | run_printed
  assert_on 18 18
  line=$(printed_line "$OUT" 'rm -rf /d/pgdata-16\.new$')
  [ -n "$line" ] || fail "rollback-changed: no delete command for .data/pgdata-16.new"
  run_printed <<<"$line"
  # The whole .data/backups folder gone (the second copy exists for the day the first
  # one is): the rollback says so, makes the folder again and uses the second copy.
  rw_sh <<<'mv /d/backups /d/backups-aside'
  pre_rollback
  pgup rollback-backups-gone --rollback --from-dump --yes --accept-data-loss
  assert_rolled_back dump
  out_has 'does not match its checksum .* Using the second copy' "rollback without .data/backups (warns, uses the second copy)"
}

failure_case() {
  local c=$1 ere spid line i
  log "== failure case: $c"
  rm -f "$FX/shim/fired" "$FX/work/fired"
  PGUP_ENV=()
  live_ident >"$FX/work/f-$c.0"
  sha256sum <"$FX/.env" >"$FX/work/f-$c.env"
  case $c in
  kill)
    # Step 13 or 14: on a fast machine the kill can land just after the restore
    # (during ANALYZE or the fingerprint read); either way nothing was swapped.
    ere='STOPPED at Step 1[34]: '
    when_restoring docker kill "$P-pgup-pg18"
    pgup fail-kill --yes
    stop_watcher ;;
  truncate)
    ere='STOPPED at Step 11: The dump did not read back in full'
    docker_shim <<'EOF'
case " $* " in
*" --name $P-pgup-dump "*)
  : >"$MARK"
  { head -c 4096; cat >/dev/null; } | "$real" "$@"
  exit "${PIPESTATUS[1]}" ;;
esac
EOF
    pgup fail-truncate --yes ;;
  disk)
    ere='STOPPED at Step 9: Not enough free space'
    df_shim
    pgup fail-disk --yes ;;
  stuck-docker)
    # The Docker call that clears the helper containers at the end of a stopped run hangs, as
    # with a Docker daemon on a stalled disk. Ctrl-C is off at that point, so the script has
    # to end the call itself: the run must still finish and print the way back.
    ere='STOPPED at Step 9: Not enough free space'
    df_shim
    docker_shim keep <<'EOF'
case " $* " in
*" rm -f -v $P-pgup-check "*)
  : >"$MARK.stuck"
  # The script's exit handler ignores TERM and this stand-in inherits that, so "timeout" has
  # to KILL it, and where that ends only the stand-in itself the sleep lives on. It must not
  # keep the script's locks (fd 8 and 9) or its log pipe; the case ends it afterwards.
  sleep 300 8<&- 9<&- >/dev/null 2>&1 &
  echo "$!" >"$MARK.pid"
  wait "$!"
  : >"$MARK.outlived"
  exit 0 ;;
esac
EOF
    pgup fail-stuck-docker --yes
    if [ -s "$FX/shim/fired.pid" ]; then kill -KILL "$(cat "$FX/shim/fired.pid")" 2>/dev/null || true; fi
    [ -e "$FX/shim/fired.stuck" ] || fail "failure $c: the hanging Docker call never ran, so this case proves nothing"
    [ ! -e "$FX/shim/fired.outlived" ] || fail "failure $c: the script waited five minutes for a Docker call that hung" ;;
  stuck-log)
    # The log cannot be written, as on a stalled disk: tee, which carries the output to the
    # terminal and to the log, takes nothing in. The way back must reach the terminal anyway.
    ere='The log of this run: '
    df_shim
    cat >"$FX/shim/tee" <<EOF
#!/usr/bin/env bash
# The script's start-up check of tee (on /dev/null) passes through.
case " \$* " in *" /dev/null "*) exec $(printf %q "$(command -v tee)") "\$@" ;; esac
# The stand-in lives on after the run; it must not keep the script's locks (fd 8 and 9).
echo "\$\$" >$(printf %q "$FX/shim/fired.pid")
exec sleep 300 8<&- 9<&-
EOF
    chmod 755 "$FX/shim/tee"
    pgup fail-stuck-log --yes
    if [ -s "$FX/shim/fired.pid" ]; then kill -KILL "$(cat "$FX/shim/fired.pid")" 2>/dev/null || true; fi
    [ -s "$FX/shim/fired.pid" ] || fail "failure $c: the stand-in for tee never ran, so this case proves nothing" ;;
  client)
    # Another session on the server once the app is stopped: a change it made during
    # the upgrade would be in neither the dump nor the fingerprint. It sits on the default
    # "postgres" database, where it could put a table after the script found none.
    ere='STOPPED at Step 9: Another program is connected to the database server [(]psql from inside the db container on the database postgres[)]'
    docker compose exec -T db sh -c 'exec psql -X -q -U "$POSTGRES_USER" -d postgres -c "SELECT pg_sleep(900)"' >/dev/null 2>&1 &
    spid=$!
    for ((i = 0; i < 30; i++)); do
      [ "$(psql_db <<<"SELECT count(*) FROM pg_stat_activity WHERE query LIKE '%pg_sleep(900)%' AND pid <> pg_backend_pid();")" = 1 ] && break
      sleep 1
    done
    [ "$(psql_db <<<"SELECT count(*) FROM pg_stat_activity WHERE query LIKE '%pg_sleep(900)%' AND pid <> pg_backend_pid();")" = 1 ] ||
      fail "failure $c: the extra session did not start"
    : >"$FX/work/fired"
    pgup fail-client --yes
    psql_db <<<"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query LIKE '%pg_sleep(900)%' AND pid <> pg_backend_pid();" >/dev/null
    wait "$spid" || true ;;
  default-db)
    # A table of the operator's in the default "postgres" database. The dump carries the
    # Model Hotel database only: the table would be left behind without a word.
    ere='STOPPED at Step 9: The default database "postgres" on this server holds tables or other objects of yours'
    docker compose exec -T db sh -c 'exec psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d postgres' \
      <<<"CREATE TABLE pgup_operator_notes (note text); INSERT INTO pgup_operator_notes VALUES ('kept');" ||
      fail "failure $c: could not create a table in the postgres database"
    live_ident >"$FX/work/f-$c.0"
    : >"$FX/work/fired"
    pgup fail-default-db --yes ;;
  default-db-late)
    # The same table, made by a short-lived client while the first dump runs. The transaction
    # counter shows a change, so the script dumps again: that second try must look into the
    # default databases again, or the upgrade ends well with the table left behind.
    ere='STOPPED at Step 10: The default database "postgres" on this server holds tables or other objects of yours'
    docker_shim <<'EOF'
case " $* " in
*" exec -T db sh -c exec pg_dump "*)
  if [ ! -e "$MARK" ]; then
    "$real" compose exec -T db sh -c 'exec psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d postgres' \
      <<<"CREATE TABLE pgup_operator_notes (note text); INSERT INTO pgup_operator_notes VALUES ('kept');" || exit 98
    : >"$MARK"
  fi ;;
esac
EOF
    pgup fail-default-db-late --yes ;;
  closed-db)
    # A default database that takes no connections: the script cannot look into it, so it
    # cannot know that nothing of the operator's is in there.
    ere='STOPPED at Step 9: A default database of this server does not accept connections [(]postgres[)]'
    psql_db <<<'ALTER DATABASE postgres ALLOW_CONNECTIONS false;' || fail "failure $c: could not close the postgres database"
    live_ident >"$FX/work/f-$c.0"
    : >"$FX/work/fired"
    pgup fail-closed-db --yes ;;
  repl-slot)
    # A replication slot (a standby or a tool reads this server's changes) and a subscription
    # (another server feeds this one): neither would follow to the new 18 database.
    ere='STOPPED at Step 9: This server takes part in replication [(]the slot pgup_slot, the subscription pgup_sub[)]'
    psql_db <<<"SELECT pg_create_physical_replication_slot('pgup_slot');" >/dev/null || fail "failure $c: could not create a replication slot"
    psql_db <<<"CREATE SUBSCRIPTION pgup_sub CONNECTION 'dbname=nowhere' PUBLICATION pgup_pub WITH (connect = false, slot_name = NONE);" >/dev/null 2>&1 ||
      fail "failure $c: could not create a subscription"
    live_ident >"$FX/work/f-$c.0"
    : >"$FX/work/fired"
    pgup fail-repl-slot --yes ;;
  repl-slot-late)
    # A replication slot made while the dump runs, by a session that is gone before the
    # script looks for other clients. Making a slot takes no transaction ID, so the counter
    # does not show it: the script must look into the stopped folder.
    ere='STOPPED at Step 10: A replication slot was created on the 16 database while this script dumped it'
    live_ident >"$FX/work/f-$c.0"
    docker_shim <<'EOF'
case " $* " in
*" exec -T db sh -c exec pg_dump "*)
  if [ ! -e "$MARK" ]; then
    "$real" compose exec -T db sh -c 'exec psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
      <<<"SELECT pg_create_physical_replication_slot('pgup_slot');" >/dev/null || exit 98
    : >"$MARK"
  fi ;;
esac
EOF
    pgup fail-repl-slot-late --yes ;;
  walsender-late)
    # A WAL receiver without a slot that attaches while the dump runs: no transaction ID,
    # nothing in pg_replslot, and not a client backend.
    ere='STOPPED at Step 10: Another program is connected to the database server [(]pg_receivewal'
    live_ident >"$FX/work/f-$c.0"
    docker_shim <<'EOF'
case " $* " in
*" exec -T db sh -c exec pg_dump "*)
  if [ ! -e "$MARK" ]; then
    "$real" compose exec -d -T db sh -c 'mkdir -p /tmp/pgup-wal && exec pg_receivewal -D /tmp/pgup-wal -U "$POSTGRES_USER"' || exit 98
    : >"$MARK"
  fi ;;
esac
EOF
    pgup fail-walsender-late --yes ;;
  template-db)
    # A database of the operator's that is marked as a template. The list of other
    # databases must not skip it: the dump does not carry it.
    ere='STOPPED at Step 9: The server also holds other databases [(]pgup_forms[)]'
    psql_db <<<'CREATE DATABASE pgup_forms IS_TEMPLATE true;' || fail "failure $c: could not create a template database"
    live_ident >"$FX/work/f-$c.0"
    : >"$FX/work/fired"
    pgup fail-template-db --yes ;;
  extra-role)
    # A role the operator made. The dump carries no roles: it would be gone on 18.
    ere='STOPPED at Step 9: The server has other roles [(]pgup_reader[)]'
    psql_db <<<'CREATE ROLE pgup_reader LOGIN;' || fail "failure $c: could not create a role"
    live_ident >"$FX/work/f-$c.0"
    : >"$FX/work/fired"
    pgup fail-extra-role --yes ;;
  mismatch)
    ere='STOPPED at Step 14: The new 18 database differs from the 16 one'
    docker_shim <<'EOF'
case " $* " in
*"$P-pgup-pg18"*pg_restore*)
  "$real" "$@" || exit $?
  "$real" exec -i "$P-pgup-pg18" sh -c 'exec psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
    <<<"INSERT INTO settings (key, value) VALUES ('pgup_injected', 'x') ON CONFLICT DO NOTHING;" || exit 98
  : >"$MARK"
  exit 0 ;;
esac
EOF
    pgup fail-mismatch --yes ;;
  changed)
    # Same row counts, one value different: only the content fingerprint sees it.
    ere='STOPPED at Step 14: The new 18 database differs from the 16 one'
    docker_shim <<'EOF'
case " $* " in
*"$P-pgup-pg18"*pg_restore*)
  "$real" "$@" || exit $?
  "$real" exec -i "$P-pgup-pg18" sh -c 'exec psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
    <<<"UPDATE settings SET value = value || 'x' WHERE key = 'pgup_seed_marker';" || exit 98
  : >"$MARK"
  exit 0 ;;
esac
EOF
    pgup fail-changed --yes ;;
  late-write)
    # A program writes at the moment of every stop, when no session check can see it any
    # more. The script must notice it each time on the stopped data, throw the dump away
    # and dump again, and give up after three tries with nothing but the 16 data in place.
    ere='STOPPED at Step 10: The 16 database kept changing while it should be idle'
    psql_db <<<"ALTER SYSTEM SET autovacuum_naptime = '2s'; SELECT pg_reload_conf();" >/dev/null # a short pause between the tries
    docker_shim <<'EOF'
case " $* " in
*" compose stop -t 300 db "*)
  "$real" compose exec -T db sh -c 'exec psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
    <<<"INSERT INTO settings (key, value) VALUES ('pgup_late_write', 'x') ON CONFLICT (key) DO UPDATE SET value = settings.value || 'x';" || exit 98
  : >"$MARK" ;;
esac
EOF
    pgup fail-late-write --yes
    [ "$(grep -c 'changed while it was dumped' "$OUT")" = 2 ] || fail "failure late-write: want two more tries after the first (output in $OUT)" ;;
  damaged)
    # Both copies of the checked dump change after the check, just before the
    # restore into 18: the checksum test right before the restore must stop it.
    ere='STOPPED at Step 13: The dump cannot be trusted any more'
    docker_shim <<'EOF'
case " $* " in
*" run -d --name $P-pgup-pg18 "*)
  "$real" run --rm --network none --mount "type=bind,src=$DATA,dst=/d" --entrypoint sh postgres:16-alpine -ec '
for f in /d/backups/*_pre-pg18.dump /d/pg-upgrade/*_pre-pg18.dump; do
  b=$(dd if="$f" bs=1 skip=2000 count=1 2>/dev/null | od -An -tu1 | tr -d " ")
  printf "$(printf "\\%03o" $(((b + 1) % 256)))" | dd of="$f" bs=1 seek=2000 count=1 conv=notrunc 2>/dev/null
done' || exit 97
  : >"$MARK"
  exec "$real" "$@" ;;
esac
EOF
    pgup fail-damaged --yes
    out_has 'Neither copy of the dump' "failure damaged" ;;
  one-copy)
    # Only the first copy changes after the check: a copy that went bad within
    # minutes stops the upgrade, with the 16 data untouched.
    ere='STOPPED at Step 13: The dump cannot be trusted any more'
    docker_shim <<'EOF'
case " $* " in
*" run -d --name $P-pgup-pg18 "*)
  "$real" run --rm --network none --mount "type=bind,src=$DATA,dst=/d" --entrypoint sh postgres:16-alpine -ec '
for f in /d/backups/*_pre-pg18.dump; do
  b=$(dd if="$f" bs=1 skip=2000 count=1 2>/dev/null | od -An -tu1 | tr -d " ")
  printf "$(printf "\\%03o" $(((b + 1) % 256)))" | dd of="$f" bs=1 seek=2000 count=1 conv=notrunc 2>/dev/null
done' || exit 97
  : >"$MARK"
  exec "$real" "$@" ;;
esac
EOF
    pgup fail-one-copy --yes
    out_has 'goes on only with both copies intact' "failure one-copy" ;;
  swap)
    ere='Did not swap the data folders'
    swap_shim
    pgup fail-swap --yes ;;
  sigterm)
    ere='Interrupted at Step 1[34]'
    RUNS=$((RUNS + 1))
    OUT=$SC_DIR/$(printf %02d "$RUNS")-fail-sigterm.out
    log "run in the background: scripts/pg-upgrade.sh --yes (SIGTERM during the restore)"
    # The TERM goes to the script itself, never to timeout: a signalled timeout reports
    # the script's status in GNU coreutils and 124 in uutils (Ubuntu 26.04). The wrapper
    # shell writes its pid down and then becomes the script, so the pid is the script's.
    rm -f "$FX/work/script.pid"
    (cd "$FX" && exec env "${SCRIPT_ENV[@]}" timeout -k 30 "$SCRIPT_TIMEOUT" sh -c 'echo "$$" >work/script.pid; exec ./scripts/pg-upgrade.sh --yes') </dev/null >"$OUT" 2>&1 &
    spid=$!
    when_restoring sh -c 'kill -TERM "$(cat "$1")"' sh "$FX/work/script.pid"
    RC=0
    wait "$spid" || RC=$?
    stop_watcher
    log "exit $RC ($OUT)"
    sed 's/^/    | /' "$OUT" ;;
  esac
  PGUP_ENV=()
  [ -e "$FX/shim/fired" ] || [ -e "$FX/work/fired" ] || fail "$c: the injected fault never fired, so this case proves nothing"
  rm -rf "$FX/shim"
  expect_rc 2 "failure $c"
  out_has "$ere" "failure $c"
  # default-db-late: the injected client made a table during the run, so the files differ.
  if [ "$c" != default-db-late ] && ! folder_ident pgdata | cmp -s - "$FX/work/f-$c.0"; then
    folder_ident pgdata | diff "$FX/work/f-$c.0" - | sed 's/^/    /' || true
    fail "failure $c: .data/pgdata is not the same 16 folder with the same files"
  fi
  sha256sum <"$FX/.env" | cmp -s - "$FX/work/f-$c.env" || fail "failure $c: .env changed"
  no_helpers
  ! grep -q '\.partial$' <<<"$(ro_sh <<<'ls -A /d/backups')" || fail "failure $c: an unfinished .partial dump is left in backups"
  # A run that got past the dump keeps it, twice, as checked.
  line=$(grep -m 1 -oE 'A checked dump of the 16 database: [.]data/backups/[^ ]+' "$OUT" || true)
  case $c in
  kill | mismatch | changed | swap | sigterm) [ -n "$line" ] || fail "failure $c: the output does not name the checked dump" ;;
  damaged | one-copy) [ -z "$line" ] || fail "failure $c: a dump that failed its check is called checked" ;;
  late-write) [ -z "$line" ] || fail "failure $c: a dump that was thrown away is called checked" ;;
  esac
  if [ -n "$line" ]; then
    ro_sh "${line##*/}" <<'SH' || fail "failure $c: the checked dump or its second copy is gone or changed"
cd /d
want=$(cut -d ' ' -f 1 "pg-upgrade/$1.sha256")
[ "$(sha256sum <"backups/$1" | cut -d ' ' -f 1)" = "$want" ]
[ "$(sha256sum <"pg-upgrade/$1" | cut -d ' ' -f 1)" = "$want" ]
SH
  fi
  printed_block "$OUT" 'bring the deployment back' | run_printed
  assert_on 16 none
  [ "$c" != swap ] || rw_sh <<<'rmdir /d/pgdata-pg16'
  [ "$c" != extra-role ] || psql_db <<<'DROP ROLE pgup_reader;' || fail "failure $c: could not drop the role"
  [ "$c" != closed-db ] || psql_db <<<'ALTER DATABASE postgres ALLOW_CONNECTIONS true;' || fail "failure $c: could not open the postgres database again"
  # The receiver was started in the db container, which this stop never restarted.
  [ "$c" != walsender-late ] || docker compose exec -T db sh -c 'pkill -x pg_receivewal; for i in 1 2 3 4 5 6 7 8 9 10; do pgrep -x pg_receivewal >/dev/null || exit 0; sleep 1; done; exit 1' ||
    fail "failure $c: could not end the WAL receiver"
  [ "$c" != repl-slot-late ] || psql_db <<<"SELECT pg_drop_replication_slot('pgup_slot');" >/dev/null ||
    fail "failure $c: could not drop the replication slot"
  [ "$c" != repl-slot ] || psql_db <<<"SELECT pg_drop_replication_slot('pgup_slot'); DROP SUBSCRIPTION pgup_sub;" >/dev/null ||
    fail "failure $c: could not drop the replication slot and the subscription"
  [ "$c" != template-db ] || psql_db <<<'ALTER DATABASE pgup_forms IS_TEMPLATE false; DROP DATABASE pgup_forms;' ||
    fail "failure $c: could not drop the template database"
  [ "$c" != late-write ] || psql_db <<<'ALTER SYSTEM RESET autovacuum_naptime; SELECT pg_reload_conf();' >/dev/null ||
    fail "failure $c: could not reset autovacuum_naptime"
  { [ "$c" != default-db ] && [ "$c" != default-db-late ]; } ||
    docker compose exec -T db sh -c 'exec psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d postgres' <<<'DROP TABLE pgup_operator_notes;' ||
    fail "failure $c: could not drop the table in the postgres database"
  dir_facts
  if grep -q 'delete the unfinished folder [.]data/pgdata-18[.]new' "$OUT"; then
    [ "${INO[pgdata-18.new]}" != - ] || fail "failure $c: the output says .data/pgdata-18.new was kept, but it is gone"
  fi
  if [ "${INO[pgdata-18.new]}" != - ]; then
    line=$(printed_line "$OUT" 'rm -rf /d/pgdata-18\.new$')
    [ -n "$line" ] || fail "failure $c: .data/pgdata-18.new was kept but no delete command was printed"
    run_printed <<<"$line"
    dir_facts
    [ "${INO[pgdata-18.new]}" = - ] || fail "failure $c: the printed delete command left .data/pgdata-18.new"
  fi
  log "ok: failure $c"
}

sc_failures() {
  local c
  fixture_up current "$BULK_ROWS"
  for c in ${SUBCASES:-${FAILURE_CASES[*]}}; do failure_case "$c"; done
}

# rollback_refusal LABEL ERE ARGS...: a refused rollback (exit 1) leaves everything as it was.
rollback_refusal() {
  local label=$1 ere=$2
  shift 2
  snapshot "$FX/work/rr-$label.0"
  pgup "rb-refuse-$label" "$@"
  snapshot "$FX/work/rr-$label.1"
  expect_rc 1 "rollback refusal $label"
  out_has "$ere" "rollback refusal $label"
  same_snapshot "$FX/work/rr-$label.0" "$FX/work/rr-$label.1" "rollback refusal $label"
  log "ok: rollback refusal $label"
}

# pg16_throwaway kill|stop: a server started on .data/pgdata-pg16 and stopped again,
# cleanly (its checkpoint moves) or by a kill (left as if crashed).
pg16_throwaway() {
  local n=$P-pgup-throwaway i
  docker run -d --name "$n" --network none -e PGDATA=/var/lib/postgresql/data \
    --mount "type=bind,src=$FX/.data/pgdata-pg16,dst=/var/lib/postgresql/data" "$IMG16" >/dev/null
  for ((i = 0; i < 60; i++)); do
    docker exec "$n" pg_isready -q -h 127.0.0.1 >/dev/null 2>&1 && break
    sleep 1
  done
  docker exec "$n" pg_isready -q -h 127.0.0.1 >/dev/null 2>&1 || fail "the throwaway server on .data/pgdata-pg16 did not start"
  if [ "$1" = kill ]; then
    docker kill "$n" >/dev/null
  else
    docker stop -t 60 "$n" >/dev/null
    [ "$(docker inspect -f '{{.State.ExitCode}}' "$n")" = 0 ] || fail "the throwaway server on .data/pgdata-pg16 did not stop cleanly"
  fi
  docker rm -v "$n" >/dev/null
}

sc_rollback_refusals() {
  local mode
  fixture_up
  rollback_refusal on-16 'already PostgreSQL 16[.] There is nothing to roll back' --rollback --yes --accept-data-loss
  pgup usage-from-dump --from-dump
  expect_rc 64 "--from-dump without --rollback"
  out_has 'only go with --rollback' "--from-dump without --rollback"
  pgup usage-accept --yes --accept-data-loss
  expect_rc 64 "--accept-data-loss without --rollback"
  pgup usage-unknown --no-such-option
  expect_rc 64 "an unknown option"
  pgup help --help
  expect_rc 0 "--help"
  out_has '^Usage: scripts/pg-upgrade[.]sh' "--help"
  pre_upgrade
  pgup upgrade --yes
  assert_upgraded
  rw_sh <<<'cd /d/pg-upgrade; mkdir aside; mv last-upgrade.txt upgrade-*.txt aside/'
  rollback_refusal no-record 'There is no record of an upgrade' --rollback --yes --accept-data-loss
  # Records of another 18 database (another system identifier).
  rw_sh <<<'cd /d/pg-upgrade; for f in aside/*; do sed "s/^sysid18=.*/sysid18=1/" "$f" >"${f#aside/}"; done'
  rollback_refusal other-sysid 'belongs to another upgrade' --rollback --yes --accept-data-loss
  # With the folder a rollback parks the 18 data in: maybe the only copy, so no delete command.
  rw_sh <<<'mkdir /d/pgdata-pg18-rolledback'
  rollback_refusal other-sysid-parked 'Do not delete anything' --rollback --yes --accept-data-loss
  out_lacks 'rm -rf /d/pgdata-pg18-rolledback' "a record of another database beside a parked 18 folder"
  rw_sh <<<'rmdir /d/pgdata-pg18-rolledback'
  rw_sh <<<'cd /d/pg-upgrade; for f in aside/*; do grep -v "^checkpoint=" "$f" >"${f#aside/}"; done'
  rollback_refusal damaged-record 'incomplete or damaged' --rollback --yes --accept-data-loss
  rw_sh <<<'cd /d/pg-upgrade; mv -f aside/* .; rmdir aside'
  rw_sh <<<'mkdir /d/pgdata-16.new'
  rollback_refusal leftover-16new 'Found [.]data/pgdata-16[.]new' --rollback --from-dump --yes --accept-data-loss
  rw_sh <<<'rmdir /d/pgdata-16.new'
  mode=$(stat -c %a "$FX/.env")
  chmod 444 "$FX/.env"
  rollback_refusal env-readonly 'not writable by you' --rollback --yes --accept-data-loss
  chmod "$mode" "$FX/.env"
  docker compose stop -t 30 app db
  pg16_throwaway stop
  docker compose up -d
  rollback_refusal used-pg16 'was started after the upgrade' --rollback --yes --accept-data-loss
  docker compose stop -t 30 app db
  pg16_throwaway kill
  docker compose up -d
  rollback_refusal unclean-pg16 'was not shut down cleanly' --rollback --yes --accept-data-loss
  assert_on 18 18
}

app_running() { docker inspect -f '{{.State.Running}}' "$(docker compose ps -aq app)"; }

# after_swap_shim MAJOR: once .data/pgdata says MAJOR (after the swap), the first
# "compose up -d db" starts the db, then changes one value before the script's check.
after_swap_shim() { # (input by process substitution: docker_shim sets PGUP_ENV here)
  docker_shim < <(
    printf 'want=%s\n' "$1"
    cat <<'EOF'
case " $* " in
*" compose up -d db "*)
  if [ ! -e "$MARK" ] && [ "$("$real" run --rm --network none --mount "type=bind,src=$DATA,dst=/d,readonly" --entrypoint cat postgres:16-alpine /d/pgdata/PG_VERSION)" = "$want" ]; then
    "$real" "$@" || exit $?
    for i in $(seq 1 60); do
      "$real" compose exec -T db sh -c 'pg_isready -q -h 127.0.0.1 -U "$POSTGRES_USER"' </dev/null && break
      sleep 1
    done
    "$real" compose exec -T db sh -c 'exec psql -X -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
      <<<"UPDATE settings SET value = value || 'x' WHERE key = 'pgup_seed_marker';" || exit 98
    : >"$MARK"
    exit 0
  fi ;;
esac
EOF
  )
}

# Stops at and after the swap (exit 3), and the printed ways back from there.
sc_after_swap() {
  fixture_up
  pre_upgrade
  # 1. SIGTERM (Ctrl-C) while the folders are swapped: the swap finishes, the run
  # stops, and the record a rollback needs is already written.
  docker_shim <<'EOF'
case " $* " in
*" --name $P-pgup-swap "*)
  read -r _ _ _ gp _ </proc/$PPID/stat
  kill -TERM "$gp"
  : >"$MARK" ;;
esac
EOF
  pgup term-at-swap --yes
  PGUP_ENV=()
  [ -e "$FX/shim/fired" ] || fail "term-at-swap: the signal was never sent, so this case proves nothing"
  rm -rf "$FX/shim"
  expect_rc 3 "SIGTERM during the swap"
  out_has 'Interrupted at Step 15' "SIGTERM during the swap"
  [ "$(app_running)" = false ] || fail "SIGTERM during the swap: the app is running"
  env_check none
  printed_block "$OUT" 'To go on with 18' | run_printed
  assert_on 18 18 loose
  pre_rollback
  pgup rollback-after-term --rollback --yes --accept-data-loss
  assert_rolled_back --loose folder
  # 2. After the upgrade swap, the data differs when 18 starts: the app stays down,
  # the diff is printed, and the way back to 16 (with the folder of the earlier
  # rollback in the way: First ... Then) is offered first and works.
  pre_upgrade
  after_swap_shim 18
  pgup upgrade-changed --yes
  PGUP_ENV=()
  [ -e "$FX/shim/fired" ] || fail "upgrade-changed: the injected change never ran, so this case proves nothing"
  rm -rf "$FX/shim"
  expect_rc 3 "upgrade with a change after the swap"
  out_has 'STOPPED at Step 17: The data on the running PostgreSQL 18 server differs' "upgrade with a change after the swap"
  out_has 'did NOT pass the check' "upgrade with a change after the swap"
  out_has '^> tbl[|]public[.]settings[|]' "upgrade with a change after the swap (the diff names the table)"
  out_has '^First: [.]data/pgdata-pg18-rolledback' "upgrade with a change after the swap (the delete step)"
  [ "$(app_running)" = false ] || fail "upgrade with a change after the swap: the app was started"
  env_check 18 loose
  # The printed way back with a second rename that fails (a mv in the helper container that
  # refuses the 16 folder): the first rename is put back, so .data/pgdata is still there
  # and the same commands work on the next try.
  dir_facts
  i=${INO[pgdata]}
  printf '#!/bin/sh\n[ "$2" != pgdata-pg16 ] || { echo "mv: injected failure" >&2; exit 1; }\nexec /bin/mv "$@"\n' >"$FX/work/mv"
  chmod 755 "$FX/work/mv"
  docker_shim <<'EOF'
case " $* " in
*"mv -T pgdata-pg16 pgdata"*)
  : >"$MARK"
  shift
  exec "$real" run -v "${DATA%/.data}/work/mv:/usr/local/bin/mv:ro" "$@" ;;
esac
EOF
  PGUP_ENV=()
  PATH=$FX/shim:$PATH paste_printed < <(printed_block "$OUT" 'To go back to the PostgreSQL 16 data [(][.]data/pgdata-pg16[)]' para) >"$SC_DIR/back-fail.out" 2>&1
  sed 's/^/    /' "$SC_DIR/back-fail.out"
  [ -e "$FX/shim/fired" ] || fail "the way back with a failing rename: the rename never ran through the shim"
  rm -rf "$FX/shim"
  grep -q 'Nothing was moved: [.]data/pgdata-pg16 could not be renamed' "$SC_DIR/back-fail.out" || fail "a way back whose second rename failed did not say so"
  dir_facts
  [ "${INO[pgdata]}" = "$i" ] || fail "a way back whose second rename failed left .data/pgdata missing or replaced"
  [ "${INO[pgdata-pg16]}" = "$PRE_INO16" ] || fail "a way back whose second rename failed touched .data/pgdata-pg16"
  [ -z "$(docker compose ps -q --status running)" ] || fail "a way back whose second rename failed started the deployment"
  printed_block "$OUT" 'To go back to the PostgreSQL 16 data [(][.]data/pgdata-pg16[)]' para | run_printed
  assert_on 16 16 loose
  dir_facts
  [ "${INO[pgdata]}" = "$PRE_INO16" ] || fail "the way back did not bring back the 16 folder"
  [ "${VER[pgdata-pg18-rolledback]}" = 18 ] || fail "the way back did not park the 18 data as .data/pgdata-pg18-rolledback"
  # The .env change cannot be written to disk (sync fails): after a power loss the old .env
  # could come back and start 16 on the 18 folder, so the run stops and says so.
  pre_upgrade
  shim_reset
  printf '#!/usr/bin/env bash\ncase "$*" in\n"-- .") : >%q; exit 1 ;;\n"") [ ! -e %q ] || exit 1 ;;\nesac\nexec %q "$@"\n' \
    "$FX/shim/fired" "$FX/shim/fired" "$(command -v sync)" >"$FX/shim/sync"
  chmod 755 "$FX/shim/sync"
  PGUP_ENV=("PATH=$FX/shim:$PATH")
  pgup env-sync --yes
  PGUP_ENV=()
  [ -e "$FX/shim/fired" ] || fail "env-sync: the sync of the .env change never ran through the shim"
  rm -rf "$FX/shim"
  expect_rc 3 "a .env change that cannot be written to disk"
  out_has 'POSTGRES_MAJOR=18 is set in [.]env, but the change could not be written to disk' "a .env change that cannot be written to disk"
  [ "$(app_running)" = false ] || fail "a .env change that cannot be written to disk: the app is running"
  env_check 18 loose
  printed_block "$OUT" 'To go back to the PostgreSQL 16 data instead' para | run_printed
  assert_on 16 16 loose
  dir_facts
  [ "${INO[pgdata]}" = "$PRE_INO16" ] || fail "the way back after the .env stop did not bring back the 16 folder"
  # 3. The helper that renames the folders does both renames and then ends with a status
  # other than 0, as when it is killed before its sync. The run stops before PostgreSQL 18
  # starts, and the printed way on works.
  pre_upgrade
  docker_shim <<'EOF'
case " $* " in
*" --name $P-pgup-swap "*)
  "$real" "$@"
  : >"$MARK"
  exit 137 ;;
esac
EOF
  pgup swap-status --yes
  PGUP_ENV=()
  [ -e "$FX/shim/fired" ] || fail "swap-status: the swap never ran through the shim, so this case proves nothing"
  rm -rf "$FX/shim"
  expect_rc 3 "a swap helper that ends with status 137"
  out_has 'STOPPED at Step 15: The data folders were swapped, but the helper that renamed them ended with status 137' "a swap helper that ends with status 137"
  [ "$(app_running)" = false ] || fail "a swap helper that ends with status 137: the app is running"
  env_check 16 loose
  printed_block "$OUT" 'To go on with 18' | run_printed
  assert_on 18 18 loose
  # 4. As 2, for a rollback: the 16 data differs from the record once it starts.
  rw_sh <<<'rm -rf /d/pgdata-pg18-rolledback'
  pre_rollback
  after_swap_shim 16
  pgup rollback-changed --rollback --yes --accept-data-loss
  PGUP_ENV=()
  [ -e "$FX/shim/fired" ] || fail "rollback-changed: the injected change never ran, so this case proves nothing"
  rm -rf "$FX/shim"
  expect_rc 3 "rollback with a change after the swap"
  out_has 'STOPPED at Rollback step 5: The data on the running PostgreSQL 16 server differs' "rollback with a change after the swap"
  out_has 'did NOT pass the check' "rollback with a change after the swap"
  [ "$(app_running)" = false ] || fail "rollback with a change after the swap: the app was started"
  env_check 16 loose
  printed_block "$OUT" 'To go back to the PostgreSQL 18 data [(][.]data/pgdata-pg18-rolledback[)]' para | run_printed
  assert_on 18 18 loose
  dir_facts
  [ "${INO[pgdata]}" = "$PRE_INO18" ] || fail "the way back did not bring back the 18 folder"
}

half_state() { rw_sh <<<'cd /d; test ! -e pgdata-pg16; mv pgdata pgdata-pg16'; }

sc_half_swap() {
  local i
  fixture_up
  pre_upgrade
  # A real, checked pgdata-18.new: let the swap check fail on a planted pgdata-pg16.
  swap_shim
  pgup make-side-folder --yes
  PGUP_ENV=()
  [ -e "$FX/shim/fired" ] || fail "the swap wrapper never fired"
  expect_rc 2 "the run that leaves .data/pgdata-18.new"
  rw_sh <<<'rmdir /d/pgdata-pg16'
  docker compose stop -t 30
  dir_facts
  [ "${VER[pgdata-18.new]}" = 18 ] || fail "no PostgreSQL 18 folder in .data/pgdata-18.new"
  half_state
  # Started in this state, the deployment makes a new, empty .data/pgdata. The script must
  # not offer to delete the two folders that hold the data, and its commands move the
  # empty one out of the way.
  docker compose up -d db
  # The image first sets the new database up on a socket-only server: TCP answers only
  # once the real one runs, and the folder's files hold still after that.
  for ((i = 0; i < BOOT_TIMEOUT; i++)); do
    if docker compose exec -T db pg_isready -q -h 127.0.0.1 >/dev/null 2>&1; then break; fi
    sleep 1
  done
  live_ident >/dev/null || fail "the empty database did not come up"
  snapshot "$FX/work/e0"
  pgup half-empty --yes
  snapshot "$FX/work/e1"
  expect_rc 1 "run on an empty database beside both kept folders"
  out_has 'Found both [.]data/pgdata-pg16 and [.]data/pgdata-18[.]new' "run on an empty database beside both kept folders"
  out_lacks 'rm -rf /d/pgdata' "run on an empty database beside both kept folders (no delete offered)"
  same_snapshot "$FX/work/e0" "$FX/work/e1" "run on an empty database beside both kept folders"
  printed_block "$OUT" 'Move it out of the way' | run_printed
  dir_facts
  [ "${INO[pgdata]}" = - ] || fail "the printed commands did not move the empty .data/pgdata out of the way"
  [ "${INO[pgdata-pg16]}" = "$PRE_INO16" ] || fail "the printed commands touched .data/pgdata-pg16"
  pgup half-1 --yes
  expect_rc 1 "run on the half-swapped folders"
  out_has 'pgdata-pg16' "run on the half-swapped folders"
  # Pasted line by line while the folder command refuses (a server seems to run on the
  # folder): no later line may start the deployment, which would set up an empty .data/pgdata.
  rw_sh <<<'touch /d/pgdata-pg16/postmaster.pid'
  paste_printed < <(printed_block "$OUT" '^- [.]data/pgdata-pg16 [(]') >"$SC_DIR/refused-paste.out" 2>&1
  sed 's/^/    /' "$SC_DIR/refused-paste.out"
  rw_sh <<<'rm /d/pgdata-pg16/postmaster.pid'
  grep -q 'Not started: [.]data/pgdata holds no database' "$SC_DIR/refused-paste.out" || fail "the start line pasted after a refused folder command did not refuse"
  [ -z "$(docker compose ps -q)" ] || fail "a start line pasted after a refused folder command started the deployment"
  dir_facts
  [ "${INO[pgdata]}" = - ] || fail "a start line pasted after a refused folder command set up a new .data/pgdata"
  [ "${INO[pgdata-pg16]}" = "$PRE_INO16" ] || fail "the refused paste touched .data/pgdata-pg16"
  # The same paste with a folder in the way: the folder command says what is in the way.
  rw_sh <<<'mkdir /d/pgdata'
  paste_printed < <(printed_block "$OUT" '^- [.]data/pgdata-pg16 [(]') >"$SC_DIR/blocked-paste.out" 2>&1
  sed 's/^/    /' "$SC_DIR/blocked-paste.out"
  rw_sh <<<'rmdir /d/pgdata'
  grep -q 'Nothing was moved: [.]data/pgdata is in the way' "$SC_DIR/blocked-paste.out" || fail "a folder command that refused did not say what is in the way"
  [ -z "$(docker compose ps -q)" ] || fail "a paste with a folder in the way started the deployment"
  # The same paste with a database folder of the other version in the way: the .env line
  # refuses, and the start line must not start PostgreSQL 16 on it.
  rw_sh <<<'mkdir /d/pgdata; echo 18 >/d/pgdata/PG_VERSION'
  i=$(docker compose ps -aq db | xargs -r docker inspect -f '{{.State.StartedAt}}')
  paste_printed < <(printed_block "$OUT" '^- [.]data/pgdata-pg16 [(]') >"$SC_DIR/other-major-paste.out" 2>&1
  sed 's/^/    /' "$SC_DIR/other-major-paste.out"
  grep -q '[.]env not changed: [.]data/pgdata is not PostgreSQL 16' "$SC_DIR/other-major-paste.out" || fail "the .env line did not refuse a folder of the other version"
  [ "$(docker compose ps -aq db | xargs -r docker inspect -f '{{.State.StartedAt}}')" = "$i" ] ||
    fail "a start line pasted after a refused .env line started the database"
  rw_sh <<<'rm /d/pgdata/PG_VERSION; rmdir /d/pgdata'
  printed_block "$OUT" '^- [.]data/pgdata-pg16 [(]' | run_printed
  assert_on 16 16 loose
  [ "${INO[pgdata]}" = "$PRE_INO16" ] || fail "the put-back commands did not bring back the original 16 folder"
  docker compose stop -t 30
  half_state
  pgup half-2 --yes
  expect_rc 1 "second run on the half-swapped folders"
  printed_block "$OUT" '^- [.]data/pgdata-18[.]new [(]' | run_printed
  assert_on 18 18 loose
}

### Runner.

# run_scenario NAME: in a subshell; its own trap tears the fixture down.
run_scenario() {
  set -Eeuo pipefail
  SC=${1%%/*}
  [ "$1" = "$SC" ] || SUBCASES=${1#*/}
  SC_DIR=$RUN_DIR/${1//\//_}
  # shellcheck disable=SC2329 # invoked via trap
  scenario_exit() {
    local rc=$?
    set +e
    trap - EXIT
    if [ -n "$FX" ] && [ -d "$FX" ]; then
      (cd "$FX" && docker compose ps -a && docker compose logs --no-color --timestamps --tail 300) >"$SC_DIR/compose.log" 2>&1
      if [ "$rc" != 0 ]; then
        (cd "$FX" && ro_sh <<<'cd /d; ls -la; for d in pgdata*; do echo "$d: $(cat "$d/PG_VERSION" 2>&1)"; done; ls -la backups pg-upgrade') >"$SC_DIR/data-at-failure.txt" 2>&1
        cp "$FX/.env" "$SC_DIR/env-at-failure" 2>/dev/null
      fi
      teardown "$P" "$FX"
    fi
    exit "$rc"
  }
  trap scenario_exit EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  "sc_${SC//-/_}"
}

sweep_stale
failed=()
passed=0
echo "Logs: $RUN_DIR"
for n in "${selected[@]}"; do
  d=$RUN_DIR/${n//\//_}
  mkdir -p "$d"
  echo "START $n (log: $d/harness.log)"
  t0=$SECONDS
  set +e
  (run_scenario "$n") >"$d/harness.log" 2>&1
  rc=$?
  set -e
  t=$((SECONDS - t0))
  if [ "$rc" = 0 ]; then
    echo "PASS $n (${t}s)"
    passed=$((passed + 1))
  else
    reason=$(cat "$d/reason" 2>/dev/null || echo "exit $rc, see $d/harness.log")
    echo "FAIL $n (${t}s): $reason"
    echo "::error::$n: $reason"
    tail -n 40 "$d/harness.log" | sed 's/^/    /'
    failed+=("$n")
  fi
done

echo "$passed passed, ${#failed[@]} failed in ${SECONDS}s. Logs: $RUN_DIR"
[ ${#failed[@]} -eq 0 ]
