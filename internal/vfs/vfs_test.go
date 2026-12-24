package vfs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"github.com/qbisi/finlist/internal/config"
)

type memTokenStore struct {
	mu      sync.Mutex
	records map[string]storedToken
	saves   int
}

type storedToken struct {
	seedHash     string
	refreshToken string
	accessToken  string
	expiresAt    time.Time
}

func newMemTokenStore() *memTokenStore {
	return &memTokenStore{records: make(map[string]storedToken)}
}

func (s *memTokenStore) LoadOAuthToken(_ context.Context, mountName, seedHash string) (string, string, time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[mountName]
	if !ok || rec.seedHash != seedHash {
		return "", "", time.Time{}, false, nil
	}
	return rec.refreshToken, rec.accessToken, rec.expiresAt, true, nil
}

func (s *memTokenStore) SaveOAuthToken(_ context.Context, mountName, seedHash, refreshToken, accessToken string, expiresAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saves++
	s.records[mountName] = storedToken{
		seedHash:     seedHash,
		refreshToken: refreshToken,
		accessToken:  accessToken,
		expiresAt:    expiresAt,
	}
	return nil
}

func TestLocalDriverAndProxyServeAndOpenRange(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "Movies")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	videoPath := filepath.Join(sub, "Demo.mkv")
	if err := os.WriteFile(videoPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	drv, err := NewLocalDriver(config.MountConfig{
		Name:    "local-test",
		Type:    "local",
		RootDir: dir,
	})
	if err != nil {
		t.Fatalf("NewLocalDriver: %v", err)
	}

	ctx := context.Background()
	entries, err := drv.List(ctx, "/")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "Movies" || !entries[0].IsDir {
		t.Fatalf("unexpected root entries: %+v", entries)
	}

	obj, err := drv.Get(ctx, "/Movies/Demo.mkv")
	if err != nil {
		t.Fatalf("Get file: %v", err)
	}
	if obj.Size != int64(len(payload)) || obj.MimeType != "video/x-matroska" {
		t.Fatalf("unexpected obj: %+v", obj)
	}
	fp1 := obj.Fingerprint()
	if fp1 == "" || fp1 != obj.Fingerprint() {
		t.Fatalf("expected deterministic non-empty fingerprint, got %q", fp1)
	}
	objMod := obj
	objMod.Size++
	if objMod.Fingerprint() == fp1 {
		t.Fatalf("expected fingerprint to change when size changes")
	}

	// Path traversal must stay confined within rootDir.
	if _, err := drv.Get(ctx, "/../../etc/passwd"); !IsNotFound(err) {
		t.Fatalf("expected ErrNotFound for confined traversal, got %v", err)
	}

	link, err := drv.Link(ctx, obj)
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if link.LocalPath != videoPath || !link.MustProxy {
		t.Fatalf("unexpected local link: %+v", link)
	}

	// ServeLink local Range 206.
	req := httptest.NewRequest(http.MethodGet, "/Videos/1/stream.mkv", nil)
	req.Header.Set("Range", "bytes=10-19")
	rec := httptest.NewRecorder()
	if err := ServeLink(rec, req, link); err != nil {
		t.Fatalf("ServeLink local: %v", err)
	}
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d", rec.Code)
	}
	if rec.Body.String() != "abcdefghij" {
		t.Fatalf("unexpected range body: %q", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "video/x-matroska" {
		t.Fatalf("expected video/x-matroska, got %q", ct)
	}

	// OpenRange on local link.
	rc, err := OpenRange(ctx, link, 5, 10)
	if err != nil {
		t.Fatalf("OpenRange local: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "56789abcde" {
		t.Fatalf("unexpected OpenRange bytes: %q", string(got))
	}
}

func TestOneDriveTokenRotationConcurrentMutexCustomHostAnd429(t *testing.T) {
	store := newMemTokenStore()
	var refreshCalls atomic.Int32
	var list429Sent atomic.Bool

	nowVal := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowVal
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/common/oauth2/v2.0/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// Public client: client_secret and redirect_uri must NOT be sent when empty.
			if r.Form.Has("client_secret") {
				t.Errorf("unexpected client_secret in public client refresh")
			}
			if r.Form.Has("redirect_uri") {
				t.Errorf("unexpected redirect_uri when config RedirectURI is empty")
			}
			n := refreshCalls.Add(1)
			// Small sleep to prove concurrent goroutines serialize through tokenMu.
			time.Sleep(30 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token_type":    "Bearer",
				"expires_in":    3600,
				"access_token":  fmt.Sprintf("od-access-%d", n),
				"refresh_token": fmt.Sprintf("od-refresh-rotated-%d", n),
			})
		case strings.HasPrefix(r.URL.Path, "/v1.0/sites/site-123/drive/root:/Media:/children"):
			if sel := r.URL.Query().Get("$select"); strings.Contains(sel, "@microsoft.graph.") {
				t.Errorf("invalid OData annotation in $select: %q", sel)
			}
			if r.Header.Get("Authorization") != "Bearer od-access-1" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]string{"code": "InvalidAuthenticationToken", "message": "expired"},
				})
				return
			}
			if list429Sent.CompareAndSwap(false, true) {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":                   "item-1",
						"name":                 "Movie 1.mkv",
						"size":                 1024,
						"eTag":                 `"etag-1"`,
						"lastModifiedDateTime": "2026-12-20T00:00:00Z",
						"file":                 map[string]string{"mimeType": "application/octet-stream"},
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/v1.0/sites/site-123/drive/root:/Media/Movie%201.mkv:") ||
			strings.HasPrefix(r.URL.Path, "/v1.0/sites/site-123/drive/root:/Media/Movie 1.mkv:"):
			if r.URL.Query().Has("$select") {
				t.Errorf("expected Get/Link to omit $select so Graph returns @microsoft.graph.downloadUrl, got %q", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                          "item-1",
				"name":                        "Movie 1.mkv",
				"size":                        1024,
				"eTag":                        `"etag-1"`,
				"file":                        map[string]string{"mimeType": "application/octet-stream"},
				"@microsoft.graph.downloadUrl": "https://public.dm.files.1drv.com/y4m123/Movie%201.mkv?tempauth=abc",
			})
		default:
			t.Errorf("unexpected OneDrive request: %s %s", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.MountConfig{
		Name:         "od-sp",
		MountPath:    "/od",
		Type:         "onedrive",
		Region:       "global",
		ClientID:     "client-pub",
		RefreshToken: "seed-refresh-0",
		RootPath:     "/Media",
		IsSharePoint: true,
		SiteID:       "site-123",
		CustomHost:   "cdn.example.com",
	}

	drv, err := NewOneDriveDriver(cfg, store,
		WithOneDriveEndpoints(srv.URL, srv.URL),
		WithOneDriveNow(nowFn),
		WithOneDriveBackoffBase(5*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewOneDriveDriver: %v", err)
	}

	// Launch 8 concurrent List calls: mutex must coalesce token refresh to exactly 1 call!
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, err := drv.List(ctx, "/")
			if err != nil {
				errs <- err
				return
			}
			if len(items) != 1 || items[0].Name != "Movie 1.mkv" {
				errs <- fmt.Errorf("unexpected items: %+v", items)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent List error: %v", err)
	}

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 OAuth refresh across 8 concurrent callers, got %d", got)
	}

	// Verify rotated refresh_token was persisted to TokenStore.
	rt, at, _, ok, err := store.LoadOAuthToken(ctx, "od-sp", SeedHash("seed-refresh-0"))
	if err != nil || !ok {
		t.Fatalf("expected persisted token in store, ok=%v err=%v", ok, err)
	}
	if rt != "od-refresh-rotated-1" || at != "od-access-1" {
		t.Fatalf("unexpected persisted tokens: rt=%q at=%q", rt, at)
	}

	// Link must rewrite CustomHost, set 35m TTL, infer MIME type, and default MustProxy=false.
	link, err := drv.Link(ctx, Obj{Path: "/Movie 1.mkv", Name: "Movie 1.mkv"})
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if link.MustProxy {
		t.Fatalf("expected MustProxy=false for default OneDrive")
	}
	if !strings.HasPrefix(link.URL, "https://cdn.example.com/y4m123/Movie%201.mkv?tempauth=abc") {
		t.Fatalf("expected custom_host rewrite, got %q", link.URL)
	}
	if !link.ExpiresAt.Equal(nowVal.Add(35 * time.Minute)) {
		t.Fatalf("expected 35m link TTL, got %v", link.ExpiresAt.Sub(nowVal))
	}
	if link.ContentType != "video/x-matroska" {
		t.Fatalf("expected inferred video/x-matroska, got %q", link.ContentType)
	}

	// Verify RedirectLink sets 302 + Referrer-Policy + Cache-Control.
	req := httptest.NewRequest(http.MethodGet, "/Videos/item-1/stream.mkv", nil)
	rec := httptest.NewRecorder()
	RedirectLink(rec, req, link)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 Found, got %d", rec.Code)
	}
	if rec.Header().Get("Location") != link.URL {
		t.Fatalf("unexpected Location: %q", rec.Header().Get("Location"))
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing Referrer-Policy: no-referrer")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing Cache-Control: no-store")
	}

	// Verify a fresh driver instance loads the persisted token from TokenStore without refreshing.
	drv2, err := NewOneDriveDriver(cfg, store, WithOneDriveEndpoints(srv.URL, srv.URL), WithOneDriveNow(nowFn))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drv2.List(ctx, "/"); err != nil {
		t.Fatalf("drv2.List: %v", err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected drv2 to reuse stored access token, refreshCalls=%d", got)
	}
}

func TestGDrive401Retry429BackoffShortcutAndRangeProxy(t *testing.T) {
	var tokenRefreshCount atomic.Int32
	var listAttempts atomic.Int32
	var forceAlways401 atomic.Bool

	// Secondary cross-origin server to prove Authorization header is stripped on redirect.
	mediaBytes := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")
	var crossOriginAuthHeader atomic.Value
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossOriginAuthHeader.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "movie.mkv", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), bytes.NewReader(mediaBytes))
	}))
	defer cdnSrv.Close()

	var apiSrv *httptest.Server
	apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/token":
			_ = r.ParseForm()
			if r.Form.Has("redirect_uri") {
				t.Errorf("gdrive refresh must NOT send redirect_uri")
			}
			n := tokenRefreshCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": fmt.Sprintf("gd-tok-%d", n),
				"expires_in":   3600,
			})

		case "/drive/v3/files":
			if r.URL.Query().Get("includeItemsFromAllDrives") != "true" || r.URL.Query().Get("supportsAllDrives") != "true" {
				t.Errorf("missing shared drives query params: %s", r.URL.RawQuery)
			}
			if forceAlways401.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 401, "message": "always unauthorized"}})
				return
			}
			attempt := listAttempts.Add(1)
			switch attempt {
			case 1:
				// First call: 401 -> must refresh and retry.
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 401, "message": "expired"}})
				return
			case 2:
				// Second call: 429 with Retry-After -> must backoff and retry.
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			case 3:
				// Third call: 403 userRateLimitExceeded -> must backoff and retry.
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    403,
						"message": "rate limit",
						"errors":  []map[string]string{{"reason": "userRateLimitExceeded"}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{
						"id":           "shortcut-1",
						"name":         "LinkedMovie.mkv",
						"mimeType":     gdShortcutMimeType,
						"modifiedTime": "2026-12-20T00:00:00Z",
						"shortcutDetails": map[string]string{
							"targetId":       "real-file-99",
							"targetMimeType": "video/x-matroska",
						},
					},
				},
			})

		case "/drive/v3/files/real-file-99":
			if r.URL.Query().Get("includeItemsFromAllDrives") != "true" || r.URL.Query().Get("supportsAllDrives") != "true" {
				t.Errorf("missing shared drives query params on file endpoint: %s", r.URL.RawQuery)
			}
			if r.URL.Query().Get("alt") == "media" {
				if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer gd-tok-") {
					http.Error(w, "missing bearer token", http.StatusUnauthorized)
					return
				}
				// Redirect to a different origin (cdnSrv) to verify Authorization stripping + Range forwarding.
				http.Redirect(w, r, cdnSrv.URL+"/blob/real-file-99", http.StatusFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "real-file-99",
				"name":         "OriginalName.mkv",
				"mimeType":     "application/octet-stream",
				"size":         fmt.Sprintf("%d", len(mediaBytes)),
				"modifiedTime": "2026-12-21T00:00:00Z",
				"md5Checksum":  "deadbeef",
			})

		default:
			t.Errorf("unexpected GDrive request: %s", r.URL.RequestURI())
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	nowVal := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	drv, err := NewGDriveDriver(config.MountConfig{
		Name:         "gd-main",
		MountPath:    "/gd",
		Type:         "gdrive",
		ClientID:     "gd-client",
		ClientSecret: "gd-secret",
		RefreshToken: "gd-refresh",
		RootFolderID: "root-folder",
	}, nil,
		WithGDriveEndpoints(apiSrv.URL+"/oauth2/token", apiSrv.URL+"/drive/v3"),
		WithGDriveNow(func() time.Time { return nowVal }),
		WithGDriveBackoffBase(5*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("NewGDriveDriver: %v", err)
	}

	ctx := context.Background()
	items, err := drv.List(ctx, "/")
	if err != nil {
		t.Fatalf("GDrive List: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}
	item := items[0]
	// Shortcut target resolution: visible name preserved, ID & size & ETag come from target!
	if item.Name != "LinkedMovie.mkv" || item.ID != "real-file-99" || item.Size != int64(len(mediaBytes)) || item.ETag != "deadbeef" {
		t.Fatalf("unexpected resolved shortcut obj: %+v", item)
	}

	link, err := drv.Link(ctx, item)
	if err != nil {
		t.Fatalf("GDrive Link: %v", err)
	}
	if !link.MustProxy {
		t.Fatalf("expected GDrive Link MustProxy=true")
	}
	if !link.ExpiresAt.Equal(nowVal.Add(45 * time.Minute)) {
		t.Fatalf("expected 45m GDrive link TTL, got %v", link.ExpiresAt.Sub(nowVal))
	}

	// ServeLink RFC 7233 Range proxy across cross-origin redirect.
	req := httptest.NewRequest(http.MethodGet, "/Videos/real-file-99/stream.mkv", nil)
	req.Header.Set("Range", "bytes=10-19")
	rec := httptest.NewRecorder()
	if err := ServeLink(rec, req, link); err != nil {
		t.Fatalf("ServeLink GDrive: %v", err)
	}
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d", rec.Code)
	}
	if rec.Body.String() != "ABCDEFGHIJ" {
		t.Fatalf("unexpected proxied range body: %q", rec.Body.String())
	}
	if rec.Header().Get("Content-Range") != fmt.Sprintf("bytes 10-19/%d", len(mediaBytes)) {
		t.Fatalf("unexpected Content-Range: %q", rec.Header().Get("Content-Range"))
	}
	if rec.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("missing Accept-Ranges: bytes")
	}
	if rec.Header().Get("Content-Type") != "video/x-matroska" {
		t.Fatalf("expected video/x-matroska inferred over octet-stream, got %q", rec.Header().Get("Content-Type"))
	}
	if gotAuth, _ := crossOriginAuthHeader.Load().(string); gotAuth != "" {
		t.Fatalf("expected Authorization header stripped on cross-origin redirect, got %q", gotAuth)
	}

	// OpenRange remote test.
	rc, err := OpenRange(ctx, link, 36, 10)
	if err != nil {
		t.Fatalf("OpenRange remote: %v", err)
	}
	defer rc.Close()
	tail, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if string(tail) != "0123456789" {
		t.Fatalf("unexpected remote OpenRange: %q", string(tail))
	}

	// Bounded 1x 401 retry: when server keeps returning 401, stop after 1 refresh!
	beforeRefresh := tokenRefreshCount.Load()
	forceAlways401.Store(true)
	_, err = drv.List(ctx, "/")
	if err == nil {
		t.Fatalf("expected error on persistent 401")
	}
	if delta := tokenRefreshCount.Load() - beforeRefresh; delta != 1 {
		t.Fatalf("expected bounded 1x refresh on persistent 401, got %d refreshes", delta)
	}
}

type mockDriver struct {
	name      string
	listCalls atomic.Int32
	linkCalls atomic.Int32
	listDelay time.Duration
	failLink  atomic.Bool
	files     map[string][]Obj
	linkTTL   time.Duration
}

func (m *mockDriver) Name() string { return m.name }
func (m *mockDriver) Type() string { return "mock" }

func (m *mockDriver) List(ctx context.Context, relPath string) ([]Obj, error) {
	m.listCalls.Add(1)
	if m.listDelay > 0 {
		if err := sleepWithContext(ctx, m.listDelay); err != nil {
			return nil, err
		}
	}
	items, ok := m.files[CleanPath(relPath)]
	if !ok {
		return nil, ErrNotFound
	}
	out := make([]Obj, len(items))
	copy(out, items)
	return out, nil
}

func (m *mockDriver) Get(_ context.Context, relPath string) (Obj, error) {
	clean := CleanPath(relPath)
	if clean == "/" {
		return Obj{ID: "/", Name: "/", Path: "/", IsDir: true}, nil
	}
	parent := CleanPath(filepath.ToSlash(filepath.Dir(clean)))
	for _, o := range m.files[parent] {
		if CleanPath(o.Path) == clean {
			return o, nil
		}
	}
	return Obj{}, ErrNotFound
}

func (m *mockDriver) Link(_ context.Context, obj Obj) (*Link, error) {
	m.linkCalls.Add(1)
	if m.failLink.Load() {
		return nil, errors.New("upstream unavailable")
	}
	ttl := m.linkTTL
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return &Link{
		URL:       fmt.Sprintf("https://%s.example.com%s", m.name, obj.Path),
		ExpiresAt: time.Now().Add(ttl),
		Size:      obj.Size,
	}, nil
}

func TestAliasUnionDedupAndFailover(t *testing.T) {
	v := NewEmpty()

	srcA := &mockDriver{
		name: "srcA",
		files: map[string][]Obj{
			"/": {
				{ID: "a1", Name: "Shared.mkv", Path: "/Shared.mkv", Size: 1000},
				{ID: "a2", Name: "OnlyA.mkv", Path: "/OnlyA.mkv", Size: 2000},
			},
		},
	}
	srcB := &mockDriver{
		name: "srcB",
		files: map[string][]Obj{
			"/": {
				{ID: "b1", Name: "Shared.mkv", Path: "/Shared.mkv", Size: 9999},
				{ID: "b2", Name: "OnlyB.mkv", Path: "/OnlyB.mkv", Size: 3000},
			},
		},
	}

	if err := v.Mount(config.MountConfig{Name: "a", MountPath: "/src/a", Type: "mock"}, srcA); err != nil {
		t.Fatal(err)
	}
	if err := v.Mount(config.MountConfig{Name: "b", MountPath: "/src/b", Type: "mock"}, srcB); err != nil {
		t.Fatal(err)
	}

	// Single-group union using "movies:/real/path"
	aliasFirstCfg := config.MountConfig{
		Name:      "union-first",
		MountPath: "/movies",
		Type:      "alias",
		Targets:   []string{"movies:/src/a", "movies:/src/b"},
		Policy:    "first",
	}
	aliasFirst, err := NewAliasDriver(aliasFirstCfg, v)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Mount(aliasFirstCfg, aliasFirst); err != nil {
		t.Fatal(err)
	}

	// Multi-group alias using mixed "/real/path" and "name:/real/path"
	aliasMultiCfg := config.MountConfig{
		Name:      "multi",
		MountPath: "/multi",
		Type:      "alias",
		Targets:   []string{"alpha:/src/a", "/src/b"},
		Policy:    "random",
	}
	aliasMulti, err := NewAliasDriver(aliasMultiCfg, v)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Mount(aliasMultiCfg, aliasMulti); err != nil {
		t.Fatal(err)
	}

	// Random union alias for load balancing test
	aliasRandCfg := config.MountConfig{
		Name:      "union-rand",
		MountPath: "/rand",
		Type:      "alias",
		Targets:   []string{"pool:/src/a", "pool:/src/b"},
		Policy:    "random",
	}
	aliasRand, err := NewAliasDriver(aliasRandCfg, v)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Mount(aliasRandCfg, aliasRand); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. First-wins List deduplication.
	list, err := v.List(ctx, "/movies")
	if err != nil {
		t.Fatalf("List /movies: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 deduplicated items, got %d: %+v", len(list), list)
	}
	byName := map[string]Obj{}
	for _, o := range list {
		byName[o.Name] = o
	}
	if byName["Shared.mkv"].Size != 1000 || byName["Shared.mkv"].Path != "/movies/Shared.mkv" {
		t.Fatalf("expected first-wins metadata from srcA, got %+v", byName["Shared.mkv"])
	}

	// 2. First policy uses srcA, then fails over to srcB when srcA fails.
	link, err := v.Link(ctx, "/movies/Shared.mkv")
	if err != nil {
		t.Fatalf("Link first: %v", err)
	}
	if !strings.Contains(link.URL, "srcA.example.com") {
		t.Fatalf("expected srcA link, got %q", link.URL)
	}

	v.InvalidateAll()
	srcA.failLink.Store(true)
	linkFailover, err := v.Link(ctx, "/movies/Shared.mkv")
	if err != nil {
		t.Fatalf("Link failover: %v", err)
	}
	if !strings.Contains(linkFailover.URL, "srcB.example.com") {
		t.Fatalf("expected failover to srcB, got %q", linkFailover.URL)
	}

	// 3. Random policy distributes across both sources when both healthy.
	srcA.failLink.Store(false)
	seenA, seenB := false, false
	for range 40 {
		l, err := v.Link(ctx, "/rand/Shared.mkv")
		if err != nil {
			t.Fatalf("Link random: %v", err)
		}
		if strings.Contains(l.URL, "srcA.example.com") {
			seenA = true
		}
		if strings.Contains(l.URL, "srcB.example.com") {
			seenB = true
		}
	}
	if !seenA || !seenB {
		t.Fatalf("expected random policy to hit both targets (seenA=%v seenB=%v)", seenA, seenB)
	}

	// 4. Multi-group root lists virtual group folders ("alpha" and "b").
	multiRoot, err := v.List(ctx, "/multi")
	if err != nil {
		t.Fatalf("List /multi: %v", err)
	}
	if len(multiRoot) != 2 || multiRoot[0].Name != "alpha" || multiRoot[1].Name != "b" {
		t.Fatalf("unexpected /multi root: %+v", multiRoot)
	}
	alphaItems, err := v.List(ctx, "/multi/alpha")
	if err != nil || len(alphaItems) != 2 {
		t.Fatalf("unexpected /multi/alpha: items=%+v err=%v", alphaItems, err)
	}
}

func TestVFSVirtualDirsSingleflightCacheTTLAndWalk(t *testing.T) {
	nowVal := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowVal
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		nowVal = nowVal.Add(d)
		clockMu.Unlock()
	}

	v := NewEmpty(WithClock(nowFn))
	drv := &mockDriver{
		name:      "cloud-a",
		listDelay: 25 * time.Millisecond,
		linkTTL:   2 * time.Minute,
		files: map[string][]Obj{
			"/": {
				{ID: "d1", Name: "Sub", Path: "/Sub", IsDir: true},
				{ID: "f1", Name: "Root.mp4", Path: "/Root.mp4", Size: 50},
			},
			"/Sub": {
				{ID: "f2", Name: "Nested.mkv", Path: "/Sub/Nested.mkv", Size: 100},
			},
		},
	}

	if err := v.Mount(config.MountConfig{
		Name:      "cloud-a",
		MountPath: "/cloud/a",
		Type:      "mock",
		CacheTTL:  5 * time.Minute,
		LinkTTL:   30 * time.Minute,
		QPS:       100,
	}, drv); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// Virtual intermediate directories: "/" -> ["cloud"], "/cloud" -> ["a"].
	rootEntries, err := v.List(ctx, "/")
	if err != nil || len(rootEntries) != 1 || rootEntries[0].Path != "/cloud" || !rootEntries[0].IsDir {
		t.Fatalf("unexpected virtual root: %+v err=%v", rootEntries, err)
	}
	cloudEntries, err := v.List(ctx, "/cloud")
	if err != nil || len(cloudEntries) != 1 || cloudEntries[0].Path != "/cloud/a" {
		t.Fatalf("unexpected virtual /cloud: %+v err=%v", cloudEntries, err)
	}

	// Singleflight coalescing on 10 concurrent List calls.
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, err := v.List(ctx, "/cloud/a")
			if err != nil || len(items) != 2 {
				t.Errorf("concurrent List failed: len=%d err=%v", len(items), err)
			}
		}()
	}
	wg.Wait()
	if got := drv.listCalls.Load(); got != 1 {
		t.Fatalf("expected singleflight to coalesce 10 List calls into 1, got %d", got)
	}

	// InvalidateDir forces re-fetch.
	v.InvalidateDir("/cloud/a")
	if _, err := v.List(ctx, "/cloud/a"); err != nil {
		t.Fatal(err)
	}
	if got := drv.listCalls.Load(); got != 2 {
		t.Fatalf("expected 2nd driver List after InvalidateDir, got %d", got)
	}

	// Walk visits root + nested files deterministically.
	var walked []string
	err = v.Walk(ctx, "/cloud/a", func(obj Obj) error {
		walked = append(walked, obj.Path)
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	wantWalk := []string{"/cloud/a", "/cloud/a/Root.mp4", "/cloud/a/Sub", "/cloud/a/Sub/Nested.mkv"}
	if strings.Join(walked, ",") != strings.Join(wantWalk, ",") {
		t.Fatalf("unexpected walk order: got %v want %v", walked, wantWalk)
	}

	// Link cache respects shorter driver Link.ExpiresAt.
	drv.linkTTL = 0
	// Mount a second driver with deterministic short Link.ExpiresAt tied to nowFn.
	shortDrv := &clockLinkDriver{name: "short", now: nowFn, ttl: 1 * time.Minute}
	if err := v.Mount(config.MountConfig{
		Name:      "short",
		MountPath: "/short",
		Type:      "mock",
		LinkTTL:   30 * time.Minute,
	}, shortDrv); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Link(ctx, "/short/video.mp4"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Link(ctx, "/short/video.mp4"); err != nil {
		t.Fatal(err)
	}
	if shortDrv.linkCalls.Load() != 1 {
		t.Fatalf("expected link cache hit, calls=%d", shortDrv.linkCalls.Load())
	}
	advance(2 * time.Minute)
	if _, err := v.Link(ctx, "/short/video.mp4"); err != nil {
		t.Fatal(err)
	}
	if shortDrv.linkCalls.Load() != 2 {
		t.Fatalf("expected link re-fetch after Link.ExpiresAt, calls=%d", shortDrv.linkCalls.Load())
	}
}

type clockLinkDriver struct {
	name      string
	now       func() time.Time
	ttl       time.Duration
	linkCalls atomic.Int32
}

func (d *clockLinkDriver) Name() string { return d.name }
func (d *clockLinkDriver) Type() string { return "mock" }
func (d *clockLinkDriver) List(_ context.Context, _ string) ([]Obj, error) {
	return []Obj{{ID: "1", Name: "video.mp4", Path: "/video.mp4", Size: 10}}, nil
}
func (d *clockLinkDriver) Get(_ context.Context, relPath string) (Obj, error) {
	return Obj{ID: "1", Name: filepath.Base(relPath), Path: relPath, Size: 10}, nil
}
func (d *clockLinkDriver) Link(_ context.Context, obj Obj) (*Link, error) {
	d.linkCalls.Add(1)
	return &Link{
		URL:       "https://short.example.com" + obj.Path,
		ExpiresAt: d.now().Add(d.ttl),
	}, nil
}

func TestOAuthCLIHelpers(t *testing.T) {
	// 1. OneDrive Device Code Flow
	var pollCount atomic.Int32
	odSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/common/oauth2/v2.0/devicecode":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-code-1",
				"user_code":        "ABCD-1234",
				"verification_uri": "https://microsoft.com/devicelogin",
				"expires_in":       60,
				"interval":         1,
				"message":          "Visit microsoft.com/devicelogin and enter ABCD-1234",
			})
		case "/common/oauth2/v2.0/token":
			if pollCount.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token_type":    "Bearer",
				"access_token":  "od-cli-access",
				"refresh_token": "od-cli-refresh",
				"expires_in":    3600,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer odSrv.Close()

	var outBuf bytes.Buffer
	res, err := AuthOneDrive(context.Background(), OneDriveAuthOptions{
		ClientID:     "pub-client",
		OAuthBaseURL: odSrv.URL,
		Out:          &outBuf,
	})
	if err != nil {
		t.Fatalf("AuthOneDrive device code: %v", err)
	}
	if res.RefreshToken != "od-cli-refresh" || !strings.Contains(outBuf.String(), "ABCD-1234") {
		t.Fatalf("unexpected OneDrive CLI auth result: %+v out=%q", res, outBuf.String())
	}

	// 2. Google Drive local callback flow
	gdTokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("code") != "gd-auth-code-42" {
			http.Error(w, "wrong code", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token_type":    "Bearer",
			"access_token":  "gd-cli-access",
			"refresh_token": "gd-cli-refresh",
			"expires_in":    3600,
		})
	}))
	defer gdTokenSrv.Close()

	pr, pw := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type gdOutcome struct {
		res *OAuthResult
		err error
	}
	doneCh := make(chan gdOutcome, 1)
	go func() {
		r, e := AuthGDrive(ctx, GDriveAuthOptions{
			ClientID:     "gd-id",
			ClientSecret: "gd-sec",
			TokenURL:     gdTokenSrv.URL,
			Out:          pw,
		})
		_ = pw.Close()
		doneCh <- gdOutcome{res: r, err: e}
	}()

	// Read printed authorize URL, extract redirect_uri and state, and hit the callback endpoint.
	buf := make([]byte, 4096)
	n, err := pr.Read(buf)
	if err != nil {
		t.Fatalf("read prompt: %v", err)
	}
	prompt := string(buf[:n])
	var authURLStr string
	for _, line := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "https://") {
			authURLStr = strings.TrimSpace(line)
			break
		}
	}
	parsedAuth, err := url.Parse(authURLStr)
	if err != nil {
		t.Fatalf("parse auth url %q: %v", authURLStr, err)
	}
	cbURL := parsedAuth.Query().Get("redirect_uri") + "?code=gd-auth-code-42&state=" + url.QueryEscape(parsedAuth.Query().Get("state"))
	resp, err := http.Get(cbURL)
	if err != nil {
		t.Fatalf("hit local callback %q: %v", cbURL, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from callback, got %d", resp.StatusCode)
	}

	outcome := <-doneCh
	if outcome.err != nil {
		t.Fatalf("AuthGDrive: %v", outcome.err)
	}
	if outcome.res.RefreshToken != "gd-cli-refresh" {
		t.Fatalf("unexpected GDrive CLI auth result: %+v", outcome.res)
	}
}

func TestVFSNewAndHeadProxyAndGDriveForbiddenNoRetry(t *testing.T) {
	// 1. VFS.New wires local + alias mounts cleanly.
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir1, "A.mp4"), []byte("aaaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "B.webm"), []byte("bbbb"), 0o644); err != nil {
		t.Fatal(err)
	}

	v, err := New([]config.MountConfig{
		{Name: "union", MountPath: "/all", Type: "alias", Targets: []string{"all:/d1", "all:/d2"}, Policy: "first"},
		{Name: "d1", MountPath: "/d1", Type: "local", RootDir: dir1},
		{Name: "d2", MountPath: "/d2", Type: "local", RootDir: dir2},
	}, nil)
	if err != nil {
		t.Fatalf("vfs.New: %v", err)
	}
	ctx := context.Background()
	items, err := v.List(ctx, "/all")
	if err != nil || len(items) != 2 {
		t.Fatalf("unexpected /all items: %+v err=%v", items, err)
	}

	// 2. HEAD via ServeLink returns headers and empty body.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", "1234")
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("should-not-appear-on-head"))
		}
	}))
	defer up.Close()

	headReq := httptest.NewRequest(http.MethodHead, "/Videos/1/stream.mp4", nil)
	headRec := httptest.NewRecorder()
	if err := ServeLink(headRec, headReq, &Link{URL: up.URL + "/blob"}); err != nil {
		t.Fatalf("ServeLink HEAD: %v", err)
	}
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
		t.Fatalf("expected 200 with empty body for HEAD, got code=%d body=%d", headRec.Code, headRec.Body.Len())
	}
	if headRec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("expected inferred video/mp4 on HEAD, got %q", headRec.Header().Get("Content-Type"))
	}

	// 3. GDrive non-rate-limit 403 (insufficientFilePermissions) must NOT retry.
	var apiHits atomic.Int32
	gdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
			return
		}
		apiHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"code":    403,
				"message": "insufficient permissions",
				"errors":  []map[string]string{{"reason": "insufficientFilePermissions"}},
			},
		})
	}))
	defer gdSrv.Close()

	gd, err := NewGDriveDriver(config.MountConfig{
		Name:         "gd-403",
		ClientID:     "c",
		ClientSecret: "s",
		RefreshToken: "r",
	}, nil, WithGDriveEndpoints(gdSrv.URL+"/token", gdSrv.URL+"/drive/v3"), WithGDriveBackoffBase(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gd.List(ctx, "/"); err == nil {
		t.Fatalf("expected error on 403 insufficientFilePermissions")
	}
	if got := apiHits.Load(); got != 1 {
		t.Fatalf("expected non-rate-limit 403 to fail immediately without retry, got %d hits", got)
	}
}

