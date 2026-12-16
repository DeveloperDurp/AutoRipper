package dvd

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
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

// PartsKey builds a canonical map key for a slice of 90 kHz chapter durations.
func PartsKey(parts []uint64) string {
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
	return t.CellSig + "|" + PartsKey(t.Parts)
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
	// Attach aliases slice onto each unique title for convenient UI display.
	for i := range unique {
		if key := AliasKey(unique[i]); key != "" {
			unique[i].Aliases = aliases[key]
		} else {
			unique[i].Aliases = []int{unique[i].Number}
		}
	}

	// Sort candidates longest-first to test potential Play All titles.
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
				if hasPrefix(left, cand.Parts) {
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
			jCopy := joined
			return LayoutResult{
				Unique:  unique,
				Aliases: aliases,
				Order:   order,
				PlayAll: &jCopy,
			}
		}
	}
	return LayoutResult{Unique: unique, Aliases: aliases}
}

func hasPrefix(full, prefix []uint64) bool {
	if len(prefix) > len(full) {
		return false
	}
	for i := range prefix {
		if full[i] != prefix[i] {
			return false
		}
	}
	return true
}

// ReadTitlesFromDevice reads DVD navigation IFO tables directly via ISO 9660 bridge
// (no libdvdnav C dependency required) and returns physical DVD titles with exact 90 kHz chapter ticks.
func ReadTitlesFromDevice(dev string) ([]model.Title, error) {
	f, err := os.Open(dev)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ReadTitlesFromReader(f)
}

// ReadTitlesFromReader reads DVD titles from an io.ReaderAt representing a DVD image/device.
func ReadTitlesFromReader(r io.ReaderAt) ([]model.Title, error) {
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

	vtsCache := make(map[int][]byte)
	loadVTS := func(vts int) ([]byte, error) {
		if b, ok := vtsCache[vts]; ok {
			return b, nil
		}
		name := fmt.Sprintf("VTS_%02d_0.IFO", vts)
		loc, ok := files[name]
		if !ok {
			return nil, fmt.Errorf("%s not found", name)
		}
		b, err := readExtent(r, loc)
		if err != nil {
			return nil, err
		}
		vtsCache[vts] = b
		return b, nil
	}

	return ParseTitles(vmg, loadVTS)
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
	if _, err := r.ReadAt(pvd, 16*sectorSize); err != nil {
		return nil, fmt.Errorf("read ISO 9660 PVD: %w", err)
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
			// Advance to next 2048-byte sector boundary.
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

// ParseTitles extracts every DVD title's chapter durations (in 90 kHz ticks) from
// VIDEO_TS.IFO (VMG) and a loader for each VTS_XX_0.IFO. Pure function, unit-testable.
func ParseTitles(vmg []byte, loadVTS func(vts int) ([]byte, error)) ([]model.Title, error) {
	if len(vmg) < 0xC8 || string(vmg[:12]) != "DVDVIDEO-VMG" {
		return nil, errors.New("invalid VIDEO_TS.IFO header")
	}
	ttSec := binary.BigEndian.Uint32(vmg[0xC4:0xC8])
	ttOff := int(ttSec) * sectorSize
	if ttSec == 0 || ttOff+8 > len(vmg) {
		return nil, errors.New("missing TT_SRPT in VIDEO_TS.IFO")
	}
	nrTitles := int(binary.BigEndian.Uint16(vmg[ttOff : ttOff+2]))
	var titles []model.Title

	for t := 1; t <= nrTitles; t++ {
		ent := ttOff + 8 + (t-1)*12
		if ent+12 > len(vmg) {
			break
		}
		vtsNum := int(vmg[ent+6])
		vtsTTN := int(vmg[ent+7])
		if vtsNum == 0 || vtsTTN == 0 {
			continue
		}
		vts, err := loadVTS(vtsNum)
		if err != nil {
			continue
		}
		parts, totalTicks, cellSig, err := parseTitleChapters(vts, vtsNum, vtsTTN)
		if err != nil || len(parts) == 0 || totalTicks == 0 {
			continue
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

func parseTitleChapters(vts []byte, vtsNum, vtsTTN int) ([]uint64, uint64, string, error) {
	if len(vts) < 0xD0 || string(vts[:12]) != "DVDVIDEO-VTS" {
		return nil, 0, "", errors.New("invalid VTS IFO header")
	}
	pttSec := binary.BigEndian.Uint32(vts[0xC8:0xCC])
	pgcitSec := binary.BigEndian.Uint32(vts[0xCC:0xD0])
	pttOff := int(pttSec) * sectorSize
	pgcitOff := int(pgcitSec) * sectorSize
	if pttSec == 0 || pgcitSec == 0 || pttOff+8 > len(vts) || pgcitOff+8 > len(vts) {
		return nil, 0, "", errors.New("missing PTT or PGCIT table")
	}
	nrPTT := int(binary.BigEndian.Uint16(vts[pttOff : pttOff+2]))
	if vtsTTN < 1 || vtsTTN > nrPTT {
		return nil, 0, "", fmt.Errorf("VTS_TTN %d out of range", vtsTTN)
	}
	startPtrOff := pttOff + 8 + (vtsTTN-1)*4
	if startPtrOff+4 > len(vts) {
		return nil, 0, "", errors.New("PTT offset table truncated")
	}
	tStartRel := int(binary.BigEndian.Uint32(vts[startPtrOff : startPtrOff+4]))
	var tEndRel int
	if vtsTTN < nrPTT {
		endPtrOff := pttOff + 8 + vtsTTN*4
		if endPtrOff+4 > len(vts) {
			return nil, 0, "", errors.New("PTT end offset truncated")
		}
		tEndRel = int(binary.BigEndian.Uint32(vts[endPtrOff : endPtrOff+4]))
	} else {
		tEndRel = int(binary.BigEndian.Uint32(vts[pttOff+4:pttOff+8])) + 1
	}
	if pttOff+tStartRel >= len(vts) || tEndRel <= tStartRel {
		return nil, 0, "", errors.New("empty PTT list")
	}

	type pttEntry struct {
		pgcn int
		pgn  int
	}
	var ptts []pttEntry
	for off := pttOff + tStartRel; off+4 <= pttOff+tEndRel && off+4 <= len(vts); off += 4 {
		pgcn := int(binary.BigEndian.Uint16(vts[off : off+2]))
		pgn := int(binary.BigEndian.Uint16(vts[off+2 : off+4]))
		if pgcn > 0 && pgn > 0 {
			ptts = append(ptts, pttEntry{pgcn: pgcn, pgn: pgn})
		}
	}
	if len(ptts) == 0 {
		return nil, 0, "", errors.New("no chapters in PTT")
	}

	// Build chapter durations and physical cell signature from cell playback tables.
	var parts []uint64
	var total uint64
	var sig strings.Builder
	fmt.Fprintf(&sig, "vts%02d:", vtsNum)
	cellCount := 0
	for i, pt := range ptts {
		cells, pgMap, err := readPGC(vts, pgcitOff, pt.pgcn)
		if err != nil || pt.pgn < 1 || pt.pgn > len(pgMap) {
			return nil, 0, "", errors.New("invalid PGC/PG reference")
		}
		startCell := pgMap[pt.pgn-1]
		endCell := len(cells)
		// A chapter (PTT) spans from its starting program until the next PTT's program
		// in the same PGC (or the end of the PGC for the final chapter in that PGC).
		if i+1 < len(ptts) && ptts[i+1].pgcn == pt.pgcn && ptts[i+1].pgn > pt.pgn && ptts[i+1].pgn <= len(pgMap) {
			nextStart := pgMap[ptts[i+1].pgn-1]
			if nextStart-1 < endCell {
				endCell = nextStart - 1
			}
		}
		var chapTicks uint64
		for c := startCell; c <= endCell && c <= len(cells); c++ {
			if c >= 1 {
				cell := cells[c-1]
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
		}
		parts = append(parts, chapTicks)
		total += chapTicks
	}
	cellSig := ""
	if cellCount > 0 {
		cellSig = sig.String()
	}
	return parts, total, cellSig, nil
}

func readPGC(vts []byte, pgcitOff, pgcn int) ([]cellPlayback, []int, error) {
	nrPGC := int(binary.BigEndian.Uint16(vts[pgcitOff : pgcitOff+2]))
	if pgcn < 1 || pgcn > nrPGC {
		return nil, nil, errors.New("PGC out of range")
	}
	ent := pgcitOff + 8 + (pgcn-1)*8
	if ent+8 > len(vts) {
		return nil, nil, errors.New("PGC entry truncated")
	}
	p := pgcitOff + int(binary.BigEndian.Uint32(vts[ent+4:ent+8]))
	if p+0xEA > len(vts) {
		return nil, nil, errors.New("PGC header truncated")
	}
	nrPrograms := int(vts[p+2])
	nrCells := int(vts[p+3])
	pgMapOff := int(binary.BigEndian.Uint16(vts[p+0xE6 : p+0xE8]))
	cellPBOff := int(binary.BigEndian.Uint16(vts[p+0xE8 : p+0xEA]))

	if pgMapOff == 0 || cellPBOff == 0 || p+pgMapOff+nrPrograms > len(vts) || p+cellPBOff+nrCells*24 > len(vts) {
		return nil, nil, errors.New("PGC tables out of bounds")
	}
	pgMap := make([]int, nrPrograms)
	for i := 0; i < nrPrograms; i++ {
		pgMap[i] = int(vts[p+pgMapOff+i])
	}
	cells := make([]cellPlayback, nrCells)
	for i := 0; i < nrCells; i++ {
		cp := p + cellPBOff + i*24
		// Skip non-first angle cells in multi-angle blocks (block_type == 1 && block_mode != 1)
		// so angle-1 playback time is not double-counted.
		blockMode := (vts[cp] >> 6) & 0x03
		blockType := (vts[cp] >> 4) & 0x03
		if blockType == 1 && blockMode != 1 {
			cells[i].skipped = true
			continue
		}
		cells[i] = cellPlayback{
			ticks:       DecodeDVDTimeTicks(vts[cp+4 : cp+8]),
			firstSector: binary.BigEndian.Uint32(vts[cp+8 : cp+12]),
			lastSector:  binary.BigEndian.Uint32(vts[cp+20 : cp+24]),
		}
	}
	return cells, pgMap, nil
}

// DecodeDVDTimeTicks decodes a 4-byte DVD BCD duration (HH, MM, SS, FF+rate) into 90 kHz ticks.
func DecodeDVDTimeTicks(b []byte) uint64 {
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
