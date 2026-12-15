# Representative-tool mode (proxy-side Code Mode)

`OPENCODE_REP_TOOLS=1` collapses a client's whole tool surface — every MCP
server it runs — into a text catalog in the system prompt plus one
representative `call_tools` wrapper tool, and maps the model's calls back to
the client's native tool names on the way out. The gateway-required real Code
Mode `execute` definition is still injected beside the wrapper, so any
OpenAI-compatible client sends a gate-compatible request.

## Why it exists

The gateway's structural gate rejects free-tier requests whose `tools[]`
does not carry the real Rune CLI Code Mode `execute` tool definition captured
in `internal/opencode/required_execute_tool.json`:

- the `tools[]` array must include `execute` with its real description and
  parameters (`code` string required, optional `timeout` integer > 0,
  optional `background` boolean, `additionalProperties:false`);
- the system prompt must contain the harness `<env>` block with
  `Working directory:` (see `injectOpenCodeSystemPrompt`).

Failure is a soft 429 whose body reads `FreeUsageLimitError "Free models work
in OpenCode…"`. Real quota exhaustion returns the same status with a different
body. This request-level gate is separate from the transport-level client
scoring handled by the TLS relay (`internal/relay/README.md`).

Old placeholder tools (`edit/read/shell/write`) and a lone wrapper named
`execute` do NOT pass; the real Code Mode definition does. Lab probes against
Rune CLI `v0.0.0-dev-1441` (2026-12-15):

- real `execute` alone + tiny `<env>` prompt → 200;
- 5 real CLI tools + tiny prompt → 200;
- 30 client tools + real `execute` + tiny prompt → 200;
- `call_tools` wrapper + real `execute` → 200;
- placeholder `edit/read/shell/write` or a rep-tool `execute` with
  `{"tool","arguments"}` → 429.

## Request transform — `collapseRepTools`

Runs in `translateRoute`'s chat branch after the harness prompt injection:

1. The client's declarations become a text catalog (`## Tool catalog` — one
   line per tool: name, parameter types, description capped at 160 chars)
   appended to the leading system message, so the `<env>` block stays intact.
2. History `assistant.tool_calls` are re-wrapped each request: native name +
   arguments become `{"tool": "<native>", "arguments": <args>}` under the
   name `call_tools`. `role:"tool"` results pass through untouched.
3. `tools[]` shrinks to the `call_tools` wrapper; `injectMissingTools`
   then appends the required real Code Mode `execute` definition (two tools
   total).

Catalog names are the client's native names verbatim, which is what makes the
whole transform stateless — no mapping tables to keep alive between turns.

Wire shape upstream (chat dialect):

```json
"tools": [{"type":"function","function":{"name":"call_tools","parameters":{
  "type":"object","properties":{
    "tool":{"type":"string"},"arguments":{"type":"object"}},
  "required":["tool","arguments"],"additionalProperties":false}}},
 {"type":"function","function":{"name":"execute", ... real Code Mode schema ...}}]
```

The model calls `call_tools` once per catalog tool and returns several calls
in one response to run tools in parallel.

## Response transform — `repRestoreBuffered` / `repStreamSSE`

- Buffered clients: `call_tools` calls in the assembled `message.tool_calls`
  are unwrapped — `arguments.tool` becomes the function name, the inner
  object becomes the arguments string.
- Streaming clients: `repStreamSSE` forwards content and reasoning deltas
  live, holds `call_tools` fragments per index until the finish frame, then
  emits each call complete, in index order, **before** the finish frame. The
  gateway folds the last call fragment and `finish_reason` into one frame —
  that frame is re-emitted with its buffered parts stripped and its
  finish_reason intact; dropping it would stall every client loop after the
  first tool round.

## Safety rails

- A client that already speaks Code Mode (its `tools[]` carries its own
  `execute`) skips the collapse entirely, as does one already carrying
  `call_tools`.
- The response side is content-sniffed, not stateful: only arguments to
  `call_tools` that parse as `{"tool": ..., "arguments": ...}` are
  rewritten, so a real CLI `execute` call carrying `{"code": ...}` passes
  byte-identical while the mode is on.
- `tool_choice: "none"`, no tools, or no messages → no collapse.
- Names over 64 chars travel in the sanitized form and are restored by the
  sanitize rename map chained after the unwrap.
- With the env var off, every path is byte-identical to the legacy behavior
  (client tools pass through and the real `execute` definition is injected).

## Environment

| Variable | Default | Meaning |
|---|---|---|
| `OPENCODE_REP_TOOLS` | off | `1` enables the mode (chat dialect only; messages/responses legs are untouched) |

## Troubleshooting

- 429 `FreeUsageLimitError "Free models work in OpenCode…"` — structural gate
  failed: missing/incorrect real Code Mode `execute` definition, missing
  `<env>` harness prompt, or altered tool pack. Check
  `internal/opencode/required_execute_tool.json` and the relay.
- 429 `…Connect a provider or subscribe…` — real quota exhaustion, unrelated.
- Client stalls after the first tool round — old binary without the
  finish-frame fix (`b64f242`); the finish frame must always reach the client.
- Parallel calls: several native `tool_calls` arrive in one response, index
  order preserved, ids kept.

## Evidence

- Lab probes (2026-12-15, Bun fetch via relay): real `execute` definition
  passes from the gateway with a tiny `<env>` prompt; placeholder packs and
  rep-tool `execute` fail; `call_tools` wrapper + real `execute` passes;
  30 extra client tools + real `execute` passes. Live RouterLLM E2E through
  anonymous mode returned 200 for `deepseek-v4.1-flash-free` and
  `subq-savant-1.4-free`.
- Unit/integration coverage: `go test ./internal/services -run
  'RepTools|RepRestore'` — collapse shape, skip rules, sanitized names,
  wrapper + real execute pack, stream restore, buffered restore, CLI
  passthrough, mixed content frame, folded finish_reason.
