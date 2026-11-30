# syntax=docker/dockerfile:1
# Build with the repository root as the context.
FROM golang:1.26.10-alpine@sha256:87c65a688975c0b1d4585d204874c45ca78354670e3a5f11368c5a492303d696 AS builder
WORKDIR /app
RUN apk add --no-cache gcc musl-dev sqlite-dev
COPY . .
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /registration ./cmd/registration

FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f
RUN apk add --no-cache ca-certificates sqlite-libs && adduser -D -u 10001 steki
COPY --from=builder /registration /usr/local/bin/registration
USER steki
EXPOSE 8080 8081
ENTRYPOINT ["registration"]
