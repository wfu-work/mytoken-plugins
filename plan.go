package main

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/mod/semver"
)

const releasePrefix = "/wfu-work/mytoken-plugins/releases/download/"
const releaseTargets = "darwin/arm64,darwin/amd64,windows/amd64,windows/arm64,linux/amd64,linux/arm64"

var releaseName = regexp.MustCompile(`^market-[0-9]+(\.[0-9]+)+$`)

func releaseOf(base string) string {
	tag := strings.TrimSuffix(strings.TrimPrefix(base, releasePrefix), "/")
	if releaseName.MatchString(tag) && base == releasePrefix+tag+"/" {
		return tag
	}
	return ""
}

func origin(a asset, base string) asset {
	if a.Release == "" {
		a.Release = releaseOf(base)
	}
	return a
}

type buildPlan struct {
	previous *index
	buildSHA string
	modules  []string
	reused   int
}

// Recompute the plan in both CI jobs. Never trust a list of reusable
// packages or signatures supplied by the unprivileged build job.
func planRelease(entries []listing, pk ed25519.PublicKey, full bool) (*buildPlan, error) {
	prev, err := signedIndex(".", pk)
	if err != nil {
		return nil, err
	}
	modules, shared, err := currentInputs()
	if err != nil {
		return nil, err
	}
	if prev.BuildSHA == "" && releaseOf(prev.BasePath) != "" {
		if err := legacyInputs(releaseOf(prev.BasePath), prev, shared); err != nil && !full {
			return nil, err
		}
	}
	return selectBuild(entries, prev, modules, shared.hash(), full)
}

func selectBuild(entries []listing, prev *index, modules map[string]module, buildSHA string, full bool) (*buildPlan, error) {
	p := &buildPlan{previous: prev, buildSHA: buildSHA}
	targets := strings.Split(releaseTargets, ",")
	prior := map[string]listing{}
	for _, old := range prev.Plugins {
		prior[old.Manifest["id"].(string)] = old
	}
	for i := range entries {
		e := &entries[i]
		id := e.Manifest["id"].(string)
		version := e.Manifest["version"].(string)
		if !semver.IsValid("v" + version) {
			return nil, fmt.Errorf("%s: invalid semantic version %s", id, version)
		}
		old, found := prior[id]
		delete(prior, id)
		m, local := modules[id]
		if e.Repository == "" && !local {
			return nil, fmt.Errorf("missing official module for %s", id)
		}
		if local {
			e.SourceSHA = m.hash
		}
		reason := "new plugin"
		if found {
			last := old.Manifest["version"].(string)
			cmp := semver.Compare("v"+version, "v"+last)
			if cmp < 0 {
				return nil, fmt.Errorf("%s: version rollback %s -> %s", id, last, version)
			}
			changed := !reflect.DeepEqual(e.Manifest, old.Manifest) || e.Repository != old.Repository || e.Commit != old.Commit ||
				(local && old.SourceSHA != "" && old.SourceSHA != e.SourceSHA)
			if changed && cmp <= 0 {
				return nil, fmt.Errorf("%s: runtime inputs changed, increase version above %s and update market history", id, last)
			}
			switch {
			case full:
				reason = "full rebuild"
			case changed:
				reason = "new version"
			case local && (old.SourceSHA == "" || prev.BuildSHA != buildSHA):
				reason = "shared build inputs changed"
			case releaseOf(prev.BasePath) == "":
				reason = "no pinned origin"
			default:
				byTarget := map[string]asset{}
				for _, a := range old.Artifacts {
					byTarget[a.Target] = origin(a, prev.BasePath)
				}
				var inherited []asset
				for _, target := range targets {
					if a, ok := byTarget[target]; ok {
						inherited = append(inherited, a)
					}
				}
				if len(inherited) == len(targets) {
					e.Artifacts = inherited
					p.reused += len(inherited)
					fmt.Printf("REUSE %s@%s\n", id, version)
					continue
				}
				reason = "incomplete target set"
			}
		}
		if local {
			p.modules = append(p.modules, m.dir)
			fmt.Printf("BUILD %s (%s)\n", id, reason)
		} else {
			fmt.Printf("EXTERNAL %s (provide reviewed archives)\n", id)
		}
	}
	for id := range prior {
		fmt.Printf("REMOVE %s\n", id)
	}
	sort.Strings(p.modules)
	fmt.Printf("Build %d official modules, reuse %d packages, remove %d listings\n", len(p.modules), p.reused, len(prior))
	return p, nil
}

func (p *buildPlan) writeModules(file string) error {
	if file == "" {
		return nil
	}
	var b strings.Builder
	for _, name := range p.modules {
		fmt.Fprintln(&b, name)
	}
	return os.WriteFile(file, []byte(b.String()), 0644)
}

// Match against the last verified snapshot, including the original tag
// across multiple generations of reuse. No package data or URL is trusted
// merely because the file name and version have stayed the same.
func inheritedAssets(previous *index) (map[string]asset, error) {
	out := map[string]asset{}
	if previous == nil {
		return out, nil
	}
	if releaseOf(previous.BasePath) == "" {
		return nil, errors.New("previous release has no pinned base path")
	}
	for _, e := range previous.Plugins {
		for _, a := range e.Artifacts {
			out[a.File] = origin(a, previous.BasePath)
		}
	}
	return out, nil
}
