package db

import "time"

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
	ID             string
	Name           string
	CollectionType string // "movies" | "tvshows"
	VFSPaths       []string
	CreatedAt      time.Time
}

type Item struct {
	ID              string
	LibraryID       string
	ParentID        string
	SeriesID        string
	SeasonID        string
	Type            string // "Movie" | "Series" | "Season" | "Episode"
	Name            string
	OriginalTitle   string
	SortName        string
	Overview        string
	Year            int
	PremiereDate    string // YYYY-MM-DD
	SeasonNumber    int
	EpisodeNumber   int
	CommunityRating float64
	OfficialRating  string
	TMDBID          string
	IMDBID          string
	NFOHash         string
	RuntimeTicks    int64
	VFSDir          string
	DateCreated     time.Time
	UpdatedAt       time.Time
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
	ItemID      string
	VFSPath     string
	Fingerprint string
	Size        int64
	ModTime     time.Time
	ETag        string
	Container   string
	Bitrate     int
	Streams     []MediaStreamInfo
	Chapters    []ChapterInfo
	UpdatedAt   time.Time
}

type Subtitle struct {
	ID          string
	ItemID      string
	StreamIndex int
	VFSPath     string
	Format      string // srt | vtt | ass | ssa
	Language    string
	Title       string
	IsDefault   bool
	IsForced    bool
	Fingerprint string
}

type Image struct {
	ID         string
	ItemID     string
	ImageType  string // Primary | Backdrop | Thumb | Logo | Banner
	ImageIndex int
	Tag        string
	SourceType string // "vfs" | "tmdb"
	SourceRef  string // VFS path or TMDB relative path
	LocalPath  string
	Width      int
	Height     int
	BlurHash   string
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
