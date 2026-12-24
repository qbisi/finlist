package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qbisi/finlist/internal/config"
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
	if sysInfo.Version != "10.11.0" || sysInfo.ServerName != "finlist-e2e" || len(sysInfo.Id) != 32 {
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

	// Step 3: Trigger manual scan via POST /api/finlist/scan
	resp, raw = doJSON(http.MethodPost, "/api/finlist/scan", token, nil, nil)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /api/finlist/scan: status %d body=%s", resp.StatusCode, raw)
	}
	var scanResp struct {
		Status string `json:"status"`
		Scan   struct {
			ScannedFiles int      `json:"scanned_files"`
			Added        int      `json:"added"`
			Errors       []string `json:"errors"`
		} `json:"scan"`
	}
	if err := json.Unmarshal(raw, &scanResp); err != nil {
		t.Fatalf("decode scan response: %v", err)
	}
	if scanResp.Scan.ScannedFiles != 3 || scanResp.Scan.Added != 3 || len(scanResp.Scan.Errors) != 0 {
		t.Fatalf("unexpected scan summary: %+v (raw=%s)", scanResp, raw)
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
			Id                  string `json:"Id"`
			Container           string `json:"Container"`
			SupportsDirectPlay  bool   `json:"SupportsDirectPlay"`
			SupportsDirectStream bool  `json:"SupportsDirectStream"`
			SupportsTranscoding bool   `json:"SupportsTranscoding"`
			MediaStreams        []struct {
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
	sockPath := filepath.Join(tmpDir, "run", "finlist.sock")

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
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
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
	case <-time.After(5 * time.Second):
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

	// 2. config.example.yaml validates cleanly with env vars set
	t.Setenv("FINLIST_PASSWORD", "test-pass")
	t.Setenv("TMDB_API_KEY", "test-tmdb")
	t.Setenv("ONEDRIVE_CLIENT_ID", "od-cid")
	t.Setenv("ONEDRIVE_CLIENT_SECRET", "")
	t.Setenv("ONEDRIVE_REFRESH_TOKEN", "od-rt")
	t.Setenv("GDRIVE_CLIENT_ID", "gd-cid")
	t.Setenv("GDRIVE_CLIENT_SECRET", "gd-sec")
	t.Setenv("GDRIVE_REFRESH_TOKEN", "gd-rt")

	examplePath := filepath.Join("..", "..", "config.example.yaml")
	exampleCfg, err := config.Load(examplePath)
	if err != nil {
		t.Fatalf("load config.example.yaml: %v", err)
	}
	if len(exampleCfg.Mounts) < 4 || len(exampleCfg.Libraries) != 2 {
		t.Fatalf("unexpected example config mounts=%d libraries=%d", len(exampleCfg.Mounts), len(exampleCfg.Libraries))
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
