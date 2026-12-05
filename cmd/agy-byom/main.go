package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"agy-byom/internal/antigravity"
	"agy-byom/internal/auth"
	"agy-byom/internal/config"
	byomplugin "agy-byom/internal/plugin"
	"agy-byom/internal/server"
	"agy-byom/internal/telemetry"
)

const version = "1.3.0"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(0)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "serve":
		err = cmdServe(args)
	case "add-provider":
		err = cmdAddProvider(args)
	case "detect-local":
		err = cmdDetectLocal(args)
	case "test-tools":
		err = cmdTestTools(args)
	case "chatgpt":
		err = cmdChatGPT(args)
	case "sync-antigravity":
		err = cmdSyncAntigravity(args)
	case "status":
		err = cmdStatus(args)
	case "doctor":
		err = cmdDoctor(args)
	case "install":
		err = cmdInstall(args)
	case "uninstall":
		err = cmdUninstall(args)
	case "install-plugin":
		err = cmdInstallPlugin(args)
	case "agy":
		err = cmdLaunchAgy(args)
	case "mcp":
		err = cmdMCP(args)
	case "hook":
		err = cmdHook(args)
	case "version", "-v", "--version":
		fmt.Printf("agy-byom v%s\n", version)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Printf(`agy-byom v%s — Local BYOM / BYOK Gateway & Studio for Google Antigravity

Usage:
  agy-byom serve [--port 24180] [--config path]      Start loopback gateway (UI: BYOM Studio plugin)
  agy-byom add-provider [flags]                      Add or update a provider & model (great for scripts/agents)
  agy-byom detect-local [--add] [--sync] [--json]    Detect local Ollama / LM Studio / vLLM / llama.cpp runtimes
  agy-byom test-tools --provider <id> [--model id]   Verify tool-calling compatibility for a provider model
  agy-byom chatgpt <login|import-codex|status|models|pool|enable|disable|reset-cooldown|use|logout>  Manage ChatGPT accounts, pool & models
  agy-byom agy [--model <alias>] [agy args...]       Launch an isolated agy CLI session routed via agy-byom
  agy-byom sync-antigravity [--remove]               Sync custom models into Antigravity (App 2.0 / IDE / CLI)
  agy-byom status                                    Show live gateway status & metrics (JSON)
  agy-byom doctor [--json]                           Verify vault security, Antigravity sync & live upstreams
  agy-byom install [--sync]                          Install background service (systemd / launchd / Windows)
  agy-byom install-plugin [--source ./plugin]        Install BYOM Studio plugin (Sidecar UI, MCP, Rules, Skill)
  agy-byom uninstall [--keep-settings] [--purge]     Remove service (--purge also deletes vault, metrics & plugin)
  agy-byom mcp                                       Run stdio MCP telemetry server for Antigravity
`, version)
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "", "Path to config.json vault")
	portFlag := fs.Int("port", 0, "Override listen port on 127.0.0.1")
	_ = fs.Parse(args)

	store, err := config.NewStore(*cfgPath)
	if err != nil {
		return err
	}

	cfg := store.Get()
	if *portFlag > 0 {
		cfg.Server.Port = *portFlag
		if err := store.Save(cfg); err != nil {
			return fmt.Errorf("apply --port %d: %w", *portFlag, err)
		}
	}

	dataDir, err := config.DefaultDataDir()
	if err != nil {
		return err
	}
	tel := telemetry.NewStore(dataDir)
	srv := server.New(store, tel)

	addr := srv.ListenAddr()
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       time.Duration(max(30, cfg.Server.ReadTimeoutSec)) * time.Second,
		// WriteTimeout=0 so long SSE streams (/api/v1/events & :streamGenerateContent) are never cut off.
		WriteTimeout: 0,
		IdleTimeout:  120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutCtx)
		tel.Flush()
	}()

	fmt.Printf("agy-byom v%s listening on http://%s\n", version, addr)
	fmt.Printf("  BYOM Studio   : Open the BYOM Studio panel in Antigravity\n")
	fmt.Printf("  Gemini Proxy  : http://%s/v1beta/models\n", addr)
	fmt.Printf("  Config Vault  : %s\n", store.Path())

	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func cmdSyncAntigravity(args []string) error {
	fs := flag.NewFlagSet("sync-antigravity", flag.ExitOnError)
	cfgPath := fs.String("config", "", "Path to config.json vault")
	remove := fs.Bool("remove", false, "Remove agy-byom entries from settings.json")
	unlock := fs.Bool("unlock-orchestrator", false, "Unlock Orchestrator/Executor mode for tiers whose catalog lacks it (persists to config; =false to disable)")
	_ = fs.Parse(args)

	store, err := config.NewStore(*cfgPath)
	if err != nil {
		return err
	}
	cfg := store.Get()
	fs.Visit(func(f *flag.Flag) {
		if f.Name != "unlock-orchestrator" {
			return
		}
		cfg.Antigravity.UnlockOrchestrator = *unlock
		if serr := store.Save(cfg); serr != nil {
			fmt.Fprintf(os.Stderr, "! Could not persist unlock-orchestrator: %v\n", serr)
		} else {
			pushUnlockToRunningGateway(cfg, *unlock)
			fmt.Printf("✓ Orchestrator unlock %s (restart Antigravity to apply)\n", map[bool]string{true: "enabled", false: "disabled"}[*unlock])
		}
	})
	var st antigravity.SyncStatus
	if *remove {
		st, err = antigravity.RemoveSync(cfg)
		if err != nil {
			return err
		}
		fmt.Printf("Removed agy-byom models from %s (Google OAuth untouched).\n", st.SettingsPath)
		return nil
	}
	st, err = antigravity.ApplySync(cfg)
	if err != nil {
		return err
	}
	fmt.Printf("Synced %d models into %s (backup saved, Google OAuth untouched):\n", len(st.SyncedKeys), st.SettingsPath)
	for _, k := range st.SyncedKeys {
		fmt.Printf("  - %s\n", k)
	}
	return nil
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	cfgPath := fs.String("config", "", "Path to config.json vault")
	_ = fs.Parse(args)

	store, err := config.NewStore(*cfgPath)
	if err != nil {
		return err
	}
	base := antigravity.EndpointBase(store.Get())
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(base + "/api/v1/overview")
	if err != nil {
		return fmt.Errorf("gateway offline at %s (start with `agy-byom serve`): %w", base, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var ov map[string]any
	if err := json.Unmarshal(body, &ov); err != nil {
		return err
	}
	pretty, _ := json.MarshalIndent(map[string]any{
		"endpoint":    ov["endpoint"],
		"ui":          "BYOM Studio plugin",
		"uptimeSec":   ov["uptimeSec"],
		"inFlight":    ov["inFlight"],
		"health":      ov["health"],
		"antigravity": ov["antigravity"],
	}, "", "  ")
	fmt.Println(string(pretty))
	return nil
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	cfgPath := fs.String("config", "", "Path to config.json vault")
	jsonOut := fs.Bool("json", false, "Emit machine-readable JSON diagnostics")
	_ = fs.Parse(args)

	store, err := config.NewStore(*cfgPath)
	if err != nil {
		return err
	}
	cfg := store.Get()
	base := antigravity.EndpointBase(cfg)
	valErr := config.ValidateConfig(&cfg)
	st := antigravity.GetSyncStatus(cfg)

	siwc := auth.NewSIWCManager(auth.DefaultChatGPTAccountsPath(filepath.Dir(store.Path())), nil)
	chatgptAccounts, _ := siwc.List()
	enabledChatGPT := 0
	for _, a := range chatgptAccounts {
		if !a.Disabled && a.Status != "reauth_required" {
			enabledChatGPT++
		}
	}
	compliance := config.EvaluateCompliance(cfg, enabledChatGPT)

	client := &http.Client{Timeout: 3 * time.Second}
	gatewayOnline := false
	if resp, err := client.Get(base + "/healthz"); err == nil {
		resp.Body.Close()
		gatewayOnline = true
	}

	var probes []map[string]any
	if gatewayOnline {
		for _, p := range cfg.Providers {
			if !p.Enabled || len(p.Models) == 0 {
				continue
			}
			payload := fmt.Sprintf(`{"providerId":%q,"modelId":%q}`, p.ID, p.Models[0].ID)
			tClient := &http.Client{Timeout: 25 * time.Second}
			tResp, terr := tClient.Post(base+"/api/v1/providers/test", "application/json", strings.NewReader(payload))
			if terr != nil {
				probes = append(probes, map[string]any{"providerId": p.ID, "modelId": p.Models[0].ID, "ok": false, "error": terr.Error()})
				continue
			}
			var res map[string]any
			_ = json.NewDecoder(tResp.Body).Decode(&res)
			tResp.Body.Close()
			probes = append(probes, res)
		}
	}

	if *jsonOut {
		out := map[string]any{
			"version":         version,
			"configPath":      store.Path(),
			"configExists":    store.Exists(),
			"providers":       len(cfg.Providers),
			"validationOk":    valErr == nil,
			"antigravity":     st,
			"compliance":      compliance,
			"chatgptAccounts": chatgptAccounts,
			"gatewayOnline":   gatewayOnline,
			"endpoint":        base,
			"probes":          probes,
		}
		if valErr != nil {
			out["validationError"] = valErr.Error()
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return nil
	}

	fmt.Println("agy-byom Doctor Diagnostics")
	fmt.Println("===========================")
	fmt.Printf("[Config Vault]     %s (exists=%v, providers=%d)\n", store.Path(), store.Exists(), len(cfg.Providers))
	if valErr != nil {
		fmt.Printf("  ✗ Validation error: %v\n", valErr)
	} else {
		fmt.Println("  ✓ Security & SSRF validation passed")
	}
	fmt.Printf("[ChatGPT OAuth]    %d account(s) saved\n", len(chatgptAccounts))
	fmt.Printf("[Compliance Audit] level=%s (strictGoogle=%v, cloudCodeProxy=%v, chatgptOAuth=%v)\n",
		compliance.Level, compliance.StrictGoogleMode, compliance.CloudCodeProxyEnabled, compliance.ChatGPTOAuthActive)
	for _, w := range compliance.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
	fmt.Printf("[Antigravity App]  %s (inSync=%v, synced=%d, pending=%d)\n", st.SettingsPath, st.InSync, len(st.SyncedKeys), len(st.PendingKeys))
	if st.IDE.Installed {
		fmt.Printf("[Antigravity IDE]  %s (inSync=%v)\n", st.IDE.SettingsPath, st.IDE.InSync)
		if st.IDE.Note != "" {
			fmt.Printf("  ! %s\n", st.IDE.Note)
		}
	} else {
		fmt.Println("[Antigravity IDE]  - Not detected (App 2.0 / CLI integration only)")
	}

	if gatewayOnline {
		fmt.Printf("[Gateway]          ✓ Running at %s (UI: BYOM Studio plugin)\n", base)
		for _, res := range probes {
			if ok, _ := res["ok"].(bool); ok {
				fmt.Printf("  ✓ Probe %v/%v OK (%vms)\n", res["providerId"], res["modelId"], res["latencyMs"])
			} else {
				fmt.Printf("  ✗ Probe %v/%v FAILED: %v\n", res["providerId"], res["modelId"], res["error"])
			}
		}
	} else {
		fmt.Printf("[Gateway]          - Offline at %s (start with `agy-byom serve` or `agy-byom install`)\n", base)
	}
	return nil
}

func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	syncAgy := fs.Bool("sync", true, "Also install Antigravity desktop hook & sync customModelsConfig")
	unlock := fs.Bool("unlock-orchestrator", false, "Unlock Orchestrator/Executor mode for tiers whose catalog lacks it (persists to config)")
	_ = fs.Parse(args)

	store, err := config.NewStore("")
	if err == nil && !store.Exists() {
		if serr := store.Save(store.Get()); serr == nil {
			fmt.Printf("✓ Initialized 0600 config vault: %s\n", store.Path())
		}
	}

	msg, err := antigravity.InstallService("")
	if err != nil {
		return err
	}
	fmt.Println("✓", msg)

	if *syncAgy && store != nil {
		cfg := store.Get()
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "unlock-orchestrator" {
				cfg.Antigravity.UnlockOrchestrator = *unlock
				if serr := store.Save(cfg); serr == nil {
					pushUnlockToRunningGateway(cfg, *unlock)
					fmt.Printf("✓ Orchestrator unlock %s\n", map[bool]string{true: "enabled", false: "disabled"}[*unlock])
				}
			}
		})
		if st, serr := antigravity.ApplySync(cfg); serr == nil {
			fmt.Printf("✓ Antigravity integration active (%d models synced, %s)\n", len(st.SyncedKeys), st.SettingsPath)
		} else {
			fmt.Fprintf(os.Stderr, "! Antigravity sync note: %v\n", serr)
		}
	}
	return nil
}

func cmdUninstall(args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	keep := fs.Bool("keep-settings", false, "Keep customModelsConfig in Antigravity settings.json")
	purge := fs.Bool("purge", false, "Delete vault config, telemetry data, and installed Antigravity plugin")
	_ = fs.Parse(args)

	msg, err := antigravity.UninstallService()
	if err != nil {
		return err
	}
	fmt.Println("✓", msg)

	if !*keep {
		if store, err := config.NewStore(""); err == nil {
			if st, rerr := antigravity.RemoveSync(store.Get()); rerr == nil {
				fmt.Printf("✓ Cleaned agy-byom entries from %s\n", st.SettingsPath)
			}
		}
	}

	if *purge {
		if cfgDir, err := config.DefaultConfigDir(); err == nil && cfgDir != "" {
			clean := filepath.Clean(cfgDir)
			if filepath.Base(clean) == "agy-byom" {
				_ = os.RemoveAll(clean)
				fmt.Printf("✓ Purged config & telemetry vault: %s\n", clean)
			} else {
				fmt.Fprintf(os.Stderr, "! Skipped unsafe --purge on non-agy-byom dir %q; remove files manually\n", clean)
			}
		}
		if home, err := os.UserHomeDir(); err == nil {
			plugDir := filepath.Join(home, ".gemini", "config", "plugins", "agy-byom")
			_ = os.RemoveAll(plugDir)
			fmt.Printf("✓ Removed Antigravity plugin: %s\n", plugDir)
		}
	}
	return nil
}

// cmdLaunchAgy launches an isolated `agy` CLI session routed through our local
// gateway without modifying global OAuth settings.
func cmdLaunchAgy(args []string) error {
	store, err := config.NewStore("")
	if err != nil {
		return err
	}
	base := antigravity.EndpointBase(store.Get())

	// Quick liveness check
	client := &http.Client{Timeout: 2 * time.Second}
	if resp, err := client.Get(base + "/healthz"); err != nil {
		return fmt.Errorf("agy-byom gateway is not running at %s — start it with `agy-byom serve` or `agy-byom install`", base)
	} else {
		resp.Body.Close()
	}

	agyBin, err := exec.LookPath("agy")
	if err != nil {
		return fmt.Errorf("`agy` CLI not found in PATH: %w", err)
	}

	hasModelFlag := false
	for _, a := range args {
		if a == "--model" || strings.HasPrefix(a, "--model=") {
			hasModelFlag = true
			break
		}
	}
	finalArgs := append([]string{}, args...)
	if !hasModelFlag {
		defModel := store.Get().Routing.DefaultModel
		if idx := strings.IndexByte(defModel, '/'); idx >= 0 {
			defModel = defModel[idx+1:]
		}
		if defModel != "" {
			finalArgs = append([]string{"--model", defModel}, finalArgs...)
		}
	}

	cmd := exec.Command(agyBin, finalArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(),
		"GEMINI_API_KEY=agy-byom-local",
		"GOOGLE_GEMINI_BASE_URL="+base,
		"GEMINI_API_BASE_URL="+base,
		"AGY_BYOM_ACTIVE=1",
	)
	return cmd.Run()
}

func cmdInstallPlugin(args []string) error {
	fset := flag.NewFlagSet("install-plugin", flag.ExitOnError)
	srcDir := fset.String("source", "", "Path to agy-byom plugin directory (default: ./plugin if present, else the copy embedded in this binary)")
	_ = fset.Parse(args)

	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dstDir := filepath.Join(home, ".gemini", "config", "plugins", "agy-byom")

	// Source resolution: explicit --source > ./plugin (repo checkout) > embedded copy.
	src := *srcDir
	useEmbedded := false
	if src == "" {
		if _, err := os.Stat(filepath.Join("plugin", "plugin.json")); err == nil {
			src = "plugin"
		} else {
			useEmbedded = true
		}
	} else if _, err := os.Stat(filepath.Join(src, "plugin.json")); err != nil {
		return fmt.Errorf("plugin.json not found in %s", src)
	}

	if useEmbedded {
		if err := os.RemoveAll(dstDir); err != nil {
			return err
		}
		if err := extractEmbeddedPlugin(dstDir); err != nil {
			return err
		}
	} else {
		absSrc, err := filepath.Abs(src)
		if err != nil {
			return err
		}
		absDst, err := filepath.Abs(dstDir)
		if err != nil {
			return err
		}
		if absSrc == absDst {
			fmt.Printf("✓ Antigravity plugin already in place at:\n  %s\n", absDst)
			return nil
		}
		if err := os.RemoveAll(dstDir); err != nil {
			return err
		}
		if err := copyDir(src, dstDir); err != nil {
			return err
		}
	}
	// Migration: plugin <= 1.0.0 shipped a SessionStart hooks.json whose
	// injectSteps payload crashes the Antigravity IDE language server (2.5.x
	// proto scrubber panic). Remove any stale copy so old installs are safe.
	staleHooks := filepath.Join(dstDir, "hooks.json")
	if _, err := os.Stat(staleHooks); err == nil {
		if err := os.Remove(staleHooks); err == nil {
			fmt.Println("✓ Removed legacy SessionStart hook (crashes Antigravity IDE LS 2.5.x); status now lives in the Studio UI + MCP tools")
		}
	}
	patchInstalledPluginBinaryPaths(dstDir)
	fmt.Printf("✓ Installed Antigravity plugin (Sidecar UI, MCP, Rules, Skill) to:\n  %s\n", dstDir)
	return nil
}

func resolveInstalledBinaryPath(home string) string {
	candidates := []string{
		filepath.Join(home, ".local", "bin", "agy-byom"),
		filepath.Join(home, ".local", "bin", "agy-byom.exe"),
	}
	if localApp := os.Getenv("LOCALAPPDATA"); localApp != "" {
		candidates = append([]string{filepath.Join(localApp, "agy-byom", "bin", "agy-byom.exe")}, candidates...)
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, exe)
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}

func patchInstalledPluginBinaryPaths(dstDir string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	binPath := resolveInstalledBinaryPath(home)
	if binPath == "" {
		return
	}

	mcpPath := filepath.Join(dstDir, "mcp_config.json")
	if raw, err := os.ReadFile(mcpPath); err == nil {
		var doc map[string]any
		if json.Unmarshal(raw, &doc) == nil {
			if servers, ok := doc["mcpServers"].(map[string]any); ok {
				if srv, ok := servers["agy-byom-telemetry"].(map[string]any); ok {
					srv["command"] = binPath
					if out, err := json.MarshalIndent(doc, "", "  "); err == nil {
						_ = os.WriteFile(mcpPath, append(out, '\n'), 0o644)
					}
				}
			}
		}
	}

	// hooks.json is intentionally no longer shipped (IDE LS 2.5.x panics on
	// SessionStart injectSteps payloads). Nothing to patch here.
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

// extractEmbeddedPlugin writes the plugin copy embedded in this binary
// (internal/plugin/dist) to dstDir, so release-binary users get the full
// BYOM Studio plugin without cloning the repository.
func extractEmbeddedPlugin(dstDir string) error {
	return fs.WalkDir(byomplugin.Assets, "dist", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("dist", path)
		if err != nil {
			return err
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := byomplugin.Assets.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func cmdMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	cfgPath := fs.String("config", "", "Path to config.json vault")
	_ = fs.Parse(args)

	store, err := config.NewStore(*cfgPath)
	if err != nil {
		return err
	}
	return antigravity.RunMCPServer(antigravity.EndpointBase(store.Get()))
}

func cmdHook(args []string) error {
	if len(args) == 0 {
		fmt.Println("{}")
		return nil
	}
	switch args[0] {
	case "session-start":
		store, err := config.NewStore("")
		if err != nil {
			fmt.Println("{}")
			return nil
		}
		antigravity.RunSessionStartHook(antigravity.EndpointBase(store.Get()))
	case "pre-tool-use":
		antigravity.RunPreToolUseHook()
	default:
		fmt.Println("{}")
	}
	return nil
}

// pushUnlockToRunningGateway applies the unlock flag to a running gateway so it
// takes effect without a service restart (CLI and gateway are separate processes
// sharing the vault). It round-trips the gateway's own config (masked secrets are
// preserved by UpdateFromAPI) with only the flag flipped. Best-effort: an offline
// gateway picks the saved flag up on its next start.
func pushUnlockToRunningGateway(cfg config.Config, unlock bool) {
	base := antigravity.EndpointBase(cfg)
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(base + "/api/v1/config")
	if err != nil {
		return
	}
	var wrap struct {
		Config config.Config `json:"config"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&wrap)
	resp.Body.Close()
	if err != nil {
		return
	}
	wrap.Config.Antigravity.UnlockOrchestrator = unlock
	body, err := json.Marshal(wrap.Config)
	if err != nil {
		return
	}
	req, err := http.NewRequest(http.MethodPost, base+"/api/v1/config", strings.NewReader(string(body)))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	r2, err := client.Do(req)
	if err != nil {
		return
	}
	defer r2.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(r2.Body, 1<<20))
}
