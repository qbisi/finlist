package jellyfin

import (
	"context"
	"errors"
	"net/http"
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
		writeError(w, http.StatusServiceUnavailable, "Scanner unavailable")
		return
	}

	var req triggerScanRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid scan request payload")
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

	asyncMode := true
	if syncFlag, ok := queryBool(r, "sync"); ok && syncFlag {
		asyncMode = false
	} else if asyncFlag, ok := queryBool(r, "async"); ok {
		asyncMode = asyncFlag
	}

	if !s.scanRunning.CompareAndSwap(false, true) {
		writeError(w, http.StatusConflict, "A library scan is already in progress")
		return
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

			var err error
			if libraryID != "" {
				err = s.scanner.ScanLibrary(s.bgCtx, libraryID)
			} else {
				err = s.scanner.ScanAll(s.bgCtx)
			}
			release()
			if err != nil {
				s.logger.Warn("async manual scan failed", "library_id", libraryID, "error", err)
				return
			}
			s.NotifyLibraryChanged(nil, nil, nil)
		}()
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status":     "started",
			"library_id": libraryID,
		})
		return
	}

	defer s.scanRunning.Store(false)
	var err error
	if libraryID != "" {
		err = s.scanner.ScanLibrary(r.Context(), libraryID)
	} else {
		err = s.scanner.ScanAll(r.Context())
	}
	if err != nil {
		if isScanRunningErr(err) {
			writeError(w, http.StatusConflict, "A library scan is already in progress")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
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
		writeError(w, http.StatusServiceUnavailable, "VFS unavailable")
		return
	}

	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "Mount name is required")
		return
	}

	var req updateMountTokenRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid mount token request payload")
		return
	}

	code := strings.TrimSpace(req.Code)
	refreshToken := strings.TrimSpace(req.RefreshToken)
	accessToken := strings.TrimSpace(req.AccessToken)
	if code == "" && refreshToken == "" && accessToken == "" {
		writeError(w, http.StatusBadRequest, "Either Code, RefreshToken, or AccessToken is required")
		return
	}

	if code != "" {
		if err := s.vfs.ExchangeMountAuthCode(
			r.Context(),
			name,
			code,
			strings.TrimSpace(req.RedirectURI),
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
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, vfs.ErrOAuthUnsupported), errors.Is(err, vfs.ErrInvalidOAuthInput):
		writeError(w, http.StatusBadRequest, err.Error())
	case isCodeExchange:
		writeError(w, http.StatusBadGateway, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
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
