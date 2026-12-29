package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	idxPath := filepath.Join(dir, "index.json")
	sigPath := idxPath + ".sig"
	b, err := os.ReadFile(idxPath)
	if err != nil || bytes.Contains(b, []byte("expires_at")) {
		t.Fatal("new catalogs must not expire")
	}
	original, err := os.ReadFile(sigPath)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := readHex(key, ed25519.SeedSize)
	if err != nil {
		t.Fatal(err)
	}
	var legacy map[string]any
	if err = json.Unmarshal(b, &legacy); err != nil {
		t.Fatal(err)
	}
	signed := func() {
		raw, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		sig := hex.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), raw))
		if err = os.WriteFile(idxPath, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(sigPath, []byte(sig), 0600); err != nil {
			t.Fatal(err)
		}
	}
	legacy["created_at"] = time.Now().Add(-365 * 24 * time.Hour)
	legacy["expires_at"] = time.Now().Add(-275 * 24 * time.Hour)
	signed()
	if err := run([]string{"verify", "-pub", pub, "-dir", dir}); err != nil {
		t.Fatalf("legacy index: %v", err)
	}
	if err := run([]string{"verify", "-pub", pub, "-dir", dir, "-newer-than", dir}); err == nil {
		t.Fatal("duplicate sequence accepted")
	}
	legacy["created_at"] = time.Now().Add(time.Hour)
	signed()
	if run([]string{"verify", "-pub", pub, "-dir", dir}) == nil {
		t.Fatal("future index accepted")
	}
	if err = os.WriteFile(idxPath, b, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(sigPath, original, 0600); err != nil {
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

func TestSigningConfig(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, "market.local.json")
	t.Setenv("MARKET_CONFIG", cfg)
	t.Setenv("MARKET_KEY", "")
	if _, err := signingKeyPath("", ""); err == nil {
		t.Fatal("missing explicit config ignored")
	}
	if err := os.WriteFile(cfg, []byte(`{"private_key_path":"my folder/key"}`), 0600); err != nil {
		t.Fatal(err)
	}
	path, err := signingKeyPath("", "")
	if err != nil || path != filepath.Join(root, "my folder/key") {
		t.Fatalf("relative key path: %v", err)
	}
	if err := os.WriteFile(cfg, []byte(`{"private_key":"never accepted"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := signingKeyPath("", ""); err == nil {
		t.Fatal("inline key accepted")
	}
	t.Setenv("MARKET_KEY", filepath.Join(root, "env"))
	if path, err := signingKeyPath("", ""); err != nil || path != filepath.Join(root, "env") {
		t.Fatal("environment priority")
	}
	if path, err := signingKeyPath(filepath.Join(root, "flag"), ""); err != nil || path != filepath.Join(root, "flag") {
		t.Fatal("argument priority")
	}
}

func TestOfficialSourceConsistency(t *testing.T) {
	entries, err := readListings("plugins", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkSources("official", entries); err != nil {
		t.Fatal(err)
	}
}

func TestCheckSourcesMatchesIDAndRejectsDrift(t *testing.T) {
	dir := t.TempDir()
	mf := map[string]any{"id": "mytoken-a", "version": "1.0.0"}
	listings := []listing{{Manifest: mf}, {Manifest: map[string]any{"id": "community-tool"}}}
	if checkSources(dir, listings) == nil {
		t.Fatal("missing source accepted")
	}
	add := func(name string, version string) {
		t.Helper()
		root := filepath.Join(dir, name)
		if err := os.MkdirAll(root, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example"), 0644); err != nil {
			t.Fatal(err)
		}
		raw := []byte(`{"id":"mytoken-a","version":"` + version + `"}`)
		if err := os.WriteFile(filepath.Join(root, "manifest.json"), raw, 0644); err != nil {
			t.Fatal(err)
		}
	}
	add("legacy-name", "1.0.1")
	if checkSources(dir, listings) == nil {
		t.Fatal("version drift accepted")
	}
	add("legacy-name", "1.0.0")
	if err := checkSources(dir, listings); err != nil {
		t.Fatal(err)
	}
	add("duplicate", "1.0.0")
	if checkSources(dir, listings) == nil {
		t.Fatal("duplicate ID accepted")
	}
}
