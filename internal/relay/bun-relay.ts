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
const isHttps = upstream.protocol === "https:";
const upstreamHost = upstream.hostname;
const upstreamPort = upstream.port ? Number(upstream.port) : isHttps ? 443 : 80;
const egress = process.env.HTTPS_PROXY || process.env.https_proxy || process.env.HTTP_PROXY || process.env.http_proxy || "";
const proxyUrl = egress && !isLoopback(upstreamHost) ? egress : "";
function isLoopback(h) { return h === "127.0.0.1" || h === "localhost" || h === "::1"; }

// The opencode gateway scores the wire shape of the request, header order
// included: the real CLI sends application headers in SDK order and lets the
// HTTP stack append its automatic headers (Connection, Accept, Host,
// Accept-Encoding, Content-Length) after them. Bun's fetch re-serializes
// headers (and the Go client's headers arrive alphabetical via the relay),
// which the gateway refuses from scored (datacenter) addresses even though
// the same shape passes from residential ones. So instead of fetch(), this
// relay writes the HTTP/1.1 request raw over a Bun.connect TLS socket in
// exactly the CLI's wire order. The request body is still buffered first:
// Bun 1.3.14 through HTTPS_PROXY resets a streamed request body
// (ECONNRESET after 15s) while a buffered body forwards fine.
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

function buildHead(req, target, bodyLen) {
  const lines = [req.method + " " + target + " HTTP/1.1"];
  const seen = new Set();
  for (const [lower, canonical] of CLI_ORDER) {
    const v = req.headers.get(lower);
    if (v !== null) {
      lines.push(canonical + ": " + v);
      seen.add(lower);
    }
  }
  const rest = [];
  req.headers.forEach((v, k) => {
    const lk = k.toLowerCase();
    if (!seen.has(lk) && !DROP.has(lk)) rest.push([k, v]);
  });
  rest.sort((a, b) => (a[0] < b[0] ? -1 : 1));
  for (const [k, v] of rest) lines.push(k + ": " + v);
  lines.push("Connection: keep-alive");
  lines.push("Accept: */*");
  lines.push("Host: " + upstream.host);
  lines.push("Accept-Encoding: gzip, deflate, br, zstd");
  if (bodyLen !== null) lines.push("Content-Length: " + bodyLen);
  return lines.join("\r\n") + "\r\n\r\n";
}

function forward(req, bodyBuf) {
  return new Promise((resolve) => {
    let settled = false;
    const settle = (resp) => {
      if (settled) return;
      settled = true;
      resolve(resp);
    };
    let controller = null;
    let finished = false;
    let buf = Buffer.alloc(0);
    let parsed = false;
    let mode = "close";
    let remain = 0;
    let chunkState = "size";
    let chunkRemain = 0;
    let socket = null;
    let drainResolve = null;

    const finishBody = () => {
      if (finished) return;
      finished = true;
      try { controller && controller.close(); } catch {}
      try { socket && socket.end(); } catch {}
    };
    const failBody = (err) => {
      if (finished) return;
      finished = true;
      try { controller && controller.error(err); } catch {}
      try { socket && socket.end(); } catch {}
    };

    const drainBody = () => {
      for (;;) {
        if (mode === "length") {
          if (remain <= 0) { finishBody(); return; }
          if (buf.length === 0) return;
          const take = Math.min(remain, buf.length);
          controller.enqueue(new Uint8Array(buf.subarray(0, take)));
          buf = Buffer.from(buf.subarray(take));
          remain -= take;
          if (remain === 0) { finishBody(); return; }
          return;
        }
        if (mode === "close") {
          if (buf.length === 0) return;
          controller.enqueue(new Uint8Array(buf));
          buf = Buffer.alloc(0);
          return;
        }
        // chunked
        if (chunkState === "size") {
          const idx = buf.indexOf("\r\n");
          if (idx < 0) return;
          const line = buf.subarray(0, idx).toString("ascii");
          buf = Buffer.from(buf.subarray(idx + 2));
          const size = parseInt(line.split(";")[0].trim(), 16);
          if (Number.isNaN(size)) { failBody(new Error("bad chunk size")); return; }
          if (size === 0) { chunkState = "trailer"; continue; }
          chunkRemain = size;
          chunkState = "data";
          continue;
        }
        if (chunkState === "data") {
          if (buf.length === 0) return;
          const take = Math.min(chunkRemain, buf.length);
          controller.enqueue(new Uint8Array(buf.subarray(0, take)));
          buf = Buffer.from(buf.subarray(take));
          chunkRemain -= take;
          if (chunkRemain > 0) return;
          chunkState = "data-end";
          continue;
        }
        if (chunkState === "data-end") {
          if (buf.length < 2) return;
          buf = Buffer.from(buf.subarray(2));
          chunkState = "size";
          continue;
        }
        // trailer: consume lines until an empty line
        const idx = buf.indexOf("\r\n");
        if (idx < 0) return;
        buf = Buffer.from(buf.subarray(idx + 2));
        if (idx === 0) { finishBody(); return; }
      }
    };

    const onData = (chunk) => {
      buf = Buffer.concat([buf, Buffer.from(chunk)]);
      if (!parsed) {
        for (;;) {
          const idx = buf.indexOf("\r\n\r\n");
          if (idx < 0) {
            if (buf.length > 65536) { settle(new Response("Bad Gateway", { status: 502 })); failBody(new Error("upstream headers too large")); }
            return;
          }
          const headText = buf.subarray(0, idx).toString("ascii");
          const headLines = headText.split("\r\n");
          const statusMatch = /^HTTP\/1\.[01] (\d{3})/.exec(headLines[0] || "");
          const status = statusMatch ? Number(statusMatch[1]) : 502;
          buf = Buffer.from(buf.subarray(idx + 4));
          if (status >= 100 && status < 200 && status !== 101) continue; // interim response: parse the next block
          const respHeaders = {};
          for (const line of headLines.slice(1)) {
            const c = line.indexOf(":");
            if (c < 0) continue;
            const name = line.slice(0, c).trim().toLowerCase();
            const value = line.slice(c + 1).trim();
            if (["connection", "transfer-encoding", "content-length", "keep-alive", "te", "trailer", "upgrade", "proxy-authenticate", "proxy-authorization"].includes(name)) continue;
            respHeaders[name] = value;
          }
          const noBody = req.method === "HEAD" || status === 204 || status === 304;
          const stream = new ReadableStream({
            start(c) { controller = c; },
            cancel() { try { socket && socket.end(); } catch {} },
          });
          settle(new Response(noBody ? null : stream, { status, headers: respHeaders }));
          if (noBody) { finishBody(); return; }
          const te = (headLines.find(l => /^transfer-encoding:/i.test(l)) || "").toLowerCase();
          if (te.includes("chunked")) {
            mode = "chunked";
          } else {
            const clLine = headLines.find(l => /^content-length:/i.test(l)) || "";
            const cl = parseInt(clLine.split(":")[1] || "", 10);
            if (!Number.isNaN(cl)) { mode = "length"; remain = cl; } else { mode = "close"; }
          }
          parsed = true;
          drainBody();
          return;
        }
      }
      if (controller) drainBody();
    };

    const opts = {
      hostname: upstreamHost,
      port: upstreamPort,
      tls: isHttps,
      idleTimeout: 120000,
      socket: {
        open(s) {
          // Write the body in slices, advancing only by the bytes the
          // socket actually accepted and waiting for drain in between: a
          // single large write (>64KB) through Bun.connect stalls until
          // the socket idle timeout kills the connection before the gateway
          // ever responds (verified on the notebook: 64KB passes instantly,
          // 131KB dies at exactly 15s). Bun's write() returns the number of
          // bytes accepted (0 when its buffer is full), not a boolean, so
          // the accepted count — not the slice length — must drive the loop.
          const head = buildHead(req, reqPath(req), bodyBuf ? bodyBuf.length : null);
          (async () => {
            try {
              s.write(head);
              if (bodyBuf && bodyBuf.length) {
                let off = 0;
                while (off < bodyBuf.length) {
                  const slice = bodyBuf.subarray(off, off + 16384);
                  const written = s.write(slice);
                  const accepted = typeof written === "number" ? written : written === false ? 0 : slice.length;
                  off += accepted;
                  if (accepted < slice.length) await new Promise((resolve) => { drainResolve = resolve; });
                }
              }
            } catch {}
          })();
        },
        data(s, d) { onData(d); },
        drain(s) {
          if (drainResolve) {
            const r = drainResolve;
            drainResolve = null;
            r();
          }
        },
        error(s, e) {
          if (!parsed) settle(new Response("Bad Gateway", { status: 502 }));
          else failBody(e instanceof Error ? e : new Error(String(e)));
        },
        close(s) {
          if (!parsed) settle(new Response("Bad Gateway", { status: 502 }));
          else if (mode === "close") { if (buf.length && controller) { try { controller.enqueue(new Uint8Array(buf)); } catch {} buf = Buffer.alloc(0); } finishBody(); }
          else if (!finished) failBody(new Error("upstream closed early"));
        },
      },
    };
    if (isHttps) opts.servername = upstreamHost;
    if (proxyUrl) opts.proxy = { type: "http", url: proxyUrl };
    try {
      socket = Bun.connect(opts);
    } catch {
      settle(new Response("Bad Gateway", { status: 502 }));
    }
  });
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

console.log("relay :" + port + " -> " + upstreamStr);