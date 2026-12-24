.PHONY: build run clean test test-parallel lint fmt size-check shellcheck test-pg-upgrade deps docker-up docker-build docker-down docker-logs totp-disable test-db-up test-db-down setup notices frontdesk-build ha-up ha-down ha-logs android-build android-test android-lint android-install

VERSION := $(shell cat .version 2>/dev/null || git describe --tags --always --dirty 2>/dev/null || echo dev)

# The compose files every docker-* target loads. A gitignored Makefile.local can
# append to it (COMPOSE_FILES += -f tools/observability/compose.yml) so a
# rebuild keeps a local overlay instead of silently dropping it. A value given
# on the make command line replaces both this default and the local append.
COMPOSE_FILES ?= -f docker-compose.yml -f compose.dev.yml
-include Makefile.local
# Pinned so a rule a Makefile.local grows never becomes the default goal.
.DEFAULT_GOAL := build
# Full SHA of the commit this binary is built from, stamped into the API package
# so the dashboard can show exactly which commit a `dev` build corresponds to.
# CI passes the full ${{ github.sha }} too; the backend shortens it for display,
# so every build path feeds the same input and yields the same app_commit.
COMMIT := $(shell git rev-parse HEAD 2>/dev/null || echo unknown)

build:
	go build -ldflags "-X main.version=$(VERSION) -X github.com/hugalafutro/model-hotel/internal/api.buildCommit=$(COMMIT)" -o bin/server ./cmd/server/

run: build
	./bin/server

clean:
	rm -rf bin/
	rm -rf data/

# pg_dump/pg_restore must match the test server's major (scripts/pg-tools-path).
test:
	pgtools="$$(scripts/pg-tools-path)" && [ -n "$$pgtools" ] && PATH="$$pgtools:$$PATH" go test -v ./...

# Same packages as `test`, split across concurrent processes: internal/api is one
# binary of ~1600 sequential tests and sets the wall clock for the whole tree on
# its own. Each shard gets its own database, so no test file changes and no new
# way to be flaky. Needs the test Postgres (make test-db-up).
test-parallel:
	scripts/go-test-sharded ./internal/...

lint:
	golangci-lint run ./...

fmt:
	find ./internal ./cmd -name '*.go' -type f | xargs gci write -s standard -s default -s "Prefix(github.com/hugalafutro/model-hotel)"
	go fmt ./...

# File-size ratchet: 800 lines of production code, 2000 of tests. Files already
# over the ceiling carry their current count in scripts/ci/size-allowlist.txt and
# may only shrink; the list takes no new entries. `size-gate.sh --update` lowers
# the recorded counts once files get smaller.
#
# Shrink-only is checked, not just documented: the allowlist is compared against
# its copy at origin/master, so an edit that adds an entry or raises a count fails
# here as it does in CI, and an entry follows a file to a new path only through an
# exact rename (byte-identical, so move it in one commit and edit it in the next).
# Pass another ref with SIZE_GATE_BASE or --base. A base that does not resolve to
# a commit is an error, and so is a base that resolves without carrying the
# allowlist, since skipping either would turn a missing base into a silent pass.
size-check:
	scripts/ci/size-gate.sh

# The CI shellcheck gate (Workflow Lint job), same pinned image and file set.
shellcheck:
	docker run --rm -v "$(CURDIR):/mnt:ro" -w /mnt koalaman/shellcheck:v0.12.0 scripts/*.sh scripts/ci/*.sh

# End-to-end tests of scripts/pg-upgrade.sh (the Docker Build job's last step),
# run against the image `make docker-build` leaves behind. Each scenario starts
# its own PostgreSQL 16 and 18 containers and the app in throwaway stacks under
# PG_UPGRADE_TMPDIR, which needs a few GB free: it defaults to a folder on the
# home disk because /tmp is often a small RAM disk. Pick scenarios with
# PG_UPGRADE_SCENARIOS (scripts/ci/test-pg-upgrade.sh --list names them):
#   make test-pg-upgrade PG_UPGRADE_IMAGE=model-hotel:ci PG_UPGRADE_SCENARIOS="..."
PG_UPGRADE_IMAGE ?= model-hotel-app:latest
PG_UPGRADE_TMPDIR ?= $(HOME)/.cache/model-hotel/pg-upgrade-tests
PG_UPGRADE_SCENARIOS ?=
# The harness drives the image, not the checkout: refuse an image older than the
# last commit to what it is built from (rebuild with make docker-build first).
# Uncommitted changes there cannot be dated, so they only get a warning, and an
# image built on another branch is not noticed.
PG_UPGRADE_IMAGE_INPUTS = Dockerfile .dockerignore docker-entrypoint.sh go.mod go.sum cmd internal web web-shared

test-pg-upgrade:
	@created=$$(docker image inspect -f '{{.Created}}' "$(PG_UPGRADE_IMAGE)" 2>/dev/null) || { \
		echo "$(PG_UPGRADE_IMAGE) does not exist locally: run make docker-build first." >&2; exit 1; }; \
	img=$$(date -d "$$created" +%s) || exit 1; \
	src=$$(git log -1 --format=%ct -- $(PG_UPGRADE_IMAGE_INPUTS)); \
	if [ -n "$$src" ] && [ "$$img" -lt "$$src" ]; then \
		echo "$(PG_UPGRADE_IMAGE) was built before the last commit to its sources: run make docker-build first." >&2; exit 1; \
	fi; \
	if [ -n "$$(git status --porcelain -- $(PG_UPGRADE_IMAGE_INPUTS))" ]; then \
		echo "WARNING: uncommitted changes to the image sources; make sure $(PG_UPGRADE_IMAGE) was built after them (make docker-build)." >&2; \
	fi
	mkdir -p "$(PG_UPGRADE_TMPDIR)"
	TMPDIR="$(PG_UPGRADE_TMPDIR)" scripts/ci/test-pg-upgrade.sh "$(PG_UPGRADE_IMAGE)" $(PG_UPGRADE_SCENARIOS)

deps:
	go mod tidy

docker-up:
	docker compose $(COMPOSE_FILES) up -d

docker-build:
	docker compose $(COMPOSE_FILES) down
	VERSION=dev COMMIT=$(COMMIT) docker compose $(COMPOSE_FILES) up -d --build
	@# BuildKit keeps every layer of every rebuild (about 5 GB each) unless told
	@# otherwise; a day of rebuilds filled 84 GB. Trim the daemon's whole build
	@# cache (it is not per project) to its newest 20 GB; a failed trim does not
	@# fail a rebuild that already succeeded.
	-@docker builder prune -f --max-used-space 20GB >/dev/null

docker-down:
	docker compose $(COMPOSE_FILES) down

docker-logs:
	docker compose $(COMPOSE_FILES) logs -f

# -- Front Desk control plane + HA stack --
# frontdesk-build mirrors Dockerfile.frontdesk for a local binary: build the SPA,
# copy it into the //go:embed all:webui target, then build cmd/frontdesk. The
# webui/ contents are gitignored (only .gitkeep/.gitignore are tracked), so the
# copy never dirties the tree.

HA_COMPOSE := deploy/ha/docker-compose.yml

frontdesk-build:
	cd frontdesk/web && pnpm install --frozen-lockfile && pnpm run build:docker
	find internal/frontdesk/webui -mindepth 1 ! -name .gitkeep ! -name .gitignore -delete
	cp -r frontdesk/web/dist/. internal/frontdesk/webui/
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION) -X github.com/hugalafutro/model-hotel/internal/frontdesk.buildCommit=$(COMMIT)" -o bin/frontdesk ./cmd/frontdesk/

ha-up:
	VERSION=dev COMMIT=$(COMMIT) docker compose -f $(HA_COMPOSE) up -d --build

ha-down:
	docker compose -f $(HA_COMPOSE) down

ha-logs:
	docker compose -f $(HA_COMPOSE) logs -f

# -- Bellhop Android companion app (android/, see wiki/Bellhop.md) --
# Gradle needs JDK 21 (the system default java may be newer and unsupported) and
# the Android SDK location, so every target pins both explicitly rather than
# relying on the caller's environment. Both are overridable:
#   make android-build ANDROID_JAVA_HOME=/path/to/jdk21 ANDROID_SDK_HOME=/path/to/sdk

ANDROID_JAVA_HOME ?= /usr/lib/jvm/java-21-openjdk
ANDROID_SDK_HOME ?= /opt/android-sdk

android-build:
	cd android && JAVA_HOME=$(ANDROID_JAVA_HOME) ANDROID_HOME=$(ANDROID_SDK_HOME) ./gradlew assembleDebug

android-test:
	cd android && JAVA_HOME=$(ANDROID_JAVA_HOME) ANDROID_HOME=$(ANDROID_SDK_HOME) ./gradlew ktlintCheck testDebugUnitTest

android-lint:
	cd android && JAVA_HOME=$(ANDROID_JAVA_HOME) ANDROID_HOME=$(ANDROID_SDK_HOME) ./gradlew lint

android-install: android-build
	$(ANDROID_SDK_HOME)/platform-tools/adb install -r android/app/build/outputs/apk/debug/app-debug.apk

# -- TOTP 2FA emergency escape hatch (operator; deletes the admin_totp row) --

totp-disable:
	@docker compose $(COMPOSE_FILES) exec -T db psql -U "$${POSTGRES_USER:-modelhotel}" -d "$${POSTGRES_DB:-modelhotel}" -c "DELETE FROM admin_totp_recovery; DELETE FROM admin_totp;"

# -- Test database (ephemeral, no persistent volume) --

test-db-up:
	docker compose -f docker-compose.test.yml up -d --wait

test-db-down:
	docker compose -f docker-compose.test.yml down -v

# -- i18n (see tools/i18n-translate/translate.py) --
# i18n-check is the CI gate: OFFLINE locale-parity validation, no network. New
# user-facing strings are added to en.json and translated into every other
# locale by hand (see AGENTS.md "i18n"). It also checks that each catalog
# carries every plural form its own language defines, and that every literal
# t("...") key in web/src and frontdesk/web/src resolves in en.json - neither of
# which parity can see, since a key missing from ALL catalogs leaves them in
# perfect agreement while the screen shows the raw key string. The script's
# self-tests run first so a broken gate fails loudly.

i18n-check:
	cd tools/i18n-translate && python3 -m unittest discover -p 'test_*.py'
	python3 tools/i18n-translate/translate.py check

# -- Third-party license notices (see tools/gen-notices) --

notices:
	go run ./tools/gen-notices

# -- One-time setup after cloning --

setup:
	git config core.hooksPath scripts
