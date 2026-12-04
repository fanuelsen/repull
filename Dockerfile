# Stage 1: Build
# The builder base image is pinned by digest: a compromised or re-pushed base
# tag would end up inside the shipped repull binary. The runtime stage is
# scratch, so there is no runtime base image to pin.
# Renovate keeps tag and digest current (pinDigests in renovate.json).
FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS builder

# GOTOOLCHAIN=local: never download a different toolchain mid-build.
ENV GOTOOLCHAIN=local CGO_ENABLED=0

WORKDIR /build

# No third-party modules: nothing to download, so no separate module layer
COPY . .

# Build static binary (stripped, reproducible: no VCS stamping, trimmed paths).
# timetzdata embeds the standard library's time zone database: the scratch
# image has none, and without it TZ is ignored and --schedule runs in UTC.
# --network=none enforces a hermetic build: nothing is fetched.
ARG VERSION=dev
RUN --network=none CGO_ENABLED=0 go build -tags timetzdata -trimpath -buildvcs=false \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o /repull ./cmd/repull

# Stage 2: Runtime
FROM scratch

# CA bundle for HTTPS; the digest-pinned builder image already ships it
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /repull /repull

# Keeps a mounted Docker config at /home/repull/.docker/config.json valid
ENV HOME=/home/repull

# Label so the running container can identify itself
LABEL io.repull.app="true"

USER 1000:1000

# No HEALTHCHECK on purpose: repull is a sleep-mostly loop, not a server.
# If the process dies the container exits and the restart policy handles it;
# a check like "kill -0 1" can never fail and only reports a misleading
# "healthy".

ENTRYPOINT ["/repull"]
