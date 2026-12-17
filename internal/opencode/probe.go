package opencode

import _ "embed"

// probeBodyJSON is the approved chat-dialect probe body, embedded byte-for-byte.
//
//go:embed probe_opencode_body.json
var probeBodyJSON []byte

// ProbeBody returns a fresh copy of the archived raw probe body so callers may
// mutate it without leaking state between probes.
func ProbeBody() []byte {
	out := make([]byte, len(probeBodyJSON))
	copy(out, probeBodyJSON)

	return out
}
