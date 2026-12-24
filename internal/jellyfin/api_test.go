package jellyfin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/qbisi/finlist/internal/config"
	"github.com/qbisi/finlist/internal/db"
	"github.com/qbisi/finlist/internal/metadata"
	"github.com/qbisi/finlist/internal/vfs"
)

// mockRemoteDriver simulates remote cloud drivers (direct 302 OneDrive + proxied GDrive).
type mockRemoteDriver struct {
	name  string
	links map[string]*vfs.Link
}

func (d *mockRemoteDriver) Name() string { return d.name }
func (d *mockRemoteDriver) Type() string { return "mock" }

func (d *mockRemoteDriver) List(ctx context.Context, relPath string) ([]vfs.Obj, error) {
	return nil, nil
}

func (d *mockRemoteDriver) Get(ctx context.Context, relPath string) (vfs.Obj, error) {
	l, ok := d.links[vfs.CleanPath(relPath)]
	if !ok {
		return vfs.Obj{}, vfs.ErrNotFound
	}
	return vfs.Obj{
		ID:       relPath,
		Name:     filepath.Base(relPath),
		Path:     relPath,
		Size:     l.Size,
		MimeType: l.ContentType,
	}, nil
}

func (d *mockRemoteDriver) Link(ctx context.Context, obj vfs.Obj) (*vfs.Link, error) {
	l, ok := d.links[vfs.CleanPath(obj.Path)]
	if !ok {
		return nil, vfs.ErrNotFound
	}
	return l.Clone(), nil
}

type mockScanner struct {
	mu           sync.Mutex
	calls        int
	lastLibID    string
	running      atomic.Bool
	blockCh      chan struct{}
	startedCh    chan struct{}
	returnErr    error
	statusResult map[string]any
}

func (m *mockScanner) ScanAll(ctx context.Context) error {
	return m.run(ctx, "")
}

func (m *mockScanner) ScanLibrary(ctx context.Context, libraryID string) error {
	return m.run(ctx, libraryID)
}

func (m *mockScanner) run(ctx context.Context, libraryID string) error {
	if !m.running.CompareAndSwap(false, true) {
		return ErrScanAlreadyRunning
	}
	defer m.running.Store(false)

	m.mu.Lock()
	m.calls++
	m.lastLibID = libraryID
	blockCh := m.blockCh
	startedCh := m.startedCh
	retErr := m.returnErr
	m.mu.Unlock()

	if startedCh != nil {
		select {
		case startedCh <- struct{}{}:
		default:
		}
	}
	if blockCh != nil {
		select {
		case <-blockCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return retErr
}

func (m *mockScanner) Status() any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.statusResult != nil {
		return m.statusResult
	}
	return map[string]any{
		"running": m.running.Load(),
		"calls":   m.calls,
	}
}

func formatHyphenUUID(hex32 string) string {
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex32[0:8], hex32[8:12], hex32[12:16], hex32[16:20], hex32[20:32])
}

func writeTestPNG(t *testing.T, target string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 40, G: 120, B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	if err := os.WriteFile(target, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write png: %v", err)
	}
}

func TestParseAuthPrecedence(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/Items?api_key=query_tok&deviceId=qdev", nil)
	req.Header.Set("Authorization", `MediaBrowser Client="Findroid", Device="Pixel 8", DeviceId="hdr-dev", Version="1.2.3", Token="auth_tok"`)
	req.Header.Set("X-Emby-Token", "emby_tok")
	req.Header.Set("X-MediaBrowser-Token", "mb_tok")

	got := ParseAuth(req)
	if got.Token != "auth_tok" || got.Client != "Findroid" || got.Device != "Pixel 8" || got.DeviceID != "hdr-dev" || got.Version != "1.2.3" {
		t.Fatalf("unexpected ParseAuth result: %+v", got)
	}

	// Fallback to X-Emby-Authorization
	req2 := httptest.NewRequest(http.MethodGet, "/Items?ApiKey=qtok", nil)
	req2.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Jellyfin Vue", Device="Chrome", DeviceId="vue-1", Version="0.13.0", Token="xemby_auth_tok"`)
	got2 := ParseAuth(req2)
	if got2.Token != "xemby_auth_tok" || got2.Client != "Jellyfin Vue" {
		t.Fatalf("expected X-Emby-Authorization token, got %+v", got2)
	}

	// Fallback to X-Emby-Token
	req3 := httptest.NewRequest(http.MethodGet, "/Items?ApiKey=qtok", nil)
	req3.Header.Set("X-Emby-Token", "xemby_tok")
	if got3 := ParseAuth(req3); got3.Token != "xemby_tok" {
		t.Fatalf("expected X-Emby-Token, got %+v", got3)
	}

	// Fallback to X-MediaBrowser-Token
	req4 := httptest.NewRequest(http.MethodGet, "/Items?ApiKey=qtok", nil)
	req4.Header.Set("X-MediaBrowser-Token", "mb_tok")
	if got4 := ParseAuth(req4); got4.Token != "mb_tok" {
		t.Fatalf("expected X-MediaBrowser-Token, got %+v", got4)
	}

	// Fallback to query ApiKey / api_key
	req5 := httptest.NewRequest(http.MethodGet, "/Items?ApiKey=qtok", nil)
	if got5 := ParseAuth(req5); got5.Token != "qtok" {
		t.Fatalf("expected ApiKey query token, got %+v", got5)
	}
	req6 := httptest.NewRequest(http.MethodGet, "/Items?api_key=qtok2&deviceId=wsdev", nil)
	if got6 := ParseAuth(req6); got6.Token != "qtok2" || got6.DeviceID != "wsdev" {
		t.Fatalf("expected api_key query token + deviceId, got %+v", got6)
	}
}

func TestConvertSRTToVTT(t *testing.T) {
	srt := "\xef\xbb\xbf1\r\n00:00:01,500 --> 00:00:04,250\r\nHello, world, with commas!\r\n\r\n2\r\n00:01:02,000 --> 00:01:05,999\r\nSecond line.\r\n"
	vtt := string(ConvertSRTToVTT([]byte(srt)))

	if !strings.HasPrefix(vtt, "WEBVTT\n\n") {
		t.Fatalf("expected WEBVTT header, got:\n%s", vtt)
	}
	if !strings.Contains(vtt, "00:00:01.500 --> 00:00:04.250") {
		t.Fatalf("expected converted first timestamp, got:\n%s", vtt)
	}
	if !strings.Contains(vtt, "00:01:02.000 --> 00:01:05.999") {
		t.Fatalf("expected converted second timestamp, got:\n%s", vtt)
	}
	if !strings.Contains(vtt, "Hello, world, with commas!") {
		t.Fatalf("dialogue commas must be preserved, got:\n%s", vtt)
	}
	if strings.Contains(vtt, "\r") {
		t.Fatalf("expected normalized LF endings")
	}

	// Already-VTT input should remain valid without double WEBVTT header.
	alreadyVTT := "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHi\n"
	out2 := string(ConvertSRTToVTT([]byte(alreadyVTT)))
	if strings.Count(out2, "WEBVTT") != 1 {
		t.Fatalf("expected single WEBVTT header, got:\n%s", out2)
	}
}

func TestEndToEndJellyfinContract(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	// 1. Create local media, subtitles, poster, and SPA files.
	mediaDir := filepath.Join(tmpDir, "media")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatalf("mkdir media: %v", err)
	}
	movieBytes := bytes.Repeat([]byte("0123456789ABCDEF"), 64) // 1024 bytes
	if err := os.WriteFile(filepath.Join(mediaDir, "interstellar.mkv"), movieBytes, 0o644); err != nil {
		t.Fatalf("write movie: %v", err)
	}
	srtContent := "1\r\n00:00:01,250 --> 00:00:03,750\r\nStay, Murph!\r\n"
	if err := os.WriteFile(filepath.Join(mediaDir, "interstellar.en.srt"), []byte(srtContent), 0o644); err != nil {
		t.Fatalf("write srt: %v", err)
	}
	assContent := "[Script Info]\nTitle: Interstellar\n\n[Events]\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Don't let me leave!\n"
	if err := os.WriteFile(filepath.Join(mediaDir, "interstellar.zh.ass"), []byte(assContent), 0o644); err != nil {
		t.Fatalf("write ass: %v", err)
	}
	writeTestPNG(t, filepath.Join(mediaDir, "poster.png"), 64, 96)

	webDir := filepath.Join(tmpDir, "web")
	if err := os.MkdirAll(webDir, 0o755); err != nil {
		t.Fatalf("mkdir web: %v", err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<html><body>finlist-spa</body></html>"), 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "app.js"), []byte("console.log('finlist');"), 0o644); err != nil {
		t.Fatalf("write app.js: %v", err)
	}

	// Mock upstream for proxied GDrive-style Range requests.
	proxyPayload := []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789abcdefghijklmnopqrstuvwxyz")
	var gotUpstreamAuth atomic.Value
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUpstreamAuth.Store(r.Header.Get("Authorization"))
		http.ServeContent(w, r, "remote_proxy.mkv", time.Unix(1700000000, 0), bytes.NewReader(proxyPayload))
	}))
	defer upstreamSrv.Close()

	// 2. Setup Store, VFS, ImageCache, MockScanner, Server.
	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	adminHash, err := HashPassword("secret123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	adminUser, err := store.EnsureUser(ctx, "admin", adminHash, true)
	if err != nil {
		t.Fatalf("EnsureUser admin: %v", err)
	}
	guestHash, _ := HashPassword("guestpw")
	if _, err := store.EnsureUser(ctx, "guest", guestHash, false); err != nil {
		t.Fatalf("EnsureUser guest: %v", err)
	}

	libs, err := store.SyncLibraries(ctx, []db.Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/local"}},
		{Name: "TV Shows", CollectionType: "tvshows", VFSPaths: []string{"/local"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	moviesLib := libs[0]
	tvLib := libs[1]

	// Seed Movie 1 (local MKV + SRT + ASS + Poster + Genres + People)
	movieID := db.DeterministicID("movie", "interstellar")
	now := time.Now().UTC()
	if err := store.UpsertItem(ctx, db.Item{
		ID:              movieID,
		LibraryID:       moviesLib.ID,
		ParentID:        moviesLib.ID,
		Type:            "Movie",
		Name:            "Interstellar",
		OriginalTitle:   "Interstellar",
		SortName:        "Interstellar",
		Overview:        "A team of explorers travel through a wormhole in space.",
		Year:            2014,
		PremiereDate:    "2014-11-05",
		CommunityRating: 8.6,
		OfficialRating:  "PG-13",
		TMDBID:          "157336",
		IMDBID:          "tt0816692",
		RuntimeTicks:    10_000_000 * 1000, // 1000 seconds
		DateCreated:     now,
	}); err != nil {
		t.Fatalf("UpsertItem movie: %v", err)
	}
	if err := store.UpsertMediaFile(ctx, db.MediaFile{
		ItemID:      movieID,
		VFSPath:     "/local/interstellar.mkv",
		Fingerprint: "fp-interstellar",
		Size:        int64(len(movieBytes)),
		ModTime:     now,
		ETag:        "etag-interstellar",
		Container:   "mkv",
		Bitrate:     8500000,
		Streams: []db.MediaStreamInfo{
			{Type: "Video", Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8, VideoRange: "SDR", IsDefault: true},
			{Type: "Audio", Index: 1, Codec: "aac", Channels: 6, Language: "eng", IsDefault: true},
		},
		Chapters: []db.ChapterInfo{
			{StartPositionTicks: 0, Name: "Opening"},
		},
	}); err != nil {
		t.Fatalf("UpsertMediaFile movie: %v", err)
	}
	if err := store.ReplaceSubtitles(ctx, movieID, []db.Subtitle{
		{StreamIndex: 2, VFSPath: "/local/interstellar.en.srt", Format: "srt", Language: "en", Title: "English", IsDefault: true, Fingerprint: "sub-en-1"},
		{StreamIndex: 3, VFSPath: "/local/interstellar.zh.ass", Format: "ass", Language: "zh", Title: "Chinese", IsForced: false, Fingerprint: "sub-zh-1"},
	}); err != nil {
		t.Fatalf("ReplaceSubtitles: %v", err)
	}
	if err := store.UpsertImage(ctx, db.Image{
		ItemID:     movieID,
		ImageType:  "Primary",
		ImageIndex: 0,
		Tag:        "poster-tag-1",
		SourceType: "vfs",
		SourceRef:  "/local/poster.png",
		Width:      64,
		Height:     96,
	}); err != nil {
		t.Fatalf("UpsertImage: %v", err)
	}
	if err := store.ReplaceItemGenres(ctx, movieID, []string{"Sci-Fi", "Drama"}); err != nil {
		t.Fatalf("ReplaceItemGenres: %v", err)
	}
	if err := store.ReplaceItemPeople(ctx, movieID, []db.Person{
		{Name: "Christopher Nolan", Type: "Director", TMDBID: "525", SortOrder: 0},
		{Name: "Matthew McConaughey", Role: "Cooper", Type: "Actor", TMDBID: "10297", SortOrder: 1},
	}); err != nil {
		t.Fatalf("ReplaceItemPeople: %v", err)
	}

	// Seed Movie 2 (remote direct 302 link, OneDrive style) & Movie 3 (remote proxy link, GDrive style)
	directMovieID := db.DeterministicID("movie", "direct-od")
	if err := store.UpsertItem(ctx, db.Item{
		ID:           directMovieID,
		LibraryID:    moviesLib.ID,
		ParentID:     moviesLib.ID,
		Type:         "Movie",
		Name:         "Arrival",
		SortName:     "Arrival",
		Year:         2016,
		RuntimeTicks: 10_000_000 * 600,
		DateCreated:  now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("UpsertItem direct movie: %v", err)
	}
	if err := store.UpsertMediaFile(ctx, db.MediaFile{
		ItemID:      directMovieID,
		VFSPath:     "/remote/direct.mkv",
		Fingerprint: "fp-direct",
		Size:        2048,
		Container:   "mkv",
		Bitrate:     4000000,
	}); err != nil {
		t.Fatalf("UpsertMediaFile direct: %v", err)
	}
	_ = store.ReplaceItemGenres(ctx, directMovieID, []string{"Sci-Fi"})

	proxyMovieID := db.DeterministicID("movie", "proxy-gd")
	if err := store.UpsertItem(ctx, db.Item{
		ID:           proxyMovieID,
		LibraryID:    moviesLib.ID,
		ParentID:     moviesLib.ID,
		Type:         "Movie",
		Name:         "Blade Runner",
		SortName:     "Blade Runner",
		Year:         1982,
		RuntimeTicks: 10_000_000 * 600,
		DateCreated:  now.Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertItem proxy movie: %v", err)
	}
	if err := store.UpsertMediaFile(ctx, db.MediaFile{
		ItemID:      proxyMovieID,
		VFSPath:     "/remote/proxy.mkv",
		Fingerprint: "fp-proxy",
		Size:        int64(len(proxyPayload)),
		Container:   "mkv",
		Bitrate:     5000000,
	}); err != nil {
		t.Fatalf("UpsertMediaFile proxy: %v", err)
	}

	// Seed TV Series -> Season 1 -> Episode 1 & Episode 2
	seriesID := db.DeterministicID("series", "andor")
	seasonID := db.DeterministicID("season", "andor:1")
	ep1ID := db.DeterministicID("episode", "andor:1:1")
	ep2ID := db.DeterministicID("episode", "andor:1:2")
	for _, it := range []db.Item{
		{ID: seriesID, LibraryID: tvLib.ID, ParentID: tvLib.ID, Type: "Series", Name: "Andor", SortName: "Andor", Year: 2022, DateCreated: now},
		{ID: seasonID, LibraryID: tvLib.ID, ParentID: seriesID, SeriesID: seriesID, Type: "Season", Name: "Season 1", SortName: "Season 01", SeasonNumber: 1, DateCreated: now},
		{ID: ep1ID, LibraryID: tvLib.ID, ParentID: seasonID, SeriesID: seriesID, SeasonID: seasonID, Type: "Episode", Name: "Kassa", SortName: "001", SeasonNumber: 1, EpisodeNumber: 1, RuntimeTicks: 10_000_000 * 2400, DateCreated: now},
		{ID: ep2ID, LibraryID: tvLib.ID, ParentID: seasonID, SeriesID: seriesID, SeasonID: seasonID, Type: "Episode", Name: "That Would Be Me", SortName: "002", SeasonNumber: 1, EpisodeNumber: 2, RuntimeTicks: 10_000_000 * 2400, DateCreated: now.Add(time.Minute)},
	} {
		if err := store.UpsertItem(ctx, it); err != nil {
			t.Fatalf("UpsertItem %s: %v", it.Name, err)
		}
	}
	_ = store.UpsertMediaFile(ctx, db.MediaFile{ItemID: ep1ID, VFSPath: "/local/interstellar.mkv#ep1", Fingerprint: "ep1", Size: 100, Container: "mp4", Bitrate: 2000000})
	_ = store.UpsertMediaFile(ctx, db.MediaFile{ItemID: ep2ID, VFSPath: "/local/interstellar.mkv#ep2", Fingerprint: "ep2", Size: 100, Container: "mp4", Bitrate: 2000000})

	// Setup VFS
	v := vfs.NewEmpty()
	localDrv, err := vfs.NewLocalDriver(config.MountConfig{Name: "local", MountPath: "/local", Type: "local", RootDir: mediaDir})
	if err != nil {
		t.Fatalf("NewLocalDriver: %v", err)
	}
	if err := v.Mount(config.MountConfig{Name: "local", MountPath: "/local", Type: "local"}, localDrv); err != nil {
		t.Fatalf("Mount local: %v", err)
	}
	remoteDrv := &mockRemoteDriver{
		name: "remote",
		links: map[string]*vfs.Link{
			"/direct.mkv": {
				URL:         "https://cdn.example.invalid/video.mkv?sig=abc",
				MustProxy:   false,
				Size:        2048,
				ContentType: "video/x-matroska",
			},
			"/proxy.mkv": {
				URL:         upstreamSrv.URL + "/proxy.mkv",
				Headers:     http.Header{"Authorization": []string{"Bearer gd-test-token"}},
				MustProxy:   true,
				Size:        int64(len(proxyPayload)),
				ContentType: "video/x-matroska",
			},
		},
	}
	if err := v.Mount(config.MountConfig{Name: "remote", MountPath: "/remote", Type: "mock"}, remoteDrv); err != nil {
		t.Fatalf("Mount remote: %v", err)
	}

	imgCache, err := metadata.NewImageCache(filepath.Join(tmpDir, "cache"), "", nil)
	if err != nil {
		t.Fatalf("NewImageCache: %v", err)
	}

	scanner := &mockScanner{}
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))

	cfg := &config.Config{
		Server: config.ServerConfig{
			Listen:        "127.0.0.1:0",
			ServerName:    "finlist-test",
			DataDir:       tmpDir,
			CacheDir:      filepath.Join(tmpDir, "cache"),
			WebDir:        webDir,
			LogHTTPCompat: true,
		},
	}

	srv, err := NewServer(cfg, store, v, imgCache, scanner, logger)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	noRedirectClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	doReq := func(method, reqPath string, body any, headers map[string]string) *http.Response {
		t.Helper()
		var bodyReader io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			bodyReader = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, ts.URL+reqPath, bodyReader)
		if err != nil {
			t.Fatalf("NewRequest %s %s: %v", method, reqPath, err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, val := range headers {
			req.Header.Set(k, val)
		}
		resp, err := noRedirectClient.Do(req)
		if err != nil {
			t.Fatalf("Do %s %s: %v", method, reqPath, err)
		}
		return resp
	}

	decodeJSON := func(resp *http.Response, dst any) []byte {
		t.Helper()
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if dst != nil {
			if err := json.Unmarshal(raw, dst); err != nil {
				t.Fatalf("unmarshal %T from %q: %v", dst, string(raw), err)
			}
		}
		return raw
	}

	// --- Step 1: /System/Info/Public, Ping, Branding, Users/Public, CORS ---
	resp := doReq(http.MethodGet, "/System/Info/Public", nil, map[string]string{"Origin": "https://app.example.com"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /System/Info/Public status = %d", resp.StatusCode)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("expected CORS origin echo, got %q", resp.Header.Get("Access-Control-Allow-Origin"))
	}
	var pubInfo PublicSystemInfo
	rawPub := decodeJSON(resp, &pubInfo)
	if pubInfo.Version != "10.11.11" || pubInfo.ProductName != "Jellyfin Server" || !pubInfo.StartupWizardCompleted || len(pubInfo.Id) != 32 {
		t.Fatalf("unexpected PublicSystemInfo: %+v (raw=%s)", pubInfo, string(rawPub))
	}
	if strings.Contains(string(rawPub), ":null") {
		t.Fatalf("JSON must omit nulls, got: %s", string(rawPub))
	}

	// Case-insensitive route test + Ping
	resp = doReq(http.MethodPost, "/system/ping", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /system/ping status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodGet, "/Branding/Configuration", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Branding/Configuration status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodGet, "/Users/Public", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Users/Public status = %d", resp.StatusCode)
	}
	var pubUsers []UserDto
	decodeJSON(resp, &pubUsers)
	if len(pubUsers) != 2 {
		t.Fatalf("expected 2 public users, got %d", len(pubUsers))
	}

	// --- Step 2: Authentication ---
	// Bad password -> 401
	resp = doReq(http.MethodPost, "/Users/AuthenticateByName", map[string]string{"Username": "admin", "Pw": "wrong"}, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong password, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// Good login with MediaBrowser header
	resp = doReq(http.MethodPost, "/Users/AuthenticateByName",
		map[string]string{"Username": "admin", "Pw": "secret123"},
		map[string]string{
			"Authorization": `MediaBrowser Client="Findroid", Device="Pixel", DeviceId="dev-1", Version="1.0.0"`,
		},
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("AuthenticateByName status = %d", resp.StatusCode)
	}
	var authRes AuthenticationResult
	decodeJSON(resp, &authRes)
	if authRes.AccessToken == "" || authRes.User.Id != adminUser.ID || authRes.ServerId != pubInfo.Id {
		t.Fatalf("unexpected AuthenticationResult: %+v", authRes)
	}

	authHdr := map[string]string{
		"Authorization": fmt.Sprintf(`MediaBrowser Client="Findroid", Device="Pixel", DeviceId="dev-1", Version="1.0.0", Token="%s"`, authRes.AccessToken),
	}

	// Verify /System/Info, /Users/Me, hyphenated /Users/{id}, Capabilities
	resp = doReq(http.MethodGet, "/System/Info", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /System/Info status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodGet, "/Users/Me", nil, map[string]string{"X-Emby-Token": authRes.AccessToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Users/Me status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	hyphenUID := formatHyphenUUID(adminUser.ID)
	resp = doReq(http.MethodGet, "/Users/"+hyphenUID, nil, map[string]string{"X-MediaBrowser-Token": authRes.AccessToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Users/{hyphenated} status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodPost, "/Sessions/Capabilities/Full", map[string]any{"PlayableMediaTypes": []string{"Video"}}, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /Sessions/Capabilities/Full status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// --- Step 3: /UserViews & legacy /Users/{uid}/Views ---
	for _, path := range []string{"/UserViews", "/Users/" + hyphenUID + "/Views"} {
		resp = doReq(http.MethodGet, path, nil, authHdr)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, resp.StatusCode)
		}
		var views QueryResult[BaseItemDto]
		decodeJSON(resp, &views)
		if views.TotalRecordCount != 2 || len(views.Items) != 2 {
			t.Fatalf("GET %s expected 2 views, got %+v", path, views)
		}
	}

	// --- Step 4: /Items/Latest & legacy /Users/{uid}/Items/Latest (MUST BE BARE JSON ARRAY!) ---
	for _, path := range []string{"/Items/Latest?parentId=" + moviesLib.ID, "/Users/" + adminUser.ID + "/Items/Latest?parentId=" + moviesLib.ID} {
		resp = doReq(http.MethodGet, path, nil, authHdr)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, resp.StatusCode)
		}
		var latest []BaseItemDto
		raw := bytes.TrimSpace(decodeJSON(resp, &latest))
		if len(raw) == 0 || raw[0] != '[' {
			t.Fatalf("GET %s MUST return bare JSON array, got: %s", path, string(raw))
		}
		if len(latest) != 3 || latest[0].Name != "Interstellar" {
			t.Fatalf("GET %s unexpected latest items: %+v", path, latest)
		}
	}

	// --- Step 5: /Items, /Items/{id}, Similar, Ancestors, LocalTrailers, SpecialFeatures, Intros, MediaSegments ---
	resp = doReq(http.MethodGet, "/Items?parentId="+moviesLib.ID+"&recursive=true&includeItemTypes=Movie&genres=Sci-Fi&sortBy=ProductionYear&sortOrder=Descending", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Items status = %d", resp.StatusCode)
	}
	var itemsRes QueryResult[BaseItemDto]
	decodeJSON(resp, &itemsRes)
	if itemsRes.TotalRecordCount != 2 || itemsRes.Items[0].Name != "Arrival" || itemsRes.Items[1].Name != "Interstellar" {
		t.Fatalf("unexpected /Items filtered result: %+v", itemsRes)
	}

	// Legacy /Users/{uid}/Items/{hyphenatedItemId}
	hyphenMovieID := formatHyphenUUID(movieID)
	resp = doReq(http.MethodGet, "/Users/"+hyphenUID+"/Items/"+hyphenMovieID, nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Users/{uid}/Items/{id} status = %d", resp.StatusCode)
	}
	var movieDto BaseItemDto
	decodeJSON(resp, &movieDto)
	if movieDto.Id != movieID || movieDto.MediaType != "Video" || len(movieDto.MediaSources) != 1 || len(movieDto.People) != 2 {
		t.Fatalf("unexpected movie detail DTO: %+v", movieDto)
	}
	if !movieDto.MediaSources[0].SupportsDirectPlay || !movieDto.MediaSources[0].SupportsDirectStream || movieDto.MediaSources[0].SupportsTranscoding {
		t.Fatalf("movie MediaSource must enforce pure Direct Play: %+v", movieDto.MediaSources[0])
	}

	resp = doReq(http.MethodGet, "/Items/"+movieID+"/Similar", nil, authHdr)
	var simRes QueryResult[BaseItemDto]
	decodeJSON(resp, &simRes)
	if len(simRes.Items) == 0 || simRes.Items[0].Id != directMovieID {
		t.Fatalf("expected Arrival as top similar item, got %+v", simRes)
	}

	resp = doReq(http.MethodGet, "/Items/"+ep1ID+"/Ancestors", nil, authHdr)
	var ancestors []BaseItemDto
	decodeJSON(resp, &ancestors)
	if len(ancestors) != 3 || ancestors[0].Id != seasonID || ancestors[1].Id != seriesID || ancestors[2].Id != tvLib.ID {
		t.Fatalf("unexpected ancestors: %+v", ancestors)
	}

	for _, emptyArrPath := range []string{
		"/Items/" + movieID + "/LocalTrailers",
		"/Items/" + movieID + "/SpecialFeatures",
	} {
		resp = doReq(http.MethodGet, emptyArrPath, nil, authHdr)
		raw := bytes.TrimSpace(decodeJSON(resp, nil))
		if string(raw) != "[]" {
			t.Fatalf("expected [] for %s, got %s", emptyArrPath, string(raw))
		}
	}

	resp = doReq(http.MethodGet, "/Items/"+movieID+"/Intros", nil, authHdr)
	var introsRes QueryResult[BaseItemDto]
	decodeJSON(resp, &introsRes)
	if introsRes.TotalRecordCount != 0 || introsRes.Items == nil {
		t.Fatalf("expected empty QueryResult for Intros, got %+v", introsRes)
	}

	resp = doReq(http.MethodGet, "/MediaSegments/"+movieID, nil, authHdr)
	var segRes QueryResult[MediaSegmentDto]
	decodeJSON(resp, &segRes)
	if segRes.TotalRecordCount != 0 || segRes.Items == nil {
		t.Fatalf("expected empty QueryResult for MediaSegments, got %+v", segRes)
	}

	// --- Step 6: TV Seasons / Episodes / NextUp ---
	resp = doReq(http.MethodGet, "/Shows/"+seriesID+"/Seasons", nil, authHdr)
	var seasonsRes QueryResult[BaseItemDto]
	decodeJSON(resp, &seasonsRes)
	if len(seasonsRes.Items) != 1 || seasonsRes.Items[0].Id != seasonID {
		t.Fatalf("unexpected seasons: %+v", seasonsRes)
	}

	resp = doReq(http.MethodGet, "/Shows/"+seriesID+"/Episodes?season=1", nil, authHdr)
	var epsRes QueryResult[BaseItemDto]
	decodeJSON(resp, &epsRes)
	if len(epsRes.Items) != 2 || epsRes.Items[0].Id != ep1ID || epsRes.Items[1].Id != ep2ID {
		t.Fatalf("unexpected episodes: %+v", epsRes)
	}

	// Mark Ep1 played -> NextUp returns Ep2
	resp = doReq(http.MethodPost, "/UserPlayedItems/"+ep1ID, nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /UserPlayedItems status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodGet, "/Shows/NextUp?seriesId="+seriesID, nil, authHdr)
	var nextUpRes QueryResult[BaseItemDto]
	decodeJSON(resp, &nextUpRes)
	if len(nextUpRes.Items) != 1 || nextUpRes.Items[0].Id != ep2ID {
		t.Fatalf("expected ep2 in NextUp, got %+v", nextUpRes)
	}

	// --- Step 7: Filters, Filters2, Genres, Persons, Search/Hints ---
	resp = doReq(http.MethodGet, "/Items/Filters?parentId="+moviesLib.ID, nil, authHdr)
	var filtersLegacy QueryFiltersLegacy
	decodeJSON(resp, &filtersLegacy)
	if len(filtersLegacy.Genres) < 2 || len(filtersLegacy.Years) < 3 {
		t.Fatalf("unexpected /Items/Filters: %+v", filtersLegacy)
	}

	resp = doReq(http.MethodGet, "/Items/Filters2?parentId="+moviesLib.ID, nil, authHdr)
	var filters2 QueryFilters
	decodeJSON(resp, &filters2)
	if len(filters2.Genres) < 2 {
		t.Fatalf("unexpected /Items/Filters2: %+v", filters2)
	}

	resp = doReq(http.MethodGet, "/Genres/Sci-Fi", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Genres/Sci-Fi status = %d", resp.StatusCode)
	}
	var genreDto BaseItemDto
	decodeJSON(resp, &genreDto)
	if genreDto.Name != "Sci-Fi" || genreDto.Type != "Genre" {
		t.Fatalf("unexpected genre dto: %+v", genreDto)
	}

	resp = doReq(http.MethodGet, "/Persons/"+url.PathEscape("Christopher Nolan"), nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Persons/{name} status = %d", resp.StatusCode)
	}
	var personDto BaseItemDto
	decodeJSON(resp, &personDto)
	if personDto.Name != "Christopher Nolan" || personDto.Type != "Person" {
		t.Fatalf("unexpected person dto: %+v", personDto)
	}

	resp = doReq(http.MethodGet, "/Search/Hints?searchTerm=Interstellar", nil, authHdr)
	var hints SearchHintResult
	decodeJSON(resp, &hints)
	if hints.TotalRecordCount != 1 || len(hints.SearchHints) != 1 || hints.SearchHints[0].Id != movieID {
		t.Fatalf("unexpected Search/Hints: %+v", hints)
	}

	// --- Step 8: PlaybackInfo (Pure Direct Play + External Subtitles) ---
	resp = doReq(http.MethodPost, "/Items/"+movieID+"/PlaybackInfo", map[string]any{}, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /Items/{id}/PlaybackInfo status = %d", resp.StatusCode)
	}
	var pbInfo PlaybackInfoResponse
	decodeJSON(resp, &pbInfo)
	if len(pbInfo.MediaSources) != 1 || pbInfo.PlaySessionId == "" {
		t.Fatalf("unexpected PlaybackInfoResponse: %+v", pbInfo)
	}
	ms := pbInfo.MediaSources[0]
	if !ms.SupportsDirectPlay || !ms.SupportsDirectStream || ms.SupportsTranscoding ||
		ms.Type != "Default" || ms.Protocol != "File" || ms.Id != movieID || ms.Container != "mkv" {
		t.Fatalf("MediaSourceInfo violates pure Direct Play contract: %+v", ms)
	}

	var srtStream, assStream *MediaStream
	for i := range ms.MediaStreams {
		st := &ms.MediaStreams[i]
		if st.Type == "Subtitle" && st.IsExternal {
			if st.Language == "en" {
				srtStream = st
			}
			if st.Language == "zh" {
				assStream = st
			}
		}
	}
	if srtStream == nil || srtStream.DeliveryMethod != "External" || srtStream.Codec != "vtt" ||
		!strings.HasSuffix(srtStream.DeliveryUrl, "/Stream.vtt") {
		t.Fatalf("expected external SRT converted to VTT DeliveryUrl, got %+v", srtStream)
	}
	if assStream == nil || assStream.DeliveryMethod != "External" || assStream.Codec != "ass" ||
		!strings.HasSuffix(assStream.DeliveryUrl, "/Stream.ass") {
		t.Fatalf("expected external ASS DeliveryUrl, got %+v", assStream)
	}

	// --- Step 9: Video Streaming (206 Range local, 302 Direct, 206 Range Proxy, Download) ---
	// 9a. Local MKV with Range: bytes=0-15 (via api_key query like <video src>)
	resp = doReq(http.MethodGet, "/Videos/"+movieID+"/stream.mkv?Static=true&api_key="+authRes.AccessToken, nil, map[string]string{
		"Range": "bytes=0-15",
	})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content for local Range stream, got %d", resp.StatusCode)
	}
	chunk, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(chunk, movieBytes[:16]) {
		t.Fatalf("range bytes mismatch: got %q want %q", string(chunk), string(movieBytes[:16]))
	}
	if resp.Header.Get("Content-Range") != fmt.Sprintf("bytes 0-15/%d", len(movieBytes)) {
		t.Fatalf("unexpected Content-Range: %q", resp.Header.Get("Content-Range"))
	}

	// 9b. HEAD /Videos/{id}/stream.mkv
	resp = doReq(http.MethodHead, "/Videos/"+movieID+"/stream.mkv?api_key="+authRes.AccessToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD stream status = %d", resp.StatusCode)
	}
	headBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if len(headBody) != 0 {
		t.Fatalf("HEAD must return empty body, got %d bytes", len(headBody))
	}

	// 9c. Download with Content-Disposition: attachment
	resp = doReq(http.MethodGet, "/Items/"+movieID+"/Download", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Items/{id}/Download status = %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("expected attachment Content-Disposition, got %q", resp.Header.Get("Content-Disposition"))
	}
	_ = resp.Body.Close()

	// 9d. 302 Direct redirect for non-proxied link (OneDrive style)
	resp = doReq(http.MethodGet, "/Videos/"+directMovieID+"/stream.mkv?api_key="+authRes.AccessToken, nil, nil)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 Found for non-proxied link, got %d", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "https://cdn.example.invalid/video.mkv?sig=abc" {
		t.Fatalf("unexpected 302 Location: %q", loc)
	}
	if resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing redirect privacy/cache headers: referrer=%q cache=%q", resp.Header.Get("Referrer-Policy"), resp.Header.Get("Cache-Control"))
	}
	_ = resp.Body.Close()

	// 9e. Transparent Range proxy for MustProxy link (GDrive style)
	resp = doReq(http.MethodGet, "/Videos/"+proxyMovieID+"/stream.mkv?api_key="+authRes.AccessToken, nil, map[string]string{
		"Range": "bytes=10-25",
	})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content for proxied Range stream, got %d", resp.StatusCode)
	}
	proxyChunk, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(proxyChunk, proxyPayload[10:26]) {
		t.Fatalf("proxied range bytes mismatch: got %q want %q", string(proxyChunk), string(proxyPayload[10:26]))
	}
	if auth, _ := gotUpstreamAuth.Load().(string); auth != "Bearer gd-test-token" {
		t.Fatalf("expected upstream Bearer header forwarded, got %q", auth)
	}

	// --- Step 10: Subtitles (unauthenticated SRT->VTT & ASS) ---
	resp = doReq(http.MethodGet, srtStream.DeliveryUrl, nil, nil) // unauthenticated!
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d", srtStream.DeliveryUrl, resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/vtt") {
		t.Fatalf("expected text/vtt Content-Type, got %q", resp.Header.Get("Content-Type"))
	}
	vttBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.HasPrefix(string(vttBody), "WEBVTT") || !strings.Contains(string(vttBody), "00:00:01.250 --> 00:00:03.750") || !strings.Contains(string(vttBody), "Stay, Murph!") {
		t.Fatalf("unexpected VTT output:\n%s", string(vttBody))
	}

	// Subtitle route with {startPositionTicks}
	ticksSubURL := fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/0/Stream.vtt", movieID, movieID, srtStream.Index)
	resp = doReq(http.MethodGet, ticksSubURL, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d", ticksSubURL, resp.StatusCode)
	}
	_ = resp.Body.Close()

	// ASS subtitle served directly
	resp = doReq(http.MethodGet, assStream.DeliveryUrl, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d", assStream.DeliveryUrl, resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/x-ssa") {
		t.Fatalf("expected text/x-ssa Content-Type, got %q", resp.Header.Get("Content-Type"))
	}
	assBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(assBody), "[Script Info]") {
		t.Fatalf("unexpected ASS output:\n%s", string(assBody))
	}

	// --- Step 11: Images (unauthenticated + resize + ETag 304) ---
	resp = doReq(http.MethodGet, "/Items/"+movieID+"/Images/Primary?maxWidth=32&format=Webp", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET image status = %d", resp.StatusCode)
	}
	imgETag := resp.Header.Get("ETag")
	imgData, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if imgETag == "" || len(imgData) == 0 {
		t.Fatalf("expected non-empty image + ETag")
	}
	decImg, _, err := image.Decode(bytes.NewReader(imgData))
	if err != nil {
		t.Fatalf("decode served image: %v", err)
	}
	if decImg.Bounds().Dx() != 32 || decImg.Bounds().Dy() != 48 {
		t.Fatalf("expected resized 32x48 image, got %dx%d", decImg.Bounds().Dx(), decImg.Bounds().Dy())
	}

	// ETag 304 check
	resp = doReq(http.MethodGet, "/Items/"+movieID+"/Images/Primary?maxWidth=32&format=Webp", nil, map[string]string{
		"If-None-Match": imgETag,
	})
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// --- Step 12: WebSocket + Progress + Resume + Favorite + Legacy Aliases + DisplayPreferences ---
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/socket?api_key=" + authRes.AccessToken + "&deviceId=dev-1"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial /socket: %v", err)
	}
	defer wsConn.Close()

	readWSMsg := func() wsEnvelope {
		t.Helper()
		_ = wsConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		var env wsEnvelope
		if err := wsConn.ReadJSON(&env); err != nil {
			t.Fatalf("ReadJSON from /socket: %v", err)
		}
		return env
	}

	// Expect initial ForceKeepAlive
	if msg := readWSMsg(); msg.MessageType != "ForceKeepAlive" {
		t.Fatalf("expected ForceKeepAlive on connect, got %+v", msg)
	}

	// Send KeepAlive -> expect KeepAlive reply
	if err := wsConn.WriteJSON(map[string]string{"MessageType": "KeepAlive"}); err != nil {
		t.Fatalf("write KeepAlive: %v", err)
	}
	if msg := readWSMsg(); msg.MessageType != "KeepAlive" {
		t.Fatalf("expected KeepAlive reply, got %+v", msg)
	}

	// Report playback progress -> Resume + WS UserDataChanged
	const progressTicks int64 = 3_000_000_000 // 300s of 1000s (30%)
	resp = doReq(http.MethodPost, "/Sessions/Playing/Progress", map[string]any{
		"ItemId":        movieID,
		"PositionTicks": progressTicks,
	}, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /Sessions/Playing/Progress status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	if msg := readWSMsg(); msg.MessageType != "UserDataChanged" {
		t.Fatalf("expected UserDataChanged after progress, got %+v", msg)
	}

	// Verify /UserItems/Resume and legacy /Users/{uid}/Items/Resume
	for _, path := range []string{"/UserItems/Resume", "/Users/" + adminUser.ID + "/Items/Resume"} {
		resp = doReq(http.MethodGet, path, nil, authHdr)
		var resume QueryResult[BaseItemDto]
		decodeJSON(resp, &resume)
		if len(resume.Items) != 1 || resume.Items[0].Id != movieID || resume.Items[0].UserData.PlaybackPositionTicks != progressTicks {
			t.Fatalf("GET %s unexpected resume items: %+v", path, resume)
		}
	}

	// Mark favorite -> WS UserDataChanged with IsFavorite=true
	resp = doReq(http.MethodPost, "/UserFavoriteItems/"+movieID, nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /UserFavoriteItems status = %d", resp.StatusCode)
	}
	var favDto UserItemDataDto
	decodeJSON(resp, &favDto)
	if !favDto.IsFavorite {
		t.Fatalf("expected IsFavorite=true, got %+v", favDto)
	}

	wsFav := readWSMsg()
	if wsFav.MessageType != "UserDataChanged" {
		t.Fatalf("expected UserDataChanged after favorite, got %+v", wsFav)
	}
	rawWSFav, _ := json.Marshal(wsFav.Data)
	var udc userDataChangeInfo
	if err := json.Unmarshal(rawWSFav, &udc); err != nil {
		t.Fatalf("unmarshal UserDataChanged data: %v", err)
	}
	if udc.UserId != adminUser.ID || len(udc.UserDataList) != 1 || !udc.UserDataList[0].IsFavorite || udc.UserDataList[0].ItemId != movieID {
		t.Fatalf("unexpected UserDataChanged payload: %+v", udc)
	}

	// Legacy unmark favorite & UserData endpoints
	resp = doReq(http.MethodDelete, "/Users/"+hyphenUID+"/FavoriteItems/"+hyphenMovieID, nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE legacy FavoriteItems status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	_ = readWSMsg() // consume UserDataChanged

	resp = doReq(http.MethodGet, "/UserItems/"+movieID+"/UserData", nil, authHdr)
	var udCheck UserItemDataDto
	decodeJSON(resp, &udCheck)
	if udCheck.IsFavorite {
		t.Fatalf("expected IsFavorite=false after DELETE")
	}

	// DisplayPreferences round-trip
	resp = doReq(http.MethodPost, "/DisplayPreferences/usersettings?client=vue", DisplayPreferencesDto{
		Id:          "usersettings",
		Client:      "vue",
		CustomPrefs: map[string]string{"theme": "dark", "subtitleSize": "large"},
	}, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST DisplayPreferences status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodGet, "/DisplayPreferences/usersettings?client=vue", nil, authHdr)
	var dpRes DisplayPreferencesDto
	decodeJSON(resp, &dpRes)
	if dpRes.CustomPrefs["theme"] != "dark" || dpRes.CustomPrefs["subtitleSize"] != "large" {
		t.Fatalf("unexpected DisplayPreferences: %+v", dpRes)
	}

	// --- Step 13: Admin Scan, 403 Non-Admin, 409 Conflict, WS LibraryChanged ---
	// Login non-admin guest
	resp = doReq(http.MethodPost, "/Users/AuthenticateByName", map[string]string{"Username": "guest", "Pw": "guestpw"}, nil)
	var guestAuth AuthenticationResult
	decodeJSON(resp, &guestAuth)

	resp = doReq(http.MethodPost, "/api/finlist/scan", nil, map[string]string{"X-Emby-Token": guestAuth.AccessToken})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin scan, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// Default admin scan is non-blocking async (202 Accepted) and triggers LibraryChanged over WS.
	resp = doReq(http.MethodPost, "/api/finlist/scan", nil, authHdr)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /api/finlist/scan (default async) status = %d, want 202", resp.StatusCode)
	}
	var asyncScanBody map[string]any
	decodeJSON(resp, &asyncScanBody)
	if asyncScanBody["status"] != "started" {
		t.Fatalf("expected status=started for async scan, got %+v", asyncScanBody)
	}
	if msg := readWSMsg(); msg.MessageType != "LibraryChanged" {
		t.Fatalf("expected LibraryChanged WS event after async scan, got %+v", msg)
	}

	// Explicit ?sync=true blocks and returns 200 OK with completed summary + WS LibraryChanged.
	resp = doReq(http.MethodPost, "/api/finlist/scan?sync=true", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/finlist/scan?sync=true status = %d, want 200", resp.StatusCode)
	}
	var syncScanBody map[string]any
	decodeJSON(resp, &syncScanBody)
	if syncScanBody["status"] != "completed" {
		t.Fatalf("expected status=completed for sync scan, got %+v", syncScanBody)
	}
	if msg := readWSMsg(); msg.MessageType != "LibraryChanged" {
		t.Fatalf("expected LibraryChanged WS event after sync scan, got %+v", msg)
	}

	// Explicit ?async=false also runs synchronously (200 OK).
	resp = doReq(http.MethodPost, "/api/finlist/scan?async=false", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/finlist/scan?async=false status = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()
	if msg := readWSMsg(); msg.MessageType != "LibraryChanged" {
		t.Fatalf("expected LibraryChanged WS event after async=false scan, got %+v", msg)
	}

	// Concurrent scan -> 409 Conflict (while default async scan is running, both async and ?sync=true return 409).
	scanner.mu.Lock()
	scanner.blockCh = make(chan struct{})
	scanner.startedCh = make(chan struct{}, 1)
	scanner.mu.Unlock()

	resp = doReq(http.MethodPost, "/api/finlist/scan", nil, authHdr)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for blocking async scan, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	<-scanner.startedCh

	resp = doReq(http.MethodPost, "/api/finlist/scan", nil, authHdr)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for concurrent default scan, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodPost, "/api/finlist/scan?sync=true", nil, authHdr)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for concurrent ?sync=true scan, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	close(scanner.blockCh)
	if msg := readWSMsg(); msg.MessageType != "LibraryChanged" {
		t.Fatalf("expected LibraryChanged WS event after unblocked async scan, got %+v", msg)
	}

	scanner.mu.Lock()
	scanner.blockCh = nil
	scanner.startedCh = nil
	scanner.mu.Unlock()

	resp = doReq(http.MethodGet, "/api/finlist/scan/status", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/finlist/scan/status status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodGet, "/api/finlist/health", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/finlist/health status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodPost, "/Library/Refresh", nil, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /Library/Refresh status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// --- Step 14: --log-http-compat redaction & SPA serving & Logout ---
	resp = doReq(http.MethodGet, "/Items/doesnotexist?api_key="+authRes.AccessToken+"&foo=bar", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown item, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	logMu.Lock()
	logged := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logged, "http compat error") || !strings.Contains(logged, "REDACTED") {
		t.Fatalf("expected compat log with REDACTED query, got:\n%s", logged)
	}
	if strings.Contains(logged, authRes.AccessToken) {
		t.Fatalf("compat log leaked raw access token:\n%s", logged)
	}

	// SPA static file + HTML fallback on /library/...
	resp = doReq(http.MethodGet, "/app.js", nil, nil)
	jsBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(jsBody), "finlist") {
		t.Fatalf("expected SPA static app.js, got status=%d body=%q", resp.StatusCode, string(jsBody))
	}

	resp = doReq(http.MethodGet, "/library/"+moviesLib.ID, nil, map[string]string{"Accept": "text/html"})
	htmlBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(htmlBody), "finlist-spa") {
		t.Fatalf("expected SPA index.html fallback for /library/<id>, got status=%d body=%q", resp.StatusCode, string(htmlBody))
	}

	// Logout invalidates session
	resp = doReq(http.MethodPost, "/Sessions/Logout", nil, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /Sessions/Logout status = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodGet, "/Users/Me", nil, authHdr)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (sw *syncWriter) Write(p []byte) (int, error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.buf.Write(p)
}

type testDBTokenStore struct {
	store *db.Store
}

func (d *testDBTokenStore) LoadOAuthToken(ctx context.Context, mountName, seedHash string) (string, string, time.Time, bool, error) {
	tok, err := d.store.LoadOAuthToken(ctx, mountName, seedHash)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return "", "", time.Time{}, false, nil
		}
		return "", "", time.Time{}, false, err
	}
	return tok.RefreshToken, tok.AccessToken, tok.ExpiresAt, true, nil
}

func (d *testDBTokenStore) SaveOAuthToken(ctx context.Context, mountName, seedHash, refreshToken, accessToken string, expiresAt time.Time) error {
	return d.store.SaveOAuthToken(ctx, db.OAuthToken{
		MountName:    mountName,
		SeedHash:     seedHash,
		RefreshToken: refreshToken,
		AccessToken:  accessToken,
		ExpiresAt:    expiresAt,
		UpdatedAt:    time.Now().UTC(),
	})
}

func TestAdminMountsAPIAndDynamicOAuthHotActivation(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	localDir := filepath.Join(tmpDir, "local")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const (
		odClientSecret = "SUPER-SECRET-OD-DO-NOT-LEAK"
		gdClientSecret = "SUPER-SECRET-GD-DO-NOT-LEAK"
	)

	// Mock OneDrive Graph API
	odSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1.0/sites/site-99/drive/root/children"):
			if r.Header.Get("Authorization") != "Bearer od-hot-access-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"id": "od-1", "name": "HotOneDrive.mkv", "size": 4096, "file": map[string]string{"mimeType": "video/x-matroska"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer odSrv.Close()

	// Mock Google OAuth token endpoint + Drive v3 API
	var gdServerSecretVerified atomic.Bool
	gdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/token":
			_ = r.ParseForm()
			if r.Form.Get("code") == "bad-code" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant", "error_description": "code expired"})
				return
			}
			if r.Form.Get("grant_type") != "authorization_code" ||
				r.Form.Get("client_id") != "gd-cid" ||
				r.Form.Get("client_secret") != gdClientSecret ||
				r.Form.Get("code") != "gd-auth-code-777" ||
				r.Form.Get("redirect_uri") != "http://127.0.0.1:53682/callback" ||
				r.Form.Get("code_verifier") != "gd-pkce-verifier" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_request"})
				return
			}
			gdServerSecretVerified.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token_type":    "Bearer",
				"access_token":  "gd-hot-access-token",
				"refresh_token": "gd-hot-refresh-token",
				"expires_in":    3600,
			})
		case "/drive/v3/files":
			if r.Header.Get("Authorization") != "Bearer gd-hot-access-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{"id": "gd-1", "name": "HotGDrive.mkv", "mimeType": "video/x-matroska", "size": "8192"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer gdSrv.Close()

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	adminHash, _ := HashPassword("adminpw")
	guestHash, _ := HashPassword("guestpw")
	if _, err := store.EnsureUser(ctx, "admin", adminHash, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureUser(ctx, "guest", guestHash, false); err != nil {
		t.Fatal(err)
	}

	nowVal := time.Now().UTC()
	nowFn := func() time.Time { return nowVal }

	// Boot with unauthenticated OneDrive (mixed-case name) + GDrive + Local mounts.
	v, err := vfs.New([]config.MountConfig{
		{
			Name:         "Od-SharePoint",
			MountPath:    "/od",
			Type:         "onedrive",
			Region:       "global",
			ClientID:     "od-pub-cid",
			ClientSecret: odClientSecret,
			IsSharePoint: true,
			SiteID:       "site-99",
		},
		{
			Name:         "gd-drive",
			MountPath:    "/gd",
			Type:         "gdrive",
			ClientID:     "gd-cid",
			ClientSecret: gdClientSecret,
		},
		{
			Name:      "local-dev",
			MountPath: "/local",
			Type:      "local",
			RootDir:   localDir,
		},
	}, &testDBTokenStore{store: store},
		vfs.WithClock(nowFn),
		vfs.WithOneDriveOptions(vfs.WithOneDriveEndpoints(odSrv.URL, odSrv.URL), vfs.WithOneDriveNow(nowFn)),
		vfs.WithGDriveOptions(vfs.WithGDriveEndpoints(gdSrv.URL+"/oauth2/token", gdSrv.URL+"/drive/v3"), vfs.WithGDriveNow(nowFn)),
	)
	if err != nil {
		t.Fatalf("vfs.New with unauthenticated mounts: %v", err)
	}

	cfg := &config.Config{
		Server: config.ServerConfig{
			Listen:     "127.0.0.1:0",
			ServerName: "finlist-auth-test",
			DataDir:    tmpDir,
			CacheDir:   filepath.Join(tmpDir, "cache"),
		},
	}
	srv, err := NewServer(cfg, store, v, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	doReq := func(method, reqPath string, body any, token string) (*http.Response, []byte) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			reader = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, ts.URL+reqPath, reader)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("X-Emby-Token", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp, raw
	}

	// Authenticate admin & guest
	_, rawAdmin := doReq(http.MethodPost, "/Users/AuthenticateByName", map[string]string{"Username": "admin", "Pw": "adminpw"}, "")
	var adminAuth AuthenticationResult
	if err := json.Unmarshal(rawAdmin, &adminAuth); err != nil {
		t.Fatal(err)
	}
	_, rawGuest := doReq(http.MethodPost, "/Users/AuthenticateByName", map[string]string{"Username": "guest", "Pw": "guestpw"}, "")
	var guestAuth AuthenticationResult
	if err := json.Unmarshal(rawGuest, &guestAuth); err != nil {
		t.Fatal(err)
	}

	// 1. Auth enforcement: 401 unauthenticated, 403 non-admin.
	if resp, _ := doReq(http.MethodGet, "/api/finlist/mounts", nil, ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated GET /api/finlist/mounts, got %d", resp.StatusCode)
	}
	if resp, _ := doReq(http.MethodGet, "/api/finlist/mounts", nil, guestAuth.AccessToken); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin GET /api/finlist/mounts, got %d", resp.StatusCode)
	}
	if resp, _ := doReq(http.MethodPost, "/api/finlist/mounts/gd-drive/token", map[string]string{"RefreshToken": "x"}, guestAuth.AccessToken); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin POST token, got %d", resp.StatusCode)
	}

	// 2. Admin GET /api/finlist/mounts reports NeedsAuth=true and leaks ZERO secrets.
	resp, rawMounts := doReq(http.MethodGet, "/api/finlist/mounts", nil, adminAuth.AccessToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/finlist/mounts status=%d body=%s", resp.StatusCode, string(rawMounts))
	}
	for _, forbidden := range []string{odClientSecret, gdClientSecret, "ClientSecret", "RefreshToken", "AccessToken"} {
		if strings.Contains(string(rawMounts), forbidden) {
			t.Fatalf("GET /api/finlist/mounts leaked %q in response: %s", forbidden, string(rawMounts))
		}
	}
	var mountsResp struct {
		Mounts []vfs.MountStatus `json:"Mounts"`
	}
	if err := json.Unmarshal(rawMounts, &mountsResp); err != nil {
		t.Fatalf("unmarshal mounts: %v (%s)", err, string(rawMounts))
	}
	if len(mountsResp.Mounts) != 3 {
		t.Fatalf("expected 3 mounts, got %+v", mountsResp.Mounts)
	}
	// Sorted lexicographically: Od-SharePoint < gd-drive < local-dev
	if mountsResp.Mounts[0].Name != "Od-SharePoint" || !mountsResp.Mounts[0].NeedsAuth || mountsResp.Mounts[0].Authorized ||
		mountsResp.Mounts[0].ClientID != "od-pub-cid" || mountsResp.Mounts[0].Region != "global" || !mountsResp.Mounts[0].IsSharePoint {
		t.Fatalf("unexpected Od-SharePoint status: %+v", mountsResp.Mounts[0])
	}
	if mountsResp.Mounts[1].Name != "gd-drive" || !mountsResp.Mounts[1].NeedsAuth || mountsResp.Mounts[1].Authorized || mountsResp.Mounts[1].ClientID != "gd-cid" {
		t.Fatalf("unexpected gd-drive status: %+v", mountsResp.Mounts[1])
	}
	if mountsResp.Mounts[2].Name != "local-dev" || mountsResp.Mounts[2].NeedsAuth || !mountsResp.Mounts[2].Authorized {
		t.Fatalf("unexpected local-dev status: %+v", mountsResp.Mounts[2])
	}

	// Both cloud mounts currently return ErrNotAuthenticated.
	if _, err := v.List(ctx, "/od"); !errors.Is(err, vfs.ErrNotAuthenticated) {
		t.Fatalf("expected ErrNotAuthenticated for /od, got %v", err)
	}
	if _, err := v.List(ctx, "/gd"); !errors.Is(err, vfs.ErrNotAuthenticated) {
		t.Fatalf("expected ErrNotAuthenticated for /gd, got %v", err)
	}

	// 3. Direct token push for OneDrive (mixed-case mount name!) -> persists in SQLite & hot-activates immediately.
	resp, rawPush := doReq(http.MethodPost, "/api/finlist/mounts/Od-SharePoint/token", map[string]any{
		"RefreshToken": "od-hot-refresh-token",
		"AccessToken":  "od-hot-access-token",
		"ExpiresAt":    nowVal.Add(time.Hour).Format(time.RFC3339),
	}, adminAuth.AccessToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST Od-SharePoint token status=%d body=%s", resp.StatusCode, string(rawPush))
	}
	for _, forbidden := range []string{"od-hot-refresh-token", "od-hot-access-token", odClientSecret} {
		if strings.Contains(string(rawPush), forbidden) {
			t.Fatalf("POST token response leaked secret %q: %s", forbidden, string(rawPush))
		}
	}
	var pushResp struct {
		Mount vfs.MountStatus `json:"Mount"`
	}
	if err := json.Unmarshal(rawPush, &pushResp); err != nil {
		t.Fatalf("unmarshal push response: %v", err)
	}
	if pushResp.Mount.Name != "Od-SharePoint" || !pushResp.Mount.Authorized || pushResp.Mount.NeedsAuth {
		t.Fatalf("unexpected push mount status: %+v", pushResp.Mount)
	}
	odTok, err := store.LoadOAuthToken(ctx, "Od-SharePoint", "")
	if err != nil || odTok.RefreshToken != "od-hot-refresh-token" || odTok.SeedHash != "" {
		t.Fatalf("expected persisted SQLite token for Od-SharePoint, got %+v err=%v", odTok, err)
	}
	odObjs, err := v.List(ctx, "/od")
	if err != nil || len(odObjs) != 1 || odObjs[0].Name != "HotOneDrive.mkv" {
		t.Fatalf("expected /od to list files immediately without restart, got %+v err=%v", odObjs, err)
	}

	// 4. Server-side auth-code exchange for GDrive -> uses server client_secret, persists in SQLite & hot-activates.
	resp, rawCode := doReq(http.MethodPost, "/api/finlist/mounts/gd-drive/token", map[string]any{
		"Code":         "gd-auth-code-777",
		"RedirectURI":  "http://127.0.0.1:53682/callback",
		"CodeVerifier": "gd-pkce-verifier",
	}, adminAuth.AccessToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST gd-drive code exchange status=%d body=%s", resp.StatusCode, string(rawCode))
	}
	if !gdServerSecretVerified.Load() {
		t.Fatal("expected GDrive server-side code exchange to include configured client_secret")
	}
	for _, forbidden := range []string{"gd-hot-refresh-token", "gd-hot-access-token", gdClientSecret} {
		if strings.Contains(string(rawCode), forbidden) {
			t.Fatalf("POST code exchange response leaked secret %q: %s", forbidden, string(rawCode))
		}
	}
	var codeResp struct {
		Mount vfs.MountStatus `json:"Mount"`
	}
	if err := json.Unmarshal(rawCode, &codeResp); err != nil {
		t.Fatalf("unmarshal code exchange response: %v", err)
	}
	if codeResp.Mount.Name != "gd-drive" || !codeResp.Mount.Authorized || codeResp.Mount.NeedsAuth {
		t.Fatalf("unexpected gd-drive mount status: %+v", codeResp.Mount)
	}
	gdTok, err := store.LoadOAuthToken(ctx, "gd-drive", "")
	if err != nil || gdTok.RefreshToken != "gd-hot-refresh-token" || gdTok.SeedHash != "" {
		t.Fatalf("expected persisted SQLite token for gd-drive, got %+v err=%v", gdTok, err)
	}
	gdObjs, err := v.List(ctx, "/gd")
	if err != nil || len(gdObjs) != 1 || gdObjs[0].Name != "HotGDrive.mkv" {
		t.Fatalf("expected /gd to list files immediately without restart, got %+v err=%v", gdObjs, err)
	}

	// 5. Error status codes: 404 unknown mount, 400 non-OAuth mount / missing body / bad ExpiresAt, 502 upstream rejection.
	if resp, _ := doReq(http.MethodPost, "/api/finlist/mounts/no-such-mount/token", map[string]string{"RefreshToken": "rt"}, adminAuth.AccessToken); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown mount, got %d", resp.StatusCode)
	}
	if resp, _ := doReq(http.MethodPost, "/api/finlist/mounts/local-dev/token", map[string]string{"RefreshToken": "rt"}, adminAuth.AccessToken); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for local mount, got %d", resp.StatusCode)
	}
	if resp, _ := doReq(http.MethodPost, "/api/finlist/mounts/gd-drive/token", map[string]string{}, adminAuth.AccessToken); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty payload, got %d", resp.StatusCode)
	}
	if resp, _ := doReq(http.MethodPost, "/api/finlist/mounts/gd-drive/token", map[string]string{"RefreshToken": "rt", "ExpiresAt": "not-a-date"}, adminAuth.AccessToken); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid ExpiresAt, got %d", resp.StatusCode)
	}
	if resp, _ := doReq(http.MethodPost, "/api/finlist/mounts/gd-drive/token", map[string]string{"Code": "bad-code", "RedirectURI": "http://127.0.0.1:53682/callback"}, adminAuth.AccessToken); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 for upstream OAuth code exchange error, got %d", resp.StatusCode)
	}
}

func TestAdminMountsAPI189CloudHotActivation(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	const (
		c189Refresh = "SUPER-SECRET-189-REFRESH-TOKEN"
		c189Access  = "SUPER-SECRET-189-ACCESS-TOKEN"
	)

	c189Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/getSessionForPC.action":
			if r.URL.Query().Get("accessToken") != c189Access {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"res_code":      0,
				"sessionKey":    "c189-hot-sk",
				"sessionSecret": "c189-hot-secret",
			})
		case "/listFiles.action":
			if r.Header.Get("SessionKey") != "c189-hot-sk" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"fileListAO": map[string]any{
					"count":      1,
					"folderList": []any{},
					"fileList": []map[string]any{
						{"id": "189-1", "name": "Hot189Movie.mkv", "size": 12345, "md5": "M189"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer c189Srv.Close()

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	adminHash, _ := HashPassword("adminpw")
	if _, err := store.EnsureUser(ctx, "admin", adminHash, true); err != nil {
		t.Fatal(err)
	}

	v, err := vfs.New([]config.MountConfig{
		{
			Name:      "tianyi-main",
			MountPath: "/189",
			Type:      "189pc",
			CloudType: "personal",
		},
	}, &testDBTokenStore{store: store},
		vfs.WithCloud189Options(vfs.WithCloud189Endpoints(c189Srv.URL, c189Srv.URL)),
	)
	if err != nil {
		t.Fatalf("vfs.New with unauthenticated 189pc mount: %v", err)
	}

	cfg := &config.Config{
		Server: config.ServerConfig{
			Listen:     "127.0.0.1:0",
			ServerName: "finlist-189-test",
			DataDir:    tmpDir,
			CacheDir:   filepath.Join(tmpDir, "cache"),
		},
	}
	srv, err := NewServer(cfg, store, v, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	doReq := func(method, reqPath string, body any, token string) (*http.Response, []byte) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			reader = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, ts.URL+reqPath, reader)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("X-Emby-Token", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp, raw
	}

	_, rawAdmin := doReq(http.MethodPost, "/Users/AuthenticateByName", map[string]string{"Username": "admin", "Pw": "adminpw"}, "")
	var adminAuth AuthenticationResult
	if err := json.Unmarshal(rawAdmin, &adminAuth); err != nil {
		t.Fatal(err)
	}

	// 1. GET /api/finlist/mounts reports 189pc NeedsAuth=true, CloudType=personal, zero secrets.
	resp, rawMounts := doReq(http.MethodGet, "/api/finlist/mounts", nil, adminAuth.AccessToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/finlist/mounts status=%d body=%s", resp.StatusCode, string(rawMounts))
	}
	var mountsResp struct {
		Mounts []vfs.MountStatus `json:"Mounts"`
	}
	if err := json.Unmarshal(rawMounts, &mountsResp); err != nil {
		t.Fatalf("unmarshal mounts: %v", err)
	}
	if len(mountsResp.Mounts) != 1 || mountsResp.Mounts[0].Name != "tianyi-main" ||
		mountsResp.Mounts[0].Type != "189pc" || mountsResp.Mounts[0].CloudType != "personal" ||
		!mountsResp.Mounts[0].NeedsAuth || mountsResp.Mounts[0].Authorized {
		t.Fatalf("unexpected 189pc mount status: %+v", mountsResp.Mounts)
	}

	if _, err := v.List(ctx, "/189"); !errors.Is(err, vfs.ErrNotAuthenticated) {
		t.Fatalf("expected ErrNotAuthenticated for /189 before auth, got %v", err)
	}

	// 2. OAuth2 auth-code exchange is unsupported (400) for 189pc.
	if resp, _ := doReq(http.MethodPost, "/api/finlist/mounts/tianyi-main/token", map[string]string{"Code": "abc"}, adminAuth.AccessToken); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for auth-code exchange on 189pc mount, got %d", resp.StatusCode)
	}

	// 3. Push tokens via POST /api/finlist/mounts/tianyi-main/token -> persists to SQLite, leaks zero secrets, hot-activates.
	resp, rawPush := doReq(http.MethodPost, "/api/finlist/mounts/tianyi-main/token", map[string]any{
		"RefreshToken": c189Refresh,
		"AccessToken":  c189Access,
	}, adminAuth.AccessToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST 189pc token status=%d body=%s", resp.StatusCode, string(rawPush))
	}
	for _, forbidden := range []string{c189Refresh, c189Access, "RefreshToken", "AccessToken"} {
		if strings.Contains(string(rawPush), forbidden) {
			t.Fatalf("POST token response leaked %q: %s", forbidden, string(rawPush))
		}
	}
	var pushResp struct {
		Mount vfs.MountStatus `json:"Mount"`
	}
	if err := json.Unmarshal(rawPush, &pushResp); err != nil {
		t.Fatal(err)
	}
	if !pushResp.Mount.Authorized || pushResp.Mount.NeedsAuth || pushResp.Mount.CloudType != "personal" {
		t.Fatalf("unexpected 189pc status after token push: %+v", pushResp.Mount)
	}

	tok, err := store.LoadOAuthToken(ctx, "tianyi-main", "")
	if err != nil || tok.RefreshToken != c189Refresh || tok.AccessToken != c189Access {
		t.Fatalf("expected persisted 189pc token in SQLite, got %+v err=%v", tok, err)
	}

	objs, err := v.List(ctx, "/189")
	if err != nil || len(objs) != 1 || objs[0].Name != "Hot189Movie.mkv" {
		t.Fatalf("expected /189 to list files immediately without restart, got %+v err=%v", objs, err)
	}
}

func TestGetItemsByIDsLibraryAndFallbacks(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	store, err := db.Open(filepath.Join(tmpDir, "finlist.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	adminHash, err := HashPassword("adminpw")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	adminUser, err := store.EnsureUser(ctx, "admin", adminHash, true)
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}

	libs, err := store.SyncLibraries(ctx, []db.Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/local"}},
		{Name: "TV Shows", CollectionType: "tvshows", VFSPaths: []string{"/local"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	moviesLib := libs[0]

	movieID := db.DeterministicID("movie", "dune")
	if err := store.UpsertItem(ctx, db.Item{
		ID:          movieID,
		LibraryID:   moviesLib.ID,
		ParentID:    moviesLib.ID,
		Type:        "Movie",
		Name:        "Dune",
		SortName:    "Dune",
		Year:        2021,
		DateCreated: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpsertItem: %v", err)
	}
	if err := store.ReplaceItemGenres(ctx, movieID, []string{"Sci-Fi"}); err != nil {
		t.Fatalf("ReplaceItemGenres: %v", err)
	}
	if err := store.ReplaceItemPeople(ctx, movieID, []db.Person{
		{Name: "Denis Villeneuve", Type: "Director", TMDBID: "137427", SortOrder: 0},
	}); err != nil {
		t.Fatalf("ReplaceItemPeople: %v", err)
	}

	genres, err := store.ListGenres(ctx, "")
	if err != nil || len(genres) != 1 {
		t.Fatalf("ListGenres: %+v err=%v", genres, err)
	}
	genreID := db.NormalizeID(genres[0].ID)

	people, err := store.ListPeople(ctx, "", "", 0)
	if err != nil || len(people) != 1 {
		t.Fatalf("ListPeople: %+v err=%v", people, err)
	}
	personID := db.NormalizeID(people[0].ID)

	cfg := &config.Config{
		Server: config.ServerConfig{
			Listen:     "127.0.0.1:0",
			ServerName: "finlist-ids-test",
			DataDir:    tmpDir,
			CacheDir:   filepath.Join(tmpDir, "cache"),
		},
	}
	srv, err := NewServer(cfg, store, vfs.NewEmpty(), nil, nil, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Authenticate to get access token.
	loginBody, _ := json.Marshal(map[string]string{"Username": "admin", "Pw": "adminpw"})
	loginResp, err := http.Post(ts.URL+"/Users/AuthenticateByName", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	var auth AuthenticationResult
	if err := json.NewDecoder(loginResp.Body).Decode(&auth); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	_ = loginResp.Body.Close()

	getQueryResult := func(reqPath string) QueryResult[BaseItemDto] {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+reqPath, nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", reqPath, err)
		}
		req.Header.Set("X-Emby-Token", auth.AccessToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do %s: %v", reqPath, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("GET %s status = %d body=%s", reqPath, resp.StatusCode, string(raw))
		}
		var qr QueryResult[BaseItemDto]
		if err := json.NewDecoder(resp.Body).Decode(&qr); err != nil {
			t.Fatalf("decode %s: %v", reqPath, err)
		}
		return qr
	}

	// 1. Direct library lookup (exact jellyfin-vue #/library/<libraryId> request) + hyphenated + legacy path.
	for _, reqPath := range []string{
		"/Items?ids=" + moviesLib.ID,
		"/Items?ids=" + formatHyphenUUID(moviesLib.ID),
		"/Users/" + adminUser.ID + "/Items?ids=" + moviesLib.ID,
	} {
		qr := getQueryResult(reqPath)
		if qr.TotalRecordCount != 1 || len(qr.Items) != 1 {
			t.Fatalf("GET %s expected 1 item, got %+v", reqPath, qr)
		}
		got := qr.Items[0]
		if got.Id != moviesLib.ID || got.Type != "CollectionFolder" || got.CollectionType != "movies" || !got.IsFolder || got.Name != "Movies" {
			t.Fatalf("GET %s unexpected library DTO: %+v", reqPath, got)
		}
	}

	// 2. Mixed IDs: library + movie + genre + person (order preserved).
	mixedPath := "/Items?ids=" + strings.Join([]string{moviesLib.ID, movieID, genreID, personID}, ",")
	mixed := getQueryResult(mixedPath)
	if mixed.TotalRecordCount != 4 || len(mixed.Items) != 4 {
		t.Fatalf("GET %s expected 4 items, got %+v", mixedPath, mixed)
	}
	wantOrder := []struct {
		id  string
		typ string
	}{
		{moviesLib.ID, "CollectionFolder"},
		{movieID, "Movie"},
		{genreID, "Genre"},
		{personID, "Person"},
	}
	for i, want := range wantOrder {
		if mixed.Items[i].Id != want.id || mixed.Items[i].Type != want.typ {
			t.Fatalf("mixed item[%d] = (%s, %s), want (%s, %s)", i, mixed.Items[i].Id, mixed.Items[i].Type, want.id, want.typ)
		}
	}

	// 3. includeItemTypes filter excludes non-matching fallback types.
	filtered := getQueryResult("/Items?ids=" + moviesLib.ID + "&includeItemTypes=Movie")
	if filtered.TotalRecordCount != 0 || len(filtered.Items) != 0 {
		t.Fatalf("expected 0 items when includeItemTypes=Movie filters out CollectionFolder, got %+v", filtered)
	}
}
