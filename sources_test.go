package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func exampleModule(id string) listing {
	return listing{
		Manifest: map[string]any{
			"id": id, "version": "1.0.0", "runtime": "ui_patch",
			"name": "Tool", "author": "Example",
		},
		marketMetadata: marketMetadata{Category: "developer", History: []note{{"1.0.0", "Initial version"}}},
	}
}

func writeFixture(t *testing.T, path string, data any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func writeModule(t *testing.T, name string, item listing) {
	t.Helper()
	dir := filepath.Join("plugins", name)
	writeFixture(t, filepath.Join(dir, "manifest.json"), item.Manifest)
	writeFixture(t, filepath.Join(dir, "market.json"), item.marketMetadata)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestMergedRegistry(t *testing.T) {
	t.Chdir(t.TempDir())
	first := exampleModule("mytoken-z")
	first.Featured = true
	second := exampleModule("mytoken-web-search")
	third := exampleModule("mytoken-zz")
	writeModule(t, "legacy-name", first)
	writeModule(t, "web-search-proxy", second)
	writeModule(t, "aaa", third)
	external := exampleModule("community-tool")
	external.Repository = "https://example.com/org/community-tool"
	external.Commit = strings.Repeat("a", 40)
	writeFixture(t, "community/community-tool/listing.json", external)
	writeFixture(t, "submissions/not-reviewed/listing.json", map[string]any{})
	got, err := readRegistry("plugins", false)
	if err != nil || !reflect.DeepEqual(got, []listing{first, external, second, third}) {
		t.Fatalf("expected featured first and remaining entries sorted by ID: %+v, %v", got, err)
	}
	if _, err := readRegistry("submissions", true); err == nil {
		t.Fatal("accepted malformed submission")
	}
	if _, err := readRegistry(filepath.Join(t.TempDir(), "submissions"), false); err == nil || !strings.Contains(err.Error(), "cannot be published") {
		t.Fatalf("submission publishing must be refused: %v", err)
	}
	writeFixture(t, "private/mytoken-z/listing.json", first)
	got, err = readRegistry("private", false)
	if err != nil || !reflect.DeepEqual(got, []listing{first}) {
		t.Fatalf("standalone registry: %+v, %v", got, err)
	}
}

func TestRejectInvalidModules(t *testing.T) {
	for _, name := range []string{"missing module", "missing market", "missing manifest", "stale listing", "duplicate ID", "third-party ID", "stale history", "manifest override", "artifacts", "repository", "trailing JSON", "symlink"} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			item := exampleModule("mytoken-example")
			writeModule(t, "example", item)
			const dir = "plugins/example/"
			var err error
			switch name {
			case "missing module":
				err = os.Remove(dir + "go.mod")
			case "missing market":
				err = os.Remove(dir + "market.json")
			case "missing manifest":
				err = os.Remove(dir + "manifest.json")
			case "stale listing":
				writeFixture(t, dir+"listing.json", item)
			case "duplicate ID":
				writeModule(t, "duplicate", item)
			case "third-party ID":
				writeModule(t, "example", exampleModule("other-example"))
			case "stale history":
				item.History[0].Version = "0.1.0"
				writeModule(t, "example", item)
			case "manifest override", "artifacts", "repository":
				field := strings.Fields(name)[0]
				writeFixture(t, dir+"market.json", map[string]any{"category": item.Category, "history": item.History, field: nil})
			case "trailing JSON":
				raw, _ := json.Marshal(item.marketMetadata)
				err = os.WriteFile(dir+"market.json", append(raw, '{', '}'), 0600)
			case "symlink":
				if err := os.Rename(dir+"market.json", "other.json"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("../../other.json", dir+"market.json"); err != nil {
					t.Skip(err)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := readOfficial("plugins"); err == nil {
				t.Fatal("invalid module accepted")
			}
		})
	}
}

func TestCommunityOnlyAcceptsExternalMetadata(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "community/mytoken-tool/listing.json", exampleModule("mytoken-tool"))
	if _, err := readListings("community", true); err == nil {
		t.Fatal("community used a reserved ID")
	}
	item := exampleModule("sample")
	item.Repository = "https://example.org/user/sample"
	item.Commit = strings.Repeat("1", 40)
	writeFixture(t, "submissions/sample/listing.json", item)
	if _, err := readRegistry("submissions", true); err != nil {
		t.Fatal(err)
	}
	item.SourceSHA = strings.Repeat("a", 64)
	writeFixture(t, "submissions/sample/listing.json", item)
	if _, err := readRegistry("submissions", true); err == nil {
		t.Fatal("accepted a release field from a submission")
	}
	item.SourceSHA = ""
	writeFixture(t, "submissions/sample/listing.json", item)
	writeFixture(t, "submissions/sample/extra.json", nil)
	if _, err := readRegistry("submissions", true); err == nil {
		t.Fatal("extra file accepted")
	}
}
