package dvd

import (
	"encoding/binary"
	"testing"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestDecodeDVDTimeTicks(t *testing.T) {
	// 00:01:02.15 @ 30fps (bits 7:6 = 0b11) -> 62*90000 + 15*3000 = 5625000 ticks
	ntsc := []byte{0x00, 0x01, 0x02, 0xC0 | 0x15}
	if got := DecodeDVDTimeTicks(ntsc); got != 5625000 {
		t.Fatalf("NTSC ticks = %d, want 5625000", got)
	}
	// 00:00:10.10 @ 25fps (bits 7:6 = 0b01) -> 10*90000 + 10*3600 = 936000 ticks
	pal := []byte{0x00, 0x00, 0x10, 0x40 | 0x10}
	if got := DecodeDVDTimeTicks(pal); got != 936000 {
		t.Fatalf("PAL ticks = %d, want 936000", got)
	}
}

func TestLayoutPlayAllAndAliases(t *testing.T) {
	titles := []model.Title{
		{Number: 1, Seconds: 1309, Chapters: 4, Parts: []uint64{100, 200}, CellSig: "vts01:0-100,101-200"},
		{Number: 5, Seconds: 1309, Chapters: 4, Parts: []uint64{100, 200}, CellSig: "vts01:0-100,101-200"}, // Same physical cells -> alias of 1
		{Number: 2, Seconds: 1300, Chapters: 4, Parts: []uint64{300, 400}, CellSig: "vts01:201-300,301-400"},
		{Number: 4, Seconds: 2609, Chapters: 8, Parts: []uint64{100, 200, 300, 400}, CellSig: "vts01:0-100,101-200,201-300,301-400"}, // Play All
		{Number: 6, Seconds: 1298, Chapters: 4, Parts: []uint64{500, 600}, CellSig: "vts01:500-550,551-600"},
		{Number: 9, Seconds: 1298, Chapters: 4, Parts: []uint64{600, 500}, CellSig: "vts01:600-650,651-700"}, // Same runtime, different chapters!
	}
	res := Layout(titles)
	if res.PlayAll == nil || res.PlayAll.Number != 4 {
		t.Fatalf("expected PlayAll #4, got %+v", res.PlayAll)
	}
	if len(res.Order) != 2 || res.Order[0].Number != 1 || res.Order[1].Number != 2 {
		t.Fatalf("unexpected order: %+v", res.Order)
	}
	aliasKey := AliasKey(titles[0])
	if len(res.Aliases[aliasKey]) != 2 {
		t.Fatalf("expected title 1/5 alias pair for %q, got %+v", aliasKey, res.Aliases)
	}
	// Titles 6 and 9 have identical runtime but different chapter splits, so must stay separate.
	found6, found9 := false, false
	for _, u := range res.Unique {
		if u.Number == 6 {
			found6 = true
		}
		if u.Number == 9 {
			found9 = true
		}
	}
	if !found6 || !found9 {
		t.Fatalf("equal-runtime titles with distinct chapters were wrongly merged")
	}
}

func TestLayoutDoesNotAliasEqualTimingsWithDifferentPhysicalCells(t *testing.T) {
	titles := []model.Title{
		{Number: 1, Seconds: 1300, Chapters: 2, Parts: []uint64{100, 200}, CellSig: "vts01:0-100,101-200"},
		{Number: 5, Seconds: 1300, Chapters: 2, Parts: []uint64{100, 200}, CellSig: "vts02:0-100,101-200"}, // Different VTS/cells!
		{Number: 7, Seconds: 1300, Chapters: 2, Parts: []uint64{100, 200}},                                 // No physical cell proof
	}
	res := Layout(titles)
	if len(res.Unique) != 3 {
		t.Fatalf("expected all 3 distinct physical titles to remain separate, got %+v", res.Unique)
	}
	for _, u := range res.Unique {
		if len(u.Aliases) != 1 || u.Aliases[0] != u.Number {
			t.Fatalf("title #%d should not have cross-title aliases: %+v", u.Number, u.Aliases)
		}
	}
}

func TestParseTitlesSyntheticIFO(t *testing.T) {
	// Build minimal valid VIDEO_TS.IFO (2 sectors) + VTS_01_0.IFO (3 sectors) with 1 title, 2 chapters.
	vmg := make([]byte, 2*sectorSize)
	copy(vmg[0:12], "DVDVIDEO-VMG")
	binary.BigEndian.PutUint32(vmg[0xC4:0xC8], 1) // TT_SRPT at sector 1
	ttOff := sectorSize
	binary.BigEndian.PutUint16(vmg[ttOff:ttOff+2], 1) // 1 title
	vmg[ttOff+8+6] = 1                                // VTS 1
	vmg[ttOff+8+7] = 1                                // VTS_TTN 1

	vts := make([]byte, 3*sectorSize)
	copy(vts[0:12], "DVDVIDEO-VTS")
	binary.BigEndian.PutUint32(vts[0xC8:0xCC], 1) // VTS_PTT_SRPT at sector 1
	binary.BigEndian.PutUint32(vts[0xCC:0xD0], 2) // VTS_PGCIT at sector 2

	// PTT table: 1 title with 2 chapters (PGC 1, PG 1 & PG 2)
	ptt := sectorSize
	binary.BigEndian.PutUint16(vts[ptt:ptt+2], 1)
	binary.BigEndian.PutUint32(vts[ptt+4:ptt+8], 8+4+8-1) // end byte offset
	binary.BigEndian.PutUint32(vts[ptt+8:ptt+12], 12)     // title 1 PTT starts at +12
	binary.BigEndian.PutUint16(vts[ptt+12:ptt+14], 1)     // ch1 PGC 1
	binary.BigEndian.PutUint16(vts[ptt+14:ptt+16], 1)     // ch1 PG 1
	binary.BigEndian.PutUint16(vts[ptt+16:ptt+18], 1)     // ch2 PGC 1
	binary.BigEndian.PutUint16(vts[ptt+18:ptt+20], 2)     // ch2 PG 2

	// PGCIT table: 1 PGC with 2 programs and 2 cells (10:00 each)
	pgcit := 2 * sectorSize
	binary.BigEndian.PutUint16(vts[pgcit:pgcit+2], 1)
	binary.BigEndian.PutUint32(vts[pgcit+8+4:pgcit+8+8], 16) // PGC 1 at pgcit+16
	p := pgcit + 16
	vts[p+2] = 2 // 2 programs
	vts[p+3] = 2 // 2 cells
	binary.BigEndian.PutUint16(vts[p+0xE6:p+0xE8], 0x100) // pgMap at p+0x100
	binary.BigEndian.PutUint16(vts[p+0xE8:p+0xEA], 0x120) // cellPB at p+0x120
	vts[p+0x100] = 1
	vts[p+0x101] = 2
	// Cell 1: 00:10:00.00 NTSC (sectors 0x10..0x20), Cell 2: 00:11:30.00 NTSC (sectors 0x21..0x40)
	copy(vts[p+0x120+4:p+0x120+8], []byte{0x00, 0x10, 0x00, 0xC0})
	binary.BigEndian.PutUint32(vts[p+0x120+8:p+0x120+12], 0x10)
	binary.BigEndian.PutUint32(vts[p+0x120+20:p+0x120+24], 0x20)
	copy(vts[p+0x120+24+4:p+0x120+24+8], []byte{0x00, 0x11, 0x30, 0xC0})
	binary.BigEndian.PutUint32(vts[p+0x120+24+8:p+0x120+24+12], 0x21)
	binary.BigEndian.PutUint32(vts[p+0x120+24+20:p+0x120+24+24], 0x40)

	titles, err := ParseTitles(vmg, func(n int) ([]byte, error) {
		return vts, nil
	})
	if err != nil {
		t.Fatalf("ParseTitles error: %v", err)
	}
	if len(titles) != 1 {
		t.Fatalf("got %d titles, want 1", len(titles))
	}
	if titles[0].Seconds != 1290 || len(titles[0].Parts) != 2 || titles[0].CellSig != "vts01:10-20,21-40" {
		t.Fatalf("unexpected title: %+v", titles[0])
	}
}

func TestParseTitlesMalformedPTTNoPanic(t *testing.T) {
	vmg := make([]byte, 2*sectorSize)
	copy(vmg[0:12], "DVDVIDEO-VMG")
	binary.BigEndian.PutUint32(vmg[0xC4:0xC8], 1)
	binary.BigEndian.PutUint16(vmg[sectorSize:sectorSize+2], 1)
	vmg[sectorSize+8+6] = 1
	vmg[sectorSize+8+7] = 99 // large VTS_TTN pointing past truncated PTT table

	// Truncated VTS claiming 99 PTT entries in only 1 sector.
	vts := make([]byte, 3*sectorSize)
	copy(vts[0:12], "DVDVIDEO-VTS")
	binary.BigEndian.PutUint32(vts[0xC8:0xCC], 2) // PTT at last sector, truncated
	binary.BigEndian.PutUint32(vts[0xCC:0xD0], 1)
	binary.BigEndian.PutUint16(vts[2*sectorSize:2*sectorSize+2], 99)
	vts = vts[:2*sectorSize+16]

	if _, err := ParseTitles(vmg, func(int) ([]byte, error) { return vts, nil }); err == nil {
		t.Fatal("expected error for malformed/truncated PTT table")
	}
}

func TestParseTitlesMultiProgramAndMultiAngle(t *testing.T) {
	vmg := make([]byte, 2*sectorSize)
	copy(vmg[0:12], "DVDVIDEO-VMG")
	binary.BigEndian.PutUint32(vmg[0xC4:0xC8], 1)
	binary.BigEndian.PutUint16(vmg[sectorSize:sectorSize+2], 1)
	vmg[sectorSize+8+6] = 1
	vmg[sectorSize+8+7] = 1

	vts := make([]byte, 3*sectorSize)
	copy(vts[0:12], "DVDVIDEO-VTS")
	binary.BigEndian.PutUint32(vts[0xC8:0xCC], 1)
	binary.BigEndian.PutUint32(vts[0xCC:0xD0], 2)

	// 1 title with 1 chapter (PGC 1, PG 1) spanning 2 programs (cells 1..3),
	// where cells 1 & 2 are angle 1 & angle 2 of a 5-min block and cell 3 is a 10-min program 2.
	ptt := sectorSize
	binary.BigEndian.PutUint16(vts[ptt:ptt+2], 1)
	binary.BigEndian.PutUint32(vts[ptt+4:ptt+8], 12+4-1)
	binary.BigEndian.PutUint32(vts[ptt+8:ptt+12], 12)
	binary.BigEndian.PutUint16(vts[ptt+12:ptt+14], 1)
	binary.BigEndian.PutUint16(vts[ptt+14:ptt+16], 1)

	pgcit := 2 * sectorSize
	binary.BigEndian.PutUint16(vts[pgcit:pgcit+2], 1)
	binary.BigEndian.PutUint32(vts[pgcit+8+4:pgcit+8+8], 16)
	p := pgcit + 16
	vts[p+2] = 2 // 2 programs
	vts[p+3] = 3 // 3 cells
	binary.BigEndian.PutUint16(vts[p+0xE6:p+0xE8], 0x100)
	binary.BigEndian.PutUint16(vts[p+0xE8:p+0xEA], 0x120)
	vts[p+0x100] = 1 // PG 1 starts at cell 1
	vts[p+0x101] = 3 // PG 2 starts at cell 3

	// Cell 1: Angle 1 (block_mode=1, block_type=1 -> 0x50), 00:05:00.00
	vts[p+0x120] = 0x50
	copy(vts[p+0x120+4:p+0x120+8], []byte{0x00, 0x05, 0x00, 0xC0})
	// Cell 2: Angle 2 (block_mode=3, block_type=1 -> 0xD0), 00:05:00.00 -> must be skipped!
	vts[p+0x120+24] = 0xD0
	copy(vts[p+0x120+24+4:p+0x120+24+8], []byte{0x00, 0x05, 0x00, 0xC0})
	// Cell 3: Normal cell in PG 2 (00:10:00.00) -> must be included in chapter 1!
	copy(vts[p+0x120+48+4:p+0x120+48+8], []byte{0x00, 0x10, 0x00, 0xC0})

	titles, err := ParseTitles(vmg, func(int) ([]byte, error) { return vts, nil })
	if err != nil {
		t.Fatalf("ParseTitles error: %v", err)
	}
	// Expected total: 5m + 10m = 15m = 900s (not 20m = 1200s and not 5m = 300s).
	if len(titles) != 1 || titles[0].Seconds != 900 {
		t.Fatalf("got %+v, want 1 title of 900s", titles)
	}
}
