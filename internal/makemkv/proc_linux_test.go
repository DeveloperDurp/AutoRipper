//go:build linux

package makemkv

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestExtractMKVOversizedLine(t *testing.T) {
	for name, script := range map[string]string{
		"clean exit":   "echo $$; exec head -c 1048576 /dev/zero",
		"blocked pipe": "sleep 60 & echo $$ $!; head -c 2097152 /dev/zero; wait",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			r := ExecRunner{command: []string{"sh", "-c", script}}
			out, err := r.ExtractMKV(ctx, "/dev/null", 0, t.TempDir(), nil)
			if !errors.Is(err, bufio.ErrTooLong) || ctx.Err() != nil {
				t.Errorf("expected scanner error before timeout, got %v (context %v)", err, ctx.Err())
			}
			var pid, child int
			fmt.Sscan(out, &pid, &child)
			if pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				t.Errorf("missing partial output or unreaped command: pid %d", pid)
			}
			if name == "blocked pipe" {
				if child <= 0 {
					t.Fatal("missing child PID")
				}
				assertProcessTerminated(t, child)
			}
		})
	}
}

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
		_, err := (&ExecRunner{command: []string{script}}).ExtractMKV(ctx, "/dev/null", 0, tmp, nil)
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
	assertProcessTerminated(t, childPID)
}

func assertProcessTerminated(t *testing.T, childPID int) {
	t.Helper()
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
