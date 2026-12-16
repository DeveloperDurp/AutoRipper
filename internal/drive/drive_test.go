package drive

import (
	"context"
	"errors"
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
