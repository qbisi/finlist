package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseEnvExpansionDefaultsAndConcurrency(t *testing.T) {
	t.Setenv("TEST_FINLIST_PASS", "s3cr3t-pass")
	t.Setenv("TEST_TMDB_KEY", "tmdb-abc-123")
	t.Setenv("TEST_OD_TOKEN", "od-refresh-xyz")
	t.Setenv("TEST_GD_SECRET", "gd-secret-999")

	yamlCfg := `
server:
  listen: "unix:///run/finlist/finlist.sock"
  data_dir: "/var/lib/finlist"
  log_http_compat: true
auth:
  password: "${TEST_FINLIST_PASS}"
tmdb:
  api_key: "${TEST_TMDB_KEY}"
mounts:
  - mount_path: "od-personal/"
    type: " OneDrive "
    client_id: "od-cid"
    refresh_token: "${TEST_OD_TOKEN}"
  - name: "gd-main"
    mount_path: "/gd"
    type: "GDRIVE"
    proxy: false
    client_id: "gd-cid"
    client_secret: "${TEST_GD_SECRET}"
    refresh_token: "gd-rt"
  - name: "union-media"
    mount_path: "/alias-media"
    type: "alias"
    targets:
      - "/od-personal/Media"
      - "/gd/Media"
  - name: "dev-local"
    mount_path: "/local"
    type: "local"
    root_dir: "/tmp/media"
    cache_ttl: 2m
    link_ttl: 10m
    qps: 12.5
libraries:
  - name: "Movies"
    type: "MOVIES"
    paths:
      - "alias-media/movies/"
  - name: "TV Shows"
    type: "tvshows"
    paths:
      - "/alias-media/tv"
    scan_concurrency: 4
`

	cfg, err := Parse([]byte(yamlCfg))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	// Server defaults + overrides
	if cfg.Server.Listen != "unix:///run/finlist/finlist.sock" {
		t.Fatalf("unexpected listen: %q", cfg.Server.Listen)
	}
	if cfg.Server.ServerName != "finlist" || cfg.Server.CacheDir != "./cache" || cfg.Server.FFprobePath != "ffprobe" || cfg.Server.LogLevel != "info" {
		t.Fatalf("unexpected server defaults: %+v", cfg.Server)
	}
	if !cfg.Server.LogHTTPCompat {
		t.Fatal("expected LogHTTPCompat=true")
	}
	if got := cfg.DBPath(); got != filepath.Join("/var/lib/finlist", "finlist.db") {
		t.Fatalf("unexpected DBPath: %q", got)
	}

	// Auth & TMDB env expansion + defaults
	if cfg.Auth.Username != "admin" || cfg.Auth.Password != "s3cr3t-pass" {
		t.Fatalf("unexpected auth config: %+v", cfg.Auth)
	}
	if cfg.TMDB.APIKey != "tmdb-abc-123" || cfg.TMDB.Language != "zh-CN" || cfg.TMDB.FallbackLanguage != "en-US" {
		t.Fatalf("unexpected tmdb config: %+v", cfg.TMDB)
	}
	if cfg.TMDB.BaseURL != "https://api.themoviedb.org/3" || cfg.TMDB.ImageBaseURL != "https://image.tmdb.org/t/p" {
		t.Fatalf("unexpected tmdb URLs: %+v", cfg.TMDB)
	}

	// Mounts defaults
	if len(cfg.Mounts) != 4 {
		t.Fatalf("expected 4 mounts, got %d", len(cfg.Mounts))
	}
	od := cfg.Mounts[0]
	if od.Name != "od-personal" || od.MountPath != "/od-personal" || od.Type != "onedrive" {
		t.Fatalf("unexpected onedrive normalized fields: %+v", od)
	}
	if od.RefreshToken != "od-refresh-xyz" || od.Region != "global" || od.RootPath != "/" {
		t.Fatalf("unexpected onedrive defaults: %+v", od)
	}
	if od.CacheTTL != 5*time.Minute || od.LinkTTL != 35*time.Minute || od.QPS != 4 {
		t.Fatalf("unexpected onedrive timing defaults: %+v", od)
	}

	gd := cfg.Mounts[1]
	if gd.Type != "gdrive" || !gd.Proxy || gd.RootFolderID != "root" || gd.LinkTTL != 45*time.Minute || gd.ClientSecret != "gd-secret-999" {
		t.Fatalf("unexpected gdrive defaults (Proxy must be forced true): %+v", gd)
	}

	al := cfg.Mounts[2]
	if al.Policy != "first" || len(al.Targets) != 2 {
		t.Fatalf("unexpected alias defaults: %+v", al)
	}

	loc := cfg.Mounts[3]
	if loc.CacheTTL != 2*time.Minute || loc.LinkTTL != 10*time.Minute || loc.QPS != 12.5 {
		t.Fatalf("expected custom TTL/QPS preserved: %+v", loc)
	}

	// Libraries defaults & explicit manual scan_concurrency
	if len(cfg.Libraries) != 2 {
		t.Fatalf("expected 2 libraries, got %d", len(cfg.Libraries))
	}
	if cfg.Libraries[0].Type != "movies" || cfg.Libraries[0].ScanConcurrency != 2 || cfg.Libraries[0].Paths[0] != "/alias-media/movies" {
		t.Fatalf("unexpected library[0]: %+v", cfg.Libraries[0])
	}
	if cfg.Libraries[1].Type != "tvshows" || cfg.Libraries[1].ScanConcurrency != 4 {
		t.Fatalf("unexpected library[1]: %+v", cfg.Libraries[1])
	}
}

func TestParseEmptyConfigAppliesDefaults(t *testing.T) {
	cfg, err := Parse([]byte("{}"))
	if err != nil {
		t.Fatalf("Parse empty config failed: %v", err)
	}
	if cfg.Server.Listen != "127.0.0.1:8096" || cfg.Server.DataDir != "./data" || cfg.Auth.Username != "admin" {
		t.Fatalf("unexpected empty config defaults: %+v", cfg)
	}
}

func TestParseUnsetEnvExpandsToEmpty(t *testing.T) {
	cfg, err := Parse([]byte(`
tmdb:
  api_key: "${DEFINITELY_UNSET_FINLIST_VAR_XYZ}"
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.TMDB.APIKey != "" {
		t.Fatalf("expected empty api_key for unset env var, got %q", cfg.TMDB.APIKey)
	}
}

func TestLoadFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `
mounts:
  - name: "gd-sa"
    mount_path: "/gd-sa"
    type: "gdrive"
    service_account_file: "/etc/finlist/sa.json"
libraries:
  - name: "Films"
    type: "movies"
    paths: ["/gd-sa"]
    scan_concurrency: -3
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Mounts[0].ServiceAccountFile != "/etc/finlist/sa.json" || !cfg.Mounts[0].Proxy {
		t.Fatalf("unexpected service account gdrive mount: %+v", cfg.Mounts[0])
	}
	if cfg.Libraries[0].ScanConcurrency != 2 {
		t.Fatalf("expected negative scan_concurrency normalized to default 2, got %d", cfg.Libraries[0].ScanConcurrency)
	}

	if _, err := Load(filepath.Join(dir, "nonexistent.yaml")); err == nil {
		t.Fatal("expected error loading nonexistent file")
	}
}

func TestParseDynamicOAuthMountsWithoutRefreshToken(t *testing.T) {
	yamlCfg := `
mounts:
  - name: "od-dynamic"
    mount_path: "/od"
    type: "onedrive"
    client_id: "od-client-id"
  - name: "sp-dynamic"
    mount_path: "/sp"
    type: "onedrive"
    client_id: "sp-client-id"
    is_sharepoint: true
    site_id: "site-abc"
  - name: "gd-dynamic"
    mount_path: "/gd"
    type: "gdrive"
    client_id: "gd-client-id"
    client_secret: "gd-client-secret"
  - name: "c189-personal"
    mount_path: "/189"
    type: "189pc"
  - name: "c189-family"
    mount_path: "/189-family"
    type: "189PC"
    cloud_type: "FAMILY"
    proxy: true
  - name: "c189-custom"
    mount_path: "/189-custom"
    type: "189pc"
    cloud_type: "family"
    family_id: "998877"
    root_folder_id: "-11"
    link_ttl: 5m
`
	cfg, err := Parse([]byte(yamlCfg))
	if err != nil {
		t.Fatalf("Parse dynamic OAuth mounts without refresh_token failed: %v", err)
	}
	if len(cfg.Mounts) != 6 {
		t.Fatalf("expected 6 mounts, got %d", len(cfg.Mounts))
	}
	for _, m := range cfg.Mounts {
		if m.RefreshToken != "" {
			t.Fatalf("expected empty RefreshToken for %q, got %q", m.Name, m.RefreshToken)
		}
	}

	cPersonal := cfg.Mounts[3]
	if cPersonal.Type != "189pc" || cPersonal.CloudType != "personal" || cPersonal.RootFolderID != "-11" ||
		cPersonal.LinkTTL != 10*time.Minute || cPersonal.Proxy {
		t.Fatalf("unexpected 189pc personal defaults: %+v", cPersonal)
	}

	cFamily := cfg.Mounts[4]
	if cFamily.Type != "189pc" || cFamily.CloudType != "family" || cFamily.RootFolderID != "" ||
		cFamily.LinkTTL != 10*time.Minute || !cFamily.Proxy || cFamily.FamilyID != "" {
		t.Fatalf("unexpected 189pc family defaults: %+v", cFamily)
	}

	cCustom := cfg.Mounts[5]
	if cCustom.Type != "189pc" || cCustom.CloudType != "family" || cCustom.FamilyID != "998877" ||
		cCustom.RootFolderID != "" || cCustom.LinkTTL != 5*time.Minute {
		t.Fatalf("unexpected 189pc custom config: %+v", cCustom)
	}
}

func TestConfigValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "invalid yaml",
			yaml:    "server: [unclosed",
			wantErr: "parse config yaml",
		},
		{
			name: "empty mount name on root path",
			yaml: `
mounts:
  - mount_path: "/"
    type: "local"
    root_dir: "/tmp"
`,
			wantErr: "mount name must not be empty",
		},
		{
			name: "duplicate mount name",
			yaml: `
mounts:
  - name: "dup"
    mount_path: "/a"
    type: "local"
    root_dir: "/tmp/a"
  - name: "dup"
    mount_path: "/b"
    type: "local"
    root_dir: "/tmp/b"
`,
			wantErr: "duplicate mount name",
		},
		{
			name: "duplicate mount path",
			yaml: `
mounts:
  - name: "a"
    mount_path: "/same"
    type: "local"
    root_dir: "/tmp/a"
  - name: "b"
    mount_path: "same/"
    type: "local"
    root_dir: "/tmp/b"
`,
			wantErr: "duplicate mount_path",
		},
		{
			name: "unsupported mount type",
			yaml: `
mounts:
  - name: "s3"
    mount_path: "/s3"
    type: "s3"
`,
			wantErr: "unsupported type",
		},
		{
			name: "onedrive missing client_id",
			yaml: `
mounts:
  - name: "od"
    mount_path: "/od"
    type: "onedrive"
    refresh_token: "rt"
`,
			wantErr: "requires client_id",
		},
		{
			name: "onedrive sharepoint missing site_id",
			yaml: `
mounts:
  - name: "sp"
    mount_path: "/sp"
    type: "onedrive"
    client_id: "cid"
    is_sharepoint: true
`,
			wantErr: "requires site_id",
		},
		{
			name: "gdrive missing client_secret",
			yaml: `
mounts:
  - name: "gd"
    mount_path: "/gd"
    type: "gdrive"
    client_id: "cid"
`,
			wantErr: "requires client_id and client_secret",
		},
		{
			name: "gdrive missing client_id",
			yaml: `
mounts:
  - name: "gd"
    mount_path: "/gd"
    type: "gdrive"
    client_secret: "csec"
`,
			wantErr: "requires client_id and client_secret",
		},
		{
			name: "189pc invalid cloud_type",
			yaml: `
mounts:
  - name: "c189"
    mount_path: "/189"
    type: "189pc"
    cloud_type: "enterprise"
`,
			wantErr: "unsupported cloud_type",
		},
		{
			name: "alias missing targets",
			yaml: `
mounts:
  - name: "al"
    mount_path: "/al"
    type: "alias"
`,
			wantErr: "requires at least one target",
		},
		{
			name: "alias unsupported policy",
			yaml: `
mounts:
  - name: "al"
    mount_path: "/al"
    type: "alias"
    targets: ["/a"]
    policy: "roundrobin"
`,
			wantErr: "unsupported policy",
		},
		{
			name: "local missing root_dir",
			yaml: `
mounts:
  - name: "loc"
    mount_path: "/loc"
    type: "local"
`,
			wantErr: "requires root_dir",
		},
		{
			name: "library empty name",
			yaml: `
libraries:
  - type: "movies"
    paths: ["/m"]
`,
			wantErr: "library name must not be empty",
		},
		{
			name: "duplicate library name",
			yaml: `
libraries:
  - name: "Movies"
    type: "movies"
    paths: ["/m1"]
  - name: "Movies"
    type: "movies"
    paths: ["/m2"]
`,
			wantErr: "duplicate library name",
		},
		{
			name: "invalid library type",
			yaml: `
libraries:
  - name: "Music"
    type: "music"
    paths: ["/music"]
`,
			wantErr: "must have type movies or tvshows",
		},
		{
			name: "library empty paths",
			yaml: `
libraries:
  - name: "Empty"
    type: "movies"
    paths: []
`,
			wantErr: "must have at least one path",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}
