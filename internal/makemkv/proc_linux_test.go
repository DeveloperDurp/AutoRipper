//go:build linux

package makemkv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestExtractMKVCancelKillsProcessGroup(t *testing.T) {
	tmp := t.TempDir()
	pidFile, script := filepath.Join(tmp, "child.pid"), filepath.Join(tmp, "wrapper.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 60 &\necho $! > "+strconv.Quote(pidFile)+"\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (&ExecRunner{Command: []string{script}}).ExtractMKV(ctx, "/dev/null", 0, tmp, nil)
		done <- err
	}()

	var childPID int
	for dl := time.Now().Add(3 * time.Second); time.Now().Before(dl) && childPID <= 0; time.Sleep(15 * time.Millisecond) {
		if b, err := os.ReadFile(pidFile); err == nil {
			childPID, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
	}
	if childPID <= 0 {
		t.Fatal("timed out waiting for child PID")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error after cancel")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ExtractMKV exit")
	}
	for dl := time.Now().Add(2 * time.Second); time.Now().Before(dl); time.Sleep(20 * time.Millisecond) {
		if isProcessTerminated(childPID) {
			return
		}
	}
	_ = syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("child process %d survived cancel", childPID)
}

func isProcessTerminated(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return true
	}
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return os.IsNotExist(err)
	}
	if idx := strings.LastIndexByte(string(b), ')'); idx >= 0 {
		fields := strings.Fields(string(b)[idx+1:])
		return len(fields) > 0 && fields[0] == "Z"
	}
	return false
}
