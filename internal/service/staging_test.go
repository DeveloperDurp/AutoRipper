package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func requireStagingSetup(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustMkdir(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}
}

func assertNoStagingDirs(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), stagingDirPrefix) {
			t.Fatalf("leftover staging dir %q in %s", e.Name(), dir)
		}
	}
}

type scriptedStagingMKV struct {
	fn func(ctx context.Context, staging string) (string, error)
}

func (m scriptedStagingMKV) Info(context.Context, string) (makemkv.InfoResult, error) {
	return makemkv.InfoResult{Label: "MOVIE", Medium: "Blu-ray disc", Titles: []model.Title{{Number: 0, Seconds: 3600}}}, nil
}

func (m scriptedStagingMKV) ExtractMKV(ctx context.Context, _ string, _ int, staging string, _ makemkv.ProgressFunc) (string, error) {
	return m.fn(ctx, staging)
}

func TestCleanupStaleStagingSafetySymlinksAndOverlap(t *testing.T) {
	outDir, stagingDir, outsideDir := t.TempDir(), t.TempDir(), t.TempDir()
	outsideSentinel := filepath.Join(outsideDir, "keep.mkv")
	requireStagingSetup(t, os.WriteFile(outsideSentinel, []byte("precious"), 0o644))

	orphanEmpty, orphanMKV := filepath.Join(stagingDir, ".disc-rip-10001"), filepath.Join(stagingDir, ".disc-rip-10002")
	orphanOut, orphanRO := filepath.Join(outDir, ".disc-rip-10003"), filepath.Join(stagingDir, ".disc-rip-10004")
	roSub := filepath.Join(orphanRO, "sub")
	mustMkdir(t, orphanEmpty, orphanMKV, orphanOut, roSub)
	requireStagingSetup(t, os.WriteFile(filepath.Join(orphanMKV, "title_t00.mkv"), []byte("partial"), 0o644))
	requireStagingSetup(t, os.Symlink(outsideDir, filepath.Join(orphanMKV, "child-link")))
	requireStagingSetup(t, os.WriteFile(filepath.Join(roSub, "locked.mkv"), []byte("partial"), 0o400))
	if runtime.GOOS == "linux" {
		requireStagingSetup(t, os.Chmod(roSub, 0o500))
		requireStagingSetup(t, os.Chmod(orphanRO, 0o500))
		t.Cleanup(func() { _ = os.Chmod(orphanRO, 0o700); _ = os.Chmod(roSub, 0o700) })
	}

	movieDir, nonNumDir := filepath.Join(outDir, "The Matrix"), filepath.Join(stagingDir, ".disc-rip-abc")
	regFile, symDir := filepath.Join(stagingDir, ".disc-rip-20001"), filepath.Join(stagingDir, ".disc-rip-20002")
	activeDir, procBusyDir, lockedDir := filepath.Join(stagingDir, ".disc-rip-20003"), filepath.Join(stagingDir, ".disc-rip-20004"), filepath.Join(stagingDir, ".disc-rip-20005")
	mustMkdir(t, movieDir, nonNumDir, activeDir, procBusyDir, lockedDir)
	requireStagingSetup(t, os.WriteFile(regFile, []byte("keep"), 0o644))
	requireStagingSetup(t, os.Symlink(outsideDir, symDir))

	unlockLocked, _, busy, err := lockStagingDir(lockedDir, true)
	if busy || err != nil {
		t.Fatalf("lockStagingDir: busy=%v err=%v", busy, err)
	}
	defer unlockLocked()

	svc := New(Config{OutputDir: outDir, StagingDir: stagingDir}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()
	svc.setActiveStaging(activeDir, true)
	svc.isStagingInUseFn = func(p string) bool { return canonicalStagingPath(p) == canonicalStagingPath(procBusyDir) }

	want := 4
	if runtime.GOOS != "linux" {
		want = 5
	}
	if removed, errs := svc.CleanupStaleStaging(); len(errs) != 0 || removed != want {
		t.Fatalf("CleanupStaleStaging = (%d, %v), want (%d, nil)", removed, errs, want)
	}
	for _, gone := range []string{orphanEmpty, orphanMKV, orphanOut, orphanRO} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed", gone)
		}
	}
	for _, keep := range []string{movieDir, nonNumDir, regFile, symDir, outsideSentinel, activeDir, procBusyDir} {
		if _, err := os.Lstat(keep); err != nil {
			t.Fatalf("expected %s preserved", keep)
		}
	}
	if runtime.GOOS == "linux" {
		unlockLocked()
		if n, errs := svc.CleanupStaleStaging(); len(errs) != 0 || n != 1 {
			t.Fatalf("after unlock: (%d, %v), want (1, nil)", n, errs)
		}
	}

	// Non-staging dir, top-level symlink, and swapped leaf symlink must be refused without touching target.
	if removeStagingDirOnce(movieDir, stagingIdentity{}) == nil || removeStagingDirOnce(symDir, stagingIdentity{}) == nil {
		t.Fatal("expected non-staging dir and top-level symlink refused")
	}
	requireStagingSetup(t, os.Remove(activeDir))
	requireStagingSetup(t, os.Symlink(outsideDir, activeDir))
	svc.cleanupStaging(activeDir, nil, stagingIdentity{})
	if _, err := os.Stat(outsideSentinel); err != nil || svc.isActiveStaging(activeDir) {
		t.Fatalf("swapped leaf symlink failed: sentinelErr=%v active=%v", err, svc.isActiveStaging(activeDir))
	}

	// Configured library nested inside .disc-rip-123 under StagingDir + alias root identity overlap.
	ripsDir, realRoot, aliasRoot := filepath.Join(t.TempDir(), "rips"), filepath.Join(t.TempDir(), "real"), filepath.Join(t.TempDir(), "alias")
	libDir, aliasTarget := filepath.Join(ripsDir, ".disc-rip-123", "library"), filepath.Join(realRoot, ".disc-rip-789")
	mustMkdir(t, libDir, filepath.Join(ripsDir, ".disc-rip-999"), aliasTarget)
	libSentinel, aliasSentinel := filepath.Join(libDir, "Movie.mkv"), filepath.Join(aliasTarget, "Movie.mkv")
	requireStagingSetup(t, os.WriteFile(libSentinel, []byte("published"), 0o644))
	requireStagingSetup(t, os.WriteFile(aliasSentinel, []byte("keep"), 0o644))
	requireStagingSetup(t, os.Symlink(aliasTarget, aliasRoot))
	svcLib := New(Config{StagingDir: ripsDir, OutputDir: libDir}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	svcAlias := New(Config{StagingDir: realRoot, OutputDir: aliasRoot}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svcLib.Shutdown()
	defer svcAlias.Shutdown()
	if n, errs := svcLib.CleanupStaleStaging(); len(errs) != 0 || n != 1 {
		t.Fatalf("overlap sweep = (%d, %v), want (1, nil)", n, errs)
	}
	if n, errs := svcAlias.CleanupStaleStaging(); len(errs) != 0 || n != 0 {
		t.Fatalf("alias overlap sweep = (%d, %v), want (0, nil)", n, errs)
	}
	if _, err := os.Stat(libSentinel); err != nil {
		t.Fatalf("library sentinel removed: %v", err)
	}
	if _, err := os.Stat(aliasSentinel); err != nil {
		t.Fatalf("alias sentinel removed: %v", err)
	}
}

func TestConfiguredRootInodeAlias(t *testing.T) {
	// Model a bind mount with different lexical paths but identical directory metadata.
	parent, candidate := t.TempDir(), t.TempDir()
	svc := &Service{cfg: Config{OutputDir: filepath.Join(parent, "library")}}
	other, err := os.Stat(candidate)
	requireStagingSetup(t, err)
	alias, err := os.Stat(parent)
	requireStagingSetup(t, err)
	if svc.overlapsConfiguredRoot(candidate, other) || !svc.overlapsConfiguredRoot(candidate, alias) {
		t.Fatal("expected only the configured ancestor inode to match")
	}
	// The symlink points below the bind mount, hiding its inode from the lexical walk.
	library := filepath.Join(parent, "library")
	mustMkdir(t, library)
	svc.cfg.OutputDir = filepath.Join(t.TempDir(), "link")
	requireStagingSetup(t, os.Symlink(library, svc.cfg.OutputDir))
	if svc.overlapsConfiguredRoot(candidate, other) || !svc.overlapsConfiguredRoot(candidate, alias) {
		t.Fatal("missed the ancestor of a symlink target")
	}
}

func TestCleanupReleasesOriginalStagingKey(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "staging")
	mustMkdir(t, parent)
	svc := &Service{removeStagingFn: func(string) error { return nil }}
	path := svc.setActiveStaging(filepath.Join(parent, ".disc-rip-123"), true)
	requireStagingSetup(t, os.Rename(parent, parent+"-old"))
	requireStagingSetup(t, os.Symlink(t.TempDir(), parent))
	svc.cleanupStaging(path, nil, stagingIdentity{})
	if len(svc.activeStaging) != 0 {
		t.Fatalf("retained active staging key: %v", svc.activeStaging)
	}
}

func awaitStaging[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for staging worker")
		var zero T
		return zero
	}
}

func startStagingRip(t *testing.T, svc *Service) {
	t.Helper()
	requireStagingSetup(t, svc.Scan(t.Context(), ""))
	requireStagingSetup(t, svc.Extract(t.Context(), model.ExtractRequest{ScanID: svc.State().Scan.ScanID, Items: []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}}}))
}

func waitStagingWorkers(t *testing.T, svc *Service) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	requireStagingSetup(t, svc.WaitWorkers(ctx))
}

func checkSharedStaging(t *testing.T, wantRemoved int) {
	t.Helper()
	shared := t.TempDir()
	if wantRemoved != 0 {
		mustMkdir(t, filepath.Join(shared, ".disc-rip-11111"))
	}
	started, release := make(chan string, 1), make(chan struct{})
	mk := scriptedStagingMKV{fn: func(ctx context.Context, staging string) (string, error) {
		if err := os.WriteFile(filepath.Join(staging, "title_t00.mkv"), []byte("active"), 0o644); err != nil {
			return "", err
		}
		started <- staging
		select {
		case <-release:
			return `MSG:5005,128,1,"1 titles saved","%1 titles saved","1"`, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}
	dm := &fakeDriveManager{props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-shared", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true}}
	svcA := New(Config{OutputDir: shared, StagingDir: shared}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svcA.Shutdown()
	startStagingRip(t, svcA)
	activeDir := awaitStaging(t, started)
	svcB := New(Config{OutputDir: shared, StagingDir: shared}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svcB.Shutdown()
	svcB.isStagingInUseFn = func(string) bool { return false }
	if n, errs := svcB.CleanupStaleStaging(); len(errs) != 0 || n != wantRemoved {
		t.Fatalf("svcB sweep = (%d, %v), want (%d, nil)", n, errs, wantRemoved)
	}
	if _, err := os.Stat(filepath.Join(activeDir, "title_t00.mkv")); err != nil {
		t.Fatalf("svcA active staging deleted: %v", err)
	}
	close(release)
	waitStagingWorkers(t, svcA)
	if svcA.State().Phase != "done" {
		t.Fatalf("svcA failed: %s", svcA.State().Message)
	}
	assertNoStagingDirs(t, shared)
}

func TestTwoServicesSharingRootAndExtractLifecycle(t *testing.T) {
	if runtime.GOOS == "linux" {
		checkSharedStaging(t, 1)
	}

	for _, mode := range []string{"success", "failure", "cancel", "shutdown", "watcher-retry"} {
		t.Run(mode, func(t *testing.T) {
			outDir, started := t.TempDir(), make(chan struct{})
			var allow atomic.Bool
			var mk makemkv.Runner
			switch mode {
			case "success", "watcher-retry":
				mk = &fakeMKV{info: makemkv.InfoResult{Label: "MOVIE", Medium: "Blu-ray disc", Titles: []model.Title{{Number: 0, Seconds: 3600}}}}
			case "failure":
				mk = scriptedStagingMKV{fn: func(_ context.Context, staging string) (string, error) {
					_ = os.WriteFile(filepath.Join(staging, "partial.mkv"), []byte("x"), 0o644)
					return "", errors.New("read error")
				}}
			default:
				mk = scriptedStagingMKV{fn: func(ctx context.Context, staging string) (string, error) {
					_ = os.WriteFile(filepath.Join(staging, "partial.mkv"), []byte("x"), 0o644)
					close(started)
					<-ctx.Done()
					return "", ctx.Err()
				}}
			}
			dm := &fakeDriveManager{props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-" + mode, FSLabel: "MOVIE", IsBluRay: true, HasMedia: true}}
			svc := New(Config{OutputDir: outDir, PollInterval: 15 * time.Millisecond}, dm, mk, &fakeCatalog{}, fakeVerifier{})
			if mode == "watcher-retry" {
				svc.removeStagingFn = func(p string) error {
					if !allow.Load() {
						return errors.New("simulated EBUSY")
					}
					return removeStagingDirOnce(p, stagingIdentity{})
				}
			}
			t.Cleanup(svc.Shutdown)
			startStagingRip(t, svc)
			switch mode {
			case "cancel":
				awaitStaging(t, started)
				svc.Cancel()
				waitStagingWorkers(t, svc)
			case "shutdown":
				awaitStaging(t, started)
			case "watcher-retry":
				waitStagingWorkers(t, svc)
				if !svc.retryStaleStaging.Load() {
					t.Fatal("expected retryStaleStaging flag set after transient failure")
				}
				allow.Store(true)
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() { defer close(done); svc.StartWatcher(ctx) }()
				for dl := time.Now().Add(2 * time.Second); time.Now().Before(dl) && svc.retryStaleStaging.Load(); time.Sleep(15 * time.Millisecond) {
				}
				cancel()
				awaitStaging(t, done)
				if svc.retryStaleStaging.Load() {
					t.Fatal("expected StartWatcher to clear retryStaleStaging")
				}
				assertNoStagingDirs(t, outDir)
			default:
				waitStagingWorkers(t, svc)
			}
			svc.Shutdown()
			assertNoStagingDirs(t, outDir)
		})
	}
}

type unreadableMKV struct{ os.DirEntry }

func (unreadableMKV) Info() (os.FileInfo, error) { return nil, os.ErrPermission }

func TestSingleMKVRejectsUnknownCandidate(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"good.mkv", "unknown.MKV"} {
		requireStagingSetup(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}
	entries, err := os.ReadDir(dir)
	requireStagingSetup(t, err)
	entries[1] = unreadableMKV{entries[1]}
	if path, err := singleMKVCandidate(dir, entries); path != "" || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("selected %q with unreadable second candidate: %v", path, err)
	}
}
