# ACP runner RPC and credential contract

**Implemented in story 3A (2026-11-28).** This file documents the private
contract between Provider Bridge and the ACP runner process that
`internal/acprunner` and `cmd/acp-runner` implement. The normative design is
[ACP-AND-MODEL-ROUTING-DESIGN.md](ACP-AND-MODEL-ROUTING-DESIGN.md). Packaging
(story 3B) and the authenticated management endpoints (story 3C) consume this
contract; they do not extend it.

> **Qualification status.** The mechanics below are implemented and unit/e2e
> tested with a scripted agent (the test binary doubling as an ACP peer) and a
> recording auth upstream. **Real vendor authentication qualification is
> OPEN**: no evidence in this branch shows an actual vendor key authenticating
> against the live vendor endpoint on the shipping Linux artifact. The M1
> OpenCode qualification harness and its evidence live on the qualification
> branch (`test(e2e)`: 6d66dcb, cc79aac, d948fc5), not in this tree. Treat
> vendor login and credential behavior as unverified until that evidence is
> reproduced on the shipping artifact.

## Boundary

The runner owns exactly four things: agent processes and their private
environments, write-only provider credentials, turn lifetime, and the workspace
erase/reap path. The gateway owns authentication, model identity, wire
contracts, retries, health and pricing, and is the only party that talks to
consumers.

The runner package imports only the standard library, the pinned ACP Go SDK
(`github.com/coder/acp-go-sdk v0.13.5`, ACP protocol v1) and `yaml.v3`. It never
imports `internal/service`, so the gateway can depend on it without a cycle.

## Configuration

One YAML file:

```yaml
runner:
  id: acp-runner-mini              # identity in the runner certificate
  listen: 10.89.0.2:38441          # private network only
  bridgeIdentity: provider-bridge  # the only full-access peer identity
  generation: 0                    # 0 = derive from process start
  selfHealth: true                 # runner identity may call runner/health
  tls: {certFile: ..., keyFile: ..., clientCAFile: ..., serverName: ...}
  credentialDir: /var/lib/acp-runner/credentials   # write-only volume
  workspaceDir: /var/lib/acp-runner/workspaces     # ephemeral mount
limits:
  startupTimeout: 60s
  turnTimeout: 15m
  cancelGrace: 10s
  killTimeout: 5s
  permissionTimeout: 20s
  shutdownGrace: 30s
  stageTimeout: 15m                 # abandoned stage TTL
  leaseTTL: 1h
  maxFrameBytes: 4194304
  maxUpdatesPerTurn: 200000
  maxDiagnosticBytes: 65536
  maxConcurrentTurns: 8
  maxPromptBytes: 1048576
profiles:
  - id: opencode
    agentVersion: "2.4.2"
    executable: /usr/local/bin/opencode
    args: ["acp"]
    credentialEnv: OPENCODE_API_KEY
    authMethods: ["api-key"]         # unsupported methods are rejected
    modelConfigId: model
    promptCaps: {text: true, image: false, publicReasoning: false}
    permissionModes: {deny: true, workspaceRead: true}
    env: {}                           # {workspace}/{root}/{home}/{db}/{tmp}
    envPassthrough: []
    mcpServers:
      - {name: docs, transport: http, url: "http://mcp.internal:8080/mcp", required: false}
```

Validation rejects: a relative executable, duplicate profile IDs, an empty
`authMethods`, a profile with no permission mode, a relative workspace root, an
MCP server that is not `http`, an MCP URL with embedded credentials, and any
missing TLS/credential/workspace setting. SSE and stdio MCP transports are not
qualified and are rejected.

`-check` dials the endpoint with the runner certificate (the `selfHealth`
identity). The readiness probe calls `runner/health`. Its certificate needs
both `serverAuth` and `clientAuth` extended key usages.
`-print-identity` prints identity, generation, listen address and profile count.

## Transport

- Mutual TLS 1.3 only. The runner requires and verifies a client certificate
  from `clientCAFile`; the gateway verifies the runner certificate against the
  CA and against the expected runner ID (certificate common name or DNS name).
  The authenticated handshake must confirm the same runner ID. Provision a
  distinct runner ID for each credential store and reserve that ID across
  restarts and address changes. Multiple addresses for one runner ID must
  lead to the same credential store and use the same configured CA file.
- A runner that advertises `scopedRevocation` includes its Ed25519 credential
  store public key and a signature over the current TLS connection's exporter
  in `runner/initialize`. The signing key lives in the credential volume.
  The bridge verifies the proof, pins the key and verified TLS root at
  enrollment, and requires both for scoped recovery. A newly created
  credential volume has a different key even when it uses the same TLS
  certificate and runner ID. Keep the identity key with credential volume
  backups and avoid running independent clones of the same volume.
- The credential volume is exclusive. On POSIX platforms, startup rejects
  a credential directory owned by another user. Windows deployments rely
  on the directory ACL for access control. A kernel-held lock on
  `store.lock` (`flock` on POSIX and `LockFileEx` on Windows) refuses a
  second store opener, including within the same process. Closing the
  store or terminating its process releases the lock. Stop the old runner
  before upgrading from a Windows build that used a marker file. Startup
  sweeps abandoned atomic-write temporaries (`*.secret.tmp`,
  `state.json.tmp`, `.store-identity-*`) while preserving live secrets and
  the volume identity; a temporary that cannot be removed fails startup
  closed instead of leaving secret material behind for the next process.
- Peer identity is then checked against the configured `bridgeIdentity`. Only
  that identity may use the RPC surface. The runner's own identity is accepted
  for `runner/health` only (readiness), and its `initialize` response carries no
  profile inventory.
- Identity is repeated inside `runner/initialize` (`bridgeId`) so a
  mis-issued certificate cannot silently impersonate the bridge.
- Frames: 4-byte big-endian length + JSON envelope. Envelope version, kind,
  method and id are validated before dispatch. A zero/oversized length,
  truncated body, invalid JSON or unknown envelope version/kind is a framing
  error: the runner reports it once and closes the connection.
- Unauthorized direction is a protocol error: the bridge may only send requests;
  it never sends notifications or responses. The runner never sends requests.
- The first method must be `runner/initialize`; all others (except health) are
  rejected before that. Version mismatch is refused, not negotiated down.
- `maxFrameBytes` is negotiated to the smaller of the bridge's requested
  ceiling and the runner's configured ceiling, so both directions use one
  frame bound. The bridge's `DialConfig` wait ceilings bound runner-advertised
  startup and cleanup durations.

### Methods

| Method | Direction | Purpose |
|---|---|---|
| `runner/initialize` | bridge → runner | version + bridge identity handshake; returns runner identity, generation, profile inventory and effective resource limits |
| `runner/health` | either (self allowed) | readiness: ok, generation, active turns, profile count, uptime |
| `runner/shutdown` | bridge → runner | drain and stop |
| `profiles/list` | bridge → runner | installed profile inventory (no executable paths) |
| `credential/stage` | bridge → runner | write a secret version for `(instance, profile, authMethod)`, record the expected graph revision |
| `credential/bind` | bridge → runner | activate a staged version with the committed graph revision |
| `credential/revoke` | bridge → runner | revoke one or all versions; cancels exactly the matching turns |
| `credential/retire` | bridge → runner | drain one superseded version (the predecessor of a rotation); never cancels a live turn, only a staged predecessor's probe leases |
| `credential/status` | bridge → runner | redacted per-instance versions, states, fingerprint, lease counts |
| `credential/reconcile` | bridge → runner | compare with durable graph references; reclaim abandoned stages |
| `probe` | bridge → runner | disposable session: exact model options, MCP caps, optional authentication-test generation; a credentialed probe requires the profile to declare `credentialEnv` and re-verifies the staged auth method against the profile's supported methods before any process starts. **A refused probe prompt is a failure (`agent_refused`), never an authentication or selection success**; consumer turns keep mapping `refusal` to a successful stop |
| `turn/start` | bridge → runner | validate, lease, launch, negotiate, create session, confirm exact model, then stream |
| `turn/cancel` | bridge → runner | send ACP `session/cancel` once, drain, escalate if needed |
| `turn/update` | runner → bridge | ordered update (seq, kind, text/tool/permission/usage/diagnostic) |
| `turn/terminal` | runner → bridge | exactly one terminal: success, incomplete, failure, cancelled |

Request parameters are decoded strictly: an unknown field is
`invalid_params`, never silently ignored. Errors are typed codes:
`invalid_params`, `not_found`, `conflict`, `unauthorized`, `revoked`,
`unavailable`, `limit_exceeded`, `malformed`, `unsupported_protocol_version`,
`unsupported_capability`, `unknown_method`, `canceled`, `reap_timeout`,
`internal`.

## Turn lifetime

1. Validate the request before any process exists: profile, exact model option,
   prompt capabilities (images only when negotiated), permission mode allowed by
   the profile, and every requested MCP server present in the profile allowlist.
   An explicit `maxTokens`, `maxOutputTokens` or `maxCompletionTokens` is
   rejected with `unsupported_capability`: ACP v1 has no per-turn token limit and
   no shipping OpenCode artifact enforces a cumulative one (story 1C), so an
   Anthropic Messages request must be routed to an eligible HTTP member instead
   of being served uncapped. Nothing is silently dropped.
2. Acquire a generation-scoped credential lease owned by the turn ID.
3. Create a private attempt root: workspace, HOME, all four XDG directories, a
   private database directory and a private TMPDIR. Seed nothing.
4. Launch the profile executable in its own process group with a minimal
   environment: no inherited provider keys, only the staged secret in the
   profile's `credentialEnv`, static `env` and explicit `envPassthrough` names.
5. ACP `initialize` advertising **no** filesystem and **no** terminal
   capability, then `session/new` with the workspace as cwd and only
   allowlisted HTTP MCP servers.
6. Apply the exact model option with `session/set_config_option` and require the
   setter to confirm the requested value. An unadvertised or unconfirmed option
   fails before `session/prompt`: the runner never labels a default model as a
   requested one (story 1A lesson).
7. Only now return `turn/start` (session id, applied option, generation, lease)
   and dispatch the single user turn.
8. Ordered updates: one sink per turn assigns strictly increasing `seq`.
   Agent tool notifications are diagnostics, never client tool calls. Reasoning
   is forwarded only when the profile declares public reasoning.
9. Exactly one terminal result: `end_turn` → success, `max_tokens`/`max_turn_requests`
   → incomplete, `refusal` → success with that stop reason, cancelled only when
   a cancellation was requested (`cancelled` without a request is a failure),
   and any other stop reason fails closed.
10. Cleanup: `session/close`, close stdin, wait, SIGINT the process group,
    SIGKILL, bounded reap. A process group that does not reap within the
    configured timeout is reported (`reap_timeout`) instead of hanging the
    runner. The workspace is erased and the lease released only after cleanup.

The bridge identifies a cancellation by connection, turn ID, runner generation
and lease ID. `turn/cancel` sends ACP `session/cancel` exactly once and returns
the terminal result. Outstanding permission callbacks resolve with the
`cancelled` outcome; new callbacks are fenced. If the agent ignores the cancel
for `cancelGrace`, the process group is killed. A closed connection cancels
every turn it started. A client disconnect defaults to `turn/cancel`; the
runner never treats a lost connection as a completed turn.

Turn start is never retried by the transport on either side. The gateway sends
it once and inspects the typed result.

## Credentials and generations

Every runner start has a fresh generation. Leases are tagged with it and turns
echo it; a restarted runner can never satisfy a stale lease, and the gateway
must re-handshake before starting turns.

- **Stage**: writes the secret atomically (0600 in a 0700 per-instance
  directory keyed by a hash of the instance ID), records the profile, auth
  method, fingerprint (SHA-256 prefix), expected graph revision and staged
  time. It returns no secret material. Empty, oversized and control-character
  secrets are rejected; a profile that does not declare the auth method is
  rejected.
- **Bind**: activates the staged version when the returned `stageId`, version and graph revision match. Binding
  a new version retires the old one; the old version keeps serving turns that
  already hold leases and refuses new ones.
- **Retire**: the predecessor cleanup action. A bound version transitions to
  retired - its live leases keep serving until cleanup, exactly like the
  implicit retirement a bind performs - and it refuses new leases. Retirement
  of a bound version, including the idempotent retry of its drain, is only
  reachable behind an exact `matchGraphRevision` pin of the predecessor's own
  commit revision: a revision sent without the pin never authorizes a drain,
  and revision zero pins a revision-zero version exactly. A staged
  version that lost the commit race is revoked instead (only a disposable
  probe can hold its lease, and those leases are reported for cancellation).
  The stage ID alternative identifies only staged cleanup - a staged version,
  or the revoked tombstone a previous staged cleanup left behind - and can
  never retire a bound or draining version. Retiring
  is idempotent (`alreadyDraining`, `alreadyRevoked`), a missing
  version answers `not_found`, and `matchGraphRevision` pins the
  predecessor's own commit revision so a retire can never touch an
  in-flight enrollment's stage. A protected stage - probe-verified,
  graph-confirmed, recovered or leased - is only reachable behind an exact
  `matchGraphRevision` (or its exact stage ID), exactly like a scoped
  revoke. Completion of a revoked predecessor is reported only after the
  secret deletion is confirmed: a retry that still finds the secret
  re-reports the recorded probe leases (so a failed probe cancellation is
  retried with its process reap) and retries the deletion, answering an
  error instead of `alreadyRevoked` until the tombstone's cleanup is done.
  A drain whose secret erase fails keeps the revoked tombstone in memory
  and the manifest; the periodic sweep and the next load retry the
  deletion instead of dropping an unaccounted secret.
- **Lease**: turns acquire a lease on a bound version until cleanup. Retired and
  revoked versions refuse new leases. `leaseTTL` must cover `turnTimeout`,
  cancellation grace, and the bounded cleanup window (session close, interrupt,
  and process kill/reap); configuration validation rejects a shorter lease.
  An expired lease is reported by `Reconcile`/`Sweep` for cancellation, but
  its identity stays recorded on the version until the manager confirms the
  owning process was actually cancelled and reaped by releasing the lease:
  until then every pass re-reports it (a failed cancellation is retried) and
  the version's reap is delayed.
- **Revoke**: erases the secret, marks the version revoked, and returns the
  matching leases until cleanup releases them. Only turns on that
  instance/version are cancelled; a rotated replacement keeps running. If
  cleanup fails, retrying revoke returns the still-live lease identities.
  With `matchGraphRevision`, the revision must match exactly, including zero.
  A versionless scoped request must specify the preallocated stage ID and
  can only remove that stage.
- **Reconcile** (after either side restarts): drops staged versions that are
  not durable, drops unreferenced versions with no live lease, reports
  references the store cannot satisfy as `missing` and graph-revision
  mismatches as `mismatched`, and returns expired leases so their turns can be
  cancelled. A recovered stage remains protected until graph reconciliation
  confirms its revision and profile or removes it. When the bridge preallocates
  the stage ID, unverified stages can expire after a runner restart because
  verification is required before the graph can commit. The bridge uses
  `referencesOnly` to recover committed references without collecting unknown
  credentials, and it partitions the reference set by the verified store
  proof: only references pinned to that exact store identity and TLS trust
  anchor are sent to a store. Reconciliation reports legacy unpinned
  references for explicit re-enrollment and skips reference reconciliation
  entirely when the runner has no recorded store proof. References pinned
  elsewhere are reported in the same response. Durable recovery intents
  still use their own recorded store proof. Failed secret-file deletion
  retains a revoked manifest tombstone for the next reconciliation retry,
  and an unreferenced version holding an expired lease is retired and
  reported instead of being reaped - its reap waits for the cleanup release.
  On
  load, a retired version is dropped
  (leases are in-memory), and a bound version whose
  secret file is gone is downgraded to revoked and reported.
- Reconciliation persists each instance independently. If it returns an
  error, some earlier instances may already be reconciled; retry the same
  authoritative graph snapshot until the RPC succeeds. Revocation errors are
  also retryable, and live lease identities remain available until cleanup
  releases them.
- Credential version counters survive removal of the last version. Secrets never
  appear in status,
  logs, errors or the RPC.

## Permissions and MCP

The runner advertises no filesystem or terminal capability. A misbehaving agent
that calls `fs/*` or `terminal/*` receives a typed JSON-RPC method-not-found
error and a `capability_denied` diagnostic; no file or command is served.

The profile's `permissionModes` restrict what can be requested:
`deny` denies every agent tool permission prompt; `workspace-read` allows a
read-only tool only when every reported location resolves inside the attempt's
private workspace. Everything else is rejected with an explicit permission
event. Consumer-declared functions and injected search are not representable and
must be rejected by the gateway before dispatch.

MCP servers are administrator-installed per profile. Only `http` transport is
qualified; the agent must advertise HTTP MCP support. The gateway may request a
subset by name, never a URL, command or header.

## Seams

Story 3B (packaging) uses: `cmd/acp-runner -config <file> -check` as the
container readiness probe, `credentialDir` on a protected volume owned by the
runner UID, `workspaceDir` on a size-limited ephemeral mount, and only the
private listener port published on the runner network. It is implemented by
`Dockerfile.acp-runner` and the opt-in `acp-runner` service in
`docker-compose.example.yml`; the administrator procedure, the isolation rules
and the rollback path are in
[DEPLOYMENT.md](DEPLOYMENT.md#acp-runner), and the container gate is
`internal/e2e/acprunnerisolation` (`TestRunnerIsolation`).

Story 3C (gateway management) uses `acprunner.Client`: `Profiles`, `Stage`,
`Bind`, `Status`, `Reconcile`, `Probe`, `Revoke`, `StartTurn`, `CancelTurn`.
Before staging a credential, the bridge checks scoped-revocation support
and journals the runner transport, store proof, intended graph revision and
preallocated stage ID in SQLite. It records the returned version before
probing with one real generation. The runner saves verification before
returning `stageProtected`. After graph commit the bridge gives binding a
separate deadline before dispatching any revocation of a replaced instance.
An interrupted enrollment is recovered by reconciling the committed reference
or removing the exact uncommitted stage. This includes a first enrollment
that never added a provider to the graph. Use `POST /api/v1/acp/reconcile`
to retry stage recovery.

Upgrade the runner before enrolling or rotating credentials with the gateway.
Enrollment and rotation reject an instance that another provider references.
Binding a new generation of the same instance retires the previous version
and lets its active leases drain. Generic graph edits can remove references.
New credentials and replacements require the staged lifecycle.

The graph transaction also records each removed reference's revocation
intent and runner transport, and - for a same-instance rotation - the
predecessor cleanup intent: the drain the replaced version is owed. The
predecessor is deliberately not a pending revocation, because a revocation
would cancel its live turns. The intent is recorded inside the same
transaction as the rotation, so a bind the runner never confirms (including
a provider deletion or a later rotation that follows the failed bind)
cannot lose the cleanup: the row drives `credential/retire` at the recorded
store proof - the bound predecessor drains, a staged predecessor that never
bound is revoked - and reconciliation clears the row once the runner
confirms the drain, reports it as already gone, or the graph re-references
the version at the verified store. A rotation whose predecessor has no
store proof (a legacy unpinned reference) records nothing executable: the
old reference's revocation intent keeps requiring operator cleanup at the
original runner. `GET /api/v1/acp/revocations` lists both kinds with a
`kind` field; the shared retry/cancel endpoints address either by
`intent_id`.

Recovery tries the recorded endpoint first and
may try a configured alias. Each endpoint must authenticate under the
recorded TLS root and prove possession of the recorded store key. Changes
to the CA file do not change the recorded root. Only a verified store's
`not_found` response completes the intent. If a new root or volume replaces
the original, keep the old runner reachable under the original trust until
cleanup completes. A durable pending revocation fails closed while a
surviving unpinned reference may still own the same
runner/instance/version: without a store proof such a reference cannot be
partitioned to another volume, so the intent stays listed (no dial, no
attempt charge) until the reference is removed, re-enrolled at a verified
store, or the intent is explicitly cancelled - the graph hook records the
intent with its executable transport, and neither the hook nor recovery
erases the credential the survivor may still reference. The startup retry
queue holds every runner exactly once per round: each durable intent is
dialed and charged once per round, and a completed intent is never
re-created from a stale row copy.

`GET /api/v1/acp/revocations` lists exhausted intents and older intents
that lack store proof. Unpinned intents require operator cleanup at the
original runner. They remain durable even if a replacement graph reuses the
same instance and version. Use `POST /api/v1/acp/revocations/retry` for a
single manual attempt or `POST /api/v1/acp/revocations/cancel` to abandon an
intent after cleanup. Both accept an `intent_id` from the list.

Persisted runner IDs with conflicting CA configurations load for upgrade.
Resolve the conflict before reconciliation of live references or enrollment.
Persisted unmanaged ACP providers load with an empty managed allowlist.
Aliases that target unknown ACP offers or collide with the managed model
namespace remain editable in the graph and cannot override runtime routing.

A credentialed probe or turn on
a profile without
`credentialEnv` is refused with `invalid_params`: such a profile can never
inject the secret, so its "successful" generation would prove nothing.

## Verification

```sh
go test -race ./internal/acprunner/...
go test -race ./cmd/acp-runner/
go test ./...
```

The runner package tests use a fake peer for malformed frames, EOF,
unauthorized RPC, framing limits and non-retry behaviour, and a real child
process (the test binary doubling as an ACP agent) for model confirmation before
prompt, ordered update streams, denial of filesystem/terminal capabilities,
cancellation during a permission callback, process-group kill and bounded reap,
revocation scope, connection-loss cleanup, workspace erasure, lease release and
stage/bind/rotation/restart reconciliation.
