# The runner is the default primary container for isolated jobs: a toolbox of
# third-party CLIs, not a unified-cd binary. It is the one released image with
# no Go build and therefore no version variable to stamp with -ldflags. Agents find
# it by tag instead: each derives the tag from its own stamped version (see
# docs/operator-manual/operations.md "Default images and the pause image digest"),
# which works because release-docker.yml tags this image with the release tag like
# every other image.
FROM debian:12-slim
# See docs/reference/licenses.md for the licenses of the OS packages in this image.
LABEL org.opencontainers.image.source="https://github.com/eirueimi/unified-cd" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.base.name="docker.io/library/debian:12-slim"
COPY LICENSE NOTICE THIRD_PARTY_LICENSES /usr/share/doc/unified-cd/

ARG TARGETARCH

RUN apt-get update && apt-get install -y --no-install-recommends \
    git \
    openssh-client \
    curl \
    wget \
    ca-certificates \
    jq \
    make \
    unzip \
    tar \
    xz-utils \
    openssl \
    gnupg \
  && rm -rf /var/lib/apt/lists/*

# yq (YAML processor) - multi-arch, pinned release
ARG YQ_VERSION=v4.54.1
RUN curl -fsSL "https://github.com/mikefarah/yq/releases/download/${YQ_VERSION}/yq_linux_${TARGETARCH}" \
    -o /usr/local/bin/yq && chmod +x /usr/local/bin/yq

# kubectl via pkgs.k8s.io v1.32
RUN curl -fsSL https://pkgs.k8s.io/core:/stable:/v1.32/deb/Release.key \
    | gpg --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg && \
    echo 'deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/v1.32/deb/ /' \
    > /etc/apt/sources.list.d/kubernetes.list && \
    apt-get update && apt-get install -y --no-install-recommends kubectl \
    && rm -rf /var/lib/apt/lists/*

CMD ["/bin/bash"]
