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

	// Verify the grandchild sleep process in the same process group was also killed
	// (treat both missing PID and zombie state 'Z' as terminated for container PID 1).
	killDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(killDeadline) {
		if isProcessTerminated(childPID) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("expected child process %d in process group to be terminated on cancel", childPID)
}

func isProcessTerminated(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return true
	}
	statBytes, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return os.IsNotExist(err)
	}
	raw := string(statBytes)
	idx := strings.LastIndexByte(raw, ')')
	if idx < 0 || idx+2 >= len(raw) {
		return false
	}
	fields := strings.Fields(raw[idx+1:])
	return len(fields) > 0 && fields[0] == "Z"
}
