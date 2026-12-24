package vfs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	defaultOneDriveLinkTTL     = 35 * time.Minute
	defaultOneDriveBackoffBase = 500 * time.Millisecond
	defaultOneDriveMaxRetries  = 4
)

type oneDriveHost struct {
	OAuth string
	API   string
}

var oneDriveRegions = map[string]oneDriveHost{
	"global": {
		OAuth: "https://login.microsoftonline.com",
		API:   "https://graph.microsoft.com",
	},
	"cn": {
		OAuth: "https://login.chinacloudapi.cn",
		API:   "https://microsoftgraph.chinacloudapi.cn",
	},
	"us": {
		OAuth: "https://login.microsoftonline.us",
		API:   "https://graph.microsoft.us",
	},
	"de": {
		OAuth: "https://login.microsoftonline.de",
		API:   "https://graph.microsoft.de",
	},
}

// OneDriveOption customizes a OneDriveDriver instance (primarily for testing).
type OneDriveOption func(*OneDriveDriver)

// WithOneDriveEndpoints overrides the OAuth and Graph API base URLs.
func WithOneDriveEndpoints(oauthBaseURL, apiBaseURL string) OneDriveOption {
	return func(d *OneDriveDriver) {
		if oauthBaseURL != "" {
			d.oauthBaseURL = strings.TrimRight(oauthBaseURL, "/")
		}
		if apiBaseURL != "" {
			d.apiBaseURL = strings.TrimRight(apiBaseURL, "/")
		}
	}
}

// WithOneDriveHTTPClient overrides the HTTP client used for Graph API & OAuth calls.
func WithOneDriveHTTPClient(c *http.Client) OneDriveOption {
	return func(d *OneDriveDriver) {
		if c != nil {
			d.httpClient = c
		}
	}
}

// WithOneDriveNow overrides the clock function.
func WithOneDriveNow(fn func() time.Time) OneDriveOption {
	return func(d *OneDriveDriver) {
		if fn != nil {
			d.now = fn
		}
	}
}

// WithOneDriveBackoffBase overrides the base retry delay for 429/503 responses.
func WithOneDriveBackoffBase(base time.Duration) OneDriveOption {
	return func(d *OneDriveDriver) {
		if base > 0 {
			d.backoffBase = base
		}
	}
}

// OneDriveDriver implements a strictly read-only Microsoft Graph API driver
// supporting personal OneDrive and SharePoint document libraries.
type OneDriveDriver struct {
	cfg          config.MountConfig
	store        TokenStore
	seedHash     string
	oauthBaseURL string
	apiBaseURL   string
	linkTTL      time.Duration
	httpClient   *http.Client
	now          func() time.Time
	backoffBase  time.Duration

	tokenMu         sync.Mutex
	loadedFromStore bool
	refreshToken    string
	accessToken     string
	tokenExpiresAt  time.Time
}

// NewOneDriveDriver creates a new OneDrive/SharePoint read-only VFS driver.
// RefreshToken is optional; if omitted and no persisted token exists in store,
// the driver initializes cleanly in an unauthorized state and returns
// ErrNotAuthenticated on List/Get/Link until authorized via SetToken or ExchangeAuthCode.
func NewOneDriveDriver(cfg config.MountConfig, store TokenStore, opts ...OneDriveOption) (*OneDriveDriver, error) {
	if strings.TrimSpace(cfg.ClientID) == "" {
		return nil, fmt.Errorf("onedrive driver %q: client_id is required", cfg.Name)
	}
	if cfg.IsSharePoint && strings.TrimSpace(cfg.SiteID) == "" {
		return nil, fmt.Errorf("onedrive driver %q: site_id is required for sharepoint", cfg.Name)
	}

	region := strings.ToLower(strings.TrimSpace(cfg.Region))
	if region == "" {
		region = "global"
	}
	host, ok := oneDriveRegions[region]
	if !ok {
		return nil, fmt.Errorf("onedrive driver %q: unsupported region %q", cfg.Name, cfg.Region)
	}
	cfg.Region = region

	linkTTL := cfg.LinkTTL
	if linkTTL <= 0 {
		linkTTL = defaultOneDriveLinkTTL
	}
	cfg.RootPath = CleanPath(cfg.RootPath)
	cfg.RefreshToken = strings.TrimSpace(cfg.RefreshToken)

	seedHash := ""
	if cfg.RefreshToken != "" {
		seedHash = SeedHash(cfg.RefreshToken)
	}

	d := &OneDriveDriver{
		cfg:          cfg,
		store:        store,
		seedHash:     seedHash,
		oauthBaseURL: host.OAuth,
		apiBaseURL:   host.API,
		linkTTL:      linkTTL,
		httpClient:   &http.Client{Timeout: 30 * time.Second},
		now:          time.Now,
		backoffBase:  defaultOneDriveBackoffBase,
		refreshToken: cfg.RefreshToken,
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

func (d *OneDriveDriver) Name() string { return d.cfg.Name }
func (d *OneDriveDriver) Type() string { return "onedrive" }

// AuthStatus returns the public authorization status of this OneDrive mount without exposing secrets.
func (d *OneDriveDriver) AuthStatus() MountStatus {
	d.tokenMu.Lock()
	authorized := strings.TrimSpace(d.refreshToken) != "" || (d.accessToken != "" && d.now().Before(d.tokenExpiresAt))
	d.tokenMu.Unlock()

	return MountStatus{
		Name:         d.cfg.Name,
		MountPath:    CleanPath(d.cfg.MountPath),
		Type:         d.Type(),
		Authorized:   authorized,
		NeedsAuth:    !authorized,
		ClientID:     d.cfg.ClientID,
		Region:       d.cfg.Region,
		IsSharePoint: d.cfg.IsSharePoint,
	}
}

// SetToken updates in-memory OAuth tokens under the refresh mutex and persists them
// to TokenStore with seedHash="" so interactive authorization takes precedence immediately.
func (d *OneDriveDriver) SetToken(ctx context.Context, refreshToken, accessToken string, expiresAt time.Time) error {
	refreshToken = strings.TrimSpace(refreshToken)
	accessToken = strings.TrimSpace(accessToken)
	if refreshToken == "" {
		return fmt.Errorf("%w: onedrive %q refresh_token must not be empty", ErrInvalidOAuthInput, d.cfg.Name)
	}

	d.tokenMu.Lock()
	defer d.tokenMu.Unlock()

	if d.store != nil {
		if err := d.store.SaveOAuthToken(ctx, d.cfg.Name, "", refreshToken, accessToken, expiresAt); err != nil {
			return fmt.Errorf("onedrive %q: persist oauth token: %w", d.cfg.Name, err)
		}
	}
	d.seedHash = ""
	d.refreshToken = refreshToken
	d.accessToken = accessToken
	d.tokenExpiresAt = expiresAt
	d.loadedFromStore = true
	return nil
}

// ExchangeAuthCode exchanges an OAuth2 authorization code using this mount's server-side
// client_id and optional client_secret, then persists and hot-activates the resulting tokens.
func (d *OneDriveDriver) ExchangeAuthCode(ctx context.Context, code, redirectURI, codeVerifier string) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return fmt.Errorf("%w: onedrive %q code must not be empty", ErrInvalidOAuthInput, d.cfg.Name)
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = strings.TrimSpace(d.cfg.RedirectURI)
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", d.cfg.ClientID)
	form.Set("code", code)
	if redirectURI != "" {
		form.Set("redirect_uri", redirectURI)
	}
	if d.cfg.ClientSecret != "" {
		form.Set("client_secret", d.cfg.ClientSecret)
	}
	if cv := strings.TrimSpace(codeVerifier); cv != "" {
		form.Set("code_verifier", cv)
	}

	tokenURL := d.oauthBaseURL + "/common/oauth2/v2.0/token"
	res, err := exchangeAuthorizationCodeWithClock(ctx, d.httpClient, tokenURL, form, "onedrive", d.now)
	if err != nil {
		return err
	}
	if strings.TrimSpace(res.RefreshToken) == "" {
		return fmt.Errorf("onedrive %q: token exchange did not return a refresh_token (ensure offline_access scope)", d.cfg.Name)
	}
	return d.SetToken(ctx, res.RefreshToken, res.AccessToken, res.ExpiresAt)
}

func (d *OneDriveDriver) fullRemotePath(relPath string) string {
	return joinVFSPath(d.cfg.RootPath, relPath)
}

func encodeGraphPath(p string) string {
	p = CleanPath(p)
	if p == "/" {
		return "/"
	}
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return "/" + strings.Join(parts, "/")
}

func (d *OneDriveDriver) itemMetaURL(relPath string) string {
	remote := d.fullRemotePath(relPath)
	encoded := encodeGraphPath(remote)
	if d.cfg.IsSharePoint {
		siteID := url.PathEscape(d.cfg.SiteID)
		if encoded == "/" {
			return fmt.Sprintf("%s/v1.0/sites/%s/drive/root", d.apiBaseURL, siteID)
		}
		return fmt.Sprintf("%s/v1.0/sites/%s/drive/root:%s:", d.apiBaseURL, siteID, encoded)
	}
	if encoded == "/" {
		return fmt.Sprintf("%s/v1.0/me/drive/root", d.apiBaseURL)
	}
	return fmt.Sprintf("%s/v1.0/me/drive/root:%s:", d.apiBaseURL, encoded)
}

type odTokenResponse struct {
	TokenType        string `json:"token_type"`
	Scope            string `json:"scope"`
	ExpiresIn        int    `json:"expires_in"`
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (d *OneDriveDriver) ensureAccessToken(ctx context.Context, forceRefresh bool, failedToken string) (string, error) {
	d.tokenMu.Lock()
	defer d.tokenMu.Unlock()

	if !d.loadedFromStore && d.store != nil {
		rt, at, exp, ok, err := d.store.LoadOAuthToken(ctx, d.cfg.Name, d.seedHash)
		if err != nil {
			return "", fmt.Errorf("onedrive %q: load oauth token: %w", d.cfg.Name, err)
		}
		if ok {
			if rt != "" {
				d.refreshToken = rt
			}
			d.accessToken = at
			d.tokenExpiresAt = exp
		}
		d.loadedFromStore = true
	}

	now := d.now()
	if !forceRefresh && d.accessToken != "" && now.Add(2*time.Minute).Before(d.tokenExpiresAt) {
		return d.accessToken, nil
	}
	// If another goroutine already refreshed past failedToken, reuse the fresh token.
	if forceRefresh && failedToken != "" && d.accessToken != "" && d.accessToken != failedToken && now.Before(d.tokenExpiresAt) {
		return d.accessToken, nil
	}

	if strings.TrimSpace(d.refreshToken) == "" {
		return "", ErrNotAuthenticated
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", d.cfg.ClientID)
	form.Set("refresh_token", d.refreshToken)
	if d.cfg.ClientSecret != "" {
		form.Set("client_secret", d.cfg.ClientSecret)
	}
	if d.cfg.RedirectURI != "" {
		form.Set("redirect_uri", d.cfg.RedirectURI)
	}

	tokenURL := d.oauthBaseURL + "/common/oauth2/v2.0/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("onedrive %q: build token request: %w", d.cfg.Name, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("onedrive %q: refresh token: %w", d.cfg.Name, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("onedrive %q: read token response: %w", d.cfg.Name, err)
	}

	var tr odTokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", fmt.Errorf("onedrive %q: decode token response (HTTP %d): %w", d.cfg.Name, resp.StatusCode, err)
	}
	if tr.Error != "" || resp.StatusCode >= 400 {
		msg := tr.ErrorDescription
		if msg == "" {
			msg = tr.Error
		}
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		return "", fmt.Errorf("onedrive %q: oauth refresh failed (HTTP %d): %s", d.cfg.Name, resp.StatusCode, msg)
	}
	if tr.AccessToken == "" {
		return "", fmt.Errorf("onedrive %q: empty access_token in refresh response", d.cfg.Name)
	}

	expiresIn := tr.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	d.accessToken = tr.AccessToken
	if tr.RefreshToken != "" {
		d.refreshToken = tr.RefreshToken
	}
	d.tokenExpiresAt = d.now().Add(time.Duration(expiresIn) * time.Second)

	if d.store != nil {
		if err := d.store.SaveOAuthToken(ctx, d.cfg.Name, d.seedHash, d.refreshToken, d.accessToken, d.tokenExpiresAt); err != nil {
			return "", fmt.Errorf("onedrive %q: persist rotated oauth token: %w", d.cfg.Name, err)
		}
	}
	return d.accessToken, nil
}

type odErrorResponse struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (d *OneDriveDriver) doGraphGet(ctx context.Context, rawURL string, out any) error {
	refreshed := false
	rateRetries := 0
	for {
		token, err := d.ensureAccessToken(ctx, false, "")
		if err != nil {
			return err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return fmt.Errorf("onedrive %q: build request: %w", d.cfg.Name, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := d.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("onedrive %q: request %s: %w", d.cfg.Name, rawURL, err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("onedrive %q: read response: %w", d.cfg.Name, readErr)
		}

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			if rateRetries >= defaultOneDriveMaxRetries {
				return fmt.Errorf("onedrive %q: throttled after %d retries (HTTP %d)", d.cfg.Name, rateRetries, resp.StatusCode)
			}
			delay, ok := parseRetryAfter(resp.Header.Get("Retry-After"), d.now())
			if !ok {
				delay = d.backoffBase << rateRetries
			}
			rateRetries++
			if err := sleepWithContext(ctx, delay); err != nil {
				return err
			}
			continue
		}

		var apiErr odErrorResponse
		_ = json.Unmarshal(body, &apiErr)

		if (resp.StatusCode == http.StatusUnauthorized || apiErr.Error.Code == "InvalidAuthenticationToken") && !refreshed {
			refreshed = true
			if _, err := d.ensureAccessToken(ctx, true, token); err != nil {
				return err
			}
			continue
		}

		if resp.StatusCode == http.StatusNotFound || apiErr.Error.Code == "itemNotFound" {
			return ErrNotFound
		}

		if resp.StatusCode >= 400 || apiErr.Error.Code != "" {
			msg := apiErr.Error.Message
			if msg == "" {
				msg = strings.TrimSpace(string(body))
			}
			return fmt.Errorf("onedrive %q: graph API error (HTTP %d, code=%s): %s", d.cfg.Name, resp.StatusCode, apiErr.Error.Code, msg)
		}

		if out != nil {
			if err := json.Unmarshal(body, out); err != nil {
				return fmt.Errorf("onedrive %q: decode response: %w", d.cfg.Name, err)
			}
		}
		return nil
	}
}

type odDriveItem struct {
	ID                   string    `json:"id"`
	Name                 string    `json:"name"`
	Size                 int64     `json:"size"`
	ETag                 string    `json:"eTag"`
	CTag                 string    `json:"cTag"`
	LastModifiedDateTime time.Time `json:"lastModifiedDateTime"`
	DownloadURL          string    `json:"@microsoft.graph.downloadUrl"`
	FileSystemInfo       *struct {
		CreatedDateTime      time.Time `json:"createdDateTime"`
		LastModifiedDateTime time.Time `json:"lastModifiedDateTime"`
	} `json:"fileSystemInfo"`
	File *struct {
		MimeType string `json:"mimeType"`
	} `json:"file"`
	Folder *struct {
		ChildCount int `json:"childCount"`
	} `json:"folder"`
}

type odChildrenResponse struct {
	Value    []odDriveItem `json:"value"`
	NextLink string        `json:"@odata.nextLink"`
}

const odListSelectFields = "id,name,size,eTag,cTag,lastModifiedDateTime,fileSystemInfo,file,folder"

func (item odDriveItem) toObj(relPath string) Obj {
	modTime := item.LastModifiedDateTime
	if item.FileSystemInfo != nil && !item.FileSystemInfo.LastModifiedDateTime.IsZero() {
		modTime = item.FileSystemInfo.LastModifiedDateTime
	}
	etag := item.ETag
	if etag == "" {
		etag = item.CTag
	}
	isDir := item.Folder != nil || item.File == nil
	var mimeType string
	if item.File != nil {
		mimeType = item.File.MimeType
	}
	return Obj{
		ID:       item.ID,
		Name:     item.Name,
		Path:     CleanPath(relPath),
		Size:     item.Size,
		ModTime:  modTime.UTC(),
		IsDir:    isDir,
		ETag:     etag,
		MimeType: mimeType,
	}
}

func (d *OneDriveDriver) List(ctx context.Context, relPath string) ([]Obj, error) {
	cleanRel := CleanPath(relPath)
	nextURL := d.itemMetaURL(cleanRel) + "/children?$top=1000&$select=" + url.QueryEscape(odListSelectFields)
	var objs []Obj
	for nextURL != "" {
		var page odChildrenResponse
		if err := d.doGraphGet(ctx, nextURL, &page); err != nil {
			return nil, err
		}
		for _, item := range page.Value {
			childRel := path.Join(cleanRel, item.Name)
			objs = append(objs, item.toObj(childRel))
		}
		nextURL = page.NextLink
	}
	return objs, nil
}

func (d *OneDriveDriver) Get(ctx context.Context, relPath string) (Obj, error) {
	cleanRel := CleanPath(relPath)
	reqURL := d.itemMetaURL(cleanRel)
	var item odDriveItem
	if err := d.doGraphGet(ctx, reqURL, &item); err != nil {
		return Obj{}, err
	}
	obj := item.toObj(cleanRel)
	if cleanRel == "/" && obj.Name == "" {
		obj.Name = "/"
	}
	return obj, nil
}

func (d *OneDriveDriver) Link(ctx context.Context, obj Obj) (*Link, error) {
	cleanRel := CleanPath(obj.Path)
	reqURL := d.itemMetaURL(cleanRel)
	var item odDriveItem
	if err := d.doGraphGet(ctx, reqURL, &item); err != nil {
		return nil, err
	}
	if item.Folder != nil || item.File == nil {
		return nil, ErrNotFile
	}
	if item.DownloadURL == "" {
		return nil, fmt.Errorf("onedrive %q: missing @microsoft.graph.downloadUrl for %s", d.cfg.Name, cleanRel)
	}

	downloadURL, err := rewriteCustomHost(item.DownloadURL, d.cfg.CustomHost)
	if err != nil {
		return nil, fmt.Errorf("onedrive %q: apply custom_host: %w", d.cfg.Name, err)
	}

	mimeType := ""
	if item.File != nil {
		mimeType = item.File.MimeType
	}
	if isGenericContentType(mimeType) {
		if mt := ContentTypeByExt(item.Name); mt != "" {
			mimeType = mt
		}
	}

	return &Link{
		URL:         downloadURL,
		MustProxy:   d.cfg.Proxy,
		ExpiresAt:   d.now().Add(d.linkTTL),
		Size:        item.Size,
		ContentType: mimeType,
	}, nil
}

func rewriteCustomHost(rawURL, customHost string) (string, error) {
	customHost = strings.TrimSpace(customHost)
	if customHost == "" {
		return rawURL, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if strings.Contains(customHost, "://") {
		cu, err := url.Parse(customHost)
		if err != nil {
			return "", err
		}
		if cu.Scheme != "" {
			u.Scheme = cu.Scheme
		}
		if cu.Host != "" {
			u.Host = cu.Host
		}
		if cu.Path != "" && cu.Path != "/" {
			u.Path = strings.TrimRight(cu.Path, "/") + "/" + strings.TrimLeft(u.Path, "/")
		}
		return u.String(), nil
	}
	u.Host = customHost
	return u.String(), nil
}

// parseRetryAfter parses an HTTP Retry-After header (seconds or HTTP-date).
func parseRetryAfter(val string, now time.Time) (time.Duration, bool) {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(val); err == nil {
		if secs < 0 {
			secs = 0
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(val); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
