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
	item := listing{
		Manifest:       map[string]any{"id": id, "version": "1.0.0", "runtime": "sidecar", "entrypoint": "tool", "name": "Tool", "author": "Example"},
		marketMetadata: marketMetadata{Category: "developer", History: []note{{"1.0.0", "First version"}}},
		Repository:     "https://example.org/owner/tool", Commit: strings.Repeat("1", 40),
	}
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
	t.Chdir(dir)
	if err := os.Mkdir("community", 0700); err != nil {
		t.Fatal(err)
	}
	item := exampleModule(id)
	writeModule(t, "example", item)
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
	t.Setenv("MARKET_KEY", filepath.Join(dir, "absent"))
	check := []string{"check-packages", "-dir", dir, "-targets", "linux/amd64"}
	if err := run(check); err != nil {
		t.Fatalf("unsigned preflight: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.json")); !os.IsNotExist(err) {
		t.Fatal("unsigned check wrote an index")
	}
	for _, targets := range []string{"linux/amd64,linux/amd64", "linux/amd64,linux/arm64", "invalid"} {
		if run([]string{"check-packages", "-dir", dir, "-targets", targets}) == nil {
			t.Fatalf("accepted duplicate, incomplete or invalid matrix %q", targets)
		}
	}
	if err := run([]string{"build", "-key", key, "-pub", pub, "-dir", dir, "-targets", "linux/amd64"}); err != nil {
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
	// A PR compiles only the official modules. A release must still have the
	// independently reviewed archive for every approved community entry.
	community := exampleModule("community-tool")
	community.Repository = "https://example.org/owner/tool"
	community.Commit = strings.Repeat("1", 40)
	writeFixture(t, "community/community-tool/listing.json", community)
	if err := run(append(check, "-official-only")); err != nil {
		t.Fatalf("official build: %v", err)
	}
	if err := run(check); err == nil || !strings.Contains(err.Error(), "community-tool") {
		t.Fatalf("missing community archive: %v", err)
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
