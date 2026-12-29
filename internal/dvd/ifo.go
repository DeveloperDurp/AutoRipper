package dvd

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"strings"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

const sectorSize = 2048

// LayoutResult describes the deduplicated DVD titles, duplicate chapter-timing aliases,
// and Play All playback order if a Play All compilation title was found.
type LayoutResult struct {
	Unique  []model.Title
	Aliases map[string][]int // key: AliasKey(t) -> physical DVD title numbers sharing identical physical cells
	Order   []model.Title
	PlayAll *model.Title
}

// partsKey builds a canonical map key for a slice of 90 kHz chapter durations.
func partsKey(parts []uint64) string {
	var b strings.Builder
	for i, p := range parts {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%d", p)
	}
	return b.String()
}

// AliasKey returns a physical-identity key for a DVD title when both chapter timings
// and physical playback cell sectors (CellSig) are available; returns "" otherwise.
func AliasKey(t model.Title) string {
	if t.CellSig == "" || len(t.Parts) < 2 {
		return ""
	}
	return t.CellSig + "|" + partsKey(t.Parts)
}

// Layout finds an exact chapter-by-chapter decomposition of a Play All title,
// deduplicating only titles proven to play the exact same physical DVD cells and chapter timings.
func Layout(titles []model.Title) LayoutResult {
	aliases := make(map[string][]int)
	var unique []model.Title
	for _, t := range titles {
		if key := AliasKey(t); key != "" {
			aliases[key] = append(aliases[key], t.Number)
			if len(aliases[key]) > 1 {
				continue
			}
		}
		unique = append(unique, t)
	}
	for i := range unique {
		if key := AliasKey(unique[i]); key != "" {
			unique[i].Aliases = aliases[key]
		} else {
			unique[i].Aliases = []int{unique[i].Number}
		}
	}

	byLen := make([]int, len(unique))
	for i := range unique {
		byLen[i] = i
	}
	sort.SliceStable(byLen, func(i, j int) bool {
		return unique[byLen[i]].Seconds > unique[byLen[j]].Seconds
	})

	for _, ji := range byLen {
		joined := unique[ji]
		if len(joined.Parts) < 4 {
			continue
		}
		left := joined.Parts
		var order []model.Title
		used := make(map[int]bool)
		for len(left) > 0 {
			var matches []model.Title
			for idx, cand := range unique {
				if idx == ji || cand.Seconds < 480 || len(cand.Parts) < 2 {
					continue
				}
				if len(cand.Parts) <= len(left) && slices.Equal(left[:len(cand.Parts)], cand.Parts) {
					matches = append(matches, cand)
				}
			}
			if len(matches) != 1 || used[matches[0].Number] {
				break
			}
			used[matches[0].Number] = true
			order = append(order, matches[0])
			left = left[len(matches[0].Parts):]
		}
		if len(left) == 0 && len(order) >= 2 {
			return LayoutResult{
				Unique:  unique,
				Aliases: aliases,
				Order:   order,
				PlayAll: &joined,
			}
		}
	}
	return LayoutResult{Unique: unique, Aliases: aliases}
}

// ReadTitlesFromDevice reads DVD navigation IFO tables directly via ISO 9660 bridge
// (no libdvdnav C dependency required) and returns physical DVD titles with exact 90 kHz chapter ticks.
func ReadTitlesFromDevice(dev string) ([]model.Title, error) {
	f, err := os.Open(dev)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readTitlesFromReader(f)
}

// readTitlesFromReader reads DVD titles from an io.ReaderAt representing a DVD image/device.
func readTitlesFromReader(r io.ReaderAt) ([]model.Title, error) {
	files, err := findISO9660VideoTS(r)
	if err != nil {
		return nil, err
	}
	vmgLoc, ok := files["VIDEO_TS.IFO"]
	if !ok {
		return nil, errors.New("VIDEO_TS.IFO not found in ISO 9660 filesystem")
	}
	vmg, err := readExtent(r, vmgLoc)
	if err != nil {
		return nil, fmt.Errorf("read VIDEO_TS.IFO: %w", err)
	}

	return parseTitles(vmg, func(vts int) ([]byte, error) {
		name := fmt.Sprintf("VTS_%02d_0.IFO", vts)
		loc, ok := files[name]
		if !ok {
			return nil, fmt.Errorf("%s not found", name)
		}
		return readExtent(r, loc)
	})
}

type fileExtent struct {
	lba  uint32
	size uint32
}

func readExtent(r io.ReaderAt, ext fileExtent) ([]byte, error) {
	if ext.size == 0 || ext.size > 16*1024*1024 {
		return nil, fmt.Errorf("invalid IFO size %d", ext.size)
	}
	buf := make([]byte, ext.size)
	if _, err := r.ReadAt(buf, int64(ext.lba)*sectorSize); err != nil {
		return nil, err
	}
	return buf, nil
}

func findISO9660VideoTS(r io.ReaderAt) (map[string]fileExtent, error) {
	pvd := make([]byte, sectorSize)
	// A boot record can precede the primary descriptor. Bound reads on malformed discs.
	for sector := int64(16); sector < 16+64; sector++ {
		if _, err := r.ReadAt(pvd, sector*sectorSize); err != nil {
			return nil, fmt.Errorf("read ISO 9660 PVD: %w", err)
		}
		if string(pvd[1:6]) != "CD001" || pvd[0] == 0xff || pvd[0] == 1 {
			break
		}
	}
	if string(pvd[:6]) != "\x01CD001" {
		return nil, errors.New("not an ISO 9660 DVD filesystem")
	}
	// Root directory record begins at offset 156 in PVD.
	rootLBA := binary.LittleEndian.Uint32(pvd[156+2 : 156+6])
	rootSize := binary.LittleEndian.Uint32(pvd[156+10 : 156+14])
	rootEntries, err := readISO9660Dir(r, rootLBA, rootSize)
	if err != nil {
		return nil, err
	}
	vtsDir, ok := rootEntries["VIDEO_TS"]
	if !ok {
		return nil, errors.New("VIDEO_TS directory not found")
	}
	return readISO9660Dir(r, vtsDir.lba, vtsDir.size)
}

func readISO9660Dir(r io.ReaderAt, lba, size uint32) (map[string]fileExtent, error) {
	if size == 0 || size > 4*1024*1024 {
		return nil, fmt.Errorf("invalid ISO 9660 directory size %d", size)
	}
	buf := make([]byte, size)
	if _, err := r.ReadAt(buf, int64(lba)*sectorSize); err != nil {
		return nil, err
	}
	entries := make(map[string]fileExtent)
	pos := 0
	for pos < len(buf) {
		recLen := int(buf[pos])
		if recLen == 0 {
			pos = ((pos / sectorSize) + 1) * sectorSize
			continue
		}
		if pos+recLen > len(buf) || recLen < 33 {
			break
		}
		nameLen := int(buf[pos+32])
		if 33+nameLen <= recLen {
			rawName := string(buf[pos+33 : pos+33+nameLen])
			name := strings.ToUpper(strings.Split(rawName, ";")[0])
			if name != "" && name != "\x00" && name != "\x01" {
				entries[name] = fileExtent{
					lba:  binary.LittleEndian.Uint32(buf[pos+2 : pos+6]),
					size: binary.LittleEndian.Uint32(buf[pos+10 : pos+14]),
				}
			}
		}
		pos += recLen
	}
	return entries, nil
}

// Each four-byte pointer names the first sector of a different IFO table.
func ifoTable(ifo, pointers []byte, index int) []byte {
	sector := binary.BigEndian.Uint32(pointers[4*index:])
	off := uint64(sector) * sectorSize
	if sector == 0 || off+8 > uint64(len(ifo)) {
		return nil
	}
	table := ifo[off:]
	last := uint64(binary.BigEndian.Uint32(table[4:]))
	if last < 7 || last >= uint64(len(table)) {
		return nil
	}
	for i := 0; i < len(pointers); i += 4 {
		other := binary.BigEndian.Uint32(pointers[i:])
		if i != 4*index && other >= sector && uint64(other-sector)*sectorSize <= last {
			return nil
		}
	}
	return table[:last+1]
}

// parseTitles extracts every DVD title's chapter durations (in 90 kHz ticks) from
// VIDEO_TS.IFO (VMG) and a loader for each VTS_XX_0.IFO. An incomplete read
// returns no titles so the caller can fall back to a full disc scan.
func parseTitles(vmg []byte, loadVTS func(vts int) ([]byte, error)) ([]model.Title, error) {
	if len(vmg) < 0xE0 || string(vmg[:12]) != "DVDVIDEO-VMG" {
		return nil, errors.New("invalid VIDEO_TS.IFO header")
	}
	tt := ifoTable(vmg, vmg[0xC4:0xE0], 0)
	if tt == nil {
		return nil, errors.New("missing TT_SRPT in VIDEO_TS.IFO")
	}
	nrTitles := int(binary.BigEndian.Uint16(tt))
	if 8+nrTitles*12 > len(tt) {
		return nil, errors.New("TT_SRPT title table truncated")
	}
	sets := make(map[int]*titleSet)
	var titles []model.Title

	for t := 1; t <= nrTitles; t++ {
		ent := 8 + (t-1)*12
		vtsNum := int(tt[ent+6])
		vtsTTN := int(tt[ent+7])
		if vtsNum == 0 || vtsTTN == 0 {
			return nil, fmt.Errorf("DVD title %d: invalid VTS %d or title number %d", t, vtsNum, vtsTTN)
		}
		set := sets[vtsNum]
		if set == nil {
			vts, err := loadVTS(vtsNum)
			if err != nil {
				return nil, fmt.Errorf("DVD title %d: read VTS %d: %w", t, vtsNum, err)
			}
			set, err = indexTitleSet(vts)
			if err != nil {
				return nil, fmt.Errorf("DVD title %d (VTS %d): %w", t, vtsNum, err)
			}
			sets[vtsNum] = set
		}
		parts, totalTicks, cellSig, err := set.parseTitleChapters(vtsNum, vtsTTN)
		if err != nil {
			return nil, fmt.Errorf("DVD title %d (VTS %d): %w", t, vtsNum, err)
		}
		if n := int(binary.BigEndian.Uint16(tt[ent+2:])); n != 0 && n != len(parts) {
			return nil, fmt.Errorf("DVD title %d: got %d chapters, expected %d", t, len(parts), n)
		}
		if totalTicks == 0 {
			return nil, fmt.Errorf("DVD title %d has no playback time", t)
		}
		// Match libdvdnav/identify_disc.py: a short end cell (<= 1.5s = 135000 ticks)
		// often disappears when episodes are joined in Play All.
		numChapters := len(parts)
		if len(parts) > 1 && parts[len(parts)-1] <= 135000 {
			parts = parts[:len(parts)-1]
		}
		titles = append(titles, model.Title{
			Number:   t,
			Seconds:  int(math.Round(float64(totalTicks) / 90000.0)),
			Chapters: numChapters,
			Source:   fmt.Sprintf("%02d", t),
			Parts:    parts,
			CellSig:  cellSig,
		})
	}
	if len(titles) == 0 {
		return nil, errors.New("no readable DVD titles found in IFO tables")
	}
	return titles, nil
}

type cellPlayback struct {
	ticks       uint64
	firstSector uint32
	lastSector  uint32
	skipped     bool
}

type titleSet struct {
	ptt, pgcit []byte
	starts     []uint32
}

func indexTitleSet(vts []byte) (*titleSet, error) {
	if len(vts) < 0xE8 || string(vts[:12]) != "DVDVIDEO-VTS" {
		return nil, errors.New("invalid VTS IFO header")
	}
	pointers := vts[0xC8:0xE8]
	ptt := ifoTable(vts, pointers, 0)
	pgcit := ifoTable(vts, pointers, 1)
	if ptt == nil || pgcit == nil {
		return nil, errors.New("missing or invalid PTT or PGCIT table")
	}
	nrPGC := int(binary.BigEndian.Uint16(pgcit))
	if 8+nrPGC*8 > len(pgcit) {
		return nil, errors.New("PGC entry table truncated")
	}
	// Different PGC numbers can share a record or point to records out of order.
	starts := make([]uint32, nrPGC)
	for i := range starts {
		starts[i] = binary.BigEndian.Uint32(pgcit[8+i*8+4:])
	}
	slices.Sort(starts)
	return &titleSet{ptt: ptt, pgcit: pgcit, starts: starts}, nil
}

func (set *titleSet) parseTitleChapters(vtsNum, vtsTTN int) ([]uint64, uint64, string, error) {
	ptt := set.ptt
	nrPTT := int(binary.BigEndian.Uint16(ptt))
	if vtsTTN < 1 || vtsTTN > nrPTT {
		return nil, 0, "", fmt.Errorf("VTS_TTN %d out of range", vtsTTN)
	}
	if 8+nrPTT*4 > len(ptt) {
		return nil, 0, "", errors.New("PTT offset table truncated")
	}
	ptr := 8 + (vtsTTN-1)*4
	start := uint64(binary.BigEndian.Uint32(ptt[ptr:]))
	end := uint64(len(ptt))
	if vtsTTN < nrPTT {
		end = uint64(binary.BigEndian.Uint32(ptt[ptr+4:]))
	}
	if start < uint64(8+nrPTT*4) || end <= start || end > uint64(len(ptt)) || start%4 != 0 || end%4 != 0 {
		return nil, 0, "", errors.New("invalid PTT list offsets")
	}

	chapters := ptt[start:end]
	// TT_SRPT stores the chapter count in 16 bits.
	if len(chapters)/4 > math.MaxUint16 {
		return nil, 0, "", errors.New("too many chapters in PTT")
	}
	parts := make([]uint64, 0, len(chapters)/4)
	var total uint64
	var sig strings.Builder
	fmt.Fprintf(&sig, "vts%02d:", vtsNum)
	var cells []cellPlayback
	var pgMap []byte
	cellCount := 0
	lastPGC := -1
	for len(chapters) > 0 {
		pgcn := int(binary.BigEndian.Uint16(chapters))
		pgn := int(binary.BigEndian.Uint16(chapters[2:]))
		chapters = chapters[4:]
		if pgcn != lastPGC {
			var err error
			cells, pgMap, err = set.readPGC(pgcn)
			if err != nil {
				return nil, 0, "", err
			}
			lastPGC = pgcn
		}
		if pgn < 1 || pgn > len(pgMap) {
			return nil, 0, "", errors.New("invalid PGC/PG reference")
		}
		startCell := int(pgMap[pgn-1])
		endCell := len(cells)
		// A chapter (PTT) spans from its starting program until the next PTT's program
		// in the same PGC (or the end of the PGC for the final chapter in that PGC).
		if len(chapters) > 0 && int(binary.BigEndian.Uint16(chapters)) == pgcn {
			next := int(binary.BigEndian.Uint16(chapters[2:]))
			if next < 1 || next > len(pgMap) {
				return nil, 0, "", errors.New("invalid PGC/PG reference")
			}
			if next <= pgn {
				return nil, 0, "", errors.New("invalid chapter program order")
			}
			endCell = int(pgMap[next-1]) - 1
		}
		if startCell < 1 || startCell > endCell || endCell > len(cells) {
			return nil, 0, "", errors.New("invalid chapter cell range")
		}
		var chapTicks uint64
		before := cellCount
		for _, cell := range cells[startCell-1 : endCell] {
			if cell.skipped {
				continue
			}
			chapTicks += cell.ticks
			if cellCount > 0 {
				sig.WriteByte(',')
			}
			fmt.Fprintf(&sig, "%x-%x", cell.firstSector, cell.lastSector)
			cellCount++
		}
		if cellCount == before {
			return nil, 0, "", errors.New("chapter has no playable cells")
		}
		parts = append(parts, chapTicks)
		total += chapTicks
	}
	return parts, total, sig.String(), nil
}

func (set *titleSet) readPGC(pgcn int) ([]cellPlayback, []byte, error) {
	const headerSize = 0xEC
	pgcit, starts := set.pgcit, set.starts
	if pgcn < 1 || pgcn > len(starts) {
		return nil, nil, errors.New("PGC out of range")
	}
	ent := 8 + (pgcn-1)*8
	start := uint64(binary.BigEndian.Uint32(pgcit[ent+4:]))
	end := uint64(len(pgcit))
	next := sort.Search(len(starts), func(i int) bool { return uint64(starts[i]) > start })
	if next < len(starts) {
		end = min(end, uint64(starts[next]))
	}
	if start < uint64(8+len(starts)*8) || start+headerSize > end {
		return nil, nil, errors.New("PGC header truncated")
	}
	pgc := pgcit[start:end]
	nrPrograms := int(pgc[2])
	nrCells := int(pgc[3])
	pgMapOff := int(binary.BigEndian.Uint16(pgc[0xE6:]))
	cellPBOff := int(binary.BigEndian.Uint16(pgc[0xE8:]))
	type byteRange struct{ start, end int }
	overlaps := func(a, b byteRange) bool { return a.start < b.end && b.start < a.end }
	pgMapRange := byteRange{pgMapOff, pgMapOff + nrPrograms}
	cellPBRange := byteRange{cellPBOff, cellPBOff + nrCells*24}
	if pgMapRange.start < headerSize || cellPBRange.start < headerSize || pgMapRange.end > len(pgc) || cellPBRange.end > len(pgc) {
		return nil, nil, errors.New("PGC tables out of bounds")
	}
	if overlaps(pgMapRange, cellPBRange) {
		return nil, nil, errors.New("PGC program map overlaps cell playback table")
	}
	if cmdOff := int(binary.BigEndian.Uint16(pgc[0xE4:])); cmdOff != 0 {
		if cmdOff < headerSize || cmdOff+8 > len(pgc) {
			return nil, nil, errors.New("PGC command table out of bounds")
		}
		cmdEnd := cmdOff + int(binary.BigEndian.Uint16(pgc[cmdOff+6:])) + 1
		cmdCount := int(binary.BigEndian.Uint16(pgc[cmdOff:])) +
			int(binary.BigEndian.Uint16(pgc[cmdOff+2:])) +
			int(binary.BigEndian.Uint16(pgc[cmdOff+4:]))
		if cmdEnd < cmdOff+8 || cmdEnd > len(pgc) || 8+8*cmdCount > cmdEnd-cmdOff {
			return nil, nil, errors.New("PGC command table out of bounds")
		}
		cmdRange := byteRange{cmdOff, cmdEnd}
		if overlaps(cmdRange, pgMapRange) || overlaps(cmdRange, cellPBRange) {
			return nil, nil, errors.New("PGC command table overlaps parsed table")
		}
	}
	if cellPosOff := int(binary.BigEndian.Uint16(pgc[0xEA:])); cellPosOff != 0 {
		posRange := byteRange{cellPosOff, cellPosOff + nrCells*4}
		if posRange.start < headerSize || posRange.end > len(pgc) {
			return nil, nil, errors.New("PGC cell position table out of bounds")
		}
		if overlaps(posRange, pgMapRange) || overlaps(posRange, cellPBRange) {
			return nil, nil, errors.New("PGC cell position table overlaps parsed table")
		}
	}
	pgMap := pgc[pgMapRange.start:pgMapRange.end]
	cells := make([]cellPlayback, nrCells)
	for i := 0; i < nrCells; i++ {
		cp := cellPBOff + i*24
		// Skip non-first angle cells in multi-angle blocks (block_type == 1 && block_mode != 1)
		// so angle-1 playback time is not double-counted.
		blockMode := (pgc[cp] >> 6) & 0x03
		blockType := (pgc[cp] >> 4) & 0x03
		if blockType == 1 && blockMode != 1 {
			cells[i].skipped = true
			continue
		}
		cells[i] = cellPlayback{
			ticks:       decodeDVDTimeTicks(pgc[cp+4 : cp+8]),
			firstSector: binary.BigEndian.Uint32(pgc[cp+8 : cp+12]),
			lastSector:  binary.BigEndian.Uint32(pgc[cp+20 : cp+24]),
		}
	}
	return cells, pgMap, nil
}

// decodeDVDTimeTicks decodes a 4-byte DVD BCD duration (HH, MM, SS, FF+rate) into 90 kHz ticks.
func decodeDVDTimeTicks(b []byte) uint64 {
	if len(b) < 4 {
		return 0
	}
	bcd := func(v byte) uint64 {
		return uint64((v>>4)*10 + (v & 0x0f))
	}
	hh := bcd(b[0])
	mm := bcd(b[1])
	ss := bcd(b[2])
	ff := bcd(b[3] & 0x3f)
	fpsCode := b[3] >> 6
	var ticksPerFrame uint64 = 3000 // 30 fps default (90000 / 30)
	if fpsCode == 1 {
		ticksPerFrame = 3600 // 25 fps PAL (90000 / 25)
	}
	return ((hh*3600 + mm*60 + ss) * 90000) + ff*ticksPerFrame
}
