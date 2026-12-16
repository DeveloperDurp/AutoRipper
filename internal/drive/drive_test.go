package drive

import (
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
