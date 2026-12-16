package plex

import (
	"os"
	"path/filepath"
	"testing"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestRelativePath(t *testing.T) {
	got, err := RelativePath("MainMovie", "Spider-Man: No Way Home", "", "", "")
	if err != nil {
		t.Fatalf("movie path error: %v", err)
	}
	want := filepath.Join("Spider-Man - No Way Home", "Spider-Man - No Way Home.mkv")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	got, err = RelativePath("Episode", "The Office", "5", "6", "Customer Survey")
	if err != nil {
		t.Fatalf("episode path error: %v", err)
	}
	want = filepath.Join("The Office", "Season 05", "The Office - S05e06 - Customer Survey.mkv")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	got, err = RelativePath("Episode", "The Office", "5", "14-15", "Stress Relief")
	if err != nil {
		t.Fatalf("multi-episode path error: %v", err)
	}
	want = filepath.Join("The Office", "Season 05", "The Office - S05e14-e15 - Stress Relief.mkv")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	if _, err := RelativePath("Episode", "The Office", "5", "15-14", "Bad Range"); err == nil {
		t.Fatal("expected error for invalid episode range")
	}
}

func TestSafeJoinPreventsTraversal(t *testing.T) {
	root := t.TempDir()
	if _, err := SafeJoin(root, "../escape.mkv"); err == nil {
		t.Fatal("expected traversal error")
	}
	dest, err := SafeJoin(root, "Show/Season 01/ep.mkv")
	if err != nil || dest != filepath.Join(root, "Show/Season 01/ep.mkv") {
		t.Fatalf("unexpected SafeJoin result: %q, err=%v", dest, err)
	}
}

func TestPublishDoesNotOverwrite(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mkv")
	dst := filepath.Join(dir, "Show", "Season 01", "ep.mkv")
	if err := os.WriteFile(src, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Publish(src, dst); err != nil {
		t.Fatalf("first Publish failed: %v", err)
	}
	if err := Publish(src, dst); err == nil {
		t.Fatal("expected second Publish to refuse overwriting existing file")
	}
}

func TestVerifyFFProbeJSON(t *testing.T) {
	raw := []byte(`{
		"streams": [{"codec_name": "mpeg2video"}],
		"format": {"duration": "1300.1"},
		"chapters": [
			{"start_time": "0.000"},
			{"start_time": "100.100"},
			{"start_time": "600.600"}
		]
	}`)
	title := model.Title{
		Number:  2,
		Seconds: 1300,
		Parts:   []uint64{9000000, 45000000, 63000000}, // 100s, 500s, 700s
	}
	if err := VerifyFFProbeJSON(raw, title); err != nil {
		t.Fatalf("expected valid ffprobe verification, got %v", err)
	}
	// Wrong chapter marker should fail verification.
	badTitle := title
	badTitle.Parts = []uint64{18000000, 36000000, 63000000}
	if err := VerifyFFProbeJSON(raw, badTitle); err == nil {
		t.Fatal("expected chapter mismatch error")
	}
}
