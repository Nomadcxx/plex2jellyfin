package library

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Nomadcxx/plex2jellyfin/internal/database"
	"github.com/Nomadcxx/plex2jellyfin/internal/mounts"
	"github.com/Nomadcxx/plex2jellyfin/internal/radarr"
	"github.com/Nomadcxx/plex2jellyfin/internal/sonarr"
	"github.com/Nomadcxx/plex2jellyfin/internal/transfer"
)

type Selector struct {
	libraries []string
	shows     *FolderIndex      // series folders Sonarr expects; nil without Sonarr
	movies    *FolderIndex      // movie folders Radarr expects; nil without Radarr
	db        *database.MediaDB // HOLDEN: Database for fast lookups
	placement *PlacementSource
	stat      DriveStatFunc
	mu        sync.RWMutex
}

// SelectorConfig contains configuration for creating a Selector
type SelectorConfig struct {
	Libraries     []string
	SonarrClient  *sonarr.Client
	RadarrClient  *radarr.Client
	CacheDuration time.Duration     // How long Sonarr's and Radarr's folders are cached. Default: 5 minutes
	DB            *database.MediaDB // HOLDEN: Database for fast lookups
	Placement     *PlacementSource  // nil means default placement settings
	Stat          DriveStatFunc     // nil means StatDrive
}

// NewSelector creates a new library selector with optional Sonarr integration
func NewSelector(libraries []string) *Selector {
	return NewSelectorWithConfig(SelectorConfig{
		Libraries: libraries,
	})
}

// NewSelectorWithConfig creates a selector with full configuration options
func NewSelectorWithConfig(cfg SelectorConfig) *Selector {
	s := &Selector{
		libraries: cfg.Libraries,
		db:        cfg.DB,
		placement: cfg.Placement,
		stat:      cfg.Stat,
	}
	if s.stat == nil {
		s.stat = StatDrive
	}

	if cfg.CacheDuration == 0 {
		cfg.CacheDuration = 5 * time.Minute
	}

	// The DB answers for media already in the library; Sonarr and Radarr
	// say where media they know but the library lacks should go.
	if cfg.SonarrClient != nil {
		s.shows = SonarrFolders(cfg.SonarrClient, cfg.CacheDuration)
	}
	if cfg.RadarrClient != nil {
		s.movies = RadarrFolders(cfg.RadarrClient, cfg.CacheDuration)
	}

	return s
}

// expectedFolder returns the folder Sonarr or Radarr expects for the
// download at source, and the configured library it sits directly in, or ""
// when there is no single such folder. reason says why, for the decision log.
func (s *Selector) expectedFolder(index *FolderIndex, source, title, year, what string) (folder, library, reason string) {
	if index == nil {
		return "", "", ""
	}
	f, grabbed, ok := index.Find(source, title, year)
	if !ok {
		return "", "", ""
	}
	folder = filepath.Clean(f.Path)
	reason = what + ": " + folder
	if grabbed {
		reason = what + " (grabbed release): " + folder
	}
	for _, lib := range s.libraries {
		if filepath.Clean(lib) == filepath.Dir(folder) {
			return folder, lib, reason
		}
	}
	return "", "", ""
}

// ExpectedShowDir returns the series folder Sonarr expects for the download
// at source when it sits directly in library, or "" so the caller names the
// folder itself.
func (s *Selector) ExpectedShowDir(library, source, title, year string) string {
	return s.expectedDirIn(s.shows, library, source, title, year)
}

// ExpectedMovieDir returns the movie folder Radarr expects for the download
// at source when it sits directly in library, or "" so the caller names the
// folder itself.
func (s *Selector) ExpectedMovieDir(library, source, title, year string) string {
	return s.expectedDirIn(s.movies, library, source, title, year)
}

func (s *Selector) expectedDirIn(index *FolderIndex, library, source, title, year string) string {
	folder, lib, _ := s.expectedFolder(index, source, title, year, "")
	if lib == "" || filepath.Clean(lib) != filepath.Clean(library) {
		return ""
	}
	return folder
}

// selectExpected places new media in the library Sonarr or Radarr expects.
// A full drive holds the file rather than starting a folder the app would
// never look in.
func (s *Selector) selectExpected(lib string, fileSize int64, reason string) (*SelectionResult, error) {
	d, err := s.stat(lib)
	if err != nil {
		return nil, err
	}
	if d.Free < fileSize {
		return nil, &InsufficientSpaceError{Path: lib, RequiredBytes: fileSize, Available: d.Free}
	}
	return &SelectionResult{Library: lib, Reason: reason, Available: d.Free}, nil
}

type SelectionResult struct {
	Library   string
	Reason    string
	Available int64
}

// InsufficientSpaceError identifies the library whose capacity prevented an
// organize attempt.
type InsufficientSpaceError struct {
	Path          string
	RequiredBytes int64
	Available     int64
	Context       string
}

func (e *InsufficientSpaceError) Error() string {
	if e.Path == "" {
		if e.Context != "" {
			return fmt.Sprintf("insufficient space across %s: need %d, best available %d", e.Context, e.RequiredBytes, e.Available)
		}
		return fmt.Sprintf("insufficient space: need %d, have %d", e.RequiredBytes, e.Available)
	}
	if e.Context != "" {
		return fmt.Sprintf("insufficient space in %s %s: need %d, have %d", e.Context, e.Path, e.RequiredBytes, e.Available)
	}
	return fmt.Sprintf("insufficient space in %s: need %d, have %d", e.Path, e.RequiredBytes, e.Available)
}

func (e *InsufficientSpaceError) DestinationPath() string { return e.Path }

// CanonicalMovieLibraryChanged checks whether a known movie now belongs to a
// different configured library than the destination of a failed transfer.
func (s *Selector) CanonicalMovieLibraryChanged(title string, year int, failedDestination string) bool {
	current, err := s.canonicalMovieSelection(title, year)
	return err == nil && current != nil && current.Library != libraryContainingPath(failedDestination, s.libraries)
}

func (s *Selector) canonicalMovieSelection(title string, year int) (*SelectionResult, error) {
	if s.db == nil {
		return nil, nil
	}
	movie, err := s.db.GetMovieByTitle(title, year)
	if err != nil {
		return nil, fmt.Errorf("lookup canonical movie: %w", err)
	}
	if movie == nil {
		return nil, nil
	}
	placementPath, placementKind := movie.CanonicalPath, "canonical path"
	if placementPath == "" {
		placementPath, placementKind = movie.LibraryRoot, "library root"
	}
	if placementPath == "" {
		return nil, fmt.Errorf("known movie %q (%d) has no canonical path or library root", movie.Title, movie.Year)
	}
	canonicalLibrary := libraryContainingPath(placementPath, s.libraries)
	if canonicalLibrary == "" {
		return nil, fmt.Errorf("movie %s %s is outside configured movie libraries", placementKind, placementPath)
	}
	return &SelectionResult{
		Library: canonicalLibrary,
		Reason:  fmt.Sprintf("Database %s (%s): %s", placementKind, movie.Source, placementPath),
	}, nil
}

// SelectMovieLibrary picks the library for the movie file at source.
func (s *Selector) SelectMovieLibrary(source, movieTitle, year string, fileSize int64) (*SelectionResult, error) {
	if len(s.libraries) == 0 {
		return nil, fmt.Errorf("no libraries configured")
	}

	// A known movie stays on its canonical library. Sending a replacement to
	// another root when that disk is full would create a second library copy.
	if year != "" {
		yearInt := 0
		fmt.Sscanf(year, "%d", &yearInt)

		selection, err := s.canonicalMovieSelection(movieTitle, yearInt)
		if err != nil {
			return nil, err
		}
		if selection != nil {
			available, err := AvailableSpace(selection.Library)
			if err != nil {
				return nil, fmt.Errorf("movie exists in canonical library %s but free space is unavailable: %w", selection.Library, err)
			}
			// ponytail: defer the byte-capacity check until transfer, after the
			// organizer can skip an existing equal-or-better copy at this path.
			selection.Available = available
			return selection, nil
		}
	}

	// A new movie Radarr knows goes where Radarr will look for it.
	if _, lib, reason := s.expectedFolder(s.movies, source, movieTitle, year, "Radarr movie folder"); lib != "" {
		return s.selectExpected(lib, fileSize, reason)
	}

	if len(s.libraries) == 1 {
		lib := s.libraries[0]
		available, err := AvailableSpace(lib)
		if err != nil {
			return nil, err
		}
		if available < fileSize {
			return nil, &InsufficientSpaceError{Path: lib, RequiredBytes: fileSize, Available: available}
		}
		return &SelectionResult{
			Library:   lib,
			Reason:    "Only library available",
			Available: available,
		}, nil
	}

	return s.selectForNewMovie(movieTitle, year, fileSize)
}

// franchiseTolerancePoints is how many fill points above the policy's choice
// a drive holding related films may be and still receive the new film.
const franchiseTolerancePoints = 10.0

func (s *Selector) selectForNewMovie(movieTitle, year string, fileSize int64) (*SelectionResult, error) {
	p := s.placement.Get()
	eligible, err := eligibleDrives(p, s.libraries, s.stat, fileSize)
	if err != nil {
		return nil, err
	}
	winner := pickByPolicy(p.Policy, eligible, fileSize)
	result := &SelectionResult{
		Library:   winner.Library,
		Reason:    policyReason(p.Policy, winner, len(eligible), fileSize),
		Available: winner.Drive.Free,
	}
	if !p.GroupFranchises {
		return result, nil
	}

	// Related films win only within the tolerance; ties go to the policy's
	// choice, then configured order.
	limit := winner.Drive.FillAfter(fileSize) + franchiseTolerancePoints
	var best *placementCandidate
	bestCount := 0
	consider := func(c placementCandidate) {
		if c.Drive.FillAfter(fileSize) > limit {
			return
		}
		if has, n := s.findRelatedContent(c.Library, movieTitle, year, true); has && n > bestCount {
			best, bestCount = &c, n
		}
	}
	consider(winner)
	for _, c := range eligible {
		if c.Library != winner.Library {
			consider(c)
		}
	}
	if best == nil {
		return result, nil
	}
	return &SelectionResult{
		Library:   best.Library,
		Reason:    fmt.Sprintf("franchise: %d related items in %s (within %.0f pts of %s choice)", bestCount, best.Library, franchiseTolerancePoints, policyName(p.Policy)),
		Available: best.Drive.Free,
	}, nil
}

// PreviewPlacement reports where a new file of size bytes would go under
// the placement policy, without franchise or database lookups.
func (s *Selector) PreviewPlacement(size int64) (*SelectionResult, error) {
	if len(s.libraries) == 0 {
		return nil, fmt.Errorf("no libraries configured")
	}
	if len(s.libraries) == 1 {
		// Mirrors selectSingleLibrary: one root takes everything that fits.
		lib := s.libraries[0]
		d, err := s.stat(lib)
		if err != nil {
			return nil, err
		}
		if d.Free < size {
			return nil, &InsufficientSpaceError{Path: lib, RequiredBytes: size, Available: d.Free}
		}
		return &SelectionResult{Library: lib, Reason: "Only library available", Available: d.Free}, nil
	}
	c, reason, err := choose(s.placement.Get(), s.libraries, s.stat, size)
	if err != nil {
		return nil, err
	}
	return &SelectionResult{Library: c.Library, Reason: reason, Available: c.Drive.Free}, nil
}

func libraryContainingPath(path string, libraries []string) string {
	if path == "" {
		return ""
	}

	var containingLibrary string
	for _, library := range libraries {
		rel, err := filepath.Rel(filepath.Clean(library), filepath.Clean(path))
		inside := err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
		if inside && (containingLibrary == "" || len(filepath.Clean(library)) > len(filepath.Clean(containingLibrary))) {
			containingLibrary = library
		}
	}
	return containingLibrary
}

// SelectTVShowLibrary picks the library for the episode file at source.
func (s *Selector) SelectTVShowLibrary(source, showName, year string, fileSize int64) (*SelectionResult, error) {
	if len(s.libraries) == 0 {
		return nil, fmt.Errorf("no libraries configured")
	}

	if len(s.libraries) == 1 {
		return s.selectSingleLibrary(s.libraries[0], fileSize)
	}

	// STEP 1: Find ALL libraries that have this show
	matches, err := s.findAllShowLocations(showName, year)
	if err != nil {
		return nil, err
	}

	// STEP 2: If no matches, this is a new show. Sonarr creates no folder
	// until its first import, so a show it knows goes where it will look.
	if len(matches) == 0 {
		if _, lib, reason := s.expectedFolder(s.shows, source, showName, year, "Sonarr series folder"); lib != "" {
			return s.selectExpected(lib, fileSize, reason)
		}
		return s.selectForNewShow(showName, year, fileSize)
	}

	// STEP 3: If single match, use it
	if len(matches) == 1 {
		available, err := AvailableSpace(matches[0].Library)
		if err != nil {
			return nil, err
		}
		if available < fileSize {
			return nil, &InsufficientSpaceError{Path: matches[0].Library, RequiredBytes: fileSize, Available: available}
		}
		return &SelectionResult{
			Library:   matches[0].Library,
			Reason:    fmt.Sprintf("Show exists in %s (%d episodes)", matches[0].Library, matches[0].EpisodeCount),
			Available: matches[0].Available,
		}, nil
	}

	// STEP 4: Multiple matches - need to pick canonical location
	return s.resolveMultipleLocations(source, showName, year, fileSize, matches)
}

// selectSingleLibrary handles the case where only one library is available
func (s *Selector) selectSingleLibrary(lib string, fileSize int64) (*SelectionResult, error) {
	available, err := AvailableSpace(lib)
	if err != nil {
		return nil, err
	}
	if available < fileSize {
		return nil, &InsufficientSpaceError{Path: lib, RequiredBytes: fileSize, Available: available}
	}
	return &SelectionResult{
		Library:   lib,
		Reason:    "Only library available",
		Available: available,
	}, nil
}

// hasSpace checks if a library has sufficient space for a file
func (s *Selector) hasSpace(lib string, fileSize int64) bool {
	available, err := AvailableSpace(lib)
	if err != nil {
		return false
	}
	return available >= fileSize
}

// resolveMultipleLocations chooses the best library when a show exists in multiple locations
func (s *Selector) resolveMultipleLocations(source, showName, year string, fileSize int64, matches []ShowLocation) (*SelectionResult, error) {
	// HOLDEN Phase 3: Check database first for authoritative path
	if s.db != nil {
		yearInt := 0
		if year != "" {
			fmt.Sscanf(year, "%d", &yearInt)
		}

		series, err := s.db.GetSeriesByTitle(showName, yearInt)
		if err == nil && series != nil && series.CanonicalPath != "" {
			canonicalLibrary := libraryContainingPath(series.CanonicalPath, s.libraries)
			for _, m := range matches {
				if canonicalLibrary == m.Library {
					if s.hasSpace(m.Library, fileSize) {
						sourceDesc := fmt.Sprintf("Database canonical path (%s): %s", series.Source, series.CanonicalPath)
						return &SelectionResult{
							Library:   m.Library,
							Reason:    sourceDesc,
							Available: m.Available,
						}, nil
					}
				}
			}
		}
	}

	// 4a: Fallback to Sonarr if database didn't have answer
	if s.shows != nil {
		if series, _, ok := s.shows.Find(source, showName, year); ok {
			sonarrLibrary := libraryContainingPath(series.Path, s.libraries)
			for _, m := range matches {
				if sonarrLibrary == m.Library {
					if s.hasSpace(m.Library, fileSize) {
						return &SelectionResult{
							Library:   m.Library,
							Reason:    fmt.Sprintf("Sonarr authoritative path: %s", series.Path),
							Available: m.Available,
						}, nil
					}
				}
			}
		}
	}

	// 4b: Fall back to episode count among libraries with enough space.
	var best *ShowLocation
	var maxAvailable int64
	spaceChecked := false
	spaceUnavailable := false
	for i := range matches {
		available, err := AvailableSpace(matches[i].Library)
		if err != nil {
			spaceUnavailable = true
			continue
		}
		spaceChecked = true
		if available > maxAvailable {
			maxAvailable = available
		}
		if available < fileSize {
			continue
		}
		if best == nil || matches[i].EpisodeCount > best.EpisodeCount {
			best = &matches[i]
		}
	}

	if best == nil {
		if spaceChecked && !spaceUnavailable {
			return nil, &InsufficientSpaceError{RequiredBytes: fileSize, Available: maxAvailable, Context: "matching TV libraries"}
		}
		return nil, fmt.Errorf("free space is unavailable in libraries containing this show")
	}

	return &SelectionResult{
		Library:   best.Library,
		Reason:    fmt.Sprintf("Most episodes (%d) in this library", best.EpisodeCount),
		Available: best.Available,
	}, nil
}

// selectForNewShow places a show that doesn't exist anywhere yet by the
// placement policy.
func (s *Selector) selectForNewShow(showName, year string, fileSize int64) (*SelectionResult, error) {
	c, reason, err := choose(s.placement.Get(), s.libraries, s.stat, fileSize)
	if err != nil {
		return nil, err
	}
	return &SelectionResult{Library: c.Library, Reason: reason, Available: c.Drive.Free}, nil
}

func (s *Selector) findRelatedContent(library, title, year string, isMovie bool) (hasContent bool, itemCount int) {
	normalizedTitle := strings.ToLower(strings.ReplaceAll(title, " ", ""))

	_ = filepath.Walk(library, func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			return nil
		}

		if info.IsDir() {
			dirName := strings.ToLower(info.Name())
			dirName = strings.ReplaceAll(dirName, " ", "")
			dirName = strings.ReplaceAll(dirName, "(", "")
			dirName = strings.ReplaceAll(dirName, ")", "")

			if strings.Contains(dirName, normalizedTitle) {
				itemCount++
				hasContent = true
			}
		}

		return nil
	})

	return hasContent, itemCount
}

// AvailableSpace reports the free space in bytes at a library directory.
func AvailableSpace(path string) (int64, error) {
	if err := mounts.Check(path); err != nil {
		return 0, fmt.Errorf("unable to get disk space for %s: %w", path, err)
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, fmt.Errorf("unable to get disk space for %s: %w", path, err)
	}

	return transfer.UsableFreeBytes(stat), nil
}

// findExistingShowDir searches for an existing show directory in the library
// Returns the full path to the show directory if found, empty string otherwise
func (s *Selector) findExistingShowDir(library, showName, year string) string {
	normalizedTitle := database.NormalizeForMatch(showName)
	yearPattern := regexp.MustCompile(`\s*\(\d{4}\)\s*$`)

	entries, err := filepath.Glob(filepath.Join(library, "*"))
	if err != nil {
		return ""
	}

	for _, entry := range entries {
		dirName := filepath.Base(entry)
		// Strip year from directory name, then normalize and compare
		baseName := yearPattern.ReplaceAllString(dirName, "")
		normalizedDir := database.NormalizeForMatch(baseName)

		if normalizedDir == normalizedTitle {
			return entry
		}
	}

	return ""
}
