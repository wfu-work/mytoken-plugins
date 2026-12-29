package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	kvCollectionStash = "stash"

	// AgentStatus values returned by DetectStatus.
	StatusNotInstalled = "not_installed"
	StatusUnwired      = "unwired"
	StatusWired        = "wired"
	StatusDrifted      = "drifted"

	// DryRun modes.
	DryRunWire    = "wire"
	DryRunRestore = "restore"
)

// WireOptions customizes how an agent configuration is wired to myToken.
type WireOptions struct {
	GatewayURL string
	APIKey     string
	Model      string
}

// StashRecord captures the exact pre-wiring file snapshot plus wired expectations
// so Disconnect restores byte-for-byte original state and DetectStatus detects drift.
type StashRecord struct {
	AgentID       string            `json:"agent_id"`
	ConfigPath    string            `json:"config_path"`
	FileExisted   bool              `json:"file_existed"`
	FilePerm      uint32            `json:"file_perm,omitempty"`
	OriginalBytes []byte            `json:"original_bytes,omitempty"`
	OriginalHash  string            `json:"original_hash,omitempty"`
	WiredHash     string            `json:"wired_hash"`
	ExpectedKeys  map[string]string `json:"expected_keys"`
	GatewayURL    string            `json:"gateway_url"`
	Model         string            `json:"model,omitempty"`
	WiredAt       time.Time         `json:"wired_at"`
}

// DiffPreview holds the result of a dry-run preview without modifying disk.
type DiffPreview struct {
	AgentID     string
	ConfigPath  string
	DisplayLoc  string
	Mode        string
	HasChanges  bool
	UnifiedDiff string
	Before      string
	After       string
}

// StashStore manages format-preserving wiring, stashing, drift detection, dry-run diffs,
// and lossless restoration for real coding agents rooted under homeDir.
type StashStore struct {
	homeDir  string
	lookPath func(string) (string, error)
}

// NewStashStore creates a StashStore rooted at homeDir.
func NewStashStore(homeDir string, lookPath func(string) (string, error)) *StashStore {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	return &StashStore{
		homeDir:  homeDir,
		lookPath: lookPath,
	}
}

// HomeDir returns the configured home directory root.
func (s *StashStore) HomeDir() string {
	return s.homeDir
}

// Targets returns all supported real AgentTarget definitions under this store's homeDir.
func (s *StashStore) Targets() []AgentTarget {
	return DefaultAgentTargets(s.homeDir)
}

func (s *StashStore) localStashPath(agentID string) string {
	return filepath.Join(s.homeDir, ".mytoken", "stash", agentID+".json")
}

// LoadStash retrieves the stash record for agentID from plugin KV first, falling back to local stash file.
func (s *StashStore) LoadStash(ctx context.Context, host *sidecar.HostClient, agentID string) (*StashRecord, bool, error) {
	if host != nil {
		raw, _, found, err := host.KVGet(ctx, kvCollectionStash, agentID)
		if err == nil && found && len(raw) > 0 {
			var rec StashRecord
			if uErr := json.Unmarshal(raw, &rec); uErr == nil {
				return &rec, true, nil
			}
		}
	}
	localRaw, err := os.ReadFile(s.localStashPath(agentID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var rec StashRecord
	if err := json.Unmarshal(localRaw, &rec); err != nil {
		return nil, false, fmt.Errorf("parse local stash for %s: %w", agentID, err)
	}
	return &rec, true, nil
}

// SaveStash persists the stash record to both plugin KV (collection: "stash") and local stash file.
func (s *StashStore) SaveStash(ctx context.Context, host *sidecar.HostClient, rec StashRecord) error {
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal stash record: %w", err)
	}
	if host != nil {
		if _, err := host.KVPut(ctx, kvCollectionStash, rec.AgentID, raw, nil, 0); err != nil {
			return fmt.Errorf("kv put stash %s: %w", rec.AgentID, err)
		}
	}
	if err := AtomicWriteFile(s.localStashPath(rec.AgentID), raw, 0o600); err != nil {
		return fmt.Errorf("write local stash %s: %w", rec.AgentID, err)
	}
	return nil
}

// DeleteStash removes the stash record from plugin KV and local disk.
func (s *StashStore) DeleteStash(ctx context.Context, host *sidecar.HostClient, agentID string) error {
	if host != nil {
		_ = host.KVDelete(ctx, kvCollectionStash, agentID)
	}
	if err := os.Remove(s.localStashPath(agentID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// WireAgent stashes the original config (if not already stashed) and applies format-preserving
// myToken configuration atomically to disk.
func (s *StashStore) WireAgent(ctx context.Context, host *sidecar.HostClient, agentID string, opts WireOptions) (*StashRecord, error) {
	target, ok := FindAgentTarget(s.homeDir, agentID)
	if !ok {
		return nil, fmt.Errorf("unknown agent %q", agentID)
	}
	normOpts := normalizeWireOptions(opts)

	origBytes, existed, perm, err := readConfigFile(target.ConfigPath)
	if err != nil {
		return nil, err
	}

	// Preserve original pre-myToken snapshot if already stashed (idempotent re-wiring / profile switching).
	existingStash, hasStash, err := s.LoadStash(ctx, host, target.ID)
	if err != nil {
		return nil, err
	}

	nextBytes, expectedKeys, err := computeWiredConfig(target, origBytes, normOpts)
	if err != nil {
		return nil, err
	}

	rec := StashRecord{
		AgentID:      target.ID,
		ConfigPath:   target.ConfigPath,
		WiredHash:    sha256HexBytes(nextBytes),
		ExpectedKeys: expectedKeys,
		GatewayURL:   normOpts.GatewayURL,
		Model:        normOpts.Model,
		WiredAt:      time.Now().UTC(),
	}
	if hasStash && existingStash != nil {
		rec.FileExisted = existingStash.FileExisted
		rec.FilePerm = existingStash.FilePerm
		rec.OriginalBytes = append([]byte(nil), existingStash.OriginalBytes...)
		rec.OriginalHash = existingStash.OriginalHash
	} else {
		rec.FileExisted = existed
		rec.FilePerm = uint32(perm)
		if existed {
			rec.OriginalBytes = append([]byte(nil), origBytes...)
			rec.OriginalHash = sha256HexBytes(origBytes)
		}
	}

	// Save stash BEFORE mutating target file so recovery is always safe.
	if err := s.SaveStash(ctx, host, rec); err != nil {
		return nil, err
	}

	writePerm := perm
	if writePerm == 0 {
		writePerm = 0o600
		if target.Format == FormatShellEnv {
			writePerm = 0o700
		}
	}
	if err := AtomicWriteFile(target.ConfigPath, nextBytes, writePerm); err != nil {
		return nil, err
	}
	return &rec, nil
}

// Disconnect restores an agent's config file to its exact pre-myToken stashed state
// (byte-for-byte, or removing the file if it did not exist originally) and clears the stash.
func (s *StashStore) Disconnect(ctx context.Context, host *sidecar.HostClient, agentID string) error {
	target, ok := FindAgentTarget(s.homeDir, agentID)
	if !ok {
		return fmt.Errorf("unknown agent %q", agentID)
	}
	rec, found, err := s.LoadStash(ctx, host, target.ID)
	if err != nil {
		return err
	}
	if found && rec != nil {
		if rec.FileExisted {
			perm := os.FileMode(rec.FilePerm)
			if perm == 0 {
				perm = 0o600
			}
			if err := AtomicWriteFile(target.ConfigPath, rec.OriginalBytes, perm); err != nil {
				return fmt.Errorf("restore %s: %w", target.ConfigPath, err)
			}
		} else {
			if err := os.Remove(target.ConfigPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove created config %s: %w", target.ConfigPath, err)
			}
		}
		return s.DeleteStash(ctx, host, target.ID)
	}

	// Fallback if no stash exists: cleanly remove managed keys without deleting untouched user settings.
	curBytes, existed, perm, err := readConfigFile(target.ConfigPath)
	if err != nil || !existed {
		return err
	}
	cleaned, err := stripManagedKeys(target, curBytes)
	if err != nil {
		return err
	}
	if string(cleaned) != string(curBytes) {
		return AtomicWriteFile(target.ConfigPath, cleaned, perm)
	}
	return nil
}

// DetectStatus reports "not_installed" | "unwired" | "wired" | "drifted" for agentID.
func (s *StashStore) DetectStatus(ctx context.Context, host *sidecar.HostClient, agentID string) string {
	target, ok := FindAgentTarget(s.homeDir, agentID)
	if !ok {
		return StatusNotInstalled
	}
	rec, hasStash, err := s.LoadStash(ctx, host, target.ID)
	if err == nil && hasStash && rec != nil {
		curBytes, existed, _, rErr := readConfigFile(target.ConfigPath)
		if rErr != nil || !existed {
			return StatusDrifted
		}
		if verifyExpectedKeys(target, curBytes, rec.ExpectedKeys) {
			return StatusWired
		}
		return StatusDrifted
	}

	if s.isAgentInstalled(target) {
		return StatusUnwired
	}
	return StatusNotInstalled
}

// DryRunDiff computes a real before/after unified diff preview for mode ("wire" or "restore")
// WITHOUT modifying any file on disk or changing stash state.
func (s *StashStore) DryRunDiff(ctx context.Context, host *sidecar.HostClient, agentID, mode string, opts WireOptions) (*DiffPreview, error) {
	target, ok := FindAgentTarget(s.homeDir, agentID)
	if !ok {
		return nil, fmt.Errorf("unknown agent %q", agentID)
	}
	curBytes, existed, _, err := readConfigFile(target.ConfigPath)
	if err != nil {
		return nil, err
	}
	beforeStr := ""
	if existed {
		beforeStr = string(curBytes)
	}

	normMode := strings.ToLower(strings.TrimSpace(mode))
	if normMode == "" {
		normMode = DryRunWire
	}

	var afterStr string
	switch normMode {
	case DryRunRestore, "disconnect":
		normMode = DryRunRestore
		rec, hasStash, err := s.LoadStash(ctx, host, target.ID)
		if err != nil {
			return nil, err
		}
		if hasStash && rec != nil {
			if rec.FileExisted {
				afterStr = string(rec.OriginalBytes)
			} else {
				afterStr = ""
			}
		} else if existed {
			cleaned, err := stripManagedKeys(target, curBytes)
			if err != nil {
				return nil, err
			}
			afterStr = string(cleaned)
		}
	default:
		normMode = DryRunWire
		nextBytes, _, err := computeWiredConfig(target, curBytes, normalizeWireOptions(opts))
		if err != nil {
			return nil, err
		}
		afterStr = string(nextBytes)
	}

	diff := ComputeUnifiedDiff(target.DisplayLoc, beforeStr, afterStr)
	return &DiffPreview{
		AgentID:     target.ID,
		ConfigPath:  target.ConfigPath,
		DisplayLoc:  target.DisplayLoc,
		Mode:        normMode,
		HasChanges:  beforeStr != afterStr,
		UnifiedDiff: diff,
		Before:      beforeStr,
		After:       afterStr,
	}, nil
}

func (s *StashStore) isAgentInstalled(target AgentTarget) bool {
	if _, err := os.Stat(target.ConfigPath); err == nil {
		return true
	}
	if info, err := os.Stat(target.DetectDir); err == nil && info.IsDir() {
		return true
	}
	if target.Binary != "" && s.lookPath != nil {
		if _, err := s.lookPath(target.Binary); err == nil {
			return true
		}
	}
	return false
}

func normalizeWireOptions(opts WireOptions) WireOptions {
	gw := normalizeGatewayURL(opts.GatewayURL)
	if gw == "" {
		gw = DefaultGatewayURL
	}
	key := strings.TrimSpace(opts.APIKey)
	if key == "" {
		key = DefaultKeyHolder
	}
	return WireOptions{
		GatewayURL: gw,
		APIKey:     key,
		Model:      strings.TrimSpace(opts.Model),
	}
}

func computeWiredConfig(target AgentTarget, current []byte, opts WireOptions) ([]byte, map[string]string, error) {
	expected := make(map[string]string)

	switch target.ID {
	case ClientClaudeCode:
		out, err := SetJSONPath(current, "env.ANTHROPIC_BASE_URL", opts.GatewayURL)
		if err != nil {
			return nil, nil, err
		}
		out, err = SetJSONPath(out, "env.ANTHROPIC_AUTH_TOKEN", opts.APIKey)
		if err != nil {
			return nil, nil, err
		}
		expected["env.ANTHROPIC_BASE_URL"] = opts.GatewayURL
		expected["env.ANTHROPIC_AUTH_TOKEN"] = opts.APIKey
		if opts.Model != "" {
			out, err = SetJSONPath(out, "model", opts.Model)
			if err != nil {
				return nil, nil, err
			}
			expected["model"] = opts.Model
		}
		return out, expected, nil

	case ClientCodexCLI:
		txt := string(current)
		txt = SetTOMLKey(txt, "", "model_provider", "mytoken")
		expected["model_provider"] = "mytoken"
		model := opts.Model
		if model == "" {
			if existingModel, ok := GetTOMLKey(txt, "", "model"); ok && existingModel != "" {
				model = existingModel
			} else {
				model = "gpt-5.4"
			}
		}
		txt = SetTOMLKey(txt, "", "model", model)
		expected["model"] = model

		baseURL := opts.GatewayURL + "/v1"
		txt = SetTOMLKey(txt, "model_providers.mytoken", "name", "myToken Gateway")
		txt = SetTOMLKey(txt, "model_providers.mytoken", "base_url", baseURL)
		txt = SetTOMLKey(txt, "model_providers.mytoken", "env_key", "OPENAI_API_KEY")
		txt = SetTOMLKey(txt, "model_providers.mytoken", "wire_api", "responses")
		// Paired zero-retry policy prevents client × gateway retry amplification
		// because myToken already performs bounded server-side failover and recovery.
		txt = SetTOMLIntKey(txt, "model_providers.mytoken", "request_max_retries", 0)
		txt = SetTOMLIntKey(txt, "model_providers.mytoken", "stream_max_retries", 0)
		expected["model_providers.mytoken::base_url"] = baseURL
		expected["model_providers.mytoken::wire_api"] = "responses"
		expected["model_providers.mytoken::request_max_retries"] = "0"
		expected["model_providers.mytoken::stream_max_retries"] = "0"
		return []byte(txt), expected, nil

	case ClientGeminiCLI:
		txt := string(current)
		txt = SetEnvKey(txt, "GEMINI_API_KEY", opts.APIKey)
		txt = SetEnvKey(txt, "GOOGLE_GEMINI_BASE_URL", opts.GatewayURL)
		expected["GEMINI_API_KEY"] = opts.APIKey
		expected["GOOGLE_GEMINI_BASE_URL"] = opts.GatewayURL
		if opts.Model != "" {
			txt = SetEnvKey(txt, "GEMINI_MODEL", opts.Model)
			expected["GEMINI_MODEL"] = opts.Model
		}
		return []byte(txt), expected, nil

	case ClientOpenCode:
		baseURL := opts.GatewayURL + "/v1"
		out, err := SetJSONPath(current, "provider.mytoken.npm", "@ai-sdk/openai-compatible")
		if err != nil {
			return nil, nil, err
		}
		out, err = SetJSONPath(out, "provider.mytoken.name", "myToken Gateway")
		if err != nil {
			return nil, nil, err
		}
		out, err = SetJSONPath(out, "provider.mytoken.options.baseURL", baseURL)
		if err != nil {
			return nil, nil, err
		}
		out, err = SetJSONPath(out, "provider.mytoken.options.apiKey", opts.APIKey)
		if err != nil {
			return nil, nil, err
		}
		expected["provider.mytoken.options.baseURL"] = baseURL
		expected["provider.mytoken.options.apiKey"] = opts.APIKey
		if opts.Model != "" {
			out, err = SetJSONPath(out, "model", opts.Model)
			if err != nil {
				return nil, nil, err
			}
			expected["model"] = opts.Model
		}
		return out, expected, nil

	case ClientCursor:
		txt := string(current)
		if strings.TrimSpace(txt) == "" {
			txt = "#!/usr/bin/env sh\n# myToken Cursor environment helper — source before launching Cursor\n"
		}
		baseURL := opts.GatewayURL + "/v1"
		txt = SetShellExportKey(txt, "OPENAI_BASE_URL", baseURL)
		txt = SetShellExportKey(txt, "OPENAI_API_KEY", opts.APIKey)
		expected["OPENAI_BASE_URL"] = baseURL
		expected["OPENAI_API_KEY"] = opts.APIKey
		if opts.Model != "" {
			txt = SetShellExportKey(txt, "CURSOR_MODEL", opts.Model)
			expected["CURSOR_MODEL"] = opts.Model
		}
		return []byte(txt), expected, nil

	default:
		return nil, nil, fmt.Errorf("unsupported agent %q", target.ID)
	}
}

func verifyExpectedKeys(target AgentTarget, current []byte, expected map[string]string) bool {
	if len(expected) == 0 {
		return false
	}
	content := string(current)
	for k, want := range expected {
		switch target.Format {
		case FormatJSON:
			got, ok := GetJSONPath(current, k)
			if !ok || fmt.Sprint(got) != want {
				return false
			}
		case FormatTOML:
			sec, key := "", k
			if idx := strings.Index(k, "::"); idx >= 0 {
				sec = k[:idx]
				key = k[idx+2:]
			}
			got, ok := GetTOMLKey(content, sec, key)
			if !ok || got != want {
				return false
			}
		case FormatEnv, FormatShellEnv:
			got, ok := GetEnvKey(content, k)
			if !ok || got != want {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func stripManagedKeys(target AgentTarget, current []byte) ([]byte, error) {
	switch target.ID {
	case ClientClaudeCode:
		out, err := DeleteJSONPath(current, "env.ANTHROPIC_BASE_URL")
		if err != nil {
			return nil, err
		}
		return DeleteJSONPath(out, "env.ANTHROPIC_AUTH_TOKEN")
	case ClientCodexCLI:
		txt := string(current)
		txt = DeleteTOMLKey(txt, "", "model_provider")
		txt = DeleteTOMLKey(txt, "model_providers.mytoken", "name")
		txt = DeleteTOMLKey(txt, "model_providers.mytoken", "base_url")
		txt = DeleteTOMLKey(txt, "model_providers.mytoken", "env_key")
		txt = DeleteTOMLKey(txt, "model_providers.mytoken", "wire_api")
		// Preserve later user nonzero retry overrides; only clean up our managed 0 defaults.
		txt = DeleteTOMLKeyIfValue(txt, "model_providers.mytoken", "request_max_retries", "0")
		txt = DeleteTOMLKeyIfValue(txt, "model_providers.mytoken", "stream_max_retries", "0")
		return []byte(txt), nil
	case ClientGeminiCLI:
		txt := string(current)
		txt = DeleteEnvKey(txt, "GEMINI_API_KEY")
		txt = DeleteEnvKey(txt, "GOOGLE_GEMINI_BASE_URL")
		return []byte(txt), nil
	case ClientOpenCode:
		return DeleteJSONPath(current, "provider.mytoken")
	case ClientCursor:
		txt := string(current)
		txt = DeleteEnvKey(txt, "OPENAI_BASE_URL")
		txt = DeleteEnvKey(txt, "OPENAI_API_KEY")
		txt = DeleteEnvKey(txt, "CURSOR_MODEL")
		return []byte(txt), nil
	default:
		return current, nil
	}
}

func readConfigFile(path string) (data []byte, existed bool, perm os.FileMode, err error) {
	info, statErr := os.Stat(path)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return nil, false, 0, nil
		}
		return nil, false, 0, statErr
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false, 0, err
	}
	return b, true, info.Mode().Perm(), nil
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
