# syntax=docker/dockerfile:1
#
# Qualification and runner image for the pinned OpenCode ACP agent.
#
# This image packages exactly one pinned agent build. It does not contain the
# Provider Bridge runtime, any provider credential, or any user configuration:
# the runner that will use it mounts credentials per instance and launches
# `opencode acp` over stdio.
#
# Build from the REPOSITORY ROOT so both the vendored upstream notice and the
# repository license are inside the build context:
#
#   docker buildx imagetools inspect debian:bookworm-slim --format '{{.Manifest.Digest}}'
#   docker build \
#     --build-arg BASE_IMAGE=debian:bookworm-slim@sha256:<resolved-digest> \
#     --build-arg TARGETARCH=amd64 \
#     -f packaging/opencode/Dockerfile \
#     -t providerbridge/opencode-acp:2.4.2-amd64 .
#
# Reproducibility and supply-chain rules
#   * The base image is pinned by digest. BASE_IMAGE has no tag default: the
#     build cannot resolve a base without a caller-supplied digest, and a RUN
#     guard re-checks the format so a mutable tag can never slip in.
#   * The agent archive and the binary inside it are pinned per architecture by
#     SHA-256, and the archive is checked to contain exactly the expected entry
#     before extraction. TARGETARCH selects the entry; an unsupported
#     architecture fails the build instead of silently shipping a binary built
#     for another platform.
#   * The upstream MIT notice is vendored at packaging/opencode/LICENSE.opencode
#     and verified by digest at build time. The release archives contain only
#     the `opencode` binary (verified for both architectures), so the image must
#     carry the notice itself; the repository's own GPL-3.0 LICENSE is included
#     as well because this recipe is part of that distribution.

ARG BASE_IMAGE
FROM ${BASE_IMAGE}

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

# Re-declared after FROM so the guards can see it. The value is never used to
# pull anything: FROM already resolved it.
ARG BASE_IMAGE
ARG TARGETOS
ARG TARGETARCH
ARG BUILDARCH
ARG OPENCODE_VERSION=2.4.2

# Immutable base: a tag, a bare name, or a short digest all fail here.
RUN printf '%s\n' "${BASE_IMAGE}" | grep -Eq '@sha256:[0-9a-f]{64}$' || { \
      echo "BASE_IMAGE must be pinned by digest (name@sha256:<64 hex>), got: ${BASE_IMAGE}" >&2; \
      exit 1; \
    }

# ca-certificates and curl are only needed to fetch and verify the pinned
# archive; their licenses stay in the base image's /usr/share/doc.
RUN apt-get update \
 && apt-get install --yes --no-install-recommends ca-certificates curl \
 && rm -rf /var/lib/apt/lists/*

# Pinned agent artifacts. Both entries are the glibc builds of OpenCode 2.4.2:
#   archive digest = the release SHA256SUMS value
#   binary digest  = sha256 of the single file extracted from that archive
# linux/amd64 is the reference deployment host; linux/arm64 is the other
# shipping architecture. Nothing else is qualified.
WORKDIR /opt/opencode
RUN set -eu; \
    case "${TARGETOS:-linux}" in \
      linux) ;; \
      *) echo "unsupported TARGETOS: ${TARGETOS} (the pinned artifacts are linux only)" >&2; exit 1 ;; \
    esac; \
    case "${TARGETARCH}" in \
      amd64) ARCHIVE=opencode-linux-x64.tar.gz; \
             ARCHIVE_SHA=452912288f934d1771bd5bd0d8611ba3a6adc3db3ac3333c37facf373770ba66; \
             BINARY_SHA=523b1502d1d556998b0904235cef65eb1d8cf8362b4e2faa7ae7a170c9a44cd4 ;; \
      arm64) ARCHIVE=opencode-linux-arm64.tar.gz; \
             ARCHIVE_SHA=bf8d18dde87224629341ff398e76c7c17216b9b406affc728b6c1a5c136abf93; \
             BINARY_SHA=4104da08069f6157de98edd609a937ec419eca7252f2d31bc8608060c0834875 ;; \
      *) echo "unsupported TARGETARCH: ${TARGETARCH} (pinned: amd64, arm64)" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o "${ARCHIVE}" \
      "https://github.com/anomalyco/opencode/releases/download/v${OPENCODE_VERSION}/${ARCHIVE}"; \
    echo "${ARCHIVE_SHA}  ${ARCHIVE}" | sha256sum -c -; \
    entries="$(tar -tzf "${ARCHIVE}")"; \
    [ "${entries}" = "opencode" ] || { echo "unexpected archive entries: ${entries}" >&2; exit 1; }; \
    tar -xzf "${ARCHIVE}"; \
    echo "${BINARY_SHA}  opencode" | sha256sum -c -; \
    chmod 0755 opencode; \
    rm -f "${ARCHIVE}"; \
    if [ "${BUILDARCH}" = "${TARGETARCH}" ]; then ./opencode --version; else echo "cross-arch build: skipping the execution check for ${TARGETARCH}"; fi

# Redistribution notices. The upstream release archive carries no notice file
# (verified: its only entry is the `opencode` binary), so the MIT text is
# vendored here and verified against the upstream LICENSE at v2.4.2. The
# repository's GPL-3.0 LICENSE is included because this recipe belongs to that
# distribution.
COPY packaging/opencode/LICENSE.opencode /usr/share/doc/opencode/LICENSE
COPY LICENSE /usr/share/doc/opencode/LICENSE.provider-bridge
RUN echo "625f0f619133f89bbbb2abe37369613dfa1885eba1e50d02170deb62bb42cb6b  /usr/share/doc/opencode/LICENSE" | sha256sum -c - \
 && grep -q 'MIT License' /usr/share/doc/opencode/LICENSE \
 && grep -q 'Copyright (c) 2025 opencode' /usr/share/doc/opencode/LICENSE \
 && test -s /usr/share/doc/opencode/LICENSE.provider-bridge

# Runtime hardening: unprivileged UID, writable state only under the
# runner-provided mounts.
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
