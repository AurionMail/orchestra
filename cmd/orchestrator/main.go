package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"aurion-orchestrator/internal/assets"
	"aurion-orchestrator/internal/config"
	"aurion-orchestrator/internal/proxy"
	"aurion-orchestrator/internal/runner"
)

func main() {
	envPathFlag := flag.String("env", ".env", "Path to the central .env configuration file")
	flag.Parse()

	mode := "all"
	if flag.NArg() > 0 {
		mode = flag.Arg(0)
	}

	if mode != "all" && mode != "extract" && mode != "launch" {
		log.Fatalf("[main] Unknown command %q. Usage: %s [-env path] [extract|launch]", mode, os.Args[0])
	}

	log.Println("==================================================")
	log.Printf("   Starting Aurion Orchestrator (mode: %s)      ", mode)
	log.Println("==================================================")

	// 1. Load Central Configuration
	cfg, err := config.Load(*envPathFlag)
	if err != nil {
		log.Fatalf("[main] Configuration error: %v", err)
	}
	log.Printf("[main] Config loaded. Domain: %s, DataDir: %s, ProxyPort: %s", cfg.Domain, cfg.DataDir, cfg.Port)

	// 2. Initialize Runner / Process Manager
	mngr, err := runner.NewManager(cfg.DataDir)
	if err != nil {
		log.Fatalf("[main] Failed to initialize process manager: %v", err)
	}

	// Step 1 : Extraction + Migrations + Configs
	if mode == "all" || mode == "extract" {
		if err := runExtractAndMigrate(mngr, cfg); err != nil {
			log.Fatalf("[main] Extract/Migrate phase failed: %v", err)
		}
		if mode == "extract" {
			log.Println("[main] Extraction and migrations completed cleanly.")
			return
		}
		// Libère immédiatement la mémoire allouée par l'extraction avant de lancer les processus
		debug.FreeOSMemory()
	}

	// Step 2 : services + Reverse Proxy
	runLaunch(mngr, cfg)
}

func runExtractAndMigrate(mngr *runner.Manager, cfg *config.Config) error {
	// 1. Unpack Embedded Assets (streaming, sans charger les gros fichiers en RAM)
	if err := mngr.ExtractEmbeddedFS(assets.RuntimeFS, "assets"); err != nil {
		return fmt.Errorf("failed to extract runtime assets: %w", err)
	}

	// 2. Extract Webmail (streaming depuis embed.FS)
	webmailDir := filepath.Join(mngr.GetRuntimePath("apps"), "webmail")
	if err := config.EnsureWebmailExtracted(webmailDir); err != nil {
		return fmt.Errorf("failed to extract webmail tar: %w", err)
	}

	// 3. Generate Hydra YAML config & run Hydra migrations
	hydraYamlPath := filepath.Join(mngr.GetRuntimePath(""), "hydra.yml")
	if err := cfg.WriteHydraConfigFile(hydraYamlPath); err != nil {
		return fmt.Errorf("failed to write hydra.yml: %w", err)
	}

	hydraBin := mngr.GetRuntimePath("hydra")
	if err := config.EnsureHydraMigrated(hydraBin, hydraYamlPath, cfg.DataDir); err != nil {
		return fmt.Errorf("failed to run Hydra migrations: %w", err)
	}

	// 4. Run Core-API migrations
	if err := config.EnsureCoreAPIMigrated(cfg.DataDir, mngr.GetRuntimePath(""), cfg.GetCoreAPIDSN()); err != nil {
		return fmt.Errorf("failed to run Core-API migrations: %w", err)
	}

	// 5. Extract CryptPad & setup configs
	cryptpadDir := filepath.Join(mngr.GetRuntimePath("apps"), "cryptpad")
	if err := config.EnsureCryptpadExtracted(cryptpadDir, filepath.Join(cfg.DataDir, "storage", "cryptpad")); err != nil {
		return fmt.Errorf("failed to extract CryptPad zip: %w", err)
	}

	if err := cfg.SetupCryptpadConfigs(cryptpadDir); err != nil {
		return fmt.Errorf("failed to setup CryptPad configs: %w", err)
	}

	return nil
}

func runLaunch(mngr *runner.Manager, cfg *config.Config) {
	// 1. Initialize Internal Reverse Proxy
	revProxy, err := proxy.NewProxy(proxy.Config{
		Domain: cfg.Domain,
	}, assets.BridgeTemplatesFS)
	if err != nil {
		log.Fatalf("[main] Failed to initialize reverse proxy: %v", err)
	}

	// 2. Create Root Context with OS Signal Cancellation
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 3. Define and Launch Sub-Services
	nodeBin := mngr.GetRuntimePath("node")
	appsDir := mngr.GetRuntimePath("apps")
	hydraBin := mngr.GetRuntimePath("hydra")
	hydraYamlPath := filepath.Join(mngr.GetRuntimePath(""), "hydra.yml")
	cryptpadDir := filepath.Join(appsDir, "cryptpad")

	hydraSvc := runner.ServiceConfig{
		Name:       "hydra",
		Executable: hydraBin,
		Args:       []string{"serve", "all", "-c", hydraYamlPath},
		WorkDir:    mngr.GetRuntimePath(""),
		Env:        map[string]string{},
	}

	log.Println("[main] Starting Hydra service...")
	if err := mngr.StartService(ctx, hydraSvc); err != nil {
		log.Fatalf("[main] ERROR: Failed to start Hydra: %v", err)
	}

	go func() {
		if err := config.ConfigureHydraClients(hydraBin, cfg); err != nil {
			log.Printf("[main] ERROR: Hydra configuration failed: %v", err)
		}
		if err := config.ConfigureHydraCapitolClient(hydraBin, cfg); err != nil {
			log.Printf("[main] ERROR: Hydra Capitol client configuration failed: %v", err)
		}
	}()

	otherServices := []runner.ServiceConfig{
		{
			Name:       "core-api",
			Executable: mngr.GetRuntimePath("core-api"),
			Args:       []string{},
			WorkDir:    mngr.GetRuntimePath(""),
			Env:        cfg.GetCoreAPIEnv(),
		},
		{
			Name:       "sso",
			Executable: nodeBin,
			Args:       []string{filepath.Join(appsDir, "sso", "server.js")},
			WorkDir:    filepath.Join(appsDir, "sso"),
			Env:        cfg.GetSSOEnv(),
		},
		{
			Name:       "cryptpad",
			Executable: nodeBin,
			Args:       []string{filepath.Join(appsDir, "cryptpad", "server.js")},
			WorkDir:    cryptpadDir,
			Env:        map[string]string{},
		},
		{
			Name:       "webmail",
			Executable: nodeBin,
			Args:       []string{filepath.Join(appsDir, "webmail", "server.js")},
			WorkDir:    filepath.Join(appsDir, "webmail"),
			Env:        cfg.GetWebmailEnv(),
		},
		{
			Name:       "capitol",
			Executable: nodeBin,
			Args:       []string{filepath.Join(appsDir, "capitol", "server.js")},
			WorkDir:    filepath.Join(appsDir, "capitol"),
			Env:        cfg.GetAdminEnv(),
		},
	}

	log.Println("[main] Starting child services...")
	for _, svc := range otherServices {
		if err := mngr.StartService(ctx, svc); err != nil {
			log.Printf("[main] ERROR: Failed to start service %s: %v", svc.Name, err)
		}
	}

	// 4. Configure HTTP Reverse Proxy Server
	serverAddr := fmt.Sprintf("%s:%s", cfg.Host, cfg.Port)
	server := &http.Server{
		Addr:         serverAddr,
		Handler:      revProxy,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	// 5. Listen for OS Shutdown Signals
	shutdownSig := make(chan os.Signal, 1)
	signal.Notify(shutdownSig, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		log.Printf("[main] Reverse Proxy listening on http://%s", serverAddr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("[main] HTTP Proxy crashed: %v", err)
		}
	}()

	// Block until a signal is received
	sig := <-shutdownSig
	log.Printf("[main] Received signal %v. Initiating graceful shutdown...", sig)

	// 6. Graceful Shutdown Sequence
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("[main] Error shutting down HTTP server: %v", err)
	}

	mngr.StopAll(5 * time.Second)
	log.Println("[main] Aurion Orchestrator stopped cleanly.")
}
