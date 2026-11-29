package services

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"routerllm/internal/config"
	"routerllm/internal/model"
	"routerllm/internal/provider"
	"routerllm/internal/settings"
)

// shrinkKiloRetry replaces every fast delay with 1µs for the test's lifetime —
// ten attempts then spend at most ~9µs in sleeps.
func shrinkKiloRetry(t *testing.T) {
	t.Helper()
	prev := kiloFastDelays
	for i := range kiloFastDelays {
		kiloFastDelays[i] = time.Microsecond
	}
	t.Cleanup(func() { kiloFastDelays = prev })
}

func writeKiloAccounts(t *testing.T, token string) {
	t.Helper()
	accounts := filepath.Join(t.TempDir(), "kilo-accounts.json")
	body := `{"accounts":[{"accountId":"acc_1","token":"` + token + `","organizationId":"org-1","createdAt":"2026-01-01T00:00:00Z"}]}`
	if err := os.WriteFile(accounts, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KILO_ACCOUNTS_FILE", accounts)
}

// No Retry-After means re-issue almost immediately: the measured upstream
// error comes back in ~0.8s and the next request routes to a fresh provider.
func TestKiloFastDelayCurve(t *testing.T) {
	want := []time.Duration{
		0, 250 * time.Millisecond, 500 * time.Millisecond,
		time.Second, 2 * time.Second, 4 * time.Second,
		8 * time.Second, 8 * time.Second, 8 * time.Second,
	}
	if len(kiloFastDelays) != kiloRetryAttempts-1 {
		t.Fatalf("len(kiloFastDelays) = %d, want %d (no sleep after the last attempt)", len(kiloFastDelays), kiloRetryAttempts-1)
	}
	for i, expected := range want {
		if got := kiloRetryDelay(nil, i+1); got != expected {
			t.Fatalf("attempt %d delay = %v, want %v", i+1, got, expected)
		}
	}
	if got := kiloRetryDelay(nil, 0); got != 0 {
		t.Fatalf("attempt 0 delay = %v, want 0", got)
	}
	if got := kiloRetryDelay(nil, 100); got != 8*time.Second {
		t.Fatalf("attempt 100 delay = %v, want the 8s cap", got)
	}
}

func TestKiloRetryDelayHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("Retry-After-MS", "1500")
	if d := kiloRetryDelay(h, 1); d != 1500*time.Millisecond {
		t.Fatalf("Retry-After-MS delay = %v, want 1.5s", d)
	}

	h.Set("Retry-After-MS", "0") // the CLI accepts 0: retry immediately
	if d := kiloRetryDelay(h, 1); d != 0 {
		t.Fatalf("Retry-After-MS 0 delay = %v, want 0", d)
	}

	h.Del("Retry-After-MS")
	h.Set("Retry-After", "3")
	if d := kiloRetryDelay(h, 1); d != 3*time.Second {
		t.Fatalf("Retry-After seconds delay = %v, want 3s", d)
	}

	h.Set("Retry-After", "3600") // a real header is honoured, but capped
	if d := kiloRetryDelay(h, 1); d != kiloHeaderCap {
		t.Fatalf("Retry-After cap = %v, want %v", d, kiloHeaderCap)
	}
	h.Set("Retry-After-MS", "30000")
	if d := kiloRetryDelay(h, 1); d != kiloHeaderCap {
		t.Fatalf("Retry-After-MS cap = %v, want %v", d, kiloHeaderCap)
	}

	h.Del("Retry-After-MS")
	h.Set("Retry-After", time.Now().Add(20*time.Second).UTC().Format(http.TimeFormat))
	if d := kiloRetryDelay(h, 1); d <= 0 || d > kiloHeaderCap {
		t.Fatalf("Retry-After HTTP-date delay = %v, want (0, %v]", d, kiloHeaderCap)
	}

	h.Set("Retry-After", "soon") // unusable → fast table
	if d := kiloRetryDelay(h, 1); d != 0 {
		t.Fatalf("garbage Retry-After fell through = %v, want fast delay 0", d)
	}
}

// Kilo gets its own attempt count (10) regardless of the shared settings knob.
func TestForwardKiloRetriesTransientTenAttempts(t *testing.T) {
	shrinkKiloRetry(t)
	writeKiloAccounts(t, "tok_live")

	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 10 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"message":"model_overloaded"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(kiloRegistry(upstream.URL, "tok_live"), upstream.Client(), log.New(io.Discard, "", 0), false, false, false, true, nil, "")
	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions", httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")), map[string]any{
		"model":    "kilo/auto",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the retry window", resp.StatusCode)
	}
	if attempts != kiloRetryAttempts {
		t.Fatalf("upstream attempts = %d, want %d", attempts, kiloRetryAttempts)
	}
}

// Other styles keep the shared settings-backed retry: no kilo override leaks.
func TestForwardOpenAIRetryStaysAtSettingsAttempts(t *testing.T) {
	want := settings.Current().Retry.Attempts

	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"overloaded"}}`)
	}))
	defer upstream.Close()

	registry := provider.NewRegistry([]config.ProviderConfig{{
		Name: "up", BaseURL: upstream.URL, Style: "openai", Keys: []string{"sk-1"}, AuthMode: "bearer",
	}}, []model.Rule{{
		ModelID: "up/m", Routes: []model.Spec{{Provider: "up", Model: "m"}},
	}}, time.Minute)
	proxy := NewProxy(registry, upstream.Client(), log.New(io.Discard, "", 0), false, false, false, true, nil, "")

	resp, _, _, ferr := proxy.ForwardRaw("/v1/chat/completions", httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")), map[string]any{
		"model":    "up/m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if ferr == nil {
		t.Fatal("forward unexpectedly succeeded on a persistent 503")
	}
	if resp != nil {
		defer resp.Body.Close()
	}
	if attempts != want {
		t.Fatalf("upstream attempts = %d, want the settings value %d", attempts, want)
	}
}

// A 429 carrying Retry-After-MS overrides the fast table: proving the header
// won only needs a ceiling below the first non-zero table entry (250ms).
func TestForwardKiloHonorsRetryAfterHeader(t *testing.T) {
	writeKiloAccounts(t, "tok_live")

	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After-MS", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(kiloRegistry(upstream.URL, "tok_live"), upstream.Client(), log.New(io.Discard, "", 0), false, false, false, true, nil, "")
	start := time.Now()
	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions", httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")), map[string]any{
		"model":    "kilo/auto",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if attempts != 2 {
		t.Fatalf("upstream attempts = %d, want 2", attempts)
	}
	if elapsed := time.Since(start); elapsed >= 250*time.Millisecond {
		t.Fatalf("elapsed = %v, want < 250ms (header ignored?)", elapsed)
	}
}

const kiloOkStream = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"

// An SSE error frame behind an HTTP 200 must re-enter the retry loop; the
// final success stream must reach the client byte-for-byte.
func TestForwardKiloRetriesTwoHundredErrorFrame(t *testing.T) {
	shrinkKiloRetry(t)
	writeKiloAccounts(t, "tok_live")

	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Content-Type", "text/event-stream")
		if attempts < kiloRetryAttempts {
			_, _ = io.WriteString(w, upstreamErrorFrame)
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, kiloOkStream)
	}))
	defer upstream.Close()

	proxy := NewProxy(kiloRegistry(upstream.URL, "tok_live"), upstream.Client(), log.New(io.Discard, "", 0), false, false, false, true, nil, "")
	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions", httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")), map[string]any{
		"model":    "kilo/auto",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if attempts != kiloRetryAttempts {
		t.Fatalf("upstream attempts = %d, want %d", attempts, kiloRetryAttempts)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != kiloOkStream {
		t.Fatalf("replayed stream = %q, want %q", body, kiloOkStream)
	}
}

// Peeking must not duplicate, drop, or reorder bytes when the first frame is
// an ordinary chunk; the response is served on the first attempt.
func TestForwardKiloNonErrorFirstFrameReplayedVerbatim(t *testing.T) {
	writeKiloAccounts(t, "tok_live")

	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, kiloOkStream)
	}))
	defer upstream.Close()

	proxy := NewProxy(kiloRegistry(upstream.URL, "tok_live"), upstream.Client(), log.New(io.Discard, "", 0), false, false, false, true, nil, "")
	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions", httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")), map[string]any{
		"model":    "kilo/auto",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if attempts != 1 {
		t.Fatalf("upstream attempts = %d, want 1", attempts)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != kiloOkStream {
		t.Fatalf("replayed stream = %q, want %q", body, kiloOkStream)
	}
}

// Nine delays before ten attempts: a tenth sleep would push the elapsed time
// past the 9 × 50ms threshold and catch an off-by-one in the retry loop.
func TestForwardKiloNoSleepAfterFinalAttempt(t *testing.T) {
	prev := kiloFastDelays
	for i := range kiloFastDelays {
		kiloFastDelays[i] = 50 * time.Millisecond
	}
	t.Cleanup(func() { kiloFastDelays = prev })
	writeKiloAccounts(t, "tok_live")

	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, upstreamErrorFrame)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(kiloRegistry(upstream.URL, "tok_live"), upstream.Client(), log.New(io.Discard, "", 0), false, false, false, true, nil, "")
	start := time.Now()
	_, _, _, err := proxy.ForwardRaw("/v1/chat/completions", httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")), map[string]any{
		"model":    "kilo/auto",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err == nil {
		t.Fatal("expected exhaustion on a stream of error frames")
	}
	if attempts != kiloRetryAttempts {
		t.Fatalf("upstream attempts = %d, want %d", attempts, kiloRetryAttempts)
	}
	if elapsed := time.Since(start); elapsed >= 480*time.Millisecond {
		t.Fatalf("elapsed = %v, want < 480ms (slept after the final attempt?)", elapsed)
	}
}

// Two distinct 429 shapes were observed in the lab. Capacity errors are
// transient; free-tier quota exhaustion must not be re-issued ten times.
func TestKiloFreeLimitIsNotRetried(t *testing.T) {
	shrinkKiloRetry(t)
	writeKiloAccounts(t, "tok_live")

	const quotaBody = `{"error":"Rate limit exceeded","error_type":"rate_limit_exceeded","message":"Free model usage limit reached. Please try again later, or switch to a paid model or your own API key."}`
	if !isKiloFreeLimitError([]byte(quotaBody)) {
		t.Fatal("quota body was not recognised")
	}
	if isKiloFreeLimitError([]byte(`{"error":{"message":"Provider returned error","code":429}}`)) {
		t.Fatal("transient provider error was mistaken for quota exhaustion")
	}

	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, quotaBody)
	}))
	defer upstream.Close()

	proxy := NewProxy(kiloRegistry(upstream.URL, "tok_live"), upstream.Client(), log.New(io.Discard, "", 0), false, false, false, true, nil, "")
	_, _, _, err := proxy.ForwardRaw("/v1/chat/completions", httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")), map[string]any{
		"model":    "kilo/auto",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err == nil {
		t.Fatal("expected the quota error to surface")
	}
	if attempts != 1 {
		t.Fatalf("upstream attempts = %d, want 1 (quota is not transient)", attempts)
	}
}
