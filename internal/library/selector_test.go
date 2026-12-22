package library

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Nomadcxx/plex2jellyfin/internal/database"
)

func TestSelectTVShowLibrary_PreferExistingShow(t *testing.T) {
	// Create temp directories for testing
	tmpDir := t.TempDir()
	storage1 := filepath.Join(tmpDir, "STORAGE1", "TVSHOWS")
	storage2 := filepath.Join(tmpDir, "STORAGE2", "TVSHOWS")
	storage3 := filepath.Join(tmpDir, "STORAGE3", "TVSHOWS")

	// Create library directories
	os.MkdirAll(storage1, 0755)
	os.MkdirAll(storage2, 0755)
	os.MkdirAll(storage3, 0755)

	// Create "Fallout (2024)" show directory in STORAGE2
	falloutDir := filepath.Join(storage2, "Fallout (2024)")
	os.MkdirAll(filepath.Join(falloutDir, "Season 01"), 0755)

	selector := NewSelector([]string{storage1, storage2, storage3})

	// Test: Selecting library for new Fallout episode should pick STORAGE2
	result, err := selector.SelectTVShowLibrary("", "Fallout", "2024", 1024*1024*100) // 100MB file
	if err != nil {
		t.Fatalf("SelectTVShowLibrary failed: %v", err)
	}

	if result.Library != storage2 {
		t.Errorf("Expected library %s, got %s", storage2, result.Library)
	}

	if result.Reason == "" || result.Reason == "Only library available" {
		t.Errorf("Expected reason to mention existing show, got: %s", result.Reason)
	}

	t.Logf("Selected: %s - Reason: %s", result.Library, result.Reason)
}

func TestSelectTVShowLibrary_NewShow(t *testing.T) {
	tmpDir := t.TempDir()
	storage1 := filepath.Join(tmpDir, "STORAGE1", "TVSHOWS")
	storage2 := filepath.Join(tmpDir, "STORAGE2", "TVSHOWS")

	os.MkdirAll(storage1, 0755)
	os.MkdirAll(storage2, 0755)

	selector := NewSelector([]string{storage1, storage2})

	// Test: New show should go to library with most space
	result, err := selector.SelectTVShowLibrary("", "Brand New Show", "2025", 1024*1024*100)
	if err != nil {
		t.Fatalf("SelectTVShowLibrary failed: %v", err)
	}

	// Should pick one of them (both have same space in temp dir)
	if result.Library != storage1 && result.Library != storage2 {
		t.Errorf("Expected one of the configured libraries, got %s", result.Library)
	}

	t.Logf("Selected: %s - Reason: %s", result.Library, result.Reason)
}

func TestSelectTVShowLibraryReturnsErrorWhenRootCannotBeRead(t *testing.T) {
	tmpDir := t.TempDir()
	readableRoot := filepath.Join(tmpDir, "TVSHOWS")
	if err := os.MkdirAll(readableRoot, 0755); err != nil {
		t.Fatalf("Failed to create readable root: %v", err)
	}
	fileRoot := filepath.Join(tmpDir, "not-a-directory")
	if err := os.WriteFile(fileRoot, []byte("x"), 0644); err != nil {
		t.Fatalf("Failed to create invalid root: %v", err)
	}

	selector := NewSelector([]string{readableRoot, fileRoot})
	selection, err := selector.SelectTVShowLibrary("", "New Show", "2025", 1)
	if err == nil {
		t.Fatalf("selected %q even though a configured TV root could not be read", selection.Library)
	}
}

func TestSelectTVShowLibraryUsesReadableMatchWhenAnotherRootIsMissing(t *testing.T) {
	base := t.TempDir()
	missingRoot := filepath.Join(base, "STORAGE1", "TVSHOWS")
	readableRoot := filepath.Join(base, "STORAGE3", "TVSHOWS")
	requireDir(t, filepath.Join(readableRoot, "The Simpsons (1989)", "Season 38"))

	selector := NewSelector([]string{missingRoot, readableRoot})
	selection, err := selector.SelectTVShowLibrary("", "The Simpsons", "", 1)
	if err != nil {
		t.Fatalf("SelectTVShowLibrary: %v", err)
	}
	if selection.Library != readableRoot {
		t.Fatalf("selected %q, want readable root %q", selection.Library, readableRoot)
	}
}

func TestSelectTVShowLibraryUsesCanonicalSeriesFolderWhenNameDiffers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing bool
	}{
		{name: "all roots readable"},
		{name: "another root missing", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			otherRoot := filepath.Join(base, "STORAGE1", "TVSHOWS")
			canonicalRoot := filepath.Join(base, "STORAGE10", "TVSHOWS")
			if !tc.missing {
				requireDir(t, otherRoot)
			}
			canonicalDir := filepath.Join(canonicalRoot, "Lingo (UK) (2021)")
			requireDir(t, filepath.Join(canonicalDir, "Season 05"))

			db := openSelectorTestDB(t)
			if _, err := db.UpsertSeries(&database.Series{
				Title:          "Lingo UK",
				Year:           2021,
				CanonicalPath:  canonicalDir,
				LibraryRoot:    canonicalRoot,
				Source:         "plex2jellyfin",
				SourcePriority: 100,
			}); err != nil {
				t.Fatalf("UpsertSeries: %v", err)
			}

			selector := NewSelectorWithConfig(SelectorConfig{
				Libraries: []string{otherRoot, canonicalRoot},
				DB:        db,
			})
			selection, err := selector.SelectTVShowLibrary("", "Lingo UK", "", 1)
			if err != nil {
				t.Fatalf("SelectTVShowLibrary: %v", err)
			}
			if selection.Library != canonicalRoot {
				t.Fatalf("selected %q, want canonical root %q", selection.Library, canonicalRoot)
			}
		})
	}
}

func TestSelectTVShowLibraryBlocksWhenCanonicalRootIsMissing(t *testing.T) {
	base := t.TempDir()
	missingRoot := filepath.Join(base, "STORAGE1", "TVSHOWS")
	readableRoot := filepath.Join(base, "STORAGE2", "TVSHOWS")
	requireDir(t, filepath.Join(readableRoot, "Stray Show (2024)"))

	db := openSelectorTestDB(t)
	if _, err := db.UpsertSeries(&database.Series{
		Title:          "Stray Show",
		Year:           2024,
		CanonicalPath:  filepath.Join(missingRoot, "Stray Show (2024)"),
		LibraryRoot:    missingRoot,
		Source:         "plex2jellyfin",
		SourcePriority: 100,
	}); err != nil {
		t.Fatalf("UpsertSeries: %v", err)
	}

	selector := NewSelectorWithConfig(SelectorConfig{
		Libraries: []string{missingRoot, readableRoot},
		DB:        db,
	})
	selection, err := selector.SelectTVShowLibrary("", "Stray Show", "2024", 1)
	if err == nil {
		t.Fatalf("selected %q while the canonical root was unreadable", selection.Library)
	}
}

func TestSelectTVShowLibraryCanonicalPathMustBeWithinLibraryRoot(t *testing.T) {
	base := t.TempDir()
	prefixRoot := filepath.Join(base, "tv")
	canonicalRoot := filepath.Join(base, "tv-archive")
	for _, root := range []string{prefixRoot, canonicalRoot} {
		if err := os.MkdirAll(filepath.Join(root, "Boundary Show (2022)"), 0755); err != nil {
			t.Fatalf("Failed to create show directory: %v", err)
		}
	}

	db := openSelectorTestDB(t)
	_, err := db.UpsertSeries(&database.Series{
		Title:          "Boundary Show",
		Year:           2022,
		CanonicalPath:  filepath.Join(canonicalRoot, "Boundary Show (2022)"),
		LibraryRoot:    canonicalRoot,
		Source:         "plex2jellyfin",
		SourcePriority: 100,
	})
	if err != nil {
		t.Fatalf("UpsertSeries: %v", err)
	}

	selector := NewSelectorWithConfig(SelectorConfig{
		Libraries: []string{prefixRoot, canonicalRoot},
		DB:        db,
	})
	selection, err := selector.SelectTVShowLibrary("", "Boundary Show", "2022", 1)
	if err != nil {
		t.Fatalf("SelectTVShowLibrary: %v", err)
	}
	if selection.Library != canonicalRoot {
		t.Fatalf("selected %q, want canonical root %q", selection.Library, canonicalRoot)
	}
}

func TestSelectTVShowLibrarySonarrPathMustBeWithinLibraryRoot(t *testing.T) {
	base := t.TempDir()
	prefixRoot := filepath.Join(base, "tv")
	sonarrRoot := filepath.Join(base, "tv-archive")
	for _, root := range []string{prefixRoot, sonarrRoot} {
		if err := os.MkdirAll(filepath.Join(root, "Boundary Show (2022)"), 0755); err != nil {
			t.Fatalf("Failed to create show directory: %v", err)
		}
	}

	selector := NewSelectorWithConfig(SelectorConfig{Libraries: []string{prefixRoot, sonarrRoot}})
	selector.shows = NewFolderIndex(staticFolders(ArrFolder{
		Title: "Boundary Show",
		Year:  2022,
		Path:  filepath.Join(sonarrRoot, "Boundary Show (2022)"),
	}), time.Hour)

	selection, err := selector.SelectTVShowLibrary("", "Boundary Show", "2022", 1)
	if err != nil {
		t.Fatalf("SelectTVShowLibrary: %v", err)
	}
	if selection.Library != sonarrRoot {
		t.Fatalf("selected %q, want Sonarr root %q", selection.Library, sonarrRoot)
	}
}

func TestGetAvailableSpaceDoesNotUseParentWhenPathIsMissing(t *testing.T) {
	missingPath := filepath.Join(t.TempDir(), "unavailable", "library")
	if _, err := AvailableSpace(missingPath); err == nil {
		t.Fatal("expected missing library path to fail instead of using parent filesystem space")
	}
}

func TestSelectMovieLibraryCapacityErrorCarriesDestination(t *testing.T) {
	libraryRoot := t.TempDir()
	selector := NewSelector([]string{libraryRoot})
	_, err := selector.SelectMovieLibrary("", "New Film", "", int64(^uint64(0)>>1))
	if err == nil {
		t.Fatal("expected insufficient-space error")
	}

	var destinationError interface{ DestinationPath() string }
	if !errors.As(err, &destinationError) {
		t.Fatalf("capacity error %T does not expose its destination", err)
	}
	if got := destinationError.DestinationPath(); got != libraryRoot {
		t.Fatalf("destination = %q, want %q", got, libraryRoot)
	}
}

func TestSelectTVShowLibraryReturnsTypedCapacityErrorAcrossLibraries(t *testing.T) {
	const tooLarge = int64(^uint64(0) >> 1)

	t.Run("existing show", func(t *testing.T) {
		base := t.TempDir()
		first := filepath.Join(base, "tv1")
		second := filepath.Join(base, "tv2")
		requireDir(t, filepath.Join(first, "Capacity Show"))
		requireDir(t, filepath.Join(second, "Capacity Show"))

		selector := NewSelector([]string{first, second})
		_, err := selector.SelectTVShowLibrary("", "Capacity Show", "", tooLarge)
		assertTVCapacityError(t, err, tooLarge)
	})

	t.Run("new show", func(t *testing.T) {
		base := t.TempDir()
		first := filepath.Join(base, "tv1")
		second := filepath.Join(base, "tv2")
		requireDir(t, first)
		requireDir(t, second)

		selector := NewSelector([]string{first, second})
		_, err := selector.SelectTVShowLibrary("", "Capacity Show", "", tooLarge)
		assertTVCapacityError(t, err, tooLarge)
	})
}

func assertTVCapacityError(t *testing.T, err error, requiredBytes int64) {
	t.Helper()
	if err == nil {
		t.Fatal("expected capacity error")
	}
	var capacityErr *InsufficientSpaceError
	if !errors.As(err, &capacityErr) {
		t.Fatalf("error %T is not an InsufficientSpaceError: %v", err, err)
	}
	if capacityErr.RequiredBytes != requiredBytes {
		t.Fatalf("required bytes = %d, want %d", capacityErr.RequiredBytes, requiredBytes)
	}
	if capacityErr.Path != "" {
		t.Fatalf("aggregate capacity error path = %q, want empty path", capacityErr.Path)
	}
}

func TestFindExistingShowDir(t *testing.T) {
	tmpDir := t.TempDir()
	library := filepath.Join(tmpDir, "TVSHOWS")
	os.MkdirAll(library, 0755)

	// Create test show directories
	testShows := []string{
		"For All Mankind (2019)",
		"The White Lotus (2021)",
		"Fallout (2024)",
	}

	for _, show := range testShows {
		os.MkdirAll(filepath.Join(library, show), 0755)
	}

	selector := NewSelector([]string{library})

	tests := []struct {
		showName string
		year     string
		wantFind bool
	}{
		{"For All Mankind", "2019", true},
		{"The White Lotus", "2021", true},
		{"Fallout", "2024", true},
		{"Nonexistent Show", "2020", false},
	}

	for _, tt := range tests {
		t.Run(tt.showName, func(t *testing.T) {
			result := selector.findExistingShowDir(library, tt.showName, tt.year)
			found := result != ""

			if found != tt.wantFind {
				t.Errorf("findExistingShowDir(%q, %q) found=%v, want=%v",
					tt.showName, tt.year, found, tt.wantFind)
			}

			if found {
				t.Logf("Found: %s", result)
			}
		})
	}
}

func TestSelectMovieLibraryCanonicalPathMustBeWithinLibraryRoot(t *testing.T) {
	base := t.TempDir()
	prefixRoot := filepath.Join(base, "movies")
	canonicalRoot := filepath.Join(base, "movies-archive")
	requireDir(t, prefixRoot)
	requireDir(t, canonicalRoot)

	db := openSelectorTestDB(t)
	_, err := db.UpsertMovie(&database.Movie{
		Title:          "Boundary Film",
		Year:           2022,
		CanonicalPath:  filepath.Join(canonicalRoot, "Boundary Film (2022)"),
		LibraryRoot:    canonicalRoot,
		Source:         "plex2jellyfin",
		SourcePriority: 100,
	})
	if err != nil {
		t.Fatalf("UpsertMovie: %v", err)
	}

	selector := NewSelectorWithConfig(SelectorConfig{Libraries: []string{prefixRoot, canonicalRoot}, DB: db})
	selection, err := selector.SelectMovieLibrary("", "Boundary Film", "2022", 1)
	if err != nil {
		t.Fatalf("SelectMovieLibrary: %v", err)
	}
	if selection.Library != canonicalRoot {
		t.Fatalf("selected %q, want canonical root %q", selection.Library, canonicalRoot)
	}
}

func TestSelectMovieLibraryFailsClosedWhenCanonicalRootIsNotConfigured(t *testing.T) {
	base := t.TempDir()
	firstRoot := filepath.Join(base, "movies1")
	secondRoot := filepath.Join(base, "movies2")
	removedRoot := filepath.Join(base, "movies-removed")
	requireDir(t, firstRoot)
	requireDir(t, secondRoot)

	db := openSelectorTestDB(t)
	_, err := db.UpsertMovie(&database.Movie{
		Title:          "Orphaned Canonical Film",
		Year:           2022,
		CanonicalPath:  filepath.Join(removedRoot, "Orphaned Canonical Film (2022)"),
		LibraryRoot:    removedRoot,
		Source:         "plex2jellyfin",
		SourcePriority: 100,
	})
	if err != nil {
		t.Fatalf("UpsertMovie: %v", err)
	}

	selector := NewSelectorWithConfig(SelectorConfig{Libraries: []string{firstRoot, secondRoot}, DB: db})
	_, err = selector.SelectMovieLibrary("", "Orphaned Canonical Film", "2022", 1)
	if err == nil || !strings.Contains(err.Error(), "canonical path") || !strings.Contains(err.Error(), removedRoot) {
		t.Fatalf("SelectMovieLibrary error = %v, want canonical-path error naming removed root %q", err, removedRoot)
	}
}

func TestSelectMovieLibraryUsesLibraryRootWhenCanonicalPathIsEmpty(t *testing.T) {
	base := t.TempDir()
	otherRoot := filepath.Join(base, "movies1")
	canonicalRoot := filepath.Join(base, "movies2")
	removedRoot := filepath.Join(base, "movies-removed")
	requireDir(t, otherRoot)
	requireDir(t, canonicalRoot)

	tests := []struct {
		name        string
		libraryRoot string
		wantLibrary string
		wantError   string
	}{
		{
			name:        "configured library root",
			libraryRoot: filepath.Join(canonicalRoot, "nested"),
			wantLibrary: canonicalRoot,
		},
		{
			name:        "removed library root",
			libraryRoot: removedRoot,
			wantError:   removedRoot,
		},
		{
			name:      "missing library root",
			wantError: "no canonical path or library root",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := openSelectorTestDB(t)
			_, err := db.UpsertMovie(&database.Movie{
				Title:          "Pathless Film",
				Year:           2022,
				LibraryRoot:    tt.libraryRoot,
				Source:         "radarr",
				SourcePriority: 25,
			})
			if err != nil {
				t.Fatalf("UpsertMovie: %v", err)
			}

			selector := NewSelectorWithConfig(SelectorConfig{Libraries: []string{otherRoot, canonicalRoot}, DB: db})
			selection, err := selector.SelectMovieLibrary("", "Pathless Film", "2022", 1)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("SelectMovieLibrary error = %v, want error containing %q", err, tt.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("SelectMovieLibrary: %v", err)
			}
			if selection.Library != tt.wantLibrary {
				t.Fatalf("selected %q, want library root %q", selection.Library, tt.wantLibrary)
			}
		})
	}
}

func TestSelectMovieLibraryDoesNotRerouteFullCanonicalMovie(t *testing.T) {
	base := t.TempDir()
	otherRoot := filepath.Join(base, "movies1")
	canonicalRoot := filepath.Join(base, "movies2")
	requireDir(t, otherRoot)
	requireDir(t, canonicalRoot)

	db := openSelectorTestDB(t)
	_, err := db.UpsertMovie(&database.Movie{
		Title:          "Pinned Film",
		Year:           2022,
		CanonicalPath:  filepath.Join(canonicalRoot, "Pinned Film (2022)"),
		LibraryRoot:    canonicalRoot,
		Source:         "plex2jellyfin",
		SourcePriority: 100,
	})
	if err != nil {
		t.Fatalf("UpsertMovie: %v", err)
	}

	selector := NewSelectorWithConfig(SelectorConfig{Libraries: []string{otherRoot, canonicalRoot}, DB: db})
	selection, err := selector.SelectMovieLibrary("", "Pinned Film", "2022", 1<<62)
	if err != nil {
		t.Fatalf("SelectMovieLibrary: %v", err)
	}
	if selection.Library != canonicalRoot {
		t.Fatalf("selected %q, want full canonical library %q", selection.Library, canonicalRoot)
	}
}

func TestSelectMovieLibraryFailsClosedOnDatabaseError(t *testing.T) {
	base := t.TempDir()
	firstRoot := filepath.Join(base, "movies1")
	secondRoot := filepath.Join(base, "movies2")
	requireDir(t, firstRoot)
	requireDir(t, secondRoot)

	db := openSelectorTestDB(t)
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	selector := NewSelectorWithConfig(SelectorConfig{Libraries: []string{firstRoot, secondRoot}, DB: db})
	_, err := selector.SelectMovieLibrary("", "Database Failure", "2022", 1)
	if err == nil || !strings.Contains(err.Error(), "lookup canonical movie") {
		t.Fatalf("SelectMovieLibrary error = %v, want canonical lookup error", err)
	}
}

func requireDir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", path, err)
	}
}

func openSelectorTestDB(t *testing.T) *database.MediaDB {
	t.Helper()
	db, err := database.OpenPath(filepath.Join(t.TempDir(), "selector.db"))
	if err != nil {
		t.Fatalf("OpenPath: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestFindExistingShowDir_PunctuationVariants(t *testing.T) {
	tmpDir := t.TempDir()

	// Create directories with punctuation
	os.MkdirAll(filepath.Join(tmpDir, "Chip 'n Dale Rescue Rangers (2022)"), 0755)
	os.MkdirAll(filepath.Join(tmpDir, "American Dad! (2005)"), 0755)

	s := &Selector{}

	tests := []struct {
		name      string
		showName  string
		year      string
		expectHit bool
	}{
		{"apostrophe mismatch", "Chip n Dale Rescue Rangers", "2022", true},
		{"exclamation mismatch", "American Dad", "2005", true},
		{"no match", "Nonexistent Show", "2020", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := s.findExistingShowDir(tmpDir, tt.showName, tt.year)
			if tt.expectHit {
				if result == "" {
					t.Errorf("expected to find show dir for %q, got empty", tt.showName)
				}
			} else {
				if result != "" {
					t.Errorf("expected no match for %q, got %q", tt.showName, result)
				}
			}
		})
	}
}

// policyRoots creates one temp library root per fill percentage and a fake
// stat reporting each root as a 1000 GiB drive at that fill.
func policyRoots(t *testing.T, fills ...int64) ([]string, map[string]Drive) {
	t.Helper()
	base := t.TempDir()
	roots := make([]string, len(fills))
	drives := make(map[string]Drive, len(fills))
	for i, fill := range fills {
		roots[i] = filepath.Join(base, string(rune('A'+i)))
		requireDir(t, roots[i])
		drives[roots[i]] = drive(1000, 1000-fill*10)
	}
	return roots, drives
}

func policySelector(roots []string, drives map[string]Drive, p Placement) *Selector {
	return NewSelectorWithConfig(SelectorConfig{Libraries: roots, Placement: NewPlacementSource(p), Stat: fakeStat(drives)})
}

func TestSelectMovieLibraryNewMovieUsesEvenFill(t *testing.T) {
	roots, drives := policyRoots(t, 80, 48, 60)
	got, err := policySelector(roots, drives, Placement{Policy: PolicyEvenFill, HighWaterPercent: 92}).SelectMovieLibrary("", "New Film", "2024", GiB)
	if err != nil || got.Library != roots[1] || !strings.HasPrefix(got.Reason, "even_fill:") {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestSelectMovieLibraryFranchiseWithinTolerance(t *testing.T) {
	roots, drives := policyRoots(t, 48, 55)
	requireDir(t, filepath.Join(roots[1], "The Conjuring (2013)"))
	p := Placement{Policy: PolicyEvenFill, HighWaterPercent: 92, GroupFranchises: true}
	got, err := policySelector(roots, drives, p).SelectMovieLibrary("", "The Conjuring", "2016", GiB)
	if err != nil || got.Library != roots[1] || !strings.HasPrefix(got.Reason, "franchise:") {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestSelectMovieLibraryFranchiseOutsideToleranceFallsBack(t *testing.T) {
	roots, drives := policyRoots(t, 48, 70)
	requireDir(t, filepath.Join(roots[1], "The Conjuring (2013)"))
	p := Placement{Policy: PolicyEvenFill, HighWaterPercent: 92, GroupFranchises: true}
	got, err := policySelector(roots, drives, p).SelectMovieLibrary("", "The Conjuring", "2016", GiB)
	if err != nil || got.Library != roots[0] || !strings.HasPrefix(got.Reason, "even_fill:") {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestSelectMovieLibraryFranchiseOverHighWaterIgnored(t *testing.T) {
	roots, drives := policyRoots(t, 90, 95)
	requireDir(t, filepath.Join(roots[1], "The Conjuring (2013)"))
	p := Placement{Policy: PolicyEvenFill, HighWaterPercent: 92, GroupFranchises: true}
	got, err := policySelector(roots, drives, p).SelectMovieLibrary("", "The Conjuring", "2016", GiB)
	if err != nil || got.Library != roots[0] {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestSelectMovieLibraryFranchiseGroupingOff(t *testing.T) {
	roots, drives := policyRoots(t, 48, 55)
	requireDir(t, filepath.Join(roots[1], "The Conjuring (2013)"))
	got, err := policySelector(roots, drives, Placement{Policy: PolicyEvenFill, HighWaterPercent: 92}).SelectMovieLibrary("", "The Conjuring", "2016", GiB)
	if err != nil || got.Library != roots[0] {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestSelectTVShowLibraryNewShowUsesPolicy(t *testing.T) {
	roots, drives := policyRoots(t, 80, 40)
	got, err := policySelector(roots, drives, Placement{Policy: PolicyFillInOrder, HighWaterPercent: 92}).SelectTVShowLibrary("", "Brand New Show", "2025", GiB)
	if err != nil || got.Library != roots[0] || !strings.HasPrefix(got.Reason, "fill_in_order:") || got.Available != drives[roots[0]].Free {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestSelectTVShowLibraryExistingShowIgnoresHighWater(t *testing.T) {
	roots, drives := policyRoots(t, 95, 10)
	requireDir(t, filepath.Join(roots[0], "Long Runner"))
	for _, policy := range []Policy{PolicyEvenFill, PolicyMostFree, PolicyFillInOrder} {
		got, err := policySelector(roots, drives, Placement{Policy: policy, HighWaterPercent: 92}).SelectTVShowLibrary("", "Long Runner", "", GiB)
		if err != nil || got.Library != roots[0] {
			t.Fatalf("%s: existing show moved off its drive: %+v %v", policy, got, err)
		}
	}
}

func TestSelectorSkipsUnmountedRootUnderEveryPolicy(t *testing.T) {
	for _, policy := range []Policy{PolicyEvenFill, PolicyMostFree, PolicyFillInOrder} {
		roots, drives := policyRoots(t, 10, 60, 70)
		delete(drives, roots[0]) // emptiest root is unmounted
		sel := policySelector(roots, drives, Placement{Policy: policy, HighWaterPercent: 92})
		movie, err := sel.SelectMovieLibrary("", "New Film", "2024", GiB)
		if err != nil || movie.Library == roots[0] {
			t.Fatalf("%s movie: %+v %v", policy, movie, err)
		}
		show, err := sel.SelectTVShowLibrary("", "Brand New Show", "2025", GiB)
		if err != nil || show.Library == roots[0] {
			t.Fatalf("%s show: %+v %v", policy, show, err)
		}

		// Two roots, both unmounted: the error names each one.
		delete(drives, roots[1])
		_, err = policySelector(roots[:2], drives, Placement{Policy: policy, HighWaterPercent: 92}).SelectMovieLibrary("", "New Film", "2024", GiB)
		var ise *InsufficientSpaceError
		if !errors.As(err, &ise) || !strings.Contains(ise.Context, roots[0]+": unavailable") || !strings.Contains(ise.Context, roots[1]+": unavailable") {
			t.Fatalf("%s: err = %v", policy, err)
		}
	}
}

func TestPreviewPlacementReportsPolicyChoice(t *testing.T) {
	roots, drives := policyRoots(t, 70, 40, 50)
	requireDir(t, filepath.Join(roots[0], "The Conjuring (2013)"))
	sel := policySelector(roots, drives, Placement{Policy: PolicyMostFree, HighWaterPercent: 92, GroupFranchises: true})
	got, err := sel.PreviewPlacement(5 * GiB)
	if err != nil || got.Library != roots[1] || !strings.HasPrefix(got.Reason, "most_free: "+roots[1]) {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestPreviewPlacementSingleLibraryUsesStat(t *testing.T) {
	sel := NewSelectorWithConfig(SelectorConfig{Libraries: []string{"/not/mounted"}, Stat: fakeStat(map[string]Drive{"/not/mounted": drive(1000, 500)})})
	got, err := sel.PreviewPlacement(5 * GiB)
	if err != nil || got.Library != "/not/mounted" || got.Available != 500*GiB {
		t.Fatalf("got %+v %v", got, err)
	}
}

// expectedRoots returns two library roots where the placement policy prefers
// the first (10% full) over the second (90% full).
func expectedRoots(t *testing.T) ([]string, map[string]Drive, Placement) {
	t.Helper()
	roots, drives := policyRoots(t, 10, 90)
	return roots, drives, Placement{Policy: PolicyEvenFill, HighWaterPercent: 95}
}

func TestSelectTVShowLibraryPlacesNewShowWhereSonarrExpects(t *testing.T) {
	roots, drives, p := expectedRoots(t)
	selector := policySelector(roots, drives, p)
	if got, err := selector.SelectTVShowLibrary("", "Silo", "", MiB); err != nil || got.Library != roots[0] {
		t.Fatalf("without Sonarr the policy should pick %s: %+v %v", roots[0], got, err)
	}

	selector.shows = NewFolderIndex(staticFolders(ArrFolder{Title: "Silo", Year: 2023, Path: filepath.Join(roots[1], "Silo (2023)")}), time.Hour)
	got, err := selector.SelectTVShowLibrary("", "Silo", "", MiB)
	if err != nil || got.Library != roots[1] || !strings.HasPrefix(got.Reason, "Sonarr series folder:") {
		t.Fatalf("got %+v %v, want Sonarr's library %s", got, err, roots[1])
	}
	if dir := selector.ExpectedShowDir(roots[1], "", "Silo", ""); dir != filepath.Join(roots[1], "Silo (2023)") {
		t.Fatalf("ExpectedShowDir = %q", dir)
	}
	if dir := selector.ExpectedShowDir(roots[0], "", "Silo", ""); dir != "" {
		t.Fatalf("ExpectedShowDir for another library = %q, want none", dir)
	}
}

func TestSelectTVShowLibraryIgnoresSonarrFolderOutsideTheLibraries(t *testing.T) {
	roots, drives, p := expectedRoots(t)
	selector := policySelector(roots, drives, p)
	selector.shows = NewFolderIndex(staticFolders(
		ArrFolder{Title: "Nested", Year: 2020, Path: filepath.Join(roots[1], "extra", "Nested (2020)")},
		ArrFolder{Title: "Elsewhere", Year: 2020, Path: filepath.Join(t.TempDir(), "Elsewhere (2020)")},
	), time.Hour)
	for _, title := range []string{"Nested", "Elsewhere"} {
		got, err := selector.SelectTVShowLibrary("", title, "", MiB)
		if err != nil || got.Library != roots[0] || strings.HasPrefix(got.Reason, "Sonarr") {
			t.Fatalf("%s: got %+v %v, want the policy's %s", title, got, err, roots[0])
		}
		if dir := selector.ExpectedShowDir(roots[1], "", title, ""); dir != "" {
			t.Fatalf("%s: ExpectedShowDir = %q, want none", title, dir)
		}
	}
}

func TestSelectTVShowLibraryHoldsWhenSonarrLibraryIsFull(t *testing.T) {
	roots, drives, p := expectedRoots(t)
	drives[roots[1]] = Drive{Total: 1000 * GiB, Free: MiB}
	selector := policySelector(roots, drives, p)
	selector.shows = NewFolderIndex(staticFolders(ArrFolder{Title: "Silo", Year: 2023, Path: filepath.Join(roots[1], "Silo (2023)")}), time.Hour)
	_, err := selector.SelectTVShowLibrary("", "Silo", "", GiB)
	var full *InsufficientSpaceError
	if !errors.As(err, &full) || full.DestinationPath() != roots[1] {
		t.Fatalf("got %v, want insufficient space in Sonarr's library %s", err, roots[1])
	}
}

func TestSelectMovieLibraryPlacesNewMovieWhereRadarrExpects(t *testing.T) {
	roots, drives, p := expectedRoots(t)
	selector := policySelector(roots, drives, p)
	selector.movies = NewFolderIndex(staticFolders(ArrFolder{Title: "New Film", Year: 2024, Path: filepath.Join(roots[1], "New Film (2024) {tmdb-1}")}), time.Hour)
	got, err := selector.SelectMovieLibrary("", "New Film", "2024", MiB)
	if err != nil || got.Library != roots[1] || !strings.HasPrefix(got.Reason, "Radarr movie folder:") {
		t.Fatalf("got %+v %v, want Radarr's library %s", got, err, roots[1])
	}
	if dir := selector.ExpectedMovieDir(roots[1], "", "New Film", "2024"); dir != filepath.Join(roots[1], "New Film (2024) {tmdb-1}") {
		t.Fatalf("ExpectedMovieDir = %q", dir)
	}
	if got, err := selector.SelectMovieLibrary("", "Other Film", "2024", MiB); err != nil || got.Library != roots[0] {
		t.Fatalf("a movie Radarr doesn't know follows the policy: %+v %v", got, err)
	}
}

func TestSelectMovieLibraryPlacesAGrabbedReleaseWhereRadarrExpects(t *testing.T) {
	roots, drives, p := expectedRoots(t)
	selector := policySelector(roots, drives, p)
	folder := filepath.Join(roots[1], "Amélie (2001) {tmdb-194}")
	const release = "Le.Fabuleux.Destin.d.Amelie.Poulain.2001.1080p.BluRay.x264-GRP"
	selector.movies = NewFolderIndex(staticFolders(ArrFolder{Title: "Amélie", Year: 2001, Path: folder, Releases: []string{release}}), time.Hour)
	source := filepath.Join(t.TempDir(), release, "amelie.mkv")

	got, err := selector.SelectMovieLibrary(source, "Le Fabuleux Destin d Amelie Poulain", "2001", MiB)
	if err != nil || got.Library != roots[1] || got.Reason != "Radarr movie folder (grabbed release): "+folder {
		t.Fatalf("got %+v %v, want Radarr's library %s", got, err, roots[1])
	}
	if dir := selector.ExpectedMovieDir(roots[1], source, "Le Fabuleux Destin d Amelie Poulain", "2001"); dir != folder {
		t.Fatalf("ExpectedMovieDir = %q", dir)
	}
	other := filepath.Join(t.TempDir(), "Other.Film.2001.720p-GRP", "other.mkv")
	if got, err := selector.SelectMovieLibrary(other, "Other Film", "2001", MiB); err != nil || got.Library != roots[0] {
		t.Fatalf("a release Radarr didn't grab follows the policy: %+v %v", got, err)
	}
}
