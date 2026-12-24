package jellyfin

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/qbisi/finlist/internal/db"
)

// AuthInfo holds parsed Jellyfin client and authentication fields from a request.
type AuthInfo struct {
	Client   string
	Device   string
	DeviceID string
	Version  string
	Token    string
}

type contextKey int

const (
	ctxKeyAuthInfo contextKey = iota
	ctxKeySession
	ctxKeyUser
)

func withAuthInfo(ctx context.Context, info AuthInfo) context.Context {
	return context.WithValue(ctx, ctxKeyAuthInfo, info)
}

func authInfoFromContext(ctx context.Context) AuthInfo {
	if v, ok := ctx.Value(ctxKeyAuthInfo).(AuthInfo); ok {
		return v
	}
	return AuthInfo{}
}

func withSession(ctx context.Context, sess *db.Session) context.Context {
	return context.WithValue(ctx, ctxKeySession, sess)
}

func sessionFromContext(ctx context.Context) *db.Session {
	if v, ok := ctx.Value(ctxKeySession).(*db.Session); ok {
		return v
	}
	return nil
}

func withUser(ctx context.Context, user *db.User) context.Context {
	return context.WithValue(ctx, ctxKeyUser, user)
}

func userFromContext(ctx context.Context) *db.User {
	if v, ok := ctx.Value(ctxKeyUser).(*db.User); ok {
		return v
	}
	return nil
}

// ParseAuth extracts Jellyfin client metadata and access token following the exact precedence:
// 1. Authorization: MediaBrowser ... (or Emby ...)
// 2. X-Emby-Authorization
// 3. X-Emby-Token
// 4. X-MediaBrowser-Token
// 5. Query param ApiKey / api_key
func ParseAuth(r *http.Request) AuthInfo {
	var info AuthInfo

	// 1. Authorization header
	if authHdr := strings.TrimSpace(r.Header.Get("Authorization")); authHdr != "" {
		parseMediaBrowserHeader(authHdr, &info)
	}

	// 2. X-Emby-Authorization header (fill any missing fields / token)
	if embyHdr := strings.TrimSpace(r.Header.Get("X-Emby-Authorization")); embyHdr != "" {
		var alt AuthInfo
		parseMediaBrowserHeader(embyHdr, &alt)
		mergeAuthInfo(&info, alt)
	}

	// 3. X-Emby-Token
	if info.Token == "" {
		if tok := strings.TrimSpace(r.Header.Get("X-Emby-Token")); tok != "" {
			info.Token = tok
		}
	}

	// 4. X-MediaBrowser-Token
	if info.Token == "" {
		if tok := strings.TrimSpace(r.Header.Get("X-MediaBrowser-Token")); tok != "" {
			info.Token = tok
		}
	}

	// 5. Query param ApiKey / api_key (case-insensitive)
	if info.Token == "" {
		if tok := queryParam(r, "ApiKey"); tok != "" {
			info.Token = tok
		} else if tok := queryParam(r, "api_key"); tok != "" {
			info.Token = tok
		}
	}

	// Also allow deviceId query parameter if not present in header (used by /socket & streams).
	if info.DeviceID == "" {
		if did := queryParam(r, "deviceId"); did != "" {
			info.DeviceID = did
		}
	}

	return info
}

func mergeAuthInfo(dst *AuthInfo, src AuthInfo) {
	if dst.Client == "" {
		dst.Client = src.Client
	}
	if dst.Device == "" {
		dst.Device = src.Device
	}
	if dst.DeviceID == "" {
		dst.DeviceID = src.DeviceID
	}
	if dst.Version == "" {
		dst.Version = src.Version
	}
	if dst.Token == "" {
		dst.Token = src.Token
	}
}

func parseMediaBrowserHeader(raw string, info *AuthInfo) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return
	}

	// Strip leading scheme ("MediaBrowser" or "Emby"), case-insensitive.
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "mediabrowser"):
		s = strings.TrimSpace(s[len("mediabrowser"):])
	case strings.HasPrefix(lower, "emby"):
		s = strings.TrimSpace(s[len("emby"):])
	default:
		// If it doesn't start with MediaBrowser/Emby, only parse if it contains key=value pairs.
		if !strings.Contains(s, "=") {
			return
		}
	}

	pairs := splitAuthPairs(s)
	for _, kv := range pairs {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(kv[:eq]))
		val := strings.TrimSpace(kv[eq+1:])
		val = unquoteAuthValue(val)
		if unescaped, err := url.QueryUnescape(val); err == nil && strings.Contains(val, "%") {
			val = unescaped
		}

		switch key {
		case "client":
			if info.Client == "" {
				info.Client = val
			}
		case "device":
			if info.Device == "" {
				info.Device = val
			}
		case "deviceid":
			if info.DeviceID == "" {
				info.DeviceID = val
			}
		case "version":
			if info.Version == "" {
				info.Version = val
			}
		case "token":
			if info.Token == "" {
				info.Token = val
			}
		}
	}
}

func splitAuthPairs(s string) []string {
	var parts []string
	var cur strings.Builder
	var quote byte

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(s) {
				cur.WriteByte(ch)
				i++
				cur.WriteByte(s[i])
				continue
			}
			if ch == quote {
				quote = 0
			}
			cur.WriteByte(ch)
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			cur.WriteByte(ch)
			continue
		}
		if ch == ',' {
			if part := strings.TrimSpace(cur.String()); part != "" {
				parts = append(parts, part)
			}
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	if part := strings.TrimSpace(cur.String()); part != "" {
		parts = append(parts, part)
	}
	return parts
}

func unquoteAuthValue(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			s = s[1 : len(s)-1]
			s = strings.ReplaceAll(s, `\"`, `"`)
			s = strings.ReplaceAll(s, `\'`, `'`)
		}
	}
	return s
}

// HashPassword hashes a plaintext password with bcrypt.
// If password is empty or already a bcrypt hash, it is returned unchanged.
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", nil
	}
	if isBcryptHash(password) {
		return password, nil
	}
	sum, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(sum), nil
}

// VerifyPassword compares a stored hash (bcrypt or plaintext) against a candidate password.
func VerifyPassword(storedHash, password string) bool {
	if storedHash == "" {
		return password == ""
	}
	if isBcryptHash(storedHash) {
		return bcrypt.CompareHashAndPassword([]byte(storedHash), []byte(password)) == nil
	}
	return subtle.ConstantTimeCompare([]byte(storedHash), []byte(password)) == 1
}

func isBcryptHash(s string) bool {
	return strings.HasPrefix(s, "$2a$") || strings.HasPrefix(s, "$2b$") || strings.HasPrefix(s, "$2y$")
}

func (s *Server) authenticateRequest(r *http.Request) (*db.Session, *db.User, AuthInfo, error) {
	info := ParseAuth(r)
	if info.Token == "" {
		return nil, nil, info, errors.New("missing access token")
	}
	sess, err := s.store.GetSession(r.Context(), info.Token)
	if err != nil {
		return nil, nil, info, err
	}
	user, err := s.store.GetUserByID(r.Context(), sess.UserID)
	if err != nil {
		return nil, nil, info, err
	}
	now := time.Now().UTC()
	if now.Sub(sess.LastActivity) > time.Minute {
		_ = s.store.TouchSession(r.Context(), sess.Token, now)
		sess.LastActivity = now
	}
	return sess, user, info, nil
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, user, info, err := s.authenticateRequest(r)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "Unauthorized")
			return
		}
		ctx := withAuthInfo(r.Context(), info)
		ctx = withSession(ctx, sess)
		ctx = withUser(ctx, user)
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		user := userFromContext(r.Context())
		if user == nil || !user.IsAdmin {
			writeError(w, http.StatusForbidden, "Administrator privileges required")
			return
		}
		next(w, r)
	})
}

// resolveUserID resolves the target user ID from route/query parameter or authenticated session.
func resolveUserID(r *http.Request, routeUserID string) string {
	if u := userFromContext(r.Context()); u != nil {
		// In single-user / personal mode, prefer authenticated user when parameter is empty.
		if routeUserID != "" {
			return db.NormalizeID(routeUserID)
		}
		if q := queryParam(r, "userId"); q != "" {
			return db.NormalizeID(q)
		}
		return db.NormalizeID(u.ID)
	}
	if routeUserID != "" {
		return db.NormalizeID(routeUserID)
	}
	return db.NormalizeID(queryParam(r, "userId"))
}
