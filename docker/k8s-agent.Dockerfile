# Stage 1: Build Go binary
FROM golang:1.26.11-alpine AS go-build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# VERSION stamps internal/agent.Version — the same variable the host agent
# uses, since the k8s-agent registers through the same client and reports it in
# GET /api/v1/agents. ucd-sh below carries no version variable, so it is not
# stamped. .github/workflows/release-docker.yml passes the release tag.
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags "-X github.com/eirueimi/unified-cd/internal/agent.Version=${VERSION}" \
    -o /k8s-agent ./cmd/k8s-agent
# /ucd-sh ships alongside the agent binary so the k8s init container (this
# same image, see docs/superpowers/specs/2026-07-12-step-shell-shim-design.md
# Component 3) can self-install it into the shared /.ucd emptyDir via
# `/ucd-sh --install /.ucd/ucd-sh` — no go:embed needed on this binary.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o /ucd-sh ./cmd/ucd-sh

# Stage 2: Minimal runtime image
FROM gcr.io/distroless/static-debian12
# See docs/reference/licenses.md for the licenses of the OS packages in this image.
LABEL org.opencontainers.image.source="https://github.com/eirueimi/unified-cd" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.base.name="gcr.io/distroless/static-debian12"
COPY LICENSE NOTICE THIRD_PARTY_LICENSES /usr/share/doc/unified-cd/
COPY --from=go-build /k8s-agent /k8s-agent
COPY --from=go-build /ucd-sh /ucd-sh
ENTRYPOINT ["/k8s-agent"]
