package db

import (
	"strings"
	"time"
)

const (
	LibrarySourceConfig = "config"
	LibrarySourcePanel  = "panel"
)

type User struct {
	ID           string
	Name         string
	PasswordHash string
	IsAdmin      bool
	CreatedAt    time.Time
}

type Session struct {
	Token         string
	UserID        string
	DeviceID      string
	DeviceName    string
	ClientName    string
	ClientVersion string
	LastActivity  time.Time
	CreatedAt     time.Time
}

type OAuthToken struct {
	MountName    string
	SeedHash     string
	RefreshToken string
	AccessToken  string
	ExpiresAt    time.Time
	UpdatedAt    time.Time
}

type Library struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	CollectionType  string    `json:"collection_type"` // "movies" | "tvshows"
	VFSPaths        []string  `json:"vfs_paths"`
	Source          string    `json:"source"`           // "config" | "panel"
	ScanConcurrency int       `json:"scan_concurrency"` // 1..8, default 2
	CreatedAt       time.Time `json:"created_at"`
}

type Item struct {
	ID              string    `json:"id"`
	LibraryID       string    `json:"library_id"`
	ParentID        string    `json:"parent_id"`
	SeriesID        string    `json:"series_id"`
	SeasonID        string    `json:"season_id"`
	Type            string    `json:"type"` // "Movie" | "Series" | "Season" | "Episode"
	Name            string    `json:"name"`
	OriginalTitle   string    `json:"original_title"`
	SortName        string    `json:"sort_name"`
	Overview        string    `json:"overview"`
	Year            int       `json:"year"`
	PremiereDate    string    `json:"premiere_date"` // YYYY-MM-DD
	SeasonNumber    int       `json:"season_number"`
	EpisodeNumber   int       `json:"episode_number"`
	CommunityRating float64   `json:"community_rating"`
	OfficialRating  string    `json:"official_rating"`
	TMDBID          string    `json:"tmdb_id"`
	IMDBID          string    `json:"imdb_id"`
	NFOHash         string    `json:"nfo_hash"`
	RuntimeTicks    int64     `json:"runtime_ticks"`
	VFSDir          string    `json:"vfs_dir"`
	LockedFields    []string  `json:"locked_fields"`
	MetadataSource  string    `json:"metadata_source"`
	DateCreated     time.Time `json:"date_created"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// HasLockedField reports whether field (case-insensitive) is present in LockedFields.
func (it Item) HasLockedField(field string) bool {
	target := strings.ToLower(strings.TrimSpace(field))
	if target == "" {
		return false
	}
	for _, f := range it.LockedFields {
		if strings.ToLower(strings.TrimSpace(f)) == target {
			return true
		}
	}
	return false
}

type MediaStreamInfo struct {
	Type           string  `json:"Type"` // Video | Audio | Subtitle
	Index          int     `json:"Index"`
	Codec          string  `json:"Codec,omitempty"`
	Profile        string  `json:"Profile,omitempty"`
	Language       string  `json:"Language,omitempty"`
	Title          string  `json:"Title,omitempty"`
	DisplayTitle   string  `json:"DisplayTitle,omitempty"`
	Width          int     `json:"Width,omitempty"`
	Height         int     `json:"Height,omitempty"`
	BitRate        int     `json:"BitRate,omitempty"`
	BitDepth       int     `json:"BitDepth,omitempty"`
	Channels       int     `json:"Channels,omitempty"`
	SampleRate     int     `json:"SampleRate,omitempty"`
	AverageFPS     float64 `json:"AverageFrameRate,omitempty"`
	RealFPS        float64 `json:"RealFrameRate,omitempty"`
	AspectRatio    string  `json:"AspectRatio,omitempty"`
	VideoRange     string  `json:"VideoRange,omitempty"`
	VideoRangeType string  `json:"VideoRangeType,omitempty"`
	IsDefault      bool    `json:"IsDefault,omitempty"`
	IsForced       bool    `json:"IsForced,omitempty"`
	IsExternal     bool    `json:"IsExternal,omitempty"`
}

type ChapterInfo struct {
	StartPositionTicks int64  `json:"StartPositionTicks"`
	Name               string `json:"Name"`
}

type MediaFile struct {
	ItemID      string            `json:"item_id"`
	VFSPath     string            `json:"vfs_path"`
	Fingerprint string            `json:"fingerprint"`
	Size        int64             `json:"size"`
	ModTime     time.Time         `json:"mod_time"`
	ETag        string            `json:"etag"`
	Container   string            `json:"container"`
	Bitrate     int               `json:"bitrate"`
	Streams     []MediaStreamInfo `json:"streams"`
	Chapters    []ChapterInfo     `json:"chapters"`
	UpdatedAt   time.Time         `json:"updated_at"`
}

type Subtitle struct {
	ID          string `json:"id"`
	ItemID      string `json:"item_id"`
	StreamIndex int    `json:"stream_index"`
	VFSPath     string `json:"vfs_path"`
	Format      string `json:"format"` // srt | vtt | ass | ssa
	Language    string `json:"language"`
	Title       string `json:"title"`
	IsDefault   bool   `json:"is_default"`
	IsForced    bool   `json:"is_forced"`
	Fingerprint string `json:"fingerprint"`
}

type Image struct {
	ID         string `json:"id"`
	ItemID     string `json:"item_id"`
	ImageType  string `json:"image_type"` // Primary | Backdrop | Thumb | Logo | Banner
	ImageIndex int    `json:"image_index"`
	Tag        string `json:"tag"`
	SourceType string `json:"source_type"` // "vfs" | "tmdb" | "custom"
	SourceRef  string `json:"source_ref"`  // VFS path, TMDB relative path, or custom ref
	LocalPath  string `json:"local_path"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	BlurHash   string `json:"blur_hash"`
	IsLocked   bool   `json:"is_locked"`
}

type Genre struct {
	ID   string
	Name string
}

type Person struct {
	ID         string
	Name       string
	Role       string
	Type       string // Actor | Director | Writer
	TMDBID     string
	ImageURL   string
	LocalImage string
	SortOrder  int
}

type UserItemData struct {
	UserID                string
	ItemID                string
	Played                bool
	PlayCount             int
	PlaybackPositionTicks int64
	IsFavorite            bool
	LastPlayedDate        time.Time
}

type ItemFilter struct {
	UserID           string
	ParentID         string
	LibraryID        string
	SeriesID         string
	SeasonID         string
	IDs              []string
	IncludeTypes     []string
	ExcludeTypes     []string
	Recursive        bool
	Genres           []string
	GenreIDs         []string
	Years            []int
	PersonIDs        []string
	SearchTerm       string
	IsPlayed         *bool
	IsFavorite       *bool
	SortBy           string
	SortOrder        string
	StartIndex       int
	Limit            int
	OnlyWithPosition bool
}

type IgnoredPath struct {
	VFSPath   string    `json:"vfs_path"`
	LibraryID string    `json:"library_id"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
}

type ScanError struct {
	VFSPath   string    `json:"vfs_path"`
	LibraryID string    `json:"library_id"`
	Stage     string    `json:"stage"`
	Message   string    `json:"message"`
	LastSeen  time.Time `json:"last_seen"`
}

type AdminMediaFilter struct {
	LibraryID string
	Type      string
	Filter    string // "" | "all" | "missing_images" | "incomplete" | "locked"
	Query     string
	Offset    int
	Limit     int
}

type AdminMediaRow struct {
	Item
	HasPrimary    bool   `json:"has_primary"`
	HasBackdrop   bool   `json:"has_backdrop"`
	PrimaryTag    string `json:"primary_tag"`
	VFSPath       string `json:"vfs_path"`
	Container     string `json:"container"`
	Size          int64  `json:"size"`
	SubtitleCount int    `json:"subtitle_count"`
}

type AdminStats struct {
	Movies          int `json:"movies"`
	Series          int `json:"series"`
	Seasons         int `json:"seasons"`
	Episodes        int `json:"episodes"`
	MissingImages   int `json:"missing_images"`
	IncompleteItems int `json:"incomplete_items"`
	LockedItems     int `json:"locked_items"`
	ScanErrors      int `json:"scan_errors"`
	IgnoredPaths    int `json:"ignored_paths"`
}

type ItemMetadataPatch struct {
	Name            *string   `json:"name,omitempty"`
	OriginalTitle   *string   `json:"original_title,omitempty"`
	SortName        *string   `json:"sort_name,omitempty"`
	Overview        *string   `json:"overview,omitempty"`
	Year            *int      `json:"year,omitempty"`
	PremiereDate    *string   `json:"premiere_date,omitempty"`
	OfficialRating  *string   `json:"official_rating,omitempty"`
	CommunityRating *float64  `json:"community_rating,omitempty"`
	SeasonNumber    *int      `json:"season_number,omitempty"`
	EpisodeNumber   *int      `json:"episode_number,omitempty"`
	TMDBID          *string   `json:"tmdb_id,omitempty"`
	IMDBID          *string   `json:"imdb_id,omitempty"`
	Genres          *[]string `json:"genres,omitempty"`
	LockedFields    *[]string `json:"locked_fields,omitempty"`
	UnlockAll       bool      `json:"unlock_all,omitempty"`
}

type SubtitlePatch struct {
	Language  *string `json:"language,omitempty"`
	Title     *string `json:"title,omitempty"`
	IsDefault *bool   `json:"is_default,omitempty"`
	IsForced  *bool   `json:"is_forced,omitempty"`
}
