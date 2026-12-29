package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
		ID           string   `json:"id"`
		Name         string   `json:"name"`
		NameZh       string   `json:"name_zh"`
		NameEn       string   `json:"name_en"`
		Version      string   `json:"version"`
		Author       string   `json:"author"`
		Runtime      string   `json:"runtime"`
		Entrypoint   string   `json:"entrypoint"`
		FailClosed   bool     `json:"fail_closed"`
		Permissions  []string `json:"permissions"`
		ConfigSchema []struct {
			Key        string `json:"key"`
			Type       string `json:"type"`
			DefaultVal any    `json:"default_val"`
		} `json:"config_schema"`
		Pages []struct {
			ID        string `json:"id"`
			Route     string `json:"route"`
			TitleZh   string `json:"title_zh"`
			TitleEn   string `json:"title_en"`
			Section   string `json:"section"`
			Audience  string `json:"audience"`
			BadgeText string `json:"badge_text"`
			Priority  int    `json:"priority"`
		} `json:"pages"`
		Slots []struct {
			SlotID  string `json:"slot_id"`
			TitleZh string `json:"title_zh"`
			TitleEn string `json:"title_en"`
		} `json:"slots"`
		Patches []sdui.UIPatch `json:"patches"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}

	if m.ID != PluginID || m.Name != "Privacy Masking" || m.NameZh != "本地双向隐私脱敏" || m.NameEn != "Local Privacy Masking" {
		t.Fatalf("unexpected manifest identity: %+v", m)
	}
	if m.Version != "1.0.0" || m.Runtime != "sidecar" || m.Entrypoint != "privacy-masking" {
		t.Fatalf("unexpected runtime/version: %+v", m)
	}
	if !m.FailClosed {
		t.Fatal("manifest.json MUST set fail_closed=true")
	}

	// Strong privacy guarantee: MUST NOT request net.http_outbound.
	if slices.Contains(m.Permissions, "net.http_outbound") {
		t.Fatal("privacy-masking MUST NOT request net.http_outbound permission")
	}
	for _, reqPerm := range []string{"gateway.hook", "kv.storage", "ui.slot", "ui.patch"} {
		if !slices.Contains(m.Permissions, reqPerm) {
			t.Fatalf("missing required permission %q in %v", reqPerm, m.Permissions)
		}
	}

	schemaKeys := make(map[string]string, len(m.ConfigSchema))
	for _, f := range m.ConfigSchema {
		schemaKeys[f.Key] = f.Type
	}
	for _, key := range []string{"enabled", "action", "mask_secrets", "mask_pii", "custom_words", "allowlist"} {
		if _, ok := schemaKeys[key]; !ok {
			t.Fatalf("missing config_schema field %q", key)
		}
	}

	if len(m.Pages) != 1 || m.Pages[0].ID != "mytoken-privacy-masking:audit" || m.Pages[0].Route != "audit" ||
		m.Pages[0].Section != "governance" || m.Pages[0].Audience != "admin" || m.Pages[0].BadgeText != "PII" || m.Pages[0].Priority != 18 {
		t.Fatalf("unexpected pages declaration: %+v", m.Pages)
	}
	if len(m.Slots) != 1 || m.Slots[0].SlotID != string(sdui.SlotUsageSummaryCards) || m.Slots[0].TitleZh != "隐私脱敏统计" {
		t.Fatalf("unexpected slots declaration: %+v", m.Slots)
	}
	if len(m.Patches) != 1 || m.Patches[0].Target != "v1:table:usage_logs" || m.Patches[0].Op != sdui.PatchInsertColumn ||
		m.Patches[0].Column == nil || m.Patches[0].Column.ID != "privacy_masked" || m.Patches[0].Column.Renderer != "meta:privacy_masked" {
		t.Fatalf("unexpected patches declaration: %+v", m.Patches)
	}
}

func TestAllSecretAndPIIDetectors(t *testing.T) {
	eng := NewEngine(DefaultVaultCapacity)
	pol := DefaultPolicy()
	pol.CustomWords = []string{"ProjectApollo99", "内部绝密代号Alpha"}
	pol.Allowlist = []string{"sk-allowed-demo-1234567890", "allowed@corp.io"}

	pemKey := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAtestline1234567890\n-----END RSA PRIVATE KEY-----"
	jwtTok := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkFsaWNlIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"

	cases := []struct {
		name      string
		input     string
		wantKind  string // empty means expect NO detection
		wantCount int
	}{
		{"openai_key", "key=sk-proj-1234567890abcdef123456", "API_KEY", 1},
		{"anthropic_key", "key=sk-ant-api03-1234567890abcdef1234", "API_KEY", 1},
		{"mytoken_key", "token=mt_sk_abcdef1234567890", "API_KEY", 1},
		{"stripe_key", "stripe=sk_live_1234567890abcdef1234", "API_KEY", 1},
		{"github_classic", "gh=ghp_1234567890abcdefghij1234", "GITHUB_TOKEN", 1},
		{"github_fine_grained", "gh=github_pat_11ABCDEF0123456789_abcdef012345", "GITHUB_TOKEN", 1},
		{"aws_akia", "aws=AKIAIOSFODNN7EXAMPLE", "AWS_KEY", 1},
		{"aws_asia", "aws=ASIAIOSFODNN7EXAMPLE", "AWS_KEY", 1},
		{"pem_private_key", "cert:\n" + pemKey + "\nend", "PRIVATE_KEY", 1},
		{"jwt_token", "token: " + jwtTok, "JWT", 1},
		{"db_url_postgres", "dsn=postgres://admin:S3cr3tPass@db.internal:5432/prod?sslmode=disable.", "DB_URL", 1},
		{"db_url_mongodb", "uri=mongodb+srv://root:pass123@cluster0.acme.net/app", "DB_URL", 1},
		{"db_url_no_password_exempt", "dsn=postgres://db.internal:5432/prod", "", 0},
		{"bearer_opaque", "Authorization: Bearer opaqueProdBearerSecret9876543210", "BEARER_TOKEN", 1},
		{"bearer_openai_uses_api_key", "Authorization: Bearer sk-1234567890abcdef1234", "API_KEY", 1},
		{"real_email", "Contact alice.wang@acme.io for details", "EMAIL", 1},
		{"exempt_example_com", "Use test@example.com in docs", "", 0},
		{"exempt_example_org", "Use test@example.org in docs", "", 0},
		{"exempt_example_net", "Use test@example.net in docs", "", 0},
		{"exempt_sub_example_com", "Use test@sub.example.com in docs", "", 0},
		{"exempt_dot_test", "Use qa@service.test in CI", "", 0},
		{"exempt_dot_invalid", "Use bad@host.invalid in tests", "", 0},
		{"exempt_dot_localhost", "Use dev@app.localhost locally", "", 0},
		{"luhn_valid_card_dashed", "Card: 4532-1488-0343-6464", "CREDIT_CARD", 1},
		{"luhn_valid_card_spaced", "Card: 4532 1488 0343 6464", "CREDIT_CARD", 1},
		{"luhn_valid_card_plain", "Card: 4532148803436464", "CREDIT_CARD", 1},
		{"luhn_valid_amex_15", "Card: 3782 822463 10005", "CREDIT_CARD", 1},
		{"luhn_invalid_card", "Card: 4532-1488-0343-6467", "", 0},
		{"luhn_all_zeros_rejected", "Zeros: 0000000000000000", "", 0},
		{"timestamp_mixed_sep_rejected", "Time: 2026-01-01 12345678", "", 0},
		{"china_id_valid_x", "身份证 11010519491231002X 请保密", "CN_ID", 1},
		{"china_id_valid_lower_x", "身份证 11010519491231002x 请保密", "CN_ID", 1},
		{"china_id_valid_digit", "身份证 440524188001010014 请保密", "CN_ID", 1},
		{"china_id_bad_checksum", "身份证 110105194912310029 无效", "", 0},
		{"china_id_bad_date", "身份证 11010519990230002X 无效日期", "", 0},
		{"china_phone_cn_prose", "我的手机号是13812345678，请联系", "PHONE", 1},
		{"china_phone_plus86", "Tel: +86 18612345678", "PHONE", 1},
		{"china_phone_12_digits_rejected", "Order 138123456789 is ready", "", 0},
		{"china_phone_attached_word_rejected", "id_13812345678 is internal", "", 0},
		{"custom_word_ascii", "Codename ProjectApollo99 launches Friday", "CUSTOM", 1},
		{"custom_word_zh", "代号：内部绝密代号Alpha 勿外传", "CUSTOM", 1},
		{"allowlist_api_key_exempt", "Allowed: sk-allowed-demo-1234567890", "", 0},
		{"allowlist_email_case_insensitive", "Notify ALLOWED@CORP.IO anytime", "", 0},
		{"non_boundary_desk_rejected", "Use desk-1234567890abcdef1234", "", 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			masked, items := eng.MaskText(tc.input, pol, true)
			if len(items) != tc.wantCount {
				t.Fatalf("input=%q: expected %d items, got %d (%+v); masked=%q", tc.input, tc.wantCount, len(items), items, masked)
			}
			if tc.wantCount == 0 {
				if masked != tc.input {
					t.Fatalf("expected input unchanged, got %q", masked)
				}
				return
			}
			if items[0].Kind != tc.wantKind {
				t.Fatalf("expected kind %q, got %q (%+v)", tc.wantKind, items[0].Kind, items[0])
			}
			if !strings.Contains(masked, items[0].Placeholder) {
				t.Fatalf("expected masked text %q to contain placeholder %q", masked, items[0].Placeholder)
			}
			// Round-trip unmasking must be 100% lossless!
			restored, changed := eng.UnmaskText(masked)
			if !changed || restored != tc.input {
				t.Fatalf("round-trip mismatch:\nwant: %q\ngot:  %q (changed=%v)", tc.input, restored, changed)
			}
		})
	}

	// Verify Bearer header prefix is preserved when opaque token is masked.
	maskedBearer, _ := eng.MaskText("Authorization: Bearer opaqueProdBearerSecret9876543210", pol, true)
	if !strings.HasPrefix(maskedBearer, "Authorization: Bearer {{BEARER_TOKEN_") {
		t.Fatalf("expected Bearer prefix preserved, got %q", maskedBearer)
	}

	// Verify DB URL containing an email-like userinfo masks as a single DB_URL (no overlap corruption).
	dsn := "postgres://alice@corp.io:MyPass123@db.internal:5432/prod"
	maskedDSN, dsnItems := eng.MaskText(dsn, pol, true)
	if len(dsnItems) != 1 || dsnItems[0].Kind != "DB_URL" {
		t.Fatalf("expected single DB_URL match, got %+v (masked=%q)", dsnItems, maskedDSN)
	}

	// Verify disabling MaskSecrets or MaskPII isolates categories cleanly.
	noSecPol := DefaultPolicy()
	noSecPol.MaskSecrets = false
	_, secItems := eng.MaskText("sk-1234567890abcdef1234 and alice@acme.io", noSecPol, false)
	if len(secItems) != 1 || secItems[0].Kind != "EMAIL" {
		t.Fatalf("expected only EMAIL when MaskSecrets=false, got %+v", secItems)
	}

	noPIIPol := DefaultPolicy()
	noPIIPol.MaskPII = false
	_, piiItems := eng.MaskText("sk-1234567890abcdef1234 and alice@acme.io", noPIIPol, false)
	if len(piiItems) != 1 || piiItems[0].Kind != "API_KEY" {
		t.Fatalf("expected only API_KEY when MaskPII=false, got %+v", piiItems)
	}
}

func TestDeterministicPlaceholdersAndPromptCacheStability(t *testing.T) {
	eng := NewEngine(4) // small capacity to also exercise LRU bound
	pol := DefaultPolicy()

	key := "sk-1234567890abcdef123456"
	m1, items1 := eng.MaskText("Turn 1 uses "+key, pol, true)
	m2, items2 := eng.MaskText("Turn 2 also uses "+key, pol, true)
	if len(items1) != 1 || len(items2) != 1 {
		t.Fatalf("expected 1 match each, got %+v / %+v", items1, items2)
	}
	if items1[0].Placeholder != items2[0].Placeholder {
		t.Fatalf("deterministic placeholder broke across turns (would bust Prompt Cache): %q vs %q", items1[0].Placeholder, items2[0].Placeholder)
	}

	// Re-masking already masked text must be a no-op (never double-mask placeholders).
	mAgain, itemsAgain := eng.MaskText(m1, pol, true)
	if mAgain != m1 || len(itemsAgain) != 0 {
		t.Fatalf("expected idempotent re-masking, got %q items=%+v", mAgain, itemsAgain)
	}
	if !strings.Contains(m2, items1[0].Placeholder) {
		t.Fatalf("expected m2 %q to reuse placeholder %q", m2, items1[0].Placeholder)
	}

	// Verify bounded LRU eviction does not grow past capacity=4.
	for i := 0; i < 10; i++ {
		_, _ = eng.MaskText(fmt.Sprintf("email%d@acme.io", i), pol, true)
	}
	if eng.VaultSize() > 4 {
		t.Fatalf("vault exceeded capacity 4: got %d", eng.VaultSize())
	}
}

func TestStreamingSplitChunkRestorationTextAndToolArgs(t *testing.T) {
	ctx := context.Background()
	plug := NewPrivacyMaskingPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot", "ui.patch"),
		plugintest.WithConfig(map[string]any{
			"custom_words": `my"quoted\secret`,
		}),
	)

	apiKey := "sk-proj-9876543210fedcba9876"
	pemKey := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEF\n-----END PRIVATE KEY-----"
	quotedSecret := `my"quoted\secret`
	email := "alice@acme.io"

	// 1. Outbound request masking across System, Text, ToolCall, and ToolRes.
	req := &sidecar.IRRequest{
		Model: "claude-sonnet-4-6",
		System: []sidecar.IRPart{
			{Kind: sidecar.PartText, Text: "Owner email: " + email},
		},
		Messages: []sidecar.IRMessage{
			{
				Role: "user",
				Parts: []sidecar.IRPart{
					{Kind: sidecar.PartText, Text: "Use key " + apiKey + " and pem:\n" + pemKey + "\nand tag " + quotedSecret},
				},
			},
			{
				Role: "assistant",
				Parts: []sidecar.IRPart{
					{
						Kind: sidecar.PartToolCall,
						ToolCall: json.RawMessage(mustMarshalJSON(t, map[string]any{
							"call_id":   "call_prev_1",
							"name":      "deploy",
							"arguments": string(mustMarshalJSON(t, map[string]any{"pem": pemKey, "key": apiKey})),
						})),
					},
				},
			},
			{
				Role: "tool",
				Parts: []sidecar.IRPart{
					{
						Kind: sidecar.PartToolResult,
						ToolRes: json.RawMessage(mustMarshalJSON(t, map[string]any{
							"call_id": "call_prev_1",
							"tool":    "deploy",
							"content": []map[string]any{
								{"kind": "text", "text": "Connected with " + apiKey},
							},
						})),
					},
				},
			},
		},
	}

	reqMeta := map[string]any{"request_id": "req-stream-1"}
	dec, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, req, reqMeta)
	if err != nil {
		t.Fatalf("EvaluateHook: %v", err)
	}
	if !dec.Allow || dec.MutatedReq == nil {
		t.Fatalf("expected allow + MutatedReq, got %+v", dec)
	}
	if gotCount, ok := dec.Meta["privacy_masked"].(float64); !ok || gotCount != 7 {
		t.Fatalf("expected privacy_masked=7 (1 sys email + 3 user + 2 tool_call + 1 tool_res), got %#v", dec.Meta["privacy_masked"])
	}

	// Ensure ZERO raw secrets remain anywhere in the outbound MutatedReq JSON.
	mutBytes := mustMarshalJSON(t, dec.MutatedReq)
	mutStr := string(mutBytes)
	for _, rawSecret := range []string{apiKey, "MIIEvQIBADANBgkqhkiG9w0BAQEF", email, `my\"quoted\\secret`} {
		if strings.Contains(mutStr, rawSecret) {
			t.Fatalf("raw secret %q leaked into outbound MutatedReq: %s", rawSecret, mutStr)
		}
	}

	// Extract deterministic placeholders assigned to each secret from the mutated request.
	emailPH := rePlaceholder.FindString(dec.MutatedReq.System[0].Text)
	userPHs := rePlaceholder.FindAllString(dec.MutatedReq.Messages[0].Parts[0].Text, -1)
	if emailPH == "" || len(userPHs) != 3 {
		t.Fatalf("unexpected placeholders: email=%q user=%v (text=%q)", emailPH, userPHs, dec.MutatedReq.Messages[0].Parts[0].Text)
	}
	apiKeyPH, pemPH, quotedPH := userPHs[0], userPHs[1], userPHs[2]

	// Verify deterministic stability: ToolCall & ToolRes reused the EXACT SAME placeholders!
	if !strings.Contains(string(dec.MutatedReq.Messages[1].Parts[0].ToolCall), apiKeyPH) ||
		!strings.Contains(string(dec.MutatedReq.Messages[1].Parts[0].ToolCall), pemPH) {
		t.Fatalf("ToolCall did not reuse deterministic placeholders: %s", string(dec.MutatedReq.Messages[1].Parts[0].ToolCall))
	}
	if !strings.Contains(string(dec.MutatedReq.Messages[2].Parts[0].ToolRes), apiKeyPH) {
		t.Fatalf("ToolRes did not reuse deterministic placeholder: %s", string(dec.MutatedReq.Messages[2].Parts[0].ToolRes))
	}

	// 2. Stream text restoration with placeholder split across 3 tiny chunks + brace-boundary split + incomplete "{{not_a_placeholder".
	textChunks := []string{
		"Key=",
		apiKeyPH[:6],                // "{{API_"
		apiKeyPH[6:13],              // "KEY_xxx"
		apiKeyPH[13:],               // "xxxxx}}"
		" Email={",                  // split right between '{' and '{'!
		emailPH[1 : len(emailPH)-1], // "{EMAIL_xxxxxxxx}" (missing last '}')
		"} Tail {{not_a_placeholder",
	}
	var rebuiltText strings.Builder
	for _, ch := range textChunks {
		d, err := h.EvaluateEvent(ctx, &sidecar.IREvent{
			Kind:      sidecar.EventPartDelta,
			Index:     0,
			PartKind:  sidecar.PartText,
			DeltaText: ch,
		}, reqMeta)
		if err != nil {
			t.Fatalf("EvaluateEvent text delta %q: %v", ch, err)
		}
		if !d.Allow {
			t.Fatalf("unexpected block on event: %+v", d)
		}
		if d.MutatedEvent != nil {
			rebuiltText.WriteString(d.MutatedEvent.DeltaText)
		} else {
			rebuiltText.WriteString(ch)
		}
	}
	// Before EventPartEnd, "{{not_a_placeholder" MUST still be buffered (not emitted yet).
	if strings.Contains(rebuiltText.String(), "{{not_a_placeholder") {
		t.Fatalf("expected incomplete prefix buffered before EventPartEnd, already got: %q", rebuiltText.String())
	}

	// Flush on EventPartEnd (passing pre-flush emitted text as host streamPartTracker does).
	endTextDec, err := h.EvaluateEvent(ctx, &sidecar.IREvent{
		Kind:     sidecar.EventPartEnd,
		Index:    0,
		PartKind: sidecar.PartText,
		Part: &sidecar.IRPart{
			Kind: sidecar.PartText,
			Text: rebuiltText.String(),
		},
	}, reqMeta)
	if err != nil {
		t.Fatalf("EvaluateEvent text part_end: %v", err)
	}
	if endTextDec.MutatedEvent == nil {
		t.Fatal("expected MutatedEvent flushing incomplete suffix on EventPartEnd")
	}
	rebuiltText.WriteString(endTextDec.MutatedEvent.DeltaText)
	wantText := "Key=" + apiKey + " Email=" + email + " Tail {{not_a_placeholder"
	if rebuiltText.String() != wantText {
		t.Fatalf("streamed text mismatch:\nwant: %q\ngot:  %q", wantText, rebuiltText.String())
	}
	if endTextDec.MutatedEvent.Part == nil || endTextDec.MutatedEvent.Part.Text != wantText {
		t.Fatalf("EventPartEnd Part.Text mismatch:\nwant: %q\ngot:  %+v", wantText, endTextDec.MutatedEvent.Part)
	}

	// 3. Stream tool call DeltaArgs restoration with split multiline PEM key & quoted/backslash secret!
	// Each placeholder is split across 3 tiny chunks inside JSON string values.
	argsChunks := []string{
		`{"pem":"` + pemPH[:7],
		pemPH[7:15],
		pemPH[15:] + `","secret":"` + quotedPH[:5],
		quotedPH[5:12],
		quotedPH[12:] + `","api_key":"` + apiKeyPH[:4],
		apiKeyPH[4:10],
		apiKeyPH[10:] + `"}`,
	}
	var rebuiltArgs strings.Builder
	for _, ch := range argsChunks {
		d, err := h.EvaluateEvent(ctx, &sidecar.IREvent{
			Kind:      sidecar.EventPartDelta,
			Index:     1,
			PartKind:  sidecar.PartToolCall,
			CallID:    "call_live_1",
			ToolName:  "apply_secret",
			DeltaArgs: ch,
		}, reqMeta)
		if err != nil {
			t.Fatalf("EvaluateEvent args delta %q: %v", ch, err)
		}
		if d.MutatedEvent != nil {
			rebuiltArgs.WriteString(d.MutatedEvent.DeltaArgs)
		} else {
			rebuiltArgs.WriteString(ch)
		}
	}

	// Concatenated DeltaArgs MUST be strictly valid JSON that unmarshals back to exact raw secrets!
	var parsedArgs struct {
		PEM    string `json:"pem"`
		Secret string `json:"secret"`
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal([]byte(rebuiltArgs.String()), &parsedArgs); err != nil {
		t.Fatalf("restored DeltaArgs is NOT valid JSON: %v\nraw: %s", err, rebuiltArgs.String())
	}
	if parsedArgs.PEM != pemKey {
		t.Fatalf("PEM mismatch:\nwant: %q\ngot:  %q", pemKey, parsedArgs.PEM)
	}
	if parsedArgs.Secret != quotedSecret {
		t.Fatalf("quoted secret mismatch:\nwant: %q\ngot:  %q", quotedSecret, parsedArgs.Secret)
	}
	if parsedArgs.APIKey != apiKey {
		t.Fatalf("api_key mismatch:\nwant: %q\ngot:  %q", apiKey, parsedArgs.APIKey)
	}

	// 4. Verify EventPartEnd with un-streamed Part.ToolCall also restores JSON-escaped placeholders cleanly.
	rawPartEndTC := mustMarshalJSON(t, map[string]any{
		"call_id":   "call_live_2",
		"name":      "apply_secret",
		"arguments": fmt.Sprintf(`{"pem":"%s","secret":"%s"}`, pemPH, quotedPH),
	})
	endTCDec, err := h.EvaluateEvent(ctx, &sidecar.IREvent{
		Kind:     sidecar.EventPartEnd,
		Index:    2,
		PartKind: sidecar.PartToolCall,
		Part: &sidecar.IRPart{
			Kind:     sidecar.PartToolCall,
			ToolCall: rawPartEndTC,
		},
	}, reqMeta)
	if err != nil || endTCDec.MutatedEvent == nil || endTCDec.MutatedEvent.Part == nil {
		t.Fatalf("EventPartEnd Part.ToolCall failed: dec=%+v err=%v", endTCDec, err)
	}
	var tcObj struct {
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal(endTCDec.MutatedEvent.Part.ToolCall, &tcObj); err != nil {
		t.Fatalf("unmarshal restored Part.ToolCall: %v", err)
	}
	var tcInner struct {
		PEM    string `json:"pem"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal([]byte(tcObj.Arguments), &tcInner); err != nil {
		t.Fatalf("Part.ToolCall arguments invalid JSON: %v (raw=%s)", err, tcObj.Arguments)
	}
	if tcInner.PEM != pemKey || tcInner.Secret != quotedSecret {
		t.Fatalf("Part.ToolCall restored mismatch: got %+v", tcInner)
	}

	// 5. EventResponseEnd cleans up request stream state (no memory leak).
	if _, err := h.EvaluateEvent(ctx, &sidecar.IREvent{
		Kind:     sidecar.EventResponseEnd,
		Finish:   sidecar.FinishStop,
		Terminal: true,
	}, reqMeta); err != nil {
		t.Fatalf("EvaluateEvent response_end: %v", err)
	}
	if active := plug.stream.ActiveSessions(); active != 0 {
		t.Fatalf("expected 0 active stream sessions after EventResponseEnd, got %d", active)
	}
}

func TestActionBlockAndActionWarn(t *testing.T) {
	ctx := context.Background()

	// 1. action == "block" rejects with HTTP 400 and never leaks the secret in BlockMsg.
	plugBlock := NewPrivacyMaskingPlugin()
	hBlock := plugintest.NewHarness(t, plugBlock.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot", "ui.patch"),
		plugintest.WithConfig(map[string]any{"action": ActionBlock}),
	)
	secret := "sk-blocktest1234567890abcdef"
	req := &sidecar.IRRequest{
		Model: "gpt-5.4",
		Messages: []sidecar.IRMessage{
			{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "My key is " + secret}}},
		},
	}
	decBlock, err := hBlock.EvaluateHook(ctx, sidecar.HookOnRequest, req, map[string]any{"request_id": "req-blk-1"})
	if err != nil {
		t.Fatalf("EvaluateHook block: %v", err)
	}
	if decBlock.Allow {
		t.Fatalf("expected block denial, got allow: %+v", decBlock)
	}
	if decBlock.BlockStatus != http.StatusBadRequest || decBlock.BlockCode != BlockCodePrivacyBlocked {
		t.Fatalf("expected 400 %s, got status=%d code=%q", BlockCodePrivacyBlocked, decBlock.BlockStatus, decBlock.BlockCode)
	}
	if decBlock.BlockMsg == "" || strings.Contains(decBlock.BlockMsg, secret) {
		t.Fatalf("BlockMsg must be non-empty and never leak secret: %q", decBlock.BlockMsg)
	}
	if decBlock.Meta["privacy_action"] != "blocked" {
		t.Fatalf("unexpected block meta: %+v", decBlock.Meta)
	}

	// 2. action == "warn" allows WITHOUT mutating and records warning in audit.
	plugWarn := NewPrivacyMaskingPlugin()
	hWarn := plugintest.NewHarness(t, plugWarn.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot", "ui.patch"),
		plugintest.WithConfig(map[string]any{"action": ActionWarn}),
	)
	decWarn, err := hWarn.EvaluateHook(ctx, sidecar.HookOnRequest, req, map[string]any{"request_id": "req-warn-1"})
	if err != nil {
		t.Fatalf("EvaluateHook warn: %v", err)
	}
	if !decWarn.Allow {
		t.Fatalf("expected warn to allow request, got %+v", decWarn)
	}
	if decWarn.MutatedReq != nil {
		t.Fatalf("expected warn NOT to mutate request, got %+v", decWarn.MutatedReq)
	}
	if decWarn.Meta["privacy_action"] != "warned" {
		t.Fatalf("unexpected warn meta: %+v", decWarn.Meta)
	}
	if count, ok := decWarn.Meta["privacy_masked"].(float64); !ok || count != 1 {
		t.Fatalf("expected privacy_masked=1 in warn meta, got %#v", decWarn.Meta["privacy_masked"])
	}
	recs := plugWarn.snapshotRecords()
	if len(recs) != 1 || recs[0].Action != "warned" || recs[0].RequestID != "req-warn-1" {
		t.Fatalf("expected 1 warned audit record, got %+v", recs)
	}
}

func TestKVAuditAndLogsNeverStoreRawSecrets(t *testing.T) {
	// Wire a raw JSON-RPC server over io.Pipe so we can inspect EVERY raw KV payload
	// written to host.kv.put and EVERY host.log message directly!
	hostToPlugR, hostToPlugW := io.Pipe()
	plugToHostR, plugToHostW := io.Pipe()

	plug := NewPrivacyMaskingPlugin()
	srv := sidecar.NewServer(hostToPlugR, plugToHostW, plug.Handler())
	srv.HandleGatewayEvent(plug.EvaluateEvent)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	srvDone := make(chan error, 1)
	go func() {
		err := srv.Run(ctx)
		_ = plugToHostW.Close()
		srvDone <- err
	}()

	var (
		mu       sync.Mutex
		kvStore  = make(map[string][]byte)
		logs     []string
		writeMu  sync.Mutex
		pending  = make(map[string]chan sidecar.RPCMessage)
		nextCall int
	)

	writeHost := func(msg sidecar.RPCMessage) error {
		msg.JSONRPC = "2.0"
		b, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err = hostToPlugW.Write(append(b, '\n'))
		return err
	}

	go func() {
		br := bufio.NewReader(plugToHostR)
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				return
			}
			var msg sidecar.RPCMessage
			if err := json.Unmarshal(line, &msg); err != nil {
				continue
			}
			if msg.Method == "" {
				var key string
				if err := json.Unmarshal(msg.ID, &key); err != nil {
					key = strings.TrimSpace(string(msg.ID))
				}
				mu.Lock()
				ch := pending[key]
				delete(pending, key)
				mu.Unlock()
				if ch != nil {
					ch <- msg
				}
				continue
			}

			switch msg.Method {
			case "host.kv.get":
				var p struct {
					Collection string `json:"collection"`
					Key        string `json:"key"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				mu.Lock()
				val, found := kvStore[p.Collection+"|"+p.Key]
				mu.Unlock()
				var res []byte
				if !found {
					res = []byte(`{"found":false}`)
				} else {
					res, _ = json.Marshal(map[string]any{"found": true, "value": val, "version": 1})
				}
				_ = writeHost(sidecar.RPCMessage{ID: msg.ID, Result: res})

			case "host.kv.put":
				var p struct {
					Collection string `json:"collection"`
					Key        string `json:"key"`
					Value      []byte `json:"value"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				mu.Lock()
				kvStore[p.Collection+"|"+p.Key] = append([]byte(nil), p.Value...)
				mu.Unlock()
				_ = writeHost(sidecar.RPCMessage{ID: msg.ID, Result: []byte(`{"version":1}`)})

			case "host.log":
				var p struct {
					Level   string `json:"level"`
					Message string `json:"message"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				mu.Lock()
				logs = append(logs, p.Level+": "+p.Message)
				mu.Unlock()
				_ = writeHost(sidecar.RPCMessage{ID: msg.ID, Result: []byte(`{"ok":true}`)})
			}
		}
	}()

	call := func(method string, params any) sidecar.RPCMessage {
		t.Helper()
		mu.Lock()
		nextCall++
		idKey := fmt.Sprintf("c-%d", nextCall)
		ch := make(chan sidecar.RPCMessage, 1)
		pending[idKey] = ch
		mu.Unlock()
		idRaw, _ := json.Marshal(idKey)
		pRaw, _ := json.Marshal(params)
		if err := writeHost(sidecar.RPCMessage{ID: idRaw, Method: method, Params: pRaw}); err != nil {
			t.Fatalf("write %s: %v", method, err)
		}
		select {
		case resp := <-ch:
			if resp.Error != nil {
				t.Fatalf("rpc %s error: %+v", method, resp.Error)
			}
			return resp
		case <-ctx.Done():
			t.Fatalf("timeout waiting for %s", method)
			return sidecar.RPCMessage{}
		}
	}

	call("initialize", map[string]any{"config": map[string]any{"custom_words": "pin"}})

	rawSecrets := []string{
		"sk-topsecret9988776655443322",
		"ghp_secretGitHubToken1234567890",
		"AKIAIOSFODNN7EXAMPLE",
		"postgres://dbadmin:UltraSecretPW99@pg.internal:5432/core",
		"founder@secretcorp.io",
		"4532-1488-0343-6464",
		"11010519491231002X",
		"13812345678",
		"pin",
	}

	call("gateway.hook", map[string]any{
		"stage": sidecar.HookOnRequest,
		"request": &sidecar.IRRequest{
			Model: "claude-opus-4-6",
			Messages: []sidecar.IRMessage{
				{
					Role: "user",
					Parts: []sidecar.IRPart{
						{Kind: sidecar.PartText, Text: strings.Join(rawSecrets, " | ")},
					},
				},
			},
		},
		"meta": map[string]any{"request_id": "req-kv-audit-1"},
	})

	// Inspect KV audit entries directly.
	mu.Lock()
	auditRecentBytes := append([]byte(nil), kvStore["audit|recent"]...)
	auditStatsBytes := append([]byte(nil), kvStore["audit|stats"]...)
	allLogs := strings.Join(logs, "\n")
	mu.Unlock()

	if len(auditRecentBytes) == 0 || len(auditStatsBytes) == 0 {
		t.Fatalf("expected audit|recent and audit|stats persisted in KV; keys=%v", kvStore)
	}

	var recs []AuditRecord
	if err := json.Unmarshal(auditRecentBytes, &recs); err != nil {
		t.Fatalf("unmarshal audit|recent: %v", err)
	}
	if len(recs) != 1 || recs[0].RequestID != "req-kv-audit-1" || recs[0].Action != "masked" || recs[0].TotalCount != len(rawSecrets) {
		t.Fatalf("unexpected audit record: %+v", recs)
	}

	auditDump := string(auditRecentBytes) + "\n" + string(auditStatsBytes)
	for _, secret := range rawSecrets {
		if strings.Contains(auditDump, secret) {
			t.Fatalf("PRIVACY VIOLATION: raw secret %q found in KV audit payload!\n%s", secret, auditDump)
		}
		if strings.Contains(allLogs, secret) {
			t.Fatalf("PRIVACY VIOLATION: raw secret %q found in host logs!\n%s", secret, allLogs)
		}
	}

	// Verify redacted item preview format for normal secrets (first 3 chars + "***") and short word ("***").
	foundAPIKeyPreview := false
	foundShortPreview := false
	for _, it := range recs[0].Items {
		if it.Kind == "API_KEY" && it.PreviewPrefix == "sk-***" && it.Length == len("sk-topsecret9988776655443322") {
			foundAPIKeyPreview = true
		}
		if it.Kind == "CUSTOM" && it.PreviewPrefix == "***" && it.Length == 3 {
			foundShortPreview = true
		}
	}
	if !foundAPIKeyPreview || !foundShortPreview {
		t.Fatalf("unexpected redacted previews: %+v", recs[0].Items)
	}

	_ = writeHost(sidecar.RPCMessage{Method: "shutdown"})
	_ = hostToPlugW.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("srv.Run: %v", err)
	}
}

func TestSDUIAuditPageSlotPatchesAndLiveTester(t *testing.T) {
	ctx := context.Background()
	plug := NewPrivacyMaskingPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot", "ui.patch"),
	)

	// 1. UI Patch verification.
	patches, err := h.GetUIPatches(ctx)
	if err != nil {
		t.Fatalf("GetUIPatches: %v", err)
	}
	if len(patches) != 1 || patches[0].Target != "v1:table:usage_logs" || patches[0].Op != sdui.PatchInsertColumn ||
		patches[0].Column == nil || patches[0].Column.ID != "privacy_masked" || patches[0].Column.Renderer != "meta:privacy_masked" {
		t.Fatalf("unexpected patches: %+v", patches)
	}

	// 2. Dashboard/Usage KPI slot verification.
	slotView, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "slot:usage.summary.cards",
		Kind:   "slot",
		SlotID: sdui.SlotUsageSummaryCards,
	})
	if err != nil || slotView.Root == nil || slotView.Root.ID != "pm-stats-slot-card" {
		t.Fatalf("RenderUIView slot failed: view=%+v err=%v", slotView, err)
	}

	// 3. Initial Audit page render.
	pageView, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "page:audit",
		Kind:   "page",
		Route:  "audit",
	})
	if err != nil || pageView.Root == nil {
		t.Fatalf("RenderUIView audit page failed: view=%+v err=%v", pageView, err)
	}
	if findNodeByID(pageView.Root, "pm-kpi-grid") == nil ||
		findNodeByID(pageView.Root, "pm-policy-card") == nil ||
		findNodeByID(pageView.Root, "pm-tester-card") == nil ||
		findNodeByID(pageView.Root, "pm-audit-table") == nil {
		t.Fatalf("missing expected audit page sections in tree: %+v", pageView.Root)
	}

	// 4. Interactive "试一试 (Live Masking Tester)" MUST show masked + restored output and NEVER write to audit!
	sampleText := "Key sk-liveTesterKey1234567890 and email bob@acme.io and phone 13912345678"
	testResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:audit",
		ActionID: "test_mask",
		FormValues: map[string]any{
			"test_input": sampleText,
		},
	})
	if err != nil || testResp.Root == nil {
		t.Fatalf("HandleUIEvent test_mask failed: resp=%+v err=%v", testResp, err)
	}
	maskedRow := findNodeByID(testResp.Root, "pm-tester-masked-output")
	restoredRow := findNodeByID(testResp.Root, "pm-tester-restored-output")
	itemsTable := findNodeByID(testResp.Root, "pm-tester-items-table")
	if maskedRow == nil || restoredRow == nil || itemsTable == nil {
		t.Fatalf("missing live tester result nodes: masked=%v restored=%v table=%v", maskedRow, restoredRow, itemsTable)
	}
	maskedVal, _ := maskedRow.Props["value"].(string)
	restoredVal, _ := restoredRow.Props["value"].(string)
	if strings.Contains(maskedVal, "sk-liveTesterKey1234567890") || strings.Contains(maskedVal, "bob@acme.io") || strings.Contains(maskedVal, "13912345678") {
		t.Fatalf("live tester masked output still contains raw sensitive values: %q", maskedVal)
	}
	if restoredVal != sampleText {
		t.Fatalf("live tester restored output mismatch:\nwant: %q\ngot:  %q", sampleText, restoredVal)
	}
	rows, _ := itemsTable.Props["rows"].([]any)
	if len(rows) != 3 {
		t.Fatalf("expected 3 detected items in live tester table, got %d (%#v)", len(rows), itemsTable.Props["rows"])
	}
	// Crucial guarantee: live tester MUST NOT write to audit records, stats, or production vault!
	if len(plug.snapshotRecords()) != 0 || plug.snapshotStats().TotalProtectedRequests != 0 || plug.engine.VaultSize() != 0 {
		t.Fatalf("live tester polluted audit or production vault: recs=%d stats=%+v vault=%d",
			len(plug.snapshotRecords()), plug.snapshotStats(), plug.engine.VaultSize())
	}

	// 5. Policy quick controls via SDUI events.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:audit",
		ActionID: "save_policy",
		FormValues: map[string]any{
			"privacy_enabled": true,
			"privacy_action":  "warn",
			"mask_secrets":    true,
			"mask_pii":        false,
			"custom_words":    "SecretCodenameA, SecretCodenameB",
			"allowlist":       "sk-public-allow-1234567890",
		},
	}); err != nil {
		t.Fatalf("save_policy: %v", err)
	}
	pol := plug.snapshotPolicy()
	if pol.Action != ActionWarn || pol.MaskPII || !pol.MaskSecrets || len(pol.CustomWords) != 2 || len(pol.Allowlist) != 1 {
		t.Fatalf("unexpected policy after save_policy: %+v", pol)
	}

	// Segmented numeric index toggle back to ActionMask (0).
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:audit",
		ActionID:   "set_action",
		FormValues: map[string]any{"privacy_action": float64(0)},
	}); err != nil {
		t.Fatalf("set_action: %v", err)
	}
	if got := plug.snapshotPolicy().Action; got != ActionMask {
		t.Fatalf("expected ActionMask after set_action(0), got %q", got)
	}
}

func TestConcurrentMaskAndStreamUnmaskRace(t *testing.T) {
	ctx := context.Background()
	plug := NewPrivacyMaskingPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot", "ui.patch"),
	)

	var wg sync.WaitGroup
	const workers = 12
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			reqID := fmt.Sprintf("req-conc-%d", id)
			secret := fmt.Sprintf("sk-concurrent-%02d-abcdef1234567890", id)
			meta := map[string]any{"request_id": reqID}

			dec, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, &sidecar.IRRequest{
				Model: "gpt-5.4",
				Messages: []sidecar.IRMessage{
					{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Token=" + secret}}},
				},
			}, meta)
			if err != nil {
				errCh <- fmt.Errorf("worker %d hook: %w", id, err)
				return
			}
			if !dec.Allow || dec.MutatedReq == nil {
				errCh <- fmt.Errorf("worker %d expected mutated req", id)
				return
			}
			ph := rePlaceholder.FindString(dec.MutatedReq.Messages[0].Parts[0].Text)
			if ph == "" {
				errCh <- fmt.Errorf("worker %d missing placeholder", id)
				return
			}

			var out strings.Builder
			for _, part := range []string{"Echo:", ph[:5], ph[5:11], ph[11:]} {
				evDec, err := h.EvaluateEvent(ctx, &sidecar.IREvent{
					Kind:      sidecar.EventPartDelta,
					Index:     0,
					PartKind:  sidecar.PartText,
					DeltaText: part,
				}, meta)
				if err != nil {
					errCh <- fmt.Errorf("worker %d delta: %w", id, err)
					return
				}
				if evDec.MutatedEvent != nil {
					out.WriteString(evDec.MutatedEvent.DeltaText)
				} else {
					out.WriteString(part)
				}
			}
			if _, err := h.EvaluateEvent(ctx, &sidecar.IREvent{
				Kind:     sidecar.EventResponseEnd,
				Finish:   sidecar.FinishStop,
				Terminal: true,
			}, meta); err != nil {
				errCh <- fmt.Errorf("worker %d response_end: %w", id, err)
				return
			}
			if out.String() != "Echo:"+secret {
				errCh <- fmt.Errorf("worker %d restored mismatch: got %q want %q", id, out.String(), "Echo:"+secret)
				return
			}
		}(i)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}
	if active := plug.stream.ActiveSessions(); active != 0 {
		t.Fatalf("expected 0 active stream sessions after concurrent completion, got %d", active)
	}
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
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
