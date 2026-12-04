package antigravity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"agy-byom/internal/config"
)

func ideTestConfig(t *testing.T, settingsPath string) config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Antigravity.IDESettingsPath = settingsPath
	cfg.Providers = []config.ProviderConfig{{
		ID:      "demo",
		Name:    "Demo",
		Enabled: true,
		API:     "anthropic-messages",
		BaseURL: "https://api.demo.example.com",
		APIKey:  config.NewSecret("sk-demo"),
		Models: []config.ModelConfig{{
			ID:      "demo-model",
			Alias:   "demo-model",
			Name:    "Demo Model",
			Enabled: true,
		}},
	}}
	return cfg
}

func TestIDESettingsApplyPreservesSecretsAndKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	initial := `{
  "python.languageServer": "Pylance",
  "someExtension.secretToken": "super-secret-value",
  "codeiumDev.languageServerEnv": {"MY_CUSTOM_VAR": "keep-me"},
  "editor.fontSize": 14
}`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := ideTestConfig(t, path)

	applied, err := applyIDESettings(cfg)
	if err != nil || !applied {
		t.Fatalf("applyIDESettings: applied=%v err=%v", applied, err)
	}

	raw, _ := os.ReadFile(path)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("result must be plain JSON: %v", err)
	}
	if doc["someExtension.secretToken"] != "super-secret-value" || doc["python.languageServer"] != "Pylance" || doc["editor.fontSize"] != float64(14) {
		t.Fatalf("unrelated user keys were clobbered: %v", doc)
	}
	base := EndpointBase(cfg)
	if doc[ideCloudCodeURLKey] != base {
		t.Fatalf("cloudCodeUrl = %v, want %s", doc[ideCloudCodeURLKey], base)
	}
	if doc[ideDisableOneLSKey] != true {
		t.Fatalf("disableOneLS = %v, want true (One LS drops languageServerEnv)", doc[ideDisableOneLSKey])
	}
	env := doc[ideLSEnvKey].(map[string]any)
	if env["MY_CUSTOM_VAR"] != "keep-me" || env["GEMINI_API_KEY"] != ideLocalAPIKey || env["GOOGLE_GEMINI_BASE_URL"] != base {
		t.Fatalf("env merge wrong: %v", env)
	}

	st := GetIDESyncStatus(cfg)
	if !st.InSync || !st.Installed || !st.SettingsExists || !st.BackupExists {
		t.Fatalf("expected inSync status, got %+v", st)
	}

	// Backup must contain the original bytes (with the secret) at 0600.
	bak, err := os.ReadFile(path + ".agy-byom.bak")
	if err != nil || string(bak) != initial {
		t.Fatalf("backup mismatch: %v", err)
	}
	if info, err := os.Stat(path + ".agy-byom.bak"); err == nil && runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("backup perms = %v, want 0600", info.Mode().Perm())
	}

	// Idempotent re-apply keeps everything.
	if _, err := applyIDESettings(cfg); err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	if !GetIDESyncStatus(cfg).InSync {
		t.Fatal("expected still inSync after re-apply")
	}

	// Remove only our keys.
	if err := removeIDESettings(cfg); err != nil {
		t.Fatalf("removeIDESettings: %v", err)
	}
	raw2, _ := os.ReadFile(path)
	var doc2 map[string]any
	_ = json.Unmarshal(raw2, &doc2)
	if _, ok := doc2[ideCloudCodeURLKey]; ok {
		t.Fatal("cloudCodeUrl should be removed")
	}
	if _, ok := doc2[ideDisableOneLSKey]; ok {
		t.Fatal("disableOneLS should be removed with our cloudCodeUrl")
	}
	env2 := doc2[ideLSEnvKey].(map[string]any)
	if len(env2) != 1 || env2["MY_CUSTOM_VAR"] != "keep-me" {
		t.Fatalf("user env entries lost on remove: %v", env2)
	}
	if doc2["someExtension.secretToken"] != "super-secret-value" {
		t.Fatal("secret lost on remove")
	}
	if GetIDESyncStatus(cfg).InSync {
		t.Fatal("expected not inSync after remove")
	}
}

func TestIDESettingsJSONCWithComments(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	initial := `{
  // line comment with "quotes" and http://not-a-comment
  "editor.tabSize": 2, /* block comment */
  "url.setting": "https://example.com/a//b",
  "trailing.list": [1, 2,],
}`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := ideTestConfig(t, path)
	if _, err := applyIDESettings(cfg); err != nil {
		t.Fatalf("applyIDESettings on JSONC: %v", err)
	}
	raw, _ := os.ReadFile(path)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("output not plain JSON: %v", err)
	}
	if doc["url.setting"] != "https://example.com/a//b" {
		t.Fatalf("string containing // was damaged: %v", doc["url.setting"])
	}
	if !GetIDESyncStatus(cfg).InSync {
		t.Fatal("expected inSync after JSONC apply")
	}
}

func TestIDESettingsNeverClobbersRealGeminiKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	initial := `{"codeiumDev.languageServerEnv":{"GEMINI_API_KEY":"real-user-key","GOOGLE_GEMINI_BASE_URL":"https://my-own-proxy.example.com"}}`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := ideTestConfig(t, path)
	if _, err := applyIDESettings(cfg); err != nil {
		t.Fatalf("apply: %v", err)
	}
	raw, _ := os.ReadFile(path)
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	env := doc[ideLSEnvKey].(map[string]any)
	if env["GEMINI_API_KEY"] != "real-user-key" || env["GOOGLE_GEMINI_BASE_URL"] != "https://my-own-proxy.example.com" {
		t.Fatalf("user-provided Gemini env was clobbered: %v", env)
	}
	// Remove must also leave the user's real values alone.
	if err := removeIDESettings(cfg); err != nil {
		t.Fatal(err)
	}
	raw2, _ := os.ReadFile(path)
	var doc2 map[string]any
	_ = json.Unmarshal(raw2, &doc2)
	env2 := doc2[ideLSEnvKey].(map[string]any)
	if env2["GEMINI_API_KEY"] != "real-user-key" {
		t.Fatalf("remove clobbered real key: %v", env2)
	}
}

func TestIDESettingsNotInstalledIsNoop(t *testing.T) {
	cfg := ideTestConfig(t, "")
	// Force auto-detection to a non-existent dir via XDG_CONFIG_HOME.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	applied, err := applyIDESettings(cfg)
	if err != nil || applied {
		t.Fatalf("expected noop when IDE absent, got applied=%v err=%v", applied, err)
	}
	st := GetIDESyncStatus(cfg)
	if st.Installed || st.InSync {
		t.Fatalf("expected not installed, got %+v", st)
	}
}

func TestIDESettingsBrokenJSONLeftUntouched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	broken := `{"editor.fontSize": 14,,}`
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := ideTestConfig(t, path)
	if _, err := applyIDESettings(cfg); err == nil {
		t.Fatal("expected error for unparseable settings")
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != broken {
		t.Fatal("broken settings file must be left byte-identical")
	}
}

func TestIDESettingsStrictNoCloudCodeProxy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	cfg := ideTestConfig(t, path)

	// First apply with CloudCodeProxy enabled (default).
	if _, err := applyIDESettings(cfg); err != nil {
		t.Fatal(err)
	}

	// Now disable CloudCodeProxy (Strict Google Compliance).
	off := false
	cfg.Antigravity.CloudCodeProxy = &off
	if GetIDESyncStatus(cfg).InSync {
		t.Fatal("expected not inSync while local cloudCodeUrl is still present")
	}
	if _, err := applyIDESettings(cfg); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	if _, ok := doc[ideCloudCodeURLKey]; ok {
		t.Fatal("cloudCodeUrl should be removed when CloudCodeProxy=false")
	}
	if _, ok := doc[ideDisableOneLSKey]; ok {
		t.Fatal("disableOneLS should be removed when CloudCodeProxy=false")
	}
	env := doc[ideLSEnvKey].(map[string]any)
	if env["GOOGLE_GEMINI_BASE_URL"] != EndpointBase(cfg) {
		t.Fatalf("expected GOOGLE_GEMINI_BASE_URL kept for custom models, got %v", env)
	}
	if !GetIDESyncStatus(cfg).InSync {
		t.Fatal("expected inSync after applying strict mode")
	}
}
