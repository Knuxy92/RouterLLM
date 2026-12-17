package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"routerllm/internal/config"
	"routerllm/internal/model"
	"routerllm/internal/opencode"
	"routerllm/internal/provider"
	"routerllm/internal/warp"
)

// fakeWarpRotator stands in for the WARP manager so the 429 branch can be
// exercised without a daemon. failTimes transient failures are consumed
// before success; blockCh, when set, holds a rotation open until the test
// closes it (signalled on enteredCh). The rotation counter moves only when
// a rotation actually proceeds past the block, so a handler keying off
// RotationCount()==0 sees the pre-rotation bucket for the whole round.
// maxRotations, when positive, caps the number of successful rotations:
// calls past it report rotateErr (or ErrNoFreshBucket), simulating a spent
// bucket pool with nothing fresh left to offer.
type fakeWarpRotator struct {
	mu           sync.Mutex
	rotate       bool
	rotateErr    error
	failTimes    int
	maxRotations int
	transientErr error
	blockCh      chan struct{}
	enteredCh    chan struct{}
	rotations    int
	bucket       string
	seq          int
	spent        map[string]bool
}

func (f *fakeWarpRotator) Rotate(ctx context.Context) (bool, error) {
	f.mu.Lock()
	blockCh := f.blockCh
	enteredCh := f.enteredCh
	f.mu.Unlock()

	if blockCh != nil {
		if enteredCh != nil {
			select {
			case enteredCh <- struct{}{}:
			default:
			}
		}
		select {
		case <-blockCh:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.rotations++
	if f.maxRotations > 0 && f.rotations > f.maxRotations {
		if f.rotateErr != nil {
			return false, f.rotateErr
		}

		return false, warp.ErrNoFreshBucket
	}
	if f.failTimes > 0 {
		f.failTimes--
		if f.transientErr != nil {
			return false, f.transientErr
		}

		return false, errors.New("warp: transient rotation failure")
	}
	if !f.rotate {
		if f.rotateErr != nil {
			return false, f.rotateErr
		}

		return false, errors.New("warp: transient rotation failure")
	}
	f.seq++
	f.bucket = fmt.Sprintf("bucket-%d", f.seq)

	return true, nil
}

func (f *fakeWarpRotator) RotationCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.rotations
}

func (f *fakeWarpRotator) Bucket() string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.bucket
}

func (f *fakeWarpRotator) Status() warp.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()

	return warp.Snapshot{Enabled: true, Bucket: f.bucket}
}

func (f *fakeWarpRotator) MarkSpent(bucket string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.spent == nil {
		f.spent = map[string]bool{}
	}
	f.spent[bucket] = true
}

func (f *fakeWarpRotator) IsSpent(bucket string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.spent[bucket]
}

// fakeRelayRecycler records the origins the gate asked it to recycle.
type fakeRelayRecycler struct {
	mu      sync.Mutex
	origins []string
}

func (f *fakeRelayRecycler) Recycle(_ context.Context, baseURL string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.origins = append(f.origins, baseURL)

	return nil
}

func (f *fakeRelayRecycler) Origins() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.origins...)
}

func opencodeLimitBody() string {
	return `{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached"}}`
}

func TestOpencode429RotatesWarpAndRetries(t *testing.T) {
	var requests, probes atomic.Int64
	rotator := &fakeWarpRotator{rotate: true}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Equal(body, opencode.ProbeBody()) {
			probes.Add(1)
			if rotator.RotationCount() == 0 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, opencodeLimitBody())

				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")

			return
		}
		requests.Add(1)
		if rotator.RotationCount() == 0 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())

			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	proxy.SetWarp(rotator)

	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if err != nil {
		t.Fatalf("ForwardRaw: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the rotated retry", resp.StatusCode)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("real requests = %d, want 2 (429, rotated retry)", got)
	}
	if got := probes.Load(); got != 2 {
		t.Fatalf("probes = %d, want 2 (quota probe on old bucket, healthy probe on new bucket)", got)
	}
	if got := rotator.RotationCount(); got != 1 {
		t.Fatalf("rotations = %d, want 1", got)
	}
}

func TestOpencode429WithoutRotationKeepsOldBehaviour(t *testing.T) {
	attempts := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, opencodeLimitBody())
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	rotator := &fakeWarpRotator{rotate: false, rotateErr: warp.ErrDisabled}
	proxy.SetWarp(rotator)

	// A permanent rotation failure finishes the gate round exhausted at
	// once and leads into the free-limit wait, which blocks until the
	// context ends — bound each send so the test does not wait it out.
	send := func() error {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(""))
		ctx, cancel := context.WithTimeout(req.Context(), 200*time.Millisecond)
		defer cancel()
		resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions", req.WithContext(ctx), anonChatBody())
		if resp != nil {
			resp.Body.Close()
		}

		return err
	}
	if err := send(); err == nil {
		t.Fatal("ForwardRaw succeeded although the bucket never changed")
	}
	if attempts != 2 {
		t.Fatalf("upstream attempts = %d, want 2 (real hit plus quota probe, then the free-limit wait)", attempts)
	}
	if got := rotator.RotationCount(); got != 1 {
		t.Fatalf("rotation attempts = %d, want 1", got)
	}
	// The exhausted round is not cached either: the next send reaches the
	// upstream again (one quota probe and one rotation attempt per send).
	if err := send(); err == nil {
		t.Fatal("second ForwardRaw succeeded although the bucket never changed")
	}
	if attempts != 4 {
		t.Fatalf("upstream attempts = %d after two sends, want 4", attempts)
	}
	if got := rotator.RotationCount(); got != 2 {
		t.Fatalf("rotation attempts = %d after two sends, want 2", got)
	}
}

func TestOpencode429RotatesUnlimitedFreshBuckets(t *testing.T) {
	var requests, probes atomic.Int64
	rotator := &fakeWarpRotator{rotate: true}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Equal(body, opencode.ProbeBody()) {
			probes.Add(1)
			switch rotator.Bucket() {
			case "", "bucket-1", "bucket-2":
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, opencodeLimitBody())

				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")

			return
		}
		requests.Add(1)
		if rotator.Bucket() == "" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())

			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	proxy.SetWarp(rotator)

	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if err != nil {
		t.Fatalf("ForwardRaw: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after rotating through fresh buckets", resp.StatusCode)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("real requests = %d, want 2 (429, rotated retry)", got)
	}
	if got := probes.Load(); got != 4 {
		t.Fatalf("probes = %d, want 4 (old bucket quota, then one per fresh bucket)", got)
	}
	if got := rotator.RotationCount(); got != 3 {
		t.Fatalf("rotations = %d, want 3 (no per-request gate cap)", got)
	}
	// Each fresh bucket probed quota was marked spent; the bucket that
	// finally probed healthy was never marked spent.
	if !rotator.IsSpent("bucket-1") || !rotator.IsSpent("bucket-2") {
		t.Fatalf("spent = bucket-1:%v bucket-2:%v, want both marked after quota probes", rotator.IsSpent("bucket-1"), rotator.IsSpent("bucket-2"))
	}
	if rotator.IsSpent("bucket-3") {
		t.Fatal("bucket-3 served the healthy probe but was marked spent")
	}
}

func TestOpencode429NoFreshBucketWaitsInsteadOfSpinning(t *testing.T) {
	var requests, probes atomic.Int64

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Equal(body, opencode.ProbeBody()) {
			probes.Add(1)
		} else {
			requests.Add(1)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, opencodeLimitBody())
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	rotator := &fakeWarpRotator{rotate: false, rotateErr: warp.ErrNoFreshBucket}
	proxy.SetWarp(rotator)

	// ErrNoFreshBucket ends the gate round exhausted at once and leads into
	// the free-limit wait, which blocks until the context ends — bound the
	// send so the test does not wait it out. A spinning gate would show up
	// here as many Rotate calls before the context ends.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(""))
	ctx, cancel := context.WithTimeout(req.Context(), 200*time.Millisecond)
	defer cancel()
	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions", req.WithContext(ctx), anonChatBody())
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("ForwardRaw succeeded although no fresh bucket exists")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("real requests = %d, want 1 (real hit only, then the wait)", got)
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("probes = %d, want 1 (quota diagnosis before the wait)", got)
	}
	if got := rotator.RotationCount(); got != 1 {
		t.Fatalf("rotation attempts = %d, want 1 (no fresh bucket: stop rotating, wait)", got)
	}
}

func TestOpencodeLoginKey429RotatesUnlimitedFreshBuckets(t *testing.T) {
	var requests, probes atomic.Int64
	rotator := &fakeWarpRotator{rotate: true}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/device/token") {
			opencodeTokenExchange(w, r)

			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer oc_access_token" {
			t.Errorf("login attempt Authorization = %q, want Bearer oc_access_token", got)
		}
		body, _ := io.ReadAll(r.Body)
		if bytes.Equal(body, opencode.ProbeBody()) {
			probes.Add(1)
			if rotator.RotationCount() < 2 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, opencodeLimitBody())

				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")

			return
		}
		requests.Add(1)
		if rotator.RotationCount() == 0 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())

			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := newOpencodeAnonProxy(t, upstream, opencodeAnonRegistry(upstream, "", "oc_refresh_token"))
	proxy.SetWarp(rotator)

	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after rotating the login key through fresh buckets", resp.StatusCode)
	}
	if got := rotator.RotationCount(); got != 2 {
		t.Fatalf("rotations = %d, want 2 (one per fresh bucket, uncapped)", got)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("real requests = %d, want 2 (429, rotated retry)", got)
	}
	if got := probes.Load(); got != 3 {
		t.Fatalf("probes = %d, want 3 (old bucket quota, fresh bucket quota, clean bucket)", got)
	}
}

func TestOpencodeGateConcurrent429SingleRotation(t *testing.T) {
	const sends = 20
	var requests, probes atomic.Int64

	var bodiesMu sync.Mutex
	var requestBodies, probeBodies []string

	allLanded := make(chan struct{})
	var allLandedOnce sync.Once
	blockCh := make(chan struct{})
	enteredCh := make(chan struct{}, 1)
	rotator := &fakeWarpRotator{rotate: true, blockCh: blockCh, enteredCh: enteredCh, bucket: "bucket-0"}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Equal(body, opencode.ProbeBody()) {
			probes.Add(1)
			bodiesMu.Lock()
			probeBodies = append(probeBodies, string(body))
			bodiesMu.Unlock()
			if rotator.Bucket() == "bucket-0" {
				select {
				case <-allLanded:
				case <-time.After(5 * time.Second):
				}
				// Let every real 429 client join the in-flight probe before
				// the quota verdict is published.
				time.Sleep(50 * time.Millisecond)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, opencodeLimitBody())

				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")

			return
		}

		bodiesMu.Lock()
		requestBodies = append(requestBodies, string(body))
		bodiesMu.Unlock()
		if requests.Add(1) == sends {
			allLandedOnce.Do(func() { close(allLanded) })
		}
		if rotator.RotationCount() == 0 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())

			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	proxy.SetWarp(rotator)

	var wg sync.WaitGroup
	errs := make([]error, sends)
	statuses := make([]int, sends)
	for i := range sends {
		wg.Add(1)
		go func() {
			defer wg.Done()

			resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
				httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
				anonChatBody())
			errs[i] = err
			if resp != nil {
				statuses[i] = resp.StatusCode
				resp.Body.Close()
			}
		}()
	}

	// Hold the rotation open until every send has landed its first (429)
	// attempt on the spent bucket, then let the single leader finish.
	deadline := time.Now().Add(5 * time.Second)
	for requests.Load() < sends {
		if time.Now().After(deadline) {
			close(allLanded)
			close(blockCh)
			wg.Wait()
			t.Fatalf("real upstream requests = %d, want >= %d before releasing rotation", requests.Load(), sends)
		}
		time.Sleep(2 * time.Millisecond)
	}
	select {
	case <-enteredCh:
	case <-time.After(5 * time.Second):
		close(blockCh)
		wg.Wait()
		t.Fatal("rotation never started")
	}
	close(blockCh)
	wg.Wait()

	for i := range sends {
		if errs[i] != nil {
			t.Fatalf("send %d: %v", i, errs[i])
		}
		if statuses[i] != http.StatusOK {
			t.Fatalf("send %d status = %d, want 200", i, statuses[i])
		}
	}
	if got := rotator.RotationCount(); got != 1 {
		t.Fatalf("rotations = %d, want 1 for %d concurrent sends", got, sends)
	}
	if !rotator.IsSpent("bucket-0") {
		t.Fatal("bucket-0 left on by the leader's send, want it marked spent")
	}
	if rotator.IsSpent("bucket-1") {
		t.Fatal("bucket-1 served every retry but a follower/stale send marked it spent")
	}
	if got := requests.Load(); got != 2*sends {
		t.Fatalf("real requests = %d, want %d (one 429 + one retry per send)", got, 2*sends)
	}
	if got := probes.Load(); got != 2 {
		t.Fatalf("probes = %d, want 2 (one shared old-bucket probe + one post-rotate probe)", got)
	}
	bodiesMu.Lock()
	defer bodiesMu.Unlock()

	if len(probeBodies) != 2 {
		t.Fatalf("probe bodies = %d, want 2", len(probeBodies))
	}
	for _, body := range probeBodies {
		if !bytes.Equal([]byte(body), opencode.ProbeBody()) {
			t.Fatalf("probe body does not match the approved fixture verbatim")
		}
	}
	if len(requestBodies) != 2*sends {
		t.Fatalf("captured real bodies = %d, want %d", len(requestBodies), 2*sends)
	}
	for _, body := range requestBodies {
		if !strings.Contains(body, "\"hi\"") {
			t.Fatalf("upstream body %q does not carry the caller's real request", body)
		}
		if strings.Contains(body, "\"max_tokens\":16") {
			t.Fatalf("upstream body %q carries the deleted probe shrink signature", body)
		}
	}
}

func TestEgressGateLeaderFollowerAndCancelledLeader(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	proxy.SetWarp(&fakeWarpRotator{rotate: true, transientErr: errors.New("warp: transient rotation failure")})

	ctx := context.Background()
	snap := proxy.egressGate.snapshotEpoch()

	outcome, _, leader := proxy.egressGate.enter(ctx, snap)
	if !leader {
		t.Fatalf("first enter on the current epoch: leader = false, want true")
	}
	proxy.egressGate.finishLeader(huntFresh, 1)

	outcome, _, leader = proxy.egressGate.enter(ctx, snap)
	if leader {
		t.Fatalf("enter on a stale epoch: leader = true, want false (the finished round is reused)")
	}
	if outcome != huntFresh {
		t.Fatalf("stale enter outcome = %v, want huntFresh", outcome)
	}

	// A leader whose context is already done still releases the gate, and
	// its cancelled outcome maps to fresh for sends still on the old epoch.
	snap = proxy.egressGate.snapshotEpoch()

	outcome, _, leader = proxy.egressGate.enter(ctx, snap)
	if !leader {
		t.Fatalf("enter after a finished round: leader = false, want true")
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	outcome, rotations := proxy.leadEgressHunt(cancelledCtx)
	if outcome != huntCancelled {
		t.Fatalf("cancelled lead outcome = %v, want huntCancelled", outcome)
	}
	if rotations != 0 {
		t.Fatalf("cancelled lead rotations = %d, want 0", rotations)
	}
	if got := proxy.egressGate.snapshotEpoch(); got <= snap {
		t.Fatalf("epoch after cancelled lead = %d, want > %d (gate released)", got, snap)
	}

	outcome, _, leader = proxy.egressGate.enter(ctx, snap)
	if leader {
		t.Fatalf("enter on the cancelled leader's epoch: leader = true, want false")
	}
	if outcome != huntFresh {
		t.Fatalf("outcome after cancelled round = %v, want huntFresh (cancelled maps to fresh)", outcome)
	}
}

func TestOpencodeGateRotateFailsTwiceThenSucceeds(t *testing.T) {
	var requests, probes atomic.Int64
	rotator := &fakeWarpRotator{rotate: true, failTimes: 2, transientErr: errors.New("warp: transient rotation failure")}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Equal(body, opencode.ProbeBody()) {
			probes.Add(1)
			if rotator.Bucket() == "" {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, opencodeLimitBody())

				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")

			return
		}
		requests.Add(1)
		if rotator.Bucket() == "" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())

			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	proxy.SetWarp(rotator)
	proxy.egressRetryDelay = 5 * time.Millisecond

	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if err != nil {
		t.Fatalf("ForwardRaw: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the leader's third rotation attempt", resp.StatusCode)
	}
	if got := rotator.RotationCount(); got != 3 {
		t.Fatalf("rotation attempts = %d, want 3 (two transient failures, then success)", got)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("real requests = %d, want 2 (429, rotated retry)", got)
	}
	if got := probes.Load(); got != 2 {
		t.Fatalf("probes = %d, want 2 (quota probe, healthy post-rotate probe)", got)
	}
}

func TestOpencodeNonFreeLimit429SkipsGate(t *testing.T) {
	var attempts atomic.Int64

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"RateLimitError","message":"slow down"}}`)
	}))
	defer upstream.Close()

	proxy := NewProxy(opencodeAnonRegistry(upstream, "anonymous"), upstream.Client(),
		log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	rotator := &fakeWarpRotator{rotate: true}
	proxy.SetWarp(rotator)

	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("ForwardRaw succeeded on a persistent non-free-limit 429")
	}
	if got := rotator.RotationCount(); got != 0 {
		t.Fatalf("rotations = %d, want 0 (only FreeUsageLimitError enters the gate)", got)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("upstream attempts = %d, want 1", got)
	}
}

func TestOpencodeBoltFallsBackToPoolWhenFreshPoolExhausted(t *testing.T) {
	var anonHits, probeHits atomic.Int64

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/device/token") {
			opencodeTokenExchange(w, r)

			return
		}
		body, _ := io.ReadAll(r.Body)
		isProbe := bytes.Equal(body, opencode.ProbeBody())
		if r.Header.Get("Authorization") == "Bearer "+opencodeAnonKey {
			if isProbe {
				probeHits.Add(1)
			} else {
				anonHits.Add(1)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())

			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer oc_access_token" {
			t.Errorf("login attempt Authorization = %q, want Bearer oc_access_token", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy := newOpencodeAnonProxy(t, upstream, opencodeAnonRegistry(upstream, "bolt", "oc_refresh_token"))
	// Two fresh buckets are offered and both still answer the free-limit
	// 429 to the post-rotate probe; the third Rotate reports the pool
	// exhausted, which is the only point where bolt falls through to the
	// login pool.
	rotator := &fakeWarpRotator{rotate: true, maxRotations: 2}
	proxy.SetWarp(rotator)

	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		anonChatBody())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 via the login pool", resp.StatusCode)
	}
	if got := rotator.RotationCount(); got != 3 {
		t.Fatalf("rotations = %d, want 3 (two fresh buckets, then the exhausted call)", got)
	}
	if got := anonHits.Load(); got != 1 {
		t.Fatalf("anonymous real hits = %d, want 1 (no real retry before the pool fallback)", got)
	}
	if got := probeHits.Load(); got != 3 {
		t.Fatalf("anonymous probe hits = %d, want 3 (old bucket + two fresh quota probes)", got)
	}
}

func TestOpencodeGateRecyclesAllOrigins(t *testing.T) {
	rotator := &fakeWarpRotator{rotate: true}

	upOne := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		isProbe := bytes.Equal(body, opencode.ProbeBody())
		if rotator.Bucket() == "" {
			if isProbe {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, opencodeLimitBody())

				return
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, opencodeLimitBody())

			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upOne.Close()

	upTwo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upTwo.Close()

	registry := provider.NewRegistry([]config.ProviderConfig{
		{Name: "oc-one", BaseURL: upOne.URL, Style: "opencode", OpencodeAuth: "anonymous"},
		{Name: "oc-two", BaseURL: upTwo.URL, Style: "opencode", OpencodeAuth: "anonymous"},
	}, []model.Rule{
		{ModelID: "m1", Routes: []model.Spec{{Provider: "oc-one", Model: "up-model"}}},
		{ModelID: "m2", Routes: []model.Spec{{Provider: "oc-two", Model: "up-model"}}},
	}, time.Minute)

	proxy := NewProxy(registry, upOne.Client(), log.New(io.Discard, "", 0), false, false, false, false, nil, "")
	proxy.SetWarp(rotator)
	recycler := &fakeRelayRecycler{}
	proxy.SetRelayRecycler(recycler)

	resp, _, _, err := proxy.ForwardRaw("/v1/chat/completions",
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("")),
		map[string]any{
			"model":    "m1",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
	if err != nil {
		t.Fatalf("ForwardRaw: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the rotated retry", resp.StatusCode)
	}

	recorded := recycler.Origins()
	for _, want := range []string{upOne.URL, upTwo.URL} {
		found := false
		for _, got := range recorded {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("recycled origins = %v, want both %q and %q", recorded, upOne.URL, upTwo.URL)
		}
	}
}

func TestClientOpenCodeIdentityPreservesGenuineClient(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(""))
	req.Header.Set("User-Agent", "opencode/dev/0.0.0-dev-1441/desktop")
	req.Header.Set("X-Opencode-Client", "desktop")
	req.Header.Set("X-Opencode-Project", "9cb33c08a1f53d81899c5c7333ad5e7d60d8b919")
	req.Header.Set("X-Opencode-Session-Id", "ses_d820edd22ffdv1ii2r1NQymyfz")

	sessionID, identity := clientOpenCodeIdentity(req)
	if sessionID != "ses_d820edd22ffdv1ii2r1NQymyfz" {
		t.Fatalf("sessionID = %q, want the client's stable session forwarded", sessionID)
	}
	if identity.Project != "9cb33c08a1f53d81899c5c7333ad5e7d60d8b919" || identity.Client != "desktop" || !strings.Contains(identity.UserAgent, "desktop") {
		t.Fatalf("identity = %+v, want genuine client identity preserved", identity)
	}

	headers := http.Header{}
	opencode.SetHeadersIdentity(headers, sessionID, "", identity)
	if headers.Get("X-Opencode-Project") != identity.Project || headers.Get("User-Agent") != identity.UserAgent || headers.Get("X-Opencode-Session") != sessionID {
		t.Fatalf("forwarded headers = %v, want client identity preserved", headers)
	}

	// A non-ses_ session value is not a gateway-valid session shape and must
	// not be forwarded as one.
	req.Header.Set("X-Opencode-Session-Id", "not-a-session")
	if got, _ := clientOpenCodeIdentity(req); got != "" {
		t.Fatalf("sessionID for non-ses_ value = %q, want empty (generate one)", got)
	}
}

func TestClientOpenCodeIdentityIdentityLessDefaults(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(""))
	sessionID, identity := clientOpenCodeIdentity(req)
	if sessionID != "" || identity.SessionAffinity != "" || identity.Project != "" {
		t.Fatalf("identity-less extraction = %q %+v, want empty session/affinity/project (fallbacks happen downstream)", sessionID, identity)
	}
	// A non-opencode UA from an identity-less caller must not be forwarded;
	// the gateway soft-rejects it with a 429 loop (replayed live).
	req.Header.Set("User-Agent", "Go-http-client/1.1")
	if _, identity = clientOpenCodeIdentity(req); identity.UserAgent != "" {
		t.Fatalf("identity-less client UA forwarded: %q, want empty for OpenCode UA fallback", identity.UserAgent)
	}
	// Genuine client identity is still parsed verbatim.
	req.Header.Set("X-Opencode-Session-Id", "ses_d820edd22ffdv1ii2r1NQymyfz")
	req.Header.Set("X-Opencode-Project", "9cb33c08a1f53d81899c5c7333ad5e7d60d8b919")
	sessionID, identity = clientOpenCodeIdentity(req)
	if sessionID != "ses_d820edd22ffdv1ii2r1NQymyfz" || identity.Project != "9cb33c08a1f53d81899c5c7333ad5e7d60d8b919" {
		t.Fatalf("genuine identity not preserved: %q %+v", sessionID, identity)
	}
	// With the stable pair configured, identity-less requests reuse it
	// instead of minting a fresh session per send.
	t.Setenv("OPENCODE_SYNTHETIC_AFFINITY", "ses_d81add3a9ffe6Fo2EQbe30VU6X")
	t.Setenv("OPENCODE_SYNTHETIC_PROJECT", "3244c7fd0e21f6c30b147c75d4aec0cccc36ec68")
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(""))
	sessionID, identity = clientOpenCodeIdentity(req)
	if sessionID != "ses_d81add3a9ffe6Fo2EQbe30VU6X" || identity.SessionAffinity != sessionID || identity.Project != "3244c7fd0e21f6c30b147c75d4aec0cccc36ec68" {
		t.Fatalf("configured stable pair not applied: %q %+v", sessionID, identity)
	}
}
