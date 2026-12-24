package jellyfin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/qbisi/finlist/internal/db"
)

type playbackReportPayload struct {
	ItemId        string `json:"ItemId"`
	MediaSourceId string `json:"MediaSourceId"`
	PositionTicks *int64 `json:"PositionTicks"`
	IsPaused      bool   `json:"IsPaused"`
	PlaySessionId string `json:"PlaySessionId"`
}

func (s *Server) handlePlaybackStart(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	var req playbackReportPayload
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid playback start payload")
		return
	}
	itemID := db.NormalizeID(req.ItemId)
	if itemID == "" {
		itemID = db.NormalizeID(queryParam(r, "itemId"))
	}
	if itemID != "" {
		var pos int64
		if req.PositionTicks != nil {
			pos = *req.PositionTicks
		}
		if data, err := s.store.UpdatePlaybackProgress(r.Context(), user.ID, itemID, pos, 0, false); err == nil {
			s.broadcastUserData(r, user.ID, itemID, data)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePlaybackProgress(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	var req playbackReportPayload
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid playback progress payload")
		return
	}
	itemID := db.NormalizeID(req.ItemId)
	if itemID == "" {
		itemID = db.NormalizeID(queryParam(r, "itemId"))
	}
	if itemID != "" {
		var pos int64
		if req.PositionTicks != nil {
			pos = *req.PositionTicks
		}
		if data, err := s.store.UpdatePlaybackProgress(r.Context(), user.ID, itemID, pos, 0, false); err == nil {
			s.broadcastUserData(r, user.ID, itemID, data)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePlaybackStopped(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	var req playbackReportPayload
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid playback stopped payload")
		return
	}
	itemID := db.NormalizeID(req.ItemId)
	if itemID == "" {
		itemID = db.NormalizeID(queryParam(r, "itemId"))
	}
	if itemID != "" {
		var pos int64
		if req.PositionTicks != nil {
			pos = *req.PositionTicks
		}
		if data, err := s.store.UpdatePlaybackProgress(r.Context(), user.ID, itemID, pos, 0, true); err == nil {
			s.broadcastUserData(r, user.ID, itemID, data)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePlaybackPing(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMarkPlayed(w http.ResponseWriter, r *http.Request) {
	s.setPlayedState(w, r, true)
}

func (s *Server) handleMarkUnplayed(w http.ResponseWriter, r *http.Request) {
	s.setPlayedState(w, r, false)
}

func (s *Server) setPlayedState(w http.ResponseWriter, r *http.Request, played bool) {
	userID := resolveUserID(r, r.PathValue("userId"))
	itemID := db.NormalizeID(r.PathValue("itemId"))
	if itemID == "" {
		writeError(w, http.StatusBadRequest, "Missing itemId")
		return
	}

	item, err := s.store.GetItem(r.Context(), itemID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "Item not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to load item")
		return
	}

	at := time.Now().UTC()
	if rawDate := queryParam(r, "datePlayed"); rawDate != "" {
		if parsed, ok := parseFlexibleTime(rawDate); ok {
			at = parsed
		}
	}

	data, err := s.store.MarkPlayed(r.Context(), userID, item.ID, played, at)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to update played status")
		return
	}

	dto := buildUserItemDataDto(item.ID, data, item.RuntimeTicks, nil)
	s.hub.BroadcastUserDataChanged(userID, dto)
	writeJSON(w, http.StatusOK, dto)
}

func (s *Server) handleMarkFavorite(w http.ResponseWriter, r *http.Request) {
	s.setFavoriteState(w, r, true)
}

func (s *Server) handleUnmarkFavorite(w http.ResponseWriter, r *http.Request) {
	s.setFavoriteState(w, r, false)
}

func (s *Server) setFavoriteState(w http.ResponseWriter, r *http.Request, fav bool) {
	userID := resolveUserID(r, r.PathValue("userId"))
	itemID := db.NormalizeID(r.PathValue("itemId"))
	if itemID == "" {
		writeError(w, http.StatusBadRequest, "Missing itemId")
		return
	}

	item, err := s.store.GetItem(r.Context(), itemID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "Item not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to load item")
		return
	}

	data, err := s.store.MarkFavorite(r.Context(), userID, item.ID, fav)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to update favorite status")
		return
	}

	dto := buildUserItemDataDto(item.ID, data, item.RuntimeTicks, nil)
	s.hub.BroadcastUserDataChanged(userID, dto)
	writeJSON(w, http.StatusOK, dto)
}

func (s *Server) handleGetUserData(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, r.PathValue("userId"))
	itemID := db.NormalizeID(r.PathValue("itemId"))

	item, err := s.store.GetItem(r.Context(), itemID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "Item not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to load item")
		return
	}

	data, err := s.store.GetUserItemData(r.Context(), userID, item.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load user data")
		return
	}
	writeJSON(w, http.StatusOK, buildUserItemDataDto(item.ID, data, item.RuntimeTicks, nil))
}

type updateUserDataRequest struct {
	Played                *bool  `json:"Played"`
	PlayCount             *int   `json:"PlayCount"`
	PlaybackPositionTicks *int64 `json:"PlaybackPositionTicks"`
	IsFavorite            *bool  `json:"IsFavorite"`
	LastPlayedDate        string `json:"LastPlayedDate"`
}

func (s *Server) handleUpdateUserData(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, r.PathValue("userId"))
	itemID := db.NormalizeID(r.PathValue("itemId"))

	item, err := s.store.GetItem(r.Context(), itemID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "Item not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to load item")
		return
	}

	var req updateUserDataRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid user data payload")
		return
	}

	data, err := s.store.GetUserItemData(r.Context(), userID, item.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load user data")
		return
	}
	if req.Played != nil {
		data.Played = *req.Played
	}
	if req.PlayCount != nil {
		data.PlayCount = *req.PlayCount
	}
	if req.PlaybackPositionTicks != nil {
		data.PlaybackPositionTicks = *req.PlaybackPositionTicks
	}
	if req.IsFavorite != nil {
		data.IsFavorite = *req.IsFavorite
	}
	if req.LastPlayedDate != "" {
		if parsed, ok := parseFlexibleTime(req.LastPlayedDate); ok {
			data.LastPlayedDate = parsed
		}
	}

	if err := s.store.UpsertUserItemData(r.Context(), *data); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to save user data")
		return
	}

	dto := buildUserItemDataDto(item.ID, data, item.RuntimeTicks, nil)
	s.hub.BroadcastUserDataChanged(userID, dto)
	writeJSON(w, http.StatusOK, dto)
}

func (s *Server) handleGetDisplayPreferences(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, "")
	prefID := r.PathValue("prefId")
	client := queryParam(r, "client")
	if client == "" {
		client = "emby"
	}

	customPrefs, err := s.store.GetDisplayPreferences(r.Context(), userID, client, prefID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load display preferences")
		return
	}
	if customPrefs == nil {
		customPrefs = map[string]string{}
	}

	writeJSON(w, http.StatusOK, DisplayPreferencesDto{
		Id:                 prefID,
		SortBy:             "SortName",
		RememberIndexing:   false,
		PrimaryImageHeight: 250,
		PrimaryImageWidth:  250,
		CustomPrefs:        customPrefs,
		ScrollDirection:    "Horizontal",
		ShowBackdrop:       true,
		RememberSorting:    false,
		SortOrder:          "Ascending",
		ShowSidebar:        false,
		Client:             client,
	})
}

func (s *Server) handleUpdateDisplayPreferences(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, "")
	prefID := r.PathValue("prefId")
	client := queryParam(r, "client")
	if client == "" {
		client = "emby"
	}

	var req DisplayPreferencesDto
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid display preferences payload")
		return
	}
	if req.Client != "" && queryParam(r, "client") == "" {
		client = req.Client
	}
	if req.CustomPrefs == nil {
		req.CustomPrefs = map[string]string{}
	}

	if err := s.store.SaveDisplayPreferences(r.Context(), userID, client, prefID, req.CustomPrefs); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to save display preferences")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) broadcastUserData(r *http.Request, userID, itemID string, data *db.UserItemData) {
	var runtimeTicks int64
	if item, err := s.store.GetItem(r.Context(), itemID); err == nil {
		runtimeTicks = item.RuntimeTicks
	}
	dto := buildUserItemDataDto(itemID, data, runtimeTicks, nil)
	s.hub.BroadcastUserDataChanged(userID, dto)
}

func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

func parseFlexibleTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"20060102150405",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
