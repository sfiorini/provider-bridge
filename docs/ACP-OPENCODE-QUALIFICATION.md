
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
fixed fake key and no provider login is performed.

### Verified artifact facts

| Fact | Value | How it was verified |
|---|---|---|
| Agent | OpenCode `2.4.2` | `agentInfo` in the ACP `initialize` result |
| ACP protocol | `1` | negotiated `protocolVersion` |
| Shipping archive | `opencode-linux-arm64.tar.gz`, SHA-256 `bf8d18dde87224629341ff398e76c7c17216b9b406affc728b6c1a5c136abf93` | downloaded and hashed; matches the release `SHA256SUMS` |
| Shipping binary | SHA-256 `4104da08069f6157de98edd609a937ec419eca7252f2d31bc8608060c0834875` | `file`: ELF 64-bit ARM aarch64, glibc, interpreter `/lib/ld-linux-aarch64.so.1`, BuildID `575f3e2c…` |
| Host artifact used for the runs below | `opencode-darwin-arm64.zip`, archive `d5a8c9fb…`, binary `9b6f58a8…` | same version, different build; digests verified by the harness before launch |
| MCP capabilities | `http: true`, `sse: false` | ACP `initialize` result |

The reference deployment host is `linux/x86_64`, not `linux/arm64` as this
document assumed. The `x86_64` artifact
(`opencode-linux-x64.tar.gz`, SHA-256 `452912288f934d1771bd5bd0d8611ba3a6adc3db3ac3333c37facf373770ba66`)
must be added to the pinned profile, with its own digests, before it is
qualified for that host.

**Environmental gap, not a result.** The qualification host has no container
runtime (no `docker`, `podman`, `colima`, `lima` or VM tooling), so the
containerized shipping artifact was not executed here. `packaging/opencode/`
carries the exact build/launch recipe and digest checks; the runs below used the
same version built for the qualification host's own platform. Per-platform
reproduction of the same suites on the shipping artifact remains required
before release.

### Commands

```sh
# Agent binary (digest verified by the harness before any process starts)
ACP_QUAL_OPENCODE_BIN=/path/to/opencode \
ACP_QUAL_OPENCODE_ARTIFACT=darwin/arm64 \
ACP_QUAL_EVIDENCE_DIR=/tmp/acpqual \
go test -tags=e2e ./internal/e2e/acpqualification -run '^TestOpenCodeProfile$' -count=1 -v

ACP_QUAL_OPENCODE_BIN=/path/to/opencode \
ACP_QUAL_EVIDENCE_DIR=/tmp/acpqual \
go test -tags=e2e ./internal/e2e/acpqualification -run '^TestOpenCodeBudget$' -count=1 -v

# The Messages cap gate, expected to fail on the stock artifact
ACP_QUAL_OPENCODE_BIN=/path/to/opencode \
go test -tags=e2e ./internal/e2e/acpqualification -run '^TestOpenCodeMessagesCapGate$' -count=1 -v
```

The suite is opt-in. Selecting a test without `ACP_QUAL_OPENCODE_BIN` fails;
running the package without selecting a test skips.

### Stock results

`TestOpenCodeProfile` (story 1A) passes in ~1.3 s. It records:

- ACP v1 negotiated, `agentInfo` `OpenCode 2.4.2`.
- The model option advertised 12 offers in the recorded run (the count depends on
  the host catalog); it includes both pinned offers, and the pinned default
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
  bearer credential. This is the independent upstream witness.
- An invalid selection (`unpinned/no-such-model`) is rejected with JSON-RPC
  `-32602 model not found`, and no generation follows.

Two stock behaviors matter for later stories:

1. **The advertised `currentValue` is advisory.** `session/new` reports the
   configured default model, but the session the server creates is not
   configured with it: prompting without `set_config_option` runs the server's
   own default (observed: an `opencode/*-free` model). Story 3A must create the
   session, apply the option, and confirm the applied value before prompting.
2. **The applied value is confirmed by the setter, not by the server.** The
   response reflects the agent's local selection; the authoritative check is the
   upstream identity the provider records.

`TestOpenCodeBudget` (story 1B) passes in ~7 s. Caps 8 and 31 are applied to the
same offer (`recorder/rec-a`) in two overlapping attempts, launched in both
orders. Every generation carried the exact configured ceiling
(`max_completion_tokens: 8` and `31` respectively, `31` first and `8` first),
and the agent reports `max_tokens` when an upstream truncation is the terminal
step.

`TestOpenCodeMessagesCapGate` **fails on the stock artifact**, which is the
recorded gate result. With `limit.output: 8`, a tool result and a truncated
second generation, the upstream boundary shows three generations with
`max_completion_tokens: 8, 8, 8`:

```
#1 primary  messages=2 tools=12 max_completion_tokens=8    -> tool call (read)
#3 primary  messages=4 tools=12 max_completion_tokens=8    -> upstream truncates at 8 ("length")
#4 primary  messages=6 tools=12 max_completion_tokens=8    -> agent continues the turn on its own
```

The follow-up is the agent's own continuation: it injects
"Your last response hit the output token limit (stop reason: length)…" and
re-sends the full ceiling while the remaining budget is zero. Cumulative output
(9 tokens observed against a cap of 8) is therefore not bounded per turn, and
the terminal `stopReason` is `end_turn`, which hides the earlier truncation.
The same shape appears without a tool step: a truncated turn is continued, with
each generation carrying the full ceiling again.

On the builtin `openai` provider route (`POST /v1/responses`) the stock build
forwards **no** output limit at all: with `limit.output: 8` the recorded body
keys are `include,input,model,prompt_cache_key,store,stream,tools` — no
`max_output_tokens`, `max_tokens` or `max_completion_tokens`. The configured
model limit is not an enforceable per-generation cap on that route.

Cancellation behaves correctly: `session/cancel` mid-generation yields
`stopReason: cancelled`, the stalled upstream request is closed, no further
generation is issued, the process group is empty after shutdown (no orphaned
private server), the private database records the cancelled turn
(`assistant:1,idle:1,model-switched:1,user:1`), the workspace still contains only
its seeded file, and a fresh launch on the same private database and config
completes a new turn normally.

### Effective per-wire eligibility

| Wire | Eligibility | Reason |
|---|---|---|
| Responses | Eligible for later wire qualification (story 4C) | No caller-supplied output-token cap is required; the stock omission of the model limit is recorded above and must not be treated as enforcement. |
| Chat Completions | Eligible for later wire qualification (story 4C) | Same, with the per-generation ceiling and its cumulative limitation recorded above; usage must be read from the upstream, not assumed. |
| Anthropic Messages | **Excluded** | `max_tokens` requires a bounded, per-turn budget. Stock OpenCode forwards a per-generation ceiling only, continues a truncated turn with the full ceiling again, and reports the truncation only when it is the last step. ACP-only Messages requests must return a native 400 naming `max_tokens`; mixed wrappers use an eligible HTTP member with zero ACP turns. |

This is the approved two-wire branch. No prototype patch is proposed in this
milestone: a cumulative budget would have to be enforced across the agent's
own continuation loop, which stock configuration cannot express, and the
consumer-facing requirement is satisfied by HTTP Messages plus the two ACP
wires. Story 4C owns the wire tests, including the Messages rejection and the
mixed-wrapper HTTP fallback.

### Residual limitations

- The containerized Linux/arm64 shipping artifact was not executed on the
  qualification host (no container runtime). Both Q tests must be repeated on
  it, and on the `linux/x86_64` artifact the reference host actually needs.
- Background generations are real: the agent runs a title generation per
  session (a tool-free request whose body contains the title instructions).
  The harness records and classifies it rather than assuming a single request
  per turn; any consumer-facing accounting must do the same.
- Permission callbacks were not exercised: an in-workspace `read` needed no
  permission prompt on the stock default agent. Story 4C owns the denied
  permission case.
