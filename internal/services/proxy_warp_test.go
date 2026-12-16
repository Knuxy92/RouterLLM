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
