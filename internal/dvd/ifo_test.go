package dvd

import (
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestDecodeDVDTimeTicks(t *testing.T) {
	// 00:01:02.15 @ 30fps (bits 7:6 = 0b11) -> 62*90000 + 15*3000 = 5625000 ticks
	ntsc := []byte{0x00, 0x01, 0x02, 0xC0 | 0x15}
	if got := decodeDVDTimeTicks(ntsc); got != 5625000 {
		t.Fatalf("NTSC ticks = %d, want 5625000", got)
	}
	// 00:00:10.10 @ 25fps (bits 7:6 = 0b01) -> 10*90000 + 10*3600 = 936000 ticks
	pal := []byte{0x00, 0x00, 0x10, 0x40 | 0x10}
	if got := decodeDVDTimeTicks(pal); got != 936000 {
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

func syntheticIFO() ([]byte, []byte) {
	// Build minimal valid VIDEO_TS.IFO (2 sectors) + VTS_01_0.IFO (3 sectors) with 1 title, 2 chapters.
	vmg := make([]byte, 2*sectorSize)
	copy(vmg[0:12], "DVDVIDEO-VMG")
	binary.BigEndian.PutUint32(vmg[0xC4:0xC8], 1) // TT_SRPT at sector 1
	ttOff := sectorSize
	binary.BigEndian.PutUint16(vmg[ttOff:ttOff+2], 1) // 1 title
	binary.BigEndian.PutUint32(vmg[ttOff+4:], 8+12-1)
	vmg[ttOff+8+6] = 1 // VTS 1
	vmg[ttOff+8+7] = 1 // VTS_TTN 1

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

	// PGCIT table: 1 PGC with 2 programs and 2 cells (10:00 and 11:30)
	pgcit := 2 * sectorSize
	binary.BigEndian.PutUint16(vts[pgcit:pgcit+2], 1)
	binary.BigEndian.PutUint32(vts[pgcit+4:], 16+0x120+2*24-1)
	binary.BigEndian.PutUint32(vts[pgcit+8+4:pgcit+8+8], 16) // PGC 1 at pgcit+16
	p := pgcit + 16
	vts[p+2] = 2                                          // 2 programs
	vts[p+3] = 2                                          // 2 cells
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
	return vmg, vts
}

func TestParseTitlesSyntheticIFO(t *testing.T) {
	vmg, vts := syntheticIFO()
	titles, err := parseTitles(vmg, func(n int) ([]byte, error) {
		if n != 1 {
			t.Fatalf("requested VTS %d, want 1", n)
		}
		return vts, nil
	})
	if err != nil {
		t.Fatalf("parseTitles error: %v", err)
	}
	if len(titles) != 1 {
		t.Fatalf("got %d titles, want 1", len(titles))
	}
	if titles[0].Seconds != 1290 || titles[0].Chapters != 2 || titles[0].CellSig != "vts01:10-20,21-40" ||
		!slices.Equal(titles[0].Parts, []uint64{54_000_000, 62_100_000}) {
		t.Fatalf("unexpected title: %+v", titles[0])
	}
}

func TestParseTitlesRejectsInvalidTables(t *testing.T) {
	const pgcit = 2 * sectorSize
	const pgc = pgcit + 16
	put := binary.BigEndian.PutUint32
	for name, corrupt := range map[string]func(vmg, vts []byte){
		"TT sector":              func(vmg, _ []byte) { put(vmg[0xC4:], 1<<21+1) },
		"missing TT length":      func(vmg, _ []byte) { put(vmg[sectorSize+4:], 0) },
		"overlapping VMG tables": func(vmg, _ []byte) { put(vmg[0xDC:], 1) },
		"PTT sector":             func(_, vts []byte) { put(vts[0xC8:], 1<<21+1) },
		"PGCIT sector":           func(_, vts []byte) { put(vts[0xCC:], 1<<21+2) },
		"PTT start":              func(_, vts []byte) { put(vts[sectorSize+8:], 0x80000000) },
		"PTT last byte":          func(_, vts []byte) { put(vts[sectorSize+4:], 0xffffffff) },
		"PGC start":              func(_, vts []byte) { put(vts[pgcit+12:], 0x80000000) },
		"truncated PGCIT":        func(_, vts []byte) { put(vts[pgcit+4:], 16+0x120+24-1) },
		"missing PGCIT length":   func(_, vts []byte) { put(vts[pgcit+4:], 0) },
		"overlapping VTS tables": func(_, vts []byte) { put(vts[0xE4:], 2) },
		"truncated second PTT":   func(_, vts []byte) { put(vts[sectorSize+4:], 17) },
		"missing PGC number":     func(_, vts []byte) { vts[sectorSize+17] = 0 },
		"missing program number": func(_, vts []byte) { vts[sectorSize+19] = 0 },
		"map inside playback":    func(_, vts []byte) { binary.BigEndian.PutUint16(vts[pgc+0xE8:], 0xFC) },
		"cell zero":              func(_, vts []byte) { vts[pgc+0x100] = 0 },
		"cell past end":          func(_, vts []byte) { vts[pgc+0x101] = 3 },
		"empty first chapter":    func(_, vts []byte) { vts[pgc+0x101] = 1 },
		"no playable angle":      func(_, vts []byte) { vts[pgc+0x120+24] = 0xd0 },
		"one byte overlap": func(_, vts []byte) {
			binary.BigEndian.PutUint16(vts[pgc+0xE6:], 0x11F)
			vts[pgc+0x11F], vts[pgc+0x120] = 1, 2
		},
		"command table overlaps playback": func(_, vts []byte) {
			binary.BigEndian.PutUint16(vts[pgc+0xE4:], 0x118)
			binary.BigEndian.PutUint16(vts[pgc+0x118+6:], 8)
		},
		"command table out of bounds": func(_, vts []byte) {
			binary.BigEndian.PutUint16(vts[pgc+0xE4:], 0x118)
			binary.BigEndian.PutUint16(vts[pgc+0x118+6:], 6)
		},
		"command table count exceeds length": func(_, vts []byte) {
			binary.BigEndian.PutUint16(vts[pgc+0xE4:], 0x108)
			binary.BigEndian.PutUint16(vts[pgc+0x108:], 1)
			binary.BigEndian.PutUint16(vts[pgc+0x108+6:], 7)
		},
		"cell position overlaps playback": func(_, vts []byte) {
			binary.BigEndian.PutUint16(vts[pgc+0xEA:], 0x140)
		},
	} {
		t.Run(name, func(t *testing.T) {
			vmg, vts := syntheticIFO()
			corrupt(vmg, vts)
			if titles, err := parseTitles(vmg, func(int) ([]byte, error) { return vts, nil }); err == nil || titles != nil {
				t.Fatalf("expected invalid table error, got %+v, %v", titles, err)
			}
		})
	}
}

func TestParseTitlesAdjacentPGCTables(t *testing.T) {
	for _, mapOff := range []uint16{0xFE, 0x130} {
		vmg, vts := syntheticIFO()
		pgc := vts[2*sectorSize+16:]
		copy(pgc[0x100:0x130], pgc[0x120:0x150])
		binary.BigEndian.PutUint16(pgc[0xE8:], 0x100)
		binary.BigEndian.PutUint16(pgc[0xE6:], mapOff)
		pgc[mapOff], pgc[mapOff+1] = 1, 2
		titles, err := parseTitles(vmg, func(int) ([]byte, error) { return vts, nil })
		if err != nil || len(titles) != 1 || titles[0].Seconds != 1290 || titles[0].CellSig != "vts01:10-20,21-40" {
			t.Fatalf("adjacent program map at %#x: got %+v, %v", mapOff, titles, err)
		}
	}
}

func TestParseTitlesRejectsPGCInAdjacentTable(t *testing.T) {
	vmg, vts := syntheticIFO()
	vts = append(vts, make([]byte, sectorSize)...)
	binary.BigEndian.PutUint32(vts[0xD4:], 3) // Time map follows the PGCIT.
	pgcit := vts[2*sectorSize:]
	pgc := pgcit[16:]
	copy(pgcit[sectorSize+16:], pgc[0x120:0x120+48])
	binary.BigEndian.PutUint16(pgc[0xE8:], sectorSize)
	for _, last := range []uint32{0, sectorSize + 16 + 48 - 1} {
		binary.BigEndian.PutUint32(pgcit[4:], last)
		if titles, err := parseTitles(vmg, func(int) ([]byte, error) { return vts, nil }); err == nil || titles != nil {
			t.Errorf("PGCIT last byte %d: got %+v, %v", last, titles, err)
		}
	}
}

func TestParseTitlesPGCBounds(t *testing.T) {
	vmg, vts := syntheticIFO()
	table := vts[2*sectorSize:]
	// PGCs 2 and 3 share the same record, physically before PGC 1.
	const first, second = 32, 32 + 0x200
	copy(table[first:], table[16:16+0x150])
	copy(table[second:], table[first:first+0x150])
	binary.BigEndian.PutUint16(table, 3)
	binary.BigEndian.PutUint32(table[4:], second+0x150-1)
	binary.BigEndian.PutUint32(table[12:], second)
	binary.BigEndian.PutUint32(table[20:], first)
	binary.BigEndian.PutUint32(table[28:], first)
	vts[sectorSize+13], vts[sectorSize+17] = 2, 2
	load := func(int) ([]byte, error) { return vts, nil }
	if titles, err := parseTitles(vmg, load); err != nil || len(titles) != 1 || titles[0].Seconds != 1290 {
		t.Fatalf("expected valid shared PGC, got %+v, %v", titles, err)
	}

	for _, tc := range []struct {
		name          string
		field, offset int
	}{
		{"program map in header", 0xe6, 0x20},
		{"cell playback in header", 0xe8, 0x20},
		{"program map in next PGC", 0xe6, second - first + 0x100},
		{"cell playback in next PGC", 0xe8, second - first + 0x120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := slices.Clone(vts)
			pgc := data[2*sectorSize+first:]
			original := binary.BigEndian.Uint16(pgc[tc.field:])
			copy(pgc[tc.offset:], pgc[original:original+48])
			binary.BigEndian.PutUint16(pgc[tc.field:], uint16(tc.offset))
			titles, err := parseTitles(vmg, func(int) ([]byte, error) { return data, nil })
			if err == nil || titles != nil {
				t.Fatalf("expected invalid PGC offset, got %+v, %v", titles, err)
			}
		})
	}
}

func TestParseTitlesSharedVTS(t *testing.T) {
	vmg, vts := syntheticIFO()
	tt, ptt := vmg[sectorSize:], vts[sectorSize:]
	tt[1], tt[7] = 2, 31 // Two 12-byte titles after the 8-byte header.
	tt[8+3] = 2
	copy(tt[20:], tt[8:20])
	tt[20+7] = 2
	ptt[1], ptt[7] = 2, 31
	copy(ptt[16:24], ptt[12:20])
	copy(ptt[24:32], ptt[16:24])
	binary.BigEndian.PutUint32(ptt[8:], 16)
	binary.BigEndian.PutUint32(ptt[12:], 24)
	loads := 0
	load := func(int) ([]byte, error) {
		loads++
		return vts, nil
	}
	titles, err := parseTitles(vmg, load)
	if err != nil || len(titles) != 2 || !slices.Equal(Layout(titles).Aliases[AliasKey(titles[0])], []int{1, 2}) {
		t.Fatalf("expected both physical aliases, got %+v, %v", titles, err)
	}
	if loads != 1 {
		t.Fatalf("loaded shared VTS %d times, want once", loads)
	}
	ptt[7] = 19 // First title's end pointer now extends past the table.
	if titles, err := parseTitles(vmg, load); err == nil || titles != nil {
		t.Fatalf("expected PTT bounds error, got %+v, %v", titles, err)
	}
}

func TestParseTitlesRejectsIncompleteTitleSet(t *testing.T) {
	vmg, vts := syntheticIFO()
	binary.BigEndian.PutUint16(vmg[sectorSize:], 2)
	binary.BigEndian.PutUint32(vmg[sectorSize+4:], 8+2*12-1)
	second := sectorSize + 8 + 12
	vmg[second+6], vmg[second+7] = 2, 1
	readErr := errors.New("VTS unavailable")
	titles, err := parseTitles(vmg, func(n int) ([]byte, error) {
		if n == 2 {
			return nil, readErr
		}
		return vts, nil
	})
	if titles != nil || !errors.Is(err, readErr) {
		t.Fatalf("expected VTS 2 read error without partial titles, got %+v, %v", titles, err)
	}

	load := func(int) ([]byte, error) { return vts, nil }
	if titles, err := parseTitles(vmg[:second+11], load); err == nil || titles != nil {
		t.Fatalf("expected truncated title table error, got %+v, %v", titles, err)
	}
	for _, ttn := range []byte{0, 2} { // VTS 2 contains only title 1.
		vmg[second+7] = ttn
		if titles, err := parseTitles(vmg, load); err == nil || titles != nil {
			t.Fatalf("expected invalid VTS_TTN %d, got %+v, %v", ttn, titles, err)
		}
	}
	vmg[second+7], vmg[second+3] = 1, 3
	if titles, err := parseTitles(vmg, load); err == nil || titles != nil {
		t.Fatalf("expected chapter count mismatch, got %+v, %v", titles, err)
	}
}

func TestParseTitlesMalformedPTTNoPanic(t *testing.T) {
	vmg := make([]byte, 2*sectorSize)
	copy(vmg[0:12], "DVDVIDEO-VMG")
	binary.BigEndian.PutUint32(vmg[0xC4:0xC8], 1)
	binary.BigEndian.PutUint16(vmg[sectorSize:sectorSize+2], 1)
	binary.BigEndian.PutUint32(vmg[sectorSize+4:], 8+12-1)
	vmg[sectorSize+8+6] = 1
	vmg[sectorSize+8+7] = 99 // large VTS_TTN pointing past truncated PTT table

	// Truncated VTS claiming 99 PTT entries in only 1 sector.
	vts := make([]byte, 3*sectorSize)
	copy(vts[0:12], "DVDVIDEO-VTS")
	binary.BigEndian.PutUint32(vts[0xC8:0xCC], 2) // PTT at last sector, truncated
	binary.BigEndian.PutUint32(vts[0xCC:0xD0], 1)
	binary.BigEndian.PutUint16(vts[2*sectorSize:2*sectorSize+2], 99)
	binary.BigEndian.PutUint32(vts[2*sectorSize+4:], 15)
	binary.BigEndian.PutUint32(vts[sectorSize+4:], sectorSize-1)
	vts = vts[:2*sectorSize+16]

	if _, err := parseTitles(vmg, func(int) ([]byte, error) { return vts, nil }); err == nil {
		t.Fatal("expected error for malformed/truncated PTT table")
	}
}

func TestParseTitlesMultiProgramAndMultiAngle(t *testing.T) {
	vmg := make([]byte, 2*sectorSize)
	copy(vmg[0:12], "DVDVIDEO-VMG")
	binary.BigEndian.PutUint32(vmg[0xC4:0xC8], 1)
	binary.BigEndian.PutUint16(vmg[sectorSize:sectorSize+2], 1)
	binary.BigEndian.PutUint32(vmg[sectorSize+4:], 8+12-1)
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
	binary.BigEndian.PutUint32(vts[pgcit+4:], 16+0x120+3*24-1)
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

	titles, err := parseTitles(vmg, func(int) ([]byte, error) { return vts, nil })
	if err != nil {
		t.Fatalf("parseTitles error: %v", err)
	}
	// Expected total: 5m + 10m = 15m = 900s (not 20m = 1200s and not 5m = 300s).
	if len(titles) != 1 || titles[0].Seconds != 900 {
		t.Fatalf("got %+v, want 1 title of 900s", titles)
	}
}
