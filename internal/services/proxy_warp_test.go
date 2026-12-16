package services

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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

func TestOpencode429RetriesTransientlyWithoutHunt(t *testing.T) {
	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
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
		t.Fatalf("status = %d, want 200 after the transient retry", resp.StatusCode)
	}
	if attempts != 2 {
		t.Fatalf("upstream attempts = %d, want 2 (429 then retry)", attempts)
	}
	if rotator.rotated != 0 {
		t.Fatalf("rotations = %d, want 0 (no egress hunt)", rotator.rotated)
	}
}

func TestOpencode429SurfacesAfterTransientRetries(t *testing.T) {
	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, opencodeLimitBody())
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	rotator := &fakeWarpRotator{rotate: true}
	proxy.SetWarp(rotator)

	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("ForwardRaw succeeded although the upstream kept returning 429")
	}
	// Default retry budget is 3 attempts on the same credential, then the
	// exhausted error surfaces instead of an hour-long wait or hunt.
	if attempts != 3 {
		t.Fatalf("upstream attempts = %d, want 3 (the transient retry budget)", attempts)
	}
	if rotator.rotated != 0 {
		t.Fatalf("rotations = %d, want 0 (no egress hunt)", rotator.rotated)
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
	opencode.SetHeadersIdentity(headers, sessionID, "", identity)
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

func TestClientOpenCodeIdentityIdentityLessDefaults(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(""))
	sessionID, identity := clientOpenCodeIdentity(req)
	if sessionID != "" || identity.SessionAffinity != "" || identity.Project != "" {
		t.Fatalf("identity-less extraction = %q %+v, want empty session/affinity/project (fallbacks happen downstream)", sessionID, identity)
	}
	// A non-opencode UA from an identity-less caller must not be forwarded;
	// the gateway soft-rejects it with a 429 loop (replayed live).
	req.Header.Set("User-Agent", "Go-http-client/1.1")
	if _, identity = clientOpenCodeIdentity(req); identity.UserAgent != "" {
		t.Fatalf("identity-less client UA forwarded: %q, want empty for OpenCode UA fallback", identity.UserAgent)
	}
	// Genuine client identity is still parsed verbatim.
	req.Header.Set("X-Opencode-Session-Id", "ses_d820edd22ffdv1ii2r1NQymyfz")
	req.Header.Set("X-Opencode-Project", "9cb33c08a1f53d81899c5c7333ad5e7d60d8b919")
	sessionID, identity = clientOpenCodeIdentity(req)
	if sessionID != "ses_d820edd22ffdv1ii2r1NQymyfz" || identity.Project != "9cb33c08a1f53d81899c5c7333ad5e7d60d8b919" {
		t.Fatalf("genuine identity not preserved: %q %+v", sessionID, identity)
	}
	// With the stable pair configured, identity-less requests reuse it
	// instead of minting a fresh session per send.
	t.Setenv("OPENCODE_SYNTHETIC_AFFINITY", "ses_d81add3a9ffe6Fo2EQbe30VU6X")
	t.Setenv("OPENCODE_SYNTHETIC_PROJECT", "3244c7fd0e21f6c30b147c75d4aec0cccc36ec68")
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(""))
	sessionID, identity = clientOpenCodeIdentity(req)
	if sessionID != "ses_d81add3a9ffe6Fo2EQbe30VU6X" || identity.SessionAffinity != sessionID || identity.Project != "3244c7fd0e21f6c30b147c75d4aec0cccc36ec68" {
		t.Fatalf("configured stable pair not applied: %q %+v", sessionID, identity)
	}
}
