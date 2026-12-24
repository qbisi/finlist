package scanner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qbisi/finlist/internal/config"
	"github.com/qbisi/finlist/internal/db"
	"github.com/qbisi/finlist/internal/metadata"
	"github.com/qbisi/finlist/internal/vfs"
)

func requireFFmpegAndFFprobe(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found on PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found on PATH")
	}
}

func generateTestVideo(t *testing.T, outPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", outPath, err)
	}
	args := []string{
		"-y",
		"-f", "lavfi", "-i", "testsrc=duration=1.5:size=320x180:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1.5",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "64k",
		"-shortest",
		outPath,
	}
	cmd := exec.Command("ffmpeg", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate %s failed: %v\n%s", outPath, err, string(out))
	}
}

func generateTestJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func writeTestFile(t *testing.T, filePath string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(filePath), err)
	}
	if err := os.WriteFile(filePath, content, 0o644); err != nil {
		t.Fatalf("write %s: %v", filePath, err)
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestScannerEndToEndLocalAndTMDB(t *testing.T) {
	requireFFmpegAndFFprobe(t)

	ctx := context.Background()
	tmpDir := t.TempDir()
	moviesRoot := filepath.Join(tmpDir, "media", "movies")
	tvRoot := filepath.Join(tmpDir, "media", "tv")
	cacheDir := filepath.Join(tmpDir, "cache")

	// 1. Create real ffmpeg-generated MP4 movie + NFO + SRT subtitle + local poster + ignored AVI.
	movieDir := filepath.Join(moviesRoot, "Inception (2010)")
	movieFile := filepath.Join(movieDir, "Inception.2010.mp4")
	generateTestVideo(t, movieFile)

	// movie.nfo explicitly sets title/plot/year/genre/tmdbid, omitting actors/directors and backdrop.
	// Scanner MUST keep NFO fields and enrich missing people & backdrop from TMDB without overwriting NFO!
	movieNFO := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<movie>
  <title>NFO Custom Inception</title>
  <originaltitle>Inception</originaltitle>
  <plot>Custom NFO synopsis that must never be overwritten by TMDB.</plot>
  <year>2010</year>
  <premiered>2010-07-16</premiered>
  <rating>9.1</rating>
  <mpaa>PG-13</mpaa>
  <genre>Mind-Bender</genre>
  <uniqueid type="tmdb" default="true">27205</uniqueid>
  <imdbid>tt1375666</imdbid>
</movie>`
	writeTestFile(t, filepath.Join(movieDir, "movie.nfo"), []byte(movieNFO))
	writeTestFile(t, filepath.Join(movieDir, "Inception.2010.zh.forced.srt"), []byte("1\n00:00:00,000 --> 00:00:01,000\n你好世界\n"))
	writeTestFile(t, filepath.Join(movieDir, "poster.jpg"), generateTestJPEG(t, 200, 300, color.RGBA{R: 30, G: 120, B: 220, A: 255}))
	// Unsupported container MUST be ignored.
	writeTestFile(t, filepath.Join(movieDir, "trailer.avi"), []byte("not-indexed"))

	// 2. Create real ffmpeg-generated MKV TV episode: Show (2024)/Season 01/Show.S01E01.mkv
	epFile := filepath.Join(tvRoot, "Show (2024)", "Season 01", "Show.S01E01.mkv")
	generateTestVideo(t, epFile)

	// 3. Mock TMDB API + Image server.
	tmdbBackdropBytes := generateTestJPEG(t, 320, 180, color.RGBA{R: 180, G: 60, B: 40, A: 255})
	tmdbPosterBytes := generateTestJPEG(t, 200, 300, color.RGBA{R: 50, G: 180, B: 90, A: 255})
	tmdbStillBytes := generateTestJPEG(t, 300, 170, color.RGBA{R: 220, G: 180, B: 40, A: 255})

	var tmdbAPICalls atomic.Int64
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Serve mock TMDB images under /t/p/...
		if strings.HasPrefix(r.URL.Path, "/t/p/") {
			w.Header().Set("Content-Type", "image/jpeg")
			switch {
			case strings.HasSuffix(r.URL.Path, "/tmdb_backdrop.jpg"), strings.HasSuffix(r.URL.Path, "/show_backdrop.jpg"):
				_, _ = w.Write(tmdbBackdropBytes)
			case strings.HasSuffix(r.URL.Path, "/ep1_still.jpg"):
				_, _ = w.Write(tmdbStillBytes)
			default:
				_, _ = w.Write(tmdbPosterBytes)
			}
			return
		}

		tmdbAPICalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/movie/27205":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             27205,
				"title":          "TMDB Overwrite Title Should Not Win",
				"original_title": "Inception",
				"overview":       "TMDB overview should NOT replace NFO overview.",
				"release_date":   "2010-07-15",
				"vote_average":   8.3,
				"poster_path":    "/tmdb_movie_poster.jpg",
				"backdrop_path":  "/tmdb_backdrop.jpg",
				"imdb_id":        "tt1375666",
				"genres":         []map[string]any{{"id": 878, "name": "Science Fiction"}},
				"credits": map[string]any{
					"cast": []map[string]any{
						{"id": 6193, "name": "Leonardo DiCaprio", "character": "Cobb", "profile_path": "/leo.jpg", "order": 0},
					},
					"crew": []map[string]any{
						{"id": 525, "name": "Christopher Nolan", "job": "Director", "profile_path": "/nolan.jpg"},
					},
				},
			})
		case "/3/search/tv":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"page": 1,
				"results": []map[string]any{
					{
						"id":             99001,
						"name":           "Show",
						"original_name":  "Show",
						"first_air_date": "2024-03-01",
					},
				},
				"total_results": 1,
				"total_pages":   1,
			})
		case "/3/tv/99001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             99001,
				"name":           "The Great Show",
				"original_name":  "The Great Show",
				"overview":       "A gripping sci-fi drama from 2024.",
				"first_air_date": "2024-03-01",
				"vote_average":   8.7,
				"poster_path":    "/show_poster.jpg",
				"backdrop_path":  "/show_backdrop.jpg",
				"genres":         []map[string]any{{"id": 18, "name": "Drama"}, {"id": 10765, "name": "Sci-Fi"}},
				"external_ids":   map[string]any{"imdb_id": "tt9900100"},
				"credits": map[string]any{
					"cast": []map[string]any{
						{"id": 1001, "name": "Jane Lead", "character": "Captain", "profile_path": "/jane.jpg", "order": 0},
					},
				},
			})
		case "/3/tv/99001/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            990101,
				"season_number": 1,
				"name":          "Season 1",
				"overview":      "First season overview.",
				"air_date":      "2024-03-01",
				"poster_path":   "/season1_poster.jpg",
				"episodes": []map[string]any{
					{
						"id":             99010101,
						"season_number":  1,
						"episode_number": 1,
						"name":           "Pilot",
						"overview":       "The journey begins.",
						"air_date":       "2024-03-01",
						"still_path":     "/ep1_still.jpg",
						"vote_average":   8.5,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	// 4. Wire Config, SQLite Store, VFS, TMDBClient, ImageCache, Scanner.
	cfg := &config.Config{
		Server: config.ServerConfig{
			CacheDir:    cacheDir,
			FFprobePath: "ffprobe",
		},
		TMDB: config.TMDBConfig{
			APIKey:           "test-api-key",
			Language:         "zh-CN",
			FallbackLanguage: "en-US",
			BaseURL:          tmdbSrv.URL + "/3",
			ImageBaseURL:     tmdbSrv.URL + "/t/p",
		},
		Mounts: []config.MountConfig{
			{Name: "movies", MountPath: "/movies", Type: "local", RootDir: moviesRoot},
			{Name: "tv", MountPath: "/tv", Type: "local", RootDir: tvRoot},
		},
		Libraries: []config.LibraryConfig{
			{Name: "Movies", Type: "movies", Paths: []string{"/movies"}, ScanConcurrency: 2},
			{Name: "TV Shows", Type: "tvshows", Paths: []string{"/tv"}, ScanConcurrency: 2},
		},
	}

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	libs, err := store.SyncLibraries(ctx, []db.Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/movies"}},
		{Name: "TV Shows", CollectionType: "tvshows", VFSPaths: []string{"/tv"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	movieLibID, tvLibID := libs[0].ID, libs[1].ID

	vfsMgr, err := vfs.New(cfg.Mounts, nil)
	if err != nil {
		t.Fatalf("vfs.New: %v", err)
	}

	tmdbClient := metadata.NewTMDBClient(cfg.TMDB, tmdbSrv.Client())
	imgCache, err := metadata.NewImageCache(cacheDir, cfg.TMDB.ImageBaseURL, tmdbSrv.Client())
	if err != nil {
		t.Fatalf("NewImageCache: %v", err)
	}

	sc := New(cfg, store, vfsMgr, tmdbClient, imgCache, discardLogger())

	var changedCallbackMu sync.Mutex
	var changedEvents [][]string
	sc.SetOnLibraryChanged(func(ids []string) {
		changedCallbackMu.Lock()
		changedEvents = append(changedEvents, append([]string(nil), ids...))
		changedCallbackMu.Unlock()
	})

	// ---------------------------------------------------------------------
	// First scan: probes both files, respects NFO over TMDB, populates all tables.
	// ---------------------------------------------------------------------
	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("first ScanAll: %v", err)
	}

	st1 := sc.Status()
	if st1.Running {
		t.Fatalf("expected Running=false after ScanAll, got %+v", st1)
	}
	if st1.ScannedFiles != 2 || st1.Added != 2 || st1.Updated != 0 || st1.Skipped != 0 || st1.Deleted != 0 || len(st1.Errors) != 0 {
		t.Fatalf("unexpected first scan status: %+v", st1)
	}
	if st1.StartedAt.IsZero() || st1.FinishedAt.IsZero() {
		t.Fatalf("expected non-zero timestamps in status: %+v", st1)
	}
	if gotProbes := sc.probeCount.Load(); gotProbes != 2 {
		t.Fatalf("expected 2 probes on first scan, got %d", gotProbes)
	}
	if len(changedEvents) != 1 || len(changedEvents[0]) < 4 {
		t.Fatalf("expected OnLibraryChanged callback with movie+series+season+episode IDs, got %+v", changedEvents)
	}

	// Verify Movie item (NFO fields preserved over TMDB).
	movies, total, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: movieLibID, IncludeTypes: []string{"Movie"}})
	if err != nil || total != 1 || len(movies) != 1 {
		t.Fatalf("QueryItems movies: total=%d len=%d err=%v", total, len(movies), err)
	}
	movie := movies[0]
	if movie.Name != "NFO Custom Inception" {
		t.Fatalf("expected NFO title preserved, got %q", movie.Name)
	}
	if movie.Overview != "Custom NFO synopsis that must never be overwritten by TMDB." {
		t.Fatalf("expected NFO overview preserved, got %q", movie.Overview)
	}
	if movie.Year != 2010 || movie.TMDBID != "27205" || movie.IMDBID != "tt1375666" || movie.OfficialRating != "PG-13" {
		t.Fatalf("unexpected movie metadata: %+v", movie)
	}
	if movie.RuntimeTicks <= 0 {
		t.Fatalf("expected positive RuntimeTicks from ffprobe, got %d", movie.RuntimeTicks)
	}

	// Verify Movie MediaFile streams from mediastub/core + ffprobe.
	movieMF, err := store.GetMediaFile(ctx, movie.ID)
	if err != nil {
		t.Fatalf("GetMediaFile movie: %v", err)
	}
	if movieMF.Container != "mp4" || movieMF.Size <= 0 || len(movieMF.Streams) < 2 {
		t.Fatalf("unexpected movie MediaFile: %+v", movieMF)
	}
	hasVideoStream, hasAudioStream := false, false
	for _, st := range movieMF.Streams {
		if st.Type == "Video" && st.Width == 320 && st.Height == 180 {
			hasVideoStream = true
		}
		if st.Type == "Audio" && st.Codec == "aac" {
			hasAudioStream = true
		}
	}
	if !hasVideoStream || !hasAudioStream {
		t.Fatalf("expected 320x180 video + aac audio streams, got %+v", movieMF.Streams)
	}

	// Verify Movie Subtitles (.srt matched with language=zh, forced=true, stream index after embedded streams).
	movieSubs, err := store.ListSubtitles(ctx, movie.ID)
	if err != nil || len(movieSubs) != 1 {
		t.Fatalf("ListSubtitles movie: len=%d err=%v", len(movieSubs), err)
	}
	if movieSubs[0].Format != "srt" || movieSubs[0].Language != "zh" || !movieSubs[0].IsForced || movieSubs[0].StreamIndex < len(movieMF.Streams) {
		t.Fatalf("unexpected movie subtitle: %+v", movieSubs[0])
	}

	// Verify Movie Genres (NFO genre preserved over TMDB genre!).
	movieGenres, err := store.ListItemGenres(ctx, movie.ID)
	if err != nil || len(movieGenres) != 1 || movieGenres[0].Name != "Mind-Bender" {
		t.Fatalf("expected NFO genre [Mind-Bender], got %+v err=%v", movieGenres, err)
	}

	// Verify Movie People (missing in NFO -> enriched from TMDB!).
	moviePeople, err := store.ListItemPeople(ctx, movie.ID)
	if err != nil || len(moviePeople) != 2 {
		t.Fatalf("expected 2 people enriched from TMDB, got %+v err=%v", moviePeople, err)
	}

	// Verify Movie Images: Primary is local VFS poster.jpg, Backdrop is TMDB /tmdb_backdrop.jpg.
	movieImgs, err := store.ListImages(ctx, movie.ID)
	if err != nil || len(movieImgs) != 2 {
		t.Fatalf("expected 2 movie images (vfs Primary + tmdb Backdrop), got %+v err=%v", movieImgs, err)
	}
	primaryImg, err := store.GetImage(ctx, movie.ID, "Primary", 0)
	if err != nil || primaryImg.SourceType != "vfs" || !strings.HasSuffix(primaryImg.SourceRef, "/poster.jpg") || primaryImg.Width != 200 || primaryImg.Height != 300 || primaryImg.LocalPath == "" {
		t.Fatalf("unexpected movie Primary image: %+v err=%v", primaryImg, err)
	}
	backdropImg, err := store.GetImage(ctx, movie.ID, "Backdrop", 0)
	if err != nil || backdropImg.SourceType != "tmdb" || backdropImg.SourceRef != "/tmdb_backdrop.jpg" || backdropImg.Width != 320 || backdropImg.Height != 180 {
		t.Fatalf("unexpected movie Backdrop image: %+v err=%v", backdropImg, err)
	}

	// Verify TV Hierarchy: Series -> Season 1 -> Episode 1.
	seriesList, total, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: tvLibID, IncludeTypes: []string{"Series"}})
	if err != nil || total != 1 || len(seriesList) != 1 {
		t.Fatalf("QueryItems series: total=%d len=%d err=%v", total, len(seriesList), err)
	}
	series := seriesList[0]
	if series.Name != "The Great Show" || series.TMDBID != "99001" || series.IMDBID != "tt9900100" || series.Year != 2024 {
		t.Fatalf("unexpected series: %+v", series)
	}
	seriesGenres, err := store.ListItemGenres(ctx, series.ID)
	if err != nil || len(seriesGenres) != 2 {
		t.Fatalf("expected 2 series genres, got %+v err=%v", seriesGenres, err)
	}
	seriesPeople, err := store.ListItemPeople(ctx, series.ID)
	if err != nil || len(seriesPeople) != 1 || seriesPeople[0].Name != "Jane Lead" {
		t.Fatalf("expected series actor Jane Lead, got %+v err=%v", seriesPeople, err)
	}
	seriesImgs, err := store.ListImages(ctx, series.ID)
	if err != nil || len(seriesImgs) != 2 {
		t.Fatalf("expected 2 TMDB images for series, got %+v err=%v", seriesImgs, err)
	}

	seasons, total, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: tvLibID, SeriesID: series.ID, IncludeTypes: []string{"Season"}})
	if err != nil || total != 1 || len(seasons) != 1 {
		t.Fatalf("QueryItems seasons: total=%d len=%d err=%v", total, len(seasons), err)
	}
	season := seasons[0]
	if season.SeasonNumber != 1 || season.ParentID != series.ID || season.SeriesID != series.ID {
		t.Fatalf("unexpected season: %+v", season)
	}
	seasonPrimary, err := store.GetImage(ctx, season.ID, "Primary", 0)
	if err != nil || seasonPrimary.SourceType != "tmdb" || seasonPrimary.SourceRef != "/season1_poster.jpg" {
		t.Fatalf("unexpected season primary image: %+v err=%v", seasonPrimary, err)
	}

	episodes, total, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: tvLibID, SeasonID: season.ID, IncludeTypes: []string{"Episode"}})
	if err != nil || total != 1 || len(episodes) != 1 {
		t.Fatalf("QueryItems episodes: total=%d len=%d err=%v", total, len(episodes), err)
	}
	ep := episodes[0]
	if ep.Name != "Pilot" || ep.Overview != "The journey begins." || ep.SeasonNumber != 1 || ep.EpisodeNumber != 1 || ep.ParentID != season.ID || ep.SeriesID != series.ID || ep.SeasonID != season.ID {
		t.Fatalf("unexpected episode: %+v", ep)
	}
	if ep.RuntimeTicks <= 0 {
		t.Fatalf("expected positive episode RuntimeTicks, got %d", ep.RuntimeTicks)
	}
	epMF, err := store.GetMediaFile(ctx, ep.ID)
	if err != nil || epMF.Container != "mkv" || len(epMF.Streams) < 2 {
		t.Fatalf("unexpected episode MediaFile: %+v err=%v", epMF, err)
	}
	epStill, err := store.GetImage(ctx, ep.ID, "Primary", 0)
	if err != nil || epStill.SourceType != "tmdb" || epStill.SourceRef != "/ep1_still.jpg" {
		t.Fatalf("unexpected episode Primary still image: %+v err=%v", epStill, err)
	}

	// Persist user watch progress on movie to ensure rescans preserve IDs & user progress.
	user, err := store.EnsureUser(ctx, "admin", "hash", true)
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	if _, err := store.UpdatePlaybackProgress(ctx, user.ID, movie.ID, 5_000_000, movie.RuntimeTicks, false); err != nil {
		t.Fatalf("UpdatePlaybackProgress: %v", err)
	}

	// ---------------------------------------------------------------------
	// Second scan: unchanged fingerprints -> Skipped == 2, ZERO re-probes, ZERO TMDB calls!
	// ---------------------------------------------------------------------
	probesBefore := sc.probeCount.Load()
	tmdbBefore := tmdbAPICalls.Load()

	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("second ScanAll: %v", err)
	}
	st2 := sc.Status()
	if st2.ScannedFiles != 2 || st2.Skipped != 2 || st2.Added != 0 || st2.Updated != 0 || st2.Deleted != 0 || len(st2.Errors) != 0 {
		t.Fatalf("expected all 2 files skipped on second scan, got %+v", st2)
	}
	if sc.probeCount.Load() != probesBefore {
		t.Fatalf("expected zero re-probes on second scan, got %d -> %d", probesBefore, sc.probeCount.Load())
	}
	if tmdbAPICalls.Load() != tmdbBefore {
		t.Fatalf("expected zero TMDB API calls on second scan, got %d -> %d", tmdbBefore, tmdbAPICalls.Load())
	}
	// Watch progress must still exist on the exact same Movie ID.
	ud, err := store.GetUserItemData(ctx, user.ID, movie.ID)
	if err != nil || ud.PlaybackPositionTicks != 5_000_000 {
		t.Fatalf("expected watch progress preserved after rescan, got %+v err=%v", ud, err)
	}

	// ---------------------------------------------------------------------
	// Sidecar subtitle sync on unchanged video: add .vtt -> synced WITHOUT re-probing!
	// ---------------------------------------------------------------------
	writeTestFile(t, filepath.Join(movieDir, "Inception.2010.en.vtt"), []byte("WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nHello\n"))
	if err := sc.ScanLibrary(ctx, movieLibID); err != nil {
		t.Fatalf("ScanLibrary after adding subtitle: %v", err)
	}
	stSub := sc.Status()
	if stSub.Updated != 1 || stSub.Skipped != 0 || stSub.Added != 0 {
		t.Fatalf("expected Updated=1 after subtitle sidecar addition, got %+v", stSub)
	}
	if sc.probeCount.Load() != probesBefore {
		t.Fatalf("expected zero re-probes when only subtitle changed, got %d -> %d", probesBefore, sc.probeCount.Load())
	}
	movieSubs2, err := store.ListSubtitles(ctx, movie.ID)
	if err != nil || len(movieSubs2) != 2 {
		t.Fatalf("expected 2 subtitles after sidecar sync, got %+v err=%v", movieSubs2, err)
	}

	// ---------------------------------------------------------------------
	// Deletion + orphan cleanup: delete TV episode -> removes Episode, Season, Series cleanly!
	// ---------------------------------------------------------------------
	if err := os.Remove(epFile); err != nil {
		t.Fatalf("remove episode file: %v", err)
	}
	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("ScanAll after episode deletion: %v", err)
	}
	st3 := sc.Status()
	if st3.Deleted != 1 || st3.Skipped != 1 || st3.ScannedFiles != 1 || len(st3.Errors) != 0 {
		t.Fatalf("expected Deleted=1 and Skipped=1 (movie), got %+v", st3)
	}
	if _, err := store.GetItem(ctx, ep.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected deleted episode to be gone, got err=%v", err)
	}
	if _, err := store.GetItem(ctx, season.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected orphan season to be removed, got err=%v", err)
	}
	if _, err := store.GetItem(ctx, series.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected orphan series to be removed, got err=%v", err)
	}
	// Movie must remain untouched with watch progress intact.
	if _, err := store.GetItem(ctx, movie.ID); err != nil {
		t.Fatalf("expected movie to remain after TV deletion, got %v", err)
	}
	ud2, err := store.GetUserItemData(ctx, user.ID, movie.ID)
	if err != nil || ud2.PlaybackPositionTicks != 5_000_000 {
		t.Fatalf("expected movie watch progress preserved, got %+v err=%v", ud2, err)
	}
}

// blockingDriver is a read-only VFS driver that blocks on List until released,
// used to test ErrScanInProgress deterministically without flaky sleeps.
type blockingDriver struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (d *blockingDriver) Name() string { return "blocking" }
func (d *blockingDriver) Type() string { return "mock" }

func (d *blockingDriver) List(ctx context.Context, relPath string) ([]vfs.Obj, error) {
	d.once.Do(func() { close(d.started) })
	select {
	case <-d.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (d *blockingDriver) Get(ctx context.Context, relPath string) (vfs.Obj, error) {
	return vfs.Obj{ID: relPath, Name: path.Base(relPath), Path: relPath, IsDir: true}, nil
}

func (d *blockingDriver) Link(ctx context.Context, obj vfs.Obj) (*vfs.Link, error) {
	return nil, vfs.ErrNotFound
}

func TestScannerConcurrentScanReturnsErrScanInProgress(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	libs, err := store.SyncLibraries(ctx, []db.Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/slow"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	libID := libs[0].ID

	drv := &blockingDriver{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	vfsMgr := vfs.NewEmpty()
	if err := vfsMgr.Mount(config.MountConfig{Name: "slow", MountPath: "/slow", Type: "mock"}, drv); err != nil {
		t.Fatalf("vfs.Mount: %v", err)
	}

	sc := New(&config.Config{}, store, vfsMgr, nil, nil, discardLogger())

	done := make(chan error, 1)
	go func() {
		done <- sc.ScanAll(ctx)
	}()

	select {
	case <-drv.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first scan to start")
	}

	// Verify status reports Running=true while in progress.
	if st := sc.Status(); !st.Running || st.CurrentLibrary != "Movies" {
		t.Fatalf("expected Running=true and CurrentLibrary=Movies, got %+v", st)
	}

	// Both ScanAll and ScanLibrary must immediately return ErrScanInProgress.
	if err := sc.ScanAll(ctx); !errors.Is(err, ErrScanInProgress) {
		t.Fatalf("expected ErrScanInProgress from concurrent ScanAll, got %v", err)
	}
	if err := sc.ScanLibrary(ctx, libID); !errors.Is(err, ErrScanInProgress) {
		t.Fatalf("expected ErrScanInProgress from concurrent ScanLibrary, got %v", err)
	}

	close(drv.release)
	if err := <-done; err != nil {
		t.Fatalf("first ScanAll returned error: %v", err)
	}
	if st := sc.Status(); st.Running {
		t.Fatalf("expected Running=false after completion, got %+v", st)
	}
}

// httpRangeMockDriver serves files over an httptest.Server URL (no LocalPath),
// verifying probe.NewHTTPRangeSource integration and ScanConcurrency capping.
type httpRangeMockDriver struct {
	files       []vfs.Obj
	baseURL     string
	linkDelay   time.Duration
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
}

func (d *httpRangeMockDriver) Name() string { return "http-mock" }
func (d *httpRangeMockDriver) Type() string { return "mock" }

func (d *httpRangeMockDriver) List(ctx context.Context, relPath string) ([]vfs.Obj, error) {
	if relPath == "/" {
		return d.files, nil
	}
	return nil, vfs.ErrNotFound
}

func (d *httpRangeMockDriver) Get(ctx context.Context, relPath string) (vfs.Obj, error) {
	if relPath == "/" {
		return vfs.Obj{ID: "/", Name: "/", Path: "/", IsDir: true}, nil
	}
	for _, f := range d.files {
		if f.Path == relPath {
			return f, nil
		}
	}
	return vfs.Obj{}, vfs.ErrNotFound
}

func (d *httpRangeMockDriver) Link(ctx context.Context, obj vfs.Obj) (*vfs.Link, error) {
	cur := d.inFlight.Add(1)
	for {
		prev := d.maxInFlight.Load()
		if cur <= prev || d.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer d.inFlight.Add(-1)

	if d.linkDelay > 0 {
		select {
		case <-time.After(d.linkDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &vfs.Link{
		URL:     d.baseURL + obj.Path,
		Size:    obj.Size,
		Headers: http.Header{"X-Test-Auth": []string{"scanner-token"}},
	}, nil
}

func TestScannerHTTPRangeSourceAndConcurrencyCap(t *testing.T) {
	requireFFmpegAndFFprobe(t)

	ctx := context.Background()
	tmpDir := t.TempDir()

	// Generate one real MP4 and serve it under 6 distinct movie paths over HTTP Range.
	mp4Path := filepath.Join(tmpDir, "sample.mp4")
	generateTestVideo(t, mp4Path)
	mp4Bytes, err := os.ReadFile(mp4Path)
	if err != nil {
		t.Fatalf("read sample.mp4: %v", err)
	}

	var sawAuthHeader atomic.Bool
	var rangeReqs atomic.Int64
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Auth") == "scanner-token" {
			sawAuthHeader.Store(true)
		}
		if r.Header.Get("Range") != "" {
			rangeReqs.Add(1)
		}
		http.ServeContent(w, r, "video.mp4", time.Unix(1700000000, 0), bytes.NewReader(mp4Bytes))
	}))
	defer httpSrv.Close()

	const numFiles = 6
	const concurrencyCap = 2

	files := make([]vfs.Obj, 0, numFiles)
	for i := 1; i <= numFiles; i++ {
		name := fmt.Sprintf("Remote Movie %d (2024).mp4", i)
		files = append(files, vfs.Obj{
			ID:      fmt.Sprintf("id-%d", i),
			Name:    name,
			Path:    "/" + name,
			Size:    int64(len(mp4Bytes)),
			ModTime: time.Unix(1700000000, 0).UTC(),
			ETag:    fmt.Sprintf("etag-%d", i),
		})
	}

	drv := &httpRangeMockDriver{
		files:     files,
		baseURL:   httpSrv.URL,
		linkDelay: 40 * time.Millisecond,
	}
	vfsMgr := vfs.NewEmpty()
	if err := vfsMgr.Mount(config.MountConfig{Name: "remote", MountPath: "/remote", Type: "mock"}, drv); err != nil {
		t.Fatalf("vfs.Mount: %v", err)
	}

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	cfg := &config.Config{
		Server: config.ServerConfig{FFprobePath: "ffprobe"},
		Libraries: []config.LibraryConfig{
			{Name: "Remote Movies", Type: "movies", Paths: []string{"/remote"}, ScanConcurrency: concurrencyCap},
		},
	}

	sc := New(cfg, store, vfsMgr, nil, nil, discardLogger())
	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("ScanAll remote: %v", err)
	}

	st := sc.Status()
	if st.ScannedFiles != numFiles || st.Added != numFiles || len(st.Errors) != 0 {
		t.Fatalf("unexpected remote scan status: %+v", st)
	}
	if !sawAuthHeader.Load() || rangeReqs.Load() == 0 {
		t.Fatalf("expected HTTP Range probing with custom headers, sawAuth=%v rangeReqs=%d", sawAuthHeader.Load(), rangeReqs.Load())
	}
	if maxInFlight := drv.maxInFlight.Load(); maxInFlight > concurrencyCap {
		t.Fatalf("concurrency cap violated: maxInFlight=%d > cap=%d", maxInFlight, concurrencyCap)
	}
}

func TestScannerTVNFOFirstAndLocalArtwork(t *testing.T) {
	requireFFmpegAndFFprobe(t)

	ctx := context.Background()
	tmpDir := t.TempDir()
	tvRoot := filepath.Join(tmpDir, "tv")
	cacheDir := filepath.Join(tmpDir, "cache")

	seriesDir := filepath.Join(tvRoot, "Dark (2017)")
	seasonDir := filepath.Join(seriesDir, "Season 01")
	ep1Path := filepath.Join(seasonDir, "Dark.S01E01.mkv")
	ep2Path := filepath.Join(seasonDir, "Dark.S01E02.mkv")
	generateTestVideo(t, ep1Path)
	generateTestVideo(t, ep2Path)

	writeTestFile(t, filepath.Join(seriesDir, "tvshow.nfo"), []byte(`<tvshow>
  <title>NFO Dark</title>
  <plot>NFO series plot.</plot>
  <year>2017</year>
  <genre>Mystery</genre>
  <tmdbid>70523</tmdbid>
</tvshow>`))
	writeTestFile(t, filepath.Join(seriesDir, "poster.jpg"), generateTestJPEG(t, 120, 180, color.RGBA{R: 10, G: 20, B: 30, A: 255}))
	writeTestFile(t, filepath.Join(seriesDir, "season01-poster.jpg"), generateTestJPEG(t, 100, 150, color.RGBA{R: 40, G: 50, B: 60, A: 255}))
	writeTestFile(t, filepath.Join(seasonDir, "season.nfo"), []byte(`<season>
  <title>NFO Cycle One</title>
  <plot>NFO season plot.</plot>
</season>`))
	writeTestFile(t, filepath.Join(seasonDir, "Dark.S01E01.nfo"), []byte(`<episodedetails>
  <title>NFO Secrets</title>
  <plot>NFO episode 1 plot.</plot>
  <season>1</season>
  <episode>1</episode>
</episodedetails>`))
	writeTestFile(t, filepath.Join(seasonDir, "Dark.S01E01-thumb.jpg"), generateTestJPEG(t, 160, 90, color.RGBA{R: 90, G: 80, B: 70, A: 255}))

	var getSeasonCalls atomic.Int64
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/tv/70523":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            70523,
				"name":          "TMDB Dark Should Not Overwrite",
				"overview":      "TMDB overview should not overwrite",
				"backdrop_path": "/dark_backdrop.jpg",
				"poster_path":   "/dark_tmdb_poster.jpg",
			})
		case "/3/tv/70523/season/1":
			getSeasonCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            86001,
				"season_number": 1,
				"name":          "TMDB Season 1",
				"poster_path":   "/dark_s1_tmdb.jpg",
				"episodes": []map[string]any{
					{"id": 1, "season_number": 1, "episode_number": 1, "name": "TMDB Secrets", "overview": "TMDB ep1", "still_path": "/tmdb_ep1.jpg"},
					{"id": 2, "season_number": 1, "episode_number": 2, "name": "Lies", "overview": "TMDB ep2 plot", "still_path": "/tmdb_ep2.jpg"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	cfg := &config.Config{
		Server: config.ServerConfig{CacheDir: cacheDir, FFprobePath: "ffprobe"},
		TMDB: config.TMDBConfig{
			APIKey:       "test-key",
			Language:     "en-US",
			BaseURL:      tmdbSrv.URL + "/3",
			ImageBaseURL: tmdbSrv.URL + "/t/p",
		},
		Mounts: []config.MountConfig{
			{Name: "tv", MountPath: "/tv", Type: "local", RootDir: tvRoot},
		},
		Libraries: []config.LibraryConfig{
			{Name: "TV", Type: "tvshows", Paths: []string{"/tv"}, ScanConcurrency: 2},
		},
	}

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	vfsMgr, err := vfs.New(cfg.Mounts, nil)
	if err != nil {
		t.Fatalf("vfs.New: %v", err)
	}
	tmdbClient := metadata.NewTMDBClient(cfg.TMDB, tmdbSrv.Client())
	imgCache, err := metadata.NewImageCache(cacheDir, cfg.TMDB.ImageBaseURL, tmdbSrv.Client())
	if err != nil {
		t.Fatalf("NewImageCache: %v", err)
	}

	sc := New(cfg, store, vfsMgr, tmdbClient, imgCache, discardLogger())
	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("ScanAll: %v", err)
	}

	// GetSeason must be called at most once across both concurrent episodes of Season 1.
	if calls := getSeasonCalls.Load(); calls != 1 {
		t.Fatalf("expected GetSeason deduplicated to 1 call, got %d", calls)
	}

	libs, err := store.ListLibraries(ctx)
	if err != nil || len(libs) != 1 {
		t.Fatalf("ListLibraries: %+v err=%v", libs, err)
	}
	tvLibID := libs[0].ID

	// Series respects tvshow.nfo and local poster.jpg while taking missing Backdrop from TMDB.
	seriesList, _, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: tvLibID, IncludeTypes: []string{"Series"}})
	if err != nil || len(seriesList) != 1 {
		t.Fatalf("QueryItems series: %+v err=%v", seriesList, err)
	}
	series := seriesList[0]
	if series.Name != "NFO Dark" || series.Overview != "NFO series plot." {
		t.Fatalf("expected NFO series fields preserved, got %+v", series)
	}
	sPrimary, err := store.GetImage(ctx, series.ID, "Primary", 0)
	if err != nil || sPrimary.SourceType != "vfs" {
		t.Fatalf("expected local VFS series Primary image, got %+v err=%v", sPrimary, err)
	}
	sBackdrop, err := store.GetImage(ctx, series.ID, "Backdrop", 0)
	if err != nil || sBackdrop.SourceType != "tmdb" || sBackdrop.SourceRef != "/dark_backdrop.jpg" {
		t.Fatalf("expected TMDB series Backdrop fallback, got %+v err=%v", sBackdrop, err)
	}

	// Season respects season.nfo and season01-poster.jpg.
	seasons, _, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: tvLibID, SeriesID: series.ID, IncludeTypes: []string{"Season"}})
	if err != nil || len(seasons) != 1 {
		t.Fatalf("QueryItems seasons: %+v err=%v", seasons, err)
	}
	season := seasons[0]
	if season.Name != "NFO Cycle One" || season.Overview != "NFO season plot." {
		t.Fatalf("expected NFO season fields preserved, got %+v", season)
	}
	snPrimary, err := store.GetImage(ctx, season.ID, "Primary", 0)
	if err != nil || snPrimary.SourceType != "vfs" || !strings.HasSuffix(snPrimary.SourceRef, "season01-poster.jpg") {
		t.Fatalf("expected local season01-poster.jpg Primary image, got %+v err=%v", snPrimary, err)
	}

	// Episode 1 respects Dark.S01E01.nfo + Dark.S01E01-thumb.jpg; Episode 2 falls back to TMDB!
	eps, _, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: tvLibID, SeasonID: season.ID, IncludeTypes: []string{"Episode"}, SortBy: "SortName"})
	if err != nil || len(eps) != 2 {
		t.Fatalf("QueryItems episodes: len=%d err=%v", len(eps), err)
	}
	if eps[0].Name != "NFO Secrets" || eps[0].Overview != "NFO episode 1 plot." {
		t.Fatalf("expected ep1 NFO fields preserved, got %+v", eps[0])
	}
	ep1Img, err := store.GetImage(ctx, eps[0].ID, "Primary", 0)
	if err != nil || ep1Img.SourceType != "vfs" || !strings.HasSuffix(ep1Img.SourceRef, "Dark.S01E01-thumb.jpg") {
		t.Fatalf("expected ep1 local thumb as Primary, got %+v err=%v", ep1Img, err)
	}

	if eps[1].Name != "Lies" || eps[1].Overview != "TMDB ep2 plot" {
		t.Fatalf("expected ep2 TMDB fallback metadata, got %+v", eps[1])
	}
	ep2Img, err := store.GetImage(ctx, eps[1].ID, "Primary", 0)
	if err != nil || ep2Img.SourceType != "tmdb" || ep2Img.SourceRef != "/tmdb_ep2.jpg" {
		t.Fatalf("expected ep2 TMDB still as Primary, got %+v err=%v", ep2Img, err)
	}
}

func TestScannerFlatMovieSidecarPrimaryAndArtBackdrop(t *testing.T) {
	requireFFmpegAndFFprobe(t)

	ctx := context.Background()
	tmpDir := t.TempDir()
	moviesRoot := filepath.Join(tmpDir, "movies")
	cacheDir := filepath.Join(tmpDir, "cache")

	// Flat cloud movie folder with two movies:
	// - Movie A has <stem>.jpg (Primary) and <stem>-art.jpg (Backdrop/0).
	// - Movie B has <stem>.jpg (Primary), <stem>-fanart.jpg (Backdrop/0), and <stem>-art.jpg (lower priority).
	generateTestVideo(t, filepath.Join(moviesRoot, "Alpha (2024).mp4"))
	writeTestFile(t, filepath.Join(moviesRoot, "Alpha (2024).jpg"), generateTestJPEG(t, 200, 300, color.RGBA{R: 20, G: 80, B: 160, A: 255}))
	writeTestFile(t, filepath.Join(moviesRoot, "Alpha (2024)-art.jpg"), generateTestJPEG(t, 320, 180, color.RGBA{R: 160, G: 40, B: 20, A: 255}))

	generateTestVideo(t, filepath.Join(moviesRoot, "Beta (2024).mp4"))
	writeTestFile(t, filepath.Join(moviesRoot, "Beta (2024).jpg"), generateTestJPEG(t, 200, 300, color.RGBA{R: 30, G: 90, B: 170, A: 255}))
	writeTestFile(t, filepath.Join(moviesRoot, "Beta (2024)-fanart.jpg"), generateTestJPEG(t, 320, 180, color.RGBA{R: 10, G: 140, B: 60, A: 255}))
	writeTestFile(t, filepath.Join(moviesRoot, "Beta (2024)-art.jpg"), generateTestJPEG(t, 320, 180, color.RGBA{R: 180, G: 120, B: 30, A: 255}))

	cfg := &config.Config{
		Server: config.ServerConfig{
			CacheDir:    cacheDir,
			FFprobePath: "ffprobe",
		},
		Mounts: []config.MountConfig{
			{Name: "movies", MountPath: "/movies", Type: "local", RootDir: moviesRoot},
		},
		Libraries: []config.LibraryConfig{
			{Name: "Movies", Type: "movies", Paths: []string{"/movies"}, ScanConcurrency: 2},
		},
	}

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	vfsMgr, err := vfs.New(cfg.Mounts, nil)
	if err != nil {
		t.Fatalf("vfs.New: %v", err)
	}
	imgCache, err := metadata.NewImageCache(cacheDir, "", nil)
	if err != nil {
		t.Fatalf("NewImageCache: %v", err)
	}

	sc := New(cfg, store, vfsMgr, nil, imgCache, discardLogger())
	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("ScanAll: %v", err)
	}

	items, total, err := store.QueryItems(ctx, db.ItemFilter{IncludeTypes: []string{"Movie"}, SortBy: "SortName"})
	if err != nil || total != 2 || len(items) != 2 {
		t.Fatalf("QueryItems movies: total=%d len=%d err=%v", total, len(items), err)
	}

	// Movie A: Primary = Alpha (2024).jpg, Backdrop/0 = Alpha (2024)-art.jpg, NO Thumb.
	alphaImgs, err := store.ListImages(ctx, items[0].ID)
	if err != nil || len(alphaImgs) != 2 {
		t.Fatalf("expected 2 images for Alpha, got %+v err=%v", alphaImgs, err)
	}
	alphaPrimary, err := store.GetImage(ctx, items[0].ID, "Primary", 0)
	if err != nil || !strings.HasSuffix(alphaPrimary.SourceRef, "/Alpha (2024).jpg") {
		t.Fatalf("expected Alpha Primary from <stem>.jpg, got %+v err=%v", alphaPrimary, err)
	}
	alphaBackdrop, err := store.GetImage(ctx, items[0].ID, "Backdrop", 0)
	if err != nil || !strings.HasSuffix(alphaBackdrop.SourceRef, "/Alpha (2024)-art.jpg") {
		t.Fatalf("expected Alpha Backdrop/0 from <stem>-art.jpg, got %+v err=%v", alphaBackdrop, err)
	}
	if _, err := store.GetImage(ctx, items[0].ID, "Thumb", 0); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("expected no Thumb for bare <stem>.jpg, got err=%v", err)
	}

	// Movie B: Primary = Beta (2024).jpg, Backdrop/0 = Beta (2024)-fanart.jpg (wins over -art).
	betaPrimary, err := store.GetImage(ctx, items[1].ID, "Primary", 0)
	if err != nil || !strings.HasSuffix(betaPrimary.SourceRef, "/Beta (2024).jpg") {
		t.Fatalf("expected Beta Primary from <stem>.jpg, got %+v err=%v", betaPrimary, err)
	}
	betaBackdrop, err := store.GetImage(ctx, items[1].ID, "Backdrop", 0)
	if err != nil || !strings.HasSuffix(betaBackdrop.SourceRef, "/Beta (2024)-fanart.jpg") {
		t.Fatalf("expected Beta Backdrop/0 from -fanart.jpg over -art.jpg, got %+v err=%v", betaBackdrop, err)
	}
}

func TestScannerPanelLibraryAndSQLiteConcurrency(t *testing.T) {
	requireFFmpegAndFFprobe(t)

	ctx := context.Background()
	tmpDir := t.TempDir()
	configRoot := filepath.Join(tmpDir, "config_movies")
	generateTestVideo(t, filepath.Join(configRoot, "Config Film (2023).mp4"))

	// Prepare an HTTP Range mock driver to verify SQLite lib.ScanConcurrency == 1
	// on a panel-created library with empty cfg.Libraries.
	sampleMP4 := filepath.Join(tmpDir, "sample.mp4")
	generateTestVideo(t, sampleMP4)
	mp4Bytes, err := os.ReadFile(sampleMP4)
	if err != nil {
		t.Fatalf("read sample.mp4: %v", err)
	}

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "video.mp4", time.Unix(1700000000, 0), bytes.NewReader(mp4Bytes))
	}))
	defer httpSrv.Close()

	panelFiles := make([]vfs.Obj, 0, 4)
	for i := 1; i <= 4; i++ {
		name := fmt.Sprintf("Panel Movie %d (2024).mp4", i)
		panelFiles = append(panelFiles, vfs.Obj{
			ID:      fmt.Sprintf("p-%d", i),
			Name:    name,
			Path:    "/" + name,
			Size:    int64(len(mp4Bytes)),
			ModTime: time.Unix(1700000000, 0).UTC(),
			ETag:    fmt.Sprintf("petag-%d", i),
		})
	}
	drv := &httpRangeMockDriver{
		files:     panelFiles,
		baseURL:   httpSrv.URL,
		linkDelay: 30 * time.Millisecond,
	}

	vfsMgr := vfs.NewEmpty()
	localDrv, err := vfs.NewLocalDriver(config.MountConfig{Name: "cfg", MountPath: "/cfg", Type: "local", RootDir: configRoot})
	if err != nil {
		t.Fatalf("NewLocalDriver: %v", err)
	}
	if err := vfsMgr.Mount(config.MountConfig{Name: "cfg", MountPath: "/cfg", Type: "local", RootDir: configRoot}, localDrv); err != nil {
		t.Fatalf("Mount local: %v", err)
	}
	if err := vfsMgr.Mount(config.MountConfig{Name: "panel", MountPath: "/panel", Type: "mock"}, drv); err != nil {
		t.Fatalf("Mount panel: %v", err)
	}

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// Seed one config library and one panel library (with ScanConcurrency: 1).
	cfgLibs, err := store.SyncLibraries(ctx, []db.Library{
		{Name: "Config Movies", CollectionType: "movies", VFSPaths: []string{"/cfg"}, ScanConcurrency: 2},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	panelLib, err := store.CreateLibrary(ctx, db.Library{
		Name:            "Panel Movies",
		CollectionType:  "movies",
		VFSPaths:        []string{"/panel"},
		ScanConcurrency: 1,
	})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}

	// Pass empty cfg.Libraries so Scanner MUST rely on SQLite libraries + lib.ScanConcurrency.
	sc := New(&config.Config{Server: config.ServerConfig{FFprobePath: "ffprobe"}}, store, vfsMgr, nil, nil, discardLogger())
	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("ScanAll: %v", err)
	}

	st := sc.Status()
	if st.ScannedFiles != 5 || st.Added != 5 || len(st.Errors) != 0 {
		t.Fatalf("expected 5 added across config+panel libraries, got %+v", st)
	}
	if maxInFlight := drv.maxInFlight.Load(); maxInFlight != 1 {
		t.Fatalf("expected panel library ScanConcurrency=1 enforced, got maxInFlight=%d", maxInFlight)
	}

	cfgItems, _, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: cfgLibs[0].ID, IncludeTypes: []string{"Movie"}})
	if err != nil || len(cfgItems) != 1 {
		t.Fatalf("expected 1 config movie, got len=%d err=%v", len(cfgItems), err)
	}
	if cfgItems[0].MetadataSource != "filename" {
		t.Fatalf("expected MetadataSource=filename for fresh NFO-less item, got %q", cfgItems[0].MetadataSource)
	}

	panelItems, _, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: panelLib.ID, IncludeTypes: []string{"Movie"}})
	if err != nil || len(panelItems) != 4 {
		t.Fatalf("expected 4 panel movies, got len=%d err=%v", len(panelItems), err)
	}

	// ScanLibrary directly on the panel-created library must also work cleanly.
	if err := sc.ScanLibrary(ctx, panelLib.ID); err != nil {
		t.Fatalf("ScanLibrary(panelLib): %v", err)
	}
	if st2 := sc.Status(); st2.Skipped != 4 || st2.Added != 0 || st2.Updated != 0 {
		t.Fatalf("expected 4 skipped on panel library rescan, got %+v", st2)
	}
}

func TestScannerScanPathTargetedAndValidation(t *testing.T) {
	requireFFmpegAndFFprobe(t)

	ctx := context.Background()
	tmpDir := t.TempDir()
	moviesRoot := filepath.Join(tmpDir, "movies")

	alphaPath := filepath.Join(moviesRoot, "DirA", "Alpha (2024).mp4")
	generateTestVideo(t, alphaPath)

	cfg := &config.Config{
		Server: config.ServerConfig{FFprobePath: "ffprobe"},
		Mounts: []config.MountConfig{
			{Name: "movies", MountPath: "/movies", Type: "local", RootDir: moviesRoot},
		},
	}

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	lib, err := store.CreateLibrary(ctx, db.Library{
		Name:            "Movies",
		CollectionType:  "movies",
		VFSPaths:        []string{"/movies"},
		ScanConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}

	vfsMgr, err := vfs.New(cfg.Mounts, nil)
	if err != nil {
		t.Fatalf("vfs.New: %v", err)
	}
	sc := New(cfg, store, vfsMgr, nil, nil, discardLogger())

	// Initial full scan indexes Alpha.
	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("initial ScanAll: %v", err)
	}

	// Remove Alpha from disk AND add DirB/Beta (with NFO + SRT) and DirC/Gamma + DirC/Delta.
	// ScanPath on /movies/DirB MUST index Beta and MUST NOT delete Alpha (outside subpath)!
	if err := os.Remove(alphaPath); err != nil {
		t.Fatalf("remove alpha: %v", err)
	}
	betaDir := filepath.Join(moviesRoot, "DirB")
	generateTestVideo(t, filepath.Join(betaDir, "Beta (2024).mp4"))
	writeTestFile(t, filepath.Join(betaDir, "movie.nfo"), []byte(`<movie><title>Beta From NFO</title><year>2024</year></movie>`))
	writeTestFile(t, filepath.Join(betaDir, "Beta (2024).en.srt"), []byte("1\n00:00:00,000 --> 00:00:01,000\nHi\n"))

	dirC := filepath.Join(moviesRoot, "DirC")
	generateTestVideo(t, filepath.Join(dirC, "Gamma (2024).mp4"))
	writeTestFile(t, filepath.Join(dirC, "Gamma (2024).nfo"), []byte(`<movie><title>Gamma Single File</title><year>2024</year></movie>`))
	generateTestVideo(t, filepath.Join(dirC, "Delta (2024).mp4"))

	// Validate path boundary rejection.
	for _, badPath := range []string{"", "/other/dir", "/movies2/DirB", "/"} {
		if err := sc.ScanPath(ctx, lib.ID, badPath); err == nil {
			t.Fatalf("expected ScanPath(%q) to fail validation, got nil", badPath)
		}
	}

	// Targeted directory scan on /movies/DirB.
	if err := sc.ScanPath(ctx, lib.ID, "/movies/DirB"); err != nil {
		t.Fatalf("ScanPath(/movies/DirB): %v", err)
	}
	stB := sc.Status()
	if stB.ScannedFiles != 1 || stB.Added != 1 || stB.Deleted != 0 || len(stB.Errors) != 0 {
		t.Fatalf("unexpected ScanPath DirB status: %+v", stB)
	}

	items, _, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: lib.ID, IncludeTypes: []string{"Movie"}, SortBy: "SortName"})
	if err != nil || len(items) != 2 {
		t.Fatalf("expected Alpha preserved + Beta added (2 movies), got len=%d err=%v", len(items), err)
	}
	if items[0].Name != "Alpha" || items[1].Name != "Beta From NFO" {
		t.Fatalf("unexpected movie names after DirB ScanPath: [%q, %q]", items[0].Name, items[1].Name)
	}
	if items[1].MetadataSource != "nfo" {
		t.Fatalf("expected Beta MetadataSource=nfo, got %q", items[1].MetadataSource)
	}
	betaSubs, err := store.ListSubtitles(ctx, items[1].ID)
	if err != nil || len(betaSubs) != 1 {
		t.Fatalf("expected 1 subtitle for Beta, got %+v err=%v", betaSubs, err)
	}

	// Targeted single-file scan on /movies/DirC/Gamma (2024).mp4 MUST index ONLY Gamma (not Delta),
	// while still matching Gamma's sidecar NFO!
	if err := sc.ScanPath(ctx, lib.ID, "/movies/DirC/Gamma (2024).mp4"); err != nil {
		t.Fatalf("ScanPath(single file): %v", err)
	}
	stG := sc.Status()
	if stG.ScannedFiles != 1 || stG.Added != 1 || stG.Deleted != 0 {
		t.Fatalf("unexpected single-file ScanPath status: %+v", stG)
	}
	items2, _, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: lib.ID, IncludeTypes: []string{"Movie"}, SortBy: "SortName"})
	if err != nil || len(items2) != 3 {
		t.Fatalf("expected 3 movies (Alpha, Beta, Gamma — NOT Delta), got len=%d err=%v", len(items2), err)
	}
	if items2[2].Name != "Gamma Single File" {
		t.Fatalf("expected Gamma sidecar NFO title, got %q", items2[2].Name)
	}
}

func TestScannerCancelAndProgressCallbacks(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	lib, err := store.CreateLibrary(ctx, db.Library{
		Name:            "Slow Movies",
		CollectionType:  "movies",
		VFSPaths:        []string{"/slow"},
		ScanConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}

	drv := &blockingDriver{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(func() {
		select {
		case <-drv.release:
		default:
			close(drv.release)
		}
	})

	vfsMgr := vfs.NewEmpty()
	if err := vfsMgr.Mount(config.MountConfig{Name: "slow", MountPath: "/slow", Type: "mock"}, drv); err != nil {
		t.Fatalf("vfs.Mount: %v", err)
	}

	sc := New(&config.Config{}, store, vfsMgr, nil, nil, discardLogger())

	// Cancel returns false when idle.
	if sc.Cancel() {
		t.Fatal("expected Cancel()=false when idle")
	}

	var progMu sync.Mutex
	var progressEvents []ScanStatus
	sc.SetOnProgress(func(st ScanStatus) {
		progMu.Lock()
		progressEvents = append(progressEvents, st)
		progMu.Unlock()
	})

	done := make(chan error, 1)
	go func() {
		done <- sc.ScanAll(ctx)
	}()

	select {
	case <-drv.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for scan to start")
	}

	// ScanPath must also respect the global single-run mutex.
	if err := sc.ScanPath(ctx, lib.ID, "/slow"); !errors.Is(err, ErrScanInProgress) {
		t.Fatalf("expected ErrScanInProgress from concurrent ScanPath, got %v", err)
	}

	// Verify ScanStatus includes CurrentPath JSON field while active.
	activeSt := sc.Status()
	if !activeSt.Running || activeSt.CurrentLibrary != "Slow Movies" || activeSt.CurrentPath != "/slow" {
		t.Fatalf("expected Running=true, CurrentLibrary=Slow Movies, CurrentPath=/slow, got %+v", activeSt)
	}
	rawJSON, err := json.Marshal(activeSt)
	if err != nil || !strings.Contains(string(rawJSON), `"current_path":"/slow"`) {
		t.Fatalf("expected current_path in JSON, got %s err=%v", string(rawJSON), err)
	}

	// Cancel active scan cleanly.
	if !sc.Cancel() {
		t.Fatal("expected Cancel()=true while scan is running")
	}

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled after Cancel(), got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canceled scan to exit")
	}

	finalSt := sc.Status()
	if finalSt.Running || finalSt.CurrentLibrary != "" || finalSt.CurrentPath != "" || finalSt.FinishedAt.IsZero() {
		t.Fatalf("expected clean idle status after Cancel(), got %+v", finalSt)
	}
	if sc.Cancel() {
		t.Fatal("expected Cancel()=false after scan finished")
	}

	progMu.Lock()
	defer progMu.Unlock()
	if len(progressEvents) < 2 {
		t.Fatalf("expected at least start + finish progress events, got %d", len(progressEvents))
	}
	if !progressEvents[0].Running {
		t.Fatalf("expected first progress event Running=true, got %+v", progressEvents[0])
	}
	last := progressEvents[len(progressEvents)-1]
	if last.Running {
		t.Fatalf("expected final progress event Running=false, got %+v", last)
	}
}

func TestScannerIgnoredPathsFilesAndDirs(t *testing.T) {
	requireFFmpegAndFFprobe(t)

	ctx := context.Background()
	tmpDir := t.TempDir()
	moviesRoot := filepath.Join(tmpDir, "movies")

	generateTestVideo(t, filepath.Join(moviesRoot, "Good (2024)", "Good (2024).mp4"))
	generateTestVideo(t, filepath.Join(moviesRoot, "IgnoredDir", "Hidden (2024).mp4"))
	generateTestVideo(t, filepath.Join(moviesRoot, "IgnoredFile (2024).mp4"))

	cfg := &config.Config{
		Server: config.ServerConfig{FFprobePath: "ffprobe"},
		Mounts: []config.MountConfig{
			{Name: "movies", MountPath: "/movies", Type: "local", RootDir: moviesRoot},
		},
	}

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	lib, err := store.CreateLibrary(ctx, db.Library{
		Name:            "Movies",
		CollectionType:  "movies",
		VFSPaths:        []string{"/movies"},
		ScanConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}

	// Ignore one directory and one file; also seed a stale scan_error on the ignored file.
	if err := store.UpsertIgnoredPath(ctx, db.IgnoredPath{
		VFSPath:   "/movies/IgnoredDir",
		LibraryID: lib.ID,
		Reason:    "extras",
	}); err != nil {
		t.Fatalf("UpsertIgnoredPath dir: %v", err)
	}
	if err := store.UpsertIgnoredPath(ctx, db.IgnoredPath{
		VFSPath:   "/movies/IgnoredFile (2024).mp4",
		LibraryID: lib.ID,
		Reason:    "corrupt",
	}); err != nil {
		t.Fatalf("UpsertIgnoredPath file: %v", err)
	}
	if err := store.UpsertScanError(ctx, db.ScanError{
		VFSPath:   "/movies/IgnoredFile (2024).mp4",
		LibraryID: lib.ID,
		Stage:     "probe",
		Message:   "old failure",
	}); err != nil {
		t.Fatalf("UpsertScanError: %v", err)
	}

	vfsMgr, err := vfs.New(cfg.Mounts, nil)
	if err != nil {
		t.Fatalf("vfs.New: %v", err)
	}
	sc := New(cfg, store, vfsMgr, nil, nil, discardLogger())

	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("ScanAll with ignored paths: %v", err)
	}
	st := sc.Status()
	if st.Added != 1 || st.Skipped < 2 || len(st.Errors) != 0 {
		t.Fatalf("expected Added=1 and Skipped>=2 (dir+file), got %+v", st)
	}
	if probes := sc.probeCount.Load(); probes != 1 {
		t.Fatalf("expected only 1 probe (ignored dir & file skipped without probing), got %d", probes)
	}

	items, _, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: lib.ID, IncludeTypes: []string{"Movie"}})
	if err != nil || len(items) != 1 || items[0].Name != "Good" {
		t.Fatalf("expected only Good indexed, got %+v err=%v", items, err)
	}

	// Stale scan_error on ignored file must have been cleared.
	scanErrs, err := store.ListScanErrors(ctx, lib.ID)
	if err != nil || len(scanErrs) != 0 {
		t.Fatalf("expected ignored file scan error cleared, got %+v err=%v", scanErrs, err)
	}

	// Un-ignore IgnoredFile -> next scan indexes it!
	if err := store.DeleteIgnoredPath(ctx, "/movies/IgnoredFile (2024).mp4"); err != nil {
		t.Fatalf("DeleteIgnoredPath: %v", err)
	}
	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("ScanAll after un-ignoring file: %v", err)
	}
	items2, _, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: lib.ID, IncludeTypes: []string{"Movie"}})
	if err != nil || len(items2) != 2 {
		t.Fatalf("expected 2 movies after un-ignoring file, got len=%d err=%v", len(items2), err)
	}
}

func TestScannerScanErrorsRecordAndClearOnRetry(t *testing.T) {
	requireFFmpegAndFFprobe(t)

	ctx := context.Background()
	tmpDir := t.TempDir()
	moviesRoot := filepath.Join(tmpDir, "movies")

	generateTestVideo(t, filepath.Join(moviesRoot, "Healthy (2024).mp4"))
	brokenDiskPath := filepath.Join(moviesRoot, "Broken (2024).mp4")
	writeTestFile(t, brokenDiskPath, []byte("not-a-valid-mp4-container-bytes"))

	cfg := &config.Config{
		Server: config.ServerConfig{FFprobePath: "ffprobe"},
		Mounts: []config.MountConfig{
			{Name: "movies", MountPath: "/movies", Type: "local", RootDir: moviesRoot},
		},
	}

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	lib, err := store.CreateLibrary(ctx, db.Library{
		Name:            "Movies",
		CollectionType:  "movies",
		VFSPaths:        []string{"/movies"},
		ScanConcurrency: 2,
	})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}

	vfsMgr, err := vfs.New(cfg.Mounts, nil)
	if err != nil {
		t.Fatalf("vfs.New: %v", err)
	}
	sc := New(cfg, store, vfsMgr, nil, nil, discardLogger())

	// First scan: Healthy succeeds, Broken fails probe and persists to scan_errors.
	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	st := sc.Status()
	if st.Added != 1 || len(st.Errors) != 1 {
		t.Fatalf("expected Added=1 and 1 error, got %+v", st)
	}

	scanErrs, err := store.ListScanErrors(ctx, lib.ID)
	if err != nil || len(scanErrs) != 1 {
		t.Fatalf("expected 1 persisted scan_error, got %+v err=%v", scanErrs, err)
	}
	if scanErrs[0].VFSPath != "/movies/Broken (2024).mp4" || scanErrs[0].LibraryID != lib.ID || scanErrs[0].Stage != "probe" || scanErrs[0].Message == "" || scanErrs[0].LastSeen.IsZero() {
		t.Fatalf("unexpected scan_error record: %+v", scanErrs[0])
	}

	// Fix the broken file and retry via targeted single-file ScanPath -> succeeds & clears scan_errors!
	generateTestVideo(t, brokenDiskPath)
	if err := sc.ScanPath(ctx, lib.ID, "/movies/Broken (2024).mp4"); err != nil {
		t.Fatalf("ScanPath retry: %v", err)
	}
	stRetry := sc.Status()
	if stRetry.Added != 1 || len(stRetry.Errors) != 0 {
		t.Fatalf("expected retry Added=1 with 0 errors, got %+v", stRetry)
	}

	scanErrsAfter, err := store.ListScanErrors(ctx, lib.ID)
	if err != nil || len(scanErrsAfter) != 0 {
		t.Fatalf("expected scan_errors cleared after successful retry, got %+v err=%v", scanErrsAfter, err)
	}
}

func TestScannerLockedFieldsLockedImagesAndReprobeItem(t *testing.T) {
	requireFFmpegAndFFprobe(t)

	ctx := context.Background()
	tmpDir := t.TempDir()
	moviesRoot := filepath.Join(tmpDir, "movies")
	tvRoot := filepath.Join(tmpDir, "tv")
	cacheDir := filepath.Join(tmpDir, "cache")

	// 1. Setup Movie with NFO, poster, and subtitle.
	movieDir := filepath.Join(moviesRoot, "Curated (2020)")
	generateTestVideo(t, filepath.Join(movieDir, "Curated (2020).mp4"))
	writeTestFile(t, filepath.Join(movieDir, "movie.nfo"), []byte(`<movie>
  <title>Original NFO Title</title>
  <originaltitle>Original Title V1</originaltitle>
  <sorttitle>Original Sort</sorttitle>
  <plot>Original NFO plot.</plot>
  <year>2020</year>
  <premiered>2020-01-01</premiered>
  <mpaa>PG</mpaa>
  <rating>7.0</rating>
  <genre>Drama</genre>
</movie>`))
	writeTestFile(t, filepath.Join(movieDir, "poster.jpg"), generateTestJPEG(t, 200, 300, color.RGBA{R: 10, G: 20, B: 30, A: 255}))
	writeTestFile(t, filepath.Join(movieDir, "Curated (2020).zh.srt"), []byte("1\n00:00:00,000 --> 00:00:01,000\n中文字幕\n"))

	// 2. Setup TV Episode with NFO.
	epDir := filepath.Join(tvRoot, "LockedShow (2022)", "Season 01")
	generateTestVideo(t, filepath.Join(epDir, "LockedShow.S01E01.mkv"))
	writeTestFile(t, filepath.Join(epDir, "LockedShow.S01E01.nfo"), []byte(`<episodedetails>
  <title>Original Episode Title</title>
  <plot>Original episode plot.</plot>
  <season>1</season>
  <episode>1</episode>
</episodedetails>`))

	cfg := &config.Config{
		Server: config.ServerConfig{CacheDir: cacheDir, FFprobePath: "ffprobe"},
		Mounts: []config.MountConfig{
			{Name: "movies", MountPath: "/movies", Type: "local", RootDir: moviesRoot},
			{Name: "tv", MountPath: "/tv", Type: "local", RootDir: tvRoot},
		},
	}

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	movieLib, err := store.CreateLibrary(ctx, db.Library{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/movies"}, ScanConcurrency: 2})
	if err != nil {
		t.Fatalf("CreateLibrary movies: %v", err)
	}
	tvLib, err := store.CreateLibrary(ctx, db.Library{Name: "TV", CollectionType: "tvshows", VFSPaths: []string{"/tv"}, ScanConcurrency: 2})
	if err != nil {
		t.Fatalf("CreateLibrary tv: %v", err)
	}

	vfsMgr, err := vfs.New(cfg.Mounts, nil)
	if err != nil {
		t.Fatalf("vfs.New: %v", err)
	}
	imgCache, err := metadata.NewImageCache(cacheDir, "", nil)
	if err != nil {
		t.Fatalf("NewImageCache: %v", err)
	}

	sc := New(cfg, store, vfsMgr, nil, imgCache, discardLogger())
	if err := sc.ScanAll(ctx); err != nil {
		t.Fatalf("initial ScanAll: %v", err)
	}

	movies, _, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: movieLib.ID, IncludeTypes: []string{"Movie"}})
	if err != nil || len(movies) != 1 {
		t.Fatalf("QueryItems movies: len=%d err=%v", len(movies), err)
	}
	movie := movies[0]
	if movie.MetadataSource != "nfo" {
		t.Fatalf("expected initial MetadataSource=nfo, got %q", movie.MetadataSource)
	}

	// Manually edit & lock name, overview, year, and genres via UpdateItemMetadata.
	manualName := "Manual Curated Title"
	manualOverview := "Handcrafted overview that must never be overwritten."
	manualYear := 2021
	manualGenres := []string{"Custom Sci-Fi", "Noir"}
	if _, err := store.UpdateItemMetadata(ctx, movie.ID, db.ItemMetadataPatch{
		Name:     &manualName,
		Overview: &manualOverview,
		Year:     &manualYear,
		Genres:   &manualGenres,
	}); err != nil {
		t.Fatalf("UpdateItemMetadata movie: %v", err)
	}

	// Upload & lock a custom Primary image (is_locked=1).
	customPosterPath := filepath.Join(cacheDir, "images", "custom", movie.ID+"_Primary.jpg")
	writeTestFile(t, customPosterPath, generateTestJPEG(t, 240, 360, color.RGBA{R: 250, G: 10, B: 10, A: 255}))
	if err := store.UpsertImageLocked(ctx, db.Image{
		ItemID:     movie.ID,
		ImageType:  "Primary",
		ImageIndex: 0,
		Tag:        "customlockedtag1",
		SourceType: "custom",
		SourceRef:  "custom:primary",
		LocalPath:  customPosterPath,
		Width:      240,
		Height:     360,
		IsLocked:   true,
	}, true); err != nil {
		t.Fatalf("UpsertImageLocked custom Primary: %v", err)
	}

	// Modify NFO on disk (both locked and unlocked fields), change poster.jpg, add fanart.jpg + .en.srt.
	writeTestFile(t, filepath.Join(movieDir, "movie.nfo"), []byte(`<movie>
  <title>NFO V2 Should Not Overwrite Locked Name</title>
  <originaltitle>Original Title V2</originaltitle>
  <sorttitle>Sort V2</sorttitle>
  <plot>NFO V2 plot should not overwrite locked overview.</plot>
  <year>2025</year>
  <premiered>2025-05-05</premiered>
  <mpaa>R</mpaa>
  <rating>8.8</rating>
  <genre>Action</genre>
</movie>`))
	writeTestFile(t, filepath.Join(movieDir, "poster.jpg"), generateTestJPEG(t, 210, 310, color.RGBA{R: 50, G: 60, B: 70, A: 255}))
	writeTestFile(t, filepath.Join(movieDir, "fanart.jpg"), generateTestJPEG(t, 320, 180, color.RGBA{R: 90, G: 180, B: 40, A: 255}))
	writeTestFile(t, filepath.Join(movieDir, "Curated (2020).en.srt"), []byte("1\n00:00:00,000 --> 00:00:01,000\nEnglish Sub\n"))

	// Rescan triggers NFO refresh (since NFO changed) -> locked fields & locked Primary image MUST survive!
	if err := sc.ScanLibrary(ctx, movieLib.ID); err != nil {
		t.Fatalf("ScanLibrary after NFO change: %v", err)
	}

	gotMovie, err := store.GetItem(ctx, movie.ID)
	if err != nil {
		t.Fatalf("GetItem movie: %v", err)
	}
	if gotMovie.Name != manualName || gotMovie.Overview != manualOverview || gotMovie.Year != manualYear {
		t.Fatalf("locked movie fields were overwritten on rescan: %+v", gotMovie)
	}
	if gotMovie.MetadataSource != "manual" || len(gotMovie.LockedFields) != 4 {
		t.Fatalf("expected MetadataSource=manual and 4 locked fields preserved, got source=%q locked=%v", gotMovie.MetadataSource, gotMovie.LockedFields)
	}
	if gotMovie.OriginalTitle != "Original Title V2" || gotMovie.OfficialRating != "R" || gotMovie.PremiereDate != "2025-05-05" || gotMovie.CommunityRating != 8.8 {
		t.Fatalf("expected unlocked movie fields refreshed from NFO V2, got %+v", gotMovie)
	}

	gotGenres, err := store.ListItemGenres(ctx, movie.ID)
	if err != nil || len(gotGenres) != 2 || gotGenres[0].Name != "Custom Sci-Fi" || gotGenres[1].Name != "Noir" {
		t.Fatalf("expected locked genres preserved, got %+v err=%v", gotGenres, err)
	}

	primaryImg, err := store.GetImage(ctx, movie.ID, "Primary", 0)
	if err != nil || primaryImg.SourceType != "custom" || !primaryImg.IsLocked || primaryImg.Tag != "customlockedtag1" {
		t.Fatalf("expected locked custom Primary image preserved, got %+v err=%v", primaryImg, err)
	}
	backdropImg, err := store.GetImage(ctx, movie.ID, "Backdrop", 0)
	if err != nil || backdropImg.SourceType != "vfs" || !strings.HasSuffix(backdropImg.SourceRef, "/fanart.jpg") {
		t.Fatalf("expected unlocked Backdrop synced from fanart.jpg, got %+v err=%v", backdropImg, err)
	}

	// ReprobeItem: re-runs probe.ProbeMedia unconditionally, syncs sidecars, and respects locks!
	probesBefore := sc.probeCount.Load()
	if err := sc.ReprobeItem(ctx, movie.ID); err != nil {
		t.Fatalf("ReprobeItem movie: %v", err)
	}
	if sc.probeCount.Load() != probesBefore+1 {
		t.Fatalf("expected probeCount to increment by 1 on ReprobeItem, got %d -> %d", probesBefore, sc.probeCount.Load())
	}
	afterReprobe, err := store.GetItem(ctx, movie.ID)
	if err != nil {
		t.Fatalf("GetItem after ReprobeItem: %v", err)
	}
	if afterReprobe.Name != manualName || afterReprobe.Overview != manualOverview || afterReprobe.Year != manualYear || afterReprobe.MetadataSource != "manual" {
		t.Fatalf("ReprobeItem violated locked fields: %+v", afterReprobe)
	}
	subsAfterReprobe, err := store.ListSubtitles(ctx, movie.ID)
	if err != nil || len(subsAfterReprobe) != 2 {
		t.Fatalf("expected 2 subtitles after ReprobeItem, got %+v err=%v", subsAfterReprobe, err)
	}
	primaryAfterReprobe, err := store.GetImage(ctx, movie.ID, "Primary", 0)
	if err != nil || primaryAfterReprobe.SourceType != "custom" || !primaryAfterReprobe.IsLocked {
		t.Fatalf("ReprobeItem overwrote locked Primary image: %+v err=%v", primaryAfterReprobe, err)
	}

	// Wildcard lock "*": preserves ALL metadata fields even when NFO changes again.
	wildcard := []string{"*"}
	if _, err := store.UpdateItemMetadata(ctx, movie.ID, db.ItemMetadataPatch{LockedFields: &wildcard}); err != nil {
		t.Fatalf("set wildcard lock: %v", err)
	}
	writeTestFile(t, filepath.Join(movieDir, "movie.nfo"), []byte(`<movie>
  <title>NFO V3 Blocked By Wildcard</title>
  <originaltitle>Original Title V3 Blocked</originaltitle>
  <mpaa>NC-17</mpaa>
</movie>`))
	if err := sc.ReprobeItem(ctx, movie.ID); err != nil {
		t.Fatalf("ReprobeItem under wildcard lock: %v", err)
	}
	afterWildcard, err := store.GetItem(ctx, movie.ID)
	if err != nil {
		t.Fatalf("GetItem after wildcard reprobe: %v", err)
	}
	if afterWildcard.Name != manualName || afterWildcard.OriginalTitle != "Original Title V2" || afterWildcard.OfficialRating != "R" {
		t.Fatalf("wildcard lock failed to protect all fields: %+v", afterWildcard)
	}

	// UnlockAll: ReprobeItem now refreshes from NFO V3 and resets MetadataSource to "nfo".
	if _, err := store.UpdateItemMetadata(ctx, movie.ID, db.ItemMetadataPatch{UnlockAll: true}); err != nil {
		t.Fatalf("UnlockAll: %v", err)
	}
	if err := sc.ReprobeItem(ctx, movie.ID); err != nil {
		t.Fatalf("ReprobeItem after UnlockAll: %v", err)
	}
	afterUnlock, err := store.GetItem(ctx, movie.ID)
	if err != nil {
		t.Fatalf("GetItem after UnlockAll reprobe: %v", err)
	}
	if afterUnlock.Name != "NFO V3 Blocked By Wildcard" || afterUnlock.OfficialRating != "NC-17" || afterUnlock.MetadataSource != "nfo" {
		t.Fatalf("expected unlocked fields refreshed from NFO V3 with source=nfo, got %+v", afterUnlock)
	}

	// Episode ReprobeItem respecting locked season_number, episode_number, and name.
	eps, _, err := store.QueryItems(ctx, db.ItemFilter{LibraryID: tvLib.ID, IncludeTypes: []string{"Episode"}})
	if err != nil || len(eps) != 1 {
		t.Fatalf("QueryItems episodes: len=%d err=%v", len(eps), err)
	}
	ep := eps[0]
	epLockedName := "Manual Episode Name"
	epLockedSeason := 2
	epLockedNum := 9
	if _, err := store.UpdateItemMetadata(ctx, ep.ID, db.ItemMetadataPatch{
		Name:          &epLockedName,
		SeasonNumber:  &epLockedSeason,
		EpisodeNumber: &epLockedNum,
	}); err != nil {
		t.Fatalf("UpdateItemMetadata episode: %v", err)
	}
	writeTestFile(t, filepath.Join(epDir, "LockedShow.S01E01.nfo"), []byte(`<episodedetails>
  <title>NFO Overwrite Attempt</title>
  <plot>Updated episode plot from NFO.</plot>
  <season>1</season>
  <episode>1</episode>
</episodedetails>`))

	if err := sc.ReprobeItem(ctx, ep.ID); err != nil {
		t.Fatalf("ReprobeItem episode: %v", err)
	}
	gotEp, err := store.GetItem(ctx, ep.ID)
	if err != nil {
		t.Fatalf("GetItem episode: %v", err)
	}
	if gotEp.Name != epLockedName || gotEp.SeasonNumber != 2 || gotEp.EpisodeNumber != 9 || gotEp.MetadataSource != "manual" {
		t.Fatalf("locked episode fields were overwritten: %+v", gotEp)
	}
	if gotEp.Overview != "Updated episode plot from NFO." {
		t.Fatalf("expected unlocked episode overview updated, got %q", gotEp.Overview)
	}
}
