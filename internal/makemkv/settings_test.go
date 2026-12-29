package makemkv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigureSettingsInjectsAndPreserves(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".MakeMKV")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	confPath := filepath.Join(dir, "settings.conf")
	initial := "io_ErrorRetryCount = \"5\"\napp_Key = \"T-old-key\"\n"
	if err := os.WriteFile(confPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	changed, err := ConfigureSettings(SettingsOptions{
		ConfigDir: dir,
		Key:       "T-new-key-12345",
		SDFStop:   "*",
	})
	if err != nil || !changed {
		t.Fatalf("ConfigureSettings = (%v, %v), want (true, nil)", changed, err)
	}

	gotBytes, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, `io_ErrorRetryCount = "5"`) {
		t.Fatalf("lost existing setting:\n%s", got)
	}
	if !strings.Contains(got, `app_Key = "T-new-key-12345"`) || strings.Contains(got, "T-old-key") {
		t.Fatalf("app_Key not updated cleanly:\n%s", got)
	}
	if !strings.Contains(got, `sdf_Stop = "*"`) {
		t.Fatalf("sdf_Stop not added:\n%s", got)
	}
	info, err := os.Stat(confPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on settings.conf, got %o", info.Mode().Perm())
	}
}

func TestConfigureSettingsNoOpWhenEmpty(t *testing.T) {
	t.Setenv("HOME", "")
	if changed, err := ConfigureSettings(SettingsOptions{}); changed || err != nil {
		t.Fatalf("expected no-op without HOME, got (%v, %v)", changed, err)
	}
	dir := filepath.Join(t.TempDir(), ".MakeMKV")
	changed, err := ConfigureSettings(SettingsOptions{ConfigDir: dir})
	if err != nil || changed {
		t.Fatalf("expected no-op, got (%v, %v)", changed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "settings.conf")); !os.IsNotExist(err) {
		t.Fatal("settings.conf should not be created when no options are set")
	}
}

func TestConfigureSettingsConcurrent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".MakeMKV")
	// Writers can create and replace known files without listing the directory.
	if err := os.Mkdir(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	path := filepath.Join(dir, "settings.conf")
	if err := os.WriteFile(path+".tmp", []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	const writers = 48
	done := make(chan error, writers)
	for i := range writers {
		go func() {
			opts := SettingsOptions{ConfigDir: dir, SDFStop: "*"}
			if i == 0 {
				opts = SettingsOptions{ConfigDir: dir, Key: "T-test"}
			}
			<-start
			_, err := ConfigureSettings(opts)
			done <- err
		}()
	}
	close(start)
	for range writers {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	const key, stop = "app_Key = \"T-test\"\n", "sdf_Stop = \"*\"\n"
	if b, err := os.ReadFile(path); err != nil || (string(b) != key+stop && string(b) != stop+key) {
		t.Errorf("missing concurrent update: %q, %v", b, err)
	}
	if b, err := os.ReadFile(path + ".tmp"); err != nil || string(b) != "unrelated" {
		t.Errorf("shared temp file changed: %q, %v", b, err)
	}
}

func TestConfigureSettingsRejectsUnsupportedConfigDir(t *testing.T) {
	badDir := filepath.Join(t.TempDir(), "custom-mkv-dir")
	if _, _, err := resolveSettingsDir(badDir); err == nil || !strings.Contains(err.Error(), "unsupported MAKEMKV_CONFIG_DIR") {
		t.Fatalf("expected unsupported config directory, got %v", err)
	}
	if _, err := ConfigureSettings(SettingsOptions{ConfigDir: badDir, Key: "T-key"}); err == nil || !strings.Contains(err.Error(), "unsupported MAKEMKV_CONFIG_DIR") {
		t.Fatalf("expected unsupported config directory, got %v", err)
	}
	if _, err := ConfigureSettings(SettingsOptions{ConfigDir: badDir}); err == nil || !strings.Contains(err.Error(), "unsupported MAKEMKV_CONFIG_DIR") {
		t.Fatalf("expected unsupported config directory, got %v", err)
	}
}
