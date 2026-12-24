package scanner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/qbisi/finlist/internal/config"
	"github.com/qbisi/finlist/internal/db"
	"github.com/qbisi/finlist/internal/metadata"
	"github.com/qbisi/finlist/internal/probe"
	"github.com/qbisi/finlist/internal/vfs"
)

const (
	defaultScanConcurrency = 2
	maxScanConcurrency     = 8
	maxNFOBytes            = 2 << 20  // 2 MiB safety cap for XML NFO files
	maxVFSImageBytes       = 25 << 20 // 25 MiB safety cap for local artwork
)

// ErrScanInProgress is returned when a manual scan is requested while another scan is running.
var ErrScanInProgress = errors.New("scanner: scan already in progress")

// ScanStatus reports the current or most recent manual scan state and counters.
type ScanStatus struct {
	Running        bool      `json:"running"`
	CurrentLibrary string    `json:"current_library,omitempty"`
	StartedAt      time.Time `json:"started_at,omitempty"`
	FinishedAt     time.Time `json:"finished_at,omitempty"`
	ScannedFiles   int       `json:"scanned_files"`
	Added          int       `json:"added"`
	Updated        int       `json:"updated"`
	Skipped        int       `json:"skipped"`
	Deleted        int       `json:"deleted"`
	Errors         []string  `json:"errors,omitempty"`
}

// Scanner performs manual, concurrency-bounded incremental library scans against a read-only VFS.
// It never starts background timers or periodic scans.
type Scanner struct {
	cfg        *config.Config
	store      *db.Store
	vfs        *vfs.VFS
	tmdb       *metadata.TMDBClient
	images     *metadata.ImageCache
	logger     *slog.Logger
	httpClient *http.Client

	mu               sync.Mutex
	status           ScanStatus
	onLibraryChanged func([]string)

	// probeCount records total probe.ProbeMedia invocations across scans (useful for tests/metrics).
	probeCount atomic.Int64
}

// New constructs a Scanner. No background goroutines or timers are started.
func New(
	cfg *config.Config,
	store *db.Store,
	vfsMgr *vfs.VFS,
	tmdb *metadata.TMDBClient,
	images *metadata.ImageCache,
	logger *slog.Logger,
) *Scanner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Scanner{
		cfg:        cfg,
		store:      store,
		vfs:        vfsMgr,
		tmdb:       tmdb,
		images:     images,
		logger:     logger,
		httpClient: newRangeHTTPClient(),
	}
}

// SetOnLibraryChanged registers an optional callback invoked with changed item IDs after a scan completes.
func (s *Scanner) SetOnLibraryChanged(fn func([]string)) {
	s.mu.Lock()
	s.onLibraryChanged = fn
	s.mu.Unlock()
}

// Status returns a snapshot of the current or most recent scan status.
func (s *Scanner) Status() ScanStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.status
	if len(s.status.Errors) > 0 {
		cp.Errors = append([]string(nil), s.status.Errors...)
	}
	return cp
}

// ScanAll manually scans every configured library sequentially under the global single-run guard.
func (s *Scanner) ScanAll(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.beginScan(); err != nil {
		return err
	}

	var changedIDs []string
	var scanErr error
	defer func() {
		s.finishScan(changedIDs)
	}()

	libs, err := s.resolveLibraries(ctx)
	if err != nil {
		s.addError(err.Error())
		return err
	}

	// Ensure fresh directory listings on manual scan.
	if s.vfs != nil {
		s.vfs.InvalidateAll()
	}

	changedSet := make(map[string]struct{})
	for _, lib := range libs {
		if err := ctx.Err(); err != nil {
			scanErr = err
			break
		}
		libChanged, err := s.scanOneLibrary(ctx, lib)
		for _, id := range libChanged {
			changedSet[id] = struct{}{}
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				scanErr = err
				break
			}
			s.addError(fmt.Sprintf("library %s: %v", lib.Name, err))
		}
	}

	changedIDs = sortedKeys(changedSet)
	return scanErr
}

// ScanLibrary manually scans a single library by ID under the global single-run guard.
func (s *Scanner) ScanLibrary(ctx context.Context, libraryID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.beginScan(); err != nil {
		return err
	}

	var changedIDs []string
	defer func() {
		s.finishScan(changedIDs)
	}()

	lib, err := s.resolveLibraryByID(ctx, libraryID)
	if err != nil {
		s.addError(err.Error())
		return err
	}

	if s.vfs != nil {
		s.vfs.InvalidateAll()
	}

	changed, err := s.scanOneLibrary(ctx, *lib)
	changedIDs = changed
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.addError(fmt.Sprintf("library %s: %v", lib.Name, err))
		}
		return err
	}
	return nil
}

func (s *Scanner) beginScan() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status.Running {
		return ErrScanInProgress
	}
	s.status = ScanStatus{
		Running:   true,
		StartedAt: time.Now().UTC(),
	}
	return nil
}

func (s *Scanner) finishScan(changedIDs []string) {
	s.mu.Lock()
	s.status.Running = false
	s.status.CurrentLibrary = ""
	s.status.FinishedAt = time.Now().UTC()
	cb := s.onLibraryChanged
	s.mu.Unlock()

	if cb != nil && len(changedIDs) > 0 {
		cb(changedIDs)
	}
}

func (s *Scanner) setCurrentLibrary(name string) {
	s.mu.Lock()
	s.status.CurrentLibrary = name
	s.mu.Unlock()
}

func (s *Scanner) addError(msg string) {
	s.mu.Lock()
	s.status.Errors = append(s.status.Errors, msg)
	s.mu.Unlock()
}

func (s *Scanner) incScanned() {
	s.mu.Lock()
	s.status.ScannedFiles++
	s.mu.Unlock()
}

func (s *Scanner) incAdded() {
	s.mu.Lock()
	s.status.Added++
	s.mu.Unlock()
}

func (s *Scanner) incUpdated() {
	s.mu.Lock()
	s.status.Updated++
	s.mu.Unlock()
}

func (s *Scanner) incSkipped() {
	s.mu.Lock()
	s.status.Skipped++
	s.mu.Unlock()
}

func (s *Scanner) addDeleted(n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	s.status.Deleted += n
	s.mu.Unlock()
}

func (s *Scanner) resolveLibraries(ctx context.Context) ([]db.Library, error) {
	if s.store == nil {
		return nil, errors.New("scanner: nil store")
	}
	libs, err := s.store.ListLibraries(ctx)
	if err != nil {
		return nil, fmt.Errorf("list libraries: %w", err)
	}
	if len(libs) == 0 && s.cfg != nil && len(s.cfg.Libraries) > 0 {
		return s.syncConfigLibraries(ctx)
	}
	return libs, nil
}

func (s *Scanner) resolveLibraryByID(ctx context.Context, libraryID string) (*db.Library, error) {
	if s.store == nil {
		return nil, errors.New("scanner: nil store")
	}
	lib, err := s.store.GetLibrary(ctx, libraryID)
	if err == nil {
		return lib, nil
	}
	if errors.Is(err, db.ErrNotFound) && s.cfg != nil && len(s.cfg.Libraries) > 0 {
		if _, syncErr := s.syncConfigLibraries(ctx); syncErr == nil {
			if lib2, err2 := s.store.GetLibrary(ctx, libraryID); err2 == nil {
				return lib2, nil
			}
		}
	}
	return nil, fmt.Errorf("get library %q: %w", libraryID, err)
}

func (s *Scanner) syncConfigLibraries(ctx context.Context) ([]db.Library, error) {
	toSync := make([]db.Library, 0, len(s.cfg.Libraries))
	for _, lc := range s.cfg.Libraries {
		toSync = append(toSync, db.Library{
			Name:           lc.Name,
			CollectionType: lc.Type,
			VFSPaths:       lc.Paths,
		})
	}
	return s.store.SyncLibraries(ctx, toSync)
}

func (s *Scanner) concurrencyForLibrary(lib db.Library) int {
	concurrency := defaultScanConcurrency
	if s.cfg != nil {
		for _, lc := range s.cfg.Libraries {
			if lc.Name == lib.Name || db.DeterministicID("library", lc.Name) == lib.ID {
				if lc.ScanConcurrency > 0 {
					concurrency = lc.ScanConcurrency
				}
				break
			}
		}
	}
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > maxScanConcurrency {
		concurrency = maxScanConcurrency
	}
	return concurrency
}

func (s *Scanner) ffprobePath() string {
	if s.cfg != nil && strings.TrimSpace(s.cfg.Server.FFprobePath) != "" {
		return s.cfg.Server.FFprobePath
	}
	return "ffprobe"
}

// dirListing holds all files and precomputed sidecar matches for a single VFS directory.
type dirListing struct {
	dirPath  string
	files    []vfs.Obj
	byName   map[string]vfs.Obj
	videos   []vfs.Obj
	sidecars metadata.SidecarSet
}

type discoveredVideo struct {
	rootPath string
	dirPath  string
	obj      vfs.Obj
}

func (s *Scanner) scanOneLibrary(ctx context.Context, lib db.Library) ([]string, error) {
	if s.vfs == nil {
		return nil, errors.New("scanner: nil vfs")
	}
	s.setCurrentLibrary(lib.Name)
	s.logger.Info("starting library scan", "library", lib.Name, "type", lib.CollectionType, "paths", lib.VFSPaths)

	dirMap := make(map[string]*dirListing)
	var videos []discoveredVideo
	seenVideoPaths := make(map[string]struct{})
	walkHadError := false

	for _, rawRoot := range lib.VFSPaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rootPath := vfs.CleanPath(rawRoot)
		err := s.vfs.Walk(ctx, rootPath, func(obj vfs.Obj) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if obj.IsDir {
				if _, ok := dirMap[obj.Path]; !ok {
					dirMap[obj.Path] = &dirListing{
						dirPath: obj.Path,
						byName:  make(map[string]vfs.Obj),
					}
				}
				return nil
			}
			// Ignore macOS AppleDouble resource fork files.
			if strings.HasPrefix(obj.Name, "._") {
				return nil
			}

			dirPath := path.Dir(obj.Path)
			dl, ok := dirMap[dirPath]
			if !ok {
				dl = &dirListing{
					dirPath: dirPath,
					byName:  make(map[string]vfs.Obj),
				}
				dirMap[dirPath] = dl
			}
			dl.files = append(dl.files, obj)
			dl.byName[obj.Name] = obj

			if metadata.IsSupportedVideo(obj.Name) {
				if _, dup := seenVideoPaths[obj.Path]; !dup {
					seenVideoPaths[obj.Path] = struct{}{}
					dl.videos = append(dl.videos, obj)
					videos = append(videos, discoveredVideo{
						rootPath: rootPath,
						dirPath:  dirPath,
						obj:      obj,
					})
				}
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			walkHadError = true
			msg := fmt.Sprintf("walk %s: %v", rootPath, err)
			s.logger.Warn("library walk failed", "library", lib.Name, "path", rootPath, "err", err)
			s.addError(msg)
		}
	}

	// Compute deterministic sidecar matching for every discovered directory.
	for _, dl := range dirMap {
		videoNames := make([]string, len(dl.videos))
		for i, v := range dl.videos {
			videoNames[i] = v.Name
		}
		allNames := make([]string, len(dl.files))
		for i, f := range dl.files {
			allNames[i] = f.Name
		}
		dl.sidecars = metadata.MatchSidecars(videoNames, allNames)
	}

	// Deterministic processing order.
	sort.Slice(videos, func(i, j int) bool {
		return videos[i].obj.Path < videos[j].obj.Path
	})

	workers := s.concurrencyForLibrary(lib)
	sem := make(chan struct{}, workers)

	var (
		wg         sync.WaitGroup
		changedMu  sync.Mutex
		changedSet = make(map[string]struct{})
		tvState    = newTVScanState()
	)
	recordChanged := func(ids ...string) {
		if len(ids) == 0 {
			return
		}
		changedMu.Lock()
		for _, id := range ids {
			if id != "" {
				changedSet[id] = struct{}{}
			}
		}
		changedMu.Unlock()
	}

	for _, dv := range videos {
		select {
		case <-ctx.Done():
			wg.Wait()
			return sortedKeys(changedSet), ctx.Err()
		case sem <- struct{}{}:
		}

		wg.Add(1)
		go func(dv discoveredVideo) {
			defer func() {
				<-sem
				wg.Done()
			}()

			s.incScanned()
			dl := dirMap[dv.dirPath]

			var (
				changed []string
				err     error
			)
			switch lib.CollectionType {
			case "tvshows":
				changed, err = s.processEpisode(ctx, lib, dv, dl, dirMap, tvState)
			default:
				changed, err = s.processMovie(ctx, lib, dv, dl)
			}
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return
				}
				s.logger.Warn("failed to scan media file", "library", lib.Name, "path", dv.obj.Path, "err", err)
				s.addError(fmt.Sprintf("%s: %v", dv.obj.Path, err))
				return
			}
			recordChanged(changed...)
		}(dv)
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return sortedKeys(changedSet), err
	}

	// Clean up removed files only when the library walk completed cleanly.
	if !walkHadError {
		keepPaths := make([]string, len(videos))
		for i, dv := range videos {
			keepPaths[i] = dv.obj.Path
		}
		removed, err := s.store.DeleteMissingMediaFiles(ctx, lib.ID, keepPaths)
		if err != nil {
			s.logger.Warn("failed to delete missing media files", "library", lib.Name, "err", err)
			s.addError(fmt.Sprintf("cleanup %s: %v", lib.Name, err))
		} else if removed > 0 {
			s.addDeleted(removed)
			if len(changedSet) == 0 {
				recordChanged(lib.ID)
			}
		}
	}

	s.logger.Info("finished library scan", "library", lib.Name, "videos", len(videos), "workers", workers)
	return sortedKeys(changedSet), nil
}

// ---------------------------------------------------------------------------
// Movie Processing
// ---------------------------------------------------------------------------

func (s *Scanner) processMovie(
	ctx context.Context,
	lib db.Library,
	dv discoveredVideo,
	dl *dirListing,
) ([]string, error) {
	videoObj := dv.obj
	movieID := db.DeterministicID("movie", lib.ID+"\x00"+videoObj.Path)
	videoSidecars := dl.sidecars.Videos[videoObj.Name]

	nfoObj, hasNFO := resolveMovieNFO(dl, videoSidecars)
	nfoHash := ""
	if hasNFO {
		nfoHash = nfoObj.Fingerprint()
	}

	localImgs := collectMovieLocalImages(dv.rootPath, dv.dirPath, dl, videoSidecars)
	fp := videoObj.Fingerprint()

	existingMF, mfErr := s.store.GetMediaFileByPath(ctx, videoObj.Path)
	isUpdate := mfErr == nil
	if mfErr != nil && !errors.Is(mfErr, db.ErrNotFound) {
		return nil, fmt.Errorf("lookup media file: %w", mfErr)
	}

	if isUpdate {
		movieID = existingMF.ItemID
	}

	// Incremental skip path: video fingerprint unchanged -> zero re-probes!
	if isUpdate && existingMF.Fingerprint == fp {
		existingItem, itemErr := s.store.GetItem(ctx, movieID)
		if itemErr == nil {
			changed := false

			// Sync external subtitles if changed.
			desiredSubs := buildDBSubtitles(movieID, nextSubtitleStreamIndex(existingMF.Streams), dl, videoSidecars)
			subChanged, err := s.syncSubtitlesIfChanged(ctx, movieID, desiredSubs)
			if err != nil {
				return nil, fmt.Errorf("sync subtitles: %w", err)
			}
			if subChanged {
				changed = true
			}

			// Re-parse metadata if NFO changed.
			if existingItem.NFOHash != nfoHash {
				if err := s.refreshMovieMetadata(ctx, lib, dv, movieID, existingItem.RuntimeTicks, nfoObj, hasNFO, nfoHash, localImgs); err != nil {
					return nil, err
				}
				changed = true
			} else {
				// Still sync local sidecar images if new/updated artwork appeared.
				imgChanged, err := s.syncLocalOnlyImages(ctx, movieID, localImgs)
				if err != nil {
					s.logger.Warn("sync local movie images failed", "path", videoObj.Path, "err", err)
				}
				if imgChanged {
					changed = true
				}
			}

			if changed {
				s.incUpdated()
				return []string{movieID}, nil
			}
			s.incSkipped()
			return nil, nil
		}
		if !errors.Is(itemErr, db.ErrNotFound) {
			return nil, fmt.Errorf("get existing movie item: %w", itemErr)
		}
	}

	// Probe container metadata via mediastub/core + ffprobe.
	probeRes, err := s.probeVideo(ctx, videoObj)
	if err != nil {
		return nil, fmt.Errorf("probe video: %w", err)
	}

	if err := s.refreshMovieMetadata(ctx, lib, dv, movieID, probeRes.RuntimeTicks, nfoObj, hasNFO, nfoHash, localImgs); err != nil {
		return nil, err
	}

	container := probeRes.Container
	if container == "" {
		container = metadata.VideoContainer(videoObj.Name)
	}
	if err := s.store.UpsertMediaFile(ctx, db.MediaFile{
		ItemID:      movieID,
		VFSPath:     videoObj.Path,
		Fingerprint: fp,
		Size:        videoObj.Size,
		ModTime:     videoObj.ModTime,
		ETag:        videoObj.ETag,
		Container:   container,
		Bitrate:     probeRes.Bitrate,
		Streams:     probeRes.Streams,
		Chapters:    probeRes.Chapters,
	}); err != nil {
		return nil, fmt.Errorf("upsert media file: %w", err)
	}

	desiredSubs := buildDBSubtitles(movieID, nextSubtitleStreamIndex(probeRes.Streams), dl, videoSidecars)
	if err := s.store.ReplaceSubtitles(ctx, movieID, desiredSubs); err != nil {
		return nil, fmt.Errorf("replace subtitles: %w", err)
	}

	if isUpdate {
		s.incUpdated()
	} else {
		s.incAdded()
	}
	return []string{movieID}, nil
}

func (s *Scanner) refreshMovieMetadata(
	ctx context.Context,
	lib db.Library,
	dv discoveredVideo,
	movieID string,
	runtimeTicks int64,
	nfoObj vfs.Obj,
	hasNFO bool,
	nfoHash string,
	localImgs []localImageCandidate,
) error {
	relPath := relativeVFSPath(dv.rootPath, dv.obj.Path)
	parsed := metadata.ParseMovieFilename(relPath)

	var nfoData *metadata.NFOData
	if hasNFO {
		if parsedNFO, err := s.readAndParseNFO(ctx, nfoObj.Path); err != nil {
			s.logger.Warn("failed to parse movie NFO", "path", nfoObj.Path, "err", err)
		} else {
			nfoData = parsedNFO
		}
	}

	var tmdbMeta *metadata.TMDBMeta
	if s.needsMovieTMDB(nfoData, localImgs) {
		tmdbMeta = s.fetchMovieTMDB(ctx, nfoData, parsed)
	}

	merged := metadata.MergeMetadata(nfoData, tmdbMeta)

	name := firstNonEmpty(merged.Title, parsed.Title, fileStem(dv.obj.Name))
	sortName := firstNonEmpty(merged.SortTitle, name)
	year := firstNonZero(merged.Year, parsed.Year)
	tmdbID := firstNonEmpty(merged.TMDBID, parsed.TMDBID)
	imdbID := firstNonEmpty(merged.IMDBID, parsed.IMDBID)

	if err := s.store.UpsertItem(ctx, db.Item{
		ID:              movieID,
		LibraryID:       lib.ID,
		ParentID:        lib.ID,
		Type:            "Movie",
		Name:            name,
		OriginalTitle:   merged.OriginalTitle,
		SortName:        sortName,
		Overview:        merged.Overview,
		Year:            year,
		PremiereDate:    merged.PremiereDate,
		CommunityRating: merged.CommunityRating,
		OfficialRating:  merged.OfficialRating,
		TMDBID:          tmdbID,
		IMDBID:          imdbID,
		NFOHash:         nfoHash,
		RuntimeTicks:    runtimeTicks,
		VFSDir:          dv.dirPath,
	}); err != nil {
		return fmt.Errorf("upsert movie item: %w", err)
	}

	if err := s.store.ReplaceItemGenres(ctx, movieID, merged.Genres); err != nil {
		return fmt.Errorf("replace movie genres: %w", err)
	}
	if err := s.store.ReplaceItemPeople(ctx, movieID, toDBPeople(merged.People)); err != nil {
		return fmt.Errorf("replace movie people: %w", err)
	}

	tmdbImgs := buildTMDBImageCandidates(merged.Artwork, false)
	if _, err := s.syncItemImages(ctx, movieID, localImgs, tmdbImgs); err != nil {
		s.logger.Warn("sync movie images failed", "item_id", movieID, "err", err)
	}
	return nil
}

func (s *Scanner) needsMovieTMDB(nfo *metadata.NFOData, localImgs []localImageCandidate) bool {
	if s.tmdb == nil || !s.tmdb.Enabled() {
		return false
	}
	if nfo == nil {
		return true
	}
	if nfo.Title == "" || nfo.Overview == "" || nfo.Year == 0 || nfo.PremiereDate == "" ||
		len(nfo.Genres) == 0 || len(nfo.Actors) == 0 || len(nfo.Directors) == 0 {
		return true
	}
	for _, a := range nfo.Actors {
		if a.Thumb == "" || a.TMDBID == "" {
			return true
		}
	}
	if !hasLocalImageType(localImgs, "Primary") || !hasLocalImageType(localImgs, "Backdrop") {
		return true
	}
	return false
}

func (s *Scanner) fetchMovieTMDB(ctx context.Context, nfo *metadata.NFOData, parsed metadata.ParsedMovie) *metadata.TMDBMeta {
	var nfoTMDB, nfoTitle string
	var nfoYear int
	if nfo != nil {
		nfoTMDB = nfo.TMDBID
		nfoTitle = nfo.Title
		nfoYear = nfo.Year
	}

	tmdbIDStr := firstNonEmpty(nfoTMDB, parsed.TMDBID)
	if id, err := strconv.Atoi(strings.TrimSpace(tmdbIDStr)); err == nil && id > 0 {
		movie, err := s.tmdb.GetMovie(ctx, id)
		if err != nil {
			s.logger.Warn("tmdb GetMovie failed", "tmdb_id", id, "err", err)
			return nil
		}
		return movie.ToMeta()
	}

	title := firstNonEmpty(nfoTitle, parsed.Title)
	year := firstNonZero(nfoYear, parsed.Year)
	if title == "" {
		return nil
	}

	results, err := s.tmdb.SearchMovie(ctx, title, year)
	if err != nil {
		s.logger.Warn("tmdb SearchMovie failed", "title", title, "year", year, "err", err)
		return nil
	}
	if len(results) == 0 && year > 0 {
		results, err = s.tmdb.SearchMovie(ctx, title, 0)
		if err != nil {
			s.logger.Warn("tmdb SearchMovie fallback failed", "title", title, "err", err)
			return nil
		}
	}
	best, ok := pickBestSearchResult(results, year)
	if !ok {
		return nil
	}
	movie, err := s.tmdb.GetMovie(ctx, best.ID)
	if err != nil {
		s.logger.Warn("tmdb GetMovie after search failed", "tmdb_id", best.ID, "err", err)
		return nil
	}
	return movie.ToMeta()
}

// ---------------------------------------------------------------------------
// TV Show / Season / Episode Processing
// ---------------------------------------------------------------------------

type tvSeriesContext struct {
	id      string
	tmdbID  string
	name    string
	changed bool
}

type tvSeasonContext struct {
	id           string
	seasonNumber int
	seriesTMDBID string
	changed      bool

	tmdbOnce   sync.Once
	tmdbSeason *metadata.TMDBSeason
}

func (c *tvSeasonContext) getTMDBEpisode(ctx context.Context, client *metadata.TMDBClient, logger *slog.Logger, epNum int) *metadata.TMDBMeta {
	if client == nil || !client.Enabled() || c.seriesTMDBID == "" {
		return nil
	}
	tvID, err := strconv.Atoi(strings.TrimSpace(c.seriesTMDBID))
	if err != nil || tvID <= 0 {
		return nil
	}
	c.tmdbOnce.Do(func() {
		season, err := client.GetSeason(ctx, tvID, c.seasonNumber)
		if err != nil {
			logger.Warn("tmdb GetSeason failed", "tv_id", tvID, "season", c.seasonNumber, "err", err)
			return
		}
		c.tmdbSeason = season
	})
	if c.tmdbSeason == nil {
		return nil
	}
	for i := range c.tmdbSeason.Episodes {
		if c.tmdbSeason.Episodes[i].EpisodeNumber == epNum {
			return c.tmdbSeason.Episodes[i].ToMeta()
		}
	}
	return nil
}

type tvScanState struct {
	mu      sync.RWMutex
	series  map[string]*tvSeriesContext
	seasons map[string]*tvSeasonContext

	seriesSF singleflight.Group
	seasonSF singleflight.Group
}

func newTVScanState() *tvScanState {
	return &tvScanState{
		series:  make(map[string]*tvSeriesContext),
		seasons: make(map[string]*tvSeasonContext),
	}
}

func (s *Scanner) processEpisode(
	ctx context.Context,
	lib db.Library,
	dv discoveredVideo,
	dl *dirListing,
	dirMap map[string]*dirListing,
	tvState *tvScanState,
) ([]string, error) {
	videoObj := dv.obj
	relPath := relativeVFSPath(dv.rootPath, videoObj.Path)
	parsed := metadata.ParseEpisodePath(relPath)
	seriesDir, seasonDir := resolveTVDirs(dv.rootPath, videoObj.Path)
	videoSidecars := dl.sidecars.Videos[videoObj.Name]

	epNFOObj, hasEpNFO := resolveEpisodeNFO(dl, videoSidecars)
	epNFOHash := ""
	if hasEpNFO {
		epNFOHash = epNFOObj.Fingerprint()
	}

	// Ensure Series first (deduplicated across concurrent episode workers).
	seriesKey := seriesDir
	if seriesKey == "" {
		seriesKey = strings.ToLower(firstNonEmpty(parsed.SeriesName, fileStem(videoObj.Name)))
	}
	seriesID := db.DeterministicID("series", lib.ID+"\x00"+seriesKey)
	seriesCtx, err := s.ensureSeries(ctx, lib, seriesID, seriesDir, parsed, dirMap[seriesDir], tvState)
	if err != nil {
		return nil, fmt.Errorf("ensure series: %w", err)
	}

	// Determine season/episode numbers from parsed path (overridden by episode NFO if present).
	seasonNum := parsed.SeasonNumber
	episodeNum := parsed.EpisodeNumber
	if !parsed.Matched {
		if seasonDir != "" {
			if sn, ok := parseSeasonDirName(path.Base(seasonDir)); ok {
				seasonNum = sn
			} else {
				seasonNum = 1
			}
		} else {
			seasonNum = 1
		}
	}

	var preParsedEpNFO *metadata.NFOData
	var epNFOParsed bool
	parseEpNFOOnce := func() *metadata.NFOData {
		if epNFOParsed {
			return preParsedEpNFO
		}
		epNFOParsed = true
		if hasEpNFO {
			if parsedNFO, err := s.readAndParseNFO(ctx, epNFOObj.Path); err != nil {
				s.logger.Warn("failed to parse episode NFO", "path", epNFOObj.Path, "err", err)
			} else {
				preParsedEpNFO = parsedNFO
			}
		}
		return preParsedEpNFO
	}

	// Check existing media file for incremental skip before reading episode NFO if unchanged.
	episodeID := db.DeterministicID("episode", lib.ID+"\x00"+videoObj.Path)
	fp := videoObj.Fingerprint()
	existingMF, mfErr := s.store.GetMediaFileByPath(ctx, videoObj.Path)
	isUpdate := mfErr == nil
	if mfErr != nil && !errors.Is(mfErr, db.ErrNotFound) {
		return nil, fmt.Errorf("lookup episode media file: %w", mfErr)
	}
	if isUpdate {
		episodeID = existingMF.ItemID
	}

	var existingEp *db.Item
	if isUpdate {
		if it, err := s.store.GetItem(ctx, episodeID); err == nil {
			existingEp = it
		} else if !errors.Is(err, db.ErrNotFound) {
			return nil, fmt.Errorf("get existing episode: %w", err)
		}
	}

	// If episode is new or NFO changed, parse episode NFO now so NFO season/episode numbers apply.
	if existingEp == nil || existingEp.NFOHash != epNFOHash || existingMF == nil || existingMF.Fingerprint != fp {
		if nfo := parseEpNFOOnce(); nfo != nil {
			if nfo.HasSeason {
				seasonNum = nfo.Season
			}
			if nfo.HasEpisode {
				episodeNum = nfo.Episode
			}
		}
	} else {
		seasonNum = existingEp.SeasonNumber
		episodeNum = existingEp.EpisodeNumber
	}

	// Ensure Season (deduplicated across concurrent workers).
	seasonID := db.DeterministicID("season", fmt.Sprintf("%s\x00%d", seriesID, seasonNum))
	seasonCtx, err := s.ensureSeason(ctx, lib, seriesCtx, seasonID, seasonNum, seriesDir, seasonDir, dirMap[seriesDir], dirMap[seasonDir], tvState)
	if err != nil {
		return nil, fmt.Errorf("ensure season: %w", err)
	}

	var changedIDs []string
	if seriesCtx.changed {
		changedIDs = append(changedIDs, seriesCtx.id)
	}
	if seasonCtx.changed {
		changedIDs = append(changedIDs, seasonCtx.id)
	}

	localEpImgs := collectEpisodeLocalImages(dl, videoSidecars)

	// Incremental skip path: video fingerprint unchanged -> zero re-probes!
	if isUpdate && existingMF.Fingerprint == fp && existingEp != nil {
		changed := false

		desiredSubs := buildDBSubtitles(episodeID, nextSubtitleStreamIndex(existingMF.Streams), dl, videoSidecars)
		subChanged, err := s.syncSubtitlesIfChanged(ctx, episodeID, desiredSubs)
		if err != nil {
			return nil, fmt.Errorf("sync episode subtitles: %w", err)
		}
		if subChanged {
			changed = true
		}

		if existingEp.NFOHash != epNFOHash {
			if err := s.refreshEpisodeMetadata(ctx, lib, dv, seriesCtx, seasonCtx, episodeID, seasonNum, episodeNum, existingEp.RuntimeTicks, parseEpNFOOnce(), epNFOHash, localEpImgs); err != nil {
				return nil, err
			}
			changed = true
		} else {
			imgChanged, err := s.syncLocalOnlyImages(ctx, episodeID, localEpImgs)
			if err != nil {
				s.logger.Warn("sync local episode images failed", "path", videoObj.Path, "err", err)
			}
			if imgChanged {
				changed = true
			}
		}

		if changed {
			s.incUpdated()
			changedIDs = append(changedIDs, episodeID)
			return changedIDs, nil
		}
		s.incSkipped()
		return changedIDs, nil
	}

	// Probe container metadata via mediastub/core + ffprobe.
	probeRes, err := s.probeVideo(ctx, videoObj)
	if err != nil {
		return nil, fmt.Errorf("probe episode video: %w", err)
	}

	if err := s.refreshEpisodeMetadata(ctx, lib, dv, seriesCtx, seasonCtx, episodeID, seasonNum, episodeNum, probeRes.RuntimeTicks, parseEpNFOOnce(), epNFOHash, localEpImgs); err != nil {
		return nil, err
	}

	container := probeRes.Container
	if container == "" {
		container = metadata.VideoContainer(videoObj.Name)
	}
	if err := s.store.UpsertMediaFile(ctx, db.MediaFile{
		ItemID:      episodeID,
		VFSPath:     videoObj.Path,
		Fingerprint: fp,
		Size:        videoObj.Size,
		ModTime:     videoObj.ModTime,
		ETag:        videoObj.ETag,
		Container:   container,
		Bitrate:     probeRes.Bitrate,
		Streams:     probeRes.Streams,
		Chapters:    probeRes.Chapters,
	}); err != nil {
		return nil, fmt.Errorf("upsert episode media file: %w", err)
	}

	desiredSubs := buildDBSubtitles(episodeID, nextSubtitleStreamIndex(probeRes.Streams), dl, videoSidecars)
	if err := s.store.ReplaceSubtitles(ctx, episodeID, desiredSubs); err != nil {
		return nil, fmt.Errorf("replace episode subtitles: %w", err)
	}

	if isUpdate {
		s.incUpdated()
	} else {
		s.incAdded()
	}
	changedIDs = append(changedIDs, episodeID)
	return changedIDs, nil
}

func (s *Scanner) ensureSeries(
	ctx context.Context,
	lib db.Library,
	seriesID string,
	seriesDir string,
	parsed metadata.ParsedEpisode,
	seriesDL *dirListing,
	tvState *tvScanState,
) (*tvSeriesContext, error) {
	tvState.mu.RLock()
	cached, ok := tvState.series[seriesID]
	tvState.mu.RUnlock()
	if ok {
		return cached, nil
	}

	val, err, _ := tvState.seriesSF.Do(seriesID, func() (any, error) {
		tvState.mu.RLock()
		if cached, ok := tvState.series[seriesID]; ok {
			tvState.mu.RUnlock()
			return cached, nil
		}
		tvState.mu.RUnlock()

		var nfoObj vfs.Obj
		var hasNFO bool
		var localImgs []localImageCandidate
		if seriesDL != nil {
			if seriesDL.sidecars.TVShowNFO != "" {
				if obj, ok := seriesDL.byName[seriesDL.sidecars.TVShowNFO]; ok {
					nfoObj = obj
					hasNFO = true
				}
			}
			localImgs = collectDirImages(seriesDL, seriesDL.sidecars.DirImages)
		}
		nfoHash := ""
		if hasNFO {
			nfoHash = nfoObj.Fingerprint()
		}

		// Incremental skip for existing Series when tvshow.nfo is unchanged.
		existing, err := s.store.GetItem(ctx, seriesID)
		if err == nil && existing.NFOHash == nfoHash {
			imgChanged, imgErr := s.syncLocalOnlyImages(ctx, seriesID, localImgs)
			if imgErr != nil {
				s.logger.Warn("sync local series images failed", "series_id", seriesID, "err", imgErr)
			}
			sc := &tvSeriesContext{
				id:      seriesID,
				tmdbID:  existing.TMDBID,
				name:    existing.Name,
				changed: imgChanged,
			}
			tvState.mu.Lock()
			tvState.series[seriesID] = sc
			tvState.mu.Unlock()
			return sc, nil
		}
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, fmt.Errorf("get existing series %s: %w", seriesID, err)
		}

		var nfoData *metadata.NFOData
		if hasNFO {
			if parsedNFO, err := s.readAndParseNFO(ctx, nfoObj.Path); err != nil {
				s.logger.Warn("failed to parse tvshow NFO", "path", nfoObj.Path, "err", err)
			} else {
				nfoData = parsedNFO
			}
		}

		var tmdbMeta *metadata.TMDBMeta
		if s.needsSeriesTMDB(nfoData, localImgs) {
			tmdbMeta = s.fetchSeriesTMDB(ctx, nfoData, parsed)
		}

		merged := metadata.MergeMetadata(nfoData, tmdbMeta)

		fallbackName := parsed.SeriesName
		if fallbackName == "" && seriesDir != "" {
			fallbackName = path.Base(seriesDir)
		}
		name := firstNonEmpty(merged.Title, fallbackName, "Unknown Series")
		sortName := firstNonEmpty(merged.SortTitle, name)
		year := firstNonZero(merged.Year, parsed.SeriesYear)
		tmdbID := firstNonEmpty(merged.TMDBID, parsed.SeriesTMDBID)
		imdbID := firstNonEmpty(merged.IMDBID, parsed.SeriesIMDBID)

		if err := s.store.UpsertItem(ctx, db.Item{
			ID:              seriesID,
			LibraryID:       lib.ID,
			ParentID:        lib.ID,
			Type:            "Series",
			Name:            name,
			OriginalTitle:   merged.OriginalTitle,
			SortName:        sortName,
			Overview:        merged.Overview,
			Year:            year,
			PremiereDate:    merged.PremiereDate,
			CommunityRating: merged.CommunityRating,
			OfficialRating:  merged.OfficialRating,
			TMDBID:          tmdbID,
			IMDBID:          imdbID,
			NFOHash:         nfoHash,
			VFSDir:          seriesDir,
		}); err != nil {
			return nil, fmt.Errorf("upsert series item: %w", err)
		}

		if err := s.store.ReplaceItemGenres(ctx, seriesID, merged.Genres); err != nil {
			return nil, fmt.Errorf("replace series genres: %w", err)
		}
		if err := s.store.ReplaceItemPeople(ctx, seriesID, toDBPeople(merged.People)); err != nil {
			return nil, fmt.Errorf("replace series people: %w", err)
		}

		tmdbImgs := buildTMDBImageCandidates(merged.Artwork, false)
		if _, err := s.syncItemImages(ctx, seriesID, localImgs, tmdbImgs); err != nil {
			s.logger.Warn("sync series images failed", "series_id", seriesID, "err", err)
		}

		sc := &tvSeriesContext{
			id:      seriesID,
			tmdbID:  tmdbID,
			name:    name,
			changed: true,
		}
		tvState.mu.Lock()
		tvState.series[seriesID] = sc
		tvState.mu.Unlock()
		return sc, nil
	})
	if err != nil {
		return nil, err
	}
	return val.(*tvSeriesContext), nil
}

func (s *Scanner) ensureSeason(
	ctx context.Context,
	lib db.Library,
	seriesCtx *tvSeriesContext,
	seasonID string,
	seasonNum int,
	seriesDir string,
	seasonDir string,
	seriesDL *dirListing,
	seasonDL *dirListing,
	tvState *tvScanState,
) (*tvSeasonContext, error) {
	tvState.mu.RLock()
	cached, ok := tvState.seasons[seasonID]
	tvState.mu.RUnlock()
	if ok {
		return cached, nil
	}

	val, err, _ := tvState.seasonSF.Do(seasonID, func() (any, error) {
		tvState.mu.RLock()
		if cached, ok := tvState.seasons[seasonID]; ok {
			tvState.mu.RUnlock()
			return cached, nil
		}
		tvState.mu.RUnlock()

		var nfoObj vfs.Obj
		var hasNFO bool
		if seasonDL != nil && seasonDL.sidecars.SeasonNFO != "" {
			if obj, ok := seasonDL.byName[seasonDL.sidecars.SeasonNFO]; ok {
				nfoObj = obj
				hasNFO = true
			}
		}
		nfoHash := ""
		if hasNFO {
			nfoHash = nfoObj.Fingerprint()
		}

		localImgs := collectSeasonLocalImages(seasonNum, seriesDL, seasonDL)

		// Incremental skip for existing Season when season.nfo is unchanged.
		existing, err := s.store.GetItem(ctx, seasonID)
		if err == nil && existing.NFOHash == nfoHash {
			imgChanged, imgErr := s.syncLocalOnlyImages(ctx, seasonID, localImgs)
			if imgErr != nil {
				s.logger.Warn("sync local season images failed", "season_id", seasonID, "err", imgErr)
			}
			sc := &tvSeasonContext{
				id:           seasonID,
				seasonNumber: seasonNum,
				seriesTMDBID: seriesCtx.tmdbID,
				changed:      imgChanged,
			}
			tvState.mu.Lock()
			tvState.seasons[seasonID] = sc
			tvState.mu.Unlock()
			return sc, nil
		}
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, fmt.Errorf("get existing season %s: %w", seasonID, err)
		}

		var nfoData *metadata.NFOData
		if hasNFO {
			if parsedNFO, err := s.readAndParseNFO(ctx, nfoObj.Path); err != nil {
				s.logger.Warn("failed to parse season NFO", "path", nfoObj.Path, "err", err)
			} else {
				nfoData = parsedNFO
			}
		}

		sc := &tvSeasonContext{
			id:           seasonID,
			seasonNumber: seasonNum,
			seriesTMDBID: seriesCtx.tmdbID,
			changed:      true,
		}

		var tmdbMeta *metadata.TMDBMeta
		if s.needsSeasonTMDB(nfoData, localImgs) && seriesCtx.tmdbID != "" {
			if tvID, convErr := strconv.Atoi(strings.TrimSpace(seriesCtx.tmdbID)); convErr == nil && tvID > 0 {
				sc.tmdbOnce.Do(func() {
					ts, err := s.tmdb.GetSeason(ctx, tvID, seasonNum)
					if err != nil {
						s.logger.Warn("tmdb GetSeason failed", "tv_id", tvID, "season", seasonNum, "err", err)
						return
					}
					sc.tmdbSeason = ts
				})
				if sc.tmdbSeason != nil {
					tmdbMeta = sc.tmdbSeason.ToMeta()
				}
			}
		}

		merged := metadata.MergeMetadata(nfoData, tmdbMeta)

		defaultName := fmt.Sprintf("Season %d", seasonNum)
		if seasonNum == 0 {
			defaultName = "Specials"
		}
		name := firstNonEmpty(merged.Title, defaultName)
		sortName := firstNonEmpty(merged.SortTitle, fmt.Sprintf("Season %04d", seasonNum))

		if err := s.store.UpsertItem(ctx, db.Item{
			ID:           seasonID,
			LibraryID:    lib.ID,
			ParentID:     seriesCtx.id,
			SeriesID:     seriesCtx.id,
			Type:         "Season",
			Name:         name,
			SortName:     sortName,
			Overview:     merged.Overview,
			Year:         merged.Year,
			PremiereDate: merged.PremiereDate,
			SeasonNumber: seasonNum,
			TMDBID:       merged.TMDBID,
			NFOHash:      nfoHash,
			VFSDir:       firstNonEmpty(seasonDir, seriesDir),
		}); err != nil {
			return nil, fmt.Errorf("upsert season item: %w", err)
		}

		tmdbImgs := buildTMDBImageCandidates(merged.Artwork, false)
		if _, err := s.syncItemImages(ctx, seasonID, localImgs, tmdbImgs); err != nil {
			s.logger.Warn("sync season images failed", "season_id", seasonID, "err", err)
		}

		tvState.mu.Lock()
		tvState.seasons[seasonID] = sc
		tvState.mu.Unlock()
		return sc, nil
	})
	if err != nil {
		return nil, err
	}
	return val.(*tvSeasonContext), nil
}

func (s *Scanner) refreshEpisodeMetadata(
	ctx context.Context,
	lib db.Library,
	dv discoveredVideo,
	seriesCtx *tvSeriesContext,
	seasonCtx *tvSeasonContext,
	episodeID string,
	seasonNum int,
	episodeNum int,
	runtimeTicks int64,
	nfoData *metadata.NFOData,
	nfoHash string,
	localImgs []localImageCandidate,
) error {
	var tmdbMeta *metadata.TMDBMeta
	if s.needsEpisodeTMDB(nfoData, localImgs) {
		tmdbMeta = seasonCtx.getTMDBEpisode(ctx, s.tmdb, s.logger, episodeNum)
	}

	merged := metadata.MergeMetadata(nfoData, tmdbMeta)

	defaultName := fileStem(dv.obj.Name)
	if episodeNum > 0 {
		defaultName = fmt.Sprintf("Episode %d", episodeNum)
	}
	name := firstNonEmpty(merged.Title, defaultName)
	sortName := firstNonEmpty(merged.SortTitle, fmt.Sprintf("S%04dE%04d %s", seasonNum, episodeNum, name))

	if err := s.store.UpsertItem(ctx, db.Item{
		ID:              episodeID,
		LibraryID:       lib.ID,
		ParentID:        seasonCtx.id,
		SeriesID:        seriesCtx.id,
		SeasonID:        seasonCtx.id,
		Type:            "Episode",
		Name:            name,
		OriginalTitle:   merged.OriginalTitle,
		SortName:        sortName,
		Overview:        merged.Overview,
		Year:            merged.Year,
		PremiereDate:    merged.PremiereDate,
		SeasonNumber:    seasonNum,
		EpisodeNumber:   episodeNum,
		CommunityRating: merged.CommunityRating,
		OfficialRating:  merged.OfficialRating,
		TMDBID:          merged.TMDBID,
		IMDBID:          merged.IMDBID,
		NFOHash:         nfoHash,
		RuntimeTicks:    runtimeTicks,
		VFSDir:          dv.dirPath,
	}); err != nil {
		return fmt.Errorf("upsert episode item: %w", err)
	}

	if len(merged.Genres) > 0 {
		if err := s.store.ReplaceItemGenres(ctx, episodeID, merged.Genres); err != nil {
			return fmt.Errorf("replace episode genres: %w", err)
		}
	}
	if err := s.store.ReplaceItemPeople(ctx, episodeID, toDBPeople(merged.People)); err != nil {
		return fmt.Errorf("replace episode people: %w", err)
	}

	tmdbImgs := buildTMDBImageCandidates(merged.Artwork, true)
	if _, err := s.syncItemImages(ctx, episodeID, localImgs, tmdbImgs); err != nil {
		s.logger.Warn("sync episode images failed", "episode_id", episodeID, "err", err)
	}
	return nil
}

func (s *Scanner) needsSeriesTMDB(nfo *metadata.NFOData, localImgs []localImageCandidate) bool {
	if s.tmdb == nil || !s.tmdb.Enabled() {
		return false
	}
	if nfo == nil {
		return true
	}
	if nfo.Title == "" || nfo.Overview == "" || nfo.Year == 0 || nfo.PremiereDate == "" ||
		len(nfo.Genres) == 0 || len(nfo.Actors) == 0 || nfo.TMDBID == "" {
		return true
	}
	for _, a := range nfo.Actors {
		if a.Thumb == "" || a.TMDBID == "" {
			return true
		}
	}
	if !hasLocalImageType(localImgs, "Primary") || !hasLocalImageType(localImgs, "Backdrop") {
		return true
	}
	return false
}

func (s *Scanner) needsSeasonTMDB(nfo *metadata.NFOData, localImgs []localImageCandidate) bool {
	if s.tmdb == nil || !s.tmdb.Enabled() {
		return false
	}
	if nfo == nil {
		return true
	}
	if nfo.Title == "" || nfo.Overview == "" || !hasLocalImageType(localImgs, "Primary") {
		return true
	}
	return false
}

func (s *Scanner) needsEpisodeTMDB(nfo *metadata.NFOData, localImgs []localImageCandidate) bool {
	if s.tmdb == nil || !s.tmdb.Enabled() {
		return false
	}
	if nfo == nil {
		return true
	}
	if nfo.Title == "" || nfo.Overview == "" || nfo.PremiereDate == "" || !hasLocalImageType(localImgs, "Primary") {
		return true
	}
	return false
}

func (s *Scanner) fetchSeriesTMDB(ctx context.Context, nfo *metadata.NFOData, parsed metadata.ParsedEpisode) *metadata.TMDBMeta {
	var nfoTMDB, nfoTitle string
	var nfoYear int
	if nfo != nil {
		nfoTMDB = nfo.TMDBID
		nfoTitle = nfo.Title
		nfoYear = nfo.Year
	}

	tmdbIDStr := firstNonEmpty(nfoTMDB, parsed.SeriesTMDBID)
	if id, err := strconv.Atoi(strings.TrimSpace(tmdbIDStr)); err == nil && id > 0 {
		tv, err := s.tmdb.GetTV(ctx, id)
		if err != nil {
			s.logger.Warn("tmdb GetTV failed", "tmdb_id", id, "err", err)
			return nil
		}
		return tv.ToMeta()
	}

	title := firstNonEmpty(nfoTitle, parsed.SeriesName)
	year := firstNonZero(nfoYear, parsed.SeriesYear)
	if title == "" {
		return nil
	}

	results, err := s.tmdb.SearchTV(ctx, title, year)
	if err != nil {
		s.logger.Warn("tmdb SearchTV failed", "title", title, "year", year, "err", err)
		return nil
	}
	if len(results) == 0 && year > 0 {
		results, err = s.tmdb.SearchTV(ctx, title, 0)
		if err != nil {
			s.logger.Warn("tmdb SearchTV fallback failed", "title", title, "err", err)
			return nil
		}
	}
	best, ok := pickBestSearchResult(results, year)
	if !ok {
		return nil
	}
	tv, err := s.tmdb.GetTV(ctx, best.ID)
	if err != nil {
		s.logger.Warn("tmdb GetTV after search failed", "tmdb_id", best.ID, "err", err)
		return nil
	}
	return tv.ToMeta()
}

// ---------------------------------------------------------------------------
// Probing & VFS Read Helpers
// ---------------------------------------------------------------------------

func (s *Scanner) probeVideo(ctx context.Context, obj vfs.Obj) (*probe.ProbeResult, error) {
	link, err := s.vfs.Link(ctx, obj.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve vfs link %s: %w", obj.Path, err)
	}
	ext := path.Ext(obj.Name)

	if link.LocalPath != "" {
		f, err := os.Open(link.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("open local file %s: %w", link.LocalPath, err)
		}
		defer f.Close()

		src, err := probe.NewFileSource(f)
		if err != nil {
			return nil, fmt.Errorf("create file source %s: %w", link.LocalPath, err)
		}
		s.probeCount.Add(1)
		return probe.ProbeMedia(ctx, s.ffprobePath(), src, ext)
	}

	if link.URL != "" {
		size := link.Size
		if size <= 0 {
			size = obj.Size
		}
		src, err := probe.NewHTTPRangeSource(ctx, s.httpClient, link.URL, size, link.Headers)
		if err != nil {
			return nil, fmt.Errorf("create http range source %s: %w", obj.Path, err)
		}
		s.probeCount.Add(1)
		return probe.ProbeMedia(ctx, s.ffprobePath(), src, ext)
	}

	return nil, fmt.Errorf("vfs link for %s has neither local path nor URL", obj.Path)
}

func (s *Scanner) readVFSBytes(ctx context.Context, vfsPath string, maxBytes int64) ([]byte, error) {
	link, err := s.vfs.Link(ctx, vfsPath)
	if err != nil {
		return nil, err
	}
	rc, err := vfs.OpenRange(ctx, link, 0, -1)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("vfs file %s exceeds size limit (%d bytes)", vfsPath, maxBytes)
	}
	return data, nil
}

func (s *Scanner) readAndParseNFO(ctx context.Context, vfsPath string) (*metadata.NFOData, error) {
	raw, err := s.readVFSBytes(ctx, vfsPath, maxNFOBytes)
	if err != nil {
		return nil, err
	}
	return metadata.ParseNFO(raw)
}

func (s *Scanner) fetchVFSImage(ctx context.Context, vfsPath string) ([]byte, error) {
	return s.readVFSBytes(ctx, vfsPath, maxVFSImageBytes)
}

// ---------------------------------------------------------------------------
// Sidecars, Subtitles, and Images
// ---------------------------------------------------------------------------

type localImageCandidate struct {
	imageType  string
	imageIndex int
	obj        vfs.Obj
}

type tmdbImageCandidate struct {
	imageType  string
	imageIndex int
	sourceRef  string
}

func resolveMovieNFO(dl *dirListing, vs *metadata.VideoSidecars) (vfs.Obj, bool) {
	if dl == nil {
		return vfs.Obj{}, false
	}
	if vs != nil && vs.NFO != "" {
		if obj, ok := dl.byName[vs.NFO]; ok {
			return obj, true
		}
	}
	if dl.sidecars.MovieNFO != "" {
		if obj, ok := dl.byName[dl.sidecars.MovieNFO]; ok {
			return obj, true
		}
	}
	return vfs.Obj{}, false
}

func resolveEpisodeNFO(dl *dirListing, vs *metadata.VideoSidecars) (vfs.Obj, bool) {
	if dl == nil || vs == nil || vs.NFO == "" {
		return vfs.Obj{}, false
	}
	obj, ok := dl.byName[vs.NFO]
	return obj, ok
}

func collectMovieLocalImages(rootPath, dirPath string, dl *dirListing, vs *metadata.VideoSidecars) []localImageCandidate {
	if dl == nil {
		return nil
	}
	type slotKey struct {
		typ string
		idx int
	}
	claimed := make(map[slotKey]bool)
	var out []localImageCandidate

	add := func(img metadata.MatchedImage) {
		obj, ok := dl.byName[img.FileName]
		if !ok {
			return
		}
		k := slotKey{typ: strings.ToLower(img.ImageType), idx: img.ImageIndex}
		if claimed[k] {
			return
		}
		claimed[k] = true
		out = append(out, localImageCandidate{
			imageType:  img.ImageType,
			imageIndex: img.ImageIndex,
			obj:        obj,
		})
	}

	// Per-video sidecar images take priority over directory-level images.
	if vs != nil {
		for _, img := range vs.Images {
			add(img)
		}
	}
	// Include directory-level images when in a dedicated movie folder or single-movie directory.
	if dirPath != rootPath || len(dl.videos) <= 1 {
		for _, img := range dl.sidecars.DirImages {
			add(img)
		}
	}
	return out
}

func collectDirImages(dl *dirListing, imgs []metadata.MatchedImage) []localImageCandidate {
	if dl == nil {
		return nil
	}
	type slotKey struct {
		typ string
		idx int
	}
	claimed := make(map[slotKey]bool)
	var out []localImageCandidate
	for _, img := range imgs {
		obj, ok := dl.byName[img.FileName]
		if !ok {
			continue
		}
		k := slotKey{typ: strings.ToLower(img.ImageType), idx: img.ImageIndex}
		if claimed[k] {
			continue
		}
		claimed[k] = true
		out = append(out, localImageCandidate{
			imageType:  img.ImageType,
			imageIndex: img.ImageIndex,
			obj:        obj,
		})
	}
	return out
}

func collectSeasonLocalImages(seasonNum int, seriesDL, seasonDL *dirListing) []localImageCandidate {
	type slotKey struct {
		typ string
		idx int
	}
	claimed := make(map[slotKey]bool)
	var out []localImageCandidate

	addFrom := func(dl *dirListing, imgs []metadata.MatchedImage) {
		if dl == nil {
			return
		}
		for _, img := range imgs {
			obj, ok := dl.byName[img.FileName]
			if !ok {
				continue
			}
			k := slotKey{typ: strings.ToLower(img.ImageType), idx: img.ImageIndex}
			if claimed[k] {
				continue
			}
			claimed[k] = true
			out = append(out, localImageCandidate{
				imageType:  img.ImageType,
				imageIndex: img.ImageIndex,
				obj:        obj,
			})
		}
	}

	// Season directory artwork takes precedence over series-root seasonXX-* files.
	if seasonDL != nil {
		addFrom(seasonDL, seasonDL.sidecars.DirImages)
	}
	if seriesDL != nil {
		addFrom(seriesDL, seriesDL.sidecars.SeasonImages[seasonNum])
	}
	return out
}

func collectEpisodeLocalImages(dl *dirListing, vs *metadata.VideoSidecars) []localImageCandidate {
	if dl == nil || vs == nil {
		return nil
	}
	type slotKey struct {
		typ string
		idx int
	}
	claimed := make(map[slotKey]bool)
	var out []localImageCandidate

	for _, img := range vs.Images {
		obj, ok := dl.byName[img.FileName]
		if !ok {
			continue
		}
		// Jellyfin renders Episode thumbnails/stills under Primary image type.
		imgType := img.ImageType
		if strings.EqualFold(imgType, "Thumb") {
			imgType = "Primary"
		}
		k := slotKey{typ: strings.ToLower(imgType), idx: img.ImageIndex}
		if claimed[k] {
			continue
		}
		claimed[k] = true
		out = append(out, localImageCandidate{
			imageType:  imgType,
			imageIndex: img.ImageIndex,
			obj:        obj,
		})
	}
	return out
}

func buildTMDBImageCandidates(art metadata.ArtworkMeta, isEpisode bool) []tmdbImageCandidate {
	var out []tmdbImageCandidate
	if isEpisode {
		if art.StillPath != "" {
			out = append(out, tmdbImageCandidate{imageType: "Primary", imageIndex: 0, sourceRef: art.StillPath})
		}
		return out
	}
	if art.PosterPath != "" {
		out = append(out, tmdbImageCandidate{imageType: "Primary", imageIndex: 0, sourceRef: art.PosterPath})
	}
	if art.BackdropPath != "" {
		out = append(out, tmdbImageCandidate{imageType: "Backdrop", imageIndex: 0, sourceRef: art.BackdropPath})
	}
	if art.LogoPath != "" {
		out = append(out, tmdbImageCandidate{imageType: "Logo", imageIndex: 0, sourceRef: art.LogoPath})
	}
	return out
}

func hasLocalImageType(imgs []localImageCandidate, imageType string) bool {
	for _, img := range imgs {
		if strings.EqualFold(img.imageType, imageType) && img.imageIndex == 0 {
			return true
		}
	}
	return false
}

func (s *Scanner) syncLocalOnlyImages(ctx context.Context, itemID string, localImgs []localImageCandidate) (bool, error) {
	if len(localImgs) == 0 {
		return false, nil
	}
	return s.syncItemImages(ctx, itemID, localImgs, nil)
}

func (s *Scanner) syncItemImages(
	ctx context.Context,
	itemID string,
	localImgs []localImageCandidate,
	tmdbImgs []tmdbImageCandidate,
) (bool, error) {
	type slotKey struct {
		typ string
		idx int
	}

	existingList, err := s.store.ListImages(ctx, itemID)
	if err != nil {
		return false, fmt.Errorf("list existing images: %w", err)
	}
	existingMap := make(map[slotKey]db.Image, len(existingList))
	for _, ex := range existingList {
		existingMap[slotKey{typ: strings.ToLower(ex.ImageType), idx: ex.ImageIndex}] = ex
	}

	claimed := make(map[slotKey]bool)
	desired := make([]db.Image, 0, len(localImgs)+len(tmdbImgs))

	// Register local VFS sidecar images first.
	for _, loc := range localImgs {
		k := slotKey{typ: strings.ToLower(loc.imageType), idx: loc.imageIndex}
		if claimed[k] {
			continue
		}
		claimed[k] = true
		tag := shortHexTag(loc.obj.Fingerprint())
		desired = append(desired, db.Image{
			ItemID:     itemID,
			ImageType:  loc.imageType,
			ImageIndex: loc.imageIndex,
			Tag:        tag,
			SourceType: "vfs",
			SourceRef:  loc.obj.Path,
		})
	}

	// Fill missing slots from TMDB artwork.
	for _, rem := range tmdbImgs {
		k := slotKey{typ: strings.ToLower(rem.imageType), idx: rem.imageIndex}
		if claimed[k] {
			continue
		}
		claimed[k] = true
		tag := db.DeterministicID("imagetag", "tmdb:"+rem.sourceRef)[:16]
		desired = append(desired, db.Image{
			ItemID:     itemID,
			ImageType:  rem.imageType,
			ImageIndex: rem.imageIndex,
			Tag:        tag,
			SourceType: "tmdb",
			SourceRef:  rem.sourceRef,
		})
	}

	changed := false
	for _, img := range desired {
		k := slotKey{typ: strings.ToLower(img.ImageType), idx: img.ImageIndex}
		if ex, ok := existingMap[k]; ok &&
			ex.SourceType == img.SourceType &&
			ex.SourceRef == img.SourceRef &&
			ex.Tag == img.Tag {
			continue
		}

		// Best-effort local caching & dimension extraction.
		if s.images != nil {
			localPath, cacheErr := s.images.EnsureLocal(ctx, img, s.fetchVFSImage)
			if cacheErr == nil {
				img.LocalPath = localPath
				if w, h, dimErr := metadata.ImageDimensions(localPath); dimErr == nil {
					img.Width = w
					img.Height = h
				}
			} else {
				s.logger.Debug("deferred image cache fetch", "item_id", itemID, "type", img.ImageType, "source", img.SourceType, "ref", img.SourceRef, "err", cacheErr)
			}
		}

		if err := s.store.UpsertImage(ctx, img); err != nil {
			return changed, fmt.Errorf("upsert image %s/%d: %w", img.ImageType, img.ImageIndex, err)
		}
		changed = true
	}
	return changed, nil
}

func nextSubtitleStreamIndex(streams []db.MediaStreamInfo) int {
	next := 0
	for _, st := range streams {
		if st.Index >= next {
			next = st.Index + 1
		}
	}
	return next
}

func buildDBSubtitles(itemID string, startIndex int, dl *dirListing, vs *metadata.VideoSidecars) []db.Subtitle {
	if dl == nil || vs == nil || len(vs.Subtitles) == 0 {
		return nil
	}
	subs := make([]db.Subtitle, 0, len(vs.Subtitles))
	for i, ms := range vs.Subtitles {
		subObj, ok := dl.byName[ms.FileName]
		if !ok {
			continue
		}
		title := ms.Title
		if title == "" {
			if ms.Language != "" {
				title = strings.ToUpper(ms.Language)
			} else {
				title = strings.ToUpper(ms.Format)
			}
		}
		subs = append(subs, db.Subtitle{
			ItemID:      itemID,
			StreamIndex: startIndex + i,
			VFSPath:     subObj.Path,
			Format:      ms.Format,
			Language:    ms.Language,
			Title:       title,
			IsDefault:   ms.IsDefault,
			IsForced:    ms.IsForced,
			Fingerprint: subObj.Fingerprint(),
		})
	}
	return subs
}

func (s *Scanner) syncSubtitlesIfChanged(ctx context.Context, itemID string, desired []db.Subtitle) (bool, error) {
	existing, err := s.store.ListSubtitles(ctx, itemID)
	if err != nil {
		return false, err
	}
	if subtitlesEqual(existing, desired) {
		return false, nil
	}
	if err := s.store.ReplaceSubtitles(ctx, itemID, desired); err != nil {
		return false, err
	}
	return true, nil
}

func subtitlesEqual(a, b []db.Subtitle) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].StreamIndex != b[i].StreamIndex ||
			a[i].VFSPath != b[i].VFSPath ||
			a[i].Format != b[i].Format ||
			a[i].Language != b[i].Language ||
			a[i].Title != b[i].Title ||
			a[i].IsDefault != b[i].IsDefault ||
			a[i].IsForced != b[i].IsForced ||
			a[i].Fingerprint != b[i].Fingerprint {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Path & Metadata Helpers
// ---------------------------------------------------------------------------

var (
	reSeasonDirName   = regexp.MustCompile(`(?i)^(?:season|series|s)[\s._\-]*(\d{1,3})$`)
	reCNSeasonDirName = regexp.MustCompile(`^第\s*(\d{1,3})\s*季$`)
	reSpecialsDirName = regexp.MustCompile(`(?i)^(?:specials?|sp|sps|ova|extras?)$`)
)

func parseSeasonDirName(dirName string) (int, bool) {
	d := strings.TrimSpace(dirName)
	if reSpecialsDirName.MatchString(d) {
		return 0, true
	}
	if m := reSeasonDirName.FindStringSubmatch(d); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n, true
		}
	}
	if m := reCNSeasonDirName.FindStringSubmatch(d); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n, true
		}
	}
	return 0, false
}

func resolveTVDirs(rootPath, videoPath string) (seriesDir, seasonDir string) {
	rel := relativeVFSPath(rootPath, videoPath)
	if rel == "" {
		return "", ""
	}
	segs := strings.Split(rel, "/")
	epDir := path.Dir(videoPath)

	switch {
	case len(segs) >= 3:
		if _, isSeason := parseSeasonDirName(segs[len(segs)-2]); isSeason {
			return path.Dir(epDir), epDir
		}
		return epDir, ""
	case len(segs) == 2:
		if _, isSeason := parseSeasonDirName(segs[0]); isSeason {
			return rootPath, epDir
		}
		return epDir, ""
	default:
		return "", ""
	}
}

func relativeVFSPath(rootPath, fullPath string) string {
	root := vfs.CleanPath(rootPath)
	full := vfs.CleanPath(fullPath)
	if root == "/" {
		return strings.TrimPrefix(full, "/")
	}
	if full == root {
		return ""
	}
	if strings.HasPrefix(full, root+"/") {
		return strings.TrimPrefix(full, root+"/")
	}
	return strings.TrimPrefix(full, "/")
}

func pickBestSearchResult(results []metadata.TMDBSearchResult, year int) (metadata.TMDBSearchResult, bool) {
	if len(results) == 0 {
		return metadata.TMDBSearchResult{}, false
	}
	if year > 0 {
		for _, r := range results {
			if r.Year() == year {
				return r, true
			}
		}
	}
	return results[0], true
}

func toDBPeople(meta []metadata.PersonMeta) []db.Person {
	out := make([]db.Person, 0, len(meta))
	for _, p := range meta {
		name := strings.TrimSpace(p.Name)
		if name == "" {
			continue
		}
		out = append(out, db.Person{
			Name:      name,
			Role:      p.Role,
			Type:      p.Type,
			TMDBID:    p.TMDBID,
			ImageURL:  p.ImagePath,
			SortOrder: p.SortOrder,
		})
	}
	return out
}

func fileStem(name string) string {
	base := path.Base(name)
	return strings.TrimSuffix(base, path.Ext(base))
}

func shortHexTag(fp string) string {
	if len(fp) >= 16 {
		return fp[:16]
	}
	return fp
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func firstNonZero(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func newRangeHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DisableCompression:    true,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   60 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("scanner: stopped after 10 redirects")
			}
			for _, prev := range via {
				if !sameOriginURL(prev.URL, req.URL) {
					req.Header.Del("Authorization")
					req.Header.Del("Cookie")
					req.Header.Del("Proxy-Authorization")
					break
				}
			}
			return nil
		},
	}
}

func sameOriginURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}
