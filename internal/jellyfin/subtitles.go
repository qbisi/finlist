package jellyfin

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/qbisi/finlist/internal/db"
	"github.com/qbisi/finlist/internal/vfs"
)

const maxSubtitleBytes = 16 << 20 // 16 MiB safety cap

var (
	srtTimeFullRe  = regexp.MustCompile(`(\d{1,2}:\d{2}:\d{2}),(\d{1,3})`)
	srtTimeShortRe = regexp.MustCompile(`(\d{1,2}:\d{2}),(\d{1,3})`)
)

// ConvertSRTToVTT converts SubRip (.srt) bytes into valid WebVTT bytes on the fly.
func ConvertSRTToVTT(src []byte) []byte {
	// Strip UTF-8 BOM if present.
	src = bytes.TrimPrefix(src, []byte{0xEF, 0xBB, 0xBF})

	// Normalize CRLF / CR line endings to LF.
	text := strings.ReplaceAll(string(src), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	trimmed := strings.TrimLeft(text, " \t\n")
	if strings.HasPrefix(trimmed, "WEBVTT") {
		return []byte(trimmed)
	}

	lines := strings.Split(text, "\n")
	var out strings.Builder
	out.Grow(len(text) + 16)
	out.WriteString("WEBVTT\n\n")

	for i, line := range lines {
		if strings.Contains(line, "-->") {
			line = srtTimeFullRe.ReplaceAllString(line, "$1.$2")
			line = srtTimeShortRe.ReplaceAllString(line, "$1.$2")
		}
		out.WriteString(line)
		if i < len(lines)-1 {
			out.WriteByte('\n')
		}
	}
	return []byte(out.String())
}

// handleSubtitleStream serves external subtitles for:
//   - GET /Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/Stream.{format}
//   - GET /Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/{startPositionTicks}/Stream.{format}
//
// Unauthenticated GET/HEAD (standard Jellyfin behavior for <track> and subtitle fetchers).
func (s *Server) handleSubtitleStream(w http.ResponseWriter, r *http.Request, itemID, indexStr, requestedFormat string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	idx, err := strconv.Atoi(indexStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid subtitle stream index")
		return
	}

	normID := db.NormalizeID(itemID)
	subs, err := s.store.ListSubtitles(r.Context(), normID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to list subtitles")
		return
	}
	if len(subs) == 0 {
		writeError(w, http.StatusNotFound, "Subtitle not found")
		return
	}

	mf, err := s.store.GetMediaFile(r.Context(), normID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, "Failed to load media file")
		return
	}

	resolved := resolveExternalSubtitles(mf, subs)
	var target *resolvedExternalSubtitle
	for i := range resolved {
		if resolved[i].effectiveIndex == idx {
			target = &resolved[i]
			break
		}
	}
	// Fallback: match raw stored StreamIndex if caller passed DB index directly.
	if target == nil {
		for i := range resolved {
			if resolved[i].sub.StreamIndex == idx {
				target = &resolved[i]
				break
			}
		}
	}
	if target == nil {
		writeError(w, http.StatusNotFound, "Subtitle stream not found")
		return
	}

	if s.vfs == nil {
		writeError(w, http.StatusServiceUnavailable, "VFS unavailable")
		return
	}
	link, err := s.vfs.Link(r.Context(), target.sub.VFSPath)
	if err != nil {
		if vfs.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "Subtitle file not found")
			return
		}
		writeError(w, http.StatusBadGateway, "Failed to resolve subtitle link")
		return
	}

	rc, err := vfs.OpenRange(r.Context(), link, 0, -1)
	if err != nil {
		if vfs.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "Subtitle file not found")
			return
		}
		writeError(w, http.StatusBadGateway, "Failed to read subtitle file")
		return
	}
	defer rc.Close()

	raw, err := io.ReadAll(io.LimitReader(rc, maxSubtitleBytes+1))
	if err != nil {
		writeError(w, http.StatusBadGateway, "Failed to read subtitle content")
		return
	}
	if len(raw) > maxSubtitleBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "Subtitle file too large")
		return
	}

	reqFmt := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(requestedFormat), "."))
	srcFmt := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(target.sub.Format), "."))

	var out []byte
	var contentType string
	switch reqFmt {
	case "vtt", "webvtt":
		if srcFmt == "srt" || !bytes.HasPrefix(bytes.TrimLeft(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}), " \t\r\n"), []byte("WEBVTT")) {
			out = ConvertSRTToVTT(raw)
		} else {
			out = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		}
		contentType = "text/vtt; charset=utf-8"
	case "ass", "ssa":
		out = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		contentType = "text/x-ssa; charset=utf-8"
	case "srt":
		out = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
		contentType = "application/x-subrip; charset=utf-8"
	default:
		out = raw
		contentType = "text/plain; charset=utf-8"
	}

	if target.sub.Fingerprint != "" {
		etag := `"` + target.sub.Fingerprint + "-" + reqFmt + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(out)
}
