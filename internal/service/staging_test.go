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
	_ = os.WriteFile(outsideSentinel, []byte("precious"), 0o644)

	orphanEmpty, orphanMKV := filepath.Join(stagingDir, ".disc-rip-10001"), filepath.Join(stagingDir, ".disc-rip-10002")
	orphanOut, orphanRO := filepath.Join(outDir, ".disc-rip-10003"), filepath.Join(stagingDir, ".disc-rip-10004")
	roSub := filepath.Join(orphanRO, "sub")
	mustMkdir(t, orphanEmpty, orphanMKV, orphanOut, roSub)
	_ = os.WriteFile(filepath.Join(orphanMKV, "title_t00.mkv"), []byte("partial"), 0o644)
	_ = os.Symlink(outsideDir, filepath.Join(orphanMKV, "child-link"))
	_ = os.WriteFile(filepath.Join(roSub, "locked.mkv"), []byte("partial"), 0o400)
	if runtime.GOOS == "linux" {
		_ = os.Chmod(roSub, 0o500)
		_ = os.Chmod(orphanRO, 0o500)
		t.Cleanup(func() { _ = os.Chmod(orphanRO, 0o700); _ = os.Chmod(roSub, 0o700) })
	}

	movieDir, nonNumDir := filepath.Join(outDir, "The Matrix"), filepath.Join(stagingDir, ".disc-rip-abc")
	regFile, symDir := filepath.Join(stagingDir, ".disc-rip-20001"), filepath.Join(stagingDir, ".disc-rip-20002")
	activeDir, procBusyDir, lockedDir := filepath.Join(stagingDir, ".disc-rip-20003"), filepath.Join(stagingDir, ".disc-rip-20004"), filepath.Join(stagingDir, ".disc-rip-20005")
	mustMkdir(t, movieDir, nonNumDir, activeDir, procBusyDir, lockedDir)
	_ = os.WriteFile(regFile, []byte("keep"), 0o644)
	_ = os.Symlink(outsideDir, symDir)

	unlockLocked, _, busy, err := lockStagingDir(lockedDir, true)
	if busy || err != nil {
		t.Fatalf("lockStagingDir: busy=%v err=%v", busy, err)
	}
	defer unlockLocked()

	svc := New(Config{OutputDir: outDir, StagingDir: stagingDir}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()
	svc.cleanupSleep = func(time.Duration) {}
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
	_ = os.Remove(activeDir)
	_ = os.Symlink(outsideDir, activeDir)
	svc.cleanupStaging(activeDir, nil, stagingIdentity{})
	if _, err := os.Stat(outsideSentinel); err != nil || svc.isActiveStaging(activeDir) {
		t.Fatalf("swapped leaf symlink failed: sentinelErr=%v active=%v", err, svc.isActiveStaging(activeDir))
	}

	// Configured library nested inside .disc-rip-123 under StagingDir + alias root identity overlap.
	ripsDir, realRoot, aliasRoot := filepath.Join(t.TempDir(), "rips"), filepath.Join(t.TempDir(), "real"), filepath.Join(t.TempDir(), "alias")
	libDir, aliasTarget := filepath.Join(ripsDir, ".disc-rip-123", "library"), filepath.Join(realRoot, ".disc-rip-789")
	mustMkdir(t, libDir, filepath.Join(ripsDir, ".disc-rip-999"), aliasTarget)
	libSentinel, aliasSentinel := filepath.Join(libDir, "Movie.mkv"), filepath.Join(aliasTarget, "Movie.mkv")
	_ = os.WriteFile(libSentinel, []byte("published"), 0o644)
	_ = os.WriteFile(aliasSentinel, []byte("keep"), 0o644)
	_ = os.Symlink(aliasTarget, aliasRoot)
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

func TestTwoServicesSharingRootAndExtractLifecycle(t *testing.T) {
	if runtime.GOOS == "linux" {
		shared := t.TempDir()
		mustMkdir(t, filepath.Join(shared, ".disc-rip-11111"))
		started, release := make(chan string, 1), make(chan struct{})
		mk := scriptedStagingMKV{fn: func(ctx context.Context, staging string) (string, error) {
			_ = os.WriteFile(filepath.Join(staging, "title_t00.mkv"), []byte("active"), 0o644)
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
		_ = svcA.Scan(context.Background(), "")
		_ = svcA.Extract(context.Background(), model.ExtractRequest{ScanID: svcA.State().Scan.ScanID, Items: []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}}})
		activeDir := <-started
		svcB := New(Config{OutputDir: shared, StagingDir: shared}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
		defer svcB.Shutdown()
		svcB.isStagingInUseFn = func(string) bool { return false }
		if n, errs := svcB.CleanupStaleStaging(); len(errs) != 0 || n != 1 {
			t.Fatalf("svcB sweep = (%d, %v), want (1, nil)", n, errs)
		}
		if _, err := os.Stat(filepath.Join(activeDir, "title_t00.mkv")); err != nil {
			t.Fatalf("svcA active staging deleted: %v", err)
		}
		close(release)
		if err := svcA.WaitWorkers(context.Background()); err != nil || svcA.State().Phase != "done" {
			t.Fatalf("svcA failed: err=%v phase=%q", err, svcA.State().Phase)
		}
		assertNoStagingDirs(t, shared)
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
			if err := svc.Scan(context.Background(), ""); err != nil {
				t.Fatalf("Scan: %v", err)
			}
			if err := svc.Extract(context.Background(), model.ExtractRequest{ScanID: svc.State().Scan.ScanID, Items: []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}}}); err != nil {
				t.Fatalf("Extract: %v", err)
			}
			switch mode {
			case "cancel":
				<-started
				svc.Cancel()
				_ = svc.WaitWorkers(context.Background())
			case "shutdown":
				<-started
			case "watcher-retry":
				_ = svc.WaitWorkers(context.Background())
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
				<-done
				if svc.retryStaleStaging.Load() {
					t.Fatal("expected StartWatcher to clear retryStaleStaging")
				}
				assertNoStagingDirs(t, outDir)
			default:
				_ = svc.WaitWorkers(context.Background())
			}
			svc.Shutdown()
			assertNoStagingDirs(t, outDir)
		})
	}
}
