# syntax=docker/dockerfile:1
# One image for the watcher, isolated checks and standalone Docker commands.
ARG GO_IMAGE=mirror.gcr.io/library/golang:1.27.5-alpine3.25@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY *.go dashboard.html ./
ARG VERSION=docker
ARG TARGETOS TARGETARCH
RUN --mount=type=tmpfs,target=/tmp CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOCACHE=/tmp/cache go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" -o /out/poll-ci .

# Keep tool dependencies out of the watcher module and the final filesystem.
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS leaks
WORKDIR /src
COPY deploy/gitleaks/go.mod deploy/gitleaks/go.sum ./
ARG TARGETOS TARGETARCH
RUN --mount=type=tmpfs,target=/tmp export GOMAXPROCS=2 GOCACHE=/tmp/cache GOMODCACHE=/tmp/mod \
 && go mod download && go mod verify \
 && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath \
    -ldflags="-s -w -X github.com/zricethezav/gitleaks/v8/version.Version=8.30.1-poll-ci.1" \
    -o /out/gitleaks github.com/zricethezav/gitleaks/v8

FROM scratch AS hadolint-amd64
ADD --checksum=sha256:a61d39d96e6567f80066a978f37374116392ebae7024f1e09130eb1c96402244 https://github.com/hadolint/hadolint/releases/download/v2.16.1/hadolint-linux-x86_64 /hadolint
FROM scratch AS hadolint-arm64
ADD --checksum=sha256:1456de767eff1cdd566a4a2f73d600f98d9f7af7e010212de98b40a02e02802e https://github.com/hadolint/hadolint/releases/download/v2.16.1/hadolint-linux-arm64 /hadolint
FROM hadolint-${TARGETARCH} AS hadolint

FROM mirror.gcr.io/library/node:26.15.0-alpine3.25@sha256:86e5f875d14818ce8131f24a3e8936c20694140045b8f03b645e60534852424e AS node
FROM ${GO_IMAGE} AS runtime
RUN apk upgrade --no-cache && apk add --no-cache \
    bash ca-certificates coreutils curl diffutils findutils flock g++ git grep \
    jq linux-headers make openssl python3 sed shellcheck tar pkgconf \
    pixman-dev cairo-dev pango-dev libjpeg-turbo-dev giflib-dev \
 && addgroup -S -g 10001 runner && adduser -S -D -u 10001 -G runner runner \
 && mkdir -p /repo && chown runner:runner /go /repo
COPY --from=node /usr/local/bin/node /usr/local/bin/
COPY --from=node /usr/local/include/node /usr/local/include/node
ADD --checksum=sha256:8e603aa87c70d36e497004f0dec63111511cb61b7d65ace12e10ea791599286c --chmod=0644 https://raw.githubusercontent.com/nodejs/node/v26.15.0/LICENSE /usr/local/share/doc/node/LICENSE
RUN apk add --no-cache docker-cli tini patch
COPY --from=hadolint --chmod=0755 /hadolint /usr/local/bin/
COPY --from=leaks /out/gitleaks /usr/local/bin/
ADD --checksum=sha256:589ed823e9a84c56feb95ac58e7cf384626b9cbf4fda2a907bc36e103de1bad2 --chmod=0644 https://raw.githubusercontent.com/hadolint/hadolint/v2.16.1/LICENSE /usr/local/share/doc/hadolint/LICENSE
ADD --checksum=sha256:e3884b252b3bfc045e55be43a34d1e80da070bc6f804ac95bf4660e97d62ebc6 --chmod=0644 https://raw.githubusercontent.com/gitleaks/gitleaks/v8.30.1/LICENSE /usr/local/share/doc/gitleaks/LICENSE
COPY LICENSE /usr/local/share/doc/poll-ci/LICENSE
COPY --from=build /out/poll-ci /usr/local/bin/
COPY --chmod=0755 deploy/entrypoint.sh /usr/local/bin/poll-ci-entrypoint
ARG VERSION=docker
LABEL org.opencontainers.image.source="https://github.com/extremeshok/poll-ci" \
      org.opencontainers.image.title="poll-ci" \
      org.opencontainers.image.description="Self-hosted GitHub CI watcher and Go, Node.js, Python and native build environment" \
      org.opencontainers.image.revision="${VERSION}" \
      org.opencontainers.image.version="${VERSION}"
WORKDIR /
ENV WORK_DIR=/var/lib/poll-ci
VOLUME /var/lib/poll-ci
HEALTHCHECK --interval=15s --timeout=5s --start-period=15s --retries=3 CMD ["poll-ci", "--health"]
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/poll-ci-entrypoint"]
