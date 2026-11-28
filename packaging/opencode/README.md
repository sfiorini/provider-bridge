# Pinned OpenCode ACP qualification profile

The ACP qualification harness (`internal/e2e/acpqualification`) launches a real
OpenCode agent and witnesses its behavior from outside the agent: a local
recording provider sees every upstream generation request, and a minimal HTTP
MCP server sees the MCP handshake.

This directory holds the reproducible image recipe for that agent. The pinned
facts themselves live in
[`internal/e2e/acpqualification/testdata/opencode-profile.json`](../../internal/e2e/acpqualification/testdata/opencode-profile.json).

## Pinned artifact

| Field | Value |
|---|---|
| Agent | OpenCode `v2.4.2` (`agentInfo` verified over ACP) |
| Shipping artifact | `opencode-linux-arm64.tar.gz` |
| Archive SHA-256 | `bf8d18dde87224629341ff398e76c7c17216b9b406affc728b6c1a5c136abf93` |
| Binary SHA-256 | `4104da08069f6157de98edd609a937ec419eca7252f2d31bc8608060c0834875` |
| Platform / libc | `linux/arm64`, glibc, ELF interpreter `/lib/ld-linux-aarch64.so.1` |
| Host artifact used for local qualification | `opencode-darwin-arm64.zip`, archive `d5a8c9fb…`, binary `9b6f58a8…` |
| ACP client SDK | `github.com/coder/acp-go-sdk v0.13.5` (protocol version 1) |
| Licensed bundled provider package used by the harness | `@opencode/ai/providers/openai-compatible` |

Digests are verified on every run: the harness hashes the binary it launches and
fails if it does not match the pinned artifact for the selected key.

`x86_64` hosts use `opencode-linux-x64.tar.gz`
(`452912288f934d1771bd5bd0d8611ba3a6adc3db3ac3333c37facf373770ba66`). Pinning a
second architecture is a profile change: add its entry to `artifacts` in
`opencode-profile.json` and record its digests here before qualifying it.

## Build

Resolve and pin the base digest once on the build host, then build:

```sh
docker buildx imagetools inspect debian:bookworm-slim --format '{{.Manifest.Digest}}'
docker build \
  --build-arg BASE_IMAGE=debian:bookworm-slim@sha256:<resolved-digest> \
  -t providerbridge/opencode-acp:2.4.2-arm64 packaging/opencode
docker image inspect --format '{{.Id}} {{index .RepoDigests 0}}' \
  providerbridge/opencode-acp:2.4.2-arm64
```

Record the resolved base digest and the built image digest in story 1C. The
`Dockerfile` verifies the archive digest and then the extracted binary digest
inside the build, so a tampered download fails the build.

## Launch and run the qualification suite

The harness launches the agent as a child process, so it must be able to start
the pinned binary directly. To qualify the containerized artifact, extract the
pinned binary from the image into a directory and point the harness at it:

```sh
docker create --name oc-qual providerbridge/opencode-acp:2.4.2-arm64
docker cp oc-qual:/opt/opencode/opencode /tmp/oc-qual/opencode
docker rm oc-qual
sha256sum /tmp/oc-qual/opencode   # must equal the pinned binary digest

TMPDIR=/tmp \
ACP_QUAL_OPENCODE_BIN=/tmp/oc-qual/opencode \
ACP_QUAL_OPENCODE_ARTIFACT=linux/arm64 \
ACP_QUAL_EVIDENCE_DIR=/tmp/acpqual \
go test -tags=e2e ./internal/e2e/acpqualification \
  -run '^TestOpenCodeProfile$|^TestOpenCodeBudget$' -count=1 -v
```

The harness supplies the isolation the container would otherwise provide:
fresh `HOME` and all four XDG directories, a private `OPENCODE_DB`, a private
workspace and a private `TMPDIR` per attempt, a minimal environment with no
inherited provider keys, and process-group reaping.

Network: the recorder and MCP servers bind to loopback and the agent runs on the
same host, so no container network is required for qualification. A container
launch would need `--network host` (or an equivalent reachable address) for the
recording provider; that is the runner's concern in story 3B, not this
qualification.

## Distribution terms and maintenance

| Item | Value |
|---|---|
| OpenCode license | MIT (`Copyright (c) 2025 opencode`), verified at `v2.4.2` |
| acp-go-sdk license | Apache-2.0 (Go dependency, `go.sum` pinned) |
| Bundled provider package | shipped inside the OpenCode artifact |
| Redistribution | permitted under MIT with copyright and permission notice; keep the upstream `LICENSE` in the image or alongside the artifact |
| Upgrade cost | one profile entry (`version`, archive + binary digests) and a full re-run of the qualification tests; no source patch is carried by this repository |
| Maintenance owner | the operator of the deployment (this repository carries no forked agent code) |

An image that ships this agent must include the upstream `LICENSE` and MIT
notice. `Dockerfile` copies none today because the artifact ships its own
notice inside the archive at build time; add the file explicitly if the archive
layout changes.
