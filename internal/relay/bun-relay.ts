import net from "node:net";
import { gzipSync } from "node:zlib";

const UPSTREAM_DEFAULT = "https://opencode.ai";

// args: --port <n> --upstream <origin>   (both required; spawned by RouterLLM)
let port = 9999;
let upstreamStr = UPSTREAM_DEFAULT;
const argv = process.argv.slice(2);
for (let i = 0; i < argv.length; i++) {
  if (argv[i] === "--port") port = Number(argv[++i]);
  if (argv[i] === "--upstream") upstreamStr = argv[++i];
}
const upstream = new URL(upstreamStr);
const upstreamHost = upstream.hostname;
const egress = process.env.HTTPS_PROXY || process.env.https_proxy || process.env.HTTP_PROXY || process.env.http_proxy || "";
const proxyUrl = egress && !isLoopback(upstreamHost) ? egress : "";
function isLoopback(h) { return h === "127.0.0.1" || h === "localhost" || h === "::1"; }
function isOpencodeHost(h) { return h === "opencode.ai" || h.endsWith(".opencode.ai"); }

// Transport rationale (verified 2026-12-16 on the Windows box, see
// .lab/finding-bun144-fetch-200.md): the opencode gateway decides on the
// TLS/HTTP stack that built the request, not on IP, body, or headers alone.
// The same captured body and header set returned 429 over curl/schannel, over
// raw socket writes, and over node:tls with forced HTTP/1.1 — and 200 over
// Bun 1.4.4's global fetch, the exact stack the real OpenCode binary uses
// (upstream pins bun@1.4.4; its model path uses global fetch, never
// node:tls). So this relay now forwards with fetch() and lets Bun build the
// handshake. Two consequences are handled explicitly below:
//   - Bun fetch proxy only accepts http/https proxies. A socks5 egress is
//     bridged by a tiny local HTTP CONNECT -> SOCKS5 forwarder (bottom).
//   - Bun fetch transparently decompresses gzip responses, so the response
//     Content-Encoding header must be stripped on the way back to Go.
// The request body stays fully buffered before forwarding: streamed request
// bodies through a proxy reset under older Bun versions while buffered
// bodies forward fine.
const CLI_ORDER = [
  ["authorization", "Authorization"],
  ["content-type", "Content-Type"],
  ["user-agent", "User-Agent"],
  ["b3", "b3"],
  ["traceparent", "traceparent"],
  ["x-opencode-client", "x-opencode-client"],
  ["x-opencode-project", "x-opencode-project"],
  ["x-opencode-session", "x-opencode-session"],
  ["x-opencode-session-id", "x-opencode-session-id"],
  ["x-session-affinity", "x-session-affinity"],
  ["x-session-id", "x-session-id"],
];
const DROP = new Set(["host", "content-length", "connection", "accept", "accept-encoding", "x-opencode-request"]);
const RESP_DROP = new Set(["connection", "transfer-encoding", "content-length", "content-encoding", "keep-alive", "te", "trailer", "upgrade", "proxy-authenticate", "proxy-authorization"]);

class Reader {
  constructor(sock) {
    this.chunks = [];
    this.len = 0;
    this.waiter = null;
    this.error = null;
    sock.on("data", (chunk) => {
      this.chunks.push(Buffer.from(chunk));
      this.len += chunk.length;
      this.pump();
    });
    sock.on("error", (err) => {
      this.error = err;
      this.pump();
    });
  }
  pump() {
    if (this.waiter) {
      const w = this.waiter;
      this.waiter = null;
      w();
    }
  }
  async read(n) {
    while (this.len < n) {
      if (this.error) throw this.error;
      await new Promise((resolve) => { this.waiter = resolve; });
    }
    const parts = [];
    let need = n;
    while (need > 0) {
      const first = this.chunks[0];
      if (first.length <= need) {
        parts.push(first);
        this.chunks.shift();
        this.len -= first.length;
        need -= first.length;
      } else {
        parts.push(first.subarray(0, need));
        this.chunks[0] = first.subarray(need);
        this.len -= need;
        need = 0;
      }
    }
    return Buffer.concat(parts, n);
  }
}

function socks5Connect(proxy, host, targetPort) {
  return new Promise((resolve, reject) => {
    (async () => {
      const sock = net.connect({ host: proxy.hostname, port: Number(proxy.port || 1080) });
      await new Promise((res, rej) => {
        sock.once("connect", res);
        sock.once("error", rej);
      });
      const reader = new Reader(sock);
      sock.write(Buffer.from([0x05, 0x01, 0x00]));
      const greeting = await reader.read(2);
      if (greeting[0] !== 0x05 || greeting[1] !== 0x00) throw new Error("socks5 greeting refused");
      const hostBuf = Buffer.from(host, "utf8");
      const portBuf = Buffer.alloc(2);
      portBuf.writeUInt16BE(targetPort, 0);
      sock.write(Buffer.concat([Buffer.from([0x05, 0x01, 0x00, 0x03, hostBuf.length]), hostBuf, portBuf]));
      const head = await reader.read(4);
      if (head[1] !== 0x00) throw new Error("socks5 connect refused rep=" + head[1]);
      const atyp = head[3];
      if (atyp === 0x01) await reader.read(4);
      else if (atyp === 0x03) await reader.read((await reader.read(1))[0]);
      else if (atyp === 0x04) await reader.read(16);
      await reader.read(2);
      sock.removeAllListeners("data");
      resolve(sock);
    })().catch(reject);
  });
}

function readHead(sock) {
  return new Promise((resolve, reject) => {
    let buf = Buffer.alloc(0);
    const cleanup = () => {
      sock.off("data", onData);
      sock.off("error", onErr);
    };
    const onData = (chunk) => {
      buf = Buffer.concat([buf, Buffer.from(chunk)]);
      const idx = buf.indexOf("\r\n\r\n");
      if (idx >= 0) {
        cleanup();
        resolve({ head: buf.subarray(0, idx).toString("ascii"), rest: Buffer.from(buf.subarray(idx + 4)) });
      } else if (buf.length > 65536) {
        cleanup();
        reject(new Error("CONNECT head too large"));
      }
    };
    const onErr = (err) => {
      cleanup();
      reject(err);
    };
    sock.on("data", onData);
    sock.on("error", onErr);
  });
}

// Bun fetch cannot use a socks5 proxy directly (UnsupportedProxyProtocol).
// When the configured egress is socks5, serve a tiny loopback HTTP CONNECT
// proxy that tunnels each connection through SOCKS5, and point fetch at it.
async function startSocksBridge(proxy) {
  const server = net.createServer((client) => {
    (async () => {
      let up = null;
      const kill = () => {
        try { client.destroy(); } catch {}
        try { up && up.destroy(); } catch {}
      };
      try {
        const parsed = await readHead(client);
        const first = parsed.head.split("\r\n")[0] || "";
        const m = /^CONNECT\s+(\S+)\s+HTTP\/1\.[01]$/.exec(first);
        if (!m) throw new Error("only CONNECT is supported");
        const target = m[1];
        const ci = target.lastIndexOf(":");
        if (ci < 0) throw new Error("bad CONNECT target");
        const host = target.slice(0, ci).replace(/^\[|\]$/g, "");
        const targetPort = Number(target.slice(ci + 1));
        up = await socks5Connect(proxy, host, targetPort);
        client.write("HTTP/1.1 200 Connection Established\r\n\r\n");
        if (parsed.rest.length) up.write(parsed.rest);
        client.on("data", (c) => { try { up.write(c); } catch {} });
        up.on("data", (c) => { try { client.write(c); } catch {} });
        client.on("error", kill);
        client.on("close", kill);
        up.on("error", kill);
        up.on("close", kill);
      } catch (e) {
        try { client.write("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"); } catch {}
        kill();
      }
    })();
  });
  await new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", resolve);
  });
  const addr = server.address();
  return "http://127.0.0.1:" + addr.port;
}

async function resolveFetchProxy() {
  if (!proxyUrl) return "";
  let u;
  try {
    u = new URL(proxyUrl);
  } catch {
    return proxyUrl;
  }
  if (u.protocol === "socks5:" || u.protocol === "socks5h:") {
    return await startSocksBridge(u);
  }
  return proxyUrl;
}
const fetchProxy = await resolveFetchProxy();

function buildFetchHeaders(req, payloadLen, gzipped) {
  const headers = new Headers();
  const seen = new Set();
  for (const pair of CLI_ORDER) {
    const lower = pair[0];
    const canonical = pair[1];
    const v = req.headers.get(lower);
    if (v !== null) {
      headers.set(canonical, v);
      seen.add(lower);
      if (lower === "authorization" && gzipped) headers.set("Content-Encoding", "gzip");
    }
  }
  const rest = [];
  req.headers.forEach((v, k) => {
    const lk = k.toLowerCase();
    if (!seen.has(lk) && !DROP.has(lk)) rest.push([k, v]);
  });
  rest.sort((a, b) => (a[0] < b[0] ? -1 : 1));
  for (const pair of rest) headers.set(pair[0], pair[1]);
  headers.set("Connection", "keep-alive");
  headers.set("Accept", "*/*");
  headers.set("Accept-Encoding", "gzip, deflate, br, zstd");
  if (payloadLen !== null) headers.set("Content-Length", String(payloadLen));
  return headers;
}

async function forward(req, bodyBuf) {
  let payload = null;
  let gzipped = false;
  if (bodyBuf && bodyBuf.length) {
    if (!req.headers.get("content-encoding") && isOpencodeHost(upstreamHost)) {
      payload = gzipSync(Buffer.from(bodyBuf));
      gzipped = true;
    } else {
      payload = Buffer.from(bodyBuf);
    }
  }
  const target = upstream.protocol + "//" + upstream.host + reqPath(req);
  const init = {
    method: req.method,
    headers: buildFetchHeaders(req, payload ? payload.length : null, gzipped),
    redirect: "manual",
    signal: req.signal,
  };
  if (payload) init.body = payload;
  if (fetchProxy) init.proxy = fetchProxy;
  let res;
  for (let attempt = 1; ; attempt++) {
    try {
      res = await fetch(target, init);
      break;
    } catch (e) {
      const msg = e && e.stack ? String(e.stack).split("\n")[0] : String(e);
      console.log("relay fetch failed: " + req.method + " " + target + " payload=" + (payload ? payload.length : 0) + " gz=" + gzipped + " attempt=" + attempt + " err=" + msg);
      const retryable = /ECONNRESET|ECONNREFUSED|ERR_PROXY_TUNNEL|network|socket/i.test(msg);
      if (attempt >= 3 || !retryable || (req.signal && req.signal.aborted)) {
        return new Response("Bad Gateway", { status: 502 });
      }
      await new Promise((resolve) => setTimeout(resolve, 300 * attempt * attempt));
    }
  }
  const respHeaders = {};
  res.headers.forEach((v, k) => {
    const lk = k.toLowerCase();
    if (!RESP_DROP.has(lk)) respHeaders[lk] = v;
  });
  return new Response(res.body, { status: res.status, statusText: res.statusText, headers: respHeaders });
}

function reqPath(req) {
  const u = new URL(req.url);
  return u.pathname + u.search;
}

// /health lets the parent confirm the child is actually serving before it
// rewrites any provider base_url.
Bun.serve({
  hostname: "127.0.0.1",
  port,
  async fetch(req) {
    const url = new URL(req.url);
    if (url.pathname === "/health") return new Response("ok");
    const hasBody = req.method !== "GET" && req.method !== "HEAD";
    const bodyBuf = hasBody && req.body ? Buffer.from(await req.arrayBuffer()) : null;
    return forward(req, bodyBuf);
  },
});

console.log("relay bun=" + Bun.version + " :" + port + " -> " + upstreamStr + (fetchProxy ? " proxy=" + fetchProxy : ""));
if (Bun.version !== "1.4.4") {
  console.log("WARN relay: Bun " + Bun.version + " != 1.4.4; the opencode gateway verdict is only proven for 1.4.4 (set OPENCODE_RELAY_BIN to a 1.4.4 binary)");
}
