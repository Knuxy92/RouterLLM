package services

// opencodeAnonKey is the credential the anonymous attempt carries: the
// placeholder token the official CLI sends when signed out (its provider
// plugin sets apiKey "public"). It doubles as the pseudo-key so the
// anonymous attempt flows through the key-facing helpers — logs, telemetry,
// pool guards — with an account store that has no entries.
//
// There is deliberately no local cooldown gate for anonymous traffic: every
// request runs one anonymous attempt first, and the gateway's response to
// that very attempt decides (serve, or refuse and — in bolt mode with a
// live pool — fall through to the login pool for that request). A refusal
// is never cached between requests. Within a request, a free-tier limit
// refusal waits the gateway's Retry-After and retries the same credential
// (see the opencode 429 branch in proxy_forward.go), so a reset bucket is
// picked up by the request that is already waiting instead of failing it.
const opencodeAnonKey = "public"
