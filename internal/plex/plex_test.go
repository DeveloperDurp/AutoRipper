package plex

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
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

func TestSafeJoinLocalNames(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{filepath.Join(root, "absolute.mkv"), ".", "a/..", "a/../../escape.mkv"} {
		if dest, err := SafeJoin(root, rel); err == nil {
			t.Errorf("accepted %q as %q", rel, dest)
		}
	}
	if dest, err := SafeJoin(root, "..bonus.mkv"); err != nil || dest != filepath.Join(root, "..bonus.mkv") {
		t.Fatalf("dot-prefixed name: %q, %v", dest, err)
	}
}

func writeTestFile(t *testing.T, dir, name, contents string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func crossFSNoLinkHook(calls *int) func(int, string, int, string) error {
	return func(int, string, int, string) error {
		(*calls)++
		if *calls == 1 {
			return syscall.EXDEV
		}
		return syscall.EOPNOTSUPP
	}
}

func TestPublishValidatesBeforeWriting(t *testing.T) {
	src := writeTestFile(t, t.TempDir(), "src.mkv", "new", 0o600)
	for _, rel := range []string{"/Movie/Movie.mkv", "Movie/Movie.mkv/", "Movie/.", "Movie/sub/..", "../escape"} {
		root := filepath.Join(t.TempDir(), "out")
		if err := PublishContext(t.Context(), root, src, rel); err == nil {
			t.Errorf("accepted %q", rel)
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Errorf("%q touched the output directory: %v", rel, err)
		}
	}
	link := func(int, string, int, string) error {
		t.Fatal("attempted to link an existing destination")
		return nil
	}
	if err := publishWithHooks(t.Context(), filepath.Dir(src), src, "absent/../src.mkv", link, renameAtNoReplace); !errors.Is(err, os.ErrExist) {
		t.Fatalf("unclean existing path: %v", err)
	}
}

func requireLinuxPublish(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("atomic publication requires Linux")
	}
}

func TestPublishDoesNotOverwrite(t *testing.T) {
	requireLinuxPublish(t)
	dir := t.TempDir()
	src := writeTestFile(t, dir, "src.mkv", "new", 0o644)
	rel := filepath.Join("Show", "Season 01", "ep.mkv")
	if err := PublishContext(t.Context(), dir, src, rel); err != nil {
		t.Fatalf("first PublishContext failed: %v", err)
	}
	if err := PublishContext(t.Context(), dir, src, rel); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second publish: want existing file, got %v", err)
	}
}

func TestPublishFallbackWhenHardLinkUnsupported(t *testing.T) {
	requireLinuxPublish(t)
	// 1. Hard link unsupported -> atomic RENAME_NOREPLACE publishes.
	for _, simErr := range []error{syscall.EOPNOTSUPP, syscall.EPERM} {
		root := t.TempDir()
		src := writeTestFile(t, root, "src.mkv", "payload", 0o644)
		rel := filepath.Join("Show", "Season 01", "ep.mkv")
		noLink := func(_ int, _ string, _ int, _ string) error { return simErr }
		if err := publishWithHooks(context.Background(), root, src, rel, noLink, renameAtNoReplace); err != nil {
			t.Fatalf("publishWithHooks(%v) failed: %v", simErr, err)
		}
		dst := filepath.Join(root, rel)
		b, err := os.ReadFile(dst)
		if err != nil || string(b) != "payload" {
			t.Fatalf("unexpected destination content: %q err=%v", string(b), err)
		}
	}

	// 2. Concurrent destination creation between initial Lstat and RENAME_NOREPLACE preserves existing file.
	{
		root := t.TempDir()
		src := writeTestFile(t, root, "src.mkv", "new-data", 0o644)
		rel := filepath.Join("Race", "movie.mkv")
		dst := filepath.Join(root, rel)
		racyLink := func(_ int, _ string, _ int, _ string) error {
			// Simulate another writer creating the destination after Lstat passed.
			if err := os.WriteFile(dst, []byte("existing-writer"), 0o644); err != nil {
				t.Fatal(err)
			}
			return syscall.EOPNOTSUPP
		}
		if err := publishWithHooks(context.Background(), root, src, rel, racyLink, renameAtNoReplace); !errors.Is(err, os.ErrExist) {
			t.Fatalf("concurrent creation: want existing file, got %v", err)
		}
		b, err := os.ReadFile(dst)
		if err != nil || string(b) != "existing-writer" {
			t.Fatalf("concurrent file was clobbered: %q err=%v", string(b), err)
		}
	}

	// 3. Simulated EXDEV followed by hard-link-unsupported commits atomically via RENAME_NOREPLACE.
	{
		root := t.TempDir()
		src := writeTestFile(t, root, "src.mkv", "cross-fs", 0o644)
		rel := filepath.Join("Movie", "Movie.mkv")
		calls := 0
		crossFSNoLink := crossFSNoLinkHook(&calls)
		if err := publishWithHooks(context.Background(), root, src, rel, crossFSNoLink, renameAtNoReplace); err != nil {
			t.Fatalf("cross-FS RENAME_NOREPLACE fallback failed: %v", err)
		}
		if calls != 2 {
			t.Fatalf("want source and staging link attempts, got %d", calls)
		}
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil || string(b) != "cross-fs" {
			t.Fatalf("unexpected cross-FS content: %q err=%v", string(b), err)
		}
	}
}

func TestPublishFailsClosedWhenNoAtomicPrimitiveSupported(t *testing.T) {
	noRename := func(_ int, _ string, _ int, _ string) error { return syscall.ENOSYS }

	// Same-FS: neither hard-link nor RENAME_NOREPLACE supported -> fail closed, never create final file.
	{
		root := t.TempDir()
		src := writeTestFile(t, root, "src.mkv", "payload", 0o644)
		rel := filepath.Join("Movie", "Movie.mkv")
		noLink := func(_ int, _ string, _ int, _ string) error { return syscall.EOPNOTSUPP }
		if err := publishWithHooks(context.Background(), root, src, rel, noLink, noRename); !errors.Is(err, syscall.ENOSYS) {
			t.Fatalf("want ENOSYS from rename fallback, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, rel)); !os.IsNotExist(err) {
			t.Fatalf("final file must not exist after fail-closed publish, err=%v", err)
		}
	}

	// Cross-FS (EXDEV): staging copy cleaned up and final file never created.
	{
		root := t.TempDir()
		src := writeTestFile(t, root, "src.mkv", "payload", 0o644)
		rel := filepath.Join("Movie", "Movie.mkv")
		calls := 0
		crossFSNoLink := crossFSNoLinkHook(&calls)
		if err := publishWithHooks(context.Background(), root, src, rel, crossFSNoLink, noRename); !errors.Is(err, syscall.ENOSYS) {
			t.Fatalf("want ENOSYS on cross-FS publish, got %v", err)
		}
		// Non-Linux builds return ENOSYS when opening the staging file.
		wantCalls := 2
		if runtime.GOOS != "linux" {
			wantCalls = 1
		}
		if calls != wantCalls {
			t.Fatalf("want %d link attempts, got %d", wantCalls, calls)
		}
		entries, err := os.ReadDir(filepath.Join(root, "Movie"))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected no final or staging files left behind, found %d entries", len(entries))
		}
	}
}

func TestPublishRejectsSymlinkParentEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "Movie")); err != nil {
		t.Fatal(err)
	}
	src := writeTestFile(t, t.TempDir(), "rip.mkv", "data", 0o644)
	if err := PublishContext(context.Background(), root, src, filepath.Join("Movie", "Movie.mkv")); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("want symlink rejection, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "Movie.mkv")); err == nil {
		t.Fatal("file escaped output root through parent symlink")
	}
}

func TestPublishAnchoredAgainstConcurrentParentSymlinkSwap(t *testing.T) {
	requireLinuxPublish(t)
	for _, mode := range []string{"renameat2", "exdev_staging"} {
		root := t.TempDir()
		outside := t.TempDir()
		src := writeTestFile(t, root, "rip.mkv", "anchored-"+mode, 0o644)
		swapped := false
		swapHook := func(_ int, _ string, _ int, _ string) error {
			if !swapped {
				swapped = true
				// Swap verified parent dir for a symlink pointing outside root mid-publication.
				if err := os.Rename(filepath.Join(root, "Movie"), filepath.Join(root, "Movie.orig")); err != nil {
					t.Errorf("rename Movie failed: %v", err)
				}
				if err := os.Symlink(outside, filepath.Join(root, "Movie")); err != nil {
					t.Errorf("symlink Movie failed: %v", err)
				}
			}
			if mode == "exdev_staging" {
				return syscall.EXDEV
			}
			return syscall.EOPNOTSUPP
		}
		if mode == "exdev_staging" {
			calls := 0
			origSwap := swapHook
			swapHook = func(oldDirFD int, oldPath string, newDirFD int, newName string) error {
				calls++
				if calls == 1 {
					return origSwap(oldDirFD, oldPath, newDirFD, newName)
				}
				return linkAt(oldDirFD, oldPath, newDirFD, newName)
			}
		}
		if err := publishWithHooks(context.Background(), root, src, filepath.Join("Movie", "Movie.mkv"), swapHook, renameAtNoReplace); err != nil {
			t.Fatalf("mode=%s: publishWithHooks failed: %v", mode, err)
		}
		if _, err := os.Stat(filepath.Join(outside, "Movie.mkv")); err == nil {
			t.Fatalf("mode=%s: file escaped into symlink target outside root!", mode)
		}
		b, err := os.ReadFile(filepath.Join(root, "Movie.orig", "Movie.mkv"))
		if err != nil || string(b) != "anchored-"+mode {
			t.Fatalf("mode=%s: expected file anchored in original dirfd (Movie.orig), got %q err=%v", mode, string(b), err)
		}
	}
}

func TestPublishContextCancellation(t *testing.T) {
	// 1. Pre-canceled context aborts immediately.
	root := t.TempDir()
	src := writeTestFile(t, t.TempDir(), "rip.mkv", "data", 0o644)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rel := filepath.Join("Movie", "Movie.mkv")
	if err := PublishContext(ctx, root, src, rel); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
		t.Fatal("canceled PublishContext should not create destination")
	}

	// 2. Cancellation during failed hard-link must NOT invoke rename fallback.
	ctx2, cancel2 := context.WithCancel(context.Background())
	renameCalled := false
	cancelOnLink := func(_ int, _ string, _ int, _ string) error {
		cancel2()
		return syscall.EOPNOTSUPP
	}
	trackRename := func(oldDirFD int, oldPath string, newDirFD int, newName string) error {
		renameCalled = true
		return renameAtNoReplace(oldDirFD, oldPath, newDirFD, newName)
	}
	if err := publishWithHooks(ctx2, root, src, rel, cancelOnLink, trackRename); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if renameCalled {
		t.Fatal("rename fallback was called after context cancellation")
	}
	if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
		t.Fatal("destination should not exist after mid-publish cancellation")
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
	if err := verifyFFProbeJSON(raw, title); err != nil {
		t.Fatalf("expected valid ffprobe verification, got %v", err)
	}
	// Decoding the codec as a string rejects malformed stream metadata.
	badStream := bytes.Replace(raw, []byte(`"mpeg2video"`), []byte("42"), 1)
	if err := verifyFFProbeJSON(badStream, title); err == nil {
		t.Fatal("accepted numeric codec_name")
	}
	// Wrong chapter marker should fail verification.
	badTitle := title
	badTitle.Parts = []uint64{18000000, 36000000, 63000000}
	if err := verifyFFProbeJSON(raw, badTitle); err == nil {
		t.Fatal("expected chapter mismatch error")
	}
}

func TestPublishWarnsOnStagingUnlinkFailure(t *testing.T) {
	requireLinuxPublish(t)
	var output bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&output)
	for _, conflict := range []bool{false, true} {
		root := t.TempDir()
		src := writeTestFile(t, root, "src.mkv", "new", 0o600)
		dst := filepath.Join(root, "dst.mkv")
		var part string
		link := func(from int, name string, to int, dest string) error {
			if from == atFDCWD {
				return syscall.EXDEV
			}
			if conflict {
				if err := os.WriteFile(dst, []byte("existing"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err := linkAt(from, name, to, dest)
			// A directory at the temporary name makes unlinkat fail even as root.
			part = filepath.Join(root, name)
			if err := os.Remove(part); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(part, 0o700); err != nil {
				t.Fatal(err)
			}
			return err
		}
		err := publishWithHooks(t.Context(), root, src, "dst.mkv", link, renameAtNoReplace)
		want, wantErr := "new", error(nil)
		if conflict {
			want, wantErr = "existing", os.ErrExist
		}
		if !errors.Is(err, wantErr) {
			t.Fatalf("publication returned %v, want %v", err, wantErr)
		}
		if got, err := os.ReadFile(dst); err != nil || string(got) != want {
			t.Fatalf("destination = %q, %v, want %q", got, err, want)
		}
		if part == "" || !strings.Contains(output.String(), part) {
			t.Errorf("missing cleanup warning for %q: %s", part, output.String())
		}
	}
}
