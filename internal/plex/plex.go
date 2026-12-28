package plex

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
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
	behindRe      = regexp.MustCompile(`(?i)\bbehind[ -]+the[ -]+scenes\b`)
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

// ParseEpisodeSpan accepts one episode (1–9999) or an increasing range of
// up to 21 episodes, with optional zero padding to four digits per endpoint.
func ParseEpisodeSpan(episode string) (start, end int, ok bool) {
	episode = strings.TrimSpace(episode)
	if !episodeNumRe.MatchString(episode) {
		return 0, 0, false
	}
	first, last, ranged := strings.Cut(episode, "-")
	start, _ = strconv.Atoi(first)
	if start == 0 {
		return 0, 0, false
	}
	if !ranged {
		return start, start, true
	}
	end, _ = strconv.Atoi(last)
	if end <= start || end-start > 20 {
		return 0, 0, false
	}
	return start, end, true
}

// RelativePath builds a Plex-compliant relative path:
//   - Bonus: <Movie or Show>/<Extra Type>/<Title>.mkv
//   - Movie:   <Movie Name>/<Movie Name>.mkv
//   - Episode: <Show Name>/Season <XX>/<Show Name> - S<XX>e<YY> - <Episode Name>.mkv
func RelativePath(kind, media, season, episode, episodeTitle string) (string, error) {
	name, err := Component(media)
	if err != nil {
		return "", err
	}
	switch kind {
	case "Extra", "DeletedScene":
		folder := "Other"
		if kind == "DeletedScene" {
			folder = "Deleted Scenes"
		} else if behindRe.MatchString(episodeTitle) {
			folder = "Behind The Scenes"
		}
		title, err := Component(episodeTitle)
		if err != nil {
			return "", err
		}
		file, err := Component(title + ".mkv")
		if err != nil {
			return "", err
		}
		return filepath.Join(name, folder, file), nil
	case "MainMovie":
		file, err := Component(name + ".mkv")
		if err != nil {
			return "", err
		}
		return filepath.Join(name, file), nil
	case "Episode":
		season = strings.TrimSpace(season)
		n1, n2, ok := ParseEpisodeSpan(episode)
		if !seasonNumRe.MatchString(season) || !ok {
			return "", errors.New("missing or invalid season/episode number")
		}
		sn := model.Pad2(strings.TrimLeft(season, "0"))
		if sn == "" {
			sn = "00"
		}
		code := fmt.Sprintf("S%se%02d", sn, n1)
		if n2 != n1 {
			code += fmt.Sprintf("-e%02d", n2)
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

// PublishContext publishes source to rootDir/rel without ever overwriting an existing file
// and with all destination operations anchored to a verified, opened parent directory FD
// beneath rootDir (immune to concurrent parent-directory symlink replacement).
// Copies always remain under a staging filename until committed atomically via linkat or
// renameat2(RENAME_NOREPLACE); if the destination filesystem supports neither primitive,
// publication fails closed rather than exposing a partial file at the final path.
// Context cancellation stops any copy in progress and cleans up temporary files.
func PublishContext(ctx context.Context, rootDir, source, rel string) error {
	return publishWithHooks(ctx, rootDir, source, rel, linkAt, renameAtNoReplace)
}

func publishWithHooks(
	ctx context.Context,
	rootDir, source, rel string,
	linkFn func(oldDirFD int, oldPath string, newDirFD int, newName string) error,
	renameNoReplaceFn func(oldDirFD int, oldPath string, newDirFD int, newName string) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return err
	}
	if _, err := SafeJoin(realRoot, rel); err != nil {
		return err
	}
	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return err
	}
	defer root.Close()

	if err := checkParents(root, rel, true); err != nil {
		return err
	}
	parentRel := filepath.Clean(filepath.Dir(rel))
	// Open the verified destination parent directory strictly through os.Root (openat2/RESOLVE_BENEATH)
	// and anchor every subsequent staging, hard-link, rename, and exclusive-create operation to its FD.
	parentDir, err := root.Open(parentRel)
	if err != nil {
		return err
	}
	defer parentDir.Close()
	parentInfo, err := parentDir.Stat()
	if err != nil {
		return err
	}
	if !parentInfo.IsDir() {
		return fmt.Errorf("destination parent %q is not a directory", parentRel)
	}
	parentFD := int(parentDir.Fd())

	baseName := filepath.Base(rel)
	if baseName == "" || baseName == "." || baseName == ".." || strings.ContainsRune(baseName, filepath.Separator) {
		return fmt.Errorf("invalid destination filename %q", rel)
	}

	// Fast fail if destination already exists before doing any work or cross-FS copying.
	if _, statErr := root.Lstat(rel); statErr == nil {
		return &os.LinkError{Op: "linkat", Old: source, New: rel, Err: os.ErrExist}
	} else if !os.IsNotExist(statErr) {
		return statErr
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	err = linkFn(atFDCWD, source, parentFD, baseName)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) && !isLinkUnsupported(err) {
		return err
	}

	// Same filesystem without hard-link support: try kernel-atomic RENAME_NOREPLACE anchored to parentFD.
	if isLinkUnsupported(err) {
		if err := ctx.Err(); err != nil {
			return err
		}
		renErr := renameNoReplaceFn(atFDCWD, source, parentFD, baseName)
		if renErr == nil {
			return nil
		}
		if isRenameNoReplaceUnsupported(renErr) {
			return fmt.Errorf("destination filesystem does not support atomic non-overwriting publish (neither hard-link nor RENAME_NOREPLACE): %w", renErr)
		}
		if !errors.Is(renErr, syscall.EXDEV) {
			return renErr
		}
	}

	// Cross-filesystem move: stage copy directly inside parentFD using an exclusive temp file,
	// then commit atomically inside parentFD via linkat or renameat2(RENAME_NOREPLACE).
	if err := ctx.Err(); err != nil {
		return err
	}
	tmpName, tmpFile, err := createStagingFileAt(parentFD)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			if err := unlinkAt(parentFD, tmpName); err != nil && !errors.Is(err, os.ErrNotExist) {
				// The destination may already be committed. Preserve the publication result.
				log.Printf("Warning: failed to remove temporary copy %q: %v", filepath.Join(realRoot, parentRel, tmpName), err)
			}
		}
	}()

	if err := copyFileToOpenFileContext(ctx, source, tmpFile); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err = linkFn(parentFD, tmpName, parentFD, baseName)
	if err == nil {
		return nil
	}
	if isLinkUnsupported(err) {
		if err := ctx.Err(); err != nil {
			return err
		}
		renErr := renameNoReplaceFn(parentFD, tmpName, parentFD, baseName)
		if renErr == nil {
			renamed = true // tmpName moved to baseName
			return nil
		}
		if isRenameNoReplaceUnsupported(renErr) {
			return fmt.Errorf("destination filesystem does not support atomic non-overwriting publish (neither hard-link nor RENAME_NOREPLACE): %w", renErr)
		}
		return renErr
	}
	return err
}

func createStagingFileAt(parentFD int) (string, *os.File, error) {
	var rnd [8]byte
	for attempt := 0; attempt < 16; attempt++ {
		rand.Read(rnd[:])
		name := ".disc-copy-" + hex.EncodeToString(rnd[:]) + ".part"
		f, err := openAtExclusive(parentFD, name)
		if err == nil {
			return name, f, nil
		}
		if !errors.Is(err, os.ErrExist) && !errors.Is(err, syscall.EEXIST) {
			return "", nil, err
		}
	}
	return "", nil, errors.New("could not create unique staging file")
}

func copyFileToOpenFileContext(ctx context.Context, src string, out *os.File) error {
	in, err := os.Open(src)
	if err != nil {
		out.Close()
		return err
	}
	defer in.Close()
	if err := copyStreamsContext(ctx, out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// OutputRootPath uses the same path cleaning as publication. The trailing
// directory component prevents a blocking open when the root points to a FIFO.
func OutputRootPath(dir string) string {
	return filepath.Clean(dir) + "/."
}

// DestinationExists reports whether the destination is a regular file. Treat
// non-regular files and unsafe parents as conflicts, never as completed rips.
func DestinationExists(rootDir, rel string) (bool, error) {
	root, err := os.OpenRoot(OutputRootPath(rootDir))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()
	if err := checkParents(root, rel, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	info, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("destination %q is not a regular file", rel)
	}
	return true, nil
}

func checkParents(root *os.Root, rel string, create bool) error {
	parent := filepath.Clean(filepath.Dir(rel))
	if parent == "." || parent == "" {
		return nil
	}
	parts := strings.Split(parent, string(filepath.Separator))
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = filepath.Join(cur, p)
		}
		info, err := root.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to follow symlinked directory component %q", cur)
			}
			if !info.IsDir() {
				return fmt.Errorf("destination parent %q is not a directory", cur)
			}
			continue
		}
		if !create || !os.IsNotExist(err) {
			return err
		}
		if mkErr := root.Mkdir(cur, 0o755); mkErr != nil && !os.IsExist(mkErr) {
			return mkErr
		}
		info, err = root.Lstat(cur)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("destination parent %q is not a regular directory", cur)
		}
	}
	return nil
}

func isLinkUnsupported(err error) bool {
	return errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.ENOSYS)
}

func isRenameNoReplaceUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOTSUP)
}

func copyStreamsContext(ctx context.Context, dst io.Writer, src io.Reader) error {
	buf := make([]byte, 256*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return ctx.Err()
			}
			return rerr
		}
	}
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
