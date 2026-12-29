package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// ManagedMarker tags config lines written or managed by myToken CLI Companion.
	ManagedMarker = "# mytoken:managed"

	// ClientGeminiCLI identifies Google Gemini CLI.
	ClientGeminiCLI = "gemini_cli"
)

// ConfigFormat identifies the serialization format of an agent's config file.
type ConfigFormat string

const (
	FormatJSON     ConfigFormat = "json"
	FormatTOML     ConfigFormat = "toml"
	FormatEnv      ConfigFormat = "env"
	FormatShellEnv ConfigFormat = "shell_env"
)

// AgentTarget describes a real coding agent's on-disk configuration target.
type AgentTarget struct {
	ID         string
	Label      string
	Binary     string
	Format     ConfigFormat
	DetectDir  string
	ConfigPath string
	DisplayLoc string
}

// DefaultAgentTargets returns the 5 real coding-agent targets rooted under homeDir.
func DefaultAgentTargets(homeDir string) []AgentTarget {
	return []AgentTarget{
		{
			ID:         ClientClaudeCode,
			Label:      "Claude Code",
			Binary:     "claude",
			Format:     FormatJSON,
			DetectDir:  filepath.Join(homeDir, ".claude"),
			ConfigPath: filepath.Join(homeDir, ".claude", "settings.json"),
			DisplayLoc: "~/.claude/settings.json",
		},
		{
			ID:         ClientCodexCLI,
			Label:      "Codex CLI",
			Binary:     "codex",
			Format:     FormatTOML,
			DetectDir:  filepath.Join(homeDir, ".codex"),
			ConfigPath: filepath.Join(homeDir, ".codex", "config.toml"),
			DisplayLoc: "~/.codex/config.toml",
		},
		{
			ID:         ClientGeminiCLI,
			Label:      "Gemini CLI",
			Binary:     "gemini",
			Format:     FormatEnv,
			DetectDir:  filepath.Join(homeDir, ".gemini"),
			ConfigPath: filepath.Join(homeDir, ".gemini", ".env"),
			DisplayLoc: "~/.gemini/.env",
		},
		{
			ID:         ClientOpenCode,
			Label:      "OpenCode",
			Binary:     "opencode",
			Format:     FormatJSON,
			DetectDir:  filepath.Join(homeDir, ".config", "opencode"),
			ConfigPath: filepath.Join(homeDir, ".config", "opencode", "opencode.json"),
			DisplayLoc: "~/.config/opencode/opencode.json",
		},
		{
			ID:         ClientCursor,
			Label:      "Cursor",
			Binary:     "cursor",
			Format:     FormatShellEnv,
			DetectDir:  filepath.Join(homeDir, ".cursor"),
			ConfigPath: filepath.Join(homeDir, ".cursor", "mytoken-env.sh"),
			DisplayLoc: "~/.cursor/mytoken-env.sh",
		},
	}
}

// FindAgentTarget locates a target by ID under homeDir.
func FindAgentTarget(homeDir, agentID string) (AgentTarget, bool) {
	id := resolveClientID(agentID)
	if id == "" {
		id = strings.TrimSpace(agentID)
	}
	for _, t := range DefaultAgentTargets(homeDir) {
		if t.ID == id {
			return t, true
		}
	}
	return AgentTarget{}, false
}

// AtomicWriteFile writes data to path atomically via a temp file in the same directory + rename.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o600
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create parent dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".mytoken-tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp file to %s: %w", path, err)
	}
	cleanup = false
	return nil
}

// ============================================================================
// .env and Shell Export Format-Preserving Editor
// ============================================================================

// SetEnvKey sets or updates key=value in a .env file while preserving comments,
// blank lines, and existing key ordering. Managed lines are tagged with ManagedMarker.
func SetEnvKey(content, key, value string) string {
	return setEnvLine(content, key, value, false)
}

// SetShellExportKey sets or updates `export KEY="VALUE" # mytoken:managed` in a shell script
// while preserving comments, blank lines, and existing key ordering.
func SetShellExportKey(content, key, value string) string {
	return setEnvLine(content, key, value, true)
}

func setEnvLine(content, key, value string, exportPrefix bool) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return content
	}
	eol := detectEOL(content)
	lines, hasTrailingNL := splitPreservingLines(content)

	prefix := ""
	if exportPrefix {
		prefix = "export "
	}
	formattedVal := formatEnvValue(value)
	replacement := fmt.Sprintf("%s%s=%s %s", prefix, key, formattedVal, ManagedMarker)

	replaced := false
	for i, line := range lines {
		if k, _, hasExp, ok := parseEnvLine(line); ok && k == key {
			leading := leadingWhitespace(line)
			linePrefix := prefix
			if hasExp && !exportPrefix {
				linePrefix = "export "
			}
			lines[i] = fmt.Sprintf("%s%s%s=%s %s", leading, linePrefix, key, formattedVal, ManagedMarker)
			replaced = true
			break
		}
	}
	if !replaced {
		if len(lines) == 0 && content == "" {
			lines = []string{replacement}
			hasTrailingNL = true
		} else {
			lines = append(lines, replacement)
			hasTrailingNL = true
		}
	}
	return joinPreservingLines(lines, eol, hasTrailingNL)
}

// GetEnvKey extracts the unquoted value for key from a .env or shell export file.
func GetEnvKey(content, key string) (string, bool) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", false
	}
	lines, _ := splitPreservingLines(content)
	for _, line := range lines {
		if k, v, _, ok := parseEnvLine(line); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// DeleteEnvKey removes the first line assigning key from a .env or shell export file,
// preserving all comments, blank lines, and untouched keys.
func DeleteEnvKey(content, key string) string {
	key = strings.TrimSpace(key)
	if key == "" || content == "" {
		return content
	}
	eol := detectEOL(content)
	lines, hasTrailingNL := splitPreservingLines(content)
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if k, _, _, ok := parseEnvLine(line); ok && k == key {
			continue
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return ""
	}
	return joinPreservingLines(out, eol, hasTrailingNL)
}

func parseEnvLine(line string) (key, val string, hasExport bool, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", "", false, false
	}
	rest := trimmed
	if strings.HasPrefix(rest, "export ") || strings.HasPrefix(rest, "export\t") {
		hasExport = true
		rest = strings.TrimSpace(rest[len("export"):])
	}
	eq := strings.IndexByte(rest, '=')
	if eq <= 0 {
		return "", "", false, false
	}
	rawKey := strings.TrimSpace(rest[:eq])
	if !isValidEnvKey(rawKey) {
		return "", "", false, false
	}
	rawVal := strings.TrimSpace(rest[eq+1:])
	return rawKey, unquoteValue(rawVal), hasExport, true
}

func isValidEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			continue
		}
		return false
	}
	return true
}

func formatEnvValue(val string) string {
	var b strings.Builder
	b.Grow(len(val) + 2)
	b.WriteByte('"')
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(val[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

// ============================================================================
// JSON Path Editor (Atomic Write Compatible)
// ============================================================================

// SetJSONPath sets a dot-separated path (e.g. "env.ANTHROPIC_BASE_URL") in a JSON object,
// preserving untouched sibling keys and indentation.
func SetJSONPath(raw []byte, dotPath string, value any) ([]byte, error) {
	segs, err := splitDotPath(dotPath)
	if err != nil {
		return nil, err
	}
	indent := detectJSONIndent(raw)
	root, err := decodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	curr := root
	for i := 0; i < len(segs)-1; i++ {
		seg := segs[i]
		next, ok := curr[seg].(map[string]any)
		if !ok || next == nil {
			next = make(map[string]any)
			curr[seg] = next
		}
		curr = next
	}
	curr[segs[len(segs)-1]] = value
	return encodeJSONObject(root, indent)
}

// GetJSONPath reads a dot-separated path from a JSON object.
func GetJSONPath(raw []byte, dotPath string) (any, bool) {
	segs, err := splitDotPath(dotPath)
	if err != nil {
		return nil, false
	}
	root, err := decodeJSONObject(raw)
	if err != nil {
		return nil, false
	}
	var curr any = root
	for _, seg := range segs {
		m, ok := curr.(map[string]any)
		if !ok {
			return nil, false
		}
		val, exists := m[seg]
		if !exists {
			return nil, false
		}
		curr = val
	}
	return curr, true
}

// DeleteJSONPath removes a dot-separated leaf path from a JSON object,
// leaving all other keys untouched.
func DeleteJSONPath(raw []byte, dotPath string) ([]byte, error) {
	segs, err := splitDotPath(dotPath)
	if err != nil {
		return nil, err
	}
	indent := detectJSONIndent(raw)
	root, err := decodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	curr := root
	for i := 0; i < len(segs)-1; i++ {
		next, ok := curr[segs[i]].(map[string]any)
		if !ok || next == nil {
			return encodeJSONObject(root, indent)
		}
		curr = next
	}
	delete(curr, segs[len(segs)-1])
	return encodeJSONObject(root, indent)
}

func splitDotPath(dotPath string) ([]string, error) {
	trimmed := strings.TrimSpace(dotPath)
	if trimmed == "" {
		return nil, errors.New("json path must not be empty")
	}
	parts := strings.Split(trimmed, ".")
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			return nil, fmt.Errorf("invalid empty segment in json path %q", dotPath)
		}
	}
	return parts, nil
}

func decodeJSONObject(raw []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return make(map[string]any), nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("parse json object: %w", err)
	}
	if obj == nil {
		obj = make(map[string]any)
	}
	return obj, nil
}

func encodeJSONObject(obj map[string]any, indent string) ([]byte, error) {
	if indent == "" {
		indent = "  "
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(obj); err != nil {
		return nil, fmt.Errorf("encode json object: %w", err)
	}
	return buf.Bytes(), nil
}

func detectJSONIndent(raw []byte) string {
	lines := strings.Split(string(raw), "\n")
	for _, l := range lines {
		if strings.HasPrefix(l, "\t") {
			return "\t"
		}
		spaces := 0
		for spaces < len(l) && l[spaces] == ' ' {
			spaces++
		}
		if spaces > 0 && spaces < len(l) {
			return strings.Repeat(" ", spaces)
		}
	}
	return "  "
}

// ============================================================================
// TOML Format-Preserving Editor
// ============================================================================

// SetTOMLKey sets or updates key = "value" inside section ("" for top-level table),
// preserving all comments, blank lines, and untouched sections. Managed lines carry ManagedMarker.
func SetTOMLKey(content, section, key, value string) string {
	return setTOMLRawLine(content, section, key, formatEnvValue(value))
}

// SetTOMLIntKey sets or updates an unquoted integer TOML key (e.g. request_max_retries = 0)
// inside section while preserving comments and untouched sections.
func SetTOMLIntKey(content, section, key string, value int) string {
	return setTOMLRawLine(content, section, key, fmt.Sprintf("%d", value))
}

func setTOMLRawLine(content, section, key, rawVal string) string {
	section = strings.TrimSpace(section)
	key = strings.TrimSpace(key)
	if key == "" {
		return content
	}
	eol := detectEOL(content)
	lines, hasTrailingNL := splitPreservingLines(content)
	formatted := fmt.Sprintf("%s = %s %s", key, rawVal, ManagedMarker)

	currentSection := ""
	sectionStart := -1
	sectionEnd := -1
	firstTableIdx := -1

	if section == "" {
		sectionStart = 0
	}

	for i, line := range lines {
		if hdr, isTable := parseTOMLTableHeader(line); isTable {
			if firstTableIdx == -1 {
				firstTableIdx = i
			}
			if currentSection == section && sectionEnd == -1 {
				sectionEnd = i
			}
			currentSection = hdr
			if currentSection == section && sectionStart == -1 {
				sectionStart = i + 1
			}
			continue
		}
		if currentSection == section {
			if k, _, ok := parseTOMLKeyLine(line); ok && k == key {
				leading := leadingWhitespace(line)
				lines[i] = leading + formatted
				return joinPreservingLines(lines, eol, hasTrailingNL)
			}
		}
	}
	if currentSection == section && sectionEnd == -1 {
		sectionEnd = len(lines)
	}

	// Key did not exist yet in target section.
	if section == "" {
		insertAt := firstTableIdx
		if insertAt == -1 {
			insertAt = len(lines)
		} else {
			// Insert before trailing blank lines right above the first table header.
			for insertAt > 0 && strings.TrimSpace(lines[insertAt-1]) == "" {
				insertAt--
			}
		}
		lines = insertLineAt(lines, insertAt, formatted)
		return joinPreservingLines(lines, eol, true)
	}

	if sectionStart >= 0 {
		// Section already exists; insert before trailing blank lines at sectionEnd.
		insertAt := sectionEnd
		if insertAt < sectionStart {
			insertAt = len(lines)
		}
		for insertAt > sectionStart && strings.TrimSpace(lines[insertAt-1]) == "" {
			insertAt--
		}
		lines = insertLineAt(lines, insertAt, formatted)
		return joinPreservingLines(lines, eol, true)
	}

	// Section does not exist yet: append header + key at end of document.
	if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
		lines = append(lines, "")
	}
	lines = append(lines, "["+section+"]", formatted)
	return joinPreservingLines(lines, eol, true)
}

// GetTOMLKey reads a key's string value from the specified TOML section ("" for top-level).
func GetTOMLKey(content, section, key string) (string, bool) {
	section = strings.TrimSpace(section)
	key = strings.TrimSpace(key)
	if key == "" {
		return "", false
	}
	lines, _ := splitPreservingLines(content)
	currentSection := ""
	for _, line := range lines {
		if hdr, isTable := parseTOMLTableHeader(line); isTable {
			currentSection = hdr
			continue
		}
		if currentSection == section {
			if k, v, ok := parseTOMLKeyLine(line); ok && k == key {
				return v, true
			}
		}
	}
	return "", false
}

// DeleteTOMLKey removes key from section in TOML content while preserving comments
// and untouched sections.
func DeleteTOMLKey(content, section, key string) string {
	section = strings.TrimSpace(section)
	key = strings.TrimSpace(key)
	if key == "" || content == "" {
		return content
	}
	eol := detectEOL(content)
	lines, hasTrailingNL := splitPreservingLines(content)
	currentSection := ""
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if hdr, isTable := parseTOMLTableHeader(line); isTable {
			currentSection = hdr
			out = append(out, line)
			continue
		}
		if currentSection == section {
			if k, _, ok := parseTOMLKeyLine(line); ok && k == key {
				continue
			}
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return ""
	}
	return joinPreservingLines(out, eol, hasTrailingNL)
}

// DeleteTOMLKeyIfValue removes key from section only when its current value equals matchVal,
// preserving any later user customization (e.g. nonzero request_max_retries).
func DeleteTOMLKeyIfValue(content, section, key, matchVal string) string {
	cur, ok := GetTOMLKey(content, section, key)
	if !ok || strings.TrimSpace(cur) != strings.TrimSpace(matchVal) {
		return content
	}
	return DeleteTOMLKey(content, section, key)
}

func parseTOMLTableHeader(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || trimmed[0] != '[' {
		return "", false
	}
	// Strip inline comment outside brackets.
	if strings.HasPrefix(trimmed, "[[") {
		end := strings.Index(trimmed[2:], "]]")
		if end < 0 {
			return "", false
		}
		return "[[" + strings.TrimSpace(trimmed[2:2+end]) + "]]", true
	}
	end := strings.IndexByte(trimmed[1:], ']')
	if end < 0 {
		return "", false
	}
	return strings.TrimSpace(trimmed[1 : 1+end]), true
}

func parseTOMLKeyLine(line string) (key, val string, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "[") {
		return "", "", false
	}
	eq := strings.IndexByte(trimmed, '=')
	if eq <= 0 {
		return "", "", false
	}
	k := strings.TrimSpace(trimmed[:eq])
	if k == "" {
		return "", "", false
	}
	rawVal := strings.TrimSpace(trimmed[eq+1:])
	return k, unquoteValue(rawVal), true
}

// ============================================================================
// Shared String & Unified Diff Helpers
// ============================================================================

func unquoteValue(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if raw[0] == '"' {
		var b strings.Builder
		escaped := false
		for i := 1; i < len(raw); i++ {
			c := raw[i]
			if escaped {
				switch c {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '\\':
					b.WriteByte('\\')
				case '"':
					b.WriteByte('"')
				default:
					b.WriteByte(c)
				}
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				return b.String()
			}
			b.WriteByte(c)
		}
		return b.String()
	}
	if raw[0] == '\'' {
		if end := strings.IndexByte(raw[1:], '\''); end >= 0 {
			return raw[1 : 1+end]
		}
		return raw[1:]
	}
	// Unquoted value: strip inline # comment if present.
	if idx := strings.IndexByte(raw, '#'); idx >= 0 {
		raw = strings.TrimSpace(raw[:idx])
	}
	return raw
}

func detectEOL(s string) string {
	if strings.Contains(s, "\r\n") {
		return "\r\n"
	}
	return "\n"
}

func splitPreservingLines(content string) ([]string, bool) {
	if content == "" {
		return nil, false
	}
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	hasTrailingNL := strings.HasSuffix(norm, "\n")
	if hasTrailingNL {
		norm = strings.TrimSuffix(norm, "\n")
	}
	if norm == "" && hasTrailingNL {
		return []string{""}, true
	}
	return strings.Split(norm, "\n"), hasTrailingNL
}

func joinPreservingLines(lines []string, eol string, hasTrailingNL bool) string {
	if len(lines) == 0 {
		return ""
	}
	joined := strings.Join(lines, eol)
	if hasTrailingNL {
		joined += eol
	}
	return joined
}

func leadingWhitespace(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return s[:i]
}

func insertLineAt(lines []string, idx int, line string) []string {
	if idx < 0 {
		idx = 0
	}
	if idx > len(lines) {
		idx = len(lines)
	}
	out := make([]string, 0, len(lines)+1)
	out = append(out, lines[:idx]...)
	out = append(out, line)
	out = append(out, lines[idx:]...)
	return out
}

// ComputeUnifiedDiff produces a standard unified diff between before and after for pathLabel.
func ComputeUnifiedDiff(pathLabel, before, after string) string {
	if before == after {
		return ""
	}
	aLines := splitDiffLines(before)
	bLines := splitDiffLines(after)

	// Build LCS table for exact line-by-line minimal diff.
	m, n := len(aLines), len(bLines)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if aLines[i] == bLines[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	type diffOp struct {
		kind byte // ' ', '-', '+'
		line string
	}
	var ops []diffOp
	i, j := 0, 0
	for i < m && j < n {
		if aLines[i] == bLines[j] {
			ops = append(ops, diffOp{' ', aLines[i]})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			ops = append(ops, diffOp{'-', aLines[i]})
			i++
		} else {
			ops = append(ops, diffOp{'+', bLines[j]})
			j++
		}
	}
	for ; i < m; i++ {
		ops = append(ops, diffOp{'-', aLines[i]})
	}
	for ; j < n; j++ {
		ops = append(ops, diffOp{'+', bLines[j]})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n", pathLabel)
	fmt.Fprintf(&b, "+++ b/%s\n", pathLabel)
	fmt.Fprintf(&b, "@@ -1,%d +1,%d @@\n", len(aLines), len(bLines))
	for _, op := range ops {
		b.WriteByte(op.kind)
		b.WriteString(op.line)
		b.WriteByte('\n')
	}
	return b.String()
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	return strings.Split(norm, "\n")
}
