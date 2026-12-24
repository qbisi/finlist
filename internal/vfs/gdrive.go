package vfs

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/qbisi/finlist/internal/config"
)

const (
	defaultGDriveAPIBaseURL  = "https://www.googleapis.com/drive/v3"
	defaultGDriveTokenURL    = "https://oauth2.googleapis.com/token"
	defaultGDriveLinkTTL     = 45 * time.Minute
	defaultGDriveBackoffBase = 500 * time.Millisecond
	defaultGDriveMaxRetries  = 4
	defaultGDriveIDCacheTTL  = 10 * time.Minute

	gdFolderMimeType   = "application/vnd.google-apps.folder"
	gdShortcutMimeType = "application/vnd.google-apps.shortcut"
	gdListFields       = "nextPageToken,files(id,name,mimeType,size,modifiedTime,md5Checksum,shortcutDetails)"
	gdFileFields       = "id,name,mimeType,size,modifiedTime,md5Checksum,shortcutDetails"
)

// GDriveOption customizes a GDriveDriver instance (primarily for testing).
type GDriveOption func(*GDriveDriver)

// WithGDriveEndpoints overrides the OAuth token endpoint and Drive v3 API base URL.
func WithGDriveEndpoints(tokenURL, apiBaseURL string) GDriveOption {
	return func(d *GDriveDriver) {
		if tokenURL != "" {
			d.tokenURL = strings.TrimRight(tokenURL, "/")
		}
		if apiBaseURL != "" {
			d.apiBaseURL = strings.TrimRight(apiBaseURL, "/")
		}
	}
}

// WithGDriveHTTPClient overrides the HTTP client used for Drive API & OAuth calls.
func WithGDriveHTTPClient(c *http.Client) GDriveOption {
	return func(d *GDriveDriver) {
		if c != nil {
			d.httpClient = c
		}
	}
}

// WithGDriveNow overrides the clock function.
func WithGDriveNow(fn func() time.Time) GDriveOption {
	return func(d *GDriveDriver) {
		if fn != nil {
			d.now = fn
		}
	}
}

// WithGDriveBackoffBase overrides the base exponential backoff delay for 403/429 retries.
func WithGDriveBackoffBase(base time.Duration) GDriveOption {
	return func(d *GDriveDriver) {
		if base > 0 {
			d.backoffBase = base
		}
	}
}

type gdServiceAccount struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

type gdCachedID struct {
	id        string
	isDir     bool
	expiresAt time.Time
}

// GDriveDriver implements a strictly read-only Google Drive API v3 VFS driver.
type GDriveDriver struct {
	cfg         config.MountConfig
	store       TokenStore
	seedHash    string
	rootID      string
	tokenURL    string
	apiBaseURL  string
	linkTTL     time.Duration
	httpClient  *http.Client
	now         func() time.Time
	backoffBase time.Duration

	saCreds      *gdServiceAccount
	saPrivateKey *rsa.PrivateKey

	tokenMu         sync.Mutex
	loadedFromStore bool
	refreshToken    string
	accessToken     string
	tokenExpiresAt  time.Time

	idMu    sync.RWMutex
	idCache map[string]gdCachedID
}

// NewGDriveDriver creates a new Google Drive v3 read-only VFS driver.
// For OAuth mounts, RefreshToken is optional; if omitted and no persisted token
// exists in store, the driver initializes cleanly in an unauthorized state and
// returns ErrNotAuthenticated on List/Get/Link until authorized via SetToken or ExchangeAuthCode.
func NewGDriveDriver(cfg config.MountConfig, store TokenStore, opts ...GDriveOption) (*GDriveDriver, error) {
	rootID := strings.TrimSpace(cfg.RootFolderID)
	if rootID == "" {
		rootID = "root"
	}

	linkTTL := cfg.LinkTTL
	if linkTTL <= 0 {
		linkTTL = defaultGDriveLinkTTL
	}
	cfg.RefreshToken = strings.TrimSpace(cfg.RefreshToken)

	seedHash := ""
	if cfg.RefreshToken != "" {
		seedHash = SeedHash(cfg.RefreshToken)
	}

	d := &GDriveDriver{
		cfg:          cfg,
		store:        store,
		seedHash:     seedHash,
		rootID:       rootID,
		tokenURL:     defaultGDriveTokenURL,
		apiBaseURL:   defaultGDriveAPIBaseURL,
		linkTTL:      linkTTL,
		httpClient:   &http.Client{Timeout: 30 * time.Second},
		now:          time.Now,
		backoffBase:  defaultGDriveBackoffBase,
		refreshToken: cfg.RefreshToken,
		idCache:      make(map[string]gdCachedID),
	}

	if strings.TrimSpace(cfg.ServiceAccountFile) != "" {
		sa, key, err := loadServiceAccount(cfg.ServiceAccountFile)
		if err != nil {
			return nil, fmt.Errorf("gdrive driver %q: %w", cfg.Name, err)
		}
		d.saCreds = sa
		d.saPrivateKey = key
		if sa.TokenURI != "" {
			d.tokenURL = sa.TokenURI
		}
	} else {
		if strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.ClientSecret) == "" {
			return nil, fmt.Errorf("gdrive driver %q: client_id and client_secret (or service_account_file) are required", cfg.Name)
		}
	}

	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}

	if d.saCreds == nil && d.store != nil {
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

func loadServiceAccount(filePath string) (*gdServiceAccount, *rsa.PrivateKey, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return nil, nil, fmt.Errorf("read service account file: %w", err)
	}
	var sa gdServiceAccount
	if err := json.Unmarshal(raw, &sa); err != nil {
		return nil, nil, fmt.Errorf("parse service account json: %w", err)
	}
	if sa.ClientEmail == "" || sa.PrivateKey == "" {
		return nil, nil, errors.New("service account json missing client_email or private_key")
	}
	block, _ := pem.Decode([]byte(sa.PrivateKey))
	if block == nil {
		return nil, nil, errors.New("service account private_key is not valid PEM")
	}
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, nil, errors.New("service account private_key is not RSA")
		}
		return &sa, rsaKey, nil
	}
	rsaKey, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse service account private key: %w", err)
	}
	return &sa, rsaKey, nil
}

func (d *GDriveDriver) Name() string { return d.cfg.Name }
func (d *GDriveDriver) Type() string { return "gdrive" }

// AuthStatus returns the public authorization status of this Google Drive mount without exposing secrets.
func (d *GDriveDriver) AuthStatus() MountStatus {
	authorized := true
	if d.saCreds == nil {
		d.tokenMu.Lock()
		authorized = strings.TrimSpace(d.refreshToken) != "" || (d.accessToken != "" && d.now().Before(d.tokenExpiresAt))
		d.tokenMu.Unlock()
	}
	return MountStatus{
		Name:       d.cfg.Name,
		MountPath:  CleanPath(d.cfg.MountPath),
		Type:       d.Type(),
		Authorized: authorized,
		NeedsAuth:  !authorized,
		ClientID:   d.cfg.ClientID,
	}
}

// SetToken updates in-memory OAuth tokens under the refresh mutex and persists them
// to TokenStore with seedHash="" so interactive authorization takes precedence immediately.
func (d *GDriveDriver) SetToken(ctx context.Context, refreshToken, accessToken string, expiresAt time.Time) error {
	if d.saCreds != nil {
		return fmt.Errorf("%w: gdrive %q uses a service account", ErrOAuthUnsupported, d.cfg.Name)
	}
	refreshToken = strings.TrimSpace(refreshToken)
	accessToken = strings.TrimSpace(accessToken)
	if refreshToken == "" {
		return fmt.Errorf("%w: gdrive %q refresh_token must not be empty", ErrInvalidOAuthInput, d.cfg.Name)
	}

	d.tokenMu.Lock()
	if d.store != nil {
		if err := d.store.SaveOAuthToken(ctx, d.cfg.Name, "", refreshToken, accessToken, expiresAt); err != nil {
			d.tokenMu.Unlock()
			return fmt.Errorf("gdrive %q: persist oauth token: %w", d.cfg.Name, err)
		}
	}
	d.seedHash = ""
	d.refreshToken = refreshToken
	d.accessToken = accessToken
	d.tokenExpiresAt = expiresAt
	d.loadedFromStore = true
	d.tokenMu.Unlock()

	d.idMu.Lock()
	clear(d.idCache)
	d.idMu.Unlock()
	return nil
}

// ExchangeAuthCode exchanges a Google OAuth2 authorization code using this mount's
// server-side client_id and client_secret, then persists and hot-activates the tokens.
func (d *GDriveDriver) ExchangeAuthCode(ctx context.Context, code, redirectURI, codeVerifier string) error {
	if d.saCreds != nil {
		return fmt.Errorf("%w: gdrive %q uses a service account", ErrOAuthUnsupported, d.cfg.Name)
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return fmt.Errorf("%w: gdrive %q code must not be empty", ErrInvalidOAuthInput, d.cfg.Name)
	}
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		redirectURI = strings.TrimSpace(d.cfg.RedirectURI)
	}
	if redirectURI == "" {
		return fmt.Errorf("%w: gdrive %q redirect_uri is required for auth code exchange", ErrInvalidOAuthInput, d.cfg.Name)
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", d.cfg.ClientID)
	form.Set("client_secret", d.cfg.ClientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	if cv := strings.TrimSpace(codeVerifier); cv != "" {
		form.Set("code_verifier", cv)
	}

	res, err := exchangeAuthorizationCodeWithClock(ctx, d.httpClient, d.tokenURL, form, "gdrive", d.now)
	if err != nil {
		return err
	}
	if strings.TrimSpace(res.RefreshToken) == "" {
		return fmt.Errorf("gdrive %q: token exchange did not return a refresh_token (ensure access_type=offline&prompt=consent)", d.cfg.Name)
	}
	return d.SetToken(ctx, res.RefreshToken, res.AccessToken, res.ExpiresAt)
}

func (d *GDriveDriver) requireAuthenticated(ctx context.Context) error {
	if d.saCreds != nil {
		return nil
	}
	d.tokenMu.Lock()
	defer d.tokenMu.Unlock()
	if !d.loadedFromStore && d.store != nil {
		rt, at, exp, ok, err := d.store.LoadOAuthToken(ctx, d.cfg.Name, d.seedHash)
		if err != nil {
			return fmt.Errorf("gdrive %q: load oauth token: %w", d.cfg.Name, err)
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
	if strings.TrimSpace(d.refreshToken) == "" && (d.accessToken == "" || !d.now().Before(d.tokenExpiresAt)) {
		return ErrNotAuthenticated
	}
	return nil
}

type gdTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int    `json:"expires_in"`
	TokenType        string `json:"token_type"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (d *GDriveDriver) buildServiceAccountAssertion(now time.Time) (string, error) {
	headerJSON := `{"alg":"RS256","typ":"JWT"}`
	claims := map[string]any{
		"iss":   d.saCreds.ClientEmail,
		"scope": "https://www.googleapis.com/auth/drive.readonly",
		"aud":   d.tokenURL,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString([]byte(headerJSON)) + "." + enc.EncodeToString(claimsJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, d.saPrivateKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}

func (d *GDriveDriver) ensureAccessToken(ctx context.Context, forceRefresh bool, failedToken string) (string, time.Time, error) {
	d.tokenMu.Lock()
	defer d.tokenMu.Unlock()

	if d.saCreds == nil && !d.loadedFromStore && d.store != nil {
		rt, at, exp, ok, err := d.store.LoadOAuthToken(ctx, d.cfg.Name, d.seedHash)
		if err != nil {
			return "", time.Time{}, fmt.Errorf("gdrive %q: load oauth token: %w", d.cfg.Name, err)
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
		return d.accessToken, d.tokenExpiresAt, nil
	}
	if forceRefresh && failedToken != "" && d.accessToken != "" && d.accessToken != failedToken && now.Before(d.tokenExpiresAt) {
		return d.accessToken, d.tokenExpiresAt, nil
	}

	form := url.Values{}
	if d.saCreds != nil {
		assertion, err := d.buildServiceAccountAssertion(now)
		if err != nil {
			return "", time.Time{}, fmt.Errorf("gdrive %q: sign service account jwt: %w", d.cfg.Name, err)
		}
		form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
		form.Set("assertion", assertion)
	} else {
		if strings.TrimSpace(d.refreshToken) == "" {
			return "", time.Time{}, ErrNotAuthenticated
		}
		// Intentionally omit redirect_uri on OAuth refresh.
		form.Set("grant_type", "refresh_token")
		form.Set("client_id", d.cfg.ClientID)
		form.Set("client_secret", d.cfg.ClientSecret)
		form.Set("refresh_token", d.refreshToken)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("gdrive %q: build token request: %w", d.cfg.Name, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("gdrive %q: refresh token: %w", d.cfg.Name, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("gdrive %q: read token response: %w", d.cfg.Name, err)
	}

	var tr gdTokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", time.Time{}, fmt.Errorf("gdrive %q: decode token response (HTTP %d): %w", d.cfg.Name, resp.StatusCode, err)
	}
	if tr.Error != "" || resp.StatusCode >= 400 {
		msg := tr.ErrorDescription
		if msg == "" {
			msg = tr.Error
		}
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		return "", time.Time{}, fmt.Errorf("gdrive %q: oauth refresh failed (HTTP %d): %s", d.cfg.Name, resp.StatusCode, msg)
	}
	if tr.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("gdrive %q: empty access_token in refresh response", d.cfg.Name)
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

	if d.saCreds == nil && d.store != nil {
		if err := d.store.SaveOAuthToken(ctx, d.cfg.Name, d.seedHash, d.refreshToken, d.accessToken, d.tokenExpiresAt); err != nil {
			return "", time.Time{}, fmt.Errorf("gdrive %q: persist oauth token: %w", d.cfg.Name, err)
		}
	}
	return d.accessToken, d.tokenExpiresAt, nil
}

type gdErrorResponse struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Errors  []struct {
			Domain  string `json:"domain"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"errors"`
	} `json:"error"`
}

func isGDriveRateLimitError(statusCode int, apiErr gdErrorResponse) bool {
	if statusCode == http.StatusTooManyRequests || statusCode == http.StatusInternalServerError || statusCode == http.StatusBadGateway || statusCode == http.StatusServiceUnavailable {
		return true
	}
	if statusCode == http.StatusForbidden {
		for _, item := range apiErr.Error.Errors {
			switch item.Reason {
			case "rateLimitExceeded", "userRateLimitExceeded", "sharingRateLimitExceeded", "backendError", "quotaExceeded":
				return true
			}
		}
	}
	return false
}

func (d *GDriveDriver) doDriveGet(ctx context.Context, endpointPath string, query url.Values, out any) error {
	q := url.Values{}
	for k, vals := range query {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	q.Set("includeItemsFromAllDrives", "true")
	q.Set("supportsAllDrives", "true")

	reqURL := d.apiBaseURL + endpointPath + "?" + q.Encode()

	authRetried := false
	rateRetries := 0
	for {
		token, _, err := d.ensureAccessToken(ctx, false, "")
		if err != nil {
			return err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return fmt.Errorf("gdrive %q: build request: %w", d.cfg.Name, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := d.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("gdrive %q: request %s: %w", d.cfg.Name, endpointPath, err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("gdrive %q: read response: %w", d.cfg.Name, readErr)
		}

		var apiErr gdErrorResponse
		if resp.StatusCode >= 400 {
			_ = json.Unmarshal(body, &apiErr)
		}

		// Bounded 1x 401 retry after mutex-protected token refresh.
		if resp.StatusCode == http.StatusUnauthorized {
			if authRetried {
				return fmt.Errorf("gdrive %q: unauthorized after token refresh (HTTP 401): %s", d.cfg.Name, strings.TrimSpace(string(body)))
			}
			authRetried = true
			if _, _, err := d.ensureAccessToken(ctx, true, token); err != nil {
				return err
			}
			continue
		}

		if isGDriveRateLimitError(resp.StatusCode, apiErr) {
			if rateRetries >= defaultGDriveMaxRetries {
				return fmt.Errorf("gdrive %q: rate limited after %d retries (HTTP %d): %s", d.cfg.Name, rateRetries, resp.StatusCode, apiErr.Error.Message)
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

		if resp.StatusCode == http.StatusNotFound {
			return ErrNotFound
		}

		if resp.StatusCode >= 400 {
			msg := apiErr.Error.Message
			if msg == "" {
				msg = strings.TrimSpace(string(body))
			}
			return fmt.Errorf("gdrive %q: API error (HTTP %d): %s", d.cfg.Name, resp.StatusCode, msg)
		}

		if out != nil {
			if err := json.Unmarshal(body, out); err != nil {
				return fmt.Errorf("gdrive %q: decode response: %w", d.cfg.Name, err)
			}
		}
		return nil
	}
}

type gdFile struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	MimeType        string    `json:"mimeType"`
	Size            string    `json:"size"`
	ModifiedTime    time.Time `json:"modifiedTime"`
	MD5Checksum     string    `json:"md5Checksum"`
	ShortcutDetails *struct {
		TargetID       string `json:"targetId"`
		TargetMimeType string `json:"targetMimeType"`
	} `json:"shortcutDetails"`
}

type gdFilesListResponse struct {
	NextPageToken string   `json:"nextPageToken"`
	Files         []gdFile `json:"files"`
}

func (d *GDriveDriver) cacheID(relPath, id string, isDir bool) {
	d.idMu.Lock()
	d.idCache[CleanPath(relPath)] = gdCachedID{
		id:        id,
		isDir:     isDir,
		expiresAt: d.now().Add(defaultGDriveIDCacheTTL),
	}
	d.idMu.Unlock()
}

func (d *GDriveDriver) lookupCachedID(relPath string) (gdCachedID, bool) {
	d.idMu.RLock()
	entry, ok := d.idCache[CleanPath(relPath)]
	d.idMu.RUnlock()
	if !ok || !d.now().Before(entry.expiresAt) {
		return gdCachedID{}, false
	}
	return entry, true
}

func (d *GDriveDriver) evictCachedID(relPath string) {
	d.idMu.Lock()
	delete(d.idCache, CleanPath(relPath))
	d.idMu.Unlock()
}

func escapeDriveQueryLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return s
}

func (d *GDriveDriver) getFileByID(ctx context.Context, id string) (gdFile, error) {
	q := url.Values{}
	q.Set("fields", gdFileFields)
	var f gdFile
	if err := d.doDriveGet(ctx, "/files/"+url.PathEscape(id), q, &f); err != nil {
		return gdFile{}, err
	}
	return f, nil
}

func (d *GDriveDriver) resolveShortcut(ctx context.Context, f gdFile) (gdFile, error) {
	if f.MimeType != gdShortcutMimeType || f.ShortcutDetails == nil || f.ShortcutDetails.TargetID == "" {
		return f, nil
	}
	targetID := f.ShortcutDetails.TargetID
	targetMime := f.ShortcutDetails.TargetMimeType
	visibleName := f.Name

	f.ID = targetID
	if targetMime == gdFolderMimeType {
		f.MimeType = gdFolderMimeType
		return f, nil
	}

	target, err := d.getFileByID(ctx, targetID)
	if err != nil {
		// Fall back to shortcut metadata if target metadata lookup fails.
		if targetMime != "" {
			f.MimeType = targetMime
		}
		return f, nil
	}
	target.Name = visibleName
	if target.ID == "" {
		target.ID = targetID
	}
	return target, nil
}

func gdFileToObj(f gdFile, relPath string) Obj {
	size, _ := strconv.ParseInt(f.Size, 10, 64)
	isDir := f.MimeType == gdFolderMimeType
	mimeType := f.MimeType
	if isDir {
		mimeType = ""
	} else if isGenericContentType(mimeType) {
		if mt := ContentTypeByExt(f.Name); mt != "" {
			mimeType = mt
		}
	}
	return Obj{
		ID:       f.ID,
		Name:     f.Name,
		Path:     CleanPath(relPath),
		Size:     size,
		ModTime:  f.ModifiedTime.UTC(),
		IsDir:    isDir,
		ETag:     f.MD5Checksum,
		MimeType: mimeType,
	}
}

func (d *GDriveDriver) findChildByName(ctx context.Context, parentID, name string) (gdFile, error) {
	q := url.Values{}
	q.Set("q", fmt.Sprintf("'%s' in parents and name = '%s' and trashed = false", escapeDriveQueryLiteral(parentID), escapeDriveQueryLiteral(name)))
	q.Set("fields", gdListFields)
	q.Set("pageSize", "10")

	var resp gdFilesListResponse
	if err := d.doDriveGet(ctx, "/files", q, &resp); err != nil {
		return gdFile{}, err
	}
	if len(resp.Files) == 0 {
		return gdFile{}, ErrNotFound
	}
	return d.resolveShortcut(ctx, resp.Files[0])
}

func (d *GDriveDriver) resolvePathToFile(ctx context.Context, relPath string) (gdFile, error) {
	cleanRel := CleanPath(relPath)
	if cleanRel == "/" {
		return gdFile{
			ID:       d.rootID,
			Name:     "/",
			MimeType: gdFolderMimeType,
		}, nil
	}

	if cached, ok := d.lookupCachedID(cleanRel); ok {
		f, err := d.getFileByID(ctx, cached.id)
		if err == nil {
			f, err = d.resolveShortcut(ctx, f)
			if err == nil {
				f.Name = path.Base(cleanRel)
				return f, nil
			}
		}
		if IsNotFound(err) {
			d.evictCachedID(cleanRel)
		} else if err != nil {
			return gdFile{}, err
		}
	}

	segments := strings.Split(strings.TrimPrefix(cleanRel, "/"), "/")
	curID := d.rootID
	curPath := ""
	var curFile gdFile

	for i, seg := range segments {
		curPath += "/" + seg
		isLast := i == len(segments)-1
		if !isLast {
			if cached, ok := d.lookupCachedID(curPath); ok && cached.isDir {
				curID = cached.id
				continue
			}
		}
		child, err := d.findChildByName(ctx, curID, seg)
		if err != nil {
			return gdFile{}, err
		}
		isDir := child.MimeType == gdFolderMimeType
		d.cacheID(curPath, child.ID, isDir)
		if !isLast && !isDir {
			return gdFile{}, ErrNotDir
		}
		curID = child.ID
		curFile = child
	}
	return curFile, nil
}

func (d *GDriveDriver) resolvePathToDirID(ctx context.Context, relPath string) (string, error) {
	cleanRel := CleanPath(relPath)
	if cleanRel == "/" {
		return d.rootID, nil
	}
	if cached, ok := d.lookupCachedID(cleanRel); ok {
		if !cached.isDir {
			return "", ErrNotDir
		}
		return cached.id, nil
	}
	f, err := d.resolvePathToFile(ctx, cleanRel)
	if err != nil {
		return "", err
	}
	if f.MimeType != gdFolderMimeType {
		return "", ErrNotDir
	}
	return f.ID, nil
}

func (d *GDriveDriver) List(ctx context.Context, relPath string) ([]Obj, error) {
	cleanRel := CleanPath(relPath)
	folderID, err := d.resolvePathToDirID(ctx, cleanRel)
	if err != nil {
		return nil, err
	}

	var objs []Obj
	pageToken := ""
	for {
		q := url.Values{}
		q.Set("q", fmt.Sprintf("'%s' in parents and trashed = false", escapeDriveQueryLiteral(folderID)))
		q.Set("fields", gdListFields)
		q.Set("pageSize", "1000")
		q.Set("orderBy", "folder,name")
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}

		var page gdFilesListResponse
		if err := d.doDriveGet(ctx, "/files", q, &page); err != nil {
			return nil, err
		}
		for _, f := range page.Files {
			resolved, err := d.resolveShortcut(ctx, f)
			if err != nil {
				return nil, err
			}
			childRel := path.Join(cleanRel, resolved.Name)
			obj := gdFileToObj(resolved, childRel)
			d.cacheID(childRel, obj.ID, obj.IsDir)
			objs = append(objs, obj)
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}
	return objs, nil
}

func (d *GDriveDriver) Get(ctx context.Context, relPath string) (Obj, error) {
	cleanRel := CleanPath(relPath)
	if cleanRel == "/" {
		if err := d.requireAuthenticated(ctx); err != nil {
			return Obj{}, err
		}
	}
	f, err := d.resolvePathToFile(ctx, cleanRel)
	if err != nil {
		return Obj{}, err
	}
	obj := gdFileToObj(f, cleanRel)
	if cleanRel == "/" {
		obj.Name = "/"
		obj.IsDir = true
	}
	return obj, nil
}

func (d *GDriveDriver) Link(ctx context.Context, obj Obj) (*Link, error) {
	if obj.IsDir {
		return nil, ErrNotFile
	}
	fileID := obj.ID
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

	token, tokenExp, err := d.ensureAccessToken(ctx, false, "")
	if err != nil {
		return nil, err
	}

	now := d.now()
	linkExp := now.Add(d.linkTTL)
	if !tokenExp.IsZero() {
		safeTokenExp := tokenExp.Add(-2 * time.Minute)
		if safeTokenExp.After(now) && safeTokenExp.Before(linkExp) {
			linkExp = safeTokenExp
		}
	}

	if isGenericContentType(mimeType) {
		if mt := ContentTypeByExt(name); mt != "" {
			mimeType = mt
		}
	}

	mediaURL := fmt.Sprintf("%s/files/%s?alt=media&acknowledgeAbuse=true&supportsAllDrives=true&includeItemsFromAllDrives=true",
		d.apiBaseURL, url.PathEscape(fileID))

	return &Link{
		URL: mediaURL,
		Headers: http.Header{
			"Authorization": {"Bearer " + token},
		},
		MustProxy:   true,
		ExpiresAt:   linkExp,
		Size:        size,
		ContentType: mimeType,
	}, nil
}
