package metadata

import (
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Supported video container extensions (strictly mp4, m4v, mkv, webm per PRD).
var supportedVideoExts = map[string]bool{
	".mp4":  true,
	".m4v":  true,
	".mkv":  true,
	".webm": true,
}

// Supported external subtitle extensions per PRD.
var supportedSubtitleExts = map[string]bool{
	".srt": true,
	".vtt": true,
	".ass": true,
	".ssa": true,
}

// Supported local artwork image extensions.
var supportedImageExts = map[string]bool{
	".jpg":  true,
	".jpeg": true,
	".png":  true,
	".webp": true,
}

// IsSupportedVideo reports whether the filename has a supported video container extension
// (.mp4, .m4v, .mkv, .webm, case-insensitive).
func IsSupportedVideo(name string) bool {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(name)))
	return supportedVideoExts[ext]
}

// VideoContainer returns the lowercase container name (without leading dot) if supported,
// or an empty string otherwise.
func VideoContainer(name string) string {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(name)))
	if !supportedVideoExts[ext] {
		return ""
	}
	return strings.TrimPrefix(ext, ".")
}

// ParsedMovie holds metadata extracted from a movie file path.
type ParsedMovie struct {
	Title  string
	Year   int
	TMDBID string
	IMDBID string
}

// ParsedEpisode holds metadata extracted from a TV episode file path.
type ParsedEpisode struct {
	SeriesName    string
	SeriesYear    int
	SeriesTMDBID  string
	SeriesIMDBID  string
	SeasonNumber  int
	EpisodeNumber int
	EpisodeEnd    int
	Matched       bool
}

// MatchedSubtitle represents an external subtitle file associated with a video.
type MatchedSubtitle struct {
	FileName  string
	Format    string // "srt" | "vtt" | "ass" | "ssa"
	Language  string
	Title     string
	IsForced  bool
	IsDefault bool
}

// MatchedImage represents a local artwork image discovered alongside media files.
type MatchedImage struct {
	FileName     string
	ImageType    string // "Primary" | "Backdrop" | "Thumb" | "Logo" | "Banner"
	ImageIndex   int
	SeasonNumber int // >= 0 for season-specific artwork (0 = Specials), -1 otherwise
}

// VideoSidecars holds sidecar files matched to a specific video filename.
type VideoSidecars struct {
	VideoName string
	NFO       string
	Subtitles []MatchedSubtitle
	Images    []MatchedImage
}

// SidecarSet holds all sidecar files matched in a single directory.
type SidecarSet struct {
	Videos       map[string]*VideoSidecars
	MovieNFO     string
	TVShowNFO    string
	SeasonNFO    string
	DirImages    []MatchedImage
	SeasonImages map[int][]MatchedImage
}

var (
	reTMDBID = regexp.MustCompile(`(?i)[\[\{]\s*tmdb(?:id)?\s*[-=:]\s*(\d+)\s*[\]\}]`)
	reIMDBID = regexp.MustCompile(`(?i)[\[\{]\s*imdb(?:id)?\s*[-=:]\s*(tt\d+)\s*[\]\}]`)

	// Parenthesized or bracketed 4-digit year, e.g. "(2024)" or "[1999]".
	reBracketYear = regexp.MustCompile(`[\(\[]\s*((?:18|19|20)\d{2})\s*[\)\]]`)
	// Standalone 4-digit year token (delimiters checked without consuming them so adjacent years like 1917.2019 both match).
	reTokenYear = regexp.MustCompile(`(?:18|19|20)\d{2}`)

	// Release/quality/codec markers that indicate the end of a movie/show title.
	reReleaseCut = regexp.MustCompile(`(?i)(?:^|[\s._\-\(\[])(2160p|1080p|1080i|720p|576p|480p|4k|uhd|hdr10\+?|hdr|dv|dovi|dolby[\s._-]?vision|remux|blu-?ray|bdrip|brrip|web-?dl|web-?rip|hdtv|dvdrip|x264|x265|h\.?264|h\.?265|hevc|avc|av1|vp9|10bit|8bit|aac\d*(?:\.\d)?|ac3|eac3|ddp?\d\.\d|dts(?:-hd)?|truehd|atmos|flac|proper|repack|extended|unrated|directors?[\s._-]?cut|theatrical|imax|multi|dual[\s._-]?audio|complete)(?:$|[\s._\-\)\]])`)

	// Bracketed trailing tags like [1080p], [HEVC], etc.
	reBracketTag = regexp.MustCompile(`\[[^\]]*\]|\{[^\}]*\}`)

	// Episode patterns.
	reSxxExx = regexp.MustCompile(`(?i)(?:^|[\s._\-\(\[])S(\d{1,3})[\s._\-]?E(\d{1,4})(?:[\s._\-]?E(\d{1,4}))?(?:$|[\s._\-\)\]])`)
	reNxNN   = regexp.MustCompile(`(?i)(?:^|[\s._\-\(\[])(\d{1,2})x(\d{1,4})(?:-(\d{1,4}))?(?:$|[\s._\-\)\]])`)
	reEPxx   = regexp.MustCompile(`(?i)(?:^|[\s._\-\(\[])EP?(\d{1,4})(?:[\s._\-]?EP?(\d{1,4}))?(?:$|[\s._\-\)\]])`)
	reCNep   = regexp.MustCompile(`第\s*(\d{1,4})\s*[集话話]`)

	// Season directory patterns.
	reSeasonDir   = regexp.MustCompile(`(?i)^(?:season|series|s)[\s._\-]*(\d{1,3})$`)
	reCNSeasonDir = regexp.MustCompile(`^第\s*(\d{1,3})\s*季$`)
	reSpecialsDir = regexp.MustCompile(`(?i)^(?:specials?|sp|sps|ova|extras?)$`)

	// Season-specific image filenames in a series root directory.
	reSeasonImage         = regexp.MustCompile(`(?i)^season[\s._\-]*(\d{1,3})-(poster|fanart|backdrop|art|banner|thumb|landscape)(\d*)$`)
	reSeasonSpecialsImage = regexp.MustCompile(`(?i)^season[\s._\-]*specials?-(poster|fanart|backdrop|art|banner|thumb|landscape)(\d*)$`)

	// Generic filenames / bucket directories that should not override a real title.
	genericFileStems = map[string]bool{
		"movie": true, "video": true, "film": true, "index": true,
		"main": true, "feature": true, "part1": true, "cd1": true, "disc1": true,
	}
	genericDirNames = map[string]bool{
		"movies": true, "movie": true, "films": true, "film": true,
		"tv": true, "tvshows": true, "tv shows": true, "shows": true, "series": true,
		"anime": true, "videos": true, "media": true, "4k": true, "uhd": true,
		"1080p": true, "720p": true, "downloads": true, "library": true,
	}
)

// ParseMovieFilename extracts movie title, year, and optional TMDB/IMDB ID overrides
// from a relative VFS path (supporting both folder-per-movie and flat movie layouts).
func ParseMovieFilename(relPath string) ParsedMovie {
	clean := normalizeRelPath(relPath)
	if clean == "" || clean == "." || clean == "/" {
		return ParsedMovie{}
	}

	base := path.Base(clean)
	ext := path.Ext(base)
	fileStem := base
	if supportedVideoExts[strings.ToLower(ext)] {
		fileStem = strings.TrimSuffix(base, ext)
	}

	fTMDB, fIMDB := extractExternalIDs(fileStem)
	fTitle, fYear := parseTitleAndYear(fileStem)

	dir := path.Dir(clean)
	var dTitle, dTMDB, dIMDB string
	var dYear int
	hasParent := dir != "." && dir != "/" && dir != ""
	if hasParent {
		parentBase := path.Base(dir)
		if !genericDirNames[strings.ToLower(strings.TrimSpace(parentBase))] {
			dTMDB, dIMDB = extractExternalIDs(parentBase)
			dTitle, dYear = parseTitleAndYear(parentBase)
		}
	}

	res := ParsedMovie{
		Title:  fTitle,
		Year:   fYear,
		TMDBID: firstNonEmpty(fTMDB, dTMDB),
		IMDBID: firstNonEmpty(fIMDB, dIMDB),
	}

	fileIsGeneric := fTitle == "" || genericFileStems[strings.ToLower(fTitle)]

	if dTitle != "" {
		switch {
		case fileIsGeneric:
			res.Title = dTitle
			if res.Year == 0 {
				res.Year = dYear
			}
		case res.Year == 0 && dYear > 0:
			// Folder-per-movie where the folder has the clean "Title (Year)" and the
			// video file omits the year (e.g. "Inception (2010)/Inception.1080p.mkv").
			res.Year = dYear
			if strings.EqualFold(fTitle, dTitle) || len(dTitle) > len(fTitle) {
				res.Title = dTitle
			}
		case res.Year == 0 && dTMDB != "":
			res.Title = dTitle
		}
	}

	return res
}

// ParseEpisodePath extracts series name, year, TMDB/IMDB ID, season number (including 0 for
// Specials/S00), and episode number from a relative VFS path.
func ParseEpisodePath(relPath string) ParsedEpisode {
	clean := normalizeRelPath(relPath)
	if clean == "" || clean == "." || clean == "/" {
		return ParsedEpisode{}
	}

	segments := strings.Split(strings.Trim(clean, "/"), "/")
	if len(segments) == 0 {
		return ParsedEpisode{}
	}

	base := segments[len(segments)-1]
	ext := path.Ext(base)
	fileStem := base
	if supportedVideoExts[strings.ToLower(ext)] {
		fileStem = strings.TrimSuffix(base, ext)
	}

	var dirSeason int
	var hasDirSeason bool
	var seriesDir string

	if len(segments) >= 2 {
		parent := segments[len(segments)-2]
		if sn, ok := parseSeasonDir(parent); ok {
			dirSeason = sn
			hasDirSeason = true
			if len(segments) >= 3 {
				cand := segments[len(segments)-3]
				if !genericDirNames[strings.ToLower(strings.TrimSpace(cand))] {
					seriesDir = cand
				}
			}
		} else if !genericDirNames[strings.ToLower(strings.TrimSpace(parent))] {
			seriesDir = parent
		}
	}

	res := ParsedEpisode{}

	// Try matching episode markers in filename stem.
	var prefix string
	if season, ep, epEnd, idx, ok := matchSeasonEpisode(fileStem); ok {
		res.SeasonNumber = season
		res.EpisodeNumber = ep
		res.EpisodeEnd = epEnd
		res.Matched = true
		prefix = fileStem[:idx]
	} else if ep, epEnd, idx, ok := matchEpisodeOnly(fileStem); ok {
		res.EpisodeNumber = ep
		res.EpisodeEnd = epEnd
		res.Matched = true
		if hasDirSeason {
			res.SeasonNumber = dirSeason
		} else {
			res.SeasonNumber = 1
		}
		prefix = fileStem[:idx]
	}

	// External IDs: series directory takes precedence, fallback to filename.
	dTMDB, dIMDB := extractExternalIDs(seriesDir)
	fTMDB, fIMDB := extractExternalIDs(fileStem)
	res.SeriesTMDBID = firstNonEmpty(dTMDB, fTMDB)
	res.SeriesIMDBID = firstNonEmpty(dIMDB, fIMDB)

	// Series name & year: prefer series directory when present, else filename prefix.
	if seriesDir != "" {
		res.SeriesName, res.SeriesYear = parseTitleAndYear(seriesDir)
	}
	if res.SeriesName == "" && strings.TrimSpace(prefix) != "" {
		res.SeriesName, res.SeriesYear = parseTitleAndYear(prefix)
	} else if res.SeriesYear == 0 && strings.TrimSpace(prefix) != "" {
		_, py := parseTitleAndYear(prefix)
		if py > 0 {
			res.SeriesYear = py
		}
	}

	return res
}

// MatchSidecars classifies all files in a directory into per-video sidecars (subtitles, NFO,
// images) and directory-level metadata/images (movie.nfo, tvshow.nfo, season.nfo, poster,
// fanart, seasonXX-poster, etc.).
func MatchSidecars(videoNames []string, allFileNames []string) SidecarSet {
	set := SidecarSet{
		Videos:       make(map[string]*VideoSidecars, len(videoNames)),
		SeasonImages: make(map[int][]MatchedImage),
	}

	type videoEntry struct {
		name      string
		base      string
		stem      string
		lowerStem string
	}

	videos := make([]videoEntry, 0, len(videoNames))
	videoSet := make(map[string]bool, len(videoNames))
	for _, v := range videoNames {
		base := path.Base(v)
		ext := path.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		videos = append(videos, videoEntry{
			name:      v,
			base:      base,
			stem:      stem,
			lowerStem: strings.ToLower(stem),
		})
		videoSet[strings.ToLower(base)] = true
		set.Videos[v] = &VideoSidecars{VideoName: v}
	}

	for _, f := range allFileNames {
		base := path.Base(f)
		lowerBase := strings.ToLower(base)
		if videoSet[lowerBase] {
			continue
		}

		ext := strings.ToLower(path.Ext(base))
		stem := base[:len(base)-len(path.Ext(base))]
		lowerStem := strings.ToLower(stem)

		// Directory-level NFOs (recorded even if a video is literally named "movie.mkv").
		if ext == ".nfo" {
			switch lowerBase {
			case "movie.nfo":
				if set.MovieNFO == "" {
					set.MovieNFO = f
				}
			case "tvshow.nfo":
				if set.TVShowNFO == "" {
					set.TVShowNFO = f
				}
			case "season.nfo":
				if set.SeasonNFO == "" {
					set.SeasonNFO = f
				}
			}
		}

		// Try matching against the longest video stem.
		var matchedVideo string
		longestStem := -1
		var matchedKind string
		var matchedSub MatchedSubtitle
		var matchedImg MatchedImage

		for _, v := range videos {
			if len(v.stem) == 0 {
				continue
			}
			switch {
			case ext == ".nfo":
				if lowerStem == v.lowerStem && len(v.stem) > longestStem {
					matchedVideo = v.name
					longestStem = len(v.stem)
					matchedKind = "nfo"
				}
			case supportedSubtitleExts[ext]:
				if sub, ok := matchVideoSubtitle(f, stem, lowerStem, ext, v.stem, v.lowerStem); ok && len(v.stem) > longestStem {
					matchedVideo = v.name
					longestStem = len(v.stem)
					matchedKind = "subtitle"
					matchedSub = sub
				}
			case supportedImageExts[ext]:
				if img, ok := matchVideoImage(f, lowerStem, v.lowerStem); ok && len(v.stem) > longestStem {
					matchedVideo = v.name
					longestStem = len(v.stem)
					matchedKind = "image"
					matchedImg = img
				}
			}
		}

		if matchedVideo != "" {
			vs := set.Videos[matchedVideo]
			switch matchedKind {
			case "nfo":
				if vs.NFO == "" {
					vs.NFO = f
				}
			case "subtitle":
				vs.Subtitles = append(vs.Subtitles, matchedSub)
			case "image":
				vs.Images = append(vs.Images, matchedImg)
			}
			continue
		}

		// Directory-level and season-level images.
		if supportedImageExts[ext] {
			if img, ok := matchSeasonImage(f, lowerStem); ok {
				set.SeasonImages[img.SeasonNumber] = append(set.SeasonImages[img.SeasonNumber], img)
				continue
			}
			if img, ok := matchDirImage(f, lowerStem); ok {
				set.DirImages = append(set.DirImages, img)
			}
		}
	}

	// Deterministic ordering for all collections.
	for _, vs := range set.Videos {
		sort.Slice(vs.Subtitles, func(i, j int) bool {
			return vs.Subtitles[i].FileName < vs.Subtitles[j].FileName
		})
		sortImages(vs.Images)
	}
	sortImages(set.DirImages)
	for sn := range set.SeasonImages {
		sortImages(set.SeasonImages[sn])
	}

	return set
}

func matchVideoSubtitle(fileName, stem, lowerStem, ext, videoStem, videoLowerStem string) (MatchedSubtitle, bool) {
	if lowerStem == videoLowerStem {
		return MatchedSubtitle{
			FileName: fileName,
			Format:   strings.TrimPrefix(ext, "."),
		}, true
	}
	prefix := videoLowerStem + "."
	if !strings.HasPrefix(lowerStem, prefix) {
		return MatchedSubtitle{}, false
	}
	// Preserve original qualifier casing when byte offsets align with videoStem;
	// otherwise safely slice lowerStem (Unicode characters like 'İ' expand under ToLower).
	origSuffix := lowerStem[len(prefix):]
	if len(stem) > len(videoStem) && stem[len(videoStem)] == '.' && strings.ToLower(stem[:len(videoStem)]) == videoLowerStem {
		origSuffix = stem[len(videoStem)+1:]
	}
	qualifiers := strings.Split(origSuffix, ".")
	if len(qualifiers) < 1 || len(qualifiers) > 2 {
		return MatchedSubtitle{}, false
	}
	for _, q := range qualifiers {
		if strings.TrimSpace(q) == "" {
			return MatchedSubtitle{}, false
		}
	}

	sub := MatchedSubtitle{
		FileName: fileName,
		Format:   strings.TrimPrefix(ext, "."),
	}
	var titleParts []string
	for _, rawQ := range qualifiers {
		q := strings.TrimSpace(rawQ)
		lq := strings.ToLower(q)
		switch lq {
		case "forced", "force":
			sub.IsForced = true
			titleParts = append(titleParts, "Forced")
		case "default", "def":
			sub.IsDefault = true
			titleParts = append(titleParts, "Default")
		case "sdh", "cc", "hi":
			titleParts = append(titleParts, strings.ToUpper(lq))
		default:
			if sub.Language == "" {
				sub.Language = lq
			}
			titleParts = append(titleParts, q)
		}
	}
	sub.Title = strings.Join(titleParts, " ")
	return sub, true
}

func matchVideoImage(fileName, lowerStem, videoLowerStem string) (MatchedImage, bool) {
	if !strings.HasPrefix(lowerStem, videoLowerStem) {
		return MatchedImage{}, false
	}
	suffix := strings.TrimPrefix(lowerStem, videoLowerStem)
	if suffix == "" {
		return MatchedImage{
			FileName:     fileName,
			ImageType:    "Primary",
			ImageIndex:   0,
			SeasonNumber: -1,
		}, true
	}
	if !strings.HasPrefix(suffix, "-") {
		return MatchedImage{}, false
	}
	tag := strings.TrimPrefix(suffix, "-")
	imgType, idx, ok := classifyImageTag(tag)
	if !ok {
		return MatchedImage{}, false
	}
	return MatchedImage{
		FileName:     fileName,
		ImageType:    imgType,
		ImageIndex:   idx,
		SeasonNumber: -1,
	}, true
}

func matchDirImage(fileName, lowerStem string) (MatchedImage, bool) {
	imgType, idx, ok := classifyImageTag(lowerStem)
	if !ok {
		return MatchedImage{}, false
	}
	return MatchedImage{
		FileName:     fileName,
		ImageType:    imgType,
		ImageIndex:   idx,
		SeasonNumber: -1,
	}, true
}

func matchSeasonImage(fileName, lowerStem string) (MatchedImage, bool) {
	if m := reSeasonSpecialsImage.FindStringSubmatch(lowerStem); m != nil {
		imgType, idx, ok := classifyImageTag(m[1] + m[2])
		if !ok {
			return MatchedImage{}, false
		}
		return MatchedImage{
			FileName:     fileName,
			ImageType:    imgType,
			ImageIndex:   idx,
			SeasonNumber: 0,
		}, true
	}
	if m := reSeasonImage.FindStringSubmatch(lowerStem); m != nil {
		sn, err := strconv.Atoi(m[1])
		if err != nil {
			return MatchedImage{}, false
		}
		imgType, idx, ok := classifyImageTag(m[2] + m[3])
		if !ok {
			return MatchedImage{}, false
		}
		return MatchedImage{
			FileName:     fileName,
			ImageType:    imgType,
			ImageIndex:   idx,
			SeasonNumber: sn,
		}, true
	}
	return MatchedImage{}, false
}

func classifyImageTag(tag string) (imageType string, index int, ok bool) {
	switch tag {
	case "poster", "folder", "cover":
		return "Primary", 0, true
	case "fanart", "backdrop", "art":
		return "Backdrop", 0, true
	case "thumb", "landscape":
		return "Thumb", 0, true
	case "clearlogo", "logo":
		return "Logo", 0, true
	case "banner":
		return "Banner", 0, true
	}
	if n, matched := parsePositiveNumericSuffix(tag, "fanart"); matched {
		return "Backdrop", n, true
	}
	if n, matched := parsePositiveNumericSuffix(tag, "backdrop"); matched {
		return "Backdrop", n, true
	}
	if n, matched := parsePositiveNumericSuffix(tag, "art"); matched {
		return "Backdrop", n, true
	}
	return "", 0, false
}

func parsePositiveNumericSuffix(value, prefix string) (int, bool) {
	if !strings.HasPrefix(value, prefix) {
		return 0, false
	}
	rest := strings.TrimPrefix(value, prefix)
	if rest == "" {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func hasImageTagSuffix(stem, tag string) bool {
	return stem == tag || strings.HasSuffix(stem, "-"+tag)
}

func imagePriorityRank(img MatchedImage) int {
	base := strings.ToLower(path.Base(img.FileName))
	stem := strings.TrimSuffix(base, path.Ext(base))
	// Prefer canonical names (poster > folder > cover > bare <stem>, clearlogo > logo, fanart > backdrop > art).
	switch {
	case hasImageTagSuffix(stem, "poster"):
		return 0
	case hasImageTagSuffix(stem, "folder"):
		return 1
	case hasImageTagSuffix(stem, "cover"):
		return 2
	case hasImageTagSuffix(stem, "clearlogo"):
		return 0
	case hasImageTagSuffix(stem, "logo"):
		return 1
	case hasImageTagSuffix(stem, "fanart"):
		return 0
	case hasImageTagSuffix(stem, "backdrop"):
		return 1
	case hasImageTagSuffix(stem, "art"):
		return 2
	case hasImageTagSuffix(stem, "thumb"):
		return 0
	case hasImageTagSuffix(stem, "landscape"):
		return 1
	default:
		return 5
	}
}

func sortImages(imgs []MatchedImage) {
	sort.Slice(imgs, func(i, j int) bool {
		if imgs[i].ImageType != imgs[j].ImageType {
			return imgs[i].ImageType < imgs[j].ImageType
		}
		if imgs[i].ImageIndex != imgs[j].ImageIndex {
			return imgs[i].ImageIndex < imgs[j].ImageIndex
		}
		ri, rj := imagePriorityRank(imgs[i]), imagePriorityRank(imgs[j])
		if ri != rj {
			return ri < rj
		}
		return imgs[i].FileName < imgs[j].FileName
	})
}

func normalizeRelPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return ""
	}
	return path.Clean(p)
}

func extractExternalIDs(s string) (tmdbID, imdbID string) {
	if m := reTMDBID.FindStringSubmatch(s); m != nil {
		tmdbID = m[1]
	}
	if m := reIMDBID.FindStringSubmatch(s); m != nil {
		imdbID = m[1]
	}
	return tmdbID, imdbID
}

func parseTitleAndYear(raw string) (string, int) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", 0
	}

	// Remove explicit external ID markers first.
	s = reTMDBID.ReplaceAllString(s, " ")
	s = reIMDBID.ReplaceAllString(s, " ")

	var year int
	titlePart := s

	// Prefer parenthesized/bracketed year "(YYYY)" or "[YYYY]" appearing after title text.
	bracketMatches := reBracketYear.FindAllStringSubmatchIndex(s, -1)
	for i := len(bracketMatches) - 1; i >= 0; i-- {
		m := bracketMatches[i]
		// Ensure there is non-empty title text before this bracketed year.
		if strings.TrimSpace(s[:m[0]]) != "" {
			if y, err := strconv.Atoi(s[m[2]:m[3]]); err == nil {
				year = y
				titlePart = s[:m[0]]
				break
			}
		}
	}

	// Otherwise look for a standalone year token after the start of the title
	// (so titles like "1917" or "2001 A Space Odyssey" don't eat their own leading year).
	if year == 0 {
		tokenMatches := reTokenYear.FindAllStringIndex(s, -1)
		for i := len(tokenMatches) - 1; i >= 0; i-- {
			start, end := tokenMatches[i][0], tokenMatches[i][1]
			if start == 0 || !isYearBoundary(s[start-1]) {
				continue
			}
			if end < len(s) && !isYearBoundary(s[end]) {
				continue
			}
			if strings.TrimSpace(s[:start]) == "" {
				continue
			}
			if y, err := strconv.Atoi(s[start:end]); err == nil {
				year = y
				titlePart = s[:start]
				break
			}
		}
	}

	// Cut off release/codec/resolution metadata from the title portion.
	if loc := reReleaseCut.FindStringIndex(titlePart); loc != nil && loc[0] > 0 {
		titlePart = titlePart[:loc[0]]
	}

	// Remove remaining bracketed release tags like [1080p] or [SubGroup].
	titlePart = reBracketTag.ReplaceAllString(titlePart, " ")

	return cleanTitle(titlePart), year
}

func isYearBoundary(b byte) bool {
	switch b {
	case ' ', '\t', '.', '_', '-', '(', ')', '[', ']':
		return true
	default:
		return false
	}
}

func cleanTitle(s string) string {
	s = strings.ReplaceAll(s, "_", " ")
	// Only treat dots as word separators when the title doesn't already use spaces
	// (preserves titles like "Dr. Strangelove" or "Mr. Nobody").
	if !strings.Contains(strings.TrimSpace(s), " ") {
		s = strings.ReplaceAll(s, ".", " ")
	}
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "-._()[] ")
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func parseSeasonDir(dirName string) (int, bool) {
	d := strings.TrimSpace(dirName)
	if reSpecialsDir.MatchString(d) {
		return 0, true
	}
	if m := reSeasonDir.FindStringSubmatch(d); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n, true
		}
	}
	if m := reCNSeasonDir.FindStringSubmatch(d); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n, true
		}
	}
	return 0, false
}

func matchSeasonEpisode(stem string) (season, episode, episodeEnd, matchIdx int, ok bool) {
	if loc := reSxxExx.FindStringSubmatchIndex(stem); loc != nil {
		s, err1 := strconv.Atoi(stem[loc[2]:loc[3]])
		e, err2 := strconv.Atoi(stem[loc[4]:loc[5]])
		if err1 == nil && err2 == nil {
			var eEnd int
			if loc[6] >= 0 && loc[7] >= 0 {
				eEnd, _ = strconv.Atoi(stem[loc[6]:loc[7]])
			}
			return s, e, eEnd, loc[0], true
		}
	}
	if loc := reNxNN.FindStringSubmatchIndex(stem); loc != nil {
		s, err1 := strconv.Atoi(stem[loc[2]:loc[3]])
		e, err2 := strconv.Atoi(stem[loc[4]:loc[5]])
		if err1 == nil && err2 == nil {
			var eEnd int
			if loc[6] >= 0 && loc[7] >= 0 {
				eEnd, _ = strconv.Atoi(stem[loc[6]:loc[7]])
			}
			return s, e, eEnd, loc[0], true
		}
	}
	return 0, 0, 0, 0, false
}

func matchEpisodeOnly(stem string) (episode, episodeEnd, matchIdx int, ok bool) {
	if loc := reEPxx.FindStringSubmatchIndex(stem); loc != nil {
		e, err := strconv.Atoi(stem[loc[2]:loc[3]])
		if err == nil {
			var eEnd int
			if loc[4] >= 0 && loc[5] >= 0 {
				eEnd, _ = strconv.Atoi(stem[loc[4]:loc[5]])
			}
			return e, eEnd, loc[0], true
		}
	}
	if loc := reCNep.FindStringSubmatchIndex(stem); loc != nil {
		e, err := strconv.Atoi(stem[loc[2]:loc[3]])
		if err == nil {
			return e, 0, loc[0], true
		}
	}
	return 0, 0, 0, false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
