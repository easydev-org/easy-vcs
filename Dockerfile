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

# ---- build ----
FROM ${REGISTRY}golang:1.26-alpine AS build
# Optional outbound proxy for module/UI downloads; empty by default.
ARG HTTP_PROXY=""
ARG HTTPS_PROXY=""
ENV GOPROXY=https://proxy.golang.org \
    GOWORK=off \
    CGO_ENABLED=0
RUN apk add --no-cache ca-certificates git nodejs npm
WORKDIR /src
COPY . .
# Build the web UI FIRST (it is NOT committed): vite writes ../server/ui/dist,
# which the server embeds via //go:embed. Then build ./cmd/server from the root
# module (the CLI module under ./cli is NOT needed here).
RUN cd webui && npm ci --no-audit --no-fund && npm run build && cd .. \
    && go build -mod=mod -trimpath -ldflags="-s -w" -o /out/easy-vcs-server ./cmd/server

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
