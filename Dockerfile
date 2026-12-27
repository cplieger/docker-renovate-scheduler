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

# The test binary alone, which tests/image-test.sh exports with
# `--target drs-test --output` to run the tests that need the image's
# deployed capabilities inside the image. No later stage copies from these
# two, so the release build never builds them.
FROM go-builder AS drs-test-build
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go test -c -o /drs.test .

FROM scratch AS drs-test
COPY --from=drs-test-build /drs.test /drs.test

FROM renovate/renovate:45.44.5@sha256:cd8c4b60e1fd612ad9d571919d31b55c8c628c1535fb3bd3801a8a105cf25d51

USER root

# Renovate reaches the docker CLI only under binarySource=docker; drs forces
# binarySource=global, so the binary is dead weight Trivy still scans.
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

# drs keeps its own files in /data/drs and each run's in /data/state/<uid>;
# 0711 lets a run pass through to its own folder without listing the others.
# Renovate takes a persisted clone's default branch from its local origin/HEAD,
# which a plain fetch never moves, so a repository whose default branch changed
# would keep being read from the old one.
RUN install -d -m 0711 /data \
    && git config --system fetch.followRemoteHEAD always

# drs forces binarySource=global, so Renovate installs no tool and uses the
# ones on PATH; the image bakes them as root, read-only to every run: each
# tool the lock files of the installation need.
# renovate: datasource=golang-version depName=go
ARG GOLANG_VERSION=1.27.5
# containerbase's npm installs into a node of its own, beside Renovate's.
# renovate: datasource=node-version depName=node
ARG NODE_VERSION=26.15.1
# renovate: datasource=npm depName=npm
ARG NPM_VERSION=12.2.3
# containerbase's uv installs into its python.
# renovate: datasource=github-releases depName=containerbase/python-prebuild
ARG PYTHON_VERSION=3.15.3
# renovate: datasource=pypi depName=uv
ARG UV_VERSION=0.14.0
# Each tool's licence joins the image's licence tree; Go's is there already.
RUN install-tool golang "${GOLANG_VERSION}" \
    && install-tool node "${NODE_VERSION}" \
    && install-tool npm "${NPM_VERSION}" \
    && install-tool python "${PYTHON_VERSION}" \
    && install-tool uv "${UV_VERSION}" \
    && t=/opt/containerbase/tools py="python${PYTHON_VERSION%.*}" \
    && install -D -m 0644 "$t/node/${NODE_VERSION}/LICENSE" /usr/share/licenses/node/LICENSE \
    && install -D -m 0644 "$t/npm/${NPM_VERSION}/${NODE_VERSION}/node_modules/npm/LICENSE" /usr/share/licenses/npm/LICENSE \
    && install -D -m 0644 "$t/python/${PYTHON_VERSION}/lib/$py/LICENSE.txt" /usr/share/licenses/python/LICENSE.txt \
    && install -D -m 0644 -t /usr/share/licenses/uv \
        "$t/uv/${UV_VERSION}/${PYTHON_VERSION}/lib/$py/site-packages/uv-${UV_VERSION}.dist-info/licenses/LICENSE-APACHE" \
        "$t/uv/${UV_VERSION}/${PYTHON_VERSION}/lib/$py/site-packages/uv-${UV_VERSION}.dist-info/licenses/LICENSE-MIT"

COPY --chmod=755 --from=go-builder /docker-renovate-scheduler /usr/local/bin/docker-renovate-scheduler
COPY --from=go-builder /out/usr/share/licenses /usr/share/licenses

# drs starts each Renovate run as its own UID, which takes SETUID, SETGID and
# CHOWN; the Compose file drops every other capability.
# hadolint ignore=DL3002
USER 0

# Renovate resolves its default config.js against the working directory; this
# is the mount path published in README.md.
WORKDIR /usr/src/app

# No ENTRYPOINT: the base's chain ends `exec dumb-init -- CMD`. Each
# Renovate run's worker starts it through the same entrypoint, with
# DUMB_INIT_SETSID=0 so dumb-init does not detach Renovate into a new session.

# HEALTHCHECK bypasses the entrypoint, so it needs the absolute path.
HEALTHCHECK --interval=30s --timeout=5s --retries=3 --start-period=10m \
    CMD ["/usr/local/bin/docker-renovate-scheduler", "health"]
CMD ["docker-renovate-scheduler", "daemon"]
