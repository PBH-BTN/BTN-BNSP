FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
ARG TARGETARCH
RUN CGO_ENABLED=0 GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /btn-bnsp .

FROM alpine:3.23
RUN mkdir /data && chown 10001:10001 /data
COPY --from=build /btn-bnsp /usr/local/bin/
COPY --chmod=755 <<'EOF' /usr/local/bin/start
#!/bin/sh
set -eu
umask 077
if [ -z "${BNSP_TOKEN:-}" ]; then
    if [ ! -s /data/token ]; then
        od -An -N32 -tx1 /dev/urandom | tr -d ' \n' > /data/token.tmp
        mv /data/token.tmp /data/token
    fi
    export BNSP_GENERATED_TOKEN="$(cat /data/token)"
fi
exec btn-bnsp -db /data/torrents.sqlite -web :8080 -port "${BNSP_PORT:-6881}" "$@"
EOF
USER 10001:10001
EXPOSE 6881/tcp 6881/udp 8080/tcp
ENTRYPOINT ["/usr/local/bin/start"]
