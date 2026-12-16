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
// from the real Rune CLI. The gateway structural gate checks for a real
// execute definition; bodies without one draw a soft 429.
//
//go:embed required_execute_tool.json
var requiredExecuteToolJSON []byte

// RequiredTools returns a fresh copy of the gateway-required execute tool
// definition. Re-decoding each call keeps callers free to mutate the
// returned maps without leaking state between requests.
func RequiredTools() []map[string]any {
	var tool map[string]any
	if err := json.Unmarshal(requiredExecuteToolJSON, &tool); err != nil {
		panic("opencode: invalid required execute tool definition: " + err.Error())
	}

	return []map[string]any{tool}
}

// cliToolsJSON holds the CLI's own tool definitions captured from a real
// session, used to recognize genuine client tools that keep their names.
//
//go:embed cli_tools.json
var cliToolsJSON []byte

// CLIDefinitions returns the captured CLI tool definitions keyed by
// lowercase tool name, fresh maps each call.
func CLIDefinitions() map[string]map[string]any {
	var tools []map[string]any
	if err := json.Unmarshal(cliToolsJSON, &tools); err != nil {
		panic("opencode: invalid captured CLI tool definitions: " + err.Error())
	}
	out := make(map[string]map[string]any, len(tools))
	for _, t := range tools {
		if fn, ok := t["function"].(map[string]any); ok {
			if name, _ := fn["name"].(string); name != "" {
				out[strings.ToLower(name)] = fn
			}
		}
	}

	return out
}

// RequiredToolNames returns the reserved CLI tool names (lowercase).
func RequiredToolNames() []string {
	defs := CLIDefinitions()
	names := make([]string, 0, len(defs))
	for name := range defs {
		names = append(names, name)
	}

	return names
}

// NewSessionID returns the session header value. The gateway validates its
// shape, so it comes from newIdentifier rather than random hex.
func NewSessionID() string {
	return newIdentifier("ses_")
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

func SetHeaders(header http.Header, sessionID, orgID string) {
	SetHeadersIdentity(header, sessionID, orgID, ClientIdentity{})
}

func SetHeadersIdentity(header http.Header, sessionID, orgID string, identity ClientIdentity) {
	ua := identity.UserAgent
	if ua == "" {
		ua = UserAgent
	}
	header.Set("User-Agent", ua)
	header.Set("Accept", "*/*")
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
