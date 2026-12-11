package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Nomadcxx/plex2jellyfin/internal/config"
	"github.com/Nomadcxx/plex2jellyfin/internal/library"
)

const testGiB = int64(1) << 30

type fakeDrive struct {
	device      uint64
	total, free int64
}

func placementStat(drives map[string]fakeDrive) library.DriveStatFunc {
	return func(path string) (library.Drive, error) {
		d, ok := drives[path]
		if !ok {
			return library.Drive{}, fmt.Errorf("%s is not mounted", path)
		}
		return library.Drive{Device: d.device, Total: d.total * testGiB, Free: d.free * testGiB}, nil
	}
}

func getPlacementDrives(t *testing.T, cfg *config.Config, drives map[string]fakeDrive) placementDrivesResponse {
	t.Helper()
	h := &PlacementHandlers{Cfg: cfg, stat: placementStat(drives)}
	rec := httptest.NewRecorder()
	h.GetDrives(rec, httptest.NewRequest(http.MethodGet, "/api/v1/placement/drives", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp placementDrivesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func placementConfig(movies, tv []string) *config.Config {
	cfg := config.DefaultConfig()
	cfg.Libraries.Movies = movies
	cfg.Libraries.TV = tv
	return cfg
}

func TestGetPlacementDrivesGroupsRootsByDevice(t *testing.T) {
	cfg := placementConfig([]string{"/mnt/S3/MOVIES", "/mnt/S4/MOVIES"}, []string{"/mnt/S3/TVSHOWS"})
	resp := getPlacementDrives(t, cfg, map[string]fakeDrive{
		"/mnt/S3/MOVIES": {1, 1000, 520}, "/mnt/S3/TVSHOWS": {1, 1000, 520}, "/mnt/S4/MOVIES": {2, 1000, 330},
	})
	if resp.Policy != "even_fill" || resp.HighWaterPercent != 92 || len(resp.Drives) != 2 {
		t.Fatalf("resp = %+v", resp)
	}
	s3 := resp.Drives[0]
	if s3.Mount != "/mnt/S3" || s3.Device != 1 || len(s3.Roots) != 2 || s3.Roots[1].Kind != "tv" || !s3.Available || s3.FillPercent < 47.9 || s3.FillPercent > 48.1 {
		t.Fatalf("S3 = %+v", s3)
	}
	if resp.Drives[1].Mount != "/mnt/S4" || len(resp.Drives[1].Roots) != 1 {
		t.Fatalf("S4 = %+v", resp.Drives[1])
	}
	if resp.Next.Movie == nil || resp.Next.Movie.Library != "/mnt/S3/MOVIES" || !strings.HasPrefix(resp.Next.Movie.Reason, "even_fill:") {
		t.Fatalf("next movie = %+v (%s)", resp.Next.Movie, resp.Next.MovieError)
	}
	if resp.Next.Show == nil || resp.Next.Show.Library != "/mnt/S3/TVSHOWS" {
		t.Fatalf("next show = %+v (%s)", resp.Next.Show, resp.Next.ShowError)
	}
}

func TestGetPlacementDrivesFlagsAndHighWater(t *testing.T) {
	cfg := placementConfig([]string{"/mnt/S5/MOVIES", "/mnt/S8/MOVIES"}, nil)
	cfg.Placement.NoNewContent = []string{"/mnt/S8"}
	resp := getPlacementDrives(t, cfg, map[string]fakeDrive{
		"/mnt/S5/MOVIES": {5, 1000, 50}, "/mnt/S8/MOVIES": {8, 1000, 500},
	})
	if !resp.Drives[0].OverHighWater || resp.Drives[0].NoNewContent {
		t.Fatalf("S5 = %+v", resp.Drives[0])
	}
	if resp.Drives[1].OverHighWater || !resp.Drives[1].NoNewContent {
		t.Fatalf("S8 = %+v", resp.Drives[1])
	}
}

func TestGetPlacementDrivesUnavailableRoot(t *testing.T) {
	cfg := placementConfig([]string{"/mnt/S1/MOVIES", "/mnt/S3/MOVIES"}, nil)
	resp := getPlacementDrives(t, cfg, map[string]fakeDrive{"/mnt/S3/MOVIES": {3, 1000, 520}})
	if len(resp.Drives) != 2 {
		t.Fatalf("drives = %+v", resp.Drives)
	}
	s1 := resp.Drives[0]
	if s1.Available || s1.Device != 0 || !strings.Contains(s1.Error, "not mounted") || len(s1.Roots) != 1 || s1.Roots[0].Path != "/mnt/S1/MOVIES" {
		t.Fatalf("S1 = %+v", s1)
	}
	if resp.Next.Movie == nil || resp.Next.Movie.Library != "/mnt/S3/MOVIES" {
		t.Fatalf("next movie = %+v", resp.Next.Movie)
	}
}

func TestGetPlacementDrivesNoEligibleSetsError(t *testing.T) {
	cfg := placementConfig([]string{"/mnt/S5/MOVIES", "/mnt/S6/MOVIES"}, []string{"/mnt/S5/TVSHOWS", "/mnt/S6/TVSHOWS"})
	resp := getPlacementDrives(t, cfg, map[string]fakeDrive{
		"/mnt/S5/MOVIES": {5, 1000, 50}, "/mnt/S5/TVSHOWS": {5, 1000, 50},
		"/mnt/S6/MOVIES": {6, 1000, 60}, "/mnt/S6/TVSHOWS": {6, 1000, 60},
	})
	if resp.Next.Movie != nil || !strings.Contains(resp.Next.MovieError, "over high-water") {
		t.Fatalf("movie = %+v %q", resp.Next.Movie, resp.Next.MovieError)
	}
	if resp.Next.Show != nil || !strings.Contains(resp.Next.ShowError, "over high-water") {
		t.Fatalf("show = %+v %q", resp.Next.Show, resp.Next.ShowError)
	}
}

func TestGetPlacementDrivesNoLibrariesReturnsEmptyList(t *testing.T) {
	h := &PlacementHandlers{Cfg: placementConfig(nil, nil), stat: placementStat(nil)}
	rec := httptest.NewRecorder()
	h.GetDrives(rec, httptest.NewRequest(http.MethodGet, "/api/v1/placement/drives", nil))
	if !strings.Contains(rec.Body.String(), `"drives":[]`) {
		t.Fatalf("drives must be an empty list, not null: %s", rec.Body.String())
	}
}
