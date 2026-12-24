package jellyfin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/qbisi/finlist/internal/db"
	"github.com/qbisi/finlist/internal/vfs"
)

const maxVFSImageBytes = 25 << 20 // 25 MiB

// handlePlaybackInfo serves GET|POST /Items/{itemId}/PlaybackInfo.
// Always returns Pure Direct Play MediaSources (SupportsDirectPlay=true,
// SupportsDirectStream=true, SupportsTranscoding=false).
func (s *Server) handlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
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

	mf, err := s.store.GetMediaFile(r.Context(), item.ID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "Media file not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to load media file")
		return
	}

	subs, err := s.store.ListSubtitles(r.Context(), item.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load subtitles")
		return
	}

	ms := buildMediaSourceInfo(*item, mf, subs)
	writeJSON(w, http.StatusOK, PlaybackInfoResponse{
		MediaSources:  []MediaSourceInfo{ms},
		PlaySessionId: db.NewID(),
	})
}

// handleVideosDispatch routes all /Videos/... paths because Go's http.ServeMux
// does not allow mid-segment wildcards like stream.{container} or Stream.{format}.
// Supported patterns:
//   - GET|HEAD /Videos/{itemId}/stream
//   - GET|HEAD /Videos/{itemId}/stream.{container}
//   - GET|HEAD /Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/Stream.{format}
//   - GET|HEAD /Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/{startPositionTicks}/Stream.{format}
//   - GET|HEAD /Videos/{itemId}/Subtitles/{index}/Stream.{format}
func (s *Server) handleVideosDispatch(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.PathValue("rest"), "/")
	segs := strings.Split(rest, "/")

	// Case 1: /videos/{itemId}/stream or /videos/{itemId}/stream.{container}
	if len(segs) == 2 && (segs[1] == "stream" || strings.HasPrefix(segs[1], "stream.")) {
		s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
			s.handleVideoStream(w, r, segs[0], false)
		})(w, r)
		return
	}

	// Case 2: /videos/{itemId}/{mediaSourceId}/subtitles/{index}/stream.{format}
	if len(segs) == 5 && segs[2] == "subtitles" && strings.HasPrefix(segs[4], "stream.") {
		format := strings.TrimPrefix(segs[4], "stream.")
		s.handleSubtitleStream(w, r, segs[0], segs[3], format)
		return
	}

	// Case 3: /videos/{itemId}/{mediaSourceId}/subtitles/{index}/{startPositionTicks}/stream.{format}
	if len(segs) == 6 && segs[2] == "subtitles" && strings.HasPrefix(segs[5], "stream.") {
		format := strings.TrimPrefix(segs[5], "stream.")
		s.handleSubtitleStream(w, r, segs[0], segs[3], format)
		return
	}

	// Case 4: /videos/{itemId}/subtitles/{index}/stream.{format}
	if len(segs) == 4 && segs[1] == "subtitles" && strings.HasPrefix(segs[3], "stream.") {
		format := strings.TrimPrefix(segs[3], "stream.")
		s.handleSubtitleStream(w, r, segs[0], segs[2], format)
		return
	}

	writeError(w, http.StatusNotFound, "Not found")
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	itemID := r.PathValue("itemId")
	s.handleVideoStream(w, r, itemID, true)
}

func (s *Server) handleVideoStream(w http.ResponseWriter, r *http.Request, itemID string, asAttachment bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if s.vfs == nil {
		writeError(w, http.StatusServiceUnavailable, "VFS unavailable")
		return
	}

	normID := db.NormalizeID(itemID)
	mf, err := s.store.GetMediaFile(r.Context(), normID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "Media file not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to load media file")
		return
	}

	link, err := s.vfs.Link(r.Context(), mf.VFSPath)
	if err != nil {
		if vfs.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "Media file not found in storage")
			return
		}
		writeError(w, http.StatusBadGateway, "Failed to resolve media link")
		return
	}

	// Direct 302 redirect for non-proxied remote links (e.g. OneDrive downloadUrl).
	if !link.MustProxy && link.LocalPath == "" && link.URL != "" {
		vfs.RedirectLink(w, r, link)
		return
	}

	if asAttachment {
		filename := path.Base(mf.VFSPath)
		if filename == "" || filename == "/" || filename == "." {
			filename = normID + "." + mf.Container
		}
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	}

	if err := vfs.ServeLink(w, r, link); err != nil {
		if vfs.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "Media file not found")
			return
		}
		// Only log if headers may already have been streamed.
		s.logger.Warn("stream proxy error", "item_id", normID, "error", err)
	}
}

// ---------------------------------------------------------------------------
// Images (Unauthenticated GET / HEAD)
// ---------------------------------------------------------------------------

func (s *Server) handleItemImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if s.images == nil {
		writeError(w, http.StatusNotFound, "Image cache unavailable")
		return
	}

	itemID := db.NormalizeID(r.PathValue("itemId"))
	imageType := r.PathValue("imageType")
	imageIndex := 0
	if idxStr := r.PathValue("imageIndex"); idxStr != "" {
		parsed, err := strconv.Atoi(idxStr)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, "Invalid image index")
			return
		}
		imageIndex = parsed
	}

	img, err := s.store.GetImage(r.Context(), itemID, imageType, imageIndex)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			// Check if itemID refers to a Person with an image.
			if strings.EqualFold(imageType, "Primary") && imageIndex == 0 {
				if personImg, ok := s.findPersonImage(r.Context(), itemID); ok {
					s.serveCachedImage(w, r, personImg)
					return
				}
			}
			writeError(w, http.StatusNotFound, "Image not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to lookup image")
		return
	}

	s.serveCachedImage(w, r, *img)
}

func (s *Server) findPersonImage(ctx context.Context, personID string) (db.Image, bool) {
	people, err := s.store.ListPeople(ctx, "", "", 0)
	if err != nil {
		return db.Image{}, false
	}
	for _, p := range people {
		if db.NormalizeID(p.ID) != personID {
			continue
		}
		if p.LocalImage == "" && p.ImageURL == "" {
			return db.Image{}, false
		}
		tag := db.DeterministicID("personimg", personID+":"+p.ImageURL+":"+p.LocalImage)[:16]
		return db.Image{
			ItemID:     personID,
			ImageType:  "Primary",
			ImageIndex: 0,
			Tag:        tag,
			SourceType: "tmdb",
			SourceRef:  p.ImageURL,
			LocalPath:  p.LocalImage,
		}, true
	}
	return db.Image{}, false
}

func (s *Server) serveCachedImage(w http.ResponseWriter, r *http.Request, img db.Image) {
	maxWidth := queryInt(r, "maxWidth", 0)
	if maxWidth <= 0 {
		maxWidth = queryInt(r, "fillWidth", 0)
	}
	if maxWidth <= 0 {
		maxWidth = queryInt(r, "width", 0)
	}
	maxHeight := queryInt(r, "maxHeight", 0)
	if maxHeight <= 0 {
		maxHeight = queryInt(r, "fillHeight", 0)
	}
	if maxHeight <= 0 {
		maxHeight = queryInt(r, "height", 0)
	}
	quality := queryInt(r, "quality", 0)
	format := queryParam(r, "format")

	etag := fmt.Sprintf(`"%s-%dx%d-q%d-%s"`, img.Tag, maxWidth, maxHeight, quality, strings.ToLower(format))
	if r.Header.Get("If-None-Match") == etag {
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
		w.WriteHeader(http.StatusNotModified)
		return
	}

	localPath, err := s.images.EnsureLocal(r.Context(), img, s.fetchVFSBytes)
	if err != nil {
		if vfs.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "Image source not found")
			return
		}
		writeError(w, http.StatusBadGateway, "Failed to fetch image")
		return
	}

	data, contentType, err := s.images.ServeResized(r.Context(), localPath, maxWidth, maxHeight, quality, format)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to process image")
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(data)
}

func (s *Server) fetchVFSBytes(ctx context.Context, vfsPath string) ([]byte, error) {
	if s.vfs == nil {
		return nil, errors.New("vfs unavailable")
	}
	link, err := s.vfs.Link(ctx, vfsPath)
	if err != nil {
		return nil, err
	}
	rc, err := vfs.OpenRange(ctx, link, 0, -1)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	data, err := io.ReadAll(io.LimitReader(rc, maxVFSImageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxVFSImageBytes {
		return nil, fmt.Errorf("image %s exceeds size limit", vfsPath)
	}
	return data, nil
}

func (s *Server) handleUserImage(w http.ResponseWriter, r *http.Request) {
	// No custom user avatar images are stored; Jellyfin returns 404 when absent.
	writeError(w, http.StatusNotFound, "User image not found")
}
