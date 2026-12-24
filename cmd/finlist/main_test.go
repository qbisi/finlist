package main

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
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qbisi/finlist/internal/config"
	"github.com/qbisi/finlist/internal/vfs"
)

func requireFFmpeg(t *testing.T) {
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
		t.Fatalf("mkdir %s: %v", filepath.Dir(outPath), err)
	}
	var args []string
	if strings.EqualFold(filepath.Ext(outPath), ".webm") {
		args = []string{
			"-y",
			"-f", "lavfi", "-i", "testsrc=duration=1.2:size=320x180:rate=24",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=1.2",
			"-c:v", "libvpx", "-deadline", "realtime", "-cpu-used", "8", "-b:v", "200k",
			"-c:a", "libopus", "-b:a", "48k",
			"-shortest",
			outPath,
		}
	} else {
		args = []string{
			"-y",
			"-f", "lavfi", "-i", "testsrc=duration=1.5:size=320x180:rate=24",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=1.5",
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
			"-c:a", "aac", "-b:a", "64k",
			"-shortest",
			outPath,
		}
	}
	cmd := exec.Command("ffmpeg", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate %s: %v\n%s", outPath, err, string(out))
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

func writeFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func resolveTestWebDir(t *testing.T) string {
	t.Helper()
	candidate := filepath.Join("..", "..", "web", "packages", "frontend", "dist")
	if st, err := os.Stat(filepath.Join(candidate, "index.html")); err == nil && !st.IsDir() {
		abs, err := filepath.Abs(candidate)
		if err == nil {
			return abs
		}
	}
	fallback := filepath.Join(t.TempDir(), "web-dist")
	writeFile(t, filepath.Join(fallback, "index.html"), []byte("<!doctype html><html><head><title>finlist</title></head><body><div id=\"app\"></div></body></html>"))
	return fallback
}

func TestEndToEndIntegration(t *testing.T) {
	requireFFmpeg(t)

	tmpDir := t.TempDir()
	moviesRoot := filepath.Join(tmpDir, "media", "movies")
	tvRoot := filepath.Join(tmpDir, "media", "tv")

	// 1. Real .mp4 movie + movie.nfo + .srt subtitle + local poster.jpg.
	mp4Dir := filepath.Join(moviesRoot, "Inception (2010)")
	mp4Path := filepath.Join(mp4Dir, "Inception.2010.mp4")
	generateTestVideo(t, mp4Path)

	movieNFO := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<movie>
  <title>Inception NFO Edition</title>
  <originaltitle>Inception</originaltitle>
  <plot>Custom NFO synopsis preserved over TMDB.</plot>
  <year>2010</year>
  <premiered>2010-07-16</premiered>
  <rating>9.0</rating>
  <mpaa>PG-13</mpaa>
  <genre>Sci-Fi</genre>
  <uniqueid type="tmdb" default="true">27205</uniqueid>
  <imdbid>tt1375666</imdbid>
</movie>`
	writeFile(t, filepath.Join(mp4Dir, "movie.nfo"), []byte(movieNFO))
	writeFile(t, filepath.Join(mp4Dir, "Inception.2010.zh.forced.srt"), []byte("1\r\n00:00:00,200 --> 00:00:01,400\r\n你好，盗梦空间\r\n"))
	writeFile(t, filepath.Join(mp4Dir, "poster.jpg"), generateTestJPEG(t, 240, 360, color.RGBA{R: 35, G: 110, B: 210, A: 255}))

	// 2. Real .webm movie.
	webmDir := filepath.Join(moviesRoot, "WebM Demo (2025)")
	webmPath := filepath.Join(webmDir, "WebM.Demo.2025.webm")
	generateTestVideo(t, webmPath)

	// 3. Real .mkv TV episode scraped via mock TMDB.
	mkvPath := filepath.Join(tvRoot, "Star Odyssey (2024)", "Season 01", "Star.Odyssey.S01E01.mkv")
	generateTestVideo(t, mkvPath)

	// 4. Mock TMDB API + image server.
	tmdbPoster := generateTestJPEG(t, 200, 300, color.RGBA{R: 60, G: 170, B: 90, A: 255})
	tmdbBackdrop := generateTestJPEG(t, 320, 180, color.RGBA{R: 180, G: 60, B: 45, A: 255})
	tmdbStill := generateTestJPEG(t, 300, 170, color.RGBA{R: 210, G: 170, B: 40, A: 255})

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/t/p/") {
			w.Header().Set("Content-Type", "image/jpeg")
			switch {
			case strings.Contains(r.URL.Path, "backdrop"):
				_, _ = w.Write(tmdbBackdrop)
			case strings.Contains(r.URL.Path, "still"):
				_, _ = w.Write(tmdbStill)
			default:
				_, _ = w.Write(tmdbPoster)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/movie/27205":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             27205,
				"title":          "TMDB Title Should Not Overwrite NFO",
				"original_title": "Inception",
				"overview":       "TMDB overview",
				"release_date":   "2010-07-15",
				"vote_average":   8.4,
				"backdrop_path":  "/inception_backdrop.jpg",
				"poster_path":    "/inception_poster.jpg",
				"genres":         []map[string]any{{"id": 878, "name": "Science Fiction"}},
				"credits": map[string]any{
					"cast": []map[string]any{{"id": 6193, "name": "Leonardo DiCaprio", "character": "Cobb"}},
					"crew": []map[string]any{{"id": 525, "name": "Christopher Nolan", "job": "Director"}},
				},
			})
		case "/3/search/movie":
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		case "/3/search/tv":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":             9901,
						"name":           "星际奥德赛",
						"original_name":  "Star Odyssey",
						"overview":       "A test sci-fi series.",
						"first_air_date": "2024-05-01",
						"poster_path":    "/show_poster.jpg",
						"backdrop_path":  "/show_backdrop.jpg",
					},
				},
			})
		case "/3/tv/9901":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             9901,
				"name":           "星际奥德赛",
				"original_name":  "Star Odyssey",
				"overview":       "A test sci-fi series.",
				"first_air_date": "2024-05-01",
				"vote_average":   8.7,
				"poster_path":    "/show_poster.jpg",
				"backdrop_path":  "/show_backdrop.jpg",
				"genres":         []map[string]any{{"id": 10765, "name": "Sci-Fi & Fantasy"}},
				"external_ids":   map[string]any{"imdb_id": "tt9901001"},
				"credits":        map[string]any{"cast": []any{}, "crew": []any{}},
			})
		case "/3/tv/9901/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            990101,
				"season_number": 1,
				"name":          "Season 1",
				"overview":      "First season.",
				"air_date":      "2024-05-01",
				"poster_path":   "/season1_poster.jpg",
				"episodes": []map[string]any{
					{
						"id":             99010101,
						"season_number":  1,
						"episode_number": 1,
						"name":           "Pilot",
						"overview":       "The voyage begins.",
						"air_date":       "2024-05-01",
						"vote_average":   8.9,
						"still_path":     "/ep1_still.jpg",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	webDir := resolveTestWebDir(t)
	cfgYAML := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  server_name: "finlist-e2e"
  data_dir: %q
  cache_dir: %q
  web_dir: %q
  log_http_compat: true
  log_level: "warn"
auth:
  username: "admin"
  password: "secret-password"
tmdb:
  api_key: "test-tmdb-key"
  language: "zh-CN"
  fallback_language: "en-US"
  base_url: %q
  image_base_url: %q
mounts:
  - name: "local-movies"
    mount_path: "/movies"
    type: "local"
    root_dir: %q
  - name: "local-tv"
    mount_path: "/tv"
    type: "local"
    root_dir: %q
libraries:
  - name: "Movies"
    type: "movies"
    paths: ["/movies"]
    scan_concurrency: 2
  - name: "TV Shows"
    type: "tvshows"
    paths: ["/tv"]
    scan_concurrency: 2
`, filepath.Join(tmpDir, "data"), filepath.Join(tmpDir, "cache"), webDir, tmdbSrv.URL+"/3", tmdbSrv.URL+"/t/p", moviesRoot, tvRoot)

	cfg, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatalf("parse test config: %v", err)
	}

	ctx := context.Background()
	app, err := buildApp(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("buildApp: %v", err)
	}
	defer func() { _ = app.Close() }()

	ts := httptest.NewServer(app.server)
	defer ts.Close()
	client := ts.Client()

	doJSON := func(method, path string, token string, body any, headers map[string]string) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, ts.URL+path, rdr)
		if err != nil {
			t.Fatalf("new request %s %s: %v", method, path, err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Client="Findroid", Device="TestDevice", DeviceId="dev-e2e-1", Version="1.0.0", Token="%s"`, token))
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body %s %s: %v", method, path, err)
		}
		return resp, raw
	}

	// Step 1: GET /System/Info/Public
	resp, raw := doJSON(http.MethodGet, "/System/Info/Public", "", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /System/Info/Public: status %d body=%s", resp.StatusCode, raw)
	}
	var sysInfo struct {
		ServerName string `json:"ServerName"`
		Version    string `json:"Version"`
		Id         string `json:"Id"`
	}
	if err := json.Unmarshal(raw, &sysInfo); err != nil {
		t.Fatalf("decode System/Info/Public: %v", err)
	}
	if sysInfo.Version != "10.11.11" || sysInfo.ServerName != "finlist-e2e" || len(sysInfo.Id) != 32 {
		t.Fatalf("unexpected System/Info/Public: %+v", sysInfo)
	}

	// Step 2: POST /Users/AuthenticateByName
	resp, raw = doJSON(http.MethodPost, "/Users/AuthenticateByName", "", map[string]string{
		"Username": "admin",
		"Pw":       "secret-password",
	}, map[string]string{
		"Authorization": `MediaBrowser Client="Findroid", Device="TestDevice", DeviceId="dev-e2e-1", Version="1.0.0"`,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("AuthenticateByName: status %d body=%s", resp.StatusCode, raw)
	}
	var authResp struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			Id   string `json:"Id"`
			Name string `json:"Name"`
		} `json:"User"`
	}
	if err := json.Unmarshal(raw, &authResp); err != nil {
		t.Fatalf("decode AuthenticateByName: %v", err)
	}
	if authResp.AccessToken == "" || len(authResp.User.Id) != 32 {
		t.Fatalf("unexpected auth response: %+v", authResp)
	}
	token := authResp.AccessToken

	// Step 3a: Trigger manual scan via default async POST /api/finlist/scan -> 202 Accepted
	resp, raw = doJSON(http.MethodPost, "/api/finlist/scan", token, nil, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /api/finlist/scan (default async): expected 202, got status %d body=%s", resp.StatusCode, raw)
	}
	var asyncScanResp struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &asyncScanResp); err != nil || asyncScanResp.Status != "started" {
		t.Fatalf("unexpected async scan response: %s (err=%v)", raw, err)
	}

	// Poll GET /api/finlist/scan/status until async scan finishes.
	type scanStatusDTO struct {
		Running      bool      `json:"running"`
		FinishedAt   time.Time `json:"finished_at"`
		ScannedFiles int       `json:"scanned_files"`
		Added        int       `json:"added"`
		Skipped      int       `json:"skipped"`
		Errors       []string  `json:"errors"`
	}
	var asyncStatus scanStatusDTO
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		stResp, stRaw := doJSON(http.MethodGet, "/api/finlist/scan/status", token, nil, nil)
		if stResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/finlist/scan/status: status %d body=%s", stResp.StatusCode, stRaw)
		}
		if err := json.Unmarshal(stRaw, &asyncStatus); err != nil {
			t.Fatalf("decode scan status: %v", err)
		}
		if !asyncStatus.Running && !asyncStatus.FinishedAt.IsZero() {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if asyncStatus.Running || asyncStatus.FinishedAt.IsZero() || asyncStatus.ScannedFiles != 3 || asyncStatus.Added != 3 || len(asyncStatus.Errors) != 0 {
		t.Fatalf("unexpected async scan summary: %+v", asyncStatus)
	}

	// Step 3b: Trigger explicit synchronous incremental rescan via POST /api/finlist/scan?sync=true -> 200 OK
	resp, raw = doJSON(http.MethodPost, "/api/finlist/scan?sync=true", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/finlist/scan?sync=true: expected 200, got status %d body=%s", resp.StatusCode, raw)
	}
	var syncScanResp struct {
		Status string        `json:"status"`
		Scan   scanStatusDTO `json:"scan"`
	}
	if err := json.Unmarshal(raw, &syncScanResp); err != nil {
		t.Fatalf("decode sync scan response: %v", err)
	}
	if syncScanResp.Status != "completed" || syncScanResp.Scan.ScannedFiles != 3 || syncScanResp.Scan.Skipped != 3 || syncScanResp.Scan.Added != 0 || len(syncScanResp.Scan.Errors) != 0 {
		t.Fatalf("unexpected sync scan summary: %+v (raw=%s)", syncScanResp, raw)
	}

	// Step 4: GET /UserViews
	resp, raw = doJSON(http.MethodGet, "/UserViews", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /UserViews: status %d body=%s", resp.StatusCode, raw)
	}
	var viewsResp struct {
		Items []struct {
			Id             string `json:"Id"`
			Name           string `json:"Name"`
			CollectionType string `json:"CollectionType"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(raw, &viewsResp); err != nil {
		t.Fatalf("decode UserViews: %v", err)
	}
	if len(viewsResp.Items) != 2 {
		t.Fatalf("expected 2 libraries in UserViews, got %d: %s", len(viewsResp.Items), raw)
	}

	// Step 5: GET /Items/Latest (must be bare JSON array)
	resp, raw = doJSON(http.MethodGet, "/Items/Latest", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Items/Latest: status %d body=%s", resp.StatusCode, raw)
	}
	var latestItems []struct {
		Id   string `json:"Id"`
		Name string `json:"Name"`
		Type string `json:"Type"`
	}
	if err := json.Unmarshal(raw, &latestItems); err != nil {
		t.Fatalf("decode /Items/Latest as bare array: %v (raw=%s)", err, raw)
	}
	if len(latestItems) == 0 {
		t.Fatalf("expected non-empty /Items/Latest")
	}

	// Step 6: GET /Items (movies + series)
	resp, raw = doJSON(http.MethodGet, "/Items?Recursive=true&IncludeItemTypes=Movie,Series", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Items: status %d body=%s", resp.StatusCode, raw)
	}
	var itemsResp struct {
		Items []struct {
			Id        string            `json:"Id"`
			Name      string            `json:"Name"`
			Type      string            `json:"Type"`
			ImageTags map[string]string `json:"ImageTags"`
		} `json:"Items"`
		TotalRecordCount int `json:"TotalRecordCount"`
	}
	if err := json.Unmarshal(raw, &itemsResp); err != nil {
		t.Fatalf("decode /Items: %v", err)
	}

	var movieID, webmID, seriesID string
	for _, it := range itemsResp.Items {
		switch {
		case it.Type == "Movie" && it.Name == "Inception NFO Edition":
			movieID = it.Id
		case it.Type == "Movie" && strings.Contains(it.Name, "WebM Demo"):
			webmID = it.Id
		case it.Type == "Series":
			seriesID = it.Id
		}
	}
	if movieID == "" {
		t.Fatalf("expected NFO-titled movie 'Inception NFO Edition' in /Items: %+v", itemsResp.Items)
	}
	if webmID == "" {
		t.Fatalf("expected WebM Demo movie in /Items: %+v", itemsResp.Items)
	}
	if seriesID == "" {
		t.Fatalf("expected TV Series in /Items: %+v", itemsResp.Items)
	}

	// Step 7: GET /Shows/{seriesId}/Seasons
	resp, raw = doJSON(http.MethodGet, "/Shows/"+seriesID+"/Seasons", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Shows/{id}/Seasons: status %d body=%s", resp.StatusCode, raw)
	}
	var seasonsResp struct {
		Items []struct {
			Id          string `json:"Id"`
			IndexNumber int    `json:"IndexNumber"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(raw, &seasonsResp); err != nil {
		t.Fatalf("decode Seasons: %v", err)
	}
	if len(seasonsResp.Items) != 1 || seasonsResp.Items[0].IndexNumber != 1 {
		t.Fatalf("expected 1 season with IndexNumber=1, got %+v", seasonsResp.Items)
	}

	// Step 8: GET /Shows/{seriesId}/Episodes
	resp, raw = doJSON(http.MethodGet, "/Shows/"+seriesID+"/Episodes", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Shows/{id}/Episodes: status %d body=%s", resp.StatusCode, raw)
	}
	var episodesResp struct {
		Items []struct {
			Id                string `json:"Id"`
			Name              string `json:"Name"`
			ParentIndexNumber int    `json:"ParentIndexNumber"`
			IndexNumber       int    `json:"IndexNumber"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(raw, &episodesResp); err != nil {
		t.Fatalf("decode Episodes: %v", err)
	}
	if len(episodesResp.Items) != 1 || episodesResp.Items[0].ParentIndexNumber != 1 || episodesResp.Items[0].IndexNumber != 1 {
		t.Fatalf("expected S01E01 episode, got %+v", episodesResp.Items)
	}
	episodeID := episodesResp.Items[0].Id

	// Step 9: GET /Items/{id}/PlaybackInfo (movie + episode + webm)
	resp, raw = doJSON(http.MethodGet, "/Items/"+movieID+"/PlaybackInfo", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET movie PlaybackInfo: status %d body=%s", resp.StatusCode, raw)
	}
	var pbResp struct {
		MediaSources []struct {
			Id                   string `json:"Id"`
			Container            string `json:"Container"`
			SupportsDirectPlay   bool   `json:"SupportsDirectPlay"`
			SupportsDirectStream bool   `json:"SupportsDirectStream"`
			SupportsTranscoding  bool   `json:"SupportsTranscoding"`
			MediaStreams         []struct {
				Type           string `json:"Type"`
				Index          int    `json:"Index"`
				Codec          string `json:"Codec"`
				IsExternal     bool   `json:"IsExternal"`
				DeliveryMethod string `json:"DeliveryMethod"`
				DeliveryUrl    string `json:"DeliveryUrl"`
			} `json:"MediaStreams"`
		} `json:"MediaSources"`
	}
	if err := json.Unmarshal(raw, &pbResp); err != nil {
		t.Fatalf("decode movie PlaybackInfo: %v", err)
	}
	if len(pbResp.MediaSources) != 1 {
		t.Fatalf("expected 1 MediaSource, got %d", len(pbResp.MediaSources))
	}
	ms := pbResp.MediaSources[0]
	if !ms.SupportsDirectPlay || !ms.SupportsDirectStream || ms.SupportsTranscoding {
		t.Fatalf("expected pure direct play flags, got %+v", ms)
	}
	var subDeliveryURL string
	for _, st := range ms.MediaStreams {
		if st.Type == "Subtitle" && st.IsExternal {
			subDeliveryURL = st.DeliveryUrl
			break
		}
	}
	if subDeliveryURL == "" || !strings.HasSuffix(subDeliveryURL, ".vtt") {
		t.Fatalf("expected external .vtt subtitle DeliveryUrl, got %q (streams=%+v)", subDeliveryURL, ms.MediaStreams)
	}

	// Step 10: GET /Videos/{episodeId}/stream.mkv with Range: bytes=0-63 -> 206 Partial Content
	resp, raw = doJSON(http.MethodGet, "/Videos/"+episodeID+"/stream.mkv", token, nil, map[string]string{
		"Range": "bytes=0-63",
	})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("GET stream.mkv Range: expected 206, got %d", resp.StatusCode)
	}
	if len(raw) != 64 {
		t.Fatalf("GET stream.mkv Range: expected 64 bytes, got %d", len(raw))
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes 0-63/") {
		t.Fatalf("unexpected Content-Range header: %q", resp.Header.Get("Content-Range"))
	}
	// Verify WebM streaming as well.
	resp, raw = doJSON(http.MethodGet, "/Videos/"+webmID+"/stream.webm", token, nil, map[string]string{
		"Range": "bytes=0-31",
	})
	if resp.StatusCode != http.StatusPartialContent || len(raw) != 32 {
		t.Fatalf("GET stream.webm Range: status=%d len=%d", resp.StatusCode, len(raw))
	}

	// Step 11: GET /Videos/.../Subtitles/.../Stream.vtt (SRT -> VTT conversion, unauthenticated)
	resp, raw = doJSON(http.MethodGet, subDeliveryURL, "", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET subtitle %s: status %d body=%s", subDeliveryURL, resp.StatusCode, raw)
	}
	vttText := string(raw)
	if !strings.HasPrefix(vttText, "WEBVTT") || !strings.Contains(vttText, "00:00:00.200 --> 00:00:01.400") || !strings.Contains(vttText, "你好，盗梦空间") {
		t.Fatalf("unexpected WebVTT subtitle output:\n%s", vttText)
	}

	// Step 12: GET /Items/{movieId}/Images/Primary (unauthenticated + resize)
	resp, raw = doJSON(http.MethodGet, "/Items/"+movieID+"/Images/Primary?maxWidth=100", "", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Images/Primary: status %d", resp.StatusCode)
	}
	if len(raw) == 0 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "image/") {
		t.Fatalf("unexpected image response: ct=%q len=%d", resp.Header.Get("Content-Type"), len(raw))
	}

	// Step 13: POST /Sessions/Playing/Progress -> GET /UserItems/Resume
	const progressTicks int64 = 5_000_000 // 0.5s (well inside 1.5s video so not marked played)
	resp, raw = doJSON(http.MethodPost, "/Sessions/Playing/Progress", token, map[string]any{
		"ItemId":        movieID,
		"PositionTicks": progressTicks,
		"IsPaused":      false,
	}, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /Sessions/Playing/Progress: status %d body=%s", resp.StatusCode, raw)
	}

	resp, raw = doJSON(http.MethodGet, "/UserItems/Resume", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /UserItems/Resume: status %d body=%s", resp.StatusCode, raw)
	}
	var resumeResp struct {
		Items []struct {
			Id       string `json:"Id"`
			UserData struct {
				PlaybackPositionTicks int64 `json:"PlaybackPositionTicks"`
			} `json:"UserData"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(raw, &resumeResp); err != nil {
		t.Fatalf("decode /UserItems/Resume: %v", err)
	}
	if len(resumeResp.Items) != 1 || resumeResp.Items[0].Id != movieID || resumeResp.Items[0].UserData.PlaybackPositionTicks != progressTicks {
		t.Fatalf("unexpected /UserItems/Resume: %+v", resumeResp.Items)
	}

	// Step 14: SPA GET / serves index.html
	resp, raw = doJSON(http.MethodGet, "/", "", nil, map[string]string{
		"Accept": "text/html",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / SPA: status %d", resp.StatusCode)
	}
	if !strings.Contains(strings.ToLower(string(raw)), "<html") {
		t.Fatalf("GET / did not return HTML index.html: %q", string(raw[:min(len(raw), 200)]))
	}
}

func TestUnixSocketListener(t *testing.T) {
	tmpDir := t.TempDir()
	sockDir, err := os.MkdirTemp("", "fls-*")
	if err != nil {
		t.Fatalf("mkdirtemp sock: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "finlist.sock")

	// Pre-create a stale file to verify listenAddress removes it before binding.
	writeFile(t, sockPath, []byte("stale"))

	cfgYAML := fmt.Sprintf(`
server:
  listen: "unix://%s"
  server_name: "finlist-unix"
  data_dir: %q
  cache_dir: %q
  log_level: "error"
auth:
  username: "admin"
  password: "pw"
`, sockPath, filepath.Join(tmpDir, "data"), filepath.Join(tmpDir, "cache"))

	cfg, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- serveWithContext(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	unixClient := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}

	var pingBody string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case serveErr := <-errCh:
			t.Fatalf("serveWithContext exited before ready: %v", serveErr)
		default:
		}
		resp, err := unixClient.Get("http://unix/System/Ping")
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				pingBody = strings.TrimSpace(string(b))
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pingBody != `"finlist-unix"` {
		t.Fatalf("expected configured server name ping over unix socket, got %q", pingBody)
	}

	// Verify 0660 permissions on Unix socket.
	fi, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat unix socket: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o660 {
		t.Fatalf("expected unix socket mode 0660, got %04o", perm)
	}

	// Trigger graceful shutdown and verify socket file cleanup.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("serveWithContext returned error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for unix socket server shutdown")
	}

	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected unix socket %s to be removed on shutdown, err=%v", sockPath, err)
	}
}

func TestCLIScanVersionAndExampleConfig(t *testing.T) {
	// 1. version subcommand
	var out, errOut bytes.Buffer
	if err := run([]string{"version"}, &out, &errOut); err != nil {
		t.Fatalf("run version: %v", err)
	}
	if !strings.Contains(out.String(), "finlist version=") {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	// 2. config.example.yaml validates cleanly with only static OAuth env vars (no refresh_token)
	t.Setenv("FINLIST_PASSWORD", "test-pass")
	t.Setenv("TMDB_API_KEY", "test-tmdb")
	t.Setenv("ONEDRIVE_CLIENT_ID", "od-cid")
	t.Setenv("ONEDRIVE_CLIENT_SECRET", "")
	t.Setenv("GDRIVE_CLIENT_ID", "gd-cid")
	t.Setenv("GDRIVE_CLIENT_SECRET", "gd-sec")

	examplePath := filepath.Join("..", "..", "config.example.yaml")
	exampleCfg, err := config.Load(examplePath)
	if err != nil {
		t.Fatalf("load config.example.yaml: %v", err)
	}
	if len(exampleCfg.Mounts) < 5 || len(exampleCfg.Libraries) != 2 {
		t.Fatalf("unexpected example config mounts=%d libraries=%d", len(exampleCfg.Mounts), len(exampleCfg.Libraries))
	}
	found189PC := false
	for _, m := range exampleCfg.Mounts {
		if m.Type == "189pc" {
			found189PC = true
		}
		if (m.Type == "onedrive" || m.Type == "gdrive" || m.Type == "189pc") && m.RefreshToken != "" {
			t.Fatalf("expected config.example.yaml mount %q to omit refresh_token, got %q", m.Name, m.RefreshToken)
		}
	}
	if !found189PC {
		t.Fatalf("expected config.example.yaml to include a 189pc mount")
	}

	// 3. scan subcommand (all + targeted library by name)
	requireFFmpeg(t)
	tmpDir := t.TempDir()
	moviesRoot := filepath.Join(tmpDir, "movies")
	generateTestVideo(t, filepath.Join(moviesRoot, "Sample (2024)", "Sample.2024.mp4"))

	cfgPath := filepath.Join(tmpDir, "config.yaml")
	cfgYAML := fmt.Sprintf(`
server:
  data_dir: %q
  cache_dir: %q
  log_level: "error"
auth:
  username: "admin"
  password: "pw"
mounts:
  - name: "local-movies"
    mount_path: "/movies"
    type: "local"
    root_dir: %q
libraries:
  - name: "Movies"
    type: "movies"
    paths: ["/movies"]
    scan_concurrency: 2
`, filepath.Join(tmpDir, "data"), filepath.Join(tmpDir, "cache"), moviesRoot)
	writeFile(t, cfgPath, []byte(cfgYAML))

	out.Reset()
	errOut.Reset()
	if err := run([]string{"scan", "-config", cfgPath, "-library", "Movies"}, &out, &errOut); err != nil {
		t.Fatalf("run scan: %v (stderr=%s)", err, errOut.String())
	}
	summary := out.String()
	if !strings.Contains(summary, "ScannedFiles: 1") || !strings.Contains(summary, "Added:        1") {
		t.Fatalf("unexpected scan CLI output:\n%s", summary)
	}
}

func TestAuthInteractiveTCPAndUnixSocket(t *testing.T) {
	// Mock Microsoft OAuth + Graph API for OneDrive.
	odSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/common/oauth2/v2.0/devicecode":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.FormValue("client_id") != "od-test-client" {
				http.Error(w, "unexpected client_id", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-code-123",
				"user_code":        "ABCD-1234",
				"verification_uri": "https://microsoft.com/devicelogin",
				"expires_in":       60,
				"interval":         1,
				"message":          "Visit https://microsoft.com/devicelogin and enter ABCD-1234",
			})
		case "/common/oauth2/v2.0/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			switch r.FormValue("grant_type") {
			case "urn:ietf:params:oauth:grant-type:device_code":
				if r.FormValue("device_code") != "dev-code-123" {
					http.Error(w, "bad device_code", http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token_type":    "Bearer",
					"access_token":  "od-live-access-token",
					"refresh_token": "od-live-refresh-token",
					"expires_in":    3600,
				})
			case "refresh_token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token_type":    "Bearer",
					"access_token":  "od-refreshed-access-token",
					"refresh_token": "od-refreshed-refresh-token",
					"expires_in":    3600,
				})
			default:
				http.Error(w, "unsupported grant_type", http.StatusBadRequest)
			}
		case "/v1.0/me/drive/root:/Media:/children", "/v1.0/me/drive/root/children":
			if r.Header.Get("Authorization") != "Bearer od-live-access-token" &&
				r.Header.Get("Authorization") != "Bearer od-refreshed-access-token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":                   "od-item-1",
						"name":                 "OneDriveMovie.mp4",
						"size":                 1024,
						"lastModifiedDateTime": "2026-01-01T00:00:00Z",
						"eTag":                 "etag-od-1",
						"file":                 map[string]any{"mimeType": "video/mp4"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer odSrv.Close()

	// Mock Google OAuth token endpoint + Drive v3 API.
	var gdMu sync.Mutex
	var lastGDExchangeCode, lastGDExchangeRedirect, lastGDExchangeSecret string
	gdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth2/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.FormValue("grant_type") == "authorization_code" {
				gdMu.Lock()
				lastGDExchangeCode = r.FormValue("code")
				lastGDExchangeRedirect = r.FormValue("redirect_uri")
				lastGDExchangeSecret = r.FormValue("client_secret")
				gdMu.Unlock()
				if r.FormValue("client_id") != "gd-test-client" || r.FormValue("client_secret") != "gd-top-secret" {
					http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token_type":    "Bearer",
					"access_token":  "gd-live-access-token",
					"refresh_token": "gd-live-refresh-token",
					"expires_in":    3600,
				})
				return
			}
			if r.FormValue("grant_type") == "refresh_token" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token_type":   "Bearer",
					"access_token": "gd-live-access-token",
					"expires_in":   3600,
				})
				return
			}
			http.Error(w, "unsupported grant_type", http.StatusBadRequest)
		case "/drive/v3/files":
			if r.Header.Get("Authorization") != "Bearer gd-live-access-token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{
						"id":           "gd-file-1",
						"name":         "GDriveShow.mkv",
						"mimeType":     "video/x-matroska",
						"size":         "2048",
						"modifiedTime": "2026-01-02T00:00:00Z",
						"md5Checksum":  "deadbeef",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gdSrv.Close()

	vfsOpts := []vfs.Option{
		vfs.WithOneDriveOptions(
			vfs.WithOneDriveEndpoints(odSrv.URL, odSrv.URL),
			vfs.WithOneDriveHTTPClient(odSrv.Client()),
		),
		vfs.WithGDriveOptions(
			vfs.WithGDriveEndpoints(gdSrv.URL+"/oauth2/token", gdSrv.URL+"/drive/v3"),
			vfs.WithGDriveHTTPClient(gdSrv.Client()),
		),
	}

	t.Run("TCP_InteractiveOneDriveAndDesktopGDrive", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfgYAML := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  server_name: "finlist-auth-tcp"
  data_dir: %q
  cache_dir: %q
  log_level: "error"
auth:
  username: "admin"
  password: "secret-password"
mounts:
  - name: "onedrive-personal"
    mount_path: "/od"
    type: "onedrive"
    region: "global"
    client_id: "od-test-client"
    root_path: "/Media"
  - name: "gdrive-main"
    mount_path: "/gd"
    type: "gdrive"
    client_id: "gd-test-client"
    client_secret: "gd-top-secret"
    root_folder_id: "root"
`, filepath.Join(tmpDir, "data"), filepath.Join(tmpDir, "cache"))

		cfg, err := config.Parse([]byte(cfgYAML))
		if err != nil {
			t.Fatalf("parse config without refresh_token: %v", err)
		}

		ctx := context.Background()
		app, err := buildAppWithVFSOptions(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), vfsOpts...)
		if err != nil {
			t.Fatalf("buildAppWithVFSOptions: %v", err)
		}
		defer func() { _ = app.Close() }()

		// Both mounts start cleanly in unauthorized state.
		if _, err := app.vfs.List(ctx, "/od"); !errors.Is(err, vfs.ErrNotAuthenticated) {
			t.Fatalf("expected ErrNotAuthenticated on /od before auth, got %v", err)
		}
		if _, err := app.vfs.List(ctx, "/gd"); !errors.Is(err, vfs.ErrNotAuthenticated) {
			t.Fatalf("expected ErrNotAuthenticated on /gd before auth, got %v", err)
		}

		ts := httptest.NewServer(app.server)
		defer ts.Close()

		// 1. Interactive menu + username/password login -> pick mount 2 (sorted: gdrive-main=1, onedrive-personal=2).
		var stdout, stderr bytes.Buffer
		stdin := strings.NewReader("admin\nsecret-password\nonedrive-personal\n")
		err = runAuthWithHooks(
			[]string{"--server", ts.URL},
			stdin,
			&stdout,
			&stderr,
			authHooks{
				oneDriveOAuthBaseURL: odSrv.URL,
				oneDriveHTTPClient:   odSrv.Client(),
				disableBrowserOpen:   true,
			},
		)
		if err != nil {
			t.Fatalf("interactive onedrive auth over TCP failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		outStr := stdout.String()
		if !strings.Contains(outStr, "[needs auth]") || !strings.Contains(outStr, "ABCD-1234") || !strings.Contains(outStr, `Success: mount "onedrive-personal"`) {
			t.Fatalf("unexpected interactive OneDrive stdout:\n%s", outStr)
		}
		if strings.Contains(outStr, "od-live-refresh-token") || strings.Contains(outStr, "od-live-access-token") {
			t.Fatalf("CLI output must not print raw OAuth tokens:\n%s", outStr)
		}

		// Hot activation check: /od lists files immediately without restart!
		odObjs, err := app.vfs.List(ctx, "/od")
		if err != nil {
			t.Fatalf("expected /od to be hot-activated, got err=%v", err)
		}
		if len(odObjs) != 1 || odObjs[0].Name != "OneDriveMovie.mp4" {
			t.Fatalf("unexpected /od listing after auth: %+v", odObjs)
		}

		// 2. Desktop local callback flow for Google Drive using --mount and existing --token.
		apiClient, err := newFinlistAPIClient(ts.URL)
		if err != nil {
			t.Fatalf("newFinlistAPIClient: %v", err)
		}
		existingToken, err := apiClient.authenticate(ctx, "admin", "secret-password")
		if err != nil {
			t.Fatalf("pre-authenticate admin token: %v", err)
		}

		stdout.Reset()
		stderr.Reset()
		callbackErrCh := make(chan error, 1)
		err = runAuthWithHooks(
			[]string{"--server", ts.URL, "--mount", "gdrive-main", "--token", existingToken},
			strings.NewReader("\n"), // accept default [Y/n] auto-config desktop callback mode
			&stdout,
			&stderr,
			authHooks{
				callbackPort:       -1, // ephemeral localhost port to avoid conflicts
				disableBrowserOpen: true,
				onGDriveAuthURL: func(authURL string) {
					go func() {
						u, parseErr := url.Parse(authURL)
						if parseErr != nil {
							callbackErrCh <- parseErr
							return
						}
						q := u.Query()
						cbURL := q.Get("redirect_uri") + "?code=desktop-gd-code&state=" + url.QueryEscape(q.Get("state"))
						resp, getErr := http.Get(cbURL)
						if getErr != nil {
							callbackErrCh <- getErr
							return
						}
						_ = resp.Body.Close()
						if resp.StatusCode != http.StatusOK {
							callbackErrCh <- fmt.Errorf("callback status %d", resp.StatusCode)
							return
						}
						callbackErrCh <- nil
					}()
				},
			},
		)
		if err != nil {
			t.Fatalf("desktop gdrive auth over TCP failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		if cbErr := <-callbackErrCh; cbErr != nil {
			t.Fatalf("simulated browser callback failed: %v", cbErr)
		}
		gdMu.Lock()
		gotCode, gotSecret, gotRedirect := lastGDExchangeCode, lastGDExchangeSecret, lastGDExchangeRedirect
		gdMu.Unlock()
		if gotCode != "desktop-gd-code" || gotSecret != "gd-top-secret" || !strings.HasPrefix(gotRedirect, "http://127.0.0.1:") {
			t.Fatalf("unexpected server-side GDrive code exchange: code=%q secret=%q redirect=%q", gotCode, gotSecret, gotRedirect)
		}

		// Hot activation check: /gd lists files immediately without restart!
		gdObjs, err := app.vfs.List(ctx, "/gd")
		if err != nil {
			t.Fatalf("expected /gd to be hot-activated, got err=%v", err)
		}
		if len(gdObjs) != 1 || gdObjs[0].Name != "GDriveShow.mkv" {
			t.Fatalf("unexpected /gd listing after auth: %+v", gdObjs)
		}

		// Verify existing --token was NOT logged out by the wizard.
		apiClient.token = existingToken
		mountsAfter, err := apiClient.listMounts(ctx)
		if err != nil {
			t.Fatalf("existing --token should remain valid after wizard: %v", err)
		}
		for _, m := range mountsAfter {
			if (m.Type == "onedrive" || m.Type == "gdrive") && (!m.Authorized || m.NeedsAuth) {
				t.Fatalf("expected mount %q to be authorized, got %+v", m.Name, m)
			}
		}
	})

	t.Run("UnixSocket_ConfigHintsAndHeadlessGDrive", func(t *testing.T) {
		tmpDir := t.TempDir()
		sockDir, err := os.MkdirTemp("", "fls-*")
		if err != nil {
			t.Fatalf("mkdirtemp sock: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "finlist.sock")
		cfgPath := filepath.Join(tmpDir, "config.yaml")

		// Write config with ${ENV_VAR} placeholders for mount secrets (NixOS sops-nix style).
		cfgYAML := fmt.Sprintf(`
server:
  listen: "unix://%s"
  server_name: "finlist-auth-unix"
  data_dir: %q
  cache_dir: %q
  log_level: "error"
auth:
  username: "opsadmin"
  password: "${TEST_UNIX_PW}"
mounts:
  - name: "gdrive-nix"
    mount_path: "/gd"
    type: "gdrive"
    client_id: "${TEST_UNIX_GD_CID}"
    client_secret: "${TEST_UNIX_GD_SEC}"
    root_folder_id: "root"
`, sockPath, filepath.Join(tmpDir, "data"), filepath.Join(tmpDir, "cache"))
		writeFile(t, cfgPath, []byte(cfgYAML))

		// Load full config with secrets for the running server process.
		t.Setenv("TEST_UNIX_PW", "ops-secret-pw")
		t.Setenv("TEST_UNIX_GD_CID", "gd-test-client")
		t.Setenv("TEST_UNIX_GD_SEC", "gd-top-secret")
		serverCfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatalf("load server config: %v", err)
		}

		// Clear secret env vars to verify `finlist auth -config` works from an unprivileged shell without EnvironmentFile!
		t.Setenv("TEST_UNIX_PW", "")
		t.Setenv("TEST_UNIX_GD_CID", "")
		t.Setenv("TEST_UNIX_GD_SEC", "")

		srvCtx, cancelSrv := context.WithCancel(context.Background())
		defer cancelSrv()
		srvErrCh := make(chan error, 1)
		go func() {
			srvErrCh <- serveWithVFSOptions(srvCtx, serverCfg, slog.New(slog.NewTextHandler(io.Discard, nil)), vfsOpts...)
		}()

		// Wait until Unix socket accepts connections.
		unixAPI, err := newFinlistAPIClient("unix://" + sockPath)
		if err != nil {
			t.Fatalf("newFinlistAPIClient unix: %v", err)
		}
		deadline := time.Now().Add(30 * time.Second)
		ready := false
		for time.Now().Before(deadline) {
			select {
			case serveErr := <-srvErrCh:
				t.Fatalf("unix socket server exited before ready: %v", serveErr)
			default:
			}
			resp, pingErr := unixAPI.httpClient.Get(unixAPI.baseURL + "/System/Ping")
			if pingErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					ready = true
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !ready {
			t.Fatalf("unix socket server did not become ready at %s", sockPath)
		}

		// Pipe password, menu selection "1", and dynamically pasted redirect URL with real state.
		pipeR, pipeW := io.Pipe()
		t.Cleanup(func() {
			_ = pipeR.Close()
			_ = pipeW.Close()
		})
		go func() {
			_, _ = io.WriteString(pipeW, "ops-secret-pw\n1\n")
		}()

		var stdout, stderr bytes.Buffer
		err = runAuthWithHooks(
			[]string{"-config", cfgPath, "--headless"},
			pipeR,
			&stdout,
			&stderr,
			authHooks{
				disableBrowserOpen: true,
				onGDriveAuthURL: func(authURL string) {
					go func() {
						u, _ := url.Parse(authURL)
						st := u.Query().Get("state")
						pasted := fmt.Sprintf("%s?code=headless-unix-code&state=%s\n", defaultHeadlessGDriveRedirectURI, url.QueryEscape(st))
						_, _ = io.WriteString(pipeW, pasted)
						_ = pipeW.Close()
					}()
				},
			},
		)
		if err != nil {
			t.Fatalf("headless gdrive auth over unix socket failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		gdMu.Lock()
		gotCode, gotRedirect, gotSecret := lastGDExchangeCode, lastGDExchangeRedirect, lastGDExchangeSecret
		gdMu.Unlock()
		if gotCode != "headless-unix-code" || gotRedirect != defaultHeadlessGDriveRedirectURI || gotSecret != "gd-top-secret" {
			t.Fatalf("unexpected headless exchange: code=%q redirect=%q secret=%q", gotCode, gotRedirect, gotSecret)
		}

		// Verify GET /api/finlist/mounts over Unix socket shows authorized=true and leaks zero secrets.
		tok, err := unixAPI.authenticate(context.Background(), "opsadmin", "ops-secret-pw")
		if err != nil {
			t.Fatalf("unix authenticate: %v", err)
		}
		req, _ := http.NewRequest(http.MethodGet, unixAPI.baseURL+"/api/finlist/mounts", nil)
		req.Header.Set("X-Emby-Token", tok)
		resp, err := unixAPI.httpClient.Do(req)
		if err != nil {
			t.Fatalf("GET /api/finlist/mounts over unix: %v", err)
		}
		rawMounts, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/finlist/mounts status=%d body=%s", resp.StatusCode, rawMounts)
		}
		if strings.Contains(string(rawMounts), "gd-top-secret") || strings.Contains(string(rawMounts), "gd-live-refresh-token") || strings.Contains(string(rawMounts), "gd-live-access-token") {
			t.Fatalf("GET /api/finlist/mounts leaked secret material: %s", rawMounts)
		}
		var parsed finlistMountsResponse
		if err := json.Unmarshal(rawMounts, &parsed); err != nil {
			t.Fatalf("decode mounts: %v", err)
		}
		if len(parsed.Mounts) != 1 || parsed.Mounts[0].Name != "gdrive-nix" || !parsed.Mounts[0].Authorized || parsed.Mounts[0].NeedsAuth {
			t.Fatalf("unexpected mount status after headless unix auth: %+v", parsed.Mounts)
		}

		cancelSrv()
		select {
		case err := <-srvErrCh:
			if err != nil {
				t.Fatalf("unix server shutdown error: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("timed out waiting for unix server shutdown")
		}
	})
}

func TestAuthInteractive189PC(t *testing.T) {
	var qrMu sync.Mutex
	qrPollCount := 0

	c189Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/portal/unifyLoginForPC.action":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<script>var lt = "lt-e2e-189", paramId = "param-e2e-189", reqId = "req-e2e-189";</script>`)

		case "/api/logbox/oauth2/getUUID.do":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uuid":       "qr-scan-uuid-189",
				"encodeuuid": "enc-uuid-189",
				"encryuuid":  "cry-uuid-189",
			})

		case "/api/logbox/oauth2/qrcodeLoginState.do":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			qrMu.Lock()
			qrPollCount++
			step := qrPollCount
			qrMu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			switch step {
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]any{"status": -106, "msg": "waiting"})
			case 2:
				_ = json.NewEncoder(w).Encode(map[string]any{"status": -11002, "msg": "scanned"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status":      0,
					"redirectUrl": "https://m.cloud.189.cn/callback?ticket=qr-ok-189",
				})
			}

		case "/api/oauth2/refreshToken.do":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.FormValue("refreshToken") != "pasted-189-refresh-token" {
				http.Error(w, `{"res_code":401,"res_message":"invalid refreshToken"}`, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"res_code":     0,
				"accessToken":  "refreshed-family-access-token",
				"refreshToken": "rotated-family-refresh-token",
				"expiresIn":    7200,
			})

		case "/getSessionForPC.action":
			w.Header().Set("Content-Type", "application/json")
			q := r.URL.Query()
			if q.Get("redirectURL") == "https://m.cloud.189.cn/callback?ticket=qr-ok-189" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"res_code":            0,
					"loginName":           "13800138000",
					"accessToken":         "qr-189-access-token",
					"refreshToken":        "qr-189-refresh-token",
					"expiresIn":           7200,
					"sessionKey":          "sk-qr-189",
					"sessionSecret":       "sec-qr-189-secret",
					"familySessionKey":    "fsk-qr-189",
					"familySessionSecret": "fsec-qr-189-secret",
				})
				return
			}
			switch q.Get("accessToken") {
			case "qr-189-access-token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"res_code":            0,
					"loginName":           "13800138000",
					"sessionKey":          "sk-qr-189",
					"sessionSecret":       "sec-qr-189-secret",
					"familySessionKey":    "fsk-qr-189",
					"familySessionSecret": "fsec-qr-189-secret",
				})
			case "refreshed-family-access-token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"res_code":            0,
					"loginName":           "13800138000",
					"sessionKey":          "sk-fam-189",
					"sessionSecret":       "sec-fam-189-secret",
					"familySessionKey":    "fsk-fam-189",
					"familySessionSecret": "fsec-fam-189-secret",
				})
			default:
				http.Error(w, `{"res_code":401,"res_message":"invalid accessToken"}`, http.StatusUnauthorized)
			}

		case "/listFiles.action":
			if r.Header.Get("SessionKey") != "sk-qr-189" || r.Header.Get("Signature") == "" {
				http.Error(w, `{"errorCode":"InvalidSessionKey","errorMsg":"bad session"}`, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"fileListAO": map[string]any{
					"count":      1,
					"folderList": []any{},
					"fileList": []map[string]any{
						{
							"id":         18901,
							"name":       "TianyiMovie.mp4",
							"size":       4096,
							"md5":        "md5-tianyi-1",
							"lastOpTime": "2026-02-01 10:00:00",
						},
					},
				},
			})

		case "/family/manage/getFamilyList.action":
			if r.Header.Get("SessionKey") != "fsk-fam-189" || r.Header.Get("Signature") == "" {
				http.Error(w, `{"errorCode":"InvalidSessionKey","errorMsg":"bad family session"}`, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"familyInfoResp": []map[string]any{
					{"familyId": 9001, "remarkName": "MyFamily"},
				},
			})

		case "/family/file/listFiles.action":
			if r.Header.Get("SessionKey") != "fsk-fam-189" || r.Header.Get("Signature") == "" || r.URL.Query().Get("familyId") != "9001" {
				http.Error(w, `{"errorCode":"InvalidSessionKey","errorMsg":"bad family list"}`, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"fileListAO": map[string]any{
					"count":      1,
					"folderList": []any{},
					"fileList": []map[string]any{
						{
							"id":         18902,
							"name":       "FamilyEpisode.mkv",
							"size":       8192,
							"md5":        "md5-family-1",
							"lastOpTime": "2026-02-02 11:00:00",
						},
					},
				},
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer c189Srv.Close()

	tmpDir := t.TempDir()
	cfgYAML := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  server_name: "finlist-189pc-auth"
  data_dir: %q
  cache_dir: %q
  log_level: "error"
auth:
  username: "admin"
  password: "secret-password"
mounts:
  - name: "c189-personal"
    mount_path: "/189"
    type: "189pc"
    cloud_type: "personal"
  - name: "c189-family"
    mount_path: "/189-family"
    type: "189pc"
    cloud_type: "family"
`, filepath.Join(tmpDir, "data"), filepath.Join(tmpDir, "cache"))

	cfg, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatalf("parse 189pc config without refresh_token: %v", err)
	}

	ctx := context.Background()
	app, err := buildAppWithVFSOptions(
		ctx,
		cfg,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		vfs.WithCloud189Options(
			vfs.WithCloud189Endpoints(c189Srv.URL, c189Srv.URL),
			vfs.WithCloud189WebBaseURL(c189Srv.URL),
			vfs.WithCloud189HTTPClient(c189Srv.Client()),
		),
	)
	if err != nil {
		t.Fatalf("buildAppWithVFSOptions: %v", err)
	}
	defer func() { _ = app.Close() }()

	// Both 189pc mounts boot cleanly in unauthorized state.
	if _, err := app.vfs.List(ctx, "/189"); !errors.Is(err, vfs.ErrNotAuthenticated) {
		t.Fatalf("expected ErrNotAuthenticated on /189 before auth, got %v", err)
	}
	if _, err := app.vfs.List(ctx, "/189-family"); !errors.Is(err, vfs.ErrNotAuthenticated) {
		t.Fatalf("expected ErrNotAuthenticated on /189-family before auth, got %v", err)
	}

	ts := httptest.NewServer(app.server)
	defer ts.Close()

	// 1. Interactive QR Code flow for c189-personal (menu selection by name + method "1").
	var stdout, stderr bytes.Buffer
	err = runAuthWithHooks(
		[]string{"--server", ts.URL},
		strings.NewReader("admin\nsecret-password\nc189-personal\n1\n"),
		&stdout,
		&stderr,
		authHooks{
			cloud189AuthBaseURL:  c189Srv.URL,
			cloud189APIBaseURL:   c189Srv.URL,
			cloud189WebBaseURL:   c189Srv.URL,
			cloud189HTTPClient:   c189Srv.Client(),
			cloud189PollInterval: 5 * time.Millisecond,
			disableBrowserOpen:   true,
		},
	)
	if err != nil {
		t.Fatalf("interactive 189pc QR auth failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}

	outStr := stdout.String()
	errStr := stderr.String()
	if !strings.Contains(outStr, "(189pc/personal)") || !strings.Contains(outStr, "(189pc/family)") || !strings.Contains(outStr, "[needs auth]") {
		t.Fatalf("expected 189pc personal/family menu entries in stdout:\n%s", outStr)
	}
	if !strings.Contains(outStr, "[1] QR Code login") || !strings.Contains(outStr, "[2] Paste existing refresh_token / access_token") {
		t.Fatalf("expected 189pc login method prompt in stdout:\n%s", outStr)
	}
	if !strings.Contains(outStr, `Success: mount "c189-personal"`) {
		t.Fatalf("expected success message for c189-personal:\n%s", outStr)
	}
	if !strings.Contains(errStr, "/api/logbox/oauth2/image.do") || !strings.Contains(errStr, "qr-scan-uuid-189") || !strings.Contains(errStr, "QR code scanned!") {
		t.Fatalf("expected QR image URL, scan link, and scanned notice on stderr:\n%s", errStr)
	}
	for _, secret := range []string{"qr-189-refresh-token", "qr-189-access-token"} {
		if strings.Contains(outStr, secret) || strings.Contains(errStr, secret) {
			t.Fatalf("CLI output must not leak raw 189pc token %q", secret)
		}
	}

	// Verify immediate hot activation without restart on /189.
	personalObjs, err := app.vfs.List(ctx, "/189")
	if err != nil {
		t.Fatalf("expected /189 to be hot-activated after QR auth, got err=%v", err)
	}
	if len(personalObjs) != 1 || personalObjs[0].Name != "TianyiMovie.mp4" {
		t.Fatalf("unexpected /189 listing after QR auth: %+v", personalObjs)
	}

	// 2. Interactive paste-token fallback for c189-family (method "2", refresh_token only).
	stdout.Reset()
	stderr.Reset()
	err = runAuthWithHooks(
		[]string{"--server", ts.URL},
		strings.NewReader("admin\nsecret-password\nc189-family\n2\npasted-189-refresh-token\n\n"),
		&stdout,
		&stderr,
		authHooks{disableBrowserOpen: true},
	)
	if err != nil {
		t.Fatalf("interactive 189pc paste-token auth failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}

	outStr = stdout.String()
	errStr = stderr.String()
	if !strings.Contains(outStr, "[authorized]") || !strings.Contains(outStr, `Success: mount "c189-family"`) {
		t.Fatalf("expected authorized personal mount and success for c189-family:\n%s", outStr)
	}
	for _, secret := range []string{"pasted-189-refresh-token", "refreshed-family-access-token", "rotated-family-refresh-token"} {
		if strings.Contains(outStr, secret) || strings.Contains(errStr, secret) {
			t.Fatalf("CLI output must not leak pasted/rotated 189pc token %q", secret)
		}
	}

	// Verify immediate hot activation without restart on /189-family (including refresh + auto familyId).
	familyObjs, err := app.vfs.List(ctx, "/189-family")
	if err != nil {
		t.Fatalf("expected /189-family to be hot-activated after paste-token auth, got err=%v", err)
	}
	if len(familyObjs) != 1 || familyObjs[0].Name != "FamilyEpisode.mkv" {
		t.Fatalf("unexpected /189-family listing after paste-token auth: %+v", familyObjs)
	}

	// Verify GET /api/finlist/mounts reports both mounts authorized and leaks zero secrets.
	apiClient, err := newFinlistAPIClient(ts.URL)
	if err != nil {
		t.Fatalf("newFinlistAPIClient: %v", err)
	}
	adminTok, err := apiClient.authenticate(ctx, "admin", "secret-password")
	if err != nil {
		t.Fatalf("authenticate admin: %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/finlist/mounts", nil)
	req.Header.Set("X-Emby-Token", adminTok)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /api/finlist/mounts: %v", err)
	}
	rawMounts, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/finlist/mounts status=%d body=%s", resp.StatusCode, rawMounts)
	}
	for _, secret := range []string{"qr-189-refresh-token", "qr-189-access-token", "pasted-189-refresh-token", "rotated-family-refresh-token", "refreshed-family-access-token"} {
		if strings.Contains(string(rawMounts), secret) {
			t.Fatalf("GET /api/finlist/mounts leaked secret %q: %s", secret, rawMounts)
		}
	}
	var parsed finlistMountsResponse
	if err := json.Unmarshal(rawMounts, &parsed); err != nil {
		t.Fatalf("decode mounts: %v", err)
	}
	if len(parsed.Mounts) != 2 {
		t.Fatalf("expected 2 189pc mounts, got %+v", parsed.Mounts)
	}
	for _, m := range parsed.Mounts {
		if m.Type != "189pc" || !m.Authorized || m.NeedsAuth || (m.CloudType != "personal" && m.CloudType != "family") {
			t.Fatalf("unexpected 189pc mount status: %+v", m)
		}
	}
}

func TestPanelControlPlaneIntegration(t *testing.T) {
	requireFFmpeg(t)

	tmpDir := t.TempDir()
	mediaRoot := filepath.Join(tmpDir, "media")
	subA := filepath.Join(mediaRoot, "SetA", "Alpha (2023)")
	subB := filepath.Join(mediaRoot, "SetB", "Beta (2024)")
	generateTestVideo(t, filepath.Join(subA, "Alpha.2023.mp4"))
	generateTestVideo(t, filepath.Join(subB, "Beta.2024.mp4"))

	dataDir := filepath.Join(tmpDir, "data")
	cacheDir := filepath.Join(tmpDir, "cache")
	cfgYAML := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  server_name: "finlist-panel-e2e"
  data_dir: %q
  cache_dir: %q
  log_level: "warn"
auth:
  username: "admin"
  password: "secret-password"
mounts:
  - name: "local-media"
    mount_path: "/media"
    type: "local"
    root_dir: %q
`, dataDir, cacheDir, mediaRoot)

	cfg, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}

	ctx := context.Background()
	app, err := buildApp(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("buildApp: %v", err)
	}
	defer func() { _ = app.Close() }()

	ts := httptest.NewServer(app.server)
	defer ts.Close()

	apiClient, err := newFinlistAPIClient(ts.URL)
	if err != nil {
		t.Fatalf("newFinlistAPIClient: %v", err)
	}
	adminTok, err := apiClient.authenticate(ctx, "admin", "secret-password")
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}

	doReq := func(method, path string, body any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, ts.URL+path, rdr)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Emby-Token", adminTok)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp, raw
	}

	// 1. Create a panel library via POST /api/finlist/libraries.
	resp, raw := doReq(http.MethodPost, "/api/finlist/libraries", map[string]any{
		"name":             "Panel Movies",
		"collection_type":  "movies",
		"vfs_paths":        []string{"/media"},
		"scan_concurrency": 2,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create panel library status %d: %s", resp.StatusCode, string(raw))
	}
	var lib struct {
		ID     string `json:"id"`
		Source string `json:"source"`
	}
	if err := json.Unmarshal(raw, &lib); err != nil {
		t.Fatalf("decode library: %v", err)
	}
	if lib.ID == "" || lib.Source != "panel" {
		t.Fatalf("unexpected created library: %+v", lib)
	}

	// 2. Run a targeted synchronous subpath scan for /media/SetA only.
	resp, raw = doReq(http.MethodPost, "/api/finlist/scan?sync=true", map[string]any{
		"library_id": lib.ID,
		"path":       "/media/SetA",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("subpath scan status %d: %s", resp.StatusCode, string(raw))
	}

	// Verify only Alpha was indexed (Beta under SetB untouched).
	resp, raw = doReq(http.MethodGet, "/api/finlist/media?libraryId="+lib.ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /media status %d: %s", resp.StatusCode, string(raw))
	}
	var mediaList struct {
		Total int `json:"total"`
		Items []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &mediaList); err != nil {
		t.Fatalf("decode media list: %v", err)
	}
	if mediaList.Total != 1 || len(mediaList.Items) != 1 {
		t.Fatalf("expected exactly 1 indexed item from SetA, got %+v", mediaList)
	}
	itemID := mediaList.Items[0].ID

	// 3. Edit metadata via PATCH /api/finlist/items/{id} and reprobe via POST /api/finlist/items/{id}/reprobe.
	resp, raw = doReq(http.MethodPatch, "/api/finlist/items/"+itemID, map[string]any{
		"name": "Locked Alpha Title",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH item status %d: %s", resp.StatusCode, string(raw))
	}

	resp, raw = doReq(http.MethodPost, "/api/finlist/items/"+itemID+"/reprobe", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST reprobe status %d: %s", resp.StatusCode, string(raw))
	}
	var reprobed struct {
		Item struct {
			Name         string   `json:"name"`
			LockedFields []string `json:"locked_fields"`
		} `json:"item"`
		MediaFile *struct {
			Container string `json:"container"`
		} `json:"media_file"`
	}
	if err := json.Unmarshal(raw, &reprobed); err != nil {
		t.Fatalf("decode reprobed item: %v", err)
	}
	if reprobed.Item.Name != "Locked Alpha Title" || reprobed.MediaFile == nil || reprobed.MediaFile.Container != "mp4" {
		t.Fatalf("unexpected reprobed item: %+v", reprobed)
	}

	// 4. Restart app (buildApp again against same DB) and verify panel library survives restart.
	ts.Close()
	if err := app.Close(); err != nil {
		t.Fatalf("close app: %v", err)
	}
	app2, err := buildApp(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("second buildApp: %v", err)
	}
	defer func() { _ = app2.Close() }()

	libsAfter, err := app2.store.ListLibraries(ctx)
	if err != nil {
		t.Fatalf("ListLibraries after restart: %v", err)
	}
	if len(libsAfter) != 1 || libsAfter[0].ID != lib.ID || libsAfter[0].Source != "panel" {
		t.Fatalf("panel library did not survive restart: %+v", libsAfter)
	}
}
