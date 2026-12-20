package catalog

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
	"gitlab.durp.info/durfy/apps/autoripper/internal/plex"
)

var ordinals = map[string]int{
	"first": 1, "one": 1, "second": 2, "two": 2, "third": 3, "three": 3,
	"fourth": 4, "four": 4, "fifth": 5, "five": 5, "sixth": 6, "six": 6,
	"seventh": 7, "seven": 7, "eighth": 8, "eight": 8, "ninth": 9, "nine": 9,
	"tenth": 10, "ten": 10,
}

const ordWords = `first|one|second|two|third|three|fourth|four|fifth|five|sixth|six|seventh|seven|eighth|eight|ninth|nine|tenth|ten`

var (
	underscoresRe   = regexp.MustCompile(`_+`)
	titleSplitRe    = regexp.MustCompile(`(?i)[\s:(.-]+(?:(?:the\s+)?complete\s+(?:series|(?:` + ordWords + `|\d+(?:st|nd|rd|th)?)\s+season)|(?:` + ordWords + `|\d+(?:st|nd|rd|th)?)\s+season|s(?:eason)?\s*(?:\d+(?:d\d+)?|` + ordWords + `)|d(?:is[ck])?\s*\d+|blu[ -]?ray|dvd|uhd|4k|bd\d*)\b`)
	yearSuffixRe    = regexp.MustCompile(`\s+\((?:19|20)\d\d\)$`)
	seasonNumRe     = regexp.MustCompile(`(?i)\bS(?:eason)?\s*(\d+)`)
	seasonOrdRe     = regexp.MustCompile(`(?i)\b(?:(` + ordWords + `)\s+season|season\s+(` + ordWords + `))\b`)
	discWordNumRe   = regexp.MustCompile(`(?i)(?:^|[^a-z])dis[ck][\s.#-]*(\d+)\b`)
	discNumRe       = regexp.MustCompile(`(?i)(?:^|[\s_\d(]|S\d+-)D\s*(\d+)\b`)
	discOrdRe       = regexp.MustCompile(`(?i)\bdis[ck]\s+(` + ordWords + `)\b`)
	genericNameRe   = regexp.MustCompile(`^[A-Z]?\d+$`)
	numericSourceRe = regexp.MustCompile(`^\d+$`)
	plexEpisodeRe   = regexp.MustCompile(`(?i)\bS(\d{1,4})E(\d{1,4})(?:-E(\d{1,4}))?\b`)
)

// ConfirmedEpisode records a user-confirmed episode mapping for a specific title on the active disc.
type ConfirmedEpisode struct {
	Season  string
	EpStart int
	EpEnd   int
}

// MatchOptions provides extra disc and library context for catalog matching.
type MatchOptions struct {
	Season                 int
	DiscNumber             int
	GlobalDiscID           string
	PlayAllNum             int
	NativeDVD              bool
	ExistingEpisodes       map[int]bool
	ConfirmedStartEp       int
	ConfirmedTitleEpisodes map[int]ConfirmedEpisode // title.Number -> confirmed episode mapping on this physical disc.
}

// BuildOptions provides extra metadata for suggestion construction and zero-DB heuristics.
type BuildOptions struct {
	Label            string
	FallbackMedia    string
	OutputDir        string
	Season           int
	DiscNumber       int
	CatalogSource    string
	ExistingEpisodes map[int]bool
}

// TitleHint extracts a clean movie or series title from a disc label.
func TitleHint(label string) string {
	s := underscoresRe.ReplaceAllString(label, " ")
	if loc := titleSplitRe.FindStringIndex(s); loc != nil {
		s = s[:loc[0]]
	}
	s = strings.Trim(s, " -:")
	s = yearSuffixRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "", "disc", "dvd", "blu ray", "video ts", "bdmv":
		return ""
	}
	return s
}

// ParseSeason extracts a season number from numeric ("S03", "Season 3") or ordinal ("Third Season") text.
func ParseSeason(tags string) int {
	tags = strings.ReplaceAll(tags, "_", " ")
	if m := seasonNumRe.FindStringSubmatch(tags); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	if m := seasonOrdRe.FindStringSubmatch(tags); len(m) == 3 {
		word := m[1]
		if word == "" {
			word = m[2]
		}
		return ordinals[strings.ToLower(word)]
	}
	return 0
}

// ParseDiscNumber extracts a disc number ("Disc 2", "D2", "S5D2", "(Disc 1)", or "Disc Two").
func ParseDiscNumber(tags string) int {
	tags = strings.ReplaceAll(tags, "_", " ")
	if m := discWordNumRe.FindStringSubmatch(tags); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	if m := discNumRe.FindStringSubmatch(tags); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	if m := discOrdRe.FindStringSubmatch(tags); len(m) == 2 {
		return ordinals[strings.ToLower(m[1])]
	}
	return 0
}

// ScanExistingEpisodes inspects <outputDir>/<media>/Season <XX>/ for already-ripped MKV episodes
// using os.OpenRoot containment (refusing symlinks escaping outputDir at any directory level)
// and returns the set of existing episode numbers for regular seasons (season > 0).
func ScanExistingEpisodes(outputDir, media string, season int) map[int]bool {
	if season <= 0 {
		return nil
	}
	return ScanExistingSeason(outputDir, media, season)
}

// ScanExistingSeason inspects <outputDir>/<media>/Season <XX>/ (including Season 00 specials)
// using os.OpenRoot containment and returns the set of existing episode numbers for that season.
func ScanExistingSeason(outputDir, media string, season int) map[int]bool {
	return scanExistingSeason(outputDir, media, season)
}

func scanExistingSeason(outputDir, media string, season int) map[int]bool {
	if outputDir == "" || strings.TrimSpace(media) == "" || season < 0 {
		return nil
	}
	mediaComp, err := plex.Component(media)
	if err != nil {
		return nil
	}
	seasonDirName := fmt.Sprintf("Season %s", model.Pad2(strconv.Itoa(season)))
	relDir := filepath.Join(mediaComp, seasonDirName)
	if _, err := plex.SafeJoin(outputDir, relDir); err != nil {
		return nil
	}
	root, err := os.OpenRoot(outputDir)
	if err != nil {
		return nil
	}
	defer root.Close()
	for _, p := range []string{mediaComp, relDir} {
		info, err := root.Lstat(p)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil
		}
	}
	dirFile, err := root.Open(relDir)
	if err != nil {
		return nil
	}
	defer dirFile.Close()
	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		return nil
	}
	existing := make(map[int]bool)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".mkv") {
			continue
		}
		m := plexEpisodeRe.FindStringSubmatch(e.Name())
		if len(m) < 3 {
			continue
		}
		sn, err1 := strconv.Atoi(m[1])
		ep1, err2 := strconv.Atoi(m[2])
		if err1 != nil || err2 != nil || sn != season || ep1 <= 0 {
			continue
		}
		existing[ep1] = true
		if m[3] != "" {
			if ep2, err := strconv.Atoi(m[3]); err == nil && ep2 > ep1 && ep2-ep1 <= 20 {
				for ep := ep1 + 1; ep <= ep2; ep++ {
					existing[ep] = true
				}
			}
		}
	}
	if len(existing) == 0 {
		return nil
	}
	return existing
}

const (
	maxEpisodeNumber = 9999
	maxEpisodeSpan   = 20
)

// ParseEpisodeSpan parses an episode number or bounded range ("1", "01", "1-2") into [start, end].
func ParseEpisodeSpan(ep string) (start, end int, ok bool) {
	return parseEpisodeSpan(ep)
}

func parseEpisodeSpan(ep string) (start, end int, ok bool) {
	ep = strings.TrimSpace(ep)
	if ep == "" {
		return 0, 0, false
	}
	parts := strings.SplitN(ep, "-", 2)
	s, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || s <= 0 || s > maxEpisodeNumber {
		return 0, 0, false
	}
	e := s
	if len(parts) == 2 {
		v, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || v < s || v > maxEpisodeNumber || v-s > maxEpisodeSpan {
			return 0, 0, false
		}
		e = v
	}
	return s, e, true
}

func parseEpisodeIdentity(entry EntryNode) (snInt int, snNorm, epStr string, epStart, epEnd int, ok bool) {
	if entry.Item == nil || entry.Item.Type != "Episode" || strings.TrimSpace(entry.Item.Title) == "" {
		return 0, "", "", 0, 0, false
	}
	rawSeason := strings.TrimSpace(entry.Item.Season)
	if rawSeason == "" {
		return 0, "", "", 0, 0, false
	}
	snNorm = strings.TrimLeft(rawSeason, "0")
	if snNorm == "" {
		snNorm = "0"
	}
	var err error
	snInt, err = strconv.Atoi(snNorm)
	if err != nil || snInt < 0 || snInt > maxEpisodeNumber {
		return 0, "", "", 0, 0, false
	}
	epStr = strings.TrimSpace(entry.Item.Episode)
	epStart, epEnd, ok = parseEpisodeSpan(epStr)
	if !ok {
		return 0, "", "", 0, 0, false
	}
	return snInt, snNorm, epStr, epStart, epEnd, true
}

func parseUsableEpisode(entry EntryNode) (snInt int, snNorm, epStr string, epStart, epEnd, dur int, ok bool) {
	snInt, snNorm, epStr, epStart, epEnd, ok = parseEpisodeIdentity(entry)
	if !ok {
		return 0, "", "", 0, 0, 0, false
	}
	if strings.TrimSpace(entry.Duration) != "" {
		parsed, err := makemkv.ParseSeconds(entry.Duration)
		if err != nil || parsed < 300 {
			return 0, "", "", 0, 0, 0, false
		}
		dur = parsed
	}
	return snInt, snNorm, epStr, epStart, epEnd, dur, true
}

// parseShortDurationEpisode parses an Episode entry with valid metadata whose catalog duration
// is a non-zero short placeholder (< 5 minutes, e.g. a 7-second mis-tagged playlist on TheDiscDB).
// Such entries are never treated as valid runtimes and never count toward HasSeasonEpisodes on
// their own, but can recover missing episode metadata in a season that already has real episodes.
func parseShortDurationEpisode(entry EntryNode) (snInt int, snNorm, epStr string, epStart, epEnd int, ok bool) {
	snInt, snNorm, epStr, epStart, epEnd, ok = parseEpisodeIdentity(entry)
	if !ok {
		return 0, "", "", 0, 0, false
	}
	rawDur := strings.TrimSpace(entry.Duration)
	if rawDur == "" {
		return 0, "", "", 0, 0, false
	}
	parsed, err := makemkv.ParseSeconds(rawDur)
	if err != nil || parsed <= 0 || parsed >= 300 {
		return 0, "", "", 0, 0, false
	}
	return snInt, snNorm, epStr, epStart, epEnd, true
}

// HasEpisodeGap reports whether eps has an internal episode numbering gap within any season
// (e.g. S08E05 followed by S08E07). Season transitions (e.g. S01E10 -> S02E01) are not gaps.
func HasEpisodeGap(eps []model.CatalogEpisode) bool {
	var prevSeason string
	prevEnd := 0
	for _, ep := range eps {
		start, end, ok := parseEpisodeSpan(ep.Episode)
		if !ok {
			continue
		}
		sn := normalizeSeasonStr(ep.Season)
		if sn == prevSeason && prevEnd > 0 && start != prevEnd+1 {
			return true
		}
		prevSeason = sn
		prevEnd = end
	}
	return false
}

// HasSeasonEpisodes reports whether any node in nodes contains usable Episode entries
// (valid episode span and either empty metadata-only duration or duration >= 5 minutes)
// for season (or any season when season <= 0).
func HasSeasonEpisodes(nodes []MediaNode, season int) bool {
	want := ""
	if season > 0 {
		want = strconv.Itoa(season)
	}
	for _, media := range nodes {
		for _, rel := range media.Releases {
			for _, disc := range rel.Discs {
				for _, entry := range disc.Titles {
					_, snNorm, _, _, _, _, ok := parseUsableEpisode(entry)
					if !ok {
						continue
					}
					if want != "" && snNorm != want {
						continue
					}
					return true
				}
			}
		}
	}
	return false
}

// CanonicalMediaTitle returns the first non-empty canonical title from catalog nodes.
func CanonicalMediaTitle(nodes []MediaNode) string {
	for _, n := range nodes {
		if t := strings.TrimSpace(n.Title); t != "" {
			return t
		}
	}
	return ""
}

// ExtractSeasonEpisodes builds an ordered episode list for the UI picker from catalog nodes.
// When the preferred standard release is missing individual episodes (due to a corrupted short
// duration or omitted disc), missing non-overlapping episodes are supplemented from sibling
// releases of the same show (e.g. another edition, TVMaze, or extended cuts with duration cleared)
// and short-duration metadata entries within the same release.
func ExtractSeasonEpisodes(nodes []MediaNode, season int, outputDir string) (string, []model.CatalogEpisode) {
	mediaTitle := CanonicalMediaTitle(nodes)
	if mediaTitle == "" {
		return "", nil
	}

	type releaseCandidate struct {
		mediaTitle  string
		mediaYear   int
		relTitle    string
		isAltCut    bool
		hasRuntimes bool
		eps         []model.CatalogEpisode
		shortEps    []model.CatalogEpisode
	}

	wantSeason := ""
	if season > 0 {
		wantSeason = strconv.Itoa(season)
	}

	var candidates []*releaseCandidate
	var best *releaseCandidate
	isBetter := func(cand, cur *releaseCandidate) bool {
		if cur == nil {
			return true
		}
		if cur.isAltCut != cand.isAltCut {
			return !cand.isAltCut
		}
		if cur.hasRuntimes != cand.hasRuntimes {
			return cand.hasRuntimes
		}
		curTVMaze := cur.relTitle == "TVMaze Episode Guide"
		candTVMaze := cand.relTitle == "TVMaze Episode Guide"
		if curTVMaze != candTVMaze {
			return !candTVMaze
		}
		return len(cand.eps) > len(cur.eps)
	}

	for _, media := range nodes {
		mt := strings.TrimSpace(media.Title)
		if mt == "" {
			mt = mediaTitle
		}
		for _, rel := range media.Releases {
			byKey := make(map[string]model.CatalogEpisode)
			shortByKey := make(map[string]model.CatalogEpisode)
			type epSort struct {
				sn    int
				epNum int
				key   string
			}
			var keys []epSort
			var shortKeys []epSort
			usableSeasons := make(map[int]bool)
			hasRuntimes := false

			for _, disc := range rel.Discs {
				for _, entry := range disc.Titles {
					snInt, snNorm, epStr, epInt, _, dur, ok := parseUsableEpisode(entry)
					if !ok {
						sSnInt, sSnNorm, sEpStr, sEpInt, _, sOK := parseShortDurationEpisode(entry)
						if !sOK || (wantSeason != "" && sSnNorm != wantSeason) {
							continue
						}
						sk := fmt.Sprintf("%d:%d", sSnInt, sEpInt)
						scand := model.CatalogEpisode{
							Season:  sSnNorm,
							Episode: sEpStr,
							Title:   strings.TrimSpace(entry.Item.Title),
							Seconds: 0,
						}
						if prev, exists := shortByKey[sk]; exists {
							if isExtendedTitle(prev.Title) && !isExtendedTitle(scand.Title) {
								shortByKey[sk] = scand
							}
							continue
						}
						shortByKey[sk] = scand
						shortKeys = append(shortKeys, epSort{sn: sSnInt, epNum: sEpInt, key: sk})
						continue
					}
					if wantSeason != "" && snNorm != wantSeason {
						continue
					}
					if dur > 0 {
						hasRuntimes = true
						usableSeasons[snInt] = true
					}
					k := fmt.Sprintf("%d:%d", snInt, epInt)
					cand := model.CatalogEpisode{
						Season:  snNorm,
						Episode: epStr,
						Title:   strings.TrimSpace(entry.Item.Title),
						Seconds: dur,
					}
					if prev, exists := byKey[k]; exists {
						// Prefer standard broadcast cut over extended/producer cut when duplicate epNum exists.
						if isExtendedTitle(prev.Title) && !isExtendedTitle(cand.Title) {
							byKey[k] = cand
						}
						continue
					}
					byKey[k] = cand
					keys = append(keys, epSort{sn: snInt, epNum: epInt, key: k})
				}
			}
			if len(keys) == 0 {
				continue
			}
			sort.Slice(keys, func(i, j int) bool {
				if keys[i].sn != keys[j].sn {
					return keys[i].sn < keys[j].sn
				}
				return keys[i].epNum < keys[j].epNum
			})
			eps := make([]model.CatalogEpisode, 0, len(keys))
			for _, k := range keys {
				eps = append(eps, byKey[k.key])
			}
			sort.Slice(shortKeys, func(i, j int) bool {
				if shortKeys[i].sn != shortKeys[j].sn {
					return shortKeys[i].sn < shortKeys[j].sn
				}
				return shortKeys[i].epNum < shortKeys[j].epNum
			})
			var shortEps []model.CatalogEpisode
			for _, k := range shortKeys {
				if usableSeasons[k.sn] {
					shortEps = append(shortEps, shortByKey[k.key])
				}
			}
			rc := &releaseCandidate{
				mediaTitle:  mt,
				mediaYear:   media.Year,
				relTitle:    rel.Title,
				isAltCut:    isExtendedTitle(rel.Title),
				hasRuntimes: hasRuntimes,
				eps:         eps,
				shortEps:    shortEps,
			}
			candidates = append(candidates, rc)
			if isBetter(rc, best) {
				best = rc
			}
		}
	}
	if best == nil {
		return mediaTitle, nil
	}

	// Build merged episode list starting from best, then supplement missing non-overlapping
	// episodes from same-show sibling releases and same-release short-duration metadata entries.
	merged := make([]model.CatalogEpisode, 0, len(best.eps))
	covered := make(map[int]map[int]bool)
	tryAdd := func(ep model.CatalogEpisode, keepSeconds bool) {
		snInt, err := strconv.Atoi(normalizeSeasonStr(ep.Season))
		if err != nil || snInt < 0 {
			return
		}
		epStart, epEnd, ok := parseEpisodeSpan(ep.Episode)
		if !ok {
			return
		}
		if covered[snInt] == nil {
			covered[snInt] = make(map[int]bool)
		}
		for n := epStart; n <= epEnd; n++ {
			if covered[snInt][n] {
				return
			}
		}
		for n := epStart; n <= epEnd; n++ {
			covered[snInt][n] = true
		}
		if !keepSeconds {
			ep.Seconds = 0
		}
		merged = append(merged, ep)
	}
	for _, ep := range best.eps {
		tryAdd(ep, true)
	}

	// 1. Other non-alt-cut releases with runtimes (preserve standard runtimes; clear extended-cut episode runtimes).
	for _, rc := range candidates {
		if rc == best || rc.isAltCut || !rc.hasRuntimes || !sameShowIdentity(best.mediaTitle, best.mediaYear, best.relTitle == "TVMaze Episode Guide", rc.mediaTitle, rc.mediaYear, rc.relTitle == "TVMaze Episode Guide") {
			continue
		}
		for _, ep := range rc.eps {
			tryAdd(ep, !isExtendedTitle(ep.Title))
		}
	}
	// 2. Same-release short-duration metadata entries (duration cleared) run before metadata-only
	// guides like TVMaze so disc-level combined spans (e.g. E01-02) are preserved instead of split.
	for _, ep := range best.shortEps {
		tryAdd(ep, false)
	}
	// 2b. Compatible non-alt-cut sibling short-duration metadata entries (duration cleared) before TVMaze.
	for _, rc := range candidates {
		if rc == best || rc.isAltCut || len(rc.shortEps) == 0 || !sameShowIdentity(best.mediaTitle, best.mediaYear, best.relTitle == "TVMaze Episode Guide", rc.mediaTitle, rc.mediaYear, rc.relTitle == "TVMaze Episode Guide") {
			continue
		}
		for _, ep := range rc.shortEps {
			tryAdd(ep, false)
		}
	}
	// 3. Other non-alt-cut metadata-only releases (e.g. TVMaze Episode Guide).
	for _, rc := range candidates {
		if rc == best || rc.isAltCut || rc.hasRuntimes || !sameShowIdentity(best.mediaTitle, best.mediaYear, best.relTitle == "TVMaze Episode Guide", rc.mediaTitle, rc.mediaYear, rc.relTitle == "TVMaze Episode Guide") {
			continue
		}
		for _, ep := range rc.eps {
			tryAdd(ep, false)
		}
	}
	// 4. Alt-cut releases of the same show (e.g. Superfan Extended Episodes) with duration cleared.
	for _, rc := range candidates {
		if rc == best || !rc.isAltCut || !sameShowIdentity(best.mediaTitle, best.mediaYear, best.relTitle == "TVMaze Episode Guide", rc.mediaTitle, rc.mediaYear, rc.relTitle == "TVMaze Episode Guide") {
			continue
		}
		for _, ep := range rc.eps {
			tryAdd(ep, false)
		}
	}

	sort.Slice(merged, func(i, j int) bool {
		si, _ := strconv.Atoi(normalizeSeasonStr(merged[i].Season))
		sj, _ := strconv.Atoi(normalizeSeasonStr(merged[j].Season))
		if si != sj {
			return si < sj
		}
		ei, _, _ := parseEpisodeSpan(merged[i].Episode)
		ej, _, _ := parseEpisodeSpan(merged[j].Episode)
		return ei < ej
	})

	// Mark episodes already present in outputDir (requiring full coverage of multi-episode spans).
	if outputDir != "" {
		existingBySeason := make(map[int]map[int]bool)
		for i := range merged {
			snInt, err := strconv.Atoi(merged[i].Season)
			if err != nil || snInt < 0 {
				continue
			}
			ex, loaded := existingBySeason[snInt]
			if !loaded {
				ex = scanExistingSeason(outputDir, best.mediaTitle, snInt)
				existingBySeason[snInt] = ex
			}
			if epStart, epEnd, ok := parseEpisodeSpan(merged[i].Episode); ok && len(ex) > 0 {
				allCovered := true
				for ep := epStart; ep <= epEnd; ep++ {
					if !ex[ep] {
						allCovered = false
						break
					}
				}
				merged[i].Exists = allCovered
			}
		}
	}
	return best.mediaTitle, merged
}

func isExtendedTitle(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "superfan") || strings.Contains(low, "extended") || strings.Contains(low, "producer's cut") || strings.Contains(low, "producer cut")
}

// Choices maps title.Number -> rank -> set of candidate Matches.
type Choices map[int]map[int]map[model.Match]struct{}

func (c Choices) add(titleNum, rank int, m model.Match) {
	if c[titleNum] == nil {
		c[titleNum] = make(map[int]map[model.Match]struct{})
	}
	if c[titleNum][rank] == nil {
		c[titleNum][rank] = make(map[model.Match]struct{})
	}
	c[titleNum][rank][m] = struct{}{}
}

func (c Choices) hasEpisodeMatch(titleNum int) bool {
	for _, matches := range c[titleNum] {
		for m := range matches {
			if m.Kind == "Episode" {
				return true
			}
		}
	}
	return false
}

type epEntry struct {
	epNum            int
	epEnd            int
	duration         int
	discIdx          int
	fromShortStub    bool
	fromMetaFallback bool
	match            model.Match
}

type durEntry struct {
	sourceFile string
	segmentMap string
	duration   int
	match      model.Match
}

type dvdTitleHit struct {
	titleNum int
	match    model.Match
}

type dvdDiscMatch struct {
	rank      int
	sig       string
	epHits    []dvdTitleHit
	extraHits []dvdTitleHit
}

type releaseExtrasMatch struct {
	mediaTitle       string
	mediaYear        int
	seasons          map[string][]epEntry
	seasonDiscCounts map[string]int
	matchedDisc      int // index into release.Discs with best extras corroboration (-1 if none)
	extraScore       int
	extraMatches     map[int]model.Match
	isAltCut         bool
	isMetadataOnly   bool
	isTVMaze         bool
	hasShortStub     bool
}

type epSpan struct {
	start int
	end   int
}

func sameShowIdentity(titleA string, yearA int, isTVMazeA bool, titleB string, yearB int, isTVMazeB bool) bool {
	if yearA != 0 && yearB != 0 && yearA != yearB {
		return false
	}
	if normalizeTitleCompare(titleA) == normalizeTitleCompare(titleB) {
		return true
	}
	return isTVMazeA || isTVMazeB
}

func compatibleShowReleases(a, b releaseExtrasMatch) bool {
	return sameShowIdentity(a.mediaTitle, a.mediaYear, a.isTVMaze, b.mediaTitle, b.mediaYear, b.isTVMaze)
}

// MatchCatalog cross-references scanned titles against TheDiscDB nodes across all confidence tiers.
func MatchCatalog(nodes []MediaNode, titles []model.Title, order []model.Title, season int, gid string, playAllNum int) Choices {
	return MatchCatalogWithOptions(nodes, titles, order, MatchOptions{
		Season:       season,
		GlobalDiscID: gid,
		PlayAllNum:   playAllNum,
	})
}

// MatchCatalogWithOptions cross-references scanned titles against catalog nodes using disc number,
// native DVD structure, extras corroboration, and already-ripped episodes in the output library.
func MatchCatalogWithOptions(nodes []MediaNode, titles []model.Title, order []model.Title, opts MatchOptions) Choices {
	choices := make(Choices)
	observed := order
	if len(observed) == 0 {
		for _, t := range titles {
			if t.Seconds >= 480 && t.Seconds <= 5400 {
				observed = append(observed, t)
			}
		}
	}

	gid := strings.ToUpper(strings.TrimSpace(opts.GlobalDiscID))
	orderSet := make(map[int]bool, len(order))
	for _, t := range order {
		orderSet[t.Number] = true
	}

	var releaseSummaries []releaseExtrasMatch
	var dvdDiscMatches []dvdDiscMatch

	for _, media := range nodes {
		yearStr := ""
		if media.Year > 0 {
			yearStr = strconv.Itoa(media.Year)
		}
		for _, release := range media.Releases {
			seasons := make(map[string][]epEntry)
			shortSeasons := make(map[string][]epEntry)
			seasonDiscCounts := make(map[string]int)
			bestExtraDisc := -1
			bestExtraScore := 0
			bestExtraTied := false
			var bestExtraMatches map[int]model.Match

			for discIdx, disc := range release.Discs {
				sameID := gid != "" && gid == strings.ToUpper(disc.GlobalDiscID)
				var discEps, discDVDSourceEps, discExtras, discMovies []durEntry
				discSeasonEpTotal := 0
				discSeasons := make(map[string]bool)

				for _, entry := range disc.Titles {
					if entry.Item == nil {
						continue
					}
					sn, ep := strings.TrimSpace(entry.Item.Season), strings.TrimSpace(entry.Item.Episode)
					if entry.Item.Type == "Episode" {
						snNorm := strings.TrimLeft(sn, "0")
						if sn != "" && snNorm == "" {
							snNorm = "0"
						}
						if opts.Season > 0 && sn != "" && snNorm != strconv.Itoa(opts.Season) {
							continue
						}
						discSeasonEpTotal++
					}
					if strings.TrimSpace(entry.Item.Title) == "" {
						continue
					}
					dur := 0
					hasDur := false
					if entry.Duration != "" {
						parsed, err := makemkv.ParseSeconds(entry.Duration)
						if err != nil {
							continue
						}
						dur = parsed
						hasDur = true
					}
					m := model.Match{
						Kind:    entry.Item.Type,
						Media:   media.Title,
						Title:   entry.Item.Title,
						Year:    yearStr,
						Season:  sn,
						Episode: ep,
					}
					if m.Kind == "Episode" {
						snInt, snNorm, _, epInt, epEnd, _, ok := parseUsableEpisode(entry)
						if !ok {
							if sSnInt, sSnNorm, _, sEpInt, sEpEnd, sOK := parseShortDurationEpisode(entry); sOK && sSnInt > 0 {
								shortSeasons[sSnNorm] = append(shortSeasons[sSnNorm], epEntry{
									epNum:         sEpInt,
									epEnd:         sEpEnd,
									duration:      0,
									discIdx:       discIdx,
									fromShortStub: true,
									match:         m,
								})
							}
							continue
						}
						if hasDur {
							discDVDSourceEps = append(discDVDSourceEps, durEntry{
								sourceFile: entry.SourceFile,
								segmentMap: entry.SegmentMap,
								duration:   dur,
								match:      m,
							})
						}
						// Keep Season 00 specials eligible for exact catalog matching (below), native DVD
						// whole-disc source matching, and the UI picker, but exclude them from fuzzy runtime
						// pools so unknown-season discs are never auto-ripped as Season 00.
						if snInt > 0 {
							seasons[snNorm] = append(seasons[snNorm], epEntry{
								epNum:    epInt,
								epEnd:    epEnd,
								duration: dur,
								discIdx:  discIdx,
								match:    m,
							})
							discSeasons[snNorm] = true
							if hasDur {
								discEps = append(discEps, durEntry{
									sourceFile: entry.SourceFile,
									segmentMap: entry.SegmentMap,
									duration:   dur,
									match:      m,
								})
							}
						}
					} else if (m.Kind == "Extra" || m.Kind == "DeletedScene") && hasDur {
						discExtras = append(discExtras, durEntry{
							sourceFile: entry.SourceFile,
							segmentMap: entry.SegmentMap,
							duration:   dur,
							match:      m,
						})
					} else if m.Kind == "MainMovie" && hasDur {
						discMovies = append(discMovies, durEntry{
							sourceFile: entry.SourceFile,
							segmentMap: entry.SegmentMap,
							duration:   dur,
							match:      m,
						})
					}

					if !hasDur {
						continue
					}
					for _, t := range titles {
						if absInt(t.Seconds-dur) > model.ToleranceSeconds {
							continue
						}
						if t.Source != "" && entry.SourceFile == t.Source {
							if t.Segments != "" && entry.SegmentMap != "" && t.Segments != entry.SegmentMap {
								continue
							}
							if sameID {
								choices.add(t.Number, model.RankDiscID, m)
							} else if t.Size > 0 && t.Size == entry.Size {
								choices.add(t.Number, model.RankCatalog, m)
							}
						}
						if m.Kind == "MainMovie" && (opts.PlayAllNum <= 0 || t.Number != opts.PlayAllNum) {
							choices.add(t.Number, model.RankMovieRuntime, m)
						}
					}
				}

				// Native DVD whole-disc (SourceFile, Duration) matching when Size/GID are unavailable.
				if opts.NativeDVD {
					if dm := matchDVDSources(titles, disc, discSeasonEpTotal, discDVDSourceEps, discExtras, discMovies, opts); dm != nil {
						dvdDiscMatches = append(dvdDiscMatches, *dm)
					}
				}
				matchDiscRuntimes(choices, titles, disc.Name, discEps, discExtras, opts.PlayAllNum, opts.DiscNumber, opts.ConfirmedStartEp)

				// Track disc extras corroboration against non-episode titles on the scanned disc.
				if len(discExtras) > 0 {
					exMatches := matchStandaloneExtras(titles, orderSet, opts.PlayAllNum, discExtras)
					score := len(exMatches)
					if score > bestExtraScore {
						bestExtraScore = score
						bestExtraDisc = discIdx
						bestExtraTied = false
						bestExtraMatches = exMatches
					} else if score > 0 && score == bestExtraScore {
						bestExtraTied = true
					}
				}

				for snNorm := range discSeasons {
					seasonDiscCounts[snNorm]++
				}
			}

			// Recover short-duration placeholder episodes as metadata-only entries (duration=0)
			// only for seasons that already have at least one positive-duration usable episode in
			// this release and only for episode spans not already covered by a valid entry.
			for sn, shortEps := range shortSeasons {
				hasPositiveDur := false
				for _, e := range seasons[sn] {
					if e.duration > 0 {
						hasPositiveDur = true
						break
					}
				}
				if !hasPositiveDur {
					continue
				}
				covered := make(map[int]bool, len(seasons[sn]))
				for _, e := range seasons[sn] {
					for ep := e.epNum; ep <= e.epEnd; ep++ {
						covered[ep] = true
					}
				}
				for _, se := range shortEps {
					overlap := false
					for ep := se.epNum; ep <= se.epEnd; ep++ {
						if covered[ep] {
							overlap = true
							break
						}
					}
					if !overlap {
						seasons[sn] = append(seasons[sn], se)
					}
				}
			}

			// Deduplicate per-season episode entries by epNum before running sequence matching.
			dedupedSeasons := make(map[string][]epEntry, len(seasons))
			hasAnyPositiveDur := false
			hasAnyShortStub := false
			for sn, eps := range seasons {
				deduped := dedupeSeasonEpisodes(eps)
				dedupedSeasons[sn] = deduped
				for _, e := range deduped {
					if e.duration > 0 {
						hasAnyPositiveDur = true
					}
					if e.fromShortStub {
						hasAnyShortStub = true
					}
				}
			}

			matchRuns(choices, observed, len(order) > 0, dedupedSeasons, opts.DiscNumber, opts.ConfirmedStartEp, opts.ConfirmedTitleEpisodes)

			if bestExtraTied {
				bestExtraDisc = -1
			}
			releaseSummaries = append(releaseSummaries, releaseExtrasMatch{
				mediaTitle:       strings.TrimSpace(media.Title),
				mediaYear:        media.Year,
				seasons:          dedupedSeasons,
				seasonDiscCounts: seasonDiscCounts,
				matchedDisc:      bestExtraDisc,
				extraScore:       bestExtraScore,
				extraMatches:     bestExtraMatches,
				isAltCut:         isExtendedTitle(release.Title),
				isMetadataOnly:   len(dedupedSeasons) > 0 && !hasAnyPositiveDur,
				isTVMaze:         release.Title == "TVMaze Episode Guide",
				hasShortStub:     hasAnyShortStub,
			})
		}
	}

	// Resolve whole-disc native DVD matches before adding choices so two overlapping equal-ranked
	// catalog discs (e.g. matching 01/02 vs 02/03) cannot auto-select titles from different discs.
	dvdTied := applyDVDDiscMatches(choices, dvdDiscMatches)

	// Drop weaker runtime-only runs (< RankFlatAmbiguous) that conflict with retained stronger
	// episode matches (e.g. a non-Play-All Producer's Cut matched by matchDiscRuntimes).
	pruneConflictingWeakRuns(choices)

	// Surface strongly corroborated extras (>= 2 distinct extra matches on a single catalog disc)
	// and collect the extras-anchored episode set across releases so a release lacking extras cannot
	// override another release's extras corroboration when library evidence conflicts.
	bestGlobalExtraScore := 0
	for _, rs := range releaseSummaries {
		if rs.matchedDisc >= 0 && rs.extraScore > bestGlobalExtraScore {
			bestGlobalExtraScore = rs.extraScore
		}
	}
	globalExtrasAnchored := make(map[string]map[int]bool)
	if bestGlobalExtraScore >= 2 {
		for _, rs := range releaseSummaries {
			if rs.matchedDisc >= 0 && rs.extraScore == bestGlobalExtraScore {
				for tNum, m := range rs.extraMatches {
					if !choices.hasEpisodeMatch(tNum) {
						choices.add(tNum, model.RankFlatCorroborated, m)
					}
				}
				for sn, eps := range rs.seasons {
					for _, e := range eps {
						if e.discIdx == rs.matchedDisc {
							if globalExtrasAnchored[sn] == nil {
								globalExtrasAnchored[sn] = make(map[int]bool)
							}
							for ep := e.epNum; ep <= e.epEnd; ep++ {
								globalExtrasAnchored[sn][ep] = true
							}
						}
					}
				}
			}
		}
	}

	// Non-flat Play All subsequence runtime matching:
	// Handles discs whose Play All compilation interleaves an extra or alternate-cut title
	// among real episodes (breaking strict contiguous runs in matchRuns / matchFlatPlayAll).
	// Evaluated jointly across all releases so conflicting editions never auto-select both cuts.
	if !dvdTied && len(order) >= 3 && len(order) <= 24 {
		matchSubsequenceRuns(choices, order, releaseSummaries, globalExtrasAnchored, opts)
	}

	// Flat-runtime / 2-episode / metadata-only Play All matching:
	// Only runs when Play All order is known (len(order) >= 2), native DVD whole-disc matching
	// did not tie across multiple catalog discs, and standard tiers produced no episode matches
	// for the Play All titles.
	if !dvdTied && len(order) >= 2 {
		anyMatched := false
		for _, t := range order {
			if choices.hasEpisodeMatch(t.Number) {
				anyMatched = true
				break
			}
		}
		if !anyMatched {
			retainedStrong := collectRetainedStrongEpisodeMatches(choices)
			hasMetaFallback := false
			for _, rs := range releaseSummaries {
				if rs.isMetadataOnly {
					hasMetaFallback = true
					break
				}
			}

			// Stage 1: match primary (non-TVMaze) releases first. When metadata fallback guides are
			// present, supplement each non-alt-cut primary release by preferring native entries from
			// compatible non-alt-cut primary siblings first (preserving native titles, combined spans,
			// and standard runtimes) and borrowing metadata-only guide entries only for spans not
			// covered by any compatible primary release. Windows composed entirely of borrowed entries
			// are deferred to Stage 2.
			for i, rs := range releaseSummaries {
				if rs.isTVMaze {
					continue
				}
				seasonsForMatch := rs.seasons
				var displacedStubSeasons map[string]bool
				if !rs.isAltCut && (hasMetaFallback || rs.hasShortStub) {
					compatSiblings := make(map[string][]epEntry)
					compatSiblingStubs := make(map[string][]epEntry)
					compatGuides := make(map[string][]epEntry)
					// Priority 1/3b: compatible non-alt-cut primary siblings (usable entries first,
					// short placeholders after own short placeholders and before TVMaze).
					for j, other := range releaseSummaries {
						if j == i || other.isTVMaze || other.isAltCut || !compatibleShowReleases(rs, other) {
							continue
						}
						for sn, eps := range other.seasons {
							for _, e := range eps {
								if e.fromShortStub {
									e.duration = 0
									compatSiblingStubs[sn] = append(compatSiblingStubs[sn], e)
									continue
								}
								if isExtendedTitle(e.match.Title) {
									e.duration = 0
								}
								compatSiblings[sn] = append(compatSiblings[sn], e)
							}
						}
					}
					// Priority 4: compatible metadata-only guides (e.g. TVMaze) only for remaining uncovered spans.
					for j, other := range releaseSummaries {
						if j == i || !other.isMetadataOnly || !compatibleShowReleases(rs, other) {
							continue
						}
						for sn, eps := range other.seasons {
							compatGuides[sn] = append(compatGuides[sn], eps...)
						}
					}
					if len(compatSiblings) > 0 || len(compatSiblingStubs) > 0 || len(compatGuides) > 0 {
						seasonsForMatch, displacedStubSeasons = supplementSeasonsWithMetadata(rs.seasons, compatSiblings, compatSiblingStubs, compatGuides)
					}
				}
				// Primary disc releases are not filtered against sibling editions' combined spans,
				// but windows composed entirely of supplemented fallback entries are deferred to Stage 2.
				matchFlatPlayAll(choices, order, seasonsForMatch, rs.seasonDiscCounts, rs.matchedDisc, rs.extraScore, globalExtrasAnchored, retainedStrong, nil, displacedStubSeasons, true, opts)
			}

			// Stage 2: fall back to raw TVMaze metadata-only guides unless Stage 1 already produced
			// a corroborated (or stronger) Play All episode match; weak RankFlatAmbiguous matches
			// must not block a corroborated unripped tail from TVMaze.
			stage1Corroborated := false
			for _, t := range order {
				for r, ms := range choices[t.Number] {
					if r < model.RankFlatCorroborated {
						continue
					}
					for m := range ms {
						if m.Kind == "Episode" {
							stage1Corroborated = true
							break
						}
					}
					if stage1Corroborated {
						break
					}
				}
				if stage1Corroborated {
					break
				}
			}
			if !stage1Corroborated {
				for _, rs := range releaseSummaries {
					if !rs.isTVMaze {
						continue
					}
					knownMultiSpans := make(map[string][]epSpan)
					for _, other := range releaseSummaries {
						if other.isTVMaze || !compatibleShowReleases(other, rs) {
							continue
						}
						for sn, eps := range other.seasons {
							for _, e := range eps {
								if e.epEnd > e.epNum {
									knownMultiSpans[sn] = append(knownMultiSpans[sn], epSpan{start: e.epNum, end: e.epEnd})
								}
							}
						}
					}
					matchFlatPlayAll(choices, order, rs.seasons, rs.seasonDiscCounts, rs.matchedDisc, rs.extraScore, globalExtrasAnchored, retainedStrong, knownMultiSpans, nil, false, opts)
				}
			}
		}
	}

	return choices
}

// dedupeSeasonEpisodes collapses duplicate epNum entries (e.g. broadcast cut + extended cut,
// or real duration + short-duration metadata fallback) within one release and returns episodes
// sorted by epNum.
func dedupeSeasonEpisodes(eps []epEntry) []epEntry {
	byEp := make(map[int]epEntry, len(eps))
	for _, e := range eps {
		prev, ok := byEp[e.epNum]
		if !ok {
			byEp[e.epNum] = e
			continue
		}
		// Prefer entries with real runtimes over metadata-only entries.
		if prev.duration <= 0 && e.duration > 0 {
			byEp[e.epNum] = e
			continue
		}
		if prev.duration > 0 && e.duration <= 0 {
			continue
		}
		// Prefer standard broadcast cut over extended/producer cut.
		if isExtendedTitle(prev.match.Title) && !isExtendedTitle(e.match.Title) {
			byEp[e.epNum] = e
		}
	}
	out := make([]epEntry, 0, len(byEp))
	for _, e := range byEp {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].epNum < out[j].epNum })
	return out
}

// matchDVDSources checks whether a native DVD scan (where Size and GlobalDiscID are unavailable)
// matches a DVD catalog disc where every episode has verifiable metadata and matches by exact
// (SourceFile, Duration). Returns nil if the disc does not match cleanly.
func matchDVDSources(titles []model.Title, disc DiscNode, discSeasonEpTotal int, discEps, discExtras, discMovies []durEntry, opts MatchOptions) *dvdDiscMatch {
	bySource := make(map[string][]model.Title, len(titles))
	for _, t := range titles {
		if opts.PlayAllNum > 0 && t.Number == opts.PlayAllNum {
			continue
		}
		if numericSourceRe.MatchString(t.Source) {
			bySource[t.Source] = append(bySource[t.Source], t)
		}
	}
	if len(bySource) == 0 {
		return nil
	}

	rank := model.RankDVDSource
	if opts.DiscNumber > 0 {
		if dNum := ParseDiscNumber(disc.Name); dNum > 0 {
			if dNum != opts.DiscNumber {
				return nil
			}
			rank = model.RankDVDSource + 1
		}
	}

	// TV DVD disc: require >= 2 DVD-sourced episodes on the catalog disc, zero unverifiable episodes
	// missing duration/metadata, and 100% (SourceFile, Duration) match.
	if discSeasonEpTotal >= 2 {
		if len(discEps) != discSeasonEpTotal {
			return nil
		}
		if opts.DiscNumber == 1 || opts.ConfirmedStartEp > 0 {
			wantStart := opts.ConfirmedStartEp
			if wantStart <= 0 {
				wantStart = 1
			}
			minEp := 0
			for _, ep := range discEps {
				if epStart, _, ok := parseEpisodeSpan(ep.match.Episode); ok {
					if minEp == 0 || epStart < minEp {
						minEp = epStart
					}
				}
			}
			if minEp != wantStart {
				return nil
			}
		}
		var epHits []dvdTitleHit
		allNumeric := true
		for _, ep := range discEps {
			if !numericSourceRe.MatchString(ep.sourceFile) {
				allNumeric = false
				break
			}
			cands := bySource[ep.sourceFile]
			var matched []model.Title
			for _, t := range cands {
				if absInt(t.Seconds-ep.duration) <= model.ToleranceSeconds {
					if t.Segments != "" && ep.segmentMap != "" && t.Segments != ep.segmentMap {
						continue
					}
					matched = append(matched, t)
				}
			}
			if len(matched) != 1 {
				return nil
			}
			epHits = append(epHits, dvdTitleHit{titleNum: matched[0].Number, match: ep.match})
		}
		if !allNumeric || len(epHits) != len(discEps) {
			return nil
		}
		var extraHits []dvdTitleHit
		for _, ex := range discExtras {
			if !numericSourceRe.MatchString(ex.sourceFile) {
				continue
			}
			for _, t := range bySource[ex.sourceFile] {
				if absInt(t.Seconds-ex.duration) <= model.ToleranceSeconds {
					extraHits = append(extraHits, dvdTitleHit{titleNum: t.Number, match: ex.match})
				}
			}
		}
		return &dvdDiscMatch{
			rank:      rank,
			sig:       dvdHitsSignature(epHits),
			epHits:    epHits,
			extraHits: extraHits,
		}
	}

	// Movie DVD disc: single MainMovie matching numeric SourceFile + Duration (no episodes on disc).
	if discSeasonEpTotal == 0 && len(discEps) == 0 && len(discMovies) == 1 && numericSourceRe.MatchString(discMovies[0].sourceFile) {
		mv := discMovies[0]
		var matched []model.Title
		for _, t := range bySource[mv.sourceFile] {
			if absInt(t.Seconds-mv.duration) <= model.ToleranceSeconds {
				matched = append(matched, t)
			}
		}
		if len(matched) == 1 {
			hits := []dvdTitleHit{{titleNum: matched[0].Number, match: mv.match}}
			return &dvdDiscMatch{
				rank:   rank,
				sig:    dvdHitsSignature(hits),
				epHits: hits,
			}
		}
	}
	return nil
}

func dvdHitsSignature(hits []dvdTitleHit) string {
	parts := make([]string, len(hits))
	for i, h := range hits {
		parts[i] = fmt.Sprintf("%d:%s:%s:%s:%s:%s", h.titleNum, h.match.Kind, h.match.Media, h.match.Season, h.match.Episode, h.match.Title)
	}
	sort.Strings(parts)
	return strings.Join(parts, "|")
}

// applyDVDDiscMatches resolves whole-disc native DVD matches and reports whether multiple
// distinct catalog discs tied at the top rank.
func applyDVDDiscMatches(choices Choices, matches []dvdDiscMatch) bool {
	if len(matches) == 0 {
		return false
	}
	bestRank := 0
	for _, m := range matches {
		if m.rank > bestRank {
			bestRank = m.rank
		}
	}
	topSigs := make(map[string]struct{})
	var topMatches []dvdDiscMatch
	for _, m := range matches {
		if m.rank == bestRank {
			topSigs[m.sig] = struct{}{}
			topMatches = append(topMatches, m)
		}
	}
	if len(topSigs) == 1 {
		for _, winner := range topMatches {
			for _, h := range winner.epHits {
				choices.add(h.titleNum, winner.rank, h.match)
			}
			for _, h := range winner.extraHits {
				choices.add(h.titleNum, winner.rank, h.match)
			}
		}
		return false
	}
	// Multiple distinct catalog discs tied at the same whole-disc rank: clear weaker
	// runtime-only tiers (< RankCatalog) across the entire scan so matchDiscRuntimes/matchRuns
	// cannot auto-select titles (including non-overlapping slots) from different discs.
	for titleNum := range choices {
		for r := range choices[titleNum] {
			if r < model.RankCatalog {
				delete(choices[titleNum], r)
			}
		}
		if len(choices[titleNum]) == 0 {
			delete(choices, titleNum)
		}
	}
	for _, tied := range topMatches {
		for _, h := range tied.epHits {
			choices.add(h.titleNum, model.RankFlatAmbiguous, h.match)
		}
	}
	return true
}

// matchStandaloneExtras matches non-episode scanned titles against a catalog disc's extras
// (>= 2 minutes) where each extra duration maps cleanly without ambiguity.
func matchStandaloneExtras(titles []model.Title, orderSet map[int]bool, playAllNum int, discExtras []durEntry) map[int]model.Match {
	var pool []model.Title
	for _, t := range titles {
		if (playAllNum > 0 && t.Number == playAllNum) || orderSet[t.Number] {
			continue
		}
		if t.Seconds >= 120 {
			pool = append(pool, t)
		}
	}
	if len(pool) == 0 {
		return nil
	}
	matched := make(map[int]model.Match)
	usedExtra := make(map[string]bool)
	for _, ex := range discExtras {
		if ex.duration < 120 {
			continue
		}
		exKey := ex.match.Kind + "|" + ex.match.Title
		if usedExtra[exKey] {
			continue
		}
		var hits []model.Title
		for _, t := range pool {
			if _, taken := matched[t.Number]; taken {
				continue
			}
			if absInt(t.Seconds-ex.duration) <= model.ToleranceSeconds {
				hits = append(hits, t)
			}
		}
		if len(hits) == 1 {
			matched[hits[0].Number] = ex.match
			usedExtra[exKey] = true
		}
	}
	if len(matched) == 0 {
		return nil
	}
	return matched
}

type flatWindow struct {
	startIdx    int
	eps         []epEntry
	hasDurs     bool
	hasBorrowed bool
}

// supplementSeasonsWithMetadata merges missing non-overlapping episodes using the same
// precedence as ExtractSeasonEpisodes:
//  1. Own usable (non-placeholder) entries
//  2. Compatible non-alt-cut primary siblings' usable entries (marked fromMetaFallback)
//  3. Own recovered short-duration placeholders (only if not covered by 1 or 2)
//  4. Compatible non-alt-cut primary siblings' recovered short-duration placeholders (marked fromMetaFallback)
//  5. Compatible metadata-only guides such as TVMaze (marked fromMetaFallback)
//
// It also reports seasons where a local short-duration placeholder was displaced by a sibling
// entry so matchFlatPlayAll never treats the remaining windows as runtime-unique.
func supplementSeasonsWithMetadata(primary, siblings, siblingStubs, guides map[string][]epEntry) (map[string][]epEntry, map[string]bool) {
	out := make(map[string][]epEntry, len(primary))
	var displacedStubSeasons map[string]bool
	for sn, eps := range primary {
		sibEps := siblings[sn]
		sibStubEps := siblingStubs[sn]
		guideEps := guides[sn]
		if len(sibEps) == 0 && len(sibStubEps) == 0 && len(guideEps) == 0 {
			out[sn] = eps
			continue
		}
		covered := make(map[int]bool, len(eps))
		merged := make([]epEntry, 0, len(eps))
		var shortStubs []epEntry
		for _, e := range eps {
			if e.fromShortStub {
				shortStubs = append(shortStubs, e)
				continue
			}
			for ep := e.epNum; ep <= e.epEnd; ep++ {
				covered[ep] = true
			}
			merged = append(merged, e)
		}
		addNonOverlapping := func(src []epEntry, borrowed bool) int {
			skipped := 0
			for _, me := range src {
				overlap := false
				for ep := me.epNum; ep <= me.epEnd; ep++ {
					if covered[ep] {
						overlap = true
						break
					}
				}
				if overlap {
					skipped++
					continue
				}
				for ep := me.epNum; ep <= me.epEnd; ep++ {
					covered[ep] = true
				}
				if borrowed {
					me.discIdx = -1
					me.fromMetaFallback = true
				}
				merged = append(merged, me)
			}
			return skipped
		}
		addNonOverlapping(sibEps, true)
		if addNonOverlapping(shortStubs, false) > 0 {
			if displacedStubSeasons == nil {
				displacedStubSeasons = make(map[string]bool)
			}
			displacedStubSeasons[sn] = true
		}
		addNonOverlapping(sibStubEps, true)
		addNonOverlapping(guideEps, true)
		out[sn] = dedupeSeasonEpisodes(merged)
	}
	return out, displacedStubSeasons
}

func splitsKnownMultiSpan(slice []epEntry, known []epSpan) bool {
	if len(known) == 0 {
		return false
	}
	for _, e := range slice {
		for _, ks := range known {
			if e.epNum <= ks.end && e.epEnd >= ks.start && (e.epNum != ks.start || e.epEnd != ks.end) {
				return true
			}
		}
	}
	return false
}

// matchFlatPlayAll matches a Play All episode sequence against flat-runtime, short (2-episode),
// or metadata-only (TVMaze) season episode lists using output library state, extras corroboration,
// and disc number to narrow candidates without ever auto-selecting unverified guesses.
func matchFlatPlayAll(
	choices Choices,
	order []model.Title,
	seasons map[string][]epEntry,
	seasonDiscCounts map[string]int,
	matchedExtraDisc int,
	extraScore int,
	globalExtrasAnchored map[string]map[int]bool,
	retainedStrong map[int]map[model.Match]struct{},
	knownMultiSpans map[string][]epSpan,
	displacedStubSeasons map[string]bool,
	requirePrimaryEntry bool,
	opts MatchOptions,
) {
	n := len(order)
	fullIndices := make([]int, n)
	for i := range fullIndices {
		fullIndices[i] = i
	}
	for sn, eps := range seasons {
		if len(eps) < n {
			continue
		}
		var windows []flatWindow
		droppedByFilter := displacedStubSeasons[sn]
		for j := 0; j+n <= len(eps); j++ {
			slice := eps[j : j+n]
			ok := true
			allHasDurs := true
			allFallback := true
			hasBorrowed := false
			for k := 0; k < n; k++ {
				if slice[k].fromMetaFallback {
					hasBorrowed = true
				} else {
					allFallback = false
				}
				if k > 0 && slice[k].epNum != slice[k-1].epEnd+1 {
					ok = false // Require consecutive episode numbering (accounting for ranges like E1-2 -> E3).
					break
				}
				if slice[k].duration <= 0 {
					allHasDurs = false
					continue
				}
				if absInt(order[k].Seconds-slice[k].duration) > model.ToleranceSeconds {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
			if requirePrimaryEntry && allFallback {
				droppedByFilter = true
				continue
			}
			if !allHasDurs && splitsKnownMultiSpan(slice, knownMultiSpans[sn]) {
				droppedByFilter = true
				continue
			}
			if !subseqCompatibleWithRetainedMatches(order, fullIndices, sn, slice, retainedStrong) ||
				!subseqCompatibleWithConfirmedTitles(order, fullIndices, sn, slice, opts.ConfirmedTitleEpisodes) {
				continue
			}
			windows = append(windows, flatWindow{startIdx: j, eps: slice, hasDurs: allHasDurs, hasBorrowed: hasBorrowed})
		}
		if len(windows) == 0 {
			continue
		}

		// Compute extras-anchored windows first (using this release's matched disc, or the
		// cross-release extras-anchored episode set when another release of the show corroborated
		// the disc's extras) so contradictory signals are reconciled before any auto-selectable rank.
		var onDisc []flatWindow
		hasLocalExtrasAnchor := false
		if matchedExtraDisc >= 0 && extraScore >= 2 {
			for _, w := range windows {
				allOnDisc := true
				for _, e := range w.eps {
					if e.discIdx != matchedExtraDisc {
						allOnDisc = false
						break
					}
				}
				if allOnDisc {
					onDisc = append(onDisc, w)
				}
			}
			hasLocalExtrasAnchor = len(onDisc) > 0
		}
		extrasConstraintActive := hasLocalExtrasAnchor
		if !hasLocalExtrasAnchor {
			if anchoredEps := globalExtrasAnchored[sn]; len(anchoredEps) > 0 {
				extrasConstraintActive = true
				for _, w := range windows {
					windowEps := make(map[int]bool, len(w.eps))
					for _, e := range w.eps {
						for ep := e.epNum; ep <= e.epEnd; ep++ {
							windowEps[ep] = true
						}
					}
					anchored := true
					if len(windowEps) <= len(anchoredEps) || w.hasDurs {
						for ep := range windowEps {
							if !anchoredEps[ep] {
								anchored = false
								break
							}
						}
					} else {
						// Metadata-only guide against an incomplete catalog disc that has fewer
						// episodes than this Play All disc: require the window to contain every
						// extras-anchored episode (never auto-selected since w.hasDurs is false).
						for ep := range anchoredEps {
							if !windowEps[ep] {
								anchored = false
								break
							}
						}
					}
					if anchored {
						onDisc = append(onDisc, w)
					}
				}
			}
		}
		// If extras strongly corroborated a specific disc/episode set for this season across any
		// release, reject incompatible windows from partial/extras-free sibling releases.
		if extrasConstraintActive && len(onDisc) == 0 {
			continue
		}
		hasExtrasAnchor := len(onDisc) > 0

		// 0. If this physical disc already has a confirmed Play All starting episode from an
		// earlier extraction attempt, reject incompatible catalog windows (e.g. an incomplete
		// catalog containing only E13-18) so they never override confirmed disc history.
		if opts.ConfirmedStartEp > 0 {
			pool := windows
			if hasExtrasAnchor {
				pool = onDisc
			}
			var anchored []flatWindow
			for _, w := range pool {
				if w.eps[0].epNum == opts.ConfirmedStartEp {
					anchored = append(anchored, w)
				}
			}
			if len(anchored) == 1 {
				rank := model.RankFlatCorroborated
				if anchored[0].hasDurs && !anchored[0].hasBorrowed {
					rank = model.RankFlatLikely
				}
				addWindow(choices, order, anchored[0], rank)
			}
			continue
		}

		// 1. Disc 1 anchor (from the inserted disc's own label) runs BEFORE single-window and
		// library-gap heuristics so Disc 1 always anchors to Episode 1 and never maps onto a
		// later disc's window (e.g. E07-E12) when Episode 1 is absent from an incomplete catalog
		// or when Disc 1 episodes already exist on disk.
		if opts.DiscNumber == 1 {
			pool := windows
			if hasExtrasAnchor {
				pool = onDisc
			}
			var firstWins []flatWindow
			for _, w := range pool {
				if w.startIdx == 0 && w.eps[0].epNum == 1 {
					firstWins = append(firstWins, w)
				}
			}
			if len(firstWins) == 1 {
				rank := model.RankFlatCorroborated
				if firstWins[0].hasDurs && !firstWins[0].hasBorrowed {
					rank = model.RankFlatLikely
				}
				addWindow(choices, order, firstWins[0], rank)
			}
			continue
		}

		// Single unique runtime-verified window across the season (e.g. 2-episode disc with unique durations).
		// Never establish uniqueness if another candidate window was deferred or dropped by filtering,
		// or if the window relied on borrowed cross-release/fallback entries.
		if len(windows) == 1 && windows[0].hasDurs && !windows[0].hasBorrowed && !droppedByFilter {
			addWindow(choices, order, windows[0], model.RankFlatLikely)
			continue
		}

		// 2. Check already-ripped episodes in outputDir, reconciled against inserted-disc evidence.
		// Never auto-select based on library gaps alone (which could mislabel a reinserted disc);
		// require inserted-disc extras corroboration (hasExtrasAnchor) before promoting to RankFlatLikely.
		if len(opts.ExistingEpisodes) > 0 {
			pool := windows
			if hasExtrasAnchor {
				pool = onDisc
			}
			maxExisting := 0
			for ep := range opts.ExistingEpisodes {
				if ep > maxExisting {
					maxExisting = ep
				}
			}
			var unripped []flatWindow
			var nextAfter []flatWindow
			for _, w := range pool {
				anyExists := false
				for _, e := range w.eps {
					for ep := e.epNum; ep <= e.epEnd; ep++ {
						if opts.ExistingEpisodes[ep] {
							anyExists = true
							break
						}
					}
					if anyExists {
						break
					}
				}
				if !anyExists {
					unripped = append(unripped, w)
					if maxExisting > 0 && w.eps[0].epNum == maxExisting+1 {
						nextAfter = append(nextAfter, w)
					}
				}
			}
			if len(unripped) == 1 {
				seasonUnrippedCount := 0
				for _, w := range windows {
					anyEx := false
					for _, e := range w.eps {
						for ep := e.epNum; ep <= e.epEnd; ep++ {
							if opts.ExistingEpisodes[ep] {
								anyEx = true
								break
							}
						}
						if anyEx {
							break
						}
					}
					if !anyEx {
						seasonUnrippedCount++
					}
				}
				rank := model.RankFlatCorroborated
				if hasExtrasAnchor && unripped[0].hasDurs && !unripped[0].hasBorrowed && !droppedByFilter && seasonUnrippedCount == 1 {
					rank = model.RankFlatLikely
				}
				addWindow(choices, order, unripped[0], rank)
				continue
			}
			if len(nextAfter) == 1 {
				addWindow(choices, order, nextAfter[0], model.RankFlatCorroborated)
				continue
			}
		}

		// 3. Extras corroboration: if >= 2 extras match a unique disc in this release (or another
		// release of this show), narrow to those episodes. If this release's matched disc is the
		// final disc of the season and our scanned disc number is at or past the release's season
		// disc count, suggest the tail window as possible.
		if hasExtrasAnchor {
			if len(onDisc) == 1 {
				addWindow(choices, order, onDisc[0], model.RankFlatCorroborated)
				continue
			}
			if hasLocalExtrasAnchor {
				seasonMaxEp := eps[len(eps)-1].epEnd
				seasonDiscCount := seasonDiscCounts[sn]
				discHasFinale := false
				for _, e := range eps {
					if e.discIdx == matchedExtraDisc && e.epEnd == seasonMaxEp {
						discHasFinale = true
						break
					}
				}
				if discHasFinale && (opts.DiscNumber == 0 || opts.DiscNumber >= seasonDiscCount) {
					tail := onDisc[len(onDisc)-1]
					if tail.eps[len(tail.eps)-1].epEnd == seasonMaxEp {
						addWindow(choices, order, tail, model.RankFlatCorroborated)
						continue
					}
				}
			}
			for _, w := range onDisc {
				addWindow(choices, order, w, model.RankFlatAmbiguous)
			}
			continue
		}

		// 4. Fallback for flat-runtime runtime-verified windows (don't spam ambiguous for pure
		// metadata-only windows where every episode lacks a duration).
		for _, w := range windows {
			windowHasDur := false
			for _, e := range w.eps {
				if e.duration > 0 {
					windowHasDur = true
					break
				}
			}
			if windowHasDur {
				addWindow(choices, order, w, model.RankFlatAmbiguous)
			}
		}
	}
}

func addWindow(choices Choices, order []model.Title, w flatWindow, rank int) {
	for k, t := range order {
		choices.add(t.Number, rank, w.eps[k].match)
	}
}

type subseqCandidate struct {
	season          string
	eps             []epEntry
	indices         []int
	hasSlotConflict bool
	extrasAnchored  bool
}

type subseqGroup struct {
	rep             subseqCandidate
	matchesPerSlot  []map[model.Match]struct{}
	hasSlotConflict bool
	extrasAnchored  bool
}

// matchSubsequenceRuns matches an order-preserving majority subsequence of Play All titles
// against contiguous non-flat catalog episode windows when an extra or alternate-cut title
// is interleaved in the DVD's Play All compilation. Candidates are reconciled across all
// releases and against retained stronger matches, weaker contiguous runs, and confirmed
// per-title disc history before promotion.
func matchSubsequenceRuns(
	choices Choices,
	order []model.Title,
	releaseSummaries []releaseExtrasMatch,
	globalExtrasAnchored map[string]map[int]bool,
	opts MatchOptions,
) {
	m := len(order)
	matchedInOrder := 0
	prevRunMatches := make(map[int]map[model.Match]struct{})
	for _, t := range order {
		if choices.hasEpisodeMatch(t.Number) {
			matchedInOrder++
		}
		for r, ms := range choices[t.Number] {
			if r >= model.RankFlatAmbiguous {
				continue
			}
			for mItem := range ms {
				if mItem.Kind == "Episode" {
					if prevRunMatches[t.Number] == nil {
						prevRunMatches[t.Number] = make(map[model.Match]struct{})
					}
					prevRunMatches[t.Number][mItem] = struct{}{}
				}
			}
		}
	}
	retainedStrongMatches := collectRetainedStrongEpisodeMatches(choices)
	if matchedInOrder >= m {
		return
	}

	// Only use positional ConfirmedStartEp when per-title confirmed spans are absent;
	// when per-title ConfirmedTitleEpisodes exist, validate confirmed titles directly
	// against their matched slots instead of assuming zero skipped titles before them.
	wantStart := 0
	if opts.DiscNumber == 1 {
		wantStart = 1
	} else if opts.ConfirmedStartEp > 0 && len(opts.ConfirmedTitleEpisodes) == 0 {
		wantStart = opts.ConfirmedStartEp
	}

	// Search longest strict majority subsequence length L down to 2 (strictly exceeding any
	// contiguous matches already found in order).
	for l := m - 1; l >= 2; l-- {
		if l <= matchedInOrder || l*2 <= m {
			break
		}

		var cands []subseqCandidate
		hasAmbiguousAtL := false

		for _, rs := range releaseSummaries {
			for sn, eps := range rs.seasons {
				if len(eps) < l {
					continue
				}

				// Compute extras-anchored episode set for this season (same cross-release rule as matchFlatPlayAll).
				var anchoredEps map[int]bool
				if rs.matchedDisc >= 0 && rs.extraScore >= 2 {
					for _, e := range eps {
						if e.discIdx == rs.matchedDisc {
							if anchoredEps == nil {
								anchoredEps = make(map[int]bool)
							}
							for ep := e.epNum; ep <= e.epEnd; ep++ {
								anchoredEps[ep] = true
							}
						}
					}
				}
				if len(anchoredEps) == 0 && len(globalExtrasAnchored[sn]) > 0 {
					anchoredEps = globalExtrasAnchored[sn]
				}
				extrasConstraintActive := len(anchoredEps) > 0

				for j := 0; j+l <= len(eps); j++ {
					w := eps[j : j+l]
					if wantStart > 0 && w[0].epNum != wantStart {
						continue
					}
					valid := true
					minDur, maxDur := w[0].duration, w[0].duration
					for k := 0; k < l; k++ {
						if k > 0 && w[k].epNum != w[k-1].epEnd+1 {
							valid = false
							break
						}
						if w[k].duration <= 0 {
							valid = false
							break
						}
						if w[k].duration < minDur {
							minDur = w[k].duration
						}
						if w[k].duration > maxDur {
							maxDur = w[k].duration
						}
						if extrasConstraintActive {
							for ep := w[k].epNum; ep <= w[k].epEnd; ep++ {
								if !anchoredEps[ep] {
									valid = false
									break
								}
							}
							if !valid {
								break
							}
						}
					}
					if !valid || maxDur-minDur <= model.ToleranceSeconds {
						continue
					}

					indices, count := uniqueRuntimeSubsequence(order, w, wantStart > 0)
					if count == 0 {
						continue
					}
					if count >= 2 {
						hasAmbiguousAtL = true
						continue
					}
					// Verify non-flat runtimes on the matched disc titles as well.
					minSec, maxSec := order[indices[0]].Seconds, order[indices[0]].Seconds
					for _, idx := range indices[1:] {
						if order[idx].Seconds < minSec {
							minSec = order[idx].Seconds
						}
						if order[idx].Seconds > maxSec {
							maxSec = order[idx].Seconds
						}
					}
					if maxSec-minSec <= model.ToleranceSeconds {
						continue
					}
					// Contiguous runs of length >= 3 are already handled by matchRuns.
					if l >= 3 && indices[l-1]-indices[0]+1 == l {
						continue
					}
					// Validate against retained stronger matches (>= RankFlatAmbiguous) on order titles.
					if !subseqCompatibleWithRetainedMatches(order, indices, sn, w, retainedStrongMatches) {
						continue
					}
					// Validate against confirmed per-title disc history (including skipped titles and season).
					if !subseqCompatibleWithConfirmedTitles(order, indices, sn, w, opts.ConfirmedTitleEpisodes) {
						continue
					}

					slotConflict := hasSlotReplacementConflict(order, indices, eps, j, anchoredEps, wantStart > 0, opts.ConfirmedTitleEpisodes)
					cands = append(cands, subseqCandidate{
						season:          sn,
						eps:             w,
						indices:         indices,
						hasSlotConflict: slotConflict,
						extrasAnchored:  extrasConstraintActive,
					})
				}
			}
		}

		if len(cands) == 0 {
			if hasAmbiguousAtL {
				// Plausible competing alignments already exist at length L; do not drop to shorter L.
				break
			}
			continue
		}

		// Group candidates across releases by exact (season, title-index -> episode-span) assignment.
		// Preserve slot conflicts across releases so an incomplete release missing a neighboring
		// episode never erases a full release's slot-replacement conflict.
		groupsByKey := make(map[string]*subseqGroup, len(cands))
		var groupKeys []string
		for _, c := range cands {
			key := subseqAssignmentKey(c)
			g, exists := groupsByKey[key]
			if !exists {
				slots := make([]map[model.Match]struct{}, l)
				for k := 0; k < l; k++ {
					slots[k] = map[model.Match]struct{}{c.eps[k].match: {}}
				}
				g = &subseqGroup{
					rep:             c,
					matchesPerSlot:  slots,
					hasSlotConflict: c.hasSlotConflict,
					extrasAnchored:  c.extrasAnchored,
				}
				groupsByKey[key] = g
				groupKeys = append(groupKeys, key)
				continue
			}
			for k := 0; k < l; k++ {
				g.matchesPerSlot[k][c.eps[k].match] = struct{}{}
			}
			if c.hasSlotConflict {
				g.hasSlotConflict = true
			}
			if c.extrasAnchored {
				g.extrasAnchored = true
			}
		}
		sort.Strings(groupKeys)
		groups := make([]*subseqGroup, 0, len(groupKeys))
		for _, k := range groupKeys {
			groups = append(groups, groupsByKey[k])
		}

		likelyRank := model.RankSubseqLikely + l
		possibleRank := model.RankSubseqPossible + l

		if len(groups) == 1 {
			g := groups[0]
			clearWeakerOrderRuns(choices, order)
			if hasAmbiguousAtL {
				addSubseqGroup(choices, order, g, model.RankFlatAmbiguous)
				break
			}
			runConflict := conflictsWithPrevRuns(order, g.rep, prevRunMatches)
			rank := possibleRank
			if l >= 3 && !g.hasSlotConflict && !runConflict {
				rank = likelyRank
			}
			addSubseqGroup(choices, order, g, rank)
			break
		}

		// Multiple distinct assignments matched at the best length L across seasons or releases:
		// narrow using ExistingEpisodes only when there are no competing ambiguous alignments,
		// otherwise withhold promotion and mark all candidates ambiguous.
		clearWeakerOrderRuns(choices, order)
		if !hasAmbiguousAtL && len(opts.ExistingEpisodes) > 0 {
			maxExisting := 0
			for ep := range opts.ExistingEpisodes {
				if ep > maxExisting {
					maxExisting = ep
				}
			}
			var unripped, nextAfter []*subseqGroup
			for _, g := range groups {
				anyExists := false
				for _, e := range g.rep.eps {
					for ep := e.epNum; ep <= e.epEnd; ep++ {
						if opts.ExistingEpisodes[ep] {
							anyExists = true
							break
						}
					}
					if anyExists {
						break
					}
				}
				if !anyExists {
					unripped = append(unripped, g)
					if maxExisting > 0 && g.rep.eps[0].epNum == maxExisting+1 {
						nextAfter = append(nextAfter, g)
					}
				}
			}
			if len(unripped) == 1 {
				g := unripped[0]
				otherExtrasAnchored := false
				for _, og := range groups {
					if og != g && og.extrasAnchored {
						otherExtrasAnchored = true
						break
					}
				}
				runConflict := conflictsWithPrevRuns(order, g.rep, prevRunMatches)
				rank := possibleRank
				if g.extrasAnchored && !otherExtrasAnchored && l >= 3 && !g.hasSlotConflict && !runConflict {
					rank = likelyRank
				}
				addSubseqGroup(choices, order, g, rank)
				break
			}
			if len(nextAfter) == 1 {
				addSubseqGroup(choices, order, nextAfter[0], possibleRank)
				break
			}
		}
		for _, g := range groups {
			addSubseqGroup(choices, order, g, model.RankFlatAmbiguous)
		}
		break
	}
}

func subseqAssignmentKey(c subseqCandidate) string {
	var b strings.Builder
	b.WriteString(c.season)
	b.WriteByte('|')
	for k, idx := range c.indices {
		if k > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%d:%d-%d", idx, c.eps[k].epNum, c.eps[k].epEnd)
	}
	return b.String()
}

func addSubseqGroup(choices Choices, order []model.Title, g *subseqGroup, rank int) {
	for k, idx := range g.rep.indices {
		tNum := order[idx].Number
		for m := range g.matchesPerSlot[k] {
			choices.add(tNum, rank, m)
		}
	}
}

func collectRetainedStrongEpisodeMatches(choices Choices) map[int]map[model.Match]struct{} {
	var retained map[int]map[model.Match]struct{}
	for tNum, ranks := range choices {
		for r, ms := range ranks {
			if r < model.RankFlatAmbiguous {
				continue
			}
			for mItem := range ms {
				if mItem.Kind != "Episode" {
					continue
				}
				if retained == nil {
					retained = make(map[int]map[model.Match]struct{})
				}
				if retained[tNum] == nil {
					retained[tNum] = make(map[model.Match]struct{})
				}
				retained[tNum][mItem] = struct{}{}
			}
		}
	}
	return retained
}

func normalizeSeasonStr(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	norm := strings.TrimLeft(raw, "0")
	if norm == "" {
		return "0"
	}
	return norm
}

func subseqCompatibleWithRetainedMatches(order []model.Title, indices []int, sn string, w []epEntry, retained map[int]map[model.Match]struct{}) bool {
	if len(retained) == 0 {
		return true
	}
	titleToSlot := make(map[int]int, len(indices))
	for slot, idx := range indices {
		titleToSlot[order[idx].Number] = slot
	}
	for tNum, ms := range retained {
		if len(ms) == 0 {
			continue
		}
		slot, matched := titleToSlot[tNum]
		for pm := range ms {
			pmSeason := normalizeSeasonStr(pm.Season)
			pmStart, pmEnd, pmOK := parseEpisodeSpan(pm.Episode)
			if matched {
				if pmSeason != sn || !pmOK || pmStart != w[slot].epNum || pmEnd != w[slot].epEnd {
					return false
				}
				continue
			}
			// Another title (skipped Play All title or non-Play-All title) owns a retained
			// stronger match: reject if it claims an overlapping episode span in the same season.
			if pmSeason == sn && pmOK {
				for _, e := range w {
					if e.epNum <= pmEnd && e.epEnd >= pmStart {
						return false
					}
				}
			}
		}
	}
	return true
}

func subseqCompatibleWithConfirmedTitles(order []model.Title, indices []int, sn string, w []epEntry, confirmed map[int]ConfirmedEpisode) bool {
	if len(confirmed) == 0 {
		return true
	}
	idxToSlot := make(map[int]int, len(indices))
	for slot, idx := range indices {
		idxToSlot[idx] = slot
	}
	for idx, t := range order {
		conf, ok := confirmed[t.Number]
		if !ok {
			continue
		}
		slot, matched := idxToSlot[idx]
		if !matched {
			// A title explicitly confirmed as an episode on this disc must not be skipped.
			return false
		}
		if normalizeSeasonStr(conf.Season) != sn || w[slot].epNum != conf.EpStart || w[slot].epEnd != conf.EpEnd {
			return false
		}
	}
	// Reject if any matched episode overlaps an episode span confirmed to a different title in the same season.
	for slot, idx := range indices {
		tNum := order[idx].Number
		e := w[slot]
		for confTitle, conf := range confirmed {
			if confTitle == tNum || normalizeSeasonStr(conf.Season) != sn {
				continue
			}
			if e.epNum <= conf.EpEnd && e.epEnd >= conf.EpStart {
				return false
			}
		}
	}
	return true
}

func conflictsWithPrevRuns(order []model.Title, c subseqCandidate, prevRunMatches map[int]map[model.Match]struct{}) bool {
	if len(prevRunMatches) == 0 {
		return false
	}
	idxToSlot := make(map[int]int, len(c.indices))
	for slot, idx := range c.indices {
		idxToSlot[idx] = slot
	}
	for idx, t := range order {
		prev := prevRunMatches[t.Number]
		if len(prev) == 0 {
			continue
		}
		slot, matched := idxToSlot[idx]
		if !matched {
			return true
		}
		want := c.eps[slot].match
		for pm := range prev {
			if pm.Season != want.Season || pm.Episode != want.Episode {
				return true
			}
		}
	}
	return false
}

func clearWeakerOrderRuns(choices Choices, order []model.Title) {
	for _, t := range order {
		ranks := choices[t.Number]
		if len(ranks) == 0 {
			continue
		}
		for r := range ranks {
			if r < model.RankFlatAmbiguous {
				delete(ranks, r)
			}
		}
		if len(ranks) == 0 {
			delete(choices, t.Number)
		}
	}
}

// pruneConflictingWeakRuns removes weaker runtime-only episode matches (< RankFlatAmbiguous)
// in any season where a weak match contradicts a retained stronger episode match (>= RankFlatAmbiguous)
// on the same title or claims an overlapping episode span already owned by another title.
func pruneConflictingWeakRuns(choices Choices) {
	type strongOwner struct {
		titleNum int
		season   string
		epStart  int
		epEnd    int
	}
	var strong []strongOwner
	for tNum, ranks := range choices {
		for r, ms := range ranks {
			if r < model.RankFlatAmbiguous {
				continue
			}
			for m := range ms {
				if m.Kind != "Episode" {
					continue
				}
				sn := normalizeSeasonStr(m.Season)
				epStart, epEnd, ok := parseEpisodeSpan(m.Episode)
				if sn == "" || !ok {
					continue
				}
				strong = append(strong, strongOwner{titleNum: tNum, season: sn, epStart: epStart, epEnd: epEnd})
			}
		}
	}
	if len(strong) == 0 {
		return
	}

	conflictSeasons := make(map[string]bool)
	for tNum, ranks := range choices {
		for r, ms := range ranks {
			if r >= model.RankFlatAmbiguous {
				continue
			}
			for m := range ms {
				if m.Kind != "Episode" {
					continue
				}
				sn := normalizeSeasonStr(m.Season)
				epStart, epEnd, ok := parseEpisodeSpan(m.Episode)
				if sn == "" || !ok {
					continue
				}
				for _, owner := range strong {
					if owner.titleNum == tNum {
						if owner.season != sn || owner.epStart != epStart || owner.epEnd != epEnd {
							conflictSeasons[sn] = true
						}
					} else if owner.season == sn && epStart <= owner.epEnd && epEnd >= owner.epStart {
						conflictSeasons[sn] = true
					}
				}
			}
		}
	}
	if len(conflictSeasons) == 0 {
		return
	}

	for tNum, ranks := range choices {
		for r, ms := range ranks {
			if r >= model.RankFlatAmbiguous {
				continue
			}
			for m := range ms {
				if m.Kind == "Episode" && conflictSeasons[normalizeSeasonStr(m.Season)] {
					delete(ms, m)
				}
			}
			if len(ms) == 0 {
				delete(ranks, r)
			}
		}
		if len(ranks) == 0 {
			delete(choices, tNum)
		}
	}
}

// uniqueRuntimeSubsequence counts order-preserving index subsequences of order whose runtimes
// match w within ToleranceSeconds, returning (indices, 1) when unique, (nil, 0) when none match,
// or (nil, 2) when two or more subsequences match.
// When pinFirst is true, order[0] must match w[0] (enforcing Disc 1 / ConfirmedStartEp alignment).
func uniqueRuntimeSubsequence(order []model.Title, w []epEntry, pinFirst bool) ([]int, int) {
	m := len(order)
	l := len(w)
	if l == 0 || m < l {
		return nil, 0
	}
	if pinFirst {
		if absInt(order[0].Seconds-w[0].duration) > model.ToleranceSeconds {
			return nil, 0
		}
		if l == 1 {
			return []int{0}, 1
		}
		rest, cnt := uniqueRuntimeSubsequence(order[1:], w[1:], false)
		if cnt != 1 {
			return nil, cnt
		}
		out := make([]int, l)
		out[0] = 0
		for i, idx := range rest {
			out[i+1] = idx + 1
		}
		return out, 1
	}

	// dp[i][k] = number of subsequences of order[:i] matching w[:k], capped at 2.
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, l+1)
		dp[i][0] = 1
	}
	for i := 1; i <= m; i++ {
		for k := 1; k <= l; k++ {
			cnt := dp[i-1][k]
			if absInt(order[i-1].Seconds-w[k-1].duration) <= model.ToleranceSeconds {
				cnt += dp[i-1][k-1]
				if cnt > 2 {
					cnt = 2
				}
			}
			dp[i][k] = cnt
		}
	}
	if dp[m][l] != 1 {
		return nil, dp[m][l]
	}

	// Backtrack the unique matching subsequence.
	indices := make([]int, l)
	i, k := m, l
	for k > 0 {
		if i > 0 && absInt(order[i-1].Seconds-w[k-1].duration) <= model.ToleranceSeconds && dp[i-1][k-1] == 1 {
			indices[k-1] = i - 1
			i--
			k--
		} else {
			i--
		}
	}
	return indices, 1
}

// hasSlotReplacementConflict reports whether an internally skipped Play All title could
// alternatively be an extended/alternate cut replacing a broadcast episode (shifting either
// the prefix left or suffix right onto runtime-compatible neighboring catalog episodes).
func hasSlotReplacementConflict(order []model.Title, indices []int, eps []epEntry, j int, anchoredEps map[int]bool, pinFirst bool, confirmed map[int]ConfirmedEpisode) bool {
	l := len(indices)
	totalInternalGap := 0
	gapPos := -1
	for p := 1; p < l; p++ {
		gap := indices[p] - indices[p-1] - 1
		if gap > 0 {
			totalInternalGap += gap
			gapPos = p
		}
	}
	if totalInternalGap == 0 {
		return false
	}
	if totalInternalGap > 1 {
		return true
	}

	prefixConfirmed := false
	suffixConfirmed := false
	if len(confirmed) > 0 {
		for k := 0; k < gapPos; k++ {
			if _, ok := confirmed[order[indices[k]].Number]; ok {
				prefixConfirmed = true
				break
			}
		}
		for k := gapPos; k < l; k++ {
			if _, ok := confirmed[order[indices[k]].Number]; ok {
				suffixConfirmed = true
				break
			}
		}
	}

	// Single internal gap at gapPos: check if left-shifting prefix [0..gapPos-1] by 1 episode
	// (treating the skipped title as an extended cut of eps[j+gapPos-1]) is runtime-compatible.
	if !pinFirst && !prefixConfirmed && j >= 1 && eps[j].epNum == eps[j-1].epEnd+1 {
		leftMatches := true
		for k := 0; k < gapPos; k++ {
			e := eps[j-1+k]
			if e.duration <= 0 || absInt(order[indices[k]].Seconds-e.duration) > model.ToleranceSeconds {
				leftMatches = false
				break
			}
		}
		if leftMatches {
			ruledOutByExtras := false
			if len(anchoredEps) > 0 {
				for ep := eps[j-1].epNum; ep <= eps[j-1].epEnd; ep++ {
					if !anchoredEps[ep] {
						ruledOutByExtras = true
						break
					}
				}
			}
			if !ruledOutByExtras {
				return true
			}
		}
	}

	// Check if right-shifting suffix [gapPos..l-1] by 1 episode (treating the skipped title
	// as an extended cut of eps[j+gapPos]) is runtime-compatible.
	if !suffixConfirmed && j+l < len(eps) && eps[j+l].epNum == eps[j+l-1].epEnd+1 {
		rightMatches := true
		for k := gapPos; k < l; k++ {
			e := eps[j+k+1]
			if e.duration <= 0 || absInt(order[indices[k]].Seconds-e.duration) > model.ToleranceSeconds {
				rightMatches = false
				break
			}
		}
		if rightMatches {
			ruledOutByExtras := false
			if len(anchoredEps) > 0 {
				for ep := eps[j+l].epNum; ep <= eps[j+l].epEnd; ep++ {
					if !anchoredEps[ep] {
						ruledOutByExtras = true
						break
					}
				}
			}
			if !ruledOutByExtras {
				return true
			}
		}
	}

	return false
}

// matchDiscRuntimes matches a full catalog disc across editions (e.g. 1080p vs 4K)
// when all episodes on that disc have pairwise-distinct runtimes and match cleanly.
func matchDiscRuntimes(choices Choices, titles []model.Title, discName string, discEps, discExtras []durEntry, playAllNum, discNumber, confirmedStartEp int) {
	if len(discEps) < 2 {
		return
	}
	if discNumber == 1 {
		if dNum := ParseDiscNumber(discName); dNum > 0 && dNum != 1 {
			return
		}
	}
	if discNumber == 1 || confirmedStartEp > 0 {
		wantStart := confirmedStartEp
		if wantStart <= 0 {
			wantStart = 1
		}
		minEp := 0
		for _, e := range discEps {
			if epStart, _, ok := parseEpisodeSpan(e.match.Episode); ok {
				if minEp == 0 || epStart < minEp {
					minEp = epStart
				}
			}
		}
		if minEp != wantStart {
			return
		}
	}
	durs := make([]int, len(discEps))
	for i, e := range discEps {
		durs[i] = e.duration
	}
	sort.Ints(durs)
	for i := 1; i < len(durs); i++ {
		if durs[i]-durs[i-1] <= model.ToleranceSeconds {
			return // Equal-length episodes on this disc cannot be told apart by duration alone.
		}
	}

	var pool []model.Title
	for _, t := range titles {
		if playAllNum <= 0 || t.Number != playAllNum {
			pool = append(pool, t)
		}
	}

	type hitGroup struct {
		titles []model.Title
		match  model.Match
	}
	var epHits []hitGroup
	seen := make(map[int]bool)
	for _, e := range discEps {
		var hits []model.Title
		for _, t := range pool {
			if absInt(t.Seconds-e.duration) <= model.ToleranceSeconds {
				if seen[t.Number] {
					return
				}
				hits = append(hits, t)
			}
		}
		if len(hits) == 0 {
			return
		}
		for _, h := range hits {
			seen[h.Number] = true
		}
		epHits = append(epHits, hitGroup{titles: hits, match: e.match})
	}

	// Corroborate with uniquely-timed long extras (>= 8 min) on the same disc.
	allDurs := append([]int(nil), durs...)
	for _, ex := range discExtras {
		allDurs = append(allDurs, ex.duration)
	}
	var extraHits []hitGroup
	for _, ex := range discExtras {
		if ex.duration < 480 {
			continue
		}
		dupCount := 0
		for _, other := range allDurs {
			if absInt(other-ex.duration) <= model.ToleranceSeconds {
				dupCount++
			}
		}
		if dupCount != 1 {
			continue
		}
		var hits []model.Title
		for _, t := range pool {
			if !seen[t.Number] && absInt(t.Seconds-ex.duration) <= model.ToleranceSeconds {
				hits = append(hits, t)
			}
		}
		if len(hits) == 1 {
			seen[hits[0].Number] = true
			extraHits = append(extraHits, hitGroup{titles: hits, match: ex.match})
		}
	}

	rank := model.RankDiscRuntime + len(discEps) + len(extraHits)
	if rank >= model.RankDVDSource {
		rank = model.RankDVDSource - 1
	}
	for _, g := range append(epHits, extraHits...) {
		for _, t := range g.titles {
			choices.add(t.Number, rank, g.match)
		}
	}
}

func matchRuns(choices Choices, observed []model.Title, hasOrder bool, seasons map[string][]epEntry, discNumber, confirmedStartEp int, confirmed map[int]ConfirmedEpisode) {
	wantStart := confirmedStartEp
	if wantStart <= 0 && discNumber == 1 {
		wantStart = 1
	}
	for sn, eps := range seasons {
		if len(confirmed) > 0 {
			seasonConflict := false
			for _, conf := range confirmed {
				if normalizeSeasonStr(conf.Season) != sn {
					seasonConflict = true
					break
				}
			}
			if seasonConflict {
				continue
			}
		}
		sort.Slice(eps, func(i, j int) bool { return eps[i].epNum < eps[j].epNum })
		baseIdx := -1
		if wantStart > 0 {
			for idx, e := range eps {
				if e.epNum == wantStart {
					baseIdx = idx
					break
				}
			}
			if baseIdx < 0 {
				continue
			}
		}
		for i, first := range observed {
			for j, cand := range eps {
				if wantStart > 0 {
					if hasOrder {
						// In a known Play All order, require position-consistent alignment with
						// wantStart so an extended premiere still matches titles 2..N to E02..EN
						// without ever allowing shifted runs (e.g. title 6 -> E04).
						if j != baseIdx+i {
							continue
						}
					} else if cand.epNum != wantStart {
						continue
					}
				}
				if cand.duration <= 0 || absInt(first.Seconds-cand.duration) > model.ToleranceSeconds {
					continue
				}
				type pair struct {
					t     model.Title
					epNum int
					epEnd int
					m     model.Match
				}
				var run []pair
				minLen, maxLen := first.Seconds, first.Seconds
				for k := 0; i+k < len(observed) && j+k < len(eps); k++ {
					t := observed[i+k]
					e := eps[j+k]
					if k > 0 && e.epNum != eps[j+k-1].epEnd+1 {
						break
					}
					if e.duration <= 0 || absInt(t.Seconds-e.duration) > model.ToleranceSeconds {
						break
					}
					if t.Seconds < minLen {
						minLen = t.Seconds
					}
					if t.Seconds > maxLen {
						maxLen = t.Seconds
					}
					run = append(run, pair{t: t, epNum: e.epNum, epEnd: e.epEnd, m: e.match})
				}
				if len(run) < 3 || maxLen-minLen <= model.ToleranceSeconds {
					continue
				}
				if len(confirmed) > 0 {
					conflict := false
					for _, p := range run {
						if conf, ok := confirmed[p.t.Number]; ok {
							if p.epNum != conf.EpStart || p.epEnd != conf.EpEnd {
								conflict = true
								break
							}
						}
						for confTitle, conf := range confirmed {
							if confTitle == p.t.Number {
								continue
							}
							if p.epNum <= conf.EpEnd && p.epEnd >= conf.EpStart {
								conflict = true
								break
							}
						}
						if conflict {
							break
						}
					}
					if conflict {
						continue
					}
				}
				for _, p := range run {
					choices.add(p.t.Number, len(run), p.m)
				}
			}
		}
	}
}

// BuildSuggestions turns scanned titles + catalog choices into editable UI rows,
// pre-selecting only unambiguous, unique Episode/MainMovie targets.
func BuildSuggestions(titles, order []model.Title, playAllNum int, choices Choices, label, fallbackMedia, outputDir string) []model.Suggestion {
	return BuildSuggestionsWithOptions(titles, order, playAllNum, choices, BuildOptions{
		Label:         label,
		FallbackMedia: fallbackMedia,
		OutputDir:     outputDir,
	})
}

// BuildSuggestionsWithOptions builds UI suggestion rows with Play All sequence metadata,
// zero-DB episode heuristics, and verified auto-selection rules.
func BuildSuggestionsWithOptions(titles, order []model.Title, playAllNum int, choices Choices, opts BuildOptions) []model.Suggestion {
	inOrder := make(map[int]int, len(order)) // title.Number -> 1-based Play All index
	var ordered []model.Title
	for idx, t := range order {
		inOrder[t.Number] = idx + 1
		ordered = append(ordered, t)
	}
	for _, t := range titles {
		if inOrder[t.Number] == 0 && (playAllNum <= 0 || t.Number != playAllNum) {
			ordered = append(ordered, t)
		}
	}
	if playAllNum > 0 {
		for _, t := range titles {
			if t.Number == playAllNum {
				ordered = append(ordered, t)
				break
			}
		}
	}

	// Detect likely episode cluster when there is no Play All order and no catalog matches.
	likelyEpCluster := make(map[int]bool)
	if len(order) == 0 && len(choices) == 0 {
		likelyEpCluster = detectEpisodeCluster(titles, playAllNum)
	}

	// Compute zero-DB starting episode number for unmatched Play All discs when disc/library gives a hint.
	// Disc 1 always starts at episode 1 even when episodes from Disc 1 already exist on disk.
	zeroDBStartEp := 0
	if len(order) >= 2 {
		if opts.DiscNumber == 1 {
			zeroDBStartEp = 1
		} else if len(opts.ExistingEpisodes) > 0 {
			for ep := range opts.ExistingEpisodes {
				if ep > zeroDBStartEp {
					zeroDBStartEp = ep
				}
			}
			if zeroDBStartEp > 0 {
				zeroDBStartEp++
			}
		}
	}
	var zeroDBOnDiskEps map[int]bool
	if zeroDBStartEp > 0 && opts.OutputDir != "" && opts.Season > 0 && opts.FallbackMedia != "" {
		zeroDBOnDiskEps = ScanExistingEpisodes(opts.OutputDir, opts.FallbackMedia, opts.Season)
	}

	// Track whether Play All titles already have catalog episode matches so an unmatched
	// extra/alternate-cut title inside Play All is not assigned a colliding zero-DB episode number.
	matchedOrderCount := 0
	matchedOrderEps := make(map[int]bool)
	matchedOrderPosAligned := true
	for idx, t := range order {
		ranks := choices[t.Number]
		if len(ranks) == 0 {
			continue
		}
		bestRank := 0
		for r := range ranks {
			if r > bestRank {
				bestRank = r
			}
		}
		var epMatches []model.Match
		for m := range ranks[bestRank] {
			if m.Kind == "Episode" {
				epMatches = append(epMatches, m)
			}
		}
		if len(epMatches) == 0 {
			continue
		}
		matchedOrderCount++
		if len(epMatches) == 1 {
			if epStart, epEnd, ok := parseEpisodeSpan(epMatches[0].Episode); ok {
				for ep := epStart; ep <= epEnd; ep++ {
					matchedOrderEps[ep] = true
				}
				if zeroDBStartEp > 0 && epStart != zeroDBStartEp+idx {
					matchedOrderPosAligned = false
				}
			} else {
				matchedOrderPosAligned = false
			}
		} else {
			matchedOrderPosAligned = false
		}
	}

	// First pass: evaluate best rank per title and detect multi-title ties for the same Plex path.
	type candidate struct {
		rank  int
		title model.Title
	}
	pathCandidates := make(map[string][]candidate)
	sugs := make([]model.Suggestion, 0, len(ordered))

	for _, t := range ordered {
		s := model.Suggestion{
			Title: t,
			Media: opts.FallbackMedia,
		}
		if pos := inOrder[t.Number]; pos > 0 {
			s.PlayAllIndex = pos
			s.PlayAllCount = len(order)
		}
		if playAllNum > 0 && t.Number == playAllNum {
			s.IsPlayAll = true
			s.Confidence = "play_all"
			s.StatusLabel = "Play All compilation"
			s.Hidden = true
			sugs = append(sugs, s)
			continue
		}

		ranks := choices[t.Number]
		if len(ranks) > 0 {
			bestRank := 0
			for r := range ranks {
				if r > bestRank {
					bestRank = r
				}
			}
			var matches []model.Match
			for m := range ranks[bestRank] {
				matches = append(matches, m)
			}
			sort.Slice(matches, func(i, j int) bool {
				return matches[i].Describe(bestRank) < matches[j].Describe(bestRank)
			})
			s.ConfidenceRank = bestRank

			if len(matches) > 1 {
				s.Confidence = "ambiguous"
				s.Ambiguous = matches
				var names []string
				for _, m := range matches {
					names = append(names, m.Describe(bestRank))
				}
				if len(names) > 4 {
					s.StatusLabel = fmt.Sprintf("Ambiguous (%d matches): %s / …", len(names), strings.Join(names[:4], " / "))
				} else {
					s.StatusLabel = "Ambiguous: " + strings.Join(names, " / ")
				}
				s.Kind = matches[0].Kind
				s.Media = matches[0].Media
				if matches[0].Season != "" {
					allSameSeason := true
					for _, m := range matches[1:] {
						if m.Season != matches[0].Season {
							allSameSeason = false
							break
						}
					}
					if allSameSeason {
						s.Season = matches[0].Season
					}
				}
			} else {
				m := matches[0]
				s.Kind = m.Kind
				s.Media = m.Media
				s.Season = m.Season
				s.Episode = m.Episode
				s.EpisodeTitle = m.Title
				autoSelectEligible := true
				switch {
				case bestRank >= model.RankCatalog:
					s.Confidence = "catalog"
					s.StatusLabel = m.Describe(bestRank) + " [catalog match]"
				case bestRank >= model.RankDVDSource:
					s.Confidence = "catalog"
					s.StatusLabel = m.Describe(bestRank) + " [DVD catalog match]"
				case bestRank >= model.RankDiscRuntime:
					s.Confidence = "likely"
					s.StatusLabel = m.Describe(bestRank) + " [likely by runtime]"
				case bestRank >= model.RankSubseqLikely:
					s.Confidence = "likely"
					s.StatusLabel = m.Describe(bestRank) + " [likely by runtime]"
				case bestRank == model.RankFlatLikely:
					s.Confidence = "likely"
					s.StatusLabel = m.Describe(bestRank) + " [likely by runtime & library]"
				case bestRank >= model.RankSubseqPossible:
					s.Confidence = "possible"
					s.StatusLabel = m.Describe(bestRank) + " [possible by runtime — verify]"
					autoSelectEligible = false
				case bestRank == model.RankFlatCorroborated:
					s.Confidence = "possible"
					if m.Kind == "Extra" || m.Kind == "DeletedScene" {
						s.StatusLabel = m.Describe(bestRank) + " [likely extra by runtime]"
					} else if strings.HasPrefix(opts.CatalogSource, "tvmaze") {
						s.StatusLabel = m.Describe(bestRank) + " [possible via TVMaze — verify]"
					} else {
						s.StatusLabel = m.Describe(bestRank) + " [possible by extras/disc order — verify]"
					}
					autoSelectEligible = false
				case bestRank == model.RankFlatAmbiguous:
					s.Confidence = "possible"
					s.StatusLabel = m.Describe(bestRank) + " [possible — verify]"
					autoSelectEligible = false
				case bestRank == model.RankMovieRuntime:
					s.Confidence = "possible"
					s.StatusLabel = m.Describe(bestRank) + " [possible movie by runtime]"
				default:
					if inOrder[t.Number] > 0 {
						s.Confidence = "likely"
						s.StatusLabel = m.Describe(bestRank) + " [likely by runtime]"
					} else {
						s.Confidence = "possible"
						s.StatusLabel = m.Describe(bestRank) + " [possible by title order]"
						autoSelectEligible = false
					}
				}

				if m.Kind == "Episode" || m.Kind == "MainMovie" {
					if rel, err := plex.RelativePath(m.Kind, m.Media, m.Season, m.Episode, m.Title); err == nil {
						s.PlexPath = rel
						if opts.OutputDir != "" {
							if _, err := os.Lstat(filepath.Join(opts.OutputDir, rel)); err == nil {
								s.Exists = true
							}
						}
						if autoSelectEligible {
							pathCandidates[rel] = append(pathCandidates[rel], candidate{rank: bestRank, title: t})
						}
					}
				}
			}
		} else if t.Name != "" && t.Name != opts.Label && !genericNameRe.MatchString(t.Name) {
			s.Confidence = "disc_label"
			s.StatusLabel = t.Name + " [disc label]"
		} else if pos := inOrder[t.Number]; pos > 0 {
			s.Kind = "Episode"
			if opts.Season > 0 {
				s.Season = strconv.Itoa(opts.Season)
			}
			canSuggestZeroDB := zeroDBStartEp > 0 && (matchedOrderCount == 0 || (matchedOrderPosAligned && !matchedOrderEps[zeroDBStartEp+pos-1]))
			if matchedOrderCount > 0 && !canSuggestZeroDB {
				s.Confidence = "unidentified"
				s.StatusLabel = fmt.Sprintf("Play All title %d of %d (runtime unmatched — extra or alternate cut?)", pos, len(order))
			} else {
				s.Confidence = "possible"
				if canSuggestZeroDB {
					epNum := zeroDBStartEp + pos - 1
					s.Episode = strconv.Itoa(epNum)
					if zeroDBOnDiskEps[epNum] || opts.ExistingEpisodes[epNum] {
						s.Exists = true
					}
					s.StatusLabel = fmt.Sprintf("Play All episode %d of %d [suggested ep %s — verify]", pos, len(order), s.Episode)
				} else {
					s.StatusLabel = fmt.Sprintf("Play All episode %d of %d", pos, len(order))
				}
			}
		} else if likelyEpCluster[t.Number] {
			s.Confidence = "possible"
			s.EpisodeHint = true
			if opts.Season > 0 {
				s.Kind = "Episode"
				s.Season = strconv.Itoa(opts.Season)
			}
			s.StatusLabel = "Likely episode (matching runtime & chapters — verify)"
		} else if inOrder[t.Number] == 0 && t.Seconds < 480 {
			s.Confidence = "unidentified"
			s.StatusLabel = "Short unidentified title"
			s.Hidden = true
		} else if t.Seconds >= 3600 {
			s.Confidence = "unidentified"
			s.StatusLabel = "Unverified feature-length title or compilation"
		} else {
			s.Confidence = "unidentified"
			s.StatusLabel = "Unidentified"
		}
		sugs = append(sugs, s)
	}

	// Second pass: pre-select only unique winners per Plex destination path.
	winnerTitle := make(map[int]bool)
	tiedPaths := make(map[string]bool)
	for rel, opts := range pathCandidates {
		best := 0
		for _, o := range opts {
			if o.rank > best {
				best = o.rank
			}
		}
		var picks []model.Title
		for _, o := range opts {
			if o.rank == best {
				picks = append(picks, o.title)
			}
		}
		if len(picks) == 1 {
			winnerTitle[picks[0].Number] = true
		} else {
			tiedPaths[rel] = true
		}
	}

	for i := range sugs {
		if winnerTitle[sugs[i].Title.Number] && !sugs[i].Exists {
			sugs[i].Selected = true
		} else if sugs[i].PlexPath != "" && tiedPaths[sugs[i].PlexPath] {
			sugs[i].Confidence = "ambiguous"
			sugs[i].StatusLabel = fmt.Sprintf("%s (multiple titles match — verify manually)", sugs[i].StatusLabel)
		}
	}

	return sugs
}

// detectEpisodeCluster identifies multi-chapter episode-length titles when neither Play All
// nor a catalog match is available (e.g. an unlisted TV Blu-ray or DVD without Play All).
func detectEpisodeCluster(titles []model.Title, playAllNum int) map[int]bool {
	var cands []model.Title
	for _, t := range titles {
		if playAllNum > 0 && t.Number == playAllNum {
			continue
		}
		if t.Seconds >= 900 && t.Seconds <= 4200 && t.Chapters >= 3 {
			cands = append(cands, t)
		}
	}
	if len(cands) < 2 {
		return nil
	}
	// Find the largest cluster of candidates within ±20% of an anchor duration.
	var bestCluster []model.Title
	for _, anchor := range cands {
		tol := anchor.Seconds / 5
		if tol < 120 {
			tol = 120
		}
		var cluster []model.Title
		for _, c := range cands {
			if absInt(c.Seconds-anchor.Seconds) <= tol {
				cluster = append(cluster, c)
			}
		}
		if len(cluster) > len(bestCluster) {
			bestCluster = cluster
		}
	}
	if len(bestCluster) < 2 {
		return nil
	}
	res := make(map[int]bool, len(bestCluster))
	for _, t := range bestCluster {
		res[t.Number] = true
	}
	return res
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
