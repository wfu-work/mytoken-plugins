package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func writeFakeCodexScript(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-codex")
	script := "#!/usr/bin/env bash\nset -euo pipefail\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake codex script: %v", err)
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
	if len(m.Platforms) < 2 || m.Platforms[0] != PlatformCodexCLI {
		t.Fatalf("unexpected platforms: %+v", m.Platforms)
	}
	if len(m.Slots) != 2 {
		t.Fatalf("expected 2 SDUI slots, got %d", len(m.Slots))
	}
}

func TestProbeChecksLoginStatusAndAuthErrors(t *testing.T) {
	okBin := writeFakeCodexScript(t, `
if [[ "${1:-}" == "login" && "${2:-}" == "status" ]]; then
  echo "Logged in using ChatGPT"
  exit 0
fi
exit 1
`)

	p := NewPlugin()
	defer p.Close()
	h := plugintest.NewHarness(t, p.Handler(), plugintest.WithPermissions("kv.storage"))

	res, err := h.Probe(context.Background(), "prov-codex-1", map[string]any{
		"codex_bin": okBin,
	})
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if !res.Healthy || !strings.Contains(res.BalanceText, "ChatGPT") || len(res.Models) != 0 || res.Extra["models_complete"] != false || !strings.Contains(res.BalanceText, "模型列表未更新") {
		t.Fatalf("unexpected probe result: %+v", res)
	}

	badgeResp, err := h.RenderUIView(context.Background(), sidecar.ViewRequest{
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersRowBadges,
		ContextID: "prov-codex-1",
	})
	if err != nil || badgeResp.Root == nil {
		t.Fatalf("RenderUIView badges failed: %v", err)
	}
	rawBadge, _ := json.Marshal(badgeResp.Root)
	if !strings.Contains(string(rawBadge), "ChatGPT") {
		t.Fatalf("expected ChatGPT login status in badge, got %s", string(rawBadge))
	}

	evResp, err := h.HandleUIEvent(context.Background(), sdui.UIEvent{
		ActionID:  "probe_codex_cli",
		ContextID: "prov-codex-1",
	})
	if err != nil || evResp.Toast == nil || !strings.Contains(evResp.Toast.Text, "就绪") {
		t.Fatalf("unexpected probe_codex_cli response: resp=%+v err=%v", evResp, err)
	}

	// Unauthenticated codex CLI must return actionable login guidance.
	unauthBin := writeFakeCodexScript(t, `
echo "Not logged in" >&2
exit 1
`)
	unauthRes, err := h.Probe(context.Background(), "prov-codex-unauth", map[string]any{
		"codex_bin": unauthBin,
	})
	if err != nil {
		t.Fatalf("Probe unauth transport err: %v", err)
	}
	if unauthRes.Healthy || !strings.Contains(unauthRes.Error, "未登录") {
		t.Fatalf("expected unhealthy auth guidance, got %+v", unauthRes)
	}
}

func TestInvokeStreamJSONLReasoningTextUsageSchemaAndIsolation(t *testing.T) {
	captureDir := t.TempDir()
	argsLog := filepath.Join(captureDir, "invocations.log")
	stdinLog := filepath.Join(captureDir, "stdin.log")
	customCodexHome := filepath.Join(captureDir, "codex-acct-pro")
	if err := os.MkdirAll(customCodexHome, 0o755); err != nil {
		t.Fatalf("mkdir codex home: %v", err)
	}

	fakeBin := writeFakeCodexScript(t, `
echo "PWD=$(pwd) CODEX_HOME=${CODEX_HOME:-} ARGS=$*" >> `+argsLog+`
cat > `+stdinLog+`

if [[ "$*" == *"fail-mode"* ]]; then
  echo '{"type":"thread.started","thread_id":"th-fail"}'
  echo '{"type":"turn.failed","error":{"message":"rate limit exceeded"}}'
  exit 0
fi

echo '{"type":"thread.started","thread_id":"th-codex-01"}'
echo '{"type":"turn.started"}'
echo '{"type":"item.updated","item":{"id":"r1","type":"reasoning","text":"Checking "}}'
echo '{"type":"item.completed","item":{"id":"r1","type":"reasoning","text":"Checking logic..."}}'
echo '{"type":"item.updated","item":{"id":"m1","type":"agent_message","text":"Hello "}}'
echo '{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"Hello Codex!"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":24763,"cached_input_tokens":24448,"output_tokens":122,"reasoning_output_tokens":40}}'
`)

	p := NewPlugin()
	defer p.Close()
	h := plugintest.NewHarness(t, p.Handler(), plugintest.WithPermissions("kv.storage"))

	req := sidecar.ProviderInvokeRequest{
		ProviderID: "prov-codex-main",
		Platform:   PlatformCodexCLI,
		Credentials: map[string]any{
			"codex_bin":  fakeBin,
			"codex_home": customCodexHome,
			"profile":    "work",
		},
		Request: sidecar.IRRequest{
			Origin:    "openai_responses",
			Model:     "gpt-5.4",
			Stream:    true,
			Reasoning: json.RawMessage(`{"effort":"high"}`),
			Extra:     json.RawMessage(`{"members":{"response_format":{"type":"json_schema","json_schema":{"schema":{"type":"object","properties":{"answer":{"type":"string"}}}}}}}`),
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Explain Go interfaces"}}},
			},
		},
	}

	events, err := h.InvokeStream(context.Background(), req)
	if err != nil {
		t.Fatalf("InvokeStream failed: %v", err)
	}

	var (
		started   bool
		ended     bool
		reasonBuf strings.Builder
		textBuf   strings.Builder
		usage     *sidecar.IRUsage
	)
	for _, ev := range events {
		switch ev.Kind {
		case sidecar.EventResponseStart:
			started = true
		case sidecar.EventPartDelta:
			if ev.PartKind == sidecar.PartReasoning {
				reasonBuf.WriteString(ev.DeltaText)
			}
			if ev.PartKind == sidecar.PartText {
				textBuf.WriteString(ev.DeltaText)
			}
		case sidecar.EventUsage:
			usage = ev.Usage
		case sidecar.EventResponseEnd:
			ended = true
		}
	}
	if !started || !ended {
		t.Fatalf("incomplete IR stream: started=%v ended=%v events=%+v", started, ended, events)
	}
	if reasonBuf.String() != "Checking logic..." {
		t.Fatalf("expected deduplicated reasoning 'Checking logic...', got %q", reasonBuf.String())
	}
	if textBuf.String() != "Hello Codex!" {
		t.Fatalf("expected deduplicated text 'Hello Codex!', got %q", textBuf.String())
	}
	// Verify disjoint usage: 24763-24448=315 input, 24448 cache_read, 122-40=82 output, 40 reasoning.
	if usage == nil || usage.Input != 315 || usage.CacheRead != 24448 || usage.Output != 82 || usage.ReasoningOutput != 40 {
		t.Fatalf("unexpected disjoint IRUsage: %+v", usage)
	}

	// Verify exact CLI flags, CODEX_HOME isolation, sandbox cwd, and stdin prompt delivery.
	argsText, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read invocations.log: %v", err)
	}
	for _, want := range []string{
		"exec --json --skip-git-repo-check --sandbox read-only",
		"-p work",
		"--model gpt-5.4",
		"-c model_reasoning_effort=high",
		"--output-schema",
		"CODEX_HOME=" + customCodexHome,
		"mytoken-codex-sandbox-",
	} {
		if !strings.Contains(string(argsText), want) {
			t.Fatalf("expected %q in invocations log, got:\n%s", want, string(argsText))
		}
	}
	stdinText, _ := os.ReadFile(stdinLog)
	if strings.TrimSpace(string(stdinText)) != "Explain Go interfaces" {
		t.Fatalf("expected prompt piped via stdin, got %q", string(stdinText))
	}

	// Verify turn.failed emits terminal EventError and returns an error.
	failReq := req
	failReq.Request.Model = "fail-mode"
	failReq.Request.Extra = nil
	if _, err := h.InvokeStream(context.Background(), failReq); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("expected rate limit error on turn.failed, got %v", err)
	}
}

func TestProbeIncludesLiveCodexAppServerRateLimitsAndDetailBars(t *testing.T) {
	baseNow := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	reset5h := baseNow.Add(3 * time.Hour).Unix()
	reset7d := baseNow.Add(4 * 24 * time.Hour).Unix()

	script := `
if [[ "${1:-}" == "login" && "${2:-}" == "status" ]]; then
  echo "Logged in using ChatGPT"
  exit 0
fi
if [[ "${1:-}" == "app-server" ]]; then
  [[ "$CODEX_HOME" == "$EXPECTED_CODEX_HOME" ]] || exit 1
  while IFS= read -r line; do
    if [[ "$line" == *'"id":1'* ]]; then
      echo '{"id":1,"result":{"codexHome":"/tmp/.codex"}}'
    elif [[ "$line" == *'"id":2'* ]]; then
      echo '{"id":2,"result":{"account":{"type":"chatgpt","email":"dev@example.com","planType":"pro"}}}'
    elif [[ "$line" == *'"id":3'* ]]; then
      printf '{"id":3,"result":{"rateLimits":{"limitId":"codex","limitName":"Codex","planType":"pro","primary":{"usedPercent":24,"windowDurationMins":300,"resetsAt":%d},"secondary":{"usedPercent":84,"windowDurationMins":10080,"resetsAt":%d},"credits":{"hasCredits":true,"unlimited":false,"balance":"12.50"}}}}\n' ` + jsonNum(reset5h) + ` ` + jsonNum(reset7d) + `
    elif [[ "$line" == *'"method":"model/list"'* ]]; then
      echo '{"id":4,"result":{"data":[{"model":"visible-model"}]}}'
    fi
  done
  exit 0
fi
exit 1
`
	bin := writeFakeCodexScript(t, script)

	p := NewPlugin()
	defer p.Close()
	p.nowFn = func() time.Time { return baseNow }
	p.cfg.DefaultModel = "custom-exec-default"
	home := t.TempDir()
	t.Setenv("EXPECTED_CODEX_HOME", home)
	h := plugintest.NewHarness(t, p.Handler(), plugintest.WithPermissions("kv.storage"))

	res, err := h.Probe(context.Background(), "prov-codex-live", map[string]any{"codex_bin": bin, "codex_home": home})
	if err != nil || !res.Healthy {
		t.Fatalf("Probe failed: res=%+v err=%v", res, err)
	}
	if !slices.Equal(res.Models, []string{"visible-model"}) || res.Extra["models_complete"] != true {
		t.Fatalf("expected only the app-server model, got %+v", res)
	}
	if !strings.Contains(res.BalanceText, "ChatGPT Pro") || !strings.Contains(res.BalanceText, "5h 24%") || !strings.Contains(res.BalanceText, "周 84%") {
		t.Fatalf("unexpected BalanceText: %q", res.BalanceText)
	}

	badgeResp, err := h.RenderUIView(context.Background(), sidecar.ViewRequest{
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersRowBadges,
		ContextID: "prov-codex-live",
	})
	if err != nil || badgeResp.Root == nil {
		t.Fatalf("RenderUIView badges failed: %v", err)
	}
	foundQuota := false
	for _, ch := range badgeResp.Root.Children {
		if ch.ID == "codex-cli-quota-pill" && ch.Props["label"] == "Codex 周 84%" && ch.Tone == sdui.ToneWarning {
			foundQuota = true
		}
	}
	if !foundQuota {
		raw, _ := json.Marshal(badgeResp.Root)
		t.Fatalf("expected warning quota pill in row badges, got %s", string(raw))
	}

	detailResp, err := h.RenderUIView(context.Background(), sidecar.ViewRequest{
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersDetailTabs,
		ContextID: "prov-codex-live",
	})
	if err != nil || detailResp.Root == nil {
		t.Fatalf("RenderUIView detail failed: %v", err)
	}
	rawDetail, _ := json.Marshal(detailResp.Root)
	for _, want := range []string{"codex-qbar-0", "pace_pct", "扩展 Credits $12.50", "refresh_codex_quota", "model/list · 1 个可见模型"} {
		if !strings.Contains(string(rawDetail), want) {
			t.Fatalf("expected %q in Codex detail tab, got %s", want, string(rawDetail))
		}
	}
}

func jsonNum(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
