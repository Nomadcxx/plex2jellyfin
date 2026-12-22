package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Nomadcxx/plex2jellyfin/internal/activity"
	"github.com/Nomadcxx/plex2jellyfin/internal/ai"
	"github.com/Nomadcxx/plex2jellyfin/internal/config"
	"github.com/Nomadcxx/plex2jellyfin/internal/database"
	"github.com/Nomadcxx/plex2jellyfin/internal/jellyfin"
	"github.com/Nomadcxx/plex2jellyfin/internal/library"
	"github.com/Nomadcxx/plex2jellyfin/internal/logging"
	"github.com/Nomadcxx/plex2jellyfin/internal/naming"
	"github.com/Nomadcxx/plex2jellyfin/internal/notify"
	"github.com/Nomadcxx/plex2jellyfin/internal/nzbduck"
	"github.com/Nomadcxx/plex2jellyfin/internal/organizer"
	"github.com/Nomadcxx/plex2jellyfin/internal/radarr"
	"github.com/Nomadcxx/plex2jellyfin/internal/sonarr"
	syncsvc "github.com/Nomadcxx/plex2jellyfin/internal/sync"
	"github.com/Nomadcxx/plex2jellyfin/internal/transfer"
	"github.com/Nomadcxx/plex2jellyfin/internal/video"
	"github.com/Nomadcxx/plex2jellyfin/internal/watcher"
)

type MediaHandler struct {
	tvOrganizer      *organizer.Organizer // NEW: TV-specific organizer
	movieOrganizer   *organizer.Organizer // NEW: Movie-specific organizer
	movieSelector    *library.Selector
	placement        *library.PlacementSource
	notifyManager    *notify.Manager
	tvLibraries      []string
	movieLibs        []string
	sourcePolicy     *sourcePolicy
	debounceTime     time.Duration
	pending          map[string]*time.Timer
	processing       map[string]struct{}
	transientRetries map[string]int
	transientWarned  map[string]bool
	seasonPackActive map[string]struct{}
	seasonPackDone   map[string]time.Time
	mu               sync.Mutex
	parseDecisionMu  sync.Mutex       // serializes webhook + processFile writes to parse_decisions
	pendingGen       map[string]int64 // generation counter to invalidate stale timer callbacks
	shutdownWg       sync.WaitGroup
	timerWg          sync.WaitGroup
	shuttingDown     bool
	ctx              context.Context
	cancel           context.CancelFunc
	dryRun           bool
	stats            *Stats
	logger           *logging.Logger
	sonarrClient     *sonarr.Client
	nzbduck          *nzbduck.Client
	db               *database.MediaDB
	activityLogger   *activity.Logger
	playbackLocks    *jellyfin.PlaybackLockManager
	deferredQueue    *jellyfin.DeferredQueue
	pathTranslator   *jellyfin.PathTranslator
	pendingAI        map[string]*PendingItem
	pendingAICap     int
	aiMatcher        *ai.Matcher
	aiCache          *ai.Cache
	aiCircuit        *ai.CircuitBreaker
	aiConfig         config.AIConfig
	aiRateLimiter    *AIRateLimiter
	enhanceLogger    *EnhanceLogger
	aiEnabled        bool
	// loggedErrors dedupes repeat ERROR emissions for the same (path, error)
	// pair across retry scans within a process lifetime. Cleared only on
	// restart — intentional: first retry after daemon restart re-logs once.
	loggedErrors map[string]struct{}
	// lastAIPermanentKey dedupes the AI-fallback WARN when the same permanent
	// error (e.g. Ollama 403 subscription) repeats. First occurrence logs
	// WARN; subsequent identical errors log at INFO until the key changes.
	lastAIPermanentKey string
	// aiBudgetWarned tracks whether an 80%-budget warning has already been
	// emitted for the current hour/day window. Reset when the window rolls.
	aiBudgetWarnedHour bool
	aiBudgetWarnedDay  bool
	// targetHealthState remembers the last known healthy/unhealthy state per
	// target library so we only log on transitions, not every check.
	targetHealthState map[string]bool
	// retryCache suppresses unchanged parse failures and low-space retries.
	retryCache *NegativeCache
	// ponytail: test-only seam for mid-pass inventory invalidation
	verificationMidPass func()
}

type PendingItem struct {
	Path            string
	Filename        string
	TVInfo          *naming.TVShowInfo
	MovieInfo       *naming.MovieInfo
	MediaType       string
	Confidence      float64
	QueuedAt        time.Time
	TargetLib       string
	AttemptCount    int
	LastAttemptAt   time.Time
	Blacklisted     bool
	ParseDecisionID int64
}

const (
	maxAIRetryAttempts             = 10
	negativeCacheHydrationLookback = 30 * 24 * time.Hour
	sampleVideoSkipReason          = "sample video; intentionally skipped"
	sabTempHashSkipReason          = "obfuscated SAB temp-hash filename; waiting for SAB rename"
	sabStaleHashSkipReason         = "stale obfuscated SAB hash; named video sibling exists"
)

// aiRetryBackoff returns the backoff duration for a given attempt count.
// Schedule: 30s, 60s, 2m, 5m, 15m, 30m, then 30m for all subsequent.
func aiRetryBackoff(attempt int) time.Duration {
	if attempt <= 0 {
		return aiRetryBackoffSteps[0]
	}
	if attempt > len(aiRetryBackoffSteps) {
		return aiRetryBackoffSteps[len(aiRetryBackoffSteps)-1]
	}
	return aiRetryBackoffSteps[attempt-1]
}

var transientRetryDelay = 2 * time.Second
var seasonPackEventSuppressWindow = 30 * time.Minute
var aiRetryBackoffSteps = []time.Duration{
	30 * time.Second,
	60 * time.Second,
	2 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
}

type Stats struct {
	mu               sync.RWMutex
	MoviesProcessed  int64
	TVProcessed      int64
	BytesTransferred int64
	Errors           int64
	LastProcessed    time.Time
	StartTime        time.Time
}

func NewStats() *Stats {
	return &Stats{
		StartTime: time.Now(),
	}
}

func (s *Stats) RecordMovie(bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.MoviesProcessed++
	s.BytesTransferred += bytes
	s.LastProcessed = time.Now()
}

func (s *Stats) RecordTV(bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.TVProcessed++
	s.BytesTransferred += bytes
	s.LastProcessed = time.Now()
}

func (s *Stats) RecordError() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Errors++
}

func (s *Stats) Snapshot() StatsSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return StatsSnapshot{
		MoviesProcessed:  s.MoviesProcessed,
		TVProcessed:      s.TVProcessed,
		BytesTransferred: s.BytesTransferred,
		Errors:           s.Errors,
		LastProcessed:    s.LastProcessed,
		Uptime:           time.Since(s.StartTime),
	}
}

type StatsSnapshot struct {
	MoviesProcessed  int64
	TVProcessed      int64
	BytesTransferred int64
	Errors           int64
	LastProcessed    time.Time
	Uptime           time.Duration
}

type MediaHandlerConfig struct {
	TVLibraries     []string
	MovieLibs       []string
	Watch           config.WatchConfig
	DeleteSource    bool
	TVWatchPaths    []string // Deprecated: use Watch.TV.
	MovieWatchPaths []string // Deprecated: use Watch.Movies.
	DebounceTime    time.Duration
	DryRun          bool
	Timeout         time.Duration
	Backend         transfer.Backend
	NotifyManager   *notify.Manager
	Logger          *logging.Logger
	TargetUID       int
	TargetGID       int
	FileMode        os.FileMode
	DirMode         os.FileMode
	SonarrClient    *sonarr.Client
	RadarrClient    *radarr.Client
	JellyfinClient  *jellyfin.Client
	PluginClient    *jellyfin.PluginClient
	PlaybackSafety  bool
	Database        *database.MediaDB
	ConfigDir       string
	PlaybackLocks   *jellyfin.PlaybackLockManager
	DeferredQueue   *jellyfin.DeferredQueue
	PathTranslator  *jellyfin.PathTranslator
	AIEnabled       bool
	AIMatcher       *ai.Matcher
	AIConfig        config.AIConfig
	// TransferConcurrencyPerVolume caps simultaneous transfers landing on
	// the same destination mount point. Heavy parallel rsync to one disk
	// causes I/O contention that triggers false-positive disk-health
	// failures and long no-progress timeouts. <=0 disables the cap.
	// Default (when zero) is 2.
	TransferConcurrencyPerVolume int
	// PathIndexer indexes organized destinations into media_files (ScanPath).
	PathIndexer organizer.PathIndexer
	// SyncService queues dirty movie/series path syncs to *arr managers.
	SyncService *syncsvc.SyncService
	// Placement holds the drive placement settings shared by every selector.
	// nil means the defaults.
	Placement *library.PlacementSource
	// NZBduck, when set, hears what happened to each download so the reason
	// shows in that job's NZBduck history.
	NZBduck *nzbduck.Client
}

func NewMediaHandler(cfg MediaHandlerConfig) (*MediaHandler, error) {
	if cfg.DebounceTime == 0 {
		cfg.DebounceTime = 10 * time.Second
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = logging.Nop()
	}
	legacyWatch := len(cfg.Watch.AllPaths()) == 0 && (len(cfg.TVWatchPaths) > 0 || len(cfg.MovieWatchPaths) > 0)
	watch := cfg.Watch
	if len(watch.TV) == 0 {
		watch.TV = cfg.TVWatchPaths
	}
	if len(watch.Movies) == 0 {
		watch.Movies = cfg.MovieWatchPaths
	}
	deleteSource := cfg.DeleteSource
	if legacyWatch {
		deleteSource = true
	}
	sourcePolicy := newSourcePolicy(watch, deleteSource)

	var activityLogger *activity.Logger
	if cfg.ConfigDir != "" {
		var err error
		activityLogger, err = activity.NewLogger(cfg.ConfigDir)
		if err != nil {
			cfg.Logger.Warn("handler", "Failed to create activity logger", logging.F("error", err.Error()))
		} else {
			cfg.Logger.Info("handler", "Activity logger initialized", logging.F("log_dir", activityLogger.GetLogDir()))
		}
	}

	var enhanceLog *EnhanceLogger
	var rateLimiter *AIRateLimiter
	var aiCircuit *ai.CircuitBreaker
	if cfg.AIEnabled && cfg.ConfigDir != "" {
		enhanceLog = NewEnhanceLogger(cfg.ConfigDir)
		rateLimiter = NewAIRateLimiter(cfg.AIConfig.HourlyLimit, cfg.AIConfig.DailyLimit)
	}
	if cfg.AIEnabled {
		cbCfg := cfg.AIConfig.CircuitBreaker
		defaultCB := config.DefaultAIConfig().CircuitBreaker
		if cbCfg.FailureThreshold <= 0 {
			cbCfg.FailureThreshold = defaultCB.FailureThreshold
		}
		if cbCfg.FailureWindowSeconds <= 0 {
			cbCfg.FailureWindowSeconds = defaultCB.FailureWindowSeconds
		}
		if cbCfg.CooldownSeconds <= 0 {
			cbCfg.CooldownSeconds = defaultCB.CooldownSeconds
		}
		aiCircuit = ai.NewCircuitBreaker(
			cbCfg.FailureThreshold,
			time.Duration(cbCfg.FailureWindowSeconds)*time.Second,
			time.Duration(cbCfg.CooldownSeconds)*time.Second,
		)
	}

	// Wire an AI cache into the daemon path so duplicate filenames during
	// bulk imports don't each cost an Ollama round-trip. Previously only
	// the scanner's AIHelper used the cache; daemon events always hit
	// upstream.
	var aiCache *ai.Cache
	if cfg.AIEnabled && cfg.AIConfig.CacheEnabled && cfg.Database != nil {
		aiCache = ai.NewCache(cfg.Database.DB())
	}

	// Build a shared per-volume concurrency limiter so both organizers
	// coordinate against one budget per destination disk.
	volumeCap := cfg.TransferConcurrencyPerVolume
	if volumeCap == 0 {
		volumeCap = 2
	}
	volumeLimiter := transfer.NewVolumeLimiter(volumeCap)

	wrapTransferer := func() (transfer.Transferer, error) {
		base, err := transfer.New(cfg.Backend)
		if err != nil {
			return nil, err
		}
		return transfer.NewVolumeLimitedTransferer(base, volumeLimiter), nil
	}

	tvTransferer, err := wrapTransferer()
	if err != nil {
		return nil, fmt.Errorf("failed to build TV transferer: %w", err)
	}
	movieTransferer, err := wrapTransferer()
	if err != nil {
		return nil, fmt.Errorf("failed to build Movie transferer: %w", err)
	}

	// Create TV-specific organizer
	tvOrgOpts := []func(*organizer.Organizer){
		organizer.WithDryRun(cfg.DryRun),
		organizer.WithTimeout(cfg.Timeout),
		organizer.WithTransferer(tvTransferer),
		organizer.WithDatabase(cfg.Database),
		organizer.WithPlaybackLockManager(cfg.PlaybackLocks),
		organizer.WithDeferredQueue(cfg.DeferredQueue),
		organizer.WithTransferModeResolver(sourcePolicy.Resolve),
		organizer.WithPlacement(cfg.Placement),
	}
	if cfg.SonarrClient != nil {
		tvOrgOpts = append(tvOrgOpts, organizer.WithSonarrClient(cfg.SonarrClient))
	}
	if cfg.JellyfinClient != nil {
		tvOrgOpts = append(tvOrgOpts, organizer.WithJellyfinClient(cfg.JellyfinClient, cfg.PlaybackSafety))
	}
	if cfg.PluginClient != nil {
		tvOrgOpts = append(tvOrgOpts, organizer.WithPluginClient(cfg.PluginClient, true))
	}
	if cfg.TargetUID >= 0 || cfg.TargetGID >= 0 || cfg.FileMode != 0 || cfg.DirMode != 0 {
		tvOrgOpts = append(tvOrgOpts, organizer.WithPermissions(cfg.TargetUID, cfg.TargetGID, cfg.FileMode, cfg.DirMode))
	}
	if cfg.PathIndexer != nil {
		tvOrgOpts = append(tvOrgOpts, organizer.WithPathIndexer(cfg.PathIndexer))
	}
	if cfg.SyncService != nil {
		tvOrgOpts = append(tvOrgOpts, organizer.WithSyncService(cfg.SyncService))
	}
	tvOrganizer, err := organizer.NewOrganizer(cfg.TVLibraries, tvOrgOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create TV organizer: %w", err)
	}

	// Create Movie-specific organizer
	movieOrgOpts := []func(*organizer.Organizer){
		organizer.WithDryRun(cfg.DryRun),
		organizer.WithTimeout(cfg.Timeout),
		organizer.WithTransferer(movieTransferer),
		organizer.WithDatabase(cfg.Database),
		organizer.WithPlacement(cfg.Placement),
		organizer.WithPlaybackLockManager(cfg.PlaybackLocks),
		organizer.WithDeferredQueue(cfg.DeferredQueue),
		organizer.WithTransferModeResolver(sourcePolicy.Resolve),
	}
	if cfg.RadarrClient != nil {
		movieOrgOpts = append(movieOrgOpts, organizer.WithRadarrClient(cfg.RadarrClient))
	}
	if cfg.JellyfinClient != nil {
		movieOrgOpts = append(movieOrgOpts, organizer.WithJellyfinClient(cfg.JellyfinClient, cfg.PlaybackSafety))
	}
	if cfg.PluginClient != nil {
		movieOrgOpts = append(movieOrgOpts, organizer.WithPluginClient(cfg.PluginClient, true))
	}
	if cfg.TargetUID >= 0 || cfg.TargetGID >= 0 || cfg.FileMode != 0 || cfg.DirMode != 0 {
		movieOrgOpts = append(movieOrgOpts, organizer.WithPermissions(cfg.TargetUID, cfg.TargetGID, cfg.FileMode, cfg.DirMode))
	}
	if cfg.PathIndexer != nil {
		movieOrgOpts = append(movieOrgOpts, organizer.WithPathIndexer(cfg.PathIndexer))
	}
	if cfg.SyncService != nil {
		movieOrgOpts = append(movieOrgOpts, organizer.WithSyncService(cfg.SyncService))
	}
	movieOrganizer, err := organizer.NewOrganizer(cfg.MovieLibs, movieOrgOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create Movie organizer: %w", err)
	}

	handler := &MediaHandler{
		tvOrganizer:       tvOrganizer,
		movieOrganizer:    movieOrganizer,
		movieSelector:     library.NewSelectorWithConfig(library.SelectorConfig{Libraries: cfg.MovieLibs, RadarrClient: cfg.RadarrClient, DB: cfg.Database, Placement: cfg.Placement}),
		placement:         cfg.Placement,
		notifyManager:     cfg.NotifyManager,
		tvLibraries:       cfg.TVLibraries,
		movieLibs:         cfg.MovieLibs,
		sourcePolicy:      sourcePolicy,
		debounceTime:      cfg.DebounceTime,
		pending:           make(map[string]*time.Timer),
		processing:        make(map[string]struct{}),
		pendingGen:        make(map[string]int64),
		transientRetries:  make(map[string]int),
		transientWarned:   make(map[string]bool),
		seasonPackActive:  make(map[string]struct{}),
		seasonPackDone:    make(map[string]time.Time),
		dryRun:            cfg.DryRun,
		stats:             NewStats(),
		logger:            cfg.Logger,
		sonarrClient:      cfg.SonarrClient,
		nzbduck:           cfg.NZBduck,
		db:                cfg.Database,
		activityLogger:    activityLogger,
		playbackLocks:     cfg.PlaybackLocks,
		deferredQueue:     cfg.DeferredQueue,
		pathTranslator:    cfg.PathTranslator,
		pendingAI:         make(map[string]*PendingItem),
		pendingAICap:      100,
		aiMatcher:         cfg.AIMatcher,
		aiCache:           aiCache,
		aiCircuit:         aiCircuit,
		aiConfig:          cfg.AIConfig,
		aiRateLimiter:     rateLimiter,
		enhanceLogger:     enhanceLog,
		aiEnabled:         cfg.AIEnabled,
		loggedErrors:      make(map[string]struct{}),
		targetHealthState: make(map[string]bool),
		retryCache:        NewNegativeCache(),
	}
	handler.ctx, handler.cancel = context.WithCancel(context.Background())
	hydrateNegativeCacheFromDB(handler.retryCache, cfg.Database, cfg.Logger)
	return handler, nil
}

// hydrateNegativeCacheFromDB restores parse and low-space backoff from prior
// parse_decisions rows so daemon restarts do not reset retry timing.
func hydrateNegativeCacheFromDB(cache *NegativeCache, db *database.MediaDB, logger *logging.Logger) {
	if cache == nil || db == nil {
		return
	}
	rows, err := db.GetRecentRetryableFailures(negativeCacheHydrationLookback, maxRetryBackoffFailures)
	if err != nil {
		if logger != nil {
			logger.Warn("handler", "failed to hydrate negative cache", logging.F("error", err.Error()))
		}
		return
	}
	hydrated := 0
	for _, r := range rows {
		failures := retryFailureStreak(r.RecentErrors)
		if failures == 0 {
			continue
		}
		requiredBytes := r.RetryRequiredBytes
		if requiredBytes <= 0 {
			requiredBytes = r.SourceSize
		}
		cache.HydrateResourceFailure(retryCacheKey(r.SourcePath), r.LastError, r.LastAt, failures, r.RetryDestination, requiredBytes)
		hydrated++
	}
	if logger != nil && hydrated > 0 {
		logger.Info("handler", "Hydrated negative cache from prior failures",
			logging.F("entries", hydrated))
	}
}

func retryDestinationPath(failure error, result *organizer.OrganizationResult, fallback string) string {
	var capacityErr *library.InsufficientSpaceError
	if errors.As(failure, &capacityErr) && capacityErr.Path != "" {
		return capacityErr.Path
	}
	if result != nil && result.TargetPath != "" {
		return filepath.Dir(result.TargetPath)
	}
	return fallback
}

func (h *MediaHandler) recordRetryFailure(path string, result *organizer.OrganizationResult, fallbackDestination string, requiredBytes int64, failure error) {
	if failure == nil || !IsFailureWorthBackoff(failure.Error()) {
		return
	}
	errMsg := failure.Error()
	if IsRetryableResourceFailure(errMsg) {
		fallbackDestination = retryDestinationPath(failure, result, fallbackDestination)
		var capacityErr *library.InsufficientSpaceError
		if errors.As(failure, &capacityErr) && capacityErr.RequiredBytes > 0 {
			requiredBytes = capacityErr.RequiredBytes
		}
		h.retryCache.RecordResourceFailure(path, fallbackDestination, requiredBytes, errMsg)
		return
	}
	h.retryCache.Record(path, errMsg)
}

// RetryCache returns deferred parse and resource failures to the IPC layer.
func (h *MediaHandler) RetryCache() *NegativeCache {
	return h.retryCache
}

// ShouldSuppressRetry reports whether the daemon already has a live retry
// backoff or a stable organize result for this unchanged source.
func (h *MediaHandler) ShouldSuppressRetry(path string) bool {
	if h == nil {
		return false
	}
	path = filepath.Clean(path)
	if deferred, _, _ := h.retryDeferred(path); deferred {
		return true
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	_, unchanged := h.shouldSkipUnchangedSource(path, info)
	return unchanged
}

func (h *MediaHandler) retryDeferred(path string) (bool, time.Duration, string) {
	return h.retryCache.isDeferred(retryCacheKey(path), func(destination string, source os.FileInfo) bool {
		if h.db == nil || h.movieSelector == nil {
			return false
		}
		prior, err := h.db.GetMostRecentDecisionBySourcePath(path)
		if err != nil || prior == nil || prior.MediaTypeGuessed != "movie" || prior.ParsedTitle == "" ||
			prior.ParsedYear == nil || *prior.ParsedYear <= 0 || filepath.Clean(prior.RetryDestination) != filepath.Clean(destination) ||
			prior.SourceModifiedAt == nil || !prior.SourceModifiedAt.Equal(source.ModTime()) || prior.SourceSize != source.Size() {
			return false
		}
		return h.movieSelector.CanonicalMovieLibraryChanged(prior.ParsedTitle, *prior.ParsedYear, destination)
	})
}

func (h *MediaHandler) allWatchPaths() []string {
	return h.sourcePolicy.AllPaths()
}

func (h *MediaHandler) ReplaceSourcePolicy(watch config.WatchConfig, deleteSource bool) {
	h.sourcePolicy.Update(watch, deleteSource)
}

func (h *MediaHandler) HandleFileEvent(event watcher.FileEvent) error {
	if event.Type == watcher.EventDelete {
		return nil
	}

	normalizedPath, reason, action := normalizeEventPath(event.Path, h.allWatchPaths())
	if action == ingestReject {
		h.logger.Warn("handler", "Rejected event path", logging.F("path", event.Path), logging.F("reason", reason))
		return nil
	}
	if !h.IsMediaFile(normalizedPath) {
		return nil
	}

	// Skip files that are already inside a library directory. This guards
	// against misconfigured watch paths that overlap with library paths,
	// which would otherwise cause every library file to be re-processed.
	if h.isInsideLibrary(normalizedPath) {
		return nil
	}
	if h.skipSampleVideo(normalizedPath) {
		return nil
	}

	if action == ingestDefer {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.shuttingDown {
			return nil
		}

		if h.transientRetries[normalizedPath] >= 1 {
			// First skip → WARN once; subsequent skips → DEBUG so a SABnzbd
			// unpack producing dozens of fsnotify events for the same
			// in-progress file doesn't flood the log. We use a separate
			// "warned-once" set rather than incrementing transientRetries,
			// because the counter has different semantics (it caps at 1
			// to bound the work the handler does, not the logging).
			if !h.transientWarned[normalizedPath] {
				h.logger.Warn("handler", "Skipping repeated transient path retry",
					logging.F("path", normalizedPath),
					logging.F("reason", reason))
				h.transientWarned[normalizedPath] = true
			} else {
				h.logger.Debug("handler", "Skipping repeated transient path retry",
					logging.F("path", normalizedPath),
					logging.F("reason", reason))
			}
			return nil
		}

		h.stopPendingTimerLocked(normalizedPath)

		gen := h.pendingGen[normalizedPath] + 1
		h.pendingGen[normalizedPath] = gen
		h.transientRetries[normalizedPath]++
		h.schedulePendingTimerLocked(normalizedPath, transientRetryDelay, gen)

		h.logger.Info("handler", "Deferred transient path",
			logging.F("path", normalizedPath),
			logging.F("reason", reason),
			logging.F("delay", transientRetryDelay.String()))
		return nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shuttingDown {
		return nil
	}

	// A scan observes the path, while watcher writes extend its settling time.
	if event.Type == watcher.EventScan && h.pending[normalizedPath] != nil {
		return nil
	}
	h.stopPendingTimerLocked(normalizedPath)

	gen := h.pendingGen[normalizedPath] + 1
	h.pendingGen[normalizedPath] = gen
	h.schedulePendingTimerLocked(normalizedPath, h.debounceTime, gen)

	return nil
}

func (h *MediaHandler) schedulePendingTimerLocked(path string, delay time.Duration, gen int64) {
	h.timerWg.Add(1)
	h.pending[path] = time.AfterFunc(delay, func() {
		defer h.timerWg.Done()
		h.processFileWithGen(path, gen)
	})
}

func (h *MediaHandler) stopPendingTimerLocked(path string) {
	timer, exists := h.pending[path]
	if !exists {
		return
	}
	if timer.Stop() {
		h.timerWg.Done()
	}
	delete(h.pending, path)
}

func (h *MediaHandler) logEntry(
	result *organizer.OrganizationResult,
	mediaType notify.MediaType,
	parsedTitle string,
	parsedYear *int,
	parseMethod activity.ParseMethod,
	aiConfidence float64,
	duration time.Duration,
	sonarrNotified bool,
	radarrNotified bool,
) {
	if h.activityLogger == nil {
		return
	}

	var aiConf *float64
	if aiConfidence > 0 {
		aiConf = &aiConfidence
	}

	var target string
	if result.TargetPath != "" {
		target = result.TargetPath
	}

	rangeConflict := strings.Contains(strings.ToLower(result.SkipReason), "multi-episode range overlaps existing episode")
	activitySuccess := result.Success || (result.Skipped && stableDuplicateSkipReason(result.SkipReason) && !rangeConflict)
	entry := activity.Entry{
		Action:         "organize",
		Source:         result.SourcePath,
		Target:         target,
		MediaType:      mediaType.String(),
		ParseMethod:    parseMethod,
		ParsedTitle:    parsedTitle,
		ParsedYear:     parsedYear,
		AIConfidence:   aiConf,
		Success:        activitySuccess,
		Bytes:          result.BytesCopied,
		DurationMs:     duration.Milliseconds(),
		SonarrNotified: sonarrNotified,
		RadarrNotified: radarrNotified,
	}

	if !activitySuccess {
		if result.Error != nil {
			entry.Error = result.Error.Error()
		} else if result.Skipped {
			entry.Error = result.SkipReason
		}
		if errors.Is(result.Error, naming.ErrParseFailed) || IsDeterministicUnparseable(entry.Error) {
			entry.Deterministic = true
			if result.SourcePath != "" {
				if st, serr := os.Stat(result.SourcePath); serr == nil {
					entry.SourceMtime = st.ModTime().Unix()
				}
			}
		}
	}

	if err := h.activityLogger.Log(entry); err != nil {
		h.logger.Warn("handler", "Failed to log activity", logging.F("error", err.Error()))
	}
}

// emitAIBudgetWarnings fires WARN once per window when hourly or daily AI
// budget crosses 80% of cap, and resets the latch when usage drops back
// below the threshold (e.g. window rollover). Avoids per-call log spam while
// still surfacing budget pressure to operators.
func (h *MediaHandler) emitAIBudgetWarnings(hUsed, hCap, dUsed, dCap int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if hCap > 0 {
		ratio := float64(hUsed) / float64(hCap)
		if ratio >= 0.8 && !h.aiBudgetWarnedHour {
			h.logger.Warn("handler", "AI hourly budget ≥80%",
				logging.F("used", hUsed),
				logging.F("cap", hCap))
			h.aiBudgetWarnedHour = true
		} else if ratio < 0.8 && h.aiBudgetWarnedHour {
			h.aiBudgetWarnedHour = false
		}
	}
	if dCap > 0 {
		ratio := float64(dUsed) / float64(dCap)
		if ratio >= 0.8 && !h.aiBudgetWarnedDay {
			h.logger.Warn("handler", "AI daily budget ≥80%",
				logging.F("used", dUsed),
				logging.F("cap", dCap))
			h.aiBudgetWarnedDay = true
		} else if ratio < 0.8 && h.aiBudgetWarnedDay {
			h.aiBudgetWarnedDay = false
		}
	}
}

// shouldLogError returns true if (path, errMsg) hasn't been logged in this
// process lifetime, and records it. Used to suppress repeat ERROR spam from
// retry loops hammering a deterministically-unparseable file.
func (h *MediaHandler) shouldLogError(path, errMsg string) bool {
	if h.loggedErrors == nil {
		return true
	}
	key := path + "\x00" + errMsg
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, seen := h.loggedErrors[key]; seen {
		return false
	}
	h.loggedErrors[key] = struct{}{}
	return true
}

// getSourceHint determines if a path is under a configured TV or Movie watch folder
func (h *MediaHandler) getSourceHint(path string) naming.SourceHint {
	return h.sourcePolicy.SourceHint(path)
}

// isInsideLibrary returns true if the file path resides within any configured
// library directory. Used to skip re-processing files that are already
// organized when watch paths accidentally overlap with library paths.
func (h *MediaHandler) isInsideLibrary(path string) bool {
	for _, lib := range h.tvLibraries {
		if strings.HasPrefix(path, filepath.Clean(lib)+string(filepath.Separator)) {
			return true
		}
	}
	for _, lib := range h.movieLibs {
		if strings.HasPrefix(path, filepath.Clean(lib)+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func seasonPackReleaseDir(path string) (string, bool) {
	releaseDir := filepath.Clean(filepath.Dir(path))
	if _, _, err := naming.ParseTVSeasonPackNameVerbose(filepath.Base(releaseDir)); err != nil {
		return "", false
	}
	return releaseDir, true
}

func retryCacheKey(path string) string {
	path = filepath.Clean(path)
	// Season-pack siblings organize and roll back as one unit, so they share one retry state.
	if releaseDir, ok := seasonPackReleaseDir(path); ok {
		return releaseDir
	}
	return path
}

func (h *MediaHandler) beginSeasonPack(releaseDir string, now time.Time) (bool, string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for dir, completedAt := range h.seasonPackDone {
		if now.Sub(completedAt) > seasonPackEventSuppressWindow {
			delete(h.seasonPackDone, dir)
		}
	}
	if _, ok := h.seasonPackActive[releaseDir]; ok {
		return false, "active"
	}
	if completedAt, ok := h.seasonPackDone[releaseDir]; ok && now.Sub(completedAt) <= seasonPackEventSuppressWindow {
		return false, "recently_completed"
	}
	h.seasonPackActive[releaseDir] = struct{}{}
	return true, ""
}

func (h *MediaHandler) finishSeasonPack(releaseDir string, completed bool, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.seasonPackActive, releaseDir)
	if completed {
		h.seasonPackDone[releaseDir] = now
	}
}

func (h *MediaHandler) processFileWithGen(path string, expectedGen int64) {
	h.mu.Lock()
	currentGen := h.pendingGen[path]
	if currentGen != expectedGen {
		h.mu.Unlock()
		return
	}
	delete(h.pending, path)
	delete(h.pendingGen, path)
	delete(h.transientRetries, path)
	h.mu.Unlock()

	h.processFile(path)
}

func hasNamedVideoSibling(path string) bool {
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}

	base := filepath.Base(path)
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == base {
			continue
		}
		if !naming.IsObfuscatedFilename(entry.Name()) && video.IsVideo(filepath.Join(dir, entry.Name())) {
			return true
		}
	}
	return false
}

func (h *MediaHandler) beginProcessing(path string) bool {
	path = filepath.Clean(path)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.processing == nil {
		h.processing = make(map[string]struct{})
	}
	if _, exists := h.processing[path]; exists {
		return false
	}
	h.processing[path] = struct{}{}
	return true
}

func (h *MediaHandler) finishProcessing(path string) {
	h.mu.Lock()
	delete(h.processing, filepath.Clean(path))
	h.mu.Unlock()
}

func (h *MediaHandler) processFile(path string) {
	path = filepath.Clean(path)
	if !h.beginProcessing(path) {
		h.logger.Debug("handler", "Skipping source path already being processed",
			logging.F("path", path))
		return
	}
	defer h.finishProcessing(path)

	// Skip files still inside Sabnzbd's transient unpack staging folders.
	// After extraction, Sabnzbd renames the folder and the watcher/scanner picks up the real path.
	if isSABTransientUnpackPath(path) {
		h.logger.Info("handler", "Skipping SAB transient unpack path — extraction still in progress",
			logging.F("path", path))
		h.mu.Lock()
		delete(h.pending, path)
		delete(h.transientRetries, path)
		h.mu.Unlock()
		return
	}
	if h.skipSampleVideo(path) {
		return
	}

	sourceInfo, statErr := os.Stat(path)
	if errors.Is(statErr, fs.ErrNotExist) {
		h.logger.Debug("handler", "Skipping missing source path before processing",
			logging.F("path", path))
		h.mu.Lock()
		delete(h.pending, path)
		delete(h.transientRetries, path)
		h.mu.Unlock()
		return
	}

	// Skip SAB temp-hash filenames (e.g. SXvWQZqPGRTe…BsA2FUBH1HUd.mkv).
	// SAB renames these to the proper release name when post-processing
	// finishes; the watcher/scanner will pick up the renamed file. Record in
	// the negative cache so repeated periodic scans become a no-op.
	if IsObfuscatedSABFilename(path) {
		h.logger.Debug("handler", "Skipping obfuscated SAB temp-hash filename",
			logging.F("path", path))
		h.retryCache.Record(path, sabTempHashSkipReason)
		h.mu.Lock()
		delete(h.pending, path)
		delete(h.transientRetries, path)
		h.mu.Unlock()
		return
	}

	// SAB can briefly expose both the temp hash and final release filename in
	// the same folder. Once the named sibling exists, the hash is stale context,
	// not another media item to parse or send to AI.
	if naming.IsObfuscatedFilename(filepath.Base(path)) && hasNamedVideoSibling(path) {
		h.logger.Debug("handler", "Skipping stale obfuscated SAB hash with named video sibling",
			logging.F("path", path))
		h.retryCache.Record(path, sabStaleHashSkipReason)
		h.mu.Lock()
		delete(h.pending, path)
		delete(h.transientRetries, path)
		h.mu.Unlock()
		return
	}

	// Skip unchanged failures until their backoff expires or destination capacity recovers.
	if deferred, remaining, lastErr := h.retryDeferred(path); deferred {
		h.logger.Debug("handler", "Skipping deferred organize retry",
			logging.F("path", path),
			logging.F("remaining", remaining.String()),
			logging.F("last_error", lastErr))
		h.mu.Lock()
		delete(h.pending, path)
		delete(h.transientRetries, path)
		h.mu.Unlock()
		return
	}
	if prior, skip := h.shouldSkipUnchangedSource(path, sourceInfo); skip {
		h.logger.Debug("handler", "Skipping unchanged source with an existing organize result",
			logging.F("path", path),
			logging.F("decision_id", prior.ID),
			logging.F("outcome", prior.OrganizeOutcome))
		h.mu.Lock()
		delete(h.pending, path)
		delete(h.transientRetries, path)
		h.mu.Unlock()
		return
	}

	startTime := time.Now()

	h.mu.Lock()
	delete(h.pending, path)
	delete(h.transientRetries, path)
	h.mu.Unlock()

	filename := filepath.Base(path)
	h.logger.Info("handler", "Processing file", logging.F("filename", filename), logging.F("path", path))

	if h.dryRun {
		h.logger.Info("handler", "Dry run - would process", logging.F("filename", filename))
		return
	}

	var result *organizer.OrganizationResult
	var err error
	var targetLib, placementReason string
	var mediaType notify.MediaType

	var parsedTitle string
	var parsedYear *int
	var parsedSeason, parsedEpisode int
	parseMethod := activity.MethodRegex
	aiConfidence := 0.0

	isObfuscated := naming.IsObfuscatedFilename(filename)
	if isObfuscated {
		h.logger.Info("handler", "Detected obfuscated filename, using folder name", logging.F("filename", filename))
	}

	sourceHint := h.getSourceHint(path)
	isTVEpisode := naming.IsTVEpisodeFromPath(path, sourceHint)

	seasonPackDir := ""
	seasonPackCompleted := false
	if isTVEpisode {
		if releaseDir, ok := seasonPackReleaseDir(path); ok {
			started, reason := h.beginSeasonPack(releaseDir, startTime)
			if !started {
				h.logger.Info("handler", "Skipping duplicate season-pack event",
					logging.F("dir", releaseDir),
					logging.F("path", path),
					logging.F("reason", reason))
				h.mu.Lock()
				delete(h.pending, path)
				delete(h.transientRetries, path)
				h.mu.Unlock()
				return
			}
			seasonPackDir = releaseDir
			defer func() {
				h.finishSeasonPack(seasonPackDir, seasonPackCompleted, time.Now())
			}()
		}
	}

	// Insert one parse decision row per debounced processing attempt.  We
	// look up any prior decision for this source path so the audit can
	// surface how the same file was previously parsed (ExistingMatchMethod).
	var decisionID int64
	if h.db != nil {
		h.parseDecisionMu.Lock()
		mediaTypeGuessed := "movie"
		if isTVEpisode {
			mediaTypeGuessed = "tv"
		}
		var existingMethod string
		if prior, perr := h.db.GetMostRecentDecisionBySourcePath(path); perr == nil && prior != nil {
			existingMethod = prior.ParseMethod
		}
		var sourceSize int64
		var sourceModifiedAt *time.Time
		if sourceInfo != nil {
			sourceSize = sourceInfo.Size()
			modifiedAt := sourceInfo.ModTime()
			sourceModifiedAt = &modifiedAt
		}
		var insertErr error
		decisionID, insertErr = h.db.InsertDecision(database.ParseDecision{
			SourcePath:          path,
			SourceFilename:      filepath.Base(path),
			SourceSize:          sourceSize,
			SourceModifiedAt:    sourceModifiedAt,
			EventAt:             time.Now().UTC(),
			MediaTypeGuessed:    mediaTypeGuessed,
			ExistingMatchMethod: existingMethod,
		})
		h.parseDecisionMu.Unlock()
		if insertErr != nil {
			h.logger.Warn("handler", "failed to insert parse decision",
				logging.F("filename", filename),
				logging.F("error", insertErr.Error()))
		}
	}

	if isTVEpisode {
		handled, completed := h.processTVSeasonPackIfApplicable(path, decisionID, startTime)
		if handled {
			seasonPackCompleted = completed
			return
		}

		if len(h.tvLibraries) == 0 {
			h.logger.Warn("handler", "No TV libraries configured, skipping", logging.F("filename", filename))
			h.updateDecisionOrganize(decisionID, nil, fmt.Errorf("no TV libraries configured"))
			return
		}
		mediaType = notify.MediaTypeTVEpisode

		tvInfo, strippedTokens, parseErr := naming.ParseTVShowFromPathVerbose(path)
		if parseErr == nil {
			parsedTitle = tvInfo.Title
			parsedSeason = tvInfo.Season
			parsedEpisode = tvInfo.Episode
			if tvInfo.Year != "" {
				year := 0
				if _, err := fmt.Sscanf(tvInfo.Year, "%d", &year); err == nil {
					parsedYear = &year
				}
			}

			if h.db != nil && decisionID != 0 {
				u := database.ParseUpdate{
					ParseMethod:      string(activity.MethodRegex),
					ParsedTitle:      tvInfo.Title,
					ParsedYear:       parsedYear,
					MediaTypeGuessed: "tv",
				}
				if tvInfo.Season != 0 {
					s := tvInfo.Season
					u.ParsedSeason = &s
				}
				if tvInfo.Episode != 0 {
					e := tvInfo.Episode
					u.ParsedEpisode = &e
				}
				if b, jerr := json.Marshal(strippedTokens); jerr == nil {
					u.ParserStrippedTokens = string(b)
				}
				if updateErr := h.db.UpdateParse(decisionID, u); updateErr != nil {
					h.logger.Warn("handler", "failed to update parse decision",
						logging.F("filename", filename),
						logging.F("error", updateErr.Error()))
				}
			}

			confidence := naming.CalculateTitleConfidence(tvInfo.Title, filename)
			if h.shouldQueueForAI(path, filename, tvInfo, nil, confidence) {
				h.markDecisionQueued(decisionID)
				h.queueForAI(path, filename, tvInfo, nil, "tv", confidence, "", decisionID)
				return
			}
			if h.aiEnabled && confidence < h.aiConfig.AutoTriggerThreshold {
				h.logger.Info("handler", "AI enhancement skipped for deterministic TV parse",
					logging.F("filename", filename),
					logging.F("confidence", confidence))
			}
		}

		// Use auto-selection (queries Sonarr + filesystem)
		result, err = h.tvOrganizer.OrganizeTVEpisodeAutoFinalized(path, func(p string) (int64, error) {
			info, err := os.Stat(p)
			if err != nil {
				return 0, err
			}
			return info.Size(), nil
		}, func(result *organizer.OrganizationResult, err error) {
			h.updateDecisionOrganize(decisionID, result, err)
		})

		// Extract target library from result for health check logging
		if result != nil && result.TargetPath != "" {
			targetLib = filepath.Dir(filepath.Dir(filepath.Dir(result.TargetPath)))
		}
	} else {
		if len(h.movieLibs) == 0 {
			h.logger.Warn("handler", "No movie libraries configured, skipping", logging.F("filename", filename))
			h.updateDecisionOrganize(decisionID, nil, fmt.Errorf("no movie libraries configured"))
			return
		}
		targetLib = h.movieLibs[0]
		mediaType = notify.MediaTypeMovie

		movieInfo, strippedTokens, parseErr := naming.ParseMovieFromPathVerbose(path)
		if parseErr == nil {
			parsedTitle = movieInfo.Title
			if movieInfo.Year != "" {
				year := 0
				if _, err := fmt.Sscanf(movieInfo.Year, "%d", &year); err == nil {
					parsedYear = &year
				}
			}

			if h.db != nil && decisionID != 0 {
				u := database.ParseUpdate{
					ParseMethod:      string(activity.MethodRegex),
					ParsedTitle:      movieInfo.Title,
					ParsedYear:       parsedYear,
					MediaTypeGuessed: "movie",
				}
				if b, jerr := json.Marshal(strippedTokens); jerr == nil {
					u.ParserStrippedTokens = string(b)
				}
				if updateErr := h.db.UpdateParse(decisionID, u); updateErr != nil {
					h.logger.Warn("handler", "failed to update parse decision",
						logging.F("filename", filename),
						logging.F("error", updateErr.Error()))
				}
			}

			selection, selectErr := h.selectMovieLibrary(path, movieInfo.Title, movieInfo.Year)
			if selectErr != nil {
				targetLib = ""
				err = fmt.Errorf("select movie library: %w", selectErr)
				h.updateDecisionOrganize(decisionID, nil, err)
			} else {
				targetLib = selection.Library
				placementReason = selection.Reason
			}

			if err == nil {
				confidence := naming.CalculateTitleConfidence(movieInfo.Title, filename)
				if h.shouldQueueForAI(path, filename, nil, movieInfo, confidence) {
					h.markDecisionQueued(decisionID)
					h.queueForAI(path, filename, nil, movieInfo, "movie", confidence, targetLib, decisionID)
					return
				}
				if h.aiEnabled && confidence < h.aiConfig.AutoTriggerThreshold {
					h.logger.Info("handler", "AI enhancement skipped for deterministic movie parse",
						logging.F("filename", filename),
						logging.F("confidence", confidence))
				}
			}
		}

		if err == nil && !h.checkTargetHealth(targetLib) {
			h.logger.Warn("handler", "Target library unhealthy, skipping", logging.F("filename", filename), logging.F("target", targetLib))
			h.updateDecisionOrganize(decisionID, nil, fmt.Errorf("target library unhealthy: %s", targetLib))
			return
		}

		if err == nil {
			result, err = h.movieOrganizer.OrganizeMovieFinalized(path, targetLib, h.decisionFinalizer(decisionID, placementReason))
		}
	}

	duration := time.Since(startTime)

	// Track notification results
	sonarrNotified := false
	radarrNotified := false

	if err != nil {
		if result == nil {
			result = &organizer.OrganizationResult{SourcePath: path, Error: err}
		}
		var sourceSize int64
		if sourceInfo != nil {
			sourceSize = sourceInfo.Size()
		}
		h.recordRetryFailure(path, result, targetLib, sourceSize, err)
		if h.shouldLogError(path, err.Error()) {
			h.logger.Error("handler", "Organization failed", err, logging.F("filename", filename))
		}
		h.stats.RecordError()
		h.reportToNZBduck(path, nzbduck.Kept, err.Error())
		h.logEntry(result, mediaType, parsedTitle, parsedYear, parseMethod, aiConfidence, duration, sonarrNotified, radarrNotified)
		return
	}

	if result.Success {
		h.logger.Info("handler", "Organized successfully",
			logging.F("source", filepath.Base(result.SourcePath)),
			logging.F("target", result.TargetPath),
			logging.F("size_mb", float64(result.BytesCopied)/(1024*1024)),
			logging.F("duration", result.Duration.String()))

		if mediaType == notify.MediaTypeMovie {
			h.stats.RecordMovie(result.BytesCopied)
		} else {
			h.stats.RecordTV(result.BytesCopied)
		}

		// Send notifications and track results
		yearStr := ""
		if parsedYear != nil {
			yearStr = fmt.Sprintf("%d", *parsedYear)
		}
		sonarrNotified, radarrNotified = h.sendNotificationsWithTracking(result, mediaType, parsedTitle, yearStr, parsedSeason, parsedEpisode)
		h.cleanupSourceDir(path)
		h.retryCache.Forget(path)
		h.reportToNZBduck(path, nzbduck.Imported, "imported into the library")
	} else if result.Skipped {
		if result.Error != nil && IsRetryableResourceFailure(result.Error.Error()) {
			var sourceSize int64
			if sourceInfo != nil {
				sourceSize = sourceInfo.Size()
			}
			h.recordRetryFailure(path, result, targetLib, sourceSize, result.Error)
		} else if IsFailureWorthBackoff(result.SkipReason) {
			h.retryCache.Record(retryCacheKey(path), result.SkipReason)
		}
		h.logger.Info("handler", "Skipped", logging.F("filename", filename), logging.F("reason", result.SkipReason))
		outcome := nzbduck.Kept
		if h.removeRedundantSources(result) > 0 {
			outcome = nzbduck.Discarded
		}
		h.reportToNZBduck(path, outcome, result.SkipReason)
	} else {
		errMsg := ""
		if result.Error != nil {
			errMsg = result.Error.Error()
		}
		var sourceSize int64
		if sourceInfo != nil {
			sourceSize = sourceInfo.Size()
		}
		h.recordRetryFailure(path, result, targetLib, sourceSize, result.Error)
		if h.shouldLogError(path, errMsg) {
			h.logger.Error("handler", "Organization failed", result.Error, logging.F("filename", filename))
		}
		h.stats.RecordError()
		h.reportToNZBduck(path, nzbduck.Kept, errMsg)
	}

	// Log activity entry after notifications
	h.logEntry(result, mediaType, parsedTitle, parsedYear, parseMethod, aiConfidence, duration, sonarrNotified, radarrNotified)
}

func (h *MediaHandler) shouldSkipUnchangedSource(path string, info os.FileInfo) (*database.ParseDecision, bool) {
	if h.db == nil || info == nil {
		return nil, false
	}
	prior, err := h.db.GetMostRecentDecisionBySourcePath(path)
	if err != nil || prior == nil || prior.SourceModifiedAt == nil {
		return nil, false
	}
	if prior.SourceSize != info.Size() || !prior.SourceModifiedAt.Equal(info.ModTime()) || prior.TargetPath == "" {
		return nil, false
	}
	if !stableOrganizeOutcome(prior) {
		return nil, false
	}
	// ponytail: size + mtime avoids re-reading large media on every scan; writers must update mtime. Upgrade path: persist a content hash if this assumption fails in practice.
	targetInfo, err := os.Stat(prior.TargetPath)
	if err != nil || targetInfo.IsDir() {
		return nil, false
	}
	currentInfo, err := os.Stat(path)
	if err != nil || currentInfo.Size() != info.Size() || !currentInfo.ModTime().Equal(info.ModTime()) {
		return nil, false
	}
	return prior, true
}

func stableOrganizeOutcome(decision *database.ParseDecision) bool {
	if decision == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(decision.OrganizeOutcome)) {
	case "success":
		return true
	case "skipped":
		return stableDuplicateSkipReason(decision.OrganizeError)
	default:
		return false
	}
}

func stableDuplicateSkipReason(reason string) bool {
	reason = strings.ToLower(strings.TrimSpace(reason))
	return reason == "already_organized" ||
		reason == "already imported from this source" ||
		reason == organizer.SkipReasonIdenticalCopy ||
		strings.Contains(reason, "equal or better quality") ||
		strings.Contains(reason, "multi-episode range overlaps existing episode")
}

func (h *MediaHandler) shouldQueueForAI(path, filename string, tvInfo *naming.TVShowInfo, movieInfo *naming.MovieInfo, confidence float64) bool {
	if !h.aiEnabled || confidence >= h.aiConfig.AutoTriggerThreshold {
		return false
	}
	if hasDeterministicTVEpisodeIdentity(path, tvInfo) {
		return false
	}
	if hasDeterministicMovieIdentity(filename, movieInfo) {
		return false
	}
	return true
}

func (h *MediaHandler) processTVSeasonPackIfApplicable(path string, decisionID int64, startTime time.Time) (bool, bool) {
	releaseDir := filepath.Dir(path)
	packInfo, strippedTokens, err := naming.ParseTVSeasonPackNameVerbose(filepath.Base(releaseDir))
	if err != nil {
		return false, false
	}

	year := 0
	var parsedYear *int
	if packInfo.Year != "" {
		if _, err := fmt.Sscanf(packInfo.Year, "%d", &year); err == nil {
			parsedYear = &year
		}
	}

	if h.db != nil && decisionID != 0 {
		season := packInfo.Season
		u := database.ParseUpdate{
			ParseMethod:      string(activity.MethodSeasonPack),
			ParsedTitle:      packInfo.Title,
			ParsedYear:       parsedYear,
			ParsedSeason:     &season,
			MediaTypeGuessed: "tv",
		}
		if b, jerr := json.Marshal(strippedTokens); jerr == nil {
			u.ParserStrippedTokens = string(b)
		}
		if updateErr := h.db.UpdateParse(decisionID, u); updateErr != nil {
			h.logger.Warn("handler", "failed to update season-pack parse decision",
				logging.F("path", path),
				logging.F("error", updateErr.Error()))
		}
	}

	packResult, err := h.tvOrganizer.OrganizeTVSeasonPackAutoFinalized(releaseDir, func(p string) (int64, error) {
		info, err := os.Stat(p)
		if err != nil {
			return 0, err
		}
		return info.Size(), nil
	}, func(packResult *organizer.SeasonPackResult, err error) {
		result := h.seasonPackOrganizationResult(path, releaseDir, packResult, err)
		decisionResult := result
		if episode := seasonPackEpisode(packResult, path); episode != nil && packResult.Success {
			// A skipped episode is still this file's outcome. Recording it with its
			// library target lets the unchanged file short-circuit on later scans
			// instead of re-running the whole pack.
			decisionResult = episode
		} else if packResult != nil && packResult.FailedEpisode != nil && packResult.FailedEpisode.SourcePath != "" &&
			filepath.Clean(packResult.FailedEpisode.SourcePath) != filepath.Clean(path) {
			// The parse decision belongs to the triggering file, but retry capacity
			// must reflect the sibling that actually failed the atomic pack import.
			decisionResult = packResult.FailedEpisode
		}
		h.updateDecisionOrganize(decisionID, decisionResult, err)
	})

	result := h.seasonPackOrganizationResult(path, releaseDir, packResult, err)

	sonarrNotified := false
	if packResult != nil && packResult.Success {
		for _, imported := range packResult.Imported {
			if imported == nil || !imported.Success {
				continue
			}
			h.stats.RecordTV(imported.BytesCopied)
			tv, parseErr := naming.ParseTVShowFromPath(imported.TargetPath)
			season, episode := packInfo.Season, 0
			if parseErr == nil {
				season = tv.Season
				episode = tv.Episode
			}
			notified, _ := h.sendNotificationsWithTracking(imported, notify.MediaTypeTVEpisode, packInfo.Title, packInfo.Year, season, episode)
			sonarrNotified = sonarrNotified || notified
		}
	}

	if !result.Success && result.Error != nil && IsFailureWorthBackoff(result.Error.Error()) {
		failedEpisode := result
		if packResult != nil && packResult.FailedEpisode != nil {
			failedEpisode = packResult.FailedEpisode
		}
		var requiredBytes int64
		if failedEpisode.SourcePath != "" {
			if info, statErr := os.Stat(failedEpisode.SourcePath); statErr == nil {
				requiredBytes = info.Size()
			}
		}
		h.recordRetryFailure(releaseDir, failedEpisode, "", requiredBytes, result.Error)
	}

	if result.Success {
		imported, skipped := 0, 0
		for _, episode := range packResult.Imported {
			switch {
			case episode == nil:
			case episode.Success:
				imported++
			case episode.Skipped:
				skipped++
			}
		}
		removed := h.removeRedundantSources(packResult.Imported...)
		h.logger.Info("handler", "Season pack organized",
			logging.F("dir", releaseDir),
			logging.F("imported", imported),
			logging.F("skipped", skipped),
			logging.F("removed_already_in_library", removed),
			logging.F("unresolved", len(packResult.Unresolved)))
		h.retryCache.Forget(path)
		h.retryCache.Forget(releaseDir)
		outcome, message := seasonPackReport(imported, removed, skipped-removed+len(packResult.Unresolved))
		h.reportToNZBduck(releaseDir, outcome, message)
	} else if result.Skipped {
		h.logger.Info("handler", "Season pack requires review",
			logging.F("dir", releaseDir),
			logging.F("reason", result.SkipReason))
		h.reportToNZBduck(releaseDir, nzbduck.Kept, result.SkipReason)
	} else {
		h.stats.RecordError()
		if result.Error != nil && h.shouldLogError(path, result.Error.Error()) {
			h.logger.Error("handler", "Season pack organization failed", result.Error, logging.F("dir", releaseDir))
		}
		if result.Error != nil {
			h.reportToNZBduck(releaseDir, nzbduck.Kept, result.Error.Error())
		}
	}

	h.logEntry(result, notify.MediaTypeTVEpisode, packInfo.Title, parsedYear, activity.MethodSeasonPack, 0, time.Since(startTime), sonarrNotified, false)
	return true, result.Success || result.Skipped
}

func (h *MediaHandler) seasonPackOrganizationResult(path, releaseDir string, packResult *organizer.SeasonPackResult, err error) *organizer.OrganizationResult {
	if err != nil {
		return &organizer.OrganizationResult{
			Success:    false,
			SourcePath: path,
			Error:      err,
		}
	}
	if packResult == nil {
		return &organizer.OrganizationResult{
			Success:    false,
			SourcePath: path,
			Error:      fmt.Errorf("season pack processor returned nil result"),
		}
	}
	if packResult.Skipped {
		return &organizer.OrganizationResult{
			Success:    false,
			SourcePath: path,
			Skipped:    true,
			SkipReason: packResult.SkipReason,
			Error:      fmt.Errorf("%s: %s", packResult.SkipReason, releaseDir),
		}
	}
	if episode := seasonPackEpisode(packResult, path); episode != nil && packResult.Success && episode.Success {
		return episode
	}
	if failed := packResult.FailedEpisode; failed != nil && filepath.Clean(failed.SourcePath) == filepath.Clean(path) {
		return failed
	}
	return &organizer.OrganizationResult{
		Success:     packResult.Success,
		SourcePath:  releaseDir,
		BytesCopied: packResult.BytesCopied,
		Error:       packResult.Error,
	}
}

// seasonPackReport sums up a successful pack for NZBduck.
func seasonPackReport(imported, removed, kept int) (nzbduck.Outcome, string) {
	episodes := func(n int) string {
		if n == 1 {
			return "1 episode"
		}
		return fmt.Sprintf("%d episodes", n)
	}
	switch {
	case kept > 0:
		return nzbduck.Kept, fmt.Sprintf("kept %s for review; imported %d, discarded %d already in the library", episodes(kept), imported, removed)
	case imported == 0:
		return nzbduck.Discarded, fmt.Sprintf("all %s are already in the library", episodes(removed))
	default:
		return nzbduck.Imported, fmt.Sprintf("imported %s, discarded %d already in the library", episodes(imported), removed)
	}
}

// reportToNZBduck tells NZBduck, when configured, what happened to the
// download at path. It runs in the background so NZBduck never slows an
// import; NZBduck ignores paths it did not publish.
func (h *MediaHandler) reportToNZBduck(path string, outcome nzbduck.Outcome, message string) {
	if h.nzbduck == nil {
		return
	}
	h.shutdownWg.Add(1)
	go func() {
		defer h.shutdownWg.Done()
		ctx, cancel := context.WithTimeout(h.ctx, 5*time.Second)
		defer cancel()
		if err := h.nzbduck.Report(ctx, path, outcome, message); err != nil {
			h.logger.Warn("handler", "Could not report to NZBduck", logging.F("path", path), logging.F("error", err.Error()))
		}
	}()
}

// seasonPackEpisode returns the pack's outcome for one source file, or nil.
func seasonPackEpisode(packResult *organizer.SeasonPackResult, path string) *organizer.OrganizationResult {
	if packResult == nil {
		return nil
	}
	for _, episode := range packResult.Imported {
		if episode != nil && filepath.Clean(episode.SourcePath) == filepath.Clean(path) {
			return episode
		}
	}
	return nil
}

// removeRedundantSources discards move-mode downloads the organizer found
// already covered by a library file, then tidies their emptied release
// directories. It returns how many downloads it removed.
func (h *MediaHandler) removeRedundantSources(results ...*organizer.OrganizationResult) int {
	removed := 0
	var dirs []string
	for _, result := range results {
		if result == nil || !result.RedundantSource {
			continue
		}
		if err := removeRedundantSource(result.SourcePath, result.TargetPath); err != nil {
			h.logger.Warn("handler", "Kept download that is already in the library",
				logging.F("path", result.SourcePath), logging.F("error", err.Error()))
			continue
		}
		removed++
		h.logger.Info("handler", "Removed download that is already in the library",
			logging.F("path", result.SourcePath), logging.F("library_copy", result.TargetPath),
			logging.F("reason", result.SkipReason))
		if dir := filepath.Dir(result.SourcePath); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range dirs {
		h.removeEmptiedSourceDirs(dir)
	}
	return removed
}

// removeRedundantSource rechecks that the library copy is still a separate,
// non-empty regular file before deleting the download, so a library file that
// vanished after the organize decision never costs the only copy.
func removeRedundantSource(sourcePath, libraryPath string) error {
	sourceInfo, err := os.Lstat(sourcePath)
	if err != nil {
		return err
	}
	if !sourceInfo.Mode().IsRegular() {
		return fmt.Errorf("download is not a regular file")
	}
	libraryInfo, err := os.Lstat(libraryPath)
	if err != nil {
		return fmt.Errorf("library copy: %w", err)
	}
	if !libraryInfo.Mode().IsRegular() || libraryInfo.Size() == 0 {
		return fmt.Errorf("library copy is not a non-empty regular file")
	}
	if os.SameFile(sourceInfo, libraryInfo) {
		return fmt.Errorf("download and library copy are the same file")
	}
	return os.Remove(sourcePath)
}

func hasDeterministicTVEpisodeIdentity(path string, tvInfo *naming.TVShowInfo) bool {
	if tvInfo == nil || strings.TrimSpace(tvInfo.Title) == "" || tvInfo.Season <= 0 || tvInfo.Episode <= 0 {
		return false
	}
	return naming.IsTVEpisodeFromPath(path, naming.SourceUnknown)
}

func hasDeterministicMovieIdentity(filename string, movieInfo *naming.MovieInfo) bool {
	if movieInfo == nil || strings.TrimSpace(movieInfo.Title) == "" || movieInfo.Year == "" {
		return false
	}
	return !naming.IsObfuscatedFilename(filename)
}

func (h *MediaHandler) queueForAI(path, filename string, tvInfo *naming.TVShowInfo, movieInfo *naming.MovieInfo, mediaType string, confidence float64, targetLib string, decisionID int64) {
	h.mu.Lock()
	defer h.mu.Unlock()

	// Don't re-queue blacklisted items
	if existing, ok := h.pendingAI[path]; ok && existing.Blacklisted {
		h.logger.Info("handler", "Skipping blacklisted AI item",
			logging.F("filename", filename))
		return
	}

	if len(h.pendingAI) >= h.pendingAICap {
		h.logger.Warn("handler", "Pending AI cap reached, using regex fallback",
			logging.F("filename", filename))
		if h.enhanceLogger != nil {
			h.enhanceLogger.Log(EnhanceLogEntry{
				Action:     "pending_cap_reached",
				File:       filename,
				Confidence: confidence,
			})
		}
		return
	}

	h.pendingAI[path] = &PendingItem{
		Path:            path,
		Filename:        filename,
		TVInfo:          tvInfo,
		MovieInfo:       movieInfo,
		MediaType:       mediaType,
		Confidence:      confidence,
		QueuedAt:        time.Now(),
		TargetLib:       targetLib,
		ParseDecisionID: decisionID,
	}

	h.logger.Info("handler", "Queued for AI enhancement",
		logging.F("filename", filename),
		logging.F("confidence", confidence))

	if h.enhanceLogger != nil {
		h.enhanceLogger.Log(EnhanceLogEntry{
			Action:     "queued_for_ai",
			File:       filename,
			RegexTitle: h.getParsedTitle(tvInfo, movieInfo),
			Confidence: confidence,
			MediaType:  mediaType,
		})
	}
}

func (h *MediaHandler) getParsedTitle(tvInfo *naming.TVShowInfo, movieInfo *naming.MovieInfo) string {
	if tvInfo != nil {
		return tvInfo.Title
	}
	if movieInfo != nil {
		return movieInfo.Title
	}
	return ""
}

func (h *MediaHandler) sendNotificationsWithTracking(result *organizer.OrganizationResult, mediaType notify.MediaType, title, year string, season, episode int) (sonarrNotified, radarrNotified bool) {
	if h.notifyManager == nil {
		return false, false
	}

	event := notify.OrganizationEvent{
		MediaType:   mediaType,
		SourcePath:  result.SourcePath,
		TargetPath:  result.TargetPath,
		TargetDir:   filepath.Dir(result.TargetPath),
		Title:       title,
		Year:        year,
		Season:      season,
		Episode:     episode,
		BytesCopied: result.BytesCopied,
		Duration:    result.Duration,
	}
	if h.pathTranslator != nil {
		event.JellyfinTargetDir = h.pathTranslator.DaemonToJellyfin(event.TargetDir)
	}

	for _, result := range h.notifyManager.Notify(event) {
		if result == nil || !result.Success {
			continue
		}
		switch result.Service {
		case "sonarr":
			sonarrNotified = true
		case "radarr":
			radarrNotified = true
		}
	}

	return sonarrNotified, radarrNotified
}

func (h *MediaHandler) checkTargetHealth(targetLib string) bool {
	err := transfer.CheckDiskHealthForTransfer("", targetLib, 30*time.Second, 0)
	healthy := err == nil
	h.recordTargetHealth(targetLib, healthy, err)
	if !healthy {
		h.logger.Warn("handler", "Health check failed", logging.F("target", targetLib), logging.F("error", err.Error()))
	}
	return healthy
}

// recordTargetHealth logs a WARN (unhealthy→healthy) or INFO (healthy after
// failure) when a target library's health flips. Suppresses per-check noise
// while surfacing actionable state transitions.
func (h *MediaHandler) recordTargetHealth(target string, healthy bool, err error) {
	if target == "" {
		return
	}
	h.mu.Lock()
	prev, seen := h.targetHealthState[target]
	h.targetHealthState[target] = healthy
	h.mu.Unlock()
	if seen && prev == healthy {
		return
	}
	if !healthy {
		reason := ""
		if err != nil {
			reason = err.Error()
		}
		h.logger.Warn("handler", "Target library became unhealthy",
			logging.F("target", target),
			logging.F("reason", reason))
	} else if seen {
		h.logger.Info("handler", "Target library recovered",
			logging.F("target", target))
	}
}

func (h *MediaHandler) IsMediaFile(path string) bool {
	return video.IsVideo(path)
}

func (h *MediaHandler) skipSampleVideo(path string) bool {
	if !video.IsSampleVideo(path) {
		return false
	}

	_, _, lastErr := h.retryCache.IsDeferred(path)
	if lastErr != sampleVideoSkipReason {
		h.retryCache.Forget(path)
		h.retryCache.Record(path, sampleVideoSkipReason)
		if h.logger != nil {
			h.logger.Info("handler", "Skipping sample video", logging.F("path", path), logging.F("reason", sampleVideoSkipReason))
		}
	}

	h.mu.Lock()
	h.stopPendingTimerLocked(path)
	delete(h.pendingGen, path)
	delete(h.transientRetries, path)
	delete(h.transientWarned, path)
	h.mu.Unlock()
	return true
}

// containsVideoFilesRecursive reports whether dir or any of its descendants
// contains at least one file recognised by IsMediaFile.
// Short-circuits on the first match via fs.SkipAll.
func (h *MediaHandler) containsVideoFilesRecursive(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() && h.IsMediaFile(path) {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// removeNonVideoContents walks dir and removes every non-media file and
// then every empty descendant directory. Returns (removed, kept) — "kept"
// is the count of media files encountered, i.e. files we refused to
// delete. A caller seeing kept > 0 must abort the cleanup: new content
// arrived between the initial containsVideoFilesRecursive check and now.
// This closes the TOCTOU window that a naive os.RemoveAll would expose.
func (h *MediaHandler) removeNonVideoContents(dir string) (removed, kept int) {
	// Delete leaves first (post-order) so that empty directories can be
	// removed after their contents are gone.
	type entry struct {
		path  string
		isDir bool
	}
	var all []entry
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == dir {
			return nil
		}
		all = append(all, entry{path: path, isDir: d.IsDir()})
		return nil
	})
	// Process deepest paths first by length (approximate post-order).
	for i := len(all) - 1; i >= 0; i-- {
		e := all[i]
		if e.isDir {
			if err := os.Remove(e.path); err != nil && !os.IsNotExist(err) {
				// Non-empty directory — an un-removable media file lives
				// inside; let the caller see kept>0 and abort.
			}
			continue
		}
		if h.IsMediaFile(e.path) {
			kept++
			continue
		}
		if err := os.Remove(e.path); err == nil {
			removed++
		}
	}
	return removed, kept
}

// cleanupSourceDir removes the source download directory after a successful move,
// walking up parent directories until it reaches a watch root.
//
// Gate: if sourcePath still exists the source was preserved (keepSource, dry-run),
// so cleanup is skipped entirely.
//
// For the starting release directory only, organizer.PurgeNonAllowed is called to
// strip junk files while preserving allowed video and subtitle extensions. Parent
// directories are only removed if they are already empty; junk in parents is never
// touched to avoid interfering with other concurrent downloads.
func (h *MediaHandler) cleanupSourceDir(sourcePath string) {
	// Gate: source still present means keepSource or dry-run — do nothing.
	if _, err := os.Stat(sourcePath); err == nil {
		return
	}

	// Allowlist gate: only purge a source directory when there is a recent
	// successful parse_decisions row for this exact source path.  Without
	// this, any file that disappears for an unrelated reason (manual rm,
	// transient mount loss, racing daemon) would cause us to delete the
	// surrounding release directory.
	if h.db != nil {
		ok, err := h.db.HasRecentSuccessForSource(sourcePath, 24*time.Hour)
		if err != nil {
			h.logger.Warn("handler", "cleanup gate query failed; aborting cleanup",
				logging.F("path", sourcePath), logging.F("error", err.Error()))
			return
		}
		if !ok {
			h.logger.Info("handler", "Skipping cleanup: no recent SUCCESS parse_decisions row",
				logging.F("path", sourcePath))
			return
		}
	}

	h.removeEmptiedSourceDirs(filepath.Dir(sourcePath))
}

// removeEmptiedSourceDirs purges disallowed files from dir, then removes dir
// and its parents while they hold no media, stopping at a watch root. Callers
// must already know the media left dir because this daemon moved or removed it.
func (h *MediaHandler) removeEmptiedSourceDirs(dir string) {
	// Build a set of watch roots for O(1) boundary checks.
	// filepath.Clean strips trailing slashes, matching normalizeEventPath behaviour.
	rootSet := make(map[string]struct{})
	for _, p := range h.sourcePolicy.AllPaths() {
		rootSet[filepath.Clean(p)] = struct{}{}
	}

	firstDir := true
	for {
		clean := filepath.Clean(dir)
		if _, isRoot := rootSet[clean]; isRoot {
			return // never remove a watch root
		}

		if firstDir {
			// Purge only disallowed files from the starting release directory.
			// Subtitle and video files are preserved by the allowlist.
			if err := organizer.PurgeNonAllowed(dir); err != nil {
				h.logger.Warn("handler", "Allowlist purge failed",
					logging.F("dir", dir), logging.F("error", err.Error()))
			}
			firstDir = false
		}

		if h.containsVideoFilesRecursive(dir) {
			return // media file present — leave directory alone
		}

		// os.Remove only succeeds on an empty directory; if any allowed file
		// (subtitle, video sibling) or unexpected content remains, we stop.
		if err := os.Remove(dir); err != nil {
			if !os.IsNotExist(err) {
				h.logger.Info("handler", "Directory not empty, stopping cleanup",
					logging.F("dir", dir))
			}
			return
		}
		h.logger.Info("handler", "Cleaned up source directory", logging.F("dir", dir))

		parent := filepath.Dir(dir)
		if parent == dir {
			return // filesystem root reached — stop
		}
		dir = parent
	}
}

func (h *MediaHandler) Stats() StatsSnapshot {
	return h.stats.Snapshot()
}

func (h *MediaHandler) Shutdown() {
	h.cancel()
	h.shutdownWg.Wait()

	h.mu.Lock()
	h.shuttingDown = true
	for path, timer := range h.pending {
		if timer.Stop() {
			h.timerWg.Done()
		}
		delete(h.pending, path)
	}
	h.pendingGen = make(map[string]int64)
	h.mu.Unlock()

	h.timerWg.Wait()

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.notifyManager != nil {
		h.notifyManager.Close()
	}

	if h.activityLogger != nil {
		h.activityLogger.Close()
	}
}

func (h *MediaHandler) PlaybackLockManager() *jellyfin.PlaybackLockManager {
	return h.playbackLocks
}

func (h *MediaHandler) DeferredQueue() *jellyfin.DeferredQueue {
	return h.deferredQueue
}

func identifiedFromJellyfinEvent(event jellyfin.WebhookEvent) bool {
	return strings.TrimSpace(event.ProviderImdb) != "" ||
		strings.TrimSpace(event.ProviderTmdb) != "" ||
		strings.TrimSpace(event.ProviderTvdb) != ""
}

// HandleJellyfinWebhookEvent mutates playback state from webhook events.
func (h *MediaHandler) HandleJellyfinWebhookEvent(event jellyfin.WebhookEvent) error {
	rawPath := strings.TrimSpace(event.ItemPath)
	path := h.pathTranslator.JellyfinToDaemon(rawPath)
	switch event.NotificationType {
	case jellyfin.EventPlaybackStart:
		if path == "" || h.playbackLocks == nil {
			return nil
		}
		h.playbackLocks.Lock(path, jellyfin.PlaybackInfo{
			UserName:   event.UserName,
			DeviceName: event.DeviceName,
			ClientName: event.ClientName,
			ItemID:     event.ItemID,
			StartedAt:  time.Now(),
		})
		if h.logger != nil {
			h.logger.Info("handler", "Playback lock added", logging.F("path", path), logging.F("user", event.UserName))
		}
	case jellyfin.EventPlaybackStop, jellyfin.EventPlaybackStopped:
		if path == "" {
			return nil
		}
		if h.playbackLocks != nil {
			h.playbackLocks.Unlock(path)
		}
		h.replayDeferredOperationsForPath(path)
		if h.logger != nil {
			h.logger.Info("handler", "Playback lock removed", logging.F("path", path))
		}
	case jellyfin.EventItemAdded:
		itemID := jellyfin.NormalizeItemID(event.ItemID)
		if h.db != nil && path != "" && itemID != "" {
			h.parseDecisionMu.Lock()
			defer h.parseDecisionMu.Unlock()
			if err := h.db.UpsertJellyfinItem(path, itemID, event.ItemName, event.ItemType); err != nil {
				if h.logger != nil {
					h.logger.Warn("handler", "Failed to upsert Jellyfin item", logging.F("path", path), logging.F("item_id", itemID), logging.F("error", err.Error()))
				}
				return fmt.Errorf("upsert Jellyfin item: %w", err)
			}
			if dec, err := h.db.GetUnresolvedDecisionByTargetPath(path); err != nil {
				if h.logger != nil {
					h.logger.Warn("handler", "Failed to query parse decision for path", logging.F("path", path), logging.F("error", err.Error()))
				}
				return fmt.Errorf("query parse decision for path: %w", err)
			} else if dec != nil {
				now := time.Now().UTC()
				identified := identifiedFromJellyfinEvent(event)
				if updateErr := h.db.UpdateOutcome(dec.ID, database.OutcomeUpdate{
					JellyfinItemID:      itemID,
					JellyfinImdbID:      event.ProviderImdb,
					JellyfinTmdbID:      event.ProviderTmdb,
					JellyfinTvdbID:      event.ProviderTvdb,
					JellyfinResolvedAt:  &now,
					JellyfinIdentified:  &identified,
					JellyfinFirstSeenAt: &now,
				}); updateErr != nil {
					if h.logger != nil {
						h.logger.Warn("handler", "Failed to update parse decision outcome", logging.F("path", path), logging.F("decision_id", dec.ID), logging.F("error", updateErr.Error()))
					}
					return fmt.Errorf("update parse decision outcome: %w", updateErr)
				}
			}
		}
		if h.logger != nil {
			h.logger.Info("handler", "Jellyfin item added", logging.F("path", path), logging.F("item_id", itemID), logging.F("name", event.ItemName), logging.F("type", event.ItemType))
		}
	case jellyfin.EventItemUpdated:
		itemID := jellyfin.NormalizeItemID(event.ItemID)
		if h.db != nil && path != "" && itemID != "" {
			h.parseDecisionMu.Lock()
			defer h.parseDecisionMu.Unlock()
			if err := h.db.UpsertJellyfinItem(path, itemID, event.ItemName, event.ItemType); err != nil {
				if h.logger != nil {
					h.logger.Warn("handler", "Failed to upsert Jellyfin item", logging.F("path", path), logging.F("item_id", itemID), logging.F("error", err.Error()))
				}
				return fmt.Errorf("upsert Jellyfin item: %w", err)
			}
			// Empty updates refresh cache only; never downgrade identified rows.
			if identifiedFromJellyfinEvent(event) {
				if dec, err := h.db.GetDecisionByTargetPath(path); err != nil {
					if h.logger != nil {
						h.logger.Warn("handler", "Failed to query parse decision for path", logging.F("path", path), logging.F("error", err.Error()))
					}
					return fmt.Errorf("query parse decision for path: %w", err)
				} else if dec != nil {
					now := time.Now().UTC()
					identified := true
					if updateErr := h.db.UpgradeOutcome(dec.ID, database.OutcomeUpdate{
						JellyfinItemID:      itemID,
						JellyfinImdbID:      event.ProviderImdb,
						JellyfinTmdbID:      event.ProviderTmdb,
						JellyfinTvdbID:      event.ProviderTvdb,
						JellyfinResolvedAt:  &now,
						JellyfinIdentified:  &identified,
						JellyfinFirstSeenAt: &now,
					}); updateErr != nil {
						if h.logger != nil {
							h.logger.Warn("handler", "Failed to upgrade parse decision outcome", logging.F("path", path), logging.F("decision_id", dec.ID), logging.F("error", updateErr.Error()))
						}
						return fmt.Errorf("upgrade parse decision outcome: %w", updateErr)
					}
				}
			}
		}
		if h.logger != nil {
			h.logger.Info("handler", "Jellyfin item updated", logging.F("path", path), logging.F("item_id", itemID), logging.F("name", event.ItemName), logging.F("type", event.ItemType))
		}
	case jellyfin.EventItemRemoved:
		if h.db != nil && path != "" {
			if err := h.db.ClearOutcomesByTargetPath(path); err != nil {
				if h.logger != nil {
					h.logger.Warn("handler", "Failed to clear parse decision outcomes", logging.F("path", path), logging.F("error", err.Error()))
				}
				return fmt.Errorf("clear parse decision outcomes: %w", err)
			}
			if deleteErr := h.db.DeleteJellyfinItemByPath(path); deleteErr != nil {
				if h.logger != nil {
					h.logger.Warn("handler", "Failed to delete Jellyfin item cache", logging.F("path", path), logging.F("error", deleteErr.Error()))
				}
				return fmt.Errorf("delete Jellyfin item cache: %w", deleteErr)
			}
		}
		if h.logger != nil {
			h.logger.Info("handler", "Jellyfin item removed", logging.F("path", path), logging.F("name", event.ItemName), logging.F("type", event.ItemType))
		}
	case jellyfin.EventTaskCompleted:
		if h.logger != nil {
			h.logger.Info("handler", "Jellyfin task completed", logging.F("task", event.TaskName), logging.F("item", event.ItemName))
		}
		h.logJellyfinActivity("jellyfin_task_completed", event.TaskName, event.ItemName, true, "")
		if h.db != nil && h.activityLogger != nil && strings.EqualFold(strings.TrimSpace(event.TaskCategory), "Library") {
			h.runJellyfinVerificationPass()
		}
	case jellyfin.EventLibraryChanged:
		if h.logger != nil {
			h.logger.Info("handler", "Jellyfin library changed", logging.F("server", event.ServerName), logging.F("item", event.ItemName))
		}
		h.logJellyfinActivity("jellyfin_library_changed", event.ServerName, event.ItemName, true, "")
	}
	return nil
}

func (h *MediaHandler) logJellyfinActivity(action, source, target string, success bool, errMsg string) {
	if h.activityLogger == nil {
		return
	}

	entry := activity.Entry{
		Action:    action,
		Source:    source,
		Target:    target,
		MediaType: "jellyfin",
		Success:   success,
	}
	if errMsg != "" {
		entry.Error = errMsg
	}
	if err := h.activityLogger.Log(entry); err != nil && h.logger != nil {
		h.logger.Warn("handler", "Failed to log Jellyfin activity", logging.F("error", err.Error()))
	}
}

func (h *MediaHandler) runJellyfinVerificationPass() {
	if h == nil || h.db == nil || h.activityLogger == nil {
		return
	}

	startGen, cacheComplete, err := h.db.JellyfinInventoryGeneration()
	if err != nil {
		h.logJellyfinActivity("jellyfin_verification_summary", "checked=0", "mismatches=0", false, "inconclusive: incomplete jellyfin inventory: "+err.Error())
		return
	}
	if !cacheComplete {
		h.logJellyfinActivity("jellyfin_verification_summary", "checked=0", "mismatches=0", false, "inconclusive: incomplete jellyfin inventory")
		return
	}

	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	decisions, err := h.db.QueryDecisions(database.QueryFilter{
		OrganizeOutcome:    "success",
		TargetPathNotEmpty: true,
		EventAfter:         &cutoff,
	})
	if err != nil {
		h.logJellyfinActivity("jellyfin_verification_summary", "checked=0", "mismatches=0", false, "inconclusive: incomplete verification candidates: "+err.Error())
		return
	}

	checked := 0
	mismatches := 0
	inventoryComplete := true

	for _, decision := range decisions {
		checked++
		item, err := h.db.GetJellyfinItemByPath(decision.TargetPath)
		if err != nil {
			inventoryComplete = false
			continue
		}
		if item == nil {
			mismatches++
			h.logJellyfinActivity("jellyfin_verification_mismatch", decision.TargetPath, decision.ParsedTitle, false, "path not confirmed in jellyfin")
			continue
		}
	}

	// ponytail: test-only seam to simulate concurrent cache invalidation mid-pass
	if h.verificationMidPass != nil {
		h.verificationMidPass()
	}

	endGen, endComplete, err := h.db.JellyfinInventoryGeneration()
	if err != nil || !endComplete || endGen != startGen {
		inventoryComplete = false
	}

	success := checked > 0 && inventoryComplete && mismatches == 0
	errMsg := ""
	if checked == 0 {
		errMsg = "inconclusive: no successful parse decisions checked"
	} else if !inventoryComplete {
		errMsg = "inconclusive: incomplete jellyfin inventory"
	}
	h.logJellyfinActivity(
		"jellyfin_verification_summary",
		fmt.Sprintf("checked=%d", checked),
		fmt.Sprintf("mismatches=%d", mismatches),
		success,
		errMsg,
	)
}

func (h *MediaHandler) replayDeferredOperationsForPath(path string) {
	if h.deferredQueue == nil {
		return
	}
	ops := h.deferredQueue.RemoveForPath(path)
	for _, op := range ops {
		h.replayDeferredOperation(op)
	}
}

func (h *MediaHandler) replayDeferredOperation(op jellyfin.DeferredOp) {
	if strings.TrimSpace(op.SourcePath) == "" {
		return
	}
	// Replay requires a fully initialized handler pipeline.
	if h.logger == nil || h.tvOrganizer == nil || h.movieOrganizer == nil {
		return
	}
	if h.logger != nil {
		h.logger.Info("handler", "Replaying deferred operation",
			logging.F("type", op.Type),
			logging.F("source", op.SourcePath),
			logging.F("target", op.TargetPath))
	}
	select {
	case <-h.ctx.Done():
		return
	default:
	}

	h.processFile(op.SourcePath)
}

func (h *MediaHandler) ProcessPendingAI(ctx context.Context) {
	h.processPendingAI(ctx, nil)
}

// ProcessPendingAIWithProgress runs the same logic as ProcessPendingAI but
// streams phase/progress events to the supplied channel. Suitable for the
// IPC streaming op so the WebUI can show per-item progress.
func (h *MediaHandler) ProcessPendingAIWithProgress(ctx context.Context, progress chan<- database.ProgressEvent) {
	h.processPendingAI(ctx, progress)
}

func (h *MediaHandler) processPendingAI(ctx context.Context, progress chan<- database.ProgressEvent) {
	h.mu.Lock()
	items := make([]*PendingItem, 0, len(h.pendingAI))
	var blacklistedCount int
	var oldestQueuedAt time.Time
	for _, item := range h.pendingAI {
		items = append(items, item)
		if item.Blacklisted {
			blacklistedCount++
		}
		if oldestQueuedAt.IsZero() || item.QueuedAt.Before(oldestQueuedAt) {
			oldestQueuedAt = item.QueuedAt
		}
	}
	h.mu.Unlock()

	// Snapshot the queue so operators can catch memory leaks (the audit
	// flagged blacklisted items never being evicted — this surfaces that).
	if len(items) > 0 {
		oldestAge := time.Duration(0)
		if !oldestQueuedAt.IsZero() {
			oldestAge = time.Since(oldestQueuedAt).Round(time.Second)
		}
		h.logger.Info("handler", "AI queue snapshot",
			logging.F("pending", len(items)),
			logging.F("blacklisted", blacklistedCount),
			logging.F("oldest_age", oldestAge.String()))
	}

	now := time.Now()
	expiry := 24 * time.Hour

	if progress != nil {
		progress <- database.ProgressEvent{Phase: "running", Msg: "AI batch", Total: len(items)}
	}

	for idx, item := range items {
		if progress != nil {
			progress <- database.ProgressEvent{
				Phase: "running", Msg: item.Filename,
				Current: idx, Total: len(items),
			}
		}
		// Expire old items — fall back to regex result rather than abandoning the file
		if now.Sub(item.QueuedAt) > expiry {
			h.logger.Info("handler", "AI enhancement timed out after 24h, falling back to regex",
				logging.F("filename", item.Filename))
			if h.enhanceLogger != nil {
				h.enhanceLogger.Log(EnhanceLogEntry{
					Action: "expired",
					File:   item.Filename,
					Reason: "pending > 24h",
				})
			}
			h.mu.Lock()
			delete(h.pendingAI, item.Path)
			h.mu.Unlock()
			h.organizeWithRegexFallback(item)
			continue
		}

		// Check file still exists
		if _, err := os.Stat(item.Path); os.IsNotExist(err) {
			h.logger.Info("handler", "Pending file no longer exists",
				logging.F("filename", item.Filename))
			if h.enhanceLogger != nil {
				h.enhanceLogger.Log(EnhanceLogEntry{
					Action: "expired",
					File:   item.Filename,
					Reason: "file deleted",
				})
			}
			h.mu.Lock()
			delete(h.pendingAI, item.Path)
			h.mu.Unlock()
			continue
		}

		// Skip blacklisted items, but expire them after 24h so that if
		// upstream (Ollama subscription, network, etc.) recovers we get
		// another attempt rather than leaking the item in memory forever.
		if item.Blacklisted {
			if now.Sub(item.LastAttemptAt) < 24*time.Hour {
				continue
			}
			item.Blacklisted = false
			item.AttemptCount = 0
			h.logger.Info("handler", "Un-blacklisting AI item for retry after cooldown",
				logging.F("filename", item.Filename))
		}

		// Exponential backoff: skip items that haven't waited long enough since last attempt
		if item.AttemptCount > 0 {
			backoff := aiRetryBackoff(item.AttemptCount)
			if now.Sub(item.LastAttemptAt) < backoff {
				continue
			}
		}

		// Check rate limit
		if h.aiRateLimiter != nil && !h.aiRateLimiter.Allow() {
			if h.enhanceLogger != nil {
				h.mu.Lock()
				pendingCount := len(h.pendingAI)
				h.mu.Unlock()
				hourly, daily := h.aiRateLimiter.Stats()
				h.enhanceLogger.Log(EnhanceLogEntry{
					Action:       "rate_limited",
					PendingCount: pendingCount,
					HourlyUsed:   hourly,
					DailyUsed:    daily,
				})
			}
			return // Stop processing this tick
		}

		// No AI matcher available
		if h.aiMatcher == nil {
			continue
		}

		// Cache check before upstream call — avoids re-parsing identical
		// filenames (common with bulk imports / re-queued items) and saves
		// rate-limiter budget. Cache keys use NormalizeInput so minor case
		// or spacing differences don't cause misses.
		var aiResult *ai.Result
		var err error
		var fromCache bool
		if h.aiCache != nil {
			normalized := ai.NormalizeInput(item.Filename)
			if cached, cerr := h.aiCache.Get(normalized, item.MediaType, h.aiConfig.Model); cerr == nil && cached != nil {
				aiResult = cached
				fromCache = true
				h.logger.Debug("handler", "AI cache hit",
					logging.F("filename", item.Filename))
			}
		}
		if !fromCache {
			if h.aiCircuit != nil && !h.aiCircuit.Allow() {
				h.logger.Warn("handler", "AI circuit open, falling back to regex",
					logging.F("filename", item.Filename),
					logging.F("cooldown_remaining", h.aiCircuit.CooldownRemaining().Round(time.Second).String()),
					logging.F("last_error", h.aiCircuit.LastError()))
				if h.enhanceLogger != nil {
					h.enhanceLogger.Log(EnhanceLogEntry{
						Action: "circuit_open",
						File:   item.Filename,
						Reason: h.aiCircuit.LastError(),
					})
				}
				h.mu.Lock()
				delete(h.pendingAI, item.Path)
				h.mu.Unlock()
				h.organizeWithRegexFallback(item)
				continue
			}
			aiResult, err = h.aiMatcher.ParseWithRetry(ctx, item.Filename)
		}

		// Check for permanent error first — those don't consume AI budget.
		var httpErr *ai.HTTPError
		permanent := err != nil && errors.As(err, &httpErr) && httpErr.IsPermanent()

		// Only count successful calls against the budget. The earlier logic
		// recorded every non-permanent attempt, so a burst of transient
		// failures could exhaust the daily cap without a single useful
		// result. Permanent errors are free (by design); other failures are
		// also free now — they'll retry under backoff.
		if h.aiRateLimiter != nil && err == nil {
			hUsed, hCap, dUsed, dCap := h.aiRateLimiter.RecordAndReport()
			h.logger.Debug("handler", "AI budget consumed",
				logging.F("filename", item.Filename),
				logging.F("hourly", fmt.Sprintf("%d/%d", hUsed, hCap)),
				logging.F("daily", fmt.Sprintf("%d/%d", dUsed, dCap)))
			h.emitAIBudgetWarnings(hUsed, hCap, dUsed, dCap)
		} else if permanent {
			h.logger.Debug("handler", "AI budget skipped (permanent error)",
				logging.F("filename", item.Filename),
				logging.F("status", httpErr.StatusCode))
		}

		if err != nil {
			if h.aiCircuit != nil {
				h.aiCircuit.RecordFailure(err.Error())
			}
			item.AttemptCount++
			item.LastAttemptAt = time.Now()

			if permanent || item.AttemptCount >= maxAIRetryAttempts {
				item.Blacklisted = true
				reason := fmt.Sprintf("failed %d attempts", item.AttemptCount)
				permanentKey := ""
				if permanent {
					reason = fmt.Sprintf("permanent error (HTTP %d): %s", httpErr.StatusCode, httpErr.Body)
					permanentKey = fmt.Sprintf("%d:%s", httpErr.StatusCode, httpErr.Body)
				}
				// First time we've seen this permanent error → WARN. Repeats
				// from the same subscription/quota/auth state → INFO so the
				// fallback stays visible without flooding the log.
				h.mu.Lock()
				firstOccurrence := permanentKey == "" || permanentKey != h.lastAIPermanentKey
				if permanentKey != "" {
					h.lastAIPermanentKey = permanentKey
				}
				h.mu.Unlock()
				if firstOccurrence {
					h.logger.Warn("handler", "AI enhancement unavailable, falling back to regex",
						logging.F("filename", item.Filename),
						logging.F("reason", reason))
				} else {
					h.logger.Info("handler", "AI enhancement unavailable (repeat), falling back to regex",
						logging.F("filename", item.Filename),
						logging.F("reason", reason))
				}
				if h.enhanceLogger != nil {
					h.enhanceLogger.Log(EnhanceLogEntry{
						Action: "permanently_blacklisted",
						File:   item.Filename,
						Reason: reason,
					})
				}
				h.mu.Lock()
				delete(h.pendingAI, item.Path)
				h.mu.Unlock()
				h.organizeWithRegexFallback(item)
			} else {
				h.logger.Warn("handler", "AI enhancement failed, will retry with backoff",
					logging.F("filename", item.Filename),
					logging.F("attempt", item.AttemptCount),
					logging.F("error", err.Error()))
				if h.enhanceLogger != nil {
					h.enhanceLogger.Log(EnhanceLogEntry{
						Action: "ai_retry_scheduled",
						File:   item.Filename,
						Reason: fmt.Sprintf("attempt %d failed: %s", item.AttemptCount, err.Error()),
					})
				}
			}
			continue
		}
		if h.aiCircuit != nil && !fromCache {
			h.aiCircuit.RecordSuccess()
		}

		// Cache successful upstream results so re-queued identical
		// filenames skip the network round-trip next time.
		if !fromCache && h.aiCache != nil {
			normalized := ai.NormalizeInput(item.Filename)
			_ = h.aiCache.Put(normalized, item.MediaType, h.aiConfig.Model, aiResult, 0)
		}

		// Classify the change
		regexTitle := h.getParsedTitle(item.TVInfo, item.MovieInfo)
		regexYear := ""
		if item.TVInfo != nil {
			regexYear = item.TVInfo.Year
		} else if item.MovieInfo != nil {
			regexYear = item.MovieInfo.Year
		}
		aiYear := ""
		if aiResult.Year != nil && aiResult.Year.Int() != nil {
			aiYear = fmt.Sprintf("%d", *aiResult.Year.Int())
		}

		classification := ClassifyChange(regexTitle, aiResult.Title, regexYear, aiYear, item.MediaType, aiResult.Type)

		if classification.Safe && aiResult.Confidence >= classification.MinConfidence {
			h.applyAIResult(item, aiResult)
			if h.enhanceLogger != nil {
				h.enhanceLogger.Log(EnhanceLogEntry{
					Action:       "ai_enhanced",
					File:         item.Filename,
					RegexTitle:   regexTitle,
					AITitle:      aiResult.Title,
					AIConfidence: aiResult.Confidence,
					Category:     string(classification.Category),
					AutoApplied:  true,
					MediaType:    item.MediaType,
				})
			}
		} else {
			reason := "risky change"
			if classification.Safe && aiResult.Confidence < classification.MinConfidence {
				reason = fmt.Sprintf("confidence %.2f below threshold %.2f", aiResult.Confidence, classification.MinConfidence)
			}
			if h.enhanceLogger != nil {
				entry := EnhanceLogEntry{
					Action:       "flagged_for_review",
					File:         item.Filename,
					RegexTitle:   regexTitle,
					AITitle:      aiResult.Title,
					AIConfidence: aiResult.Confidence,
					Category:     string(classification.Category),
					Reason:       reason,
					MediaType:    item.MediaType,
					SourcePath:   item.Path,
					TargetLib:    item.TargetLib,
				}
				if aiResult.Year != nil {
					entry.AIYear = aiResult.Year.Int()
				}
				if aiResult.Season != nil {
					entry.AISeason = aiResult.Season.Int()
				}
				if len(aiResult.Episodes) > 0 {
					ep := aiResult.Episodes[0]
					entry.AIEpisode = &ep
				}
				h.enhanceLogger.Log(entry)
			}
			h.logger.Info("handler", "AI enhancement flagged for review",
				logging.F("filename", item.Filename),
				logging.F("category", string(classification.Category)),
				logging.F("reason", reason))
		}

		h.mu.Lock()
		delete(h.pendingAI, item.Path)
		h.mu.Unlock()
		h.organizeWithRegexFallback(item)
	}
	if progress != nil {
		progress <- database.ProgressEvent{
			Phase: "complete", Current: len(items), Total: len(items),
		}
	}
}

// markDecisionQueued sets organize_outcome='queued' on a decision row that
// has been handed off to the AI enhancement queue.  Without this marker the
// row would remain organize_outcome=NULL forever if the daemon restarts
// before the AI worker completes.
func (h *MediaHandler) markDecisionQueued(id int64) {
	if h.db == nil || id == 0 {
		return
	}
	if err := h.db.MarkDecisionQueued(id); err != nil {
		h.logger.Warn("handler", "failed to mark parse decision queued",
			logging.F("decision_id", id),
			logging.F("error", err.Error()))
	}
}

// updateDecisionOrganize updates the organize columns of a parse decision row.
// It is a no-op when the DB is not configured or the decision ID is zero.
func (h *MediaHandler) updateDecisionOrganize(id int64, result *organizer.OrganizationResult, err error) error {
	if h.db == nil || id == 0 {
		return nil
	}

	u := database.OrganizeUpdate{}
	now := time.Now().UTC()

	switch {
	case err != nil:
		u.OrganizeOutcome = "failed"
		u.OrganizeError = err.Error()
	case result == nil:
		u.OrganizeOutcome = "failed"
		u.OrganizeError = "nil result"
	case result.Success:
		u.OrganizeOutcome = "success"
		u.TargetPath = result.TargetPath
		u.TargetAt = &now
		u.PlacementReason = result.PlacementReason
		// The move landed; a post-move indexing failure is recorded against
		// the successful row so the file stays visible to the sweep and
		// verification instead of being hidden behind a "failed" outcome.
		if result.InventoryError != nil {
			u.OrganizeError = fmt.Sprintf("post-move inventory consistency error: %v", result.InventoryError)
		}
	case result.Skipped:
		u.OrganizeOutcome = "skipped"
		u.TargetPath = result.TargetPath
		if result.Error != nil {
			u.OrganizeError = result.Error.Error()
		} else {
			u.OrganizeError = result.SkipReason
		}
		// l1: leave TargetAt nil for skipped paths.  No write happened, so
		// stamping target_at would mislead the auditor into thinking a copy
		// landed at this path at this moment.
	default:
		u.OrganizeOutcome = "failed"
		if result.Error != nil {
			u.OrganizeError = result.Error.Error()
		}
	}

	failure := err
	if failure == nil && result != nil {
		failure = result.Error
	}
	if failure != nil && IsKnownCapacityShortfall(failure.Error()) {
		u.RetryDestination = retryDestinationPath(failure, result, "")
		var capacityErr *library.InsufficientSpaceError
		if errors.As(failure, &capacityErr) {
			u.RetryRequiredBytes = capacityErr.RequiredBytes
		} else if result != nil && result.SourcePath != "" {
			if info, statErr := os.Stat(result.SourcePath); statErr == nil {
				u.RetryRequiredBytes = info.Size()
			}
		}
	}

	if updateErr := h.db.UpdateOrganize(id, u); updateErr != nil {
		h.logger.Warn("handler", "failed to update parse decision organize columns",
			logging.F("decision_id", id),
			logging.F("error", updateErr.Error()))
		return updateErr
	}
	return nil
}

func (h *MediaHandler) applyAIResult(item *PendingItem, aiResult *ai.Result) {
	var result *organizer.OrganizationResult
	var err error
	var targetLib string
	decisionYear := aiResult.Year.Int()

	if item.MediaType == "tv" {
		tvInfo := naming.TVShowInfo{
			Title: aiResult.Title,
		}
		if decisionYear != nil {
			tvInfo.Year = fmt.Sprintf("%d", *decisionYear)
		}
		if aiResult.Season != nil && aiResult.Season.Int() != nil {
			tvInfo.Season = *aiResult.Season.Int()
		} else if item.TVInfo != nil {
			tvInfo.Season = item.TVInfo.Season
		}
		if len(aiResult.Episodes) > 0 {
			tvInfo.Episode = aiResult.Episodes[0]
		} else if item.TVInfo != nil {
			tvInfo.Episode = item.TVInfo.Episode
		}

		// Use smart selector instead of hard-coding tvLibraries[0]; this
		// ensures AI-organized episodes consolidate onto the volume that
		// already holds the series. Mirrors the regex path above.
		result, err = h.tvOrganizer.OrganizeTVWithParsedAutoFinalized(item.Path, tvInfo, func(p string) (int64, error) {
			info, err := os.Stat(p)
			if err != nil {
				return 0, err
			}
			return info.Size(), nil
		}, func(result *organizer.OrganizationResult, err error) {
			h.updateDecisionOrganize(item.ParseDecisionID, result, err)
		})
	} else {
		movieInfo := naming.MovieInfo{
			Title: aiResult.Title,
		}
		if decisionYear != nil {
			movieInfo.Year = fmt.Sprintf("%d", *decisionYear)
		} else if item.MovieInfo != nil {
			movieInfo.Year = item.MovieInfo.Year
			var year int
			if _, err := fmt.Sscanf(movieInfo.Year, "%d", &year); err == nil {
				decisionYear = &year
			}
		}

		selection, selectErr := h.selectMovieLibrary(item.Path, movieInfo.Title, movieInfo.Year)
		if selectErr != nil {
			err = fmt.Errorf("select movie library for AI result: %w", selectErr)
			h.updateDecisionOrganize(item.ParseDecisionID, nil, err)
		} else {
			targetLib = selection.Library
			result, err = h.movieOrganizer.OrganizeMovieWithParsedFinalized(item.Path, targetLib, movieInfo, h.decisionFinalizer(item.ParseDecisionID, selection.Reason))
		}
	}

	if h.db != nil && item.ParseDecisionID != 0 {
		u := database.ParseUpdate{
			ParseMethod:      string(activity.MethodAI),
			ParsedTitle:      aiResult.Title,
			ParsedYear:       decisionYear,
			MediaTypeGuessed: item.MediaType,
		}
		if aiResult.Season != nil && aiResult.Season.Int() != nil {
			s := *aiResult.Season.Int()
			u.ParsedSeason = &s
		}
		if len(aiResult.Episodes) > 0 {
			e := aiResult.Episodes[0]
			u.ParsedEpisode = &e
		}
		if updateErr := h.db.UpdateParse(item.ParseDecisionID, u); updateErr != nil {
			h.logger.Warn("handler", "failed to update parse decision",
				logging.F("filename", item.Filename),
				logging.F("error", updateErr.Error()))
		}
	}

	failureErr := err
	if failureErr == nil && result != nil {
		failureErr = result.Error
	}
	if failureErr != nil {
		if result == nil {
			result = &organizer.OrganizationResult{SourcePath: item.Path, Error: failureErr}
		}
		var sourceSize int64
		if info, statErr := os.Stat(item.Path); statErr == nil {
			sourceSize = info.Size()
		}
		if IsRetryableResourceFailure(failureErr.Error()) {
			h.recordRetryFailure(item.Path, result, targetLib, sourceSize, failureErr)
		}
		h.logger.Error("handler", "AI-enhanced organization failed", failureErr,
			logging.F("filename", item.Filename))
		h.stats.RecordError()
		return
	}

	if result != nil && result.Success {
		h.logger.Info("handler", "AI-enhanced organization successful",
			logging.F("filename", item.Filename),
			logging.F("target", result.TargetPath))
		if item.MediaType == "movie" {
			h.stats.RecordMovie(result.BytesCopied)
		} else {
			h.stats.RecordTV(result.BytesCopied)
		}

		// Send notifications for AI-enhanced moves (was previously missing)
		var mediaType notify.MediaType
		var season, episode int
		yearStr := ""
		if item.MediaType == "tv" {
			mediaType = notify.MediaTypeTVEpisode
			if aiResult.Season != nil && aiResult.Season.Int() != nil {
				season = *aiResult.Season.Int()
			}
			if len(aiResult.Episodes) > 0 {
				episode = aiResult.Episodes[0]
			}
		} else {
			mediaType = notify.MediaTypeMovie
		}
		if aiResult.Year != nil && aiResult.Year.Int() != nil {
			yearStr = fmt.Sprintf("%d", *aiResult.Year.Int())
		}
		sonarrNotified, radarrNotified := h.sendNotificationsWithTracking(result, mediaType, aiResult.Title, yearStr, season, episode)

		// Activity-log the AI-enhanced move so operators can see what actually
		// ran via the AI path (previously only the regex path wrote entries).
		var parsedYear *int
		if aiResult.Year != nil && aiResult.Year.Int() != nil {
			y := *aiResult.Year.Int()
			parsedYear = &y
		}
		h.logEntry(result, mediaType, aiResult.Title, parsedYear, activity.MethodAI, aiResult.Confidence, time.Since(item.QueuedAt), sonarrNotified, radarrNotified)

		// Record AI improvement in tracking table
		if h.db != nil {
			now := time.Now()
			imp := &database.AIImprovement{
				RequestID:    fmt.Sprintf("ai-%s-%d", filepath.Base(item.Path), now.UnixNano()),
				Filename:     item.Filename,
				AITitle:      &aiResult.Title,
				AIType:       &item.MediaType,
				AIConfidence: &aiResult.Confidence,
				Status:       "completed",
				Attempts:     item.AttemptCount,
				CompletedAt:  &now,
			}
			if aiResult.Year != nil && aiResult.Year.Int() != nil {
				imp.AIYear = aiResult.Year.Int()
			}
			if err := h.db.UpsertAIImprovement(imp); err != nil {
				h.logger.Error("handler", "failed to record AI improvement", err,
					logging.F("filename", item.Filename))
			}
		}

		h.cleanupSourceDir(item.Path)
	}
}

// organizeWithRegexFallback runs the standard regex+Sonarr organize path for
// an item whose AI enhancement failed or was abandoned. The item's regex parse
// was already below the AI auto-trigger threshold, so this is the best-effort
// path when AI is unavailable — better than leaving files stuck indefinitely.
func (h *MediaHandler) organizeWithRegexFallback(item *PendingItem) {
	if item == nil || item.Path == "" {
		return
	}
	if _, err := os.Stat(item.Path); os.IsNotExist(err) {
		return
	}

	startTime := time.Now()
	filename := item.Filename

	var result *organizer.OrganizationResult
	var err error
	var mediaType notify.MediaType
	var parsedTitle string
	var parsedYear *int
	var parsedSeason, parsedEpisode int
	var targetLib string

	if item.MediaType == "tv" {
		mediaType = notify.MediaTypeTVEpisode
		if item.TVInfo != nil {
			parsedTitle = item.TVInfo.Title
			parsedSeason = item.TVInfo.Season
			parsedEpisode = item.TVInfo.Episode
			if item.TVInfo.Year != "" {
				year := 0
				if _, e := fmt.Sscanf(item.TVInfo.Year, "%d", &year); e == nil {
					parsedYear = &year
				}
			}
		}
		result, err = h.tvOrganizer.OrganizeTVEpisodeAutoFinalized(item.Path, func(p string) (int64, error) {
			info, statErr := os.Stat(p)
			if statErr != nil {
				return 0, statErr
			}
			return info.Size(), nil
		}, func(result *organizer.OrganizationResult, err error) {
			h.updateDecisionOrganize(item.ParseDecisionID, result, err)
		})
	} else {
		mediaType = notify.MediaTypeMovie
		if item.MovieInfo != nil {
			parsedTitle = item.MovieInfo.Title
			if item.MovieInfo.Year != "" {
				year := 0
				if _, e := fmt.Sscanf(item.MovieInfo.Year, "%d", &year); e == nil {
					parsedYear = &year
				}
			}
		}
		targetLib = item.TargetLib
		placementReason := ""
		if targetLib == "" {
			if item.MovieInfo == nil {
				err = fmt.Errorf("movie identity unavailable for library selection")
			} else {
				var selection *library.SelectionResult
				if selection, err = h.selectMovieLibrary(item.Path, item.MovieInfo.Title, item.MovieInfo.Year); err == nil {
					targetLib, placementReason = selection.Library, selection.Reason
				}
			}
			if err != nil {
				err = fmt.Errorf("select movie library for regex fallback: %w", err)
				h.updateDecisionOrganize(item.ParseDecisionID, nil, err)
			}
		}
		if err == nil && !h.checkTargetHealth(targetLib) {
			h.logger.Warn("handler", "Target library unhealthy, deferring fallback",
				logging.F("filename", filename), logging.F("target", targetLib))
			h.stats.RecordError()
			h.logEntry(&organizer.OrganizationResult{
				Success:    false,
				SourcePath: item.Path,
				Skipped:    true,
				SkipReason: "target library unhealthy",
				Error:      fmt.Errorf("target library unhealthy: %s", targetLib),
			}, mediaType, parsedTitle, parsedYear, activity.MethodRegex, 0.0, time.Since(startTime), false, false)
			return
		}
		if err == nil {
			result, err = h.movieOrganizer.OrganizeMovieFinalized(item.Path, targetLib, h.decisionFinalizer(item.ParseDecisionID, placementReason))
		}
	}

	duration := time.Since(startTime)
	sonarrNotified := false
	radarrNotified := false

	if err != nil {
		if result == nil {
			result = &organizer.OrganizationResult{SourcePath: item.Path, Error: err}
		}
		var sourceSize int64
		if info, statErr := os.Stat(item.Path); statErr == nil {
			sourceSize = info.Size()
		}
		if IsRetryableResourceFailure(err.Error()) {
			h.recordRetryFailure(item.Path, result, targetLib, sourceSize, err)
		}
		h.logger.Error("handler", "Regex-fallback organization failed", err, logging.F("filename", filename))
		h.stats.RecordError()
		h.logEntry(result, mediaType, parsedTitle, parsedYear, activity.MethodRegex, 0.0, duration, sonarrNotified, radarrNotified)
		return
	}

	if result != nil && result.Success {
		h.logger.Info("handler", "Regex-fallback organized successfully",
			logging.F("source", filepath.Base(result.SourcePath)),
			logging.F("target", result.TargetPath),
			logging.F("size_mb", float64(result.BytesCopied)/(1024*1024)),
			logging.F("duration", result.Duration.String()))
		if mediaType == notify.MediaTypeMovie {
			h.stats.RecordMovie(result.BytesCopied)
		} else {
			h.stats.RecordTV(result.BytesCopied)
		}
		yearStr := ""
		if parsedYear != nil {
			yearStr = fmt.Sprintf("%d", *parsedYear)
		}
		sonarrNotified, radarrNotified = h.sendNotificationsWithTracking(result, mediaType, parsedTitle, yearStr, parsedSeason, parsedEpisode)
		h.cleanupSourceDir(item.Path)
	} else if result != nil && result.Skipped {
		if result.Error != nil && IsRetryableResourceFailure(result.Error.Error()) {
			var sourceSize int64
			if info, statErr := os.Stat(item.Path); statErr == nil {
				sourceSize = info.Size()
			}
			h.recordRetryFailure(item.Path, result, targetLib, sourceSize, result.Error)
		}
		h.logger.Info("handler", "Regex-fallback skipped", logging.F("filename", filename), logging.F("reason", result.SkipReason))
	} else if result != nil && result.Error != nil {
		var sourceSize int64
		if info, statErr := os.Stat(item.Path); statErr == nil {
			sourceSize = info.Size()
		}
		if IsRetryableResourceFailure(result.Error.Error()) {
			h.recordRetryFailure(item.Path, result, targetLib, sourceSize, result.Error)
		}
		h.logger.Error("handler", "Regex-fallback organization failed", result.Error, logging.F("filename", filename))
		h.stats.RecordError()
	}

	h.logEntry(result, mediaType, parsedTitle, parsedYear, activity.MethodRegex, 0.0, duration, sonarrNotified, radarrNotified)
}

func (h *MediaHandler) selectMovieLibrary(path, title, year string) (*library.SelectionResult, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat movie source: %w", err)
	}
	selector := h.movieSelector
	if selector == nil {
		selector = library.NewSelectorWithConfig(library.SelectorConfig{Libraries: h.movieLibs, DB: h.db, Placement: h.placement})
	}
	return selector.SelectMovieLibrary(path, title, year, info.Size())
}

// decisionFinalizer records a movie organize result on its parse decision,
// with the reason its library was chosen.
func (h *MediaHandler) decisionFinalizer(id int64, placementReason string) organizer.OrganizationFinalizer {
	return func(result *organizer.OrganizationResult, err error) {
		if result != nil && result.PlacementReason == "" {
			result.PlacementReason = placementReason
		}
		h.updateDecisionOrganize(id, result, err)
	}
}

func (h *MediaHandler) PruneActivityLogs(days int) error {
	if h.activityLogger == nil {
		return nil
	}
	return h.activityLogger.PruneOld(days)
}
