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

	if m.Rotate(context.Background()) {
		t.Fatal("Rotate reported success while the bucket never changed")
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

	if !m.Rotate(context.Background()) {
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
	m.Rotate(ctx) // outcome depends on the canceled probe; the reconnect must still run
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

	if m.Rotate(context.Background()) {
		t.Fatal("Rotate ran past the configured cap")
	}
	if status := m.Status(); status.RotationsLeft != 0 {
		t.Fatalf("rotations_left = %d, want 0", status.RotationsLeft)
	}
}

func TestRotateDisabledByFlag(t *testing.T) {
	m := newTestManager("http://127.0.0.1:1")
	m.cfg.RotateOnLimit = false

	if m.Rotate(context.Background()) {
		t.Fatal("Rotate ran while rotate_on_limit is off")
	}
}

func TestRotateReportsDisconnectFailure(t *testing.T) {
	m := newTestManager("http://127.0.0.1:1")
	m.run = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("daemon unreachable")
	}

	if m.Rotate(context.Background()) {
		t.Fatal("Rotate succeeded after warp-cli failed")
	}
	if status := m.Status(); status.LastError == "" {
		t.Fatal("LastError is empty after a failed rotation")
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

	if !m.Rotate(context.Background()) {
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
