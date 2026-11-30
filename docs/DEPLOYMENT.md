# Deployment

Provider Bridge ships as a single static binary. It runs as a standalone
process, in a container, or (for edge use) as a Cloudflare Worker compiled to
WASM. This document covers the generic deployment modes first, then a
reference container deployment — read that section before running the
container.

> The infrastructure snippets here (reverse proxy, Compose, etc.) are examples.
> Adjust them for your environment.

## Standalone binary

### Build

```bash
go build -o providerbridge ./cmd/providerbridge
```

### Run

```bash
./providerbridge -config /path/to/config.yml
```

The `-config` flag is not optional in practice. When it is omitted, the loader
falls back to `$HOME/provider-bridge/config.yml`; if that file is missing it
*silently creates a starter config there* and starts. A bare `docker run`
without `-config` therefore writes a default config inside the container's
`$HOME` (`/home/nonroot/provider-bridge/config.yml`) instead of reading yours.

### systemd

```ini
[Unit]
Description=Provider Bridge
After=network.target

[Service]
ExecStart=/usr/local/bin/providerbridge -config /etc/provider-bridge/config.yml
Restart=always
RestartSec=5
User=providerbridge

[Install]
WantedBy=multi-user.target
```

### nginx reverse proxy

```nginx
server {
    listen 443 ssl;
    server_name providerbridge.example.com;
    location / {
        proxy_pass http://127.0.0.1:38440;
        proxy_set_header Host $host;
        proxy_buffering off;   # required for streaming responses
    }
}
```

## Docker

### Image (multi-stage)

The repository `Dockerfile` builds a static binary and copies it into a
**distroless, nonroot** image:

```dockerfile
FROM golang:1.27-bookworm AS builder

ENV GOPROXY=https://goproxy.cn,direct

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/providerbridge ./cmd/providerbridge

FROM gcr.io/distroless/static-debian12:nonroot

WORKDIR /app

COPY --from=builder /out/providerbridge /app/providerbridge
COPY config.example.yml /app/config.example.yml

EXPOSE 38440

USER nonroot:nonroot
ENTRYPOINT ["/app/providerbridge"]
CMD ["-config", "/config/config.yml", "-addr", "0.0.0.0:38440"]
```

Because the user is `nonroot`, the container runs as uid/gid **65532**. Anything
the process must write — `data/`, trace output, generated catalogs — has to be
owned by that uid/gid on the host.

### Compose

The checked-in [`docker-compose.example.yml`](../docker-compose.example.yml) is
the reference. The important parts are the explicit `-config` command and the
bind mounts:

```yaml
services:
  providerbridge:
    build: .
    image: providerbridge:local
    container_name: providerbridge
    restart: unless-stopped
    command:
      - -config
      - /config/config.yml
      - -addr
      - 0.0.0.0:38440
    ports:
      - "127.0.0.1:38440:38440"
    volumes:
      - ./config.yml:/config/config.yml:ro
      - ./data:/app/data
      - ./logs:/app/logs
      - ./trace:/app/trace
```

Before `docker compose up`: the image runs no `mkdir` for `/config` or
`/app/data` (distroless has no shell); those paths come from the compose bind
mounts, so the host-side mount sources must exist and be owned by the nonroot
uid/gid. Docker would otherwise create missing sources as `root`, which fails
the ownership check:

```bash
mkdir -p ./data ./logs ./trace
sudo chown -R 65532:65532 ./data
chmod 644 ./config.yml
```

## Reference container deployment

A reference deployment runs one container (name `providerbridge`, image
`providerbridge:local` or a published release image), published on port
`38440`.

### Gotchas that each caused a real incident

- **Distroless nonroot.** The image runs as uid/gid `65532`. `data/` must be
  owned `65532:65532`, otherwise startup fails with misleading config errors
  (a "permission denied" buried inside the diagnostic output).
- **`config.yml` mode `0644`.** The file must be readable by the nonroot user.
  A `0600` host file breaks the container with the same class of confusing
  error.
- **`-config` is required.** A bare `docker run` without it creates a default
  config at `$HOME/provider-bridge/config.yml` inside the container and ignores
  the mounted file. The Compose `command:` supplies it.
- **SQLite WAL siblings.** The live database is `data/provider-bridge.db`. With
  WAL enabled it also has a `provider-bridge.db-wal` and
  `provider-bridge.db-shm`. Copying only the main `.db` while the container is
  running **loses recent transactions**. Stop the container first (a clean close
  checkpoints the WAL, after which the main file is self-contained), then copy.
- **Web-search resolution is startup-only.** Any `web_search` config change
  requires `docker restart providerbridge`.

### Updating a deployment

Pull, rebuild, restart, and wait for the health check:

```bash
git pull --ff-only
docker compose build
docker compose up -d
docker compose ps   # wait until the service reports healthy
```

## ACP runner

The ACP runner is an **optional companion service**, not a second gateway. It
runs an administrator-installed coding agent (currently the pinned OpenCode
artifact) as an isolated ACP client and exposes one private, mutually
authenticated RPC endpoint to Provider Bridge. The gateway keeps authentication,
model identity, wire contracts, retries, health and pricing; the runner keeps
agent processes, provider credentials, turn lifetime and the workspace erase
path.

- Contract: [ACP-RUNNER-RPC.md](ACP-RUNNER-RPC.md) (RPC methods, frames,
  credential generations, turn lifetime, typed errors).
- Normative design: `docs/ACP-AND-MODEL-ROUTING-DESIGN.md` in the planning
  branch.
- Packaging: `Dockerfile.acp-runner`, the `acp-runner` service in
  [`docker-compose.example.yml`](../docker-compose.example.yml),
  `config.acp-runner.example.yml`.
- Gate: `internal/e2e/acprunnerisolation` (`TestRunnerIsolation`, opt-in).

A gateway-only deployment is unaffected: the service is gated behind the `acp`
Compose profile and never starts by default. Worker/WASM deployments and any
deployment without a runner simply have no ACP offers.

### Three different operations, often confused

| Operation | What changes | Who does it | Where |
|---|---|---|---|
| **Add a runner** | A new container, its certificate, its private network, its per-instance credential volume | Deployment (administrator) | This document, Compose |
| **Install an agent profile** | A new executable, argv template, auth methods, model-selection mechanism and sandbox policy inside an existing runner image | Deployment (administrator) | `profiles:` in the runner configuration + image rebuild |
| **Enroll a provider instance** | A graph entry binding a runner identity, a profile ID and a credential generation to a model offer | Runtime (management API, story 3C) | Management API |

A consumer never supplies a command, environment, working directory, MCP URL or
credential. It selects a public model ID; the gateway picks the runner.

> **Status of the console half.** Story 3C (authenticated bridge management
> endpoints for enrollment, status, probe, discovery, rotation and revoke) **is
> implemented**: `POST /api/v1/acp/providers/{key}/enroll`, `bind`, `rotate`,
> `revoke`, `POST /api/v1/acp/providers/{key}/offers`, `GET /api/v1/acp/runners/{runner}/health|profiles|probe`,
> `POST /api/v1/acp/reconcile` and `GET /api/v1/acp/revocations` with
> `POST /api/v1/acp/revocations/retry` and `POST /api/v1/acp/revocations/cancel`.
> Every ACP-changing surface (including
> graph edits, imports, staged-change applies and offer mutations) fails
> closed without a configured management token and commits serialized under
> the ACP lifecycle lock. Everything below that concerns Compose, PKI,
> profiles, readiness, isolation, troubleshooting and rollback is implemented
> and documented here. **Vendor authentication qualification is OPEN** (see
> the qualification-status note in
> [ACP-RUNNER-RPC.md](ACP-RUNNER-RPC.md)): the enrollment probe verifies a
> staged credential against the runner's recording harness, but no evidence
> in this branch shows a real vendor key against the live vendor endpoint on
> the shipping Linux artifact.

### 1. Build the qualified agent image

`Dockerfile.acp-runner` consumes the image produced by
`packaging/opencode/Dockerfile`; it does not repeat the agent's digests. Build
the agent image first (see `packaging/opencode/README.md`):

```bash
docker buildx imagetools inspect debian:bookworm-slim --format '{{.Manifest.Digest}}'

docker build \
  --build-arg BASE_IMAGE=debian:bookworm-slim@sha256:<resolved-digest> \
  --build-arg TARGETARCH=amd64 \
  -f packaging/opencode/Dockerfile \
  -t providerbridge/opencode-acp:2.4.2-amd64 .
```

> **Qualification status.** The stock OpenCode 2.4.2 artifact was qualified on
> darwin/arm64 only, and story 1C records the shipping Linux artifact as
> **OPEN**: no container runtime was available on the qualification host, so no
> Linux image was built or executed, and the cumulative output-token cap could
> not be verified. Consequences that still hold: Anthropic Messages requests
> with an output limit cannot be served by an ACP offer at all (the runner
> rejects them with `unsupported_capability`), and only the Responses and Chat
> Completions wires are candidates for ACP. Treat a containerized ACP offer as
> unqualified until the 4C wire suite runs on this artifact.

### 2. Build the runner image

The Go builder must be digest-pinned; the build refuses a mutable tag, and the
agent image must be the qualified `<version>-<arch>` artifact:

```bash
docker buildx imagetools inspect golang:1.25-bookworm --format '{{.Manifest.Digest}}'

docker build \
  --build-arg GO_BUILDER_IMAGE=golang:1.25-bookworm@sha256:<resolved-digest> \
  --build-arg AGENT_IMAGE=providerbridge/opencode-acp:2.4.2-amd64 \
  -f Dockerfile.acp-runner \
  -t providerbridge/acp-runner:local .
```

The image contains the runner binary, the pinned agent, `tini` as PID 1 and
nothing else. `curl` is removed and the root filesystem is meant to be read-only.

### 3. Provision the transport identity

Both sides authenticate with certificates from one private CA. Two identities
matter, and they are not interchangeable:

| Identity | Certificate | Used for |
|---|---|---|
| `provider-bridge` | `CN`/DNS `provider-bridge`, EKU `clientAuth` | The gateway: the only peer allowed the full RPC surface |
| `acp-runner-<n>` | `CN`/DNS equal to `runner.id` **and** the Compose service name, EKU `serverAuth` **and** `clientAuth` | The runner server identity, plus its own readiness probe (`runner/health`) |

`runner.bridgeIdentity` must equal the gateway certificate identity, and
`runner.tls.serverName` must equal the runner identity. A mismatch fails the
handshake, not the first request.

```bash
install -d -m 0700 secrets/acp-runner && cd secrets/acp-runner
openssl ecparam -name prime256v1 -genkey -noout -out ca.key
openssl req -x509 -new -key ca.key -days 365 -out ca.crt -subj "/CN=acp-runner-ca" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign"

# Gateway identity (client only).
openssl ecparam -name prime256v1 -genkey -noout -out bridge.key
openssl req -new -key bridge.key -out bridge.csr -subj "/CN=provider-bridge"
printf 'basicConstraints=CA:FALSE\nextendedKeyUsage=clientAuth\nsubjectAltName=DNS:provider-bridge\n' > leaf.ext
openssl x509 -req -in bridge.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -days 365 -out bridge.crt -extfile leaf.ext

# Runner identity (server + readiness client).
openssl ecparam -name prime256v1 -genkey -noout -out tls.key
openssl req -new -key tls.key -out runner.csr -subj "/CN=acp-runner"
printf 'basicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth,clientAuth\nsubjectAltName=DNS:acp-runner,DNS:acp-runner\n' > runner.ext
openssl x509 -req -in runner.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -days 365 -out tls.crt -extfile runner.ext

chmod 0600 ca.key bridge.key tls.key
chmod 0644 ca.crt bridge.crt tls.crt
rm -f bridge.csr runner.csr leaf.ext runner.ext
cp ca.crt bridge-ca.crt     # the CA that signed the gateway certificate
```

For a second runner, repeat the runner block with a different `CN`/DNS
(`acp-runner-2`) and its own key pair. Never reuse one runner's certificate for
another: identity is how the gateway addresses a specific instance.

Verify the material before starting anything (this recipe was executed with
LibreSSL 3.3.6 and is OpenSSL 3 compatible):

```bash
openssl verify -CAfile ca.crt bridge.crt tls.crt
openssl x509 -noout -text -in tls.crt | grep -A1 "Extended Key Usage"
openssl x509 -noout -text -in tls.crt | grep -A1 "Subject Alternative Name"
```

These four files are the only host paths the runner deployment reads
(`config.yml`, `tls.crt`, `tls.key`, `bridge-ca.crt`). They arrive as Compose
secrets with `mode: "0400"` and uid/gid `65532`; the runner has no home
directory, repository, config directory or Docker socket mounted.

### 4. Write the runner configuration

```bash
cp config.acp-runner.example.yml secrets/acp-runner/config.yml
chmod 0644 secrets/acp-runner/config.yml
```

One file per runner instance. What matters:

- `runner.id` must match the runner certificate identity.
- `runner.listen` is the private listener (`38441`). It is never published.
- `runner.bridgeIdentity` is the gateway certificate identity.
- `runner.selfHealth: true` lets the container healthcheck call
  `runner/health` with the runner's own certificate, so readiness needs no
  gateway credential.
- `credentialDir` and `workspaceDir` are the two mount targets; their ownership
  is described in step 5.
- `profiles[]` is where an agent is **installed**: `executable`, `args`,
  `authMethods`, `modelConfigId`, `promptCaps`, `permissionModes`, `env` and
  `mcpServers`. `promptCaps.image` and `promptCaps.publicReasoning` must stay
  `false` until image input and public reasoning are qualified end to end. Only
  administrator-vetted HTTP MCP servers belong in `mcpServers` (SSE and stdio
  are rejected by validation).

### 5. Start it, and verify readiness

```bash
mkdir -p secrets/acp-runner            # the four files above must exist
chmod 0644 config.yml                  # readable by uid 65532

docker compose -f docker-compose.example.yml config --quiet   # static validation
docker compose --profile acp up -d --build
docker compose ps                       # acp-runner must report (healthy)
```

The image ships the readiness probe:

```
acp-runner -config /run/secrets/acp-runner/config.yml -check
```

It dials the private listener with the runner identity and requires
`runner/health` to answer `ok`. Readiness means **the runner process serves its
contract**, not that ACP is usable for traffic: provider authentication, model
discovery and offer enablement are separate states owned by the gateway, and the
gateway probes a runner separately so HTTP-only deployments keep working during
a runner upgrade.

Volumes:

| Mount | Kind | Contents |
|---|---|---|
| `/var/lib/acp-runner/credentials` | named volume, durable | write-only provider secrets, one directory per instance, `0700`/`0600`, never leaves the runner |
| `/var/lib/acp-runner/workspaces` | named tmpfs volume, 512 MiB, ephemeral | per-turn `HOME`, XDG tree, database, `TMPDIR` and an empty workspace, erased on completion |
| `/tmp` | tmpfs, 64 MiB, `noexec,nosuid,nodev` | scratch only |

A **fresh** credential volume inherits uid/gid `65532` and mode `0700` from the
image. An existing volume keeps its own ownership, so if the runner fails at
startup with a credential-directory or workspace-directory error, inspect the
volume and recreate it (you lose staged credentials, which are replaceable by
rotation) rather than widening permissions.

### 6. Register and discover it (management API)

The authenticated bridge management endpoints implement the enrollment
order from the RPC contract. With the management token configured
(`server.auth_token`), the flow is:

1. Choose the installed profile: `GET /api/v1/acp/runners/{runner}/profiles`
   (the runner identity is the `runner.id` from the runner config).
2. Enroll the provider: `POST /api/v1/acp/providers/{key}/enroll` with the
   runner coordinates, `profile_id`, `auth_method` and the write-only
   provider key. The runner stages the secret, the bridge probes it with one
   real generation (a refused or rejected probe never commits), the graph
   commits at the expected revision, then the runner binds the stage. A failed
   bind keeps the previous version serving and reconcile recovers it
   automatically; a losing stage is reclaimed by reconciliation.
3. Discover models: `POST /api/v1/acp/providers/{key}/probe` with an optional
   `prompt` - this selects the provider's own pinned transport and credential,
   including when providers share a runner. The response
   lists the exact advertised options and flags previously enabled offers
   whose selection disappeared upstream.
4. Enable offers: `POST /api/v1/acp/providers/{key}/offers` with the exact
   `model_option` (the runner must confirm the applied selection), an optional
   slug and optional explicit prices. An explicit zero is a real price.
   Use this endpoint to change or re-enable an existing ACP offer.
5. Rotate with `POST .../rotate` (runner coordinates are immutable on an
   existing provider), revoke with `POST .../revoke`. A revoke that commits in
   the graph but fails at the runner stays as a durable pending revocation
   listed by `GET /api/v1/acp/revocations`. Automatic retries use the original
   runner transport and stop when the budget is exhausted. Send the listed
   `intent_id` to `POST /api/v1/acp/revocations/retry` for a manual attempt
   or to `POST /api/v1/acp/revocations/cancel` to abandon the intent.

Device/browser login flows are rejected explicitly (`browser_login_not_implemented`):
enroll a write-only secret instead. Do **not** hand-edit an ACP instance into
`config.yml` while the store is live; the management surface owns the
credential lifecycle. HTTP providers are unaffected and keep working exactly
as documented above.

MCP servers are **not** enabled implicitly. The installed profile declares its
vetted servers (`mcpServers` in the runner config, HTTP transport only), and the
bridge provider reference lists the names an administrator approves for turns:

```yaml
acp:
  runner_id: runner-1
  address: runner.internal:7443
  profile_id: opencode
  mcp: [docs]          # exact profile names; empty means no MCP server
```

Set it through the authenticated graph surface (`PATCH/PUT /api/v1/config/graph`
with the provider's `acp` object) or in the seed/mirror YAML before first start;
console editing is story 5A. A graph edit that only changes `mcp` does not need a
new credential.

Every ACP turn presents exactly that list; the runner re-validates each name
against the installed profile and fails closed (`not_found`) when a name is not
installed, so a stale graph entry can never enable an unvetted endpoint. A turn
may therefore be more capable than a tool-free inference call: agent tool
notifications stay inside the runner and are never turned into consumer
function calls. Every turn is logged in three
correlated lines sharing the request's `X-Provider-Bridge-Request-Id` and the
turn id: `msg="acp turn dispatch"` before the RPC (pinned runner/profile/
credential generation and requested model option), `msg="acp turn started"` for
the runner acknowledgement (runner generation and the model option the agent
actually applied) and `msg="acp turn result"` for the single terminal outcome
with usage presence and provenance. Those three lines are what the live wire gate
correlates per request.

### Egress

The default deployment is deny-all: the runner joins only the `acp-runner`
network, which is `internal: true` (no route off the host, no host access) and
publishes no port. An agent can therefore reach exactly one peer: the gateway.

Agent egress to a provider is a deliberate, separate decision:

1. Put a forward proxy you control on a second network, allowlist the provider
   API hosts (and any MCP hosts) by name, and keep DNS resolution and redirect
   checks on the proxy.
2. Attach the runner to that egress network and set `HTTPS_PROXY` / `HTTP_PROXY`
   (plus `NO_PROXY` for the private network) in the profile's `env`. Profile
   `env` is static administrator configuration; credentials must never be put
   there.
3. Re-check the destination list whenever you change an offer or an MCP server.

That proxy is also the natural place for the **independent upstream capture** the
qualification gate requires (`PB_ACP_QUALIFY_UPSTREAM_CAPTURE`): one JSONL line
per generation ATTEMPT pairing the request id, the turn id, the provider/model
the agent actually reached and whether the attempt was served (`served: true`
only for a 2xx answer) and attributed (`attributed: false` when no correlation
marker or no parseable model reached the upstream). Recording rejected AND
unattributed attempts is what lets the gate tell "the agent never tried" from
"the upstream refused" from "the agent tried and the evidence could not be tied
to a request"; only a served, attributed line counts as a generation, and the
capture file must be run-scoped (one fresh file per gate run). It is independent
evidence precisely because the bridge does not write it — the gate refuses a
capture file that is the bridge log. A
runnable producer ships with the gate:
`internal/e2e/acpqualification/upstreamcapture` (see
[docs/ACP-OPENCODE-QUALIFICATION.md](ACP-OPENCODE-QUALIFICATION.md#runnable-upstream-capture-producer)).
Run it as the egress hop in front of the provider endpoint, or implement the same
contract in your proxy: one `phase:"start"` line written BEFORE the request is
forwarded and exactly one `phase:"outcome"` line afterwards, sharing a unique
`attempt_id` (see the producer's package documentation for the field list).

Do not attach the runner to the default Compose network and do not use
`network_mode: host`; either turns the container boundary into the only
boundary.

### Credential isolation

- One credential volume per runner, mounted only into that runner. Never share a
  credential parent directory between instances: a shared parent defeats the
  isolation even when the inner directories are per-instance.
- Partition agents with different trust or credential domains into different
  runner containers (and therefore different networks and volumes).
- Agents receive exactly one provider key, as `credentialEnv` (for the OpenCode
  profile: `OPENCODE_API_KEY`), and no inherited environment. Diagnostics, logs,
  errors, traces and graph exports are redacted by contract; a secret that shows
  up in any of them is an incident, not a cosmetic bug.
- Residual limitation: agent processes run as the same uid as the runner inside
  one container, so the **container** is the trust boundary, not the process.
  The ACP layer still advertises no filesystem or terminal capability and denies
  permission prompts outside the private workspace, but the OS boundary is the
  container.

### Backup and restore

- Gateway state: back up `data/provider-bridge.db` per the rules in
  [Gotchas](#gotchas-that-each-caused-a-real-incident) (clean shutdown, WAL
  siblings). Graph revisions are what credential generations are bound to.
- Runner credentials: they are write-only by design. Prefer rotating or
  re-enrolling a credential over backing it up. If you must back the volume up,
  stop the runner first (`docker compose --profile acp stop acp-runner`), copy
  the volume with a pinned helper image, and treat the copy as a secret.
- Restore: restore the gateway database with its matching binary, start the
  runner with the same identity and configuration, then reconcile. The runner
  reports references the store cannot satisfy as `missing` and graph-revision
  mismatches as `mismatched`; a staged secret is never silently promoted.

### Troubleshooting

| Symptom | Likely cause | Check |
|---|---|---|
| Container exits at startup, `invalid runner config` | Missing/relative path, bad MCP transport, empty `authMethods`, no permission mode | The message names the field; compare with `config.acp-runner.example.yml` |
| Exits with a certificate or CA error | `tls.*` paths point at files that are not the mounted secrets, or the key does not match the certificate | `openssl x509 -noout -text -in tls.crt` and `openssl verify -CAfile ca.crt tls.crt` |
| Healthcheck unhealthy, logs show `certificate identity is not authorized` | The probe certificate does not carry the runner identity (CN/DNS) or lacks `clientAuth` | Re-issue the runner certificate with EKU `serverAuth,clientAuth` |
| Gateway cannot connect: `identity is not authorized` | `bridgeIdentity` does not equal the gateway certificate identity | Compare `runner.bridgeIdentity` with the gateway certificate CN/SAN |
| `credential dir` / `workspace dir` error at startup | Volume owned by root, or created by an older image | Inspect the volume; recreate it fresh (step 5) |
| Turn refused: `unsupported_capability` | The request carried `max_tokens`/`max_output_tokens` (Anthropic Messages) | Route that model to an eligible HTTP member; ACP v1 cannot enforce the cap |
| Turn refused: `unsupported_capability` on an unconfirmed model | The agent did not confirm the requested model option | `-print-identity` for identity; check `modelConfigId` and the discovered options |
| `reap_timeout` in a failure | A descendant process outlived SIGKILL | Inspect the container (`pids_limit`, agent version); the workspace is not erased until cleanup succeeds |
| Two runners, requests fail on both | They share a credential volume, network or certificate | Each instance needs its own volume, network and certificate |

Useful, side-effect-free checks:

```bash
docker compose --profile acp exec acp-runner /usr/local/bin/acp-runner \
  -config /run/secrets/acp-runner/config.yml -print-identity
docker inspect acp-runner --format '{{json .Mounts}}'      # no bind mounts, no socket
docker compose --profile acp logs acp-runner                # structured JSON on stderr
```

Logs are structured JSON on stderr and carry no credential material; the
`max-size`/`max-file` options keep them bounded.

`-print-identity` prints identity, generation, listen address and profile count
without dialing anything. A restarted runner gets a fresh generation, so every
stale lease and turn from the previous generation is invalid by construction.

### Rollback

1. Stop and remove only the runner:
   `docker compose --profile acp rm -sf acp-runner`.
2. Remove any graph entries that reference the ACP instance **before** deleting
   the credential volume, otherwise the gateway must fail those requests closed
   (503) — this is the 3C dependency again; in this version nothing in the graph
   can reference a runner, so rollback is step 1 alone.
3. Keep `acp-runner-credentials` if you intend to bring the same instance back;
   delete it with `docker compose --profile acp down -v` only when the identity
   and all its secrets are being retired.
4. Image rollback is a rebuild from the previous commit; the runner keeps no
   versioned state beyond the credential volume format, which has not changed
   since story 3A.

Gateway-only mode is always a valid end state: with no runner, ACP offers are
unavailable and every HTTP offer serves requests exactly as before.

## Cloudflare Workers (WASM)

The Worker entry point builds with TinyGo:

```bash
go build -o worker.wasm ./cmd/cloudflare
```

Wrangler tasks are defined at the repo root (`build`, `deploy`, `dev`). The D1
persistence provider is configured through the Worker binding
(`extensions.db_d1.config.binding`); the Worker injects the database before
extension init.

## Config management

- The config file is specified with `-config`. Passing it explicitly is
  recommended everywhere except the Wrangler dev flow.
- With persistence enabled, runtime edits go through the management API
  (`/api/v1/config/graph`). See [CONFIGURATION.md](CONFIGURATION.md) for the
  graph-vs-YAML model and the Console resource mapping.
- Persistence defaults to SQLite locally; Cloudflare deployments use D1.

### Restoring the committed YAML mirror

The example Compose service reads the read-only seed at `/config/config.yml`.
The pinned 0.2.5 release predates the separate mirror flag. When building this source or upgrading to a release with mirror support, add the two command arguments `-config-mirror` and `/app/data/config-mirror.yml` to the Compose service. Keep both volume mounts. After a configuration commit the upgraded service writes `/app/data/config-mirror.yml` on the
writable data mount. Protect this file as a secret. To restore it, stop the
service, preserve the entire existing data directory and copy the verified
mirror over the host seed. Start with an empty writable data directory owned
by UID 65532. An existing database takes precedence over the seed. For rollback
restore the pre-upgrade binary, seed and matching clean database backup together.
