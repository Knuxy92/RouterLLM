package services

import (
	"context"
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
}

func (f *fakeWarpRotator) Rotate(context.Context) bool {
	f.rotated++

	return f.rotate
}

func (f *fakeWarpRotator) Status() warp.Snapshot {
	return warp.Snapshot{Enabled: true}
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
	if attempts != 3 {
		t.Fatalf("upstream attempts = %d, want 3 (429, rotate+retry, 429, rotate+retry)", attempts)
	}
	if rotator.rotated != 2 {
		t.Fatalf("rotations = %d, want 2 (a fresh bucket can itself be spent)", rotator.rotated)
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
	if attempts != 1 {
		t.Fatalf("upstream attempts = %d, want 1 (one hit, then the free-limit wait)", attempts)
	}
	if rotator.rotated != 1 {
		t.Fatalf("rotation attempts = %d, want 1", rotator.rotated)
	}
	// Rotation failure is not cached either: the next send reaches the
	// upstream again (one rotation attempt per send).
	if err := send(); err == nil {
		t.Fatal("second ForwardRaw succeeded although the bucket never changed")
	}
	if attempts != 2 {
		t.Fatalf("upstream attempts = %d after two sends, want 2 (no local gate)", attempts)
	}
	if rotator.rotated != 2 {
		t.Fatalf("rotation attempts = %d after two sends, want 2", rotator.rotated)
	}
}
