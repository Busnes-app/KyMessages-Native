# Multi-stage build for kymessages

# Pinned build toolchains; no generated WebAssembly is stored in the repository.
# Builders run on the build host and cross-compile, so an arm64 image needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS go-toolchain
FROM --platform=$BUILDPLATFORM rust:1.100.1-alpine@sha256:18f976945a72e7862f00f6aa3b3c96e4abb0db4316dbb098498b0eb1b936c915 AS rust-toolchain

# Stage 1: Build React PWA Frontend
FROM --platform=$BUILDPLATFORM node:26-alpine@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5 AS frontend-builder
COPY --from=go-toolchain /usr/local/go /usr/local/go
COPY --from=rust-toolchain /usr/local/cargo /usr/local/cargo
COPY --from=rust-toolchain /usr/local/rustup /usr/local/rustup
ENV CARGO_HOME=/usr/local/cargo RUSTUP_HOME=/usr/local/rustup
ENV PATH="/usr/local/go/bin:/usr/local/cargo/bin:$PATH"
RUN apk add --no-cache bash build-base
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
WORKDIR /app/web
COPY web/crypto/rust-toolchain.toml ./crypto/
# wasm-bindgen-cli's locked buf_redux/multipart dependencies emit future-Rust warnings.
# These are build-tool dependencies only; product Rust passes clippy with -D warnings.
RUN cd crypto && cargo +1.99.0 install --locked wasm-bindgen-cli --version 0.2.130
COPY web/package*.json ./
RUN npm ci
COPY web/ ./
COPY scripts/build-crypto.sh scripts/build-pqwasm.sh /app/scripts/
COPY internal/e2eeid /app/internal/e2eeid
RUN npm run build

# Stage 2: Build Go Standalone Binary
FROM go-toolchain AS backend-builder
ARG TARGETOS=linux TARGETARCH
ENV GOOS=$TARGETOS GOARCH=$TARGETARCH
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . ./
COPY --from=frontend-builder /app/web/dist ./web/dist
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o kymessages ./cmd/server

# The volume directories the runtime image needs; it has no shell to make them with.
FROM go-toolchain AS dirs
RUN mkdir -p /out/data /out/backups

# Stage 3: Minimal Production Container. Distroless static: CA certificates, tzdata, no shell.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
# Copied before WORKDIR so /app is root's, as before, not the base image's nonroot user's.
COPY --from=backend-builder /app/kymessages /app/kymessages
# /app/backups is the optional mount for sealed local capsules; KY_BACKUP_DIR is set by the
# operator (compose does), so an image run bare keeps no local copies.
# Never root: Compose runs it as the owner of ./data (KY_UID);
# a bare run uses 10001, which owns the image's own volumes.
COPY --from=dirs --chown=10001:10001 /out/data /app/data
COPY --from=dirs --chown=10001:10001 /out/backups /app/backups
WORKDIR /app
USER 10001:10001

ENV KY_PORT=8080
ENV KY_HOST=0.0.0.0
ENV KY_DATA_DIR=/app/data

EXPOSE 8080
VOLUME ["/app/data", "/app/backups"]

HEALTHCHECK CMD ["/app/kymessages", "healthcheck"]
ENTRYPOINT ["/app/kymessages"]
