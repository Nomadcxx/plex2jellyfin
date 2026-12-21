package database

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// dropUniqueConstraint recreates the given table without the UNIQUE constraint
// so we can insert duplicate (title_normalized, year) rows to simulate conflicts.
func dropUniqueConstraint(t *testing.T, db *MediaDB, table string) {
	t.Helper()

	// SQLite cannot DROP CONSTRAINT, so we recreate the table.
	// 1. Rename original
	_, err := db.db.Exec("ALTER TABLE " + table + " RENAME TO " + table + "_orig")
	if err != nil {
		t.Fatalf("rename %s failed: %v", table, err)
	}

	// 2. Create new table without UNIQUE constraint
	var createSQL string
	switch table {
	case "movies":
		createSQL = `CREATE TABLE movies (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			title TEXT NOT NULL,
			title_normalized TEXT NOT NULL,
			year INTEGER,
			tmdb_id INTEGER, imdb_id TEXT, radarr_id INTEGER,
			canonical_path TEXT NOT NULL, library_root TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT 'plex2jellyfin',
			source_priority INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			last_synced_at DATETIME
		)`
	case "series":
		createSQL = `CREATE TABLE series (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			title TEXT NOT NULL,
			title_normalized TEXT NOT NULL,
			year INTEGER,
			tvdb_id INTEGER, imdb_id TEXT, sonarr_id INTEGER,
			canonical_path TEXT NOT NULL, library_root TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT 'plex2jellyfin',
			source_priority INTEGER NOT NULL DEFAULT 0,
			episode_count INTEGER DEFAULT 0,
			last_episode_added DATETIME,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			last_synced_at DATETIME
		)`
	}
	_, err = db.db.Exec(createSQL)
	if err != nil {
		t.Fatalf("recreate %s failed: %v", table, err)
	}

	// 3. Copy data back (empty in fresh test DB, but keeps schema consistent)
	_, err = db.db.Exec("INSERT INTO " + table + " SELECT * FROM " + table + "_orig")
	if err != nil {
		// OK if orig is empty
	}
	// 4. Drop original
	_, _ = db.db.Exec("DROP TABLE " + table + "_orig")
}

// insertConflictRow inserts a raw row into movies or series table to simulate
// a conflict (same title_normalized + year, different canonical_path).
// Requires dropUniqueConstraint to have been called first.
func insertConflictRow(t *testing.T, db *MediaDB, table, title, normTitle string, year int, path string) {
	t.Helper()
	_, err := db.db.Exec(
		`INSERT INTO `+table+` (title, title_normalized, year, canonical_path, library_root, source, source_priority, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		title, normTitle, year, path, "/library", "test", 50, time.Now(), time.Now(),
	)
	if err != nil {
		t.Fatalf("insert into %s failed: %v", table, err)
	}
}

func insertUnresolvedConflict(t *testing.T, db *MediaDB, title, normTitle string, year int, locations []string) {
	t.Helper()
	locationsJSON, err := json.Marshal(locations)
	if err != nil {
		t.Fatalf("marshal conflict locations: %v", err)
	}
	_, err = db.db.Exec(`
		INSERT INTO conflicts (media_type, title, title_normalized, year, locations, created_at)
		VALUES ('series', ?, ?, ?, ?, CURRENT_TIMESTAMP)
	`, title, normTitle, year, string(locationsJSON))
	if err != nil {
		t.Fatalf("insert unresolved conflict: %v", err)
	}
}

func assertConflictResolvedAt(t *testing.T, db *MediaDB, normTitle string, year int, wantPath string) {
	t.Helper()
	var resolved bool
	var resolvedPath string
	if err := db.db.QueryRow(`
		SELECT resolved, resolved_path FROM conflicts
		WHERE media_type = 'series' AND title_normalized = ? AND year = ?
	`, normTitle, year).Scan(&resolved, &resolvedPath); err != nil {
		t.Fatalf("read resolved conflict: %v", err)
	}
	if !resolved || resolvedPath != wantPath {
		t.Fatalf("conflict resolved=%v at %q, want resolved at %q", resolved, resolvedPath, wantPath)
	}
}

func TestDetectConflicts_RequiresLiveVideoInCanonicalLocations(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	dropUniqueConstraint(t, db, "series")

	root := t.TempDir()
	emptyLocation := filepath.Join(root, "empty")
	sampleLocation := filepath.Join(root, "sample")
	liveLocation := filepath.Join(root, "live")
	for _, dir := range []string{
		emptyLocation,
		filepath.Join(sampleLocation, "Sample"),
		filepath.Join(liveLocation, "Season 01"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("create location %s: %v", dir, err)
		}
	}
	for path, contents := range map[string]string{
		filepath.Join(sampleLocation, "Sample", "Example.S01E01.sample.mkv"): "sample",
		filepath.Join(liveLocation, "Season 01", "Example.S01E02.mkv"):       "episode",
	} {
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatalf("write video %s: %v", path, err)
		}
	}

	const year = 2005
	for _, location := range []string{emptyLocation, sampleLocation, liveLocation} {
		insertConflictRow(t, db, "series", "Example", "example", year, location)
	}
	insertUnresolvedConflict(t, db, "Example", "example", year, []string{emptyLocation, sampleLocation, liveLocation})

	for range 2 {
		conflicts, err := db.DetectConflicts()
		if err != nil {
			t.Fatalf("DetectConflicts: %v", err)
		}
		if len(conflicts) != 0 {
			t.Fatalf("empty/sample-only locations kept conflict unresolved: %+v", conflicts)
		}
	}
	var count int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM conflicts WHERE title_normalized = 'example'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("repeated detection generated %d conflict rows, want 1", count)
	}
	assertConflictResolvedAt(t, db, "example", year, liveLocation)
}

func TestDetectConflicts_IgnoresStaleIndexedVideoPaths(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()

	root := t.TempDir()
	staleLocation := filepath.Join(root, "stale")
	liveLocation := filepath.Join(root, "live")
	liveSeason := filepath.Join(liveLocation, "Season 01")
	if err := os.MkdirAll(liveSeason, 0o755); err != nil {
		t.Fatalf("create live location: %v", err)
	}
	if err := os.WriteFile(filepath.Join(liveSeason, "Example.S01E01.mkv"), []byte("episode"), 0o644); err != nil {
		t.Fatalf("write live video: %v", err)
	}
	year := 2005
	if err := db.UpsertMediaFile(&MediaFile{
		Path:            filepath.Join(staleLocation, "Season 01", "Example.S01E01.mkv"),
		Size:            100,
		MediaType:       "episode",
		NormalizedTitle: "example",
		Year:            &year,
	}); err != nil {
		t.Fatalf("insert stale indexed file: %v", err)
	}
	insertUnresolvedConflict(t, db, "Example", "example", year, []string{staleLocation, liveLocation})

	conflicts, err := db.DetectConflicts()
	if err != nil {
		t.Fatalf("DetectConflicts: %v", err)
	}
	if len(conflicts) != 0 {
		t.Fatalf("stale indexed path kept conflict unresolved: %+v", conflicts)
	}
	assertConflictResolvedAt(t, db, "example", year, liveLocation)
}

func TestDetectConflicts_KeepsConflictWithLiveVideoDescendants(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()

	root := t.TempDir()
	locations := []string{
		filepath.Join(root, "first"),
		filepath.Join(root, "empty"),
		filepath.Join(root, "second"),
	}
	if err := os.MkdirAll(locations[1], 0o755); err != nil {
		t.Fatalf("create empty location: %v", err)
	}
	filenames := []string{"Example.S01E01.mkv", "Example.S01E02.mkv"}
	for i, location := range []string{locations[0], locations[2]} {
		season := filepath.Join(location, "Season 01", "Disc 1")
		if err := os.MkdirAll(season, 0o755); err != nil {
			t.Fatalf("create location %s: %v", location, err)
		}
		path := filepath.Join(season, filenames[i])
		if err := os.WriteFile(path, []byte("episode"), 0o644); err != nil {
			t.Fatalf("write live video: %v", err)
		}
	}
	insertUnresolvedConflict(t, db, "Example", "example", 2005, locations)

	conflicts, err := db.DetectConflicts()
	if err != nil {
		t.Fatalf("DetectConflicts: %v", err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("live video descendants should keep the conflict unresolved, got %+v", conflicts)
	}
	if got := conflicts[0].Locations; len(got) != 2 || got[0] != locations[0] || got[1] != locations[2] {
		t.Fatalf("unresolved conflict locations = %v, want only live locations %v and %v", got, locations[0], locations[2])
	}
}

func TestDetectConflicts_LeavesUnverifiableLocationsOpen(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()

	live := writeConflictVideo(t, "episode.mkv")
	unverifiable := filepath.Join(t.TempDir(), "loop")
	if err := os.Symlink(unverifiable, unverifiable); err != nil {
		t.Fatal(err)
	}
	insertUnresolvedConflict(t, db, "Example", "example", 2005, []string{unverifiable, live})

	if _, err := db.DetectConflicts(); err == nil {
		t.Fatal("expected a filesystem error when the location cannot be verified")
	}
	conflicts, err := db.GetUnresolvedConflicts()
	if err != nil || len(conflicts) != 1 || len(conflicts[0].Locations) != 2 {
		t.Fatalf("expected both locations to stay open, got %+v, %v", conflicts, err)
	}
}

func TestDetectConflicts_FindsMovieAndSeriesConflicts(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()

	// Bypass UNIQUE(title_normalized, year) to simulate conflicts
	dropUniqueConstraint(t, db, "movies")
	dropUniqueConstraint(t, db, "series")

	// Movie conflict: same title_normalized+year, two different paths
	insertConflictRow(t, db, "movies", "Dracula", "dracula", 2020, writeConflictVideo(t, "Dracula.mkv"))
	insertConflictRow(t, db, "movies", "Dracula", "dracula", 2020, writeConflictVideo(t, "Dracula.mkv"))

	// Series conflict: same title_normalized+year, two different paths
	insertConflictRow(t, db, "series", "Rome", "rome", 2005, filepath.Dir(writeConflictVideo(t, "Rome.S01E01.mkv")))
	insertConflictRow(t, db, "series", "Rome", "rome", 2005, filepath.Dir(writeConflictVideo(t, "Rome.S01E02.mkv")))

	// Non-conflict: unique movie (should NOT appear)
	insertConflictRow(t, db, "movies", "Inception", "inception", 2010, "/storage1/Inception (2010)")

	conflicts, err := db.DetectConflicts()
	if err != nil {
		t.Fatalf("DetectConflicts failed: %v", err)
	}

	if len(conflicts) != 2 {
		t.Fatalf("expected 2 conflicts, got %d: %+v", len(conflicts), conflicts)
	}

	var movieConflict, seriesConflict *Conflict
	for i := range conflicts {
		switch conflicts[i].MediaType {
		case "movie":
			movieConflict = &conflicts[i]
		case "series":
			seriesConflict = &conflicts[i]
		}
	}

	if movieConflict == nil {
		t.Fatal("expected a movie conflict, got none")
	}
	if movieConflict.Title != "Dracula" {
		t.Errorf("movie conflict title: got %q, want %q", movieConflict.Title, "Dracula")
	}
	if movieConflict.TitleNormalized != "dracula" {
		t.Errorf("movie conflict norm: got %q, want %q", movieConflict.TitleNormalized, "dracula")
	}
	if len(movieConflict.Locations) != 2 {
		t.Errorf("movie conflict locations: got %d, want 2", len(movieConflict.Locations))
	}

	if seriesConflict == nil {
		t.Fatal("expected a series conflict, got none")
	}
	if seriesConflict.Title != "Rome" {
		t.Errorf("series conflict title: got %q, want %q", seriesConflict.Title, "Rome")
	}
	if seriesConflict.TitleNormalized != "rome" {
		t.Errorf("series conflict norm: got %q, want %q", seriesConflict.TitleNormalized, "rome")
	}
	if len(seriesConflict.Locations) != 2 {
		t.Errorf("series conflict locations: got %d, want 2", len(seriesConflict.Locations))
	}
}

func TestDetectConflicts_ResolvesStaleConflicts(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()

	dropUniqueConstraint(t, db, "series")
	root := t.TempDir()
	liveLocation := filepath.Join(root, "storage1", "Upload (2020)")
	staleLocation := filepath.Join(root, "storage4", "Upload (2020)")
	liveVideo := filepath.Join(liveLocation, "Season 01", "Upload.S01E01.mkv")
	staleVideo := filepath.Join(staleLocation, "Season 01", "Upload.S01E02.mkv")
	for _, path := range []string{liveVideo, staleVideo} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("create video directory: %v", err)
		}
		if err := os.WriteFile(path, []byte("episode"), 0o644); err != nil {
			t.Fatalf("write video: %v", err)
		}
	}
	insertConflictRow(t, db, "series", "Upload", "upload", 2020, liveLocation)
	insertConflictRow(t, db, "series", "Upload", "upload", 2020, staleLocation)

	if conflicts, err := db.DetectConflicts(); err != nil {
		t.Fatalf("DetectConflicts failed: %v", err)
	} else if len(conflicts) != 1 {
		t.Fatalf("expected initial conflict, got %d", len(conflicts))
	}

	if _, err := db.db.Exec(`DELETE FROM series WHERE canonical_path = ?`, staleLocation); err != nil {
		t.Fatalf("delete duplicate series row failed: %v", err)
	}
	if err := os.Remove(staleVideo); err != nil {
		t.Fatalf("remove stale duplicate video: %v", err)
	}

	conflicts, err := db.DetectConflicts()
	if err != nil {
		t.Fatalf("DetectConflicts failed after cleanup: %v", err)
	}
	if len(conflicts) != 0 {
		t.Fatalf("expected stale conflict to be resolved, got %d: %+v", len(conflicts), conflicts)
	}

	var resolved int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM conflicts WHERE title_normalized = 'upload' AND resolved = TRUE`).Scan(&resolved); err != nil {
		t.Fatalf("count resolved conflicts failed: %v", err)
	}
	if resolved != 1 {
		t.Fatalf("resolved stale conflicts = %d, want 1", resolved)
	}
	assertConflictResolvedAt(t, db, "upload", 2020, liveLocation)
}

func TestDetectConflicts_NoConflictsReturnsEmpty(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()

	// Single movie, single series — no conflicts (UNIQUE constraint allows these)
	insertConflictRow(t, db, "movies", "Inception", "inception", 2010, "/storage1/Inception (2010)")
	insertConflictRow(t, db, "series", "Rome", "rome", 2005, "/storage2/Rome (2005)")

	conflicts, err := db.DetectConflicts()
	if err != nil {
		t.Fatalf("DetectConflicts failed: %v", err)
	}

	if len(conflicts) != 0 {
		t.Fatalf("expected 0 conflicts, got %d: %+v", len(conflicts), conflicts)
	}
}

func TestDetectConflicts_SameTitleDifferentYearNoConflict(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()

	// Same title, different years = different media items, not a conflict
	insertConflictRow(t, db, "movies", "Dracula", "dracula", 2020, "/storage1/Dracula (2020)")
	insertConflictRow(t, db, "movies", "Dracula", "dracula", 2025, "/storage5/Dracula (2025)")

	conflicts, err := db.DetectConflicts()
	if err != nil {
		t.Fatalf("DetectConflicts failed: %v", err)
	}

	if len(conflicts) != 0 {
		t.Fatalf("expected 0 conflicts (different years), got %d: %+v", len(conflicts), conflicts)
	}
}

func TestDetectConflicts_DropsQuarantineLocations(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()

	dropUniqueConstraint(t, db, "movies")
	dropUniqueConstraint(t, db, "series")

	// Quarantine-only series: both locations quarantined -> conflict dropped entirely.
	insertConflictRow(t, db, "series", "_jellywatch_quarantine_20260607", "_jellywatch_quarantine_20260607", 0, "/storage4/TVSHOWS/_jellywatch_quarantine_20260607")
	insertConflictRow(t, db, "series", "_jellywatch_quarantine_20260607", "_jellywatch_quarantine_20260607", 0, "/storage5/TVSHOWS/_jellywatch_quarantine_20260607")

	// Mixed movie: one real + one quarantine location -> dropped (only 1 kept).
	insertConflictRow(t, db, "movies", "Silo", "silo", 2023, "/storage1/Silo (2023)")
	insertConflictRow(t, db, "movies", "Silo", "silo", 2023, "/storage1/_plex2jellyfin_quarantine_20260607/Silo (2023)")

	// Real conflict survives untouched.
	insertConflictRow(t, db, "movies", "Dracula", "dracula", 2020, writeConflictVideo(t, "Dracula.mkv"))
	insertConflictRow(t, db, "movies", "Dracula", "dracula", 2020, writeConflictVideo(t, "Dracula.mkv"))

	conflicts, err := db.DetectConflicts()
	if err != nil {
		t.Fatalf("DetectConflicts failed: %v", err)
	}
	if len(conflicts) != 1 {
		t.Fatalf("expected only the real conflict, got %d: %+v", len(conflicts), conflicts)
	}
	if conflicts[0].Title != "Dracula" || len(conflicts[0].Locations) != 2 {
		t.Fatalf("unexpected survivor: %+v", conflicts[0])
	}
}

func writeConflictVideo(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
