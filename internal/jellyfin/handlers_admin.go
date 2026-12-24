package jellyfin

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/qbisi/finlist/internal/db"
	"github.com/qbisi/finlist/internal/vfs"
)

// ErrScanAlreadyRunning indicates a manual library scan is already in progress.
var ErrScanAlreadyRunning = errors.New("scan already running")

type triggerScanRequest struct {
	LibraryID string `json:"library_id"`
	LibIDAlt  string `json:"libraryId"`
	Path      string `json:"path"`
}

type updateMountTokenRequest struct {
	RefreshToken string `json:"RefreshToken"`
	AccessToken  string `json:"AccessToken"`
	ExpiresAt    string `json:"ExpiresAt"`
	Code         string `json:"Code"`
	RedirectURI  string `json:"RedirectURI"`
	CodeVerifier string `json:"CodeVerifier"`
}

func isScanRunningErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrScanAlreadyRunning) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already running") ||
		strings.Contains(msg, "in progress") ||
		strings.Contains(msg, "already in progress")
}

func (s *Server) handleAdminScan(w http.ResponseWriter, r *http.Request) {
	if s.scanner == nil {
		writePanelError(w, http.StatusServiceUnavailable, "Scanner unavailable")
		return
	}

	var req triggerScanRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writePanelError(w, http.StatusBadRequest, "Invalid scan request payload")
		return
	}
	libraryID := db.NormalizeID(queryParam(r, "libraryId"))
	if libraryID == "" {
		libraryID = db.NormalizeID(queryParam(r, "library_id"))
	}
	if libraryID == "" {
		libraryID = db.NormalizeID(req.LibraryID)
	}
	if libraryID == "" {
		libraryID = db.NormalizeID(req.LibIDAlt)
	}

	scanPath := strings.TrimSpace(req.Path)
	if scanPath == "" {
		scanPath = strings.TrimSpace(queryParam(r, "path"))
	}
	var extScanner ExtendedScanController
	if scanPath != "" {
		scanPath = vfs.CleanPath(scanPath)
		ext, ok := s.scanner.(ExtendedScanController)
		if !ok {
			writePanelError(w, http.StatusNotImplemented, "Targeted subpath scanning is unavailable")
			return
		}
		extScanner = ext

		resolvedLibID, err := s.resolveLibraryForSubpath(r.Context(), libraryID, scanPath)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writePanelError(w, http.StatusNotFound, "Library not found")
				return
			}
			writePanelError(w, http.StatusBadRequest, err.Error())
			return
		}
		libraryID = resolvedLibID
	}

	asyncMode := true
	if syncFlag, ok := queryBool(r, "sync"); ok && syncFlag {
		asyncMode = false
	} else if asyncFlag, ok := queryBool(r, "async"); ok {
		asyncMode = asyncFlag
	}

	if !s.scanRunning.CompareAndSwap(false, true) {
		writePanelError(w, http.StatusConflict, "A library scan is already in progress")
		return
	}

	runScan := func(ctx context.Context) error {
		switch {
		case scanPath != "":
			return extScanner.ScanPath(ctx, libraryID, scanPath)
		case libraryID != "":
			return s.scanner.ScanLibrary(ctx, libraryID)
		default:
			return s.scanner.ScanAll(ctx)
		}
	}

	if asyncMode {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			released := false
			release := func() {
				if !released {
					released = true
					s.scanRunning.Store(false)
				}
			}
			defer release()

			err := runScan(s.bgCtx)
			release()
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					s.logger.Warn("async manual scan failed", "library_id", libraryID, "path", scanPath, "error", err)
				}
				return
			}
			s.NotifyLibraryChanged(nil, nil, nil)
		}()
		resp := map[string]any{
			"status":     "started",
			"library_id": libraryID,
		}
		if scanPath != "" {
			resp["path"] = scanPath
		}
		writeJSON(w, http.StatusAccepted, resp)
		return
	}

	defer s.scanRunning.Store(false)
	err := runScan(r.Context())
	if err != nil {
		if isScanRunningErr(err) {
			writePanelError(w, http.StatusConflict, "A library scan is already in progress")
			return
		}
		writePanelError(w, http.StatusInternalServerError, err.Error())
		return
	}

	s.NotifyLibraryChanged(nil, nil, nil)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "completed",
		"scan":   s.scanner.Status(),
	})
}

func (s *Server) handleLibraryRefresh(w http.ResponseWriter, r *http.Request) {
	if s.scanner == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !s.scanRunning.CompareAndSwap(false, true) {
		writeError(w, http.StatusConflict, "A library scan is already in progress")
		return
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		released := false
		release := func() {
			if !released {
				released = true
				s.scanRunning.Store(false)
			}
		}
		defer release()

		err := s.scanner.ScanAll(s.bgCtx)
		release()
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				s.logger.Warn("library refresh scan failed", "error", err)
			}
			return
		}
		s.NotifyLibraryChanged(nil, nil, nil)
	}()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAdminScanStatus(w http.ResponseWriter, r *http.Request) {
	if s.scanner == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"running": false,
		})
		return
	}
	writeJSON(w, http.StatusOK, s.scanner.Status())
}

func (s *Server) handleAdminHealth(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{
		"status":      "ok",
		"server_id":   s.serverID,
		"server_name": s.cfg.Server.ServerName,
		"version":     JellyfinCompatVersion,
	}
	if s.scanner != nil {
		resp["scan"] = s.scanner.Status()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminListMounts(w http.ResponseWriter, r *http.Request) {
	mounts := []vfs.MountStatus{}
	if s.vfs != nil {
		if listed := s.vfs.ListMountStatuses(); listed != nil {
			mounts = listed
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Mounts": mounts,
	})
}

func (s *Server) handleAdminUpdateMountToken(w http.ResponseWriter, r *http.Request) {
	if s.vfs == nil {
		writePanelError(w, http.StatusServiceUnavailable, "VFS unavailable")
		return
	}

	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writePanelError(w, http.StatusBadRequest, "Mount name is required")
		return
	}

	var req updateMountTokenRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writePanelError(w, http.StatusBadRequest, "Invalid mount token request payload")
		return
	}

	code, parsedRedirectURI := extractOAuthCodeInput(strings.TrimSpace(req.Code))
	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI == "" && parsedRedirectURI != "" {
		redirectURI = parsedRedirectURI
	}
	refreshToken := strings.TrimSpace(req.RefreshToken)
	accessToken := strings.TrimSpace(req.AccessToken)
	if code == "" && refreshToken == "" && accessToken == "" {
		writePanelError(w, http.StatusBadRequest, "Either Code, RefreshToken, or AccessToken is required")
		return
	}

	if code != "" {
		if err := s.vfs.ExchangeMountAuthCode(
			r.Context(),
			name,
			code,
			redirectURI,
			strings.TrimSpace(req.CodeVerifier),
		); err != nil {
			writeMountTokenError(w, err, true)
			return
		}
	} else {
		var expiresAt time.Time
		if rawExp := strings.TrimSpace(req.ExpiresAt); rawExp != "" {
			parsed, err := time.Parse(time.RFC3339Nano, rawExp)
			if err != nil {
				parsed, err = time.Parse(time.RFC3339, rawExp)
			}
			if err != nil {
				writeError(w, http.StatusBadRequest, "Invalid ExpiresAt timestamp (expected RFC3339)")
				return
			}
			expiresAt = parsed.UTC()
		}

		if err := s.vfs.UpdateMountToken(
			r.Context(),
			name,
			refreshToken,
			accessToken,
			expiresAt,
		); err != nil {
			writeMountTokenError(w, err, false)
			return
		}
	}

	status, err := s.vfs.MountStatus(name)
	if err != nil {
		writeMountTokenError(w, err, false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Mount": status,
	})
}

func writeMountTokenError(w http.ResponseWriter, err error, isCodeExchange bool) {
	switch {
	case errors.Is(err, vfs.ErrNoMount):
		writePanelError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, vfs.ErrOAuthUnsupported), errors.Is(err, vfs.ErrInvalidOAuthInput):
		writePanelError(w, http.StatusBadRequest, err.Error())
	case isCodeExchange:
		writePanelError(w, http.StatusBadGateway, err.Error())
	default:
		writePanelError(w, http.StatusInternalServerError, err.Error())
	}
}

// extractOAuthCodeInput accepts either a raw OAuth authorization code or a pasted
// callback URL (e.g. "http://127.0.0.1:53682/callback?code=...&state=...") and
// returns the extracted code along with an optional base redirect_uri.
func extractOAuthCodeInput(raw string) (code string, redirectURI string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		if u, err := url.Parse(raw); err == nil {
			if c := strings.TrimSpace(u.Query().Get("code")); c != "" {
				u.RawQuery = ""
				u.Fragment = ""
				return c, u.String()
			}
		}
	}
	if strings.Contains(raw, "code=") && !strings.Contains(raw, "://") {
		qStr := strings.TrimPrefix(raw, "?")
		if vals, err := url.ParseQuery(qStr); err == nil {
			if c := strings.TrimSpace(vals.Get("code")); c != "" {
				return c, ""
			}
		}
	}
	return raw, ""
}

// serveSPA serves static frontend assets from cfg.Server.WebDir with index.html fallback.
func (s *Server) serveSPA(w http.ResponseWriter, r *http.Request) {
	webDir := strings.TrimSpace(s.cfg.Server.WebDir)
	if webDir == "" {
		writeError(w, http.StatusNotFound, "Not found")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusNotFound, "Not found")
		return
	}

	absWebDir, err := filepath.Abs(webDir)
	if err != nil {
		writeError(w, http.StatusNotFound, "Not found")
		return
	}

	cleanReqPath := path.Clean("/" + r.URL.Path)
	rel := strings.TrimPrefix(cleanReqPath, "/")
	if rel != "" {
		candidate := filepath.Join(absWebDir, filepath.FromSlash(rel))
		if withinDir(absWebDir, candidate) {
			if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
				http.ServeFile(w, r, candidate)
				return
			}
		}
	}

	indexPath := filepath.Join(absWebDir, "index.html")
	if st, err := os.Stat(indexPath); err == nil && !st.IsDir() {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, indexPath)
		return
	}

	writeError(w, http.StatusNotFound, "Not found")
}

func withinDir(baseDir, target string) bool {
	rel, err := filepath.Rel(baseDir, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
