package catalog

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScanExistingSeasonRejectsLinksInsideLibrary(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Show", "Season 00")
	writeEpisodeFiles(t, dir, "Show - S00E01.mkv")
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

func TestScanExistingEpisodesRejectsSymlinksEscapingOutputDir(t *testing.T) {
	outside := t.TempDir()
	outsideSeason := filepath.Join(outside, "Season 05")
	writeEpisodeFiles(t, outsideSeason, "The Office - S05e23 - Broke.mkv")

	// 1. Media directory is a symlink pointing outside outputDir.
	outDir1 := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(outDir1, "The Office")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if got := ScanExistingEpisodes(outDir1, "The Office", 5); len(got) != 0 {
		t.Fatalf("expected symlinked media directory outside outputDir to be rejected, got %+v", got)
	}

	// 2. Season directory is a symlink pointing outside outputDir.
	outDir2 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outDir2, "The Office"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSeason, filepath.Join(outDir2, "The Office", "Season 05")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if got := ScanExistingEpisodes(outDir2, "The Office", 5); len(got) != 0 {
		t.Fatalf("expected symlinked season directory outside outputDir to be rejected, got %+v", got)
	}
}
