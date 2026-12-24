package vfs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/qbisi/finlist/internal/config"
	"github.com/skip2/go-qrcode"
)

const (
	// WebAuthStatusPending indicates a QR or device code session is awaiting user action.
	WebAuthStatusPending = "pending"
	// WebAuthStatusScanned indicates a 189pc QR code has been scanned and awaits phone confirmation.
	WebAuthStatusScanned = "scanned"
	// WebAuthStatusAwaitingCallback indicates a browser OAuth URL was generated and awaits callback code submission.
	WebAuthStatusAwaitingCallback = "awaiting_callback"
	// WebAuthStatusAuthorized indicates tokens were exchanged, persisted, and hot-activated on the mount.
	WebAuthStatusAuthorized = "authorized"
	// WebAuthStatusExpired indicates the authorization session timed out or the remote code expired.
	WebAuthStatusExpired = "expired"
	// WebAuthStatusError indicates the authorization session failed with an error.
	WebAuthStatusError = "error"

	defaultWebAuthGDriveRedirectURI = "http://127.0.0.1:53682/callback"
	defaultWebAuthGDriveTTL         = 10 * time.Minute
	defaultWebAuth189Timeout        = defaultCloud189AuthTimeout // 3m
	defaultWebAuthOneDriveMaxTTL    = 15 * time.Minute
	defaultWebAuthRetention         = 5 * time.Minute
)

// WebAuthSessionView is the public, JSON-serializable state of a web-initiated OAuth session.
// It intentionally excludes all secrets, tokens, and internal device/session credentials.
type WebAuthSessionView struct {
	SessionID       string    `json:"session_id"`
	MountName       string    `json:"mount_name"`
	Provider        string    `json:"provider"` // "189pc" | "onedrive" | "gdrive"
	Status          string    `json:"status"`   // "pending" | "scanned" | "awaiting_callback" | "authorized" | "expired" | "error"
	QRDataURL       string    `json:"qr_data_url,omitempty"`
	QRImageURL      string    `json:"qr_image_url,omitempty"`
	VerificationURI string    `json:"verification_uri,omitempty"`
	UserCode        string    `json:"user_code,omitempty"`
	AuthURL         string    `json:"auth_url,omitempty"`
	RedirectURI     string    `json:"redirect_uri,omitempty"`
	Message         string    `json:"message,omitempty"`
	Error           string    `json:"error,omitempty"`
	ExpiresAt       time.Time `json:"expires_at"`
}

type webAuthSession struct {
	view       WebAuthSessionView
	cancel     context.CancelFunc
	finishedAt time.Time
}

// WebAuthManager manages short-lived, in-memory web authorization sessions for
// 189pc QR login, OneDrive Device Code flow, and Google Drive OAuth callback URLs.
type WebAuthManager struct {
	HTTPClient        *http.Client
	OneDriveOAuthBase string
	Cloud189AuthBase  string
	Cloud189APIBase   string
	Cloud189WebBase   string
	PollInterval      time.Duration

	vfs       *VFS
	now       func() time.Time
	retention time.Duration

	mu       sync.Mutex
	closed   bool
	sessions map[string]*webAuthSession
	wg       sync.WaitGroup
}

// NewWebAuthManager creates a WebAuthManager bound to vfsMgr.
func NewWebAuthManager(vfsMgr *VFS) *WebAuthManager {
	return &WebAuthManager{
		vfs:       vfsMgr,
		now:       time.Now,
		retention: defaultWebAuthRetention,
		sessions:  make(map[string]*webAuthSession),
	}
}

// Start initiates a web-based authorization session for mountName.
// For 189pc and onedrive mounts, a bounded background polling goroutine is started
// that hot-activates the mount via VFS.UpdateMountToken upon confirmation.
// For gdrive mounts, a CSRF-protected authorization URL is returned immediately with
// status "awaiting_callback".
func (m *WebAuthManager) Start(ctx context.Context, mountName string, redirectURI string) (*WebAuthSessionView, error) {
	if m == nil || m.vfs == nil {
		return nil, errors.New("vfs: web auth manager is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return nil, errors.New("vfs: web auth manager is closed")
	}

	entry := m.vfs.findMountByName(mountName)
	if entry == nil {
		return nil, fmt.Errorf("%w: mount %q", ErrNoMount, mountName)
	}
	mountCfg, ok := m.vfs.GetMountConfig(entry.cfg.Name)
	if !ok {
		return nil, fmt.Errorf("%w: mount %q", ErrNoMount, mountName)
	}

	// Snapshot configurable fields before spawning any background goroutine.
	httpClient := m.HTTPClient
	pollInterval := m.PollInterval
	odOAuthBase := strings.TrimRight(strings.TrimSpace(m.OneDriveOAuthBase), "/")
	c189AuthBase := strings.TrimRight(strings.TrimSpace(m.Cloud189AuthBase), "/")
	c189APIBase := strings.TrimRight(strings.TrimSpace(m.Cloud189APIBase), "/")
	c189WebBase := strings.TrimRight(strings.TrimSpace(m.Cloud189WebBase), "/")

	switch strings.ToLower(strings.TrimSpace(mountCfg.Type)) {
	case "189pc":
		return m.startCloud189(ctx, mountCfg, httpClient, pollInterval, c189AuthBase, c189APIBase, c189WebBase)
	case "onedrive":
		clientSecret := strings.TrimSpace(entry.cfg.ClientSecret)
		return m.startOneDrive(ctx, mountCfg, clientSecret, httpClient, pollInterval, odOAuthBase)
	case "gdrive":
		serviceAccountFile := strings.TrimSpace(entry.cfg.ServiceAccountFile)
		return m.startGDrive(mountCfg, serviceAccountFile, redirectURI)
	default:
		return nil, fmt.Errorf("%w: mount %q (type %s)", ErrOAuthUnsupported, mountCfg.Name, mountCfg.Type)
	}
}

// Get returns a thread-safe copy of the session view for sessionID, lazily pruning
// expired sessions.
func (m *WebAuthManager) Get(sessionID string) (*WebAuthSessionView, bool) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return nil, false
	}
	now := m.now()

	m.mu.Lock()
	toCancel := m.pruneLocked(now)
	s, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		cancelAll(toCancel)
		return nil, false
	}
	if !s.view.ExpiresAt.IsZero() && now.After(s.view.ExpiresAt) && isActiveWebAuthStatus(s.view.Status) {
		s.view.Status = WebAuthStatusExpired
		s.view.Message = "Authorization session expired"
		s.finishedAt = now
		if s.cancel != nil {
			toCancel = append(toCancel, s.cancel)
			s.cancel = nil
		}
	}
	cp := s.view
	m.mu.Unlock()

	cancelAll(toCancel)
	return &cp, true
}

// Cancel stops any active polling goroutine for sessionID and removes the session.
func (m *WebAuthManager) Cancel(sessionID string) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	if ok {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()
	if ok && s.cancel != nil {
		s.cancel()
	}
}

// Close cancels all active authorization polling goroutines and waits for them to exit.
// Close is safe to call multiple times.
func (m *WebAuthManager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	toCancel := make([]context.CancelFunc, 0, len(m.sessions))
	for id, s := range m.sessions {
		if s.cancel != nil {
			toCancel = append(toCancel, s.cancel)
			s.cancel = nil
		}
		delete(m.sessions, id)
	}
	m.mu.Unlock()

	cancelAll(toCancel)
	m.wg.Wait()
}

func (m *WebAuthManager) startCloud189(
	ctx context.Context,
	mountCfg config.MountConfig,
	baseClient *http.Client,
	pollInterval time.Duration,
	authBase, apiBase, webBase string,
) (*WebAuthSessionView, error) {
	if webBase == "" {
		if authBase != "" {
			webBase = authBase
		} else {
			webBase = defaultCloud189WebURL
		}
	}
	if authBase == "" {
		authBase = defaultCloud189AuthURL
	}
	if apiBase == "" {
		apiBase = defaultCloud189APIURL
	}
	if pollInterval <= 0 {
		pollInterval = defaultCloud189PollInterval
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("189pc web auth: create cookie jar: %w", err)
	}
	client := &http.Client{
		Timeout: 30 * time.Second,
		Jar:     jar,
	}
	if baseClient != nil {
		client.Transport = baseClient.Transport
		if baseClient.Timeout > 0 {
			client.Timeout = baseClient.Timeout
		}
		if baseClient.CheckRedirect != nil {
			client.CheckRedirect = baseClient.CheckRedirect
		}
	}

	baseParams, err := fetchCloud189QRBaseParams(ctx, client, webBase)
	if err != nil {
		return nil, err
	}
	qrInfo, err := fetchCloud189QRUUID(ctx, client, authBase, baseParams)
	if err != nil {
		return nil, err
	}
	pngBytes, err := qrcode.Encode(qrInfo.UUID, qrcode.Medium, 256)
	if err != nil {
		return nil, fmt.Errorf("189pc web auth: encode qr png: %w", err)
	}

	sessionID, err := randomHex(16)
	if err != nil {
		return nil, fmt.Errorf("189pc web auth: generate session id: %w", err)
	}

	now := m.now()
	expiresAt := now.Add(defaultWebAuth189Timeout)
	view := WebAuthSessionView{
		SessionID:  sessionID,
		MountName:  mountCfg.Name,
		Provider:   "189pc",
		Status:     WebAuthStatusPending,
		QRDataURL:  "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes),
		QRImageURL: buildCloud189QRImageURL(authBase, qrInfo.UUID, qrInfo.EncodeUUID, baseParams.ReqID),
		Message:    "Scan QR code with Tianyi Cloud Drive app",
		ExpiresAt:  expiresAt,
	}

	pollCtx, cancel := context.WithTimeout(context.Background(), defaultWebAuth189Timeout)
	if err := m.registerSession(sessionID, view, cancel, true); err != nil {
		cancel()
		return nil, err
	}

	go func() {
		defer m.wg.Done()
		defer cancel()
		m.pollCloud189Loop(pollCtx, sessionID, mountCfg.Name, client, authBase, apiBase, webBase, baseParams, qrInfo, pollInterval)
	}()

	cp := view
	return &cp, nil
}

func (m *WebAuthManager) pollCloud189Loop(
	ctx context.Context,
	sessionID string,
	mountName string,
	client *http.Client,
	authBase, apiBase, webBase string,
	base *cloud189QRLoginBaseParams,
	qr *cloud189QRUUIDResp,
	pollInterval time.Duration,
) {
	reqURL := authBase + "/api/logbox/oauth2/qrcodeLoginState.do"

	for {
		if err := sleepWithContext(ctx, pollInterval); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				m.finishSession(sessionID, WebAuthStatusExpired, "QR code expired, please try again", "")
			}
			return
		}

		now := m.now()
		form := url.Values{}
		form.Set("appId", cloud189AppID)
		form.Set("clientType", cloud189ClientType)
		form.Set("returnUrl", cloud189ReturnURL)
		form.Set("paramId", base.ParamID)
		form.Set("uuid", qr.UUID)
		form.Set("encryuuid", qr.EncryUUID)
		form.Set("date", formatCloud189QRDate(now))
		form.Set("timeStamp", strconv.FormatInt(now.UTC().UnixMilli(), 10))

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, strings.NewReader(form.Encode()))
		if err != nil {
			m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("189pc auth: build poll request: %v", err))
			return
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json;charset=UTF-8")
		req.Header.Set("Referer", authBase)
		req.Header.Set("Reqid", base.ReqID)
		req.Header.Set("lt", base.Lt)
		req.Header.Set("User-Agent", defaultCloud189UserAgent)

		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					m.finishSession(sessionID, WebAuthStatusExpired, "QR code expired, please try again", "")
				}
				return
			}
			m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("189pc auth: poll qrcodeLoginState: %v", err))
			return
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			if ctx.Err() != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					m.finishSession(sessionID, WebAuthStatusExpired, "QR code expired, please try again", "")
				}
				return
			}
			m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("189pc auth: read poll response: %v", readErr))
			return
		}
		if resp.StatusCode >= 400 {
			m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("189pc auth: qrcodeLoginState HTTP %d", resp.StatusCode))
			return
		}

		var state cloud189QRStateResp
		if err := json.Unmarshal(body, &state); err != nil {
			m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("189pc auth: decode poll response: %v", err))
			return
		}

		switch state.Status {
		case -106:
			m.updateSessionStatus(sessionID, WebAuthStatusPending, "Scan QR code with Tianyi Cloud Drive app")
		case -11002:
			m.updateSessionStatus(sessionID, WebAuthStatusScanned, "QR code scanned, confirm login on your phone")
		case 0:
			if strings.TrimSpace(state.RedirectURL) == "" {
				m.finishSession(sessionID, WebAuthStatusError, "", "189pc auth: login succeeded but redirectUrl is empty")
				return
			}
			res, err := exchangeCloud189RedirectURL(ctx, client, apiBase, webBase, state.RedirectURL)
			if err != nil {
				if ctx.Err() != nil {
					if errors.Is(ctx.Err(), context.DeadlineExceeded) {
						m.finishSession(sessionID, WebAuthStatusExpired, "QR code expired, please try again", "")
					}
					return
				}
				m.finishSession(sessionID, WebAuthStatusError, "", err.Error())
				return
			}
			if err := m.vfs.UpdateMountToken(ctx, mountName, res.RefreshToken, res.AccessToken, res.ExpiresAt); err != nil {
				m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("189pc auth: activate token: %v", err))
				return
			}
			m.finishSession(sessionID, WebAuthStatusAuthorized, "Authorization succeeded", "")
			return
		case -11001:
			m.finishSession(sessionID, WebAuthStatusExpired, "QR code expired, please try again", "")
			return
		default:
			msg := strings.TrimSpace(state.Msg)
			if msg == "" {
				msg = "unexpected QR login status"
			}
			m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("189pc auth: QR code login failed (status %d): %s", state.Status, msg))
			return
		}
	}
}

func (m *WebAuthManager) startOneDrive(
	ctx context.Context,
	mountCfg config.MountConfig,
	clientSecret string,
	baseClient *http.Client,
	pollInterval time.Duration,
	oauthBase string,
) (*WebAuthSessionView, error) {
	clientID := strings.TrimSpace(mountCfg.ClientID)
	if clientID == "" {
		return nil, fmt.Errorf("%w: onedrive mount %q is missing client_id", ErrInvalidOAuthInput, mountCfg.Name)
	}
	region := strings.ToLower(strings.TrimSpace(mountCfg.Region))
	if region == "" {
		region = "global"
	}
	host, ok := oneDriveRegions[region]
	if !ok {
		return nil, fmt.Errorf("%w: onedrive mount %q has unsupported region %q", ErrInvalidOAuthInput, mountCfg.Name, mountCfg.Region)
	}
	if oauthBase == "" {
		oauthBase = host.OAuth
	}

	client := baseClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("scope", defaultOneDriveAuthScopes)

	dcURL := oauthBase + "/common/oauth2/v2.0/devicecode"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dcURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("onedrive web auth: build devicecode request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("onedrive web auth: request devicecode: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("onedrive web auth: read devicecode response: %w", readErr)
	}

	var dc odDeviceCodeResponse
	if err := json.Unmarshal(body, &dc); err != nil {
		return nil, fmt.Errorf("onedrive web auth: decode devicecode response: %w", err)
	}
	if dc.Error != "" || resp.StatusCode >= 400 {
		return nil, fmt.Errorf("onedrive web auth: devicecode failed: %s (%s)", dc.Error, dc.ErrorDesc)
	}
	if strings.TrimSpace(dc.DeviceCode) == "" {
		return nil, errors.New("onedrive web auth: empty device_code in response")
	}

	ttl := time.Duration(dc.ExpiresIn) * time.Second
	if ttl <= 0 || ttl > defaultWebAuthOneDriveMaxTTL {
		ttl = defaultWebAuthOneDriveMaxTTL
	}
	interval := pollInterval
	customPoll := pollInterval > 0
	if interval <= 0 {
		if dc.Interval > 0 {
			interval = time.Duration(dc.Interval) * time.Second
		} else {
			interval = 5 * time.Second
		}
	}

	msg := strings.TrimSpace(dc.Message)
	if msg == "" {
		msg = fmt.Sprintf("Open %s and enter code: %s", dc.VerificationURI, dc.UserCode)
	}

	sessionID, err := randomHex(16)
	if err != nil {
		return nil, fmt.Errorf("onedrive web auth: generate session id: %w", err)
	}

	now := m.now()
	view := WebAuthSessionView{
		SessionID:       sessionID,
		MountName:       mountCfg.Name,
		Provider:        "onedrive",
		Status:          WebAuthStatusPending,
		VerificationURI: strings.TrimSpace(dc.VerificationURI),
		UserCode:        strings.TrimSpace(dc.UserCode),
		Message:         msg,
		ExpiresAt:       now.Add(ttl),
	}

	pollCtx, cancel := context.WithTimeout(context.Background(), ttl)
	if err := m.registerSession(sessionID, view, cancel, true); err != nil {
		cancel()
		return nil, err
	}

	deviceCode := dc.DeviceCode
	go func() {
		defer m.wg.Done()
		defer cancel()
		m.pollOneDriveLoop(pollCtx, sessionID, mountCfg.Name, client, oauthBase, clientID, clientSecret, deviceCode, interval, customPoll)
	}()

	cp := view
	return &cp, nil
}

func (m *WebAuthManager) pollOneDriveLoop(
	ctx context.Context,
	sessionID string,
	mountName string,
	client *http.Client,
	oauthBase, clientID, clientSecret, deviceCode string,
	interval time.Duration,
	customPoll bool,
) {
	tokenURL := oauthBase + "/common/oauth2/v2.0/token"
	slowDownStep := 5 * time.Second
	if customPoll {
		slowDownStep = interval
	}

	for {
		if err := sleepWithContext(ctx, interval); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				m.finishSession(sessionID, WebAuthStatusExpired, "Device code expired, please try again", "")
			}
			return
		}

		pollForm := url.Values{}
		pollForm.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
		pollForm.Set("client_id", clientID)
		pollForm.Set("device_code", deviceCode)
		if clientSecret != "" {
			pollForm.Set("client_secret", clientSecret)
		}

		pollReq, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(pollForm.Encode()))
		if err != nil {
			m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("onedrive auth: build token poll request: %v", err))
			return
		}
		pollReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		pollResp, err := client.Do(pollReq)
		if err != nil {
			if ctx.Err() != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					m.finishSession(sessionID, WebAuthStatusExpired, "Device code expired, please try again", "")
				}
				return
			}
			m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("onedrive auth: poll token: %v", err))
			return
		}
		pollBody, readErr := io.ReadAll(io.LimitReader(pollResp.Body, 1<<20))
		_ = pollResp.Body.Close()
		if readErr != nil {
			if ctx.Err() != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					m.finishSession(sessionID, WebAuthStatusExpired, "Device code expired, please try again", "")
				}
				return
			}
			m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("onedrive auth: read token poll response: %v", readErr))
			return
		}

		var tr odTokenResponse
		if err := json.Unmarshal(pollBody, &tr); err != nil {
			m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("onedrive auth: decode token poll response: %v", err))
			return
		}

		switch tr.Error {
		case "":
			if pollResp.StatusCode >= 400 {
				m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("onedrive auth: token poll HTTP %d", pollResp.StatusCode))
				return
			}
			if strings.TrimSpace(tr.RefreshToken) == "" {
				m.finishSession(sessionID, WebAuthStatusError, "", "onedrive auth: token response missing refresh_token")
				return
			}
			expiresIn := tr.ExpiresIn
			if expiresIn <= 0 {
				expiresIn = 3600
			}
			tokenExp := m.now().Add(time.Duration(expiresIn) * time.Second)
			if err := m.vfs.UpdateMountToken(ctx, mountName, tr.RefreshToken, tr.AccessToken, tokenExp); err != nil {
				m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("onedrive auth: activate token: %v", err))
				return
			}
			m.finishSession(sessionID, WebAuthStatusAuthorized, "Authorization succeeded", "")
			return
		case "authorization_pending":
			continue
		case "slow_down":
			interval += slowDownStep
			continue
		case "expired_token":
			m.finishSession(sessionID, WebAuthStatusExpired, "Device code expired, please try again", "")
			return
		case "access_denied", "authorization_declined":
			m.finishSession(sessionID, WebAuthStatusError, "", "onedrive auth: authorization was declined")
			return
		default:
			errMsg := tr.Error
			if strings.TrimSpace(tr.ErrorDescription) != "" {
				errMsg = fmt.Sprintf("%s: %s", tr.Error, strings.TrimSpace(tr.ErrorDescription))
			}
			m.finishSession(sessionID, WebAuthStatusError, "", fmt.Sprintf("onedrive auth: %s", errMsg))
			return
		}
	}
}

func (m *WebAuthManager) startGDrive(
	mountCfg config.MountConfig,
	serviceAccountFile string,
	redirectURI string,
) (*WebAuthSessionView, error) {
	if serviceAccountFile != "" {
		return nil, fmt.Errorf("%w: gdrive mount %q uses service_account_file", ErrOAuthUnsupported, mountCfg.Name)
	}
	clientID := strings.TrimSpace(mountCfg.ClientID)
	if clientID == "" {
		return nil, fmt.Errorf("%w: gdrive mount %q is missing client_id", ErrInvalidOAuthInput, mountCfg.Name)
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = strings.TrimSpace(mountCfg.RedirectURI)
	}
	if redirectURI == "" {
		redirectURI = defaultWebAuthGDriveRedirectURI
	}

	state, err := randomHex(16)
	if err != nil {
		return nil, fmt.Errorf("gdrive web auth: generate state: %w", err)
	}
	sessionID, err := randomHex(16)
	if err != nil {
		return nil, fmt.Errorf("gdrive web auth: generate session id: %w", err)
	}

	authURL := BuildGDriveAuthURL(clientID, redirectURI, state, "")
	now := m.now()
	view := WebAuthSessionView{
		SessionID:   sessionID,
		MountName:   mountCfg.Name,
		Provider:    "gdrive",
		Status:      WebAuthStatusAwaitingCallback,
		AuthURL:     authURL,
		RedirectURI: redirectURI,
		Message:     "Open the authorization URL, approve access, and paste the callback URL or authorization code",
		ExpiresAt:   now.Add(defaultWebAuthGDriveTTL),
	}

	if err := m.registerSession(sessionID, view, nil, false); err != nil {
		return nil, err
	}

	cp := view
	return &cp, nil
}

func (m *WebAuthManager) registerSession(sessionID string, view WebAuthSessionView, cancel context.CancelFunc, hasWorker bool) error {
	now := m.now()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("vfs: web auth manager is closed")
	}
	toCancel := m.pruneLocked(now)

	// Cancel any existing active background session for the same mount to avoid duplicate pollers.
	for _, existing := range m.sessions {
		if existing.view.MountName == view.MountName && isActiveWebAuthStatus(existing.view.Status) {
			existing.view.Status = WebAuthStatusExpired
			existing.view.Message = "Replaced by a newer authorization session"
			existing.finishedAt = now
			if existing.cancel != nil {
				toCancel = append(toCancel, existing.cancel)
				existing.cancel = nil
			}
		}
	}

	m.sessions[sessionID] = &webAuthSession{
		view:   view,
		cancel: cancel,
	}
	if hasWorker {
		m.wg.Add(1)
	}
	m.mu.Unlock()

	cancelAll(toCancel)
	return nil
}

func (m *WebAuthManager) updateSessionStatus(sessionID, status, message string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	s, ok := m.sessions[sessionID]
	if !ok || !isActiveWebAuthStatus(s.view.Status) {
		return
	}
	s.view.Status = status
	if message != "" {
		s.view.Message = message
	}
}

func (m *WebAuthManager) finishSession(sessionID, status, message, errMsg string) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	s, ok := m.sessions[sessionID]
	if !ok {
		return
	}
	s.view.Status = status
	if message != "" {
		s.view.Message = message
	}
	s.view.Error = errMsg
	s.finishedAt = now
	s.cancel = nil
}

func (m *WebAuthManager) pruneLocked(now time.Time) []context.CancelFunc {
	retention := m.retention
	if retention <= 0 {
		retention = defaultWebAuthRetention
	}
	var toCancel []context.CancelFunc
	for id, s := range m.sessions {
		if !s.finishedAt.IsZero() {
			if now.Sub(s.finishedAt) > retention {
				if s.cancel != nil {
					toCancel = append(toCancel, s.cancel)
					s.cancel = nil
				}
				delete(m.sessions, id)
			}
			continue
		}
		if !s.view.ExpiresAt.IsZero() && now.After(s.view.ExpiresAt.Add(retention)) {
			if s.cancel != nil {
				toCancel = append(toCancel, s.cancel)
				s.cancel = nil
			}
			delete(m.sessions, id)
		}
	}
	return toCancel
}

func isActiveWebAuthStatus(status string) bool {
	return status == WebAuthStatusPending ||
		status == WebAuthStatusScanned ||
		status == WebAuthStatusAwaitingCallback
}

func cancelAll(fns []context.CancelFunc) {
	for _, fn := range fns {
		if fn != nil {
			fn()
		}
	}
}
