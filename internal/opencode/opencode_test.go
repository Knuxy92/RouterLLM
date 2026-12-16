package opencode

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// idSuffixValid checks the two-part shape the gateway decodes: 12 hex
// characters carrying the timestamp and counter, then 14 base62 characters.
func idSuffixValid(s string) bool {
	if len(s) != idLength {
		return false
	}
	hexPart, randomPart := s[:idHexBytes*2], s[idHexBytes*2:]
	for _, r := range hexPart {
		if !strings.ContainsRune(hexDigits, r) {
			return false
		}
	}
	return strings.IndexFunc(randomPart, func(r rune) bool {
		return !strings.ContainsRune(idCharset, r)
	}) == -1
}

// decodeTimestamp reverses the hex prefix: the id encodes
// ~(timestamp<<12 | counter), so inverting and shifting gives back the
// millisecond clock.
func decodeTimestamp(t *testing.T, hexPart string) int64 {
	t.Helper()

	v, err := strconv.ParseUint(hexPart, 16, 64)
	if err != nil {
		t.Fatalf("hex prefix %q: %v", hexPart, err)
	}

	return int64(^v >> idCounterShift)
}

// TestIDPrefixDecodesToRecentTimestamp pins the property the gateway actually
// leans on. A plain-random id would satisfy the shape assertions above and
// still be refused with a 403 FreeTierError, so the prefix has to decode to
// roughly now.
func TestIDPrefixDecodesToRecentTimestamp(t *testing.T) {
	for i := 0; i < 50; i++ {
		id := strings.TrimPrefix(NewSessionID(), "ses_")
		drift := time.Since(time.UnixMilli(decodeTimestamp(t, id[:idHexBytes*2])))
		if drift < 0 {
			drift = -drift
		}
		if drift > time.Minute {
			t.Fatalf("id %q decodes %dms from now, want it close to now", id, drift.Milliseconds())
		}
	}
}

func TestNewSessionIDFormat(t *testing.T) {
	for i := 0; i < 100; i++ {
		id := NewSessionID()
		if !strings.HasPrefix(id, "ses_") {
			t.Fatalf("id = %q, want ses_ prefix", id)
		}
		if !idSuffixValid(strings.TrimPrefix(id, "ses_")) {
			t.Fatalf("id = %q, want %d chars as %d hex + %d base62 after the prefix",
				id, idLength, idHexBytes*2, idRandom)
		}
	}
}

func TestIDsAreUniqueAcrossCalls(t *testing.T) {
	seen := make(map[string]bool)

	for i := 0; i < 1000; i++ {
		id := NewSessionID()
		if seen[id] {
			t.Fatalf("duplicate id %q after %d calls", id, i)
		}
		seen[id] = true
	}
}

func TestSetHeaders(t *testing.T) {
	h := make(http.Header)

	SetHeaders(h, "ses_abc", "")

	want := map[string]string{
		"User-Agent":            UserAgent,
		"Accept":                "*/*",
		"X-Opencode-Session":    "ses_abc",
		"X-Session-Id":          "ses_abc",
		"X-Opencode-Session-Id": "ses_abc",
		"X-Session-Affinity":    "ses_abc",
		"X-Opencode-Client":     "cli",
	}
	if len(h) != len(want)+3 { // b3/traceparent pair and the derived project ride alongside
		t.Fatalf("headers = %v, want exactly %d entries", h, len(want)+2)
	}
	for name, value := range want {
		if got := h.Get(name); got != value {
			t.Fatalf("%s = %q, want %q", name, got, value)
		}
	}
	if got := h.Get("X-Opencode-Project"); len(got) != 40 {
		t.Fatalf("X-Opencode-Project = %q, want 64-hex derived fallback", got)
	}
	// The trace pair: four-segment b3 and a root traceparent on the same
	// trace, matching the captured CLI wire format.
	b3 := h.Get("B3")
	if len(b3) != 68 || b3[32] != '-' || b3[49] != '-' || b3[51] != '-' {
		t.Fatalf("b3 = %q, want 32hex-16hex-1-16hex", b3)
	}
	if tp := h.Get("Traceparent"); tp != "00-"+b3[:32]+"-"+b3[33:49]+"-01" {
		t.Fatalf("traceparent = %q, want a root span of the same trace", tp)
	}
	if _, ok := h["Authorization"]; ok {
		t.Fatalf("Authorization header set, want none")
	}
	if _, ok := h["X-Opencode-Request"]; ok {
		t.Fatalf("X-Opencode-Request header set, want none (the CLI does not send it)")
	}
	if _, ok := h["X-Org-Id"]; ok {
		t.Fatalf("X-Org-Id header set, want the x-opencode-org-id spelling")
	}
	if _, ok := h["X-Opencode-Org-Id"]; ok {
		t.Fatalf("X-Opencode-Org-Id header set without an org, want none")
	}
}

func TestSetHeadersWithOrg(t *testing.T) {
	h := make(http.Header)

	SetHeaders(h, "ses_abc", "org-1")

	if got := h.Get("X-Opencode-Org-Id"); got != "org-1" {
		t.Fatalf("X-Opencode-Org-Id = %q, want org-1", got)
	}
	if _, ok := h["X-Org-Id"]; ok {
		t.Fatalf("X-Org-Id header set, want the x-opencode-org-id spelling")
	}
}
