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
	pidFile := filepath.Join(tmp, "child.pid")
	script := filepath.Join(tmp, "wrapper.sh")
	body := "#!/bin/sh\nsleep 60 &\necho $! > " + strconv.Quote(pidFile) + "\nwait\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write wrapper script: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runner := &ExecRunner{Command: []string{script}}
	done := make(chan error, 1)
	go func() {
		_, err := runner.ExtractMKV(ctx, "/dev/null", 0, tmp, nil)
		done <- err
	}()

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID == 0 {
		cancel()
		t.Fatal("timed out waiting for wrapper child PID")
	}

	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected ExtractMKV error after cancel")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ExtractMKV to exit after cancel")
	}

	// Verify the grandchild sleep process in the same process group was also killed.
	killDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(killDeadline) {
		if err := syscall.Kill(childPID, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("expected child process %d in process group to be terminated on cancel", childPID)
}
