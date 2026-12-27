package drive

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParseKeyValueAndPropsFromMap(t *testing.T) {
	raw := "DISKSEQ=36\nID_CDROM_MEDIA=1\nID_CDROM_MEDIA_BD=1\nID_FS_LABEL=HOUSE_OF_THE_DRAGON_S3_D1\nID_FS_UUID=8df1e3c6748c9262\n"
	kv := ParseKeyValue(raw)
	props := PropsFromMap("/dev/sr1", kv)
	if !props.HasMedia || !props.IsBluRay || props.IsDVD {
		t.Fatalf("unexpected media flags: %+v", props)
	}
	if props.DiskSeq != "36" || props.FSLabel != "HOUSE_OF_THE_DRAGON_S3_D1" || props.FSUUID != "8df1e3c6748c9262" {
		t.Fatalf("unexpected props: %+v", props)
	}
}

func TestParseISO9660VolumeSet(t *testing.T) {
	pvd := make([]byte, 2048)
	copy(pvd[0:6], "\x01CD001")
	copy(pvd[190:], "S5_D2_R0          ")
	if got := ParseISO9660VolumeSet(pvd); got != "S5_D2_R0" {
		t.Fatalf("got %q, want S5_D2_R0", got)
	}
	if got := ParseISO9660VolumeSet(make([]byte, 2048)); got != "" {
		t.Fatalf("expected empty string for non-ISO9660 sector, got %q", got)
	}
}

func TestLinuxDevMajorMinor(t *testing.T) {
	makedev := func(major, minor uint64) uint64 {
		return ((major & 0xfff) << 8) | ((major & ^uint64(0xfff)) << 32) |
			(minor & 0xff) | ((minor & ^uint64(0xff)) << 12)
	}
	cases := [][2]uint32{
		{11, 0},    // /dev/sr0
		{11, 1},    // /dev/sr1
		{259, 300}, // extended minor > 255
		{4097, 17}, // extended major > 4095
	}
	for _, tc := range cases {
		rdev := makedev(uint64(tc[0]), uint64(tc[1]))
		maj, min := linuxDevMajorMinor(rdev)
		if maj != tc[0] || min != tc[1] {
			t.Fatalf("rdev=%#x -> (%d,%d), want (%d,%d)", rdev, maj, min, tc[0], tc[1])
		}
	}
}

func TestEjectRespectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dm := NewLinuxManager()
	if err := dm.Eject(ctx, "/dev/nonexistent-sr99"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from Eject, got %v", err)
	}
}

func TestDetectReportsDriveStates(t *testing.T) {
	noUdev := func(context.Context, string) map[string]string { return map[string]string{} }
	noBlkid := func(context.Context, string) (map[string]string, error) { return nil, nil }

	t.Run("auto-detect single drive tray open", func(t *testing.T) {
		dm := &LinuxManager{
			globDevs:    func() []string { return []string{"/dev/sr1"} },
			udevPropsFn: noUdev,
			driveStatus: func(string) (int, error) { return StatusTrayOpen, nil },
		}
		_, err := dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrTrayOpen) {
			t.Fatalf("expected ErrTrayOpen, got %v", err)
		}
		if !strings.Contains(err.Error(), "/dev/sr1") {
			t.Fatalf("expected /dev/sr1 in error, got %q", err.Error())
		}
	})

	t.Run("requested drive tray open", func(t *testing.T) {
		dm := &LinuxManager{
			udevPropsFn: noUdev,
			driveStatus: func(string) (int, error) { return StatusTrayOpen, nil },
		}
		_, err := dm.Detect(context.Background(), "/dev/sr1")
		if !errors.Is(err, ErrTrayOpen) {
			t.Fatalf("expected ErrTrayOpen, got %v", err)
		}
		if !strings.Contains(err.Error(), "/dev/sr1") {
			t.Fatalf("expected /dev/sr1 in error, got %q", err.Error())
		}
	})

	t.Run("drive not ready", func(t *testing.T) {
		dm := &LinuxManager{
			globDevs:    func() []string { return []string{"/dev/sr1"} },
			udevPropsFn: noUdev,
			driveStatus: func(string) (int, error) { return StatusNotReady, nil },
		}
		_, err := dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrDriveNotReady) {
			t.Fatalf("expected ErrDriveNotReady, got %v", err)
		}
	})

	t.Run("disc ok but blkid unreadable", func(t *testing.T) {
		dm := &LinuxManager{
			globDevs:    func() []string { return []string{"/dev/sr1"} },
			udevPropsFn: noUdev,
			driveStatus: func(string) (int, error) { return StatusDiscOK, nil },
			blkidFn:     noBlkid,
		}
		_, err := dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrDiscUnreadable) {
			t.Fatalf("expected ErrDiscUnreadable, got %v", err)
		}
		if !strings.Contains(err.Error(), "/dev/sr1") {
			t.Fatalf("expected /dev/sr1 in error, got %q", err.Error())
		}
	})

	t.Run("closed empty drive", func(t *testing.T) {
		dm := &LinuxManager{
			globDevs:    func() []string { return []string{"/dev/sr1"} },
			udevPropsFn: noUdev,
			driveStatus: func(string) (int, error) { return StatusNoDisc, nil },
		}
		_, err := dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrNoDisc) {
			t.Fatalf("expected ErrNoDisc, got %v", err)
		}
		if err.Error() != "no disc detected in any optical drive" {
			t.Fatalf("unexpected error: %q", err.Error())
		}
	})

	t.Run("no optical drives attached", func(t *testing.T) {
		dm := &LinuxManager{
			globDevs: func() []string { return nil },
		}
		_, err := dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrNoDisc) {
			t.Fatalf("expected ErrNoDisc, got %v", err)
		}
		if !strings.Contains(err.Error(), "no optical drives found") {
			t.Fatalf("expected no optical drives found, got %q", err.Error())
		}
	})

	t.Run("two drives one empty one open reports open drive", func(t *testing.T) {
		dm := &LinuxManager{
			globDevs:    func() []string { return []string{"/dev/sr0", "/dev/sr1"} },
			udevPropsFn: noUdev,
			driveStatus: func(dev string) (int, error) {
				if dev == "/dev/sr1" {
					return StatusTrayOpen, nil
				}
				return StatusNoDisc, nil
			},
		}
		_, err := dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrTrayOpen) || !strings.Contains(err.Error(), "/dev/sr1") || strings.Contains(err.Error(), "/dev/sr0") {
			t.Fatalf("expected ErrTrayOpen naming only /dev/sr1, got %v", err)
		}
	})

	t.Run("two drives one open one has media succeeds", func(t *testing.T) {
		dm := &LinuxManager{
			globDevs:           func() []string { return []string{"/dev/sr0", "/dev/sr1"} },
			diskSeqFn:          func(string) (string, error) { return "42", nil },
			eventPollEnabledFn: func(string) bool { return false },
			udevPropsFn: func(_ context.Context, dev string) map[string]string {
				if dev == "/dev/sr0" {
					return map[string]string{
						"ID_CDROM_MEDIA":    "1",
						"ID_CDROM_MEDIA_BD": "1",
						"ID_FS_LABEL":       "TEST_DISC",
						"ID_FS_UUID":        "uuid-1",
						"DISKSEQ":           "42",
					}
				}
				return map[string]string{}
			},
			driveStatus: func(string) (int, error) { return StatusTrayOpen, nil },
		}
		props, err := dm.Detect(context.Background(), "")
		if err != nil {
			t.Fatalf("expected media on /dev/sr0 to succeed, got %v", err)
		}
		if props.Device != "/dev/sr0" || props.FSLabel != "TEST_DISC" {
			t.Fatalf("unexpected props: %+v", props)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		dm := &LinuxManager{
			globDevs: func() []string { t.Fatal("discovery after cancellation"); return nil },
		}
		_, err := dm.Detect(ctx, "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestDetectProbeErrors(t *testing.T) {
	dm := &LinuxManager{
		globDevs:           func() []string { return []string{"empty", "failed"} },
		diskSeqFn:          func(string) (string, error) { return "1", nil },
		eventPollEnabledFn: func(string) bool { return true },
		udevPropsFn:        func(context.Context, string) map[string]string { return nil },
		driveStatus: func(dev string) (int, error) {
			if dev == "empty" {
				return StatusTrayOpen, nil
			}
			return StatusNoInfo, os.ErrPermission
		},
	}
	for _, dev := range []string{"", "failed"} {
		_, err := dm.Detect(context.Background(), dev)
		if !errors.Is(err, os.ErrPermission) || errors.Is(err, ErrNoDisc) || !strings.Contains(err.Error(), "failed") {
			t.Errorf("requested %q: lost status error: %v", dev, err)
		}
	}
	dm.driveStatus = func(string) (int, error) { return StatusNoInfo, nil }
	if _, err := dm.Detect(context.Background(), "failed"); !errors.Is(err, ErrDriveNotReady) {
		t.Errorf("unknown status: %v", err)
	}

	dir := t.TempDir()
	t.Setenv("PATH", dir)
	probes := 0
	now := time.Now()
	dm.now = func() time.Time { return now }
	dm.driveStatus = func(string) (int, error) { probes++; return StatusDiscOK, nil }
	for _, tc := range []struct {
		seq, script, stderr string
		rescan              bool
	}{
		{seq: "1"},
		{seq: "2", script: "echo error >&2\nexit 2", stderr: "error\n"},
		{seq: "2", script: "exit 2", rescan: true},
	} {
		dm.diskSeqFn = func(string) (string, error) { return tc.seq, nil }
		if tc.script != "" {
			if err := os.WriteFile(filepath.Join(dir, "blkid"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if tc.rescan {
			dm.InvalidateCache("failed")
			dm.udevPropsFn = func(context.Context, string) map[string]string {
				return map[string]string{"DISKSEQ": tc.seq, "ID_CDROM_MEDIA": "1", "ID_FS_UUID": "stale"}
			}
		}
		probes = 0
		for i := 0; i < 10; i++ {
			got, err := dm.Detect(context.Background(), "failed")
			if got.HasMedia || errors.Is(err, ErrDiscUnreadable) {
				t.Fatalf("poll %d promoted a failed probe: %+v, %v", i, got, err)
			}
			if tc.script == "" {
				if !errors.Is(err, exec.ErrNotFound) {
					t.Errorf("missing blkid attempt %d: %v", i, err)
				}
			} else {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 2 || string(exit.Stderr) != tc.stderr {
					t.Errorf("blkid %q attempt %d: %v", tc.script, i, err)
				}
			}
		}
		if probes != maxUnreadableProbeAttempts {
			t.Errorf("expected bounded probing for %q, got %d calls", tc.script, probes)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "blkid"), []byte("#!/bin/sh\necho VERSION=2.50\necho UUID=fresh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	now = now.Add(failedProbeRetryDelay)
	if got, err := dm.Detect(context.Background(), "failed"); err != nil || got.FSUUID != "fresh" || !got.IsBluRay {
		t.Fatalf("recovered probe: %+v, %v", got, err)
	}
}

func TestDetectVolumeReadRecovery(t *testing.T) {
	for _, tc := range []struct {
		monitored bool
		label     string
	}{{true, "S2_D1"}, {true, ""}, {false, "S2_D1"}, {false, ""}} {
		var calls int
		dm := &LinuxManager{
			diskSeqFn:          func(string) (string, error) { return "1", nil },
			eventPollEnabledFn: func(string) bool { return tc.monitored },
			udevPropsFn: func(context.Context, string) map[string]string {
				return map[string]string{"DISKSEQ": "1", "ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1", "ID_FS_UUID": "dvd"}
			},
			driveStatus: func(string) (int, error) { return StatusDiscOK, nil },
			blkidFn: func(context.Context, string) (map[string]string, error) {
				return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1"}, nil
			},
			volumeSetFn: func(string) (string, error) {
				calls++
				if calls == 1 {
					return "", os.ErrPermission
				}
				return tc.label, nil
			},
		}
		for i, want := range []string{"", tc.label, tc.label} {
			got, err := dm.Detect(context.Background(), "dvd")
			if err != nil || !got.IsDVD || got.VolumeSet != want {
				t.Errorf("poll %d: got %+v, %v, want %q", i, got, err, want)
			}
		}
		if calls != 2 {
			t.Errorf("expected one retry then a cache hit, got %d reads", calls)
		}
	}
}

func TestDirectVolumeProbe(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "blkid"), []byte("#!/bin/sh\necho UUID=dvd\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	dev := filepath.Join(dir, "dvd")
	calls := 0
	dm := &LinuxManager{
		diskSeqFn:          func(string) (string, error) { return "1", nil },
		eventPollEnabledFn: func(string) bool { return true },
		udevPropsFn: func(context.Context, string) map[string]string {
			return map[string]string{"DISKSEQ": "1", "ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1", "ID_FS_UUID": "stale"}
		},
		driveStatus: func(string) (int, error) {
			calls++
			return StatusDiscOK, nil
		},
	}
	if got, err := dm.Detect(context.Background(), dev); err != nil || got.IsDVD || got.FSUUID != "dvd" {
		t.Fatalf("missing sector: %+v, %v", got, err)
	}
	disc := make([]byte, 17*2048)
	copy(disc[16*2048:], "\x01CD001")
	if err := os.WriteFile(dev, disc, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := dm.Detect(context.Background(), dev); err != nil || !got.IsDVD || got.VolumeSet != "" || calls != 1 {
		t.Fatalf("PVD with empty Volume Set: %+v, %v, status calls %d", got, err, calls)
	}
	dm.InvalidateCache(dev)
	reads := 0
	dm.volumeSetFn = func(string) (string, error) { reads++; return "", os.ErrPermission }
	for i := 0; i < 10; i++ {
		if _, err := dm.Detect(context.Background(), dev); err != nil {
			t.Fatal(err)
		}
	}
	if reads != maxUnreadableProbeAttempts || calls != 2 {
		t.Fatalf("unbounded retries: %d reads, %d status calls", reads, calls)
	}

	// Production blkid returns a UUID but no DVD flag. The matching udev
	// format hint must survive an initial failed PVD read.
	dm.udevPropsFn = func(context.Context, string) map[string]string {
		return map[string]string{"DISKSEQ": "1", "ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1", "ID_FS_UUID": "dvd"}
	}
	dm.volumeSetFn = nil
	another := filepath.Join(dir, "another")
	if got, err := dm.Detect(context.Background(), another); err != nil || !got.IsDVD || got.FSUUID != "dvd" {
		t.Errorf("matching udev format lost after read failure: %+v, %v", got, err)
	}
	copy(disc[16*2048+190:], "S1_D1")
	if err := os.WriteFile(another, disc, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := dm.Detect(context.Background(), another); err != nil || !got.IsDVD || got.VolumeSet != "S1_D1" || calls != 3 {
		t.Errorf("DVD recovery: %+v, %v, status calls %d", got, err, calls)
	}

	for _, tc := range []struct {
		seq, uuid string
		wantDVD   bool
	}{{"1", "dvd", true}, {"0", "dvd", false}, {"1", "stale", false}} {
		dm.udevPropsFn = func(context.Context, string) map[string]string {
			return map[string]string{"DISKSEQ": tc.seq, "ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1", "ID_FS_UUID": tc.uuid}
		}
		got, err := dm.RefreshAfterEvent(context.Background(), filepath.Join(dir, "reset"), "0", "dvd")
		if err != nil || got == nil || got.FSUUID != "dvd" || got.DiskSeq != "1" || got.IsDVD != tc.wantDVD {
			t.Errorf("refresh with udev %+v: %+v, %v", tc, got, err)
		}
	}
}

func TestAnonymousDVDWithoutBlkid(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	dev := filepath.Join(dir, "dvd")
	disc := make([]byte, 17*2048)
	copy(disc[16*2048:], "\x01CD001")
	copy(disc[16*2048+190:], "S1_D1")
	if err := os.WriteFile(dev, disc, 0o600); err != nil {
		t.Fatal(err)
	}
	seq := "1"
	probes := 0
	dm := &LinuxManager{
		diskSeqFn:          func(string) (string, error) { return seq, nil },
		eventPollEnabledFn: func(string) bool { return true },
		udevPropsFn: func(context.Context, string) map[string]string {
			return map[string]string{"DISKSEQ": seq, "ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1"}
		},
		driveStatus: func(string) (int, error) { probes++; return StatusDiscOK, nil },
	}
	for i := 0; i < 2; i++ {
		got, err := dm.Detect(ctx, dev)
		if err != nil || !got.IsDVD || !got.HasMedia || got.FSUUID != "" || got.VolumeSet != "S1_D1" || got.DiskSeq != "1" || probes != 1 {
			t.Fatalf("poll %d: %+v, %v, probes %d", i, got, err, probes)
		}
	}
	seq = "2"
	if _, err := dm.RefreshAfterEvent(ctx, dev, "1", ""); !errors.Is(err, ErrDiscChanged) {
		t.Fatalf("anonymous replacement: %v", err)
	}
	if err := os.WriteFile(dev, make([]byte, len(disc)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := dm.Detect(ctx, dev); !errors.Is(err, exec.ErrNotFound) || got.HasMedia {
		t.Fatalf("trusted udev without direct PVD evidence: %+v, %v", got, err)
	}
}

func TestDetectIdleCacheStopsSpinPolling(t *testing.T) {
	t.Run("kernel event monitoring skips all device probes while diskseq unchanged", func(t *testing.T) {
		seq := "37"
		status := StatusDiscOK
		label := "SHOW_S1_D1"
		uuid := "uuid-1"
		volSet := "S1_D1_R0"

		var udevCalls, statusCalls, blkidCalls, volCalls int
		dm := &LinuxManager{
			globDevs:           func() []string { return []string{"/dev/sr0"} },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn: func(context.Context, string) map[string]string {
				udevCalls++
				return map[string]string{}
			},
			driveStatus: func(string) (int, error) {
				statusCalls++
				return status, nil
			},
			blkidFn: func(context.Context, string) (map[string]string, error) {
				blkidCalls++
				return map[string]string{
					"ID_CDROM_MEDIA":     "1",
					"ID_CDROM_MEDIA_DVD": "1",
					"ID_FS_LABEL":        label,
					"ID_FS_UUID":         uuid,
				}, nil
			},
			volumeSetFn: func(string) (string, error) {
				volCalls++
				return volSet, nil
			},
		}

		// Initial detection probes once.
		props, err := dm.Detect(context.Background(), "")
		if err != nil {
			t.Fatalf("initial Detect failed: %v", err)
		}
		if props.FSLabel != "SHOW_S1_D1" || props.VolumeSet != "S1_D1_R0" || props.DiskSeq != "37" {
			t.Fatalf("unexpected initial props: %+v", props)
		}
		if udevCalls != 1 || statusCalls != 1 || blkidCalls != 1 || volCalls != 1 {
			t.Fatalf("expected 1 call each on initial probe, got udev=%d status=%d blkid=%d vol=%d",
				udevCalls, statusCalls, blkidCalls, volCalls)
		}

		// Repeated idle polls with unchanged diskseq must not touch the drive at all.
		for i := 0; i < 5; i++ {
			got, err := dm.Detect(context.Background(), "")
			if err != nil {
				t.Fatalf("cached poll %d failed: %v", i, err)
			}
			if got != props {
				t.Fatalf("cached poll %d mismatch: got %+v, want %+v", i, got, props)
			}
		}
		if udevCalls != 1 || statusCalls != 1 || blkidCalls != 1 || volCalls != 1 {
			t.Fatalf("idle polls should not re-probe drive, got udev=%d status=%d blkid=%d vol=%d",
				udevCalls, statusCalls, blkidCalls, volCalls)
		}

		// Ejecting bumps diskseq -> re-probes and reports open tray.
		seq = "38"
		status = StatusTrayOpen
		_, err = dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrTrayOpen) {
			t.Fatalf("expected ErrTrayOpen after eject, got %v", err)
		}
		if statusCalls != 2 || blkidCalls != 1 {
			t.Fatalf("expected status check without blkid on open tray, got status=%d blkid=%d", statusCalls, blkidCalls)
		}

		// Inserting a new disc bumps diskseq again -> probes new disc once.
		seq = "39"
		status = StatusDiscOK
		label = "SHOW_S1_D2"
		uuid = "uuid-2"
		volSet = "S1_D2_R0"
		props2, err := dm.Detect(context.Background(), "")
		if err != nil {
			t.Fatalf("second disc Detect failed: %v", err)
		}
		if props2.FSLabel != "SHOW_S1_D2" || props2.VolumeSet != "S1_D2_R0" || props2.DiskSeq != "39" {
			t.Fatalf("unexpected second disc props: %+v", props2)
		}
		if blkidCalls != 2 || volCalls != 2 {
			t.Fatalf("expected second probe on new disc, got blkid=%d vol=%d", blkidCalls, volCalls)
		}
	})

	t.Run("direct A-to-B swap without diskseq or udev is always detected", func(t *testing.T) {
		label := "DISC_A"
		uuid := "uuid-a"
		dm := &LinuxManager{
			globDevs:    func() []string { return []string{"/dev/sr0"} },
			diskSeqFn:   func(string) (string, error) { return "", os.ErrNotExist },
			udevPropsFn: func(context.Context, string) map[string]string { return map[string]string{} },
			driveStatus: func(string) (int, error) { return StatusDiscOK, nil },
			blkidFn: func(context.Context, string) (map[string]string, error) {
				return map[string]string{
					"ID_CDROM_MEDIA":    "1",
					"ID_CDROM_MEDIA_BD": "1",
					"ID_FS_LABEL":       label,
					"ID_FS_UUID":        uuid,
				}, nil
			},
		}

		gotA, err := dm.Detect(context.Background(), "")
		if err != nil || gotA.FSLabel != "DISC_A" || gotA.FSUUID != "uuid-a" {
			t.Fatalf("expected DISC_A, got props=%+v err=%v", gotA, err)
		}

		// Swap directly from A to B between polls without ever observing an open tray.
		label = "DISC_B"
		uuid = "uuid-b"
		gotB, err := dm.Detect(context.Background(), "")
		if err != nil || gotB.FSLabel != "DISC_B" || gotB.FSUUID != "uuid-b" {
			t.Fatalf("expected DISC_B after direct swap without diskseq, got props=%+v err=%v", gotB, err)
		}
	})

	t.Run("direct A-to-B swap without udev when kernel event polling disabled is always detected", func(t *testing.T) {
		label := "DISC_A"
		uuid := "uuid-a"
		dm := &LinuxManager{
			globDevs:           func() []string { return []string{"/dev/sr0"} },
			diskSeqFn:          func(string) (string, error) { return "37", nil },
			eventPollEnabledFn: func(string) bool { return false },
			udevPropsFn:        func(context.Context, string) map[string]string { return map[string]string{} },
			driveStatus:        func(string) (int, error) { return StatusDiscOK, nil },
			blkidFn: func(context.Context, string) (map[string]string, error) {
				return map[string]string{
					"ID_CDROM_MEDIA":    "1",
					"ID_CDROM_MEDIA_BD": "1",
					"ID_FS_LABEL":       label,
					"ID_FS_UUID":        uuid,
				}, nil
			},
		}

		gotA, err := dm.Detect(context.Background(), "")
		if err != nil || gotA.FSLabel != "DISC_A" {
			t.Fatalf("expected DISC_A, got props=%+v err=%v", gotA, err)
		}
		// With kernel polling disabled, diskseq stays 37 across a swap; Detect must still see DISC_B.
		label = "DISC_B"
		uuid = "uuid-b"
		gotB, err := dm.Detect(context.Background(), "")
		if err != nil || gotB.FSLabel != "DISC_B" || gotB.FSUUID != "uuid-b" {
			t.Fatalf("expected DISC_B after swap with kernel polling disabled, got props=%+v err=%v", gotB, err)
		}
	})

	t.Run("delayed udev removal under stable new diskseq is detected", func(t *testing.T) {
		seq := "37"
		udevData := map[string]string{
			"DISKSEQ":            seq,
			"ID_CDROM_MEDIA":     "1",
			"ID_CDROM_MEDIA_DVD": "1",
			"ID_FS_LABEL":        "DISC_A",
			"ID_FS_UUID":         "uuid-a",
		}
		status := StatusDiscOK
		var volCalls int
		dm := &LinuxManager{
			globDevs:           func() []string { return []string{"/dev/sr0"} },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn:        func(context.Context, string) map[string]string { return udevData },
			driveStatus:        func(string) (int, error) { return status, nil },
			blkidFn: func(context.Context, string) (map[string]string, error) {
				return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1", "ID_FS_UUID": "uuid-a", "ID_FS_LABEL": "DISC_A"}, nil
			},
			volumeSetFn: func(string) (string, error) {
				volCalls++
				if status != StatusDiscOK {
					return "", os.ErrNotExist
				}
				return "S1_D1", nil
			},
		}

		// Initial detection verifies DISC_A at diskseq 37.
		got, err := dm.Detect(context.Background(), "")
		if err != nil || got.FSLabel != "DISC_A" || got.VolumeSet != "S1_D1" {
			t.Fatalf("initial Detect failed: props=%+v err=%v", got, err)
		}
		// Idle polls at diskseq 37 must not re-open /dev/sr0 for VolumeSet.
		for i := 0; i < 3; i++ {
			got, err = dm.Detect(context.Background(), "")
			if err != nil || got.VolumeSet != "S1_D1" {
				t.Fatalf("idle poll %d failed: props=%+v err=%v", i, got, err)
			}
		}
		if volCalls != 1 {
			t.Fatalf("expected 1 VolumeSet read while idle, got %d", volCalls)
		}

		// Disc ejected: kernel advances diskseq to 38 BEFORE udev clears its DB.
		seq = "38"
		status = StatusTrayOpen
		if got, err := dm.Detect(context.Background(), ""); !errors.Is(err, ErrTrayOpen) || got.HasMedia {
			t.Fatalf("stale udev after eject: %+v, %v", got, err)
		}

		// Udev catches up and clears ID_CDROM_MEDIA while diskseq stays 38.
		udevData = map[string]string{}
		_, err = dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrTrayOpen) {
			t.Fatalf("expected ErrTrayOpen once delayed udev removal settles at seq 38, got %v", err)
		}
	})

	t.Run("delayed udev replacement under stable new diskseq is detected", func(t *testing.T) {
		seq := "37"
		udevData := map[string]string{
			"DISKSEQ":            seq,
			"ID_CDROM_MEDIA":     "1",
			"ID_CDROM_MEDIA_DVD": "1",
			"ID_FS_LABEL":        "DISC_A",
			"ID_FS_UUID":         "uuid-a",
		}
		volSet := "S1_D1"
		var volCalls int
		dm := &LinuxManager{
			globDevs:           func() []string { return []string{"/dev/sr0"} },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn:        func(context.Context, string) map[string]string { return udevData },
			driveStatus:        func(string) (int, error) { return StatusDiscOK, nil },
			blkidFn: func(context.Context, string) (map[string]string, error) {
				if seq == "37" {
					return udevData, nil
				}
				return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1", "ID_FS_UUID": "uuid-b", "ID_FS_LABEL": "DISC_B"}, nil
			},
			volumeSetFn: func(string) (string, error) {
				volCalls++
				return volSet, nil
			},
		}

		gotA, err := dm.Detect(context.Background(), "")
		if err != nil || gotA.FSLabel != "DISC_A" || gotA.VolumeSet != "S1_D1" {
			t.Fatalf("initial Detect failed: props=%+v err=%v", gotA, err)
		}

		// Disc swapped to B: kernel bumps diskseq to 38 while udev still reports DISC_A.
		seq = "38"
		delete(udevData, "DISKSEQ")
		volSet = "S1_D2"
		if got, err := dm.Detect(context.Background(), ""); err != nil || got.DiskSeq != "38" || got.FSUUID != "uuid-b" || got.FSLabel != "DISC_B" || got.VolumeSet != "S1_D2" {
			t.Fatalf("stale udev after replacement: %+v, %v", got, err)
		}

		// Udev finishes updating to DISC_B while diskseq stays 38.
		udevData = map[string]string{
			"ID_CDROM_MEDIA":     "1",
			"ID_CDROM_MEDIA_DVD": "1",
			"ID_FS_LABEL":        "DISC_B",
			"ID_FS_UUID":         "uuid-b",
		}
		gotB, err := dm.Detect(context.Background(), "")
		if err != nil || gotB.FSLabel != "DISC_B" || gotB.FSUUID != "uuid-b" || gotB.VolumeSet != "S1_D2" {
			t.Fatalf("expected DISC_B once delayed udev settles at seq 38, got props=%+v err=%v", gotB, err)
		}
		callsAfterB := volCalls

		// Subsequent idle polls on DISC_B must not re-read DVD VolumeSet.
		for i := 0; i < 3; i++ {
			gotIdle, err := dm.Detect(context.Background(), "")
			if err != nil || gotIdle.FSLabel != "DISC_B" || gotIdle.VolumeSet != "S1_D2" {
				t.Fatalf("idle poll %d on DISC_B failed: props=%+v err=%v", i, gotIdle, err)
			}
		}
		if volCalls != callsAfterB {
			t.Fatalf("expected no extra VolumeSet reads while DISC_B is idle, got %d -> %d", callsAfterB, volCalls)
		}
	})

	t.Run("udev host mode without kernel polling skips repeated DVD sector reads", func(t *testing.T) {
		var udevCalls, volCalls int
		dm := &LinuxManager{
			globDevs:  func() []string { return []string{"/dev/sr0"} },
			diskSeqFn: func(string) (string, error) { return "", os.ErrNotExist },
			udevPropsFn: func(context.Context, string) map[string]string {
				udevCalls++
				return map[string]string{
					"ID_CDROM_MEDIA":     "1",
					"ID_CDROM_MEDIA_DVD": "1",
					"ID_FS_LABEL":        "HOST_DVD",
					"ID_FS_UUID":         "uuid-host",
				}
			},
			volumeSetFn: func(string) (string, error) {
				volCalls++
				return "S2_D1", nil
			},
		}

		for i := 0; i < 4; i++ {
			got, err := dm.Detect(context.Background(), "")
			if err != nil || got.VolumeSet != "S2_D1" {
				t.Fatalf("poll %d failed: props=%+v err=%v", i, got, err)
			}
		}
		if udevCalls != 4 {
			t.Fatalf("expected udev checks without diskseq, got %d", udevCalls)
		}
		if volCalls != 1 {
			t.Fatalf("expected DVD VolumeSet sector read only once, got %d", volCalls)
		}
	})

	t.Run("unreadable disc retries bounded times then caches until invalidated or diskseq changes", func(t *testing.T) {
		seq := "50"
		var statusCalls, blkidCalls int
		dm := &LinuxManager{
			globDevs:           func() []string { return []string{"/dev/sr0"} },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn:        func(context.Context, string) map[string]string { return map[string]string{} },
			driveStatus: func(string) (int, error) {
				statusCalls++
				return StatusDiscOK, nil
			},
			blkidFn: func(context.Context, string) (map[string]string, error) {
				blkidCalls++
				return nil, nil
			},
		}

		for i := 0; i < 6; i++ {
			_, err := dm.Detect(context.Background(), "")
			if !errors.Is(err, ErrDiscUnreadable) {
				t.Fatalf("poll %d: expected ErrDiscUnreadable, got %v", i, err)
			}
		}
		if blkidCalls != maxUnreadableProbeAttempts || statusCalls != maxUnreadableProbeAttempts {
			t.Fatalf("expected exactly %d probe attempts before caching unreadable disc, got status=%d blkid=%d",
				maxUnreadableProbeAttempts, statusCalls, blkidCalls)
		}

		seq = "51"
		for i := 0; i <= maxUnreadableProbeAttempts; i++ {
			if _, err := dm.Detect(context.Background(), ""); !errors.Is(err, ErrDiscUnreadable) {
				t.Fatalf("new sequence poll %d: got %v", i, err)
			}
		}
		if blkidCalls != 2*maxUnreadableProbeAttempts || statusCalls != blkidCalls {
			t.Fatalf("new sequence must get its own retry budget, got status=%d blkid=%d", statusCalls, blkidCalls)
		}

		// Explicit cache invalidation (e.g. clicking Rescan Disc) probes fresh.
		dm.InvalidateCache("")
		_, err := dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrDiscUnreadable) {
			t.Fatalf("expected ErrDiscUnreadable after invalidate, got %v", err)
		}
		if blkidCalls != 2*maxUnreadableProbeAttempts+1 {
			t.Fatalf("expected fresh blkid after InvalidateCache, got %d", blkidCalls)
		}
	})

	t.Run("late udev insertion after cached unreadable probes is detected without extra ioctl or blkid", func(t *testing.T) {
		seq := "55"
		udevData := map[string]string{}
		var udevCalls, statusCalls, blkidCalls int
		dm := &LinuxManager{
			globDevs:           func() []string { return []string{"/dev/sr0"} },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn: func(context.Context, string) map[string]string {
				udevCalls++
				return udevData
			},
			driveStatus: func(string) (int, error) {
				statusCalls++
				return StatusDiscOK, nil
			},
			blkidFn: func(context.Context, string) (map[string]string, error) {
				blkidCalls++
				return nil, nil
			},
		}

		// First three polls see StatusDiscOK with empty udev and empty blkid -> cached unreadable.
		for i := 0; i < maxUnreadableProbeAttempts; i++ {
			if _, err := dm.Detect(context.Background(), ""); !errors.Is(err, ErrDiscUnreadable) {
				t.Fatalf("poll %d: expected ErrDiscUnreadable, got %v", i, err)
			}
		}
		if statusCalls != maxUnreadableProbeAttempts || blkidCalls != maxUnreadableProbeAttempts {
			t.Fatalf("unexpected counts before late udev: status=%d blkid=%d", statusCalls, blkidCalls)
		}

		// Poll 4: udev finishes asynchronously and reports ID_CDROM_MEDIA=1 on the same diskseq.
		udevData = map[string]string{
			"ID_CDROM_MEDIA":    "1",
			"ID_CDROM_MEDIA_BD": "1",
			"ID_FS_LABEL":       "LATE_UDEV_DISC",
			"ID_FS_UUID":        "uuid-late",
		}
		got, err := dm.Detect(context.Background(), "")
		if err != nil || got.FSLabel != "LATE_UDEV_DISC" || got.FSUUID != "uuid-late" {
			t.Fatalf("expected late udev disc on poll 4, got props=%+v err=%v", got, err)
		}
		if statusCalls != maxUnreadableProbeAttempts || blkidCalls != maxUnreadableProbeAttempts {
			t.Fatalf("poll 4 must not issue a fourth ioctl or blkid call, got status=%d blkid=%d", statusCalls, blkidCalls)
		}
		if udevCalls != maxUnreadableProbeAttempts+1 {
			t.Fatalf("expected udev check on poll 4, got %d", udevCalls)
		}
	})

	t.Run("unlabeled DVD with monitored diskseq reads sector 16 once until diskseq changes", func(t *testing.T) {
		seq := "58"
		volSet := "S3_D1"
		var volCalls int
		dm := &LinuxManager{
			globDevs:           func() []string { return []string{"/dev/sr0"} },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			driveStatus:        func(string) (int, error) { return StatusDiscOK, nil },
			blkidFn: func(context.Context, string) (map[string]string, error) {
				return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1"}, nil
			},
			udevPropsFn: func(context.Context, string) map[string]string {
				return map[string]string{
					"ID_CDROM_MEDIA":     "1",
					"ID_CDROM_MEDIA_DVD": "1",
				}
			},
			volumeSetFn: func(string) (string, error) {
				volCalls++
				return volSet, nil
			},
		}

		for i := 0; i < 4; i++ {
			got, err := dm.Detect(context.Background(), "")
			if err != nil || !got.IsDVD || got.VolumeSet != "S3_D1" {
				t.Fatalf("poll %d failed: props=%+v err=%v", i, got, err)
			}
		}
		if volCalls != 1 {
			t.Fatalf("expected unlabeled DVD sector 16 read only once on unchanged monitored diskseq, got %d", volCalls)
		}

		// Advancing diskseq forces a fresh sector 16 read.
		seq = "59"
		volSet = "S3_D2"
		got2, err := dm.Detect(context.Background(), "")
		if err != nil || got2.VolumeSet != "S3_D2" || got2.DiskSeq != "59" {
			t.Fatalf("expected fresh read after diskseq change, got props=%+v err=%v", got2, err)
		}
		if volCalls != 2 {
			t.Fatalf("expected second sector 16 read after diskseq change, got %d", volCalls)
		}
	})

	t.Run("not-ready spin-up state is never cached", func(t *testing.T) {
		seq := "60"
		status := StatusNotReady
		var statusCalls, blkidCalls int
		dm := &LinuxManager{
			globDevs:           func() []string { return []string{"/dev/sr0"} },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn:        func(context.Context, string) map[string]string { return map[string]string{} },
			driveStatus: func(string) (int, error) {
				statusCalls++
				return status, nil
			},
			blkidFn: func(context.Context, string) (map[string]string, error) {
				blkidCalls++
				return map[string]string{
					"ID_CDROM_MEDIA":    "1",
					"ID_CDROM_MEDIA_BD": "1",
					"ID_FS_LABEL":       "SPUN_UP",
					"ID_FS_UUID":        "uuid-up",
				}, nil
			},
		}

		if _, err := dm.Detect(context.Background(), ""); !errors.Is(err, ErrDriveNotReady) {
			t.Fatalf("expected ErrDriveNotReady, got %v", err)
		}
		// Still same diskseq once drive finishes spinning up.
		status = StatusDiscOK
		got, err := dm.Detect(context.Background(), "")
		if err != nil || got.FSLabel != "SPUN_UP" {
			t.Fatalf("expected disc detection after spin-up on same diskseq, got props=%+v err=%v", got, err)
		}
		if statusCalls != 2 || blkidCalls != 1 {
			t.Fatalf("unexpected call counts: status=%d blkid=%d", statusCalls, blkidCalls)
		}
	})

	t.Run("RefreshAfterEvent invalidates cache between settle attempts", func(t *testing.T) {
		seq := "71"
		attempt := 0
		dm := &LinuxManager{
			Sleep:              func(time.Duration) {},
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn:        func(context.Context, string) map[string]string { return map[string]string{} },
			driveStatus:        func(string) (int, error) { return StatusDiscOK, nil },
			blkidFn: func(context.Context, string) (map[string]string, error) {
				attempt++
				if attempt == 1 {
					// Direct-probed entry cached under seq 71 before UUID is populated.
					return map[string]string{
						"ID_CDROM_MEDIA":    "1",
						"ID_CDROM_MEDIA_BD": "1",
						"ID_FS_LABEL":       "MOVIE",
					}, nil
				}
				return map[string]string{
					"ID_CDROM_MEDIA":    "1",
					"ID_CDROM_MEDIA_BD": "1",
					"ID_FS_LABEL":       "MOVIE",
					"ID_FS_UUID":        "uuid-same",
				}, nil
			},
		}

		fresh, err := dm.RefreshAfterEvent(context.Background(), "/dev/sr0", "70", "uuid-same")
		if err != nil {
			t.Fatalf("RefreshAfterEvent failed: %v", err)
		}
		if fresh == nil || fresh.FSUUID != "uuid-same" || fresh.DiskSeq != "71" {
			t.Fatalf("unexpected refreshed props: %+v", fresh)
		}
		if attempt != 2 {
			t.Fatalf("expected 2 fresh direct probes, got %d", attempt)
		}
	})

	t.Run("canceled context mid-probe does not poison cache", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var blkidCalls int
		dm := &LinuxManager{
			globDevs:           func() []string { return []string{"/dev/sr0"} },
			diskSeqFn:          func(string) (string, error) { return "80", nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn:        func(context.Context, string) map[string]string { return map[string]string{} },
			driveStatus:        func(string) (int, error) { return StatusDiscOK, nil },
			blkidFn: func(context.Context, string) (map[string]string, error) {
				blkidCalls++
				if blkidCalls == 1 {
					cancel()
					return nil, nil
				}
				return map[string]string{
					"ID_CDROM_MEDIA":    "1",
					"ID_CDROM_MEDIA_BD": "1",
					"ID_FS_LABEL":       "RECOVERED",
					"ID_FS_UUID":        "uuid-rec",
				}, nil
			},
		}

		if _, err := dm.Detect(ctx, ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if len(dm.probeCache) != 0 {
			t.Fatalf("expected empty cache after canceled probe, got %+v", dm.probeCache)
		}
		got, err := dm.Detect(context.Background(), "")
		if err != nil || got.FSLabel != "RECOVERED" {
			t.Fatalf("expected clean probe after canceled attempt, got props=%+v err=%v", got, err)
		}
	})
}

func TestMakeMKVBusyOnlyOnMatchingDrive(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(root, "42")
	if err := os.MkdirAll(filepath.Join(proc, "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proc, "comm"), []byte("makemkvcon\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dev := range []string{"sr0", "sr1"} {
		if err := os.WriteFile(filepath.Join(root, dev), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for fd, name := range []string{"movie.MKV", "sr1"} {
		if err := os.Symlink(filepath.Join(root, name), filepath.Join(proc, "fd", strconv.Itoa(fd))); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkMakeMKV(root, filepath.Join(root, "sr0")); err != nil {
		t.Fatalf("writer on other drive: %v", err)
	}
	if err := checkMakeMKV(root, filepath.Join(root, "sr1")); !errors.Is(err, ErrDriveBusy) || !strings.Contains(err.Error(), "movie.MKV") {
		t.Fatalf("expected busy with output name, got %v", err)
	}
}

func TestRefreshIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, oldSeq, seq, oldUUID, uuid string
		monitored, changed, event        bool
	}{
		{"missing both", "", "", "A", "B", false, true, false},
		{"missing old", "", "2", "A", "B", true, true, false},
		{"missing current", "1", "", "A", "B", true, true, false},
		{"unchanged unmonitored", "2", "2", "A", "B", false, true, false},
		{"stale udev after event", "1", "2", "A", "B", true, true, false},
		{"same UUID after reset", "1", "2", "A", "A", true, false, true},
		{"same UUID unmonitored", "2", "2", "A", "A", false, false, true},
		{"same UUID without sequences", "", "", "A", "A", false, false, false},
		{"anonymous unchanged monitored", "1", "1", "", "", true, false, false},
		{"anonymous unmonitored", "1", "1", "", "", false, true, false},
		{"anonymous missing", "", "", "", "", false, true, false},
		{"anonymous after event", "1", "2", "", "", true, true, false},
		{"placeholder UUID", "1", "2", "0000-0000", "0000-0000", true, true, false},
		{"missing new UUID", "1", "2", "A", "", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes := 0
			dm := &LinuxManager{
				Sleep:              func(time.Duration) {},
				diskSeqFn:          func(string) (string, error) { return tc.seq, nil },
				eventPollEnabledFn: func(string) bool { return tc.monitored },
				udevPropsFn: func(context.Context, string) map[string]string {
					return map[string]string{"ID_CDROM_MEDIA": "1", "ID_FS_UUID": tc.oldUUID}
				},
				driveStatus: func(string) (int, error) { return StatusDiscOK, nil },
				blkidFn: func(context.Context, string) (map[string]string, error) {
					probes++
					return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_BD": "1", "ID_FS_UUID": tc.uuid}, nil
				},
			}
			got, err := dm.RefreshAfterEvent(context.Background(), "fake", tc.oldSeq, tc.oldUUID)
			if tc.changed && !errors.Is(err, ErrDiscChanged) || !tc.changed && err != nil || (got != nil) != tc.event {
				t.Fatalf("refresh got %+v, %v, probes %d", got, err, probes)
			}
			wantSeq := tc.seq
			if !tc.monitored {
				wantSeq = ""
			}
			if got != nil && (got.FSUUID != tc.oldUUID || got.DiskSeq != wantSeq || !got.IsBluRay || got.Device != "fake") {
				t.Fatalf("mixed identity: %+v, want DiskSeq %q", got, wantSeq)
			}
			if tc.oldUUID == "A" && probes == 0 || tc.oldUUID == "" && probes != 0 {
				t.Fatalf("unexpected direct probes: %d", probes)
			}
		})
	}
}

func TestProbeGenerationChange(t *testing.T) {
	seq := "2"
	dm := &LinuxManager{
		Sleep:              func(time.Duration) {},
		diskSeqFn:          func(string) (string, error) { return seq, nil },
		eventPollEnabledFn: func(string) bool { return true },
		udevPropsFn: func(context.Context, string) map[string]string {
			return map[string]string{"ID_CDROM_MEDIA": "1", "ID_FS_UUID": "A"}
		},
		driveStatus: func(string) (int, error) { return StatusDiscOK, nil },
		blkidFn: func(context.Context, string) (map[string]string, error) {
			uuid := "B"
			if seq == "2" {
				seq = "3"
				uuid = "A"
			}
			return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_BD": "1", "ID_FS_UUID": uuid}, nil
		},
	}
	if got, err := dm.Detect(context.Background(), "fake"); !errors.Is(err, ErrDriveNotReady) || got.HasMedia || len(dm.probeCache) > 0 {
		t.Fatalf("swap during cold probe: %+v, %v, cache %+v", got, err, dm.probeCache)
	}
	seq = "2"
	if got, err := dm.RefreshAfterEvent(context.Background(), "fake", "1", "A"); !errors.Is(err, ErrDiscChanged) || got != nil || !strings.Contains(err.Error(), "A -> B") {
		t.Fatalf("expected a fresh probe after a mid-read swap: %+v, %v", got, err)
	}
}

func TestDetectCurrentUdevSequenceWithStaleUUID(t *testing.T) {
	ctx := context.Background()
	seq, uuid := "1", "A"
	probes := 0
	dm := &LinuxManager{
		diskSeqFn:          func(string) (string, error) { return seq, nil },
		eventPollEnabledFn: func(string) bool { return true },
		udevPropsFn: func(context.Context, string) map[string]string {
			return map[string]string{"DISKSEQ": seq, "ID_CDROM_MEDIA": "1", "ID_FS_UUID": "A"}
		},
		driveStatus: func(string) (int, error) { return StatusDiscOK, nil },
		blkidFn: func(context.Context, string) (map[string]string, error) {
			probes++
			return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_BD": "1", "ID_FS_UUID": uuid}, nil
		},
	}
	if got, err := dm.Detect(ctx, "fake"); err != nil || got.FSUUID != "A" {
		t.Fatal(got, err)
	}
	seq, uuid = "2", "B"
	for _, rescan := range []bool{false, true} {
		if rescan {
			dm.InvalidateCache("fake")
		}
		before := probes
		for i := 0; i < 4; i++ {
			got, err := dm.Detect(ctx, "fake")
			if err != nil || got.DiskSeq != seq || got.FSUUID != "B" || probes != before+1 {
				t.Fatalf("rescan %t, poll %d: %+v, %v, probes %d", rescan, i, got, err, probes-before)
			}
			if fresh, err := dm.RefreshAfterEvent(ctx, got.Device, got.DiskSeq, got.FSUUID); err != nil || fresh != nil {
				t.Fatalf("stable verified disc: %+v, %v", fresh, err)
			}
		}
	}
}

func TestRefreshAfterSysfsRecovery(t *testing.T) {
	ctx := context.Background()
	dm := &LinuxManager{
		diskSeqFn:          func(string) (string, error) { return "", os.ErrPermission },
		eventPollEnabledFn: func(string) bool { return true },
		udevPropsFn: func(context.Context, string) map[string]string {
			return map[string]string{"DISKSEQ": "2", "ID_CDROM_MEDIA": "1", "ID_FS_UUID": "A"}
		},
		driveStatus: func(string) (int, error) { return StatusDiscOK, nil },
		blkidFn: func(context.Context, string) (map[string]string, error) {
			return map[string]string{"ID_CDROM_MEDIA": "1", "ID_FS_UUID": "B"}, nil
		},
	}
	first, err := dm.Detect(ctx, "fake")
	if err != nil || first.FSUUID != "A" || first.DiskSeq != "" {
		t.Errorf("unexpected udev hint %+v, %v", first, err)
	}
	got, err := dm.Detect(ctx, "fake")
	if err != nil || got != first {
		t.Fatalf("cached hint %+v, %v", got, err)
	}
	dm.diskSeqFn = func(string) (string, error) { return "2", nil }
	if _, err := dm.RefreshAfterEvent(ctx, got.Device, got.DiskSeq, got.FSUUID); !errors.Is(err, ErrDiscChanged) {
		t.Fatalf("accepted stale udev identity after sysfs recovery: %v", err)
	}
}

func TestRefreshCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewLinuxManager().RefreshAfterEvent(ctx, "fake", "", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled before refresh: %v", err)
	}

	dm := &LinuxManager{
		diskSeqFn:   func(string) (string, error) { return "2", nil },
		udevPropsFn: func(context.Context, string) map[string]string { return nil },
		driveStatus: func(string) (int, error) { return StatusNotReady, nil },
	}
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := dm.RefreshAfterEvent(ctx, "fake", "1", "uuid"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) >= time.Second {
		t.Errorf("settle wait took %s, got %v", time.Since(start), err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	dm.Sleep = func(time.Duration) {}
	attempts := 0
	dm.driveStatus = func(string) (int, error) {
		attempts++
		if attempts == 16 {
			cancel()
		}
		return StatusNotReady, nil
	}
	if _, err := dm.RefreshAfterEvent(ctx, "fake", "1", "uuid"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled during final attempt: %v", err)
	}
}

func TestHasMediaEventMonitoring(t *testing.T) {
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("async media_change enabled", func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "events_async"), "media_change\n")
		if !hasMediaEventMonitoring(dir, filepath.Join(dir, "missing")) {
			t.Fatal("expected true when events_async contains media_change")
		}
	})

	t.Run("explicit per-device poll interval", func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "events"), "media_change eject_request\n")
		write(t, filepath.Join(dir, "events_poll_msecs"), "2000\n")
		if !hasMediaEventMonitoring(dir, filepath.Join(dir, "missing")) {
			t.Fatal("expected true for positive events_poll_msecs")
		}
	})

	t.Run("inherits positive global default", func(t *testing.T) {
		dir := t.TempDir()
		dfl := filepath.Join(dir, "events_dfl_poll_msecs")
		write(t, filepath.Join(dir, "events"), "media_change eject_request\n")
		write(t, filepath.Join(dir, "events_poll_msecs"), "-1\n")
		write(t, dfl, "2000\n")
		if !hasMediaEventMonitoring(dir, dfl) {
			t.Fatal("expected true when inheriting positive global default")
		}
	})

	t.Run("disabled per-device", func(t *testing.T) {
		dir := t.TempDir()
		dfl := filepath.Join(dir, "events_dfl_poll_msecs")
		write(t, filepath.Join(dir, "events"), "media_change eject_request\n")
		write(t, filepath.Join(dir, "events_poll_msecs"), "0\n")
		write(t, dfl, "2000\n")
		if hasMediaEventMonitoring(dir, dfl) {
			t.Fatal("expected false when per-device events_poll_msecs is 0")
		}
	})

	t.Run("inherits disabled global default", func(t *testing.T) {
		dir := t.TempDir()
		dfl := filepath.Join(dir, "events_dfl_poll_msecs")
		write(t, filepath.Join(dir, "events"), "media_change eject_request\n")
		write(t, filepath.Join(dir, "events_poll_msecs"), "-1\n")
		write(t, dfl, "0\n")
		if hasMediaEventMonitoring(dir, dfl) {
			t.Fatal("expected false when global default is 0")
		}
	})

	t.Run("no media_change event supported", func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "events"), "eject_request\n")
		write(t, filepath.Join(dir, "events_poll_msecs"), "2000\n")
		if hasMediaEventMonitoring(dir, filepath.Join(dir, "missing")) {
			t.Fatal("expected false when media_change is absent")
		}
	})
}

func TestDetectPlaceholderUUIDDoesNotReuseCachedVolumeSet(t *testing.T) {
	for _, label := range []string{"", "DVD_VIDEO"} {
		t.Run("label_"+label, func(t *testing.T) {
			volSet := "DISC_A_VOLSET"
			volCalls := 0
			dm := &LinuxManager{
				globDevs:           func() []string { return []string{"/dev/sr0"} },
				diskSeqFn:          func(string) (string, error) { return "", nil },
				eventPollEnabledFn: func(string) bool { return false },
				udevPropsFn: func(context.Context, string) map[string]string {
					return map[string]string{
						"ID_CDROM_MEDIA":     "1",
						"ID_CDROM_MEDIA_DVD": "1",
						"ID_FS_UUID":         "0000-0000",
						"ID_FS_LABEL":        label,
					}
				},
				driveStatus: func(string) (int, error) { return StatusDiscOK, nil },
				blkidFn: func(context.Context, string) (map[string]string, error) {
					return map[string]string{
						"ID_CDROM_MEDIA":     "1",
						"ID_CDROM_MEDIA_DVD": "1",
						"ID_FS_UUID":         "0000-0000",
						"ID_FS_LABEL":        label,
					}, nil
				},
				volumeSetFn: func(string) (string, error) {
					volCalls++
					return volSet, nil
				},
			}

			first, err := dm.Detect(context.Background(), "")
			if err != nil || first.VolumeSet != "DISC_A_VOLSET" {
				t.Fatalf("first Detect = %+v, %v", first, err)
			}
			volSet = "DISC_B_VOLSET"
			second, err := dm.Detect(context.Background(), "")
			if err != nil || second.VolumeSet != "DISC_B_VOLSET" || volCalls != 2 {
				t.Fatalf("second Detect = %+v, %v, volCalls=%d", second, err, volCalls)
			}
		})
	}
}

func TestDetectUnmonitoredSeqChangeProbesDirectly(t *testing.T) {
	seq, uuid, label, volSet := "1", "UUID-A", "DISC_A", "VOL_A"
	blkidCalls := 0
	dm := &LinuxManager{
		globDevs:           func() []string { return []string{"/dev/sr0"} },
		diskSeqFn:          func(string) (string, error) { return seq, nil },
		eventPollEnabledFn: func(string) bool { return false },
		udevPropsFn: func(context.Context, string) map[string]string {
			return map[string]string{
				"DISKSEQ":            seq,
				"ID_CDROM_MEDIA":     "1",
				"ID_CDROM_MEDIA_DVD": "1",
				"ID_FS_UUID":         "UUID-A",
				"ID_FS_LABEL":        "DISC_A",
			}
		},
		driveStatus: func(string) (int, error) { return StatusDiscOK, nil },
		blkidFn: func(context.Context, string) (map[string]string, error) {
			blkidCalls++
			return map[string]string{
				"ID_CDROM_MEDIA":     "1",
				"ID_CDROM_MEDIA_DVD": "1",
				"ID_FS_UUID":         uuid,
				"ID_FS_LABEL":        label,
			}, nil
		},
		volumeSetFn: func(string) (string, error) { return volSet, nil },
	}
	first, err := dm.Detect(context.Background(), "")
	if err != nil || first.FSUUID != "UUID-A" || first.VolumeSet != "VOL_A" {
		t.Fatalf("first Detect = %+v, %v", first, err)
	}
	// Simulate unmonitored swap where udev reports the new DISKSEQ with stale UUID/label.
	seq, uuid, label, volSet = "2", "UUID-B", "DISC_B", "VOL_B"
	second, err := dm.Detect(context.Background(), "")
	if err != nil || second.FSUUID != "UUID-B" || second.FSLabel != "DISC_B" || second.VolumeSet != "VOL_B" || blkidCalls != 1 {
		t.Fatalf("second Detect mixed discs: %+v, %v, blkidCalls=%d", second, err, blkidCalls)
	}
	third, err := dm.Detect(context.Background(), "")
	if err != nil || third.FSUUID != "UUID-B" || third.FSLabel != "DISC_B" || third.VolumeSet != "VOL_B" || blkidCalls != 2 {
		t.Fatalf("third Detect accepted stale udev: %+v, %v, blkidCalls=%d", third, err, blkidCalls)
	}
}

func TestDetectUnmonitoredEmptyProbeKeepsNegativeCacheEntry(t *testing.T) {
	seq := "1"
	empty := false
	blkidCalls := 0
	dm := &LinuxManager{
		globDevs:           func() []string { return []string{"/dev/sr0"} },
		diskSeqFn:          func(string) (string, error) { return seq, nil },
		eventPollEnabledFn: func(string) bool { return false },
		udevPropsFn: func(context.Context, string) map[string]string {
			return map[string]string{
				"DISKSEQ":            seq,
				"ID_CDROM_MEDIA":     "1",
				"ID_CDROM_MEDIA_DVD": "1",
				"ID_FS_UUID":         "UUID-A",
				"ID_FS_LABEL":        "DISC_A",
			}
		},
		driveStatus: func(string) (int, error) { return StatusDiscOK, nil },
		blkidFn: func(context.Context, string) (map[string]string, error) {
			blkidCalls++
			if empty {
				return map[string]string{}, nil
			}
			return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1", "ID_FS_UUID": "UUID-A"}, nil
		},
		volumeSetFn: func(string) (string, error) { return "VOL_A", nil },
	}
	if first, err := dm.Detect(context.Background(), ""); err != nil || first.FSUUID != "UUID-A" {
		t.Fatalf("first Detect = %+v, %v", first, err)
	}
	seq, empty = "2", true
	if got, err := dm.Detect(context.Background(), ""); !errors.Is(err, ErrDiscUnreadable) || got.HasMedia || blkidCalls != 1 {
		t.Fatalf("second Detect = %+v, %v, blkidCalls=%d", got, err, blkidCalls)
	}
	if got, err := dm.Detect(context.Background(), ""); !errors.Is(err, ErrDiscUnreadable) || got.HasMedia || blkidCalls != 2 {
		t.Fatalf("third Detect accepted stale udev: %+v, %v, blkidCalls=%d", got, err, blkidCalls)
	}
}

func TestDetectVolumeRetryAfterCooldown(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	volCalls := 0
	volErr := errors.New("transient read error")
	dm := &LinuxManager{
		now:                func() time.Time { return now },
		globDevs:           func() []string { return []string{"/dev/sr0"} },
		diskSeqFn:          func(string) (string, error) { return "5", nil },
		eventPollEnabledFn: func(string) bool { return true },
		udevPropsFn:        func(context.Context, string) map[string]string { return map[string]string{} },
		driveStatus:        func(string) (int, error) { return StatusDiscOK, nil },
		blkidFn: func(context.Context, string) (map[string]string, error) {
			return map[string]string{
				"ID_CDROM_MEDIA":     "1",
				"ID_CDROM_MEDIA_DVD": "1",
				"ID_FS_UUID":         "UUID-V",
			}, nil
		},
		volumeSetFn: func(string) (string, error) {
			volCalls++
			if volErr != nil {
				return "", volErr
			}
			return "RECOVERED_VOLSET", nil
		},
	}
	for i := 0; i < maxUnreadableProbeAttempts; i++ {
		got, err := dm.Detect(context.Background(), "")
		if err != nil || got.VolumeSet != "" {
			t.Fatalf("attempt %d: got %+v, %v", i, got, err)
		}
	}
	if volCalls != maxUnreadableProbeAttempts {
		t.Fatalf("expected %d immediate attempts, got %d", maxUnreadableProbeAttempts, volCalls)
	}
	// Within cooldown, no retry occurs.
	volErr = nil
	if got, err := dm.Detect(context.Background(), ""); err != nil || got.VolumeSet != "" || volCalls != maxUnreadableProbeAttempts {
		t.Fatalf("within cooldown: got %+v, %v, volCalls=%d", got, err, volCalls)
	}
	// After cooldown, sector read retries and recovers.
	now = now.Add(failedProbeRetryDelay)
	if got, err := dm.Detect(context.Background(), ""); err != nil || got.VolumeSet != "RECOVERED_VOLSET" || volCalls != maxUnreadableProbeAttempts+1 {
		t.Fatalf("after cooldown: got %+v, %v, volCalls=%d", got, err, volCalls)
	}
}
