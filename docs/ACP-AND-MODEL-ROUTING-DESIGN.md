# ACP providers and ordered model routing

**Design approved, implemented, and reconciled below with the as-built semantics** (integration-audit repairs on `23eb2d2` and `937235b`). The first part is the approved design of record; "As built" records what the code does now, including the settlement and evidence rules the audit tightened. A consumer can request a stable model ID such as `coding` through any existing model endpoint. The administrator defines it as an ordered list, for example `agent-a/fast`, then `hosted/balanced`. Each request starts at the first healthy member that can honor the complete request. An ordinary single-provider slug continues to select exactly one offer. ACP supplies an agent runtime behind this interface. MCP supplies explicitly authorized tools to that runtime.

## Architecture and alternatives

Keep authentication, model discovery, HTTP semantics, Core conversion, tracing, pricing and configuration in Provider Bridge. Add a private companion service, the ACP runner, which owns agent processes and speaks a versioned, authenticated internal streaming RPC to the bridge. Its contract covers profile inventory, credential enrollment/status, capability probe, turn start, ordered updates, terminal outcome and cancellation. Bind each turn to an opaque ID and runner generation. A broken connection cancels the turn. Turn start is never transparently retried by the transport.

| Reference | Reuse decision |
|---|---|
| [acptoapi](https://github.com/AnEntrypoint/acptoapi) | Its named fallback queues and ACP HTTP facade demonstrate the consumer interface. Embedding the TypeScript gateway would add another authority for retries, model identity and translation. Keep explicit order and implement the selector against existing Go candidates. |
| [T3 Code ACP providers](https://github.com/pingdotgg/t3code/blob/main/docs/user/providers-acp.md) | Adopt the distinction between installed agent, authenticated provider instance and session. T3 controls interactive coding threads. Its workspace permissions and persistent thread semantics would grant model API callers different capabilities from ordinary inference. |
| [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) | Its provider-specific login and credential adapters are relevant to enrollment. Reuse a documented vendor login flow per supported profile. Importing the proxy would duplicate HTTP routing and make an independent credential store responsible for availability. |
| [OmniRoute](https://github.com/cheaper-inference/OmniRoute) | Its combos and quota-aware fallback illustrate availability across providers. Keep cooldown and attempt diagnostics, with administrator order as the sole priority. |
| [ACP specification](https://github.com/agentclientprotocol/agent-client-protocol/tree/main/docs/protocol/v1) and [Go SDK](https://github.com/coder/acp-go-sdk) | Use the typed Go client for JSON-RPC framing, notifications and cancellation. Pin a tested SDK and schema revision for ACP v1. Reject unsupported negotiated versions, and gate optional methods on the pinned schema and agent capabilities. A future major version needs a distinct adapter. |

The four application repositories identify their top-level licenses as MIT. Their patterns can be independently implemented. The Go SDK uses Apache-2.0 and this repository carries GPLv3. Distribute applicable dependency licenses, copyright and NOTICE files with artifacts. Record versions and verify per-component terms at packaging time. Each bundled agent, runtime, and vendor login has separate distribution and service terms. A supported profile can require an operator-supplied agent image when redistribution is unavailable.

### First qualification target

Qualify OpenCode v2.4.2 first. The release lists `opencode-linux-arm64.tar.gz` with SHA-256 `bf8d18dde87224629341ff398e76c7c17216b9b406affc728b6c1a5c136abf93`. Verify the downloaded archive before extraction and qualify the Linux/arm64 glibc container on the target architecture. Pin Go SDK v0.13.5, its bundled schema and negotiated ACP v1. The SDK pin fixes the client types and framing used by the harness. Qualify negotiation, model selection, cancellation and optional methods against the actual agent before enabling them. Requalify on SDK, schema or agent changes. Record image digests, distribution terms, notices, startup dependencies and host evidence. [OpenCode release assets](https://api.github.com/repos/anomalyco/opencode/releases/tags/v2.4.2), [ACP registry](https://cdn.agentclientprotocol.com/registry/v1/latest/registry.json), [SDK release](https://github.com/coder/acp-go-sdk/releases/tag/v0.13.5).

Launch `opencode acp` over stdio. Enroll an OpenCode Go key through the console, passing `OPENCODE_API_KEY` only to the intended instance. Use fresh HOME, XDG config/data/cache/state directories, private cwd and `OPENCODE_DB` per attempt. Eliminate inherited provider keys and user/project configuration. Test anonymous, invalid, working and revoked credentials against the intended provider. Discover the session model option and exact provider/model values. Discover at least two offers, switch from the default to a nondefault value with session/set_config_option, verify the returned option and capture the exact upstream provider and model. An invalid selection must prevent session/prompt and produce zero upstream generation requests. Use an administrator-vetted HTTP MCP server. OpenCode's HTTP MCP support does not qualify SSE transport or synchronous consumer function callbacks.

**First executable decision.** ACP v1 PromptRequest has no per-turn token limit. OpenCode's outputLimit reads model.limit.output and maps a length finish to max_tokens. Try an isolated per-attempt generated model configuration. Capture actual upstream caps for concurrent unequal limits, exact model, terminal reason and cleanup. Check cumulative generation across internal tool steps and ensure the tested mechanism can enforce remaining budget before every generation. Evaluate a minimal pinned extension or fork if stock configuration fails, including its build, image, license, patch maintenance and upgrade costs. A prompt instruction, a fixed model default or cutting off gateway output fails this gate. If stock passes, qualify Messages on that exact artifact. If only a prototype passes, require repeatable proof on the packaged shipping artifact before enabling Messages. Without that proof, proceed with OpenCode ACP for Responses and Chat Completions only. Document the limitation, skip ACP for Messages in mixed wrappers and return a native 400 identifying max_tokens when only ineligible ACP members are available. Existing HTTP Messages and ordered HTTP integration proceed independently. [Pinned OpenCode core](https://github.com/anomalyco/opencode/tree/v2.4.2/packages/core/src), [pinned ACP implementation](https://github.com/anomalyco/opencode/tree/v2.4.2/packages/cli-rs/crates/acp), [ACP schema](https://github.com/agentclientprotocol/agent-client-protocol/tree/main/schema).

## Management, persistence and model identity

Use the existing config graph and embedded console. Extend provider with protocol `acp`, runner identity, installed profile ID and credential reference. Authenticated bridge management handlers own profile discovery, probes, enrollment, rotation and revocation. Stage a secret at the runner, then bind its generation using the expected graph revision. Clean up a losing stage after checking durable references and leases. Reject unsupported login methods explicitly. The management flow is choose installed profile, create instance, enter a write-only secret or complete the profile's supported device/browser login, test authentication, discover models, enable offers, save. Offer manual entry of an exact model ID for profiles with a verified selection mechanism and incomplete discovery. Probing uses a disposable session. A fixed-model profile exposes one verified ID. A profile that cannot confirm selection must never label its default output as a requested model. Display discovered, enabled, authentication-required and unavailable as independent states. Refresh preserves selections and flags disappeared offers for review.

Extend route resources with an optional ordered array of provider/offer references. The UI creates a named wrapper by selecting one or more enabled offers and moving rows up or down. Validate nonempty membership, uniqueness, reference integrity and ID collisions with aliases and directly addressable slugs. Members are concrete pairs. Reject nested wrappers. Existing single-target routes retain their model overrides, public identifiers and execution semantics. An explicit conversion prepopulates a wrapper with the existing effective pair and shows any incompatible overrides before saving.

Use a versioned, transactional SQLite config-store migration with the graph revision as the optimistic write precondition. Add ordered membership with unique route/ordinal and route/pair constraints. Absence of the new membership field selects legacy behavior. Legacy providers retain unrestricted direct references until the administrator enables an allowlist. New managed providers start with an empty allowlist. Disabled or unknown managed offers are rejected consistently for slugs, alternate reference syntax, aliases, catalog reverse lookup and default resolution. Never redirect an explicitly disabled ID to a default. Disabling a member leaves its saved ordinal and skips it. Prevent deleting a referenced offer until the same transaction repairs references. Publish one immutable validated runtime snapshot per revision. In-flight requests retain theirs, except for credential revocation which cancels affected runner work.

Keep the YAML seed/mirror round-trippable with ordered membership and credential references. SQLite remains authoritative after initialization. Back up via SQLite backup or clean shutdown before upgrading. Rollback restores the matching binary and pre-migration database and mirror. Store ACP secrets outside the mirror in a protected runner credential volume, namespaced by instance. Stage credential versions before publishing references, retain the old version on failed saves and garbage-collect orphaned staged versions. The UI exposes secret replacement, revocation and login expiry. Browser callbacks bind state to the authenticated management session and expire. Graph GET, export, logs, traces, prompts and subprocess diagnostics must redact credentials.

Extend the existing models response in both shapes. List each enabled managed offer by slug and each enabled wrapper by its own ID exactly once. Preserve existing legacy alias deduplication. Two separately named wrappers may intentionally share members. Suppress wrappers with zero enabled members. Temporary cooldown and transient login outages affect availability status in management, never catalog identity. Advertise guaranteed capabilities as the intersection across enabled members. Per-request selection may use a richer member when its support is verified. Keep the requested wrapper ID in public response model fields and the actual provider, model, credential generation and attempt outcome in internal records. Price against the actual offer. Avoid recording absent usage as measured zero.

### Store upgrade and runtime publication

Add a startup migration runner before graph load. The existing `schema_migrations` table has no migration executor. Recognize the existing unversioned schema as the baseline after inspecting it. In one SQLite transaction per version apply DDL, backfill, check foreign keys and record the version. Refuse unknown newer versions. Add a route kind defaulting existing rows to legacy and create `config_store_route_members(route_alias, ordinal, provider_key, model_slug)` with primary key (route_alias, ordinal), unique (route_alias, provider_key, model_slug), a cascading route FK and a restricting composite offer FK. Backfill zero membership rows for legacy routes, including dynamic routes without a provider. An explicit conversion writes concrete rows with contiguous zero-based ordinals. Make the old required route target nullable for wrappers by transactional table rebuild. Backfill existing providers as unmanaged. When activating a discovered or manually verified offer, materialize its ModelDef and offer together, preserving existing shared metadata and explicit prices.

Validate the complete proposed graph for single edits, bulk replacement, imports and provider cascades. Remove or repair memberships in the same transaction before deleting referenced offers. Reserve a common public namespace across both catalog shapes and every accepted addressing syntax. Reject ambiguous new names before save. List enabled managed slugs even when they belong to wrappers. Apply existing alias shadowing only to legacy entries.

Prepare the entire immutable runtime snapshot, including catalog, capabilities, credentials references and executors, before opening the write transaction. Serialize commit and publication under one writer lock. Inside BEGIN IMMEDIATE compare the expected revision to the persisted revision, write all rows and increment using a conditional update, rolling back on conflict. After durable commit atomically swap the prepared pointer before releasing the lock or acknowledging success. On restart rebuild from the committed revision before serving. Mirror that revision by ordered atomic rename and retry failed mirror writes. Never import a stale mirror over a live database. For explicit mirror restore into an empty database validate all references, order and credential availability and surface missing generations as unavailable. Hold per-turn generation leases until cleanup, drain old versions on replacement and cancel only leases matching the instance and generation on revocation. After a crash reconcile staged versions against durable references and live runner leases before garbage collection.

Add ACP to protocol whitelists in config parsing, graph validation, catalog construction and console controls. Branch provider startup and validation by protocol before HTTP client construction. ACP requires runner/profile/credential references and accepts empty HTTP base URL and API key (the existing NOT NULL columns can hold empty strings). Keep HTTP validation for HTTP instances. Use the old manager's implicit candidate fallback only for legacy resolution.

## Request execution and wire contracts

Place the ordered executor after inbound validation and explicit resolution, before any provider selection or response writer. In provider/manager.go extend ResolveModel to return explicit members in saved order. Today aliases resolve to one pair, direct references can accept arbitrary model names, and dynamic candidates are sorted by provider priority. Preserve those legacy distinctions. In server/dispatch.go intercept explicit wrappers and ACP before the preferred-protocol branch. Keep ordinary Responses raw passthrough and adapter dispatch intact. In inbound_handlers.go route managed Chat and Messages requests through the same selector. Factor single-candidate invocation from core_upstream.go behind an attempt boundary returning Core events or a complete result. Never pass the full list into a nested retry loop. Each candidate gets a fresh request copy, candidate-specific visual/search policy, reasoning cache namespace and cancellation scope. Keep protocol packages independent of services.

Eligibility is a matrix of inbound wire, outbound executor, feature set and execution policy. Existing Anthropic and Chat upstreams can use their Core executors. A raw Responses upstream can participate for Responses with preserved wire fields and an attempt-local buffered writer. For other inbounds it needs a tested Core conversion in both directions. Google-genai similarly requires a working executor for the requested path. Mark unsupported matrix cells in management and skip them before dispatch. Validate original wire fields before lossy Core conversion. Stateful Responses continuation IDs require authenticated ownership and upstream affinity or verified bridge-side reconstruction. Reject unsupported continuation, background execution and stored-response semantics before dispatch.

For managed Chat and Messages implement an outer attempt loop in each handler through the shared selector. For managed raw Responses invoke one exact HTTP candidate, capture status/headers and parse complete SSE events before forwarding. Disable hidden key rotation and HTTP retries on this path. Any allowed switch of credential must be explicitly selected and charged to the same attempt budget before either boundary. Replace eager status/header writes and flushes in all three managed streaming writers. Set public model identity explicitly in Responses objects and nested stream snapshots (including raw passthrough for managed routes), Chat responses and all chunks including usage, and Anthropic messages and message_start. Retain actual offer identity separately through usage accounting.

Treat omitted Responses `store` as the API default of true. Accept true or omission only on a member providing verified storage, ownership and retrieval semantics. Stateless ACP requires explicit false. A `previous_response_id` binds to the original authenticated owner and upstream storage domain, even with store false on the new turn. No cross-member replay of that ID. A caller supplying complete explicit input history without an ID makes a fresh request, eligible only where every historical role and item can be represented.

| Inbound | Successful wire behavior |
|---|---|
| Responses | Return a Response object with requested model, status and typed output items. Stream response.created, in_progress, output item/content part lifecycle, text deltas and done events, then response.completed or response.incomplete with the reason. Function calls from capable members preserve call ID and JSON argument text. |
| Chat Completions | Return chat.completion with assistant message and finish_reason. Stream chat.completion.chunk with stable ID/model, assistant role, incremental content or indexed tool calls, final finish_reason, optional usage-only chunk for include_usage and [DONE]. Tool arguments are JSON strings, including empty fragments. |
| Anthropic Messages | Return message with ordered typed content blocks and stop_reason. Stream message_start, content_block_start/delta/stop, message_delta and message_stop. Preserve supported thinking signatures and tool_use ID/input. Tool results enter Core as role tool. count_tokens uses the existing documented estimator semantics or a verified tokenizer where required and never starts an agent turn. |

ACP v1 session/prompt is a turn on a stateful agent. For the initial portable profile accept a single user text turn, plus images only when negotiated and supported end to end. Admit system instructions, full message histories, developer roles, previous assistant output, tool results, structured output, sampling, stop sequences, token limits and reasoning controls only when a tested profile can represent the requested semantics. Never flatten privileged roles or simulate client tool calls by parsing prose. An agent's internal tool notifications are diagnostic events. Consumer-declared functions, mandatory tool choice and injected search require separate verified execution support. If no member supports a valid request return a protocol-native 400 identifying the unsupported field. This means some normal coding-client requests require a capable HTTP fallback. Document each profile's tested matrix in the UI.

Messages requires positive `max_tokens` on every valid request. Without verified enforcement of that output-token cap the candidate supports zero Messages generation requests. Omitting the field, truncating streamed text, or accepting a nominal model maximum cannot qualify the profile. Verified enforcement gates ACP Messages only. Apply the approved two-wire release branch whenever the shipping artifact lacks proof, including for direct ACP slugs.

Map text updates to Core text, negotiated public reasoning only to the corresponding supported wire block, end_turn to normal stop, max_tokens to length/incomplete. Preserve meaningful refusal content where supported. Map other terminal reasons explicitly or fail closed with an upstream error. An unsolicited cancelled result is a failure. Obtain usage only from a verified source, omit optional unknown fields and mark any required wire counts as estimates in internal accounting. Never synthesize signed thinking. Reuse inbound adapters for both streaming and collection; cover CoreToolCallArgsDone as well as incremental arguments.

## Commit, fallback and health

Stage headers and lifecycle, role, ping and empty chunks in bounded attempt-local storage. Commit immediately before writing the first semantic content or a validated terminal success, whichever arrives first. A successful empty response is eligible to commit. Flush staged frames in order with a single public request ID. Buffer overflow or time to first content exceeding the configured budget fails the attempt before writing. Disable middleware eager flush for this path. After any header/body write, including a failed write, a second model cannot contribute. On subsequent failure emit Responses response.failed, Anthropic event error, or a Chat SSE error envelope and end the stream without a successful finish chunk. Disconnection ends writes. Before commit, use the inbound protocol's JSON error shape and HTTP status.

Independently track whether upstream work could already have produced external effects. For profiles with agent tools, mutating MCP or uncertain side effects, crossing prompt dispatch closes the retry window even before visible text. Apply the same rule when an HTTP attempt invokes a server-side action whose outcome is ambiguous. Buffering a nonstream response does not make replay safe. A client cancellation always wins over fallback. Propagate context to the active attempt, send ACP session/cancel once via the SDK's cancellation path, drain until terminal acknowledgment within a bounded grace period, then terminate and reap the isolated process group. Never penalize health for a downstream disconnect.

| Condition before either boundary | Action and scope |
|---|---|
| Malformed input, unknown public ID, bridge authentication or policy denial | Terminal native 400, 404, 401 or 403 respectively. No cooldown. |
| Candidate lacks a requested feature | Skip before sending. No health penalty. |
| Agent executable/model missing or provider login rejected | Quarantine the affected profile, offer or credential generation until successful probe or corrected configuration. Try next eligible member. Never return upstream credentials or suggest the caller replace its bridge token. |
| Upstream quota or 429 | Cool the affected quota scope (credential-wide when shared, otherwise pair). Honor Retry-After including HTTP dates. Without a hint start at 30 seconds and double up to five minutes. |
| Network failure, 5xx, crashed runner or candidate timeout | For replay-safe work try the next candidate, backing off from two seconds to one minute with jitter. Runner unavailability affects its profiles. Distinguish request deadline exhaustion, which terminates the entire request with 504. |
| Unclassified upstream rejection | Preserve a sanitized terminal 502 and diagnostic cause. Avoid retrying deterministic bad requests or classifying arbitrary text as quota exhaustion. |

For side-effect-capable turns the bridge marks the attempt non-replayable before sending the first RPC that authorizes prompt execution. A lost start acknowledgment, runner crash or ambiguous delivery cannot reopen that window. Apply the same boundary before dispatching an external server-side tool. Require a typed terminal result (success, incomplete, cancelled or failure) after ordered updates. EOF without a terminal is failure even after text. On cancellation resolve every outstanding ACP permission request with the cancelled outcome, fence new callbacks and bound the drain before process cleanup.

Carry upstream HTTP status and parsed Retry-After from both stream-open and ordinary HTTP errors through typed attempt results and the runner RPC where available. Acquire half-open leases atomically for the actual shared scope (runner, profile, offer or quota/credential domain), tagged with generation, expiry and unique owner. Only the current owner/generation can clear or renew the lease. Expiry permits recovery after crashes. Across all members first compute semantic eligibility. Zero compatible members yields 400. Among compatible members exclusively quota-blocked yields 429 and the earliest usable Retry-After rounded up in seconds. Other exhausted combinations, including quarantines, yield 503, with a hint only for a known recovery time. Terminal input, policy, deadline and ambiguous post-dispatch errors retain their specific handling.

Each pair gets one attempt per request, bounded by an overall deadline. Do not sleep through cooldown on the request path. After expiry permit a single half-open attempt across concurrent requests. Success clears the failure counter, and other requests continue down their own ordered lists. Persist quarantine and quota reset times in SQLite operational state, separate from config revisions. Ephemeral transport cooldown can reset on restart. Scope keys by credential generation so rotation recovers immediately. When all eligible members are rate limited return 429 with earliest usable Retry-After. Mixed temporary failures return 503 with a retry hint only when known. Emit one consumer completion and per-attempt diagnostics including skip reason, latency, commit state and actual model. Track incurred failed-attempt usage separately where available.

## Agent lifetime, MCP and deployment

A runner profile is a versioned administrator-installed executable, argv template, supported auth flow, model-selection mechanism and sandbox policy. The management API selects a profile ID. Consumers cannot supply commands, environments, working directories or MCP endpoints. Run one isolated process per active session, initialize and negotiate, configure exact model, create an empty private workspace, then issue a prompt after configuration is confirmed. Where model selection is session-scoped, create the session first and apply the verified option before prompting. Default to a fresh session for each independent model request. Client session headers alone never authorize access to agent history. Concurrent requests get independent sessions. No transparent persistent conversation resumption in the baseline. Reject a history-dependent turn a profile cannot reconstruct. Bound startup, turn duration, idle time, processes, file size, queued work and diagnostic output. Close supported sessions, reap descendants and erase workspace on completion, expiry and shutdown. On startup sweep owned stale workspaces and expire stale generation IDs. Keep only instance credentials across restart.

Register MCP servers per administrator trust domain with explicit allowed transports, destinations and tool privileges. Pass only compatible configured servers at ACP session creation. Use scoped credentials and vetted read-only tools by default. Deny agent permission prompts without a matching narrow policy, and advertise no client filesystem or terminal capabilities. Agent-local tools can bypass ACP callbacks, so isolation must also be enforced by the runner's OS/container boundary and installed profile. A profile with uncontrolled shared files, shell or network privileges cannot qualify as a replay-safe inference profile. Partition agents with different trust or credential domains into separate runner containers. Restrict egress, exclude host home, Docker socket, repository and bridge config mounts. Do not accept user-selected MCP URLs, stdio commands, or arbitrary tool authorization headers. Keep tool results within the agent session. MCP capability alone does not implement a synchronous client-tool round trip. [ACP session setup](https://github.com/agentclientprotocol/agent-client-protocol/blob/main/docs/protocol/v1/session-setup.mdx)

On the mini retain the distroless nonroot gateway, existing port, config argument and SQLite volume. Install an optional Compose runner image containing pinned native runtime dependencies and supported agents for the host architecture. Expose only the private authenticated runner endpoint on a dedicated network. Provision its transport identity and separate writable credential volume once, with private modes and runner UID ownership. Give temporary workspaces a size-limited ephemeral mount. Use an init/reaper, resource limits and graceful shutdown. Probe runner readiness separately so HTTP-only deployments and fallbacks work during a runner upgrade. Normal provider creation, login, offer enablement, reordering and rotation occur in the console. Installing a new executable profile or changing container trust boundaries is a deployment operation. Worker/WASM deployments without a runner report ACP unavailable.

Bind RPC only to a private network with mutually authenticated bridge and runner identities and instance-scoped authorization. Default-deny agent egress and allow only the profile's vendor and configured MCP destinations via a controlled proxy, including DNS and redirect checks. Give each instance its own credential mount visible only inside that instance's isolation boundary. A shared credential parent mounted into agent processes defeats isolation even with per-instance directories.

## Real-agent qualification fixtures

Run each eligible body with streaming disabled and enabled against an ACP-only wrapper named `qualified`, using the pinned image. Save exact requests, redacted wire frames, terminal outcome, instance, model-selection evidence and attempt count. A mock, skipped ACP member or HTTP success cannot satisfy these gates.

| Endpoint | Minimal JSON body (streaming variant adds `"stream":true`) |
|---|---|
| /v1/responses | `{"model":"qualified","store":false,"input":"Reply OK"}` |
| /v1/chat/completions | `{"model":"qualified","messages":[{"role":"user","content":"Reply OK"}]}` |
| /v1/messages | `{"model":"qualified","max_tokens":8,"messages":[{"role":"user","content":"Count upward until stopped"}]}` |

For qualified Messages verify output-limit enforcement and native truncation with a prompt that reaches the cap. Otherwise use the Messages body in both modes to verify a native 400 naming `max_tokens` before any agent turn for both an ACP-only wrapper and a direct enabled ACP slug. Then change only the model ID to a mixed wrapper and verify success through the eligible HTTP member with zero ACP turns. Separately invoke a configured read-only MCP tool that returns a fresh nonce, correlate one real server invocation with the returned nonce, and confirm the agent cannot reach an unapproved destination. From one instance attempt to read a second instance's credential mount and call the private RPC without bridge identity. Require denial in each case. Record runtime dependency digests, supported authentication terms, platform startup, storage behavior and all observed capability limits before advertising support.

## Acceptance evidence required before release

- Upgrade a populated deployment and compare legacy aliases, default resolution, direct references, catalog shapes and live Codex streaming before and after. Round-trip new graph data through restart and mirror restore. Submit concurrent conflicting edits and interrupt a credential rotation. Verify the graph always references a usable credential version or explicitly shows revoked status.
- On a mini-equivalent Compose deployment enroll an actual agent from the console, confirm exact model selection, enable two offers, reorder a wrapper and invoke its public ID on all three endpoints in streaming and nonstreaming modes. Disable the first offer and verify every addressing syntax. Restart both services and repeat without editing files.
- Use a deterministic ACP peer and HTTP upstream to fail before content, after role/ping, after text, after an internal action and during cancellation. Capture raw wire frames. Assert a single lifecycle and completion, correct HTTP/native error envelopes, no duplicated action, bounded cleanup, and no fallback after either boundary. Exercise slow readers, empty output and malformed terminal frames.
- Exercise quota expiry, concurrent half-open probes, credential rotation, mixed protocol order, unsupported tool/thinking/history input, shared quota and exhausted lists. Assert the chosen member, public ID, actual billing identity and Retry-After. Verify no conversation, credential or filesystem data crosses two concurrent instances.
- Run the repository's live consumer matrix against legacy and wrapper IDs, including Claude Code thinking/tools, Codex Responses function continuation, LibreChat streaming tool arguments, listing and server-executed web search. Use a verified capable member for each contract and check explicit rejection on ACP-only wrappers lacking it. Confirm both synthesized tool argument forms survive. Exercise a denied permission request and runner restart during a turn. Inspect graph exports, logs and traces for secret leakage.

---

# As built

This appendix records the design as implemented, including the rules added by the
integration audits on `23eb2d2` and `937235b`. It is normative for behaviour; the approved design
above is normative for intent. Where the two differ, this appendix is what the
binary does and the difference is called out as a limitation.

## 1. Problem

Provider Bridge used to answer one request with one provider/model pair. Real
deployments need more:

- one public model name for several upstream offers, tried in administrator
  order, with a *single* answer delivered to the consumer;
- an agent-runner offer (ACP) that is not an HTTP endpoint at all, sitting in
  the same fallback list as HTTP offers;
- per-offer health that survives a crashed process, reacts to quota vs. outage
  vs. a bad credential differently, and never lets a dead upstream look alive;
- a consumer wire that is always that consumer's native protocol, whatever the
  member that actually served it.

The constraints that make this hard are the ones that shape the design:

1. **A fallback is only possible before the first byte reaches the consumer.**
   Once any semantic content is written, the request belongs to that member.
2. **A success may only be claimed once the consumer received a terminal.** A
   stream that commits and then dies is a failure, not a truncated success.
3. **Accounting must never bill a turn the consumer did not receive** and never
   bill an unmeasured turn as zero tokens.
4. **Health must be evidence-based.** Success clears a cooldown only when the
   successful probe belonged to the request that held the probe lease.

## 2. Concepts

| Concept | Code | Meaning |
|---|---|---|
| **Offer** | `provider.ProviderCandidate` | one concrete `provider/model` pair |
| **Route** | `provider.ModelRoute` | an alias; either legacy `Provider+Name` or an ordered `Members` list |
| **Wrapper** | `provider.ResolvedRoute.Explicit` | a route with `Members`; resolution returns a plan, not one target |
| **Member** | `attemptMember` | one planned attempt unit: candidate + mechanism + runtime registration |
| **Mechanism** | `attemptMechanism` | how a member is executed: `rawResponses`, `adapter`, `acp` |
| **Scope** | `healthScope` | a health bucket: `offer:<provider>/<slug>@<gen>`, `provider:<key>@<gen>`, `quota:<key>@<gen>`, `runner:<id>` |
| **Attempt** | `attemptFunc` | one member execution with its own context, snapshot and owner token |
| **Commit** | `stageOutcome.Committed` | bytes reached the consumer; no other member may contribute |
| **Settlement** | `healthSettlement` | the one-way, post-terminal decision about health and accounting |

## 3. Routing

### 3.1 Resolution

`ResolveModel` (in `internal/service/provider/manager.go`) resolves an inbound
`model` string:

1. a route alias (`routes.<alias>.members` → an ordered wrapper; otherwise the
   legacy single target);
2. a `provider/model` slug exposed by `/v1/models` (resolves natively);
3. a dynamic-catalog `model(provider)` reference.

A resolved wrapper carries `Explicit=true` and its `Candidates` in
administrator order. `orderedDispatchRequired` sends a request to the
coordinator when the route is explicit **or** any candidate is an ACP offer: an
ACP offer has no HTTP dispatch path, so even a directly addressed ACP slug takes
the ordered route (with a one-member plan).

### 3.2 Planning

`planOrderedAttempt` freezes one `attemptPlan` from the request's pinned
`runtime.ConfigSnapshot`:

- `Members`: eligible members in order, each with mechanism + runtime
  registration (key index, generation);
- `Skipped`: members excluded *before* dispatch, with the reason
  (ineligible inbound, missing capability, unusable ACP reference);
- `Snapshot`: the single revision used for resolution, transport, credentials,
  feature policy and pricing.

Eligibility is decided against the **inbound** and the request's features
(`memberIneligibility` / `continuationIneligibility`), never against what the
member happens to support at execution time. A member that cannot represent the
request is skipped with the field name; it is not silently degraded.

## 4. Coordination

`coordinate` (in `ordered_attempt.go`) walks the plan.

```
for each member (administrator order):
    take admission for every scope (offer, provider, quota, runner)
        └─ not admitted → skip, record which scope and why
    attempt := run(member) with a fresh, deadline-bound context
        └─ pinned snapshot, pinned key index, single-attempt policy
    if !committed → release leases, record failure health, continue
    if committed and settled → done
    if committed, terminal pending → return a healthSettlement; STOP
aggregate error: 429 only if quota was the ONLY reason nothing served
```

Rules that matter:

- **Unique owner token per attempt.** The token is
  `model#ordinal#attempt#seq`; two requests can never share a half-open lease.
- **Snapshot pinning.** Transport, credential selection, feature policy and
  pricing read the attempt's pinned snapshot. A config reload or credential
  rotation mid-request cannot swap the upstream, key or price under an attempt.
- **One attempt per member per request**, bounded by the request deadline and
  by `attemptTimeout`.
- **Aggregate classification.** The branch is chosen by the *scope class*, not
  the quarantine flag: all-quota → `429` with the earliest `Retry-After`; any
  non-quota exhaustion (transport, quarantine, an earlier non-quota failure) →
  `503`. Ineligible-only → `400` naming the field.
- **Side effects close the replay window.** An ACP turn marks the attempt
  non-replayable once the runner acknowledged the prompt; a later failure is
  terminal rather than retried.

### 4.1 Health

Each scope holds a failure count, a cooldown and a quarantine flag.

| Failure | Scope | Cooldown |
|---|---|---|
| quota / `429` / `402` | `quota` | upstream hint, else doubling floor→ceiling, durable |
| transport / 5xx / timeout | `offer` (and `runner` for a runner outage) | doubling floor→ceiling, jittered |
| bad credential / auth | `provider` | quarantined until a successful probe |
| model missing / unusable reference | `offer` | quarantined until a successful probe |

- **Generation-scoped keys.** A key quarantine or cooldown is written under the
  credential generation the attempt actually used. A rotated credential does
  not inherit the old key's block, and a late report from the retired
  generation cannot touch the new one.
- **Half-open probe.** An expired-failure scope admits exactly one probe: the
  first request takes a lease (TTL `halfOpenLeaseTTL`), everyone else is told
  when to retry. The lease bounds a crashed probe.
- **Lease renewal (owner + generation fenced).** A stream can outlive the TTL,
  so a probe whose terminal is still pending **renews** its lease: the deferred
  settlement re-asserts it every `halfOpenLeaseTTL/3`, and `renew` only extends
  a lease whose owner **and** credential generation still match. Without
  renewal a competing request could take the lease mid-stream and the only
  evidence about the scope would come from an attempt that no longer owns it.
  Renewal is itself bounded: after `halfOpenLeaseLifetimeCap` (10m) it stops, so
  a renderer that dies without settling lets the lease expire instead of
  blocking the scope forever.
- **Owner-only settlement.** `reportSuccess` ignores a success from a request
  that does not own the lease, so a concurrent success cannot clear a cooldown
  the probe is still testing.
- **Durable ordering.** Scope versions come from a process-wide monotonic
  counter; a durable write at or below the last *applied* version is dropped
  even when a different registry captured it.

### 4.2 Deferred settlement (streams)

A committed **stream** is not a finished turn. `markAttemptHealthDeferred`
makes the coordinator return a `healthSettlement` instead of reporting success,
and — critically — **retain the half-open lease it took at admission**.
Releasing at the commit would let a second request probe a scope whose only
evidence is still in flight.

The renderer that owns the consumer wire settles exactly once:

| What the consumer received | Settlement |
|---|---|
| validated success terminal | `Success()` → clear the scopes, release the lease |
| failure terminal, or no terminal | `Fail(f)` → cool the implicated scopes, release the lease |
| disconnect before the terminal | `Abandon()` → release the lease, record nothing |

The same verdict drives completion accounting: a stream that did not deliver a
terminal is recorded as an **error**, never as a success, and its usage is not
billed. A buffered (non-streaming) attempt settles **after its write**, not at
its commit: the whole body was validated before it was rendered, but it still has
to reach the consumer, and a failed write is a disconnect (`Abandon()`), not
evidence about the upstream. The raw Responses passthrough writes its collected
body inside the commit, so a rejected write there is already reported as a
client-gone attempt.

A **synchronous** verdict (a buffered body, or a stream whose terminal is already
known) is reported while the attempt still OWNS its half-open probe lease, and the
lease is released only afterwards. Releasing first opened a window in which a
competing request took the probe, so the attempt's own report was ignored as a
non-owner's and a successful probe never cleared the scope.

## 5. The commit boundary

### 5.1 Staged Responses wire

`stagedAttemptWriter` implements `http.ResponseWriter` and holds status, headers
and bytes until the attempt commits:

- **Lifecycle-only prefix** (`response.created`, `response.in_progress`, empty
  deltas, pings) is staged; a failure there aborts so a sibling may serve.
- **First semantic frame or validated success terminal** commits: everything
  staged is flushed in order, then the writer becomes a frame gate.
- **After the commit**, exactly one terminal is forwarded and nothing follows
  it. A committed failure is rendered as one protocol-native terminal.
- **Terminal validation is protocol-specific.** Only the events the Responses
  wire defines can carry or terminate a Responses stream. The classifier reads
  the wire the writer is staging, so a Chat Completions finish chunk or
  usage-only chunk, an Anthropic `message_delta`/`message_stop` and the Chat
  `[DONE]` marker are **foreign terminals**: they never settle a Responses
  attempt as a success. (Classifying by shape alone let a foreign terminal reach
  a Responses consumer as a success it cannot decode.)
- **Terminal identity.** A success terminal must carry a Response object, a
  status matching its event type, no error, and the id the stream *opened*
  with. When the stream opened with an id, a terminal without one is invalid.
  An invalid terminal is never forwarded: before the commit it aborts, after it
  the stream ends with one native `response.failed`.
- **The verdict is FROZEN at the first delivered terminal.** Once the one
  terminal reached the consumer, later frames are dropped before any state is
  touched: they cannot change the wire, the health verdict or the billing
  verdict. An invalid or foreign terminal received *before* any terminal
  delivered SEALS the stream as a failure: later frames are dropped — including
  a late, perfectly valid `response.completed` — and Finish closes the stream
  with one native failure terminal. A failure may never be "recovered" into a
  success, and a delivered success may never be turned into one. (Sealing after a
  *delivered* success used to flip the billing verdict to "no terminal
  delivered", so a turn the consumer received and finished was recorded — and
  priced — as an error.)
- **An undecodable failure terminal is NORMALIZED.** A generic SSE `error` event,
  a `response.failed` without a Response object, with a status other than
  `failed`, without an error object, or naming a different response is not a
  terminal a Responses client can decode. It is replaced by the bridge's typed
  `response.failed` (opened id and model, `"object":"response"`,
  `"status":"failed"`, an empty `output`, the error object and the stream's own
  `sequence_number`), never forwarded raw. A decodable native failure for THIS
  stream is forwarded verbatim, exactly once.
- **The billing evidence is bounded.** The writer freezes the usage the delivered
  terminal carried (a few integers) instead of retaining the forwarded body: a
  multi-megabyte answer is no longer held in memory a second time only to be
  priced, and no suppressed or late frame can alter the frozen report.
- **The native failure terminal is typed.** The appended `response.failed`
  carries the `sequence_number` that continues the stream (one past the last
  event it carried) and a Response object with the id **and** model the stream
  opened with, `"object":"response"`, `"status":"failed"`, an **empty** `output`
  array and the error object. A client parses the event, so an untyped frame is
  an undecodable terminal that loses the identity of the response it ends.
- **SSE framing.** Frames are split on `\n\n` **or** `\r\n\r\n`. A terminal that
  arrives without its blank line is still the terminal and is
  **dispatched with the missing blank line**; forwarding a raw tail would leave
  the consumer with an invisible terminal and a stream that looks truncated. The
  rule holds only when the body ENDED: when the upstream body was CUT
  (`upstreamBodyErr`, e.g. `io.ErrUnexpectedEOF`), the missing boundary IS the
  truncation, so the tail is never promoted — a cut terminal whose closing brace
  never arrived is not an answer, and a committed stream is sealed so `Finish`
  emits one native failure terminal.
- **`[DONE]` is not a Responses terminal.** It is the Chat Completions marker;
  on a Responses wire it is a protocol violation that ends the attempt.
- **One SSE reader.** Terminal classification and the public-model rewrite share
  `nextSSEFrame`/`ssePayload`, so a legal `data:` line without a space after the
  colon and a multi-line data payload are read the same way everywhere.
- **Content-Length.** Removed whenever the body is rewritten or re-framed: the
  writer may drop a terminal, append one, or rewrite identities.
- **A collected body is validated before it commits.** A non-streaming Responses
  body commits only when the whole body arrived, parses, AND is the native
  Response object the wire promises: a Response `id`, `"object":"response"`, a
  SUCCESSFUL terminal `status` (`completed`/`incomplete`), an `output` array and
  no `error`. A read that failed (`io.Copy`'s error is handed to the stage), an
  empty 2xx body, a truncated JSON object, an `{"error":…}` envelope,
  `"status":"failed"`, a bare `[]` or `null` are transient attempt failures, so
  a sibling member may still serve: nothing reached the consumer. Complete JSON
  was not enough — a 200 carrying an error envelope committed as the answer, so
  the consumer received a "success" it had to reject and the fallback window was
  spent. A stream whose validated terminal was already DELIVERED stays a
  delivered success however the body ends afterwards.

### 5.2 Staged Core events (Messages / Chat)

`stageCoreOutcome` applies the same rule one layer up, staging
`format.CoreStreamEvent`s until the first semantic event or a terminal. On
commit it replays the staged events and continues with the live remainder under
the attempt's still-live cancellation scope. A Core stream that ends without a
terminal is closed with a `core.failed` event so the client adapter renders the
protocol-native error.

**A collected Core result is not an outcome either.** Committing the buffered
result only proves nothing reached the consumer yet; the body still has to be
encoded and written. The Core (Messages/Chat) and ACP Responses handlers
therefore mark health deferred, marshal the payload BEFORE the status is written
(so a rendering failure never leaves a 200 with no body), write it, and settle
exactly once afterwards:

| What happened | Settlement |
|---|---|
| whole body written | `Success()` → clear the scopes, bill the measured usage |
| the write failed | `Abandon()` → release the probe, cool nothing, bill nothing |

A downstream write failure is a DISCONNECT, not evidence about the upstream:
settling success at the commit used to clear a cooldown (and bill a turn) for a
body the consumer never received.

- **The replay honours `ctx` and stops at the terminal.** `replayCoreEvents`
  selects on the attempt's context for every send, and once the terminal is
  forwarded (or the consumer went away) it drains the rest of the upstream
  stream instead of forwarding it: an adapter returns at the terminal, so a
  relay that kept sending after it would block forever and leave the producer
  stuck on a full channel. `teeCoreUsage` does the same one layer down.

### 5.3 Bounded memory

A managed answer is never held wholesale:

- **Usage comes from the terminal, not the body.** A managed raw passthrough
  hands its completion to the writer, which prices only the usage the DELIVERED
  terminal carried (a few integers). The body is copied again only when tracing
  is enabled — tracing records the upstream wire, and it is diagnostic evidence,
  never a billing source.
- **Bytes after the frozen verdict are discarded.** Once the one terminal
  reached the consumer, later bytes are neither forwarded nor buffered.
- **One post-commit frame is capped.** A frame that cannot be classified within
  bounded memory — one that never ends, or a COMPLETE frame above
  `postCommitFrameLimit` — bounds the stream: nothing of it is forwarded and the
  stream is sealed as a failure (one native failure terminal) instead of growing
  without limit. The bound applies per FRAME, not per write, so the verdict never
  depends on where the upstream's write boundaries fall: the same oversized frame
  is refused whether it arrived in one write or sixteen.

## 6. Rendering and wire contracts

### 6.1 Public model identity

Billing keeps the actual offer; the consumer sees the public alias. The rewrite
runs *after* the commit (Responses frame transform, `applyAnthropicPublicModel`,
`applyChatPublicModel`). It never changes the recorded usage/billing model.

### 6.2 One terminal, one identity

| Wire | Success terminal | Notes |
|---|---|---|
| Responses | `response.completed` / `response.incomplete` | identity must match `response.created`; nothing after it |
| Chat Completions | chunk with `finish_reason`, then `[DONE]` | `[DONE]` only when a finish chunk was delivered; an error envelope ends the stream without it; a rejected `[DONE]` write is a downstream disconnect, never a delivered turn |
| Anthropic Messages | `message_delta` (stop reason) **and** `message_stop` | both are required before the turn counts as delivered |

### 6.3 Usage

- **Provenance is internal.** `format.CoreUsage.Reported`/`Source` decide
  accounting; the wire shapes never carry provenance.
- **Anthropic Messages always renders schema-valid usage objects.** Both
  required integers are present on `message_start`; `message_delta.usage`
  carries `output_tokens`. An unmeasured turn renders zeros marked `Estimated`
  (a schema placeholder, never a measurement).
- **The delta merges the measured start input.** An Anthropic upstream's
  `message_delta` reports output tokens only; rendering it from its own report
  alone would make the last usage object a consumer reads claim a zero-token
  prompt. The measured `message_start` input (fresh + cache reads) is merged
  into the delta unless the delta measured the prompt itself.
- **`"usage": null` is absence.** `encoding/json` routes `null` through
  `Usage.UnmarshalJSON`; treating that as a report would turn "not measured"
  into a measured zero.
- **Chat Completions** renders usage only when the consumer asked for it
  (`stream_options.include_usage`); accounting reads `AccountingUsage`
  regardless.
- **A Chat upstream EOF without a `finish_reason` is a failure.** The upstream's
  own finish reason is the only terminal claim it makes; synthesizing a
  completion at EOF reported a cut-off answer (and billed a generation the
  upstream never claimed) as a finished turn. The truncation is delivered to a
  Chat consumer as one SSE error envelope, with no `[DONE]`.
- **The Chat stream reader publishes HOW the body ended.** A closed channel
  cannot distinguish the upstream's own `data: [DONE]` from a body that just
  stopped from a read that FAILED, so the reader emits one end-marker chunk
  (`StreamEndDone` / `StreamEndEOF` / `StreamEndError` + reason) that is never
  serialized and never forwarded. The provider adapter honors it: an error
  overrides a finish_reason that arrived earlier, `[DONE]` without a
  finish_reason is truncated, and a 200 body carrying an error object is an
  upstream failure rather than a turn.
- **The Chat client adapter stops at the FIRST terminal.** A finish chunk after
  an error envelope (or an error envelope after a finish chunk) gives one turn
  two contradictory verdicts, so the loop ends at the first terminal it renders.
- **The billed stream usage is frozen at the terminal.** `teeCoreUsage` stops
  recording usage once the Core stream reaches its terminal: a late delta, or a  duplicated `message_delta`, can no longer rewrite what the delivered turn is
  billed for.
- **Accounting merges the halves of a streamed measurement.** An Anthropic
  upstream reports the prompt count on `message_start` and the output count on
  `message_delta` (whose own input is 0). `StreamUsage` merges the two measured
  halves and never lets an unmeasured placeholder overwrite a measurement, so a
  measured prompt is not accounted as zero input tokens.
- **A managed raw Responses passthrough bills only a DELIVERED terminal.** Its
  completion is computed when the attempt closes, from the frames the terminal
  gate actually forwarded (read with the shared SSE reader, so CRLF framing
  works). Usage carried by a suppressed frame — a duplicate terminal, a foreign
  frame, a stream that never reached its terminal — is never billed, and an
  undelivered turn is recorded as `status=error`. A turn that later fails is
  also zeroed in its captured completion.

## 7. ACP members

An ACP offer is a stateful agent turn, not an HTTP endpoint.

- **Eligibility** is decided before dispatch: tools, conversation history,
  system/developer roles, sampling, stop sequences, reasoning controls, token
  caps, structured output and stored-response semantics are refused with the
  field name. Messages is deliberately ineligible on the approved release
  branch (no verified per-turn `max_tokens` enforcement); a mixed wrapper serves
  Messages through an eligible HTTP member instead, with zero agent turns.
- **One turn per attempt.** Runner updates become Core events, so Responses and
  Chat render through the same client adapters and the same commit boundary as
  HTTP members.
- **Prompt dispatch boundary.** Failing to *start* a turn is replay-safe; after
  the runner acknowledges the prompt the attempt is non-replayable.
- **Cancellation** sends `turn/cancel` once, drains to the runner's terminal
  within a bounded grace, then closes and reaps the process group (the runner
  owns the process).
- **Usage provenance** comes from the runner: measured usage is billable,
  diagnostic context-window occupancy is logged and never billed, absent usage
  stays absent.

## 8. Observability

- **Attempt log lines** name the model, provider, slug, ordinal, and — for
  postponed health — that the settlement follows the terminal.
- **Trace records** carry the consumer wire, the upstream request and the
  protocol stream events.
- **Completion accounting** records measured usage only, priced from the pinned
  snapshot, with `status=error` for any turn that did not deliver a terminal.
- **Health transitions** log the scope, credential generation, cooldown and
  reason, including ignored reports from a retired generation.

## 9. Qualification gate

The release gate (`internal/e2e/acpqualification`) proves the routing from
*both* sides without trusting the bridge:

1. **Consumer wire assertions** decode the exact SSE/collected bodies (lifecycle
   order, item/content identity, one terminal, schema-valid usage, native stop
   reasons) and reject any deviation.
2. **Bridge turn correlation** joins the dispatch, runner acknowledgement and
   terminal lines on the caller's request id, checking the pinned runner,
   profile, instance, credential version and applied model option.
3. **Independent upstream capture** is a reverse proxy on the agent's egress. It
   records **every** generation attempt: served, rejected, forward-failed, and
   *unattributable* (no correlation marker or no parseable model), so "no
   evidence for this request" is distinguishable from "nothing reached the
   upstream". Each attempt is written in TWO lines sharing one unique
   `attempt_id`: a `phase:"start"` line **before the request is forwarded** and
   exactly one `phase:"outcome"` line when the answer is known. A start line with
   no outcome is an **unresolved** attempt (still in flight, or killed): it is
   never a generation, and it can never be excluded from a case that claims zero
   egress. `served` is true only for a 2xx that produced an ANSWER, decided from
   the body rather than the status: the stream must have carried real content
   (text, reasoning, a tool call or its arguments) **and** the wire's own success
   terminal (Responses `completed`/`incomplete`, Anthropic `message_stop`, Chat
   `finish_reason`/`[DONE]`). An empty body, an SSE stream with no data, a stream
   carrying only lifecycle bookkeeping (`message_start`, an `in_progress`
   snapshot), a stream that ended without its terminal, an SSE error envelope, a
   `response.failed` event and a JSON error object are all recorded as
   `served:false` with the reason (the bytes are still forwarded unchanged). A
   collected body larger than the bounded inspection window cannot be classified
   at all, so it fails CLOSED (`served:false`) instead of being certified — the
   old check parsed a truncated prefix, which "failed to parse" and was therefore
   read as "no error envelope". The producer FAILS CLOSED (503, nothing
   forwarded) when it cannot write the start line; a request body above the
   inspection bound is forwarded WHOLE and recorded unattributed with its reason
   in the `attribution` field, deliberately SEPARATE from `error` (the outcome's
   field) so a served outcome can never carry a start-line note that contradicts
   it. Unattributed lines are never evidence for a request, and the gate rejects a
   capture that contains attempts for a request this run never made — evidence
   must be run-scoped.
4. **Fixture validation** before any evidence is trusted: exact JSON types
   (`store` boolean and explicitly `false` for a served Responses fixture,
   integer `max_tokens` equal to the documented fixture cap, boolean `stream`),
   the model the case claims, the streaming mode it claims, and a native
   rejection status. The cap-proof branch asserts the NATIVE terminal (the same
   wire assertions a served Messages request must pass) with `stop_reason:
   max_tokens` and output tokens within the caller's cap — a body that merely
   contains the text `max_tokens` proves nothing.
5. **The served answer is bounded and MEASURED.** Because the pinned profile has
   no verified per-turn output ceiling (the reason Messages is gated), a served
   Responses/Chat fixture must report its output tokens in both modes and stay
   within `qualificationOutputCap` (8). The bound is read from the consumer wire
   (`usage.output_tokens` / `usage.completion_tokens`, or the terminal snapshot /
   usage-only chunk on a stream) and an UNMEASURED answer fails closed: the gate
   will not certify a bounded turn it cannot measure. A request that carries an
   explicit cap (`max_output_tokens` on Responses, `max_completion_tokens` or
   `max_tokens` on Chat) must be refused with the protocol's NATIVE error
   envelope naming that field, with zero turns and zero upstream attempts —
   silently ignoring the field would answer a different request than the caller
   sent. Rejection bodies are decoded as envelopes, never substring-matched.
6. **Exact-zero assertions**: a request that must not dispatch proves both
   halves — no correlated turn *and* no upstream attempt, where an attempt the
   capture could not attribute (no request id at all) also fails the case: it
   cannot be excluded from this request, so a zero-egress claim is unproven. An
   attempt that carries the request's id but no parseable model is *unresolved*
   for that case: it proves the request reached the upstream, so it satisfies no
   served-generation requirement and is rejected rather than counted as absent.
   An attempt with only a `phase:"start"` line is equally excluded from any
   zero-egress claim — its outcome is unknown, so it may be this request's
   egress. The loader joins an attempt's start and outcome lines, rejects a start
   line that claims an outcome, an unknown phase, and a second outcome for one
   attempt, and rejects a line whose `attributed` flag contradicts its own
   identity fields. A served generation also requires the outcome to have
   produced an answer: a 2xx that carried an upstream SSE error is not one.

What it still does not prove is recorded in the gate's `limitations` block: an
MCP round trip is corroborated but not proven by capture lines (only the
fixture nonce in decoded assistant content proves a tool ran), per-request turn
correlation depends on the caller-supplied request id reaching the bridge log,
and the ≤8 output bound is asserted from usage the wire REPORTS — an upstream
that measures nothing leaves the bound unprovable, which the gate reports as a
failure rather than as headroom.

## 10. Alternatives considered

- **Retry after the first byte.** Rejected: a consumer cannot un-see a prefix,
  and two members would write into one protocol stream. The commit boundary is
  the replay window.
- **HTTP 200 + error body instead of a native failure terminal.** Rejected:
  consumers parse the wire, not the status; the protocol-native terminal is the
  only universally understood failure signal.
- **Per-registry health versions.** Rejected: two registries sharing one durable
  store could both write "version 1" and resurrect a cleared cooldown. The
  version counter is process-wide.
- **Warming the pinned transports from the live cache.** Rejected: a pinned
  request would use a rotated credential's client. The cache is tagged with the
  manager (immutable revision identity) it was built from.
- **Settling health at the commit.** Rejected by the audit that produced this
  repair: a commit is a promise, not an outcome. A collected Core body settles
  after its write, not at its commit.
- **Complete JSON is a Response object.** Rejected by the audit on `937235b`:
  validity says the bytes are parseable, never that they are the answer. A 200
  error envelope, a failed status, `[]` and `null` all have to be refused before
  the commit or the fallback window is spent on a body the consumer cannot use.
- **Certifying a large body as an answer.** Rejected: a collected body above the
  bounded inspection window cannot be classified, and the old prefix parse
  reported "not an error" precisely because it could not see the end. The capture
  fails closed instead.
- **A data event is an answer.** Rejected: an SSE body that carried only
  lifecycle bookkeeping (`message_start`, `in_progress`) produced no generation,
  so the capture requires BOTH content and the wire's own success terminal.
- **Promoting an undelimited terminal after a cut body.** Rejected: when the
  upstream body ended in `io.ErrUnexpectedEOF` the missing frame boundary IS the
  truncation, so the tail is dropped and the stream is sealed as a failure.
- **Starting lease renewal at the commit.** Rejected by the same audit: an
  attempt can spend its whole lease TTL before its first byte (stalled headers, a
  buffered body), so renewal starts at admission and is handed to the settlement.
- **Forwarding an upstream error frame as-is.** Rejected: a Responses consumer
  parses a typed event, so a generic `error` event or a malformed
  `response.failed` is replaced by the bridge's own typed failure terminal.

## 11. Known limitations

- The SDK-compatibility validation of the Anthropic stream mirrors
  `anthropic-sdk-go`'s generated decode rules (event union, per-block/delta
  discriminator payloads, required usage integers, state-machine ordering)
  instead of importing the SDK: importing it drags AWS/OpenTelemetry modules
  into a deliberately small module graph. The mirror is pinned by name and
  version in the test and must be re-read when the SDK's wire types change.
- Transport is pinned **per request**; a rotation that lands between resolution
  and dispatch is honored on the next request, not mid-flight.
- ACP Messages remains gated on a verified cap-proof artifact; until then it
  fails closed with a native 400 naming `max_tokens`.
- The deferred settlement relies on the renderer always settling. Every renderer
  path settles explicitly (including rendering errors and disconnects). The lease
  renewal loop stops at `halfOpenLeaseLifetimeCap` and the TTL then bounds a
  renderer that dies without settling, so a leaked settlement cannot block a scope
  forever — but for up to that cap (10m) the scope stays probing.
- A Chat upstream that ends its body without a `finish_reason` is now a FAILED
  turn. An OpenAI-compatible provider that emits neither a finish chunk nor
  `[DONE]` used to be reported as a completed (possibly empty) turn, so a
  deployment relying on that leniency will now see an error envelope instead of a
  silent success.
- A managed raw Responses passthrough now keeps only the usage frozen from its
  delivered terminal, not the forwarded frames. What still holds the whole
  upstream body during an attempt is the TRACE capture (`shouldCapture`), which is
  diagnostic evidence: with tracing disabled a managed stream is not retained.
- The capture's 200-error detection scans SSE `data:` payloads line by line, so
  it recognizes the error envelopes the supported providers send. A NON-SSE 2xx
  body is classified from a bounded prefix (256 KiB): a body that fits is checked
  for an error object, and a LARGER one cannot be classified at all, so it is
  recorded `served:false` with the reason instead of being certified. The same
  bound applies to a large legitimate answer — the qualification fixtures are
  tiny, so failing closed costs nothing there and never turns an unreadable body
  into evidence.
- The ≤8 output bound is asserted from the usage the consumer wire REPORTS. A
  profile that measures nothing leaves the bound unprovable, and the gate fails
  closed ("reported NO measured output tokens") rather than crediting the case.
  It therefore cannot certify a bounded answer for an upstream that omits usage;
  that is a deliberate limit of what the wire can prove, not a passing check.
- A non-streaming Responses body is validated as a Response object (id, object,
  successful status, `output` array, no error). It does not validate nested item
  shapes: a body whose top level is right but whose items are malformed is
  forwarded, and the consumer's own decoder is the only check on them. A body
  whose `output` is JSON `null` (what the Core adapter renders for an EMPTY
  completion, since `Output` is a nil slice) is refused rather than rewritten, so
  a managed collected request with an empty answer falls through to the next
  member instead of delivering a schema-invalid body.
- Re-ordering or re-framing a Responses stream removes `Content-Length`; a
  collected body keeps exact length semantics only because it is written in one
  piece.
- The gate treats an attempt with only a start line as unresolved, so a capture
  read while a genuine generation is still in flight cannot satisfy a served
  requirement (the gate reports the in-flight attempt instead of guessing).
- Two dispatch paths still exist (`handleWithAdapters` for the Responses inbound
  and `executeCoreUpstream` for the Core inbounds). They now share the commit and
  settlement semantics, but the reconciliation in AGENTS.md §6 is still the
  long-term goal.
