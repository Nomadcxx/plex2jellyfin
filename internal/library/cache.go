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
// folder. Once the entries are older than ttl, the next lookup refreshes
// them in the background; a failed refresh keeps the old entries.
type FolderIndex struct {
	load       func() ([]ArrFolder, error)
	byTitle    map[string][]ArrFolder // normalized title -> folders
	expiry     time.Time
	ttl        time.Duration
	mu         sync.RWMutex
	refreshing bool
}

func NewFolderIndex(load func() ([]ArrFolder, error), ttl time.Duration) *FolderIndex {
	x := &FolderIndex{load: load, byTitle: map[string][]ArrFolder{}, ttl: ttl}
	x.refresh()
	return x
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
	x.ensureFresh()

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

func (x *FolderIndex) ensureFresh() {
	x.mu.RLock()
	needsRefresh := time.Now().After(x.expiry) && !x.refreshing
	x.mu.RUnlock()

	if needsRefresh {
		go x.refresh()
	}
}

func (x *FolderIndex) refresh() {
	x.mu.Lock()
	if x.refreshing {
		x.mu.Unlock()
		return
	}
	x.refreshing = true
	x.mu.Unlock()

	defer func() {
		x.mu.Lock()
		x.refreshing = false
		x.mu.Unlock()
	}()

	folders, err := x.load()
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

	x.mu.Lock()
	x.byTitle = byTitle
	x.expiry = time.Now().Add(x.ttl)
	x.mu.Unlock()
}
