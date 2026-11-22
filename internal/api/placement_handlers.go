package api

import (
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Nomadcxx/plex2jellyfin/internal/config"
	"github.com/Nomadcxx/plex2jellyfin/internal/library"
)

// Preview sizes for "where would the next item go".
const (
	previewMovieBytes   = 5 << 30
	previewEpisodeBytes = 2 << 30
)

// PlacementHandlers reports per-drive fill and where new content would go.
type PlacementHandlers struct {
	Mu   *sync.RWMutex
	Cfg  *config.Config
	stat library.DriveStatFunc // nil means library.StatDrive
}

type placementRoot struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

type placementDrive struct {
	Device        uint64          `json:"device"`
	Mount         string          `json:"mount"`
	TotalBytes    int64           `json:"total_bytes"`
	FreeBytes     int64           `json:"free_bytes"`
	FillPercent   float64         `json:"fill_percent"`
	Roots         []placementRoot `json:"roots"`
	Available     bool            `json:"available"`
	NoNewContent  bool            `json:"no_new_content"`
	OverHighWater bool            `json:"over_high_water"`
	Error         string          `json:"error"`
}

type placementChoice struct {
	Library string `json:"library"`
	Reason  string `json:"reason"`
}

type placementNext struct {
	Movie      *placementChoice `json:"movie"`
	MovieError string           `json:"movie_error"`
	Show       *placementChoice `json:"show"`
	ShowError  string           `json:"show_error"`
}

type placementDrivesResponse struct {
	Policy           string           `json:"policy"`
	HighWaterPercent int              `json:"high_water_percent"`
	Drives           []placementDrive `json:"drives"`
	Next             placementNext    `json:"next"`
}

func (h *PlacementHandlers) GetDrives(w http.ResponseWriter, r *http.Request) {
	if h.Mu != nil {
		h.Mu.RLock()
	}
	movies := append([]string(nil), h.Cfg.Libraries.Movies...)
	tv := append([]string(nil), h.Cfg.Libraries.TV...)
	pc := h.Cfg.Placement
	pc.NoNewContent = append([]string(nil), pc.NoNewContent...)
	if h.Mu != nil {
		h.Mu.RUnlock()
	}

	stat := h.stat
	if stat == nil {
		stat = library.StatDrive
	}
	placement := library.PlacementFromConfig(pc)
	resp := placementDrivesResponse{
		Policy:           pc.Policy,
		HighWaterPercent: pc.HighWaterPercent,
		Drives:           groupDrives(movies, tv, stat, placement),
	}
	resp.Next.Movie, resp.Next.MovieError = previewPlacement(movies, placement, stat, previewMovieBytes)
	resp.Next.Show, resp.Next.ShowError = previewPlacement(tv, placement, stat, previewEpisodeBytes)
	writeJSON(w, http.StatusOK, resp)
}

// groupDrives stats every library root and merges roots that share a
// filesystem. A root that can't be read gets its own unavailable entry.
func groupDrives(movies, tv []string, stat library.DriveStatFunc, p library.Placement) []placementDrive {
	drives := []placementDrive{}
	byDevice := map[uint64]int{}
	add := func(path, kind string) {
		root := placementRoot{Path: path, Kind: kind}
		d, err := stat(path)
		if err != nil {
			drives = append(drives, placementDrive{Mount: filepath.Dir(filepath.Clean(path)), Roots: []placementRoot{root}, Error: err.Error()})
			return
		}
		if i, ok := byDevice[d.Device]; ok {
			drives[i].Roots = append(drives[i].Roots, root)
			return
		}
		byDevice[d.Device] = len(drives)
		fill := d.FillAfter(0)
		drives = append(drives, placementDrive{
			Device:        d.Device,
			TotalBytes:    d.Total,
			FreeBytes:     d.Free,
			FillPercent:   fill,
			Roots:         []placementRoot{root},
			Available:     true,
			OverHighWater: fill > p.HighWaterPercent,
		})
	}
	for _, path := range movies {
		add(path, "movies")
	}
	for _, path := range tv {
		add(path, "tv")
	}
	for i := range drives {
		if !drives[i].Available {
			continue
		}
		drives[i].Mount = commonParent(drives[i].Roots)
		drives[i].NoNewContent = true
		for _, root := range drives[i].Roots {
			drives[i].NoNewContent = drives[i].NoNewContent && p.Flagged(root.Path)
		}
	}
	return drives
}

// commonParent is the deepest directory holding every root; a lone root
// reports its parent.
func commonParent(roots []placementRoot) string {
	parent := filepath.Dir(filepath.Clean(roots[0].Path))
	for _, root := range roots[1:] {
		path := filepath.Clean(root.Path)
		for parent != "/" && path != parent && !strings.HasPrefix(path, parent+string(filepath.Separator)) {
			parent = filepath.Dir(parent)
		}
	}
	return parent
}

func previewPlacement(libraries []string, p library.Placement, stat library.DriveStatFunc, size int64) (*placementChoice, string) {
	sel := library.NewSelectorWithConfig(library.SelectorConfig{
		Libraries: libraries,
		Placement: library.NewPlacementSource(p),
		Stat:      stat,
	})
	result, err := sel.PreviewPlacement(size)
	if err != nil {
		return nil, err.Error()
	}
	return &placementChoice{Library: result.Library, Reason: result.Reason}, ""
}
