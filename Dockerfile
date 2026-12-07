# wextract container — multi-arch (amd64 + arm64), CGO-free build.
#
# WHY CGO_ENABLED=0: the SQLite driver (modernc.org/sqlite) is pure Go, so
# the binary is static and cross-compiles for arm64 in the same pipeline
# that builds amd64 — no cgo toolchains, no qemu during go build. The
# runtime stage still needs a real Chromium for the headless tier, which
# is why it is debian-slim and not scratch.
FROM golang:1.26-bookworm AS build
ARG VERSION=dev
WORKDIR /src
# dependencies first: this layer caches when go.mod is unchanged
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.Version=${VERSION}" -o /out/wextract .

FROM debian:bookworm-slim
# Chromium for the headless fetch tier and JS pagination; fonts so pages
# that depend on font metrics render identically to a real browser
RUN apt-get update \
    && apt-get install -y --no-install-recommends chromium fonts-liberation \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/wextract /usr/local/bin/wextract
# state lives in /data so a bind mount survives upgrades
ENV WEXTRACT_ADDR=:8080 \
    WEXTRACT_DB=/data/wextract.db \
    WEXTRACT_CHROME=/usr/bin/chromium
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["wextract"]
