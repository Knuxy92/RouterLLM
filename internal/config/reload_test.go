package config

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"routerllm/internal/settings"
	"strings"
	"sync"
	"testing"
	"time"
)

const validConfig = `
port: 17999
providers:
  - name: alpha
    api_key: sk-alpha
    base_url: https://alpha.example
    style: openai
    auth_mode: bearer
routes:
  - model_id: model-a
    routes:
      - provider: alpha
        model: upstream-a
`

func writeConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func TestLoadFileAllowsDisabledProviderWithoutAPIKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routerllm.yaml")
	writeConfig(t, path, `
providers:
  - name: parked
    disabled: true
    base_url: https://parked.example
    style: openai
  - name: alpha
    api_key: sk-alpha
    base_url: https://alpha.example
    style: openai
routes:
  - model_id: model-a
    routes:
      - provider: alpha
        model: upstream-a
`)

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v, want nil (disabled provider needs no api_key)", err)
	}
	if len(cfg.Providers) != 2 {
		t.Fatalf("Providers len = %d, want 2", len(cfg.Providers))
	}
	if !cfg.Providers[0].Disabled {
		t.Fatal("parked provider should be marked Disabled")
	}
}

func TestLoadFileAllowsDisabledClineWithoutAccounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routerllm.yaml")
	writeConfig(t, path, `
providers:
  - name: cline
    disabled: true
    base_url: https://api.cline.bot/api
    style: cline
  - name: alpha
    api_key: sk-alpha
    base_url: https://alpha.example
    style: openai
routes:
  - model_id: model-a
    routes:
      - provider: alpha
        model: upstream-a
`)

	if _, err := LoadFile(path); err != nil {
		t.Fatalf("LoadFile() error = %v, want nil (disabled cline needs no accounts)", err)
	}
}

func TestLoadFileStillRejectsEnabledProviderWithoutAPIKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routerllm.yaml")
	writeConfig(t, path, `
providers:
  - name: alpha
    base_url: https://alpha.example
    style: openai
routes:
  - model_id: model-a
    routes:
      - provider: alpha
        model: upstream-a
`)

	_, err := LoadFile(path)
	if err == nil || !strings.Contains(err.Error(), "api_key is required") {
		t.Fatalf("LoadFile() error = %v, want api_key required error", err)
	}
}

func TestLoadFileAcceptsRouteReferencingDisabledProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routerllm.yaml")
	writeConfig(t, path, `
providers:
  - name: parked
    disabled: true
    base_url: https://parked.example
    style: openai
routes:
  - model_id: model-p
    routes:
      - provider: parked
        model: upstream-p
`)

	if _, err := LoadFile(path); err != nil {
		t.Fatalf("LoadFile() error = %v, want nil (route may reference a disabled provider)", err)
	}
}

func TestLoadFileRejectsRouteReferencingUnknownProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routerllm.yaml")
	writeConfig(t, path, `
providers:
  - name: alpha
    api_key: sk-alpha
    base_url: https://alpha.example
    style: openai
routes:
  - model_id: model-ghost
    routes:
      - provider: ghost
        model: upstream-x
`)

	_, err := LoadFile(path)
	if err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("LoadFile() error = %v, want unknown provider error", err)
	}
}

func TestLoadFileParsesRouteLevelDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routerllm.yaml")
	writeConfig(t, path, `
providers:
  - name: alpha
    api_key: sk-alpha
    base_url: https://alpha.example
    style: openai
routes:
  - model_id: model-a
    routes:
      - provider: alpha
        model: upstream-a
        disabled: true
`)

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}
	if !cfg.Routes[0].Routes[0].Disabled {
		t.Fatal("route entry should be marked Disabled")
	}
}

func TestWatchAppliesValidChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routerllm.yaml")
	writeConfig(t, path, validConfig)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	applied := make(chan *Config, 1)
	reloader := NewReloader(path, Hash(path), log.New(os.Stderr, "", 0), func(cfg *Config) error {
		applied <- cfg

		return nil
	}, nil)
	go reloader.Watch(ctx)

	writeConfig(t, path, strings.Replace(validConfig, "model-a", "model-renamed", 1))

	select {
	case cfg := <-applied:
		if cfg.Routes[0].ModelID != "model-renamed" {
			t.Fatalf("applied ModelID = %q, want model-renamed", cfg.Routes[0].ModelID)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for reload")
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func TestWatchRejectsInvalidChangeAndKeepsWatching(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routerllm.yaml")
	writeConfig(t, path, validConfig)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	applied := make(chan *Config, 1)
	rejected := make(chan error, 1)
	logs := &syncBuffer{}
	reloader := NewReloader(path, Hash(path), log.New(logs, "", 0), func(cfg *Config) error {
		applied <- cfg

		return nil
	}, func(err error) {
		rejected <- err
	})
	go reloader.Watch(ctx)

	writeConfig(t, path, "providers:\n  - name: broken\n    bad: [unclosed\n")

	select {
	case cfg := <-applied:
		t.Fatalf("apply called for invalid config: %+v", cfg)
	case <-time.After(8 * time.Second):
	}

	select {
	case err := <-rejected:
		if err == nil {
			t.Fatal("reject callback received nil error")
		}
	default:
		t.Fatal("reject callback was never invoked")
	}

	if !strings.Contains(logs.String(), "config reload rejected") {
		t.Fatalf("logs = %q, want rejection message", logs.String())
	}

	writeConfig(t, path, strings.Replace(validConfig, "model-a", "model-recovered", 1))

	select {
	case cfg := <-applied:
		if cfg.Routes[0].ModelID != "model-recovered" {
			t.Fatalf("applied ModelID = %q, want model-recovered", cfg.Routes[0].ModelID)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("watcher stopped after a rejected reload")
	}
}

func TestReloadIsIdempotentForUnchangedContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routerllm.yaml")
	writeConfig(t, path, validConfig)

	var applies int
	reloader := NewReloader(path, Hash(path), log.New(os.Stderr, "", 0), func(*Config) error {
		applies++

		return nil
	}, nil)

	if err := reloader.Reload(); err != nil {
		t.Fatalf("Reload() on unchanged file error = %v", err)
	}
	if applies != 0 {
		t.Fatalf("applies = %d, want 0 for unchanged content", applies)
	}

	writeConfig(t, path, strings.Replace(validConfig, "model-a", "model-b", 1))

	if err := reloader.Reload(); err != nil {
		t.Fatalf("Reload() after change error = %v", err)
	}
	if err := reloader.Reload(); err != nil {
		t.Fatalf("second Reload() error = %v", err)
	}
	if applies != 1 {
		t.Fatalf("applies = %d, want 1 — a single content change must apply once", applies)
	}
}

func TestReloadRetriesWhenOnlyAReferencedFileAppeared(t *testing.T) {
	// The config bytes stop changing after the edit that broke them: only the
	// file they point at comes back. Pinning the hash of a rejected config
	// would make that fix invisible for the rest of the process lifetime.
	dir := t.TempDir()
	path := filepath.Join(dir, "routerllm.yaml")
	promptPath := filepath.Join(dir, "prompt.txt")
	writeConfig(t, path, validConfig)

	var applied []*Config
	reloader := NewReloader(path, Hash(path), log.New(&syncBuffer{}, "", 0), func(cfg *Config) error {
		applied = append(applied, cfg)

		return nil
	}, nil)

	writeConfig(t, path, validConfig+"\nsystem_prompt_file: "+filepath.ToSlash(promptPath)+"\n")
	if err := reloader.Reload(); err == nil {
		t.Fatal("Reload() = nil, want an error while system_prompt_file is missing")
	}
	if len(applied) != 0 {
		t.Fatalf("applies = %d, want 0 while the config is invalid", len(applied))
	}

	if err := os.WriteFile(promptPath, []byte("PROMPT-CONTENT"), 0o600); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	if err := reloader.Reload(); err != nil {
		t.Fatalf("Reload() after the prompt file appeared = %v, want the config to apply", err)
	}
	if len(applied) != 1 {
		t.Fatalf("applies = %d, want 1 — the same config bytes must be retried once the failure clears", len(applied))
	}
	if applied[0].SystemPrompt != "PROMPT-CONTENT" {
		t.Fatalf("SystemPrompt = %q, want the newly readable file", applied[0].SystemPrompt)
	}
}

func TestConfigPathHonoursEnv(t *testing.T) {
	t.Setenv("ROUTERLLM_CONFIG_FILE", "custom.yaml")
	if got := ConfigPath(); got != "custom.yaml" {
		t.Fatalf("ConfigPath() = %q, want custom.yaml", got)
	}

	t.Setenv("ROUTERLLM_CONFIG_FILE", "")
	if got := ConfigPath(); got != "routerllm.yaml" {
		t.Fatalf("ConfigPath() = %q, want routerllm.yaml", got)
	}
}

func TestReloadPublishesSettingsSnapshot(t *testing.T) {
	original := *settings.Current()
	t.Cleanup(func() { settings.Set(original) })

	dir := t.TempDir()
	path := filepath.Join(dir, "routerllm.yaml")
	writeConfig(t, path, validConfig)

	// A zero baseline forces the first Reload to apply instead of no-opping on
	// an unchanged hash.
	reloader := NewReloader(path, [32]byte{}, log.New(&syncBuffer{}, "", 0), func(*Config) error { return nil }, nil)
	if err := reloader.Reload(); err != nil {
		t.Fatalf("initial Reload() = %v", err)
	}

	writeConfig(t, path, validConfig+`
settings:
  limits:
    request_body_bytes: 2048
  retry:
    attempts: 7
`)
	if err := reloader.Reload(); err != nil {
		t.Fatalf("Reload() after the settings edit = %v", err)
	}

	if got := settings.Current().Limits.RequestBodyBytes; got != 2048 {
		t.Fatalf("request_body_bytes = %d, want 2048 — a reload must publish the new snapshot", got)
	}
	if got := settings.Current().Retry.Attempts; got != 7 {
		t.Fatalf("retry.attempts = %d, want 7", got)
	}
}

func TestReloadKeepsSettingsWhenTheEditIsRejected(t *testing.T) {
	original := *settings.Current()
	t.Cleanup(func() { settings.Set(original) })

	dir := t.TempDir()
	path := filepath.Join(dir, "routerllm.yaml")
	writeConfig(t, path, validConfig+`
settings:
  limits:
    request_body_bytes: 4096
`)

	// A zero baseline forces the first Reload to apply instead of no-opping on
	// an unchanged hash.
	reloader := NewReloader(path, [32]byte{}, log.New(&syncBuffer{}, "", 0), func(*Config) error { return nil }, nil)
	if err := reloader.Reload(); err != nil {
		t.Fatalf("initial Reload() = %v", err)
	}

	writeConfig(t, path, validConfig+`
settings:
  limits:
    request_body_bytes: 0
`)
	if err := reloader.Reload(); err == nil {
		t.Fatal("Reload() = nil, want a rejection for request_body_bytes: 0")
	}

	if got := settings.Current().Limits.RequestBodyBytes; got != 4096 {
		t.Fatalf("request_body_bytes = %d, want the last accepted 4096", got)
	}
}

func TestReloadRetriesWhenApplyFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routerllm.yaml")
	writeConfig(t, path, validConfig)

	var attempts int
	var rejected []error
	reloader := NewReloader(path, Hash(path), log.New(&syncBuffer{}, "", 0), func(*Config) error {
		attempts++
		if attempts == 1 {
			return errors.New("warp daemon unreachable")
		}

		return nil
	}, func(err error) {
		rejected = append(rejected, err)
	})

	writeConfig(t, path, strings.Replace(validConfig, "model-a", "model-b", 1))

	if err := reloader.Reload(); err == nil {
		t.Fatal("Reload() = nil, want the apply error to surface")
	}
	if len(rejected) != 1 {
		t.Fatalf("reject callbacks = %d, want 1", len(rejected))
	}

	// Same bytes, next tick: a failed apply must not be recorded as applied.
	if err := reloader.Reload(); err != nil {
		t.Fatalf("second Reload() = %v, want the retry to succeed", err)
	}
	if attempts != 2 {
		t.Fatalf("apply attempts = %d, want 2", attempts)
	}
}
