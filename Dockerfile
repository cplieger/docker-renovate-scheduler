# check=error=true
FROM golang:1.27-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS go-builder
ENV GOTOOLCHAIN=auto

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY *.go ./
# The release pipeline passes the channel tag; a local build reports dev.
ARG BUILD_VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${BUILD_VERSION}" -o /docker-renovate-scheduler .
COPY LICENSE NOTICE ./
COPY scripts/collect-licenses.sh scripts/
RUN --mount=type=cache,target=/go/pkg/mod \
    sh scripts/collect-licenses.sh --name docker-renovate-scheduler .

FROM renovate/renovate:45.49.13@sha256:12d1ab8d802d50c5232c592a40ae1df628d00ae6ada74b56c0fa53a9e383de73

USER root

# Renovate reaches the docker CLI only under binarySource=docker; this image
# runs binarySource=install, so the binary is dead weight Trivy still scans.
# find drives the removal because containerbase moves the paths between releases.
# The last test pins the entrypoint runner.go routes every child through.
RUN [ -n "$(find /opt/containerbase -name docker)" ] \
    && find /opt/containerbase -name docker -prune -exec rm -rf {} + \
    && rm -f /usr/local/bin/docker \
    && ! command -v docker \
    && [ -z "$(find /opt/containerbase -name docker 2>/dev/null)" ] \
    && test -x /usr/local/sbin/renovate-entrypoint.sh

# `renovate --version` exits 0 on a release whose module graph is broken
# (44.64.0 imported `tar` from a devDependency, renovatebot/renovate#45699);
# importing the registries fails the build instead.
RUN node --input-type=module -e \
    'const dir = "/usr/local/renovate/dist/modules"; \
     for (const m of ["datasource", "manager", "platform", "versioning"]) { \
       await import(dir + "/" + m + "/index.js"); \
     }'

# upgrade never removes packages, so native driver builds during lockfile
# maintenance keep working.
ARG PKG_REFRESH=static
RUN echo "OS package refresh: ${PKG_REFRESH}" \
    && apt-get update && apt-get upgrade -y && rm -rf /var/lib/apt/lists/*

# Owned by the base's non-root user so a fresh bind mount is writable.
RUN mkdir -p /data && chown 12021:0 /data && chmod 0775 /data
ENV RENOVATE_BASE_DIR=/data
# Renovate takes a persisted clone's default branch from its local origin/HEAD,
# which a plain fetch never moves, so a repository whose default branch changed
# would keep being read from the old one.
RUN git config --system fetch.followRemoteHEAD always

# A non-default runtime UID cannot write /opt/containerbase/tools (12021:root),
# so Renovate's on-demand Go install fails and every Go PR ships a stale go.sum;
# installed as root, Go is usable by any UID (docs/configuration.md "Running as another user").
# renovate: datasource=golang-version depName=go
ARG GOLANG_VERSION=1.27.5
RUN install-tool golang "${GOLANG_VERSION}"

COPY --chmod=755 --from=go-builder /docker-renovate-scheduler /usr/local/bin/docker-renovate-scheduler
COPY --from=go-builder /out/usr/share/licenses /usr/share/licenses

USER 12021

# Renovate resolves its default config.js against the working directory; this
# is the mount path published in README.md.
WORKDIR /usr/src/app

# No ENTRYPOINT: the base's chain ends `exec dumb-init -- CMD`. runner.go
# routes each Renovate run back through the same entrypoint, and its
# DUMB_INIT_SETSID=0 keeps the run inside the process group the command
# runner stops.

# HEALTHCHECK bypasses the entrypoint, so it needs the absolute path.
HEALTHCHECK --interval=30s --timeout=5s --retries=3 --start-period=10m \
    CMD ["/usr/local/bin/docker-renovate-scheduler", "health"]
CMD ["docker-renovate-scheduler", "daemon"]
