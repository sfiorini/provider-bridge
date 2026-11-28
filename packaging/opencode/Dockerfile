# syntax=docker/dockerfile:1
#
# Qualification and runner image for the pinned OpenCode ACP agent.
#
# This image packages exactly one pinned agent build. It does not contain the
# Provider Bridge, any provider credential, or any user configuration: the
# runner that will use it (story 3B) mounts credentials per instance and
# launches `opencode acp` over stdio.
#
# Reproducibility notes
#   * The agent archive is pinned by SHA-256 and verified before extraction.
#   * The base image must be pinned by digest at build time. Resolve it once on
#     the build host and pass it in, so the recipe never silently tracks a tag:
#
#       docker buildx imagetools inspect debian:bookworm-slim --format '{{.Manifest.Digest}}'
#       docker build \
#         --build-arg BASE_IMAGE=debian:bookworm-slim@sha256:<resolved-digest> \
#         -t providerbridge/opencode-acp:2.4.2-arm64 packaging/opencode
#
#   * Record the resulting image digest:
#
#       docker image inspect --format '{{.Id}} {{index .RepoDigests 0}}' providerbridge/opencode-acp:2.4.2-arm64
#
# Story 1C records the digests verified on the qualification host. This recipe
# has not been executed on a build host without a container runtime; the
# per-host digests must be filled in when the image is first built.

ARG BASE_IMAGE=debian:bookworm-slim
FROM ${BASE_IMAGE}

ARG TARGETARCH
ARG OPENCODE_VERSION=2.4.2
# sha256 of opencode-linux-arm64.tar.gz from the v2.4.2 release (SHA256SUMS).
ARG OPENCODE_ARCHIVE=opencode-linux-arm64.tar.gz
ARG OPENCODE_ARCHIVE_SHA256=bf8d18dde87224629341ff398e76c7c17216b9b406affc728b6c1a5c136abf93
# sha256 of the binary extracted from that archive, verified by the harness.
ARG OPENCODE_BINARY_SHA256=4104da08069f6157de98edd609a937ec419eca7252f2d31bc8608060c0834875

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN apt-get update \
 && apt-get install --yes --no-install-recommends ca-certificates curl \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /opt/opencode
RUN curl -fsSL -o "${OPENCODE_ARCHIVE}" \
      "https://github.com/anomalyco/opencode/releases/download/v${OPENCODE_VERSION}/${OPENCODE_ARCHIVE}" \
 && echo "${OPENCODE_ARCHIVE_SHA256}  ${OPENCODE_ARCHIVE}" | sha256sum -c - \
 && tar -xzf "${OPENCODE_ARCHIVE}" \
 && echo "${OPENCODE_BINARY_SHA256}  opencode" | sha256sum -c - \
 && chmod 0755 opencode \
 && rm -f "${OPENCODE_ARCHIVE}" \
 && ./opencode --version

# Distroless-style runtime hardening: unprivileged UID, no shell needed after
# install, writable state only under the runner-provided mounts.
RUN groupadd --gid 65532 agent \
 && useradd --uid 65532 --gid 65532 --home-dir /home/agent --create-home --shell /usr/sbin/nologin agent \
 && mkdir -p /home/agent/.cache /home/agent/.config /home/agent/.local/share /home/agent/.local/state \
 && chown -R 65532:65532 /home/agent
USER 65532:65532
ENV HOME=/home/agent \
    XDG_CONFIG_HOME=/home/agent/.config \
    XDG_DATA_HOME=/home/agent/.local/share \
    XDG_CACHE_HOME=/home/agent/.cache \
    XDG_STATE_HOME=/home/agent/.local/state \
    OPENCODE_DB=/home/agent/.local/share/opencode/opencode.db

# The agent is stateless between runs: the harness/runner supplies a fresh
# empty HOME and XDG tree per attempt and removes the workspace afterwards.
ENTRYPOINT ["/opt/opencode/opencode"]
CMD ["acp", "--log-level", "warn", "--print-logs"]
