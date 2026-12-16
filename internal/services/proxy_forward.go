package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"routerllm/internal/adapter"
	"routerllm/internal/audit"
	"routerllm/internal/cline"
	"routerllm/internal/codex"
	"routerllm/internal/kilo"
	"routerllm/internal/model"
	"routerllm/internal/opencode"
	"routerllm/internal/provider"
	"routerllm/internal/settings"
	"routerllm/internal/telemetry"
	"routerllm/internal/util"
	"routerllm/internal/workbuddy"
)

const (
	googleAPIKeyHeader = "x-goog-api-key"
)

var (
	errTooManyTools     = errors.New("too many tools")
	errModelNotFound    = errors.New("model not found")
	errRequestCancelled = errors.New("request cancelled")

	// ErrModelOverloaded marks exhaustion of every route leg. The wrapped
	// detail (provider, status) stays in logs and telemetry; the client
	// funnel maps this sentinel to a generic 503.
	ErrModelOverloaded = errors.New("model overloaded")
)

var deadStatuses = map[int]bool{
	401: true, 402: true, 403: true,
}

var transientStatuses = map[int]bool{
	408: true, 429: true, 500: true, 502: true, 503: true, 504: true,
}

type upstreamCall struct {
	method      string
	path        string
	body        []byte
	contentType string
	sessionID   string
}

func (p *Proxy) Forward(path string, w http.ResponseWriter, r *http.Request) {
	p.forward(path, w, r, p.forceStream.Load())
}

// ForwardRaw does routing, default injection, and upstream call.
// Returns the upstream *http.Response even for non-2xx — the caller must check
// resp.StatusCode. The caller MUST close resp.Body when non-nil.
// Returns (resp, route, nil) when any upstream responds (even non-2xx).
// Returns (nil, nil, error) for pre-request failures (model not found,
// keys exhausted, cancelled).
func (p *Proxy) ForwardRaw(path string, r *http.Request, body map[string]any) (*http.Response, *provider.Route, map[string]string, error) {
	genuine := genuineOpenCodeClient(r)
	if !genuine {
		p.injectSystemPrompt(body)
	}

	modelName, _ := body["model"].(string)

	// The request as the router settled on it: an /v1/messages body has been
	// translated to chat shape by the handler before this point, so this is the
	// first version the rest of the pipeline speaks.
	if e := audit.FromContext(r.Context()).Add(audit.PhaseServerReq); e != nil {
		e.Method = r.Method
		e.URL = path
		e.Model = modelName
		e.Headers = audit.RedactHeaders(r.Header)
		if encoded, err := json.MarshalIndent(body, "", "  "); err == nil {
			_, _ = e.Write(encoded)
		}
		audit.FromContext(r.Context()).Emit(e)
	}

	routes := p.registry.Load().Routes(modelName)
	if len(routes) == 0 {
		return nil, nil, nil, fmt.Errorf("%w: %q", errModelNotFound, modelName)
	}

	if path != "/v1/chat/completions" {
		var filtered []provider.Route
		for _, r := range routes {
			if d := r.Dialect(); d == "openai" || d == "responses" {
				filtered = append(filtered, r)
			}
		}
		routes = filtered
		if len(routes) == 0 {
			return nil, nil, nil, fmt.Errorf("%w for %s: %q", errModelNotFound, path, modelName)
		}
	}

	if p.debug {
		p.log.Printf("%s model=%s routes=%d request_id=%s", path, modelName, len(routes), requestID(r))
	}

	started := time.Now()
	trace := traceFromContext(r.Context())
	var attempts []telemetry.Attempt

	var lastResp *http.Response
	var lastRoute *provider.Route
	var lastRestore map[string]string
	var lastErr error

	for _, route := range routes {
		pv := route.Provider
		routeBody := cloneBody(body)

		reqBody, reqPath, sessionID, toolNameRestore, err := p.translateRoute(pv, route, path, routeBody, genuine)
		if err != nil {
			if !errors.Is(err, errTooManyTools) {
				err = fmt.Errorf("failed to encode body for %s: %w", pv.Name, err)
			}
			lastErr = err
			attempts = append(attempts, telemetry.Attempt{Provider: pv.Name, Model: route.ModelName, Status: 0, Note: "encode error"})
			continue
		}

		resp, status, errBody, served := p.tryKeys(pv, upstreamCall{
			method:      http.MethodPost,
			path:        reqPath,
			body:        reqBody,
			contentType: "application/json",
			sessionID:   sessionID,
		}, r)
		if served {
			if lastResp != nil {
				lastResp.Body.Close()
			}
			return nil, nil, nil, errRequestCancelled
		}
		if resp == nil {
			p.logErr(fmt.Sprintf("all keys exhausted for %s via %s", modelName, pv.Name), status, errBody)
			lastErr = fmt.Errorf("%w: all keys exhausted for %s via %s (status=%d)", ErrModelOverloaded, modelName, pv.Name, status)
			attempt := telemetry.Attempt{Provider: pv.Name, Model: route.ModelName, Status: status, Note: "all keys exhausted", RespBody: telemetry.ClampBody(errBody, telemetry.RespBodyCap())}
			if trace != nil && attempt.RespBody != "" {
				trace.setLastBody(attempt.RespBody)
			}
			attempts = append(attempts, attempt)
			continue
		}

		if resp.StatusCode != http.StatusOK {
			eb := ReadErrorBody(resp.Body)
			resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(eb))
			if lastResp != nil {
				lastResp.Body.Close()
			}
			lastResp = resp
			lastRoute = &route
			lastRestore = toolNameRestore
			p.logResp(fmt.Sprintf("upstream %s returned non-200", pv.Name), resp, eb)
			lastErr = fmt.Errorf("upstream %s returned status %d: %s", pv.Name, resp.StatusCode, briefBody(eb))
			attempt := telemetry.Attempt{Provider: pv.Name, Model: route.ModelName, Status: resp.StatusCode, LatencyMS: time.Since(started).Milliseconds(), Note: "non-200", RespBody: telemetry.ClampBody(eb, telemetry.RespBodyCap())}
			if trace != nil && attempt.RespBody != "" {
				trace.setLastBody(attempt.RespBody)
			}
			attempts = append(attempts, attempt)
			continue
		}

		if lastResp != nil {
			lastResp.Body.Close()
		}
		if p.debug {
			p.log.Printf("serving %s via provider=%s upstream_model=%s dialect=%s reasoning=[%s]: %s request_id=%s", path, pv.Name, route.ModelName, route.Dialect(), reasoningSummary(routeBody), respSummary(resp), requestID(r))
		}

		if trace != nil {
			trace.setServed(pv.Name, route.ModelName, maskKey(servedKey(resp, pv)))
			trace.attempts = attempts
		}
		resp.Body = telemetry.Watch(resp.Body)
		if trace != nil {
			trace.ttftMS = time.Since(started).Milliseconds()
		}
		return resp, &route, toolNameRestore, nil
	}

	if trace != nil {
		trace.attempts = attempts
	}
	if lastResp != nil {
		return lastResp, lastRoute, lastRestore, lastErr
	}
	return nil, nil, nil, lastErr
}

// translateRoute builds the outbound body and request path for one route leg:
// it folds the route defaults and the provider's reasoning dialect into
// routeBody (mutated in place) and translates it into the leg's wire dialect
// (the explicit stylecall when set, otherwise the provider style's native
// dialect). Shared by ForwardRaw and the admin test runner. The returned
// reverse map restores sanitized tool names on the way back; it is nil when the
// leg leaves tool names untouched.
func (p *Proxy) translateRoute(pv *provider.Provider, route provider.Route, path string, routeBody map[string]any, genuine bool) (reqBody []byte, reqPath string, sessionID string, toolNameRestore map[string]string, err error) {
	if dedupe := route.DedupeTools || p.dedupeTools.Load(); !genuine && (dedupe || route.SanitizeToolNames) {
		restore, dropped := processToolNames(routeBody, dedupe, route.SanitizeToolNames)
		if dropped > 0 {
			p.log.Printf("route %s/%s: dropped %d duplicate tool definition(s)", route.ModelName, pv.Name, dropped)
		}
		if route.SanitizeToolNames {
			toolNameRestore = restore
		}
	}

	if !genuine && (route.ClampToolSchemas || p.clampTools.Load()) {
		budget := p.schemaDepthBudget()
		if clamped := clampToolSchemaDepths(routeBody, budget); len(clamped) > 0 {
			p.log.Printf("route %s/%s: flattened %d tool schema(s) deeper than %d levels: %s", route.ModelName, pv.Name, len(clamped), budget, describeClampedTools(clamped))
		}
	}

	// The alysis gateway enforces OpenAI's tool cap regardless of which dialect
	// the leg is emitted in, so the guard runs before the dispatch.
	if pv.Style == "alysis" {
		limit := settings.Current().Limits.UpstreamTools
		if tools, ok := routeBody["tools"].([]any); ok && len(tools) > limit {
			return nil, "", "", nil, fmt.Errorf("%w: %d tools exceeds the alysis gateway limit of %d (provider %s) — disable some MCP servers or route the model elsewhere", errTooManyTools, len(tools), limit, pv.Name)
		}
	}

	// OpenCode legs dispatch per-leg on stylecall (the gateway serves chat,
	// responses and messages models), with the required-tool injection and
	// reserved-name rename applied on every dialect.
	if pv.Style == "opencode" {
		// The gateway rejects token caps below 16, which the admin test panel
		// happily lets through.
		clampOpenCodeMaxTokens(routeBody, openCodeTokenKeys...)

		// The gateway also checks the system prompt: only requests carrying
		// its harness prompt (an <env> block holding "Working directory:")
		// pass, so the captured harness prompt leads when configured.
		if !genuine {
			p.injectOpenCodeSystemPrompt(routeBody)
		}

		// The gateway accepts only "auto"; "none" is honoured further down, once
		// the required tool set has been injected.
		forbidToolUse := clientForbidsToolUse(routeBody)
		if replaced := forceAutoToolChoice(routeBody); replaced != "" {
			p.log.Printf("route %s/%s: tool_choice %s rewritten to auto — the gateway rejects every other value", route.ModelName, pv.Name, replaced)
		}
		switch route.Dialect() {
		case "chat":
			// Representative-tool mode collapses a large native tool surface
			// into a catalog + one execute call; a CLI-like request (its own
			// execute tool) passes through untouched.
			if !genuine && repToolsEnabled() && !bodyHasGenuineHarness(routeBody) {
				if collapsed, ok := collapseRepTools(routeBody); ok {
					p.log.Printf("route %s/%s: collapsed %d client tool(s) into the representative execute tool", route.ModelName, pv.Name, collapsed)
				}
			}
			if !genuine {
				restore := renameReservedToolNames(routeBody, openCodeReservedTools)
				toolNameRestore = mergeToolNameRestore(toolNameRestore, restore)
				injectMissingTools(routeBody, opencode.RequiredTools())
			}
			// tool_choice "none" passes through as the client sent it. Never
			// delete the tools key: a request without `tools` draws the
			// gateway's soft 429 FreeUsageLimitError instead of an answer.
			routeBody["model"] = route.ModelName
			if !genuine && pv.ReasoningStyle == "raw" {
				applyLegacyDefaults(routeBody, route.Defaults)
			} else if !genuine {
				if notice := canonicalizeReasoning(routeBody, route.Defaults); notice != "" {
					p.log.Printf("route %s/%s: %s — ignored", route.ModelName, pv.Name, notice)
				}
				applyReasoningDialect(routeBody, pv.ReasoningStyle)
			}
			p.injectStreamUsage(routeBody, path)
			reqBody, err = json.Marshal(routeBody)
			reqPath = "/v1/chat/completions"
		case "messages":
			canonicalizeReasoning(routeBody, route.Defaults)
			restore := renameReservedToolNames(routeBody, openCodeReservedTools)
			toolNameRestore = mergeToolNameRestore(toolNameRestore, restore)
			reqBody, reqPath, err = adapter.TranslateRequestWithResolver(routeBody, route.ModelName, p.mediaResolver(pv))
			if err != nil {
				return reqBody, reqPath, sessionID, toolNameRestore, err
			}

			var doc map[string]any
			if err := json.Unmarshal(reqBody, &doc); err != nil {
				return nil, "", "", toolNameRestore, err
			}
			// Client declarations were already renamed above, so converting
			// them cannot collide with the required tools injected here.
			if clientTools, ok := routeBody["tools"].([]any); ok {
				for _, entry := range clientTools {
					entryMap, ok := entry.(map[string]any)
					if !ok {
						continue
					}
					if tool, ok := chatToolToAnthropicTool(entryMap); ok {
						injectMissingAnthropicTools(doc, []map[string]any{tool})
					}
				}
			}
			injectMissingAnthropicTools(doc, openCodeAnthropicTools())
			// Same rule as the chat branch: the tools stay, the choice goes
			// none — deleting the tool surface trips the gateway's soft 429.
			if forbidToolUse {
				doc["tool_choice"] = map[string]any{"type": "none"}
			}
			reqBody, err = json.Marshal(doc)
		default: // responses
			restore, reqBytes, reqPath2, err2 := p.translateOpenCodeRoute(route, path, routeBody, forbidToolUse)
			toolNameRestore = mergeToolNameRestore(toolNameRestore, restore)

			return reqBytes, reqPath2, "", toolNameRestore, err2
		}

		return reqBody, reqPath, sessionID, toolNameRestore, err
	}

	switch route.Dialect() {
	case "messages":
		canonicalizeReasoning(routeBody, route.Defaults)
		reqBody, reqPath, err = adapter.TranslateRequestWithResolver(routeBody, route.ModelName, p.mediaResolver(pv))
	case "google":
		canonicalizeReasoning(routeBody, route.Defaults)
		reqBody, reqPath, err = adapter.TranslateGoogleRequestWithResolver(routeBody, route.ModelName, p.mediaResolverNoAuth(pv))
	case "cline":
		canonicalizeReasoning(routeBody, route.Defaults)
		delete(routeBody, "thinking_budget")
		delete(routeBody, "reasoning_exclude")
		routeBody["model"] = route.ModelName
		sessionID = cline.PrepareBody(routeBody)
		p.injectStreamUsage(routeBody, path)
		reqBody, err = json.Marshal(routeBody)
		reqPath = path
	case "workbuddy":
		reqBody, err = p.translateWorkbuddyRoute(route, routeBody)
		reqPath = workbuddy.ChatPath
	case "chat":
		routeBody["model"] = route.ModelName
		if pv.ReasoningStyle == "raw" {
			applyLegacyDefaults(routeBody, route.Defaults)
		} else {
			if notice := canonicalizeReasoning(routeBody, route.Defaults); notice != "" {
				p.log.Printf("route %s/%s: %s — ignored", route.ModelName, pv.Name, notice)
			}
			applyReasoningDialect(routeBody, pv.ReasoningStyle)
		}
		p.injectStreamUsage(routeBody, path)
		reqBody, err = json.Marshal(routeBody)
		reqPath = "/chat/completions"
	case "codex":
		canonicalizeReasoning(routeBody, route.Defaults)
		reqBody, reqPath, err = adapter.TranslateCodexRequest(routeBody, route.ModelName)
	case "responses":
		if path == "/v1/responses" {
			// Inbound is already Responses-shaped: passthrough with the
			// upstream model substituted.
			routeBody["model"] = route.ModelName
			applyLegacyDefaults(routeBody, route.Defaults)
			reqBody, err = json.Marshal(routeBody)
			reqPath = path
		} else {
			canonicalizeReasoning(routeBody, route.Defaults)
			reqBody, reqPath, err = adapter.TranslateResponsesRequest(routeBody, route.ModelName)
		}
	default:
		routeBody["model"] = route.ModelName
		if pv.ReasoningStyle == "raw" || path != "/v1/chat/completions" {
			applyLegacyDefaults(routeBody, route.Defaults)
		} else {
			if notice := canonicalizeReasoning(routeBody, route.Defaults); notice != "" {
				p.log.Printf("route %s/%s: %s — ignored", route.ModelName, pv.Name, notice)
			}
			applyReasoningDialect(routeBody, pv.ReasoningStyle)
		}
		p.injectStreamUsage(routeBody, path)
		reqBody, err = json.Marshal(routeBody)
		reqPath = path
	}

	return reqBody, reqPath, sessionID, toolNameRestore, err
}

// servedKey extracts the credential actually used from the completed request
// so telemetry can store its mask. The style decides which header carries it.
func servedKey(resp *http.Response, pv *provider.Provider) string {
	if resp.Request == nil {
		return ""
	}
	if pv.Style == "google" {
		return resp.Request.Header.Get(googleAPIKeyHeader)
	}
	if key := strings.TrimPrefix(resp.Request.Header.Get("Authorization"), "Bearer "); key != "" && key != resp.Request.Header.Get("Authorization") {
		return key
	}

	return resp.Request.Header.Get("x-api-key")
}

func requestID(r *http.Request) string {
	return r.Header.Get("X-Request-ID")
}

func (p *Proxy) forward(path string, w http.ResponseWriter, r *http.Request, forceStream bool) {
	r.Body = http.MaxBytesReader(w, r.Body, int64(settings.Current().Limits.RequestBodyBytes))
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		util.WriteError(w, http.StatusBadRequest, "invalid_request", "failed to read request body: "+err.Error())
		return
	}

	body, clientStream, err := parseAndForceStream(raw)
	if err != nil {
		util.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
		return
	}

	if path == "/v1/responses" {
		body["stream"] = clientStream
	}

	ctx, trace := WithRequestTrace(r.Context())
	r = r.WithContext(ctx)
	modelName, _ := body["model"].(string)
	reqID := requestID(r)

	resp, route, toolNameRestore, err := p.ForwardRaw(path, r, body)
	if resp != nil {
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			eb := ReadErrorBody(resp.Body)
			util.WriteUpstreamError(w, resp.StatusCode)
			p.recordTelemetry(trace.Event(modelName, reqID, resp.StatusCode, briefBody(eb), 0, telemetry.ClampBody(eb, telemetry.RespBodyCap())))
			return
		}

		d := route.Dialect()

		// Everything below writes the translator's own output: the upstream
		// dialect converted into the shape the client asked for. Recording it
		// here, under the router's writer, separates what the proxy produced
		// from what finally reaches the socket.
		if tr := audit.FromContext(r.Context()); tr != nil {
			e := tr.Add(audit.PhaseServerRep)
			e.Status = http.StatusOK
			e.Provider = route.Provider.Name
			e.Upstream = route.ModelName
			e.Dialect = d
			w = &auditWriter{ResponseWriter: w, entry: e}
			defer tr.Emit(e)
		}

		if forceStream && path == "/v1/chat/completions" {
			p.serveForceStream(resp, route.ModelName, d, w, toolNameRestore)
			p.recordTelemetry(trace.Event(modelName, reqID, http.StatusOK, "", traceTokens(resp), ""))
			return
		}

		switch d {
		case "codex":
			p.serveCodex(resp, clientStream, route.ModelName, w)
		case "messages":
			p.serveAnthropic(resp, clientStream, route.ModelName, w, toolNameRestore)
		case "google":
			p.serveGoogle(resp, clientStream, route.ModelName, w)
		case "responses":
			if path == "/v1/responses" {
				serveResponses(resp, clientStream, w, toolNameRestore)
			} else {
				p.serveResponsesAsChat(resp, clientStream, route.ModelName, w, toolNameRestore)
			}
		case "workbuddy":
			// The upstream streams reasoning one token per chunk; coalesce it
			// so clients render one think block per reasoning segment.
			coalescer := newReasoningCoalescer(w)
			upstreamErr := p.serveOpenAI(resp, clientStream, coalescer, toolNameRestore)
			coalescer.flushPending()
			if upstreamErr != "" {
				p.recordTelemetry(trace.Event(modelName, reqID, http.StatusBadGateway, briefBody([]byte(upstreamErr)), 0, telemetry.ClampBody([]byte(upstreamErr), telemetry.RespBodyCap())))
				return
			}
		default:
			if path == "/v1/responses" {
				serveResponses(resp, clientStream, w, toolNameRestore)
			} else if upstreamErr := p.serveOpenAI(resp, clientStream, w, toolNameRestore); upstreamErr != "" {
				p.recordTelemetry(trace.Event(modelName, reqID, http.StatusBadGateway, briefBody([]byte(upstreamErr)), 0, telemetry.ClampBody([]byte(upstreamErr), telemetry.RespBodyCap())))
				return
			}
		}
		p.recordTelemetry(trace.Event(modelName, reqID, http.StatusOK, "", traceTokens(resp), ""))
		return
	}

	if err != nil {
		if errors.Is(err, errModelNotFound) {
			util.WriteError(w, http.StatusNotFound, "model_not_found", err.Error())
			p.recordTelemetry(trace.Event(modelName, reqID, http.StatusNotFound, err.Error(), 0, ""))
		} else if errors.Is(err, errRequestCancelled) {
			return
		} else if errors.Is(err, errTooManyTools) {
			util.WriteError(w, http.StatusBadRequest, "invalid_request", "too many tools: reduce the number of tools or split the request")
			p.recordTelemetry(trace.Event(modelName, reqID, http.StatusBadRequest, err.Error(), 0, ""))
		} else if errors.Is(err, ErrModelOverloaded) {
			util.WriteOverloadedError(w)
			p.recordTelemetry(trace.Event(modelName, reqID, http.StatusServiceUnavailable, err.Error(), 0, trace.LastBody()))
		} else {
			util.WriteError(w, http.StatusBadGateway, "upstream_error", "service temporarily unavailable, please retry shortly")
			p.recordTelemetry(trace.Event(modelName, reqID, http.StatusBadGateway, err.Error(), 0, trace.LastBody()))
		}
		return
	}
}

// auditWriter mirrors what the translation layer writes into an audit entry,
// so server_rep shows the proxy's own output rather than the raw upstream bytes.
type auditWriter struct {
	http.ResponseWriter
	entry *audit.Entry
}

func (a *auditWriter) WriteHeader(status int) {
	a.entry.Status = status
	a.ResponseWriter.WriteHeader(status)
}

func (a *auditWriter) Write(p []byte) (int, error) {
	_, _ = a.entry.Write(p)

	return a.ResponseWriter.Write(p)
}

// Flush keeps SSE streaming through the wrapper instead of buffering on it.
func (a *auditWriter) Flush() {
	if flusher, ok := a.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// traceTokens reads the completion token count captured by the usage watcher,
// if one was attached to this response body.
func traceTokens(resp *http.Response) int {
	if watcher, ok := resp.Body.(*telemetry.Watcher); ok {
		return watcher.Tokens()
	}

	return 0
}

func parseAndForceStream(raw []byte) (map[string]any, bool, error) {
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, false, err
	}
	if body == nil {
		return nil, false, errors.New("body must be a JSON object")
	}

	clientStream, _ := body["stream"].(bool)
	body["stream"] = true
	return body, clientStream, nil
}

func cloneBody(body map[string]any) map[string]any {
	clone := make(map[string]any, len(body))
	for k, v := range body {
		clone[k] = v
	}
	return clone
}

// applyLegacyDefaults is the pre-normalization injection used by raw-mode
// openai-style providers and the /v1/responses passthrough: it writes the
// request defaults verbatim (including the Anthropic-shaped thinking block)
// without folding client dialects.
func applyLegacyDefaults(body map[string]any, defaults model.RequestDefaults) {
	if defaults.ReasoningEffort != "" {
		if _, ok := body["reasoning_effort"]; !ok {
			body["reasoning_effort"] = defaults.ReasoningEffort
		}
	}

	if defaults.EnableThinking != nil {
		if *defaults.EnableThinking {
			if _, ok := body["enable_thinking"]; !ok {
				body["thinking"] = map[string]any{
					"type": "enabled",
				}
			}
		} else {
			delete(body, "thinking")
			if _, ok := body["enable_thinking"]; !ok {
				body["enable_thinking"] = false
			}
			return
		}
	}

	if defaults.ThinkingBudget > 0 {
		if existing, ok := body["thinking"].(map[string]any); ok {
			if _, ok := existing["budget_tokens"]; !ok {
				existing["budget_tokens"] = defaults.ThinkingBudget
			}
		} else {
			body["thinking"] = map[string]any{
				"type":          "enabled",
				"budget_tokens": defaults.ThinkingBudget,
			}
		}
	}
}

// injectStreamUsage asks OpenAI-compatible upstreams for a final usage chunk
// so the telemetry watcher can sniff completion-token counts. A client-sent
// stream_options wins; anthropic/google dialects and /v1/responses never see
// the field, so they are left alone.
func (p *Proxy) injectStreamUsage(routeBody map[string]any, path string) {
	if !p.forceStreamUsage || path != "/v1/chat/completions" {
		return
	}
	if _, ok := routeBody["stream_options"]; ok {
		return
	}

	routeBody["stream_options"] = map[string]any{"include_usage": true}
}

func (p *Proxy) tryKeys(pv *provider.Provider, call upstreamCall, r *http.Request) (*http.Response, int, []byte, bool) {
	if pv.AuthMode == "none" {
		return p.tryKeyless(pv, call, r)
	}

	maxAttempts := pv.Keys.AliveCount()
	// Anonymous modes run one attempt on the placeholder credential ahead of
	// (or instead of) the pool, on every request — no local gate caches a
	// refusal, so the gateway decides each attempt afresh.
	anonAttempt := pv.OpencodeAnon()
	if anonAttempt {
		maxAttempts++
	}
	if maxAttempts == 0 {
		return nil, 0, nil, false
	}

	// Kilo keeps its own retry contract; other styles use the shared knob.
	isKilo := pv.Style == "kilo"
	maxRetries := settings.Current().Retry.Attempts
	if isKilo {
		maxRetries = kiloRetryAttempts
	}

	pv.RecordRequest()
	var lastStatus int
	var lastErrBody []byte
	// Egress hunting lives in the opencode 429 branch (proxy_opencode_hunt.go).

	// One user send keeps one OpenCode session across every key attempt and
	// retry — the native CLI never rotates the session mid-conversation.
	clientSessionID, clientIdentity := clientOpenCodeIdentity(r)
	opencodeSessionID := clientSessionID
	if opencodeSessionID == "" {
		opencodeSessionID = opencode.NewSessionID()
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		var key string
		if attempt == 0 && anonAttempt {
			key = opencodeAnonKey
		} else {
			next, ok := pv.Keys.Next()
			if !ok {
				break
			}
			key = next
		}
		forceRefresh := false
		refreshed := false
		// One user send keeps one turn id across its retries (official CLI
		// semantics: getEffectiveConversationRequestId).
		turnID := workbuddy.UUID7Hex()

		for retry := 0; retry < maxRetries; retry++ {
			req, err := http.NewRequestWithContext(r.Context(), call.method, pv.BaseURL+call.path+pv.Query, bytes.NewReader(call.body))
			if err != nil {
				safeErr := redactURLError(err)
				p.log.Printf("failed to build request for %s: %s", pv.Name, safeErr)
				lastStatus = http.StatusInternalServerError
				lastErrBody = []byte(safeErr)
				break
			}
			if p.forwardClientHeaders.Load() {
				copyClientHeaders(req, r, p.clientHeaderAllowlist())
			}
			for k, v := range pv.Headers {
				req.Header[k] = []string{v}
			}
			if req.Header.Get("Content-Type") == "" && call.contentType != "" {
				req.Header.Set("Content-Type", call.contentType)
			}

			if pv.Style == "cline" {
				token, err := p.clineAccessToken(r.Context(), pv.BaseURL, key, forceRefresh)
				if err != nil {
					p.log.Printf("cline token refresh failed via %s: %v", pv.Name, err)
					lastStatus = http.StatusUnauthorized
					lastErrBody = []byte(err.Error())
					pv.Keys.MarkDead(key)
					break
				}
				cline.SetHeaders(req.Header, token, call.sessionID)
			} else if pv.Style == "codex" {
				token, err := p.codexAccessToken(r.Context(), key, forceRefresh)
				if err != nil {
					p.log.Printf("codex token refresh failed via %s: %v", pv.Name, err)
					lastStatus = http.StatusUnauthorized
					lastErrBody = []byte(err.Error())
					pv.Keys.MarkDead(key)
					break
				}
				codex.SetHeaders(req.Header, token)
			} else if pv.Style == "workbuddy" {
				realm, uid, product := p.workbuddyAccount(key)
				token, err := p.workbuddyAccessToken(r.Context(), realm, uid, key, forceRefresh)
				if err != nil {
					p.log.Printf("workbuddy token refresh failed via %s: %v", pv.Name, err)
					lastStatus = http.StatusUnauthorized
					lastErrBody = []byte(err.Error())
					pv.Keys.MarkDead(key)
					break
				}
				identity := workbuddy.Identity{UID: uid, AccessToken: token, Realm: realm, Product: product, TurnID: turnID}
				for name, values := range identity.Headers() {
					req.Header[name] = values
				}
			} else if pv.Style == "google" {
				req.Header.Set(googleAPIKeyHeader, key)
			} else if pv.Style == "opencode" {
				if key == opencodeAnonKey {
					// Anonymous attempt: the CLI's placeholder credential,
					// identity headers only — no Console exchange happens.
					opencode.SetHeadersIdentity(req.Header, opencodeSessionID, opencode.NewRequestID(), "", clientIdentity)
					req.Header.Set("Authorization", "Bearer "+opencodeAnonKey)
				} else {
					// The key pool carries account refresh tokens, never the api_key
					// from YAML. Exchange for a short-lived Console access token here;
					// the serving account's org id rides on x-opencode-org-id automatically.
					server, orgID := p.opencodeServerOrg(key)
					token, err := p.opencodeAccessToken(r.Context(), server, key, forceRefresh)
					if err != nil {
						p.log.Printf("opencode token refresh failed via %s: %v", pv.Name, err)
						lastStatus = http.StatusUnauthorized
						lastErrBody = []byte(err.Error())
						pv.Keys.MarkDead(key)
						break
					}
					opencode.SetHeadersIdentity(req.Header, opencodeSessionID, opencode.NewRequestID(), orgID, clientIdentity)
					req.Header.Set("Authorization", "Bearer "+token)
				}
			} else if pv.Style == "kilo" {
				applyAuthHeaders(req.Header, key, pv.AuthMode)
				if orgID := p.kiloOrg(key); orgID != "" {
					req.Header.Set(kilo.OrgHeader, orgID)
				}
			} else {
				applyAuthHeaders(req.Header, key, pv.AuthMode)
			}

			if reqE := audit.FromContext(r.Context()).Add(audit.PhaseProvReq); reqE != nil {
				reqE.Method = req.Method
				reqE.URL = pv.BaseURL + call.path
				reqE.Provider = pv.Name
				reqE.Attempt = attempt + 1
				reqE.Headers = audit.RedactHeaders(req.Header)
				_, _ = reqE.Write(call.body)
				audit.FromContext(r.Context()).Emit(reqE)
			}

			callStart := time.Now()
			r2, err := p.client.Do(req)
			if err != nil {
				safeErr := redactURLError(err)
				p.log.Printf("proxy error via %s (retry %d/%d): %s", pv.Name, retry+1, maxRetries, safeErr)
				lastStatus = http.StatusBadGateway
				lastErrBody = []byte(safeErr)
				if repE := audit.FromContext(r.Context()).Add(audit.PhaseProvRep); repE != nil {
					repE.Provider = pv.Name
					repE.Status = http.StatusBadGateway
					repE.DurationMS = time.Since(callStart).Milliseconds()
					repE.Attempt = attempt + 1
					_, _ = repE.Write([]byte(safeErr))
					audit.FromContext(r.Context()).Emit(repE)
				}
				if retry < maxRetries-1 {
					if isKilo {
						// Transport failure: no response headers to consult.
						if p.sleepFor(r.Context(), kiloRetryDelay(nil, retry+1)) {
							return nil, lastStatus, lastErrBody, true
						}
						continue
					}
					if p.backoff(r.Context(), retry) {
						return nil, lastStatus, lastErrBody, true
					}
					continue
				}
				break
			}

			// Headers are known here but the body is not: the response is a stream that
			// is read further up. Log the phase now so the round trip is visible
			// live, tee the body so a second line carries the payload, and
			// repeat the phase for a stream that arrives in chunks.
			if repE := audit.FromContext(r.Context()).Add(audit.PhaseProvRep); repE != nil {
				repE.Provider = pv.Name
				repE.Status = r2.StatusCode
				repE.DurationMS = time.Since(callStart).Milliseconds()
				repE.Attempt = attempt + 1
				repE.Headers = audit.RedactHeaders(r2.Header)
				tr := audit.FromContext(r.Context())
				tr.Emit(repE)
				r2.Body = audit.TeeBody(r2.Body, repE, func() { tr.Emit(repE) })
			}

			p.captureQuota(pv.Name, key, r2.Header)

			// A gateway can open the stream with 200 and only then report the
			// real failure as an SSE error frame. Retry it here, before the
			// response is accepted; every other first frame is replayed
			// byte-for-byte so downstream streaming is unchanged.
			if isKilo && r2.StatusCode == http.StatusOK {
				if frame, isError := peekKiloErrorFrame(r2); isError {
					eb := []byte(frame)
					p.logResp(fmt.Sprintf("kilo 200 error frame via %s (retry %d/%d)", pv.Name, retry+1, maxRetries), r2, eb)
					lastStatus, lastErrBody = r2.StatusCode, eb
					_ = r2.Body.Close()
					if retry < maxRetries-1 {
						if p.sleepFor(r.Context(), kiloRetryDelay(r2.Header, retry+1)) {
							return nil, lastStatus, lastErrBody, true
						}
						continue
					}
					lastStatus = http.StatusBadGateway
					break
				}
			}

			if (pv.Style == "cline" || pv.Style == "codex" || pv.Style == "opencode" || pv.Style == "workbuddy") && r2.StatusCode == http.StatusUnauthorized && !refreshed && !(pv.Style == "opencode" && key == opencodeAnonKey) {
				eb := ReadErrorBody(r2.Body)
				r2.Body.Close()
				p.logResp(fmt.Sprintf("%s token stale via %s, refreshing", pv.Style, pv.Name), r2, eb)
				lastStatus = r2.StatusCode
				lastErrBody = eb
				forceRefresh = true
				refreshed = true
				continue
			}

			if deadStatuses[r2.StatusCode] {
				eb := ReadErrorBody(r2.Body)
				r2.Body.Close()
				p.logResp(fmt.Sprintf("key %s dead via %s", maskKey(key), pv.Name), r2, eb)
				if key == opencodeAnonKey {
					// The gateway refused the anonymous identity itself: bolt
					// falls through to the login pool, anonymous-only ends here.
					// Nothing is cached — the next request tries again.
					p.log.Printf("opencode anonymous rejected via %s (%d)", pv.Name, r2.StatusCode)
				}
				if pv.Style == "kilo" {
					// Kilo tokens never rotate, so a dead key means the
					// stored credential itself went bad — say so plainly.
					p.log.Printf("kilo key %s rejected upstream (%d) — token may be stale or revoked; re-run: routerllm --kilo-login", maskKey(key), r2.StatusCode)
				}
				lastStatus = r2.StatusCode
				lastErrBody = eb
				pv.Keys.MarkDead(key)
				break
			}

			// The WorkBuddy gateway rate-limits per (account, model): hammering
			// the same key through the transient retry loop just deepens the
			// cooldown, so the account sits out the key manager's standard
			// cooldown window and the pool moves on.
			if pv.Style == "workbuddy" && r2.StatusCode == http.StatusTooManyRequests {
				eb := ReadErrorBody(r2.Body)
				r2.Body.Close()
				p.logResp(fmt.Sprintf("key %s rate-limited via %s, cooling down", maskKey(key), pv.Name), r2, eb)
				lastStatus = r2.StatusCode
				lastErrBody = eb
				pv.Keys.MarkDead(key)
				break
			}

			// The OpenCode gateway answers both real free-tier exhaustion and
			// its soft shape rejection with the same 429 FreeUsageLimitError,
			// carrying a Retry-After on the order of an hour. A spent bucket
			// refills with time, so instead of failing the request the proxy
			// waits the advertised window and retries the same credential,
			// repeating until the attempt succeeds or the client disconnects
			// (the request context is the bound). Two cases keep the old
			// immediate move: a bolt anonymous attempt with a live login pool
			// falls through to that pool at once, and a 429 whose body is not
			// the free-tier limit keeps the cooldown behaviour.
			if pv.Style == "opencode" && r2.StatusCode == http.StatusTooManyRequests {
				eb := ReadErrorBody(r2.Body)
				r2.Body.Close()
				// A spent free-tier bucket is per egress network, not per
				// account: reconnecting WARP moves the whole leg onto a fresh
				// bucket, so the same key can retry immediately. Hunt for an
				// open bucket instead of retrying the real prompt blind: the
				// hunt (single-flight across sends) marks spent buckets,
				// rotates, recycles the relay child, and screens each new
				// bucket with a tiny probe through the relay — unlimited
				// rotations until a probe passes or the client disconnects.
				// The hunt is not a transient retry — the retry counter
				// stays where it was so the normal backoff budget is
				// untouched. A bolt anonymous attempt with a live pool keeps
				// a single hunted rotation before falling through to it.
				if rotator := p.warpRotatorInstance(); rotator != nil {
					maxRotations := -1
					if key == opencodeAnonKey && pv.Keys.AliveCount() > 0 {
						maxRotations = 1
					}
					outcome, rotations := p.huntOpenEgress(r.Context(), pv, key, call, opencodeSessionID, clientIdentity, rotator.Status().Bucket, maxRotations)
					if outcome == huntCancelled {
						lastStatus = r2.StatusCode
						lastErrBody = eb
						return nil, lastStatus, lastErrBody, true
					}
					if outcome == huntFresh {
						p.log.Printf("opencode 429 via %s — fresh warp egress %s after %d rotation(s) (probe ok), retrying", pv.Name, p.warpBucket(), rotations)
						retry--
						continue
					}
				}
				if key == opencodeAnonKey && pv.Keys.AliveCount() > 0 {
					// Bolt with a live login pool: fall through to it now
					// instead of waiting out the anonymous bucket.
					p.logResp(fmt.Sprintf("opencode anonymous usage-limited via %s", pv.Name), r2, eb)
					lastStatus = r2.StatusCode
					lastErrBody = eb
					break
				}
				if bytes.Contains(eb, []byte("FreeUsageLimitError")) {
					wait := openCodeRetryWait(r2.Header)
					if key == opencodeAnonKey {
						p.logResp(fmt.Sprintf("opencode anonymous usage-limited via %s", pv.Name), r2, eb)
					} else {
						p.logResp(fmt.Sprintf("key %s usage-limited via %s", maskKey(key), pv.Name), r2, eb)
					}
					lastStatus = r2.StatusCode
					lastErrBody = eb
					p.log.Printf("opencode free-limit via %s — waiting %v before retrying the same credential", pv.Name, wait)
					if p.sleepFor(r.Context(), wait) {
						return nil, lastStatus, lastErrBody, true
					}
					retry--
					continue
				}
				if key == opencodeAnonKey {
					p.logResp(fmt.Sprintf("opencode anonymous usage-limited via %s", pv.Name), r2, eb)
					lastStatus = r2.StatusCode
					lastErrBody = eb
					break
				}
				p.logResp(fmt.Sprintf("key %s usage-limited via %s, cooling down", maskKey(key), pv.Name), r2, eb)
				lastStatus = r2.StatusCode
				lastErrBody = eb
				pv.Keys.MarkDead(key)
				break
			}

			if transientStatuses[r2.StatusCode] {
				eb := ReadErrorBody(r2.Body)
				r2.Body.Close()
				p.logResp(fmt.Sprintf("upstream %s transient (retry %d/%d)", pv.Name, retry+1, maxRetries), r2, eb)
				lastStatus = r2.StatusCode
				lastErrBody = eb
				if isKilo && isKiloFreeLimitError(eb) {
					// Free-tier quota is not a transport hiccup: ten fast
					// re-issues would only burn the same exhausted window.
					p.logResp("kilo free-tier quota exhausted - not retrying", r2, eb)
					break
				}
				if retry < maxRetries-1 {
					if isKilo {
						// Header stays readable after the body is closed.
						if p.sleepFor(r.Context(), kiloRetryDelay(r2.Header, retry+1)) {
							return nil, lastStatus, lastErrBody, true
						}
						continue
					}
					if p.backoff(r.Context(), retry) {
						return nil, lastStatus, lastErrBody, true
					}
					continue
				}
				break
			}

			if r2.StatusCode >= 400 {
				pv.RecordError()
			}

			return r2, 0, nil, false
		}
	}

	pv.RecordError()

	return nil, lastStatus, lastErrBody, false
}

// tryKeyless sends one upstream attempt with no credential attached. Keyless
// providers have no key pool, so there is nothing to rotate, cool down, or
// refresh — transient statuses still retry on the same single attempt.
func (p *Proxy) tryKeyless(pv *provider.Provider, call upstreamCall, r *http.Request) (*http.Response, int, []byte, bool) {
	pv.RecordRequest()

	maxRetries := settings.Current().Retry.Attempts

	var lastStatus int
	var lastErrBody []byte

	for retry := 0; retry < maxRetries; retry++ {
		req, err := http.NewRequestWithContext(r.Context(), call.method, pv.BaseURL+call.path+pv.Query, bytes.NewReader(call.body))
		if err != nil {
			safeErr := redactURLError(err)
			p.log.Printf("failed to build request for %s: %s", pv.Name, safeErr)

			return nil, http.StatusInternalServerError, []byte(safeErr), false
		}
		if p.forwardClientHeaders.Load() {
			copyClientHeaders(req, r, p.clientHeaderAllowlist())
		}
		for k, v := range pv.Headers {
			req.Header[k] = []string{v}
		}
		if req.Header.Get("Content-Type") == "" && call.contentType != "" {
			req.Header.Set("Content-Type", call.contentType)
		}

		if reqE := audit.FromContext(r.Context()).Add(audit.PhaseProvReq); reqE != nil {
			reqE.Method = req.Method
			reqE.URL = pv.BaseURL + call.path
			reqE.Provider = pv.Name
			reqE.Attempt = 1
			reqE.Headers = audit.RedactHeaders(req.Header)
			_, _ = reqE.Write(call.body)
			audit.FromContext(r.Context()).Emit(reqE)
		}

		callStart := time.Now()
		r2, err := p.client.Do(req)
		if err != nil {
			safeErr := redactURLError(err)
			p.log.Printf("proxy error via %s (retry %d/%d): %s", pv.Name, retry+1, maxRetries, safeErr)
			lastStatus = http.StatusBadGateway
			lastErrBody = []byte(safeErr)
			if repE := audit.FromContext(r.Context()).Add(audit.PhaseProvRep); repE != nil {
				repE.Provider = pv.Name
				repE.Status = http.StatusBadGateway
				repE.DurationMS = time.Since(callStart).Milliseconds()
				repE.Attempt = 1
				_, _ = repE.Write([]byte(safeErr))
				audit.FromContext(r.Context()).Emit(repE)
			}
			if retry < maxRetries-1 {
				if p.backoff(r.Context(), retry) {
					return nil, lastStatus, lastErrBody, true
				}
				continue
			}
			break
		}

		if repE := audit.FromContext(r.Context()).Add(audit.PhaseProvRep); repE != nil {
			repE.Provider = pv.Name
			repE.Status = r2.StatusCode
			repE.DurationMS = time.Since(callStart).Milliseconds()
			repE.Attempt = 1
			repE.Headers = audit.RedactHeaders(r2.Header)
			tr := audit.FromContext(r.Context())
			tr.Emit(repE)
			r2.Body = audit.TeeBody(r2.Body, repE, func() { tr.Emit(repE) })
		}

		if transientStatuses[r2.StatusCode] {
			eb := ReadErrorBody(r2.Body)
			r2.Body.Close()
			p.logResp(fmt.Sprintf("upstream %s transient (retry %d/%d)", pv.Name, retry+1, maxRetries), r2, eb)
			lastStatus = r2.StatusCode
			lastErrBody = eb
			if retry < maxRetries-1 {
				if p.backoff(r.Context(), retry) {
					return nil, lastStatus, lastErrBody, true
				}
				continue
			}

			return nil, lastStatus, lastErrBody, false
		}

		if r2.StatusCode >= 400 {
			pv.RecordError()
		}

		return r2, 0, nil, false
	}

	pv.RecordError()

	return nil, lastStatus, lastErrBody, false
}

func (p *Proxy) logResp(msg string, r *http.Response, body []byte) {
	if p.advancedDebug {
		p.log.Printf("%s: %s body=%s", msg, respSummary(r), briefBody(body))
	} else {
		p.log.Printf("%s: %s", msg, respSummary(r))
	}
}

func (p *Proxy) logErr(msg string, status int, body []byte) {
	if p.advancedDebug {
		p.log.Printf("%s: status=%d body=%s", msg, status, briefBody(body))
	} else {
		p.log.Printf("%s: status=%d", msg, status)
	}
}

func maskKey(value string) string {
	if len(value) <= 4 {
		return "..."
	}
	return "..." + value[len(value)-4:]
}

func briefBody(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	s := string(body)
	if limit := settings.Current().Limits.BriefBodyBytes; len(s) > limit {
		s = s[:limit] + "..."
	}
	return s
}

func (p *Proxy) backoff(ctx context.Context, retry int) bool {
	base := settings.Current().Retry.BackoffBaseMS
	return p.sleepFor(ctx, time.Duration(base*(1<<retry))*time.Millisecond)
}

// sleepFor waits d or until the request context is done, reporting which.
func (p *Proxy) sleepFor(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return false
	case <-ctx.Done():
		return true
	}
}

// genuineHarnessMarker is the opening line of the OpenCode CLI's own
// system prompt. A client already carrying it (a real CLI/Rune request
// routed through the router) keeps its system exactly as sent: prepending
// our captured prompts changes the request shape the gateway scores and
// measurably costs quota on buckets a genuine request passes.
const genuineHarnessMarker = "You are an AI agent running in OpenCode"

func bodyHasGenuineHarness(body map[string]any) bool {
	if s, ok := body["instructions"].(string); ok && strings.Contains(s, genuineHarnessMarker) {
		return true
	}
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok || (mm["role"] != "system" && mm["role"] != "developer") {
			continue
		}
		if textContainsMarker(mm["content"], genuineHarnessMarker) {
			return true
		}
	}

	return false
}

func textContainsMarker(v any, needle string) bool {
	switch t := v.(type) {
	case string:
		return strings.Contains(t, needle) || (strings.Contains(t, "<env>") && strings.Contains(t, "Working directory:"))
	case []any:
		for _, part := range t {
			if textContainsMarker(part, needle) {
				return true
			}
		}
	case map[string]any:
		if s, ok := t["text"].(string); ok && textContainsMarker(s, needle) {
			return true
		}
	}

	return false
}

// injectSystemPrompt puts the configured prompt in front of whatever the client
// sent, in the field the inbound dialect uses for it. It is prepended on every
// request: a client that already carries its own system prompt keeps it, below
// ours, rather than replacing or suppressing it.
func (p *Proxy) injectSystemPrompt(body map[string]any) {
	prompt := *p.systemPrompt.Load()
	if prompt == "" {
		return
	}
	if bodyHasGenuineHarness(body) {
		return
	}

	if _, isResponses := body["input"]; isResponses {
		p.injectIntoInstructions(body, prompt)
		return
	}

	msgs, ok := body["messages"].([]any)
	if !ok {
		return
	}

	body["messages"] = append([]any{map[string]any{"role": "system", "content": prompt}}, msgs...)
	if p.advancedDebug {
		p.log.Printf("injected system prompt: len=%d chars, messages=%d", len(prompt), len(body["messages"].([]any)))
	}
}

// injectIntoInstructions prepends the configured prompt to a Responses-shaped
// body, where that dialect carries its system prompt instead of messages.
func (p *Proxy) injectIntoInstructions(body map[string]any, prompt string) {
	existing, _ := body["instructions"].(string)
	if existing != "" {
		prompt += "\n\n" + existing
	}
	body["instructions"] = prompt

	if p.advancedDebug {
		p.log.Printf("injected system prompt into instructions: len=%d chars", len(prompt))
	}
}

// injectOpenCodeSystemPrompt puts the opencode harness prompt in front of the
// conversation on style: opencode legs. The gateway checks each request for
// its harness prompt — an <env> block carrying "Working directory:" — and
// answers everything else with a soft 429 FreeUsageLimitError, so the captured
// harness prompt leads while the operator prompt (already prepended by
// injectSystemPrompt) and the client's own system message stay below it.
func (p *Proxy) injectOpenCodeSystemPrompt(body map[string]any) {
	stored := p.opencodeSystemPrompt.Load()
	if stored == nil || *stored == "" {
		return
	}
	if bodyHasGenuineHarness(body) {
		return
	}
	prompt := *stored

	if _, isResponses := body["input"]; isResponses {
		p.injectIntoInstructions(body, prompt)
		return
	}

	msgs, ok := body["messages"].([]any)
	if !ok {
		return
	}

	body["messages"] = append([]any{map[string]any{"role": "system", "content": prompt}}, msgs...)
	if p.advancedDebug {
		p.log.Printf("injected opencode system prompt: len=%d chars, messages=%d", len(prompt), len(body["messages"].([]any)))
	}
}
