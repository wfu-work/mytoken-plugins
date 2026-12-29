package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func writeFakeAgyScript(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-agy")
	script := "#!/usr/bin/env bash\nset -euo pipefail\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake agy script: %v", err)
	}
	return path
}

func TestManifestValidJSONAndSchema(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var m struct {
		ID          string   `json:"id"`
		Runtime     string   `json:"runtime"`
		Entrypoint  string   `json:"entrypoint"`
		Platforms   []string `json:"platforms"`
		Permissions []string `json:"permissions"`
		Slots       []struct {
			SlotID string `json:"slot_id"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint != PluginID {
		t.Fatalf("unexpected manifest header: %+v", m)
	}
	if len(m.Platforms) < 2 || m.Platforms[0] != PlatformAgyCLI {
		t.Fatalf("unexpected platforms: %+v", m.Platforms)
	}
	if len(m.Slots) != 2 {
		t.Fatalf("expected 2 SDUI slots, got %d", len(m.Slots))
	}
}

func TestProbeDiscoversModelsAndHandlesAuthError(t *testing.T) {
	okBin := writeFakeAgyScript(t, `
if [[ "${1:-}" == "models" ]]; then
  cat <<'EOF'
gemini-4-neon-xhigh           Gemini 4 Neon (XHigh)
gemini-4-hydrogen-medium      Gemini 4 Hydrogen (Medium)
gemini-3.1-pro-high           Gemini 3.1 Pro (High)
EOF
  exit 0
fi
exit 1
`)

	p := NewPlugin()
	defer p.Close()
	h := plugintest.NewHarness(t, p.Handler(), plugintest.WithPermissions("kv.storage"))

	res, err := h.Probe(context.Background(), "prov-agy-1", map[string]any{
		"agy_bin": okBin,
	})
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if !res.Healthy {
		t.Fatalf("expected healthy probe, got err=%q", res.Error)
	}
	if len(res.Models) != 3 || res.Models[0] != "gemini-4-neon-xhigh" || res.Models[2] != "gemini-3.1-pro-high" {
		t.Fatalf("unexpected discovered models: %+v", res.Models)
	}

	// Verify SDUI badge and detail card reflect healthy CLI state.
	badgeResp, err := h.RenderUIView(context.Background(), sidecar.ViewRequest{
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersRowBadges,
		ContextID: "prov-agy-1",
	})
	if err != nil || badgeResp.Root == nil {
		t.Fatalf("RenderView badges failed: %v", err)
	}
	rawBadge, _ := json.Marshal(badgeResp.Root)
	if !strings.Contains(string(rawBadge), "agy · 3 模型") {
		t.Fatalf("expected 'agy · 3 模型' in row badges, got %s", string(rawBadge))
	}

	// Unauthenticated agy CLI must return clear actionable login guidance.
	authErrBin := writeFakeAgyScript(t, `
echo "authentication required: run agy interactively to sign in" >&2
exit 1
`)
	unauthRes, err := h.Probe(context.Background(), "prov-agy-unauth", map[string]any{
		"agy_bin": authErrBin,
	})
	if err != nil {
		t.Fatalf("Probe unauth returned transport err: %v", err)
	}
	if unauthRes.Healthy || !strings.Contains(unauthRes.Error, "未登录") {
		t.Fatalf("expected unhealthy auth guidance, got %+v", unauthRes)
	}
}

func TestInvokeStreamOneShotWarmPoolAndUsageMath(t *testing.T) {
	captureDir := t.TempDir()
	argsLog := filepath.Join(captureDir, "invocations.log")
	customHome := filepath.Join(captureDir, "acct-home-b")
	if err := os.MkdirAll(customHome, 0o755); err != nil {
		t.Fatalf("mkdir custom home: %v", err)
	}

	fakeBin := writeFakeAgyScript(t, `
echo "PWD=$(pwd) HOME=${HOME} ARGS=$*" >> `+argsLog+`
if [[ "${1:-}" == "models" ]]; then
  echo "gemini-4-hydrogen-medium      Gemini 4 Hydrogen (Medium)"
  exit 0
fi

if [[ "$*" == *"--input-format stream-json"* ]]; then
  # Warm stream-json worker mode: read one NDJSON user message from stdin.
  IFS= read -r line || exit 0
  echo '{"event":"init","conversation_id":"conv-warm-1","init":{"cwd":"'"$(pwd)"'","model":"gemini-4-hydrogen-medium","permission_mode":"request-review"}}'
  echo '{"event":"step_update","step_update":{"conversation_id":"conv-warm-1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Warm "}}'
  echo '{"event":"step_update","step_update":{"conversation_id":"conv-warm-1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"reply!"}}'
  echo '{"event":"result","result":{"conversation_id":"conv-warm-1","status":"SUCCESS","response":"Warm reply!","duration_seconds":0.42,"num_turns":1,"usage":{"input_tokens":10415,"output_tokens":657,"thinking_tokens":616,"cache_read_tokens":8113,"total_tokens":11072}}}'
  exit 0
fi

# One-shot -p mode:
echo '{"event":"init","conversation_id":"conv-once-1","init":{"cwd":"'"$(pwd)"'","model":"gemini-4-hydrogen-medium","permission_mode":"request-review"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-once-1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Hello "}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-once-1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"Antigravity!"}}'
echo '{"event":"result","result":{"conversation_id":"conv-once-1","status":"SUCCESS","response":"Hello Antigravity!","duration_seconds":0.88,"num_turns":1,"usage":{"input_tokens":10415,"output_tokens":657,"thinking_tokens":616,"cache_read_tokens":8113,"total_tokens":11072}}}'
`)

	p := NewPlugin()
	defer p.Close()
	h := plugintest.NewHarness(t, p.Handler(), plugintest.WithPermissions("kv.storage"))

	// Request 1: cold start (pool miss) + triggers async warm worker pre-spawn.
	req1 := sidecar.ProviderInvokeRequest{
		ProviderID: "prov-agy-pool",
		Platform:   PlatformAgyCLI,
		Credentials: map[string]any{
			"agy_bin":       fakeBin,
			"home_dir":      customHome,
			"use_warm_pool": true,
		},
		Request: sidecar.IRRequest{
			Origin:    "openai_chat_completions",
			Model:     "gemini-4-hydrogen-medium",
			Stream:    true,
			Reasoning: json.RawMessage(`{"effort":"high"}`),
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Say hello"}}},
			},
		},
	}

	ev1, err := h.InvokeStream(context.Background(), req1)
	if err != nil {
		t.Fatalf("InvokeStream #1 failed: %v", err)
	}
	text1, usage1 := collectStreamTextAndUsage(t, ev1)
	if text1 != "Hello Antigravity!" {
		t.Fatalf("unexpected text #1: %q", text1)
	}
	// Verify disjoint token accounting: 10415-8113=2302 input, 8113 cache_read, 657-616=41 output, 616 reasoning.
	if usage1 == nil || usage1.Input != 2302 || usage1.CacheRead != 8113 || usage1.Output != 41 || usage1.ReasoningOutput != 616 {
		t.Fatalf("unexpected disjoint IRUsage: %+v", usage1)
	}

	// Wait briefly for the background warm worker to settle in idlePool.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		idle := p.totalIdle
		p.mu.Unlock()
		if idle > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Request 2: must hit the warm stream-json worker pool!
	ev2, err := h.InvokeStream(context.Background(), req1)
	if err != nil {
		t.Fatalf("InvokeStream #2 (warm pool) failed: %v", err)
	}
	text2, _ := collectStreamTextAndUsage(t, ev2)
	if text2 != "Warm reply!" {
		t.Fatalf("unexpected text #2 (warm pool): %q", text2)
	}
	p.mu.Lock()
	hits := p.poolHits
	p.mu.Unlock()
	if hits < 1 {
		t.Fatalf("expected at least 1 warm pool hit, got %d", hits)
	}

	// Verify safety flags, isolated sandbox dir, and HOME isolation on the logged invocations.
	logBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read invocations.log: %v", err)
	}
	logText := string(logBytes)
	for _, want := range []string{
		"--disable-slash-commands",
		"--mode plan",
		"--sandbox",
		"--effort high",
		"--model gemini-4-hydrogen-medium",
		"HOME=" + customHome,
		"mytoken-agy-sandbox-",
		"--input-format stream-json",
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("expected %q in CLI invocations log, got:\n%s", want, logText)
		}
	}

	// Request 3: structured JSON schema forces one-shot mode with --json-schema.
	reqSchema := req1
	reqSchema.Request.Extra = json.RawMessage(`{"members":{"response_format":{"type":"json_schema","json_schema":{"schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}}}}`)
	if _, err := h.InvokeStream(context.Background(), reqSchema); err != nil {
		t.Fatalf("InvokeStream #3 (json-schema) failed: %v", err)
	}
	logBytes, _ = os.ReadFile(argsLog)
	if !strings.Contains(string(logBytes), "--json-schema") {
		t.Fatalf("expected --json-schema flag in log, got:\n%s", string(logBytes))
	}

	// Test SDUI drain action cleanly recycles idle warm workers.
	drainResp, err := h.HandleUIEvent(context.Background(), sdui.UIEvent{
		ActionID:  "drain_agy_pool",
		ContextID: "prov-agy-pool",
	})
	if err != nil || drainResp.Toast == nil || !strings.Contains(drainResp.Toast.Text, "已回收") {
		t.Fatalf("unexpected drain_agy_pool response: resp=%+v err=%v", drainResp, err)
	}
}

func collectStreamTextAndUsage(t *testing.T, events []sidecar.IREvent) (string, *sidecar.IRUsage) {
	t.Helper()
	var (
		started bool
		ended   bool
		buf     strings.Builder
		usage   *sidecar.IRUsage
	)
	for _, ev := range events {
		switch ev.Kind {
		case sidecar.EventResponseStart:
			started = true
		case sidecar.EventPartDelta:
			if ev.PartKind == sidecar.PartText {
				buf.WriteString(ev.DeltaText)
			}
		case sidecar.EventPartEnd:
			if ev.Part == nil || ev.Part.Kind != sidecar.PartText || ev.Part.Text != buf.String() {
				t.Fatalf("EventPartEnd must carry complete Part matching deltas: got %+v want text %q", ev.Part, buf.String())
			}
		case sidecar.EventUsage:
			usage = ev.Usage
		case sidecar.EventResponseEnd:
			ended = true
		}
	}
	if !started || !ended {
		t.Fatalf("incomplete IR event stream: started=%v ended=%v events=%+v", started, ended, events)
	}
	return buf.String(), usage
}

func TestResolveOptionsOmitsConflictingEffortOnSuffixedModel(t *testing.T) {
	p := NewPlugin()
	defer p.Close()
	p.cfg.DefaultEffort = "medium" // simulate legacy persisted config

	opts := p.resolveOptions(sidecar.ProviderInvokeRequest{
		Request: sidecar.IRRequest{Model: "claude-opus-5-5-high"},
	})
	if opts.Effort != "" {
		t.Fatalf("expected default effort omitted for suffixed model claude-opus-5-5-high, got %q", opts.Effort)
	}
	args := buildCLIArgs(opts, false, "hi")
	for _, a := range args {
		if a == "--effort" {
			t.Fatalf("did not expect --effort flag for suffixed model, args=%v", args)
		}
	}

	// Base model without effort suffix still inherits configured default_effort.
	baseOpts := p.resolveOptions(sidecar.ProviderInvokeRequest{
		Request: sidecar.IRRequest{Model: "gemini-pro-orchestrator"},
	})
	if baseOpts.Effort != "medium" {
		t.Fatalf("expected base model to inherit default effort medium, got %q", baseOpts.Effort)
	}
}

func TestProbeIncludesLiveAgyUsageQuotaAndRowBadge(t *testing.T) {
	bin := writeFakeAgyScript(t, `
if [[ "${1:-}" == "models" ]]; then
  echo "gemini-4-neon-xhigh   Gemini 4 Neon"
  echo "claude-opus-5-5-high  Claude Opus 5.5"
  exit 0
fi
if [[ "${1:-}" == "-p" && "${2:-}" == "/usage" ]]; then
  cat <<'EOF'
{"status":"SUCCESS","duration_seconds":0,"num_turns":0,"command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.95,"reset_time":"2026-12-13T05:00:00Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-weekly","window":"weekly","remaining_fraction":0.18,"reset_time":"2026-12-19T08:00:00Z"},{"id":"3p-5h","window":"5h","remaining_fraction":1}]}]}}}
EOF
  exit 0
fi
exit 1
`)

	p := NewPlugin()
	defer p.Close()
	p.nowFn = func() time.Time { return time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC) }
	h := plugintest.NewHarness(t, p.Handler(), plugintest.WithPermissions("kv.storage"))

	res, err := h.Probe(context.Background(), "prov-agy-quota", map[string]any{"agy_bin": bin})
	if err != nil || !res.Healthy {
		t.Fatalf("Probe with /usage failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.BalanceText, "Claude & GPT 周 82%") {
		t.Fatalf("expected tightest quota in BalanceText, got %q", res.BalanceText)
	}

	badgeResp, err := h.RenderUIView(context.Background(), sidecar.ViewRequest{
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersRowBadges,
		ContextID: "prov-agy-quota",
	})
	if err != nil || badgeResp.Root == nil {
		t.Fatalf("RenderView badges failed: %v", err)
	}
	foundQuotaPill := false
	for _, ch := range badgeResp.Root.Children {
		if ch.ID == "agy-cli-quota-pill" && ch.Props["label"] == "Claude & GPT 周 82%" && ch.Tone == sdui.ToneWarning {
			foundQuotaPill = true
		}
	}
	if !foundQuotaPill {
		rawBadge, _ := json.Marshal(badgeResp.Root)
		t.Fatalf("expected warning quota pill in row badges, got %s", string(rawBadge))
	}

	detailResp, err := h.RenderUIView(context.Background(), sidecar.ViewRequest{
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersDetailTabs,
		ContextID: "prov-agy-quota",
	})
	if err != nil || detailResp.Root == nil {
		t.Fatalf("RenderView detail tab failed: %v", err)
	}
	rawDetail, _ := json.Marshal(detailResp.Root)
	for _, want := range []string{"agy-qbar-0", "pace_pct", "满额待机", "refresh_agy_quota"} {
		if !strings.Contains(string(rawDetail), want) {
			t.Fatalf("expected %q in detail tab, got %s", want, string(rawDetail))
		}
	}
}
