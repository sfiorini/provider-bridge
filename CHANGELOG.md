# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.3.2] - 2026-11-30

### Fixed

- Allow ACP Chat requests when a DeepSeek HTTP plugin adds its internal thinking default; explicit unsupported thinking requests remain rejected.

## [0.3.1] - 2026-11-30

### Fixed

- Enable ACP model discovery when the credential version is returned as a string.

## [0.3.0] - 2026-11-29

ACP live vendor qualification, runner isolation, and the live consumer matrix
remain unverified. ACP Messages remains gated until token-cap enforcement is
qualified on the shipping runner artifact.

### Added

- Ordered model routing (config graph, storage and resolution): a route may now
  carry an ordered `members` list of concrete `provider`/`model` pairs, which
  resolves to those offers in administrator-saved order. Providers gain an
  opt-in `managed` offer allowlist (`allowed_offers`) and offers gain `enabled`,
  so an offer can be disabled or withheld from direct references without being
  deleted. Disabled or withheld offers are never redirected to a default:
  wrappers skip them in place, and direct references (`provider/model`,
  `model(provider)`, legacy aliases, dynamic catalog lookup, `/v1/models`) reject
  them. Legacy configs are unchanged: absent membership means single-target
  resolution, unmanaged providers keep every listed offer addressable, and
  absent `enabled` means enabled.
- Config-store schema migrations: a startup runner recognizes the original
  unversioned schema as version 1 and upgrades it to version 2 (ordered route
  membership, offer allowlists, route kind, nullable legacy route target, offer
  enablement), refusing a database written by a newer binary. Existing rows keep
  their values — legacy routes become `kind=legacy`, existing providers become
  unmanaged and existing offers stay enabled.
- Config graph edits now commit with a revision compare-and-swap (`SaveConfigIfRevision`)
  and publish the runtime snapshot that was prepared and validated *before* the
  write transaction, under one writer lock. A concurrent edit that lost the race
  reports `revisionConflict` instead of overwriting the winner.
- Config graph mutations mirror the committed revision back to the YAML config
  file (`app.ServerOptions.ConfigPath`, configured by `-config-mirror`, defaulting to `-config`) using an atomic
  temp-write-and-rename. The mirror is only written for committed graph edits
  (never for the initial seed, so seed comments survive), and a mirror failure is
  logged while the database stays authoritative.
- Ordered wrapper execution (HTTP offers) on all three inbounds. A wrapper
  request is planned against one immutable resolution: members are filtered for
  semantic eligibility (inbound wire × upstream protocol × requested features),
  then attempted in administrator order exactly once each. Every attempt gets a
  fresh request copy, its own cancellation scope and the coordinator's
  single-attempt marker, so no member performs a hidden API-key rotation. The
  response commits only immediately before the first semantic content or a
  validated terminal success: lifecycle frames, role/ping chunks and empty deltas
  are staged in bounded attempt-local storage, a truncated stream never looks
  successful, and after the commit a later failure is rendered as
  `response.failed` / an Anthropic `error` event / a Chat error chunk with no
  fallback. Side-effect-capable attempts (server-side web search) close the retry
  window before dispatch. Public model identity is the requested wrapper ID in
  Responses objects and nested stream snapshots, Chat responses and every chunk,
  and `message_start`, while billing and usage keep the actual offer.
- Ordered attempt health: quota rejections (429/402) cool the affected credential
  scope honoring `Retry-After` (delta-seconds or HTTP-date) and otherwise back off
  from 30 seconds to five minutes; replay-safe transport/5xx failures back off from
  two seconds to one minute with jitter; rejected credentials (401/403) and
  missing models (404) quarantine the provider or offer; success clears the scope.
  State is keyed by credential generation, so a rotated key recovers immediately,
  and quota/quarantine rows persist in the config store's operational-state table
  (outside the config graph, so a graph save or revision rollback never resurrects
  a stale block). Cooldown expiry admits exactly one half-open probe across
  concurrent requests. Exhaustion returns a native 400 (nothing can honor the
  request), 429 with the earliest usable `Retry-After`, 503 with a hint only when a
  recovery time is known, or 504 when the request deadline expired.
- 4C seam: an extension (ACP) member executor can be registered to make its
  protocol eligible and receive the same attempt scope, staged writer and Core
  request as the HTTP members. No ACP wire integration or runner is included yet.
- ACP runner packaging (story 3B): `Dockerfile.acp-runner` builds a nonroot,
  digest-pinned image from the qualified OpenCode artifact plus the runner
  binary, with `tini` as PID 1, no HTTP client tooling, a read-only root
  filesystem contract and a `-check` readiness probe. The optional `acp-runner`
  Compose service is gated behind the `acp` profile (a gateway-only deployment
  is unchanged), joins only a private `internal: true` network, publishes no
  port, and takes its configuration, TLS identity and provider credentials as
  read-only secrets plus one durable per-instance credential volume and one
  size-limited ephemeral workspace volume.
- `docs/DEPLOYMENT.md` gains the ACP runner administrator guide: building both
  images, the two certificate identities and a verified OpenSSL recipe, runner
  configuration, readiness, registration/discovery (marked as pending story
  3C), egress, credential isolation, backup/restore, troubleshooting and
  rollback.
- `internal/e2e/acprunnerisolation` gates the packaging: container-free
  Compose/Dockerfile/configuration invariants run on every `go test ./...`, and
  the opt-in `TestRunnerIsolation` starts two runner containers on separate
  private networks to check readiness, unauthorized peers (including the
  sibling instance's certificate), disjoint credential volumes, simultaneous
  turns, denied egress and canary-free logs and metadata.

### Fixed

- A collected (non-streaming) Responses body must BE the native Response object
  before it commits: complete JSON was not enough, so a `200` carrying an
  `{"error":…}` envelope, `"status":"failed"`, a bare `[]` or `null` committed as
  the attempt's answer, the consumer received a "success" it had to reject, and
  the fallback window was spent. The body must carry a Response `id`,
  `"object":"response"`, a successful terminal status (`completed`/`incomplete`),
  an `output` array and no `error`; anything else is a transient attempt failure.
- A collected Core (Messages / Chat) and collected ACP Responses attempt settles
  health and accounting only AFTER its body reached the consumer. Settling at the
  commit cleared a cooldown (and billed a turn) for a body the consumer never
  received; a failed write is now a downstream disconnect — the half-open probe
  is abandoned, nothing is cooled and nothing is billed. The payload is also
  marshaled BEFORE the status is written, so a rendering failure can no longer
  leave the consumer with a `200` and no body.
- The post-commit frame bound is enforced per FRAME instead of per residue: a
  COMPLETE frame above `postCommitFrameLimit` was forwarded whole (and buffered)
  when the upstream happened to end it inside one write, so the bound depended on
  write boundaries. An oversized frame is now never forwarded, and the stream is
  sealed as a failure either way.
- An undelimited terminal is no longer promoted into a success after the upstream
  body was CUT (`io.ErrUnexpectedEOF` and any other body-read error): the missing
  frame boundary IS the truncation, so the tail is dropped and a committed stream
  is sealed with one native failure terminal. A clean EOF still dispatches the
  tail, terminated, exactly once.
- The independent capture no longer certifies an unanswerable `2xx`: an SSE body
  must carry real content AND the wire's own success terminal (a stream with only
  `message_start`/`in_progress` bookkeeping is not a generation), and a collected
  body above the bounded inspection window fails CLOSED instead of being trusted
  from a truncated prefix that could never see an error object at its end. The
  producer's start-line attribution note moved to its own `attribution` field, so
  a served outcome can no longer carry an `error` that contradicts it.
- The live ACP wire gate enforces the output-token bound and the explicit-cap
  refusals: a served Responses/Chat answer must report MEASURED output tokens
  within 8 (an unmeasured answer fails closed), and a request that carries
  `max_output_tokens`, `max_completion_tokens` or `max_tokens` must be refused
  with the protocol's native error envelope naming that field, with zero turns
  and zero upstream attempts. Rejections are decoded as envelopes, never
  substring-matched.
- A collected (non-streaming) Responses body is validated before it commits: a
  `200` whose body was cut short (`io.Copy`'s error is now handed to the staged
  writer), an empty `2xx` body, and a body that is not complete JSON are
  transient attempt failures, so the fallback window stays open and the next
  member serves instead of the consumer receiving a response it cannot parse. A
  stream whose validated terminal was already DELIVERED remains the success it
  was, however the body ends afterwards.
- A managed stream is bounded in memory. A managed raw passthrough no longer
  copies its whole body for usage (the delivered terminal's frozen usage is the
  bill; only tracing copies the wire), bytes arriving after the frozen verdict
  are discarded instead of buffered, and one post-commit frame that never ends is
  capped (`postCommitFrameLimit`) and seals the stream as a failure. The
  `replayCoreEvents` and `teeCoreUsage` relays honour `ctx` on every send and stop
  at the terminal, draining the source so no producer or relay leaks.
- A Chat Completions SSE error envelope whose `code` is a NUMBER (or `null`) is
  normalized instead of being dropped: `encoding/json` used to reject the whole
  chunk, so a mid-stream upstream rejection was discarded as an unparseable
  keep-alive line and — after a `finish_reason` — was reported and billed as a
  completed turn.
- The synchronous (buffered) health verdict is recorded while the attempt still
  OWNS its half-open probe lease, and the lease is released afterwards. Releasing
  first let a competing request take the probe in the window, so the attempt's own
  report was ignored as a non-owner's and a successful probe never cleared the
  cooling scope.
- `upstreamcapture` FAILS CLOSED when it cannot write the attempt's `start` line
  (503, nothing forwarded) instead of forwarding a generation no evidence
  describes, and a request body above the inspection bound is forwarded WHOLE and
  recorded unattributed instead of being silently truncated to the bound.
- The independent capture no longer counts an answer-less `2xx` as served: an
  empty body, an SSE stream with no answer events, a `response.failed` event and
  a JSON error object all record `served:false` with the reason. The gate refuses
  a capture line that contradicts its own `served` flag, requires the documented
  Messages fixture cap exactly, and asserts the NATIVE truncation terminal (stop
  reason plus output within the caller's cap) instead of matching the text
  `max_tokens` anywhere in the body.
- The half-open probe lease of a streamed attempt is RENEWED while the stream
  stays active (owner and credential generation fenced, every TTL/3, capped at
  10 minutes) instead of silently expiring after its TTL: a stream longer than
  `halfOpenLeaseTTL` used to hand its scope to a competing request mid-flight, so
  the only evidence about the scope came from an attempt that no longer owned
  the probe.
- A Chat Completions upstream body that ends without a `finish_reason` is a
  FAILED turn: the provider adapter used to synthesize a completion at EOF, so a
  truncated generation reached the consumer as a finished answer (with a `[DONE]`
  marker) and was billed. The consumer now receives one SSE error envelope, no
  `[DONE]`, and the offer cools. A rejected `[DONE]` write is classified as a
  downstream disconnect instead of being discarded while the turn was still
  accounted as delivered.
- The staged Responses terminal classifier is protocol-specific: a Chat
  Completions finish/usage chunk and an Anthropic `message_delta`/`message_stop`
  are foreign terminals that can no longer settle a Responses attempt as a
  success. An invalid terminal received after the commit SEALS the stream as a
  failure — a later, valid `response.completed` is neither forwarded nor allowed
  to undo the verdict — and the native failure terminal is now the TYPED
  Responses event: it carries the `sequence_number` that continues the stream and
  a Response object with the opened id and model, `"object":"response"`, an empty
  `output` array and the error object.
- Accounting merges the measured halves of a streamed turn: an Anthropic
  upstream reports its prompt count on `message_start` and its output count on
  `message_delta`, so keeping only the last report billed a measured prompt as
  zero input tokens. An unmeasured placeholder no longer overwrites a
  measurement. A `message_delta` with no usage (or `"usage": null`) keeps its
  stop reason, so a completed turn is no longer classified as truncated.
- A managed raw Responses passthrough bills only a validated terminal the
  consumer actually received, parsed from the frames the terminal gate forwarded
  with the shared SSE reader (CRLF framing included). Usage from a suppressed
  frame — a duplicate terminal, a foreign frame, a stream that never reached its
  terminal — is never billed, such a turn is recorded as an error, and a
  committed failure zeroes the captured usage and cost. The qualification gate
  now counts unattributable attempts against a zero-egress case, rejects a
  request's own attempt that carries no parseable model instead of treating it as
  absent, and checks the capture's `attributed` flag against its identity fields
  (the previous contradiction check compared a value with its own inputs and
  could never fail).
- Managed Chat Completions and Anthropic Messages streams settle health and
  completion accounting at the terminal the consumer actually received instead
  of at the commit: a stream that commits and then dies without its terminal
  cools the offer, is recorded as an error (never a success) and is not billed,
  while a delivered terminal clears the cooldown. The half-open probe lease an
  attempt takes at admission is held until that settlement — or released
  without a verdict on a downstream disconnect — so a second request cannot
  probe a scope whose first probe is still in flight.
- The staged Responses writer settles the FIRST terminal it forwards (not the
  last one it classifies), dispatches a terminal that arrives without its
  trailing blank line (SSE clients cannot see an unterminated frame), requires a
  success terminal to carry the response id the stream opened with, and rejects
  the Chat Completions `[DONE]` marker as a Responses success.
- Public-model rewriting reads SSE with the same parser as the terminal gate:
  `data:` does not require a space after the colon and one event may spread its
  JSON over several data lines, both of which used to leak the upstream offer
  model to a consumer that asked for the public alias.
- Anthropic Messages `message_delta.usage` repeats the measured `message_start`
  input counts (an upstream delta reports output only), and an upstream
  `"usage": null` is treated as absent usage instead of a measured zero.
- The independent upstream capture records unattributable generation attempts
  (`attributed: false`, with the reason) so "no evidence for this request" is
  distinguishable from "nothing reached the upstream"; the qualification gate
  rejects a capture containing attempts for a request the run never made, and
  validates exact fixture types, an explicit `store: false` for served Responses
  cases, an integer Messages cap within the fixture ceiling and native Messages
  stop reasons.

- The half-open probe lease is renewed from ADMISSION, not from the commit: a
  `probeKeeper` starts when the attempt takes the lease and is handed to the
  deferred settlement when a stream commits, so an attempt that spends its TTL
  before its first byte — stalled upstream headers, a buffered (collected)
  generation, a raw Responses body — can no longer lose its scope to a competing
  request. Renewal stays owner+generation fenced, is capped at 10 minutes, and is
  stopped before the lease is released on every non-deferred end (including
  cancellation).
- A Chat Completions upstream body now reports HOW it ended: the stream reader
  publishes `done` (`data: [DONE]`), `eof`, or `error` (with the read failure) on
  one non-serialized end-marker chunk instead of leaving a closed channel to mean
  all three. The provider adapter honors it — a read error fails the turn even
  after a `finish_reason`, `[DONE]` without one is truncated, and a 200 body
  carrying an upstream error object is a failure — and the Chat client adapter
  stops at the first terminal it renders, so no finish chunk can follow an error
  envelope (or the reverse).
- The staged Responses wire freezes its verdict at the first DELIVERED terminal:
  a later frame (foreign terminal, malformed success, duplicate) is dropped before
  any state is touched, so it can no longer flip the billing verdict of a
  delivered success into "no terminal delivered" and lose the bill. A generic SSE
  `error` event, or a `response.failed` that is not a decodable typed terminal, is
  NORMALIZED into the bridge's typed `response.failed` (opened id and model, empty
  `output`, error object, the stream's sequence) instead of being forwarded raw.
- The managed raw Responses billing evidence is bounded: the writer freezes the
  usage the delivered terminal carried instead of retaining the whole streamed
  body, and the completion record is registered BEFORE the upstream body is
  copied — a trailing read error used to skip the registration entirely, so a
  turn that delivered its terminal and then broke was recorded as a generic copy
  failure with nothing billed. Billed stream usage is also frozen at the Core
  terminal, so a late Anthropic delta can no longer rewrite what a delivered turn
  is billed for.
- The independent upstream capture records each attempt in TWO lines sharing one
  unique `attempt_id`: a `start` line written BEFORE the request is forwarded and
  exactly one `outcome` line afterwards. An attempt with no outcome (in flight, or
  killed) is visible instead of absent, a 200 SSE body that carried an upstream
  error is recorded as `served:false` with the reason, and the gate never counts a
  start-only attempt as a generation while treating it as unresolved for a
  zero-egress claim. The gate's loader joins the two lines and rejects a start
  line that claims an outcome, an unknown phase, and a second outcome for one
  attempt.

### Added

- `docs/ACP-AND-MODEL-ROUTING-DESIGN.md` records the ordered-routing, health and
  settlement design as built, including the qualification gate's evidence model
  and its known limitations.

## [0.2.5] - 2026-11-08

### Fixed

- Anthropic inbound: a forced `tool_choice` (e.g. `{"type":"tool","name":…}`)
  no longer reaches OpenAI-chat upstreams verbatim in the Anthropic shape
  (Mistral: 422). The inbound adapter no longer stuffs the Anthropic-shaped
  choice into `CoreToolChoice.Raw` — which OpenAI-protocol upstreams consume
  verbatim — and lets the canonical Mode/Name translation drive the upstream
  re-shaping. The OpenAI-shaped `Raw` passthrough from the Responses and Chat
  Completions inbounds is unchanged.

## [0.2.4] - 2026-11-08

### Fixed

- Server: cached `reasoning_content` replay on replayed assistant tool-call
  messages is now gated to the DeepSeek provider (`prependCachedReasoningForChat`
  takes the provider key and returns early for non-DeepSeek). Other OpenAI-chat
  providers reject the field — Mistral returns 422 `extra_forbidden`, breaking
  every multi-turn tool conversation on `/v1/messages` (Claude Code) and
  `/v1/responses` (Codex). DeepSeek's deliberate replay is preserved.
- Anthropic inbound: the SSE/Message wire shapes now satisfy strict SDK clients
  (Claude Code claude-cli 2.1.319 / @anthropic-ai/sdk 0.128.0): content-block
  close indices are sequenced correctly on the thinking-first path (the
  premature text block closes at its own index), `index` is always present on
  content_block events, text block starts carry `"text":""`, the Message
  object always emits `model`/`content`/`stop_reason`/`stop_sequence`,
  message_delta carries both stop fields, `CoreResponse.Model` is populated
  from the chat upstream, and empty tool-args lifecycle markers are no longer
  emitted as `input_json_delta` events without `partial_json`.

## [0.2.3] - 2026-10-08

### Changed

- Web console: rebuilt the embedded console assets — the `api_key` field
  description now documents multi-key rotation (comma-separated keys, 429/402
  retry with the next key). The console is a committed build artifact that CI
  does not regenerate, so v0.2.2's image still carried the previous text.

## [0.2.2] - 2026-10-08

### Changed

- Documentation: the multi-key `api_key` rotation (comma-separated keys,
  429/402 rotation, persisted active key) is now documented in
  `docs/CONFIGURATION.md`, `docs/COOKBOOK.md` (new recipe 9),
  `docs/API.md`, `docs/GETTING-STARTED.md`, `README.md`, and the web console's
  `api_key` field description.

## [0.2.1] - 2026-10-08

### Fixed

- Multi-turn chat conversations through consumers like LibreChat failed from the second turn on with a Mistral `422` (`reasoning_content` is not permitted on input messages). v0.2.0's issue-#11 fix made the bridge emit `reasoning_content` deltas, consumers replayed them in the next turn, and the chat provider adapter echoed them to every provider unconditionally. The upstream echo is now gated on the provider (DeepSeek only, matching the existing reasoning-replay precedent); consumer-side reasoning display is unchanged. Regression tests cover the exact replayed-conversation shape.

## [0.2.0] - 2026-10-08

### Added

- Multi-key API-key rotation: a provider's `api_key` may now contain multiple keys separated by commas. On HTTP 429 (rate limited) or 402 (quota exhausted) the bridge retries the same request with the next key; the advanced key becomes the active key and is persisted across restarts in a dedicated `key_rotation` SQLite table. Rotation covers the Core upstream executor, the Responses-inbound adapter path, the web-search loops (same-round retry), and the raw OpenAI Responses passthrough (transport errors never rotate; the active-key response is replayed verbatim on full rotation failure). Google-genai rotation is excluded by design. Single-key providers behave exactly as before.
- Rotation machinery and tests: `config.SplitAPIKeys`, typed `chat.ProviderError` (error text unchanged), `provider.ChatCaller` with rotating chat/anthropic clients, per-path rotation tests, persistence/restart + reload-clamp + PATCH-`******`-secret-preservation tests, masking round-trip tests (graph GET, YAML export, LoadAll), e2e rotation tests (chat streaming, anthropic, persists-across-restart), and multi-key documentation in `config.example.yml`.

### Fixed

- GitHub issue #11: the chat upstream stream parser no longer drops Mistral array-form `delta.content` (`zai-glm-5-3` streamed empty). `Delta.UnmarshalJSON` tolerates string/array/null content and extracts thinking text; the non-stream path maps `thinking` parts to Core reasoning blocks. Regression tests at the unmarshaler, SSE-reader, stream-adapter, and e2e (mock upstream) levels.
- Boot-time chat clients are built from the provider's active key, so a comma-separated key list can no longer leak into an `Authorization` header via the visual-orchestration path or the `activeChatClient` fallback.
- Pre-existing e2e failure `TestPluginHooks_MultiplePlugins` (plugin 2 was created disabled, so its mutator never ran).

### Notes

- `TestGoogleGenaiE2E_ToolUseRoundTrip` fails on `main` (pre-existing, unrelated to this release) — tracked as issue #12.

## [0.1.0] - 2026-10-07

### Added

- Multi-protocol inbound gateway: OpenAI Responses, Anthropic Messages, and OpenAI Chat Completions, over a shared protocol-agnostic Core and one upstream executor.
- Server-side web-search injection (Tavily) and image/visual orchestration.
- Release & version tooling: `VERSION`, a `-version` CLI flag, `scripts/release.sh`, and CI-published Docker images on GHCR plus GitHub Releases.
- Public-release-ready documentation (deployment, consumers, API, testing, release).

### Changed

- Rebranded `moonbridge` -> `providerbridge` across the module, binary, runtime defaults, packaging, and docs.
- English-only documentation and Go log/error strings.
