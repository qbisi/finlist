package jellyfin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/qbisi/finlist/internal/db"
	"github.com/qbisi/finlist/internal/metadata"
	"github.com/qbisi/finlist/internal/probe"
	"github.com/qbisi/finlist/internal/vfs"
)

const (
	maxPanelImageUploadBytes = 10 << 20 // 10 MiB
	maxPanelMediaLimit       = 200
)

func writePanelError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{
		"error": msg,
		"Error": msg,
	})
}

func newProbeHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DisableCompression:    true,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   60 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("probe: stopped after 10 redirects")
			}
			for _, prev := range via {
				if !sameOriginURL(prev.URL, req.URL) {
					req.Header.Del("Authorization")
					req.Header.Del("Cookie")
					req.Header.Del("Proxy-Authorization")
					break
				}
			}
			return nil
		},
	}
}

func sameOriginURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

// ---------------------------------------------------------------------------
// Overview, Cache, Diagnostics & Sessions
// ---------------------------------------------------------------------------

type panelStatsResponse struct {
	Movies          int   `json:"movies"`
	Series          int   `json:"series"`
	Seasons         int   `json:"seasons"`
	Episodes        int   `json:"episodes"`
	MissingImages   int   `json:"missing_images"`
	IncompleteItems int   `json:"incomplete_items"`
	LockedItems     int   `json:"locked_items"`
	ScanErrors      int   `json:"scan_errors"`
	IgnoredPaths    int   `json:"ignored_paths"`
	DBSizeBytes     int64 `json:"db_size_bytes"`
	ImageCacheBytes int64 `json:"image_cache_bytes"`
	Scan            any   `json:"scan"`
}

func (s *Server) handlePanelStats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.GetAdminStats(r.Context())
	if err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to compute admin stats")
		return
	}

	var dbSize int64
	if st, err := os.Stat(s.cfg.DBPath()); err == nil && !st.IsDir() {
		dbSize = st.Size()
	}

	var imageCacheBytes int64
	imagesDir := filepath.Join(s.cfg.Server.CacheDir, "images")
	_ = filepath.WalkDir(imagesDir, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			imageCacheBytes += info.Size()
		}
		return nil
	})

	var scanStatus any = map[string]any{"running": false}
	if s.scanner != nil {
		scanStatus = s.scanner.Status()
	}

	writeJSON(w, http.StatusOK, panelStatsResponse{
		Movies:          stats.Movies,
		Series:          stats.Series,
		Seasons:         stats.Seasons,
		Episodes:        stats.Episodes,
		MissingImages:   stats.MissingImages,
		IncompleteItems: stats.IncompleteItems,
		LockedItems:     stats.LockedItems,
		ScanErrors:      stats.ScanErrors,
		IgnoredPaths:    stats.IgnoredPaths,
		DBSizeBytes:     dbSize,
		ImageCacheBytes: imageCacheBytes,
		Scan:            scanStatus,
	})
}

func (s *Server) handlePanelPruneImages(w http.ResponseWriter, r *http.Request) {
	referenced, err := s.store.ListAllLocalImagePaths(r.Context())
	if err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to list referenced image paths")
		return
	}

	refSet := make(map[string]struct{}, len(referenced)*2)
	for p := range referenced {
		cleaned := filepath.Clean(p)
		refSet[cleaned] = struct{}{}
		if abs, err := filepath.Abs(cleaned); err == nil {
			refSet[abs] = struct{}{}
		}
	}

	imagesDir := filepath.Join(s.cfg.Server.CacheDir, "images")
	var (
		removedFiles int
		freedBytes   int64
	)

	if _, err := os.Stat(imagesDir); err == nil {
		_ = filepath.WalkDir(imagesDir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			cleaned := filepath.Clean(p)
			if _, ok := refSet[cleaned]; ok {
				return nil
			}
			if abs, err := filepath.Abs(cleaned); err == nil {
				if _, ok := refSet[abs]; ok {
					return nil
				}
			}

			var sz int64
			if info, err := d.Info(); err == nil {
				sz = info.Size()
			}
			if err := os.Remove(p); err == nil {
				removedFiles++
				freedBytes += sz
			}
			return nil
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"removed_files": removedFiles,
		"freed_bytes":   freedBytes,
	})
}

func (s *Server) handlePanelDiagnosticsLogs(w http.ResponseWriter, r *http.Request) {
	statusFilter := 0
	if rawStatus := strings.ToLower(strings.TrimSpace(queryParam(r, "status"))); rawStatus != "" {
		switch rawStatus {
		case "4xx":
			statusFilter = 4
		case "5xx":
			statusFilter = 5
		default:
			if parsed, err := strconv.Atoi(rawStatus); err == nil && parsed > 0 {
				statusFilter = parsed
			}
		}
	}

	clientFilter := queryParam(r, "client")
	limit := queryInt(r, "limit", 200)
	if limit <= 0 {
		limit = 200
	}
	if limit > defaultCompatLogCapacity {
		limit = defaultCompatLogCapacity
	}

	logs := s.RecentCompatLogs(statusFilter, clientFilter, limit)
	if logs == nil {
		logs = []CompatLogEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"logs": logs,
	})
}

type panelSessionView struct {
	TokenPrefix   string    `json:"token_prefix"`
	UserID        string    `json:"user_id"`
	DeviceID      string    `json:"device_id"`
	DeviceName    string    `json:"device_name"`
	ClientName    string    `json:"client_name"`
	ClientVersion string    `json:"client_version"`
	LastActivity  time.Time `json:"last_activity"`
	CreatedAt     time.Time `json:"created_at"`
}

func (s *Server) handlePanelListSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.store.ListSessions(r.Context())
	if err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to list sessions")
		return
	}
	views := make([]panelSessionView, 0, len(sessions))
	for _, sess := range sessions {
		prefix := sess.Token
		if len(prefix) > 12 {
			prefix = prefix[:12]
		}
		views = append(views, panelSessionView{
			TokenPrefix:   prefix,
			UserID:        sess.UserID,
			DeviceID:      sess.DeviceID,
			DeviceName:    sess.DeviceName,
			ClientName:    sess.ClientName,
			ClientVersion: sess.ClientVersion,
			LastActivity:  sess.LastActivity,
			CreatedAt:     sess.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions": views,
	})
}

func (s *Server) handlePanelDeleteSession(w http.ResponseWriter, r *http.Request) {
	prefix := strings.TrimSpace(r.PathValue("prefix"))
	if len(prefix) < 8 {
		writePanelError(w, http.StatusBadRequest, "Session token prefix must be at least 8 characters")
		return
	}
	deleted, err := s.store.DeleteSessionByPrefix(r.Context(), prefix)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "ambiguous") {
			writePanelError(w, http.StatusConflict, err.Error())
			return
		}
		writePanelError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !deleted {
		writePanelError(w, http.StatusNotFound, "Session not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Scan Controls, Errors & Ignored Paths
// ---------------------------------------------------------------------------

func (s *Server) handlePanelCancelScan(w http.ResponseWriter, r *http.Request) {
	canceled := false
	if ext, ok := s.scanner.(ExtendedScanController); ok {
		canceled = ext.Cancel()
	}
	writeJSON(w, http.StatusOK, map[string]bool{
		"canceled": canceled,
	})
}

func (s *Server) handlePanelScanErrors(w http.ResponseWriter, r *http.Request) {
	libraryID := db.NormalizeID(queryParam(r, "libraryId"))
	if libraryID == "" {
		libraryID = db.NormalizeID(queryParam(r, "library_id"))
	}
	errs, err := s.store.ListScanErrors(r.Context(), libraryID)
	if err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to list scan errors")
		return
	}
	if errs == nil {
		errs = []db.ScanError{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"errors": errs,
	})
}

func (s *Server) handlePanelListIgnored(w http.ResponseWriter, r *http.Request) {
	ignored, err := s.store.ListIgnoredPaths(r.Context())
	if err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to list ignored paths")
		return
	}
	if ignored == nil {
		ignored = []db.IgnoredPath{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ignored": ignored,
	})
}

type addIgnoredRequest struct {
	VFSPath   string `json:"vfs_path"`
	LibraryID string `json:"library_id"`
	Reason    string `json:"reason"`
}

func (s *Server) handlePanelAddIgnored(w http.ResponseWriter, r *http.Request) {
	var req addIgnoredRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writePanelError(w, http.StatusBadRequest, "Invalid ignored path payload")
		return
	}
	rawPath := strings.TrimSpace(req.VFSPath)
	if rawPath == "" {
		writePanelError(w, http.StatusBadRequest, "vfs_path is required")
		return
	}
	cleanPath := vfs.CleanPath(rawPath)
	entry := db.IgnoredPath{
		VFSPath:   cleanPath,
		LibraryID: db.NormalizeID(req.LibraryID),
		Reason:    strings.TrimSpace(req.Reason),
		CreatedAt: time.Now().UTC(),
	}
	if err := s.store.UpsertIgnoredPath(r.Context(), entry); err != nil {
		writePanelError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Clear any recorded scan error for the newly ignored path.
	_ = s.store.DeleteScanError(r.Context(), cleanPath)

	writeJSON(w, http.StatusCreated, entry)
}

func (s *Server) handlePanelDeleteIgnored(w http.ResponseWriter, r *http.Request) {
	rawPath := strings.TrimSpace(queryParam(r, "path"))
	if rawPath == "" {
		rawPath = strings.TrimSpace(queryParam(r, "vfs_path"))
	}
	if rawPath == "" {
		writePanelError(w, http.StatusBadRequest, "path query parameter is required")
		return
	}
	if err := s.store.DeleteIgnoredPath(r.Context(), vfs.CleanPath(rawPath)); err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to delete ignored path")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) resolveLibraryForSubpath(ctx context.Context, libraryID, subpath string) (string, error) {
	subpath = vfs.CleanPath(subpath)
	if libraryID != "" {
		lib, err := s.store.GetLibrary(ctx, libraryID)
		if err != nil {
			return "", err
		}
		if !vfsPathWithinAny(subpath, lib.VFSPaths) {
			return "", fmt.Errorf("path %q is outside library %q roots", subpath, lib.Name)
		}
		return lib.ID, nil
	}

	libs, err := s.store.ListLibraries(ctx)
	if err != nil {
		return "", err
	}
	bestID := ""
	bestRootLen := -1
	for _, lib := range libs {
		for _, root := range lib.VFSPaths {
			cleanRoot := vfs.CleanPath(root)
			if vfsPathWithinRoot(subpath, cleanRoot) && len(cleanRoot) > bestRootLen {
				bestRootLen = len(cleanRoot)
				bestID = lib.ID
			}
		}
	}
	if bestID == "" {
		return "", fmt.Errorf("path %q does not match any library", subpath)
	}
	return bestID, nil
}

func vfsPathWithinAny(target string, roots []string) bool {
	for _, r := range roots {
		if vfsPathWithinRoot(target, r) {
			return true
		}
	}
	return false
}

func vfsPathWithinRoot(target, root string) bool {
	target = vfs.CleanPath(target)
	root = vfs.CleanPath(root)
	if root == "/" {
		return strings.HasPrefix(target, "/")
	}
	return target == root || strings.HasPrefix(target, root+"/")
}

// ---------------------------------------------------------------------------
// Panel Library CRUD
// ---------------------------------------------------------------------------

type createLibraryRequest struct {
	Name            string   `json:"name"`
	CollectionType  string   `json:"collection_type"`
	VFSPaths        []string `json:"vfs_paths"`
	ScanConcurrency int      `json:"scan_concurrency"`
}

type updateLibraryRequest struct {
	Name            string   `json:"name"`
	VFSPaths        []string `json:"vfs_paths"`
	ScanConcurrency int      `json:"scan_concurrency"`
}

func (s *Server) handlePanelListLibraries(w http.ResponseWriter, r *http.Request) {
	libs, err := s.store.ListLibraries(r.Context())
	if err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to list libraries")
		return
	}
	if libs == nil {
		libs = []db.Library{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"libraries": libs,
	})
}

func (s *Server) handlePanelCreateLibrary(w http.ResponseWriter, r *http.Request) {
	var req createLibraryRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writePanelError(w, http.StatusBadRequest, "Invalid library payload")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writePanelError(w, http.StatusBadRequest, "Library name is required")
		return
	}
	colType := strings.ToLower(strings.TrimSpace(req.CollectionType))
	if colType != "movies" && colType != "tvshows" {
		writePanelError(w, http.StatusBadRequest, "collection_type must be movies or tvshows")
		return
	}
	paths := cleanPanelVFSPaths(req.VFSPaths)
	if len(paths) == 0 {
		writePanelError(w, http.StatusBadRequest, "At least one VFS path is required")
		return
	}

	lib, err := s.store.CreateLibrary(r.Context(), db.Library{
		Name:            name,
		CollectionType:  colType,
		VFSPaths:        paths,
		ScanConcurrency: req.ScanConcurrency,
	})
	if err != nil {
		if isUniqueConstraintErr(err) {
			writePanelError(w, http.StatusConflict, "A library with that name already exists")
			return
		}
		writePanelError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.NotifyLibraryChanged(nil, nil, nil)
	writeJSON(w, http.StatusCreated, lib)
}

func (s *Server) handlePanelUpdateLibrary(w http.ResponseWriter, r *http.Request) {
	id := db.NormalizeID(r.PathValue("id"))
	if id == "" {
		writePanelError(w, http.StatusBadRequest, "Library id is required")
		return
	}

	var req updateLibraryRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writePanelError(w, http.StatusBadRequest, "Invalid library update payload")
		return
	}

	var paths []string
	if req.VFSPaths != nil {
		paths = cleanPanelVFSPaths(req.VFSPaths)
		if len(paths) == 0 {
			writePanelError(w, http.StatusBadRequest, "At least one VFS path is required")
			return
		}
	}

	lib, err := s.store.UpdateLibrary(r.Context(), id, req.Name, paths, req.ScanConcurrency)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrNotFound):
			writePanelError(w, http.StatusNotFound, "Library not found")
		case errors.Is(err, db.ErrConfigLibraryReadOnly):
			writePanelError(w, http.StatusBadRequest, err.Error())
		case isUniqueConstraintErr(err):
			writePanelError(w, http.StatusConflict, "A library with that name already exists")
		default:
			writePanelError(w, http.StatusBadRequest, err.Error())
		}
		return
	}

	s.NotifyLibraryChanged(nil, nil, nil)
	writeJSON(w, http.StatusOK, lib)
}

func (s *Server) handlePanelDeleteLibrary(w http.ResponseWriter, r *http.Request) {
	id := db.NormalizeID(r.PathValue("id"))
	if id == "" {
		writePanelError(w, http.StatusBadRequest, "Library id is required")
		return
	}

	if err := s.store.DeleteLibrary(r.Context(), id); err != nil {
		switch {
		case errors.Is(err, db.ErrNotFound):
			writePanelError(w, http.StatusNotFound, "Library not found")
		case errors.Is(err, db.ErrConfigLibraryReadOnly):
			writePanelError(w, http.StatusBadRequest, err.Error())
		default:
			writePanelError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	s.NotifyLibraryChanged(nil, nil, nil)
	w.WriteHeader(http.StatusNoContent)
}

func cleanPanelVFSPaths(rawPaths []string) []string {
	out := make([]string, 0, len(rawPaths))
	seen := make(map[string]struct{}, len(rawPaths))
	for _, raw := range rawPaths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		clean := vfs.CleanPath(trimmed)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "constraint failed")
}

// ---------------------------------------------------------------------------
// Mount Cache & Web Mode-1 Authorization
// ---------------------------------------------------------------------------

func (s *Server) handlePanelClearMountCache(w http.ResponseWriter, r *http.Request) {
	if s.vfs == nil {
		writePanelError(w, http.StatusServiceUnavailable, "VFS unavailable")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writePanelError(w, http.StatusBadRequest, "Mount name is required")
		return
	}
	if err := s.vfs.ClearMountCache(name); err != nil {
		if errors.Is(err, vfs.ErrNotFound) || errors.Is(err, vfs.ErrNoMount) {
			writePanelError(w, http.StatusNotFound, err.Error())
			return
		}
		writePanelError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{
		"cleared": true,
	})
}

type mountAuthStartRequest struct {
	RedirectURI    string `json:"redirect_uri"`
	RedirectURIAlt string `json:"RedirectURI"`
}

func (s *Server) handlePanelMountAuthStart(w http.ResponseWriter, r *http.Request) {
	if s.vfs == nil || s.webAuth == nil {
		writePanelError(w, http.StatusServiceUnavailable, "Web auth unavailable")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writePanelError(w, http.StatusBadRequest, "Mount name is required")
		return
	}

	var req mountAuthStartRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writePanelError(w, http.StatusBadRequest, "Invalid auth start payload")
		return
	}
	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI == "" {
		redirectURI = strings.TrimSpace(req.RedirectURIAlt)
	}

	view, err := s.webAuth.Start(r.Context(), name, redirectURI)
	if err != nil {
		switch {
		case errors.Is(err, vfs.ErrNoMount):
			writePanelError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, vfs.ErrOAuthUnsupported), errors.Is(err, vfs.ErrInvalidOAuthInput):
			writePanelError(w, http.StatusBadRequest, err.Error())
		default:
			writePanelError(w, http.StatusBadGateway, err.Error())
		}
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"session": view,
	})
}

func (s *Server) handlePanelMountAuthPoll(w http.ResponseWriter, r *http.Request) {
	if s.webAuth == nil {
		writePanelError(w, http.StatusServiceUnavailable, "Web auth unavailable")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writePanelError(w, http.StatusBadRequest, "Mount name is required")
		return
	}
	sessionID := strings.TrimSpace(queryParam(r, "sessionId"))
	if sessionID == "" {
		sessionID = strings.TrimSpace(queryParam(r, "session_id"))
	}
	if sessionID == "" {
		writePanelError(w, http.StatusBadRequest, "sessionId query parameter is required")
		return
	}

	view, ok := s.webAuth.Get(sessionID)
	if !ok || view == nil {
		writePanelError(w, http.StatusNotFound, "Authorization session not found")
		return
	}
	if view.MountName != name {
		// Also accept canonical mount name match if mount lookup is case-insensitive.
		matched := false
		if s.vfs != nil {
			if cfg, exists := s.vfs.GetMountConfig(name); exists && cfg.Name == view.MountName {
				matched = true
			}
		}
		if !matched {
			writePanelError(w, http.StatusNotFound, "Authorization session not found for mount")
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"session": view,
	})
}

// ---------------------------------------------------------------------------
// Read-Only VFS Browser & Single-File Sparse Probe
// ---------------------------------------------------------------------------

type panelVFSEntry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
	IsVideo bool      `json:"is_video"`
	Indexed bool      `json:"indexed"`
	ItemID  string    `json:"item_id"`
	Ignored bool      `json:"ignored"`
}

func (s *Server) handlePanelVFSList(w http.ResponseWriter, r *http.Request) {
	if s.vfs == nil {
		writePanelError(w, http.StatusServiceUnavailable, "VFS unavailable")
		return
	}

	reqPath := queryParam(r, "path")
	if reqPath == "" {
		reqPath = "/"
	}
	cleanPath := vfs.CleanPath(reqPath)

	objs, err := s.vfs.List(r.Context(), cleanPath)
	if err != nil {
		if vfs.IsNotFound(err) {
			writePanelError(w, http.StatusNotFound, "VFS path not found")
			return
		}
		writePanelError(w, http.StatusBadGateway, err.Error())
		return
	}

	indexedMap, err := s.store.GetMediaFileByVFSPathMap(r.Context())
	if err != nil {
		indexedMap = map[string]string{}
	}
	ignoredSet, err := s.store.ListIgnoredPathSet(r.Context())
	if err != nil {
		ignoredSet = map[string]struct{}{}
	}

	entries := make([]panelVFSEntry, 0, len(objs))
	for _, obj := range objs {
		entryPath := vfs.CleanPath(obj.Path)
		itemID, indexed := indexedMap[entryPath]
		entries = append(entries, panelVFSEntry{
			Name:    obj.Name,
			Path:    entryPath,
			IsDir:   obj.IsDir,
			Size:    obj.Size,
			ModTime: obj.ModTime,
			IsVideo: !obj.IsDir && metadata.IsSupportedVideo(obj.Name),
			Indexed: indexed,
			ItemID:  itemID,
			Ignored: isPathIgnoredBySet(entryPath, ignoredSet),
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"path":    cleanPath,
		"entries": entries,
	})
}

func isPathIgnoredBySet(p string, ignored map[string]struct{}) bool {
	if len(ignored) == 0 {
		return false
	}
	cur := vfs.CleanPath(p)
	for {
		if _, ok := ignored[cur]; ok {
			return true
		}
		if cur == "/" || cur == "" {
			return false
		}
		parent := path.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

type panelVFSProbeRequest struct {
	Path string `json:"path"`
}

type panelVFSProbeResponse struct {
	Path          string               `json:"path"`
	Container     string               `json:"container"`
	RuntimeTicks  int64                `json:"runtime_ticks"`
	Bitrate       int                  `json:"bitrate"`
	RangeRequests int                  `json:"range_requests"`
	BytesRead     int64                `json:"bytes_read"`
	DurationMs    int64                `json:"duration_ms"`
	MustProxy     bool                 `json:"must_proxy"`
	Streams       []db.MediaStreamInfo `json:"streams"`
	Chapters      []db.ChapterInfo     `json:"chapters"`
}

func (s *Server) handlePanelVFSProbe(w http.ResponseWriter, r *http.Request) {
	if s.vfs == nil {
		writePanelError(w, http.StatusServiceUnavailable, "VFS unavailable")
		return
	}

	var req panelVFSProbeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writePanelError(w, http.StatusBadRequest, "Invalid probe payload")
		return
	}
	rawPath := strings.TrimSpace(req.Path)
	if rawPath == "" {
		writePanelError(w, http.StatusBadRequest, "path is required")
		return
	}
	cleanPath := vfs.CleanPath(rawPath)

	obj, err := s.vfs.Get(r.Context(), cleanPath)
	if err != nil {
		if vfs.IsNotFound(err) {
			writePanelError(w, http.StatusNotFound, "VFS file not found")
			return
		}
		writePanelError(w, http.StatusBadGateway, err.Error())
		return
	}
	if obj.IsDir {
		writePanelError(w, http.StatusBadRequest, "Cannot probe a directory")
		return
	}

	link, err := s.vfs.Link(r.Context(), cleanPath)
	if err != nil {
		if vfs.IsNotFound(err) {
			writePanelError(w, http.StatusNotFound, "VFS file link not found")
			return
		}
		writePanelError(w, http.StatusBadGateway, err.Error())
		return
	}

	start := time.Now()
	var (
		src     probe.Source
		closeFn func()
	)
	switch {
	case link.LocalPath != "":
		f, err := os.Open(link.LocalPath)
		if err != nil {
			writePanelError(w, http.StatusInternalServerError, fmt.Sprintf("open local file: %v", err))
			return
		}
		closeFn = func() { _ = f.Close() }
		fsSrc, err := probe.NewFileSource(f)
		if err != nil {
			closeFn()
			writePanelError(w, http.StatusInternalServerError, fmt.Sprintf("create file source: %v", err))
			return
		}
		src = fsSrc
	case link.URL != "":
		size := link.Size
		if size <= 0 {
			size = obj.Size
		}
		httpSrc, err := probe.NewHTTPRangeSource(r.Context(), s.probeClient, link.URL, size, link.Headers)
		if err != nil {
			writePanelError(w, http.StatusBadGateway, fmt.Sprintf("create HTTP range source: %v", err))
			return
		}
		src = httpSrc
	default:
		writePanelError(w, http.StatusInternalServerError, "VFS link has neither local path nor URL")
		return
	}
	if closeFn != nil {
		defer closeFn()
	}

	ffprobePath := s.cfg.Server.FFprobePath
	if strings.TrimSpace(ffprobePath) == "" {
		ffprobePath = "ffprobe"
	}

	res, err := probe.ProbeMedia(r.Context(), ffprobePath, src, path.Ext(obj.Name))
	if err != nil {
		if errors.Is(err, probe.ErrUnsupported) || errors.Is(err, probe.ErrNotMedia) {
			writePanelError(w, http.StatusBadRequest, err.Error())
			return
		}
		writePanelError(w, http.StatusBadGateway, err.Error())
		return
	}

	streams := res.Streams
	if streams == nil {
		streams = []db.MediaStreamInfo{}
	}
	chapters := res.Chapters
	if chapters == nil {
		chapters = []db.ChapterInfo{}
	}

	writeJSON(w, http.StatusOK, panelVFSProbeResponse{
		Path:          cleanPath,
		Container:     res.Container,
		RuntimeTicks:  res.RuntimeTicks,
		Bitrate:       res.Bitrate,
		RangeRequests: res.Stats.Requests,
		BytesRead:     res.Stats.Bytes,
		DurationMs:    time.Since(start).Milliseconds(),
		MustProxy:     link.MustProxy,
		Streams:       streams,
		Chapters:      chapters,
	})
}

// ---------------------------------------------------------------------------
// Media Curation, Metadata Editing, Custom Artwork & Subtitles
// ---------------------------------------------------------------------------

func (s *Server) handlePanelListMedia(w http.ResponseWriter, r *http.Request) {
	libraryID := db.NormalizeID(queryParam(r, "libraryId"))
	if libraryID == "" {
		libraryID = db.NormalizeID(queryParam(r, "library_id"))
	}
	offset := queryInt(r, "offset", 0)
	if offset < 0 {
		offset = 0
	}
	limit := queryInt(r, "limit", 50)
	if limit <= 0 {
		limit = 50
	}
	if limit > maxPanelMediaLimit {
		limit = maxPanelMediaLimit
	}

	rows, total, err := s.store.QueryAdminMedia(r.Context(), db.AdminMediaFilter{
		LibraryID: libraryID,
		Type:      queryParam(r, "type"),
		Filter:    queryParam(r, "filter"),
		Query:     queryParam(r, "q"),
		Offset:    offset,
		Limit:     limit,
	})
	if err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to query media")
		return
	}
	if rows == nil {
		rows = []db.AdminMediaRow{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"total": total,
		"items": rows,
	})
}

func (s *Server) buildPanelItemDetail(ctx context.Context, itemID string) (map[string]any, error) {
	item, err := s.store.GetItem(ctx, itemID)
	if err != nil {
		return nil, err
	}

	mf, err := s.store.GetMediaFile(ctx, item.ID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}

	subs, err := s.store.ListSubtitles(ctx, item.ID)
	if err != nil {
		return nil, err
	}
	if subs == nil {
		subs = []db.Subtitle{}
	}

	imgs, err := s.store.ListImages(ctx, item.ID)
	if err != nil {
		return nil, err
	}
	if imgs == nil {
		imgs = []db.Image{}
	}

	genres, err := s.store.ListItemGenres(ctx, item.ID)
	if err != nil {
		return nil, err
	}
	genreNames := make([]string, 0, len(genres))
	for _, g := range genres {
		genreNames = append(genreNames, g.Name)
	}

	return map[string]any{
		"item":       item,
		"media_file": mf,
		"subtitles":  subs,
		"images":     imgs,
		"genres":     genreNames,
	}, nil
}

func (s *Server) handlePanelGetItem(w http.ResponseWriter, r *http.Request) {
	id := db.NormalizeID(r.PathValue("id"))
	if id == "" {
		writePanelError(w, http.StatusBadRequest, "Item id is required")
		return
	}

	detail, err := s.buildPanelItemDetail(r.Context(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writePanelError(w, http.StatusNotFound, "Item not found")
			return
		}
		writePanelError(w, http.StatusInternalServerError, "Failed to load item details")
		return
	}

	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handlePanelUpdateItem(w http.ResponseWriter, r *http.Request) {
	id := db.NormalizeID(r.PathValue("id"))
	if id == "" {
		writePanelError(w, http.StatusBadRequest, "Item id is required")
		return
	}

	var patch db.ItemMetadataPatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&patch); err != nil {
		writePanelError(w, http.StatusBadRequest, "Invalid item metadata patch payload")
		return
	}

	updated, err := s.store.UpdateItemMetadata(r.Context(), id, patch)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writePanelError(w, http.StatusNotFound, "Item not found")
			return
		}
		writePanelError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.NotifyLibraryChanged(nil, []string{updated.ID}, nil)

	detail, err := s.buildPanelItemDetail(r.Context(), updated.ID)
	if err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to reload updated item")
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handlePanelReprobeItem(w http.ResponseWriter, r *http.Request) {
	id := db.NormalizeID(r.PathValue("id"))
	if id == "" {
		writePanelError(w, http.StatusBadRequest, "Item id is required")
		return
	}
	if _, err := s.store.GetItem(r.Context(), id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writePanelError(w, http.StatusNotFound, "Item not found")
			return
		}
		writePanelError(w, http.StatusInternalServerError, "Failed to look up item")
		return
	}
	ext, ok := s.scanner.(ExtendedScanController)
	if !ok || s.scanner == nil {
		writePanelError(w, http.StatusServiceUnavailable, "Item reprobe unavailable")
		return
	}

	if err := ext.ReprobeItem(r.Context(), id); err != nil {
		switch {
		case errors.Is(err, db.ErrNotFound):
			writePanelError(w, http.StatusNotFound, err.Error())
		case isScanRunningErr(err):
			writePanelError(w, http.StatusConflict, err.Error())
		default:
			writePanelError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	s.NotifyLibraryChanged(nil, []string{id}, nil)

	detail, err := s.buildPanelItemDetail(r.Context(), id)
	if err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to reload reprobed item")
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handlePanelUploadItemImage(w http.ResponseWriter, r *http.Request) {
	id := db.NormalizeID(r.PathValue("id"))
	if id == "" {
		writePanelError(w, http.StatusBadRequest, "Item id is required")
		return
	}
	if _, err := s.store.GetItem(r.Context(), id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writePanelError(w, http.StatusNotFound, "Item not found")
			return
		}
		writePanelError(w, http.StatusInternalServerError, "Failed to look up item")
		return
	}

	// Cap total multipart body at 10 MiB + 1 MiB header/form overhead.
	r.Body = http.MaxBytesReader(w, r.Body, maxPanelImageUploadBytes+(1<<20))
	if err := r.ParseMultipartForm(maxPanelImageUploadBytes); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writePanelError(w, http.StatusRequestEntityTooLarge, "Uploaded image exceeds 10 MiB limit")
			return
		}
		writePanelError(w, http.StatusBadRequest, "Invalid multipart upload payload")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	rawType := strings.TrimSpace(r.FormValue("type"))
	if rawType == "" {
		rawType = strings.TrimSpace(queryParam(r, "type"))
	}
	var imageType string
	switch strings.ToLower(rawType) {
	case "primary":
		imageType = "Primary"
	case "backdrop":
		imageType = "Backdrop"
	default:
		writePanelError(w, http.StatusBadRequest, "Image type must be Primary or Backdrop")
		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		writePanelError(w, http.StatusBadRequest, "Multipart field 'file' is required")
		return
	}
	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(io.LimitReader(file, maxPanelImageUploadBytes+1))
	if err != nil {
		writePanelError(w, http.StatusBadRequest, "Failed to read uploaded file")
		return
	}
	if len(data) == 0 {
		writePanelError(w, http.StatusBadRequest, "Uploaded image file is empty")
		return
	}
	if len(data) > maxPanelImageUploadBytes {
		writePanelError(w, http.StatusRequestEntityTooLarge, "Uploaded image exceeds 10 MiB limit")
		return
	}

	contentType := http.DetectContentType(data)
	var ext, altExt string
	switch contentType {
	case "image/jpeg":
		ext = "jpg"
		altExt = "png"
	case "image/png":
		ext = "png"
		altExt = "jpg"
	default:
		writePanelError(w, http.StatusBadRequest, "Only JPEG and PNG images are supported")
		return
	}

	imgCfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		writePanelError(w, http.StatusBadRequest, "Invalid or corrupted image file")
		return
	}

	customDir := filepath.Join(s.cfg.Server.CacheDir, "images", "custom")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to prepare custom image directory")
		return
	}

	destPath := filepath.Join(customDir, fmt.Sprintf("%s_%s.%s", id, imageType, ext))
	if err := atomicWritePanelFile(destPath, data); err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to store uploaded image")
		return
	}
	// Clean up stale custom file of the opposite extension if present.
	altPath := filepath.Join(customDir, fmt.Sprintf("%s_%s.%s", id, imageType, altExt))
	_ = os.Remove(altPath)

	sum := sha256.Sum256(data)
	tag := hex.EncodeToString(sum[:])[:16]

	imgRec := db.Image{
		ItemID:     id,
		ImageType:  imageType,
		ImageIndex: 0,
		Tag:        tag,
		SourceType: "custom",
		SourceRef:  filepath.Base(destPath),
		LocalPath:  destPath,
		Width:      imgCfg.Width,
		Height:     imgCfg.Height,
		IsLocked:   true,
	}
	if err := s.store.UpsertImageLocked(r.Context(), imgRec, true); err != nil {
		writePanelError(w, http.StatusInternalServerError, "Failed to save image metadata")
		return
	}

	saved, err := s.store.GetImage(r.Context(), id, imageType, 0)
	if err != nil {
		saved = &imgRec
	}

	s.NotifyLibraryChanged(nil, []string{id}, nil)
	writeJSON(w, http.StatusOK, map[string]any{
		"image": saved,
	})
}

func atomicWritePanelFile(targetPath string, data []byte) error {
	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".finlist-img-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		cleanup()
		return err
	}
	return nil
}

func (s *Server) handlePanelUpdateSubtitle(w http.ResponseWriter, r *http.Request) {
	id := db.NormalizeID(r.PathValue("id"))
	if id == "" {
		writePanelError(w, http.StatusBadRequest, "Subtitle id is required")
		return
	}

	var patch db.SubtitlePatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&patch); err != nil {
		writePanelError(w, http.StatusBadRequest, "Invalid subtitle patch payload")
		return
	}

	updated, err := s.store.UpdateSubtitle(r.Context(), id, patch)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writePanelError(w, http.StatusNotFound, "Subtitle not found")
			return
		}
		writePanelError(w, http.StatusInternalServerError, err.Error())
		return
	}

	s.NotifyLibraryChanged(nil, []string{updated.ItemID}, nil)
	writeJSON(w, http.StatusOK, map[string]any{
		"subtitle": updated,
	})
}
