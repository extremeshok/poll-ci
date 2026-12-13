# syntax=docker/dockerfile:1
#
# poll-ci engine image: the static binary + git + the Docker CLI. Checks
# themselves run in the repo-declared image via the mounted Docker socket, so
# this image stays tiny.

# --- build stage ------------------------------------------------------------
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=docker
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/poll-ci .

# --- runtime stage ----------------------------------------------------------
# apk upgrade picks up post-release security fixes for the base packages — a
# stale base is exactly how image scans (trivy etc.) start blocking deploys.
FROM alpine:3.25
RUN apk -U upgrade --no-cache && \
    apk add --no-cache ca-certificates git docker-cli tini
COPY --from=build /out/poll-ci /usr/local/bin/poll-ci
ARG VERSION=docker
LABEL org.opencontainers.image.source="https://github.com/extremeshok/poll-ci" \
      org.opencontainers.image.version="${VERSION}"

# State (the tested-SHA set) lives here; mount a volume to persist it.
ENV WORK_DIR=/var/lib/poll-ci
VOLUME /var/lib/poll-ci

HEALTHCHECK --interval=15s --timeout=5s --start-period=15s --retries=3 CMD ["poll-ci", "--health"]

# tini reaps any stray children and forwards signals for a clean shutdown.
ENTRYPOINT ["/sbin/tini", "--", "poll-ci"]
