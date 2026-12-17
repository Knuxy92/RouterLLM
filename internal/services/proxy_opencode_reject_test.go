package services

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"routerllm/internal/opencode"
)

func TestOpenCodeRejectClassifyProbe(t *testing.T) {
	cleanChunk := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	cleanStream := cleanChunk + "data: [DONE]\n\n"
	quotaFrame := `data: {"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached"}}` + "\n\n"
	otherFrame := `data: {"error":{"code":"stream_error","type":"upstream_error","message":"boom"}}` + "\n\n"

	tests := []struct {
		name string
		res  openCodeProbeResult
		want openCodeRejectCause
	}{
		{name: "transport error", res: openCodeProbeResult{Err: errors.New("dial failed")}, want: rejectInconclusive},
		{name: "timeout with partial status", res: openCodeProbeResult{StatusCode: 200, Err: errors.New("timeout")}, want: rejectInconclusive},
		{name: "clean 2xx empty", res: openCodeProbeResult{StatusCode: 200}, want: rejectRequest},
		{name: "clean 2xx stream", res: openCodeProbeResult{StatusCode: 200, Body: []byte(cleanStream)}, want: rejectRequest},
		{name: "clean 201", res: openCodeProbeResult{StatusCode: 201, Body: []byte(cleanStream)}, want: rejectRequest},
		{name: "2xx embedded quota frame", res: openCodeProbeResult{StatusCode: 200, Body: []byte(quotaFrame)}, want: rejectQuotaExhausted},
		{name: "2xx embedded other frame", res: openCodeProbeResult{StatusCode: 200, Body: []byte(otherFrame)}, want: rejectUpstream},
		{name: "2xx embedded quota after chunk", res: openCodeProbeResult{StatusCode: 200, Body: []byte(cleanChunk + quotaFrame)}, want: rejectQuotaExhausted},
		{name: "2xx embedded other then quota", res: openCodeProbeResult{StatusCode: 200, Body: []byte(otherFrame + quotaFrame)}, want: rejectQuotaExhausted},
		{name: "429 free limit", res: openCodeProbeResult{StatusCode: 429, Body: []byte(`{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached"}}`)}, want: rejectQuotaExhausted},
		{name: "429 rate limit", res: openCodeProbeResult{StatusCode: 429, Body: []byte(`{"error":{"type":"RateLimitError","message":"slow down"}}`)}, want: rejectRateLimited},
		{name: "429 empty body", res: openCodeProbeResult{StatusCode: 429}, want: rejectRateLimited},
		{name: "401", res: openCodeProbeResult{StatusCode: 401}, want: rejectAuth},
		{name: "402", res: openCodeProbeResult{StatusCode: 402}, want: rejectAuth},
		{name: "403", res: openCodeProbeResult{StatusCode: 403}, want: rejectAuth},
		{name: "500", res: openCodeProbeResult{StatusCode: 500}, want: rejectUpstream},
		{name: "502", res: openCodeProbeResult{StatusCode: 502}, want: rejectUpstream},
		{name: "503", res: openCodeProbeResult{StatusCode: 503}, want: rejectUpstream},
		{name: "unexpected 400", res: openCodeProbeResult{StatusCode: 400}, want: rejectInconclusive},
		{name: "unexpected 404", res: openCodeProbeResult{StatusCode: 404}, want: rejectInconclusive},
		{name: "408", res: openCodeProbeResult{StatusCode: 408}, want: rejectInconclusive},
		{name: "302 redirect", res: openCodeProbeResult{StatusCode: 302}, want: rejectInconclusive},
		{name: "zero status", res: openCodeProbeResult{}, want: rejectInconclusive},
		{name: "600 status", res: openCodeProbeResult{StatusCode: 600}, want: rejectInconclusive},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyOpenCodeProbe(tt.res); got != tt.want {
				t.Fatalf("classifyOpenCodeProbe() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestOpenCodeRejectFreeLimitMarker(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{name: "json error type", body: `{"error":{"type":"FreeUsageLimitError"}}`, want: true},
		{name: "marker in message", body: `{"error":{"message":"FreeUsageLimitError: limit"}}`, want: true},
		{name: "sse payload", body: "data: {\"error\":{\"type\":\"FreeUsageLimitError\"}}\n\n", want: true},
		{name: "unrelated error", body: `{"error":{"type":"RateLimitError"}}`, want: false},
		{name: "empty", body: "", want: false},
		{name: "case differs", body: `{"error":{"type":"freeusagelimiterror"}}`, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := openCodeHasFreeLimitMarker([]byte(tt.body)); got != tt.want {
				t.Fatalf("openCodeHasFreeLimitMarker() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOpenCodeRejectEmbeddedSSEFrames(t *testing.T) {
	quotaFrame := `data: {"error":{"type":"FreeUsageLimitError","message":"limit"}}` + "\r\n\r\n"
	otherFrame := `data: {"error":{"code":"stream_error","message":"boom"}}` + "\r\n\r\n"

	tests := []struct {
		name string
		body string
		want openCodeRejectCause
	}{
		{
			name: "crlf clean stream",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\r\n\r\ndata: [DONE]\r\n\r\n",
			want: rejectRequest,
		},
		{
			name: "crlf quota frame",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\r\n\r\n" + quotaFrame,
			want: rejectQuotaExhausted,
		},
		{
			name: "crlf other frame",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\r\n\r\n" + otherFrame,
			want: rejectUpstream,
		},
		{
			name: "long line before quota frame",
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("x", 128*1024) + "\"}}]}\n\n" + quotaFrame,
			want: rejectQuotaExhausted,
		},
		{
			name: "non-error json data ignored",
			body: "data: not json\n\n",
			want: rejectRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyOpenCodeProbe(openCodeProbeResult{StatusCode: http.StatusOK, Body: []byte(tt.body)})
			if got != tt.want {
				t.Fatalf("classifyOpenCodeProbe() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestOpenCodeRejectErrorMapping(t *testing.T) {
	tests := []struct {
		name    string
		cause   openCodeRejectCause
		status  int
		code    string
		message string
	}{
		{
			name:    "request rejected",
			cause:   rejectRequest,
			status:  http.StatusBadRequest,
			code:    "invalid_request",
			message: "request rejected: invalid request format or tool definitions",
		},
		{
			name:    "quota exhausted",
			cause:   rejectQuotaExhausted,
			status:  http.StatusTooManyRequests,
			code:    "rate_limited",
			message: "rate limit exceeded, please retry later",
		},
		{
			name:    "rate limited",
			cause:   rejectRateLimited,
			status:  http.StatusTooManyRequests,
			code:    "rate_limited",
			message: "rate limit exceeded, please retry later",
		},
		{
			name:    "auth rejected",
			cause:   rejectAuth,
			status:  http.StatusBadGateway,
			code:    "upstream_error",
			message: "service temporarily unavailable, please retry shortly",
		},
		{
			name:    "upstream error",
			cause:   rejectUpstream,
			status:  http.StatusBadGateway,
			code:    "upstream_error",
			message: "service temporarily unavailable, please retry shortly",
		},
		{
			name:    "inconclusive",
			cause:   rejectInconclusive,
			status:  http.StatusServiceUnavailable,
			code:    "model_overloaded",
			message: "model is currently overloaded, please retry shortly",
		},
		{
			name:    "unknown cause",
			cause:   openCodeRejectCause("unexpected"),
			status:  http.StatusServiceUnavailable,
			code:    "model_overloaded",
			message: "model is currently overloaded, please retry shortly",
		},
	}

	leakTerms := []string{"opencode", "warp", "bucket", "quota", "credential", "provider", "free"}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeOpenCodeRejectError(rec, tt.cause)

			res := rec.Result()
			defer res.Body.Close()

			if res.StatusCode != tt.status {
				t.Fatalf("status = %d, want %d", res.StatusCode, tt.status)
			}
			if got := res.Header.Get("Content-Type"); got != "application/json" {
				t.Fatalf("Content-Type = %q, want application/json", got)
			}

			var body struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
					Type    string `json:"type"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v (body=%q)", err, rec.Body.String())
			}
			if body.Error.Code != tt.code {
				t.Fatalf("code = %q, want %q", body.Error.Code, tt.code)
			}
			if body.Error.Message != tt.message {
				t.Fatalf("message = %q, want %q", body.Error.Message, tt.message)
			}

			lower := strings.ToLower(rec.Body.String())
			for _, term := range leakTerms {
				if strings.Contains(lower, term) {
					t.Fatalf("client body leaks %q: %s", term, rec.Body.String())
				}
			}
		})
	}
}

func openCodeCleanShapeDoc() map[string]any {
	return map[string]any{
		"model": "deepseek-v4.1-flash-free",
		"messages": []any{
			map[string]any{"role": "system", "content": "<env>\nWorking directory: ?\n</env>"},
			map[string]any{"role": "user", "content": "HI"},
		},
		"tools":       []any{opencode.RequiredTools()[0]},
		"tool_choice": "auto",
		"stream":      true,
		"max_tokens":  32,
	}
}

func marshalOpenCodeShape(t *testing.T, doc map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal shape body: %v", err)
	}

	return body
}

func TestOpenCodeShapeHints(t *testing.T) {
	t.Run("clean expected shape returns nil", func(t *testing.T) {
		if hints := openCodeShapeHints(marshalOpenCodeShape(t, openCodeCleanShapeDoc())); hints != nil {
			t.Fatalf("openCodeShapeHints() = %#v, want nil", hints)
		}
	})

	t.Run("harness marker accepted", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		doc["messages"] = []any{
			map[string]any{"role": "system", "content": openCodeHarnessMarker + "\nrest"},
			map[string]any{"role": "user", "content": "HI"},
		}
		if hints := openCodeShapeHints(marshalOpenCodeShape(t, doc)); hints != nil {
			t.Fatalf("openCodeShapeHints() = %#v, want nil", hints)
		}
	})

	t.Run("instructions harness accepted", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		doc["instructions"] = "<env>"
		doc["messages"] = []any{map[string]any{"role": "user", "content": "HI"}}
		if hints := openCodeShapeHints(marshalOpenCodeShape(t, doc)); hints != nil {
			t.Fatalf("openCodeShapeHints() = %#v, want nil", hints)
		}
	})

	t.Run("flat responses execute accepted", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		req := opencode.RequiredTools()[0]
		fn := req["function"].(map[string]any)
		doc["tools"] = []any{map[string]any{
			"type":        "function",
			"name":        "execute",
			"description": fn["description"],
			"parameters":  fn["parameters"],
			"strict":      fn["strict"],
		}}
		if hints := openCodeShapeHints(marshalOpenCodeShape(t, doc)); hints != nil {
			t.Fatalf("openCodeShapeHints() = %#v, want nil", hints)
		}
	})

	t.Run("malformed json", func(t *testing.T) {
		hints := openCodeShapeHints([]byte(`{"model":`))
		if len(hints) != 1 || !strings.Contains(hints[0], "malformed") || !strings.Contains(hints[0], "JSON") {
			t.Fatalf("openCodeShapeHints() = %#v, want malformed JSON hint", hints)
		}
	})

	t.Run("missing execute", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		doc["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "read"}}}
		assertOpenCodeShapeHintContains(t, doc, "missing execute tool")
	})

	t.Run("incorrect execute schema", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		tool := opencode.RequiredTools()[0]
		fn := tool["function"].(map[string]any)
		fn["description"] = "different"
		doc["tools"] = []any{tool}
		assertOpenCodeShapeHintContains(t, doc, "execute tool does not match required definition")
	})

	t.Run("missing harness", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		doc["messages"] = []any{
			map[string]any{"role": "system", "content": "plain system prompt"},
			map[string]any{"role": "user", "content": "HI"},
		}
		assertOpenCodeShapeHintContains(t, doc, "missing system/harness prompt")
	})

	t.Run("stream false", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		doc["stream"] = false
		assertOpenCodeShapeHintContains(t, doc, "stream is not true")
	})

	t.Run("stream missing", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		delete(doc, "stream")
		assertOpenCodeShapeHintContains(t, doc, "stream is not true")
	})

	t.Run("tool choice required", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		doc["tool_choice"] = "required"
		assertOpenCodeShapeHintContains(t, doc, `tool_choice is not "auto"`)
	})

	t.Run("tool choice missing", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		delete(doc, "tool_choice")
		assertOpenCodeShapeHintContains(t, doc, `tool_choice is not "auto"`)
	})

	t.Run("max tokens below 16", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		doc["max_tokens"] = 15
		assertOpenCodeShapeHintContains(t, doc, "max_tokens is below 16")
	})

	t.Run("max tokens at 16 is clean", func(t *testing.T) {
		doc := openCodeCleanShapeDoc()
		doc["max_tokens"] = 16
		if hints := openCodeShapeHints(marshalOpenCodeShape(t, doc)); hints != nil {
			t.Fatalf("openCodeShapeHints() = %#v, want nil", hints)
		}
	})

	t.Run("max tokens missing or non numeric is clean", func(t *testing.T) {
		for _, value := range []any{nil, "10", true} {
			doc := openCodeCleanShapeDoc()
			if value == nil {
				delete(doc, "max_tokens")
			} else {
				doc["max_tokens"] = value
			}
			if hints := openCodeShapeHints(marshalOpenCodeShape(t, doc)); hints != nil {
				t.Fatalf("max_tokens=%#v: openCodeShapeHints() = %#v, want nil", value, hints)
			}
		}
	})

	t.Run("multiple hints deterministic order", func(t *testing.T) {
		body := []byte(`{}`)
		want := []string{
			"missing execute tool",
			"missing system/harness prompt",
			"stream is not true",
			`tool_choice is not "auto"`,
		}
		for i := 0; i < 3; i++ {
			got := openCodeShapeHints(body)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("openCodeShapeHints() = %#v, want %#v", got, want)
			}
		}
	})
}

func assertOpenCodeShapeHintContains(t *testing.T, doc map[string]any, want string) {
	t.Helper()
	hints := openCodeShapeHints(marshalOpenCodeShape(t, doc))
	for _, hint := range hints {
		if hint == want {
			return
		}
	}
	t.Fatalf("openCodeShapeHints() = %#v, want hint %q", hints, want)
}
