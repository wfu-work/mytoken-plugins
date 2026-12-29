package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The normal registry is assembled in memory. A standalone private registry
// can still supply complete listings without a checkout of the Go modules.
func readRegistry(registry string, review bool) ([]listing, error) {
	var entries []listing
	var err error
	switch {
	case filepath.Clean(registry) == "plugins":
		entries, err = readOfficial(registry)
		if err == nil {
			var community []listing
			community, err = readListings("community", true)
			entries = append(entries, community...)
		}
	case filepath.Base(registry) == "submissions":
		if !review {
			return nil, errors.New("submissions cannot be published")
		}
		return readListings(registry, true)
	case filepath.Base(registry) == "community" && review:
		return readListings(registry, true)
	default:
		entries, err = readListings(registry, filepath.Base(registry) == "community")
	}
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("empty registry")
	}
	// Preserve the published order independently of the source directory names.
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.Featured != b.Featured {
			return a.Featured
		}
		return a.Manifest["id"].(string) < b.Manifest["id"].(string)
	})
	return entries, nil
}

func readOfficial(root string) ([]listing, error) {
	entries, err := readDirectories(root, func(dir string) (listing, error) {
		var e listing
		if info, err := os.Lstat(filepath.Join(dir, "go.mod")); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return e, errors.New("expected a regular go.mod")
		}
		if _, err := os.Lstat(filepath.Join(dir, "listing.json")); !errors.Is(err, os.ErrNotExist) {
			return e, errors.New("unexpected listing.json, use manifest.json and market.json")
		}
		if err := readJSON(filepath.Join(dir, "manifest.json"), &e.Manifest); err != nil {
			return e, err
		}
		if err := readJSON(filepath.Join(dir, "market.json"), &e.marketMetadata); err != nil {
			return e, err
		}
		id, _ := e.Manifest["id"].(string)
		if !strings.HasPrefix(id, "mytoken-") {
			return e, errors.New("expected a reserved mytoken- ID")
		}
		return e, validate(e, id, false)
	})
	if err == nil && len(entries) == 0 {
		return nil, errors.New("no official plugins found")
	}
	return entries, err
}

// Keep the listing-only boundary for external plugins. Nothing in these
// directories is built, imported or executed by the official build.
func readListings(root string, community bool) ([]listing, error) {
	return readDirectories(root, func(dir string) (listing, error) {
		var e listing
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != 1 || files[0].Name() != "listing.json" {
			return e, errors.New("only listing.json allowed")
		}
		if err := readJSON(filepath.Join(dir, "listing.json"), &e); err != nil {
			return e, err
		}
		if e.SourceSHA != "" {
			return e, errors.New("source_sha256 is reserved for the release tool")
		}
		return e, validate(e, filepath.Base(dir), community)
	})
}

func readDirectories(root string, load func(string) (listing, error)) ([]listing, error) {
	files, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var entries []listing
	seen := make(map[string]string)
	for _, f := range files {
		if strings.HasPrefix(f.Name(), ".") || f.Name() == "README.md" {
			continue
		}
		dir := filepath.Join(root, f.Name())
		if !f.IsDir() {
			return nil, fmt.Errorf("expected a directory: %s", dir)
		}
		entry, err := load(dir)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", dir, err)
		}
		id := entry.Manifest["id"].(string)
		if prev, ok := seen[id]; ok {
			return nil, fmt.Errorf("duplicate ID %q in %s and %s", id, prev, dir)
		}
		seen[id] = dir
		entries = append(entries, entry)
	}
	return entries, nil
}

func readJSON(path string, out any) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 256<<10 {
		return fmt.Errorf("invalid file %s", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return fmt.Errorf("%s: trailing JSON data", path)
	}
	return nil
}
