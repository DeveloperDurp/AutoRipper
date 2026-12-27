package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newCleanupService(t *testing.T) (*Service, string) {
	t.Helper()
	root := t.TempDir()
	orphan := filepath.Join(root, ".disc-rip-123")
	mustMkdir(t, orphan)
	svc := New(Config{OutputDir: root}, nil, nil, nil, nil)
	t.Cleanup(svc.Shutdown)
	return svc, orphan
}

func TestStagingRetryUntilIdle(t *testing.T) {
	svc, _ := newCleanupService(t)
	inUse := true
	svc.isStagingInUseFn = func(string) bool { return inUse }
	svc.retryStaleStaging.Store(true)
	svc.retryStaleStagingOnce()
	if !svc.retryStaleStaging.Load() {
		t.Fatal("dropped pending cleanup while a writer was present")
	}
	inUse = false
	for _, failure := range []error{errStagingBusy, errors.New("temporary I/O failure")} {
		svc.removeStagingFn = func(string) error { return failure }
		svc.retryStaleStagingOnce()
		if !svc.retryStaleStaging.Load() {
			t.Fatalf("dropped pending cleanup on %v", failure)
		}
	}
	svc.removeStagingFn = nil
	svc.retryStaleStagingOnce()
	if svc.retryStaleStaging.Load() {
		t.Fatal("cleanup still pending after successful sweep")
	}
	assertNoStagingDirs(t, svc.cfg.OutputDir)
}

func TestShutdownRetriesAfterWorkerCleanup(t *testing.T) {
	svc, orphan := newCleanupService(t)
	attempts := 0
	svc.removeStagingFn = func(path string) error {
		attempts++
		if attempts == 1 {
			return errStagingBusy
		}
		return os.Remove(path)
	}
	svc.workers.Add(1)
	go func() {
		defer svc.workers.Done()
		select {
		case <-svc.Done():
		case <-t.Context().Done():
			return
		}
		svc.cleanupStaging(orphan, nil, stagingIdentity{})
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := svc.ShutdownContext(ctx); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || svc.retryStaleStaging.Load() {
		t.Fatalf("attempts=%d pending=%v", attempts, svc.retryStaleStaging.Load())
	}
	assertNoStagingDirs(t, svc.cfg.OutputDir)
}

func TestShutdownReportsPendingCleanup(t *testing.T) {
	svc, _ := newCleanupService(t)
	svc.retryStaleStaging.Store(true)
	svc.cleanupMu.Lock()
	svc.retryStaleStagingOnce()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	err := svc.ShutdownContext(ctx)
	svc.cleanupMu.Unlock()
	if !errors.Is(err, context.DeadlineExceeded) || !svc.retryStaleStaging.Load() {
		t.Fatalf("contended cleanup: err=%v pending=%v", err, svc.retryStaleStaging.Load())
	}
	attempts := 0
	svc.removeStagingFn = func(string) error { attempts++; return errStagingBusy }
	if err := svc.ShutdownContext(t.Context()); !errors.Is(err, errStagingBusy) || attempts != 1 || !svc.retryStaleStaging.Load() {
		t.Fatalf("busy sweep: err=%v attempts=%d pending=%v", err, attempts, svc.retryStaleStaging.Load())
	}
}

func TestShutdownWaitsForInFlightWatcherSweep(t *testing.T) {
	svc, _ := newCleanupService(t)
	svc.retryStaleStaging.Store(true)
	started, done := make(chan struct{}), make(chan struct{})
	attempts := 0
	svc.removeStagingFn = func(path string) error {
		attempts++
		if attempts == 1 {
			close(started)
			<-svc.Done()
			return errStagingBusy
		}
		return os.Remove(path)
	}
	go func() { defer close(done); svc.retryStaleStagingOnce() }()
	defer func() { svc.BeginShutdown(); awaitStaging(t, done) }()
	awaitStaging(t, started)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := svc.ShutdownContext(ctx); err != nil {
		t.Fatal(err)
	}
	assertNoStagingDirs(t, svc.cfg.OutputDir)
}

func TestShutdownDeadlineIncludesServiceLock(t *testing.T) {
	svc, _ := newCleanupService(t)
	svc.mu.RLock()
	defer svc.mu.RUnlock()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- svc.ShutdownContext(ctx) }()
	if err := awaitStaging(t, done); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown while service lock held: %v", err)
	}
}
