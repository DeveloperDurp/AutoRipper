package makemkv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestParseRobotSparseAndQuoted(t *testing.T) {
	raw := `CINFO:1,6209,"Blu-ray disc"
CINFO:2,0,"House of the Dragon, The Complete Third Season: Disc 1"
CINFO:32,0,"HOUSE_OF_THE_DRAGON_S3_D1"
CINFO:61,0,"1fac30db9a1b25577584bab0eb37668510f9b9dd"
MSG:3015,0,2,"Title #7 (0:21:51) was skipped due to navigation error","Title #%1 skipped"
TINFO:4,8,0,"10"
TINFO:4,9,0,"1:05:39"
TINFO:4,11,0,"16807077888"
TINFO:4,16,0,"00901.mpls"
TINFO:4,26,0,"1156"
TINFO:15,9,0,"1:23:45"
`
	res, err := ParseRobot(raw)
	if err != nil {
		t.Fatalf("ParseRobot error: %v", err)
	}
	if res.Label != "House of the Dragon, The Complete Third Season: Disc 1" {
		t.Fatalf("unexpected label: %q", res.Label)
	}
	if res.AltLabel != "HOUSE_OF_THE_DRAGON_S3_D1" {
		t.Fatalf("unexpected alt label: %q", res.AltLabel)
	}
	if res.GlobalDiscID != "1FAC30DB9A1B25577584BAB0EB37668510F9B9DD" {
		t.Fatalf("unexpected GID: %q", res.GlobalDiscID)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("expected 1 warning, got %v", res.Warnings)
	}
	if len(res.Titles) != 2 || res.Titles[0].Number != 4 || res.Titles[1].Number != 15 {
		t.Fatalf("unexpected sparse titles: %+v", res.Titles)
	}
	if res.Titles[0].Seconds != 3939 || res.Titles[0].Source != "00901.mpls" || res.Titles[0].Size != 16807077888 {
		t.Fatalf("unexpected title 4 fields: %+v", res.Titles[0])
	}
}

func TestParseProgress(t *testing.T) {
	cur, tot, ok := ParsePRGV("PRGV:32768,16384,65536")
	if !ok || cur != 50 || tot != 25 {
		t.Fatalf("ParsePRGV = (%v, %v, %v), want (50, 25, true)", cur, tot, ok)
	}
	msg, ok := ParsePRGT(`PRGT:5024,0,"Saving to MKV file"`)
	if !ok || msg != "Saving to MKV file" {
		t.Fatalf("ParsePRGT = (%q, %v)", msg, ok)
	}
}

func TestValidateExtractionOutput(t *testing.T) {
	if err := ValidateExtractionOutput(`MSG:5005,128,1,"1 titles saved","%1 titles saved","1"`); err != nil {
		t.Fatalf("expected valid extraction output, got %v", err)
	}
	if err := ValidateExtractionOutput(`MSG:5003,0,0,"Failed to save title 0"`); err == nil {
		t.Fatal("expected error on MSG:5003")
	}
	if err := ValidateExtractionOutput(`MSG:5005,128,1,"0 titles saved","%1 titles saved","0"`); err == nil {
		t.Fatal("expected error when 0 titles saved")
	}
}

func TestMapDVDSource(t *testing.T) {
	scan := []model.Title{
		{Number: 0, Seconds: 1309, Source: "01"},
		{Number: 4, Seconds: 1309, Source: "05"},
	}
	mapped, err := MapDVDSource(model.Title{Number: 5, Seconds: 1309}, nil, scan)
	if err != nil || mapped.Number != 4 {
		t.Fatalf("expected exact title 5 -> MakeMKV 4, got %+v, err=%v", mapped, err)
	}
	// If only title 1 is available and user explicitly asks for title 5, must error instead of substituting 1.
	if _, err := MapDVDSource(model.Title{Number: 5, Seconds: 1309}, nil, scan[:1]); err == nil {
		t.Fatal("expected missing title 5 error")
	}
	// If MakeMKV outputs both physical aliases [1, 5], prefer title.Number (1 -> MakeMKV 0) cleanly.
	mappedAlias, err := MapDVDSource(model.Title{Number: 1, Seconds: 1309}, []int{1, 5}, scan)
	if err != nil || mappedAlias.Number != 0 {
		t.Fatalf("expected alias [1,5] to prefer title 1 -> MakeMKV 0, got %+v err=%v", mappedAlias, err)
	}
	// Duplicate matches sharing the same physical source (e.g. multi-angle) must still error.
	dupAngleScan := []model.Title{
		{Number: 0, Seconds: 1309, Source: "01"},
		{Number: 1, Seconds: 1309, Source: "01"},
	}
	if _, err := MapDVDSource(model.Title{Number: 1, Seconds: 1309}, []int{1, 5}, dupAngleScan); err == nil {
		t.Fatal("expected ambiguity error for duplicate same-source MakeMKV titles")
	}
}

func TestExtractMKVCancelKillsProcessGroup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only process group termination test")
	}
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
