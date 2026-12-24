package vfs

import (
	"bytes"
	"context"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/qbisi/finlist/internal/config"
)

const (
	cloud189AppID      = "8025431004"
	cloud189ClientType = "10020"
	cloud189PCClient   = "TELEPC"
	cloud189Version    = "6.2"
	cloud189ChannelID  = "web_cloud.189.cn"
	cloud189ReturnURL  = "https://m.cloud.189.cn/zhuanti/2020/loginErrorPc/index.html"

	defaultCloud189WebURL  = "https://cloud.189.cn"
	defaultCloud189AuthURL = "https://open.e.189.cn"
	defaultCloud189APIURL  = "https://api.cloud.189.cn"

	defaultCloud189LinkTTL    = 10 * time.Minute
	defaultCloud189ObjTTL     = 10 * time.Minute
	defaultCloud189PageSize   = 1000
	defaultCloud189UserAgent  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
	cloud189PersonalRootID    = "-11"
	cloud189InvalidOpenToken  = "UserInvalidOpenToken"
	cloud189InvalidSessionKey = "InvalidSessionKey"
)

var (
	_ Driver             = (*Cloud189Driver)(nil)
	_ AuthStatusProvider = (*Cloud189Driver)(nil)
	_ OAuthMountDriver   = (*Cloud189Driver)(nil)
)

var cloud189CST = time.FixedZone("CST", 8*3600)

// Cloud189Option customizes a Cloud189Driver instance (primarily for testing).
type Cloud189Option func(*Cloud189Driver)

// WithCloud189Endpoints overrides the Tianyi OAuth/auth base URL and PC API base URL.
func WithCloud189Endpoints(authBaseURL, apiBaseURL string) Cloud189Option {
	return func(d *Cloud189Driver) {
		if authBaseURL != "" {
			d.authBaseURL = strings.TrimRight(authBaseURL, "/")
		}
		if apiBaseURL != "" {
			d.apiBaseURL = strings.TrimRight(apiBaseURL, "/")
		}
	}
}

// WithCloud189WebBaseURL overrides the web portal base URL (used for Referer).
func WithCloud189WebBaseURL(webBaseURL string) Cloud189Option {
	return func(d *Cloud189Driver) {
		if webBaseURL != "" {
			d.webBaseURL = strings.TrimRight(webBaseURL, "/")
		}
	}
}

// WithCloud189HTTPClient overrides the HTTP client used for Tianyi API & OAuth calls.
func WithCloud189HTTPClient(c *http.Client) Cloud189Option {
	return func(d *Cloud189Driver) {
		if c != nil {
			d.httpClient = c
		}
	}
}

// WithCloud189Now overrides the clock function.
func WithCloud189Now(fn func() time.Time) Cloud189Option {
	return func(d *Cloud189Driver) {
		if fn != nil {
			d.now = fn
		}
	}
}

// WithCloud189PageSize overrides the directory listing page size (default 1000).
func WithCloud189PageSize(pageSize int) Cloud189Option {
	return func(d *Cloud189Driver) {
		if pageSize > 0 {
			d.pageSize = pageSize
		}
	}
}

type cloud189CachedObj struct {
	obj       Obj
	expiresAt time.Time
}

type cloud189SessionCreds struct {
	key       string
	secret    string
	loginName string
}

// Cloud189Driver implements a strictly read-only Tianyi Cloud Drive (189Cloud PC API)
// VFS driver supporting personal and family cloud storage with HMAC-SHA1 request signing.
type Cloud189Driver struct {
	cfg         config.MountConfig
	store       TokenStore
	seedHash    string
	cloudType   string
	rootID      string
	webBaseURL  string
	authBaseURL string
	apiBaseURL  string
	linkTTL     time.Duration
	pageSize    int
	httpClient  *http.Client
	now         func() time.Time

	tokenMu             sync.Mutex
	loadedFromStore     bool
	refreshToken        string
	accessToken         string
	tokenExpiresAt      time.Time
	loginName           string
	sessionKey          string
	sessionSecret       string
	familySessionKey    string
	familySessionSecret string

	familyMu         sync.Mutex
	resolvedFamilyID string

	objMu    sync.RWMutex
	objCache map[string]cloud189CachedObj
}

// NewCloud189Driver creates a new read-only Tianyi Cloud Drive (189Cloud) VFS driver.
// RefreshToken is optional; if omitted and no persisted token exists in store,
// the driver initializes cleanly in an unauthorized state and returns
// ErrNotAuthenticated on List/Get/Link until authorized via SetToken.
func NewCloud189Driver(cfg config.MountConfig, store TokenStore, opts ...Cloud189Option) (*Cloud189Driver, error) {
	cloudType := strings.ToLower(strings.TrimSpace(cfg.CloudType))
	if cloudType == "" {
		cloudType = "personal"
	}
	if cloudType != "personal" && cloudType != "family" {
		return nil, fmt.Errorf("189pc driver %q: unsupported cloud_type %q (must be personal or family)", cfg.Name, cfg.CloudType)
	}
	cfg.CloudType = cloudType
	cfg.FamilyID = strings.TrimSpace(cfg.FamilyID)

	rootID := strings.TrimSpace(cfg.RootFolderID)
	if cloudType == "personal" && rootID == "" {
		rootID = cloud189PersonalRootID
	}
	if cloudType == "family" && rootID == cloud189PersonalRootID {
		rootID = ""
	}
	cfg.RootFolderID = rootID

	linkTTL := cfg.LinkTTL
	if linkTTL <= 0 {
		linkTTL = defaultCloud189LinkTTL
	}
	cfg.RefreshToken = strings.TrimSpace(cfg.RefreshToken)

	seedHash := ""
	if cfg.RefreshToken != "" {
		seedHash = SeedHash(cfg.RefreshToken)
	}

	d := &Cloud189Driver{
		cfg:              cfg,
		store:            store,
		seedHash:         seedHash,
		cloudType:        cloudType,
		rootID:           rootID,
		webBaseURL:       defaultCloud189WebURL,
		authBaseURL:      defaultCloud189AuthURL,
		apiBaseURL:       defaultCloud189APIURL,
		linkTTL:          linkTTL,
		pageSize:         defaultCloud189PageSize,
		httpClient:       &http.Client{Timeout: 30 * time.Second},
		now:              time.Now,
		refreshToken:     cfg.RefreshToken,
		resolvedFamilyID: cfg.FamilyID,
		objCache:         make(map[string]cloud189CachedObj),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}

	if d.store != nil {
		loadCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		rt, at, exp, ok, err := d.store.LoadOAuthToken(loadCtx, d.cfg.Name, d.seedHash)
		cancel()
		if err == nil {
			if ok {
				if rt != "" {
					d.refreshToken = rt
				}
				d.accessToken = at
				d.tokenExpiresAt = exp
			}
			d.loadedFromStore = true
		}
	}

	return d, nil
}

func (d *Cloud189Driver) Name() string   { return d.cfg.Name }
func (d *Cloud189Driver) Type() string   { return "189pc" }
func (d *Cloud189Driver) isFamily() bool { return d.cloudType == "family" }

// AuthStatus returns the public authorization status of this 189Cloud mount without exposing secrets.
func (d *Cloud189Driver) AuthStatus() MountStatus {
	d.tokenMu.Lock()
	authorized := d.hasUsableCredentialsLocked()
	d.tokenMu.Unlock()

	return MountStatus{
		Name:       d.cfg.Name,
		MountPath:  CleanPath(d.cfg.MountPath),
		Type:       d.Type(),
		Authorized: authorized,
		NeedsAuth:  !authorized,
		CloudType:  d.cloudType,
	}
}

func (d *Cloud189Driver) hasUsableCredentialsLocked() bool {
	if strings.TrimSpace(d.refreshToken) != "" {
		return true
	}
	if strings.TrimSpace(d.accessToken) != "" {
		return d.tokenExpiresAt.IsZero() || d.now().Before(d.tokenExpiresAt)
	}
	return false
}

// SetToken updates in-memory tokens under the token mutex, clears cached PC session keys,
// persists tokens to TokenStore with seedHash="", and makes the mount immediately ready without restart.
func (d *Cloud189Driver) SetToken(ctx context.Context, refreshToken, accessToken string, expiresAt time.Time) error {
	refreshToken = strings.TrimSpace(refreshToken)
	accessToken = strings.TrimSpace(accessToken)
	if refreshToken == "" && accessToken == "" {
		return fmt.Errorf("%w: 189pc %q requires refresh_token or access_token", ErrInvalidOAuthInput, d.cfg.Name)
	}

	d.tokenMu.Lock()
	if d.store != nil {
		if err := d.store.SaveOAuthToken(ctx, d.cfg.Name, "", refreshToken, accessToken, expiresAt); err != nil {
			d.tokenMu.Unlock()
			return fmt.Errorf("189pc %q: persist oauth token: %w", d.cfg.Name, err)
		}
	}
	d.seedHash = ""
	d.refreshToken = refreshToken
	d.accessToken = accessToken
	d.tokenExpiresAt = expiresAt
	d.loadedFromStore = true
	d.loginName = ""
	d.sessionKey = ""
	d.sessionSecret = ""
	d.familySessionKey = ""
	d.familySessionSecret = ""
	d.tokenMu.Unlock()

	d.familyMu.Lock()
	d.resolvedFamilyID = d.cfg.FamilyID
	d.familyMu.Unlock()

	d.objMu.Lock()
	clear(d.objCache)
	d.objMu.Unlock()

	return nil
}

// ExchangeAuthCode is unsupported for 189Cloud; use Auth189QRCode or SetToken instead.
func (d *Cloud189Driver) ExchangeAuthCode(ctx context.Context, code, redirectURI, codeVerifier string) error {
	return fmt.Errorf("%w: 189pc %q uses QR code login or token push, not OAuth2 authorization code exchange", ErrOAuthUnsupported, d.cfg.Name)
}

func (d *Cloud189Driver) loadFromStoreLocked(ctx context.Context) error {
	if d.loadedFromStore || d.store == nil {
		return nil
	}
	rt, at, exp, ok, err := d.store.LoadOAuthToken(ctx, d.cfg.Name, d.seedHash)
	if err != nil {
		return fmt.Errorf("189pc %q: load oauth token: %w", d.cfg.Name, err)
	}
	if ok {
		if rt != "" {
			d.refreshToken = rt
		}
		d.accessToken = at
		d.tokenExpiresAt = exp
	}
	d.loadedFromStore = true
	return nil
}

func (d *Cloud189Driver) requireAuthenticated(ctx context.Context) error {
	d.tokenMu.Lock()
	defer d.tokenMu.Unlock()
	if err := d.loadFromStoreLocked(ctx); err != nil {
		return err
	}
	if !d.hasUsableCredentialsLocked() {
		return ErrNotAuthenticated
	}
	return nil
}

// --- Wire types matching OpenList drivers/189pc ---

type cloud189ID string

func (id *cloud189ID) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*id = ""
		return nil
	}
	*id = cloud189ID(bytes.Trim(trimmed, `"`))
	return nil
}

type cloud189Time time.Time

func (t *cloud189Time) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(strings.Trim(string(b), `"`))
	if s == "" || s == "null" {
		*t = cloud189Time(time.Time{})
		return nil
	}
	layouts := []string{
		"2006-01-02 15:04:05",
		"Jan 2, 2006 3:04:05 PM",
		"Jan 2, 2006 15:04:05 PM",
		time.RFC3339,
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		var (
			parsed time.Time
			err    error
		)
		if layout == time.RFC3339 {
			parsed, err = time.Parse(layout, s)
		} else {
			parsed, err = time.ParseInLocation(layout, s, cloud189CST)
		}
		if err == nil {
			*t = cloud189Time(parsed.UTC())
			return nil
		}
	}
	// Do not fail directory listing on unrecognized timestamp strings.
	*t = cloud189Time(time.Time{})
	return nil
}

type cloud189RespErr struct {
	ResCode    json.RawMessage `json:"res_code"`
	ResMessage string          `json:"res_message"`
	Error_     string          `json:"error"`
	XMLName    xml.Name        `xml:"error"`
	Code       string          `json:"code" xml:"code"`
	Message    string          `json:"message" xml:"message"`
	Msg        string          `json:"msg"`
	ErrorCode  string          `json:"errorCode"`
	ErrorMsg   string          `json:"errorMsg"`
}

func (e *cloud189RespErr) resCodeStr() string {
	s := strings.TrimSpace(strings.Trim(string(e.ResCode), `"`))
	if s == "" || s == "0" || s == "null" {
		return ""
	}
	return s
}

func (e *cloud189RespErr) hasError() bool {
	if e.resCodeStr() != "" {
		return true
	}
	if e.Code != "" && e.Code != "SUCCESS" {
		return true
	}
	return e.ErrorCode != "" || e.Error_ != ""
}

func (e *cloud189RespErr) Error() string {
	if rc := e.resCodeStr(); rc != "" {
		return fmt.Sprintf("res_code=%s res_message=%s", rc, e.ResMessage)
	}
	if e.Code != "" && e.Code != "SUCCESS" {
		msg := e.Msg
		if msg == "" {
			msg = e.Message
		}
		if msg != "" {
			return fmt.Sprintf("code=%s msg=%s", e.Code, msg)
		}
		return "code=" + e.Code
	}
	if e.ErrorCode != "" {
		return fmt.Sprintf("errorCode=%s errorMsg=%s", e.ErrorCode, e.ErrorMsg)
	}
	if e.Error_ != "" {
		msg := e.Message
		if msg == "" {
			msg = e.Msg
		}
		return fmt.Sprintf("error=%s message=%s", e.Error_, msg)
	}
	return ""
}

func parseCloud189Error(body []byte) *cloud189RespErr {
	var respErr cloud189RespErr
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '<' {
		_ = xml.Unmarshal(trimmed, &respErr)
	} else {
		_ = json.Unmarshal(trimmed, &respErr)
	}
	if respErr.hasError() {
		return &respErr
	}
	return nil
}

func isCloud189SessionExpired(statusCode int, body []byte) bool {
	if statusCode == http.StatusUnauthorized {
		return true
	}
	s := string(body)
	return strings.Contains(s, cloud189InvalidSessionKey) ||
		strings.Contains(s, "userSessionBO is null") ||
		strings.Contains(s, "InvalidAccessToken") ||
		strings.Contains(s, cloud189InvalidOpenToken)
}

func isCloud189AccessTokenInvalid(statusCode int, body []byte) bool {
	if statusCode == http.StatusUnauthorized {
		return true
	}
	s := string(body)
	return strings.Contains(s, cloud189InvalidOpenToken) ||
		strings.Contains(s, "InvalidAccessToken") ||
		strings.Contains(s, "invalid_token")
}

type cloud189UserSessionResp struct {
	ResCode             int    `json:"res_code"`
	ResMessage          string `json:"res_message"`
	LoginName           string `json:"loginName"`
	SessionKey          string `json:"sessionKey"`
	SessionSecret       string `json:"sessionSecret"`
	FamilySessionKey    string `json:"familySessionKey"`
	FamilySessionSecret string `json:"familySessionSecret"`
}

type cloud189AppSessionResp struct {
	cloud189UserSessionResp
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    int64  `json:"expiresIn"`
}

type cloud189FamilyInfo struct {
	FamilyID   cloud189ID `json:"familyId"`
	RemarkName string     `json:"remarkName"`
	Type       int        `json:"type"`
	UseFlag    int        `json:"useFlag"`
	UserRole   int        `json:"userRole"`
}

type cloud189FamilyListResp struct {
	FamilyInfoResp []cloud189FamilyInfo `json:"familyInfoResp"`
}

type cloud189File struct {
	ID         cloud189ID   `json:"id"`
	Name       string       `json:"name"`
	Size       int64        `json:"size"`
	Md5        string       `json:"md5"`
	LastOpTime cloud189Time `json:"lastOpTime"`
	CreateDate cloud189Time `json:"createDate"`
}

type cloud189Folder struct {
	ID         cloud189ID   `json:"id"`
	Name       string       `json:"name"`
	LastOpTime cloud189Time `json:"lastOpTime"`
	CreateDate cloud189Time `json:"createDate"`
}

type cloud189FilesResp struct {
	FileListAO struct {
		Count      int              `json:"count"`
		FileList   []cloud189File   `json:"fileList"`
		FolderList []cloud189Folder `json:"folderList"`
	} `json:"fileListAO"`
}

type cloud189DownloadURLResp struct {
	FileDownloadURL string `json:"fileDownloadUrl"`
}

// --- Signing & client suffix helpers matching OpenList 189pc ---

func cloud189ClientSuffix() url.Values {
	q := url.Values{}
	q.Set("clientType", cloud189PCClient)
	q.Set("version", cloud189Version)
	q.Set("channelId", cloud189ChannelID)
	q.Set("rand", fmt.Sprintf("%d_%d", rand.Int64N(100000), rand.Int64N(10000000000)))
	return q
}

func cloud189NewUUID() string {
	var b [16]byte
	_, _ = crand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func cloud189SignatureHMAC(sessionSecret, sessionKey, method, fullURL, dateGMT, params string) (string, error) {
	u, err := url.Parse(fullURL)
	if err != nil {
		return "", fmt.Errorf("parse url for signature: %w", err)
	}
	var sb strings.Builder
	sb.WriteString("SessionKey=")
	sb.WriteString(sessionKey)
	sb.WriteString("&Operate=")
	sb.WriteString(method)
	sb.WriteString("&RequestURI=")
	sb.WriteString(u.Path)
	sb.WriteString("&Date=")
	sb.WriteString(dateGMT)
	if params != "" {
		sb.WriteString("&params=")
		sb.WriteString(params)
	}
	mac := hmac.New(sha1.New, []byte(sessionSecret))
	mac.Write([]byte(sb.String()))
	return strings.ToUpper(hex.EncodeToString(mac.Sum(nil))), nil
}

// --- Session & Token lifecycle (mutex-protected) ---

func (d *Cloud189Driver) currentSessionLocked(isFamily bool) (cloud189SessionCreds, bool) {
	if isFamily {
		if d.familySessionKey != "" && d.familySessionSecret != "" {
			return cloud189SessionCreds{
				key:       d.familySessionKey,
				secret:    d.familySessionSecret,
				loginName: d.loginName,
			}, true
		}
		return cloud189SessionCreds{}, false
	}
	if d.sessionKey != "" && d.sessionSecret != "" {
		return cloud189SessionCreds{
			key:       d.sessionKey,
			secret:    d.sessionSecret,
			loginName: d.loginName,
		}, true
	}
	return cloud189SessionCreds{}, false
}

func (d *Cloud189Driver) ensureSession(ctx context.Context, isFamily, forceRefresh bool, failedSessionKey string) (cloud189SessionCreds, error) {
	d.tokenMu.Lock()
	defer d.tokenMu.Unlock()

	if err := d.loadFromStoreLocked(ctx); err != nil {
		return cloud189SessionCreds{}, err
	}
	if !d.hasUsableCredentialsLocked() {
		return cloud189SessionCreds{}, ErrNotAuthenticated
	}

	if !forceRefresh {
		if creds, ok := d.currentSessionLocked(isFamily); ok {
			return creds, nil
		}
	} else if failedSessionKey != "" {
		// Another concurrent caller already refreshed the session while we waited on tokenMu.
		if creds, ok := d.currentSessionLocked(isFamily); ok && creds.key != failedSessionKey {
			return creds, nil
		}
	}

	now := d.now()
	accessTokenUsable := strings.TrimSpace(d.accessToken) != "" &&
		(d.tokenExpiresAt.IsZero() || now.Add(time.Minute).Before(d.tokenExpiresAt))

	if accessTokenUsable {
		sessionResp, invalidToken, err := d.fetchSessionForPCLocked(ctx, d.accessToken)
		if err == nil {
			d.applySessionLocked(sessionResp)
			if creds, ok := d.currentSessionLocked(isFamily); ok {
				return creds, nil
			}
			return cloud189SessionCreds{}, fmt.Errorf("189pc %q: getSessionForPC returned empty session credentials", d.cfg.Name)
		}
		if !invalidToken || strings.TrimSpace(d.refreshToken) == "" {
			return cloud189SessionCreds{}, err
		}
	}

	if strings.TrimSpace(d.refreshToken) == "" {
		return cloud189SessionCreds{}, ErrNotAuthenticated
	}

	if err := d.refreshAccessTokenLocked(ctx); err != nil {
		return cloud189SessionCreds{}, err
	}

	sessionResp, _, err := d.fetchSessionForPCLocked(ctx, d.accessToken)
	if err != nil {
		return cloud189SessionCreds{}, err
	}
	d.applySessionLocked(sessionResp)

	creds, ok := d.currentSessionLocked(isFamily)
	if !ok {
		return cloud189SessionCreds{}, fmt.Errorf("189pc %q: getSessionForPC returned empty session credentials after token refresh", d.cfg.Name)
	}
	return creds, nil
}

func (d *Cloud189Driver) applySessionLocked(resp *cloud189UserSessionResp) {
	if resp == nil {
		return
	}
	if resp.LoginName != "" {
		d.loginName = resp.LoginName
	}
	d.sessionKey = resp.SessionKey
	d.sessionSecret = resp.SessionSecret
	d.familySessionKey = resp.FamilySessionKey
	d.familySessionSecret = resp.FamilySessionSecret
}

func (d *Cloud189Driver) fetchSessionForPCLocked(ctx context.Context, accessToken string) (*cloud189UserSessionResp, bool, error) {
	q := cloud189ClientSuffix()
	q.Set("appId", cloud189AppID)
	q.Set("accessToken", accessToken)

	reqURL := d.apiBaseURL + "/getSessionForPC.action?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, false, fmt.Errorf("189pc %q: build getSessionForPC request: %w", d.cfg.Name, err)
	}
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	req.Header.Set("Referer", d.webBaseURL)
	req.Header.Set("User-Agent", defaultCloud189UserAgent)
	req.Header.Set("X-Request-ID", cloud189NewUUID())

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("189pc %q: getSessionForPC: %w", d.cfg.Name, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, false, fmt.Errorf("189pc %q: read getSessionForPC response: %w", d.cfg.Name, readErr)
	}

	if isCloud189AccessTokenInvalid(resp.StatusCode, body) {
		return nil, true, fmt.Errorf("189pc %q: getSessionForPC token invalid (HTTP %d): %s", d.cfg.Name, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if apiErr := parseCloud189Error(body); apiErr != nil {
		return nil, false, fmt.Errorf("189pc %q: getSessionForPC error: %s", d.cfg.Name, apiErr.Error())
	}
	if resp.StatusCode >= 400 {
		return nil, false, fmt.Errorf("189pc %q: getSessionForPC HTTP %d: %s", d.cfg.Name, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var sessionResp cloud189UserSessionResp
	if err := json.Unmarshal(body, &sessionResp); err != nil {
		return nil, false, fmt.Errorf("189pc %q: decode getSessionForPC response: %w", d.cfg.Name, err)
	}
	return &sessionResp, false, nil
}

func (d *Cloud189Driver) refreshAccessTokenLocked(ctx context.Context) error {
	form := url.Values{}
	form.Set("clientId", cloud189AppID)
	form.Set("refreshToken", d.refreshToken)
	form.Set("grantType", "refresh_token")
	form.Set("format", "json")

	reqURL := d.authBaseURL + "/api/oauth2/refreshToken.do"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("189pc %q: build refreshToken request: %w", d.cfg.Name, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json;charset=UTF-8")
	req.Header.Set("User-Agent", defaultCloud189UserAgent)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("189pc %q: refreshToken: %w", d.cfg.Name, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("189pc %q: read refreshToken response: %w", d.cfg.Name, readErr)
	}

	if apiErr := parseCloud189Error(body); apiErr != nil {
		return fmt.Errorf("189pc %q: refreshToken failed: %s", d.cfg.Name, apiErr.Error())
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("189pc %q: refreshToken HTTP %d: %s", d.cfg.Name, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var tokResp cloud189AppSessionResp
	if err := json.Unmarshal(body, &tokResp); err != nil {
		return fmt.Errorf("189pc %q: decode refreshToken response: %w", d.cfg.Name, err)
	}
	if strings.TrimSpace(tokResp.AccessToken) == "" {
		return fmt.Errorf("189pc %q: refreshToken returned empty accessToken", d.cfg.Name)
	}

	d.accessToken = strings.TrimSpace(tokResp.AccessToken)
	if rt := strings.TrimSpace(tokResp.RefreshToken); rt != "" {
		d.refreshToken = rt
	}
	if tokResp.ExpiresIn > 0 {
		d.tokenExpiresAt = d.now().Add(time.Duration(tokResp.ExpiresIn) * time.Second)
	} else {
		d.tokenExpiresAt = time.Time{}
	}

	if d.store != nil {
		if err := d.store.SaveOAuthToken(ctx, d.cfg.Name, d.seedHash, d.refreshToken, d.accessToken, d.tokenExpiresAt); err != nil {
			return fmt.Errorf("189pc %q: persist rotated oauth token: %w", d.cfg.Name, err)
		}
	}
	return nil
}

// --- Signed GET helper with bounded 1x session/token refresh retry ---

func (d *Cloud189Driver) doSignedGet(ctx context.Context, endpointPath string, query url.Values, isFamily bool, out any) error {
	authRetried := false
	for {
		creds, err := d.ensureSession(ctx, isFamily, false, "")
		if err != nil {
			return err
		}

		q := cloud189ClientSuffix()
		for k, vals := range query {
			for _, v := range vals {
				q.Set(k, v)
			}
		}

		baseEndpoint := d.apiBaseURL + endpointPath
		fullURL := baseEndpoint + "?" + q.Encode()

		dateGMT := d.now().UTC().Format(http.TimeFormat)
		sig, err := cloud189SignatureHMAC(creds.secret, creds.key, http.MethodGet, baseEndpoint, dateGMT, "")
		if err != nil {
			return fmt.Errorf("189pc %q: sign request: %w", d.cfg.Name, err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
		if err != nil {
			return fmt.Errorf("189pc %q: build request %s: %w", d.cfg.Name, endpointPath, err)
		}
		req.Header.Set("Date", dateGMT)
		req.Header.Set("SessionKey", creds.key)
		req.Header.Set("Signature", sig)
		req.Header.Set("Sign-Type", "1")
		req.Header.Set("X-Request-ID", cloud189NewUUID())
		req.Header.Set("User-Agent", defaultCloud189UserAgent)
		req.Header.Set("Accept", "application/json;charset=UTF-8")
		req.Header.Set("Referer", d.webBaseURL)

		resp, err := d.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("189pc %q: request %s: %w", d.cfg.Name, endpointPath, err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("189pc %q: read response %s: %w", d.cfg.Name, endpointPath, readErr)
		}

		// Bounded 1x retry on InvalidSessionKey / InvalidAccessToken / HTTP 401.
		if isCloud189SessionExpired(resp.StatusCode, body) {
			if authRetried {
				return fmt.Errorf("189pc %q: session/token rejected after refresh on %s (HTTP %d): %s", d.cfg.Name, endpointPath, resp.StatusCode, strings.TrimSpace(string(body)))
			}
			authRetried = true
			if _, err := d.ensureSession(ctx, isFamily, true, creds.key); err != nil {
				return err
			}
			continue
		}

		if apiErr := parseCloud189Error(body); apiErr != nil {
			errStr := apiErr.Error()
			if strings.Contains(errStr, "FileNotFound") || strings.Contains(errStr, "FolderNotFound") {
				return ErrNotFound
			}
			return fmt.Errorf("189pc %q: API error on %s: %s", d.cfg.Name, endpointPath, errStr)
		}
		if resp.StatusCode == http.StatusNotFound {
			return ErrNotFound
		}
		if resp.StatusCode >= 400 {
			return fmt.Errorf("189pc %q: API error on %s (HTTP %d): %s", d.cfg.Name, endpointPath, resp.StatusCode, strings.TrimSpace(string(body)))
		}

		if out != nil {
			if err := json.Unmarshal(body, out); err != nil {
				return fmt.Errorf("189pc %q: decode response %s: %w", d.cfg.Name, endpointPath, err)
			}
		}
		return nil
	}
}

// --- Family ID auto-resolution ---

func (d *Cloud189Driver) ensureFamilyID(ctx context.Context) (string, error) {
	if !d.isFamily() {
		return "", nil
	}
	d.familyMu.Lock()
	defer d.familyMu.Unlock()

	if d.resolvedFamilyID != "" {
		return d.resolvedFamilyID, nil
	}

	var resp cloud189FamilyListResp
	if err := d.doSignedGet(ctx, "/family/manage/getFamilyList.action", nil, true, &resp); err != nil {
		return "", err
	}
	if len(resp.FamilyInfoResp) == 0 {
		return "", fmt.Errorf("189pc %q: no family cloud found; specify family_id in config", d.cfg.Name)
	}

	d.tokenMu.Lock()
	loginName := d.loginName
	d.tokenMu.Unlock()

	for _, info := range resp.FamilyInfoResp {
		if loginName != "" && info.RemarkName != "" && strings.Contains(loginName, info.RemarkName) {
			d.resolvedFamilyID = string(info.FamilyID)
			return d.resolvedFamilyID, nil
		}
	}
	d.resolvedFamilyID = string(resp.FamilyInfoResp[0].FamilyID)
	return d.resolvedFamilyID, nil
}

// --- Path & Object caching ---

func (d *Cloud189Driver) cacheObj(obj Obj) {
	d.objMu.Lock()
	d.objCache[CleanPath(obj.Path)] = cloud189CachedObj{
		obj:       obj,
		expiresAt: d.now().Add(defaultCloud189ObjTTL),
	}
	d.objMu.Unlock()
}

func (d *Cloud189Driver) lookupCachedObj(relPath string) (Obj, bool) {
	d.objMu.RLock()
	entry, ok := d.objCache[CleanPath(relPath)]
	d.objMu.RUnlock()
	if !ok || !d.now().Before(entry.expiresAt) {
		return Obj{}, false
	}
	return entry.obj, true
}

func (d *Cloud189Driver) listFolder(ctx context.Context, folderID, cleanRel string) ([]Obj, error) {
	isFamily := d.isFamily()
	familyID := ""
	if isFamily {
		var err error
		familyID, err = d.ensureFamilyID(ctx)
		if err != nil {
			return nil, err
		}
	}

	endpoint := "/listFiles.action"
	if isFamily {
		endpoint = "/family/file/listFiles.action"
	}

	pageSize := d.pageSize
	if pageSize <= 0 {
		pageSize = defaultCloud189PageSize
	}

	var objs []Obj
	for pageNum := 1; ; pageNum++ {
		q := url.Values{}
		q.Set("folderId", folderID)
		q.Set("fileType", "0")
		q.Set("mediaAttr", "0")
		q.Set("iconOption", "5")
		q.Set("pageNum", strconv.Itoa(pageNum))
		q.Set("pageSize", strconv.Itoa(pageSize))
		if isFamily {
			q.Set("familyId", familyID)
			q.Set("orderBy", "1")
			q.Set("descending", "false")
		} else {
			q.Set("recursive", "0")
			q.Set("orderBy", "filename")
			q.Set("descending", "false")
		}

		var page cloud189FilesResp
		if err := d.doSignedGet(ctx, endpoint, q, isFamily, &page); err != nil {
			return nil, err
		}

		pageCount := len(page.FileListAO.FolderList) + len(page.FileListAO.FileList)
		if pageCount == 0 {
			break
		}

		for _, folder := range page.FileListAO.FolderList {
			modTime := time.Time(folder.LastOpTime)
			if modTime.IsZero() {
				modTime = time.Time(folder.CreateDate)
			}
			childPath := CleanPath(path.Join(cleanRel, folder.Name))
			obj := Obj{
				ID:      string(folder.ID),
				Name:    folder.Name,
				Path:    childPath,
				Size:    0,
				ModTime: modTime,
				IsDir:   true,
			}
			d.cacheObj(obj)
			objs = append(objs, obj)
		}

		for _, file := range page.FileListAO.FileList {
			modTime := time.Time(file.LastOpTime)
			if modTime.IsZero() {
				modTime = time.Time(file.CreateDate)
			}
			childPath := CleanPath(path.Join(cleanRel, file.Name))
			obj := Obj{
				ID:       string(file.ID),
				Name:     file.Name,
				Path:     childPath,
				Size:     file.Size,
				ModTime:  modTime,
				IsDir:    false,
				ETag:     strings.TrimSpace(file.Md5),
				MimeType: ContentTypeByExt(file.Name),
			}
			d.cacheObj(obj)
			objs = append(objs, obj)
		}

		if page.FileListAO.Count == 0 || (len(objs) >= page.FileListAO.Count && pageCount < pageSize) {
			break
		}
	}

	return objs, nil
}

// --- Read-only Driver methods (List, Get, Link) ---

func (d *Cloud189Driver) List(ctx context.Context, relPath string) ([]Obj, error) {
	cleanRel := CleanPath(relPath)
	if cleanRel == "/" {
		return d.listFolder(ctx, d.rootID, "/")
	}

	if cached, ok := d.lookupCachedObj(cleanRel); ok {
		if !cached.IsDir {
			return nil, ErrNotDir
		}
		return d.listFolder(ctx, cached.ID, cleanRel)
	}

	dirObj, err := d.Get(ctx, cleanRel)
	if err != nil {
		return nil, err
	}
	if !dirObj.IsDir {
		return nil, ErrNotDir
	}
	return d.listFolder(ctx, dirObj.ID, cleanRel)
}

func (d *Cloud189Driver) Get(ctx context.Context, relPath string) (Obj, error) {
	cleanRel := CleanPath(relPath)
	if err := d.requireAuthenticated(ctx); err != nil {
		return Obj{}, err
	}
	if cleanRel == "/" {
		return Obj{
			ID:    d.rootID,
			Name:  "/",
			Path:  "/",
			IsDir: true,
		}, nil
	}

	if cached, ok := d.lookupCachedObj(cleanRel); ok {
		return cached, nil
	}

	segments := strings.Split(strings.TrimPrefix(cleanRel, "/"), "/")
	curID := d.rootID
	curPath := "/"
	var curObj Obj

	for i, seg := range segments {
		nextPath := CleanPath(path.Join(curPath, seg))
		isLast := i == len(segments)-1

		if cached, ok := d.lookupCachedObj(nextPath); ok {
			if !isLast && !cached.IsDir {
				return Obj{}, ErrNotDir
			}
			curID = cached.ID
			curPath = nextPath
			curObj = cached
			continue
		}

		children, err := d.listFolder(ctx, curID, curPath)
		if err != nil {
			return Obj{}, err
		}
		var found *Obj
		for idx := range children {
			if children[idx].Name == seg {
				found = &children[idx]
				break
			}
		}
		if found == nil {
			return Obj{}, ErrNotFound
		}
		if !isLast && !found.IsDir {
			return Obj{}, ErrNotDir
		}
		curID = found.ID
		curPath = nextPath
		curObj = *found
	}

	return curObj, nil
}

func (d *Cloud189Driver) Link(ctx context.Context, obj Obj) (*Link, error) {
	if obj.IsDir {
		return nil, ErrNotFile
	}

	fileID := strings.TrimSpace(obj.ID)
	size := obj.Size
	mimeType := obj.MimeType
	name := obj.Name

	if fileID == "" {
		resolved, err := d.Get(ctx, obj.Path)
		if err != nil {
			return nil, err
		}
		if resolved.IsDir {
			return nil, ErrNotFile
		}
		fileID = resolved.ID
		size = resolved.Size
		mimeType = resolved.MimeType
		name = resolved.Name
	}

	isFamily := d.isFamily()
	q := url.Values{}
	q.Set("fileId", fileID)

	endpoint := "/getFileDownloadUrl.action"
	if isFamily {
		familyID, err := d.ensureFamilyID(ctx)
		if err != nil {
			return nil, err
		}
		endpoint = "/family/file/getFileDownloadUrl.action"
		q.Set("familyId", familyID)
	} else {
		q.Set("dt", "3")
		q.Set("flag", "1")
	}

	var dlResp cloud189DownloadURLResp
	if err := d.doSignedGet(ctx, endpoint, q, isFamily, &dlResp); err != nil {
		return nil, err
	}
	rawURL := strings.TrimSpace(strings.ReplaceAll(dlResp.FileDownloadURL, "&amp;", "&"))
	if rawURL == "" {
		return nil, fmt.Errorf("189pc %q: empty fileDownloadUrl for file %s", d.cfg.Name, fileID)
	}

	finalURL, err := d.unwrapDownloadRedirect(ctx, upgradeNonLoopbackHTTPS(rawURL))
	if err != nil {
		return nil, err
	}

	if isGenericContentType(mimeType) {
		if mt := ContentTypeByExt(name); mt != "" {
			mimeType = mt
		}
	}

	return &Link{
		URL: finalURL,
		Headers: http.Header{
			"User-Agent": {defaultCloud189UserAgent},
		},
		MustProxy:   d.cfg.Proxy,
		ExpiresAt:   d.now().Add(d.linkTTL),
		Size:        size,
		ContentType: mimeType,
	}, nil
}

func (d *Cloud189Driver) unwrapDownloadRedirect(ctx context.Context, downloadURL string) (string, error) {
	noRedirectClient := &http.Client{
		Transport: d.httpClient.Transport,
		Timeout:   d.httpClient.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("189pc %q: build redirect probe request: %w", d.cfg.Name, err)
	}
	req.Header.Set("User-Agent", defaultCloud189UserAgent)

	resp, err := noRedirectClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("189pc %q: resolve download redirect: %w", d.cfg.Name, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		if loc := strings.TrimSpace(resp.Header.Get("Location")); loc != "" {
			if baseU, err := url.Parse(downloadURL); err == nil {
				if locU, err := url.Parse(loc); err == nil {
					loc = baseU.ResolveReference(locU).String()
				}
			}
			return upgradeNonLoopbackHTTPS(loc), nil
		}
	default:
		if resp.StatusCode >= 400 {
			return "", fmt.Errorf("189pc %q: download URL probe failed (HTTP %d)", d.cfg.Name, resp.StatusCode)
		}
	}
	return downloadURL, nil
}

// upgradeNonLoopbackHTTPS upgrades http:// to https:// matching OpenList 189pc
// while preserving plain http:// for loopback test servers (127.0.0.1, localhost, ::1).
func upgradeNonLoopbackHTTPS(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "http") {
		return raw
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return raw
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return raw
	}
	u.Scheme = "https"
	return u.String()
}
