// cmd/installer/types.go
package main

import (
	"context"
	"os"
	"time"

	configpkg "github.com/Nomadcxx/plex2jellyfin/internal/config"
	"github.com/Nomadcxx/plex2jellyfin/internal/jellyfin"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
)

// Installation steps (grouped flow)
type installStep int

const (
	stepWelcome installStep = iota
	stepPaths
	stepPlacement
	stepIntegrationsSonarr
	stepIntegrationsRadarr
	stepIntegrationsJellyfin
	stepIntegrationsAI
	stepSystemPermissions
	stepSystemService
	stepSystemWeb
	stepConfirm
	stepUninstallConfirm // Confirm uninstall and choose to delete config/db
	stepInstalling
	stepScanning // Library scan with progress
	stepComplete
)

// Task status
type taskStatus int

const (
	statusPending taskStatus = iota
	statusRunning
	statusComplete
	statusFailed
	statusSkipped
)

// WatchFolder represents a configurable watch folder
type WatchFolder struct {
	Label   string // Freeform label: "TV Shows", "Movies", "Torrents", etc.
	Type    string // Underlying type: "tv" or "movies"
	Paths   string // Comma-separated paths
	Seeding bool   // Completed-download root: sources stay in place for the torrent client
}

// AI detection state
type aiState int

const (
	aiStateUnknown aiState = iota
	aiStateNotInstalled
	aiStateNotRunning
	aiStateNoModels
	aiStateReady
)

// Installation task
type installTask struct {
	name         string
	description  string
	execute      func(*model) error
	optional     bool
	status       taskStatus
	subTasks     []installSubTask
	currentSub   int
	errorDetails *errorInfo
}

type installSubTask struct {
	name   string
	status taskStatus
}

type errorInfo struct {
	message string
	command string
	logFile string
}

// Main model
type model struct {
	step             installStep
	tasks            []installTask
	postScanTasks    []installTask // Tasks to run after scanning (systemd setup, start service)
	currentTaskIndex int
	width            int
	height           int
	spinner          spinner.Model
	errors           []string
	uninstallMode    bool
	updateMode       bool
	selectedOption   int
	debugMode        bool
	logFile          *os.File

	// Animations
	beams  *BeamsTextEffect
	ticker *TypewriterTicker

	// Text inputs
	inputs       []textinput.Model
	focusedInput int

	// Watch folders (dynamic)
	watchFolders       []WatchFolder
	watchFolderFocused int // Which folder entry is focused

	// Library paths
	tvLibraryPaths    string
	movieLibraryPaths string

	// Sonarr configuration
	sonarrEnabled bool
	sonarrURL     string
	sonarrAPIKey  string
	sonarrTested  bool
	sonarrVersion string
	sonarrTesting bool

	// Radarr configuration
	radarrEnabled bool
	radarrURL     string
	radarrAPIKey  string
	radarrTested  bool
	radarrVersion string
	radarrTesting bool

	// Jellyfin configuration
	jellyfinEnabled   bool
	jellyfinURL       string
	jellyfinAPIKey    string
	webhookSecret     string
	jellyfinTested    bool
	jellyfinVersion   string
	jellyfinTesting   bool
	pathMappings      []configpkg.JellyfinPathMapping
	jellyfinUnmapped  []string
	jellyfinFolders   []jellyfin.VirtualFolder
	pathMappingsError string

	// AI configuration
	aiEnabled            bool
	aiState              aiState
	aiOllamaURL          string
	aiModels             []string
	aiModelIndex         int
	aiModel              string
	aiFallbackModelIndex int // -1 = none
	aiFallbackModel      string
	aiTesting            bool
	aiTestResult         string
	aiPromptTesting      bool
	aiPromptResult       string

	// Permissions
	permUser     string
	permGroup    string
	permFileMode string
	permDirMode  string

	// Systemd service
	serviceEnabled  bool
	serviceStartNow bool
	scanFrequency   int // 0=5m, 1=10m, 2=30m, 3=hourly, 4=daily
	placementPolicy int // index into placementOptions; 0 is the default
	webEnabled      bool
	webStartNow     bool
	webPort         string

	// Companion plugin (fresh install)
	pluginInstall     bool   // consent: install the plugin via Jellyfin's package API
	pluginRestart     bool   // consent: restart Jellyfin so the plugin loads
	pluginDaemonURL   string // callback URL pushed to the plugin
	callbackURLEdited bool   // user manually edited the callback URL field
	pluginState       *pluginRunState

	// Shared across bubbletea model copies (same rationale as pluginState).
	serviceState *serviceRunState

	// Paths-step validation message (media pair / overlap).
	pathsError string

	// Installation detection
	existingDBDetected bool
	existingDBPath     string
	forceWizard        bool
	daemonWasRunning   bool
	keepDatabase       bool
	keepConfig         bool

	// Context for cancellation
	ctx    context.Context
	cancel context.CancelFunc

	// Scan progress
	scanProgress ScanProgress
	scanResult   *ScanResult
	scanStats    *ScanStats
	scanCancel   context.CancelFunc

	// Arr configuration issues
	arrIssues []ArrIssue

	// Timing config
	inputDelay time.Duration
}

// pluginRunState is shared by pointer across bubbletea model copies so async
// task goroutines and later Update calls see one source of truth. Do NOT move
// these onto plain model fields: writes from executeTaskCmd goroutines to
// value-copied fields are lost (see stopRunningServices/daemonWasRunning for
// the failure mode this avoids).
type pluginRunState struct {
	loaded        bool   // plugin responded after install/restart
	listenerReady bool   // selected local callback listener started successfully
	outcome       string // "skipped", "needs-restart", "unverified", "failed", "verified"
}

// serviceRunState tracks what the install pipeline actually wrote/started so
// the complete screen does not advertise units that were never installed.
type serviceRunState struct {
	daemonUnitWritten bool
	webUnitWritten    bool
	daemonStarted     bool
	webStarted        bool
	setupCompleted    bool
}

// ArrIssue represents a configuration issue found in Sonarr/Radarr.
type ArrIssue struct {
	Service  string // "sonarr", "radarr"
	Setting  string // "enableCompletedDownloadHandling", "renameEpisodes", etc.
	Current  string
	Expected string
	Severity string // "critical", "warning"
}

// ScanProgress tracks library scanning progress
type ScanProgress struct {
	FilesScanned   int
	CurrentPath    string
	LibrariesDone  int
	LibrariesTotal int
	ErrorCount     int
}

// ScanResult holds the final scan results
type ScanResult struct {
	FilesScanned int
	FilesAdded   int
	Duration     time.Duration
	Errors       []error
}

// ScanStats holds database statistics after scan
type ScanStats struct {
	TVShows         int
	Movies          int
	DuplicateGroups int
}

// Messages
type taskCompleteMsg struct {
	index   int
	success bool
	err     string
	cmdErr  *CommandError // Rich error details from command execution
}

type subTaskUpdateMsg struct {
	parentIndex int
	subIndex    int
	status      taskStatus
}

type apiTestResultMsg struct {
	service  string // "sonarr", "radarr", "jellyfin", "ollama"
	success  bool
	version  string
	err      error
	folders  []jellyfin.VirtualFolder // jellyfin only
	unmapped []string                 // jellyfin only
}

type aiModelsMsg struct {
	models []string
	err    error
}

type aiPromptTestMsg struct {
	success  bool
	result   string
	duration time.Duration
	err      error
}

type tickMsg time.Time

// Scan messages
type scanStartMsg struct {
	cancel context.CancelFunc
}

type scanProgressMsg struct {
	progress ScanProgress
}

type scanCompleteMsg struct {
	result *ScanResult
	stats  *ScanStats
	err    error
}

type arrIssuesMsg struct {
	issues []ArrIssue
	err    error
}

type arrFixMsg struct {
	fixed int
	err   error
}

// Drive placement policies offered during onboarding, default first.
var placementOptions = []struct{ value, label, description string }{
	{"even_fill", "Even fill", "Keeps drives at similar fill levels (recommended)."},
	{"most_free", "Most free space", "Uses the drive with the most free gigabytes."},
	{"fill_in_order", "Fill in order", "Fills one drive before starting the next."},
}

// Scan frequency options
var scanFrequencyOptions = []string{
	"Every 5 minutes",
	"Every 10 minutes",
	"Every 30 minutes",
	"Hourly",
	"Every 24 hours",
}
