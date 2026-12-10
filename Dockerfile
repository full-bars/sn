# sn miner image. Published as :latest (and the version tags) by build.yml,
# and as the :miner alias by miner-image.yml for one release.
#
# Bakes the miner (cli/miner) in as the primary provider binary. The miner is
# the program whose usage is written as `provider ...` and which carries
# provide --all-operators, operators, auth --operator, wallet, claim,
# claim-daemon(-v2) and fleet.
#
# No status server, no published port: the miner dials outbound only.

# --- Build Stage ---
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS builder

 # Published images support linux/amd64 and linux/arm64.
ARG TARGETARCH
ARG VERSION=v.unknown
WORKDIR /app

# Install build dependencies
RUN apk add --no-cache git gcc musl-dev file

# Module manifests first, then the local replace trees the go.mod requires
# before `go mod download` (third_party/).
COPY go.mod go.sum ./
COPY third_party/ ./third_party/

RUN go mod download

# Copy the rest of the source
COPY . .

RUN GOOS=linux GOARCH=$TARGETARCH CGO_ENABLED=0 \
    go build -trimpath \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.VersionStamp=URNET_VERSION_STAMP=${VERSION}" \
    -o miner_bin ./cli/miner/ \
    && GOOS=linux GOARCH=$TARGETARCH CGO_ENABLED=0 \
    go build -trimpath \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.VersionStamp=URNET_VERSION_STAMP=${VERSION}" \
    -o urnet_tools_bin ./cmd/urnet-tools/ \
    && GOOS=linux GOARCH=$TARGETARCH CGO_ENABLED=0 \
    go build -trimpath \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.VersionStamp=URNET_VERSION_STAMP=${VERSION}" \
    -o urnet_docker_bin ./cmd/urnet-docker/ \
    && sh docker/check-elf-arch.sh "$TARGETARCH" \
       miner_bin urnet_tools_bin urnet_docker_bin

# --- Final Stage ---
FROM alpine:3.25

# Keep license paths consistent with release archives.
COPY LICENSE THIRD_PARTY_LICENSES.md /usr/share/doc/urnetwork/LICENSES/
COPY third_party/go-yamux/LICENSE third_party/go-yamux/LICENSE-BSD /usr/share/doc/urnetwork/LICENSES/third_party/go-yamux/
COPY third_party/go-substrate-rpc-client/LICENSE /usr/share/doc/urnetwork/LICENSES/third_party/go-substrate-rpc-client/
COPY third_party/go-substrate-rpc-client/gethrpc/COPYING third_party/go-substrate-rpc-client/gethrpc/COPYING.LESSER third_party/go-substrate-rpc-client/gethrpc/AUTHORS /usr/share/doc/urnetwork/LICENSES/third_party/go-substrate-rpc-client/gethrpc/

ARG TARGETARCH
ARG VERSION=v.unknown
WORKDIR /app

# Runtime dependencies: no vnStat and no busybox-extras (the traffic monitor
# was retired in the 3.23-fix line; telemetry is Prometheus via urnet-tools).
RUN apk update && apk add --no-cache \
    tzdata iputils dos2unix \
    jq tar curl htop wget procps \
    iptables net-tools bind-tools \
    ca-certificates ca-certificates-bundle bash \
    libcap-setcap libcap-getcap \
    gosu \
  && rm -rf /var/cache/apk/*

# Primary binary: the miner, exposed on PATH as `provider`, the name the
# update path and the platform archives use.
COPY --from=builder /app/miner_bin /app/urnetwork_${TARGETARCH}_stable
# Go client kept as urnet-tools-go; /usr/local/bin/urnet-tools is the
# dispatcher below, which routes update/idle-update (even after leading flags)
# to the verified shell update wrapper (/app/urnet-tools.sh), refuses
# host-only commands in the container, and sends everything else here.
COPY --from=builder /app/urnet_tools_bin /usr/local/bin/urnet-tools-go
# The previous default image shipped urnet-docker; kept so
# `docker exec <c> urnet-docker ...` and `--entrypoint urnet-docker` still work.
# It is a Docker-host tool and is normally installed on the host instead.
COPY --from=builder /app/urnet_docker_bin /usr/local/bin/urnet-docker

COPY docker/miner/healthcheck.sh /app/healthcheck.sh
COPY docker/miner/entrypoint.sh /app/entrypoint.sh
COPY docker/miner/start_miner.sh /app/start_miner.sh
COPY docker/miner/jwt_verify.sh /app/jwt_verify.sh
COPY docker/miner/provider_env.sh /app/provider_env.sh
# The shell update wrapper urnet-docker's in-place update expects at
# /app/urnet-tools.sh (it sed-patches it from the host).
COPY docker/miner/urnet-tools.sh /app/urnet-tools.sh
COPY docker/miner/urnet-tools-dispatch.sh /usr/local/bin/urnet-tools

# Shared docker/scripts helpers: the wrapper sources update_verify.sh, and
# the urnet-tools surface exposes proxy-health/proxy-traffic/logs.
COPY docker/scripts/update_verify.sh /app/update_verify.sh
COPY docker/scripts/proxy-health.sh /app/proxy-health.sh
COPY docker/scripts/proxy-traffic.sh /app/proxy-traffic.sh
COPY docker/scripts/logs.sh /app/logs.sh

RUN dos2unix /app/*.sh /usr/local/bin/urnet-tools && chmod +x /app/*.sh /usr/local/bin/urnet-tools \
    && ln -sf /app/urnetwork_${TARGETARCH}_stable /usr/local/bin/provider \
    && ln -sf /app/proxy-health.sh /usr/local/bin/proxy-health \
    && ln -sf /app/proxy-traffic.sh /usr/local/bin/proxy-traffic \
    && ln -sf /app/logs.sh /usr/local/bin/logs \
    && ln -sf /app/urnet-tools.sh /usr/local/bin/urnet-tools-sh \
    && ln -sf /app/update_verify.sh /usr/local/bin/update_verify.sh \
    && ln -sf /app/jwt_verify.sh /usr/local/bin/jwt_verify.sh

# State volume: a single known path an operator can mount.
VOLUME ["/root/.urnetwork"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=60s --retries=3 CMD ["/app/healthcheck.sh"]

ENTRYPOINT ["/app/entrypoint.sh"]
