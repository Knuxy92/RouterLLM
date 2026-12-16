package services

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"routerllm/internal/adapter"
	"routerllm/internal/opencode"
	"routerllm/internal/provider"
)

// openCodeTokenKeys lists the token-cap fields the OpenCode gateway floor
// applies to, across every inbound dialect.
var openCodeTokenKeys = []string{"max_tokens", "max_completion_tokens", "max_output_tokens"}

// opencodeBindingKey is the server/org pair a pool key was first seen with.
// The pool keys are the original refresh tokens, but rotation re-files them
// under new strings — the proxy remembers the first binding so per-request
// store lookups keep working after the first rotation.
type opencodeBindingKey struct {
	server string
	orgID  string
}

// opencodeAccessToken mints (or reuses) the Console access token backing one
// account refresh token. Each account may point at its own Console server, so
// managers are keyed by server URL the way cline managers are keyed by base
// URL. The refresh token itself — not the short-lived access token — is the
// key-pool key, so cooldown state stays stable across rotations.
func (p *Proxy) opencodeAccessToken(ctx context.Context, server, refreshToken string, force bool) (string, error) {
	if server == "" {
		server = opencode.DefaultServer()
	}

	p.opencodeMu.Lock()
	manager, ok := p.opencodeManagers[server]
	if !ok {
		store, err := opencode.LoadAccountStore(opencode.DefaultAccountsPath())
		if err != nil {
			p.log.Printf("opencode accounts unavailable: %v", err)
			store = nil
		}
		manager = opencode.NewManager(&opencode.Client{HTTPClient: p.client, Server: server}, store)
		p.opencodeManagers[server] = manager
	}
	p.opencodeMu.Unlock()

	return manager.AccessToken(ctx, refreshToken, force)
}

// opencodeServerOrg resolves the Console server and org id for the account
// holding refreshToken. Both fall back to empty (server then defaults inside
// opencodeAccessToken, org then omits the header) when the store is missing.
// After the first rotation the file no longer contains the original refresh
// token, so the sticky map remembers the server/org pair that the first
// lookup returned.
func (p *Proxy) opencodeServerOrg(refreshToken string) (server, orgID string) {
	p.opencodeMu.Lock()
	if bound, ok := p.opencodeBinding[refreshToken]; ok {
		p.opencodeMu.Unlock()

		return bound.server, bound.orgID
	}
	p.opencodeMu.Unlock()

	store, err := opencode.LoadAccountStore(opencode.DefaultAccountsPath())
	if err != nil {
		return "", ""
	}

	server, orgID = store.Server(refreshToken), store.OrgID(refreshToken)
	if server != "" || orgID != "" {
		p.opencodeMu.Lock()
		if p.opencodeBinding == nil {
			p.opencodeBinding = make(map[string]opencodeBindingKey)
		}
		if _, ok := p.opencodeBinding[refreshToken]; !ok {
			p.opencodeBinding[refreshToken] = opencodeBindingKey{server: server, orgID: orgID}
		}
		p.opencodeMu.Unlock()
	}

	return server, orgID
}

// pruneOpencodeManagers drops per-server Console managers once no account in
// the store points at that server anymore. The store is the source of truth
// for live servers because accounts — not provider blocks — own the server
// URL. The proxy already holds the provider registry, so a manager keyed by
// an account server survives exactly while at least one opencode provider is
// configured; without any opencode provider every manager is dropped.
func (p *Proxy) pruneOpencodeManagers(reg *provider.Registry) {
	keep := false
	for _, pc := range reg.ProviderConfigs() {
		if pc.Style == "opencode" && !pc.Disabled {
			keep = true
			break
		}
	}

	p.opencodeMu.Lock()
	defer p.opencodeMu.Unlock()

	if !keep {
		p.opencodeManagers = make(map[string]*opencode.Manager)
	}
}

// translateOpenCodeRoute builds the outbound request for style: opencode legs
// whose dialect is responses (stylecall: responses — chat is the default).
// The gateway rejects requests without its own tool set, so the required tools
// are injected and client tools whose names collide with them are renamed
// (restored on the way back).
func (p *Proxy) translateOpenCodeRoute(route provider.Route, path string, routeBody map[string]any, forbidToolUse bool) (map[string]string, []byte, string, error) {
	if path == "/v1/responses" {
		applyLegacyDefaults(routeBody, route.Defaults)
		reverse := renameReservedResponsesNames(routeBody, openCodeReservedTools)
		injectMissingResponsesTools(routeBody, openCodeResponsesTools())
		if forbidToolUse {
			// Keep the tools key — deleting it draws the gateway's soft 429
			// FreeUsageLimitError — and pass the "none" choice through instead.
			routeBody["tool_choice"] = "none"
		}
		routeBody["model"] = route.ModelName

		reqBody, err := json.Marshal(routeBody)

		return reverse, reqBody, path, err
	}

	canonicalizeReasoning(routeBody, route.Defaults)
	reverse := renameReservedToolNames(routeBody, openCodeReservedTools)
	injectMissingTools(routeBody, opencode.RequiredTools())
	if forbidToolUse {
		// Same rule: the tools stay, the "none" choice passes through.
		routeBody["tool_choice"] = "none"
	}
	routeBody["model"] = route.ModelName

	reqBody, reqPath, err := adapter.TranslateResponsesRequest(routeBody, route.ModelName)

	return reverse, reqBody, reqPath, err
}

// clientForbidsToolUse reports whether the client sent tool_choice "none".
func clientForbidsToolUse(routeBody map[string]any) bool {
	choice, ok := routeBody["tool_choice"].(string)

	return ok && choice == "none"
}

// forceAutoToolChoice rewrites the tool_choice values the OpenCode gateway
// rejects — everything except "auto" and "none", both of which pass through.
// It returns a description of what it replaced for the log line, or an empty
// string when nothing needed rewriting.
func forceAutoToolChoice(routeBody map[string]any) string {
	choice, ok := routeBody["tool_choice"]
	if !ok {
		return ""
	}
	if text, isText := choice.(string); isText && (text == "auto" || text == "none") {
		return ""
	}

	routeBody["tool_choice"] = "auto"

	return fmt.Sprintf("%v", choice)
}

// openCodeReservedTools holds the tool names the OpenCode gateway injects
// itself; client tools using them are renamed per request.
var openCodeReservedTools = func() map[string]bool {
	reserved := make(map[string]bool)
	for _, name := range opencode.RequiredToolNames() {
		reserved[name] = true
	}

	return reserved
}()

// openCodeResponsesTools returns the required tools in the flat Responses
// shape, fresh maps each call.
func openCodeResponsesTools() []map[string]any {
	chat := opencode.RequiredTools()
	flat := make([]map[string]any, 0, len(chat))
	for _, entry := range chat {
		if tool, ok := chatToolToResponsesTool(entry); ok {
			flat = append(flat, tool)
		}
	}

	return flat
}

// openCodeAnthropicTools returns the required tools in the Anthropic
// definition shape, fresh maps each call.
func openCodeAnthropicTools() []map[string]any {
	chat := opencode.RequiredTools()
	anthropic := make([]map[string]any, 0, len(chat))
	for _, entry := range chat {
		if tool, ok := chatToolToAnthropicTool(entry); ok {
			anthropic = append(anthropic, tool)
		}
	}

	return anthropic
}

// openCodeMinMaxTokens is the gateway's floor: max token caps below it are
// rejected with "The number must be `>= 16`" (the admin test panel's clamp
// happily lets 1-15 through).
const openCodeMinMaxTokens = 16

// clampOpenCodeMaxTokens raises any present token-cap key to the gateway floor.
func clampOpenCodeMaxTokens(body map[string]any, keys ...string) {
	for _, key := range keys {
		if v, ok := body[key].(float64); ok && v < openCodeMinMaxTokens {
			body[key] = float64(openCodeMinMaxTokens)
		}
	}
}

// clientOpenCodeIdentity extracts the genuine client's session and
// identity headers from the inbound request. A real OpenCode client sends
// a stable ses_ session id, its 40-hex project id, its own User-Agent and
// x-opencode-client ("desktop" for the Rune app, "cli" for the CLI);
// forwarding those verbatim keeps the upstream request indistinguishable
// from a direct CLI call. Anything missing or malformed falls back to a
// freshly generated session and the synthesized defaults in SetHeaders.
func clientOpenCodeIdentity(r *http.Request) (string, opencode.ClientIdentity) {
	sessionID := ""
	for _, key := range []string{"X-Opencode-Session-Id", "X-Opencode-Session", "X-Session-Id"} {
		if v := strings.TrimSpace(r.Header.Get(key)); strings.HasPrefix(v, "ses_") {
			sessionID = v
			break
		}
	}
	identity := opencode.ClientIdentity{
		Client:  strings.TrimSpace(r.Header.Get("X-Opencode-Client")),
		Project: strings.TrimSpace(r.Header.Get("X-Opencode-Project")),
		Accept:  strings.TrimSpace(r.Header.Get("Accept")),
	}
	if sessionID != "" {
		// Genuine OpenCode clients identify themselves with a ses_ session
		// header and their real UA. Identity-less callers (Go/curl/Python
		// SDKs) must not forward their own User-Agent: the gateway soft-
		// rejects non-opencode UAs with a 429 on every egress bucket
		// (replayed live: Go-http-client/1.1 -> 429 loop, opencode UA -> 200).
		// Leaving it empty makes SetHeadersIdentity fall back to the OpenCode UA.
		identity.UserAgent = strings.TrimSpace(r.UserAgent())
	}

	for _, key := range []string{"X-Session-Affinity", "X-Opencode-Session", "X-Session-Id"} {
		if v := strings.TrimSpace(r.Header.Get(key)); strings.HasPrefix(v, "ses_") {
			identity.SessionAffinity = v
			break
		}
	}
	if v := strings.TrimSpace(r.Header.Get("X-Opencode-Parent-Session-Id")); strings.HasPrefix(v, "ses_") {
		identity.ParentSessionID = v
	}
	if identity.Project == "" {
		// Identity-less clients: use the operator-configured synthetic project
		// (OPENCODE_SYNTHETIC_PROJECT). With it set, genuineOpenCodeClient
		// treats the request as native-shaped and the caller mints a fresh
		// session per send — pinning one session exhausts its quota within a
		// single request (429 in ~475ms), while a fresh one registers on its
		// first call.
		identity.Project = strings.TrimSpace(os.Getenv("OPENCODE_SYNTHETIC_PROJECT"))
	}

	return sessionID, identity
}

// genuineOpenCodeClient reports whether the inbound request carries a
// genuine OpenCode client's identity: a stable ses_ session id and a
// project id. Such clients already speak the gateway's native shape
// (system prompt, tools, affinity), so their bodies pass through without
// reshaping; reshaped first requests cannot register a fresh session
// affinity with the gateway and draw a soft 429 on every egress bucket.
func genuineOpenCodeClient(r *http.Request) bool {
	sessionID, identity := clientOpenCodeIdentity(r)
	if sessionID != "" && identity.Project != "" {
		return true
	}
	return sessionID == "" && strings.TrimSpace(os.Getenv("OPENCODE_SYNTHETIC_PROJECT")) != ""
}

// openCodeFreeLimitDefaultWait paces free-limit retries when the gateway
// sends no usable Retry-After. Real 429s observed live carry ~3600-4300s;
// the default only governs header-less (e.g. synthetic) responses.
const openCodeFreeLimitDefaultWait = time.Minute

// openCodeRetryWait reads the gateway's Retry-After (delta-seconds or
// HTTP-date) verbatim — deliberately unclamped, unlike the Kilo policy: the
// free-tier window is on the order of an hour, and sleeping less than the
// advertised window only buys another refused attempt. A missing,
// unparseable, or non-positive header falls back to the default wait.
func openCodeRetryWait(header http.Header) time.Duration {
	if header != nil {
		if value := strings.TrimSpace(header.Get("Retry-After")); value != "" {
			if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 {
				return time.Duration(seconds) * time.Second
			}
			if when, err := http.ParseTime(value); err == nil {
				if wait := time.Until(when); wait > 0 {
					return wait
				}
			}
		}
	}

	return openCodeFreeLimitDefaultWait
}

func mergeToolNameRestore(dst, src map[string]string) map[string]string {
	if len(src) == 0 {
		return dst
	}
	if len(dst) == 0 {
		return src
	}
	for k, v := range src {
		if _, ok := dst[k]; !ok {
			dst[k] = v
		}
	}

	return dst
}
