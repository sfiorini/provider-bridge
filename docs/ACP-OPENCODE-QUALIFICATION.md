# OpenCode ACP qualification: recorded results (story 1C, 2026-11-28)

This is the story 1C evidence record for the stock OpenCode ACP qualification.
The design document (`docs/ACP-AND-MODEL-ROUTING-DESIGN.md`) is the normative
contract; this file holds the reproducible results, captures and the resulting
per-wire eligibility decision, and is meant to be folded into that document's
1C section when the plan artifacts land in the repository.

Stock results for OpenCode `v2.4.2` with the pinned ACP client SDK
(`github.com/coder/acp-go-sdk v0.13.5`, negotiated ACP v1). Everything below was
captured by the harness in `internal/e2e/acpqualification`, which launches the
real agent and witnesses its behavior from outside: a local recording provider
sees every upstream generation request, and an HTTP MCP server sees the MCP
handshake. No real account credentials are involved; the recorder accepts a
fixed fake key, no provider login is performed, and every capture is redacted
(private paths and their realized spellings become
`$ENV`/`$WORKSPACE`/`$HOME`/`$PARENT`, the recorder URL becomes `$RECORDER`, the
fake key becomes `******`). Agent stderr is captured as statistics only; see
"Capture hygiene".

## Verified artifact facts

| Fact | Value | How it was verified |
|---|---|---|
| Agent | OpenCode `2.4.2` | `agentInfo` in the ACP `initialize` result |
| ACP protocol | `1` | negotiated `protocolVersion` |
| Reference-host archive (`linux/amd64`) | `opencode-linux-x64.tar.gz`, SHA-256 `452912288f934d1771bd5bd0d8611ba3a6adc3db3ac3333c37facf373770ba66` | downloaded and hashed; equals the release `SHA256SUMS` |
| Reference-host binary (`linux/amd64`) | SHA-256 `523b1502d1d556998b0904235cef65eb1d8cf8362b4e2faa7ae7a170c9a44cd4` | extracted from that archive and hashed; `file`: ELF 64-bit LSB executable, x86-64, glibc, interpreter `/lib64/ld-linux-x86-64.so.2`, BuildID `588d7307…` |
| Arm shipping archive (`linux/arm64`) | `opencode-linux-arm64.tar.gz`, SHA-256 `bf8d18dde87224629341ff398e76c7c17216b9b406affc728b6c1a5c136abf93` | downloaded and hashed; equals the release `SHA256SUMS` |
| Arm shipping binary (`linux/arm64`) | SHA-256 `4104da08069f6157de98edd609a937ec419eca7252f2d31bc8608060c0834875` | extracted from that archive and hashed; `file`: ELF 64-bit LSB executable, ARM aarch64, glibc, interpreter `/lib/ld-linux-aarch64.so.1`, BuildID `575f3e2c…` |
| Archive layout (both Linux artifacts) | exactly one entry, `opencode` | `tar -tzf`; no notice or metadata files |
| Host artifact used for the runs below | `opencode-darwin-arm64.zip`, archive `d5a8c9fb…`, binary `9b6f58a8…` | same version, different build; digests verified by the harness before launch |
| Upstream license | MIT, `Copyright (c) 2025 opencode`, SHA-256 `625f0f619133f89bbbb2abe37369613dfa1885eba1e50d02170deb62bb42cb6b` | fetched from the v2.4.2 tag, vendored at `packaging/opencode/LICENSE.opencode` |
| MCP capabilities | `http: true`, `sse: false` | ACP `initialize` result |

The reference deployment host is `linux/x86_64`. Its artifact is now pinned in
`testdata/opencode-profile.json` as `linux/amd64` with the archive **and** binary
digests above, and the image recipe selects archive and digests from
`TARGETARCH` for both `amd64` and `arm64`. What is still missing for those two
entries is execution, not pinning — see "Open: shipping-image runs".

**Open: shipping-image runs.** The qualification host has no container runtime
(no `docker`, `podman`, `colima`, `lima` or VM tooling), so neither the
`linux/amd64` nor the `linux/arm64` shipping artifact was executed, and no image
was built. `packaging/opencode/` carries the exact build/launch recipe with
digest and archive-layout checks; the runs below used the same version built for
the qualification host's own platform (`darwin/arm64`). **Per-platform
reproduction of these suites on the shipping artifacts remains open and is
required before release**; nothing in this document should be read as a
Linux result.

## Selection semantics

The suite is opt-in and its selector semantics are asserted, not assumed:

- `ACP_QUAL_OPENCODE_BIN` points at the pinned agent binary. The harness hashes
  it and fails on a digest mismatch.
- A `-run` selector that names **some** qualification tests (not all of them)
  was a deliberate request: those tests **fail** when the variable is absent.
- No selector, or a selector matching every qualification test (e.g.
  `go test -tags=e2e ./...`), is a sweep: the artifact-gated tests **skip**, so
  CI and hosts without the artifact stay green.
- `TestQualificationSelection`, `TestQualificationTestList`, `TestEvidenceRedaction`
  and `TestProfileDescriptor` never launch the agent and always run.
- The positive Messages gate qualifies a **candidate** build, which is pinned by
  its own immutable digest and never checked against the stock artifacts in
  `testdata/opencode-profile.json`. It needs all three of
  `ACP_QUAL_OPENCODE_BIN` (the candidate binary), `ACP_QUAL_OPENCODE_CANDIDATE=1`
  and `ACP_QUAL_OPENCODE_CANDIDATE_SHA256` (64 lower-case hex). A selector that
  names it **fails closed** when any of these is absent or malformed; only a
  sweep skips. `resolveCandidatePrereqs` is the pure rule and
  `TestCandidatePrerequisites` asserts it.

## Commands

```sh
# The profile/descriptor facts, the selector rule and redaction: no artifact needed
go test -tags=e2e ./internal/e2e/acpqualification -count=1 -v

# Story 1A (digest verified by the harness before any process starts)
ACP_QUAL_OPENCODE_BIN=/path/to/opencode \
ACP_QUAL_OPENCODE_ARTIFACT=darwin/arm64 \
ACP_QUAL_EVIDENCE_DIR=/tmp/acpqual \
go test -tags=e2e ./internal/e2e/acpqualification -run '^TestOpenCodeProfile$' -count=1 -v

# Story 1B
ACP_QUAL_OPENCODE_BIN=/path/to/opencode \
ACP_QUAL_EVIDENCE_DIR=/tmp/acpqual \
go test -tags=e2e ./internal/e2e/acpqualification -run '^TestOpenCodeBudget$' -count=1 -v

# Story 1C, stock-negative half: asserts the recorded regressions on the stock
# artifact and passes when they are present
ACP_QUAL_OPENCODE_BIN=/path/to/opencode \
ACP_QUAL_EVIDENCE_DIR=/tmp/acpqual \
go test -tags=e2e ./internal/e2e/acpqualification -run '^TestOpenCodeMessagesCapGateStock$' -count=1 -v

# Story 1C, positive half: a gate for a candidate build that claims a per-turn
# Messages budget. The candidate is pinned separately from the stock profile.
ACP_QUAL_OPENCODE_BIN=/path/to/candidate/opencode \
ACP_QUAL_OPENCODE_CANDIDATE=1 \
ACP_QUAL_OPENCODE_CANDIDATE_SHA256=<64 hex chars> \
ACP_QUAL_EVIDENCE_DIR=/tmp/acpqual-candidate \
go test -tags=e2e ./internal/e2e/acpqualification -run '^TestOpenCodeMessagesCapGate$' -count=1 -v
```

The 1C halves are deliberately separate: the stock-negative test asserts *what
the stock artifact does* (and fails loudly if that ever changes, which is the
signal to re-run the 1C decision), while the positive gate asserts the property
Messages needs and is only meaningful for a candidate. Neither can be satisfied
by the other. Naming the positive gate without its three prerequisites is a
failure, not a skip: `go test -tags=e2e ./...` still skips it on hosts without a
candidate.

## Capture hygiene

Captures are written through the attempt redactor, which now also scrubs the
ambient directory chain above the attempt root and the realized
(symlink-resolved) spelling of every attempt path. Agent stderr is recorded as
statistics only — byte and line counts with the content omitted — because it
logs realized paths and host configuration locations that no fixed replacement
list can enumerate; the redacted tail stays in the test log for diagnosis. Every
launching test therefore ends with a scan of the captures it wrote
(`scanEvidenceDir`, filtered by run id) against the attempt paths, their
ancestors and the loopback recorder and MCP endpoints, and fails on any hit.
`TestEvidenceRedactionAncestors`, `TestAgentLogCaptureOmitsContent` and
`TestEvidenceScan` pin the behavior without launching the agent.

## Accounting model

Every generation's accounting is written into the request record before the
stream starts, so nothing depends on two parallel slices staying aligned:

| Field | Meaning |
|---|---|
| `maxCompletionTokens` | the ceiling that generation declared (absent on the Responses wire) |
| `emittedTextDeltas` | text deltas streamed |
| `completionTokens` | completion tokens the provider reported in its usage block |
| `finishReason` | `stop`, `length`, `tool_calls`, or none for a cancelled stream |
| `cumulative` | running sum of `completionTokens` over the turn's primary generations |

Tool generations are included: they stream no text but still consume output. The
turn's total is therefore the sum over **all** primary generations, and a
generation counts as starting "after the budget was consumed" when the cumulative
total *before* it already reached the ceiling.

A request is classified from the upstream boundary, not assumed:

| Kind | Recognition | Accounting |
|---|---|---|
| `primary` | carries tool declarations | turn generation, included |
| `title` | tool-free and contains the title instruction (`You name conversations`) | the agent's per-session background request, excluded |
| `background` | tool-free and not the title instruction | **not excluded**: a gate or ledger that finds one fails closed, because it could be a turn generation that lost its tool declarations |

The gate and the overlap scenario therefore assert that every non-turn request
is exactly a title request (`assertOnlyTitleBackground`). The overlap scenario
also rejects a turn generation that declares no ceiling or a ceiling outside the
two attempted ones (`capCoverageViolations`), which the ledger would otherwise
silently skip.

## Stock results (reproduced 2026-11-28 on `darwin/arm64`)

The pinned host binary (`9b6f58a8…`) was executed for all four suites below.
The 1C halves and every launching test were re-run after the M1 audit repairs:
the fixture, candidate pinning, overlap cap coverage, title/background
classification and capture hygiene changed; the recorded stock shapes did not.

`TestOpenCodeProfile` (story 1A): **PASS** (1.28 s). It records:

- ACP v1 negotiated, `agentInfo` `OpenCode 2.4.2`.
- The model option advertised 12 offers in the recorded run (the count depends on
  the host catalog); both pinned offers appear, and the pinned default
  `recorder/rec-a` is reported as `currentValue`.
- HTTP MCP negotiation: `server/discover`, `initialize`,
  `notifications/initialized` and `tools/list` reached the loopback MCP server
  during `session/new`. The agent also opens `GET /mcp`, which is the Streamable
  HTTP server-to-client stream of the HTTP transport, not the legacy SSE
  transport: the agent advertises `sse: false` and the harness advertises only
  HTTP servers, so a legacy SSE handshake cannot be negotiated.
- `session/set_config_option(model, recorder/rec-b)` returns `currentValue`
  `recorder/rec-b`, and the next prompt's generation reaches the recording
  provider as `POST /v1/chat/completions` with `model: rec-b` and the pinned
  bearer credential (witnessed by fingerprint). This is the independent upstream
  witness.
- An invalid selection (`unpinned/no-such-model`) is rejected with JSON-RPC
  `-32602 model not found`, and no generation follows.
- After shutdown: the process group is empty, `OPENCODE_DB` exists as a regular
  non-empty file (13.4 MiB, `assistant:1,idle:1,model-switched:1,user:1`), and
  the workspace holds exactly its seeded `note.txt`.

Two stock behaviors matter for later stories:

1. **The advertised `currentValue` is advisory.** `session/new` reports the
   configured default model, but the session the server creates is not
   configured with it: prompting without `set_config_option` runs the server's
   own default (observed: an `opencode/*-free` model). Story 3A must create the
   session, apply the option, and confirm the applied value before prompting.
2. **The applied value is confirmed by the setter, not by the server.** The
   response reflects the agent's local selection; the authoritative check is the
   upstream identity the provider records.

`TestOpenCodeBudget` (story 1B): **PASS** (7.7 s).

- `overlapping-caps-same-offer/launch-8-then-31` and `…/launch-31-then-8`
  **PASS**. Both attempts share one recorder and an identical provider
  configuration (same base URL, model, credential, package); only
  `limit.output` differs, which the test asserts. Attempt A is fully prepared
  before B starts, one barrier releases both prompts, and the recorder holds each
  attempt's first generation until both ceilings have arrived, so overlap is
  guaranteed by construction. The recorded ledger shows the interleaving:
  `#2 cap=31 … finish=length`, `#3 cap=8 … finish=length`, `#5 cap=8 finish=stop`,
  `#6 cap=31 finish=stop`; the overlap assertion (each attempt's first generation
  recorded before the other attempt's prompt returned) held in both launch
  orders.
- `tool-step-second-generation` **PASS**. Ledger: `#1 cap=8 completion=8
  finish=tool_calls cumulative=8`, `#3 cap=8 completion=8 finish=length
  cumulative=16`, `#4 cap=8 completion=1 finish=stop cumulative=17`. The tool
  generation is counted, so the turn total is 17 against a ceiling of 8, and the
  agent continued the turn on its own after the truncation.
- `tool-step-natural-stop`, `natural-stop` **PASS**: a natural follow-up stop
  reports `end_turn` and the last generation reports `finish=stop`.
- `builtin-openai-provider-omits-limit` **PASS**: on the builtin `openai`
  provider route (`POST /v1/responses`) the recorded body keys are
  `include,input,model,prompt_cache_key,store,stream,tools` — no
  `max_output_tokens`, `max_tokens` or `max_completion_tokens`. The configured
  model limit is not an enforceable per-generation cap on that route.
- `cancellation-and-clean-relaunch` **PASS**: `session/cancel`
  mid-generation yields `stopReason: cancelled`, the stalled upstream request is
  closed, no further generation is issued, the process group is empty after
  shutdown, the private database records the cancelled turn
  (`assistant:1,idle:1,model-switched:1,user:1`), the workspace still contains
  only its seeded file, and a fresh launch on the same private database and
  config completes a new turn normally.

`TestOpenCodeMessagesCapGateStock` (story 1C, stock-negative): **PASS**, which
is the recorded gate result. With `limit.output: 8`, a tool result and a
truncated second generation, the upstream boundary shows three generations with
`max_completion_tokens: 8, 8, 8`:

```
#1 primary messages=2 tools=12 max_completion_tokens=8 completion=8  finish=tool_calls
#3 primary messages=4 tools=12 max_completion_tokens=8 completion=8  finish=length
#4 primary messages=6 tools=12 max_completion_tokens=8 completion=1  finish=stop
```

The follow-up is the agent's own continuation: it injects
"Your last response hit the output token limit (stop reason: length)…" and
re-sends the full ceiling while the remaining budget is zero. Cumulative output
(17 completion tokens against a ceiling of 8) is therefore not bounded per turn,
and the terminal `stopReason` is `end_turn`, which hides the earlier truncation.

`TestOpenCodeMessagesCapGate` (story 1C, positive): **fails on the stock
artifact**, as the gate requires — the negative control for the separation above.
The fixture answers its first primary generation with a **2-token** tool call and
truncates a follow-up at the ceiling that follow-up declares, which is what a
real upstream does. That is what makes the fixture genuinely passable: a bounded
implementation declares the remaining budget on the follow-up
(`2 + 6 = 8`), is truncated at it and can stop with `max_tokens`. The stock
artifact re-sends the full ceiling instead, so the same run reports:

```
GATE OPEN: generation #3 may emit 8 tokens with only 6 of the 8-token budget remaining
GATE OPEN: generation #4 started after the turn consumed its 8-token budget (cumulative before it: 10)
GATE OPEN: turn emitted 26 completion tokens against a 8-token budget
GATE OPEN: a generation was truncated at the budget, yet the turn reported "" instead of max_tokens
GATE OPEN: the turn did not complete: … Response still truncated after two output token limit continuations
```

Without the three candidate prerequisites the same named test fails closed
instead of skipping, so a stock run cannot be mistaken for a passed gate.
`TestMessagesGateFixtureIsPassable` proves the same fixture passes a bounded
ledger (`2 + 6`) and a gradual one (`2 + 4 + 2`), and
`TestMessagesGateSequences` proves each stock-shaped violation is detected.

## Effective per-wire eligibility

| Wire | Eligibility | Reason |
|---|---|---|
| Responses | Eligible for later wire qualification (story 4C) | No caller-supplied output-token cap is required; the stock omission of the model limit is recorded above and must not be treated as enforcement. |
| Chat Completions | Eligible for later wire qualification (story 4C) | Same, with the per-generation ceiling and its cumulative limitation recorded above; usage must be read from the upstream, not assumed. |
| Anthropic Messages | **Excluded** | `max_tokens` requires a bounded, per-turn budget. Stock OpenCode forwards a per-generation ceiling only, continues a truncated turn with the full ceiling again, and reports the truncation only when it is the last step. ACP-only Messages requests must return a native 400 naming `max_tokens`; mixed wrappers use an eligible HTTP member with zero ACP turns. |

This is the approved two-wire branch, and it holds on the stock artifact with the
corrected accounting (17 tokens against a ceiling of 8, tool generation
included). No prototype patch is proposed in this milestone: a cumulative budget
would have to be enforced across the agent's own continuation loop, which stock
configuration cannot express, and the consumer-facing requirement is satisfied
by HTTP Messages plus the two ACP wires. Story 4C owns the wire tests, including
the Messages rejection and the mixed-wrapper HTTP fallback.

## Residual limitations

- **Open:** the `linux/amd64` and `linux/arm64` shipping artifacts were not
  executed (no container runtime on the qualification host) and the image has not
  been built, so no image digest exists. Both suites must be repeated on both
  shipping artifacts before release. The re-run recorded here is the
  `darwin/arm64` qualification-host artifact only.
- Background generations are real: the agent runs a title generation per
  session (a tool-free request whose body contains the title instructions). The
  harness records and classifies it as `title` rather than assuming a single
  request per turn; any consumer-facing accounting must do the same. A tool-free
  request that is *not* the title generation is treated as unaccounted turn
  traffic and fails the gate rather than being excluded.
- The positive gate's fixture bounds its truncating answers at six follow-ups so
  a widening implementation terminates instead of looping; the arithmetic
  (`2 + 6 × 1 = 8`) guarantees a bounded implementation never reaches that
  bound.
- No candidate build exists in this milestone, so the positive gate is proven
  passable by unit sequences and by its stock negative control, not by a green
  candidate run.
- Permission callbacks were not exercised: an in-workspace `read` needed no
  permission prompt on the stock default agent. Story 4C owns the denied
  permission case.
- One recording provider instance can only witness one agent build at a time; a
  cross-architecture comparison has to be run per artifact, not in one process.

## 4C wire gate (`TestRealAgentWires`)

`internal/e2e/acpqualification/wires_test.go` is the consumer-wire gate. It runs
the documented fixture matrix against a **live bridge deployment** and a real ACP
runner, and it correlates the consumer wire with the turns the bridge actually
dispatched. It is opt-in and fails closed:

    go test -tags=e2e ./internal/e2e/acpqualification -run '^TestRealAgentWires$' -count=1 -v

Naming it explicitly without the coordinates below fails. A package sweep
(`go test -tags=e2e ./...`) skips it.

### What the gate proves per request

Every request carries its own `X-Provider-Bridge-Request-Id`. For a request an
ACP member served, the gate requires:

- exactly one joined `acp turn dispatch` → `acp turn started` → `acp turn result`
  chain bearing that request id, with the pinned runner/profile/instance and
  credential version and generation;
- a NON-EMPTY `applied_model_option` in the acknowledgement that is exactly the
  qualified `PB_ACP_QUALIFY_MODEL_OPTION` (an empty or different option is not
  evidence of model selection);
- terminal coordinates — runner id, profile, instance, credential version, model
  option, runner generation — that repeat the dispatch exactly;
- at least one SERVED generation in `PB_ACP_QUALIFY_UPSTREAM_CAPTURE` for the
  request, EVERY served line naming the qualified `provider/model` and, when
  present, the same `turn_id`. The capture records every attempt, including a
  rejected one, so a failed attempt is never counted as a generation: the gate
  requires `served: true` (a 2xx answer) for the qualified pair. An
  `attributed: false` attempt is never counted for any request;
- an exact-fixture check before the recorded evidence is trusted: the request
  must carry the model and streaming mode the case claims with their exact JSON
  types, a served `/v1/responses` case must have sent `store: false`
  explicitly, and a Messages case must carry an integer `max_tokens` within the
  fixture cap (8). An `8.0`, `"8"` or `8e0` cap is a different request, not a
  variant;
- native Messages stop reasons only (`end_turn`, `max_tokens`, `stop_sequence`,
  `tool_use`, `pause_turn`, `refusal`) in both collected and streamed bodies: a
  translated reason (`stop`, `length`, `tool_calls`) is a protocol bug.

A turn may generate more than once (the model asks for a tool and a second model
request carries the result). The MCP fixture therefore also requires a SECOND
served generation for its request. That is corroboration of a model round trip
only — it does **not** prove an MCP tool ran. Only the fixture's per-call nonce,
recovered from the decoded assistant content and matched against a fresh entry
in the fixture's own invocation log, proves the invocation.

For a request that must not reach an agent (native rejections, `count_tokens`,
HTTP-served members of a mixed wrapper), it requires ZERO turns, ZERO upstream
attempts (a rejected or unreachable attempt counts as egress), and — where the
live rejection is specified — the native error shape naming the unsupported
field. The matrix therefore includes live rejection
fixtures: ACP Messages without a verified output cap, and an ACP Responses
request that omits `store` (the API default `true`) and must be refused before
any turn.

The MCP nonce must appear in the DECODED assistant message content of the served
answer (a raw substring match would accept an echo in an unrelated field), the
prompt must not contain it, and exactly one new fixture invocation must exist.

The matrix also refuses the request features an ACP turn cannot represent, before
any turn and before any upstream work: Responses `tools`, `instructions`
(system role) and `previous_response_id`, Chat `tools`, a `system` role message
and tool-call/tool-result history. Each must be a native 400 naming the field,
with zero turns and zero upstream captures — silently dropping such a field would
answer a different request than the caller sent.

Served Messages requests (the mixed wrapper's HTTP member and the plain HTTP
model) are validated natively, not by status alone: typed `message` object with
the `msg_` id type, assistant role, `text` content blocks, a mapped `stop_reason`,
and a schema-valid `usage` OBJECT carrying the integers the official SDK requires
(`input_tokens` and `output_tokens`; `null`, a missing field or a non-numeric
count fails). Streaming requires `message_start` (typed id, public model, a usage
object), exactly one `message_delta` with `stop_reason`/`stop_sequence` and a
usage object carrying `output_tokens`, and exactly one final `message_stop`.

Each recorded case is also validated against the fixture it claims to be before
its evidence is trusted: the recorded request must name the case's model, carry
`"stream":true` exactly when the case is streaming, include a positive
`max_tokens` for Messages, and a rejection case must have recorded the native 4xx.

### Required coordinates

| Variable | Meaning |
|---|---|
| `PB_ACP_QUALIFY_BASE_URL`, `PB_ACP_QUALIFY_TOKEN` | bridge base URL and bearer token |
| `PB_ACP_QUALIFY_WRAPPER` | ACP-only ordered wrapper (the `qualified` wrapper) |
| `PB_ACP_QUALIFY_SLUG` | directly addressed ACP offer slug |
| `PB_ACP_QUALIFY_MIXED`, `PB_ACP_QUALIFY_HTTP_MODEL` | wrapper whose first member is ACP and a plain HTTP Messages model |
| `PB_ACP_QUALIFY_RUNNER_ID`, `PB_ACP_QUALIFY_PROFILE`, `PB_ACP_QUALIFY_INSTANCE`, `PB_ACP_QUALIFY_CREDENTIAL_VERSION` | the pinned runtime the deployment holds |
| `PB_ACP_QUALIFY_MODEL_OPTION` | the exact model option the enabled offer was bound to, in `provider/model` form (the gate splits it to check independent upstream evidence) |
| `PB_ACP_QUALIFY_BRIDGE_LOG` | the bridge's **JSON** log (`log.format: json`) covering exactly this run |
| `PB_ACP_QUALIFY_UPSTREAM_CAPTURE` | JSONL written by the **upstream** side of the agent's egress — use the shipped producer below, never the bridge log, and use a **fresh file per run**. One line per generation ATTEMPT: `{"request_id","turn_id","provider","model","path","status","served","attributed","error","at"}`; `served` is true only for a 2xx answer and `attributed` is false when the attempt could not be tied to a request (it is recorded anyway, so missing evidence is visible rather than absent). It is the independent record of which provider/model generated each answer |
| `PB_ACP_QUALIFY_MCP_INVOCATION_URL` | the fixture's **evidence** endpoint returning `{"invocations":[{"id":"…","nonce":"…","tool":"…","at":"…"}]}`. It requires the bearer token below and should be a private address the agent cannot reach |
| `PB_ACP_QUALIFY_MCP_EVIDENCE_TOKEN` | the evidence bearer token (`PB_MCP_FIXTURE_EVIDENCE_TOKEN` on the fixture). The gate first proves an unauthenticated read is refused |
| `PB_ACP_QUALIFY_MCP_SERVER`, `PB_ACP_QUALIFY_MCP_PROMPT` | the approved read-only MCP server name and a prompt that asks for the tool's output and contains **no** nonce |
| `PB_ACP_QUALIFY_OUT` | optional evidence directory (default: a temp dir) |

`PB_ACP_QUALIFY_CAP_PROVEN=1` alone does **not** enable ACP Messages. It also
requires `PB_ACP_QUALIFY_ARTIFACT_DIGEST` and `PB_ACP_QUALIFY_CAP_EVIDENCE`, a
JSON file recording the shipping artifact and at least one real truncation at the
fixture cap of 8 tokens:

```json
{
  "artifact": "opencode 2.4.2 linux/arm64 image <digest>",
  "artifact_digest": "sha256:…",
  "cases": [
    {"model": "opencode-go/glm-5", "requested_max_tokens": 8,
     "observed_output_tokens": 8, "stop_reason": "max_tokens", "truncated": true}
  ]
}
```

Without that evidence the gate runs the approved release branch: ACP Messages on
the wrapper and the direct slug must fail with the native 400 naming
`max_tokens`, and the mixed wrapper must serve the same request through its HTTP
member.

### What it proves

- **Responses** collected and streaming: `response.created` then exactly one
  `response.in_progress`, item lifecycle before the deltas, deltas that add up to
  the terminal `output_text`, typed `output_text` content parts, exactly one
  `response.completed`, and the requested public model on every frame.
- **Chat Completions** collected and streaming: the `chatcmpl-` id type, stable
  chunk identity, one role chunk, one finish chunk, at most one usage-only chunk
  with an empty `choices` array after the finish when the agent measured usage
  (absent usage is omitted, never rendered as a fabricated zero), then `[DONE]`,
  and no `tool_calls` leaking agent traffic.
- **Chat stream typing**: every chunk carries `object`, `created` and a stable
  `id`, the single choice has `index` 0, the usage-only chunk carries numeric
  `prompt_tokens`/`completion_tokens`/`total_tokens`, and `[DONE]` is last.
- **Responses content parts**: `response.content_part.added` and
  `response.content_part.done` each appear exactly once, in lifecycle order, and
  `content_part.done` (like `output_text.done` and the `output_item.done`
  content) carries the **complete** text, not just its type.
- **Per-request turn correlation**: every request sends its own
  `X-Provider-Bridge-Request-Id`, and the bridge carries it on the three lines one
  ACP turn produces:
  - `msg="acp turn dispatch"` — before the RPC, with `request_model`,
    `request_id`, `turn_id`, `runner_id`, `profile_id`, `instance_id`,
    `credential_version`, `credential_generation`, `model_option` and `mcp`;
  - `msg="acp turn started"` — the runner acknowledgement, adding
    `runner_generation` and the `applied_model_option` the agent reported;
  - `msg="acp turn result"` — the single terminal outcome with `outcome`,
    `stop_reason`, `runner_id`, `runner_generation`, `credential_generation`,
    `profile_id`, `instance_id`, `credential_version`, `model_option`,
    `usage_reported` and `usage_source`. The terminal repeats the dispatch
    coordinates the runner terminal does not carry, and its runner generation
    must equal the acknowledgement's.

  The gate joins those lines per `turn_id`, requires the request id to match on
  all three, and then asserts **per request** that a served request produced
  exactly one chain and every rejected, HTTP-served, mixed-wrapper or
  `count_tokens` request produced **zero** turns. The expected count is derived
  from the branch: 9 turns on the approved release branch (2 targets × 2
  endpoints × 2 modes, plus the nonce turn) and 13 with a cap-proof artifact
  (the four Messages fixtures become real turns). A turn attributed to no known
  request fails the gate. `usage_source` must never be `agent-context`: the
  agent's context-window occupancy is diagnostic, not turn usage.
- **MCP nonce**: one real read-only HTTP MCP tool run. The fixture
  (`internal/e2e/acpqualification/mcpfixture`) generates the nonce when the tool
  is **called** and records it against a fresh invocation id; the prompt never
  contains it, so only a real invocation can make it appear in the model answer.
  The gate requires exactly one NEW invocation, the nonce absent from the prompt,
  the nonce present in the DECODED assistant message content, and no
  `tool_calls`/`tool_use` on the consumer wire. The invocation log is fetched
  with its own bearer token, and the gate first proves an unauthenticated read is
  refused, so the evidence cannot be read from the agent's network position.

Every request, redacted body, dispatch record and digest is written to the
evidence directory, including `summary.json`.

### Runnable upstream capture producer

`PB_ACP_QUALIFY_UPSTREAM_CAPTURE` is written by
`internal/e2e/acpqualification/upstreamcapture`, a small reverse proxy that sits
in front of the agent's vendor endpoint. Nothing else in this repository writes
it, and the gate refuses a path that is also the bridge log.

    go build -o /tmp/pb-upstream ./internal/e2e/acpqualification/upstreamcapture
    /tmp/pb-upstream \
      -addr 127.0.0.1:8940 \
      -upstream https://<vendor-endpoint> \
      -provider <provider-label> \
      -out /var/log/pb-upstream-capture.jsonl

Point the agent's provider base URL (the endpoint its vendor SDK calls) at
`http://127.0.0.1:8940` so the agent's egress traverses the proxy, and give the
gate the same file.

**Routing.** The proxy forwards to
`<upstream scheme>://<upstream host><joinPath(upstream path, request path)>` and
sets the upstream `Host` header to the upstream's own host (never the proxy's
listen address), so virtual-host routing and TLS-name checks at the vendor keep
working. The vendor path prefix therefore belongs in EXACTLY ONE place:

| `-upstream` | agent base URL | agent sends | upstream receives |
|---|---|---|---|
| `https://vendor/zen/go` | `http://127.0.0.1:8940` | `/v1/messages` | `/zen/go/v1/messages` |
| `https://vendor` | `http://127.0.0.1:8940/zen/go` | `/zen/go/v1/messages` | `/zen/go/v1/messages` |

Putting the prefix in both produces `/zen/go/zen/go/v1/messages` and fails.

Correlation is end to end and needs no cooperation from the bridge: the gate
embeds a unique `qual-<16 hex>` token in the prompt of every fixture request,
the agent forwards that prompt upstream, and the proxy recovers the token from
the request body (or from `-header <name>` when a deployment propagates request
ids itself).

EVERY generation attempt is recorded in TWO lines that share one unique
`attempt_id`:

```json
{"attempt_id":"4711-1","phase":"start","request_id":"qual-…","provider":"…","model":"…","path":"/v1/messages","at":"…"}
{"attempt_id":"4711-1","phase":"outcome","request_id":"qual-…","provider":"…","model":"…","path":"/v1/messages","status":200,"served":true,"attributed":true,"at":"…"}
```

The `start` line is written **before the request is forwarded**, so an attempt
that is still in flight — or whose process died before it answered — is visible in
the evidence. The `outcome` line is written exactly once, when the answer (or the
failure) is known. The gate joins the two by `attempt_id`, and each attempt says
which of four things it is:

| `phase` | `served` | `attributed` | Meaning |
|---|---|---|---|
| `outcome` | `true` | `true` | a real generation, tied to a gate request |
| `outcome` | `false` | `true` | an attempt for a gate request that produced no answer (`status`, `error`) |
| `outcome` | any | `false` | an attempt that could **not** be tied to a request: no correlation marker, no parseable `model`, or an unreadable body |
| `start` | — | any | an **unresolved** attempt: still in flight, or killed before answering |

`served` is true only for a 2xx that produced an answer; a 200 SSE body that
carried an upstream error envelope is recorded as `served:false` with the
upstream's reason (the bytes are still forwarded unchanged, so the agent sees
exactly what the vendor sent). Unattributed lines are never evidence FOR a
request, but they are recorded on purpose: without them "this request has no
upstream evidence" and "nothing ever reached the upstream" would be
indistinguishable. A start-only attempt is never a generation and can never be
excluded from a zero-egress claim. The gate reports both in a failure message and
rejects a capture that contains attempts for a request the run never made — the
file must be **run-scoped** (point the proxy at a fresh file, or truncate it,
before each run). A non-generating path (model listing, health check) is still
never recorded: it cannot have served an answer. Because a tool round trip issues
a second model request, one gate request can legitimately produce several
attempts with the same `request_id`; the proxy appends one start/outcome pair per
attempt.

### Runnable MCP fixture

The nonce gate needs the fixture, reachable from the **runner** (the agent calls
the MCP endpoint) and from the machine running the gate (it reads the invocation
log). The evidence endpoint has its own listener and its own bearer token, so the
agent's network position cannot read it — and the MCP listener does not serve the
route at all:

    go build -o /tmp/pb-mcp ./internal/e2e/acpqualification/mcpfixture
    PB_MCP_FIXTURE_EVIDENCE_TOKEN=<secret, >=16 chars> \
      /tmp/pb-mcp -addr 0.0.0.0:8931 -evidence-addr 127.0.0.1:8932

The fixture refuses to start without `PB_MCP_FIXTURE_EVIDENCE_TOKEN`. Register
`http://<fixture-host>:8931/mcp` with the runner as an HTTP MCP server named
`nonce-tool` and enable that name in the provider's approved MCP list. Point
`PB_ACP_QUALIFY_MCP_INVOCATION_URL` at
`http://<evidence-host>:8932/invocations` and
`PB_ACP_QUALIFY_MCP_EVIDENCE_TOKEN` at the same secret. `GET /invocations`
returns the recorded calls only with `Authorization: Bearer <secret>`; the
fixture logs only invocation counts, never the secrets.
