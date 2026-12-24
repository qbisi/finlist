package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qbisi/finlist/internal/config"
	"github.com/qbisi/finlist/internal/db"
)

func TestIsSupportedVideo(t *testing.T) {
	supported := []string{
		"movie.mp4", "MOVIE.MP4", "clip.m4v", "Show.S01E01.MKV", "sample.webm", "/dir/sub/video.WebM",
	}
	for _, name := range supported {
		if !IsSupportedVideo(name) {
			t.Errorf("IsSupportedVideo(%q) = false, want true", name)
		}
		if VideoContainer(name) == "" {
			t.Errorf("VideoContainer(%q) = empty, want non-empty", name)
		}
	}

	unsupported := []string{
		"movie.avi", "clip.ts", "disc.iso", "old.rmvb", "cam.mov", "win.wmv",
		"sub.srt", "meta.nfo", "poster.jpg", "video.mp4.part", "", "noext",
	}
	for _, name := range unsupported {
		if IsSupportedVideo(name) {
			t.Errorf("IsSupportedVideo(%q) = true, want false", name)
		}
		if VideoContainer(name) != "" {
			t.Errorf("VideoContainer(%q) = %q, want empty", name, VideoContainer(name))
		}
	}
}

func TestParseMovieFilename(t *testing.T) {
	tests := []struct {
		name     string
		relPath  string
		want     ParsedMovie
	}{
		{
			name:    "folder per movie with release tags",
			relPath: "Inception (2010)/Inception.2010.2160p.UHD.BluRay.x265.HDR.mkv",
			want:    ParsedMovie{Title: "Inception", Year: 2010},
		},
		{
			name:    "folder per movie with generic filename and bracket tmdbid",
			relPath: "The Matrix (1999) [tmdbid-603]/movie.mkv",
			want:    ParsedMovie{Title: "The Matrix", Year: 1999, TMDBID: "603"},
		},
		{
			name:    "folder per movie with brace tmdb override and yearless file",
			relPath: "Spirited Away (2001) {tmdb-129}/Spirited.Away.1080p.mp4",
			want:    ParsedMovie{Title: "Spirited Away", Year: 2001, TMDBID: "129"},
		},
		{
			name:    "flat scene dot-separated filename",
			relPath: "Dune.Part.Two.2024.2160p.WEB-DL.DDP5.1.Atmos.DV.H.265.mkv",
			want:    ParsedMovie{Title: "Dune Part Two", Year: 2024},
		},
		{
			name:    "flat file inside generic Movies directory",
			relPath: "Movies/Interstellar (2014) [tmdbid-157336].m4v",
			want:    ParsedMovie{Title: "Interstellar", Year: 2014, TMDBID: "157336"},
		},
		{
			name:    "title starting with year and parenthesized year",
			relPath: "2001 A Space Odyssey (1968).mkv",
			want:    ParsedMovie{Title: "2001 A Space Odyssey", Year: 1968},
		},
		{
			name:    "numeric title 1917 with dot-separated release year",
			relPath: "1917.2019.1080p.BluRay.mkv",
			want:    ParsedMovie{Title: "1917", Year: 2019},
		},
		{
			name:    "numeric title 1917 without release year",
			relPath: "1917.1080p.BluRay.mkv",
			want:    ParsedMovie{Title: "1917", Year: 0},
		},
		{
			name:    "title containing future year and actual release year",
			relPath: "Blade.Runner.2049.2017.2160p.BluRay.mkv",
			want:    ParsedMovie{Title: "Blade Runner 2049", Year: 2017},
		},
		{
			name:    "title with abbreviation dot preserved",
			relPath: "Dr. Strangelove (1964)/Dr. Strangelove (1964).mkv",
			want:    ParsedMovie{Title: "Dr. Strangelove", Year: 1964},
		},
		{
			name:    "chinese movie with imdb and tmdb overrides",
			relPath: "流浪地球2 (2023) [tmdbid-842675] {imdb-tt13539646}/流浪地球2.2023.2160p.mkv",
			want:    ParsedMovie{Title: "流浪地球2", Year: 2023, TMDBID: "842675", IMDBID: "tt13539646"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseMovieFilename(tc.relPath)
			if got != tc.want {
				t.Errorf("ParseMovieFilename(%q)\n got: %+v\nwant: %+v", tc.relPath, got, tc.want)
			}
		})
	}
}

func TestParseEpisodePath(t *testing.T) {
	tests := []struct {
		name    string
		relPath string
		want    ParsedEpisode
	}{
		{
			name:    "standard SxxExx with Season folder",
			relPath: "Breaking Bad (2008)/Season 01/Breaking.Bad.S01E02.1080p.BluRay.mkv",
			want: ParsedEpisode{
				SeriesName: "Breaking Bad", SeriesYear: 2008,
				SeasonNumber: 1, EpisodeNumber: 2, Matched: true,
			},
		},
		{
			name:    "specials folder with S00E01 and tmdbid",
			relPath: "Breaking Bad (2008) [tmdbid-1396]/Specials/Breaking.Bad.S00E01.mkv",
			want: ParsedEpisode{
				SeriesName: "Breaking Bad", SeriesYear: 2008, SeriesTMDBID: "1396",
				SeasonNumber: 0, EpisodeNumber: 1, Matched: true,
			},
		},
		{
			name:    "specials folder with EP03",
			relPath: "Show Name (2023)/Specials/Show.Name.EP03.mkv",
			want: ParsedEpisode{
				SeriesName: "Show Name", SeriesYear: 2023,
				SeasonNumber: 0, EpisodeNumber: 3, Matched: true,
			},
		},
		{
			name:    "Season 00 folder with EP01",
			relPath: "Show Name (2023)/Season 00/Show.Name.EP01.mkv",
			want: ParsedEpisode{
				SeriesName: "Show Name", SeriesYear: 2023,
				SeasonNumber: 0, EpisodeNumber: 1, Matched: true,
			},
		},
		{
			name:    "1x02 notation",
			relPath: "The Office (2005)/Season 2/The.Office.2x05.720p.mp4",
			want: ParsedEpisode{
				SeriesName: "The Office", SeriesYear: 2005,
				SeasonNumber: 2, EpisodeNumber: 5, Matched: true,
			},
		},
		{
			name:    "1x02 without season folder",
			relPath: "Lost (2004)/Lost.1x02.Pilot.Part2.mkv",
			want: ParsedEpisode{
				SeriesName: "Lost", SeriesYear: 2004,
				SeasonNumber: 1, EpisodeNumber: 2, Matched: true,
			},
		},
		{
			name:    "EP02 with brace tmdb override",
			relPath: "Frieren (2023) {tmdb-209867}/Season 01/Frieren - EP02 [1080p].mkv",
			want: ParsedEpisode{
				SeriesName: "Frieren", SeriesYear: 2023, SeriesTMDBID: "209867",
				SeasonNumber: 1, EpisodeNumber: 2, Matched: true,
			},
		},
		{
			name:    "Season 01/S01E02 bare episode filename",
			relPath: "Game of Thrones/Season 01/S01E02.mkv",
			want: ParsedEpisode{
				SeriesName: "Game of Thrones",
				SeasonNumber: 1, EpisodeNumber: 2, Matched: true,
			},
		},
		{
			name:    "flat episode filename",
			relPath: "Severance.2022.S01E04.The.You.You.Are.2160p.WEB-DL.mkv",
			want: ParsedEpisode{
				SeriesName: "Severance", SeriesYear: 2022,
				SeasonNumber: 1, EpisodeNumber: 4, Matched: true,
			},
		},
		{
			name:    "multi-episode S01E01E02",
			relPath: "Arcane (2021)/Season 01/Arcane.S01E01E02.2160p.mkv",
			want: ParsedEpisode{
				SeriesName: "Arcane", SeriesYear: 2021,
				SeasonNumber: 1, EpisodeNumber: 1, EpisodeEnd: 2, Matched: true,
			},
		},
		{
			name:    "chinese season and episode naming",
			relPath: "三体 (2023)/第1季/第05集.mkv",
			want: ParsedEpisode{
				SeriesName: "三体", SeriesYear: 2023,
				SeasonNumber: 1, EpisodeNumber: 5, Matched: true,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseEpisodePath(tc.relPath)
			if got != tc.want {
				t.Errorf("ParseEpisodePath(%q)\n got: %+v\nwant: %+v", tc.relPath, got, tc.want)
			}
		})
	}
}

func TestMatchSidecarsMovieDir(t *testing.T) {
	videos := []string{
		"Inception.2010.mkv",
		"Inception.2010.DirectorCut.mkv",
	}
	allFiles := []string{
		"Inception.2010.mkv",
		"Inception.2010.DirectorCut.mkv",
		"Inception.2010.nfo",
		"Inception.2010.DirectorCut.nfo",
		"movie.nfo",
		"Inception.2010.srt",
		"Inception.2010.zh.forced.srt",
		"Inception.2010.en.default.vtt",
		"Inception.2010.zh-Hans.ass",
		"Inception.2010.DirectorCut.ja.ssa",
		"Inception.2010.unsupported.sub",       // unsupported ext
		"Inception.2010.a.b.c.srt",             // >2 qualifiers -> rejected
		"Inception.2010.jpg",                   // bare <stem>.jpg -> Primary
		"Inception.2010-art.jpg",               // per-video -art -> Backdrop
		"Inception.2010-thumb.jpg",             // per-video thumb
		"Inception.2010-poster.jpg",            // per-video poster (higher priority than bare <stem>.jpg)
		"poster.jpg",
		"folder.jpg",
		"cover.png",
		"fanart.jpg",
		"backdrop.jpg",
		"art.jpg",
		"fanart1.jpg",
		"thumb.jpg",
		"logo.png",
		"clearlogo.png",
		"banner.jpg",
		"random.txt",
	}

	got := MatchSidecars(videos, allFiles)

	if got.MovieNFO != "movie.nfo" {
		t.Errorf("MovieNFO = %q, want movie.nfo", got.MovieNFO)
	}

	main := got.Videos["Inception.2010.mkv"]
	if main == nil {
		t.Fatalf("missing sidecars for Inception.2010.mkv")
	}
	if main.NFO != "Inception.2010.nfo" {
		t.Errorf("main.NFO = %q, want Inception.2010.nfo", main.NFO)
	}
	if len(main.Subtitles) != 4 {
		t.Fatalf("len(main.Subtitles) = %d, want 4: %+v", len(main.Subtitles), main.Subtitles)
	}

	subByFile := make(map[string]MatchedSubtitle)
	for _, s := range main.Subtitles {
		subByFile[s.FileName] = s
	}
	if s := subByFile["Inception.2010.zh.forced.srt"]; s.Format != "srt" || s.Language != "zh" || !s.IsForced || s.IsDefault {
		t.Errorf("unexpected zh.forced subtitle: %+v", s)
	}
	if s := subByFile["Inception.2010.en.default.vtt"]; s.Format != "vtt" || s.Language != "en" || !s.IsDefault || s.IsForced {
		t.Errorf("unexpected en.default subtitle: %+v", s)
	}
	if s := subByFile["Inception.2010.zh-Hans.ass"]; s.Format != "ass" || s.Language != "zh-hans" {
		t.Errorf("unexpected zh-Hans subtitle: %+v", s)
	}
	if s := subByFile["Inception.2010.srt"]; s.Format != "srt" || s.Language != "" || s.IsForced || s.IsDefault {
		t.Errorf("unexpected bare subtitle: %+v", s)
	}

	// Longest-stem matching: DirectorCut gets its own NFO and ssa subtitle.
	dc := got.Videos["Inception.2010.DirectorCut.mkv"]
	if dc == nil || dc.NFO != "Inception.2010.DirectorCut.nfo" {
		t.Errorf("unexpected DirectorCut sidecars: %+v", dc)
	}
	if len(dc.Subtitles) != 1 || dc.Subtitles[0].FileName != "Inception.2010.DirectorCut.ja.ssa" || dc.Subtitles[0].Language != "ja" {
		t.Errorf("unexpected DirectorCut subtitles: %+v", dc.Subtitles)
	}

	// Per-video images: Backdrop (-art), Primary (-poster > bare <stem>.jpg), Thumb (-thumb).
	if len(main.Images) != 4 {
		t.Fatalf("len(main.Images) = %d, want 4: %+v", len(main.Images), main.Images)
	}
	mainByType := make(map[string][]MatchedImage)
	for _, img := range main.Images {
		mainByType[img.ImageType] = append(mainByType[img.ImageType], img)
	}
	if len(mainByType["Backdrop"]) != 1 || mainByType["Backdrop"][0].FileName != "Inception.2010-art.jpg" || mainByType["Backdrop"][0].ImageIndex != 0 {
		t.Errorf("unexpected per-video Backdrop images: %+v", mainByType["Backdrop"])
	}
	if len(mainByType["Primary"]) != 2 || mainByType["Primary"][0].FileName != "Inception.2010-poster.jpg" || mainByType["Primary"][1].FileName != "Inception.2010.jpg" {
		t.Errorf("unexpected per-video Primary images (want -poster before bare <stem>.jpg): %+v", mainByType["Primary"])
	}
	if len(mainByType["Thumb"]) != 1 || mainByType["Thumb"][0].FileName != "Inception.2010-thumb.jpg" {
		t.Errorf("unexpected per-video Thumb images: %+v", mainByType["Thumb"])
	}

	// Directory images should cover Primary (poster/folder/cover), Backdrop (fanart/backdrop/art/fanart1),
	// Thumb, Logo (clearlogo/logo), Banner.
	imgTypes := make(map[string][]MatchedImage)
	for _, img := range got.DirImages {
		imgTypes[img.ImageType] = append(imgTypes[img.ImageType], img)
	}
	if len(imgTypes["Primary"]) != 3 || imgTypes["Primary"][0].FileName != "poster.jpg" {
		t.Errorf("unexpected Primary dir images: %+v", imgTypes["Primary"])
	}
	if len(imgTypes["Backdrop"]) != 4 ||
		imgTypes["Backdrop"][0].FileName != "fanart.jpg" ||
		imgTypes["Backdrop"][1].FileName != "backdrop.jpg" ||
		imgTypes["Backdrop"][2].FileName != "art.jpg" ||
		imgTypes["Backdrop"][3].ImageIndex != 1 {
		t.Errorf("unexpected Backdrop dir images: %+v", imgTypes["Backdrop"])
	}
	if len(imgTypes["Logo"]) != 2 || imgTypes["Logo"][0].FileName != "clearlogo.png" {
		t.Errorf("unexpected Logo dir images: %+v", imgTypes["Logo"])
	}
	if len(imgTypes["Thumb"]) != 1 || imgTypes["Thumb"][0].FileName != "thumb.jpg" {
		t.Errorf("unexpected Thumb dir images: %+v", imgTypes["Thumb"])
	}
	if len(imgTypes["Banner"]) != 1 || imgTypes["Banner"][0].FileName != "banner.jpg" {
		t.Errorf("unexpected Banner dir images: %+v", imgTypes["Banner"])
	}
}

func TestMatchSidecarsStemPrimaryAndArtBackdrop(t *testing.T) {
	// Flat cloud movie folder layout: <stem>.mp4 + <stem>.jpg (Primary) + <stem>-art.jpg (Backdrop).
	videos := []string{
		"Dune.2021.mp4",
		"Mozart.1984.mkv",
	}
	allFiles := []string{
		"Dune.2021.mp4",
		"Dune.2021.jpg",
		"Dune.2021-art.jpg",
		"Dune.2021-landscape.png",
		"Mozart.1984.mkv",
		"Mozart.1984.jpg",
		"Mozart.1984-art.jpg",
		"Mozart.1984-fanart.jpg",
		"art.jpg",
	}

	got := MatchSidecars(videos, allFiles)

	dune := got.Videos["Dune.2021.mp4"]
	if dune == nil || len(dune.Images) != 3 {
		t.Fatalf("expected 3 images for Dune.2021.mp4, got %+v", dune)
	}
	if dune.Images[0].ImageType != "Backdrop" || dune.Images[0].ImageIndex != 0 || dune.Images[0].FileName != "Dune.2021-art.jpg" {
		t.Errorf("expected Dune.2021-art.jpg as Backdrop/0, got %+v", dune.Images[0])
	}
	if dune.Images[1].ImageType != "Primary" || dune.Images[1].ImageIndex != 0 || dune.Images[1].FileName != "Dune.2021.jpg" {
		t.Errorf("expected Dune.2021.jpg as Primary/0, got %+v", dune.Images[1])
	}
	if dune.Images[2].ImageType != "Thumb" || dune.Images[2].ImageIndex != 0 || dune.Images[2].FileName != "Dune.2021-landscape.png" {
		t.Errorf("expected Dune.2021-landscape.png as Thumb/0, got %+v", dune.Images[2])
	}

	// When both -fanart and -art exist, -fanart ranks ahead of -art for Backdrop index 0.
	mozart := got.Videos["Mozart.1984.mkv"]
	if mozart == nil || len(mozart.Images) != 3 {
		t.Fatalf("expected 3 images for Mozart.1984.mkv, got %+v", mozart)
	}
	if mozart.Images[0].ImageType != "Backdrop" || mozart.Images[0].FileName != "Mozart.1984-fanart.jpg" ||
		mozart.Images[1].ImageType != "Backdrop" || mozart.Images[1].FileName != "Mozart.1984-art.jpg" {
		t.Errorf("expected -fanart ranked before -art for Backdrop/0, got %+v", mozart.Images)
	}
	if mozart.Images[2].ImageType != "Primary" || mozart.Images[2].FileName != "Mozart.1984.jpg" {
		t.Errorf("expected Mozart.1984.jpg as Primary/0, got %+v", mozart.Images[2])
	}

	// Dir-level art.jpg -> Backdrop/0.
	if len(got.DirImages) != 1 || got.DirImages[0].ImageType != "Backdrop" || got.DirImages[0].ImageIndex != 0 || got.DirImages[0].FileName != "art.jpg" {
		t.Errorf("expected dir-level art.jpg as Backdrop/0, got %+v", got.DirImages)
	}

	// Episode bare <stem>.jpg -> Primary (not Thumb).
	epSet := MatchSidecars([]string{"Show.S01E01.mkv"}, []string{"Show.S01E01.mkv", "Show.S01E01.jpg", "Show.S01E01-art.jpg"})
	ep := epSet.Videos["Show.S01E01.mkv"]
	if ep == nil || len(ep.Images) != 2 {
		t.Fatalf("expected 2 episode images, got %+v", ep)
	}
	if ep.Images[0].ImageType != "Backdrop" || ep.Images[0].FileName != "Show.S01E01-art.jpg" {
		t.Errorf("expected episode -art.jpg as Backdrop, got %+v", ep.Images[0])
	}
	if ep.Images[1].ImageType != "Primary" || ep.Images[1].FileName != "Show.S01E01.jpg" {
		t.Errorf("expected episode bare <stem>.jpg as Primary, got %+v", ep.Images[1])
	}
}

func TestMatchSidecarsUnicodeCaseExpansion(t *testing.T) {
	// 'Ⱥ' (U+023A, 2 UTF-8 bytes) expands to 'ⱥ' (U+2C65, 3 UTF-8 bytes) under strings.ToLower.
	// 'İ' (U+0130, 2 UTF-8 bytes) shrinks to 'i' (1 UTF-8 byte) under strings.ToLower.
	videos := []string{"ȺȺ.mkv", "İİ.mkv"}
	allFiles := []string{
		"ȺȺ.mkv",
		"ȺȺ.zh.srt",
		"ȺȺ.zh-Hans.forced.srt",
		"ⱥⱥ.en.default.vtt",
		"İİ.mkv",
		"İİ.zh.srt",
		"ii.en.default.vtt",
	}

	got := MatchSidecars(videos, allFiles)

	vsExp := got.Videos["ȺȺ.mkv"]
	if vsExp == nil || len(vsExp.Subtitles) != 3 {
		t.Fatalf("unexpected expanding-case sidecars: %+v", vsExp)
	}
	expByFile := make(map[string]MatchedSubtitle, len(vsExp.Subtitles))
	for _, s := range vsExp.Subtitles {
		expByFile[s.FileName] = s
	}
	if s := expByFile["ȺȺ.zh.srt"]; s.Language != "zh" || s.Format != "srt" {
		t.Errorf("unexpected ȺȺ.zh.srt: %+v", s)
	}
	if s := expByFile["ȺȺ.zh-Hans.forced.srt"]; s.Language != "zh-hans" || !s.IsForced || s.Title != "zh-Hans Forced" {
		t.Errorf("unexpected ȺȺ.zh-Hans.forced.srt: %+v", s)
	}
	if s := expByFile["ⱥⱥ.en.default.vtt"]; s.Language != "en" || !s.IsDefault || s.Format != "vtt" {
		t.Errorf("unexpected ⱥⱥ.en.default.vtt: %+v", s)
	}

	vsShrink := got.Videos["İİ.mkv"]
	if vsShrink == nil || len(vsShrink.Subtitles) != 2 {
		t.Fatalf("unexpected shrinking-case sidecars: %+v", vsShrink)
	}
	shrinkByFile := make(map[string]MatchedSubtitle, len(vsShrink.Subtitles))
	for _, s := range vsShrink.Subtitles {
		shrinkByFile[s.FileName] = s
	}
	if s := shrinkByFile["İİ.zh.srt"]; s.Language != "zh" || s.Format != "srt" {
		t.Errorf("unexpected İİ.zh.srt: %+v", s)
	}
	if s := shrinkByFile["ii.en.default.vtt"]; s.Language != "en" || !s.IsDefault || s.Format != "vtt" {
		t.Errorf("unexpected ii.en.default.vtt: %+v", s)
	}
}

func TestMatchSidecarsTVDir(t *testing.T) {
	// Series root directory with tvshow.nfo and seasonXX-poster artwork.
	rootFiles := []string{
		"tvshow.nfo",
		"poster.jpg",
		"fanart.jpg",
		"season01-poster.jpg",
		"season02-poster.png",
		"season-specials-poster.jpg",
		"season00-fanart.jpg",
	}
	root := MatchSidecars(nil, rootFiles)
	if root.TVShowNFO != "tvshow.nfo" {
		t.Errorf("TVShowNFO = %q, want tvshow.nfo", root.TVShowNFO)
	}
	if len(root.SeasonImages[1]) != 1 || root.SeasonImages[1][0].FileName != "season01-poster.jpg" || root.SeasonImages[1][0].ImageType != "Primary" {
		t.Errorf("unexpected season 1 images: %+v", root.SeasonImages[1])
	}
	if len(root.SeasonImages[2]) != 1 || root.SeasonImages[2][0].FileName != "season02-poster.png" {
		t.Errorf("unexpected season 2 images: %+v", root.SeasonImages[2])
	}
	if len(root.SeasonImages[0]) != 2 {
		t.Errorf("unexpected specials (season 0) images: %+v", root.SeasonImages[0])
	}

	// Season directory with season.nfo, episode NFO, and episode thumb.
	seasonVideos := []string{"Show.S01E01.mkv"}
	seasonFiles := []string{
		"season.nfo",
		"Show.S01E01.mkv",
		"Show.S01E01.nfo",
		"Show.S01E01-thumb.jpg",
		"Show.S01E01.zh.srt",
	}
	season := MatchSidecars(seasonVideos, seasonFiles)
	if season.SeasonNFO != "season.nfo" {
		t.Errorf("SeasonNFO = %q, want season.nfo", season.SeasonNFO)
	}
	ep := season.Videos["Show.S01E01.mkv"]
	if ep == nil || ep.NFO != "Show.S01E01.nfo" {
		t.Errorf("unexpected episode sidecars: %+v", ep)
	}
	if len(ep.Images) != 1 || ep.Images[0].ImageType != "Thumb" || ep.Images[0].FileName != "Show.S01E01-thumb.jpg" {
		t.Errorf("unexpected episode thumb: %+v", ep.Images)
	}
}

func TestParseNFO(t *testing.T) {
	movieXML := "\xef\xbb\xbf" + `<?xml version="1.0" encoding="utf-8" standalone="yes"?>
<movie>
  <title>盗梦空间</title>
  <originaltitle>Inception</originaltitle>
  <sorttitle>Inception 2010</sorttitle>
  <plot>一个窃贼通过梦境共享技术窃取机密。</plot>
  <outline>简短大纲</outline>
  <year>2010</year>
  <premiered>2010-07-16</premiered>
  <ratings>
    <rating name="imdb" max="10"><value>8.8</value></rating>
    <rating name="themoviedb" max="10" default="true"><value>8.4</value></rating>
  </ratings>
  <rating>7.0</rating>
  <mpaa>PG-13</mpaa>
  <genre>科幻</genre>
  <genre>动作</genre>
  <genre>科幻</genre>
  <director>Christopher Nolan</director>
  <credits>Christopher Nolan</credits>
  <actor>
    <name>Leonardo DiCaprio</name>
    <role>Cobb</role>
    <thumb>https://img.example/leo.jpg</thumb>
    <tmdbid>6193</tmdbid>
    <order>0</order>
  </actor>
  <actor>
    <name>Joseph Gordon-Levitt</name>
    <role>Arthur</role>
  </actor>
  <tmdbid>27205</tmdbid>
  <uniqueid type="imdb" default="true">tt1375666</uniqueid>
</movie>`

	nfo, err := ParseNFO([]byte(movieXML))
	if err != nil {
		t.Fatalf("ParseNFO(movie) error: %v", err)
	}
	if nfo.Kind != "movie" || nfo.Title != "盗梦空间" || nfo.OriginalTitle != "Inception" || nfo.SortTitle != "Inception 2010" {
		t.Errorf("unexpected titles: %+v", nfo)
	}
	if nfo.Overview != "一个窃贼通过梦境共享技术窃取机密。" {
		t.Errorf("Overview = %q", nfo.Overview)
	}
	if nfo.Year != 2010 || nfo.PremiereDate != "2010-07-16" || nfo.OfficialRating != "PG-13" {
		t.Errorf("unexpected date/mpaa: %+v", nfo)
	}
	if nfo.CommunityRating != 8.4 {
		t.Errorf("CommunityRating = %v, want 8.4 (default rating)", nfo.CommunityRating)
	}
	if nfo.TMDBID != "27205" || nfo.IMDBID != "tt1375666" {
		t.Errorf("unexpected external IDs: tmdb=%q imdb=%q", nfo.TMDBID, nfo.IMDBID)
	}
	if len(nfo.Genres) != 2 || nfo.Genres[0] != "科幻" || nfo.Genres[1] != "动作" {
		t.Errorf("unexpected genres: %+v", nfo.Genres)
	}
	if len(nfo.Actors) != 2 || nfo.Actors[0].Name != "Leonardo DiCaprio" || nfo.Actors[0].Thumb != "https://img.example/leo.jpg" {
		t.Errorf("unexpected actors: %+v", nfo.Actors)
	}
	if len(nfo.Directors) != 1 || nfo.Directors[0] != "Christopher Nolan" {
		t.Errorf("unexpected directors: %+v", nfo.Directors)
	}
	if len(nfo.Writers) != 1 || nfo.Writers[0] != "Christopher Nolan" {
		t.Errorf("unexpected writers: %+v", nfo.Writers)
	}

	// Episode NFO with outline fallback, aired date, season 0, and legacy rating.
	epXML := `<episodedetails>
  <title>Pilot Special</title>
  <outline>Outline fallback text</outline>
  <aired>2008-01-20</aired>
  <rating>8.9</rating>
  <season>0</season>
  <episode>1</episode>
  <uniqueid type="tmdb">62085</uniqueid>
  <credits>Vince Gilligan</credits>
</episodedetails>`

	ep, err := ParseNFO([]byte(epXML))
	if err != nil {
		t.Fatalf("ParseNFO(episode) error: %v", err)
	}
	if ep.Kind != "episodedetails" || !ep.HasSeason || ep.Season != 0 || !ep.HasEpisode || ep.Episode != 1 {
		t.Errorf("unexpected episode numbers: %+v", ep)
	}
	if ep.Overview != "Outline fallback text" || ep.PremiereDate != "2008-01-20" || ep.Year != 2008 || ep.CommunityRating != 8.9 {
		t.Errorf("unexpected episode metadata: %+v", ep)
	}
	if ep.TMDBID != "62085" {
		t.Errorf("TMDBID = %q, want 62085", ep.TMDBID)
	}

	// TVShow and Season roots.
	if tv, err := ParseNFO([]byte(`<tvshow><title>Dark</title></tvshow>`)); err != nil || tv.Kind != "tvshow" {
		t.Errorf("ParseNFO(tvshow) = %+v, %v", tv, err)
	}
	if sn, err := ParseNFO([]byte(`<season><title>Season 1</title><season>1</season></season>`)); err != nil || sn.Kind != "season" || !sn.HasSeason || sn.Season != 1 {
		t.Errorf("ParseNFO(season) = %+v, %v", sn, err)
	}

	// Invalid root must fail.
	if _, err := ParseNFO([]byte(`<unknown><title>Bad</title></unknown>`)); err == nil {
		t.Errorf("expected error for unsupported NFO root")
	}
	if _, err := ParseNFO([]byte("   ")); err == nil {
		t.Errorf("expected error for empty NFO")
	}
}

func TestMergeMetadataStrictNFORespect(t *testing.T) {
	nfo := &NFOData{
		Kind:          "movie",
		Title:         "自定义标题",
		OriginalTitle: "Custom Original",
		SortTitle:     "001 Custom",
		Overview:      "", // missing -> TMDB should fill
		Year:          2010,
		Season:        0,
		HasSeason:     true, // season 0 must NOT be overwritten by TMDB season 1
		Genres:        []string{"自定分类"},
		TMDBID:        "27205",
		Actors: []NFOActor{
			{Name: "Leonardo DiCaprio", Role: "自定义角色"}, // missing Thumb & TMDBID -> TMDB enriches only missing fields
		},
		// Directors & Writers omitted -> TMDB fills
	}

	tmdb := &TMDBMeta{
		Title:           "TMDB Should Not Overwrite",
		OriginalTitle:   "TMDB Original",
		SortTitle:       "TMDB Sort",
		Overview:        "TMDB filled overview",
		Year:            2099,
		PremiereDate:    "2010-07-16",
		CommunityRating: 8.4,
		OfficialRating:  "PG-13",
		SeasonNumber:    1,
		HasSeason:       true,
		Genres:          []string{"Sci-Fi", "Action"},
		TMDBID:          "99999",
		IMDBID:          "tt1375666",
		Artwork: ArtworkMeta{
			PosterPath:   "/poster.jpg",
			BackdropPath: "/backdrop.jpg",
		},
		People: []PersonMeta{
			{Name: "Leonardo DiCaprio", Role: "TMDB Role", Type: "Actor", TMDBID: "6193", ImagePath: "/leo.jpg"},
			{Name: "Elliot Page", Role: "Ariadne", Type: "Actor", TMDBID: "27578", ImagePath: "/page.jpg"},
			{Name: "Christopher Nolan", Type: "Director", TMDBID: "525", ImagePath: "/nolan.jpg"},
			{Name: "Christopher Nolan", Type: "Writer", TMDBID: "525", ImagePath: "/nolan.jpg"},
		},
	}

	merged := MergeMetadata(nfo, tmdb)

	// Non-empty NFO fields MUST remain intact.
	if merged.Title != "自定义标题" {
		t.Errorf("Title overwritten: got %q", merged.Title)
	}
	if merged.OriginalTitle != "Custom Original" {
		t.Errorf("OriginalTitle overwritten: got %q", merged.OriginalTitle)
	}
	if merged.SortTitle != "001 Custom" {
		t.Errorf("SortTitle overwritten: got %q", merged.SortTitle)
	}
	if merged.Year != 2010 {
		t.Errorf("Year overwritten: got %d", merged.Year)
	}
	if !merged.HasSeason || merged.SeasonNumber != 0 {
		t.Errorf("SeasonNumber overwritten: got %d (has=%v)", merged.SeasonNumber, merged.HasSeason)
	}
	if len(merged.Genres) != 1 || merged.Genres[0] != "自定分类" {
		t.Errorf("Genres overwritten: got %+v", merged.Genres)
	}
	if merged.TMDBID != "27205" {
		t.Errorf("TMDBID overwritten: got %q", merged.TMDBID)
	}

	// Missing fields filled from TMDB.
	if merged.Overview != "TMDB filled overview" {
		t.Errorf("Overview not filled: got %q", merged.Overview)
	}
	if merged.PremiereDate != "2010-07-16" || merged.CommunityRating != 8.4 || merged.OfficialRating != "PG-13" || merged.IMDBID != "tt1375666" {
		t.Errorf("missing scalar fields not filled: %+v", merged)
	}
	if merged.Artwork.PosterPath != "/poster.jpg" || merged.Artwork.BackdropPath != "/backdrop.jpg" {
		t.Errorf("Artwork not filled: %+v", merged.Artwork)
	}

	// Actors: NFO list preserved, Leo's Role NOT overwritten, missing ImagePath & TMDBID enriched from TMDB.
	// Directors & Writers: NFO omitted them, so TMDB filled them.
	if len(merged.People) != 3 {
		t.Fatalf("expected 3 people (1 NFO actor + 1 TMDB director + 1 TMDB writer), got %+v", merged.People)
	}
	actor := merged.People[0]
	if actor.Type != "Actor" || actor.Name != "Leonardo DiCaprio" || actor.Role != "自定义角色" || actor.TMDBID != "6193" || actor.ImagePath != "/leo.jpg" {
		t.Errorf("unexpected merged actor: %+v", actor)
	}
	if merged.People[1].Type != "Director" || merged.People[1].Name != "Christopher Nolan" {
		t.Errorf("unexpected merged director: %+v", merged.People[1])
	}
	if merged.People[2].Type != "Writer" || merged.People[2].Name != "Christopher Nolan" {
		t.Errorf("unexpected merged writer: %+v", merged.People[2])
	}
}

func TestTMDBClientFallbackAndRetry(t *testing.T) {
	var movieCalls atomic.Int32
	var rateLimitAttempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") != "test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status_message":"Invalid API key"}`))
			return
		}
		lang := r.URL.Query().Get("language")
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/search/movie":
			if r.URL.Query().Get("query") != "Inception" || r.URL.Query().Get("year") != "2010" {
				t.Errorf("unexpected search/movie query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"page": 1,
				"results": []map[string]any{
					{"id": 27205, "title": "盗梦空间", "release_date": "2010-07-16"},
				},
			})

		case "/movie/27205":
			movieCalls.Add(1)
			if lang == "zh-CN" {
				if r.URL.Query().Get("append_to_response") != "credits,external_ids" {
					t.Errorf("missing append_to_response: %s", r.URL.RawQuery)
				}
				// Localized title present, overview empty -> triggers en-US fallback.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":             27205,
					"title":          "盗梦空间",
					"original_title": "Inception",
					"overview":       "",
					"release_date":   "2010-07-16",
					"vote_average":   8.36,
					"poster_path":    "/zh-poster.jpg",
					"external_ids":   map[string]any{"imdb_id": "tt1375666"},
					"genres":         []map[string]any{{"id": 878, "name": "科幻"}},
					"credits": map[string]any{
						"cast": []map[string]any{
							{"id": 6193, "name": "Leonardo DiCaprio", "character": "Cobb", "profile_path": "/leo.jpg", "order": 0},
						},
						"crew": []map[string]any{
							{"id": 525, "name": "Christopher Nolan", "job": "Director", "department": "Directing", "profile_path": "/nolan.jpg"},
						},
					},
				})
				return
			}
			if lang == "en-US" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":            27205,
					"title":         "Inception",
					"overview":      "Cobb steals secrets through dream-sharing technology.",
					"backdrop_path": "/en-backdrop.jpg",
				})
				return
			}

		case "/search/tv":
			if r.URL.Query().Get("first_air_date_year") != "2008" {
				t.Errorf("unexpected search/tv query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": 1396, "name": "绝命毒师", "first_air_date": "2008-01-20"},
				},
			})

		case "/tv/1396":
			if lang == "zh-CN" {
				// Simulate 429 on first attempt to verify retry logic.
				if rateLimitAttempts.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":             1396,
					"name":           "",
					"original_name":  "Breaking Bad",
					"overview":       "",
					"first_air_date": "2008-01-20",
					"external_ids":   map[string]any{"imdb_id": "tt0903747"},
					"created_by":     []map[string]any{{"id": 66633, "name": "Vince Gilligan"}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          1396,
				"name":        "Breaking Bad",
				"overview":    "A chemistry teacher diagnosed with cancer turns to manufacturing meth.",
				"poster_path": "/bb.jpg",
			})

		case "/tv/1396/season/1":
			if lang == "zh-CN" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":            3572,
					"season_number": 1,
					"name":          "第 1 季",
					"overview":      "第一季简介",
					"poster_path":   "/s1.jpg",
					"episodes": []map[string]any{
						{"id": 62085, "season_number": 1, "episode_number": 1, "name": "试播集", "overview": "中文第一集简介", "still_path": "/ep1.jpg"},
						{"id": 62086, "season_number": 1, "episode_number": 2, "name": "第 2 集", "overview": "", "still_path": ""},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            3572,
				"season_number": 1,
				"name":          "Season 1",
				"overview":      "English Season 1",
				"episodes": []map[string]any{
					{"id": 62085, "season_number": 1, "episode_number": 1, "name": "Pilot", "overview": "English Pilot", "still_path": "/ep1-en.jpg"},
					{"id": 62086, "season_number": 1, "episode_number": 2, "name": "Cat's in the Bag...", "overview": "Walt and Jesse clean up.", "still_path": "/ep2-en.jpg"},
				},
			})

		case "/movie/404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status_message":"The resource you requested could not be found."}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewTMDBClient(config.TMDBConfig{
		APIKey:           "test-key",
		BaseURL:          srv.URL,
		Language:         "zh-CN",
		FallbackLanguage: "en-US",
	}, srv.Client())
	client.RetryBaseDelay = 2 * time.Millisecond

	ctx := context.Background()

	// SearchMovie
	mResults, err := client.SearchMovie(ctx, "Inception", 2010)
	if err != nil || len(mResults) != 1 || mResults[0].ID != 27205 || mResults[0].Year() != 2010 {
		t.Fatalf("SearchMovie failed: results=%+v err=%v", mResults, err)
	}

	// GetMovie with zh-CN -> en-US fallback
	movie, err := client.GetMovie(ctx, 27205)
	if err != nil {
		t.Fatalf("GetMovie error: %v", err)
	}
	if movieCalls.Load() != 2 {
		t.Errorf("expected 2 calls (zh-CN + en-US fallback), got %d", movieCalls.Load())
	}
	if movie.Title != "盗梦空间" {
		t.Errorf("localized title should be kept, got %q", movie.Title)
	}
	if movie.Overview != "Cobb steals secrets through dream-sharing technology." {
		t.Errorf("overview fallback failed: got %q", movie.Overview)
	}
	if movie.PosterPath != "/zh-poster.jpg" || movie.BackdropPath != "/en-backdrop.jpg" {
		t.Errorf("artwork merge failed: poster=%q backdrop=%q", movie.PosterPath, movie.BackdropPath)
	}
	meta := movie.ToMeta()
	if meta.IMDBID != "tt1375666" || len(meta.People) != 2 {
		t.Errorf("unexpected movie ToMeta(): %+v", meta)
	}

	// SearchTV
	tvResults, err := client.SearchTV(ctx, "Breaking Bad", 2008)
	if err != nil || len(tvResults) != 1 || tvResults[0].ID != 1396 {
		t.Fatalf("SearchTV failed: results=%+v err=%v", tvResults, err)
	}

	// GetTV with 429 retry + fallback
	tv, err := client.GetTV(ctx, 1396)
	if err != nil {
		t.Fatalf("GetTV error: %v", err)
	}
	if rateLimitAttempts.Load() < 2 {
		t.Errorf("expected 429 retry, attempts=%d", rateLimitAttempts.Load())
	}
	if tv.Name != "Breaking Bad" || tv.Overview == "" || tv.PosterPath != "/bb.jpg" {
		t.Errorf("GetTV fallback failed: %+v", tv)
	}
	tvMeta := tv.ToMeta()
	if tvMeta.IMDBID != "tt0903747" || len(tvMeta.People) != 1 || tvMeta.People[0].Name != "Vince Gilligan" {
		t.Errorf("unexpected tv ToMeta(): %+v", tvMeta)
	}

	// GetSeason with per-episode fallback
	season, err := client.GetSeason(ctx, 1396, 1)
	if err != nil {
		t.Fatalf("GetSeason error: %v", err)
	}
	if len(season.Episodes) != 2 {
		t.Fatalf("expected 2 episodes, got %d", len(season.Episodes))
	}
	if season.Episodes[0].Name != "试播集" || season.Episodes[0].Overview != "中文第一集简介" || season.Episodes[0].StillPath != "/ep1.jpg" {
		t.Errorf("ep1 localized metadata should not be overwritten: %+v", season.Episodes[0])
	}
	if season.Episodes[1].Name != "第 2 集" || season.Episodes[1].Overview != "Walt and Jesse clean up." || season.Episodes[1].StillPath != "/ep2-en.jpg" {
		t.Errorf("ep2 missing overview/still should be filled from en-US: %+v", season.Episodes[1])
	}

	// 404 returns *TMDBError
	_, err = client.GetMovie(ctx, 404)
	var tmdbErr *TMDBError
	if !errors.As(err, &tmdbErr) || tmdbErr.StatusCode != http.StatusNotFound {
		t.Errorf("expected TMDBError 404, got %v", err)
	}
}

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode test jpeg: %v", err)
	}
	return buf.Bytes()
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{R: 200, G: 50, B: 100, A: 180})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test png: %v", err)
	}
	return buf.Bytes()
}

func TestImageCacheEnsureLocalAndResize(t *testing.T) {
	tmpDir := t.TempDir()
	jpgBytes := makeTestJPEG(t, 800, 600)
	pngBytes := makeTestPNG(t, 400, 200)

	var tmdbHits atomic.Int32
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tmdbHits.Add(1)
		switch r.URL.Path {
		case "/w780/poster.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpgBytes)
		case "/w1280/backdrop.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpgBytes)
		case "/original/logo.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer imgSrv.Close()

	cache, err := NewImageCache(tmpDir, imgSrv.URL, imgSrv.Client())
	if err != nil {
		t.Fatalf("NewImageCache error: %v", err)
	}
	ctx := context.Background()

	// 1. VFS fetch with concurrent singleflight deduplication + disk cache reuse.
	var vfsHits atomic.Int32
	vfsImg := db.Image{
		ItemID:     "0123456789abcdef0123456789abcdef",
		ImageType:  "Primary",
		ImageIndex: 0,
		Tag:        "tag1",
		SourceType: "vfs",
		SourceRef:  "/movies/Inception/poster.jpg",
	}
	fetchVFS := func(ctx context.Context, p string) ([]byte, error) {
		vfsHits.Add(1)
		time.Sleep(15 * time.Millisecond)
		return jpgBytes, nil
	}

	var wg sync.WaitGroup
	paths := make([]string, 5)
	errs := make([]error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			paths[idx], errs[idx] = cache.EnsureLocal(ctx, vfsImg, fetchVFS)
		}(i)
	}
	wg.Wait()

	for i := 0; i < 5; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent EnsureLocal[%d] error: %v", i, errs[i])
		}
		if paths[i] != paths[0] {
			t.Errorf("paths[%d] = %q != paths[0] = %q", i, paths[i], paths[0])
		}
	}
	if vfsHits.Load() != 1 {
		t.Errorf("expected 1 VFS fetch due to singleflight, got %d", vfsHits.Load())
	}

	// Second call hits disk directly without calling fetchVFS.
	localPath, err := cache.EnsureLocal(ctx, vfsImg, fetchVFS)
	if err != nil || localPath != paths[0] {
		t.Fatalf("second EnsureLocal failed: path=%q err=%v", localPath, err)
	}
	if vfsHits.Load() != 1 {
		t.Errorf("expected cached hit without VFS fetch, hits=%d", vfsHits.Load())
	}

	w, h, err := ImageDimensions(localPath)
	if err != nil || w != 800 || h != 600 {
		t.Errorf("ImageDimensions = (%d, %d, %v), want (800, 600, nil)", w, h, err)
	}

	// 2. TMDB fetch for Primary (w780), Backdrop (w1280), Logo (original).
	tmdbPoster := db.Image{
		ItemID:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ImageType:  "Primary",
		Tag:        "tposter",
		SourceType: "tmdb",
		SourceRef:  "/poster.jpg",
	}
	posterPath, err := cache.EnsureLocal(ctx, tmdbPoster, nil)
	if err != nil {
		t.Fatalf("EnsureLocal(tmdb poster) error: %v", err)
	}
	// Repeat should hit disk cache.
	if _, err := cache.EnsureLocal(ctx, tmdbPoster, nil); err != nil {
		t.Fatalf("second EnsureLocal(tmdb poster) error: %v", err)
	}

	tmdbBackdrop := db.Image{
		ItemID:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ImageType:  "Backdrop",
		Tag:        "tback",
		SourceType: "tmdb",
		SourceRef:  "/backdrop.jpg",
	}
	if _, err := cache.EnsureLocal(ctx, tmdbBackdrop, nil); err != nil {
		t.Fatalf("EnsureLocal(tmdb backdrop) error: %v", err)
	}

	tmdbLogo := db.Image{
		ItemID:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ImageType:  "Logo",
		Tag:        "tlogo",
		SourceType: "tmdb",
		SourceRef:  "/logo.png",
	}
	logoPath, err := cache.EnsureLocal(ctx, tmdbLogo, nil)
	if err != nil {
		t.Fatalf("EnsureLocal(tmdb logo) error: %v", err)
	}
	if tmdbHits.Load() != 3 {
		t.Errorf("expected 3 TMDB HTTP fetches (poster, backdrop, logo), got %d", tmdbHits.Load())
	}

	// 3. ServeResized: no resize returns original bytes verbatim.
	origOut, origCT, err := cache.ServeResized(ctx, posterPath, 0, 0, 0, "")
	if err != nil || origCT != "image/jpeg" || !bytes.Equal(origOut, jpgBytes) {
		t.Errorf("ServeResized(no resize) mismatch: ct=%q len=%d err=%v", origCT, len(origOut), err)
	}

	// 4. ServeResized: proportional JPEG downscale (800x600 -> max 200x200 => 200x150) + WebP fallback to JPEG.
	resizedBytes, resizedCT, err := cache.ServeResized(ctx, posterPath, 200, 200, 80, "Webp")
	if err != nil {
		t.Fatalf("ServeResized(200x200, Webp) error: %v", err)
	}
	if resizedCT != "image/jpeg" {
		t.Errorf("Content-Type = %q, want image/jpeg (clean WebP fallback)", resizedCT)
	}
	decImg, decFmt, err := image.Decode(bytes.NewReader(resizedBytes))
	if err != nil {
		t.Fatalf("decode resized image: %v", err)
	}
	if decFmt != "jpeg" || decImg.Bounds().Dx() != 200 || decImg.Bounds().Dy() != 150 {
		t.Errorf("resized dims = %dx%d (%s), want 200x150 (jpeg)", decImg.Bounds().Dx(), decImg.Bounds().Dy(), decFmt)
	}

	// Verify resized variant was persisted to disk cache and second call returns identical bytes.
	entries, err := os.ReadDir(filepath.Join(tmpDir, "images", "resized"))
	if err != nil || len(entries) != 1 {
		t.Errorf("expected 1 cached resized file, got %d (err=%v)", len(entries), err)
	}
	resizedAgain, ctAgain, err := cache.ServeResized(ctx, posterPath, 200, 200, 80, "Webp")
	if err != nil || ctAgain != "image/jpeg" || !bytes.Equal(resizedAgain, resizedBytes) {
		t.Errorf("cached ServeResized mismatch: ct=%q err=%v", ctAgain, err)
	}

	// 5. ServeResized: PNG proportional downscale preserving PNG format (400x200 -> max 100x100 => 100x50).
	pngResized, pngCT, err := cache.ServeResized(ctx, logoPath, 100, 100, 90, "png")
	if err != nil {
		t.Fatalf("ServeResized(png) error: %v", err)
	}
	if pngCT != "image/png" {
		t.Errorf("png Content-Type = %q, want image/png", pngCT)
	}
	decPNG, pngFmt, err := image.Decode(bytes.NewReader(pngResized))
	if err != nil || pngFmt != "png" || decPNG.Bounds().Dx() != 100 || decPNG.Bounds().Dy() != 50 {
		t.Errorf("resized png = %dx%d (%s, err=%v), want 100x50 (png)", decPNG.Bounds().Dx(), decPNG.Bounds().Dy(), pngFmt, err)
	}

	// 6. Never upscale: 400x200 requested with max 1000x1000 returns original bytes unchanged.
	noUpscale, noUpCT, err := cache.ServeResized(ctx, logoPath, 1000, 1000, 90, "")
	if err != nil || noUpCT != "image/png" || !bytes.Equal(noUpscale, pngBytes) {
		t.Errorf("expected original PNG bytes without upscaling: ct=%q len=%d err=%v", noUpCT, len(noUpscale), err)
	}
}
