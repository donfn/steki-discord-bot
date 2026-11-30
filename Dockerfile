# syntax=docker/dockerfile:1
FROM golang:1.26.10-alpine@sha256:87c65a688975c0b1d4585d204874c45ca78354670e3a5f11368c5a492303d696 AS builder
WORKDIR /app
RUN apk add --no-cache gcc musl-dev sqlite-dev
COPY . .
# -s -w drop the symbol table and DWARF data: a smaller image and fewer pages
# for the loader to map, with no effect on behaviour.
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o web ./cmd/web

FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f
RUN apk add --no-cache ca-certificates sqlite-libs \
 && adduser -D -u 10001 steki
WORKDIR /app
COPY --from=builder /app/web .
USER steki
# 8080 is public; 8081 is the internal API, reachable only on the private network.
EXPOSE 8080 8081
ENTRYPOINT ["./web"]
