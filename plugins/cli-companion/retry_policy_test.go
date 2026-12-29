package main

import (
	"strings"
	"testing"
)

func TestCodexZeroRetryPolicyAndUserOverridePreservation(t *testing.T) {
	target, ok := FindAgentTarget(t.TempDir(), ClientCodexCLI)
	if !ok {
		t.Fatalf("codex target not found")
	}

	// 1. Apply writes unquoted integer request_max_retries = 0 and stream_max_retries = 0.
	wired, expected, err := computeWiredConfig(target, nil, WireOptions{
		GatewayURL: "http://127.0.0.1:3333",
		APIKey:     "mt_live_test",
		Model:      "gpt-5.4",
	})
	if err != nil {
		t.Fatalf("computeWiredConfig: %v", err)
	}
	s := string(wired)
	if !strings.Contains(s, "request_max_retries = 0") || !strings.Contains(s, "stream_max_retries = 0") {
		t.Fatalf("expected unquoted zero retry fields in config.toml:\n%s", s)
	}
	if !verifyExpectedKeys(target, wired, expected) {
		t.Fatalf("verifyExpectedKeys failed on wired config:\n%s", s)
	}

	// 2. Stripping unmodified managed config removes both zero retry keys.
	stripped, err := stripManagedKeys(target, wired)
	if err != nil {
		t.Fatalf("stripManagedKeys: %v", err)
	}
	if _, ok := GetTOMLKey(string(stripped), "model_providers.mytoken", "request_max_retries"); ok {
		t.Fatalf("expected managed request_max_retries=0 removed on strip:\n%s", string(stripped))
	}

	// 3. If user later edited request_max_retries = 2, cleanup MUST preserve the user override.
	userEdited := SetTOMLIntKey(string(wired), "model_providers.mytoken", "request_max_retries", 2)
	stripped2, err := stripManagedKeys(target, []byte(userEdited))
	if err != nil {
		t.Fatalf("stripManagedKeys(edited): %v", err)
	}
	got, ok := GetTOMLKey(string(stripped2), "model_providers.mytoken", "request_max_retries")
	if !ok || got != "2" {
		t.Fatalf("expected user-customized request_max_retries=2 preserved, got ok=%v val=%q\n%s", ok, got, string(stripped2))
	}
	if _, ok := GetTOMLKey(string(stripped2), "model_providers.mytoken", "stream_max_retries"); ok {
		t.Fatalf("expected untouched stream_max_retries=0 removed")
	}
}
