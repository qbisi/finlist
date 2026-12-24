package jellyfin

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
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

type extendedMockScanner struct {
	mockScanner

	extMu          sync.Mutex
	lastSubpathLib string
	lastSubpath    string
	subpathCalls   int
	reprobeCalls   int
	lastReprobeID  string
	reprobeErr     error
	cancelCh       chan struct{}
	cancelActive   atomic.Bool
}

func (m *extendedMockScanner) ScanPath(ctx context.Context, libraryID, subpath string) error {
	if !m.running.CompareAndSwap(false, true) {
		return ErrScanAlreadyRunning
	}
	defer m.running.Store(false)

	m.extMu.Lock()
	m.subpathCalls++
	m.lastSubpathLib = libraryID
	m.lastSubpath = subpath
	cancelCh := m.cancelCh
	m.extMu.Unlock()

	m.mu.Lock()
	startedCh := m.startedCh
	blockCh := m.blockCh
	retErr := m.returnErr
	m.mu.Unlock()

	m.cancelActive.Store(true)
	defer m.cancelActive.Store(false)

	if startedCh != nil {
		select {
		case startedCh <- struct{}{}:
		default:
		}
	}
	if blockCh != nil {
		select {
		case <-blockCh:
		case <-cancelCh:
			return context.Canceled
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return retErr
}

func (m *extendedMockScanner) ReprobeItem(ctx context.Context, itemID string) error {
	m.extMu.Lock()
	m.reprobeCalls++
	m.lastReprobeID = itemID
	err := m.reprobeErr
	m.extMu.Unlock()
	return err
}

func (m *extendedMockScanner) Cancel() bool {
	if !m.running.Load() && !m.cancelActive.Load() {
		return false
	}
	m.extMu.Lock()
	ch := m.cancelCh
	m.cancelCh = nil
	m.extMu.Unlock()
	if ch != nil {
		close(ch)
	}
	return true
}

type panelTestEnv struct {
	t          *testing.T
	tmpDir     string
	cfg        *config.Config
	store      *db.Store
	vfsMgr     *vfs.VFS
	images     *metadata.ImageCache
	scanner    *extendedMockScanner
	srv        *Server
	ts         *httptest.Server
	adminToken string
	userToken  string
	adminUser  *db.User
	normalUser *db.User
}

func newPanelTestEnv(t *testing.T, mounts []config.MountConfig) *panelTestEnv {
	t.Helper()
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	cacheDir := filepath.Join(tmpDir, "cache")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatalf("mkdir cacheDir: %v", err)
	}

	cfg := &config.Config{
		Server: config.ServerConfig{
			Listen:        "127.0.0.1:0",
			ServerName:    "finlist-panel-test",
			DataDir:       dataDir,
			CacheDir:      cacheDir,
			FFprobePath:   "ffprobe",
			LogHTTPCompat: false,
		},
		Mounts: mounts,
	}

	store, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	adminUser, err := store.EnsureUser(ctx, "admin", "", true)
	if err != nil {
		t.Fatalf("EnsureUser admin: %v", err)
	}
	normalUser, err := store.EnsureUser(ctx, "guest", "", false)
	if err != nil {
		t.Fatalf("EnsureUser guest: %v", err)
	}

	adminSess, err := store.CreateSession(ctx, db.Session{
		Token:         "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		UserID:        adminUser.ID,
		DeviceID:      "dev-admin",
		DeviceName:    "Admin Browser",
		ClientName:    "Jellyfin Vue",
		ClientVersion: "1.0.0",
	})
	if err != nil {
		t.Fatalf("CreateSession admin: %v", err)
	}
	userSess, err := store.CreateSession(ctx, db.Session{
		Token:         "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		UserID:        normalUser.ID,
		DeviceID:      "dev-guest",
		DeviceName:    "Guest Phone",
		ClientName:    "Findroid",
		ClientVersion: "0.14.0",
	})
	if err != nil {
		t.Fatalf("CreateSession guest: %v", err)
	}

	var vfsMgr *vfs.VFS
	if len(mounts) > 0 {
		vfsMgr, err = vfs.New(mounts, nil)
		if err != nil {
			t.Fatalf("vfs.New: %v", err)
		}
	} else {
		vfsMgr = vfs.NewEmpty()
	}

	imgCache, err := metadata.NewImageCache(cacheDir, "", nil)
	if err != nil {
		t.Fatalf("NewImageCache: %v", err)
	}

	sc := &extendedMockScanner{
		cancelCh: make(chan struct{}),
	}

	srv, err := NewServer(cfg, store, vfsMgr, imgCache, sc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { srv.Close() })

	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	return &panelTestEnv{
		t:          t,
		tmpDir:     tmpDir,
		cfg:        cfg,
		store:      store,
		vfsMgr:     vfsMgr,
		images:     imgCache,
		scanner:    sc,
		srv:        srv,
		ts:         ts,
		adminToken: adminSess.Token,
		userToken:  userSess.Token,
		adminUser:  adminUser,
		normalUser: normalUser,
	}
}

func (e *panelTestEnv) do(method, reqPath, token string, body any) (*http.Response, []byte) {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.ts.URL+reqPath, rdr)
	if err != nil {
		e.t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Emby-Token", token)
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, reqPath, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	return resp, raw
}

func encodeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 30, G: 140, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func encodeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 80, B: 40, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestPanelAdminAuthGuards(t *testing.T) {
	env := newPanelTestEnv(t, nil)

	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/finlist/stats"},
		{http.MethodPost, "/api/finlist/cache/prune-images"},
		{http.MethodGet, "/api/finlist/diagnostics/logs"},
		{http.MethodGet, "/api/finlist/sessions"},
		{http.MethodGet, "/api/finlist/libraries"},
		{http.MethodGet, "/api/finlist/scan/errors"},
		{http.MethodGet, "/api/finlist/ignored"},
		{http.MethodGet, "/api/finlist/vfs/list?path=/"},
		{http.MethodGet, "/api/finlist/media"},
	}

	for _, ep := range endpoints {
		resp, _ := env.do(ep.method, ep.path, "", nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s without token: got %d, want 401", ep.method, ep.path, resp.StatusCode)
		}
		resp, _ = env.do(ep.method, ep.path, env.userToken, nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s with non-admin token: got %d, want 403", ep.method, ep.path, resp.StatusCode)
		}
	}
}

func TestPanelStatsAndPruneImages(t *testing.T) {
	env := newPanelTestEnv(t, nil)
	ctx := context.Background()

	libs, err := env.store.SyncLibraries(ctx, []db.Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/movies"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	libID := libs[0].ID

	movie1ID := db.DeterministicID("item", "movie-1")
	movie2ID := db.DeterministicID("item", "movie-2")
	if err := env.store.UpsertItem(ctx, db.Item{
		ID: movie1ID, LibraryID: libID, Type: "Movie", Name: "Complete Movie",
		Year: 2024, Overview: "Full synopsis", LockedFields: []string{"name"}, MetadataSource: "manual",
	}); err != nil {
		t.Fatalf("UpsertItem 1: %v", err)
	}
	if err := env.store.UpsertItem(ctx, db.Item{
		ID: movie2ID, LibraryID: libID, Type: "Movie", Name: "Incomplete Movie",
	}); err != nil {
		t.Fatalf("UpsertItem 2: %v", err)
	}

	refImgPath := filepath.Join(env.cfg.Server.CacheDir, "images", "keep.png")
	if err := os.WriteFile(refImgPath, encodeTestPNG(t, 16, 16), 0o644); err != nil {
		t.Fatalf("write keep.png: %v", err)
	}
	orphan1 := filepath.Join(env.cfg.Server.CacheDir, "images", "orphan1.jpg")
	if err := os.WriteFile(orphan1, []byte("orphan-bytes-12345"), 0o644); err != nil {
		t.Fatalf("write orphan1: %v", err)
	}
	orphan2 := filepath.Join(env.cfg.Server.CacheDir, "images", "resized", "orphan2.jpg")
	if err := os.WriteFile(orphan2, []byte("resized-orphan-67890"), 0o644); err != nil {
		t.Fatalf("write orphan2: %v", err)
	}

	if err := env.store.UpsertImage(ctx, db.Image{
		ItemID: movie1ID, ImageType: "Primary", ImageIndex: 0,
		SourceType: "vfs", SourceRef: "/movies/poster.png", LocalPath: refImgPath,
	}); err != nil {
		t.Fatalf("UpsertImage: %v", err)
	}
	if err := env.store.UpsertScanError(ctx, db.ScanError{
		VFSPath: "/movies/broken.mkv", LibraryID: libID, Stage: "probe", Message: "corrupt header",
	}); err != nil {
		t.Fatalf("UpsertScanError: %v", err)
	}
	if err := env.store.UpsertIgnoredPath(ctx, db.IgnoredPath{
		VFSPath: "/movies/sample.mkv", LibraryID: libID, Reason: "sample",
	}); err != nil {
		t.Fatalf("UpsertIgnoredPath: %v", err)
	}

	resp, raw := env.do(http.MethodGet, "/api/finlist/stats", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /stats status %d: %s", resp.StatusCode, string(raw))
	}
	var st struct {
		Movies          int            `json:"movies"`
		MissingImages   int            `json:"missing_images"`
		IncompleteItems int            `json:"incomplete_items"`
		LockedItems     int            `json:"locked_items"`
		ScanErrors      int            `json:"scan_errors"`
		IgnoredPaths    int            `json:"ignored_paths"`
		DBSizeBytes     int64          `json:"db_size_bytes"`
		ImageCacheBytes int64          `json:"image_cache_bytes"`
		Scan            map[string]any `json:"scan"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if st.Movies != 2 || st.MissingImages != 1 || st.IncompleteItems != 1 || st.LockedItems != 1 || st.ScanErrors != 1 || st.IgnoredPaths != 1 {
		t.Fatalf("unexpected stats counts: %+v", st)
	}
	if st.DBSizeBytes <= 0 {
		t.Fatalf("expected db_size_bytes > 0, got %d", st.DBSizeBytes)
	}
	expectedBefore := int64(len(encodeTestPNG(t, 16, 16)) + len("orphan-bytes-12345") + len("resized-orphan-67890"))
	if st.ImageCacheBytes != expectedBefore {
		t.Fatalf("image_cache_bytes = %d, want %d", st.ImageCacheBytes, expectedBefore)
	}
	if st.Scan == nil {
		t.Fatalf("expected scan status object in stats")
	}

	// Prune orphan images.
	resp, raw = env.do(http.MethodPost, "/api/finlist/cache/prune-images", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /cache/prune-images status %d: %s", resp.StatusCode, string(raw))
	}
	var pruneRes struct {
		RemovedFiles int   `json:"removed_files"`
		FreedBytes   int64 `json:"freed_bytes"`
	}
	if err := json.Unmarshal(raw, &pruneRes); err != nil {
		t.Fatalf("unmarshal prune response: %v", err)
	}
	wantFreed := int64(len("orphan-bytes-12345") + len("resized-orphan-67890"))
	if pruneRes.RemovedFiles != 2 || pruneRes.FreedBytes != wantFreed {
		t.Fatalf("unexpected prune result: %+v (want removed=2, freed=%d)", pruneRes, wantFreed)
	}
	if _, err := os.Stat(refImgPath); err != nil {
		t.Fatalf("referenced image should still exist: %v", err)
	}
	if _, err := os.Stat(orphan1); !os.IsNotExist(err) {
		t.Fatalf("orphan1 should be deleted")
	}
}

func TestPanelDiagnosticsLogsRingBuffer(t *testing.T) {
	// Unit-test fixed capacity wrap-around.
	buf := NewCompatLogBuffer(3)
	for i := 1; i <= 5; i++ {
		buf.Add(CompatLogEntry{
			Time:   time.Now().UTC(),
			Status: 400 + i,
			Method: "GET",
			Path:   "/p",
			Client: "Findroid",
		})
	}
	got := buf.List(0, "", 10)
	if len(got) != 3 {
		t.Fatalf("ring buffer len = %d, want 3", len(got))
	}
	if got[0].Status != 405 || got[1].Status != 404 || got[2].Status != 403 {
		t.Fatalf("expected newest-first [405,404,403], got [%d,%d,%d]", got[0].Status, got[1].Status, got[2].Status)
	}

	env := newPanelTestEnv(t, nil)

	// Trigger a 404 with sensitive query params and Findroid client header.
	req, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/System/UnknownEndpoint?api_key=supersecret&token=tok123&foo=bar", nil)
	req.Header.Set("Authorization", `MediaBrowser Client="Findroid", Device="Pixel 9", DeviceId="d1", Version="1.0"`)
	resp, err := env.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("trigger 404: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", resp.StatusCode)
	}

	// Trigger a 401 from another client.
	req2, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/Users/Me", nil)
	req2.Header.Set("Authorization", `MediaBrowser Client="WebClient", Device="Chrome"`)
	resp2, err := env.ts.Client().Do(req2)
	if err != nil {
		t.Fatalf("trigger 401: %v", err)
	}
	_ = resp2.Body.Close()

	// Filter by status=404 and client=findroid.
	logResp, raw := env.do(http.MethodGet, "/api/finlist/diagnostics/logs?status=404&client=findroid&limit=50", env.adminToken, nil)
	if logResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /diagnostics/logs status %d: %s", logResp.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), "supersecret") || strings.Contains(string(raw), "tok123") {
		t.Fatalf("sensitive query credentials leaked in diagnostics logs: %s", string(raw))
	}
	var payload struct {
		Logs []CompatLogEntry `json:"logs"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal logs: %v", err)
	}
	if len(payload.Logs) != 1 {
		t.Fatalf("expected 1 filtered log entry, got %d: %+v", len(payload.Logs), payload.Logs)
	}
	entry := payload.Logs[0]
	if entry.Status != 404 || entry.Client != "Findroid" || entry.Device != "Pixel 9" {
		t.Fatalf("unexpected log entry: %+v", entry)
	}
	if !strings.Contains(entry.Query, "REDACTED") || !strings.Contains(entry.Query, "foo=bar") {
		t.Fatalf("expected sanitized query with REDACTED and foo=bar, got %q", entry.Query)
	}

	// Test 4xx class filter matches both 404 and 401.
	logResp, raw = env.do(http.MethodGet, "/api/finlist/diagnostics/logs?status=4xx&limit=10", env.adminToken, nil)
	if logResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /diagnostics/logs?status=4xx status %d", logResp.StatusCode)
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal 4xx logs: %v", err)
	}
	if len(payload.Logs) < 2 {
		t.Fatalf("expected >= 2 4xx entries, got %d", len(payload.Logs))
	}
}

func TestPanelSessionsListAndRevoke(t *testing.T) {
	env := newPanelTestEnv(t, nil)

	resp, raw := env.do(http.MethodGet, "/api/finlist/sessions", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sessions status %d: %s", resp.StatusCode, string(raw))
	}
	// Never leak full tokens!
	if strings.Contains(string(raw), env.adminToken) || strings.Contains(string(raw), env.userToken) {
		t.Fatalf("full session token leaked in /api/finlist/sessions response: %s", string(raw))
	}

	var payload struct {
		Sessions []panelSessionView `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal sessions: %v", err)
	}
	if len(payload.Sessions) != 2 {
		t.Fatalf("expected 2 sessions, got %d", len(payload.Sessions))
	}
	for _, s := range payload.Sessions {
		if len(s.TokenPrefix) != 12 {
			t.Fatalf("expected 12-char token_prefix, got %q", s.TokenPrefix)
		}
	}

	// Too short prefix -> 400.
	resp, _ = env.do(http.MethodDelete, "/api/finlist/sessions/bbbb", env.adminToken, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("short prefix delete: got %d, want 400", resp.StatusCode)
	}

	// Non-existent prefix -> 404.
	resp, _ = env.do(http.MethodDelete, "/api/finlist/sessions/cccccccccccc", env.adminToken, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown prefix delete: got %d, want 404", resp.StatusCode)
	}

	// Revoke guest session by 12-char prefix -> 204.
	guestPrefix := env.userToken[:12]
	resp, raw = env.do(http.MethodDelete, "/api/finlist/sessions/"+guestPrefix, env.adminToken, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /sessions/%s: got %d (%s), want 204", guestPrefix, resp.StatusCode, string(raw))
	}

	// Guest token is now rejected.
	resp, _ = env.do(http.MethodGet, "/Users/Me", env.userToken, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked guest token should be 401, got %d", resp.StatusCode)
	}
}

func TestPanelScanControlsWSProgressErrorsAndIgnored(t *testing.T) {
	env := newPanelTestEnv(t, nil)
	ctx := context.Background()

	lib, err := env.store.CreateLibrary(ctx, db.Library{
		Name:           "Panel Movies",
		CollectionType: "movies",
		VFSPaths:       []string{"/movies"},
	})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}

	// Connect WebSocket client and verify FinlistScanProgress broadcast.
	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/socket?api_key=" + env.adminToken + "&deviceId=panel-ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()

	// Consume initial ForceKeepAlive.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("read initial ws msg: %v", err)
	}

	env.srv.NotifyScanProgress(map[string]any{
		"running":      true,
		"current_path": "/movies/sub/a.mkv",
	})

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, msgBytes, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read scan progress ws msg: %v", err)
	}
	var envMsg struct {
		MessageType string         `json:"MessageType"`
		Data        map[string]any `json:"Data"`
	}
	if err := json.Unmarshal(msgBytes, &envMsg); err != nil {
		t.Fatalf("unmarshal ws msg: %v", err)
	}
	if envMsg.MessageType != "FinlistScanProgress" || envMsg.Data["current_path"] != "/movies/sub/a.mkv" {
		t.Fatalf("unexpected FinlistScanProgress payload: %s", string(msgBytes))
	}

	// Path outside library roots -> 400.
	resp, _ := env.do(http.MethodPost, "/api/finlist/scan", env.adminToken, map[string]any{
		"library_id": lib.ID,
		"path":       "/other/dir",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("subpath outside library: got %d, want 400", resp.StatusCode)
	}

	// Cancel when idle -> {"canceled": false}.
	resp, raw := env.do(http.MethodPost, "/api/finlist/scan/cancel", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel idle: got %d", resp.StatusCode)
	}
	var cancelRes struct {
		Canceled bool `json:"canceled"`
	}
	_ = json.Unmarshal(raw, &cancelRes)
	if cancelRes.Canceled {
		t.Fatalf("expected canceled=false when idle")
	}

	// Trigger targeted subpath scan (blocking) and cancel it mid-flight.
	env.scanner.startedCh = make(chan struct{}, 1)
	env.scanner.blockCh = make(chan struct{})
	env.scanner.cancelCh = make(chan struct{})

	resp, raw = env.do(http.MethodPost, "/api/finlist/scan", env.adminToken, map[string]any{
		"library_id": "", // test auto-resolution from path
		"path":       "/movies/Action",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /scan subpath status %d: %s", resp.StatusCode, string(raw))
	}
	select {
	case <-env.scanner.startedCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for subpath scan to start")
	}

	env.scanner.extMu.Lock()
	gotLib := env.scanner.lastSubpathLib
	gotPath := env.scanner.lastSubpath
	env.scanner.extMu.Unlock()
	if gotLib != lib.ID || gotPath != "/movies/Action" {
		t.Fatalf("ScanPath called with (%q, %q), want (%q, %q)", gotLib, gotPath, lib.ID, "/movies/Action")
	}

	resp, raw = env.do(http.MethodPost, "/api/finlist/scan/cancel", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /scan/cancel status %d: %s", resp.StatusCode, string(raw))
	}
	_ = json.Unmarshal(raw, &cancelRes)
	if !cancelRes.Canceled {
		t.Fatalf("expected canceled=true while scan active")
	}

	// Scan errors & ignored CRUD.
	if err := env.store.UpsertScanError(ctx, db.ScanError{
		VFSPath: "/movies/bad.mkv", LibraryID: lib.ID, Stage: "probe", Message: "bad file",
	}); err != nil {
		t.Fatalf("UpsertScanError: %v", err)
	}
	resp, raw = env.do(http.MethodGet, "/api/finlist/scan/errors", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /scan/errors: %d", resp.StatusCode)
	}
	var errPayload struct {
		Errors []db.ScanError `json:"errors"`
	}
	_ = json.Unmarshal(raw, &errPayload)
	if len(errPayload.Errors) != 1 || errPayload.Errors[0].VFSPath != "/movies/bad.mkv" {
		t.Fatalf("unexpected scan errors: %+v", errPayload.Errors)
	}

	// Adding ignored path also clears the matching scan error.
	resp, raw = env.do(http.MethodPost, "/api/finlist/ignored", env.adminToken, map[string]any{
		"vfs_path":   "/movies/bad.mkv",
		"library_id": lib.ID,
		"reason":     "corrupt upload",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /ignored status %d: %s", resp.StatusCode, string(raw))
	}

	resp, raw = env.do(http.MethodGet, "/api/finlist/scan/errors", env.adminToken, nil)
	_ = json.Unmarshal(raw, &errPayload)
	if len(errPayload.Errors) != 0 {
		t.Fatalf("expected scan error to be cleared when path ignored, got %+v", errPayload.Errors)
	}

	resp, raw = env.do(http.MethodGet, "/api/finlist/ignored", env.adminToken, nil)
	var ignPayload struct {
		Ignored []db.IgnoredPath `json:"ignored"`
	}
	_ = json.Unmarshal(raw, &ignPayload)
	if len(ignPayload.Ignored) != 1 || ignPayload.Ignored[0].Reason != "corrupt upload" {
		t.Fatalf("unexpected ignored paths: %+v", ignPayload.Ignored)
	}

	resp, _ = env.do(http.MethodDelete, "/api/finlist/ignored?path="+url.QueryEscape("/movies/bad.mkv"), env.adminToken, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /ignored: got %d, want 204", resp.StatusCode)
	}
}

func TestPanelLibrariesCRUDAndConfigProtection(t *testing.T) {
	env := newPanelTestEnv(t, nil)
	ctx := context.Background()

	synced, err := env.store.SyncLibraries(ctx, []db.Library{
		{Name: "Static Config Movies", CollectionType: "movies", VFSPaths: []string{"/static"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	configLibID := synced[0].ID

	// Config library cannot be patched or deleted -> 400.
	resp, _ := env.do(http.MethodPatch, "/api/finlist/libraries/"+configLibID, env.adminToken, map[string]any{
		"name": "Attempt Rename",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PATCH config library: got %d, want 400", resp.StatusCode)
	}
	resp, _ = env.do(http.MethodDelete, "/api/finlist/libraries/"+configLibID, env.adminToken, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("DELETE config library: got %d, want 400", resp.StatusCode)
	}

	// Create panel library.
	resp, raw := env.do(http.MethodPost, "/api/finlist/libraries", env.adminToken, map[string]any{
		"name":             "Cloud Anime",
		"collection_type":  "tvshows",
		"vfs_paths":        []string{"/cloud/anime/"},
		"scan_concurrency": 4,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /libraries status %d: %s", resp.StatusCode, string(raw))
	}
	var created db.Library
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("unmarshal created library: %v", err)
	}
	if created.Source != db.LibrarySourcePanel || created.ScanConcurrency != 4 || len(created.VFSPaths) != 1 || created.VFSPaths[0] != "/cloud/anime" {
		t.Fatalf("unexpected created library: %+v", created)
	}

	// List returns both config and panel libraries.
	resp, raw = env.do(http.MethodGet, "/api/finlist/libraries", env.adminToken, nil)
	var listRes struct {
		Libraries []db.Library `json:"libraries"`
	}
	_ = json.Unmarshal(raw, &listRes)
	if len(listRes.Libraries) != 2 {
		t.Fatalf("expected 2 libraries, got %d", len(listRes.Libraries))
	}

	// Update panel library.
	resp, raw = env.do(http.MethodPatch, "/api/finlist/libraries/"+created.ID, env.adminToken, map[string]any{
		"name":             "Cloud Anime 4K",
		"vfs_paths":        []string{"/cloud/anime", "/cloud/ova"},
		"scan_concurrency": 6,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /libraries/%s status %d: %s", created.ID, resp.StatusCode, string(raw))
	}
	var updated db.Library
	_ = json.Unmarshal(raw, &updated)
	if updated.Name != "Cloud Anime 4K" || updated.ScanConcurrency != 6 || len(updated.VFSPaths) != 2 {
		t.Fatalf("unexpected updated library: %+v", updated)
	}

	// Delete panel library.
	resp, _ = env.do(http.MethodDelete, "/api/finlist/libraries/"+created.ID, env.adminToken, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /libraries/%s: got %d, want 204", created.ID, resp.StatusCode)
	}
}

func TestPanelMountsCacheClearAndWebAuth(t *testing.T) {
	mediaRoot := t.TempDir()
	mounts := []config.MountConfig{
		{
			Name:      "LocalMedia",
			MountPath: "/local",
			Type:      "local",
			RootDir:   mediaRoot,
		},
		{
			Name:         "MyGDrive",
			MountPath:    "/gdrive",
			Type:         "gdrive",
			ClientID:     "gd-client-id",
			ClientSecret: "gd-client-secret",
		},
	}
	env := newPanelTestEnv(t, mounts)

	// Clear mount cache (preserving camelCase mount name).
	resp, raw := env.do(http.MethodPost, "/api/finlist/mounts/LocalMedia/cache/clear", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /mounts/LocalMedia/cache/clear status %d: %s", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), `"cleared":true`) {
		t.Fatalf("unexpected cache clear body: %s", string(raw))
	}

	// Missing mount -> 404.
	resp, _ = env.do(http.MethodPost, "/api/finlist/mounts/NoSuchMount/cache/clear", env.adminToken, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing mount cache clear: got %d, want 404", resp.StatusCode)
	}

	// Start Web Auth on local mount -> 400 (unsupported).
	resp, _ = env.do(http.MethodPost, "/api/finlist/mounts/LocalMedia/auth/start", env.adminToken, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("local mount auth start: got %d, want 400", resp.StatusCode)
	}

	// Start Web Auth on gdrive mount -> 200 awaiting_callback with auth_url.
	resp, raw = env.do(http.MethodPost, "/api/finlist/mounts/MyGDrive/auth/start", env.adminToken, map[string]any{
		"redirect_uri": "http://127.0.0.1:53682/callback",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /mounts/MyGDrive/auth/start status %d: %s", resp.StatusCode, string(raw))
	}
	var startRes struct {
		Session vfs.WebAuthSessionView `json:"session"`
	}
	if err := json.Unmarshal(raw, &startRes); err != nil {
		t.Fatalf("unmarshal auth start: %v", err)
	}
	if startRes.Session.SessionID == "" || startRes.Session.MountName != "MyGDrive" || startRes.Session.Status != vfs.WebAuthStatusAwaitingCallback || startRes.Session.AuthURL == "" {
		t.Fatalf("unexpected gdrive web auth session: %+v", startRes.Session)
	}

	// Poll same mount -> 200.
	resp, raw = env.do(http.MethodGet, "/api/finlist/mounts/MyGDrive/auth/poll?sessionId="+startRes.Session.SessionID, env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mounts/MyGDrive/auth/poll status %d: %s", resp.StatusCode, string(raw))
	}

	// Poll mismatched mount name with another mount's session ID -> 404!
	resp, _ = env.do(http.MethodGet, "/api/finlist/mounts/LocalMedia/auth/poll?sessionId="+startRes.Session.SessionID, env.adminToken, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-mount auth poll: got %d, want 404", resp.StatusCode)
	}

	// Verify callback URL parsing helper for GDrive paste.
	code, redir := extractOAuthCodeInput("http://127.0.0.1:53682/callback?code=4/0AbcXYZ&state=xyz")
	if code != "4/0AbcXYZ" || redir != "http://127.0.0.1:53682/callback" {
		t.Fatalf("extractOAuthCodeInput = (%q, %q)", code, redir)
	}
}

func TestPanelVFSListAndProbe(t *testing.T) {
	moviesDir := t.TempDir()
	subDir := filepath.Join(moviesDir, "SciFi")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir SciFi: %v", err)
	}
	if err := os.WriteFile(filepath.Join(moviesDir, "notes.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}
	indexedVideo := filepath.Join(moviesDir, "indexed.mkv")
	if err := os.WriteFile(indexedVideo, []byte("not-a-real-mkv"), 0o644); err != nil {
		t.Fatalf("write indexed.mkv: %v", err)
	}
	ignoredVideo := filepath.Join(subDir, "ignored.mp4")
	if err := os.WriteFile(ignoredVideo, []byte("dummy"), 0o644); err != nil {
		t.Fatalf("write ignored.mp4: %v", err)
	}

	mounts := []config.MountConfig{
		{
			Name:      "local-movies",
			MountPath: "/movies",
			Type:      "local",
			RootDir:   moviesDir,
		},
	}
	env := newPanelTestEnv(t, mounts)
	ctx := context.Background()

	lib, err := env.store.CreateLibrary(ctx, db.Library{
		Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/movies"},
	})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}
	itemID := db.DeterministicID("item", "indexed-video")
	if err := env.store.UpsertItem(ctx, db.Item{
		ID: itemID, LibraryID: lib.ID, Type: "Movie", Name: "Indexed Movie",
	}); err != nil {
		t.Fatalf("UpsertItem: %v", err)
	}
	if err := env.store.UpsertMediaFile(ctx, db.MediaFile{
		ItemID: itemID, VFSPath: "/movies/indexed.mkv", Size: 14, Container: "mkv",
	}); err != nil {
		t.Fatalf("UpsertMediaFile: %v", err)
	}
	if err := env.store.UpsertIgnoredPath(ctx, db.IgnoredPath{
		VFSPath: "/movies/SciFi", LibraryID: lib.ID, Reason: "ignore folder",
	}); err != nil {
		t.Fatalf("UpsertIgnoredPath: %v", err)
	}

	// List /movies
	resp, raw := env.do(http.MethodGet, "/api/finlist/vfs/list?path=/movies", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /vfs/list status %d: %s", resp.StatusCode, string(raw))
	}
	var listRes struct {
		Path    string          `json:"path"`
		Entries []panelVFSEntry `json:"entries"`
	}
	if err := json.Unmarshal(raw, &listRes); err != nil {
		t.Fatalf("unmarshal vfs list: %v", err)
	}
	if listRes.Path != "/movies" || len(listRes.Entries) != 3 {
		t.Fatalf("unexpected vfs list: %+v", listRes)
	}
	// First entry must be directory SciFi (dirs sorted first).
	if !listRes.Entries[0].IsDir || listRes.Entries[0].Name != "SciFi" || !listRes.Entries[0].Ignored {
		t.Fatalf("expected ignored SciFi dir first, got %+v", listRes.Entries[0])
	}
	byName := map[string]panelVFSEntry{}
	for _, e := range listRes.Entries {
		byName[e.Name] = e
	}
	if !byName["indexed.mkv"].IsVideo || !byName["indexed.mkv"].Indexed || byName["indexed.mkv"].ItemID != itemID {
		t.Fatalf("unexpected indexed.mkv entry: %+v", byName["indexed.mkv"])
	}
	if byName["notes.txt"].IsVideo || byName["notes.txt"].Indexed {
		t.Fatalf("unexpected notes.txt entry: %+v", byName["notes.txt"])
	}

	// Ancestor directory ignore propagates to /movies/SciFi/ignored.mp4.
	resp, raw = env.do(http.MethodGet, "/api/finlist/vfs/list?path=/movies/SciFi", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /vfs/list SciFi status %d", resp.StatusCode)
	}
	_ = json.Unmarshal(raw, &listRes)
	if len(listRes.Entries) != 1 || !listRes.Entries[0].Ignored {
		t.Fatalf("expected child of ignored dir to be marked ignored: %+v", listRes.Entries)
	}

	// Probing a directory -> 400; non-media file -> 400; missing file -> 404.
	resp, _ = env.do(http.MethodPost, "/api/finlist/vfs/probe", env.adminToken, map[string]string{"path": "/movies/SciFi"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("probe dir: got %d, want 400", resp.StatusCode)
	}
	resp, _ = env.do(http.MethodPost, "/api/finlist/vfs/probe", env.adminToken, map[string]string{"path": "/movies/indexed.mkv"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("probe invalid mkv: got %d, want 400", resp.StatusCode)
	}
	resp, _ = env.do(http.MethodPost, "/api/finlist/vfs/probe", env.adminToken, map[string]string{"path": "/movies/missing.mp4"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("probe missing file: got %d, want 404", resp.StatusCode)
	}

	// If ffmpeg + ffprobe are available on PATH, verify real sparse probe end-to-end!
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		if _, err := exec.LookPath("ffprobe"); err == nil {
			realMP4 := filepath.Join(moviesDir, "real.mp4")
			cmd := exec.Command("ffmpeg",
				"-y", "-f", "lavfi", "-i", "testsrc=duration=1:size=160x120:rate=24",
				"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
				"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
				"-c:a", "aac", "-shortest", realMP4,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg generate real.mp4: %v\n%s", err, string(out))
			}

			resp, raw = env.do(http.MethodPost, "/api/finlist/vfs/probe", env.adminToken, map[string]string{"path": "/movies/real.mp4"})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("POST /vfs/probe real.mp4 status %d: %s", resp.StatusCode, string(raw))
			}
			var pr panelVFSProbeResponse
			if err := json.Unmarshal(raw, &pr); err != nil {
				t.Fatalf("unmarshal probe result: %v", err)
			}
			if pr.Path != "/movies/real.mp4" || pr.Container != "mp4" || pr.RangeRequests <= 0 || pr.BytesRead <= 0 || len(pr.Streams) < 2 {
				t.Fatalf("unexpected probe result: %+v", pr)
			}

			// Also test remote HTTP Range probing (NewHTTPRangeSource + must_proxy).
			mp4Data, err := os.ReadFile(realMP4)
			if err != nil {
				t.Fatalf("read real.mp4: %v", err)
			}
			rangeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.ServeContent(w, r, "remote.mp4", time.Unix(1700000000, 0), bytes.NewReader(mp4Data))
			}))
			defer rangeSrv.Close()

			if err := env.vfsMgr.Mount(config.MountConfig{
				Name:      "remote-mock",
				MountPath: "/remote",
				Type:      "mock",
				Proxy:     true,
			}, &mockRemoteDriver{
				name: "remote-mock",
				links: map[string]*vfs.Link{
					"/remote.mp4": {
						URL:         rangeSrv.URL + "/remote.mp4",
						Size:        int64(len(mp4Data)),
						ContentType: "video/mp4",
						MustProxy:   true,
					},
				},
			}); err != nil {
				t.Fatalf("Mount remote-mock: %v", err)
			}

			resp, raw = env.do(http.MethodPost, "/api/finlist/vfs/probe", env.adminToken, map[string]string{"path": "/remote/remote.mp4"})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("POST /vfs/probe remote.mp4 status %d: %s", resp.StatusCode, string(raw))
			}
			var rpr panelVFSProbeResponse
			if err := json.Unmarshal(raw, &rpr); err != nil {
				t.Fatalf("unmarshal remote probe result: %v", err)
			}
			if rpr.Path != "/remote/remote.mp4" || rpr.Container != "mp4" || !rpr.MustProxy || rpr.RangeRequests <= 0 || len(rpr.Streams) < 2 {
				t.Fatalf("unexpected remote probe result: %+v", rpr)
			}
		}
	}
}

func TestPanelMediaCurationImagesAndSubtitles(t *testing.T) {
	env := newPanelTestEnv(t, nil)
	ctx := context.Background()

	lib, err := env.store.CreateLibrary(ctx, db.Library{
		Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/movies"},
	})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}

	itemID := db.DeterministicID("item", "curate-movie")
	if err := env.store.UpsertItem(ctx, db.Item{
		ID: itemID, LibraryID: lib.ID, Type: "Movie", Name: "Orig Title",
		SortName: "Orig Title", Year: 2020,
	}); err != nil {
		t.Fatalf("UpsertItem: %v", err)
	}
	if err := env.store.UpsertMediaFile(ctx, db.MediaFile{
		ItemID: itemID, VFSPath: "/movies/orig.mp4", Size: 4096, Container: "mp4", Bitrate: 1000000,
	}); err != nil {
		t.Fatalf("UpsertMediaFile: %v", err)
	}
	if err := env.store.ReplaceSubtitles(ctx, itemID, []db.Subtitle{
		{
			StreamIndex: 2,
			VFSPath:     "/movies/orig.srt",
			Format:      "srt",
			Language:    "eng",
			Title:       "English",
		},
	}); err != nil {
		t.Fatalf("ReplaceSubtitles: %v", err)
	}
	subs, err := env.store.ListSubtitles(ctx, itemID)
	if err != nil || len(subs) != 1 {
		t.Fatalf("ListSubtitles: %v (len=%d)", err, len(subs))
	}
	subID := subs[0].ID

	// GET /api/finlist/media?filter=missing_images
	resp, raw := env.do(http.MethodGet, "/api/finlist/media?filter=missing_images&q=Orig", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /media status %d: %s", resp.StatusCode, string(raw))
	}
	var mediaRes struct {
		Total int                `json:"total"`
		Items []db.AdminMediaRow `json:"items"`
	}
	if err := json.Unmarshal(raw, &mediaRes); err != nil {
		t.Fatalf("unmarshal media: %v", err)
	}
	if mediaRes.Total != 1 || len(mediaRes.Items) != 1 || mediaRes.Items[0].ID != itemID || mediaRes.Items[0].SubtitleCount != 1 {
		t.Fatalf("unexpected media list: %+v", mediaRes)
	}

	// GET /api/finlist/items/{id}
	resp, raw = env.do(http.MethodGet, "/api/finlist/items/"+itemID, env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /items/%s status %d: %s", itemID, resp.StatusCode, string(raw))
	}
	var detail struct {
		Item      db.Item       `json:"item"`
		MediaFile *db.MediaFile `json:"media_file"`
		Subtitles []db.Subtitle `json:"subtitles"`
		Images    []db.Image    `json:"images"`
		Genres    []string      `json:"genres"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("unmarshal item detail: %v", err)
	}
	if detail.Item.Name != "Orig Title" || detail.MediaFile == nil || len(detail.Subtitles) != 1 {
		t.Fatalf("unexpected item detail: %+v", detail)
	}

	// PATCH /api/finlist/items/{id} -> updates metadata & auto-locks edited fields.
	resp, raw = env.do(http.MethodPatch, "/api/finlist/items/"+itemID, env.adminToken, map[string]any{
		"name":     "Curated Title",
		"overview": "Handwritten overview",
		"year":     2025,
		"genres":   []string{"Sci-Fi", "Drama"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /items/%s status %d: %s", itemID, resp.StatusCode, string(raw))
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("unmarshal patched item: %v", err)
	}
	if detail.Item.Name != "Curated Title" || detail.Item.MetadataSource != "manual" || len(detail.Genres) != 2 {
		t.Fatalf("unexpected patched item: %+v", detail)
	}
	if !detail.Item.HasLockedField("name") || !detail.Item.HasLockedField("overview") || !detail.Item.HasLockedField("genres") {
		t.Fatalf("expected edited fields to be auto-locked, got %v", detail.Item.LockedFields)
	}

	// Unlock all fields.
	resp, raw = env.do(http.MethodPatch, "/api/finlist/items/"+itemID, env.adminToken, map[string]any{
		"unlock_all": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH unlock_all status %d: %s", resp.StatusCode, string(raw))
	}
	_ = json.Unmarshal(raw, &detail)
	if len(detail.Item.LockedFields) != 0 {
		t.Fatalf("expected locked_fields empty after unlock_all, got %v", detail.Item.LockedFields)
	}

	// POST /api/finlist/items/{id}/reprobe
	resp, raw = env.do(http.MethodPost, "/api/finlist/items/"+itemID+"/reprobe", env.adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /items/%s/reprobe status %d: %s", itemID, resp.StatusCode, string(raw))
	}
	env.scanner.extMu.Lock()
	reprobeCalls := env.scanner.reprobeCalls
	reprobeID := env.scanner.lastReprobeID
	env.scanner.extMu.Unlock()
	if reprobeCalls != 1 || reprobeID != itemID {
		t.Fatalf("expected ReprobeItem(%q) called once, got calls=%d id=%q", itemID, reprobeCalls, reprobeID)
	}

	// POST /api/finlist/items/{id}/images: helper to upload multipart form.
	uploadImage := func(imgType, filename string, data []byte) (*http.Response, []byte) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("type", imgType)
		fw, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		_, _ = fw.Write(data)
		_ = mw.Close()

		req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/finlist/items/"+itemID+"/images", &body)
		if err != nil {
			t.Fatalf("NewRequest upload: %v", err)
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("X-Emby-Token", env.adminToken)
		resp, err := env.ts.Client().Do(req)
		if err != nil {
			t.Fatalf("upload image: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	// Reject non-image payload.
	resp, _ = uploadImage("Primary", "evil.txt", []byte("not an image at all"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("text upload: got %d, want 400", resp.StatusCode)
	}

	// Reject unsupported image type.
	resp, _ = uploadImage("Logo", "logo.png", encodeTestPNG(t, 20, 20))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("Logo upload: got %d, want 400", resp.StatusCode)
	}

	// Upload valid Primary PNG.
	resp, raw = uploadImage("Primary", "poster.png", encodeTestPNG(t, 100, 150))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Primary PNG upload status %d: %s", resp.StatusCode, string(raw))
	}
	var imgRes struct {
		Image db.Image `json:"image"`
	}
	if err := json.Unmarshal(raw, &imgRes); err != nil {
		t.Fatalf("unmarshal uploaded image: %v", err)
	}
	wantPath := filepath.Join(env.cfg.Server.CacheDir, "images", "custom", itemID+"_Primary.png")
	if !imgRes.Image.IsLocked || imgRes.Image.SourceType != "custom" || imgRes.Image.LocalPath != wantPath || imgRes.Image.Width != 100 || imgRes.Image.Height != 150 {
		t.Fatalf("unexpected uploaded Primary image: %+v", imgRes.Image)
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("custom image file missing at %s: %v", wantPath, err)
	}

	// Verify Jellyfin image endpoint serves the custom uploaded Primary image.
	imgGetResp, _ := env.do(http.MethodGet, "/Items/"+itemID+"/Images/Primary", "", nil)
	if imgGetResp.StatusCode != http.StatusOK || imgGetResp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("GET /Items/%s/Images/Primary: status=%d ct=%q", itemID, imgGetResp.StatusCode, imgGetResp.Header.Get("Content-Type"))
	}

	// Upload valid Backdrop JPEG.
	resp, raw = uploadImage("Backdrop", "backdrop.jpg", encodeTestJPEG(t, 320, 180))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Backdrop JPEG upload status %d: %s", resp.StatusCode, string(raw))
	}
	_ = json.Unmarshal(raw, &imgRes)
	if !imgRes.Image.IsLocked || imgRes.Image.ImageType != "Backdrop" || !strings.HasSuffix(imgRes.Image.LocalPath, itemID+"_Backdrop.jpg") {
		t.Fatalf("unexpected uploaded Backdrop image: %+v", imgRes.Image)
	}

	// PATCH /api/finlist/subtitles/{id}
	resp, raw = env.do(http.MethodPatch, "/api/finlist/subtitles/"+subID, env.adminToken, map[string]any{
		"language":   "zho",
		"title":      "简体中文",
		"is_default": true,
		"is_forced":  true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /subtitles/%s status %d: %s", subID, resp.StatusCode, string(raw))
	}
	var subRes struct {
		Subtitle db.Subtitle `json:"subtitle"`
	}
	if err := json.Unmarshal(raw, &subRes); err != nil {
		t.Fatalf("unmarshal subtitle patch: %v", err)
	}
	if subRes.Subtitle.Language != "zho" || subRes.Subtitle.Title != "简体中文" || !subRes.Subtitle.IsDefault || !subRes.Subtitle.IsForced {
		t.Fatalf("unexpected patched subtitle: %+v", subRes.Subtitle)
	}
}
