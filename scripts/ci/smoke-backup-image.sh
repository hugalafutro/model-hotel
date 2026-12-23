#!/usr/bin/env bash
#
# Prove the pg_dump/pg_restore shipped inside an app image back up and restore
# against both supported server lines: a PostgreSQL 16 server (client 16) and an
# 18 server (client 18). The Go tests run the runner's own client tools, so this
# is the only check of the tools in the image itself.
#
# Starts its own postgres:16-alpine and postgres:18-alpine servers and one app
# container per server on a private network, then through the HTTP API:
#   1. creates a backup on each stack and downloads it with its signature;
#   2. offers the 18-made backup to the 16 stack: must answer 400 with
#      code backup_newer_postgres (pg_restore 16 cannot read archive 1.16);
#   3. restores each backup onto its own stack;
#   4. restarts the 18 stack and restores the 16-made backup onto it.
# A successful restore answers 200 and the app exits 0, which in a deployment
# lets the restart policy bring it back on the restored data. The containers
# here have no restart policy: every restore asserts that exit, and the script
# starts the 18 stack again itself before the cross-version restore.
#
# Needs docker, curl and jq. Everything it starts carries one unique prefix and
# is removed on exit.
#
# Usage: smoke-backup-image.sh <image-ref>
set -euo pipefail

readonly BOOT_TIMEOUT=90
readonly EXIT_TIMEOUT=60
readonly ADMIN_TOKEN=smoke-backup-admin-token-not-a-real-secret-0000
readonly MASTER_KEY=smoke-backup-master-key-not-a-real-secret-0000
readonly PG_PASSWORD=changeme

image=${1:-}
if [ -z "$image" ]; then
  echo "::error::usage: $0 <image-ref>"
  exit 2
fi

prefix="mh-backup-smoke-$$-$RANDOM"
net="$prefix-net"
work=$(mktemp -d)

# shellcheck disable=SC2329 # invoked indirectly via trap
# The app logs are printed only when the run failed.
cleanup() {
  local rc=$? c
  for c in $(docker ps -aq --filter "name=$prefix-"); do
    if [ "$rc" -ne 0 ] && [ "$(docker inspect -f '{{.Config.Image}}' "$c")" = "$image" ]; then
      echo "--- logs of $(docker inspect -f '{{.Name}}' "$c") ---"
      docker logs "$c" 2>&1 | tail -40 || true
    fi
    docker rm -f "$c" >/dev/null 2>&1 || true
  done
  docker network rm "$net" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

# stderr, so a failure inside a $(...) capture is still shown.
fail() {
  echo "::error::$*" >&2
  exit 1
}

# start_db <major>: a server for one stack, named after its major.
start_db() {
  docker run -d --name "$prefix-pg$1" --network "$net" \
    -e POSTGRES_USER=modelhotel -e POSTGRES_PASSWORD="$PG_PASSWORD" -e POSTGRES_DB=modelhotel \
    "postgres:$1-alpine" >/dev/null
}

# wait_db <major>: TCP readiness, not the init-time socket the entrypoint opens.
wait_db() {
  local deadline=$((SECONDS + BOOT_TIMEOUT))
  until docker exec "$prefix-pg$1" pg_isready -h 127.0.0.1 -U modelhotel -d modelhotel >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$deadline" ] || fail "postgres:$1-alpine did not become ready within ${BOOT_TIMEOUT}s"
    sleep 1
  done
}

# start_app <major>: the image under test, pointed at that major's server and
# published on a random loopback port.
start_app() {
  docker run -d --name "$prefix-app$1" --network "$net" -p 127.0.0.1::8080 \
    -e MASTER_KEY="$MASTER_KEY" -e ADMIN_TOKEN="$ADMIN_TOKEN" \
    -e POSTGRES_USER=modelhotel -e POSTGRES_PASSWORD="$PG_PASSWORD" \
    -e POSTGRES_HOST="$prefix-pg$1" -e POSTGRES_DB=modelhotel -e DATA_DIR=/data \
    "$image" >/dev/null
}

# wait_app <major>: prints the base URL once /health answers.
wait_app() {
  local c="$prefix-app$1" deadline=$((SECONDS + BOOT_TIMEOUT)) port
  while [ "$SECONDS" -lt "$deadline" ]; do
    [ "$(docker inspect -f '{{.State.Running}}' "$c")" = "true" ] || fail "$c exited before serving /health"
    port=$(docker port "$c" 8080/tcp | head -1 | sed 's/.*://')
    if [ -n "$port" ] && curl -fsS --max-time 5 "http://127.0.0.1:$port/health" >/dev/null 2>&1; then
      echo "http://127.0.0.1:$port"
      return
    fi
    sleep 2
  done
  fail "$c did not answer /health within ${BOOT_TIMEOUT}s"
}

# backup <major> <base-url>: creates a backup, downloads it and its signature
# to $work/pg<major>.dump and $work/pg<major>.sig, and records its filename in
# $work/pg<major>.name (the signature binds it, so the restore must send it).
backup() {
  local major=$1 base=$2 status name
  status=$(curl -sS -o "$work/create$major.json" -w '%{http_code}' -X POST \
    -H "Authorization: Bearer $ADMIN_TOKEN" "$base/api/backups")
  [ "$status" = 201 ] ||
    fail "backup on the $major stack answered $status: $(cat "$work/create$major.json")"
  name=$(jq -er '.filename' "$work/create$major.json")
  curl -fsS -H "Authorization: Bearer $ADMIN_TOKEN" -o "$work/pg$major.dump" "$base/api/backups/$name"
  curl -fsS -H "Authorization: Bearer $ADMIN_TOKEN" "$base/api/backups/$name/signature" |
    jq -er '.signature' >"$work/pg$major.sig"
  printf '%s' "$name" >"$work/pg$major.name"
  echo "Backed up the $major stack: $name ($(wc -c <"$work/pg$major.dump") bytes)"
}

# restore <dump-major> <base-url> <out-file>: uploads a downloaded backup with
# its filename and signature; prints the HTTP status, the body goes to out-file.
restore() {
  local major=$1 base=$2 out=$3
  curl -sS -o "$out" -w '%{http_code}' -X POST \
    -H "Authorization: Bearer $ADMIN_TOKEN" \
    --form-string "admin_token=$ADMIN_TOKEN" \
    --form-string "signature=$(cat "$work/pg$major.sig")" \
    -F "dump=@$work/pg$major.dump;filename=$(cat "$work/pg$major.name")" \
    "$base/api/backups/restore"
}

# restore_ok <dump-major> <app-major> <base-url>: the restore answers 200 and
# the app then exits 0.
restore_ok() {
  local status code
  status=$(restore "$1" "$3" "$work/restore.out")
  [ "$status" = 200 ] || fail "restoring the $1-made backup onto the $2 stack answered $status: $(cat "$work/restore.out")"
  code=$(timeout "$EXIT_TIMEOUT" docker wait "$prefix-app$2") ||
    fail "the $2 stack did not exit within ${EXIT_TIMEOUT}s after restoring the $1-made backup"
  [ "$code" = 0 ] || fail "the $2 stack exited $code after restoring the $1-made backup"
  echo "Restored the $1-made backup onto the $2 stack; the app exited 0"
}

docker network create "$net" >/dev/null
start_db 16
start_db 18
wait_db 16
wait_db 18
start_app 16
start_app 18
base16=$(wait_app 16)
base18=$(wait_app 18)

backup 16 "$base16"
backup 18 "$base18"

status=$(restore 18 "$base16" "$work/newer.json")
[ "$status" = 400 ] || fail "offering the 18-made backup to the 16 stack answered $status, want 400: $(cat "$work/newer.json")"
code=$(jq -r '.code // empty' "$work/newer.json" 2>/dev/null || true)
[ "$code" = backup_newer_postgres ] || fail "offering the 18-made backup to the 16 stack answered code '$code', want backup_newer_postgres: $(cat "$work/newer.json")"
echo "The 16 stack refused the 18-made backup with backup_newer_postgres"

restore_ok 16 16 "$base16"
restore_ok 18 18 "$base18"

docker start "$prefix-app18" >/dev/null
base18=$(wait_app 18)
restore_ok 16 18 "$base18"

echo "Backup smoke passed for $image"
