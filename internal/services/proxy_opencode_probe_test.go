package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"routerllm/internal/config"
	"routerllm/internal/model"
	"routerllm/internal/opencode"
	"routerllm/internal/provider"
)

type probeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f probeRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestOpenCodeProbeEnvelopeAndFreshIdentity(t *testing.T) {
	type capture struct {
		header               http.Header
		body                 []byte
		method, path, rawURL string
	}
	var mu sync.Mutex
	var captures []capture

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		captures = append(captures, capture{
			header: r.Header.Clone(),
			body:   body,
			method: r.Method,
			path:   r.URL.Path,
			rawURL: r.URL.RawQuery,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := &Proxy{client: upstream.Client(), log: log.New(io.Discard, "", 0)}
	pv := &provider.Provider{BaseURL: upstream.URL, Query: "?foo=bar"}

	first := proxy.probeOpenCode(context.Background(), pv, "Bearer access-token-1", "org-123")
	if first.Err != nil {
		t.Fatalf("first probe Err = %v, want nil", first.Err)
	}
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first probe status = %d, want 200", first.StatusCode)
	}
	if got := classifyOpenCodeProbe(first); got != rejectRequest {
		t.Fatalf("first probe cause = %q, want %q", got, rejectRequest)
	}

	second := proxy.probeOpenCode(context.Background(), pv, "Bearer access-token-2", "")
	if second.Err != nil {
		t.Fatalf("second probe Err = %v, want nil", second.Err)
	}

	mu.Lock()
	got := append([]capture(nil), captures...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("probe requests = %d, want 2", len(got))
	}

	wantAuth := []string{"Bearer access-token-1", "Bearer access-token-2"}
	wantOrg := []string{"org-123", ""}
	for i, c := range got {
		if c.method != http.MethodPost {
			t.Errorf("probe %d method = %q, want POST", i, c.method)
		}
		if c.path != "/v1/chat/completions" {
			t.Errorf("probe %d path = %q, want /v1/chat/completions", i, c.path)
		}
		if c.rawURL != "foo=bar" {
			t.Errorf("probe %d query = %q, want foo=bar", i, c.rawURL)
		}
		if !bytes.Equal(c.body, opencode.ProbeBody()) {
			t.Errorf("probe %d body differs from ProbeBody() (len=%d)", i, len(c.body))
		}
		if got := c.header.Get("Content-Type"); got != "application/json" {
			t.Errorf("probe %d Content-Type = %q, want application/json", i, got)
		}
		if got := c.header.Get("Authorization"); got != wantAuth[i] {
			t.Errorf("probe %d Authorization = %q, want %q", i, got, wantAuth[i])
		}
		if got := c.header.Get("x-opencode-org-id"); got != wantOrg[i] {
			t.Errorf("probe %d x-opencode-org-id = %q, want %q", i, got, wantOrg[i])
		}
		assertOpenCodeIdentity(t, &http.Request{Header: c.header})
		if got := c.header.Get("x-opencode-parent-session-id"); got != "" {
			t.Errorf("probe %d x-opencode-parent-session-id = %q, want empty", i, got)
		}
	}

	firstH, secondH := got[0].header, got[1].header
	for _, name := range []string{"x-opencode-session", "x-opencode-session-id", "x-opencode-project", "b3", "traceparent"} {
		if firstH.Get(name) == secondH.Get(name) {
			t.Errorf("probe identity %s reused across probes: %q", name, firstH.Get(name))
		}
	}
	if firstH.Get("x-opencode-session") != firstH.Get("x-opencode-session-id") {
		t.Errorf("x-opencode-session = %q, x-opencode-session-id = %q, want same canonical session",
			firstH.Get("x-opencode-session"), firstH.Get("x-opencode-session-id"))
	}
}

func TestOpenCodeProbeTimeoutAndCancellation(t *testing.T) {
	t.Run("derives 20s deadline from context", func(t *testing.T) {
		var calls int
		var deadline time.Time

		proxy := &Proxy{
			client: &http.Client{Transport: probeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				dl, ok := req.Context().Deadline()
				if !ok {
					t.Error("probe request has no deadline")
				}
				deadline = dl
				return nil, errors.New("probe transport boom")
			})},
			log: log.New(io.Discard, "", 0),
		}
		pv := &provider.Provider{BaseURL: "https://probe.invalid"}

		res := proxy.probeOpenCode(context.Background(), pv, "Bearer secret-token", "")
		if res.Err == nil {
			t.Fatal("probe Err = nil, want transport error")
		}
		if got := classifyOpenCodeProbe(res); got != rejectInconclusive {
			t.Fatalf("transport error cause = %q, want %q", got, rejectInconclusive)
		}
		if calls != 1 {
			t.Fatalf("transport calls = %d, want 1 (no retry)", calls)
		}
		remaining := time.Until(deadline)
		if remaining <= 19*time.Second || remaining > openCodeProbeTimeout+time.Second {
			t.Fatalf("probe deadline remaining = %v, want <= %v and ~20s", remaining, openCodeProbeTimeout)
		}
	})

	t.Run("shorter parent deadline wins", func(t *testing.T) {
		var remaining time.Duration
		proxy := &Proxy{
			client: &http.Client{Transport: probeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				dl, ok := req.Context().Deadline()
				if !ok {
					t.Error("probe request has no deadline")
				}
				remaining = time.Until(dl)
				return nil, context.DeadlineExceeded
			})},
			log: log.New(io.Discard, "", 0),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		res := proxy.probeOpenCode(ctx, &provider.Provider{BaseURL: "https://probe.invalid"}, "Bearer token", "")
		if res.Err == nil {
			t.Fatal("probe Err = nil, want error")
		}
		if !errors.Is(res.Err, context.DeadlineExceeded) {
			t.Fatalf("probe Err = %v, want context.DeadlineExceeded", res.Err)
		}
		if remaining <= 0 || remaining > 2*time.Second {
			t.Fatalf("probe deadline remaining = %v, want the parent's short deadline", remaining)
		}
	})

	t.Run("cancellation propagates promptly", func(t *testing.T) {
		started := make(chan struct{})
		resultCh := make(chan openCodeProbeResult, 1)
		proxy := &Proxy{
			client: &http.Client{Transport: probeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				close(started)
				<-req.Context().Done()
				return nil, req.Context().Err()
			})},
			log: log.New(io.Discard, "", 0),
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			resultCh <- proxy.probeOpenCode(ctx, &provider.Provider{BaseURL: "https://probe.invalid"}, "Bearer token", "")
		}()

		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("probe transport never started")
		}
		cancel()

		select {
		case res := <-resultCh:
			if res.Err == nil {
				t.Fatal("probe Err = nil, want cancellation error")
			}
			if !errors.Is(res.Err, context.Canceled) {
				t.Fatalf("probe Err = %v, want context.Canceled", res.Err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("probe did not return promptly after cancellation")
		}
	})
}

func TestOpenCodeRejectInitialProbeFailsClosed(t *testing.T) {
	leakTerms := []string{"opencode", "warp", "bucket", "quota", "credential", "provider", "free"}

	tests := []struct {
		name        string
		probeStatus int
		probeBody   string
		wantStatus  int
		wantCode    string
		wantMessage string
	}{
		{
			name:        "clean 2xx is request rejected",
			probeStatus: http.StatusOK,
			probeBody:   "data: [DONE]\n\n",
			wantStatus:  http.StatusBadRequest,
			wantCode:    "invalid_request",
			wantMessage: "request rejected: invalid request format or tool definitions",
		},
		{
			name:        "embedded error frame is upstream error",
			probeStatus: http.StatusOK,
			probeBody:   "data: {\"error\":{\"code\":\"stream_error\",\"message\":\"boom\"}}\n\n",
			wantStatus:  http.StatusBadGateway,
			wantCode:    "upstream_error",
			wantMessage: "service temporarily unavailable, please retry shortly",
		},
		{
			name:        "probe 401 is auth rejected",
			probeStatus: http.StatusUnauthorized,
			probeBody:   `{"error":"unauthorized"}`,
			wantStatus:  http.StatusBadGateway,
			wantCode:    "upstream_error",
			wantMessage: "service temporarily unavailable, please retry shortly",
		},
		{
			name:        "probe 403 is auth rejected",
			probeStatus: http.StatusForbidden,
			probeBody:   `{"error":"forbidden"}`,
			wantStatus:  http.StatusBadGateway,
			wantCode:    "upstream_error",
			wantMessage: "service temporarily unavailable, please retry shortly",
		},
		{
			name:        "probe plain 429 is rate limited",
			probeStatus: http.StatusTooManyRequests,
			probeBody:   `{"error":{"type":"RateLimitError","message":"slow down"}}`,
			wantStatus:  http.StatusTooManyRequests,
			wantCode:    "rate_limited",
			wantMessage: "rate limit exceeded, please retry later",
		},
		{
			name:        "probe 500 is upstream error",
			probeStatus: http.StatusInternalServerError,
			probeBody:   `{"error":"boom"}`,
			wantStatus:  http.StatusBadGateway,
			wantCode:    "upstream_error",
			wantMessage: "service temporarily unavailable, please retry shortly",
		},
		{
			name:        "probe unexpected 400 is inconclusive",
			probeStatus: http.StatusBadRequest,
			probeBody:   `{"error":"unexpected"}`,
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    "model_overloaded",
			wantMessage: "model is currently overloaded, please retry shortly",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var realHits, probeHits atomic.Int64

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if bytes.Equal(body, opencode.ProbeBody()) {
					probeHits.Add(1)
					if tt.probeStatus == http.StatusOK {
						w.Header().Set("Content-Type", "text/event-stream")
					}
					w.WriteHeader(tt.probeStatus)
					_, _ = io.WriteString(w, tt.probeBody)

					return
				}
				realHits.Add(1)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, opencodeLimitBody())
			}))
			defer upstream.Close()

			proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
				log.New(io.Discard, "", 0), false, false, false, false, nil, "")
			rotator := &fakeWarpRotator{rotate: true, bucket: "bucket-0"}
			proxy.SetWarp(rotator)

			raw, err := json.Marshal(anonChatBody())
			if err != nil {
				t.Fatalf("marshal request: %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
			req.Header.Set("X-Request-ID", "req-initial-fail-closed")
			rec := httptest.NewRecorder()
			proxy.Forward("/v1/chat/completions", rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tt.wantStatus, rec.Body.String())
			}
			var out struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode response: %v (body=%q)", err, rec.Body.String())
			}
			if out.Error.Code != tt.wantCode {
				t.Fatalf("error code = %q, want %q", out.Error.Code, tt.wantCode)
			}
			if out.Error.Message != tt.wantMessage {
				t.Fatalf("error message = %q, want %q", out.Error.Message, tt.wantMessage)
			}
			lowerBody := strings.ToLower(rec.Body.String())
			for _, term := range leakTerms {
				if strings.Contains(lowerBody, term) {
					t.Fatalf("client body leaks %q: %s", term, rec.Body.String())
				}
			}
			if realHits.Load() != 1 {
				t.Fatalf("real hits = %d, want 1", realHits.Load())
			}
			if probeHits.Load() != 1 {
				t.Fatalf("probe hits = %d, want 1", probeHits.Load())
			}
			if got := rotator.RotationCount(); got != 0 {
				t.Fatalf("rotations = %d, want 0 for fail-closed diagnosis", got)
			}
			if rotator.IsSpent("bucket-0") {
				t.Fatal("bucket-0 was marked spent on a fail-closed diagnosis")
			}
		})
	}
}

func TestOpenCodeRejectEmbeddedQuotaFrameRotates(t *testing.T) {
	rotator := &fakeWarpRotator{rotate: true, bucket: "bucket-0"}
	var realHits, probeHits atomic.Int64

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		isProbe := bytes.Equal(body, opencode.ProbeBody())
		if isProbe {
			probeHits.Add(1)
			if rotator.Bucket() == "bucket-0" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"type\":\"error\",\"error\":{\"type\":\"FreeUsageLimitError\",\"message\":\"limit\"}}\n\n")

				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")

			return
		}
		realHits.Add(1)
		if rotator.Bucket() == "bucket-0" {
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
	proxy.SetWarp(rotator)

	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if err != nil {
		t.Fatalf("ForwardRaw: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after embedded quota frame triggered rotation", resp.StatusCode)
	}
	if realHits.Load() != 2 {
		t.Fatalf("real hits = %d, want 2 (429, rotated retry)", realHits.Load())
	}
	if probeHits.Load() != 2 {
		t.Fatalf("probe hits = %d, want 2 (embedded quota frame, healthy new bucket)", probeHits.Load())
	}
	if got := rotator.RotationCount(); got != 1 {
		t.Fatalf("rotations = %d, want 1", got)
	}
	if !rotator.IsSpent("bucket-0") {
		t.Fatal("bucket-0 was not marked spent")
	}
	if rotator.IsSpent("bucket-1") {
		t.Fatal("bucket-1 was marked spent after a healthy post-rotate probe")
	}
}

func TestOpenCodePostRotateProbeFailureFailsClosed(t *testing.T) {
	leakTerms := []string{"opencode", "warp", "bucket", "quota", "credential", "provider", "free"}
	rotator := &fakeWarpRotator{rotate: true, bucket: "bucket-0"}
	var realHits, probeHits atomic.Int64

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		isProbe := bytes.Equal(body, opencode.ProbeBody())
		if isProbe {
			probeHits.Add(1)
			if rotator.Bucket() == "bucket-0" {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, opencodeLimitBody())

				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"probe boom"}`)

			return
		}
		realHits.Add(1)
		if rotator.Bucket() == "bucket-0" {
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
	proxy.SetWarp(rotator)

	raw, err := json.Marshal(anonChatBody())
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	proxy.Forward("/v1/chat/completions", rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body=%s)", rec.Code, rec.Body.String())
	}
	lowerBody := strings.ToLower(rec.Body.String())
	for _, term := range leakTerms {
		if strings.Contains(lowerBody, term) {
			t.Fatalf("client body leaks %q: %s", term, rec.Body.String())
		}
	}
	if realHits.Load() != 1 {
		t.Fatalf("real hits = %d, want 1 (no replay after failed post-rotate probe)", realHits.Load())
	}
	if probeHits.Load() != 2 {
		t.Fatalf("probe hits = %d, want 2 (old bucket quota, new bucket 500)", probeHits.Load())
	}
	if got := rotator.RotationCount(); got != 1 {
		t.Fatalf("rotations = %d, want 1", got)
	}
	if !rotator.IsSpent("bucket-0") {
		t.Fatal("bucket-0 was not marked spent")
	}
	if rotator.IsSpent("bucket-1") {
		t.Fatal("bucket-1 was marked spent after a rejected post-rotate probe")
	}
}

func TestOpenCodeStale429ReplaysVerifiedBucketWithoutProbeOrRotation(t *testing.T) {
	rotator := &fakeWarpRotator{rotate: true, bucket: "bucket-0"}
	var realHits, probeHits atomic.Int64
	r2Landed := make(chan struct{})
	releaseR2 := make(chan struct{})
	var r2Once sync.Once

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Equal(body, opencode.ProbeBody()) {
			probeHits.Add(1)
			if rotator.Bucket() == "bucket-0" {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, opencodeLimitBody())

				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")

			return
		}
		realHits.Add(1)
		if bytes.Contains(body, []byte(`"STALE-R2"`)) && rotator.Bucket() == "bucket-0" {
			r2Once.Do(func() { close(r2Landed) })
			<-releaseR2
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())

			return
		}
		if rotator.Bucket() == "bucket-0" {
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
	proxy.SetWarp(rotator)

	r2Done := make(chan error, 1)
	go func() {
		resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
			httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
			map[string]any{
				"model":    "oc-anon/m",
				"messages": []any{map[string]any{"role": "user", "content": "STALE-R2"}},
			})
		if resp != nil {
			if status := resp.StatusCode; status != http.StatusOK {
				err = errors.New("stale request status " + http.StatusText(status))
			}
			resp.Body.Close()
		}
		r2Done <- err
	}()

	select {
	case <-r2Landed:
	case <-time.After(5 * time.Second):
		close(releaseR2)
		t.Fatal("second request never landed on the old bucket")
	}

	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		map[string]any{
			"model":    "oc-anon/m",
			"messages": []any{map[string]any{"role": "user", "content": "R1"}},
		})
	if err != nil {
		close(releaseR2)
		t.Fatalf("first ForwardRaw: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		close(releaseR2)
		resp.Body.Close()
		t.Fatalf("first status = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	close(releaseR2)
	select {
	case err := <-r2Done:
		if err != nil {
			t.Fatalf("stale request: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stale request did not finish")
	}

	if got := realHits.Load(); got != 4 {
		t.Fatalf("real hits = %d, want 4 (two initial 429s, two replays)", got)
	}
	if got := probeHits.Load(); got != 2 {
		t.Fatalf("probe hits = %d, want 2 (old bucket quota, new bucket healthy; stale 429 must not probe)", got)
	}
	if got := rotator.RotationCount(); got != 1 {
		t.Fatalf("rotations = %d, want 1 (stale 429 must not trigger another round)", got)
	}
	if !rotator.IsSpent("bucket-0") {
		t.Fatal("bucket-0 was not marked spent")
	}
	if rotator.IsSpent("bucket-1") {
		t.Fatal("bucket-1 was marked spent by the stale 429")
	}
}

func TestOpenCodeDifferentCredentialWaiterProbesOwnCredentialBeforeReplay(t *testing.T) {
	rotator := &fakeWarpRotator{rotate: true, bucket: "bucket-0"}
	blockCh := make(chan struct{})
	enteredCh := make(chan struct{}, 1)
	rotator.blockCh = blockCh
	rotator.enteredCh = enteredCh

	var mu sync.Mutex
	oldProbeAuths := map[string]int{}
	newProbeAuths := map[string]int{}
	var oldRealHits, newRealHits atomic.Int64

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/device/token") {
			opencodeTokenExchange(w, r)

			return
		}
		body, _ := io.ReadAll(r.Body)
		auth := r.Header.Get("Authorization")
		isProbe := bytes.Equal(body, opencode.ProbeBody())
		if rotator.Bucket() == "bucket-0" {
			if isProbe {
				mu.Lock()
				oldProbeAuths[auth]++
				mu.Unlock()
			} else {
				oldRealHits.Add(1)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())

			return
		}
		if isProbe {
			mu.Lock()
			newProbeAuths[auth]++
			mu.Unlock()
		} else {
			newRealHits.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	registry := provider.NewRegistry([]config.ProviderConfig{
		{Name: "oc-pub", BaseURL: upstream.URL, Style: "opencode", OpencodeAuth: "anonymous"},
		{Name: "oc-login", BaseURL: upstream.URL, Style: "opencode", Keys: []string{"oc_refresh_token"}},
	}, []model.Rule{
		{ModelID: "m-pub", Routes: []model.Spec{{Provider: "oc-pub", Model: "up-model"}}},
		{ModelID: "m-login", Routes: []model.Spec{{Provider: "oc-login", Model: "up-model"}}},
	}, time.Minute)

	proxy := newOpencodeAnonProxy(t, upstream, registry)
	var logBuf bytes.Buffer
	proxy.log = log.New(&logBuf, "", 0)
	proxy.SetWarp(rotator)

	type result struct {
		err    error
		status int
	}
	results := make(chan result, 2)
	send := func(modelID string) {
		resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
			httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
			map[string]any{
				"model":    modelID,
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			})
		status := 0
		if resp != nil {
			status = resp.StatusCode
			resp.Body.Close()
		}
		results <- result{err: err, status: status}
	}
	releaseOnce := sync.OnceFunc(func() { close(blockCh) })
	defer releaseOnce()

	waitUntil := func(cond func() bool, msg string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatal(msg)
	}

	// The anonymous request leads the round and holds the rotation open; the
	// login request arrives while the round is in progress, so it waits as a
	// waiter instead of probing the old bucket.
	go send("m-pub")
	select {
	case <-enteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("rotation leader never started")
	}
	go send("m-login")
	waitUntil(func() bool {
		return oldRealHits.Load() >= 2
	}, "login real request never landed on the old bucket")
	releaseOnce()

	for range 2 {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatalf("request error: %v", r.err)
			}
			if r.status != http.StatusOK {
				t.Fatalf("status = %d, want 200", r.status)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("request did not finish")
		}
	}

	if got := rotator.RotationCount(); got != 1 {
		t.Fatalf("rotations = %d, want 1", got)
	}
	if got := oldRealHits.Load(); got != 2 {
		t.Fatalf("old bucket real hits = %d, want 2", got)
	}
	if got := newRealHits.Load(); got != 2 {
		t.Fatalf("new bucket real hits = %d, want 2 (both requests replayed)", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if oldProbeAuths["Bearer "+opencodeAnonKey] != 1 || oldProbeAuths["Bearer oc_access_token"] != 0 {
		t.Fatalf("old bucket probes = %v, want only the leader's public probe (login waits during rotation)", oldProbeAuths)
	}
	for _, auth := range []string{"Bearer " + opencodeAnonKey, "Bearer oc_access_token"} {
		if newProbeAuths[auth] != 1 {
			t.Fatalf("new bucket probes for %q = %d, want 1 (each credential verifies the new bucket before replay); old=%v new=%v logs:\n%s", auth, newProbeAuths[auth], oldProbeAuths, newProbeAuths, logBuf.String())
		}
	}
	if !rotator.IsSpent("bucket-0") {
		t.Fatal("bucket-0 was not marked spent")
	}
	if rotator.IsSpent("bucket-1") {
		t.Fatal("bucket-1 was marked spent")
	}
}

func TestOpenCodeRejectContextCancelExitsPromptly(t *testing.T) {
	t.Run("cancel while probe is in flight", func(t *testing.T) {
		probeStarted := make(chan struct{}, 1)
		releaseHandler := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if bytes.Equal(body, opencode.ProbeBody()) {
				select {
				case probeStarted <- struct{}{}:
				default:
				}
				select {
				case <-r.Context().Done():
				case <-releaseHandler:
				}

				return
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())
		}))
		defer func() {
			close(releaseHandler)
			upstream.Close()
		}()

		proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
			log.New(io.Discard, "", 0), false, false, false, false, nil, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")).WithContext(ctx)
			resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions", req, anonChatBody())
			if resp != nil {
				resp.Body.Close()
			}
			done <- err
		}()

		select {
		case <-probeStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("probe never started")
		}
		cancel()

		select {
		case err := <-done:
			if !errors.Is(err, errRequestCancelled) {
				t.Fatalf("ForwardRaw error = %v, want errRequestCancelled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ForwardRaw did not exit promptly after cancellation")
		}
	})

	t.Run("cancel during policy wait", func(t *testing.T) {
		probeSeen := make(chan struct{}, 1)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if bytes.Equal(body, opencode.ProbeBody()) {
				select {
				case probeSeen <- struct{}{}:
				default:
				}
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())
		}))
		defer upstream.Close()

		proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
			log.New(io.Discard, "", 0), false, false, false, false, nil, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")).WithContext(ctx)
			resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions", req, anonChatBody())
			if resp != nil {
				resp.Body.Close()
			}
			done <- err
		}()

		select {
		case <-probeSeen:
		case <-time.After(5 * time.Second):
			t.Fatal("probe never arrived")
		}
		cancel()

		select {
		case err := <-done:
			if !errors.Is(err, errRequestCancelled) {
				t.Fatalf("ForwardRaw error = %v, want errRequestCancelled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ForwardRaw did not exit promptly after cancellation during wait")
		}
	})
}

func TestOpenCodeRejectFailClosedLogPrivacyAndShapeHints(t *testing.T) {
	var probeHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/device/token") {
			opencodeTokenExchange(w, r)

			return
		}
		body, _ := io.ReadAll(r.Body)
		if bytes.Equal(body, opencode.ProbeBody()) {
			probeHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")

			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, opencodeLimitBody())
	}))
	defer upstream.Close()

	proxy := newOpencodeAnonProxy(t, upstream, opencodeAnonRegistry(upstream, "", "oc_refresh_token"))
	var logBuf bytes.Buffer
	proxy.log = log.New(&logBuf, "", 0)
	rotator := &fakeWarpRotator{rotate: true, bucket: "bucket-0"}
	proxy.SetWarp(rotator)

	raw, err := json.Marshal(map[string]any{
		"model":       "oc-anon/m",
		"messages":    []any{map[string]any{"role": "user", "content": "CLIENT_BODY_SENTINEL"}},
		"max_tokens":  1,
		"tool_choice": "required",
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("X-Request-ID", "req-log-privacy")
	rec := httptest.NewRecorder()
	proxy.Forward("/v1/chat/completions", rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if probeHits.Load() != 1 {
		t.Fatalf("probe hits = %d, want 1", probeHits.Load())
	}
	logs := logBuf.String()
	for _, want := range []string{
		"request_id=req-log-privacy",
		"cred=login",
		"bucket=bucket-0",
		"cause=request_rejected",
		"action=fail_closed",
		"orig_status=429",
		"orig_error=FreeUsageLimitError",
		"shape_hints=",
		"max_tokens is below 16",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("diagnosis log missing %q:\n%s", want, logs)
		}
	}
	for _, secret := range []string{
		"oc_access_token",
		"oc_refresh_token",
		"Bearer ",
		"CLIENT_BODY_SENTINEL",
		"Working directory: ?",
	} {
		if strings.Contains(logs, secret) {
			t.Fatalf("diagnosis log leaks %q:\n%s", secret, logs)
		}
	}
}

func TestOpenCodeRejectHTTPStatus(t *testing.T) {
	tests := []struct {
		cause openCodeRejectCause
		want  int
	}{
		{rejectRequest, http.StatusBadRequest},
		{rejectQuotaExhausted, http.StatusTooManyRequests},
		{rejectRateLimited, http.StatusTooManyRequests},
		{rejectAuth, http.StatusBadGateway},
		{rejectUpstream, http.StatusBadGateway},
		{rejectInconclusive, http.StatusServiceUnavailable},
		{openCodeRejectCause("unknown"), http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		if got := openCodeRejectHTTPStatus(tt.cause); got != tt.want {
			t.Errorf("openCodeRejectHTTPStatus(%q) = %d, want %d", tt.cause, got, tt.want)
		}
	}
}
