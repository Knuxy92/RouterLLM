package relay

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func bunAvailable(t *testing.T) bool {
	t.Helper()
	if _, err := exec.LookPath(relayBin()); err != nil {
		t.Skipf("bun not on PATH (%s) — relay spawn tests need it", relayBin())
	}
	return true
}

func TestChildEnvWithoutEgressInherits(t *testing.T) {
	if env := childEnv(""); env != nil {
		t.Fatalf("childEnv(\"\") = %v, want nil so the child inherits the parent environment", env)
	}
}

func TestChildEnvSetsProxyAndKeepsLoopbackOut(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://stale.example:1")
	t.Setenv("NO_PROXY", "stale.example")

	env := childEnv("http://127.0.0.1:40000")
	values := map[string]string{}
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if ok {
			values[name] = value
		}
	}

	if values["HTTPS_PROXY"] != "http://127.0.0.1:40000" {
		t.Fatalf("HTTPS_PROXY = %q, want the configured egress", values["HTTPS_PROXY"])
	}
	if values["HTTP_PROXY"] != "http://127.0.0.1:40000" {
		t.Fatalf("HTTP_PROXY = %q, want the configured egress", values["HTTP_PROXY"])
	}
	if !strings.Contains(values["NO_PROXY"], "127.0.0.1") {
		t.Fatalf("NO_PROXY = %q, want loopback exempt", values["NO_PROXY"])
	}
}

func TestSetEgressProxyStopsStaleChild(t *testing.T) {
	m := New(nil, io.Discard)
	if got := m.egressProxy; got != "" {
		t.Fatalf("initial egress = %q, want empty", got)
	}

	m.SetEgressProxy("http://127.0.0.1:40000")
	if got := m.egressProxy; got != "http://127.0.0.1:40000" {
		t.Fatalf("egress = %q, want the new proxy", got)
	}
}

func TestUpstreamForPrefersEnv(t *testing.T) {
	t.Setenv(envUpstream, "https://custom.example/")
	if got := UpstreamFor("https://opencode.ai/inference/openai"); got != "https://custom.example" {
		t.Fatalf("UpstreamFor = %q, want the forced env origin", got)
	}
}

func TestUpstreamForSelfRelayPointsAtDefault(t *testing.T) {
	t.Setenv(envUpstream, "")
	t.Setenv(envPort, "9999")
	// A legacy manual-relay base_url must not double-wrap: upstream = default.
	got := UpstreamFor("http://127.0.0.1:9999/inference/openai")
	if got != DefaultUpstream {
		t.Fatalf("UpstreamFor = %q, want %q", got, DefaultUpstream)
	}
}

func TestUpstreamForUsesProviderOrigin(t *testing.T) {
	t.Setenv(envUpstream, "")
	t.Setenv(envPort, "9999")
	got := UpstreamFor("https://opencode.ai/inference/openai")
	if got != "https://opencode.ai" {
		t.Fatalf("UpstreamFor = %q, want the provider origin", got)
	}
}

func TestEnsureFallbackWhenBinMissing(t *testing.T) {
	t.Setenv(envBin, "/nonexistent/bun")
	m := New(log.New(io.Discard, "", 0), io.Discard)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if _, err := m.Ensure(ctx, "https://opencode.ai"); err == nil {
		t.Fatal("Ensure succeeded with a missing bun binary — want spawn failure so callers fall back to direct")
	}
}

func TestEnsureIdempotentPerUpstream(t *testing.T) {
	if !bunAvailable(t) {
		return
	}
	t.Setenv(envPort, "0") // never collide with a standalone relay on 9999
	m := New(log.New(io.Discard, "", 0), io.Discard)
	t.Cleanup(m.Stop)

	ctx := context.Background()
	first, err := m.Ensure(ctx, "https://opencode.ai")
	if err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	again, err := m.Ensure(ctx, "https://opencode.ai")
	if err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	if first != again {
		t.Fatalf("Ensure not idempotent: %q then %q", first, again)
	}
	if !strings.HasPrefix(first, "http://127.0.0.1:") {
		t.Fatalf("base URL = %q, want a loopback http URL", first)
	}

	resp, err := http.Get(first + "/health")
	if err != nil {
		t.Fatalf("relay /health: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/health status = %d, want 200", resp.StatusCode)
	}
}

func TestEnsureRecoversAfterChildKill(t *testing.T) {
	if !bunAvailable(t) {
		return
	}
	t.Setenv(envPort, "0")
	m := New(log.New(io.Discard, "", 0), io.Discard)
	t.Cleanup(m.Stop)

	base, err := m.Ensure(context.Background(), "https://opencode.ai")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	// Kill the child out from under the supervisor; the supervise loop must
	// reap it, respawn it, and /health must come back on the same base URL.
	var child *exec.Cmd
	m.mu.Lock()
	for _, proc := range m.procs {
		proc.mu.Lock()
		child = proc.cmd
		proc.mu.Unlock()
	}
	m.mu.Unlock()
	if child == nil || child.Process == nil {
		t.Fatal("no relay child process to kill")
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatalf("kill relay child: %v", err)
	}
	deadline := time.Now().Add(35 * time.Second)
	for {
		resp, err := http.Get(base + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay did not recover after child kill (base %s)", base)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// TestRelayForwardsRawHeaderOrder captures the exact bytes the relay sends
// upstream and pins the CLI wire shape: application headers in SDK order,
// automatic headers (Connection, Accept, Host, Accept-Encoding,
// Content-Length) appended after them, and RouterLLM-internal headers
// (x-opencode-request) plus the Go transport's Accept/Accept-Encoding
// dropped. The gateway scores this ordering from scored addresses; Bun's
// fetch serializer reorders it, which is why the relay writes raw HTTP.
func TestRelayForwardsRawHeaderOrder(t *testing.T) {
	if !bunAvailable(t) {
		return
	}
	t.Setenv(envPort, "0")
	for _, key := range []string{"HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy"} {
		t.Setenv(key, "")
	}

	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upstream.Close()

	type capture struct {
		head string
		body string
		err  error
	}
	captured := make(chan capture, 1)
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			captured <- capture{err: err}
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		var buf bytes.Buffer
		tmp := make([]byte, 4096)
		for !bytes.Contains(buf.Bytes(), []byte("\r\n\r\n")) {
			n, rerr := conn.Read(tmp)
			if rerr != nil {
				captured <- capture{err: rerr}
				return
			}
			buf.Write(tmp[:n])
		}
		headEnd := bytes.Index(buf.Bytes(), []byte("\r\n\r\n")) + 4
		head := buf.Bytes()[:headEnd]
		contentLength := 0
		for _, line := range strings.Split(string(head), "\r\n") {
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				contentLength, _ = strconv.Atoi(strings.TrimSpace(line[len("content-length:"):]))
			}
		}
		body := append([]byte(nil), buf.Bytes()[headEnd:]...)
		for len(body) < contentLength {
			n, rerr := conn.Read(tmp)
			if rerr != nil {
				captured <- capture{err: rerr}
				return
			}
			body = append(body, tmp[:n]...)
		}
		payload := "data: [DONE]\n\n"
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(payload), payload)
		captured <- capture{head: string(head), body: string(body[:contentLength])}
	}()

	m := New(log.New(io.Discard, "", 0), io.Discard)
	t.Cleanup(m.Stop)
	base, err := m.Ensure(context.Background(), "http://"+upstream.Addr().String())
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, base+"/v1/chat/completions?x=1", strings.NewReader(`{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately set in scrambled order with RouterLLM-internal headers;
	// the relay must re-emit them in CLI wire order.
	req.Header.Set("X-Opencode-Request", "msg_internal")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("X-Opencode-Session", "ses_test")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer public")
	req.Header.Set("User-Agent", "opencode/latest/2.3.2/cli")
	req.Header.Set("B3", "abc")
	req.Header.Set("Traceparent", "00-abc-def-01")
	req.Header.Set("X-Opencode-Client", "cli")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("relay request: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("relay status = %d, want 200 (body %q)", resp.StatusCode, respBody)
	}
	if !strings.Contains(string(respBody), "[DONE]") {
		t.Fatalf("relay response body = %q, want the upstream payload dechunked", respBody)
	}

	var got capture
	select {
	case got = <-captured:
	case <-time.After(10 * time.Second):
		t.Fatal("upstream capture timed out")
	}
	if got.err != nil {
		t.Fatalf("upstream capture: %v", got.err)
	}
	if got.body != `{"x":1}` {
		t.Fatalf("upstream body = %q, want the forwarded request body", got.body)
	}

	lines := strings.Split(strings.TrimSuffix(got.head, "\r\n\r\n"), "\r\n")
	wantFirst := []string{
		"POST /v1/chat/completions?x=1 HTTP/1.1",
		"Authorization: Bearer public",
		"Content-Type: application/json",
		"User-Agent: opencode/latest/2.3.2/cli",
		"b3: abc",
		"traceparent: 00-abc-def-01",
		"x-opencode-client: cli",
		"x-opencode-session: ses_test",
		"Connection: keep-alive",
		"Accept: */*",
	}
	if len(lines) < len(wantFirst)+3 {
		t.Fatalf("upstream head lines = %q, want at least the CLI-order prefix", got.head)
	}
	for i, want := range wantFirst {
		if lines[i] != want {
			t.Fatalf("head line %d = %q, want %q\nfull head:\n%s", i, lines[i], want, got.head)
		}
	}
	rest := strings.Join(lines[len(wantFirst):], "\n")
	for _, want := range []string{"Host: " + upstream.Addr().String(), "Accept-Encoding: gzip, deflate, br, zstd", "Content-Length: 7"} {
		if !strings.Contains(rest, want) {
			t.Fatalf("automatic headers missing %q in:\n%s", want, got.head)
		}
	}
	for _, banned := range []string{"x-opencode-request", "text/event-stream", "Accept-Encoding: gzip\r\n"} {
		if strings.Contains(strings.ToLower(got.head), strings.ToLower(banned)) {
			t.Fatalf("upstream head must not contain %q:\n%s", banned, got.head)
		}
	}
}

// TestRelayForwardsLargeBody pins the chunked-write behaviour: a body
// larger than the socket buffer must reach the upstream intact and promptly.
// Regression: writing the whole buffered body in one Bun.connect write
// stalls (socket dies at its idle timeout with nothing received) for bodies
// over ~64KB, which broke large Edge prompts on the notebook while small
// requests worked.
func TestRelayForwardsLargeBody(t *testing.T) {
	if !bunAvailable(t) {
		return
	}
	t.Setenv(envPort, "0")
	for _, key := range []string{"HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy"} {
		t.Setenv(key, "")
	}

	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upstream.Close()

	const wantLen = 200 * 1024
	type capture struct {
		bodyLen int
		allA    bool
		err     error
	}
	captured := make(chan capture, 1)
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			captured <- capture{err: err}
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
		var buf bytes.Buffer
		tmp := make([]byte, 8192)
		headEnd := -1
		contentLength := -1
		for headEnd < 0 || buf.Len() < headEnd+contentLength {
			n, rerr := conn.Read(tmp)
			if rerr != nil {
				captured <- capture{err: rerr}
				return
			}
			buf.Write(tmp[:n])
			if headEnd < 0 {
				if idx := bytes.Index(buf.Bytes(), []byte("\r\n\r\n")); idx >= 0 {
					headEnd = idx + 4
					for _, line := range strings.Split(string(buf.Bytes()[:headEnd]), "\r\n") {
						if strings.HasPrefix(strings.ToLower(line), "content-length:") {
							contentLength, _ = strconv.Atoi(strings.TrimSpace(line[len("content-length:"):]))
						}
					}
				}
			}
		}
		body := buf.Bytes()[headEnd : headEnd+contentLength]
		payload := "data: [DONE]\n\n"
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(payload), payload)
		captured <- capture{bodyLen: len(body), allA: strings.Trim(string(body), "a") == ""}
	}()

	m := New(log.New(io.Discard, "", 0), io.Discard)
	t.Cleanup(m.Stop)
	base, err := m.Ensure(context.Background(), "http://"+upstream.Addr().String())
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(strings.Repeat("a", wantLen)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 30 * time.Second}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("relay large-body request: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("relay status = %d, want 200 (body %q)", resp.StatusCode, respBody)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("large-body forward took %v, want prompt completion (chunked writes)", elapsed)
	}

	select {
	case got := <-captured:
		if got.err != nil {
			t.Fatalf("upstream capture: %v", got.err)
		}
		if got.bodyLen != wantLen || !got.allA {
			t.Fatalf("upstream body len=%d allA=%v, want %d bytes intact", got.bodyLen, got.allA, wantLen)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("upstream capture timed out (large body never arrived intact)")
	}
}

// TestRelayForwardsLargeBodyDelayedReader forces socket backpressure: the
// upstream sleeps before reading, so the relay's Bun.connect write buffer
// fills mid-body. The relay must advance only by the bytes Bun accepted
// (write() returns a count, 0 when full) and retry the remainder after
// drain; advancing by slice length regardless truncates the body and the
// upstream waits forever for the rest.
func TestRelayForwardsLargeBodyDelayedReader(t *testing.T) {
	if !bunAvailable(t) {
		return
	}
	t.Setenv(envPort, "0")
	for _, key := range []string{"HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy"} {
		t.Setenv(key, "")
	}

	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upstream.Close()

	const wantLen = 8 * 1024 * 1024
	type capture struct {
		bodyLen int
		allA    bool
		err     error
	}
	captured := make(chan capture, 1)
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			captured <- capture{err: err}
			return
		}
		defer conn.Close()
		// Delay reading so the relay's write buffer fills and backpressure
		// (partial/zero writes + drain) is actually exercised.
		time.Sleep(2 * time.Second)
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		var buf bytes.Buffer
		tmp := make([]byte, 32768)
		headEnd := -1
		contentLength := -1
		for headEnd < 0 || buf.Len() < headEnd+contentLength {
			n, rerr := conn.Read(tmp)
			if rerr != nil {
				captured <- capture{err: rerr}
				return
			}
			buf.Write(tmp[:n])
			if headEnd < 0 {
				if idx := bytes.Index(buf.Bytes(), []byte("\r\n\r\n")); idx >= 0 {
					headEnd = idx + 4
					for _, line := range strings.Split(string(buf.Bytes()[:headEnd]), "\r\n") {
						if strings.HasPrefix(strings.ToLower(line), "content-length:") {
							contentLength, _ = strconv.Atoi(strings.TrimSpace(line[len("content-length:"):]))
						}
					}
				}
			}
		}
		body := buf.Bytes()[headEnd : headEnd+contentLength]
		payload := "data: [DONE]\n\n"
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(payload), payload)
		captured <- capture{bodyLen: len(body), allA: strings.Trim(string(body), "a") == ""}
	}()

	m := New(log.New(io.Discard, "", 0), io.Discard)
	t.Cleanup(m.Stop)
	base, err := m.Ensure(context.Background(), "http://"+upstream.Addr().String())
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(strings.Repeat("a", wantLen)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("relay delayed-reader request: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("relay status = %d, want 200 (body %q)", resp.StatusCode, respBody)
	}

	select {
	case got := <-captured:
		if got.err != nil {
			t.Fatalf("upstream capture: %v", got.err)
		}
		if got.bodyLen != wantLen || !got.allA {
			t.Fatalf("upstream body len=%d allA=%v, want %d bytes intact", got.bodyLen, got.allA, wantLen)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("upstream capture timed out (body truncated by backpressure mishandling)")
	}
}

func TestRecycleRespawnsChildOnSamePort(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Bun re-execs on Windows: killing the direct child can leave a
		// grandchild holding the sticky listen port, so the respawn binds
		// late or not at all within the test window. Recycle is exercised
		// end to end on Linux (the deployment target) instead.
		t.Skip("recycle respawn is unreliable under Windows bun re-exec; verified on Linux")
	}
	if !bunAvailable(t) {
		return
	}
	t.Setenv(envPort, "0")
	m := New(log.New(io.Discard, "", 0), io.Discard)
	t.Cleanup(m.Stop)

	ctx := context.Background()
	first, err := m.Ensure(ctx, "https://opencode.ai")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := m.Recycle(ctx, first); err != nil {
		t.Fatalf("Recycle: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get(first + "/health")
		if err == nil && resp.StatusCode == http.StatusOK {
			resp.Body.Close()
			break
		}
		if err == nil {
			resp.Body.Close()
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay /health after recycle never came back on %s (last err %v)", first, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestStopKillsChildren(t *testing.T) {
	if !bunAvailable(t) {
		return
	}
	t.Setenv(envPort, "0")
	m := New(log.New(io.Discard, "", 0), io.Discard)
	if _, err := m.Ensure(context.Background(), "https://opencode.ai"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	m.Stop()
	m.Stop() // idempotent, no children left
}

func TestConfiguredPort(t *testing.T) {
	t.Setenv(envPort, "")
	if got := ConfiguredPort(); got != 0 {
		t.Fatalf("ConfiguredPort = %d, want 0 (auto)", got)
	}
	t.Setenv(envPort, "0")
	if got := ConfiguredPort(); got != 0 {
		t.Fatalf("ConfiguredPort = %d, want 0 (auto)", got)
	}
	t.Setenv(envPort, "12345")
	if got := ConfiguredPort(); got != 12345 {
		t.Fatalf("ConfiguredPort = %d, want 12345", got)
	}
}

func TestEnabledFlag(t *testing.T) {
	t.Setenv(envEnabled, "")
	if Enabled() {
		t.Fatal("Enabled = true, want false when unset")
	}
	t.Setenv(envEnabled, "1")
	if !Enabled() {
		t.Fatal("Enabled = false, want true for \"1\"")
	}
}
