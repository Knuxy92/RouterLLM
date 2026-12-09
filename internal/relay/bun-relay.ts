const UPSTREAM_DEFAULT = "https://opencode.ai";

// args: --port <n> --upstream <origin>   (both required; spawned by RouterLLM)
let port = 9999;
let upstream = UPSTREAM_DEFAULT;
const argv = process.argv.slice(2);
for (let i = 0; i < argv.length; i++) {
  if (argv[i] === "--port") port = Number(argv[++i]);
  if (argv[i] === "--upstream") upstream = argv[++i];
}

// /health lets the parent confirm the child is actually serving before it
// rewrites any provider base_url.
Bun.serve({
  hostname: "127.0.0.1",
  port,
  async fetch(req) {
    const url = new URL(req.url);
    if (url.pathname === "/health") return new Response("ok");

    // Forward verbatim: same path, query, headers and streaming body — only
    // the transport (TLS stack) and origin change.
    const upstreamUrl = upstream + url.pathname + url.search;
    const headers = new Headers(req.headers);
    headers.delete("host");
    headers.delete("content-length");

    // Bun 1.3.14 through HTTPS_PROXY resets a streamed request body
    // (ECONNRESET after 15s) while a buffered body forwards fine. The relay
    // exists to tunnel TLS, not to stream uploads, so buffer instead.
    const hasBody = req.method !== "GET" && req.method !== "HEAD";
    const body = hasBody && req.body ? await req.arrayBuffer() : undefined;
    return fetch(upstreamUrl, {
      method: req.method,
      headers,
      body,
    });
  },
});

console.log(`relay :${port} -> ${upstream}`);
