package metadata

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// NFOActor represents an actor entry parsed from a Kodi/Jellyfin NFO file.
type NFOActor struct {
	Name   string
	Role   string
	Thumb  string
	TMDBID string
	Order  int
}

// NFOData holds structured metadata parsed from a Kodi/Jellyfin XML NFO file
// (<movie>, <tvshow>, <season>, or <episodedetails>).
type NFOData struct {
	Kind            string // "movie" | "tvshow" | "season" | "episodedetails"
	Title           string
	OriginalTitle   string
	SortTitle       string
	Overview        string // plot, falling back to outline
	Year            int
	PremiereDate    string // premiered, falling back to aired (YYYY-MM-DD)
	CommunityRating float64
	OfficialRating  string // mpaa
	Season          int
	HasSeason       bool
	Episode         int
	HasEpisode      bool
	Genres          []string
	Actors          []NFOActor
	Directors       []string
	Writers         []string // credits
	TMDBID          string
	IMDBID          string
}

// PersonMeta is the normalized cast/crew representation shared across NFO and TMDB.
type PersonMeta struct {
	Name      string
	Role      string
	Type      string // "Actor" | "Director" | "Writer"
	TMDBID    string
	ImagePath string // TMDB relative path (e.g. "/abc.jpg") or external URL from NFO thumb
	SortOrder int
}

// ArtworkMeta holds remote artwork paths (typically from TMDB) to fill missing local images.
type ArtworkMeta struct {
	PosterPath   string
	BackdropPath string
	StillPath    string
	LogoPath     string
}

// TMDBMeta is the normalized metadata view returned from TMDB responses for merging with NFO.
type TMDBMeta struct {
	Title           string
	OriginalTitle   string
	SortTitle       string
	Overview        string
	Year            int
	PremiereDate    string
	CommunityRating float64
	OfficialRating  string
	SeasonNumber    int
	HasSeason       bool
	EpisodeNumber   int
	HasEpisode      bool
	Genres          []string
	People          []PersonMeta
	TMDBID          string
	IMDBID          string
	Artwork         ArtworkMeta
}

// MergedMetadata is the result of merging NFOData and TMDBMeta under strict NFO-priority rules.
type MergedMetadata struct {
	Title           string
	OriginalTitle   string
	SortTitle       string
	Overview        string
	Year            int
	PremiereDate    string
	CommunityRating float64
	OfficialRating  string
	SeasonNumber    int
	HasSeason       bool
	EpisodeNumber   int
	HasEpisode      bool
	Genres          []string
	People          []PersonMeta
	TMDBID          string
	IMDBID          string
	Artwork         ArtworkMeta
}

type xmlUniqueID struct {
	Type    string `xml:"type,attr"`
	Default string `xml:"default,attr"`
	Value   string `xml:",chardata"`
}

type xmlRatingEntry struct {
	Name    string `xml:"name,attr"`
	Default string `xml:"default,attr"`
	Value   string `xml:"value"`
}

type xmlRatings struct {
	Entries []xmlRatingEntry `xml:"rating"`
}

type xmlActor struct {
	Name   string `xml:"name"`
	Role   string `xml:"role"`
	Thumb  string `xml:"thumb"`
	TMDBID string `xml:"tmdbid"`
	Order  string `xml:"order"`
}

type xmlPersonText struct {
	Name string `xml:",chardata"`
}

type xmlNFO struct {
	XMLName       xml.Name        `xml:""`
	Title         string          `xml:"title"`
	OriginalTitle string          `xml:"originaltitle"`
	SortTitle     string          `xml:"sorttitle"`
	Plot          string          `xml:"plot"`
	Outline       string          `xml:"outline"`
	Year          string          `xml:"year"`
	Premiered     string          `xml:"premiered"`
	Aired         string          `xml:"aired"`
	Rating        string          `xml:"rating"`
	Ratings       *xmlRatings     `xml:"ratings"`
	MPAA          string          `xml:"mpaa"`
	Season        *string         `xml:"season"`
	Episode       *string         `xml:"episode"`
	Genres        []string        `xml:"genre"`
	Actors        []xmlActor      `xml:"actor"`
	Directors     []xmlPersonText `xml:"director"`
	Credits       []xmlPersonText `xml:"credits"`
	Writers       []xmlPersonText `xml:"writer"`
	TMDBID        string          `xml:"tmdbid"`
	IMDBID        string          `xml:"imdbid"`
	LegacyID      string          `xml:"id"`
	UniqueIDs     []xmlUniqueID   `xml:"uniqueid"`
}

var validNFORoots = map[string]bool{
	"movie":          true,
	"tvshow":         true,
	"season":         true,
	"episodedetails": true,
}

// ParseNFO parses a Kodi/Jellyfin XML NFO document from bytes.
func ParseNFO(data []byte) (*NFOData, error) {
	// Strip UTF-8 BOM if present.
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, errors.New("empty NFO content")
	}
	return ParseNFOReader(bytes.NewReader(data))
}

// ParseNFOReader parses a Kodi/Jellyfin XML NFO document from an io.Reader.
func ParseNFOReader(r io.Reader) (*NFOData, error) {
	dec := xml.NewDecoder(r)
	dec.Strict = false

	var raw xmlNFO
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode NFO xml: %w", err)
	}

	kind := strings.ToLower(strings.TrimSpace(raw.XMLName.Local))
	if !validNFORoots[kind] {
		return nil, fmt.Errorf("unsupported NFO root element %q", raw.XMLName.Local)
	}

	out := &NFOData{
		Kind:            kind,
		Title:           strings.TrimSpace(raw.Title),
		OriginalTitle:   strings.TrimSpace(raw.OriginalTitle),
		SortTitle:       strings.TrimSpace(raw.SortTitle),
		Overview:        firstNonEmpty(raw.Plot, raw.Outline),
		PremiereDate:    normalizeDate(firstNonEmpty(raw.Premiered, raw.Aired)),
		OfficialRating:  strings.TrimSpace(raw.MPAA),
		CommunityRating: parseNFORating(raw.Rating, raw.Ratings),
	}

	if y, err := strconv.Atoi(strings.TrimSpace(raw.Year)); err == nil && y > 0 {
		out.Year = y
	} else if len(out.PremiereDate) >= 4 {
		if y, err := strconv.Atoi(out.PremiereDate[:4]); err == nil && y > 0 {
			out.Year = y
		}
	}

	if raw.Season != nil {
		if s := strings.TrimSpace(*raw.Season); s != "" {
			if v, err := strconv.Atoi(s); err == nil {
				out.Season = v
				out.HasSeason = true
			}
		}
	}
	if raw.Episode != nil {
		if s := strings.TrimSpace(*raw.Episode); s != "" {
			if v, err := strconv.Atoi(s); err == nil {
				out.Episode = v
				out.HasEpisode = true
			}
		}
	}

	// Genres (trimmed & deduplicated case-insensitively).
	seenGenres := make(map[string]bool, len(raw.Genres))
	for _, g := range raw.Genres {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		key := strings.ToLower(g)
		if !seenGenres[key] {
			seenGenres[key] = true
			out.Genres = append(out.Genres, g)
		}
	}

	// Actors.
	for i, a := range raw.Actors {
		name := strings.TrimSpace(a.Name)
		if name == "" {
			continue
		}
		order := i
		if oStr := strings.TrimSpace(a.Order); oStr != "" {
			if o, err := strconv.Atoi(oStr); err == nil {
				order = o
			}
		}
		out.Actors = append(out.Actors, NFOActor{
			Name:   name,
			Role:   strings.TrimSpace(a.Role),
			Thumb:  strings.TrimSpace(a.Thumb),
			TMDBID: strings.TrimSpace(a.TMDBID),
			Order:  order,
		})
	}

	// Directors.
	out.Directors = dedupPeopleNames(raw.Directors)

	// Writers (from <credits>, plus fallback <writer> if present).
	writers := make([]xmlPersonText, 0, len(raw.Credits)+len(raw.Writers))
	writers = append(writers, raw.Credits...)
	writers = append(writers, raw.Writers...)
	out.Writers = dedupPeopleNames(writers)

	// External IDs: check <tmdbid>/<imdbid> and <uniqueid type="tmdb|imdb">.
	var uidTMDB, uidTMDBDefault string
	var uidIMDB, uidIMDBDefault string
	for _, uid := range raw.UniqueIDs {
		val := strings.TrimSpace(uid.Value)
		if val == "" {
			continue
		}
		t := strings.ToLower(strings.TrimSpace(uid.Type))
		isDef := strings.EqualFold(strings.TrimSpace(uid.Default), "true")
		switch t {
		case "tmdb", "themoviedb":
			if isDef {
				uidTMDBDefault = val
			} else if uidTMDB == "" {
				uidTMDB = val
			}
		case "imdb":
			if isDef {
				uidIMDBDefault = val
			} else if uidIMDB == "" {
				uidIMDB = val
			}
		}
	}

	out.TMDBID = firstNonEmpty(strings.TrimSpace(raw.TMDBID), uidTMDBDefault, uidTMDB)
	legacyIMDB := ""
	if lid := strings.TrimSpace(raw.LegacyID); strings.HasPrefix(strings.ToLower(lid), "tt") {
		legacyIMDB = lid
	}
	out.IMDBID = firstNonEmpty(strings.TrimSpace(raw.IMDBID), uidIMDBDefault, uidIMDB, legacyIMDB)

	return out, nil
}

// MergeMetadata combines NFO metadata with TMDB metadata under the strict NFO-respect rule:
// any non-empty field provided by NFO is NEVER overwritten by TMDB. TMDB only fills missing
// fields, missing artwork, and missing actor/crew details (such as portraits or TMDB IDs).
func MergeMetadata(nfo *NFOData, tmdb *TMDBMeta) MergedMetadata {
	var out MergedMetadata
	if nfo == nil && tmdb == nil {
		return out
	}

	if nfo != nil {
		out.Title = nfo.Title
		out.OriginalTitle = nfo.OriginalTitle
		out.SortTitle = nfo.SortTitle
		out.Overview = nfo.Overview
		out.Year = nfo.Year
		out.PremiereDate = nfo.PremiereDate
		out.CommunityRating = nfo.CommunityRating
		out.OfficialRating = nfo.OfficialRating
		if nfo.HasSeason {
			out.SeasonNumber = nfo.Season
			out.HasSeason = true
		}
		if nfo.HasEpisode {
			out.EpisodeNumber = nfo.Episode
			out.HasEpisode = true
		}
		if len(nfo.Genres) > 0 {
			out.Genres = append([]string(nil), nfo.Genres...)
		}
		out.TMDBID = nfo.TMDBID
		out.IMDBID = nfo.IMDBID
	}

	if tmdb != nil {
		if out.Title == "" {
			out.Title = tmdb.Title
		}
		if out.OriginalTitle == "" {
			out.OriginalTitle = tmdb.OriginalTitle
		}
		if out.SortTitle == "" {
			out.SortTitle = tmdb.SortTitle
		}
		if out.Overview == "" {
			out.Overview = tmdb.Overview
		}
		if out.Year == 0 {
			out.Year = tmdb.Year
		}
		if out.PremiereDate == "" {
			out.PremiereDate = tmdb.PremiereDate
		}
		if out.CommunityRating == 0 {
			out.CommunityRating = tmdb.CommunityRating
		}
		if out.OfficialRating == "" {
			out.OfficialRating = tmdb.OfficialRating
		}
		if !out.HasSeason && tmdb.HasSeason {
			out.SeasonNumber = tmdb.SeasonNumber
			out.HasSeason = true
		}
		if !out.HasEpisode && tmdb.HasEpisode {
			out.EpisodeNumber = tmdb.EpisodeNumber
			out.HasEpisode = true
		}
		if len(out.Genres) == 0 && len(tmdb.Genres) > 0 {
			out.Genres = append([]string(nil), tmdb.Genres...)
		}
		if out.TMDBID == "" {
			out.TMDBID = tmdb.TMDBID
		}
		if out.IMDBID == "" {
			out.IMDBID = tmdb.IMDBID
		}
		out.Artwork = tmdb.Artwork
	}

	out.People = mergePeople(nfo, tmdb)
	return out
}

func mergePeople(nfo *NFOData, tmdb *TMDBMeta) []PersonMeta {
	// Index TMDB people by type+tmdbid and type+lowercase name for enrichment.
	type lookupKey struct {
		kind string
		key  string
	}
	tmdbByID := make(map[lookupKey]PersonMeta)
	tmdbByName := make(map[lookupKey]PersonMeta)
	var tmdbActors, tmdbDirectors, tmdbWriters []PersonMeta

	if tmdb != nil {
		for _, p := range tmdb.People {
			if p.TMDBID != "" {
				k := lookupKey{kind: p.Type, key: p.TMDBID}
				if _, exists := tmdbByID[k]; !exists {
					tmdbByID[k] = p
				}
			}
			if p.Name != "" {
				k := lookupKey{kind: p.Type, key: strings.ToLower(p.Name)}
				if _, exists := tmdbByName[k]; !exists {
					tmdbByName[k] = p
				}
			}
			switch p.Type {
			case "Actor":
				tmdbActors = append(tmdbActors, p)
			case "Director":
				tmdbDirectors = append(tmdbDirectors, p)
			case "Writer":
				tmdbWriters = append(tmdbWriters, p)
			}
		}
	}

	findTMDB := func(kind, tmdbID, name string) (PersonMeta, bool) {
		if tmdbID != "" {
			if p, ok := tmdbByID[lookupKey{kind: kind, key: tmdbID}]; ok {
				return p, true
			}
		}
		if name != "" {
			if p, ok := tmdbByName[lookupKey{kind: kind, key: strings.ToLower(name)}]; ok {
				return p, true
			}
		}
		return PersonMeta{}, false
	}

	var result []PersonMeta
	sortOrder := 0

	// Actors: preserve NFO list if present (enriching missing TMDBID/ImagePath/Role); else use TMDB.
	if nfo != nil && len(nfo.Actors) > 0 {
		for _, a := range nfo.Actors {
			pm := PersonMeta{
				Name:      a.Name,
				Role:      a.Role,
				Type:      "Actor",
				TMDBID:    a.TMDBID,
				ImagePath: a.Thumb,
				SortOrder: sortOrder,
			}
			sortOrder++
			if tp, ok := findTMDB("Actor", pm.TMDBID, pm.Name); ok {
				if pm.TMDBID == "" {
					pm.TMDBID = tp.TMDBID
				}
				if pm.ImagePath == "" {
					pm.ImagePath = tp.ImagePath
				}
				if pm.Role == "" {
					pm.Role = tp.Role
				}
			}
			result = append(result, pm)
		}
	} else {
		for _, a := range tmdbActors {
			a.SortOrder = sortOrder
			sortOrder++
			result = append(result, a)
		}
	}

	// Directors: preserve NFO list if present; else use TMDB.
	if nfo != nil && len(nfo.Directors) > 0 {
		for _, name := range nfo.Directors {
			pm := PersonMeta{
				Name:      name,
				Type:      "Director",
				SortOrder: sortOrder,
			}
			sortOrder++
			if tp, ok := findTMDB("Director", "", name); ok {
				pm.TMDBID = tp.TMDBID
				pm.ImagePath = tp.ImagePath
			}
			result = append(result, pm)
		}
	} else {
		for _, d := range tmdbDirectors {
			d.SortOrder = sortOrder
			sortOrder++
			result = append(result, d)
		}
	}

	// Writers: preserve NFO list if present; else use TMDB.
	if nfo != nil && len(nfo.Writers) > 0 {
		for _, name := range nfo.Writers {
			pm := PersonMeta{
				Name:      name,
				Type:      "Writer",
				SortOrder: sortOrder,
			}
			sortOrder++
			if tp, ok := findTMDB("Writer", "", name); ok {
				pm.TMDBID = tp.TMDBID
				pm.ImagePath = tp.ImagePath
			}
			result = append(result, pm)
		}
	} else {
		for _, w := range tmdbWriters {
			w.SortOrder = sortOrder
			sortOrder++
			result = append(result, w)
		}
	}

	return result
}

func parseNFORating(legacy string, ratings *xmlRatings) float64 {
	var firstValid float64
	if ratings != nil {
		for _, r := range ratings.Entries {
			val, err := strconv.ParseFloat(strings.TrimSpace(r.Value), 64)
			if err != nil || val <= 0 {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(r.Default), "true") {
				return val
			}
			if firstValid == 0 {
				firstValid = val
			}
		}
	}
	if val, err := strconv.ParseFloat(strings.TrimSpace(legacy), 64); err == nil && val > 0 {
		return val
	}
	return firstValid
}

func dedupPeopleNames(entries []xmlPersonText) []string {
	seen := make(map[string]bool, len(entries))
	var out []string
	for _, e := range entries {
		name := strings.TrimSpace(e.Name)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if !seen[key] {
			seen[key] = true
			out = append(out, name)
		}
	}
	return out
}

func normalizeDate(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		return s[:10]
	}
	return s
}
