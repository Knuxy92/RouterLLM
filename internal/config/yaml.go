package config

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"routerllm/internal/alysis"
	"routerllm/internal/cline"
	"routerllm/internal/codex"
	"routerllm/internal/kilo"
	"routerllm/internal/model"
	"routerllm/internal/opencode"
	"routerllm/internal/relay"
	"routerllm/internal/settings"
	"routerllm/internal/warp"
	"routerllm/internal/workbuddy"

	"gopkg.in/yaml.v3"
)

type stringOrList []string

func (s *stringOrList) UnmarshalYAML(value *yaml.Node) error {
	var single string
	if err := value.Decode(&single); err == nil {
		*s = []string{single}
		return nil
	}
	return value.Decode((*[]string)(s))
}

type yamlConfig struct {
	Port                     string         `yaml:"port,omitempty"`
	Cooldown                 string         `yaml:"cooldown,omitempty"`
	ForceStream              bool           `yaml:"force_stream,omitempty"`
	DedupeTools              bool           `yaml:"dedupe_tools,omitempty"`
	ClampToolSchemas         bool           `yaml:"clamp_tool_schemas,omitempty"`
	ToolSchemaMaxDepth       int            `yaml:"tool_schema_max_depth,omitempty"`
	ForwardClientHeaders     *bool          `yaml:"forward_client_headers,omitempty"`
	AllowClientHeaders       []string       `yaml:"allow_client_headers,omitempty"`
	SystemPromptFile         string         `yaml:"system_prompt_file,omitempty"`
	OpencodeSystemPromptFile string         `yaml:"system_prompt_file_opencode,omitempty"`
	WarpOpencode             *yamlWarp      `yaml:"warp_opencode,omitempty"`
	Settings                 yamlSettings   `yaml:"settings,omitempty"`
	Providers                []yamlProvider `yaml:"providers"`
	Routes                   []model.Rule   `yaml:"routes,omitempty"`
}

// yamlWarp is the warp_opencode block. Every field is a pointer so an absent
// key keeps the built-in default instead of decoding to the zero value — the
// block is optional and a partially written one must not silently disable a
// rotation.
type yamlWarp struct {
	Enabled        *bool   `yaml:"enabled,omitempty"`
	Proxy          *string `yaml:"proxy,omitempty"`
	WarpBin        *string `yaml:"warp_bin,omitempty"`
	RotateOnLimit  *bool   `yaml:"rotate_on_limit,omitempty"`
	RotateMax      *int    `yaml:"rotate_max,omitempty"`
	RotateWindow   *string `yaml:"rotate_window,omitempty"`
	Settle         *string `yaml:"settle,omitempty"`
	VerifyAttempts *int    `yaml:"verify_attempts,omitempty"`
	VerifyURL      *string `yaml:"verify_url,omitempty"`
}

const (
	warpDefaultProxy          = "http://127.0.0.1:40000"
	warpDefaultBin            = "warp-cli"
	warpDefaultRotateMax      = 0
	warpDefaultRotateWindow   = 30 * time.Minute
	warpDefaultSettle         = 4 * time.Second
	warpDefaultVerifyAttempts = 3
	warpDefaultVerifyURL      = "https://www.cloudflare.com/cdn-cgi/trace"
)

// yamlSettings starts from settings.Default so an absent key keeps its built-in
// value. Decoding into a pre-seeded struct is what makes the block optional:
// only the keys the file actually names are overwritten.
type yamlSettings struct {
	settings.Settings `yaml:",inline"`

	// present records that the file carried a settings block at all. Without it
	// an absent block would decode to the zero struct and fail validation on
	// every limit being 0.
	present bool
}

func (s *yamlSettings) UnmarshalYAML(value *yaml.Node) error {
	seeded := yamlSettings{Settings: settings.Default(), present: true}
	type plain yamlSettings
	if err := value.Decode((*plain)(&seeded)); err != nil {
		return err
	}
	seeded.Normalize()
	*s = seeded

	return nil
}

// resolved returns the settings to apply: the parsed block, or the built-in
// defaults when the file had none.
func (s yamlSettings) resolved() settings.Settings {
	if !s.present {
		return settings.Default()
	}

	return s.Settings
}

type yamlProvider struct {
	Name           string            `yaml:"name"`
	Style          string            `yaml:"style,omitempty"`
	BaseURL        string            `yaml:"base_url,omitempty"`
	APIKey         stringOrList      `yaml:"api_key,omitempty"`
	Headers        map[string]string `yaml:"headers,omitempty"`
	AuthMode       string            `yaml:"auth_mode,omitempty"`
	OpencodeAuth   string            `yaml:"opencode_auth,omitempty"`
	Share          string            `yaml:"share,omitempty"`
	Query          string            `yaml:"query,omitempty"`
	ReasoningStyle string            `yaml:"reasoning_style,omitempty"`
	Disabled       bool              `yaml:"disabled,omitempty"`
}

func LoadFile(path string) (*Config, error) {
	return loadYAML(path)
}

const (
	defaultPort     = "1765"
	defaultCooldown = 60 * time.Second

	// DefaultToolSchemaMaxDepth is the depth budget applied to outbound tool
	// schemas when clamp_tool_schemas is on and tool_schema_max_depth is unset.
	// It matches the proxy-side default and stays below the gateways' own limit
	// of 10 because the counters disagree at the edges.
	DefaultToolSchemaMaxDepth = 8
)

func loadYAML(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	return parseBytesAt(data, path)
}

// ParseBytes decodes an in-memory config document. Callers that need the
// content hash of exactly what was parsed read the file once and use this. A
// relative system_prompt_file resolves against the directory of the served
// config file (ROUTERLLM_CONFIG_FILE), matching LoadFile.
func ParseBytes(data []byte) (*Config, error) {
	return parseBytesAt(data, ConfigPath())
}

// ValidateBytes parses a document exactly like LoadFile does, resolving
// referenced files (system prompt, account stores) against the served config
// path. The admin editor rejects a mutation with this before the bytes reach
// disk, so a rejected edit can never leave an unloadable file behind.
func ValidateBytes(data []byte) error {
	_, err := parseBytesAt(data, ConfigPath())

	return err
}

func parseBytesAt(data []byte, configPath string) (*Config, error) {
	var yc yamlConfig
	if err := yaml.Unmarshal(data, &yc); err != nil {
		return nil, err
	}

	return yamlToConfig(&yc, configPath)
}

func yamlToConfig(yc *yamlConfig, configPath string) (*Config, error) {
	if err := validateConfig(yc); err != nil {
		return nil, err
	}

	port := yc.Port
	if port == "" {
		port = defaultPort
	}

	cooldown := defaultCooldown
	if yc.Cooldown != "" {
		d, err := time.ParseDuration(yc.Cooldown)
		if err != nil {
			return nil, fmt.Errorf("invalid cooldown %q: %w", yc.Cooldown, err)
		}
		cooldown = d
	}

	systemPrompt, err := loadSystemPrompt(yc.SystemPromptFile, configPath, "system_prompt_file")
	if err != nil {
		return nil, err
	}

	opencodeSystemPrompt, err := loadSystemPrompt(yc.OpencodeSystemPromptFile, configPath, "system_prompt_file_opencode")
	if err != nil {
		return nil, err
	}

	var providers []ProviderConfig
	for _, yp := range yc.Providers {
		if yp.AuthMode == "" {
			yp.AuthMode = "bearer"
		}
		if yp.ReasoningStyle == "" {
			yp.ReasoningStyle = "openai"
		}
		if yp.OpencodeAuth == "" {
			yp.OpencodeAuth = "login"
		}

		keys := expandKeys(yp.APIKey)
		if !yp.Disabled && len(keys) == 0 && yp.OpencodeAuth != "anonymous" {
			storeKeys, path, ok, err := accountStyleKeys(yp.Style)
			if err != nil {
				return nil, fmt.Errorf("provider %q: %w", yp.Name, err)
			}
			if ok {
				if len(storeKeys) == 0 {
					if yp.Style == "opencode" && yp.OpencodeAuth == "bolt" {
						// Bolt without accounts is anonymous-only until a login
						// adds one; that is a warning, not a startup failure.
						log.Printf("provider %q: opencode_auth bolt with no opencode accounts in %s — running anonymous-only until `routerllm --opencode-login` adds an account", yp.Name, path)
					} else {
						return nil, fmt.Errorf("provider %q: no %s accounts found in %s — run `routerllm --%s-login`", yp.Name, yp.Style, path, yp.Style)
					}
				} else {
					keys = storeKeys
				}
			}
		}

		p := ProviderConfig{
			Name:           yp.Name,
			BaseURL:        strings.TrimRight(yp.BaseURL, "/"),
			Style:          yp.Style,
			AuthMode:       yp.AuthMode,
			OpencodeAuth:   yp.OpencodeAuth,
			ShareKeys:      yp.Share,
			Query:          yp.Query,
			ReasoningStyle: yp.ReasoningStyle,
			Headers:        yp.Headers,
			Keys:           keys,
			Disabled:       yp.Disabled,
		}

		if p.Headers == nil {
			p.Headers = make(map[string]string)
		}
		providers = append(providers, p)
	}

	client := &http.Client{Transport: newTransport(yc.Settings.resolved().Transport)}
	forwardClientHeaders := true
	if yc.ForwardClientHeaders != nil {
		forwardClientHeaders = *yc.ForwardClientHeaders
	}

	toolSchemaMaxDepth := yc.ToolSchemaMaxDepth
	if toolSchemaMaxDepth <= 0 {
		toolSchemaMaxDepth = DefaultToolSchemaMaxDepth
	}

	warpCfg, err := resolveWarp(yc.WarpOpencode)
	if err != nil {
		return nil, err
	}

	cfg := &Config{
		Port:                 port,
		Cooldown:             cooldown,
		ForceStream:          yc.ForceStream,
		DedupeTools:          yc.DedupeTools,
		ClampToolSchemas:     yc.ClampToolSchemas,
		ToolSchemaMaxDepth:   toolSchemaMaxDepth,
		ForwardClientHeaders: forwardClientHeaders,
		AllowClientHeaders:   yc.AllowClientHeaders,
		SystemPrompt:         systemPrompt,
		OpencodeSystemPrompt: opencodeSystemPrompt,
		WarpOpencode:         warpCfg,
		Settings:             yc.Settings.resolved(),
		Providers:            providers,
		Client:               client,
		Routes:               yc.Routes,
	}

	// The legacy top-level tool_schema_max_depth predates the settings block and
	// still wins when it is set, so an existing config keeps its behaviour.
	if yc.ToolSchemaMaxDepth > 0 {
		cfg.Settings.Limits.SchemaMaxDepth = yc.ToolSchemaMaxDepth
	}

	return cfg, nil
}

// resolveWarp turns the optional warp_opencode block into a resolved config,
// filling every unset key from the built-in default. A nil block yields nil so
// the proxy can tell "not configured" from "configured but disabled".
func resolveWarp(yw *yamlWarp) (*warp.Config, error) {
	if yw == nil {
		return nil, nil
	}

	cfg := &warp.Config{
		Proxy:          warpDefaultProxy,
		WarpBin:        warpDefaultBin,
		RotateOnLimit:  true,
		RotateMax:      warpDefaultRotateMax,
		RotateWindow:   warpDefaultRotateWindow,
		Settle:         warpDefaultSettle,
		VerifyAttempts: warpDefaultVerifyAttempts,
		VerifyURL:      warpDefaultVerifyURL,
	}

	if yw.Enabled != nil {
		cfg.Enabled = *yw.Enabled
	}
	if yw.Proxy != nil {
		cfg.Proxy = strings.TrimRight(strings.TrimSpace(*yw.Proxy), "/")
	}
	if yw.WarpBin != nil {
		cfg.WarpBin = strings.TrimSpace(*yw.WarpBin)
	}
	if yw.RotateOnLimit != nil {
		cfg.RotateOnLimit = *yw.RotateOnLimit
	}
	if yw.RotateMax != nil {
		cfg.RotateMax = *yw.RotateMax
	}
	if yw.RotateWindow != nil {
		d, err := time.ParseDuration(*yw.RotateWindow)
		if err != nil {
			return nil, fmt.Errorf("invalid warp_opencode.rotate_window %q: %w", *yw.RotateWindow, err)
		}
		cfg.RotateWindow = d
	}
	if yw.Settle != nil {
		d, err := time.ParseDuration(*yw.Settle)
		if err != nil {
			return nil, fmt.Errorf("invalid warp_opencode.settle %q: %w", *yw.Settle, err)
		}
		cfg.Settle = d
	}
	if yw.VerifyAttempts != nil {
		cfg.VerifyAttempts = *yw.VerifyAttempts
	}
	if yw.VerifyURL != nil {
		cfg.VerifyURL = strings.TrimSpace(*yw.VerifyURL)
	}

	if err := validateWarp(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

func validateWarp(cfg *warp.Config) error {
	if cfg.Proxy == "" {
		return errors.New("warp_opencode.proxy is required")
	}

	parsed, err := url.Parse(cfg.Proxy)
	if err != nil {
		return fmt.Errorf("warp_opencode.proxy %q is not a URL: %w", cfg.Proxy, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("warp_opencode.proxy %q must use the http or https scheme", cfg.Proxy)
	}
	if parsed.Host == "" || parsed.Port() == "" {
		return fmt.Errorf("warp_opencode.proxy %q must carry a host and a port", cfg.Proxy)
	}

	if cfg.WarpBin == "" {
		return errors.New("warp_opencode.warp_bin must not be empty")
	}
	if cfg.RotateMax < 0 {
		return fmt.Errorf("warp_opencode.rotate_max must not be negative, got %d", cfg.RotateMax)
	}
	if cfg.RotateWindow <= 0 {
		return fmt.Errorf("warp_opencode.rotate_window must be positive, got %s", cfg.RotateWindow)
	}
	if cfg.Settle < 0 {
		return fmt.Errorf("warp_opencode.settle must not be negative, got %s", cfg.Settle)
	}
	// A settle beyond this eats the whole 45s rotation attempt budget before
	// the verify probe can run, so every rotation would fail transiently.
	if cfg.Settle > 30*time.Second {
		return fmt.Errorf("warp_opencode.settle must not exceed 30s, got %s", cfg.Settle)
	}
	if cfg.VerifyAttempts < 1 {
		return fmt.Errorf("warp_opencode.verify_attempts must be at least 1, got %d", cfg.VerifyAttempts)
	}

	verify, err := url.Parse(cfg.VerifyURL)
	if err != nil || verify.Scheme == "" || verify.Host == "" {
		return fmt.Errorf("warp_opencode.verify_url %q is not an absolute URL", cfg.VerifyURL)
	}

	// The egress proxy only matters behind the Bun relay: the gateway scores
	// the TLS stack, so a Go-issued request is rejected before the IP is even
	// considered. Enabling the block without the relay would rotate an address
	// nothing uses.
	if cfg.Enabled && !relay.Enabled() {
		return errors.New("warp_opencode.enabled requires OPENCODE_TLS_RELAY=1 — opencode egress only leaves through the Bun relay, so a rotated address on the Go client would never reach the gateway")
	}

	return nil
}

func loadSystemPrompt(path, configPath, key string) (string, error) {
	if path == "" {
		return "", nil
	}

	resolved := path
	if !filepath.IsAbs(resolved) && configPath != "" {
		resolved = filepath.Join(filepath.Dir(configPath), resolved)
	}

	data, err := os.ReadFile(resolved)
	if err != nil {
		return "", fmt.Errorf("failed to read %s %q: %w", key, path, err)
	}

	return strings.TrimSpace(string(data)), nil
}

func validateConfig(yc *yamlConfig) error {
	if err := validatePort(yc.Port); err != nil {
		return err
	}

	if err := yc.Settings.resolved().Validate(); err != nil {
		return err
	}

	if len(yc.Providers) == 0 {
		return fmt.Errorf("at least one provider is required")
	}

	seenProviders := make(map[string]string, len(yc.Providers))
	for i, yp := range yc.Providers {
		if err := validateProvider(yp, i, seenProviders); err != nil {
			return err
		}
	}

	if len(yc.Routes) == 0 {
		return fmt.Errorf("at least one route is required")
	}

	seenModels := make(map[string]bool, len(yc.Routes))
	for _, rule := range yc.Routes {
		if rule.ModelID == "" {
			return fmt.Errorf("route has empty model name")
		}
		if seenModels[rule.ModelID] {
			return fmt.Errorf("duplicate route model_id %q", rule.ModelID)
		}
		seenModels[rule.ModelID] = true

		if len(rule.Routes) == 0 {
			return fmt.Errorf("route %q has no upstream routes", rule.ModelID)
		}
		for _, spec := range rule.Routes {
			if spec.Provider == "" {
				return fmt.Errorf("route %q has a spec with empty provider", rule.ModelID)
			}
			if _, ok := seenProviders[spec.Provider]; !ok {
				return fmt.Errorf("route %q references unknown provider %q", rule.ModelID, spec.Provider)
			}
			if spec.Model == "" {
				return fmt.Errorf("route %q provider %q has empty upstream model", rule.ModelID, spec.Provider)
			}

			switch spec.StyleCall {
			case "chat", "responses", "messages", "":
			default:
				return fmt.Errorf("route %q provider %q: unsupported stylecall %q (must be chat, responses, or messages)", rule.ModelID, spec.Provider, spec.StyleCall)
			}

			if spec.StyleCall != "" {
				style := seenProviders[spec.Provider]
				if style == "google" || style == "cline" {
					return fmt.Errorf("route %q provider %q: stylecall is not supported on %s-style providers", rule.ModelID, spec.Provider, style)
				}
			}
		}
	}

	return nil
}

func validateProvider(yp yamlProvider, index int, seen map[string]string) error {
	if yp.Name == "" {
		return fmt.Errorf("provider at index %d has empty name", index)
	}
	if _, ok := seen[yp.Name]; ok {
		return fmt.Errorf("duplicate provider name %q", yp.Name)
	}
	seen[yp.Name] = yp.Style

	if yp.BaseURL == "" {
		return fmt.Errorf("provider %q has empty base_url", yp.Name)
	}

	switch yp.Style {
	case "openai", "anthropic", "cline", "google", "alysis", "codex", "opencode", "workbuddy", "kilo":
	case "":
		return fmt.Errorf("provider %q: style is required (openai, anthropic, cline, google, alysis, codex, opencode, workbuddy, or kilo)", yp.Name)
	default:
		return fmt.Errorf("provider %q: unsupported style %q (must be openai, anthropic, cline, google, alysis, codex, opencode, workbuddy, or kilo)", yp.Name, yp.Style)
	}

	switch yp.AuthMode {
	case "bearer", "x-api-key", "both", "none", "":
	default:
		return fmt.Errorf("provider %q: unsupported auth_mode %q (must be bearer, x-api-key, both, or none)", yp.Name, yp.AuthMode)
	}

	if yp.Style == "kilo" && yp.AuthMode == "none" {
		return fmt.Errorf("provider %q: style kilo always authenticates (the Kilo gateway rejects keyless requests) — remove auth_mode: none", yp.Name)
	}

	switch yp.OpencodeAuth {
	case "", "login", "anonymous", "bolt":
	default:
		return fmt.Errorf("provider %q: unsupported opencode_auth %q (must be login, anonymous, or bolt)", yp.Name, yp.OpencodeAuth)
	}
	if yp.Style != "opencode" && yp.OpencodeAuth != "" && yp.OpencodeAuth != "login" {
		return fmt.Errorf("provider %q: opencode_auth %q only applies to style opencode", yp.Name, yp.OpencodeAuth)
	}
	if yp.Style == "opencode" && (yp.OpencodeAuth == "anonymous" || yp.OpencodeAuth == "bolt") && !relay.Enabled() {
		return fmt.Errorf("provider %q: opencode_auth %q requires OPENCODE_TLS_RELAY=1 (anonymous requests are only accepted over the Bun TLS relay)", yp.Name, yp.OpencodeAuth)
	}

	switch yp.ReasoningStyle {
	case "openai", "openrouter", "qwen", "raw", "":
	default:
		return fmt.Errorf("provider %q: unsupported reasoning_style %q (must be openai, openrouter, qwen, or raw)", yp.Name, yp.ReasoningStyle)
	}

	if len(yp.APIKey) == 0 && !isAccountStyle(yp.Style) && !yp.Disabled && yp.AuthMode != "none" {
		return fmt.Errorf("provider %q: api_key is required", yp.Name)
	}

	if !yp.Disabled {
		keys := expandKeys(yp.APIKey)
		for _, k := range keys {
			if strings.HasPrefix(k, "${") && strings.HasSuffix(k, "}") {
				return fmt.Errorf("provider %q: environment variable %s is not set", yp.Name, k)
			}
		}
		if len(keys) == 0 && !isAccountStyle(yp.Style) && yp.AuthMode != "none" {
			return fmt.Errorf("provider %q: api_key expanded to zero keys (is the environment variable empty?)", yp.Name)
		}
	}

	return nil
}

// isAccountStyle reports styles whose credentials come from a login-managed
// account store instead of api_key.
func isAccountStyle(style string) bool {
	return style == "cline" || style == "alysis" || style == "codex" || style == "opencode" || style == "workbuddy" || style == "kilo"
}

// accountStyleKeys loads the credentials of an account-backed style's store,
// returning the store path for error messages. ok is false when the style has
// no account store.
func accountStyleKeys(style string) (keys []string, path string, ok bool, err error) {
	switch style {
	case "cline":
		store, err := cline.LoadAccountStore(cline.DefaultAccountsPath())
		if err != nil {
			return nil, "", true, err
		}
		return store.RefreshTokens(), store.Path(), true, nil
	case "alysis":
		store, err := alysis.LoadAccountStore(alysis.DefaultAccountsPath())
		if err != nil {
			return nil, "", true, err
		}
		return store.GatewayKeys(), store.Path(), true, nil
	case "codex":
		store, err := codex.LoadAccountStore(codex.DefaultAccountsPath())
		if err != nil {
			return nil, "", true, err
		}
		return store.RefreshTokens(), store.Path(), true, nil
	case "opencode":
		store, err := opencode.LoadAccountStore(opencode.DefaultAccountsPath())
		if err != nil {
			return nil, "", true, err
		}
		return store.RefreshTokens(), store.Path(), true, nil
	case "kilo":
		store, err := kilo.LoadAccountStore(kilo.DefaultAccountsPath())
		if err != nil {
			return nil, "", true, err
		}
		return store.GatewayKeys(), store.Path(), true, nil
	case "workbuddy":
		store, err := workbuddy.LoadAccountStore(workbuddy.DefaultAccountsPath())
		if err != nil {
			return nil, "", true, err
		}
		return store.RefreshTokens(), store.Path(), true, nil
	}
	return nil, "", false, nil
}

func expandKeys(raw []string) []string {
	var out []string
	for _, s := range raw {
		keys := resolveEnv(s)
		out = append(out, keys...)
	}

	return out
}

func resolveEnv(s string) []string {
	if strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") {
		key := s[2 : len(s)-1]
		if v, ok := os.LookupEnv(key); ok {
			return splitList(v)
		}
	}

	return []string{s}
}
