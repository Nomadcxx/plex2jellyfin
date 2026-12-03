package database

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Nomadcxx/plex2jellyfin/internal/mounts"
	"github.com/Nomadcxx/plex2jellyfin/internal/video"
)

// isQuarantinePath reports whether a path lives under a plex2jellyfin
// quarantine folder (current or legacy jellywatch naming).
// ponytail: duplicate of the consolidate/scanner helpers — keep packages decoupled.
func isQuarantinePath(path string) bool {
	for _, part := range strings.Split(path, string(os.PathSeparator)) {
		if strings.HasPrefix(part, "_plex2jellyfin_quarantine") || strings.HasPrefix(part, "_jellywatch_quarantine") {
			return true
		}
	}
	return false
}

// Conflict represents a media item existing in multiple locations
type Conflict struct {
	ID              int64  `json:"id"`
	MediaType       string `json:"media_type"` // "movie" or "series"
	Title           string `json:"title"`
	TitleNormalized string `json:"title_normalized"`
	Year            *int   `json:"year"`

	// JSON array of paths
	Locations    []string   `json:"locations"`
	Resolved     bool       `json:"resolved"`
	ResolvedAt   *time.Time `json:"resolved_at,omitempty"`
	ResolvedPath *string    `json:"resolved_path,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
}

// GetUnresolvedConflicts returns all unresolved conflicts
func (m *MediaDB) GetUnresolvedConflicts() ([]Conflict, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.getUnresolvedConflictsLocked()
}

// getUnresolvedConflictsLocked is the internal version that assumes lock is already held
func (m *MediaDB) getUnresolvedConflictsLocked() ([]Conflict, error) {
	rows, err := m.db.Query(`
		SELECT id, media_type, title, title_normalized, year, locations, created_at
		FROM conflicts
		WHERE resolved = FALSE
		ORDER BY media_type, title_normalized
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to query conflicts: %w", err)
	}
	defer rows.Close()

	var conflicts []Conflict
	for rows.Next() {
		var c Conflict
		var locationsJSON string

		err := rows.Scan(
			&c.ID, &c.MediaType, &c.Title, &c.TitleNormalized, &c.Year,
			&locationsJSON, &c.CreatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan conflict: %w", err)
		}

		// Parse locations JSON
		if err := json.Unmarshal([]byte(locationsJSON), &c.Locations); err != nil {
			return nil, fmt.Errorf("failed to parse locations JSON: %w", err)
		}

		conflicts = append(conflicts, c)
	}

	return conflicts, rows.Err()
}

// DetectConflicts identifies shows/movies that exist in multiple locations
func (m *MediaDB) DetectConflicts() ([]Conflict, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	tvConflicts, err := m.detectConflicts("series", "series")
	if err != nil {
		return nil, fmt.Errorf("failed to detect series conflicts: %w", err)
	}

	movieConflicts, err := m.detectConflicts("movies", "movie")
	if err != nil {
		return nil, fmt.Errorf("failed to detect movie conflicts: %w", err)
	}

	conflicts := append(tvConflicts, movieConflicts...)

	for _, conflict := range conflicts {
		if err := m.upsertConflict(conflict); err != nil {
			return nil, fmt.Errorf("failed to insert conflict: %w", err)
		}
	}

	if err := m.resolveStaleConflictsLocked(); err != nil {
		return nil, fmt.Errorf("failed to resolve stale conflicts: %w", err)
	}

	return m.getUnresolvedConflictsLocked()
}

// detectConflicts finds items in the given table with multiple canonical_path values.
// tableName is "series" or "movies"; mediaType is "series" or "movie" (stored on Conflict).
func (m *MediaDB) detectConflicts(tableName, mediaType string) ([]Conflict, error) {
	rows, err := m.db.Query(`
		SELECT title, title_normalized, year,
		       json_group_array(DISTINCT canonical_path) as locations,
		       COUNT(DISTINCT canonical_path) as location_count
		FROM ` + tableName + `
		GROUP BY title_normalized, year
		HAVING location_count > 1
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to query %s conflicts: %w", mediaType, err)
	}
	defer rows.Close()

	var conflicts []Conflict
	for rows.Next() {
		var c Conflict
		var locationsJSON string
		var locationCount int

		err := rows.Scan(
			&c.Title, &c.TitleNormalized, &c.Year, &locationsJSON, &locationCount,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan %s conflict: %w", mediaType, err)
		}

		if err := json.Unmarshal([]byte(locationsJSON), &c.Locations); err != nil {
			return nil, fmt.Errorf("failed to parse locations JSON: %w", err)
		}

		live, err := liveConflictLocations(c.Locations)
		if err != nil {
			return nil, err
		}
		if len(live) < 2 {
			continue
		}
		c.Locations = live

		c.MediaType = mediaType
		c.CreatedAt = time.Now()
		conflicts = append(conflicts, c)
	}

	return conflicts, rows.Err()
}

// upsertConflict inserts or updates a conflict
func (m *MediaDB) upsertConflict(c Conflict) error {
	// Convert locations to JSON
	locationsJSON, err := json.Marshal(c.Locations)
	if err != nil {
		return fmt.Errorf("failed to marshal locations: %w", err)
	}

	var existingID int64
	err = m.db.QueryRow(`
		SELECT id FROM conflicts
		WHERE media_type = ? AND title_normalized = ? AND year IS ? AND resolved = FALSE`,
		c.MediaType, c.TitleNormalized, c.Year,
	).Scan(&existingID)
	if err == nil {
		_, err = m.db.Exec(`
			UPDATE conflicts
			   SET title = ?,
			       locations = ?,
			       resolved = FALSE,
			       resolved_at = NULL,
			       resolved_path = NULL
			 WHERE id = ?`,
			c.Title, string(locationsJSON), existingID,
		)
		return err
	}
	if err != sql.ErrNoRows {
		return err
	}

	_, err = m.db.Exec(`
		INSERT INTO conflicts (
			media_type, title, title_normalized, year, locations, created_at
		) VALUES (?, ?, ?, ?, ?, ?)`,
		c.MediaType, c.Title, c.TitleNormalized, c.Year,
		string(locationsJSON), time.Now(),
	)
	return err
}

func (m *MediaDB) resolveStaleConflictsLocked() error {
	conflicts, err := m.getUnresolvedConflictsLocked()
	if err != nil {
		return err
	}

	now := time.Now()
	for _, conflict := range conflicts {
		live, err := liveConflictLocations(conflict.Locations)
		if err != nil {
			return err
		}
		if len(live) == len(conflict.Locations) && len(live) >= 2 {
			continue
		}
		if len(live) >= 2 {
			locationsJSON, err := json.Marshal(live)
			if err != nil {
				return err
			}
			if _, err := m.db.Exec(`UPDATE conflicts SET locations = ? WHERE id = ? AND resolved = FALSE`, string(locationsJSON), conflict.ID); err != nil {
				return err
			}
			continue
		}

		var resolvedPath *string
		if len(live) == 1 {
			resolvedPath = &live[0]
		}
		_, err = m.db.Exec(`
			UPDATE conflicts SET
				resolved = TRUE,
				resolved_at = ?,
				resolved_path = ?
			WHERE id = ? AND resolved = FALSE
		`, now, resolvedPath, conflict.ID)
		if err != nil {
			return err
		}
	}
	return nil
}

func liveConflictLocations(locations []string) ([]string, error) {
	var live []string
	for _, location := range locations {
		found, err := conflictLocationHasLiveVideo(location)
		if err != nil {
			return nil, fmt.Errorf("check conflict location %s: %w", location, err)
		}
		if found {
			live = append(live, location)
		}
	}
	return live, nil
}

func conflictLocationHasLiveVideo(location string) (bool, error) {
	if location == "" || isQuarantinePath(location) {
		return false, nil
	}
	if err := mounts.Check(location); err != nil {
		return false, err
	}
	info, err := os.Stat(location)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return info.Mode().IsRegular() && info.Size() > 0 && video.IsVideo(location) && !video.IsSampleVideo(location), nil
	}

	root, err := filepath.EvalSymlinks(location)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if isQuarantinePath(root) {
		return false, nil
	}
	if err := mounts.Check(root); err != nil {
		return false, err
	}
	found := false
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if errors.Is(walkErr, fs.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if isQuarantinePath(path) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() || !video.IsVideo(path) || video.IsSampleVideo(path) {
			return nil
		}
		relativePath, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if video.IsSampleVideo(filepath.Join(location, relativePath)) {
			return nil
		}
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() && info.Size() > 0 {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found, err
}

// RecordConflict records a conflict when the same media is found in multiple locations.
// This is called from UpsertSeries/UpsertMovie when a duplicate is detected.
// IMPORTANT: Caller must already hold the mutex lock.
func (m *MediaDB) recordConflictLocked(mediaType, title string, year int, existingPath, newPath string) error {
	titleNormalized := NormalizeTitle(title)

	// Check if we already have an unresolved conflict for this media
	var existingID int64
	var existingLocationsJSON string
	err := m.db.QueryRow(`
		SELECT id, locations FROM conflicts
		WHERE media_type = ? AND title_normalized = ? AND year = ? AND resolved = FALSE`,
		mediaType, titleNormalized, year,
	).Scan(&existingID, &existingLocationsJSON)

	if err == sql.ErrNoRows {
		// No existing conflict - create new one with both locations
		locations := []string{existingPath, newPath}
		locationsJSON, err := json.Marshal(locations)
		if err != nil {
			return fmt.Errorf("failed to marshal locations: %w", err)
		}

		_, err = m.db.Exec(`
			INSERT INTO conflicts (media_type, title, title_normalized, year, locations, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`,
			mediaType, title, titleNormalized, year, string(locationsJSON), time.Now(),
		)
		return err
	}

	if err != nil {
		return fmt.Errorf("failed to check existing conflict: %w", err)
	}

	// Existing conflict found - add new location if not already present
	var locations []string
	if err := json.Unmarshal([]byte(existingLocationsJSON), &locations); err != nil {
		return fmt.Errorf("failed to parse existing locations: %w", err)
	}

	// Check if newPath is already in locations
	for _, loc := range locations {
		if loc == newPath {
			return nil // Already recorded
		}
	}

	// Add new location
	locations = append(locations, newPath)
	locationsJSON, err := json.Marshal(locations)
	if err != nil {
		return fmt.Errorf("failed to marshal updated locations: %w", err)
	}

	_, err = m.db.Exec(`UPDATE conflicts SET locations = ? WHERE id = ?`,
		string(locationsJSON), existingID)
	return err
}

// ResolveConflict marks a conflict as resolved
func (m *MediaDB) ResolveConflict(conflictID int64, resolvedPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	_, err := m.db.Exec(`
		UPDATE conflicts SET
			resolved = TRUE,
			resolved_at = ?,
			resolved_path = ?
		WHERE id = ? AND resolved = FALSE
	`, now, resolvedPath, conflictID)

	return err
}

// GetConflict returns a specific conflict by ID
func (m *MediaDB) GetConflict(conflictID int64) (*Conflict, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var c Conflict
	var locationsJSON string
	var resolvedAt sql.NullTime
	var resolvedPath sql.NullString

	query := `
		SELECT id, media_type, title, title_normalized, year,
		       locations, resolved, resolved_at, resolved_path, created_at
		FROM conflicts
		WHERE id = ?
	`

	err := m.db.QueryRow(query, conflictID).Scan(
		&c.ID, &c.MediaType, &c.Title, &c.TitleNormalized, &c.Year,
		&locationsJSON, &c.Resolved, &resolvedAt, &resolvedPath, &c.CreatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, nil // Conflict not found
	}
	if err != nil {
		return nil, fmt.Errorf("failed to scan conflict: %w", err)
	}

	// Parse locations JSON
	if err := json.Unmarshal([]byte(locationsJSON), &c.Locations); err != nil {
		return nil, fmt.Errorf("failed to parse locations JSON: %w", err)
	}

	// Set nullable fields
	if resolvedAt.Valid {
		c.ResolvedAt = &resolvedAt.Time
	}
	if resolvedPath.Valid {
		c.ResolvedPath = &resolvedPath.String
	}

	return &c, nil
}
