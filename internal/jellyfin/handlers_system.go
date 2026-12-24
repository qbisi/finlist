package jellyfin

import (
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/qbisi/finlist/internal/db"
)

func (s *Server) localAddress(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = s.cfg.Server.Listen
	}
	return scheme + "://" + host
}

func (s *Server) handlePublicSystemInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, PublicSystemInfo{
		LocalAddress:           s.localAddress(r),
		ServerName:             s.cfg.Server.ServerName,
		Version:                JellyfinCompatVersion,
		ProductName:            JellyfinProductName,
		OperatingSystem:        "Linux",
		Id:                     s.serverID,
		StartupWizardCompleted: true,
	})
}

func (s *Server) handleSystemInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, SystemInfo{
		LocalAddress:             s.localAddress(r),
		ServerName:               s.cfg.Server.ServerName,
		Version:                  JellyfinCompatVersion,
		ProductName:              JellyfinProductName,
		OperatingSystem:          "Linux",
		OperatingSystemDisplay:   runtime.GOOS,
		SystemArchitecture:       runtime.GOARCH,
		Id:                       s.serverID,
		StartupWizardCompleted:   true,
		HasPendingRestart:        false,
		IsShuttingDown:           false,
		SupportsLibraryMonitor:   false,
		CompletedInstallations:   []any{},
		CanSelfRestart:           false,
		CanLaunchWebBrowser:      false,
		HasUpdateAvailable:       false,
		PackageName:              "finlist",
		CastReceiverApplications: []any{},
	})
}

func (s *Server) handleSystemPing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.cfg.Server.ServerName)
}

func (s *Server) handleSystemEndpoint(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{
		"IsLocal":     false,
		"IsInNetwork": true,
	})
}

func (s *Server) handleBrandingConfiguration(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, BrandingOptions{
		LoginDisclaimer:     "",
		CustomCss:           "",
		SplashscreenEnabled: false,
	})
}

func (s *Server) handleQuickConnectEnabled(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, false)
}

func (s *Server) handleLocalizationOptions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, []any{})
}

func (s *Server) handlePublicUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to list users")
		return
	}
	out := make([]UserDto, 0, len(users))
	for i := range users {
		out = append(out, s.buildUserDto(&users[i], time.Time{}))
	}
	writeJSON(w, http.StatusOK, out)
}

type authenticateByNameRequest struct {
	Username string `json:"Username"`
	Pw       string `json:"Pw"`
	Password string `json:"Password"`
}

func (s *Server) handleAuthenticateByName(w http.ResponseWriter, r *http.Request) {
	var req authenticateByNameRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid authentication payload")
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" {
		writeError(w, http.StatusBadRequest, "Username is required")
		return
	}

	user, err := s.store.GetUserByName(r.Context(), username)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusUnauthorized, "Invalid username or password")
			return
		}
		writeError(w, http.StatusInternalServerError, "Authentication failed")
		return
	}

	pw := req.Pw
	if pw == "" && req.Password != "" {
		pw = req.Password
	}
	if !VerifyPassword(user.PasswordHash, pw) {
		writeError(w, http.StatusUnauthorized, "Invalid username or password")
		return
	}

	authInfo := ParseAuth(r)
	deviceID := authInfo.DeviceID
	if deviceID == "" {
		deviceID = db.NewID()
	}
	deviceName := authInfo.Device
	if deviceName == "" {
		deviceName = "Unknown Device"
	}
	clientName := authInfo.Client
	if clientName == "" {
		clientName = "Jellyfin Client"
	}
	clientVersion := authInfo.Version
	if clientVersion == "" {
		clientVersion = "1.0.0"
	}

	now := time.Now().UTC()
	sess, err := s.store.CreateSession(r.Context(), db.Session{
		Token:         db.NewID(),
		UserID:        user.ID,
		DeviceID:      deviceID,
		DeviceName:    deviceName,
		ClientName:    clientName,
		ClientVersion: clientVersion,
		LastActivity:  now,
		CreatedAt:     now,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to create session")
		return
	}

	writeJSON(w, http.StatusOK, AuthenticationResult{
		User:        s.buildUserDto(user, now),
		SessionInfo: s.buildSessionInfoDto(sess, user),
		AccessToken: sess.Token,
		ServerId:    s.serverID,
	})
}

func (s *Server) handleGetCurrentUser(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	sess := sessionFromContext(r.Context())
	var lastAct time.Time
	if sess != nil {
		lastAct = sess.LastActivity
	}
	writeJSON(w, http.StatusOK, s.buildUserDto(user, lastAct))
}

func (s *Server) handleGetUserByID(w http.ResponseWriter, r *http.Request) {
	id := db.NormalizeID(r.PathValue("userId"))
	user, err := s.store.GetUserByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "User not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to get user")
		return
	}
	sess := sessionFromContext(r.Context())
	var lastAct time.Time
	if sess != nil && sess.UserID == user.ID {
		lastAct = sess.LastActivity
	}
	writeJSON(w, http.StatusOK, s.buildUserDto(user, lastAct))
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r.Context())
	if sess != nil {
		_ = s.store.DeleteSession(r.Context(), sess.Token)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSessionCapabilities(w http.ResponseWriter, r *http.Request) {
	// Accept and discard client capability declarations cleanly.
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGroupingOptions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, []any{})
}
