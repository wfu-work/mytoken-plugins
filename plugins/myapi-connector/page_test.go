package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	ui "mytoken.dev/sdk/plugin-go/sdui"
)

func TestConnectorHostProjection(t *testing.T) {
	state := map[string]any{"Options": []map[string]string{{"ID": "test-key", "Label": "API 测试"}}, "Items": []map[string]any{
		{"ID": "a", "Action": "approve", "Name": "编程", "Owner": "测试者", "Refresh": "private-token", "Shareable": false},
		{"ID": "b", "Action": "pause", "Windows": []map[string]any{{"source": "upstream", "period_hours": 168, "remaining_pct": 65}}},
	}}
	p := page{}
	resp, e := p.HandleEvent(context.Background(), ui.UIEvent{ActionID: "host.render", FormValues: map[string]any{"state": state}})
	if e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(resp)
	for _, key := range []string{"approve:a", "pause:b", "remove:b", "仅本人", "测试者", "上游实测", "65.0%", "API 测试", "begin", "shareable"} {
		if !strings.Contains(string(b), key) {
			t.Errorf("missing %s", key)
		}
	}
	if strings.Contains(string(b), "private-token") {
		t.Error("sidecar reflected an unexpected field")
	}
	resp, e = p.HandleEvent(context.Background(), ui.UIEvent{ActionID: "begin"})
	if e != nil {
		t.Fatal(e)
	}
	b, _ = json.Marshal(resp)
	if strings.Contains(string(b), "approve:") || !strings.Contains(string(b), "升级") {
		t.Fatal("unsupported host was given a form")
	}
}
