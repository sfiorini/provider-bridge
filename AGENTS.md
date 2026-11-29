# AGENTS.md — Provider Bridge

**Read this first.** This file is the project's institutional memory: what
Provider Bridge is, where it came from, everything that was changed and why,
how it works inside, and how to develop against it. Any AI agent (or human)
starting work in this repo should treat this as the authoritative overview
alongside [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md) and the code itself.

---

## 1. What Provider Bridge is

**Provider Bridge is a self-hosted, multi-protocol AI model gateway.** One
process, one config, one token — and every AI consumer talks to
every model provider through it:

- Change a provider (add/remove/rotate keys, swap models, adjust pricing)
  **in one place** and every consumer sees the change.
- Every consumer speaks its **native wire protocol**; the bridge translates
  all of them through one internal representation ("Core") to any upstream
  provider protocol.

Inbound (what consumers speak)          →  Core  →  Upstream (what providers speak)
- OpenAI **Responses API** (`/v1/responses`)            anthropic
- **Anthropic Messages API** (`/v1/messages`)           openai-chat
- OpenAI **Chat Completions** (`/v1/chat/completions`)  google-genai
- Model listing (`/v1/models`, both OpenAI and legacy shapes)

Feature set: model alias/route resolution, server-side **web search
injection** (tavily + firecrawl executed inside the bridge, invisible to the
consumer), visual orchestration for image-capable models, DeepSeek reasoning
replay caching, per-model pricing/usage stats, tracing, an embedded web
console, and a persistent SQLite config graph manageable via a management API.

### Current consumers (reference deployment)

| Consumer | Wire | Notes |
|---|---|---|
| Codex (OpenAI) | Responses | default consumer since the provider-bridge days |
| Claude Code | Anthropic Messages | opus→mistral/zai-glm-5-3, sonnet→deepseek/deepseek-v4-pro, haiku→zen/space-bunny-free |
| LibreChat | Chat Completions | single "Provider Bridge" endpoint, model list fetched live |
| Open WebUI | OpenAI type, api_type `responses` | reads `/v1/models` OpenAI shape |
| Affiora | Chat Completions | joins via the same compose network; default model `mistral/zai-glm-5-3` |

---

## 2. Origin and history

**Provider Bridge started as a fork of an upstream Codex-oriented proxy at upstream commit `c9ae8a8` (October 2026) — see the attribution line at the bottom of README.md for the upstream project.** It is a
Codex-oriented proxy whose inbound surface is the OpenAI Responses API only,
with upstream providers for DeepSeek (Anthropic protocol) and OpenAI-compatible
endpoints. It was deployed to serve Codex with Mistral-hosted models
(including Z.ai GLM via Mistral's API) and worked well, but it spoke exactly
one inbound protocol — so every other consumer (Claude Code, LibreChat,
Open WebUI, anything chat-completions-shaped) needed direct provider
credentials and per-app configuration. That defeated the point of a gateway.

The project has since **veered from "patched proxy" toward a complete,
standalone product**: a universal protocol bridge with its own inbound
protocol adapters, a protocol-agnostic upstream executor, and a consumer
matrix that spans every major coding/chat harness. The upstream
history is preserved in this repo's git log (the fork point is readable, all
divergence happens in commits after `c9ae8a8`); the plan is to keep pulling
useful upstream changes opportunistically while the product identity, inbound
surface, and architecture roadmap are our own.

### 2.1 The upstream patch era (upstream + 5 local commits)

The upstream is DeepSeek/Anthropic-centric; these patches fixed
openai-chat + Codex interop and were carried as a patch series before the
fork merged them into `main`:

1. **Gate empty reasoning_content replay on provider** — providerbridge emitted
   `reasoning_content: ""` on replayed assistant tool-call messages for ALL
   chat providers (a DeepSeek-only requirement). Mistral rejects the field
   entirely (HTTP 422): every multi-turn Codex session with tool history
   failed. Now only emitted for providers that need it.
2. **Strip client-native web_search tools** — Codex sends a native
   `web_search` function tool (no parameters); Mistral reserves that tool
   name and 422s. Stripped in the Core→Chat conversion.
3. **Respect web_search support config for openai-chat** — for openai-chat
   providers the configured `web_search.support` was ignored at provider
   level and model level always resolved to disabled, so injected search
   could never be enabled.
4. **Execute injected search on the visual-orchestrator path** — the visual
   orchestrator bypassed the injected-search loops, so the model's
   `tavily_search`/`firecrawl_fetch` calls were forwarded to Codex, which
   cannot execute them. Adds a Core-level search loop for the visual path.
5. **OpenAI-compatible `data[]` in `/v1/models`** — the endpoint only
   returned the proprietary `{"models":[...]}` shape. OpenAI-shaped consumers
   (Open WebUI et al.) read `data[].id` from `{"object":"list","data":[...]}`
   and saw zero models. The response now carries both keys; `id` uses the
   `provider/model` slug (accepted directly by model resolution), and
   `data[]` is **deduplicated against route aliases** (codex short names
   shadow the same upstream models — without dedupe every model appeared
   twice in consumer UIs).

### 2.2 The inbound protocol era (the fork's own product work)

Implemented on top of the patch series, all merged into `main`:

- **Anthropic Messages inbound** (`internal/protocol/anthropic/client_adapter.go`):
  `POST /v1/messages` + `/v1/messages/count_tokens`. Claude Code-grade: full
  streaming SSE (message_start → content_block_start/delta/stop with
  text_delta/thinking_delta/input_json_delta/signature_delta → message_delta
  → message_stop, ping), thinking blocks with signatures, tool_use
  round-trips, polymorphic wire normalization (system and content as string
  or block array), Anthropic-shaped errors, `thinking:{"type":"adaptive"}`
  mapped to provider default.
- **OpenAI Chat Completions inbound** (`internal/protocol/chat/client_adapter.go`):
  `POST /v1/chat/completions`. Streaming chunks with delta
  content/reasoning_content/tool_calls, finish_reason mapping, `include_usage`,
  legacy `max_tokens` normalized to `max_completion_tokens`, tool arguments
  as JSON strings.
- **Shared Core-level upstream executor** (`internal/service/server/core_upstream.go`):
  both new inbounds convert to Core early, then one executor handles model
  resolution, web-search injection, visual orchestration, DeepSeek reasoning
  replay, session keying (including Claude Code's `X-Claude-Code-Session-Id`
  header), tracing and usage stats. The original Responses dispatch
  (`handleWithAdapters`/`handleAdapterStream`) is deliberately untouched —
  zero regression risk to the proven Codex path.
- **Upstream bug fixes** (found by end-to-end testing; these affected the
  existing Codex path too): the visual-path stream synthesizers dropped
  `tool_use` blocks entirely — tool calls silently vanished from synthesized
  streams on that path for every protocol.

### 2.3 Wire-level lessons (all cost real debugging time — do not regress)

These are the invariant rules the inbound adapters must respect:

1. **Tool results are Core role `"tool"`** — not `user`+tool_result. Anthropic
   carries tool results in user messages; Chat carries them as `role:"tool"`
   with `tool_call_id`; both upstream adapters expect the canonical Core role
   `tool` (the anthropic upstream adapter maps it back to user+tool_result;
   the chat adapter flattens `user`+tool_result into plain text, which
   upstreams reject with "Not the same number of function calls and
   responses").
2. **Chat Completions tool `arguments` are JSON STRINGS on the wire**
   (`"arguments":"{\"a\":1}"`), not raw objects. Upstream providers happen to
   accept objects, but clients parse strings.
3. **An empty `json.RawMessage` is invalid JSON.** Marshaling a chunk that
   contains one fails, and a "skip on marshal error" SSE writer silently
   drops the chunk — use `json.RawMessage(`""`)` for empty arguments.
4. **The visual-path synthesizer emits `CoreToolCallArgsDone`** (complete
   arguments in one event), not just incremental `CoreToolCallArgsDelta` —
   stream loops must handle both.
5. **Two synthesizers exist** (`coreResponseToStreamEvents` and
   `coreResponseToCoreStream`) — a fix to tool streaming must cover both.
6. **The Anthropic wire requires usage objects** — `message_start.message.usage`
   needs `input_tokens` AND `output_tokens`, `message_delta.usage` needs
   `output_tokens`; a strict SDK cannot parse `null` or an omitted field. A turn
   no verified source measured therefore renders the required integers as `0` and
   is reported as an ESTIMATE, while accounting reads the Core usage provenance
   (`Reported`/`Source`) — never the rendered wire object — to distinguish an
   absent report from a measured zero (`Usage.Estimated` is not billable). The
   upstream adapter carries the upstream's own `message_start` input count onto
   `core.created` so the consumer sees the prompt count when the upstream knew it.
   The `message_delta` usage MERGES that measured input with the delta's output
   counts (an upstream delta reports output only), and an upstream
   `"usage": null` is ABSENCE, not a measured zero (`encoding/json` routes `null`
   through `Usage.UnmarshalJSON`).
7. **SSE is one parser, and only a blank line dispatches a frame** — `data:` does
   NOT require a space after the colon, and one event may spread its JSON over
   several `data:` lines. Frame splitting, terminal classification, usage probes
   and the public-model rewrite must all go through `nextSSEFrame`/`ssePayload`;
   a hand-rolled line scan silently stops matching (and leaks the offer model).
   A frame that arrives without its trailing blank line is invisible to a client,
   so the staged writer appends the missing terminator before forwarding it. A
   committed stream carries exactly ONE terminal, settles on the FIRST terminal
   it actually FORWARDED, and `[DONE]` is a Chat marker — never a Responses
   success.

---

## 3. Architecture

### 3.1 The Core format (`internal/format`)

The protocol-agnostic intermediate representation. Key types:

- `CoreContentBlock` — one flattened struct, `Type` discriminator:
  `"text"`, `"image"` (ImageData+MediaType), `"tool_use"`
  (ToolUseID/ToolName/ToolInput), `"tool_result"` (ToolUseID +
  ToolResultContent), `"reasoning"` (ReasoningText+ReasoningSignature).
- `CoreMessage` — Role + Content blocks. System lives on the request
  (`CoreRequest.System`), not in messages.
- `CoreRequest` / `CoreResponse` — the full request/response; `CoreRequest`
  carries Tools, ToolChoice (Mode+Name+Raw for lossless round-trip),
  Thinking, Output (effort), sampling params, and `Extensions`
  (per-protocol passthrough, e.g. `Extensions["openai"]["reasoning"]["effort"]`
  for the openai-chat upstream).
- `CoreStreamEvent` — the stream event union with `CoreStreamEventType`
  lifecycle (created/in_progress/completed/incomplete/failed),
  content-block lifecycle (started/delta/done), text deltas, tool args
  deltas, item add/done, ping. Reasoning deltas are `CoreTextDelta` events
  whose `ContentBlock.Type == "reasoning"`.

### 3.2 Adapters and the registry (`internal/format/adapter.go`, `internal/service/app/app.go`)

Everything converts through Core via four interfaces:

- `ClientAdapter` (inbound): `ToCoreRequest` / `FromCoreResponse`
- `ClientStreamAdapter` (inbound streaming): `FromCoreStream` → a
  protocol-specific stream result (channel + buffer for trace)
- `ProviderAdapter` (upstream): `FromCoreRequest` / `ToCoreResponse`
- `ProviderStreamAdapter` (upstream streaming): `ToCoreStream` →
  `StreamResult{Events <-chan CoreStreamEvent, StreamBuffer}`

All registered in a `format.Registry` and wired in
`internal/service/app/app.go` (~line 250): inbound `openai-response`
(OpenAIAdapter), `anthropic-messages` (AnthropicClientAdapter),
`chat-completions` (ChatClientAdapter); upstream `anthropic`, `openai-chat`,
`google-genai`. Upstream adapters return **Core** — the server-side
per-protocol switch exists only to type-assert the produced wire request and
pick the right HTTP client for the provider.

### 3.3 Request paths (`internal/service/server/`)

- `dispatch.go` `handleResponses` — routes `/v1/responses`: OpenAI-response
  upstream → raw passthrough proxy; everything else → `handleWithAdapters`.
- `adapter_dispatch.go` `handleWithAdapters`/`handleAdapterStream` — the
  original Responses-inbound dispatch (Core in, OpenAI wire out). Kept
  untouched by policy.
- `core_upstream.go` `executeCoreUpstream` — the shared upstream half for
  the new inbounds: Core in → CoreResponse / Core event stream out.
  Supports anthropic + openai-chat upstreams; google-genai returns a clear
  error (no provider configured uses it today — add a case when needed).
- **Visual gating deviation (issue #4, 2026-10 remediation):** chat and anthropic visual
  gating in `handleWithAdapters`/`handleAdapterStream`/`core_upstream.go` was deliberately
  aligned to the proven anthropic pattern: per request, `needsAssist := coreRequestHasImage(coreReq) && !s.candidateSupportsImage(candidate)`; the visual orchestrator is attempted first; the wire-level image strip applies only on the fall-through (wrapWithVisual returned nil), with an explicit warning log. `wrapWithVisual`, `ConfigForModelFromResolvedConfig`, `StripImagesFromAnthropic/Chat`, and `core_orchestrator.go` remain untouched.
- `inbound_handlers.go` — HTTP handlers: `handleAnthropicMessages`,
  `handleAnthropicCountTokens`, `handleChatCompletions` + SSE writers +
  Core-usage-based stats/logging (`recordInboundCompletion`).

### 3.4 Cross-cutting machinery (reused, not reimplemented)

- **Web search injection**: `injectCoreWebSearch` replaces `web_search`
  tools in `CoreRequest.Tools` with `tavily_search`/`firecrawl_fetch`
  (`internal/extension/websearchinjected`); execution loops:
  `executeChatSearchLoop`/`chatSearchBufferedStream` (wire-level, openai-chat)
  and `executeCoreSearchLoop` (Core-level, visual path) in
  `websearch_inject.go`. Resolution is **startup-only** — any web_search
  config change requires a container restart.
- **Visual orchestration** (`internal/extension/visual`): per-model config
  routes image inputs through a non-streaming Core loop with synthesized
  streams. `wrapWithVisual` returns nil unless the model has visual config.
- **DeepSeek reasoning replay**: reasoning is cached per session
  (`cacheReasoningForChat`) and prepended to follow-up requests
  (`prependCachedReasoningForChat`/`prependCachedThinking`). DeepSeek-only:
  other providers reject `reasoning_content` on input messages (Mistral 422
  `extra_forbidden`).
- **Config graph**: SQLite (`data/provider-bridge.db`, `config_store_*` tables) is
  the live source of truth, managed via `/api/v1/config/graph`
  (`internal/service/configgraph`); `config.yml` is the seed and mirror
  (and the input for codex catalog generation). Secrets are masked (`******`)
  in graph GETs — read real keys from `config.yml`.
- **Model resolution** (`internal/service/provider/manager.go`
  `ResolveModel`): route alias → `provider/model` or `model(provider)` ref →
  dynamic catalog. The `provider/model` slug ids exposed by `/v1/models`
  resolve natively.
- **Sessions** (`session.go`): keyed by `Session_id`, `X-Codex-Window-Id`,
  or `X-Claude-Code-Session-Id` headers; ephemeral otherwise.

### 3.5 House conventions

- Go 1.25+ module `providerbridge` (binary name still `providerbridge` — cosmetic).
- Package docs on every file; **error and log messages are English**
  (institutional rule since the 2026-10 remediation — see
  docs/DEVELOPMENT-CONVENTIONS.md).
- `internal/protocol/*` must not import `internal/service` or
  `internal/extension` (no reverse dependencies).
- Test tiers: unit tests per package (`go test ./...`), `internal/e2e/`
  (build tag `e2e`, mock-upstream round trips), `internal/service/e2e/`
  (full HTTP). New adapters should get both conversion unit tests (see
  `client_adapter_test.go` files for the pattern: canned Core events →
  assert emitted wire chunks) and live end-to-end verification.
- Do not trust a change without a **live streaming request in the consumer's
  exact wire shape** (see the verification matrix below).

### 3.6 Ordered routing invariants (do not regress)

`docs/ACP-AND-MODEL-ROUTING-DESIGN.md` is the approved design; these are the
implementation-level rules every change to `internal/service/server/ordered_*`
must keep (each has a regression in `ordered_integration_repair_test.go`,
`ordered_transport_pin_test.go` or `pinnedkey_test.go`):

1. **One published revision per request.** A managed attempt pins the runtime
   snapshot (manager + config) on its context; endpoint, credential, key pool,
   feature policy and pricing all read that pin. The lazily-built chat/google
   client caches are **tagged with the manager they were built from** and only
   served to reads of that same manager — a warm live cache entry is invisible
   to a request pinned to an older revision. Build from the pin instead.
2. **The health scope names the key that actually signed.** Planning pins the
   API-key rotation index, derives the credential generation from THAT key and
   binds the index to the attempt context; `runWithRotation`, the chat/google
   client helpers and the raw Responses key loop all honor the pin. Never
   re-derive a generation from the live active index.
3. **Exactly one terminal per committed stream.** `stagedAttemptWriter` gates
   every frame after the commit too: one success terminal (and nothing after it)
   or one failure terminal. `completed` followed by `failed`, duplicate failures
   and a duplicate failure after a forwarded one are all bugs. A committed
   failure is a FAILED request: one error completion, no `reportSuccess`, and the
   implicated offer/runner scope cools (never for a downstream disconnect).
4. **Durable health writes are ordered by version.** Every scope mutation bumps
   a per-scope version and writes are serialized per scope; a write whose version
   is superseded is dropped. Without this a late async upsert resurrects state a
   success already cleared (and a late delete removes a newer report).
5. **Scope classes decide the aggregate error.** An exclusively quota-cooled
   wrapper is **429** with the earliest `Retry-After` — a durable quota block is
   also flagged quarantined, so classify by `scopeKind`, not by the flag. Runner
   outages cool the unqualified `runner:<id>` scope (every profile it hosts);
   other exhaustion is 503.
6. **Usage provenance is a whitelist.** Only `upstream` and `agent-prompt` are
   billable; an absent or unrecognized source is never a bill. Absent usage is
   never rendered or recorded as a measured zero (the Anthropic wire renders
   `usage: null`, a real zero stays an object).
7. **The probe lease is renewed from ADMISSION.** The half-open lease an attempt
   takes at admission is kept alive by a `probeKeeper` started right there — not
   at the commit — and handed to the deferred settlement when a stream commits.
   An attempt can spend its whole TTL before its first byte (stalled upstream
   headers, a buffered/collected body), so renewal that starts at the commit
   leaves that window open. Renewal is owner+generation fenced, bounded by
   `halfOpenLeaseLifetimeCap`, and stopped BEFORE the lease is released.
8. **The terminal verdict is frozen at the first DELIVERED terminal.** After the
   one terminal reached the consumer, `stagedAttemptWriter` drops every later
   frame before touching state: wire, health and BILLING all come from that
   terminal, and its usage is frozen then (bounded integers, never the body).
   Sealing a stream after a delivered success used to turn a finished turn into
   an unbilled error. A stream with no delivered terminal is an error completion.
9. **Failure terminals are normalized, never foreign.** A generic SSE `error`
   event, or a `response.failed` that is not a decodable typed terminal (no
   Response object, wrong status, no error object, another response's id), is
   replaced by the bridge's typed `response.failed` with the opened identity and
   the stream's sequence; a decodable native failure for this stream is
   forwarded verbatim, exactly once.
10. **Upstream stream endings are explicit.** The Chat reader publishes
   `done`/`eof`/`error` on one non-serialized end-marker chunk; the provider
   adapter fails on `error` even after a `finish_reason`, and the Chat client
   adapter stops at the first terminal it renders (no finish chunk after an
   error envelope, no error envelope after a finish chunk).
11. **Independent evidence proves attempts, not hope.** `upstreamcapture` writes
   a `start` line BEFORE forwarding (and FAILS CLOSED if it cannot: a generation
   it cannot record is back-pressured with a 503 instead of forwarded) and
   exactly one `outcome` line per `attempt_id`; the gate never counts a
   start-only (in-flight) attempt as a generation, counts an attempt-only-if-settled
   zero-egress claim as unproven, and treats a 2xx that produced no answer as not
   served. "No answer" is decided from the BODY, not the status: an empty body, an
   SSE body with no data, an SSE body whose events are only lifecycle bookkeeping
   (`message_start`, an `in_progress` snapshot), an SSE body that ends without its
   wire's success terminal (Responses `completed`/`incomplete`, Anthropic
   `message_stop`, Chat `finish_reason`/`[DONE]`), an upstream SSE error envelope,
   a `response.failed` event, or a JSON error object. A collected body above the
   bounded inspection window CANNOT be classified, so it fails closed instead of
   being certified. A request body above the inspection bound is forwarded WHOLE
   (never truncated to it) and recorded unattributed with the reason in the
   `attribution` field — never in `error`, which is the outcome's field: a served
   outcome carrying a start-line note would contradict its own evidence.
12. **A collected body is validated before it commits.** A non-streaming
   Responses body commits only when the whole JSON body arrived, parses, AND is
   a native Response object: a Response `id`, `object: "response"`, a
   SUCCESSFUL terminal `status` (`completed`/`incomplete`), an `output` array and
   no `error`. A truncated body, an empty 2xx, a body whose read failed
   (`io.Copy` error passed to the stage), an error envelope, `"status":"failed"`,
   a bare `[]` or `null` are transient attempt failures, so the next member may
   still serve. A stream that already DELIVERED its validated terminal stays a
   success even if the body breaks immediately afterwards.
13. **Health and accounting settle AFTER a collected body reaches the consumer.**
   A committed collected body is not an outcome: the Core (Messages/Chat) and
   ACP Responses handlers mark health deferred, encode the payload, write it,
   and only then settle. A write that fails is a DOWNSTREAM DISCONNECT — the
   probe is abandoned, nothing is cooled and nothing is billed; the payload is
   marshaled before the status is written so a rendering failure never leaves a
   200 with no body.
14. **A synchronous verdict lands while the attempt still owns its probe.** The
   half-open lease taken at admission is released AFTER the success/failure report
   (not before): releasing first let a competing request take the probe in the
   window, so the attempt's own report was ignored as a non-owner's and a
   successful probe never cleared the scope.
15. **A managed stream is bounded.** A managed raw passthrough never captures the
   body for usage (the delivered terminal's frozen usage is the bill; only tracing
   copies the wire), bytes arriving after the frozen verdict are discarded without
   being buffered, and the post-commit frame bound (`postCommitFrameLimit`) is
   enforced on EVERY frame — one that is already complete inside a single write as
   well as one still being reassembled — so the verdict never depends on where the
   upstream's write boundaries fall. An oversized frame is never forwarded; the
   stream is sealed as a failure. `replayCoreEvents`/`teeCoreUsage` honour `ctx`
   on every send and stop at the terminal, draining the source so no producer or
   relay leaks.
16. **A stream error envelope is decodable whatever its `code` type is.** A Chat
   SSE `{"error":{…}}` with a numeric (or null) `code` is normalized, never
   dropped as an unparseable keep-alive line: a dropped envelope used to turn an
   upstream rejection into a completed turn.
17. **An unterminated tail is a terminal only when the body ENDED.** A terminal
   that never reached its frame boundary is dispatched (with the missing blank
   line) on a clean EOF — an SSE client only acts on a terminated event. When the
   upstream body was CUT (`upstreamBodyErr`, e.g. `io.ErrUnexpectedEOF`), the
   missing boundary is the truncation itself: the tail is never promoted into a
   success, and a committed stream is sealed so `Finish` emits one native failure
   terminal.

The ACP qualification gate (`internal/e2e/acpqualification`, `-tags=e2e`) is
opt-in and fails closed. Its independent upstream evidence is produced by the
shipped `upstreamcapture` proxy, correlated end to end by a `qual-<16 hex>` marker
the gate embeds in the prompt — never by the bridge log. One gate request may
generate several times (a tool round trip); the MCP fixture requires at least
two. A served Responses/Chat answer must also report MEASURED output tokens
within `qualificationOutputCap` (8): the profile has no verified per-turn ceiling,
so the gate proves the delivered answer was short rather than trusting it, and an
unmeasured answer fails closed. A request that carries an explicit cap the
profile cannot enforce (`max_output_tokens`, `max_completion_tokens`,
`max_tokens`) must be refused with the native error envelope naming that field,
with zero turns and zero upstream attempts.

---

## 4. Deployment (Docker)

A deployment runs one container from `docker-compose.example.yml` (service
`providerbridge`, image `providerbridge:local` or a published release
image), published on port `38440`, with `config.yml` as the seed/mirror
and `data/` holding the SQLite config graph. See
[docs/DEPLOYMENT.md](docs/DEPLOYMENT.md) for the full modes and gotchas.

Gotchas that bite (each caused a real incident):
- The container is **distroless nonroot**: `data/` must be owned
  `65532:65532`, `config.yml` must be `644` — otherwise startup fails with
  misleading config-error messages ("permission denied" buried in Chinese
  diagnostics).
- Passing `-config /config/config.yml` is required (the compose command does
  it; a bare `docker run` without it silently creates a default config at
  `$HOME/provider-bridge/config.yml`).
- Copying `provider-bridge.db` without its `-wal`/`-shm` siblings loses recent
  transactions when the source is running; stop the source container first
  (a clean close checkpoints the WAL — then only the main db is needed).

Consumers connect with the target that matches their network position — see
the connection-target table in [docs/CONSUMERS.md](docs/CONSUMERS.md).

### 4.1 End-to-end verification matrix (run after any meaningful change)

Against the live bridge (token = `server.auth_token` in `config.yml`):

1. **Codex shape**: `POST /v1/responses`, streaming, a function tool +
   reasoning → expect tool round-trip + `response.completed`.
2. **Claude Code shape**: `POST /v1/messages` streaming AND non-stream, with
   thinking and with tools → expect proper SSE sequence / content blocks;
   then `claude -p "Reply with exactly: OK" --model sonnet` (and haiku).
3. **LibreChat / Affiora shape** — `POST /v1/chat/completions` non-stream +
   streaming with tools (arguments must be JSON strings) → verify from
   inside a consumer container, using the connection target that matches its
   network position (see [docs/CONSUMERS.md](docs/CONSUMERS.md)).
4. **Models**: `GET /v1/models` → OpenAI `object`/`data[]` with slug ids,
   deduplicated against route aliases.
5. **Web search**: a `web_search` tool request through `/v1/messages` or
   `/chat/completions` → the injected tavily search executes server-side
   (answer contains fresh facts, no `tool_use` blocks leak to the client).

---

## 5. Development workflow

Clone the repository and branch from `main` (see
[CONTRIBUTING.md](CONTRIBUTING.md)). If your workstation has no local Go,
build and test inside the reference container:

    docker run --rm -v "$PWD":/app -w /app golang:1.27-bookworm go test ./...

GitHub CI runs the same suites (`.github/workflows/ci.yml`) plus the
cross-platform builds on every push. **Commit before deploying** so the
repository and the deployment stay in sync. Deployments follow
[docs/DEPLOYMENT.md](docs/DEPLOYMENT.md); the update procedure is pull →
`docker compose build` → `up -d` → health check.

## 6. Where this is going

Provider Bridge is its own product now. Direction:

- More inbound protocols where consumers need them (e.g. Gemini-native,
  OpenAI Realtime) — the ClientAdapter seam makes each a contained addition.
- Google-genai upstream support through the new executor (case exists in the
  original dispatch; port it when a Gemini provider is actually configured).
- Reconcile the two dispatch paths (fold `handleWithAdapters` into
  `executeCoreUpstream`) once the inbound surface is proven stable over
  time — until then, the Codex path stays untouched by policy.
- Polish for a potential public release: docs, example configs, and upstream
  contribution of the generic fixes (tool_use in synthesized streams).
- The routing/settlement design is recorded in
  [docs/ACP-AND-MODEL-ROUTING-DESIGN.md](docs/ACP-AND-MODEL-ROUTING-DESIGN.md).
- The upstream project remains a sibling: pull useful changes,
  push generic fixes back if they'll take them.
