package organizer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Nomadcxx/plex2jellyfin/internal/radarr"
	"github.com/Nomadcxx/plex2jellyfin/internal/sonarr"
	"github.com/Nomadcxx/plex2jellyfin/internal/transfer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// arrServer answers Sonarr's /api/v3/series or Radarr's /api/v3/movie with items.
func arrServer(t *testing.T, endpoint string, items any) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != endpoint {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(items)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func fileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// A show Sonarr knows but the library doesn't have yet goes into Sonarr's
// folder, so Sonarr finds the episode instead of searching for it again.
func TestOrganizeTVEpisodeAutoUsesSonarrFolderForNewShow(t *testing.T) {
	base := t.TempDir()
	first, second := filepath.Join(base, "STORAGE1", "TVSHOWS"), filepath.Join(base, "STORAGE2", "TVSHOWS")
	require.NoError(t, os.MkdirAll(first, 0o755))
	require.NoError(t, os.MkdirAll(second, 0o755))
	expected := filepath.Join(second, "Silo (2023)")
	url := arrServer(t, "/api/v3/series", []sonarr.Series{{ID: 7, Title: "Silo", Year: 2023, Path: expected}})

	source := filepath.Join(base, "downloads", "Silo.S01E02.1080p.WEB-DL.mkv")
	createTestFile(t, source, 2*1024*1024)
	org, err := NewOrganizer([]string{first, second},
		WithBackend(transfer.BackendRsync),
		WithSonarrClient(sonarr.NewClient(sonarr.Config{URL: url, APIKey: "test"})),
	)
	require.NoError(t, err)

	result, err := org.OrganizeTVEpisodeAuto(source, fileSize)
	require.NoError(t, err)
	require.True(t, result.Success, "organize: %v %s", result.Error, result.SkipReason)
	assert.Equal(t, filepath.Join(expected, "Season 01"), filepath.Dir(result.TargetPath))
	assert.FileExists(t, result.TargetPath)
	assert.NoDirExists(t, filepath.Join(first, "Silo"))
}

// A show already in the library stays in its folder even when Sonarr points
// somewhere else: never split a show across folders.
func TestOrganizeTVEpisodeAutoKeepsExistingShowFolder(t *testing.T) {
	base := t.TempDir()
	first, second := filepath.Join(base, "STORAGE1", "TVSHOWS"), filepath.Join(base, "STORAGE2", "TVSHOWS")
	existing := filepath.Join(first, "Silo")
	createTestFile(t, filepath.Join(existing, "Season 01", "Silo S01E01.mkv"), 2*1024*1024)
	require.NoError(t, os.MkdirAll(second, 0o755))
	url := arrServer(t, "/api/v3/series", []sonarr.Series{{ID: 7, Title: "Silo", Year: 2023, Path: filepath.Join(second, "Silo (2023)")}})

	source := filepath.Join(base, "downloads", "Silo.S01E02.1080p.WEB-DL.mkv")
	createTestFile(t, source, 2*1024*1024)
	org, err := NewOrganizer([]string{first, second},
		WithBackend(transfer.BackendRsync),
		WithSonarrClient(sonarr.NewClient(sonarr.Config{URL: url, APIKey: "test"})),
	)
	require.NoError(t, err)

	result, err := org.OrganizeTVEpisodeAuto(source, fileSize)
	require.NoError(t, err)
	require.True(t, result.Success, "organize: %v %s", result.Error, result.SkipReason)
	assert.Equal(t, filepath.Join(existing, "Season 01"), filepath.Dir(result.TargetPath))
	assert.NoDirExists(t, filepath.Join(second, "Silo (2023)"))
}

// A new movie goes into the folder Radarr expects in the chosen library; a
// movie whose folder already exists stays there.
func TestOrganizeMovieUsesRadarrFolder(t *testing.T) {
	base := t.TempDir()
	library := filepath.Join(base, "MOVIES")
	require.NoError(t, os.MkdirAll(library, 0o755))
	expected := filepath.Join(library, "The Matrix (1999) {imdb-tt0133093}")
	url := arrServer(t, "/api/v3/movie", []radarr.Movie{
		{ID: 1, Title: "The Matrix", Year: 1999, Path: expected},
		{ID: 2, Title: "Heat", Year: 1995, Path: filepath.Join(library, "Heat (1995) {imdb-tt0113277}")},
	})
	existingHeat := filepath.Join(library, "Heat (1995)")
	require.NoError(t, os.MkdirAll(existingHeat, 0o755))

	org, err := NewOrganizer([]string{library},
		WithBackend(transfer.BackendRsync),
		WithRadarrClient(radarr.NewClient(radarr.Config{URL: url, APIKey: "test"})),
	)
	require.NoError(t, err)

	matrix := filepath.Join(base, "downloads", "The.Matrix.1999.1080p.BluRay.mkv")
	createTestFile(t, matrix, 2*1024*1024)
	result, err := org.OrganizeMovie(matrix, library)
	require.NoError(t, err)
	require.True(t, result.Success, "organize: %v %s", result.Error, result.SkipReason)
	assert.Equal(t, filepath.Join(expected, "The Matrix (1999).mkv"), result.TargetPath)

	heat := filepath.Join(base, "downloads", "Heat.1995.1080p.BluRay.mkv")
	createTestFile(t, heat, 2*1024*1024)
	result, err = org.OrganizeMovie(heat, library)
	require.NoError(t, err)
	require.True(t, result.Success, "organize: %v %s", result.Error, result.SkipReason)
	assert.Equal(t, filepath.Join(existingHeat, "Heat (1995).mkv"), result.TargetPath)
}
