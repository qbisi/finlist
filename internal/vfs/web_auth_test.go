package vfs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image/png"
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

func waitForSessionStatus(t *testing.T, mgr *WebAuthManager, sessionID, wantStatus string, timeout time.Duration) *WebAuthSessionView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *WebAuthSessionView
	for time.Now().Before(deadline) {
		v, ok := mgr.Get(sessionID)
		if ok {
			last = v
			if v.Status == wantStatus {
				return v
			}
			if (v.Status == WebAuthStatusError || v.Status == WebAuthStatusExpired || v.Status == WebAuthStatusAuthorized) && v.Status != wantStatus {
				t.Fatalf("session %s reached unexpected terminal status %q (want %q): %+v", sessionID, v.Status, wantStatus, v)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for session %s status %q (last=%+v)", sessionID, wantStatus, last)
	return nil
}

func assertNoSecretsInView(t *testing.T, view *WebAuthSessionView, secrets ...string) {
	t.Helper()
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("marshal WebAuthSessionView: %v", err)
	}
	s := string(raw)
	for _, secret := range secrets {
		if secret != "" && strings.Contains(s, secret) {
			t.Fatalf("WebAuthSessionView JSON leaked secret %q: %s", secret, s)
		}
	}
}

func TestWebAuth189PCQRFlowAndHotActivation(t *testing.T) {
	ctx := context.Background()
	store := newMemTokenStore()

	const (
		secretAccess  = "c189-web-at-secret-123"
		secretRefresh = "c189-web-rt-secret-456"
		secretSessKey = "c189-sk-secret"
		secretSessSec = "c189-sec-secret-12345678"
	)

	var phase atomic.Int32 // 0: -106 pending, 1: -11002 scanned, 2: 0 confirmed
	var pollHits atomic.Int32
	var sawCookie atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/portal/unifyLoginForPC.action":
			http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "c189-cookie-1", Path: "/"})
			_, _ = w.Write([]byte(`<html><script>
var lt = "LT-WEB-1";
var paramId = "PARAM-WEB-2";
var reqId = "REQ-WEB-3";
</script></html>`))
		case "/api/logbox/oauth2/getUUID.do":
			if c, err := r.Cookie("JSESSIONID"); err == nil && c.Value == "c189-cookie-1" {
				sawCookie.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uuid":       "https://e.dlife.cn/qr/web-uuid-1",
				"encodeuuid": "https%3A%2F%2Fe.dlife.cn%2Fqr%2Fweb-uuid-1",
				"encryuuid":  "ENCRY-WEB-1",
			})
		case "/api/logbox/oauth2/qrcodeLoginState.do":
			_ = r.ParseForm()
			if r.Header.Get("Reqid") != "REQ-WEB-3" || r.Header.Get("lt") != "LT-WEB-1" {
				t.Errorf("unexpected QR poll headers: Reqid=%q lt=%q", r.Header.Get("Reqid"), r.Header.Get("lt"))
			}
			if r.Form.Get("uuid") != "https://e.dlife.cn/qr/web-uuid-1" || r.Form.Get("encryuuid") != "ENCRY-WEB-1" {
				t.Errorf("unexpected QR poll form: %v", r.Form)
			}
			pollHits.Add(1)
			switch phase.Load() {
			case 0:
				_ = json.NewEncoder(w).Encode(map[string]any{"status": -106, "msg": "waiting"})
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]any{"status": -11002, "msg": "scanned"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status":      0,
					"redirectUrl": "https://api.cloud.189.cn/callback?code=web-qr-ok",
				})
			}
		case "/getSessionForPC.action":
			q := r.URL.Query()
			if q.Get("redirectURL") == "https://api.cloud.189.cn/callback?code=web-qr-ok" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"res_code":            0,
					"accessToken":         secretAccess,
					"refreshToken":        secretRefresh,
					"sessionKey":          secretSessKey,
					"sessionSecret":       secretSessSec,
					"familySessionKey":    "fsk-1",
					"familySessionSecret": "fsec-1",
				})
				return
			}
			if q.Get("accessToken") == secretAccess {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"res_code":            0,
					"loginName":           "13800138000",
					"sessionKey":          secretSessKey,
					"sessionSecret":       secretSessSec,
					"familySessionKey":    "fsk-1",
					"familySessionSecret": "fsec-1",
				})
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "/listFiles.action":
			verifyCloud189Signature(t, r, secretSessKey, secretSessSec)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"fileListAO": map[string]any{
					"count":      1,
					"folderList": []any{},
					"fileList": []map[string]any{
						{"id": "501", "name": "Matrix.mkv", "size": 4096, "md5": "md5matrix", "lastOpTime": "2026-06-01 12:00:00"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	v, err := New([]config.MountConfig{
		{
			Name:      "c189-web",
			MountPath: "/189",
			Type:      "189pc",
			CloudType: "personal",
		},
	}, store, WithCloud189Options(WithCloud189Endpoints(srv.URL, srv.URL), WithCloud189WebBaseURL(srv.URL)))
	if err != nil {
		t.Fatalf("New VFS: %v", err)
	}

	// Verify mount starts unauthorized.
	st, err := v.MountStatus("c189-web")
	if err != nil || st.Authorized || !st.NeedsAuth {
		t.Fatalf("expected unauthorized mount initially, got %+v err=%v", st, err)
	}

	mgr := NewWebAuthManager(v)
	mgr.HTTPClient = srv.Client()
	mgr.Cloud189AuthBase = srv.URL
	mgr.Cloud189APIBase = srv.URL
	mgr.Cloud189WebBase = srv.URL
	mgr.PollInterval = 10 * time.Millisecond
	defer mgr.Close()

	view, err := mgr.Start(ctx, "c189-web", "")
	if err != nil {
		t.Fatalf("Start 189pc: %v", err)
	}
	if view.SessionID == "" || view.MountName != "c189-web" || view.Provider != "189pc" || view.Status != WebAuthStatusPending {
		t.Fatalf("unexpected initial 189pc view: %+v", view)
	}
	if !sawCookie.Load() {
		t.Fatalf("expected per-session cookie jar to forward JSESSIONID to getUUID.do")
	}

	// Verify QRDataURL is a valid 256x256 PNG data URL.
	const pngPrefix = "data:image/png;base64,"
	if !strings.HasPrefix(view.QRDataURL, pngPrefix) {
		t.Fatalf("expected QRDataURL to start with %q, got %q", pngPrefix, view.QRDataURL)
	}
	pngBytes, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(view.QRDataURL, pngPrefix))
	if err != nil {
		t.Fatalf("decode QRDataURL base64: %v", err)
	}
	cfgImg, err := png.DecodeConfig(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("QRDataURL is not valid PNG: %v", err)
	}
	if cfgImg.Width != 256 || cfgImg.Height != 256 {
		t.Fatalf("unexpected QR PNG dimensions %dx%d, want 256x256", cfgImg.Width, cfgImg.Height)
	}
	if !strings.Contains(view.QRImageURL, "/api/logbox/oauth2/image.do?uuid=https%3A%2F%2Fe.dlife.cn%2Fqr%2Fweb-uuid-1&REQID=REQ-WEB-3") {
		t.Fatalf("unexpected QRImageURL: %q", view.QRImageURL)
	}
	if strings.Contains(view.QRImageURL, "%253A") {
		t.Fatalf("QRImageURL appears double-encoded: %q", view.QRImageURL)
	}

	// Wait for at least one pending poll (-106).
	deadline := time.Now().Add(2 * time.Second)
	for pollHits.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got, ok := mgr.Get(view.SessionID); !ok || got.Status != WebAuthStatusPending {
		t.Fatalf("expected status pending during -106, got %+v ok=%v", got, ok)
	}

	// Advance to -11002 (scanned).
	phase.Store(1)
	scannedView := waitForSessionStatus(t, mgr, view.SessionID, WebAuthStatusScanned, 2*time.Second)
	assertNoSecretsInView(t, scannedView, secretAccess, secretRefresh, secretSessKey, secretSessSec)

	// Advance to 0 (confirmed -> exchange -> UpdateMountToken -> authorized).
	phase.Store(2)
	authView := waitForSessionStatus(t, mgr, view.SessionID, WebAuthStatusAuthorized, 2*time.Second)
	assertNoSecretsInView(t, authView, secretAccess, secretRefresh, secretSessKey, secretSessSec)

	// Verify mount hot-activation and TokenStore persistence.
	st, err = v.MountStatus("c189-web")
	if err != nil || !st.Authorized || st.NeedsAuth {
		t.Fatalf("expected Authorized=true after 189pc web auth, got %+v err=%v", st, err)
	}
	rt, at, _, ok, err := store.LoadOAuthToken(ctx, "c189-web", "")
	if err != nil || !ok || rt != secretRefresh || at != secretAccess {
		t.Fatalf("expected persisted 189pc tokens in store, got rt=%q at=%q ok=%v err=%v", rt, at, ok, err)
	}

	objs, err := v.List(ctx, "/189")
	if err != nil {
		t.Fatalf("List /189 after hot activation failed: %v", err)
	}
	if len(objs) != 1 || objs[0].Name != "Matrix.mkv" || objs[0].Path != "/189/Matrix.mkv" {
		t.Fatalf("unexpected objs from hot-activated 189pc mount: %+v", objs)
	}
}

func TestWebAuth189PCExpired(t *testing.T) {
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

	v, err := New([]config.MountConfig{
		{Name: "c189-exp", MountPath: "/189exp", Type: "189pc"},
	}, newMemTokenStore(), WithCloud189Options(WithCloud189Endpoints(srv.URL, srv.URL)))
	if err != nil {
		t.Fatalf("New VFS: %v", err)
	}

	mgr := NewWebAuthManager(v)
	mgr.HTTPClient = srv.Client()
	mgr.Cloud189AuthBase = srv.URL
	mgr.Cloud189APIBase = srv.URL
	mgr.Cloud189WebBase = srv.URL
	mgr.PollInterval = 10 * time.Millisecond
	defer mgr.Close()

	view, err := mgr.Start(context.Background(), "c189-exp", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitForSessionStatus(t, mgr, view.SessionID, WebAuthStatusExpired, 2*time.Second)

	st, err := v.MountStatus("c189-exp")
	if err != nil || st.Authorized {
		t.Fatalf("expected mount to stay unauthorized on expired QR, got %+v err=%v", st, err)
	}
}

func TestWebAuthOneDriveDeviceCodeFlowAndHotActivation(t *testing.T) {
	ctx := context.Background()
	store := newMemTokenStore()

	const (
		clientID     = "od-pub-client-id"
		clientSecret = "od-super-secret-client-val"
		deviceCode   = "od-secret-device-code-999"
		accessToken  = "od-web-access-token-secret"
		refreshToken = "od-web-refresh-token-secret"
	)

	var pollStep atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/common/oauth2/v2.0/devicecode":
			_ = r.ParseForm()
			if r.Form.Get("client_id") != clientID || r.Form.Get("scope") != defaultOneDriveAuthScopes {
				t.Errorf("unexpected devicecode form: %v", r.Form)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      deviceCode,
				"user_code":        "WXYZ-9876",
				"verification_uri": "https://microsoft.com/devicelogin",
				"expires_in":       900,
				"interval":         5,
				"message":          "Visit https://microsoft.com/devicelogin and enter code WXYZ-9876",
			})
		case "/common/oauth2/v2.0/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" ||
				r.Form.Get("client_id") != clientID ||
				r.Form.Get("device_code") != deviceCode ||
				r.Form.Get("client_secret") != clientSecret {
				t.Errorf("unexpected device_code token poll form: %v", r.Form)
			}
			switch pollStep.Add(1) {
			case 1:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
			case 2:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "slow_down"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token_type":    "Bearer",
					"access_token":  accessToken,
					"refresh_token": refreshToken,
					"expires_in":    3600,
				})
			}
		case "/v1.0/me/drive/root/children":
			if r.Header.Get("Authorization") != "Bearer "+accessToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":   "od-file-1",
						"name": "Inception.mkv",
						"size": 8192,
						"file": map[string]any{"mimeType": "video/x-matroska"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	v, err := New([]config.MountConfig{
		{
			Name:         "od-web",
			MountPath:    "/od",
			Type:         "onedrive",
			Region:       "global",
			ClientID:     clientID,
			ClientSecret: clientSecret,
		},
	}, store, WithOneDriveOptions(WithOneDriveEndpoints(srv.URL, srv.URL)))
	if err != nil {
		t.Fatalf("New VFS: %v", err)
	}

	mgr := NewWebAuthManager(v)
	mgr.HTTPClient = srv.Client()
	mgr.OneDriveOAuthBase = srv.URL
	mgr.PollInterval = 10 * time.Millisecond
	defer mgr.Close()

	view, err := mgr.Start(ctx, "od-web", "")
	if err != nil {
		t.Fatalf("Start onedrive: %v", err)
	}
	if view.Provider != "onedrive" || view.Status != WebAuthStatusPending ||
		view.VerificationURI != "https://microsoft.com/devicelogin" ||
		view.UserCode != "WXYZ-9876" || !strings.Contains(view.Message, "WXYZ-9876") {
		t.Fatalf("unexpected initial OneDrive view: %+v", view)
	}
	assertNoSecretsInView(t, view, deviceCode, clientSecret, accessToken, refreshToken)

	authView := waitForSessionStatus(t, mgr, view.SessionID, WebAuthStatusAuthorized, 2*time.Second)
	assertNoSecretsInView(t, authView, deviceCode, clientSecret, accessToken, refreshToken)
	if pollStep.Load() < 3 {
		t.Fatalf("expected at least 3 token poll calls (pending -> slow_down -> ok), got %d", pollStep.Load())
	}

	// Verify mount hot-activation and TokenStore persistence.
	st, err := v.MountStatus("od-web")
	if err != nil || !st.Authorized || st.NeedsAuth {
		t.Fatalf("expected Authorized=true after OneDrive web auth, got %+v err=%v", st, err)
	}
	rt, at, _, ok, err := store.LoadOAuthToken(ctx, "od-web", "")
	if err != nil || !ok || rt != refreshToken || at != accessToken {
		t.Fatalf("expected persisted OneDrive tokens, got rt=%q at=%q ok=%v err=%v", rt, at, ok, err)
	}

	objs, err := v.List(ctx, "/od")
	if err != nil {
		t.Fatalf("List /od after hot activation failed: %v", err)
	}
	if len(objs) != 1 || objs[0].Name != "Inception.mkv" || objs[0].Path != "/od/Inception.mkv" {
		t.Fatalf("unexpected objs from hot-activated OneDrive mount: %+v", objs)
	}
}

func TestWebAuthOneDriveExpiredToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/common/oauth2/v2.0/devicecode":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-exp",
				"user_code":        "EXP-1111",
				"verification_uri": "https://microsoft.com/devicelogin",
				"expires_in":       60,
				"interval":         1,
			})
		case "/common/oauth2/v2.0/token":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "expired_token"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	v, err := New([]config.MountConfig{
		{Name: "od-exp", MountPath: "/odexp", Type: "onedrive", ClientID: "cid-1"},
	}, newMemTokenStore(), WithOneDriveOptions(WithOneDriveEndpoints(srv.URL, srv.URL)))
	if err != nil {
		t.Fatalf("New VFS: %v", err)
	}

	mgr := NewWebAuthManager(v)
	mgr.HTTPClient = srv.Client()
	mgr.OneDriveOAuthBase = srv.URL
	mgr.PollInterval = 10 * time.Millisecond
	defer mgr.Close()

	view, err := mgr.Start(context.Background(), "od-exp", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitForSessionStatus(t, mgr, view.SessionID, WebAuthStatusExpired, 2*time.Second)
}

func TestWebAuthGDriveAwaitingCallback(t *testing.T) {
	ctx := context.Background()
	const (
		gdClientID     = "gd-client-123.apps.googleusercontent.com"
		gdClientSecret = "gd-secret-do-not-leak"
	)

	v, err := New([]config.MountConfig{
		{
			Name:         "gd-default",
			MountPath:    "/gd1",
			Type:         "gdrive",
			ClientID:     gdClientID,
			ClientSecret: gdClientSecret,
		},
		{
			Name:         "gd-configured",
			MountPath:    "/gd2",
			Type:         "gdrive",
			ClientID:     gdClientID,
			ClientSecret: gdClientSecret,
			RedirectURI:  "http://127.0.0.1:9999/oauth/cb",
		},
	}, newMemTokenStore())
	if err != nil {
		t.Fatalf("New VFS: %v", err)
	}

	mgr := NewWebAuthManager(v)
	defer mgr.Close()

	// 1. Default redirect URI when both arg and mount config are empty.
	view1, err := mgr.Start(ctx, "gd-default", "")
	if err != nil {
		t.Fatalf("Start gd-default: %v", err)
	}
	if view1.Provider != "gdrive" || view1.Status != WebAuthStatusAwaitingCallback ||
		view1.RedirectURI != defaultWebAuthGDriveRedirectURI {
		t.Fatalf("unexpected gdrive view1: %+v", view1)
	}
	assertNoSecretsInView(t, view1, gdClientSecret)

	u1, err := url.Parse(view1.AuthURL)
	if err != nil {
		t.Fatalf("parse AuthURL: %v", err)
	}
	q1 := u1.Query()
	if q1.Get("client_id") != gdClientID ||
		q1.Get("redirect_uri") != defaultWebAuthGDriveRedirectURI ||
		q1.Get("access_type") != "offline" ||
		q1.Get("prompt") != "consent" ||
		q1.Get("response_type") != "code" ||
		q1.Get("state") == "" {
		t.Fatalf("unexpected AuthURL query params: %v", q1)
	}

	// 2. Configured RedirectURI fallback.
	view2, err := mgr.Start(ctx, "gd-configured", "")
	if err != nil {
		t.Fatalf("Start gd-configured: %v", err)
	}
	if view2.RedirectURI != "http://127.0.0.1:9999/oauth/cb" {
		t.Fatalf("expected configured RedirectURI, got %q", view2.RedirectURI)
	}

	// 3. Explicit redirectURI overrides mount config.
	view3, err := mgr.Start(ctx, "gd-configured", "http://127.0.0.1:12345/custom")
	if err != nil {
		t.Fatalf("Start gd-configured explicit: %v", err)
	}
	if view3.RedirectURI != "http://127.0.0.1:12345/custom" {
		t.Fatalf("expected explicit RedirectURI, got %q", view3.RedirectURI)
	}

	// Verify Get returns a defensive copy (mutating copy does not mutate stored state).
	fetched, ok := mgr.Get(view3.SessionID)
	if !ok {
		t.Fatalf("expected Get(%s) to succeed", view3.SessionID)
	}
	fetched.Status = "tampered"
	fetchedAgain, ok := mgr.Get(view3.SessionID)
	if !ok || fetchedAgain.Status != WebAuthStatusAwaitingCallback {
		t.Fatalf("expected stored session status unchanged, got %+v ok=%v", fetchedAgain, ok)
	}
}

func TestWebAuthErrorsGetMountConfigAndLazyPruning(t *testing.T) {
	dir := t.TempDir()
	v, err := New([]config.MountConfig{
		{
			Name:      "local-1",
			MountPath: "/local",
			Type:      "local",
			RootDir:   dir,
		},
		{
			Name:         "od-cfg",
			MountPath:    "/od",
			Type:         "onedrive",
			ClientID:     "od-cid",
			ClientSecret: "secret-should-be-redacted",
			RefreshToken: "refresh-should-be-redacted",
		},
		{
			Name:      "c189-cfg",
			MountPath: "/189",
			Type:      "189pc",
		},
		{
			Name:         "gd-prune",
			MountPath:    "/gd",
			Type:         "gdrive",
			ClientID:     "gd-cid",
			ClientSecret: "gd-secret",
		},
	}, newMemTokenStore())
	if err != nil {
		t.Fatalf("New VFS: %v", err)
	}

	// GetMountConfig redacts secrets and populates defaults.
	odCfg, ok := v.GetMountConfig("od-cfg")
	if !ok {
		t.Fatalf("expected GetMountConfig(od-cfg) ok=true")
	}
	if odCfg.Type != "onedrive" || odCfg.ClientID != "od-cid" || odCfg.Region != "global" {
		t.Fatalf("unexpected odCfg: %+v", odCfg)
	}
	if odCfg.ClientSecret != "" || odCfg.RefreshToken != "" {
		t.Fatalf("expected secrets redacted in GetMountConfig, got secret=%q rt=%q", odCfg.ClientSecret, odCfg.RefreshToken)
	}

	c189Cfg, ok := v.GetMountConfig("c189-cfg")
	if !ok || c189Cfg.CloudType != "personal" {
		t.Fatalf("unexpected c189Cfg: %+v ok=%v", c189Cfg, ok)
	}
	if _, ok := v.GetMountConfig("does-not-exist"); ok {
		t.Fatalf("expected GetMountConfig for missing mount to return false")
	}

	var mu sync.Mutex
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	mgr := NewWebAuthManager(v)
	mgr.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	mgr.retention = 1 * time.Minute
	defer mgr.Close()

	// Unknown mount -> ErrNoMount; local mount -> ErrOAuthUnsupported.
	if _, err := mgr.Start(context.Background(), "no-such-mount", ""); !errors.Is(err, ErrNoMount) {
		t.Fatalf("expected ErrNoMount, got %v", err)
	}
	if _, err := mgr.Start(context.Background(), "local-1", ""); !errors.Is(err, ErrOAuthUnsupported) {
		t.Fatalf("expected ErrOAuthUnsupported for local mount, got %v", err)
	}

	// Lazy expiration & pruning on Get.
	view, err := mgr.Start(context.Background(), "gd-prune", "")
	if err != nil {
		t.Fatalf("Start gd-prune: %v", err)
	}

	// Advance just past ExpiresAt -> transitions to expired and remains briefly observable.
	mu.Lock()
	now = view.ExpiresAt.Add(time.Second)
	mu.Unlock()
	expView, ok := mgr.Get(view.SessionID)
	if !ok || expView.Status != WebAuthStatusExpired {
		t.Fatalf("expected expired status after ExpiresAt, got %+v ok=%v", expView, ok)
	}

	// Advance past retention window -> lazily pruned.
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	if pruned, ok := mgr.Get(view.SessionID); ok || pruned != nil {
		t.Fatalf("expected expired session to be lazily pruned, got %+v ok=%v", pruned, ok)
	}

	// Cancel removes active session immediately.
	view2, err := mgr.Start(context.Background(), "gd-prune", "")
	if err != nil {
		t.Fatalf("Start gd-prune 2: %v", err)
	}
	mgr.Cancel(view2.SessionID)
	if _, ok := mgr.Get(view2.SessionID); ok {
		t.Fatalf("expected canceled session to be removed")
	}
}

type countingDriver struct {
	name      string
	listCalls atomic.Int32
	linkCalls atomic.Int32
}

func (d *countingDriver) Name() string { return d.name }
func (d *countingDriver) Type() string { return "mock" }
func (d *countingDriver) List(_ context.Context, _ string) ([]Obj, error) {
	d.listCalls.Add(1)
	return []Obj{
		{ID: d.name + "-1", Name: "movie.mkv", Path: "/movie.mkv", Size: 1024},
	}, nil
}
func (d *countingDriver) Get(_ context.Context, relPath string) (Obj, error) {
	if relPath == "/" {
		return Obj{ID: "root", Name: "/", Path: "/", IsDir: true}, nil
	}
	return Obj{ID: d.name + "-1", Name: "movie.mkv", Path: "/movie.mkv", Size: 1024}, nil
}
func (d *countingDriver) Link(_ context.Context, _ Obj) (*Link, error) {
	d.linkCalls.Add(1)
	return &Link{URL: "https://cdn.example.invalid/" + d.name + "/movie.mkv", Size: 1024}, nil
}

func TestClearMountCache(t *testing.T) {
	ctx := context.Background()
	v := NewEmpty()
	d1 := &countingDriver{name: "mount-1"}
	d2 := &countingDriver{name: "mount-2"}

	if err := v.Mount(config.MountConfig{Name: "mount-1", MountPath: "/m1", Type: "mock", CacheTTL: time.Hour, LinkTTL: time.Hour}, d1); err != nil {
		t.Fatalf("Mount m1: %v", err)
	}
	if err := v.Mount(config.MountConfig{Name: "mount-2", MountPath: "/m2", Type: "mock", CacheTTL: time.Hour, LinkTTL: time.Hour}, d2); err != nil {
		t.Fatalf("Mount m2: %v", err)
	}
	aliasCfg := config.MountConfig{Name: "alias-1", MountPath: "/all", Type: "alias", Targets: []string{"/m1"}, CacheTTL: time.Hour}
	aliasDrv, err := NewAliasDriver(aliasCfg, v)
	if err != nil {
		t.Fatalf("NewAliasDriver: %v", err)
	}
	if err := v.Mount(aliasCfg, aliasDrv); err != nil {
		t.Fatalf("Mount alias: %v", err)
	}

	// Non-existent mount returns ErrNotFound.
	if err := v.ClearMountCache("missing-mount"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing mount, got %v", err)
	}

	// Populate dir & link caches for m1, m2, and alias.
	if _, err := v.List(ctx, "/m1"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Link(ctx, "/m1/movie.mkv"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.List(ctx, "/m2"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Link(ctx, "/m2/movie.mkv"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.List(ctx, "/all"); err != nil {
		t.Fatal(err)
	}
	if d1.listCalls.Load() != 1 || d1.linkCalls.Load() != 1 || d2.listCalls.Load() != 1 || d2.linkCalls.Load() != 1 {
		t.Fatalf("unexpected initial call counts: d1=(%d,%d) d2=(%d,%d)",
			d1.listCalls.Load(), d1.linkCalls.Load(), d2.listCalls.Load(), d2.linkCalls.Load())
	}

	// Clear only mount-1 cache.
	if err := v.ClearMountCache("mount-1"); err != nil {
		t.Fatalf("ClearMountCache(mount-1): %v", err)
	}

	// mount-1 dir & link must re-fetch; alias must also re-fetch; mount-2 must stay cached.
	if _, err := v.List(ctx, "/m1"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Link(ctx, "/m1/movie.mkv"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.List(ctx, "/m2"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Link(ctx, "/m2/movie.mkv"); err != nil {
		t.Fatal(err)
	}
	if d1.listCalls.Load() != 2 || d1.linkCalls.Load() != 2 {
		t.Fatalf("expected mount-1 cache cleared (calls=2,2), got (%d,%d)", d1.listCalls.Load(), d1.linkCalls.Load())
	}
	if d2.listCalls.Load() != 1 || d2.linkCalls.Load() != 1 {
		t.Fatalf("expected mount-2 cache preserved (calls=1,1), got (%d,%d)", d2.listCalls.Load(), d2.linkCalls.Load())
	}
}

func TestWebAuthManagerCloseStopsGoroutinesCleanly(t *testing.T) {
	var c189Polls atomic.Int32
	var odPolls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/portal/unifyLoginForPC.action":
			_, _ = w.Write([]byte(`lt = "LT-CLOSE"; paramId = "P-CLOSE"; reqId = "R-CLOSE";`))
		case "/api/logbox/oauth2/getUUID.do":
			_ = json.NewEncoder(w).Encode(map[string]any{"uuid": "U-CLOSE", "encodeuuid": "U-CLOSE", "encryuuid": "X-CLOSE"})
		case "/api/logbox/oauth2/qrcodeLoginState.do":
			c189Polls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": -106, "msg": "waiting"})
		case "/common/oauth2/v2.0/devicecode":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-close",
				"user_code":        "CLOS-0001",
				"verification_uri": "https://microsoft.com/devicelogin",
				"expires_in":       600,
				"interval":         1,
			})
		case "/common/oauth2/v2.0/token":
			odPolls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	v, err := New([]config.MountConfig{
		{Name: "c189-close", MountPath: "/c189", Type: "189pc"},
		{Name: "od-close", MountPath: "/od", Type: "onedrive", ClientID: "cid-close"},
	}, newMemTokenStore(),
		WithCloud189Options(WithCloud189Endpoints(srv.URL, srv.URL)),
		WithOneDriveOptions(WithOneDriveEndpoints(srv.URL, srv.URL)),
	)
	if err != nil {
		t.Fatalf("New VFS: %v", err)
	}

	mgr := NewWebAuthManager(v)
	mgr.HTTPClient = srv.Client()
	mgr.Cloud189AuthBase = srv.URL
	mgr.Cloud189APIBase = srv.URL
	mgr.Cloud189WebBase = srv.URL
	mgr.OneDriveOAuthBase = srv.URL
	mgr.PollInterval = 10 * time.Millisecond

	s1, err := mgr.Start(context.Background(), "c189-close", "")
	if err != nil {
		t.Fatalf("Start c189-close: %v", err)
	}
	s2, err := mgr.Start(context.Background(), "od-close", "")
	if err != nil {
		t.Fatalf("Start od-close: %v", err)
	}

	// Wait until both background goroutines are actively polling.
	deadline := time.Now().Add(2 * time.Second)
	for (c189Polls.Load() < 1 || odPolls.Load() < 1) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if c189Polls.Load() < 1 || odPolls.Load() < 1 {
		t.Fatalf("expected active polling before Close, got c189=%d od=%d", c189Polls.Load(), odPolls.Load())
	}

	done := make(chan struct{})
	go func() {
		mgr.Close()
		mgr.Close() // verify idempotency
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WebAuthManager.Close() did not return promptly")
	}

	c189After := c189Polls.Load()
	odAfter := odPolls.Load()
	time.Sleep(40 * time.Millisecond)
	if c189Polls.Load() != c189After || odPolls.Load() != odAfter {
		t.Fatalf("polling continued after Close(): c189 %d->%d od %d->%d",
			c189After, c189Polls.Load(), odAfter, odPolls.Load())
	}

	if _, ok := mgr.Get(s1.SessionID); ok {
		t.Fatal("expected session s1 cleared after Close")
	}
	if _, ok := mgr.Get(s2.SessionID); ok {
		t.Fatal("expected session s2 cleared after Close")
	}
	if _, err := mgr.Start(context.Background(), "c189-close", ""); err == nil {
		t.Fatal("expected Start after Close to return an error")
	}
}

func TestWritableDriverReservedReadOnlyByDefault(t *testing.T) {
	// Verify WritableDriver interface contract compiles and no existing driver implements it yet.
	var _ WritableDriver = (WritableDriver)(nil)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	localDrv, err := NewLocalDriver(config.MountConfig{Name: "loc", Type: "local", RootDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := any(localDrv).(WritableDriver); ok {
		t.Fatal("expected LocalDriver to remain read-only by default")
	}
	odDrv, err := NewOneDriveDriver(config.MountConfig{Name: "od", Type: "onedrive", ClientID: "cid"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := any(odDrv).(WritableDriver); ok {
		t.Fatal("expected OneDriveDriver to remain read-only by default")
	}
	gdDrv, err := NewGDriveDriver(config.MountConfig{Name: "gd", Type: "gdrive", ClientID: "cid", ClientSecret: "sec"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := any(gdDrv).(WritableDriver); ok {
		t.Fatal("expected GDriveDriver to remain read-only by default")
	}
	c189Drv, err := NewCloud189Driver(config.MountConfig{Name: "c189", Type: "189pc"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := any(c189Drv).(WritableDriver); ok {
		t.Fatal("expected Cloud189Driver to remain read-only by default")
	}
}
