package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// Store wraps SQLite persistence for finlist.
type Store struct {
	db *sql.DB
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS server_meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	name TEXT UNIQUE NOT NULL,
	password_hash TEXT NOT NULL,
	is_admin INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
	token TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	device_id TEXT NOT NULL,
	device_name TEXT NOT NULL,
	client_name TEXT NOT NULL,
	client_version TEXT NOT NULL,
	last_activity TEXT NOT NULL,
	created_at TEXT NOT NULL,
	FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);

CREATE TABLE IF NOT EXISTS oauth_tokens (
	mount_name TEXT PRIMARY KEY,
	seed_hash TEXT NOT NULL,
	refresh_token TEXT NOT NULL,
	access_token TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS libraries (
	id TEXT PRIMARY KEY,
	name TEXT UNIQUE NOT NULL,
	collection_type TEXT NOT NULL,
	vfs_paths_json TEXT NOT NULL,
	source TEXT NOT NULL DEFAULT 'config',
	scan_concurrency INTEGER NOT NULL DEFAULT 2,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS items (
	id TEXT PRIMARY KEY,
	library_id TEXT NOT NULL,
	parent_id TEXT NOT NULL,
	series_id TEXT NOT NULL DEFAULT '',
	season_id TEXT NOT NULL DEFAULT '',
	type TEXT NOT NULL,
	name TEXT NOT NULL,
	original_title TEXT NOT NULL DEFAULT '',
	sort_name TEXT NOT NULL,
	overview TEXT NOT NULL DEFAULT '',
	year INTEGER NOT NULL DEFAULT 0,
	premiere_date TEXT NOT NULL DEFAULT '',
	season_number INTEGER NOT NULL DEFAULT 0,
	episode_number INTEGER NOT NULL DEFAULT 0,
	community_rating REAL NOT NULL DEFAULT 0,
	official_rating TEXT NOT NULL DEFAULT '',
	tmdb_id TEXT NOT NULL DEFAULT '',
	imdb_id TEXT NOT NULL DEFAULT '',
	nfo_hash TEXT NOT NULL DEFAULT '',
	runtime_ticks INTEGER NOT NULL DEFAULT 0,
	vfs_dir TEXT NOT NULL DEFAULT '',
	locked_fields TEXT NOT NULL DEFAULT '',
	metadata_source TEXT NOT NULL DEFAULT '',
	date_created TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	FOREIGN KEY(library_id) REFERENCES libraries(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_items_library_type ON items(library_id, type);
CREATE INDEX IF NOT EXISTS idx_items_parent ON items(parent_id);
CREATE INDEX IF NOT EXISTS idx_items_series ON items(series_id, season_number, episode_number);
CREATE INDEX IF NOT EXISTS idx_items_season ON items(season_id);
CREATE INDEX IF NOT EXISTS idx_items_tmdb ON items(tmdb_id);
CREATE INDEX IF NOT EXISTS idx_items_sort ON items(sort_name);

CREATE TABLE IF NOT EXISTS media_files (
	item_id TEXT PRIMARY KEY,
	vfs_path TEXT UNIQUE NOT NULL,
	fingerprint TEXT NOT NULL,
	size INTEGER NOT NULL,
	mod_time TEXT NOT NULL,
	etag TEXT NOT NULL DEFAULT '',
	container TEXT NOT NULL,
	bitrate INTEGER NOT NULL DEFAULT 0,
	streams_json TEXT NOT NULL DEFAULT '[]',
	chapters_json TEXT NOT NULL DEFAULT '[]',
	updated_at TEXT NOT NULL,
	FOREIGN KEY(item_id) REFERENCES items(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS subtitles (
	id TEXT PRIMARY KEY,
	item_id TEXT NOT NULL,
	stream_index INTEGER NOT NULL,
	vfs_path TEXT NOT NULL,
	format TEXT NOT NULL,
	language TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	is_default INTEGER NOT NULL DEFAULT 0,
	is_forced INTEGER NOT NULL DEFAULT 0,
	fingerprint TEXT NOT NULL,
	FOREIGN KEY(item_id) REFERENCES items(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_subtitles_item ON subtitles(item_id);

CREATE TABLE IF NOT EXISTS images (
	id TEXT PRIMARY KEY,
	item_id TEXT NOT NULL,
	image_type TEXT NOT NULL,
	image_index INTEGER NOT NULL DEFAULT 0,
	tag TEXT NOT NULL,
	source_type TEXT NOT NULL,
	source_ref TEXT NOT NULL,
	local_path TEXT NOT NULL DEFAULT '',
	width INTEGER NOT NULL DEFAULT 0,
	height INTEGER NOT NULL DEFAULT 0,
	blur_hash TEXT NOT NULL DEFAULT '',
	is_locked INTEGER NOT NULL DEFAULT 0,
	UNIQUE(item_id, image_type, image_index),
	FOREIGN KEY(item_id) REFERENCES items(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_images_item ON images(item_id, image_type);

CREATE TABLE IF NOT EXISTS genres (
	id TEXT PRIMARY KEY,
	name TEXT UNIQUE NOT NULL
);

CREATE TABLE IF NOT EXISTS item_genres (
	item_id TEXT NOT NULL,
	genre_id TEXT NOT NULL,
	PRIMARY KEY(item_id, genre_id),
	FOREIGN KEY(item_id) REFERENCES items(id) ON DELETE CASCADE,
	FOREIGN KEY(genre_id) REFERENCES genres(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS people (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	tmdb_id TEXT NOT NULL DEFAULT '',
	image_url TEXT NOT NULL DEFAULT '',
	local_image TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_people_name ON people(name);

CREATE TABLE IF NOT EXISTS item_people (
	item_id TEXT NOT NULL,
	person_id TEXT NOT NULL,
	role TEXT NOT NULL DEFAULT '',
	type TEXT NOT NULL DEFAULT 'Actor',
	sort_order INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(item_id, person_id, type, role),
	FOREIGN KEY(item_id) REFERENCES items(id) ON DELETE CASCADE,
	FOREIGN KEY(person_id) REFERENCES people(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS user_item_data (
	user_id TEXT NOT NULL,
	item_id TEXT NOT NULL,
	played INTEGER NOT NULL DEFAULT 0,
	play_count INTEGER NOT NULL DEFAULT 0,
	playback_position_ticks INTEGER NOT NULL DEFAULT 0,
	is_favorite INTEGER NOT NULL DEFAULT 0,
	last_played_date TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(user_id, item_id),
	FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE,
	FOREIGN KEY(item_id) REFERENCES items(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_user_item_last_played ON user_item_data(user_id, last_played_date);

CREATE TABLE IF NOT EXISTS display_preferences (
	user_id TEXT NOT NULL,
	client TEXT NOT NULL,
	pref_id TEXT NOT NULL,
	custom_prefs_json TEXT NOT NULL DEFAULT '{}',
	PRIMARY KEY(user_id, client, pref_id),
	FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS ignored_paths (
	vfs_path TEXT PRIMARY KEY,
	library_id TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS scan_errors (
	vfs_path TEXT PRIMARY KEY,
	library_id TEXT NOT NULL,
	stage TEXT NOT NULL,
	message TEXT NOT NULL,
	last_seen TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_scan_errors_library ON scan_errors(library_id);
`

type columnMigration struct {
	table      string
	column     string
	definition string
}

var columnMigrations = []columnMigration{
	{table: "libraries", column: "source", definition: "source TEXT NOT NULL DEFAULT 'config'"},
	{table: "libraries", column: "scan_concurrency", definition: "scan_concurrency INTEGER NOT NULL DEFAULT 2"},
	{table: "items", column: "locked_fields", definition: "locked_fields TEXT NOT NULL DEFAULT ''"},
	{table: "items", column: "metadata_source", definition: "metadata_source TEXT NOT NULL DEFAULT ''"},
	{table: "images", column: "is_locked", definition: "is_locked INTEGER NOT NULL DEFAULT 0"},
}

// migrateColumns idempotently adds newly introduced columns to existing SQLite tables
// without losing data.
func migrateColumns(sqlDB *sql.DB) error {
	existing := make(map[string]map[string]bool)

	for _, m := range columnMigrations {
		cols, ok := existing[m.table]
		if !ok {
			var err error
			cols, err = listTableColumns(sqlDB, m.table)
			if err != nil {
				return fmt.Errorf("inspect table %s columns: %w", m.table, err)
			}
			existing[m.table] = cols
		}
		if cols[m.column] {
			continue
		}
		stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", m.table, m.definition)
		if _, err := sqlDB.Exec(stmt); err != nil {
			return fmt.Errorf("add column %s.%s: %w", m.table, m.column, err)
		}
		cols[m.column] = true
	}
	return nil
}

func listTableColumns(sqlDB *sql.DB, table string) (map[string]bool, error) {
	rows, err := sqlDB.Query(fmt.Sprintf("PRAGMA table_info(%s);", table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols := make(map[string]bool)
	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cols, nil
}

// Open creates parent directories, opens the SQLite database in WAL mode, and runs migrations.
func Open(dbPath string) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
	}
	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	// Single connection serializes writers cleanly and avoids SQLITE_BUSY under WAL.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	}
	for _, p := range pragmas {
		if _, err := sqlDB.Exec(p); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("apply pragma %q: %w", p, err)
		}
	}

	if _, err := sqlDB.Exec(schemaSQL); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("migrate sqlite schema: %w", err)
	}
	if err := migrateColumns(sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("migrate sqlite columns: %w", err)
	}
	return &Store{db: sqlDB}, nil
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// EnsureServerID returns the persisted 32-hex server ID, generating or saving preferredID if needed.
func (s *Store) EnsureServerID(ctx context.Context, preferredID string) (string, error) {
	if preferredID != "" {
		norm := NormalizeID(preferredID)
		_, err := s.db.ExecContext(ctx, `INSERT INTO server_meta(key, value) VALUES('server_id', ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, norm)
		return norm, err
	}
	var existing string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM server_meta WHERE key = 'server_id'`).Scan(&existing)
	if err == nil && existing != "" {
		return existing, nil
	}
	id := NewID()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO server_meta(key, value) VALUES('server_id', ?)`, id); err != nil {
		return "", err
	}
	return id, nil
}
