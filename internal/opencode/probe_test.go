package opencode

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"testing"
)

const probeBodySHA256 = "94455adbdf2dd74a376df88b25eafa3115cca1bbda28ad20cf8a51f8769c21a3"

func TestProbeBodyExactBytes(t *testing.T) {
	body := ProbeBody()
	if len(body) != 3293 {
		t.Fatalf("len(ProbeBody()) = %d, want 3293", len(body))
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != probeBodySHA256 {
		t.Fatalf("sha256(ProbeBody()) = %s, want %s", got, probeBodySHA256)
	}
	if !bytes.Equal(body, probeBodyJSON) {
		t.Fatalf("ProbeBody() does not match embedded fixture bytes")
	}
}

func TestProbeBodyFreshCopy(t *testing.T) {
	first := ProbeBody()
	original := append([]byte(nil), first...)
	first[0] = 'X'

	if second := ProbeBody(); !bytes.Equal(second, original) {
		t.Fatalf("mutating a returned body changed a later ProbeBody()")
	}
	if &first[0] == &probeBodyJSON[0] {
		t.Fatalf("ProbeBody() aliases the embedded byte slice")
	}
}

func TestProbeBodyRequiredExecuteTool(t *testing.T) {
	var body struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(ProbeBody(), &body); err != nil {
		t.Fatalf("ProbeBody() is not valid JSON: %v", err)
	}
	if len(body.Tools) != 1 {
		t.Fatalf("len(tools) = %d, want 1", len(body.Tools))
	}
	want := RequiredTools()[0]
	if !reflect.DeepEqual(body.Tools[0], want) {
		t.Fatalf("fixture tool[0] = %#v, want %#v", body.Tools[0], want)
	}
}
