package main

import (
	"context"
	"testing"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestDeduplicatePostSettlement(t *testing.T) {
	p := NewCostReportsPlugin()
	h := plugintest.NewHarness(t, p.Handler(), plugintest.WithPermissions("gateway.hook", "kv.storage"))
	for range 2 {
		_, err := h.EvaluateHook(context.Background(), sidecar.HookPostSettle, nil, map[string]any{"request_id": "same", "cost_micros": int64(100), "status_code": 200})
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := p.buildPeriodSummary(PeriodWeekly).Requests; n != 1 {
		t.Fatalf("received same charge twice: %d", n)
	}
}
