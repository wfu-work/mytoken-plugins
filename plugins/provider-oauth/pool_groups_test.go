package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestPoolGroupsRPCOnlyReturnsSummary(t *testing.T) {
	p := NewPlugin()
	p.poolLoaded = true
	p.poolGroups["blue"] = PoolGroup{Tag: "blue", Name: "Blue"}
	p.poolAccounts["internal-account"] = PoolAccount{ID: "internal-account", PoolTag: "blue"}
	p.poolAccounts["internal-default"] = PoolAccount{ID: "internal-default"}
	input := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"provider.oauth_pool_groups.v1","params":{}}
{"jsonrpc":"2.0","method":"shutdown"}
`)
	var out strings.Builder
	if err := sidecar.Serve(t.Context(), input, &out, p.Handler()); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	var resp struct {
		Result []sidecar.OAuthPoolGroupSummary `json:"result"`
	}
	if err := json.Unmarshal([]byte(out.String()), &resp); err != nil {
		t.Fatal(err)
	}
	groups := resp.Result
	if len(groups) != 2 || groups[0].Tag != "default" || groups[1].Tag != "blue" || groups[0].AccountCount != 1 || groups[1].AccountCount != 1 || strings.Contains(out.String(), "internal-") {
		t.Fatalf("unexpected RPC output: %s", out.String())
	}
}
