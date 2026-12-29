package main

import (
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestModelListUsesVisibleSlugsAcrossPages(t *testing.T) {
	replies := `{"id":1,"result":{}}
{"method":"account/updated","params":{}}
{"id":"4","result":{"data":[{"id":"first-id","model":" first "},{"model":"hidden","hidden":true},{"id":"second"}],"nextCursor":"page\"2"}}
{"id":2,"result":{"account":null}}
{"id":5,"result":{"data":[{"model":"first"},{"model":" "},{"id":"third","model":"third"}],"nextCursor":null}}
{"id":3,"error":{"code":-32601,"message":"quota unsupported"}}
`
	var requests strings.Builder
	q, got := readCodexAppServer(&requests, strings.NewReader(replies), true)
	if q != nil || !slices.Equal(got, []string{"first", "second", "third"}) {
		t.Fatalf("models=%v, quota=%+v", got, q)
	}
	var cursors []string
	for line := range strings.Lines(requests.String()) {
		var req struct {
			Method string `json:"method"`
			Params struct {
				Cursor        string `json:"cursor"`
				IncludeHidden *bool  `json:"includeHidden"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			t.Fatal(err)
		}
		if req.Method == "model/list" {
			if req.Params.IncludeHidden == nil || *req.Params.IncludeHidden {
				t.Fatalf("expected only picker models, request %s", line)
			}
			cursors = append(cursors, req.Params.Cursor)
		}
	}
	if !slices.Equal(cursors, []string{"", `page"2`}) {
		t.Fatalf("unexpected model/list cursors: %q", cursors)
	}
}

func TestCatalogFailureDoesNotDiscardQuotaOrPublishPartialPages(t *testing.T) {
	const quota = `{"id":1,"result":{}}
{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":24,"windowDurationMins":300}}}}
{"id":2,"result":{"account":{"planType":"pro"}}}
`
	const partial = `{"id":4,"result":{"data":[{"model":"partial"}],"nextCursor":"x"}}
`
	for name, replies := range map[string]string{
		"unsupported": `{"id":4,"error":{"code":-32601}}`,
		"malformed":   `{"id":4,"result":{}}`,
		"eof":         partial,
		"page error":  partial + `{"id":5,"error":{"code":-1}}`,
		"cycle":       partial + `{"id":5,"result":{"data":[],"nextCursor":"x"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			q, got := readCodexAppServer(io.Discard, strings.NewReader(quota+replies), true)
			if got != nil || q == nil || len(q.Buckets) != 1 || q.Buckets[0].UsedPct != 24 {
				t.Fatalf("models=%v, quota=%+v", got, q)
			}
		})
	}
	var requests strings.Builder
	q, got := readCodexAppServer(&requests, strings.NewReader(quota), false)
	if q == nil || got != nil || strings.Contains(requests.String(), "model/list") {
		t.Fatalf("quota-only refresh sent %s", requests.String())
	}
	_, got = readCodexAppServer(io.Discard, strings.NewReader(quota+`{"id":4,"result":{"data":[]}}`), true)
	if got == nil || len(got) != 0 {
		t.Fatalf("expected authoritative empty catalog, got %#v", got)
	}
}
