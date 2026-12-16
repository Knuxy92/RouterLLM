package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"

	"routerllm/internal/admin"
	"routerllm/internal/config"
	"routerllm/internal/handlers"
	"routerllm/internal/provider"
	"routerllm/internal/relay"
	"routerllm/internal/routers"
	"routerllm/internal/services"
	"routerllm/internal/settings"
	"routerllm/internal/telemetry"
	"routerllm/internal/util"
	"routerllm/internal/warp"
)

func main() {
	_ = util.LoadDotenv(".env")
	// opencode tls relay children (when OPENCODE_TLS_RELAY=1) must not
	// outlive the proxy. NOTE: log.Fatalf skips defers — a relay child can
	// survive a fatal startup error; the next Ensure spawns a fresh child.
	defer relay.Default().Stop()

	if len(os.Args) > 1 && os.Args[1] == "--cline-login" {
		if err := runClineLogin(); err != nil {
			log.Fatalf("cline login failed: %v", err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "--alysis-login" {
		if err := runAlysisLogin(); err != nil {
			log.Fatalf("alysis login failed: %v", err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "--codex-login" {
		if err := runCodexLogin(); err != nil {
			log.Fatalf("codex login failed: %v", err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "--opencode-login" {
		if err := runOpencodeLogin(); err != nil {
			log.Fatalf("opencode login failed: %v", err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "--workbuddy-login" {
		if err := runWorkbuddyLogin(); err != nil {
			log.Fatalf("workbuddy login failed: %v", err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "--kilo-login" {
		if err := runKiloLogin(); err != nil {
			log.Fatalf("kilo login failed: %v", err)
		}
		return
	}

	var operationalOut io.Writer = os.Stdout
	var logFile *os.File
	if lf := os.Getenv("ROUTERLLM_LOG_FILE"); lf != "" {
		f, err := os.OpenFile(lf, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			log.Fatalf("failed to open log file %s: %v", lf, err)
		}
		defer f.Close()
		logFile = f
		operationalOut = io.MultiWriter(os.Stdout, f)
	}
	log.SetOutput(operationalOut)
	logger := log.New(operationalOut, "", log.LstdFlags)
	cfg := config.Load()

	if cfg == nil {
		if logFile != nil {
			logger.Fatal("failed to load routerllm.yaml — see log file for details")
		}
		logger.Fatal("failed to load routerllm.yaml — see the `config error` line above")
	}

	if len(cfg.Providers) == 0 {
		logger.Fatal("no providers configured — add at least one provider to routerllm.yaml")
	}

	serverLimits := settings.Current().Server

	debug := os.Getenv("ROUTERLLM_DEBUG") == "true"
	advancedDebug := os.Getenv("ROUTERLLM_DEBUG_ADVANCED") == "true"
	registry := provider.NewRegistry(cfg.Providers, cfg.Routes, cfg.Cooldown)
	proxy := services.NewProxy(registry, cfg.Client, logger, debug, advancedDebug, cfg.ForceStream, cfg.ForwardClientHeaders, cfg.AllowClientHeaders, cfg.SystemPrompt)
	proxy.SetOpencodeSystemPrompt(cfg.OpencodeSystemPrompt)
	proxy.SetRelayRecycler(relay.Default())
	proxy.SetDedupeTools(cfg.DedupeTools)
	proxy.SetClampToolSchemas(cfg.ClampToolSchemas, cfg.ToolSchemaMaxDepth)

	var warpMgr *warp.Manager
	if cfg.WarpOpencode != nil && cfg.WarpOpencode.Enabled {
		warpMgr = warp.New(*cfg.WarpOpencode, logger.Printf)
		if err := warpMgr.Ensure(context.Background()); err != nil {
			logger.Fatalf("warp_opencode: %v", err)
		}
		proxy.SetWarp(warpMgr)
		defer warpMgr.Stop()
	}

	logRegistry(logger, registry)
	logger.Printf("loaded %d provider(s) (%d active), %d model(s), debug=%t, advanced_debug=%t, log_file=%t", registry.TotalProviders(), registry.ActiveProviders(), len(registry.AllModels()), debug, advancedDebug, logFile != nil)

	h := handlers.New(proxy)
	var auditLogger *log.Logger
	if advancedDebug && logFile != nil {
		auditLogger = log.New(logFile, "", log.LstdFlags)
	}
	reloadTracker := admin.NewReloadTracker()
	configPath := config.ConfigPath()

	telePath := os.Getenv("ROUTERLLM_TELEMETRY_FILE")
	if telePath == "" {
		telePath = telemetry.DefaultPath(configPath)
	}
	teleStore, err := telemetry.NewStore(telePath)
	if err != nil {
		logger.Printf("telemetry store unavailable (%v) — falling back to in-memory", err)
		teleStore = telemetry.NewMemStore()
	}
	proxy.SetTelemetry(teleStore)

	applyConfig := func(next *config.Config) error {
		// WARP first: a failed Ensure must reject the config before the relay
		// stops its old children or the registry swaps.
		if next.WarpOpencode != nil && next.WarpOpencode.Enabled {
			if warpMgr == nil || warpMgr.Config() != *next.WarpOpencode {
				candidate := warp.New(*next.WarpOpencode, logger.Printf)
				if err := candidate.Ensure(context.Background()); err != nil {
					return fmt.Errorf("warp_opencode: %w", err)
				}
				proxy.SetWarp(candidate)
				if warpMgr != nil {
					warpMgr.Stop()
				}
				warpMgr = candidate
			}
		} else {
			proxy.SetWarp(nil)
			if warpMgr != nil {
				warpMgr.Stop()
				warpMgr = nil
			}
		}

		config.ApplyOpencodeRelay(next)
		reloaded := provider.Rebuild(next.Providers, next.Routes, next.Cooldown, proxy.Registry())
		proxy.Apply(reloaded, next.SystemPrompt)
		proxy.SetOpencodeSystemPrompt(next.OpencodeSystemPrompt)
		proxy.ApplySettings(next.ForceStream, next.ForwardClientHeaders, next.AllowClientHeaders)
		proxy.SetDedupeTools(next.DedupeTools)
		proxy.SetClampToolSchemas(next.ClampToolSchemas, next.ToolSchemaMaxDepth)
		logRegistry(logger, reloaded)
		reloadTracker.RecordSuccess()
		logger.Printf("config reloaded: %d provider(s) (%d active), %d model(s)", reloaded.TotalProviders(), reloaded.ActiveProviders(), len(reloaded.AllModels()))

		return nil
	}

	reloader := config.NewReloader(configPath, config.Hash(configPath), logger, applyConfig, reloadTracker.RecordFailure)

	adminDeps := admin.Deps{
		Registry:  proxy.Registry,
		Editor:    admin.NewEditor(configPath),
		Sessions:  admin.NewSessionStore(func() string { return os.Getenv("ROUTERLLM_ADMIN_TOKEN") }),
		Reloads:   reloadTracker,
		Telemetry: teleStore,
		StartedAt: time.Now(),
		Reload:    reloader.Reload,
		Quota:     proxy.Quota,
		Models:    proxy.ListProviderModels,
		Warp:      proxy.WarpStatus,
		Test: func(r *http.Request, req services.TestRequest) *services.TestResult {
			return proxy.RunTest(r.Context(), req)
		},
	}

	// When the TLS admin port is set, the console exists only on that HTTPS
	// listener — serving it over plain HTTP on the main port would undo the
	// encryption. Default: console on the main port as before.
	var mountAdmin func(chi.Router)
	var adminTLS *http.Server
	if port := os.Getenv("ROUTERLLM_ADMIN_TLS_PORT"); port != "" {
		certPath := os.Getenv("ROUTERLLM_ADMIN_TLS_CERT")
		keyPath := os.Getenv("ROUTERLLM_ADMIN_TLS_KEY")
		if certPath == "" || keyPath == "" {
			dir := filepath.Dir(configPath)
			if certPath == "" {
				certPath = filepath.Join(dir, "admin-tls.crt")
			}
			if keyPath == "" {
				keyPath = filepath.Join(dir, "admin-tls.key")
			}
		}
		cert, err := admin.EnsureCertificate(certPath, keyPath)
		if err != nil {
			logger.Fatalf("admin TLS certificate: %v", err)
		}

		adminMux := chi.NewRouter()
		admin.Mount(adminMux, adminDeps)
		admin.MountUI(adminMux)
		adminTLS = &http.Server{
			Addr:              ":" + port,
			Handler:           adminMux,
			TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
			ReadHeaderTimeout: serverLimits.ReadHeaderTimeout,
			IdleTimeout:       serverLimits.IdleTimeout,
		}
		go func() {
			logger.Printf("admin console (TLS) on :%s — cert %s, key %s", port, certPath, keyPath)
			if err := adminTLS.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
				logger.Fatal(err)
			}
		}()
	} else {
		mountAdmin = func(r chi.Router) {
			admin.Mount(r, adminDeps)
			admin.MountUI(r)
		}
	}

	if os.Getenv("AUTHTOKEN") == "" {
		logger.Printf("v1 auth is disabled (AUTHTOKEN unset) — /v1 write endpoints accept anyone")
	}

	handler := routers.New(h, auditLogger, func() string { return os.Getenv("AUTHTOKEN") }, mountAdmin)

	watchCtx, stopWatcher := context.WithCancel(context.Background())
	defer stopWatcher()
	go reloader.Watch(watchCtx)

	go func() {
		ticker := time.NewTicker(serverLimits.MetricsPruneInterval)
		defer ticker.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
				teleStore.Metrics().Prune()
			}
		}
	}()

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           handler,
		ReadHeaderTimeout: serverLimits.ReadHeaderTimeout,
		IdleTimeout:       serverLimits.IdleTimeout,
	}

	go func() {
		logger.Printf("listening on :%s", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal(err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	// Account-file writes are best-effort while running; retry them before the
	// drain, so even a shutdown that ends in Fatal cannot lose a rotated
	// refresh token and force a re-login at the next start.
	proxy.FlushAccounts()
	logger.Println("shutting down server...")

	ctx, cancel := context.WithTimeout(context.Background(), serverLimits.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logger.Fatal("server forced to shutdown:", err)
	}
	if adminTLS != nil {
		if err := adminTLS.Shutdown(ctx); err != nil {
			logger.Fatal("admin TLS server forced to shutdown:", err)
		}
	}
	// Requests draining during shutdown may have rotated tokens since the
	// first pass.
	proxy.FlushAccounts()
	if err := teleStore.Close(); err != nil {
		logger.Printf("telemetry close failed: %v", err)
	}
	logger.Println("server stopped")
}

func logRegistry(logger *log.Logger, reg *provider.Registry) {
	for _, skipped := range reg.SkippedRoutes() {
		logger.Printf("route skipped: %s", skipped)
	}
}
