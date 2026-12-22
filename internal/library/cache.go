package library

import (
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Nomadcxx/plex2jellyfin/internal/radarr"
	"github.com/Nomadcxx/plex2jellyfin/internal/sonarr"
)

// ArrFolder is the folder Sonarr or Radarr expects for one show or movie,
// with the releases the app grabbed for it within grabWindow.
type ArrFolder struct {
	Title    string
	Year     int
	Path     string
	Releases []string
}

// grabWindow is how far back the index reads Sonarr's and Radarr's grabs.
const grabWindow = 14 * 24 * time.Hour

// FolderIndex caches where Sonarr or Radarr expects each show or movie
// folder. It loads on first use and again once its entries are older than
// ttl. A download it can't place also makes it reload, at most once per
// retry, since the app often adds an item and grabs it moments before the
// download arrives. A failed load keeps the old entries.
type FolderIndex struct {
	load      func() ([]ArrFolder, error)
	ttl       time.Duration
	retry     time.Duration
	loadMu    sync.Mutex // one load at a time
	mu        sync.RWMutex
	byTitle   map[string][]ArrFolder // normalized title -> folders
	byRelease map[string][]ArrFolder // normalized release name -> folders
	loadedAt  time.Time              // last successful load
	triedAt   time.Time              // last load attempt
}

func NewFolderIndex(load func() ([]ArrFolder, error), ttl time.Duration) *FolderIndex {
	return &FolderIndex{load: load, ttl: ttl, retry: 10 * time.Second}
}

// SonarrFolders indexes the series folders Sonarr expects.
func SonarrFolders(client *sonarr.Client, ttl time.Duration) *FolderIndex {
	return NewFolderIndex(func() ([]ArrFolder, error) {
		series, err := client.GetAllSeries()
		if err != nil {
			return nil, err
		}
		folders := make([]ArrFolder, len(series))
		byID := make(map[int]int, len(series))
		for i, s := range series {
			folders[i] = ArrFolder{Title: s.Title, Year: s.Year, Path: s.Path}
			byID[s.ID] = i
		}
		grabs, err := client.GetGrabsSince(time.Now().Add(-grabWindow))
		if err != nil {
			log.Printf("[library] Sonarr grabs unavailable, matching shows by title only: %v", err)
			return folders, nil
		}
		for _, g := range grabs {
			if i, ok := byID[g.SeriesID]; ok {
				folders[i].Releases = append(folders[i].Releases, g.SourceTitle)
			}
		}
		return folders, nil
	}, ttl)
}

// RadarrFolders indexes the movie folders Radarr expects.
func RadarrFolders(client *radarr.Client, ttl time.Duration) *FolderIndex {
	return NewFolderIndex(func() ([]ArrFolder, error) {
		movies, err := client.GetMovies()
		if err != nil {
			return nil, err
		}
		folders := make([]ArrFolder, len(movies))
		byID := make(map[int]int, len(movies))
		for i, m := range movies {
			folders[i] = ArrFolder{Title: m.Title, Year: m.Year, Path: m.Path}
			byID[m.ID] = i
		}
		grabs, err := client.GetGrabsSince(time.Now().Add(-grabWindow))
		if err != nil {
			log.Printf("[library] Radarr grabs unavailable, matching movies by title only: %v", err)
			return folders, nil
		}
		for _, g := range grabs {
			if i, ok := byID[g.MovieID]; ok {
				folders[i].Releases = append(folders[i].Releases, g.SourceTitle)
			}
		}
		return folders, nil
	}, ttl)
}

// Find returns the folder of the show or movie the download at source is
// for. The release the app grabbed under the download's name settles it,
// even when that name parses to another title (grabbed is then true).
// Otherwise it is the only item with this title, and this year when one is
// given. Several matches mean the index can't tell them apart, so Find
// reports none rather than guess.
func (x *FolderIndex) Find(source, title, year string) (f ArrFolder, grabbed, ok bool) {
	x.mu.RLock()
	stale := time.Since(x.loadedAt) > x.ttl
	x.mu.RUnlock()
	if stale {
		x.reload(x.ttl)
	}
	if f, grabbed, ok := x.lookup(source, title, year); ok {
		return f, grabbed, true
	}
	x.reload(x.retry)
	return x.lookup(source, title, year)
}

func (x *FolderIndex) lookup(source, title, year string) (f ArrFolder, grabbed, ok bool) {
	x.mu.RLock()
	defer x.mu.RUnlock()

	var released []ArrFolder
	for _, name := range releaseNames(source) {
		released = append(released, x.byRelease[name]...)
	}
	if f, ok := onlyFolder(released); ok {
		return f, true, true
	}

	var titled []ArrFolder
	for _, f := range x.byTitle[normalizeTitle(title)] {
		if year == "" || strconv.Itoa(f.Year) == year {
			titled = append(titled, f)
		}
	}
	f, ok = onlyFolder(titled)
	return f, false, ok
}

// onlyFolder returns the folder all matches share, if they share one.
func onlyFolder(matches []ArrFolder) (ArrFolder, bool) {
	if len(matches) == 0 {
		return ArrFolder{}, false
	}
	for _, f := range matches[1:] {
		if f.Path != matches[0].Path {
			return ArrFolder{}, false
		}
	}
	return matches[0], true
}

// releaseNames are the normalized names a download may carry its release
// name under: the file's, with and without its extension, and each folder's
// above it (a release folder may hold subfolders).
func releaseNames(source string) []string {
	if source == "" {
		return nil
	}
	source = filepath.Clean(source)
	base := filepath.Base(source)
	names := []string{normalizeRelease(base), normalizeRelease(strings.TrimSuffix(base, filepath.Ext(base)))}
	for dir := filepath.Dir(source); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		names = append(names, normalizeRelease(filepath.Base(dir)))
	}
	return names
}

// normalizeRelease keeps only a release name's letters and digits, so the
// download client's folder name matches the app's record despite characters
// the client replaced.
func normalizeRelease(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, name)
}

// reload loads the folders unless a load was attempted within minAge, so
// callers that waited on another caller's load reuse it.
func (x *FolderIndex) reload(minAge time.Duration) {
	x.loadMu.Lock()
	defer x.loadMu.Unlock()

	x.mu.RLock()
	recent := !x.triedAt.IsZero() && time.Since(x.triedAt) < minAge
	x.mu.RUnlock()
	if recent {
		return
	}

	folders, err := x.load()

	x.mu.Lock()
	defer x.mu.Unlock()
	x.triedAt = time.Now()
	if err != nil {
		return // Keep stale entries on error
	}
	byTitle := make(map[string][]ArrFolder, len(folders))
	byRelease := make(map[string][]ArrFolder)
	for _, f := range folders {
		if f.Path == "" {
			continue
		}
		key := normalizeTitle(f.Title)
		byTitle[key] = append(byTitle[key], f)
		for _, r := range f.Releases {
			if key := normalizeRelease(r); key != "" {
				byRelease[key] = append(byRelease[key], f)
			}
		}
	}
	x.byTitle = byTitle
	x.byRelease = byRelease
	x.loadedAt = x.triedAt
}
