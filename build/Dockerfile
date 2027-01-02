## Builder stages run on the build platform and cross-compile to TARGETARCH,
## so multi-arch builds don't pay for QEMU emulation of cargo/rustc/go.
FROM --platform=$BUILDPLATFORM rust:bookworm@sha256:29fe4376919e25b7587a1063d7b521d9db735fc137d3cf30ae41eb326d209471 AS rust-builder-base
WORKDIR /app/external/diffgen
COPY external/diffgen/Cargo.toml external/diffgen/Cargo.lock ./
## cargo fetch only needs the manifests; a stub lib.rs keeps this layer
## cached across source-only changes
RUN mkdir -p src && touch src/lib.rs && cargo fetch

FROM rust-builder-base AS rust-builder
ARG BUILDARCH
ARG TARGETARCH
ENV CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_LINKER=x86_64-linux-gnu-gcc \
    CARGO_TARGET_AARCH64_UNKNOWN_LINUX_GNU_LINKER=aarch64-linux-gnu-gcc
RUN case "$TARGETARCH" in \
    amd64) echo x86_64-unknown-linux-gnu > /rust-target ;; \
    arm64) echo aarch64-unknown-linux-gnu > /rust-target ;; \
    *) echo "unsupported TARGETARCH: $TARGETARCH" >&2; exit 1 ;; \
    esac && \
    rustup target add "$(cat /rust-target)" && \
    if [ "$BUILDARCH" != "$TARGETARCH" ]; then \
    apt-get update && \
    case "$TARGETARCH" in \
    amd64) apt-get install -y --no-install-recommends gcc-x86-64-linux-gnu libc6-dev-amd64-cross ;; \
    arm64) apt-get install -y --no-install-recommends gcc-aarch64-linux-gnu libc6-dev-arm64-cross ;; \
    esac && \
    rm -rf /var/lib/apt/lists/*; \
    fi
COPY external/diffgen/src ./src
## cgo links target/release/libdiffgen.a by fixed path, so place the
## cross-compiled staticlib where a native build would put it
RUN cargo build --release --target "$(cat /rust-target)" && \
    mkdir -p target/release && \
    cp "target/$(cat /rust-target)/release/libdiffgen.a" target/release/libdiffgen.a

FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS builder-base
WORKDIR /app

COPY go.mod /app/go.mod
COPY go.sum /app/go.sum
RUN go mod download

FROM builder-base AS builder

ARG VERSION
ARG BUILDARCH
ARG TARGETARCH
RUN if [ "$BUILDARCH" != "$TARGETARCH" ]; then \
    apt-get update && \
    case "$TARGETARCH" in \
    amd64) apt-get install -y --no-install-recommends gcc-x86-64-linux-gnu libc6-dev-amd64-cross ;; \
    arm64) apt-get install -y --no-install-recommends gcc-aarch64-linux-gnu libc6-dev-arm64-cross ;; \
    *) echo "unsupported TARGETARCH: $TARGETARCH" >&2; exit 1 ;; \
    esac && \
    rm -rf /var/lib/apt/lists/*; \
    fi

COPY ./ ./

COPY --from=rust-builder /app/external/diffgen/target/release ./external/diffgen/target/release

## Keep compiler scratch out of mode=max layer exports. GHA does not persist
## this mount across fresh builders; dependency layers remain cacheable.
RUN --mount=type=cache,id=config-db-go-${TARGETARCH},target=/root/.cache/go-build \
    if [ "$BUILDARCH" != "$TARGETARCH" ]; then \
    case "$TARGETARCH" in \
    amd64) export CC=x86_64-linux-gnu-gcc ;; \
    arm64) export CC=aarch64-linux-gnu-gcc ;; \
    esac; \
    fi && \
    CGO_ENABLED=1 GOOS=linux GOARCH="$TARGETARCH" make build-prod && \
    GOOS=linux GOARCH="$TARGETARCH" make plugins

FROM flanksource/base-image:0.8.1@sha256:f5f0945741678d7702eb13da393102dbdd10a19fb20b6e06a7efe241d5395173

WORKDIR /app

COPY --from=builder /app/.bin/config-db /app
COPY --from=builder /app/.bin/plugins /app/plugins
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/


RUN mkdir -p /opt/database && \
  (groupmod -n catalog ubuntu 2>/dev/null || groupadd --gid 1000 catalog) && \
  (usermod -l catalog -d /var/lib/catalog -m ubuntu 2>/dev/null || useradd catalog --uid 1000 -g catalog -m -d /var/lib/catalog) && \
  chown -R 1000:1000 /opt/database && chown -R 1000:1000 /app


USER catalog:catalog

ENV CONFIG_PLUGINS_DIR=/app/plugins

RUN /app/config-db go-offline
ENTRYPOINT ["/app/config-db"]
