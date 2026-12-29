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
	kv := parseKeyValue(raw)
	props := propsFromMap("/dev/sr1", kv)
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
	if got := parseISO9660VolumeSet(pvd); got != "S5_D2_R0" {
		t.Fatalf("got %q, want S5_D2_R0", got)
	}
	if got := parseISO9660VolumeSet(make([]byte, 2048)); got != "" {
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
	dm := &LinuxManager{}
	if err := dm.Eject(ctx, "/dev/nonexistent-sr99"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from Eject, got %v", err)
	}
}

func newTestLinuxManager(devices ...string) *LinuxManager {
	dm := &LinuxManager{
		diskSeqFn:          func(string) (string, error) { return "", os.ErrNotExist },
		eventPollEnabledFn: func(string) bool { return false },
		udevPropsFn:        func(context.Context, string) map[string]string { return nil },
		driveStatus:        func(string) (int, error) { return statusDiscOK, nil },
	}
	if devices != nil {
		dm.globDevs = func() []string { return devices }
	}
	return dm
}

func forbidDirectProbe(t *testing.T, dm *LinuxManager) {
	dm.driveStatus = func(string) (int, error) { t.Fatal("unexpected drive status probe"); return 0, nil }
	dm.blkidFn = func(context.Context, string) (map[string]string, error) {
		t.Fatal("unexpected blkid probe")
		return nil, nil
	}
}

func dvdProps(label, uuid string) map[string]string {
	return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1", "ID_FS_LABEL": label, "ID_FS_UUID": uuid}
}

func udevDVDProps(seq, label, uuid string) map[string]string {
	props := dvdProps(label, uuid)
	props["DISKSEQ"] = seq
	return props
}

func bluRayProps(label, uuid string) map[string]string {
	return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_BD": "1", "ID_FS_LABEL": label, "ID_FS_UUID": uuid}
}

func TestDetectReportsDriveStates(t *testing.T) {
	for _, tc := range []struct {
		name      string
		devices   []string
		requested string
		status    int
		want      error
		message   string
	}{
		{"auto-detect single drive tray open", []string{"/dev/sr1"}, "", statusTrayOpen, ErrTrayOpen, "optical drive tray is open (/dev/sr1)"},
		{"requested drive tray open", nil, "/dev/sr1", statusTrayOpen, ErrTrayOpen, "optical drive tray is open (/dev/sr1)"},
		{"drive not ready", []string{"/dev/sr1"}, "", statusNotReady, ErrDriveNotReady, "optical drive is not ready (/dev/sr1)"},
		{"disc ok but blkid unreadable", []string{"/dev/sr1"}, "", statusDiscOK, ErrDiscUnreadable, "disc present, but filesystem could not be read (/dev/sr1)"},
		{"closed empty drive", []string{"/dev/sr1"}, "", statusNoDisc, ErrNoDisc, "no disc detected in any optical drive"},
		{"no optical drives attached", nil, "", 0, ErrNoDisc, "no disc detected (no optical drives found)"},
		{"two drives one empty one open reports open drive", []string{"/dev/sr0", "/dev/sr1"}, "", statusTrayOpen, ErrTrayOpen, "optical drive tray is open (/dev/sr1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dm := newTestLinuxManager()
			if tc.requested == "" {
				dm.globDevs = func() []string { return tc.devices }
			}
			dm.driveStatus = func(dev string) (int, error) {
				if dev == "/dev/sr0" {
					return statusNoDisc, nil
				}
				return tc.status, nil
			}
			dm.blkidFn = func(context.Context, string) (map[string]string, error) { return nil, nil }
			_, err := dm.Detect(t.Context(), tc.requested)
			if !errors.Is(err, tc.want) || err.Error() != tc.message {
				t.Fatalf("want %q wrapping %v, got %v", tc.message, tc.want, err)
			}
		})
	}
	t.Run("two drives one open one has media succeeds", func(t *testing.T) {
		dm := newTestLinuxManager("/dev/sr0", "/dev/sr1")
		dm.diskSeqFn = func(string) (string, error) { return "42", nil }
		dm.udevPropsFn = func(_ context.Context, dev string) map[string]string {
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
		}
		dm.driveStatus = func(string) (int, error) { return statusTrayOpen, nil }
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
		dm := newTestLinuxManager()
		dm.globDevs = func() []string { t.Fatal("discovery after cancellation"); return nil }
		_, err := dm.Detect(ctx, "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestDetectProbeErrors(t *testing.T) {
	dm := newTestLinuxManager("empty", "failed")
	dm.diskSeqFn = func(string) (string, error) { return "1", nil }
	dm.eventPollEnabledFn = func(string) bool { return true }
	dm.driveStatus = func(dev string) (int, error) {
		if dev == "empty" {
			return statusTrayOpen, nil
		}
		return statusNoInfo, os.ErrPermission
	}
	for _, dev := range []string{"", "failed"} {
		_, err := dm.Detect(context.Background(), dev)
		if !errors.Is(err, os.ErrPermission) || errors.Is(err, ErrNoDisc) || !strings.Contains(err.Error(), "failed") {
			t.Errorf("requested %q: lost status error: %v", dev, err)
		}
	}
	dm.driveStatus = func(string) (int, error) { return statusNoInfo, nil }
	if _, err := dm.Detect(context.Background(), "failed"); !errors.Is(err, ErrDriveNotReady) {
		t.Errorf("unknown status: %v", err)
	}

	dir := t.TempDir()
	t.Setenv("PATH", dir)
	probes := 0
	now := time.Now()
	dm.now = func() time.Time { return now }
	dm.driveStatus = func(string) (int, error) { probes++; return statusDiscOK, nil }
	for _, tc := range []struct {
		seq, script, stderr string
		exitCode            int
		rescan              bool
	}{
		{seq: "1"},
		{seq: "2", script: "echo error >&2\nexit 2", stderr: "error\n", exitCode: 2},
		{seq: "2", script: "exit 4", exitCode: 4, rescan: true},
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
				if !errors.As(err, &exit) || exit.ExitCode() != tc.exitCode || string(exit.Stderr) != tc.stderr {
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
		dm := newTestLinuxManager()
		dm.diskSeqFn = func(string) (string, error) { return "1", nil }
		dm.eventPollEnabledFn = func(string) bool { return tc.monitored }
		dm.udevPropsFn = func(context.Context, string) map[string]string {
			return map[string]string{"DISKSEQ": "1", "ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1", "ID_FS_UUID": "dvd"}
		}
		dm.blkidFn = func(context.Context, string) (map[string]string, error) {
			return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1"}, nil
		}
		dm.volumeSetFn = func(string) (string, error) {
			calls++
			if calls == 1 {
				return "", os.ErrPermission
			}
			return tc.label, nil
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
	dm := newTestLinuxManager()
	dm.diskSeqFn = func(string) (string, error) { return "1", nil }
	dm.eventPollEnabledFn = func(string) bool { return true }
	dm.udevPropsFn = func(context.Context, string) map[string]string {
		return map[string]string{"DISKSEQ": "1", "ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1", "ID_FS_UUID": "stale"}
	}
	dm.driveStatus = func(string) (int, error) {
		calls++
		return statusDiscOK, nil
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
	dm := newTestLinuxManager()
	dm.diskSeqFn = func(string) (string, error) { return seq, nil }
	dm.eventPollEnabledFn = func(string) bool { return true }
	dm.udevPropsFn = func(context.Context, string) map[string]string {
		return map[string]string{"DISKSEQ": seq, "ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_DVD": "1"}
	}
	dm.driveStatus = func(string) (int, error) { probes++; return statusDiscOK, nil }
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
		status := statusDiscOK
		label := "SHOW_S1_D1"
		uuid := "uuid-1"
		volSet := "S1_D1_R0"

		var udevCalls, statusCalls, blkidCalls, volCalls int
		dm := newTestLinuxManager("/dev/sr0")
		dm.diskSeqFn = func(string) (string, error) { return seq, nil }
		dm.eventPollEnabledFn = func(string) bool { return true }
		dm.udevPropsFn = func(context.Context, string) map[string]string {
			udevCalls++
			return map[string]string{}
		}
		dm.driveStatus = func(string) (int, error) {
			statusCalls++
			return status, nil
		}
		dm.blkidFn = func(context.Context, string) (map[string]string, error) {
			blkidCalls++
			return dvdProps(label, uuid), nil
		}
		dm.volumeSetFn = func(string) (string, error) {
			volCalls++
			return volSet, nil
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
		status = statusTrayOpen
		_, err = dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrTrayOpen) {
			t.Fatalf("expected ErrTrayOpen after eject, got %v", err)
		}
		if statusCalls != 2 || blkidCalls != 1 {
			t.Fatalf("expected status check without blkid on open tray, got status=%d blkid=%d", statusCalls, blkidCalls)
		}

		// Inserting a new disc bumps diskseq again -> probes new disc once.
		seq = "39"
		status = statusDiscOK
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

	for _, tc := range []struct {
		name, seq string
		err       error
	}{
		{"direct A-to-B swap without diskseq or udev is always detected", "", os.ErrNotExist},
		{"direct A-to-B swap without udev when kernel event polling disabled is always detected", "37", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			label, uuid := "DISC_A", "uuid-a"
			dm := newTestLinuxManager("/dev/sr0")
			dm.diskSeqFn = func(string) (string, error) { return tc.seq, tc.err }
			dm.blkidFn = func(context.Context, string) (map[string]string, error) { return bluRayProps(label, uuid), nil }
			gotA, err := dm.Detect(t.Context(), "")
			if err != nil || gotA.FSLabel != "DISC_A" || gotA.FSUUID != "uuid-a" {
				t.Fatalf("expected DISC_A, got props=%+v err=%v", gotA, err)
			}
			// No open tray or change in diskseq between polls.
			label, uuid = "DISC_B", "uuid-b"
			gotB, err := dm.Detect(t.Context(), "")
			if err != nil || gotB.FSLabel != "DISC_B" || gotB.FSUUID != "uuid-b" {
				t.Fatalf("expected DISC_B after direct swap, got props=%+v err=%v", gotB, err)
			}
		})
	}
	t.Run("delayed udev removal under stable new diskseq is detected", func(t *testing.T) {
		seq := "37"
		udevData := udevDVDProps(seq, "DISC_A", "uuid-a")
		status := statusDiscOK
		var volCalls int
		dm := newTestLinuxManager("/dev/sr0")
		dm.diskSeqFn = func(string) (string, error) { return seq, nil }
		dm.eventPollEnabledFn = func(string) bool { return true }
		dm.udevPropsFn = func(context.Context, string) map[string]string { return udevData }
		dm.driveStatus = func(string) (int, error) { return status, nil }
		dm.blkidFn = func(context.Context, string) (map[string]string, error) {
			return dvdProps("DISC_A", "uuid-a"), nil
		}
		dm.volumeSetFn = func(string) (string, error) {
			volCalls++
			if status != statusDiscOK {
				return "", os.ErrNotExist
			}
			return "S1_D1", nil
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
		status = statusTrayOpen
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

	t.Run("udev host mode without kernel polling skips repeated DVD sector reads", func(t *testing.T) {
		var udevCalls, volCalls int
		dm := newTestLinuxManager("/dev/sr0")
		dm.udevPropsFn = func(context.Context, string) map[string]string {
			udevCalls++
			return dvdProps("HOST_DVD", "uuid-host")
		}
		dm.volumeSetFn = func(string) (string, error) {
			volCalls++
			return "S2_D1", nil
		}
		forbidDirectProbe(t, dm)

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
		dm := newTestLinuxManager("/dev/sr0")
		dm.diskSeqFn = func(string) (string, error) { return seq, nil }
		dm.eventPollEnabledFn = func(string) bool { return true }
		dm.driveStatus = func(string) (int, error) {
			statusCalls++
			return statusDiscOK, nil
		}
		dm.blkidFn = func(context.Context, string) (map[string]string, error) {
			blkidCalls++
			return nil, nil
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
		dm := newTestLinuxManager("/dev/sr0")
		dm.diskSeqFn = func(string) (string, error) { return seq, nil }
		dm.eventPollEnabledFn = func(string) bool { return true }
		dm.udevPropsFn = func(context.Context, string) map[string]string {
			udevCalls++
			return udevData
		}
		dm.driveStatus = func(string) (int, error) {
			statusCalls++
			return statusDiscOK, nil
		}
		dm.blkidFn = func(context.Context, string) (map[string]string, error) {
			blkidCalls++
			return nil, nil
		}

		// First three polls see statusDiscOK with empty udev and empty blkid -> cached unreadable.
		for i := 0; i < maxUnreadableProbeAttempts; i++ {
			if _, err := dm.Detect(context.Background(), ""); !errors.Is(err, ErrDiscUnreadable) {
				t.Fatalf("poll %d: expected ErrDiscUnreadable, got %v", i, err)
			}
		}
		if statusCalls != maxUnreadableProbeAttempts || blkidCalls != maxUnreadableProbeAttempts {
			t.Fatalf("unexpected counts before late udev: status=%d blkid=%d", statusCalls, blkidCalls)
		}

		// Poll 4: udev finishes asynchronously and reports ID_CDROM_MEDIA=1 on the same diskseq.
		udevData = bluRayProps("LATE_UDEV_DISC", "uuid-late")
		got, err := dm.Detect(context.Background(), "")
		if err != nil || got.FSLabel != "LATE_UDEV_DISC" || got.FSUUID != "uuid-late" {
			t.Fatalf("expected late udev disc on poll 4, got props=%+v err=%v", got, err)
		}
		if statusCalls != maxUnreadableProbeAttempts || blkidCalls != maxUnreadableProbeAttempts {
			t.Fatalf("poll 4 must not issue a fourth ioctl or blkid call, got status=%d blkid=%d", statusCalls, blkidCalls)
		}
		if udevCalls != 2*maxUnreadableProbeAttempts+1 {
			t.Fatalf("expected udev checks around each empty probe and once on poll 4, got %d", udevCalls)
		}
	})

	t.Run("not-ready spin-up state is never cached", func(t *testing.T) {
		seq := "60"
		status := statusNotReady
		var statusCalls, blkidCalls int
		dm := newTestLinuxManager("/dev/sr0")
		dm.diskSeqFn = func(string) (string, error) { return seq, nil }
		dm.eventPollEnabledFn = func(string) bool { return true }
		dm.driveStatus = func(string) (int, error) {
			statusCalls++
			return status, nil
		}
		dm.blkidFn = func(context.Context, string) (map[string]string, error) {
			blkidCalls++
			return bluRayProps("SPUN_UP", "uuid-up"), nil
		}

		if _, err := dm.Detect(context.Background(), ""); !errors.Is(err, ErrDriveNotReady) {
			t.Fatalf("expected ErrDriveNotReady, got %v", err)
		}
		// Still same diskseq once drive finishes spinning up.
		status = statusDiscOK
		got, err := dm.Detect(context.Background(), "")
		if err != nil || got.FSLabel != "SPUN_UP" {
			t.Fatalf("expected disc detection after spin-up on same diskseq, got props=%+v err=%v", got, err)
		}
		if statusCalls != 2 || blkidCalls != 1 {
			t.Fatalf("unexpected call counts: status=%d blkid=%d", statusCalls, blkidCalls)
		}
	})

	t.Run("RefreshAfterEvent clears stale cache and retries missing UUID", func(t *testing.T) {
		attempt := 0
		dm := newTestLinuxManager()
		dm.sleep = func(time.Duration) {}
		dm.diskSeqFn = func(string) (string, error) { return "71", nil }
		dm.eventPollEnabledFn = func(string) bool { return true }
		dm.blkidFn = func(context.Context, string) (map[string]string, error) {
			attempt++
			if attempt == 1 {
				return map[string]string{
					"ID_CDROM_MEDIA":    "1",
					"ID_CDROM_MEDIA_BD": "1",
					"ID_FS_LABEL":       "MOVIE",
				}, nil
			}
			return bluRayProps("MOVIE", "uuid-same"), nil
		}
		dm.probeCache = map[string]probeCacheEntry{"/dev/sr0": {diskSeq: "70", monitored: true}}

		fresh, err := dm.RefreshAfterEvent(context.Background(), "/dev/sr0", "70", "uuid-same")
		if err != nil {
			t.Fatalf("RefreshAfterEvent failed: %v", err)
		}
		if fresh == nil || fresh.FSUUID != "uuid-same" || fresh.DiskSeq != "71" {
			t.Fatalf("unexpected refreshed props: %+v", fresh)
		}
		if _, ok := dm.probeCache["/dev/sr0"]; ok {
			t.Fatal("stale probe survived drive event")
		}
		if attempt != 2 {
			t.Fatalf("expected 2 fresh direct probes, got %d", attempt)
		}
	})

	t.Run("canceled context mid-probe does not poison cache", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var blkidCalls int
		dm := newTestLinuxManager("/dev/sr0")
		dm.diskSeqFn = func(string) (string, error) { return "80", nil }
		dm.eventPollEnabledFn = func(string) bool { return true }
		dm.blkidFn = func(context.Context, string) (map[string]string, error) {
			blkidCalls++
			if blkidCalls == 1 {
				cancel()
				return nil, nil
			}
			return bluRayProps("RECOVERED", "uuid-rec"), nil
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
			dm := newTestLinuxManager()
			dm.sleep = func(time.Duration) {}
			dm.diskSeqFn = func(string) (string, error) { return tc.seq, nil }
			dm.eventPollEnabledFn = func(string) bool { return tc.monitored }
			dm.udevPropsFn = func(context.Context, string) map[string]string {
				return map[string]string{"ID_CDROM_MEDIA": "1", "ID_FS_UUID": tc.oldUUID}
			}
			dm.blkidFn = func(context.Context, string) (map[string]string, error) {
				probes++
				return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_BD": "1", "ID_FS_UUID": tc.uuid}, nil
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
	dm := newTestLinuxManager()
	dm.sleep = func(time.Duration) {}
	dm.diskSeqFn = func(string) (string, error) { return seq, nil }
	dm.eventPollEnabledFn = func(string) bool { return true }
	dm.udevPropsFn = func(context.Context, string) map[string]string {
		return map[string]string{"ID_CDROM_MEDIA": "1", "ID_FS_UUID": "A"}
	}
	dm.blkidFn = func(context.Context, string) (map[string]string, error) {
		uuid := "B"
		if seq == "2" {
			seq = "3"
			uuid = "A"
		}
		return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_BD": "1", "ID_FS_UUID": uuid}, nil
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
	dm := newTestLinuxManager()
	dm.diskSeqFn = func(string) (string, error) { return seq, nil }
	dm.eventPollEnabledFn = func(string) bool { return true }
	dm.udevPropsFn = func(context.Context, string) map[string]string {
		return map[string]string{"DISKSEQ": seq, "ID_CDROM_MEDIA": "1", "ID_FS_UUID": "A"}
	}
	dm.blkidFn = func(context.Context, string) (map[string]string, error) {
		probes++
		return map[string]string{"ID_CDROM_MEDIA": "1", "ID_CDROM_MEDIA_BD": "1", "ID_FS_UUID": uuid}, nil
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
	dm := newTestLinuxManager()
	dm.diskSeqFn = func(string) (string, error) { return "", os.ErrPermission }
	dm.eventPollEnabledFn = func(string) bool { return true }
	dm.udevPropsFn = func(context.Context, string) map[string]string {
		return map[string]string{"DISKSEQ": "2", "ID_CDROM_MEDIA": "1", "ID_FS_UUID": "A"}
	}
	dm.blkidFn = func(context.Context, string) (map[string]string, error) {
		return map[string]string{"ID_CDROM_MEDIA": "1", "ID_FS_UUID": "B"}, nil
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
	if _, err := (&LinuxManager{}).RefreshAfterEvent(ctx, "fake", "", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled before refresh: %v", err)
	}

	dm := newTestLinuxManager()
	dm.diskSeqFn = func(string) (string, error) { return "2", nil }
	dm.driveStatus = func(string) (int, error) { return statusNotReady, nil }
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := dm.RefreshAfterEvent(ctx, "fake", "1", "uuid"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) >= time.Second {
		t.Errorf("settle wait took %s, got %v", time.Since(start), err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	dm.sleep = func(time.Duration) {}
	attempts := 0
	dm.driveStatus = func(string) (int, error) {
		attempts++
		if attempts == 16 {
			cancel()
		}
		return statusNotReady, nil
	}
	if _, err := dm.RefreshAfterEvent(ctx, "fake", "1", "uuid"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled during final attempt: %v", err)
	}
}

func TestHasMediaEventMonitoring(t *testing.T) {
	const events = "media_change eject_request\n"
	for _, tc := range []struct {
		name  string
		files map[string]string
		dfl   string
		want  bool
	}{
		{"async media_change enabled", map[string]string{"events_async": "media_change\n"}, "", true},
		{"explicit per-device poll interval", map[string]string{"events": events, "events_poll_msecs": "2000\n"}, "", true},
		{"inherits positive global default", map[string]string{"events": events, "events_poll_msecs": "-1\n"}, "2000\n", true},
		{"disabled per-device", map[string]string{"events": events, "events_poll_msecs": "0\n"}, "2000\n", false},
		{"inherits disabled global default", map[string]string{"events": events, "events_poll_msecs": "-1\n"}, "0\n", false},
		{"no media_change event supported", map[string]string{"events": "eject_request\n", "events_poll_msecs": "2000\n"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.dfl != "" {
				tc.files["events_dfl_poll_msecs"] = tc.dfl
			}
			for name, content := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := hasMediaEventMonitoring(dir, filepath.Join(dir, "events_dfl_poll_msecs")); got != tc.want {
				t.Fatalf("got %t, want %t", got, tc.want)
			}
		})
	}
}

func TestDetectPlaceholderUUIDDoesNotReuseCachedVolumeSet(t *testing.T) {
	for _, label := range []string{"", "DVD_VIDEO"} {
		t.Run("label_"+label, func(t *testing.T) {
			volSet := "DISC_A_VOLSET"
			volCalls := 0
			dm := newTestLinuxManager("/dev/sr0")
			dm.diskSeqFn = func(string) (string, error) { return "", nil }
			dm.udevPropsFn = func(context.Context, string) map[string]string {
				return dvdProps(label, "0000-0000")
			}
			dm.volumeSetFn = func(string) (string, error) {
				volCalls++
				return volSet, nil
			}
			forbidDirectProbe(t, dm)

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
	dm := newTestLinuxManager("/dev/sr0")
	dm.diskSeqFn = func(string) (string, error) { return seq, nil }
	dm.udevPropsFn = func(context.Context, string) map[string]string {
		return udevDVDProps(seq, "DISC_A", "UUID-A")
	}
	dm.blkidFn = func(context.Context, string) (map[string]string, error) {
		blkidCalls++
		return dvdProps(label, uuid), nil
	}
	dm.volumeSetFn = func(string) (string, error) { return volSet, nil }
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

	blkidCalls := 0
	dm := newTestLinuxManager("/dev/sr0")
	dm.diskSeqFn = func(string) (string, error) { return seq, nil }
	dm.udevPropsFn = func(context.Context, string) map[string]string {
		return udevDVDProps(seq, "DISC_A", "UUID-A")
	}
	dm.blkidFn = func(context.Context, string) (map[string]string, error) {
		blkidCalls++
		return map[string]string{}, nil
	}
	dm.volumeSetFn = func(string) (string, error) { return "VOL_A", nil }
	if first, err := dm.Detect(context.Background(), ""); err != nil || first.FSUUID != "UUID-A" {
		t.Fatalf("first Detect = %+v, %v", first, err)
	}
	seq = "2"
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
	dm := newTestLinuxManager("/dev/sr0")
	dm.now = func() time.Time { return now }
	dm.diskSeqFn = func(string) (string, error) { return "5", nil }
	dm.eventPollEnabledFn = func(string) bool { return true }
	dm.blkidFn = func(context.Context, string) (map[string]string, error) {
		return map[string]string{
			"ID_CDROM_MEDIA":     "1",
			"ID_CDROM_MEDIA_DVD": "1",
			"ID_FS_UUID":         "UUID-V",
		}, nil
	}
	dm.volumeSetFn = func(string) (string, error) {
		volCalls++
		if volErr != nil {
			return "", volErr
		}
		return "RECOVERED_VOLSET", nil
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

func TestSilentBlkidMissRejectsStaleIdentity(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "blkid"), []byte("#!/bin/sh\nexit 2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	uuid := "stale"
	probes := 0
	dm := &LinuxManager{
		diskSeqFn:          func(string) (string, error) { return "2", nil },
		eventPollEnabledFn: func(string) bool { return true },
		driveStatus:        func(string) (int, error) { probes++; return statusDiscOK, nil },
		udevPropsFn: func(context.Context, string) map[string]string {
			return map[string]string{"ID_CDROM_MEDIA": "1", "ID_FS_UUID": uuid, "DISKSEQ": "2"}
		},
	}
	dm.blkidFn = func(ctx context.Context, dev string) (map[string]string, error) {
		info, err := blkidProps(ctx, dev)
		uuid = "during"
		return info, err
	}
	for i, hint := range []string{"stale", "during", "", "stale", "during"} {
		uuid = hint
		if got, err := dm.Detect(t.Context(), "drive"); !errors.Is(err, ErrDiscUnreadable) || got.HasMedia {
			t.Fatalf("poll %d: %+v, %v", i, got, err)
		}
	}
	uuid = "late"
	if got, err := dm.Detect(t.Context(), "drive"); err != nil || got.FSUUID != uuid || probes != maxUnreadableProbeAttempts {
		t.Fatalf("late update: %+v, %v, probes %d", got, err, probes)
	}
	for _, uuid = range []string{"stale", "during"} {
		if got, err := dm.Detect(t.Context(), "drive"); !errors.Is(err, ErrDiscUnreadable) || got.HasMedia || probes != maxUnreadableProbeAttempts {
			t.Fatalf("replayed %q: %+v, %v, probes %d", uuid, got, err, probes)
		}
	}
}

func TestMonitoredPlaceholderRequiresDirectProbe(t *testing.T) {
	probes, reads := 0, 0
	dm := &LinuxManager{
		diskSeqFn:          func(string) (string, error) { return "2", nil },
		eventPollEnabledFn: func(string) bool { return true },
		driveStatus:        func(string) (int, error) { probes++; return statusDiscOK, nil },
		udevPropsFn: func(context.Context, string) map[string]string {
			return map[string]string{"ID_CDROM_MEDIA": "1", "ID_FS_UUID": "0000-0000", "ID_CDROM_MEDIA_DVD": "1"}
		},
		blkidFn:     func(context.Context, string) (map[string]string, error) { return nil, nil },
		volumeSetFn: func(string) (string, error) { reads++; return "", nil },
	}
	for range 8 {
		if got, err := dm.Detect(t.Context(), "drive"); !errors.Is(err, ErrDiscUnreadable) || got.HasMedia {
			t.Errorf("accepted placeholder: %+v, %v", got, err)
		}
	}
	t.Logf("8 polls: %d direct probes, %d volume reads", probes, reads)
	if probes != maxUnreadableProbeAttempts || reads != probes {
		t.Fatalf("probes=%d reads=%d", probes, reads)
	}
}

func TestRefreshPollingLossKeepsDVDMetadata(t *testing.T) {
	polls := 0
	dm := &LinuxManager{
		diskSeqFn:          func(string) (string, error) { return "2", nil },
		eventPollEnabledFn: func(string) bool { polls++; return polls == 2 },
		driveStatus:        func(string) (int, error) { return statusDiscOK, nil },
		udevPropsFn: func(context.Context, string) map[string]string {
			return map[string]string{"ID_CDROM_MEDIA": "1", "ID_FS_UUID": "abc", "ID_CDROM_MEDIA_DVD": "1"}
		},
		blkidFn: func(context.Context, string) (map[string]string, error) {
			return map[string]string{"ID_CDROM_MEDIA": "1", "ID_FS_UUID": "abc"}, nil
		},
		volumeSetFn: func(string) (string, error) { return "S2_D3", nil },
	}
	got, err := dm.RefreshAfterEvent(t.Context(), "drive", "2", "abc")
	if err != nil || got == nil || !got.IsDVD || got.VolumeSet != "S2_D3" || got.DiskSeq != "" {
		t.Fatalf("lost DVD metadata: %+v, %v", got, err)
	}
}

func TestCancelledProbePreservesCache(t *testing.T) {
	for _, at := range []string{"udev", "blkid"} {
		t.Run(at, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dm := &LinuxManager{
				diskSeqFn:          func(string) (string, error) { return "2", nil },
				eventPollEnabledFn: func(string) bool { return true },
				driveStatus: func(string) (int, error) {
					if ctx.Err() != nil {
						t.Error("drive woken after cancellation")
					}
					return statusDiscOK, nil
				},
				udevPropsFn: func(context.Context, string) map[string]string {
					if at == "udev" {
						cancel()
					}
					return nil
				},
				blkidFn: func(context.Context, string) (map[string]string, error) { cancel(); return nil, ctx.Err() },
			}
			dm.setCachedProbeIfGen("drive", 0, probeCacheEntry{diskSeq: "2", monitored: true, unreadableAttempts: 1})
			if _, err := dm.Detect(ctx, "drive"); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if e, ok, gen := dm.getCachedProbe("drive"); !ok || gen != 0 || e.unreadableAttempts != 1 {
				t.Fatalf("cancelled probe disturbed cache: %+v gen=%d", e, gen)
			}
		})
	}
}
