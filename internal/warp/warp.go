// Package warp rotates the Cloudflare WARP egress address a provider leg
// leaves from. The OpenCode free tier counts requests per source network per
// UTC day (/32 for IPv4, /64 for IPv6) and answers a spent bucket with a
// 429 FreeUsageLimitError — the same status and body it uses for every other
// client-shape rejection. Reconnecting WARP hands out a fresh block, so the
// manager disconnects, reconnects, and verifies the new bucket before the
// caller retries.
//
// The package owns no HTTP state: the proxy calls Rotate from its 429 branch,
// and the relay child receives the proxy URL separately.
package warp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Config is the resolved warp_opencode block. The config loader fills every
// field, so the zero value is never used.
type Config struct {
	Enabled        bool
	Proxy          string
	WarpBin        string
	RotateOnLimit  bool
	RotateMax      int
	RotateWindow   time.Duration
	Settle         time.Duration
	VerifyAttempts int
	VerifyURL      string
}

// Snapshot is what the admin console shows for the manager. It carries no
// secrets: the proxy URL is a loopback listener and the bucket is already
// public information (it is what the upstream keys its quota on).
type Snapshot struct {
	Enabled        bool   `json:"enabled"`
	Proxy          string `json:"proxy"`
	Bucket         string `json:"bucket,omitempty"`
	RotationsUsed  int    `json:"rotations_used"`
	RotationsLeft  int    `json:"rotations_left"`
	SpentBlocks    int    `json:"spent_blocks"`
	LastRotateUnix int64  `json:"last_rotate_unix,omitempty"`
	LastError      string `json:"last_error,omitempty"`
}

// ErrDisabled means rotation is permanently off for this manager: either
// rotation is not enabled in config, or the proxy client was never built
// from a valid proxy URL. Retrying Rotate will not change the outcome.
var ErrDisabled = errors.New("warp: rotation disabled")

// ErrCapped means the configured rotation budget for the current window
// (RotateMax rotations per RotateWindow) is already spent.
var ErrCapped = errors.New("warp: rotation cap reached")

// ErrNoFreshBucket means every reconnect attempt landed on the previous
// bucket or on a bucket already marked spent for today: WARP has no fresh
// egress left to offer right now. It is permanent for the current gate
// round (retrying Rotate in a tight loop would only reconnect onto the
// same spent pool), so callers fall back to their normal wait instead of
// spinning the tunnel.
var ErrNoFreshBucket = errors.New("warp: no fresh bucket")

// errKeptBucket / errSpentBucket classify a single failed reconnect
// attempt: the probe succeeded, but the bucket is not usable because it
// is the one we left on, or it is already marked spent.
var (
	errKeptBucket  = errors.New("kept bucket")
	errSpentBucket = errors.New("spent bucket")
)

const (
	defaultCommandTimeout = 15 * time.Second
	defaultAttemptTimeout = 45 * time.Second
)

// runner executes one warp-cli invocation. Tests replace it with a fake so the
// rotation sequence can be exercised without a WARP daemon.
type runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Manager rotates the WARP egress and verifies the resulting bucket. It is
// safe for concurrent use: Rotate serializes on a mutex so two requests that
// hit 429 at the same time produce one reconnect, not two.
type Manager struct {
	cfg     Config
	client  *http.Client
	run     runner
	now     func() time.Time
	sleep   func(context.Context, time.Duration) bool
	logFunc func(string, ...any)

	commandTimeout time.Duration
	attemptTimeout time.Duration

	mu       sync.Mutex
	bucket   string
	rotated  []time.Time
	spent    map[string]string // block -> UTC day marked spent; quota resets at 00:00 UTC
	lastErr  string
	lastUnix int64
	rotateMu sync.Mutex
}

// New builds a manager from a resolved config. A logger is optional; without
// one the manager stays silent, which is what tests want.
func New(cfg Config, logf func(string, ...any)) *Manager {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	m := &Manager{
		cfg:            cfg,
		run:            execRunner,
		now:            time.Now,
		sleep:          sleepCtx,
		logFunc:        logf,
		commandTimeout: defaultCommandTimeout,
		attemptTimeout: defaultAttemptTimeout,
		spent:          map[string]string{},
	}
	if cfg.Proxy != "" {
		if pu, err := url.Parse(cfg.Proxy); err == nil {
			m.client = &http.Client{
				Timeout:   10 * time.Second,
				Transport: &http.Transport{Proxy: http.ProxyURL(pu)},
			}
		}
	}

	return m
}

// Config returns the resolved settings the manager was built with.
func (m *Manager) Config() Config {
	return m.cfg
}

func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// Bound the wait for inherited stdout/stderr pipes after a kill so a
	// grandchild holding them cannot block CombinedOutput past the deadline.
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return out, fmt.Errorf("%s %s: %w (%s)", name, strings.Join(args, " "), ctxErr, strings.TrimSpace(string(out)))
		}

		return out, fmt.Errorf("%s %s: %w (%s)", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}

	return out, nil
}

// runCLI runs one warp-cli command under the per-command timeout, so a
// hung warp-cli process is killed instead of blocking the caller forever.
// The parent context decides which deadline matters: Ensure passes the
// caller's context, Rotate passes the per-attempt context.
func (m *Manager) runCLI(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, m.effectiveCommandTimeout())
	defer cancel()

	return m.run(cmdCtx, name, args...)
}

func (m *Manager) effectiveCommandTimeout() time.Duration {
	if m.commandTimeout > 0 {
		return m.commandTimeout
	}

	return defaultCommandTimeout
}

func (m *Manager) effectiveAttemptTimeout() time.Duration {
	if m.attemptTimeout > 0 {
		return m.attemptTimeout
	}

	return defaultAttemptTimeout
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Ensure prepares the WARP daemon for proxy egress and records the current
// bucket. Startup calls it once; a failure there is fatal for the process
// because an enabled block that cannot rotate would silently serve a spent
// bucket.
func (m *Manager) Ensure(ctx context.Context) error {
	if !m.cfg.Enabled {
		return nil
	}
	if m.cfg.Proxy == "" || m.client == nil {
		return errors.New("warp: proxy URL is not a valid http(s) URL")
	}

	port, err := portOf(m.cfg.Proxy)
	if err != nil {
		return err
	}

	if _, err := m.runCLI(ctx, m.cfg.WarpBin, "--accept-tos", "mode", "proxy"); err != nil {
		return fmt.Errorf("warp: set proxy mode: %w", err)
	}
	if _, err := m.runCLI(ctx, m.cfg.WarpBin, "--accept-tos", "proxy", "port", port); err != nil {
		return fmt.Errorf("warp: set proxy port: %w", err)
	}
	if _, err := m.runCLI(ctx, m.cfg.WarpBin, "--accept-tos", "connect"); err != nil {
		return fmt.Errorf("warp: connect: %w", err)
	}
	if !m.sleep(ctx, m.cfg.Settle) {
		return ctx.Err()
	}

	bucket, err := m.probe(ctx)
	if err != nil {
		return fmt.Errorf("warp: verify egress: %w", err)
	}

	m.mu.Lock()
	m.bucket = bucket
	m.lastErr = ""
	m.mu.Unlock()

	m.logFunc("warp: egress bucket %s via %s", bucket, m.cfg.Proxy)

	return nil
}

// Rotate reconnects WARP until the egress lands on a bucket different from
// the one recorded last and not marked spent, or the attempts run out. It
// returns true only when a new bucket was verified, which is the caller's
// cue to retry the request. A permanent failure — rotation disabled, the
// rotation cap for the current window already spent, or every attempt
// landing on the previous/spent pool (ErrNoFreshBucket) — returns
// ErrDisabled, ErrCapped, or ErrNoFreshBucket; every other failure is
// transient and returns the wrapped cause.
func (m *Manager) Rotate(ctx context.Context) (bool, error) {
	if !m.cfg.Enabled || !m.cfg.RotateOnLimit {
		return false, ErrDisabled
	}
	if m.client == nil {
		m.recordErr("proxy URL is not a valid http(s) URL")

		return false, ErrDisabled
	}

	// One reconnect at a time: concurrent callers would otherwise interleave
	// disconnect/connect sequences and probe a tunnel another caller is
	// tearing down.
	m.rotateMu.Lock()
	defer m.rotateMu.Unlock()

	m.mu.Lock()
	if !m.allowRotationLocked(m.now()) {
		m.mu.Unlock()
		m.logFunc("warp: rotation cap reached (%d per %s)", m.cfg.RotateMax, m.cfg.RotateWindow)

		return false, ErrCapped
	}
	previous := m.bucket
	m.mu.Unlock()

	// The reconnect sequence runs detached from the caller's context: a
	// client disconnecting mid-rotation must not strand the tunnel in the
	// disconnected state between disconnect and connect. Detached does not
	// mean unbounded: every attempt carries an attempt deadline and every
	// warp-cli command inside it a shorter command deadline, so a hung
	// warp-cli is killed and Rotate returns instead of hanging forever.
	detached := context.WithoutCancel(ctx)
	var lastRetryErr error
	staleOnly := true
	for attempt := 1; attempt <= m.cfg.VerifyAttempts; attempt++ {
		attemptCtx, cancelAttempt := context.WithTimeout(detached, m.effectiveAttemptTimeout())
		rotated, retryErr, err := m.rotateAttempt(attemptCtx, previous, attempt)
		cancelAttempt()
		if err != nil {
			return false, err
		}
		if rotated {
			return true, nil
		}
		lastRetryErr = retryErr
		if !errors.Is(retryErr, errKeptBucket) && !errors.Is(retryErr, errSpentBucket) {
			staleOnly = false
		}
	}

	if staleOnly && lastRetryErr != nil {
		msg := fmt.Sprintf("no fresh bucket after %d attempt(s): %v", m.cfg.VerifyAttempts, lastRetryErr)
		m.recordErr(msg)

		return false, fmt.Errorf("warp: %w: %v", ErrNoFreshBucket, lastRetryErr)
	}

	msg := fmt.Sprintf("no new bucket after %d attempt(s)", m.cfg.VerifyAttempts)
	m.recordErr(msg)
	if lastRetryErr != nil {
		return false, fmt.Errorf("warp: %s: %w", msg, lastRetryErr)
	}

	return false, errors.New("warp: " + msg)
}

// rotateAttempt runs one disconnect → connect → probe cycle under ctx,
// which Rotate has already detached from caller cancellation and bounded
// with the attempt deadline. rotated reports a verified new bucket. A
// non-nil err aborts the whole rotation (disconnect, connect, or sleep
// failure); (false, retryErr, nil) asks Rotate for the next attempt and
// retryErr is surfaced as the cause if the attempts run out.
func (m *Manager) rotateAttempt(ctx context.Context, previous string, attempt int) (bool, error, error) {
	if _, err := m.runCLI(ctx, m.cfg.WarpBin, "--accept-tos", "disconnect"); err != nil {
		m.recordErr(fmt.Sprintf("disconnect: %v", err))

		return false, nil, fmt.Errorf("warp: disconnect: %w", err)
	}
	if !m.sleep(ctx, 2*time.Second) {
		err := rotationInterrupted(ctx)
		m.recordErr(err.Error())

		return false, nil, err
	}
	if _, err := m.runCLI(ctx, m.cfg.WarpBin, "--accept-tos", "connect"); err != nil {
		m.recordErr(fmt.Sprintf("connect: %v", err))

		return false, nil, fmt.Errorf("warp: connect: %w", err)
	}
	if !m.sleep(ctx, m.cfg.Settle) {
		err := rotationInterrupted(ctx)
		m.recordErr(err.Error())

		return false, nil, err
	}

	bucket, err := m.probe(ctx)
	if err != nil {
		m.recordErr(fmt.Sprintf("probe: %v", err))

		return false, err, nil
	}
	if bucket == previous {
		m.logFunc("warp: attempt %d kept bucket %s — retrying", attempt, bucket)

		return false, fmt.Errorf("attempt %d kept bucket %s: %w", attempt, bucket, errKeptBucket), nil
	}
	if m.IsSpent(bucket) {
		m.logFunc("warp: attempt %d landed on spent bucket %s — reconnecting again", attempt, bucket)

		return false, fmt.Errorf("attempt %d landed on spent bucket %s: %w", attempt, bucket, errSpentBucket), nil
	}

	m.mu.Lock()
	m.bucket = bucket
	m.rotated = append(m.rotated, m.now())
	m.lastErr = ""
	m.lastUnix = m.now().Unix()
	m.mu.Unlock()

	m.logFunc("warp: egress bucket %s → %s (attempt %d)", previous, bucket, attempt)

	return true, nil, nil
}

// rotationInterrupted builds the transient error reported when a rotation
// sleep ends early — in practice the attempt deadline expiring, since the
// attempt context is detached from the caller.
func rotationInterrupted(ctx context.Context) error {
	err := ctx.Err()
	if err == nil {
		err = errors.New("rotation sleep interrupted")
	}

	return fmt.Errorf("warp: rotation interrupted: %w", err)
}

// Status reports the rotation budget and the last bucket for the console.
func (m *Manager) Status() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	used := m.recentRotationsLocked(m.now())
	left := m.cfg.RotateMax - used
	if left < 0 {
		left = 0
	}
	m.pruneSpentLocked()

	return Snapshot{
		Enabled:        m.cfg.Enabled,
		Proxy:          m.cfg.Proxy,
		Bucket:         m.bucket,
		RotationsUsed:  used,
		RotationsLeft:  left,
		SpentBlocks:    len(m.spent),
		LastRotateUnix: m.lastUnix,
		LastError:      m.lastErr,
	}
}

// MarkSpent records a bucket as exhausted for the current UTC day, so later
// rotations skip it instead of landing back on a known-spent block (WARP
// hands out a small rotating pool whose members repeat). An empty bucket
// marks the currently recorded one. Marks expire at 00:00 UTC, when the
// gateway resets every block.
func (m *Manager) MarkSpent(bucket string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if bucket == "" {
		bucket = m.bucket
	}
	if bucket == "" {
		return
	}
	if m.spent == nil {
		m.spent = map[string]string{}
	}
	m.pruneSpentLocked()
	m.spent[bucket] = m.now().UTC().Format("2006-01-02")
}

// IsSpent reports whether a bucket was marked spent for today (UTC).
func (m *Manager) IsSpent(bucket string) bool {
	if bucket == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.pruneSpentLocked()
	_, ok := m.spent[bucket]

	return ok
}

func (m *Manager) pruneSpentLocked() {
	today := m.now().UTC().Format("2006-01-02")
	for bucket, day := range m.spent {
		if day != today {
			delete(m.spent, bucket)
		}
	}
}

// Stop exists so the caller can wire a defer symmetrically with the relay
// manager. Rotations hold no background goroutine, so there is nothing to
// cancel.
func (m *Manager) Stop() {}

func (m *Manager) probe(ctx context.Context) (string, error) {
	if m.client != nil {
		m.client.CloseIdleConnections()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.cfg.VerifyURL, nil)
	if err != nil {
		return "", err
	}

	resp, err := m.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("verify endpoint returned %s", resp.Status)
	}

	buf, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
	if err != nil {
		return "", err
	}
	fields := parseTrace(string(buf))

	ip := fields["ip"]
	if ip == "" {
		return "", errors.New("verify response carried no ip= line")
	}
	if fields["warp"] == "off" {
		return "", errors.New("egress is not on the warp tunnel (warp=off)")
	}

	return Bucket(ip), nil
}

func (m *Manager) allowRotationLocked(now time.Time) bool {
	if m.cfg.RotateMax <= 0 {
		return true
	}

	return m.recentRotationsLocked(now) < m.cfg.RotateMax
}

// recentRotationsLocked prunes the ledger to the window and returns its size.
// The prune is what makes the cap a rate limit rather than a lifetime budget.
func (m *Manager) recentRotationsLocked(now time.Time) int {
	if m.cfg.RotateWindow <= 0 {
		return len(m.rotated)
	}

	cutoff := now.Add(-m.cfg.RotateWindow)
	kept := m.rotated[:0]
	for _, at := range m.rotated {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	m.rotated = kept

	return len(m.rotated)
}

func (m *Manager) recordErr(message string) {
	m.mu.Lock()
	m.lastErr = message
	m.mu.Unlock()

	m.logFunc("warp: %s", message)
}

// parseTrace reads the cloudflare /cdn-cgi/trace body into its key=value map.
func parseTrace(body string) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(body, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		fields[key] = value
	}

	return fields
}

// Bucket is the quota key the gateway derives from an address: the whole IPv4
// address, or the IPv6 /64 prefix. An IPv4-mapped IPv6 address is compared as
// its IPv4 form, matching the gateway's own truncation. Masking through netip
// rather than splitting the canonical string keeps zero hextets stable —
// "2a09:bac5:5754::1" and "2a09:bac5:5754:0:1::1" must land on one key.
func Bucket(ip string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return strings.TrimSpace(ip)
	}

	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}

	return netip.PrefixFrom(addr, 64).Masked().Addr().String()
}

func portOf(proxyURL string) (string, error) {
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		return "", fmt.Errorf("warp: parse proxy URL: %w", err)
	}
	port := parsed.Port()
	if port == "" {
		return "", fmt.Errorf("warp: proxy URL %q has no port", proxyURL)
	}

	return port, nil
}
