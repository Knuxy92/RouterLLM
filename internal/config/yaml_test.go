package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"routerllm/internal/model"
	"routerllm/internal/settings"
)

func writeTempYAML(t *testing.T, content string) string {
	t.Helper()
	f, err := os.CreateTemp("", "routerllm-*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(f.Name()) })
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return f.Name()
}

func TestLoadYAMLValid(t *testing.T) {
	path := writeTempYAML(t, `
port: "9999"
cooldown: 30s
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: test-model
    routes:
      - provider: test
        model: upstream-model
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Port != "9999" {
		t.Errorf("port = %q, want 9999", cfg.Port)
	}
	if !cfg.ForwardClientHeaders {
		t.Error("forward_client_headers = false, want true by default")
	}
}

func TestLoadYAMLOpencodeProviderAccepted(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: oc
    style: opencode
    base_url: https://opencode.example
    api_key: sk-opencode
routes:
  - model_id: m
    routes:
      - provider: oc
        model: m
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(cfg.Providers) != 1 {
		t.Fatalf("providers = %#v, want one provider", cfg.Providers)
	}
	if got := cfg.Providers[0].Style; got != "opencode" {
		t.Errorf("style = %q, want opencode", got)
	}
}

func TestLoadYAMLForwardClientHeadersCanBeDisabled(t *testing.T) {
	path := writeTempYAML(t, `
forward_client_headers: false
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: test-model
    routes:
      - provider: test
        model: upstream-model
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ForwardClientHeaders {
		t.Error("forward_client_headers = true, want false")
	}
}

func TestLoadYAMLAllowClientHeaders(t *testing.T) {
	path := writeTempYAML(t, `
allow_client_headers:
  - X-Request-ID
  - User-Agent
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: test-model
    routes:
      - provider: test
        model: upstream-model
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"X-Request-ID", "User-Agent"}
	if len(cfg.AllowClientHeaders) != 2 || cfg.AllowClientHeaders[0] != want[0] || cfg.AllowClientHeaders[1] != want[1] {
		t.Fatalf("allow_client_headers = %#v, want %#v", cfg.AllowClientHeaders, want)
	}
}

func TestLoadPortEnvironmentOverride(t *testing.T) {
	path := writeTempYAML(t, `
port: "9999"
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: test-model
    routes:
      - provider: test
        model: upstream-model
`)
	t.Setenv("ROUTERLLM_CONFIG_FILE", path)
	t.Setenv("ROUTERLLM_PORT", "8888")

	cfg := Load()
	if cfg == nil {
		t.Fatal("Load() returned nil")
	}
	if cfg.Port != "8888" {
		t.Fatalf("port = %q, want environment override 8888", cfg.Port)
	}
}

func TestLoadYAMLClineProviderReadsAccountsFile(t *testing.T) {
	accounts := filepath.Join(t.TempDir(), "cline-accounts.json")
	if err := os.WriteFile(accounts, []byte(`{"accounts":[{"accountId":"acc_1","email":"a@example.test","refreshToken":"refresh-1"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLINE_ACCOUNTS_FILE", accounts)

	path := writeTempYAML(t, `
providers:
  - name: cline
    style: cline
    base_url: https://api.cline.bot/api
routes:
  - model_id: cline-free/glm-5.2
    routes:
      - provider: cline
        model: cline-free/glm-5.2
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || len(cfg.Providers[0].Keys) != 1 || cfg.Providers[0].Keys[0] != "refresh-1" {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
}

func TestLoadYAMLClineProviderWithoutAccountsFails(t *testing.T) {
	t.Setenv("CLINE_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: cline
    style: cline
    base_url: https://api.cline.bot/api
routes:
  - model_id: cline-free/glm-5.2
    routes:
      - provider: cline
        model: cline-free/glm-5.2
`)

	if _, err := loadYAML(path); err == nil || !strings.Contains(err.Error(), "--cline-login") {
		t.Fatalf("error = %v, want cline-login hint", err)
	}
}

func TestLoadYAMAlysisProviderReadsAccountsFile(t *testing.T) {
	accounts := filepath.Join(t.TempDir(), "alysis-accounts.json")
	if err := os.WriteFile(accounts, []byte(`{"accounts":[{"accountId":"acc_1","gatewayKey":"slk_test1234","createdAt":"2026-01-01T00:00:00Z"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALYSIS_ACCOUNTS_FILE", accounts)

	path := writeTempYAML(t, `
providers:
  - name: alysis
    style: alysis
    base_url: https://gateway.alysis.test/v1
routes:
  - model_id: alysis-model
    routes:
      - provider: alysis
        model: alysis-model
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || len(cfg.Providers[0].Keys) != 1 || cfg.Providers[0].Keys[0] != "slk_test1234" {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
}

func TestLoadYAMAlysisProviderWithoutAccountsFails(t *testing.T) {
	t.Setenv("ALYSIS_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: alysis
    style: alysis
    base_url: https://gateway.alysis.test/v1
routes:
  - model_id: alysis-model
    routes:
      - provider: alysis
        model: alysis-model
`)

	if _, err := loadYAML(path); err == nil || !strings.Contains(err.Error(), "no alysis accounts found") {
		t.Fatalf("error = %v, want 'no alysis accounts found'", err)
	}
}

func TestLoadYAMLKiloProviderReadsAccountsFile(t *testing.T) {
	accounts := filepath.Join(t.TempDir(), "kilo-accounts.json")
	if err := os.WriteFile(accounts, []byte(`{"accounts":[{"accountId":"acc_1","token":"tok_test1234","organizationId":"org-1","createdAt":"2026-01-01T00:00:00Z"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KILO_ACCOUNTS_FILE", accounts)

	path := writeTempYAML(t, `
providers:
  - name: kilo
    style: kilo
    base_url: https://ai-gateway.kilo.ai/api/v1
routes:
  - model_id: kilo-model
    routes:
      - provider: kilo
        model: kilo-model
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || len(cfg.Providers[0].Keys) != 1 || cfg.Providers[0].Keys[0] != "tok_test1234" {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
}

func TestLoadYAMLKiloProviderWithoutAccountsFails(t *testing.T) {
	t.Setenv("KILO_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: kilo
    style: kilo
    base_url: https://ai-gateway.kilo.ai/api/v1
routes:
  - model_id: kilo-model
    routes:
      - provider: kilo
        model: kilo-model
`)

	if _, err := loadYAML(path); err == nil || !strings.Contains(err.Error(), "no kilo accounts found") {
		t.Fatalf("error = %v, want 'no kilo accounts found'", err)
	}
}

func TestLoadYAMAlysisProviderAPIKeyWins(t *testing.T) {
	t.Setenv("ALYSIS_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: alysis
    style: alysis
    base_url: https://gateway.alysis.test/v1
    api_key: slk_explicit
routes:
  - model_id: alysis-model
    routes:
      - provider: alysis
        model: alysis-model
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || len(cfg.Providers[0].Keys) != 1 || cfg.Providers[0].Keys[0] != "slk_explicit" {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
}

func TestLoadYAMLDisabledAlysisProviderWithoutAPIKey(t *testing.T) {
	t.Setenv("ALYSIS_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: alysis
    style: alysis
    base_url: https://gateway.alysis.test/v1
    disabled: true
routes:
  - model_id: alysis-model
    routes:
      - provider: alysis
        model: alysis-model
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || !cfg.Providers[0].Disabled || len(cfg.Providers[0].Keys) != 0 {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
}

func TestLoadYAMLCodexProviderReadsAccountsFile(t *testing.T) {
	accounts := filepath.Join(t.TempDir(), "codex-accounts.json")
	if err := os.WriteFile(accounts, []byte(`{"accounts":[{"accountId":"acc_1","email":"a@example.test","refreshToken":"refresh-1","createdAt":"2026-01-01T00:00:00Z"},{"accountId":"acc_2","email":"b@example.test","refreshToken":"refresh-2","createdAt":"2026-01-02T00:00:00Z"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_ACCOUNTS_FILE", accounts)

	path := writeTempYAML(t, `
providers:
  - name: codex
    style: codex
    base_url: https://chatgpt.com/backend-api
routes:
  - model_id: gpt-5-codex
    routes:
      - provider: codex
        model: gpt-5-codex
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || len(cfg.Providers[0].Keys) != 2 || cfg.Providers[0].Keys[0] != "refresh-1" || cfg.Providers[0].Keys[1] != "refresh-2" {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
}

func TestLoadYAMLCodexProviderWithoutAccountsFails(t *testing.T) {
	t.Setenv("CODEX_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: codex
    style: codex
    base_url: https://chatgpt.com/backend-api
routes:
  - model_id: gpt-5-codex
    routes:
      - provider: codex
        model: gpt-5-codex
`)

	if _, err := loadYAML(path); err == nil || !strings.Contains(err.Error(), "no codex accounts found") || !strings.Contains(err.Error(), "--codex-login") {
		t.Fatalf("error = %v, want 'no codex accounts found' and codex-login hint", err)
	}
}

func TestLoadYAMLCodexProviderAPIKeyWins(t *testing.T) {
	t.Setenv("CODEX_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: codex
    style: codex
    base_url: https://chatgpt.com/backend-api
    api_key: sk_explicit
routes:
  - model_id: gpt-5-codex
    routes:
      - provider: codex
        model: gpt-5-codex
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || len(cfg.Providers[0].Keys) != 1 || cfg.Providers[0].Keys[0] != "sk_explicit" {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
}

func TestLoadYAMLDisabledCodexProviderWithoutAPIKey(t *testing.T) {
	t.Setenv("CODEX_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: codex
    style: codex
    base_url: https://chatgpt.com/backend-api
    disabled: true
routes:
  - model_id: gpt-5-codex
    routes:
      - provider: codex
        model: gpt-5-codex
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || !cfg.Providers[0].Disabled || len(cfg.Providers[0].Keys) != 0 {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
}

func TestLoadYAMLAutoModelKeyIsIgnored(t *testing.T) {
	path := writeTempYAML(t, `
auto_model:
  enabled: true
  model: some-model
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: test-model
    routes:
      - provider: test
        model: upstream-model
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.Routes) != 1 || cfg.Routes[0].ModelID != "test-model" {
		t.Fatalf("routes = %+v, want the configured route to load unaffected", cfg.Routes)
	}
}

func TestLoadYAMLMissingProviderName(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "empty name") {
		t.Fatalf("expected 'empty name' error, got: %v", err)
	}
}

func TestLoadYAMLDuplicateProvider(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: dup
    style: openai
    base_url: https://a.com
    api_key: k1
  - name: dup
    style: anthropic
    base_url: https://b.com
    api_key: k2
routes:
  - model_id: m
    routes:
      - provider: dup
        model: m
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected 'duplicate' error, got: %v", err)
	}
}

func TestLoadYAMLInvalidStyle(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: bad
    style: invalid
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: bad
        model: m
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "unsupported style") || !strings.Contains(err.Error(), "opencode") {
		t.Fatalf("expected 'unsupported style' error mentioning opencode, got: %v", err)
	}
}

func TestLoadYAMLInvalidAuthMode(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: bad
    style: openai
    base_url: https://example.com
    api_key: sk-test
    auth_mode: magic
routes:
  - model_id: m
    routes:
      - provider: bad
        model: m
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "unsupported auth_mode") {
		t.Fatalf("expected 'unsupported auth_mode' error, got: %v", err)
	}
}

func TestLoadYAMLInvalidCooldown(t *testing.T) {
	path := writeTempYAML(t, `
cooldown: not-a-duration
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "invalid cooldown") {
		t.Fatalf("expected 'invalid cooldown' error, got: %v", err)
	}
}

func TestLoadYAMLMissingAPIKey(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "api_key is required") {
		t.Fatalf("expected 'api_key is required' error, got: %v", err)
	}
}

func TestLoadYAMLReferencedProviderNotFound(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: existing
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: missing
        model: m
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("expected 'unknown provider' error, got: %v", err)
	}
}

func TestLoadYAMLResolverUnsetEnvVar(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: ${DOES_NOT_EXIST_XYZ123}
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "environment variable") {
		t.Fatalf("expected 'environment variable' error, got: %v", err)
	}
}

func TestLoadYAMLResolverEmptyEnvVarExpandsToNoKeys(t *testing.T) {
	t.Setenv("ROUTERLLM_TEST_EMPTY_KEY", "")

	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: ${ROUTERLLM_TEST_EMPTY_KEY}
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "zero keys") {
		t.Fatalf("expected 'zero keys' error, got: %v", err)
	}
}

func TestLoadYAMLResolverSetEnvVarExpandsKeys(t *testing.T) {
	t.Setenv("ROUTERLLM_TEST_MULTI_KEY", "sk-a, sk-b")

	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: ${ROUTERLLM_TEST_MULTI_KEY}
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)
	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := cfg.Providers[0].Keys; len(got) != 2 || got[0] != "sk-a" || got[1] != "sk-b" {
		t.Fatalf("keys = %#v, want [sk-a sk-b]", got)
	}
}

func TestLoadYAMLDisabledProviderEmptyEnvVarIsAllowed(t *testing.T) {
	t.Setenv("ROUTERLLM_TEST_EMPTY_KEY", "")

	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: ${ROUTERLLM_TEST_EMPTY_KEY}
    disabled: true
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)
	if _, err := loadYAML(path); err != nil {
		t.Fatalf("disabled provider error = %v, want nil", err)
	}
}

func TestLoadYAMLDuplicateRouteModelIDRejected(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: first
  - model_id: m
    routes:
      - provider: test
        model: second
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), `duplicate route model_id "m"`) {
		t.Fatalf("expected 'duplicate route model_id' error, got: %v", err)
	}
}

func TestLoadYAMLSystemPromptFileRelativeToConfigDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "system_prompt.txt"), []byte("  be nice  \n"), 0o600); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "routerllm.yaml")
	if err := os.WriteFile(path, []byte(`
system_prompt_file: system_prompt.txt
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Chdir(t.TempDir())

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.SystemPrompt != "be nice" {
		t.Fatalf("system prompt = %q, want %q", cfg.SystemPrompt, "be nice")
	}
}

func TestLoadYAMLSystemPromptFileAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	promptPath := filepath.Join(dir, "prompt.txt")
	if err := os.WriteFile(promptPath, []byte("absolute prompt"), 0o600); err != nil {
		t.Fatal(err)
	}

	path := writeTempYAML(t, fmt.Sprintf(`
system_prompt_file: %s
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`, promptPath))

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.SystemPrompt != "absolute prompt" {
		t.Fatalf("system prompt = %q, want %q", cfg.SystemPrompt, "absolute prompt")
	}
}

func TestLoadYAMLOpencodeSystemPromptFileRelativeToConfigDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "system_prompt_opencode.txt"), []byte("  opencode harness  \n"), 0o600); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "routerllm.yaml")
	if err := os.WriteFile(path, []byte(`
system_prompt_file_opencode: system_prompt_opencode.txt
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Chdir(t.TempDir())

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.OpencodeSystemPrompt != "opencode harness" {
		t.Fatalf("opencode system prompt = %q, want %q", cfg.OpencodeSystemPrompt, "opencode harness")
	}
}

func TestValidateBytesRejectsUnreadableOpencodeSystemPromptFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-opencode-prompt.txt")
	data := []byte(fmt.Sprintf(`
system_prompt_file_opencode: %s
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`, missing))

	if err := ValidateBytes(data); err == nil || !strings.Contains(err.Error(), "system_prompt_file_opencode") {
		t.Fatalf("ValidateBytes() error = %v, want unreadable system_prompt_file_opencode", err)
	}
}

func TestLoadYAMLInvalidPortRejected(t *testing.T) {
	for _, port := range []string{"not-a-port", "0", "-1", "65536"} {
		path := writeTempYAML(t, fmt.Sprintf(`
port: %q
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`, port))

		_, err := loadYAML(path)
		if err == nil || !strings.Contains(err.Error(), "invalid port") {
			t.Errorf("port %q: error = %v, want invalid port error", port, err)
		}
	}
}

func TestLoadYAMLValidPortAccepted(t *testing.T) {
	for _, port := range []string{"1", "1765", "65535"} {
		path := writeTempYAML(t, fmt.Sprintf(`
port: %q
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`, port))

		cfg, err := loadYAML(path)
		if err != nil {
			t.Errorf("port %q: unexpected error: %v", port, err)
			continue
		}
		if cfg.Port != port {
			t.Errorf("port = %q, want %q", cfg.Port, port)
		}
	}
}

func TestLoadRejectsInvalidPortEnvironment(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)
	t.Setenv("ROUTERLLM_CONFIG_FILE", path)
	t.Setenv("ROUTERLLM_PORT", "not-a-port")

	if cfg := Load(); cfg != nil {
		t.Fatalf("Load() = %+v, want nil for an invalid ROUTERLLM_PORT", cfg)
	}
}

func TestValidateBytesMatchesLoadFileValidation(t *testing.T) {
	valid := []byte(`
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)
	if err := ValidateBytes(valid); err != nil {
		t.Fatalf("ValidateBytes(valid) error = %v, want nil", err)
	}

	broken := []byte(`
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: ghost
        model: m
`)
	if err := ValidateBytes(broken); err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("ValidateBytes(broken) error = %v, want unknown provider", err)
	}
}

func TestValidateBytesRejectsUnreadableSystemPromptFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-prompt.txt")
	data := []byte(fmt.Sprintf(`
system_prompt_file: %s
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`, missing))

	if err := ValidateBytes(data); err == nil || !strings.Contains(err.Error(), "system_prompt_file") {
		t.Fatalf("ValidateBytes() error = %v, want unreadable system_prompt_file", err)
	}
}

func TestLoadYAMLStyleCallOnRouteLeg(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: test-model
    routes:
      - provider: test
        model: upstream-model
        stylecall: responses
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Routes) != 1 || len(cfg.Routes[0].Routes) != 1 {
		t.Fatalf("routes = %#v, want one model with one leg", cfg.Routes)
	}
	if got := cfg.Routes[0].Routes[0].StyleCall; got != "responses" {
		t.Fatalf("stylecall = %q, want responses", got)
	}
}

func TestLoadYAMLToolHygieneFlagsRoundTrip(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: test-model
    routes:
      - provider: test
        model: upstream-model
        sanitize_tool_names: true
        dedupe_tools: true
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}

	spec := cfg.Routes[0].Routes[0]
	if !spec.SanitizeToolNames || !spec.DedupeTools {
		t.Fatalf("flags = (%v, %v), want (true, true)", spec.SanitizeToolNames, spec.DedupeTools)
	}

	raw, err := yaml.Marshal(model.Rule{
		ModelID: "test-model",
		Routes:  []model.Spec{{Provider: "test", Model: "upstream-model", SanitizeToolNames: true, DedupeTools: true}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var decoded model.Rule
	if err := yaml.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.Routes[0].SanitizeToolNames || !decoded.Routes[0].DedupeTools {
		t.Fatalf("round-trip flags = (%v, %v), want (true, true)", decoded.Routes[0].SanitizeToolNames, decoded.Routes[0].DedupeTools)
	}
}

func TestLoadYAMLToolHygieneFlagsDefaultFalse(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}

	spec := cfg.Routes[0].Routes[0]
	if spec.SanitizeToolNames || spec.DedupeTools {
		t.Fatalf("flags = (%v, %v), want (false, false)", spec.SanitizeToolNames, spec.DedupeTools)
	}
}

func TestLoadYAMLInvalidStyleCall(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
        stylecall: bogus
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "unsupported stylecall") {
		t.Fatalf("expected 'unsupported stylecall' error, got: %v", err)
	}
}

func TestLoadYAMLStyleCallNotSupportedOnGoogle(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: gem
    style: google
    base_url: https://generativelanguage.example
    api_key: g-key
routes:
  - model_id: m
    routes:
      - provider: gem
        model: gemini-pro
        stylecall: chat
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "not supported on google-style providers") {
		t.Fatalf("expected 'not supported on google-style providers' error, got: %v", err)
	}
}

func TestLoadYAMLStyleCallNotSupportedOnCline(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: cline
    style: cline
    base_url: https://api.cline.bot/api
    disabled: true
routes:
  - model_id: m
    routes:
      - provider: cline
        model: m
        stylecall: chat
`)
	_, err := loadYAML(path)
	if err == nil || !strings.Contains(err.Error(), "not supported on cline-style providers") {
		t.Fatalf("expected 'not supported on cline-style providers' error, got: %v", err)
	}
}

func TestLoadYAMLStyleCallAllowedOnOpencode(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: oc
    style: opencode
    base_url: https://opencode.example
    api_key: sk-opencode
routes:
  - model_id: m
    routes:
      - provider: oc
        model: m
        stylecall: messages
`)
	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("stylecall must be allowed on opencode providers: %v", err)
	}
	if cfg.Routes[0].Routes[0].StyleCall != "messages" {
		t.Fatalf("stylecall = %q, want messages", cfg.Routes[0].Routes[0].StyleCall)
	}
}

func TestLoadYAMLGlobalDedupeTools(t *testing.T) {
	path := writeTempYAML(t, `
dedupe_tools: true
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DedupeTools {
		t.Fatal("global dedupe_tools did not reach Config")
	}
	if cfg.Routes[0].Routes[0].DedupeTools {
		t.Fatal("global flag must not be copied onto the leg")
	}
}

func TestLoadYAMLGlobalDedupeToolsDefaultOff(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: test
        model: m
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DedupeTools {
		t.Fatal("dedupe_tools must default to false")
	}
}

func TestLoadYAMLBaseURLIsOpaque(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: gateway
    style: openai
    base_url: https://api.kilo.ai/api/gateway
    api_key: sk-test
  - name: suffixed
    style: openai
    base_url: https://agentrouter.org/v1
    api_key: sk-test
  - name: slashed
    style: openai
    base_url: https://example.com/v1/
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: gateway
        model: m
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}

	byName := map[string]string{}
	for _, p := range cfg.Providers {
		byName[p.Name] = p.BaseURL
	}
	if got := byName["gateway"]; got != "https://api.kilo.ai/api/gateway" {
		t.Errorf("gateway base_url = %q, want it verbatim", got)
	}
	if got := byName["suffixed"]; got != "https://agentrouter.org/v1" {
		t.Errorf("suffixed base_url = %q, want the /v1 kept", got)
	}
	if got := byName["slashed"]; got != "https://example.com/v1" {
		t.Errorf("slashed base_url = %q, want only the trailing slash trimmed", got)
	}
}

func TestLoadYAMLAuthModeNoneNeedsNoAPIKey(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: local
    style: openai
    base_url: http://localhost:11434/v1
    auth_mode: none
routes:
  - model_id: local-model
    routes:
      - provider: local
        model: upstream-model
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || cfg.Providers[0].AuthMode != "none" || len(cfg.Providers[0].Keys) != 0 {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
}

func TestLoadYAMLAuthModeNoneRejectsUnknown(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: local
    style: openai
    base_url: http://localhost:11434/v1
    auth_mode: bogus
    api_key: sk-test
routes:
  - model_id: local-model
    routes:
      - provider: local
        model: upstream-model
`)

	if _, err := loadYAML(path); err == nil || !strings.Contains(err.Error(), "unsupported auth_mode") {
		t.Fatalf("error = %v, want unsupported auth_mode", err)
	}
}

func TestLoadYAMLWithoutSettingsUsesDefaults(t *testing.T) {
	path := writeTempYAML(t, `
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: test-model
    routes:
      - provider: test
        model: upstream
`)

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	want := settings.Default()
	if cfg.Settings != want {
		t.Fatalf("settings = %+v, want the built-in defaults", cfg.Settings)
	}
}

func TestLoadYAMLReadsSettingsBlock(t *testing.T) {
	path := writeTempYAML(t, `
settings:
  limits:
    request_body_bytes: 4096
    upstream_tools: 64
    media:
      refs_per_request: 2
  retry:
    attempts: 5
    backoff_base_ms: 250
  telemetry:
    ring_capacity: 100
    retention: 24h
    file_bytes: 2097152
  admin:
    session_ttl: 1h
    ui:
      poll_ms: 1500
      log_per_page: 5
    test:
      max_tokens: 512
      default_tokens: 128
  server:
    watch_interval: 9s
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: test-model
    routes:
      - provider: test
        model: upstream
`)

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}

	got := cfg.Settings
	if got.Limits.RequestBodyBytes != 4096 {
		t.Errorf("limits.request_body_bytes = %d, want 4096", got.Limits.RequestBodyBytes)
	}
	if got.Limits.UpstreamTools != 64 {
		t.Errorf("limits.upstream_tools = %d, want 64", got.Limits.UpstreamTools)
	}
	if got.Limits.Media.RefsPerRequest != 2 {
		t.Errorf("limits.media.refs_per_request = %d, want 2", got.Limits.Media.RefsPerRequest)
	}
	if got.Retry.Attempts != 5 || got.Retry.BackoffBaseMS != 250 {
		t.Errorf("retry = %+v, want 5 attempts at 250ms", got.Retry)
	}
	if got.Telemetry.RingCapacity != 100 || got.Telemetry.Retention.Hours() != 24 {
		t.Errorf("telemetry = %+v, want ring 100 and 24h retention", got.Telemetry)
	}
	if got.Telemetry.RewriteBytes != got.Telemetry.FileBytes/2 {
		t.Errorf("telemetry.rewrite_bytes = %d, want half of file_bytes", got.Telemetry.RewriteBytes)
	}
	if got.Admin.UI.PollMS != 1500 || got.Admin.UI.LogPerPage != 5 {
		t.Errorf("admin.ui = %+v, want poll 1500 and 5 per page", got.Admin.UI)
	}
	if got.Admin.Test.MaxTokens != 512 || got.Admin.Test.DefaultTokens != 128 {
		t.Errorf("admin.test = %+v, want 512 max / 128 default tokens", got.Admin.Test)
	}
	if got.Server.WatchInterval.Seconds() != 9 {
		t.Errorf("server.watch_interval = %s, want 9s", got.Server.WatchInterval)
	}

	// Unspecified keys keep their defaults instead of collapsing to zero.
	if got.Limits.ErrorBodyBytes != settings.Default().Limits.ErrorBodyBytes {
		t.Errorf("limits.error_body_bytes = %d, want the default", got.Limits.ErrorBodyBytes)
	}
	if got.Transport.MaxIdleConns != settings.Default().Transport.MaxIdleConns {
		t.Errorf("transport.max_idle_conns = %d, want the default", got.Transport.MaxIdleConns)
	}
}

func TestLoadYAMLRejectsInvalidSettings(t *testing.T) {
	cases := map[string]string{
		"zero body cap": `
settings:
  limits:
    request_body_bytes: 0
`,
		"tools over upstream cap": `
settings:
  limits:
    upstream_tools: 200
`,
		"floor above ceiling": `
settings:
  admin:
    test:
      timeout_floor_seconds: 300
`,
	}

	for name, block := range cases {
		path := writeTempYAML(t, block+`
providers:
  - name: test
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: test-model
    routes:
      - provider: test
        model: upstream
`)
		if _, err := LoadFile(path); err == nil {
			t.Errorf("%s: LoadFile() accepted invalid settings", name)
		}
	}
}

func TestLoadYAMLKiloProviderRejectsAuthModeNone(t *testing.T) {
	accounts := filepath.Join(t.TempDir(), "kilo-accounts.json")
	if err := os.WriteFile(accounts, []byte(`{"accounts":[{"accountId":"acc_1","token":"tok_test1234","organizationId":"org-1","createdAt":"2026-01-01T00:00:00Z"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KILO_ACCOUNTS_FILE", accounts)

	path := writeTempYAML(t, `
providers:
  - name: kilo
    style: kilo
    base_url: https://ai-gateway.kilo.ai/api/v1
    auth_mode: none
routes:
  - model_id: kilo-model
    routes:
      - provider: kilo
        model: kilo-model
`)

	if _, err := loadYAML(path); err == nil || !strings.Contains(err.Error(), "always authenticates") {
		t.Fatalf("error = %v, want 'style kilo always authenticates'", err)
	}
}

func TestLoadYAMLOpencodeAnonymousWithoutAccounts(t *testing.T) {
	t.Setenv("OPENCODE_TLS_RELAY", "1")
	t.Setenv("OPENCODE_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: opencode
    style: opencode
    base_url: https://opencode.ai/inference/openai/v1
    opencode_auth: anonymous
routes:
  - model_id: oc-model
    routes:
      - provider: opencode
        model: oc-model
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("anonymous opencode without accounts failed: %v", err)
	}
	if got := cfg.Providers[0].OpencodeAuth; got != "anonymous" {
		t.Fatalf("opencode_auth = %q, want anonymous", got)
	}
	if len(cfg.Providers[0].Keys) != 0 {
		t.Fatalf("keys = %#v, want empty (anonymous needs no store)", cfg.Providers[0].Keys)
	}
}

func TestLoadYAMLOpencodeAnonymousRequiresRelay(t *testing.T) {
	t.Setenv("OPENCODE_TLS_RELAY", "")
	t.Setenv("OPENCODE_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: opencode
    style: opencode
    base_url: https://opencode.ai/inference/openai/v1
    opencode_auth: anonymous
routes:
  - model_id: oc-model
    routes:
      - provider: opencode
        model: oc-model
`)

	if _, err := loadYAML(path); err == nil || !strings.Contains(err.Error(), "OPENCODE_TLS_RELAY") {
		t.Fatalf("error = %v, want the relay requirement", err)
	}
}

func TestLoadYAMLOpencodeBoltWithoutAccountsIsAnonymousOnly(t *testing.T) {
	t.Setenv("OPENCODE_TLS_RELAY", "1")
	t.Setenv("OPENCODE_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: opencode
    style: opencode
    base_url: https://opencode.ai/inference/openai/v1
    opencode_auth: bolt
routes:
  - model_id: oc-model
    routes:
      - provider: opencode
        model: oc-model
`)

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("bolt opencode without accounts failed: %v", err)
	}
	if got := cfg.Providers[0].OpencodeAuth; got != "bolt" {
		t.Fatalf("opencode_auth = %q, want bolt", got)
	}
	if len(cfg.Providers[0].Keys) != 0 {
		t.Fatalf("keys = %#v, want empty", cfg.Providers[0].Keys)
	}
}

func TestLoadYAMLOpencodeLoginWithoutAccountsStillFails(t *testing.T) {
	t.Setenv("OPENCODE_TLS_RELAY", "1")
	t.Setenv("OPENCODE_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	path := writeTempYAML(t, `
providers:
  - name: opencode
    style: opencode
    base_url: https://opencode.ai/inference/openai/v1
routes:
  - model_id: oc-model
    routes:
      - provider: opencode
        model: oc-model
`)

	if _, err := loadYAML(path); err == nil || !strings.Contains(err.Error(), "no opencode accounts found") {
		t.Fatalf("error = %v, want the accounts requirement (login regression)", err)
	}
}

func TestLoadYAMLOpencodeAuthValidation(t *testing.T) {
	t.Setenv("OPENCODE_TLS_RELAY", "1")
	t.Setenv("OPENCODE_ACCOUNTS_FILE", filepath.Join(t.TempDir(), "missing.json"))

	bad := writeTempYAML(t, `
providers:
  - name: opencode
    style: opencode
    base_url: https://opencode.ai/inference/openai/v1
    opencode_auth: banana
routes:
  - model_id: oc-model
    routes:
      - provider: opencode
        model: oc-model
`)
	if _, err := loadYAML(bad); err == nil || !strings.Contains(err.Error(), "unsupported opencode_auth") {
		t.Fatalf("error = %v, want unsupported opencode_auth", err)
	}

	wrongStyle := writeTempYAML(t, `
providers:
  - name: plain
    style: openai
    base_url: https://api.example.com
    api_key: sk-1
    opencode_auth: anonymous
routes:
  - model_id: m
    routes:
      - provider: plain
        model: m
`)
	if _, err := loadYAML(wrongStyle); err == nil || !strings.Contains(err.Error(), "only applies to style opencode") {
		t.Fatalf("error = %v, want the opencode-only rejection", err)
	}
}

func warpConfigYAML(extra string) string {
	return `
providers:
  - name: oc
    style: openai
    base_url: https://example.com
    api_key: sk-test
routes:
  - model_id: m
    routes:
      - provider: oc
        model: m
warp_opencode:
` + extra
}

func TestLoadYAMLWarpAbsentKeepsManagerOff(t *testing.T) {
	path := writeTempYAML(t, warpConfigYAML("  enabled: false\n"))

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("loadYAML: %v", err)
	}
	if cfg.WarpOpencode == nil {
		t.Fatal("WarpOpencode = nil, want a resolved config for an explicit block")
	}
	if cfg.WarpOpencode.Enabled {
		t.Fatal("Enabled = true, want false")
	}
}

func TestLoadYAMLWarpDefaults(t *testing.T) {
	path := writeTempYAML(t, warpConfigYAML("  proxy: http://127.0.0.1:41000\n"))

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("loadYAML: %v", err)
	}

	w := cfg.WarpOpencode
	if w == nil {
		t.Fatal("WarpOpencode = nil, want a resolved config")
	}
	if w.Enabled {
		t.Error("enabled = true, want false by default")
	}
	if w.Proxy != "http://127.0.0.1:41000" {
		t.Errorf("proxy = %q, want the override", w.Proxy)
	}
	if w.WarpBin != "warp-cli" {
		t.Errorf("warp_bin = %q, want warp-cli", w.WarpBin)
	}
	if !w.RotateOnLimit {
		t.Error("rotate_on_limit = false, want true by default")
	}
	if w.RotateMax != 0 {
		t.Errorf("rotate_max = %d, want 0 (unlimited)", w.RotateMax)
	}
	if w.RotateWindow != 30*time.Minute {
		t.Errorf("rotate_window = %s, want 30m", w.RotateWindow)
	}
	if w.Settle != 4*time.Second {
		t.Errorf("settle = %s, want 4s", w.Settle)
	}
	if w.VerifyAttempts != 3 {
		t.Errorf("verify_attempts = %d, want 3", w.VerifyAttempts)
	}
	if w.VerifyURL != "https://www.cloudflare.com/cdn-cgi/trace" {
		t.Errorf("verify_url = %q, want the cloudflare trace endpoint", w.VerifyURL)
	}
}

func TestLoadYAMLWarpEnabledRequiresRelay(t *testing.T) {
	t.Setenv("OPENCODE_TLS_RELAY", "0")
	path := writeTempYAML(t, warpConfigYAML("  enabled: true\n"))

	if _, err := loadYAML(path); err == nil || !strings.Contains(err.Error(), "OPENCODE_TLS_RELAY") {
		t.Fatalf("loadYAML error = %v, want an OPENCODE_TLS_RELAY requirement", err)
	}
}

func TestLoadYAMLWarpEnabledWithRelay(t *testing.T) {
	t.Setenv("OPENCODE_TLS_RELAY", "1")
	path := writeTempYAML(t, warpConfigYAML("  enabled: true\n  rotate_max: 2\n  settle: 1s\n"))

	cfg, err := loadYAML(path)
	if err != nil {
		t.Fatalf("loadYAML: %v", err)
	}
	if !cfg.WarpOpencode.Enabled || cfg.WarpOpencode.RotateMax != 2 || cfg.WarpOpencode.Settle != time.Second {
		t.Fatalf("WarpOpencode = %#v, want the overrides applied", cfg.WarpOpencode)
	}
}

func TestLoadYAMLWarpRejectsBadValues(t *testing.T) {
	cases := map[string]string{
		"bad proxy":         "  proxy: not-a-url\n",
		"proxy no port":     "  proxy: http://127.0.0.1\n",
		"negative max":      "  rotate_max: -1\n",
		"zero window":       "  rotate_window: 0s\n",
		"zero attempts":     "  verify_attempts: 0\n",
		"bad rotate window": "  rotate_window: nonsense\n",
	}
	for name, block := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeTempYAML(t, warpConfigYAML(block))
			if _, err := loadYAML(path); err == nil {
				t.Fatalf("loadYAML accepted %q", block)
			}
		})
	}
}
