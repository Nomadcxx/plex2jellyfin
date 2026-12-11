package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Nomadcxx/plex2jellyfin/internal/library"
	"github.com/Nomadcxx/plex2jellyfin/internal/logging"
	"github.com/Nomadcxx/plex2jellyfin/internal/transfer"
)

func TestNewMediaHandlerSharesPlacementSource(t *testing.T) {
	root := t.TempDir()
	movieA, movieB := filepath.Join(root, "movies-a"), filepath.Join(root, "movies-b")
	for _, dir := range []string{movieA, movieB, filepath.Join(root, "tv")} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	source := filepath.Join(root, "Fresh.Film.2026.mkv")
	require.NoError(t, os.WriteFile(source, []byte("x"), 0o644))

	src := library.NewPlacementSource(library.Placement{Policy: library.PolicyEvenFill, HighWaterPercent: 99})
	handler, err := NewMediaHandler(MediaHandlerConfig{
		TVLibraries: []string{filepath.Join(root, "tv")},
		MovieLibs:   []string{movieA, movieB},
		Backend:     transfer.BackendNative,
		Logger:      logging.Nop(),
		Placement:   src,
	})
	require.NoError(t, err)

	got, err := handler.selectMovieLibrary(source, "Fresh Film", "2026")
	require.NoError(t, err)
	require.Equal(t, movieA, got.Library)

	// A reload that flags movies-a must reach the handler's selectors.
	src.Set(library.Placement{Policy: library.PolicyEvenFill, HighWaterPercent: 99, NoNewContent: []string{movieA}})
	got, err = handler.selectMovieLibrary(source, "Fresh Film", "2026")
	require.NoError(t, err)
	require.Equal(t, movieB, got.Library)

	handler.movieSelector = nil // fallback selector must share the source too
	got, err = handler.selectMovieLibrary(source, "Fresh Film", "2026")
	require.NoError(t, err)
	require.Equal(t, movieB, got.Library)
}
