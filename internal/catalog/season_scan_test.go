package catalog

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScanExistingSeasonRejectsLinksInsideLibrary(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Show", "Season 00")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Show - S00E01.mkv"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !ScanExistingSeason(root, "Show", 0)[1] {
		t.Fatal("missing special in real season directory")
	}
	if err := os.Symlink("Show", filepath.Join(root, "Alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "Other"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "Show", "Season 00"), filepath.Join(root, "Other", "Season 00")); err != nil {
		t.Fatal(err)
	}
	for _, media := range []string{"Alias", "Other"} {
		if got := ScanExistingSeason(root, media, 0); len(got) != 0 {
			t.Fatalf("followed link for %s: %v", media, got)
		}
	}
}
