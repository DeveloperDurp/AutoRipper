package makemkv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SettingsOptions controls MakeMKV settings.conf values injected at startup.
type SettingsOptions struct {
	ConfigDir string // Directory containing settings.conf (defaults to $HOME/.MakeMKV; custom paths must end with /.MakeMKV).
	Key       string // Optional MakeMKV license key -> app_Key = "<key>".
	SDFStop   string // Optional LibreDrive stop list/wildcard -> sdf_Stop = "<val>".
}

// resolveSettingsDir validates and resolves the MakeMKV settings directory and the HOME
// directory makemkvcon needs in order to read it. Because makemkvcon always reads
// $HOME/.MakeMKV/settings.conf, any explicit ConfigDir must end with ".MakeMKV".
func resolveSettingsDir(configDir string) (dir, homeDir string, err error) {
	raw := strings.TrimSpace(configDir)
	if raw == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", fmt.Errorf("resolve home dir for MakeMKV settings: %w", err)
		}
		home = filepath.Clean(home)
		return filepath.Join(home, ".MakeMKV"), home, nil
	}
	abs, err := filepath.Abs(filepath.Clean(raw))
	if err != nil {
		return "", "", fmt.Errorf("resolve MakeMKV config dir %q: %w", configDir, err)
	}
	if filepath.Base(abs) != ".MakeMKV" {
		return "", "", fmt.Errorf("unsupported MAKEMKV_CONFIG_DIR %q: makemkvcon only reads $HOME/.MakeMKV/settings.conf, so the path must end with /.MakeMKV", configDir)
	}
	return abs, filepath.Dir(abs), nil
}

// ConfigureSettings validates ConfigDir (if set) and updates <ConfigDir>/settings.conf with
// any non-empty values from opts, preserving existing unrelated settings. Returns true if
// settings.conf was updated.
func ConfigureSettings(opts SettingsOptions) (bool, error) {
	updates := make(map[string]string)
	if k := sanitizeConfValue(opts.Key); k != "" {
		updates["app_Key"] = k
	}
	if s := sanitizeConfValue(opts.SDFStop); s != "" {
		updates["sdf_Stop"] = s
	}
	if len(updates) == 0 && strings.TrimSpace(opts.ConfigDir) == "" {
		return false, nil
	}

	dir, _, err := resolveSettingsDir(opts.ConfigDir)
	if err != nil || len(updates) == 0 {
		return false, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, fmt.Errorf("create MakeMKV config dir: %w", err)
	}

	unlock, err := lockSettingsDir(dir)
	if err != nil {
		return false, fmt.Errorf("lock MakeMKV config dir: %w", err)
	}
	defer unlock()

	path := filepath.Join(dir, "settings.conf")
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read %s: %w", path, err)
	}

	merged := mergeSettingsConf(string(existing), updates)
	tmp, err := os.CreateTemp(dir, ".settings.conf-*")
	if err != nil {
		return false, fmt.Errorf("create temporary settings: %w", err)
	}
	_, writeErr := tmp.WriteString(merged)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		_ = os.Remove(tmp.Name())
		return false, fmt.Errorf("write %s: %w", tmp.Name(), err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return false, fmt.Errorf("rename %s: %w", path, err)
	}
	return true, nil
}

func mergeSettingsConf(existing string, updates map[string]string) string {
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
