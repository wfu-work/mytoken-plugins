package plugintest_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

type demoPlugin struct{}

func (d *demoPlugin) InvokeStream(ctx context.Context, req sidecar.ProviderInvokeRequest, stream *sidecar.StreamEmitter) error {
	host := sidecar.HostFromContext(ctx)
	_ = host.Log(ctx, "info", "invoking model="+req.Request.Model)
	if err := stream.EmitResponseStart("resp-demo", req.Request.Model); err != nil {
		return err
	}
	if err := stream.EmitTextDelta(0, "Hello "); err != nil {
		return err
	}
	if err := stream.EmitTextDelta(0, "from SDK!"); err != nil {
		return err
	}
	if err := stream.EmitUsage(sidecar.IRUsage{Input: 8, Output: 4}); err != nil {
		return err
	}
	return stream.EmitResponseEnd(sidecar.FinishStop)
}

func (d *demoPlugin) Probe(_ context.Context, _ string, _ map[string]any) (*sidecar.ProviderProbeResult, error) {
	return &sidecar.ProviderProbeResult{
		Healthy:     true,
		LatencyMs:   15,
		BalanceText: "$12.34",
		Models:      []string{"demo-1"},
	}, nil
}

func (d *demoPlugin) Evaluate(_ context.Context, _ sidecar.HookStage, req *sidecar.IRRequest, _ map[string]any) (*sidecar.HookDecision, error) {
	if req != nil && req.Model == "blocked-model" {
		return &sidecar.HookDecision{
			Allow:       false,
			BlockStatus: 403,
			BlockCode:   "policy_blocked",
			BlockMsg:    "Model blocked by plugin",
		}, nil
	}
	return &sidecar.HookDecision{Allow: true, Meta: map[string]any{"checked": true}}, nil
}

func (d *demoPlugin) RenderView(ctx context.Context, _ sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	val, _, found, _ := host.KVGet(ctx, "prefs", "note")
	note := "none"
	if found {
		note = string(val)
	}
	root := sdui.MesoCard("Demo SDK Plugin",
		sdui.KeyValueRow("Stored Note", note),
		sdui.Button("Top Up $0.50", "topup", sdui.ToneAccent),
	).WithID("demo-card")
	return sdui.Response(&root), nil
}

func (d *demoPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	switch ev.ActionID {
	case "save_note":
		_, err := host.KVPut(ctx, "prefs", "note", []byte("saved-via-pipe"), nil, time.Hour)
		if err != nil {
			return nil, err
		}
		_ = host.EmitUIDelta(sdui.NodeDelta{
			TargetNodeID: "demo-card",
			Op:           "replace",
			Node:         ptrNode(sdui.StatusPill("Saved", sdui.ToneSuccess)),
		})
		return sdui.Response(nil).WithToast("Saved", sdui.ToneSuccess), nil
	case "topup":
		key, _ := ev.FormValues["key"].(string)
		res, err := host.AdjustWallet(ctx, sidecar.WalletAdjustRequest{
			IdempotencyKey: key,
			UserID:         "u1",
			DeltaMicros:    500_000,
			Reason:         "sdk_test",
		})
		if err != nil {
			return nil, err
		}
		if res.Replayed {
			return sdui.Response(nil).WithToast("Replayed", sdui.ToneNeutral), nil
		}
		return sdui.Response(nil).WithToast("Credited", sdui.ToneSuccess), nil
	}
	return sdui.Response(nil), nil
}

func (d *demoPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{
		sdui.NavHidePatch("hide-teams", "teams"),
		sdui.ThemeOverridePatch("brand", sdui.ThemeOverride{AppName: "SDK Brand"}),
	}, nil
}

func (d *demoPlugin) RunCron(ctx context.Context, taskName string) error {
	host := sidecar.HostFromContext(ctx)
	return host.Log(ctx, "info", "cron="+taskName)
}

func ptrNode(n sdui.UINode) *sdui.UINode { return &n }

func TestHarnessInMemoryPipeEndToEnd(t *testing.T) {
	ctx := context.Background()
	p := &demoPlugin{}
	h := plugintest.NewHarness(t, sidecar.Handler{
		Provider: p,
		Hook:     p,
		UI:       p,
		Cron:     p,
	},
		plugintest.WithPermissions("kv.storage", "wallet.adjust"),
		plugintest.WithUserBalance("u1", 1_000_000),
		plugintest.WithDailyWalletCap(750_000),
		plugintest.WithConfig(map[string]any{"env": "test"}),
	)

	// 1. Streaming ProviderAdapter over io.Pipe
	events, err := h.InvokeStream(ctx, sidecar.ProviderInvokeRequest{
		ProviderID: "prov-demo",
		Platform:   "demo",
		Request:    sidecar.IRRequest{Model: "demo-1", Stream: true},
	})
	if err != nil || len(events) != 5 {
		t.Fatalf("InvokeStream failed: err=%v len=%d", err, len(events))
	}
	var text strings.Builder
	for _, ev := range events {
		if ev.Kind == sidecar.EventPartDelta {
			text.WriteString(ev.DeltaText)
		}
	}
	if text.String() != "Hello from SDK!" {
		t.Fatalf("unexpected stream output: %q", text.String())
	}

	// 2. GatewayHook allow & block
	decAllow, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, &sidecar.IRRequest{Model: "demo-1"}, nil)
	if err != nil || !decAllow.Allow {
		t.Fatalf("expected allow, got %+v err=%v", decAllow, err)
	}
	decBlock, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, &sidecar.IRRequest{Model: "blocked-model"}, nil)
	if err != nil || decBlock.Allow || decBlock.BlockStatus != 403 {
		t.Fatalf("expected 403 block, got %+v err=%v", decBlock, err)
	}

	// 3. KV write + RenderView + UI Delta over io.Pipe
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "save_note"}); err != nil {
		t.Fatalf("save_note event: %v", err)
	}
	view, err := h.RenderUIView(ctx, sidecar.ViewRequest{ViewID: "main", Kind: "page"})
	if err != nil || view.Root == nil || view.Root.Children[0].Props["value"] != "saved-via-pipe" {
		t.Fatalf("unexpected rendered view after KVPut: %+v err=%v", view, err)
	}
	if len(h.UIDeltas()) != 1 {
		t.Fatalf("expected 1 emitted UI delta, got %d", len(h.UIDeltas()))
	}

	// 4. Idempotent AdjustWallet + daily cap enforcement
	r1, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "topup", FormValues: map[string]any{"key": "tx-1"}})
	if err != nil || r1.Toast.Text != "Credited" || h.UserBalance("u1") != 1_500_000 {
		t.Fatalf("first topup failed: resp=%+v bal=%d err=%v", r1, h.UserBalance("u1"), err)
	}
	r2, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "topup", FormValues: map[string]any{"key": "tx-1"}})
	if err != nil || r2.Toast.Text != "Replayed" || h.UserBalance("u1") != 1_500_000 {
		t.Fatalf("replayed topup failed: resp=%+v bal=%d err=%v", r2, h.UserBalance("u1"), err)
	}
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "topup", FormValues: map[string]any{"key": "tx-2"}}); err == nil {
		t.Fatal("expected daily wallet cap error on second distinct 500k topup (cap 750k)")
	}

	// 5. Patches & Cron
	patches, err := h.GetUIPatches(ctx)
	if err != nil || len(patches) != 2 {
		t.Fatalf("GetUIPatches: patches=%d err=%v", len(patches), err)
	}
	if err := h.RunCron(ctx, "nightly"); err != nil {
		t.Fatalf("RunCron: %v", err)
	}
	if len(h.Logs()) < 2 {
		t.Fatalf("expected captured logs, got %v", h.Logs())
	}
}
