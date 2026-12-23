# Stage 1: Build frontend
FROM node:26-alpine AS frontend-builder

RUN npm install -g pnpm@12.11.2

WORKDIR /app/web

# pnpm-workspace.yaml carries the dependency `overrides` (pnpm 12 reads them here,
# not from package.json), so it must be present for --frozen-lockfile to match the
# lockfile's recorded overrides — otherwise ERR_PNPM_LOCKFILE_CONFIG_MISMATCH.
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN --mount=type=cache,target=/pnpm-store \
    pnpm install --frozen-lockfile --store-dir=/pnpm-store

# The shared frontend modules live outside the app tree and are pulled in
# through the @web-shared/* alias, so the build needs them beside it.
COPY web-shared/ /app/web-shared/

COPY web/ ./
# build:docker skips `tsc -b` — type-checking is gated by the pre-push hook and
# CI's full `pnpm run build`, so the image build stays off the typecheck path.
RUN pnpm run build:docker

# Stage 2: Build Go binary with embedded frontend + migrations
FROM golang:1.27.5-alpine AS backend-builder

WORKDIR /app

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

# Copy frontend build output into the embed target directory
COPY --from=frontend-builder /app/web/dist ./cmd/server/static/

ARG VERSION=dev
# Source commit SHA. The .git dir is excluded from the build context
# (.dockerignore), so it is passed in as a build arg rather than derived
# in-image. The backend shortens it for display.
ARG COMMIT=unknown
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -ldflags "-X main.version=$VERSION -X github.com/hugalafutro/model-hotel/internal/api.buildCommit=$COMMIT" -o server ./cmd/server/

# PostgreSQL 16 client source: only pg_dump and pg_restore are copied out, into
# the runtime's /usr/libexec/postgresql16/. Alpine 3.25 packages no 16 client,
# and this image is built on the runtime's Alpine minor, so move the two
# alpineX.Y suffixes together. The major stays 16 (.github/dependabot.yml).
FROM postgres:16.16-alpine3.25 AS pg16

# Stage 3: Minimal runtime image.
# Named so cached builds can exclude it with buildx --no-cache-filter=runtime:
# a reused layer cache would otherwise serve the apk upgrade below from whenever
# it first ran, freezing the image's package set while the builder stages stay
# cheaply cached.
FROM alpine:3.25 AS runtime

# Upgrade base packages so security patches in the 3.25 line (e.g. OpenSSL)
# land even when the alpine:3.25 tag itself lags behind.
# Deliberate trade-off: builds are not reproducible across time (each build picks
# up the current v3.25 patch level). Preferred over pinning package versions,
# which Alpine purges from its repos once superseded, breaking the build.
# The libraries after postgresql18-client are the ones the copied 16 client
# links against (libpq, zstd, lz4, libcrypto, zlib); 18 needs them too, so they
# are named for the 16 binaries, which apk cannot see.
RUN apk upgrade --no-cache && \
    apk add --no-cache ca-certificates postgresql18-client su-exec \
        libpq zstd-libs lz4-libs libcrypto3 zlib

# Backups pick the client by the server's major from these versioned
# directories, never by PATH (/usr/bin/pg_dump is the 18 client). The gate
# fails the build unless each directory really holds its major, which also
# proves the copied 16 binaries load against this stage's libraries. It also
# fails when the pg16 stage and this stage are on different Alpine minors, so an
# alpine bump cannot leave the 16 client behind on a tag that gets no new 16.x.
COPY --from=pg16 /usr/local/bin/pg_dump /usr/local/bin/pg_restore /usr/libexec/postgresql16/
RUN --mount=type=bind,from=pg16,source=/etc/alpine-release,target=/tmp/pg16-alpine-release \
    [ "$(cut -d. -f1,2 /tmp/pg16-alpine-release)" = "$(cut -d. -f1,2 /etc/alpine-release)" ] || \
        { echo "pg16 stage and runtime are on different Alpine minors" >&2; exit 1; }; \
    for tool in pg_dump pg_restore; do \
        /usr/libexec/postgresql16/$tool --version | grep -q ' 16\.' && \
        /usr/libexec/postgresql18/$tool --version | grep -q ' 18\.' || \
        { echo "$tool: a versioned client directory does not hold its major" >&2; exit 1; }; \
    done

# Create non-root user (uid 1000 matches typical host user)
RUN adduser -D -u 1000 -H appuser

WORKDIR /app

COPY --from=backend-builder /app/server .
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh

# Ensure entrypoint and binary are executable and owned by runtime user
RUN chmod +x /usr/local/bin/docker-entrypoint.sh && \
    chown -R appuser:appuser /app

ENTRYPOINT ["docker-entrypoint.sh"]

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=10s --start-period=40s --retries=3 \
    CMD wget --quiet --tries=1 --spider http://localhost:8080/health || exit 1

CMD ["./server"]
