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
		got, _, ok := index.Find("", tt.title, tt.year)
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
	if _, _, ok := index.Find("", "Old Film", ""); !ok || source.loads != 1 {
		t.Fatalf("first lookup should load once: found=%v loads=%d", ok, source.loads)
	}

	index.retry = 0
	source.add(ArrFolder{Title: "New Film", Year: 2024, Path: "/movies/New Film (2024)"})
	if got, _, ok := index.Find("", "New Film", "2024"); !ok || got.Path != "/movies/New Film (2024)" {
		t.Fatalf("a movie added after the last load was not found: %+v %v", got, ok)
	}
}

func TestFolderIndexLimitsReloadsForUnknownTitles(t *testing.T) {
	source := &growingFolders{}
	index := NewFolderIndex(source.load, time.Hour)
	for range 5 {
		if _, _, ok := index.Find("", "Torrent Only", ""); ok {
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
	if _, _, ok := index.Find("", "Old Show", ""); !ok {
		t.Fatal("first lookup failed")
	}
	source.mu.Lock()
	source.fail = true
	source.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	if _, _, ok := index.Find("", "Old Show", ""); !ok || source.loads != 2 {
		t.Fatalf("a failed reload must keep the previous entries: found=%v loads=%d", ok, source.loads)
	}
}

// Sonarr and Radarr record the release they grabbed for an item, which
// places a download whose name parses to another title.
func TestFolderIndexFindsTheItemAGrabbedReleaseIsFor(t *testing.T) {
	const release = "Le.Fabuleux.Destin.d.Amelie.Poulain.2001.1080p.BluRay.x264-GRP"
	index := NewFolderIndex(staticFolders(
		ArrFolder{Title: "Amélie", Year: 2001, Path: "/movies/Amélie (2001)", Releases: []string{release, release}},
		ArrFolder{Title: "Heat", Year: 1995, Path: "/movies/Heat (1995)", Releases: []string{"Twice.Grabbed.1995.1080p-GRP"}},
		ArrFolder{Title: "Heat", Year: 1986, Path: "/movies/Heat (1986)", Releases: []string{"Twice.Grabbed.1995.1080p-GRP"}},
	), time.Hour)
	parsed := "Le Fabuleux Destin d Amelie Poulain"

	tests := []struct {
		name, source, title, year, want string
		grabbed                         bool
	}{
		{"release folder", "/dl/movies/" + release + "/amelie.mkv", parsed, "2001", "/movies/Amélie (2001)", true},
		{"release subfolder", "/dl/movies/" + release + "/CD1/amelie.mkv", parsed, "2001", "/movies/Amélie (2001)", true},
		{"single file", "/dl/movies/" + release + ".mkv", parsed, "2001", "/movies/Amélie (2001)", true},
		{"client replaced characters", "/dl/movies/Le Fabuleux Destin d Amelie Poulain 2001 1080p BluRay x264 GRP/a.mkv", parsed, "2001", "/movies/Amélie (2001)", true},
		{"grabbed for two items falls back to the title", "/dl/Twice.Grabbed.1995.1080p-GRP/heat.mkv", "Heat", "1995", "/movies/Heat (1995)", false},
		{"unknown release falls back to the title", "/dl/Amelie.2001.720p-OTHER/a.mkv", "Amélie", "", "/movies/Amélie (2001)", false},
		{"unknown release and title", "/dl/Other.Film.2001.720p-OTHER/a.mkv", "Other Film", "2001", "", false},
	}
	for _, tt := range tests {
		got, grabbed, ok := index.Find(tt.source, tt.title, tt.year)
		if ok != (tt.want != "") || got.Path != tt.want || grabbed != tt.grabbed {
			t.Errorf("%s: Find = %q, grabbed=%v, %v; want %q, grabbed=%v", tt.name, got.Path, grabbed, ok, tt.want, tt.grabbed)
		}
	}
}

// The app grabs a release moments before its download arrives, so a release
// the index lacks makes it reload.
func TestFolderIndexReloadsForAReleaseGrabbedSinceTheLastLoad(t *testing.T) {
	source := &growingFolders{folders: []ArrFolder{{Title: "Shōgun", Year: 2024, Path: "/tv/Shōgun (2024)"}}}
	index := NewFolderIndex(source.load, time.Hour)
	if _, _, ok := index.Find("", "Shōgun", ""); !ok {
		t.Fatal("first lookup failed")
	}

	index.retry = 0
	source.mu.Lock()
	source.folders[0].Releases = []string{"Shogun.2024.S01E02.1080p.WEB.h264-GRP"}
	source.mu.Unlock()
	got, grabbed, ok := index.Find("/dl/tv/Shogun.2024.S01E02.1080p.WEB.h264-GRP/shogun.s01e02.mkv", "Shogun", "2024")
	if !ok || !grabbed || got.Path != "/tv/Shōgun (2024)" {
		t.Fatalf("a release grabbed after the last load was not found: %+v grabbed=%v %v", got, grabbed, ok)
	}
}
