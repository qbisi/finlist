package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/qbisi/finlist/internal/config"
	"github.com/qbisi/finlist/internal/db"
	"github.com/qbisi/finlist/internal/jellyfin"
	"github.com/qbisi/finlist/internal/metadata"
	"github.com/qbisi/finlist/internal/scanner"
	"github.com/qbisi/finlist/internal/vfs"
)

// Build metadata injected via -ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

type finlistApp struct {
	cfg     *config.Config
	logger  *slog.Logger
	store   *db.Store
	vfs     *vfs.VFS
	tmdb    *metadata.TMDBClient
	images  *metadata.ImageCache
	scanner *scanner.Scanner
	server  *jellyfin.Server
}

func (a *finlistApp) Close() error {
	if a == nil {
		return nil
	}
	if a.server != nil {
		a.server.Close()
	}
	if a.store != nil {
		return a.store.Close()
	}
	return nil
}

// dbTokenStore adapts *db.Store to vfs.TokenStore for atomic OAuth refresh token rotation.
type dbTokenStore struct {
	store *db.Store
}

func (d *dbTokenStore) LoadOAuthToken(ctx context.Context, mountName, seedHash string) (string, string, time.Time, bool, error) {
	tok, err := d.store.LoadOAuthToken(ctx, mountName, seedHash)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return "", "", time.Time{}, false, nil
		}
		return "", "", time.Time{}, false, err
	}
	return tok.RefreshToken, tok.AccessToken, tok.ExpiresAt, true, nil
}

func (d *dbTokenStore) SaveOAuthToken(ctx context.Context, mountName, seedHash, refreshToken, accessToken string, expiresAt time.Time) error {
	return d.store.SaveOAuthToken(ctx, db.OAuthToken{
		MountName:    mountName,
		SeedHash:     seedHash,
		RefreshToken: refreshToken,
		AccessToken:  accessToken,
		ExpiresAt:    expiresAt,
		UpdatedAt:    time.Now().UTC(),
	})
}

// scanControllerAdapter adapts *scanner.Scanner to jellyfin.ScanController and
// translates scanner.ErrScanInProgress into jellyfin.ErrScanAlreadyRunning.
type scanControllerAdapter struct {
	sc *scanner.Scanner
}

func (a *scanControllerAdapter) ScanAll(ctx context.Context) error {
	if err := a.sc.ScanAll(ctx); err != nil {
		if errors.Is(err, scanner.ErrScanInProgress) {
			return jellyfin.ErrScanAlreadyRunning
		}
		return err
	}
	return nil
}

func (a *scanControllerAdapter) ScanLibrary(ctx context.Context, libraryID string) error {
	if err := a.sc.ScanLibrary(ctx, libraryID); err != nil {
		if errors.Is(err, scanner.ErrScanInProgress) {
			return jellyfin.ErrScanAlreadyRunning
		}
		return err
	}
	return nil
}

func (a *scanControllerAdapter) Status() any {
	return a.sc.Status()
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return errors.New("missing subcommand")
	}

	switch args[0] {
	case "serve":
		return runServe(args[1:], stdout, stderr)
	case "scan":
		return runScan(args[1:], stdout, stderr)
	case "auth":
		return runAuth(args[1:], stdout, stderr)
	case "version", "-v", "--version":
		return runVersion(stdout)
	case "help", "-h", "--help":
		printUsage(stdout)
		return nil
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `finlist — personal cloud-drive media server (Jellyfin 10.11 compatible)

Usage:
  finlist <command> [flags]

Commands:
  serve     Start the HTTP/WebSocket media server (strictly manual scanning)
  scan      Run a one-shot manual incremental library scan
  auth      Obtain OAuth refresh tokens for cloud mounts (onedrive | gdrive)
  version   Print build version information
`)
}

func runVersion(w io.Writer) error {
	_, err := fmt.Fprintf(w, "finlist version=%s commit=%s date=%s\n", version, commit, date)
	return err
}

func newLogger(levelStr string, out io.Writer) *slog.Logger {
	var level slog.Level
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level}))
}

func buildApp(ctx context.Context, cfg *config.Config, logger *slog.Logger) (*finlistApp, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}
	if logger == nil {
		logger = newLogger(cfg.Server.LogLevel, os.Stderr)
	}

	store, err := db.Open(cfg.DBPath())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// Ensure resources are closed on initialization failure.
	cleanup := func() {
		_ = store.Close()
	}

	if err := ensureAdminUser(ctx, store, cfg.Auth); err != nil {
		cleanup()
		return nil, err
	}

	if err := syncConfiguredLibraries(ctx, store, cfg.Libraries); err != nil {
		cleanup()
		return nil, err
	}

	tokenStore := &dbTokenStore{store: store}
	vfsMgr, err := vfs.New(cfg.Mounts, tokenStore)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("initialize vfs: %w", err)
	}

	tmdbClient := metadata.NewTMDBClient(cfg.TMDB, nil)
	imgCache, err := metadata.NewImageCache(cfg.Server.CacheDir, cfg.TMDB.ImageBaseURL, nil)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("initialize image cache: %w", err)
	}

	// Strictly manual scanning: scanner starts zero background timers.
	sc := scanner.New(cfg, store, vfsMgr, tmdbClient, imgCache, logger)

	srv, err := jellyfin.NewServer(cfg, store, vfsMgr, imgCache, &scanControllerAdapter{sc: sc}, logger)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("initialize jellyfin server: %w", err)
	}

	sc.SetOnLibraryChanged(func(changedIDs []string) {
		srv.NotifyLibraryChanged(nil, changedIDs, nil)
	})

	return &finlistApp{
		cfg:     cfg,
		logger:  logger,
		store:   store,
		vfs:     vfsMgr,
		tmdb:    tmdbClient,
		images:  imgCache,
		scanner: sc,
		server:  srv,
	}, nil
}

func ensureAdminUser(ctx context.Context, store *db.Store, authCfg config.AuthConfig) error {
	username := strings.TrimSpace(authCfg.Username)
	if username == "" {
		username = "admin"
	}

	passwordHash := authCfg.Password
	if passwordHash != "" {
		// Preserve existing bcrypt hash if the configured password already matches.
		existing, err := store.GetUserByName(ctx, username)
		if err == nil && existing != nil && strings.HasPrefix(existing.PasswordHash, "$2") && jellyfin.VerifyPassword(existing.PasswordHash, authCfg.Password) {
			passwordHash = existing.PasswordHash
		} else if !strings.HasPrefix(passwordHash, "$2") {
			hashed, err := jellyfin.HashPassword(passwordHash)
			if err != nil {
				return fmt.Errorf("hash admin password: %w", err)
			}
			passwordHash = hashed
		}
	}

	if _, err := store.EnsureUser(ctx, username, passwordHash, true); err != nil {
		return fmt.Errorf("ensure admin user %q: %w", username, err)
	}
	return nil
}

func syncConfiguredLibraries(ctx context.Context, store *db.Store, libs []config.LibraryConfig) error {
	if len(libs) == 0 {
		return nil
	}
	dbLibs := make([]db.Library, 0, len(libs))
	for _, lc := range libs {
		dbLibs = append(dbLibs, db.Library{
			Name:           lc.Name,
			CollectionType: lc.Type,
			VFSPaths:       lc.Paths,
		})
	}
	if _, err := store.SyncLibraries(ctx, dbLibs); err != nil {
		return fmt.Errorf("sync libraries: %w", err)
	}
	return nil
}

func runServe(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	configPath := fs.String("config", "config.yaml", "path to finlist YAML configuration file")
	logHTTPCompat := fs.Bool("log-http-compat", false, "log 4xx/5xx/unmatched requests with redacted credentials for Findroid diagnostics")
	webDir := fs.String("web-dir", "", "override static web frontend directory")
	listenAddr := fs.String("listen", "", "override listen address (TCP host:port or unix:///path/to/finlist.sock)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	// Apply explicit CLI flag overrides.
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "log-http-compat":
			cfg.Server.LogHTTPCompat = *logHTTPCompat
		case "web-dir":
			cfg.Server.WebDir = *webDir
		case "listen":
			cfg.Server.Listen = *listenAddr
		}
	})

	logger := newLogger(cfg.Server.LogLevel, stderr)

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return serveWithContext(sigCtx, cfg, logger)
}

func serveWithContext(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	app, err := buildApp(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := app.Close(); closeErr != nil {
			logger.Warn("close app resources", "error", closeErr)
		}
	}()

	ln, sockPath, err := listenAddress(cfg.Server.Listen)
	if err != nil {
		return err
	}
	if sockPath != "" {
		defer func() {
			if rmErr := os.Remove(sockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				logger.Warn("remove unix socket", "path", sockPath, "error", rmErr)
			}
		}()
	}

	httpServer := &http.Server{
		Handler:           app.server,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout is intentionally 0 so long Direct Play streams are not cut off.
	}

	logger.Info("finlist server listening",
		"listen", cfg.Server.Listen,
		"addr", ln.Addr().String(),
		"server_id", app.server.ServerID(),
		"web_dir", cfg.Server.WebDir,
		"log_http_compat", cfg.Server.LogHTTPCompat,
	)

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case serveErr := <-errCh:
		return serveErr
	case <-ctx.Done():
		logger.Info("shutting down finlist server")
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutCtx); err != nil {
			return fmt.Errorf("shutdown http server: %w", err)
		}
		return <-errCh
	}
}

// listenAddress opens either a TCP or Unix domain socket listener.
// Unix sockets are recognized by "unix://...", "unix:...", or a filesystem path starting with "/", "./", or "../".
// Stale socket files are removed before binding and permissions are set to 0660.
func listenAddress(addr string) (net.Listener, string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = "127.0.0.1:8096"
	}

	sockPath, isUnix := parseUnixSocketPath(addr)
	if !isUnix {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, "", fmt.Errorf("listen tcp %s: %w", addr, err)
		}
		return ln, "", nil
	}

	if sockPath == "" {
		return nil, "", fmt.Errorf("invalid unix socket address %q", addr)
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		return nil, "", fmt.Errorf("create socket directory for %s: %w", sockPath, err)
	}
	if fi, err := os.Lstat(sockPath); err == nil {
		if fi.IsDir() {
			return nil, "", fmt.Errorf("unix socket path %s is a directory", sockPath)
		}
		if err := os.Remove(sockPath); err != nil {
			return nil, "", fmt.Errorf("remove stale unix socket %s: %w", sockPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, "", fmt.Errorf("stat unix socket %s: %w", sockPath, err)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, "", fmt.Errorf("listen unix %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o660); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, "", fmt.Errorf("chmod unix socket %s: %w", sockPath, err)
	}
	return ln, sockPath, nil
}

func parseUnixSocketPath(addr string) (string, bool) {
	switch {
	case strings.HasPrefix(addr, "unix://"):
		return strings.TrimPrefix(addr, "unix://"), true
	case strings.HasPrefix(addr, "unix:"):
		return strings.TrimPrefix(addr, "unix:"), true
	case strings.HasPrefix(addr, "/"), strings.HasPrefix(addr, "./"), strings.HasPrefix(addr, "../"):
		return addr, true
	default:
		return "", false
	}
}

func runScan(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	fs.SetOutput(stderr)

	configPath := fs.String("config", "config.yaml", "path to finlist YAML configuration file")
	libraryTarget := fs.String("library", "", "optional library name or ID to scan (default: scan all libraries)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	logger := newLogger(cfg.Server.LogLevel, stderr)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	app, err := buildApp(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer func() { _ = app.Close() }()

	var scanErr error
	target := strings.TrimSpace(*libraryTarget)
	if target == "" {
		scanErr = app.scanner.ScanAll(ctx)
	} else {
		libID, err := resolveLibraryTarget(ctx, app.store, target)
		if err != nil {
			return err
		}
		scanErr = app.scanner.ScanLibrary(ctx, libID)
	}

	st := app.scanner.Status()
	printScanSummary(stdout, st)
	return scanErr
}

func resolveLibraryTarget(ctx context.Context, store *db.Store, target string) (string, error) {
	libs, err := store.ListLibraries(ctx)
	if err != nil {
		return "", fmt.Errorf("list libraries: %w", err)
	}
	normTarget := db.NormalizeID(target)
	for _, lib := range libs {
		if strings.EqualFold(lib.Name, target) || lib.ID == normTarget {
			return lib.ID, nil
		}
	}
	names := make([]string, 0, len(libs))
	for _, lib := range libs {
		names = append(names, fmt.Sprintf("%s (%s)", lib.Name, lib.ID))
	}
	return "", fmt.Errorf("library %q not found (available: %s)", target, strings.Join(names, ", "))
}

func printScanSummary(w io.Writer, st scanner.ScanStatus) {
	fmt.Fprintf(w, "Scan Summary:\n")
	fmt.Fprintf(w, "  ScannedFiles: %d\n", st.ScannedFiles)
	fmt.Fprintf(w, "  Added:        %d\n", st.Added)
	fmt.Fprintf(w, "  Updated:      %d\n", st.Updated)
	fmt.Fprintf(w, "  Skipped:      %d\n", st.Skipped)
	fmt.Fprintf(w, "  Deleted:      %d\n", st.Deleted)
	fmt.Fprintf(w, "  Errors:       %d\n", len(st.Errors))
	for _, e := range st.Errors {
		fmt.Fprintf(w, "    - %s\n", e)
	}
}

func runAuth(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintf(stderr, "Usage: finlist auth <onedrive|gdrive> [flags]\n")
		return errors.New("missing auth provider (expected onedrive or gdrive)")
	}

	switch strings.ToLower(args[0]) {
	case "onedrive":
		return runAuthOneDrive(args[1:], stdout, stderr)
	case "gdrive":
		return runAuthGDrive(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "Usage: finlist auth <onedrive|gdrive> [flags]\n")
		return fmt.Errorf("unsupported auth provider %q (expected onedrive or gdrive)", args[0])
	}
}

func runAuthOneDrive(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("auth onedrive", flag.ContinueOnError)
	fs.SetOutput(stderr)

	clientID := fs.String("client-id", "", "Microsoft Entra / Azure AD application client ID (required)")
	clientSecret := fs.String("client-secret", "", "optional client secret (omit for public client / Device Code Flow)")
	region := fs.String("region", "global", "OneDrive cloud region: global | cn | us | de")
	useCallback := fs.Bool("callback", false, "use local HTTP callback with PKCE instead of Device Code Flow")
	port := fs.Int("port", 0, "local callback port when --callback is enabled (0 = ephemeral)")
	redirectURI := fs.String("redirect-uri", "", "optional redirect URI override when --callback is enabled")
	isSharePoint := fs.Bool("sharepoint", false, "authorize for SharePoint document libraries")
	siteURL := fs.String("site-url", "", "optional SharePoint site URL (e.g. https://tenant.sharepoint.com/sites/media) to resolve site_id")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*clientID) == "" {
		return errors.New("auth onedrive: --client-id is required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	res, err := vfs.AuthOneDrive(ctx, vfs.OneDriveAuthOptions{
		Region:       *region,
		ClientID:     strings.TrimSpace(*clientID),
		ClientSecret: strings.TrimSpace(*clientSecret),
		UseCallback:  *useCallback,
		Port:         *port,
		RedirectURI:  strings.TrimSpace(*redirectURI),
		Out:          stderr,
	})
	if err != nil {
		return err
	}

	fmt.Fprintf(stdout, "\nOneDrive authorization succeeded.\n")
	fmt.Fprintf(stdout, "refresh_token: %s\n", res.RefreshToken)

	if strings.TrimSpace(*siteURL) != "" {
		siteID, displayName, err := resolveSharePointSiteID(ctx, *region, res.AccessToken, *siteURL)
		if err != nil {
			fmt.Fprintf(stderr, "warning: failed to resolve SharePoint site_id for %q: %v\n", *siteURL, err)
		} else {
			fmt.Fprintf(stdout, "site_id:       %s", siteID)
			if displayName != "" {
				fmt.Fprintf(stdout, " (%s)", displayName)
			}
			fmt.Fprintln(stdout)
		}
	} else if *isSharePoint {
		fmt.Fprintf(stdout, "tip: set is_sharepoint: true and site_id in config.yaml (or re-run with --site-url https://<tenant>.sharepoint.com/sites/<name> to look up site_id)\n")
	}
	return nil
}

func resolveSharePointSiteID(ctx context.Context, region, accessToken, rawSiteURL string) (string, string, error) {
	graphBase := map[string]string{
		"global": "https://graph.microsoft.com",
		"cn":     "https://microsoftgraph.chinacloudapi.cn",
		"us":     "https://graph.microsoft.us",
		"de":     "https://graph.microsoft.de",
	}[strings.ToLower(strings.TrimSpace(region))]
	if graphBase == "" {
		graphBase = "https://graph.microsoft.com"
	}

	rawSiteURL = strings.TrimSpace(rawSiteURL)
	if !strings.Contains(rawSiteURL, "://") {
		rawSiteURL = "https://" + rawSiteURL
	}
	u, err := url.Parse(rawSiteURL)
	if err != nil || u.Host == "" {
		return "", "", fmt.Errorf("invalid site URL %q", rawSiteURL)
	}

	sitePath := strings.TrimRight(u.Path, "/")
	endpoint := fmt.Sprintf("%s/v1.0/sites/%s", graphBase, u.Host)
	if sitePath != "" && sitePath != "/" {
		endpoint = fmt.Sprintf("%s/v1.0/sites/%s:%s", graphBase, u.Host, sitePath)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode >= 400 {
		return "", "", fmt.Errorf("graph api HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		ID          string `json:"id"`
		DisplayName string `json:"displayName"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", "", err
	}
	if parsed.ID == "" {
		return "", "", errors.New("empty site id returned by Graph API")
	}
	return parsed.ID, parsed.DisplayName, nil
}

func runAuthGDrive(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("auth gdrive", flag.ContinueOnError)
	fs.SetOutput(stderr)

	clientID := fs.String("client-id", "", "Google Cloud OAuth2 client ID (required)")
	clientSecret := fs.String("client-secret", "", "Google Cloud OAuth2 client secret (required)")
	port := fs.Int("port", 0, "local callback port (0 = ephemeral)")
	redirectURI := fs.String("redirect-uri", "", "optional redirect URI override (e.g. http://127.0.0.1:53682/callback)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*clientID) == "" || strings.TrimSpace(*clientSecret) == "" {
		return errors.New("auth gdrive: --client-id and --client-secret are required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	res, err := vfs.AuthGDrive(ctx, vfs.GDriveAuthOptions{
		ClientID:     strings.TrimSpace(*clientID),
		ClientSecret: strings.TrimSpace(*clientSecret),
		Port:         *port,
		RedirectURI:  strings.TrimSpace(*redirectURI),
		Out:          stderr,
	})
	if err != nil {
		return err
	}

	fmt.Fprintf(stdout, "\nGoogle Drive authorization succeeded.\n")
	fmt.Fprintf(stdout, "refresh_token: %s\n", res.RefreshToken)
	return nil
}
