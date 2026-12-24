package vfs

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qbisi/finlist/internal/config"
)

func verifyCloud189Signature(t *testing.T, r *http.Request, expectedKey, secret string) {
	t.Helper()
	gotKey := r.Header.Get("SessionKey")
	if gotKey != expectedKey {
		t.Errorf("SessionKey = %q, want %q", gotKey, expectedKey)
	}
	gotDate := r.Header.Get("Date")
	if _, err := time.Parse(http.TimeFormat, gotDate); err != nil {
		t.Errorf("Date header %q is not RFC1123 GMT: %v", gotDate, err)
	}
	if r.Header.Get("Sign-Type") != "1" {
		t.Errorf("Sign-Type = %q, want 1", r.Header.Get("Sign-Type"))
	}
	if r.Header.Get("X-Request-ID") == "" {
		t.Errorf("missing X-Request-ID header")
	}
	if r.Header.Get("User-Agent") == "" {
		t.Errorf("missing User-Agent header")
	}
	if r.Header.Get("Accept") != "application/json;charset=UTF-8" {
		t.Errorf("Accept = %q, want application/json;charset=UTF-8", r.Header.Get("Accept"))
	}

	canonical := fmt.Sprintf("SessionKey=%s&Operate=%s&RequestURI=%s&Date=%s",
		gotKey, r.Method, r.URL.Path, gotDate)
	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write([]byte(canonical))
	wantSig := strings.ToUpper(hex.EncodeToString(mac.Sum(nil)))
	if gotSig := r.Header.Get("Signature"); gotSig != wantSig {
		t.Errorf("Signature = %q, want %q (canonical=%q)", gotSig, wantSig, canonical)
	}

	q := r.URL.Query()
	if q.Get("clientType") != cloud189PCClient || q.Get("version") != cloud189Version ||
		q.Get("channelId") != cloud189ChannelID || q.Get("rand") == "" {
		t.Errorf("missing or invalid clientSuffix query params: %s", r.URL.RawQuery)
	}
}

func TestCloud189UnauthorizedBootAndHotActivation(t *testing.T) {
	ctx := context.Background()
	store := newMemTokenStore()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/getSessionForPC.action":
			if r.URL.Query().Get("accessToken") != "hot-at-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"res_code":            0,
				"loginName":           "13800138000",
				"sessionKey":          "sk-hot",
				"sessionSecret":       "sec-hot-12345678",
				"familySessionKey":    "fsk-hot",
				"familySessionSecret": "fsec-hot-12345678",
			})
		case "/listFiles.action":
			verifyCloud189Signature(t, r, "sk-hot", "sec-hot-12345678")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"fileListAO": map[string]any{
					"count":      1,
					"folderList": []any{},
					"fileList": []map[string]any{
						{"id": 1001, "name": "Activated.mkv", "size": 2048, "md5": "abc123", "lastOpTime": "2026-01-15 12:30:00"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	drv, err := NewCloud189Driver(config.MountConfig{
		Name:      "c189-main",
		MountPath: "/189",
		Type:      "189pc",
	}, store, WithCloud189Endpoints(srv.URL, srv.URL))
	if err != nil {
		t.Fatalf("NewCloud189Driver unauthorized boot failed: %v", err)
	}

	st := drv.AuthStatus()
	if st.Authorized || !st.NeedsAuth || st.Type != "189pc" || st.CloudType != "personal" {
		t.Fatalf("unexpected unauthorized AuthStatus: %+v", st)
	}

	if _, err := drv.List(ctx, "/"); !errors.Is(err, ErrNotAuthenticated) {
		t.Fatalf("expected ErrNotAuthenticated from List, got %v", err)
	}
	if _, err := drv.Get(ctx, "/"); !errors.Is(err, ErrNotAuthenticated) {
		t.Fatalf("expected ErrNotAuthenticated from Get, got %v", err)
	}
	if _, err := drv.Link(ctx, Obj{ID: "1001", Name: "Activated.mkv"}); !errors.Is(err, ErrNotAuthenticated) {
		t.Fatalf("expected ErrNotAuthenticated from Link, got %v", err)
	}
	if err := drv.ExchangeAuthCode(ctx, "some-code", "", ""); !errors.Is(err, ErrOAuthUnsupported) {
		t.Fatalf("expected ErrOAuthUnsupported from ExchangeAuthCode, got %v", err)
	}
	if err := drv.SetToken(ctx, "", "", time.Time{}); !errors.Is(err, ErrInvalidOAuthInput) {
		t.Fatalf("expected ErrInvalidOAuthInput for empty SetToken, got %v", err)
	}

	// Hot-activate via SetToken
	if err := drv.SetToken(ctx, "hot-rt-1", "hot-at-1", time.Time{}); err != nil {
		t.Fatalf("SetToken failed: %v", err)
	}
	st = drv.AuthStatus()
	if !st.Authorized || st.NeedsAuth {
		t.Fatalf("expected Authorized=true after SetToken, got %+v", st)
	}

	// Verify persisted under seedHash=""
	rt, at, _, ok, err := store.LoadOAuthToken(ctx, "c189-main", "")
	if err != nil || !ok || rt != "hot-rt-1" || at != "hot-at-1" {
		t.Fatalf("expected persisted token in store, got rt=%q at=%q ok=%v err=%v", rt, at, ok, err)
	}

	// Immediately lists files without restart
	objs, err := drv.List(ctx, "/")
	if err != nil {
		t.Fatalf("List after SetToken failed: %v", err)
	}
	if len(objs) != 1 || objs[0].Name != "Activated.mkv" || objs[0].ID != "1001" || objs[0].ETag != "abc123" {
		t.Fatalf("unexpected objs after hot activation: %+v", objs)
	}
}

func TestCloud189PersonalPaginatedListGetAndLinkRedirect(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	const (
		sessionKey    = "personal-sk-001"
		sessionSecret = "personal-secret-0123456789"
	)

	var srv *httptest.Server
	var redirectProbeHits atomic.Int32
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/getSessionForPC.action":
			if r.URL.Query().Get("appId") != cloud189AppID || r.URL.Query().Get("accessToken") != "at-personal" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"res_code":      0,
				"sessionKey":    sessionKey,
				"sessionSecret": sessionSecret,
			})
		case "/listFiles.action":
			verifyCloud189Signature(t, r, sessionKey, sessionSecret)
			q := r.URL.Query()
			folderID := q.Get("folderId")
			pageNum := q.Get("pageNum")
			if q.Get("orderBy") != "filename" || q.Get("descending") != "false" || q.Get("iconOption") != "5" {
				t.Errorf("unexpected personal listFiles params: %s", r.URL.RawQuery)
			}
			switch {
			case folderID == "-11" && pageNum == "1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"fileListAO": map[string]any{
						"count": 3,
						"folderList": []map[string]any{
							{"id": "200", "name": "Movies", "lastOpTime": "2026-05-01 08:00:00"},
						},
						"fileList": []map[string]any{
							{"id": 101, "name": "Alpha.mkv", "size": 1024, "md5": "MD5ALPHA", "lastOpTime": "2026-05-02 09:00:00"},
						},
					},
				})
			case folderID == "-11" && pageNum == "2":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"fileListAO": map[string]any{
						"count":      3,
						"folderList": []any{},
						"fileList": []map[string]any{
							{"id": "102", "name": "Beta.mp4", "size": 4096, "md5": "MD5BETA", "createDate": "2026-05-03 10:00:00"},
						},
					},
				})
			case folderID == "200" && pageNum == "1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"fileListAO": map[string]any{
						"count":      1,
						"folderList": []any{},
						"fileList": []map[string]any{
							{"id": "301", "name": "Inception.mkv", "size": 99999, "md5": "MD5INC", "lastOpTime": "2026-05-04 20:00:00"},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"fileListAO": map[string]any{"count": 0, "folderList": []any{}, "fileList": []any{}},
				})
			}
		case "/getFileDownloadUrl.action":
			verifyCloud189Signature(t, r, sessionKey, sessionSecret)
			if r.URL.Query().Get("fileId") != "301" || r.URL.Query().Get("dt") != "3" || r.URL.Query().Get("flag") != "1" {
				t.Errorf("unexpected personal download params: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"fileDownloadUrl": srv.URL + "/dl-redirect?file=301&amp;sig=abc",
			})
		case "/dl-redirect":
			redirectProbeHits.Add(1)
			if r.URL.Query().Get("sig") != "abc" {
				t.Errorf("expected unescaped &amp; query param sig=abc, got %q", r.URL.RawQuery)
			}
			w.Header().Set("Location", "http://cdn.cloud189.invalid/media/Inception.mkv?expire=1780000000")
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := newMemTokenStore()
	_ = store.SaveOAuthToken(ctx, "c189-personal", "", "rt-personal", "at-personal", time.Time{})

	drv, err := NewCloud189Driver(config.MountConfig{
		Name:      "c189-personal",
		MountPath: "/189",
		Type:      "189pc",
		CloudType: "personal",
		Proxy:     false,
	}, store,
		WithCloud189Endpoints(srv.URL, srv.URL),
		WithCloud189Now(nowFn),
		WithCloud189PageSize(2),
	)
	if err != nil {
		t.Fatalf("NewCloud189Driver: %v", err)
	}

	// Paginated root listing (2 items on page 1 + 1 item on page 2)
	rootObjs, err := drv.List(ctx, "/")
	if err != nil {
		t.Fatalf("List(/): %v", err)
	}
	if len(rootObjs) != 3 {
		t.Fatalf("expected 3 items across 2 pages, got %d: %+v", len(rootObjs), rootObjs)
	}
	if !rootObjs[0].IsDir || rootObjs[0].Name != "Movies" || rootObjs[0].ID != "200" {
		t.Fatalf("unexpected folder obj[0]: %+v", rootObjs[0])
	}
	if rootObjs[1].ID != "101" || rootObjs[1].Size != 1024 || rootObjs[1].ETag != "MD5ALPHA" {
		t.Fatalf("unexpected file obj[1]: %+v", rootObjs[1])
	}
	// Verify CST (+08) -> UTC conversion on Beta.mp4 createDate fallback (2026-05-03 10:00:00 CST = 02:00:00 UTC)
	wantBetaTime := time.Date(2026, 5, 3, 2, 0, 0, 0, time.UTC)
	if !rootObjs[2].ModTime.Equal(wantBetaTime) {
		t.Fatalf("Beta.mp4 ModTime = %v, want %v", rootObjs[2].ModTime, wantBetaTime)
	}

	// Nested Get & ErrNotFound & ErrNotDir
	incObj, err := drv.Get(ctx, "/Movies/Inception.mkv")
	if err != nil {
		t.Fatalf("Get(/Movies/Inception.mkv): %v", err)
	}
	if incObj.ID != "301" || incObj.Size != 99999 || incObj.ETag != "MD5INC" {
		t.Fatalf("unexpected Inception obj: %+v", incObj)
	}
	if _, err := drv.Get(ctx, "/Movies/NoSuch.mkv"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if _, err := drv.List(ctx, "/Movies/Inception.mkv"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("expected ErrNotDir when listing file, got %v", err)
	}

	// Link redirect unwrapping (302 direct redirect mode, http->https upgrade on non-loopback CDN)
	link, err := drv.Link(ctx, incObj)
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if redirectProbeHits.Load() != 1 {
		t.Fatalf("expected 1 redirect probe hit, got %d", redirectProbeHits.Load())
	}
	wantURL := "https://cdn.cloud189.invalid/media/Inception.mkv?expire=1780000000"
	if link.URL != wantURL {
		t.Fatalf("Link.URL = %q, want %q", link.URL, wantURL)
	}
	if link.MustProxy {
		t.Fatal("expected MustProxy=false when cfg.Proxy=false")
	}
	if link.Size != 99999 {
		t.Fatalf("Link.Size = %d, want 99999", link.Size)
	}
	if !link.ExpiresAt.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("Link.ExpiresAt = %v, want %v", link.ExpiresAt, now.Add(10*time.Minute))
	}
}

func TestCloud189FamilyAutoResolveAndProxyMode(t *testing.T) {
	ctx := context.Background()

	const (
		famKey    = "family-sk-888"
		famSecret = "family-secret-9876543210"
	)

	var familyListCalls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/getSessionForPC.action":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"res_code":            0,
				"loginName":           "user_alpha@189.cn",
				"sessionKey":          "personal-sk-unused",
				"sessionSecret":       "personal-sec-unused",
				"familySessionKey":    famKey,
				"familySessionSecret": famSecret,
			})
		case "/family/manage/getFamilyList.action":
			familyListCalls.Add(1)
			verifyCloud189Signature(t, r, famKey, famSecret)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"familyInfoResp": []map[string]any{
					{"familyId": 11111, "remarkName": "other_family"},
					{"familyId": 22222, "remarkName": "user_alpha"},
				},
			})
		case "/family/file/listFiles.action":
			verifyCloud189Signature(t, r, famKey, famSecret)
			q := r.URL.Query()
			if q.Get("familyId") != "22222" {
				t.Errorf("familyId = %q, want 22222", q.Get("familyId"))
			}
			if q.Get("folderId") != "" || q.Get("orderBy") != "1" {
				t.Errorf("unexpected family listFiles query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"fileListAO": map[string]any{
					"count":      1,
					"folderList": []any{},
					"fileList": []map[string]any{
						{"id": "fam-file-1", "name": "FamilyVideo.mp4", "size": 55555, "md5": "FAMMD5"},
					},
				},
			})
		case "/family/file/getFileDownloadUrl.action":
			verifyCloud189Signature(t, r, famKey, famSecret)
			q := r.URL.Query()
			if q.Get("familyId") != "22222" || q.Get("fileId") != "fam-file-1" {
				t.Errorf("unexpected family download query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"fileDownloadUrl": srv.URL + "/fam-dl",
			})
		case "/fam-dl":
			w.Header().Set("Location", "https://cdn-fam.cloud189.invalid/FamilyVideo.mp4")
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := newMemTokenStore()
	_ = store.SaveOAuthToken(ctx, "c189-fam", "", "rt-fam", "at-fam", time.Time{})

	drv, err := NewCloud189Driver(config.MountConfig{
		Name:         "c189-fam",
		MountPath:    "/189fam",
		Type:         "189pc",
		CloudType:    "family",
		RootFolderID: "-11", // normalized to "" for family cloud
		Proxy:        true,
	}, store, WithCloud189Endpoints(srv.URL, srv.URL))
	if err != nil {
		t.Fatalf("NewCloud189Driver family: %v", err)
	}

	if st := drv.AuthStatus(); st.CloudType != "family" || !st.Authorized {
		t.Fatalf("unexpected family AuthStatus: %+v", st)
	}

	objs, err := drv.List(ctx, "/")
	if err != nil {
		t.Fatalf("family List(/): %v", err)
	}
	if len(objs) != 1 || objs[0].Name != "FamilyVideo.mp4" {
		t.Fatalf("unexpected family objs: %+v", objs)
	}

	link, err := drv.Link(ctx, objs[0])
	if err != nil {
		t.Fatalf("family Link: %v", err)
	}
	if link.URL != "https://cdn-fam.cloud189.invalid/FamilyVideo.mp4" || !link.MustProxy {
		t.Fatalf("unexpected family link (must have MustProxy=true): %+v", link)
	}
	// Family ID was cached after initial auto-resolve.
	if familyListCalls.Load() != 1 {
		t.Fatalf("expected getFamilyList called once, got %d", familyListCalls.Load())
	}
}

func TestCloud189ConcurrentInvalidSessionRefreshAndTokenRotation(t *testing.T) {
	ctx := context.Background()
	store := newMemTokenStore()

	var (
		refreshCalls atomic.Int32
		sessionCalls atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/oauth2/refreshToken.do":
			refreshCalls.Add(1)
			_ = r.ParseForm()
			if r.Form.Get("clientId") != cloud189AppID ||
				r.Form.Get("grantType") != "refresh_token" ||
				r.Form.Get("format") != "json" ||
				r.Form.Get("refreshToken") != "rt-old" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"res_code": "InvalidRefreshToken"})
				return
			}
			// Small delay to guarantee overlapping concurrent callers contend on tokenMu.
			time.Sleep(25 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accessToken":  "at-rotated",
				"refreshToken": "rt-rotated",
				"expiresIn":    3600,
			})
		case "/getSessionForPC.action":
			sessionCalls.Add(1)
			at := r.URL.Query().Get("accessToken")
			if at == "at-old" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"res_code":    cloud189InvalidOpenToken,
					"res_message": "open token expired",
				})
				return
			}
			if at == "at-rotated" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"res_code":      0,
					"sessionKey":    "sk-new",
					"sessionSecret": "sec-new-12345678",
				})
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "/listFiles.action":
			if r.Header.Get("SessionKey") == "sk-old" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"res_code":    cloud189InvalidSessionKey,
					"res_message": "session expired",
				})
				return
			}
			verifyCloud189Signature(t, r, "sk-new", "sec-new-12345678")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"fileListAO": map[string]any{
					"count":      1,
					"folderList": []any{},
					"fileList": []map[string]any{
						{"id": "99", "name": "Recovered.mkv", "size": 512},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	drv, err := NewCloud189Driver(config.MountConfig{
		Name:         "c189-rotate",
		MountPath:    "/189rot",
		Type:         "189pc",
		RefreshToken: "rt-old",
	}, store, WithCloud189Endpoints(srv.URL, srv.URL))
	if err != nil {
		t.Fatalf("NewCloud189Driver: %v", err)
	}

	// Pre-populate stale in-memory session and stale access token to force InvalidSessionKey -> UserInvalidOpenToken -> refreshToken.do.
	drv.tokenMu.Lock()
	drv.accessToken = "at-old"
	drv.sessionKey = "sk-old"
	drv.sessionSecret = "sec-old-12345678"
	drv.tokenMu.Unlock()

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			objs, err := drv.List(ctx, "/")
			if err != nil {
				errs <- err
				return
			}
			if len(objs) != 1 || objs[0].Name != "Recovered.mkv" {
				errs <- fmt.Errorf("unexpected objs: %+v", objs)
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent List failed: %v", err)
	}

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 refreshToken.do call under mutex, got %d", got)
	}

	rt, at, exp, ok, err := store.LoadOAuthToken(ctx, "c189-rotate", SeedHash("rt-old"))
	if err != nil || !ok {
		t.Fatalf("expected rotated token persisted in store, ok=%v err=%v", ok, err)
	}
	if rt != "rt-rotated" || at != "at-rotated" || exp.IsZero() {
		t.Fatalf("unexpected persisted rotated token: rt=%q at=%q exp=%v", rt, at, exp)
	}
}

func TestCloud189BoundedRetryOnPersistent401(t *testing.T) {
	ctx := context.Background()
	var listAttempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/oauth2/refreshToken.do":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accessToken":  "at-2",
				"refreshToken": "rt-2",
			})
		case "/getSessionForPC.action":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"res_code":      0,
				"sessionKey":    "sk-always-rejected",
				"sessionSecret": "sec-always-rejected",
			})
		case "/listFiles.action":
			listAttempts.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"errorCode":"InvalidSessionKey"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	drv, err := NewCloud189Driver(config.MountConfig{
		Name:         "c189-bound",
		MountPath:    "/189bound",
		Type:         "189pc",
		RefreshToken: "rt-1",
	}, nil, WithCloud189Endpoints(srv.URL, srv.URL))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := drv.List(ctx, "/"); err == nil {
		t.Fatal("expected error when session is persistently rejected")
	}
	if got := listAttempts.Load(); got != 2 {
		t.Fatalf("expected strictly bounded 1x retry (2 total list attempts), got %d", got)
	}
}

func TestAuth189QRCodeFlow(t *testing.T) {
	ctx := context.Background()
	var pollStep atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/portal/unifyLoginForPC.action":
			q := r.URL.Query()
			if q.Get("appId") != cloud189AppID || q.Get("clientType") != cloud189ClientType {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`<html><script>
var lt = "LT-MOCK-123";
var paramId = "PARAM-MOCK-456";
var reqId = "REQ-MOCK-789";
</script></html>`))
		case "/api/logbox/oauth2/getUUID.do":
			_ = r.ParseForm()
			if r.Form.Get("appId") != cloud189AppID {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uuid":       "https://e.dlife.cn/qr/mock-uuid-1",
				"encodeuuid": "https%3A%2F%2Fe.dlife.cn%2Fqr%2Fmock-uuid-1",
				"encryuuid":  "ENCRY-UUID-1",
			})
		case "/api/logbox/oauth2/qrcodeLoginState.do":
			_ = r.ParseForm()
			if r.Header.Get("Reqid") != "REQ-MOCK-789" || r.Header.Get("lt") != "LT-MOCK-123" {
				t.Errorf("missing QR headers Reqid=%q lt=%q", r.Header.Get("Reqid"), r.Header.Get("lt"))
			}
			if r.Form.Get("appId") != cloud189AppID ||
				r.Form.Get("paramId") != "PARAM-MOCK-456" ||
				r.Form.Get("uuid") != "https://e.dlife.cn/qr/mock-uuid-1" ||
				r.Form.Get("encryuuid") != "ENCRY-UUID-1" ||
				r.Form.Get("date") == "" ||
				r.Form.Get("timeStamp") == "" {
				t.Errorf("unexpected qrcodeLoginState form: %v", r.Form)
			}
			step := pollStep.Add(1)
			switch step {
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]any{"status": -106, "msg": "waiting"})
			case 2:
				_ = json.NewEncoder(w).Encode(map[string]any{"status": -11002, "msg": "scanned"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status":      0,
					"redirectUrl": "https://api.cloud.189.cn/callback?code=qr-ok-999",
				})
			}
		case "/getSessionForPC.action":
			if r.Method != http.MethodPost {
				t.Errorf("expected POST for QR getSessionForPC, got %s", r.Method)
			}
			if r.URL.Query().Get("redirectURL") != "https://api.cloud.189.cn/callback?code=qr-ok-999" {
				t.Errorf("unexpected redirectURL: %q", r.URL.Query().Get("redirectURL"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"res_code":            0,
				"accessToken":         "qr-access-token-1",
				"refreshToken":        "qr-refresh-token-1",
				"sessionKey":          "qr-sk-1",
				"sessionSecret":       "qr-sec-1",
				"familySessionKey":    "qr-fsk-1",
				"familySessionSecret": "qr-fsec-1",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	res, err := Auth189QRCode(ctx, Cloud189AuthOptions{
		AuthBaseURL:  srv.URL,
		APIBaseURL:   srv.URL,
		Out:          &out,
		PollInterval: 5 * time.Millisecond,
		Timeout:      5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Auth189QRCode failed: %v", err)
	}
	if res.AccessToken != "qr-access-token-1" || res.RefreshToken != "qr-refresh-token-1" {
		t.Fatalf("unexpected OAuthResult: %+v", res)
	}
	output := out.String()
	qrIdx := strings.IndexAny(output, "█▀▄")
	if qrIdx == -1 || !strings.Contains(output, "█") || !strings.Contains(output, "▀") || !strings.Contains(output, "▄") {
		t.Fatalf("expected rendered terminal Unicode QR blocks in output:\n%s", output)
	}
	wantImageURL := "/api/logbox/oauth2/image.do?uuid=https%3A%2F%2Fe.dlife.cn%2Fqr%2Fmock-uuid-1&REQID=REQ-MOCK-789"
	imgIdx := strings.Index(output, wantImageURL)
	if imgIdx == -1 {
		t.Fatalf("expected single-encoded QR Image URL %q in output:\n%s", wantImageURL, output)
	}
	if strings.Contains(output, "%253A") {
		t.Fatalf("unexpected double-URL-encoded uuid (%%253A) in output:\n%s", output)
	}
	if qrIdx >= imgIdx {
		t.Fatalf("expected terminal QR code to be printed before QR Image URL (qrIdx=%d, imgIdx=%d)", qrIdx, imgIdx)
	}
	scanIdx := strings.Index(output, "https://e.dlife.cn/qr/mock-uuid-1")
	if scanIdx == -1 {
		t.Fatalf("expected QR Scan Link in output:\n%s", output)
	}
	if qrIdx >= scanIdx {
		t.Fatalf("expected terminal QR code to be printed before QR Scan Link (qrIdx=%d, scanIdx=%d)", qrIdx, scanIdx)
	}
	if !strings.Contains(output, "QR code scanned!") {
		t.Fatalf("expected scanned notice in output:\n%s", output)
	}
}

func TestBuildCloud189QRImageURL(t *testing.T) {
	const (
		authBase = "https://open.e.189.cn"
		rawUUID  = "https://e.dlife.cn/qr/abc?x=1&y=2"
		encUUID  = "https%3A%2F%2Fe.dlife.cn%2Fqr%2Ffallback"
		reqID    = "REQ-123"
	)

	got := buildCloud189QRImageURL(authBase, rawUUID, encUUID, reqID)
	want := "https://open.e.189.cn/api/logbox/oauth2/image.do?uuid=https%3A%2F%2Fe.dlife.cn%2Fqr%2Fabc%3Fx%3D1%26y%3D2&REQID=REQ-123"
	if got != want {
		t.Fatalf("buildCloud189QRImageURL(uuid) = %q, want %q", got, want)
	}
	if strings.Contains(got, "%253A") {
		t.Fatalf("unexpected double-encoding in %q", got)
	}

	gotFallback := buildCloud189QRImageURL(authBase, "", encUUID, reqID)
	wantFallback := "https://open.e.189.cn/api/logbox/oauth2/image.do?uuid=https%3A%2F%2Fe.dlife.cn%2Fqr%2Ffallback&REQID=REQ-123"
	if gotFallback != wantFallback {
		t.Fatalf("buildCloud189QRImageURL(fallback) = %q, want %q", gotFallback, wantFallback)
	}
	if strings.Contains(gotFallback, "%253A") {
		t.Fatalf("unexpected double-encoding in fallback %q", gotFallback)
	}
}

func TestAuth189QRCodeExpired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/portal/unifyLoginForPC.action":
			_, _ = w.Write([]byte(`lt = "LT1"; paramId = "P1"; reqId = "R1";`))
		case "/api/logbox/oauth2/getUUID.do":
			_ = json.NewEncoder(w).Encode(map[string]any{"uuid": "U1", "encodeuuid": "E1", "encryuuid": "X1"})
		case "/api/logbox/oauth2/qrcodeLoginState.do":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": -11001, "msg": "expired"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	_, err := Auth189QRCode(context.Background(), Cloud189AuthOptions{
		AuthBaseURL:  srv.URL,
		APIBaseURL:   srv.URL,
		Out:          &out,
		PollInterval: 5 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired error, got %v", err)
	}
}
