# 🐘 Upgrading PostgreSQL

Model Hotel keeps its data in PostgreSQL, the database server that runs as the `db` service
next to the app. New installs start on PostgreSQL 18. Installs made before that run
PostgreSQL 16, and they stay on 16 until you decide to upgrade. This page says when you need
to act, how to upgrade, and how to go back.

## Table of Contents

1. [Do you need to do anything?](#do-you-need-to-do-anything)
2. [Before you start](#before-you-start)
3. [The template trap](#the-template-trap)
4. [Route 1: the upgrade script](#route-1-the-upgrade-script)
5. [Route 2: by hand](#route-2-by-hand)
6. [Named volumes](#named-volumes)
7. [Route 3: dashboard only](#route-3-dashboard-only)
8. [If the app refuses to start](#if-the-app-refuses-to-start)
9. [Going back to PostgreSQL 16](#going-back-to-postgresql-16)
10. [Fleets (Front Desk)](#fleets-front-desk)
11. [Never run an older app image on PostgreSQL 18](#never-run-an-older-app-image-on-postgresql-18)
12. [Troubleshooting](#troubleshooting)

---

## Do you need to do anything?

> [!IMPORTANT]
> No, not now. PostgreSQL 16 is supported until **2028-11-09**, and staying on it is fine
> until then. Updating Model Hotel never upgrades the database by itself: the database
> changes only when you run one of the routes below.

What changed:

- `docker-compose.yml` now takes the PostgreSQL version from one line in `.env`:
  `POSTGRES_MAJOR`. When `.env` has no such line, the version is 16. An existing install has
  no such line, so it stays on 16 through every update.
- New installs get `POSTGRES_MAJOR=18` from the `.env` templates: `.env.example` in the
  repository, and the `.env` block on Docker Hub and on [[Deploy without Git]].
- If you paste only the compose file into a Docker UI and set no `POSTGRES_MAJOR`, you get 16.
- The app now refuses to set up an empty database on an install that was used before. This
  catches a database folder that went missing. See
  [If the app refuses to start](#if-the-app-refuses-to-start).
- On a PostgreSQL 16 install, admins see a notice on the Dashboard: "The database server runs
  PostgreSQL 16, which is supported until ...". You can dismiss it. It then stays hidden in
  that browser only: another browser, or clearing the site data, shows it again. It is
  information only.

To see which version you run, open **Settings → Database Backup**. The panel shows a line
such as `Database server: PostgreSQL 16.x`.

If your app uses a PostgreSQL server of your own through `DATABASE_URL`, this page's steps do
not apply. Upgrade that server the way you normally would; the app's backups work against
PostgreSQL 16, 17 and 18.

---

## Before you start

These points apply to every route. Run every command on this page from the folder that holds
your `docker-compose.yml` and `.env`. The commands are written for bash. If your shell is fish,
type `bash` first and run them there.

1. **Run an app version that knows both PostgreSQL versions.** Open
   **Settings → Database Backup**. If it shows the line `Database server: PostgreSQL ...`, the
   app is new enough. If the line is missing, update the app first (see
   [Stop, Update, Remove](Home#stop-update-remove)). Version 0.9.134 and older do not have it.
2. **Use a compose file with the new `db` lines.** Your `docker-compose.yml` needs these two
   lines in the `db` service. Check with:

   ```bash
   grep -n 'postgres:\|PGDATA' docker-compose.yml
   ```

   You should see both of these:

   ```text
   image: postgres:${POSTGRES_MAJOR:-16}-alpine
   - PGDATA=/var/lib/postgresql/data
   ```

   A clone gets them with `git pull`. A two-file install copies them from the compose block
   on [[Deploy without Git]]. The `PGDATA` line matters: PostgreSQL 18 looks for its data in a
   different place by default, and this line keeps it in `./.data/pgdata`, the folder your
   compose file mounts.
3. **Keep `MASTER_KEY` the same.** It decrypts the provider keys stored in the database.
4. **Check the free disk space.** Keep at least 2.5 times the database size free on the disk
   that holds `./.data`: the old data stays while the backup and the new database are written.
   The script checks again after the backup. If the backup is large, keep about twice the
   database size plus twice the backup size free.

   ```bash
   docker compose exec -T db sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Atc "SELECT pg_size_pretty(pg_database_size(current_database()))"'
   df -h .
   ```

   The first command prints the database size, for example `45 MB`. The second shows the free
   space in its `Avail` column.
5. **Download a backup.** In **Settings → Database Backup**, create a backup, download it, and
   press **Copy signature** on its row so you have the signature too. Keep both off the
   server. It is an extra copy, whatever route you take.
6. **Plan a stop.** The app is down while the data is copied. How long depends on the size of
   the database: a bigger database takes longer to back up and to restore. Pick a quiet time.
7. **Know what going back costs.** Going back to 16 later is possible, but it turns the clock
   back: the database returns to the moment of the pre-upgrade backup, and everything recorded
   after the upgrade (request logs, usage, config changes) is lost. Every route keeps the old
   data or the pre-upgrade backup so that you can go back. See
   [Going back to PostgreSQL 16](#going-back-to-postgresql-16).

---

## The template trap

> [!WARNING]
> Never copy a fresh `.env` template over the `.env` of an install that already runs. The
> templates now contain `POSTGRES_MAJOR=18`.

That means:

- a clone that runs `cp .env.example .env` again;
- a two-file install that copies the `.env` block from Docker Hub or [[Deploy without Git]]
  again.

The install then asks for PostgreSQL 18, but its data folder still holds PostgreSQL 16 data.
PostgreSQL refuses to start (`docker compose logs db` shows "database files are incompatible
with server"), and `docker compose up -d` ends with "dependency failed to start".
`docker compose ps` shows `db` as `Restarting`. If the app was already running it stays up, but
it cannot reach its database and the dashboard shows errors. **No data is lost.**

First check that you did not upgrade from the dashboard before:

```bash
ls .data
```

If it lists a folder such as `pgdata18` next to `pgdata`, and you did not go back to 16 after
that upgrade, you upgraded with [Route 3](#route-3-dashboard-only) and your live data is in that
folder. Do **not** delete the
line then: your compose file's `db` volume line points at the old PostgreSQL 16 folder. Change
it back to the folder you upgraded into (for example `- ./.data/pgdata18:/var/lib/postgresql/data`)
and run `docker compose up -d`.

Otherwise, delete the line and start again:

```bash
sed -i -E '/^[[:space:]]*(export[[:space:]]+)?POSTGRES_MAJOR[[:space:]]*[=:]/d' .env
docker compose up -d
```

The `sed` line deletes the `POSTGRES_MAJOR` line from `.env`, in each form Docker Compose reads
(`POSTGRES_MAJOR=18`, `export POSTGRES_MAJOR=18`, `POSTGRES_MAJOR: 18`); deleting it in an editor
does the same. `docker compose ps` then shows both services running.

If you copied the whole template, and not only that line, your own values are gone as well.
Put back `MASTER_KEY`, `POSTGRES_PASSWORD` and every other value from your old `.env` (or its
backup) before you start. Do not make up new ones: a new `MASTER_KEY` cannot decrypt the
provider keys already stored, and a new `POSTGRES_PASSWORD` does not match the one the
database was created with.

To move to 18 for real, follow one of the routes below.

---

## Route 1: the upgrade script

For installs made with `git clone`. The script ships in the repository as
`scripts/pg-upgrade.sh`. It does the same work as [Route 2](#route-2-by-hand), checks more on
the way, and prints the way back at every point where it can stop.

It works with the standard setup only: the bundled `db` service with its data in the folder
`./.data/pgdata`. For a named volume, see [Named volumes](#named-volumes). For a database
server of your own (`DATABASE_URL`), this page does not apply.

### What you need

- **The latest version.** Update first (see [Stop, Update, Remove](Home#stop-update-remove)),
  so that the script, the compose file and the app are all current. Then check the points in
  [Before you start](#before-you-start).
- **A Linux host with current tools:** bash 4.4 or later, GNU coreutils 8.24 or later and
  `flock` (from util-linux). Every current Linux distribution has them. macOS does not (its
  bash is too old): there, use [Route 2](#route-2-by-hand).
- **No sudo.** Run the script as the user who owns `.env` and the install folder, and who may
  run `docker`. The database folder belongs to the database's user (uid 70), so the script
  never touches it directly: it renames and copies folders through short-lived
  `postgres:16-alpine` containers. If it ever asks you to delete a folder, it prints a
  `docker run ...` command for that too.
- **The same compose settings as the running stack.** If you start the stack with
  `COMPOSE_FILE`, `COMPOSE_PROJECT_NAME` or `COMPOSE_PROFILES` set in your shell, run the
  script with the same values. Every compose command it prints then carries them, as in
  `env COMPOSE_FILE=docker-compose.yml:extra.yml docker compose up -d`, so the command also
  works later, in a terminal where the variable is not set. This page writes the short form,
  `docker compose ...`. The script does not know about a `-p` or `-f` option you type by
  hand: use the variables, or `.env`, instead.
- **A terminal you can keep open.** On a server you reach over SSH, start `tmux` or `screen`
  first. If the connection drops in the middle, the run stops and the app stays down until you
  run the commands the script printed (they are also in its log). The script warns you when
  you are on SSH outside `tmux` or `screen`.

### First, run the checks

Go to the folder that holds `docker-compose.yml`, `.env` and `.data`, and run the checks only:

```bash
cd /path/to/model-hotel
scripts/pg-upgrade.sh --check
```

`--check` changes nothing and does not stop the app. It prints one line per check
(`Guard 1` to `Guard 7`). When every check passes, it ends with
`All checks passed. Nothing was changed.` The plan is printed by the real run, before it asks.

When a check fails, the script stops at once. It prints `REFUSED at Guard N:` (or
`REFUSED at the final checks:`), the reason, what to do, and `Nothing was changed.` For
example:

```text
REFUSED at Guard 4: Found .data/pgdata-pg16, the 16 data kept by an earlier upgrade. This script never overwrites it.
  First open the dashboard and make sure it shows your data: then .data/pgdata is your current database.
  Then, if you are sure you no longer need the kept folder, delete it and run this script again:
    docker run --rm --mount type=bind,src=<your folder>/.data,dst=/d postgres:16-alpine rm -rf /d/pgdata-pg16

Nothing was changed.
```

`<your folder>` stands for the full path of your install folder; the script prints the real
one. Fix what it names and run `--check` again until it passes.

### What the checks refuse

Every refusal below changes nothing. The app keeps running.

**The host and the folder**

- `this script needs bash 4.4 or later`, or `This host lacks tools the script needs: GNU
  coreutils 8.24 or later ... and flock (util-linux)`: the host is too old. Run the script on
  a current Linux host, or use [Route 2](#route-2-by-hand).
- `docker is not installed or not on PATH`: install Docker with the compose plugin.
- `Another run of this script is going on in <your folder>` (or `with the data folder
  <folder>`, when another install folder reaches the same data): only one run at a time. Wait
  until the other one has finished. If you stopped one, wait until it has really exited.
  There is no lock file to delete.
- `There is no compose file in <your folder>`: you are in the wrong folder. `cd` to the folder
  that holds `docker-compose.yml`.
- `The folder path ... contains a character this script cannot pass to Docker safely`: the
  path holds one of `, " \ < > &`. Move the install to a plain path, or use Route 2.
- `POSTGRES_MAJOR is set in your shell`: a value set in your shell overrides `.env`. Run
  `unset POSTGRES_MAJOR` (and remove it from your shell profile).
- `COMPOSE_ENV_FILES is set`: unset it and keep your settings in `.env`.
- `COMPOSE_DISABLE_ENV_FILE is set`: with it, `docker compose` does not read `.env`, the file
  in which the script sets the PostgreSQL version. Unset it.
- `COMPOSE_FILE is set in your shell to a value that this script cannot print safely` (or the
  same for `COMPOSE_PROJECT_NAME`, `COMPOSE_PROFILES` or `COMPOSE_PATH_SEPARATOR`): the value
  holds a character such as a quote or a `$`. Put the variable in `.env` instead, where
  `docker compose` reads it too, and unset it in the shell.
- `The container <name> also uses the data folder .data/pgdata, and it is not the db container
  of this compose project`: another running container of your stack has the database folder
  mounted (a second service you added, the leftover of a renamed service, a
  `docker compose run`). The script stops only the app and the database. Stop that container,
  or take the folder out of that service, then run the script again.
- `The container <name> has the folder .data, which holds the database files in .data/pgdata,
  mounted writable`: a running container other than the app and the database (a backup tool,
  a file browser) has the whole `.data` folder and could change the database files while the
  script copies and moves them. Stop it, or make its mount read-only (`:ro`), then run the
  script again. The script does not look at mounts of folders above `.data`, such as `/` or
  your home folder: keep such tools away from `.data/pgdata` during the upgrade yourself.
- `The container <name> uses the data folder .data/pgdata, but it is not part of the compose
  project this run reads`: the stack was started under another project name than the one the
  script sees, for example with `docker compose -p <name>`, or with `COMPOSE_PROJECT_NAME`
  set in a shell while this one lacks it (`sudo` drops such variables). It can also be a
  stack started from another path to the same folder, such as a symbolic link, with a compose
  file that has no `name:` line: its project is then named after that path. Going on would
  start a second database server on the same files. Run the script with the same
  `COMPOSE_PROJECT_NAME` and `COMPOSE_FILE` the stack was started with, or put them in
  `.env`. If the container is a leftover that nothing uses, remove it with the printed
  `docker rm` command.
- `docker compose config failed`: the compose files or `.env` have an error. Fix them until
  `docker compose config` works.
- `A container named <project>-pgup-<name> is left from an earlier run`: a helper container
  from a run that was cut off. If no other run is going on, remove it with the `docker rm -f -v
  ...` command the script prints.

**The database setup**

- `DATABASE_URL is set for the app`, or `POSTGRES_HOST for the app is ..., not "db"`: the app
  uses another database server. The script only handles the bundled `db` service.
- `The app and the db service do not agree on POSTGRES_USER` (or `POSTGRES_DB`): give both the
  same value, check that the app works, then run the script again.
- `.data/pgdata is a symbolic link`, or `.data/pgdata is a separate mount (another disk)`: the
  script can only rename a plain folder. Use [Route 2](#route-2-by-hand).
- `.data/pgdata/pg_wal is a symbolic link`, or `The db service asks for a write-ahead log
  outside the data folder`: your `db` service keeps PostgreSQL's write-ahead log in a folder of
  its own (`POSTGRES_INITDB_WALDIR`, or `--waldir` or `-X` in `POSTGRES_INITDB_ARGS`). The
  compose file of Model Hotel does not do that; you added it. The script only handles a
  database that is whole inside `.data/pgdata`. Use [Route 2](#route-2-by-hand) and read its
  note on this first.
- `.data/pgdata/pg_tblspc is not empty`: someone created a tablespace on this server, so some
  tables are kept outside the data folder. Use [Route 2](#route-2-by-hand) and read its note
  on data outside the data folder first.
- `The db service sets user: ...`: an override runs the `db` container as another user than
  the PostgreSQL image's own. The script builds the new database as the image's user, and the
  `db` container could then not open it. Use [Route 2](#route-2-by-hand).
- `The db service mounts something inside the data folder (...)`: an override mounts a folder,
  a volume or a tmpfs at a path below `/var/lib/postgresql/data`. The script builds the new
  database without that mount. Use [Route 2](#route-2-by-hand); for a mount at `pg_wal`, read
  its note on data outside the data folder first.
- `The database in .data/pgdata is already PostgreSQL 18. There is nothing to upgrade.`: you
  are done. It prints the commands that make sure the install runs on 18.
- `There is no PostgreSQL database in <your folder>/.data/pgdata`: you are in the wrong folder,
  or the data lives in a named volume (see [Named volumes](#named-volumes)).
- `.data/pgdata is missing, but folders an earlier run of this script keeps are there`: an
  earlier run stopped while it renamed folders. It lists each folder it found with the
  commands to put it back in place. Pick one, run its commands, then run the script again.
- `The database in .data/pgdata is PostgreSQL <version>. This script only moves between 16
  and 18.`: use Route 2.

**Leftovers from an earlier run**

- `Found .data/pgdata-pg16, the 16 data kept by an earlier upgrade.`: you upgraded before and
  went back. First open the dashboard and check that it shows your data. Only then delete the
  old folder with the command the script prints, and only when you are sure you no longer
  need it.
- `Found .data/pgdata-18.new, left by an earlier run that did not finish.`: first open the
  dashboard and check that it shows your data. Then delete the folder with the command the
  script prints.
- `Found both .data/pgdata-pg16 and .data/pgdata-18.new.`: an earlier upgrade stopped while it
  renamed the folders. **Do not delete anything.** If the dashboard does not open, or shows
  none of your data, `.data/pgdata` is a new, empty database and your data is in the two kept
  folders. Run the commands the script prints: they stop the app and the database and rename
  the empty folder to `.data/pgdata-empty`. Then run the script again: it prints the commands
  that put one of the kept folders back in place. Delete `.data/pgdata-empty` only once the
  app runs on your data again.

**The compose file**

- `With POSTGRES_MAJOR=18 the db service would run image ..., not postgres:18-alpine` (or the
  same for 16), `The db service does not set PGDATA=/var/lib/postgresql/data`, or `The db data
  folder is ..., not <your folder>/.data/pgdata`: your compose file is not the current one, or
  a `docker-compose.override.yml` changes the `db` service. See
  [Before you start](#before-you-start), point 2.
- `A service in the compose files reads .env with env_file:`: changing `POSTGRES_MAJOR` would
  then also change that service's settings. In `docker-compose.override.yml`, list the
  variables that service needs under `environment:` instead of `env_file: .env`, check that
  the app works, then run the script again.
- `The db data is on a volume mount ... not a bind mount of ./.data/pgdata`: the data is in a
  named volume. See [Named volumes](#named-volumes).

**The app image**

- `The app image has no PostgreSQL 18 client, so it is version 0.9.134 or older`: update the
  app first (`docker compose pull app`, or `docker compose build app` for a source build),
  start it with `docker compose up -d`, check that it works, then run the script again.
- `Could not run the app image ... to check it`: the image is not on this host. Pull or build
  it as above.

**The final checks**

- `.env in <your folder> is missing, a symlink, or not writable by you`: the script must write
  `POSTGRES_MAJOR=18` into `.env`. Run it as the user who owns `.env` and the folder. If your
  settings live somewhere else, create an empty `.env` with `touch .env`.
- `Could not prepare the .env change`: `.env` has unusual syntax around `POSTGRES_MAJOR`. Make
  it one plain line, or remove it.
- `Could not download postgres:16-alpine` (or `postgres:18-alpine`): check the host's internet
  connection.

### Then run the upgrade

```bash
scripts/pg-upgrade.sh
```

It runs the same checks again, then prints its plan:

```text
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
```

Then it asks `Type yes to start:`. Type `yes` and press Enter. Any other answer stops the run
with `You did not type yes.`, and nothing changes.

To answer in advance, run `scripts/pg-upgrade.sh --yes`. Without a terminal (for example from
a scheduled job or another script) the script cannot ask, so it refuses unless you give
`--yes`: `This is not a terminal, so the script cannot ask before it stops the app.`

While it runs, it prints one line per step with the time, such as
`==> [14:02:11] Step 11: reading the whole dump back; checksum; second copy`.

### How long the app is down

The app is down from step 8 until the end of step 17. How long that takes depends on the size
of your database. Most of the time goes into four steps: the dump (step 10), reading it back
and making the second copy (step 11), the restore into PostgreSQL 18 (step 13), and the three
fingerprints (steps 10, 14 and 17), which read every row. A small database takes seconds.
The timestamps on each step line show you how far it is.

### The backup it makes

Before it changes anything, the script backs up the PostgreSQL 16 database:

- **The dump:** `.data/backups/backup_<date>_<time>_pre-pg18.dump`. The date and time are in
  UTC. This is the folder where the app keeps its own backups too.
- **A second copy:** the same file in `.data/pg-upgrade/`.
- **The checksum:** `.data/pg-upgrade/backup_<date>_<time>_pre-pg18.dump.sha256`. A checksum
  is a long number computed from the file's bytes. If even one byte of a copy changes later,
  its number no longer matches. The script checks both copies against it before it uses
  one. During the upgrade both must match: a copy that went bad within minutes stops the run
  before anything is swapped, because it points at a failing disk. In a rollback, maybe months
  later, the script says which copy is damaged and uses the one that still matches.
- **The fingerprint:** `.data/pg-upgrade/backup_<date>_<time>_pre-pg18.dump.fingerprint`. For
  every table, it records the number of rows and a summary computed from the content of every
  row, plus the position of every counter (sequence) and the list of migrations. Two
  databases with the same fingerprint hold the same rows with the same content, not only the
  same number of rows.

The script compares the fingerprint of the new PostgreSQL 18 database with the old one twice:
before the folders are swapped (step 14), and once more on the running server before the app
starts (step 17). Any difference stops the run.

### When it is done

The last lines look like this (`<your folder>` is your install folder):

```text
==> [hh:mm:ss] Step 18: done

PostgreSQL is now 18. This is also in <your folder>/.data/pg-upgrade/ROLLBACK.txt:

Model Hotel: PostgreSQL upgrade from 16 to 18, started <date and time>
Pre-upgrade dump: <your folder>/.data/backups/backup_<date>_<time>_pre-pg18.dump
Second copy of it: <your folder>/.data/pg-upgrade/backup_<date>_<time>_pre-pg18.dump
Its SHA-256 checksum: <your folder>/.data/pg-upgrade/backup_<date>_<time>_pre-pg18.dump.sha256
Kept until you delete them by hand: <your folder>/.data/pgdata-pg16 (the 16 data) and both copies of the dump.
Do not run an app image of version 0.9.134 or older on this database from now on: it cannot
back up PostgreSQL 18, and its backups would fail with only a log line.
Settings changed inside PostgreSQL itself (ALTER SYSTEM, ALTER DATABASE ... SET, ALTER ROLE
... SET, or edits of postgresql.conf or pg_hba.conf in the data folder) are not carried
over: the 18 database starts with its defaults. The old files are in <your folder>/.data/pgdata-pg16.

To go back to PostgreSQL 16, run:
    cd <your folder> && scripts/pg-upgrade.sh --rollback
```

If you changed settings on the old server with `ALTER SYSTEM`, one more line names them:
`Set with ALTER SYSTEM on the 16 server, so set them again if you still need them: ...`.
Most installs never did, and see no such line.

After that come the same steps by hand, the commands for a swap that was cut off half way,
and the name of the log file. The app is running again on PostgreSQL 18. Open **Settings →
Database Backup**: it shows `Database server: PostgreSQL 18.x`. Make a first backup there.

### What it leaves on disk

The script never deletes your data. After a successful run you have:

- `.data/pgdata`: the new PostgreSQL 18 database, in use.
- `.data/pgdata-pg16`: the PostgreSQL 16 data as it was just before the upgrade. It is your
  fastest way back.
- `.data/backups/backup_<date>_<time>_pre-pg18.dump`: the pre-upgrade dump.
- In `.data/pg-upgrade/`:
  - `backup_<date>_<time>_pre-pg18.dump`, its `.sha256` and its `.fingerprint`: the second
    copy, the checksum and the fingerprint described above;
  - `before.txt` and `after.txt`: the fingerprints of the 16 and the new 18 database;
  - `ROLLBACK.txt`: what the script printed at the end, with the way back;
  - `last-upgrade.txt` and `upgrade-<number>.txt`: the record of this upgrade, which a
    rollback reads to find the right backup;
  - `upgrade-<date>-<time>.log`: everything the run printed.
- `.env` now says `POSTGRES_MAJOR=18`.

The files in `.data/pg-upgrade/` can be read only by their owner. The dump holds everything in
the database, including user accounts and encrypted provider keys: treat it as sensitive.

Keep `.data/pgdata-pg16` and both copies of the dump for as long as you might want to go back.
When you are sure, delete the old folder through a container (no sudo needed), from the
install folder:

```bash
docker run --rm --mount type=bind,src="$PWD/.data",dst=/d postgres:16-alpine rm -rf /d/pgdata-pg16
```

Check the name twice before you press Enter: `.data/pgdata`, without `-pg16`, is your live
database. Each switch between 16 and 18 can also leave a small unnamed Docker volume behind;
see [Unnamed volumes after an upgrade](#unnamed-volumes-after-an-upgrade).

### Exit codes

The script's exit code says what happened to your data:

| Code | Meaning |
|------|---------|
| `0` | Done. With `--check`: every check passed. |
| `1` | Refused before anything was changed. The app was not stopped. |
| `2` | Stopped after the app was stopped, before any folder was renamed. Your data in `.data/pgdata` is untouched. The app stays down until you run the commands the script printed. |
| `3` | Stopped at or after the swap of the data folders. Nothing was deleted: both data folders are there. Follow the commands the script printed. |
| `64` | Wrong options. Nothing ran. |

### If it stops before the swap (exit 2)

From step 8 until the folders are swapped, a problem stops the run with a line such as:

```text
STOPPED at Step 9: Another program is connected to the database server (psql from inside the db container). A change it makes during the upgrade could be lost.
  Stop that program (anything other than the Model Hotel app that uses this database server), then run this script again.

Your PostgreSQL 16 data in .data/pgdata was not changed. To bring the deployment back:
    cd <your folder> && docker compose up -d
```

The script may take a few minutes to print these last lines when Docker itself hangs: it ends
each of its closing Docker calls after 90 seconds, and Ctrl-C is off while it tidies up.

Run the commands it printed to start the app again on PostgreSQL 16, fix what it named, and
run the script again later. Each printed command goes to your install folder by itself
(`cd <your folder> && ...`), so it does the same from any folder and in a terminal you open
later. Run them one by one, in the order printed, and stop at the first that fails. If the run got as far as step 12, it also prints a command to
delete the unfinished `.data/pgdata-18.new` folder; run that too, or the next run refuses.

If it also prints `Could not delete the unfinished dump .data/backups/....partial; delete it by
hand.`, delete that one file (its name ends in `.partial`). It is not a usable backup.

If a command fails in a way the script did not expect, the line reads
`STOPPED at Step N: a command failed unexpectedly (status N, line N of the script). The
messages above say why.` If you press Ctrl-C, it reads `Interrupted at Step N.` Both print the
same way back. The commands it prints are safe to paste as a block: each one checks the
folder it is about to touch first, and a line that does not fit the folders as they are
refuses with a short message (`Nothing was moved: ...`, `.env not changed: ...` or
`Not started: ...`) and changes nothing. A command that renames a data folder also
refuses while a database server still runs on it: `Nothing was moved: PostgreSQL is running
on .data/pgdata, or crashed there.` That means the `stop` line before it did not stop the
database. If you see such a refusal, stop and read the lines above it before you run
anything else.

Common stops before the swap:

- **Step 9, another program is connected.** With the app stopped, nothing else may use the
  database server (also not another database on it, such as `postgres`), or a change it makes
  could be missing from the backup. The script waits up to 15
  seconds, then names the program and where it connects from. Stop that program (an admin
  tool, a sidecar from an override, a tool on a published port), then run the script again.
- **Step 9 or 11, not enough free space.** Before the backup it needs 2.5 times the database
  size free (`Not enough free space: ... MB needed ...`). After the backup it checks again and
  needs twice the database size plus the size of the backup (`Not enough free space left for a
  second copy of the dump and the new database.`). Free up space on the disk that holds
  `.data`, bring the app back with the printed commands, then run the script again.
- **Step 10, the database kept changing.** The script notes the state of the database just
  before the dump, and checks on the stopped data that nothing was written since. When
  something was, it says `The 16 database changed while it was dumped`, throws that dump
  away, starts the database once more, gives PostgreSQL's own background maintenance
  (autovacuum) a minute to start again and finish, and dumps the database again. That is
  normal now and then: autovacuum writes too. While autovacuum is at work the script waits
  for it, up to ten minutes (`Waiting for the 16 database to become idle`). It stops with
  `The 16 database kept changing while it should be idle` after three such rounds, or with
  `The 16 database did not become idle within ten minutes`. Your 16 data is untouched. Bring
  the app back with the printed commands, make sure nothing but the app uses the database
  server (also not another database on it), wait a few minutes, then run the script again.
- **Step 11 or 13, a copy of the dump went bad.** `The copy of the dump in ... does not match
  the checksum taken minutes ago (damaged or changed). The upgrade goes on only with both
  copies intact.` A file that changes by itself within minutes points at a failing disk, or
  at another program that writes into `.data`. Your 16 data is untouched. Bring the app back
  with the printed commands and find the cause before you try again.
- **Step 9, other databases.** `The server also holds other databases (...)`, or `The default
  database "postgres" on this server holds tables or other objects of yours`: the script moves
  only the Model Hotel database, so anything else on the server would be left behind. Move it
  elsewhere first, or use Route 2 and back up the other database yourself as well.
- **Step 9, a default database is closed.** `A default database of this server does not accept
  connections (postgres)`: someone ran `ALTER DATABASE ... ALLOW_CONNECTIONS false` on
  `postgres` or `template1`. The script looks into both for things of yours, and it cannot
  look into a closed one. Open it again (`ALTER DATABASE postgres ALLOW_CONNECTIONS true`) and
  run the script again. PostgreSQL 18 starts with both open: close it there again if you want.
- **Step 9, replication.** `This server takes part in replication (...)`: a standby server, or
  a tool that reads this server's changes, is attached through a replication slot or a
  replication connection, or a subscription feeds this server from another one. The
  PostgreSQL 18 database is a new one, so none of that would follow. Remove the standby, the
  tool or the subscription, drop its slot (`SELECT pg_drop_replication_slot('<name>')`), and
  set it up again on PostgreSQL 18 after the upgrade.
- **Step 10, a replication slot appeared.** `A replication slot was created on the 16
  database while this script dumped it`: the same as above, but the slot was made during the
  dump, after the checks. Start the deployment again with the printed commands, drop the slot,
  and run the script again.
- **Step 9, other roles.** `The server has other roles (...)`: someone created database roles
  on this server besides the one Model Hotel uses. The script does not carry roles over. Use
  Route 2 and read its note on extra roles first.
- **Step 14, the fingerprints differ.** `The new 18 database differs from the 16 one`. Nothing
  was swapped. `.data/pgdata-18.new` is kept for inspection. Bring the app back with the
  printed commands. The lines above the stop, and the log file, show which tables differ.
  Find out why before you try again.
- **Step 15, the folders were not swapped.** `Did not swap the data folders: one was not in
  the expected state ... Both folders are as they were.` The usual cause is a PostgreSQL that
  crashed earlier and was never stopped cleanly. Start it once and stop it cleanly
  (`docker compose up -d db`, then `docker compose stop -t 300 db`), bring the app back with the
  printed commands, then run the script again.

- **Step 15, the folders were swapped, but the helper did not end cleanly.** `The data folders
  were swapped, but the helper that renamed them ended with status ...`. Both renames are
  done and nothing was deleted, but the small container that did them was killed or lost
  before it reported back. Check that the disk is healthy and what Docker logged, then use
  the printed commands to go on with 18 or to go back to 16 (next section).

### If it stops at or after the swap (exit 3)

Once the folders have been swapped, the new folder is in place. The script still deletes
nothing. It prints where each folder is and the exact commands for both ways:

```text
The run stopped after the data folders were swapped. Nothing was deleted: the
PostgreSQL 18 data is in .data/pgdata, the 16 data in .data/pgdata-pg16. To go on with 18:
```

followed by the commands to go on with 18, and then the commands `To go back to the
PostgreSQL 16 data instead`. Pick one and run its commands as printed.

If the check at step 17 failed, the text says the data `did NOT pass the check`, that the app
was not started, and `Do not start it on this data before you know why.` It then lists the
way back to the 16 data first.

If the script says `POSTGRES_MAJOR=18 is set in .env, but the change could not be written to
disk`, the folders are swapped and `.env` names 18, but the host could not confirm that the
`.env` change is safe on disk. After a power loss the old `.env` could come back, and
PostgreSQL 16 would then be started on the 18 data. Check that the disk is healthy, then use
the printed commands to go on with 18 or to go back to 16.

If the swap itself was cut off, `.data/pgdata` may be missing: the script says `The swap
stopped half way: .data/pgdata is missing.` and offers both folders, each with its
commands. If the script could not even read the folders, it says so, tells you not to start
the deployment yet, and prints a command that lists them.

The same commands are in `.data/pg-upgrade/ROLLBACK.txt`, written just before the swap. If
your terminal closed and you lost the output, open that file, or the run's log in
`.data/pg-upgrade/`. Do not delete any `pgdata` folder until the app runs again and you have
checked your data.

To go back later, see [Going back to PostgreSQL 16](#going-back-to-postgresql-16).

---

## Route 2: by hand

For installs without the repository, such as a two-file install, and for anyone who prefers to
see each step. Every step ends with a check. If a check does not show what it should, stop
there. Until step 6 your PostgreSQL 16 data is untouched and `docker compose up -d` brings the
app back. From step 6 on, see [Going back to PostgreSQL 16](#going-back-to-postgresql-16).

**Data outside the data folder.** Skip this note unless you changed the `db` service to keep
the write-ahead log in a folder of its own (`POSTGRES_INITDB_WALDIR`, or `--waldir` in
`POSTGRES_INITDB_ARGS`, with a mount for it), or created a tablespace. That folder belongs
to the PostgreSQL 16 data: 16 cannot start without it, and 18 cannot use it. Before step 7,
point the mount at a new, empty folder for PostgreSQL 18, and leave the old folder exactly
as it is. For a tablespace, create it again on PostgreSQL 18, at a new, empty location,
before the restore in step 8. If you go back to 16 by swapping the old data folder back,
point the mount back at the old folder first.

**Extra roles.** Skip this note unless you created database roles of your own (for a
reporting tool, for example). The backup of step 2 holds the Model Hotel database, not the
roles of the server. Create each of your roles again on PostgreSQL 18 before the restore in
step 8, or the restore stops at the first right it has to grant to a role that is not there.

**A standby server, a replication slot or a subscription.** Skip this note unless you set up
replication from or to this database server. The PostgreSQL 18 database is a new one: a
standby or a slot of the old server does not follow it, and a subscription comes back switched
off. Remove it before step 1 and set it up again after step 10.

**1. Stop the app.** The database keeps running.

```bash
docker compose stop app
docker compose ps
```

`docker compose ps` lists `db` and not `app`.

Then make sure that nothing else is connected to the database server. A reporting tool, a
`psql` window or a second app that stays connected can change a row while the backup runs, and
that change would be in neither the backup nor the new database:

```bash
docker compose exec -T db sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -v ON_ERROR_STOP=1' <<'SQL'
SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid();
SQL
```

It prints `0`. It counts the sessions on every database of the server, not only on Model
Hotel's. Any other number means a program is still connected: stop it, then run the check
again. Do not go on while it prints anything but `0`.

**2. Back up the PostgreSQL 16 database.** The backup and the other files this route makes go
in a new folder inside `.data`, next to the rest of the install's data. Keeping them there
means they never end up in an image you build, and a `git clean` does not delete them.

```bash
mkdir -p .data/pg16-backup .data/pg16-backup-copy
```

If `mkdir` says `Permission denied` (`.data` belongs to uid 1000, the app's user), create the
folders as root and make them yours:

```bash
sudo mkdir -p .data/pg16-backup .data/pg16-backup-copy
sudo chown "$(id -u)" .data/pg16-backup .data/pg16-backup-copy
```

Note where PostgreSQL's transaction counter stands. Step 6 reads the counter again, to prove
that nothing changed the database from here on:

```bash
docker compose exec -T db sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -v ON_ERROR_STOP=1' > .data/pg16-backup/xid-before.txt <<'SQL'
SELECT string_agg((x >> 32) || ':' || (x & 4294967295), ' ')
FROM (SELECT unnest(ARRAY[pg_snapshot_xmin(s), pg_snapshot_xmax(s)])::text::bigint AS x FROM pg_current_snapshot() s) t;
SQL
cat .data/pg16-backup/xid-before.txt
```

It prints the same value twice, for example `0:733 0:733`. Two different values mean a change is
still in progress (PostgreSQL's own background maintenance, most likely): wait a few seconds
and run both commands again.

Then make the backup:

```bash
docker compose exec -T db sh -c 'pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" --format=custom --no-password' > .data/pg16-backup/pre-pg18.dump
ls -l .data/pg16-backup/pre-pg18.dump
```

The `-T` keeps the backup file intact. The single quotes let the container fill in your
database user and name from its own settings, so you do not type them. `ls -l` shows a file
bigger than zero bytes. The file holds everything in the database, including user accounts
and encrypted provider keys: treat it as sensitive.

**3. Read the whole backup back.** This proves the file is complete.

```bash
docker compose exec -T db pg_restore -f /dev/null < .data/pg16-backup/pre-pg18.dump && echo BACKUP OK
```

It prints `BACKUP OK` and nothing else. Then check that it holds table data and the
migration list:

```bash
docker compose exec -T db pg_restore --list < .data/pg16-backup/pre-pg18.dump | grep -c 'TABLE DATA'
docker compose exec -T db pg_restore --list < .data/pg16-backup/pre-pg18.dump | grep 'TABLE DATA public schema_migrations'
```

The first prints a number above zero (one per table). The second prints one line.

**4. Keep a second copy and compare checksums.**

```bash
cp .data/pg16-backup/pre-pg18.dump .data/pg16-backup-copy/
sha256sum .data/pg16-backup/pre-pg18.dump .data/pg16-backup-copy/pre-pg18.dump
```

Both lines show the same long number. Write it down. Copying the file to another machine as
well is even better.

**5. Write down what the database holds.** This creates a small query file that counts the
rows of every table and lists the migrations, then saves the result:

```bash
cat > .data/pg16-backup/count-rows.sql <<'SQL'
SELECT table_name || ': ' || (xpath('/row/n/text()', query_to_xml(format('SELECT count(*) AS n FROM public.%I', table_name), false, true, '')))[1]::text
FROM information_schema.tables
WHERE table_schema = 'public' AND table_type = 'BASE TABLE'
ORDER BY table_name;
SELECT 'migration ' || id || ' ' || name || ' ' || coalesce(checksum, '-') FROM schema_migrations ORDER BY id;
SQL
docker compose exec -T db sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -v ON_ERROR_STOP=1' < .data/pg16-backup/count-rows.sql > .data/pg16-backup/counts-16.txt
cat .data/pg16-backup/counts-16.txt
```

It shows one line per table with its row count, then one line per migration.

**6. Stop the database and set its folder aside.** First check that the name is free: `ls .data`
must not show `pgdata-pg16`. If it does, an earlier upgrade left it there. Rename it first
(`mv -T .data/pgdata-pg16 .data/pgdata-pg16-old`), or remove it if you no longer need it (see
step 11). If `mv` says `Directory not empty`, that name is taken: pick another.

Run the check of step 1 once more (the `SELECT count(*) FROM pg_stat_activity ...` command):
it must still print `0`. Then stop the database:

```bash
docker compose stop db
docker compose ps
```

`docker compose ps` must list neither `db` nor `app`. If it still lists one, the stop did not
work: do not go on, a folder must never move under a running database.

Now prove that the backup is current. Read the transaction counter of the stopped database
and compare it with the one from step 2:

```bash
docker compose run --rm --no-deps -T --entrypoint pg_controldata db | grep -E 'cluster state|NextXID'
cat .data/pg16-backup/xid-before.txt
```

The first line must end in `shut down`. The second ends in a value such as `0:733`: it must
be the one `xid-before.txt` holds. Then nothing wrote to the
database between step 2 and the stop, so the backup holds everything. If the value is
higher, something did write (PostgreSQL's background maintenance, or a program you did not
stop) and the backup may lack that change: start the database again with
`docker compose up -d db`, wait a minute, and repeat from the transaction counter in step 2.
If the first line does not end in `shut down`, the database did not stop cleanly: start it
again the same way, and stop it once more.

Then set the folder aside:

```bash
mv -T .data/pgdata .data/pgdata-pg16
ls .data
```

`ls` shows `pgdata-pg16` and no `pgdata`. The `-T` makes `mv` refuse with
`Directory not empty` when the new name is already taken. Without it, `mv` would quietly move
the folder inside the other one. The folder belongs to the database's user inside the
container (uid 70) and `.data` to the app's (uid 1000). If `mv` says `Permission denied`, run
it as root (`sudo mv -T .data/pgdata .data/pgdata-pg16`), or without sudo through a one-off
container. On macOS, `mv` has no `-T` (it says `illegal option`): use the container too.

```bash
docker run --rm -v "$PWD/.data:/d" alpine mv -T /d/pgdata /d/pgdata-pg16
```

> [!IMPORTANT]
> Never delete `.data/pgdata-pg16` until you have checked the new database. It is your way
> back.

**7. Switch to PostgreSQL 18 and start the empty server.** First see whether `.env` already
has the line:

```bash
grep -n POSTGRES_MAJOR .env
```

If it prints a line, change it to `POSTGRES_MAJOR=18` in an editor. If it prints nothing, add
it:

```bash
printf '\nPOSTGRES_MAJOR=18\n' >> .env
```

Then start only the database. Docker creates a new, empty `./.data/pgdata` folder (or uses
the new, empty volume) for it:

```bash
docker compose up -d db
docker compose logs db | grep 'PostgreSQL init process complete'
```

The second command prints one line once the new server has finished setting itself up. If it
prints nothing, wait a few seconds and run it again. Then check the version:

```bash
docker compose exec -T db sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Atc "SHOW server_version"'
```

It prints a version that starts with `18.`. If it prints an error instead, the server is
still starting: wait a few seconds and run it again. If the version starts with `16.`, your
compose file lacks the new image line (see [Before you start](#before-you-start), point 2):
stop here and go back as in
[By hand: swap the old folder back](#by-hand-swap-the-old-folder-back).

**8. Restore the backup into PostgreSQL 18.**

```bash
docker compose exec -T db sh -c 'pg_restore -U "$POSTGRES_USER" -d "$POSTGRES_DB" --exit-on-error --single-transaction --no-password' < .data/pg16-backup/pre-pg18.dump && echo RESTORE OK
```

It prints `RESTORE OK`. The restore runs as one transaction: if it prints an error instead,
nothing was restored. Then do not start the app. Your 16 data is safe in `.data/pgdata-pg16`:
go back as in [By hand: swap the old folder back](#by-hand-swap-the-old-folder-back).

When it printed `RESTORE OK`, refresh the statistics PostgreSQL uses to plan queries (a restore
does not carry them over):

```bash
docker compose exec -T db sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c ANALYZE'
```

It prints `ANALYZE`.

**9. Compare the new database with the old one.**

```bash
docker compose exec -T db sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -v ON_ERROR_STOP=1' < .data/pg16-backup/count-rows.sql > .data/pg16-backup/counts-18.txt
diff .data/pg16-backup/counts-16.txt .data/pg16-backup/counts-18.txt && echo COUNTS MATCH
```

It prints `COUNTS MATCH`. If it prints differences instead, do not start the app: go back as
described in [Going back to PostgreSQL 16](#going-back-to-postgresql-16).

Matching counts show that every table and every row arrived. They cannot show a row that
changed while the backup ran, with the count staying the same. The checks in steps 1, 2 and 6
rule that out: nothing else was connected, and the transaction counter did not move.

**10. Start the app.**

```bash
docker compose up -d
docker compose logs app | tail -n 20
```

The log shows a normal start, with no error. Open the dashboard: **Settings → Database
Backup** shows `Database server: PostgreSQL 18.x`, and your providers, keys and logs are all
there.

**11. Make a first backup on PostgreSQL 18** in **Settings → Database Backup**.

Keep `.data/pg16-backup/pre-pg18.dump`, its copy in `.data/pg16-backup-copy/` and
`.data/pgdata-pg16` for as long as you might want to go back. `.data/pgdata-pg16` belongs to
uid 70, so remove it later with `sudo rm -rf .data/pgdata-pg16`, or without sudo:

```bash
docker run --rm -v "$PWD/.data:/d" alpine rm -rf /d/pgdata-pg16
```

Make a fresh backup first, and check the name twice before you press Enter: `.data/pgdata`,
without `-pg16`, is your live database. If you leave `pgdata-pg16` in place, rename it before
your next upgrade (see step 6).

Two rules from now on: never copy a fresh `.env` template over this `.env` (see
[The template trap](#the-template-trap)), and never run an older app image on this database
(see [Never run an older app image on PostgreSQL 18](#never-run-an-older-app-image-on-postgresql-18)).

---

## Named volumes

Some compose files keep the database in a Docker named volume (a line such as
`- pgdata:/var/lib/postgresql/data` plus a top-level `volumes:` section) instead of the
`./.data/pgdata` folder. Docker cannot rename a volume, so the upgrade uses a new one and
keeps the old one as your way back. The script does not handle this case; do it by hand:

1. Follow [Route 2](#route-2-by-hand) steps 1 to 5.
2. Stop the database as in step 6 of Route 2, with its check before the stop (nothing is
   connected) and its check after it (the transaction counter did not move). Leave out the
   `mv`.
3. In `docker-compose.yml`, point `db` at a new volume. For example, if the old volume is
   called `pgdata`:

   ```yaml
       db:
           # ...
           environment:
               # ...
               - PGDATA=/var/lib/postgresql/data
           volumes:
               - pgdata18:/var/lib/postgresql/data

   volumes:
       pgdata18:
   ```

   Leave the old volume out of the file. Docker keeps it, and `docker compose down -v` can no
   longer remove it by accident. `docker volume ls` still lists it, with the project name in
   front (for example `model-hotel_pgdata`).
4. Follow [Route 2](#route-2-by-hand) step 7 (set `POSTGRES_MAJOR=18`, start the database,
   check the version), then steps 8 to 11.

To go back: point `db` at the old volume again, delete the `POSTGRES_MAJOR` line from `.env`,
and run `docker compose up -d`.

---

## Route 3: dashboard only

For installs where you can only use a Docker UI and have no shell. It is the fallback: routes 1
and 2 check more and have no size limits. You need everything in
[Before you start](#before-you-start), and your compose file needs this line in the `app`
service's `environment:` list (the current compose block on [[Deploy without Git]] has it):

```yaml
            - ALLOW_EMPTY_DATABASE=${ALLOW_EMPTY_DATABASE:-false}
```

Limits, from the app's code:

- The backup file can be at most **100 MB**.
- The upload gets **30 seconds plus one second for every 128 KB** of the file, at most about
  7 minutes with the default `MAX_REQUEST_SIZE`. A connection of about 1 Mbit/s is enough for
  a file of up to 50 MB; a 100 MB file needs about 2 Mbit/s. A slower upload is cut off and
  nothing changes. For example, a 9 MB file gets about 100 seconds. Sent at 100 KB/s, it took
  91 seconds and was restored without trouble.
- The restore itself has to finish within **10 minutes**. It runs as one transaction, so if
  it fails or runs out of time, the database stays as it was.
- `MASTER_KEY` must be the same: it checks the backup's signature and decrypts the provider
  keys.
- You need your **admin token**: the long string the app printed once at its first start, or
  the `ADMIN_TOKEN` you set. A passkey or a password is not enough, because the new, empty
  database has none, and the restore form asks for the token as well. If you do not have the
  token, do not start: use Route 1 or 2.
- On a Front Desk fleet member, read [Fleets (Front Desk)](#fleets-front-desk) first.

Steps:

1. Stop sending traffic to the app. Anything the app records after the backup in the next
   step is not in the backup. In **Settings → Database Backup**, create a backup, download
   it, and press **Copy signature** on its row. Keep the signature with the file. Do not
   rename the file: the signature covers its name too, so a renamed file (for example
   `backup (1).dump`) is refused. Check that the file is under 100 MB; if it is bigger, use
   Route 1 or 2.
2. Straight away, stop the stack.
3. In the compose file, point the database at a new, empty folder. Change
   `- ./.data/pgdata:/var/lib/postgresql/data` to
   `- ./.data/pgdata18:/var/lib/postgresql/data`. The old folder stays as it is: it is your
   way back. Keep this change whenever you update your compose file later: a compose file
   that points at `./.data/pgdata` again starts on your old 16 data (see
   [The template trap](#the-template-trap)).
4. In `.env` (or the UI's environment settings), set `POSTGRES_MAJOR=18` and
   `ALLOW_EMPTY_DATABASE=true`.
5. Start the stack. PostgreSQL 18 starts with an empty database. The app sees that this
   install was used before and sets up the empty database only because of
   `ALLOW_EMPTY_DATABASE=true`; its log shows a warning that starts with
   `startup: ALLOW_EMPTY_DATABASE is set`. Log in with your admin token. Send no traffic yet.
6. In **Settings → Database Backup**, restore the downloaded file: upload it, paste the
   signature, and confirm with your admin token. When the restore is done, the app restarts
   by itself.
7. Set `ALLOW_EMPTY_DATABASE=false` (or delete the line) and redeploy the stack.
8. Check that **Settings → Database Backup** shows `Database server: PostgreSQL 18.x`, and that
   your providers and keys are back.

To go back: stop the stack, change the volume line back to `./.data/pgdata`, delete
`POSTGRES_MAJOR` (or set it to 16), set `ALLOW_EMPTY_DATABASE=false` (or delete it), and start
the stack. The app then runs on your PostgreSQL 16 data as it was at the stop in step 2. If you
have a shell, rename the 18 folder so it is never taken for live data later:

```bash
docker run --rm -v "$PWD/.data:/d" alpine mv -T /d/pgdata18 /d/pgdata18-rolledback
```

---

## If the app refuses to start

If the app does not come up and its log (`docker compose logs app`) shows
`startup: empty database refused`, the full message reads:

```text
refusing to start: the database is empty, but DATA_DIR (/data) holds an admin-token file, so this instance was used before. Likely causes: the PostgreSQL data directory was moved, renamed or not mounted, so a new empty one was created; the volume path or DATABASE_URL points at the wrong database; a PostgreSQL upgrade was left half done; or this instance never finished its first start. Nothing has been written to the database. Point the app at the right database, or finish the upgrade (https://github.com/hugalafutro/model-hotel/wiki/Upgrading-PostgreSQL), and start again. If an empty database is what you want, set ALLOW_EMPTY_DATABASE=true for one start, then remove it and recreate the container (docker compose up -d), because a plain restart keeps the old value
```

What it means: the app keeps a file, `admin-token`, in its data folder (`./.data`). It writes
that file once the database has been set up. If the file is there but the database is empty,
the app is most likely looking at the wrong database, so it stops instead of starting over
with an empty one. Nothing was written to the database. Docker keeps restarting the app and
it refuses each time, so `docker compose ps` may show it as restarting. That is harmless.

What to do:

1. Check that your data is where the compose file says. With the stock file, `ls .data` must
   show `pgdata`. If you moved it aside for an upgrade (for example to `pgdata-pg16`), finish
   the restore of [Route 2](#route-2-by-hand), or go back as in
   [By hand: swap the old folder back](#by-hand-swap-the-old-folder-back). The `pgdata` that
   section sets aside is then the new, empty one.
2. Check the `db` volume line in `docker-compose.yml`, or `DATABASE_URL` if you set one.
3. Only when an empty database is really what you want (step 5 of
   [Route 3](#route-3-dashboard-only), a deliberate fresh start that keeps `.data`, or an
   install that never finished its first start), set `ALLOW_EMPTY_DATABASE=true` for one
   start, then remove it and run `docker compose up -d`. A plain `docker compose restart`
   keeps the old value. Do not leave it set: while it is set, a missing database folder is
   replaced by an empty one again, with only a warning in the log.

A compose file from before this change does not pass `ALLOW_EMPTY_DATABASE` to the app. Add
the line shown in [Route 3](#route-3-dashboard-only) to the `app` service first.

A second message, `startup: database migration refused` with
`the schema_migrations table in this database is not Model Hotel's`, means the database is not
empty, but it belongs to something else: its list of applied schema changes does not hold
Model Hotel's first one next to Model Hotel's tables, or it has tables but no such list at
all. The app changed nothing in it. `DATABASE_URL` or `POSTGRES_DB` names the wrong
database: point it at Model Hotel's own.

---

## Going back to PostgreSQL 16

> [!WARNING]
> Going back turns the clock back. The database returns to the moment of the pre-upgrade
> backup (or, when you swap the old folder back, to the moment the app stopped for the
> upgrade). Everything added since is lost: request logs, usage and budget spend, audit log
> entries, app logs, passkeys enrolled since, and, on an install that is not part of a Front
> Desk fleet, every config change (providers, keys, settings).

> [!IMPORTANT]
> Is this install the **primary** of a Front Desk fleet? Before you go back, pause **Auto-sync**
> (Front Desk → Settings → **Fleet sync wizard**) or make another member the primary. See
> [Fleets (Front Desk)](#fleets-front-desk).

Which way back fits depends on how you upgraded:

- With the script: [With the script](#with-the-script).
- By hand (Route 2): [swap the old folder back](#by-hand-swap-the-old-folder-back) while
  `.data/pgdata-pg16` exists, otherwise
  [restore the pre-upgrade backup](#by-hand-restore-the-pre-upgrade-backup-into-a-fresh-postgresql-16).
- From the dashboard (Route 3): see the "To go back" paragraph at the end of
  [Route 3](#route-3-dashboard-only).
- With a named volume: see the "To go back" paragraph at the end of
  [Named volumes](#named-volumes).

Backups made on PostgreSQL 18 cannot be restored on 16. They stay in the list, but the
dashboard refuses them with a message that the backup "was made by a newer PostgreSQL" and
cannot be restored into the PostgreSQL 16 server. The way back rests on two things the
upgrade kept: the old PostgreSQL 16 data folder and the pre-upgrade backup.

Going back can leave one small unnamed volume per try in `docker volume ls`. It is empty, and
`docker compose down -v` does not remove it. See
[Unnamed volumes after an upgrade](#unnamed-volumes-after-an-upgrade).

### With the script

For installs upgraded with [Route 1](#route-1-the-upgrade-script). The script reads the
record it wrote at the upgrade (`upgrade-<number>.txt` or `last-upgrade.txt` in `.data/pg-upgrade/`),
so it knows which backup belongs to your database.

> [!WARNING]
> A rollback moves the whole database back in time, to the moment the backup was made just
> before the upgrade. It is not an undo of one setting: every request, log line, key, user and
> setting added or changed since that moment is gone afterwards. The PostgreSQL 18 data is
> kept, so you can undo the rollback itself.

**First look at what you would lose.** This changes nothing:

```bash
scripts/pg-upgrade.sh --rollback --check
```

It runs the checks and prints the warning below, a list of what changed per table, and
`All checks passed. Nothing was changed.`

**Two ways back.** The script takes the PostgreSQL 16 data from one of two places:

- **The kept folder (the default).** `.data/pgdata-pg16`, the 16 data as it was just before
  the upgrade. Nothing has to be rebuilt, so this is the fastest. The script uses it only if it
  is the very folder the upgrade set aside, was shut down cleanly, and has not been started
  since.
- **The pre-upgrade dump (`--from-dump`).** The script checks both copies of the dump against
  the checksum, loads one into a new PostgreSQL 16 database in `.data/pgdata-16.new`, and
  compares it with the fingerprint recorded at the upgrade. Any difference stops the run
  before anything is swapped, with the 18 data untouched. It needs free space of twice the
  database size. Ask for it with `scripts/pg-upgrade.sh --rollback --from-dump`. The script
  also takes this way by itself when `.data/pgdata-pg16` no longer exists (for example because
  you deleted it). When you ask for it while `.data/pgdata-pg16` exists, that folder is left
  as it is.

**The warning.** Before it asks anything, the script prints this (with your own date, time
and folder):

```text
PLEASE READ THIS. A rollback puts the database back to how it was at
    <date and time> (<how long ago> ago),
when the backup was made just before the upgrade to PostgreSQL 18.
Everything added or changed since then is lost: requests and their logs, usage and
spend, virtual keys, settings, users, passkeys and every other change.
Backups made on PostgreSQL 18 (in the dashboard or by hand) cannot be loaded into
PostgreSQL 16, so they cannot bring those changes back after the rollback.
The current PostgreSQL 18 data is not deleted: it is kept in .data/pgdata-pg18-rolledback,
so this rollback can itself be undone. The commands are printed at the end.
If this instance is a Front Desk fleet primary, pause auto-sync (or move the primary
role to another member) first, or auto-sync pushes the older settings to every member.

The PostgreSQL 16 data will come from <the kept folder or the pre-upgrade backup>.
```

When the database is running, a list per table follows, read from the live database. For
example:

```text
Changes since then, per table (read from the running database):
    request_logs: 20000 rows then, 20007 now (7 added, all lost)
    settings: 8 rows then, 7 now (1 removed since, they come back)
    providers: 1 row then and now, but some were changed (the changes are lost)
```

If nothing changed, it says `no table has changed since then.` If the database is stopped, it
says that the rows added since then cannot be counted.

Then it shows its plan:

1. Stop the app and PostgreSQL 18. The dashboard and the API are down until step 5.
2. With the kept folder: nothing to build. With the dump: rebuild 16 in `.data/pgdata-16.new`
   and check it, as above.
3. Swap folders: `.data/pgdata` (18) becomes `.data/pgdata-pg18-rolledback` (kept), and the
   16 folder becomes `.data/pgdata`.
4. Set `POSTGRES_MAJOR=16` in `.env`.
5. Start PostgreSQL 16, compare its data with the fingerprint recorded at the upgrade, then
   start the app.
6. Print what was kept and the commands to undo the rollback.

**Two questions.** The script asks twice, and both answers must be exact:

```text
Type yes to roll back to PostgreSQL 16:
```

Type `yes`. Then:

```text
Everything added or changed since <date and time> will be lost.
To confirm, type ROLL BACK:
```

Type `ROLL BACK`, in capitals, with the space. Any other answer stops the run (`You did not
type yes.` or `You did not type ROLL BACK exactly. Nothing was changed.`), and nothing
changes.

**Without questions.** `--yes` answers only the first question, and `--accept-data-loss` only
the second. A rollback from a script or a scheduled job, without a terminal, needs both:

```bash
scripts/pg-upgrade.sh --rollback --yes --accept-data-loss
```

With only one of them and no terminal, it refuses: `This is not a terminal, so the script
cannot ask before it rolls back.`

**When it is done**, it prints `PostgreSQL is now 16, with the data of <date and time>.` and
writes the same text to `.data/pg-upgrade/UNDO-ROLLBACK.txt`. **Settings → Database Backup**
then shows `Database server: PostgreSQL 16.x`.

**Undoing the rollback.** The PostgreSQL 18 data from just before the rollback is kept in
`.data/pgdata-pg18-rolledback`. `UNDO-ROLLBACK.txt` holds the commands that put it back: they
stop the app and the database, swap the folders back, set `POSTGRES_MAJOR=18` in `.env`, and
start everything. Run them as printed. The 16 data in use at that moment is parked, not
deleted: in `.data/pgdata-pg16` after a rollback from the kept folder, or in
`.data/pgdata-pg16-from-dump` after a rollback from the dump. If a folder from an earlier
round trip is in the way, the commands start with `First:` and the command to delete it;
run that only if you are sure you no longer need that folder.

**What the rollback refuses.** Each of these stops before anything changes:

- `The database in .data/pgdata is already PostgreSQL 16. There is nothing to roll back.`
- `There is no record of an upgrade made by this script`: the install was upgraded another
  way, or the record was deleted. Go back by hand (below).
- `The record ... belongs to another upgrade than the PostgreSQL 18 database in .data/pgdata`:
  the record is from a different upgrade. Go back by hand, or with the commands in
  `.data/pg-upgrade/ROLLBACK.txt`. If the message also says `Do not delete anything`, an
  earlier rollback stopped half way and `.data/pgdata` may be a new, empty database. Delete
  nothing. If the dashboard does not open, or shows none of your data, run the commands it
  prints: they move that folder to `.data/pgdata-empty`. Then run the script again and follow
  what it prints.
- `The record ... is incomplete or damaged`, or the fingerprint recorded at the upgrade
  `cannot be read` or `is empty or damaged`: go back by hand (below).
- `The PostgreSQL 16 data in .data/pgdata-pg16 was started after the upgrade`: the kept folder
  was used again (for example after you undid an earlier rollback), so it no longer holds the
  state from just before the upgrade. Use `scripts/pg-upgrade.sh --rollback --from-dump`. The
  script says the same when the folder was not shut down cleanly, or is not the folder the
  upgrade set aside.
- `Found .data/pgdata-pg18-rolledback, the 18 data kept by an earlier rollback.` or `Found
  .data/pgdata-16.new, left by an earlier rollback that did not finish.`: the script never
  overwrites these. It prints the command that deletes the folder. Run it only if you are
  sure you no longer need what is in it.
- `Not enough free space` (rollback from the dump): it needs twice the database size free on
  the disk that holds `.data`. Free up space there.
- `The pre-upgrade backup cannot be trusted`: neither copy of the dump matches its checksum.
  If the kept folder is still there, run the rollback without `--from-dump`; otherwise go back
  by hand.

If a rollback stops part way, it prints the way back with the same exit codes as the upgrade
(see [Exit codes](#exit-codes)): before the swap the 18 data is untouched, and after it both
folders are there.

**Doing it again.** You can upgrade again after a rollback, and roll back again after that.
Each round makes a new dump with a new date and a new record. Folders from the last round can
be in the way:

- When `.data/pgdata-pg16` is there, the next upgrade refuses until you delete it. That
  happens after a rollback with `--from-dump` while the folder still existed, and after you
  undid a rollback from the kept folder (the undo parks the 16 data there).
- After any rollback, `.data/pgdata-pg18-rolledback` is still there. The next upgrade works,
  but ends with `Note: .data/pgdata-pg18-rolledback, kept by an earlier rollback, is still
  there.` The next rollback refuses until you delete it.

In both cases the refusal prints the exact command, of this form:

```bash
docker run --rm --mount type=bind,src=<your folder>/.data,dst=/d postgres:16-alpine rm -rf /d/pgdata-pg18-rolledback
```

### By hand: swap the old folder back

When `.data/pgdata-pg16` still exists (Route 2, and the script uses the same name). First stop
the stack and look at the folders:

```bash
docker compose stop app db
docker compose ps
ls .data
```

`docker compose ps` must list neither `app` nor `db`. If it still lists one, the stop did not
work: do not rename anything, a folder must never move under a running database. `ls` shows
`pgdata-pg16`, and usually `pgdata` (the PostgreSQL 18 data). If it also shows
`pgdata-pg18-rolledback` from an earlier attempt, use another name, such as
`pgdata-pg18-rolledback-2`, in the next command.

Set the PostgreSQL 18 folder aside and put the 16 folder back. The `&&` makes the second
`mv` run only when the first one worked. The `-T` makes `mv` refuse with `Directory not empty`
when the new name is already taken, instead of moving the folder inside the other one:

```bash
mv -T .data/pgdata .data/pgdata-pg18-rolledback && mv -T .data/pgdata-pg16 .data/pgdata
ls .data
```

`ls` now shows `pgdata` and `pgdata-pg18-rolledback`, and no `pgdata-pg16`. If `mv` says
`Directory not empty`, that name is taken: pick another and run it again. If the first `mv`
says `No such file or directory`, there is no `pgdata` to set aside (you stopped right after
Route 2 step 6): run only `mv -T .data/pgdata-pg16 .data/pgdata`. If `mv` says
`Permission denied`, or on macOS `illegal option`, use this one-off container instead:

```bash
docker run --rm -v "$PWD/.data:/d" alpine sh -c 'mv -T /d/pgdata /d/pgdata-pg18-rolledback && mv -T /d/pgdata-pg16 /d/pgdata'
```

Only when `ls .data` shows `pgdata` and no `pgdata-pg16`, switch back to 16 and start:

```bash
sed -i -E '/^[[:space:]]*(export[[:space:]]+)?POSTGRES_MAJOR[[:space:]]*[=:]/d' .env
docker compose up -d
```

**Settings → Database Backup** then shows `Database server: PostgreSQL 16.x`. Keep
`.data/pgdata-pg18-rolledback` until you are sure. Then remove it:

```bash
docker run --rm -v "$PWD/.data:/d" alpine rm -rf /d/pgdata-pg18-rolledback
```

### By hand: restore the pre-upgrade backup into a fresh PostgreSQL 16

When the old folder is gone but you still have the pre-upgrade backup. Route 2 keeps it in
`.data/pg16-backup/pre-pg18.dump`. The script keeps its backup in `.data/backups`, with
`pre-pg18` in the file name: use that file's name in place of `.data/pg16-backup/pre-pg18.dump`
in the commands below. First check that the file is unchanged:

```bash
sha256sum .data/pg16-backup/pre-pg18.dump
```

It prints the same number you wrote down in Route 2 step 4. If the number differs, use the copy
in `.data/pg16-backup-copy/pre-pg18.dump` instead, and check its number the same way.

The script's backup and its checksum can be read only by the owner of `.data`. If
`sha256sum` says `Permission denied`, read both through a one-off container, with the real
file name in place of `<name>`:

```bash
docker run --rm -v "$PWD/.data:/d:ro" alpine sh -c 'cd /d/backups && sha256sum <name>; cat /d/pg-upgrade/<name>.sha256'
```

It prints two lines, and both must start with the same number. If they differ, use the second
copy: write `cd /d/pg-upgrade` in place of `cd /d/backups`, here and in the restore command
below.

Then stop the stack and set the PostgreSQL 18 folder aside (if `.data/pgdata-pg18-rolledback`
already exists, use another name):

```bash
docker compose stop app db
docker compose ps
```

`docker compose ps` must list neither `app` nor `db`. If it still lists one, the stop did not
work: do not go on. Then:

```bash
mv -T .data/pgdata .data/pgdata-pg18-rolledback
ls .data
```

`ls` shows `pgdata-pg18-rolledback` and no `pgdata`. If `mv` says `Directory not empty`, that
name is taken: pick another and run it again. If `mv` says `Permission denied`, or on macOS
`illegal option`, use this one-off container instead:

```bash
docker run --rm -v "$PWD/.data:/d" alpine mv -T /d/pgdata /d/pgdata-pg18-rolledback
```

Only when there is no `pgdata` left, switch back to 16 and start an empty server:

```bash
sed -i -E '/^[[:space:]]*(export[[:space:]]+)?POSTGRES_MAJOR[[:space:]]*[=:]/d' .env
docker compose up -d db
docker compose logs db | grep 'PostgreSQL init process complete'
```

Wait until the last command prints a line (run it again after a few seconds if it prints
nothing), then check the version:

```bash
docker compose exec -T db sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Atc "SHOW server_version"'
```

It prints a version that starts with `16.`. If it starts with `18.`, `.env` still asks for 18
(look for a second `POSTGRES_MAJOR` line): stop here. Then restore:

```bash
docker compose exec -T db sh -c 'pg_restore -U "$POSTGRES_USER" -d "$POSTGRES_DB" --exit-on-error --single-transaction --no-password' < .data/pg16-backup/pre-pg18.dump && echo RESTORE OK
```

If the shell says `Permission denied` for the backup file (the script's backup can be read
only by the owner of `.data`), feed the file in through a one-off container instead:

```bash
docker run --rm -v "$PWD/.data:/d:ro" alpine sh -c 'cd /d/backups && cat <name>' | docker compose exec -T db sh -c 'pg_restore -U "$POSTGRES_USER" -d "$POSTGRES_DB" --exit-on-error --single-transaction --no-password' && echo RESTORE OK
```

It prints `RESTORE OK`. If it prints an error instead, nothing was restored: do not start the
app. Your PostgreSQL 18 data is still in `.data/pgdata-pg18-rolledback`. When it printed
`RESTORE OK`, refresh the statistics and compare with the counts from before the upgrade:

```bash
docker compose exec -T db sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c ANALYZE'
docker compose exec -T db sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -v ON_ERROR_STOP=1' < .data/pg16-backup/count-rows.sql > .data/pg16-backup/counts-rollback.txt
diff .data/pg16-backup/counts-16.txt .data/pg16-backup/counts-rollback.txt && echo COUNTS MATCH
```

The first prints `ANALYZE`, the last `COUNTS MATCH`. (After the script, these count files do not
exist: skip the last two lines.) Then start the app:

```bash
docker compose up -d
```

**Settings → Database Backup** then shows `Database server: PostgreSQL 16.x`. Keep
`.data/pgdata-pg18-rolledback` until you are sure. Then remove it:

```bash
docker run --rm -v "$PWD/.data:/d" alpine rm -rf /d/pgdata-pg18-rolledback
```

---

## Fleets (Front Desk)

- Members can run different PostgreSQL versions side by side: config sync goes through the
  API, not through backups. See
  [PostgreSQL versions can differ across members](High-Availability#postgresql-versions-can-differ-across-members).
- Upgrade one member at a time. Before the next one, check the member's own dashboard
  (PostgreSQL 18 shown, providers and keys present), not only its status in Front Desk.
- A backup from a member on 18 cannot be restored onto a member on 16. A backup from a member
  on 16 restores onto any member.
- When you roll back a member, its config comes back from the primary: on its own while
  Auto-sync is on, otherwise when you run a sync from Front Desk → Settings → **Fleet sync
  wizard**. Its own data (request logs, usage and spend, audit log, passkeys) does not come
  back.

> [!IMPORTANT]
> Before you roll back the **primary**, pause **Auto-sync** (Front Desk → Settings →
> **Fleet sync wizard**), or make another member the primary. Otherwise auto-sync pushes the rolled-back
> primary's older config to every member, and deletes the virtual keys and other synced rows
> that the members have and the primary no longer has. Turn Auto-sync back on in the same
> wizard once the primary runs again and holds the config you want every member to have.

---

## Never run an older app image on PostgreSQL 18

> [!IMPORTANT]
> Once a database runs PostgreSQL 18, never start an app image that is too old to show
> `Database server: PostgreSQL ...` in **Settings → Database Backup** (version 0.9.134 and
> older). Such an image has only the PostgreSQL 16 backup tools, so every backup fails. It
> also has no `backup.failed` alert, so nothing tells you.

This matters when you pin an older image tag, or go back to an older image after a problem.

---

## Troubleshooting

### "database files are incompatible with server"

`docker compose logs db` shows this, and the app cannot reach its database. The next line
says which version made the data:

- **"initialized by PostgreSQL version 16, which is not compatible with this version 18..."**:
  the install asks for 18, but its data is still 16. If you upgraded from the dashboard
  before and did not go back, your compose file points at the old folder again: see
  [The template trap](#the-template-trap) first and do not delete the line. Otherwise delete
  the `POSTGRES_MAJOR` line from `.env` and run `docker compose up -d`, or upgrade with one of
  the routes above.
- **"initialized by PostgreSQL version 18, which is not compatible with this version 16..."**:
  the data was upgraded, but the install asks for 16. Either `.env` lost its
  `POSTGRES_MAJOR=18` line (for example after copying an old `.env` back), or the compose file
  still says `image: postgres:16-alpine`. Put the line back, or update the compose file, and
  run `docker compose up -d`.

### "startup: empty database refused"

See [If the app refuses to start](#if-the-app-refuses-to-start).

### A backup made on PostgreSQL 18 is refused on 16

That is expected: PostgreSQL 16's tools cannot read it. Restore a backup made on 16 instead,
such as the pre-upgrade one.

### The upgrade script says "Another run of this script is going on"

Only one run at a time can work on an install folder. Wait until the other run has finished.
If you stopped a run (Ctrl-C, or a closed terminal), wait until it has printed its way back
and exited; `pgrep -af pg-upgrade.sh` prints a line while it still runs. There is no lock file to
delete.

### The upgrade script says "Found .data/pgdata-pg16" or "Found .data/pgdata-pg18-rolledback"

A folder from an earlier upgrade or rollback is in the way, and the script never overwrites
one. The message prints the exact `docker run ... rm -rf ...` command that deletes it. First
open the dashboard and check that it shows your data. Run the command only when you are sure
your current data in `.data/pgdata` is what you want. See
"Doing it again" in [With the script](#with-the-script).

### The upgrade script says "Found .data/pgdata-18.new" or "Found .data/pgdata-16.new"

An earlier run stopped before it finished. For `.data/pgdata-18.new`, first open the dashboard
and check that it shows your data: then `.data/pgdata` is your current database and nothing in
the leftover folder is needed. Delete it with the command the message prints, then run the
script again. If the dashboard does not open or shows none of your data, delete nothing: see
`Found both .data/pgdata-pg16 and .data/pgdata-18.new` in
[What the checks refuse](#what-the-checks-refuse), or run the script again and follow what it
prints. For `.data/pgdata-16.new` (left by a rollback), your data in `.data/pgdata` was not
changed by it. Delete it with the command the message prints, then run the script again.

### The upgrade script says "The app container was not created from the configuration this script reads here"

The script compares the running app container with what `docker compose` would create from
the folder and shell it runs in. They differ when `.env` or a compose file changed since the
last start, or when you start the deployment in another way than the script does (with
`--env-file`, with `COMPOSE_FILE` set, through a tool that passes its own settings). At the
end of a run the script starts the deployment, and that would create the app anew with the
settings it reads: with another `MASTER_KEY`, for one, the app could no longer read its
provider keys.

Run the script the way you start the deployment: in the same folder, with the same
`COMPOSE_FILE` and `.env`. If you changed `.env` or a compose file on purpose, apply it first
with `docker compose up -d`, check that the app works, then run the script again.

### "STOPPED at Step 9: Another program is connected to the database"

With the app stopped, something else still uses the database: an admin tool, a sidecar
service from a `docker-compose.override.yml`, a program on a published database port, or a
standby server or WAL receiver that reads the server's changes. The same message at step 10
means it connected while the dump ran. The message names it and where it connects from. Stop it, bring the app back with the printed
`docker compose up -d`, and run the script again. See
[If it stops before the swap](#if-it-stops-before-the-swap-exit-2).

### "This is not a terminal, so the script cannot ask"

The script was started without a terminal, for example from a scheduled job or through a
pipe. Run it in a terminal and answer the questions, or confirm in advance: `--yes` for the
upgrade, and both `--yes` and `--accept-data-loss` for a rollback.

### The rollback says the kept 16 folder "was started after the upgrade"

`.data/pgdata-pg16` was used again after the upgrade, for example after you undid an earlier
rollback. It no longer holds the state from just before the upgrade, so the script will not
use it. Rebuild 16 from the pre-upgrade backup instead:

```bash
scripts/pg-upgrade.sh --rollback --from-dump
```

### The upgrade script stopped and the app is down

Look for the line that starts with `STOPPED at` or `Interrupted at`. Below it, the script
printed the commands that bring the app back. If you lost them, they are at the end of the
run's log in `.data/pg-upgrade/`, and after the swap also in `.data/pg-upgrade/ROLLBACK.txt`.
See [If it stops before the swap](#if-it-stops-before-the-swap-exit-2) and
[If it stops at or after the swap](#if-it-stops-at-or-after-the-swap-exit-3).

### The dashboard restore says the server version could not be read

The message says "The PostgreSQL server version could not be read, so no client was chosen".
The app could not ask the database for its version, for example because the database was not
running at that moment. Nothing changed. Check that `docker compose ps` shows `db` as healthy
(`docker compose logs db` says why if it is not), then try the restore again.

### Unnamed volumes after an upgrade

Each time the `db` container switches between PostgreSQL 16 and 18 (an upgrade, a rollback,
or undoing one), Docker can leave one small unnamed volume behind. `docker volume ls` lists it
with a long random name. It holds no data: it is an empty folder that the PostgreSQL 18 image
asks Docker to create. Your database is in the folder your `db` volume line names, not in
these volumes. `docker compose down -v`
does not remove these volumes. You can leave them, remove one with `docker volume rm <its name>`,
or remove the ones no container uses with `docker volume prune`. That command removes
every unused unnamed volume on the host, so check `docker volume ls` first if other projects
run there.
