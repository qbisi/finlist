package jellyfin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/qbisi/finlist/internal/config"
	"github.com/qbisi/finlist/internal/db"
	"github.com/qbisi/finlist/internal/metadata"
	"github.com/qbisi/finlist/internal/vfs"
)

// ScanController decouples the Jellyfin HTTP/WS layer from the concrete scanner package.
type ScanController interface {
	ScanAll(ctx context.Context) error
	ScanLibrary(ctx context.Context, libraryID string) error
	Status() any
}

// Server serves the Jellyfin 10.11 compatible REST API, Direct Play streaming/subtitle
// endpoints, WebSocket hub, lightweight finlist admin endpoints, and optional SPA assets.
type Server struct {
	cfg      *config.Config
	store    *db.Store
	vfs      *vfs.VFS
	images   *metadata.ImageCache
	scanner  ScanController
	serverID string
	logger   *slog.Logger
	hub      *WSHub
	apiMux   *http.ServeMux
	handler  http.Handler

	scanRunning atomic.Bool
	bgCtx       context.Context
	bgCancel    context.CancelFunc
	wg          sync.WaitGroup
}

// NewServer constructs a Jellyfin 10.11 compatible Server.
func NewServer(
	cfg *config.Config,
	store *db.Store,
	v *vfs.VFS,
	images *metadata.ImageCache,
	scanner ScanController,
	logger *slog.Logger,
) (*Server, error) {
	if cfg == nil {
		return nil, errors.New("jellyfin: config must not be nil")
	}
	if store == nil {
		return nil, errors.New("jellyfin: store must not be nil")
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	serverID, err := store.EnsureServerID(context.Background(), cfg.Server.ServerID)
	if err != nil {
		return nil, err
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:      cfg,
		store:    store,
		vfs:      v,
		images:   images,
		scanner:  scanner,
		serverID: serverID,
		logger:   logger,
		hub:      newWSHub(),
		apiMux:   http.NewServeMux(),
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
	}
	s.registerRoutes()

	dispatch := http.HandlerFunc(s.dispatch)
	s.handler = corsMiddleware(s.compatLogMiddleware(dispatch))
	return s, nil
}

// ServerID returns the persisted 32-hex server identifier.
func (s *Server) ServerID() string {
	return s.serverID
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// NotifyLibraryChanged broadcasts a Jellyfin LibraryChanged WebSocket event to connected clients.
func (s *Server) NotifyLibraryChanged(added, updated, removed []string) {
	if s.hub != nil {
		s.hub.BroadcastLibraryChanged(added, updated, removed)
	}
}

// Close shuts down WebSocket connections and cancels background tasks triggered by HTTP handlers.
func (s *Server) Close() {
	if s.bgCancel != nil {
		s.bgCancel()
	}
	if s.hub != nil {
		s.hub.Close()
	}
	s.wg.Wait()
}

func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	canonical, isAPI := canonicalizeAPIPath(r.URL.Path)
	if isAPI {
		canonical = preserveFinlistMountNameCase(r.URL.Path, canonical)
		clone := r.Clone(r.Context())
		u := *r.URL
		u.Path = canonical
		u.RawPath = ""
		clone.URL = &u
		_, pattern := s.apiMux.Handler(clone)
		if pattern != "" && pattern != "/" {
			s.apiMux.ServeHTTP(w, clone)
			return
		}
		// Allow SPA fallback for browser navigation (e.g. /library/<id>) when WebDir is set.
		if s.cfg.Server.WebDir != "" &&
			!strings.HasPrefix(canonical, "/api/") &&
			(r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			strings.Contains(r.Header.Get("Accept"), "text/html") {
			s.serveSPA(w, r)
			return
		}
		writeError(w, http.StatusNotFound, "Not found")
		return
	}
	s.serveSPA(w, r)
}

func (s *Server) registerRoutes() {
	m := s.apiMux

	// -----------------------------------------------------------------------
	// System & Auth
	// -----------------------------------------------------------------------
	m.HandleFunc("GET /system/info/public", s.handlePublicSystemInfo)
	m.HandleFunc("GET /system/info", s.requireAuth(s.handleSystemInfo))
	m.HandleFunc("GET /system/ping", s.handleSystemPing)
	m.HandleFunc("POST /system/ping", s.handleSystemPing)
	m.HandleFunc("GET /system/endpoint", s.requireAuth(s.handleSystemEndpoint))
	m.HandleFunc("GET /branding/configuration", s.handleBrandingConfiguration)
	m.HandleFunc("GET /quickconnect/enabled", s.handleQuickConnectEnabled)
	m.HandleFunc("GET /localization/options", s.handleLocalizationOptions)

	m.HandleFunc("GET /users/public", s.handlePublicUsers)
	m.HandleFunc("POST /users/authenticatebyname", s.handleAuthenticateByName)
	m.HandleFunc("GET /users/me", s.requireAuth(s.handleGetCurrentUser))
	m.HandleFunc("GET /users/{userId}", s.requireAuth(s.handleGetUserByID))
	m.HandleFunc("GET /users/{userId}/groupingoptions", s.requireAuth(s.handleGroupingOptions))

	m.HandleFunc("POST /sessions/logout", s.requireAuth(s.handleLogout))
	m.HandleFunc("POST /sessions/capabilities", s.requireAuth(s.handleSessionCapabilities))
	m.HandleFunc("POST /sessions/capabilities/full", s.requireAuth(s.handleSessionCapabilities))

	// -----------------------------------------------------------------------
	// Views & Home (modern + legacy /Users/{userId}/... aliases)
	// -----------------------------------------------------------------------
	m.HandleFunc("GET /userviews", s.requireAuth(s.handleUserViews))
	m.HandleFunc("GET /users/{userId}/views", s.requireAuth(s.handleUserViews))
	m.HandleFunc("GET /library/mediafolders", s.requireAuth(s.handleUserViews))

	m.HandleFunc("GET /items/latest", s.requireAuth(s.handleLatestItems))
	m.HandleFunc("GET /users/{userId}/items/latest", s.requireAuth(s.handleLatestItems))

	m.HandleFunc("GET /useritems/resume", s.requireAuth(s.handleResumeItems))
	m.HandleFunc("GET /users/{userId}/items/resume", s.requireAuth(s.handleResumeItems))

	m.HandleFunc("GET /shows/nextup", s.requireAuth(s.handleNextUp))

	// -----------------------------------------------------------------------
	// Library & Details (+ legacy aliases)
	// -----------------------------------------------------------------------
	m.HandleFunc("GET /items", s.requireAuth(s.handleQueryItems))
	m.HandleFunc("GET /users/{userId}/items", s.requireAuth(s.handleQueryItems))

	m.HandleFunc("GET /items/{itemId}", s.requireAuth(s.handleGetItem))
	m.HandleFunc("GET /users/{userId}/items/{itemId}", s.requireAuth(s.handleGetItem))

	m.HandleFunc("GET /items/{itemId}/similar", s.requireAuth(s.handleSimilarItems))
	m.HandleFunc("GET /movies/{itemId}/similar", s.requireAuth(s.handleSimilarItems))
	m.HandleFunc("GET /shows/{itemId}/similar", s.requireAuth(s.handleSimilarItems))

	m.HandleFunc("GET /items/{itemId}/ancestors", s.requireAuth(s.handleAncestors))

	m.HandleFunc("GET /items/{itemId}/localtrailers", s.requireAuth(s.handleEmptyArray))
	m.HandleFunc("GET /users/{userId}/items/{itemId}/localtrailers", s.requireAuth(s.handleEmptyArray))

	m.HandleFunc("GET /items/{itemId}/specialfeatures", s.requireAuth(s.handleEmptyArray))
	m.HandleFunc("GET /users/{userId}/items/{itemId}/specialfeatures", s.requireAuth(s.handleEmptyArray))

	m.HandleFunc("GET /items/{itemId}/intros", s.requireAuth(s.handleEmptyQueryResult))
	m.HandleFunc("GET /users/{userId}/items/{itemId}/intros", s.requireAuth(s.handleEmptyQueryResult))

	m.HandleFunc("GET /shows/{seriesId}/seasons", s.requireAuth(s.handleSeasons))
	m.HandleFunc("GET /shows/{seriesId}/episodes", s.requireAuth(s.handleEpisodes))

	m.HandleFunc("GET /items/filters", s.requireAuth(s.handleItemsFilters))
	m.HandleFunc("GET /items/filters2", s.requireAuth(s.handleItemsFilters2))

	m.HandleFunc("GET /genres", s.requireAuth(s.handleListGenres))
	m.HandleFunc("GET /genres/{name}", s.requireAuth(s.handleGetGenreByName))

	m.HandleFunc("GET /persons", s.requireAuth(s.handleListPersons))
	m.HandleFunc("GET /persons/{name}", s.requireAuth(s.handleGetPersonByName))

	m.HandleFunc("GET /search/hints", s.requireAuth(s.handleSearchHints))
	m.HandleFunc("GET /mediasegments/{itemId}", s.requireAuth(s.handleMediaSegments))

	// -----------------------------------------------------------------------
	// Playback, Streaming & Subtitles
	// -----------------------------------------------------------------------
	m.HandleFunc("GET /items/{itemId}/playbackinfo", s.requireAuth(s.handlePlaybackInfo))
	m.HandleFunc("POST /items/{itemId}/playbackinfo", s.requireAuth(s.handlePlaybackInfo))
	m.HandleFunc("GET /items/{itemId}/download", s.requireAuth(s.handleDownload))
	m.HandleFunc("GET /videos/{rest...}", s.handleVideosDispatch)

	// -----------------------------------------------------------------------
	// Images (unauthenticated GET / HEAD)
	// -----------------------------------------------------------------------
	m.HandleFunc("GET /items/{itemId}/images/{imageType}", s.handleItemImage)
	m.HandleFunc("GET /items/{itemId}/images/{imageType}/{imageIndex}", s.handleItemImage)
	m.HandleFunc("GET /userimage", s.handleUserImage)
	m.HandleFunc("GET /users/{userId}/images/{imageType}", s.handleUserImage)
	m.HandleFunc("GET /users/{userId}/images/{imageType}/{imageIndex}", s.handleUserImage)

	// -----------------------------------------------------------------------
	// Playstate, UserData & DisplayPreferences (+ legacy aliases)
	// -----------------------------------------------------------------------
	m.HandleFunc("POST /sessions/playing", s.requireAuth(s.handlePlaybackStart))
	m.HandleFunc("POST /sessions/playing/progress", s.requireAuth(s.handlePlaybackProgress))
	m.HandleFunc("POST /sessions/playing/stopped", s.requireAuth(s.handlePlaybackStopped))
	m.HandleFunc("POST /sessions/playing/ping", s.requireAuth(s.handlePlaybackPing))

	m.HandleFunc("POST /userplayeditems/{itemId}", s.requireAuth(s.handleMarkPlayed))
	m.HandleFunc("DELETE /userplayeditems/{itemId}", s.requireAuth(s.handleMarkUnplayed))
	m.HandleFunc("POST /users/{userId}/playeditems/{itemId}", s.requireAuth(s.handleMarkPlayed))
	m.HandleFunc("DELETE /users/{userId}/playeditems/{itemId}", s.requireAuth(s.handleMarkUnplayed))

	m.HandleFunc("POST /userfavoriteitems/{itemId}", s.requireAuth(s.handleMarkFavorite))
	m.HandleFunc("DELETE /userfavoriteitems/{itemId}", s.requireAuth(s.handleUnmarkFavorite))
	m.HandleFunc("POST /users/{userId}/favoriteitems/{itemId}", s.requireAuth(s.handleMarkFavorite))
	m.HandleFunc("DELETE /users/{userId}/favoriteitems/{itemId}", s.requireAuth(s.handleUnmarkFavorite))

	m.HandleFunc("GET /useritems/{itemId}/userdata", s.requireAuth(s.handleGetUserData))
	m.HandleFunc("POST /useritems/{itemId}/userdata", s.requireAuth(s.handleUpdateUserData))
	m.HandleFunc("GET /users/{userId}/items/{itemId}/userdata", s.requireAuth(s.handleGetUserData))
	m.HandleFunc("POST /users/{userId}/items/{itemId}/userdata", s.requireAuth(s.handleUpdateUserData))

	m.HandleFunc("GET /displaypreferences/{prefId}", s.requireAuth(s.handleGetDisplayPreferences))
	m.HandleFunc("POST /displaypreferences/{prefId}", s.requireAuth(s.handleUpdateDisplayPreferences))

	// -----------------------------------------------------------------------
	// WebSocket
	// -----------------------------------------------------------------------
	m.HandleFunc("GET /socket", s.handleWebSocket)

	// -----------------------------------------------------------------------
	// Admin & Library Refresh
	// -----------------------------------------------------------------------
	m.HandleFunc("POST /api/finlist/scan", s.requireAdmin(s.handleAdminScan))
	m.HandleFunc("GET /api/finlist/scan/status", s.requireAdmin(s.handleAdminScanStatus))
	m.HandleFunc("GET /api/finlist/health", s.handleAdminHealth)
	m.HandleFunc("GET /api/finlist/mounts", s.requireAdmin(s.handleAdminListMounts))
	m.HandleFunc("POST /api/finlist/mounts/{name}/token", s.requireAdmin(s.handleAdminUpdateMountToken))
	m.HandleFunc("POST /library/refresh", s.requireAdmin(s.handleLibraryRefresh))

	// Explicit JSON 404 fallback for unmatched API paths.
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "Not found")
	})
}

func preserveFinlistMountNameCase(rawPath, canonical string) string {
	if !strings.HasPrefix(canonical, "/api/finlist/mounts/") {
		return canonical
	}
	rawSegs := strings.Split(strings.TrimPrefix(rawPath, "/"), "/")
	if len(rawSegs) > 1 && rawSegs[len(rawSegs)-1] == "" {
		rawSegs = rawSegs[:len(rawSegs)-1]
	}
	if len(rawSegs) > 1 && strings.EqualFold(rawSegs[0], "emby") {
		rawSegs = rawSegs[1:]
	}
	canSegs := strings.Split(strings.TrimPrefix(canonical, "/"), "/")
	if len(rawSegs) == len(canSegs) && len(canSegs) >= 4 {
		canSegs[3] = rawSegs[3]
		return "/" + strings.Join(canSegs, "/")
	}
	return canonical
}
