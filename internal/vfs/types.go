package vfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"strings"
	"time"
)

var (
	// ErrNotFound indicates the requested VFS path does not exist.
	ErrNotFound = fmt.Errorf("vfs: %w", os.ErrNotExist)
	// ErrNotDir indicates a directory operation was attempted on a non-directory.
	ErrNotDir = errors.New("vfs: not a directory")
	// ErrNotFile indicates a file operation was attempted on a directory.
	ErrNotFile = errors.New("vfs: not a file")
	// ErrInvalidPath indicates a malformed or unsafe VFS path.
	ErrInvalidPath = errors.New("vfs: invalid path")
	// ErrNoMount indicates no mount matches the requested path.
	ErrNoMount = errors.New("vfs: no mount for path")
)

// IsNotFound reports whether err represents a missing VFS object.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, os.ErrNotExist)
}

// Obj represents a file or directory entry in the virtual filesystem.
type Obj struct {
	ID       string
	Name     string
	Path     string
	Size     int64
	ModTime  time.Time
	IsDir    bool
	ETag     string
	MimeType string
}

// Fingerprint returns a deterministic content fingerprint computed from
// Path, Size, ModTime, and ETag for incremental scanning.
func (o Obj) Fingerprint() string {
	var modNano int64
	if !o.ModTime.IsZero() {
		modNano = o.ModTime.UTC().UnixNano()
	}
	raw := fmt.Sprintf("%s|%d|%d|%s", o.Path, o.Size, modNano, o.ETag)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// Link describes how to fetch or stream a file from a driver.
type Link struct {
	URL         string
	Headers     http.Header
	MustProxy   bool
	ExpiresAt   time.Time
	Size        int64
	ContentType string
	LocalPath   string
}

// Clone returns a deep copy of Link so callers cannot mutate cached headers.
func (l *Link) Clone() *Link {
	if l == nil {
		return nil
	}
	cp := *l
	if l.Headers != nil {
		cp.Headers = l.Headers.Clone()
	}
	return &cp
}

// IsExpired reports whether the link has passed its expiration time.
func (l *Link) IsExpired(now time.Time) bool {
	if l == nil || l.ExpiresAt.IsZero() {
		return false
	}
	return !now.Before(l.ExpiresAt)
}

// Driver is the strictly read-only storage backend contract implemented by all VFS drivers.
type Driver interface {
	Name() string
	Type() string
	List(ctx context.Context, relPath string) ([]Obj, error)
	Get(ctx context.Context, relPath string) (Obj, error)
	Link(ctx context.Context, obj Obj) (*Link, error)
}

// TokenStore decouples OAuth token persistence (e.g. SQLite oauth_tokens table) from VFS drivers.
type TokenStore interface {
	LoadOAuthToken(ctx context.Context, mountName, seedHash string) (refreshToken, accessToken string, expiresAt time.Time, ok bool, err error)
	SaveOAuthToken(ctx context.Context, mountName, seedHash, refreshToken, accessToken string, expiresAt time.Time) error
}

// SeedHash returns a stable SHA-256 hex digest of an initial refresh token seed.
func SeedHash(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

// CleanPath normalizes a VFS path into a canonical POSIX path starting with "/".
func CleanPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

// joinVFSPath joins a mount path and a driver-relative path cleanly.
func joinVFSPath(mountPath, relPath string) string {
	mountPath = CleanPath(mountPath)
	relPath = CleanPath(relPath)
	if mountPath == "/" {
		return relPath
	}
	if relPath == "/" {
		return mountPath
	}
	return path.Clean(mountPath + relPath)
}
