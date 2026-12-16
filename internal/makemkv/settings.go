package makemkv

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SettingsOptions controls MakeMKV settings.conf values injected at startup.
type SettingsOptions struct {
	ConfigDir string // Directory containing settings.conf (defaults to $HOME/.MakeMKV).
	Key       string // Optional MakeMKV license key -> app_Key = "<key>".
	SDFStop   string // Optional LibreDrive stop list/wildcard -> sdf_Stop = "<val>".
}

// ConfigureSettings updates <ConfigDir>/settings.conf with any non-empty values from opts,
// preserving existing unrelated settings. Returns true if settings.conf was updated.
func ConfigureSettings(opts SettingsOptions) (bool, error) {
	updates := make(map[string]string)
	if k := sanitizeConfValue(opts.Key); k != "" {
		updates["app_Key"] = k
	}
	if s := sanitizeConfValue(opts.SDFStop); s != "" {
		updates["sdf_Stop"] = s
	}
	if len(updates) == 0 {
		return false, nil
	}

	dir := strings.TrimSpace(opts.ConfigDir)
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return false, fmt.Errorf("resolve home dir for MakeMKV settings: %w", err)
		}
		dir = filepath.Join(home, ".MakeMKV")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, fmt.Errorf("create MakeMKV config dir: %w", err)
	}

	path := filepath.Join(dir, "settings.conf")
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read %s: %w", path, err)
	}

	merged := MergeSettingsConf(string(existing), updates)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(merged), 0o600); err != nil {
		return false, fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, fmt.Errorf("rename %s: %w", path, err)
	}
	return true, nil
}

// MergeSettingsConf updates or appends key = "value" lines in MakeMKV settings.conf content.
func MergeSettingsConf(existing string, updates map[string]string) string {
	seen := make(map[string]bool, len(updates))
	var out []string

	if existing != "" {
		lines := strings.Split(strings.TrimRight(existing, "\n"), "\n")
		for _, raw := range lines {
			line := strings.TrimRight(raw, "\r")
			k, _, ok := strings.Cut(line, "=")
			if ok {
				key := strings.TrimSpace(k)
				if val, exists := updates[key]; exists {
					out = append(out, fmt.Sprintf(`%s = "%s"`, key, val))
					seen[key] = true
					continue
				}
			}
			out = append(out, line)
		}
	}

	// Append newly added keys in deterministic order.
	for _, key := range []string{"app_Key", "sdf_Stop"} {
		if val, ok := updates[key]; ok && !seen[key] {
			out = append(out, fmt.Sprintf(`%s = "%s"`, key, val))
			seen[key] = true
		}
	}
	for key, val := range updates {
		if !seen[key] {
			out = append(out, fmt.Sprintf(`%s = "%s"`, key, val))
		}
	}
	return strings.Join(out, "\n") + "\n"
}

func sanitizeConfValue(v string) string {
	v = strings.TrimSpace(v)
	v = strings.ReplaceAll(v, "\r", "")
	v = strings.ReplaceAll(v, "\n", "")
	v = strings.ReplaceAll(v, `"`, "")
	return v
}
