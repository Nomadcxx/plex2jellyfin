package library

import (
	"strconv"
	"sync"
	"time"

	"github.com/Nomadcxx/plex2jellyfin/internal/radarr"
	"github.com/Nomadcxx/plex2jellyfin/internal/sonarr"
)

// ArrFolder is the folder Sonarr or Radarr expects for one show or movie.
type ArrFolder struct {
	Title string
	Year  int
	Path  string
}

// FolderIndex caches where Sonarr or Radarr expects each show or movie
// folder. It loads on first use and again once its entries are older than
// ttl. A title it lacks also makes it reload, at most once per retry, since
// the app often adds an item moments before its download arrives. A failed
// load keeps the old entries.
type FolderIndex struct {
	load     func() ([]ArrFolder, error)
	ttl      time.Duration
	retry    time.Duration
	loadMu   sync.Mutex // one load at a time
	mu       sync.RWMutex
	byTitle  map[string][]ArrFolder // normalized title -> folders
	loadedAt time.Time              // last successful load
	triedAt  time.Time              // last load attempt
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
		for i, s := range series {
			folders[i] = ArrFolder{Title: s.Title, Year: s.Year, Path: s.Path}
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
		for i, m := range movies {
			folders[i] = ArrFolder{Title: m.Title, Year: m.Year, Path: m.Path}
		}
		return folders, nil
	}, ttl)
}

// Find returns the folder of the only show or movie with this title, and
// this year when one is given. Several matches mean the title can't tell
// them apart, so Find reports none rather than guess.
func (x *FolderIndex) Find(title, year string) (ArrFolder, bool) {
	x.mu.RLock()
	stale := time.Since(x.loadedAt) > x.ttl
	x.mu.RUnlock()
	if stale {
		x.reload(x.ttl)
	}
	if f, ok := x.lookup(title, year); ok {
		return f, true
	}
	x.reload(x.retry)
	return x.lookup(title, year)
}

func (x *FolderIndex) lookup(title, year string) (ArrFolder, bool) {
	x.mu.RLock()
	defer x.mu.RUnlock()

	var found []ArrFolder
	for _, f := range x.byTitle[normalizeTitle(title)] {
		if year == "" || strconv.Itoa(f.Year) == year {
			found = append(found, f)
		}
	}
	if len(found) != 1 {
		return ArrFolder{}, false
	}
	return found[0], true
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
	for _, f := range folders {
		if f.Path == "" {
			continue
		}
		key := normalizeTitle(f.Title)
		byTitle[key] = append(byTitle[key], f)
	}
	x.byTitle = byTitle
	x.loadedAt = x.triedAt
}
