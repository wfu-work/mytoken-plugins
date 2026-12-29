// Command pluginmanifest stages a first-party plugin manifest for packaging.
package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"unicode"
)

type metadata struct {
	ID         string `json:"id"`
	Version    string `json:"version"`
	Runtime    string `json:"runtime"`
	Entrypoint string `json:"entrypoint"`
}

// prepare preserves the original manifest unless the Windows sidecar needs an
// .exe suffix. In that case rewrite only entrypoint, preserving all other fields.
func prepare(original []byte, goos string) (metadata, []byte, error) {
	var m metadata
	if err := json.Unmarshal(original, &m); err != nil {
		return m, nil, err
	}
	validPath := func(s string) bool {
		return s != "." && fs.ValidPath(s) && !strings.ContainsAny(s, "\\:") &&
			strings.IndexFunc(s, unicode.IsControl) == -1
	}
	if !validPath(m.ID) || !validPath(m.Version) || strings.Contains(m.ID+m.Version, "/") || !validPath(m.Entrypoint) {
		return m, nil, fmt.Errorf("invalid id, version or entrypoint")
	}
	if m.Runtime != "sidecar" && m.Runtime != "wasm" {
		return m, nil, fmt.Errorf("unsupported package runtime %q", m.Runtime)
	}
	if goos != "windows" || m.Runtime != "sidecar" || strings.HasSuffix(strings.ToLower(m.Entrypoint), ".exe") {
		return m, original, nil
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(original, &fields); err != nil {
		return m, nil, err
	}
	m.Entrypoint += ".exe"
	fields["entrypoint"], _ = json.Marshal(m.Entrypoint)
	staged, err := json.MarshalIndent(fields, "", "  ")
	return m, append(staged, '\n'), err
}

func run(args []string) error {
	if len(args) != 3 {
		return fmt.Errorf("usage: pluginmanifest <target-os> <source> <destination>")
	}
	original, err := os.ReadFile(args[1])
	if err != nil {
		return err
	}
	m, staged, err := prepare(original, args[0])
	if err != nil {
		return fmt.Errorf("%s: %w", args[1], err)
	}
	if err := os.WriteFile(args[2], staged, 0o644); err != nil {
		return err
	}
	fmt.Printf("%s\t%s\t%s\t%s\n", m.ID, m.Version, m.Runtime, m.Entrypoint)
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
