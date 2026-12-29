package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	kvCollectionProfiles = "profiles"
	kvKeyProfileIndex    = "_index"
)

// AgentProfileEntry defines per-agent overrides stored in a named profile.
type AgentProfileEntry struct {
	Model      string `json:"model,omitempty"`
	APIKeyHint string `json:"api_key_hint,omitempty"`
	GatewayURL string `json:"gateway_url,omitempty"`
}

// AgentProfile is a user-created named profile mapping agentID -> per-agent settings.
type AgentProfile struct {
	Name        string                       `json:"name"`
	Description string                       `json:"description,omitempty"`
	GatewayURL  string                       `json:"gateway_url,omitempty"`
	Agents      map[string]AgentProfileEntry `json:"agents"`
	CreatedAt   time.Time                    `json:"created_at"`
	UpdatedAt   time.Time                    `json:"updated_at"`
}

// ProfileStore persists named agent profiles in plugin KV (collection: "profiles")
// with an in-memory cache hydrated on demand. Starts empty with zero pre-baked data.
type ProfileStore struct {
	mu       sync.RWMutex
	hydrated bool
	profiles map[string]AgentProfile
}

// NewProfileStore constructs an empty ProfileStore.
func NewProfileStore() *ProfileStore {
	return &ProfileStore{
		profiles: make(map[string]AgentProfile),
	}
}

func (ps *ProfileStore) ensureHydrated(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	ps.mu.RLock()
	done := ps.hydrated
	ps.mu.RUnlock()
	if done {
		return
	}
	ps.hydrate(ctx, host)
}

func (ps *ProfileStore) hydrate(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	loaded := make(map[string]AgentProfile)
	if idxRaw, _, found, err := host.KVGet(ctx, kvCollectionProfiles, kvKeyProfileIndex); err == nil && found && len(idxRaw) > 0 {
		var names []string
		if err := json.Unmarshal(idxRaw, &names); err == nil {
			for _, name := range names {
				if pRaw, _, pFound, pErr := host.KVGet(ctx, kvCollectionProfiles, name); pErr == nil && pFound && len(pRaw) > 0 {
					var prof AgentProfile
					if uErr := json.Unmarshal(pRaw, &prof); uErr == nil && prof.Name != "" {
						loaded[prof.Name] = prof
					}
				}
			}
		}
	}
	ps.mu.Lock()
	for k, v := range loaded {
		ps.profiles[k] = v
	}
	ps.hydrated = true
	ps.mu.Unlock()
}

// SaveProfile creates or updates a named profile in plugin KV (collection: "profiles").
func (ps *ProfileStore) SaveProfile(ctx context.Context, host *sidecar.HostClient, prof AgentProfile) (AgentProfile, error) {
	ps.ensureHydrated(ctx, host)

	prof.Name = strings.TrimSpace(prof.Name)
	if prof.Name == "" || prof.Name == kvKeyProfileIndex {
		return AgentProfile{}, errors.New("profile name must be non-empty")
	}
	if prof.Agents == nil {
		prof.Agents = make(map[string]AgentProfileEntry)
	}
	now := time.Now().UTC()

	ps.mu.Lock()
	if prev, ok := ps.profiles[prof.Name]; ok && !prev.CreatedAt.IsZero() {
		prof.CreatedAt = prev.CreatedAt
	} else if prof.CreatedAt.IsZero() {
		prof.CreatedAt = now
	}
	prof.UpdatedAt = now
	ps.profiles[prof.Name] = cloneProfile(prof)
	names := ps.sortedNamesLocked()
	ps.mu.Unlock()

	if host != nil {
		raw, err := json.Marshal(prof)
		if err != nil {
			return AgentProfile{}, fmt.Errorf("marshal profile: %w", err)
		}
		if _, err := host.KVPut(ctx, kvCollectionProfiles, prof.Name, raw, nil, 0); err != nil {
			return AgentProfile{}, fmt.Errorf("kv put profile %q: %w", prof.Name, err)
		}
		idxRaw, _ := json.Marshal(names)
		if _, err := host.KVPut(ctx, kvCollectionProfiles, kvKeyProfileIndex, idxRaw, nil, 0); err != nil {
			return AgentProfile{}, fmt.Errorf("kv put profile index: %w", err)
		}
	}
	return prof, nil
}

// LoadProfile retrieves a named profile by name.
func (ps *ProfileStore) LoadProfile(ctx context.Context, host *sidecar.HostClient, name string) (AgentProfile, bool) {
	ps.ensureHydrated(ctx, host)
	name = strings.TrimSpace(name)

	ps.mu.RLock()
	p, ok := ps.profiles[name]
	ps.mu.RUnlock()
	if ok {
		return cloneProfile(p), true
	}
	if host != nil && name != "" {
		if raw, _, found, err := host.KVGet(ctx, kvCollectionProfiles, name); err == nil && found && len(raw) > 0 {
			var prof AgentProfile
			if uErr := json.Unmarshal(raw, &prof); uErr == nil && prof.Name != "" {
				ps.mu.Lock()
				ps.profiles[prof.Name] = cloneProfile(prof)
				ps.mu.Unlock()
				return prof, true
			}
		}
	}
	return AgentProfile{}, false
}

// ListProfiles returns all user-created profiles sorted alphabetically by name.
func (ps *ProfileStore) ListProfiles(ctx context.Context, host *sidecar.HostClient) []AgentProfile {
	ps.ensureHydrated(ctx, host)

	ps.mu.RLock()
	defer ps.mu.RUnlock()
	names := ps.sortedNamesLocked()
	out := make([]AgentProfile, 0, len(names))
	for _, name := range names {
		out = append(out, cloneProfile(ps.profiles[name]))
	}
	return out
}

// DeleteProfile deletes a named profile from memory and plugin KV.
func (ps *ProfileStore) DeleteProfile(ctx context.Context, host *sidecar.HostClient, name string) error {
	ps.ensureHydrated(ctx, host)
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("profile name is required")
	}

	ps.mu.Lock()
	delete(ps.profiles, name)
	names := ps.sortedNamesLocked()
	ps.mu.Unlock()

	if host != nil {
		if err := host.KVDelete(ctx, kvCollectionProfiles, name); err != nil {
			return err
		}
		idxRaw, _ := json.Marshal(names)
		_, err := host.KVPut(ctx, kvCollectionProfiles, kvKeyProfileIndex, idxRaw, nil, 0)
		return err
	}
	return nil
}

// ApplyProfile applies a named profile across all currently wired agents (or agents explicitly
// configured in the profile that exist/are stashed) in one click. Returns the list of updated agent IDs.
func (ps *ProfileStore) ApplyProfile(ctx context.Context, host *sidecar.HostClient, stash *StashStore, name, defaultGateway, defaultAPIKey string) ([]string, error) {
	prof, ok := ps.LoadProfile(ctx, host, name)
	if !ok {
		return nil, fmt.Errorf("profile %q not found", name)
	}
	if stash == nil {
		return nil, errors.New("stash store is not initialized")
	}

	var applied []string
	for _, target := range stash.Targets() {
		status := stash.DetectStatus(ctx, host, target.ID)
		entry, hasEntry := prof.Agents[target.ID]
		// Apply to every already-wired (or drifted) agent; if profile explicitly targets an installed agent, wire it too.
		shouldApply := status == StatusWired || status == StatusDrifted
		if !shouldApply && hasEntry && status == StatusUnwired {
			shouldApply = true
		}
		if !shouldApply {
			continue
		}

		gw := firstNonEmpty(entry.GatewayURL, prof.GatewayURL, defaultGateway, DefaultGatewayURL)
		apiKey := resolveProfileAPIKey(defaultAPIKey, entry.APIKeyHint)
		model := entry.Model
		if _, err := stash.WireAgent(ctx, host, target.ID, WireOptions{
			GatewayURL: gw,
			APIKey:     apiKey,
			Model:      model,
		}); err != nil {
			return applied, fmt.Errorf("apply profile %q to %s: %w", prof.Name, target.ID, err)
		}
		applied = append(applied, target.ID)
	}
	return applied, nil
}

func (ps *ProfileStore) sortedNamesLocked() []string {
	names := make([]string, 0, len(ps.profiles))
	for k := range ps.profiles {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func resolveProfileAPIKey(explicitKey, profileHint string) string {
	explicitKey = strings.TrimSpace(explicitKey)
	profileHint = strings.TrimSpace(profileHint)
	if explicitKey != "" && explicitKey != DefaultKeyHolder {
		return explicitKey
	}
	if profileHint != "" {
		return profileHint
	}
	if explicitKey != "" {
		return explicitKey
	}
	return DefaultKeyHolder
}

func cloneProfile(p AgentProfile) AgentProfile {
	cp := p
	cp.Agents = make(map[string]AgentProfileEntry, len(p.Agents))
	for k, v := range p.Agents {
		cp.Agents[k] = v
	}
	return cp
}
