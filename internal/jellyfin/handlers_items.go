package jellyfin

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/qbisi/finlist/internal/db"
)

func (s *Server) enrichItemDtos(ctx context.Context, userID string, items []db.Item, detailed bool) ([]BaseItemDto, error) {
	if len(items) == 0 {
		return []BaseItemDto{}, nil
	}

	itemIDs := make([]string, len(items))
	for i, it := range items {
		itemIDs[i] = it.ID
	}

	userDataMap, err := s.store.GetUserItemDataMap(ctx, userID, itemIDs)
	if err != nil {
		return nil, err
	}

	// Cache referenced Series and Season records to avoid duplicate lookups across episodes.
	seriesCache := make(map[string]*db.Item)
	seasonCache := make(map[string]*db.Item)
	seriesImgsCache := make(map[string][]db.Image)

	getSeries := func(seriesID string) (*db.Item, []db.Image) {
		if seriesID == "" {
			return nil, nil
		}
		if sr, ok := seriesCache[seriesID]; ok {
			return sr, seriesImgsCache[seriesID]
		}
		sr, err := s.store.GetItem(ctx, seriesID)
		if err != nil {
			seriesCache[seriesID] = nil
			return nil, nil
		}
		imgs, _ := s.store.ListImages(ctx, seriesID)
		seriesCache[seriesID] = sr
		seriesImgsCache[seriesID] = imgs
		return sr, imgs
	}

	getSeason := func(seasonID string) *db.Item {
		if seasonID == "" {
			return nil
		}
		if sn, ok := seasonCache[seasonID]; ok {
			return sn
		}
		sn, err := s.store.GetItem(ctx, seasonID)
		if err != nil {
			seasonCache[seasonID] = nil
			return nil
		}
		seasonCache[seasonID] = sn
		return sn
	}

	out := make([]BaseItemDto, 0, len(items))
	for _, it := range items {
		var ud *db.UserItemData
		if d, ok := userDataMap[it.ID]; ok {
			dCopy := d
			ud = &dCopy
		}

		dto, err := s.buildItemDto(ctx, userID, it, ud, detailed, getSeries, getSeason)
		if err != nil {
			return nil, err
		}
		out = append(out, dto)
	}
	return out, nil
}

func (s *Server) buildItemDto(
	ctx context.Context,
	userID string,
	it db.Item,
	ud *db.UserItemData,
	detailed bool,
	getSeries func(string) (*db.Item, []db.Image),
	getSeason func(string) *db.Item,
) (BaseItemDto, error) {
	id := db.NormalizeID(it.ID)
	isFolder := it.Type == "Series" || it.Type == "Season"
	isPlayable := it.Type == "Movie" || it.Type == "Episode"

	dto := BaseItemDto{
		Name:           it.Name,
		OriginalTitle:  it.OriginalTitle,
		ServerId:       s.serverID,
		Id:             id,
		Etag:           id,
		DateCreated:    formatJellyfinTime(it.DateCreated),
		SortName:       it.SortName,
		PremiereDate:   formatPremiereDate(it.PremiereDate),
		OfficialRating: it.OfficialRating,
		Overview:       it.Overview,
		RunTimeTicks:   it.RuntimeTicks,
		ProductionYear: it.Year,
		IsFolder:       isFolder,
		ParentId:       db.NormalizeID(it.ParentID),
		Type:           it.Type,
		LocationType:   "FileSystem",
		PlayAccess:     "Full",
		CanDelete:      false,
		CanDownload:    isPlayable,
	}

	if it.CommunityRating > 0 {
		cr := it.CommunityRating
		dto.CommunityRating = &cr
	}

	providerIDs := make(map[string]string)
	if it.TMDBID != "" {
		providerIDs["Tmdb"] = it.TMDBID
	}
	if it.IMDBID != "" {
		providerIDs["Imdb"] = it.IMDBID
	}
	if len(providerIDs) > 0 {
		dto.ProviderIds = providerIDs
	}

	// Images
	imgs, err := s.store.ListImages(ctx, id)
	if err == nil && len(imgs) > 0 {
		imageTags := make(map[string]string)
		var backdropTags []string
		blurHashes := make(map[string]map[string]string)
		for _, img := range imgs {
			if strings.EqualFold(img.ImageType, "Backdrop") {
				backdropTags = append(backdropTags, img.Tag)
			} else if _, exists := imageTags[img.ImageType]; !exists {
				imageTags[img.ImageType] = img.Tag
				if strings.EqualFold(img.ImageType, "Primary") && img.Width > 0 && img.Height > 0 {
					ar := float64(img.Width) / float64(img.Height)
					dto.PrimaryImageAspectRatio = &ar
				}
			}
			if img.BlurHash != "" {
				if blurHashes[img.ImageType] == nil {
					blurHashes[img.ImageType] = make(map[string]string)
				}
				blurHashes[img.ImageType][img.Tag] = img.BlurHash
			}
		}
		if len(imageTags) > 0 {
			dto.ImageTags = imageTags
		}
		if len(backdropTags) > 0 {
			dto.BackdropImageTags = backdropTags
		}
		if len(blurHashes) > 0 {
			dto.ImageBlurHashes = blurHashes
		}
	}

	// Genres
	genres, err := s.store.ListItemGenres(ctx, id)
	if err == nil && len(genres) > 0 {
		gNames := make([]string, 0, len(genres))
		gPairs := make([]NameGuidPair, 0, len(genres))
		for _, g := range genres {
			gNames = append(gNames, g.Name)
			gPairs = append(gPairs, NameGuidPair{Name: g.Name, Id: db.NormalizeID(g.ID)})
		}
		dto.Genres = gNames
		dto.GenreItems = gPairs
	}

	// People (on detailed view or Series/Movie)
	if detailed || it.Type == "Movie" || it.Type == "Series" {
		people, err := s.store.ListItemPeople(ctx, id)
		if err == nil && len(people) > 0 {
			dtoPeople := make([]BaseItemPerson, 0, len(people))
			for _, p := range people {
				bp := BaseItemPerson{
					Name: p.Name,
					Id:   db.NormalizeID(p.ID),
					Role: p.Role,
					Type: p.Type,
				}
				if p.ImageURL != "" || p.LocalImage != "" {
					bp.PrimaryImageTag = db.DeterministicID("personimg", bp.Id+":"+p.ImageURL+":"+p.LocalImage)[:16]
				}
				dtoPeople = append(dtoPeople, bp)
			}
			dto.People = dtoPeople
		}
	}

	// Hierarchy fields and folder counts
	var unplayedCount *int
	switch it.Type {
	case "Episode":
		dto.MediaType = "Video"
		dto.VideoType = "VideoFile"
		epNum := it.EpisodeNumber
		snNum := it.SeasonNumber
		dto.IndexNumber = &epNum
		dto.ParentIndexNumber = &snNum
		dto.SeriesId = db.NormalizeID(it.SeriesID)
		dto.SeasonId = db.NormalizeID(it.SeasonID)
		if sr, srImgs := getSeries(it.SeriesID); sr != nil {
			dto.SeriesName = sr.Name
			applyParentSeriesImages(&dto, sr.ID, srImgs)
		}
		if sn := getSeason(it.SeasonID); sn != nil {
			dto.SeasonName = sn.Name
		}

	case "Season":
		snNum := it.SeasonNumber
		dto.IndexNumber = &snNum
		dto.SeriesId = db.NormalizeID(it.SeriesID)
		if sr, srImgs := getSeries(it.SeriesID); sr != nil {
			dto.SeriesName = sr.Name
			applyParentSeriesImages(&dto, sr.ID, srImgs)
		}
		if _, total, err := s.store.QueryItems(ctx, db.ItemFilter{
			SeasonID:     it.ID,
			IncludeTypes: []string{"Episode"},
		}); err == nil {
			c := total
			dto.ChildCount = &c
		}
		playedFalse := false
		if _, unplayed, err := s.store.QueryItems(ctx, db.ItemFilter{
			UserID:       userID,
			SeasonID:     it.ID,
			IncludeTypes: []string{"Episode"},
			IsPlayed:     &playedFalse,
		}); err == nil {
			u := unplayed
			unplayedCount = &u
		}

	case "Series":
		if _, totalSeasons, err := s.store.QueryItems(ctx, db.ItemFilter{
			SeriesID:     it.ID,
			IncludeTypes: []string{"Season"},
		}); err == nil {
			c := totalSeasons
			dto.ChildCount = &c
		}
		if _, totalEps, err := s.store.QueryItems(ctx, db.ItemFilter{
			SeriesID:     it.ID,
			IncludeTypes: []string{"Episode"},
		}); err == nil {
			rc := totalEps
			dto.RecursiveItemCount = &rc
		}
		playedFalse := false
		if _, unplayed, err := s.store.QueryItems(ctx, db.ItemFilter{
			UserID:       userID,
			SeriesID:     it.ID,
			IncludeTypes: []string{"Episode"},
			IsPlayed:     &playedFalse,
		}); err == nil {
			u := unplayed
			unplayedCount = &u
		}

	case "Movie":
		dto.MediaType = "Video"
		dto.VideoType = "VideoFile"
	}

	// MediaFile & Subtitles for playable items
	if isPlayable {
		mf, err := s.store.GetMediaFile(ctx, id)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return BaseItemDto{}, err
		}
		subs, err := s.store.ListSubtitles(ctx, id)
		if err != nil {
			return BaseItemDto{}, err
		}
		if mf != nil {
			ms := buildMediaSourceInfo(it, mf, subs)
			dto.Container = ms.Container
			dto.Path = mf.VFSPath
			dto.Etag = ms.ETag
			dto.MediaSources = []MediaSourceInfo{ms}
			dto.MediaStreams = ms.MediaStreams
			for _, st := range ms.MediaStreams {
				if st.Type == "Video" && dto.Width == 0 && st.Width > 0 {
					dto.Width = st.Width
					dto.Height = st.Height
				}
				if st.Type == "Subtitle" {
					dto.HasSubtitles = true
				}
			}
			if len(mf.Chapters) > 0 {
				chapters := make([]ChapterInfoDto, len(mf.Chapters))
				for i, ch := range mf.Chapters {
					chapters[i] = ChapterInfoDto{
						StartPositionTicks: ch.StartPositionTicks,
						Name:               ch.Name,
					}
				}
				dto.Chapters = chapters
			}
		}
	}

	udDto := buildUserItemDataDto(id, ud, it.RuntimeTicks, unplayedCount)
	dto.UserData = &udDto

	return dto, nil
}

func applyParentSeriesImages(dto *BaseItemDto, seriesID string, srImgs []db.Image) {
	sid := db.NormalizeID(seriesID)
	var backdrops []string
	for _, img := range srImgs {
		switch strings.ToLower(img.ImageType) {
		case "primary":
			if dto.SeriesPrimaryImageTag == "" {
				dto.SeriesPrimaryImageTag = img.Tag
			}
		case "backdrop":
			backdrops = append(backdrops, img.Tag)
		case "logo":
			if dto.ParentLogoImageTag == "" {
				dto.ParentLogoItemId = sid
				dto.ParentLogoImageTag = img.Tag
			}
		case "thumb":
			if dto.ParentThumbImageTag == "" {
				dto.ParentThumbItemId = sid
				dto.ParentThumbImageTag = img.Tag
			}
		}
	}
	if len(backdrops) > 0 {
		dto.ParentBackdropItemId = sid
		dto.ParentBackdropImageTags = backdrops
	}
}

// ---------------------------------------------------------------------------
// Views & Home
// ---------------------------------------------------------------------------

func (s *Server) handleUserViews(w http.ResponseWriter, r *http.Request) {
	libs, err := s.store.ListLibraries(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to list libraries")
		return
	}
	views := make([]BaseItemDto, 0, len(libs))
	for _, lib := range libs {
		views = append(views, s.buildLibraryViewDto(lib))
	}
	writeJSON(w, http.StatusOK, QueryResult[BaseItemDto]{
		Items:            views,
		TotalRecordCount: len(views),
		StartIndex:       0,
	})
}

// handleLatestItems serves GET /Items/Latest and GET /Users/{userId}/Items/Latest.
// IMPORTANT: Jellyfin returns a bare JSON array ([]BaseItemDto), NOT QueryResult!
func (s *Server) handleLatestItems(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, r.PathValue("userId"))
	parentID := db.NormalizeID(queryParam(r, "parentId"))
	limit := queryInt(r, "limit", 16)
	if limit <= 0 {
		limit = 16
	}

	items, err := s.store.GetLatestItems(r.Context(), userID, parentID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to get latest items")
		return
	}

	// Optional includeItemTypes filter if provided.
	if inc := queryList(r, "includeItemTypes"); len(inc) > 0 {
		allowed := make(map[string]struct{}, len(inc))
		for _, t := range inc {
			allowed[strings.ToLower(t)] = struct{}{}
		}
		filtered := make([]db.Item, 0, len(items))
		for _, it := range items {
			if _, ok := allowed[strings.ToLower(it.Type)]; ok {
				filtered = append(filtered, it)
			}
		}
		items = filtered
	}

	dtos, err := s.enrichItemDtos(r.Context(), userID, items, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to build latest items")
		return
	}
	writeJSON(w, http.StatusOK, dtos)
}

func (s *Server) handleResumeItems(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, r.PathValue("userId"))
	limit := queryInt(r, "limit", 12)
	startIndex := queryInt(r, "startIndex", 0)
	if startIndex < 0 {
		startIndex = 0
	}

	fetchLimit := limit
	if fetchLimit <= 0 {
		fetchLimit = 12
	}
	items, err := s.store.GetResumeItems(r.Context(), userID, startIndex+fetchLimit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to get resume items")
		return
	}

	if parentID := db.NormalizeID(queryParam(r, "parentId")); parentID != "" {
		filtered := make([]db.Item, 0, len(items))
		for _, it := range items {
			if it.LibraryID == parentID || it.ParentID == parentID || it.SeriesID == parentID {
				filtered = append(filtered, it)
			}
		}
		items = filtered
	}

	total := len(items)
	if startIndex >= len(items) {
		items = []db.Item{}
	} else {
		items = items[startIndex:]
		if limit > 0 && len(items) > limit {
			items = items[:limit]
		}
	}

	dtos, err := s.enrichItemDtos(r.Context(), userID, items, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to build resume items")
		return
	}
	writeJSON(w, http.StatusOK, QueryResult[BaseItemDto]{
		Items:            dtos,
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

func (s *Server) handleNextUp(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, "")
	seriesID := db.NormalizeID(queryParam(r, "seriesId"))
	parentID := db.NormalizeID(queryParam(r, "parentId"))
	limit := queryInt(r, "limit", 20)
	startIndex := queryInt(r, "startIndex", 0)
	if startIndex < 0 {
		startIndex = 0
	}

	fetchLimit := limit
	if fetchLimit <= 0 {
		fetchLimit = 20
	}
	items, err := s.store.GetNextUp(r.Context(), userID, seriesID, startIndex+fetchLimit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to get next up")
		return
	}
	if parentID != "" {
		filtered := make([]db.Item, 0, len(items))
		for _, it := range items {
			if it.LibraryID == parentID {
				filtered = append(filtered, it)
			}
		}
		items = filtered
	}

	total := len(items)
	if startIndex >= len(items) {
		items = []db.Item{}
	} else {
		items = items[startIndex:]
		if limit > 0 && len(items) > limit {
			items = items[:limit]
		}
	}

	dtos, err := s.enrichItemDtos(r.Context(), userID, items, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to build next up")
		return
	}
	writeJSON(w, http.StatusOK, QueryResult[BaseItemDto]{
		Items:            dtos,
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

// ---------------------------------------------------------------------------
// Library & Details
// ---------------------------------------------------------------------------

func (s *Server) handleQueryItems(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, r.PathValue("userId"))
	filter := db.ItemFilter{
		UserID:       userID,
		ParentID:     db.NormalizeID(queryParam(r, "parentId")),
		IDs:          queryList(r, "ids"),
		IncludeTypes: queryList(r, "includeItemTypes"),
		ExcludeTypes: queryList(r, "excludeItemTypes"),
		Genres:       queryList(r, "genres"),
		GenreIDs:     queryList(r, "genreIds"),
		PersonIDs:    queryList(r, "personIds"),
		SearchTerm:   queryParam(r, "searchTerm"),
		SortBy:       queryParam(r, "sortBy"),
		SortOrder:    queryParam(r, "sortOrder"),
		StartIndex:   queryInt(r, "startIndex", 0),
		Limit:        queryInt(r, "limit", 0),
	}

	if rec, ok := queryBool(r, "recursive"); ok {
		filter.Recursive = rec
	}
	if isPlayed, ok := queryBool(r, "isPlayed"); ok {
		filter.IsPlayed = &isPlayed
	}
	if isFav, ok := queryBool(r, "isFavorite"); ok {
		filter.IsFavorite = &isFav
	}
	for _, yStr := range queryList(r, "years") {
		if y, err := strconv.Atoi(yStr); err == nil && y > 0 {
			filter.Years = append(filter.Years, y)
		}
	}
	for _, f := range queryList(r, "filters") {
		switch strings.ToLower(f) {
		case "isplayed":
			t := true
			filter.IsPlayed = &t
		case "isunplayed":
			fl := false
			filter.IsPlayed = &fl
		case "isfavorite":
			t := true
			filter.IsFavorite = &t
		case "isresumable":
			filter.OnlyWithPosition = true
			fl := false
			filter.IsPlayed = &fl
		}
	}

	// If querying a library directly without recursive and without includeItemTypes,
	// default to direct children (Movies or Series whose parent_id == library_id).
	items, total, err := s.store.QueryItems(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to query items")
		return
	}

	dtos, err := s.enrichItemDtos(r.Context(), userID, items, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to build items")
		return
	}

	if len(filter.IDs) > 0 {
		found := make(map[string]struct{}, len(dtos))
		for _, dto := range dtos {
			found[dto.Id] = struct{}{}
		}
		seenReq := make(map[string]struct{}, len(filter.IDs))
		reqOrder := make([]string, 0, len(filter.IDs))
		missing := make([]string, 0, len(filter.IDs))
		for _, rawID := range filter.IDs {
			norm := db.NormalizeID(rawID)
			if norm == "" {
				continue
			}
			if _, dup := seenReq[norm]; dup {
				continue
			}
			seenReq[norm] = struct{}{}
			reqOrder = append(reqOrder, norm)
			if _, ok := found[norm]; !ok {
				missing = append(missing, norm)
			}
		}

		if extra := s.lookupFallbackItemsByIDs(r.Context(), missing, filter.IncludeTypes, filter.ExcludeTypes); len(extra) > 0 {
			itemsTotal := total
			total += len(extra)
			startIdx := max(0, filter.StartIndex)
			if filter.SortBy == "" && startIdx == 0 && (filter.Limit <= 0 || len(dtos)+len(extra) <= filter.Limit) {
				byID := make(map[string]BaseItemDto, len(dtos)+len(extra))
				for _, dto := range dtos {
					byID[dto.Id] = dto
				}
				for _, dto := range extra {
					byID[dto.Id] = dto
				}
				ordered := make([]BaseItemDto, 0, len(byID))
				for _, id := range reqOrder {
					if dto, ok := byID[id]; ok {
						ordered = append(ordered, dto)
					}
				}
				dtos = ordered
			} else {
				extraStart := max(0, startIdx-itemsTotal)
				if extraStart < len(extra) {
					dtos = append(dtos, extra[extraStart:]...)
				}
				if filter.Limit > 0 && len(dtos) > filter.Limit {
					dtos = dtos[:filter.Limit]
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, QueryResult[BaseItemDto]{
		Items:            dtos,
		TotalRecordCount: total,
		StartIndex:       max(0, filter.StartIndex),
	})
}

func matchesItemTypeFilter(itemType string, includeTypes, excludeTypes []string) bool {
	if len(includeTypes) > 0 {
		matched := false
		for _, t := range includeTypes {
			if strings.EqualFold(strings.TrimSpace(t), itemType) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, t := range excludeTypes {
		if strings.EqualFold(strings.TrimSpace(t), itemType) {
			return false
		}
	}
	return true
}

func (s *Server) lookupFallbackItemsByIDs(ctx context.Context, ids []string, includeTypes, excludeTypes []string) []BaseItemDto {
	if len(ids) == 0 {
		return nil
	}

	resolved := make(map[string]BaseItemDto, len(ids))
	remaining := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		remaining[id] = struct{}{}
	}

	// Fallback 1: Library (CollectionFolder)
	if matchesItemTypeFilter("CollectionFolder", includeTypes, excludeTypes) {
		for id := range remaining {
			if lib, err := s.store.GetLibrary(ctx, id); err == nil {
				resolved[id] = s.buildLibraryViewDto(*lib)
				delete(remaining, id)
			}
		}
	}

	// Fallback 2: Genre
	if len(remaining) > 0 && matchesItemTypeFilter("Genre", includeTypes, excludeTypes) {
		if genres, err := s.store.ListGenres(ctx, ""); err == nil {
			for _, g := range genres {
				gid := db.NormalizeID(g.ID)
				if _, ok := remaining[gid]; ok {
					resolved[gid] = s.buildGenreDto(g)
					delete(remaining, gid)
				}
			}
		}
	}

	// Fallback 3: Person
	if len(remaining) > 0 && matchesItemTypeFilter("Person", includeTypes, excludeTypes) {
		if people, err := s.store.ListPeople(ctx, "", "", 0); err == nil {
			for _, p := range people {
				pid := db.NormalizeID(p.ID)
				if _, ok := remaining[pid]; ok {
					resolved[pid] = s.buildPersonDto(p)
					delete(remaining, pid)
				}
			}
		}
	}

	if len(resolved) == 0 {
		return nil
	}

	out := make([]BaseItemDto, 0, len(resolved))
	for _, id := range ids {
		if dto, ok := resolved[id]; ok {
			out = append(out, dto)
		}
	}
	return out
}

func (s *Server) handleGetItem(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, r.PathValue("userId"))
	itemID := db.NormalizeID(r.PathValue("itemId"))
	if itemID == "" {
		writeError(w, http.StatusBadRequest, "Missing itemId")
		return
	}

	item, err := s.store.GetItem(r.Context(), itemID)
	if err == nil {
		dtos, err := s.enrichItemDtos(r.Context(), userID, []db.Item{*item}, true)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to build item")
			return
		}
		writeJSON(w, http.StatusOK, dtos[0])
		return
	}
	if !errors.Is(err, db.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, "Failed to load item")
		return
	}

	// Fallback 1: Library (CollectionFolder)
	if lib, err := s.store.GetLibrary(r.Context(), itemID); err == nil {
		writeJSON(w, http.StatusOK, s.buildLibraryViewDto(*lib))
		return
	}

	// Fallback 2: Genre
	if genres, err := s.store.ListGenres(r.Context(), ""); err == nil {
		for _, g := range genres {
			if db.NormalizeID(g.ID) == itemID {
				writeJSON(w, http.StatusOK, s.buildGenreDto(g))
				return
			}
		}
	}

	// Fallback 3: Person
	if people, err := s.store.ListPeople(r.Context(), "", "", 0); err == nil {
		for _, p := range people {
			if db.NormalizeID(p.ID) == itemID {
				writeJSON(w, http.StatusOK, s.buildPersonDto(p))
				return
			}
		}
	}

	writeError(w, http.StatusNotFound, "Item not found")
}

func (s *Server) handleSimilarItems(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, "")
	itemID := db.NormalizeID(r.PathValue("itemId"))
	limit := queryInt(r, "limit", 12)

	items, err := s.store.GetSimilarItems(r.Context(), itemID, limit)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSON(w, http.StatusOK, QueryResult[BaseItemDto]{Items: []BaseItemDto{}, TotalRecordCount: 0, StartIndex: 0})
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to get similar items")
		return
	}
	dtos, err := s.enrichItemDtos(r.Context(), userID, items, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to build similar items")
		return
	}
	writeJSON(w, http.StatusOK, QueryResult[BaseItemDto]{
		Items:            dtos,
		TotalRecordCount: len(dtos),
		StartIndex:       0,
	})
}

// handleAncestors returns a bare JSON array of ancestor items up to the library folder.
func (s *Server) handleAncestors(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, "")
	itemID := db.NormalizeID(r.PathValue("itemId"))

	item, err := s.store.GetItem(r.Context(), itemID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSON(w, http.StatusOK, []BaseItemDto{})
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to get item")
		return
	}

	ancestors := make([]BaseItemDto, 0, 3)
	if item.Type == "Episode" && item.SeasonID != "" {
		if sn, err := s.store.GetItem(r.Context(), item.SeasonID); err == nil {
			if dtos, err := s.enrichItemDtos(r.Context(), userID, []db.Item{*sn}, false); err == nil && len(dtos) == 1 {
				ancestors = append(ancestors, dtos[0])
			}
		}
	}
	if (item.Type == "Episode" || item.Type == "Season") && item.SeriesID != "" {
		if sr, err := s.store.GetItem(r.Context(), item.SeriesID); err == nil {
			if dtos, err := s.enrichItemDtos(r.Context(), userID, []db.Item{*sr}, false); err == nil && len(dtos) == 1 {
				ancestors = append(ancestors, dtos[0])
			}
		}
	}
	if item.LibraryID != "" {
		if lib, err := s.store.GetLibrary(r.Context(), item.LibraryID); err == nil {
			ancestors = append(ancestors, s.buildLibraryViewDto(*lib))
		}
	}

	writeJSON(w, http.StatusOK, ancestors)
}

func (s *Server) handleEmptyArray(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, []BaseItemDto{})
}

func (s *Server) handleEmptyQueryResult(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, QueryResult[BaseItemDto]{
		Items:            []BaseItemDto{},
		TotalRecordCount: 0,
		StartIndex:       0,
	})
}

func (s *Server) handleMediaSegments(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, QueryResult[MediaSegmentDto]{
		Items:            []MediaSegmentDto{},
		TotalRecordCount: 0,
		StartIndex:       0,
	})
}

// ---------------------------------------------------------------------------
// Shows: Seasons & Episodes
// ---------------------------------------------------------------------------

func (s *Server) handleSeasons(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, "")
	seriesID := db.NormalizeID(r.PathValue("seriesId"))

	items, total, err := s.store.QueryItems(r.Context(), db.ItemFilter{
		UserID:       userID,
		SeriesID:     seriesID,
		IncludeTypes: []string{"Season"},
		SortBy:       "IndexNumber",
		SortOrder:    "Ascending",
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to list seasons")
		return
	}
	dtos, err := s.enrichItemDtos(r.Context(), userID, items, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to build seasons")
		return
	}
	writeJSON(w, http.StatusOK, QueryResult[BaseItemDto]{
		Items:            dtos,
		TotalRecordCount: total,
		StartIndex:       0,
	})
}

func (s *Server) handleEpisodes(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, "")
	seriesID := db.NormalizeID(r.PathValue("seriesId"))
	seasonID := db.NormalizeID(queryParam(r, "seasonId"))
	seasonNum, hasSeasonNum := queryOptionalInt(r, "season")
	startIndex := queryInt(r, "startIndex", 0)
	limit := queryInt(r, "limit", 0)
	if startIndex < 0 {
		startIndex = 0
	}

	filter := db.ItemFilter{
		UserID:       userID,
		SeriesID:     seriesID,
		SeasonID:     seasonID,
		IncludeTypes: []string{"Episode"},
		SortBy:       "IndexNumber",
		SortOrder:    "Ascending",
	}
	if !hasSeasonNum {
		filter.StartIndex = startIndex
		filter.Limit = limit
	}

	items, total, err := s.store.QueryItems(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to list episodes")
		return
	}

	if hasSeasonNum {
		filtered := make([]db.Item, 0, len(items))
		for _, ep := range items {
			if ep.SeasonNumber == seasonNum {
				filtered = append(filtered, ep)
			}
		}
		total = len(filtered)
		if startIndex >= len(filtered) {
			items = []db.Item{}
		} else {
			items = filtered[startIndex:]
			if limit > 0 && len(items) > limit {
				items = items[:limit]
			}
		}
	}

	dtos, err := s.enrichItemDtos(r.Context(), userID, items, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to build episodes")
		return
	}
	writeJSON(w, http.StatusOK, QueryResult[BaseItemDto]{
		Items:            dtos,
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

// ---------------------------------------------------------------------------
// Filters, Genres, Persons, Search Hints
// ---------------------------------------------------------------------------

func (s *Server) handleItemsFilters(w http.ResponseWriter, r *http.Request) {
	parentID := db.NormalizeID(queryParam(r, "parentId"))
	includeTypes := queryList(r, "includeItemTypes")

	filters, err := s.store.GetFilters(r.Context(), parentID, includeTypes)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to get filters")
		return
	}
	writeJSON(w, http.StatusOK, QueryFiltersLegacy{
		Genres:          filters.Genres,
		Tags:            []string{},
		OfficialRatings: filters.OfficialRatings,
		Years:           filters.Years,
	})
}

func (s *Server) handleItemsFilters2(w http.ResponseWriter, r *http.Request) {
	parentID := db.NormalizeID(queryParam(r, "parentId"))

	genres, err := s.store.ListGenres(r.Context(), parentID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to get filters2")
		return
	}
	pairs := make([]NameGuidPair, 0, len(genres))
	for _, g := range genres {
		pairs = append(pairs, NameGuidPair{
			Name: g.Name,
			Id:   db.NormalizeID(g.ID),
		})
	}
	writeJSON(w, http.StatusOK, QueryFilters{
		Genres: pairs,
		Tags:   []string{},
	})
}

func (s *Server) handleListGenres(w http.ResponseWriter, r *http.Request) {
	parentID := db.NormalizeID(queryParam(r, "parentId"))
	startIndex := queryInt(r, "startIndex", 0)
	limit := queryInt(r, "limit", 0)
	if startIndex < 0 {
		startIndex = 0
	}

	genres, err := s.store.ListGenres(r.Context(), parentID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to list genres")
		return
	}
	total := len(genres)
	if startIndex >= len(genres) {
		genres = nil
	} else {
		genres = genres[startIndex:]
		if limit > 0 && len(genres) > limit {
			genres = genres[:limit]
		}
	}

	dtos := make([]BaseItemDto, 0, len(genres))
	for _, g := range genres {
		dtos = append(dtos, s.buildGenreDto(g))
	}
	writeJSON(w, http.StatusOK, QueryResult[BaseItemDto]{
		Items:            dtos,
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

func (s *Server) handleGetGenreByName(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if decoded, err := url.PathUnescape(name); err == nil {
		name = decoded
	}
	genres, err := s.store.ListGenres(r.Context(), "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to look up genre")
		return
	}
	for _, g := range genres {
		if strings.EqualFold(g.Name, name) {
			writeJSON(w, http.StatusOK, s.buildGenreDto(g))
			return
		}
	}
	writeError(w, http.StatusNotFound, "Genre not found")
}

func (s *Server) handleListPersons(w http.ResponseWriter, r *http.Request) {
	parentID := db.NormalizeID(queryParam(r, "parentId"))
	searchTerm := queryParam(r, "searchTerm")
	startIndex := queryInt(r, "startIndex", 0)
	limit := queryInt(r, "limit", 0)
	if startIndex < 0 {
		startIndex = 0
	}

	people, err := s.store.ListPeople(r.Context(), parentID, searchTerm, 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to list persons")
		return
	}
	total := len(people)
	if startIndex >= len(people) {
		people = nil
	} else {
		people = people[startIndex:]
		if limit > 0 && len(people) > limit {
			people = people[:limit]
		}
	}

	dtos := make([]BaseItemDto, 0, len(people))
	for _, p := range people {
		dtos = append(dtos, s.buildPersonDto(p))
	}
	writeJSON(w, http.StatusOK, QueryResult[BaseItemDto]{
		Items:            dtos,
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

func (s *Server) handleGetPersonByName(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if decoded, err := url.PathUnescape(name); err == nil {
		name = decoded
	}
	people, err := s.store.ListPeople(r.Context(), "", name, 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to look up person")
		return
	}
	for _, p := range people {
		if strings.EqualFold(p.Name, name) {
			writeJSON(w, http.StatusOK, s.buildPersonDto(p))
			return
		}
	}
	writeError(w, http.StatusNotFound, "Person not found")
}

func (s *Server) handleSearchHints(w http.ResponseWriter, r *http.Request) {
	userID := resolveUserID(r, "")
	term := queryParam(r, "searchTerm")
	parentID := db.NormalizeID(queryParam(r, "parentId"))
	includeTypes := queryList(r, "includeItemTypes")
	excludeTypes := queryList(r, "excludeItemTypes")
	startIndex := queryInt(r, "startIndex", 0)
	limit := queryInt(r, "limit", 24)
	if startIndex < 0 {
		startIndex = 0
	}
	if limit <= 0 {
		limit = 24
	}

	items, total, err := s.store.QueryItems(r.Context(), db.ItemFilter{
		UserID:       userID,
		ParentID:     parentID,
		Recursive:    true,
		IncludeTypes: includeTypes,
		ExcludeTypes: excludeTypes,
		SearchTerm:   term,
		SortBy:       "SortName",
		SortOrder:    "Ascending",
		StartIndex:   startIndex,
		Limit:        limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to search items")
		return
	}

	dtos, err := s.enrichItemDtos(r.Context(), userID, items, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to build search hints")
		return
	}

	hints := make([]SearchHint, 0, len(dtos))
	for _, dto := range dtos {
		mediaType := dto.MediaType
		if mediaType == "" {
			mediaType = "Unknown"
		}
		hint := SearchHint{
			ItemId:                  dto.Id,
			Id:                      dto.Id,
			Name:                    dto.Name,
			MatchedTerm:             term,
			IndexNumber:             dto.IndexNumber,
			ProductionYear:          dto.ProductionYear,
			ParentIndexNumber:       dto.ParentIndexNumber,
			Type:                    dto.Type,
			IsFolder:                dto.IsFolder,
			RunTimeTicks:            dto.RunTimeTicks,
			MediaType:               mediaType,
			Series:                  dto.SeriesName,
			Artists:                 []string{},
			PrimaryImageAspectRatio: dto.PrimaryImageAspectRatio,
		}
		if dto.ImageTags != nil {
			hint.PrimaryImageTag = dto.ImageTags["Primary"]
			if t := dto.ImageTags["Thumb"]; t != "" {
				hint.ThumbImageTag = t
				hint.ThumbImageItemId = dto.Id
			}
		}
		if len(dto.BackdropImageTags) > 0 {
			hint.BackdropImageTag = dto.BackdropImageTags[0]
			hint.BackdropImageItemId = dto.Id
		} else if len(dto.ParentBackdropImageTags) > 0 {
			hint.BackdropImageTag = dto.ParentBackdropImageTags[0]
			hint.BackdropImageItemId = dto.ParentBackdropItemId
		}
		hints = append(hints, hint)
	}

	writeJSON(w, http.StatusOK, SearchHintResult{
		SearchHints:      hints,
		TotalRecordCount: total,
	})
}
