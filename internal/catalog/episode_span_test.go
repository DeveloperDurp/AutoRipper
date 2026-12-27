package catalog_test

import (
	"os"
	"path/filepath"
	"testing"

	"gitlab.durp.info/durfy/apps/autoripper/internal/catalog"
	"gitlab.durp.info/durfy/apps/autoripper/internal/plex"
)

func TestEpisodeSpanRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		code       string
		start, end int
	}{
		{" 0001-0021 ", 1, 21},
		{"9999", 9999, 9999},
		{"9979-9999", 9979, 9999},
	} {
		start, end, ok := catalog.ParseEpisodeSpan(tc.code)
		if !ok || start != tc.start || end != tc.end {
			t.Fatalf("ParseEpisodeSpan(%q) = %d, %d, %v", tc.code, start, end, ok)
		}
		rel, err := plex.RelativePath("Episode", "Show", "0", tc.code, "Special")
		if err != nil {
			t.Fatal(err)
		}
		checkExistingSpan(t, rel, start, end)
	}
	for _, code := range []string{"1-22", "1-1", "1 - 2", "+1", "0", "00001", "9999-10000", "3-2", "1-"} {
		_, _, ok := catalog.ParseEpisodeSpan(code)
		_, err := plex.RelativePath("Episode", "Show", "1", code, "Episode")
		if ok || err == nil {
			t.Errorf("invalid code %q: guide accepted = %v, path error = %v", code, ok, err)
		}
	}
}

func TestLegacyWideEpisodeRange(t *testing.T) {
	checkExistingSpan(t, "Show/Season 00/Show - S00e01-e22 - Special.mkv", 1, 22)
}

func checkExistingSpan(t *testing.T, rel string, start, end int) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got := catalog.ScanExistingSeason(root, "Show", 0)
	if len(got) != end-start+1 {
		t.Fatalf("%s: expected %d-%d, got %v", rel, start, end, got)
	}
	for n := start; n <= end; n++ {
		if !got[n] {
			t.Errorf("%s: missing E%d", rel, n)
		}
	}
}
