package services

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"routerllm/internal/opencode"
	"routerllm/internal/warp"
)

// fakeWarpRotator stands in for the WARP manager so the 429 branch can be
// exercised without a daemon.
type fakeWarpRotator struct {
	rotate  bool
	rotated int
	bucket  string
	seq     int
	spent   map[string]bool
}

func (f *fakeWarpRotator) Rotate(context.Context) bool {
	f.rotated++
	if !f.rotate {
		return false
	}
	f.seq++
	f.bucket = fmt.Sprintf("bucket-%d", f.seq)

	return true
}

func (f *fakeWarpRotator) Status() warp.Snapshot {
	return warp.Snapshot{Enabled: true, Bucket: f.bucket}
}

func (f *fakeWarpRotator) MarkSpent(bucket string) {
	if f.spent == nil {
		f.spent = map[string]bool{}
	}
	f.spent[bucket] = true
}

func (f *fakeWarpRotator) IsSpent(bucket string) bool {
	return f.spent[bucket]
}

func opencodeLimitBody() string {
	return `{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached"}}`
}

func TestOpencode429RotatesWarpAndRetries(t *testing.T) {
	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	rotator := &fakeWarpRotator{rotate: true}
	proxy.SetWarp(rotator)

	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if err != nil {
		t.Fatalf("ForwardRaw: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the rotated retry", resp.StatusCode)
	}
	// Attempts: real 429, hunt probe 429 on the spent bucket, rotate,
	// probe 200 on the fresh bucket, real retry 200.
	if attempts != 4 {
		t.Fatalf("upstream attempts = %d, want 4 (429, probe, rotate, probe, retry)", attempts)
	}
	if rotator.rotated != 1 {
		t.Fatalf("rotations = %d, want 1", rotator.rotated)
	}
}

func TestOpencode429WithoutRotationKeepsOldBehaviour(t *testing.T) {
	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, opencodeLimitBody())
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	rotator := &fakeWarpRotator{rotate: false}
	proxy.SetWarp(rotator)

	// Rotation failure leads into the free-limit wait, which blocks until
	// the context ends — bound each send so the test does not wait it out.
	send := func() error {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(""))
		ctx, cancel := context.WithTimeout(req.Context(), 200*time.Millisecond)
		defer cancel()
		resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions", req.WithContext(ctx), anonChatBody())
		if resp != nil {
			resp.Body.Close()
		}

		return err
	}
	if err := send(); err == nil {
		t.Fatal("ForwardRaw succeeded although the bucket never changed")
	}
	if attempts != 2 {
		t.Fatalf("upstream attempts = %d, want 2 (real hit + hunt probe, then the rotation-failure pause)", attempts)
	}
	if rotator.rotated != 1 {
		t.Fatalf("rotation attempts = %d, want 1", rotator.rotated)
	}
	// Rotation failure is not cached either: the next send reaches the
	// upstream again (one rotation attempt per send).
	if err := send(); err == nil {
		t.Fatal("second ForwardRaw succeeded although the bucket never changed")
	}
	if attempts != 4 {
		t.Fatalf("upstream attempts = %d after two sends, want 4 (no local gate)", attempts)
	}
	if rotator.rotated != 2 {
		t.Fatalf("rotation attempts = %d after two sends, want 2", rotator.rotated)
	}
}

func TestShrinkProbeBodyKeepsShapeAndFloorsTokens(t *testing.T) {
	in := []byte(`{"model":"m","messages":[{"role":"system","content":"harness"},{"role":"user","content":"huge"},{"role":"assistant","content":"hi"}],"tools":[{"type":"function"}],"max_tokens":9000,"stream":true}`)
	out := shrinkProbeBody(in)
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("probe body unmarshal: %v", err)
	}
	msgs, _ := doc["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("probe messages = %d, want system kept + 1 tiny turn", len(msgs))
	}
	if first, _ := msgs[0].(map[string]any); first["role"] != "system" || first["content"] != "harness" {
		t.Fatalf("probe system message = %v, want the caller's system prompt preserved", msgs[0])
	}
	if tools, _ := doc["tools"].([]any); len(tools) != 1 {
		t.Fatalf("probe tools = %d, want the caller's tools preserved", len(tools))
	}
	if doc["max_tokens"] != float64(16) {
		t.Fatalf("probe max_tokens = %v, want gateway floor 16", doc["max_tokens"])
	}
	if doc["stream"] != false {
		t.Fatalf("probe stream = %v, want false", doc["stream"])
	}
}

func TestClientOpenCodeIdentityPreservesGenuineClient(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(""))
	req.Header.Set("User-Agent", "opencode/dev/0.0.0-dev-1441/desktop")
	req.Header.Set("X-Opencode-Client", "desktop")
	req.Header.Set("X-Opencode-Project", "9cb33c08a1f53d81899c5c7333ad5e7d60d8b919")
	req.Header.Set("X-Opencode-Session-Id", "ses_d820edd22ffdv1ii2r1NQymyfz")

	sessionID, identity := clientOpenCodeIdentity(req)
	if sessionID != "ses_d820edd22ffdv1ii2r1NQymyfz" {
		t.Fatalf("sessionID = %q, want the client's stable session forwarded", sessionID)
	}
	if identity.Project != "9cb33c08a1f53d81899c5c7333ad5e7d60d8b919" || identity.Client != "desktop" || !strings.Contains(identity.UserAgent, "desktop") {
		t.Fatalf("identity = %+v, want genuine client identity preserved", identity)
	}

	headers := http.Header{}
	opencode.SetHeadersIdentity(headers, sessionID, "msg_x", "", identity)
	if headers.Get("X-Opencode-Project") != identity.Project || headers.Get("User-Agent") != identity.UserAgent || headers.Get("X-Opencode-Session") != sessionID {
		t.Fatalf("forwarded headers = %v, want client identity preserved", headers)
	}

	// A non-ses_ session value is not a gateway-valid session shape and must
	// not be forwarded as one.
	req.Header.Set("X-Opencode-Session-Id", "not-a-session")
	if got, _ := clientOpenCodeIdentity(req); got != "" {
		t.Fatalf("sessionID for non-ses_ value = %q, want empty (generate one)", got)
	}
}

func TestClientOpenCodeIdentitySyntheticProjectFallback(t *testing.T) {
	t.Setenv("OPENCODE_SYNTHETIC_PROJECT", "5b421844b9280da8a739adf4b521925cfb82d975")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(""))
	sessionID, identity := clientOpenCodeIdentity(req)
	if sessionID != "" || identity.SessionAffinity != "" || identity.Project != "5b421844b9280da8a739adf4b521925cfb82d975" {
		t.Fatalf("synthetic fallback = %q %+v, want no pinned session and the configured project", sessionID, identity)
	}
	if !genuineOpenCodeClient(req) {
		t.Fatalf("identity-less request with configured synthetic project must be treated as genuine")
	}
	// A non-opencode UA from an identity-less caller must not be forwarded;
	// the gateway soft-rejects it with a 429 loop (replayed live).
	req.Header.Set("User-Agent", "Go-http-client/1.1")
	if _, identity = clientOpenCodeIdentity(req); identity.UserAgent != "" {
		t.Fatalf("identity-less client UA forwarded: %q, want empty for OpenCode UA fallback", identity.UserAgent)
	}
	// Genuine client identity still wins over the synthetic fallback.
	req.Header.Set("X-Opencode-Session-Id", "ses_d820edd22ffdv1ii2r1NQymyfz")
	req.Header.Set("X-Opencode-Project", "9cb33c08a1f53d81899c5c7333ad5e7d60d8b919")
	sessionID, identity = clientOpenCodeIdentity(req)
	if sessionID != "ses_d820edd22ffdv1ii2r1NQymyfz" || identity.Project != "9cb33c08a1f53d81899c5c7333ad5e7d60d8b919" {
		t.Fatalf("genuine identity overridden by synthetic fallback: %q %+v", sessionID, identity)
	}
}

func TestRenameReservedKeepsMatchingExecute(t *testing.T) {
	required := opencode.RequiredTools()
	if len(required) != 1 {
		t.Fatalf("required tools = %d, want 1", len(required))
	}
	body := map[string]any{"tools": []any{required[0]}}
	if reverse := renameReservedToolNames(body, map[string]bool{"execute": true}); reverse != nil {
		t.Fatalf("matching execute was renamed (reverse=%v)", reverse)
	}
	injectMissingTools(body, opencode.RequiredTools())
	if tools, _ := body["tools"].([]any); len(tools) != 1 {
		t.Fatalf("tools after injection = %d, want exactly the client's one execute", len(tools))
	}
	if _, ok := body["tool_choice"]; ok {
		t.Fatalf("tool_choice = %v after no-op injection, want absent like a genuine client", body["tool_choice"])
	}

	// A client execute with a different signature is still renamed away and
	// the required definition injected beside it.
	other := map[string]any{"type": "function", "function": map[string]any{
		"name": "execute", "description": "other",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}},
	}}
	body2 := map[string]any{"tools": []any{other}}
	if reverse := renameReservedToolNames(body2, map[string]bool{"execute": true}); reverse == nil {
		t.Fatal("differing execute was not renamed")
	}
}

func TestInjectOpenCodeSkipsGenuineHarness(t *testing.T) {
	p := &Proxy{}
	captured := "captured harness prompt"
	p.opencodeSystemPrompt.Store(&captured)

	genuine := map[string]any{"messages": []any{
		map[string]any{"role": "system", "content": "You are an AI agent running in OpenCode, a coding agent harness. (full genuine system)"},
		map[string]any{"role": "user", "content": "hi"},
	}}
	p.injectOpenCodeSystemPrompt(genuine)
	if msgs, _ := genuine["messages"].([]any); len(msgs) != 2 {
		t.Fatalf("genuine body messages = %d, want unchanged 2 (no duplicate harness injected)", len(msgs))
	}

	plain := map[string]any{"messages": []any{
		map[string]any{"role": "system", "content": "custom"},
		map[string]any{"role": "user", "content": "hi"},
	}}
	p.injectOpenCodeSystemPrompt(plain)
	if msgs, _ := plain["messages"].([]any); len(msgs) != 3 {
		t.Fatalf("plain body messages = %d, want 3 (harness still injected)", len(msgs))
	}
}
