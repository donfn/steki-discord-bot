# syntax=docker/dockerfile:1
# Build with the repository root as the context.
FROM golang:1.26.10-alpine@sha256:87c65a688975c0b1d4585d204874c45ca78354670e3a5f11368c5a492303d696 AS builder
WORKDIR /app
COPY go.mod ./
COPY blastdoor ./blastdoor
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /blastdoor-server ./blastdoor/cmd

FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f
# libheif-tools converts HEIC photos, libwebp-tools decodes WebP images, and
# zstd does the compression. This is the only container that has them. The
# stamp comes first so that changing it, which
# .github/workflows/rebuild-blastdoor.yml does weekly, reruns the install past
# the build cache and picks up security fixes.
COPY blastdoor/rebuild-stamp /etc/blastdoor-rebuild-stamp
RUN apk upgrade --no-cache && apk add --no-cache libheif-tools libwebp-tools zstd && adduser -D -u 10001 blastdoor
COPY --from=builder /blastdoor-server /usr/local/bin/blastdoor
USER blastdoor
EXPOSE 8080
ENTRYPOINT ["blastdoor"]
