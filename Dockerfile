# easy-vcs-server: the authoritative EasyVCS server (smart protocol + hosting REST
# + Revision Requests, all under /api/v1).
#
# Built WITH the cluster buildkitd: run ./build-image.sh (targets the shared
# buildkitd, then pushes to the deployment registry via skopeo). No local build
# daemon required.
#
# Build context: the easyvcs repo root. The server lives in the ROOT module
# (the CLI is a separate module under ./cli). GOWORK=off keeps this build to the
# root module only; third-party deps resolve from GOPROXY through the proxy.
#
# The server persists to a single SQL database. The default is SQLite (pure Go,
# via glebarez/sqlite — CGO_ENABLED=0), stored under EASY_VCS_HOME (/data), so
# mount a PVC/hostPath there. Postgres/MySQL are also supported via
# EASY_VCS_DB_DRIVER / EASY_VCS_DB_DSN.
ARG REGISTRY=artifact.worker.svc.cluster.local/root
ARG ALPINE=3.24

# ---- build ----
FROM ${REGISTRY}/golang:1.26-alpine AS build
ARG HTTP_PROXY=http://mihomo.develop.svc.cluster.local:7890
ARG HTTPS_PROXY=http://mihomo.develop.svc.cluster.local:7890
ENV HTTP_PROXY=${HTTP_PROXY} \
    HTTPS_PROXY=${HTTPS_PROXY} \
    NO_PROXY=localhost,127.0.0.1,.svc.cluster.local,.svc,.nip.io,10.199.64.20,.develop.10.199.64.20.nip.io \
    GOPROXY=https://proxy.golang.org \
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
FROM ${REGISTRY}/alpine:${ALPINE}
# git is required at runtime: the push-mirror scheduler and gitbridge shell out
# to the git CLI. ca-certificates is needed for outbound TLS (imports/mirrors).
RUN apk add --no-cache ca-certificates git
# /data holds the SQLite DB (and any future on-disk state); mount a PVC there.
COPY --from=build /out/easy-vcs-server /usr/local/bin/easy-vcs-server
ENV EASY_VCS_HOME=/data
VOLUME /data
EXPOSE 8996
ENTRYPOINT ["/usr/local/bin/easy-vcs-server"]
CMD ["-addr", ":8996"]
