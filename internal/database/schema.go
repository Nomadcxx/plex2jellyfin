package database

import (
	"context"
	"database/sql"
	"fmt"
)

// Schema version for migrations
const currentSchemaVersion = 35

// SQL migration scripts
var migrations = []migration{
	{
		version: 1,
		up: []string{
			// Series table
			`CREATE TABLE series (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				
				-- Identification
				title TEXT NOT NULL,
				title_normalized TEXT NOT NULL,
				year INTEGER,
				
				-- External IDs (nullable - may not have Sonarr)
				tvdb_id INTEGER,
				imdb_id TEXT,
				sonarr_id INTEGER,
				
				-- Location
				canonical_path TEXT NOT NULL,
				library_root TEXT NOT NULL,
				
				-- Source tracking
				source TEXT NOT NULL DEFAULT 'plex2jellyfin',
				source_priority INTEGER NOT NULL DEFAULT 0,
				
				-- Stats
				episode_count INTEGER DEFAULT 0,
				last_episode_added DATETIME,
				
				-- Timestamps
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				last_synced_at DATETIME,
				
				-- Constraints
				UNIQUE(title_normalized, year)
			)`,

			// Series indexes
			`CREATE INDEX idx_series_normalized ON series(title_normalized)`,
			`CREATE INDEX idx_series_normalized_year ON series(title_normalized, year)`,
			`CREATE INDEX idx_series_tvdb ON series(tvdb_id)`,
			`CREATE INDEX idx_series_sonarr ON series(sonarr_id)`,
			`CREATE INDEX idx_series_library ON series(library_root)`,

			// Movies table
			`CREATE TABLE movies (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				
				-- Identification
				title TEXT NOT NULL,
				title_normalized TEXT NOT NULL,
				year INTEGER,
				
				-- External IDs
				tmdb_id INTEGER,
				imdb_id TEXT,
				radarr_id INTEGER,
				
				-- Location
				canonical_path TEXT NOT NULL,
				library_root TEXT NOT NULL,
				
				-- Source tracking
				source TEXT NOT NULL DEFAULT 'plex2jellyfin',
				source_priority INTEGER NOT NULL DEFAULT 0,
				
				-- Timestamps
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				last_synced_at DATETIME,
				
				-- Constraints
				UNIQUE(title_normalized, year)
			)`,

			// Movies indexes
			`CREATE INDEX idx_movies_normalized ON movies(title_normalized)`,
			`CREATE INDEX idx_movies_normalized_year ON movies(title_normalized, year)`,
			`CREATE INDEX idx_movies_tmdb ON movies(tmdb_id)`,
			`CREATE INDEX idx_movies_radarr ON movies(radarr_id)`,
			`CREATE INDEX idx_movies_library ON movies(library_root)`,

			// Aliases table
			`CREATE TABLE aliases (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				alias_normalized TEXT NOT NULL,
				media_type TEXT NOT NULL,
				media_id INTEGER NOT NULL,
				
				UNIQUE(alias_normalized, media_type)
			)`,

			`CREATE INDEX idx_aliases_lookup ON aliases(alias_normalized, media_type)`,

			// Conflicts table
			`CREATE TABLE conflicts (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				media_type TEXT NOT NULL,
				title TEXT NOT NULL,
				title_normalized TEXT NOT NULL,
				year INTEGER,
				
				-- JSON array of locations
				locations TEXT NOT NULL,
				
				-- Resolution
				resolved BOOLEAN DEFAULT FALSE,
				resolved_at DATETIME,
				resolved_path TEXT,
				
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP
			)`,

			`CREATE INDEX idx_conflicts_unresolved ON conflicts(resolved, media_type)`,

			// Sync log table
			`CREATE TABLE sync_log (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				source TEXT NOT NULL,
				started_at DATETIME NOT NULL,
				completed_at DATETIME,
				status TEXT NOT NULL,
				items_processed INTEGER DEFAULT 0,
				items_added INTEGER DEFAULT 0,
				items_updated INTEGER DEFAULT 0,
				error_message TEXT
			)`,

			`CREATE INDEX idx_sync_log_source ON sync_log(source, started_at DESC)`,

			// Schema version table
			`CREATE TABLE schema_version (
				version INTEGER PRIMARY KEY,
				applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
			)`,

			`INSERT INTO schema_version (version) VALUES (1)`,
		},
	},
	{
		version: 2,
		up: []string{
			// AI parse cache table
			`CREATE TABLE ai_parse_cache (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				
				-- Input fingerprint
				input_normalized TEXT NOT NULL,
				input_type TEXT NOT NULL,
				
				-- Parsed result
				title TEXT NOT NULL,
				year INTEGER,
				media_type TEXT NOT NULL,
				season INTEGER,
				episodes TEXT,
				absolute_episode INTEGER,
				air_date TEXT,
				confidence REAL NOT NULL,
				
				-- Metadata
				model TEXT NOT NULL,
				latency_ms INTEGER,
				
				-- Timestamps
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				last_used_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				usage_count INTEGER DEFAULT 1,
				
				-- Constraints
				UNIQUE(input_normalized, input_type, model)
			)`,

			// Cache indexes
			`CREATE INDEX idx_ai_cache_lookup ON ai_parse_cache(input_normalized, input_type)`,
			`CREATE INDEX idx_ai_cache_last_used ON ai_parse_cache(last_used_at DESC)`,
			`CREATE INDEX idx_ai_cache_model ON ai_parse_cache(model)`,

			// Update schema version
			`INSERT INTO schema_version (version) VALUES (2)`,
		},
	},
	{
		version: 3,
		up: []string{
			// Episodes table - links series to individual episode entries
			`CREATE TABLE episodes (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				series_id INTEGER NOT NULL,
				season INTEGER NOT NULL,
				episode INTEGER NOT NULL,
				title TEXT,

				-- Points to the highest quality file for this episode
				best_file_id INTEGER,

				-- Timestamps
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,

				FOREIGN KEY (series_id) REFERENCES series(id) ON DELETE CASCADE,
				UNIQUE(series_id, season, episode)
			)`,

			// Episode indexes
			`CREATE INDEX idx_episodes_series ON episodes(series_id)`,
			`CREATE INDEX idx_episodes_season ON episodes(series_id, season)`,
			`CREATE INDEX idx_episodes_best_file ON episodes(best_file_id)`,

			// Add best_file_id to movies table
			`ALTER TABLE movies ADD COLUMN best_file_id INTEGER`,

			// Update schema version
			`INSERT INTO schema_version (version) VALUES (3)`,
		},
	},
	{
		version: 4,
		up: []string{
			// Media files table - core of CONDOR system
			`CREATE TABLE media_files (
				id INTEGER PRIMARY KEY AUTOINCREMENT,

				-- File location and metadata
				path TEXT NOT NULL UNIQUE,
				size INTEGER NOT NULL,
				modified_at DATETIME,

				-- Classification
				media_type TEXT NOT NULL CHECK(media_type IN ('movie', 'episode')),
				parent_movie_id INTEGER,
				parent_series_id INTEGER,
				parent_episode_id INTEGER,

				-- Normalized identity (for duplicate detection)
				normalized_title TEXT NOT NULL,
				year INTEGER,
				season INTEGER,
				episode INTEGER,

				-- Quality metadata
				resolution TEXT,
				source_type TEXT,
				codec TEXT,
				audio_format TEXT,
				quality_score INTEGER NOT NULL DEFAULT 0,

				-- Jellyfin compliance
				is_jellyfin_compliant BOOLEAN NOT NULL DEFAULT 0,
				compliance_issues TEXT,

				-- Provenance
				source TEXT NOT NULL DEFAULT 'filesystem',
				source_priority INTEGER NOT NULL DEFAULT 50,
				library_root TEXT,

				-- Timestamps
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,

				FOREIGN KEY (parent_movie_id) REFERENCES movies(id) ON DELETE SET NULL,
				FOREIGN KEY (parent_series_id) REFERENCES series(id) ON DELETE SET NULL,
				FOREIGN KEY (parent_episode_id) REFERENCES episodes(id) ON DELETE SET NULL
			)`,

			// Media files indexes for common queries
			`CREATE INDEX idx_media_files_normalized ON media_files(normalized_title, year, season, episode)`,
			`CREATE INDEX idx_media_files_media_type ON media_files(media_type)`,
			`CREATE INDEX idx_media_files_compliance ON media_files(is_jellyfin_compliant)`,
			`CREATE INDEX idx_media_files_quality ON media_files(quality_score DESC)`,
			`CREATE INDEX idx_media_files_library ON media_files(library_root)`,
			`CREATE INDEX idx_media_files_parent_movie ON media_files(parent_movie_id)`,
			`CREATE INDEX idx_media_files_parent_series ON media_files(parent_series_id)`,
			`CREATE INDEX idx_media_files_parent_episode ON media_files(parent_episode_id)`,

			// Update schema version
			`INSERT INTO schema_version (version) VALUES (4)`,
		},
	},
	{
		version: 5,
		up: []string{
			// Consolidation plans table - generated plans awaiting execution
			`CREATE TABLE consolidation_plans (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,

				-- Status tracking
				status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending', 'executing', 'completed', 'failed', 'skipped')),

				-- Action details
				action TEXT NOT NULL CHECK(action IN ('delete', 'move', 'rename')),
				source_file_id INTEGER NOT NULL,
				source_path TEXT NOT NULL,
				target_path TEXT,

				-- Reasoning
				reason TEXT NOT NULL,
				reason_details TEXT,

				-- Execution tracking
				executed_at DATETIME,
				error_message TEXT,

				FOREIGN KEY (source_file_id) REFERENCES media_files(id) ON DELETE CASCADE
			)`,

			// Consolidation plans indexes
			`CREATE INDEX idx_consolidation_status ON consolidation_plans(status)`,
			`CREATE INDEX idx_consolidation_action ON consolidation_plans(action)`,
			`CREATE INDEX idx_consolidation_created ON consolidation_plans(created_at DESC)`,

			// Update schema version
			`INSERT INTO schema_version (version) VALUES (5)`,
		},
	},
	{
		version: 6,
		up: []string{
			// AI improvements table - stores user feedback for AI model enhancement
			`CREATE TABLE ai_improvements (
				id INTEGER PRIMARY KEY AUTOINCREMENT,

				-- Request identification
				request_id TEXT NOT NULL UNIQUE,
				filename TEXT NOT NULL,

				-- User-provided correct answer
				user_title TEXT NOT NULL,
				user_type TEXT NOT NULL CHECK(user_type IN ('movie', 'tv')),
				user_year INTEGER,

				-- Original AI result (for comparison)
				ai_title TEXT,
				ai_type TEXT CHECK(ai_type IN ('movie', 'tv')),
				ai_year INTEGER,
				ai_confidence REAL,

				-- Processing status
				status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending', 'processing', 'completed', 'failed')),
				attempts INTEGER DEFAULT 0,

				-- Error tracking
				error_message TEXT,

				-- Metadata
				model TEXT,
				original_request TEXT,

				-- Timestamps
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				completed_at DATETIME
			)`,

			// AI improvements indexes
			`CREATE INDEX idx_ai_improvements_status ON ai_improvements(status)`,
			`CREATE INDEX idx_ai_improvements_model ON ai_improvements(model)`,
			`CREATE INDEX idx_ai_improvements_created ON ai_improvements(created_at DESC)`,
			`CREATE INDEX idx_ai_improvements_confidence ON ai_improvements(ai_confidence)`,

			// Update schema version
			`INSERT INTO schema_version (version) VALUES (6)`,
		},
	},
	{
		version: 7,
		up: []string{
			`CREATE TABLE consolidation_plans_new (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,

				-- Status tracking
				status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending', 'executing', 'completed', 'failed', 'skipped')),

				-- Action details
				action TEXT NOT NULL CHECK(action IN ('delete', 'move', 'rename')),
				source_file_id INTEGER,
				source_path TEXT NOT NULL,
				target_path TEXT,

				-- Reasoning
				reason TEXT NOT NULL,
				reason_details TEXT,

				-- Execution tracking
				executed_at DATETIME,
				error_message TEXT,

				FOREIGN KEY (source_file_id) REFERENCES media_files(id) ON DELETE CASCADE
			)`,

			`INSERT INTO consolidation_plans_new 
			 (id, created_at, status, action, source_file_id, source_path, target_path, reason, reason_details, executed_at, error_message)
			 SELECT id, created_at, status, action, source_file_id, source_path, target_path, reason, reason_details, executed_at, error_message 
			 FROM consolidation_plans`,

			`DROP TABLE consolidation_plans`,

			`ALTER TABLE consolidation_plans_new RENAME TO consolidation_plans`,

			`CREATE INDEX idx_consolidation_status ON consolidation_plans(status)`,
			`CREATE INDEX idx_consolidation_action ON consolidation_plans(action)`,
			`CREATE INDEX idx_consolidation_created ON consolidation_plans(created_at DESC)`,

			`INSERT INTO schema_version (version) VALUES (7)`,
		},
	},
	{
		version: 8,
		up: []string{
			`ALTER TABLE consolidation_plans ADD COLUMN conflict_id INTEGER REFERENCES conflicts(id)`,
			`INSERT INTO schema_version (version) VALUES (8)`,
		},
	},
	{
		version: 9,
		up: []string{
			// Migration removed - plans are now stored in JSON files
			`INSERT INTO schema_version (version) VALUES (9)`,
		},
	},
	{
		version: 10,
		up: []string{
			// Add confidence tracking to media_files
			`ALTER TABLE media_files ADD COLUMN confidence REAL DEFAULT 1.0`,
			`ALTER TABLE media_files ADD COLUMN parse_method TEXT DEFAULT 'regex'`,
			`ALTER TABLE media_files ADD COLUMN needs_review BOOLEAN NOT NULL DEFAULT 0`,
			`CREATE INDEX idx_media_files_confidence ON media_files(confidence)`,
			`CREATE INDEX idx_media_files_needs_review ON media_files(needs_review)`,
			`INSERT INTO schema_version (version) VALUES (10)`,
		},
	},
	{
		version: 11,
		up: []string{
			// Add sync tracking dirty flags for Sonarr/Radarr integration
			`ALTER TABLE series ADD COLUMN sonarr_synced_at DATETIME`,
			`ALTER TABLE series ADD COLUMN sonarr_path_dirty BOOLEAN DEFAULT 0`,
			`ALTER TABLE series ADD COLUMN radarr_synced_at DATETIME`,
			`ALTER TABLE series ADD COLUMN radarr_path_dirty BOOLEAN DEFAULT 0`,
			`ALTER TABLE movies ADD COLUMN radarr_synced_at DATETIME`,
			`ALTER TABLE movies ADD COLUMN radarr_path_dirty BOOLEAN DEFAULT 0`,
			`INSERT INTO schema_version (version) VALUES (11)`,
		},
	},
	{
		version: 12,
		up: []string{
			// Track Jellyfin-confirmed items keyed by file path.
			`CREATE TABLE jellyfin_items (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				path TEXT NOT NULL UNIQUE,
				jellyfin_item_id TEXT NOT NULL,
				item_name TEXT,
				item_type TEXT,
				confirmed_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
			)`,
			`CREATE INDEX idx_jellyfin_items_item_id ON jellyfin_items(jellyfin_item_id)`,
			`INSERT INTO schema_version (version) VALUES (12)`,
		},
	},
	{
		version: 13,
		up: []string{
			`CREATE INDEX IF NOT EXISTS idx_media_files_parse_method ON media_files(parse_method)`,
			`INSERT INTO schema_version (version) VALUES (13)`,
		},
	},
	{
		version: 14,
		// Track every debounced parse/organize attempt in a single audit table.
		// Replaces ad-hoc logging by giving the auditor a queryable history of
		// each decision's parse method, target path, organize outcome, Jellyfin
		// resolution, and auto-label so drift can be detected after the fact.
		up: []string{
			`CREATE TABLE parse_decisions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    source_path TEXT NOT NULL,
    source_filename TEXT NOT NULL,
    event_at DATETIME NOT NULL,
    media_type_guessed TEXT,
    parse_method TEXT,
    parsed_title TEXT,
    parsed_year INTEGER,
    parsed_season INTEGER,
    parsed_episode INTEGER,
    parser_stripped_tokens TEXT,
    target_path TEXT,
    target_at DATETIME,
    existing_match_method TEXT,
    organize_outcome TEXT,
    organize_error TEXT,
    jellyfin_item_id TEXT,
    jellyfin_imdb_id TEXT,
    jellyfin_tmdb_id TEXT,
    jellyfin_tvdb_id TEXT,
    jellyfin_resolved_at DATETIME,
    auto_label TEXT,
    human_label_override TEXT
)`,
			`CREATE INDEX idx_pd_source_path ON parse_decisions(source_path)`,
			`CREATE INDEX idx_pd_target_path ON parse_decisions(target_path)`,
			`CREATE INDEX idx_pd_event_at ON parse_decisions(event_at)`,
			`CREATE INDEX idx_pd_auto_label ON parse_decisions(auto_label)`,
			`CREATE INDEX idx_pd_organize_outcome ON parse_decisions(organize_outcome)`,
			`INSERT INTO schema_version (version) VALUES (14)`,
		},
	},
	{
		version: 15,
		// Track when an auto_label was written so the labeling runner can
		// re-evaluate stale labels (Jellyfin renames, late provider-ID
		// resolution) and so concurrent writers can guard against overwriting
		// a fresher label.
		up: []string{
			`ALTER TABLE parse_decisions ADD COLUMN auto_label_at TIMESTAMP`,
			`CREATE INDEX idx_pd_auto_label_at ON parse_decisions(auto_label_at)`,
			`INSERT INTO schema_version (version) VALUES (15)`,
		},
	},
	{
		version: 16,
		// Promote "Jellyfin identified the metadata" to a first-class
		// signal, distinct from "Jellyfin saw the file" (jellyfin_resolved_at).
		// Empty ProviderIds means Jellyfin has the path but couldn't identify
		// it; that is a rename-pipeline failure mode worth tracking.
		up: []string{
			`ALTER TABLE parse_decisions ADD COLUMN jellyfin_identified INTEGER`,
			`ALTER TABLE parse_decisions ADD COLUMN jellyfin_first_seen_at DATETIME`,
			`UPDATE parse_decisions
			    SET jellyfin_identified = CASE
			        WHEN (jellyfin_imdb_id IS NOT NULL AND jellyfin_imdb_id != '')
			          OR (jellyfin_tmdb_id IS NOT NULL AND jellyfin_tmdb_id != '')
			          OR (jellyfin_tvdb_id IS NOT NULL AND jellyfin_tvdb_id != '')
			        THEN 1
			        WHEN jellyfin_resolved_at IS NOT NULL THEN 0
			        ELSE NULL
			    END,
			    jellyfin_first_seen_at = jellyfin_resolved_at
			  WHERE jellyfin_resolved_at IS NOT NULL`,
			`CREATE INDEX idx_pd_jellyfin_identified ON parse_decisions(jellyfin_identified)`,
			`INSERT INTO schema_version (version) VALUES (16)`,
		},
	},
	{
		version: 17,
		// Persistent housekeeping task queue. Detection cycles enqueue
		// fix tasks; a bounded worker pool drains them. dedup_key
		// prevents duplicate enqueues across cycles for the same fix.
		up: []string{
			`CREATE TABLE housekeeping_tasks (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				job_name TEXT NOT NULL,
				kind TEXT NOT NULL,
				payload TEXT NOT NULL DEFAULT '{}',
				dedup_key TEXT NOT NULL,
				priority INTEGER NOT NULL DEFAULT 100,
				status TEXT NOT NULL DEFAULT 'pending',
				attempts INTEGER NOT NULL DEFAULT 0,
				last_error TEXT,
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				started_at DATETIME,
				finished_at DATETIME,
				next_attempt_at DATETIME
			)`,
			`CREATE UNIQUE INDEX idx_hk_dedup ON housekeeping_tasks(dedup_key) WHERE status IN ('pending','running')`,
			`CREATE INDEX idx_hk_status ON housekeeping_tasks(status, priority, id)`,
			`CREATE INDEX idx_hk_kind ON housekeeping_tasks(kind, status)`,
			`INSERT INTO schema_version (version) VALUES (17)`,
		},
	},
	{
		version: 18,
		// Scheduler registry. Each row defines a cron-style recurring job
		// (HH:MM or @hourly/@continuous). Daemon ticks every minute and
		// fires due jobs; last_* fields track outcomes for the WebUI.
		up: []string{
			`CREATE TABLE scheduled_jobs (
				name TEXT PRIMARY KEY,
				schedule TEXT NOT NULL,
				enabled INTEGER NOT NULL DEFAULT 1,
				last_run_at DATETIME,
				last_duration_ms INTEGER,
				last_result TEXT,
				last_error TEXT,
				next_run_at DATETIME,
				running INTEGER NOT NULL DEFAULT 0,
				config TEXT NOT NULL DEFAULT '{}',
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
			)`,
			`INSERT INTO schema_version (version) VALUES (18)`,
		},
	},
	{
		version: 19,
		// Cache for TMDB / Jellyfin RemoteSearch lookups. Keyed by
		// normalized title; results_json holds the full match list so
		// year_mismatch verifier can decide if two folders are the same
		// film (same tmdb_id) or distinct works (different tmdb_ids).
		up: []string{
			`CREATE TABLE tmdb_lookups (
				normalized_title TEXT NOT NULL,
				media_kind       TEXT NOT NULL,
				source           TEXT NOT NULL,
				results_json     TEXT NOT NULL,
				fetched_at       DATETIME DEFAULT CURRENT_TIMESTAMP,
				PRIMARY KEY (normalized_title, media_kind)
			)`,
			`INSERT INTO schema_version (version) VALUES (19)`,
		},
	},
	{
		version: 20,
		// Re-create the housekeeping dedup unique index to also cover
		// 'flagged' status. Without this, every detect cycle re-flags
		// the same duplicate group and the operator sees N×K duplicate
		// flags growing unbounded. Also delete pre-existing duplicate
		// flagged rows (keep lowest id per dedup_key).
		up: []string{
			// Drop the existing index first so we can clean rows
			// with conflicts before re-adding it.
			`DROP INDEX IF EXISTS idx_hk_dedup`,
			// Within each dedup_key group, keep only the lowest id
			// across all non-terminal statuses. Prefer keeping a
			// flagged row over a pending one (more informative).
			`DELETE FROM housekeeping_tasks
			   WHERE status IN ('pending','running','flagged')
			     AND id NOT IN (
			       SELECT MIN(id) FROM housekeeping_tasks
			        WHERE status IN ('pending','running','flagged')
			        GROUP BY dedup_key
			     )`,
			`CREATE UNIQUE INDEX idx_hk_dedup ON housekeeping_tasks(dedup_key) WHERE status IN ('pending','running','flagged')`,
			`INSERT INTO schema_version (version) VALUES (20)`,
		},
	},
	{
		version: 21,
		// Persist metadata reconciliation/repair state for parse decisions so
		// Plex2Jellyfin can retry with bounded backoff across daemon restarts.
		up: []string{
			`ALTER TABLE parse_decisions ADD COLUMN metadata_state TEXT`,
			`ALTER TABLE parse_decisions ADD COLUMN metadata_error TEXT`,
			`ALTER TABLE parse_decisions ADD COLUMN metadata_check_count INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE parse_decisions ADD COLUMN metadata_repair_count INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE parse_decisions ADD COLUMN last_metadata_check_at DATETIME`,
			`ALTER TABLE parse_decisions ADD COLUMN next_metadata_check_at DATETIME`,
			`ALTER TABLE parse_decisions ADD COLUMN last_metadata_repair_at DATETIME`,
			`CREATE INDEX IF NOT EXISTS idx_parse_decisions_metadata_due
				ON parse_decisions(metadata_state, next_metadata_check_at, jellyfin_identified)`,
			`INSERT INTO schema_version (version) VALUES (21)`,
		},
	},
	{
		version: 22,
		up: []string{
			`CREATE TABLE IF NOT EXISTS repair_events (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				event_at DATETIME NOT NULL,
				action TEXT NOT NULL,
				safety_class TEXT NOT NULL,
				confidence REAL NOT NULL DEFAULT 0,
				source_path TEXT,
				target_path TEXT,
				outcome TEXT NOT NULL,
				error TEXT,
				llm_consulted BOOLEAN NOT NULL DEFAULT 0,
				evidence_json TEXT,
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP
			)`,
			`CREATE INDEX IF NOT EXISTS idx_repair_events_event_at ON repair_events(event_at)`,
			`CREATE INDEX IF NOT EXISTS idx_repair_events_action ON repair_events(action, outcome)`,
			`INSERT INTO schema_version (version) VALUES (22)`,
		},
	},
	{
		version: 23,
		up: []string{
			`CREATE TABLE IF NOT EXISTS deferred_ops (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				path TEXT NOT NULL,
				type TEXT NOT NULL,
				source_path TEXT NOT NULL,
				target_path TEXT,
				reason TEXT,
				deferred_at DATETIME NOT NULL,
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP
			)`,
			`CREATE INDEX IF NOT EXISTS idx_deferred_ops_path ON deferred_ops(path)`,
			`INSERT INTO schema_version (version) VALUES (23)`,
		},
	},
	{
		version: 24,
		up: []string{
			`CREATE TABLE IF NOT EXISTS jellyfin_inventory_state (
				singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
				generation INTEGER NOT NULL,
				complete INTEGER NOT NULL CHECK(complete IN (0, 1)),
				completed_at DATETIME,
				item_count INTEGER NOT NULL CHECK(item_count >= 0)
			)`,
			`INSERT INTO schema_version (version) VALUES (24)`,
		},
	},
	{
		version: 25,
		up: []string{
			`CREATE TABLE IF NOT EXISTS unknown_season_refresh_state (
				series_id TEXT PRIMARY KEY,
				series_name TEXT,
				attempt_count INTEGER NOT NULL DEFAULT 0,
				last_attempt_at DATETIME,
				next_attempt_at DATETIME,
				last_outcome TEXT,
				last_error TEXT,
				updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
			)`,
			`CREATE INDEX IF NOT EXISTS idx_unknown_season_refresh_next ON unknown_season_refresh_state(next_attempt_at)`,
			`INSERT INTO schema_version (version) VALUES (25)`,
		},
	},
	{
		version: 26,
		up: []string{
			`UPDATE parse_decisions
			    SET jellyfin_item_id = lower(replace(jellyfin_item_id, '-', ''))
			  WHERE jellyfin_item_id IS NOT NULL
			    AND ((length(jellyfin_item_id) = 32
			          AND lower(jellyfin_item_id) NOT GLOB '*[^0-9a-f]*')
			      OR (length(jellyfin_item_id) = 36
			          AND substr(jellyfin_item_id, 9, 1) = '-'
			          AND substr(jellyfin_item_id, 14, 1) = '-'
			          AND substr(jellyfin_item_id, 19, 1) = '-'
			          AND substr(jellyfin_item_id, 24, 1) = '-'
			          AND length(replace(jellyfin_item_id, '-', '')) = 32
			          AND lower(replace(jellyfin_item_id, '-', '')) NOT GLOB '*[^0-9a-f]*'))`,
			`UPDATE jellyfin_items
			    SET jellyfin_item_id = lower(replace(jellyfin_item_id, '-', ''))
			  WHERE jellyfin_item_id IS NOT NULL
			    AND ((length(jellyfin_item_id) = 32
			          AND lower(jellyfin_item_id) NOT GLOB '*[^0-9a-f]*')
			      OR (length(jellyfin_item_id) = 36
			          AND substr(jellyfin_item_id, 9, 1) = '-'
			          AND substr(jellyfin_item_id, 14, 1) = '-'
			          AND substr(jellyfin_item_id, 19, 1) = '-'
			          AND substr(jellyfin_item_id, 24, 1) = '-'
			          AND length(replace(jellyfin_item_id, '-', '')) = 32
			          AND lower(replace(jellyfin_item_id, '-', '')) NOT GLOB '*[^0-9a-f]*'))`,
			`UPDATE parse_decisions
			    SET metadata_state = 'identified',
			        metadata_error = NULL,
			        next_metadata_check_at = NULL
			  WHERE jellyfin_identified = 1
			    AND metadata_state = 'missing_provider_ids'`,
			`INSERT INTO schema_version (version) VALUES (26)`,
		},
	},
	{
		version: 27,
		up: []string{
			`ALTER TABLE parse_decisions ADD COLUMN source_size INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE parse_decisions ADD COLUMN source_modified_at DATETIME`,
			`INSERT INTO schema_version (version) VALUES (27)`,
		},
	},
	{
		version: 28,
		up: []string{
			`ALTER TABLE parse_decisions ADD COLUMN retry_destination TEXT`,
			`ALTER TABLE parse_decisions ADD COLUMN retry_required_bytes INTEGER NOT NULL DEFAULT 0`,
			`INSERT INTO schema_version (version) VALUES (28)`,
		},
	},
	{
		version: 29,
		up: []string{
			`CREATE TABLE media_file_move_reservations (
				file_id INTEGER PRIMARY KEY,
				source_path TEXT NOT NULL UNIQUE,
				target_path TEXT NOT NULL UNIQUE,
				canonical_path TEXT NOT NULL DEFAULT '',
				library_root TEXT NOT NULL DEFAULT '',
				clear_compliance INTEGER NOT NULL DEFAULT 0 CHECK(clear_compliance IN (0, 1)),
				owner_pid INTEGER NOT NULL,
				created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
			)`,
			`CREATE TRIGGER media_files_reject_reserved_target_insert
				BEFORE INSERT ON media_files
				WHEN EXISTS (
					SELECT 1 FROM media_file_move_reservations
					WHERE source_path = NEW.path OR target_path = NEW.path
				)
				BEGIN SELECT RAISE(ABORT, 'media file path reserved for move'); END`,
			`CREATE TRIGGER media_files_guard_reserved_path_update
				BEFORE UPDATE OF path ON media_files
				WHEN EXISTS (
					SELECT 1 FROM media_file_move_reservations r
					WHERE OLD.path IN (r.source_path, r.target_path)
					   OR NEW.path IN (r.source_path, r.target_path)
				)
				BEGIN SELECT RAISE(ABORT, 'media file path reserved for move'); END`,
			`CREATE TRIGGER media_files_reject_reserved_delete
				BEFORE DELETE ON media_files
				WHEN EXISTS (
					SELECT 1 FROM media_file_move_reservations
					WHERE file_id = OLD.id OR OLD.path IN (source_path, target_path)
				)
				BEGIN SELECT RAISE(ABORT, 'media file move in progress'); END`,
			`CREATE TRIGGER movies_guard_reserved_best_file_update
				BEFORE UPDATE OF best_file_id ON movies
				WHEN OLD.best_file_id IS NOT NULL
				  AND NEW.best_file_id IS NOT OLD.best_file_id
				  AND EXISTS (
					SELECT 1 FROM media_file_move_reservations WHERE file_id = OLD.best_file_id
				  )
				BEGIN SELECT RAISE(ABORT, 'media file move in progress'); END`,
			`CREATE TRIGGER episodes_guard_reserved_best_file_update
				BEFORE UPDATE OF best_file_id ON episodes
				WHEN OLD.best_file_id IS NOT NULL
				  AND NEW.best_file_id IS NOT OLD.best_file_id
				  AND EXISTS (
					SELECT 1 FROM media_file_move_reservations WHERE file_id = OLD.best_file_id
				  )
				BEGIN SELECT RAISE(ABORT, 'media file move in progress'); END`,
			`INSERT INTO schema_version (version) VALUES (29)`,
		},
	},
	{
		version: 30,
		up: []string{
			`ALTER TABLE media_file_move_reservations ADD COLUMN source_removal_pending INTEGER NOT NULL DEFAULT 0 CHECK(source_removal_pending IN (0, 1))`,
			`INSERT INTO schema_version (version) VALUES (30)`,
		},
	},
	{
		version: 31,
		up: []string{
			`ALTER TABLE media_file_move_reservations ADD COLUMN target_identity TEXT NOT NULL DEFAULT ''`,
			`INSERT INTO schema_version (version) VALUES (31)`,
		},
	},
	{
		version: 32,
		up: []string{
			`ALTER TABLE media_file_move_reservations ADD COLUMN source_identity TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE media_file_move_reservations ADD COLUMN source_quarantine_path TEXT NOT NULL DEFAULT ''`,
			`INSERT INTO schema_version (version) VALUES (32)`,
		},
	},
	{
		version: 33,
		up: []string{
			`ALTER TABLE media_file_move_reservations ADD COLUMN target_quarantine_path TEXT NOT NULL DEFAULT ''`,
			`INSERT INTO schema_version (version) VALUES (33)`,
		},
	},
	{
		version: 34,
		up: []string{
			`ALTER TABLE media_file_move_reservations ADD COLUMN replace_file_id INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE media_file_move_reservations ADD COLUMN replace_identity TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE media_file_move_reservations ADD COLUMN replace_quarantine_path TEXT NOT NULL DEFAULT ''`,
			`CREATE UNIQUE INDEX idx_media_file_move_replace_id ON media_file_move_reservations(replace_file_id) WHERE replace_file_id > 0`,
			`DROP TRIGGER movies_guard_reserved_best_file_update`,
			`CREATE TRIGGER movies_guard_reserved_best_file_update
				BEFORE UPDATE OF best_file_id ON movies
				WHEN OLD.best_file_id IS NOT NULL
				  AND NEW.best_file_id IS NOT OLD.best_file_id
				  AND EXISTS (
					SELECT 1 FROM media_file_move_reservations
					WHERE file_id = OLD.best_file_id OR replace_file_id = OLD.best_file_id
				  )
				BEGIN SELECT RAISE(ABORT, 'media file move in progress'); END`,
			`DROP TRIGGER episodes_guard_reserved_best_file_update`,
			`CREATE TRIGGER episodes_guard_reserved_best_file_update
				BEFORE UPDATE OF best_file_id ON episodes
				WHEN OLD.best_file_id IS NOT NULL
				  AND NEW.best_file_id IS NOT OLD.best_file_id
				  AND EXISTS (
					SELECT 1 FROM media_file_move_reservations
					WHERE file_id = OLD.best_file_id OR replace_file_id = OLD.best_file_id
				  )
				BEGIN SELECT RAISE(ABORT, 'media file move in progress'); END`,
			`INSERT INTO schema_version (version) VALUES (34)`,
		},
	},
	{
		version: 35,
		up: []string{
			`ALTER TABLE parse_decisions ADD COLUMN placement_reason TEXT`,
			`INSERT INTO schema_version (version) VALUES (35)`,
		},
	},
}

type migration struct {
	version int
	up      []string
}

// applyMigrations applies any pending schema migrations
func applyMigrations(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	// Take SQLite's writer lock before reading the version. Daemon and web
	// processes can open the same database during startup.
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, "ROLLBACK")

	var hasVersion bool
	err = conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'schema_version')").Scan(&hasVersion)
	if err != nil {
		return err
	}
	var currentVersion int
	if hasVersion {
		err := conn.QueryRowContext(ctx, "SELECT version FROM schema_version ORDER BY version DESC LIMIT 1").Scan(&currentVersion)
		if err != nil {
			return fmt.Errorf("read schema version: %w", err)
		}
	}

	for _, m := range migrations {
		if m.version <= currentVersion {
			continue
		}
		for _, stmt := range m.up {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("migration %d: %w", m.version, err)
			}
		}
	}

	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}
