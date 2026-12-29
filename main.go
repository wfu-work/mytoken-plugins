// Command mytoken-plugins validates plugin submissions and builds a static signed market.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

const maxPackage = 64 << 20

var (
	digestRE    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	signatureRE = regexp.MustCompile(`^[0-9a-f]{128}$`)
	idRE        = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)
	verRE       = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
	targetRE    = regexp.MustCompile(`^(darwin|linux|windows)/(amd64|arm64)$`)
)

type note struct {
	Version string `json:"version"`
	Notes   string `json:"notes"`
}
type marketMetadata struct {
	Category string `json:"category"`
	Featured bool   `json:"featured,omitempty"`
	History  []note `json:"history"`
}
type listing struct {
	SourceSHA string         `json:"source_sha256,omitempty"`
	Manifest  map[string]any `json:"manifest"`
	marketMetadata
	Repository string  `json:"repository,omitempty"`
	Commit     string  `json:"commit,omitempty"`
	Artifacts  []asset `json:"artifacts,omitempty"`
}
type asset struct {
	Release   string `json:"release,omitempty"`
	Target    string `json:"target"`
	File      string `json:"file"`
	SHA       string `json:"sha256"`
	Size      int    `json:"size"`
	Signature string `json:"signature"`
}
type index struct {
	digest   string
	BuildSHA string    `json:"build_sha256,omitempty"`
	Schema   int       `json:"schema"`
	Sequence int64     `json:"sequence"`
	Created  time.Time `json:"created_at"`
	BasePath string    `json:"base_path,omitempty"`
	Plugins  []listing `json:"plugins"`
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: mytoken-plugins keygen|check-key|plan|review|check-sources|check-packages|build|verify|files [flags]")
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	key := f.String("key", "", "private key path, outside the repository")
	config := f.String("config", "", "path to local signing configuration")
	pub := f.String("pub", "market.pub", "pinned Ed25519 public key")
	root := f.String("registry", "plugins", "plugins + community by default, or a standalone listing directory")
	sources := f.String("plugins-dir", "plugins", "module directory for check-sources")
	var officialOnly bool
	if args[0] == "check-packages" {
		f.BoolVar(&officialOnly, "official-only", false, "check only the packages produced by the official Go build")
	}
	previous := f.String("newer-than", "", "verify sequence is newer than an existing signed index directory")
	only := f.Bool("index-only", false, "verify only the signed index")
	dir := f.String("dir", "dist", "directory of .mtpkg archives and index")
	base := f.String("base", "", "optional absolute URL path to versioned assets")
	incremental := f.Bool("incremental", false, "reuse artifacts from the signed market in this checkout")
	force := f.Bool("full", false, "rebuild every plugin")
	modules := f.String("modules", "", "write selected module names for packaging")
	newOnly := f.Bool("new-only", false, "list only files in this release")
	origins := f.Bool("origins", false, "list previous release, digest and file for each reused asset")
	targets := f.String("targets", releaseTargets, "required targets")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	switch args[0] {
	case "keygen":
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		if *key == "" {
			return errors.New("supply -key outside the repository")
		}
		if _, err := os.Stat(*pub); !os.IsNotExist(err) {
			return errors.New("public key already exists")
		}
		if err := writeNew(*key, []byte(hex.EncodeToString(private.Seed())+"\n"), 0600); err != nil {
			return err
		}
		return writeNew(*pub, []byte(hex.EncodeToString(public)+"\n"), 0644)
	case "review":
		entries, err := readRegistry(*root, true)
		if err != nil {
			return err
		}
		fmt.Printf("Validated %d listings\n", len(entries))
		return nil
	case "check-sources":
		_, err := readOfficial(*sources)
		return err
	case "check-key":
		_, _, err := loadSigningKey(*key, *config, *pub)
		if err == nil {
			fmt.Println("Signing key matches the pinned public key.")
		}
		return err
	case "plan", "build", "check-packages":
		entries, err := readRegistry(*root, false)
		if err != nil {
			return err
		}
		if officialOnly {
			entries = slices.DeleteFunc(entries, func(e listing) bool { return e.Repository != "" })
		}
		var plan *buildPlan
		if *incremental || args[0] == "plan" {
			if *targets != releaseTargets || *root != "plugins" || officialOnly {
				return errors.New("incremental releases require the complete public registry and target matrix")
			}
			public, err := readHex(*pub, ed25519.PublicKeySize)
			if err != nil {
				return err
			}
			plan, err = planRelease(entries, public, *force)
			if err != nil {
				return err
			}
			if args[0] == "plan" {
				return plan.writeModules(*modules)
			}
		}
		var secret ed25519.PrivateKey
		var pk ed25519.PublicKey
		if args[0] == "build" {
			secret, pk, err = loadSigningKey(*key, *config, *pub)
			if err != nil {
				return err
			}
		}
		if *base != "" && (!regexp.MustCompile(`^/[A-Za-z0-9._/-]+/$`).MatchString(*base) || strings.Contains(*base, "..") || strings.Contains(*base, "//")) {
			return errors.New("invalid base path")
		}
		now := time.Now().UTC().Truncate(time.Second)
		doc := index{Schema: 1, Sequence: now.Unix(), Created: now, BasePath: *base, Plugins: entries}
		var inherited *index
		if plan != nil {
			doc.BuildSHA = plan.buildSHA
			if plan.reused > 0 {
				inherited = plan.previous
				doc.Schema = 2
				if *base == "" {
					doc.BasePath = fmt.Sprintf("%smarket-%d.0/", releasePrefix, now.Unix())
				}
				if releaseOf(doc.BasePath) == "" {
					return errors.New("incremental market needs an official release path")
				}
			}
		}
		matrix := strings.Split(*targets, ",")
		seen := make(map[string]bool)
		for _, target := range matrix {
			if !targetRE.MatchString(target) || seen[target] {
				return fmt.Errorf("invalid or duplicate target %q", target)
			}
			seen[target] = true
		}
		checked := 0
		for i := range doc.Plugins {
			entry := &doc.Plugins[i]
			if len(entry.Artifacts) > 0 {
				continue
			}
			for _, target := range matrix {
				file := filename(*entry, target)
				data, err := checkedArchive(*dir, file, *entry, target)
				if err != nil {
					return fmt.Errorf("%s: %w", file, err)
				}
				checked++
				if secret != nil {
					entry.Artifacts = append(entry.Artifacts, asset{Target: target, File: file, SHA: fmt.Sprintf("%x", sha256.Sum256(data)), Size: len(data), Signature: hex.EncodeToString(ed25519.Sign(secret, data))})
				}
			}
		}
		if args[0] == "check-packages" {
			fmt.Printf("Checked %d packages without a signing key\n", checked)
			return nil
		}
		data, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		data = append(data, '\n')
		if err = os.WriteFile(filepath.Join(*dir, "index.json"), data, 0644); err != nil {
			return err
		}
		sig := ed25519.Sign(secret, data)
		if err = os.WriteFile(filepath.Join(*dir, "index.json.sig"), []byte(hex.EncodeToString(sig)+"\n"), 0644); err != nil {
			return err
		}
		return verifyWithPrevious(*dir, pk, true, inherited)
	case "files":
		b, err := os.ReadFile(filepath.Join(*dir, "index.json"))
		if err != nil {
			return err
		}
		var doc index
		if err := json.Unmarshal(b, &doc); err != nil {
			return err
		}
		for _, e := range doc.Plugins {
			for _, a := range e.Artifacts {
				if a.File != filename(e, a.Target) || filepath.Base(a.File) != a.File || !targetRE.MatchString(a.Target) {
					return errors.New("invalid filename")
				}
				if *origins {
					if a.Release != "" {
						if !releaseName.MatchString(a.Release) || !digestRE.MatchString(a.SHA) {
							return errors.New("invalid historical package")
						}
						fmt.Println(a.Release, a.SHA, a.File)
					}
				} else if !*newOnly || a.Release == "" {
					fmt.Println(a.File)
				}
			}
		}
		return nil
	case "verify":
		pk, err := readHex(*pub, ed25519.PublicKeySize)
		if err != nil {
			return err
		}
		var parent *index
		if *incremental {
			if *previous == "" {
				return errors.New("incremental verification requires -newer-than")
			}
			parent, err = signedIndex(*previous, pk)
			if err != nil {
				return err
			}
		}
		if err := verifyWithPrevious(*dir, pk, !*only, parent); err != nil {
			return err
		}
		if *previous != "" {
			if parent == nil {
				if err := verify(*previous, pk, false); err != nil {
					return err
				}
			}
			return checkSequence(*dir, *previous)
		}
		return nil
	}
	return fmt.Errorf("unknown command %q", args[0])
}
func writeNew(name string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Close())
}
func readHex(file string, size int) ([]byte, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	v, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(v) != size {
		return nil, fmt.Errorf("invalid hex data in %s", file)
	}
	return v, nil
}
func filename(e listing, t string) string {
	return fmt.Sprintf("%s-%s-%s.mtpkg", e.Manifest["id"], e.Manifest["version"], strings.ReplaceAll(t, "/", "-"))
}
func validate(e listing, id string, submission bool) error {
	mf := e.Manifest
	get := func(k string) string { s, _ := mf[k].(string); return s }
	if !idRE.MatchString(id) || strings.Contains(id, "..") || get("id") != id || !verRE.MatchString(get("version")) || get("name") == "" || get("author") == "" {
		return errors.New("invalid id, version, name or author")
	}
	if v, ok := mf["permissions"]; ok {
		perms, ok := v.([]any)
		if !ok {
			return errors.New("permissions must be an array")
		}
		known := strings.Fields("provider.adapter gateway.hook usage.read wallet.read wallet.adjust kv.storage net.http_outbound notify.send ui.slot ui.patch ui.theme task.cron backup.sync http.route")
		seen := map[string]bool{}
		for _, p := range perms {
			name, ok := p.(string)
			if !ok || !slices.Contains(known, name) || seen[name] {
				return errors.New("invalid or duplicate permission")
			}
			seen[name] = true
		}
	}
	if get("runtime") != "sidecar" && get("runtime") != "wasm" && get("runtime") != "ui_patch" {
		return errors.New("unsupported runtime")
	}
	ep := get("entrypoint")
	if ep != "" || get("runtime") != "ui_patch" {
		if !fs.ValidPath(ep) || ep == "." || strings.ContainsAny(ep, "\\:\n\t") {
			return errors.New("unsafe entrypoint")
		}
	}
	if len(e.Artifacts) != 0 || len(e.History) == 0 || e.History[0].Version != get("version") {
		return errors.New("expected newest release notes first and no artifacts")
	}
	for _, n := range e.History {
		if !verRE.MatchString(n.Version) || strings.TrimSpace(n.Notes) == "" {
			return errors.New("invalid changelog")
		}
	}
	switch e.Category {
	case "provider", "developer", "governance", "commerce":
	default:
		return errors.New("unknown category")
	}
	if submission || e.Repository != "" || !strings.HasPrefix(id, "mytoken-") {
		if !regexp.MustCompile(`^https://[a-zA-Z0-9.-]+/[A-Za-z0-9._/-]+$`).MatchString(e.Repository) || !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(e.Commit) || strings.HasPrefix(id, "mytoken-") || e.Featured {
			return errors.New("community listing needs an HTTPS repository, commit SHA, non-reserved ID and no featured flag")
		}
	}
	return nil
}

func checkedArchive(dir, file string, e listing, target string) ([]byte, error) {
	if file != filename(e, target) || filepath.Base(file) != file {
		return nil, errors.New("unexpected filename")
	}
	p := filepath.Join(dir, file)
	st, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxPackage {
		return nil, errors.New("invalid package")
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(io.LimitReader(gz, maxPackage+1))
	want := map[string]any{}
	for k, v := range e.Manifest {
		want[k] = v
	}
	ep, _ := want["entrypoint"].(string)
	if strings.HasPrefix(target, "windows/") && want["runtime"] == "sidecar" && !strings.HasSuffix(strings.ToLower(ep), ".exe") {
		ep += ".exe"
		want["entrypoint"] = ep
	}
	seen := map[string]bool{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg || seen[h.Name] || (h.Name != "manifest.json" && h.Name != ep) || h.Size <= 0 {
			return nil, fmt.Errorf("unexpected file %s", h.Name)
		}
		seen[h.Name] = true
		if h.Name == ep {
			bin, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			if !matchesTarget(bin, target, want["runtime"]) {
				return nil, fmt.Errorf("entrypoint does not match %s", target)
			}
		}
		if h.Name == "manifest.json" {
			if h.Size > 256<<10 {
				return nil, errors.New("oversized manifest")
			}
			body, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			var got map[string]any
			if json.Unmarshal(body, &got) != nil || !reflect.DeepEqual(got, want) {
				return nil, errors.New("archive differs from reviewed manifest")
			}
		}
	}
	if !seen["manifest.json"] || ep != "" && !seen[ep] {
		return nil, errors.New("missing manifest or entrypoint")
	}
	return data, nil
}

// Inspect the binaries without executing any plugin code.
func matchesTarget(b []byte, target string, runtime any) bool {
	if runtime == "wasm" {
		return bytes.HasPrefix(b, []byte{0, 'a', 's', 'm', 1, 0, 0, 0})
	}
	osName, arch, _ := strings.Cut(target, "/")
	r := bytes.NewReader(b)
	switch osName {
	case "darwin":
		f, err := macho.NewFile(r)
		return err == nil && (arch == "arm64" && f.Cpu == macho.CpuArm64 || arch == "amd64" && f.Cpu == macho.CpuAmd64)
	case "linux":
		f, err := elf.NewFile(r)
		return err == nil && (arch == "arm64" && f.Machine == elf.EM_AARCH64 || arch == "amd64" && f.Machine == elf.EM_X86_64)
	case "windows":
		f, err := pe.NewFile(r)
		return err == nil && (arch == "arm64" && f.Machine == pe.IMAGE_FILE_MACHINE_ARM64 || arch == "amd64" && f.Machine == pe.IMAGE_FILE_MACHINE_AMD64)
	}
	return false
}

func signedIndex(dir string, pk ed25519.PublicKey) (*index, error) {
	b, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		return nil, err
	}
	sig, err := readHex(filepath.Join(dir, "index.json.sig"), ed25519.SignatureSize)
	if err != nil {
		return nil, err
	}
	if !ed25519.Verify(pk, b, sig) {
		return nil, errors.New("untrusted catalog")
	}
	var doc index
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	doc.digest = fmt.Sprintf("%x", sha256.Sum256(b))
	if (doc.Schema != 1 && doc.Schema != 2) || (doc.Schema == 2 && releaseOf(doc.BasePath) == "") || (doc.BuildSHA != "" && !digestRE.MatchString(doc.BuildSHA)) || len(doc.Plugins) == 0 || len(doc.Plugins) > 1000 || len(b) > 4<<20 || doc.Sequence <= 0 || doc.Created.IsZero() || doc.Created.After(time.Now().Add(5*time.Minute)) {
		return nil, errors.New("invalid catalog or creation time")
	}
	seen := map[string]bool{}
	ids := map[string]bool{}
	for _, e := range doc.Plugins {
		artifacts := e.Artifacts
		e.Artifacts = nil
		id, _ := e.Manifest["id"].(string)
		if ids[id] || (e.SourceSHA != "" && !digestRE.MatchString(e.SourceSHA)) {
			return nil, errors.New("invalid or duplicate plugin")
		}
		ids[id] = true
		if err := validate(e, id, false); err != nil {
			return nil, err
		}
		e.Artifacts = artifacts
		if len(e.Artifacts) == 0 {
			return nil, errors.New("empty target matrix")
		}
		for _, a := range e.Artifacts {
			if a.Release != "" && (doc.Schema != 2 || !releaseName.MatchString(a.Release) || a.Release == releaseOf(doc.BasePath)) {
				return nil, errors.New("invalid historical release")
			}
			if seen[a.File] || !targetRE.MatchString(a.Target) || a.File != filename(e, a.Target) {
				return nil, errors.New("duplicate or invalid package")
			}
			seen[a.File] = true
			if a.Size <= 0 || a.Size > maxPackage || !digestRE.MatchString(a.SHA) || !signatureRE.MatchString(a.Signature) {
				return nil, errors.New("invalid signed target metadata")
			}
		}
	}
	return &doc, nil
}

func verify(dir string, pk ed25519.PublicKey, full bool) error {
	return verifyWithPrevious(dir, pk, full, nil)
}

func verifyWithPrevious(dir string, pk ed25519.PublicKey, full bool, previous *index) error {
	doc, err := signedIndex(dir, pk)
	if err != nil {
		return err
	}
	var prior map[string]asset
	if previous != nil && doc.Schema == 2 {
		prior, err = inheritedAssets(previous)
		if err != nil {
			return err
		}
	}
	total, reused := 0, 0
	for _, e := range doc.Plugins {
		for _, a := range e.Artifacts {
			total++
			if a.Release != "" && previous != nil {
				if prior[a.File] != a {
					return fmt.Errorf("historical asset differs from signed predecessor: %s", a.File)
				}
				reused++
				continue
			}
			if !full {
				continue
			}
			data, err := checkedArchive(dir, a.File, e, a.Target)
			if err != nil {
				return err
			}
			sig, err := hex.DecodeString(a.Signature)
			if err != nil || len(data) != a.Size || fmt.Sprintf("%x", sha256.Sum256(data)) != a.SHA || !ed25519.Verify(pk, data, sig) {
				return fmt.Errorf("corrupt archive: %s", a.File)
			}
		}
	}
	fmt.Printf("Verified %d listings and %d target records (%d inherited, read local archives: %t)\n", len(doc.Plugins), total, reused, full)
	return nil
}

// Called after both indexes have passed signature verification.
func checkSequence(dir, previous string) error {
	var seq [2]int64
	for i, root := range []string{dir, previous} {
		b, err := os.ReadFile(filepath.Join(root, "index.json"))
		if err != nil {
			return err
		}
		var doc index
		if err = json.Unmarshal(b, &doc); err != nil {
			return err
		}
		seq[i] = doc.Sequence
	}
	if seq[0] <= seq[1] {
		return errors.New("market sequence must increase, check the signing machine clock")
	}
	return nil
}
