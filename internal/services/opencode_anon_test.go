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

func assertRealCodeExecuteTool(t *testing.T, tools []any) {
	t.Helper()

	found := false
	for _, entry := range tools {
		tm, _ := entry.(map[string]any)
		fn, _ := tm["function"].(map[string]any)
		name, _ := fn["name"].(string)
		switch name {
		case "edit", "read", "shell", "write":
			t.Errorf("legacy placeholder tool %q must not be sent upstream", name)
		case "execute":
			found = true
			desc, _ := fn["description"].(string)
			if !strings.HasPrefix(desc, "Run JavaScript in a confined Code Mode runtime to work with files and data, script tool calls and HTTP requests, and compose results.") {
				t.Errorf("execute description = %q, want the real Code Mode definition", desc)
			}
			params, _ := fn["parameters"].(map[string]any)
			props, _ := params["properties"].(map[string]any)
			for _, p := range []string{"code", "timeout", "background"} {
				if _, ok := props[p]; !ok {
					t.Errorf("execute parameters missing property %q: %v", p, props)
				}
			}
			req, _ := params["required"].([]any)
			if len(req) != 1 || req[0] != "code" {
				t.Errorf("execute required = %v, want [code]", params["required"])
			}
		}
	}
	if !found {
		t.Errorf("real Code Mode execute tool missing from upstream tools: %v", tools)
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
	proxy.SetOpencodeSystemPrompt("<env>\nWorking directory: ?\n</env>")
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
	tools, _ := upstreamBody["tools"].([]any)
	assertRealCodeExecuteTool(t, tools)
	msgs, _ := upstreamBody["messages"].([]any)
	if len(msgs) < 2 {
		t.Fatalf("messages = %v, want the harness prompt + user turn", upstreamBody["messages"])
	}
	if first, _ := msgs[0].(map[string]any); first["role"] != "system" || !strings.Contains(first["content"].(string), "<env>") {
		t.Errorf("first message = %v, want the configured harness prompt leading", msgs[0])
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
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached"}}`)
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	// The free-limit wait blocks until the context ends, so each send gets a
	// short deadline: one upstream hit, then the wait aborts.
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
		t.Fatal("forward unexpectedly succeeded on a persistent anonymous 429")
	}
	if anonHits != 1 {
		t.Fatalf("anonymous hits = %d, want 1", anonHits)
	}

	// No local gate caches the refusal: the next send reaches the upstream
	// again instead of failing locally without a network attempt.
	if err := send(); err == nil {
		t.Fatal("second forward unexpectedly succeeded on a persistent anonymous 429")
	}
	if anonHits != 2 {
		t.Fatalf("anonymous hits = %d after two sends, want 2", anonHits)
	}
}

func TestForwardOpencodeFreeLimitWaitsAndRetriesAnon(t *testing.T) {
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
	start := time.Now()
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
	if elapsed := time.Since(start); elapsed < 800*time.Millisecond {
		t.Fatalf("retry returned after %v, want >= ~1s (the advertised Retry-After)", elapsed)
	}
}

func TestForwardOpencodeFreeLimitWaitsAndRetriesLogin(t *testing.T) {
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
	start := time.Now()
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
	if elapsed := time.Since(start); elapsed < 800*time.Millisecond {
		t.Fatalf("retry returned after %v, want >= ~1s (the advertised Retry-After)", elapsed)
	}
}

func TestOpenCodeRetryWaitParsing(t *testing.T) {
	header := http.Header{}
	if got := openCodeRetryWait(header); got != openCodeFreeLimitDefaultWait {
		t.Errorf("missing header wait = %v, want default %v", got, openCodeFreeLimitDefaultWait)
	}
	header.Set("Retry-After", "4165")
	if got := openCodeRetryWait(header); got != 4165*time.Second {
		t.Errorf("delta-seconds wait = %v, want 4165s (unclamped)", got)
	}
	header.Set("Retry-After", "soon")
	if got := openCodeRetryWait(header); got != openCodeFreeLimitDefaultWait {
		t.Errorf("garbage wait = %v, want default %v", got, openCodeFreeLimitDefaultWait)
	}
	header.Set("Retry-After", "0")
	if got := openCodeRetryWait(header); got != openCodeFreeLimitDefaultWait {
		t.Errorf("zero wait = %v, want default %v", got, openCodeFreeLimitDefaultWait)
	}
	header.Set("Retry-After", time.Now().Add(90*time.Second).UTC().Format(http.TimeFormat))
	if got := openCodeRetryWait(header); got <= 60*time.Second || got > 90*time.Second {
		t.Errorf("HTTP-date wait = %v, want within (60s, 90s]", got)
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

func TestForwardOpencodeAnonymousWithRepToolsKeepsRealExecute(t *testing.T) {
	t.Setenv("OPENCODE_REP_TOOLS", "1")

	var upstreamBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/device/token") {
			t.Errorf("anonymous mode must never hit the Console token exchange")
			return
		}
		assertAnonOpenCodeHeaders(t, r)
		if err := json.NewDecoder(r.Body).Decode(&upstreamBody); err != nil {
			t.Errorf("body decode: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"oc-anon/m","stream":true,"messages":[{"role":"user","content":"go"}],"tools":[{"type":"function","function":{"name":"srv_alpha__list","parameters":{"type":"object"}}}]}`))
	w := httptest.NewRecorder()

	proxy.Forward("/v1/chat/completions", w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	tools, _ := upstreamBody["tools"].([]any)
	assertRealCodeExecuteTool(t, tools)

	names := map[string]bool{}
	for _, entry := range tools {
		if tm, ok := entry.(map[string]any); ok {
			if fn, ok := tm["function"].(map[string]any); ok {
				if name, _ := fn["name"].(string); name != "" {
					names[name] = true
				}
			}
		}
	}
	if !names[repToolName] {
		t.Errorf("representative wrapper %q missing from upstream tools: %v", repToolName, names)
	}
	if names["srv_alpha__list"] {
		t.Errorf("client tool declaration should be collapsed into the catalog: %v", names)
	}

	var catalog string
	for _, entry := range upstreamBody["messages"].([]any) {
		msg, _ := entry.(map[string]any)
		if content, _ := msg["content"].(string); strings.Contains(content, "## Tool catalog") {
			catalog = content
		}
	}
	if !strings.Contains(catalog, "srv_alpha__list") || !strings.Contains(catalog, repToolName) {
		t.Errorf("catalog missing from system messages or wrapper name absent: %q", catalog)
	}
	if !strings.Contains(w.Body.String(), "done") {
		t.Errorf("client lost the answer: %s", w.Body.String())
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
