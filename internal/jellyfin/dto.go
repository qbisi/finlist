package jellyfin

import (
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/qbisi/finlist/internal/db"
)

const (
	// JellyfinCompatVersion satisfies Findroid v1.x and @jellyfin/sdk@0.13.0 (>= 10.11.1) version checks.
	JellyfinCompatVersion = "10.11.11"
	// JellyfinProductName is the server product name expected by Jellyfin clients.
	JellyfinProductName = "Jellyfin Server"
)

// PublicSystemInfo represents GET /System/Info/Public.
type PublicSystemInfo struct {
	LocalAddress           string `json:"LocalAddress,omitempty"`
	ServerName             string `json:"ServerName"`
	Version                string `json:"Version"`
	ProductName            string `json:"ProductName"`
	OperatingSystem        string `json:"OperatingSystem,omitempty"`
	Id                     string `json:"Id"`
	StartupWizardCompleted bool   `json:"StartupWizardCompleted"`
}

// SystemInfo represents GET /System/Info.
type SystemInfo struct {
	LocalAddress             string `json:"LocalAddress,omitempty"`
	ServerName               string `json:"ServerName"`
	Version                  string `json:"Version"`
	ProductName              string `json:"ProductName"`
	OperatingSystem          string `json:"OperatingSystem,omitempty"`
	Id                       string `json:"Id"`
	StartupWizardCompleted   bool   `json:"StartupWizardCompleted"`
	HasPendingRestart        bool   `json:"HasPendingRestart"`
	IsShuttingDown           bool   `json:"IsShuttingDown"`
	SupportsLibraryMonitor   bool   `json:"SupportsLibraryMonitor"`
	WebSocketPortNumber      int    `json:"WebSocketPortNumber,omitempty"`
	CompletedInstallations   []any  `json:"CompletedInstallations"`
	CanSelfRestart           bool   `json:"CanSelfRestart"`
	CanLaunchWebBrowser      bool   `json:"CanLaunchWebBrowser"`
	HasUpdateAvailable       bool   `json:"HasUpdateAvailable"`
	EncoderLocation          string `json:"EncoderLocation,omitempty"`
	SystemArchitecture       string `json:"SystemArchitecture,omitempty"`
	PackageName              string `json:"PackageName,omitempty"`
	OperatingSystemDisplay   string `json:"OperatingSystemDisplayName,omitempty"`
	CastReceiverApplications []any  `json:"CastReceiverApplications"`
}

// BrandingOptions represents GET /Branding/Configuration.
type BrandingOptions struct {
	LoginDisclaimer     string `json:"LoginDisclaimer"`
	CustomCss           string `json:"CustomCss"`
	SplashscreenEnabled bool   `json:"SplashscreenEnabled"`
}

// UserConfiguration represents UserDto.Configuration.
type UserConfiguration struct {
	AudioLanguagePreference    string   `json:"AudioLanguagePreference,omitempty"`
	PlayDefaultAudioTrack      bool     `json:"PlayDefaultAudioTrack"`
	SubtitleLanguagePreference string   `json:"SubtitleLanguagePreference,omitempty"`
	DisplayMissingEpisodes     bool     `json:"DisplayMissingEpisodes"`
	GroupedFolders             []string `json:"GroupedFolders"`
	SubtitleMode               string   `json:"SubtitleMode"`
	DisplayCollectionsView     bool     `json:"DisplayCollectionsView"`
	EnableLocalPassword        bool     `json:"EnableLocalPassword"`
	OrderedViews               []string `json:"OrderedViews"`
	LatestItemsExcludes        []string `json:"LatestItemsExcludes"`
	MyMediaExcludes            []string `json:"MyMediaExcludes"`
	HidePlayedInLatest         bool     `json:"HidePlayedInLatest"`
	RememberAudioSelections    bool     `json:"RememberAudioSelections"`
	RememberSubtitleSelections bool     `json:"RememberSubtitleSelections"`
	EnableNextEpisodeAutoPlay  bool     `json:"EnableNextEpisodeAutoPlay"`
	CastReceiverId             string   `json:"CastReceiverId,omitempty"`
}

// UserPolicy represents UserDto.Policy.
type UserPolicy struct {
	IsAdministrator                  bool     `json:"IsAdministrator"`
	IsHidden                         bool     `json:"IsHidden"`
	IsDisabled                       bool     `json:"IsDisabled"`
	BlockedTags                      []string `json:"BlockedTags"`
	AllowedTags                      []string `json:"AllowedTags"`
	EnableUserPreferenceAccess       bool     `json:"EnableUserPreferenceAccess"`
	AccessSchedules                  []any    `json:"AccessSchedules"`
	BlockUnratedItems                []string `json:"BlockUnratedItems"`
	EnableRemoteControlOfOtherUsers  bool     `json:"EnableRemoteControlOfOtherUsers"`
	EnableSharedDeviceControl        bool     `json:"EnableSharedDeviceControl"`
	EnableRemoteAccess               bool     `json:"EnableRemoteAccess"`
	EnableLiveTvManagement           bool     `json:"EnableLiveTvManagement"`
	EnableLiveTvAccess               bool     `json:"EnableLiveTvAccess"`
	EnableMediaPlayback              bool     `json:"EnableMediaPlayback"`
	EnableAudioPlaybackTranscoding   bool     `json:"EnableAudioPlaybackTranscoding"`
	EnableVideoPlaybackTranscoding   bool     `json:"EnableVideoPlaybackTranscoding"`
	EnablePlaybackRemuxing           bool     `json:"EnablePlaybackRemuxing"`
	ForceRemoteSourceTranscoding     bool     `json:"ForceRemoteSourceTranscoding"`
	EnableContentDeletion            bool     `json:"EnableContentDeletion"`
	EnableContentDeletionFromFolders []string `json:"EnableContentDeletionFromFolders"`
	EnableContentDownloading         bool     `json:"EnableContentDownloading"`
	EnableSyncTranscoding            bool     `json:"EnableSyncTranscoding"`
	EnableMediaConversion            bool     `json:"EnableMediaConversion"`
	EnabledDevices                   []string `json:"EnabledDevices"`
	EnableAllDevices                 bool     `json:"EnableAllDevices"`
	EnabledChannels                  []string `json:"EnabledChannels"`
	EnableAllChannels                bool     `json:"EnableAllChannels"`
	EnabledFolders                   []string `json:"EnabledFolders"`
	EnableAllFolders                 bool     `json:"EnableAllFolders"`
	InvalidLoginAttemptCount         int      `json:"InvalidLoginAttemptCount"`
	LoginAttemptsBeforeLockout       int      `json:"LoginAttemptsBeforeLockout"`
	MaxActiveSessions                int      `json:"MaxActiveSessions"`
	EnablePublicSharing              bool     `json:"EnablePublicSharing"`
	BlockedMediaFolders              []string `json:"BlockedMediaFolders"`
	BlockedChannels                  []string `json:"BlockedChannels"`
	RemoteClientBitrateLimit         int      `json:"RemoteClientBitrateLimit"`
	AuthenticationProviderId         string   `json:"AuthenticationProviderId"`
	PasswordResetProviderId          string   `json:"PasswordResetProviderId"`
	SyncPlayAccess                   string   `json:"SyncPlayAccess"`
}

// UserDto represents a Jellyfin user.
type UserDto struct {
	Name                      string            `json:"Name"`
	ServerId                  string            `json:"ServerId"`
	ServerName                string            `json:"ServerName,omitempty"`
	Id                        string            `json:"Id"`
	PrimaryImageTag           string            `json:"PrimaryImageTag,omitempty"`
	HasPassword               bool              `json:"HasPassword"`
	HasConfiguredPassword     bool              `json:"HasConfiguredPassword"`
	HasConfiguredEasyPassword bool              `json:"HasConfiguredEasyPassword"`
	EnableAutoLogin           bool              `json:"EnableAutoLogin"`
	LastLoginDate             string            `json:"LastLoginDate,omitempty"`
	LastActivityDate          string            `json:"LastActivityDate,omitempty"`
	Configuration             UserConfiguration `json:"Configuration"`
	Policy                    UserPolicy        `json:"Policy"`
}

// ClientCapabilitiesDto represents SessionInfoDto.Capabilities.
type ClientCapabilitiesDto struct {
	PlayableMediaTypes           []string `json:"PlayableMediaTypes"`
	SupportedCommands            []string `json:"SupportedCommands"`
	SupportsMediaControl         bool     `json:"SupportsMediaControl"`
	SupportsPersistentIdentifier bool     `json:"SupportsPersistentIdentifier"`
}

// SessionInfoDto represents an active client session.
type SessionInfoDto struct {
	Id                      string                `json:"Id"`
	UserId                  string                `json:"UserId"`
	UserName                string                `json:"UserName"`
	Client                  string                `json:"Client,omitempty"`
	LastActivityDate        string                `json:"LastActivityDate,omitempty"`
	LastPlaybackCheckIn     string                `json:"LastPlaybackCheckIn,omitempty"`
	DeviceName              string                `json:"DeviceName,omitempty"`
	DeviceId                string                `json:"DeviceId,omitempty"`
	ApplicationVersion      string                `json:"ApplicationVersion,omitempty"`
	IsActive                bool                  `json:"IsActive"`
	SupportsMediaControl    bool                  `json:"SupportsMediaControl"`
	SupportsRemoteControl   bool                  `json:"SupportsRemoteControl"`
	HasCustomDeviceName     bool                  `json:"HasCustomDeviceName"`
	ServerId                string                `json:"ServerId"`
	PlayableMediaTypes      []string              `json:"PlayableMediaTypes"`
	SupportedCommands       []string              `json:"SupportedCommands"`
	Capabilities            ClientCapabilitiesDto `json:"Capabilities"`
	AdditionalUsers         []any                 `json:"AdditionalUsers"`
	NowPlayingQueue         []any                 `json:"NowPlayingQueue"`
	NowPlayingQueueFullItem []any                 `json:"NowPlayingQueueFullItems"`
}

// AuthenticationResult represents POST /Users/AuthenticateByName response.
type AuthenticationResult struct {
	User        UserDto        `json:"User"`
	SessionInfo SessionInfoDto `json:"SessionInfo"`
	AccessToken string         `json:"AccessToken"`
	ServerId    string         `json:"ServerId"`
}

// QueryResult is the standard paginated Jellyfin envelope.
type QueryResult[T any] struct {
	Items            []T `json:"Items"`
	TotalRecordCount int `json:"TotalRecordCount"`
	StartIndex       int `json:"StartIndex"`
}

// NameGuidPair represents a named GUID reference (e.g. GenreItems).
type NameGuidPair struct {
	Name string `json:"Name"`
	Id   string `json:"Id"`
}

// NameValuePair represents a name/value pair.
type NameValuePair struct {
	Name  string `json:"Name"`
	Value string `json:"Value"`
}

// BaseItemPerson represents a person credited on an item.
type BaseItemPerson struct {
	Name            string `json:"Name"`
	Id              string `json:"Id"`
	Role            string `json:"Role,omitempty"`
	Type            string `json:"Type"`
	PrimaryImageTag string `json:"PrimaryImageTag,omitempty"`
}

// ChapterInfoDto represents a media chapter marker.
type ChapterInfoDto struct {
	StartPositionTicks int64  `json:"StartPositionTicks"`
	Name               string `json:"Name,omitempty"`
}

// UserItemDataDto represents watch status, progress, and favorites for a user+item.
type UserItemDataDto struct {
	PlayedPercentage      *float64 `json:"PlayedPercentage,omitempty"`
	UnplayedItemCount     *int     `json:"UnplayedItemCount,omitempty"`
	PlaybackPositionTicks int64    `json:"PlaybackPositionTicks"`
	PlayCount             int      `json:"PlayCount"`
	IsFavorite            bool     `json:"IsFavorite"`
	LastPlayedDate        string   `json:"LastPlayedDate,omitempty"`
	Played                bool     `json:"Played"`
	Key                   string   `json:"Key"`
	ItemId                string   `json:"ItemId"`
}

// MediaStream represents a video, audio, or subtitle stream in MediaSourceInfo/BaseItemDto.
type MediaStream struct {
	Codec                  string   `json:"Codec,omitempty"`
	Language               string   `json:"Language,omitempty"`
	TimeBase               string   `json:"TimeBase,omitempty"`
	Title                  string   `json:"Title,omitempty"`
	DisplayTitle           string   `json:"DisplayTitle,omitempty"`
	Profile                string   `json:"Profile,omitempty"`
	AspectRatio            string   `json:"AspectRatio,omitempty"`
	Index                  int      `json:"Index"`
	IsDefault              bool     `json:"IsDefault"`
	IsForced               bool     `json:"IsForced"`
	IsExternal             bool     `json:"IsExternal"`
	IsTextSubtitleStream   bool     `json:"IsTextSubtitleStream"`
	SupportsExternalStream bool     `json:"SupportsExternalStream"`
	DeliveryMethod         string   `json:"DeliveryMethod,omitempty"`
	DeliveryUrl            string   `json:"DeliveryUrl,omitempty"`
	IsExternalUrl          *bool    `json:"IsExternalUrl,omitempty"`
	Height                 int      `json:"Height,omitempty"`
	Width                  int      `json:"Width,omitempty"`
	AverageFrameRate       float64  `json:"AverageFrameRate,omitempty"`
	RealFrameRate          float64  `json:"RealFrameRate,omitempty"`
	BitRate                int      `json:"BitRate,omitempty"`
	BitDepth               int      `json:"BitDepth,omitempty"`
	Channels               int      `json:"Channels,omitempty"`
	SampleRate             int      `json:"SampleRate,omitempty"`
	Type                   string   `json:"Type"`
	VideoRange             string   `json:"VideoRange,omitempty"`
	VideoRangeType         string   `json:"VideoRangeType,omitempty"`
	Path                   string   `json:"Path,omitempty"`
	CodecTag               string   `json:"CodecTag,omitempty"`
	LocalizedUndefined     string   `json:"LocalizedUndefined,omitempty"`
	LocalizedDefault       string   `json:"LocalizedDefault,omitempty"`
	LocalizedForced        string   `json:"LocalizedForced,omitempty"`
	LocalizedExternal      string   `json:"LocalizedExternal,omitempty"`
	LocalizedHearingImp    string   `json:"LocalizedHearingImpaired,omitempty"`
	Score                  *float64 `json:"Score,omitempty"`
}

// MediaSourceInfo represents a playable media source.
// finlist strictly enforces Pure Direct Play: SupportsDirectPlay=true,
// SupportsDirectStream=true, SupportsTranscoding=false.
type MediaSourceInfo struct {
	Protocol                   string        `json:"Protocol"`
	Id                         string        `json:"Id"`
	Path                       string        `json:"Path,omitempty"`
	Type                       string        `json:"Type"`
	Container                  string        `json:"Container,omitempty"`
	Size                       int64         `json:"Size,omitempty"`
	Name                       string        `json:"Name,omitempty"`
	IsRemote                   bool          `json:"IsRemote"`
	ETag                       string        `json:"ETag,omitempty"`
	RunTimeTicks               int64         `json:"RunTimeTicks,omitempty"`
	ReadAtNativeFramerate      bool          `json:"ReadAtNativeFramerate"`
	IgnoreDts                  bool          `json:"IgnoreDts"`
	IgnoreIndex                bool          `json:"IgnoreIndex"`
	GenPtsInput                bool          `json:"GenPtsInput"`
	SupportsTranscoding        bool          `json:"SupportsTranscoding"`
	SupportsDirectStream       bool          `json:"SupportsDirectStream"`
	SupportsDirectPlay         bool          `json:"SupportsDirectPlay"`
	IsInfiniteStream           bool          `json:"IsInfiniteStream"`
	RequiresOpening            bool          `json:"RequiresOpening"`
	RequiresClosing            bool          `json:"RequiresClosing"`
	RequiresLooping            bool          `json:"RequiresLooping"`
	SupportsProbing            bool          `json:"SupportsProbing"`
	VideoType                  string        `json:"VideoType,omitempty"`
	MediaStreams               []MediaStream `json:"MediaStreams"`
	Formats                    []string      `json:"Formats"`
	Bitrate                    int           `json:"Bitrate,omitempty"`
	DefaultAudioStreamIndex    *int          `json:"DefaultAudioStreamIndex,omitempty"`
	DefaultSubtitleStreamIndex *int          `json:"DefaultSubtitleStreamIndex,omitempty"`
	DirectStreamUrl            string        `json:"DirectStreamUrl,omitempty"`
}

// PlaybackInfoResponse represents GET|POST /Items/{itemId}/PlaybackInfo.
type PlaybackInfoResponse struct {
	MediaSources  []MediaSourceInfo `json:"MediaSources"`
	PlaySessionId string            `json:"PlaySessionId"`
	ErrorCode     string            `json:"ErrorCode,omitempty"`
}

// BaseItemDto represents any Jellyfin item (Movie, Series, Season, Episode, CollectionFolder, Genre, Person).
type BaseItemDto struct {
	Name                    string                       `json:"Name"`
	OriginalTitle           string                       `json:"OriginalTitle,omitempty"`
	ServerId                string                       `json:"ServerId"`
	Id                      string                       `json:"Id"`
	Etag                    string                       `json:"Etag,omitempty"`
	DateCreated             string                       `json:"DateCreated,omitempty"`
	Container               string                       `json:"Container,omitempty"`
	SortName                string                       `json:"SortName,omitempty"`
	PremiereDate            string                       `json:"PremiereDate,omitempty"`
	Path                    string                       `json:"Path,omitempty"`
	OfficialRating          string                       `json:"OfficialRating,omitempty"`
	Overview                string                       `json:"Overview,omitempty"`
	Genres                  []string                     `json:"Genres,omitempty"`
	GenreItems              []NameGuidPair               `json:"GenreItems,omitempty"`
	CommunityRating         *float64                     `json:"CommunityRating,omitempty"`
	RunTimeTicks            int64                        `json:"RunTimeTicks,omitempty"`
	ProductionYear          int                          `json:"ProductionYear,omitempty"`
	IndexNumber             *int                         `json:"IndexNumber,omitempty"`
	ParentIndexNumber       *int                         `json:"ParentIndexNumber,omitempty"`
	ProviderIds             map[string]string            `json:"ProviderIds,omitempty"`
	IsFolder                bool                         `json:"IsFolder"`
	ParentId                string                       `json:"ParentId,omitempty"`
	Type                    string                       `json:"Type"`
	People                  []BaseItemPerson             `json:"People,omitempty"`
	MediaSources            []MediaSourceInfo            `json:"MediaSources,omitempty"`
	MediaStreams            []MediaStream                `json:"MediaStreams,omitempty"`
	Chapters                []ChapterInfoDto             `json:"Chapters,omitempty"`
	ImageTags               map[string]string            `json:"ImageTags,omitempty"`
	BackdropImageTags       []string                     `json:"BackdropImageTags,omitempty"`
	ImageBlurHashes         map[string]map[string]string `json:"ImageBlurHashes,omitempty"`
	UserData                *UserItemDataDto             `json:"UserData,omitempty"`
	SeriesName              string                       `json:"SeriesName,omitempty"`
	SeriesId                string                       `json:"SeriesId,omitempty"`
	SeasonId                string                       `json:"SeasonId,omitempty"`
	SeasonName              string                       `json:"SeasonName,omitempty"`
	SeriesPrimaryImageTag   string                       `json:"SeriesPrimaryImageTag,omitempty"`
	ParentBackdropItemId    string                       `json:"ParentBackdropItemId,omitempty"`
	ParentBackdropImageTags []string                     `json:"ParentBackdropImageTags,omitempty"`
	ParentLogoItemId        string                       `json:"ParentLogoItemId,omitempty"`
	ParentLogoImageTag      string                       `json:"ParentLogoImageTag,omitempty"`
	ParentThumbItemId       string                       `json:"ParentThumbItemId,omitempty"`
	ParentThumbImageTag     string                       `json:"ParentThumbImageTag,omitempty"`
	LocationType            string                       `json:"LocationType,omitempty"`
	MediaType               string                       `json:"MediaType,omitempty"`
	CollectionType          string                       `json:"CollectionType,omitempty"`
	ChildCount              *int                         `json:"ChildCount,omitempty"`
	RecursiveItemCount      *int                         `json:"RecursiveItemCount,omitempty"`
	CanDelete               bool                         `json:"CanDelete"`
	CanDownload             bool                         `json:"CanDownload"`
	PlayAccess              string                       `json:"PlayAccess,omitempty"`
	HasSubtitles            bool                         `json:"HasSubtitles,omitempty"`
	VideoType               string                       `json:"VideoType,omitempty"`
	Width                   int                          `json:"Width,omitempty"`
	Height                  int                          `json:"Height,omitempty"`
	PrimaryImageAspectRatio *float64                     `json:"PrimaryImageAspectRatio,omitempty"`
}

// SearchHint represents one item in SearchHintResult.
type SearchHint struct {
	ItemId                  string   `json:"ItemId"`
	Id                      string   `json:"Id"`
	Name                    string   `json:"Name"`
	MatchedTerm             string   `json:"MatchedTerm,omitempty"`
	IndexNumber             *int     `json:"IndexNumber,omitempty"`
	ProductionYear          int      `json:"ProductionYear,omitempty"`
	ParentIndexNumber       *int     `json:"ParentIndexNumber,omitempty"`
	PrimaryImageTag         string   `json:"PrimaryImageTag,omitempty"`
	ThumbImageTag           string   `json:"ThumbImageTag,omitempty"`
	ThumbImageItemId        string   `json:"ThumbImageItemId,omitempty"`
	BackdropImageTag        string   `json:"BackdropImageTag,omitempty"`
	BackdropImageItemId     string   `json:"BackdropImageItemId,omitempty"`
	Type                    string   `json:"Type"`
	IsFolder                bool     `json:"IsFolder"`
	RunTimeTicks            int64    `json:"RunTimeTicks,omitempty"`
	MediaType               string   `json:"MediaType"`
	Series                  string   `json:"Series,omitempty"`
	Artists                 []string `json:"Artists"`
	PrimaryImageAspectRatio *float64 `json:"PrimaryImageAspectRatio,omitempty"`
}

// SearchHintResult represents GET /Search/Hints response.
type SearchHintResult struct {
	SearchHints      []SearchHint `json:"SearchHints"`
	TotalRecordCount int          `json:"TotalRecordCount"`
}

// QueryFiltersLegacy represents GET /Items/Filters response.
type QueryFiltersLegacy struct {
	Genres          []string `json:"Genres"`
	Tags            []string `json:"Tags"`
	OfficialRatings []string `json:"OfficialRatings"`
	Years           []int    `json:"Years"`
}

// QueryFilters represents GET /Items/Filters2 response.
type QueryFilters struct {
	Genres []NameGuidPair `json:"Genres"`
	Tags   []string       `json:"Tags"`
}

// DisplayPreferencesDto represents GET|POST /DisplayPreferences/{prefId}.
type DisplayPreferencesDto struct {
	Id                 string            `json:"Id"`
	ViewType           string            `json:"ViewType,omitempty"`
	SortBy             string            `json:"SortBy,omitempty"`
	IndexBy            string            `json:"IndexBy,omitempty"`
	RememberIndexing   bool              `json:"RememberIndexing"`
	PrimaryImageHeight int               `json:"PrimaryImageHeight"`
	PrimaryImageWidth  int               `json:"PrimaryImageWidth"`
	CustomPrefs        map[string]string `json:"CustomPrefs"`
	ScrollDirection    string            `json:"ScrollDirection"`
	ShowBackdrop       bool              `json:"ShowBackdrop"`
	RememberSorting    bool              `json:"RememberSorting"`
	SortOrder          string            `json:"SortOrder"`
	ShowSidebar        bool              `json:"ShowSidebar"`
	Client             string            `json:"Client,omitempty"`
}

// MediaSegmentDto represents a media segment entry for Findroid 10.10+ compat.
type MediaSegmentDto struct {
	Id         string `json:"Id"`
	ItemId     string `json:"ItemId"`
	Type       string `json:"Type"`
	StartTicks int64  `json:"StartTicks"`
	EndTicks   int64  `json:"EndTicks"`
}

// formatJellyfinTime formats a timestamp as RFC3339 UTC.
func formatJellyfinTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// formatPremiereDate converts a YYYY-MM-DD (or RFC3339) date string into RFC3339 UTC.
func formatPremiereDate(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) == 10 {
		if t, err := time.Parse("2006-01-02", s); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return s
}

func (s *Server) buildUserDto(u *db.User, lastActivity time.Time) UserDto {
	lastAct := formatJellyfinTime(lastActivity)
	if lastAct == "" {
		lastAct = formatJellyfinTime(u.CreatedAt)
	}
	hasPwd := u.PasswordHash != ""
	return UserDto{
		Name:                      u.Name,
		ServerId:                  s.serverID,
		ServerName:                s.cfg.Server.ServerName,
		Id:                        db.NormalizeID(u.ID),
		HasPassword:               hasPwd,
		HasConfiguredPassword:     hasPwd,
		HasConfiguredEasyPassword: false,
		EnableAutoLogin:           false,
		LastLoginDate:             lastAct,
		LastActivityDate:          lastAct,
		Configuration: UserConfiguration{
			PlayDefaultAudioTrack:      true,
			DisplayMissingEpisodes:     false,
			GroupedFolders:             []string{},
			SubtitleMode:               "Default",
			DisplayCollectionsView:     false,
			EnableLocalPassword:        false,
			OrderedViews:               []string{},
			LatestItemsExcludes:        []string{},
			MyMediaExcludes:            []string{},
			HidePlayedInLatest:         true,
			RememberAudioSelections:    true,
			RememberSubtitleSelections: true,
			EnableNextEpisodeAutoPlay:  true,
		},
		Policy: UserPolicy{
			IsAdministrator:                  u.IsAdmin,
			IsHidden:                         false,
			IsDisabled:                       false,
			BlockedTags:                      []string{},
			AllowedTags:                      []string{},
			EnableUserPreferenceAccess:       true,
			AccessSchedules:                  []any{},
			BlockUnratedItems:                []string{},
			EnableRemoteControlOfOtherUsers:  false,
			EnableSharedDeviceControl:        false,
			EnableRemoteAccess:               true,
			EnableLiveTvManagement:           false,
			EnableLiveTvAccess:               false,
			EnableMediaPlayback:              true,
			EnableAudioPlaybackTranscoding:   false,
			EnableVideoPlaybackTranscoding:   false,
			EnablePlaybackRemuxing:           false,
			ForceRemoteSourceTranscoding:     false,
			EnableContentDeletion:            false,
			EnableContentDeletionFromFolders: []string{},
			EnableContentDownloading:         true,
			EnableSyncTranscoding:            false,
			EnableMediaConversion:            false,
			EnabledDevices:                   []string{},
			EnableAllDevices:                 true,
			EnabledChannels:                  []string{},
			EnableAllChannels:                true,
			EnabledFolders:                   []string{},
			EnableAllFolders:                 true,
			InvalidLoginAttemptCount:         0,
			LoginAttemptsBeforeLockout:       -1,
			MaxActiveSessions:                0,
			EnablePublicSharing:              false,
			BlockedMediaFolders:              []string{},
			BlockedChannels:                  []string{},
			RemoteClientBitrateLimit:         0,
			AuthenticationProviderId:         "Jellyfin.Server.Implementations.Users.DefaultAuthenticationProvider",
			PasswordResetProviderId:          "Jellyfin.Server.Implementations.Users.DefaultPasswordResetProvider",
			SyncPlayAccess:                   "None",
		},
	}
}

func (s *Server) buildSessionInfoDto(sess *db.Session, u *db.User) SessionInfoDto {
	act := formatJellyfinTime(sess.LastActivity)
	return SessionInfoDto{
		Id:                    sess.Token,
		UserId:                db.NormalizeID(u.ID),
		UserName:              u.Name,
		Client:                sess.ClientName,
		LastActivityDate:      act,
		LastPlaybackCheckIn:   act,
		DeviceName:            sess.DeviceName,
		DeviceId:              sess.DeviceID,
		ApplicationVersion:    sess.ClientVersion,
		IsActive:              true,
		SupportsMediaControl:  false,
		SupportsRemoteControl: false,
		HasCustomDeviceName:   false,
		ServerId:              s.serverID,
		PlayableMediaTypes:    []string{"Video"},
		SupportedCommands:     []string{},
		Capabilities: ClientCapabilitiesDto{
			PlayableMediaTypes:           []string{"Video"},
			SupportedCommands:            []string{},
			SupportsMediaControl:         false,
			SupportsPersistentIdentifier: true,
		},
		AdditionalUsers:         []any{},
		NowPlayingQueue:         []any{},
		NowPlayingQueueFullItem: []any{},
	}
}

func buildUserItemDataDto(itemID string, data *db.UserItemData, runtimeTicks int64, unplayedCount *int) UserItemDataDto {
	id := db.NormalizeID(itemID)
	dto := UserItemDataDto{
		UnplayedItemCount: unplayedCount,
		Key:               id,
		ItemId:            id,
	}
	if data != nil {
		dto.Played = data.Played
		dto.PlayCount = data.PlayCount
		dto.PlaybackPositionTicks = data.PlaybackPositionTicks
		dto.IsFavorite = data.IsFavorite
		dto.LastPlayedDate = formatJellyfinTime(data.LastPlayedDate)
		if runtimeTicks > 0 && data.PlaybackPositionTicks > 0 {
			pct := (float64(data.PlaybackPositionTicks) / float64(runtimeTicks)) * 100.0
			if pct > 100.0 {
				pct = 100.0
			}
			dto.PlayedPercentage = &pct
		}
	}
	return dto
}

// subtitleDeliveryFormat normalizes a stored external subtitle format for Jellyfin delivery.
// SRT is always converted on the fly to WebVTT ("vtt") for browser/client compatibility.
func subtitleDeliveryFormat(format string) string {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), ".")) {
	case "srt", "vtt":
		return "vtt"
	case "ass":
		return "ass"
	case "ssa":
		return "ssa"
	default:
		return "vtt"
	}
}

type resolvedExternalSubtitle struct {
	sub            db.Subtitle
	effectiveIndex int
	deliveryFormat string
}

// resolveExternalSubtitles assigns collision-free stream indices to external subtitles
// relative to embedded streams in mf so DTO DeliveryUrls and subtitle handlers agree.
func resolveExternalSubtitles(mf *db.MediaFile, subs []db.Subtitle) []resolvedExternalSubtitle {
	used := make(map[int]struct{})
	maxIdx := -1
	if mf != nil {
		for _, st := range mf.Streams {
			used[st.Index] = struct{}{}
			if st.Index > maxIdx {
				maxIdx = st.Index
			}
		}
	}

	out := make([]resolvedExternalSubtitle, 0, len(subs))
	for _, sub := range subs {
		idx := sub.StreamIndex
		if idx < 0 {
			idx = maxIdx + 1
		}
		if _, collision := used[idx]; collision {
			idx = maxIdx + 1
		}
		used[idx] = struct{}{}
		if idx > maxIdx {
			maxIdx = idx
		}
		out = append(out, resolvedExternalSubtitle{
			sub:            sub,
			effectiveIndex: idx,
			deliveryFormat: subtitleDeliveryFormat(sub.Format),
		})
	}
	return out
}

func buildMediaStreams(itemID string, mf *db.MediaFile, subs []db.Subtitle) []MediaStream {
	id := db.NormalizeID(itemID)
	streams := make([]MediaStream, 0, len(subs)+4)

	if mf != nil {
		for _, st := range mf.Streams {
			displayTitle := st.DisplayTitle
			if displayTitle == "" {
				displayTitle = buildStreamDisplayTitle(st.Type, st.Title, st.Language, st.Codec, st.Width, st.Height, st.Channels, st.IsDefault, st.IsForced)
			}
			isTextSub := strings.EqualFold(st.Type, "Subtitle") && isTextSubtitleCodec(st.Codec)
			ms := MediaStream{
				Codec:                  st.Codec,
				Language:               st.Language,
				Title:                  st.Title,
				DisplayTitle:           displayTitle,
				Profile:                st.Profile,
				AspectRatio:            st.AspectRatio,
				Index:                  st.Index,
				IsDefault:              st.IsDefault,
				IsForced:               st.IsForced,
				IsExternal:             st.IsExternal,
				IsTextSubtitleStream:   isTextSub,
				SupportsExternalStream: st.IsExternal,
				Height:                 st.Height,
				Width:                  st.Width,
				AverageFrameRate:       st.AverageFPS,
				RealFrameRate:          st.RealFPS,
				BitRate:                st.BitRate,
				BitDepth:               st.BitDepth,
				Channels:               st.Channels,
				SampleRate:             st.SampleRate,
				Type:                   st.Type,
				VideoRange:             st.VideoRange,
				VideoRangeType:         st.VideoRangeType,
			}
			if strings.EqualFold(st.Type, "Subtitle") && !st.IsExternal {
				ms.DeliveryMethod = "Embed"
			}
			streams = append(streams, ms)
		}
	}

	resolved := resolveExternalSubtitles(mf, subs)
	for _, rs := range resolved {
		sub := rs.sub
		title := sub.Title
		if title == "" {
			title = strings.TrimSuffix(path.Base(sub.VFSPath), path.Ext(sub.VFSPath))
		}
		displayTitle := buildStreamDisplayTitle("Subtitle", sub.Title, sub.Language, rs.deliveryFormat, 0, 0, 0, sub.IsDefault, sub.IsForced)
		isExtURL := false
		streams = append(streams, MediaStream{
			Codec:                  rs.deliveryFormat,
			Language:               sub.Language,
			Title:                  title,
			DisplayTitle:           displayTitle,
			Index:                  rs.effectiveIndex,
			IsDefault:              sub.IsDefault,
			IsForced:               sub.IsForced,
			IsExternal:             true,
			IsTextSubtitleStream:   true,
			SupportsExternalStream: true,
			DeliveryMethod:         "External",
			DeliveryUrl:            fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/Stream.%s", id, id, rs.effectiveIndex, rs.deliveryFormat),
			IsExternalUrl:          &isExtURL,
			Type:                   "Subtitle",
			Path:                   sub.VFSPath,
		})
	}

	return streams
}

func isTextSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "srt", "subrip", "vtt", "webvtt", "ass", "ssa", "mov_text", "text", "ttml":
		return true
	default:
		return false
	}
}

func buildStreamDisplayTitle(streamType, title, lang, codec string, width, height, channels int, isDefault, isForced bool) string {
	var parts []string
	if title != "" {
		parts = append(parts, title)
	}
	if lang != "" && !strings.EqualFold(title, lang) {
		parts = append(parts, strings.ToUpper(lang))
	}
	switch strings.ToLower(streamType) {
	case "video":
		if height > 0 {
			switch {
			case height >= 2000 || width >= 3800:
				parts = append(parts, "4K")
			case height >= 1000:
				parts = append(parts, "1080p")
			case height >= 700:
				parts = append(parts, "720p")
			default:
				parts = append(parts, fmt.Sprintf("%dp", height))
			}
		}
		if codec != "" {
			parts = append(parts, strings.ToUpper(codec))
		}
	case "audio":
		if codec != "" {
			parts = append(parts, strings.ToUpper(codec))
		}
		if channels > 0 {
			switch channels {
			case 1:
				parts = append(parts, "Mono")
			case 2:
				parts = append(parts, "Stereo")
			case 6:
				parts = append(parts, "5.1")
			case 8:
				parts = append(parts, "7.1")
			default:
				parts = append(parts, fmt.Sprintf("%dch", channels))
			}
		}
	case "subtitle":
		if codec != "" {
			parts = append(parts, strings.ToUpper(codec))
		}
	}
	if isDefault {
		parts = append(parts, "Default")
	}
	if isForced {
		parts = append(parts, "Forced")
	}
	if len(parts) == 0 {
		return streamType
	}
	return strings.Join(parts, " - ")
}

func buildMediaSourceInfo(item db.Item, mf *db.MediaFile, subs []db.Subtitle) MediaSourceInfo {
	id := db.NormalizeID(item.ID)
	container := ""
	var size int64
	var bitrate int
	var vfsPath, etag string
	if mf != nil {
		container = strings.ToLower(strings.TrimPrefix(mf.Container, "."))
		size = mf.Size
		bitrate = mf.Bitrate
		vfsPath = mf.VFSPath
		etag = mf.ETag
		if etag == "" {
			etag = mf.Fingerprint
		}
	}
	if container == "" && vfsPath != "" {
		container = strings.ToLower(strings.TrimPrefix(path.Ext(vfsPath), "."))
	}
	if container == "m4v" {
		container = "mp4"
	}
	if container == "" {
		container = "mp4"
	}
	if etag == "" {
		etag = id
	}

	streams := buildMediaStreams(id, mf, subs)

	var defaultAudioIdx *int
	var defaultSubIdx *int
	for _, st := range streams {
		if st.Type == "Audio" {
			if defaultAudioIdx == nil || st.IsDefault {
				idx := st.Index
				defaultAudioIdx = &idx
			}
		}
		if st.Type == "Subtitle" && st.IsDefault && defaultSubIdx == nil {
			idx := st.Index
			defaultSubIdx = &idx
		}
	}

	return MediaSourceInfo{
		Protocol:                   "File",
		Id:                         id,
		Path:                       vfsPath,
		Type:                       "Default",
		Container:                  container,
		Size:                       size,
		Name:                       item.Name,
		IsRemote:                   false,
		ETag:                       etag,
		RunTimeTicks:               item.RuntimeTicks,
		ReadAtNativeFramerate:      false,
		IgnoreDts:                  false,
		IgnoreIndex:                false,
		GenPtsInput:                false,
		SupportsTranscoding:        false,
		SupportsDirectStream:       true,
		SupportsDirectPlay:         true,
		IsInfiniteStream:           false,
		RequiresOpening:            false,
		RequiresClosing:            false,
		RequiresLooping:            false,
		SupportsProbing:            true,
		VideoType:                  "VideoFile",
		MediaStreams:               streams,
		Formats:                    []string{},
		Bitrate:                    bitrate,
		DefaultAudioStreamIndex:    defaultAudioIdx,
		DefaultSubtitleStreamIndex: defaultSubIdx,
		DirectStreamUrl:            fmt.Sprintf("/Videos/%s/stream.%s?Static=true&mediaSourceId=%s", id, container, id),
	}
}

func (s *Server) buildLibraryViewDto(lib db.Library) BaseItemDto {
	id := db.NormalizeID(lib.ID)
	return BaseItemDto{
		Name:           lib.Name,
		ServerId:       s.serverID,
		Id:             id,
		Etag:           id,
		DateCreated:    formatJellyfinTime(lib.CreatedAt),
		SortName:       lib.Name,
		IsFolder:       true,
		Type:           "CollectionFolder",
		CollectionType: lib.CollectionType,
		LocationType:   "FileSystem",
		PlayAccess:     "Full",
		CanDelete:      false,
		CanDownload:    false,
		ImageTags:      map[string]string{},
	}
}

func (s *Server) buildGenreDto(g db.Genre) BaseItemDto {
	id := db.NormalizeID(g.ID)
	return BaseItemDto{
		Name:         g.Name,
		ServerId:     s.serverID,
		Id:           id,
		SortName:     g.Name,
		IsFolder:     false,
		Type:         "Genre",
		LocationType: "FileSystem",
	}
}

func (s *Server) buildPersonDto(p db.Person) BaseItemDto {
	id := db.NormalizeID(p.ID)
	dto := BaseItemDto{
		Name:         p.Name,
		ServerId:     s.serverID,
		Id:           id,
		SortName:     p.Name,
		IsFolder:     false,
		Type:         "Person",
		LocationType: "FileSystem",
	}
	if p.TMDBID != "" {
		dto.ProviderIds = map[string]string{"Tmdb": p.TMDBID}
	}
	if p.ImageURL != "" || p.LocalImage != "" {
		tag := db.DeterministicID("personimg", id+":"+p.ImageURL+":"+p.LocalImage)[:16]
		dto.ImageTags = map[string]string{"Primary": tag}
	}
	return dto
}
