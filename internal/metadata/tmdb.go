package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/qbisi/finlist/internal/config"
)

const (
	defaultTMDBBaseURL          = "https://api.themoviedb.org/3"
	defaultTMDBImageBaseURL     = "https://image.tmdb.org/t/p"
	defaultTMDBLanguage         = "zh-CN"
	defaultTMDBFallbackLanguage = "en-US"
	defaultTMDBTimeout          = 15 * time.Second
	defaultTMDBMaxRetries       = 3
	defaultTMDBRetryBaseDelay   = 250 * time.Millisecond
)

// TMDBError represents a non-2xx HTTP error returned by the TMDB API.
type TMDBError struct {
	StatusCode int
	Message    string
}

func (e *TMDBError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("tmdb api error (status %d): %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("tmdb api error (status %d)", e.StatusCode)
}

// TMDBClient is an HTTP client for TMDB API v3 with automatic language fallback and 429 retry.
type TMDBClient struct {
	BaseURL          string
	ImageBaseURL     string
	APIKey           string
	Language         string
	FallbackLanguage string
	HTTPClient       *http.Client
	MaxRetries       int
	RetryBaseDelay   time.Duration
}

// NewTMDBClient constructs a TMDBClient from config.TMDBConfig.
func NewTMDBClient(cfg config.TMDBConfig, httpClient *http.Client) *TMDBClient {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultTMDBBaseURL
	}
	imgBaseURL := strings.TrimRight(strings.TrimSpace(cfg.ImageBaseURL), "/")
	if imgBaseURL == "" {
		imgBaseURL = defaultTMDBImageBaseURL
	}
	lang := strings.TrimSpace(cfg.Language)
	if lang == "" {
		lang = defaultTMDBLanguage
	}
	fallbackLang := strings.TrimSpace(cfg.FallbackLanguage)
	if fallbackLang == "" {
		fallbackLang = defaultTMDBFallbackLanguage
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTMDBTimeout}
	}
	return &TMDBClient{
		BaseURL:          baseURL,
		ImageBaseURL:     imgBaseURL,
		APIKey:           strings.TrimSpace(cfg.APIKey),
		Language:         lang,
		FallbackLanguage: fallbackLang,
		HTTPClient:       httpClient,
		MaxRetries:       defaultTMDBMaxRetries,
		RetryBaseDelay:   defaultTMDBRetryBaseDelay,
	}
}

// Enabled reports whether an API key has been configured for TMDB queries.
func (c *TMDBClient) Enabled() bool {
	return c != nil && strings.TrimSpace(c.APIKey) != ""
}

// TMDBSearchResult represents a single item returned by /search/movie or /search/tv.
type TMDBSearchResult struct {
	ID            int     `json:"id"`
	Title         string  `json:"title"`          // movie
	OriginalTitle string  `json:"original_title"` // movie
	Name          string  `json:"name"`           // tv
	OriginalName  string  `json:"original_name"`  // tv
	Overview      string  `json:"overview"`
	ReleaseDate   string  `json:"release_date"`   // movie
	FirstAirDate  string  `json:"first_air_date"` // tv
	PosterPath    string  `json:"poster_path"`
	BackdropPath  string  `json:"backdrop_path"`
	VoteAverage   float64 `json:"vote_average"`
	Popularity    float64 `json:"popularity"`
}

// DisplayTitle returns Title (for movies) or Name (for TV shows).
func (r TMDBSearchResult) DisplayTitle() string {
	return firstNonEmpty(r.Title, r.Name, r.OriginalTitle, r.OriginalName)
}

// Year returns the 4-digit release or first-air year, or 0 if unavailable.
func (r TMDBSearchResult) Year() int {
	return parseYearFromDate(firstNonEmpty(r.ReleaseDate, r.FirstAirDate))
}

type tmdbSearchResponse struct {
	Page         int                `json:"page"`
	Results      []TMDBSearchResult `json:"results"`
	TotalResults int                `json:"total_results"`
	TotalPages   int                `json:"total_pages"`
}

type TMDBGenre struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type TMDBCastMember struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Character   string `json:"character"`
	ProfilePath string `json:"profile_path"`
	Order       int    `json:"order"`
}

type TMDBCrewMember struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Department  string `json:"department"`
	Job         string `json:"job"`
	ProfilePath string `json:"profile_path"`
}

type TMDBCredits struct {
	Cast []TMDBCastMember `json:"cast"`
	Crew []TMDBCrewMember `json:"crew"`
}

type TMDBExternalIDs struct {
	IMDBID string `json:"imdb_id"`
	TVDBID int    `json:"tvdb_id"`
}

type TMDBCreator struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	ProfilePath string `json:"profile_path"`
}

// TMDBMovie holds full movie details fetched from /movie/{id}?append_to_response=credits,external_ids.
type TMDBMovie struct {
	ID            int             `json:"id"`
	Title         string          `json:"title"`
	OriginalTitle string          `json:"original_title"`
	Overview      string          `json:"overview"`
	Tagline       string          `json:"tagline"`
	ReleaseDate   string          `json:"release_date"`
	Runtime       int             `json:"runtime"`
	VoteAverage   float64         `json:"vote_average"`
	PosterPath    string          `json:"poster_path"`
	BackdropPath  string          `json:"backdrop_path"`
	IMDBID        string          `json:"imdb_id"`
	Genres        []TMDBGenre     `json:"genres"`
	Credits       TMDBCredits     `json:"credits"`
	ExternalIDs   TMDBExternalIDs `json:"external_ids"`
}

// ToMeta converts TMDBMovie into the normalized TMDBMeta structure for merging with NFO.
func (m *TMDBMovie) ToMeta() *TMDBMeta {
	if m == nil {
		return nil
	}
	genres := make([]string, 0, len(m.Genres))
	for _, g := range m.Genres {
		if name := strings.TrimSpace(g.Name); name != "" {
			genres = append(genres, name)
		}
	}
	return &TMDBMeta{
		Title:           strings.TrimSpace(m.Title),
		OriginalTitle:   strings.TrimSpace(m.OriginalTitle),
		Overview:        strings.TrimSpace(m.Overview),
		Year:            parseYearFromDate(m.ReleaseDate),
		PremiereDate:    normalizeDate(m.ReleaseDate),
		CommunityRating: m.VoteAverage,
		Genres:          genres,
		People:          creditsToPeople(m.Credits, nil),
		TMDBID:          strconv.Itoa(m.ID),
		IMDBID:          firstNonEmpty(m.IMDBID, m.ExternalIDs.IMDBID),
		Artwork: ArtworkMeta{
			PosterPath:   strings.TrimSpace(m.PosterPath),
			BackdropPath: strings.TrimSpace(m.BackdropPath),
		},
	}
}

type TMDBSeasonSummary struct {
	ID           int    `json:"id"`
	SeasonNumber int    `json:"season_number"`
	Name         string `json:"name"`
	Overview     string `json:"overview"`
	AirDate      string `json:"air_date"`
	EpisodeCount int    `json:"episode_count"`
	PosterPath   string `json:"poster_path"`
}

// TMDBTV holds full TV show details fetched from /tv/{id}?append_to_response=credits,external_ids.
type TMDBTV struct {
	ID           int                 `json:"id"`
	Name         string              `json:"name"`
	OriginalName string              `json:"original_name"`
	Overview     string              `json:"overview"`
	FirstAirDate string              `json:"first_air_date"`
	VoteAverage  float64             `json:"vote_average"`
	PosterPath   string              `json:"poster_path"`
	BackdropPath string              `json:"backdrop_path"`
	Genres       []TMDBGenre         `json:"genres"`
	CreatedBy    []TMDBCreator       `json:"created_by"`
	Seasons      []TMDBSeasonSummary `json:"seasons"`
	Credits      TMDBCredits         `json:"credits"`
	ExternalIDs  TMDBExternalIDs     `json:"external_ids"`
}

// ToMeta converts TMDBTV into the normalized TMDBMeta structure for merging with NFO.
func (t *TMDBTV) ToMeta() *TMDBMeta {
	if t == nil {
		return nil
	}
	genres := make([]string, 0, len(t.Genres))
	for _, g := range t.Genres {
		if name := strings.TrimSpace(g.Name); name != "" {
			genres = append(genres, name)
		}
	}
	return &TMDBMeta{
		Title:           strings.TrimSpace(t.Name),
		OriginalTitle:   strings.TrimSpace(t.OriginalName),
		Overview:        strings.TrimSpace(t.Overview),
		Year:            parseYearFromDate(t.FirstAirDate),
		PremiereDate:    normalizeDate(t.FirstAirDate),
		CommunityRating: t.VoteAverage,
		Genres:          genres,
		People:          creditsToPeople(t.Credits, t.CreatedBy),
		TMDBID:          strconv.Itoa(t.ID),
		IMDBID:          strings.TrimSpace(t.ExternalIDs.IMDBID),
		Artwork: ArtworkMeta{
			PosterPath:   strings.TrimSpace(t.PosterPath),
			BackdropPath: strings.TrimSpace(t.BackdropPath),
		},
	}
}

// TMDBEpisode holds episode details inside a TMDBSeason response.
type TMDBEpisode struct {
	ID            int              `json:"id"`
	SeasonNumber  int              `json:"season_number"`
	EpisodeNumber int              `json:"episode_number"`
	Name          string           `json:"name"`
	Overview      string           `json:"overview"`
	AirDate       string           `json:"air_date"`
	Runtime       int              `json:"runtime"`
	StillPath     string           `json:"still_path"`
	VoteAverage   float64          `json:"vote_average"`
	Crew          []TMDBCrewMember `json:"crew"`
	GuestStars    []TMDBCastMember `json:"guest_stars"`
}

// ToMeta converts TMDBEpisode into the normalized TMDBMeta structure.
func (e *TMDBEpisode) ToMeta() *TMDBMeta {
	if e == nil {
		return nil
	}
	return &TMDBMeta{
		Title:           strings.TrimSpace(e.Name),
		Overview:        strings.TrimSpace(e.Overview),
		Year:            parseYearFromDate(e.AirDate),
		PremiereDate:    normalizeDate(e.AirDate),
		CommunityRating: e.VoteAverage,
		SeasonNumber:    e.SeasonNumber,
		HasSeason:       true,
		EpisodeNumber:   e.EpisodeNumber,
		HasEpisode:      true,
		People:          creditsToPeople(TMDBCredits{Cast: e.GuestStars, Crew: e.Crew}, nil),
		TMDBID:          strconv.Itoa(e.ID),
		Artwork: ArtworkMeta{
			StillPath: strings.TrimSpace(e.StillPath),
		},
	}
}

// TMDBSeason holds season details and its episode list fetched from /tv/{tvID}/season/{seasonNum}.
type TMDBSeason struct {
	ID           int           `json:"id"`
	SeasonNumber int           `json:"season_number"`
	Name         string        `json:"name"`
	Overview     string        `json:"overview"`
	AirDate      string        `json:"air_date"`
	PosterPath   string        `json:"poster_path"`
	Episodes     []TMDBEpisode `json:"episodes"`
}

// ToMeta converts TMDBSeason into the normalized TMDBMeta structure.
func (s *TMDBSeason) ToMeta() *TMDBMeta {
	if s == nil {
		return nil
	}
	return &TMDBMeta{
		Title:        strings.TrimSpace(s.Name),
		Overview:     strings.TrimSpace(s.Overview),
		Year:         parseYearFromDate(s.AirDate),
		PremiereDate: normalizeDate(s.AirDate),
		SeasonNumber: s.SeasonNumber,
		HasSeason:    true,
		TMDBID:       strconv.Itoa(s.ID),
		Artwork: ArtworkMeta{
			PosterPath: strings.TrimSpace(s.PosterPath),
		},
	}
}

// SearchMovie searches TMDB for movies matching title and optional release year.
func (c *TMDBClient) SearchMovie(ctx context.Context, title string, year int) ([]TMDBSearchResult, error) {
	if !c.Enabled() {
		return nil, errors.New("tmdb api key is not configured")
	}
	q := url.Values{}
	q.Set("query", strings.TrimSpace(title))
	q.Set("language", c.effectiveLanguage())
	q.Set("include_adult", "false")
	if year > 0 {
		q.Set("year", strconv.Itoa(year))
	}

	var resp tmdbSearchResponse
	if err := c.getJSON(ctx, "/search/movie", q, &resp); err != nil {
		return nil, err
	}
	return resp.Results, nil
}

// GetMovie fetches movie details (including credits & external_ids) and automatically falls
// back from Language (e.g. zh-CN) to FallbackLanguage (e.g. en-US) when localized title or
// overview is empty.
func (c *TMDBClient) GetMovie(ctx context.Context, tmdbID int) (*TMDBMovie, error) {
	if !c.Enabled() {
		return nil, errors.New("tmdb api key is not configured")
	}
	endpoint := fmt.Sprintf("/movie/%d", tmdbID)
	q := url.Values{}
	q.Set("language", c.effectiveLanguage())
	q.Set("append_to_response", "credits,external_ids")

	var movie TMDBMovie
	if err := c.getJSON(ctx, endpoint, q, &movie); err != nil {
		return nil, err
	}

	if c.shouldFallback() && (strings.TrimSpace(movie.Title) == "" || strings.TrimSpace(movie.Overview) == "") {
		fq := url.Values{}
		fq.Set("language", c.effectiveFallbackLanguage())
		var fb TMDBMovie
		if err := c.getJSON(ctx, endpoint, fq, &fb); err == nil {
			if strings.TrimSpace(movie.Title) == "" {
				movie.Title = fb.Title
			}
			if strings.TrimSpace(movie.Overview) == "" {
				movie.Overview = fb.Overview
			}
			if strings.TrimSpace(movie.Tagline) == "" {
				movie.Tagline = fb.Tagline
			}
			if strings.TrimSpace(movie.PosterPath) == "" {
				movie.PosterPath = fb.PosterPath
			}
			if strings.TrimSpace(movie.BackdropPath) == "" {
				movie.BackdropPath = fb.BackdropPath
			}
			if len(movie.Genres) == 0 {
				movie.Genres = fb.Genres
			}
		}
	}

	return &movie, nil
}

// SearchTV searches TMDB for TV shows matching title and optional first-air year.
func (c *TMDBClient) SearchTV(ctx context.Context, title string, year int) ([]TMDBSearchResult, error) {
	if !c.Enabled() {
		return nil, errors.New("tmdb api key is not configured")
	}
	q := url.Values{}
	q.Set("query", strings.TrimSpace(title))
	q.Set("language", c.effectiveLanguage())
	q.Set("include_adult", "false")
	if year > 0 {
		q.Set("first_air_date_year", strconv.Itoa(year))
	}

	var resp tmdbSearchResponse
	if err := c.getJSON(ctx, "/search/tv", q, &resp); err != nil {
		return nil, err
	}
	return resp.Results, nil
}

// GetTV fetches TV show details (including credits & external_ids) and automatically falls
// back from Language to FallbackLanguage when localized name or overview is empty.
func (c *TMDBClient) GetTV(ctx context.Context, tmdbID int) (*TMDBTV, error) {
	if !c.Enabled() {
		return nil, errors.New("tmdb api key is not configured")
	}
	endpoint := fmt.Sprintf("/tv/%d", tmdbID)
	q := url.Values{}
	q.Set("language", c.effectiveLanguage())
	q.Set("append_to_response", "credits,external_ids")

	var tv TMDBTV
	if err := c.getJSON(ctx, endpoint, q, &tv); err != nil {
		return nil, err
	}

	if c.shouldFallback() && (strings.TrimSpace(tv.Name) == "" || strings.TrimSpace(tv.Overview) == "") {
		fq := url.Values{}
		fq.Set("language", c.effectiveFallbackLanguage())
		var fb TMDBTV
		if err := c.getJSON(ctx, endpoint, fq, &fb); err == nil {
			if strings.TrimSpace(tv.Name) == "" {
				tv.Name = fb.Name
			}
			if strings.TrimSpace(tv.Overview) == "" {
				tv.Overview = fb.Overview
			}
			if strings.TrimSpace(tv.PosterPath) == "" {
				tv.PosterPath = fb.PosterPath
			}
			if strings.TrimSpace(tv.BackdropPath) == "" {
				tv.BackdropPath = fb.BackdropPath
			}
			if len(tv.Genres) == 0 {
				tv.Genres = fb.Genres
			}
		}
	}

	return &tv, nil
}

// GetSeason fetches a TV season and its episodes (including stills), falling back to
// FallbackLanguage when the season or any episode is missing localized name or overview.
func (c *TMDBClient) GetSeason(ctx context.Context, tvID, seasonNum int) (*TMDBSeason, error) {
	if !c.Enabled() {
		return nil, errors.New("tmdb api key is not configured")
	}
	endpoint := fmt.Sprintf("/tv/%d/season/%d", tvID, seasonNum)
	q := url.Values{}
	q.Set("language", c.effectiveLanguage())

	var season TMDBSeason
	if err := c.getJSON(ctx, endpoint, q, &season); err != nil {
		return nil, err
	}

	needsFallback := strings.TrimSpace(season.Name) == "" || strings.TrimSpace(season.Overview) == ""
	if !needsFallback {
		for _, ep := range season.Episodes {
			if strings.TrimSpace(ep.Name) == "" || strings.TrimSpace(ep.Overview) == "" {
				needsFallback = true
				break
			}
		}
	}

	if c.shouldFallback() && needsFallback {
		fq := url.Values{}
		fq.Set("language", c.effectiveFallbackLanguage())
		var fb TMDBSeason
		if err := c.getJSON(ctx, endpoint, fq, &fb); err == nil {
			if strings.TrimSpace(season.Name) == "" {
				season.Name = fb.Name
			}
			if strings.TrimSpace(season.Overview) == "" {
				season.Overview = fb.Overview
			}
			if strings.TrimSpace(season.PosterPath) == "" {
				season.PosterPath = fb.PosterPath
			}
			fbEps := make(map[int]TMDBEpisode, len(fb.Episodes))
			for _, ep := range fb.Episodes {
				fbEps[ep.EpisodeNumber] = ep
			}
			for i := range season.Episodes {
				ep := &season.Episodes[i]
				if fep, ok := fbEps[ep.EpisodeNumber]; ok {
					if strings.TrimSpace(ep.Name) == "" {
						ep.Name = fep.Name
					}
					if strings.TrimSpace(ep.Overview) == "" {
						ep.Overview = fep.Overview
					}
					if strings.TrimSpace(ep.StillPath) == "" {
						ep.StillPath = fep.StillPath
					}
				}
			}
		}
	}

	return &season, nil
}

func (c *TMDBClient) effectiveBaseURL() string {
	b := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if b == "" {
		return defaultTMDBBaseURL
	}
	return b
}

func (c *TMDBClient) effectiveLanguage() string {
	l := strings.TrimSpace(c.Language)
	if l == "" {
		return defaultTMDBLanguage
	}
	return l
}

func (c *TMDBClient) effectiveFallbackLanguage() string {
	l := strings.TrimSpace(c.FallbackLanguage)
	if l == "" {
		return defaultTMDBFallbackLanguage
	}
	return l
}

func (c *TMDBClient) shouldFallback() bool {
	fb := strings.TrimSpace(c.FallbackLanguage)
	if fb == "" {
		return false
	}
	return !strings.EqualFold(fb, c.effectiveLanguage())
}

func (c *TMDBClient) isBearerToken() bool {
	// TMDB v4 Read Access Tokens are JWTs (three dot-separated base64 segments).
	return strings.Count(c.APIKey, ".") == 2 && len(c.APIKey) > 64
}

func (c *TMDBClient) getJSON(ctx context.Context, endpoint string, query url.Values, dst any) error {
	params := url.Values{}
	for k, vals := range query {
		params[k] = append([]string(nil), vals...)
	}
	bearer := c.isBearerToken()
	if !bearer {
		params.Set("api_key", c.APIKey)
	}

	fullURL := c.effectiveBaseURL() + endpoint
	if encoded := params.Encode(); encoded != "" {
		fullURL += "?" + encoded
	}

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultTMDBTimeout}
	}
	maxRetries := c.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	baseDelay := c.RetryBaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultTMDBRetryBaseDelay
	}

	for attempt := 0; attempt <= maxRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
		if err != nil {
			return fmt.Errorf("build tmdb request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		if bearer {
			req.Header.Set("Authorization", "Bearer "+c.APIKey)
		}

		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("tmdb request %s: %w", endpoint, err)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()

			if attempt == maxRetries {
				return &TMDBError{StatusCode: http.StatusTooManyRequests, Message: "rate limit exceeded after retries"}
			}
			delay := retryAfter
			if delay <= 0 {
				delay = baseDelay << attempt
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read tmdb response %s: %w", endpoint, readErr)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			var errPayload struct {
				StatusMessage string `json:"status_message"`
			}
			_ = json.Unmarshal(body, &errPayload)
			return &TMDBError{
				StatusCode: resp.StatusCode,
				Message:    strings.TrimSpace(errPayload.StatusMessage),
			}
		}

		if err := json.Unmarshal(body, dst); err != nil {
			return fmt.Errorf("decode tmdb response %s: %w", endpoint, err)
		}
		return nil
	}

	return errors.New("tmdb request failed unexpectedly")
}

func parseRetryAfter(hdr string) time.Duration {
	hdr = strings.TrimSpace(hdr)
	if hdr == "" {
		return 0
	}
	if secs, err := strconv.Atoi(hdr); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(hdr); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func parseYearFromDate(dateStr string) int {
	dateStr = strings.TrimSpace(dateStr)
	if len(dateStr) < 4 {
		return 0
	}
	y, err := strconv.Atoi(dateStr[:4])
	if err != nil || y <= 0 {
		return 0
	}
	return y
}

func creditsToPeople(credits TMDBCredits, creators []TMDBCreator) []PersonMeta {
	cast := append([]TMDBCastMember(nil), credits.Cast...)
	sort.SliceStable(cast, func(i, j int) bool {
		return cast[i].Order < cast[j].Order
	})

	var people []PersonMeta
	seen := make(map[string]bool)
	order := 0

	addPerson := func(p PersonMeta) {
		p.Name = strings.TrimSpace(p.Name)
		if p.Name == "" {
			return
		}
		key := p.Type + ":" + strings.ToLower(p.Name)
		if seen[key] {
			return
		}
		seen[key] = true
		p.SortOrder = order
		order++
		people = append(people, p)
	}

	for _, c := range cast {
		var idStr string
		if c.ID > 0 {
			idStr = strconv.Itoa(c.ID)
		}
		addPerson(PersonMeta{
			Name:      c.Name,
			Role:      strings.TrimSpace(c.Character),
			Type:      "Actor",
			TMDBID:    idStr,
			ImagePath: strings.TrimSpace(c.ProfilePath),
		})
	}

	for _, cr := range credits.Crew {
		if strings.EqualFold(cr.Job, "Director") {
			var idStr string
			if cr.ID > 0 {
				idStr = strconv.Itoa(cr.ID)
			}
			addPerson(PersonMeta{
				Name:      cr.Name,
				Type:      "Director",
				TMDBID:    idStr,
				ImagePath: strings.TrimSpace(cr.ProfilePath),
			})
		}
	}

	hasWriter := false
	for _, cr := range credits.Crew {
		job := strings.ToLower(strings.TrimSpace(cr.Job))
		if job == "writer" || job == "screenplay" || job == "story" || job == "teleplay" {
			var idStr string
			if cr.ID > 0 {
				idStr = strconv.Itoa(cr.ID)
			}
			addPerson(PersonMeta{
				Name:      cr.Name,
				Type:      "Writer",
				TMDBID:    idStr,
				ImagePath: strings.TrimSpace(cr.ProfilePath),
			})
			hasWriter = true
		}
	}

	if !hasWriter {
		for _, cr := range creators {
			var idStr string
			if cr.ID > 0 {
				idStr = strconv.Itoa(cr.ID)
			}
			addPerson(PersonMeta{
				Name:      cr.Name,
				Type:      "Writer",
				TMDBID:    idStr,
				ImagePath: strings.TrimSpace(cr.ProfilePath),
			})
		}
	}

	return people
}
