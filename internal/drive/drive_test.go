package drive

import (
	"context"
	"errors"
	"strings"
	"testing"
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
