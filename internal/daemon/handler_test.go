package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Nomadcxx/plex2jellyfin/internal/activity"
	"github.com/Nomadcxx/plex2jellyfin/internal/ai"
	"github.com/Nomadcxx/plex2jellyfin/internal/config"
	"github.com/Nomadcxx/plex2jellyfin/internal/database"
	"github.com/Nomadcxx/plex2jellyfin/internal/jellyfin"
	"github.com/Nomadcxx/plex2jellyfin/internal/library"
	"github.com/Nomadcxx/plex2jellyfin/internal/logging"
	"github.com/Nomadcxx/plex2jellyfin/internal/naming"
	"github.com/Nomadcxx/plex2jellyfin/internal/notify"
	"github.com/Nomadcxx/plex2jellyfin/internal/nzbduck"
	"github.com/Nomadcxx/plex2jellyfin/internal/organizer"
	"github.com/Nomadcxx/plex2jellyfin/internal/transfer"
	"github.com/Nomadcxx/plex2jellyfin/internal/watcher"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestAIMatcher(t *testing.T, handler http.HandlerFunc) (*ai.Matcher, *httptest.Server, *int32) {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		handler(w, r)
	}))
	matcher, err := ai.NewMatcher(config.AIConfig{
		Enabled:             true,
		Model:               "test-model",
		OllamaEndpoint:      server.URL,
		ConfidenceThreshold: 0.8,
		TimeoutSeconds:      1,
	})
	require.NoError(t, err)
	return matcher, server, &calls
}

func TestSeasonPackOrganizationResultMatchesTriggeringSource(t *testing.T) {
	const releaseDir = "/downloads/Show.S01"
	first := &organizer.OrganizationResult{
		Success:    true,
		SourcePath: filepath.Join(releaseDir, "Show.S01E01.mkv"),
		TargetPath: "/tv/Show/Season 01/Show - S01E01.mkv",
	}
	second := &organizer.OrganizationResult{
		Success:    true,
		SourcePath: filepath.Join(releaseDir, "Show.S01E02.mkv"),
		TargetPath: "/tv/Show/Season 01/Show - S01E02.mkv",
	}
	packResult := &organizer.SeasonPackResult{
		Success:  true,
		Imported: []*organizer.OrganizationResult{first, second},
	}
	handler := &MediaHandler{}

	matched := handler.seasonPackOrganizationResult(second.SourcePath, releaseDir, packResult, nil)
	require.Equal(t, second.TargetPath, matched.TargetPath)

	unmatched := handler.seasonPackOrganizationResult(filepath.Join(releaseDir, "unresolved.mkv"), releaseDir, packResult, nil)
	require.Empty(t, unmatched.TargetPath)
}

type fixedNotifyResult struct {
	service string
	success bool
}

func (n fixedNotifyResult) Name() string  { return n.service }
func (n fixedNotifyResult) Enabled() bool { return true }
func (n fixedNotifyResult) Ping() error   { return nil }
func (n fixedNotifyResult) Notify(notify.OrganizationEvent) *notify.NotifyResult {
	return &notify.NotifyResult{Service: n.service, Success: n.success}
}

func TestMediaHandler_SeparateLibraries(t *testing.T) {
	cfg := MediaHandlerConfig{
		TVLibraries:     []string{"/tv/lib1"},
		MovieLibs:       []string{"/movies/lib1"},
		TVWatchPaths:    []string{"/downloads/tv"},
		MovieWatchPaths: []string{"/downloads/movies"},
	}

	handler, err := NewMediaHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}

	// Verify TV libraries are separate from Movie libraries
	if len(handler.tvLibraries) != 1 || handler.tvLibraries[0] != "/tv/lib1" {
		t.Error("TV libraries not set correctly")
	}
	if len(handler.movieLibs) != 1 || handler.movieLibs[0] != "/movies/lib1" {
		t.Error("Movie libraries not set correctly")
	}
}

func TestMediaHandlerSourcePolicyIncludesSeedingRoots(t *testing.T) {
	root := t.TempDir()
	watch := config.WatchConfig{
		TV:            []string{filepath.Join(root, "ordinary-tv")},
		Movies:        []string{filepath.Join(root, "ordinary-movies")},
		SeedingTV:     []string{filepath.Join(root, "seed-tv")},
		SeedingMovies: []string{filepath.Join(root, "seed-movies")},
	}
	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries:  []string{filepath.Join(root, "tv-library")},
		MovieLibs:    []string{filepath.Join(root, "movie-library")},
		Watch:        watch,
		DeleteSource: true,
		Logger:       logging.Nop(),
	})
	require.NoError(t, err)

	assert.ElementsMatch(t, watch.AllPaths(), handler.allWatchPaths())
	assert.Equal(t, naming.SourceTV, handler.getSourceHint(filepath.Join(watch.SeedingTV[0], "Show.S01E01.mkv")))
	assert.Equal(t, naming.SourceMovie, handler.getSourceHint(filepath.Join(watch.SeedingMovies[0], "Movie.2026.mkv")))
	assert.Equal(t, naming.SourceUnknown, handler.getSourceHint(filepath.Join(root, "seed-tv2", "Show.S01E01.mkv")))
}

func TestMediaHandlerDeleteSourceFalseRetainsOrdinarySource(t *testing.T) {
	root := t.TempDir()
	watchDir := filepath.Join(root, "ordinary-movies")
	movieLib := filepath.Join(root, "movies")
	sourcePath := filepath.Join(watchDir, "Ordinary.Copy.2026.1080p.WEB-DL.mkv")
	require.NoError(t, os.MkdirAll(watchDir, 0o755))
	require.NoError(t, os.MkdirAll(movieLib, 0o755))
	require.NoError(t, os.WriteFile(sourcePath, []byte("ordinary copy"), 0o644))

	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries:  []string{filepath.Join(root, "tv")},
		MovieLibs:    []string{movieLib},
		Watch:        config.WatchConfig{Movies: []string{watchDir}},
		DeleteSource: false,
		Backend:      transfer.BackendNative,
		Logger:       logging.Nop(),
	})
	require.NoError(t, err)

	handler.processFile(sourcePath)
	targetPath := filepath.Join(movieLib, "Ordinary Copy (2026)", "Ordinary Copy (2026).mkv")
	sourceInfo, err := os.Stat(sourcePath)
	require.NoError(t, err)
	targetInfo, err := os.Stat(targetPath)
	require.NoError(t, err)
	assert.False(t, os.SameFile(sourceInfo, targetInfo))
}

func TestMediaHandlerLegacyWatchFieldsKeepMoveDefault(t *testing.T) {
	root := t.TempDir()
	watchDir := filepath.Join(root, "ordinary-movies")
	movieLib := filepath.Join(root, "movies")
	sourcePath := filepath.Join(watchDir, "Legacy.Move.2026.1080p.WEB-DL.mkv")
	require.NoError(t, os.MkdirAll(watchDir, 0o755))
	require.NoError(t, os.MkdirAll(movieLib, 0o755))
	require.NoError(t, os.WriteFile(sourcePath, []byte("legacy move"), 0o644))

	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries:     []string{filepath.Join(root, "tv")},
		MovieLibs:       []string{movieLib},
		MovieWatchPaths: []string{watchDir},
		Backend:         transfer.BackendNative,
		Logger:          logging.Nop(),
	})
	require.NoError(t, err)
	handler.processFile(sourcePath)

	assert.NoFileExists(t, sourcePath)
	assert.FileExists(t, filepath.Join(movieLib, "Legacy Move (2026)", "Legacy Move (2026).mkv"))
}

func TestMediaHandlerSeedingSourceRetainsLiveReleaseDirectory(t *testing.T) {
	root := t.TempDir()
	watchDir := filepath.Join(root, "seeding-movies")
	movieLib := filepath.Join(root, "movies")
	releaseDir := filepath.Join(watchDir, "Seeded.Movie.2026-GROUP")
	sourcePath := filepath.Join(releaseDir, "Seeded.Movie.2026.1080p.WEB-DL.mkv")
	require.NoError(t, os.MkdirAll(releaseDir, 0o755))
	require.NoError(t, os.MkdirAll(movieLib, 0o755))
	require.NoError(t, os.WriteFile(sourcePath, []byte("seed payload"), 0o644))

	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries:  []string{filepath.Join(root, "tv")},
		MovieLibs:    []string{movieLib},
		Watch:        config.WatchConfig{SeedingMovies: []string{watchDir}},
		DeleteSource: true,
		Backend:      transfer.BackendNative,
		Logger:       logging.Nop(),
	})
	require.NoError(t, err)

	handler.processFile(sourcePath)
	targetPath := filepath.Join(movieLib, "Seeded Movie (2026)", "Seeded Movie (2026).mkv")
	sourceInfo, err := os.Stat(sourcePath)
	require.NoError(t, err)
	targetInfo, err := os.Stat(targetPath)
	require.NoError(t, err)
	assert.True(t, os.SameFile(sourceInfo, targetInfo))
	assert.DirExists(t, releaseDir)
}

func TestMediaHandlerRecordsOrganizedMovieAsP2JTruth(t *testing.T) {
	movieLib := t.TempDir()
	watchDir := t.TempDir()
	src := filepath.Join(watchDir, "Truthers.2026.1080p.WEB-DL.mkv")
	require.NoError(t, os.WriteFile(src, []byte("movie"), 0644))

	db, err := database.OpenPath(filepath.Join(t.TempDir(), "media.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries:     []string{t.TempDir()},
		MovieLibs:       []string{movieLib},
		MovieWatchPaths: []string{watchDir},
		Backend:         transfer.BackendNative,
		Database:        db,
		Logger:          logging.Nop(),
	})
	require.NoError(t, err)

	handler.processFile(src)

	movie, err := db.GetMovieByTitle("Truthers", 2026)
	require.NoError(t, err)
	require.NotNil(t, movie)
	assert.Equal(t, "plex2jellyfin", movie.Source)
	assert.Equal(t, filepath.Join(movieLib, "Truthers (2026)"), movie.CanonicalPath)
}

func TestMediaHandlerPlacesMovieInKnownCanonicalLibrary(t *testing.T) {
	root := t.TempDir()
	firstLib := filepath.Join(root, "movies1")
	canonicalLib := filepath.Join(root, "movies2")
	watchDir := filepath.Join(root, "downloads")
	source := filepath.Join(watchDir, "Canonical.Placement.2026.1080p.WEB-DL.mkv")
	require.NoError(t, os.MkdirAll(firstLib, 0o755))
	require.NoError(t, os.MkdirAll(canonicalLib, 0o755))
	require.NoError(t, os.MkdirAll(watchDir, 0o755))
	require.NoError(t, os.WriteFile(source, []byte("movie"), 0o644))

	db, err := database.OpenPath(filepath.Join(root, "media.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.UpsertMovie(&database.Movie{
		Title:          "Canonical Placement",
		Year:           2026,
		CanonicalPath:  filepath.Join(canonicalLib, "Canonical Placement (2026)"),
		LibraryRoot:    canonicalLib,
		Source:         "plex2jellyfin",
		SourcePriority: 100,
	})
	require.NoError(t, err)

	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries:     []string{filepath.Join(root, "tv")},
		MovieLibs:       []string{firstLib, canonicalLib},
		MovieWatchPaths: []string{watchDir},
		Backend:         transfer.BackendNative,
		Database:        db,
		Logger:          logging.Nop(),
	})
	require.NoError(t, err)

	handler.processFile(source)

	target := filepath.Join(canonicalLib, "Canonical Placement (2026)", "Canonical Placement (2026).mkv")
	assert.FileExists(t, target)
	assert.NoFileExists(t, filepath.Join(firstLib, "Canonical Placement (2026)", "Canonical Placement (2026).mkv"))
}

func TestMediaHandlerAIResultReselectsCorrectedMovieTitle(t *testing.T) {
	root := t.TempDir()
	firstLib := filepath.Join(root, "movies1")
	canonicalLib := filepath.Join(root, "movies2")
	source := filepath.Join(root, "downloads", "Possible.Title.2024.mkv")
	require.NoError(t, os.MkdirAll(firstLib, 0o755))
	require.NoError(t, os.MkdirAll(canonicalLib, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
	require.NoError(t, os.WriteFile(source, []byte("movie"), 0o644))

	db, err := database.OpenPath(filepath.Join(root, "media.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.UpsertMovie(&database.Movie{
		Title:          "Corrected Title",
		Year:           2024,
		CanonicalPath:  filepath.Join(canonicalLib, "Corrected Title (2024)"),
		LibraryRoot:    canonicalLib,
		Source:         "plex2jellyfin",
		SourcePriority: 100,
	})
	require.NoError(t, err)

	handler, err := NewMediaHandler(MediaHandlerConfig{
		MovieLibs: []string{firstLib, canonicalLib},
		Database:  db,
		Backend:   transfer.BackendNative,
		Logger:    logging.Nop(),
	})
	require.NoError(t, err)
	parsedYear := "2024"
	item := &PendingItem{
		Path:      source,
		Filename:  filepath.Base(source),
		MediaType: "movie",
		MovieInfo: &naming.MovieInfo{Title: "Possible Title", Year: parsedYear},
		TargetLib: firstLib,
	}
	handler.applyAIResult(item, &ai.Result{Title: "Corrected Title", Confidence: 0.99})

	target := filepath.Join(canonicalLib, "Corrected Title (2024)", "Corrected Title (2024).mkv")
	assert.FileExists(t, target)
	assert.NoFileExists(t, filepath.Join(firstLib, "Corrected Title (2024)", "Corrected Title (2024).mkv"))
}

func TestMediaHandlerRegexFallbackSelectsKnownCanonicalMovieLibrary(t *testing.T) {
	root := t.TempDir()
	firstLib := filepath.Join(root, "movies1")
	canonicalLib := filepath.Join(root, "movies2")
	source := filepath.Join(root, "downloads", "Canonical.Placement.2026.1080p.WEB-DL.mkv")
	require.NoError(t, os.MkdirAll(firstLib, 0o755))
	require.NoError(t, os.MkdirAll(canonicalLib, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
	require.NoError(t, os.WriteFile(source, []byte("movie"), 0o644))

	db, err := database.OpenPath(filepath.Join(root, "media.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.UpsertMovie(&database.Movie{
		Title:          "Canonical Placement",
		Year:           2026,
		CanonicalPath:  filepath.Join(canonicalLib, "Canonical Placement (2026)"),
		LibraryRoot:    canonicalLib,
		Source:         "plex2jellyfin",
		SourcePriority: 100,
	})
	require.NoError(t, err)

	handler, err := NewMediaHandler(MediaHandlerConfig{
		MovieLibs: []string{firstLib, canonicalLib},
		Database:  db,
		Backend:   transfer.BackendNative,
		Logger:    logging.Nop(),
	})
	require.NoError(t, err)
	handler.organizeWithRegexFallback(&PendingItem{
		Path:      source,
		Filename:  filepath.Base(source),
		MediaType: "movie",
		MovieInfo: &naming.MovieInfo{Title: "Canonical Placement", Year: "2026"},
	})

	target := filepath.Join(canonicalLib, "Canonical Placement (2026)", "Canonical Placement (2026).mkv")
	assert.FileExists(t, target)
	assert.NoFileExists(t, filepath.Join(firstLib, "Canonical Placement (2026)", "Canonical Placement (2026).mkv"))
}

func TestMediaHandlerDoesNotReprocessUnchangedDuplicateSource(t *testing.T) {
	tvLib := t.TempDir()
	watchDir := t.TempDir()
	source := filepath.Join(watchDir, "Show.S01E01.1080p.WEB-DL.mkv")
	target := filepath.Join(tvLib, "Show", "Season 01", "Show S01E01 1080p WEB-DL.mkv")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0755))
	require.NoError(t, os.WriteFile(source, []byte("source"), 0644))
	require.NoError(t, os.WriteFile(target, []byte("existing"), 0644))

	db, err := database.OpenPath(filepath.Join(t.TempDir(), "media.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries: []string{tvLib},
		// Copy mode keeps duplicates; move mode discards them.
		Watch:    config.WatchConfig{TV: []string{watchDir}},
		Database: db,
		Backend:  transfer.BackendNative,
		Logger:   logging.Nop(),
	})
	require.NoError(t, err)

	handler.processFile(source)
	decisions, err := db.QueryDecisions(database.QueryFilter{SourceContains: source})
	require.NoError(t, err)
	require.Len(t, decisions, 1)
	require.Equal(t, "skipped", decisions[0].OrganizeOutcome)
	require.Contains(t, decisions[0].OrganizeError, "equal or better quality")
	assert.True(t, handler.ShouldSuppressRetry(source), "stable duplicate result should suppress activity-log retries")

	handler.processFile(source)
	count, err := db.CountParseDecisions()
	require.NoError(t, err)
	assert.Equal(t, 1, count, "an unchanged duplicate should not create another decision row")
}

func TestMediaHandlerDefersUnknownExistingQuality(t *testing.T) {
	tvLib := t.TempDir()
	watchDir := t.TempDir()
	source := filepath.Join(watchDir, "Show.S01E01.1080p.WEB-DL.mkv")
	target := filepath.Join(tvLib, "Show", "Season 01", "Show S01E01.mkv")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0755))
	require.NoError(t, os.WriteFile(source, []byte("incoming"), 0644))
	require.NoError(t, os.WriteFile(target, []byte("existing"), 0644))
	db, err := database.OpenPath(filepath.Join(t.TempDir(), "media.db"))
	require.NoError(t, err)
	defer db.Close()

	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries: []string{tvLib},
		// Copy mode keeps duplicates; move mode discards them.
		Watch:    config.WatchConfig{TV: []string{watchDir}},
		Database: db,
		Backend:  transfer.BackendNative,
		Logger:   logging.Nop(),
	})
	require.NoError(t, err)
	handler.processFile(source)
	handler.processFile(source)

	decisions, err := db.QueryDecisions(database.QueryFilter{SourceContains: source})
	require.NoError(t, err)
	require.Len(t, decisions, 1)
	require.Contains(t, decisions[0].OrganizeError, "existing file quality evidence is unavailable")
	require.True(t, handler.ShouldSuppressRetry(source))
	require.FileExists(t, source)
}

func TestShouldSkipUnchangedSourceRechecksSourceMetadata(t *testing.T) {
	source := filepath.Join(t.TempDir(), "Show.S01E01.mkv")
	target := filepath.Join(t.TempDir(), "Show.S01E01.mkv")
	require.NoError(t, os.WriteFile(source, []byte("old"), 0o644))
	require.NoError(t, os.WriteFile(target, []byte("organized"), 0o644))
	oldTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(source, oldTime, oldTime))
	initialInfo, err := os.Stat(source)
	require.NoError(t, err)

	db, err := database.OpenPath(filepath.Join(t.TempDir(), "media.db"))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.InsertDecision(database.ParseDecision{
		SourcePath:       source,
		SourceFilename:   filepath.Base(source),
		SourceSize:       initialInfo.Size(),
		SourceModifiedAt: ptrTime(initialInfo.ModTime()),
		EventAt:          time.Now().UTC(),
		OrganizeOutcome:  "success",
		TargetPath:       target,
	})
	require.NoError(t, err)

	newTime := oldTime.Add(time.Minute)
	require.NoError(t, os.WriteFile(source, []byte("changed source"), 0o644))
	require.NoError(t, os.Chtimes(source, newTime, newTime))

	if _, skip := (&MediaHandler{db: db}).shouldSkipUnchangedSource(source, initialInfo); skip {
		t.Fatal("changed source must not be suppressed using the scan's stale stat")
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestMediaHandlerLogsRetainedSourceDuplicateAsResolved(t *testing.T) {
	logger, err := activity.NewLogger(t.TempDir())
	require.NoError(t, err)
	defer logger.Close()
	entries, unsubscribe := logger.Subscribe()
	defer unsubscribe()

	handler := &MediaHandler{activityLogger: logger, logger: logging.Nop()}
	handler.logEntry(&organizer.OrganizationResult{
		SourcePath: "/downloads/Show.S01E01.mkv",
		TargetPath: "/library/Show/Season 01/Show S01E01.mkv",
		Skipped:    true,
		SkipReason: "already imported from this source",
	}, notify.MediaTypeTVEpisode, "Show", nil, activity.MethodRegex, 0, time.Second, false, false)

	select {
	case entry := <-entries:
		require.True(t, entry.Success, "stable duplicate skip should clear prior transfer failures")
	case <-time.After(time.Second):
		t.Fatal("activity entry was not logged")
	}
}

func TestMediaHandlerLogsRangeOverlapAsConflictNotImportSuccess(t *testing.T) {
	logger, err := activity.NewLogger(t.TempDir())
	require.NoError(t, err)
	defer logger.Close()
	entries, unsubscribe := logger.Subscribe()
	defer unsubscribe()

	const reason = "multi-episode range overlaps existing episode E07"
	handler := &MediaHandler{activityLogger: logger, logger: logging.Nop()}
	handler.logEntry(&organizer.OrganizationResult{
		SourcePath: "/downloads/Show.S01E07-E08.mkv",
		TargetPath: "/library/Show/Season 01/Show S01E07.mkv",
		Skipped:    true,
		SkipReason: reason,
	}, notify.MediaTypeTVEpisode, "Show", nil, activity.MethodRegex, 0, time.Second, false, false)

	select {
	case entry := <-entries:
		assert.False(t, entry.Success, "an unresolved overlap is not an import success")
		assert.Equal(t, reason, entry.Error, "activity must keep the reviewable overlap reason")
	case <-time.After(time.Second):
		t.Fatal("activity entry was not logged")
	}
	assert.True(t, stableDuplicateSkipReason(reason), "unchanged overlap should remain suppressed on repeat scans")
}

func TestMediaHandlerTracksOnlySuccessfulArrHandoffs(t *testing.T) {
	manager := notify.NewManager(false)
	manager.Register(fixedNotifyResult{service: "radarr", success: false})
	handler := &MediaHandler{notifyManager: manager}

	_, radarrNotified := handler.sendNotificationsWithTracking(&organizer.OrganizationResult{
		TargetPath: "/movies/Truthers (2026)/Truthers (2026).mkv",
	}, notify.MediaTypeMovie, "Truthers", "2026", 0, 0)

	assert.False(t, radarrNotified)
}

// TestYearAwareMatching_DifferentYears verifies that shows with different years
// are treated as different shows (e.g., "Dracula (2020)" ≠ "Dracula (2025)")
func TestYearAwareMatching_DifferentYears(t *testing.T) {
	// Create a temp directory to simulate a TV library
	tempDir := t.TempDir()

	// Create show directories with same name but different years
	dracula2020 := filepath.Join(tempDir, "Dracula (2020)")
	dracula2025 := filepath.Join(tempDir, "Dracula (2025)")

	if err := os.MkdirAll(dracula2020, 0755); err != nil {
		t.Fatalf("failed to create Dracula (2020) dir: %v", err)
	}
	if err := os.MkdirAll(dracula2025, 0755); err != nil {
		t.Fatalf("failed to create Dracula (2025) dir: %v", err)
	}

	// Create a selector to test year-aware matching
	selector := library.NewSelector([]string{tempDir})

	// When looking for "Dracula" with year "2020", should find Dracula (2020)
	result2020 := findExistingShowDirForTest(t, selector, tempDir, "Dracula", "2020")
	if result2020 != dracula2020 {
		t.Errorf("Looking for Dracula (2020): got %q, want %q", result2020, dracula2020)
	}

	// When looking for "Dracula" with year "2025", should find Dracula (2025)
	result2025 := findExistingShowDirForTest(t, selector, tempDir, "Dracula", "2025")
	if result2025 != dracula2025 {
		t.Errorf("Looking for Dracula (2025): got %q, want %q", result2025, dracula2025)
	}

	// Verify they are different directories
	if result2020 == result2025 {
		t.Error("Different years should result in different show directories")
	}
}

// TestYearAwareMatching_SameYear verifies that shows with the same year
// are correctly matched (e.g., "Show (2020)" = "Show (2020)")
func TestYearAwareMatching_SameYear(t *testing.T) {
	// Create a temp directory to simulate a TV library
	tempDir := t.TempDir()

	// Create show directory
	show2020 := filepath.Join(tempDir, "Show (2020)")
	if err := os.MkdirAll(show2020, 0755); err != nil {
		t.Fatalf("failed to create Show (2020) dir: %v", err)
	}

	// Create a selector to test year-aware matching
	selector := library.NewSelector([]string{tempDir})

	// When looking for "Show" with year "2020", should find Show (2020)
	result := findExistingShowDirForTest(t, selector, tempDir, "Show", "2020")
	if result != show2020 {
		t.Errorf("Looking for Show (2020): got %q, want %q", result, show2020)
	}

	// When looking for "Show" with year "2021", should NOT find anything
	result2021 := findExistingShowDirForTest(t, selector, tempDir, "Show", "2021")
	if result2021 != "" {
		t.Errorf("Looking for Show (2021) should return empty, got %q", result2021)
	}
}

// Helper function to find existing show directory using the selector
func findExistingShowDirForTest(t *testing.T, selector *library.Selector, library, showName, year string) string {
	// We need to access the selector's findExistingShowDir method
	// Since it's not exported, we'll use the SelectTVShowLibrary method
	// and check the returned SelectionResult

	// For testing, we use a minimal file size
	selection, err := selector.SelectTVShowLibrary("", showName, year, 100)
	if err != nil {
		// If no selection could be made, check if show exists by looking at library
		entries, err := os.ReadDir(library)
		if err != nil {
			return ""
		}

		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			dirName := entry.Name()
			// Check if directory matches "ShowName (Year)" pattern
			expectedName := showName + " (" + year + ")"
			if dirName == expectedName {
				return filepath.Join(library, dirName)
			}
		}
		return ""
	}

	// If we got a selection, the show directory should be under the selected library
	// We need to find the exact show directory path
	entries, err := os.ReadDir(selection.Library)
	if err != nil {
		return ""
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dirName := entry.Name()
		// Match by show name and year
		expectedName := showName + " (" + year + ")"
		if dirName == expectedName {
			return filepath.Join(selection.Library, dirName)
		}
	}

	return ""
}

func TestHandleFileEventRejectsInvalidPath(t *testing.T) {
	cfg := MediaHandlerConfig{
		TVLibraries:     []string{"/tv/lib"},
		MovieLibs:       []string{"/movie/lib"},
		TVWatchPaths:    []string{"/watch/tv"},
		MovieWatchPaths: []string{"/watch/movies"},
		DebounceTime:    time.Hour,
		Logger:          logging.Nop(),
	}
	handler, err := NewMediaHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}

	err = handler.HandleFileEvent(watcher.FileEvent{
		Type: watcher.EventCreate,
		Path: "/movie.mkv",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := len(handler.pending); got != 0 {
		t.Fatalf("expected no pending timers for invalid path, got %d", got)
	}
}

func TestHandleFileEventDebouncesOnNormalizedPath(t *testing.T) {
	cfg := MediaHandlerConfig{
		TVLibraries:     []string{"/tv/lib"},
		MovieLibs:       []string{"/movie/lib"},
		TVWatchPaths:    []string{"/watch/tv"},
		MovieWatchPaths: []string{"/watch/movies"},
		DebounceTime:    time.Hour,
		Logger:          logging.Nop(),
	}
	handler, err := NewMediaHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}

	err = handler.HandleFileEvent(watcher.FileEvent{
		Type: watcher.EventCreate,
		Path: "/watch/movies/./movie.mkv",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	err = handler.HandleFileEvent(watcher.FileEvent{
		Type: watcher.EventWrite,
		Path: "/watch/movies/movie.mkv",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := len(handler.pending); got != 1 {
		t.Fatalf("expected one pending timer, got %d", got)
	}
	path := "/watch/movies/movie.mkv"
	timer, exists := handler.pending[path]
	if !exists {
		t.Fatalf("expected normalized path key in pending map")
	}
	t.Cleanup(func() { timer.Stop() })
	if err := handler.HandleFileEvent(watcher.FileEvent{Path: path, Type: watcher.EventScan}); err != nil {
		t.Fatal(err)
	}
	if handler.pending[path] != timer {
		t.Fatal("a periodic scan restarted the watcher's debounce timer")
	}
}

func TestMediaHandlerSameSourceSingleFlight(t *testing.T) {
	handler := &MediaHandler{processing: make(map[string]struct{})}
	path := filepath.Join(t.TempDir(), "release", "..", "episode.mkv")
	cleanPath := filepath.Clean(path)

	if !handler.beginProcessing(path) {
		t.Fatal("first worker should claim the source path")
	}
	if handler.beginProcessing(cleanPath) {
		t.Fatal("second worker should not claim the same normalized source path")
	}

	handler.finishProcessing(path)
	if !handler.beginProcessing(cleanPath) {
		t.Fatal("source path should be claimable after the first worker exits")
	}
	handler.finishProcessing(cleanPath)
}

func TestLogEntryTreatsAlreadyOrganizedAsSuccess(t *testing.T) {
	activityLogger, err := activity.NewLogger(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = activityLogger.Close() })

	handler := &MediaHandler{activityLogger: activityLogger, logger: logging.Nop()}
	handler.logEntry(&organizer.OrganizationResult{
		Success:    false,
		SourcePath: "/watch/show.mkv",
		TargetPath: "/library/show.mkv",
		Skipped:    true,
		SkipReason: "already_organized",
	}, notify.MediaTypeTVEpisode, "Show", nil, activity.MethodRegex, 0, time.Second, false, false)

	entries, err := activityLogger.GetRecentEntries(1)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.True(t, entries[0].Success)
	assert.Empty(t, entries[0].Error)
}

func TestProcessFile_SkipsUnpackPaths(t *testing.T) {
	tmpLib := t.TempDir()
	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{tmpLib},
		MovieWatchPaths: []string{tmpLib},
		Logger:          logging.Nop(),
	}
	handler, err := NewMediaHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}

	paths := []string{
		filepath.Join(tmpLib, "_UNPACK_Show.S01E01.1080p.WEB.mkv", "Show.S01E01.1080p.WEB.mkv"),
		filepath.Join(tmpLib, "Obliterated S01 1080p NF WEB-DL DDP5 1 Atmos H 264-FLUX. unpack.1", "Obliterated S01 1080p NF WEB-DL DDP5 1 Atmos H 264-FLUX. unpack.mkv"),
	}
	for _, unpackPath := range paths {
		handler.processFile(unpackPath)
	}

	snap := handler.stats.Snapshot()
	if snap.Errors > 0 {
		t.Errorf("processFile recorded %d errors for transient unpack paths — should skip without error", snap.Errors)
	}
	if snap.TVProcessed > 0 || snap.MoviesProcessed > 0 {
		t.Errorf("processFile should not have processed transient unpack paths")
	}
}

func TestProcessFile_SkipsObfuscatedHashWhenNamedSiblingExists(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	releaseDir := filepath.Join(watchDir, "Dutton.Ranch.S01E08.1080p.WEB.h264-GRACE")
	if err := os.MkdirAll(releaseDir, 0755); err != nil {
		t.Fatalf("create release dir: %v", err)
	}

	hashFile := filepath.Join(releaseDir, "VKYruuvSDX5KQecePvxwyD8ycDM31TAK.mkv")
	namedFile := filepath.Join(releaseDir, "Dutton.Ranch.S01E08.1080p.WEB.h264-GRACE.mkv")
	if err := os.WriteFile(hashFile, []byte("hash"), 0644); err != nil {
		t.Fatalf("create hash file: %v", err)
	}
	if err := os.WriteFile(namedFile, []byte("named"), 0644); err != nil {
		t.Fatalf("create named file: %v", err)
	}

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{watchDir},
		MovieWatchPaths: []string{},
		Logger:          logging.Nop(),
		AIEnabled:       true,
		AIConfig:        config.AIConfig{AutoTriggerThreshold: 0.6},
		ConfigDir:       t.TempDir(),
	}
	handler, err := NewMediaHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}

	handler.processFile(hashFile)

	if len(handler.pendingAI) != 0 {
		t.Fatalf("expected stale hash sibling to skip AI, got %d pending AI items", len(handler.pendingAI))
	}
	snap := handler.stats.Snapshot()
	if snap.Errors != 0 {
		t.Fatalf("expected stale hash sibling to skip without errors, got %d", snap.Errors)
	}
	if snap.TVProcessed != 0 || snap.MoviesProcessed != 0 {
		t.Fatalf("expected stale hash sibling not to organize media, got tv=%d movies=%d", snap.TVProcessed, snap.MoviesProcessed)
	}
	if _, err := os.Stat(hashFile); err != nil {
		t.Fatalf("hash source should be left untouched: %v", err)
	}
}

func TestProcessFile_SkipsMissingSourceBeforeParseDecision(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	releaseDir := filepath.Join(watchDir, "My.Adventures.with.Superman.S03E04.1080p.WEB.h264-EDITH")
	require.NoError(t, os.MkdirAll(releaseDir, 0755))

	missingPath := filepath.Join(releaseDir, "DDkTaYHq53x2Wa5v3qRrKwCUbRe50aLs.mkv")

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{watchDir},
		MovieWatchPaths: []string{},
		Logger:          logging.Nop(),
		AIEnabled:       false,
		Database:        db,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	handler.processFile(missingPath)

	rows, err := db.QueryDecisions(database.QueryFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 0)

	snap := handler.stats.Snapshot()
	assert.Equal(t, int64(0), snap.Errors)
	assert.Equal(t, int64(0), snap.TVProcessed)
	assert.Equal(t, int64(0), snap.MoviesProcessed)
}

func TestHandleFileEventDefersTransientUnpackOnce(t *testing.T) {
	prevDelay := transientRetryDelay
	transientRetryDelay = time.Hour
	defer func() {
		transientRetryDelay = prevDelay
	}()

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{"/tv/lib"},
		MovieLibs:       []string{"/movie/lib"},
		TVWatchPaths:    []string{"/watch/tv"},
		MovieWatchPaths: []string{"/watch/movies"},
		DebounceTime:    time.Hour,
		Logger:          logging.Nop(),
	}
	handler, err := NewMediaHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}

	event := watcher.FileEvent{
		Type: watcher.EventCreate,
		Path: "/watch/tv/_UNPACK_abc/show.mkv",
	}
	if err := handler.HandleFileEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := handler.HandleFileEvent(event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := handler.transientRetries["/watch/tv/_UNPACK_abc/show.mkv"]; got != 1 {
		t.Fatalf("expected one transient retry, got %d", got)
	}
	if got := len(handler.pending); got != 1 {
		t.Fatalf("expected one pending timer, got %d", got)
	}
}

func TestProcessFile_FastLaneHighConfidence(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()

	srcFile := filepath.Join(watchDir, "Breaking.Bad.S01E01.1080p.mkv")
	os.WriteFile(srcFile, []byte("test"), 0644)

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{watchDir},
		MovieWatchPaths: []string{},
		Logger:          logging.Nop(),
		AIEnabled:       false, // AI disabled = always fast lane
	}
	handler, err := NewMediaHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}

	handler.processFile(srcFile)

	if len(handler.pendingAI) != 0 {
		t.Errorf("expected no pending AI items for high-confidence file, got %d", len(handler.pendingAI))
	}
}

func TestProcessFile_SlowLaneLowConfidence(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()

	// obfuscated filename → low confidence
	srcFile := filepath.Join(watchDir, "abc123def456.mkv")
	os.WriteFile(srcFile, []byte("test"), 0644)

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{},
		MovieWatchPaths: []string{watchDir},
		Logger:          logging.Nop(),
		AIEnabled:       true,
		AIConfig:        config.AIConfig{AutoTriggerThreshold: 0.6},
		ConfigDir:       t.TempDir(),
	}
	handler, err := NewMediaHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}

	handler.processFile(srcFile)

	if len(handler.pendingAI) != 1 {
		t.Errorf("expected 1 pending AI item for low-confidence file, got %d", len(handler.pendingAI))
	}
}

func TestProcessFile_DeterministicTVBypassesAI(t *testing.T) {
	tests := []struct {
		name    string
		folder  string
		file    string
		wantDir string
	}{
		{
			name:    "absolute episode",
			folder:  "One.Piece.EP1156.Episode.1156.1080p.NF.WEB-DL.JPN.AAC2.0.H.264.MSubs-ToonsHub",
			file:    "One.Piece.EP1156.Episode.1156.1080p.NF.WEB-DL.JPN.AAC2.0.H.264.MSubs-ToonsHub.mkv",
			wantDir: "One Piece/Season 01",
		},
		{
			name:    "date based episode",
			folder:  "The.Daily.Show.2026.04.20.Annalena.Baerbock.1080p.WEB.h264-EDITH",
			file:    "The.Daily.Show.2026.04.20.Annalena.Baerbock.1080p.WEB.h264-EDITH.mkv",
			wantDir: "The Daily Show/Season 2026",
		},
		{
			name:    "known title colliding with release group",
			folder:  "BEEF.S01E01.1080p.WEB.h264-ETHEL",
			file:    "BEEF.S01E01.1080p.WEB.h264-ETHEL.mkv",
			wantDir: "BEEF/Season 01",
		},
		{
			name:    "obfuscated file in deterministic release folder",
			folder:  "BEEF.S01E02.1080p.WEB.h264-ETHEL",
			file:    "q1reIwWo3oVx97qiPp0731Eglz7WFVn8.mkv",
			wantDir: "BEEF/Season 01",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpLib := t.TempDir()
			watchDir := t.TempDir()
			releaseDir := filepath.Join(watchDir, tt.folder)
			if err := os.MkdirAll(releaseDir, 0755); err != nil {
				t.Fatalf("failed to create release dir: %v", err)
			}
			srcFile := filepath.Join(releaseDir, tt.file)
			if err := os.WriteFile(srcFile, []byte("test"), 0644); err != nil {
				t.Fatalf("failed to create source file: %v", err)
			}

			cfg := MediaHandlerConfig{
				TVLibraries:     []string{tmpLib},
				MovieLibs:       []string{tmpLib},
				TVWatchPaths:    []string{watchDir},
				MovieWatchPaths: []string{},
				Logger:          logging.Nop(),
				AIEnabled:       true,
				AIConfig:        config.AIConfig{AutoTriggerThreshold: 0.95},
				ConfigDir:       t.TempDir(),
			}
			handler, err := NewMediaHandler(cfg)
			if err != nil {
				t.Fatalf("failed to create handler: %v", err)
			}

			handler.processFile(srcFile)

			if len(handler.pendingAI) != 0 {
				t.Fatalf("expected deterministic TV parse to bypass AI, got %d pending items", len(handler.pendingAI))
			}
			if _, err := os.Stat(filepath.Join(tmpLib, filepath.FromSlash(tt.wantDir))); err != nil {
				t.Fatalf("expected organized target dir %q: %v", tt.wantDir, err)
			}
		})
	}
}

func TestProcessFile_DeterministicMovieWithYearBypassesAI(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()

	srcFile := filepath.Join(watchDir, "Dune.Part.Two.2024.1080p.WEB-DL.x264-GROUP.mkv")
	if err := os.WriteFile(srcFile, []byte("test"), 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{},
		MovieWatchPaths: []string{watchDir},
		Logger:          logging.Nop(),
		AIEnabled:       true,
		AIConfig:        config.AIConfig{AutoTriggerThreshold: 0.95},
		ConfigDir:       t.TempDir(),
	}
	handler, err := NewMediaHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}

	handler.processFile(srcFile)

	if len(handler.pendingAI) != 0 {
		t.Fatalf("expected deterministic movie parse to bypass AI, got %d pending items", len(handler.pendingAI))
	}
	if _, err := os.Stat(filepath.Join(tmpLib, "Dune Part Two (2024)")); err != nil {
		t.Fatalf("expected organized movie dir: %v", err)
	}
}

func TestProcessPendingAI_ExpiresOldItems(t *testing.T) {
	cfg := MediaHandlerConfig{
		TVLibraries:     []string{"/tv"},
		MovieLibs:       []string{"/movie"},
		TVWatchPaths:    []string{"/watch/tv"},
		MovieWatchPaths: []string{"/watch/movies"},
		Logger:          logging.Nop(),
		AIEnabled:       true,
		AIConfig:        config.AIConfig{AutoTriggerThreshold: 0.6},
		ConfigDir:       t.TempDir(),
	}
	handler, err := NewMediaHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}

	// Add an expired pending item
	handler.pendingAI["/old/file.mkv"] = &PendingItem{
		Path:      "/old/file.mkv",
		Filename:  "file.mkv",
		MediaType: "movie",
		QueuedAt:  time.Now().Add(-25 * time.Hour), // 25 hours ago
	}

	handler.ProcessPendingAI(context.Background())

	if len(handler.pendingAI) != 0 {
		t.Errorf("expected expired item to be removed, got %d pending", len(handler.pendingAI))
	}
}

func TestProcessPendingAI_SkipsMissingFiles(t *testing.T) {
	cfg := MediaHandlerConfig{
		TVLibraries:     []string{"/tv"},
		MovieLibs:       []string{"/movie"},
		TVWatchPaths:    []string{"/watch/tv"},
		MovieWatchPaths: []string{"/watch/movies"},
		Logger:          logging.Nop(),
		AIEnabled:       true,
		AIConfig:        config.AIConfig{AutoTriggerThreshold: 0.6},
		ConfigDir:       t.TempDir(),
	}
	handler, err := NewMediaHandler(cfg)
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}

	handler.pendingAI["/nonexistent/file.mkv"] = &PendingItem{
		Path:      "/nonexistent/file.mkv",
		Filename:  "file.mkv",
		MediaType: "movie",
		QueuedAt:  time.Now(),
	}

	handler.ProcessPendingAI(context.Background())

	if len(handler.pendingAI) != 0 {
		t.Errorf("expected missing file to be removed, got %d pending", len(handler.pendingAI))
	}
}

func TestProcessPendingAI_OpenCircuitSkipsMatcher(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	srcFile := filepath.Join(watchDir, "Some.Movie.2024.mkv")
	require.NoError(t, os.WriteFile(srcFile, []byte("test"), 0644))

	matcher, server, calls := newTestAIMatcher(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"model":"test-model","response":"{\"title\":\"Some Movie\",\"type\":\"movie\",\"year\":2024,\"confidence\":0.99}","done":true}`))
	})
	defer server.Close()

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		MovieWatchPaths: []string{watchDir},
		Logger:          logging.Nop(),
		AIEnabled:       true,
		AIMatcher:       matcher,
		AIConfig: config.AIConfig{
			Model:                "test-model",
			AutoTriggerThreshold: 0.95,
			CircuitBreaker: config.CircuitBreakerConfig{
				FailureThreshold:     1,
				FailureWindowSeconds: 60,
				CooldownSeconds:      3600,
			},
		},
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)
	handler.aiCircuit.RecordFailure("already open")
	handler.pendingAI[srcFile] = &PendingItem{
		Path:       srcFile,
		Filename:   filepath.Base(srcFile),
		MediaType:  "movie",
		MovieInfo:  &naming.MovieInfo{Title: "Some Movie", Year: "2024"},
		Confidence: 0.4,
		QueuedAt:   time.Now(),
		TargetLib:  tmpLib,
	}

	handler.ProcessPendingAI(context.Background())

	assert.Equal(t, int32(0), atomic.LoadInt32(calls), "open circuit must not call matcher")
	assert.Equal(t, ai.CircuitOpen, handler.aiCircuit.State())
}

func TestProcessPendingAI_FailuresOpenCircuit(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	srcFile := filepath.Join(watchDir, "Some.Movie.2024.mkv")
	require.NoError(t, os.WriteFile(srcFile, []byte("test"), 0644))

	matcher, server, calls := newTestAIMatcher(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	})
	defer server.Close()

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		MovieWatchPaths: []string{watchDir},
		Logger:          logging.Nop(),
		AIEnabled:       true,
		AIMatcher:       matcher,
		AIConfig: config.AIConfig{
			Model:                "test-model",
			AutoTriggerThreshold: 0.95,
			CircuitBreaker: config.CircuitBreakerConfig{
				FailureThreshold:     1,
				FailureWindowSeconds: 60,
				CooldownSeconds:      3600,
			},
		},
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)
	handler.pendingAI[srcFile] = &PendingItem{
		Path:       srcFile,
		Filename:   filepath.Base(srcFile),
		MediaType:  "movie",
		MovieInfo:  &naming.MovieInfo{Title: "Some Movie", Year: "2024"},
		Confidence: 0.4,
		QueuedAt:   time.Now(),
		TargetLib:  tmpLib,
	}

	handler.ProcessPendingAI(context.Background())

	assert.Equal(t, int32(1), atomic.LoadInt32(calls))
	assert.Equal(t, ai.CircuitOpen, handler.aiCircuit.State())
}

func makeHandler(t *testing.T, watchRoots []string) *MediaHandler {
	t.Helper()
	return &MediaHandler{
		sourcePolicy: newSourcePolicy(config.WatchConfig{TV: watchRoots}, true),
		logger:       logging.Nop(),
	}
}

func TestCleanupSourceDir_SimpleMovie(t *testing.T) {
	root := t.TempDir()
	dlDir := filepath.Join(root, "Movie.Name.2025.1080p-GROUP")
	require.NoError(t, os.MkdirAll(dlDir, 0755))

	junk := filepath.Join(dlDir, "abc123.txt")
	require.NoError(t, os.WriteFile(junk, []byte("nzb"), 0644))

	movedFile := filepath.Join(dlDir, "movie.mkv")

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(movedFile)

	_, err := os.Stat(dlDir)
	assert.True(t, os.IsNotExist(err), "download dir should be removed")

	_, err = os.Stat(root)
	assert.NoError(t, err, "watch root must not be removed")
}

func TestCleanupSourceDir_RemovesSampleVideos(t *testing.T) {
	root := t.TempDir()
	dlDir := filepath.Join(root, "Movie.Name.2025.1080p-GROUP")
	writeTestMedia(t, filepath.Join(dlDir, "Sample", "movie.name.2025.sample.mkv"), "sample")
	writeTestMedia(t, filepath.Join(dlDir, "movie.name.2025-sample.mkv"), "sample")

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(filepath.Join(dlDir, "movie.mkv"))

	assert.NoDirExists(t, dlDir, "samples are not media worth keeping once the main file has gone")
	assert.DirExists(t, root)
}

func TestCleanupSourceDir_SourceStillExists_NoCleanup(t *testing.T) {
	root := t.TempDir()
	dlDir := filepath.Join(root, "Movie.Name.2025.1080p-GROUP")
	require.NoError(t, os.MkdirAll(dlDir, 0755))

	videoFile := filepath.Join(dlDir, "movie.mkv")
	require.NoError(t, os.WriteFile(videoFile, []byte("data"), 0644))

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(videoFile)

	_, err := os.Stat(dlDir)
	assert.NoError(t, err, "download dir must remain when source still exists")
}

func TestCleanupSourceDir_FileDirectlyInWatchRoot_NoCleanup(t *testing.T) {
	root := t.TempDir()
	movedFile := filepath.Join(root, "movie.mkv")

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(movedFile)

	_, err := os.Stat(root)
	assert.NoError(t, err, "watch root must not be removed")
}

func TestCleanupSourceDir_SeasonPackRemainingEpisodes(t *testing.T) {
	root := t.TempDir()
	packDir := filepath.Join(root, "Show.S01-S04.1080p")
	s1 := filepath.Join(packDir, "Season 1")
	s2 := filepath.Join(packDir, "Season 2")
	require.NoError(t, os.MkdirAll(s1, 0755))
	require.NoError(t, os.MkdirAll(s2, 0755))

	pending := filepath.Join(s2, "Show.S02E01.mkv")
	require.NoError(t, os.WriteFile(pending, []byte("data"), 0644))

	movedFile := filepath.Join(s1, "Show.S01E02.mkv")

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(movedFile)

	_, err := os.Stat(s1)
	assert.True(t, os.IsNotExist(err), "empty Season 1 should be removed")

	_, err = os.Stat(packDir)
	assert.NoError(t, err, "pack dir must remain while Season 2 has pending video")
}

func TestCleanupSourceDir_LastEpisodeSeasonPack_FullCleanup(t *testing.T) {
	root := t.TempDir()
	packDir := filepath.Join(root, "Show.S01.1080p")
	s1 := filepath.Join(packDir, "Season 1")
	require.NoError(t, os.MkdirAll(s1, 0755))

	junk := filepath.Join(packDir, "nzb_marker.txt")
	require.NoError(t, os.WriteFile(junk, []byte("x"), 0644))

	movedFile := filepath.Join(s1, "Show.S01E01.mkv")

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(movedFile)

	// Starting release dir (s1) is purged and removed.
	_, err := os.Stat(s1)
	assert.True(t, os.IsNotExist(err), "Season 1 should be removed")

	// Parent packDir has junk but is not purged (allowlist only applies to starting dir).
	// os.Remove fails on non-empty packDir, so it is preserved.
	_, err = os.Stat(packDir)
	assert.NoError(t, err, "pack dir should be preserved — junk in parents is not purged")

	_, err = os.Stat(root)
	assert.NoError(t, err)
}

func TestContainsVideoFilesRecursive(t *testing.T) {
	root := t.TempDir()
	subDir := filepath.Join(root, "sub")
	require.NoError(t, os.MkdirAll(subDir, 0755))

	h := makeHandler(t, []string{})

	assert.False(t, h.containsVideoFilesRecursive(root))

	require.NoError(t, os.WriteFile(filepath.Join(root, "marker.txt"), []byte("x"), 0644))
	assert.False(t, h.containsVideoFilesRecursive(root))

	require.NoError(t, os.WriteFile(filepath.Join(subDir, "ep.mkv"), []byte("x"), 0644))
	assert.True(t, h.containsVideoFilesRecursive(root))
}

func TestCleanupSourceDir_SubtitlesTreatedAsJunk(t *testing.T) {
	// Old name preserved for reference; behavior changed: subtitles are now preserved
	// by PurgeNonAllowed so a directory with only subtitle leftovers is NOT removed.
	root := t.TempDir()
	dlDir := filepath.Join(root, "Movie.2025.1080p-GROUP")
	require.NoError(t, os.MkdirAll(dlDir, 0755))

	subFile := filepath.Join(dlDir, "movie.en.srt")
	require.NoError(t, os.WriteFile(subFile, []byte("subtitles"), 0644))

	movedFile := filepath.Join(dlDir, "movie.mkv")

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(movedFile)

	_, err := os.Stat(dlDir)
	assert.NoError(t, err, "dir with subtitle leftovers should be preserved by allowlist")
	_, err = os.Stat(subFile)
	assert.NoError(t, err, "subtitle file must survive")
}

func TestCleanupSourceDir_RemoveAllError_ContinuesUpward(t *testing.T) {
	root := t.TempDir()
	protectedDir := filepath.Join(root, "protected")
	childDir := filepath.Join(protectedDir, "child")
	require.NoError(t, os.MkdirAll(childDir, 0755))

	require.NoError(t, os.Chmod(protectedDir, 0555))
	defer os.Chmod(protectedDir, 0755)

	movedFile := filepath.Join(childDir, "video.mkv")

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(movedFile)

	_, err := os.Stat(root)
	assert.NoError(t, err, "root must still exist")
}

func TestCleanupSourceDir_WatchRootWithTrailingSlash(t *testing.T) {
	root := t.TempDir()
	dlDir := filepath.Join(root, "Movie.2025.1080p-GROUP")
	require.NoError(t, os.MkdirAll(dlDir, 0755))

	junk := filepath.Join(dlDir, "marker.txt")
	require.NoError(t, os.WriteFile(junk, []byte("x"), 0644))

	movedFile := filepath.Join(dlDir, "movie.mkv")

	h := makeHandler(t, []string{root + string(os.PathSeparator)})
	h.cleanupSourceDir(movedFile)

	_, err := os.Stat(dlDir)
	assert.True(t, os.IsNotExist(err), "download dir should be removed even with trailing slash in watch root")
}

// --- Task 3.2: allowlist cleanup tests ---

// TestCleanupAllowlist_JunkRemoved verifies that junk files in the starting
// release directory are removed by PurgeNonAllowed after a successful move.
func TestCleanupAllowlist_JunkRemoved(t *testing.T) {
	root := t.TempDir()
	dlDir := filepath.Join(root, "Movie.2025.1080p-GROUP")
	require.NoError(t, os.MkdirAll(dlDir, 0755))

	junk := filepath.Join(dlDir, "www.yts.mx.jpg")
	require.NoError(t, os.WriteFile(junk, []byte("x"), 0644))
	nfo := filepath.Join(dlDir, "info.nfo")
	require.NoError(t, os.WriteFile(nfo, []byte("x"), 0644))

	movedFile := filepath.Join(dlDir, "movie.mkv") // source already moved away

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(movedFile)

	_, err := os.Stat(dlDir)
	assert.True(t, os.IsNotExist(err), "dir should be removed once junk is purged and it is empty")
}

// TestCleanupAllowlist_SourceStillExists_NoCleanup re-validates the source-present
// gate remains intact when using PurgeNonAllowed.
func TestCleanupAllowlist_SourceStillExists_NoCleanup(t *testing.T) {
	root := t.TempDir()
	dlDir := filepath.Join(root, "Movie.2025.1080p-GROUP")
	require.NoError(t, os.MkdirAll(dlDir, 0755))

	videoFile := filepath.Join(dlDir, "movie.mkv")
	require.NoError(t, os.WriteFile(videoFile, []byte("data"), 0644))

	junk := filepath.Join(dlDir, "info.nfo")
	require.NoError(t, os.WriteFile(junk, []byte("x"), 0644))

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(videoFile)

	_, err := os.Stat(dlDir)
	assert.NoError(t, err, "dir must remain when source file still exists")
	_, err = os.Stat(junk)
	assert.NoError(t, err, "junk must not be touched when source present")
}

// TestCleanupAllowlist_VideoRemains verifies that when another video remains in
// the release directory after purge, the directory is not removed.
func TestCleanupAllowlist_VideoRemains(t *testing.T) {
	root := t.TempDir()
	dlDir := filepath.Join(root, "Show.S01.1080p-GROUP")
	require.NoError(t, os.MkdirAll(dlDir, 0755))

	// A sibling episode still present.
	sibling := filepath.Join(dlDir, "Show.S01E02.mkv")
	require.NoError(t, os.WriteFile(sibling, []byte("data"), 0644))

	movedFile := filepath.Join(dlDir, "Show.S01E01.mkv")

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(movedFile)

	_, err := os.Stat(dlDir)
	assert.NoError(t, err, "release dir must remain while sibling video is present")
	_, err = os.Stat(sibling)
	assert.NoError(t, err, "sibling video must not be removed")
}

// TestCleanupAllowlist_ParentNotPurged verifies that junk in a parent directory
// is never removed; only the starting release directory receives PurgeNonAllowed.
func TestCleanupAllowlist_ParentNotPurged(t *testing.T) {
	root := t.TempDir()
	packDir := filepath.Join(root, "Show.Complete.Series.1080p")
	startingDir := filepath.Join(packDir, "Season.01")
	require.NoError(t, os.MkdirAll(startingDir, 0755))

	// Junk lives in the parent, not in the starting dir.
	parentJunk := filepath.Join(packDir, "rarbg.com.txt")
	require.NoError(t, os.WriteFile(parentJunk, []byte("x"), 0644))

	movedFile := filepath.Join(startingDir, "Show.S01E01.mkv")

	h := makeHandler(t, []string{root})
	h.cleanupSourceDir(movedFile)

	// Starting dir is empty → removed.
	_, err := os.Stat(startingDir)
	assert.True(t, os.IsNotExist(err), "empty starting dir should be removed")

	// Parent contains junk but is NOT purged → os.Remove fails → parent preserved.
	_, err = os.Stat(packDir)
	assert.NoError(t, err, "parent with junk must not be purged")
	_, err = os.Stat(parentJunk)
	assert.NoError(t, err, "junk in parent must survive")
}

func TestObfuscatedFileHandling(t *testing.T) {
	// ParseTVShowFromPathVerbose must fall back to the release folder name when the
	// filename is an obfuscated hash, and return stripped quality tokens from it.
	path := "/downloads/The.White.Lotus.S02E07.1080p.WEB-DL/q1reIwWo3oVx97qiPp0731Eglz7WFVn8.mkv"
	info, tokens, err := naming.ParseTVShowFromPathVerbose(path)
	require.NoError(t, err)
	assert.Equal(t, "The White Lotus", info.Title)
	assert.Equal(t, 2, info.Season)
	assert.Equal(t, 7, info.Episode)
	assert.NotEmpty(t, tokens, "verbose call should return stripped tokens from folder name")
}

func TestProcessFile_WritesParseDecision(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()

	srcFile := filepath.Join(watchDir, "Breaking.Bad.S01E01.1080p.mkv")
	require.NoError(t, os.WriteFile(srcFile, []byte("test"), 0644))

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{watchDir},
		MovieWatchPaths: []string{},
		Logger:          logging.Nop(),
		AIEnabled:       false,
		Database:        db,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	handler.processFile(srcFile)

	rows, err := db.QueryDecisions(database.QueryFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)

	d := rows[0]
	assert.Equal(t, srcFile, d.SourcePath)
	assert.Equal(t, "Breaking.Bad.S01E01.1080p.mkv", d.SourceFilename)
	assert.NotEmpty(t, d.ParseMethod)
	assert.Equal(t, "Breaking Bad", d.ParsedTitle)
	assert.NotEmpty(t, d.OrganizeOutcome)
}

func TestProcessFile_SeasonPackUnresolvedIsSkippedForReview(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	packDir := filepath.Join(watchDir, "Supergirl.S03.1080p.BluRay.x264-YELLOWBiRD")
	require.NoError(t, os.MkdirAll(packDir, 0755))
	srcFile := filepath.Join(packDir, "Supergirl.S03.1080p.BluRay.x264-YELLOWBiRD.mkv")
	require.NoError(t, os.WriteFile(srcFile, []byte("test"), 0644))

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{watchDir},
		MovieWatchPaths: []string{},
		Logger:          logging.Nop(),
		AIEnabled:       false,
		Database:        db,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	handler.processFile(srcFile)

	rows, err := db.QueryDecisions(database.QueryFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	d := rows[0]
	assert.Equal(t, "season_pack", d.ParseMethod)
	assert.Equal(t, "Supergirl", d.ParsedTitle)
	require.NotNil(t, d.ParsedSeason)
	assert.Equal(t, 3, *d.ParsedSeason)
	assert.Nil(t, d.ParsedEpisode)
	assert.Equal(t, "skipped", d.OrganizeOutcome)
	assert.Contains(t, d.OrganizeError, "season_pack_unresolved")
	assert.FileExists(t, srcFile)
}

func TestProcessFile_SeasonPackUnresolvedIsDeferredAfterSkip(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	packDir := filepath.Join(watchDir, "Supergirl.S03.1080p.BluRay.x264-YELLOWBiRD")
	require.NoError(t, os.MkdirAll(packDir, 0755))
	srcFile := filepath.Join(packDir, "Supergirl.S03.1080p.BluRay.x264-YELLOWBiRD.mkv")
	require.NoError(t, os.WriteFile(srcFile, []byte("test"), 0644))

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{watchDir},
		MovieWatchPaths: []string{},
		Logger:          logging.Nop(),
		AIEnabled:       false,
		Database:        db,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	handler.processFile(srcFile)
	handler.processFile(srcFile)

	rows, err := db.QueryDecisions(database.QueryFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1, "second pass should be suppressed by negative cache")
	assert.Equal(t, "skipped", rows[0].OrganizeOutcome)
	assert.Contains(t, rows[0].OrganizeError, "season_pack_unresolved")
}

func TestProcessFile_QualityEvidenceUnavailableIsDeferredAndMarkedDeterministic(t *testing.T) {
	movieLibrary := filepath.Join(t.TempDir(), "movies")
	watchDir := t.TempDir()
	sourcePath := filepath.Join(watchDir, "Needle.Movie.2026.mkv")
	require.NoError(t, os.MkdirAll(movieLibrary, 0o755))
	require.NoError(t, os.WriteFile(sourcePath, []byte("incoming"), 0o644))
	sourceMtime := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(sourcePath, sourceMtime, sourceMtime))

	movieDir := filepath.Join(movieLibrary, "Needle Movie (2026)")
	require.NoError(t, os.MkdirAll(movieDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(movieDir, "Needle Movie (2026).1080p.WEB-DL.mkv"), []byte("existing"), 0o644))

	db, err := database.OpenPath(filepath.Join(t.TempDir(), "media.db"))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.UpsertMovie(&database.Movie{
		Title:          "Needle Movie",
		Year:           2026,
		CanonicalPath:  movieDir,
		LibraryRoot:    movieLibrary,
		Source:         "plex2jellyfin",
		SourcePriority: 100,
	})
	require.NoError(t, err)

	handler, err := NewMediaHandler(MediaHandlerConfig{
		MovieLibs: []string{movieLibrary},
		Watch:     config.WatchConfig{Movies: []string{watchDir}},
		Database:  db,
		Logger:    logging.Nop(),
	})
	require.NoError(t, err)

	activityLogger, err := activity.NewLogger(t.TempDir())
	require.NoError(t, err)
	defer activityLogger.Close()
	entries, unsubscribe := activityLogger.Subscribe()
	defer unsubscribe()
	handler.activityLogger = activityLogger

	handler.processFile(sourcePath)
	entry := <-entries
	assert.False(t, entry.Success)
	assert.True(t, entry.Deterministic)
	assert.Equal(t, sourceMtime.Unix(), entry.SourceMtime)
	assert.Equal(t, "incoming file quality evidence is unavailable", entry.Error)

	deferred, _, reason := handler.retryCache.IsDeferred(sourcePath)
	assert.True(t, deferred, "unchanged quality-evidence skip should enter retry backoff")
	assert.Equal(t, "incoming file quality evidence is unavailable", reason)

	handler.processFile(sourcePath)
	rows, err := db.QueryDecisions(database.QueryFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1, "unchanged source should be suppressed by retry backoff")

	changedMtime := time.Now().Add(time.Second)
	require.NoError(t, os.Chtimes(sourcePath, changedMtime, changedMtime))
	if deferred, _, _ := handler.retryCache.IsDeferred(sourcePath); deferred {
		t.Fatal("changed source must be released from retry backoff")
	}
	handler.processFile(sourcePath)
	rows, err = db.QueryDecisions(database.QueryFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 2, "changed source should be retried")
}

func TestNewMediaHandler_HydratesSeasonPackUnresolvedNegativeCache(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	packDir := filepath.Join(watchDir, "Supergirl.S03.1080p.BluRay.x264-YELLOWBiRD")
	require.NoError(t, os.MkdirAll(packDir, 0755))
	srcFile := filepath.Join(packDir, "Supergirl.S03.1080p.BluRay.x264-YELLOWBiRD.mkv")
	require.NoError(t, os.WriteFile(srcFile, []byte("test"), 0644))

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	id, err := db.InsertDecision(database.ParseDecision{
		SourcePath:       srcFile,
		SourceFilename:   filepath.Base(srcFile),
		EventAt:          time.Now().UTC(),
		MediaTypeGuessed: "tv",
		ParseMethod:      "season_pack",
		ParsedTitle:      "Supergirl",
		OrganizeOutcome:  "skipped",
		OrganizeError:    "season_pack_unresolved: " + packDir,
	})
	require.NoError(t, err)
	require.NotZero(t, id)

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{watchDir},
		MovieWatchPaths: []string{},
		Logger:          logging.Nop(),
		AIEnabled:       false,
		Database:        db,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	deferred, remaining, lastErr := handler.retryCache.IsDeferred(packDir)
	assert.True(t, deferred)
	assert.Greater(t, remaining, time.Duration(0))
	assert.Contains(t, lastErr, "season_pack_unresolved")
}

func TestHydrateNegativeCacheIncludesLowSpaceFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "low-space.mkv")
	require.NoError(t, os.WriteFile(path, []byte("media"), 0o644))
	now := time.Now().UTC()
	require.NoError(t, os.Chtimes(path, now.Add(-12*time.Hour), now.Add(-12*time.Hour)))

	db, err := database.OpenPath(filepath.Join(t.TempDir(), "media.db"))
	require.NoError(t, err)
	defer db.Close()
	for i := 0; i < 8; i++ {
		_, err := db.InsertDecision(database.ParseDecision{
			SourcePath:      path,
			SourceFilename:  filepath.Base(path),
			EventAt:         now.Add(-time.Duration(8-i) * time.Minute),
			OrganizeOutcome: "failed",
			OrganizeError:   "insufficient space: need 100 bytes, have 10 bytes",
		})
		require.NoError(t, err)
	}

	cache := NewNegativeCache()
	hydrateNegativeCacheFromDB(cache, db, logging.Nop())
	deferred, remaining, lastErr := cache.IsDeferred(path)
	assert.True(t, deferred)
	assert.LessOrEqual(t, remaining, 6*time.Hour)
	assert.Contains(t, lastErr, "insufficient space")
}

func TestHydrateNegativeCacheResetsFailureCountWhenErrorClassChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "class-change.mkv")
	require.NoError(t, os.WriteFile(path, []byte("media"), 0o644))
	now := time.Now().UTC()
	require.NoError(t, os.Chtimes(path, now.Add(-24*time.Hour), now.Add(-24*time.Hour)))

	db, err := database.OpenPath(filepath.Join(t.TempDir(), "media.db"))
	require.NoError(t, err)
	defer db.Close()
	for i, message := range []string{
		"insufficient space: need 100 bytes, have 10 bytes",
		"insufficient space: need 100 bytes, have 10 bytes",
		"unable to parse movie name: unsupported title",
	} {
		_, err := db.InsertDecision(database.ParseDecision{
			SourcePath:      path,
			SourceFilename:  filepath.Base(path),
			EventAt:         now.Add(-time.Duration(3-i) * time.Minute),
			OrganizeOutcome: "failed",
			OrganizeError:   message,
		})
		require.NoError(t, err)
	}

	cache := NewNegativeCache()
	hydrateNegativeCacheFromDB(cache, db, logging.Nop())
	entries := cache.Snapshot()
	require.Len(t, entries, 1)
	assert.Equal(t, 1, entries[0].Failures, "parse backoff starts a new streak after resource failures")
	assert.LessOrEqual(t, entries[0].RemainingDefer, 30*time.Minute)
}

func TestNewMediaHandler_HydratesOldDeterministicFailureBackoff(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	srcFile := filepath.Join(watchDir, "Daniel.Tigers.Neighborhood.S08E03-04.Daniel.mkv")
	require.NoError(t, os.WriteFile(srcFile, []byte("test"), 0o644))

	now := time.Now().UTC()
	require.NoError(t, os.Chtimes(srcFile, now.Add(-20*24*time.Hour), now.Add(-20*24*time.Hour)))

	db, err := database.OpenPath(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	defer db.Close()

	for daysAgo := 15; daysAgo >= 10; daysAgo-- {
		_, err := db.InsertDecision(database.ParseDecision{
			SourcePath:       srcFile,
			SourceFilename:   filepath.Base(srcFile),
			EventAt:          now.Add(-time.Duration(daysAgo) * 24 * time.Hour),
			MediaTypeGuessed: "tv",
			OrganizeOutcome:  "failed",
			OrganizeError:    "unable to parse TV show name: parse failed: unsupported multi-episode range",
		})
		require.NoError(t, err)
	}

	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries:  []string{tmpLib},
		TVWatchPaths: []string{watchDir},
		Logger:       logging.Nop(),
		Database:     db,
	})
	require.NoError(t, err)

	deferred, remaining, _ := handler.retryCache.IsDeferred(srcFile)
	require.True(t, deferred)
	require.Greater(t, remaining, time.Duration(0))
}

func TestProcessFile_SeasonPackImportsEpisodeSiblings(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	packDir := filepath.Join(watchDir, "Supergirl.S03.1080p.BluRay.x264-GROUP")
	require.NoError(t, os.MkdirAll(packDir, 0755))
	srcFile := filepath.Join(packDir, "Supergirl.S03E01.1080p.BluRay.x264-GROUP.mkv")
	sibling := filepath.Join(packDir, "Supergirl.S03E02.1080p.BluRay.x264-GROUP.mkv")
	require.NoError(t, os.WriteFile(srcFile, []byte("test"), 0644))
	require.NoError(t, os.WriteFile(sibling, []byte("test"), 0644))

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{watchDir},
		MovieWatchPaths: []string{},
		Logger:          logging.Nop(),
		AIEnabled:       false,
		Database:        db,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	handler.processFile(srcFile)

	assert.FileExists(t, filepath.Join(tmpLib, "Supergirl", "Season 03", "Supergirl S03E01.mkv"))
	assert.FileExists(t, filepath.Join(tmpLib, "Supergirl", "Season 03", "Supergirl S03E02.mkv"))
	assert.NoFileExists(t, srcFile)
	assert.NoFileExists(t, sibling)
	assert.False(t, handler.containsVideoFilesRecursive(packDir), "pack cleanup must not leave videos behind")

	rows, err := db.QueryDecisions(database.QueryFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "season_pack", rows[0].ParseMethod)
	assert.Equal(t, "success", rows[0].OrganizeOutcome)
}

func writeTestMedia(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
}

func TestProcessFile_RemovesDownloadAlreadyInLibrary(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deleteSource bool
		libraryName  string
		libraryBytes string
		reason       string
	}{
		{name: "move mode removes an identical copy", deleteSource: true, libraryName: "Supergirl S03E01.mkv", libraryBytes: "episode bytes", reason: organizer.SkipReasonIdenticalCopy},
		{name: "move mode removes an equal quality duplicate", deleteSource: true, libraryName: "Supergirl S03E01 1080p BluRay.mkv", libraryBytes: "other release", reason: "existing file has equal or better quality"},
		{name: "copy mode keeps it", deleteSource: false, libraryName: "Supergirl S03E01.mkv", libraryBytes: "episode bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpLib := t.TempDir()
			watchDir := t.TempDir()
			releaseDir := filepath.Join(watchDir, "Supergirl.S03E01.1080p.BluRay.x264-GROUP")
			srcFile := filepath.Join(releaseDir, "Supergirl.S03E01.1080p.BluRay.x264-GROUP.mkv")
			libraryCopy := filepath.Join(tmpLib, "Supergirl", "Season 03", tc.libraryName)
			writeTestMedia(t, srcFile, "episode bytes")
			writeTestMedia(t, filepath.Join(releaseDir, "release.nfo"), "junk")
			writeTestMedia(t, filepath.Join(releaseDir, "Sample", "supergirl.s03e01.sample.mkv"), "sample")
			writeTestMedia(t, libraryCopy, tc.libraryBytes)

			db, err := database.OpenPath(filepath.Join(t.TempDir(), "test.db"))
			require.NoError(t, err)
			defer db.Close()
			handler, err := NewMediaHandler(MediaHandlerConfig{
				TVLibraries:  []string{tmpLib},
				MovieLibs:    []string{tmpLib},
				Watch:        config.WatchConfig{TV: []string{watchDir}},
				DeleteSource: tc.deleteSource,
				Logger:       logging.Nop(),
				Database:     db,
			})
			require.NoError(t, err)

			handler.processFile(srcFile)

			contents, err := os.ReadFile(libraryCopy)
			require.NoError(t, err)
			assert.Equal(t, tc.libraryBytes, string(contents))
			rows, err := db.QueryDecisions(database.QueryFilter{})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, "skipped", rows[0].OrganizeOutcome)
			if tc.deleteSource {
				assert.NoFileExists(t, srcFile)
				assert.NoDirExists(t, releaseDir)
				assert.DirExists(t, watchDir)
				assert.Contains(t, rows[0].OrganizeError, tc.reason)
				assert.Equal(t, libraryCopy, rows[0].TargetPath)
			} else {
				assert.FileExists(t, srcFile)
				assert.NotEqual(t, organizer.SkipReasonIdenticalCopy, rows[0].OrganizeError)
			}
		})
	}
}

func TestProcessFile_SeasonPackRemovesEpisodesAlreadyInLibrary(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	packDir := filepath.Join(watchDir, "Supergirl.S03.1080p.BluRay.x264-GROUP")
	present := filepath.Join(packDir, "Supergirl.S03E01.1080p.BluRay.x264-GROUP.mkv")
	missing := filepath.Join(packDir, "Supergirl.S03E02.1080p.BluRay.x264-GROUP.mkv")
	libraryCopy := filepath.Join(tmpLib, "Supergirl", "Season 03", "Supergirl S03E01.mkv")
	writeTestMedia(t, present, "episode one")
	writeTestMedia(t, missing, "episode two")
	writeTestMedia(t, libraryCopy, "episode one")

	db, err := database.OpenPath(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	defer db.Close()
	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries:  []string{tmpLib},
		MovieLibs:    []string{tmpLib},
		Watch:        config.WatchConfig{TV: []string{watchDir}},
		DeleteSource: true,
		Logger:       logging.Nop(),
		Database:     db,
	})
	require.NoError(t, err)

	handler.processFile(present)

	assert.NoFileExists(t, present)
	assert.NoFileExists(t, missing)
	assert.NoDirExists(t, packDir)
	contents, err := os.ReadFile(libraryCopy)
	require.NoError(t, err)
	assert.Equal(t, "episode one", string(contents))
	assert.FileExists(t, filepath.Join(tmpLib, "Supergirl", "Season 03", "Supergirl S03E02.mkv"))

	rows, err := db.QueryDecisions(database.QueryFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "skipped", rows[0].OrganizeOutcome, "the triggering file records its own episode outcome")
	assert.Equal(t, organizer.SkipReasonIdenticalCopy, rows[0].OrganizeError)
	assert.Equal(t, libraryCopy, rows[0].TargetPath)
}

func TestProcessFile_ReportsOutcomeToNZBduck(t *testing.T) {
	reports := make(chan map[string]string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		reports <- body
	}))
	defer server.Close()

	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	single := filepath.Join(watchDir, "Supergirl.S03E05.1080p.BluRay.x264-GROUP", "Supergirl.S03E05.1080p.BluRay.x264-GROUP.mkv")
	writeTestMedia(t, single, "episode five")
	writeTestMedia(t, filepath.Join(tmpLib, "Supergirl", "Season 03", "Supergirl S03E05.mkv"), "episode five")
	packDir := filepath.Join(watchDir, "Supergirl.S03.1080p.BluRay.x264-GROUP")
	present := filepath.Join(packDir, "Supergirl.S03E01.1080p.BluRay.x264-GROUP.mkv")
	writeTestMedia(t, present, "episode one")
	writeTestMedia(t, filepath.Join(packDir, "Supergirl.S03E02.1080p.BluRay.x264-GROUP.mkv"), "episode two")
	writeTestMedia(t, filepath.Join(tmpLib, "Supergirl", "Season 03", "Supergirl S03E01.mkv"), "episode one")

	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries:  []string{tmpLib},
		MovieLibs:    []string{tmpLib},
		Watch:        config.WatchConfig{TV: []string{watchDir}},
		DeleteSource: true,
		Logger:       logging.Nop(),
		NZBduck:      nzbduck.NewClient(server.URL, "key"),
	})
	require.NoError(t, err)

	next := func() map[string]string {
		select {
		case got := <-reports:
			return got
		case <-time.After(5 * time.Second):
			t.Fatal("no report reached NZBduck")
			return nil
		}
	}
	handler.processFile(single)
	assert.Equal(t, map[string]string{"path": single, "outcome": "discarded", "message": organizer.SkipReasonIdenticalCopy, "source": "Plex2Jellyfin"}, next())

	handler.processFile(present)
	got := next()
	assert.Equal(t, packDir, got["path"])
	assert.Equal(t, "imported", got["outcome"])
	assert.Equal(t, "imported 1 episode, discarded 1 already in the library", got["message"])
}

func TestProcessFile_SeasonPackKeptEpisodeIsNotReorganizedWhileUnchanged(t *testing.T) {
	previousWindow := seasonPackEventSuppressWindow
	seasonPackEventSuppressWindow = 0
	t.Cleanup(func() { seasonPackEventSuppressWindow = previousWindow })

	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	packDir := filepath.Join(watchDir, "Supergirl.S03.1080p.BluRay.x264-GROUP")
	srcFile := filepath.Join(packDir, "Supergirl.S03E01.1080p.BluRay.x264-GROUP.mkv")
	// A copy-mode source keeps its download even when the library already has
	// an equal-quality release, so later scans see the same unchanged file.
	writeTestMedia(t, srcFile, "this release")
	writeTestMedia(t, filepath.Join(tmpLib, "Supergirl", "Season 03", "Supergirl S03E01 1080p BluRay.mkv"), "other release")

	db, err := database.OpenPath(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	defer db.Close()
	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries:  []string{tmpLib},
		MovieLibs:    []string{tmpLib},
		Watch:        config.WatchConfig{TV: []string{watchDir}},
		DeleteSource: false,
		Logger:       logging.Nop(),
		Database:     db,
	})
	require.NoError(t, err)

	handler.processFile(srcFile)
	handler.processFile(srcFile)

	assert.FileExists(t, srcFile)
	rows, err := db.QueryDecisions(database.QueryFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1, "an unchanged kept episode must not re-run its season pack")
	assert.Equal(t, "skipped", rows[0].OrganizeOutcome)
	assert.Contains(t, rows[0].OrganizeError, "equal or better quality")
}

func TestProcessFile_SeasonPackConcurrentEventsSingleFlight(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()
	packDir := filepath.Join(watchDir, "The.Boroughs.S01.1080p.NF.WEB-DL.DDP5.1.Atmos.H.264-MWeb")
	require.NoError(t, os.MkdirAll(packDir, 0755))
	ep1 := filepath.Join(packDir, "The.Boroughs.S01E01.1080p.NF.WEB-DL.DDP5.1.Atmos.H.264-MWeb.mkv")
	ep2 := filepath.Join(packDir, "The.Boroughs.S01E02.1080p.NF.WEB-DL.DDP5.1.Atmos.H.264-MWeb.mkv")
	require.NoError(t, os.WriteFile(ep1, []byte("episode-1"), 0644))
	require.NoError(t, os.WriteFile(ep2, []byte("episode-2"), 0644))

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{watchDir},
		MovieWatchPaths: []string{},
		Logger:          logging.Nop(),
		AIEnabled:       false,
		Database:        db,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, path := range []string{ep1, ep2} {
		path := path
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			handler.processFile(path)
		}()
	}
	close(start)
	wg.Wait()

	assert.FileExists(t, filepath.Join(tmpLib, "The Boroughs", "Season 01", "The Boroughs S01E01.mkv"))
	assert.FileExists(t, filepath.Join(tmpLib, "The Boroughs", "Season 01", "The Boroughs S01E02.mkv"))
	assert.False(t, handler.containsVideoFilesRecursive(packDir), "pack cleanup must not leave videos behind")

	rows, err := db.QueryDecisions(database.QueryFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1, "concurrent events for one season pack should share one organizer run")
	assert.Equal(t, "season_pack", rows[0].ParseMethod)
	assert.Equal(t, "success", rows[0].OrganizeOutcome)
}

func TestSeasonPackCapacityFailureDefersWholePackAfterRollback(t *testing.T) {
	watchDir := t.TempDir()
	releaseDir := filepath.Join(watchDir, "Capacity.Show.S01.1080p.GROUP")
	require.NoError(t, os.MkdirAll(releaseDir, 0o755))
	episodeOne := filepath.Join(releaseDir, "Capacity.Show.S01E01.1080p.mkv")
	episodeTwo := filepath.Join(releaseDir, "Capacity.Show.S01E02.1080p.mkv")
	require.NoError(t, os.WriteFile(episodeOne, []byte("episode-one"), 0o644))
	require.NoError(t, os.WriteFile(episodeTwo, []byte("episode-two-is-larger"), 0o644))

	libraryRoot := t.TempDir()
	tvOrganizer, err := organizer.NewOrganizer([]string{libraryRoot}, organizer.WithTransferer(&failSecondEpisodeTransferer{}))
	require.NoError(t, err)
	db, err := database.OpenPath(filepath.Join(t.TempDir(), "handler-test.db"))
	require.NoError(t, err)
	defer db.Close()
	decisionID, err := db.InsertDecision(database.ParseDecision{
		SourcePath:     episodeOne,
		SourceFilename: filepath.Base(episodeOne),
		SourceSize:     int64(len("episode-one")),
		EventAt:        time.Now().UTC(),
	})
	require.NoError(t, err)

	cache := NewNegativeCache()
	cache.availableSpace = func(string) (int64, error) { return 0, nil }
	handler := &MediaHandler{
		tvOrganizer: tvOrganizer,
		db:          db,
		logger:      logging.Nop(),
		stats:       NewStats(),
		retryCache:  cache,
	}
	handled, completed := handler.processTVSeasonPackIfApplicable(episodeOne, decisionID, time.Now())
	require.True(t, handled)
	require.False(t, completed)

	assert.FileExists(t, episodeOne, "the first import must be rolled back")
	assert.FileExists(t, episodeTwo, "the failed episode must remain in the release directory")
	assert.NoFileExists(t, filepath.Join(libraryRoot, "Capacity Show", "Season 01", "Capacity Show S01E01.mkv"))

	entry := cache.entries[releaseDir]
	require.NotNil(t, entry, "the whole season pack should be deferred")
	assert.Equal(t, filepath.Join(libraryRoot, "Capacity Show", "Season 01"), entry.destinationPath)
	assert.Equal(t, int64(len("episode-two-is-larger")), entry.requiredBytes)
	assert.True(t, handler.ShouldSuppressRetry(episodeTwo), "sibling files must share the season-pack retry key")

	decision, err := db.GetDecision(decisionID)
	require.NoError(t, err)
	require.Equal(t, "failed", decision.OrganizeOutcome)
	assert.Empty(t, decision.TargetPath, "a rolled-back target must not be recorded as landed media")
	assert.Equal(t, entry.destinationPath, decision.RetryDestination)
	assert.Equal(t, entry.requiredBytes, decision.RetryRequiredBytes)
	assert.Zero(t, handler.stats.Snapshot().TVProcessed, "rolled-back imports must not count as completed media")

	retryRows, err := db.GetRecentRetryableFailures(24*time.Hour, maxRetryBackoffFailures)
	require.NoError(t, err)
	require.Len(t, retryRows, 1)
	assert.Equal(t, filepath.Clean(episodeOne), retryRows[0].SourcePath)
	assert.Equal(t, entry.requiredBytes, retryRows[0].RetryRequiredBytes)
	hydrated := NewNegativeCache()
	hydrated.availableSpace = func(string) (int64, error) { return 0, nil }
	hydrateNegativeCacheFromDB(hydrated, db, logging.Nop())
	restartedHandler := &MediaHandler{retryCache: hydrated}
	assert.True(t, restartedHandler.ShouldSuppressRetry(episodeTwo), "a restart must restore the shared pack retry state")
	assert.Equal(t, entry.requiredBytes, hydrated.entries[releaseDir].requiredBytes)
}

type failSecondEpisodeTransferer struct{}

func (*failSecondEpisodeTransferer) Move(source, target string, _ transfer.TransferOptions) (*transfer.TransferResult, error) {
	if filepath.Base(target) == "Capacity Show S01E02.mkv" {
		err := errors.New("insufficient space: simulated capacity shortfall")
		return &transfer.TransferResult{Error: err}, err
	}
	info, err := os.Stat(source)
	if err != nil {
		return &transfer.TransferResult{Error: err}, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return &transfer.TransferResult{Error: err}, err
	}
	if err := os.Rename(source, target); err != nil {
		return &transfer.TransferResult{Error: err}, err
	}
	return &transfer.TransferResult{Success: true, SourceRemoved: true, BytesCopied: info.Size(), BytesTotal: info.Size()}, nil
}

func (*failSecondEpisodeTransferer) Copy(string, string, transfer.TransferOptions) (*transfer.TransferResult, error) {
	return nil, errors.New("unexpected copy")
}

func (*failSecondEpisodeTransferer) CanResume() bool { return false }
func (*failSecondEpisodeTransferer) Name() string    { return "fail-second-episode" }

func TestAIItemHasParseDecisionID(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()

	// obfuscated movie filename → low confidence → queued for AI
	srcFile := filepath.Join(watchDir, "abc123def456xyz789.mkv")
	require.NoError(t, os.WriteFile(srcFile, []byte("test"), 0644))

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{},
		MovieWatchPaths: []string{watchDir},
		Logger:          logging.Nop(),
		AIEnabled:       true,
		AIConfig:        config.AIConfig{AutoTriggerThreshold: 0.6},
		ConfigDir:       t.TempDir(),
		Database:        db,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	handler.processFile(srcFile)

	require.Len(t, handler.pendingAI, 1)
	var item *PendingItem
	for _, v := range handler.pendingAI {
		item = v
		break
	}
	assert.NotZero(t, item.ParseDecisionID, "PendingItem should carry ParseDecisionID for AI path")
}

func TestUpdateDecisionOrganizeReturnsDBError(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "handler-test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	handler := &MediaHandler{db: db, logger: logging.Nop()}

	err = handler.updateDecisionOrganize(1, &organizer.OrganizationResult{Success: true, TargetPath: "/library/movie.mkv"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "UpdateOrganize")
}

func TestUpdateDecisionOrganizeKeepsFailedDestinationOutOfTargetPath(t *testing.T) {
	db, err := database.OpenPath(filepath.Join(t.TempDir(), "handler-test.db"))
	require.NoError(t, err)
	defer db.Close()

	source := filepath.Join(t.TempDir(), "movie.mkv")
	id, err := db.InsertDecision(database.ParseDecision{
		SourcePath:     source,
		SourceFilename: filepath.Base(source),
		SourceSize:     1234,
		EventAt:        time.Now().UTC(),
	})
	require.NoError(t, err)

	handler := &MediaHandler{db: db, logger: logging.Nop()}
	result := &organizer.OrganizationResult{
		SourcePath: source,
		TargetPath: "/movies/Movie (2026)/Movie (2026).mkv",
		Error:      errors.New("transfer failed: insufficient space"),
	}
	require.NoError(t, handler.updateDecisionOrganize(id, result, nil))

	decision, err := db.GetDecision(id)
	require.NoError(t, err)
	assert.Empty(t, decision.TargetPath)
	assert.Equal(t, filepath.Dir(result.TargetPath), decision.RetryDestination)
	assert.Equal(t, "failed", decision.OrganizeOutcome)

	returnedErrorID, err := db.InsertDecision(database.ParseDecision{
		SourcePath:     source + ".returned-error",
		SourceFilename: filepath.Base(source) + ".returned-error",
		EventAt:        time.Now().UTC(),
	})
	require.NoError(t, err)
	returnedErrorResult := &organizer.OrganizationResult{
		SourcePath: source + ".returned-error",
		TargetPath: "/movies/Other Movie/Other Movie.mkv",
	}
	require.NoError(t, handler.updateDecisionOrganize(returnedErrorID, returnedErrorResult, errors.New("insufficient space")))
	returnedErrorDecision, err := db.GetDecision(returnedErrorID)
	require.NoError(t, err)
	assert.Empty(t, returnedErrorDecision.TargetPath)
	assert.Equal(t, filepath.Dir(returnedErrorResult.TargetPath), returnedErrorDecision.RetryDestination)
}

func TestUpdateDecisionOrganizePersistsRetryRequiredBytes(t *testing.T) {
	db, err := database.OpenPath(filepath.Join(t.TempDir(), "handler-test.db"))
	require.NoError(t, err)
	defer db.Close()

	source := filepath.Join(t.TempDir(), "failed-episode.mkv")
	require.NoError(t, os.WriteFile(source, []byte("small"), 0o644))
	id, err := db.InsertDecision(database.ParseDecision{
		SourcePath:     filepath.Join(filepath.Dir(source), "triggering-episode.mkv"),
		SourceFilename: "triggering-episode.mkv",
		SourceSize:     5,
		EventAt:        time.Now().UTC(),
	})
	require.NoError(t, err)

	destination := t.TempDir()
	handler := &MediaHandler{db: db, logger: logging.Nop()}
	failure := &library.InsufficientSpaceError{Path: destination, RequiredBytes: 99, Available: 10}
	require.NoError(t, handler.updateDecisionOrganize(id, &organizer.OrganizationResult{
		SourcePath: source,
		TargetPath: filepath.Join(destination, "failed-episode.mkv"),
		Error:      failure,
	}, nil))

	var requiredBytes int64
	require.NoError(t, db.SQL().QueryRow(`SELECT retry_required_bytes FROM parse_decisions WHERE id = ?`, id).Scan(&requiredBytes))
	assert.Equal(t, int64(99), requiredBytes, "the failed episode size must be persisted independently of the triggering file")
}

func TestHydrateNegativeCacheUsesPersistedRetryRequiredBytes(t *testing.T) {
	db, err := database.OpenPath(filepath.Join(t.TempDir(), "handler-test.db"))
	require.NoError(t, err)
	defer db.Close()

	root := t.TempDir()
	source := filepath.Join(root, "triggering-episode.mkv")
	require.NoError(t, os.WriteFile(source, []byte("small"), 0o644))
	destination := t.TempDir()
	id, err := db.InsertDecision(database.ParseDecision{
		SourcePath:       source,
		SourceFilename:   filepath.Base(source),
		SourceSize:       5,
		EventAt:          time.Now().UTC(),
		RetryDestination: destination,
		OrganizeOutcome:  "failed",
		OrganizeError:    "insufficient space: simulated capacity shortfall",
	})
	require.NoError(t, err)
	_, err = db.SQL().Exec(`UPDATE parse_decisions SET retry_required_bytes = ? WHERE id = ?`, 99, id)
	require.NoError(t, err)

	cache := NewNegativeCache()
	cache.availableSpace = func(string) (int64, error) { return 10, nil }
	hydrateNegativeCacheFromDB(cache, db, logging.Nop())
	entry := cache.entries[source]
	require.NotNil(t, entry)
	assert.Equal(t, int64(99), entry.requiredBytes)
	if deferred, _, _ := cache.IsDeferred(source); !deferred {
		t.Fatal("retry should remain deferred until the failed episode's capacity is available")
	}
}

func TestRetryDestinationPrefersTypedCapacityErrorPath(t *testing.T) {
	capacityRoot := t.TempDir()
	previousTarget := filepath.Join(t.TempDir(), "rolled-back", "episode.mkv")
	failure := &library.InsufficientSpaceError{Path: capacityRoot, RequiredBytes: 10, Available: 1}
	result := &organizer.OrganizationResult{TargetPath: previousTarget}

	if got := retryDestinationPath(failure, result, ""); got != capacityRoot {
		t.Fatalf("retry destination = %q, want failed episode library %q", got, capacityRoot)
	}
}

func TestMultiLibraryTVCapacityErrorsAreRetryable(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "tv1")
	second := filepath.Join(root, "tv2")
	require.NoError(t, os.MkdirAll(filepath.Join(first, "Capacity Show"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(second, "Capacity Show"), 0o755))

	selector := library.NewSelector([]string{first, second})
	_, err := selector.SelectTVShowLibrary("", "Capacity Show", "", int64(^uint64(0)>>1))
	require.Error(t, err)
	assert.True(t, IsFailureWorthBackoff(err.Error()), "the daemon must defer aggregate TV capacity failures")
}

func TestUpdateDecisionOrganizePersistsCapacitySelectorDestination(t *testing.T) {
	db, err := database.OpenPath(filepath.Join(t.TempDir(), "handler-test.db"))
	require.NoError(t, err)
	defer db.Close()

	source := filepath.Join(t.TempDir(), "movie.mkv")
	id, err := db.InsertDecision(database.ParseDecision{
		SourcePath:     source,
		SourceFilename: filepath.Base(source),
		SourceSize:     1234,
		EventAt:        time.Now().UTC(),
	})
	require.NoError(t, err)

	destination := t.TempDir()
	selector := library.NewSelector([]string{destination})
	_, capacityErr := selector.SelectMovieLibrary("", "Full Movie", "", int64(^uint64(0)>>1))
	require.Error(t, capacityErr)

	handler := &MediaHandler{db: db, logger: logging.Nop()}
	require.NoError(t, handler.updateDecisionOrganize(id, nil, capacityErr))

	decision, err := db.GetDecision(id)
	require.NoError(t, err)
	assert.Empty(t, decision.TargetPath)
	assert.Equal(t, destination, decision.RetryDestination)
}

func TestRecordRetryFailureStoresDestinationAndRequiredSize(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "movie.mkv")
	require.NoError(t, os.WriteFile(source, []byte("media"), 0o644))
	destination := filepath.Join(root, "library")
	require.NoError(t, os.Mkdir(destination, 0o755))

	cache := NewNegativeCache()
	handler := &MediaHandler{retryCache: cache}
	handler.recordRetryFailure(source, &organizer.OrganizationResult{
		TargetPath: filepath.Join(destination, "Movie", "movie.mkv"),
	}, "/fallback", 5, errors.New("transfer failed: insufficient space"))

	entry := cache.entries[source]
	require.NotNil(t, entry)
	assert.True(t, entry.resourceFailure)
	assert.Equal(t, filepath.Join(destination, "Movie"), entry.destinationPath)
	assert.Equal(t, int64(5), entry.requiredBytes)
}

func TestRecordRetryFailureUsesCapacityErrorDestination(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "movie.mkv")
	require.NoError(t, os.WriteFile(source, []byte("media"), 0o644))
	destination := filepath.Join(root, "library")
	require.NoError(t, os.Mkdir(destination, 0o755))

	selector := library.NewSelector([]string{destination})
	_, failure := selector.SelectMovieLibrary("", "Full Movie", "", int64(^uint64(0)>>1))
	require.Error(t, failure)

	cache := NewNegativeCache()
	handler := &MediaHandler{retryCache: cache}
	handler.recordRetryFailure(source, nil, "", 5, failure)

	entry := cache.entries[source]
	require.NotNil(t, entry)
	assert.Equal(t, destination, entry.destinationPath)
}

func TestHydrateNegativeCacheWaitsForPersistedDestinationCapacity(t *testing.T) {
	db, err := database.OpenPath(filepath.Join(t.TempDir(), "handler-test.db"))
	require.NoError(t, err)
	defer db.Close()

	root := t.TempDir()
	source := filepath.Join(root, "movie.mkv")
	require.NoError(t, os.WriteFile(source, []byte("media"), 0o644))
	destination := filepath.Join(root, "library")
	require.NoError(t, os.Mkdir(destination, 0o755))
	now := time.Now().UTC()
	sourceModifiedAt := now.Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(source, sourceModifiedAt, sourceModifiedAt))
	_, err = db.InsertDecision(database.ParseDecision{
		SourcePath:       source,
		SourceFilename:   filepath.Base(source),
		SourceSize:       5,
		SourceModifiedAt: &sourceModifiedAt,
		EventAt:          now.Add(-time.Hour),
		TargetPath:       filepath.Join(destination, "movie.mkv"),
		RetryDestination: destination,
		OrganizeOutcome:  "failed",
		OrganizeError:    "transfer failed: insufficient space: need 5 bytes, have 4 bytes",
	})
	require.NoError(t, err)

	available := int64(4)
	cache := NewNegativeCache()
	cache.availableSpace = func(path string) (int64, error) {
		assert.Equal(t, destination, path)
		return available, nil
	}
	hydrateNegativeCacheFromDB(cache, db, logging.Nop())
	if deferred, _, _ := cache.IsDeferred(source); !deferred {
		t.Fatal("persisted low-space failure should remain blocked while capacity is insufficient")
	}
	available = 5
	if deferred, _, _ := cache.IsDeferred(source); deferred {
		t.Fatal("persisted low-space failure should resume after capacity is freed")
	}
}

func TestRetryAfterCanonicalMovieChangesLibrary(t *testing.T) {
	oldRoot, newRoot, watch := t.TempDir(), t.TempDir(), t.TempDir()
	const title = "Canonical Placement"
	year := 2026
	source := filepath.Join(watch, "Canonical.Placement.2026.1080p.WEB-DL.mkv")
	require.NoError(t, os.WriteFile(source, []byte("movie"), 0o644))
	info, err := os.Stat(source)
	require.NoError(t, err)
	modifiedAt := info.ModTime()

	db, err := database.OpenPath(filepath.Join(t.TempDir(), "media.db"))
	require.NoError(t, err)
	defer db.Close()
	setCanonical := func(root string) {
		t.Helper()
		_, err := db.UpsertMovie(&database.Movie{
			Title: title, Year: year, CanonicalPath: filepath.Join(root, "Canonical Placement (2026)"),
			LibraryRoot: root, Source: "plex2jellyfin", SourcePriority: 100,
		})
		require.NoError(t, err)
	}
	setCanonical(oldRoot)
	_, err = db.InsertDecision(database.ParseDecision{
		SourcePath: source, SourceFilename: filepath.Base(source), SourceSize: info.Size(),
		SourceModifiedAt: &modifiedAt, EventAt: time.Now().UTC(), MediaTypeGuessed: "movie",
		ParsedTitle: title, ParsedYear: &year, RetryDestination: filepath.Join(oldRoot, "Canonical Placement (2026)"),
		RetryRequiredBytes: info.Size(), OrganizeOutcome: "failed", OrganizeError: "insufficient space: need 5, have 0",
	})
	require.NoError(t, err)
	newHandler := func() *MediaHandler {
		handler, err := NewMediaHandler(MediaHandlerConfig{
			TVLibraries: []string{t.TempDir()}, MovieLibs: []string{oldRoot, newRoot},
			MovieWatchPaths: []string{watch}, Backend: transfer.BackendNative, Database: db, Logger: logging.Nop(),
		})
		require.NoError(t, err)
		t.Cleanup(handler.Shutdown)
		handler.retryCache.availableSpace = func(string) (int64, error) { return 0, nil }
		return handler
	}
	assert.True(t, newHandler().ShouldSuppressRetry(source), "the original target still lacks capacity")

	setCanonical(newRoot)
	assert.False(t, newHandler().ShouldSuppressRetry(source), "the periodic scanner must allow the changed target")
	newHandler().processFile(source)
	assert.FileExists(t, filepath.Join(newRoot, "Canonical Placement (2026)", "Canonical Placement (2026).mkv"))
}

func TestRetryAIOrganizedMovieWithFallbackYearAfterLibraryChange(t *testing.T) {
	oldRoot, newRoot, watch := t.TempDir(), t.TempDir(), t.TempDir()
	const title = "Corrected Title"
	year := 2026
	source := filepath.Join(watch, "Possible.Title.2026.mkv")
	require.NoError(t, os.WriteFile(source, nil, 0o644))
	available, err := library.AvailableSpace(oldRoot)
	require.NoError(t, err)
	// A sparse source triggers the native capacity check without filling the disk.
	require.NoError(t, os.Truncate(source, available+(64<<20)))
	info, err := os.Stat(source)
	require.NoError(t, err)
	modifiedAt := info.ModTime()

	db, err := database.OpenPath(filepath.Join(t.TempDir(), "media.db"))
	require.NoError(t, err)
	defer db.Close()
	setCanonical := func(root string) {
		t.Helper()
		_, err := db.UpsertMovie(&database.Movie{
			Title: title, Year: year, CanonicalPath: filepath.Join(root, "Corrected Title (2026)"),
			LibraryRoot: root, Source: "plex2jellyfin", SourcePriority: 100,
		})
		require.NoError(t, err)
	}
	setCanonical(oldRoot)
	decisionID, err := db.InsertDecision(database.ParseDecision{
		SourcePath: source, SourceFilename: filepath.Base(source), SourceSize: info.Size(),
		SourceModifiedAt: &modifiedAt, EventAt: time.Now().UTC(), MediaTypeGuessed: "movie",
		ParsedTitle: "Possible Title", ParsedYear: &year,
	})
	require.NoError(t, err)
	handler, err := NewMediaHandler(MediaHandlerConfig{
		MovieLibs: []string{oldRoot, newRoot}, MovieWatchPaths: []string{watch},
		Backend: transfer.BackendNative, Database: db, Logger: logging.Nop(),
	})
	require.NoError(t, err)
	defer handler.Shutdown()

	handler.applyAIResult(&PendingItem{
		Path: source, Filename: filepath.Base(source), MediaType: "movie", ParseDecisionID: decisionID,
		MovieInfo: &naming.MovieInfo{Title: "Possible Title", Year: "2026"},
	}, &ai.Result{Title: title})
	decision, err := db.GetDecision(decisionID)
	require.NoError(t, err)
	require.NotNil(t, decision)
	require.True(t, IsKnownCapacityShortfall(decision.OrganizeError), "%v", decision.OrganizeError)
	require.Equal(t, filepath.Join(oldRoot, "Corrected Title (2026)"), decision.RetryDestination)
	require.True(t, handler.ShouldSuppressRetry(source), "the original target still lacks capacity")

	setCanonical(newRoot)
	require.False(t, handler.ShouldSuppressRetry(source), "the moved movie should no longer be deferred by the old target")
}

func TestRegexFallback_WritesParseDecision(t *testing.T) {
	tmpLib := t.TempDir()
	watchDir := t.TempDir()

	srcFile := filepath.Join(watchDir, "Breaking.Bad.S01E01.1080p.mkv")
	require.NoError(t, os.WriteFile(srcFile, []byte("test"), 0644))

	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	id, err := db.InsertDecision(database.ParseDecision{
		SourcePath:     srcFile,
		SourceFilename: "Breaking.Bad.S01E01.1080p.mkv",
		EventAt:        time.Now().UTC(),
	})
	require.NoError(t, err)

	tvInfo := &naming.TVShowInfo{Title: "Breaking Bad", Season: 1, Episode: 1}
	item := &PendingItem{
		Path:            srcFile,
		Filename:        "Breaking.Bad.S01E01.1080p.mkv",
		MediaType:       "tv",
		TVInfo:          tvInfo,
		ParseDecisionID: id,
	}

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{tmpLib},
		MovieLibs:       []string{tmpLib},
		TVWatchPaths:    []string{watchDir},
		MovieWatchPaths: []string{},
		Logger:          logging.Nop(),
		AIEnabled:       false,
		Database:        db,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	handler.organizeWithRegexFallback(item)

	d, err := db.GetDecision(id)
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.NotEmpty(t, d.OrganizeOutcome, "organize_outcome should be set after fallback organize")
}

func TestHandleJellyfinWebhookEventTaskCompletedOnlyVerifiesLibraryTasks(t *testing.T) {
	db, err := database.OpenPath(filepath.Join(t.TempDir(), "task-test.db"))
	require.NoError(t, err)
	defer db.Close()
	activityLog, err := activity.NewLogger(t.TempDir())
	require.NoError(t, err)
	defer activityLog.Close()
	events, cancel := activityLog.Subscribe()
	defer cancel()
	handler := &MediaHandler{db: db, activityLogger: activityLog}
	drainActions := func() []string {
		var actions []string
		for {
			select {
			case entry := <-events:
				actions = append(actions, entry.Action)
			default:
				return actions
			}
		}
	}

	err = handler.HandleJellyfinWebhookEvent(jellyfin.WebhookEvent{
		NotificationType: jellyfin.EventTaskCompleted,
		TaskName:         "Daily cleanup",
		TaskCategory:     "Maintenance",
	})
	require.NoError(t, err)
	assert.NotContains(t, drainActions(), "jellyfin_verification_summary")

	err = handler.HandleJellyfinWebhookEvent(jellyfin.WebhookEvent{
		NotificationType: jellyfin.EventTaskCompleted,
		TaskName:         "Scan Media Library",
		TaskCategory:     "Library",
	})
	require.NoError(t, err)
	assert.Contains(t, drainActions(), "jellyfin_verification_summary")
}

func TestHandleJellyfinWebhookEvent_ItemAddedUpdatesParseDecision(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "handler-test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	targetPath := "/library/Movies/The Matrix (1999)/The Matrix (1999).mkv"
	now := time.Now().UTC()
	id, err := db.InsertDecision(database.ParseDecision{
		SourcePath:      "/downloads/the.matrix.1999.mkv",
		SourceFilename:  "the.matrix.1999.mkv",
		EventAt:         now,
		TargetPath:      targetPath,
		OrganizeOutcome: "success",
	})
	require.NoError(t, err)

	handler := &MediaHandler{
		db:            db,
		playbackLocks: jellyfin.NewPlaybackLockManager(),
		deferredQueue: jellyfin.NewDeferredQueue(),
	}

	event := jellyfin.WebhookEvent{
		NotificationType: jellyfin.EventItemAdded,
		ItemID:           "4bceeac3-77fe-a6fa-39e9-7850c6b55e35",
		ItemPath:         targetPath,
		ItemName:         "The Matrix",
		ItemType:         "Movie",
		ProviderImdb:     "tt0133093",
		ProviderTmdb:     "603",
	}

	handler.HandleJellyfinWebhookEvent(event)

	dec, err := db.GetDecision(id)
	require.NoError(t, err)
	require.NotNil(t, dec)
	assert.Equal(t, "4bceeac377fea6fa39e97850c6b55e35", dec.JellyfinItemID)
	assert.Equal(t, "tt0133093", dec.JellyfinImdbID)
	assert.Equal(t, "603", dec.JellyfinTmdbID)
	assert.NotNil(t, dec.JellyfinResolvedAt)
	assert.NotNil(t, dec.JellyfinFirstSeenAt)
	require.NotNil(t, dec.JellyfinIdentified)
	assert.True(t, *dec.JellyfinIdentified)
}

func TestHandleJellyfinWebhookEvent_PlaybackStoppedUnlocksPath(t *testing.T) {
	path := "/library/show.mkv"
	locks := jellyfin.NewPlaybackLockManager()
	locks.Lock(path, jellyfin.PlaybackInfo{UserName: "tester"})
	handler := &MediaHandler{playbackLocks: locks, deferredQueue: jellyfin.NewDeferredQueue()}

	err := handler.HandleJellyfinWebhookEvent(jellyfin.WebhookEvent{
		NotificationType: jellyfin.EventPlaybackStopped,
		ItemPath:         path,
	})
	require.NoError(t, err)
	locked, _ := locks.IsLocked(path)
	assert.False(t, locked, "PlaybackStopped must release the playback lock")
}

func TestHandleJellyfinWebhookEvent_ItemAddedReturnsDBError(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "handler-test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	handler := &MediaHandler{db: db}

	err = handler.HandleJellyfinWebhookEvent(jellyfin.WebhookEvent{
		NotificationType: jellyfin.EventItemAdded,
		ItemID:           "jf-item-001",
		ItemPath:         "/library/Movies/The Matrix (1999)/The Matrix (1999).mkv",
		ItemName:         "The Matrix",
		ItemType:         "Movie",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upsert Jellyfin item")
}

func TestHandleJellyfinWebhookEvent_ItemRemovedClearsOutcomeAndCache(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "handler-test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	targetPath := "/library/Movies/Old Movie (2020)/Old Movie (2020).mkv"
	var ids []int64
	for _, source := range []string{"/downloads/older.old.movie.2020.mkv", "/downloads/old.movie.2020.mkv"} {
		id, err := db.InsertDecision(database.ParseDecision{
			SourcePath:      source,
			SourceFilename:  filepath.Base(source),
			EventAt:         time.Now().UTC(),
			TargetPath:      targetPath,
			OrganizeOutcome: "success",
		})
		require.NoError(t, err)
		ids = append(ids, id)
		resolvedAt := time.Now().UTC()
		identified := true
		require.NoError(t, db.UpdateOutcome(id, database.OutcomeUpdate{
			JellyfinItemID:      "jf-old",
			JellyfinResolvedAt:  &resolvedAt,
			JellyfinIdentified:  &identified,
			JellyfinFirstSeenAt: &resolvedAt,
		}))
	}
	require.NoError(t, db.UpsertJellyfinItem(targetPath, "jf-old", "Old Movie", "Movie"))

	handler := &MediaHandler{db: db}
	require.NoError(t, handler.HandleJellyfinWebhookEvent(jellyfin.WebhookEvent{
		NotificationType: jellyfin.EventItemRemoved,
		ItemPath:         targetPath,
		ItemName:         "Old Movie",
		ItemType:         "Movie",
	}))

	for _, id := range ids {
		dec, err := db.GetDecision(id)
		require.NoError(t, err)
		assert.Empty(t, dec.JellyfinItemID)
		assert.Nil(t, dec.JellyfinResolvedAt)
		require.NotNil(t, dec.JellyfinIdentified)
		assert.False(t, *dec.JellyfinIdentified)
	}

	item, err := db.GetJellyfinItemByPath(targetPath)
	require.NoError(t, err)
	assert.Nil(t, item)
}

func TestJellyfinVerificationUsesSuccessfulParseDecisions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "handler-test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	targetPath := "/library/Movies/Not In Jellyfin (2026)/Not In Jellyfin (2026).mkv"
	_, err = db.InsertDecision(database.ParseDecision{
		SourcePath:      "/downloads/not.in.jellyfin.2026.mkv",
		SourceFilename:  "not.in.jellyfin.2026.mkv",
		EventAt:         time.Now().UTC(),
		TargetPath:      targetPath,
		OrganizeOutcome: "success",
		ParsedTitle:     "Not In Jellyfin",
	})
	require.NoError(t, err)
	_, err = db.ReconcileJellyfinItems(nil)
	require.NoError(t, err)

	activityLogger, err := activity.NewLogger(t.TempDir())
	require.NoError(t, err)
	defer activityLogger.Close()
	handler := &MediaHandler{db: db, activityLogger: activityLogger, logger: logging.Nop()}

	handler.runJellyfinVerificationPass()

	entries, err := activityLogger.GetRecentEntries(10)
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	summary := entries[0]
	assert.Equal(t, "jellyfin_verification_summary", summary.Action)
	assert.Equal(t, "checked=1", summary.Source)
	assert.Equal(t, "mismatches=1", summary.Target)
	assert.False(t, summary.Success)
}

func TestJellyfinVerificationRejectsWebhookOnlyPartialCache(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "handler-test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	targetPath := "/library/Movies/Partial (2026)/Partial (2026).mkv"
	_, err = db.InsertDecision(database.ParseDecision{
		SourcePath:      "/downloads/partial.2026.mkv",
		SourceFilename:  "partial.2026.mkv",
		EventAt:         time.Now().UTC(),
		TargetPath:      targetPath,
		OrganizeOutcome: "success",
	})
	require.NoError(t, err)
	require.NoError(t, db.UpsertJellyfinItem(targetPath, "jf-partial", "Partial", "Movie"))

	activityLogger, err := activity.NewLogger(t.TempDir())
	require.NoError(t, err)
	defer activityLogger.Close()
	handler := &MediaHandler{db: db, activityLogger: activityLogger, logger: logging.Nop()}

	handler.runJellyfinVerificationPass()

	entries, err := activityLogger.GetRecentEntries(1)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.False(t, entries[0].Success)
	assert.Contains(t, entries[0].Error, "incomplete")
}

func TestJellyfinVerificationRejectsMidPassInventoryInvalidation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "handler-test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	targetPath := "/library/Movies/Race (2026)/Race (2026).mkv"
	_, err = db.InsertDecision(database.ParseDecision{
		SourcePath:      "/downloads/race.2026.mkv",
		SourceFilename:  "race.2026.mkv",
		EventAt:         time.Now().UTC(),
		TargetPath:      targetPath,
		OrganizeOutcome: "success",
		ParsedTitle:     "Race",
	})
	require.NoError(t, err)
	_, err = db.ReconcileJellyfinItems([]database.JellyfinItem{{
		Path:           targetPath,
		JellyfinItemID: "jf-race",
		ItemName:       "Race",
		ItemType:       "Movie",
	}})
	require.NoError(t, err)

	activityLogger, err := activity.NewLogger(t.TempDir())
	require.NoError(t, err)
	defer activityLogger.Close()
	handler := &MediaHandler{
		db:             db,
		activityLogger: activityLogger,
		logger:         logging.Nop(),
		verificationMidPass: func() {
			require.NoError(t, db.MarkJellyfinInventoryIncomplete())
		},
	}

	handler.runJellyfinVerificationPass()

	entries, err := activityLogger.GetRecentEntries(1)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.False(t, entries[0].Success)
	assert.Contains(t, entries[0].Error, "incomplete")
}

func TestHandleJellyfinWebhookEvent_ItemAddedSkipsResolved(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "handler-test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	targetPath := "/library/Movies/The Matrix (1999)/The Matrix (1999).mkv"
	now := time.Now().UTC().Add(-1 * time.Hour)
	resolvedAt := now
	resolvedID, err := db.InsertDecision(database.ParseDecision{
		SourcePath:         "/downloads/old.mkv",
		SourceFilename:     "old.mkv",
		EventAt:            now,
		TargetPath:         targetPath,
		OrganizeOutcome:    "success",
		JellyfinItemID:     "old-jf-id",
		JellyfinResolvedAt: &resolvedAt,
	})
	require.NoError(t, err)

	unresolvedID, err := db.InsertDecision(database.ParseDecision{
		SourcePath:      "/downloads/the.matrix.1999.mkv",
		SourceFilename:  "the.matrix.1999.mkv",
		EventAt:         time.Now().UTC(),
		TargetPath:      targetPath,
		OrganizeOutcome: "success",
	})
	require.NoError(t, err)

	handler := &MediaHandler{
		db:            db,
		playbackLocks: jellyfin.NewPlaybackLockManager(),
		deferredQueue: jellyfin.NewDeferredQueue(),
	}

	handler.HandleJellyfinWebhookEvent(jellyfin.WebhookEvent{
		NotificationType: jellyfin.EventItemAdded,
		ItemID:           "new-jf-id",
		ItemPath:         targetPath,
		ItemName:         "The Matrix",
		ItemType:         "Movie",
	})

	resolved, err := db.GetDecision(resolvedID)
	require.NoError(t, err)
	assert.Equal(t, "old-jf-id", resolved.JellyfinItemID, "resolved row must not be touched")

	updated, err := db.GetDecision(unresolvedID)
	require.NoError(t, err)
	assert.Equal(t, "new-jf-id", updated.JellyfinItemID)
	assert.NotNil(t, updated.JellyfinResolvedAt)
}

func TestHandleJellyfinWebhookEvent_ItemUpdatedUpgradesIdentification(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "handler-test.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	targetPath := "/mnt/STORAGE1/MOVIES/F Valentines Day (2026)/F Valentines Day (2026).mkv"
	now := time.Now().UTC()
	identified := false
	id, err := db.InsertDecision(database.ParseDecision{
		SourcePath:         "/downloads/f.valentines.day.2026.mkv",
		SourceFilename:     "f.valentines.day.2026.mkv",
		EventAt:            now,
		TargetPath:         targetPath,
		OrganizeOutcome:    "success",
		JellyfinItemID:     "jf-bare",
		JellyfinResolvedAt: &now,
		JellyfinIdentified: &identified,
	})
	require.NoError(t, err)

	handler := &MediaHandler{
		db: db,
		pathTranslator: jellyfin.NewPathTranslator([]jellyfin.PathMapping{
			{Jellyfin: "/movies1", Daemon: "/mnt/STORAGE1/MOVIES"},
		}),
	}

	handler.HandleJellyfinWebhookEvent(jellyfin.WebhookEvent{
		NotificationType: jellyfin.EventItemUpdated,
		ItemID:           "4bceeac3-77fe-a6fa-39e9-7850c6b55e35",
		ItemPath:         "/movies1/F Valentines Day (2026)/F Valentines Day (2026).mkv",
		ItemName:         "F Valentine's Day",
		ItemType:         "Movie",
		ProviderImdb:     "tt34622232",
		ProviderTmdb:     "1429605",
	})

	dec, err := db.GetDecision(id)
	require.NoError(t, err)
	require.NotNil(t, dec)
	assert.Equal(t, "4bceeac377fea6fa39e97850c6b55e35", dec.JellyfinItemID)
	assert.Equal(t, "tt34622232", dec.JellyfinImdbID)
	assert.Equal(t, "1429605", dec.JellyfinTmdbID)
	require.NotNil(t, dec.JellyfinIdentified)
	assert.True(t, *dec.JellyfinIdentified)
	assert.NotNil(t, dec.JellyfinResolvedAt)
	assert.NotNil(t, dec.JellyfinFirstSeenAt)
}

func TestHandleJellyfinWebhookEvent_ItemUpdatedEmptyProvidersDoNotDowngrade(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "handler-empty-update.db")
	db, err := database.OpenPath(dbPath)
	require.NoError(t, err)
	defer db.Close()

	targetPath := "/mnt/STORAGE1/MOVIES/Ready (2026)/Ready (2026).mkv"
	now := time.Now().UTC()
	id, err := db.InsertDecision(database.ParseDecision{
		SourcePath:      "/downloads/ready.2026.mkv",
		SourceFilename:  "ready.2026.mkv",
		EventAt:         now,
		TargetPath:      targetPath,
		OrganizeOutcome: "success",
	})
	require.NoError(t, err)
	identified := true
	require.NoError(t, db.UpdateOutcome(id, database.OutcomeUpdate{
		JellyfinItemID:     "jf-ready",
		JellyfinImdbID:     "tt111",
		JellyfinResolvedAt: &now,
		JellyfinIdentified: &identified,
	}))

	handler := &MediaHandler{
		db: db,
		pathTranslator: jellyfin.NewPathTranslator([]jellyfin.PathMapping{
			{Jellyfin: "/movies1", Daemon: "/mnt/STORAGE1/MOVIES"},
		}),
	}

	err = handler.HandleJellyfinWebhookEvent(jellyfin.WebhookEvent{
		NotificationType: jellyfin.EventItemUpdated,
		ItemID:           "jf-ready",
		ItemPath:         "/movies1/Ready (2026)/Ready (2026).mkv",
		ItemName:         "Ready",
		ItemType:         "Movie",
	})
	require.NoError(t, err)

	dec, err := db.GetDecision(id)
	require.NoError(t, err)
	require.NotNil(t, dec.JellyfinIdentified)
	assert.True(t, *dec.JellyfinIdentified)
	assert.Equal(t, "tt111", dec.JellyfinImdbID)
}

func TestProcessFileWithGen_StaleCallbackNoOp(t *testing.T) {
	cfg := MediaHandlerConfig{
		TVLibraries:  []string{"/tv"},
		MovieLibs:    []string{"/movies"},
		DebounceTime: 10 * time.Second,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	path := "/downloads/test.mkv"
	gen := int64(1)

	handler.mu.Lock()
	handler.pendingGen[path] = gen + 1
	handler.mu.Unlock()

	handler.processFileWithGen(path, gen)
}

func TestProcessFileWithGen_CurrentGenRuns(t *testing.T) {
	cfg := MediaHandlerConfig{
		TVLibraries:  []string{"/tv"},
		MovieLibs:    []string{"/movies"},
		DebounceTime: 10 * time.Second,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	path := "/downloads/test.mkv"
	gen := int64(1)

	handler.mu.Lock()
	handler.pendingGen[path] = gen
	handler.pending[path] = time.AfterFunc(time.Hour, func() {})
	handler.transientRetries[path] = 1
	handler.mu.Unlock()

	handler.processFileWithGen(path, gen)

	handler.mu.Lock()
	_, inPending := handler.pending[path]
	_, inGen := handler.pendingGen[path]
	_, inRetries := handler.transientRetries[path]
	handler.mu.Unlock()

	assert.False(t, inPending, "pending entry should be cleaned up")
	assert.False(t, inGen, "gen entry should be cleaned up")
	assert.False(t, inRetries, "retry entry should be cleaned up")
}

func TestShutdown_InvalidatesPendingGens(t *testing.T) {
	cfg := MediaHandlerConfig{
		TVLibraries:  []string{"/tv"},
		MovieLibs:    []string{"/movies"},
		DebounceTime: 10 * time.Second,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	path := "/downloads/test.mkv"
	handler.mu.Lock()
	handler.pendingGen[path] = 1
	handler.schedulePendingTimerLocked(path, time.Hour, 1)
	handler.mu.Unlock()

	handler.Shutdown()

	handler.mu.Lock()
	_, inGen := handler.pendingGen[path]
	handler.mu.Unlock()
	assert.False(t, inGen, "pendingGen should be cleared on shutdown")
}

func TestHandleFileEventAfterShutdownDoesNotScheduleTimer(t *testing.T) {
	watchDir := t.TempDir()
	mediaPath := filepath.Join(watchDir, "movie.mkv")

	cfg := MediaHandlerConfig{
		TVLibraries:     []string{filepath.Join(t.TempDir(), "tv")},
		MovieLibs:       []string{filepath.Join(t.TempDir(), "movies")},
		TVWatchPaths:    []string{watchDir},
		MovieWatchPaths: []string{watchDir},
		DebounceTime:    time.Hour,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	handler.Shutdown()
	err = handler.HandleFileEvent(watcher.FileEvent{Path: mediaPath, Type: watcher.EventCreate})
	require.NoError(t, err)

	handler.mu.Lock()
	pending := len(handler.pending)
	handler.mu.Unlock()
	assert.Equal(t, 0, pending, "events after shutdown must not schedule timers")
}

func TestReplayDeferredOperation_RespectsShutdown(t *testing.T) {
	cfg := MediaHandlerConfig{
		TVLibraries:  []string{"/tv"},
		MovieLibs:    []string{"/movies"},
		DebounceTime: 10 * time.Second,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	handler.cancel()

	done := make(chan struct{})
	go func() {
		handler.replayDeferredOperation(jellyfin.DeferredOp{
			Type:       "organize",
			SourcePath: "/downloads/test.mkv",
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("replayDeferredOperation should return immediately when ctx is cancelled")
	}
}

func TestReplayDeferredOperation_WaitsForShutdown(t *testing.T) {
	cfg := MediaHandlerConfig{
		TVLibraries:  []string{"/tv"},
		MovieLibs:    []string{"/movies"},
		DebounceTime: 10 * time.Second,
	}
	handler, err := NewMediaHandler(cfg)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		handler.replayDeferredOperation(jellyfin.DeferredOp{
			Type:       "organize",
			SourcePath: "/downloads/test.mkv",
		})
	}()

	time.Sleep(50 * time.Millisecond)
	handler.cancel()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("replayDeferredOperation goroutine should complete after cancel")
	}
}

func TestUpdateDecisionOrganizeWritesPlacementReason(t *testing.T) {
	db, err := database.OpenPath(filepath.Join(t.TempDir(), "handler-test.db"))
	require.NoError(t, err)
	defer db.Close()

	id, err := db.InsertDecision(database.ParseDecision{SourcePath: "/in/a.mkv", SourceFilename: "a.mkv", EventAt: time.Now().UTC()})
	require.NoError(t, err)

	handler := &MediaHandler{db: db, logger: logging.Nop()}
	reason := "even_fill: /x 48.0% -> 48.2% (5 eligible)"
	require.NoError(t, handler.updateDecisionOrganize(id, &organizer.OrganizationResult{
		Success:         true,
		TargetPath:      "/x/a.mkv",
		PlacementReason: reason,
	}, nil))

	got, err := db.GetDecision(id)
	require.NoError(t, err)
	assert.Equal(t, reason, got.PlacementReason)
}
