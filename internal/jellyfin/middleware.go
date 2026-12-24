package jellyfin

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultCompatLogCapacity = 300

// CompatLogEntry represents a sanitized 4xx/5xx/unmatched HTTP request recorded
// for online client compatibility diagnostics.
type CompatLogEntry struct {
	Time       time.Time `json:"time"`
	Status     int       `json:"status"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Query      string    `json:"query"`
	Client     string    `json:"client"`
	Device     string    `json:"device"`
	RemoteAddr string    `json:"remote_addr"`
}

// CompatLogBuffer is a thread-safe fixed-capacity ring buffer of CompatLogEntry items.
type CompatLogBuffer struct {
	mu      sync.RWMutex
	entries []CompatLogEntry
	next    int
	count   int
}

// NewCompatLogBuffer allocates a ring buffer with the given capacity (defaults to 300).
func NewCompatLogBuffer(capacity int) *CompatLogBuffer {
	if capacity <= 0 {
		capacity = defaultCompatLogCapacity
	}
	return &CompatLogBuffer{
		entries: make([]CompatLogEntry, capacity),
	}
}

// Add appends an entry to the ring buffer, overwriting the oldest entry when full.
func (b *CompatLogBuffer) Add(entry CompatLogEntry) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.entries) == 0 {
		return
	}
	b.entries[b.next] = entry
	b.next = (b.next + 1) % len(b.entries)
	if b.count < len(b.entries) {
		b.count++
	}
}

// List returns matching entries ordered newest-first.
// statusFilter == 0 disables status filtering; statusFilter in [1..9] matches status class
// (e.g. 4 for 4xx, 5 for 5xx); statusFilter >= 100 matches exact HTTP status code.
func (b *CompatLogBuffer) List(statusFilter int, clientFilter string, limit int) []CompatLogEntry {
	if b == nil {
		return []CompatLogEntry{}
	}
	clientLower := strings.ToLower(strings.TrimSpace(clientFilter))

	b.mu.RLock()
	defer b.mu.RUnlock()

	if b.count == 0 || len(b.entries) == 0 {
		return []CompatLogEntry{}
	}
	maxOut := b.count
	if limit > 0 && limit < maxOut {
		maxOut = limit
	}

	out := make([]CompatLogEntry, 0, maxOut)
	n := len(b.entries)
	for i := 0; i < b.count; i++ {
		idx := (b.next - 1 - i + n) % n
		e := b.entries[idx]

		if statusFilter > 0 {
			if statusFilter < 10 {
				if e.Status/100 != statusFilter {
					continue
				}
			} else if e.Status != statusFilter {
				continue
			}
		}
		if clientLower != "" {
			if !strings.Contains(strings.ToLower(e.Client), clientLower) &&
				!strings.Contains(strings.ToLower(e.Device), clientLower) {
				continue
			}
		}
		out = append(out, e)
		if len(out) >= maxOut {
			break
		}
	}
	return out
}

// RecentCompatLogs returns recent sanitized 4xx/5xx HTTP compat entries from the server's ring buffer.
func (s *Server) RecentCompatLogs(statusFilter int, clientFilter string, limit int) []CompatLogEntry {
	if s == nil || s.compatLogs == nil {
		return []CompatLogEntry{}
	}
	return s.compatLogs.List(statusFilter, clientFilter, limit)
}

// statusRecorder captures the HTTP response status while preserving Flusher and Hijacker.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (sr *statusRecorder) WriteHeader(code int) {
	if !sr.wroteHeader {
		sr.status = code
		sr.wroteHeader = true
	}
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(b []byte) (int, error) {
	if !sr.wroteHeader {
		sr.status = http.StatusOK
		sr.wroteHeader = true
	}
	return sr.ResponseWriter.Write(b)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (sr *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := sr.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacker not supported")
	}
	return h.Hijack()
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" {
			origin = "*"
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		if origin != "*" {
			h.Add("Vary", "Origin")
		}
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Origin, Range, If-Range, X-Emby-Authorization, X-Emby-Token, X-MediaBrowser-Token, X-Application")
		h.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges, Content-Disposition, ETag")
		h.Set("Access-Control-Max-Age", "86400")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) compatLogMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origPath := r.URL.Path
		origRawQuery := r.URL.RawQuery
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		if rec.status >= 400 {
			auth := ParseAuth(r)
			sanitizedQuery := sanitizeQuery(origRawQuery)
			if s.compatLogs != nil {
				s.compatLogs.Add(CompatLogEntry{
					Time:       time.Now().UTC(),
					Status:     rec.status,
					Method:     r.Method,
					Path:       origPath,
					Query:      sanitizedQuery,
					Client:     auth.Client,
					Device:     auth.Device,
					RemoteAddr: r.RemoteAddr,
				})
			}
			if s.cfg.Server.LogHTTPCompat {
				s.logger.Warn("http compat error",
					"status", rec.status,
					"method", r.Method,
					"path", origPath,
					"query", sanitizedQuery,
					"client", auth.Client,
					"device", auth.Device,
					"device_id", auth.DeviceID,
					"version", auth.Version,
					"user_agent", r.UserAgent(),
					"remote_addr", r.RemoteAddr,
				)
			}
		}
	})
}

// sanitizeQuery redacts sensitive credentials from raw query strings before logging.
func sanitizeQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "<invalid-query>"
	}
	for k := range vals {
		lk := strings.ToLower(k)
		if lk == "api_key" || lk == "apikey" || lk == "token" ||
			lk == "x-emby-token" || lk == "x-mediabrowser-token" ||
			lk == "password" || lk == "pw" ||
			lk == "access_token" || lk == "refresh_token" ||
			lk == "code" || lk == "client_secret" {
			vals[k] = []string{"REDACTED"}
		}
	}
	return vals.Encode()
}

var apiRootSegments = map[string]struct{}{
	"system":             {},
	"branding":           {},
	"users":              {},
	"sessions":           {},
	"userviews":          {},
	"items":              {},
	"useritems":          {},
	"shows":              {},
	"movies":             {},
	"videos":             {},
	"genres":             {},
	"persons":            {},
	"search":             {},
	"mediasegments":      {},
	"userimage":          {},
	"userplayeditems":    {},
	"userfavoriteitems":  {},
	"displaypreferences": {},
	"library":            {},
	"socket":             {},
	"api":                {},
	"quickconnect":       {},
	"localization":       {},
	"emby":               {},
}

// canonicalizeAPIPath normalizes known Jellyfin API paths to lowercase for
// case-insensitive ServeMux matching while preserving case for parameter values
// like genre/person names and display preference IDs.
// Returns (canonicalPath, isAPI).
func canonicalizeAPIPath(p string) (string, bool) {
	if p == "" || p == "/" {
		return "/", false
	}
	trimmed := strings.TrimPrefix(p, "/")
	if trimmed == "" {
		return "/", false
	}
	segs := strings.Split(trimmed, "/")
	// Drop empty trailing segment (trailing slash) for API routes.
	if len(segs) > 1 && segs[len(segs)-1] == "" {
		segs = segs[:len(segs)-1]
	}

	firstLower := strings.ToLower(segs[0])
	if _, ok := apiRootSegments[firstLower]; !ok {
		return p, false
	}

	// Support optional legacy /emby/... prefix.
	if firstLower == "emby" && len(segs) > 1 {
		nextLower := strings.ToLower(segs[1])
		if _, ok := apiRootSegments[nextLower]; ok {
			segs = segs[1:]
		}
	}

	out := make([]string, len(segs))
	for i, seg := range segs {
		if i > 0 {
			prev := strings.ToLower(segs[i-1])
			if prev == "genres" || prev == "persons" || prev == "displaypreferences" {
				out[i] = seg
				continue
			}
		}
		out[i] = strings.ToLower(seg)
	}
	return "/" + strings.Join(out, "/"), true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"Error": msg})
}

// queryParam performs a case-insensitive lookup on URL query parameters.
func queryParam(r *http.Request, key string) string {
	q := r.URL.Query()
	if vals, ok := q[key]; ok && len(vals) > 0 {
		return strings.TrimSpace(vals[0])
	}
	for k, vals := range q {
		if strings.EqualFold(k, key) && len(vals) > 0 {
			return strings.TrimSpace(vals[0])
		}
	}
	return ""
}

// queryParamAll returns all values for a case-insensitive query key.
func queryParamAll(r *http.Request, key string) []string {
	q := r.URL.Query()
	var out []string
	for k, vals := range q {
		if strings.EqualFold(k, key) {
			for _, v := range vals {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
	}
	return out
}

// queryList splits comma- or pipe-delimited query values (plus repeated params).
func queryList(r *http.Request, key string) []string {
	rawVals := queryParamAll(r, key)
	if len(rawVals) == 0 {
		return nil
	}
	var out []string
	for _, raw := range rawVals {
		sep := ","
		if strings.Contains(raw, "|") {
			sep = "|"
		}
		for _, part := range strings.Split(raw, sep) {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func queryInt(r *http.Request, key string, def int) int {
	raw := queryParam(r, key)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

func queryOptionalInt(r *http.Request, key string) (int, bool) {
	raw := queryParam(r, key)
	if raw == "" {
		return 0, false
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return v, true
}

func queryBool(r *http.Request, key string) (bool, bool) {
	raw := queryParam(r, key)
	if raw == "" {
		return false, false
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, false
	}
	return v, true
}
