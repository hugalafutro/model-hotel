#!/usr/bin/env bash
# shellcheck disable=SC2016
# (SC2016: the single-quoted '$...' strings are run by sh inside a container, on purpose.)
#
# Moves the bundled database of a Model Hotel compose deployment from PostgreSQL 16 to 18,
# and back with --rollback.
#
# Upgrade: dump the idle 16 server, check the dump (read back in full, a SHA-256 checksum,
# a second copy), restore it into a side folder with a one-off 18 server, compare a content
# fingerprint of every table, then swap the folders. The 16 folder is kept as the way back.
# Guards 1 to 7 only read; steps 8 to 18 do the work.
#
# Rollback: put the PostgreSQL 16 data from before the last upgrade back in place, either
# the kept 16 folder or the pre-upgrade dump loaded into a new 16 folder, checked against
# the fingerprint recorded at the upgrade. The 18 data is kept as the way back.
set -Eeuo pipefail
# Before anything else: older bash versions fail later in the run, after the app is down.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 4))); then
	printf '\nREFUSED: this script needs bash 4.4 or later, and this is bash %s. Nothing was changed.\n' "$BASH_VERSION" >&2
	printf '  Run it on a Linux host with a current bash, or follow the manual steps on the wiki page Upgrading PostgreSQL.\n' >&2
	exit 1
fi

IMG16=postgres:16-alpine
IMG18=postgres:18-alpine
MNT=/var/lib/postgresql/data
ENV_RE='^[[:space:]]*(export[[:space:]]+)?POSTGRES_MAJOR[[:space:]]*[=:]'
ROOT=$PWD
DATA=$PWD/.data
START=$(date '+%Y-%m-%d %H:%M %Z')
RECORD_NAME=last-upgrade.txt
# STAGE: preflight, stopped (app stopped, the data in place untouched), swap, swapped (data
# swapped, .env not yet), envset (.env changed), finished. half and unknown are read from disk.
STAGE=preflight
WHERE='guard 1'
MODE=upgrade
YES=0
CHECK=0
FROM_DUMP=0
ACCEPT=0
VER_READ=0
VER=''
CFG_MAJ=''
NEW_CREATED=0
UNVERIFIED=0
DIED=0
CLEAN=0
LAST_LINE=''
PARTIAL=''
DUMP_OK=0
ALTERED=''
TMPENV=''
P=''
DUMP=''
OWNER=''
LOG=''
TEE=''
SIDE=''
ROUTE=''
PARK=''
declare -A HAS=()

usage() {
	cat <<'EOF'
Usage: scripts/pg-upgrade.sh [--yes] [--check]
       scripts/pg-upgrade.sh --rollback [--from-dump] [--yes] [--accept-data-loss] [--check]

Moves the database bundled with this Model Hotel deployment from PostgreSQL 16 to
PostgreSQL 18, or back to 16 with --rollback. Run it from the folder that holds
docker-compose.yml and .env, in a terminal you can keep open (best inside tmux or
screen). It checks everything first, shows what it will do and asks before it stops
the app. Nothing is deleted: the data it replaces is kept in a folder beside it.

  --yes               do not ask before starting (needed when not run on a terminal)
  --check             run the checks only and change nothing
  --rollback          go back to PostgreSQL 16: the database returns to how it was
                      just before the last upgrade, and everything written since then
                      is lost. Asks twice: type yes, then type ROLL BACK.
  --from-dump         with --rollback: rebuild the 16 database from the pre-upgrade
                      backup, even when the 16 folder kept by the upgrade exists
  --accept-data-loss  with --rollback: answer the second question (ROLL BACK) in
                      advance. Without a terminal a rollback needs both --yes and
                      --accept-data-loss.
  --help              show this text

Exit codes:
  0   done (with --check: every check passed)
  1   refused before anything was changed
  2   stopped after the services were stopped, before any folder was renamed:
      the data in place is untouched
  3   stopped at or after the swap of the data folders
  64  bad usage
Every other exit prints the commands that bring the deployment back.
EOF
}
for a in "$@"; do
	case $a in
	-y | --yes) YES=1 ;;
	--check) CHECK=1 ;;
	--rollback) MODE=rollback ;;
	--from-dump) FROM_DUMP=1 ;;
	--accept-data-loss) ACCEPT=1 ;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		usage >&2
		exit 64
		;;
	esac
done
if [[ $MODE == upgrade ]] && ((FROM_DUMP || ACCEPT)); then
	printf '%s\n\n' "--from-dump and --accept-data-loss only go with --rollback." >&2
	usage >&2
	exit 64
fi
# S: the major the data is on now, T: the major it moves to. KEEP: where the current data
# folder goes. NEWDIR: the folder that becomes .data/pgdata (rollback: set at guard 4).
if [[ $MODE == upgrade ]]; then
	S=16 T=18 KEEP=pgdata-pg16 NEWDIR=pgdata-18.new PARK=pgdata-pg18-rolledback
else
	S=18 T=16 KEEP=pgdata-pg18-rolledback NEWDIR=''
fi
PIN=$S

say() { printf '==> [%s] %s\n' "$(date +%H:%M:%S)" "$*"; }
at() {
	WHERE=$1
	say "$1: $2"
}
cmd() { printf '    %s\n' "$@"; }
# para LINE...: a blank line, then the lines.
para() {
	printf '\n'
	printf '%s\n' "$@"
}
# die WHY [WHAT TO DO...]: the exit trap then prints the way back for the stage.
die() {
	local w=STOPPED
	DIED=1
	if [[ $STAGE == preflight ]]; then w=REFUSED; fi
	printf '\n%s at %s: %s\n' "$w" "$WHERE" "$1" >&2
	shift
	if (($#)); then printf '  %s\n' "$@" >&2; fi
	exit 1
}

QROOT=$(printf '%q' "$ROOT")
# DCQ: "docker compose" as the printed commands spell it. Guard 1 adds the compose selection
# found in the shell (COMPOSE_FILE and the like) in front of it.
DCQ='docker compose'
# dcr ARGS...: a printed compose command that first goes to the project folder. The printed
# commands are pasted one by one, also days later and from another folder. A line of its own
# that changes the folder can fail (the folder was renamed since) while the lines after it
# still run, and they would then read the compose project and the .env of whatever folder
# the terminal is in. So every printed command that reads the current folder goes there itself.
dcr() { printf 'cd %s && %s %s' "$QROOT" "$DCQ" "$*"; }
MOUNT_DATA="type=bind,src=$DATA,dst=/d"
QMOUNT="type=bind,src=$QROOT/.data,dst=/d"
RUNQ="docker run --rm --mount $QMOUNT $IMG16"
# Printed recovery commands. Each checks the folders first, so it cannot nest or lose one.
# live_check FOLDER...: sh text that refuses while PostgreSQL runs on a folder (or crashed
# there): the folder then holds a postmaster.pid. The commands are pasted one by one, so a
# stop that failed, or that reached another compose project, must not let a folder move
# under a running server.
live_check() {
	local f how
	for f in "$@"; do
		how='Stop the server that uses it, cleanly, first.'
		if [[ $f == pgdata ]]; then how='Stop the deployment first (the stop line above); after a crash, start it once and stop it again.'; fi
		printf '%s' "if [ -e $f/postmaster.pid ]; then echo \"Nothing was moved: PostgreSQL is running on .data/$f, or crashed there. $how\"; exit 1; fi; "
	done
}
# need COND WHY: a check in a printed folder command. Pasted line by line, a check that fails
# must say so itself: the lines after it only say that they changed nothing.
need() { printf '%s' "$1 || { echo \"Nothing was moved: $2\"; exit 1; }; "; }
free() { need "[ ! -e $1 ] && [ ! -L $1 ]" ".data/$1 is in the way."; }
holds() { need "[ \"\$(cat $1/PG_VERSION 2>/dev/null)\" = $2 ]" ".data/$1 does not hold a PostgreSQL $2 database${3-}."; }
# mv_cmd FOLDER MAJOR: FOLDER becomes .data/pgdata, only if .data/pgdata is missing.
mv_cmd() { printf '%s' "$RUNQ sh -ec 'cd /d; $(free pgdata)$(holds "$1" "$2")$(live_check "$1")mv -T $1 pgdata; sync'"; }
# back_cmd KEEP MAJOR PARK LIVE: KEEP becomes .data/pgdata again; the current one, which must
# be PostgreSQL LIVE, is parked as PARK. The check on LIVE refuses commands kept from an
# earlier round trip: by then .data/pgdata is the other version, and another database.
back_cmd() { printf '%s' "$RUNQ sh -ec 'cd /d; $(holds "$1" "$2")$(free "$3")$(live_check pgdata "$1")if [ -e pgdata ] || [ -L pgdata ]; then $(need '[ ! -L pgdata ]' '.data/pgdata is a link.')$(holds pgdata "$4" ", so these commands are from an earlier run")mv -T pgdata $3; fi; test ! -e pgdata; mv -T $1 pgdata || { [ ! -e $3 ] || mv -T $3 pgdata; echo \"Nothing was moved: .data/$1 could not be renamed (message above).\"; exit 1; }; sync'"; }
LSDIRS="$RUNQ sh -c 'cd /d; for d in pgdata*; do echo \"\$d: \$(cat \"\$d/PG_VERSION\" 2>&1)\"; done'"
# major_cmd MAJOR: set POSTGRES_MAJOR=MAJOR in .env, only when .data/pgdata holds that major.
# The commands are pasted line by line, so a folder command that refused does not stop the
# next line: this one then leaves .env alone, and the deployment comes back as it was.
# The .env part is wrapped in sh -c "...", so it also works when pasted into fish or zsh (the
# text inside holds no $, backslash escape or backtick that those shells would change). It
# goes to the project folder itself, as dcr does: the .env it changes is the one there.
major_cmd() { printf '%s' "cd $QROOT && $RUNQ sh -c 'test \"\$(cat /d/pgdata/PG_VERSION)\" = $1 || { echo \".env not changed: .data/pgdata is not PostgreSQL $1\"; exit 1; }' && sh -c \"if grep -Eq '$ENV_RE' .env; then sed -i -E 's/$ENV_RE.*/POSTGRES_MAJOR=$1/' .env; else printf '\\nPOSTGRES_MAJOR=$1\\n' >> .env; fi\""; }
# up_cmd MAJOR: set POSTGRES_MAJOR=MAJOR in .env (as major_cmd does) and start the deployment,
# in one line: pasted line by line, a start must not follow a .env change that failed, or the
# other PostgreSQL version would be started on the folder. Only when .data/pgdata holds a database. After a folder command
# that refused with .data/pgdata missing, a bare "up -d" would let the image set up a new, empty
# database there.
up_cmd() { printf '%s' "cd $QROOT && $RUNQ sh -c 'test -s /d/pgdata/PG_VERSION || { echo \"Not started: .data/pgdata holds no database\"; exit 1; }' && $(major_cmd "$1") && $DCQ up -d"; }

# fsin NAME USER SCRIPT [ARGS...]: sh in a one-off container named <project>-pgup-NAME, with
# ./.data at /d and this script's stdin attached. Needed because ./.data/pgdata belongs to
# uid 70 and ./.data/backups to uid 1000. fs is the same with no input. LIMIT is empty until
# the run ends: on_exit puts a time limit in front of every Docker call it makes.
LIMIT=() CLOSING=''
fsin() {
	"${LIMIT[@]}" docker run --rm -i --name "$P-pgup-$1" --network none --user "$2" --entrypoint sh \
		--mount "$MOUNT_DATA" "$IMG16" -ec "$3" sh "${@:4}"
}
fs() { fsin "$@" </dev/null; }

# Until the .env change every compose call runs with POSTGRES_MAJOR pinned to the major
# the data is on, whatever .env says.
dc() {
	if [[ -n $PIN ]]; then
		POSTGRES_MAJOR=$PIN docker compose "$@"
	else
		docker compose "$@"
	fi
}

# pg_in TARGET CMD...: TARGET is "db" (the compose service) or a container name.
pg_in() {
	local t=$1
	shift
	if [[ $t == db ]]; then
		dc exec -T db "$@"
	else
		docker exec -i "$t" "$@"
	fi
}
# psql_in TARGET: runs the SQL on stdin as the container's own POSTGRES_USER.
psql_in() { pg_in "$1" sh -c 'exec psql -X -q -A -t -w -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"'; }

# Ready over TCP, which the image's init-time server never listens on.
wait_ready() { # fails fast when a side container stops running
	local i
	for ((i = 0; i < 150; i++)); do
		if pg_in "$1" sh -c 'pg_isready -q -h 127.0.0.1 -U "$POSTGRES_USER"' </dev/null >/dev/null 2>&1; then return 0; fi
		if [[ $1 != db && $(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null) != true ]]; then return 1; fi
		sleep 2
	done
	return 1
}
wait_health() {
	local i
	for ((i = 0; i < 150; i++)); do
		if dc exec -T app wget -q --tries=1 --spider "http://127.0.0.1:$PORT/health" </dev/null >/dev/null 2>&1; then return 0; fi
		sleep 2
	done
	return 1
}
free_kb() {
	local a=''
	{
		read -r _
		read -r _ _ _ a _
	} < <(df -Pk -- "$DATA") || true
	[[ $a =~ ^[0-9]+$ ]] || return 1
	printf '%s\n' "$a"
}
# ago EPOCH: "2 days and 3 hours", or "less than an hour"
ago() {
	local s d h
	s=$(($(date +%s) - $1))
	if ((s < 0)); then s=0; fi
	d=$((s / 86400))
	h=$((s % 86400 / 3600))
	if ((d == 0 && h == 0)); then
		printf 'less than an hour'
		return 0
	fi
	printf '%s day%s and %s hour%s' "$d" "$([[ $d == 1 ]] || echo s)" "$h" "$([[ $h == 1 ]] || echo s)"
}

# Reading `docker compose config --format json` without jq. Compose prints it indented
# by two spaces per level, one key per line. These helpers only take exact lines at an
# exact depth; anything else reads as "not found", which refuses.
# section TEXT HEADER INDENT: the lines inside the block opened by the line HEADER.
section() {
	local line in=0
	while IFS= read -r line; do
		if ((in)); then
			if [[ $line == "$3}"* || $line == "$3]"* ]]; then return 0; fi
			printf '%s\n' "$line"
		elif [[ $line == "$2" ]]; then
			in=1
		fi
	done <<<"$1"
	return 1
}
# value_of TEXT PREFIX: the raw JSON value (quotes kept) on the first line starting with PREFIX.
value_of() {
	local line
	while IFS= read -r line; do
		if [[ $line == "$2"* ]]; then
			line=${line#"$2"}
			printf '%s\n' "${line%,}"
			return 0
		fi
	done <<<"$1"
	return 1
}
service() {
	local s
	s=$(section "$1" '  "services": {' '  ')
	section "$s" "    \"$2\": {" '    '
}
envblock() { section "$1" '      "environment": {' '      ' || true; }
envval() { value_of "$1" "        \"$2\": " || true; }
image_of() { value_of "$1" '      "image": ' || true; }
# mount_of SERVICEBLOCK: "TYPE SOURCE" (raw JSON) of the mount at $MNT.
mount_of() {
	local vols line t='' s='' d='' found=''
	vols=$(section "$1" '      "volumes": [' '      ') || return 1
	while IFS= read -r line; do
		case $line in
		'          "type": '*) t=${line#*: } t=${t%,} ;;
		'          "source": '*) s=${line#*: } s=${s%,} ;;
		'          "target": '*) d=${line#*: } d=${d%,} ;;
		'        }'*)
			if [[ $d == "\"$MNT\"" ]]; then found="$t $s"; fi
			t='' s='' d=''
			;;
		esac
	done <<<"$vols"
	[[ -n $found ]] || return 1
	printf '%s\n' "$found"
}

# nested_mounts SERVICEBLOCK: the targets (raw JSON) of the mounts inside $MNT: volumes of
# any type, and tmpfs entries.
nested_mounts() {
	local line d
	while IFS= read -r line; do
		if [[ $line == '          "target": "'"$MNT"/* ]]; then
			d=${line#*: }
			printf '%s\n' "${d%,}"
		fi
	done < <(section "$1" '      "volumes": [' '      ')
	while IFS= read -r line; do
		if [[ $line == '        "'"$MNT"/* ]]; then
			d=${line#        }
			printf '%s\n' "${d%,}"
		fi
	done < <(section "$1" '      "tmpfs": [' '      ')
}

# new_env MAJOR: write .env with POSTGRES_MAJOR=MAJOR (line replaced, or added) to a temp
# file beside it, and succeed only if compose then reads exactly the configuration it reads
# with POSTGRES_MAJOR=MAJOR forced, so nothing but that line changed.
new_env() {
	local line seen=0 j want=J$1
	TMPENV=$(mktemp "$ROOT/.env.pg-upgrade.XXXXXX") || return 1
	chmod --reference=.env -- "$TMPENV" || return 1
	while IFS= read -r line || [[ -n $line ]]; do
		if [[ ! $line =~ $ENV_RE ]]; then
			printf '%s\n' "$line"
		elif ((!seen)); then
			printf 'POSTGRES_MAJOR=%s\n' "$1"
			seen=1
		fi
	done <.env >"$TMPENV" || return 1
	if ((!seen)); then printf 'POSTGRES_MAJOR=%s\n' "$1" >>"$TMPENV" || return 1; fi
	# Callers use new_env ... || die, which turns errexit off in here, so check the result
	# itself: every other line copied as it was (a full disk can cut the copy short, and
	# compose does not read comments), and exactly one POSTGRES_MAJOR line.
	cmp -s <(grep -vE -- "$ENV_RE" "$TMPENV" || true) <(grep -vE -- "$ENV_RE" .env || true) || return 1
	[[ $(grep -cE -- "$ENV_RE" "$TMPENV" || true) == 1 ]] || return 1
	grep -qx "POSTGRES_MAJOR=$1" "$TMPENV" || return 1
	j=$(docker compose --env-file "$TMPENV" config --format json) || return 1
	[[ $j == "${!want}" ]]
}

# read_facts: what is in .data, through one container: VER (PG_VERSION of pgdata, "link",
# or empty), OTHERDEV, WALLINK (pgdata/pg_wal is a symbolic link: the write-ahead log is
# kept elsewhere), TBLSPC (pgdata/pg_tblspc holds a link: a tablespace keeps tables
# elsewhere) and HAS[folder]=PG_VERSION (or "link"/"none") of the side folders.
read_facts() {
	local facts l n v
	facts=$(fs check 0:0 'cd /d
		if [ -L pgdata ]; then echo ver=link; elif [ -f pgdata/PG_VERSION ]; then echo "ver=$(cat pgdata/PG_VERSION)"; fi
		if [ -d pgdata ] && [ "$(stat -c %d .)" != "$(stat -c %d pgdata)" ]; then echo otherdev; fi
		if [ -L pgdata/pg_wal ]; then echo wallink; fi
		if [ -n "$(ls -A pgdata/pg_tblspc 2>/dev/null)" ]; then echo tblspc; fi
		for n in pgdata-pg16 pgdata-18.new pgdata-16.new pgdata-pg18-rolledback pgdata-pg16-from-dump; do
			if [ -L "$n" ]; then echo "has $n link"
			elif [ -e "$n" ]; then echo "has $n $(cat "$n/PG_VERSION" 2>/dev/null || echo none)"; fi
		done') || return 1
	VER='' OTHERDEV=0 WALLINK=0 TBLSPC=0 HAS=()
	while IFS= read -r l; do
		case $l in
		ver=*) VER=${l#ver=} ;;
		otherdev) OTHERDEV=1 ;;
		wallink) WALLINK=1 ;;
		tblspc) TBLSPC=1 ;;
		has\ *)
			read -r _ n v <<<"$l"
			HAS[$n]=$v
			;;
		esac
	done <<<"$facts"
}
describe() {
	case $1 in
	pgdata-pg16) printf 'the PostgreSQL 16 data as it was just before the upgrade' ;;
	pgdata-16.new) printf 'PostgreSQL 16 data rebuilt by a rollback from the pre-upgrade backup' ;;
	pgdata-18.new) printf 'the checked PostgreSQL 18 data made by the upgrade' ;;
	pgdata-pg18-rolledback) printf 'the PostgreSQL 18 data as it was just before the rollback' ;;
	pgdata-pg16-from-dump) printf 'PostgreSQL 16 data rebuilt by a rollback, parked when that rollback was undone' ;;
	esac
}
# folder_menu FOLDER...: .data/pgdata is missing; one way forward per folder given that
# holds a database (from HAS). Nothing is lost whichever is chosen.
folder_menu() {
	local n v
	printf '%s\n' "Nothing is lost. Choose the data to run on and run only its commands:"
	for n in "$@"; do
		v=${HAS[$n]-}
		if [[ $v != 16 && $v != 18 ]]; then continue; fi
		printf '\n%s\n' "- .data/$n ($(describe "$n")):"
		cmd "$(mv_cmd "$n" "$v")" "$(up_cmd "$v")"
	done
}
# pair_menu: the same for the two folders of this run, written before the swap.
pair_menu() {
	printf '%s\n' "If .data/pgdata is missing, the swap was cut off half way. Nothing is lost. Either go" \
		"back to the PostgreSQL $S data (.data/$KEEP, $(describe "$KEEP")):"
	cmd "$(mv_cmd "$KEEP" "$S")" "$(up_cmd "$S")"
	printf '%s\n' "or go forward with the PostgreSQL $T data (.data/$NEWDIR, $(describe "$NEWDIR")):"
	cmd "$(mv_cmd "$NEWDIR" "$T")" "$(up_cmd "$T")"
}

# back_cmds: after the swap, the exact commands back to the data this run replaced.
back_cmds() {
	if [[ $MODE == upgrade ]]; then
		printf '%s\n' "If this instance is a Front Desk fleet primary, first pause auto-sync or move the" \
			"primary role to another member, or auto-sync pushes its older config to the fleet."
	fi
	# A folder from an earlier round trip in the way: the guarded mv would refuse.
	if [[ -n ${HAS[$PARK]+x} && $PARK != "$NEWDIR" ]]; then
		printf '%s\n' "First: .data/$PARK ($(describe "$PARK")) is in the way of these" \
			"commands. Only if you are sure you no longer need it, delete it:"
		cmd "$RUNQ rm -rf /d/$PARK"
		printf '%s\n' "Then:"
	fi
	cmd "$(dcr stop -t 300 app db)" "$(back_cmd "$KEEP" "$S" "$PARK" "$T")" "$(up_cmd "$S")"
	if [[ $MODE == upgrade ]]; then
		printf '%s\n' "Lost by going back: everything written on 18 since the upgrade (request logs, usage" \
			"and spend, audit rows, app logs, passkeys enrolled, config changes on a standalone" \
			"instance). Backups taken on 18 cannot be restored on 16; the pre-upgrade dump can."
	else
		printf '%s\n' "This brings back the PostgreSQL 18 data exactly as it was before the rollback. The" \
			"PostgreSQL 16 data in use now is parked in .data/$PARK, not deleted."
	fi
}
upgrade_text() {
	local altered=''
	if [[ -n $ALTERED ]]; then altered=$'\n'"Set with ALTER SYSTEM on the 16 server, so set them again if you still need them: $ALTERED"; fi
	cat <<EOF
Model Hotel: PostgreSQL upgrade from 16 to 18, started $START
Pre-upgrade dump: $DATA/backups/$DUMP
Second copy of it: $DATA/pg-upgrade/$DUMP
Its SHA-256 checksum: $DATA/pg-upgrade/$DUMP.sha256
Kept until you delete them by hand: $DATA/pgdata-pg16 (the 16 data) and both copies of the dump.
Do not run an app image of version 0.9.134 or older on this database from now on: it cannot
back up PostgreSQL 18, and its backups would fail with only a log line.
Settings changed inside PostgreSQL itself (ALTER SYSTEM, ALTER DATABASE ... SET, ALTER ROLE
... SET, or edits of postgresql.conf or pg_hba.conf in the data folder) are not carried
over: the 18 database starts with its defaults. The old files are in $DATA/pgdata-pg16.$altered

To go back to PostgreSQL 16, run:
    cd $QROOT && scripts/pg-upgrade.sh --rollback
It says what would be lost, asks twice, checks the data, and keeps the 18 data so the
rollback itself can be undone. The same by hand, without those checks:
EOF
	back_cmds
	printf '\n'
	pair_menu
}
rollback_text() {
	cat <<EOF
Model Hotel: rollback from PostgreSQL 18 to 16, started $START
The database goes back to how it was at $REC_WHEN, just before the upgrade.
The PostgreSQL 16 data comes from: $SRC_TEXT
Kept until you delete it by hand: $DATA/pgdata-pg18-rolledback ($(describe pgdata-pg18-rolledback)).
EOF
	if [[ $ROUTE == dump && -n ${HAS[pgdata-pg16]+x} ]]; then
		printf '%s\n' "Left as it was: $DATA/pgdata-pg16 (the 16 folder kept by the upgrade; this rollback did not use it)."
	fi
	printf '\n%s\n' "To undo this rollback and run on that PostgreSQL 18 data again:"
	back_cmds
	printf '\n'
	pair_menu
}

# The way back for the stage the run stopped at.
way_back() {
	case $STAGE in
	preflight)
		printf '\nNothing was changed.\n'
		# Only when the configured version is known: refusals before it is read say nothing here.
		if [[ -n $CFG_MAJ && $CFG_MAJ != "$S" ]] && ((VER_READ)) && [[ $VER == "$S" ]]; then
			printf '%s\n' "Your configuration selects another PostgreSQL version, but the data is $S, so the" \
				"database cannot start that way. To run on $S:"
			cmd "$(up_cmd "$S")"
		elif [[ -n $CFG_MAJ && $CFG_MAJ != "$S" ]] && ((!VER_READ)); then
			printf '%s\n' "Your configuration selects a PostgreSQL version other than $S. If the database" \
				"does not start, see which version the data is:"
			cmd "$RUNQ cat /d/pgdata/PG_VERSION"
			printf '%s\n' "Only if that prints $S, run on $S:"
			cmd "$(up_cmd "$S")"
		fi
		;;
	stopped)
		printf '\n%s\n' "Your PostgreSQL $S data in .data/pgdata was not changed. To bring the deployment back:"
		if [[ $CFG_MAJ != "$S" ]]; then cmd "$(major_cmd "$S")"; fi
		cmd "$(dcr up -d)"
		if ((NEW_CREATED)); then
			printf '%s\n' "Before you run this script again, delete the unfinished folder .data/$NEWDIR" \
				"(nothing in it is needed; it was kept so you can look inside):"
			cmd "$RUNQ rm -rf /d/$NEWDIR"
		fi
		if [[ $MODE == upgrade ]] && ((DUMP_OK)); then
			printf 'A checked dump of the 16 database: .data/backups/%s\n' "$DUMP"
		fi
		;;
	swapped | envset)
		if ((UNVERIFIED)); then
			para "The run stopped after the data folders were swapped, because the PostgreSQL $T data" \
				"now in .data/pgdata did NOT pass the check: it differs from the data it was checked" \
				"against (the lines above show which tables). Nothing was deleted, and the app was" \
				"not started. Do not start it on this data before you know why." "" \
				"To go back to the PostgreSQL $S data (.data/$KEEP):"
			back_cmds
			para "Only if you decide to keep the PostgreSQL $T data in .data/pgdata anyway:"
			if [[ $STAGE == swapped ]]; then cmd "$(major_cmd "$T")"; fi
			cmd "$(dcr up -d)"
		else
			para "The run stopped after the data folders were swapped. Nothing was deleted: the" \
				"PostgreSQL $T data is in .data/pgdata, the $S data in .data/$KEEP. To go on with $T:"
			if [[ $STAGE == swapped ]]; then cmd "$(major_cmd "$T")"; fi
			cmd "$(dcr up -d)"
			printf '%s\n' "If it does not come up, see why: $DCQ logs db app" "" \
				"To go back to the PostgreSQL $S data instead:"
			back_cmds
		fi
		;;
	half)
		printf '\n%s\n' "The swap stopped half way: .data/pgdata is missing."
		if read_facts; then
			folder_menu "$KEEP" "$NEWDIR"
		else
			printf '%s\n' "The folders could not be read. See which exist:"
			cmd "$LSDIRS"
		fi
		;;
	finished)
		para "The change was completed and checked before this. The deployment runs on PostgreSQL $T." \
			"What was kept and the commands to go back: .data/pg-upgrade/ROLLBACK.txt" \
			"(UNDO-ROLLBACK.txt after a rollback)."
		;;
	*)
		para "The run stopped while the data folders were being swapped, and the script could not" \
			"read their state. Nothing was deleted. Do not start the deployment yet." \
			"If 'docker ps -a' lists $P-pgup-swap, wait until it is gone. Then see which folders exist:"
		cmd "$LSDIRS"
		printf '%s\n' "Then follow .data/pg-upgrade/ROLLBACK.txt (or UNDO-ROLLBACK.txt after a rollback):" \
			".data/pgdata must be one folder that says 16 or 18, with that number as POSTGRES_MAJOR in .env."
		;;
	esac
}

# closing TEXT: to the terminal now, and kept for the log.
closing() {
	CLOSING+=$1
	printf '%s' "$1" >&2
}
on_exit() {
	local rc=$? code=0
	set +eu
	trap '' INT TERM HUP PIPE
	# Once the log is open, the output goes to the terminal through tee, which writes the log
	# too. A stalled disk (often what stopped the run) blocks tee, and with it everything
	# printed after: the way back. So this handler writes to the terminal itself, after a short
	# wait for tee to print what the run already wrote, and copies its text to the log last.
	if [[ -n $TEE ]]; then
		exec >&7 2>&7
		timeout -k 1 5 tail --pid="$TEE" -s 0.1 -f /dev/null 2>/dev/null
	fi
	if ((rc == 129 || rc == 130 || rc == 143)); then
		closing "$(printf '\nInterrupted at %s.' "$WHERE")"$'\n'
	elif ((rc != 0 && !DIED)); then
		closing "$(printf '\nSTOPPED at %s: a command failed unexpectedly (status %s, line %s of the script). The messages above say why.' "$WHERE" "$rc" "$LAST_LINE")"$'\n'
	fi
	# From here on every Docker call has a time limit. Ctrl-C is off in this handler, and a
	# Docker daemon that hangs (a stalled disk is often what stopped the run) would otherwise
	# keep the way back, printed last, from ever appearing.
	LIMIT=(timeout -k 10 90)
	if [[ -n $TMPENV ]]; then rm -f -- "$TMPENV"; fi
	if ((CLEAN)); then # only names guard 1 showed free, and never $P-pgup-swap
		"${LIMIT[@]}" docker rm -f -v "$P-pgup-check" "$P-pgup-appcheck" "$P-pgup-files" "$P-pgup-dump" "$P-pgup-verify" >/dev/null 2>&1
		if ((NEW_CREATED)) && [[ -n $SIDE ]]; then # this run made the side folder, so the side server is its own
			"${LIMIT[@]}" docker stop -t 60 "$SIDE" >/dev/null 2>&1 # a clean stop keeps the side folder readable
			"${LIMIT[@]}" docker rm -f -v "$SIDE" >/dev/null 2>&1
		fi
		if [[ -n $PARTIAL ]] && ! fs files 1000:1000 'rm -f "/d/backups/$1"' "$PARTIAL" >/dev/null 2>&1; then
			closing "Could not delete the unfinished dump .data/backups/$PARTIAL; delete it by hand."$'\n'
		fi
	fi
	if ((rc != 0)); then
		case $STAGE in preflight) code=1 ;; stopped) code=2 ;; finished) code=0 ;; *) code=3 ;; esac
		closing "$(way_back 2>&1)"$'\n'
	fi
	if [[ -n $LOG ]]; then closing $'\n'"The log of this run: $LOG"$'\n'; fi
	if [[ -n $TEE ]]; then
		"${LIMIT[@]}" tail --pid="$TEE" -s 0.1 -f /dev/null 2>/dev/null
		"${LIMIT[@]}" sh -c 'cat >>"$1"' sh "$LOG" <<<"${CLOSING%$'\n'}" 2>/dev/null
	fi
	exit "$code"
}
on_sig() {
	trap 'exit 130' INT
	trap 'exit 143' TERM
	trap 'exit 129' HUP
}
trap on_exit EXIT
trap 'LAST_LINE=$LINENO' ERR
on_sig

# The content fingerprint of the database, compared byte for byte: for every table its
# exact row count and two sums over slices of md5(row as text), which do not depend on
# row order and stream through the table. The session settings that change how values
# print are pinned, so PostgreSQL 16 and 18 print the same text. Then every sequence's
# position, and every schema_migrations row without applied_at (as a plain marker).
FP_SQL=$(
	cat <<'EOF'
SET TimeZone = 'UTC';
SET DateStyle = 'ISO, YMD';
SET IntervalStyle = 'postgres';
SET bytea_output = 'hex';
SET extra_float_digits = 1;
SELECT format('SELECT %L, count(*), coalesce(sum((''x'' || substr(h, 1, 15))::bit(60)::bigint), 0), coalesce(sum((''x'' || substr(h, 17, 15))::bit(60)::bigint), 0) FROM (SELECT md5(t::text) AS h FROM %I.%I t) s',
	'tbl|' || n.nspname || '.' || c.relname, n.nspname, c.relname)
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'r' AND n.nspname <> 'information_schema' AND n.nspname !~ '^pg_'
ORDER BY n.nspname COLLATE "C", c.relname COLLATE "C"
\gexec
SELECT format('SELECT %L, last_value, is_called FROM %I.%I', 'seq|' || n.nspname || '.' || c.relname, n.nspname, c.relname)
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'S' AND n.nspname <> 'information_schema' AND n.nspname !~ '^pg_'
ORDER BY n.nspname COLLATE "C", c.relname COLLATE "C"
\gexec
SELECT 'mig', (to_jsonb(m) - 'applied_at')::text FROM schema_migrations m ORDER BY id;
EOF
)
# nrows N: "1 row" or "N rows".
nrows() {
	if [[ $1 == 1 ]]; then printf '1 row'; else printf '%s rows' "$1"; fi
}
# rows_diff THEN NOW: per table, how the row count (and content) changed between two fingerprints.
rows_diff() {
	local k name n h1 h2 label was any=0
	local -A then_n=() then_h=() seen=()
	while IFS='|' read -r k name n h1 h2; do
		if [[ $k != tbl ]]; then continue; fi
		then_n[$name]=$n
		then_h[$name]=$h1/$h2
	done <<<"$1"
	while IFS='|' read -r k name n h1 h2; do
		if [[ $k != tbl ]]; then continue; fi
		seen[$name]=1
		label=${name#public.}
		was=${then_n[$name]-}
		if [[ -z $was ]]; then
			printf '    %s: a new table with %s\n' "$label" "$(nrows "$n")"
		elif [[ $n != "$was" ]]; then
			if ((n > was)); then
				printf '    %s: %s then, %s now (%s added, all lost)\n' "$label" "$(nrows "$was")" "$n" "$((n - was))"
			else
				printf '    %s: %s then, %s now (%s removed since, they come back)\n' "$label" "$(nrows "$was")" "$n" "$((was - n))"
			fi
		elif [[ $h1/$h2 != "${then_h[$name]}" ]]; then
			printf '    %s: %s then and now, but some were changed (the changes are lost)\n' "$label" "$(nrows "$n")"
		else
			continue
		fi
		any=1
	done <<<"$2"
	for name in "${!then_n[@]}"; do
		if [[ -z ${seen[$name]-} ]]; then
			printf '    %s: a table that no longer exists (%s then)\n' "${name#public.}" "$(nrows "${then_n[$name]}")"
			any=1
		fi
	done
	if ((!any)); then printf '    no table has changed since then.\n'; fi
}

# check_copies NAME SHA [both]: both copies of the dump against the checksum file, which must
# hold SHA. Sets GOOD to the container path of a copy that matches (/backups/.. or /pgup/..).
# Fails when neither matches. With "both" (the upgrade, which made the copies minutes ago)
# one bad copy fails too; a rollback, maybe months later, goes on with the good one.
check_copies() {
	local out l want='' okb=0 okc=0
	out=$(fs verify 0:0 'want=$(cut -d " " -f 1 "/d/pg-upgrade/$1.sha256" 2>/dev/null || true)
		echo "want=$want"
		for f in "/d/backups/$1" "/d/pg-upgrade/$1"; do
			if [ -f "$f" ] && [ ! -L "$f" ] && [ "$(sha256sum <"$f" | cut -d " " -f 1)" = "$want" ]; then echo "ok $f"; else echo "bad $f"; fi
		done' "$1") || return 1
	while IFS= read -r l; do
		case $l in
		want=*) want=${l#want=} ;;
		"ok /d/backups/$1") okb=1 ;;
		"ok /d/pg-upgrade/$1") okc=1 ;;
		esac
	done <<<"$out"
	if [[ $want != "$2" ]]; then
		printf '%s\n' "The checksum file .data/pg-upgrade/$1.sha256 is missing or does not hold the checksum recorded for this dump." >&2
		return 1
	fi
	if ((okb && okc)); then
		say "Both copies of the dump match their SHA-256 checksum."
		GOOD=/backups/$1
	elif ((okb || okc)) && [[ ${3-} == both ]]; then
		if ((okb)); then l=.data/pg-upgrade/$1; else l=.data/backups/$1; fi
		printf '%s\n' "The copy of the dump in $l does not match the checksum taken minutes ago (damaged or changed). The upgrade goes on only with both copies intact." >&2
		return 1
	elif ((okb)); then
		say "WARNING: the second copy .data/pg-upgrade/$1 does not match its checksum (damaged or changed). Using the first copy, .data/backups/$1, which matches."
		GOOD=/backups/$1
	elif ((okc)); then
		say "WARNING: the dump .data/backups/$1 does not match its checksum (damaged, changed or deleted). Using the second copy, .data/pg-upgrade/$1, which matches."
		GOOD=/pgup/$1
	else
		printf '%s\n' "Neither copy of the dump (.data/backups/$1 and .data/pg-upgrade/$1) matches its checksum." >&2
		return 1
	fi
}

# read_db_env CID: the POSTGRES_*, LANG and LC_* variables the db container runs with, for the
# side server. NUL-separated, so a value with a line break is copied whole; values never
# reach a command line.
read_db_env() {
	local l k envl=()
	mapfile -d '' -t envl < <(docker inspect -f '{{range .Config.Env}}{{.}}{{"\x00"}}{{end}}' "$1")
	PGENV=() PGARGS=()
	for l in "${envl[@]}"; do
		if [[ ! $l =~ ^(POSTGRES_[A-Za-z0-9_]+|LANG|LC_[A-Z]+)= ]]; then continue; fi
		PGENV+=("$l")
		PGARGS+=(-e "${BASH_REMATCH[1]}")
	done
	for k in POSTGRES_USER POSTGRES_PASSWORD POSTGRES_DB; do
		[[ " ${PGARGS[*]} " == *" $k "* ]] || die "The db container has no $k." "Set it in .env as in .env.example, then run this script again."
	done
}

# mk_backups: .data/backups as the app makes it. The side server mounts it, and a rollback
# may find it gone while the second copy of the dump is still good.
mk_backups() { fs files 0:0 'if [ ! -d /d/backups ]; then mkdir /d/backups; chown 1000:1000 /d/backups; chmod 750 /d/backups; fi'; }
# side_start IMAGE: a one-off server named $SIDE on .data/$NEWDIR, no network, with both
# dump folders read-only at /backups and /pgup.
side_start() {
	( # the values are exported in this subshell only, so none reaches a command line
		for kv in "${PGENV[@]}"; do export "${kv?}"; done
		docker run -d --name "$SIDE" --network none "${PGARGS[@]}" -e PGDATA="$MNT" \
			--mount "type=bind,src=$DATA/$NEWDIR,dst=$MNT" \
			--mount "type=bind,src=$DATA/backups,dst=/backups,readonly" \
			--mount "type=bind,src=$DATA/pg-upgrade,dst=/pgup,readonly" "$1" >/dev/null
	) || die "Could not start the one-off PostgreSQL $T server (message above)."
	if ! wait_ready "$SIDE"; then
		docker logs --tail 30 "$SIDE" || true
		die "The new PostgreSQL $T server did not become ready within 5 minutes (its log is above)."
	fi
}
# side_restore: load the checked dump at $GOOD into the side server with its own tools.
side_restore() {
	docker exec "$SIDE" sh -c 'exec pg_restore -U "$POSTGRES_USER" -d "$POSTGRES_DB" --clean --if-exists --single-transaction --no-password "$1"' sh "$GOOD" </dev/null ||
		die "The restore into PostgreSQL $T failed (message above)."
	psql_in "$SIDE" <<<'ANALYZE;' >/dev/null || die "ANALYZE on the new database failed."
}
side_stop() {
	docker stop -t 300 "$SIDE" >/dev/null
	[[ $(docker inspect -f '{{.State.ExitCode}}' "$SIDE") == 0 ]] || die "The new PostgreSQL $T server did not shut down cleanly."
	docker rm -v "$SIDE" >/dev/null
}
# controldata FOLDER [IMAGE]: SYSID, CSTATE, CKPT (the latest checkpoint, which moves on
# every start and stop of a server on the folder) and NEXTXID (the next free transaction ID
# as of that checkpoint, epoch included) of a cluster, read with the tools of IMAGE (default
# the 16 image; an 18 folder needs the 18 image).
controldata() {
	local out l
	out=$(docker run --rm -i --name "$P-pgup-check" --network none --user 0:0 --entrypoint sh \
		--mount "$MOUNT_DATA" "${2:-$IMG16}" -ec 'pg_controldata -D "/d/$1"' sh "$1" </dev/null) || return 1
	SYSID='' CSTATE='' CKPT='' NEXTXID=''
	while IFS= read -r l; do
		case $l in
		'Database system identifier:'*) SYSID=${l##* } ;;
		'Latest checkpoint location:'*) CKPT=${l##* } ;;
		"Latest checkpoint's NextXID:"*)
			if [[ ${l##* } =~ ^([0-9]+):([0-9]+)$ ]]; then NEXTXID=$(((BASH_REMATCH[1] << 32) + BASH_REMATCH[2])); fi
			;;
		'Database cluster state:'*) CSTATE=${l#*:} CSTATE=${CSTATE#"${CSTATE%%[! ]*}"} ;;
		esac
	done <<<"$out"
	[[ $SYSID =~ ^[0-9]+$ ]]
}

# Every rename is "mv -T": a destination that appeared after its check (another terminal) is
# then refused, or replaced when it is an empty folder; plain mv would move the cluster into it.
# The swap: $1 major of .data/pgdata, $2 folder that becomes pgdata, $3 its major, $4 where
# pgdata goes. Exit 10 or 11: nothing renamed. 12: unclear, read from the folders.
SWAP_SH='cd /d
if ! { [ "$(cat pgdata/PG_VERSION)" = "$1" ] && [ "$(cat "$2/PG_VERSION")" = "$3" ] &&
	[ ! -L pgdata ] && [ ! -L "$2" ] && [ ! -e "$4" ] && [ ! -L "$4" ] &&
	[ ! -e pgdata/postmaster.pid ] && [ ! -e "$2/postmaster.pid" ]; }; then exit 10; fi
mv -T pgdata "$4" || exit 11
if [ -e pgdata ] || [ -L pgdata ]; then exit 12; fi
if ! mv -T "$2" pgdata; then
	if [ ! -e pgdata ] && [ ! -L pgdata ] && mv -T "$4" pgdata; then exit 11; fi
	exit 12
fi
sync'
swap_state() {
	local s
	s=$(fs check 0:0 'cd /d; for d in pgdata "$1" "$2"; do
		if [ -e "$d" ] || [ -L "$d" ]; then printf 1; else printf 0; fi; done' "$KEEP" "$NEWDIR") || s=x
	case $s in 101) echo before ;; 110) echo after ;; 011) echo half ;; *) echo unknown ;; esac
}
# do_swap: the renames in their own container with signals ignored, so neither Ctrl-C, a
# hangup nor the death of this script splits them. The result is read from the folders
# themselves once the container is gone. Leaves STAGE=swapped, or dies.
do_swap() {
	local res rc state
	STAGE=swap SIG=0
	trap 'SIG=130' INT # acted on once the renames are done
	trap 'SIG=143' TERM
	trap 'SIG=129' HUP
	res=$(
		trap '' INT TERM HUP
		r=0 i=0
		docker run --rm --sig-proxy=false --name "$P-pgup-swap" --network none --entrypoint sh \
			--mount "$MOUNT_DATA" "$IMG16" -ec "$SWAP_SH" sh "$S" "$NEWDIR" "$T" "$KEEP" </dev/null >&2 || r=$?
		while [[ $(docker container inspect -f '{{.State.Running}}' "$P-pgup-swap" 2>/dev/null) == true ]]; do
			if ((++i >= 600)); then
				echo "99 unknown"
				exit 0
			fi
			sleep 1
		done
		echo "$r $(swap_state)"
	) || res="99 $(swap_state)" # the subshell died before it could ignore signals: no rename ran
	on_sig
	read -r rc state <<<"$res"
	case $rc:$state in
	10:* | 11:*)
		STAGE=stopped
		die "Did not swap the data folders: one was not in the expected state (wrong PG_VERSION, a server still running on it or a postmaster.pid left by a crash, a new .data/$KEEP) or a rename failed. Both folders are as they were." \
			"If PostgreSQL crashed earlier, start it once and stop it cleanly, then run this script again: $DCQ up -d db, then $DCQ stop -t 300 db"
		;;
	*:after) STAGE=swapped ;;
	*:before)
		STAGE=stopped
		die "The swap did not run (status $rc). Both folders are as they were."
		;;
	*:half)
		STAGE=half
		die "The swap stopped half way (status $rc)."
		;;
	*)
		STAGE=unknown
		die "The swap ended with status $rc and the state of the folders could not be read."
		;;
	esac
	if ((SIG != 0)); then exit "$SIG"; fi
	# Both renames are done. A helper that did not end cleanly (killed before its sync, or
	# lost by Docker) may have left them unwritten, and nothing here can tell why it ended
	# that way: write them out now, and stop for a person to look before PostgreSQL starts
	# on the new folder.
	if [[ $rc != 0 ]]; then
		fs check 0:0 sync >/dev/null 2>&1 || true
		die "The data folders were swapped, but the helper that renamed them ended with status $rc, not 0. The run stops here, before PostgreSQL $T starts, so that you can look first." \
			"Check that the disk is healthy and what Docker logged (a container killed for lack of memory, a restarted Docker daemon), then go on or go back with the commands below."
	fi
}
# set_env: POSTGRES_MAJOR=$T in .env, atomically, checked before and after.
set_env() {
	new_env "$T" || die "Could not prepare the .env change; .env was not changed."
	chown --reference=.env -- "$TMPENV" 2>/dev/null || true
	sync -- "$TMPENV" || sync || die "Could not write the new .env to disk; .env was not changed."
	mv -f -- "$TMPENV" .env
	TMPENV=''
	STAGE=envset
	PIN=''
	sync -- . || sync || die "POSTGRES_MAJOR=$T is set in .env, but the change could not be written to disk: after a power loss the old .env could come back, and PostgreSQL $S would then be started on the PostgreSQL $T data." \
		"Check that the disk is healthy, then go on or go back with the commands below."
	local want=J$T
	[[ $(docker compose config --format json) == "${!want}" ]] ||
		die "After the change, docker compose reads a different configuration than expected (did something else edit .env?)."
}
# start_and_check EXPECTED: start db on $T, check its version and that its fingerprint is
# EXPECTED before the app starts (the app writes log rows as soon as it runs), then the app.
start_and_check() {
	local v now
	dc up -d db
	wait_ready db || die "PostgreSQL $T did not become ready within 5 minutes." "See why: $DCQ logs db"
	v=$(psql_in db <<<'SHOW server_version_num;') || die "Could not query PostgreSQL $T."
	[[ $v =~ ^${T}[0-9]{4}$ ]] || die "The db server reports version $v, not $T."
	now=$(psql_in db <<<"$FP_SQL") || die "Could not read the fingerprint of the running $T database."
	if [[ $now != "$1" ]]; then
		diff <(printf '%s\n' "$1") <(printf '%s\n' "$now") || true
		UNVERIFIED=1
		die "The data on the running PostgreSQL $T server differs from the fingerprint it was checked against (the lines above show how)."
	fi
	dc up -d
	wait_health || die "The app did not answer /health within 5 minutes." "See why: $DCQ logs app"
}
# start_log KIND: the log of this run in .data/pg-upgrade, written through tee, which
# ignores hangups so the way back still reaches the log if the terminal goes away.
start_log() {
	LOG=$DATA/pg-upgrade/$1-$(date +%Y%m%d-%H%M%S).log
	fs files 0:0 'if [ ! -d /d/pg-upgrade ]; then mkdir /d/pg-upgrade; chmod 755 /d/pg-upgrade; fi; chown "$1" /d/pg-upgrade; umask 077; : >>"/d/pg-upgrade/$2"; chmod 600 "/d/pg-upgrade/$2"; chown "$3" "/d/pg-upgrade/$2"' \
		"$OWNER" "${LOG##*/}" "$(id -u):$(id -g)"
	exec 7>&2 # the terminal, for the exit handler
	exec > >(
		trap '' INT TERM HUP
		exec tee -a --output-error=warn -- "$LOG" 7>&-
	) 2>&1
	TEE=$!
	printf 'Model Hotel PostgreSQL %s, %s, in %s\n' "$1" "$START" "$ROOT"
}
# write_pgup FILE [USER]: stdin into .data/pg-upgrade/FILE, mode 600, replaced atomically.
# USER is the owner of .data unless given: the notes an operator reads (ROLLBACK.txt,
# UNDO-ROLLBACK.txt) are given to the user who runs this script, as the log is. The mode
# is set with chmod everywhere in this script: a default ACL on .data overrides the umask.
write_pgup() {
	fsin files 0:0 'umask 077; f=/d/pg-upgrade/$1; : >"$f.partial"; chmod 600 "$f.partial"; chown "$2" "$f.partial"; cat >"$f.partial"; sync; mv -f "$f.partial" "$f"' "$1" "${2:-$OWNER}"
}
# no_other_clients: the app is stopped, so any other session on the server (a sidecar from
# an override, a tool on a published port) could write a change that the dump and the
# fingerprint both miss. A session on another database of the server counts too: it could
# put a table there after step 9 found none. A replication connection (walsender) counts as
# well: a standby or a WAL receiver that attached after step 9 takes no transaction ID and
# needs no slot, and it would be left behind. Waits a little for sessions that are just closing.
no_other_clients() {
	local i who
	for ((i = 0; i < 15; i++)); do
		who=$(psql_in db <<<"SELECT coalesce(string_agg(coalesce(nullif(application_name, ''), 'a program') || ' from ' || coalesce(host(client_addr), 'inside the db container') || CASE WHEN datname <> current_database() THEN ' on the database ' || datname ELSE '' END, ', '), '')
			FROM pg_stat_activity WHERE backend_type IN ('client backend', 'walsender') AND pid <> pg_backend_pid();") ||
			die "Could not read the open sessions of the database (message above)."
		if [[ -z $who ]]; then return 0; fi
		sleep 1
	done
	die "Another program is connected to the database server ($who). A change it makes during the upgrade could be lost." \
		"Stop that program (anything other than the Model Hotel app that uses this database server), then run this script again."
}
# cluster_checks: what the dump does not carry (other databases, objects in a default database,
# roles, replication) must not exist. Run in step 9, to refuse early, and again in every try of
# dump_and_stop after its transaction counter is read: something put there before that reading
# is found here, and anything later moves the counter. Sets DBSIZE.
cluster_checks() {
	local info major owner size others closed repl roles defaults d objs
	info=$(psql_in db <<<"SELECT current_setting('server_version_num')::int / 10000, pg_get_userbyid(datdba) = current_user, pg_database_size(oid),
		coalesce((SELECT string_agg(datname, ' ' ORDER BY datname) FROM pg_database WHERE datname NOT IN (current_database(), 'postgres', 'template0', 'template1')), ''),
		coalesce((SELECT string_agg(datname, ' ' ORDER BY datname) FROM pg_database WHERE datname IN ('postgres', 'template1') AND datname <> current_database() AND NOT datallowconn), '')
		FROM pg_database WHERE datname = current_database();") ||
		die "Could not connect to PostgreSQL 16 as POSTGRES_USER (message above). The role may not exist." "The role named by POSTGRES_USER must exist and own POSTGRES_DB."
	IFS='|' read -r major owner size others closed <<<"$info"
	[[ $major == 16 ]] || die "The db server reports major version $major, not 16."
	[[ $owner == t ]] || die "The role named by POSTGRES_USER does not own the database POSTGRES_DB." "Make it the owner (ALTER DATABASE ... OWNER TO ...), then run this script again."
	[[ -z $others ]] || die "The server also holds other databases ($others). This script moves only the Model Hotel database, so they would be left behind." "Move them elsewhere first, or follow the manual steps on the wiki page Upgrading PostgreSQL."
	# A default database that takes no connections cannot be looked into below: whatever was put
	# there before it was closed would be left behind. (template0 is closed as PostgreSQL ships
	# it; it is looked into when someone opened it.)
	[[ -z $closed ]] || die "A default database of this server does not accept connections ($closed), so this script cannot check that it holds nothing of yours." "Open it again (ALTER DATABASE ... ALLOW_CONNECTIONS true), then run this script again. Or follow the manual steps on the wiki page Upgrading PostgreSQL."
	[[ $size =~ ^[0-9]+$ ]] || die "Could not read the database size."
	# A standby server, or a tool that reads this server's changes, hangs on a replication slot
	# or a replication connection, and a subscription feeds this server from another one. The 18
	# database is a new one: no slot follows it, and a restored subscription stays switched off.
	repl=$(psql_in db <<<"SELECT coalesce(string_agg(n, ', ' ORDER BY n), '') FROM (SELECT 'the slot ' || slot_name AS n FROM pg_replication_slots UNION ALL SELECT 'a connection from ' || coalesce(host(client_addr), 'inside the db container') FROM pg_stat_replication UNION ALL SELECT 'the subscription ' || subname FROM pg_subscription) r;") ||
		die "Could not read the replication state of the server (message above)."
	[[ -z $repl ]] || die "This server takes part in replication ($repl): a standby server or a tool reads its changes, or a subscription feeds it. The PostgreSQL 18 database is a new one, so that replication would stop without a word." "Remove the standby, the tool or the subscription and drop its replication slot first, or follow the manual steps on the wiki page Upgrading PostgreSQL."
	# The dump carries no roles. A role made by hand (object IDs from 16384 on) would be gone on
	# 18, and a restore that grants something to it would fail.
	roles=$(psql_in db <<<"SELECT coalesce(string_agg(rolname, ', ' ORDER BY rolname), '') FROM pg_roles WHERE oid >= 16384;") ||
		die "Could not list the roles of the server (message above)."
	[[ -z $roles ]] || die "The server has other roles ($roles). This script moves only the Model Hotel database, not roles, so their logins and rights would be lost." "Follow the manual steps on the wiki page Upgrading PostgreSQL, and read its note on extra roles first."
	# The dump carries the Model Hotel database only. Tables or other objects that someone put
	# into a default database would be left behind without a word. PostgreSQL's own objects have
	# an object ID below 16384, so anything from there on in a system catalog of that database
	# is the operator's (the schemas of temporary tables aside, which PostgreSQL keeps).
	defaults=$(psql_in db <<<"SELECT datname FROM pg_database WHERE datname IN ('postgres', 'template0', 'template1') AND datname <> current_database() AND datallowconn ORDER BY 1;") ||
		die "Could not list the default databases of the server (message above)."
	for d in $defaults; do
		objs=$(pg_in db sh -c 'exec psql -X -q -A -t -w -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$1"' sh "$d" <<<"SELECT format('SELECT %L FROM pg_catalog.%I WHERE %s LIMIT 1', c.relname, c.relname, CASE c.relname
			WHEN 'pg_largeobject_metadata' THEN 'true'
			WHEN 'pg_class' THEN 'oid >= 16384 AND relpersistence <> ''t'''
			WHEN 'pg_namespace' THEN 'oid >= 16384 AND nspname !~ ''^pg_(toast_)?temp_'''
			WHEN 'pg_type' THEN 'oid >= 16384 AND typnamespace NOT IN (SELECT oid FROM pg_catalog.pg_namespace WHERE nspname ~ ''^pg_(toast_)?temp_'')'
			ELSE 'oid >= 16384' END)
		FROM pg_catalog.pg_class c JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attname = 'oid' AND a.attnum > 0
		WHERE c.relnamespace = 'pg_catalog'::regnamespace AND c.relkind = 'r' AND NOT c.relisshared ORDER BY 1
	\gexec") ||
			die "Could not look into the default database \"$d\" of the server (message above)." "The role named by POSTGRES_USER must be able to connect to it."
		[[ -z $objs ]] || die "The default database \"$d\" on this server holds tables or other objects of yours (PostgreSQL lists them in ${objs//$'\n'/, }). This script moves only the Model Hotel database, so they would be left behind." "Move them elsewhere first, or follow the manual steps on the wiki page Upgrading PostgreSQL."
	done
	DBSIZE=$size
}
# dump_and_stop: dumps the 16 database, reads BEFORE (its fingerprint) and stops the server,
# with proof that nothing changed from just before the dump until the stop. The session
# checks alone cannot give that: a program can connect and write right after them. Every
# change to a table, to the schema or to a large object takes a transaction ID, so the next
# free one is read before the dump (once no open transaction holds one) and again from the
# stopped data folder: equal means the dump, the fingerprint and the kept 16 folder all hold
# the same database, whoever connected. Autovacuum takes transaction IDs too; then the dump
# is thrown away, the server is started once more and all of it is done again. The stop
# cancels an autovacuum worker that was not done, and PostgreSQL starts it again within
# autovacuum_naptime: the script lets that time pass, so that the worker is seen and can
# finish before the next dump, not during it. (A sequence moved by a bare nextval() can take
# no transaction ID: between the dump and the fingerprint step 14 still sees it, after the
# fingerprint the session checks are all there is.)
dump_and_stop() {
	local try t0 told q xmin xmax busy nap
	for ((try = 1; ; try++)); do
		no_other_clients
		t0=$SECONDS told=''
		while :; do # up to ten minutes for autovacuum to finish
			q=$(psql_in db <<<"SELECT pg_snapshot_xmin(s), pg_snapshot_xmax(s), (SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'autovacuum worker') FROM pg_current_snapshot() s;") ||
				die "Could not read the transaction state of the 16 database (message above)."
			IFS='|' read -r xmin xmax busy <<<"$q"
			[[ $xmin =~ ^[0-9]+$ && $xmax =~ ^[0-9]+$ ]] || die "Could not read the transaction state of the 16 database."
			if [[ $xmin == "$xmax" && $busy == 0 ]]; then break; fi
			if ((SECONDS - t0 >= 600)); then
				# A worker that holds no transaction ID (a long plain vacuum) changes nothing a
				# dump reads. With one held, a dump made now would be thrown away for certain.
				if [[ $xmin == "$xmax" ]]; then break; fi
				die "The 16 database did not become idle within ten minutes: PostgreSQL's background maintenance (autovacuum) is still at work, or a transaction is still open." \
					"Wait until it is done (a prepared transaction has to be committed or rolled back first), then run this script again."
			fi
			if [[ -z $told ]] && ((SECONDS - t0 >= 15)); then
				told=1
				say "Waiting for the 16 database to become idle: PostgreSQL's background maintenance (autovacuum) is at work. This can take a few minutes."
			fi
			sleep 1
		done
		cluster_checks
		DUMP_TIME=$(date -u +%s)
		DUMP=backup_$(date -u -d "@$DUMP_TIME" +%Y%m%d_%H%M%S)_pre-pg18.dump
		PARTIAL=$DUMP.partial
		dc exec -T db sh -c 'exec pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" --format=custom --no-password' </dev/null |
			fsin dump 1000:1000 'umask 077; f=/d/backups/$1; test ! -e "$f"; : >"$f"; chmod 600 "$f"; cat >"$f"' "$PARTIAL" ||
			die "The dump failed (message above)." "If the disk is full, free up space, then run this script again."
		BEFORE=$(psql_in db <<<"$FP_SQL") || die "Could not read the fingerprint of the 16 database (message above)."
		no_other_clients
		dc stop -t 300 db
		[[ $(docker inspect -f '{{.State.ExitCode}}' "$cid") == 0 ]] || die "PostgreSQL 16 did not shut down cleanly." "See why: $DCQ logs db"
		controldata pgdata || die "Could not read the state of the stopped 16 database with pg_controldata (message above)."
		[[ $CSTATE == 'shut down' ]] || die "PostgreSQL 16 did not shut down cleanly (state: $CSTATE)." "See why: $DCQ logs db"
		# A replication slot that a short session made after the checks takes no transaction
		# ID, so the counter below does not show it. A slot is a folder in pg_replslot.
		fs check 0:0 '[ -z "$(ls -A /d/pgdata/pg_replslot)" ]' ||
			die "A replication slot was created on the 16 database while this script dumped it. It would not follow to the new 18 database." \
				"Start the deployment again with the commands below, drop the slot (SELECT pg_drop_replication_slot('NAME');) or move its reader to another server, then run this script again."
		if [[ $NEXTXID == "$xmax" ]]; then return 0; fi
		fs files 1000:1000 'rm -f "/d/backups/$1"' "$PARTIAL" || die "Could not delete the outdated dump .data/backups/$PARTIAL."
		PARTIAL=''
		((try < 3)) || die "The 16 database kept changing while it should be idle: three times something wrote to it while it was dumped (autovacuum, or a program the session checks did not see)." \
			"Wait a few minutes, make sure nothing but the Model Hotel app uses this database server, then run this script again."
		say "The 16 database changed while it was dumped (autovacuum, most likely). Starting it once more to dump it again."
		dc up -d db
		wait_ready db || die "PostgreSQL 16 did not become ready within 5 minutes." "See why: $DCQ logs db"
		cid=$(dc ps -q db)
		[[ $cid =~ ^[0-9a-f]{12,}$ ]] || die "Could not find the one running db container."
		nap=$(psql_in db <<<"SELECT CASE WHEN current_setting('autovacuum')::bool THEN least(ceil(extract(epoch FROM current_setting('autovacuum_naptime')::interval))::int, 300) ELSE 0 END;") ||
			die "Could not read the autovacuum settings of the 16 database (message above)."
		[[ $nap =~ ^[0-9]+$ ]] || die "Could not read the autovacuum settings of the 16 database."
		if ((nap > 0)); then
			say "Giving PostgreSQL's background maintenance $nap seconds to start again, so that it finishes before the next dump."
			sleep "$nap"
		fi
	done
}
confirm_yes() {
	local ans
	read -r -p "$1" ans || ans=''
	[[ $ans == yes ]] || die "You did not type yes." "Run the script again when you are ready."
}

### Preflight guards: read only. None needs a running service.

at "Guard 1" "the compose project and its db service"
command -v docker >/dev/null || die "docker is not installed or not on PATH." "Install Docker with the compose plugin, then run this script again."
# GNU coreutils 8.24 or later (tee --output-error, sync FILE, date -d, stat -c) and flock:
# checked now, because a missing option would otherwise fail after the app is down.
if ! tee --output-error=warn /dev/null </dev/null >/dev/null 2>&1 || ! date -d @0 +%s >/dev/null 2>&1 ||
	! stat -c %u / >/dev/null 2>&1 || ! sync -- "$ROOT" >/dev/null 2>&1 || ! command -v flock >/dev/null; then
	die "This host lacks tools the script needs: GNU coreutils 8.24 or later (tee, date, stat, sync) and flock (util-linux)." \
		"Run it on a Linux host with current coreutils and util-linux, or follow the manual steps on the wiki page Upgrading PostgreSQL."
fi
# One run at a time in this folder, --check included: the helper containers have fixed
# names, and two runs would stop and start the same services under each other. The lock is
# on the folder itself (no file is left behind) and ends with the last process holding it.
exec 9<"$ROOT"
flock -n 9 || die "Another run of this script is going on in $ROOT." "Wait until it has finished (or until a stopped one has exited), then run this script again."
# The data folder too: another install folder can reach the same one through a link.
if [[ -d $DATA ]]; then
	exec 8<"$DATA"
	flock -n 8 || die "Another run of this script is going on with the data folder $DATA, started from another folder." "Wait until it has finished (or until a stopped one has exited), then run this script again."
fi
[[ -n ${COMPOSE_FILE-} || -e compose.yaml || -e compose.yml || -e docker-compose.yml || -e docker-compose.yaml ]] ||
	die "There is no compose file in $ROOT." "Run this script from the folder that holds docker-compose.yml, for example: cd /path/to/model-hotel && scripts/pg-upgrade.sh"
bad='[,"\<>&[:cntrl:]]'
[[ ! $ROOT =~ $bad ]] || die "The folder path $ROOT contains a character this script cannot pass to Docker safely (one of , \" \\ < > & or a control character)." "Move the folder to a plain path, or follow the manual steps on the wiki page Upgrading PostgreSQL."
[[ -z ${POSTGRES_MAJOR+x} ]] || die "POSTGRES_MAJOR is set in your shell, and it overrides .env for every docker compose command." "Run: unset POSTGRES_MAJOR   (and remove it from your shell profile), then run this script again."
[[ -z ${COMPOSE_ENV_FILES-} ]] || die "COMPOSE_ENV_FILES is set, so this script cannot know which file to change." "Unset it and keep the settings in .env, then run this script again."
case ${COMPOSE_DISABLE_ENV_FILE-} in
'' | 0 | f | F | false | False | FALSE) ;;
*) die "COMPOSE_DISABLE_ENV_FILE is set, so docker compose does not read .env, the file in which this script sets the PostgreSQL version." "Unset it, then run this script again." ;;
esac
# A compose project selected through the shell is printed with every command, so that a
# command kept in ROLLBACK.txt reaches this project from any terminal, also one where the
# variable is not set (then it would stop and start another project, or none).
sel=''
for v in COMPOSE_PROJECT_NAME COMPOSE_FILE COMPOSE_PATH_SEPARATOR COMPOSE_PROFILES; do
	if [[ -z ${!v-} ]]; then continue; fi
	[[ ${!v} =~ ^[A-Za-z0-9_./:@%+=,\ -]+$ ]] ||
		die "$v is set in your shell to a value that this script cannot print safely in its recovery commands." "Set $v in .env instead (docker compose reads it there) and unset it in the shell, then run this script again."
	sel+=" $v=$(printf '%q' "${!v}")"
done
if [[ -n $sel ]]; then DCQ="env$sel docker compose"; fi
J18=$(POSTGRES_MAJOR=18 docker compose config --format json) ||
	die "docker compose config failed (its message is above)." "Fix the compose files or .env until 'docker compose config' works, then run this script again."
J16=$(POSTGRES_MAJOR=16 docker compose config --format json) || die "docker compose config failed (its message is above)."
JNOW=$(docker compose config --format json) || die "docker compose config failed (its message is above)."
P=$(value_of "$J18" '  "name": ' || true)
P=${P//\"/}
[[ $P =~ ^[a-z0-9][a-z0-9_-]*$ ]] || die "Could not read the compose project name from docker compose config." "Check that 'docker compose config' prints a name: line, then run this script again."
DB18=$(service "$J18" db) || die "The compose project $P has no db service." "This script only handles the database bundled in the Model Hotel compose file."
DB16=$(service "$J16" db) || die "The compose project $P has no db service."
DBNOW=$(service "$JNOW" db) || die "The compose project $P has no db service."
APP=$(service "$J18" app) || die "The compose project $P has no app service." "Run this script in the Model Hotel folder."
# The stack that runs on this data folder must be the compose project this run reads. Under
# another project name (a -p flag or COMPOSE_PROJECT_NAME used to start the stack and missing
# here, for example under sudo) step 8 would start a second PostgreSQL server on the same
# files. A stopped container outside compose runs nothing and is left alone. Checked before
# anything is known about the configured version, so that a refusal here prints no advice
# to start the stack: under the name this run reads, that would be the second server.
# The mounts of every container are read and compared here. A search for this path
# (docker ps --filter volume=) is not enough: Docker records a bind mount under the path it
# was written with, so a stack that was started through a symbolic link to this folder
# holds the same files under another path.
PHYS=$(pwd -P)
REAL=$(readlink -f -- "$DATA/pgdata" 2>/dev/null) || REAL=''
REALD=$(readlink -f -- "$DATA" 2>/dev/null) || REALD=''
mfmt='{{$c := .}}{{range .Mounts}}{{$c.Name}}|{{$c.State.Status}}|{{index $c.Config.Labels "com.docker.compose.project"}}|{{index $c.Config.Labels "com.docker.compose.service"}}|{{index $c.Config.Labels "com.docker.compose.oneoff"}}|{{.RW}}|{{.Source}}{{"\n"}}{{end}}'
users=''
for _ in 1 2 3; do # a container removed between the two calls fails the second: read again
	ids=$(docker ps -aq --no-trunc) ||
		die "Could not list the containers on this host (message above)." "Check that Docker works (docker info), then run this script again."
	users=''
	if [[ -z $ids ]]; then break; fi
	# shellcheck disable=SC2086 # one id per word
	if users=$(docker inspect --type container -f "$mfmt" $ids 2>&1); then break; fi
	err=$users users=unread
done
if [[ $users == unread ]]; then
	tail -n 3 <<<"$err" >&2
	die "Could not read which folders the containers on this host use (message above)." "Check that Docker works (docker info), then run this script again."
fi
reach=''
while IFS='|' read -r cname cstate cproj csvc coneoff crw csrc; do
	if [[ -z $csrc ]]; then continue; fi
	# The whole .data folder, writable, in a running container: the database files are in
	# reach of it. The app has that mount, and this script stops the app. Folders above
	# .data are not looked at: host tools mount / or /home, and would refuse every run.
	if [[ $csrc == "$DATA" || $csrc == "$PHYS/.data" || (-n $REALD && $(readlink -f -- "$csrc" 2>/dev/null) == "$REALD") ]]; then
		n=${cname#/}
		if [[ $cstate == exited || $cstate == created || $cstate == dead || $crw != true || $n == "$P"-pgup-* ]]; then continue; fi
		if [[ $cproj == "$P" && $coneoff != True && ($csvc == app || $csvc == db) ]]; then continue; fi
		reach=${reach:-$n} # refused after the loop: a container on .data/pgdata itself says more
		continue
	fi
	if [[ $csrc != "$DATA/pgdata" && $csrc != "$PHYS/.data/pgdata" ]]; then
		if [[ -z $REAL || $(readlink -f -- "$csrc" 2>/dev/null) != "$REAL" ]]; then continue; fi
	fi
	cname=${cname#/}
	live=1
	if [[ $cstate == exited || $cstate == created || $cstate == dead ]]; then live=0; fi
	if [[ $cproj == "$P" ]]; then
		# The db container itself, or one that runs nothing. Any other container of this
		# project on the same files (a second service, the leftover of a renamed one, a
		# 'compose run') is stopped neither by this script nor by the commands it prints.
		if [[ $live == 0 || ($csvc == db && $coneoff != True) ]]; then continue; fi
		die "The container $cname also uses the data folder .data/pgdata, and it is not the db container of this compose project. This script stops only the app and the database, so $cname would keep the files in use while they are moved." \
			"Stop it (docker stop $cname), or take the data folder out of that service, then run this script again."
	fi
	if [[ -z $cproj && $live == 0 ]]; then continue; fi
	hints=("Run this script the way that stack was started: with the same COMPOSE_PROJECT_NAME and COMPOSE_FILE (sudo drops them; in .env they are always read).")
	if [[ $cstate == exited || $cstate == created || $cstate == dead ]]; then
		hints+=("If $cname is a leftover that nothing uses any more, remove it, then run this script again: docker rm $cname")
	fi
	die "The container $cname uses the data folder .data/pgdata, but it is not part of the compose project this run reads ($P)${cproj:+: it belongs to the compose project $cproj}. Going on would start a second PostgreSQL server on the same files." "${hints[@]}"
done <<<"$users"
if [[ -n $reach ]]; then
	die "The container $reach has the folder .data, which holds the database files in .data/pgdata, mounted writable, and it is not the app or db container of this compose project. This script stops only the app and the database, so $reach could change the files while they are copied and moved." \
		"Stop it (docker stop $reach), or make that mount read-only, then run this script again."
fi
case $(image_of "$DBNOW") in
'"postgres:16-alpine"') CFG_MAJ=16 ;;
'"postgres:18-alpine"') CFG_MAJ=18 ;;
esac
# Part of guard 4, checked first because guards 3 and 6 use these names.
for c in pg18 pg16 check appcheck files dump verify swap; do
	if docker container inspect "$P-pgup-$c" >/dev/null 2>&1; then
		die "A container named $P-pgup-$c is left from an earlier run (or another run is going on now)." "If no other run is going on, remove it, then run this script again:" "  docker rm -f -v $P-pgup-$c"
	fi
done
CLEAN=1

at "Guard 2" "the app uses the bundled database"
appenv=$(envblock "$APP")
dbenv=$(envblock "$DB18")
url=$(envval "$appenv" DATABASE_URL)
host=$(envval "$appenv" POSTGRES_HOST)
# null: the variable is named without a value and the shell does not set it, so the container gets none.
[[ -z $url || $url == '""' || $url == null ]] || die "DATABASE_URL is set for the app, so it may not use the bundled database." "This script only handles the bundled db service. Upgrade an external server with its own tools; if DATABASE_URL points at the bundled db, remove it and run this script again."
[[ -z $host || $host == '"db"' ]] || die "POSTGRES_HOST for the app is $host, not \"db\"." "This script only handles the bundled db service. Upgrade an external server with its own tools."
for k in POSTGRES_USER POSTGRES_DB; do
	a=$(envval "$appenv" "$k")
	d=$(envval "$dbenv" "$k")
	[[ -n $a && $a != null && $a == "$d" ]] || die "The app and the db service do not agree on $k (app: ${a:-unset}, db: ${d:-unset})." "Give both the same value (in .env or docker-compose.override.yml), check that the app works, then run this script again."
done
PORT=$(envval "$appenv" PORT)
PORT=${PORT//\"/}
PORT=${PORT##*:}
if [[ ! $PORT =~ ^[0-9]+$ ]]; then PORT=8080; fi

at "Guard 3" ".data/pgdata holds a PostgreSQL $S database"
read_facts || die "Could not look inside $DATA through a one-off $IMG16 container (message above)." "Check that $DATA exists and that Docker works (docker info), then run this script again."
VER_READ=1
if [[ $VER == link ]]; then die ".data/pgdata is a symbolic link; this script only renames a real folder." "Follow the manual steps on the wiki page Upgrading PostgreSQL."; fi
if ((OTHERDEV)); then die ".data/pgdata is a separate mount (another disk), so it cannot be renamed." "Follow the manual steps on the wiki page Upgrading PostgreSQL."; fi
if [[ $VER == "$T" ]]; then
	set --
	if [[ $CFG_MAJ != "$T" ]]; then set -- "  $(major_cmd "$T")"; fi
	set -- "$@" "  $(dcr up -d)"
	if [[ $MODE == upgrade ]]; then
		die "The database in .data/pgdata is already PostgreSQL 18. There is nothing to upgrade." "To make sure it runs on 18:" "$@" \
			"To go back to 16, see .data/pg-upgrade/ROLLBACK.txt (or run: scripts/pg-upgrade.sh --rollback)."
	fi
	die "The database in .data/pgdata is already PostgreSQL 16. There is nothing to roll back." "To make sure it runs on 16:" "$@"
elif [[ -z $VER ]]; then
	if ((${#HAS[@]})); then
		para ".data/pgdata is missing, but folders an earlier run of this script keeps are there:" \
			"an upgrade or a rollback stopped in the middle of renaming the folders." >&2
		folder_menu pgdata-pg16 pgdata-18.new pgdata-16.new pgdata-pg18-rolledback pgdata-pg16-from-dump >&2
		die "Put one folder in place with the commands above, then run this script again if needed." "The same choices are in .data/pg-upgrade/ROLLBACK.txt or UNDO-ROLLBACK.txt."
	fi
	die "There is no PostgreSQL database in $DATA/pgdata." "Run this script from the folder that holds docker-compose.yml and .data. For a named volume, follow the wiki page Upgrading PostgreSQL."
elif [[ $VER != "$S" ]]; then
	die "The database in .data/pgdata is PostgreSQL $VER. This script only moves between 16 and 18." "Follow the wiki page Upgrading PostgreSQL."
fi
# A database whose write-ahead log or tables live outside its data folder is more than the
# one folder this script renames, checks and keeps.
OUTSIDE_FIX='Follow the manual steps on the wiki page Upgrading PostgreSQL, and read its note on data outside the data folder first.'
if ((WALLINK)); then
	die ".data/pgdata/pg_wal is a symbolic link: this database keeps its write-ahead log outside the data folder. This script only handles a database that is whole inside .data/pgdata." "$OUTSIDE_FIX"
fi
if ((TBLSPC)); then
	die ".data/pgdata/pg_tblspc is not empty: this database keeps tables in a tablespace, outside the data folder. This script only handles a database that is whole inside .data/pgdata." "$OUTSIDE_FIX"
fi

at "Guard 4" "nothing in the way from an earlier run"
rmcmd() { printf '  %s' "$RUNQ rm -rf /d/$1"; }
# A swap that stopped half way leaves no .data/pgdata. Starting the deployment then makes a
# new, EMPTY database there, and the kept folders hold the only data: no delete command is
# offered where that can be the case. The app refuses to start on such a database, so "the
# dashboard shows your data" tells the two apart.
ASIDE=("If the dashboard does not open, or shows none of your data, .data/pgdata is such an empty database. Move it out of the way:"
	"  $(dcr stop -t 300 app db)" "  $RUNQ sh -ec 'cd /d; $(free pgdata-empty)$(live_check pgdata)mv -T pgdata pgdata-empty'"
	"Then run this script again: it prints the commands that put one of the kept folders in place.")
SEEN="First open the dashboard and make sure it shows your data: then .data/pgdata is your current database."
if [[ $MODE == upgrade ]]; then
	# A finished upgrade, and one that stopped before the swap, never leave both.
	if [[ -n ${HAS[pgdata-pg16]+x} && -n ${HAS[pgdata-18.new]+x} ]]; then
		die "Found both .data/pgdata-pg16 and .data/pgdata-18.new. An upgrade leaves both only when it stopped while it renamed the folders. If the deployment was started after that, .data/pgdata is a new, EMPTY database, and your data is in those two folders (16, and the 18 copy the upgrade built)." \
			"Do not delete anything." "${ASIDE[@]}"
	fi
	[[ -z ${HAS[pgdata-pg16]+x} ]] || die "Found .data/pgdata-pg16, the 16 data kept by an earlier upgrade. This script never overwrites it." \
		"$SEEN" "Then, if you are sure you no longer need the kept folder, delete it and run this script again:" "$(rmcmd pgdata-pg16)"
	[[ -z ${HAS[pgdata-18.new]+x} ]] || die "Found .data/pgdata-18.new, left by an earlier run that did not finish." \
		"$SEEN" "Then delete the unfinished folder and run this script again:" "$(rmcmd pgdata-18.new)"
else
	# The record of the upgrade that made the 18 database in .data/pgdata says which dump and
	# which 16 cluster belong to it: upgrade-<its system identifier>.txt, else the last one.
	controldata pgdata "$IMG18" || die "Could not read the system identifier of .data/pgdata with pg_controldata (message above)."
	if rec=$(fs check 0:0 'cat "/d/pg-upgrade/$1"' "upgrade-$SYSID.txt" 2>/dev/null); then
		RECORD_NAME=upgrade-$SYSID.txt
	else
		rec=$(fs check 0:0 'cat "/d/pg-upgrade/$1"' "$RECORD_NAME" 2>/dev/null) ||
		die "There is no record of an upgrade made by this script (.data/pg-upgrade/$RECORD_NAME), so it cannot tell which backup belongs to this database." \
			"Follow the manual steps on the wiki page Upgrading PostgreSQL."
	fi
	REC_DUMP='' REC_SHA='' REC_TIME='' REC_FP='' REC_SYSID='' REC_SYSID18='' REC_SIZE='' REC_CKPT=''
	while IFS='=' read -r k v; do
		case $k in
		dump) REC_DUMP=$v ;;
		sha256) REC_SHA=$v ;;
		time) REC_TIME=$v ;;
		fingerprint) REC_FP=$v ;;
		sysid) REC_SYSID=$v ;;
		sysid18) REC_SYSID18=$v ;;
		size) REC_SIZE=$v ;;
		checkpoint) REC_CKPT=$v ;;
		esac
	done <<<"$rec"
	[[ $REC_DUMP =~ ^backup_[0-9]{8}_[0-9]{6}_pre-pg18\.dump$ && $REC_SHA =~ ^[0-9a-f]{64}$ && $REC_TIME =~ ^[0-9]+$ &&
		$REC_FP == "$REC_DUMP.fingerprint" && $REC_SYSID =~ ^[0-9]+$ && $REC_SYSID18 =~ ^[0-9]+$ && $REC_SIZE =~ ^[0-9]+$ &&
		$REC_CKPT =~ ^[0-9A-F]+/[0-9A-F]+$ ]] ||
		die "The record .data/pg-upgrade/$RECORD_NAME is incomplete or damaged." "Follow the manual steps on the wiki page Upgrading PostgreSQL."
	# The record must belong to the 18 database in .data/pgdata, made by that upgrade.
	if [[ $SYSID != "$REC_SYSID18" ]]; then
		set -- "Follow the manual steps on the wiki page Upgrading PostgreSQL, or the commands in .data/pg-upgrade/ROLLBACK.txt."
		# With the folder a rollback parks the 18 data in: maybe a rollback that stopped half way.
		if [[ -n ${HAS[pgdata-pg18-rolledback]+x} ]]; then
			set -- "$@" "Do not delete anything. .data/pgdata-pg18-rolledback is there: if a rollback stopped while it renamed the folders and the deployment was started after that, .data/pgdata is a new, EMPTY database." "${ASIDE[@]}"
		fi
		die "The record .data/pg-upgrade/$RECORD_NAME belongs to another upgrade than the PostgreSQL 18 database in .data/pgdata (another system identifier), so the script cannot tell which backup belongs to it." "$@"
	fi
	# Checked only now: the record shows that .data/pgdata is the database the upgrade made.
	[[ -z ${HAS[pgdata-pg18-rolledback]+x} ]] || die "Found .data/pgdata-pg18-rolledback, the 18 data kept by an earlier rollback. This rollback would need that name, and this script never overwrites it." \
		"If you are sure you no longer need it (your current data is in .data/pgdata), delete it, then run this script again:" "$(rmcmd pgdata-pg18-rolledback)"
	REC_WHEN=$(date -d "@$REC_TIME" '+%Y-%m-%d %H:%M %Z')
	RECORD_FPTEXT=$(fs check 0:0 'cat "/d/pg-upgrade/$1"' "$REC_FP") ||
		die "The fingerprint recorded at the upgrade (.data/pg-upgrade/$REC_FP) cannot be read." "Follow the manual steps on the wiki page Upgrading PostgreSQL."
	[[ $RECORD_FPTEXT == *'tbl|'* ]] || die "The fingerprint recorded at the upgrade (.data/pg-upgrade/$REC_FP) is empty or damaged."
	if ((!FROM_DUMP)) && [[ -n ${HAS[pgdata-pg16]+x} ]]; then
		ROUTE=folder NEWDIR=pgdata-pg16 PARK=pgdata-pg16
		[[ ${HAS[pgdata-pg16]} == 16 ]] || die ".data/pgdata-pg16 is not a PostgreSQL 16 folder (PG_VERSION says ${HAS[pgdata-pg16]})." "To rebuild 16 from the pre-upgrade backup instead: scripts/pg-upgrade.sh --rollback --from-dump"
		controldata pgdata-pg16 || die "Could not read the state of .data/pgdata-pg16 with pg_controldata (message above)." "To rebuild 16 from the pre-upgrade backup instead: scripts/pg-upgrade.sh --rollback --from-dump"
		[[ $SYSID == "$REC_SYSID" ]] || die ".data/pgdata-pg16 is not the 16 database the last upgrade replaced (another system identifier), so it is not used." \
			"To rebuild 16 from the pre-upgrade backup of the last upgrade instead: scripts/pg-upgrade.sh --rollback --from-dump"
		[[ $CSTATE == 'shut down' ]] || die "The PostgreSQL 16 data in .data/pgdata-pg16 was not shut down cleanly (state: $CSTATE), or a server runs on it." \
			"Make sure nothing uses it, or rebuild 16 from the pre-upgrade backup instead: scripts/pg-upgrade.sh --rollback --from-dump"
		# A server started on the folder since the upgrade (for example after an earlier
		# rollback was undone) moves its checkpoint: then it no longer holds the data of the
		# backup time that the warning names.
		[[ $CKPT == "$REC_CKPT" ]] || die "The PostgreSQL 16 data in .data/pgdata-pg16 was started after the upgrade (it was used again, for example by an earlier rollback that was undone), so it is not the state from just before the upgrade." \
			"To go back to the state from just before the upgrade, rebuild 16 from the pre-upgrade backup instead: scripts/pg-upgrade.sh --rollback --from-dump"
		SRC_TEXT="the PostgreSQL 16 folder kept by the upgrade, .data/pgdata-pg16"
	else
		ROUTE=dump NEWDIR=pgdata-16.new PARK=pgdata-pg16-from-dump
		[[ -z ${HAS[pgdata-16.new]+x} ]] || die "Found .data/pgdata-16.new, left by an earlier rollback that did not finish. The data in .data/pgdata was not changed by it." \
			"Delete it, then run this script again:" "$(rmcmd pgdata-16.new)"
		check_copies "$REC_DUMP" "$REC_SHA" || die "The pre-upgrade backup cannot be trusted, so it is not used (see above)." "Follow the manual steps on the wiki page Upgrading PostgreSQL."
		avail=$(free_kb) || die "Could not read the free space of $DATA from df." "Check that 'df -Pk .data' works, then run this script again."
		need=$((REC_SIZE * 2 / 1024 + 1))
		((avail >= need)) || die "Not enough free space: $((need / 1024)) MB needed on the filesystem of $DATA (2 times the $((REC_SIZE / 1048576)) MB database), $((avail / 1024)) MB free." "Free up space there, then run this script again."
		SRC_TEXT="the pre-upgrade backup .data/backups/$REC_DUMP (or its second copy), loaded into a new PostgreSQL 16 database"
	fi
fi

at "Guard 5" "the compose configuration can run PostgreSQL 16 and 18"
fix="Check docker-compose.yml and any docker-compose.override.yml: the db service needs image: postgres:\${POSTGRES_MAJOR:-16}-alpine, PGDATA=$MNT and the volume ./.data/pgdata:$MNT (as in the current docker-compose.yml of Model Hotel)."
img=$(image_of "$DB18")
[[ $img == '"postgres:18-alpine"' ]] || die "With POSTGRES_MAJOR=18 the db service would run image ${img:-none}, not postgres:18-alpine." "$fix"
img=$(image_of "$DB16")
[[ $img == '"postgres:16-alpine"' ]] || die "With POSTGRES_MAJOR=16 the db service would run image ${img:-none}, not postgres:16-alpine." "$fix"
[[ $(envval "$dbenv" PGDATA) == "\"$MNT\"" ]] || die "The db service does not set PGDATA=$MNT." "$fix"
# The new database is built by a one-off server that gets the db service's POSTGRES_*
# settings and one mount, the new data folder. Told to keep the write-ahead log elsewhere,
# it would write that log into its own container, and the log would be gone at the swap.
for j in "$DB16" "$DB18"; do
	e=$(envblock "$j")
	w=$(envval "$e" POSTGRES_INITDB_WALDIR)
	if [[ (-n $w && $w != '""' && $w != null) || $(envval "$e" POSTGRES_INITDB_ARGS) =~ (^|[^A-Za-z0-9])(-[A-Za-z]*X|--wald) ]]; then
		die "The db service asks for a write-ahead log outside the data folder (POSTGRES_INITDB_WALDIR, or --waldir or -X in POSTGRES_INITDB_ARGS). This script only handles a database that is whole inside .data/pgdata." "$OUTSIDE_FIX"
	fi
done
# The same holds for any mount inside the data folder (a volume or tmpfs at pg_wal, a
# configuration file): the one-off server does not have it, so the database it builds is
# not the one the db container sees once that mount is laid over the folder again.
for j in "$DB16" "$DB18"; do
	nm=$(nested_mounts "$j")
	[[ -z $nm ]] || die "The db service mounts something inside the data folder (${nm//$'\n'/, }). This script builds the new database without that mount, and it only handles a database that is whole inside .data/pgdata." "$OUTSIDE_FIX"
done
# The one-off server also runs as the image's own user. A db service told to run as another
# user could not open the data folder that server made.
for j in "$DB16" "$DB18"; do
	u=$(value_of "$j" '      "user": ' || true)
	[[ -z $u || $u == '""' ]] || die "The db service sets user: $u. This script builds the new database as the user of the PostgreSQL image, so a db container that runs as another user could not open it." "Follow the manual steps on the wiki page Upgrading PostgreSQL."
done
for j in "$DB16" "$DB18"; do # m keeps the 18 mount for guard 7
	m=$(mount_of "$j") || die "The db service mounts nothing at $MNT." "$fix"
	if [[ ${m%% *} == '"bind"' && ${m#* } != "\"$DATA/pgdata\"" && ${m#* } != "\"$PHYS/.data/pgdata\"" ]]; then
		die "The db data folder is ${m#* }, not $DATA/pgdata." "Run this script from the folder that holds docker-compose.yml. $fix"
	fi
done
# A service with "env_file: .env" would also see POSTGRES_MAJOR change, and the check of
# the .env change (which compares the whole configuration) would fail only after the swap.
JRAW=$(docker compose config --no-interpolate --format json) || die "docker compose config failed (its message is above)."
while IFS= read -r line; do
	if [[ $line == *"\"path\": \"$ROOT/.env\""* || $line == *"\"path\": \"$PHYS/.env\""* ]]; then
		die "A service in the compose files reads .env with env_file:, so changing POSTGRES_MAJOR in .env would also change that service's settings, which this script cannot check." \
			"Under that service, list the variables it needs under environment: instead of env_file: .env (in docker-compose.override.yml), check that the app works, then run this script again."
	fi
done <<<"$JRAW"

if [[ $MODE == upgrade ]]; then
	at "Guard 6" "the app image has the PostgreSQL 18 client"
	# The image the configuration names (for a source build, the one compose builds), run with
	# plain docker and no network: docker compose run would create the project network, and
	# --check changes nothing. sh prints the answer, so an error cannot read as "no 18 client".
	# A source build without image: is named <project>-app by compose.
	appimg=$(image_of "$APP")
	appimg=${appimg//\"/}
	if [[ -z $appimg ]]; then appimg=$P-app; fi
	probe=$(docker run --rm --pull never --network none --name "$P-pgup-appcheck" --entrypoint sh "$appimg" -c \
		'if test -x /usr/libexec/postgresql18/pg_dump; then echo pg18-client-yes; else echo pg18-client-no; fi' </dev/null) || probe="failed, exit $?"
	case $probe in
	*pg18-client-yes) ;;
	*pg18-client-no) die "The app image has no PostgreSQL 18 client, so it is version 0.9.134 or older and could not back up an 18 server." "Update the app first ($DCQ pull app, or $DCQ build app for a source build), start it with $DCQ up -d, check it works, then run this script again." ;;
	*) die "Could not run the app image $appimg to check it ($probe, message above)." "Make sure the image is on this host ($DCQ pull app, or $DCQ build app for a source build), then run this script again." ;;
	esac
fi

at "Guard 7" "the data folder is a bind mount"
[[ ${m%% *} == '"bind"' ]] || die "The db data is on a ${m%% *} mount (\"volume\" is a named volume), not a bind mount of ./.data/pgdata." "This script only handles the bind mount. For a named volume, follow the named-volume section of the wiki page Upgrading PostgreSQL."

# Also read only: whatever can fail here fails now, not after the app is down.
WHERE='the final checks'
[[ -f .env && ! -L .env && -w .env && -w . ]] || die ".env in $ROOT is missing, a symlink, or not writable by you. This script must set POSTGRES_MAJOR=$T in it." "Run this script as the user who owns .env and this folder, with .env a plain file (if your settings live elsewhere: touch .env)."
new_env "$T" || die "Could not prepare the .env change: with POSTGRES_MAJOR=$T written into .env, compose reads a different configuration than expected." "Check .env for unusual syntax around POSTGRES_MAJOR, then run this script again."
rm -f -- "$TMPENV"
TMPENV=''
for i in "$IMG16" "$IMG18"; do
	if ! docker image inspect "$i" >/dev/null 2>&1; then
		docker pull "$i" >/dev/null || die "Could not download $i." "Check the internet connection of this host, then run this script again."
	fi
done
OWNER=$(stat -c %u:%g -- "$DATA")

# Last of the guards, so that a compose file that is wrong in itself is named first.
# The app container must come from the configuration this run reads. Where it does not (.env
# or a compose file changed since the last start, or the deployment is started with an
# --env-file or other COMPOSE_* variables than this shell has), the "up -d" at the end would
# create it anew with other settings, and the fingerprint of the database would not show it.
acid=$(docker compose ps -aq app) || die "Could not list the app container (message above)."
if [[ -n $acid ]]; then
	have=$(xargs -r docker inspect -f '{{index .Config.Labels "com.docker.compose.config-hash"}}' <<<"$acid" | sort -u) ||
		die "Could not read the app container (message above)."
	want=$(docker compose config --hash app) || die "docker compose config failed (its message is above)."
	[[ -z $have || "app $have" == "$want" ]] ||
		die "The app container was not created from the configuration this script reads here (.env, the compose files, the COMPOSE_ variables of this shell). Starting the deployment from here would create it anew with other settings: with another MASTER_KEY, for one, the app could no longer read its provider keys." \
			"Run this script the way you start the deployment: in the same folder, with the same COMPOSE_FILE and .env. If you changed .env or a compose file since the last start, apply that first ($DCQ up -d), check that the app works, then run this script again."
fi
if [[ $MODE == upgrade ]]; then
	if ((CHECK)); then
		printf '\nAll checks passed. Nothing was changed.\n'
		exit 0
	fi
	cat <<'EOF'

All checks passed. This is what happens next:
   8. Stop the app. The dashboard and the API are down from here until step 17.
      Run the database on PostgreSQL 16.
   9. Check the database owner, other databases, other programs connected to it
      and the free disk space.
  10. Dump the database to .data/backups/backup_<date>_<time>_pre-pg18.dump, record a
      fingerprint of every table, stop the database.
  11. Read the whole dump back, record its SHA-256 checksum, keep a second copy in
      .data/pg-upgrade.
  12. Create a new PostgreSQL 18 database in .data/pgdata-18.new.
  13. Check both copies of the dump against the checksum, restore one into it.
  14. Compare the fingerprints. Any difference stops here, with your 16 data untouched.
  15. Swap folders: .data/pgdata becomes .data/pgdata-pg16 (kept), the new one .data/pgdata.
  16. Set POSTGRES_MAJOR=18 in .env.
  17. Start the database, compare the fingerprints again, then start the app.
  18. Print the commands to go back (also in .data/pg-upgrade/ROLLBACK.txt).
The downtime grows with the size of the database. If anything fails before step 15, your
16 data is not touched and the script prints the commands that bring the app back.
Ctrl-C stops the run safely at any point and prints the same.
EOF
else
	# The warning, before anything is stopped.
	cat <<EOF

All checks passed.

PLEASE READ THIS. A rollback puts the database back to how it was at
    $REC_WHEN ($(ago "$REC_TIME") ago),
when the backup was made just before the upgrade to PostgreSQL 18.
Everything added or changed since then is lost: requests and their logs, usage and
spend, virtual keys, settings, users, passkeys and every other change.
Backups made on PostgreSQL 18 (in the dashboard or by hand) cannot be loaded into
PostgreSQL 16, so they cannot bring those changes back after the rollback.
The current PostgreSQL 18 data is not deleted: it is kept in .data/pgdata-pg18-rolledback,
so this rollback can itself be undone. The commands are printed at the end.
If this instance is a Front Desk fleet primary, pause auto-sync (or move the primary
role to another member) first, or auto-sync pushes the older settings to every member.

The PostgreSQL 16 data will come from $SRC_TEXT.
EOF
	if [[ -n $(dc ps -q --status running db 2>/dev/null) ]] && fpnow=$(psql_in db <<<"$FP_SQL" 2>/dev/null); then
		printf '\n%s\n' "Changes since then, per table (read from the running database):"
		rows_diff "$RECORD_FPTEXT" "$fpnow"
	else
		printf '\n%s\n' "The database is not running, so the rows added since then cannot be counted."
	fi
	if ((CHECK)); then
		printf '\nAll checks passed. Nothing was changed.\n'
		exit 0
	fi
	cat <<EOF

This is what happens next:
  1. Stop the app and PostgreSQL 18. The dashboard and the API are down until step 5.
EOF
	if [[ $ROUTE == dump ]]; then
		cat <<'EOF'
  2. Check both copies of the backup against the checksum, load one into a new
     PostgreSQL 16 database in .data/pgdata-16.new, and compare it with the
     fingerprint recorded at the upgrade. Any difference stops here, 18 untouched.
EOF
	else
		printf '%s\n' "  2. (nothing to build: the kept folder .data/pgdata-pg16 is used as it is)"
	fi
	cat <<EOF
  3. Swap folders: .data/pgdata (18) becomes .data/pgdata-pg18-rolledback (kept),
     .data/$NEWDIR becomes .data/pgdata.
  4. Set POSTGRES_MAJOR=16 in .env.
  5. Start PostgreSQL 16, compare its data with the fingerprint recorded at the
     upgrade, then start the app.
  6. Print what was kept and the commands to undo the rollback.
EOF
fi
if [[ -n ${SSH_CONNECTION-} && -z ${TMUX-} && -z ${STY-} ]]; then
	para "You are connected over SSH, outside tmux or screen. If the connection drops, the run" \
		"stops where it is and the app stays down until you run the commands in its log." \
		"Running it inside tmux or screen avoids that."
fi
WHERE='the confirmation'
if [[ $MODE == upgrade ]]; then
	if ((!YES)); then
		[[ -t 0 ]] || die "This is not a terminal, so the script cannot ask before it stops the app." "Run it again with --yes to confirm in advance: scripts/pg-upgrade.sh --yes"
		confirm_yes $'\nType yes to start: '
	fi
else
	if [[ ! -t 0 ]] && ((!YES || !ACCEPT)); then
		die "This is not a terminal, so the script cannot ask before it rolls back." \
			"A rollback without questions needs both --yes and --accept-data-loss, to confirm in advance that everything since $REC_WHEN is lost:" \
			"  scripts/pg-upgrade.sh --rollback --yes --accept-data-loss"
	fi
	if ((!YES)); then confirm_yes $'\nType yes to roll back to PostgreSQL 16: '; fi
	if ((!ACCEPT)); then
		read -r -p $'\nEverything added or changed since '"$REC_WHEN"$' will be lost.\nTo confirm, type ROLL BACK: ' ans || ans=''
		[[ $ans == 'ROLL BACK' ]] || die "You did not type ROLL BACK exactly. Nothing was changed." "Run the script again when you are ready."
	fi
fi

if [[ $MODE == rollback ]]; then
	### Rollback steps.
	WHERE='rollback step 1'
	start_log rollback
	STAGE=stopped
	at "Rollback step 1" "stopping the app and PostgreSQL 18"
	dc stop app
	cid=$(dc ps -a -q db)
	if [[ -n $cid ]]; then
		[[ $cid =~ ^[0-9a-f]{12,}$ ]] || die "Could not find the one db container."
		if [[ $(docker inspect -f '{{.State.Running}} {{.State.Restarting}}' "$cid") == 'true false' ]]; then
			dc stop -t 300 db
			[[ $(docker inspect -f '{{.State.ExitCode}}' "$cid") == 0 ]] || die "PostgreSQL 18 did not shut down cleanly." "See why: $DCQ logs db"
		else
			dc stop db # ends a restart loop; no server was running
		fi
	fi
	[[ -z $(dc ps -q --status running --status restarting app db) ]] ||
		die "The app or db container is still running; something else started it." "Stop whatever started it, then follow the commands below."

	if [[ $ROUTE == dump ]]; then
		at "Rollback step 2" "rebuilding PostgreSQL 16 from the pre-upgrade backup in .data/pgdata-16.new"
		if [[ -z $cid ]]; then
			dc create db
			cid=$(dc ps -a -q db)
		fi
		[[ $cid =~ ^[0-9a-f]{12,}$ ]] || die "Could not find the one db container."
		read_db_env "$cid"
		check_copies "$REC_DUMP" "$REC_SHA" || die "The pre-upgrade backup cannot be trusted, so it is not used (see above)."
		mk_backups || die "Could not create .data/backups (message above)."
		# mkdir without -p: of two runs at once, only one gets here (and owns the side server).
		fs files 0:0 'mkdir /d/pgdata-16.new' || die "Could not create .data/pgdata-16.new (message above)." "If another run of this script is going on, let it finish."
		NEW_CREATED=1
		SIDE=$P-pgup-pg16
		side_start "$IMG16"
		side_restore
		fp=$(psql_in "$SIDE" <<<"$FP_SQL") || die "Could not read the fingerprint of the rebuilt database."
		if [[ $fp != "$RECORD_FPTEXT" ]]; then
			diff <(printf '%s\n' "$RECORD_FPTEXT") <(printf '%s\n' "$fp") || true
			die "The rebuilt 16 database differs from the fingerprint recorded at the upgrade (the lines above show how)." "Nothing was swapped. .data/pgdata-16.new is kept, stopped, for inspection."
		fi
		say "The rebuilt database matches the fingerprint recorded at the upgrade."
		side_stop
	fi

	at "Rollback step 3" "swapping the data folders"
	[[ -z $(dc ps -q --status running --status restarting app db) ]] ||
		die "The app or db container is running again; something else started it." "Stop whatever started it, then follow the commands below."
	rollback_text | write_pgup UNDO-ROLLBACK.txt "$(id -u):$(id -g)"
	do_swap

	at "Rollback step 4" "setting POSTGRES_MAJOR=16 in .env"
	set_env

	at "Rollback step 5" "starting PostgreSQL 16, checking it, then starting the app"
	start_and_check "$RECORD_FPTEXT"
	STAGE=finished

	at "Rollback step 6" "done"
	printf '\nPostgreSQL is now 16, with the data of %s. This is also in %s/pg-upgrade/UNDO-ROLLBACK.txt:\n\n' "$REC_WHEN" "$DATA"
	rollback_text
	exit 0
fi

### Upgrade steps 8 to 18.

WHERE='step 8'
start_log upgrade
STAGE=stopped
at "Step 8" "stopping the app; running the database on PostgreSQL 16"
dc stop app
dc up -d db
wait_ready db || die "PostgreSQL 16 did not become ready within 5 minutes." "See why: $DCQ logs db"

at "Step 9" "checking the database role, other databases, other sessions and the free space"
cid=$(dc ps -q db)
[[ $cid =~ ^[0-9a-f]{12,}$ ]] || die "Could not find the one running db container."
read_db_env "$cid"
cluster_checks
size=$DBSIZE
# Settings made with ALTER SYSTEM live in the data folder, not in a dump: named at the end.
ALTERED=$(psql_in db <<<"SELECT coalesce(string_agg(DISTINCT name, ', ' ORDER BY name), '') FROM pg_file_settings WHERE sourcefile LIKE '%/postgresql.auto.conf';" 2>/dev/null) || ALTERED=''
no_other_clients
avail=$(free_kb) || die "Could not read the free space of $DATA from df." "Check that 'df -Pk .data' works, then run this script again."
need=$((size * 5 / 2 / 1024 + 1))
((avail >= need)) || die "Not enough free space: $((need / 1024)) MB needed on the filesystem of $DATA (2.5 times the $((size / 1048576)) MB database: the new cluster, its WAL and the dump), $((avail / 1024)) MB free." "Free up space there, then run this script again."

at "Step 10" "dumping the idle 16 database; fingerprint; stopping it"
mk_backups || die "Could not create .data/backups (message above)."
dump_and_stop
SYSID16=$SYSID CKPT16=$CKPT

at "Step 11" "reading the whole dump back; checksum; second copy"
toc=$(fs verify 1000:1000 'f=/d/backups/$1; pg_restore -f /dev/null "$f"; stat -c "size=%s" "$f"; echo "sha256=$(sha256sum <"$f" | cut -d " " -f 1)"; pg_restore --list "$f"' "$PARTIAL") ||
	die "The dump did not read back in full, so it cannot be trusted (message above)." "If the disk is full or failing, fix that, then run this script again."
dsize=${toc#*size=}
dsize=${dsize%%$'\n'*}
HASH=${toc#*sha256=}
HASH=${HASH%%$'\n'*}
[[ $dsize =~ ^[0-9]+$ ]] || die "Could not read the size of the dump."
[[ $HASH =~ ^[0-9a-f]{64}$ ]] || die "Could not compute the checksum of the dump."
[[ $BEFORE == *'tbl|'* && $BEFORE == *'mig|'* ]] || die "The 16 database has no tables or no schema_migrations rows; this does not look like a Model Hotel database."
while IFS='|' read -r kind name n _; do
	if [[ $kind != tbl || $n == 0 ]]; then continue; fi
	[[ $toc == *" TABLE DATA ${name%%.*} ${name#*.} "* ]] || die "The dump holds no data for table $name, which has $n rows."
done <<<"$BEFORE"
fs verify 1000:1000 'f=/d/backups/$1; test ! -e "$f"; mv "$f.partial" "$f"' "$DUMP" || die "Could not rename the checked dump into place."
PARTIAL=''
printf '%s  %s\n' "$HASH" "$DUMP" | write_pgup "$DUMP.sha256" || die "Could not write the checksum file .data/pg-upgrade/$DUMP.sha256."
avail=$(free_kb) || die "Could not read the free space of $DATA from df."
((avail >= (2 * size + dsize) / 1024 + 1)) || die "Not enough free space left for a second copy of the dump and the new database." "Free up space on the filesystem of $DATA, then run this script again."
fs files 0:0 'c=/d/pg-upgrade/$1; umask 077; test ! -e "$c"; cp "/d/backups/$1" "$c.partial"; chmod 600 "$c.partial"; cmp "/d/backups/$1" "$c.partial"; chown "$2" "$c.partial"; mv "$c.partial" "$c"' "$DUMP" "$OWNER" ||
	die "Could not make or check the second copy of the dump in .data/pg-upgrade." "Check the free space, then run this script again."
check_copies "$DUMP" "$HASH" both || die "The copies of the dump do not match the checksum just taken."
DUMP_OK=1
printf '%s\n' "$BEFORE" | write_pgup before.txt || die "Could not write .data/pg-upgrade/before.txt."
printf '%s\n' "$BEFORE" | write_pgup "$DUMP.fingerprint" || die "Could not write .data/pg-upgrade/$DUMP.fingerprint."
[[ $CKPT16 =~ ^[0-9A-F]+/[0-9A-F]+$ ]] || die "Could not read the latest checkpoint of the stopped 16 database with pg_controldata."

at "Step 12" "building PostgreSQL 18 in .data/pgdata-18.new"
# mkdir without -p: of two runs at once, only one gets here (and owns the side server).
fs files 0:0 'mkdir /d/pgdata-18.new' || die "Could not create .data/pgdata-18.new (message above)." "If another run of this script is going on, let it finish."
NEW_CREATED=1
SIDE=$P-pgup-pg18
side_start "$IMG18"

at "Step 13" "checking both copies of the dump, then restoring into PostgreSQL 18"
check_copies "$DUMP" "$HASH" both || {
	DUMP_OK=0
	die "The dump cannot be trusted any more (see above)." "The disk may be failing, or another program changed the file. Find out which before you run this script again."
}
side_restore

at "Step 14" "comparing the fingerprints of 16 and 18"
AFTER=$(psql_in "$SIDE" <<<"$FP_SQL") || die "Could not read the fingerprint of the new database."
printf '%s\n' "$AFTER" | write_pgup after.txt || true # the comparison below does not depend on it
if [[ $AFTER != "$BEFORE" ]]; then
	diff <(printf '%s\n' "$BEFORE") <(printf '%s\n' "$AFTER") || true
	die "The new 18 database differs from the 16 one (the lines above show how)." "Nothing was swapped. .data/pgdata-18.new is kept, stopped, for inspection."
fi
say "The fingerprints of 16 and 18 are identical."

at "Step 15" "swapping the data folders"
side_stop
controldata pgdata-18.new "$IMG18" || die "Could not read the system identifier of .data/pgdata-18.new with pg_controldata (message above)."
SYSID18=$SYSID
[[ -z $(dc ps -q --status running --status restarting app db) ]] ||
	die "The app or db container is running again; something else started it." "Stop whatever started it, then follow the commands below."
upgrade_text | write_pgup ROLLBACK.txt "$(id -u):$(id -g)"
# The record a rollback reads, written before the swap so that no stop at or after it (a
# Ctrl-C, a lost connection, a failed write) leaves a live 18 database without one. A
# rollback only uses it while .data/pgdata is the 18 database it names (sysid18).
# Kept per upgrade too, so that a later upgrade that fails does not hide the record of an
# earlier one whose 18 data comes back (by undoing a rollback).
REC=$(printf 'dump=%s\nsha256=%s\ntime=%s\nfingerprint=%s\nsysid=%s\nsysid18=%s\nsize=%s\ncheckpoint=%s\n' "$DUMP" "$HASH" "$DUMP_TIME" "$DUMP.fingerprint" "$SYSID16" "$SYSID18" "$size" "$CKPT16")
printf '%s\n' "$REC" | write_pgup "upgrade-$SYSID18.txt" || die "Could not write .data/pg-upgrade/upgrade-$SYSID18.txt, which a rollback needs."
printf '%s\n' "$REC" | write_pgup "$RECORD_NAME" || die "Could not write .data/pg-upgrade/$RECORD_NAME, which a rollback needs."
do_swap

at "Step 16" "setting POSTGRES_MAJOR=18 in .env"
set_env

at "Step 17" "starting PostgreSQL 18, checking it, then starting the app"
start_and_check "$BEFORE"
STAGE=finished

at "Step 18" "done"
printf '\nPostgreSQL is now 18. This is also in %s/pg-upgrade/ROLLBACK.txt:\n\n' "$DATA"
upgrade_text
if [[ -n ${HAS[pgdata-pg18-rolledback]+x} ]]; then
	para "Note: .data/pgdata-pg18-rolledback, kept by an earlier rollback, is still there. A" \
		"rollback of this upgrade needs that name, so it will ask you to delete that folder first."
fi
