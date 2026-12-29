package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

// Match by manifest ID. Some modules predate the published names.
// Community submissions never enter the first-party build.
func checkSources(dir string, entries []listing) error {
	expected := make(map[string]map[string]any)
	for _, e := range entries {
		id := e.Manifest["id"].(string)
		if strings.HasPrefix(id, "mytoken-") {
			expected[id] = e.Manifest
		}
	}
	dirs, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if strings.HasPrefix(d.Name(), ".") {
			continue
		}
		root := filepath.Join(dir, d.Name())
		if !d.IsDir() {
			return fmt.Errorf("unexpected official source: %s", root)
		}
		if st, err := os.Lstat(filepath.Join(root, "go.mod")); err != nil || !st.Mode().IsRegular() {
			return fmt.Errorf("%s: expected go.mod", root)
		}
		raw, err := os.ReadFile(filepath.Join(root, "manifest.json"))
		if err != nil {
			return err
		}
		var manifest map[string]any
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return fmt.Errorf("%s: %w", root, err)
		}
		id, _ := manifest["id"].(string)
		want, ok := expected[id]
		if !ok {
			return fmt.Errorf("%s: unknown or duplicate official ID %q", root, id)
		}
		if !reflect.DeepEqual(manifest, want) {
			return fmt.Errorf("%s/manifest.json differs from plugins/%s/listing.json", root, id)
		}
		delete(expected, id)
	}
	for id := range expected {
		return fmt.Errorf("missing official module for %s", id)
	}
	return nil
}
