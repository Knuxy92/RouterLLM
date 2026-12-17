package services

import (
	"context"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"routerllm/internal/cline"
	"routerllm/internal/codex"
	"routerllm/internal/kilo"
	"routerllm/internal/opencode"
	"routerllm/internal/provider"
	"routerllm/internal/quota"
	"routerllm/internal/settings"
	"routerllm/internal/telemetry"
	"routerllm/internal/warp"
	"routerllm/internal/workbuddy"
)

var hopByHopHeaders = map[string]bool{
	"connection":          true,
	"content-length":      true,
	"host":                true,
	"keep-alive":          true,
	"proxy-authorization": true,
	"proxy-connection":    true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
}

// clientCredentialHeaders never reach an upstream, even when client header
// forwarding is on and the allowlist names them: the router picks the upstream
// credential, and a client's own credentials or session cookies must not ride
// along to a third-party provider.
var clientCredentialHeaders = map[string]bool{
	"authorization":       true,
	"x-api-key":           true,
	googleAPIKeyHeader:    true,
	"cookie":              true,
	"cookie2":             true,
	"proxy-authorization": true,
	"accept-encoding":     true,
	kilo.OrgHeaderLower:   true,
}

type Proxy struct {
	registry             atomic.Pointer[provider.Registry]
	client               *http.Client
	log                  *log.Logger
	debug                bool
	advancedDebug        bool
	forceStream          atomic.Bool
	forceStreamUsage     bool
	dedupeTools          atomic.Bool
	clampTools           atomic.Bool
	toolSchemaMaxDepth   atomic.Int64
	forwardClientHeaders atomic.Bool
	allowClientHeaders   atomic.Pointer[[]string]
	systemPrompt         atomic.Pointer[string]
	opencodeSystemPrompt atomic.Pointer[string]
	clineMu              sync.Mutex
	clineManagers        map[string]*cline.Manager
	codexMu              sync.Mutex
	codexManager         *codex.Manager
	opencodeMu           sync.Mutex
	opencodeManagers     map[string]*opencode.Manager
	opencodeBinding      map[string]opencodeBindingKey
	workbuddyMu          sync.Mutex
	workbuddyManagers    map[string]*workbuddy.Manager
	workbuddyBinding     map[string]workbuddyBindingKey
	quotaMu              sync.Mutex
	quotas               map[string]map[string]quota.Snapshot
	telemetry            atomic.Pointer[telemetry.Store]
	// warpMu guards warpRotator; rotations are rare, so a mutex beats
	// atomics here and keeps the interface type usable.
	warpMu      sync.Mutex
	warpRotator warpRotator
	relayMu     sync.Mutex
	// relayRecycler recycles the TLS relay child after an egress rotation
	// so warm connections do not survive onto the new bucket.
	relayRecycler relayRecycler
	// egressGate single-flights egress rotation: one leader rotates while
	// concurrent sends that landed on the spent bucket wait for the gate
	// to open instead of flipping the shared tunnel under each other.
	egressGate egressGate
	// egressRetryDelay is how long the gate leader pauses between failed
	// rotation attempts; zero means the 1s default. Tests shorten it.
	egressRetryDelay time.Duration
}

type openCodeProbeStatus int

const (
	openCodeProbeDone openCodeProbeStatus = iota
	openCodeProbeStale
	openCodeProbeCancelled
)

type openCodeProbeKey struct {
	epoch uint64
	cred  string
}

type openCodeProbeFlight struct {
	done   chan struct{}
	result openCodeProbeResult
	cause  openCodeRejectCause
	stale  bool
}

// egressGate is the Waiting_Rotate gate shared by every opencode send on
// this Proxy: exactly one leader rotates the egress while followers that
// sent on the same (now spent) epoch wait for the round to finish and then
// reuse its outcome instead of rotating again. A send snapshots the epoch
// before it goes out, so a 429 that arrives after a rotation already
// finished is recognised as stale and never triggers a second rotation.
type egressGate struct {
	mu            sync.Mutex
	waitingRotate bool
	epoch         uint64
	done          chan struct{}
	lastOutcome   huntOutcome
	lastRotations int
	lastCause     openCodeRejectCause
	probes        map[openCodeProbeKey]*openCodeProbeFlight
	verifiedEpoch uint64
	verifiedCred  string
}

func (g *egressGate) ensureDoneLocked() {
	if g.done == nil {
		g.done = make(chan struct{})
	}
}

func (g *egressGate) snapshotEpoch() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.epoch
}

// enter decides this send's role in the gate round for the epoch it sent
// on. A stale epoch returns the finished round's outcome at once (a
// cancelled round maps to fresh so the caller retries its real request on
// the new bucket); the current epoch with nobody rotating makes this send
// the leader; otherwise it waits for the round to finish or its own
// context to end, then loops to re-read the gate.
func (g *egressGate) enter(ctx context.Context, sentEpoch uint64) (outcome huntOutcome, rotations int, leader bool) {
	for {
		g.mu.Lock()
		g.ensureDoneLocked()
		if g.epoch != sentEpoch {
			o := g.lastOutcome
			if o == huntCancelled {
				o = huntFresh
			}
			g.mu.Unlock()

			return o, g.lastRotations, false
		}
		if !g.waitingRotate {
			g.waitingRotate = true
			g.mu.Unlock()

			return huntFresh, 0, true
		}
		ch := g.done
		g.mu.Unlock()

		select {
		case <-ctx.Done():
			return huntCancelled, 0, false
		case <-ch:
		}
	}
}

// enterRound is the probed-gate variant of enter: a stale epoch returns the
// finished round's outcome and cause verbatim (a cancelled round stays
// cancelled), and followers wait for the round or their context to end.
func (g *egressGate) enterRound(ctx context.Context, sentEpoch uint64) (outcome huntOutcome, rotations int, cause openCodeRejectCause, leader bool) {
	for {
		g.mu.Lock()
		g.ensureDoneLocked()
		if g.epoch != sentEpoch {
			o, r, c := g.lastOutcome, g.lastRotations, g.lastCause
			g.mu.Unlock()

			return o, r, c, false
		}
		if !g.waitingRotate {
			g.waitingRotate = true
			g.mu.Unlock()

			return huntFresh, 0, "", true
		}
		ch := g.done
		g.mu.Unlock()

		select {
		case <-ctx.Done():
			return huntCancelled, 0, "", false
		case <-ch:
		}
	}
}

// probeSingleflight shares one probe flight per (epoch, credential). A flight
// is removed as soon as it finishes so a later 429 always probes afresh; there
// is no long-lived healthy cache. A flight whose epoch moved or whose round
// started rotating while the probe ran is discarded as stale.
func (g *egressGate) probeSingleflight(ctx context.Context, epoch uint64, credFP string, fn func() openCodeProbeResult) (openCodeProbeResult, openCodeRejectCause, openCodeProbeStatus) {
	key := openCodeProbeKey{epoch: epoch, cred: credFP}
	g.mu.Lock()
	if g.epoch != epoch || g.waitingRotate {
		g.mu.Unlock()

		return openCodeProbeResult{}, "", openCodeProbeStale
	}
	if g.probes == nil {
		g.probes = make(map[openCodeProbeKey]*openCodeProbeFlight)
	}
	if flight, ok := g.probes[key]; ok {
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return openCodeProbeResult{}, "", openCodeProbeCancelled
		case <-flight.done:
		}
		g.mu.Lock()
		if ctx.Err() != nil {
			g.mu.Unlock()

			return openCodeProbeResult{}, "", openCodeProbeCancelled
		}
		if g.epoch != epoch || g.waitingRotate || flight.stale {
			g.mu.Unlock()

			return openCodeProbeResult{}, "", openCodeProbeStale
		}
		res, cause := flight.result, flight.cause
		g.mu.Unlock()

		return res, cause, openCodeProbeDone
	}
	flight := &openCodeProbeFlight{done: make(chan struct{})}
	g.probes[key] = flight
	g.mu.Unlock()

	res := fn()
	cause := classifyOpenCodeProbe(res)

	g.mu.Lock()
	stale := g.epoch != epoch || g.waitingRotate
	flight.result = res
	flight.cause = cause
	flight.stale = stale
	if curr, ok := g.probes[key]; ok && curr == flight {
		delete(g.probes, key)
	}
	g.mu.Unlock()
	close(flight.done)

	if stale {
		return res, cause, openCodeProbeStale
	}

	return res, cause, openCodeProbeDone
}

// waitRotation blocks while a rotation round is in progress, returning false
// if the caller's context ends first.
func (g *egressGate) waitRotation(ctx context.Context) bool {
	for {
		g.mu.Lock()
		if !g.waitingRotate {
			g.mu.Unlock()

			return true
		}
		g.ensureDoneLocked()
		ch := g.done
		g.mu.Unlock()

		select {
		case <-ctx.Done():
			return false
		case <-ch:
		}
	}
}

func (g *egressGate) verifiedFor(epoch uint64, credFP string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.verifiedEpoch == epoch && g.verifiedCred == credFP
}

// finishLeader closes out a rotation round: it records the outcome, bumps
// the epoch so late 429s from the spent bucket read as stale, installs the
// channel the next round's followers will wait on, and wakes this round's
// followers. The leader runs it from a defer so no outcome — success,
// permanent failure, cancellation, even a panic — can leave the gate shut.
func (g *egressGate) finishLeader(outcome huntOutcome, rotations int) {
	g.finishLeaderRound(outcome, rotations, "", "")
}

func (g *egressGate) finishLeaderRound(outcome huntOutcome, rotations int, cause openCodeRejectCause, verifiedCred string) {
	g.mu.Lock()
	g.ensureDoneLocked()
	old := g.done
	g.done = make(chan struct{})
	g.epoch++
	newEpoch := g.epoch
	g.lastOutcome = outcome
	g.lastRotations = rotations
	g.lastCause = cause
	g.waitingRotate = false
	if outcome == huntFresh {
		g.verifiedEpoch = newEpoch
		g.verifiedCred = verifiedCred
	} else {
		g.verifiedEpoch = 0
		g.verifiedCred = ""
	}
	g.mu.Unlock()

	close(old)
}

func (p *Proxy) effectiveEgressRetryDelay() time.Duration {
	if p.egressRetryDelay > 0 {
		return p.egressRetryDelay
	}

	return time.Second
}

// warpRotator is the slice of the warp manager the proxy needs. Keeping it an
// interface lets the 429 branch be tested without a WARP daemon.
type warpRotator interface {
	Rotate(ctx context.Context) (bool, error)
	Status() warp.Snapshot
	MarkSpent(bucket string)
	IsSpent(bucket string) bool
}

// relayRecycler is the slice of the relay manager the proxy needs to drop
// warm connections after an egress rotation.
type relayRecycler interface {
	Recycle(ctx context.Context, baseURL string) error
}

// SetWarp installs the egress rotator used when an opencode leg hits its free
// tier. Passing nil disables rotation.
func (p *Proxy) SetWarp(r warpRotator) {
	p.warpMu.Lock()
	p.warpRotator = r
	p.warpMu.Unlock()
}

// rotateWarp asks the configured rotator for a new egress bucket. With no
// rotator installed it reports warp.ErrDisabled, the permanent failure the
// gate leader treats as exhausted.
func (p *Proxy) rotateWarp(ctx context.Context) (bool, error) {
	p.warpMu.Lock()
	r := p.warpRotator
	p.warpMu.Unlock()

	if r == nil {
		return false, warp.ErrDisabled
	}

	return r.Rotate(ctx)
}

// WarpStatus reports the rotator snapshot for the admin console, or nil when
// no rotator is configured.
func (p *Proxy) WarpStatus() *warp.Snapshot {
	p.warpMu.Lock()
	r := p.warpRotator
	p.warpMu.Unlock()

	if r == nil {
		return nil
	}

	snapshot := r.Status()

	return &snapshot
}

// SetRelayRecycler installs the relay child recycler used after an egress
// rotation. Passing nil disables recycling (the gate still retries).
func (p *Proxy) SetRelayRecycler(r relayRecycler) {
	p.relayMu.Lock()
	p.relayRecycler = r
	p.relayMu.Unlock()
}

func (p *Proxy) warpRotatorInstance() warpRotator {
	p.warpMu.Lock()
	defer p.warpMu.Unlock()

	return p.warpRotator
}

func (p *Proxy) warpBucket() string {
	r := p.warpRotatorInstance()
	if r == nil {
		return ""
	}

	return r.Status().Bucket
}

func (p *Proxy) markWarpSpent(bucket string) {
	if r := p.warpRotatorInstance(); r != nil {
		r.MarkSpent(bucket)
	}
}

func (p *Proxy) relayRecyclerInstance() relayRecycler {
	p.relayMu.Lock()
	defer p.relayMu.Unlock()

	return p.relayRecycler
}

// debug controls the per-request routing trace (which model, which provider
// served it). advancedDebug additionally logs response bodies. Failure lines —
// dead keys, retries, exhausted providers — are always logged regardless, since
// they are what an operator needs when a provider breaks.
func NewProxy(reg *provider.Registry, client *http.Client, log *log.Logger, debug bool, advancedDebug bool, forceStream bool, forwardClientHeaders bool, allowClientHeaders []string, systemPrompt string) *Proxy {
	p := &Proxy{client: client, log: log, debug: debug, advancedDebug: advancedDebug, forceStreamUsage: os.Getenv("ROUTERLLM_TELEMETRY_USAGE") != "off", clineManagers: make(map[string]*cline.Manager), opencodeManagers: make(map[string]*opencode.Manager), workbuddyManagers: make(map[string]*workbuddy.Manager), quotas: make(map[string]map[string]quota.Snapshot)}
	p.forceStream.Store(forceStream)
	p.forwardClientHeaders.Store(forwardClientHeaders)
	p.storeAllowClientHeaders(allowClientHeaders)
	p.telemetry.Store(telemetry.NewMemStore())
	p.registry.Store(reg)
	p.systemPrompt.Store(&systemPrompt)
	p.egressGate.done = make(chan struct{})

	return p
}

// SetTelemetry attaches the request-event sink. Passing nil attaches an
// in-memory no-persist store so recording stays nil-safe everywhere.
func (p *Proxy) SetTelemetry(s *telemetry.Store) {
	if s == nil {
		s = telemetry.NewMemStore()
	}
	p.telemetry.Store(s)
}

// SetOpencodeSystemPrompt configures the harness prompt prepended on
// style: opencode legs when the client body does not already carry it.
func (p *Proxy) SetOpencodeSystemPrompt(prompt string) {
	p.opencodeSystemPrompt.Store(&prompt)
}

func (p *Proxy) recordTelemetry(e telemetry.Event) {
	p.telemetry.Load().Record(e)
}

// RecordTelemetry hands a finished event to the store. Handlers outside
// services (e.g. /v1/messages) use it to close out a RequestTrace they started
// with WithRequestTrace.
func (p *Proxy) RecordTelemetry(e telemetry.Event) {
	p.recordTelemetry(e)
}

func (p *Proxy) Registry() *provider.Registry {
	return p.registry.Load()
}

// Apply swaps in a rebuilt registry. Cline managers are keyed by provider
// base URL, so any manager whose URL is no longer configured is dropped here —
// otherwise it would retain its account store and refresh-token cache for the
// process lifetime.
func (p *Proxy) Apply(reg *provider.Registry, systemPrompt string) {
	p.registry.Store(reg)
	p.systemPrompt.Store(&systemPrompt)
	p.pruneClineManagers(reg)
	p.pruneCodexManager(reg)
	p.pruneOpencodeManagers(reg)
	p.pruneWorkbuddyManagers(reg)
	p.pruneQuotas(reg)
}

// FlushAccounts retries persisting account-file updates that could not be
// written when they happened — a locked file, a read-only mount — so an
// orderly shutdown never leaves an account file behind a rotated refresh
// token and forces a re-login on the next start. Best-effort: failures are
// logged and shutdown continues.
func (p *Proxy) FlushAccounts() {
	for _, m := range snapshotManagers(&p.clineMu, p.clineManagers) {
		if err := m.Flush(); err != nil {
			p.log.Printf("cline: account file not flushed: %v", err)
		}
	}

	p.codexMu.Lock()
	codexManager := p.codexManager
	p.codexMu.Unlock()
	if codexManager != nil {
		if err := codexManager.Flush(); err != nil {
			p.log.Printf("codex: account file not flushed: %v", err)
		}
	}

	for _, m := range snapshotManagers(&p.opencodeMu, p.opencodeManagers) {
		if err := m.Flush(); err != nil {
			p.log.Printf("opencode: account file not flushed: %v", err)
		}
	}

	for _, m := range snapshotManagers(&p.workbuddyMu, p.workbuddyManagers) {
		if err := m.Flush(); err != nil {
			p.log.Printf("workbuddy: account file not flushed: %v", err)
		}
	}
}

// snapshotManagers copies a manager map under its lock so flush work runs
// outside it.
func snapshotManagers[T any](mu *sync.Mutex, managers map[string]T) []T {
	mu.Lock()
	defer mu.Unlock()

	out := make([]T, 0, len(managers))
	for _, m := range managers {
		out = append(out, m)
	}

	return out
}

// ApplySettings swaps the request-shaping options that hot reload can change.
// The allowlist is copied so a caller's slice cannot be mutated under a live
// request; the values are read per request, so a swap applies at once.
func (p *Proxy) ApplySettings(forceStream, forwardClientHeaders bool, allowClientHeaders []string) {
	p.forceStream.Store(forceStream)
	p.forwardClientHeaders.Store(forwardClientHeaders)
	p.storeAllowClientHeaders(allowClientHeaders)
}

// SetDedupeTools turns the global tool-dedupe switch on or off. A leg's own
// dedupe_tools still works when this is off; when this is on, every leg
// dedupes.
func (p *Proxy) SetDedupeTools(enabled bool) {
	p.dedupeTools.Store(enabled)
}

// SetClampToolSchemas turns the global tool-schema depth clamp on or off and
// sets the depth budget every leg is held to. A non-positive maxDepth falls
// back to the settings default.
func (p *Proxy) SetClampToolSchemas(enabled bool, maxDepth int) {
	p.clampTools.Store(enabled)
	if maxDepth <= 0 {
		maxDepth = settings.Current().Limits.SchemaMaxDepth
	}
	p.toolSchemaMaxDepth.Store(int64(maxDepth))
}

// schemaDepthBudget is the depth budget for one request, defaulting when the
// config left it unset.
func (p *Proxy) schemaDepthBudget() int {
	if depth := p.toolSchemaMaxDepth.Load(); depth > 0 {
		return int(depth)
	}

	return settings.Current().Limits.SchemaMaxDepth
}

func (p *Proxy) storeAllowClientHeaders(allow []string) {
	clone := append([]string(nil), allow...)
	p.allowClientHeaders.Store(&clone)
}

// clientHeaderAllowlist returns the configured allowlist, or nil when none was
// stored — both mean "forward everything not denied".
func (p *Proxy) clientHeaderAllowlist() []string {
	if allow := p.allowClientHeaders.Load(); allow != nil {
		return *allow
	}

	return nil
}

// captureQuota records the Codex rate-limit headers carried on one upstream
// response. Every response repeats them, so the snapshot stays current without
// any extra request; the warn line fires once per upward crossing of the
// threshold and re-arms after the value drops back below it.
func (p *Proxy) captureQuota(providerName, key string, header http.Header) {
	snapshot, ok := quota.ParseHeaders(header)
	if !ok {
		return
	}

	p.quotaMu.Lock()
	byKey := p.quotas[providerName]
	if byKey == nil {
		byKey = make(map[string]quota.Snapshot)
		p.quotas[providerName] = byKey
	}
	previous, had := byKey[key]
	byKey[key] = snapshot
	p.quotaMu.Unlock()

	if snapshot.Primary == nil {
		return
	}
	wasAbove := had && previous.Primary != nil && previous.Primary.UsedPercent >= quota.WarnPercent
	if snapshot.Primary.UsedPercent >= quota.WarnPercent && !wasAbove {
		p.log.Printf("codex quota: provider=%s key=%s primary=%d%% window=%dm resets_at=%s", providerName, maskKey(key), snapshot.Primary.UsedPercent, snapshot.Primary.WindowMinutes, quotaResetLabel(snapshot.Primary.ResetAt))
	}
}

func quotaResetLabel(resetAt int64) string {
	if resetAt == 0 {
		return "unknown"
	}

	return time.Unix(resetAt, 0).Format(time.RFC3339)
}

// Quota returns the last Codex rate-limit snapshot observed for one provider key.
func (p *Proxy) Quota(providerName, key string) (quota.Snapshot, bool) {
	p.quotaMu.Lock()
	defer p.quotaMu.Unlock()

	snapshot, ok := p.quotas[providerName][key]

	return snapshot, ok
}

// pruneQuotas drops quota state for providers that are no longer configured.
func (p *Proxy) pruneQuotas(reg *provider.Registry) {
	live := make(map[string]bool)
	for _, pc := range reg.ProviderConfigs() {
		if !pc.Disabled {
			live[pc.Name] = true
		}
	}

	p.quotaMu.Lock()
	defer p.quotaMu.Unlock()

	for name := range p.quotas {
		if !live[name] {
			delete(p.quotas, name)
		}
	}
}

func (p *Proxy) Models() []string {
	return p.registry.Load().AllModels()
}

func copyClientHeaders(dst, src *http.Request, allow []string) {
	allowed := make(map[string]bool, len(allow))
	for _, h := range allow {
		allowed[strings.ToLower(strings.TrimSpace(h))] = true
	}
	for key, values := range src.Header {
		lk := strings.ToLower(key)
		if hopByHopHeaders[lk] || clientCredentialHeaders[lk] {
			continue
		}
		if len(allow) > 0 && !allowed[lk] {
			continue
		}
		dst.Header[key] = append([]string(nil), values...)
	}
}
