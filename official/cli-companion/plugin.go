package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical manifest identifier for the CLI companion plugin.
	PluginID = "mytoken-cli-companion"

	// Supported Coding-Agent client identifiers.
	ClientClaudeCode = "claude_code"
	ClientCodexCLI   = "codex_cli"
	ClientOpenCode   = "opencode"
	ClientCursor     = "cursor"

	DefaultGatewayURL = "http://127.0.0.1:3333"
	DefaultKeyHolder  = "mt_sk_YOUR_API_KEY"

	kvCollection = "cli_companion"
	kvKeyState   = "state"
)

// ClientSpec describes display metadata and generated setup snippets for one coding agent.
type ClientSpec struct {
	ID           string
	Label        string
	EnvVars      string
	ConfigPath   string
	ProtocolHint string
}

var supportedClients = []ClientSpec{
	{
		ID:           ClientClaudeCode,
		Label:        "Claude Code",
		EnvVars:      "ANTHROPIC_BASE_URL, ANTHROPIC_AUTH_TOKEN",
		ConfigPath:   "~/.claude/settings.json",
		ProtocolHint: "Anthropic Messages (/v1/messages)",
	},
	{
		ID:           ClientCodexCLI,
		Label:        "Codex CLI",
		EnvVars:      "OPENAI_BASE_URL, OPENAI_API_KEY",
		ConfigPath:   "~/.codex/config.toml",
		ProtocolHint: "OpenAI Responses (/v1/responses)",
	},
	{
		ID:           ClientOpenCode,
		Label:        "OpenCode",
		EnvVars:      "OPENAI_BASE_URL, OPENAI_API_KEY, ANTHROPIC_BASE_URL",
		ConfigPath:   "~/.config/opencode/opencode.json",
		ProtocolHint: "OpenAI / Anthropic Dual Protocol",
	},
	{
		ID:           ClientCursor,
		Label:        "Cursor",
		EnvVars:      "OPENAI_BASE_URL, OPENAI_API_KEY",
		ConfigPath:   "~/.cursor/mytoken-env.sh",
		ProtocolHint: "OpenAI Chat Completions (/v1/chat/completions)",
	},
	{
		ID:           ClientGeminiCLI,
		Label:        "Gemini CLI",
		EnvVars:      "GEMINI_API_KEY, GOOGLE_GEMINI_BASE_URL",
		ConfigPath:   "~/.gemini/.env",
		ProtocolHint: "Gemini GenerateContent (/v1beta)",
	},
}

// CompanionState persists user preferences and menu bar proxy toggles in plugin KV.
type CompanionState struct {
	GatewayURL         string `json:"gateway_url"`
	SelectedClient     string `json:"selected_client"`
	ClaudeProxyEnabled bool   `json:"claude_proxy_enabled"`
	CodexProxyEnabled  bool   `json:"codex_proxy_enabled"`
	LastKeyContextID   string `json:"last_key_context_id,omitempty"`
	DefaultModel       string `json:"default_model,omitempty"`
	ActiveProfile      string `json:"active_profile,omitempty"`
}

// SnippetBundle holds the generated shell export commands and structured config file content.
type SnippetBundle struct {
	Client       ClientSpec
	ShellSnippet string
	ConfigFile   string
	ConfigLang   string
}

// CLICompanionPlugin implements myToken's Coding-Agent Companion SDUI slots,
// format-preserving config wiring, stash/restore, drift detection, and profile switching.
type CLICompanionPlugin struct {
	mu       sync.RWMutex
	state    CompanionState
	loaded   bool
	stash    *StashStore
	profiles *ProfileStore
}

// NewCLICompanionPlugin constructs a CLICompanionPlugin rooted at the current user's home directory.
func NewCLICompanionPlugin() *CLICompanionPlugin {
	home, _ := os.UserHomeDir()
	return NewCLICompanionPluginWithHome(home, nil)
}

// NewCLICompanionPluginWithHome constructs a CLICompanionPlugin using an explicit homeDir
// and optional lookPath resolver (used in tests with t.TempDir() so real $HOME is never touched).
func NewCLICompanionPluginWithHome(homeDir string, lookPath func(string) (string, error)) *CLICompanionPlugin {
	return &CLICompanionPlugin{
		state:    defaultState(),
		stash:    NewStashStore(homeDir, lookPath),
		profiles: NewProfileStore(),
	}
}

// Stash returns the plugin's StashStore for direct config wiring, drift detection, and dry-run previews.
func (p *CLICompanionPlugin) Stash() *StashStore {
	return p.stash
}

// Profiles returns the plugin's ProfileStore for multi-profile management.
func (p *CLICompanionPlugin) Profiles() *ProfileStore {
	return p.profiles
}

func defaultState() CompanionState {
	return CompanionState{
		GatewayURL:         DefaultGatewayURL,
		SelectedClient:     ClientClaudeCode,
		ClaudeProxyEnabled: true,
		CodexProxyEnabled:  true,
	}
}

// Handler wires the CLICompanionPlugin into sidecar.Server.
func (p *CLICompanionPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		UI:     p,
		OnInit: p.OnInit,
		OnHealth: func(_ context.Context) error {
			return nil
		},
	}
}

// OnInit applies host config defaults and hydrates persisted state from plugin KV.
func (p *CLICompanionPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	st := defaultState()
	if cfg != nil {
		if gw := normalizeGatewayURL(asString(cfg["gateway_url"])); gw != "" {
			st.GatewayURL = gw
		}
		if cli := resolveClientID(cfg["default_client"]); cli != "" {
			st.SelectedClient = cli
		}
	}
	p.state = st
	p.mu.Unlock()

	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// GenerateSnippets builds exact environment exports and config files for a coding agent client.
func GenerateSnippets(clientID, gatewayURL, apiKey string) SnippetBundle {
	gw := normalizeGatewayURL(gatewayURL)
	if gw == "" {
		gw = DefaultGatewayURL
	}
	key := strings.TrimSpace(apiKey)
	if key == "" {
		key = DefaultKeyHolder
	}

	spec := findClientSpec(clientID)
	switch spec.ID {
	case ClientCodexCLI:
		tomlCfg := fmt.Sprintf(`model_provider = "mytoken"
model = "gpt-5.4"

[model_providers.mytoken]
name = "myToken Gateway"
base_url = "%s/v1"
env_key = "OPENAI_API_KEY"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
`, gw)
		shell := fmt.Sprintf(`# Codex CLI — route OpenAI Responses through myToken
export OPENAI_BASE_URL="%s/v1"
export OPENAI_API_KEY="%s"

# Write ~/.codex/config.toml
mkdir -p ~/.codex
cat <<'EOF' > ~/.codex/config.toml
%sEOF
codex`, gw, key, tomlCfg)
		return SnippetBundle{
			Client:       spec,
			ShellSnippet: shell,
			ConfigFile:   strings.TrimSpace(tomlCfg),
			ConfigLang:   "toml",
		}

	case ClientOpenCode:
		jsonCfg := fmt.Sprintf(`{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "mytoken": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "myToken Gateway",
      "options": {
        "baseURL": "%s/v1",
        "apiKey": "{env:OPENAI_API_KEY}"
      },
      "models": {
        "claude-sonnet-4-6": { "name": "Claude Sonnet 4.6 (myToken)" },
        "gpt-5.4": { "name": "GPT-5.4 (myToken)" }
      }
    }
  }
}`, gw)
		shell := fmt.Sprintf(`# OpenCode — configure OpenAI & Anthropic compatible gateway
export OPENAI_BASE_URL="%s/v1"
export OPENAI_API_KEY="%s"
export ANTHROPIC_BASE_URL="%s"
export ANTHROPIC_AUTH_TOKEN="%s"

# Write ~/.config/opencode/opencode.json
mkdir -p ~/.config/opencode
cat <<'EOF' > ~/.config/opencode/opencode.json
%s
EOF
opencode`, gw, key, gw, key, jsonCfg)
		return SnippetBundle{
			Client:       spec,
			ShellSnippet: shell,
			ConfigFile:   jsonCfg,
			ConfigLang:   "json",
		}

	case ClientCursor:
		jsonCfg := fmt.Sprintf(`{
  "override_openai_base_url": "%s/v1",
  "openai_api_key": "%s",
  "recommended_models": ["claude-sonnet-4-6", "gpt-5.4"]
}`, gw, key)
		shell := fmt.Sprintf(`# Cursor IDE — Open Settings -> Models -> Override OpenAI Base URL
# Override OpenAI Base URL: %s/v1
# OpenAI API Key:           %s
export OPENAI_BASE_URL="%s/v1"
export OPENAI_API_KEY="%s"`, gw, key, gw, key)
		return SnippetBundle{
			Client:       spec,
			ShellSnippet: shell,
			ConfigFile:   jsonCfg,
			ConfigLang:   "json",
		}

	case ClientGeminiCLI:
		envCfg := fmt.Sprintf(`GEMINI_API_KEY="%s" %s
GOOGLE_GEMINI_BASE_URL="%s" %s`, key, ManagedMarker, gw, ManagedMarker)
		shell := fmt.Sprintf(`# Gemini CLI — route Gemini API through myToken
export GEMINI_API_KEY="%s"
export GOOGLE_GEMINI_BASE_URL="%s"
gemini`, key, gw)
		return SnippetBundle{
			Client:       spec,
			ShellSnippet: shell,
			ConfigFile:   envCfg,
			ConfigLang:   "dotenv",
		}

	default: // ClientClaudeCode
		jsonCfg := fmt.Sprintf(`{
  "env": {
    "ANTHROPIC_BASE_URL": "%s",
    "ANTHROPIC_AUTH_TOKEN": "%s"
  }
}`, gw, key)
		shell := fmt.Sprintf(`# Claude Code — route Anthropic Messages through myToken
export ANTHROPIC_BASE_URL="%s"
export ANTHROPIC_AUTH_TOKEN="%s"
claude`, gw, key)
		return SnippetBundle{
			Client:       spec,
			ShellSnippet: shell,
			ConfigFile:   jsonCfg,
			ConfigLang:   "json",
		}
	}
}

// GetPatches returns no host UI patches (this plugin uses named UI slots and a dedicated page).
func (p *CLICompanionPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{}, nil
}

// RenderView renders keys.row.actions, desktop.menubar.quick_rows, or the /ext/mytoken-cli-companion/setup page.
func (p *CLICompanionPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch {
	case req.SlotID == sdui.SlotKeysRowActions || req.ViewID == "slot:"+string(sdui.SlotKeysRowActions):
		root := p.buildKeysRowAction(req.ContextID)
		return sdui.Response(&root), nil

	case req.SlotID == sdui.SlotDesktopMenuBarQuickRows || req.ViewID == "slot:"+string(sdui.SlotDesktopMenuBarQuickRows):
		root := p.buildMenuBarQuickRows()
		return sdui.Response(&root), nil

	default:
		keyHint := ""
		if req.Params != nil {
			keyHint = asString(req.Params["api_key"])
		}
		if keyHint == "" && req.ContextID != "" {
			keyHint = keyPlaceholderForContext(req.ContextID)
		}
		root := p.buildSetupPage(ctx, host, keyHint, nil)
		return sdui.Response(&root), nil
	}
}

// HandleEvent handles one-click CLI snippet opening, client tab switching, setup updates,
// menu bar toggles, live agent wiring/restore/dry-run diffs, and multi-profile switching.
func (p *CLICompanionPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	rawAction := strings.TrimSpace(ev.ActionID)
	action, actionArg := splitActionID(rawAction)

	switch action {
	case "open_cli_config":
		p.mu.Lock()
		if ev.ContextID != "" {
			p.state.LastKeyContextID = ev.ContextID
		}
		if cli := extractClientFromForm(ev.FormValues); cli != "" {
			p.state.SelectedClient = cli
		}
		st := p.state
		p.mu.Unlock()
		if err := p.persistState(ctx, host, st); err != nil {
			return nil, err
		}
		apiKey := resolveAPIKey(ev.FormValues, ev.ContextID)
		card := p.buildQuickSnippetCard(st, apiKey, ev.ContextID)
		return sdui.Response(&card).WithToast("已生成 CLI 接入配置片段", sdui.ToneSuccess), nil

	case "select_client":
		cli := extractClientFromForm(ev.FormValues)
		p.mu.Lock()
		if cli != "" {
			p.state.SelectedClient = cli
		}
		if gw := normalizeGatewayURL(asString(ev.FormValues["gateway_url"])); gw != "" {
			p.state.GatewayURL = gw
		}
		st := p.state
		p.mu.Unlock()
		if err := p.persistState(ctx, host, st); err != nil {
			return nil, err
		}
		apiKey := resolveAPIKey(ev.FormValues, firstNonEmpty(ev.ContextID, st.LastKeyContextID))
		if isKeysRowView(ev.ViewID) {
			card := p.buildQuickSnippetCard(st, apiKey, firstNonEmpty(ev.ContextID, st.LastKeyContextID))
			return sdui.Response(&card).WithToast("已切换至 "+findClientSpec(st.SelectedClient).Label, sdui.ToneNeutral), nil
		}
		root := p.buildSetupPage(ctx, host, apiKey, nil)
		return sdui.Response(&root).WithToast("已切换至 "+findClientSpec(st.SelectedClient).Label, sdui.ToneNeutral), nil

	case "save_setup":
		p.mu.Lock()
		if gw := normalizeGatewayURL(asString(ev.FormValues["gateway_url"])); gw != "" {
			p.state.GatewayURL = gw
		}
		if cli := extractClientFromForm(ev.FormValues); cli != "" {
			p.state.SelectedClient = cli
		}
		if m := strings.TrimSpace(asString(ev.FormValues["default_model"])); m != "" {
			p.state.DefaultModel = m
		}
		st := p.state
		p.mu.Unlock()
		if err := p.persistState(ctx, host, st); err != nil {
			return nil, err
		}
		apiKey := resolveAPIKey(ev.FormValues, ev.ContextID)
		root := p.buildSetupPage(ctx, host, apiKey, nil)
		return sdui.Response(&root).WithToast("CLI 接入配置已更新", sdui.ToneSuccess), nil

	case "toggle_claude_proxy":
		p.mu.Lock()
		if v, ok := ev.FormValues["claude_proxy_enabled"].(bool); ok {
			p.state.ClaudeProxyEnabled = v
		} else {
			p.state.ClaudeProxyEnabled = !p.state.ClaudeProxyEnabled
		}
		enabled := p.state.ClaudeProxyEnabled
		st := p.state
		p.mu.Unlock()
		if err := p.persistState(ctx, host, st); err != nil {
			return nil, err
		}
		if host != nil {
			_ = host.Log(ctx, "info", fmt.Sprintf("claude_code proxy toggled enabled=%v", enabled))
		}
		msg := "Claude Code 代理已暂停"
		tone := sdui.ToneWarning
		if enabled {
			msg = "Claude Code 代理已启用"
			tone = sdui.ToneSuccess
		}
		if isMenuBarView(ev.ViewID) {
			root := p.buildMenuBarQuickRows()
			return sdui.Response(&root).WithToast(msg, tone), nil
		}
		root := p.buildSetupPage(ctx, host, resolveAPIKey(ev.FormValues, ev.ContextID), nil)
		return sdui.Response(&root).WithToast(msg, tone), nil

	case "toggle_codex_proxy":
		p.mu.Lock()
		if v, ok := ev.FormValues["codex_proxy_enabled"].(bool); ok {
			p.state.CodexProxyEnabled = v
		} else {
			p.state.CodexProxyEnabled = !p.state.CodexProxyEnabled
		}
		enabled := p.state.CodexProxyEnabled
		st := p.state
		p.mu.Unlock()
		if err := p.persistState(ctx, host, st); err != nil {
			return nil, err
		}
		if host != nil {
			_ = host.Log(ctx, "info", fmt.Sprintf("codex_cli proxy toggled enabled=%v", enabled))
		}
		msg := "Codex CLI 代理已暂停"
		tone := sdui.ToneWarning
		if enabled {
			msg = "Codex CLI 代理已启用"
			tone = sdui.ToneSuccess
		}
		if isMenuBarView(ev.ViewID) {
			root := p.buildMenuBarQuickRows()
			return sdui.Response(&root).WithToast(msg, tone), nil
		}
		root := p.buildSetupPage(ctx, host, resolveAPIKey(ev.FormValues, ev.ContextID), nil)
		return sdui.Response(&root).WithToast(msg, tone), nil

	case "preview_diff":
		agentID := firstNonEmpty(actionArg, asString(ev.FormValues["agent_id"]), p.snapshotState().SelectedClient)
		mode := firstNonEmpty(asString(ev.FormValues["diff_mode"]), DryRunWire)
		apiKey := resolveAPIKey(ev.FormValues, ev.ContextID)
		st := p.snapshotState()
		gw := firstNonEmpty(normalizeGatewayURL(asString(ev.FormValues["gateway_url"])), st.GatewayURL)
		model := firstNonEmpty(strings.TrimSpace(asString(ev.FormValues["model"])), strings.TrimSpace(asString(ev.FormValues["default_model"])), st.DefaultModel)

		preview, err := p.stash.DryRunDiff(ctx, host, agentID, mode, WireOptions{
			GatewayURL: gw,
			APIKey:     apiKey,
			Model:      model,
		})
		if err != nil {
			root := p.buildSetupPage(ctx, host, apiKey, nil)
			return sdui.Response(&root).WithToast("Diff 预览失败: "+err.Error(), sdui.ToneDanger), nil
		}
		root := p.buildSetupPage(ctx, host, apiKey, preview)
		return sdui.Response(&root).WithToast("已生成 Dry-Run Diff 预览（未修改磁盘）", sdui.ToneNeutral), nil

	case "wire_agent":
		agentID := firstNonEmpty(actionArg, asString(ev.FormValues["agent_id"]), p.snapshotState().SelectedClient)
		apiKey := resolveAPIKey(ev.FormValues, ev.ContextID)
		st := p.snapshotState()
		gw := firstNonEmpty(normalizeGatewayURL(asString(ev.FormValues["gateway_url"])), st.GatewayURL)
		model := firstNonEmpty(strings.TrimSpace(asString(ev.FormValues["model"])), strings.TrimSpace(asString(ev.FormValues["default_model"])), st.DefaultModel)

		if _, err := p.stash.WireAgent(ctx, host, agentID, WireOptions{
			GatewayURL: gw,
			APIKey:     apiKey,
			Model:      model,
		}); err != nil {
			root := p.buildSetupPage(ctx, host, apiKey, nil)
			return sdui.Response(&root).WithToast("接管失败: "+err.Error(), sdui.ToneDanger), nil
		}
		if host != nil {
			_ = host.Log(ctx, "info", fmt.Sprintf("wired coding agent=%s gateway=%s", agentID, gw))
		}
		root := p.buildSetupPage(ctx, host, apiKey, nil)
		return sdui.Response(&root).WithToast("已无损接管 "+findClientSpec(agentID).Label+" 配置", sdui.ToneSuccess), nil

	case "restore_agent":
		agentID := firstNonEmpty(actionArg, asString(ev.FormValues["agent_id"]), p.snapshotState().SelectedClient)
		apiKey := resolveAPIKey(ev.FormValues, ev.ContextID)
		if err := p.stash.Disconnect(ctx, host, agentID); err != nil {
			root := p.buildSetupPage(ctx, host, apiKey, nil)
			return sdui.Response(&root).WithToast("还原失败: "+err.Error(), sdui.ToneDanger), nil
		}
		if host != nil {
			_ = host.Log(ctx, "info", fmt.Sprintf("restored coding agent=%s from stash", agentID))
		}
		root := p.buildSetupPage(ctx, host, apiKey, nil)
		return sdui.Response(&root).WithToast("已无损还原 "+findClientSpec(agentID).Label+" 原始配置", sdui.ToneSuccess), nil

	case "save_profile":
		apiKey := resolveAPIKey(ev.FormValues, ev.ContextID)
		name := strings.TrimSpace(asString(ev.FormValues["profile_name"]))
		desc := strings.TrimSpace(asString(ev.FormValues["profile_description"]))
		model := strings.TrimSpace(asString(ev.FormValues["profile_model"]))
		st := p.snapshotState()
		gw := firstNonEmpty(normalizeGatewayURL(asString(ev.FormValues["gateway_url"])), st.GatewayURL)

		entries := make(map[string]AgentProfileEntry)
		for _, target := range p.stash.Targets() {
			status := p.stash.DetectStatus(ctx, host, target.ID)
			if status == StatusWired || status == StatusDrifted {
				entryModel := model
				if entryModel == "" {
					if rec, ok, _ := p.stash.LoadStash(ctx, host, target.ID); ok && rec != nil && rec.Model != "" {
						entryModel = rec.Model
					}
				}
				keyHint := ""
				if apiKey != "" && apiKey != DefaultKeyHolder {
					keyHint = apiKey
				}
				entries[target.ID] = AgentProfileEntry{
					Model:      entryModel,
					APIKeyHint: keyHint,
					GatewayURL: gw,
				}
			}
		}
		// Allow explicit per-agent overrides via FormValues["profile_agents"] if passed programmatically.
		if rawAgents, ok := ev.FormValues["profile_agents"].(map[string]any); ok {
			for aID, rawCfg := range rawAgents {
				if cfgMap, ok := rawCfg.(map[string]any); ok {
					entries[aID] = AgentProfileEntry{
						Model:      strings.TrimSpace(asString(cfgMap["model"])),
						APIKeyHint: strings.TrimSpace(asString(cfgMap["api_key_hint"])),
						GatewayURL: normalizeGatewayURL(asString(cfgMap["gateway_url"])),
					}
				}
			}
		}
		// If no agents are currently wired yet and user provided a model, bind to selected client.
		if len(entries) == 0 && model != "" {
			keyHint := ""
			if apiKey != "" && apiKey != DefaultKeyHolder {
				keyHint = apiKey
			}
			entries[st.SelectedClient] = AgentProfileEntry{
				Model:      model,
				APIKeyHint: keyHint,
				GatewayURL: gw,
			}
		}

		prof, err := p.profiles.SaveProfile(ctx, host, AgentProfile{
			Name:        name,
			Description: desc,
			GatewayURL:  gw,
			Agents:      entries,
		})
		if err != nil {
			root := p.buildSetupPage(ctx, host, apiKey, nil)
			return sdui.Response(&root).WithToast("保存配置方案失败: "+err.Error(), sdui.ToneDanger), nil
		}
		root := p.buildSetupPage(ctx, host, apiKey, nil)
		return sdui.Response(&root).WithToast("已保存配置方案「"+prof.Name+"」", sdui.ToneSuccess), nil

	case "apply_profile":
		apiKey := resolveAPIKey(ev.FormValues, ev.ContextID)
		name := firstNonEmpty(actionArg, strings.TrimSpace(asString(ev.FormValues["profile_name"])))
		st := p.snapshotState()
		applied, err := p.profiles.ApplyProfile(ctx, host, p.stash, name, st.GatewayURL, apiKey)
		if err != nil {
			root := p.buildSetupPage(ctx, host, apiKey, nil)
			return sdui.Response(&root).WithToast("应用方案失败: "+err.Error(), sdui.ToneDanger), nil
		}
		p.mu.Lock()
		p.state.ActiveProfile = name
		nextSt := p.state
		p.mu.Unlock()
		_ = p.persistState(ctx, host, nextSt)

		root := p.buildSetupPage(ctx, host, apiKey, nil)
		msg := fmt.Sprintf("已切换至方案「%s」（同步 %d 个客户端）", name, len(applied))
		return sdui.Response(&root).WithToast(msg, sdui.ToneSuccess), nil

	case "delete_profile":
		apiKey := resolveAPIKey(ev.FormValues, ev.ContextID)
		name := firstNonEmpty(actionArg, strings.TrimSpace(asString(ev.FormValues["profile_name"])))
		if err := p.profiles.DeleteProfile(ctx, host, name); err != nil {
			root := p.buildSetupPage(ctx, host, apiKey, nil)
			return sdui.Response(&root).WithToast("删除方案失败: "+err.Error(), sdui.ToneDanger), nil
		}
		p.mu.Lock()
		if p.state.ActiveProfile == name {
			p.state.ActiveProfile = ""
		}
		nextSt := p.state
		p.mu.Unlock()
		_ = p.persistState(ctx, host, nextSt)

		root := p.buildSetupPage(ctx, host, apiKey, nil)
		return sdui.Response(&root).WithToast("已删除配置方案「"+name+"」", sdui.ToneNeutral), nil

	case "open_setup_page":
		return sdui.Response(nil).WithNavigate("/ext/" + PluginID + "/setup"), nil

	default:
		root := p.buildSetupPage(ctx, host, resolveAPIKey(ev.FormValues, ev.ContextID), nil)
		return sdui.Response(&root), nil
	}
}

func (p *CLICompanionPlugin) buildKeysRowAction(contextID string) sdui.UINode {
	id := "cli-row-config-btn"
	if contextID != "" {
		id += "-" + contextID
	}
	return sdui.Button("一键配置 CLI", "open_cli_config", sdui.ToneAccent).
		WithID(id).
		WithProp("label_zh", "一键配置 CLI").
		WithProp("label_en", "Configure CLI")
}

func (p *CLICompanionPlugin) buildQuickSnippetCard(st CompanionState, apiKey, contextID string) sdui.UINode {
	bundle := GenerateSnippets(st.SelectedClient, st.GatewayURL, apiKey)
	labels, selIdx := clientSegmentedOptions(bundle.Client.ID)

	subtitle := "复制以下环境变量或配置文件即可立即接入 myToken 网关"
	if contextID != "" {
		subtitle = fmt.Sprintf("Key 上下文: %s · 选择目标 Coding-Agent 即可复制导出命令", contextID)
	}

	return sdui.MesoCard("一键配置 CLI",
		sdui.Row(
			sdui.Segmented("cli_client", labels, bundle.Client.Label).
				WithProp("value", selIdx).
				WithAction("select_client").
				WithID("cli-quick-client-seg"),
			sdui.Spacer(0),
			sdui.StatusPill(bundle.Client.ProtocolHint, sdui.ToneAccent),
		),
		sdui.KeyValueRow("环境变量", bundle.Client.EnvVars),
		sdui.KeyValueRow("配置文件路径", bundle.Client.ConfigPath),
		codeEditorNode("cli-quick-snippet-editor", "cli_snippet", bundle.ShellSnippet, "bash", 200),
		sdui.Row(
			sdui.Text("提示：将 placeholder 替换为创建 Key 时展示的明文密钥。").WithProp("muted", true),
			sdui.Spacer(0),
			sdui.Button("打开完整 CLI 接入助手", "open_setup_page", sdui.ToneNeutral).WithID("cli-open-full-setup-btn"),
		),
	).WithID("cli-quick-snippet-card").
		WithProp("subtitle", subtitle).
		WithProp("badge", bundle.Client.Label).
		WithTone(sdui.ToneAccent)
}

func (p *CLICompanionPlugin) buildMenuBarQuickRows() sdui.UINode {
	st := p.snapshotState()

	claudeStatus, claudeTone := proxyStatusPill(st.ClaudeProxyEnabled)
	codexStatus, codexTone := proxyStatusPill(st.CodexProxyEnabled)

	return sdui.Column(
		sdui.SettingRow("Claude Code 代理", st.GatewayURL,
			sdui.Row(
				sdui.StatusPill(claudeStatus, claudeTone).WithID("menubar-claude-pill"),
				sdui.Switch("claude_proxy_enabled", st.ClaudeProxyEnabled).
					WithAction("toggle_claude_proxy").
					WithID("menubar-claude-switch"),
			),
		).WithID("menubar-claude-row"),
		sdui.Divider(),
		sdui.SettingRow("Codex CLI 代理", st.GatewayURL+"/v1",
			sdui.Row(
				sdui.StatusPill(codexStatus, codexTone).WithID("menubar-codex-pill"),
				sdui.Switch("codex_proxy_enabled", st.CodexProxyEnabled).
					WithAction("toggle_codex_proxy").
					WithID("menubar-codex-switch"),
			),
		).WithID("menubar-codex-row"),
	).WithID("cli-menubar-quick-rows").WithProp("gap", 6)
}

func (p *CLICompanionPlugin) buildSetupPage(ctx context.Context, host *sidecar.HostClient, apiKey string, preview *DiffPreview) sdui.UINode {
	st := p.snapshotState()
	keyVal := strings.TrimSpace(apiKey)
	if keyVal == "" {
		keyVal = DefaultKeyHolder
	}
	bundle := GenerateSnippets(st.SelectedClient, st.GatewayURL, keyVal)
	labels, selIdx := clientSegmentedOptions(bundle.Client.ID)

	claudeStatus, claudeTone := proxyStatusPill(st.ClaudeProxyEnabled)
	codexStatus, codexTone := proxyStatusPill(st.CodexProxyEnabled)

	kpiGrid := sdui.Grid(3,
		sdui.KpiMetric("网关端点", st.GatewayURL, "myToken Gateway", sdui.ToneAccent).WithID("cli-kpi-gateway"),
		sdui.KpiMetric("Claude Code 代理", claudeStatus, "ANTHROPIC_BASE_URL", claudeTone).WithID("cli-kpi-claude"),
		sdui.KpiMetric("Codex CLI 代理", codexStatus, "OPENAI_BASE_URL + config.toml", codexTone).WithID("cli-kpi-codex"),
	).WithID("cli-setup-kpi-grid")

	paramsCard := sdui.MesoCard("网关与密钥参数",
		sdui.SettingRow("myToken 网关地址", "本机默认 http://127.0.0.1:3333，也可填写远端节点域名",
			sdui.Input("gateway_url", DefaultGatewayURL, st.GatewayURL).WithProp("width", 260).WithID("cli-gateway-input"),
		),
		sdui.Divider(),
		sdui.SettingRow("API Key（用于填充导出脚本与无损接管）", "留空则使用安全占位符，不会上传到远端",
			sdui.Input("api_key", DefaultKeyHolder, keyVal).WithProp("width", 260).WithID("cli-apikey-input"),
		),
		sdui.Divider(),
		sdui.SettingRow("默认模型覆盖（可选）", "留空保留各客户端原有模型设置",
			sdui.Input("default_model", "例如 claude-sonnet-4-6 / gpt-5.4", st.DefaultModel).WithProp("width", 260).WithID("cli-model-input"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Spacer(0),
			sdui.Button("刷新配置片段", "save_setup", sdui.ToneAccent).WithID("cli-save-setup-btn"),
		),
	).WithID("cli-params-card")

	agentsCard := p.buildDetectedAgentsCard(ctx, host)
	profilesCard := p.buildProfilesCard(ctx, host, st)

	togglesCard := sdui.MesoCard("桌面菜单栏代理开关同步",
		sdui.SettingRow("Claude Code 代理", "与 desktop.menubar.quick_rows 实时共享 KV 状态",
			sdui.Switch("claude_proxy_enabled", st.ClaudeProxyEnabled).
				WithAction("toggle_claude_proxy").
				WithID("cli-page-claude-switch"),
		),
		sdui.Divider(),
		sdui.SettingRow("Codex CLI 代理", "与 desktop.menubar.quick_rows 实时共享 KV 状态",
			sdui.Switch("codex_proxy_enabled", st.CodexProxyEnabled).
				WithAction("toggle_codex_proxy").
				WithID("cli-page-codex-switch"),
		),
	).WithID("cli-toggles-card")

	snippetCard := sdui.MesoCard("CLI 接入助手 — 环境变量与配置文件",
		sdui.Row(
			sdui.Segmented("cli_client", labels, bundle.Client.Label).
				WithProp("value", selIdx).
				WithAction("select_client").
				WithID("cli-setup-client-seg"),
			sdui.Spacer(0),
			sdui.StatusPill(bundle.Client.ProtocolHint, sdui.ToneAccent),
		),
		sdui.KeyValueRow("所需环境变量", bundle.Client.EnvVars),
		sdui.KeyValueRow("配置文件位置", bundle.Client.ConfigPath),
		sdui.Text("终端一键导出脚本 (Shell Export)").WithProp("variant", "heading"),
		codeEditorNode("cli-setup-shell-editor", "cli_snippet", bundle.ShellSnippet, "bash", 220),
		sdui.Text("持久化配置文件内容 ("+bundle.Client.ConfigPath+")").WithProp("variant", "heading"),
		codeEditorNode("cli-setup-config-editor", "cli_config_file", bundle.ConfigFile, bundle.ConfigLang, 170),
	).WithID("cli-setup-snippet-card").WithProp("badge", bundle.Client.Label)

	children := []sdui.UINode{
		kpiGrid,
		paramsCard,
		agentsCard,
	}
	if preview != nil {
		children = append(children, buildDiffPreviewCard(preview))
	}
	children = append(children, profilesCard, togglesCard, snippetCard)

	return sdui.Column(children...).WithID("cli-setup-root").WithProp("gap", 12)
}

func (p *CLICompanionPlugin) buildDetectedAgentsCard(ctx context.Context, host *sidecar.HostClient) sdui.UINode {
	targets := p.stash.Targets()
	rows := make([]sdui.UINode, 0, len(targets)*2)
	wiredCount := 0
	for i, target := range targets {
		status := p.stash.DetectStatus(ctx, host, target.ID)
		if status == StatusWired {
			wiredCount++
		}
		badgeText, badgeTone := agentStatusBadge(status)

		actions := sdui.Row(
			sdui.StatusPill(badgeText, badgeTone).WithID("cli-agent-status-"+target.ID),
			sdui.Button("预览 Diff", "preview_diff:"+target.ID, sdui.ToneNeutral).WithID("cli-agent-diff-"+target.ID),
			sdui.Button("一键接管", "wire_agent:"+target.ID, sdui.ToneAccent).WithID("cli-agent-wire-"+target.ID),
			sdui.Button("无损还原", "restore_agent:"+target.ID, sdui.ToneWarning).WithID("cli-agent-restore-"+target.ID),
		).WithProp("gap", 6)

		rows = append(rows, sdui.SettingRow(
			target.Label,
			target.DisplayLoc,
			actions,
		).WithID("cli-agent-row-"+target.ID))

		if i < len(targets)-1 {
			rows = append(rows, sdui.Divider())
		}
	}

	return sdui.MesoCard("Coding-Agent 自动检测与无损接管", rows...).
		WithID("cli-agents-card").
		WithProp("subtitle", "接管前自动暂存原始配置，支持实时漂移检测、Dry-Run Diff 预览与字节级无损还原").
		WithProp("badge", fmt.Sprintf("已接入 %d/%d", wiredCount, len(targets)))
}

func buildDiffPreviewCard(preview *DiffPreview) sdui.UINode {
	diffText := preview.UnifiedDiff
	if !preview.HasChanges {
		diffText = fmt.Sprintf("# %s (%s): 当前文件与目标状态一致，无变更", preview.DisplayLoc, preview.Mode)
	}
	modeLabel := "接管预览 (wire)"
	if preview.Mode == DryRunRestore {
		modeLabel = "还原预览 (restore)"
	}
	return sdui.MesoCard("Dry-Run Diff 预览 — "+preview.DisplayLoc,
		sdui.Row(
			sdui.StatusPill(modeLabel, sdui.ToneAccent),
			sdui.Text("只读预览模式：尚未写入或修改本地配置文件").WithProp("muted", true),
		).WithProp("gap", 8),
		codeEditorNode("cli-diff-preview-editor", "cli_diff_preview", diffText, "diff", 200),
	).WithID("cli-diff-preview-card").WithTone(sdui.ToneAccent)
}

func (p *CLICompanionPlugin) buildProfilesCard(ctx context.Context, host *sidecar.HostClient, st CompanionState) sdui.UINode {
	profiles := p.profiles.ListProfiles(ctx, host)
	children := make([]sdui.UINode, 0, len(profiles)*2+4)

	if st.ActiveProfile != "" {
		children = append(children, sdui.Row(
			sdui.Text("当前激活方案:"),
			sdui.StatusPill(st.ActiveProfile, sdui.ToneSuccess).WithID("cli-active-profile-pill"),
		).WithProp("gap", 8))
	}

	children = append(children,
		sdui.Row(
			sdui.Input("profile_name", "方案名称（如 work / personal）", "").WithProp("width", 180).WithID("cli-profile-name-input"),
			sdui.Input("profile_model", "统一模型（可选）", st.DefaultModel).WithProp("width", 180).WithID("cli-profile-model-input"),
			sdui.Spacer(0),
			sdui.Button("保存当前为方案", "save_profile", sdui.ToneAccent).WithID("cli-save-profile-btn"),
		).WithProp("gap", 8),
	)

	if len(profiles) == 0 {
		children = append(children,
			sdui.Divider(),
			sdui.Text("尚未创建配置方案。先接管任意客户端并点击「保存当前为方案」，即可一键在多个模型/网关环境间切换。").
				WithID("cli-profiles-empty").
				WithProp("muted", true),
		)
	} else {
		for _, prof := range profiles {
			summary := fmt.Sprintf("网关 %s · 覆盖 %d 个客户端", firstNonEmpty(prof.GatewayURL, DefaultGatewayURL), len(prof.Agents))
			if prof.Description != "" {
				summary = prof.Description + " · " + summary
			}
			children = append(children,
				sdui.Divider(),
				sdui.SettingRow(
					prof.Name,
					summary,
					sdui.Row(
						sdui.Button("一键切换应用", "apply_profile:"+prof.Name, sdui.ToneAccent).WithID("cli-apply-profile-"+prof.Name),
						sdui.Button("删除", "delete_profile:"+prof.Name, sdui.ToneDanger).WithID("cli-delete-profile-"+prof.Name),
					).WithProp("gap", 6),
				).WithID("cli-profile-row-"+prof.Name),
			)
		}
	}

	return sdui.MesoCard("多配置方案切换 (Multi-Profile Switcher)", children...).
		WithID("cli-profiles-card").
		WithProp("badge", fmt.Sprintf("%d 个方案", len(profiles)))
}

func agentStatusBadge(status string) (string, sdui.Tone) {
	switch status {
	case StatusWired:
		return "已接入", sdui.ToneSuccess
	case StatusDrifted:
		return "配置漂移", sdui.ToneWarning
	case StatusUnwired:
		return "未接入", sdui.ToneNeutral
	default:
		return "未安装", sdui.ToneNeutral
	}
}

func splitActionID(raw string) (action, arg string) {
	if idx := strings.IndexByte(raw, ':'); idx > 0 {
		return raw[:idx], strings.TrimSpace(raw[idx+1:])
	}
	return raw, ""
}

func codeEditorNode(id, bindKey, code, language string, height float64) sdui.UINode {
	return sdui.UINode{
		ID:      id,
		Kind:    sdui.NodeCodeEditor,
		BindKey: bindKey,
		Props: map[string]any{
			"value":     code,
			"code":      code,
			"language":  language,
			"read_only": true,
			"height":    height,
		},
	}
}

func (p *CLICompanionPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	p.mu.RLock()
	already := p.loaded
	p.mu.RUnlock()
	if !already {
		p.hydrateFromKV(ctx, host)
	}
}

func (p *CLICompanionPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvKeyState); err == nil && found && len(raw) > 0 {
		var st CompanionState
		if err := json.Unmarshal(raw, &st); err == nil {
			if normalizeGatewayURL(st.GatewayURL) == "" {
				st.GatewayURL = DefaultGatewayURL
			}
			if resolveClientID(st.SelectedClient) == "" {
				st.SelectedClient = ClientClaudeCode
			}
			p.mu.Lock()
			p.state = st
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.loaded = true
	p.mu.Unlock()
}

func (p *CLICompanionPlugin) persistState(ctx context.Context, host *sidecar.HostClient, st CompanionState) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvKeyState, b, nil, 0)
	return err
}

func (p *CLICompanionPlugin) snapshotState() CompanionState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.state
}

func findClientSpec(clientID string) ClientSpec {
	resolved := resolveClientID(clientID)
	for _, c := range supportedClients {
		if c.ID == resolved {
			return c
		}
	}
	return supportedClients[0]
}

func clientSegmentedOptions(selectedID string) ([]string, int) {
	labels := make([]string, len(supportedClients))
	idx := 0
	for i, c := range supportedClients {
		labels[i] = c.Label
		if c.ID == selectedID {
			idx = i
		}
	}
	return labels, idx
}

func resolveClientID(raw any) string {
	switch v := raw.(type) {
	case int:
		if v >= 0 && v < len(supportedClients) {
			return supportedClients[v].ID
		}
	case float64:
		iv := int(v)
		if iv >= 0 && iv < len(supportedClients) {
			return supportedClients[iv].ID
		}
	case string:
		norm := strings.ToLower(strings.TrimSpace(v))
		switch norm {
		case ClientClaudeCode, "claude", "claude code", "claude-code":
			return ClientClaudeCode
		case ClientCodexCLI, "codex", "codex cli", "codex-cli":
			return ClientCodexCLI
		case ClientOpenCode, "open code", "open-code":
			return ClientOpenCode
		case ClientCursor, "cursor ide":
			return ClientCursor
		case ClientGeminiCLI, "gemini", "gemini cli", "gemini-cli":
			return ClientGeminiCLI
		}
	}
	return ""
}

func extractClientFromForm(vals map[string]any) string {
	if vals == nil {
		return ""
	}
	for _, key := range []string{"cli_client_label", "cli_client", "client"} {
		if id := resolveClientID(vals[key]); id != "" {
			return id
		}
	}
	return ""
}

func resolveAPIKey(vals map[string]any, contextID string) string {
	if vals != nil {
		if k := strings.TrimSpace(asString(vals["api_key"])); k != "" {
			return k
		}
	}
	if strings.TrimSpace(contextID) != "" {
		return keyPlaceholderForContext(contextID)
	}
	return DefaultKeyHolder
}

func keyPlaceholderForContext(contextID string) string {
	trimmed := strings.TrimSpace(contextID)
	if trimmed == "" {
		return DefaultKeyHolder
	}
	if strings.HasPrefix(trimmed, "mt_sk_") || strings.HasPrefix(trimmed, "mt_ck_") || strings.HasPrefix(trimmed, "sk-") {
		return trimmed
	}
	return fmt.Sprintf("mt_sk_<%s>", trimmed)
}

func normalizeGatewayURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	return trimmed
}

func proxyStatusPill(enabled bool) (string, sdui.Tone) {
	if enabled {
		return "已启用", sdui.ToneSuccess
	}
	return "已暂停", sdui.ToneNeutral
}

func isKeysRowView(viewID string) bool {
	return strings.Contains(viewID, string(sdui.SlotKeysRowActions))
}

func isMenuBarView(viewID string) bool {
	return strings.Contains(viewID, string(sdui.SlotDesktopMenuBarQuickRows))
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
