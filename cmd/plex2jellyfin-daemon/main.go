package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Nomadcxx/plex2jellyfin/internal/ai"
	"github.com/Nomadcxx/plex2jellyfin/internal/config"
	"github.com/Nomadcxx/plex2jellyfin/internal/correction"
	"github.com/Nomadcxx/plex2jellyfin/internal/daemon"
	daemonipc "github.com/Nomadcxx/plex2jellyfin/internal/daemon/ipc"
	daemonreload "github.com/Nomadcxx/plex2jellyfin/internal/daemon/reload"
	"github.com/Nomadcxx/plex2jellyfin/internal/database"
	"github.com/Nomadcxx/plex2jellyfin/internal/housekeeping"
	"github.com/Nomadcxx/plex2jellyfin/internal/jellyfin"
	"github.com/Nomadcxx/plex2jellyfin/internal/labeling"
	"github.com/Nomadcxx/plex2jellyfin/internal/library"
	"github.com/Nomadcxx/plex2jellyfin/internal/logging"
	"github.com/Nomadcxx/plex2jellyfin/internal/notify"
	"github.com/Nomadcxx/plex2jellyfin/internal/nzbduck"
	"github.com/Nomadcxx/plex2jellyfin/internal/paths"
	"github.com/Nomadcxx/plex2jellyfin/internal/radarr"
	"github.com/Nomadcxx/plex2jellyfin/internal/scanner"
	"github.com/Nomadcxx/plex2jellyfin/internal/scheduler"
	"github.com/Nomadcxx/plex2jellyfin/internal/service"
	"github.com/Nomadcxx/plex2jellyfin/internal/sonarr"
	syncsvc "github.com/Nomadcxx/plex2jellyfin/internal/sync"
	"github.com/Nomadcxx/plex2jellyfin/internal/tmdb"
	"github.com/Nomadcxx/plex2jellyfin/internal/transfer"
	"github.com/Nomadcxx/plex2jellyfin/internal/video"
	"github.com/Nomadcxx/plex2jellyfin/internal/watcher"
	"github.com/spf13/cobra"
)

var (
	cfgFile     string
	backendName string
	healthAddr  string
	version     = "dev" // Set by build flags: -ldflags="-X main.version=1.0.0"
)

func positiveDurationFromUnits(value int, unit, fallback time.Duration) (time.Duration, bool) {
	if value <= 0 || unit <= 0 {
		return fallback, false
	}
	maxUnits := uint64(1<<63-1) / uint64(unit)
	if uint64(value) > maxUnits {
		return fallback, false
	}
	return time.Duration(value) * unit, true
}

func main() {
	rootCmd := &cobra.Command{
		Use:   "plex2jellyfin-daemon",
		Short: "Plex2Jellyfin daemon service",
		Long: `Plex2Jellyfin daemon runs in the background monitoring directories for new media files.
It automatically organizes them according to Jellyfin naming conventions.`,
		RunE: runDaemon,
	}

	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file path")
	rootCmd.PersistentFlags().StringVar(&backendName, "backend", "auto", "transfer backend: auto, pv, rsync, native")
	rootCmd.PersistentFlags().StringVar(&healthAddr, "health-addr", ":8686", "health check server address")

	rootCmd.AddCommand(newInstallCmd())
	rootCmd.AddCommand(newUninstallCmd())

	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runDaemon(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("unable to load config: %w", err)
	}
	if !cfg.Daemon.Enabled {
		return errors.New("daemon is disabled in config")
	}
	healthAddr = resolveHealthAddr(cfg.Daemon.HealthAddr, healthAddr, cmd.Flags().Changed("health-addr"))
	var currentConfigMu sync.RWMutex
	currentConfig := cfg
	getCurrentConfig := func() *config.Config {
		currentConfigMu.RLock()
		defer currentConfigMu.RUnlock()
		return currentConfig
	}
	setCurrentConfig := func(next *config.Config) {
		currentConfigMu.Lock()
		defer currentConfigMu.Unlock()
		currentConfig = next
	}

	logCfg := logging.Config{
		Level:      cfg.Logging.Level,
		File:       cfg.Logging.File,
		MaxSizeMB:  cfg.Logging.MaxSizeMB,
		MaxBackups: cfg.Logging.MaxBackups,
		MaxAgeDays: cfg.Logging.MaxAgeDays,
		Compress:   cfg.Logging.Compress,
	}
	logger, err := logging.New(logCfg)
	if err != nil {
		return fmt.Errorf("unable to create logger: %w", err)
	}
	defer logger.Close()

	watchPaths := cfg.Watch.AllPaths()

	if len(watchPaths) == 0 {
		return fmt.Errorf("no watch directories configured")
	}
	if err := config.ValidateWatchLayout(cfg.Watch, cfg.Libraries); err != nil {
		return fmt.Errorf("invalid watch configuration: %w", err)
	}

	notifyMgr := notify.NewManager(false)

	var targetUID, targetGID int = -1, -1
	var fileMode, dirMode os.FileMode
	if cfg.Permissions.WantsOwnership() {
		var err error
		targetUID, err = cfg.Permissions.ResolveUID()
		if err != nil {
			return fmt.Errorf("invalid permissions user %q: %w", cfg.Permissions.User, err)
		}
		targetGID, err = cfg.Permissions.ResolveGID()
		if err != nil {
			return fmt.Errorf("invalid permissions group %q: %w", cfg.Permissions.Group, err)
		}
		logger.Info("daemon", "File ownership configured",
			logging.F("uid", targetUID),
			logging.F("gid", targetGID))

		if os.Geteuid() != 0 {
			logger.Error("daemon", "Permission ownership configured but daemon not running as root",
				fmt.Errorf("chown will fail"),
				logging.F("current_euid", os.Geteuid()),
				logging.F("target_uid", targetUID),
				logging.F("target_gid", targetGID),
				logging.F("fix", "Update systemd service to run as root: User=root"))
			return fmt.Errorf("daemon must run as root to set file ownership (current euid=%d)", os.Geteuid())
		}
	}
	if cfg.Permissions.WantsMode() {
		var err error
		fileMode, err = cfg.Permissions.ParseFileMode()
		if err != nil {
			return fmt.Errorf("invalid permissions file_mode %q: %w", cfg.Permissions.FileMode, err)
		}
		dirMode, err = cfg.Permissions.ParseDirMode()
		if err != nil {
			return fmt.Errorf("invalid permissions dir_mode %q: %w", cfg.Permissions.DirMode, err)
		}
		logger.Info("daemon", "File permissions configured",
			logging.F("file_mode", fmt.Sprintf("%04o", fileMode)),
			logging.F("dir_mode", fmt.Sprintf("%04o", dirMode)))
	}

	// Create Sonarr client (used for both notifications AND library selection)
	var sonarrClient *sonarr.Client
	var sonarrHealthClient *sonarr.Client
	if cfg.Sonarr.Enabled && cfg.Sonarr.APIKey != "" && cfg.Sonarr.URL != "" {
		sonarrHealthClient = sonarr.NewClient(sonarr.Config{
			URL:     cfg.Sonarr.URL,
			APIKey:  cfg.Sonarr.APIKey,
			Timeout: 30 * time.Second,
		})

		if err := sonarrHealthClient.Ping(); err != nil {
			logger.Warn("daemon", "Sonarr connection failed, will continue without intelligent library selection",
				logging.F("error", err.Error()))
		} else if _, err := service.EnsureSonarrConfig(sonarrHealthClient); err != nil {
			logger.Error("daemon", "Sonarr hands-off policy could not be enforced; integration disabled", err)
		} else {
			sonarrClient = sonarrHealthClient
			logger.Info("daemon", "Sonarr integration enabled", logging.F("url", cfg.Sonarr.URL))
		}
	}

	var radarrClient *radarr.Client
	var radarrHealthClient *radarr.Client
	if cfg.Radarr.Enabled && cfg.Radarr.APIKey != "" && cfg.Radarr.URL != "" {
		radarrHealthClient = radarr.NewClient(radarr.Config{
			URL:     cfg.Radarr.URL,
			APIKey:  cfg.Radarr.APIKey,
			Timeout: 30 * time.Second,
		})
		if _, err := service.EnsureRadarrConfig(radarrHealthClient); err != nil {
			logger.Error("daemon", "Radarr hands-off policy could not be enforced; integration disabled", err)
		} else {
			radarrClient = radarrHealthClient
			logger.Info("daemon", "Radarr integration enabled", logging.F("url", cfg.Radarr.URL))
		}
	}

	var jellyfinClient *jellyfin.Client
	var pluginClient *jellyfin.PluginClient
	// ponytail: when the boot probe fails, skip per-file playback API polling
	// until restart; webhook locks and all other Jellyfin integrations remain active.
	var organizerJellyfinClient *jellyfin.Client
	if cfg.Jellyfin.Enabled && cfg.Jellyfin.APIKey != "" && cfg.Jellyfin.URL != "" {
		jellyfinClient = jellyfin.NewClient(jellyfin.Config{
			URL:     cfg.Jellyfin.URL,
			APIKey:  cfg.Jellyfin.APIKey,
			Timeout: 30 * time.Second,
		})
		info, err := jellyfinClient.GetSystemInfo()
		if err != nil {
			logger.Warn("daemon", "Jellyfin unreachable at startup; integration stays enabled and will retry per operation",
				logging.F("error", err.Error()))
		} else if info != nil {
			organizerJellyfinClient = jellyfinClient
			logger.Info("daemon", "Jellyfin integration enabled",
				logging.F("server", info.ServerName),
				logging.F("version", info.Version))
		} else {
			organizerJellyfinClient = jellyfinClient
			logger.Info("daemon", "Jellyfin integration enabled", logging.F("url", cfg.Jellyfin.URL))
		}
	}
	if cfg.Jellyfin.PluginEnabled {
		pluginClient = jellyfin.NewPluginClient(jellyfin.Config{
			URL:     cfg.Jellyfin.URL,
			APIKey:  cfg.Jellyfin.APIKey,
			Timeout: 30 * time.Second,
		})
		logger.Info("daemon", "Jellyfin scan coordination enabled")
	}

	var playbackLocks *jellyfin.PlaybackLockManager
	var deferredQueue *jellyfin.DeferredQueue
	if cfg.Jellyfin.PlaybackSafety {
		playbackLocks = jellyfin.NewPlaybackLockManager()
		logger.Info("daemon", "Jellyfin playback safety enabled")
	}

	db, err := database.Open()
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer db.Close()

	if sonarrClient != nil {
		notifyMgr.Register(notify.NewSonarrNotifier(sonarrClient, db, cfg.Sonarr.NotifyOnImport))
	}
	if radarrClient != nil {
		notifyMgr.Register(notify.NewRadarrNotifier(radarrClient, db, cfg.Radarr.NotifyOnImport))
	}
	if jellyfinClient != nil {
		notifyMgr.Register(notify.NewJellyfinNotifier(cfg.Jellyfin.URL, cfg.Jellyfin.APIKey, cfg.Jellyfin.NotifyOnImport))
	}

	if cfg.Jellyfin.PlaybackSafety {
		deferredQueue = jellyfin.NewDeferredQueueWithDB(db)
		deferredQueue.LoadFromDB()
	}

	// Recover any sync_log entries stuck in "running" from previous crashes
	if recovered, err := db.RecoverStuckSyncLogs(1 * time.Hour); err != nil {
		logger.Warn("daemon", "Failed to recover stuck sync logs", logging.F("error", err.Error()))
	} else if recovered > 0 {
		logger.Info("daemon", "Recovered stuck sync log entries", logging.F("count", recovered))
	}

	// Get config directory for activity logging.  Use paths.Plex2JellyfinDir
	// so we honour SUDO_USER and write to the same ~/.config/plex2jellyfin
	// the web UI reads from (otherwise root-run daemon and SUDO_USER-aware
	// plex2jellyfin-web diverge: daemon writes /root/.config/..., webui reads
	// /home/nomadx/.config/... and the activity feed is permanently empty).
	configDir, err := paths.Plex2JellyfinDir()
	if err != nil {
		configDir = filepath.Join(os.Getenv("HOME"), ".config", "plex2jellyfin")
	}
	if cfgFile != "" {
		configDir = filepath.Dir(cfgFile)
	}

	// Create AI matcher for daemon enhancement if enabled
	var aiMatcher *ai.Matcher
	if cfg.AI.Enabled {
		var matcherErr error
		aiMatcher, matcherErr = ai.NewMatcher(cfg.AI)
		if matcherErr != nil {
			logger.Warn("daemon", "AI matcher initialization failed, daemon will use regex only",
				logging.F("error", matcherErr.Error()))
		} else {
			logger.Info("daemon", "AI enhancement enabled",
				logging.F("model", cfg.AI.Model),
				logging.F("hourly_limit", cfg.AI.HourlyLimit),
				logging.F("daily_limit", cfg.AI.DailyLimit))
		}
	}

	pathMappings := make([]jellyfin.PathMapping, 0, len(cfg.Jellyfin.PathMappings))
	for _, m := range cfg.Jellyfin.PathMappings {
		pathMappings = append(pathMappings, jellyfin.PathMapping{Jellyfin: m.Jellyfin, Daemon: m.Daemon})
	}
	pathTranslator := jellyfin.NewPathTranslator(pathMappings)
	if len(pathMappings) > 0 {
		logger.Info("daemon", "Jellyfin path mappings configured",
			logging.F("count", len(pathMappings)))
	}
	if jellyfinClient != nil {
		if folders, ferr := jellyfinClient.GetVirtualFolders(); ferr == nil {
			libs := append(append([]string{}, cfg.Libraries.Movies...), cfg.Libraries.TV...)
			if unmapped := jellyfin.UnmappedJellyfinLocations(folders, libs, pathMappings); len(unmapped) > 0 {
				logger.Warn("daemon", "Jellyfin library paths need [[jellyfin.path_mappings]] or the feedback loop cannot confirm organizes",
					logging.F("unmapped", strings.Join(unmapped, ", ")))
			}
		}
	}

	fileScanner := scanner.NewFileScanner(db)
	librarySync := syncsvc.NewSyncService(syncsvc.SyncConfig{
		DB:             db,
		Sonarr:         sonarrClient,
		Radarr:         radarrClient,
		TVLibraries:    cfg.Libraries.TV,
		MovieLibraries: cfg.Libraries.Movies,
		SyncHour:       3,
	})

	var nzbduckClient *nzbduck.Client
	if cfg.NZBduck.Enabled && cfg.NZBduck.URL != "" && cfg.NZBduck.APIKey != "" {
		nzbduckClient = nzbduck.NewClient(cfg.NZBduck.URL, cfg.NZBduck.APIKey)
		logger.Info("daemon", "NZBduck reporting enabled", logging.F("url", cfg.NZBduck.URL))
	}

	placementSrc := library.NewPlacementSource(library.PlacementFromConfig(cfg.Placement))
	handler, err := daemon.NewMediaHandler(daemon.MediaHandlerConfig{
		Placement:                    placementSrc,
		TVLibraries:                  cfg.Libraries.TV,
		MovieLibs:                    cfg.Libraries.Movies,
		Watch:                        cfg.Watch,
		DeleteSource:                 cfg.Options.DeleteSource,
		DebounceTime:                 10 * time.Second,
		DryRun:                       false, // Daemon always processes files automatically
		Timeout:                      5 * time.Minute,
		Backend:                      transfer.ParseBackend(backendName),
		NotifyManager:                notifyMgr,
		Logger:                       logger,
		TargetUID:                    targetUID,
		TargetGID:                    targetGID,
		FileMode:                     fileMode,
		DirMode:                      dirMode,
		SonarrClient:                 sonarrClient,
		RadarrClient:                 radarrClient,
		JellyfinClient:               organizerJellyfinClient,
		PluginClient:                 pluginClient,
		PlaybackSafety:               cfg.Jellyfin.PlaybackSafety,
		Database:                     db,
		ConfigDir:                    configDir,
		PlaybackLocks:                playbackLocks,
		DeferredQueue:                deferredQueue,
		PathTranslator:               pathTranslator,
		AIEnabled:                    cfg.AI.Enabled && aiMatcher != nil,
		AIMatcher:                    aiMatcher,
		AIConfig:                     cfg.AI,
		TransferConcurrencyPerVolume: cfg.Options.TransferConcurrencyPerVolume,
		PathIndexer: func(ctx context.Context, path, libraryRoot, mediaType string) error {
			_, err := fileScanner.ScanPath(ctx, path, libraryRoot, mediaType)
			return err
		},
		SyncService: librarySync,
		NZBduck:     nzbduckClient,
	})
	if err != nil {
		return fmt.Errorf("failed to create media handler: %w", err)
	}

	// Prune old activity logs (keep 7 days)
	if err := handler.PruneActivityLogs(7); err != nil {
		logger.Warn("daemon", "Failed to prune old activity logs", logging.F("error", err.Error()))
	}

	// Parse scan frequency
	scanInterval, err := time.ParseDuration(cfg.Daemon.ScanFrequency)
	if err != nil || scanInterval <= 0 {
		logger.Warn("daemon", "Invalid scan_frequency, using default",
			logging.F("configured", cfg.Daemon.ScanFrequency),
			logging.F("default", "5m"))
		scanInterval = 5 * time.Minute
	}

	// Create periodic scanner
	periodicScanner := scanner.NewPeriodicScanner(scanner.ScannerConfig{
		Interval:        scanInterval,
		WatchPaths:      watchPaths,
		Handler:         handler,
		Logger:          logger,
		ActivityDir:     filepath.Join(configDir, "activity"),
		OrphanCheck:     jellyfinClient,
		RetrySuppressed: handler.ShouldSuppressRetry,
		SonarrClient:    sonarrHealthClient,
		RadarrClient:    radarrHealthClient,
	})

	healthServer := daemon.NewServer(handler, periodicScanner, healthAddr, logger, cfg.Jellyfin.WebhookSecret)

	w, err := watcher.NewWatcher(handler, false) // Daemon always processes files automatically
	if err != nil {
		return fmt.Errorf("unable to create watcher: %w", err)
	}
	defer w.Close()

	if err := w.Watch(watchPaths); err != nil {
		return fmt.Errorf("unable to watch directories: %w", err)
	}

	// Perform initial scan of existing files
	logger.Info("daemon", "Performing initial scan of existing files")
	if err := performInitialScan(handler, watchPaths, logger); err != nil {
		logger.Warn("daemon", "Initial scan completed with errors", logging.F("error", err.Error()))
	} else {
		logger.Info("daemon", "Initial scan completed successfully")
	}

	logger.Info("daemon", "Plex2Jellyfin daemon started",
		logging.F("watch_dirs", len(watchPaths)),
		logging.F("tv_libs", cfg.Libraries.TV),
		logging.F("movie_libs", cfg.Libraries.Movies),
		logging.F("health_addr", healthAddr),
		logging.F("log_file", logger.FilePath()))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var serviceWG sync.WaitGroup
	errChan := make(chan error, 8)
	startBackground := func(name string, run func()) {
		serviceWG.Add(1)
		go func() {
			defer serviceWG.Done()
			run()
		}()
	}
	startService := func(name string, run func() error) {
		serviceWG.Add(1)
		go func() {
			defer serviceWG.Done()
			if err := run(); err != nil {
				select {
				case errChan <- fmt.Errorf("%s: %w", name, err):
				case <-ctx.Done():
				}
			}
		}()
	}

	reloadSupervisor := daemonreload.NewSupervisor()
	reloadSupervisor.Register(daemonreload.NewLoggingReloadable(logger))
	reloadSupervisor.Register(daemonreload.NewPlacementReloadable(placementSrc))
	reloadSupervisor.Register(daemonreload.NewScannerReloadable(w, periodicScanner, handler))
	if aiMatcher != nil {
		reloadSupervisor.Register(daemonreload.NewAIReloadable(aiMatcher))
	}

	controlServer := daemonipc.NewServer(filepath.Join(configDir, "control.sock"))
	if err := configureControlSocketAccess(controlServer); err != nil {
		return fmt.Errorf("configure control socket access: %w", err)
	}

	// Op-registry + op-log are required by streaming commands. The server
	// already allocates an OpRegistry; we open the on-disk op log and read
	// any pending entries left over from a prior crash.
	opLogPath := filepath.Join(configDir, "op_log.jsonl")
	opLog, err := daemonipc.OpenOpLog(opLogPath)
	if err != nil {
		return fmt.Errorf("open op log: %w", err)
	}
	defer opLog.Close()

	pending, _ := opLog.Pending()
	var pendingMu sync.Mutex
	getPending := func() []daemonipc.OpLogEntry {
		pendingMu.Lock()
		defer pendingMu.Unlock()
		out := make([]daemonipc.OpLogEntry, len(pending))
		copy(out, pending)
		return out
	}
	clearPending := func() {
		pendingMu.Lock()
		pending = nil
		pendingMu.Unlock()
	}

	controlServer.Register(daemonipc.CmdStatus, statusHandler(time.Now(), getCurrentConfig, getPending, version))
	controlServer.Register(daemonipc.CmdReload, reloadHandler(getCurrentConfig, setCurrentConfig, config.Load, reloadSupervisor))
	controlServer.Register(daemonipc.CmdStop, stopHandler(func() { cancel() }))
	controlServer.Register(daemonipc.CmdRecover, recoverHandler(opLog, getPending, clearPending))
	controlServer.Register(daemonipc.CmdDeferred, deferredHandler(func() any {
		return handler.RetryCache().Snapshot()
	}))

	rescanDefaults := func() []scanner.RescanRoot {
		var roots []scanner.RescanRoot
		for _, p := range cfg.Libraries.TV {
			roots = append(roots, scanner.RescanRoot{Path: p, MediaType: "episode"})
		}
		for _, p := range cfg.Libraries.Movies {
			roots = append(roots, scanner.RescanRoot{Path: p, MediaType: "movie"})
		}
		return roots
	}
	// Construct Jellyfin sweeper up front so the IPC streaming handler can
	// trigger it manually; the periodic ticker reuses the same instance.
	var jfSweeper *jellyfin.Sweeper
	var metadataReconciler *jellyfin.MetadataReconciler
	if jellyfinClient != nil && db != nil {
		jfSweeper = jellyfin.NewSweeper(jellyfinClient, db)
		jfSweeper.SetPathTranslator(pathTranslator)
		repairCooldown, _ := positiveDurationFromUnits(cfg.MetadataRecovery.RepairCooldownHours, time.Hour, 0)
		metadataReconciler = jellyfin.NewMetadataReconciler(jellyfinClient, db, jellyfin.MetadataRecoveryConfig{
			RepairCooldown:    repairCooldown,
			NeedsReviewAfter:  cfg.MetadataRecovery.NeedsReviewAfter,
			CorrectionEnabled: cfg.MetadataRecovery.CorrectionEnabled,
		})
		metadataReconciler.SetPathTranslator(pathTranslator)
	}

	controlServer.RegisterStreaming(daemonipc.CmdRescan, guardMutator(getPending, rescanHandler(fileScanner, rescanDefaults, opLog)))
	controlServer.RegisterStreaming(daemonipc.CmdResetDB, guardMutator(getPending, resetDBHandler(db, opLog)))
	controlServer.RegisterStreaming(daemonipc.CmdConsolidate, guardMutator(getPending, consolidateHandler(db, opLog, getCurrentConfig)))
	controlServer.RegisterStreaming(daemonipc.CmdDupScan, dupScanHandler(service.NewCleanupService(db), opLog))
	controlServer.RegisterStreaming(daemonipc.CmdAIBatch, guardMutator(getPending, aiBatchHandler(handler, aiMatcher, opLog)))
	controlServer.RegisterStreaming(daemonipc.CmdMetadataRefresh, guardMutator(getPending, metadataRefreshHandler(jellyfinClient, opLog)))
	controlServer.RegisterStreaming(daemonipc.CmdMetadataReconcile, guardMutator(getPending, metadataReconcileHandler(metadataReconciler, opLog)))
	controlServer.RegisterStreaming(daemonipc.CmdMetadataRepair, guardMutator(getPending, metadataRepairHandler(metadataReconciler, opLog)))
	controlServer.RegisterStreaming(daemonipc.CmdSweep, guardMutator(getPending, sweepHandler(jfSweeper, opLog)))
	controlServer.RegisterStreaming(daemonipc.CmdParsesAudit, guardMutator(getPending, parsesAuditHandler(db, opLog)))
	controlServer.Register(daemonipc.CmdAttach, daemonipc.AttachHandler(controlServer))
	controlServer.Register(daemonipc.CmdCancel, daemonipc.CancelHandler(controlServer))
	controlServer.Register(daemonipc.CmdListOps, daemonipc.ListOpsHandler(controlServer))
	if err := controlServer.Start(ctx); err != nil {
		return fmt.Errorf("failed to start control plane: %w", err)
	}
	defer controlServer.Stop()

	// Start AI enhancement ticker
	if cfg.AI.Enabled && aiMatcher != nil {
		interval, valid := positiveDurationFromUnits(cfg.AI.EnhancementIntervalSeconds, time.Second, 30*time.Second)
		if !valid {
			logger.Warn("daemon", "Invalid enhancement_interval_seconds, using default",
				logging.F("configured", cfg.AI.EnhancementIntervalSeconds),
				logging.F("default", 30))
		}
		startBackground("AI enhancement ticker", func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					handler.ProcessPendingAI(ctx)
				case <-ctx.Done():
					return
				}
			}
		})
		logger.Info("daemon", "AI enhancement ticker started",
			logging.F("interval", interval.String()))
	}

	// Start parse-decision labeler ticker (requires both Jellyfin and DB).
	if jellyfinClient != nil && db != nil {
		fetcher := labeling.JellyfinNameFetcher(func(itemID string) (string, error) {
			item, err := jellyfinClient.GetItem(itemID)
			if err != nil {
				if errors.Is(err, jellyfin.ErrItemNotFound) {
					return "", nil
				}
				return "", err
			}
			return labelComparisonName(item), nil
		})
		labeler := labeling.NewRunner(db, fetcher)
		startBackground("parse-decision labeler", func() {
			defer func() {
				if r := recover(); r != nil {
					logger.Error("daemon", "Parse-decision labeler panic recovered",
						fmt.Errorf("%v", r))
				}
			}()
			// Short initial delay so the daemon starts up before the first run.
			select {
			case <-time.After(30 * time.Second):
			case <-ctx.Done():
				return
			}
			ticker := time.NewTicker(15 * time.Minute)
			defer ticker.Stop()
			if err := labeler.RunOnce(); err != nil {
				logger.Warn("daemon", "Parse-decision labeler error", logging.F("error", err.Error()))
			}
			for {
				select {
				case <-ticker.C:
					if err := labeler.RunOnce(); err != nil {
						logger.Warn("daemon", "Parse-decision labeler error", logging.F("error", err.Error()))
					}
				case <-ctx.Done():
					return
				}
			}
		})
		logger.Info("daemon", "Parse-decision labeler ticker started",
			logging.F("interval", "15m"))
	}

	// Start Jellyfin parse-decision sweeper (requires both Jellyfin and DB).
	if jfSweeper != nil {
		sweeper := jfSweeper
		startBackground("Jellyfin sweeper", func() {
			defer func() {
				if r := recover(); r != nil {
					logger.Error("daemon", "Jellyfin sweeper panic recovered",
						fmt.Errorf("%v", r))
				}
			}()
			select {
			case <-time.After(30 * time.Second):
			case <-ctx.Done():
				return
			}
			if err := sweeper.RunOnce(ctx, 24*time.Hour, 7*24*time.Hour); err != nil {
				logger.Warn("daemon", "Jellyfin sweeper error", logging.F("error", err.Error()))
			}
			ticker := time.NewTicker(6 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					if err := sweeper.RunOnce(ctx, 24*time.Hour, 7*24*time.Hour); err != nil {
						logger.Warn("daemon", "Jellyfin sweeper error", logging.F("error", err.Error()))
					}
				case <-ctx.Done():
					return
				}
			}
		})
		logger.Info("daemon", "Jellyfin parse-decision sweeper started")
	}

	// Start passive metadata reconciliation. This is deliberately separate
	// from repair: passive checks only read Jellyfin and update Plex2Jellyfin's
	// DB when Jellyfin later attaches provider IDs after an import.
	if metadataReconciler != nil && cfg.MetadataRecovery.PassiveEnabled {
		interval, _ := positiveDurationFromUnits(cfg.MetadataRecovery.PassiveIntervalMinutes, time.Minute, time.Hour)
		batchSize := cfg.MetadataRecovery.PassiveBatchSize
		if batchSize <= 0 {
			batchSize = 25
		}
		startBackground("Jellyfin metadata reconciler", func() {
			defer func() {
				if r := recover(); r != nil {
					logger.Error("daemon", "Jellyfin metadata reconciler panic recovered",
						fmt.Errorf("%v", r))
				}
			}()
			select {
			case <-time.After(45 * time.Second):
			case <-ctx.Done():
				return
			}
			runMetadataReconcileOnce(ctx, logger, metadataReconciler, batchSize)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					runMetadataReconcileOnce(ctx, logger, metadataReconciler, batchSize)
				case <-ctx.Done():
					return
				}
			}
		})
		logger.Info("daemon", "Jellyfin metadata reconciler started",
			logging.F("interval", interval.String()),
			logging.F("batch_size", batchSize))
	}

	// Active metadata repair (parse-decision RunRepair). Distinct from
	// unknown-season series refreshes, which use unknown_season_repair_enabled.
	if metadataReconciler != nil && cfg.MetadataRecovery.RepairEnabled {
		interval, _ := positiveDurationFromUnits(cfg.MetadataRecovery.PassiveIntervalMinutes, time.Minute, time.Hour)
		batchSize := cfg.MetadataRecovery.RepairBatchSize
		if batchSize <= 0 {
			batchSize = 5
		}
		startBackground("Jellyfin metadata repair", func() {
			defer func() {
				if r := recover(); r != nil {
					logger.Error("daemon", "Jellyfin metadata repair panic recovered",
						fmt.Errorf("%v", r))
				}
			}()
			select {
			case <-time.After(90 * time.Second):
			case <-ctx.Done():
				return
			}
			runMetadataRepairOnce(ctx, logger, metadataReconciler, batchSize)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					runMetadataRepairOnce(ctx, logger, metadataReconciler, batchSize)
				case <-ctx.Done():
					return
				}
			}
		})
		logger.Info("daemon", "Jellyfin metadata repair started",
			logging.F("interval", interval.String()),
			logging.F("batch_size", batchSize))
	}

	// Unknown-season repair is default-off and separate from repair_enabled.
	if jellyfinClient != nil && db != nil && cfg.MetadataRecovery.UnknownSeasonRepairEnabled {
		interval, _ := positiveDurationFromUnits(cfg.MetadataRecovery.PassiveIntervalMinutes, time.Minute, time.Hour)
		batchSize := cfg.MetadataRecovery.RepairBatchSize
		if batchSize <= 0 {
			batchSize = 5
		}
		cooldown := time.Duration(0)
		if cfg.MetadataRecovery.RepairCooldownHours > 0 {
			cooldown, _ = positiveDurationFromUnits(cfg.MetadataRecovery.RepairCooldownHours, time.Hour, 6*time.Hour)
		}
		startBackground("Jellyfin unknown-season repair", func() {
			defer func() {
				if r := recover(); r != nil {
					logger.Error("daemon", "Jellyfin unknown-season repair panic recovered",
						fmt.Errorf("%v", r))
				}
			}()
			select {
			case <-time.After(2 * time.Minute):
			case <-ctx.Done():
				return
			}
			runUnknownSeasonRepairOnce(ctx, logger, jellyfinClient, db, batchSize, cooldown)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					runUnknownSeasonRepairOnce(ctx, logger, jellyfinClient, db, batchSize, cooldown)
				case <-ctx.Done():
					return
				}
			}
		})
		logger.Info("daemon", "Jellyfin unknown-season repair started",
			logging.F("interval", interval.String()),
			logging.F("batch_size", batchSize),
			logging.F("cooldown", cooldown.String()))
	}

	// Housekeeping engine + scheduler: detect cross-volume duplicates,
	// orphan source dirs, stuck syncs, etc., and drain the queued fix
	// tasks under bounded concurrency. See internal/housekeeping.
	var sched *scheduler.Scheduler
	if db != nil {
		hkCfg := housekeeping.DefaultConfig()
		hkCfg.TVLibraries = cfg.Libraries.TV
		hkCfg.MovieLibraries = cfg.Libraries.Movies
		hkCfg.WatchDirs = watchPaths
		hkEngine := housekeeping.NewEngine(hkCfg, db, logger)
		hkEngine.SetOpRegistry(controlServer.Registry())

		// Wire optional verifier (Jellyfin RemoteSearch + TMDB direct).
		// Either tier may be unavailable; the verifier degrades gracefully.
		hkVerifier := tmdb.NewVerifier(db, jellyfinClient, cfg.TMDB.APIKey)
		hkEngine.SetVerifier(hkVerifier)
		if jellyfinClient != nil {
			hkEngine.SetMediaRescanner(jellyfinClient)
		}
		hkEngine.SetPathTranslator(pathTranslator)

		// Wire verifier-driven movie name correction into the metadata reconciler.
		if metadataReconciler != nil && cfg.MetadataRecovery.CorrectionEnabled {
			if shouldWarnMissingTMDBCorrectionKey(cfg.MetadataRecovery.CorrectionEnabled, cfg.TMDB.APIKey) {
				logger.Warn("daemon",
					"movie name correction has no TMDB API key; direct canonical-title lookup is unavailable",
					logging.F("fix", "set [tmdb] api_key in config.toml"))
			}
			metadataReconciler.SetCorrector(&correctorAdapter{c: correction.NewCorrector(hkVerifier)})
			metadataReconciler.SetEnqueuer(&enqueuerAdapter{db: db})
		}

		sched = scheduler.New(db, logger)
		if err := sched.Register(scheduler.Job{
			Name:     "housekeeping.detect",
			Schedule: "@hourly",
			Run: func(ctx context.Context) (string, error) {
				res, err := hkEngine.Detect(ctx)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("enqueued=%d auto_dup=%d cross_volume=%d provider_identity=%d folder_rename=%d parser_drift=%d no_year=%d year_mismatch=%d verified_distinct=%d polluted=%d orphan=%d stuck_sync=%d",
					res.Enqueued, res.AutoDupes, res.CrossVolumeDupes, res.ProviderIdentityDupes, res.FolderRenames, res.ParserDriftRenames, res.NoYearMerges, res.YearMismatches, res.VerifiedDistinct, res.PollutedNames, res.OrphanSources, res.StuckSyncs), nil
			},
		}); err != nil {
			logger.Warn("daemon", "register housekeeping.detect failed", logging.F("error", err.Error()))
		}
		if err := sched.Register(scheduler.Job{
			Name:     "housekeeping.drain",
			Schedule: "@continuous",
			Run: func(ctx context.Context) (string, error) {
				if err := hkEngine.Drain(ctx); err != nil && err != context.Canceled {
					return "", err
				}
				return "", nil
			},
		}); err != nil {
			logger.Warn("daemon", "register housekeeping.drain failed", logging.F("error", err.Error()))
		}
		if err := registerLibrarySyncJob(sched, librarySync); err != nil {
			logger.Warn("daemon", "register library.sync failed", logging.F("error", err.Error()))
		}
		// Recovery: prior daemon may have died with rows still in 'running'
		// state (in-memory flag, not persisted). Clear them so the queue
		// can drain and the scheduler can re-fire continuous jobs.
		if n, err := db.RequeueStaleRunningTasks(); err != nil {
			logger.Warn("daemon", "requeue stale running tasks failed", logging.F("error", err.Error()))
		} else if n > 0 {
			logger.Info("daemon", "requeued stale housekeeping tasks", logging.F("count", n))
		}
		if n, err := db.ClearAllRunningJobs(); err != nil {
			logger.Warn("daemon", "clear stale scheduled job running flags failed", logging.F("error", err.Error()))
		} else if n > 0 {
			logger.Info("daemon", "cleared stale scheduled job running flags", logging.F("count", n))
		}

		startBackground("scheduler", func() {
			sched.Run(ctx)
		})

		controlServer.Register(daemonipc.CmdJobsList, jobsListHandler(db))
		controlServer.Register(daemonipc.CmdJobRun, jobRunHandler(sched, ctx))
		controlServer.Register(daemonipc.CmdJobStop, jobStopHandler(sched))
		controlServer.Register(daemonipc.CmdJobUpdate, jobUpdateHandler(db))
		controlServer.Register(daemonipc.CmdTasksList, tasksListHandler(db))
		controlServer.Register(daemonipc.CmdTaskRetry, taskRetryHandler(db))
		controlServer.Register(daemonipc.CmdTaskCancel, taskCancelHandler(db))
		controlServer.Register(daemonipc.CmdVerifyFlagged, verifyFlaggedHandler(hkEngine))
		controlServer.Register(daemonipc.CmdTaskGet, taskGetHandler(db))
		controlServer.Register(daemonipc.CmdTasksBulk, tasksBulkHandler(db))
		controlServer.Register(daemonipc.CmdTasksPurge, tasksPurgeHandler(db))
		controlServer.Register(daemonipc.CmdTaskVerify, taskVerifyHandler(hkEngine))
		controlServer.Register(daemonipc.CmdTaskGroup, taskGroupHandler(db))
		controlServer.Register(daemonipc.CmdTaskApprove, taskApproveHandler(db))
		logger.Info("daemon", "Scheduler + housekeeping engine started")
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	startService("watcher", w.Start)
	startService("health server", healthServer.Start)
	startService("periodic scanner", func() error {
		return periodicScanner.Start(ctx)
	})

	shutdownServices := func() {
		healthServer.SetHealthy(false)

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()

		cancel()
		if err := healthServer.Shutdown(shutdownCtx); err != nil {
			logger.Warn("daemon", "health server shutdown failed", logging.F("error", err.Error()))
		}
		if err := w.Close(); err != nil {
			logger.Warn("daemon", "watcher close failed", logging.F("error", err.Error()))
		}
		handler.Shutdown()

		done := make(chan struct{})
		go func() {
			if sched != nil {
				sched.Shutdown()
			}
			serviceWG.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-shutdownCtx.Done():
			logger.Warn("daemon", "shutdown timed out before all services stopped")
		}
	}

	select {
	case sig := <-sigChan:
		logger.Info("daemon", "Received shutdown signal", logging.F("signal", sig.String()))
		shutdownServices()
		return nil

	case err := <-errChan:
		shutdownServices()
		if err != nil {
			return fmt.Errorf("service error: %w", err)
		}
		return nil

	case <-ctx.Done():
		shutdownServices()
		return nil
	}
}

func labelComparisonName(item *jellyfin.Item) string {
	if item == nil {
		return ""
	}
	if strings.EqualFold(item.Type, "Episode") && strings.TrimSpace(item.SeriesName) != "" {
		return item.SeriesName
	}
	return item.Name
}

func shouldWarnMissingTMDBCorrectionKey(correctionEnabled bool, apiKey string) bool {
	return correctionEnabled && strings.TrimSpace(apiKey) == ""
}

func resolveHealthAddr(configured, flagValue string, flagChanged bool) string {
	if flagChanged || configured == "" {
		return flagValue
	}
	return configured
}

func configureControlSocketAccess(s *daemonipc.Server) error {
	u, err := user.Lookup(paths.ActualUser())
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return err
	}

	s.AddAllowedPeerUID(uid)
	if os.Geteuid() == 0 {
		s.SetSocketOwner(uid, gid)
	}
	return nil
}

func newInstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Install plex2jellyfin-daemon as a systemd service",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Println("To install plex2jellyfin-daemon as a systemd service:")
			fmt.Println()
			fmt.Println("1. Copy the binary:")
			fmt.Println("   sudo cp plex2jellyfin-daemon /usr/local/bin/")
			fmt.Println()
			fmt.Println("2. Copy the service file:")
			fmt.Println("   sudo cp plex2jellyfin-daemon.service /etc/systemd/system/")
			fmt.Println()
			fmt.Println("3. Reload systemd:")
			fmt.Println("   sudo systemctl daemon-reload")
			fmt.Println()
			fmt.Println("4. Enable and start:")
			fmt.Println("   sudo systemctl enable plex2jellyfin-daemon")
			fmt.Println("   sudo systemctl start plex2jellyfin-daemon")
			fmt.Println()
			fmt.Println("5. Check status:")
			fmt.Println("   sudo systemctl status plex2jellyfin-daemon")
			fmt.Println("   journalctl -u plex2jellyfin-daemon -f")
		},
	}
}

func runMetadataReconcileOnce(ctx context.Context, logger *logging.Logger, reconciler *jellyfin.MetadataReconciler, batchSize int) {
	summary, err := reconciler.RunPassive(ctx, batchSize, nil)
	if err != nil {
		logger.Warn("daemon", "Jellyfin metadata reconciler error", logging.F("error", err.Error()))
		return
	}
	if summary.Checked > 0 || summary.Errors > 0 {
		logger.Info("daemon", "Jellyfin metadata reconciliation completed",
			logging.F("checked", summary.Checked),
			logging.F("identified", summary.Identified),
			logging.F("errors", summary.Errors))
	}
}

func runMetadataRepairOnce(ctx context.Context, logger *logging.Logger, reconciler *jellyfin.MetadataReconciler, batchSize int) {
	summary, err := reconciler.RunRepair(ctx, batchSize, nil)
	if err != nil {
		logger.Warn("daemon", "Jellyfin metadata repair error", logging.F("error", err.Error()))
		return
	}
	if summary.Checked > 0 || summary.Repaired > 0 || summary.Errors > 0 {
		logger.Info("daemon", "Jellyfin metadata repair completed",
			logging.F("checked", summary.Checked),
			logging.F("repaired", summary.Repaired),
			logging.F("skipped", summary.Skipped),
			logging.F("errors", summary.Errors))
	}
}

func runUnknownSeasonRepairOnce(ctx context.Context, logger *logging.Logger, client *jellyfin.Client, store jellyfin.UnknownSeasonRefreshStore, batchSize int, cooldown time.Duration) {
	report, err := client.RepairUnknownSeasons(ctx, "", batchSize, false, store, cooldown)
	if err != nil {
		logger.Warn("daemon", "Jellyfin unknown-season repair error", logging.F("error", err.Error()))
		return
	}
	if report.Audit.Total > 0 || report.Errors > 0 || report.Refreshed > 0 {
		logger.Info("daemon", "Jellyfin unknown-season repair completed",
			logging.F("unknown_seasons", report.Audit.Total),
			logging.F("refresh_repairable", report.Audit.RefreshRepairableSeasons),
			logging.F("folder_context", report.Audit.FolderContext),
			logging.F("mixed_review", report.Audit.MixedReview),
			logging.F("manual_unknown", report.Audit.ManualUnknown),
			logging.F("refreshed", report.Refreshed),
			logging.F("skipped", report.Skipped),
			logging.F("errors", report.Errors))
	}
}

func isMediaFile(path string) bool {
	return video.IsVideo(path)
}

// performInitialScan walks through all watch directories and processes any existing media files
func performInitialScan(handler *daemon.MediaHandler, watchPaths []string, logger *logging.Logger) error {
	totalProcessed := 0
	totalErrors := 0

	for _, watchPath := range watchPaths {
		logger.Info("daemon", "Scanning directory for existing files", logging.F("path", watchPath))

		err := filepath.Walk(watchPath, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				logger.Warn("daemon", "Directory inaccessible during scan",
					logging.F("path", path),
					logging.F("error", err.Error()),
					logging.F("suggestion", "Check permissions: chown $USER:media "+path))
				return nil // Continue scanning other directories
			}

			if !info.IsDir() && handler.IsMediaFile(path) {
				logger.Info("daemon", "Processing existing file", logging.F("file", filepath.Base(path)))

				// Create a file event for the existing file
				event := watcher.FileEvent{
					Type: watcher.EventScan,
					Path: path,
				}

				if err := handler.HandleFileEvent(event); err != nil {
					logger.Error("daemon", "Failed to process existing file", err, logging.F("file", path))
					totalErrors++
				} else {
					totalProcessed++
				}
			}

			return nil
		})

		if err != nil {
			logger.Warn("daemon", "Error scanning directory", logging.F("path", watchPath), logging.F("error", err.Error()))
		}
	}

	logger.Info("daemon", "Initial scan summary",
		logging.F("processed", totalProcessed),
		logging.F("errors", totalErrors))

	return nil
}

func newUninstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Uninstall plex2jellyfin-daemon systemd service",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Println("To uninstall plex2jellyfin-daemon:")
			fmt.Println()
			fmt.Println("1. Stop and disable:")
			fmt.Println("   sudo systemctl stop plex2jellyfin-daemon")
			fmt.Println("   sudo systemctl disable plex2jellyfin-daemon")
			fmt.Println()
			fmt.Println("2. Remove files:")
			fmt.Println("   sudo rm /etc/systemd/system/plex2jellyfin-daemon.service")
			fmt.Println("   sudo rm /usr/local/bin/plex2jellyfin-daemon")
			fmt.Println()
			fmt.Println("3. Reload systemd:")
			fmt.Println("   sudo systemctl daemon-reload")
		},
	}
}

// correctorAdapter bridges correction.Corrector to jellyfin.MovieCorrector.
type correctorAdapter struct {
	c *correction.Corrector
}

func (a *correctorAdapter) Decide(ctx context.Context, currentTitle, year string) jellyfin.CorrectionDecision {
	d := a.c.Decide(ctx, currentTitle, year)
	return jellyfin.CorrectionDecision{
		Action:   d.Action,
		NewTitle: d.NewTitle,
		NewYear:  d.NewYear,
		TmdbID:   d.TmdbID,
		Reason:   d.Reason,
	}
}

// enqueuerAdapter bridges db.EnqueueHousekeepingTask to jellyfin.CorrectionEnqueuer.
type enqueuerAdapter struct {
	db *database.MediaDB
}

func (a *enqueuerAdapter) EnqueueVerifierRename(parseDecisionID int64, srcPath, dstPath, newTitle, newYear, tmdbID string) error {
	_, err := a.db.EnqueueHousekeepingTask("metadata.correction", database.TaskKindVerifierRename, map[string]any{
		"parse_decision_id": parseDecisionID,
		"src_path":          srcPath,
		"dst_path":          dstPath,
		"new_title":         newTitle,
		"new_year":          newYear,
		"tmdb_id":           tmdbID,
	}, 70)
	return err
}
