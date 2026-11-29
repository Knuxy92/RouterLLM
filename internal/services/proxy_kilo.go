package services

import (
	"bufio"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"routerllm/internal/kilo"
	"routerllm/internal/util"
)

// Kilo retries are tuned for the failure we actually measured on the gateway:
// a 429 "Provider returned error" with provider_error_code=fleet_capacity_exhausted,
// no Retry-After header, and a fresh request that succeeds ~0.8s later because
// OpenRouter re-routes every attempt. Waiting 2s/4s/8s/... (210s for ten
// attempts) only held a broken provider in place. The attempt count is ours —
// the CLI defaults to 5, the operator asked for 10.
const kiloRetryAttempts = 10
const kiloHeaderCap = 8 * time.Second

// Index 0..8 is the wait before attempts 2..10. A var so tests can shrink it
// to microseconds — the same hook pattern as kilo.Client.pollInterval.
var kiloFastDelays = [...]time.Duration{
	0,
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	8 * time.Second,
	8 * time.Second,
}

// kiloRetryPolicy keeps the whole kilo retry contract behind one small seam.
// Callers and tests cross this interface instead of branching on pv.Style.
type kiloRetryPolicy struct{}

func (kiloRetryPolicy) attempts() int { return kiloRetryAttempts }

func (kiloRetryPolicy) delay(h http.Header, attempt int) time.Duration {
	return kiloRetryDelay(h, attempt)
}

func (kiloRetryPolicy) replayErrorFrames() bool { return true }

// rotateEachAttempt is a seam for the day a second live account exists.
// It is deliberately not wired yet: KeyManager cursor and maxAttempts
// semantics stay untouched.
func (kiloRetryPolicy) rotateEachAttempt() bool { return false }

// kiloRetryDelay honours a real Retry-After / Retry-After-MS (including 0),
// capped at 8s. Without one it uses the fast table; garbage falls through.
func kiloRetryDelay(h http.Header, attempt int) time.Duration {
	if h != nil {
		if ms := h.Get("Retry-After-MS"); ms != "" {
			if v, err := strconv.ParseFloat(ms, 64); err == nil {
				return clampKiloDelay(time.Duration(v * float64(time.Millisecond)))
			}
		}
		if s := h.Get("Retry-After"); s != "" {
			if v, err := strconv.ParseFloat(s, 64); err == nil {
				return clampKiloDelay(time.Duration(math.Ceil(v*1000) * float64(time.Millisecond)))
			}
			if t, err := http.ParseTime(s); err == nil {
				if d := time.Until(t); d > 0 {
					return clampKiloDelay(d)
				}
			}
		}
	}
	return kiloFastDelay(attempt)
}

func clampKiloDelay(d time.Duration) time.Duration {
	return min(max(d, 0), kiloHeaderCap)
}

func kiloFastDelay(attempt int) time.Duration {
	index := attempt - 1
	if index < 0 {
		index = 0
	}
	if index >= len(kiloFastDelays) {
		index = len(kiloFastDelays) - 1
	}
	return kiloFastDelays[index]
}

// isKiloFreeLimitError separates the two 429 shapes the gateway sends:
// a transient upstream-capacity error (worth re-issuing) and a free-tier
// quota exhaustion (nothing to retry until the window resets or BYOK is used).
func isKiloFreeLimitError(body []byte) bool {
	var doc struct {
		ErrorType string `json:"error_type"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return false
	}
	return doc.ErrorType == "rate_limit_exceeded" && strings.Contains(doc.Message, "Free model usage limit")
}

// replayBody replays bytes already consumed by a peek while delegating Close
// to the original reader, so audit.TeeBody and telemetry.Watch still compose.
type replayBody struct {
	r   io.Reader
	src io.ReadCloser
}

func (b *replayBody) Read(p []byte) (int, error) { return b.r.Read(p) }
func (b *replayBody) Close() error               { return b.src.Close() }

// peekKiloErrorFrame scans lines up to the first SSE data line of a 200
// response. It always replaces resp.Body with a replaying wrapper so no bytes
// are lost; (payload, true) means the frame was an upstream error and should
// be retried. ReadString consumes only whole lines, so a long stream is never
// blocked waiting to fill a large peek buffer.
func peekKiloErrorFrame(resp *http.Response) (string, bool) {
	if resp == nil || resp.Body == nil {
		return "", false
	}

	br := bufio.NewReader(resp.Body)
	var prefix strings.Builder
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			prefix.WriteString(line)
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, "data: ") {
				payload := strings.TrimPrefix(trimmed, "data: ")
				resp.Body = &replayBody{
					r:   io.MultiReader(strings.NewReader(prefix.String()), br),
					src: resp.Body,
				}
				if payload == "[DONE]" {
					return "", false
				}
				if _, isError := util.ParseErrorFrame(payload); isError {
					return payload, true
				}
				return "", false
			}
		}
		if err != nil {
			resp.Body = &replayBody{
				r:   io.MultiReader(strings.NewReader(prefix.String()), br),
				src: resp.Body,
			}
			return "", false
		}
	}
}

// kiloOrgMissOnce guards the store-miss warning so a mis-keyed provider (a
// yaml api_key override the store never saw, say) logs once per key instead
// of once per request.
var kiloOrgMissOnce sync.Map

// kiloOrg resolves the per-account organization id for a gateway key. Kilo
// tokens are long-lived and never rotate, so a direct store lookup is stable
// across requests; no sticky cache is needed. An account without an
// organization legitimately omits the header; a key the store has never seen
// gets a one-time warning.
func (p *Proxy) kiloOrg(token string) string {
	store, err := kilo.LoadAccountStore(kilo.DefaultAccountsPath())
	if err != nil {
		p.log.Printf("kilo accounts unavailable: %v", err)
		return ""
	}

	org, found := store.OrganizationID(token)
	if !found {
		if _, dup := kiloOrgMissOnce.LoadOrStore(token, true); !dup {
			p.log.Printf("kilo key %s is not in the accounts store (yaml api_key override?) — %s omitted", maskKey(token), kilo.OrgHeader)
		}
	}

	return org
}
