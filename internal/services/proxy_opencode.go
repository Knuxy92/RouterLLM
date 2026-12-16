package services

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"routerllm/internal/adapter"
	"routerllm/internal/opencode"
	"routerllm/internal/provider"
)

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
// openCodeReservedTools holds the CLI tool names the gateway reserves;
// client tools using them (case-insensitively) are renamed per request
// unless their definition matches the captured CLI definition.
var openCodeReservedTools = func() map[string]bool {
	reserved := make(map[string]bool)
	for _, name := range opencode.RequiredToolNames() {
		reserved[name] = true
	}

	return reserved
}()

func (p *Proxy) translateOpenCodeRoute(route provider.Route, path string, routeBody map[string]any) (map[string]string, []byte, string, error) {
	p.ensureOpenCodeHarness(routeBody)
	if path == "/v1/responses" {
		reverse := renameReservedResponsesNames(routeBody, openCodeReservedTools)
		ensureOpenCodeExecuteResponses(routeBody)
		routeBody["stream"] = true
		routeBody["model"] = route.ModelName
		reqBody, err := json.Marshal(routeBody)

		return reverse, reqBody, path, err
	}

	reverse := renameReservedToolNames(routeBody, openCodeReservedTools)
	ensureOpenCodeExecute(routeBody)
	if notice := fillReasoningDefaults(routeBody, route.Defaults); notice != "" {
		p.log.Printf("route %s/%s: %s — ignored", route.ModelName, route.Provider.Name, notice)
	}
	routeBody["stream"] = true
	reqBody, reqPath, err := adapter.TranslateResponsesRequest(routeBody, route.ModelName)

	return reverse, reqBody, reqPath, err
}

// openCodeReservedTools holds the tool names the OpenCode gateway injects
// itself; client tools using them are renamed per request.

// openCodeResponsesTools returns the required tools in the flat Responses
// shape, fresh maps each call.

// openCodeAnthropicTools returns the required tools in the Anthropic
// definition shape, fresh maps each call.

// openCodeMinMaxTokens is the gateway's floor: max token caps below it are
// rejected with "The number must be `>= 16`" (the admin test panel's clamp
// happily lets 1-15 through).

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
	if sessionID == "" && identity.SessionAffinity == "" {
		// Identity-less clients (custom Go agents) share one stable,
		// already-registered session/project pair when configured: a fresh
		// synthetic session per send passes for small bodies but the
		// gateway soft-rejects it for long-history bodies (matrix-tested
		// 2026-12-16: same long body 200 with the capture pair, 429 with
		// fresh ids), while the registered pair passes at any size.
		if aff := strings.TrimSpace(os.Getenv("OPENCODE_SYNTHETIC_AFFINITY")); strings.HasPrefix(aff, "ses_") {
			sessionID = aff
			identity.SessionAffinity = aff
			if identity.Project == "" {
				identity.Project = strings.TrimSpace(os.Getenv("OPENCODE_SYNTHETIC_PROJECT"))
			}
		}
	}
	return sessionID, identity
}
