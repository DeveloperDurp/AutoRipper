ARG GO_IMAGE=golang:1.27-bookworm
ARG DEBIAN_IMAGE=debian:bookworm-slim

# Stage 1: Build and unit-test the Go service
FROM ${GO_IMAGE} AS go-builder

WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal

RUN go test ./...

ARG APP_VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags="-s -w -X 'gitlab.durp.info/durfy/apps/autoripper/internal/version.Version=${APP_VERSION}'" \
    -o /out/autoripper ./cmd/autoripper

# Stage 2: Build headless MakeMKV CLI (makemkvcon + shared libs, no Qt GUI)
FROM ${DEBIAN_IMAGE} AS makemkv-builder

ARG MAKEMKV_OSS_VERSION=2.1.1
ARG MAKEMKV_BIN_VERSION=2.1.0
ARG APT_PROXY=""

RUN set -e; \
    set -- -o Acquire::http::Timeout=30 -o Acquire::Retries=3 -o Acquire::http::Pipeline-Depth=0; \
    if [ -n "${APT_PROXY}" ]; then \
        set -- "$@" -o "Acquire::http::Proxy=${APT_PROXY}"; \
    fi; \
    apt-get "$@" update && \
    apt-get "$@" install -y --no-install-recommends \
        build-essential ca-certificates curl pkg-config \
        libavcodec-dev libexpat1-dev libssl-dev zlib1g-dev && \
    rm -rf /var/lib/apt/lists/*

WORKDIR /tmp/makemkv
RUN curl -fsSL "https://download.makemkv.com/download/makemkv-oss-${MAKEMKV_OSS_VERSION}.tar.gz" -o makemkv-oss.tar.gz && \
    curl -fsSL "https://download.makemkv.com/download/makemkv-bin-${MAKEMKV_BIN_VERSION}.tar.gz" -o makemkv-bin.tar.gz && \
    tar -xzf makemkv-oss.tar.gz && \
    tar -xzf makemkv-bin.tar.gz

RUN cd "makemkv-oss-${MAKEMKV_OSS_VERSION}" && \
    ./configure --prefix=/usr --disable-gui && \
    make -j"$(nproc)" && \
    make DESTDIR=/rootfs install

RUN cd "makemkv-bin-${MAKEMKV_BIN_VERSION}" && \
    mkdir -p tmp && touch tmp/eula_accepted && \
    make PREFIX=/usr DESTDIR=/rootfs install

# Stage 3: Minimal runtime image
FROM ${DEBIAN_IMAGE}

# Copy MakeMKV artifacts before running apt-get so BuildKit serializes Stage 2 and
# Stage 3 apt traffic and avoids concurrent apt-cacher-ng cache-lock stalls.
COPY --from=makemkv-builder /rootfs/usr/bin/makemkvcon /usr/bin/makemkvcon
COPY --from=makemkv-builder /rootfs/usr/lib/ /usr/lib/
COPY --from=makemkv-builder /rootfs/usr/share/MakeMKV /usr/share/MakeMKV

ARG APT_PROXY=""

RUN set -e; \
    set -- -o Acquire::http::Timeout=30 -o Acquire::Retries=3 -o Acquire::http::Pipeline-Depth=0; \
    if [ -n "${APT_PROXY}" ]; then \
        set -- "$@" -o "Acquire::http::Proxy=${APT_PROXY}"; \
    fi; \
    apt-get "$@" update && \
    apt-get "$@" install -y --no-install-recommends \
        ca-certificates curl eject ffmpeg \
        libavcodec59 libavutil57 libexpat1 libssl3 zlib1g \
        udev util-linux && \
    rm -rf /var/lib/apt/lists/*

COPY --from=go-builder /out/autoripper /usr/local/bin/autoripper

RUN ldconfig && mkdir -p /output /config/.MakeMKV /state/cache

ENV HOME=/config \
    AUTORIPPER_ADDR=:8080 \
    AUTORIPPER_OUTPUT=/output \
    AUTORIPPER_CACHE=/state/cache \
    AUTORIPPER_AUTO_SCAN=true \
    AUTORIPPER_AUTO_EJECT=true \
    MAKEMKV_CONFIG_DIR=/config/.MakeMKV

EXPOSE 8080

VOLUME ["/output", "/config", "/state"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD curl -fsS http://127.0.0.1:8080/healthz >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/autoripper"]
