# Stage 1: build the agent binary
FROM golang:1.26.12-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# cmd/unified-cd-agent go:embeds internal/shim/embedded/ucd-sh-<arch> (see
# docs/superpowers/specs/2026-07-12-step-shell-shim-design.md, Component
# 2/3, and the arch-tagged embed_amd64.go / embed_arm64.go) to inject into
# every job container it creates at /.ucd/ucd-sh. The committed
# ucd-sh-<arch> bytes are already in the build context (COPY . . above), so
# `go build ./cmd/unified-cd-agent` embeds them directly — no pre-build step.
# VERSION stamps internal/agent.Version, which the agent reports at
# registration and GET /api/v1/agents displays. Without it every containerised
# agent reports "dev" and a mid-upgrade fleet is indistinguishable.
# .github/workflows/release-docker.yml passes the release tag as a build arg.
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags "-X github.com/eirueimi/unified-cd/internal/agent.Version=${VERSION}" \
    -o /agent ./cmd/unified-cd-agent

# Stage 2: runtime with a shell (bash) for run: steps and git for uses: templates
FROM alpine:3.24
# See docs/reference/licenses.md for the licenses of the OS packages in this image.
LABEL org.opencontainers.image.source="https://github.com/eirueimi/unified-cd" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.base.name="docker.io/library/alpine:3.24"
RUN apk add --no-cache bash coreutils git ca-certificates docker-cli
COPY LICENSE NOTICE THIRD_PARTY_LICENSES /usr/share/doc/unified-cd/
COPY --from=build /agent /usr/local/bin/agent
ENTRYPOINT ["agent"]
