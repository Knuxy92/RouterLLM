package services

// opencodeAnonKey is the credential the anonymous attempt carries: the
// placeholder token the official CLI sends when signed out (its provider
// plugin sets apiKey "public"). It doubles as the pseudo-key so the
// anonymous attempt flows through the key-facing helpers — logs, telemetry,
// pool guards — with an account store that has no entries.
//
// There is deliberately no local cooldown gate for anonymous traffic: every
// request runs one anonymous attempt first, and the gateway's response to
// that very attempt decides (serve, or refuse and — in bolt mode — fall
// through to the login pool for that request). A refusal is never cached,
// so a reset quota bucket or a fixed request shape is picked up on the
// next request instead of after a cooldown window; the cost is one
// refused upstream attempt per request while the limit lasts.
const opencodeAnonKey = "public"
