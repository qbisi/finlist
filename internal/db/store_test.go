package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close() failed: %v", err)
		}
	})
	return store
}

func ptrBool(v bool) *bool          { return &v }
func ptrString(v string) *string    { return &v }
func ptrInt(v int) *int             { return &v }
func ptrFloat64(v float64) *float64 { return &v }
func ptrStrings(v []string) *[]string {
	cp := append([]string(nil), v...)
	return &cp
}

func TestEnsureServerID(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	id1, err := store.EnsureServerID(ctx, "")
	if err != nil {
		t.Fatalf("EnsureServerID generate: %v", err)
	}
	if len(id1) != 32 {
		t.Fatalf("expected 32-hex server ID, got %q", id1)
	}

	id2, err := store.EnsureServerID(ctx, "")
	if err != nil {
		t.Fatalf("EnsureServerID repeat: %v", err)
	}
	if id2 != id1 {
		t.Fatalf("expected stable server ID %q, got %q", id1, id2)
	}

	preferred := "12345678-1234-5678-9ABC-DEF012345678"
	id3, err := store.EnsureServerID(ctx, preferred)
	if err != nil {
		t.Fatalf("EnsureServerID preferred: %v", err)
	}
	want := "12345678123456789abcdef012345678"
	if id3 != want {
		t.Fatalf("expected normalized %q, got %q", want, id3)
	}
}

func TestUsersAndSessions(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	if _, err := store.EnsureUser(ctx, "   ", "hash", true); err == nil {
		t.Fatal("expected error for empty username")
	}

	u1, err := store.EnsureUser(ctx, "Alice", "hash1", true)
	if err != nil {
		t.Fatalf("EnsureUser create: %v", err)
	}
	if len(u1.ID) != 32 || !u1.IsAdmin || u1.PasswordHash != "hash1" {
		t.Fatalf("unexpected user: %+v", u1)
	}

	// Re-ensure with empty password preserves existing hash and updates admin flag.
	u1Updated, err := store.EnsureUser(ctx, "alice", "", false)
	if err != nil {
		t.Fatalf("EnsureUser update keep hash: %v", err)
	}
	if u1Updated.ID != u1.ID || u1Updated.PasswordHash != "hash1" || u1Updated.IsAdmin {
		t.Fatalf("unexpected updated user: %+v", u1Updated)
	}

	// Re-ensure with new password updates hash.
	u1Updated2, err := store.EnsureUser(ctx, "Alice", "hash2", true)
	if err != nil {
		t.Fatalf("EnsureUser update hash: %v", err)
	}
	if u1Updated2.PasswordHash != "hash2" || !u1Updated2.IsAdmin {
		t.Fatalf("expected updated hash2/admin=true, got %+v", u1Updated2)
	}

	// GetUserByName is case-insensitive.
	byName, err := store.GetUserByName(ctx, "ALICE")
	if err != nil || byName.ID != u1.ID {
		t.Fatalf("GetUserByName(ALICE): %+v, %v", byName, err)
	}

	// GetUserByID normalizes hyphenated UUIDs.
	hyphenated := u1.ID[:8] + "-" + u1.ID[8:12] + "-" + u1.ID[12:16] + "-" + u1.ID[16:20] + "-" + u1.ID[20:]
	byID, err := store.GetUserByID(ctx, hyphenated)
	if err != nil || byID.Name != "Alice" {
		t.Fatalf("GetUserByID(hyphenated): %+v, %v", byID, err)
	}

	if _, err := store.GetUserByName(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	_, err = store.EnsureUser(ctx, "Bob", "bobhash", false)
	if err != nil {
		t.Fatalf("EnsureUser Bob: %v", err)
	}
	users, err := store.ListUsers(ctx)
	if err != nil || len(users) != 2 {
		t.Fatalf("ListUsers: len=%d err=%v", len(users), err)
	}

	// Sessions
	sess, err := store.CreateSession(ctx, Session{
		UserID:        hyphenated,
		DeviceID:      "dev-1",
		DeviceName:    "Pixel 9",
		ClientName:    "Findroid",
		ClientVersion: "1.0.0",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if len(sess.Token) != 32 || sess.UserID != u1.ID {
		t.Fatalf("unexpected session: %+v", sess)
	}

	loaded, err := store.GetSession(ctx, sess.Token)
	if err != nil || loaded.ClientName != "Findroid" || loaded.DeviceID != "dev-1" {
		t.Fatalf("GetSession: %+v, %v", loaded, err)
	}

	touchAt := time.Date(2026, 12, 24, 18, 30, 0, 123456789, time.UTC)
	if err := store.TouchSession(ctx, sess.Token, touchAt); err != nil {
		t.Fatalf("TouchSession: %v", err)
	}
	loaded2, err := store.GetSession(ctx, sess.Token)
	if err != nil || !loaded2.LastActivity.Equal(touchAt) {
		t.Fatalf("expected LastActivity=%v, got %v (err=%v)", touchAt, loaded2.LastActivity, err)
	}

	if err := store.DeleteSession(ctx, sess.Token); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := store.GetSession(ctx, sess.Token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestOAuthTokenRotationStore(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	seed1 := HashTokenSeed("initial-refresh-v1")
	seed2 := HashTokenSeed("initial-refresh-v2")

	if _, err := store.LoadOAuthToken(ctx, "od-main", seed1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound initially, got %v", err)
	}

	exp1 := time.Date(2026, 12, 24, 19, 0, 0, 0, time.UTC)
	if err := store.SaveOAuthToken(ctx, OAuthToken{
		MountName:    "od-main",
		SeedHash:     seed1,
		RefreshToken: "rotated-refresh-1",
		AccessToken:  "access-1",
		ExpiresAt:    exp1,
	}); err != nil {
		t.Fatalf("SaveOAuthToken v1: %v", err)
	}

	got, err := store.LoadOAuthToken(ctx, "od-main", seed1)
	if err != nil {
		t.Fatalf("LoadOAuthToken v1: %v", err)
	}
	if got.RefreshToken != "rotated-refresh-1" || got.AccessToken != "access-1" || !got.ExpiresAt.Equal(exp1) {
		t.Fatalf("unexpected token: %+v", got)
	}

	// Rotate again under same seed1.
	exp2 := exp1.Add(time.Hour)
	if err := store.SaveOAuthToken(ctx, OAuthToken{
		MountName:    "od-main",
		SeedHash:     seed1,
		RefreshToken: "rotated-refresh-2",
		AccessToken:  "access-2",
		ExpiresAt:    exp2,
	}); err != nil {
		t.Fatalf("SaveOAuthToken rotate: %v", err)
	}
	got2, err := store.LoadOAuthToken(ctx, "od-main", seed1)
	if err != nil || got2.RefreshToken != "rotated-refresh-2" {
		t.Fatalf("LoadOAuthToken after rotation: %+v, %v", got2, err)
	}

	// Changing initial bootstrap token in read-only NixOS config produces seed2 ->
	// LoadOAuthToken must ignore stale DB state and return ErrNotFound.
	if _, err := store.LoadOAuthToken(ctx, "od-main", seed2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound when seed_hash mismatches, got %v", err)
	}

	// Saving with new seed2 replaces stale DB state.
	if err := store.SaveOAuthToken(ctx, OAuthToken{
		MountName:    "od-main",
		SeedHash:     seed2,
		RefreshToken: "rotated-from-v2",
		AccessToken:  "access-v2",
		ExpiresAt:    exp2.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveOAuthToken v2: %v", err)
	}
	got3, err := store.LoadOAuthToken(ctx, "od-main", seed2)
	if err != nil || got3.RefreshToken != "rotated-from-v2" {
		t.Fatalf("LoadOAuthToken v2: %+v, %v", got3, err)
	}

	// Dynamic config (seedHash == ""): returns persisted row regardless of stored seed_hash.
	gotDynamic, err := store.LoadOAuthToken(ctx, "od-main", "")
	if err != nil || gotDynamic.RefreshToken != "rotated-from-v2" {
		t.Fatalf("LoadOAuthToken with empty seedHash should return persisted row, got %+v err=%v", gotDynamic, err)
	}

	// Interactive API auth saves with seed_hash == ""; must take precedence even when config still provides a non-empty seedHash.
	expInteractive := exp2.Add(2 * time.Hour)
	if err := store.SaveOAuthToken(ctx, OAuthToken{
		MountName:    "od-main",
		SeedHash:     "",
		RefreshToken: "interactive-refresh-token",
		AccessToken:  "interactive-access-token",
		ExpiresAt:    expInteractive,
	}); err != nil {
		t.Fatalf("SaveOAuthToken interactive: %v", err)
	}
	gotFromStaticSeed, err := store.LoadOAuthToken(ctx, "od-main", seed2)
	if err != nil || gotFromStaticSeed.RefreshToken != "interactive-refresh-token" || gotFromStaticSeed.SeedHash != "" {
		t.Fatalf("LoadOAuthToken with static seed should load interactive row (seed_hash==\"\"), got %+v err=%v", gotFromStaticSeed, err)
	}
	gotFromEmptySeed, err := store.LoadOAuthToken(ctx, "od-main", "")
	if err != nil || gotFromEmptySeed.RefreshToken != "interactive-refresh-token" {
		t.Fatalf("LoadOAuthToken with empty seed should load interactive row, got %+v err=%v", gotFromEmptySeed, err)
	}
}

func TestLibrariesSyncAndPreserveItems(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	synced, err := store.SyncLibraries(ctx, []Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/od/movies"}},
		{Name: "TV Shows", CollectionType: "tvshows", VFSPaths: []string{"/gd/tv"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	if len(synced) != 2 {
		t.Fatalf("expected 2 libraries, got %d", len(synced))
	}
	movieLibID := DeterministicID("library", "Movies")
	if synced[0].ID != movieLibID {
		t.Fatalf("expected deterministic ID %s, got %s", movieLibID, synced[0].ID)
	}

	// Insert an item under Movies library.
	movieID := DeterministicID("item", "/od/movies/a.mkv")
	if err := store.UpsertItem(ctx, Item{
		ID:        movieID,
		LibraryID: movieLibID,
		ParentID:  movieLibID,
		Type:      "Movie",
		Name:      "Movie A",
	}); err != nil {
		t.Fatalf("UpsertItem: %v", err)
	}

	// Re-sync both libraries with updated VFS paths; existing item must NOT be cascade-deleted.
	synced2, err := store.SyncLibraries(ctx, []Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/od/movies", "/gd/movies"}},
		{Name: "TV Shows", CollectionType: "tvshows", VFSPaths: []string{"/gd/tv"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries resync: %v", err)
	}
	if synced2[0].ID != movieLibID || len(synced2[0].VFSPaths) != 2 {
		t.Fatalf("unexpected resynced library: %+v", synced2[0])
	}

	lib, err := store.GetLibrary(ctx, movieLibID)
	if err != nil || len(lib.VFSPaths) != 2 || lib.VFSPaths[1] != "/gd/movies" {
		t.Fatalf("GetLibrary: %+v, %v", lib, err)
	}
	if _, err := store.GetItem(ctx, movieID); err != nil {
		t.Fatalf("expected item to survive library resync, got %v", err)
	}

	libs, err := store.ListLibraries(ctx)
	if err != nil || len(libs) != 2 {
		t.Fatalf("ListLibraries: len=%d err=%v", len(libs), err)
	}
}

func TestSyncLibrariesPrunesRemovedAndRenamed(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	initial, err := store.SyncLibraries(ctx, []Library{
		{Name: "Test189", CollectionType: "movies", VFSPaths: []string{"/189/test"}},
		{Name: "TV Shows", CollectionType: "tvshows", VFSPaths: []string{"/189/tv"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries initial: %v", err)
	}
	oldLibID := initial[0].ID
	tvLibID := initial[1].ID

	staleMovieID := DeterministicID("item", "/189/test/old.mp4")
	keptSeriesID := DeterministicID("item", "/189/tv/show")
	if err := store.UpsertItem(ctx, Item{
		ID: staleMovieID, LibraryID: oldLibID, ParentID: oldLibID, Type: "Movie", Name: "Old Movie",
	}); err != nil {
		t.Fatalf("UpsertItem staleMovie: %v", err)
	}
	if err := store.UpsertMediaFile(ctx, MediaFile{
		ItemID: staleMovieID, VFSPath: "/189/test/old.mp4", Fingerprint: "fp-old", Container: "mp4",
	}); err != nil {
		t.Fatalf("UpsertMediaFile staleMovie: %v", err)
	}
	if err := store.UpsertItem(ctx, Item{
		ID: keptSeriesID, LibraryID: tvLibID, ParentID: tvLibID, Type: "Series", Name: "Kept Show",
	}); err != nil {
		t.Fatalf("UpsertItem keptSeries: %v", err)
	}

	// Replace Test189 with Movies while keeping TV Shows -> Test189 and its items must be pruned cleanly.
	updated, err := store.SyncLibraries(ctx, []Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/189/movies"}},
		{Name: "TV Shows", CollectionType: "tvshows", VFSPaths: []string{"/189/tv"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries replace: %v", err)
	}
	if len(updated) != 2 {
		t.Fatalf("expected 2 synced libraries, got %d", len(updated))
	}

	libs, err := store.ListLibraries(ctx)
	if err != nil {
		t.Fatalf("ListLibraries: %v", err)
	}
	if len(libs) != 2 {
		t.Fatalf("expected 2 libraries after pruning Test189, got %+v", libs)
	}
	if _, err := store.GetLibrary(ctx, oldLibID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected removed library Test189 (%s) to be pruned, got err=%v", oldLibID, err)
	}
	if _, err := store.GetItem(ctx, staleMovieID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected stale movie under removed library to cascade-delete, got err=%v", err)
	}
	if _, err := store.GetMediaFile(ctx, staleMovieID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected stale media_file under removed library to cascade-delete, got err=%v", err)
	}
	// Retained TV Shows library and its item must remain intact.
	if _, err := store.GetItem(ctx, keptSeriesID); err != nil {
		t.Fatalf("expected retained library item to survive pruning, got err=%v", err)
	}

	// Syncing empty slice prunes all remaining libraries.
	if _, err := store.SyncLibraries(ctx, nil); err != nil {
		t.Fatalf("SyncLibraries empty: %v", err)
	}
	libsAfterEmpty, err := store.ListLibraries(ctx)
	if err != nil || len(libsAfterEmpty) != 0 {
		t.Fatalf("expected 0 libraries after empty sync, got %+v err=%v", libsAfterEmpty, err)
	}
}

func TestItemsMediaFilesRelationsAndOrphanCleanup(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	user, err := store.EnsureUser(ctx, "admin", "hash", true)
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	libs, err := store.SyncLibraries(ctx, []Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/movies"}},
		{Name: "Shows", CollectionType: "tvshows", VFSPaths: []string{"/shows"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	movieLib, tvLib := libs[0].ID, libs[1].ID

	// Upsert Movie with explicit DateCreated, then update without DateCreated -> preserves original DateCreated and UserItemData.
	created := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	m1ID := DeterministicID("item", "/movies/m1.mkv")
	m2ID := DeterministicID("item", "/movies/m2.mkv")

	if err := store.UpsertItem(ctx, Item{
		ID:           m1ID,
		LibraryID:    movieLib,
		ParentID:     movieLib,
		Type:         "Movie",
		Name:         "Inception",
		SortName:     "inception",
		Year:         2010,
		RuntimeTicks: 8880 * 10_000_000,
		DateCreated:  created,
	}); err != nil {
		t.Fatalf("UpsertItem m1: %v", err)
	}
	if _, err := store.MarkFavorite(ctx, user.ID, m1ID, true); err != nil {
		t.Fatalf("MarkFavorite: %v", err)
	}
	if err := store.UpsertItem(ctx, Item{
		ID:        m1ID,
		LibraryID: movieLib,
		ParentID:  movieLib,
		Type:      "Movie",
		Name:      "Inception (Updated)",
		Year:      2010,
	}); err != nil {
		t.Fatalf("UpsertItem m1 update: %v", err)
	}
	m1, err := store.GetItem(ctx, m1ID)
	if err != nil {
		t.Fatalf("GetItem m1: %v", err)
	}
	if m1.Name != "Inception (Updated)" || !m1.DateCreated.Equal(created) {
		t.Fatalf("expected preserved DateCreated=%v and updated name, got %+v", created, m1)
	}
	ud, err := store.GetUserItemData(ctx, user.ID, m1ID)
	if err != nil || !ud.IsFavorite {
		t.Fatalf("expected favorite preserved across UpsertItem, got %+v err=%v", ud, err)
	}

	// MediaFile + Streams + Chapters
	modTime := time.Date(2026, 1, 9, 8, 0, 0, 0, time.UTC)
	if err := store.UpsertMediaFile(ctx, MediaFile{
		ItemID:      m1ID,
		VFSPath:     "/movies/m1.mkv",
		Fingerprint: "fp-m1",
		Size:        1024 * 1024,
		ModTime:     modTime,
		ETag:        "etag-1",
		Container:   "mkv",
		Bitrate:     5000000,
		Streams: []MediaStreamInfo{
			{Type: "Video", Index: 0, Codec: "hevc", Width: 3840, Height: 2160, VideoRange: "HDR"},
			{Type: "Audio", Index: 1, Codec: "aac", Channels: 6, Language: "eng", IsDefault: true},
		},
		Chapters: []ChapterInfo{
			{StartPositionTicks: 0, Name: "Intro"},
			{StartPositionTicks: 600_000_000, Name: "Chapter 2"},
		},
	}); err != nil {
		t.Fatalf("UpsertMediaFile m1: %v", err)
	}
	mf, err := store.GetMediaFile(ctx, m1ID)
	if err != nil || mf.Container != "mkv" || len(mf.Streams) != 2 || len(mf.Chapters) != 2 || !mf.ModTime.Equal(modTime) {
		t.Fatalf("GetMediaFile: %+v err=%v", mf, err)
	}
	mfByPath, err := store.GetMediaFileByPath(ctx, "/movies/m1.mkv")
	if err != nil || mfByPath.ItemID != m1ID {
		t.Fatalf("GetMediaFileByPath: %+v err=%v", mfByPath, err)
	}

	// Subtitles
	if err := store.ReplaceSubtitles(ctx, m1ID, []Subtitle{
		{StreamIndex: 3, VFSPath: "/movies/m1.en.srt", Format: "srt", Language: "eng", Title: "English"},
		{StreamIndex: 2, VFSPath: "/movies/m1.zh.ass", Format: "ass", Language: "zho", Title: "Chinese", IsDefault: true, IsForced: true, Fingerprint: "sub1"},
	}); err != nil {
		t.Fatalf("ReplaceSubtitles: %v", err)
	}
	subs, err := store.ListSubtitles(ctx, m1ID)
	if err != nil || len(subs) != 2 || subs[0].StreamIndex != 2 || !subs[0].IsDefault || !subs[0].IsForced {
		t.Fatalf("ListSubtitles: %+v err=%v", subs, err)
	}
	// Replace removes previous set.
	if err := store.ReplaceSubtitles(ctx, m1ID, []Subtitle{
		{StreamIndex: 2, VFSPath: "/movies/m1.vtt", Format: "vtt", Language: "eng", Fingerprint: "sub2"},
	}); err != nil {
		t.Fatalf("ReplaceSubtitles overwrite: %v", err)
	}
	subs, err = store.ListSubtitles(ctx, m1ID)
	if err != nil || len(subs) != 1 || subs[0].Format != "vtt" {
		t.Fatalf("ListSubtitles after replace: %+v err=%v", subs, err)
	}

	// Images
	if err := store.UpsertImage(ctx, Image{
		ItemID:     m1ID,
		ImageType:  "Primary",
		ImageIndex: 0,
		Tag:        "tag1",
		SourceType: "vfs",
		SourceRef:  "/movies/poster.jpg",
	}); err != nil {
		t.Fatalf("UpsertImage primary: %v", err)
	}
	// Update cached local path via upsert on (item_id, image_type, image_index).
	if err := store.UpsertImage(ctx, Image{
		ItemID:     m1ID,
		ImageType:  "Primary",
		ImageIndex: 0,
		Tag:        "tag1",
		SourceType: "vfs",
		SourceRef:  "/movies/poster.jpg",
		LocalPath:  "/cache/images/m1_primary.webp",
		Width:      600,
		Height:     900,
		BlurHash:   "LEHV6nWB2yk8",
	}); err != nil {
		t.Fatalf("UpsertImage update: %v", err)
	}
	if err := store.UpsertImage(ctx, Image{
		ItemID:     m1ID,
		ImageType:  "Backdrop",
		ImageIndex: 0,
		SourceType: "tmdb",
		SourceRef:  "/bg.jpg",
	}); err != nil {
		t.Fatalf("UpsertImage backdrop: %v", err)
	}
	img, err := store.GetImage(ctx, m1ID, "primary", 0)
	if err != nil || img.LocalPath != "/cache/images/m1_primary.webp" || img.Width != 600 {
		t.Fatalf("GetImage(primary): %+v err=%v", img, err)
	}
	imgs, err := store.ListImages(ctx, m1ID)
	if err != nil || len(imgs) != 2 {
		t.Fatalf("ListImages: %+v err=%v", imgs, err)
	}

	// Genres & People
	if err := store.ReplaceItemGenres(ctx, m1ID, []string{"Sci-Fi", "Action", "sci-fi", " "}); err != nil {
		t.Fatalf("ReplaceItemGenres: %v", err)
	}
	itemGenres, err := store.ListItemGenres(ctx, m1ID)
	if err != nil || len(itemGenres) != 2 || itemGenres[0].Name != "Action" || itemGenres[1].Name != "Sci-Fi" {
		t.Fatalf("ListItemGenres: %+v err=%v", itemGenres, err)
	}
	allGenres, err := store.ListGenres(ctx, "")
	if err != nil || len(allGenres) != 2 {
		t.Fatalf("ListGenres all: %+v err=%v", allGenres, err)
	}
	tvGenres, err := store.ListGenres(ctx, tvLib)
	if err != nil || len(tvGenres) != 0 {
		t.Fatalf("ListGenres tvLib expected empty: %+v err=%v", tvGenres, err)
	}

	if err := store.ReplaceItemPeople(ctx, m1ID, []Person{
		{Name: "Christopher Nolan", Type: "Director", TMDBID: "525", ImageURL: "/nolan.jpg", SortOrder: 0},
		{Name: "Leonardo DiCaprio", Role: "Cobb", Type: "Actor", TMDBID: "6193", SortOrder: 1},
	}); err != nil {
		t.Fatalf("ReplaceItemPeople: %v", err)
	}
	people, err := store.ListItemPeople(ctx, m1ID)
	if err != nil || len(people) != 2 || people[0].Name != "Christopher Nolan" || people[1].Role != "Cobb" {
		t.Fatalf("ListItemPeople: %+v err=%v", people, err)
	}
	searchPeople, err := store.ListPeople(ctx, movieLib, "nolan", 10)
	if err != nil || len(searchPeople) != 1 || searchPeople[0].ImageURL != "/nolan.jpg" {
		t.Fatalf("ListPeople search: %+v err=%v", searchPeople, err)
	}

	// Add second movie + TV Series with 2 Seasons & 3 Episodes to test DeleteMissingMediaFiles + orphan cleanup.
	if err := store.UpsertItem(ctx, Item{ID: m2ID, LibraryID: movieLib, ParentID: movieLib, Type: "Movie", Name: "Deleted Movie"}); err != nil {
		t.Fatalf("UpsertItem m2: %v", err)
	}
	if err := store.UpsertMediaFile(ctx, MediaFile{ItemID: m2ID, VFSPath: "/movies/m2.mkv", Fingerprint: "fp-m2", Container: "mkv"}); err != nil {
		t.Fatalf("UpsertMediaFile m2: %v", err)
	}

	seriesID := DeterministicID("series", "/shows/dark")
	s1ID := DeterministicID("season", "/shows/dark/s1")
	s2ID := DeterministicID("season", "/shows/dark/s2")
	e1ID := DeterministicID("ep", "/shows/dark/s01e01.mkv")
	e2ID := DeterministicID("ep", "/shows/dark/s02e01.mkv")

	for _, it := range []Item{
		{ID: seriesID, LibraryID: tvLib, ParentID: tvLib, Type: "Series", Name: "Dark"},
		{ID: s1ID, LibraryID: tvLib, ParentID: seriesID, SeriesID: seriesID, Type: "Season", Name: "Season 1", SeasonNumber: 1},
		{ID: s2ID, LibraryID: tvLib, ParentID: seriesID, SeriesID: seriesID, Type: "Season", Name: "Season 2", SeasonNumber: 2},
		{ID: e1ID, LibraryID: tvLib, ParentID: s1ID, SeriesID: seriesID, SeasonID: s1ID, Type: "Episode", Name: "Secrets", SeasonNumber: 1, EpisodeNumber: 1},
		{ID: e2ID, LibraryID: tvLib, ParentID: s2ID, SeriesID: seriesID, SeasonID: s2ID, Type: "Episode", Name: "Beginnings", SeasonNumber: 2, EpisodeNumber: 1},
	} {
		if err := store.UpsertItem(ctx, it); err != nil {
			t.Fatalf("UpsertItem %s: %v", it.Name, err)
		}
	}
	if err := store.UpsertMediaFile(ctx, MediaFile{ItemID: e1ID, VFSPath: "/shows/dark/s01e01.mkv", Fingerprint: "fp-e1", Container: "mkv"}); err != nil {
		t.Fatalf("UpsertMediaFile e1: %v", err)
	}
	if err := store.UpsertMediaFile(ctx, MediaFile{ItemID: e2ID, VFSPath: "/shows/dark/s02e01.mkv", Fingerprint: "fp-e2", Container: "mkv"}); err != nil {
		t.Fatalf("UpsertMediaFile e2: %v", err)
	}

	// Clean movies library keeping only m1 -> removes m2, does NOT touch TV library.
	removed, err := store.DeleteMissingMediaFiles(ctx, movieLib, []string{"/movies/m1.mkv"})
	if err != nil || removed != 1 {
		t.Fatalf("DeleteMissingMediaFiles movies: removed=%d err=%v", removed, err)
	}
	if _, err := store.GetItem(ctx, m2ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected m2 deleted, got %v", err)
	}
	if _, err := store.GetItem(ctx, m1ID); err != nil {
		t.Fatalf("expected m1 kept, got %v", err)
	}

	// Clean TV library keeping only s02e01 -> removes e1 and orphan Season 1, keeps Series & Season 2.
	removed, err = store.DeleteMissingMediaFiles(ctx, tvLib, []string{"/shows/dark/s02e01.mkv"})
	if err != nil || removed != 1 {
		t.Fatalf("DeleteMissingMediaFiles tv step 1: removed=%d err=%v", removed, err)
	}
	if _, err := store.GetItem(ctx, e1ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected e1 deleted, got %v", err)
	}
	if _, err := store.GetItem(ctx, s1ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected orphan season 1 deleted, got %v", err)
	}
	if _, err := store.GetItem(ctx, s2ID); err != nil {
		t.Fatalf("expected season 2 kept, got %v", err)
	}
	if _, err := store.GetItem(ctx, seriesID); err != nil {
		t.Fatalf("expected series kept while season 2 remains, got %v", err)
	}

	// Clean TV library keeping nothing -> removes e2, orphan Season 2, AND orphan Series.
	removed, err = store.DeleteMissingMediaFiles(ctx, tvLib, nil)
	if err != nil || removed != 1 {
		t.Fatalf("DeleteMissingMediaFiles tv step 2: removed=%d err=%v", removed, err)
	}
	if _, err := store.GetItem(ctx, s2ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected orphan season 2 deleted, got %v", err)
	}
	if _, err := store.GetItem(ctx, seriesID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected orphan series deleted, got %v", err)
	}

	// DeleteItem cascades cleanly.
	if err := store.DeleteItem(ctx, m1ID); err != nil {
		t.Fatalf("DeleteItem m1: %v", err)
	}
	if _, err := store.GetMediaFile(ctx, m1ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected media_file cascaded on DeleteItem, got %v", err)
	}
}

func TestJellyfinQueriesLatestResumeNextUpSimilarFilters(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	user, err := store.EnsureUser(ctx, "viewer", "hash", true)
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	libs, err := store.SyncLibraries(ctx, []Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/movies"}},
		{Name: "TV", CollectionType: "tvshows", VFSPaths: []string{"/tv"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	movieLib, tvLib := libs[0].ID, libs[1].ID

	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// Movies
	mA := DeterministicID("m", "a")
	mB := DeterministicID("m", "b")
	mC := DeterministicID("m", "c")
	movies := []Item{
		{
			ID: mA, LibraryID: movieLib, ParentID: movieLib, Type: "Movie",
			Name: "Alpha", OriginalTitle: "Alpha Origin", SortName: "alpha",
			Year: 2020, PremiereDate: "2020-05-01", CommunityRating: 8.5, OfficialRating: "PG-13",
			RuntimeTicks: 1000, DateCreated: t0,
		},
		{
			ID: mB, LibraryID: movieLib, ParentID: movieLib, Type: "Movie",
			Name: "Beta", OriginalTitle: "流浪地球", SortName: "beta",
			Year: 2023, PremiereDate: "2023-01-22", CommunityRating: 9.2, OfficialRating: "R",
			RuntimeTicks: 2000, DateCreated: t0.Add(2 * time.Hour),
		},
		{
			ID: mC, LibraryID: movieLib, ParentID: movieLib, Type: "Movie",
			Name: "Charlie", SortName: "charlie",
			Year: 2023, PremiereDate: "2023-07-15", CommunityRating: 7.0, OfficialRating: "PG-13",
			RuntimeTicks: 1500, DateCreated: t0.Add(time.Hour),
		},
	}
	for _, it := range movies {
		if err := store.UpsertItem(ctx, it); err != nil {
			t.Fatalf("UpsertItem %s: %v", it.Name, err)
		}
	}
	_ = store.ReplaceItemGenres(ctx, mA, []string{"Sci-Fi", "Thriller"})
	_ = store.ReplaceItemGenres(ctx, mB, []string{"Sci-Fi", "Thriller", "Drama"})
	_ = store.ReplaceItemGenres(ctx, mC, []string{"Comedy"})

	nolanID := DeterministicID("person:tmdb", "525")
	_ = store.ReplaceItemPeople(ctx, mA, []Person{{Name: "Christopher Nolan", Type: "Director", TMDBID: "525"}})
	_ = store.ReplaceItemPeople(ctx, mB, []Person{{Name: "Christopher Nolan", Type: "Director", TMDBID: "525"}})

	// TV Series 1 (2 seasons + specials) & TV Series 2 (unstarted & started tests)
	ser1 := DeterministicID("s", "1")
	ser1S0 := DeterministicID("s", "1-s0")
	ser1S1 := DeterministicID("s", "1-s1")
	ser1S2 := DeterministicID("s", "1-s2")
	ser1S0E1 := DeterministicID("e", "1-0-1")
	ser1S1E1 := DeterministicID("e", "1-1-1")
	ser1S1E2 := DeterministicID("e", "1-1-2")
	ser1S2E1 := DeterministicID("e", "1-2-1")

	ser2 := DeterministicID("s", "2")
	ser2S1 := DeterministicID("s", "2-s1")
	ser2S1E1 := DeterministicID("e", "2-1-1")
	ser2S1E2 := DeterministicID("e", "2-1-2")

	ser3 := DeterministicID("s", "3")
	ser3S1 := DeterministicID("s", "3-s1")
	ser3S1E1 := DeterministicID("e", "3-1-1")

	tvItems := []Item{
		{ID: ser1, LibraryID: tvLib, ParentID: tvLib, Type: "Series", Name: "Show One", SortName: "show one", Year: 2021, DateCreated: t0},
		{ID: ser1S0, LibraryID: tvLib, ParentID: ser1, SeriesID: ser1, Type: "Season", Name: "Specials", SeasonNumber: 0, DateCreated: t0},
		{ID: ser1S1, LibraryID: tvLib, ParentID: ser1, SeriesID: ser1, Type: "Season", Name: "Season 1", SeasonNumber: 1, DateCreated: t0},
		{ID: ser1S2, LibraryID: tvLib, ParentID: ser1, SeriesID: ser1, Type: "Season", Name: "Season 2", SeasonNumber: 2, DateCreated: t0},
		{ID: ser1S0E1, LibraryID: tvLib, ParentID: ser1S0, SeriesID: ser1, SeasonID: ser1S0, Type: "Episode", Name: "Special 1", SeasonNumber: 0, EpisodeNumber: 1, DateCreated: t0},
		{ID: ser1S1E1, LibraryID: tvLib, ParentID: ser1S1, SeriesID: ser1, SeasonID: ser1S1, Type: "Episode", Name: "S1E1", SeasonNumber: 1, EpisodeNumber: 1, RuntimeTicks: 1000, DateCreated: t0},
		{ID: ser1S1E2, LibraryID: tvLib, ParentID: ser1S1, SeriesID: ser1, SeasonID: ser1S1, Type: "Episode", Name: "S1E2", SeasonNumber: 1, EpisodeNumber: 2, RuntimeTicks: 1000, DateCreated: t0.Add(time.Minute)},
		{ID: ser1S2E1, LibraryID: tvLib, ParentID: ser1S2, SeriesID: ser1, SeasonID: ser1S2, Type: "Episode", Name: "S2E1", SeasonNumber: 2, EpisodeNumber: 1, RuntimeTicks: 1000, DateCreated: t0.Add(5 * time.Hour)},

		{ID: ser2, LibraryID: tvLib, ParentID: tvLib, Type: "Series", Name: "Show Two", SortName: "show two", Year: 2022, DateCreated: t0.Add(time.Hour)},
		{ID: ser2S1, LibraryID: tvLib, ParentID: ser2, SeriesID: ser2, Type: "Season", Name: "Season 1", SeasonNumber: 1, DateCreated: t0.Add(time.Hour)},
		{ID: ser2S1E1, LibraryID: tvLib, ParentID: ser2S1, SeriesID: ser2, SeasonID: ser2S1, Type: "Episode", Name: "S2-1E1", SeasonNumber: 1, EpisodeNumber: 1, RuntimeTicks: 1000, DateCreated: t0.Add(time.Hour)},
		{ID: ser2S1E2, LibraryID: tvLib, ParentID: ser2S1, SeriesID: ser2, SeasonID: ser2S1, Type: "Episode", Name: "S2-1E2", SeasonNumber: 1, EpisodeNumber: 2, RuntimeTicks: 1000, DateCreated: t0.Add(2 * time.Hour)},

		{ID: ser3, LibraryID: tvLib, ParentID: tvLib, Type: "Series", Name: "Unstarted Show", SortName: "unstarted show", Year: 2024, DateCreated: t0.Add(3 * time.Hour)},
		{ID: ser3S1, LibraryID: tvLib, ParentID: ser3, SeriesID: ser3, Type: "Season", Name: "Season 1", SeasonNumber: 1, DateCreated: t0.Add(3 * time.Hour)},
		{ID: ser3S1E1, LibraryID: tvLib, ParentID: ser3S1, SeriesID: ser3, SeasonID: ser3S1, Type: "Episode", Name: "S3-1E1", SeasonNumber: 1, EpisodeNumber: 1, RuntimeTicks: 1000, DateCreated: t0.Add(3 * time.Hour)},
	}
	for _, it := range tvItems {
		if err := store.UpsertItem(ctx, it); err != nil {
			t.Fatalf("UpsertItem tv %s: %v", it.Name, err)
		}
	}

	// Mark some user data
	if _, err := store.MarkPlayed(ctx, user.ID, mA, true, t0.Add(10*time.Hour)); err != nil {
		t.Fatalf("MarkPlayed mA: %v", err)
	}
	if _, err := store.MarkFavorite(ctx, user.ID, mB, true); err != nil {
		t.Fatalf("MarkFavorite mB: %v", err)
	}
	if err := store.UpsertUserItemData(ctx, UserItemData{
		UserID: user.ID, ItemID: mB, PlaybackPositionTicks: 500, IsFavorite: true, LastPlayedDate: t0.Add(12 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertUserItemData mB: %v", err)
	}

	// QueryItems tests
	// 1. ParentID non-recursive vs recursive
	directTV, total, err := store.QueryItems(ctx, ItemFilter{ParentID: tvLib, Recursive: false})
	if err != nil || total != 3 || len(directTV) != 3 {
		t.Fatalf("non-recursive tvLib: len=%d total=%d err=%v", len(directTV), total, err)
	}
	recEpisodes, total, err := store.QueryItems(ctx, ItemFilter{ParentID: tvLib, Recursive: true, IncludeTypes: []string{"Episode"}})
	if err != nil || total != 7 || len(recEpisodes) != 7 {
		t.Fatalf("recursive tvLib episodes: len=%d total=%d err=%v", len(recEpisodes), total, err)
	}
	recSeriesEps, total, err := store.QueryItems(ctx, ItemFilter{ParentID: ser1, Recursive: true, ExcludeTypes: []string{"Season"}})
	if err != nil || total != 4 || len(recSeriesEps) != 4 {
		t.Fatalf("recursive ser1 exclude Season: len=%d total=%d err=%v", len(recSeriesEps), total, err)
	}

	// 2. Genres, GenreIDs, Years, PersonIDs, SearchTerm
	sciFi, total, err := store.QueryItems(ctx, ItemFilter{LibraryID: movieLib, Genres: []string{"sci-fi"}, SortBy: "CommunityRating", SortOrder: "Descending"})
	if err != nil || total != 2 || sciFi[0].ID != mB || sciFi[1].ID != mA {
		t.Fatalf("genre+rating query: %+v total=%d err=%v", sciFi, total, err)
	}
	sciFiID := DeterministicID("genre", "sci-fi")
	byGenreID, total, err := store.QueryItems(ctx, ItemFilter{GenreIDs: []string{sciFiID}, Years: []int{2023}})
	if err != nil || total != 1 || byGenreID[0].ID != mB {
		t.Fatalf("genreID+year query: %+v total=%d err=%v", byGenreID, total, err)
	}
	byPerson, total, err := store.QueryItems(ctx, ItemFilter{PersonIDs: []string{nolanID}, SortBy: "PremiereDate", SortOrder: "Ascending"})
	if err != nil || total != 2 || byPerson[0].ID != mA || byPerson[1].ID != mB {
		t.Fatalf("personID+premiereDate query: %+v total=%d err=%v", byPerson, total, err)
	}
	bySearch, total, err := store.QueryItems(ctx, ItemFilter{SearchTerm: "流浪"})
	if err != nil || total != 1 || bySearch[0].ID != mB {
		t.Fatalf("search CJK original_title: %+v total=%d err=%v", bySearch, total, err)
	}
	byIDs, total, err := store.QueryItems(ctx, ItemFilter{IDs: []string{mC, mA}, SortBy: "SortName", SortOrder: "Descending"})
	if err != nil || total != 2 || byIDs[0].ID != mC || byIDs[1].ID != mA {
		t.Fatalf("IDs+SortName DESC: %+v total=%d err=%v", byIDs, total, err)
	}

	// 3. IsPlayed, IsFavorite, OnlyWithPosition, SortBy DatePlayed & Random, Pagination
	playedItems, total, err := store.QueryItems(ctx, ItemFilter{UserID: user.ID, LibraryID: movieLib, IsPlayed: ptrBool(true)})
	if err != nil || total != 1 || playedItems[0].ID != mA {
		t.Fatalf("IsPlayed=true: %+v total=%d err=%v", playedItems, total, err)
	}
	unplayedItems, total, err := store.QueryItems(ctx, ItemFilter{UserID: user.ID, LibraryID: movieLib, IsPlayed: ptrBool(false)})
	if err != nil || total != 2 || len(unplayedItems) != 2 {
		t.Fatalf("IsPlayed=false: len=%d total=%d err=%v", len(unplayedItems), total, err)
	}
	favItems, total, err := store.QueryItems(ctx, ItemFilter{UserID: user.ID, IsFavorite: ptrBool(true)})
	if err != nil || total != 1 || favItems[0].ID != mB {
		t.Fatalf("IsFavorite=true: %+v total=%d err=%v", favItems, total, err)
	}
	posItems, total, err := store.QueryItems(ctx, ItemFilter{UserID: user.ID, OnlyWithPosition: true, SortBy: "DatePlayed", SortOrder: "Descending"})
	if err != nil || total != 1 || posItems[0].ID != mB {
		t.Fatalf("OnlyWithPosition: %+v total=%d err=%v", posItems, total, err)
	}
	paged, total, err := store.QueryItems(ctx, ItemFilter{LibraryID: movieLib, SortBy: "SortName", SortOrder: "Ascending", StartIndex: 1, Limit: 1})
	if err != nil || total != 3 || len(paged) != 1 || paged[0].ID != mB {
		t.Fatalf("pagination: %+v total=%d err=%v", paged, total, err)
	}
	randItems, total, err := store.QueryItems(ctx, ItemFilter{LibraryID: movieLib, SortBy: "Random", Limit: 2})
	if err != nil || total != 3 || len(randItems) != 2 {
		t.Fatalf("random sort: len=%d total=%d err=%v", len(randItems), total, err)
	}

	// GetLatestItems
	latestMovies, err := store.GetLatestItems(ctx, user.ID, movieLib, 2)
	if err != nil || len(latestMovies) != 2 || latestMovies[0].ID != mB || latestMovies[1].ID != mC {
		t.Fatalf("GetLatestItems movies: %+v err=%v", latestMovies, err)
	}
	// Show One has newest episode (t0+5h), so it must rank ahead of Unstarted Show (t0+3h) and Show Two (t0+2h).
	latestTV, err := store.GetLatestItems(ctx, user.ID, tvLib, 3)
	if err != nil || len(latestTV) != 3 || latestTV[0].ID != ser1 || latestTV[1].ID != ser3 || latestTV[2].ID != ser2 {
		t.Fatalf("GetLatestItems tv: %+v err=%v", latestTV, err)
	}

	// GetResumeItems: add an in-progress episode newer than mB, and a played item with position (should be excluded).
	if err := store.UpsertUserItemData(ctx, UserItemData{
		UserID: user.ID, ItemID: ser1S1E2, PlaybackPositionTicks: 300, LastPlayedDate: t0.Add(15 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertUserItemData ser1S1E2: %v", err)
	}
	resume, err := store.GetResumeItems(ctx, user.ID, 10)
	if err != nil || len(resume) != 2 || resume[0].ID != ser1S1E2 || resume[1].ID != mB {
		t.Fatalf("GetResumeItems: %+v err=%v", resume, err)
	}

	// GetNextUp:
	// - Show One: S1E1 and S1E2 played -> next up crosses season boundary to S2E1!
	// - Show Two: S1E1 played more recently -> Show Two S1E2 ranks first!
	// - Show Three: unstarted -> excluded from home NextUp, returned when seriesID=ser3!
	_, _ = store.MarkPlayed(ctx, user.ID, ser1S1E1, true, t0.Add(20*time.Hour))
	_, _ = store.MarkPlayed(ctx, user.ID, ser1S1E2, true, t0.Add(21*time.Hour))
	_, _ = store.MarkPlayed(ctx, user.ID, ser2S1E1, true, t0.Add(22*time.Hour))

	homeNextUp, err := store.GetNextUp(ctx, user.ID, "", 10)
	if err != nil || len(homeNextUp) != 2 {
		t.Fatalf("GetNextUp home: %+v err=%v", homeNextUp, err)
	}
	if homeNextUp[0].ID != ser2S1E2 || homeNextUp[1].ID != ser1S2E1 {
		t.Fatalf("GetNextUp home order mismatch: got [%s, %s], want [%s, %s]", homeNextUp[0].ID, homeNextUp[1].ID, ser2S1E2, ser1S2E1)
	}

	ser3Next, err := store.GetNextUp(ctx, user.ID, ser3, 10)
	if err != nil || len(ser3Next) != 1 || ser3Next[0].ID != ser3S1E1 {
		t.Fatalf("GetNextUp unstarted series: %+v err=%v", ser3Next, err)
	}

	// Mark Show Two S1E2 played -> Show Two is fully watched and leaves NextUp.
	_, _ = store.MarkPlayed(ctx, user.ID, ser2S1E2, true, t0.Add(23*time.Hour))
	homeNextUp2, err := store.GetNextUp(ctx, user.ID, "", 10)
	if err != nil || len(homeNextUp2) != 1 || homeNextUp2[0].ID != ser1S2E1 {
		t.Fatalf("GetNextUp after completing ser2: %+v err=%v", homeNextUp2, err)
	}

	// GetSimilarItems: mA shares 2 genres with mB and 0 with mC.
	similar, err := store.GetSimilarItems(ctx, mA, 5)
	if err != nil || len(similar) != 2 || similar[0].ID != mB || similar[1].ID != mC {
		t.Fatalf("GetSimilarItems(mA): %+v err=%v", similar, err)
	}

	// GetFilters
	filters, err := store.GetFilters(ctx, movieLib, []string{"Movie"})
	if err != nil {
		t.Fatalf("GetFilters: %v", err)
	}
	if len(filters.Genres) != 4 || filters.Genres[0] != "Comedy" || filters.Genres[3] != "Thriller" {
		t.Fatalf("unexpected filter genres: %+v", filters.Genres)
	}
	if len(filters.OfficialRatings) != 2 || filters.OfficialRatings[0] != "PG-13" || filters.OfficialRatings[1] != "R" {
		t.Fatalf("unexpected filter ratings: %+v", filters.OfficialRatings)
	}
	if len(filters.Years) != 2 || filters.Years[0] != 2023 || filters.Years[1] != 2020 {
		t.Fatalf("unexpected filter years: %+v", filters.Years)
	}
}

func TestUserItemDataPlaybackProgressAndDisplayPreferences(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	user, err := store.EnsureUser(ctx, "player", "hash", false)
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	libs, err := store.SyncLibraries(ctx, []Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/movies"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	movieID := DeterministicID("m", "progress")
	if err := store.UpsertItem(ctx, Item{
		ID:           movieID,
		LibraryID:    libs[0].ID,
		ParentID:     libs[0].ID,
		Type:         "Movie",
		Name:         "Progress Movie",
		RuntimeTicks: 10_000,
	}); err != nil {
		t.Fatalf("UpsertItem: %v", err)
	}

	// Default zero data when untouched.
	d0, err := store.GetUserItemData(ctx, user.ID, movieID)
	if err != nil || d0.Played || d0.IsFavorite || d0.PlayCount != 0 || d0.PlaybackPositionTicks != 0 {
		t.Fatalf("expected zero UserItemData, got %+v err=%v", d0, err)
	}

	// Mid-playback progress (fallback to item's RuntimeTicks = 10_000).
	d1, err := store.UpdatePlaybackProgress(ctx, user.ID, movieID, 4_000, 0, false)
	if err != nil || d1.Played || d1.PlaybackPositionTicks != 4_000 || d1.LastPlayedDate.IsZero() {
		t.Fatalf("mid-playback progress: %+v err=%v", d1, err)
	}

	// >= 90% while still playing marks played and keeps position until stopped.
	d2, err := store.UpdatePlaybackProgress(ctx, user.ID, movieID, 9_200, 0, false)
	if err != nil || !d2.Played || d2.PlayCount != 1 || d2.PlaybackPositionTicks != 9_200 {
		t.Fatalf("92%% playing progress: %+v err=%v", d2, err)
	}

	// Stopped at >= 90% resets PlaybackPositionTicks to 0 and does not double-increment PlayCount.
	d3, err := store.UpdatePlaybackProgress(ctx, user.ID, movieID, 9_500, 10_000, true)
	if err != nil || !d3.Played || d3.PlayCount != 1 || d3.PlaybackPositionTicks != 0 {
		t.Fatalf("95%% stopped progress: %+v err=%v", d3, err)
	}

	// MarkFavorite preserves played status.
	d4, err := store.MarkFavorite(ctx, user.ID, movieID, true)
	if err != nil || !d4.IsFavorite || !d4.Played {
		t.Fatalf("MarkFavorite: %+v err=%v", d4, err)
	}

	// MarkPlayed(false) clears played/count/position but preserves favorite.
	d5, err := store.MarkPlayed(ctx, user.ID, movieID, false, time.Time{})
	if err != nil || d5.Played || d5.PlayCount != 0 || !d5.IsFavorite {
		t.Fatalf("MarkPlayed(false): %+v err=%v", d5, err)
	}

	// Batch map fetch.
	dataMap, err := store.GetUserItemDataMap(ctx, user.ID, []string{movieID, DeterministicID("m", "nonexistent")})
	if err != nil || len(dataMap) != 1 || !dataMap[movieID].IsFavorite {
		t.Fatalf("GetUserItemDataMap: %+v err=%v", dataMap, err)
	}

	// DisplayPreferences
	emptyPrefs, err := store.GetDisplayPreferences(ctx, user.ID, "jellyfin-vue", "usersettings")
	if err != nil || len(emptyPrefs) != 0 {
		t.Fatalf("GetDisplayPreferences empty: %+v err=%v", emptyPrefs, err)
	}
	if err := store.SaveDisplayPreferences(ctx, user.ID, "jellyfin-vue", "usersettings", map[string]string{
		"theme":  "dark",
		"locale": "zh-CN",
	}); err != nil {
		t.Fatalf("SaveDisplayPreferences: %v", err)
	}
	gotPrefs, err := store.GetDisplayPreferences(ctx, user.ID, "jellyfin-vue", "usersettings")
	if err != nil || gotPrefs["theme"] != "dark" || gotPrefs["locale"] != "zh-CN" {
		t.Fatalf("GetDisplayPreferences saved: %+v err=%v", gotPrefs, err)
	}
	// Different client namespace is isolated.
	otherPrefs, err := store.GetDisplayPreferences(ctx, user.ID, "findroid", "usersettings")
	if err != nil || len(otherPrefs) != 0 {
		t.Fatalf("GetDisplayPreferences isolated client: %+v err=%v", otherPrefs, err)
	}
}

func TestIdempotentMigrationFromLegacySchema(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	legacySchema := `
	CREATE TABLE libraries (
		id TEXT PRIMARY KEY,
		name TEXT UNIQUE NOT NULL,
		collection_type TEXT NOT NULL,
		vfs_paths_json TEXT NOT NULL,
		created_at TEXT NOT NULL
	);
	CREATE TABLE items (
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
		date_created TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);
	CREATE TABLE images (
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
		UNIQUE(item_id, image_type, image_index)
	);
	`
	if _, err := rawDB.Exec(legacySchema); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}

	libID := DeterministicID("library", "Legacy Movies")
	itemID := DeterministicID("item", "/legacy/movie.mkv")
	imgID := DeterministicID("image", itemID+":primary:0")
	now := "2026-01-01T00:00:00.000000000Z"

	if _, err := rawDB.Exec(
		`INSERT INTO libraries(id, name, collection_type, vfs_paths_json, created_at) VALUES(?, ?, ?, ?, ?)`,
		libID, "Legacy Movies", "movies", `["/legacy"]`, now,
	); err != nil {
		t.Fatalf("insert legacy library: %v", err)
	}
	if _, err := rawDB.Exec(
		`INSERT INTO items(id, library_id, parent_id, type, name, sort_name, date_created, updated_at) VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		itemID, libID, libID, "Movie", "Legacy Movie", "legacy movie", now, now,
	); err != nil {
		t.Fatalf("insert legacy item: %v", err)
	}
	if _, err := rawDB.Exec(
		`INSERT INTO images(id, item_id, image_type, image_index, tag, source_type, source_ref) VALUES(?, ?, ?, ?, ?, ?, ?)`,
		imgID, itemID, "Primary", 0, "tag-legacy", "vfs", "/legacy/poster.jpg",
	); err != nil {
		t.Fatalf("insert legacy image: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	// Open twice to verify migration is idempotent and preserves all existing data.
	for attempt := 1; attempt <= 2; attempt++ {
		store, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open(attempt %d): %v", attempt, err)
		}

		lib, err := store.GetLibrary(ctx, libID)
		if err != nil {
			t.Fatalf("GetLibrary(attempt %d): %v", attempt, err)
		}
		if lib.Name != "Legacy Movies" || lib.Source != LibrarySourceConfig || lib.ScanConcurrency != 2 {
			t.Fatalf("unexpected migrated library: %+v", lib)
		}

		it, err := store.GetItem(ctx, itemID)
		if err != nil {
			t.Fatalf("GetItem(attempt %d): %v", attempt, err)
		}
		if it.Name != "Legacy Movie" || len(it.LockedFields) != 0 || it.MetadataSource != "" {
			t.Fatalf("unexpected migrated item: %+v", it)
		}

		img, err := store.GetImage(ctx, itemID, "Primary", 0)
		if err != nil {
			t.Fatalf("GetImage(attempt %d): %v", attempt, err)
		}
		if img.Tag != "tag-legacy" || img.IsLocked {
			t.Fatalf("unexpected migrated image: %+v", img)
		}

		if attempt == 1 {
			if err := store.UpsertIgnoredPath(ctx, IgnoredPath{VFSPath: "/legacy/skip.mkv", LibraryID: libID, Reason: "corrupt"}); err != nil {
				t.Fatalf("UpsertIgnoredPath after migration: %v", err)
			}
			if err := store.UpsertScanError(ctx, ScanError{VFSPath: "/legacy/err.mkv", LibraryID: libID, Stage: "probe", Message: "boom"}); err != nil {
				t.Fatalf("UpsertScanError after migration: %v", err)
			}
		} else {
			ignored, err := store.IsPathIgnored(ctx, "/legacy/skip.mkv")
			if err != nil || !ignored {
				t.Fatalf("expected ignored path persisted across reopen, ignored=%v err=%v", ignored, err)
			}
			errs, err := store.ListScanErrors(ctx, libID)
			if err != nil || len(errs) != 1 || errs[0].Message != "boom" {
				t.Fatalf("expected scan error persisted across reopen, got %+v err=%v", errs, err)
			}
		}

		if err := store.Close(); err != nil {
			t.Fatalf("Close(attempt %d): %v", attempt, err)
		}
	}
}

func TestPanelLibrariesAndNixOSSafeSync(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	// 1. Sync initial config libraries.
	synced, err := store.SyncLibraries(ctx, []Library{
		{Name: "Config Movies", CollectionType: "movies", VFSPaths: []string{"/od/movies"}, ScanConcurrency: 4},
		{Name: "Config Removed", CollectionType: "tvshows", VFSPaths: []string{"/od/old"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries initial: %v", err)
	}
	if len(synced) != 2 || synced[0].Source != LibrarySourceConfig || synced[0].ScanConcurrency != 4 || synced[1].ScanConcurrency != 2 {
		t.Fatalf("unexpected synced config libs: %+v", synced)
	}
	cfgMoviesID := synced[0].ID
	cfgRemovedID := synced[1].ID

	// 2. Create panel-managed libraries; verify source='panel' and concurrency clamping (1..8, default 2).
	animeLib, err := store.CreateLibrary(ctx, Library{
		Name:            "Anime",
		CollectionType:  "tvshows",
		VFSPaths:        []string{"/189/anime/", "/189/anime"},
		ScanConcurrency: 99,
	})
	if err != nil {
		t.Fatalf("CreateLibrary Anime: %v", err)
	}
	if animeLib.Source != LibrarySourcePanel || animeLib.ScanConcurrency != 8 || len(animeLib.VFSPaths) != 1 || animeLib.VFSPaths[0] != "/189/anime" {
		t.Fatalf("unexpected Anime library: %+v", animeLib)
	}

	docuLib, err := store.CreateLibrary(ctx, Library{
		Name:            "Documentaries",
		CollectionType:  "movies",
		VFSPaths:        []string{"/gd/docs"},
		ScanConcurrency: 0,
	})
	if err != nil {
		t.Fatalf("CreateLibrary Documentaries: %v", err)
	}
	if docuLib.Source != LibrarySourcePanel || docuLib.ScanConcurrency != 2 {
		t.Fatalf("unexpected Documentaries library: %+v", docuLib)
	}

	// Reject invalid collection type.
	if _, err := store.CreateLibrary(ctx, Library{Name: "Music", CollectionType: "music"}); err == nil {
		t.Fatal("expected error for invalid collection_type")
	}

	// Insert items under panel library & soon-to-be-removed config library.
	animeItemID := DeterministicID("item", "/189/anime/show")
	if err := store.UpsertItem(ctx, Item{
		ID: animeItemID, LibraryID: animeLib.ID, ParentID: animeLib.ID, Type: "Series", Name: "Frieren",
	}); err != nil {
		t.Fatalf("UpsertItem anime: %v", err)
	}
	oldItemID := DeterministicID("item", "/od/old/show")
	if err := store.UpsertItem(ctx, Item{
		ID: oldItemID, LibraryID: cfgRemovedID, ParentID: cfgRemovedID, Type: "Series", Name: "Old Show",
	}); err != nil {
		t.Fatalf("UpsertItem old: %v", err)
	}

	// 3. Re-sync config libraries removing "Config Removed" and colliding on "Anime" name.
	//    CRITICAL: "Config Removed" MUST be pruned, while "Anime" & "Documentaries" (source='panel')
	//    and their items MUST NEVER be deleted or overwritten!
	if _, err := store.SyncLibraries(ctx, []Library{
		{Name: "Config Movies", CollectionType: "movies", VFSPaths: []string{"/od/movies", "/189/movies"}, ScanConcurrency: 3},
		{Name: "Anime", CollectionType: "movies", VFSPaths: []string{"/should/not/overwrite"}},
	}); err != nil {
		t.Fatalf("SyncLibraries resync: %v", err)
	}

	if _, err := store.GetLibrary(ctx, cfgRemovedID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected removed config library to be pruned, got %v", err)
	}
	if _, err := store.GetItem(ctx, oldItemID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected item under removed config library to cascade-delete, got %v", err)
	}

	animeAfter, err := store.GetLibrary(ctx, animeLib.ID)
	if err != nil {
		t.Fatalf("GetLibrary Anime after sync: %v", err)
	}
	if animeAfter.Source != LibrarySourcePanel || animeAfter.CollectionType != "tvshows" || len(animeAfter.VFSPaths) != 1 || animeAfter.VFSPaths[0] != "/189/anime" {
		t.Fatalf("panel library Anime was mutated by SyncLibraries: %+v", animeAfter)
	}
	if _, err := store.GetItem(ctx, animeItemID); err != nil {
		t.Fatalf("expected panel library item to survive SyncLibraries, got %v", err)
	}

	// 4. Config library read-only protections on UpdateLibrary and DeleteLibrary.
	if _, err := store.UpdateLibrary(ctx, cfgMoviesID, "Renamed", nil, 4); !errors.Is(err, ErrConfigLibraryReadOnly) {
		t.Fatalf("expected ErrConfigLibraryReadOnly on UpdateLibrary(config), got %v", err)
	}
	if err := store.DeleteLibrary(ctx, cfgMoviesID); !errors.Is(err, ErrConfigLibraryReadOnly) {
		t.Fatalf("expected ErrConfigLibraryReadOnly on DeleteLibrary(config), got %v", err)
	}

	// 5. Update panel library.
	updatedAnime, err := store.UpdateLibrary(ctx, animeLib.ID, "Anime HD", []string{"/189/anime", "/gd/anime"}, 6)
	if err != nil {
		t.Fatalf("UpdateLibrary Anime: %v", err)
	}
	if updatedAnime.Name != "Anime HD" || updatedAnime.CollectionType != "tvshows" || len(updatedAnime.VFSPaths) != 2 || updatedAnime.ScanConcurrency != 6 {
		t.Fatalf("unexpected updated panel library: %+v", updatedAnime)
	}
	if _, err := store.UpdateLibrary(ctx, DeterministicID("missing", "lib"), "X", nil, 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on UpdateLibrary(missing), got %v", err)
	}

	// 6. SyncLibraries(nil) removes all config libraries while keeping panel libraries intact.
	if _, err := store.SyncLibraries(ctx, nil); err != nil {
		t.Fatalf("SyncLibraries(nil): %v", err)
	}
	if _, err := store.GetLibrary(ctx, cfgMoviesID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected config library pruned on SyncLibraries(nil), got %v", err)
	}
	remaining, err := store.ListLibraries(ctx)
	if err != nil || len(remaining) != 2 {
		t.Fatalf("expected 2 panel libraries remaining after SyncLibraries(nil), got %+v err=%v", remaining, err)
	}

	// 7. Delete panel library cleans up library, items, and scan_errors.
	if err := store.UpsertScanError(ctx, ScanError{VFSPath: "/gd/docs/bad.mkv", LibraryID: docuLib.ID, Stage: "probe", Message: "err"}); err != nil {
		t.Fatalf("UpsertScanError: %v", err)
	}
	if err := store.DeleteLibrary(ctx, docuLib.ID); err != nil {
		t.Fatalf("DeleteLibrary docu: %v", err)
	}
	if _, err := store.GetLibrary(ctx, docuLib.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected docu deleted, got %v", err)
	}
	docuErrs, err := store.ListScanErrors(ctx, docuLib.ID)
	if err != nil || len(docuErrs) != 0 {
		t.Fatalf("expected docu scan errors cleared on delete, got %+v err=%v", docuErrs, err)
	}
}

func TestIgnoredPathsAndScanErrors(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	libA := DeterministicID("library", "A")
	libB := DeterministicID("library", "B")
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// Ignored paths
	if err := store.UpsertIgnoredPath(ctx, IgnoredPath{
		VFSPath:   "/189/movies/bad_dir/",
		LibraryID: libA,
		Reason:    "InfoSecurityErrorCode",
		CreatedAt: t0,
	}); err != nil {
		t.Fatalf("UpsertIgnoredPath dir: %v", err)
	}
	if err := store.UpsertIgnoredPath(ctx, IgnoredPath{
		VFSPath:   "/189/movies/100%_sample.mkv",
		LibraryID: libA,
		Reason:    "sample file",
		CreatedAt: t0.Add(time.Minute),
	}); err != nil {
		t.Fatalf("UpsertIgnoredPath file: %v", err)
	}

	list, err := store.ListIgnoredPaths(ctx)
	if err != nil || len(list) != 2 || list[0].VFSPath != "/189/movies/100%_sample.mkv" || list[1].VFSPath != "/189/movies/bad_dir" {
		t.Fatalf("ListIgnoredPaths: %+v err=%v", list, err)
	}

	set, err := store.ListIgnoredPathSet(ctx)
	if err != nil || len(set) != 2 {
		t.Fatalf("ListIgnoredPathSet: %+v err=%v", set, err)
	}
	if _, ok := set["/189/movies/bad_dir"]; !ok {
		t.Fatalf("expected normalized /189/movies/bad_dir in set: %+v", set)
	}

	cases := []struct {
		path string
		want bool
	}{
		{"/189/movies/bad_dir", true},
		{"/189/movies/bad_dir/video.mkv", true},
		{"/189/movies/bad_dir2/video.mkv", false},
		{"/189/movies/100%_sample.mkv", true},
		{"/189/movies/100X_sample.mkv", false},
		{"/189/movies/ok.mkv", false},
	}
	for _, tc := range cases {
		got, err := store.IsPathIgnored(ctx, tc.path)
		if err != nil || got != tc.want {
			t.Fatalf("IsPathIgnored(%q) = (%v, %v), want %v", tc.path, got, err, tc.want)
		}
	}

	if err := store.DeleteIgnoredPath(ctx, "/189/movies/bad_dir/"); err != nil {
		t.Fatalf("DeleteIgnoredPath: %v", err)
	}
	if got, err := store.IsPathIgnored(ctx, "/189/movies/bad_dir/video.mkv"); err != nil || got {
		t.Fatalf("expected path no longer ignored after delete, got=%v err=%v", got, err)
	}

	// Scan errors
	if err := store.UpsertScanError(ctx, ScanError{
		VFSPath: "/189/a/corrupt.mkv", LibraryID: libA, Stage: "probe", Message: "eof", LastSeen: t0,
	}); err != nil {
		t.Fatalf("UpsertScanError a1: %v", err)
	}
	if err := store.UpsertScanError(ctx, ScanError{
		VFSPath: "/189/a/corrupt.mkv", LibraryID: libA, Stage: "probe", Message: "ffprobe timeout", LastSeen: t0.Add(2 * time.Minute),
	}); err != nil {
		t.Fatalf("UpsertScanError a1 update: %v", err)
	}
	if err := store.UpsertScanError(ctx, ScanError{
		VFSPath: "/189/b/blocked.mkv", LibraryID: libB, Stage: "stat", Message: "InfoSecurityErrorCode", LastSeen: t0.Add(time.Minute),
	}); err != nil {
		t.Fatalf("UpsertScanError b1: %v", err)
	}

	allErrs, err := store.ListScanErrors(ctx, "")
	if err != nil || len(allErrs) != 2 || allErrs[0].VFSPath != "/189/a/corrupt.mkv" || allErrs[0].Message != "ffprobe timeout" {
		t.Fatalf("ListScanErrors all: %+v err=%v", allErrs, err)
	}
	libBErrs, err := store.ListScanErrors(ctx, libB)
	if err != nil || len(libBErrs) != 1 || libBErrs[0].VFSPath != "/189/b/blocked.mkv" {
		t.Fatalf("ListScanErrors libB: %+v err=%v", libBErrs, err)
	}

	if err := store.DeleteScanError(ctx, "/189/a/corrupt.mkv"); err != nil {
		t.Fatalf("DeleteScanError: %v", err)
	}
	if err := store.ClearLibraryScanErrors(ctx, libB); err != nil {
		t.Fatalf("ClearLibraryScanErrors: %v", err)
	}
	emptyErrs, err := store.ListScanErrors(ctx, "")
	if err != nil || len(emptyErrs) != 0 {
		t.Fatalf("expected 0 scan errors after clear, got %+v err=%v", emptyErrs, err)
	}
}

func TestLockedFieldsMetadataUpdateSubtitlesAndLockedImages(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	libs, err := store.SyncLibraries(ctx, []Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/movies"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	libID := libs[0].ID
	itemID := DeterministicID("item", "/movies/blade_runner.mkv")

	if err := store.UpsertItem(ctx, Item{
		ID:             itemID,
		LibraryID:      libID,
		ParentID:       libID,
		Type:           "Movie",
		Name:           "Blade Runner",
		SortName:       "blade runner",
		Overview:       "Original overview",
		Year:           1982,
		LockedFields:   []string{" Overview ", "OVERVIEW", ""},
		MetadataSource: "nfo",
	}); err != nil {
		t.Fatalf("UpsertItem: %v", err)
	}

	got, err := store.GetItem(ctx, itemID)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if !reflect.DeepEqual(got.LockedFields, []string{"overview"}) || got.MetadataSource != "nfo" || !got.HasLockedField("OVERVIEW") {
		t.Fatalf("unexpected initial item lock/source: %+v", got)
	}

	// Partial metadata patch merges edited fields into locked_fields and sets metadata_source="manual".
	patched, err := store.UpdateItemMetadata(ctx, itemID, ItemMetadataPatch{
		Name:           ptrString("Blade Runner: The Final Cut"),
		Year:           ptrInt(2007),
		OfficialRating: ptrString("R"),
		Genres:         ptrStrings([]string{"Sci-Fi", "Neo-Noir"}),
	})
	if err != nil {
		t.Fatalf("UpdateItemMetadata patch 1: %v", err)
	}
	wantLocks1 := []string{"genres", "name", "official_rating", "overview", "year"}
	if patched.Name != "Blade Runner: The Final Cut" || patched.Year != 2007 || patched.OfficialRating != "R" ||
		patched.MetadataSource != "manual" || !reflect.DeepEqual(patched.LockedFields, wantLocks1) {
		t.Fatalf("unexpected patched item 1: %+v", patched)
	}
	genres, err := store.ListItemGenres(ctx, itemID)
	if err != nil || len(genres) != 2 {
		t.Fatalf("expected 2 genres after metadata patch, got %+v err=%v", genres, err)
	}

	// Explicit LockedFields replaces lock list.
	patched2, err := store.UpdateItemMetadata(ctx, itemID, ItemMetadataPatch{
		CommunityRating: ptrFloat64(8.9),
		LockedFields:    ptrStrings([]string{"Name", "community_rating"}),
	})
	if err != nil {
		t.Fatalf("UpdateItemMetadata explicit locks: %v", err)
	}
	if patched2.CommunityRating != 8.9 || !reflect.DeepEqual(patched2.LockedFields, []string{"community_rating", "name"}) {
		t.Fatalf("unexpected explicit locked_fields: %+v", patched2)
	}

	// UnlockAll clears all locked fields.
	unlocked, err := store.UpdateItemMetadata(ctx, itemID, ItemMetadataPatch{UnlockAll: true})
	if err != nil {
		t.Fatalf("UpdateItemMetadata UnlockAll: %v", err)
	}
	if len(unlocked.LockedFields) != 0 {
		t.Fatalf("expected empty LockedFields after UnlockAll, got %+v", unlocked.LockedFields)
	}

	if _, err := store.UpdateItemMetadata(ctx, DeterministicID("missing", "item"), ItemMetadataPatch{Name: ptrString("X")}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing item, got %v", err)
	}

	// UpdateSubtitle
	if err := store.ReplaceSubtitles(ctx, itemID, []Subtitle{
		{StreamIndex: 2, VFSPath: "/movies/blade_runner.srt", Format: "srt", Language: "und", Title: "Unknown"},
	}); err != nil {
		t.Fatalf("ReplaceSubtitles: %v", err)
	}
	subs, err := store.ListSubtitles(ctx, itemID)
	if err != nil || len(subs) != 1 {
		t.Fatalf("ListSubtitles: %+v err=%v", subs, err)
	}
	updatedSub, err := store.UpdateSubtitle(ctx, subs[0].ID, SubtitlePatch{
		Language:  ptrString("zho"),
		Title:     ptrString("Chinese Simplified"),
		IsDefault: ptrBool(true),
		IsForced:  ptrBool(true),
	})
	if err != nil {
		t.Fatalf("UpdateSubtitle: %v", err)
	}
	if updatedSub.Language != "zho" || updatedSub.Title != "Chinese Simplified" || !updatedSub.IsDefault || !updatedSub.IsForced {
		t.Fatalf("unexpected updated subtitle: %+v", updatedSub)
	}
	if _, err := store.UpdateSubtitle(ctx, DeterministicID("missing", "sub"), SubtitlePatch{Language: ptrString("eng")}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing subtitle, got %v", err)
	}

	// Locked image preservation
	if err := store.UpsertImage(ctx, Image{
		ItemID:     itemID,
		ImageType:  "Primary",
		ImageIndex: 0,
		Tag:        "tag-vfs-1",
		SourceType: "vfs",
		SourceRef:  "/movies/poster.jpg",
		LocalPath:  "/cache/images/vfs1.jpg",
	}); err != nil {
		t.Fatalf("UpsertImage initial unlocked: %v", err)
	}

	// Lock custom Primary image via force=true.
	if err := store.UpsertImageLocked(ctx, Image{
		ItemID:     itemID,
		ImageType:  "Primary",
		ImageIndex: 0,
		Tag:        "tag-custom",
		SourceType: "custom",
		SourceRef:  "custom/poster.png",
		LocalPath:  "/cache/images/custom/poster.png",
		IsLocked:   true,
	}, true); err != nil {
		t.Fatalf("UpsertImageLocked custom: %v", err)
	}

	// Scanner tries to overwrite with UpsertImage -> MUST be skipped!
	if err := store.UpsertImage(ctx, Image{
		ItemID:     itemID,
		ImageType:  "primary",
		ImageIndex: 0,
		Tag:        "tag-scanner-overwrite",
		SourceType: "tmdb",
		SourceRef:  "/tmdb.jpg",
		LocalPath:  "/cache/images/tmdb.jpg",
	}); err != nil {
		t.Fatalf("UpsertImage against locked slot: %v", err)
	}
	imgAfter, err := store.GetImage(ctx, itemID, "Primary", 0)
	if err != nil {
		t.Fatalf("GetImage locked: %v", err)
	}
	if !imgAfter.IsLocked || imgAfter.Tag != "tag-custom" || imgAfter.SourceType != "custom" || imgAfter.LocalPath != "/cache/images/custom/poster.png" {
		t.Fatalf("locked image was overwritten: %+v", imgAfter)
	}

	// Unlocked Backdrop slot can still be written normally.
	if err := store.UpsertImage(ctx, Image{
		ItemID:     itemID,
		ImageType:  "Backdrop",
		ImageIndex: 0,
		Tag:        "bg-1",
		SourceType: "vfs",
		SourceRef:  "/movies/fanart.jpg",
	}); err != nil {
		t.Fatalf("UpsertImage backdrop: %v", err)
	}

	// Force overwrite unlocks and replaces Primary image.
	if err := store.UpsertImageLocked(ctx, Image{
		ItemID:     itemID,
		ImageType:  "Primary",
		ImageIndex: 0,
		Tag:        "tag-forced-unlock",
		SourceType: "vfs",
		SourceRef:  "/movies/poster2.jpg",
		IsLocked:   false,
	}, true); err != nil {
		t.Fatalf("UpsertImageLocked force unlock: %v", err)
	}
	imgUnlocked, err := store.GetImage(ctx, itemID, "Primary", 0)
	if err != nil || imgUnlocked.IsLocked || imgUnlocked.Tag != "tag-forced-unlock" {
		t.Fatalf("expected unlocked replacement, got %+v err=%v", imgUnlocked, err)
	}
}

func TestAdminQueriesStatsSessionsAndMaps(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	user, err := store.EnsureUser(ctx, "admin", "hash", true)
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	libs, err := store.SyncLibraries(ctx, []Library{
		{Name: "Movies", CollectionType: "movies", VFSPaths: []string{"/movies"}},
		{Name: "TV", CollectionType: "tvshows", VFSPaths: []string{"/tv"}},
	})
	if err != nil {
		t.Fatalf("SyncLibraries: %v", err)
	}
	movieLib, tvLib := libs[0].ID, libs[1].ID

	// Movie 1: Complete, has Primary (unlocked) & Backdrop, 2 subtitles, 1 person with local image.
	m1 := DeterministicID("item", "/movies/complete.mkv")
	// Movie 2: Missing Primary image, incomplete (no overview), locked via locked_fields.
	m2 := DeterministicID("item", "/movies/incomplete.mkv")
	// Series 1: Complete metadata, has locked Primary image, 1 Season, 1 Episode (with overview, year=0).
	ser1 := DeterministicID("item", "/tv/show")
	sn1 := DeterministicID("item", "/tv/show/s1")
	ep1 := DeterministicID("item", "/tv/show/s01e01.mkv")

	for _, it := range []Item{
		{ID: m1, LibraryID: movieLib, ParentID: movieLib, Type: "Movie", Name: "Alpha Movie", SortName: "alpha", Overview: "Full plot", Year: 2022, RuntimeTicks: 7200_0000000},
		{ID: m2, LibraryID: movieLib, ParentID: movieLib, Type: "Movie", Name: "Beta Missing", SortName: "beta", Overview: "", Year: 2023, LockedFields: []string{"name"}, MetadataSource: "manual"},
		{ID: ser1, LibraryID: tvLib, ParentID: tvLib, Type: "Series", Name: "Gamma Show", SortName: "gamma", Overview: "Show overview", Year: 2021},
		{ID: sn1, LibraryID: tvLib, ParentID: ser1, SeriesID: ser1, Type: "Season", Name: "Season 1", SortName: "season 1", Overview: "S1 overview", SeasonNumber: 1},
		{ID: ep1, LibraryID: tvLib, ParentID: sn1, SeriesID: ser1, SeasonID: sn1, Type: "Episode", Name: "Pilot", SortName: "pilot", Overview: "Pilot overview", SeasonNumber: 1, EpisodeNumber: 1},
	} {
		if err := store.UpsertItem(ctx, it); err != nil {
			t.Fatalf("UpsertItem %s: %v", it.Name, err)
		}
	}

	if err := store.UpsertMediaFile(ctx, MediaFile{ItemID: m1, VFSPath: "/movies/complete.mkv", Fingerprint: "fp1", Container: "mkv", Size: 4096}); err != nil {
		t.Fatalf("UpsertMediaFile m1: %v", err)
	}
	if err := store.UpsertMediaFile(ctx, MediaFile{ItemID: m2, VFSPath: "/movies/incomplete.mkv", Fingerprint: "fp2", Container: "mp4", Size: 2048}); err != nil {
		t.Fatalf("UpsertMediaFile m2: %v", err)
	}
	if err := store.UpsertMediaFile(ctx, MediaFile{ItemID: ep1, VFSPath: "/tv/show/s01e01.mkv", Fingerprint: "fp3", Container: "mkv", Size: 1024}); err != nil {
		t.Fatalf("UpsertMediaFile ep1: %v", err)
	}

	if err := store.ReplaceSubtitles(ctx, m1, []Subtitle{
		{StreamIndex: 2, VFSPath: "/movies/complete.en.srt", Format: "srt", Language: "eng"},
		{StreamIndex: 3, VFSPath: "/movies/complete.zh.srt", Format: "srt", Language: "zho"},
	}); err != nil {
		t.Fatalf("ReplaceSubtitles m1: %v", err)
	}

	if err := store.UpsertImage(ctx, Image{
		ItemID: m1, ImageType: "Primary", ImageIndex: 0, Tag: "m1-pri", SourceType: "vfs", SourceRef: "/movies/p.jpg", LocalPath: "/cache/images/m1.webp",
	}); err != nil {
		t.Fatalf("UpsertImage m1 primary: %v", err)
	}
	if err := store.UpsertImage(ctx, Image{
		ItemID: m1, ImageType: "Backdrop", ImageIndex: 0, Tag: "m1-bg", SourceType: "vfs", SourceRef: "/movies/b.jpg", LocalPath: "/cache/images/m1_bg.webp",
	}); err != nil {
		t.Fatalf("UpsertImage m1 backdrop: %v", err)
	}
	if err := store.UpsertImageLocked(ctx, Image{
		ItemID: ser1, ImageType: "Primary", ImageIndex: 0, Tag: "ser1-custom", SourceType: "custom", SourceRef: "custom/ser1.png", LocalPath: "/cache/images/custom/ser1.png", IsLocked: true,
	}, true); err != nil {
		t.Fatalf("UpsertImageLocked ser1: %v", err)
	}
	if err := store.ReplaceItemPeople(ctx, m1, []Person{
		{Name: "Jane Doe", Type: "Actor", LocalImage: "/cache/images/people/jane.webp"},
	}); err != nil {
		t.Fatalf("ReplaceItemPeople: %v", err)
	}

	if err := store.UpsertScanError(ctx, ScanError{VFSPath: "/movies/broken.mkv", LibraryID: movieLib, Stage: "probe", Message: "err"}); err != nil {
		t.Fatalf("UpsertScanError: %v", err)
	}
	if err := store.UpsertIgnoredPath(ctx, IgnoredPath{VFSPath: "/movies/sample.mkv", LibraryID: movieLib, Reason: "sample"}); err != nil {
		t.Fatalf("UpsertIgnoredPath: %v", err)
	}

	// QueryAdminMedia filters
	allRows, total, err := store.QueryAdminMedia(ctx, AdminMediaFilter{Filter: "all", Limit: 10})
	if err != nil || total != 5 || len(allRows) != 5 {
		t.Fatalf("QueryAdminMedia all: len=%d total=%d err=%v", len(allRows), total, err)
	}
	// First row sorted by sort_name is Alpha Movie (m1).
	if allRows[0].ID != m1 || !allRows[0].HasPrimary || !allRows[0].HasBackdrop || allRows[0].PrimaryTag != "m1-pri" ||
		allRows[0].VFSPath != "/movies/complete.mkv" || allRows[0].Container != "mkv" || allRows[0].Size != 4096 || allRows[0].SubtitleCount != 2 {
		t.Fatalf("unexpected enriched AdminMediaRow for m1: %+v", allRows[0])
	}

	missingMovieRows, total, err := store.QueryAdminMedia(ctx, AdminMediaFilter{Type: "Movie", Filter: "missing_images"})
	if err != nil || total != 1 || missingMovieRows[0].ID != m2 {
		t.Fatalf("QueryAdminMedia missing_images(Movie): %+v total=%d err=%v", missingMovieRows, total, err)
	}

	incompleteRows, total, err := store.QueryAdminMedia(ctx, AdminMediaFilter{Filter: "incomplete"})
	if err != nil || total != 1 || incompleteRows[0].ID != m2 {
		t.Fatalf("QueryAdminMedia incomplete (ep1 with overview+year=0 should not match): %+v total=%d err=%v", incompleteRows, total, err)
	}

	lockedRows, total, err := store.QueryAdminMedia(ctx, AdminMediaFilter{Filter: "locked"})
	if err != nil || total != 2 || lockedRows[0].ID != m2 || lockedRows[1].ID != ser1 {
		t.Fatalf("QueryAdminMedia locked (m2 locked_fields + ser1 locked image): %+v total=%d err=%v", lockedRows, total, err)
	}

	searchByPath, total, err := store.QueryAdminMedia(ctx, AdminMediaFilter{LibraryID: tvLib, Query: "s01e01"})
	if err != nil || total != 1 || searchByPath[0].ID != ep1 {
		t.Fatalf("QueryAdminMedia search by VFSPath: %+v total=%d err=%v", searchByPath, total, err)
	}

	pagedRows, total, err := store.QueryAdminMedia(ctx, AdminMediaFilter{Offset: 1, Limit: 2})
	if err != nil || total != 5 || len(pagedRows) != 2 || pagedRows[0].ID != m2 || pagedRows[1].ID != ser1 {
		t.Fatalf("QueryAdminMedia pagination: %+v total=%d err=%v", pagedRows, total, err)
	}

	// GetAdminStats
	stats, err := store.GetAdminStats(ctx)
	if err != nil {
		t.Fatalf("GetAdminStats: %v", err)
	}
	wantStats := AdminStats{
		Movies:          2,
		Series:          1,
		Seasons:         1,
		Episodes:        1,
		MissingImages:   1, // m2 (m1 and ser1 have Primary)
		IncompleteItems: 1, // m2 (missing overview)
		LockedItems:     2, // m2 (locked_fields) + ser1 (locked image)
		ScanErrors:      1,
		IgnoredPaths:    1,
	}
	if *stats != wantStats {
		t.Fatalf("GetAdminStats = %+v, want %+v", *stats, wantStats)
	}

	// ListAllLocalImagePaths (images + people)
	localPaths, err := store.ListAllLocalImagePaths(ctx)
	if err != nil || len(localPaths) != 4 {
		t.Fatalf("ListAllLocalImagePaths: %+v err=%v", localPaths, err)
	}
	for _, want := range []string{
		"/cache/images/m1.webp",
		"/cache/images/m1_bg.webp",
		"/cache/images/custom/ser1.png",
		"/cache/images/people/jane.webp",
	} {
		if _, ok := localPaths[want]; !ok {
			t.Fatalf("missing expected local path %q in %+v", want, localPaths)
		}
	}

	// GetMediaFileByVFSPathMap
	vfsMap, err := store.GetMediaFileByVFSPathMap(ctx)
	if err != nil || len(vfsMap) != 3 || vfsMap["/movies/complete.mkv"] != m1 || vfsMap["/tv/show/s01e01.mkv"] != ep1 {
		t.Fatalf("GetMediaFileByVFSPathMap: %+v err=%v", vfsMap, err)
	}

	// ListSessions & DeleteSessionByPrefix
	t0 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	_, err = store.CreateSession(ctx, Session{
		Token: "aaaaaaaa111111111111111111111111", UserID: user.ID, DeviceID: "d1", DeviceName: "Phone", ClientName: "Findroid", LastActivity: t0,
	})
	if err != nil {
		t.Fatalf("CreateSession 1: %v", err)
	}
	_, err = store.CreateSession(ctx, Session{
		Token: "aaaaaaaa222222222222222222222222", UserID: user.ID, DeviceID: "d2", DeviceName: "Web", ClientName: "Jellyfin Vue", LastActivity: t0.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateSession 2: %v", err)
	}
	_, err = store.CreateSession(ctx, Session{
		Token: "bbbbbbbb333333333333333333333333", UserID: user.ID, DeviceID: "d3", DeviceName: "TV", ClientName: "AndroidTV", LastActivity: t0.Add(30 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateSession 3: %v", err)
	}

	sessions, err := store.ListSessions(ctx)
	if err != nil || len(sessions) != 3 || sessions[0].DeviceID != "d2" || sessions[1].DeviceID != "d3" || sessions[2].DeviceID != "d1" {
		t.Fatalf("ListSessions ordering: %+v err=%v", sessions, err)
	}

	// Too short (<8 chars) -> error.
	if deleted, err := store.DeleteSessionByPrefix(ctx, "bbbbbbb"); err == nil || deleted {
		t.Fatalf("expected error for <8 char prefix, got deleted=%v err=%v", deleted, err)
	}
	// Ambiguous (>=8 chars matching 2 sessions) -> error, neither deleted.
	if deleted, err := store.DeleteSessionByPrefix(ctx, "aaaaaaaa"); err == nil || deleted {
		t.Fatalf("expected error for ambiguous prefix, got deleted=%v err=%v", deleted, err)
	}
	// Non-matching (>=8 chars) -> (false, nil).
	if deleted, err := store.DeleteSessionByPrefix(ctx, "cccccccc"); err != nil || deleted {
		t.Fatalf("expected (false, nil) for non-matching prefix, got deleted=%v err=%v", deleted, err)
	}
	// Unique match (>=8 chars) -> deletes only matching session.
	if deleted, err := store.DeleteSessionByPrefix(ctx, "aaaaaaaa1"); err != nil || !deleted {
		t.Fatalf("expected (true, nil) for unique prefix, got deleted=%v err=%v", deleted, err)
	}
	sessionsAfter, err := store.ListSessions(ctx)
	if err != nil || len(sessionsAfter) != 2 {
		t.Fatalf("expected 2 remaining sessions after prefix delete, got %+v err=%v", sessionsAfter, err)
	}
}
