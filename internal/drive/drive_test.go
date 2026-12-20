package drive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	noBlkid := func(_ context.Context, _ string, info map[string]string) map[string]string { return info }

	t.Run("auto-detect single drive tray open", func(t *testing.T) {
		dm := &LinuxManager{
			globDevs:    func() ([]string, error) { return []string{"/dev/sr1"}, nil },
			udevPropsFn: noUdev,
			driveStatus: func(string) (int, error) { return StatusTrayOpen, nil },
			blkidFn:     noBlkid,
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
			blkidFn:     noBlkid,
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
			globDevs:    func() ([]string, error) { return []string{"/dev/sr1"}, nil },
			udevPropsFn: noUdev,
			driveStatus: func(string) (int, error) { return StatusNotReady, nil },
			blkidFn:     noBlkid,
		}
		_, err := dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrDriveNotReady) {
			t.Fatalf("expected ErrDriveNotReady, got %v", err)
		}
	})

	t.Run("disc ok but blkid unreadable", func(t *testing.T) {
		dm := &LinuxManager{
			globDevs:    func() ([]string, error) { return []string{"/dev/sr1"}, nil },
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
			globDevs:    func() ([]string, error) { return []string{"/dev/sr1"}, nil },
			udevPropsFn: noUdev,
			driveStatus: func(string) (int, error) { return StatusNoDisc, nil },
			blkidFn:     noBlkid,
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
			globDevs: func() ([]string, error) { return nil, nil },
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
			globDevs:    func() ([]string, error) { return []string{"/dev/sr0", "/dev/sr1"}, nil },
			udevPropsFn: noUdev,
			driveStatus: func(dev string) (int, error) {
				if dev == "/dev/sr1" {
					return StatusTrayOpen, nil
				}
				return StatusNoDisc, nil
			},
			blkidFn: noBlkid,
		}
		_, err := dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrTrayOpen) || !strings.Contains(err.Error(), "/dev/sr1") || strings.Contains(err.Error(), "/dev/sr0") {
			t.Fatalf("expected ErrTrayOpen naming only /dev/sr1, got %v", err)
		}
	})

	t.Run("two drives one open one has media succeeds", func(t *testing.T) {
		dm := &LinuxManager{
			globDevs: func() ([]string, error) { return []string{"/dev/sr0", "/dev/sr1"}, nil },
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
			blkidFn:     noBlkid,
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
			globDevs: func() ([]string, error) { return []string{"/dev/sr1"}, nil },
		}
		_, err := dm.Detect(ctx, "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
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
			globDevs:           func() ([]string, error) { return []string{"/dev/sr0"}, nil },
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
			blkidFn: func(_ context.Context, _ string, info map[string]string) map[string]string {
				blkidCalls++
				return map[string]string{
					"ID_CDROM_MEDIA":     "1",
					"ID_CDROM_MEDIA_DVD": "1",
					"ID_FS_LABEL":        label,
					"ID_FS_UUID":         uuid,
				}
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
			globDevs:           func() ([]string, error) { return []string{"/dev/sr0"}, nil },
			diskSeqFn:          func(string) (string, error) { return "", os.ErrNotExist },
			eventPollEnabledFn: func(string) bool { return false },
			udevPropsFn:        func(context.Context, string) map[string]string { return map[string]string{} },
			driveStatus:        func(string) (int, error) { return StatusDiscOK, nil },
			blkidFn: func(_ context.Context, _ string, _ map[string]string) map[string]string {
				return map[string]string{
					"ID_CDROM_MEDIA":    "1",
					"ID_CDROM_MEDIA_BD": "1",
					"ID_FS_LABEL":       label,
					"ID_FS_UUID":        uuid,
				}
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
			globDevs:           func() ([]string, error) { return []string{"/dev/sr0"}, nil },
			diskSeqFn:          func(string) (string, error) { return "37", nil },
			eventPollEnabledFn: func(string) bool { return false },
			udevPropsFn:        func(context.Context, string) map[string]string { return map[string]string{} },
			driveStatus:        func(string) (int, error) { return StatusDiscOK, nil },
			blkidFn: func(_ context.Context, _ string, _ map[string]string) map[string]string {
				return map[string]string{
					"ID_CDROM_MEDIA":    "1",
					"ID_CDROM_MEDIA_BD": "1",
					"ID_FS_LABEL":       label,
					"ID_FS_UUID":        uuid,
				}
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
			"ID_CDROM_MEDIA":     "1",
			"ID_CDROM_MEDIA_DVD": "1",
			"ID_FS_LABEL":        "DISC_A",
			"ID_FS_UUID":         "uuid-a",
		}
		status := StatusDiscOK
		var volCalls int
		dm := &LinuxManager{
			globDevs:           func() ([]string, error) { return []string{"/dev/sr0"}, nil },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn:        func(context.Context, string) map[string]string { return udevData },
			driveStatus:        func(string) (int, error) { return status, nil },
			volumeSetFn: func(string) (string, error) {
				volCalls++
				if status != StatusDiscOK {
					return "", os.ErrNotExist
				}
				return "S1_D1", nil
			},
		}

		// Initial detection caches udev-backed DISC_A at diskseq 37.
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
		_, _ = dm.Detect(context.Background(), "") // Sees stale udev under seq 38.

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
			"ID_CDROM_MEDIA":     "1",
			"ID_CDROM_MEDIA_DVD": "1",
			"ID_FS_LABEL":        "DISC_A",
			"ID_FS_UUID":         "uuid-a",
		}
		volSet := "S1_D1"
		var volCalls int
		dm := &LinuxManager{
			globDevs:           func() ([]string, error) { return []string{"/dev/sr0"}, nil },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn:        func(context.Context, string) map[string]string { return udevData },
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
		volSet = "S1_D2"
		_, _ = dm.Detect(context.Background(), "") // Sees stale udev under seq 38.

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
			globDevs:           func() ([]string, error) { return []string{"/dev/sr0"}, nil },
			diskSeqFn:          func(string) (string, error) { return "", os.ErrNotExist },
			eventPollEnabledFn: func(string) bool { return false },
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
			globDevs:           func() ([]string, error) { return []string{"/dev/sr0"}, nil },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn:        func(context.Context, string) map[string]string { return map[string]string{} },
			driveStatus: func(string) (int, error) {
				statusCalls++
				return StatusDiscOK, nil
			},
			blkidFn: func(_ context.Context, _ string, info map[string]string) map[string]string {
				blkidCalls++
				return info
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

		// Explicit cache invalidation (e.g. clicking Rescan Disc) probes fresh.
		dm.InvalidateCache("")
		_, err := dm.Detect(context.Background(), "")
		if !errors.Is(err, ErrDiscUnreadable) {
			t.Fatalf("expected ErrDiscUnreadable after invalidate, got %v", err)
		}
		if blkidCalls != maxUnreadableProbeAttempts+1 {
			t.Fatalf("expected fresh blkid after InvalidateCache, got %d", blkidCalls)
		}
	})

	t.Run("late udev insertion after cached unreadable probes is detected without extra ioctl or blkid", func(t *testing.T) {
		seq := "55"
		udevData := map[string]string{}
		var udevCalls, statusCalls, blkidCalls int
		dm := &LinuxManager{
			globDevs:           func() ([]string, error) { return []string{"/dev/sr0"}, nil },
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
			blkidFn: func(_ context.Context, _ string, info map[string]string) map[string]string {
				blkidCalls++
				return info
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
			globDevs:           func() ([]string, error) { return []string{"/dev/sr0"}, nil },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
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
			globDevs:           func() ([]string, error) { return []string{"/dev/sr0"}, nil },
			diskSeqFn:          func(string) (string, error) { return seq, nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn:        func(context.Context, string) map[string]string { return map[string]string{} },
			driveStatus: func(string) (int, error) {
				statusCalls++
				return status, nil
			},
			blkidFn: func(_ context.Context, _ string, _ map[string]string) map[string]string {
				blkidCalls++
				return map[string]string{
					"ID_CDROM_MEDIA":    "1",
					"ID_CDROM_MEDIA_BD": "1",
					"ID_FS_LABEL":       "SPUN_UP",
					"ID_FS_UUID":        "uuid-up",
				}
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
			blkidFn: func(_ context.Context, _ string, _ map[string]string) map[string]string {
				attempt++
				if attempt == 1 {
					// Direct-probed entry cached under seq 71 before UUID is populated.
					return map[string]string{
						"ID_CDROM_MEDIA":    "1",
						"ID_CDROM_MEDIA_BD": "1",
						"ID_FS_LABEL":       "MOVIE",
					}
				}
				return map[string]string{
					"ID_CDROM_MEDIA":    "1",
					"ID_CDROM_MEDIA_BD": "1",
					"ID_FS_LABEL":       "MOVIE",
					"ID_FS_UUID":        "uuid-same",
				}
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
			globDevs:           func() ([]string, error) { return []string{"/dev/sr0"}, nil },
			diskSeqFn:          func(string) (string, error) { return "80", nil },
			eventPollEnabledFn: func(string) bool { return true },
			udevPropsFn:        func(context.Context, string) map[string]string { return map[string]string{} },
			driveStatus:        func(string) (int, error) { return StatusDiscOK, nil },
			blkidFn: func(callCtx context.Context, _ string, info map[string]string) map[string]string {
				blkidCalls++
				if blkidCalls == 1 {
					cancel()
					return info
				}
				return map[string]string{
					"ID_CDROM_MEDIA":    "1",
					"ID_CDROM_MEDIA_BD": "1",
					"ID_FS_LABEL":       "RECOVERED",
					"ID_FS_UUID":        "uuid-rec",
				}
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
