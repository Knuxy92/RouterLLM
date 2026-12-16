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

func TestNewRequestIDFormat(t *testing.T) {
	for i := 0; i < 100; i++ {
		id := NewRequestID()
		if !strings.HasPrefix(id, "msg_") {
			t.Fatalf("id = %q, want msg_ prefix", id)
		}
		if !idSuffixValid(strings.TrimPrefix(id, "msg_")) {
			t.Fatalf("id = %q, want %d chars as %d hex + %d base62 after the prefix",
				id, idLength, idHexBytes*2, idRandom)
		}
	}
}

func TestIDsAreUniqueAcrossCalls(t *testing.T) {
	seen := make(map[string]bool)

	for i := 0; i < 1000; i++ {
		for _, id := range []string{NewSessionID(), NewRequestID()} {
			if seen[id] {
				t.Fatalf("duplicate id %q after %d calls", id, i)
			}
			seen[id] = true
		}
	}
}

func TestSetHeaders(t *testing.T) {
	h := make(http.Header)

	SetHeaders(h, "ses_abc", "msg_def", "")

	want := map[string]string{
		"User-Agent":            UserAgent,
		"Accept":                "text/event-stream",
		"X-Opencode-Session":    "ses_abc",
		"X-Session-Id":          "ses_abc",
		"X-Opencode-Session-Id": "ses_abc",
		"X-Session-Affinity":    "ses_abc",
		"X-Opencode-Request":    "msg_def",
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
	if _, ok := h["X-Org-Id"]; ok {
		t.Fatalf("X-Org-Id header set, want the x-opencode-org-id spelling")
	}
	if _, ok := h["X-Opencode-Org-Id"]; ok {
		t.Fatalf("X-Opencode-Org-Id header set without an org, want none")
	}
}

func TestSetHeadersWithOrg(t *testing.T) {
	h := make(http.Header)

	SetHeaders(h, "ses_abc", "msg_def", "org-1")

	if got := h.Get("X-Opencode-Org-Id"); got != "org-1" {
		t.Fatalf("X-Opencode-Org-Id = %q, want org-1", got)
	}
	if _, ok := h["X-Org-Id"]; ok {
		t.Fatalf("X-Org-Id header set, want the x-opencode-org-id spelling")
	}
}

func TestRequiredExecuteToolMatchesCLIModeDefinition(t *testing.T) {
	names := RequiredToolNames()
	if len(names) != 1 || names[0] != "execute" {
		t.Fatalf("RequiredToolNames() = %v, want [execute]", names)
	}

	tools := RequiredTools()
	if len(tools) != 1 {
		t.Fatalf("RequiredTools() returned %d tools, want 1 (the real Code Mode execute)", len(tools))
	}
	tool := tools[0]
	if tool["type"] != "function" {
		t.Fatalf("tool type = %v, want function", tool["type"])
	}
	fn, ok := tool["function"].(map[string]any)
	if !ok {
		t.Fatalf("function = %v, want map", tool["function"])
	}
	if fn["name"] != "execute" {
		t.Fatalf("name = %v, want execute", fn["name"])
	}
	desc, _ := fn["description"].(string)
	if !strings.HasPrefix(desc, "Run JavaScript in a confined Code Mode runtime to work with files and data, script tool calls and HTTP requests, and compose results.") {
		t.Fatalf("description = %q, want the captured Code Mode preamble", desc)
	}
	for _, want := range []string{
		"The `sessionID` global is the calling session's ID.",
		"Put multi-line text in an input block and read it as `inputs.<name>`",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("description missing %q", want)
		}
	}
	if fn["strict"] != false {
		t.Fatalf("strict = %v, want false", fn["strict"])
	}

	params, ok := fn["parameters"].(map[string]any)
	if !ok {
		t.Fatalf("parameters = %v, want map", fn["parameters"])
	}
	if params["type"] != "object" {
		t.Fatalf("parameters.type = %v, want object", params["type"])
	}
	if params["additionalProperties"] != false {
		t.Fatalf("parameters.additionalProperties = %v, want false", params["additionalProperties"])
	}
	req, ok := params["required"].([]any)
	if !ok || len(req) != 1 || req[0] != "code" {
		t.Fatalf("parameters.required = %v, want [code]", params["required"])
	}

	props, ok := params["properties"].(map[string]any)
	if !ok || len(props) != 3 {
		t.Fatalf("parameters.properties = %v, want code/timeout/background", params["properties"])
	}
	code, _ := props["code"].(map[string]any)
	if code["type"] != "string" {
		t.Errorf("code.type = %v, want string", code["type"])
	}
	timeout, _ := props["timeout"].(map[string]any)
	if timeout["type"] != "integer" || timeout["exclusiveMinimum"] != float64(0) || timeout["description"] == "" {
		t.Errorf("timeout schema = %v, want integer exclusiveMinimum 0 with description", timeout)
	}
	background, _ := props["background"].(map[string]any)
	if background["type"] != "boolean" || background["description"] == "" {
		t.Errorf("background schema = %v, want boolean with description", background)
	}
}

func TestRequiredToolsReturnsIndependentCopies(t *testing.T) {
	first := RequiredTools()

	first[0]["type"] = "mutated"
	fn := first[0]["function"].(map[string]any)
	fn["name"] = "mutated"
	params := fn["parameters"].(map[string]any)
	props := params["properties"].(map[string]any)
	props["injected"] = true
	params["required"] = []any{"injected"}

	second := RequiredTools()
	if second[0]["type"] != "function" {
		t.Fatalf("second call type = %v, want function", second[0]["type"])
	}
	fn2, ok := second[0]["function"].(map[string]any)
	if !ok {
		t.Fatalf("second call function not a map")
	}
	if fn2["name"] != "execute" {
		t.Fatalf("second call name = %v, want execute", fn2["name"])
	}
	params2 := fn2["parameters"].(map[string]any)
	props2 := params2["properties"].(map[string]any)
	if _, leaked := props2["injected"]; leaked {
		t.Fatalf("second call properties = %v, want the original set", props2)
	}
	if req2, ok := params2["required"].([]any); !ok || len(req2) != 1 || req2[0] != "code" {
		t.Fatalf("second call required = %v, want [code]", params2["required"])
	}
}
