package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"time"

	"routerllm/internal/opencode"
	"routerllm/internal/provider"
)

const openCodeProbeTimeout = 20 * time.Second

type redactedProbeError struct {
	msg string
	err error
}

func (e *redactedProbeError) Error() string { return e.msg }

func (e *redactedProbeError) Unwrap() error { return e.err }

// redactProbeError masks any query string in a transport error while keeping
// the wrapped cause so callers can still match context cancellation and
// timeouts with errors.Is.
func redactProbeError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return &redactedProbeError{msg: redactURLError(err), err: urlErr.Err}
	}

	return err
}

// openCodeCredFingerprint hashes the credential header so singleflight keys
// and verified-bucket matching never need to hold or log the raw token.
func openCodeCredFingerprint(authHeader string) string {
	sum := sha256.Sum256([]byte(authHeader))

	return hex.EncodeToString(sum[:])
}

// probeOpenCode sends the approved raw probe body to the gateway with a fresh
// canonical identity and the same credential the rejected attempt used. There
// is no retry and no body/token logging.
func (p *Proxy) probeOpenCode(ctx context.Context, pv *provider.Provider, authHeader, orgID string) openCodeProbeResult {
	probeCtx, cancel := context.WithTimeout(ctx, openCodeProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, pv.BaseURL+"/v1/chat/completions"+pv.Query, bytes.NewReader(opencode.ProbeBody()))
	if err != nil {
		return openCodeProbeResult{Err: redactProbeError(err)}
	}
	for k, v := range pv.Headers {
		req.Header[k] = []string{v}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", authHeader)
	opencode.SetHeadersIdentity(req.Header, opencode.NewSessionID(), orgID, opencode.ClientIdentity{})

	resp, err := p.client.Do(req)
	if err != nil {
		return openCodeProbeResult{Err: redactProbeError(err)}
	}
	body := ReadErrorBody(resp.Body)
	resp.Body.Close()

	return openCodeProbeResult{StatusCode: resp.StatusCode, Body: body}
}

type openCodeFreeLimitAction int

const (
	openCodeFreeLimitReplay openCodeFreeLimitAction = iota
	openCodeFreeLimitPolicy
	openCodeFreeLimitFailClosed
	openCodeFreeLimitCancelled
)

// handleOpenCodeFreeLimit diagnoses a 429 FreeUsageLimitError on an opencode
// leg and drives the warp-first rotation / policy state machine. Only a
// quota-exhausted diagnosis may reach rotation or the legacy fallback policy.
func (p *Proxy) handleOpenCodeFreeLimit(ctx context.Context, pv *provider.Provider, authHeader, orgID, credFP, key string, epochAtSend uint64, bucketAtSend string, reqID string, shapeBody []byte) (openCodeFreeLimitAction, openCodeRejectCause) {
	credKind := "login"
	if key == opencodeAnonKey {
		credKind = "public"
	}
	maskedKey := maskKey(key)

	for {
		if ctx.Err() != nil {
			return openCodeFreeLimitCancelled, ""
		}
		if !p.egressGate.waitRotation(ctx) {
			return openCodeFreeLimitCancelled, ""
		}
		epochNow := p.egressGate.snapshotEpoch()
		currentBucket := p.warpBucket()
		if epochNow != epochAtSend && p.egressGate.verifiedFor(epochNow, credFP) {
			p.log.Printf("opencode rejection diagnosis: request_id=%s cred=%s key=%s bucket=%s epoch=%d action=replay reason=verified_bucket", reqID, credKind, maskedKey, currentBucket, epochNow)

			return openCodeFreeLimitReplay, ""
		}

		res, cause, status := p.egressGate.probeSingleflight(ctx, epochNow, credFP, func() openCodeProbeResult {
			return p.probeOpenCode(ctx, pv, authHeader, orgID)
		})
		if ctx.Err() != nil {
			return openCodeFreeLimitCancelled, ""
		}
		switch status {
		case openCodeProbeCancelled:
			return openCodeFreeLimitCancelled, ""
		case openCodeProbeStale:
			continue
		}
		if !p.egressGate.waitRotation(ctx) {
			return openCodeFreeLimitCancelled, ""
		}
		if p.egressGate.snapshotEpoch() != epochNow {
			continue
		}

		if epochNow == epochAtSend {
			if cause != rejectQuotaExhausted {
				p.logOpenCodeFailClosed(reqID, credKind, maskedKey, bucketAtSend, epochAtSend, res, cause, "initial_diagnosis", shapeBody)

				return openCodeFreeLimitFailClosed, cause
			}
			p.log.Printf("opencode rejection diagnosis: request_id=%s cred=%s key=%s bucket=%s epoch=%d orig_status=%d orig_error=%s cause=%s action=quota_flow", reqID, credKind, maskedKey, currentBucket, epochNow, http.StatusTooManyRequests, openCodeFreeLimitMarker, cause)
		} else {
			switch cause {
			case rejectRequest:
				p.log.Printf("opencode rejection diagnosis: request_id=%s cred=%s key=%s bucket=%s epoch=%d action=replay reason=probe_healthy", reqID, credKind, maskedKey, currentBucket, epochNow)

				return openCodeFreeLimitReplay, ""
			case rejectQuotaExhausted:
				p.log.Printf("opencode rejection diagnosis: request_id=%s cred=%s key=%s bucket=%s epoch=%d cause=%s action=quota_flow reason=verification_probe", reqID, credKind, maskedKey, currentBucket, epochNow, cause)
			default:
				p.logOpenCodeFailClosed(reqID, credKind, maskedKey, currentBucket, epochNow, res, cause, "verification_probe", shapeBody)

				return openCodeFreeLimitFailClosed, cause
			}
		}

		if p.warpRotatorInstance() == nil {
			p.log.Printf("opencode rejection diagnosis: request_id=%s cred=%s key=%s bucket=%s epoch=%d cause=%s action=policy reason=warp_unavailable", reqID, credKind, maskedKey, currentBucket, epochNow, cause)

			return openCodeFreeLimitPolicy, cause
		}
		outcome, rotations, gateCause, leader := p.egressGate.enterRound(ctx, epochNow)
		if leader {
			if currentBucket != "" {
				p.markWarpSpent(currentBucket)
			}
			outcome, rotations, gateCause = p.leadEgressHuntProbed(ctx, pv, authHeader, orgID, credFP)
		}
		switch outcome {
		case huntCancelled:
			return openCodeFreeLimitCancelled, ""
		case huntRejected:
			p.log.Printf("opencode rejection diagnosis: request_id=%s cred=%s key=%s bucket=%s epoch=%d cause=%s action=fail_closed reason=post_rotate_probe leader=%v rotations=%d", reqID, credKind, maskedKey, currentBucket, epochNow, gateCause, leader, rotations)

			return openCodeFreeLimitFailClosed, gateCause
		case huntExhausted:
			p.log.Printf("opencode rejection diagnosis: request_id=%s cred=%s key=%s bucket=%s epoch=%d cause=%s action=policy reason=warp_exhausted leader=%v rotations=%d", reqID, credKind, maskedKey, currentBucket, epochNow, cause, leader, rotations)

			return openCodeFreeLimitPolicy, cause
		case huntFresh:
			currentEpoch := p.egressGate.snapshotEpoch()
			if leader || p.egressGate.verifiedFor(currentEpoch, credFP) {
				p.log.Printf("opencode rejection diagnosis: request_id=%s cred=%s key=%s bucket=%s epoch=%d action=replay reason=rotated_bucket_probe_healthy leader=%v rotations=%d", reqID, credKind, maskedKey, p.warpBucket(), currentEpoch, leader, rotations)

				return openCodeFreeLimitReplay, ""
			}
			continue
		default:
			p.log.Printf("opencode rejection diagnosis: request_id=%s cred=%s key=%s bucket=%s epoch=%d cause=inconclusive action=fail_closed reason=unknown_round_outcome", reqID, credKind, maskedKey, currentBucket, epochNow)

			return openCodeFreeLimitFailClosed, rejectInconclusive
		}
	}
}

func (p *Proxy) logOpenCodeFailClosed(reqID, credKind, maskedKey, bucket string, epoch uint64, res openCodeProbeResult, cause openCodeRejectCause, reason string, shapeBody []byte) {
	p.log.Printf("opencode rejection diagnosis: request_id=%s cred=%s key=%s bucket=%s epoch=%d orig_status=%d orig_error=%s probe_status=%d probe_error=%v cause=%s action=fail_closed reason=%s shape_hints=%v", reqID, credKind, maskedKey, bucket, epoch, http.StatusTooManyRequests, openCodeFreeLimitMarker, res.StatusCode, res.Err, cause, reason, openCodeShapeHints(shapeBody))
}
