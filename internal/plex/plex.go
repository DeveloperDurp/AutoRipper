package plex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

var (
	unsafeCharsRe = regexp.MustCompile(`[\\/:*?"<>|]+`)
	seasonNumRe   = regexp.MustCompile(`^[0-9]{1,4}$`)
	episodeNumRe  = regexp.MustCompile(`^[0-9]{1,4}(-[0-9]{1,4})?$`)
)

// Component sanitizes a single portable path component from a disc or catalog string.
func Component(value string) (string, error) {
	v := unsafeCharsRe.ReplaceAllString(model.Clean(value), " - ")
	v = strings.Join(strings.Fields(v), " ")
	v = strings.Trim(v, " .")
	if v == "" || v == "-" {
		return "", errors.New("empty or invalid media name")
	}
	if len([]byte(v)) > 255 {
		return "", fmt.Errorf("name too long: %s", v)
	}
	return v, nil
}

// RelativePath builds a Plex-compliant relative path:
//   - Movie:   <Movie Name>/<Movie Name>.mkv
//   - Episode: <Show Name>/Season <XX>/<Show Name> - S<XX>e<YY> - <Episode Name>.mkv
func RelativePath(kind, media, season, episode, episodeTitle string) (string, error) {
	name, err := Component(media)
	if err != nil {
		return "", err
	}
	switch kind {
	case "MainMovie":
		file, err := Component(name + ".mkv")
		if err != nil {
			return "", err
		}
		return filepath.Join(name, file), nil
	case "Episode":
		season = strings.TrimSpace(season)
		episode = strings.TrimSpace(episode)
		if !seasonNumRe.MatchString(season) || !episodeNumRe.MatchString(episode) {
			return "", errors.New("missing or invalid season/episode number")
		}
		sn := model.Pad2(strings.TrimLeft(season, "0"))
		if sn == "" {
			sn = "00"
		}
		parts := strings.Split(episode, "-")
		n1, _ := strconv.Atoi(parts[0])
		if n1 <= 0 {
			return "", errors.New("episode number must be >= 1")
		}
		code := fmt.Sprintf("S%se%02d", sn, n1)
		if len(parts) == 2 {
			n2, _ := strconv.Atoi(parts[1])
			if n2 <= n1 {
				return "", errors.New("invalid episode range")
			}
			code = fmt.Sprintf("S%se%02d-e%02d", sn, n1, n2)
		}
		epComp, err := Component(episodeTitle)
		if err != nil {
			return "", fmt.Errorf("episode title: %w", err)
		}
		file, err := Component(fmt.Sprintf("%s - %s - %s.mkv", name, code, epComp))
		if err != nil {
			return "", err
		}
		return filepath.Join(name, fmt.Sprintf("Season %s", sn), file), nil
	default:
		return "", fmt.Errorf("unsupported media kind %q", kind)
	}
}

// SafeJoin joins root + rel and guarantees the destination stays strictly inside root.
func SafeJoin(root, rel string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	dest := filepath.Join(absRoot, rel)
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return "", err
	}
	relCheck, err := filepath.Rel(absRoot, absDest)
	if err != nil || relCheck == "." || strings.HasPrefix(relCheck, "..") {
		return "", fmt.Errorf("destination outside output folder: %s", rel)
	}
	return absDest, nil
}

// Publish atomically publishes source to destination without ever replacing an existing file.
// Uses hard-link first and falls back to a staged copy across filesystems (EXDEV).
func Publish(source, destination string) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	err := os.Link(source, destination)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	stagingDir, err := os.MkdirTemp(filepath.Dir(destination), ".disc-copy-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stagingDir)
	local := filepath.Join(stagingDir, "output.part")
	if err := copyFile(source, local); err != nil {
		return err
	}
	return os.Link(local, destination)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Verifier checks an extracted MKV against expected runtime and optional DVD chapters.
type Verifier interface {
	Verify(ctx context.Context, path string, title model.Title) error
}

// FFProbeVerifier verifies MKVs using the `ffprobe` CLI.
type FFProbeVerifier struct{}

type ffprobeOutput struct {
	Streams  []struct{ CodecName string `json:"codec_name"` } `json:"streams"`
	Format   struct{ Duration string `json:"duration"` }     `json:"format"`
	Chapters []struct{ StartTime string `json:"start_time"` } `json:"chapters"`
}

func (FFProbeVerifier) Verify(ctx context.Context, path string, title model.Title) error {
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name:format=duration:chapter=start_time",
		"-of", "json", path,
	)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("ffprobe failed: %w", err)
	}
	return VerifyFFProbeJSON(out, title)
}

// VerifyFFProbeJSON validates ffprobe JSON output against expected duration and DVD chapters.
func VerifyFFProbeJSON(raw []byte, title model.Title) error {
	var info ffprobeOutput
	if err := json.Unmarshal(raw, &info); err != nil {
		return fmt.Errorf("parse ffprobe JSON: %w", err)
	}
	if len(info.Streams) == 0 {
		return errors.New("no video stream found in extracted MKV")
	}
	dur, err := strconv.ParseFloat(info.Format.Duration, 64)
	if err != nil || math.IsNaN(dur) || math.IsInf(dur, 0) || dur <= 0 {
		return fmt.Errorf("invalid MKV duration %q", info.Format.Duration)
	}
	tol := float64(title.Seconds) * 0.002
	if tol < 4 {
		tol = 4
	}
	if math.Abs(dur-float64(title.Seconds)) > tol {
		return fmt.Errorf("expected video lasting %s, got %.1fs", model.FormatRuntime(title.Seconds), dur)
	}
	if len(title.Parts) >= 2 {
		if len(info.Chapters) < len(title.Parts) {
			return errors.New("missing DVD chapter markers in extracted MKV")
		}
		var offset float64
		for idx := 0; idx < len(title.Parts)-1; idx++ {
			offset += float64(title.Parts[idx]) / 90000.0
			marker, err := strconv.ParseFloat(info.Chapters[idx+1].StartTime, 64)
			if err != nil || math.IsNaN(marker) {
				return errors.New("invalid chapter marker timestamp")
			}
			d1 := math.Abs(marker - offset)
			d2 := math.Abs(marker - offset*1.001) // 29.97 vs 30 fps navigation timing
			if math.Min(d1, d2) > 1.5 {
				return errors.New("DVD chapter markers do not match the selected title")
			}
		}
	}
	return nil
}
