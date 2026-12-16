# syntax=docker/dockerfile:1

# Cross-compilation helpers: lets us build arm64 (and other) binaries natively on the
# build host instead of compiling the whole app under QEMU emulation
FROM --platform=$BUILDPLATFORM tonistiigi/xx:1.6.1 AS xx

# Static ffmpeg build, used to compress Discord clips that are over the upload limit
FROM mwader/static-ffmpeg:9.1-1@sha256:52d9dd0ea1d6521e6205634f27bb187860b1c5a4bb8f7f1279aded27184ae138 AS ffmpeg

FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
COPY --from=xx / /

# clang/lld for cross-compiling CGO, tzdata & certs are copied into the final image
RUN apk --no-cache add clang lld tzdata ca-certificates

ARG TARGETPLATFORM
# gcc & musl-dev (for the target architecture) required for matrix support
RUN xx-apk --no-cache add gcc musl-dev

WORKDIR /app

# Download modules in their own layer so they're cached until go.mod / go.sum change
COPY go.mod go.sum /app/
RUN go mod download

COPY . /app/

# Tag goolm & ldflags required for matrix support
ENV CGO_ENABLED=1
RUN --mount=type=cache,target=/root/.cache/go-build,id=go-build-$TARGETPLATFORM \
    xx-go build -tags "goolm" -trimpath -ldflags '-s -w -linkmode external -extldflags "-static"' -o /frigate-notify . && \
    xx-verify --static /frigate-notify

# Writable /tmp for the final scratch image (ffmpeg clip compression uses temp files)
RUN mkdir -p /rootfs/tmp && chmod 1777 /rootfs/tmp

FROM scratch

WORKDIR /app

COPY --from=build /frigate-notify /app/frigate-notify
COPY /templates /app/templates
COPY --from=build /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /rootfs/ /
COPY --from=ffmpeg /ffmpeg /usr/local/bin/ffmpeg

ENV PATH=/usr/local/bin

EXPOSE 8000

ENTRYPOINT [ "/app/frigate-notify" ]
