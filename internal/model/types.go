package model

import (
	"fmt"
	"strings"
)

// Match rank tiers ordered from lowest to highest confidence.
const (
	RankMovieRuntime     = 1
	RankFlatAmbiguous    = 100
	RankFlatCorroborated = 200
	RankSubseqPossible   = 250 // Non-flat Play All subsequence runtime match needing verification (250..299).
	RankFlatLikely       = 450
	RankSubseqLikely     = 460 // Unambiguous non-flat Play All subsequence runtime match (460..499).
	RankDiscRuntime      = 500
	RankDVDSource        = 900
	RankCatalog          = 1000
	RankDiscID           = 1001
)

// ToleranceSeconds is the allowed runtime difference between pressings/scanners.
const ToleranceSeconds = 3

// Title represents a single title discovered on a DVD or Blu-ray.
type Title struct {
	Number   int      `json:"number"`
	Seconds  int      `json:"seconds"`
	Chapters int      `json:"chapters"`
	Source   string   `json:"source,omitempty"`
	Segments string   `json:"segments,omitempty"`
	Size     int64    `json:"size,omitempty"`
	Parts    []uint64 `json:"parts,omitempty"` // DVD chapter durations in 90 kHz ticks.
	CellSig  string   `json:"-"`               // Physical DVD VTS + played cell sector signature for alias proof.
	Name     string   `json:"name,omitempty"`
	Aliases  []int    `json:"aliases,omitempty"` // Physical DVD title IDs sharing identical chapter timings.
}

func IsBonus(kind string) bool {
	return kind == "Extra" || kind == "DeletedScene"
}

// Match represents a catalog identification for a title.
type Match struct {
	Kind    string `json:"kind"` // "Episode", "MainMovie", "Extra", "DeletedScene", etc.
	Media   string `json:"media"`
	Title   string `json:"title"`
	Year    string `json:"year,omitempty"`
	Season  string `json:"season,omitempty"`
	Episode string `json:"episode,omitempty"`
}

// Describe formats a human-readable label for a match at the given confidence rank.
func (m Match) Describe(rank int) string {
	if m.Kind == "Episode" && m.Season != "" && m.Episode != "" {
		if rank < RankFlatAmbiguous {
			return fmt.Sprintf("Season %s - %s", m.Season, m.Title)
		}
		return fmt.Sprintf("S%sE%s %s", Pad2(m.Season), Pad2(m.Episode), m.Title)
	}
	if m.Kind == "MainMovie" {
		name := m.Media
		if m.Year != "" {
			name = fmt.Sprintf("%s (%s)", m.Media, m.Year)
		}
		if m.Title == m.Media || m.Title == "" {
			return name
		}
		return fmt.Sprintf("%s - %s", name, m.Title)
	}
	return fmt.Sprintf("%s: %s", m.Kind, m.Title)
}

// Pad2 zero-pads numeric strings up to 2 digits (preserving ranges like "1-2" -> "01-02").
func Pad2(s string) string {
	if strings.Contains(s, "-") {
		parts := strings.SplitN(s, "-", 2)
		return Pad2(parts[0]) + "-" + Pad2(parts[1])
	}
	if len(s) == 1 && s[0] >= '0' && s[0] <= '9' {
		return "0" + s
	}
	return s
}

// FormatRuntime formats seconds as H:MM:SS.
func FormatRuntime(total int) string {
	if total < 0 {
		total = 0
	}
	h := total / 3600
	m := (total / 60) % 60
	s := total % 60
	return fmt.Sprintf("%d:%02d:%02d", h, m, s)
}

// Clean strips non-printable characters and trims surrounding whitespace.
func Clean(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= 32 && r != 127 {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	return strings.TrimSpace(b.String())
}

// DriveProps holds Linux device metadata discovered from udev/blkid/sysfs.
type DriveProps struct {
	Device    string `json:"device"`
	DiskSeq   string `json:"diskSeq,omitempty"`
	FSUUID    string `json:"fsUuid,omitempty"`
	FSLabel   string `json:"fsLabel,omitempty"`
	VolumeSet string `json:"volumeSet,omitempty"`
	IsDVD     bool   `json:"isDvd"`
	IsBluRay  bool   `json:"isBluRay"`
	HasMedia  bool   `json:"hasMedia"`
}

// Suggestion represents a single title presented to the UI with its suggested Plex mapping.
type Suggestion struct {
	Title           Title   `json:"title"`
	Selected        bool    `json:"selected"`
	Hidden          bool    `json:"hidden"` // Short (< 8m) unidentified title hidden by default.
	IsPlayAll       bool    `json:"isPlayAll,omitempty"`
	PlayAllIndex    int     `json:"playAllIndex,omitempty"`    // 1-based position within the Play All sequence.
	PlayAllCount    int     `json:"playAllCount,omitempty"`    // Total titles in the Play All sequence.
	EpisodeHint     bool    `json:"episodeHint,omitempty"`     // Heuristic likely-episode hint when catalog has no match.
	FromDiscHistory bool    `json:"fromDiscHistory,omitempty"` // Restored from confirmed mapping on this physical disc.
	Confidence      string  `json:"confidence"`                // "catalog", "likely", "possible", "ambiguous", "disc_label", "unidentified"
	ConfidenceRank  int     `json:"confidenceRank"`
	StatusLabel     string  `json:"statusLabel"`
	Ambiguous       []Match `json:"ambiguous,omitempty"`
	Kind            string  `json:"kind"`                    // "Episode", "MainMovie", "Extra", "DeletedScene", ""
	CatalogParent   string  `json:"catalogParent,omitempty"` // Original grouping across confirmed edits and reloads.
	Media           string  `json:"media"`
	Season          string  `json:"season"`
	Episode         string  `json:"episode"`
	EpisodeTitle    string  `json:"episodeTitle"`
	PlexPath        string  `json:"plexPath,omitempty"`
	Exists          bool    `json:"exists"`
}

// CatalogEpisode represents one episode from TheDiscDB or TVMaze for the UI sequence picker.
type CatalogEpisode struct {
	Season  string `json:"season"`
	Episode string `json:"episode"`
	Title   string `json:"title"`
	Seconds int    `json:"seconds,omitempty"`
	Exists  bool   `json:"exists,omitempty"`
}

// DiscScan holds the full result of scanning a disc and matching against TheDiscDB.
type DiscScan struct {
	ScanID         string           `json:"scanId,omitempty"`
	Device         string           `json:"device"`
	Medium         string           `json:"medium"` // "DVD" or "Blu-ray disc"
	Label          string           `json:"label"`
	AltLabel       string           `json:"altLabel,omitempty"`
	GlobalDiscID   string           `json:"globalDiscId,omitempty"`
	FSUUID         string           `json:"fsUuid,omitempty"`
	DiskSeq        string           `json:"diskSeq,omitempty"`
	NativeDVD      bool             `json:"nativeDvd"`
	Season         int              `json:"season,omitempty"`
	DiscNumber     int              `json:"discNumber,omitempty"`
	QueryTitle     string           `json:"queryTitle"`
	CatalogMedia   string           `json:"catalogMedia,omitempty"`
	CatalogMatches int              `json:"catalogMatches"`
	CatalogSource  string           `json:"catalogSource,omitempty"` // "live", "cache", "tvmaze", "tvmaze-cache", "none", "error"
	CatalogError   string           `json:"catalogError,omitempty"`
	Warnings       []string         `json:"warnings,omitempty"`
	Titles         []Title          `json:"titles"`
	PhysicalTitles []Title          `json:"-"`
	PlayAllNumber  int              `json:"playAllNumber,omitempty"`
	OrderNumbers   []int            `json:"orderNumbers,omitempty"`
	SeasonEpisodes []CatalogEpisode `json:"seasonEpisodes,omitempty"`
	Suggestions    []Suggestion     `json:"suggestions"`
}

// ExtractItem is one user-confirmed (or edited) title to extract.
type ExtractItem struct {
	TitleNumber  int    `json:"titleNumber"`
	Kind         string `json:"kind"` // "Episode", "MainMovie", "Extra", or "DeletedScene"
	Media        string `json:"media"`
	Season       string `json:"season,omitempty"`
	Episode      string `json:"episode,omitempty"`
	EpisodeTitle string `json:"episodeTitle,omitempty"`
}

// ExtractRequest is sent by the UI when clicking Extract.
type ExtractRequest struct {
	ScanID    string        `json:"scanId"`
	Items     []ExtractItem `json:"items"`
	AutoEject *bool         `json:"autoEject,omitempty"`
}

// ProgressState describes live extraction progress.
type ProgressState struct {
	Active       bool     `json:"active"`
	CurrentIndex int      `json:"currentIndex"`
	TotalItems   int      `json:"totalItems"`
	CurrentTitle string   `json:"currentTitle"`
	CurrentDest  string   `json:"currentDest"`
	TitlePercent float64  `json:"titlePercent"`
	TotalPercent float64  `json:"totalPercent"`
	Completed    []string `json:"completed,omitempty"`
	Skipped      []string `json:"skipped,omitempty"`
	Failed       []string `json:"failed,omitempty"`
}

// AppState is the full snapshot pushed over /api/state and SSE /api/events.
type AppState struct {
	Version    string        `json:"version,omitempty"`
	InstanceID string        `json:"instanceId,omitempty"`
	Revision   uint64        `json:"revision,omitempty"`
	Phase      string        `json:"phase"` // "idle", "scanning", "ready", "extracting", "done", "error"
	Message    string        `json:"message"`
	OutputDir  string        `json:"outputDir"`
	AutoScan   bool          `json:"autoScan"`
	AutoEject  bool          `json:"autoEject"`
	DrivePath  string        `json:"drivePath,omitempty"`
	Scan       *DiscScan     `json:"scan,omitempty"`
	Progress   ProgressState `json:"progress"`
	Logs       []string      `json:"logs,omitempty"`
	UpdatedAt  string        `json:"updatedAt"`
}
