# easy-vcs-server: the authoritative EasyVCS server (smart protocol + hosting REST
# + Revision Requests, all under /api/v1).
#
# Built in CI by `ci.py`'s `image` Task (docker build + push), on a plain runner -
# no cluster buildkitd, no skopeo, no private registry. Base images come from the
# public Docker Hub by default; override with --build-arg REGISTRY=... for a mirror.
#
# Build context: the repo root. The server lives in the ROOT module (the CLI is a
# separate module under ./cli). GOWORK=off keeps this build to the root module
# only; third-party deps resolve from GOPROXY.
#
# The server persists to a single SQL database. The default is SQLite (pure Go,
# via glebarez/sqlite — CGO_ENABLED=0), stored under EASY_VCS_HOME (/data), so
# mount a volume there. Postgres/MySQL are also supported via
# EASY_VCS_DB_DRIVER / EASY_VCS_DB_DSN.
# ARG REGISTRY prefixes the base images (default empty = public Docker Hub). Set
# it to a mirror host like "mirror.example.com/" (note the trailing slash) if the
# build host cannot reach Docker Hub.
ARG REGISTRY=
ARG ALPINE=3.24

# ---- build the web UI in a dedicated node stage ----
# node:22-SLIM (Debian/glibc), not alpine: `npm ci` dies with 'npm error Exit
# handler never called!' on musl (reproduced on both golang:alpine's old npm AND
# node:22-alpine's npm). npm is reliable on glibc. vite writes to ../server/ui/dist.
FROM ${REGISTRY}node:22-slim AS ui
# Optional proxy for npm (empty by default; GH runners reach npmjs directly).
ARG HTTP_PROXY=""
ARG HTTPS_PROXY=""
ENV HTTP_PROXY=${HTTP_PROXY} HTTPS_PROXY=${HTTPS_PROXY}
WORKDIR /ui
COPY webui/package.json webui/package-lock.json ./
# `npm ci || npm install`: npm ci is exact-lockfile but has a known flaky
# 'Exit handler never called!' on some container/npm combos; install is the
# fallback. NODE_OPTIONS gives V8 more heap for the build.
ENV NODE_OPTIONS=--max-old-space-size=2048
RUN npm ci --no-audit --no-fund || npm install --no-audit --no-fund
COPY webui/ ./
RUN npm run build

# ---- build the server ----
FROM ${REGISTRY}golang:1.26-alpine AS build
# Optional outbound proxy for module downloads; empty by default.
ARG HTTP_PROXY=""
ARG HTTPS_PROXY=""
ENV GOPROXY=https://proxy.golang.org \
    GOWORK=off \
    CGO_ENABLED=0
RUN apk add --no-cache ca-certificates git
WORKDIR /src
COPY . .
# Drop in the UI dist built above; the server embeds it via //go:embed all:ui/dist.
COPY --from=ui /server/ui/dist ./server/ui/dist
RUN go build -mod=mod -trimpath -ldflags="-s -w" -o /out/easy-vcs-server ./cmd/server

# ---- runtime ----
FROM ${REGISTRY}alpine:${ALPINE}
# git is required at runtime: the push-mirror scheduler and gitbridge shell out
# to the git CLI. ca-certificates is needed for outbound TLS (imports/mirrors).
RUN apk add --no-cache ca-certificates git
# /data holds the SQLite DB (and any future on-disk state); mount a volume there.
COPY --from=build /out/easy-vcs-server /usr/local/bin/easy-vcs-server
ENV EASY_VCS_HOME=/data
VOLUME /data
EXPOSE 8996
ENTRYPOINT ["/usr/local/bin/easy-vcs-server"]
CMD ["-addr", ":8996"]
