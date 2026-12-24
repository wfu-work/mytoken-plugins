package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReview(t *testing.T) {
	id := "sample-tool"
	item := listing{Manifest: map[string]any{"id": id, "version": "1.0.0", "runtime": "sidecar", "entrypoint": "tool", "name": "Tool", "author": "Example"}, Category: "developer", History: []note{{"1.0.0", "First version"}}, Repository: "https://example.org/owner/tool", Commit: strings.Repeat("1", 40)}
	if err := validate(item, id, true); err != nil {
		t.Fatal(err)
	}
	item.Manifest["permissions"] = []any{"kv.storage", "unknown"}
	if validate(item, id, true) == nil {
		t.Fatal("unknown permission")
	}
	delete(item.Manifest, "permissions")
	item.Featured = true
	if validate(item, id, true) == nil {
		t.Fatal("self promotion")
	}
	item.Featured = false
	item.Manifest["entrypoint"] = "../other"
	if validate(item, id, true) == nil {
		t.Fatal("invalid path")
	}
	if matchesTarget([]byte("MZ"), "windows/amd64", "sidecar") {
		t.Fatal("wrong target")
	}
}

func TestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	id := "mytoken-example"
	root := filepath.Join(dir, "plugins")
	if err := os.MkdirAll(filepath.Join(root, id), 0700); err != nil {
		t.Fatal(err)
	}
	item := listing{Manifest: map[string]any{"id": id, "version": "1.0.0", "runtime": "ui_patch", "name": "Tool", "author": "Example"}, Category: "developer", History: []note{{"1.0.0", "Initial version"}}}
	b, _ := json.Marshal(item)
	if err := os.WriteFile(filepath.Join(root, id, "listing.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(item.Manifest)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tarw := tar.NewWriter(gz)
	if err := tarw.WriteHeader(&tar.Header{Name: "manifest.json", Size: int64(len(body)), Mode: 0644}); err != nil {
		t.Fatal(err)
	}
	if _, err := tarw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tarw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, filename(item, "linux/amd64"))
	if err := os.WriteFile(pkg, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	key, pub := filepath.Join(dir, "key"), filepath.Join(dir, "pub")
	if err := run([]string{"keygen", "-key", key, "-pub", pub}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"build", "-key", key, "-pub", pub, "-registry", root, "-dir", dir, "-targets", "linux/amd64"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pkg, append(buf.Bytes(), 1), 0600); err != nil {
		t.Fatal(err)
	}
	if run([]string{"verify", "-pub", pub, "-dir", dir}) == nil {
		t.Fatal("changed archive accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "index.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if run([]string{"verify", "-pub", pub, "-dir", dir, "-index-only"}) == nil {
		t.Fatal("changed index accepted")
	}
}
