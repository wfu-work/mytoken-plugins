package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Paths are relative to each module. Moving a module or the whole plugin
// tree doesn't change its identity. The manifest is compared separately.
type inputs map[string][]byte

func runtimeFile(name string) bool {
	base := path.Base(name)
	return name != "market.json" && name != "manifest.json" && name != "listing.json" &&
		!strings.HasSuffix(base, "_test.go") && !strings.HasSuffix(base, ".md") &&
		!strings.HasPrefix(base, ".") && !strings.HasPrefix(name, "sdk/plugin-go/plugintest/")
}

func (in inputs) hash() string {
	var paths []string
	for name := range in {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, name := range paths {
		fmt.Fprintf(h, "%d:%s:%x\n", len(name), name, sha256.Sum256(in[name]))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (in inputs) addDir(root, prefix string) error {
	return fs.WalkDir(os.DirFS(root), ".", func(name string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if de.IsDir() {
			if name != "." && strings.HasPrefix(de.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !runtimeFile(prefix + name) {
			return nil
		}
		if !de.Type().IsRegular() {
			return fmt.Errorf("unexpected build input %s/%s", root, name)
		}
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return err
		}
		in[prefix+name] = raw
		return nil
	})
}

type module struct {
	dir  string
	hash string
}

// The root module's dependencies belong to the release CLI. Only its
// Go/toolchain directives affect the nested modules' compiler selection.
func toolchain(data []byte) []byte {
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "go ") || strings.HasPrefix(line, "toolchain ") {
			lines = append(lines, line)
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

func currentInputs() (map[string]module, inputs, error) {
	shared := inputs{}
	for _, root := range []string{"sdk/plugin-go", "tools/pluginmanifest"} {
		if err := shared.addDir(root, root+"/"); err != nil {
			return nil, nil, err
		}
	}
	for _, name := range []string{"go.mod", "scripts/release/package-plugins.sh"} {
		raw, err := os.ReadFile(name)
		if err != nil {
			return nil, nil, err
		}
		if name == "go.mod" {
			raw = toolchain(raw)
		}
		shared[name] = raw
	}
	modules := map[string]module{}
	dirs, err := os.ReadDir("plugins")
	if err != nil {
		return nil, nil, err
	}
	for _, dir := range dirs {
		if !dir.IsDir() || strings.HasPrefix(dir.Name(), ".") {
			continue
		}
		root := filepath.Join("plugins", dir.Name())
		var m map[string]any
		if err := readJSON(filepath.Join(root, "manifest.json"), &m); err != nil {
			return nil, nil, err
		}
		if !idRE.MatchString(dir.Name()) || strings.Contains(dir.Name(), "..") {
			return nil, nil, fmt.Errorf("invalid module directory %s", dir.Name())
		}
		in := inputs{}
		if err := in.addDir(root, ""); err != nil {
			return nil, nil, err
		}
		id, _ := m["id"].(string)
		modules[id] = module{dir.Name(), in.hash()}
	}
	return modules, shared, nil
}

// Bootstrap the last release before signed input hashes were introduced.
// The published tag must be in our history and carry the exact signed index.
// Read committed bytes without checking out or running old code.
func legacyInputs(tag string, prev *index, shared inputs) error {
	ref := "refs/tags/" + tag
	if err := exec.Command("git", "merge-base", "--is-ancestor", ref, "HEAD").Run(); err != nil {
		return fmt.Errorf("fetch release history and tag %s or use FULL=1", tag)
	}
	raw, err := exec.Command("git", "archive", "--format=tar", ref).Output()
	if err != nil {
		return err
	}
	r := tar.NewReader(bytes.NewReader(raw))
	old := inputs{}
	modules := map[string]inputs{}
	ids := map[string]string{}
	matched := false
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		body, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		name := h.Name
		if name == "index.json" {
			matched = fmt.Sprintf("%x", sha256.Sum256(body)) == prev.digest
			continue
		}
		if name == "go.mod" || name == "scripts/release/package-plugins.sh" {
			if name == "go.mod" {
				body = toolchain(body)
			}
			old[name] = body
			continue
		}
		for _, prefix := range []string{"sdk/plugin-go/", "tools/pluginmanifest/"} {
			if strings.HasPrefix(name, prefix) && runtimeFile(name) {
				old[name] = body
			}
		}
		parts := strings.SplitN(name, "/", 3)
		if len(parts) != 3 || (parts[0] != "official" && parts[0] != "plugins") {
			continue
		}
		dir := parts[0] + "/" + parts[1]
		if parts[2] == "manifest.json" {
			var m struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(body, &m); err != nil {
				return err
			}
			ids[dir] = m.ID
		} else if runtimeFile(parts[2]) {
			if modules[dir] == nil {
				modules[dir] = inputs{}
			}
			modules[dir][parts[2]] = body
		}
	}
	if !matched {
		return fmt.Errorf("tag %s does not match the verified index", tag)
	}
	// The migration changed directory selection. Compare the complete staging,
	// compilation and packaging loop. Later indexes pin the entire script.
	const script = "scripts/release/package-plugins.sh"
	const stage = "    stage_dir="
	_, before, ok := bytes.Cut(old[script], []byte(stage))
	_, after, found := bytes.Cut(shared[script], []byte(stage))
	if ok && found && bytes.Equal(before, after) {
		old[script] = shared[script]
	}
	prev.BuildSHA = old.hash()
	hashes := map[string]string{}
	for dir, id := range ids {
		hashes[id] = modules[dir].hash()
	}
	for i := range prev.Plugins {
		item := &prev.Plugins[i]
		item.SourceSHA = hashes[item.Manifest["id"].(string)]
	}
	return nil
}
