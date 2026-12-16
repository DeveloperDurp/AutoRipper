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
	underscoresRe = regexp.MustCompile(`_+`)
	titleSplitRe  = regexp.MustCompile(`(?i)[\s:(.-]+(?:(?:the\s+)?complete\s+(?:series|(?:` + ordWords + `|\d+(?:st|nd|rd|th)?)\s+season)|(?:` + ordWords + `|\d+(?:st|nd|rd|th)?)\s+season|s(?:eason)?\s*(?:\d+(?:d\d+)?|` + ordWords + `)|d(?:is[ck])?\s*\d+|blu[ -]?ray|dvd|uhd|4k|bd\d*)\b`)
	yearSuffixRe  = regexp.MustCompile(`\s+\((?:19|20)\d\d\)$`)
	seasonNumRe   = regexp.MustCompile(`(?i)\bS(?:eason)?\s*(\d+)`)
	seasonOrdRe   = regexp.MustCompile(`(?i)\b(?:(` + ordWords + `)\s+season|season\s+(` + ordWords + `))\b`)
	discNumRe     = regexp.MustCompile(`(?i)(?:^|[\s_\d])D(?:is[ck])?\s*(\d+)\b`)
	genericNameRe = regexp.MustCompile(`^[A-Z]?\d+$`)
)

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

// ParseDiscNumber extracts a disc number ("Disc 2", "D2", "S5D2").
func ParseDiscNumber(tags string) int {
	tags = strings.ReplaceAll(tags, "_", " ")
	if m := discNumRe.FindStringSubmatch(tags); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	return 0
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

type epEntry struct {
	epNum    int
	duration int
	match    model.Match
}

type durEntry struct {
	duration int
	match    model.Match
}

// MatchCatalog cross-references scanned titles against TheDiscDB nodes across all confidence tiers.
func MatchCatalog(nodes []MediaNode, titles []model.Title, order []model.Title, season int, gid string, playAllNum int) Choices {
	choices := make(Choices)
	observed := order
	if len(observed) == 0 {
		for _, t := range titles {
			if t.Seconds >= 480 && t.Seconds <= 5400 {
				observed = append(observed, t)
			}
		}
	}

	gid = strings.ToUpper(strings.TrimSpace(gid))

	for _, media := range nodes {
		yearStr := ""
		if media.Year > 0 {
			yearStr = strconv.Itoa(media.Year)
		}
		for _, release := range media.Releases {
			seasons := make(map[string][]epEntry)
			for _, disc := range release.Discs {
				sameID := gid != "" && gid == strings.ToUpper(disc.GlobalDiscID)
				var discEps, discExtras []durEntry
				for _, entry := range disc.Titles {
					if entry.Item == nil || entry.Item.Title == "" || entry.Duration == "" {
						continue
					}
					dur, err := makemkv.ParseSeconds(entry.Duration)
					if err != nil {
						continue
					}
					sn, ep := entry.Item.Season, entry.Item.Episode
					m := model.Match{
						Kind:    entry.Item.Type,
						Media:   media.Title,
						Title:   entry.Item.Title,
						Year:    yearStr,
						Season:  sn,
						Episode: ep,
					}
					if m.Kind == "Episode" {
						if season > 0 && strings.TrimLeft(sn, "0") != strconv.Itoa(season) {
							continue
						}
						firstEp := strings.SplitN(ep, "-", 2)[0]
						if epInt, err := strconv.Atoi(firstEp); err == nil && sn != "" {
							seasons[sn] = append(seasons[sn], epEntry{epNum: epInt, duration: dur, match: m})
							discEps = append(discEps, durEntry{duration: dur, match: m})
						}
					} else if m.Kind == "Extra" {
						discExtras = append(discExtras, durEntry{duration: dur, match: m})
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
						if m.Kind == "MainMovie" && (playAllNum <= 0 || t.Number != playAllNum) {
							choices.add(t.Number, model.RankMovieRuntime, m)
						}
					}
				}
				matchDiscRuntimes(choices, titles, discEps, discExtras, playAllNum)
			}
			matchRuns(choices, observed, seasons)
		}
	}
	return choices
}

// matchDiscRuntimes matches a full catalog disc across editions (e.g. 1080p vs 4K)
// when all episodes on that disc have pairwise-distinct runtimes and match cleanly.
func matchDiscRuntimes(choices Choices, titles []model.Title, discEps, discExtras []durEntry, playAllNum int) {
	if len(discEps) < 2 {
		return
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
	if rank >= model.RankCatalog {
		rank = model.RankCatalog - 1
	}
	for _, g := range append(epHits, extraHits...) {
		for _, t := range g.titles {
			choices.add(t.Number, rank, g.match)
		}
	}
}

func matchRuns(choices Choices, observed []model.Title, seasons map[string][]epEntry) {
	for _, eps := range seasons {
		sort.Slice(eps, func(i, j int) bool { return eps[i].epNum < eps[j].epNum })
		for i, first := range observed {
			for j, cand := range eps {
				if absInt(first.Seconds-cand.duration) > model.ToleranceSeconds {
					continue
				}
				type pair struct {
					t model.Title
					m model.Match
				}
				var run []pair
				minLen, maxLen := first.Seconds, first.Seconds
				for k := 0; i+k < len(observed) && j+k < len(eps); k++ {
					t := observed[i+k]
					e := eps[j+k]
					if absInt(t.Seconds-e.duration) > model.ToleranceSeconds {
						break
					}
					if t.Seconds < minLen {
						minLen = t.Seconds
					}
					if t.Seconds > maxLen {
						maxLen = t.Seconds
					}
					run = append(run, pair{t: t, m: e.match})
				}
				if len(run) < 3 || maxLen-minLen <= model.ToleranceSeconds {
					continue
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
	inOrder := make(map[int]bool, len(order))
	var ordered []model.Title
	for _, t := range order {
		inOrder[t.Number] = true
		ordered = append(ordered, t)
	}
	for _, t := range titles {
		if !inOrder[t.Number] && (playAllNum <= 0 || t.Number != playAllNum) {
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
			Media: fallbackMedia,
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
				s.StatusLabel = "Ambiguous: " + strings.Join(names, " / ")
				s.Kind = matches[0].Kind
				s.Media = matches[0].Media
			} else {
				m := matches[0]
				s.Kind = m.Kind
				s.Media = m.Media
				s.Season = m.Season
				s.Episode = m.Episode
				s.EpisodeTitle = m.Title
				switch {
				case bestRank >= model.RankCatalog:
					s.Confidence = "catalog"
					s.StatusLabel = m.Describe(bestRank) + " [catalog match]"
				case bestRank >= model.RankDiscRuntime:
					s.Confidence = "likely"
					s.StatusLabel = m.Describe(bestRank) + " [likely by runtime]"
				case bestRank == model.RankMovieRuntime:
					s.Confidence = "possible"
					s.StatusLabel = m.Describe(bestRank) + " [possible movie by runtime]"
				default:
					if inOrder[t.Number] {
						s.Confidence = "likely"
						s.StatusLabel = m.Describe(bestRank) + " [likely by runtime]"
					} else {
						s.Confidence = "possible"
						s.StatusLabel = m.Describe(bestRank) + " [possible by title order]"
					}
				}

				if m.Kind == "Episode" || m.Kind == "MainMovie" {
					if rel, err := plex.RelativePath(m.Kind, m.Media, m.Season, m.Episode, m.Title); err == nil {
						s.PlexPath = rel
						if outputDir != "" {
							if _, err := os.Lstat(filepath.Join(outputDir, rel)); err == nil {
								s.Exists = true
							}
						}
						eligible := !(bestRank > model.RankMovieRuntime && bestRank < model.RankDiscRuntime && !inOrder[t.Number])
						if eligible {
							pathCandidates[rel] = append(pathCandidates[rel], candidate{rank: bestRank, title: t})
						}
					}
				}
			}
		} else if t.Name != "" && t.Name != label && !genericNameRe.MatchString(t.Name) {
			s.Confidence = "disc_label"
			s.StatusLabel = t.Name + " [disc label]"
		} else if !inOrder[t.Number] && t.Seconds < 480 {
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

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
