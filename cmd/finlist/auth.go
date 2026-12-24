package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
	"gopkg.in/yaml.v3"

	"github.com/qbisi/finlist/internal/vfs"
)

const (
	defaultAuthServerURL             = "http://127.0.0.1:8096"
	defaultHeadlessGDriveRedirectURI = "http://127.0.0.1:53682/callback"
	defaultLocalCallbackPort         = 53682
)

type finlistMountStatus struct {
	Name         string `json:"Name"`
	MountPath    string `json:"MountPath"`
	Type         string `json:"Type"`
	Authorized   bool   `json:"Authorized"`
	NeedsAuth    bool   `json:"NeedsAuth"`
	ClientID     string `json:"ClientID,omitempty"`
	Region       string `json:"Region,omitempty"`
	IsSharePoint bool   `json:"IsSharePoint,omitempty"`
	CloudType    string `json:"CloudType,omitempty"`
}

type finlistMountsResponse struct {
	Mounts []finlistMountStatus `json:"Mounts"`
}

type finlistMountTokenRequest struct {
	RefreshToken string `json:"RefreshToken,omitempty"`
	AccessToken  string `json:"AccessToken,omitempty"`
	ExpiresAt    string `json:"ExpiresAt,omitempty"`
	Code         string `json:"Code,omitempty"`
	RedirectURI  string `json:"RedirectURI,omitempty"`
	CodeVerifier string `json:"CodeVerifier,omitempty"`
}

type finlistMountTokenResponse struct {
	Mount finlistMountStatus `json:"Mount"`
}

type authConfigHints struct {
	Server struct {
		Listen string `yaml:"listen"`
	} `yaml:"server"`
	Auth struct {
		Username string `yaml:"username"`
	} `yaml:"auth"`
}

// authHooks allows tests to inject mock OAuth endpoints and callback behavior
// without affecting production defaults.
type authHooks struct {
	oneDriveOAuthBaseURL string
	oneDriveHTTPClient   *http.Client
	cloud189AuthBaseURL  string
	cloud189APIBaseURL   string
	cloud189WebBaseURL   string
	cloud189HTTPClient   *http.Client
	cloud189PollInterval time.Duration
	callbackPort         int // 0 = default (53682 with ephemeral fallback), <0 = ephemeral port 0
	disableBrowserOpen   bool
	onGDriveAuthURL      func(authURL string)
}

func runAuth(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return runAuthWithHooks(args, stdin, stdout, stderr, authHooks{})
}

func runAuthWithHooks(args []string, stdin io.Reader, stdout, stderr io.Writer, hooks authHooks) error {
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}

	fs := flag.NewFlagSet("auth", flag.ContinueOnError)
	fs.SetOutput(stderr)

	serverFlag := fs.String("server", defaultAuthServerURL, "finlist server URL or Unix socket (http://..., https://..., unix:///run/finlist/finlist.sock, or /path/to.sock)")
	configFlag := fs.String("config", "", "optional config.yaml path to read default server.listen and auth.username")
	mountFlag := fs.String("mount", "", "optional mount name to authorize directly (skip interactive menu)")
	userFlag := fs.String("user", "", "admin username (prompted when --token is omitted)")
	tokenFlag := fs.String("token", "", "existing Jellyfin admin access token (skips username/password login)")
	headlessFlag := fs.Bool("headless", false, "headless mode for Google Drive (prints URL and prompts to paste redirected callback URL)")

	fs.Usage = func() {
		fmt.Fprintf(stderr, `Usage: finlist auth [flags]

Interactively authorize OneDrive, Google Drive, or Tianyi Cloud Drive (189pc)
mounts on a running finlist server (rclone config style). Tokens are pushed
directly to the running service, persisted in SQLite by finlist.service, and
activated immediately without restart.

Examples:
  # Local Mac / desktop authorizing a remote NixOS server over HTTPS:
  finlist auth --server https://finlist.yourdomain.com

  # Directly on a NixOS VPS via Unix domain socket:
  finlist auth --server unix:///run/finlist/finlist.sock --headless

  # Auto-read server address and username from config.yaml:
  finlist auth -config /etc/finlist/config.yaml

Flags:
`)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments %v: finlist auth is now an interactive wizard (run 'finlist auth --help')", fs.Args())
	}

	explicitFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicitFlags[f.Name] = true
	})

	serverAddr := strings.TrimSpace(*serverFlag)
	username := strings.TrimSpace(*userFlag)
	accessToken := strings.TrimSpace(*tokenFlag)
	targetMount := strings.TrimSpace(*mountFlag)
	headless := *headlessFlag

	if cfgPath := strings.TrimSpace(*configFlag); cfgPath != "" {
		hints, err := loadAuthConfigHints(cfgPath)
		if err != nil {
			return err
		}
		if !explicitFlags["server"] && strings.TrimSpace(hints.Server.Listen) != "" {
			serverAddr = strings.TrimSpace(hints.Server.Listen)
		}
		if !explicitFlags["user"] && strings.TrimSpace(hints.Auth.Username) != "" {
			username = strings.TrimSpace(hints.Auth.Username)
		}
	}

	apiClient, err := newFinlistAPIClient(serverAddr)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if stdin == nil {
		stdin = os.Stdin
	}
	reader := bufio.NewReader(stdin)

	fmt.Fprintf(stdout, "Connecting to finlist server at %s\n", apiClient.displayAddr)

	// Authenticate as admin if no existing token was supplied.
	loggedInByWizard := false
	if accessToken != "" {
		apiClient.token = accessToken
	} else {
		if username == "" {
			fmt.Fprint(stdout, "Admin username [admin]: ")
			line, err := readTrimmedLine(reader)
			if err != nil {
				return fmt.Errorf("read username: %w", err)
			}
			if line == "" {
				username = "admin"
			} else {
				username = line
			}
		}

		fmt.Fprintf(stdout, "Password for %s: ", username)
		password, err := readPasswordPrompt(stdin, reader, stdout)
		if err != nil {
			return fmt.Errorf("read password: %w", err)
		}

		tok, err := apiClient.authenticate(ctx, username, password)
		if err != nil {
			return err
		}
		apiClient.token = tok
		loggedInByWizard = true
	}

	if loggedInByWizard {
		defer func() {
			logoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = apiClient.logout(logoutCtx)
		}()
	}

	mounts, err := apiClient.listMounts(ctx)
	if err != nil {
		return err
	}

	oauthMounts := make([]finlistMountStatus, 0, len(mounts))
	for _, m := range mounts {
		t := strings.ToLower(strings.TrimSpace(m.Type))
		if t == "onedrive" || t == "gdrive" || t == "189pc" {
			oauthMounts = append(oauthMounts, m)
		}
	}
	if len(oauthMounts) == 0 {
		return errors.New("no OAuth mounts (onedrive, gdrive, or 189pc) are configured on this server")
	}

	selected, cancelled, err := selectOAuthMount(oauthMounts, targetMount, reader, stdout)
	if err != nil {
		return err
	}
	if cancelled {
		fmt.Fprintln(stdout, "Cancelled.")
		return nil
	}

	selectedType := strings.ToLower(strings.TrimSpace(selected.Type))
	if (selectedType == "onedrive" || selectedType == "gdrive") && strings.TrimSpace(selected.ClientID) == "" {
		return fmt.Errorf("mount %q (%s) has no client_id configured (service-account mounts do not require interactive auth)", selected.Name, selected.Type)
	}

	var updated finlistMountStatus
	var authCancelled bool
	switch selectedType {
	case "onedrive":
		updated, err = authorizeOneDriveMount(ctx, apiClient, selected, stdout, hooks)
	case "gdrive":
		updated, err = authorizeGDriveMount(ctx, apiClient, selected, headless, reader, stdout, hooks)
	case "189pc":
		updated, authCancelled, err = authorize189PCMount(ctx, apiClient, selected, stdin, reader, stdout, stderr, hooks)
	default:
		return fmt.Errorf("mount %q has unsupported OAuth type %q", selected.Name, selected.Type)
	}
	if err != nil {
		return err
	}
	if authCancelled {
		fmt.Fprintln(stdout, "Cancelled.")
		return nil
	}

	mountPath := updated.MountPath
	if mountPath == "" {
		mountPath = selected.MountPath
	}
	fmt.Fprintf(stdout, "\nSuccess: mount %q (%s) is now authorized!\n", selected.Name, mountPath)
	fmt.Fprintln(stdout, "Token persisted by finlist in SQLite and activated immediately (no restart required).")
	return nil
}

func loadAuthConfigHints(path string) (*authConfigHints, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	expanded := os.Expand(string(raw), func(key string) string {
		if val, ok := os.LookupEnv(key); ok {
			return val
		}
		return ""
	})
	var hints authConfigHints
	if err := yaml.Unmarshal([]byte(expanded), &hints); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return &hints, nil
}

func selectOAuthMount(oauthMounts []finlistMountStatus, targetMount string, reader *bufio.Reader, out io.Writer) (finlistMountStatus, bool, error) {
	if targetMount != "" {
		for _, m := range oauthMounts {
			if m.Name == targetMount {
				return m, false, nil
			}
		}
		for _, m := range oauthMounts {
			if strings.EqualFold(m.Name, targetMount) {
				return m, false, nil
			}
		}
		names := make([]string, 0, len(oauthMounts))
		for _, m := range oauthMounts {
			names = append(names, m.Name)
		}
		return finlistMountStatus{}, false, fmt.Errorf("oauth mount %q not found (available: %s)", targetMount, strings.Join(names, ", "))
	}

	fmt.Fprintln(out, "\nAvailable OAuth mounts:")
	for i, m := range oauthMounts {
		status := "[needs auth]"
		if m.Authorized && !m.NeedsAuth {
			status = "[authorized]"
		}
		kind := m.Type
		if m.IsSharePoint {
			kind = "onedrive/sharepoint"
		} else if strings.EqualFold(m.Type, "189pc") && strings.TrimSpace(m.CloudType) != "" {
			kind = "189pc/" + strings.TrimSpace(m.CloudType)
		}
		fmt.Fprintf(out, "  %d) %-20s %-22s %-12s %s\n", i+1, m.Name, "("+kind+")", m.MountPath, status)
	}
	fmt.Fprintln(out)

	for {
		fmt.Fprintf(out, "Select mount to authorize [1-%d] (or q to quit): ", len(oauthMounts))
		choice, err := readTrimmedLine(reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return finlistMountStatus{}, true, nil
			}
			return finlistMountStatus{}, false, fmt.Errorf("read mount selection: %w", err)
		}
		if strings.EqualFold(choice, "q") || strings.EqualFold(choice, "quit") {
			return finlistMountStatus{}, true, nil
		}
		if idx, convErr := strconv.Atoi(choice); convErr == nil {
			if idx >= 1 && idx <= len(oauthMounts) {
				return oauthMounts[idx-1], false, nil
			}
		} else {
			for _, m := range oauthMounts {
				if strings.EqualFold(m.Name, choice) {
					return m, false, nil
				}
			}
		}
		fmt.Fprintf(out, "Invalid selection %q. Enter a number from 1 to %d, a mount name, or 'q' to quit.\n", choice, len(oauthMounts))
	}
}

func authorizeOneDriveMount(ctx context.Context, client *finlistAPIClient, mount finlistMountStatus, out io.Writer, hooks authHooks) (finlistMountStatus, error) {
	region := strings.TrimSpace(mount.Region)
	if region == "" {
		region = "global"
	}
	fmt.Fprintf(out, "\nAuthorizing OneDrive mount %q (region=%s) via Microsoft Device Code Flow...\n\n", mount.Name, region)

	res, err := vfs.AuthOneDrive(ctx, vfs.OneDriveAuthOptions{
		Region:       region,
		ClientID:     mount.ClientID,
		OAuthBaseURL: hooks.oneDriveOAuthBaseURL,
		HTTPClient:   hooks.oneDriveHTTPClient,
		Out:          out,
	})
	if err != nil {
		return finlistMountStatus{}, fmt.Errorf("onedrive device code auth: %w", err)
	}
	if strings.TrimSpace(res.RefreshToken) == "" {
		return finlistMountStatus{}, errors.New("onedrive auth succeeded without a refresh_token (verify offline_access scope)")
	}

	req := finlistMountTokenRequest{
		RefreshToken: res.RefreshToken,
		AccessToken:  res.AccessToken,
	}
	if !res.ExpiresAt.IsZero() {
		req.ExpiresAt = res.ExpiresAt.UTC().Format(time.RFC3339)
	}

	fmt.Fprintf(out, "\nPushing token to finlist server for mount %q...\n", mount.Name)
	return client.pushMountToken(ctx, mount.Name, req)
}

func authorizeGDriveMount(ctx context.Context, client *finlistAPIClient, mount finlistMountStatus, headless bool, reader *bufio.Reader, out io.Writer, hooks authHooks) (finlistMountStatus, error) {
	if !headless {
		fmt.Fprint(out, "\nUse auto config (open browser on this machine)? [Y/n]: ")
		ans, err := readTrimmedLine(reader)
		if err != nil && !errors.Is(err, io.EOF) {
			return finlistMountStatus{}, fmt.Errorf("read gdrive mode choice: %w", err)
		}
		ans = strings.ToLower(strings.TrimSpace(ans))
		if ans == "n" || ans == "no" {
			headless = true
		}
	}

	state, err := randomAuthHex(16)
	if err != nil {
		return finlistMountStatus{}, fmt.Errorf("generate oauth state: %w", err)
	}

	if headless {
		redirectURI := defaultHeadlessGDriveRedirectURI
		authURL := vfs.BuildGDriveAuthURL(mount.ClientID, redirectURI, state, "")

		fmt.Fprintf(out, "\nAuthorizing Google Drive mount %q (headless mode)...\n\n", mount.Name)
		fmt.Fprintf(out, "1. Open this URL in a browser on any machine:\n\n  %s\n\n", authURL)
		fmt.Fprintf(out, "2. After approving access, your browser will redirect to %s?code=...\n", redirectURI)
		fmt.Fprintln(out, "   (It is normal for that page to show a connection error on a headless server.)")
		fmt.Fprint(out, "3. Copy the full redirected URL from your browser address bar and paste it here:\n> ")

		if hooks.onGDriveAuthURL != nil {
			hooks.onGDriveAuthURL(authURL)
		}

		pasted, err := readTrimmedLine(reader)
		if err != nil {
			return finlistMountStatus{}, fmt.Errorf("read redirected callback URL: %w", err)
		}
		code, gotState, err := vfs.ExtractAuthCode(pasted)
		if err != nil {
			return finlistMountStatus{}, fmt.Errorf("extract authorization code: %w", err)
		}
		if gotState != "" && gotState != state {
			return finlistMountStatus{}, errors.New("oauth state mismatch: please restart 'finlist auth' and paste the fresh redirect URL")
		}

		fmt.Fprintf(out, "\nSending authorization code to finlist server for mount %q...\n", mount.Name)
		return client.pushMountToken(ctx, mount.Name, finlistMountTokenRequest{
			Code:        code,
			RedirectURI: redirectURI,
		})
	}

	port := defaultLocalCallbackPort
	if hooks.callbackPort < 0 {
		port = 0
	} else if hooks.callbackPort > 0 {
		port = hooks.callbackPort
	}

	redirectURI, waitFn, closeFn, err := vfs.CaptureLocalOAuthCallback(ctx, port, state)
	if err != nil && port != 0 {
		redirectURI, waitFn, closeFn, err = vfs.CaptureLocalOAuthCallback(ctx, 0, state)
	}
	if err != nil {
		return finlistMountStatus{}, fmt.Errorf("start local oauth callback server: %w", err)
	}
	defer closeFn()

	authURL := vfs.BuildGDriveAuthURL(mount.ClientID, redirectURI, state, "")
	fmt.Fprintf(out, "\nAuthorizing Google Drive mount %q via local callback (%s)...\n\n", mount.Name, redirectURI)
	fmt.Fprintf(out, "If your browser does not open automatically, open this URL:\n\n  %s\n\n", authURL)
	fmt.Fprintln(out, "Waiting for authorization callback...")

	if hooks.onGDriveAuthURL != nil {
		hooks.onGDriveAuthURL(authURL)
	}
	if !hooks.disableBrowserOpen {
		tryOpenBrowser(authURL)
	}

	code, err := waitFn(ctx)
	if err != nil {
		return finlistMountStatus{}, fmt.Errorf("wait for oauth callback: %w", err)
	}

	fmt.Fprintf(out, "\nSending authorization code to finlist server for mount %q...\n", mount.Name)
	return client.pushMountToken(ctx, mount.Name, finlistMountTokenRequest{
		Code:        code,
		RedirectURI: redirectURI,
	})
}

func authorize189PCMount(
	ctx context.Context,
	client *finlistAPIClient,
	mount finlistMountStatus,
	stdin io.Reader,
	reader *bufio.Reader,
	out io.Writer,
	errOut io.Writer,
	hooks authHooks,
) (finlistMountStatus, bool, error) {
	cloudType := strings.TrimSpace(mount.CloudType)
	if cloudType == "" {
		cloudType = "personal"
	}

	fmt.Fprintf(out, "\nAuthorizing Tianyi Cloud Drive (189pc) mount %q (cloud_type=%s)...\n\n", mount.Name, cloudType)
	fmt.Fprintln(out, "Choose login method:")
	fmt.Fprintln(out, "  [1] QR Code login (scan with Tianyi Cloud mobile app — works on both Mac and headless VPS)")
	fmt.Fprintln(out, "  [2] Paste existing refresh_token / access_token")
	fmt.Fprintln(out)

	var method string
	for {
		fmt.Fprint(out, "Select login method [1-2] (default 1, or q to quit): ")
		choice, err := readTrimmedLine(reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return finlistMountStatus{}, true, nil
			}
			return finlistMountStatus{}, false, fmt.Errorf("read 189pc login method: %w", err)
		}
		switch strings.ToLower(choice) {
		case "", "1", "qr":
			method = "qr"
		case "2", "paste", "token":
			method = "paste"
		case "q", "quit":
			return finlistMountStatus{}, true, nil
		default:
			fmt.Fprintf(out, "Invalid selection %q. Enter 1, 2, or 'q' to quit.\n", choice)
			continue
		}
		break
	}

	var req finlistMountTokenRequest
	switch method {
	case "qr":
		fmt.Fprintln(out)
		res, err := vfs.Auth189QRCode(ctx, vfs.Cloud189AuthOptions{
			AuthBaseURL:  hooks.cloud189AuthBaseURL,
			APIBaseURL:   hooks.cloud189APIBaseURL,
			WebBaseURL:   hooks.cloud189WebBaseURL,
			HTTPClient:   hooks.cloud189HTTPClient,
			PollInterval: hooks.cloud189PollInterval,
			Out:          errOut,
		})
		if err != nil {
			return finlistMountStatus{}, false, fmt.Errorf("189pc qr code auth: %w", err)
		}
		if strings.TrimSpace(res.RefreshToken) == "" && strings.TrimSpace(res.AccessToken) == "" {
			return finlistMountStatus{}, false, errors.New("189pc qr code auth succeeded without refresh_token or access_token")
		}
		req.RefreshToken = strings.TrimSpace(res.RefreshToken)
		req.AccessToken = strings.TrimSpace(res.AccessToken)
		if !res.ExpiresAt.IsZero() {
			req.ExpiresAt = res.ExpiresAt.UTC().Format(time.RFC3339)
		}

	case "paste":
		fmt.Fprintln(out)
		fmt.Fprint(out, "Enter 189pc refresh_token (press Enter to skip if providing access_token): ")
		rt, err := readPasswordPrompt(stdin, reader, out)
		if err != nil && !errors.Is(err, io.EOF) {
			return finlistMountStatus{}, false, fmt.Errorf("read 189pc refresh_token: %w", err)
		}
		rt = strings.TrimSpace(rt)

		fmt.Fprint(out, "Enter 189pc access_token (optional if refresh_token was provided): ")
		at, err := readPasswordPrompt(stdin, reader, out)
		if err != nil && !errors.Is(err, io.EOF) {
			return finlistMountStatus{}, false, fmt.Errorf("read 189pc access_token: %w", err)
		}
		at = strings.TrimSpace(at)

		if rt == "" && at == "" {
			return finlistMountStatus{}, false, errors.New("at least one of refresh_token or access_token is required")
		}
		req.RefreshToken = rt
		req.AccessToken = at
	}

	fmt.Fprintf(out, "\nPushing token to finlist server for mount %q...\n", mount.Name)
	updated, err := client.pushMountToken(ctx, mount.Name, req)
	if err != nil {
		return finlistMountStatus{}, false, err
	}
	return updated, false, nil
}

type finlistAPIClient struct {
	httpClient  *http.Client
	baseURL     string
	displayAddr string
	token       string
	deviceID    string
}

func newFinlistAPIClient(serverAddr string) (*finlistAPIClient, error) {
	addr := strings.TrimSpace(serverAddr)
	if addr == "" {
		addr = defaultAuthServerURL
	}

	deviceID, err := randomAuthHex(8)
	if err != nil {
		deviceID = "finlist-cli"
	}

	if sockPath, isUnix := parseUnixSocketPath(addr); isUnix {
		if sockPath == "" {
			return nil, fmt.Errorf("invalid unix socket address %q", serverAddr)
		}
		transport := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "unix", sockPath)
			},
		}
		return &finlistAPIClient{
			httpClient: &http.Client{
				Transport: transport,
				Timeout:   60 * time.Second,
			},
			baseURL:     "http://finlist.local",
			displayAddr: "unix://" + sockPath,
			deviceID:    "finlist-auth-" + deviceID,
		}, nil
	}

	normalized := normalizeHTTPServerURL(addr)
	u, err := url.Parse(normalized)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid --server address %q (expected http://..., https://..., unix:///path/to.sock, or /path/to.sock)", serverAddr)
	}
	baseURL := strings.TrimRight(u.String(), "/")
	return &finlistAPIClient{
		httpClient: &http.Client{
			Timeout: 60 * time.Second,
		},
		baseURL:     baseURL,
		displayAddr: baseURL,
		deviceID:    "finlist-auth-" + deviceID,
	}, nil
}

func normalizeHTTPServerURL(addr string) string {
	lower := strings.ToLower(addr)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return addr
	}
	switch {
	case strings.HasPrefix(addr, ":"):
		addr = "127.0.0.1" + addr
	case strings.HasPrefix(addr, "0.0.0.0:"):
		addr = "127.0.0.1:" + strings.TrimPrefix(addr, "0.0.0.0:")
	case strings.HasPrefix(addr, "[::]:"):
		addr = "127.0.0.1:" + strings.TrimPrefix(addr, "[::]:")
	}
	return "http://" + addr
}

func (c *finlistAPIClient) authHeader() string {
	ver := version
	if ver == "" {
		ver = "dev"
	}
	hdr := fmt.Sprintf(`MediaBrowser Client="finlist-cli", Device="CLI", DeviceId="%s", Version="%s"`, c.deviceID, ver)
	if c.token != "" {
		hdr += fmt.Sprintf(`, Token="%s"`, c.token)
	}
	return hdr
}

func (c *finlistAPIClient) doJSON(ctx context.Context, method, endpoint string, reqBody any, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("build request %s %s: %w", method, endpoint, err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", c.authHeader())
	if c.token != "" {
		req.Header.Set("X-Emby-Token", c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request %s %s (%s): %w", method, endpoint, c.displayAddr, err)
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return fmt.Errorf("read response %s %s: %w", method, endpoint, err)
	}

	if resp.StatusCode >= 400 {
		msg := extractAPIErrorMessage(rawResp)
		return fmt.Errorf("%s %s failed (HTTP %d): %s", method, endpoint, resp.StatusCode, msg)
	}

	if respOut != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, respOut); err != nil {
			return fmt.Errorf("decode response %s %s: %w", method, endpoint, err)
		}
	}
	return nil
}

func (c *finlistAPIClient) authenticate(ctx context.Context, username, password string) (string, error) {
	var res struct {
		AccessToken string `json:"AccessToken"`
	}
	err := c.doJSON(ctx, http.MethodPost, "/Users/AuthenticateByName", map[string]string{
		"Username": username,
		"Pw":       password,
	}, &res)
	if err != nil {
		return "", fmt.Errorf("admin login failed: %w", err)
	}
	if strings.TrimSpace(res.AccessToken) == "" {
		return "", errors.New("admin login returned empty AccessToken")
	}
	return res.AccessToken, nil
}

func (c *finlistAPIClient) logout(ctx context.Context) error {
	if c.token == "" {
		return nil
	}
	return c.doJSON(ctx, http.MethodPost, "/Sessions/Logout", nil, nil)
}

func (c *finlistAPIClient) listMounts(ctx context.Context) ([]finlistMountStatus, error) {
	var res finlistMountsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/api/finlist/mounts", nil, &res); err != nil {
		return nil, fmt.Errorf("fetch mounts: %w", err)
	}
	return res.Mounts, nil
}

func (c *finlistAPIClient) pushMountToken(ctx context.Context, mountName string, payload finlistMountTokenRequest) (finlistMountStatus, error) {
	var res finlistMountTokenResponse
	endpoint := "/api/finlist/mounts/" + url.PathEscape(mountName) + "/token"
	if err := c.doJSON(ctx, http.MethodPost, endpoint, payload, &res); err != nil {
		return finlistMountStatus{}, fmt.Errorf("push token for mount %q: %w", mountName, err)
	}
	return res.Mount, nil
}

func extractAPIErrorMessage(raw []byte) string {
	var parsed struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Title   string `json:"title"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil {
		if parsed.Error != "" {
			return parsed.Error
		}
		if parsed.Message != "" {
			return parsed.Message
		}
		if parsed.Title != "" {
			return parsed.Title
		}
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "empty error response"
	}
	return text
}

func readTrimmedLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && line != "" {
			return strings.TrimSpace(line), nil
		}
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func readPasswordPrompt(stdin io.Reader, br *bufio.Reader, out io.Writer) (string, error) {
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		raw, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(out)
		if err != nil {
			return "", err
		}
		return string(raw), nil
	}
	line, err := br.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && line != "" {
			return strings.TrimRight(line, "\r\n"), nil
		}
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func randomAuthHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func tryOpenBrowser(rawURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return
		}
		cmd = exec.Command("xdg-open", rawURL)
	}
	_ = cmd.Start()
}
