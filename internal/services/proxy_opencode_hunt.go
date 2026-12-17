package services

import (
	"context"
	"errors"
	"time"

	"routerllm/internal/warp"
)

// huntOutcome is how an egress gate round ended.
type huntOutcome int

const (
	// huntFresh means a rotation landed on a fresh egress bucket; callers
	// retry their real request on it.
	huntFresh huntOutcome = iota
	// huntExhausted means rotation is permanently unavailable for this
	// round (disabled, capped, or no fresh bucket left in the pool);
	// callers keep their pre-gate fallback.
	huntExhausted
	// huntCancelled means the client context ended while waiting or
	// rotating.
	huntCancelled
)

// leadEgressHunt is the egress gate leader loop: rotate the shared WARP
// tunnel until a fresh bucket is verified, recycle every opencode relay
// origin onto it, and finish the round. There is no probe request to the
// gateway — after the gate opens each caller retries its own real request,
// which is what proves the new bucket usable. Transient rotation failures
// retry after egressRetryDelay until the context ends; permanent failures
// (warp.ErrDisabled / warp.ErrCapped / warp.ErrNoFreshBucket) finish the
// round exhausted at once.
// The deferred finishLeader releases the gate on every path out, panic
// included, so followers can never wait on a leader that is gone.
func (p *Proxy) leadEgressHunt(ctx context.Context) (outcome huntOutcome, rotations int) {
	outcome = huntExhausted
	defer func() { p.egressGate.finishLeader(outcome, rotations) }()

	var lastLog time.Time
	for {
		if ctx.Err() != nil {
			outcome = huntCancelled

			return outcome, rotations
		}
		rotated, err := p.rotateWarp(ctx)
		if rotated {
			rotations++
			p.recycleAllOpencodeOrigins(ctx)
			outcome = huntFresh

			return outcome, rotations
		}
		if errors.Is(err, warp.ErrDisabled) || errors.Is(err, warp.ErrCapped) || errors.Is(err, warp.ErrNoFreshBucket) {
			p.log.Printf("opencode egress gate: warp rotation unavailable (%v), giving up this round", err)
			outcome = huntExhausted

			return outcome, rotations
		}
		if ctx.Err() != nil {
			outcome = huntCancelled

			return outcome, rotations
		}
		if now := time.Now(); lastLog.IsZero() || now.Sub(lastLog) >= 5*time.Second {
			p.log.Printf("opencode egress gate: warp rotation failed (%v), retrying in %v", err, p.effectiveEgressRetryDelay())
			lastLog = now
		}
		if p.sleepFor(ctx, p.effectiveEgressRetryDelay()) {
			outcome = huntCancelled

			return outcome, rotations
		}
	}
}

// recycleAllOpencodeOrigins restarts the TLS relay child for every distinct
// opencode origin in the active registry, so no warm connection survives
// onto the new egress bucket. A failed recycle is logged and skipped: the
// rotation still counts, and the next request respawns the child anyway.
func (p *Proxy) recycleAllOpencodeOrigins(ctx context.Context) {
	recycler := p.relayRecyclerInstance()
	if recycler == nil {
		return
	}
	for _, origin := range p.opencodeOrigins() {
		if err := recycler.Recycle(ctx, origin); err != nil && ctx.Err() == nil {
			p.log.Printf("opencode tls relay recycle %s: %v", origin, err)
		}
	}
}

// opencodeOrigins returns the distinct BaseURL of every opencode provider
// reachable from the active registry, in first-seen order.
func (p *Proxy) opencodeOrigins() []string {
	reg := p.Registry()
	if reg == nil {
		return nil
	}

	seen := make(map[string]bool)
	var origins []string
	for _, name := range reg.AllModels() {
		for _, r := range reg.Routes(name) {
			if r.Provider == nil {
				continue
			}
			if r.Provider.Style != "opencode" || r.Provider.BaseURL == "" {
				continue
			}
			if seen[r.Provider.BaseURL] {
				continue
			}
			seen[r.Provider.BaseURL] = true
			origins = append(origins, r.Provider.BaseURL)
		}
	}

	return origins
}
