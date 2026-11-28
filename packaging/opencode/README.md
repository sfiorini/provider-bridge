# Pinned OpenCode ACP qualification profile

The ACP qualification harness (`internal/e2e/acpqualification`) launches a real
OpenCode agent and witnesses its behavior from outside the agent: a local
recording provider sees every upstream generation request, and a minimal HTTP
MCP server sees the MCP handshake.

This directory holds the reproducible image recipe for that agent. The pinned
facts themselves live in
[`internal/e2e/acpqualification/testdata/opencode-profile.json`](../../internal/e2e/acpqualification/testdata/opencode-profile.json),
and the recorded qualification results live in
[`docs/ACP-OPENCODE-QUALIFICATION.md`](../../docs/ACP-OPENCODE-QUALIFICATION.md).

## Pinned artifacts

Every archive digest below is the release `SHA256SUMS` value for v2.4.2; every
binary digest is the SHA-256 of the single file extracted from that archive. Both
were re-verified on 2026-11-28 by downloading the release assets and hashing them.

| Architecture | Archive | Archive SHA-256 | Binary SHA-256 | Role |
|---|---|---|---|---|
| `linux/amd64` | `opencode-linux-x64.tar.gz` | `452912288f934d1771bd5bd0d8611ba3a6adc3db3ac3333c37facf373770ba66` | `523b1502d1d556998b0904235cef65eb1d8cf8362b4e2faa7ae7a170c9a44cd4` | shipping, reference host |
| `linux/arm64` | `opencode-linux-arm64.tar.gz` | `bf8d18dde87224629341ff398e76c7c17216b9b406affc728b6c1a5c136abf93` | `4104da08069f6157de98edd609a937ec419eca7252f2d31bc8608060c0834875` | shipping |
| `darwin/arm64` | `opencode-darwin-arm64.zip` | `d5a8c9fb4b121ebd531d9369d7ba6ce8af91c9d4d51d6685dbb4e0c7224fa5f3` | `9b6f58a81c3f151496f7001fd355020e9e92e9b89681fade4c6f100e09bc8e2e` | qualification host only |

Both Linux artifacts are the glibc builds (ELF interpreters
`/lib64/ld-linux-x86-64.so.2` and `/lib/ld-linux-aarch64.so.1`). The musl
variants are not pinned or qualified.

Digests are verified on every run: the harness hashes the binary it launches and
fails if it does not match the pinned artifact for the selected key. The image
recipe verifies the archive digest **and** the extracted binary digest inside the
build, and refuses an archive whose entry list is anything other than `opencode`.

## Build

The recipe pins the base image by digest and refuses to build otherwise: there is
no tag default, and a guard rejects anything that is not
`<name>@sha256:<64 hex>`. Build from the **repository root** so the vendored
notice and the repository license are in the build context.

```sh
docker buildx imagetools inspect debian:bookworm-slim --format '{{.Manifest.Digest}}'
# resolved 2026-11-28: e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

docker build \
  --build-arg BASE_IMAGE=debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e \
  --build-arg TARGETARCH=amd64 \
  -f packaging/opencode/Dockerfile \
  -t providerbridge/opencode-acp:2.4.2-amd64 .

docker image inspect --format '{{.Id}} {{index .RepoDigests 0}}' \
  providerbridge/opencode-acp:2.4.2-amd64
```

Repeat with `--build-arg TARGETARCH=arm64 -t providerbridge/opencode-acp:2.4.2-arm64`.
`TARGETARCH` selects the archive and its digests; any other value (including an
unset one, which buildx always provides) fails the build, as does a `TARGETOS`
other than `linux`. The binary's `--version` self-check runs only when
`BUILDARCH == TARGETARCH`; a cross-architecture build prints a skip line instead
of trying to execute a foreign binary.

**No image digest is recorded here yet.** The recipe has not been executed on a
build host with a container runtime, so there is no built image to hash and no
shipping-image run to report. Recording the base digest above is not the same
thing as having built the image.

## Notices and license obligations

| Item | Obligation | How it is met |
|---|---|---|
| OpenCode `v2.4.2` | MIT: the copyright and permission notice must accompany copies | `LICENSE.opencode` (SHA-256 `625f0f619133f89bbbb2abe37369613dfa1885eba1e50d02170deb62bb42cb6b`, byte-identical to the upstream `LICENSE` at tag v2.4.2 — git blob `6439474b…`) is vendored here and `COPY`-ed to `/usr/share/doc/opencode/LICENSE`; the build verifies both the digest and the notice text |
| Release archive contents | — | Verified: the v2.4.2 archives contain exactly one entry, the `opencode` binary, and **no** notice file. The earlier assumption that the archive carried its own notice was wrong; the image therefore ships the vendored notice itself |
| This repository's recipe | GPL-3.0 (repository `LICENSE`) | `/usr/share/doc/opencode/LICENSE.provider-bridge` is `COPY`-ed from the repository root at build time |
| Debian base packages (`ca-certificates`, `curl`) | Distro licenses | Their license files remain in the base image's `/usr/share/doc`; the recipe does not purge them |
| Bundled JS provider package (`@opencode/ai/...`) | Ships inside the OpenCode binary; upstream's redistribution | Not vendored by this repository; upgrade cost is one profile entry plus a full re-run |

Upstream v2.4.2 ships no separate third-party notice file (checked against the
release tree: `LICENSE` is the only legal file at the tag).

## Launch and run the qualification suite

The harness launches the agent as a child process, so it must be able to start
the pinned binary directly. To qualify the containerized artifact, extract the
pinned binary from the image and point the harness at it:

```sh
docker create --name oc-qual providerbridge/opencode-acp:2.4.2-amd64
docker cp oc-qual:/opt/opencode/opencode /tmp/oc-qual/opencode
docker rm oc-qual
sha256sum /tmp/oc-qual/opencode   # must equal the pinned binary digest

ACP_QUAL_OPENCODE_BIN=/tmp/oc-qual/opencode \
ACP_QUAL_OPENCODE_ARTIFACT=linux/amd64 \
ACP_QUAL_EVIDENCE_DIR=/tmp/acpqual \
go test -tags=e2e ./internal/e2e/acpqualification \
  -run '^TestOpenCodeProfile$|^TestOpenCodeBudget$|^TestOpenCodeMessagesCapGateStock$' \
  -count=1 -v
```

The harness supplies the isolation the container would otherwise provide: fresh
`HOME` and all four XDG directories, a private `OPENCODE_DB`, a private
workspace and a private `TMPDIR` per attempt, a minimal environment with no
inherited provider keys, process-group reaping, and workspace/database checks
after shutdown.

Network: the recorder and MCP servers bind to loopback and the agent runs on the
same host, so no container network is required for qualification. A container
launch would need `--network host` (or an equivalent reachable address) for the
recording provider; that is the runner's concern in story 3B, not this
qualification.

## Maintenance

| Item | Value |
|---|---|
| ACP client SDK | `github.com/coder/acp-go-sdk v0.13.5` (protocol version 1), pinned in `go.mod` |
| Upgrade cost | one profile entry (`version`, per-architecture archive + binary digests), a matching Dockerfile pin block, and a full re-run of the qualification tests; no source patch is carried by this repository |
| Maintenance owner | the operator of the deployment (this repository carries no forked agent code) |
