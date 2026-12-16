package makemkv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigureSettingsInjectsAndPreserves(t *testing.T) {
	dir := t.TempDir()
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
	dir := t.TempDir()
	changed, err := ConfigureSettings(SettingsOptions{ConfigDir: dir})
	if err != nil || changed {
		t.Fatalf("expected no-op, got (%v, %v)", changed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "settings.conf")); !os.IsNotExist(err) {
		t.Fatal("settings.conf should not be created when no options are set")
	}
}
