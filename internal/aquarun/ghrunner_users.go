package aquarun

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func cleanOffscreenUsers(items []OffscreenUserConfig) []OffscreenUserConfig {
	var out []OffscreenUserConfig
	index := map[string]int{}
	for _, item := range items {
		user := strings.TrimSpace(item.User)
		if user == "" {
			continue
		}
		key := ExpandHome(item.SSHKey)
		if idx, ok := index[user]; ok {
			if out[idx].SSHKey == "" && key != "" {
				out[idx].SSHKey = key
			}
			continue
		}
		index[user] = len(out)
		out = append(out, OffscreenUserConfig{User: user, SSHKey: key})
	}
	return out
}

// AllOffscreenUsers merges c.User with offscreen_users, preserving order and deduping.
func (c Config) AllOffscreenUsers() []OffscreenUserConfig {
	var out []OffscreenUserConfig
	seen := map[string]bool{}
	add := func(item OffscreenUserConfig) {
		user := strings.TrimSpace(item.User)
		if user == "" || seen[user] {
			return
		}
		seen[user] = true
		out = append(out, OffscreenUserConfig{User: user, SSHKey: ExpandHome(item.SSHKey)})
	}
	if strings.TrimSpace(c.User) != "" {
		add(OffscreenUserConfig{User: c.User, SSHKey: c.SSHKey})
	}
	for _, item := range cleanOffscreenUsers(c.OffscreenUsers) {
		add(item)
	}
	return out
}

// ResolveOffscreenSSHKey picks fallbackKey, matching offscreen_users SSHKey,
// primary user key, ~/.ssh/id_<user>_local (if present), then c.SSHKey.
func (c Config) ResolveOffscreenSSHKey(user, fallbackKey string) string {
	if key := strings.TrimSpace(fallbackKey); key != "" {
		return ExpandHome(key)
	}
	user = strings.TrimSpace(user)
	for _, item := range c.OffscreenUsers {
		if strings.TrimSpace(item.User) == user && strings.TrimSpace(item.SSHKey) != "" {
			return ExpandHome(item.SSHKey)
		}
	}
	if user != "" && user == strings.TrimSpace(c.User) && strings.TrimSpace(c.SSHKey) != "" {
		return ExpandHome(c.SSHKey)
	}
	if user != "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			candidate := filepath.Join(home, ".ssh", fmt.Sprintf("id_%s_local", user))
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return ExpandHome(c.SSHKey)
}

// AddOffscreenUser adds an offscreen user entry, or updates its SSH key.
func AddOffscreenUser(cfg Config, user, sshKey string) (Config, bool) {
	user = strings.TrimSpace(user)
	if user == "" {
		return cfg, false
	}
	key := ExpandHome(sshKey)
	if user == strings.TrimSpace(cfg.User) {
		if key != "" && ExpandHome(cfg.SSHKey) != key {
			cfg.SSHKey = key
			return cfg, true
		}
		return cfg, false
	}
	cfg.OffscreenUsers = cleanOffscreenUsers(cfg.OffscreenUsers)
	for i := range cfg.OffscreenUsers {
		if cfg.OffscreenUsers[i].User != user {
			continue
		}
		if key != "" && cfg.OffscreenUsers[i].SSHKey != key {
			cfg.OffscreenUsers[i].SSHKey = key
			return cfg, true
		}
		return cfg, false
	}
	cfg.OffscreenUsers = append(cfg.OffscreenUsers, OffscreenUserConfig{User: user, SSHKey: key})
	return cfg, true
}

// RemoveOffscreenUser removes an entry from offscreen_users.
func RemoveOffscreenUser(cfg Config, user string) (Config, bool) {
	user = strings.TrimSpace(user)
	if user == "" {
		return cfg, false
	}
	cleaned := cleanOffscreenUsers(cfg.OffscreenUsers)
	out := make([]OffscreenUserConfig, 0, len(cleaned))
	removed := false
	for _, item := range cleaned {
		if item.User == user {
			removed = true
			continue
		}
		out = append(out, item)
	}
	if !removed {
		return cfg, false
	}
	cfg.OffscreenUsers = out
	return cfg, true
}

// hostForTarget resolves a RunnerHost for a mode/user pair.
func (m *RunnerManager) hostForTarget(mode, user string) (RunnerHost, error) {
	user = strings.TrimSpace(user)
	if m.HostFactoryForUser != nil {
		return m.HostFactoryForUser(mode, user)
	}
	if m.HostFactory != nil {
		return m.HostFactory(mode)
	}
	switch mode {
	case RunnerModeHost:
		return NewLocalRunnerHost(), nil
	case RunnerModeOffscreen:
		if user == "" {
			user = m.offscreenUser()
		}
		key := m.Config.ResolveOffscreenSSHKey(user, m.SSHKey)
		return NewSSHRunnerHost(user, key)
	default:
		return nil, fmt.Errorf("unknown runner mode %q", mode)
	}
}

// rememberOffscreenUser appends a newly used offscreen user to config.json.
func (m *RunnerManager) rememberOffscreenUser(rec *RunnerReceipt, mode, user string) {
	if mode != RunnerModeOffscreen || m.HostFactory != nil || m.HostFactoryForUser != nil {
		return
	}
	user = strings.TrimSpace(user)
	if user == "" || strings.TrimSpace(m.ConfigPath) == "" {
		return
	}
	info, err := os.Stat(m.ConfigPath)
	if err != nil || info.IsDir() {
		return
	}
	cfg := LoadConfig(m.ConfigPath)
	if user == strings.TrimSpace(cfg.User) {
		return
	}
	key := m.Config.ResolveOffscreenSSHKey(user, m.SSHKey)
	updated, changed := AddOffscreenUser(cfg, user, key)
	if !changed {
		return
	}
	if saveErr := SaveConfig(m.ConfigPath, updated); saveErr != nil && rec != nil {
		rec.Warnings = append(rec.Warnings, fmt.Sprintf("remember offscreen user %q: %s", user, firstLine(saveErr.Error())))
	}
}

// runnerIDsAcrossUsers returns every managed runner id visible across the host
// and all configured offscreen users, so auto-allocated ids never collide.
func (m *RunnerManager) runnerIDsAcrossUsers(views []RunnerView) map[string]bool {
	used := map[string]bool{}
	for _, v := range views {
		if v.ID != "" {
			used[v.ID] = true
		}
	}
	if strings.TrimSpace(m.FlagUser) == "" {
		return used
	}
	if m.HostFactory != nil && m.HostFactoryForUser == nil {
		return used
	}
	targets := []struct{ mode, user string }{{RunnerModeHost, ""}}
	for _, u := range m.Config.AllOffscreenUsers() {
		targets = append(targets, struct{ mode, user string }{RunnerModeOffscreen, u.User})
	}
	for _, t := range targets {
		host, err := m.hostForTarget(t.mode, t.user)
		if err != nil {
			continue
		}
		home, err := host.HomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			continue
		}
		paths, err := host.Glob(filepath.Join(RunnerDescriptorsDir(home), "*.json"))
		if err != nil {
			continue
		}
		for _, p := range paths {
			id := strings.TrimSuffix(filepath.Base(p), ".json")
			if ValidateRunnerID(id) == nil {
				used[id] = true
			}
		}
	}
	return used
}
