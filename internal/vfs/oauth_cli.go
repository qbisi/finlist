package vfs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	defaultOneDriveAuthScopes = "offline_access Files.Read.All Sites.Read.All User.Read"
	defaultGDriveAuthScopes   = "https://www.googleapis.com/auth/drive.readonly"
	defaultGDriveAuthURL      = "https://accounts.google.com/o/oauth2/v2/auth"
)

// OAuthResult contains the tokens obtained by an interactive CLI authorization flow.
type OAuthResult struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	Scope        string
	ExpiresAt    time.Time
}

// OneDriveAuthOptions configures AuthOneDrive.
type OneDriveAuthOptions struct {
	Region       string       // global (default) | cn | us | de
	ClientID     string       // required
	ClientSecret string       // optional for public clients
	Scopes       string       // defaults to read-only OneDrive/SharePoint scopes
	UseCallback  bool         // false (default) = Device Code Flow; true = local HTTP callback
	Port         int          // callback port when UseCallback is true (0 = ephemeral)
	RedirectURI  string       // optional override in callback mode
	OAuthBaseURL string       // optional override for testing
	HTTPClient   *http.Client // optional override
	Out          io.Writer    // defaults to os.Stdout
}

// GDriveAuthOptions configures AuthGDrive.
type GDriveAuthOptions struct {
	ClientID     string       // required
	ClientSecret string       // required
	Scopes       string       // defaults to drive.readonly
	Port         int          // local callback port (0 = ephemeral)
	RedirectURI  string       // optional override (e.g. Web App callback pointing to 127.0.0.1)
	AuthURL      string       // optional override
	TokenURL     string       // optional override
	HTTPClient   *http.Client // optional override
	Out          io.Writer    // defaults to os.Stdout
}

// AuthOneDrive runs interactive OAuth2 authorization for OneDrive/SharePoint.
// By default it uses Microsoft's Device Code Flow (requiring no redirect URI);
// set opts.UseCallback=true to use a temporary local http://127.0.0.1:<port>/callback server.
func AuthOneDrive(ctx context.Context, opts OneDriveAuthOptions) (*OAuthResult, error) {
	if strings.TrimSpace(opts.ClientID) == "" {
		return nil, errors.New("onedrive auth: client_id is required")
	}
	region := strings.ToLower(strings.TrimSpace(opts.Region))
	if region == "" {
		region = "global"
	}
	host, ok := oneDriveRegions[region]
	if !ok {
		return nil, fmt.Errorf("onedrive auth: unsupported region %q", opts.Region)
	}
	oauthBase := strings.TrimRight(opts.OAuthBaseURL, "/")
	if oauthBase == "" {
		oauthBase = host.OAuth
	}
	scopes := strings.TrimSpace(opts.Scopes)
	if scopes == "" {
		scopes = defaultOneDriveAuthScopes
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}

	if opts.UseCallback {
		return authOneDriveCallback(ctx, oauthBase, scopes, opts, client, out)
	}
	return authOneDriveDeviceCode(ctx, oauthBase, scopes, opts, client, out)
}

type odDeviceCodeResponse struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	Message         string `json:"message"`
	Error           string `json:"error"`
	ErrorDesc       string `json:"error_description"`
}

func authOneDriveDeviceCode(ctx context.Context, oauthBase, scopes string, opts OneDriveAuthOptions, client *http.Client, out io.Writer) (*OAuthResult, error) {
	form := url.Values{}
	form.Set("client_id", opts.ClientID)
	form.Set("scope", scopes)

	dcURL := oauthBase + "/common/oauth2/v2.0/devicecode"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dcURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("onedrive auth: build devicecode request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("onedrive auth: request devicecode: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("onedrive auth: read devicecode response: %w", readErr)
	}

	var dc odDeviceCodeResponse
	if err := json.Unmarshal(body, &dc); err != nil {
		return nil, fmt.Errorf("onedrive auth: decode devicecode response: %w", err)
	}
	if dc.Error != "" || resp.StatusCode >= 400 {
		return nil, fmt.Errorf("onedrive auth: devicecode failed: %s (%s)", dc.Error, dc.ErrorDesc)
	}
	if dc.DeviceCode == "" {
		return nil, errors.New("onedrive auth: empty device_code in response")
	}

	if dc.Message != "" {
		fmt.Fprintln(out, dc.Message)
	} else {
		fmt.Fprintf(out, "Open %s and enter code: %s\n", dc.VerificationURI, dc.UserCode)
	}

	interval := time.Duration(dc.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)
	if dc.ExpiresIn <= 0 {
		deadline = time.Now().Add(15 * time.Minute)
	}

	tokenURL := oauthBase + "/common/oauth2/v2.0/token"
	for {
		if time.Now().After(deadline) {
			return nil, errors.New("onedrive auth: device code expired")
		}
		if err := sleepWithContext(ctx, interval); err != nil {
			return nil, err
		}

		pollForm := url.Values{}
		pollForm.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
		pollForm.Set("client_id", opts.ClientID)
		pollForm.Set("device_code", dc.DeviceCode)
		if opts.ClientSecret != "" {
			pollForm.Set("client_secret", opts.ClientSecret)
		}

		pollReq, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(pollForm.Encode()))
		if err != nil {
			return nil, err
		}
		pollReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		pollResp, err := client.Do(pollReq)
		if err != nil {
			return nil, fmt.Errorf("onedrive auth: poll token: %w", err)
		}
		pollBody, readErr := io.ReadAll(io.LimitReader(pollResp.Body, 1<<20))
		_ = pollResp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}

		var tr odTokenResponse
		if err := json.Unmarshal(pollBody, &tr); err != nil {
			return nil, fmt.Errorf("onedrive auth: decode token poll response: %w", err)
		}
		switch tr.Error {
		case "":
			if pollResp.StatusCode >= 400 {
				return nil, fmt.Errorf("onedrive auth: token poll HTTP %d: %s", pollResp.StatusCode, strings.TrimSpace(string(pollBody)))
			}
			expiresIn := tr.ExpiresIn
			if expiresIn <= 0 {
				expiresIn = 3600
			}
			return &OAuthResult{
				AccessToken:  tr.AccessToken,
				RefreshToken: tr.RefreshToken,
				TokenType:    tr.TokenType,
				Scope:        tr.Scope,
				ExpiresAt:    time.Now().Add(time.Duration(expiresIn) * time.Second),
			}, nil
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
			continue
		default:
			return nil, fmt.Errorf("onedrive auth: %s: %s", tr.Error, tr.ErrorDescription)
		}
	}
}

func authOneDriveCallback(ctx context.Context, oauthBase, scopes string, opts OneDriveAuthOptions, client *http.Client, out io.Writer) (*OAuthResult, error) {
	state, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	codeVerifier, codeChallenge, err := generatePKCE()
	if err != nil {
		return nil, err
	}

	listenAddr, callbackPath, explicitRedirect, err := resolveCallbackListener(opts.Port, opts.RedirectURI)
	if err != nil {
		return nil, fmt.Errorf("onedrive auth: %w", err)
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("onedrive auth: listen %s: %w", listenAddr, err)
	}
	defer ln.Close()

	redirectURI := explicitRedirect
	if redirectURI == "" {
		redirectURI = fmt.Sprintf("http://%s%s", ln.Addr().String(), callbackPath)
	}

	q := url.Values{}
	q.Set("client_id", opts.ClientID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", redirectURI)
	q.Set("response_mode", "query")
	q.Set("scope", scopes)
	q.Set("state", state)
	if opts.ClientSecret == "" {
		q.Set("code_challenge", codeChallenge)
		q.Set("code_challenge_method", "S256")
	}

	authURL := oauthBase + "/common/oauth2/v2.0/authorize?" + q.Encode()
	fmt.Fprintf(out, "Open the following URL in your browser to authorize OneDrive:\n%s\n", authURL)

	code, err := waitForAuthCallback(ctx, ln, callbackPath, state)
	if err != nil {
		return nil, fmt.Errorf("onedrive auth: %w", err)
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", opts.ClientID)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	if opts.ClientSecret != "" {
		form.Set("client_secret", opts.ClientSecret)
	} else {
		form.Set("code_verifier", codeVerifier)
	}

	tokenURL := oauthBase + "/common/oauth2/v2.0/token"
	return exchangeAuthorizationCode(ctx, client, tokenURL, form, "onedrive")
}

// AuthGDrive starts a temporary local http://127.0.0.1:<port>/callback server to perform
// OAuth2 authorization code exchange for Google Drive and obtain an offline refresh token.
func AuthGDrive(ctx context.Context, opts GDriveAuthOptions) (*OAuthResult, error) {
	if strings.TrimSpace(opts.ClientID) == "" || strings.TrimSpace(opts.ClientSecret) == "" {
		return nil, errors.New("gdrive auth: client_id and client_secret are required")
	}
	scopes := strings.TrimSpace(opts.Scopes)
	if scopes == "" {
		scopes = defaultGDriveAuthScopes
	}
	authBase := strings.TrimSpace(opts.AuthURL)
	if authBase == "" {
		authBase = defaultGDriveAuthURL
	}
	tokenURL := strings.TrimSpace(opts.TokenURL)
	if tokenURL == "" {
		tokenURL = defaultGDriveTokenURL
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}

	state, err := randomHex(16)
	if err != nil {
		return nil, err
	}

	listenAddr, callbackPath, explicitRedirect, err := resolveCallbackListener(opts.Port, opts.RedirectURI)
	if err != nil {
		return nil, fmt.Errorf("gdrive auth: %w", err)
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("gdrive auth: listen %s: %w", listenAddr, err)
	}
	defer ln.Close()

	redirectURI := explicitRedirect
	if redirectURI == "" {
		redirectURI = fmt.Sprintf("http://%s%s", ln.Addr().String(), callbackPath)
	}

	authURL := buildGDriveAuthURLWithBase(authBase, opts.ClientID, redirectURI, state, scopes)
	fmt.Fprintf(out, "Open the following URL in your browser to authorize Google Drive:\n%s\n", authURL)

	code, err := waitForAuthCallback(ctx, ln, callbackPath, state)
	if err != nil {
		return nil, fmt.Errorf("gdrive auth: %w", err)
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", opts.ClientID)
	form.Set("client_secret", opts.ClientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)

	return exchangeAuthorizationCode(ctx, client, tokenURL, form, "gdrive")
}

// BuildGDriveAuthURL builds the Google OAuth2 authorization URL with offline access
// and explicit consent prompt so Google always returns a refresh_token.
func BuildGDriveAuthURL(clientID, redirectURI, state, scopes string) string {
	return buildGDriveAuthURLWithBase(defaultGDriveAuthURL, clientID, redirectURI, state, scopes)
}

func buildGDriveAuthURLWithBase(authBase, clientID, redirectURI, state, scopes string) string {
	authBase = strings.TrimSpace(authBase)
	if authBase == "" {
		authBase = defaultGDriveAuthURL
	}
	scopes = strings.TrimSpace(scopes)
	if scopes == "" {
		scopes = defaultGDriveAuthScopes
	}
	q := url.Values{}
	q.Set("client_id", strings.TrimSpace(clientID))
	q.Set("redirect_uri", strings.TrimSpace(redirectURI))
	q.Set("response_type", "code")
	q.Set("scope", scopes)
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	if strings.TrimSpace(state) != "" {
		q.Set("state", strings.TrimSpace(state))
	}
	return authBase + "?" + q.Encode()
}

// ExtractAuthCode parses either a full pasted OAuth callback URL
// (e.g. "http://127.0.0.1:53682/callback?code=...&state=...") or a raw
// authorization code string for headless CLI flows.
func ExtractAuthCode(input string) (code string, state string, err error) {
	s := strings.TrimSpace(input)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" {
		return "", "", errors.New("empty authorization code or callback URL")
	}

	if strings.Contains(s, "://") || strings.HasPrefix(s, "/") || strings.Contains(s, "?") {
		u, parseErr := url.Parse(s)
		if parseErr != nil {
			return "", "", fmt.Errorf("invalid callback URL: %w", parseErr)
		}
		q := u.Query()
		if errCode := strings.TrimSpace(q.Get("error")); errCode != "" {
			errDesc := strings.TrimSpace(q.Get("error_description"))
			if errDesc != "" {
				return "", strings.TrimSpace(q.Get("state")), fmt.Errorf("oauth error %s: %s", errCode, errDesc)
			}
			return "", strings.TrimSpace(q.Get("state")), fmt.Errorf("oauth error %s", errCode)
		}
		c := strings.TrimSpace(q.Get("code"))
		if c == "" {
			return "", strings.TrimSpace(q.Get("state")), errors.New("callback URL is missing the code query parameter")
		}
		return c, strings.TrimSpace(q.Get("state")), nil
	}

	if strings.HasPrefix(s, "code=") || strings.Contains(s, "&code=") || strings.HasPrefix(s, "error=") || strings.Contains(s, "&error=") {
		q, parseErr := url.ParseQuery(s)
		if parseErr != nil {
			return "", "", fmt.Errorf("invalid callback query string: %w", parseErr)
		}
		if errCode := strings.TrimSpace(q.Get("error")); errCode != "" {
			errDesc := strings.TrimSpace(q.Get("error_description"))
			if errDesc != "" {
				return "", strings.TrimSpace(q.Get("state")), fmt.Errorf("oauth error %s: %s", errCode, errDesc)
			}
			return "", strings.TrimSpace(q.Get("state")), fmt.Errorf("oauth error %s", errCode)
		}
		c := strings.TrimSpace(q.Get("code"))
		if c == "" {
			return "", strings.TrimSpace(q.Get("state")), errors.New("missing code parameter")
		}
		return c, strings.TrimSpace(q.Get("state")), nil
	}

	if strings.ContainsAny(s, " \t\r\n") {
		return "", "", errors.New("invalid authorization code: contains whitespace")
	}
	return s, "", nil
}

// CaptureLocalOAuthCallback starts a temporary local HTTP server listening on
// 127.0.0.1:<port>/callback (port 0 chooses an ephemeral port) and returns the
// bound redirectURI immediately before waiting for the browser callback.
// Call closeFn to ensure the listener is stopped if waitFn is not called.
func CaptureLocalOAuthCallback(
	ctx context.Context,
	port int,
	expectedState string,
) (redirectURI string, waitFn func(context.Context) (code string, err error), closeFn func(), err error) {
	listenAddr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return "", nil, nil, fmt.Errorf("listen %s: %w", listenAddr, err)
	}

	const callbackPath = "/callback"
	redirectURI = fmt.Sprintf("http://%s%s", ln.Addr().String(), callbackPath)

	type callbackOutcome struct {
		code string
		err  error
	}
	resultCh := make(chan callbackOutcome, 1)

	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if errCode := q.Get("error"); errCode != "" {
			errDesc := q.Get("error_description")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<html><body><h3>Authorization failed: %s</h3><p>%s</p></body></html>", errCode, errDesc)
			select {
			case resultCh <- callbackOutcome{err: fmt.Errorf("oauth error %s: %s", errCode, errDesc)}:
			default:
			}
			return
		}
		if expectedState != "" && q.Get("state") != expectedState {
			http.Error(w, "invalid state parameter", http.StatusBadRequest)
			return
		}
		code := q.Get("code")
		if code == "" {
			http.Error(w, "missing code parameter", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body><h3>Authorization successful!</h3><p>You may close this tab and return to the terminal.</p></body></html>")
		select {
		case resultCh <- callbackOutcome{code: code}:
		default:
		}
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	closedCh := make(chan struct{})
	var closeOnce sync.Once
	closeFn = func() {
		closeOnce.Do(func() {
			close(closedCh)
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
			_ = ln.Close()
		})
	}

	if ctx != nil && ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				closeFn()
			case <-closedCh:
			}
		}()
	}

	go func() {
		_ = srv.Serve(ln)
	}()

	waitFn = func(waitCtx context.Context) (string, error) {
		defer closeFn()
		if waitCtx == nil {
			waitCtx = context.Background()
		}
		var outerDone <-chan struct{}
		if ctx != nil {
			outerDone = ctx.Done()
		}
		select {
		case outcome := <-resultCh:
			return outcome.code, outcome.err
		case <-waitCtx.Done():
			return "", waitCtx.Err()
		case <-outerDone:
			return "", ctx.Err()
		}
	}

	return redirectURI, waitFn, closeFn, nil
}

func resolveCallbackListener(port int, redirectURI string) (listenAddr, callbackPath, explicitRedirect string, err error) {
	callbackPath = "/callback"
	listenAddr = fmt.Sprintf("127.0.0.1:%d", port)
	redirectURI = strings.TrimSpace(redirectURI)
	if redirectURI == "" {
		return listenAddr, callbackPath, "", nil
	}
	u, err := url.Parse(redirectURI)
	if err != nil {
		return "", "", "", fmt.Errorf("invalid redirect_uri %q: %w", redirectURI, err)
	}
	if u.Path != "" {
		callbackPath = u.Path
	}
	if p := u.Port(); p != "" {
		listenAddr = "127.0.0.1:" + p
	} else if port > 0 {
		listenAddr = fmt.Sprintf("127.0.0.1:%d", port)
	}
	return listenAddr, callbackPath, redirectURI, nil
}

func waitForAuthCallback(ctx context.Context, ln net.Listener, callbackPath, expectedState string) (string, error) {
	type callbackOutcome struct {
		code string
		err  error
	}
	resultCh := make(chan callbackOutcome, 1)

	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if errCode := q.Get("error"); errCode != "" {
			errDesc := q.Get("error_description")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<html><body><h3>Authorization failed: %s</h3><p>%s</p></body></html>", errCode, errDesc)
			select {
			case resultCh <- callbackOutcome{err: fmt.Errorf("oauth error %s: %s", errCode, errDesc)}:
			default:
			}
			return
		}
		if q.Get("state") != expectedState {
			http.Error(w, "invalid state parameter", http.StatusBadRequest)
			return
		}
		code := q.Get("code")
		if code == "" {
			http.Error(w, "missing code parameter", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body><h3>Authorization successful!</h3><p>You may close this tab and return to the terminal.</p></body></html>")
		select {
		case resultCh <- callbackOutcome{code: code}:
		default:
		}
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case outcome := <-resultCh:
		return outcome.code, outcome.err
	}
}

func exchangeAuthorizationCode(ctx context.Context, client *http.Client, tokenURL string, form url.Values, provider string) (*OAuthResult, error) {
	return exchangeAuthorizationCodeWithClock(ctx, client, tokenURL, form, provider, time.Now)
}

func exchangeAuthorizationCodeWithClock(ctx context.Context, client *http.Client, tokenURL string, form url.Values, provider string, nowFn func() time.Time) (*OAuthResult, error) {
	if nowFn == nil {
		nowFn = time.Now
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("%s auth: build token exchange request: %w", provider, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s auth: token exchange: %w", provider, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("%s auth: read token exchange response: %w", provider, readErr)
	}

	var tr odTokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, fmt.Errorf("%s auth: decode token exchange response (HTTP %d): %w", provider, resp.StatusCode, err)
	}
	if tr.Error != "" || resp.StatusCode >= 400 {
		msg := tr.ErrorDescription
		if msg == "" {
			msg = tr.Error
		}
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		return nil, fmt.Errorf("%s auth: token exchange failed (HTTP %d): %s", provider, resp.StatusCode, msg)
	}
	expiresIn := tr.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	return &OAuthResult{
		AccessToken:  tr.AccessToken,
		RefreshToken: tr.RefreshToken,
		TokenType:    tr.TokenType,
		Scope:        tr.Scope,
		ExpiresAt:    nowFn().Add(time.Duration(expiresIn) * time.Second),
	}, nil
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func generatePKCE() (verifier, challenge string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}
