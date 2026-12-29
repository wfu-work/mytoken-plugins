package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func findNodeByID(n *sdui.UINode, id string) *sdui.UINode {
	if n == nil {
		return nil
	}
	if n.ID == id {
		return n
	}
	for i := range n.Children {
		if hit := findNodeByID(&n.Children[i], id); hit != nil {
			return hit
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
		if hit := findNodeByKind(&n.Children[i], kind); hit != nil {
			return hit
		}
	}
	return nil
}

func TestManifestValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var mf struct {
		ID      string `json:"id"`
		NameZh  string `json:"name_zh"`
		Runtime string `json:"runtime"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if mf.ID != PluginID || mf.NameZh == "" || mf.Runtime != "sidecar" {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
}

func TestSegmentedTabsFilterSearchAndEndpointInspector(t *testing.T) {
	ctx := context.Background()
	p := NewAPIDocsPlugin()
	p.loaded = true

	// 1. Click "Gemini" tab (index 3 as float64, exactly as SDUI Segmented sends over JSON-RPC!).
	resp, err := p.HandleEvent(ctx, sdui.UIEvent{
		ActionID: "filter_category",
		FormValues: map[string]any{
			"category_tab":       float64(3),
			"category_tab_label": "Gemini",
		},
	})
	if err != nil || resp == nil || resp.Root == nil {
		t.Fatalf("filter_category failed: err=%v", err)
	}
	tbl := findNodeByID(resp.Root, "docs-endpoints-table")
	if tbl == nil {
		t.Fatal("missing docs-endpoints-table")
	}
	rows, _ := tbl.Props["rows"].([]map[string]any)
	if len(rows) != 3 {
		t.Fatalf("expected exactly 3 Gemini endpoints, got %d: %+v", len(rows), rows)
	}
	for _, r := range rows {
		if r["category"] != "Gemini" {
			t.Fatalf("expected only Gemini rows after switching tab, got %+v", r)
		}
	}

	// Also verify index-only payload (without _label) works cleanly (e.g. Anthropic = index 2).
	respAnt, _ := p.HandleEvent(ctx, sdui.UIEvent{
		ActionID:   "filter_category",
		FormValues: map[string]any{"category_tab": float64(2)},
	})
	tblAnt := findNodeByID(respAnt.Root, "docs-endpoints-table")
	rowsAnt, _ := tblAnt.Props["rows"].([]map[string]any)
	if len(rowsAnt) != 2 {
		t.Fatalf("expected 2 Anthropic endpoints via index 2, got %d", len(rowsAnt))
	}

	// 2. Click a table row -> opens Endpoint Detail Inspector with endpoint-specific cURL!
	respDet, _ := p.HandleEvent(ctx, sdui.UIEvent{
		ActionID:   "select_endpoint",
		FormValues: map[string]any{"selected_row_id": "bi-ant-msg"},
	})
	detail := findNodeByID(respDet.Root, "docs-endpoint-detail")
	if detail == nil {
		t.Fatal("expected docs-endpoint-detail card after clicking row")
	}
	ed := findNodeByKind(detail, sdui.NodeCodeEditor)
	if ed == nil || !strings.Contains(strVal(ed.Props["code"]), "/v1/messages") || !strings.Contains(strVal(ed.Props["code"]), "x-api-key") {
		t.Fatalf("expected Anthropic cURL in detail inspector, got %+v", ed)
	}

	// 3. Switch Protocol tab to Anthropic (index 2) and Language tab to Python (index 1).
	respCode, _ := p.HandleEvent(ctx, sdui.UIEvent{
		ActionID: "switch_lang",
		FormValues: map[string]any{
			"example_proto": float64(2),
			"code_lang":     float64(1),
		},
	})
	codeCard := findNodeByID(respCode.Root, "docs-code-card")
	codeEd := findNodeByKind(codeCard, sdui.NodeCodeEditor)
	if codeEd == nil || !strings.Contains(strVal(codeEd.Props["code"]), "import anthropic") {
		t.Fatalf("expected Anthropic Python snippet after switching tabs, got %+v", codeEd)
	}

	// 4. Keyword search filters endpoints cleanly.
	respSearch, _ := p.HandleEvent(ctx, sdui.UIEvent{
		ActionID: "search_endpoints",
		FormValues: map[string]any{
			"category_tab": float64(0),
			"search_query": "embeddings",
		},
	})
	tblSearch := findNodeByID(respSearch.Root, "docs-endpoints-table")
	rowsSearch, _ := tblSearch.Props["rows"].([]map[string]any)
	if len(rowsSearch) != 1 || !strings.Contains(strVal(rowsSearch[0]["route"]), "/v1/embeddings") {
		t.Fatalf("expected 1 embeddings row, got %+v", rowsSearch)
	}
}

func TestCustomEndpointOpenAPIMarkdownAndLLMsTxt(t *testing.T) {
	ctx := context.Background()
	p := NewAPIDocsPlugin()
	p.loaded = true
	p.state.Config.GatewayBaseURL = "https://api.example.com"

	ep, err := p.AddCustomEndpoint(ctx, nil, EndpointDoc{
		Category: "custom",
		Method:   "POST",
		Path:     "/v1/images/edits",
		Summary:  "图片编辑，支持传入 1~10 张参考图",
	})
	if err != nil || ep.ID == "" {
		t.Fatalf("AddCustomEndpoint failed: ep=%+v err=%v", ep, err)
	}

	oaResp, err := p.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/openapi.json"})
	if err != nil || oaResp.Status != http.StatusOK {
		t.Fatalf("GET /openapi.json failed: resp=%+v err=%v", oaResp, err)
	}
	var spec struct {
		OpenAPI string                    `json:"openapi"`
		Paths   map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(oaResp.Body, &spec); err != nil {
		t.Fatalf("unmarshal openapi: %v", err)
	}
	if spec.OpenAPI != "3.1.0" || spec.Paths["/v1/chat/completions"] == nil || spec.Paths["/v1/images/edits"] == nil {
		t.Fatalf("unexpected OpenAPI spec: version=%s paths=%d", spec.OpenAPI, len(spec.Paths))
	}

	mdResp, _ := p.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/docs.md"})
	if !strings.Contains(string(mdResp.Body), "https://api.example.com/v1") || !strings.Contains(string(mdResp.Body), "POST /v1/images/edits") {
		t.Fatalf("unexpected Markdown export:\n%s", string(mdResp.Body))
	}
	llmsResp, _ := p.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/llms.txt"})
	if !strings.Contains(string(llmsResp.Body), "https://api.example.com/v1/images/edits") {
		t.Fatalf("unexpected llms.txt export:\n%s", string(llmsResp.Body))
	}

	if err := p.DeleteCustomEndpoint(ctx, nil, ep.ID); err != nil {
		t.Fatalf("DeleteCustomEndpoint failed: %v", err)
	}
	if len(p.state.CustomEndpoints) != 0 {
		t.Fatalf("expected 0 custom endpoints after delete")
	}
}
