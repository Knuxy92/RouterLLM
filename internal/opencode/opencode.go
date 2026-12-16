package opencode

import (
	"crypto/rand"
	"crypto/sha1"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
)

const UserAgent = "opencode/latest/2.4.5/cli"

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

// Identity carries client-supplied request identity (User-Agent,
// x-opencode-client, x-opencode-project) captured from a genuine OpenCode
// client. Empty fields fall back to the synthesized CLI defaults, so
// requests from a real client keep the exact identity it sent instead of
// the placeholder values the gateway meters more harshly.
type ClientIdentity struct {
	UserAgent       string
	Client          string
	Project         string
	Accept          string
	SessionAffinity string
	ParentSessionID string
}

func SetHeaders(header http.Header, sessionID, requestID, orgID string) {
	SetHeadersIdentity(header, sessionID, requestID, orgID, ClientIdentity{})
}

func SetHeadersIdentity(header http.Header, sessionID, requestID, orgID string, identity ClientIdentity) {
	ua := identity.UserAgent
	if ua == "" {
		ua = UserAgent
	}
	header.Set("User-Agent", ua)
	accept := identity.Accept
	if accept == "" {
		accept = "text/event-stream"
	}
	header.Set("Accept", accept)
	affinity := identity.SessionAffinity
	if !strings.HasPrefix(affinity, "ses_") {
		affinity = sessionID
	}
	// x-session-affinity is the root session (parent ?? fork source ?? own
	// id, per upstream SessionAffinity.get); x-opencode-session-id carries
	// the possibly-child session. Alternate spellings mirror the wire.
	header.Set("x-opencode-session", affinity)
	header.Set("x-session-id", affinity)
	header.Set("x-opencode-session-id", sessionID)
	header.Set("x-session-affinity", affinity)
	if identity.ParentSessionID != "" {
		header.Set("x-opencode-parent-session-id", identity.ParentSessionID)
	}
	header.Set("x-opencode-request", requestID)
	project := identity.Project
	if project == "" {
		// The gateway validates the project shape (40 hex, as the real
		// client sends); the old "global" fallback drew a soft 429 in
		// live tests (2026-12-16). Derive a stable well-formed value
		// from the session id instead.
		sum := sha1.Sum([]byte(sessionID))
		project = hex.EncodeToString(sum[:])
	}
	header.Set("x-opencode-project", project)
	client := identity.Client
	if client == "" {
		client = "cli"
	}
	header.Set("x-opencode-client", client)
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
