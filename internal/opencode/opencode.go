package opencode

import (
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"net/http"
)

const UserAgent = "opencode/latest/2.3.2/cli"

// requiredExecuteToolJSON is the Code Mode execute tool definition captured
// from the real Rune CLI (v0.0.0-dev-1441). The gateway's structural gate
// checks the tool schema itself: placeholder edit/read/shell/write definitions
// or a rep-tool {"tool","arguments"} execute draw a soft 429
// FreeUsageLimitError, while this exact definition passes.
//
//go:embed required_execute_tool.json
var requiredExecuteToolJSON []byte

const requiredExecuteToolName = "execute"

// RequiredToolNames is the reserved-name set: a client tool colliding with one
// of these is renamed for the upstream call and mapped back on the response.
func RequiredToolNames() []string {
	return []string{requiredExecuteToolName}
}

// RequiredTools returns fresh, independent copies of the gateway-required
// tool definitions. Re-decoding each call keeps callers free to mutate the
// returned maps without leaking state between requests.
func RequiredTools() []map[string]any {
	var tool map[string]any
	if err := json.Unmarshal(requiredExecuteToolJSON, &tool); err != nil {
		panic("opencode: invalid required execute tool definition: " + err.Error())
	}

	return []map[string]any{tool}
}

// NewSessionID returns the session header value. The gateway validates its
// shape, so it comes from newIdentifier rather than random hex.
func NewSessionID() string {
	return newIdentifier("ses_")
}

// NewRequestID returns the per-attempt header value, same shape as the session.
func NewRequestID() string {
	return newIdentifier("msg_")
}

// newTraceIDs returns a fresh (traceID, spanID, parentID) triple as 32- and
// 16-hex W3C trace identifiers — one trace per upstream attempt, as the CLI
// emits on the wire.
func newTraceIDs() (string, string, string) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	span := make([]byte, 8)
	if _, err := rand.Read(span); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	parent := make([]byte, 8)
	if _, err := rand.Read(parent); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}

	return hex.EncodeToString(buf), hex.EncodeToString(span), hex.EncodeToString(parent)
}

func SetHeaders(header http.Header, sessionID, requestID, orgID string) {
	header.Set("User-Agent", UserAgent)
	header.Set("Accept", "text/event-stream")
	header.Set("x-opencode-session", sessionID)
	// Alternate spellings of the session header seen on the wire; the
	// gateway keys off whichever it knows and ignores the rest.
	header.Set("x-session-id", sessionID)
	header.Set("x-opencode-session-id", sessionID)
	header.Set("x-session-affinity", sessionID)
	header.Set("x-opencode-request", requestID)
	header.Set("x-opencode-project", "global")
	header.Set("x-opencode-client", "cli")
	// The CLI rides a fresh W3C trace per request: a four-segment b3 with a
	// parent span and a root traceparent (mirrors the captured wire format).
	traceID, spanID, parentID := newTraceIDs()
	header.Set("b3", traceID+"-"+spanID+"-1-"+parentID)
	header.Set("traceparent", "00-"+traceID+"-"+spanID+"-01")
	// The Console client attaches the serving account's org only when the
	// account belongs to one; the gateway behaves the same without it.
	if orgID != "" {
		header.Set("x-opencode-org-id", orgID)
	}
}
