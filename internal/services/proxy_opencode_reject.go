package services

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"

	"routerllm/internal/opencode"
	"routerllm/internal/util"
)

// openCodeRejectCause is the internal diagnosis of an OpenCode rejection.
// It is never shown to clients; writeOpenCodeRejectError maps it to a
// sanitized client-facing error.
type openCodeRejectCause string

const (
	rejectQuotaExhausted openCodeRejectCause = "quota_exhausted"
	rejectRequest        openCodeRejectCause = "request_rejected"
	rejectAuth           openCodeRejectCause = "auth_rejected"
	rejectRateLimited    openCodeRejectCause = "rate_limited"
	rejectUpstream       openCodeRejectCause = "upstream_error"
	rejectInconclusive   openCodeRejectCause = "inconclusive"
)

const openCodeFreeLimitMarker = "FreeUsageLimitError"

// openCodeRejectError carries a diagnosed rejection cause out of ForwardRaw
// without exposing the internal cause in its error text.
type openCodeRejectError struct {
	cause openCodeRejectCause
}

func (e *openCodeRejectError) Error() string {
	return "request rejected"
}

// openCodeRejectHTTPStatus maps an internal cause to the client-facing HTTP
// status. The body is written by writeOpenCodeRejectError.
func openCodeRejectHTTPStatus(cause openCodeRejectCause) int {
	switch cause {
	case rejectRequest:
		return http.StatusBadRequest
	case rejectQuotaExhausted, rejectRateLimited:
		return http.StatusTooManyRequests
	case rejectAuth, rejectUpstream:
		return http.StatusBadGateway
	default:
		return http.StatusServiceUnavailable
	}
}

// openCodeProbeResult is the pure observation of a probe request. Transport
// and read failures are carried in Err; StatusCode and Body are only
// meaningful when Err is nil.
type openCodeProbeResult struct {
	StatusCode int
	Body       []byte
	Err        error
}

func openCodeHasFreeLimitMarker(body []byte) bool {
	return bytes.Contains(body, []byte(openCodeFreeLimitMarker))
}

// classifyOpenCodeProbe maps a probe observation to a rejection cause.
// Anything outside the known contract is inconclusive so callers fail closed.
func classifyOpenCodeProbe(res openCodeProbeResult) openCodeRejectCause {
	if res.Err != nil {
		return rejectInconclusive
	}

	switch {
	case res.StatusCode == http.StatusUnauthorized ||
		res.StatusCode == http.StatusPaymentRequired ||
		res.StatusCode == http.StatusForbidden:
		return rejectAuth
	case res.StatusCode == http.StatusTooManyRequests:
		if openCodeHasFreeLimitMarker(res.Body) {
			return rejectQuotaExhausted
		}

		return rejectRateLimited
	case res.StatusCode >= 500 && res.StatusCode <= 599:
		return rejectUpstream
	case res.StatusCode >= 200 && res.StatusCode <= 299:
		return classifyOpenCodeSuccessBody(res.Body)
	default:
		return rejectInconclusive
	}
}

// classifyOpenCodeSuccessBody inspects a 2xx probe body for embedded SSE
// error frames. A clean 2xx means the probe shape itself was accepted, so the
// original request was rejected for its shape or tool definitions.
func classifyOpenCodeSuccessBody(body []byte) openCodeRejectCause {
	var embeddedErr, embeddedQuota bool

	_, err := util.IterDataLines(bytes.NewReader(body), func(payload string) bool {
		if _, isErr := util.ParseErrorFrame(payload); !isErr {
			return true
		}
		embeddedErr = true
		if openCodeHasFreeLimitMarker([]byte(payload)) {
			embeddedQuota = true

			return false
		}

		return true
	})
	if err != nil {
		return rejectInconclusive
	}
	if embeddedQuota {
		return rejectQuotaExhausted
	}
	if embeddedErr {
		return rejectUpstream
	}

	return rejectRequest
}

// writeOpenCodeRejectError writes the sanitized client-facing error for a
// rejection cause. The client body never carries provider, egress, quota, or
// credential details; those stay in server logs.
// WriteOpenCodeRejectError maps an internal OpenCode rejection error onto the
// sanitized client response, returning the HTTP status and true when matched.
func WriteOpenCodeRejectError(w http.ResponseWriter, err error) (int, bool) {
	var reject *openCodeRejectError
	if !errors.As(err, &reject) {
		return 0, false
	}

	writeOpenCodeRejectError(w, reject.cause)

	return openCodeRejectHTTPStatus(reject.cause), true
}

func writeOpenCodeRejectError(w http.ResponseWriter, cause openCodeRejectCause) {
	switch cause {
	case rejectRequest:
		util.WriteError(w, http.StatusBadRequest, "invalid_request",
			"request rejected: invalid request format or tool definitions")
	case rejectQuotaExhausted, rejectRateLimited:
		util.WriteError(w, http.StatusTooManyRequests, "rate_limited",
			"rate limit exceeded, please retry later")
	case rejectAuth, rejectUpstream:
		util.WriteError(w, http.StatusBadGateway, "upstream_error",
			"service temporarily unavailable, please retry shortly")
	default:
		util.WriteOverloadedError(w)
	}
}

// openCodeShapeHints returns log-only diagnostic hints about a request body's
// shape. Hints are never used for classification and must never be sent to a
// client. Clean, parseable expected shapes return nil.
func openCodeShapeHints(body []byte) []string {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return []string{"malformed JSON body"}
	}

	var hints []string
	if hint := openCodeShapeExecuteHint(doc["tools"]); hint != "" {
		hints = append(hints, hint)
	}
	if !openCodeShapeHasHarness(doc) {
		hints = append(hints, "missing system/harness prompt")
	}
	if stream, ok := doc["stream"].(bool); !ok || !stream {
		hints = append(hints, "stream is not true")
	}
	if choice, ok := doc["tool_choice"].(string); !ok || choice != "auto" {
		hints = append(hints, `tool_choice is not "auto"`)
	}
	if maxTokens, ok := doc["max_tokens"].(float64); ok && maxTokens < 16 {
		hints = append(hints, "max_tokens is below 16")
	}

	return hints
}

func openCodeShapeExecuteHint(raw any) string {
	tools, _ := raw.([]any)
	var found map[string]any
	for _, entry := range tools {
		tm, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if fn, ok := tm["function"].(map[string]any); ok {
			if name, _ := fn["name"].(string); name == "execute" {
				found = tm
				break
			}
		}
		if name, _ := tm["name"].(string); name == "execute" {
			found = tm
			break
		}
	}
	if found == nil {
		return "missing execute tool"
	}

	required := opencode.RequiredTools()[0]
	if reflect.DeepEqual(found, required) {
		return ""
	}
	if _, nested := found["function"]; !nested {
		fn, _ := required["function"].(map[string]any)
		flat := map[string]any{
			"type":        "function",
			"name":        "execute",
			"description": fn["description"],
			"parameters":  fn["parameters"],
			"strict":      fn["strict"],
		}
		if reflect.DeepEqual(found, flat) {
			return ""
		}
	}

	return "execute tool does not match required definition"
}

func openCodeShapeHasHarness(doc map[string]any) bool {
	if s, ok := doc["instructions"].(string); ok && openCodeShapeTextHasHarness(s) {
		return true
	}
	msgs, _ := doc["messages"].([]any)
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok || (mm["role"] != "system" && mm["role"] != "developer") {
			continue
		}
		if openCodeShapeContentHasHarness(mm["content"]) {
			return true
		}
	}

	return false
}

func openCodeShapeContentHasHarness(v any) bool {
	switch t := v.(type) {
	case string:
		return openCodeShapeTextHasHarness(t)
	case []any:
		for _, part := range t {
			if openCodeShapeContentHasHarness(part) {
				return true
			}
		}
	case map[string]any:
		if s, ok := t["text"].(string); ok && openCodeShapeTextHasHarness(s) {
			return true
		}
	}

	return false
}

func openCodeShapeTextHasHarness(s string) bool {
	return strings.Contains(s, openCodeHarnessMarker) || strings.Contains(s, "<env>")
}
