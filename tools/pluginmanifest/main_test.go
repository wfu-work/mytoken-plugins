package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestWindowsSidecarManifestKeepsOtherFields(t *testing.T) {
	source := []byte(`{"id":"mytoken-test","version":"1.0.0","runtime":"sidecar","entrypoint":"bin/test","extension":{"label":"词渡"}}`)
	m, staged, err := prepare(source, "windows")
	if err != nil {
		t.Fatal(err)
	}
	if m.Entrypoint != "bin/test.exe" {
		t.Fatalf("entrypoint = %q, want bin/test.exe", m.Entrypoint)
	}
	var got struct {
		metadata
		Extension map[string]string
	}
	if err := json.Unmarshal(staged, &got); err != nil {
		t.Fatal(err)
	}
	if got.metadata != m || got.Extension["label"] != "词渡" {
		t.Fatalf("unexpected staged manifest: %s", staged)
	}
}

func TestUnchangedManifest(t *testing.T) {
	for _, tc := range []struct{ goos, runtime, entrypoint string }{
		{"linux", "sidecar", "test"},
		{"windows", "sidecar", "test.exe"},
		{"windows", "wasm", "test.wasm"},
	} {
		source, err := json.Marshal(metadata{"mytoken-test", "1.0.0", tc.runtime, tc.entrypoint})
		if err != nil {
			t.Fatal(err)
		}
		m, staged, err := prepare(source, tc.goos)
		if err != nil || m.Entrypoint != tc.entrypoint || !bytes.Equal(staged, source) {
			t.Errorf("prepare for %v = %q, %s, %v; want original manifest", tc, m.Entrypoint, staged, err)
		}
	}
}

func TestPrepareRejectsUnsafePackagePaths(t *testing.T) {
	for _, path := range []string{"", ".", "../test", "/test", "C:/test", "bin\\test", "bin/../test", "test\tname"} {
		source, err := json.Marshal(metadata{"mytoken-test", "1.0.0", "sidecar", path})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := prepare(source, "windows"); err == nil || !strings.Contains(err.Error(), "entrypoint") {
			t.Errorf("prepare entrypoint %q: got %v, want invalid entrypoint", path, err)
		}
	}
}
