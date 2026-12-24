package config

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the root configuration for finlist.
type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Auth      AuthConfig      `yaml:"auth"`
	TMDB      TMDBConfig      `yaml:"tmdb"`
	Mounts    []MountConfig   `yaml:"mounts"`
	Libraries []LibraryConfig `yaml:"libraries"`
}

type ServerConfig struct {
	Listen        string `yaml:"listen"`
	ServerName    string `yaml:"server_name"`
	ServerID      string `yaml:"server_id"`
	DataDir       string `yaml:"data_dir"`
	CacheDir      string `yaml:"cache_dir"`
	WebDir        string `yaml:"web_dir"`
	FFprobePath   string `yaml:"ffprobe_path"`
	LogHTTPCompat bool   `yaml:"log_http_compat"`
	LogLevel      string `yaml:"log_level"`
}

type AuthConfig struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type TMDBConfig struct {
	APIKey           string `yaml:"api_key"`
	Language         string `yaml:"language"`
	FallbackLanguage string `yaml:"fallback_language"`
	BaseURL          string `yaml:"base_url"`
	ImageBaseURL     string `yaml:"image_base_url"`
}

type MountConfig struct {
	Name      string        `yaml:"name"`
	MountPath string        `yaml:"mount_path"`
	Type      string        `yaml:"type"` // onedrive | gdrive | 189pc | alias | local
	CacheTTL  time.Duration `yaml:"cache_ttl"`
	LinkTTL   time.Duration `yaml:"link_ttl"`
	Proxy     bool          `yaml:"proxy"`
	QPS       float64       `yaml:"qps"`

	// OneDrive
	Region       string `yaml:"region"`
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
	RefreshToken string `yaml:"refresh_token"`
	RedirectURI  string `yaml:"redirect_uri"`
	RootPath     string `yaml:"root_path"`
	IsSharePoint bool   `yaml:"is_sharepoint"`
	SiteID       string `yaml:"site_id"`
	CustomHost   string `yaml:"custom_host"`

	// Google Drive & Tianyi Cloud Drive (189pc)
	RootFolderID       string `yaml:"root_folder_id"`
	ServiceAccountFile string `yaml:"service_account_file"`

	// Tianyi Cloud Drive (189pc)
	CloudType string `yaml:"cloud_type"` // personal (default) | family
	FamilyID  string `yaml:"family_id"`  // optional; auto-resolved if cloud_type == "family" and empty

	// Alias
	Targets []string `yaml:"targets"`
	Policy  string   `yaml:"policy"` // first | random

	// Local (dev/test)
	RootDir string `yaml:"root_dir"`
}

type LibraryConfig struct {
	Name            string   `yaml:"name"`
	Type            string   `yaml:"type"` // movies | tvshows
	Paths           []string `yaml:"paths"`
	ScanConcurrency int      `yaml:"scan_concurrency"` // manual scan worker concurrency cap (default 2)
}

// Load reads, expands environment variables, applies defaults, and validates a YAML config file.
func Load(filePath string) (*Config, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", filePath, err)
	}
	return Parse(raw)
}

// Parse parses YAML bytes with ${ENV} expansion, defaults, and validation.
func Parse(raw []byte) (*Config, error) {
	expanded := os.Expand(string(raw), func(key string) string {
		if val, ok := os.LookupEnv(key); ok {
			return val
		}
		return ""
	})
	var cfg Config
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return nil, fmt.Errorf("parse config yaml: %w", err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Server.Listen == "" {
		c.Server.Listen = "127.0.0.1:8096"
	}
	if c.Server.ServerName == "" {
		c.Server.ServerName = "finlist"
	}
	if c.Server.DataDir == "" {
		c.Server.DataDir = "./data"
	}
	if c.Server.CacheDir == "" {
		c.Server.CacheDir = "./cache"
	}
	if c.Server.FFprobePath == "" {
		c.Server.FFprobePath = "ffprobe"
	}
	if c.Server.LogLevel == "" {
		c.Server.LogLevel = "info"
	}
	if c.Auth.Username == "" {
		c.Auth.Username = "admin"
	}
	if c.TMDB.Language == "" {
		c.TMDB.Language = "zh-CN"
	}
	if c.TMDB.FallbackLanguage == "" {
		c.TMDB.FallbackLanguage = "en-US"
	}
	if c.TMDB.BaseURL == "" {
		c.TMDB.BaseURL = "https://api.themoviedb.org/3"
	}
	if c.TMDB.ImageBaseURL == "" {
		c.TMDB.ImageBaseURL = "https://image.tmdb.org/t/p"
	}
	for i := range c.Mounts {
		m := &c.Mounts[i]
		m.Type = strings.ToLower(strings.TrimSpace(m.Type))
		m.MountPath = cleanVFSPath(m.MountPath)
		if m.Name == "" {
			m.Name = strings.Trim(m.MountPath, "/")
		}
		if m.CacheTTL <= 0 {
			m.CacheTTL = 5 * time.Minute
		}
		if m.LinkTTL <= 0 {
			switch m.Type {
			case "gdrive":
				m.LinkTTL = 45 * time.Minute
			case "189pc":
				m.LinkTTL = 10 * time.Minute
			default:
				m.LinkTTL = 35 * time.Minute
			}
		}
		if m.QPS <= 0 {
			m.QPS = 4
		}
		switch m.Type {
		case "onedrive":
			if m.Region == "" {
				m.Region = "global"
			}
			if m.RootPath == "" {
				m.RootPath = "/"
			}
		case "gdrive":
			m.Proxy = true // Google Drive requires Authorization header on alt=media
			if m.RootFolderID == "" {
				m.RootFolderID = "root"
			}
		case "189pc":
			m.CloudType = strings.ToLower(strings.TrimSpace(m.CloudType))
			if m.CloudType == "" {
				m.CloudType = "personal"
			}
			m.FamilyID = strings.TrimSpace(m.FamilyID)
			m.RootFolderID = strings.TrimSpace(m.RootFolderID)
			if m.CloudType == "personal" && m.RootFolderID == "" {
				m.RootFolderID = "-11"
			}
			if m.CloudType == "family" && m.RootFolderID == "-11" {
				m.RootFolderID = ""
			}
		case "alias":
			if m.Policy == "" {
				m.Policy = "first"
			}
		}
	}
	for i := range c.Libraries {
		lib := &c.Libraries[i]
		lib.Type = strings.ToLower(strings.TrimSpace(lib.Type))
		if lib.ScanConcurrency <= 0 {
			lib.ScanConcurrency = 2
		}
		for j, p := range lib.Paths {
			lib.Paths[j] = cleanVFSPath(p)
		}
	}
}

func (c *Config) Validate() error {
	seenNames := make(map[string]struct{}, len(c.Mounts))
	seenPaths := make(map[string]struct{}, len(c.Mounts))
	for _, m := range c.Mounts {
		if m.Name == "" {
			return errors.New("mount name must not be empty")
		}
		if _, dup := seenNames[m.Name]; dup {
			return fmt.Errorf("duplicate mount name: %s", m.Name)
		}
		seenNames[m.Name] = struct{}{}

		if m.MountPath == "" || !strings.HasPrefix(m.MountPath, "/") {
			return fmt.Errorf("mount %q has invalid mount_path %q", m.Name, m.MountPath)
		}
		if _, dup := seenPaths[m.MountPath]; dup {
			return fmt.Errorf("duplicate mount_path: %s", m.MountPath)
		}
		seenPaths[m.MountPath] = struct{}{}

		switch m.Type {
		case "onedrive":
			if m.ClientID == "" {
				return fmt.Errorf("onedrive mount %q requires client_id", m.Name)
			}
			if m.IsSharePoint && m.SiteID == "" {
				return fmt.Errorf("onedrive sharepoint mount %q requires site_id", m.Name)
			}
		case "gdrive":
			if m.ServiceAccountFile == "" {
				if m.ClientID == "" || m.ClientSecret == "" {
					return fmt.Errorf("gdrive mount %q requires client_id and client_secret (or service_account_file)", m.Name)
				}
			}
		case "189pc":
			if m.CloudType != "personal" && m.CloudType != "family" {
				return fmt.Errorf("189pc mount %q has unsupported cloud_type %q (must be personal or family)", m.Name, m.CloudType)
			}
		case "alias":
			if len(m.Targets) == 0 {
				return fmt.Errorf("alias mount %q requires at least one target", m.Name)
			}
			if m.Policy != "first" && m.Policy != "random" {
				return fmt.Errorf("alias mount %q has unsupported policy %q", m.Name, m.Policy)
			}
		case "local":
			if m.RootDir == "" {
				return fmt.Errorf("local mount %q requires root_dir", m.Name)
			}
		default:
			return fmt.Errorf("mount %q has unsupported type %q", m.Name, m.Type)
		}
	}

	seenLibs := make(map[string]struct{}, len(c.Libraries))
	for _, lib := range c.Libraries {
		if lib.Name == "" {
			return errors.New("library name must not be empty")
		}
		if _, dup := seenLibs[lib.Name]; dup {
			return fmt.Errorf("duplicate library name: %s", lib.Name)
		}
		seenLibs[lib.Name] = struct{}{}
		if lib.Type != "movies" && lib.Type != "tvshows" {
			return fmt.Errorf("library %q must have type movies or tvshows, got %q", lib.Name, lib.Type)
		}
		if len(lib.Paths) == 0 {
			return fmt.Errorf("library %q must have at least one path", lib.Name)
		}
	}
	return nil
}

// DBPath returns the SQLite database file path inside DataDir.
func (c *Config) DBPath() string {
	return filepath.Join(c.Server.DataDir, "finlist.db")
}

func cleanVFSPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}
