# OpenCode TLS relay

Routes opencode providers through a **local Bun child process** so the gateway
sees Bun's TLS fingerprint instead of Go's.

## Why

The opencode free-tier gateway scores clients at the **transport level** and
only Bun-family clients pass its structural gate — from datacenter IPs,
curl/python/Go and even Chrome-impersonated TLS all fail with a fake
`FreeUsageLimitError` (verified 2026-11-21: byte-identical replay via curl
fails while the real CLI passes; a Bun relay passes with the same bytes).

## How it works

```
client ──► RouterLLM (:1765)
              └─ opencode leg ──► relay child 127.0.0.1:<port> (bun)
                                     └─► https://<provider origin>
```

- `config.Load()` (see `applyOpencodeRelay` in `internal/config`) finds
  providers with `style: opencode`, calls `Manager.Ensure(origin)`, and
  rewrites `base_url` to `http://127.0.0.1:<port>`. Hot reload reuses the same
  child (Ensure is idempotent; a base_url already pointing at a supervised
  relay is returned unchanged — never double-wrapped).
- The relay script (`bun-relay.ts`, embedded via `go:embed`, materialized in
  `os.TempDir()/routerllm-relay/`) forwards with Bun's global `fetch`, the
  same stack the real OpenCode binary uses (upstream pins `bun@1.4.4`; its
  model path never touches `node:tls`). This matters: verified live
  2026-12-16, the identical captured body and header set returned 429 over
  curl, over raw socket writes, and over a hand-rolled `node:tls` HTTP/1.1
  transport, and 200 over Bun 1.4.4 fetch — the gateway judges the TLS/HTTP
  stack that built the request (its ClientHello fingerprint), not IP, body,
  or header order alone. Bun fetch serializes headers alphabetically; that
  shape is accepted from the 1.4.4 stack. The child must therefore run a
  1.4.4 binary: `relayBin` prefers `OPENCODE_RELAY_BIN`, then a bundled
  `bun_1_44`/`bun-1.4.4` binary next to the executable, then PATH `bun`
  (the child logs its version and warns on mismatch). Request bodies to
  opencode.ai hosts are gzipped (`Content-Encoding: gzip`) as the real
  client sends them; other upstreams pass through plain. The body is
  buffered before sending because Bun through an egress proxy resets a
  streamed request body (`ECONNRESET` after 15s) while a buffered one
  forwards normally. Bun fetch cannot use a socks5 proxy directly
  (`UnsupportedProxyProtocol`), so a socks5 egress is bridged by a small
  loopback HTTP CONNECT forwarder inside the child. Responses stream back
  through `Bun.serve`; fetch decompresses gzip transparently, so
  `Content-Encoding` is stripped on return.
- The manager supervises the child: exit → respawn with backoff (1s→30s).
  `Manager.Stop` (wired via `defer` in `main`) kills it on shutdown.

## Egress proxy

`Manager.SetEgressProxy` gives each child `HTTPS_PROXY`/`HTTP_PROXY` (loopback
in `NO_PROXY`), which is how `warp_opencode` sends opencode egress through the
WARP proxy. Children are keyed by upstream **and** proxy, so changing the proxy
respawns them instead of leaving the old tunnel in place.

## Env vars

| var | default | |
|---|---|---|
| `OPENCODE_TLS_RELAY` | off | `1` = enable for every active `style: opencode` provider |
| `OPENCODE_RELAY_PORT` | auto | fixed port; unset/`0` = OS-assigned per upstream |
| `OPENCODE_RELAY_BIN` | `bun` | bun binary path |
| `OPENCODE_RELAY_UPSTREAM` | provider origin | force the upstream origin |

## Failure behavior

Bun missing, spawn failure or health-check timeout → the provider keeps its
**original base_url** (direct connection) with a single warning log. Requests
never block on the relay.

## Diagnosing

The gateway answers structural-gate violations with
`FreeUsageLimitError: "Free models work in OpenCode…"` and real quota
exhaustion with `…Connect a provider or subscribe to OpenCode Go… switch
models`. Same 429 status, different body: the body style tells you whether
the request was flagged (transport/shape) or the account's free quota is gone.

The relay only clears the transport-level gate. The request-level structural gate —
requiring the real Code Mode `execute` tool definition and `<env>` harness
prompt — is handled by the required-tool injection (`internal/opencode`,
see `../services/rep_tools_README.md`; optional `OPENCODE_REP_TOOLS=1` collapses
large client tool surfaces into a `call_tools` wrapper beside real
`execute`). From datacenter IPs a passing request usually needs both the relay
and the harness prompt configured.


## Known limits

- Bun version updates can change the TLS fingerprint the gateway expects.
- The relay binds `127.0.0.1` only.
- `log.Fatalf` startup paths skip defers — a relay child can survive a fatal
  startup error; the next Ensure spawns a fresh child on a new port.
