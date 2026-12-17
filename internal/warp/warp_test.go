package warp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestBucketIPv4IsWholeAddress(t *testing.T) {
	if got := Bucket("202.29.231.188"); got != "202.29.231.188" {
		t.Fatalf("Bucket = %q, want the whole IPv4 address", got)
	}
}

func TestBucketIPv6IsFirstFourHextets(t *testing.T) {
	cases := map[string]string{
		"2a09:bac5:5754:2723::3e6:74": "2a09:bac5:5754:2723::",
		"2a09:bac5:5757:101e::19b:36": "2a09:bac5:5757:101e::",
	}
	for ip, want := range cases {
		if got := Bucket(ip); got != want {
			t.Errorf("Bucket(%q) = %q, want %q", ip, got, want)
		}
	}
}

func TestBucketMappedIPv4Collapses(t *testing.T) {
	if got := Bucket("::ffff:203.0.113.9"); got != "203.0.113.9" {
		t.Fatalf("Bucket = %q, want the mapped address as IPv4", got)
	}
}

func TestBucketUnparseablePassesThrough(t *testing.T) {
	if got := Bucket("not-an-ip"); got != "not-an-ip" {
		t.Fatalf("Bucket = %q, want the input unchanged", got)
	}
}

// traceServer answers the verify URL with the given ip= / warp= lines, so a
// probe can be driven without a real WARP tunnel.
func traceServer(t *testing.T, ip, warpState string) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "fl=abc\nip="+ip+"\nts=1\nwarp="+warpState+"\n")
	}))
}

func TestProbeRejectsWarpOff(t *testing.T) {
	srv := traceServer(t, "203.0.113.9", "off")
	defer srv.Close()

	m := newTestManager(srv.URL)
	if _, err := m.probe(context.Background()); err == nil {
		t.Fatal("probe accepted warp=off — a direct egress must not count as a rotated bucket")
	}
}

func TestProbeReturnsBucket(t *testing.T) {
	srv := traceServer(t, "2a09:bac5:5754:2723::3e6:74", "on")
	defer srv.Close()

	m := newTestManager(srv.URL)
	bucket, err := m.probe(context.Background())
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if bucket != "2a09:bac5:5754:2723::" {
		t.Fatalf("bucket = %q, want the /64 key", bucket)
	}
}

func TestRotateReturnsFalseWhenSameBucketRepeats(t *testing.T) {
	srv := traceServer(t, "2a09:bac5:5754:2723::3e6:74", "on")
	defer srv.Close()

	var calls []string
	m := newTestManager(srv.URL)
	m.cfg.VerifyAttempts = 2
	m.bucket = "2a09:bac5:5754:2723::"
	m.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))

		return nil, nil
	}

	ok, err := m.Rotate(context.Background())
	if ok {
		t.Fatal("Rotate reported success while the bucket never changed")
	}
	if err == nil {
		t.Fatal("Rotate returned a nil error after the bucket repeated")
	}
	if !errors.Is(err, ErrNoFreshBucket) {
		t.Fatalf("a repeated bucket across every attempt = %v, want ErrNoFreshBucket", err)
	}
	if errors.Is(err, ErrDisabled) || errors.Is(err, ErrCapped) {
		t.Fatalf("a repeated bucket is transient, got permanent %v", err)
	}
	if got := countCalls(calls, "disconnect"); got != 2 {
		t.Fatalf("disconnect calls = %d, want 2 (one per verify attempt)", got)
	}
}

func TestRotateSucceedsOnNewBucket(t *testing.T) {
	srv := traceServer(t, "2a09:bac5:5757:101e::19b:36", "on")
	defer srv.Close()

	m := newTestManager(srv.URL)
	m.bucket = "2a09:bac5:5754:2723::"

	ok, err := m.Rotate(context.Background())
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if !ok {
		t.Fatal("Rotate returned false although the bucket changed")
	}
	if m.bucket != "2a09:bac5:5757:101e::" {
		t.Fatalf("bucket = %q, want the new /64", m.bucket)
	}

	status := m.Status()
	if status.RotationsUsed != 1 {
		t.Fatalf("rotations_used = %d, want 1", status.RotationsUsed)
	}
	if status.RotationsLeft != m.cfg.RotateMax-1 {
		t.Fatalf("rotations_left = %d, want %d", status.RotationsLeft, m.cfg.RotateMax-1)
	}
}

func TestRotateConnectsEvenWhenContextCancelled(t *testing.T) {
	srv := traceServer(t, "2a09:bac5:5757:101e::19b:36", "on")
	defer srv.Close()

	var calls []string
	m := newTestManager(srv.URL)
	m.bucket = "2a09:bac5:5754:2723::"
	m.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))

		return nil, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ok, err := m.Rotate(ctx)
	if !ok || err != nil {
		t.Fatalf("Rotate on a cancelled context = (%v, %v), want (true, nil): the detached attempt must complete the reconnect and verify the fresh bucket", ok, err)
	}
	if got := countCalls(calls, "connect"); got == 0 {
		t.Fatal("connect never ran after disconnect — a cancelled client would strand the tunnel disconnected")
	}
}

func TestRotateHonoursCap(t *testing.T) {
	srv := traceServer(t, "2a09:bac5:5757:101e::19b:36", "on")
	defer srv.Close()

	m := newTestManager(srv.URL)
	m.cfg.RotateMax = 1
	m.bucket = "2a09:bac5:5754:2723::"
	m.rotated = []time.Time{time.Now()}

	ok, err := m.Rotate(context.Background())
	if ok {
		t.Fatal("Rotate ran past the configured cap")
	}
	if !errors.Is(err, ErrCapped) {
		t.Fatalf("Rotate error = %v, want ErrCapped", err)
	}
	if status := m.Status(); status.RotationsLeft != 0 {
		t.Fatalf("rotations_left = %d, want 0", status.RotationsLeft)
	}
}

func TestRotateDisabledByFlag(t *testing.T) {
	m := newTestManager("http://127.0.0.1:1")
	m.cfg.RotateOnLimit = false

	ok, err := m.Rotate(context.Background())
	if ok {
		t.Fatal("Rotate ran while rotate_on_limit is off")
	}
	if !errors.Is(err, ErrDisabled) {
		t.Fatalf("Rotate error = %v, want ErrDisabled", err)
	}
}

func TestRotateReportsDisconnectFailure(t *testing.T) {
	m := newTestManager("http://127.0.0.1:1")
	m.run = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("daemon unreachable")
	}

	ok, err := m.Rotate(context.Background())
	if ok {
		t.Fatal("Rotate succeeded after warp-cli failed")
	}
	if err == nil {
		t.Fatal("Rotate returned a nil error after warp-cli failed")
	}
	if errors.Is(err, ErrDisabled) || errors.Is(err, ErrCapped) {
		t.Fatalf("a warp-cli failure is transient, got permanent %v", err)
	}
	if status := m.Status(); status.LastError == "" {
		t.Fatal("LastError is empty after a failed rotation")
	}
}

func TestRotateHungWarpCLITimesOut(t *testing.T) {
	m := newTestManager("http://127.0.0.1:1")
	m.commandTimeout = 50 * time.Millisecond
	// The attempt budget stays far above the command budget so only the
	// per-command layer can produce the deadline observed below.
	m.attemptTimeout = 10 * time.Second
	m.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	start := time.Now()
	ok, err := m.Rotate(context.Background())
	elapsed := time.Since(start)
	if ok {
		t.Fatal("Rotate succeeded although warp-cli hung until its deadline")
	}
	if err == nil {
		t.Fatal("Rotate returned a nil error after the command deadline")
	}
	if errors.Is(err, ErrDisabled) || errors.Is(err, ErrCapped) {
		t.Fatalf("a hung warp-cli must be a transient error, got permanent %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a hung warp-cli must surface the command deadline, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Rotate took %s; the shortened command timeout should bound it near 50ms", elapsed)
	}
	if status := m.Status(); status.LastError == "" {
		t.Fatal("LastError is empty after a timed-out rotation")
	}
}

func TestRotateDisabledReturnsErrDisabled(t *testing.T) {
	m := newTestManager("http://127.0.0.1:1")
	m.cfg.Enabled = false

	ok, err := m.Rotate(context.Background())
	if ok {
		t.Fatal("Rotate ran while the manager is disabled")
	}
	if !errors.Is(err, ErrDisabled) {
		t.Fatalf("Rotate error = %v, want ErrDisabled", err)
	}

	m.cfg.Enabled = true
	m.client = nil
	ok, err = m.Rotate(context.Background())
	if ok {
		t.Fatal("Rotate ran without a valid proxy client")
	}
	if !errors.Is(err, ErrDisabled) {
		t.Fatalf("Rotate error = %v, want ErrDisabled for a nil client", err)
	}
}

func TestEnsureFailsWithoutProxyPort(t *testing.T) {
	m := New(Config{Enabled: true, Proxy: "http://127.0.0.1", WarpBin: "warp-cli"}, nil)
	m.run = func(context.Context, string, ...string) ([]byte, error) { return nil, nil }

	if err := m.Ensure(context.Background()); err == nil {
		t.Fatal("Ensure accepted a proxy URL without a port")
	}
}

func TestEnsureFailsWhenWarpBinMissing(t *testing.T) {
	m := New(Config{Enabled: true, Proxy: "http://127.0.0.1:40000", WarpBin: "/nonexistent/warp-cli"}, nil)
	m.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		return nil, errors.New("exec: not found: " + name)
	}

	if err := m.Ensure(context.Background()); err == nil {
		t.Fatal("Ensure succeeded although warp-cli could not run")
	}
}

func TestEnsureRecordsInitialBucket(t *testing.T) {
	srv := traceServer(t, "2a09:bac5:5754:2723::3e6:74", "on")
	defer srv.Close()

	m := newTestManager(srv.URL)
	m.cfg.Enabled = true
	m.run = func(context.Context, string, ...string) ([]byte, error) { return nil, nil }

	if err := m.Ensure(context.Background()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if m.Status().Bucket != "2a09:bac5:5754:2723::" {
		t.Fatalf("bucket = %q, want the probed /64", m.Status().Bucket)
	}
}

func TestParseTraceReadsKeyValueLines(t *testing.T) {
	fields := parseTrace("fl=abc\nip=203.0.113.9\nwarp=on\n\n")
	if fields["ip"] != "203.0.113.9" || fields["warp"] != "on" {
		t.Fatalf("fields = %#v, want ip and warp parsed", fields)
	}
}

// newTestManager builds a manager whose probe hits the test server directly:
// the proxy URL is the server's own URL, so the transport adds no hop.
func newTestManager(verifyURL string) *Manager {
	m := New(Config{
		Enabled:        true,
		Proxy:          "http://127.0.0.1:40000",
		WarpBin:        "warp-cli",
		RotateOnLimit:  true,
		RotateMax:      5,
		RotateWindow:   30 * time.Minute,
		Settle:         0,
		VerifyAttempts: 3,
		VerifyURL:      verifyURL,
	}, nil)
	// The verify server is plain HTTP on loopback; the proxy would try to
	// CONNECT through a WARP daemon that is not running in tests.
	parsed, _ := url.Parse(verifyURL)
	m.client = &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(parsed)}}
	m.run = func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
	m.sleep = func(context.Context, time.Duration) bool { return true }

	return m
}

func countCalls(calls []string, verb string) int {
	n := 0
	for _, call := range calls {
		if strings.Contains(call, verb) {
			n++
		}
	}

	return n
}

func TestBucketIPv6ZeroHextetsStayInOneBucket(t *testing.T) {
	// Both addresses sit in the same /64; compressing the zero run must not
	// shift the hextets that identify it.
	a := Bucket("2a09:bac5:5754::1")
	b := Bucket("2a09:bac5:5754:0:1::1")
	if a != b {
		t.Fatalf("Bucket(%q) = %q, Bucket(%q) = %q — same /64 must share a key", "2a09:bac5:5754::1", a, "2a09:bac5:5754:0:1::1", b)
	}
	if a != "2a09:bac5:5754::" {
		t.Fatalf("bucket = %q, want the masked /64", a)
	}
}

func TestRotateSkipsSpentBucket(t *testing.T) {
	spentIP := "2a09:bac5:5757:101e::19b:36"
	freshIP := "2a09:bac5:5750:25af::3c1:b"
	probeCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probeCalls++
		ip := freshIP
		if probeCalls == 1 {
			ip = spentIP
		}
		io.WriteString(w, "fl=abc\nip="+ip+"\nts=1\nwarp=on\n")
	}))
	defer srv.Close()

	var calls []string
	m := newTestManager(srv.URL)
	m.bucket = "2a09:bac5:5754:2723::"
	m.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))

		return nil, nil
	}
	m.MarkSpent("2a09:bac5:5757:101e::")

	ok, err := m.Rotate(context.Background())
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if !ok {
		t.Fatal("Rotate failed although a fresh bucket followed the spent one")
	}
	if m.bucket != "2a09:bac5:5750:25af::" {
		t.Fatalf("bucket = %q, want the fresh /64 (spent bucket skipped)", m.bucket)
	}
	if got := countCalls(calls, "disconnect"); got != 2 {
		t.Fatalf("disconnect calls = %d, want 2 (spent bucket rejected, then fresh)", got)
	}
	if !m.IsSpent("2a09:bac5:5757:101e::") {
		t.Fatal("spent mark lost")
	}
}

func TestRotateNoFreshBucketWhenEveryBucketSpent(t *testing.T) {
	spentIP := "2a09:bac5:5757:101e::19b:36"
	srv := traceServer(t, spentIP, "on")
	defer srv.Close()

	var calls []string
	m := newTestManager(srv.URL)
	m.cfg.VerifyAttempts = 2
	m.bucket = "2a09:bac5:5754:2723::"
	m.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))

		return nil, nil
	}
	m.MarkSpent("2a09:bac5:5757:101e::")

	ok, err := m.Rotate(context.Background())
	if ok {
		t.Fatal("Rotate reported success on a spent bucket")
	}
	if !errors.Is(err, ErrNoFreshBucket) {
		t.Fatalf("Rotate error = %v, want ErrNoFreshBucket", err)
	}
	if m.bucket != "2a09:bac5:5754:2723::" {
		t.Fatalf("bucket = %q, want the previous bucket retained", m.bucket)
	}
	if got := countCalls(calls, "disconnect"); got != 2 {
		t.Fatalf("disconnect calls = %d, want 2 (one per verify attempt)", got)
	}
}

func TestRotateProbeErrorIsNotNoFreshBucket(t *testing.T) {
	previousIP := "2a09:bac5:5754:2723::3e6:74"
	probes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes++
		state := "on"
		if probes == 1 {
			state = "off"
		}
		io.WriteString(w, "fl=abc\nip="+previousIP+"\nts=1\nwarp="+state+"\n")
	}))
	defer srv.Close()

	m := newTestManager(srv.URL)
	m.cfg.VerifyAttempts = 2
	m.bucket = "2a09:bac5:5754:2723::"

	ok, err := m.Rotate(context.Background())
	if ok {
		t.Fatal("Rotate reported success although no attempt produced a fresh bucket")
	}
	if err == nil {
		t.Fatal("Rotate returned a nil error")
	}
	if errors.Is(err, ErrNoFreshBucket) {
		t.Fatalf("a probe failure mixed with a kept bucket must stay transient, got %v", err)
	}
	if errors.Is(err, ErrDisabled) || errors.Is(err, ErrCapped) {
		t.Fatalf("a probe failure is transient, got permanent %v", err)
	}
}

func TestSpentMarksExpireNextUTCDay(t *testing.T) {
	m := newTestManager("http://127.0.0.1:1")
	m.now = func() time.Time { return time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) }
	m.MarkSpent("2a09:bac5:5757:101e::")
	if !m.IsSpent("2a09:bac5:5757:101e::") {
		t.Fatal("bucket not spent on the day it was marked")
	}
	m.now = func() time.Time { return time.Date(2026, 12, 17, 0, 0, 1, 0, time.UTC) }
	if m.IsSpent("2a09:bac5:5757:101e::") {
		t.Fatal("spent mark survived the 00:00 UTC reset")
	}
}
