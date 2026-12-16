package services

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"routerllm/internal/config"
	"routerllm/internal/model"
	"routerllm/internal/opencode"
	"routerllm/internal/provider"
)

// opencodeAnonRegistry builds a style-opencode registry in the given
// opencode_auth mode. Keys are the account refresh tokens (empty for
// anonymous-only setups).
func opencodeAnonRegistry(upstream *httptest.Server, authMode string, keys ...string) *provider.Registry {
	return provider.NewRegistry([]config.ProviderConfig{{
		Name: "oc-anon", BaseURL: upstream.URL, Style: "opencode",
		OpencodeAuth: authMode, Keys: keys,
	}}, []model.Rule{{
		ModelID: "oc-anon/m", Routes: []model.Spec{{Provider: "oc-anon", Model: "up-model"}},
	}}, time.Minute)
}

// newOpencodeAnonProxy adds the account store and manager bolt needs for the
// login leg, mirroring newOpencodeTestProxy.
func newOpencodeAnonProxy(t *testing.T, upstream *httptest.Server, registry *provider.Registry) *Proxy {
	t.Helper()

	storePath := filepath.Join(t.TempDir(), "opencode-accounts.json")
	t.Setenv("OPENCODE_ACCOUNTS_FILE", storePath)
	store, err := opencode.LoadAccountStore(storePath)
	if err != nil {
		t.Fatalf("LoadAccountStore: %v", err)
	}
	if err := store.Add(opencode.Account{
		AccountID: "u-1", Email: "dev@example.test", RefreshToken: "oc_refresh_token",
		Server: upstream.URL, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	proxy := NewProxy(registry, upstream.Client(), log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	proxy.opencodeMu.Lock()
	proxy.opencodeManagers[upstream.URL] = opencode.NewManager(&opencode.Client{
		HTTPClient: upstream.Client(), Server: upstream.URL,
	}, store)
	proxy.opencodeMu.Unlock()

	return proxy
}

// assertAnonOpenCodeHeaders enforces the identity set with the signed-out
// placeholder credential instead of a Console access token.
func assertAnonOpenCodeHeaders(t *testing.T, r *http.Request) {
	t.Helper()

	assertOpenCodeIdentity(t, r)
	if got := r.Header.Get("Authorization"); got != "Bearer "+opencodeAnonKey {
		t.Errorf("Authorization = %q, want Bearer %s", got, opencodeAnonKey)
	}
}

func anonChatBody() map[string]any {
	return map[string]any{
		"model":    "oc-anon/m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
}

func TestForwardOpencodeAnonymousSendsPublicKey(t *testing.T) {
	tokenExchangeHits := 0
	var upstreamBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/device/token") {
			tokenExchangeHits++
			t.Errorf("anonymous mode must never hit the Console token exchange")
			return
		}
		assertAnonOpenCodeHeaders(t, r)
		if err := json.NewDecoder(r.Body).Decode(&upstreamBody); err != nil {
			t.Errorf("body decode: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if tokenExchangeHits != 0 {
		t.Fatalf("token exchange hit %d times, want 0", tokenExchangeHits)
	}
	// Passthrough: nothing is injected for opencode legs — the upstream body
	// is the client body (anonChatBody has one user turn and no tools).
	tools, _ := upstreamBody["tools"].([]any)
	if len(tools) != 1 {
		t.Errorf("upstream tools = %d, want exactly the injected execute tool", len(tools))
	}
	if upstreamBody["model"] != "up-model" {
		t.Errorf("upstream model = %v, want the route model", upstreamBody["model"])
	}
	msgs, _ := upstreamBody["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages = %v, want the client's single user turn only", upstreamBody["messages"])
	}
	if first, _ := msgs[0].(map[string]any); first["role"] != "user" {
		t.Errorf("first message = %v, want the client user turn untouched", msgs[0])
	}
}

func TestForwardOpencodeBoltFallsBackToLogin(t *testing.T) {
	anonHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/device/token") {
			opencodeTokenExchange(w, r)
			return
		}
		if r.Header.Get("Authorization") == "Bearer "+opencodeAnonKey {
			anonHits++
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached. Free models work in OpenCode"}}`)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer oc_access_token" {
			t.Errorf("login attempt Authorization = %q, want Bearer oc_access_token", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := newOpencodeAnonProxy(t, upstream, opencodeAnonRegistry(upstream, "bolt", "oc_refresh_token"))
	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 via the login leg", resp.StatusCode)
	}
	if anonHits != 1 {
		t.Fatalf("anonymous hits = %d, want 1", anonHits)
	}
	// Second request: there is no local gate, so anonymous is tried again
	// (and refused again) before the login pool serves. The gateway, not a
	// cached verdict, decides every attempt.
	resp2, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()

	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second status = %d, want 200", resp2.StatusCode)
	}
	if anonHits != 2 {
		t.Fatalf("anonymous hits = %d after two sends, want 2 (one fresh attempt per request)", anonHits)
	}
}

func TestForwardOpencodeAnonymousOnlySurfaces429(t *testing.T) {
	anonHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/device/token") {
			t.Errorf("anonymous-only mode must never hit the Console token exchange")
			return
		}
		anonHits++
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, opencodeLimitBody())
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("forward unexpectedly succeeded on a persistent anonymous 429")
	}
	if anonHits != 3 {
		t.Fatalf("anonymous hits = %d, want 3 (the transient retry budget, then the 429 surfaces)", anonHits)
	}
}

func TestForwardOpencode429RetriesAnonTransiently(t *testing.T) {
	hits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/device/token") {
			t.Errorf("anonymous mode must never hit the Console token exchange")
			return
		}
		hits++
		if hits == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the waited retry", resp.StatusCode)
	}
	if hits != 2 {
		t.Fatalf("upstream hits = %d, want 2 (429, wait Retry-After, retry)", hits)
	}
}

func TestForwardOpencode429RetriesLoginTransiently(t *testing.T) {
	hits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		opencodeTokenExchange(w, r)
		if strings.HasPrefix(r.URL.Path, "/auth/device/token") {
			return
		}
		hits++
		if hits == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := newOpencodeTestProxy(t, upstream, opencodeTestRegistry(upstream))
	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		map[string]any{
			"model":    "test-model",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the waited retry", resp.StatusCode)
	}
	if hits != 2 {
		t.Fatalf("upstream hits = %d, want 2 (429, wait Retry-After, retry same key)", hits)
	}
}

func TestForwardOpencodeAnonymous401NoGateNoRefresh(t *testing.T) {
	anonHits := 0
	exchangeHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/device/token") {
			exchangeHits++
			return
		}
		anonHits++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"AuthError","message":"Missing API key"}}`)
	}))
	defer upstream.Close()

	proxy := newOpencodeAnonProxy(t, upstream, opencodeAnonRegistry(upstream, "anonymous"))
	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("forward unexpectedly succeeded on an anonymous 401")
	}
	if anonHits != 1 {
		t.Fatalf("anonymous hits = %d, want 1 (a 401 must not burn the token-refresh retry)", anonHits)
	}
	if exchangeHits != 0 {
		t.Fatalf("token exchange hits = %d, want 0", exchangeHits)
	}
	// A 401 is not cached either: the next send makes a fresh anonymous
	// attempt (still without any Console exchange).
	resp2, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if resp2 != nil {
		resp2.Body.Close()
	}
	if err == nil {
		t.Fatal("second forward unexpectedly succeeded on an anonymous 401")
	}
	if anonHits != 2 {
		t.Fatalf("anonymous hits = %d after two sends, want 2", anonHits)
	}
	if exchangeHits != 0 {
		t.Fatalf("token exchange hits = %d, want 0", exchangeHits)
	}
}

func TestListProviderModelsAnonymousUsesPublicKey(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+opencodeAnonKey {
			t.Errorf("catalog Authorization = %q, want Bearer %s", got, opencodeAnonKey)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"m-free"},{"id":"m-paid"}]}`)
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	catalog, err := proxy.ListProviderModels(context.Background(), "oc-anon")
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Models) != 2 || catalog.Models[0] != "m-free" {
		t.Fatalf("models = %#v, want [m-free m-paid]", catalog.Models)
	}
}
