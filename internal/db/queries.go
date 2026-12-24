package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ErrNotFound is returned when a requested record does not exist.
var ErrNotFound = sql.ErrNoRows

// ErrConfigLibraryReadOnly is returned when attempting to modify or delete a
// read-only library managed by config.yaml (source = 'config').
var ErrConfigLibraryReadOnly = errors.New("config-managed library is read-only")

// fixedRFC3339UTC formats timestamps in fixed-width UTC RFC3339Nano so SQLite
// lexicographical ordering matches chronological ordering exactly.
const fixedRFC3339UTC = "2006-01-02T15:04:05.000000000Z"

// ItemFilters holds distinct filter facets for Jellyfin /Items/Filters.
type ItemFilters struct {
	Genres          []string
	OfficialRatings []string
	Years           []int
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(fixedRFC3339UTC)
}

func parseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func clampScanConcurrency(n int) int {
	if n <= 0 {
		return 2
	}
	if n > 8 {
		return 8
	}
	return n
}

func normalizeVFSPath(p string) string {
	p = strings.TrimSpace(p)
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
		if p == "" {
			return "/"
		}
	}
	return p
}

func cleanVFSPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, raw := range paths {
		p := normalizeVFSPath(raw)
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// NormalizeLockedFields trims, lowercases, deduplicates, and sorts locked field names.
func NormalizeLockedFields(fields []string) []string {
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, raw := range fields {
		f := strings.ToLower(strings.TrimSpace(raw))
		if f == "" {
			continue
		}
		if _, dup := seen[f]; dup {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

func formatLockedFields(fields []string) string {
	return strings.Join(NormalizeLockedFields(fields), ",")
}

func parseLockedFields(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	return NormalizeLockedFields(strings.Split(raw, ","))
}

// ---------------------------------------------------------------------------
// Users & Sessions
// ---------------------------------------------------------------------------

// EnsureUser creates a user with a deterministic ID if absent, or updates its
// password hash (when non-empty) and admin flag if already present.
func (s *Store) EnsureUser(ctx context.Context, username, passwordHash string, isAdmin bool) (*User, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, errors.New("username must not be empty")
	}

	existing, err := s.GetUserByName(ctx, username)
	if err == nil {
		newHash := existing.PasswordHash
		if passwordHash != "" {
			newHash = passwordHash
		}
		if _, err := s.db.ExecContext(ctx,
			`UPDATE users SET password_hash = ?, is_admin = ? WHERE id = ?`,
			newHash, boolToInt(isAdmin), existing.ID,
		); err != nil {
			return nil, fmt.Errorf("update user %q: %w", username, err)
		}
		existing.PasswordHash = newHash
		existing.IsAdmin = isAdmin
		return existing, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	now := time.Now().UTC()
	u := User{
		ID:           DeterministicID("user", strings.ToLower(username)),
		Name:         username,
		PasswordHash: passwordHash,
		IsAdmin:      isAdmin,
		CreatedAt:    now,
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO users(id, name, password_hash, is_admin, created_at) VALUES(?, ?, ?, ?, ?)`,
		u.ID, u.Name, u.PasswordHash, boolToInt(u.IsAdmin), formatTime(u.CreatedAt),
	); err != nil {
		return nil, fmt.Errorf("insert user %q: %w", username, err)
	}
	return &u, nil
}

// GetUserByName fetches a user by username (case-insensitive).
func (s *Store) GetUserByName(ctx context.Context, username string) (*User, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, password_hash, is_admin, created_at FROM users WHERE LOWER(name) = LOWER(?)`,
		strings.TrimSpace(username),
	)
	return scanUser(row)
}

// GetUserByID fetches a user by normalized 32-hex ID.
func (s *Store) GetUserByID(ctx context.Context, id string) (*User, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, password_hash, is_admin, created_at FROM users WHERE id = ?`,
		NormalizeID(id),
	)
	return scanUser(row)
}

// ListUsers returns all users ordered by creation time.
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, password_hash, is_admin, created_at FROM users ORDER BY created_at ASC, name COLLATE NOCASE ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()

	users := make([]User, 0)
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, *u)
	}
	return users, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanUser(sc rowScanner) (*User, error) {
	var u User
	var isAdmin int
	var createdAt string
	if err := sc.Scan(&u.ID, &u.Name, &u.PasswordHash, &isAdmin, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.IsAdmin = isAdmin != 0
	u.CreatedAt = parseTime(createdAt)
	return &u, nil
}

// CreateSession creates or updates an authentication session.
func (s *Store) CreateSession(ctx context.Context, sess Session) (*Session, error) {
	now := time.Now().UTC()
	if sess.Token == "" {
		sess.Token = NewID()
	}
	sess.UserID = NormalizeID(sess.UserID)
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.LastActivity.IsZero() {
		sess.LastActivity = now
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions(token, user_id, device_id, device_name, client_name, client_version, last_activity, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(token) DO UPDATE SET
			user_id=excluded.user_id,
			device_id=excluded.device_id,
			device_name=excluded.device_name,
			client_name=excluded.client_name,
			client_version=excluded.client_version,
			last_activity=excluded.last_activity`,
		sess.Token, sess.UserID, sess.DeviceID, sess.DeviceName, sess.ClientName, sess.ClientVersion,
		formatTime(sess.LastActivity), formatTime(sess.CreatedAt),
	)
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}
	return &sess, nil
}

// GetSession retrieves a session by its access token.
func (s *Store) GetSession(ctx context.Context, token string) (*Session, error) {
	var sess Session
	var lastAct, createdAt string
	err := s.db.QueryRowContext(ctx,
		`SELECT token, user_id, device_id, device_name, client_name, client_version, last_activity, created_at
		 FROM sessions WHERE token = ?`,
		token,
	).Scan(&sess.Token, &sess.UserID, &sess.DeviceID, &sess.DeviceName, &sess.ClientName, &sess.ClientVersion, &lastAct, &createdAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	sess.LastActivity = parseTime(lastAct)
	sess.CreatedAt = parseTime(createdAt)
	return &sess, nil
}

// TouchSession updates the last_activity timestamp of a session.
func (s *Store) TouchSession(ctx context.Context, token string, at time.Time) error {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_activity = ? WHERE token = ?`, formatTime(at), token)
	return err
}

// DeleteSession removes a session by token.
func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token = ?`, token)
	return err
}

// ListSessions returns all active sessions ordered by most recent activity.
func (s *Store) ListSessions(ctx context.Context) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT token, user_id, device_id, device_name, client_name, client_version, last_activity, created_at
		FROM sessions
		ORDER BY last_activity DESC, created_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()

	out := make([]Session, 0)
	for rows.Next() {
		var sess Session
		var lastAct, createdAt string
		if err := rows.Scan(
			&sess.Token, &sess.UserID, &sess.DeviceID, &sess.DeviceName,
			&sess.ClientName, &sess.ClientVersion, &lastAct, &createdAt,
		); err != nil {
			return nil, err
		}
		sess.LastActivity = parseTime(lastAct)
		sess.CreatedAt = parseTime(createdAt)
		out = append(out, sess)
	}
	return out, rows.Err()
}

// DeleteSessionByPrefix deletes a session only if prefix is at least 8 characters
// and uniquely matches exactly one session token.
func (s *Store) DeleteSessionByPrefix(ctx context.Context, prefix string) (bool, error) {
	prefix = strings.TrimSpace(prefix)
	if len(prefix) < 8 {
		return false, errors.New("session token prefix must be at least 8 characters")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin delete session by prefix tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT token FROM sessions WHERE token LIKE ? ESCAPE '\' LIMIT 2`,
		escapeLike(prefix)+"%",
	)
	if err != nil {
		return false, fmt.Errorf("match session prefix: %w", err)
	}
	var matches []string
	for rows.Next() {
		var tok string
		if err := rows.Scan(&tok); err != nil {
			_ = rows.Close()
			return false, err
		}
		matches = append(matches, tok)
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if err := rows.Err(); err != nil {
		return false, err
	}

	if len(matches) == 0 {
		return false, nil
	}
	if len(matches) > 1 {
		return false, errors.New("session token prefix is ambiguous")
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE token = ?`, matches[0])
	if err != nil {
		return false, fmt.Errorf("delete session by prefix: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return affected > 0, nil
}

// ---------------------------------------------------------------------------
// OAuth Token Rotation Store
// ---------------------------------------------------------------------------

// LoadOAuthToken loads the persisted OAuth token for mountName.
//   - When seedHash == "" (no static refresh_token in config), any persisted row
//     for mountName is returned directly regardless of stored seed_hash.
//   - When seedHash != "", the row is returned if stored seed_hash matches
//     seedHash OR if stored seed_hash == "" (interactive re-authorization via
//     the admin API takes precedence over a static config seed). Otherwise
//     ErrNotFound is returned so a changed bootstrap token overrides stale DB state.
func (s *Store) LoadOAuthToken(ctx context.Context, mountName, seedHash string) (*OAuthToken, error) {
	var tok OAuthToken
	var expiresAt, updatedAt string
	err := s.db.QueryRowContext(ctx,
		`SELECT mount_name, seed_hash, refresh_token, access_token, expires_at, updated_at
		 FROM oauth_tokens WHERE mount_name = ?`,
		mountName,
	).Scan(&tok.MountName, &tok.SeedHash, &tok.RefreshToken, &tok.AccessToken, &expiresAt, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if seedHash != "" && tok.SeedHash != "" && tok.SeedHash != seedHash {
		return nil, ErrNotFound
	}
	tok.ExpiresAt = parseTime(expiresAt)
	tok.UpdatedAt = parseTime(updatedAt)
	return &tok, nil
}

// SaveOAuthToken atomically persists a rotated OAuth token pair for a mount.
func (s *Store) SaveOAuthToken(ctx context.Context, tok OAuthToken) error {
	if tok.MountName == "" {
		return errors.New("mount_name must not be empty")
	}
	if tok.UpdatedAt.IsZero() {
		tok.UpdatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO oauth_tokens(mount_name, seed_hash, refresh_token, access_token, expires_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(mount_name) DO UPDATE SET
			seed_hash=excluded.seed_hash,
			refresh_token=excluded.refresh_token,
			access_token=excluded.access_token,
			expires_at=excluded.expires_at,
			updated_at=excluded.updated_at`,
		tok.MountName, tok.SeedHash, tok.RefreshToken, tok.AccessToken,
		formatTime(tok.ExpiresAt), formatTime(tok.UpdatedAt),
	)
	return err
}

// ---------------------------------------------------------------------------
// Libraries
// ---------------------------------------------------------------------------

// SyncLibraries upserts configured libraries (tagged with source='config') with
// deterministic IDs derived from library name when ID is empty, preserving
// existing items and user data for retained libraries while pruning ONLY
// source='config' libraries removed from configuration. Panel-managed libraries
// (source='panel') are NEVER deleted or overwritten.
func (s *Store) SyncLibraries(ctx context.Context, configLibs []Library) ([]Library, error) {
	type preparedLib struct {
		lib       Library
		pathsJSON string
	}

	now := time.Now().UTC()
	prepared := make([]preparedLib, 0, len(configLibs))
	keepIDs := make([]string, 0, len(configLibs))
	seenIDs := make(map[string]struct{}, len(configLibs))

	for _, lib := range configLibs {
		lib.Name = strings.TrimSpace(lib.Name)
		if lib.Name == "" {
			return nil, errors.New("library name must not be empty")
		}
		if lib.ID == "" {
			lib.ID = DeterministicID("library", lib.Name)
		} else {
			lib.ID = NormalizeID(lib.ID)
		}
		lib.Source = LibrarySourceConfig
		lib.ScanConcurrency = clampScanConcurrency(lib.ScanConcurrency)
		if lib.VFSPaths == nil {
			lib.VFSPaths = []string{}
		}
		pathsJSON, err := json.Marshal(lib.VFSPaths)
		if err != nil {
			return nil, fmt.Errorf("marshal library paths: %w", err)
		}
		if lib.CreatedAt.IsZero() {
			lib.CreatedAt = now
		}
		prepared = append(prepared, preparedLib{lib: lib, pathsJSON: string(pathsJSON)})
		if _, dup := seenIDs[lib.ID]; !dup {
			seenIDs[lib.ID] = struct{}{}
			keepIDs = append(keepIDs, lib.ID)
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin sync libraries tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if len(keepIDs) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM libraries WHERE source = ?`, LibrarySourceConfig); err != nil {
			return nil, fmt.Errorf("prune removed config libraries: %w", err)
		}
	} else {
		args := make([]any, 0, len(keepIDs)+1)
		args = append(args, LibrarySourceConfig)
		for _, id := range keepIDs {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`DELETE FROM libraries WHERE source = ? AND id NOT IN (%s)`, placeholders(len(keepIDs))),
			args...,
		); err != nil {
			return nil, fmt.Errorf("prune removed config libraries: %w", err)
		}
	}

	out := make([]Library, 0, len(prepared))
	for _, p := range prepared {
		lib := p.lib

		// Never overwrite an existing panel-managed library with the same ID or name.
		var existingSource string
		err := tx.QueryRowContext(ctx,
			`SELECT source FROM libraries WHERE id = ? OR name = ? LIMIT 1`,
			lib.ID, lib.Name,
		).Scan(&existingSource)
		if err == nil && existingSource == LibrarySourcePanel {
			continue
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("check existing library %q: %w", lib.Name, err)
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO libraries(id, name, collection_type, vfs_paths_json, source, scan_concurrency, created_at)
			VALUES(?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				name=excluded.name,
				collection_type=excluded.collection_type,
				vfs_paths_json=excluded.vfs_paths_json,
				source=excluded.source,
				scan_concurrency=excluded.scan_concurrency
			WHERE libraries.source = 'config'`,
			lib.ID, lib.Name, lib.CollectionType, p.pathsJSON, LibrarySourceConfig, lib.ScanConcurrency, formatTime(lib.CreatedAt),
		); err != nil {
			return nil, fmt.Errorf("upsert library %q: %w", lib.Name, err)
		}

		var persistedCreated string
		if err := tx.QueryRowContext(ctx, `SELECT created_at FROM libraries WHERE id = ?`, lib.ID).Scan(&persistedCreated); err != nil {
			return nil, err
		}
		lib.CreatedAt = parseTime(persistedCreated)
		out = append(out, lib)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit sync libraries: %w", err)
	}
	return out, nil
}

// CreateLibrary creates a new panel-managed library (source='panel').
func (s *Store) CreateLibrary(ctx context.Context, lib Library) (*Library, error) {
	lib.Name = strings.TrimSpace(lib.Name)
	if lib.Name == "" {
		return nil, errors.New("library name must not be empty")
	}
	lib.CollectionType = strings.ToLower(strings.TrimSpace(lib.CollectionType))
	if lib.CollectionType != "movies" && lib.CollectionType != "tvshows" {
		return nil, fmt.Errorf("invalid collection_type %q: must be movies or tvshows", lib.CollectionType)
	}
	lib.Source = LibrarySourcePanel
	lib.ScanConcurrency = clampScanConcurrency(lib.ScanConcurrency)
	lib.VFSPaths = cleanVFSPaths(lib.VFSPaths)
	if lib.ID == "" {
		lib.ID = NewID()
	} else {
		lib.ID = NormalizeID(lib.ID)
	}
	if lib.CreatedAt.IsZero() {
		lib.CreatedAt = time.Now().UTC()
	}

	pathsJSON, err := json.Marshal(lib.VFSPaths)
	if err != nil {
		return nil, fmt.Errorf("marshal library paths: %w", err)
	}

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO libraries(id, name, collection_type, vfs_paths_json, source, scan_concurrency, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)`,
		lib.ID, lib.Name, lib.CollectionType, string(pathsJSON), lib.Source, lib.ScanConcurrency, formatTime(lib.CreatedAt),
	); err != nil {
		return nil, fmt.Errorf("create library %q: %w", lib.Name, err)
	}
	return &lib, nil
}

// UpdateLibrary updates a panel-managed library's name, VFS paths, and scan concurrency.
// Config-managed libraries cannot be edited (returns ErrConfigLibraryReadOnly), and
// collection_type is immutable.
func (s *Store) UpdateLibrary(ctx context.Context, id, name string, vfsPaths []string, scanConcurrency int) (*Library, error) {
	existing, err := s.GetLibrary(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing.Source != LibrarySourcePanel {
		return nil, ErrConfigLibraryReadOnly
	}

	if name != "" {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return nil, errors.New("library name must not be empty")
		}
		existing.Name = trimmed
	}
	if vfsPaths != nil {
		existing.VFSPaths = cleanVFSPaths(vfsPaths)
	}
	if scanConcurrency > 0 {
		existing.ScanConcurrency = clampScanConcurrency(scanConcurrency)
	}

	pathsJSON, err := json.Marshal(existing.VFSPaths)
	if err != nil {
		return nil, fmt.Errorf("marshal library paths: %w", err)
	}

	if _, err := s.db.ExecContext(ctx, `
		UPDATE libraries
		SET name = ?, vfs_paths_json = ?, scan_concurrency = ?
		WHERE id = ? AND source = ?`,
		existing.Name, string(pathsJSON), existing.ScanConcurrency, existing.ID, LibrarySourcePanel,
	); err != nil {
		return nil, fmt.Errorf("update library %s: %w", existing.ID, err)
	}
	return existing, nil
}

// DeleteLibrary deletes a panel-managed library and cascades to its items.
// Returns ErrConfigLibraryReadOnly when attempting to delete a config-managed library.
func (s *Store) DeleteLibrary(ctx context.Context, id string) error {
	existing, err := s.GetLibrary(ctx, id)
	if err != nil {
		return err
	}
	if existing.Source != LibrarySourcePanel {
		return ErrConfigLibraryReadOnly
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete library tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM scan_errors WHERE library_id = ?`, existing.ID); err != nil {
		return fmt.Errorf("delete library scan errors: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM libraries WHERE id = ? AND source = ?`, existing.ID, LibrarySourcePanel); err != nil {
		return fmt.Errorf("delete library %s: %w", existing.ID, err)
	}
	return tx.Commit()
}

// ListLibraries returns all libraries ordered by creation time and name.
func (s *Store) ListLibraries(ctx context.Context) ([]Library, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, collection_type, vfs_paths_json, source, scan_concurrency, created_at
		 FROM libraries ORDER BY created_at ASC, name COLLATE NOCASE ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list libraries: %w", err)
	}
	defer rows.Close()

	libs := make([]Library, 0)
	for rows.Next() {
		lib, err := scanLibrary(rows)
		if err != nil {
			return nil, err
		}
		libs = append(libs, *lib)
	}
	return libs, rows.Err()
}

// GetLibrary retrieves a single library by normalized ID.
func (s *Store) GetLibrary(ctx context.Context, id string) (*Library, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, collection_type, vfs_paths_json, source, scan_concurrency, created_at FROM libraries WHERE id = ?`,
		NormalizeID(id),
	)
	return scanLibrary(row)
}

func scanLibrary(sc rowScanner) (*Library, error) {
	var lib Library
	var pathsJSON, createdAt string
	if err := sc.Scan(&lib.ID, &lib.Name, &lib.CollectionType, &pathsJSON, &lib.Source, &lib.ScanConcurrency, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if err := json.Unmarshal([]byte(pathsJSON), &lib.VFSPaths); err != nil {
		return nil, fmt.Errorf("unmarshal vfs_paths_json for library %s: %w", lib.ID, err)
	}
	if lib.VFSPaths == nil {
		lib.VFSPaths = []string{}
	}
	if lib.Source == "" {
		lib.Source = LibrarySourceConfig
	}
	lib.ScanConcurrency = clampScanConcurrency(lib.ScanConcurrency)
	lib.CreatedAt = parseTime(createdAt)
	return &lib, nil
}

// ---------------------------------------------------------------------------
// Items & MediaFiles
// ---------------------------------------------------------------------------

const itemSelectCols = `
	i.id, i.library_id, i.parent_id, i.series_id, i.season_id, i.type,
	i.name, i.original_title, i.sort_name, i.overview, i.year, i.premiere_date,
	i.season_number, i.episode_number, i.community_rating, i.official_rating,
	i.tmdb_id, i.imdb_id, i.nfo_hash, i.runtime_ticks, i.vfs_dir,
	i.locked_fields, i.metadata_source,
	i.date_created, i.updated_at`

func scanItem(sc rowScanner) (*Item, error) {
	var it Item
	var lockedRaw, dateCreated, updatedAt string
	if err := sc.Scan(
		&it.ID, &it.LibraryID, &it.ParentID, &it.SeriesID, &it.SeasonID, &it.Type,
		&it.Name, &it.OriginalTitle, &it.SortName, &it.Overview, &it.Year, &it.PremiereDate,
		&it.SeasonNumber, &it.EpisodeNumber, &it.CommunityRating, &it.OfficialRating,
		&it.TMDBID, &it.IMDBID, &it.NFOHash, &it.RuntimeTicks, &it.VFSDir,
		&lockedRaw, &it.MetadataSource,
		&dateCreated, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	it.LockedFields = parseLockedFields(lockedRaw)
	it.DateCreated = parseTime(dateCreated)
	it.UpdatedAt = parseTime(updatedAt)
	return &it, nil
}

// UpsertItem inserts or updates an item in place without triggering cascade deletes.
func (s *Store) UpsertItem(ctx context.Context, item Item) error {
	item.ID = NormalizeID(item.ID)
	if item.ID == "" {
		return errors.New("item id must not be empty")
	}
	item.LibraryID = NormalizeID(item.LibraryID)
	item.ParentID = NormalizeID(item.ParentID)
	item.SeriesID = NormalizeID(item.SeriesID)
	item.SeasonID = NormalizeID(item.SeasonID)
	if item.SortName == "" {
		item.SortName = item.Name
	}

	now := time.Now().UTC()
	explicitDateCreated := !item.DateCreated.IsZero()
	if !explicitDateCreated {
		item.DateCreated = now
	}
	if item.UpdatedAt.IsZero() {
		item.UpdatedAt = now
	}

	dateCreatedUpdate := `items.date_created`
	if explicitDateCreated {
		dateCreatedUpdate = `excluded.date_created`
	}

	lockedStr := formatLockedFields(item.LockedFields)
	metaSource := strings.TrimSpace(item.MetadataSource)

	query := fmt.Sprintf(`
		INSERT INTO items(
			id, library_id, parent_id, series_id, season_id, type,
			name, original_title, sort_name, overview, year, premiere_date,
			season_number, episode_number, community_rating, official_rating,
			tmdb_id, imdb_id, nfo_hash, runtime_ticks, vfs_dir,
			locked_fields, metadata_source,
			date_created, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			library_id=excluded.library_id,
			parent_id=excluded.parent_id,
			series_id=excluded.series_id,
			season_id=excluded.season_id,
			type=excluded.type,
			name=excluded.name,
			original_title=excluded.original_title,
			sort_name=excluded.sort_name,
			overview=excluded.overview,
			year=excluded.year,
			premiere_date=excluded.premiere_date,
			season_number=excluded.season_number,
			episode_number=excluded.episode_number,
			community_rating=excluded.community_rating,
			official_rating=excluded.official_rating,
			tmdb_id=excluded.tmdb_id,
			imdb_id=excluded.imdb_id,
			nfo_hash=excluded.nfo_hash,
			runtime_ticks=excluded.runtime_ticks,
			vfs_dir=excluded.vfs_dir,
			locked_fields=excluded.locked_fields,
			metadata_source=excluded.metadata_source,
			date_created=%s,
			updated_at=excluded.updated_at`, dateCreatedUpdate)

	_, err := s.db.ExecContext(ctx, query,
		item.ID, item.LibraryID, item.ParentID, item.SeriesID, item.SeasonID, item.Type,
		item.Name, item.OriginalTitle, item.SortName, item.Overview, item.Year, item.PremiereDate,
		item.SeasonNumber, item.EpisodeNumber, item.CommunityRating, item.OfficialRating,
		item.TMDBID, item.IMDBID, item.NFOHash, item.RuntimeTicks, item.VFSDir,
		lockedStr, metaSource,
		formatTime(item.DateCreated), formatTime(item.UpdatedAt),
	)
	return err
}

// UpdateItemMetadata partially updates an item's metadata fields and manages
// field locking. Edited fields are automatically merged into locked_fields
// unless patch.UnlockAll is true or patch.LockedFields is explicitly supplied.
// Sets metadata_source to "manual" whenever any metadata field is modified.
func (s *Store) UpdateItemMetadata(ctx context.Context, id string, patch ItemMetadataPatch) (*Item, error) {
	itemID := NormalizeID(id)
	if itemID == "" {
		return nil, ErrNotFound
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin update item metadata tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `SELECT `+itemSelectCols+` FROM items i WHERE i.id = ?`, itemID)
	item, err := scanItem(row)
	if err != nil {
		return nil, err
	}

	changedFields := make([]string, 0, 8)

	if patch.Name != nil {
		name := strings.TrimSpace(*patch.Name)
		if name == "" {
			return nil, errors.New("item name must not be empty")
		}
		item.Name = name
		if item.SortName == "" {
			item.SortName = name
		}
		changedFields = append(changedFields, "name")
	}
	if patch.OriginalTitle != nil {
		item.OriginalTitle = strings.TrimSpace(*patch.OriginalTitle)
		changedFields = append(changedFields, "original_title")
	}
	if patch.SortName != nil {
		sortName := strings.TrimSpace(*patch.SortName)
		if sortName == "" {
			sortName = item.Name
		}
		item.SortName = sortName
		changedFields = append(changedFields, "sort_name")
	}
	if patch.Overview != nil {
		item.Overview = *patch.Overview
		changedFields = append(changedFields, "overview")
	}
	if patch.Year != nil {
		item.Year = *patch.Year
		changedFields = append(changedFields, "year")
	}
	if patch.PremiereDate != nil {
		item.PremiereDate = strings.TrimSpace(*patch.PremiereDate)
		changedFields = append(changedFields, "premiere_date")
	}
	if patch.OfficialRating != nil {
		item.OfficialRating = strings.TrimSpace(*patch.OfficialRating)
		changedFields = append(changedFields, "official_rating")
	}
	if patch.CommunityRating != nil {
		item.CommunityRating = *patch.CommunityRating
		changedFields = append(changedFields, "community_rating")
	}
	if patch.SeasonNumber != nil {
		item.SeasonNumber = *patch.SeasonNumber
		changedFields = append(changedFields, "season_number")
	}
	if patch.EpisodeNumber != nil {
		item.EpisodeNumber = *patch.EpisodeNumber
		changedFields = append(changedFields, "episode_number")
	}
	if patch.TMDBID != nil {
		item.TMDBID = strings.TrimSpace(*patch.TMDBID)
		changedFields = append(changedFields, "tmdb_id")
	}
	if patch.IMDBID != nil {
		item.IMDBID = strings.TrimSpace(*patch.IMDBID)
		changedFields = append(changedFields, "imdb_id")
	}
	if patch.Genres != nil {
		if err := replaceItemGenresTx(ctx, tx, item.ID, *patch.Genres); err != nil {
			return nil, fmt.Errorf("update item genres: %w", err)
		}
		changedFields = append(changedFields, "genres")
	}

	switch {
	case patch.UnlockAll:
		item.LockedFields = []string{}
	case patch.LockedFields != nil:
		item.LockedFields = NormalizeLockedFields(*patch.LockedFields)
	default:
		merged := make([]string, 0, len(item.LockedFields)+len(changedFields))
		merged = append(merged, item.LockedFields...)
		merged = append(merged, changedFields...)
		item.LockedFields = NormalizeLockedFields(merged)
	}

	if len(changedFields) > 0 {
		item.MetadataSource = "manual"
	}
	item.UpdatedAt = time.Now().UTC()

	if _, err := tx.ExecContext(ctx, `
		UPDATE items SET
			name = ?,
			original_title = ?,
			sort_name = ?,
			overview = ?,
			year = ?,
			premiere_date = ?,
			season_number = ?,
			episode_number = ?,
			community_rating = ?,
			official_rating = ?,
			tmdb_id = ?,
			imdb_id = ?,
			locked_fields = ?,
			metadata_source = ?,
			updated_at = ?
		WHERE id = ?`,
		item.Name, item.OriginalTitle, item.SortName, item.Overview, item.Year, item.PremiereDate,
		item.SeasonNumber, item.EpisodeNumber, item.CommunityRating, item.OfficialRating,
		item.TMDBID, item.IMDBID, formatLockedFields(item.LockedFields), item.MetadataSource,
		formatTime(item.UpdatedAt), item.ID,
	); err != nil {
		return nil, fmt.Errorf("update item metadata %s: %w", item.ID, err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit update item metadata: %w", err)
	}
	return item, nil
}

// GetItem fetches a single item by normalized ID.
func (s *Store) GetItem(ctx context.Context, id string) (*Item, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+itemSelectCols+` FROM items i WHERE i.id = ?`, NormalizeID(id))
	return scanItem(row)
}

// DeleteItem removes an item and cascades to all dependent tables.
func (s *Store) DeleteItem(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, NormalizeID(id))
	return err
}

// DeleteMissingMediaFiles deletes items in libraryID whose media_files.vfs_path
// is not present in keepVFSPaths, then cascade-cleans orphaned Seasons and Series.
// Returns the number of removed media items (Movies/Episodes).
func (s *Store) DeleteMissingMediaFiles(ctx context.Context, libraryID string, keepVFSPaths []string) (int, error) {
	libraryID = NormalizeID(libraryID)
	keep := make(map[string]struct{}, len(keepVFSPaths))
	for _, p := range keepVFSPaths {
		keep[p] = struct{}{}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin delete missing media tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT mf.item_id, mf.vfs_path
		FROM media_files mf
		JOIN items i ON i.id = mf.item_id
		WHERE i.library_id = ?`,
		libraryID,
	)
	if err != nil {
		return 0, fmt.Errorf("query library media files: %w", err)
	}

	var staleIDs []string
	for rows.Next() {
		var itemID, vfsPath string
		if err := rows.Scan(&itemID, &vfsPath); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if _, ok := keep[vfsPath]; !ok {
			staleIDs = append(staleIDs, itemID)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for _, id := range staleIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, id); err != nil {
			return 0, fmt.Errorf("delete stale item %s: %w", id, err)
		}
	}

	// Remove Seasons that no longer have any Episodes.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM items
		WHERE library_id = ?
		  AND type = 'Season'
		  AND NOT EXISTS (
			SELECT 1 FROM items ep
			WHERE ep.season_id = items.id AND ep.type = 'Episode'
		  )`,
		libraryID,
	); err != nil {
		return 0, fmt.Errorf("clean orphan seasons: %w", err)
	}

	// Remove Series that no longer have any Seasons or Episodes.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM items
		WHERE library_id = ?
		  AND type = 'Series'
		  AND NOT EXISTS (
			SELECT 1 FROM items child
			WHERE child.series_id = items.id AND child.type IN ('Season', 'Episode')
		  )`,
		libraryID,
	); err != nil {
		return 0, fmt.Errorf("clean orphan series: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit delete missing media: %w", err)
	}
	return len(staleIDs), nil
}

// UpsertMediaFile inserts or updates media probe metadata for an item.
func (s *Store) UpsertMediaFile(ctx context.Context, mf MediaFile) error {
	mf.ItemID = NormalizeID(mf.ItemID)
	if mf.ItemID == "" {
		return errors.New("media_file item_id must not be empty")
	}
	if mf.UpdatedAt.IsZero() {
		mf.UpdatedAt = time.Now().UTC()
	}
	streams := mf.Streams
	if streams == nil {
		streams = []MediaStreamInfo{}
	}
	streamsJSON, err := json.Marshal(streams)
	if err != nil {
		return fmt.Errorf("marshal streams: %w", err)
	}
	chapters := mf.Chapters
	if chapters == nil {
		chapters = []ChapterInfo{}
	}
	chaptersJSON, err := json.Marshal(chapters)
	if err != nil {
		return fmt.Errorf("marshal chapters: %w", err)
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO media_files(
			item_id, vfs_path, fingerprint, size, mod_time, etag,
			container, bitrate, streams_json, chapters_json, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(item_id) DO UPDATE SET
			vfs_path=excluded.vfs_path,
			fingerprint=excluded.fingerprint,
			size=excluded.size,
			mod_time=excluded.mod_time,
			etag=excluded.etag,
			container=excluded.container,
			bitrate=excluded.bitrate,
			streams_json=excluded.streams_json,
			chapters_json=excluded.chapters_json,
			updated_at=excluded.updated_at`,
		mf.ItemID, mf.VFSPath, mf.Fingerprint, mf.Size, formatTime(mf.ModTime), mf.ETag,
		mf.Container, mf.Bitrate, string(streamsJSON), string(chaptersJSON), formatTime(mf.UpdatedAt),
	)
	return err
}

// GetMediaFile fetches the media file associated with itemID.
func (s *Store) GetMediaFile(ctx context.Context, itemID string) (*MediaFile, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT item_id, vfs_path, fingerprint, size, mod_time, etag, container, bitrate, streams_json, chapters_json, updated_at
		 FROM media_files WHERE item_id = ?`,
		NormalizeID(itemID),
	)
	return scanMediaFile(row)
}

// GetMediaFileByPath fetches the media file matching an exact VFS path.
func (s *Store) GetMediaFileByPath(ctx context.Context, vfsPath string) (*MediaFile, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT item_id, vfs_path, fingerprint, size, mod_time, etag, container, bitrate, streams_json, chapters_json, updated_at
		 FROM media_files WHERE vfs_path = ?`,
		vfsPath,
	)
	return scanMediaFile(row)
}

func scanMediaFile(sc rowScanner) (*MediaFile, error) {
	var mf MediaFile
	var modTime, streamsJSON, chaptersJSON, updatedAt string
	if err := sc.Scan(
		&mf.ItemID, &mf.VFSPath, &mf.Fingerprint, &mf.Size, &modTime, &mf.ETag,
		&mf.Container, &mf.Bitrate, &streamsJSON, &chaptersJSON, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	mf.ModTime = parseTime(modTime)
	mf.UpdatedAt = parseTime(updatedAt)
	if err := json.Unmarshal([]byte(streamsJSON), &mf.Streams); err != nil {
		return nil, fmt.Errorf("unmarshal streams_json for %s: %w", mf.ItemID, err)
	}
	if err := json.Unmarshal([]byte(chaptersJSON), &mf.Chapters); err != nil {
		return nil, fmt.Errorf("unmarshal chapters_json for %s: %w", mf.ItemID, err)
	}
	if mf.Streams == nil {
		mf.Streams = []MediaStreamInfo{}
	}
	if mf.Chapters == nil {
		mf.Chapters = []ChapterInfo{}
	}
	return &mf, nil
}

// ---------------------------------------------------------------------------
// Subtitles & Images
// ---------------------------------------------------------------------------

// ReplaceSubtitles replaces all external subtitles for itemID inside a transaction.
func (s *Store) ReplaceSubtitles(ctx context.Context, itemID string, subs []Subtitle) error {
	itemID = NormalizeID(itemID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin replace subtitles tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM subtitles WHERE item_id = ?`, itemID); err != nil {
		return err
	}
	for _, sub := range subs {
		id := NormalizeID(sub.ID)
		if id == "" {
			if sub.VFSPath != "" {
				id = DeterministicID("subtitle", itemID+"\x00"+sub.VFSPath)
			} else {
				id = NewID()
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO subtitles(id, item_id, stream_index, vfs_path, format, language, title, is_default, is_forced, fingerprint)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, itemID, sub.StreamIndex, sub.VFSPath, sub.Format, sub.Language, sub.Title,
			boolToInt(sub.IsDefault), boolToInt(sub.IsForced), sub.Fingerprint,
		); err != nil {
			return fmt.Errorf("insert subtitle %s: %w", sub.VFSPath, err)
		}
	}
	return tx.Commit()
}

// ListSubtitles returns external subtitles for itemID ordered by stream_index.
func (s *Store) ListSubtitles(ctx context.Context, itemID string) ([]Subtitle, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, item_id, stream_index, vfs_path, format, language, title, is_default, is_forced, fingerprint
		 FROM subtitles WHERE item_id = ? ORDER BY stream_index ASC, id ASC`,
		NormalizeID(itemID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	subs := make([]Subtitle, 0)
	for rows.Next() {
		var sub Subtitle
		var isDefault, isForced int
		if err := rows.Scan(
			&sub.ID, &sub.ItemID, &sub.StreamIndex, &sub.VFSPath, &sub.Format,
			&sub.Language, &sub.Title, &isDefault, &isForced, &sub.Fingerprint,
		); err != nil {
			return nil, err
		}
		sub.IsDefault = isDefault != 0
		sub.IsForced = isForced != 0
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

// GetSubtitle fetches a single external subtitle by normalized ID.
func (s *Store) GetSubtitle(ctx context.Context, id string) (*Subtitle, error) {
	var sub Subtitle
	var isDefault, isForced int
	err := s.db.QueryRowContext(ctx,
		`SELECT id, item_id, stream_index, vfs_path, format, language, title, is_default, is_forced, fingerprint
		 FROM subtitles WHERE id = ?`,
		NormalizeID(id),
	).Scan(
		&sub.ID, &sub.ItemID, &sub.StreamIndex, &sub.VFSPath, &sub.Format,
		&sub.Language, &sub.Title, &isDefault, &isForced, &sub.Fingerprint,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	sub.IsDefault = isDefault != 0
	sub.IsForced = isForced != 0
	return &sub, nil
}

// UpdateSubtitle partially updates an external subtitle's language, title, default, and forced flags.
func (s *Store) UpdateSubtitle(ctx context.Context, id string, patch SubtitlePatch) (*Subtitle, error) {
	sub, err := s.GetSubtitle(ctx, id)
	if err != nil {
		return nil, err
	}
	if patch.Language != nil {
		sub.Language = strings.TrimSpace(*patch.Language)
	}
	if patch.Title != nil {
		sub.Title = strings.TrimSpace(*patch.Title)
	}
	if patch.IsDefault != nil {
		sub.IsDefault = *patch.IsDefault
	}
	if patch.IsForced != nil {
		sub.IsForced = *patch.IsForced
	}

	if _, err := s.db.ExecContext(ctx, `
		UPDATE subtitles
		SET language = ?, title = ?, is_default = ?, is_forced = ?
		WHERE id = ?`,
		sub.Language, sub.Title, boolToInt(sub.IsDefault), boolToInt(sub.IsForced), sub.ID,
	); err != nil {
		return nil, fmt.Errorf("update subtitle %s: %w", sub.ID, err)
	}
	return sub, nil
}

// UpsertImage inserts or updates an image keyed by (item_id, image_type, image_index).
// If an existing image in that slot has is_locked = 1, it is preserved untouched.
func (s *Store) UpsertImage(ctx context.Context, img Image) error {
	return s.UpsertImageLocked(ctx, img, false)
}

// UpsertImageLocked inserts or updates an image keyed by (item_id, image_type, image_index).
// When force is false and an existing image in that slot has is_locked = 1, the write is skipped.
// When force is true, the existing row is overwritten unconditionally (including its is_locked flag).
func (s *Store) UpsertImageLocked(ctx context.Context, img Image, force bool) error {
	img.ItemID = NormalizeID(img.ItemID)
	if img.ItemID == "" {
		return errors.New("image item_id must not be empty")
	}
	img.ImageType = strings.TrimSpace(img.ImageType)
	if img.ID == "" {
		img.ID = DeterministicID("image", fmt.Sprintf("%s:%s:%d", img.ItemID, strings.ToLower(img.ImageType), img.ImageIndex))
	} else {
		img.ID = NormalizeID(img.ID)
	}
	if img.Tag == "" {
		img.Tag = DeterministicID("imagetag", img.SourceType+":"+img.SourceRef)[:16]
	}

	if !force {
		var existingLocked int
		err := s.db.QueryRowContext(ctx, `
			SELECT is_locked FROM images
			WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?
			LIMIT 1`,
			img.ItemID, img.ImageType, img.ImageIndex,
		).Scan(&existingLocked)
		if err == nil && existingLocked != 0 {
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	query := `
		INSERT INTO images(id, item_id, image_type, image_index, tag, source_type, source_ref, local_path, width, height, blur_hash, is_locked)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(item_id, image_type, image_index) DO UPDATE SET
			tag=excluded.tag,
			source_type=excluded.source_type,
			source_ref=excluded.source_ref,
			local_path=excluded.local_path,
			width=excluded.width,
			height=excluded.height,
			blur_hash=excluded.blur_hash,
			is_locked=excluded.is_locked`
	if !force {
		query += ` WHERE images.is_locked = 0`
	}

	_, err := s.db.ExecContext(ctx, query,
		img.ID, img.ItemID, img.ImageType, img.ImageIndex, img.Tag,
		img.SourceType, img.SourceRef, img.LocalPath, img.Width, img.Height, img.BlurHash, boolToInt(img.IsLocked),
	)
	return err
}

// GetImage fetches a single image for an item by type (case-insensitive) and index.
func (s *Store) GetImage(ctx context.Context, itemID, imageType string, index int) (*Image, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, item_id, image_type, image_index, tag, source_type, source_ref, local_path, width, height, blur_hash, is_locked
		 FROM images WHERE item_id = ? AND LOWER(image_type) = LOWER(?) AND image_index = ?`,
		NormalizeID(itemID), strings.TrimSpace(imageType), index,
	)
	return scanImage(row)
}

// ListImages returns all images for an item ordered by type and index.
func (s *Store) ListImages(ctx context.Context, itemID string) ([]Image, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, item_id, image_type, image_index, tag, source_type, source_ref, local_path, width, height, blur_hash, is_locked
		 FROM images WHERE item_id = ? ORDER BY image_type ASC, image_index ASC`,
		NormalizeID(itemID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	imgs := make([]Image, 0)
	for rows.Next() {
		img, err := scanImage(rows)
		if err != nil {
			return nil, err
		}
		imgs = append(imgs, *img)
	}
	return imgs, rows.Err()
}

func scanImage(sc rowScanner) (*Image, error) {
	var img Image
	var isLocked int
	if err := sc.Scan(
		&img.ID, &img.ItemID, &img.ImageType, &img.ImageIndex, &img.Tag,
		&img.SourceType, &img.SourceRef, &img.LocalPath, &img.Width, &img.Height, &img.BlurHash, &isLocked,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	img.IsLocked = isLocked != 0
	return &img, nil
}

// ---------------------------------------------------------------------------
// Genres & People
// ---------------------------------------------------------------------------

// ReplaceItemGenres replaces the genre associations for itemID.
func (s *Store) ReplaceItemGenres(ctx context.Context, itemID string, genreNames []string) error {
	itemID = NormalizeID(itemID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin replace genres tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := replaceItemGenresTx(ctx, tx, itemID, genreNames); err != nil {
		return err
	}
	return tx.Commit()
}

func replaceItemGenresTx(ctx context.Context, tx *sql.Tx, itemID string, genreNames []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM item_genres WHERE item_id = ?`, itemID); err != nil {
		return err
	}

	seen := make(map[string]struct{}, len(genreNames))
	for _, raw := range genreNames {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		var genreID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM genres WHERE LOWER(name) = LOWER(?)`, name).Scan(&genreID)
		if errors.Is(err, sql.ErrNoRows) {
			genreID = DeterministicID("genre", key)
			if _, err := tx.ExecContext(ctx, `INSERT INTO genres(id, name) VALUES(?, ?)`, genreID, name); err != nil {
				return fmt.Errorf("insert genre %q: %w", name, err)
			}
		} else if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO item_genres(item_id, genre_id) VALUES(?, ?)`, itemID, genreID); err != nil {
			return err
		}
	}
	return nil
}

// ListItemGenres returns the genres attached to itemID.
func (s *Store) ListItemGenres(ctx context.Context, itemID string) ([]Genre, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT g.id, g.name
		FROM genres g
		JOIN item_genres ig ON ig.genre_id = g.id
		WHERE ig.item_id = ?
		ORDER BY g.name COLLATE NOCASE ASC`,
		NormalizeID(itemID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	genres := make([]Genre, 0)
	for rows.Next() {
		var g Genre
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			return nil, err
		}
		genres = append(genres, g)
	}
	return genres, rows.Err()
}

// ListGenres returns distinct genres in use, optionally scoped to libraryID.
func (s *Store) ListGenres(ctx context.Context, libraryID string) ([]Genre, error) {
	var (
		rows *sql.Rows
		err  error
	)
	libraryID = NormalizeID(libraryID)
	if libraryID != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT DISTINCT g.id, g.name
			FROM genres g
			JOIN item_genres ig ON ig.genre_id = g.id
			JOIN items i ON i.id = ig.item_id
			WHERE i.library_id = ?
			ORDER BY g.name COLLATE NOCASE ASC`,
			libraryID,
		)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT DISTINCT g.id, g.name
			FROM genres g
			JOIN item_genres ig ON ig.genre_id = g.id
			ORDER BY g.name COLLATE NOCASE ASC`,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	genres := make([]Genre, 0)
	for rows.Next() {
		var g Genre
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			return nil, err
		}
		genres = append(genres, g)
	}
	return genres, rows.Err()
}

// ReplaceItemPeople replaces the cast and crew associations for itemID.
func (s *Store) ReplaceItemPeople(ctx context.Context, itemID string, people []Person) error {
	itemID = NormalizeID(itemID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin replace people tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM item_people WHERE item_id = ?`, itemID); err != nil {
		return err
	}

	for _, p := range people {
		name := strings.TrimSpace(p.Name)
		if name == "" {
			continue
		}
		role := strings.TrimSpace(p.Role)
		ptype := strings.TrimSpace(p.Type)
		if ptype == "" {
			ptype = "Actor"
		}
		personID := NormalizeID(p.ID)
		if personID == "" {
			if p.TMDBID != "" {
				personID = DeterministicID("person:tmdb", p.TMDBID)
			} else {
				personID = DeterministicID("person:name", strings.ToLower(name))
			}
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO people(id, name, tmdb_id, image_url, local_image)
			VALUES(?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				name=excluded.name,
				tmdb_id=CASE WHEN excluded.tmdb_id != '' THEN excluded.tmdb_id ELSE people.tmdb_id END,
				image_url=CASE WHEN excluded.image_url != '' THEN excluded.image_url ELSE people.image_url END,
				local_image=CASE WHEN excluded.local_image != '' THEN excluded.local_image ELSE people.local_image END`,
			personID, name, p.TMDBID, p.ImageURL, p.LocalImage,
		); err != nil {
			return fmt.Errorf("upsert person %q: %w", name, err)
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO item_people(item_id, person_id, role, type, sort_order)
			VALUES(?, ?, ?, ?, ?)
			ON CONFLICT(item_id, person_id, type, role) DO UPDATE SET
				sort_order=excluded.sort_order`,
			itemID, personID, role, ptype, p.SortOrder,
		); err != nil {
			return fmt.Errorf("link person %q to item %s: %w", name, itemID, err)
		}
	}
	return tx.Commit()
}

// ListItemPeople returns people linked to itemID ordered by sort_order and name.
func (s *Store) ListItemPeople(ctx context.Context, itemID string) ([]Person, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.name, ip.role, ip.type, p.tmdb_id, p.image_url, p.local_image, ip.sort_order
		FROM item_people ip
		JOIN people p ON p.id = ip.person_id
		WHERE ip.item_id = ?
		ORDER BY ip.sort_order ASC, p.name COLLATE NOCASE ASC`,
		NormalizeID(itemID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Person, 0)
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.ID, &p.Name, &p.Role, &p.Type, &p.TMDBID, &p.ImageURL, &p.LocalImage, &p.SortOrder); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListPeople returns distinct people associated with items, optionally filtered
// by libraryID, searchTerm, and limit.
func (s *Store) ListPeople(ctx context.Context, libraryID, searchTerm string, limit int) ([]Person, error) {
	var (
		where []string
		args  []any
	)
	libraryID = NormalizeID(libraryID)
	if libraryID != "" {
		where = append(where, `EXISTS (SELECT 1 FROM item_people ip JOIN items i ON i.id = ip.item_id WHERE ip.person_id = p.id AND i.library_id = ?)`)
		args = append(args, libraryID)
	} else {
		where = append(where, `EXISTS (SELECT 1 FROM item_people ip WHERE ip.person_id = p.id)`)
	}
	if term := strings.TrimSpace(searchTerm); term != "" {
		where = append(where, `LOWER(p.name) LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLike(strings.ToLower(term))+"%")
	}

	query := `SELECT p.id, p.name, p.tmdb_id, p.image_url, p.local_image FROM people p WHERE ` +
		strings.Join(where, " AND ") + ` ORDER BY p.name COLLATE NOCASE ASC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Person, 0)
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.ID, &p.Name, &p.TMDBID, &p.ImageURL, &p.LocalImage); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Jellyfin Queries
// ---------------------------------------------------------------------------

// QueryItems executes a Jellyfin-compatible filtered, sorted, paginated query
// over items, returning the page of items and the total matching record count.
func (s *Store) QueryItems(ctx context.Context, filter ItemFilter) ([]Item, int, error) {
	var (
		joins []string
		where []string
		args  []any
	)

	userID := NormalizeID(filter.UserID)
	needUserJoin := filter.IsPlayed != nil || filter.IsFavorite != nil || filter.OnlyWithPosition ||
		strings.Contains(strings.ToLower(filter.SortBy), "dateplayed")
	if needUserJoin {
		joins = append(joins, `LEFT JOIN user_item_data uid ON uid.item_id = i.id AND uid.user_id = ?`)
		args = append(args, userID)
	}

	if pid := NormalizeID(filter.ParentID); pid != "" {
		if filter.Recursive {
			where = append(where, `(i.library_id = ? OR i.parent_id = ? OR i.series_id = ? OR i.season_id = ?)`)
			args = append(args, pid, pid, pid, pid)
		} else {
			where = append(where, `i.parent_id = ?`)
			args = append(args, pid)
		}
	}
	if lid := NormalizeID(filter.LibraryID); lid != "" {
		where = append(where, `i.library_id = ?`)
		args = append(args, lid)
	}
	if sid := NormalizeID(filter.SeriesID); sid != "" {
		where = append(where, `i.series_id = ?`)
		args = append(args, sid)
	}
	if snid := NormalizeID(filter.SeasonID); snid != "" {
		where = append(where, `i.season_id = ?`)
		args = append(args, snid)
	}
	if len(filter.IDs) > 0 {
		ids := make([]any, 0, len(filter.IDs))
		for _, id := range filter.IDs {
			if norm := NormalizeID(id); norm != "" {
				ids = append(ids, norm)
			}
		}
		if len(ids) > 0 {
			where = append(where, fmt.Sprintf(`i.id IN (%s)`, placeholders(len(ids))))
			args = append(args, ids...)
		}
	}
	if len(filter.IncludeTypes) > 0 {
		types := make([]any, 0, len(filter.IncludeTypes))
		for _, t := range filter.IncludeTypes {
			if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
				types = append(types, t)
			}
		}
		if len(types) > 0 {
			where = append(where, fmt.Sprintf(`LOWER(i.type) IN (%s)`, placeholders(len(types))))
			args = append(args, types...)
		}
	}
	if len(filter.ExcludeTypes) > 0 {
		types := make([]any, 0, len(filter.ExcludeTypes))
		for _, t := range filter.ExcludeTypes {
			if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
				types = append(types, t)
			}
		}
		if len(types) > 0 {
			where = append(where, fmt.Sprintf(`LOWER(i.type) NOT IN (%s)`, placeholders(len(types))))
			args = append(args, types...)
		}
	}
	if len(filter.Genres) > 0 {
		gs := make([]any, 0, len(filter.Genres))
		for _, g := range filter.Genres {
			if g = strings.ToLower(strings.TrimSpace(g)); g != "" {
				gs = append(gs, g)
			}
		}
		if len(gs) > 0 {
			where = append(where, fmt.Sprintf(
				`EXISTS (SELECT 1 FROM item_genres ig JOIN genres g ON g.id = ig.genre_id WHERE ig.item_id = i.id AND LOWER(g.name) IN (%s))`,
				placeholders(len(gs)),
			))
			args = append(args, gs...)
		}
	}
	if len(filter.GenreIDs) > 0 {
		gids := make([]any, 0, len(filter.GenreIDs))
		for _, id := range filter.GenreIDs {
			if norm := NormalizeID(id); norm != "" {
				gids = append(gids, norm)
			}
		}
		if len(gids) > 0 {
			where = append(where, fmt.Sprintf(
				`EXISTS (SELECT 1 FROM item_genres ig WHERE ig.item_id = i.id AND ig.genre_id IN (%s))`,
				placeholders(len(gids)),
			))
			args = append(args, gids...)
		}
	}
	if len(filter.Years) > 0 {
		ys := make([]any, len(filter.Years))
		for idx, y := range filter.Years {
			ys[idx] = y
		}
		where = append(where, fmt.Sprintf(`i.year IN (%s)`, placeholders(len(ys))))
		args = append(args, ys...)
	}
	if len(filter.PersonIDs) > 0 {
		pids := make([]any, 0, len(filter.PersonIDs))
		for _, id := range filter.PersonIDs {
			if norm := NormalizeID(id); norm != "" {
				pids = append(pids, norm)
			}
		}
		if len(pids) > 0 {
			where = append(where, fmt.Sprintf(
				`EXISTS (SELECT 1 FROM item_people ip WHERE ip.item_id = i.id AND ip.person_id IN (%s))`,
				placeholders(len(pids)),
			))
			args = append(args, pids...)
		}
	}
	if term := strings.TrimSpace(filter.SearchTerm); term != "" {
		like := "%" + escapeLike(strings.ToLower(term)) + "%"
		where = append(where, `(LOWER(i.name) LIKE ? ESCAPE '\' OR LOWER(i.original_title) LIKE ? ESCAPE '\' OR LOWER(i.sort_name) LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	if filter.IsPlayed != nil {
		if *filter.IsPlayed {
			where = append(where, `COALESCE(uid.played, 0) = 1`)
		} else {
			where = append(where, `COALESCE(uid.played, 0) = 0`)
		}
	}
	if filter.IsFavorite != nil {
		if *filter.IsFavorite {
			where = append(where, `COALESCE(uid.is_favorite, 0) = 1`)
		} else {
			where = append(where, `COALESCE(uid.is_favorite, 0) = 0`)
		}
	}
	if filter.OnlyWithPosition {
		where = append(where, `COALESCE(uid.playback_position_ticks, 0) > 0`)
	}

	fromClause := `FROM items i`
	if len(joins) > 0 {
		fromClause += " " + strings.Join(joins, " ")
	}
	whereClause := ""
	if len(where) > 0 {
		whereClause = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) `+fromClause+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count items: %w", err)
	}
	if total == 0 {
		return []Item{}, 0, nil
	}

	orderBy := buildOrderBy(filter.SortBy, filter.SortOrder)
	queryArgs := append([]any(nil), args...)
	query := `SELECT ` + itemSelectCols + ` ` + fromClause + whereClause + ` ORDER BY ` + orderBy

	startIndex := filter.StartIndex
	if startIndex < 0 {
		startIndex = 0
	}
	if filter.Limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		queryArgs = append(queryArgs, filter.Limit, startIndex)
	} else if startIndex > 0 {
		query += ` LIMIT -1 OFFSET ?`
		queryArgs = append(queryArgs, startIndex)
	}

	rows, err := s.db.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query items: %w", err)
	}
	defer rows.Close()

	items := make([]Item, 0)
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, *it)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func buildOrderBy(sortBy, sortOrder string) string {
	dir := "ASC"
	if strings.EqualFold(strings.TrimSpace(sortOrder), "Descending") || strings.EqualFold(strings.TrimSpace(sortOrder), "DESC") {
		dir = "DESC"
	}

	parts := strings.Split(sortBy, ",")
	clauses := make([]string, 0, len(parts)+2)
	isRandom := false

	for _, raw := range parts {
		key := strings.ToLower(strings.TrimSpace(raw))
		switch key {
		case "":
			continue
		case "sortname", "name":
			clauses = append(clauses, "i.sort_name COLLATE NOCASE "+dir)
		case "datecreated":
			clauses = append(clauses, "i.date_created "+dir)
		case "premieredate":
			clauses = append(clauses, "i.premiere_date "+dir, "i.year "+dir)
		case "productionyear":
			clauses = append(clauses, "i.year "+dir, "i.premiere_date "+dir)
		case "communityrating":
			clauses = append(clauses, "i.community_rating "+dir)
		case "dateplayed":
			clauses = append(clauses, "COALESCE(uid.last_played_date, '') "+dir)
		case "runtime":
			clauses = append(clauses, "i.runtime_ticks "+dir)
		case "indexnumber", "parentindexnumber":
			clauses = append(clauses, "i.season_number "+dir, "i.episode_number "+dir)
		case "isfolder":
			clauses = append(clauses, "(CASE WHEN i.type IN ('Series', 'Season') THEN 0 ELSE 1 END) "+dir)
		case "random":
			isRandom = true
			clauses = append(clauses, "RANDOM()")
		}
	}

	if len(clauses) == 0 {
		clauses = append(clauses, "i.season_number "+dir, "i.episode_number "+dir, "i.sort_name COLLATE NOCASE "+dir)
	}
	if !isRandom {
		clauses = append(clauses, "i.sort_name COLLATE NOCASE ASC", "i.id ASC")
	}
	return strings.Join(clauses, ", ")
}

// GetLatestItems returns recently added Movies and Series (ordering Series by
// their newest Episode date_created when present).
func (s *Store) GetLatestItems(ctx context.Context, userID, libraryID string, limit int) ([]Item, error) {
	_ = userID // Reserved for user-scoped extensions; Jellyfin /Items/Latest returns latest items regardless of played state by default.
	if limit <= 0 {
		limit = 20
	}

	var (
		where = []string{`i.type IN ('Movie', 'Series')`}
		args  []any
	)
	if lid := NormalizeID(libraryID); lid != "" {
		where = append(where, `i.library_id = ?`)
		args = append(args, lid)
	}
	args = append(args, limit)

	query := `SELECT ` + itemSelectCols + `
		FROM items i
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY COALESCE(
			(SELECT MAX(ep.date_created) FROM items ep WHERE ep.series_id = i.id AND ep.type = 'Episode'),
			i.date_created
		) DESC, i.sort_name COLLATE NOCASE ASC
		LIMIT ?`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get latest items: %w", err)
	}
	defer rows.Close()

	items := make([]Item, 0)
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *it)
	}
	return items, rows.Err()
}

// GetResumeItems returns unplayed playable items (Movies/Episodes) with saved
// playback_position_ticks > 0, ordered by most recently played.
func (s *Store) GetResumeItems(ctx context.Context, userID string, limit int) ([]Item, error) {
	if limit <= 0 {
		limit = 12
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+itemSelectCols+`
		FROM items i
		JOIN user_item_data uid ON uid.item_id = i.id AND uid.user_id = ?
		WHERE i.type IN ('Movie', 'Episode')
		  AND uid.playback_position_ticks > 0
		  AND uid.played = 0
		ORDER BY uid.last_played_date DESC, i.updated_at DESC
		LIMIT ?`,
		NormalizeID(userID), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("get resume items: %w", err)
	}
	defer rows.Close()

	items := make([]Item, 0)
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *it)
	}
	return items, rows.Err()
}

// GetNextUp returns the next unplayed episode for a specific series (if seriesID
// is non-empty) or across all series where the user has watched at least one
// episode (ordered by most recently watched series).
func (s *Store) GetNextUp(ctx context.Context, userID, seriesID string, limit int) ([]Item, error) {
	if limit <= 0 {
		limit = 20
	}
	uid := NormalizeID(userID)
	sid := NormalizeID(seriesID)

	if sid != "" {
		ep, err := s.nextUpForSeries(ctx, uid, sid, true)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return []Item{}, nil
			}
			return nil, err
		}
		return []Item{*ep}, nil
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT i.series_id, MAX(uid.last_played_date) AS last_played
		FROM items i
		JOIN user_item_data uid ON uid.item_id = i.id AND uid.user_id = ?
		WHERE i.type = 'Episode'
		  AND i.series_id != ''
		  AND i.season_number > 0
		  AND uid.played = 1
		GROUP BY i.series_id
		ORDER BY last_played DESC`,
		uid,
	)
	if err != nil {
		return nil, fmt.Errorf("get next up series: %w", err)
	}

	var seriesIDs []string
	for rows.Next() {
		var sID, lastPlayed string
		if err := rows.Scan(&sID, &lastPlayed); err != nil {
			_ = rows.Close()
			return nil, err
		}
		seriesIDs = append(seriesIDs, sID)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]Item, 0, min(limit, len(seriesIDs)))
	for _, sID := range seriesIDs {
		if len(out) >= limit {
			break
		}
		ep, err := s.nextUpForSeries(ctx, uid, sID, false)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return nil, err
		}
		out = append(out, *ep)
	}
	return out, nil
}

func (s *Store) nextUpForSeries(ctx context.Context, userID, seriesID string, allowUnstarted bool) (*Item, error) {
	var maxSeason, maxEpisode int
	err := s.db.QueryRowContext(ctx, `
		SELECT i.season_number, i.episode_number
		FROM items i
		JOIN user_item_data uid ON uid.item_id = i.id AND uid.user_id = ?
		WHERE i.series_id = ?
		  AND i.type = 'Episode'
		  AND i.season_number > 0
		  AND uid.played = 1
		ORDER BY i.season_number DESC, i.episode_number DESC
		LIMIT 1`,
		userID, seriesID,
	).Scan(&maxSeason, &maxEpisode)

	if err == nil {
		row := s.db.QueryRowContext(ctx, `
			SELECT `+itemSelectCols+`
			FROM items i
			LEFT JOIN user_item_data uid ON uid.item_id = i.id AND uid.user_id = ?
			WHERE i.series_id = ?
			  AND i.type = 'Episode'
			  AND i.season_number > 0
			  AND COALESCE(uid.played, 0) = 0
			  AND (i.season_number > ? OR (i.season_number = ? AND i.episode_number > ?))
			ORDER BY i.season_number ASC, i.episode_number ASC
			LIMIT 1`,
			userID, seriesID, maxSeason, maxSeason, maxEpisode,
		)
		return scanItem(row)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if !allowUnstarted {
		return nil, ErrNotFound
	}

	// Unstarted series: return the first unplayed regular episode (fallback to specials if none).
	row := s.db.QueryRowContext(ctx, `
		SELECT `+itemSelectCols+`
		FROM items i
		LEFT JOIN user_item_data uid ON uid.item_id = i.id AND uid.user_id = ?
		WHERE i.series_id = ?
		  AND i.type = 'Episode'
		  AND i.season_number > 0
		  AND COALESCE(uid.played, 0) = 0
		ORDER BY i.season_number ASC, i.episode_number ASC
		LIMIT 1`,
		userID, seriesID,
	)
	ep, err := scanItem(row)
	if !errors.Is(err, ErrNotFound) {
		return ep, err
	}
	fallbackRow := s.db.QueryRowContext(ctx, `
		SELECT `+itemSelectCols+`
		FROM items i
		LEFT JOIN user_item_data uid ON uid.item_id = i.id AND uid.user_id = ?
		WHERE i.series_id = ?
		  AND i.type = 'Episode'
		  AND COALESCE(uid.played, 0) = 0
		ORDER BY i.season_number ASC, i.episode_number ASC
		LIMIT 1`,
		userID, seriesID,
	)
	return scanItem(fallbackRow)
}

// GetSimilarItems returns items of the same type ranked by shared genre overlap
// and community rating.
func (s *Store) GetSimilarItems(ctx context.Context, itemID string, limit int) ([]Item, error) {
	if limit <= 0 {
		limit = 12
	}
	src, err := s.GetItem(ctx, itemID)
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT `+itemSelectCols+`
		FROM items i
		LEFT JOIN item_genres ig ON ig.item_id = i.id
		  AND ig.genre_id IN (SELECT genre_id FROM item_genres WHERE item_id = ?)
		WHERE i.id != ? AND i.type = ?
		GROUP BY i.id
		ORDER BY COUNT(ig.genre_id) DESC, i.community_rating DESC, i.year DESC, i.sort_name COLLATE NOCASE ASC
		LIMIT ?`,
		src.ID, src.ID, src.Type, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("get similar items: %w", err)
	}
	defer rows.Close()

	out := make([]Item, 0)
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

// GetFilters returns distinct Genres, OfficialRatings, and Years matching the
// optional libraryID and includeTypes filters.
func (s *Store) GetFilters(ctx context.Context, libraryID string, includeTypes []string) (*ItemFilters, error) {
	var (
		where []string
		args  []any
	)
	if lid := NormalizeID(libraryID); lid != "" {
		where = append(where, `i.library_id = ?`)
		args = append(args, lid)
	}
	if len(includeTypes) > 0 {
		ts := make([]any, 0, len(includeTypes))
		for _, t := range includeTypes {
			if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
				ts = append(ts, t)
			}
		}
		if len(ts) > 0 {
			where = append(where, fmt.Sprintf(`LOWER(i.type) IN (%s)`, placeholders(len(ts))))
			args = append(args, ts...)
		}
	}
	whereClause := ""
	if len(where) > 0 {
		whereClause = " WHERE " + strings.Join(where, " AND ")
	}

	res := &ItemFilters{
		Genres:          []string{},
		OfficialRatings: []string{},
		Years:           []int{},
	}

	// Genres
	gRows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT g.name
		FROM genres g
		JOIN item_genres ig ON ig.genre_id = g.id
		JOIN items i ON i.id = ig.item_id`+whereClause+`
		ORDER BY g.name COLLATE NOCASE ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("get filter genres: %w", err)
	}
	for gRows.Next() {
		var name string
		if err := gRows.Scan(&name); err != nil {
			_ = gRows.Close()
			return nil, err
		}
		res.Genres = append(res.Genres, name)
	}
	if err := gRows.Close(); err != nil {
		return nil, err
	}
	if err := gRows.Err(); err != nil {
		return nil, err
	}

	// OfficialRatings
	ratingWhere := append(append([]string(nil), where...), `i.official_rating != ''`)
	rRows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT i.official_rating FROM items i WHERE `+strings.Join(ratingWhere, " AND ")+` ORDER BY i.official_rating COLLATE NOCASE ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("get filter official ratings: %w", err)
	}
	for rRows.Next() {
		var rating string
		if err := rRows.Scan(&rating); err != nil {
			_ = rRows.Close()
			return nil, err
		}
		res.OfficialRatings = append(res.OfficialRatings, rating)
	}
	if err := rRows.Close(); err != nil {
		return nil, err
	}
	if err := rRows.Err(); err != nil {
		return nil, err
	}

	// Years
	yearWhere := append(append([]string(nil), where...), `i.year > 0`)
	yRows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT i.year FROM items i WHERE `+strings.Join(yearWhere, " AND ")+` ORDER BY i.year DESC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("get filter years: %w", err)
	}
	for yRows.Next() {
		var y int
		if err := yRows.Scan(&y); err != nil {
			_ = yRows.Close()
			return nil, err
		}
		res.Years = append(res.Years, y)
	}
	if err := yRows.Close(); err != nil {
		return nil, err
	}
	if err := yRows.Err(); err != nil {
		return nil, err
	}

	return res, nil
}

// ---------------------------------------------------------------------------
// UserItemData & DisplayPreferences
// ---------------------------------------------------------------------------

// GetUserItemData returns the user's watch/favorite state for itemID.
// If no record exists yet, a zero-valued UserItemData with the normalized IDs is returned.
func (s *Store) GetUserItemData(ctx context.Context, userID, itemID string) (*UserItemData, error) {
	uid := NormalizeID(userID)
	iid := NormalizeID(itemID)
	var d UserItemData
	var played, fav int
	var lastPlayed string
	err := s.db.QueryRowContext(ctx, `
		SELECT user_id, item_id, played, play_count, playback_position_ticks, is_favorite, last_played_date
		FROM user_item_data WHERE user_id = ? AND item_id = ?`,
		uid, iid,
	).Scan(&d.UserID, &d.ItemID, &played, &d.PlayCount, &d.PlaybackPositionTicks, &fav, &lastPlayed)
	if errors.Is(err, sql.ErrNoRows) {
		return &UserItemData{UserID: uid, ItemID: iid}, nil
	}
	if err != nil {
		return nil, err
	}
	d.Played = played != 0
	d.IsFavorite = fav != 0
	d.LastPlayedDate = parseTime(lastPlayed)
	return &d, nil
}

// GetUserItemDataMap batch-fetches UserItemData for multiple item IDs.
func (s *Store) GetUserItemDataMap(ctx context.Context, userID string, itemIDs []string) (map[string]UserItemData, error) {
	uid := NormalizeID(userID)
	out := make(map[string]UserItemData, len(itemIDs))
	if len(itemIDs) == 0 || uid == "" {
		return out, nil
	}

	args := make([]any, 0, len(itemIDs)+1)
	args = append(args, uid)
	n := 0
	for _, id := range itemIDs {
		if norm := NormalizeID(id); norm != "" {
			args = append(args, norm)
			n++
		}
	}
	if n == 0 {
		return out, nil
	}

	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT user_id, item_id, played, play_count, playback_position_ticks, is_favorite, last_played_date
		FROM user_item_data WHERE user_id = ? AND item_id IN (%s)`, placeholders(n)),
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var d UserItemData
		var played, fav int
		var lastPlayed string
		if err := rows.Scan(&d.UserID, &d.ItemID, &played, &d.PlayCount, &d.PlaybackPositionTicks, &fav, &lastPlayed); err != nil {
			return nil, err
		}
		d.Played = played != 0
		d.IsFavorite = fav != 0
		d.LastPlayedDate = parseTime(lastPlayed)
		out[d.ItemID] = d
	}
	return out, rows.Err()
}

// UpsertUserItemData persists a UserItemData row.
func (s *Store) UpsertUserItemData(ctx context.Context, data UserItemData) error {
	data.UserID = NormalizeID(data.UserID)
	data.ItemID = NormalizeID(data.ItemID)
	if data.UserID == "" || data.ItemID == "" {
		return errors.New("user_id and item_id must not be empty")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO user_item_data(user_id, item_id, played, play_count, playback_position_ticks, is_favorite, last_played_date)
		VALUES(?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, item_id) DO UPDATE SET
			played=excluded.played,
			play_count=excluded.play_count,
			playback_position_ticks=excluded.playback_position_ticks,
			is_favorite=excluded.is_favorite,
			last_played_date=excluded.last_played_date`,
		data.UserID, data.ItemID, boolToInt(data.Played), data.PlayCount,
		data.PlaybackPositionTicks, boolToInt(data.IsFavorite), formatTime(data.LastPlayedDate),
	)
	return err
}

// MarkPlayed marks an item as played or unplayed for userID.
func (s *Store) MarkPlayed(ctx context.Context, userID, itemID string, played bool, at time.Time) (*UserItemData, error) {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	data, err := s.GetUserItemData(ctx, userID, itemID)
	if err != nil {
		return nil, err
	}
	if played {
		if !data.Played || data.PlayCount == 0 {
			data.PlayCount++
		}
		data.Played = true
		data.PlaybackPositionTicks = 0
		data.LastPlayedDate = at.UTC()
	} else {
		data.Played = false
		data.PlayCount = 0
		data.PlaybackPositionTicks = 0
	}
	if err := s.UpsertUserItemData(ctx, *data); err != nil {
		return nil, err
	}
	return data, nil
}

// MarkFavorite toggles the favorite flag on an item for userID.
func (s *Store) MarkFavorite(ctx context.Context, userID, itemID string, favorite bool) (*UserItemData, error) {
	data, err := s.GetUserItemData(ctx, userID, itemID)
	if err != nil {
		return nil, err
	}
	data.IsFavorite = favorite
	if err := s.UpsertUserItemData(ctx, *data); err != nil {
		return nil, err
	}
	return data, nil
}

// UpdatePlaybackProgress updates playback position and automatically marks the
// item played when positionTicks reaches >= 90% of runtimeTicks (falling back
// to items.runtime_ticks when runtimeTicks <= 0).
func (s *Store) UpdatePlaybackProgress(ctx context.Context, userID, itemID string, positionTicks, runtimeTicks int64, stopped bool) (*UserItemData, error) {
	if positionTicks < 0 {
		positionTicks = 0
	}
	data, err := s.GetUserItemData(ctx, userID, itemID)
	if err != nil {
		return nil, err
	}
	if runtimeTicks <= 0 {
		_ = s.db.QueryRowContext(ctx, `SELECT runtime_ticks FROM items WHERE id = ?`, data.ItemID).Scan(&runtimeTicks)
	}

	now := time.Now().UTC()
	data.LastPlayedDate = now

	completed := runtimeTicks > 0 && float64(positionTicks)/float64(runtimeTicks) >= 0.90
	if completed {
		if !data.Played || data.PlayCount == 0 {
			data.PlayCount++
		}
		data.Played = true
		if stopped {
			data.PlaybackPositionTicks = 0
		} else {
			data.PlaybackPositionTicks = positionTicks
		}
	} else {
		data.PlaybackPositionTicks = positionTicks
	}

	if err := s.UpsertUserItemData(ctx, *data); err != nil {
		return nil, err
	}
	return data, nil
}

// GetDisplayPreferences returns saved custom preferences for (userID, client, prefID).
func (s *Store) GetDisplayPreferences(ctx context.Context, userID, client, prefID string) (map[string]string, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `
		SELECT custom_prefs_json FROM display_preferences
		WHERE user_id = ? AND client = ? AND pref_id = ?`,
		NormalizeID(userID), client, prefID,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	prefs := make(map[string]string)
	if err := json.Unmarshal([]byte(raw), &prefs); err != nil {
		return nil, fmt.Errorf("unmarshal display preferences: %w", err)
	}
	return prefs, nil
}

// SaveDisplayPreferences persists custom preferences for (userID, client, prefID).
func (s *Store) SaveDisplayPreferences(ctx context.Context, userID, client, prefID string, customPrefs map[string]string) error {
	uid := NormalizeID(userID)
	if uid == "" {
		return errors.New("user_id must not be empty")
	}
	if customPrefs == nil {
		customPrefs = map[string]string{}
	}
	raw, err := json.Marshal(customPrefs)
	if err != nil {
		return fmt.Errorf("marshal display preferences: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO display_preferences(user_id, client, pref_id, custom_prefs_json)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(user_id, client, pref_id) DO UPDATE SET
			custom_prefs_json=excluded.custom_prefs_json`,
		uid, client, prefID, string(raw),
	)
	return err
}

// ---------------------------------------------------------------------------
// Ignored Paths
// ---------------------------------------------------------------------------

// ListIgnoredPaths returns all ignored VFS paths ordered by newest first.
func (s *Store) ListIgnoredPaths(ctx context.Context) ([]IgnoredPath, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT vfs_path, library_id, reason, created_at
		FROM ignored_paths
		ORDER BY created_at DESC, vfs_path ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list ignored paths: %w", err)
	}
	defer rows.Close()

	out := make([]IgnoredPath, 0)
	for rows.Next() {
		var p IgnoredPath
		var createdAt string
		if err := rows.Scan(&p.VFSPath, &p.LibraryID, &p.Reason, &createdAt); err != nil {
			return nil, err
		}
		p.CreatedAt = parseTime(createdAt)
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpsertIgnoredPath adds or updates a VFS path in the ignore list.
func (s *Store) UpsertIgnoredPath(ctx context.Context, p IgnoredPath) error {
	p.VFSPath = normalizeVFSPath(p.VFSPath)
	if p.VFSPath == "" {
		return errors.New("ignored vfs_path must not be empty")
	}
	p.LibraryID = NormalizeID(p.LibraryID)
	p.Reason = strings.TrimSpace(p.Reason)
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now().UTC()
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO ignored_paths(vfs_path, library_id, reason, created_at)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(vfs_path) DO UPDATE SET
			library_id=excluded.library_id,
			reason=excluded.reason,
			created_at=excluded.created_at`,
		p.VFSPath, p.LibraryID, p.Reason, formatTime(p.CreatedAt),
	)
	return err
}

// DeleteIgnoredPath removes a VFS path from the ignore list.
func (s *Store) DeleteIgnoredPath(ctx context.Context, vfsPath string) error {
	vfsPath = normalizeVFSPath(vfsPath)
	if vfsPath == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM ignored_paths WHERE vfs_path = ?`, vfsPath)
	return err
}

// IsPathIgnored reports whether vfsPath or any of its ancestor directories is ignored.
func (s *Store) IsPathIgnored(ctx context.Context, vfsPath string) (bool, error) {
	vfsPath = normalizeVFSPath(vfsPath)
	if vfsPath == "" {
		return false, nil
	}
	var exists int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM ignored_paths
		WHERE vfs_path = ?
		   OR (vfs_path = '/' AND substr(?, 1, 1) = '/')
		   OR (vfs_path != '' AND vfs_path != '/' AND substr(?, 1, length(vfs_path) + 1) = vfs_path || '/')
		LIMIT 1`,
		vfsPath, vfsPath, vfsPath,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

// ListIgnoredPathSet returns a set of all exact ignored VFS paths.
func (s *Store) ListIgnoredPathSet(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT vfs_path FROM ignored_paths`)
	if err != nil {
		return nil, fmt.Errorf("list ignored path set: %w", err)
	}
	defer rows.Close()

	set := make(map[string]struct{})
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		set[p] = struct{}{}
	}
	return set, rows.Err()
}

// ---------------------------------------------------------------------------
// Scan Errors
// ---------------------------------------------------------------------------

// ListScanErrors returns recorded scan errors ordered by most recent first,
// optionally filtered to a single libraryID.
func (s *Store) ListScanErrors(ctx context.Context, libraryID string) ([]ScanError, error) {
	var (
		rows *sql.Rows
		err  error
	)
	libraryID = NormalizeID(libraryID)
	if libraryID != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT vfs_path, library_id, stage, message, last_seen
			FROM scan_errors
			WHERE library_id = ?
			ORDER BY last_seen DESC, vfs_path ASC`,
			libraryID,
		)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT vfs_path, library_id, stage, message, last_seen
			FROM scan_errors
			ORDER BY last_seen DESC, vfs_path ASC`,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list scan errors: %w", err)
	}
	defer rows.Close()

	out := make([]ScanError, 0)
	for rows.Next() {
		var se ScanError
		var lastSeen string
		if err := rows.Scan(&se.VFSPath, &se.LibraryID, &se.Stage, &se.Message, &lastSeen); err != nil {
			return nil, err
		}
		se.LastSeen = parseTime(lastSeen)
		out = append(out, se)
	}
	return out, rows.Err()
}

// UpsertScanError records or updates a scan failure for a VFS path.
func (s *Store) UpsertScanError(ctx context.Context, se ScanError) error {
	se.VFSPath = normalizeVFSPath(se.VFSPath)
	if se.VFSPath == "" {
		return errors.New("scan error vfs_path must not be empty")
	}
	se.LibraryID = NormalizeID(se.LibraryID)
	se.Stage = strings.TrimSpace(se.Stage)
	se.Message = strings.TrimSpace(se.Message)
	if se.LastSeen.IsZero() {
		se.LastSeen = time.Now().UTC()
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO scan_errors(vfs_path, library_id, stage, message, last_seen)
		VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(vfs_path) DO UPDATE SET
			library_id=excluded.library_id,
			stage=excluded.stage,
			message=excluded.message,
			last_seen=excluded.last_seen`,
		se.VFSPath, se.LibraryID, se.Stage, se.Message, formatTime(se.LastSeen),
	)
	return err
}

// DeleteScanError deletes a recorded scan error for a VFS path.
func (s *Store) DeleteScanError(ctx context.Context, vfsPath string) error {
	vfsPath = normalizeVFSPath(vfsPath)
	if vfsPath == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM scan_errors WHERE vfs_path = ?`, vfsPath)
	return err
}

// ClearLibraryScanErrors removes all scan errors for libraryID, or all scan
// errors across every library when libraryID is empty.
func (s *Store) ClearLibraryScanErrors(ctx context.Context, libraryID string) error {
	libraryID = NormalizeID(libraryID)
	if libraryID == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM scan_errors`)
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM scan_errors WHERE library_id = ?`, libraryID)
	return err
}

// ---------------------------------------------------------------------------
// Admin Control Panel Queries
// ---------------------------------------------------------------------------

// QueryAdminMedia returns a paginated list of items enriched with image, media
// file, and subtitle summary columns for the admin media curation table.
func (s *Store) QueryAdminMedia(ctx context.Context, filter AdminMediaFilter) ([]AdminMediaRow, int, error) {
	var (
		where []string
		args  []any
	)

	if lid := NormalizeID(filter.LibraryID); lid != "" {
		where = append(where, `i.library_id = ?`)
		args = append(args, lid)
	}
	if typ := strings.TrimSpace(filter.Type); typ != "" {
		where = append(where, `LOWER(i.type) = LOWER(?)`)
		args = append(args, typ)
	}

	switch strings.ToLower(strings.TrimSpace(filter.Filter)) {
	case "", "all":
	case "missing_images":
		where = append(where, `NOT EXISTS (SELECT 1 FROM images img WHERE img.item_id = i.id AND LOWER(img.image_type) = 'primary')`)
	case "incomplete":
		where = append(where, `(TRIM(i.overview) = '' OR (i.type IN ('Movie', 'Series') AND i.year = 0))`)
	case "locked":
		where = append(where, `(TRIM(i.locked_fields) != '' OR EXISTS (SELECT 1 FROM images img WHERE img.item_id = i.id AND img.is_locked != 0))`)
	}

	if q := strings.TrimSpace(filter.Query); q != "" {
		like := "%" + escapeLike(strings.ToLower(q)) + "%"
		where = append(where, `(LOWER(i.name) LIKE ? ESCAPE '\' OR LOWER(i.original_title) LIKE ? ESCAPE '\' OR LOWER(i.sort_name) LIKE ? ESCAPE '\' OR LOWER(COALESCE(mf.vfs_path, '')) LIKE ? ESCAPE '\' OR LOWER(i.vfs_dir) LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like, like, like)
	}

	fromClause := `FROM items i LEFT JOIN media_files mf ON mf.item_id = i.id`
	whereClause := ""
	if len(where) > 0 {
		whereClause = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) `+fromClause+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count admin media: %w", err)
	}
	if total == 0 {
		return []AdminMediaRow{}, 0, nil
	}

	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}

	queryArgs := append([]any(nil), args...)
	queryArgs = append(queryArgs, limit, offset)

	query := `SELECT ` + itemSelectCols + `,
		EXISTS (SELECT 1 FROM images img WHERE img.item_id = i.id AND LOWER(img.image_type) = 'primary') AS has_primary,
		EXISTS (SELECT 1 FROM images img WHERE img.item_id = i.id AND LOWER(img.image_type) = 'backdrop') AS has_backdrop,
		COALESCE((SELECT img.tag FROM images img WHERE img.item_id = i.id AND LOWER(img.image_type) = 'primary' ORDER BY img.image_index ASC LIMIT 1), '') AS primary_tag,
		COALESCE(mf.vfs_path, '') AS vfs_path,
		COALESCE(mf.container, '') AS container,
		COALESCE(mf.size, 0) AS size,
		(SELECT COUNT(*) FROM subtitles sub WHERE sub.item_id = i.id) AS subtitle_count
		` + fromClause + whereClause + `
		ORDER BY i.sort_name COLLATE NOCASE ASC, i.season_number ASC, i.episode_number ASC, i.id ASC
		LIMIT ? OFFSET ?`

	rows, err := s.db.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query admin media: %w", err)
	}
	defer rows.Close()

	out := make([]AdminMediaRow, 0)
	for rows.Next() {
		var r AdminMediaRow
		var lockedRaw, dateCreated, updatedAt string
		var hasPrimary, hasBackdrop int
		if err := rows.Scan(
			&r.ID, &r.LibraryID, &r.ParentID, &r.SeriesID, &r.SeasonID, &r.Type,
			&r.Name, &r.OriginalTitle, &r.SortName, &r.Overview, &r.Year, &r.PremiereDate,
			&r.SeasonNumber, &r.EpisodeNumber, &r.CommunityRating, &r.OfficialRating,
			&r.TMDBID, &r.IMDBID, &r.NFOHash, &r.RuntimeTicks, &r.VFSDir,
			&lockedRaw, &r.MetadataSource,
			&dateCreated, &updatedAt,
			&hasPrimary, &hasBackdrop, &r.PrimaryTag, &r.VFSPath, &r.Container, &r.Size, &r.SubtitleCount,
		); err != nil {
			return nil, 0, err
		}
		r.LockedFields = parseLockedFields(lockedRaw)
		r.DateCreated = parseTime(dateCreated)
		r.UpdatedAt = parseTime(updatedAt)
		r.HasPrimary = hasPrimary != 0
		r.HasBackdrop = hasBackdrop != 0
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// GetAdminStats aggregates library item counts, curation problem counts
// (missing Primary poster and incomplete overview/year on Movies and Series,
// locked items across all types), scan errors, and ignored paths.
func (s *Store) GetAdminStats(ctx context.Context) (*AdminStats, error) {
	var st AdminStats

	if err := s.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN type = 'Movie' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'Series' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'Season' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'Episode' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type IN ('Movie', 'Series')
				AND NOT EXISTS (SELECT 1 FROM images img WHERE img.item_id = items.id AND LOWER(img.image_type) = 'primary')
				THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type IN ('Movie', 'Series')
				AND (TRIM(overview) = '' OR year = 0)
				THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN TRIM(locked_fields) != ''
				OR EXISTS (SELECT 1 FROM images img WHERE img.item_id = items.id AND img.is_locked != 0)
				THEN 1 ELSE 0 END), 0)
		FROM items`,
	).Scan(
		&st.Movies, &st.Series, &st.Seasons, &st.Episodes,
		&st.MissingImages, &st.IncompleteItems, &st.LockedItems,
	); err != nil {
		return nil, fmt.Errorf("query item stats: %w", err)
	}

	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_errors`).Scan(&st.ScanErrors); err != nil {
		return nil, fmt.Errorf("count scan errors: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ignored_paths`).Scan(&st.IgnoredPaths); err != nil {
		return nil, fmt.Errorf("count ignored paths: %w", err)
	}

	return &st, nil
}

// ListAllLocalImagePaths returns all non-empty local cached image paths currently
// referenced by images or people, for orphan image cache pruning.
func (s *Store) ListAllLocalImagePaths(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT local_path FROM images WHERE local_path != ''
		UNION
		SELECT local_image FROM people WHERE local_image != ''`,
	)
	if err != nil {
		return nil, fmt.Errorf("list local image paths: %w", err)
	}
	defer rows.Close()

	paths := make(map[string]struct{})
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if p != "" {
			paths[p] = struct{}{}
		}
	}
	return paths, rows.Err()
}

// GetMediaFileByVFSPathMap returns a map of vfs_path -> item_id for all indexed
// media files, used to render indexed badges in the read-only VFS browser.
func (s *Store) GetMediaFileByVFSPathMap(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT vfs_path, item_id FROM media_files`)
	if err != nil {
		return nil, fmt.Errorf("list media files by vfs path: %w", err)
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var vfsPath, itemID string
		if err := rows.Scan(&vfsPath, &itemID); err != nil {
			return nil, err
		}
		out[vfsPath] = itemID
	}
	return out, rows.Err()
}
