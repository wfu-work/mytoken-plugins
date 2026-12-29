package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func priorMarket() *index {
	e := exampleModule("mytoken-one")
	e.SourceSHA = strings.Repeat("1", 64)
	for _, target := range strings.Split(releaseTargets, ",") {
		e.Artifacts = append(e.Artifacts, asset{
			File: filename(e, target), Target: target, Size: 1,
			SHA: strings.Repeat("a", 64), Signature: strings.Repeat("b", 128),
		})
	}
	return &index{Schema: 1, Sequence: 1, Created: time.Now(), BasePath: releasePrefix + "market-1.0/",
		BuildSHA: strings.Repeat("2", 64), Plugins: []listing{e}}
}

func TestIncrementalSelection(t *testing.T) {
	for _, tc := range []struct {
		name          string
		reuse, reject bool
	}{
		{"unchanged", true, false}, {"metadata only", true, false},
		{"source without bump", false, true}, {"manifest without bump", false, true},
		{"downgrade", false, true}, {"version bump", false, false},
		{"shared change", false, false}, {"missing platform", false, false},
		{"full", false, false}, {"unversioned origin", false, false}, {"new plugin", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := priorMarket()
			item := exampleModule("mytoken-one")
			h := prev.Plugins[0].SourceSHA
			shared := prev.BuildSHA
			switch tc.name {
			case "metadata only":
				item.Featured = true
				item.History[0].Notes = "Edited"
			case "source without bump":
				h = strings.Repeat("3", 64)
			case "manifest without bump":
				item.Manifest["name"] = "Changed"
			case "downgrade":
				item.Manifest["version"] = "0.9.0"
			case "version bump":
				item.Manifest["version"] = "1.0.1"
				h = strings.Repeat("3", 64)
			case "shared change":
				shared = strings.Repeat("4", 64)
			case "missing platform":
				prev.Plugins[0].Artifacts = prev.Plugins[0].Artifacts[1:]
			case "unversioned origin":
				prev.BasePath = ""
			case "new plugin":
				prev.Plugins = nil
			}
			entries := []listing{item}
			modules := map[string]module{"mytoken-one": {"one", h}}
			p, err := selectBuild(entries, prev, modules, shared, tc.name == "full")
			if tc.reject {
				if err == nil {
					t.Fatal("expected a version error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.reuse {
				if len(p.modules) != 0 || p.reused != 6 || entries[0].Artifacts[0].Release != "market-1.0" {
					t.Fatalf("unexpected reuse plan %+v", p)
				}
			} else if !slices.Equal(p.modules, []string{"one"}) || p.reused != 0 || len(entries[0].Artifacts) != 0 {
				t.Fatalf("unexpected build plan %+v", p)
			}
		})
	}
}

func TestSignedInheritance(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	save := func(doc *index) {
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		sig := hex.EncodeToString(ed25519.Sign(key, raw))
		for file, data := range map[string][]byte{"index.json": raw, "index.json.sig": []byte(sig)} {
			if err := os.WriteFile(filepath.Join(dir, file), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	prev := priorMarket()
	for _, tag := range []string{"market-2.0", "market-3.0"} {
		entries := []listing{exampleModule("mytoken-one")}
		modules := map[string]module{"mytoken-one": {"one", prev.Plugins[0].SourceSHA}}
		p, err := selectBuild(entries, prev, modules, prev.BuildSHA, false)
		if err != nil || p.reused != 6 {
			t.Fatalf("plan: %+v, %v", p, err)
		}
		next := &index{Schema: 2, Sequence: prev.Sequence + 1, Created: time.Now(), BasePath: releasePrefix + tag + "/",
			BuildSHA: prev.BuildSHA, Plugins: entries}
		save(next)
		if err := verifyWithPrevious(dir, pub, true, prev); err != nil {
			t.Fatal(err)
		}
		if err := verify(dir, pub, true); err == nil {
			t.Fatal("accepted missing archives without predecessor")
		}
		if entries[0].Artifacts[0].Release != "market-1.0" {
			t.Fatal("lost the original release")
		}
		bad := &entries[0].Artifacts[0]
		original := *bad
		for _, mutate := range []func(){
			func() { bad.Release = "../market-1.0" },
			func() { bad.Release = "market-4.0" },
			func() { bad.Size++ },
			func() { bad.Signature = strings.Repeat("c", 128) },
			func() { bad.SHA = strings.Repeat("d", 64) },
		} {
			mutate()
			save(next)
			if err := verifyWithPrevious(dir, pub, false, prev); err == nil {
				t.Fatalf("accepted altered origin: %+v", *bad)
			}
			*bad = original
		}
		prev = next
	}
}

func TestBuildInputs(t *testing.T) {
	t.Chdir(t.TempDir())
	writeModule(t, "one", exampleModule("mytoken-one"))
	writeModule(t, "two", exampleModule("mytoken-two"))
	for _, name := range []string{"go.mod", "sdk/plugin-go/go.mod", "tools/pluginmanifest/main.go", "scripts/release/package-plugins.sh"} {
		writeFixture(t, name, "fixture")
	}
	read := func() (string, string, string) {
		m, shared, err := currentInputs()
		if err != nil {
			t.Fatal(err)
		}
		return m["mytoken-one"].hash, m["mytoken-two"].hash, shared.hash()
	}
	one, two, shared := read()
	for _, name := range []string{"plugins/one/plugin_test.go", "plugins/two/market.json", "plugins/one/README.md", "sdk/plugin-go/plugintest/test.go"} {
		writeFixture(t, name, "ignored")
	}
	if a, b, h := read(); a != one || b != two || h != shared {
		t.Fatal("non-runtime inputs forced a rebuild")
	}
	writeFixture(t, "plugins/one/plugin.go", "new code")
	if a, b, h := read(); a == one || b != two || h != shared {
		t.Fatal("module change must invalidate only that module")
	}
	writeFixture(t, "sdk/plugin-go/sidecar/runtime.go", "SDK change")
	if _, _, h := read(); h == shared {
		t.Fatal("SDK change did not invalidate shared inputs")
	}
}
