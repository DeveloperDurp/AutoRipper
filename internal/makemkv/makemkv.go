package makemkv

import (
	"bufio"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

// InfoResult holds parsed metadata from `makemkvcon -r info`.
type InfoResult struct {
	Label        string
	AltLabel     string
	Medium       string
	GlobalDiscID string
	Titles       []model.Title
	Warnings     []string
}

// ProgressFunc receives live MakeMKV extraction progress percentages (0..100).
type ProgressFunc func(currentPct, totalPct float64, message string)

// Runner abstracts makemkvcon execution for testing and container/flatpak portability.
type Runner interface {
	Info(ctx context.Context, dev string) (InfoResult, error)
	ExtractMKV(ctx context.Context, dev string, titleIndex int, stagingDir string, onProgress ProgressFunc) (string, error)
}

// ExecRunner invokes native `makemkvcon` (or Flatpak fallback if absent).
type ExecRunner struct {
	command   []string // Optional override; auto-detected if empty.
	ConfigDir string   // Optional MakeMKV config dir (e.g. /config/.MakeMKV); adjusts HOME if needed.
}

func (r *ExecRunner) buildCmd(ctx context.Context, extraArgs ...string) (*exec.Cmd, error) {
	base := r.baseCmd()
	args := append(base[1:], extraArgs...)
	cmd := exec.CommandContext(ctx, base[0], args...)
	configureProcessGroup(cmd)
	if strings.TrimSpace(r.ConfigDir) != "" {
		_, parent, err := resolveSettingsDir(r.ConfigDir)
		if err != nil {
			return nil, err
		}
		cmd.Env = append(cmd.Environ(), "HOME="+parent)
	}
	return cmd, nil
}

func (r *ExecRunner) baseCmd() []string {
	if len(r.command) > 0 {
		return append([]string(nil), r.command...)
	}
	if bin, err := exec.LookPath("makemkvcon"); err == nil {
		return []string{bin}
	}
	return []string{"flatpak", "run", "--command=makemkvcon", "com.makemkv.MakeMKV"}
}

func (r *ExecRunner) Info(parent context.Context, dev string) (InfoResult, error) {
	const infoTimeout = 5 * time.Minute
	ctx, cancel := context.WithTimeout(parent, infoTimeout)
	defer cancel()
	cmd, err := r.buildCmd(ctx, "-r", "--noscan", "--minlength=0", "info", "dev:"+dev)
	if err != nil {
		return InfoResult{}, err
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		if parent.Err() != nil {
			return InfoResult{}, parent.Err()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return InfoResult{}, fmt.Errorf("MakeMKV info timed out after %s (drive may need a power cycle): %w", infoTimeout, ctx.Err())
		}
		return InfoResult{}, fmt.Errorf("MakeMKV info failed: %w: %s", err, tailMessages(string(out), 400))
	}
	return parseRobot(string(out))
}

func (r *ExecRunner) ExtractMKV(ctx context.Context, dev string, titleIndex int, stagingDir string, onProgress ProgressFunc) (string, error) {
	cmd, err := r.buildCmd(ctx,
		"-r", "--progress=-same", "--noscan", "--minlength=0",
		"mkv", "dev:"+dev, strconv.Itoa(titleIndex), stagingDir,
	)
	if err != nil {
		return "", err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return "", err
	}

	var raw strings.Builder
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var lastMsg string
	for scanner.Scan() {
		line := scanner.Text()
		raw.WriteString(line)
		raw.WriteByte('\n')
		if onProgress == nil {
			continue
		}
		if cur, tot, ok := parsePRGV(line); ok {
			onProgress(cur, tot, lastMsg)
		} else if msg, ok := parsePRGT(line); ok {
			lastMsg = msg
		}
	}
	if err := scanner.Err(); err != nil {
		// Stop the writer (including wrapper children on Linux) before waiting on a full pipe.
		_ = cmd.Cancel()
		_ = stdout.Close()
		_ = cmd.Wait()
		return raw.String(), fmt.Errorf("read MakeMKV output: %w", err)
	}
	waitErr := cmd.Wait()
	text := raw.String()
	if waitErr != nil {
		return text, fmt.Errorf("MakeMKV mkv failed: %w: %s", waitErr, tailMessages(text, 400))
	}
	return text, nil
}

// parsePRGV parses `PRGV:current,total,max` into percentages (0..100).
func parsePRGV(line string) (currentPct, totalPct float64, ok bool) {
	rest, found := strings.CutPrefix(line, "PRGV:")
	if !found {
		return 0, 0, false
	}
	var values [3]float64
	for i := range values {
		field, next, _ := strings.Cut(rest, ",")
		rest = next
		v, err := strconv.ParseFloat(field, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, 0, false
		}
		values[i] = v
	}
	cur, tot, maxVal := values[0], values[1], values[2]
	if maxVal <= 0 {
		return 0, 0, false
	}
	return clampPct(cur / maxVal * 100), clampPct(tot / maxVal * 100), true
}

// parsePRGT parses `PRGT:code,id,"name"` into the human-readable phase string.
func parsePRGT(line string) (string, bool) {
	rest, found := strings.CutPrefix(line, "PRGT:")
	if !found {
		return "", false
	}
	row, err := parseCSVLine(rest)
	if err != nil || len(row) < 3 {
		return "", false
	}
	return model.Clean(row[2]), true
}

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

var hex40Re = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// parseRobot parses MakeMKV `-r` robot output, preserving sparse title IDs and warnings.
func parseRobot(text string) (InfoResult, error) {
	disc := make(map[string]string)
	fields := make(map[int]map[string]string)
	warnSet := make(map[string]bool)
	var warnings []string

	for _, line := range strings.Split(text, "\n") {
		kind, data, ok := strings.Cut(strings.TrimRight(line, "\r"), ":")
		if !ok || (kind != "CINFO" && kind != "TINFO" && kind != "MSG") {
			continue
		}
		row, err := parseCSVLine(data)
		if err != nil {
			continue
		}
		switch kind {
		case "CINFO":
			if len(row) >= 3 {
				disc[row[0]] = row[2]
			}
		case "TINFO":
			if len(row) >= 4 {
				id, err := strconv.Atoi(row[0])
				if err != nil {
					continue
				}
				if fields[id] == nil {
					fields[id] = make(map[string]string)
				}
				fields[id][row[1]] = row[3]
			}
		case "MSG":
			if len(row) >= 4 && (row[0] == "2003" || row[0] == "3015" || row[0] == "5010") {
				msg := model.Clean(row[3])
				if msg != "" && !warnSet[msg] {
					warnSet[msg] = true
					warnings = append(warnings, msg)
				}
			}
		}
	}

	var ids []int
	for id := range fields {
		ids = append(ids, id)
	}
	sort.Ints(ids)

	var titles []model.Title
	for _, id := range ids {
		f := fields[id]
		sec, err := ParseSeconds(f["9"])
		if err != nil {
			continue
		}
		chaps, _ := strconv.Atoi(f["8"])
		size, _ := strconv.ParseInt(f["11"], 10, 64)
		src := f["16"]
		if src == "" {
			src = f["24"]
		}
		name := f["2"]
		if name == "" {
			name = f["49"]
		}
		titles = append(titles, model.Title{
			Number:   id,
			Seconds:  sec,
			Chapters: chaps,
			Source:   src,
			Segments: f["26"],
			Size:     size,
			Name:     name,
		})
	}
	if len(titles) == 0 {
		return InfoResult{Warnings: warnings}, errors.New("no readable titles in MakeMKV output")
	}

	label := disc["2"]
	if label == "" {
		label = disc["30"]
	}
	if label == "" {
		label = disc["32"]
	}
	alt := ""
	if disc["32"] != "" && disc["32"] != label {
		alt = disc["32"]
	}
	medium := disc["1"]
	if medium == "" {
		medium = "Disc"
	}
	gid := disc["61"]
	if !hex40Re.MatchString(gid) {
		// Older records can put the ID elsewhere. Break ties independently of map order.
		gid = ""
		for _, v := range disc {
			if hex40Re.MatchString(v) && (gid == "" || v < gid) {
				gid = v
			}
		}
	}
	return InfoResult{
		Label:        label,
		AltLabel:     alt,
		Medium:       medium,
		GlobalDiscID: strings.ToUpper(gid),
		Titles:       titles,
		Warnings:     warnings,
	}, nil
}

// ValidateExtractionOutput checks MakeMKV robot output for failure or confirmation codes.
func ValidateExtractionOutput(output string) error {
	saved := false
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "MSG:5003,") || strings.HasPrefix(line, "MSG:5004,") || strings.HasPrefix(line, "MSG:5037,") {
			if len(line) > 250 {
				line = line[:250]
			}
			return fmt.Errorf("MakeMKV reported failure: %s", line)
		}
		if strings.HasPrefix(line, "MSG:5005,") || strings.HasPrefix(line, "MSG:5036,") {
			row, err := parseCSVLine(strings.TrimPrefix(line, "MSG:"))
			if err == nil && len(row) >= 6 && row[5] == "1" {
				saved = true
			}
		}
	}
	if !saved {
		return errors.New("MakeMKV did not confirm one complete MKV")
	}
	return nil
}

// MapDVDSource resolves a physical DVD title number to its exact MakeMKV index in a scan.
// If MakeMKV outputs multiple distinct physical alias titles with identical chapter timings,
// prefer title.Number (or the lowest matching alias source). Duplicate matches sharing the
// same physical source number (e.g. multi-angle ambiguity) still return an error.
func MapDVDSource(title model.Title, aliases []int, scan []model.Title) (model.Title, error) {
	allowed := make(map[int]bool)
	if len(aliases) > 0 {
		for _, a := range aliases {
			allowed[a] = true
		}
	} else {
		allowed[title.Number] = true
	}
	tol := float64(title.Seconds) * 0.002
	if tol < 4 {
		tol = 4
	}
	bySource := make(map[int][]model.Title)
	for _, s := range scan {
		srcNum, err := strconv.Atoi(s.Source)
		if err != nil || !allowed[srcNum] {
			continue
		}
		diff := float64(s.Seconds - title.Seconds)
		if diff < 0 {
			diff = -diff
		}
		if diff <= tol {
			bySource[srcNum] = append(bySource[srcNum], s)
		}
	}
	if len(bySource) == 0 {
		return model.Title{}, fmt.Errorf("DVD title %d has 0 matching MakeMKV titles (check for read errors)", title.Number)
	}
	var srcNums []int
	for srcNum, matches := range bySource {
		if len(matches) != 1 {
			return model.Title{}, fmt.Errorf("DVD title %d (source %02d) has %d matching MakeMKV titles (check for duplicate angles)", title.Number, srcNum, len(matches))
		}
		srcNums = append(srcNums, srcNum)
	}
	if matches, ok := bySource[title.Number]; ok {
		return matches[0], nil
	}
	sort.Ints(srcNums)
	return bySource[srcNums[0]][0], nil
}

// ParseSeconds parses H:MM:SS (or H:MM:SS.fff) into whole seconds.
func ParseSeconds(stamp string) (int, error) {
	parts := strings.Split(strings.TrimSpace(stamp), ":")
	if len(parts) != 3 {
		return 0, fmt.Errorf("invalid duration %q", stamp)
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	s, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil || h < 0 || m < 0 || m >= 60 || s < 0 || s >= 60 || math.IsNaN(s) {
		return 0, fmt.Errorf("invalid duration %q", stamp)
	}
	tail := m*60 + int(s)
	if h > (math.MaxInt-tail)/3600 {
		return 0, fmt.Errorf("duration overflows seconds %q", stamp)
	}
	return h*3600 + tail, nil
}

func parseCSVLine(s string) ([]string, error) {
	// Decode MakeMKV escapes before CSV parsing. A lone backslash at
	// the end of a quoted field belongs to the value, not the delimiter.
	if strings.Contains(s, `\`) {
		var b strings.Builder
		quoted := false
		for i := 0; i < len(s); i++ {
			if s[i] == '"' {
				quoted = !quoted
			}
			if quoted && s[i] == '\\' && i+1 < len(s) {
				switch s[i+1] {
				case '\\':
					i++
				case '"':
					if i+2 < len(s) && !strings.HasPrefix(s[i+2:], `,"`) {
						b.WriteByte('"')
						i++
					}
				}
			}
			b.WriteByte(s[i])
		}
		s = b.String()
	}
	r := csv.NewReader(strings.NewReader(s))
	r.LazyQuotes = true
	return r.Read()
}

func tailMessages(output string, maxChars int) string {
	var msgs []string
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "MSG:") {
			msgs = append(msgs, line)
		}
	}
	text := strings.Join(msgs, "\n")
	if text == "" {
		text = strings.TrimSpace(output)
	}
	if len(text) > maxChars {
		return text[len(text)-maxChars:]
	}
	return text
}
