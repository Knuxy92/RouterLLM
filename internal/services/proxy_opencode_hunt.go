package services

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"routerllm/internal/opencode"
	"routerllm/internal/provider"
)

// huntOutcome is how an egress hunt ended.
type huntOutcome int

const (
	// huntFresh means the tiny probe passed on the current egress bucket;
	// the caller retries the real prompt on it.
	huntFresh huntOutcome = iota
	// huntExhausted means the rotation budget for this attempt ran out
	// (only reachable with a finite maxRotations, i.e. bolt pool fallback).
	huntExhausted
	// huntCancelled means the client context ended mid-hunt.
	huntCancelled
)

// probeVerdict is how a tiny screening request judged the current bucket.
type probeVerdict int

const (
	probeFresh probeVerdict = iota
	probeSpent
	probeUnknown
)

// huntOpenEgress walks egress buckets until a tiny probe request through the
// real relay path is accepted, mirroring OpenCode-Unlimited's hunt: screen
// each candidate with a one-token message before spending the caller's real
// (potentially huge) prompt on it, remember spent buckets in the warp
// manager so the small rotating pool is not relanded on, and recycle the
// relay child after each rotation so no warm connection survives onto the
// new bucket. The hunt is single-flight across sends (egressHuntMu): one
// send hunts while concurrent sends wait, then probe the bucket the winner
// found instead of rotating the shared tunnel again. maxRotations < 0
// hunts without a count cap until the bucket is fresh or the context ends;
// a finite cap is only used to preserve bolt's immediate pool fallback.
// spentBucket is the bucket the caller's 429 just landed on, if known.
func (p *Proxy) huntOpenEgress(ctx context.Context, pv *provider.Provider, key string, call upstreamCall, sessionID string, identity opencode.ClientIdentity, spentBucket string, maxRotations int) (huntOutcome, int) {
	rotator := p.warpRotatorInstance()
	if rotator == nil {
		return huntExhausted, 0
	}

	p.egressHuntMu.Lock()
	defer p.egressHuntMu.Unlock()

	if spentBucket != "" {
		rotator.MarkSpent(spentBucket)
	}
	rotations := 0
	unknownStreak := 0
	knownSpent := spentBucket != "" && spentBucket == rotator.Status().Bucket
	for {
		if ctx.Err() != nil {
			return huntCancelled, rotations
		}
		if !knownSpent {
			switch p.probeEgress(ctx, pv, key, call, sessionID, identity) {
			case probeFresh:
				return huntFresh, rotations
			case probeUnknown:
				// Transport-level failure (relay respawning after a
				// recycle, tunnel still settling) says nothing about
				// the bucket: re-probe the same bucket a few times
				// instead of declaring it fresh and letting the real
				// prompt discover the outage. Only an explicit
				// free-limit refusal proves a bucket spent.
				unknownStreak++
				if unknownStreak >= 20 {
					return huntFresh, rotations
				}
				if p.sleepFor(ctx, 500*time.Millisecond) {
					return huntCancelled, rotations
				}
				continue
			case probeSpent:
				unknownStreak = 0
				if bucket := rotator.Status().Bucket; bucket != "" {
					rotator.MarkSpent(bucket)
				}
				p.log.Printf("opencode egress probe via %s — bucket spent, rotating", pv.Name)
			}
		}
		if maxRotations >= 0 && rotations >= maxRotations {
			return huntExhausted, rotations
		}
		if !p.rotateWarp(ctx) {
			if ctx.Err() != nil {
				return huntCancelled, rotations
			}
			// Reconnects kept landing on the same (or a spent) bucket;
			// pause briefly, then probe whatever we are on and retry.
			if p.sleepFor(ctx, time.Second) {
				return huntCancelled, rotations
			}
			knownSpent = false
			continue
		}
		rotations++
		unknownStreak = 0
		if recycler := p.relayRecyclerInstance(); recycler != nil {
			if err := recycler.Recycle(ctx, pv.BaseURL); err != nil && ctx.Err() == nil {
				p.log.Printf("opencode tls relay recycle via %s: %v", pv.Name, err)
			}
		}
		if ctx.Err() != nil {
			return huntCancelled, rotations
		}
		knownSpent = false
	}
}

// probeEgress sends a one-message screening request through the same relay
// path and credential as the real prompt. The body is the caller's already
// translated request shrunk to a single tiny user turn, so provider shape
// gates (required tools, system prompt, token floors) see the same request
// family as the real prompt instead of a bare probe the gateway soft-rejects.
func (p *Proxy) probeEgress(ctx context.Context, pv *provider.Provider, key string, call upstreamCall, sessionID string, identity opencode.ClientIdentity) probeVerdict {
	body := shrinkProbeBody(call.body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pv.BaseURL+call.path+pv.Query, bytes.NewReader(body))
	if err != nil {
		return probeUnknown
	}
	for k, v := range pv.Headers {
		req.Header[k] = []string{v}
	}
	req.Header.Set("Content-Type", "application/json")
	if key == opencodeAnonKey {
		opencode.SetHeadersIdentity(req.Header, sessionID, opencode.NewRequestID(), "", identity)
		req.Header.Set("Authorization", "Bearer "+opencodeAnonKey)
	} else {
		server, orgID := p.opencodeServerOrg(key)
		token, err := p.opencodeAccessToken(ctx, server, key, false)
		if err != nil {
			p.log.Printf("opencode egress probe token via %s: %v", pv.Name, err)
			return probeUnknown
		}
		opencode.SetHeadersIdentity(req.Header, sessionID, opencode.NewRequestID(), orgID, identity)
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return probeUnknown
	}
	defer resp.Body.Close()
	eb, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode == http.StatusTooManyRequests && bytes.Contains(eb, []byte("FreeUsageLimitError")) {
		return probeSpent
	}

	return probeFresh
}

// shrinkProbeBody reduces a translated request body to the system
// messages plus a single tiny user turn, preserving every other field
// (tools, reasoning dialect, model). Token caps are raised to the gateway
// floor of 16.
func shrinkProbeBody(body []byte) []byte {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return body
	}
	if msgs, ok := doc["messages"].([]any); ok {
		// Keep system messages verbatim: the gateway scores the harness
		// prompt as part of the request shape, and a probe stripped of it
		// soft-refuses on buckets the real prompt would pass.
		kept := make([]any, 0, len(msgs)+1)
		for _, m := range msgs {
			if mm, ok := m.(map[string]any); ok && mm["role"] == "system" {
				kept = append(kept, m)
			}
		}
		doc["messages"] = append(kept, map[string]any{"role": "user", "content": "1"})
	} else if _, ok := doc["input"]; ok {
		doc["input"] = "1"
	}
	for _, k := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if _, ok := doc[k]; ok {
			doc[k] = 16
		}
	}
	if _, ok := doc["stream"]; ok {
		doc["stream"] = false
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}

	return out
}
