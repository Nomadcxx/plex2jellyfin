package database

import (
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// ParseDecision records one debounced processing attempt for a media file.
type ParseDecision struct {
	ID                   int64
	SourcePath           string
	SourceFilename       string
	SourceSize           int64
	SourceModifiedAt     *time.Time
	EventAt              time.Time
	MediaTypeGuessed     string
	ParseMethod          string
	ParsedTitle          string
	ParsedYear           *int
	ParsedSeason         *int
	ParsedEpisode        *int
	ParserStrippedTokens string
	TargetPath           string
	RetryDestination     string
	RetryRequiredBytes   int64
	TargetAt             *time.Time
	ExistingMatchMethod  string
	OrganizeOutcome      string
	OrganizeError        string
	PlacementReason      string
	JellyfinItemID       string
	JellyfinImdbID       string
	JellyfinTmdbID       string
	JellyfinTvdbID       string
	JellyfinResolvedAt   *time.Time
	JellyfinIdentified   *bool
	JellyfinFirstSeenAt  *time.Time
	AutoLabel            string
	AutoLabelAt          *time.Time
	HumanLabelOverride   string
	MetadataState        string
	MetadataError        string
	MetadataCheckCount   int
	MetadataRepairCount  int
	LastMetadataCheckAt  *time.Time
	NextMetadataCheckAt  *time.Time
	LastMetadataRepairAt *time.Time
}

// ProviderIdentityMovieDuplicate is a set of distinct movie paths which
// Jellyfin identified as the same external work despite their parsed titles.
type ProviderIdentityMovieDuplicate struct {
	Provider   string
	ProviderID string
	Titles     []string
	Paths      []string
}

// FindProviderIdentityMovieDuplicates finds cross-title duplicates using
// provider identity instead of the filename-derived title/year key.
func (m *MediaDB) FindProviderIdentityMovieDuplicates() ([]ProviderIdentityMovieDuplicate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	rows, err := m.db.Query(`
		SELECT pd.parsed_title, pd.target_path,
		       COALESCE(pd.jellyfin_tmdb_id, ''), COALESCE(pd.jellyfin_imdb_id, '')
		  FROM parse_decisions pd
		  JOIN media_files mf ON mf.path = pd.target_path
		 WHERE pd.organize_outcome = 'success'
		   AND pd.media_type_guessed = 'movie'
		   AND pd.target_path IS NOT NULL AND pd.target_path != ''
		   AND (COALESCE(pd.jellyfin_tmdb_id, '') != '' OR COALESCE(pd.jellyfin_imdb_id, '') != '')`)
	if err != nil {
		return nil, fmt.Errorf("FindProviderIdentityMovieDuplicates: %w", err)
	}
	defer rows.Close()

	type identityGroup struct {
		titles map[string]struct{}
		paths  map[string]struct{}
	}
	byProvider := map[string]map[string]*identityGroup{
		"tmdb": {},
		"imdb": {},
	}
	for rows.Next() {
		var title, path, tmdbID, imdbID string
		if err := rows.Scan(&title, &path, &tmdbID, &imdbID); err != nil {
			return nil, fmt.Errorf("FindProviderIdentityMovieDuplicates scan: %w", err)
		}
		for provider, id := range map[string]string{"tmdb": strings.TrimSpace(tmdbID), "imdb": strings.TrimSpace(imdbID)} {
			if id == "" {
				continue
			}
			group := byProvider[provider][id]
			if group == nil {
				group = &identityGroup{titles: make(map[string]struct{}), paths: make(map[string]struct{})}
				byProvider[provider][id] = group
			}
			if title = strings.TrimSpace(title); title != "" {
				group.titles[title] = struct{}{}
			}
			group.paths[path] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []ProviderIdentityMovieDuplicate
	seenPaths := make(map[string]struct{})
	for _, provider := range []string{"tmdb", "imdb"} {
		ids := make([]string, 0, len(byProvider[provider]))
		for id := range byProvider[provider] {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			group := byProvider[provider][id]
			if len(group.paths) < 2 {
				continue
			}
			paths := sortedSet(group.paths)
			signature := strings.Join(paths, "\x00")
			if _, duplicateEvidence := seenPaths[signature]; duplicateEvidence {
				continue // Prefer TMDb when the same paths also share IMDb.
			}
			seenPaths[signature] = struct{}{}
			out = append(out, ProviderIdentityMovieDuplicate{
				Provider: provider, ProviderID: id,
				Titles: sortedSet(group.titles), Paths: paths,
			})
		}
	}
	return out, nil
}

func sortedSet(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for value := range set {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

// ParseUpdate carries updated parse metadata for a decision row.
type ParseUpdate struct {
	ParseMethod          string
	ParsedTitle          string
	ParsedYear           *int
	ParsedSeason         *int
	ParsedEpisode        *int
	ParserStrippedTokens string
	MediaTypeGuessed     string
}

// OrganizeUpdate carries updated organize metadata for a decision row.
type OrganizeUpdate struct {
	TargetPath          string
	RetryDestination    string
	RetryRequiredBytes  int64
	TargetAt            *time.Time
	ExistingMatchMethod string
	OrganizeOutcome     string
	OrganizeError       string
	PlacementReason     string
}

// OutcomeUpdate carries updated Jellyfin resolution metadata for a decision row.
type OutcomeUpdate struct {
	JellyfinItemID      string
	JellyfinImdbID      string
	JellyfinTmdbID      string
	JellyfinTvdbID      string
	JellyfinResolvedAt  *time.Time
	JellyfinIdentified  *bool
	JellyfinFirstSeenAt *time.Time
}

// QueryFilter specifies filter criteria for QueryDecisions.
type QueryFilter struct {
	OrganizeOutcome    string
	AutoLabel          string
	AutoLabelIsNull    bool
	ParseMethod        string
	StrippedToken      string
	SourceContains     string
	JellyfinUnresolved bool
	TargetPathNotEmpty bool
	EventAfter         *time.Time
	EventBefore        *time.Time
	Limit              int
}

// InsertDecision inserts a new ParseDecision and returns its ID.
func (m *MediaDB) InsertDecision(d ParseDecision) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	res, err := m.db.Exec(`
		INSERT INTO parse_decisions
			(source_path, source_filename, source_size, source_modified_at, event_at,
			 media_type_guessed, parse_method, parsed_title,
			 parsed_year, parsed_season, parsed_episode,
			 parser_stripped_tokens, target_path, retry_destination, retry_required_bytes, target_at,
			 existing_match_method, organize_outcome, organize_error,
			 jellyfin_item_id, jellyfin_imdb_id, jellyfin_tmdb_id, jellyfin_tvdb_id,
			 jellyfin_resolved_at, auto_label, human_label_override)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.SourcePath, d.SourceFilename, d.SourceSize, nullTimePtr(d.SourceModifiedAt), d.EventAt,
		nullStr(d.MediaTypeGuessed), nullStr(d.ParseMethod), nullStr(d.ParsedTitle),
		nullIntPtr(d.ParsedYear), nullIntPtr(d.ParsedSeason), nullIntPtr(d.ParsedEpisode),
		nullStr(d.ParserStrippedTokens), nullStr(d.TargetPath), nullStr(d.RetryDestination), d.RetryRequiredBytes, nullTimePtr(d.TargetAt),
		nullStr(d.ExistingMatchMethod), nullStr(d.OrganizeOutcome), nullStr(d.OrganizeError),
		nullStr(d.JellyfinItemID), nullStr(d.JellyfinImdbID), nullStr(d.JellyfinTmdbID), nullStr(d.JellyfinTvdbID),
		nullTimePtr(d.JellyfinResolvedAt), nullStr(d.AutoLabel), nullStr(d.HumanLabelOverride),
	)
	if err != nil {
		return 0, fmt.Errorf("InsertDecision: %w", err)
	}
	return res.LastInsertId()
}

// GetDecision returns the ParseDecision with the given ID, or nil if not found.
func (m *MediaDB) GetDecision(id int64) (*ParseDecision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	row := m.db.QueryRow(`SELECT `+decisionColumns+` FROM parse_decisions WHERE id = ?`, id)
	d, err := scanDecision(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return d, err
}

// UpdateParse updates the parse metadata columns for the given decision row.
func (m *MediaDB) UpdateParse(id int64, u ParseUpdate) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, err := m.db.Exec(`
		UPDATE parse_decisions SET
			parse_method = ?,
			parsed_title = ?,
			parsed_year = ?,
			parsed_season = ?,
			parsed_episode = ?,
			parser_stripped_tokens = ?,
			media_type_guessed = ?
		WHERE id = ?`,
		nullStr(u.ParseMethod), nullStr(u.ParsedTitle),
		nullIntPtr(u.ParsedYear), nullIntPtr(u.ParsedSeason), nullIntPtr(u.ParsedEpisode),
		nullStr(u.ParserStrippedTokens), nullStr(u.MediaTypeGuessed),
		id,
	)
	if err != nil {
		return fmt.Errorf("UpdateParse: %w", err)
	}
	return nil
}

// UpdateOrganize updates the organize metadata columns for the given decision row.
func (m *MediaDB) UpdateOrganize(id int64, u OrganizeUpdate) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, err := m.db.Exec(`
		UPDATE parse_decisions SET
			target_path = ?,
			retry_destination = ?,
			retry_required_bytes = ?,
			target_at = ?,
			existing_match_method = ?,
			organize_outcome = ?,
			organize_error = ?,
			placement_reason = ?
		WHERE id = ?`,
		nullStr(u.TargetPath), nullStr(u.RetryDestination), u.RetryRequiredBytes, nullTimePtr(u.TargetAt),
		nullStr(u.ExistingMatchMethod), nullStr(u.OrganizeOutcome), nullStr(u.OrganizeError), nullStr(u.PlacementReason),
		id,
	)
	if err != nil {
		return fmt.Errorf("UpdateOrganize: %w", err)
	}
	return nil
}

// UpdateOutcome updates the Jellyfin resolution columns for the given decision row.
func (m *MediaDB) UpdateOutcome(id int64, u OutcomeUpdate) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// First-write-wins: only resolve a row if it has not yet been
	// Jellyfin-resolved.  This prevents the sweeper and the webhook
	// handler (or two concurrent sweep windows) from overwriting each
	// other's provider IDs in a last-write-wins race.
	promote := u.JellyfinIdentified != nil && *u.JellyfinIdentified
	_, err := m.db.Exec(`
		UPDATE parse_decisions SET
			jellyfin_item_id = ?,
			jellyfin_imdb_id = ?,
			jellyfin_tmdb_id = ?,
			jellyfin_tvdb_id = ?,
			jellyfin_resolved_at = ?,
			jellyfin_identified = COALESCE(?, jellyfin_identified),
			jellyfin_first_seen_at = COALESCE(jellyfin_first_seen_at, ?),
			auto_label = NULL,
			auto_label_at = CASE WHEN ? THEN NULL ELSE auto_label_at END,
			metadata_state = CASE WHEN ? THEN 'identified' ELSE metadata_state END,
			metadata_error = CASE WHEN ? THEN NULL ELSE metadata_error END,
			next_metadata_check_at = CASE WHEN ? THEN NULL ELSE next_metadata_check_at END
		WHERE id = ? AND jellyfin_resolved_at IS NULL`,
		nullStr(u.JellyfinItemID), nullStr(u.JellyfinImdbID),
		nullStr(u.JellyfinTmdbID), nullStr(u.JellyfinTvdbID),
		nullTimePtr(u.JellyfinResolvedAt),
		nullBoolPtr(u.JellyfinIdentified),
		nullTimePtr(u.JellyfinFirstSeenAt),
		promote, promote, promote, promote,
		id,
	)
	if err != nil {
		return fmt.Errorf("UpdateOutcome: %w", err)
	}
	return nil
}

// UpgradeOutcome promotes Jellyfin resolution columns when newer evidence is
// available. Identified can only move 0→1 here; empty/negative updates never
// downgrade. Authoritative GET/sweep/removal paths own downgrades via
// MarkOutcomeUnidentified or ClearOutcome.
func (m *MediaDB) UpgradeOutcome(id int64, u OutcomeUpdate) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	promote := u.JellyfinIdentified != nil && *u.JellyfinIdentified
	_, err := m.db.Exec(`
		UPDATE parse_decisions SET
			jellyfin_item_id      = COALESCE(NULLIF(?, ''), jellyfin_item_id),
			jellyfin_imdb_id      = COALESCE(NULLIF(?, ''), jellyfin_imdb_id),
			jellyfin_tmdb_id      = COALESCE(NULLIF(?, ''), jellyfin_tmdb_id),
			jellyfin_tvdb_id      = COALESCE(NULLIF(?, ''), jellyfin_tvdb_id),
			jellyfin_resolved_at  = COALESCE(?, jellyfin_resolved_at),
			jellyfin_identified   = CASE WHEN ? THEN 1 ELSE jellyfin_identified END,
			jellyfin_first_seen_at = COALESCE(jellyfin_first_seen_at, ?),
			auto_label = CASE WHEN ? THEN NULL ELSE auto_label END,
			auto_label_at = CASE WHEN ? THEN NULL ELSE auto_label_at END,
			metadata_state = CASE WHEN ? THEN 'identified' ELSE metadata_state END,
			metadata_error = CASE WHEN ? THEN NULL ELSE metadata_error END,
			next_metadata_check_at = CASE WHEN ? THEN NULL ELSE next_metadata_check_at END
		WHERE id = ?`,
		nullStr(u.JellyfinItemID), nullStr(u.JellyfinImdbID),
		nullStr(u.JellyfinTmdbID), nullStr(u.JellyfinTvdbID),
		nullTimePtr(u.JellyfinResolvedAt),
		promote,
		nullTimePtr(u.JellyfinFirstSeenAt),
		promote, promote, promote, promote, promote,
		id,
	)
	if err != nil {
		return fmt.Errorf("UpgradeOutcome: %w", err)
	}
	return nil
}

// MarkOutcomeUnidentified is the authoritative downgrade used when a GET or
// sweep confirms the Jellyfin item still lacks provider IDs. Webhooks must
// not call this on empty update payloads.
func (m *MediaDB) MarkOutcomeUnidentified(id int64, itemID string, seenAt *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, err := m.db.Exec(`
		UPDATE parse_decisions SET
			jellyfin_item_id = COALESCE(NULLIF(?, ''), jellyfin_item_id),
			jellyfin_resolved_at = COALESCE(?, jellyfin_resolved_at),
			jellyfin_first_seen_at = COALESCE(jellyfin_first_seen_at, ?),
			jellyfin_identified = 0,
			metadata_state = CASE WHEN metadata_state = 'identified' THEN NULL ELSE metadata_state END,
			auto_label = NULL,
			auto_label_at = NULL
		WHERE id = ?`,
		nullStr(itemID), nullTimePtr(seenAt), nullTimePtr(seenAt), id)
	if err != nil {
		return fmt.Errorf("MarkOutcomeUnidentified: %w", err)
	}
	return nil
}

// ClearOutcome clears Jellyfin resolution fields when an item is removed
// from the Jellyfin library. Marks identified=0 so the row surfaces in
// "needs-review" lists. Does not touch auto_label.
func (m *MediaDB) ClearOutcome(id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, err := m.db.Exec(`
		UPDATE parse_decisions SET
			jellyfin_item_id = NULL,
			jellyfin_imdb_id = NULL,
			jellyfin_tmdb_id = NULL,
			jellyfin_tvdb_id = NULL,
			jellyfin_resolved_at = NULL,
			jellyfin_identified = 0,
			metadata_state = NULL,
			metadata_error = NULL,
			next_metadata_check_at = NULL
		WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("ClearOutcome: %w", err)
	}
	return nil
}

// ClearOutcomesByTargetPath clears Jellyfin resolution fields for every
// successful organize decision matching targetPath.
func (m *MediaDB) ClearOutcomesByTargetPath(targetPath string) error {
	targetPath = strings.TrimSpace(targetPath)
	if targetPath == "" {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	_, err := m.db.Exec(`
		UPDATE parse_decisions SET
			jellyfin_item_id = NULL,
			jellyfin_imdb_id = NULL,
			jellyfin_tmdb_id = NULL,
			jellyfin_tvdb_id = NULL,
			jellyfin_resolved_at = NULL,
			jellyfin_identified = 0,
			metadata_state = NULL,
			metadata_error = NULL,
			next_metadata_check_at = NULL
		WHERE target_path = ?
		  AND organize_outcome = 'success'`, targetPath)
	if err != nil {
		return fmt.Errorf("ClearOutcomesByTargetPath: %w", err)
	}
	return nil
}

// UpdateAutoLabel sets the auto_label column for the given decision row.
// It is idempotent under races: a write with computedAt only succeeds when no
// label exists yet OR the existing label is older than computedAt.  Callers
// without a specific timestamp can use UpdateAutoLabel which captures the
// current time.
func (m *MediaDB) UpdateAutoLabel(id int64, label string) error {
	return m.UpdateAutoLabelAt(id, label, time.Now().UTC())
}

// UpdateAutoLabelAt is the timestamp-aware variant of UpdateAutoLabel.  Pass
// the moment the caller derived the label; the write is suppressed when a
// fresher label is already present, preventing stale sweeper writes from
// overwriting a newer labeler decision.
func (m *MediaDB) UpdateAutoLabelAt(id int64, label string, computedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, err := m.db.Exec(`
		UPDATE parse_decisions
		   SET auto_label = ?, auto_label_at = ?
		 WHERE id = ?
		   AND (auto_label IS NULL OR auto_label_at IS NULL OR auto_label_at < ?)`,
		nullStr(label), computedAt, id, computedAt)
	if err != nil {
		return fmt.Errorf("UpdateAutoLabel: %w", err)
	}
	return nil
}

// ClearAutoLabel removes any existing auto_label and timestamp for the given
// decision row, forcing the labeling runner to re-derive a label on its next
// pass.
func (m *MediaDB) ClearAutoLabel(id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, err := m.db.Exec(
		`UPDATE parse_decisions SET auto_label = NULL, auto_label_at = NULL WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("ClearAutoLabel: %w", err)
	}
	return nil
}

// UpdateHumanOverride sets the human_label_override column for the given decision row.
func (m *MediaDB) UpdateHumanOverride(id int64, label string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, err := m.db.Exec(`UPDATE parse_decisions SET human_label_override = ? WHERE id = ?`, nullStr(label), id)
	if err != nil {
		return fmt.Errorf("UpdateHumanOverride: %w", err)
	}
	return nil
}

// QueryDecisions returns decision rows matching the given filter.
func (m *MediaDB) QueryDecisions(f QueryFilter) ([]*ParseDecision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var clauses []string
	var args []any

	if f.OrganizeOutcome != "" {
		clauses = append(clauses, "organize_outcome = ?")
		args = append(args, f.OrganizeOutcome)
	}
	if f.AutoLabel != "" {
		clauses = append(clauses, "auto_label = ?")
		args = append(args, f.AutoLabel)
	}
	if f.AutoLabelIsNull {
		clauses = append(clauses, "auto_label IS NULL")
	}
	if f.ParseMethod != "" {
		clauses = append(clauses, "parse_method = ?")
		args = append(args, f.ParseMethod)
	}
	if f.StrippedToken != "" {
		clauses = append(clauses, "parser_stripped_tokens LIKE ?")
		args = append(args, "%"+f.StrippedToken+"%")
	}
	if f.SourceContains != "" {
		clauses = append(clauses, "source_path LIKE ?")
		args = append(args, "%"+f.SourceContains+"%")
	}
	if f.JellyfinUnresolved {
		clauses = append(clauses, "jellyfin_resolved_at IS NULL")
	}
	if f.TargetPathNotEmpty {
		clauses = append(clauses, "target_path IS NOT NULL AND target_path != ''")
	}
	if f.EventAfter != nil {
		clauses = append(clauses, "event_at > ?")
		args = append(args, *f.EventAfter)
	}
	if f.EventBefore != nil {
		clauses = append(clauses, "event_at < ?")
		args = append(args, *f.EventBefore)
	}

	query := "SELECT " + decisionColumns + " FROM parse_decisions"
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY id DESC"
	if f.Limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", f.Limit)
	}

	rows, err := m.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("QueryDecisions: %w", err)
	}
	defer rows.Close()

	var results []*ParseDecision
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return nil, fmt.Errorf("QueryDecisions scan: %w", err)
		}
		results = append(results, d)
	}
	return results, rows.Err()
}

// GetUnresolvedDecisionByTargetPath returns the most recent successful organize
// decision for the given target path that has not yet been Jellyfin-resolved.
func (m *MediaDB) GetUnresolvedDecisionByTargetPath(targetPath string) (*ParseDecision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	row := m.db.QueryRow(`
		SELECT `+decisionColumns+`
		FROM parse_decisions
		WHERE target_path = ?
		  AND organize_outcome = 'success'
		  AND jellyfin_resolved_at IS NULL
		ORDER BY target_at DESC, event_at DESC, id DESC
		LIMIT 1`,
		targetPath,
	)
	d, err := scanDecision(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return d, err
}

// GetDecisionByTargetPath returns the most-recent successful organize
// decision for the given target_path, regardless of Jellyfin resolution
// state. Used by ItemUpdated/ItemRemoved webhook handlers which need to
// find an already-resolved row to upgrade or clear.
func (m *MediaDB) GetDecisionByTargetPath(targetPath string) (*ParseDecision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	row := m.db.QueryRow(`
		SELECT `+decisionColumns+`
		FROM parse_decisions
		WHERE target_path = ?
		  AND organize_outcome = 'success'
		ORDER BY target_at DESC, event_at DESC, id DESC
		LIMIT 1`,
		targetPath,
	)
	d, err := scanDecision(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return d, err
}

// HasRecentSuccessForSource returns true when there is a parse_decisions row
// for sourcePath with organize_outcome = 'success' and event_at within the
// given lookback window.  Used by the cleanup gate to ensure we only purge
// source directories that this daemon successfully organized — never bare
// files a user may have dropped in.
func (m *MediaDB) HasRecentSuccessForSource(sourcePath string, lookback time.Duration) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	cutoff := time.Now().UTC().Add(-lookback)
	var n int
	err := m.db.QueryRow(`
		SELECT COUNT(1)
		FROM parse_decisions
		WHERE source_path = ?
		  AND organize_outcome = 'success'
		  AND event_at >= ?`,
		sourcePath, cutoff,
	).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// QueryRecentSuccessfulMovieImports returns recent movie organize successes
// that Plex2Jellyfin can use as repair candidates. Rows must have both a source
// filename and target path so callers can reparse the original release name
// and compare it against the current library location.
func (m *MediaDB) QueryRecentSuccessfulMovieImports(lookback time.Duration, limit int) ([]*ParseDecision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if limit <= 0 {
		limit = 500
	}
	cutoff := time.Now().UTC().Add(-lookback)
	rows, err := m.db.Query(`
		SELECT `+decisionColumns+`
		FROM parse_decisions
		WHERE organize_outcome = 'success'
		  AND media_type_guessed = 'movie'
		  AND source_filename IS NOT NULL
		  AND source_filename != ''
		  AND target_path IS NOT NULL
		  AND target_path != ''
		  AND event_at >= ?
		ORDER BY event_at DESC, id DESC
		LIMIT ?`, cutoff, limit)
	if err != nil {
		return nil, fmt.Errorf("QueryRecentSuccessfulMovieImports: %w", err)
	}
	defer rows.Close()

	var out []*ParseDecision
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return nil, fmt.Errorf("QueryRecentSuccessfulMovieImports scan: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// QueryRecentSuccessfulTVImports returns recent TV organize successes that
// Plex2Jellyfin can use as repair candidates. Rows must have both a source
// filename and target path so callers can reparse the original release name
// and compare it against the current library location.
func (m *MediaDB) QueryRecentSuccessfulTVImports(lookback time.Duration, limit int) ([]*ParseDecision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if limit <= 0 {
		limit = 500
	}
	cutoff := time.Now().UTC().Add(-lookback)
	rows, err := m.db.Query(`
		SELECT `+decisionColumns+`
		FROM parse_decisions
		WHERE organize_outcome = 'success'
		  AND media_type_guessed = 'tv'
		  AND source_filename IS NOT NULL
		  AND source_filename != ''
		  AND target_path IS NOT NULL
		  AND target_path != ''
		  AND event_at >= ?
		ORDER BY event_at DESC, id DESC
		LIMIT ?`, cutoff, limit)
	if err != nil {
		return nil, fmt.Errorf("QueryRecentSuccessfulTVImports: %w", err)
	}
	defer rows.Close()

	var out []*ParseDecision
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return nil, fmt.Errorf("QueryRecentSuccessfulTVImports scan: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// scanner abstracts *sql.Row and *sql.Rows for scanDecision.
type scanner interface {
	Scan(dest ...any) error
}

const decisionColumns = `id, source_path, source_filename, event_at,
	media_type_guessed, parse_method, parsed_title,
	parsed_year, parsed_season, parsed_episode,
	parser_stripped_tokens, target_path, retry_destination, retry_required_bytes, target_at,
	existing_match_method, organize_outcome, organize_error,
	jellyfin_item_id, jellyfin_imdb_id, jellyfin_tmdb_id, jellyfin_tvdb_id,
	jellyfin_resolved_at, jellyfin_identified, jellyfin_first_seen_at,
	auto_label, auto_label_at, human_label_override,
	metadata_state, metadata_error, metadata_check_count, metadata_repair_count,
	last_metadata_check_at, next_metadata_check_at, last_metadata_repair_at,
	source_size, source_modified_at, placement_reason`

func scanDecision(s scanner) (*ParseDecision, error) {
	var d ParseDecision
	var (
		mediaTypeGuessed     sql.NullString
		parseMethod          sql.NullString
		parsedTitle          sql.NullString
		parsedYear           sql.NullInt64
		parsedSeason         sql.NullInt64
		parsedEpisode        sql.NullInt64
		parserStrippedTokens sql.NullString
		targetPath           sql.NullString
		retryDestination     sql.NullString
		retryRequiredBytes   sql.NullInt64
		targetAt             sql.NullTime
		existingMatchMethod  sql.NullString
		organizeOutcome      sql.NullString
		organizeError        sql.NullString
		jellyfinItemID       sql.NullString
		jellyfinImdbID       sql.NullString
		jellyfinTmdbID       sql.NullString
		jellyfinTvdbID       sql.NullString
		jellyfinResolvedAt   sql.NullTime
		jellyfinIdentified   sql.NullInt64
		jellyfinFirstSeenAt  sql.NullTime
		autoLabel            sql.NullString
		autoLabelAt          sql.NullTime
		humanLabelOverride   sql.NullString
		metadataState        sql.NullString
		metadataError        sql.NullString
		metadataCheckCount   sql.NullInt64
		metadataRepairCount  sql.NullInt64
		lastMetadataCheckAt  sql.NullTime
		nextMetadataCheckAt  sql.NullTime
		lastMetadataRepairAt sql.NullTime
		sourceSize           sql.NullInt64
		sourceModifiedAt     sql.NullTime
		placementReason      sql.NullString
	)

	err := s.Scan(
		&d.ID, &d.SourcePath, &d.SourceFilename, &d.EventAt,
		&mediaTypeGuessed, &parseMethod, &parsedTitle,
		&parsedYear, &parsedSeason, &parsedEpisode,
		&parserStrippedTokens, &targetPath, &retryDestination, &retryRequiredBytes, &targetAt,
		&existingMatchMethod, &organizeOutcome, &organizeError,
		&jellyfinItemID, &jellyfinImdbID, &jellyfinTmdbID, &jellyfinTvdbID,
		&jellyfinResolvedAt, &jellyfinIdentified, &jellyfinFirstSeenAt,
		&autoLabel, &autoLabelAt, &humanLabelOverride,
		&metadataState, &metadataError, &metadataCheckCount, &metadataRepairCount,
		&lastMetadataCheckAt, &nextMetadataCheckAt, &lastMetadataRepairAt,
		&sourceSize, &sourceModifiedAt, &placementReason,
	)
	if err != nil {
		return nil, err
	}

	d.MediaTypeGuessed = mediaTypeGuessed.String
	d.ParseMethod = parseMethod.String
	d.ParsedTitle = parsedTitle.String
	if parsedYear.Valid {
		v := int(parsedYear.Int64)
		d.ParsedYear = &v
	}
	if parsedSeason.Valid {
		v := int(parsedSeason.Int64)
		d.ParsedSeason = &v
	}
	if parsedEpisode.Valid {
		v := int(parsedEpisode.Int64)
		d.ParsedEpisode = &v
	}
	d.ParserStrippedTokens = parserStrippedTokens.String
	d.TargetPath = targetPath.String
	d.RetryDestination = retryDestination.String
	if retryRequiredBytes.Valid {
		d.RetryRequiredBytes = retryRequiredBytes.Int64
	}
	if targetAt.Valid {
		t := targetAt.Time
		d.TargetAt = &t
	}
	d.ExistingMatchMethod = existingMatchMethod.String
	d.OrganizeOutcome = organizeOutcome.String
	d.OrganizeError = organizeError.String
	d.PlacementReason = placementReason.String
	d.JellyfinItemID = jellyfinItemID.String
	d.JellyfinImdbID = jellyfinImdbID.String
	d.JellyfinTmdbID = jellyfinTmdbID.String
	d.JellyfinTvdbID = jellyfinTvdbID.String
	if jellyfinResolvedAt.Valid {
		t := jellyfinResolvedAt.Time
		d.JellyfinResolvedAt = &t
	}
	if jellyfinIdentified.Valid {
		v := jellyfinIdentified.Int64 != 0
		d.JellyfinIdentified = &v
	}
	if jellyfinFirstSeenAt.Valid {
		t := jellyfinFirstSeenAt.Time
		d.JellyfinFirstSeenAt = &t
	}
	d.AutoLabel = autoLabel.String
	if autoLabelAt.Valid {
		t := autoLabelAt.Time
		d.AutoLabelAt = &t
	}
	d.HumanLabelOverride = humanLabelOverride.String
	d.MetadataState = metadataState.String
	d.MetadataError = metadataError.String
	if metadataCheckCount.Valid {
		d.MetadataCheckCount = int(metadataCheckCount.Int64)
	}
	if metadataRepairCount.Valid {
		d.MetadataRepairCount = int(metadataRepairCount.Int64)
	}
	if lastMetadataCheckAt.Valid {
		t := lastMetadataCheckAt.Time
		d.LastMetadataCheckAt = &t
	}
	if nextMetadataCheckAt.Valid {
		t := nextMetadataCheckAt.Time
		d.NextMetadataCheckAt = &t
	}
	if lastMetadataRepairAt.Valid {
		t := lastMetadataRepairAt.Time
		d.LastMetadataRepairAt = &t
	}
	if sourceSize.Valid {
		d.SourceSize = sourceSize.Int64
	}
	if sourceModifiedAt.Valid {
		t := sourceModifiedAt.Time
		d.SourceModifiedAt = &t
	}

	return &d, nil
}

// ListDueMetadataChecks returns due rows for passive reconciliation or active
// repair. It includes identified rows with unresolved metadata.
func (m *MediaDB) ListDueMetadataChecks(now time.Time, limit int) ([]*ParseDecision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if limit <= 0 || limit > 1000 {
		limit = 25
	}

	rows, err := m.db.Query(`
		SELECT `+decisionColumns+`
		FROM parse_decisions
		WHERE organize_outcome = 'success'
		  AND target_path IS NOT NULL AND target_path != ''
		  AND jellyfin_resolved_at IS NOT NULL
		  AND (jellyfin_identified = 0 OR (metadata_state IS NOT NULL AND metadata_state != 'identified'))
		  AND jellyfin_item_id IS NOT NULL AND jellyfin_item_id != ''
		  AND (metadata_state IS NULL OR metadata_state != 'needs_review')
		  AND (next_metadata_check_at IS NULL OR next_metadata_check_at <= ?)
		ORDER BY COALESCE(next_metadata_check_at, target_at, event_at) ASC
		LIMIT ?`, now, limit)
	if err != nil {
		return nil, fmt.Errorf("ListDueMetadataChecks: %w", err)
	}
	defer rows.Close()

	var out []*ParseDecision
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return nil, fmt.Errorf("ListDueMetadataChecks scan: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// CountMetadataStates returns current row counts grouped by metadata_state.
func (m *MediaDB) CountMetadataStates() (map[string]int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	rows, err := m.db.Query(`
		SELECT COALESCE(metadata_state, ''), COUNT(*)
		FROM parse_decisions
		GROUP BY COALESCE(metadata_state, '')`)
	if err != nil {
		return nil, fmt.Errorf("CountMetadataStates: %w", err)
	}
	defer rows.Close()

	counts := map[string]int{}
	for rows.Next() {
		var state string
		var count int
		if err := rows.Scan(&state, &count); err != nil {
			return nil, fmt.Errorf("CountMetadataStates scan: %w", err)
		}
		counts[state] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("CountMetadataStates rows: %w", err)
	}
	return counts, nil
}

// UpdateMetadataCheckState records a passive metadata check result and
// schedules the next check time.
func (m *MediaDB) UpdateMetadataCheckState(id int64, state, errMsg string, nextCheck *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	_, err := m.db.Exec(`
		UPDATE parse_decisions SET
			metadata_state = ?,
			metadata_error = ?,
			metadata_check_count = metadata_check_count + 1,
			last_metadata_check_at = ?,
			next_metadata_check_at = ?
		WHERE id = ?`,
		nullStr(state), nullStr(errMsg), now, nullTimePtr(nextCheck), id)
	if err != nil {
		return fmt.Errorf("UpdateMetadataCheckState: %w", err)
	}
	return nil
}

// UpdateMetadataRepairState records an active repair result. metadata_repair_count
// increments only when repairedAt is non-nil, allowing failed preflight checks
// to update state without consuming a repair attempt.
func (m *MediaDB) UpdateMetadataRepairState(id int64, state, errMsg string, nextCheck *time.Time, repairedAt *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	repairIncrement := 0
	if repairedAt != nil {
		repairIncrement = 1
	}
	_, err := m.db.Exec(`
		UPDATE parse_decisions SET
			metadata_state = ?,
			metadata_error = ?,
			metadata_repair_count = metadata_repair_count + ?,
			last_metadata_check_at = ?,
			next_metadata_check_at = ?,
			last_metadata_repair_at = COALESCE(?, last_metadata_repair_at)
		WHERE id = ?`,
		nullStr(state), nullStr(errMsg), repairIncrement, now, nullTimePtr(nextCheck),
		nullTimePtr(repairedAt), id)
	if err != nil {
		return fmt.Errorf("UpdateMetadataRepairState: %w", err)
	}
	return nil
}

// QueryStaleLabeledDecisions returns rows that already have an auto_label but
// whose label was written more than olderThan ago AND that have been
// Jellyfin-resolved.  The labeling runner uses this to re-derive labels after
// a Jellyfin rename or a late provider-ID resolution would otherwise leave a
// stale PASS / DRIFT / FAIL on the row.
func (m *MediaDB) QueryStaleLabeledDecisions(olderThan time.Duration, limit int) ([]*ParseDecision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	cutoff := time.Now().UTC().Add(-olderThan)

	query := `SELECT ` + decisionColumns + `
		FROM parse_decisions
		WHERE auto_label IS NOT NULL
		  AND auto_label_at IS NOT NULL
		  AND auto_label_at < ?
		  AND jellyfin_resolved_at IS NOT NULL
		ORDER BY auto_label_at ASC`
	if limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", limit)
	}

	rows, err := m.db.Query(query, cutoff)
	if err != nil {
		return nil, fmt.Errorf("QueryStaleLabeledDecisions: %w", err)
	}
	defer rows.Close()

	var results []*ParseDecision
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return nil, fmt.Errorf("QueryStaleLabeledDecisions scan: %w", err)
		}
		results = append(results, d)
	}
	return results, rows.Err()
}

// GetMostRecentDecisionBySourcePath returns the most recent prior parse
// decision for the given source path, or nil when none exists.  The handler
// uses this to populate ExistingMatchMethod on a freshly inserted row so the
// audit can show how the same file was previously parsed.
func (m *MediaDB) GetMostRecentDecisionBySourcePath(sourcePath string) (*ParseDecision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	row := m.db.QueryRow(`
		SELECT `+decisionColumns+`
		FROM parse_decisions
		WHERE source_path = ?
		ORDER BY id DESC
		LIMIT 1`, sourcePath)
	d, err := scanDecision(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return d, err
}

// RetryableFailureRow is a source path's latest failed or skipped organize
// attempt and the bounded history needed to restore its retry class streak.
type RetryableFailureRow struct {
	SourcePath         string
	SourceSize         int64
	RetryDestination   string
	RetryRequiredBytes int64
	RecentErrors       []string
	LastError          string
	LastAt             time.Time
}

// GetRecentRetryableFailures returns paths whose latest failure-or-skip
// decision is inside lookback, with up to historyLimit trailing errors per
// path in newest-first order. The caller filters errors by retry class.
func (m *MediaDB) GetRecentRetryableFailures(lookback time.Duration, historyLimit int) ([]RetryableFailureRow, error) {
	if historyLimit <= 0 {
		return nil, fmt.Errorf("GetRecentRetryableFailures: history limit must be positive")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	cutoff := time.Now().UTC().Add(-lookback)
	rows, err := m.db.Query(`
		WITH retry_paths AS (
			SELECT p1.source_path, p1.id AS latest_id, p1.source_size, p1.retry_destination, p1.retry_required_bytes,
			       COALESCE((
			           SELECT MAX(p3.id)
			             FROM parse_decisions p3
			            WHERE p3.source_path = p1.source_path
			              AND p3.id < p1.id
			              AND (p3.organize_outcome IS NULL
			                   OR p3.organize_outcome NOT IN ('failed', 'skipped'))
			       ), 0) AS prior_nonfailure_id
			  FROM parse_decisions p1
			 WHERE p1.id = (
			       SELECT MAX(p2.id)
			         FROM parse_decisions p2
			        WHERE p2.source_path = p1.source_path
			 )
			   AND p1.event_at >= ?
			   AND p1.organize_outcome IN ('failed', 'skipped')
		), ranked_history AS (
			SELECT p.source_path, p.event_at, p.organize_error,
			       r.source_size, r.retry_destination, r.retry_required_bytes,
			       ROW_NUMBER() OVER (
			           PARTITION BY p.source_path ORDER BY p.id DESC
			       ) AS history_rank
			  FROM parse_decisions p
			  JOIN retry_paths r ON r.source_path = p.source_path
			 WHERE p.id <= r.latest_id
		   AND p.id > r.prior_nonfailure_id
		   AND p.organize_outcome IN ('failed', 'skipped')
		)
		SELECT source_path, event_at, organize_error, source_size, retry_destination, retry_required_bytes
		  FROM ranked_history
		 WHERE history_rank <= ?
		 ORDER BY source_path, history_rank`, cutoff, historyLimit)
	if err != nil {
		return nil, fmt.Errorf("GetRecentRetryableFailures: %w", err)
	}
	defer rows.Close()

	var out []RetryableFailureRow
	for rows.Next() {
		var (
			sourcePath         string
			lastAtRaw          string
			lastErr            sql.NullString
			sourceSize         sql.NullInt64
			retryDestination   sql.NullString
			retryRequiredBytes sql.NullInt64
		)
		if err := rows.Scan(&sourcePath, &lastAtRaw, &lastErr, &sourceSize, &retryDestination, &retryRequiredBytes); err != nil {
			return nil, fmt.Errorf("GetRecentRetryableFailures scan: %w", err)
		}
		if len(out) == 0 || out[len(out)-1].SourcePath != sourcePath {
			out = append(out, RetryableFailureRow{
				SourcePath:         sourcePath,
				SourceSize:         sourceSize.Int64,
				RetryDestination:   retryDestination.String,
				RetryRequiredBytes: retryRequiredBytes.Int64,
			})
			r := &out[len(out)-1]
			// Event timestamps may use either the Go driver format or SQLite's
			// default UTC format, depending on when the row was written.
			for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999 -0700 MST", "2006-01-02 15:04:05 -0700 MST", "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05"} {
				if t, perr := time.Parse(layout, lastAtRaw); perr == nil {
					r.LastAt = t
					break
				}
			}
		}
		r := &out[len(out)-1]
		r.RecentErrors = append(r.RecentErrors, lastErr.String)
		if len(r.RecentErrors) == 1 {
			r.LastError = lastErr.String
		}
	}
	return out, rows.Err()
}

// MarkDecisionQueued sets organize_outcome = 'queued' for a decision row that
// has been handed off to the AI enhancement queue, distinguishing it from
// rows that have not yet been organize-attempted (NULL) or that have failed.
func (m *MediaDB) MarkDecisionQueued(id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, err := m.db.Exec(
		`UPDATE parse_decisions SET organize_outcome = 'queued' WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("MarkDecisionQueued: %w", err)
	}
	return nil
}

// nullStr converts an empty string to sql.NullString{Valid:false}.
func nullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

// nullIntPtr converts a *int to sql.NullInt64.
func nullIntPtr(v *int) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

// nullTimePtr converts a *time.Time to sql.NullTime.
func nullTimePtr(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *t, Valid: true}
}

// nullBoolPtr converts a *bool to sql.NullInt64 (SQLite stores bools as 0/1).
func nullBoolPtr(b *bool) sql.NullInt64 {
	if b == nil {
		return sql.NullInt64{}
	}
	v := int64(0)
	if *b {
		v = 1
	}
	return sql.NullInt64{Int64: v, Valid: true}
}

// IdentificationCounts is the result returned by IdentificationStats.
type IdentificationCounts struct {
	Total           int // organize_outcome='success' AND target_path NOT NULL
	Resolved        int // jellyfin_resolved_at NOT NULL
	Identified      int // jellyfin_identified=1
	Unidentified    int // jellyfin_identified=0
	PendingNoSeen   int // resolved still NULL
	FailedAutoLabel int // auto_label='FAIL'
}

// IdentificationStats returns counts feeding the dashboard identification
// card. Restricted to rows that successfully organized to a target path,
// since unsuccessful rows are not eligible for Jellyfin identification.
func (m *MediaDB) IdentificationStats() (IdentificationCounts, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var c IdentificationCounts
	row := m.db.QueryRow(`
		SELECT
			COUNT(*) AS total,
			COALESCE(SUM(CASE WHEN jellyfin_resolved_at IS NOT NULL THEN 1 ELSE 0 END), 0) AS resolved,
			COALESCE(SUM(CASE WHEN jellyfin_identified = 1 THEN 1 ELSE 0 END), 0) AS identified,
			COALESCE(SUM(CASE WHEN jellyfin_identified = 0 THEN 1 ELSE 0 END), 0) AS unidentified,
			COALESCE(SUM(CASE WHEN jellyfin_resolved_at IS NULL THEN 1 ELSE 0 END), 0) AS pending,
			COALESCE(SUM(CASE WHEN auto_label = 'FAIL' THEN 1 ELSE 0 END), 0) AS failed
		FROM parse_decisions
		WHERE organize_outcome = 'success' AND target_path IS NOT NULL AND target_path != ''`)
	if err := row.Scan(&c.Total, &c.Resolved, &c.Identified, &c.Unidentified,
		&c.PendingNoSeen, &c.FailedAutoLabel); err != nil {
		return c, fmt.Errorf("IdentificationStats: %w", err)
	}
	return c, nil
}

// IdentificationStatusFilter selects which slice of the identification
// pipeline to enumerate via ListIdentificationItems.
type IdentificationStatusFilter string

const (
	IdentificationUnidentified IdentificationStatusFilter = "unidentified"
	IdentificationPending      IdentificationStatusFilter = "pending"
	IdentificationFailed       IdentificationStatusFilter = "failed"
	IdentificationIdentified   IdentificationStatusFilter = "identified"
)

// ListIdentificationItems returns parse_decisions rows matching the given
// identification status. Always restricted to organize_outcome='success'
// rows with a non-empty target_path; unsuccessful organizes don't surface
// in the identification dashboard.
func (m *MediaDB) ListIdentificationItems(status IdentificationStatusFilter, limit int) ([]*ParseDecision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if limit <= 0 || limit > 1000 {
		limit = 200
	}

	var where string
	switch status {
	case IdentificationUnidentified:
		where = "jellyfin_identified = 0"
	case IdentificationPending:
		where = "jellyfin_resolved_at IS NULL"
	case IdentificationFailed:
		where = "auto_label = 'FAIL'"
	case IdentificationIdentified:
		where = "jellyfin_identified = 1"
	default:
		return nil, fmt.Errorf("ListIdentificationItems: unknown status %q", status)
	}

	q := `SELECT ` + decisionColumns + ` FROM parse_decisions
	      WHERE organize_outcome = 'success'
	        AND target_path IS NOT NULL AND target_path != ''
	        AND ` + where + `
	      ORDER BY COALESCE(target_at, event_at) DESC
	      LIMIT ?`
	rows, err := m.db.Query(q, limit)
	if err != nil {
		return nil, fmt.Errorf("ListIdentificationItems: %w", err)
	}
	defer rows.Close()

	var out []*ParseDecision
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return nil, fmt.Errorf("ListIdentificationItems scan: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Used by the streaming parses-audit op to compute progress totals.
func (m *MediaDB) CountParseDecisions() (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var n int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM parse_decisions`).Scan(&n); err != nil {
		return 0, fmt.Errorf("CountParseDecisions: %w", err)
	}
	return n, nil
}

// AuditParseDecisionsPage performs a no-op pass over a slice of rows. The
// streaming audit op exists to surface progress and let cancellation work; the
// underlying audit logic lives in cmd/plex2jellyfin (CLI) and labeling/runner.go.
// This page-iterator simply scans rows so the operator sees granular progress
// while the labeler ticker runs separately. Returns the number of rows
// inspected (0 when offset is past the end).
func (m *MediaDB) AuditParseDecisionsPage(offset, limit int) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rows, err := m.db.Query(
		`SELECT id FROM parse_decisions ORDER BY id LIMIT ? OFFSET ?`,
		limit, offset)
	if err != nil {
		return 0, fmt.Errorf("AuditParseDecisionsPage: %w", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return n, err
		}
		n++
	}
	return n, rows.Err()
}

// escapeLike escapes LIKE-pattern metacharacters (%, _, \) so a path prefix
// can be used as a literal LIKE bound.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// QueryDecisionsUnderFolder returns successful parse_decisions whose target_path
// is inside the given folder (prefix match on folder + separator). Used to
// re-point every file under a folder that was renamed as a unit.
func (m *MediaDB) QueryDecisionsUnderFolder(folder string) ([]*ParseDecision, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rows, err := m.db.Query(`
		SELECT `+decisionColumns+`
		FROM parse_decisions
		WHERE target_path LIKE ? ESCAPE '\'
		  AND organize_outcome = 'success'`,
		escapeLike(folder)+string(os.PathSeparator)+"%")
	if err != nil {
		return nil, fmt.Errorf("QueryDecisionsUnderFolder: %w", err)
	}
	defer rows.Close()
	var out []*ParseDecision
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return nil, fmt.Errorf("QueryDecisionsUnderFolder scan: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
