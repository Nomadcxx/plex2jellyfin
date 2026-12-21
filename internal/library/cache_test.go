package library

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func staticFolders(folders ...ArrFolder) func() ([]ArrFolder, error) {
	return func() ([]ArrFolder, error) { return folders, nil }
}

func TestFolderIndexFind(t *testing.T) {
	index := NewFolderIndex(staticFolders(
		ArrFolder{Title: "Fallout", Year: 2024, Path: "/mnt/STORAGE2/TVSHOWS/Fallout (2024)"},
		ArrFolder{Title: "Doctor Who", Year: 1963, Path: "/mnt/STORAGE1/TVSHOWS/Doctor Who (1963)"},
		ArrFolder{Title: "Doctor Who", Year: 2005, Path: "/mnt/STORAGE3/TVSHOWS/Doctor Who (2005)"},
		ArrFolder{Title: "No Folder", Year: 2020},
	), time.Hour)

	tests := []struct {
		title, year, want string
	}{
		{"Fallout", "", "/mnt/STORAGE2/TVSHOWS/Fallout (2024)"},
		{"FALLOUT", "2024", "/mnt/STORAGE2/TVSHOWS/Fallout (2024)"},
		{"Fallout", "2023", ""}, // the year disagrees
		{"Doctor Who", "", ""},  // two shows share the title
		{"Doctor Who", "2005", "/mnt/STORAGE3/TVSHOWS/Doctor Who (2005)"},
		{"No Folder", "", ""},
		{"Nonexistent Show", "", ""},
	}
	for _, tt := range tests {
		got, ok := index.Find(tt.title, tt.year)
		if ok != (tt.want != "") || got.Path != tt.want {
			t.Errorf("Find(%q, %q) = %q, %v; want %q", tt.title, tt.year, got.Path, ok, tt.want)
		}
	}
}

// growingFolders serves a list the test can add to, like Sonarr or Radarr
// gaining an item, and counts the loads.
type growingFolders struct {
	mu      sync.Mutex
	folders []ArrFolder
	fail    bool
	loads   int
}

func (g *growingFolders) load() ([]ArrFolder, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.loads++
	if g.fail {
		return nil, errors.New("radarr is down")
	}
	return append([]ArrFolder(nil), g.folders...), nil
}

func (g *growingFolders) add(f ArrFolder) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.folders = append(g.folders, f)
}

// Radarr often adds a movie moments before its download arrives, so a title
// the index lacks makes it reload rather than answer from its old copy.
func TestFolderIndexReloadsForATitleAddedSinceTheLastLoad(t *testing.T) {
	source := &growingFolders{folders: []ArrFolder{{Title: "Old Film", Year: 2020, Path: "/movies/Old Film (2020)"}}}
	index := NewFolderIndex(source.load, time.Hour)
	if _, ok := index.Find("Old Film", ""); !ok || source.loads != 1 {
		t.Fatalf("first lookup should load once: found=%v loads=%d", ok, source.loads)
	}

	index.retry = 0
	source.add(ArrFolder{Title: "New Film", Year: 2024, Path: "/movies/New Film (2024)"})
	if got, ok := index.Find("New Film", "2024"); !ok || got.Path != "/movies/New Film (2024)" {
		t.Fatalf("a movie added after the last load was not found: %+v %v", got, ok)
	}
}

func TestFolderIndexLimitsReloadsForUnknownTitles(t *testing.T) {
	source := &growingFolders{}
	index := NewFolderIndex(source.load, time.Hour)
	for range 5 {
		if _, ok := index.Find("Torrent Only", ""); ok {
			t.Fatal("found a title the app does not have")
		}
	}
	if source.loads != 1 {
		t.Fatalf("misses within the retry window loaded %d times, want 1", source.loads)
	}
}

func TestFolderIndexKeepsEntriesWhenAReloadFails(t *testing.T) {
	source := &growingFolders{folders: []ArrFolder{{Title: "Old Show", Year: 2020, Path: "/tv/Old Show (2020)"}}}
	index := NewFolderIndex(source.load, time.Millisecond)
	if _, ok := index.Find("Old Show", ""); !ok {
		t.Fatal("first lookup failed")
	}
	source.mu.Lock()
	source.fail = true
	source.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	if _, ok := index.Find("Old Show", ""); !ok || source.loads != 2 {
		t.Fatalf("a failed reload must keep the previous entries: found=%v loads=%d", ok, source.loads)
	}
}
