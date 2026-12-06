# ---------- stage 1: compile the Go program ----------
# This is where Go is used. Full toolchain, thrown away afterwards.
# Exact patch version, kept in step with go.mod's `go` line. The floating
# golang:1.27-bookworm tag resolved to a stale locally cached 1.27.0 and broke
# the build after go.mod moved to 1.27.3 for its CVE fixes (2026-12-06).
FROM golang:1.27.3-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# The commit the image was built from, for GET /admin/status. .git is not in
# the build context (.dockerignore), so Go cannot stamp it itself; compose
# passes GIT_SHA (see docker-compose.yml).
ARG GIT_SHA=unknown
RUN CGO_ENABLED=0 go build -ldflags "-X main.version=${GIT_SHA}" -o /out/extractor .

# ---------- stage 2: the image ----------
#
# Correction, logged 2026-12-06 (stage 9 Phase 5): this image used to carry
# every Mendix version in mx-versions.txt, fetched and trimmed in an mx-fetch
# stage during the build. That stage's 1.6 GB-per-version downloads are where
# the 100+ GB of Docker build cache came from, and adding a version meant a
# rebuild. Versions now live on the mera-mx volume (/opt/mx) and are installed
# at runtime by an admin job running the same fetch-mx.sh, so this image
# carries the installer instead of its output. mxcli likewise lives on the
# mera-mxcli volume (/opt/mxcli). mx-versions.txt is the seed list: installed
# at startup when /opt/mx is empty. For an offline image with the versions
# inside, build the `bundled` target below.
FROM debian:bookworm-slim AS runtime
ARG TARGETARCH=amd64

# git for /extract; curl, tar, gzip, coreutils for fetch-mx.sh (run by the
# install job); libicu72 for mx itself (bookworm's ICU, confirmed:
# packages.debian.org/bookworm/libicu72 — mx needs real ICU data, see
# fetch-mx.sh's header for why invariant globalization does not work).
RUN apt-get update && apt-get install -y --no-install-recommends \
      git ca-certificates curl tar gzip coreutils findutils \
      libicu72 \
    && rm -rf /var/lib/apt/lists/*

COPY scripts/fetch-mx.sh mx-versions.txt /usr/local/lib/mera/

# The compiled binary from stage 1. No Go toolchain in this image.
COPY --from=build /out/extractor /usr/local/bin/extractor

# /opt/mx and /opt/mxcli exist and belong to the extractor user BEFORE the
# volumes are mounted: a fresh named volume copies the ownership (and the
# contents) of the image directory it is mounted on. Created as root, every
# install would fail with a permission error that looks like a download
# problem.
RUN useradd -m -u 10001 extractor \
    && mkdir -p /opt/mx /opt/mxcli /work \
    && chown 10001:10001 /opt/mx /opt/mxcli /work
USER extractor
WORKDIR /work
ENV MERA_WORK_ROOT=/work \
    MERA_MX_ROOT=/opt/mx \
    MERA_MXCLI_ROOT=/opt/mxcli \
    MERA_FETCH_MX=/usr/local/lib/mera/fetch-mx.sh \
    MERA_MX_SEED_FILE=/usr/local/lib/mera/mx-versions.txt \
    MX_FETCH_SCRATCH=/work/.mx-fetch-scratch

# mx / mxbuild are .NET. On an unhandled crash — a stack overflow in
# MprStats on some models does exactly this (see MERA-session-status.md's
# analyze-mpr incident) — the runtime's createdump writes a full-heap
# minidump, ~1.8 GB, into the child's working directory under /work. We do
# not debug the .NET side from cores; turn them off. The kernel-core path is
# closed separately by `ulimits: core: 0` in docker-compose.yml.
ENV DOTNET_DbgEnableMiniDump=0

EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/extractor"]

# ---------- optional: an offline image with the versions inside ----------
#
#   docker build --target bundled -t mera-extractor:bundled .
#
# Not built by default (compose targets `runtime`). The mx-fetch stage runs
# fetch-mx.sh add-trimmed-version once per line of mx-versions.txt, discarding
# each version's ~1.6 GB scratch right away. The bundled image puts the results
# and an mxcli in /opt/mx and /opt/mxcli; mounted on fresh volumes, Docker
# copies them in, so the startup seed finds versions already there and
# downloads nothing.
#
# Same base image as `runtime` on purpose: trial-trim actually runs mx to
# confirm it starts, so it is validated against the real target environment.
FROM debian:bookworm-slim AS mx-fetch
RUN apt-get update && apt-get install -y --no-install-recommends \
      curl ca-certificates tar libicu72 \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /build
COPY scripts/fetch-mx.sh mx-versions.txt ./
ENV MX_FETCH_SCRATCH=/build/.mx-fetch-scratch
ENV MX_BINARIES_DIR=/build/.mx-binaries
RUN --mount=type=cache,target=/mxcache,sharing=locked \
    set -eux; \
    chmod +x fetch-mx.sh; \
    while IFS= read -r v <&3 || [ -n "$v" ]; do \
      v="$(echo "$v" | sed 's/#.*//' | xargs)"; \
      [ -z "$v" ] && continue; \
      if [ -x "/mxcache/$v/modeler/mx" ]; then \
        echo "== cache hit: $v =="; \
      else \
        echo "== building: $v =="; \
        ./fetch-mx.sh add-trimmed-version "$v" </dev/null; \
        ./fetch-mx.sh clean "$v" </dev/null; \
        mkdir -p "/mxcache/$v"; \
        cp -a "/build/.mx-binaries/$v/." "/mxcache/$v/"; \
      fi; \
      mkdir -p "/build/.mx-binaries/$v"; \
      cp -a "/mxcache/$v/." "/build/.mx-binaries/$v/"; \
    done 3< mx-versions.txt; \
    [ -n "$(ls -A /build/.mx-binaries 2>/dev/null)" ] \
      || { echo "mx-versions.txt produced no versions"; exit 1; }; \
    du -sh /build/.mx-binaries/*

FROM runtime AS bundled
ARG TARGETARCH=amd64
ARG MXCLI_VERSION=latest
COPY --from=mx-fetch --chown=10001:10001 /build/.mx-binaries /opt/mx
# Same layout the runtime installer writes: /opt/mxcli/<tag>/mxcli + current.
RUN set -eux; \
    if [ "$MXCLI_VERSION" = "latest" ]; then \
      url="https://github.com/mendixlabs/mxcli/releases/latest/download/mxcli-linux-${TARGETARCH}"; \
    else \
      url="https://github.com/mendixlabs/mxcli/releases/download/${MXCLI_VERSION}/mxcli-linux-${TARGETARCH}"; \
    fi; \
    curl -fsSL --retry 3 --retry-delay 2 -o /tmp/mxcli "$url"; \
    chmod +x /tmp/mxcli; \
    tag="$(/tmp/mxcli --version | grep -o 'v[0-9][0-9.]*[0-9A-Za-z.-]*' | head -1)"; \
    mkdir -p "/opt/mxcli/$tag"; \
    mv /tmp/mxcli "/opt/mxcli/$tag/mxcli"; \
    ln -s "$tag" /opt/mxcli/current; \
    ls -l /opt/mxcli

## Debug configuration

FROM golang:1.27.3-bookworm AS delve
RUN go install github.com/go-delve/delve/cmd/dlv@latest

FROM build AS build-debug
RUN CGO_ENABLED=0 go build -gcflags="all=-N -l" -o /out/extractor-debug .

FROM runtime AS debug
USER root
COPY --from=delve /go/bin/dlv /usr/local/bin/dlv
COPY --from=build-debug /out/extractor-debug /usr/local/bin/extractor
USER extractor
# 8080 (the app) is inherited from the runtime stage; 2345 is delve's protocol.
EXPOSE 2345
# --only-same-user=false: headless dlv otherwise rejects a TCP client that is
# not the OS user that started the server, which an IDE attaching into the
# container is not. Safe here because 2345 is published localhost-only.
ENTRYPOINT ["dlv", "exec", "/usr/local/bin/extractor", \
  "--headless", "--listen=:2345", "--api-version=2", "--accept-multiclient", \
  "--only-same-user=false", "--", "--continue"]