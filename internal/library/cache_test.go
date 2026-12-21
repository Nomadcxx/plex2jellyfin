package library

import (
	"errors"
	"sync/atomic"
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

func TestFolderIndexRefreshesInBackgroundAndKeepsStaleEntriesOnError(t *testing.T) {
	var calls atomic.Int32
	index := NewFolderIndex(func() ([]ArrFolder, error) {
		switch calls.Add(1) {
		case 1:
			return []ArrFolder{{Title: "Old Show", Year: 2020, Path: "/tv/Old Show (2020)"}}, nil
		case 2:
			return nil, errors.New("sonarr is down")
		default:
			return []ArrFolder{{Title: "New Show", Year: 2024, Path: "/tv/New Show (2024)"}}, nil
		}
	}, 10*time.Millisecond)

	time.Sleep(20 * time.Millisecond)
	if _, ok := index.Find("Old Show", ""); !ok {
		t.Fatal("a failed refresh must keep the previous entries")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := index.Find("New Show", ""); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("index never refreshed (loads: %d)", calls.Load())
		}
		time.Sleep(15 * time.Millisecond)
	}
}
