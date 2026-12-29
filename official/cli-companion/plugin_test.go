package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestJSONValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var m struct {
		ID          string   `json:"id"`
		Runtime     string   `json:"runtime"`
		Entrypoint  string   `json:"entrypoint"`
		Permissions []string `json:"permissions"`
		Pages       []struct {
			ID      string `json:"id"`
			Route   string `json:"route"`
			TitleZh string `json:"title_zh"`
		} `json:"pages"`
		Slots []struct {
			SlotID string `json:"slot_id"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint == "" {
		t.Fatalf("unexpected manifest identity: %+v", m)
	}
	if len(m.Pages) != 1 || m.Pages[0].Route != "setup" || m.Pages[0].TitleZh != "CLI 接入助手" {
		t.Fatalf("unexpected page declaration: %+v", m.Pages)
	}
	if len(m.Slots) != 2 {
		t.Fatalf("expected 2 slots, got %d", len(m.Slots))
	}
}

func TestGenerateSnippetsAllFourClients(t *testing.T) {
	gw := "https://gw.example.com"
	key := "mt_sk_test123456"

	// 1. Claude Code
	claude := GenerateSnippets(ClientClaudeCode, gw, key)
	if !strings.Contains(claude.ShellSnippet, `export ANTHROPIC_BASE_URL="https://gw.example.com"`) ||
		!strings.Contains(claude.ShellSnippet, `export ANTHROPIC_AUTH_TOKEN="mt_sk_test123456"`) {
		t.Fatalf("unexpected Claude Code snippet:\n%s", claude.ShellSnippet)
	}

	// 2. Codex CLI
	codex := GenerateSnippets(ClientCodexCLI, gw, key)
	if !strings.Contains(codex.ShellSnippet, `export OPENAI_BASE_URL="https://gw.example.com/v1"`) ||
		!strings.Contains(codex.ShellSnippet, `export OPENAI_API_KEY="mt_sk_test123456"`) ||
		!strings.Contains(codex.ShellSnippet, `~/.codex/config.toml`) ||
		!strings.Contains(codex.ConfigFile, `wire_api = "responses"`) {
		t.Fatalf("unexpected Codex CLI snippet:\n%s\nconfig:\n%s", codex.ShellSnippet, codex.ConfigFile)
	}

	// 3. OpenCode
	opencode := GenerateSnippets(ClientOpenCode, gw, key)
	if !strings.Contains(opencode.ShellSnippet, `opencode.json`) ||
		!strings.Contains(opencode.ShellSnippet, `OPENAI_BASE_URL`) ||
		!strings.Contains(opencode.ShellSnippet, `ANTHROPIC_BASE_URL`) {
		t.Fatalf("unexpected OpenCode snippet:\n%s", opencode.ShellSnippet)
	}

	// 4. Cursor
	cursor := GenerateSnippets(ClientCursor, gw, key)
	if !strings.Contains(cursor.ShellSnippet, `Override OpenAI Base URL`) ||
		!strings.Contains(cursor.ShellSnippet, `https://gw.example.com/v1`) ||
		!strings.Contains(cursor.ShellSnippet, `OPENAI_API_KEY`) {
		t.Fatalf("unexpected Cursor snippet:\n%s", cursor.ShellSnippet)
	}
}

func TestKeysRowActionAndInteractiveSnippetSwitching(t *testing.T) {
	ctx := context.Background()
	plug := NewCLICompanionPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "ui.slot"),
		plugintest.WithConfig(map[string]any{"gateway_url": "http://127.0.0.1:9090"}),
	)

	// 1. Render keys.row.actions slot button.
	slotView, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID:    "slot:keys.row.actions",
		Kind:      "slot",
		SlotID:    sdui.SlotKeysRowActions,
		ContextID: "key-claude-local",
	})
	if err != nil || slotView.Root == nil {
		t.Fatalf("render keys.row.actions failed: resp=%+v err=%v", slotView, err)
	}
	if slotView.Root.Kind != sdui.NodeButton || slotView.Root.ActionID != "open_cli_config" || slotView.Root.Props["label"] != "一键配置 CLI" {
		t.Fatalf("unexpected keys.row.actions button: %+v", slotView.Root)
	}

	// 2. Click "一键配置 CLI" -> returns MesoCard with Segmented tabs + CodeEditor snippet.
	respOpen, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:  PluginID,
		ViewID:    "slot:keys.row.actions",
		ActionID:  "open_cli_config",
		ContextID: "key-claude-local",
	})
	if err != nil || respOpen.Root == nil {
		t.Fatalf("open_cli_config failed: resp=%+v err=%v", respOpen, err)
	}
	if respOpen.Root.Kind != sdui.NodeMesoCard {
		t.Fatalf("expected MesoCard root, got %s", respOpen.Root.Kind)
	}
	seg := findNodeByKind(respOpen.Root, sdui.NodeSegmented)
	if seg == nil {
		t.Fatal("expected Segmented client tab selector in snippet card")
	}
	ed := findNodeByKind(respOpen.Root, sdui.NodeCodeEditor)
	if ed == nil {
		t.Fatal("expected CodeEditor snippet node in snippet card")
	}
	code, _ := ed.Props["value"].(string)
	if !strings.Contains(code, "ANTHROPIC_BASE_URL=\"http://127.0.0.1:9090\"") || !strings.Contains(code, "ANTHROPIC_AUTH_TOKEN=") {
		t.Fatalf("expected Claude Code snippet in CodeEditor, got:\n%s", code)
	}

	// 3. Switch Segmented tab to Codex CLI (index 1) -> updates CodeEditor to Codex CLI + config.toml.
	respCodex, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "slot:keys.row.actions",
		ActionID:   "select_client",
		ContextID:  "key-claude-local",
		FormValues: map[string]any{"cli_client": 1},
	})
	if err != nil || respCodex.Root == nil {
		t.Fatalf("select_client Codex CLI failed: resp=%+v err=%v", respCodex, err)
	}
	edCodex := findNodeByKind(respCodex.Root, sdui.NodeCodeEditor)
	if edCodex == nil {
		t.Fatal("expected CodeEditor after switching to Codex CLI")
	}
	codexCode, _ := edCodex.Props["value"].(string)
	if !strings.Contains(codexCode, "OPENAI_BASE_URL=\"http://127.0.0.1:9090/v1\"") || !strings.Contains(codexCode, "~/.codex/config.toml") {
		t.Fatalf("expected Codex CLI snippet after tab switch, got:\n%s", codexCode)
	}
}

func TestMenuBarQuickRowsAndKVPersistence(t *testing.T) {
	ctx := context.Background()
	plug := NewCLICompanionPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "ui.slot"),
	)

	// Initial render shows Claude Code 代理 and Codex CLI 代理 enabled.
	barView, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "slot:desktop.menubar.quick_rows",
		Kind:   "slot",
		SlotID: sdui.SlotDesktopMenuBarQuickRows,
	})
	if err != nil || barView.Root == nil {
		t.Fatalf("render menubar slot failed: resp=%+v err=%v", barView, err)
	}
	claudeRow := findNodeByID(barView.Root, "menubar-claude-row")
	codexRow := findNodeByID(barView.Root, "menubar-codex-row")
	if claudeRow == nil || claudeRow.Props["title"] != "Claude Code 代理" {
		t.Fatalf("missing Claude Code 代理 row: %+v", claudeRow)
	}
	if codexRow == nil || codexRow.Props["title"] != "Codex CLI 代理" {
		t.Fatalf("missing Codex CLI 代理 row: %+v", codexRow)
	}

	// Toggle Claude Code proxy OFF and Codex CLI proxy OFF.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "slot:desktop.menubar.quick_rows",
		ActionID:   "toggle_claude_proxy",
		FormValues: map[string]any{"claude_proxy_enabled": false},
	}); err != nil {
		t.Fatalf("toggle_claude_proxy: %v", err)
	}
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "slot:desktop.menubar.quick_rows",
		ActionID: "toggle_codex_proxy",
	}); err != nil {
		t.Fatalf("toggle_codex_proxy: %v", err)
	}

	// Re-render menu bar slot and verify both toggles persisted via KV.
	barAfter, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "slot:desktop.menubar.quick_rows",
		Kind:   "slot",
		SlotID: sdui.SlotDesktopMenuBarQuickRows,
	})
	if err != nil || barAfter.Root == nil {
		t.Fatalf("re-render menubar slot failed: %v", err)
	}
	claudeSw := findNodeByID(barAfter.Root, "menubar-claude-switch")
	codexSw := findNodeByID(barAfter.Root, "menubar-codex-switch")
	if claudeSw == nil || claudeSw.Props["checked"] != false {
		t.Fatalf("expected claude proxy persisted false, got %+v", claudeSw)
	}
	if codexSw == nil || codexSw.Props["checked"] != false {
		t.Fatalf("expected codex proxy persisted false, got %+v", codexSw)
	}

	// Render full setup page /ext/mytoken-cli-companion/setup and update gateway URL.
	setupResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:setup",
		ActionID: "save_setup",
		FormValues: map[string]any{
			"gateway_url": "https://api.myteam.dev",
			"api_key":     "mt_sk_live_abc",
			"cli_client":  "OpenCode",
		},
	})
	if err != nil || setupResp.Root == nil {
		t.Fatalf("save_setup failed: resp=%+v err=%v", setupResp, err)
	}
	shellEd := findNodeByID(setupResp.Root, "cli-setup-shell-editor")
	if shellEd == nil {
		t.Fatal("expected cli-setup-shell-editor in setup page")
	}
	txt, _ := shellEd.Props["value"].(string)
	if !strings.Contains(txt, "https://api.myteam.dev/v1") || !strings.Contains(txt, "mt_sk_live_abc") || !strings.Contains(txt, "opencode.json") {
		t.Fatalf("unexpected OpenCode setup page snippet:\n%s", txt)
	}
}

func findNodeByID(n *sdui.UINode, id string) *sdui.UINode {
	if n == nil {
		return nil
	}
	if n.ID == id {
		return n
	}
	for i := range n.Children {
		if found := findNodeByID(&n.Children[i], id); found != nil {
			return found
		}
	}
	return nil
}

func findNodeByKind(n *sdui.UINode, kind sdui.NodeKind) *sdui.UINode {
	if n == nil {
		return nil
	}
	if n.Kind == kind {
		return n
	}
	for i := range n.Children {
		if found := findNodeByKind(&n.Children[i], kind); found != nil {
			return found
		}
	}
	return nil
}

func noBinaryLookPath(string) (string, error) {
	return "", errors.New("not found")
}

func TestFormatPreservingEnvEditor(t *testing.T) {
	orig := "# User Gemini config\nKEEP_FIRST=alpha\n# Middle comment\nGEMINI_API_KEY=old-key\nKEEP_LAST='omega value'\n"

	updated := SetEnvKey(orig, "GEMINI_API_KEY", "mt_sk_live_999")
	updated = SetEnvKey(updated, "GOOGLE_GEMINI_BASE_URL", "http://127.0.0.1:3333")

	if !strings.Contains(updated, "# User Gemini config\nKEEP_FIRST=alpha\n# Middle comment\n") {
		t.Fatalf("comments or key order were clobbered:\n%s", updated)
	}
	if !strings.Contains(updated, "KEEP_LAST='omega value'") {
		t.Fatalf("untouched key was modified:\n%s", updated)
	}
	if !strings.Contains(updated, `GEMINI_API_KEY="mt_sk_live_999" # mytoken:managed`) {
		t.Fatalf("expected managed tag on updated key:\n%s", updated)
	}
	if !strings.Contains(updated, `GOOGLE_GEMINI_BASE_URL="http://127.0.0.1:3333" # mytoken:managed`) {
		t.Fatalf("expected managed tag on appended key:\n%s", updated)
	}

	if got, ok := GetEnvKey(updated, "GEMINI_API_KEY"); !ok || got != "mt_sk_live_999" {
		t.Fatalf("GetEnvKey(GEMINI_API_KEY) = %q, %v", got, ok)
	}
	if got, ok := GetEnvKey(updated, "KEEP_LAST"); !ok || got != "omega value" {
		t.Fatalf("GetEnvKey(KEEP_LAST) = %q, %v", got, ok)
	}

	// Verify key order: KEEP_FIRST before GEMINI_API_KEY before KEEP_LAST before GOOGLE_GEMINI_BASE_URL.
	iFirst := strings.Index(updated, "KEEP_FIRST=")
	iKey := strings.Index(updated, "GEMINI_API_KEY=")
	iLast := strings.Index(updated, "KEEP_LAST=")
	iBase := strings.Index(updated, "GOOGLE_GEMINI_BASE_URL=")
	if !(iFirst < iKey && iKey < iLast && iLast < iBase) {
		t.Fatalf("key ordering broken: first=%d key=%d last=%d base=%d\n%s", iFirst, iKey, iLast, iBase, updated)
	}

	deleted := DeleteEnvKey(updated, "GOOGLE_GEMINI_BASE_URL")
	if _, ok := GetEnvKey(deleted, "GOOGLE_GEMINI_BASE_URL"); ok {
		t.Fatalf("expected deleted key absent:\n%s", deleted)
	}
	if !strings.Contains(deleted, "# Middle comment") {
		t.Fatalf("DeleteEnvKey dropped comment:\n%s", deleted)
	}
}

func TestFormatPreservingJSONEditorAndAtomicWrite(t *testing.T) {
	orig := []byte("{\n    \"theme\": \"dark\",\n    \"permissions\": {\n        \"allow\": [\"Bash(git status)\"]\n    },\n    \"env\": {\n        \"CUSTOM_FLAG\": \"1\"\n    }\n}\n")

	out, err := SetJSONPath(orig, "env.ANTHROPIC_BASE_URL", "http://127.0.0.1:3333")
	if err != nil {
		t.Fatalf("SetJSONPath base url: %v", err)
	}
	out, err = SetJSONPath(out, "env.ANTHROPIC_AUTH_TOKEN", "mt_sk_json_123")
	if err != nil {
		t.Fatalf("SetJSONPath auth token: %v", err)
	}

	// Preserves 4-space indent & untouched keys.
	if !strings.Contains(string(out), "\n    \"theme\": \"dark\"") {
		t.Fatalf("expected 4-space indent preserved:\n%s", string(out))
	}
	if got, ok := GetJSONPath(out, "env.CUSTOM_FLAG"); !ok || got != "1" {
		t.Fatalf("untouched sibling env key lost: %v %v", got, ok)
	}
	if got, ok := GetJSONPath(out, "env.ANTHROPIC_BASE_URL"); !ok || got != "http://127.0.0.1:3333" {
		t.Fatalf("GetJSONPath ANTHROPIC_BASE_URL = %v, %v", got, ok)
	}

	cleaned, err := DeleteJSONPath(out, "env.ANTHROPIC_AUTH_TOKEN")
	if err != nil {
		t.Fatalf("DeleteJSONPath: %v", err)
	}
	if _, ok := GetJSONPath(cleaned, "env.ANTHROPIC_AUTH_TOKEN"); ok {
		t.Fatalf("expected deleted JSON path absent:\n%s", string(cleaned))
	}
	if got, ok := GetJSONPath(cleaned, "env.CUSTOM_FLAG"); !ok || got != "1" {
		t.Fatalf("DeleteJSONPath clobbered sibling key:\n%s", string(cleaned))
	}

	tmpPath := filepath.Join(t.TempDir(), "nested", "settings.json")
	if err := AtomicWriteFile(tmpPath, cleaned, 0o600); err != nil {
		t.Fatalf("AtomicWriteFile: %v", err)
	}
	readBack, err := os.ReadFile(tmpPath)
	if err != nil || !bytes.Equal(readBack, cleaned) {
		t.Fatalf("atomic readback mismatch: err=%v", err)
	}
}

func TestFormatPreservingTOMLEditor(t *testing.T) {
	orig := "# Codex personal settings\napproval_policy = \"on-request\"\n\n[sandbox]\n# Keep sandbox comment\nnetwork_access = false\n"

	out := SetTOMLKey(orig, "", "model_provider", "mytoken")
	out = SetTOMLKey(out, "", "model", "gpt-5.4")
	out = SetTOMLKey(out, "model_providers.mytoken", "base_url", "http://127.0.0.1:3333/v1")
	out = SetTOMLKey(out, "model_providers.mytoken", "wire_api", "responses")

	// Top-level keys MUST appear BEFORE [sandbox] header!
	idxProvider := strings.Index(out, `model_provider = "mytoken" # mytoken:managed`)
	idxSandbox := strings.Index(out, "[sandbox]")
	idxMytokenSec := strings.Index(out, "[model_providers.mytoken]")
	if idxProvider < 0 || idxSandbox < 0 || idxMytokenSec < 0 {
		t.Fatalf("missing expected TOML sections/keys:\n%s", out)
	}
	if idxProvider > idxSandbox {
		t.Fatalf("top-level key inserted after [sandbox] header:\n%s", out)
	}
	if !strings.Contains(out, "# Codex personal settings") || !strings.Contains(out, "# Keep sandbox comment") || !strings.Contains(out, "network_access = false") {
		t.Fatalf("comments or untouched section clobbered:\n%s", out)
	}

	if got, ok := GetTOMLKey(out, "", "model_provider"); !ok || got != "mytoken" {
		t.Fatalf("GetTOMLKey top-level model_provider = %q, %v", got, ok)
	}
	if got, ok := GetTOMLKey(out, "model_providers.mytoken", "base_url"); !ok || got != "http://127.0.0.1:3333/v1" {
		t.Fatalf("GetTOMLKey base_url = %q, %v", got, ok)
	}
	if got, ok := GetTOMLKey(out, "sandbox", "network_access"); !ok || got != "false" {
		t.Fatalf("GetTOMLKey sandbox.network_access = %q, %v", got, ok)
	}

	// Update existing key in place.
	out2 := SetTOMLKey(out, "model_providers.mytoken", "base_url", "https://gw.team.dev/v1")
	if got, ok := GetTOMLKey(out2, "model_providers.mytoken", "base_url"); !ok || got != "https://gw.team.dev/v1" {
		t.Fatalf("updated base_url mismatch: %q, %v", got, ok)
	}
	if strings.Count(out2, "base_url =") != 1 {
		t.Fatalf("expected single base_url entry:\n%s", out2)
	}

	deleted := DeleteTOMLKey(out2, "model_providers.mytoken", "wire_api")
	if _, ok := GetTOMLKey(deleted, "model_providers.mytoken", "wire_api"); ok {
		t.Fatalf("expected wire_api deleted:\n%s", deleted)
	}
	if !strings.Contains(deleted, "# Keep sandbox comment") {
		t.Fatalf("DeleteTOMLKey removed untouched comment:\n%s", deleted)
	}
}

func TestStashWireDriftDetectionAndByteExactRestore(t *testing.T) {
	ctx := context.Background()
	homeDir := t.TempDir()
	store := NewStashStore(homeDir, noBinaryLookPath)

	// Initially all 5 agents are not_installed in an empty TempDir.
	for _, target := range store.Targets() {
		if st := store.DetectStatus(ctx, nil, target.ID); st != StatusNotInstalled {
			t.Fatalf("expected %s not_installed, got %s", target.ID, st)
		}
	}

	// Seed pre-existing configs with comments & custom keys for Claude Code, Codex CLI, Gemini CLI, OpenCode.
	claudeOrig := []byte("{\n  \"theme\": \"solarized\",\n  \"env\": {\n    \"USER_CUSTOM\": \"keep-me\"\n  }\n}\n")
	codexOrig := []byte("# Personal Codex Config\napproval_policy = \"never\"\n\n[features]\nfast_mode = true\n")
	geminiOrig := []byte("# Personal Gemini .env\nEXTRA_VAR=hello\nGEMINI_API_KEY=old_personal_key\n")
	opencodeOrig := []byte("{\n  \"theme\": \"catppuccin\",\n  \"share\": \"disabled\"\n}\n")

	mustWrite := func(rel string, data []byte) string {
		p := filepath.Join(homeDir, rel)
		if err := AtomicWriteFile(p, data, 0o600); err != nil {
			t.Fatalf("seed %s: %v", rel, err)
		}
		return p
	}
	claudePath := mustWrite(".claude/settings.json", claudeOrig)
	codexPath := mustWrite(".codex/config.toml", codexOrig)
	geminiPath := mustWrite(".gemini/.env", geminiOrig)
	opencodePath := mustWrite(".config/opencode/opencode.json", opencodeOrig)
	// For Cursor, create ~/.cursor dir only (no mytoken-env.sh yet) to test restoring non-existent file!
	if err := os.MkdirAll(filepath.Join(homeDir, ".cursor"), 0o755); err != nil {
		t.Fatalf("mkdir .cursor: %v", err)
	}
	cursorPath := filepath.Join(homeDir, ".cursor", "mytoken-env.sh")

	// All 5 should now report "unwired".
	for _, target := range store.Targets() {
		if st := store.DetectStatus(ctx, nil, target.ID); st != StatusUnwired {
			t.Fatalf("expected %s unwired, got %s", target.ID, st)
		}
	}

	opts := WireOptions{
		GatewayURL: "https://gw.local.test",
		APIKey:     "mt_sk_wire_test",
		Model:      "claude-sonnet-4-6",
	}

	// Wire all 5 agents.
	for _, target := range store.Targets() {
		if _, err := store.WireAgent(ctx, nil, target.ID, opts); err != nil {
			t.Fatalf("WireAgent(%s): %v", target.ID, err)
		}
		if st := store.DetectStatus(ctx, nil, target.ID); st != StatusWired {
			t.Fatalf("expected %s wired after WireAgent, got %s", target.ID, st)
		}
	}

	// Verify re-wiring with another model preserves the original pre-myToken stash snapshot.
	if _, err := store.WireAgent(ctx, nil, ClientClaudeCode, WireOptions{
		GatewayURL: "https://gw.local.test",
		APIKey:     "mt_sk_wire_test",
		Model:      "claude-opus-4-6",
	}); err != nil {
		t.Fatalf("re-wire claude_code: %v", err)
	}

	// Verify Codex comments & untouched section were preserved while wired.
	codexWired, _ := os.ReadFile(codexPath)
	if !strings.Contains(string(codexWired), "# Personal Codex Config") || !strings.Contains(string(codexWired), "fast_mode = true") {
		t.Fatalf("codex wired file lost user comments/sections:\n%s", string(codexWired))
	}
	// Verify Gemini comments & untouched key were preserved while wired.
	geminiWired, _ := os.ReadFile(geminiPath)
	if !strings.Contains(string(geminiWired), "# Personal Gemini .env") || !strings.Contains(string(geminiWired), "EXTRA_VAR=hello") {
		t.Fatalf("gemini wired file lost user comments/keys:\n%s", string(geminiWired))
	}

	// Simulate external tool drifting Claude Code's ANTHROPIC_BASE_URL and Gemini's .env.
	driftedClaude, _ := SetJSONPath(mustRead(t, claudePath), "env.ANTHROPIC_BASE_URL", "https://rogue-proxy.invalid")
	if err := AtomicWriteFile(claudePath, driftedClaude, 0o600); err != nil {
		t.Fatalf("write drifted claude: %v", err)
	}
	if st := store.DetectStatus(ctx, nil, ClientClaudeCode); st != StatusDrifted {
		t.Fatalf("expected claude_code drifted after external modification, got %s", st)
	}

	driftedGemini := SetEnvKey(string(geminiWired), "GEMINI_API_KEY", "external_key_override")
	if err := AtomicWriteFile(geminiPath, []byte(driftedGemini), 0o600); err != nil {
		t.Fatalf("write drifted gemini: %v", err)
	}
	if st := store.DetectStatus(ctx, nil, ClientGeminiCLI); st != StatusDrifted {
		t.Fatalf("expected gemini_cli drifted after external modification, got %s", st)
	}

	// Disconnect all 5 and verify EXACT byte-for-byte restoration!
	for _, target := range store.Targets() {
		if err := store.Disconnect(ctx, nil, target.ID); err != nil {
			t.Fatalf("Disconnect(%s): %v", target.ID, err)
		}
		if st := store.DetectStatus(ctx, nil, target.ID); st != StatusUnwired {
			t.Fatalf("expected %s unwired after Disconnect, got %s", target.ID, st)
		}
	}

	if got := mustRead(t, claudePath); !bytes.Equal(got, claudeOrig) {
		t.Fatalf("claude_code restore not byte-exact:\ngot:\n%s\nwant:\n%s", got, claudeOrig)
	}
	if got := mustRead(t, codexPath); !bytes.Equal(got, codexOrig) {
		t.Fatalf("codex_cli restore not byte-exact:\ngot:\n%s\nwant:\n%s", got, codexOrig)
	}
	if got := mustRead(t, geminiPath); !bytes.Equal(got, geminiOrig) {
		t.Fatalf("gemini_cli restore not byte-exact:\ngot:\n%s\nwant:\n%s", got, geminiOrig)
	}
	if got := mustRead(t, opencodePath); !bytes.Equal(got, opencodeOrig) {
		t.Fatalf("opencode restore not byte-exact:\ngot:\n%s\nwant:\n%s", got, opencodeOrig)
	}
	if _, err := os.Stat(cursorPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected cursor mytoken-env.sh removed on Disconnect since it did not exist originally, stat err=%v", err)
	}
}

func TestDryRunDiffDoesNotModifyDisk(t *testing.T) {
	ctx := context.Background()
	homeDir := t.TempDir()
	store := NewStashStore(homeDir, noBinaryLookPath)

	geminiPath := filepath.Join(homeDir, ".gemini", ".env")
	orig := []byte("# keep me\nFOO=bar\n")
	if err := AtomicWriteFile(geminiPath, orig, 0o600); err != nil {
		t.Fatalf("seed gemini .env: %v", err)
	}

	preview, err := store.DryRunDiff(ctx, nil, ClientGeminiCLI, DryRunWire, WireOptions{
		GatewayURL: "http://127.0.0.1:3333",
		APIKey:     "mt_sk_dryrun",
	})
	if err != nil {
		t.Fatalf("DryRunDiff(wire): %v", err)
	}
	if !preview.HasChanges {
		t.Fatal("expected DryRunDiff to report changes")
	}
	if !strings.Contains(preview.UnifiedDiff, "--- a/~/.gemini/.env") ||
		!strings.Contains(preview.UnifiedDiff, "+++ b/~/.gemini/.env") ||
		!strings.Contains(preview.UnifiedDiff, `+GEMINI_API_KEY="mt_sk_dryrun" # mytoken:managed`) {
		t.Fatalf("unexpected unified diff:\n%s", preview.UnifiedDiff)
	}

	// Disk MUST remain byte-for-byte unchanged and NO stash file should exist!
	if after := mustRead(t, geminiPath); !bytes.Equal(after, orig) {
		t.Fatalf("DryRunDiff modified target file on disk!\ngot:\n%s\nwant:\n%s", after, orig)
	}
	if _, found, _ := store.LoadStash(ctx, nil, ClientGeminiCLI); found {
		t.Fatal("DryRunDiff must not create a stash record")
	}
}

func TestSDUIAgentActionsAndMultiProfileSwitching(t *testing.T) {
	ctx := context.Background()
	homeDir := t.TempDir()

	// Seed installed Claude Code + Codex CLI in isolated TempDir.
	claudeOrig := []byte("{\n  \"theme\": \"light\"\n}\n")
	codexOrig := []byte("# codex orig\napproval_policy = \"on-request\"\n")
	claudePath := filepath.Join(homeDir, ".claude", "settings.json")
	codexPath := filepath.Join(homeDir, ".codex", "config.toml")
	if err := AtomicWriteFile(claudePath, claudeOrig, 0o600); err != nil {
		t.Fatalf("seed claude: %v", err)
	}
	if err := AtomicWriteFile(codexPath, codexOrig, 0o600); err != nil {
		t.Fatalf("seed codex: %v", err)
	}

	plug := NewCLICompanionPluginWithHome(homeDir, noBinaryLookPath)
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "ui.slot"),
		plugintest.WithConfig(map[string]any{"gateway_url": "http://127.0.0.1:3333"}),
	)

	// 1. Initial setup page: starts with ZERO pre-baked profiles, Claude & Codex show "未接入", Gemini shows "未安装".
	view0, err := h.RenderUIView(ctx, sidecar.ViewRequest{ViewID: "page:setup", Kind: "page", Route: "setup"})
	if err != nil || view0.Root == nil {
		t.Fatalf("initial RenderUIView: %v", err)
	}
	if emptyNode := findNodeByID(view0.Root, "cli-profiles-empty"); emptyNode == nil {
		t.Fatal("expected empty profiles hint with zero pre-baked profiles")
	}
	if pill := findNodeByID(view0.Root, "cli-agent-status-claude_code"); pill == nil || pill.Props["label"] != "未接入" {
		t.Fatalf("expected claude_code status 未接入, got %+v", pill)
	}
	if pill := findNodeByID(view0.Root, "cli-agent-status-gemini_cli"); pill == nil || pill.Props["label"] != "未安装" {
		t.Fatalf("expected gemini_cli status 未安装, got %+v", pill)
	}

	// 2. Dry-Run Diff Preview via SDUI event does not modify disk.
	diffResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:setup",
		ActionID:   "preview_diff:claude_code",
		FormValues: map[string]any{"api_key": "mt_sk_sdui_key"},
	})
	if err != nil || diffResp.Root == nil {
		t.Fatalf("preview_diff failed: %v", err)
	}
	diffEd := findNodeByID(diffResp.Root, "cli-diff-preview-editor")
	if diffEd == nil || !strings.Contains(asString(diffEd.Props["value"]), "ANTHROPIC_BASE_URL") {
		t.Fatalf("expected diff preview editor containing ANTHROPIC_BASE_URL, got %+v", diffEd)
	}
	if !bytes.Equal(mustRead(t, claudePath), claudeOrig) {
		t.Fatal("preview_diff must not modify claude settings.json on disk")
	}

	// 3. Wire Claude Code and Codex CLI via SDUI events.
	wireClaude, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:setup",
		ActionID: "wire_agent:claude_code",
		FormValues: map[string]any{
			"gateway_url": "http://127.0.0.1:3333",
			"api_key":     "mt_sk_work_key",
			"model":       "claude-sonnet-4-6",
		},
	})
	if err != nil || wireClaude.Root == nil {
		t.Fatalf("wire_agent claude_code: %v", err)
	}
	if pill := findNodeByID(wireClaude.Root, "cli-agent-status-claude_code"); pill == nil || pill.Props["label"] != "已接入" {
		t.Fatalf("expected claude_code status 已接入, got %+v", pill)
	}

	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:setup",
		ActionID: "wire_agent:codex_cli",
		FormValues: map[string]any{
			"gateway_url": "http://127.0.0.1:3333",
			"api_key":     "mt_sk_work_key",
			"model":       "gpt-5.4",
		},
	}); err != nil {
		t.Fatalf("wire_agent codex_cli: %v", err)
	}

	// 4. Save two named profiles ("work" and "deep-reasoning") in KV collection "profiles".
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:setup",
		ActionID: "save_profile",
		FormValues: map[string]any{
			"profile_name": "work",
			"gateway_url":  "http://127.0.0.1:3333",
			"api_key":      "mt_sk_work_key",
		},
	}); err != nil {
		t.Fatalf("save_profile work: %v", err)
	}

	saveDeep, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:setup",
		ActionID: "save_profile",
		FormValues: map[string]any{
			"profile_name": "deep-reasoning",
			"gateway_url":  "https://reasoning.myteam.dev",
			"profile_agents": map[string]any{
				"claude_code": map[string]any{"model": "claude-opus-4-6", "api_key_hint": "mt_sk_deep_key"},
				"codex_cli":   map[string]any{"model": "o3-pro", "api_key_hint": "mt_sk_deep_key"},
			},
		},
	})
	if err != nil || saveDeep.Root == nil {
		t.Fatalf("save_profile deep-reasoning: %v", err)
	}
	if row := findNodeByID(saveDeep.Root, "cli-profile-row-deep-reasoning"); row == nil {
		t.Fatal("expected deep-reasoning profile row rendered in setup page")
	}

	// 5. Apply "deep-reasoning" profile across all wired agents in one click!
	applyResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:setup",
		ActionID: "apply_profile:deep-reasoning",
	})
	if err != nil || applyResp.Root == nil {
		t.Fatalf("apply_profile deep-reasoning: %v", err)
	}
	if pill := findNodeByID(applyResp.Root, "cli-active-profile-pill"); pill == nil || pill.Props["label"] != "deep-reasoning" {
		t.Fatalf("expected active profile pill deep-reasoning, got %+v", pill)
	}

	// Verify both Claude Code and Codex CLI configs on disk updated to deep-reasoning settings.
	claudeAfter := mustRead(t, claudePath)
	if got, _ := GetJSONPath(claudeAfter, "model"); got != "claude-opus-4-6" {
		t.Fatalf("expected claude model claude-opus-4-6, got %v", got)
	}
	if got, _ := GetJSONPath(claudeAfter, "env.ANTHROPIC_BASE_URL"); got != "https://reasoning.myteam.dev" {
		t.Fatalf("expected claude base URL updated, got %v", got)
	}
	if got, _ := GetJSONPath(claudeAfter, "env.ANTHROPIC_AUTH_TOKEN"); got != "mt_sk_deep_key" {
		t.Fatalf("expected claude token updated from profile hint, got %v", got)
	}
	codexAfter := string(mustRead(t, codexPath))
	if got, _ := GetTOMLKey(codexAfter, "", "model"); got != "o3-pro" {
		t.Fatalf("expected codex model o3-pro, got %q", got)
	}
	if got, _ := GetTOMLKey(codexAfter, "model_providers.mytoken", "base_url"); got != "https://reasoning.myteam.dev/v1" {
		t.Fatalf("expected codex base_url updated, got %q", got)
	}

	// 6. Lossless restore STILL restores exact original pre-myToken bytes even after profile switch!
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:setup",
		ActionID: "restore_agent:claude_code",
	}); err != nil {
		t.Fatalf("restore_agent claude_code: %v", err)
	}
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:setup",
		ActionID: "restore_agent:codex_cli",
	}); err != nil {
		t.Fatalf("restore_agent codex_cli: %v", err)
	}
	if !bytes.Equal(mustRead(t, claudePath), claudeOrig) {
		t.Fatalf("claude settings not restored byte-for-byte after profile switch")
	}
	if !bytes.Equal(mustRead(t, codexPath), codexOrig) {
		t.Fatalf("codex config.toml not restored byte-for-byte after profile switch")
	}

	// 7. Delete profile cleans up UI & KV.
	delResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:setup",
		ActionID: "delete_profile:deep-reasoning",
	})
	if err != nil || delResp.Root == nil {
		t.Fatalf("delete_profile failed: %v", err)
	}
	if findNodeByID(delResp.Root, "cli-profile-row-deep-reasoning") != nil {
		t.Fatal("expected deleted profile row removed")
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}
