package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentworkforce/relayfile/internal/delegatedauth"
	"github.com/agentworkforce/relayfile/internal/jitter"
	"github.com/agentworkforce/relayfile/internal/mountlease"
	"github.com/agentworkforce/relayfile/internal/mountscope"
	"github.com/agentworkforce/relayfile/internal/mountstate"
	"github.com/agentworkforce/relayfile/internal/mountsync"
	"github.com/agentworkforce/relayfile/internal/relayfile"
	"github.com/agentworkforce/relayfile/internal/safefs"
	"github.com/agentworkforce/relayfile/internal/writeback"
	"github.com/fsnotify/fsnotify"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

const (
	relayfileDefaultVersion                   = "0.10.17"
	defaultServerURL                          = "https://file.agentrelay.com"
	defaultCloudAPIURL                        = "https://agentrelay.com/cloud"
	defaultRelaycastAPIURL                    = "https://gateway.relaycast.dev"
	minAgentRelayCLIVersion                   = "8.7.0"
	messagingOnlyRelayfileWorkspaceNameSuffix = " (Relayfile)"
	configDirName                             = ".relayfile"
	defaultMountMode                          = "poll"
	defaultMountInterval                      = 30 * time.Second
	defaultEventSilenceThreshold              = 24 * time.Hour
	setupIntentPrintedEnv                     = "RELAYFILE_NPM_SETUP_INTENT_PRINTED"
	defaultSetupLocalDir                      = "./relayfile-mount"
	minMountPollInterval                      = 5 * time.Second
	defaultMountTimeout                       = 15 * time.Second
)

const setupIntent = "Relayfile setup. This signs you in, connects an integration, and prepares a local VFS mount."

// programNameEnv lets a host that mounts this binary say how users reach it.
//
// `agent-relay file <cmd>` runs this binary through @relayfile/sdk's Relay CLI
// surface. Someone who arrived that way installed `agent-relay`, not
// `relayfile`, so telling them to "run relayfile login" sends them to a binary
// they do not have. The surface sets this; direct users leave it unset and see
// the name they actually typed.
const programNameEnv = "RELAYFILE_PROGRAM_NAME"

// programName is how the user invokes this binary, for messages that instruct
// them to run something. Defaults to the binary's own name.
func programName() string {
	if name := strings.TrimSpace(os.Getenv(programNameEnv)); name != "" {
		return name
	}
	return "relayfile"
}

var relayfileVersion = relayfileDefaultVersion

var relayIntegrationBindingsMu sync.Mutex

var agentRelayWorkspaceKeyInResolverError = regexp.MustCompile(`(?:[?&]key=|/api/v1/workspaces/)(rk_live_[A-Za-z0-9_-]+)`)
var usableAgentRelayWorkspaceKeyPattern = regexp.MustCompile(`^rk_live_[A-Za-z0-9_-]+$`)

// defaultJoinScopes are the scopes minted for every delegated-credential
// workspace join. ops:read is required for writeback op-status polling
// (/v1/workspaces/{id}/ops/{opId}); sync:trigger is required for
// server-side reconcile kicks. Both must be present on every credential
// so narrow prior credentials cannot silently break a subset of providers.
var defaultJoinScopes = []string{"fs:read", "fs:write", "ops:read", "sync:trigger"}
var defaultInspectScopes = []string{"relayfile:fs:read:*"}

type credentials struct {
	Server    string `json:"server"`
	Token     string `json:"token"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type cloudCredentials struct {
	APIURL               string `json:"apiUrl"`
	AccessToken          string `json:"accessToken"`
	AccessTokenExpiresAt string `json:"accessTokenExpiresAt,omitempty"`
	UpdatedAt            string `json:"updatedAt,omitempty"`
}

type agentRelayActiveWorkspace struct {
	ID                       string            `json:"id"`
	Name                     string            `json:"name"`
	Key                      string            `json:"key"`
	Slug                     string            `json:"slug"`
	CloudWorkspaceID         string            `json:"cloudWorkspaceId"`
	RelayfileWorkspaceID     string            `json:"relayfileWorkspaceId"`
	RelaycastWorkspaceID     string            `json:"relaycastWorkspaceId"`
	RelayauthWorkspaceID     string            `json:"relayauthWorkspaceId"`
	OrganizationID           string            `json:"organizationId"`
	URLs                     map[string]string `json:"urls"`
	RelayfileURL             string            `json:"relayfileUrl"`
	RelayfileURLAlternateKey string            `json:"relayfileURL"`
}

type agentRelayMessagingOnlyWorkspaceError struct {
	Name string
}

func (e *agentRelayMessagingOnlyWorkspaceError) Error() string {
	name := strings.TrimSpace(e.Name)
	setupCommand := programName() + " setup --workspace <name>"
	workspaceLabel := "active Agent Relay workspace"
	if name != "" {
		setupCommand = programName() + " setup --workspace " + strconv.Quote(name)
		workspaceLabel = "Agent Relay workspace " + strconv.Quote(name)
	}
	return fmt.Sprintf(
		"%s is messaging-only (Relaycast-only) and is not Relayfile-backed. Run `%s` to create a separate Relayfile-backed workspace, or rerun `%s login --provision-messaging-only` to provision one automatically. The messaging workspace and its key will remain unchanged.",
		workspaceLabel,
		setupCommand,
		programName(),
	)
}

type agentRelayInvalidWorkspaceKeyError struct{}

func (*agentRelayInvalidWorkspaceKeyError) Error() string {
	return fmt.Sprintf("the active Agent Relay workspace key is invalid or unknown: Cloud could not resolve it and Relaycast rejected it. Run `agent-relay workspace list`, switch to a valid workspace with `agent-relay workspace switch <name>`, or create a Relayfile-backed workspace with `%s setup --workspace <name>`.", programName())
}

type workspaceCatalog struct {
	Default    string            `json:"default,omitempty"`
	Workspaces []workspaceRecord `json:"workspaces"`
}

type workspaceRecord struct {
	Name             string                `json:"name"`
	ID               string                `json:"id,omitempty"`
	RelayWorkspaceID string                `json:"relayWorkspaceId,omitempty"`
	CreatedAt        string                `json:"createdAt"`
	LastUsedAt       string                `json:"lastUsedAt,omitempty"`
	LocalDir         string                `json:"localDir,omitempty"`
	Server           string                `json:"server,omitempty"`
	CloudAPIURL      string                `json:"cloudApiUrl,omitempty"`
	AgentName        string                `json:"agentName,omitempty"`
	Scopes           []string              `json:"scopes,omitempty"`
	Timezone         string                `json:"timezone,omitempty"`
	RemotePaths      []string              `json:"remotePaths,omitempty"`
	LocalLayout      string                `json:"localLayout,omitempty"`
	MountStateFile   string                `json:"mountStateFile,omitempty"`
	MountStateDir    string                `json:"mountStateDir,omitempty"`
	MountKind        string                `json:"mountKind,omitempty"`
	Views            []workspaceViewRecord `json:"views,omitempty"`
	mountStateSet    bool
}

// workspaceViewRecord is a local projection of a subtree from the one
// canonical workspace mirror. A view is intentionally not another mirror:
// its local directory is a symlink into LocalDir, so one daemon retains sole
// ownership of the watcher, event cursor, private state, and durable outbox.
type workspaceViewRecord struct {
	RemotePath string `json:"remotePath"`
	LocalDir   string `json:"localDir"`
	CreatedAt  string `json:"createdAt,omitempty"`
}

type apiClient struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

type bulkWriteRequest struct {
	Files []bulkWriteFile `json:"files"`
}

type bulkWriteFile struct {
	Path            string           `json:"path"`
	ContentType     string           `json:"contentType"`
	Content         string           `json:"content"`
	Encoding        string           `json:"encoding,omitempty"`
	ContentIdentity *contentIdentity `json:"contentIdentity,omitempty"`
	WritebackIntent string           `json:"writebackIntent,omitempty"`
}

type bulkWriteResponse struct {
	Written       int               `json:"written"`
	ErrorCount    int               `json:"errorCount"`
	Errors        []bulkWriteError  `json:"errors"`
	Results       []bulkWriteResult `json:"results,omitempty"`
	CorrelationID string            `json:"correlationId"`
}

type bulkWriteResult struct {
	Path            string           `json:"path"`
	Revision        string           `json:"revision"`
	ContentType     string           `json:"contentType,omitempty"`
	OpID            string           `json:"opId,omitempty"`
	ContentIdentity *contentIdentity `json:"contentIdentity,omitempty"`
	Writeback       *struct {
		Provider string `json:"provider,omitempty"`
		State    string `json:"state,omitempty"`
	} `json:"writeback,omitempty"`
}

type bulkWriteError struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type writeQueuedResponse struct {
	OpID           string `json:"opId"`
	Status         string `json:"status"`
	TargetRevision string `json:"targetRevision"`
	Writeback      struct {
		Provider string `json:"provider"`
		State    string `json:"state"`
	} `json:"writeback"`
}

type contentIdentity struct {
	Kind       string `json:"kind"`
	Key        string `json:"key"`
	TTLSeconds int    `json:"ttlSeconds,omitempty"`
}

type syncStatusResponse struct {
	WorkspaceID string               `json:"workspaceId"`
	Providers   []syncProviderStatus `json:"providers"`
}

type treeResponse struct {
	Path       string      `json:"path"`
	Entries    []treeEntry `json:"entries"`
	NextCursor *string     `json:"nextCursor"`
}

type treeEntry struct {
	Path             string `json:"path"`
	Type             string `json:"type"`
	Revision         string `json:"revision"`
	Provider         string `json:"provider,omitempty"`
	ProviderObjectID string `json:"providerObjectId,omitempty"`
	Size             *int64 `json:"size,omitempty"`
	UpdatedAt        string `json:"updatedAt,omitempty"`
}

type syncProviderStatus struct {
	Provider              string         `json:"provider"`
	Status                string         `json:"status"`
	Ready                 bool           `json:"ready,omitempty"`
	Cursor                *string        `json:"cursor"`
	WatermarkTs           *string        `json:"watermarkTs"`
	LagSeconds            int            `json:"lagSeconds"`
	LastError             *string        `json:"lastError"`
	FailureCodes          map[string]int `json:"failureCodes"`
	DeadLetteredEnvelopes int            `json:"deadLetteredEnvelopes"`
	DeadLetteredOps       int            `json:"deadLetteredOps"`
	WebhookHealthy        *bool          `json:"webhookHealthy,omitempty"`
}

type syncIngressStatusResponse struct {
	WorkspaceID          string                               `json:"workspaceId"`
	QueueDepth           int                                  `json:"queueDepth"`
	PendingTotal         int                                  `json:"pendingTotal"`
	DeadLetterTotal      int                                  `json:"deadLetterTotal"`
	DeadLetterByProvider map[string]int                       `json:"deadLetterByProvider"`
	AcceptedTotal        int                                  `json:"acceptedTotal"`
	DroppedTotal         int                                  `json:"droppedTotal"`
	DedupedTotal         int                                  `json:"dedupedTotal"`
	CoalescedTotal       int                                  `json:"coalescedTotal"`
	SuppressedTotal      int                                  `json:"suppressedTotal"`
	StaleTotal           int                                  `json:"staleTotal"`
	IngressByProvider    map[string]syncIngressProviderStatus `json:"ingressByProvider"`
}

type syncIngressProviderStatus struct {
	AcceptedTotal           int `json:"acceptedTotal"`
	DroppedTotal            int `json:"droppedTotal"`
	DedupedTotal            int `json:"dedupedTotal"`
	CoalescedTotal          int `json:"coalescedTotal"`
	PendingTotal            int `json:"pendingTotal"`
	OldestPendingAgeSeconds int `json:"oldestPendingAgeSeconds"`
	SuppressedTotal         int `json:"suppressedTotal"`
	StaleTotal              int `json:"staleTotal"`
}

type exportedFile struct {
	Path        string `json:"path"`
	Revision    string `json:"revision"`
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
	Encoding    string `json:"encoding,omitempty"`
	LastEdited  string `json:"lastEditedAt,omitempty"`
}

type readFileResponse struct {
	Path             string            `json:"path"`
	Revision         string            `json:"revision"`
	ContentType      string            `json:"contentType"`
	Content          string            `json:"content"`
	Encoding         string            `json:"encoding,omitempty"`
	Provider         string            `json:"provider,omitempty"`
	ProviderObjectID string            `json:"providerObjectId,omitempty"`
	LastEdited       string            `json:"lastEditedAt,omitempty"`
	Semantics        map[string]any    `json:"semantics,omitempty"`
	Properties       map[string]string `json:"properties,omitempty"`
}

type adminWorkspaceList struct {
	WorkspaceIDs []string        `json:"workspaceIds"`
	Workspaces   json.RawMessage `json:"workspaces"`
}

type cloudWorkspaceCreateRequest struct {
	Name string `json:"name,omitempty"`
}

type cloudWorkspaceCreateResponse struct {
	WorkspaceID  string `json:"workspaceId"`
	RelayfileURL string `json:"relayfileUrl,omitempty"`
	CreatedAt    string `json:"createdAt,omitempty"`
	Name         string `json:"name,omitempty"`
}

type cloudWorkspaceResolveResponse struct {
	CloudWorkspaceID     string `json:"cloudWorkspaceId"`
	RelayfileWorkspaceID string `json:"relayfileWorkspaceId"`
	Provisioned          bool   `json:"provisioned"`
}

type cloudWorkspaceSummary struct {
	ID   string `json:"id"`
	Slug string `json:"slug,omitempty"`
	Name string `json:"name,omitempty"`
}

type cloudWorkspaceListResponse struct {
	Workspaces []cloudWorkspaceSummary `json:"workspaces"`
}

type cloudRelayfileDelegatedTokenRequest struct {
	AgentName string   `json:"agentName,omitempty"`
	Scopes    []string `json:"scopes,omitempty"`
}

type cloudConnectSessionRequest struct {
	AllowedIntegrations []string `json:"allowedIntegrations,omitempty"`
	RequestedBackend    string   `json:"requestedBackend,omitempty"`
}

type cloudConnectSessionResponse struct {
	Token                string `json:"token,omitempty"`
	ExpiresAt            string `json:"expiresAt,omitempty"`
	ConnectLink          string `json:"connectLink,omitempty"`
	ConnectionID         string `json:"connectionId,omitempty"`
	Backend              string `json:"backend,omitempty"`
	BackendIntegrationID string `json:"backendIntegrationId,omitempty"`
}

type cloudIntegrationReadyResponse struct {
	Ready               bool   `json:"ready"`
	Provider            string `json:"provider,omitempty"`
	ConnectionID        string `json:"connectionId,omitempty"`
	State               string `json:"state,omitempty"`
	ConfigKey           string `json:"configKey,omitempty"`
	CurrentConnectionID string `json:"currentConnectionId,omitempty"`
	ConnectionMatched   *bool  `json:"connectionMatched,omitempty"`
	OAuth               *struct {
		Connected   bool   `json:"connected"`
		ConnectedAt string `json:"connectedAt,omitempty"`
		LastAuthAt  string `json:"lastAuthAt,omitempty"`
	} `json:"oauth,omitempty"`
}

type cloudIntegrationCatalogResponse struct {
	Providers []integrationCatalogEntry `json:"providers"`
	Version   string                    `json:"version,omitempty"`
}

type integrationCatalogEntry struct {
	ID          string   `json:"id"`
	DisplayName string   `json:"displayName,omitempty"`
	ConfigKey   string   `json:"configKey,omitempty"`
	VFSRoot     string   `json:"vfsRoot,omitempty"`
	Deprecated  bool     `json:"deprecated,omitempty"`
	Backend     string   `json:"backend,omitempty"`
	Backends    []string `json:"backends,omitempty"`
	Sources     []string `json:"sources,omitempty"`
	AuthMode    string   `json:"authMode,omitempty"`
	Categories  []string `json:"categories,omitempty"`
	Docs        string   `json:"docs,omitempty"`
	// Events is published by the cloud catalog; absent on older catalogs and
	// on fallbackIntegrationCatalog, which stays metadata-only.
	Events        []integrationCatalogEvent `json:"events,omitempty"`
	EventsSource  string                    `json:"eventsSource,omitempty"`
	EventsVersion string                    `json:"eventsVersion,omitempty"`
	EventsBackend string                    `json:"eventsBackend,omitempty"`
}

type cloudIntegrationListEntry struct {
	Provider string `json:"provider"`
	// Name is the service-account slot name; empty for the default
	// connection. Older Cloud deployments omit it entirely.
	Name           string `json:"name,omitempty"`
	Status         string `json:"status,omitempty"`
	LagSeconds     int    `json:"lagSeconds,omitempty"`
	LastEventAt    string `json:"lastEventAt,omitempty"`
	ConnectionID   string `json:"connectionId,omitempty"`
	WebhookHealthy *bool  `json:"webhookHealthy,omitempty"`
	Deprecated     bool   `json:"deprecated,omitempty"`
}

type syncStateFile struct {
	WorkspaceID                  string              `json:"workspaceId"`
	RemoteRoot                   string              `json:"remoteRoot,omitempty"`
	Mode                         string              `json:"mode"`
	Status                       string              `json:"status,omitempty"`
	LastReconcileAt              string              `json:"lastReconcileAt,omitempty"`
	LastSuccessfulReconcileAt    string              `json:"lastSuccessfulReconcileAt,omitempty"`
	LastEventAt                  string              `json:"lastEventAt,omitempty"`
	IntervalMs                   int64               `json:"intervalMs"`
	Providers                    []syncStateProvider `json:"providers,omitempty"`
	PendingWriteback             int                 `json:"pendingWriteback"`
	PendingConflicts             int                 `json:"pendingConflicts"`
	DeniedPaths                  int                 `json:"deniedPaths"`
	FailedWritebacks             uint64              `json:"failedWritebacks"`
	StallReason                  string              `json:"stallReason,omitempty"`
	LastError                    *statusError        `json:"lastError,omitempty"`
	IncrementalReadNotReadySince map[string]string   `json:"incrementalReadNotReadySince,omitempty"`
	Daemon                       *syncStateDaemon    `json:"daemon,omitempty"`
	// Guards surfaces defensive-guard telemetry from the in-process
	// mountsync state. Existing consumers can ignore the field; it is
	// additive and uses omitempty. Counters come from .relay/state.json.
	Guards *syncStateGuards `json:"guards,omitempty"`
	// Bootstrap mirrors the in-progress full-tree bootstrap state from
	// .relay/state.json so `relayfile status` can show progress instead of
	// a misleading stall. Additive/omitempty; nil when not bootstrapping.
	Bootstrap *syncStateBootstrap `json:"bootstrap,omitempty"`
	// EventListener is intentionally separate from LastEventAt: a quiet
	// workspace can be listened to successfully, while a disconnected listener
	// must not be reported as merely having no events.
	EventListener *syncStateEventListener `json:"eventListener,omitempty"`
}

type syncStateEventListener struct {
	Mode            string `json:"mode"`
	Status          string `json:"status"`
	HeartbeatAt     string `json:"heartbeatAt,omitempty"`
	LastConnectedAt string `json:"lastConnectedAt,omitempty"`
	LastAttemptAt   string `json:"lastAttemptAt,omitempty"`
	NextAttemptAt   string `json:"nextAttemptAt,omitempty"`
}

// syncStateBootstrap is the CLI-surface mirror of mountsync's public
// bootstrap status block.
type syncStateBootstrap struct {
	Phase                 string `json:"phase"`
	FilesSynced           int    `json:"filesSynced"`
	FilesTotal            int    `json:"filesTotal,omitempty"`
	StartedAt             string `json:"startedAt,omitempty"`
	CurrentPath           string `json:"currentPath,omitempty"`
	PageOffset            int    `json:"pageOffset,omitempty"`
	DirectoriesPending    int    `json:"directoriesPending,omitempty"`
	DirectoriesDiscovered int    `json:"directoriesDiscovered,omitempty"`
	StallCycles           int    `json:"stallCycles,omitempty"`
	StallLimit            int    `json:"stallLimit,omitempty"`
	Reason                string `json:"reason,omitempty"`
}

// syncStateGuards mirrors mountsync.telemetryCounters and the circuit
// breaker snapshot at the CLI status surface, so operators (and any
// scripted consumer of `relayfile status --json`) can see breaker state
// and guard activity without parsing the underlying .relay/state.json.
type syncStateGuards struct {
	SkippedOversizeWriteback uint64              `json:"skippedOversizeWriteback,omitempty"`
	DeniedRootTarget         uint64              `json:"deniedRootTarget,omitempty"`
	SnapshotDeleteBlocked    uint64              `json:"snapshotDeleteBlocked,omitempty"`
	CircuitOpenEvents        uint64              `json:"circuitOpenEvents,omitempty"`
	TombstonesPending        uint64              `json:"tombstonesPending,omitempty"`
	TombstonesConfirmed      uint64              `json:"tombstonesConfirmed,omitempty"`
	TombstonesAgedOut        uint64              `json:"tombstonesAgedOut,omitempty"`
	PathCollisionQuarantined uint64              `json:"pathCollisionQuarantined,omitempty"`
	LastAppliedRevision      string              `json:"lastAppliedRevision,omitempty"`
	Circuit                  *syncStateGuardCirc `json:"circuit,omitempty"`
}

type statusError struct {
	Kind       string `json:"kind"`
	StatusCode int    `json:"statusCode,omitempty"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"message"`
	At         string `json:"at"`
}

// syncStateGuardCirc is the JSON shape of the cloud-error circuit breaker
// state surfaced via status. Mirrors mountsync.CircuitState fields.
type syncStateGuardCirc struct {
	Open       bool   `json:"open"`
	OpenedAt   string `json:"openedAt,omitempty"`
	OpenEvents uint64 `json:"openEvents,omitempty"`
	Failures   int    `json:"failures,omitempty"`
	NextRetry  string `json:"nextRetry,omitempty"`
}

type syncStateProvider struct {
	Provider         string `json:"provider"`
	Status           string `json:"status"`
	LagSeconds       int    `json:"lagSeconds"`
	DeadLetteredOps  int    `json:"deadLetteredOps"`
	LastError        string `json:"lastError,omitempty"`
	LastEventAt      string `json:"lastEventAt,omitempty"`
	EventStatus      string `json:"eventStatus"`
	EventIdleSeconds int64  `json:"eventIdleSeconds"`
}

type syncStateDaemon struct {
	PID     int    `json:"pid,omitempty"`
	LogFile string `json:"logFile,omitempty"`
	PIDFile string `json:"pidFile,omitempty"`
}

type integrationConnectionState struct {
	Provider          string `json:"provider"`
	ProviderConfigKey string `json:"providerConfigKey,omitempty"`
	ConnectionID      string `json:"connectionId,omitempty"`
	Backend           string `json:"backend,omitempty"`
	ConnectedAt       string `json:"connectedAt,omitempty"`
	UpdatedAt         string `json:"updatedAt,omitempty"`
}

type relayIntegrationBinding struct {
	Provider                       string `json:"provider"`
	PathGlob                       string `json:"pathGlob"`
	Channel                        string `json:"channel"`
	WebhookID                      string `json:"webhookId"`
	WebhookToken                   string `json:"webhookToken"`
	SubscriptionID                 string `json:"subscriptionId,omitempty"`
	WebhookSubscriptionID          string `json:"webhookSubscriptionId,omitempty"`
	WebhookSubscriptionWorkspaceID string `json:"webhookSubscriptionWorkspaceId,omitempty"`
	CreatedAt                      string `json:"createdAt,omitempty"`
	UpdatedAt                      string `json:"updatedAt,omitempty"`
}

type relayIntegrationBindingStore struct {
	Bindings []relayIntegrationBinding `json:"bindings"`
}

type daemonPIDState struct {
	PID         int    `json:"pid"`
	Registered  bool   `json:"registered,omitempty"`
	WorkspaceID string `json:"workspaceId"`
	LocalDir    string `json:"localDir"`
	LogFile     string `json:"logFile"`
	StartedAt   string `json:"startedAt"`
	// Executable is the resolved path of the daemon binary. It lets
	// stop/restart confirm a recorded PID still belongs to a relayfile
	// daemon before signaling it, guarding against PID reuse.
	Executable string `json:"executable,omitempty"`
	// CheckpointConfig is the complete non-secret restart contract for this
	// daemon. It is copied into a private resume record before live migration;
	// bearer tokens are never persisted in argv or this catalog.
	CheckpointConfig *checkpointMountConfig `json:"checkpointConfig,omitempty"`
}

type mountDaemonProcess struct {
	PID     int
	Command string
	Source  string
}

type processCommandSnapshot struct {
	PID     int
	Command string
}

var listProcessCommands = defaultListProcessCommands

type apiError struct {
	StatusCode int
	Code       string
	Message    string
	// RetryAfter carries the parsed `Retry-After` response header when the
	// server returns 429 or 503. Zero means "no hint was provided" — callers
	// (in particular politePoll) should fall back to their own backoff
	// schedule in that case.
	RetryAfter time.Duration
}

func (e *apiError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("http %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("http %d %s: %s", e.StatusCode, e.Code, e.Message)
}

// parseRetryAfter parses an HTTP Retry-After header value. The spec allows
// either a delta-seconds integer or an HTTP-date; we accept both and return
// zero for anything we can't parse (callers treat zero as "use default
// backoff").
func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func main() {
	log.SetFlags(0)
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		exitCode := 1
		var coded interface{ ExitCode() int }
		if errors.As(err, &coded) {
			exitCode = coded.ExitCode()
		}
		os.Exit(exitCode)
	}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if wantsVersion(args) {
		fmt.Fprintln(stdout, relayfileVersion)
		return nil
	}
	if wantsHelp(args) {
		printHelpForArgs(args, stdout)
		return nil
	}
	if len(args) == 0 {
		return runSetupWithOptions(
			quickStartSetupArgs(),
			stdin,
			stdout,
			setupRunOptions{preserveExistingLocalDir: true},
		)
	}

	// Dispatch through the declared command table in commandspec.go so the
	// tree relayfile advertises (and that @relayfile/sdk/relay-cli snapshots
	// for `agent-relay file`) cannot drift from the tree it actually routes.
	if command, ok := lookupCommand(args[0]); ok {
		return command.dispatch(cliInvocation{
			args:   args[1:],
			stdin:  stdin,
			stdout: stdout,
			stderr: stderr,
		})
	}

	printUsage(stderr)
	return fmt.Errorf("unknown subcommand %q", args[0])
}

func quickStartSetupArgs() []string {
	workingDir, _ := os.Getwd()
	return quickStartSetupArgsForDir(workingDir, time.Now())
}

func quickStartSetupArgsForDir(workingDir string, now time.Time) []string {
	workspaceName := "relayfile-" + now.UTC().Format("20060102-150405")
	if base := strings.TrimSpace(filepath.Base(workingDir)); base != "" && base != "." && base != string(filepath.Separator) {
		workspaceName = base
	}
	return []string{
		"--provider", "github",
		"--workspace", workspaceName,
		"--local-dir", defaultSetupLocalDir,
	}
}

func wantsVersion(args []string) bool {
	return len(args) == 1 && (args[0] == "--version" || args[0] == "version")
}

func wantsHelp(args []string) bool {
	for _, arg := range args {
		if arg == "-h" || arg == "--help" {
			return true
		}
	}
	return false
}

func printHelpForArgs(args []string, stdout io.Writer) {
	if len(args) == 0 {
		printUsage(stdout)
		return
	}
	command := args[0]
	if command == "-h" || command == "--help" {
		printUsage(stdout)
		return
	}
	subcommand := ""
	if len(args) > 1 && !strings.HasPrefix(args[1], "-") {
		subcommand = args[1]
	}

	switch command {
	case "setup":
		fmt.Fprintf(stdout, "Usage: %s setup [--provider PROVIDER] [--backend BACKEND] [--workspace NAME] [--local-dir DIR]\n", programName())
	case "login":
		fmt.Fprintf(stdout, "Usage: %s login [--no-open] [--provision-messaging-only] [--api-key] [--server URL] [--token TOKEN]\n", programName())
	case "logout":
		fmt.Fprintf(stdout, "Usage: %s logout\n", programName())
	case "workspace":
		printWorkspaceUsage(stdout, subcommand)
	case "integration":
		printIntegrationUsage(stdout, subcommand)
	case "ops":
		printOpsUsage(stdout, subcommand)
	case "writeback":
		printWritebackUsage(stdout, subcommand)
	case "digest":
		printDigestUsage(stdout, subcommand)
	case "pull":
		fmt.Fprintf(stdout, "Usage: %s pull [--workspace NAME] [--provider PROVIDER] [--reason TEXT]\n", programName())
	case "mount", "start", "on":
		if subcommand == "checkpoint-seal" {
			fmt.Fprintf(stdout, "Usage: %s mount checkpoint-seal --root ABS_LOCAL_ROOT --lifecycle-id STABLE_ID --session ID --generation N [--timeout 30s] [--ttl 60s] --json\n", programName())
		} else if subcommand == "resume-seal" {
			fmt.Fprintf(stdout, "Usage: printf '{\"resumeId\":\"...\"}' | %s mount resume-seal --root ABS_LOCAL_ROOT [--timeout 60s] --json\n", programName())
		} else if subcommand == "verify-seal" {
			fmt.Fprintf(stdout, "Usage: printf '{\"verificationId\":\"...\",\"receipt\":{...}}' | %s mount verify-seal --root ABS_LOCAL_ROOT [--timeout 60s] --json\n", programName())
		} else if subcommand == "handback-seal" {
			fmt.Fprintf(stdout, "Usage: printf '{\"handbackId\":\"...\",\"consumerIdempotencyKey\":\"...\",\"receipt\":{...}}' | %s mount handback-seal --root ABS_LOCAL_ROOT [--timeout 60s] --json\n", programName())
		} else {
			printMountHelp(stdout)
		}
	case "restart":
		fmt.Fprintf(stdout, "Usage: %s restart [WORKSPACE] [--foreground]\n", programName())
	case "tree", "ls":
		fmt.Fprintf(stdout, "Usage: %s tree [WORKSPACE] [PATH] [--depth N] [--json] [--no-retry]\n", programName())
	case "read", "cat":
		fmt.Fprintf(stdout, "Usage: %s read [WORKSPACE] PATH [--output FILE] [--json] [--no-retry]\n", programName())
	case "seed":
		fmt.Fprintf(stdout, "Usage: %s seed [WORKSPACE] [DIR]\n", programName())
	case "export":
		fmt.Fprintf(stdout, "Usage: %s export [WORKSPACE] --format FORMAT [--output FILE]\n", programName())
	case "status":
		fmt.Fprintf(stdout, "Usage: %s status [WORKSPACE] [--json] [--no-retry]\n", programName())
	case "stop", "off":
		fmt.Fprintf(stdout, "Usage: %s stop [WORKSPACE]\n", programName())
	case "supervisor":
		fmt.Fprintf(stdout, "Usage: %s supervisor <install|uninstall|status> [WORKSPACE] [LISTEN_FILTERS...]\n", programName())
	case "logs":
		fmt.Fprintf(stdout, "Usage: %s logs [WORKSPACE] [--lines N]\n", programName())
	case "listen", "watch":
		fmt.Fprintf(stdout, "Usage: %s listen [WORKSPACE] [--provider PROVIDER] [--path GLOB] [--event TYPE] [--run CMD] [--format text|json] [--background]\n", programName())
	case "control-plane":
		fmt.Fprintf(stdout, "Usage: %s control-plane serve [--sock PATH]\n", programName())
	case "dev":
		fmt.Fprintf(stdout, "Usage: %s dev [WORKSPACE] [--provider PROVIDER] [--path GLOB] [--event TYPE] [--run CMD]\n", programName())
	case "help":
		printUsage(stdout)
	default:
		printUsage(stdout)
	}
}

func printWorkspaceUsage(w io.Writer, subcommand string) {
	switch subcommand {
	case "create":
		fmt.Fprintf(w, "Usage: %s workspace create NAME\n", programName())
	case "join":
		fmt.Fprintf(w, "Usage: %s workspace join WORKSPACE_ID [--name NAME] [--write]\n", programName())
	case "use":
		fmt.Fprintf(w, "Usage: %s workspace use NAME\n", programName())
	case "list":
		fmt.Fprintf(w, "Usage: %s workspace list [--names-only]\n", programName())
	case "current":
		fmt.Fprintf(w, "Usage: %s workspace current [--verbose]\n", programName())
	case "view":
		fmt.Fprintf(w, "Usage: %s workspace view <add|list|remove> ...\n", programName())
	case "status":
		fmt.Fprintf(w, "Usage: %s workspace status [--workspace NAME] [--json]\n", programName())
	case "delete":
		fmt.Fprintf(w, "Usage: %s workspace delete NAME [--yes]\n", programName())
	default:
		fmt.Fprintf(w, `Usage:
  %[1]s workspace create NAME
  %[1]s workspace join WORKSPACE_ID [--name NAME] [--write]
  %[1]s workspace use NAME
  %[1]s workspace list [--names-only]
  %[1]s workspace current [--verbose]
  %[1]s workspace view <add|list|remove> ...
  %[1]s workspace status [--workspace NAME] [--json]
  %[1]s workspace delete NAME [--yes]
`, programName())
	}
}

func printIntegrationUsage(w io.Writer, subcommand string) {
	switch subcommand {
	case "connect":
		fmt.Fprintf(w, "Usage: %s integration connect PROVIDER [--backend BACKEND] [--workspace NAME] [--no-open] [--timeout 5m] [--wait-sync]\n", programName())
	case "available", "catalog", "providers":
		fmt.Fprintf(w, "Usage: %s integration available [--search QUERY] [--backend BACKEND] [--json] [--refresh]\n", programName())
	case "search":
		fmt.Fprintf(w, "Usage: %s integration search QUERY [--backend BACKEND] [--json] [--refresh]\n", programName())
	case "events":
		fmt.Fprintf(w, "Usage: %s integration events PROVIDER [--subscribable] [--json] [--refresh]\n", programName())
	case "describe":
		fmt.Fprintf(w, "Usage: %s integration describe PROVIDER [--event EVENT] [--subscribable] [--json] [--refresh]\n", programName())
	case "list":
		fmt.Fprintf(w, "Usage: %s integration list [--workspace NAME] [--json]\n", programName())
	case "disconnect":
		fmt.Fprintf(w, "Usage: %s integration disconnect PROVIDER [--workspace NAME] [--name SLOT] [--yes]\n", programName())
	case "adopt":
		fmt.Fprintf(w, "Usage: %s integration adopt PROVIDER --connection-id ID [--workspace NAME] [--provider-config-key KEY] [--yes]\n", programName())
	case "set-metadata":
		fmt.Fprintf(w, "Usage: %s integration set-metadata PROVIDER (KEY=VALUE... | --metadata-file FILE) [--workspace NAME] [--yes]\n", programName())
	case "bind":
		fmt.Fprintf(w, "Usage: %s integration bind PROVIDER RESOURCE_OR_PATH_GLOB --channel CHANNEL --webhook ID --webhook-token TOKEN\n", programName())
	case "resolve-path":
		fmt.Fprintf(w, "Usage: %s integration resolve-path PROVIDER RESOURCE [--json]\n", programName())
	case "unbind":
		fmt.Fprintf(w, "Usage: %s integration unbind PROVIDER [RESOURCE_OR_PATH_GLOB|--resource RESOURCE_OR_PATH_GLOB]\n", programName())
	default:
		fmt.Fprintf(w, `Usage:
  %[1]s integration connect PROVIDER [--backend BACKEND] [--workspace NAME] [--wait-sync]
  %[1]s integration available [--search QUERY] [--backend BACKEND] [--json] [--refresh]
  %[1]s integration search QUERY [--backend BACKEND] [--json] [--refresh]
  %[1]s integration events PROVIDER [--subscribable] [--json] [--refresh]
  %[1]s integration describe PROVIDER [--event EVENT] [--subscribable] [--json] [--refresh]
  %[1]s integration list [--workspace NAME] [--json]
  %[1]s integration disconnect PROVIDER [--workspace NAME] [--name SLOT] [--yes]
  %[1]s integration adopt PROVIDER --connection-id ID [--workspace NAME] [--provider-config-key KEY] [--yes]
  %[1]s integration set-metadata PROVIDER (KEY=VALUE... | --metadata-file FILE) [--workspace NAME] [--yes]
  %[1]s integration bind PROVIDER RESOURCE_OR_PATH_GLOB --channel CHANNEL --webhook ID --webhook-token TOKEN
  %[1]s integration resolve-path PROVIDER RESOURCE [--json]
  %[1]s integration unbind PROVIDER [RESOURCE_OR_PATH_GLOB|--resource RESOURCE_OR_PATH_GLOB]
  %[1]s integration writeback-secret --channel CHANNEL [--workspace WS] [--json]
`, programName())
	}
}

func printOpsUsage(w io.Writer, subcommand string) {
	switch subcommand {
	case "list":
		fmt.Fprintf(w, "Usage: %s ops list [--workspace NAME] [--json] [--no-refresh]\n", programName())
	case "replay":
		fmt.Fprintf(w, "Usage: %s ops replay OPID [--workspace NAME]\n", programName())
	default:
		fmt.Fprintf(w, `Usage:
  %[1]s ops list [--workspace NAME] [--json]
  %[1]s ops replay OPID [--workspace NAME]
`, programName())
	}
}

func printWritebackUsage(w io.Writer, subcommand string) {
	switch subcommand {
	case "list":
		fmt.Fprintln(w, writebackListUsage)
	case "status":
		fmt.Fprintf(w, "Usage: %s writeback status [WORKSPACE] [--json]\n", programName())
	case "push":
		fmt.Fprintf(w, "Usage: %s writeback push LOCAL_PATH [--workspace WS] [--json] [--timeout 90s]\n", programName())
	case "update":
		fmt.Fprintf(w, "Usage: %s writeback update LOCAL_PATH [--workspace WS] [--json] [--timeout 90s]\n", programName())
	case "delete":
		fmt.Fprintf(w, "Usage: %s writeback delete LOCAL_PATH [--workspace WS] [--json] [--timeout 90s]\n", programName())
	case "retry":
		fmt.Fprintf(w, "Usage: %s writeback retry --op-id OP [WORKSPACE]\n", programName())
	case "skip-stuck":
		fmt.Fprintf(w, "Usage: %s writeback skip-stuck [WORKSPACE] [--workspace WS] [--max N] [--json]\n", programName())
	case "sweep-drafts":
		fmt.Fprintln(w, writebackSweepUsage)
	default:
		fmt.Fprintf(w, `Usage:
  %[1]s writeback list --state pending|dead [--workspace WS] [--json]
  %[1]s writeback status [WORKSPACE] [--json]
  %[1]s writeback retry --op-id OP [WORKSPACE]
  %[1]s writeback push LOCAL_PATH [--workspace WS] [--json] [--timeout 90s]
  %[1]s writeback update LOCAL_PATH [--workspace WS] [--json] [--timeout 90s]
  %[1]s writeback delete LOCAL_PATH [--workspace WS] [--json] [--timeout 90s]
  %[1]s writeback skip-stuck [WORKSPACE] [--workspace WS] [--max N] [--json]
  %[1]s writeback sweep-drafts [WORKSPACE] [--path-prefix PREFIX] [--pattern GLOB ...] [--apply] [--json]
`, programName())
	}
}

func printDigestUsage(w io.Writer, subcommand string) {
	switch subcommand {
	case "rebuild":
		fmt.Fprintln(w, digestRebuildUsage)
	default:
		fmt.Fprintf(w, `Usage:
  %[1]s digest rebuild --window today|yesterday|YYYY-MM-DD|this-week|last-week [--workspace NAME] [--json]
`, programName())
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `%[1]s is the RelayFile CLI.

Usage:
  %[1]s                                             (hosted GitHub quickstart for the current project)
  %[1]s setup [--provider PROVIDER] [--backend BACKEND] [--workspace NAME] [--local-dir DIR]
  %[1]s login [--no-open] [--provision-messaging-only] [--api-key] [--server URL] [--token TOKEN]
  %[1]s logout
  %[1]s workspace create NAME
  %[1]s workspace join WORKSPACE_ID [--name NAME] [--write]
  %[1]s workspace use NAME
  %[1]s workspace list [--names-only]
  %[1]s workspace current [--verbose]
  %[1]s workspace status [--workspace NAME] [--json]
  %[1]s workspace delete NAME [--yes]
  %[1]s integration connect PROVIDER [--backend BACKEND] [--workspace NAME]
    (for jira/confluence: prompts for the Atlassian site to bind after OAuth completes)
  %[1]s integration available [--search QUERY] [--backend BACKEND] [--json] [--refresh]
  %[1]s integration search QUERY [--backend BACKEND] [--json] [--refresh]
  %[1]s integration events PROVIDER [--subscribable] [--json] [--refresh]
  %[1]s integration describe PROVIDER [--event EVENT] [--subscribable] [--json] [--refresh]
  %[1]s integration list [--workspace NAME] [--json]
  %[1]s integration disconnect PROVIDER [--workspace NAME] [--name SLOT] [--yes]
  %[1]s integration adopt PROVIDER --connection-id ID [--workspace NAME] [--provider-config-key KEY] [--yes]
  %[1]s integration set-metadata PROVIDER (KEY=VALUE... | --metadata-file FILE) [--workspace NAME] [--yes]
  %[1]s integration bind PROVIDER RESOURCE_OR_PATH_GLOB --channel CHANNEL --webhook ID --webhook-token TOKEN
  %[1]s integration resolve-path PROVIDER RESOURCE [--json]
  %[1]s integration unbind PROVIDER [RESOURCE_OR_PATH_GLOB|--resource RESOURCE_OR_PATH_GLOB]
  %[1]s ops list [--workspace NAME] [--json]
  %[1]s ops replay OPID [--workspace NAME]
  %[1]s writeback list --state pending|dead [--workspace WS] [--json]
  %[1]s writeback status [WORKSPACE] [--json]
  %[1]s writeback retry --op-id OP [WORKSPACE]
  %[1]s writeback push LOCAL_PATH [--workspace WS] [--json] [--timeout 90s]
  %[1]s writeback update LOCAL_PATH [--workspace WS] [--json] [--timeout 90s]
  %[1]s writeback delete LOCAL_PATH [--workspace WS] [--json] [--timeout 90s]
  %[1]s writeback skip-stuck [WORKSPACE] [--workspace WS] [--max N] [--json]
  %[1]s digest rebuild --window today|yesterday|YYYY-MM-DD|this-week|last-week [--workspace NAME] [--json]
  %[1]s pull [--workspace NAME] [--provider PROVIDER] [--reason TEXT]
  %[1]s mount [WORKSPACE] [LOCAL_DIR]
  %[1]s start [WORKSPACE] [LOCAL_DIR]            (alias for mount; pass --background to detach)
  %[1]s on [WORKSPACE] [LOCAL_DIR]              (alias for mount; pass --background to detach)
  %[1]s stop [WORKSPACE]
  %[1]s off [WORKSPACE]                         (alias for stop)
  %[1]s restart [WORKSPACE] [--foreground]
  %[1]s supervisor install [WORKSPACE] [LISTEN_FILTERS...]
  %[1]s supervisor uninstall [WORKSPACE]
  %[1]s supervisor status [WORKSPACE]
  %[1]s tree [WORKSPACE] [PATH] [--depth N]
  %[1]s read [WORKSPACE] PATH
  %[1]s seed [WORKSPACE] [DIR]
  %[1]s export [WORKSPACE] --format FORMAT [--output FILE]
  %[1]s status [WORKSPACE]
  %[1]s logs [WORKSPACE]
  %[1]s control-plane serve [--sock PATH]

Subcommands:
  setup       Sign in, connect an integration, and mount the workspace
  login       Sign in via agent-relay cloud login (or --api-key for self-hosted)
  logout      Clear Relayfile credentials from this machine
  workspace   Create, join, select via agent-relay, list, show current, or delete locally tracked workspaces
  integration Connect, discover, list, disconnect, or adopt workspace integrations
  ops         List or replay dead-lettered writeback ops
  writeback   Inspect or retry local writeback failures
  writeback list
              List local writeback items by state
  writeback status
              Show local pending, failed, and dead-lettered writebacks
  writeback retry
              Re-enqueue a local dead-lettered writeback op
  writeback skip-stuck
              Walk the events cursor past stuck (404) events without waiting the treat-as-deleted timer
  digest      Regenerate workspace digests
  digest rebuild
              Regenerate daily, weekly, or date-stamped digest artifacts
  pull        Trigger an immediate sync refresh for one or all providers
  mount       Mirror a remote workspace to a local directory; add --background to detach
  start       Alias for mount; pass --background to detach
  on          Alias for mount; pass --background to detach
  stop        Stop a background mount
  off         Alias for stop
  restart     Stop and start a workspace's mount in one step (--foreground to attach)
  supervisor  Install/uninstall/status launchd (macOS) or systemd (Linux) service for auto-restart
  tree        List a remote workspace path
  read        Print a remote file's content
  seed        Upload a directory tree with bulk writes
  export      Export a workspace as json, tar, or patch
  status      Show sync status and local mirror state for a workspace
  logs        Print the background mount log
`, programName())
}

type setupRunOptions struct {
	preserveExistingLocalDir bool
}

func runSetup(args []string, stdin io.Reader, stdout io.Writer) error {
	return runSetupWithOptions(args, stdin, stdout, setupRunOptions{})
}

func runSetupWithOptions(args []string, stdin io.Reader, stdout io.Writer, options setupRunOptions) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cloudAPIURL := fs.String("cloud-api-url", envOrDefault("RELAYFILE_CLOUD_API_URL", defaultCloudAPIURL), "Relayfile Cloud API URL")
	cloudToken := fs.String("cloud-token", strings.TrimSpace(os.Getenv("RELAYFILE_CLOUD_TOKEN")), "Relayfile Cloud access token; skips browser login when set")
	workspaceName := fs.String("workspace", "", "workspace name to create")
	provider := fs.String("provider", "", "integration provider to connect; use none to skip")
	backend := fs.String("backend", "", "integration backend to request (nango or composio)")
	localDirFlag := fs.String("local-dir", "", "local mount directory")
	noOpen := fs.Bool("no-open", false, "print browser URLs instead of opening them")
	skipMount := fs.Bool("skip-mount", false, "finish after setup without starting the mount process")
	once := fs.Bool("once", false, "run one mount sync cycle and exit")
	loginTimeout := fs.Duration("login-timeout", 5*time.Minute, "cloud login timeout")
	connectTimeout := fs.Duration("connect-timeout", 5*time.Minute, "integration connection timeout")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"cloud-api-url":   true,
		"cloud-token":     true,
		"workspace":       true,
		"provider":        true,
		"backend":         true,
		"local-dir":       true,
		"no-open":         false,
		"skip-mount":      false,
		"once":            false,
		"login-timeout":   true,
		"connect-timeout": true,
	})); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("usage: %s setup [--provider PROVIDER] [--backend BACKEND] [--workspace NAME] [--local-dir DIR]", programName())
	}

	cloudAPI := strings.TrimRight(strings.TrimSpace(*cloudAPIURL), "/")
	if cloudAPI == "" {
		cloudAPI = defaultCloudAPIURL
	}

	printSetupIntent(stdout)

	tokenSet, err := ensureCloudCredentials(cloudAPI, strings.TrimSpace(*cloudToken), *loginTimeout, !*noOpen, stdout)
	if err != nil {
		return err
	}

	name := strings.TrimSpace(*workspaceName)
	if name == "" {
		defaultName := "relayfile-" + time.Now().UTC().Format("20060102-150405")
		prompted, err := promptLine(stdin, stdout, fmt.Sprintf("Workspace name [%s]: ", defaultName))
		if err != nil {
			return err
		}
		name = strings.TrimSpace(prompted)
		if name == "" {
			name = defaultName
		}
	}

	selectedProvider := strings.TrimSpace(*provider)
	if selectedProvider == "" {
		providers, _ := loadIntegrationCatalog(tokenSet.APIURL, tokenSet.AccessToken)
		prompted, err := promptLine(stdin, stdout, fmt.Sprintf("Integration (%s) [github]: ", providerPromptText(providers)))
		if err != nil {
			return err
		}
		selectedProvider = strings.TrimSpace(prompted)
		if selectedProvider == "" {
			selectedProvider = "github"
		}
	}
	connectProvider := requestedIntegrationProviderID(selectedProvider)
	selectedProvider = normalizeProviderID(selectedProvider)
	requestedBackend, err := normalizeIntegrationBackend(*backend)
	if err != nil {
		return err
	}

	localDir := strings.TrimSpace(*localDirFlag)
	if localDir == "" {
		// --skip-mount is the headless contract: setup finishes without ever
		// starting the mount process, so a run under --no-open has no terminal
		// to answer a prompt and blocked on this read forever. The directory
		// still matters (the mirror layout is created there and the printed
		// `relayfile mount` hint names it), so take the same value the prompt's
		// default would have produced instead of asking.
		if *skipMount {
			localDir = defaultSetupLocalDir
		} else {
			prompted, err := promptLine(stdin, stdout, fmt.Sprintf("Local mount directory [%s]: ", defaultSetupLocalDir))
			if err != nil {
				return err
			}
			localDir = strings.TrimSpace(prompted)
			if localDir == "" {
				localDir = defaultSetupLocalDir
			}
		}
	}
	name, localDir = resolveSetupTarget(name, localDir, options.preserveExistingLocalDir)
	absLocalDir, err := filepath.Abs(localDir)
	if err != nil {
		return err
	}
	releaseMountStartLock, err := acquireMountStartLock(absLocalDir)
	if err != nil {
		return err
	}
	layoutErr := ensureMirrorLayoutForTopology(absLocalDir, setupMirrorLayout(name))
	releaseMountStartLock()
	if layoutErr != nil {
		return layoutErr
	}

	record, createdWorkspace, err := ensureWorkspaceForSetup(tokenSet, name, absLocalDir)
	if err != nil {
		return err
	}

	controlToken := tokenSet.AccessToken
	relayWorkspaceID := firstNonEmpty(record.RelayWorkspaceID, record.ID)
	delegated, err := delegatedRelayfileTokenViaCloud(tokenSet, relayWorkspaceID, record.AgentName, record.Scopes)
	if err != nil {
		return err
	}
	delegatedCredsFile := delegatedCredentialsPathForRequest(record.ID, record.Scopes)
	if err := delegatedauth.SaveAtomic(delegatedCredsFile, delegated); err != nil {
		return fmt.Errorf("persist delegated relayfile credentials: %w", err)
	}
	record, err = persistDelegatedWorkspace(record, delegated, absLocalDir, true)
	if err != nil {
		return err
	}

	if createdWorkspace {
		fmt.Fprintf(stdout, "Workspace %s ready (id: %s)\n", record.Name, record.ID)
	} else {
		fmt.Fprintf(stdout, "Workspace %s reused (id: %s)\n", record.Name, record.ID)
	}

	if selectedProvider != "" && selectedProvider != "none" && selectedProvider != "skip" {
		createdConnection := false
		if createdWorkspace {
			if err := connectCloudIntegration(tokenSet.APIURL, record.ID, controlToken, connectProvider, requestedBackend, absLocalDir, *connectTimeout, !*noOpen, stdout); err != nil {
				return err
			}
			createdConnection = true
		} else {
			var err error
			createdConnection, err = ensureCloudIntegration(tokenSet.APIURL, record.ID, controlToken, connectProvider, requestedBackend, absLocalDir, *connectTimeout, !*noOpen, stdout)
			if err != nil {
				return err
			}
		}
		if createdConnection && isAtlassianProvider(selectedProvider) {
			if err := runAtlassianSitePicker(tokenSet.APIURL, record.ID, controlToken, selectedProvider, stdin, stdout); err != nil {
				return err
			}
		}
		// We used to poll /sync/status here until the provider reported
		// `ready`. That hung forever for providers without a sync handler
		// (e.g. docker_hub) and was redundant for providers that do sync —
		// the mount daemon below polls /sync/status on its own cadence.
	} else {
		fmt.Fprintln(stdout, "Integration connection skipped")
	}

	mountArgs := []string{
		"--server", strings.TrimRight(delegated.ServerURL(), "/"),
		"--creds-file", delegatedCredsFile,
		record.ID,
		localDir,
	}
	if *once {
		mountArgs = append(mountArgs, "--once")
	}
	if *skipMount {
		fmt.Fprintf(stdout, "Setup complete. Start the VFS mount with:\n  %s mount %s %s\n", programName(), record.ID, localDir)
		return nil
	}

	fmt.Fprintf(stdout, "Starting VFS mount at %s\n", absLocalDir)
	fmt.Fprintln(stdout, "Keep this terminal open while Relayfile syncs. In another terminal, start your agent and give it this prompt:")
	if selectedProvider != "" && selectedProvider != "none" && selectedProvider != "skip" {
		fmt.Fprintf(stdout, "  Use %s as the source of truth. Read LAYOUT.md first, then show me what needs attention.\n", setupAgentPromptPath(absLocalDir, selectedProvider))
	} else {
		fmt.Fprintf(stdout, "  Use %s as our shared workspace. Read LAYOUT.md first.\n", absLocalDir)
	}
	return runMount(mountArgs)
}

func printSetupIntent(stdout io.Writer) {
	if strings.TrimSpace(os.Getenv(setupIntentPrintedEnv)) == "1" {
		return
	}
	fmt.Fprintln(stdout, setupIntent)
}

func resolveSetupTarget(workspaceName, requestedLocalDir string, preserveExisting bool) (string, string) {
	if !preserveExisting {
		return workspaceName, requestedLocalDir
	}

	requestedIdentity := setupTargetPathIdentity(requestedLocalDir)
	existing, ok := workspaceRecordByName(workspaceName)
	if !ok {
		return workspaceName, requestedLocalDir
	}
	if existingIdentity := setupTargetPathIdentity(existing.LocalDir); existingIdentity != "" && existingIdentity == requestedIdentity {
		return workspaceName, existing.LocalDir
	}

	// Quickstart names normally stay human-readable (the project basename).
	// If another local project already claimed that name, add a stable path
	// discriminator so we never mount or connect the other project's workspace.
	digest := sha256.Sum256([]byte(filepath.Clean(requestedIdentity)))
	digestHex := hex.EncodeToString(digest[:])
	for width := 8; width <= len(digestHex); width += 4 {
		candidate := workspaceName + "-" + digestHex[:width]
		candidateRecord, exists := workspaceRecordByName(candidate)
		if !exists {
			return candidate, requestedLocalDir
		}
		if candidateIdentity := setupTargetPathIdentity(candidateRecord.LocalDir); candidateIdentity != "" && candidateIdentity == requestedIdentity {
			return candidate, candidateRecord.LocalDir
		}
	}

	return workspaceName + "-" + digestHex, requestedLocalDir
}

func setupTargetPathIdentity(value string) string {
	absolute := absolutePathIfSet(value)
	if absolute == "" {
		return ""
	}
	canonical, err := canonicalMountStartLockRoot(absolute)
	if err != nil {
		return filepath.Clean(absolute)
	}
	return canonical
}

func setupAgentPromptPath(absLocalDir, provider string) string {
	return filepath.Join(absLocalDir, mountscope.ProviderRoot(provider))
}

func ensureCloudCredentials(cloudAPIURL, explicitToken string, timeout time.Duration, shouldOpenBrowser bool, stdout io.Writer) (cloudCredentials, error) {
	explicitToken = strings.TrimSpace(explicitToken)
	cloudAPIURL = strings.TrimRight(strings.TrimSpace(cloudAPIURL), "/")
	if cloudAPIURL == "" {
		cloudAPIURL = defaultCloudAPIURL
	}
	if explicitToken != "" {
		creds := cloudCredentials{
			APIURL:      cloudAPIURL,
			AccessToken: explicitToken,
			UpdatedAt:   time.Now().UTC().Format(time.RFC3339),
		}
		return creds, nil
	}

	creds, err := cloudCredentialsFromAgentRelay()
	if err != nil {
		return cloudCredentials{}, err
	}
	return creds, nil
}

// agentRelayCLIOverrideEnv is relayfile's own override for the agent-relay
// Node CLI. It is deliberately not AGENT_RELAY_BIN: relay uses that variable
// for the *broker* binary (see relay packages/cli/src/cli/lib/client-factory.ts),
// and every relay-spawned agent exports it as agent-relay-broker. Reading it
// here made relayfile exec the broker, which has no `workspace` or `cloud`
// subcommand, and then report the failure as an agent-relay CLI version
// problem. Cloud session auth no longer shells out at all (see cloudauth.go);
// what remains is workspace resolution, and it resolves its binary here.
const agentRelayCLIOverrideEnv = "RELAYFILE_AGENT_RELAY_BIN"

// agentRelayBinary returns the agent-relay CLI to exec and a human-readable
// description of how it was chosen, so failures can name their own cause.
func agentRelayBinary() (bin string, origin string) {
	if value := strings.TrimSpace(os.Getenv(agentRelayCLIOverrideEnv)); value != "" {
		return value, agentRelayCLIOverrideEnv
	}
	return "agent-relay", "PATH"
}

// agentRelayCommand builds a call to the agent-relay CLI. Arguments go
// straight to the process, never through a shell.
func agentRelayCommand(ctx context.Context, args ...string) *exec.Cmd {
	bin, _ := agentRelayBinary()
	return exec.CommandContext(ctx, bin, args...) // #nosec G204 -- the binary is agent-relay from PATH or the user's own override variable
}

func agentRelayCLIProbeError(bin, origin string, args []string, detail string) error {
	probed := strings.Join(append([]string{"agent-relay"}, args...), " ")
	hint := fmt.Sprintf("Run `npm install -g agent-relay@%s`, or point %s at the agent-relay CLI.", minAgentRelayCLIVersion, agentRelayCLIOverrideEnv)
	if origin == agentRelayCLIOverrideEnv {
		hint = fmt.Sprintf("%s is set to %q — point it at the agent-relay CLI, not the relay broker (agent-relay-broker), or unset it to use PATH.", agentRelayCLIOverrideEnv, bin)
	}
	return fmt.Errorf(
		"agent-relay CLI probe failed: ran `%s` using %q (resolved from %s) and it failed with: %s. relayfile needs `%s` for workspace resolution. %s",
		probed, bin, origin, detail, probed, hint,
	)
}

// agentRelayCLIProbeTimeout bounds each compatibility probe. Every workspace
// call funnels through ensureAgentRelayCLICompatible, so an unbounded probe
// against a wedged binary would stall relayfile with no diagnostic at all.
const agentRelayCLIProbeTimeout = 15 * time.Second

func ensureAgentRelayCLICompatible() error {
	bin, origin := agentRelayBinary()
	ctx, cancel := context.WithTimeout(context.Background(), agentRelayCLIProbeTimeout)
	defer cancel()
	versionOutput, err := agentRelayCommand(ctx, "--version").CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(versionOutput))
		if detail == "" {
			detail = err.Error()
		}
		return agentRelayCLIProbeError(bin, origin, []string{"--version"}, detail)
	}
	version := firstSemver(string(versionOutput))
	if version == "" || compareSemver(version, minAgentRelayCLIVersion) < 0 {
		if version == "" {
			version = strings.TrimSpace(string(versionOutput))
		}
		return fmt.Errorf(
			"agent-relay CLI >= %s required for workspace resolution; %q (resolved from %s) reported %q. Run `npm install -g agent-relay@%s` or update the sandbox image",
			minAgentRelayCLIVersion, bin, origin, version, minAgentRelayCLIVersion,
		)
	}
	// Only the workspace subcommands are probed. Cloud session auth is read
	// straight from the canonical credential file (cloudauth.go), so a CLI
	// without `cloud` is no longer a reason to fail.
	for _, args := range [][]string{
		{"workspace", "active", "--help"},
		{"workspace", "switch", "--help"},
	} {
		probeCtx, probeCancel := context.WithTimeout(context.Background(), agentRelayCLIProbeTimeout)
		output, err := agentRelayCommand(probeCtx, args...).CombinedOutput()
		probeCancel()
		if err != nil {
			detail := strings.TrimSpace(string(output))
			if detail == "" {
				detail = err.Error()
			}
			return agentRelayCLIProbeError(bin, origin, args, detail)
		}
	}
	return nil
}

func firstSemver(value string) string {
	fields := strings.Fields(strings.TrimSpace(value))
	for _, field := range fields {
		field = strings.TrimPrefix(field, "v")
		if isSemver(field) {
			return field
		}
	}
	return ""
}

func isSemver(value string) bool {
	parts := strings.Split(value, ".")
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func compareSemver(a, b string) int {
	aParts := strings.Split(a, ".")
	bParts := strings.Split(b, ".")
	maxParts := len(aParts)
	if len(bParts) > maxParts {
		maxParts = len(bParts)
	}
	for i := 0; i < maxParts; i++ {
		var aValue, bValue int
		if i < len(aParts) {
			aValue, _ = strconv.Atoi(aParts[i])
		}
		if i < len(bParts) {
			bValue, _ = strconv.Atoi(bParts[i])
		}
		if aValue < bValue {
			return -1
		}
		if aValue > bValue {
			return 1
		}
	}
	return 0
}

func runAgentRelayJSON(args []string, out any) error {
	if err := ensureAgentRelayCLICompatible(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := agentRelayCommand(ctx, args...)
	output, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("agent-relay %s timed out; run 'agent-relay cloud login' and try again", strings.Join(args, " "))
	}
	if err != nil {
		detail := strings.TrimSpace(string(output))
		if detail == "" {
			detail = err.Error()
		}
		return fmt.Errorf("agent-relay %s failed: %s", strings.Join(args, " "), detail)
	}
	if err := json.Unmarshal(output, out); err != nil {
		return fmt.Errorf("parse agent-relay %s output: %w", strings.Join(args, " "), err)
	}
	return nil
}

func runAgentRelayLogin(stdin io.Reader, stdout io.Writer, noOpen bool) error {
	if err := ensureAgentRelayCLICompatible(); err != nil {
		return err
	}
	args := []string{"cloud", "login"}
	if noOpen {
		// `agent-relay cloud login` has no --no-open; its --device flow prints
		// a URL and code instead of opening a browser, matching what setup's
		// cloud preflight does for --no-open.
		args = append(args, "--device")
	}
	// No deadline: this is the interactive browser login, and the user may
	// legitimately take minutes at the consent screen.
	cmd := agentRelayCommand(context.Background(), args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("agent-relay cloud login failed: %w", err)
	}
	return nil
}

// cloudCredentialsFromAgentRelay resolves the Agent Relay cloud session from
// the canonical credential file (or the CLOUD_API_* environment), refreshing
// the access token in place when it is inside its expiry window. It no longer
// shells out to `agent-relay cloud session`; see cloudauth.go for why.
func cloudCredentialsFromAgentRelay() (cloudCredentials, error) {
	auth, _, err := ensureAgentRelayCloudSession(context.Background())
	if err != nil {
		return cloudCredentials{}, err
	}
	apiURL := strings.TrimRight(strings.TrimSpace(auth.APIURL), "/")
	if apiURL == "" {
		apiURL = defaultCloudAPIURL
	}
	return cloudCredentials{
		APIURL:               apiURL,
		AccessToken:          strings.TrimSpace(auth.AccessToken),
		AccessTokenExpiresAt: strings.TrimSpace(auth.AccessTokenExpiresAt),
		UpdatedAt:            time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func activeWorkspaceFromAgentRelay() (agentRelayActiveWorkspace, error) {
	var workspace agentRelayActiveWorkspace
	// agent-relay masks workspace keys in `workspace active --json` unless
	// --reveal-secrets is passed; CLIs predating the flag reject it as an
	// unknown option. Ask for raw keys first, fall back for older CLIs.
	if err := runAgentRelayJSON([]string{"workspace", "active", "--json", "--reveal-secrets"}, &workspace); err != nil {
		if !strings.Contains(err.Error(), "unknown option") {
			return agentRelayActiveWorkspace{}, classifyAgentRelayActiveWorkspaceError(err)
		}
		if err := runAgentRelayJSON([]string{"workspace", "active", "--json"}, &workspace); err != nil {
			return agentRelayActiveWorkspace{}, classifyAgentRelayActiveWorkspaceError(err)
		}
	}
	if strings.TrimSpace(workspace.RelayfileWorkspaceID) == "" {
		return agentRelayActiveWorkspace{}, errors.New("agent-relay workspace active --json did not include relayfileWorkspaceId")
	}
	if strings.TrimSpace(workspace.CloudWorkspaceID) == "" {
		workspace.CloudWorkspaceID = workspace.ID
	}
	if strings.TrimSpace(workspace.Name) == "" {
		workspace.Name = firstNonEmpty(workspace.Slug, workspace.RelayfileWorkspaceID, workspace.CloudWorkspaceID, workspace.ID)
	}
	return workspace, nil
}

func classifyAgentRelayActiveWorkspaceError(err error) error {
	if err == nil {
		return nil
	}
	detail := err.Error()
	normalized := strings.ToLower(detail)
	if !strings.Contains(normalized, "resolve failed") ||
		!strings.Contains(normalized, "404") {
		return err
	}
	workspaceKey := ""
	if match := agentRelayWorkspaceKeyInResolverError.FindStringSubmatch(detail); len(match) == 2 {
		if unescaped, unescapeErr := url.QueryUnescape(match[1]); unescapeErr == nil {
			workspaceKey = usableAgentRelayWorkspaceKey(unescaped)
		}
	}
	if workspaceKey == "" {
		// agent-relay redacts credentials in its error output, so the key can
		// no longer be read out of the message; fall back to the environment
		// and the shared workspace store.
		workspaceKey = activeWorkspaceKeyFromAgentRelayStore()
	}
	if workspaceKey == "" {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	name, statusCode, validationErr := validateRelaycastWorkspaceKey(ctx, workspaceKey)
	if validationErr != nil {
		return fmt.Errorf(
			"the active Agent Relay workspace could not be resolved through Cloud, and Relayfile could not verify it with Relaycast: %w. Check network connectivity and try again",
			validationErr,
		)
	}
	switch statusCode {
	case http.StatusOK:
		return &agentRelayMessagingOnlyWorkspaceError{Name: name}
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return &agentRelayInvalidWorkspaceKeyError{}
	default:
		return fmt.Errorf(
			"the active Agent Relay workspace could not be resolved through Cloud, and Relaycast verification returned HTTP %d. Try again or run `%s setup --workspace <name>` to create a Relayfile-backed workspace",
			statusCode,
			programName(),
		)
	}
}

// usableAgentRelayWorkspaceKey converts external key-shaped input into either a
// validated workspace key or the empty sentinel. Agent Relay intentionally
// keeps masked values recognizable by retaining the rk_live_ prefix, so
// relayfile must enforce usability at its own trust boundary instead of trying
// to change or outguess Relay's display contract.
func usableAgentRelayWorkspaceKey(value string) string {
	value = strings.TrimSpace(value)
	if !usableAgentRelayWorkspaceKeyPattern.MatchString(value) {
		return ""
	}
	return value
}

// activeWorkspaceKeyFromAgentRelayStore resolves the active workspace key the
// way agent-relay itself does: canonical env vars first, then the shared
// workspace store at $AGENT_RELAY_HOME (default ~/.agentworkforce/relay)
// /workspaces.json. Returns "" when no key can be resolved.
func activeWorkspaceKeyFromAgentRelayStore() string {
	for _, name := range []string{"AGENT_RELAY_WORKSPACE_KEY", "RELAY_WORKSPACE_KEY", "RELAY_API_KEY"} {
		if value := usableAgentRelayWorkspaceKey(os.Getenv(name)); value != "" {
			return value
		}
	}
	dir := strings.TrimSpace(os.Getenv("AGENT_RELAY_HOME"))
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".agentworkforce", "relay")
	}
	data, err := os.ReadFile(filepath.Join(dir, "workspaces.json")) // #nosec G304 -- fixed filename in the user's own agent-relay home
	if err != nil {
		return ""
	}
	var store struct {
		Active     string `json:"active"`
		Workspaces map[string]struct {
			Key string `json:"key"`
		} `json:"workspaces"`
	}
	if json.Unmarshal(data, &store) != nil || store.Active == "" {
		return ""
	}
	return usableAgentRelayWorkspaceKey(store.Workspaces[store.Active].Key)
}

func validateRelaycastWorkspaceKey(ctx context.Context, workspaceKey string) (string, int, error) {
	baseURL := firstNonEmpty(os.Getenv("RELAYCAST_BASE_URL"), os.Getenv("RELAY_BASE_URL"), defaultRelaycastAPIURL)
	endpoint := strings.TrimRight(baseURL, "/") + "/v1/workspace"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Authorization", "Bearer "+workspaceKey)
	req.Header.Set("User-Agent", "relayfile-cli/"+relayfileVersion)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return "", resp.StatusCode, nil
	}
	var payload struct {
		Data struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		// A successful authenticated response is sufficient to prove that the
		// key is valid in Relaycast. The name only improves the remediation.
		return "", resp.StatusCode, nil
	}
	return strings.TrimSpace(payload.Data.Name), resp.StatusCode, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func agentRelayWorkspaceMatches(value string, workspace agentRelayActiveWorkspace) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	for _, candidate := range []string{
		workspace.ID,
		workspace.Name,
		workspace.Key,
		workspace.Slug,
		workspace.CloudWorkspaceID,
		workspace.RelayfileWorkspaceID,
		workspace.RelaycastWorkspaceID,
		workspace.RelayauthWorkspaceID,
	} {
		if value == strings.TrimSpace(candidate) {
			return true
		}
	}
	if id, ok := catalogWorkspaceID(value); ok {
		for _, candidate := range []string{
			workspace.ID,
			workspace.CloudWorkspaceID,
			workspace.RelayfileWorkspaceID,
		} {
			if strings.TrimSpace(id) == strings.TrimSpace(candidate) {
				return true
			}
		}
	}
	return false
}

func workspaceRequestMatchesDelegatedCredentials(value, relayfileWorkspaceID string) bool {
	value = strings.TrimSpace(value)
	relayfileWorkspaceID = strings.TrimSpace(relayfileWorkspaceID)
	if value == "" {
		return true
	}
	if relayfileWorkspaceID == "" {
		return false
	}
	if value == relayfileWorkspaceID {
		return true
	}
	if id, ok := catalogWorkspaceID(value); ok && strings.TrimSpace(id) == relayfileWorkspaceID {
		return true
	}
	for _, lookup := range []func(string) (workspaceRecord, bool){workspaceRecordByName, workspaceRecordByID} {
		record, ok := lookup(value)
		if !ok {
			continue
		}
		for _, candidate := range []string{record.ID, record.RelayWorkspaceID, record.Name} {
			if strings.TrimSpace(candidate) == relayfileWorkspaceID {
				return true
			}
		}
	}
	return false
}

// loadLegacyCloudCredentials reads the pre-Agent Relay cloud credential store.
// New cloud auth flows must use cloudCredentialsFromAgentRelay instead.
func loadLegacyCloudCredentials() (cloudCredentials, error) {
	var creds cloudCredentials
	payload, err := os.ReadFile(cloudCredentialsPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return creds, fmt.Errorf("legacy cloud credentials not found at %s; run agent-relay cloud login", cloudCredentialsPath())
		}
		return creds, err
	}
	if err := json.Unmarshal(payload, &creds); err != nil {
		return creds, fmt.Errorf("parse %s: %w", cloudCredentialsPath(), err)
	}
	if strings.TrimSpace(creds.APIURL) == "" {
		creds.APIURL = defaultCloudAPIURL
	}
	return creds, nil
}

// ErrCloudRefreshExpired indicates that the canonical Cloud session is absent,
// incomplete, or can no longer refresh, so automatic delegated-credential
// recovery requires a new sign-in. The historical name is retained because
// callers already use it as the needs-human sentinel for this condition.
var ErrCloudRefreshExpired = errors.New("Agent Relay cloud session requires a new sign-in; run 'agent-relay cloud login'")

var ErrDelegatedRelayfileCredentialsExpired = errors.New("delegated relayfile credentials expired or revoked; automatic Cloud re-mint did not succeed")

// ErrDelegatedScopeInsufficient is returned when the cloud delegated-token
// mint rejects the requested scopes. This requires human/admin intervention
// (re-mint with corrected scopes) and cannot be recovered automatically.
var ErrDelegatedScopeInsufficient = errors.New("delegated relayfile credentials have insufficient scope — re-mint with broader scopes")

// ErrDelegatedScopeInvalid is returned when the cloud delegated-token mint
// rejects the request because the requested scopes are malformed — e.g. not
// valid relayfile path scopes. Unlike a transient backend failure, retrying
// re-sends the identical bad scopes and can never succeed, so this is a
// permanent client error that must surface to a human (correct the scope shape)
// rather than drive an endless retry loop.
var ErrDelegatedScopeInvalid = errors.New("delegated relayfile credentials requested invalid scopes — scopes must be valid relayfile path scopes; retrying will not succeed, re-mint with corrected scopes")

type degradedStallClass uint8

const (
	degradedStallUnknown degradedStallClass = iota
	degradedStallRetryable
	degradedStallRequiresSignIn
	degradedStallRequiresScopeCorrection
)

// degradedStallClassFor returns the stable recovery class used both for the
// operator-facing message and for degraded-notice throttling. Error text may
// contain a different request ID or retry detail on every attempt; those
// details must not make an unchanged recovery class look like a state change.
func degradedStallClassFor(err error) degradedStallClass {
	if err == nil {
		return degradedStallUnknown
	}
	switch {
	case errors.Is(err, ErrCloudRefreshExpired):
		return degradedStallRequiresSignIn
	case errors.Is(err, ErrDelegatedScopeInsufficient), errors.Is(err, ErrDelegatedScopeInvalid):
		return degradedStallRequiresScopeCorrection
	default:
		return degradedStallRetryable
	}
}

// degradedStallReasonFor renders the read-only mount's stall reason from the
// error that caused it, and is deliberately not a single fixed sentence.
//
// Both blanket forms are wrong in opposite directions. "Re-authenticate"
// blamed a healthy Cloud session for what is usually a transient re-mint
// failure, and sent operators to run `agent-relay cloud login` for nothing. A
// blanket "relayfile will retry" is the mirror image: for a fully expired
// Cloud session or scopes Cloud refuses to mint, no amount of retrying can
// restore the credential, so promising self-healing leaves the mount read-only
// indefinitely while `relayfile status` claims it is recovering. Name the
// actual cause, and say only of the recoverable case that it will be retried.
func degradedStallReasonFor(err error) string {
	switch degradedStallClassFor(err) {
	case degradedStallUnknown:
		return "delegated relayfile credentials unusable; cause not recorded"
	case degradedStallRequiresSignIn:
		return fmt.Sprintf("delegated relayfile credential recovery requires human action: %v — automatic Cloud re-mint cannot recover this without a new sign-in", err)
	case degradedStallRequiresScopeCorrection:
		return fmt.Sprintf("delegated relayfile credential recovery requires human action: %v — automatic Cloud re-mint cannot recover this; the scopes must be corrected before re-minting", err)
	case degradedStallRetryable:
		return fmt.Sprintf("delegated relayfile credential recovery is retryable: %v — relayfile will retry", err)
	default:
		panic("unknown degraded credential recovery class")
	}
}

// degradedStallUpdateFor returns the newly rendered detail together with the
// stable class transition that controls whether the notice throttle resets.
// The rendered reason is always refreshed, but volatile detail alone is not a
// class transition and must not trigger another immediate log line.
func degradedStallUpdateFor(previousClass degradedStallClass, err error) (reason string, nextClass degradedStallClass, resetNotice bool) {
	nextClass = degradedStallClassFor(err)
	return degradedStallReasonFor(err), nextClass, previousClass != nextClass
}

func isMountCredentialExpired(err error) bool {
	return errors.Is(err, ErrCloudRefreshExpired) ||
		errors.Is(err, ErrDelegatedRelayfileCredentialsExpired) ||
		errors.Is(err, ErrDelegatedScopeInsufficient) ||
		errors.Is(err, ErrDelegatedScopeInvalid)
}

// mapDelegatedTokenCloudError translates structured cloud error codes returned
// by the delegated-token route into typed sentinel errors so the mount loop
// can distinguish needs_reauth (pause-for-human) from transient failures
// (back off and retry).
func mapDelegatedTokenCloudError(err error) error {
	if err == nil {
		return nil
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		return fmt.Errorf("mint delegated relayfile credentials: %w", err)
	}
	switch ae.Code {
	case "workspace_not_found":
		return fmt.Errorf(
			"mint delegated relayfile credentials: the workspace is not provisioned for Relayfile; complete the workspace create and resolve steps before minting: %w",
			err,
		)
	case "needs_reauth":
		return fmt.Errorf("%w: %s", ErrCloudRefreshExpired, ae.Message)
	case "scope_insufficient":
		return fmt.Errorf("%w: %s", ErrDelegatedScopeInsufficient, ae.Message)
	case "invalid_scope":
		// The requested scopes are malformed (e.g. not relayfile path scopes).
		// This is a permanent client error: retrying re-sends the same bad
		// scopes and cannot succeed, so surface it as needs-human rather than
		// letting the mount loop back off and retry forever.
		return fmt.Errorf("%w: %s", ErrDelegatedScopeInvalid, ae.Message)
	default:
		// relayauth_unavailable and other codes are transient — wrap plainly
		// so the caller can back off and retry.
		return fmt.Errorf("mint delegated relayfile credentials: %w", err)
	}
}

func providerPromptText(entries []integrationCatalogEntry) string {
	ids := make([]string, 0, len(entries)+1)
	for _, entry := range entries {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		ids = []string{"github", "notion", "linear", "slack", "none"}
	}
	if !containsString(ids, "none") {
		ids = append(ids, "none")
	}
	return strings.Join(ids, ", ")
}

func normalizeProviderID(value string) string {
	return mountscope.NormalizeProviderID(value)
}

// GitLab auth config keys select credentials, while the logical provider and
// filesystem root stay gitlab. Preserve the auth selection only for setup.
func requestedIntegrationProviderID(value string) string {
	if normalizeProviderID(value) == "gitlab" {
		return strings.ToLower(strings.TrimSpace(value))
	}
	return normalizeProviderID(value)
}

func validateLocalProviderID(provider string) error {
	if provider == "" {
		return errors.New("provider is required")
	}
	for _, ch := range provider {
		if ch >= 'a' && ch <= 'z' {
			continue
		}
		if ch >= '0' && ch <= '9' {
			continue
		}
		if ch == '-' || ch == '_' {
			continue
		}
		return fmt.Errorf("invalid provider %q (use lowercase letters, numbers, dashes, or underscores)", provider)
	}
	return nil
}

func normalizeIntegrationBackend(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "", "default":
		return "", nil
	case "nango", "composio":
		return value, nil
	default:
		return "", fmt.Errorf("unsupported integration backend %q (expected nango or composio)", value)
	}
}

// integrationCatalogTTL bounds how long a cached catalog response remains
// authoritative without revalidation per contract §6 / verdict §A12.
const integrationCatalogTTL = time.Hour

// integrationCatalogCacheFormat versions the on-disk catalog cache. Older
// CLIs cached the same dynamic catalog response before provider events were
// decoded, so a cache written without this marker is treated as stale and
// refetched instead of making `integration events` report that no event
// catalog is published.
const integrationCatalogCacheFormat = 1

type integrationCatalogCacheEntry struct {
	Format    int                       `json:"format,omitempty"`
	APIURL    string                    `json:"apiUrl"`
	FetchedAt string                    `json:"fetchedAt"`
	Version   string                    `json:"version,omitempty"`
	Providers []integrationCatalogEntry `json:"providers"`
}

func integrationCatalogCachePath(cacheKey string) string {
	if strings.Contains(cacheKey, "?dynamic=true") {
		return filepath.Join(configDir(), "catalog-cache-dynamic.json")
	}
	return filepath.Join(configDir(), "catalog-cache.json")
}

func readIntegrationCatalogCache(cacheKey string) (integrationCatalogCacheEntry, bool) {
	payload, err := os.ReadFile(integrationCatalogCachePath(cacheKey))
	if err != nil {
		return integrationCatalogCacheEntry{}, false
	}
	var entry integrationCatalogCacheEntry
	if err := json.Unmarshal(payload, &entry); err != nil {
		return integrationCatalogCacheEntry{}, false
	}
	return entry, true
}

func writeIntegrationCatalogCache(entry integrationCatalogCacheEntry) error {
	if err := ensureConfigDir(); err != nil {
		return err
	}
	entry.Format = integrationCatalogCacheFormat
	payload, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomically(integrationCatalogCachePath(entry.APIURL), payload, 0o600)
}

func invalidateIntegrationCatalogCache() {
	_ = os.Remove(integrationCatalogCachePath(""))
	_ = os.Remove(integrationCatalogCachePath("?dynamic=true"))
}

func cachedCatalogIsFresh(entry integrationCatalogCacheEntry, apiURL string) bool {
	if entry.Format != integrationCatalogCacheFormat || entry.APIURL != apiURL || len(entry.Providers) == 0 {
		return false
	}
	fetched, err := time.Parse(time.RFC3339, entry.FetchedAt)
	if err != nil {
		return false
	}
	return time.Since(fetched) < integrationCatalogTTL
}

func loadIntegrationCatalog(cloudAPIURL, accessToken string) ([]integrationCatalogEntry, error) {
	if entry, ok := readIntegrationCatalogCache(cloudAPIURL); ok && cachedCatalogIsFresh(entry, cloudAPIURL) {
		return entry.Providers, nil
	}
	return fetchIntegrationCatalog(cloudAPIURL, accessToken)
}

func dynamicIntegrationCatalogCacheKey(cloudAPIURL string) string {
	return strings.TrimRight(cloudAPIURL, "/") + "?dynamic=true"
}

func loadAvailableIntegrationCatalog(cloudAPIURL string, refresh bool) ([]integrationCatalogEntry, error) {
	cacheKey := dynamicIntegrationCatalogCacheKey(cloudAPIURL)
	if !refresh {
		if entry, ok := readIntegrationCatalogCache(cacheKey); ok && cachedCatalogIsFresh(entry, cacheKey) {
			return entry.Providers, nil
		}
	}
	return fetchIntegrationCatalogPath(cloudAPIURL, "", true, cacheKey)
}

func fetchIntegrationCatalog(cloudAPIURL, accessToken string) ([]integrationCatalogEntry, error) {
	return fetchIntegrationCatalogPath(cloudAPIURL, accessToken, false, cloudAPIURL)
}

func fetchIntegrationCatalogPath(cloudAPIURL, accessToken string, dynamic bool, cacheKey string) ([]integrationCatalogEntry, error) {
	providers, err := fetchIntegrationCatalogStrict(cloudAPIURL, accessToken, dynamic, cacheKey)
	if err != nil {
		// Availability and connect flows keep the metadata-only local catalog
		// as their fallback. Event discovery must not use this wrapper: it
		// calls fetchIntegrationCatalogStrict so a failed request is reported
		// as a failure instead of as missing catalog data.
		return fallbackIntegrationCatalog(), nil
	}
	return providers, nil
}

// fetchIntegrationCatalogStrict fetches the cloud catalog and returns every
// failure (invalid URL, transport error, non-2xx status, malformed or empty
// body) as an error; it never substitutes fallbackIntegrationCatalog. A
// successful response is cached under cacheKey.
func fetchIntegrationCatalogStrict(cloudAPIURL, accessToken string, dynamic bool, cacheKey string) ([]integrationCatalogEntry, error) {
	cloudAPIURL = strings.TrimRight(strings.TrimSpace(cloudAPIURL), "/")
	if cloudAPIURL == "" {
		cloudAPIURL = defaultCloudAPIURL
	}
	catalogURL, err := url.Parse(cloudAPIURL + "/api/v1/integrations/catalog")
	if err != nil {
		return nil, fmt.Errorf("integration catalog URL for %s is invalid: %w", cloudAPIURL, err)
	}
	if dynamic {
		query := catalogURL.Query()
		query.Set("dynamic", "true")
		catalogURL.RawQuery = query.Encode()
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, catalogURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("integration catalog request to %s could not be built: %w", catalogURL, err)
	}
	if strings.TrimSpace(accessToken) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	}
	var payload cloudIntegrationCatalogResponse
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("integration catalog request to %s failed: %w", catalogURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("integration catalog response from %s could not be read: %w", catalogURL, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("integration catalog request to %s returned HTTP %d", catalogURL, resp.StatusCode)
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("integration catalog response from %s is not valid JSON: %w", catalogURL, err)
	}
	if len(payload.Providers) == 0 {
		return nil, fmt.Errorf("integration catalog response from %s lists no providers", catalogURL)
	}
	_ = writeIntegrationCatalogCache(integrationCatalogCacheEntry{
		APIURL:    cacheKey,
		FetchedAt: time.Now().UTC().Format(time.RFC3339),
		Version:   payload.Version,
		Providers: payload.Providers,
	})
	return payload.Providers, nil
}

// isAPIConflict reports whether err is a 409 from the cloud API. A 409 forces
// catalog revalidation per contract verdict §A12.
func isAPIConflict(err error) bool {
	var apiErr *apiError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict
}

func fallbackIntegrationCatalog() []integrationCatalogEntry {
	entries := []integrationCatalogEntry{
		{ID: "github", DisplayName: "GitHub"},
		{ID: "notion", DisplayName: "Notion"},
		{ID: "linear", DisplayName: "Linear"},
		{ID: "slack", DisplayName: "Slack"},
		{ID: "slack-my-senior-dev", DisplayName: "Slack (MSD)"},
		{ID: "slack-nightcto", DisplayName: "Slack (NightCTO)"},
	}
	for i := range entries {
		entries[i].VFSRoot = "/" + mountscope.ProviderRoot(entries[i].ID)
	}
	return entries
}

// preflightMountRootInvariant enforces the recovery-mode contract before
// the daemon recreates a mount layout under absLocalDir. The clobber
// pathology is: a regular file at the path that used to be the mount
// directory. Recreating around it would silently restart the data-loss
// signature, so we refuse unless the operator explicitly acknowledges via
// --reset-after-clobber (or RELAYFILE_RESET_AFTER_CLOBBER=1).
//
// Plain "missing root" (the fresh-install case) is allowed without the
// flag, but only when the parent of localDir exists — we refuse to mount
// at a path whose parent itself is missing or a file (likely a typo).
func preflightMountRootInvariant(absLocalDir string, ack bool) error {
	clean := filepath.Clean(absLocalDir)
	info, err := os.Lstat(clean)
	if err != nil {
		if os.IsNotExist(err) {
			// Fresh-install / first-mount case. Require the parent to be
			// a directory; otherwise refuse to create the mount in a
			// likely-bogus location.
			parent := filepath.Dir(clean)
			pInfo, pErr := os.Lstat(parent)
			if pErr != nil {
				return fmt.Errorf("mount parent %s is not accessible: %w", parent, pErr)
			}
			if !pInfo.IsDir() {
				return fmt.Errorf("mount parent %s is not a directory; refusing to create %s underneath",
					parent, clean)
			}
			return nil
		}
		return fmt.Errorf("inspect mount root %s: %w", clean, err)
	}
	if info.IsDir() {
		return nil
	}
	// Not a directory — this is the clobber signature.
	if !ack {
		path, _ := mountsync.WriteIncidentReport(clean, &mountsync.MountRootInvariantError{
			Path:   clean,
			Kind:   classifyMountRootKind(info),
			Reason: fmt.Sprintf("mount root is not a directory (mode=%s, size=%d)", info.Mode().String(), info.Size()),
		})
		return fmt.Errorf(
			"refusing to start mount: %s exists but is not a directory (mode=%s). "+
				"This matches the clobber data-loss signature. Inspect the path, "+
				"back up anything you need, move it aside, then re-run with "+
				"--reset-after-clobber (or RELAYFILE_RESET_AFTER_CLOBBER=1). "+
				"Incident report: %s",
			clean, info.Mode().String(), path)
	}
	// Acknowledged. Move the offending file aside (do not rm — let the
	// operator examine it) and then let ensureMirrorLayout recreate the
	// directory.
	backup := fmt.Sprintf("%s.clobbered-%s", clean, time.Now().UTC().Format("20060102T150405Z"))
	if err := os.Rename(clean, backup); err != nil {
		return fmt.Errorf("move clobbered mount root aside: %w", err)
	}
	log.Printf("mount root clobber acknowledged: %s moved to %s; recreating clean mount", clean, backup)
	return nil
}

// preflightScopedMountRootInvariant inspects every existing path component
// between the common root and a scoped child. Missing components are a valid
// first-mount state; an existing non-directory component is a clobber and is
// never reset piecemeal.
func preflightScopedMountRootInvariant(localRoot, scopedLocalDir string) error {
	root := filepath.Clean(localRoot)
	child := filepath.Clean(scopedLocalDir)
	relative, err := filepath.Rel(root, child)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("scoped local dir %s is outside mount root %s", child, root)
	}
	current := root
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		if os.IsNotExist(statErr) {
			return nil
		}
		if statErr != nil {
			return fmt.Errorf("inspect scoped mount root %s: %w", current, statErr)
		}
		if !info.IsDir() {
			return fmt.Errorf(
				"scoped mount path %s is %s; move it aside or choose a new LOCAL_DIR (pass --rehome only when changing the registered mirror) rather than resetting one child in place",
				current,
				info.Mode().String(),
			)
		}
	}
	return nil
}

// classifyMountRootKind reports the kind string used in incident reports.
func classifyMountRootKind(info os.FileInfo) string {
	switch {
	case info.Mode().IsRegular():
		return "regular_file"
	case info.Mode()&os.ModeSymlink != 0:
		return "symlink"
	default:
		return "other"
	}
}

func ensureMirrorLayout(localDir string) error {
	if err := safefs.MkdirShared(localDir); err != nil {
		return err
	}
	if err := safefs.MkdirShared(filepath.Join(localDir, mountscope.DigestsTopLevel)); err != nil {
		return err
	}
	if err := safefs.MkdirShared(filepath.Join(localDir, mountscope.SkillsTopLevel)); err != nil {
		return err
	}
	skillPath := filepath.Join(localDir, mountscope.SkillsTopLevel, "activity-summary.md")
	skillContent := []byte(activitySummarySkillMarkdown)
	if current, err := safefs.ReadUnder(localDir, mountscope.SkillsTopLevel, "activity-summary.md"); err == nil {
		if !bytes.Equal(current, skillContent) {
			if err := writeFileAtomically(skillPath, skillContent, 0o644); err != nil {
				return err
			}
		}
	} else if errors.Is(err, os.ErrNotExist) || errors.Is(err, safefs.ErrOutsideRoot) {
		// A symlink pointing out of the mount is replaced, not read through.
		if err := writeFileAtomically(skillPath, skillContent, 0o644); err != nil {
			return err
		}
	} else {
		return err
	}
	return ensureMountRuntimeLayout(localDir)
}

func ensureMirrorLayoutForTopology(localDir, layout string) error {
	if strings.TrimSpace(layout) == mountscope.LayoutScoped {
		// A workspace digest is global: it can name provider events outside a
		// scoped mount's allowlist. Creating the directory and activity skill
		// here would promise a current digest that no scoped child can safely
		// pull. Honest absence preserves the allowlist until filtered digests
		// have their own explicit contract.
		if err := prepareScopedCatalogRoot(localDir); err != nil {
			return err
		}
		return ensureMountRuntimeLayout(localDir)
	}
	return ensureMirrorLayout(localDir)
}

func setupMirrorLayout(workspaceName string) string {
	if existing, ok := workspaceRecordByName(workspaceName); ok &&
		strings.TrimSpace(existing.LocalLayout) == mountscope.LayoutScoped {
		return mountscope.LayoutScoped
	}
	return mountscope.LayoutExact
}

// prepareScopedCatalogRoot removes only artifacts Relayfile can prove it
// generated. Unknown content under either catalog-only tree refuses without
// mutation so switching to scoped layout cannot silently discard user data.
func prepareScopedCatalogRoot(localDir string) error {
	type removableArtifact struct {
		dir       string
		knownFile string
		content   []byte
	}
	artifacts := []removableArtifact{
		{dir: filepath.Join(localDir, mountscope.DigestsTopLevel)},
		{
			dir:       filepath.Join(localDir, mountscope.SkillsTopLevel),
			knownFile: "activity-summary.md",
			content:   []byte(activitySummarySkillMarkdown),
		},
	}

	for _, artifact := range artifacts {
		info, statErr := os.Lstat(artifact.dir)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return fmt.Errorf("inspect scoped catalog artifact %s: %w", artifact.dir, statErr)
		}
		if !info.IsDir() {
			return fmt.Errorf(
				"scoped mount root %s contains non-directory catalog artifact %s; move that content or choose a new LOCAL_DIR (pass --rehome only when changing the registered mirror)",
				localDir,
				artifact.dir,
			)
		}
		entries, err := os.ReadDir(artifact.dir)
		if err != nil {
			return fmt.Errorf("inspect scoped catalog artifact %s: %w", artifact.dir, err)
		}
		for _, entry := range entries {
			if artifact.knownFile == "" || entry.Name() != artifact.knownFile || entry.IsDir() {
				return fmt.Errorf(
					"scoped mount root %s contains catalog-only content at %s; move that content or choose a new LOCAL_DIR (pass --rehome only when changing the registered mirror) rather than hiding or deleting it",
					localDir,
					filepath.Join(artifact.dir, entry.Name()),
				)
			}
			payload, err := safefs.ReadUnder(artifact.dir, entry.Name())
			if err != nil {
				return fmt.Errorf("inspect generated scoped catalog artifact %s: %w", filepath.Join(artifact.dir, entry.Name()), err)
			}
			if !bytes.Equal(payload, artifact.content) {
				return fmt.Errorf(
					"scoped mount root %s contains modified catalog-only content at %s; move that content or choose a new LOCAL_DIR (pass --rehome only when changing the registered mirror) rather than deleting it",
					localDir,
					filepath.Join(artifact.dir, entry.Name()),
				)
			}
		}
	}

	for _, artifact := range artifacts {
		if artifact.knownFile != "" {
			if err := removeGeneratedScopedCatalogArtifact(
				filepath.Join(artifact.dir, artifact.knownFile),
				artifact.content,
			); err != nil {
				return fmt.Errorf("remove generated scoped catalog artifact: %w", err)
			}
		}
		if err := os.Remove(artifact.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove empty scoped catalog directory %s: %w", artifact.dir, err)
		}
	}
	return nil
}

func removeGeneratedScopedCatalogArtifact(path string, expected []byte) error {
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	quarantine, err := os.CreateTemp(filepath.Dir(path), ".relayfile-scoped-transition-*")
	if err != nil {
		return err
	}
	quarantinePath := quarantine.Name()
	if err := quarantine.Close(); err != nil {
		_ = os.Remove(quarantinePath)
		return err
	}
	if err := os.Remove(quarantinePath); err != nil {
		return err
	}
	if err := os.Rename(path, quarantinePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	payload, err := os.ReadFile(quarantinePath) // #nosec G304 -- unique name this function just generated; the content is only compared with a constant
	if err != nil {
		return fmt.Errorf("inspect quarantined generated artifact %s: %w", quarantinePath, err)
	}
	if !bytes.Equal(payload, expected) {
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
			if restoreErr := os.Rename(quarantinePath, path); restoreErr != nil {
				return fmt.Errorf(
					"generated artifact %s changed during scoped transition and is preserved at %s (restore failed: %v)",
					path,
					quarantinePath,
					restoreErr,
				)
			}
			return fmt.Errorf("generated artifact %s changed during scoped transition and was restored", path)
		}
		return fmt.Errorf(
			"generated artifact %s changed during scoped transition and is preserved at %s",
			path,
			quarantinePath,
		)
	}
	if err := os.Remove(quarantinePath); err != nil {
		return fmt.Errorf("remove quarantined generated artifact %s: %w", quarantinePath, err)
	}
	return nil
}

// ensureMountRuntimeLayout creates only the per-Syncer runtime directories.
// Scoped children must not receive mirror-root artifacts such as digests or
// skills because those paths would become remote content inside the subtree.
func ensureMountRuntimeLayout(localDir string) error {
	if err := safefs.MkdirShared(filepath.Join(localDir, mountscope.RuntimeTopLevel)); err != nil {
		return err
	}
	if err := safefs.MkdirShared(filepath.Join(localDir, mountscope.RuntimeTopLevel, "integrations")); err != nil {
		return err
	}
	if err := safefs.MkdirShared(filepath.Join(localDir, mountscope.RuntimeTopLevel, "disconnected")); err != nil {
		return err
	}
	return safefs.MkdirShared(filepath.Join(localDir, mountscope.RuntimeTopLevel, "conflicts"))
}

const activitySummarySkillMarkdown = `# activity-summary

Start activity questions from the digest surface before walking provider trees.

- Read ` + "`digests/yesterday.md`" + ` for yesterday, ` + "`digests/today.md`" + ` for today, or ` + "`digests/YYYY-MM-DD.md`" + ` for a specific UTC date.
- If a digest is missing or stale, run ` + "`relayfile digest rebuild --window yesterday`" + `, ` + "`--window today`" + `, ` + "`--window YYYY-MM-DD`" + `, ` + "`--window this-week`" + `, or ` + "`--window last-week`" + `.
- Use provider ` + "`_index.json`" + ` files for date filtering and only open individual entity files after the index has narrowed the set.
- Read ` + "`LAYOUT.md`" + ` and provider ` + "`<integration>/LAYOUT.md`" + ` files when you need path conventions or alias views.
`

func ensureWorkspaceForSetup(cloud cloudCredentials, name, localDir string) (workspaceRecord, bool, error) {
	if record, ok, err := currentCloudWorkspaceRecordForSetup(cloud, name); err != nil {
		return workspaceRecord{}, false, err
	} else if ok {
		return record, false, nil
	}
	client, err := newAPIClient(cloud.APIURL, cloud.AccessToken)
	if err != nil {
		return workspaceRecord{}, false, err
	}
	var created cloudWorkspaceCreateResponse
	if err := client.postJSON(context.Background(), "/api/v1/workspaces", cloudWorkspaceCreateRequest{Name: name}, &created); err != nil {
		return workspaceRecord{}, false, fmt.Errorf("create cloud workspace: %w", err)
	}
	record := workspaceRecord{
		Name:        name,
		ID:          strings.TrimSpace(created.WorkspaceID),
		CreatedAt:   strings.TrimSpace(created.CreatedAt),
		LastUsedAt:  time.Now().UTC().Format(time.RFC3339),
		LocalDir:    localDir,
		CloudAPIURL: cloud.APIURL,
		Server:      strings.TrimRight(strings.TrimSpace(created.RelayfileURL), "/"),
		AgentName:   "relayfile-cli",
		Scopes:      append([]string(nil), defaultJoinScopes...),
	}
	if record.CreatedAt == "" {
		record.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if record.ID == "" {
		return workspaceRecord{}, false, errors.New("cloud workspace response missing workspaceId")
	}
	resolved, err := resolveCloudWorkspaceForRelayfile(cloud, record.ID)
	if err != nil {
		return workspaceRecord{}, false, err
	}
	record.ID = resolved.CloudWorkspaceID
	record.RelayWorkspaceID = resolved.RelayfileWorkspaceID
	return record, true, nil
}

// currentCloudWorkspaceRecordForSetup only reuses a local record after the
// current Cloud session confirms its exact Cloud workspace ID. The workspace
// catalog is shared with self-hosted mode, so a display-name match alone is not
// provenance: it may be a legitimate self-hosted row or a stale hosted binding
// from another account. When there is no locally bound candidate, setup goes
// straight to create and does not consult Cloud by the untrusted local ID.
func currentCloudWorkspaceRecordForSetup(cloud cloudCredentials, name string) (workspaceRecord, bool, error) {
	name = strings.TrimSpace(name)
	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return workspaceRecord{}, false, err
	}
	candidates := make([]workspaceRecord, 0, 1)
	for _, record := range catalog.Workspaces {
		if record.Name != name && record.ID != name && record.RelayWorkspaceID != name {
			continue
		}
		if strings.TrimSpace(record.ID) == "" || strings.TrimSpace(record.RelayWorkspaceID) == "" {
			continue
		}
		candidates = append(candidates, record)
	}
	if len(candidates) == 0 {
		return workspaceRecord{}, false, nil
	}

	workspaces, err := listCloudWorkspaces(cloud)
	if err != nil {
		return workspaceRecord{}, false, fmt.Errorf("verify the existing workspace against the current Cloud session: %w", err)
	}
	for _, record := range candidates {
		for _, workspace := range workspaces {
			if strings.TrimSpace(record.ID) != workspace.ID {
				continue
			}
			resolved, err := resolveCloudWorkspaceForRelayfile(cloud, workspace.ID)
			if err != nil {
				return workspaceRecord{}, false, err
			}
			record.ID = resolved.CloudWorkspaceID
			record.RelayWorkspaceID = resolved.RelayfileWorkspaceID
			record.CloudAPIURL = strings.TrimRight(strings.TrimSpace(cloud.APIURL), "/")
			if record.AgentName == "" {
				record.AgentName = "relayfile-cli"
			}
			if len(record.Scopes) == 0 {
				record.Scopes = append([]string(nil), defaultJoinScopes...)
			}
			return record, true, nil
		}
	}
	return workspaceRecord{}, false, nil
}

func resolveCloudWorkspaceForRelayfile(cloud cloudCredentials, workspaceID string) (cloudWorkspaceResolveResponse, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID == "" {
		return cloudWorkspaceResolveResponse{}, errors.New("resolve cloud workspace for Relayfile: workspace id is required after the create step")
	}
	client, err := newAPIClient(cloud.APIURL, cloud.AccessToken)
	if err != nil {
		return cloudWorkspaceResolveResponse{}, err
	}
	var resolved cloudWorkspaceResolveResponse
	if err := client.getJSON(context.Background(), fmt.Sprintf("/api/v1/workspaces/%s/resolve", url.PathEscape(workspaceID)), &resolved); err != nil {
		return cloudWorkspaceResolveResponse{}, fmt.Errorf(
			"resolve the workspace after the create step: Cloud did not provision a Relayfile workspace for %s: %w",
			workspaceID,
			err,
		)
	}
	resolved.CloudWorkspaceID = strings.TrimSpace(resolved.CloudWorkspaceID)
	resolved.RelayfileWorkspaceID = strings.TrimSpace(resolved.RelayfileWorkspaceID)
	if resolved.RelayfileWorkspaceID == "" {
		return cloudWorkspaceResolveResponse{}, errors.New("resolve the workspace after the create step: Cloud did not return relayfileWorkspaceId; workspace provisioning did not complete")
	}
	if resolved.CloudWorkspaceID == "" {
		// The Relayfile workspace exists — provisioning DID complete — but
		// Cloud reports no Cloud workspace bound to it. Every id the rest of
		// setup needs (delegated-token, integrations, mount) is authorized
		// through that binding, so continuing here only trades this error for
		// an opaque `404 workspace_not_found` on the delegated-token call.
		// Fail at the step that can actually name the cause.
		return cloudWorkspaceResolveResponse{}, fmt.Errorf(
			"resolve the workspace after the create step: Cloud resolved Relayfile workspace %s but returned cloudWorkspaceId: null, so the new workspace is not bound to a Cloud workspace and cannot mint delegated credentials; this binding has to be established by Cloud at create time (relayfile cannot create it), so run setup against a Cloud workspace that is already bound",
			resolved.RelayfileWorkspaceID,
		)
	}
	return resolved, nil
}

func listCloudWorkspaces(cloud cloudCredentials) ([]cloudWorkspaceSummary, error) {
	client, err := newAPIClient(cloud.APIURL, cloud.AccessToken)
	if err != nil {
		return nil, err
	}
	var response cloudWorkspaceListResponse
	if err := client.getJSON(context.Background(), "/api/v1/workspaces", &response); err != nil {
		return nil, fmt.Errorf("list Cloud workspaces: %w", err)
	}
	workspaces := make([]cloudWorkspaceSummary, 0, len(response.Workspaces))
	for _, workspace := range response.Workspaces {
		workspace.ID = strings.TrimSpace(workspace.ID)
		workspace.Slug = strings.TrimSpace(workspace.Slug)
		workspace.Name = strings.TrimSpace(workspace.Name)
		if workspace.ID == "" {
			continue
		}
		if workspace.Slug == "" {
			workspace.Slug = workspace.ID
		}
		if workspace.Name == "" {
			workspace.Name = workspace.Slug
		}
		workspaces = append(workspaces, workspace)
	}
	sort.Slice(workspaces, func(i, j int) bool {
		return strings.ToLower(workspaces[i].Name) < strings.ToLower(workspaces[j].Name)
	})
	return workspaces, nil
}

func delegatedRelayfileTokenViaCloud(cloud cloudCredentials, workspaceID, agentName string, scopes []string) (delegatedauth.Bundle, error) {
	if agentName == "" {
		agentName = "relayfile-cli"
	}
	if len(scopes) == 0 {
		scopes = append([]string(nil), defaultJoinScopes...)
	}
	client, err := newAPIClient(cloud.APIURL, cloud.AccessToken)
	if err != nil {
		return delegatedauth.Bundle{}, err
	}
	var bundle delegatedauth.Bundle
	if err := client.postJSON(
		context.Background(),
		fmt.Sprintf("/api/v1/workspaces/%s/relayfile/delegated-token", url.PathEscape(workspaceID)),
		cloudRelayfileDelegatedTokenRequest{
			AgentName: agentName,
			Scopes:    scopes,
		},
		&bundle,
	); err != nil {
		return delegatedauth.Bundle{}, mapDelegatedTokenCloudError(err)
	}
	if bundle.Workspace() == "" {
		bundle.RelayfileWorkspaceID = workspaceID
	}
	if len(bundle.Scopes) == 0 {
		bundle.Scopes = append([]string(nil), scopes...)
	}
	if err := bundle.ValidateForUse(); err != nil {
		return delegatedauth.Bundle{}, fmt.Errorf("delegated relayfile credential bundle invalid: %w", err)
	}
	return bundle, nil
}

type delegatedBootstrapOptions struct {
	ProvisionMessagingOnly bool
}

func bootstrapDelegatedCredentialsFromAgentRelay(workspaceValue string, scopes []string) (workspaceRecord, string, error) {
	record, path, _, err := bootstrapDelegatedCredentialsFromAgentRelayWithOptions(workspaceValue, scopes, delegatedBootstrapOptions{})
	return record, path, err
}

func bootstrapDelegatedCredentialsFromAgentRelayWithOptions(workspaceValue string, scopes []string, options delegatedBootstrapOptions) (workspaceRecord, string, bool, error) {
	cloudCreds, err := cloudCredentialsFromAgentRelay()
	if err != nil {
		return workspaceRecord{}, "", false, err
	}
	workspace, err := activeWorkspaceFromAgentRelay()
	if err != nil {
		var messagingOnly *agentRelayMessagingOnlyWorkspaceError
		if !options.ProvisionMessagingOnly || !errors.As(err, &messagingOnly) {
			return workspaceRecord{}, "", false, err
		}
		requested := strings.TrimSpace(workspaceValue)
		if requested != "" && !strings.EqualFold(requested, "active") && requested != strings.TrimSpace(messagingOnly.Name) {
			return workspaceRecord{}, "", false, fmt.Errorf("active messaging-only Agent Relay workspace %q does not match requested workspace %q", messagingOnly.Name, workspaceValue)
		}
		record, path, provisionErr := provisionRelayfileWorkspaceForMessagingOnly(cloudCreds, messagingOnly.Name, scopes)
		return record, path, true, provisionErr
	}
	if !agentRelayWorkspaceMatches(workspaceValue, workspace) {
		return workspaceRecord{}, "", false, fmt.Errorf("active agent-relay workspace %s does not match requested workspace %q", workspace.Name, workspaceValue)
	}
	cloudWorkspaceID := firstNonEmpty(workspace.CloudWorkspaceID, workspace.ID, workspace.RelayfileWorkspaceID)
	if cloudWorkspaceID == "" {
		return workspaceRecord{}, "", false, errors.New("agent-relay workspace active --json did not include a cloud workspace id")
	}
	mintScopes := append([]string(nil), scopes...)
	if len(mintScopes) == 0 {
		mintScopes = append([]string(nil), defaultJoinScopes...)
	}
	recordScopes := delegatedWorkspaceCatalogScopes(cloudWorkspaceID, workspace, mintScopes)
	now := time.Now().UTC().Format(time.RFC3339)
	record := workspaceRecord{
		Name:             firstNonEmpty(workspace.Name, workspace.Slug, workspace.Key, cloudWorkspaceID, workspace.RelayfileWorkspaceID),
		ID:               cloudWorkspaceID,
		RelayWorkspaceID: strings.TrimSpace(workspace.RelayfileWorkspaceID),
		CreatedAt:        now,
		LastUsedAt:       now,
		AgentName:        "relayfile-cli",
		Scopes:           recordScopes,
	}
	delegated, err := delegatedRelayfileTokenViaCloud(cloudCreds, cloudWorkspaceID, record.AgentName, mintScopes)
	if err != nil {
		return workspaceRecord{}, "", false, err
	}
	credsPath := delegatedCredentialsPathForRequest(record.ID, mintScopes)
	if err := delegatedauth.SaveAtomic(credsPath, delegated); err != nil {
		return workspaceRecord{}, "", false, fmt.Errorf("persist delegated relayfile credentials: %w", err)
	}
	persisted, err := persistDelegatedWorkspace(record, delegated, "", true)
	if err != nil {
		return workspaceRecord{}, "", false, err
	}
	return persisted, credsPath, false, nil
}

func provisionRelayfileWorkspaceForMessagingOnly(cloud cloudCredentials, name string, scopes []string) (workspaceRecord, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return workspaceRecord{}, "", fmt.Errorf("the messaging-only workspace did not include a name; run `%s setup --workspace <name>` to create a separate Relayfile-backed workspace", programName())
	}
	// Keep the Relayfile-backed workspace visually distinct from the original
	// Relaycast-only workspace. ensureWorkspaceForSetup deduplicates this name
	// against the local workspace catalog before calling Cloud.
	provisionedName := name + messagingOnlyRelayfileWorkspaceNameSuffix
	record, _, err := ensureWorkspaceForSetup(cloud, provisionedName, "")
	if err != nil {
		return workspaceRecord{}, "", err
	}
	mintScopes := append([]string(nil), scopes...)
	if len(mintScopes) == 0 {
		mintScopes = append([]string(nil), defaultJoinScopes...)
	}
	delegated, err := delegatedRelayfileTokenViaCloud(cloud, record.ID, record.AgentName, mintScopes)
	if err != nil {
		return workspaceRecord{}, "", err
	}
	credsPath := delegatedCredentialsPathForRequest(record.ID, mintScopes)
	if err := delegatedauth.SaveAtomic(credsPath, delegated); err != nil {
		return workspaceRecord{}, "", fmt.Errorf("persist delegated relayfile credentials: %w", err)
	}
	persisted, err := persistDelegatedWorkspace(record, delegated, record.LocalDir, true)
	if err != nil {
		return workspaceRecord{}, "", err
	}
	return persisted, credsPath, nil
}

func delegatedWorkspaceCatalogScopes(cloudWorkspaceID string, workspace agentRelayActiveWorkspace, fallback []string) []string {
	candidates := []string{
		cloudWorkspaceID,
		workspace.RelayfileWorkspaceID,
		workspace.Name,
		workspace.Slug,
		workspace.Key,
		workspace.ID,
	}
	for _, candidate := range candidates {
		if record, ok := workspaceRecordByID(candidate); ok && len(record.Scopes) > 0 {
			return append([]string(nil), record.Scopes...)
		}
		if record, ok := workspaceRecordByName(candidate); ok && len(record.Scopes) > 0 {
			return append([]string(nil), record.Scopes...)
		}
	}
	return append([]string(nil), fallback...)
}

func loadOrBootstrapDelegatedCredentials(workspaceValue string, scopes []string) (delegatedauth.Bundle, string, error) {
	bundle, path, _, err := loadOrBootstrapDelegatedCredentialsWithCovering(workspaceValue, scopes)
	return bundle, path, err
}

func loadOrBootstrapDelegatedCredentialsWithCovering(workspaceValue string, scopes []string) (delegatedauth.Bundle, string, bool, error) {
	bundle, path, err := loadDelegatedCredentialsForRequest("", workspaceValue, scopes)
	if err == nil {
		return bundle, path, false, nil
	}
	if !errors.Is(err, delegatedauth.ErrMissingCredentials) {
		return delegatedauth.Bundle{}, path, false, err
	}
	if covering, coveringPath, found, coveringErr := loadCatalogCoveringCredentials(workspaceValue, scopes); coveringErr != nil {
		return delegatedauth.Bundle{}, path, true, coveringErr
	} else if found {
		return covering, coveringPath, true, nil
	}
	if _, bootstrappedPath, bootstrapErr := bootstrapDelegatedCredentialsFromAgentRelay(workspaceValue, scopes); bootstrapErr != nil {
		return delegatedauth.Bundle{}, path, false, bootstrapErr
	} else if strings.TrimSpace(bootstrappedPath) != "" {
		path = bootstrappedPath
	}
	bundle, path, err = loadDelegatedCredentials(path)
	return bundle, path, false, err
}

func persistDelegatedWorkspace(record workspaceRecord, bundle delegatedauth.Bundle, localDir string, setDefault bool) (workspaceRecord, error) {
	relayWorkspaceID := bundle.Workspace()
	if relayWorkspaceID != "" {
		if strings.TrimSpace(record.ID) == "" {
			record.ID = relayWorkspaceID
		} else if strings.TrimSpace(record.ID) != relayWorkspaceID {
			record.RelayWorkspaceID = relayWorkspaceID
		}
	}
	record.Server = strings.TrimRight(bundle.ServerURL(), "/")
	record.LocalDir = localDir
	record.LastUsedAt = time.Now().UTC().Format(time.RFC3339)
	if record.AgentName == "" {
		record.AgentName = "relayfile-cli"
	}
	if len(record.Scopes) == 0 {
		record.Scopes = append([]string(nil), defaultJoinScopes...)
	}
	return upsertWorkspaceDetails(record)
}

func ensureCloudIntegration(cloudAPIURL, workspaceID, workspaceToken, provider, requestedBackend, localDir string, timeout time.Duration, shouldOpenBrowser bool, stdout io.Writer) (bool, error) {
	provider = requestedIntegrationProviderID(provider)
	logicalProvider := normalizeProviderID(provider)
	savedConnection := loadSavedConnection(localDir, logicalProvider)
	connectionID := strings.TrimSpace(savedConnection.ConnectionID)
	savedBackend := strings.TrimSpace(savedConnection.Backend)
	configMatches := provider == logicalProvider
	if logicalProvider == "gitlab" {
		requestedConfigKey := gitlabAuthConfigKey(provider)
		configMatches = savedConnection.ProviderConfigKey == requestedConfigKey ||
			// Before auth variants, saved GitLab state carried no config key.
			(savedConnection.ProviderConfigKey == "" && requestedConfigKey == "gitlab-relay")
	}
	if connectionID != "" && configMatches && (requestedBackend == "" || requestedBackend == savedBackend) {
		if status, err := cloudIntegrationStatus(cloudAPIURL, workspaceID, workspaceToken, logicalProvider, connectionID); err == nil && cloudIntegrationConnectedForConfig(status, gitlabAuthConfigKey(provider)) {
			fmt.Fprintf(stdout, "%s already connected\n", logicalProvider)
			return false, nil
		}
	}
	if err := connectCloudIntegration(cloudAPIURL, workspaceID, workspaceToken, provider, requestedBackend, localDir, timeout, shouldOpenBrowser, stdout); err != nil {
		return false, err
	}
	return true, nil
}

func connectCloudIntegration(cloudAPIURL, workspaceID, workspaceToken, provider, requestedBackend, localDir string, timeout time.Duration, shouldOpenBrowser bool, stdout io.Writer) error {
	requestedProvider := requestedIntegrationProviderID(provider)
	expectedGitLabConfig := gitlabAuthConfigKey(requestedProvider)
	provider = normalizeProviderID(provider)
	client, err := newAPIClient(cloudAPIURL, workspaceToken)
	if err != nil {
		return err
	}
	// Snapshot the workspace-keyed status BEFORE minting. Cloud answers a
	// workspace-keyed status poll from whatever row already exists for the
	// provider, so a stale ready row would otherwise satisfy this connect the
	// moment polling starts. The baseline is what a later ready status must
	// differ from before it can count as the result of this attempt.
	baseline := newConnectIdentityBaseline(cloudIntegrationStatus(cloudAPIURL, workspaceID, workspaceToken, provider, ""))
	var session cloudConnectSessionResponse
	if err := client.postJSON(context.Background(), fmt.Sprintf("/api/v1/workspaces/%s/integrations/connect-session", url.PathEscape(workspaceID)), cloudConnectSessionRequest{
		AllowedIntegrations: []string{requestedProvider},
		RequestedBackend:    requestedBackend,
	}, &session); err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == 400 || apiErr.StatusCode == 409) && apiErr.Code == "unknown_provider" {
			invalidateIntegrationCatalogCache()
		}
		return fmt.Errorf("create %s connect session: %w", requestedProvider, integrationConnectError(err))
	}

	// Nango connect sessions carry no connection id until OAuth completes, so
	// the mint usually returns none; polling then uses the workspace key and
	// Cloud matches any row for the provider. mintedConnectionID keeps the
	// real identity (or "") so the poll below knows which case it is in.
	mintedConnectionID := strings.TrimSpace(session.ConnectionID)
	connectionID := mintedConnectionID
	if connectionID == "" {
		connectionID = workspaceID
	}
	backend := strings.TrimSpace(session.Backend)
	if backend == "" {
		backend = requestedBackend
	}
	configKey := strings.TrimSpace(session.BackendIntegrationID)
	if configKey == "" {
		configKey = expectedGitLabConfig
	}
	_ = saveIntegrationConnection(localDir, integrationConnectionState{
		Provider:          provider,
		ProviderConfigKey: configKey,
		ConnectionID:      connectionID,
		Backend:           backend,
		ConnectedAt:       time.Now().UTC().Format(time.RFC3339),
		UpdatedAt:         time.Now().UTC().Format(time.RFC3339),
	})

	if connectLink := strings.TrimSpace(session.ConnectLink); connectLink != "" {
		fmt.Fprintf(stdout, "Connect %s: %s\n", provider, connectLink)
		if shouldOpenBrowser {
			if err := openBrowser(connectLink); err != nil {
				return fmt.Errorf("open %s connect link: %w", provider, err)
			}
		}
	} else {
		fmt.Fprintf(stdout, "%s already has a hosted connect session\n", provider)
	}

	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	deadline := time.Now().Add(timeout)
	var statusErr error
	var stale *cloudIntegrationReadyResponse
	// connected records that the poll accepted a row. The status request
	// itself is not bound to ctx, so it can finish (connected) after the
	// deadline has passed; that is a success, not a timeout.
	var connected bool
	// polledWithMintedID is true for the primary poll when the mint returned
	// an id; the workspace-keyed fallback below passes false so that Cloud's
	// "matched" on an arbitrary workspace row is not read as the minted one.
	accept := func(status cloudIntegrationReadyResponse, polledWithMintedID bool) bool {
		if !cloudIntegrationConnectedForConfig(status, expectedGitLabConfig) {
			return false
		}
		if connectStatusBindsMintedIdentity(status, mintedConnectionID, polledWithMintedID) || baseline.evidencesNewConnection(status) {
			return true
		}
		// Connected, but only the row that existed before this attempt.
		// Remember it for the timeout message; never adopt it.
		copied := status
		stale = &copied
		return false
	}
	pollErr := politePoll(ctx, func(pollCtx context.Context) pollResult {
		status, err := cloudIntegrationStatus(cloudAPIURL, workspaceID, workspaceToken, provider, connectionID)
		if err != nil {
			statusErr = integrationConnectError(err)
			return pollResult{err: err, httpStatus: httpStatusFromErr(err), retryAfter: retryAfterFromErr(err), done: true}
		}
		accepted := accept(status, mintedConnectionID != "")
		if !accepted && mintedConnectionID != "" {
			// Some backends (GitLab token connects) bind the finished
			// connection under an id that differs from the minted one, so a
			// workspace-keyed status is consulted too. It is held to the same
			// standard: it must evidence a connection created or re-authed
			// after the mint, not merely any ready row for the provider.
			fallbackStatus, fallbackErr := cloudIntegrationStatus(cloudAPIURL, workspaceID, workspaceToken, provider, "")
			if fallbackErr == nil && accept(fallbackStatus, false) {
				status = fallbackStatus
				accepted = true
			}
		}
		if accepted {
			if resolvedConnectionID := strings.TrimSpace(firstNonEmpty(status.CurrentConnectionID, status.ConnectionID)); resolvedConnectionID != "" && resolvedConnectionID != connectionID {
				connectionID = resolvedConnectionID
				_ = saveIntegrationConnection(localDir, integrationConnectionState{
					Provider:          provider,
					ProviderConfigKey: configKey,
					ConnectionID:      connectionID,
					Backend:           backend,
					ConnectedAt:       time.Now().UTC().Format(time.RFC3339),
					UpdatedAt:         time.Now().UTC().Format(time.RFC3339),
				})
			}
			fmt.Fprintf(stdout, "%s connected. Files will appear under %s/%s as Relayfile syncs in the background.\n", provider, localDir, providerRootDir(provider))
			connected = true
			return pollResult{done: true}
		}
		return pollResult{}
	}, integrationConnectPollOpts)
	if statusErr != nil {
		return statusErr
	}
	if connected {
		return nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || time.Now().After(deadline) {
		if stale != nil {
			return fmt.Errorf("timed out waiting for %s connection after %s: Cloud only reports the %s connection that existed before this attempt%s; finish the connect in the browser and run the command again", provider, timeout, provider, describeStaleConnectStatus(*stale))
		}
		return fmt.Errorf("timed out waiting for %s connection after %s", provider, timeout)
	}
	if pollErr != nil {
		return pollErr
	}
	return nil
}

func cloudIntegrationReady(cloudAPIURL, workspaceID, workspaceToken, provider, connectionID string) (bool, error) {
	status, err := cloudIntegrationStatus(cloudAPIURL, workspaceID, workspaceToken, provider, connectionID)
	if err != nil {
		return false, err
	}
	return cloudIntegrationConnected(status), nil
}

func cloudIntegrationStatus(cloudAPIURL, workspaceID, workspaceToken, provider, connectionID string) (cloudIntegrationReadyResponse, error) {
	provider = normalizeProviderID(provider)
	client, err := newAPIClient(cloudAPIURL, workspaceToken)
	if err != nil {
		return cloudIntegrationReadyResponse{}, err
	}
	query := url.Values{}
	if strings.TrimSpace(connectionID) != "" {
		query.Set("connectionId", connectionID)
	}
	var status cloudIntegrationReadyResponse
	if err := client.getJSON(context.Background(), fmt.Sprintf("/api/v1/workspaces/%s/integrations/%s/status?%s", url.PathEscape(workspaceID), url.PathEscape(provider), query.Encode()), &status); err != nil {
		return cloudIntegrationReadyResponse{}, fmt.Errorf("check %s connection: %w", provider, err)
	}
	return status, nil
}

func cloudIntegrationConnected(status cloudIntegrationReadyResponse) bool {
	if status.ConnectionMatched != nil && !*status.ConnectionMatched {
		return false
	}
	if status.OAuth != nil && status.OAuth.Connected {
		return true
	}
	if status.Ready {
		return true
	}
	switch strings.TrimSpace(strings.ToLower(status.State)) {
	case "connected", "oauth_connected", "sync_queued", "syncing", "ready":
		return true
	default:
		return false
	}
}

func waitForInitialSync(serverURL, token, workspaceID, provider, localDir string, timeout time.Duration, stdout io.Writer) error {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	client, err := newAPIClient(serverURL, token)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Waiting for %s initial sync. Leave this command running; Relayfile is preparing files in the background.\n", provider)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	lastPrinted := time.Time{}
	var finalStatus syncStatusResponse
	var ready bool
	pollErr := politePoll(ctx, func(pollCtx context.Context) pollResult {
		status, err := fetchWorkspaceSyncStatus(client, workspaceID)
		if err != nil {
			return pollResult{err: err, httpStatus: httpStatusFromErr(err), retryAfter: retryAfterFromErr(err)}
		}
		providerStatus, ok := syncProviderByName(status, provider)
		if ok && providerReadyForMirror(client, workspaceID, provider, providerStatus) {
			finalStatus = status
			ready = true
			return pollResult{done: true}
		}
		if time.Since(lastPrinted) >= 5*time.Second {
			lastPrinted = time.Now()
			if ok {
				fmt.Fprintf(stdout, "Syncing %s... lag %ds status=%s\n", provider, providerStatus.LagSeconds, providerStatus.Status)
			} else {
				fmt.Fprintf(stdout, "Waiting for %s sync status...\n", provider)
			}
		}
		return pollResult{}
	}, politeOpts{})

	if ready {
		return writeMirrorStateFile(localDir, buildSyncStateSnapshot(finalStatus, workspaceID, defaultMountMode, defaultMountInterval, localDir, readDaemonPID(localDir), ""))
	}
	if pollErr != nil && !errors.Is(pollErr, context.DeadlineExceeded) && !errors.Is(pollErr, context.Canceled) {
		return pollErr
	}
	fmt.Fprintf(stdout, "%s still syncing in the background. Files will continue to populate. See 'relayfile status'.\n", provider)
	return nil
}

// httpStatusFromErr extracts the HTTP status code from an apiError, returning
// 0 for network errors or non-apiError errors so that politePoll treats them
// as "transport failure, back off exponentially".
func httpStatusFromErr(err error) int {
	if err == nil {
		return 0
	}
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

// retryAfterFromErr extracts the parsed Retry-After hint from an apiError.
// Returns zero if there's no hint (e.g. a transport error or a response
// without the header).
func retryAfterFromErr(err error) time.Duration {
	if err == nil {
		return 0
	}
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		return apiErr.RetryAfter
	}
	return 0
}

func runLogin(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", envOrDefault("RELAYFILE_SERVER", envOrDefault("RELAYFILE_BASE_URL", defaultServerURL)), "relayfile server URL (only used with --api-key)")
	token := fs.String("token", strings.TrimSpace(os.Getenv("RELAYFILE_TOKEN")), "relayfile API token")
	cloudAPIURL := fs.String("cloud-api-url", envOrDefault("RELAYFILE_CLOUD_API_URL", defaultCloudAPIURL), "Relayfile Cloud API URL")
	cloudToken := fs.String("cloud-token", strings.TrimSpace(os.Getenv("RELAYFILE_CLOUD_TOKEN")), "Relayfile Cloud access token; skips browser login when set")
	apiKey := fs.Bool("api-key", false, "use the legacy API-key flow against --server instead of the cloud browser login")
	noOpen := fs.Bool("no-open", false, "print the cloud sign-in URL instead of opening it")
	loginTimeout := fs.Duration("login-timeout", 5*time.Minute, "cloud login timeout")
	workspaceFlag := fs.String("workspace", "", "workspace name or id to refresh; defaults to the active workspace")
	skipWorkspace := fs.Bool("skip-workspace-refresh", false, "sign into the cloud only; do not refresh the workspace token")
	provisionMessagingOnly := fs.Bool("provision-messaging-only", false, "create a separate Relayfile-backed workspace when the active Agent Relay workspace is messaging-only")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"server":                   true,
		"token":                    true,
		"cloud-api-url":            true,
		"cloud-token":              true,
		"api-key":                  false,
		"no-open":                  false,
		"login-timeout":            true,
		"workspace":                true,
		"skip-workspace-refresh":   false,
		"provision-messaging-only": false,
	})); err != nil {
		return err
	}

	if *skipWorkspace && strings.TrimSpace(*workspaceFlag) != "" {
		return errors.New("--workspace cannot be used with --skip-workspace-refresh: pick one")
	}
	if *skipWorkspace && *provisionMessagingOnly {
		return errors.New("--provision-messaging-only cannot be used with --skip-workspace-refresh")
	}

	tokenValue := strings.TrimSpace(*token)
	if *provisionMessagingOnly && (tokenValue != "" || *apiKey) {
		return errors.New("--provision-messaging-only is only available with the Agent Relay cloud login flow")
	}

	// Token explicitly provided → legacy server-credential flow.
	if tokenValue != "" {
		return loginWithAPIKey(strings.TrimSpace(*server), tokenValue, stdout)
	}

	// Legacy interactive prompt, opt-in.
	if *apiKey {
		prompted, err := promptLine(stdin, stdout, "API key: ")
		if err != nil {
			return err
		}
		prompted = strings.TrimSpace(prompted)
		if prompted == "" {
			return errors.New("token is required")
		}
		return loginWithAPIKey(strings.TrimSpace(*server), prompted, stdout)
	}

	if (strings.TrimSpace(*cloudAPIURL) != "" && strings.TrimRight(strings.TrimSpace(*cloudAPIURL), "/") != defaultCloudAPIURL) ||
		strings.TrimSpace(*cloudToken) != "" || *loginTimeout != 5*time.Minute || *skipWorkspace || strings.TrimSpace(*workspaceFlag) != "" {
		fmt.Fprintf(stdout, "warning: %s login delegates cloud sign-in to agent-relay; its cloud flags are deprecated\n", programName())
	}
	if err := runAgentRelayLogin(stdin, stdout, *noOpen); err != nil {
		return err
	}
	if err := removeCredentialFile(cloudCredentialsPath()); err != nil {
		fmt.Fprintf(stdout, "warning: could not clear stale relayfile cloud credentials: %v\n", err)
	}
	if *skipWorkspace {
		fmt.Fprintln(stdout, "Relayfile now uses the active agent-relay cloud session.")
		return nil
	}
	record, _, usedSeparateWorkspace, err := bootstrapDelegatedCredentialsFromAgentRelayWithOptions(
		strings.TrimSpace(*workspaceFlag),
		defaultJoinScopes,
		delegatedBootstrapOptions{ProvisionMessagingOnly: *provisionMessagingOnly},
	)
	if err != nil {
		return fmt.Errorf("bootstrap delegated relayfile credentials: %w", err)
	}
	if usedSeparateWorkspace {
		fmt.Fprintf(stdout, "Relayfile now uses separate Relayfile-backed workspace %s (id: %s). The active messaging-only Agent Relay workspace and its key were left unchanged.\n", record.Name, record.ID)
	} else {
		fmt.Fprintf(stdout, "Relayfile now uses the active agent-relay cloud session and workspace %s.\n", record.Name)
	}
	return nil
}

func runLogout(args []string, stdout io.Writer) error {
	if len(args) > 0 {
		return fmt.Errorf("usage: %s logout", programName())
	}
	cloudRemoved, err := revokeAndClearAgentRelayCloudSession(context.Background())
	if err != nil {
		return err
	}
	removed, err := clearAuthCredentials()
	if err != nil {
		return err
	}
	if cloudRemoved {
		removed++
	}
	if removed == 0 {
		fmt.Fprintln(stdout, "Relayfile is already logged out.")
		return nil
	}
	if cloudRemoved {
		fmt.Fprintln(stdout, "Logged out of Relayfile on this machine. Agent Relay Cloud session revoked.")
	} else {
		fmt.Fprintln(stdout, "Logged out of Relayfile on this machine.")
	}
	return nil
}

func loginWithAPIKey(serverValue, tokenValue string, stdout io.Writer) error {
	serverValue = strings.TrimSpace(serverValue)
	if serverValue == "" {
		serverValue = defaultServerURL
	}
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(serverValue, "/")+"/health", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tokenValue)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("health check failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health check failed with status %d", resp.StatusCode)
	}

	creds := credentials{
		Server:    strings.TrimRight(serverValue, "/"),
		Token:     tokenValue,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := saveCredentials(creds); err != nil {
		return err
	}
	if err := removeCredentialFile(cloudCredentialsPath()); err != nil {
		return fmt.Errorf("clear stale cloud credentials: %w", err)
	}
	fmt.Fprintf(stdout, "Stored credentials for %s\n", creds.Server)
	return nil
}

func runWorkspace(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("workspace subcommand is required: create, join, use, list, current, view, status, or delete")
	}
	switch args[0] {
	case "create":
		return runWorkspaceCreate(args[1:], stdout)
	case "join":
		return runWorkspaceJoin(args[1:], stdout)
	case "use":
		return runWorkspaceUse(args[1:], stdout)
	case "list":
		return runWorkspaceList(args[1:], stdout)
	case "current":
		return runWorkspaceCurrent(args[1:], stdout)
	case "view":
		return runWorkspaceView(args[1:], stdout)
	case "status":
		return runWorkspaceStatus(args[1:], stdout)
	case "delete":
		return runWorkspaceDelete(args[1:], stdin, stdout)
	default:
		return fmt.Errorf("unknown workspace subcommand %q", args[0])
	}
}

func runIntegration(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("integration subcommand is required: connect, available, search, events, describe, list, disconnect, adopt, set-metadata, bind, or unbind")
	}
	switch args[0] {
	case "connect":
		return runIntegrationConnect(args[1:], stdin, stdout)
	case "available", "catalog", "providers":
		return runIntegrationAvailable(args[1:], stdout)
	case "search":
		return runIntegrationSearch(args[1:], stdout)
	case "events":
		return runIntegrationEvents(args[1:], stdout)
	case "describe":
		return runIntegrationDescribe(args[1:], stdout)
	case "list":
		return runIntegrationList(args[1:], stdout)
	case "disconnect":
		return runIntegrationDisconnect(args[1:], stdin, stdout)
	case "adopt":
		return runIntegrationAdopt(args[1:], stdin, stdout)
	case "set-metadata":
		return runIntegrationSetMetadata(args[1:], stdin, stdout)
	case "bind":
		return runIntegrationBind(args[1:], stdout)
	case "resolve-path":
		return runIntegrationResolvePath(args[1:], stdout)
	case "unbind":
		return runIntegrationUnbind(args[1:], stdout)
	case "writeback-secret":
		return runIntegrationWritebackSecret(args[1:], stdout)
	default:
		return fmt.Errorf("unknown integration subcommand %q", args[0])
	}
}

type relayIntegrationBindInput struct {
	Provider                       string
	Resource                       string
	Channel                        string
	WebhookID                      string
	WebhookToken                   string
	SubscriptionID                 string
	WebhookSubscriptionID          string
	WebhookSubscriptionWorkspaceID string
}

func bindRelayIntegration(input relayIntegrationBindInput) (relayIntegrationBinding, bool, string, error) {
	provider := normalizeProviderID(input.Provider)
	if err := validateLocalProviderID(provider); err != nil {
		return relayIntegrationBinding{}, false, "", err
	}
	resolved, err := resolveIntegrationBindPathGlob(provider, input.Resource)
	if err != nil {
		return relayIntegrationBinding{}, false, "", err
	}
	binding := relayIntegrationBinding{
		Provider:                       provider,
		PathGlob:                       resolved.PathGlob,
		Channel:                        strings.TrimSpace(input.Channel),
		WebhookID:                      strings.TrimSpace(input.WebhookID),
		WebhookToken:                   strings.TrimSpace(input.WebhookToken),
		SubscriptionID:                 strings.TrimSpace(input.SubscriptionID),
		WebhookSubscriptionID:          strings.TrimSpace(input.WebhookSubscriptionID),
		WebhookSubscriptionWorkspaceID: strings.TrimSpace(input.WebhookSubscriptionWorkspaceID),
	}
	if binding.Channel == "" {
		return relayIntegrationBinding{}, false, "", errors.New("--channel is required")
	}
	if binding.WebhookID == "" {
		return relayIntegrationBinding{}, false, "", errors.New("--webhook is required")
	}
	if binding.WebhookToken == "" {
		return relayIntegrationBinding{}, false, "", errors.New("--webhook-token is required")
	}
	// The subscription id and its workspace pin are an atomic pair in BOTH
	// directions: a workspace without its id could only produce a mismatched
	// (oldSub, newWs) record, and a NEW id without its workspace would be
	// unpinned — unretryable across an active-workspace switch. A legacy
	// unpinned pair survives only when a replacement omits both fields.
	if binding.WebhookSubscriptionWorkspaceID != "" && binding.WebhookSubscriptionID == "" {
		return relayIntegrationBinding{}, false, "", errors.New("--webhook-subscription-workspace requires --webhook-subscription")
	}
	if binding.WebhookSubscriptionID != "" && binding.WebhookSubscriptionWorkspaceID == "" {
		return relayIntegrationBinding{}, false, "", errors.New("--webhook-subscription requires --webhook-subscription-workspace")
	}
	relayIntegrationBindingsMu.Lock()
	defer relayIntegrationBindingsMu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	bindings, err := readRelayIntegrationBindings()
	if err != nil {
		return relayIntegrationBinding{}, false, "", err
	}
	replaced := false
	for i := range bindings {
		if bindings[i].Provider == binding.Provider && bindings[i].PathGlob == binding.PathGlob {
			binding.CreatedAt = bindings[i].CreatedAt
			binding.UpdatedAt = now
			if binding.CreatedAt == "" {
				binding.CreatedAt = now
			}
			if binding.SubscriptionID == "" {
				binding.SubscriptionID = bindings[i].SubscriptionID
			}
			// The (id, workspace) pin is preserved as an ATOMIC PAIR, and only
			// when the replacement omits the id entirely (legacy/partial
			// caller). A replacement that PROVIDES a new id takes its own
			// workspace exactly as given — inheriting the old workspace would
			// pin the new subscription to the wrong place.
			if binding.WebhookSubscriptionID == "" {
				binding.WebhookSubscriptionID = bindings[i].WebhookSubscriptionID
				binding.WebhookSubscriptionWorkspaceID = bindings[i].WebhookSubscriptionWorkspaceID
			}
			bindings[i] = binding
			replaced = true
			break
		}
	}
	if !replaced {
		binding.CreatedAt = now
		binding.UpdatedAt = now
		bindings = append(bindings, binding)
	}
	if err := writeRelayIntegrationBindings(bindings); err != nil {
		return relayIntegrationBinding{}, false, "", err
	}
	return binding, replaced, resolved.Warning, nil
}

func runIntegrationBind(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("integration bind", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	list := fs.Bool("list", false, "list active relay bindings as JSON")
	_ = fs.Bool("json", false, "accepted for consistency with other JSON-emitting integration commands")
	channel := fs.String("channel", "", "relay channel to receive provider records")
	webhookID := fs.String("webhook", "", "RelayCast inbound webhook id")
	webhookToken := fs.String("webhook-token", "", "RelayCast inbound webhook token")
	subscriptionID := fs.String("subscription", "", "relay integration subscription id")
	webhookSubscriptionID := fs.String("webhook-subscription", "", "relayfile-cloud inbound webhook subscription id")
	webhookSubscriptionWorkspaceID := fs.String("webhook-subscription-workspace", "", "workspace the webhook subscription was created in (pairs with --webhook-subscription)")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"list":                           false,
		"channel":                        true,
		"webhook":                        true,
		"webhook-token":                  true,
		"subscription":                   true,
		"webhook-subscription":           true,
		"webhook-subscription-workspace": true,
		"json":                           false,
	})); err != nil {
		return err
	}
	if *list {
		if fs.NArg() != 0 {
			return fmt.Errorf("usage: %s integration bind --list", programName())
		}
		bindings, err := listRelayIntegrationBindings()
		if err != nil {
			return err
		}
		return writeJSON(stdout, bindings)
	}
	if fs.NArg() != 2 {
		return fmt.Errorf("usage: %s integration bind PROVIDER RESOURCE_OR_PATH_GLOB --channel CHANNEL --webhook ID --webhook-token TOKEN [--subscription ID] [--webhook-subscription ID --webhook-subscription-workspace WS]", programName())
	}
	binding, replaced, warning, err := bindRelayIntegration(relayIntegrationBindInput{
		Provider:                       fs.Arg(0),
		Resource:                       fs.Arg(1),
		Channel:                        *channel,
		WebhookID:                      *webhookID,
		WebhookToken:                   *webhookToken,
		SubscriptionID:                 *subscriptionID,
		WebhookSubscriptionID:          *webhookSubscriptionID,
		WebhookSubscriptionWorkspaceID: *webhookSubscriptionWorkspaceID,
	})
	if err != nil {
		return err
	}
	if warning != "" {
		fmt.Fprintf(stdout, "Warning: %s\n", warning)
	}
	if replaced {
		fmt.Fprintf(stdout, "%s binding updated: %s -> %s\n", binding.Provider, binding.PathGlob, binding.Channel)
	} else {
		fmt.Fprintf(stdout, "%s binding created: %s -> %s\n", binding.Provider, binding.PathGlob, binding.Channel)
	}
	return nil
}

func runIntegrationResolvePath(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("integration resolve-path", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOutput := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"json": false,
	})); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return fmt.Errorf("usage: %s integration resolve-path PROVIDER RESOURCE [--json]", programName())
	}
	provider := normalizeProviderID(fs.Arg(0))
	if err := validateLocalProviderID(provider); err != nil {
		return err
	}
	resolved, err := resolveIntegrationBindPathGlob(provider, fs.Arg(1))
	if err != nil {
		return err
	}
	if *jsonOutput {
		return writeJSON(stdout, struct {
			Provider string `json:"provider"`
			Resource string `json:"resource"`
			PathGlob string `json:"pathGlob"`
			Warning  string `json:"warning,omitempty"`
		}{
			Provider: provider,
			Resource: strings.TrimSpace(fs.Arg(1)),
			PathGlob: resolved.PathGlob,
			Warning:  resolved.Warning,
		})
	}
	if resolved.Warning != "" {
		fmt.Fprintf(stdout, "Warning: %s\n", resolved.Warning)
	}
	fmt.Fprintln(stdout, resolved.PathGlob)
	return nil
}

type relayIntegrationUnbindResult struct {
	Provider string
	PathGlob string
	Removed  int
	Warning  string
}

func unbindRelayIntegration(providerValue, resourceValue string) (relayIntegrationUnbindResult, error) {
	provider := normalizeProviderID(providerValue)
	if err := validateLocalProviderID(provider); err != nil {
		return relayIntegrationUnbindResult{}, err
	}
	pathGlob := strings.TrimSpace(resourceValue)
	matchGlobs := []string{}
	if pathGlob != "" {
		matchGlobs = append(matchGlobs, pathGlob)
	}
	warning := ""
	nativeResource := pathGlob != "" && !strings.HasPrefix(pathGlob, "/")
	if nativeResource {
		resolved, err := resolveIntegrationBindPathGlob(provider, pathGlob)
		if err != nil {
			return relayIntegrationUnbindResult{}, err
		}
		pathGlob = resolved.PathGlob
		matchGlobs = append([]string{pathGlob}, fallbackUnbindPathGlobsForNativeResource(provider)...)
		warning = resolved.Warning
	}
	relayIntegrationBindingsMu.Lock()
	defer relayIntegrationBindingsMu.Unlock()
	bindings, err := readRelayIntegrationBindings()
	if err != nil {
		return relayIntegrationUnbindResult{}, err
	}
	kept := bindings[:0]
	removed := 0
	for _, binding := range bindings {
		if binding.Provider == provider && (pathGlob == "" || pathGlobMatchesAny(binding.PathGlob, matchGlobs)) {
			removed++
			continue
		}
		kept = append(kept, binding)
	}
	if removed == 0 {
		if pathGlob != "" {
			return relayIntegrationUnbindResult{}, fmt.Errorf("no binding found for provider %q with path glob %q", provider, pathGlob)
		}
		return relayIntegrationUnbindResult{}, fmt.Errorf("no binding found for provider %q", provider)
	}
	if err := writeRelayIntegrationBindings(kept); err != nil {
		return relayIntegrationUnbindResult{}, err
	}
	return relayIntegrationUnbindResult{
		Provider: provider,
		PathGlob: pathGlob,
		Removed:  removed,
		Warning:  warning,
	}, nil
}

func runIntegrationUnbind(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("integration unbind", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	resource := fs.String("resource", "", "path glob/resource to unbind")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"resource": true,
	})); err != nil {
		return err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return fmt.Errorf("usage: %s integration unbind PROVIDER [RESOURCE_OR_PATH_GLOB|--resource RESOURCE_OR_PATH_GLOB]", programName())
	}
	pathGlob := strings.TrimSpace(*resource)
	if fs.NArg() == 2 {
		if pathGlob != "" {
			return errors.New("pass RESOURCE_OR_PATH_GLOB either positionally or with --resource, not both")
		}
		pathGlob = strings.TrimSpace(fs.Arg(1))
	}
	result, err := unbindRelayIntegration(fs.Arg(0), pathGlob)
	if err != nil {
		return err
	}
	if result.Warning != "" {
		fmt.Fprintf(stdout, "Warning: %s\n", result.Warning)
	}
	if result.PathGlob == "" {
		fmt.Fprintf(stdout, "%s bindings removed: %d\n", result.Provider, result.Removed)
	} else {
		fmt.Fprintf(stdout, "%s binding removed: %s\n", result.Provider, result.PathGlob)
	}
	return nil
}

// writebackSecretResponse is the relayfile-cloud GET writeback-secret payload.
type writebackSecretResponse struct {
	OK   bool `json:"ok"`
	Data struct {
		URL    string `json:"url"`
		Secret string `json:"secret"`
	} `json:"data"`
}

// runIntegrationWritebackSecret fetches the per-channel writeback signing secret
// (and ingress URL) for a relay channel from relayfile-cloud, over the
// authenticated relayfile session. The relay CLI calls this at `subscribe` time
// and signs the relay subscription with the returned secret, so there is no
// static shared secret to provision. The secret is derived server-side from the
// internal master key, so this endpoint just returns it to the workspace owner.
func runIntegrationWritebackSecret(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("integration writeback-secret", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	channel := fs.String("channel", "", "relay channel the binding delivers to")
	jsonOutput := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace": true,
		"channel":   true,
		"json":      false,
	})); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("usage: %s integration writeback-secret --channel CHANNEL [--workspace WS] [--json]", programName())
	}
	channelValue := strings.TrimSpace(*channel)
	if channelValue == "" {
		return errors.New("--channel is required")
	}

	commandClient, err := prepareWorkspaceCommandClient(strings.TrimSpace(*workspaceName), "", "", defaultJoinScopes)
	if err != nil {
		return err
	}
	workspaceID := strings.TrimSpace(commandClient.workspaceID)
	if workspaceID == "" {
		return errors.New("could not resolve relayfile workspace id")
	}

	path := fmt.Sprintf(
		"/v1/workspaces/%s/integrations/relay/writeback-secret?channel=%s",
		url.PathEscape(workspaceID),
		url.QueryEscape(channelValue),
	)
	var resp writebackSecretResponse
	if err := commandClient.client.getJSON(context.Background(), path, &resp); err != nil {
		return fmt.Errorf("fetch writeback secret: %w", err)
	}
	if !resp.OK {
		return errors.New("relayfile-cloud returned an unsuccessful writeback-secret response")
	}
	if strings.TrimSpace(resp.Data.Secret) == "" {
		return errors.New("relayfile-cloud returned an empty writeback secret")
	}

	if *jsonOutput {
		// Include the resolved workspace id so callers can pin later
		// webhook-subscription operations to the same workspace even if the
		// daemon's active workspace changes between runs.
		return writeJSON(stdout, struct {
			URL         string `json:"url"`
			Secret      string `json:"secret"`
			WorkspaceID string `json:"workspaceId"`
		}{URL: resp.Data.URL, Secret: resp.Data.Secret, WorkspaceID: workspaceID})
	}
	fmt.Fprintf(stdout, "url: %s\nsecret: %s\n", resp.Data.URL, resp.Data.Secret)
	return nil
}

func runIntegrationConnect(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("integration connect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	cloudAPIURL := fs.String("cloud-api-url", envOrDefault("RELAYFILE_CLOUD_API_URL", defaultCloudAPIURL), "Relayfile Cloud API URL")
	backend := fs.String("backend", "", "integration backend to request (nango or composio)")
	noOpen := fs.Bool("no-open", false, "print the hosted URL instead of opening it")
	timeout := fs.Duration("timeout", 5*time.Minute, "integration readiness timeout")
	waitSync := fs.Bool("wait-sync", false, "wait for initial sync before returning")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace":     true,
		"cloud-api-url": true,
		"backend":       true,
		"no-open":       false,
		"timeout":       true,
		"wait-sync":     false,
	})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: %s integration connect PROVIDER [--backend BACKEND] [--workspace NAME] [--no-open] [--timeout 5m] [--wait-sync]", programName())
	}
	provider := normalizeProviderID(fs.Arg(0))
	connectProvider := requestedIntegrationProviderID(fs.Arg(0))
	requestedBackend, err := normalizeIntegrationBackend(*backend)
	if err != nil {
		return err
	}
	record, err := resolveWorkspaceRecord(strings.TrimSpace(*workspaceName))
	if err != nil {
		return err
	}
	cloudCreds, err := ensureCloudCredentials(strings.TrimSpace(*cloudAPIURL), "", 5*time.Minute, false, stdout)
	if err != nil {
		return err
	}
	delegated, err := delegatedRelayfileTokenViaCloud(cloudCreds, record.ID, record.AgentName, record.Scopes)
	if err != nil {
		return err
	}
	if err := delegatedauth.SaveAtomic(delegatedCredentialsPathForRequest(record.ID, record.Scopes), delegated); err != nil {
		return fmt.Errorf("persist delegated relayfile credentials: %w", err)
	}
	record, err = persistDelegatedWorkspace(record, delegated, record.LocalDir, true)
	if err != nil {
		return err
	}
	createdConnection, err := ensureCloudIntegration(cloudCreds.APIURL, record.ID, cloudCreds.AccessToken, connectProvider, requestedBackend, record.LocalDir, *timeout, !*noOpen, stdout)
	if err != nil {
		return err
	}
	relayWorkspaceID := delegated.Workspace()
	if relayWorkspaceID != "" && relayWorkspaceID != record.ID {
		fmt.Fprintf(stdout, "Workspace: %s (Relayfile runtime: %s)\n", record.ID, relayWorkspaceID)
	}
	// Atlassian-family providers: a single OAuth grant can cover multiple
	// sites (cloudIds). Cloud's Jira/Confluence sync bails with a clear
	// error if `metadata.cloudId` is unset and the grant has >1 site.
	// Run the site picker here, after OAuth completes but before we wait
	// on the initial sync, so the operator picks a target without having
	// to dive into the Nango dashboard. For other providers this is a
	// no-op so we preserve the existing flow.
	if createdConnection && isAtlassianProvider(provider) {
		if err := runAtlassianSitePicker(cloudCreds.APIURL, record.ID, cloudCreds.AccessToken, provider, stdin, stdout); err != nil {
			return err
		}
	}
	if *waitSync {
		return waitForInitialSync(delegated.ServerURL(), delegated.BearerToken(), relayWorkspaceID, provider, record.LocalDir, *timeout, stdout)
	}
	if record.LocalDir != "" {
		fmt.Fprintf(stdout, "Run `%s mount %s %s` to mirror files locally, or rerun with --wait-sync to block until initial data is ready.\n", programName(), record.ID, record.LocalDir)
	} else {
		fmt.Fprintf(stdout, "Run `%s mount` to mirror files locally, or rerun with --wait-sync to block until initial data is ready.\n", programName())
	}
	return nil
}

func isAtlassianProvider(provider string) bool {
	switch provider {
	case "jira", "confluence":
		return true
	}
	return false
}

// accessibleResourceEntry mirrors the SDK-facing shape returned by Cloud's
// GET .../accessible-resources route. Cloud already normalizes the upstream
// Atlassian payload, so the CLI only needs id+url here. We keep name and
// avatarUrl so the picker can render a friendly label.
type accessibleResourceEntry struct {
	ID        string   `json:"id"`
	URL       string   `json:"url"`
	Name      string   `json:"name,omitempty"`
	Scopes    []string `json:"scopes,omitempty"`
	AvatarURL string   `json:"avatarUrl,omitempty"`
}

type accessibleResourcesResponse struct {
	OK        bool                      `json:"ok"`
	Resources []accessibleResourceEntry `json:"resources"`
}

// runAtlassianSitePicker fetches the accessible resources for `provider`
// and, depending on how many came back, either:
//   - 0: warns and exits (something is upstream-wrong; surfacing as error
//     prevents the operator from sitting through a 5-minute initial-sync
//     wait that will never succeed).
//   - 1: auto-binds the single site as { cloudId, baseUrl } and logs a
//     "auto-selected" line so the operator sees what happened.
//   - >1: prompts interactively with a numbered picker. Default to 1 on
//     blank input, validate range, retry up to 3 times on invalid input.
//
// The picked metadata is forwarded to Cloud's PUT .../metadata which
// hands it to nango.setMetadata. On success the CLI prints a confirmation
// before falling through to the initial-sync wait so the operator knows
// which site they bound.
func runAtlassianSitePicker(cloudAPIURL, workspaceID, workspaceToken, provider string, stdin io.Reader, stdout io.Writer) error {
	client, err := newAPIClient(cloudAPIURL, workspaceToken)
	if err != nil {
		return err
	}
	var resp accessibleResourcesResponse
	if err := client.getJSON(
		context.Background(),
		fmt.Sprintf("/api/v1/workspaces/%s/integrations/%s/accessible-resources", url.PathEscape(workspaceID), url.PathEscape(provider)),
		&resp,
	); err != nil {
		return fmt.Errorf("list %s accessible resources: %w", provider, err)
	}
	resources := resp.Resources
	if len(resources) == 0 {
		// Upstream gave us zero sites — there's nothing we can bind, so
		// continuing the connect flow would just bake in a guaranteed
		// failure later. Fail fast with a message that points at the
		// likely root causes (revoked OAuth grant or missing scopes).
		fmt.Fprintf(stdout, "Warning: %s reports zero accessible sites for this OAuth grant.\n", provider)
		fmt.Fprintln(stdout, "  Check that the operator who completed OAuth has access to at least one Atlassian site,")
		fmt.Fprintln(stdout, "  and that the grant covers the required scopes.")
		return fmt.Errorf("%s accessible-resources returned 0 sites", provider)
	}
	var chosen accessibleResourceEntry
	if len(resources) == 1 {
		chosen = resources[0]
		label := chosen.URL
		if chosen.Name != "" {
			label = fmt.Sprintf("%s (%s)", chosen.Name, chosen.URL)
		}
		fmt.Fprintf(stdout, "Auto-selected site %s for %s\n", label, provider)
	} else {
		picked, err := promptAtlassianSiteChoice(resources, stdin, stdout)
		if err != nil {
			return err
		}
		chosen = picked
	}
	metadata := map[string]any{
		"cloudId": chosen.ID,
		"baseUrl": chosen.URL,
	}
	bodyBytes, err := json.Marshal(map[string]any{"metadata": metadata})
	if err != nil {
		return err
	}
	if _, _, err := client.do(
		context.Background(),
		http.MethodPut,
		fmt.Sprintf("/api/v1/workspaces/%s/integrations/%s/metadata", url.PathEscape(workspaceID), url.PathEscape(provider)),
		bodyBytes,
	); err != nil {
		return fmt.Errorf("set %s metadata: %w", provider, err)
	}
	fmt.Fprintf(stdout, "%s metadata set: cloudId=%s baseUrl=%s\n", provider, chosen.ID, chosen.URL)
	return nil
}

// promptAtlassianSiteChoice renders the numbered picker and parses the
// operator's response. Defaults to entry 1 on blank input. Retries up to
// 3 times on invalid input (non-numeric or out-of-range) before erroring
// out so an automated/dumb-pipe stdin doesn't loop forever.
//
// We construct a single bufio.Reader for the entire picker rather than
// going through `promptLine`, because `promptLine` creates a new bufio
// reader per call and drops any bytes the previous call buffered past
// the first newline — which breaks the retry loop when stdin is a
// pre-loaded reader (as in tests / piped scripts).
func promptAtlassianSiteChoice(resources []accessibleResourceEntry, stdin io.Reader, stdout io.Writer) (accessibleResourceEntry, error) {
	fmt.Fprintln(stdout, "Multiple Atlassian sites available; choose which to bind to this workspace:")
	for i, r := range resources {
		label := r.URL
		if r.Name != "" {
			label = fmt.Sprintf("%s  (%s)", r.URL, r.Name)
		}
		fmt.Fprintf(stdout, "  [%d] %s  (cloudId=%s)\n", i+1, label, r.ID)
	}
	reader := bufio.NewReader(stdin)
	const maxAttempts = 3
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if _, err := io.WriteString(stdout, "Site number [1]: "); err != nil {
			return accessibleResourceEntry{}, err
		}
		raw, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return accessibleResourceEntry{}, err
		}
		answer := strings.TrimSpace(raw)
		if answer == "" {
			// Two cases: operator hit enter (default to 1) OR stdin is
			// closed/exhausted. Either way the "default to 1" behaviour
			// is operator-friendly and matches the prompt text.
			if errors.Is(err, io.EOF) && raw == "" {
				// Truly empty stdin — accept default and bail before we
				// loop forever on the same EOF.
				return resources[0], nil
			}
			return resources[0], nil
		}
		idx, err := strconv.Atoi(answer)
		if err != nil || idx < 1 || idx > len(resources) {
			fmt.Fprintf(stdout, "Invalid choice %q; pick a number between 1 and %d.\n", answer, len(resources))
			continue
		}
		return resources[idx-1], nil
	}
	return accessibleResourceEntry{}, fmt.Errorf("could not read a valid site selection after %d attempts", maxAttempts)
}

func runIntegrationSearch(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("integration search", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cloudAPIURL := fs.String("cloud-api-url", envOrDefault("RELAYFILE_CLOUD_API_URL", defaultCloudAPIURL), "Relayfile Cloud API URL")
	backend := fs.String("backend", "", "filter by backend (nango or composio)")
	jsonOutput := fs.Bool("json", false, "emit JSON")
	refresh := fs.Bool("refresh", false, "refresh the cached provider catalog")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"cloud-api-url": true,
		"backend":       true,
		"json":          false,
		"refresh":       false,
	})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: %s integration search QUERY [--backend BACKEND] [--json] [--refresh]", programName())
	}
	availableArgs := []string{
		"--cloud-api-url", *cloudAPIURL,
		"--search", fs.Arg(0),
	}
	if strings.TrimSpace(*backend) != "" {
		availableArgs = append(availableArgs, "--backend", *backend)
	}
	if *jsonOutput {
		availableArgs = append(availableArgs, "--json")
	}
	if *refresh {
		availableArgs = append(availableArgs, "--refresh")
	}
	return runIntegrationAvailable(availableArgs, stdout)
}

func runIntegrationAvailable(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("integration available", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cloudAPIURL := fs.String("cloud-api-url", envOrDefault("RELAYFILE_CLOUD_API_URL", defaultCloudAPIURL), "Relayfile Cloud API URL")
	backend := fs.String("backend", "", "filter by backend (nango or composio)")
	search := fs.String("search", "", "search provider id, display name, category, backend, or event name")
	jsonOutput := fs.Bool("json", false, "emit JSON")
	refresh := fs.Bool("refresh", false, "refresh the cached provider catalog")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"cloud-api-url": true,
		"backend":       true,
		"search":        true,
		"json":          false,
		"refresh":       false,
	})); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("usage: %s integration available [--search QUERY] [--backend BACKEND] [--json] [--refresh]", programName())
	}
	requestedBackend, err := normalizeIntegrationBackend(*backend)
	if err != nil {
		return err
	}
	entries, err := loadAvailableIntegrationCatalog(strings.TrimSpace(*cloudAPIURL), *refresh)
	if err != nil {
		return err
	}
	filterBackend := requestedBackend
	if filterBackend != "" && !catalogEntriesHaveBackendMetadata(entries) {
		filterBackend = ""
	}
	entries = filterIntegrationCatalog(entries, filterBackend, strings.TrimSpace(*search))
	if *jsonOutput {
		return writeJSON(stdout, entries)
	}
	if len(entries) == 0 {
		fmt.Fprintln(stdout, "No matching integrations")
		return nil
	}
	fmt.Fprintln(stdout, "provider\tdisplay_name\tbackends\tvfs_root")
	for _, entry := range entries {
		fmt.Fprintf(
			stdout,
			"%s\t%s\t%s\t%s\n",
			entry.ID,
			defaultIfBlank(entry.DisplayName, "-"),
			formatCatalogBackends(entry),
			defaultIfBlank(entry.VFSRoot, "-"),
		)
	}
	return nil
}

func filterIntegrationCatalog(entries []integrationCatalogEntry, backend, query string) []integrationCatalogEntry {
	filtered := make([]integrationCatalogEntry, 0, len(entries))
	query = strings.ToLower(strings.TrimSpace(query))
	for _, entry := range entries {
		if backend != "" && !catalogEntrySupportsBackend(entry, backend) {
			continue
		}
		if query != "" && !catalogEntryMatchesQuery(entry, query) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func catalogEntrySupportsBackend(entry integrationCatalogEntry, backend string) bool {
	if strings.EqualFold(entry.Backend, backend) {
		return true
	}
	for _, candidate := range entry.Backends {
		if strings.EqualFold(candidate, backend) {
			return true
		}
	}
	return false
}

func catalogEntriesHaveBackendMetadata(entries []integrationCatalogEntry) bool {
	for _, entry := range entries {
		if strings.TrimSpace(entry.Backend) != "" || len(entry.Backends) > 0 {
			return true
		}
	}
	return false
}

func catalogEntryMatchesQuery(entry integrationCatalogEntry, query string) bool {
	values := []string{
		entry.ID,
		entry.DisplayName,
		entry.ConfigKey,
		entry.VFSRoot,
		entry.Backend,
		entry.AuthMode,
		entry.Docs,
	}
	values = append(values, entry.Backends...)
	values = append(values, entry.Sources...)
	values = append(values, entry.Categories...)
	for _, event := range entry.Events {
		values = append(values, event.Name)
		values = append(values, event.Native...)
	}
	for _, value := range values {
		if strings.Contains(strings.ToLower(value), query) {
			return true
		}
	}
	return false
}

func formatCatalogBackends(entry integrationCatalogEntry) string {
	backends := append([]string{}, entry.Backends...)
	if len(backends) == 0 && strings.TrimSpace(entry.Backend) != "" {
		backends = append(backends, strings.TrimSpace(entry.Backend))
	}
	if len(backends) == 0 {
		return "-"
	}
	sort.Strings(backends)
	return strings.Join(backends, ",")
}

func runIntegrationList(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("integration list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	jsonOutput := fs.Bool("json", false, "emit JSON")
	cloudAPIURL := fs.String("cloud-api-url", envOrDefault("RELAYFILE_CLOUD_API_URL", defaultCloudAPIURL), "Relayfile Cloud API URL")
	inheritedCloudToken := strings.TrimSpace(os.Getenv("RELAYFILE_CLOUD_TOKEN"))
	cloudToken := fs.String("cloud-token", inheritedCloudToken, "Relayfile Cloud access token")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace":     true,
		"json":          false,
		"cloud-api-url": true,
		"cloud-token":   true,
	})); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("usage: %s integration list [--workspace NAME] [--json] [--cloud-token TOKEN]", programName())
	}
	cloudTokenPassedExplicitly := false
	fs.Visit(func(item *flag.Flag) {
		cloudTokenPassedExplicitly = cloudTokenPassedExplicitly || item.Name == "cloud-token"
	})
	record, err := resolveWorkspaceRecord(strings.TrimSpace(*workspaceName))
	if err != nil {
		return err
	}
	cloudCreds, err := ensureCloudCredentials(strings.TrimSpace(*cloudAPIURL), strings.TrimSpace(*cloudToken), 5*time.Minute, false, io.Discard)
	if err != nil {
		return err
	}
	client, err := newAPIClient(cloudCreds.APIURL, cloudCreds.AccessToken)
	if err != nil {
		return err
	}
	var entries []cloudIntegrationListEntry
	integrationsPath := fmt.Sprintf("/api/v1/workspaces/%s/integrations", url.PathEscape(record.ID))
	err = client.getJSON(context.Background(), integrationsPath, &entries)
	if err != nil && inheritedCloudToken != "" && !cloudTokenPassedExplicitly && isAPIAuthError(err) {
		// A detached control-plane daemon inherits its environment once, while
		// Cloud access tokens rotate. On an authentication failure, refresh from
		// the canonical Agent Relay session and retry once. An explicit CLI flag
		// remains authoritative and is never silently replaced. Preserve the
		// caller-selected endpoint: the refreshed session supplies only the new
		// token and may belong to a different default Cloud deployment.
		refreshAPIURL := client.baseURL
		cloudCreds, refreshErr := ensureCloudCredentials(strings.TrimSpace(*cloudAPIURL), "", 5*time.Minute, false, io.Discard)
		if refreshErr != nil {
			return refreshErr
		}
		client, refreshErr = newAPIClient(refreshAPIURL, cloudCreds.AccessToken)
		if refreshErr != nil {
			return refreshErr
		}
		entries = nil
		err = client.getJSON(context.Background(), integrationsPath, &entries)
	}
	if err != nil {
		return err
	}
	entries = overlayIntegrationListRuntimeStatus(entries, record)
	if *jsonOutput {
		return writeJSON(stdout, entries)
	}
	if relayWorkspaceID := strings.TrimSpace(record.RelayWorkspaceID); relayWorkspaceID != "" && relayWorkspaceID != record.ID {
		fmt.Fprintf(stdout, "Workspace: %s (Relayfile runtime: %s)\n", record.ID, relayWorkspaceID)
	}
	if len(entries) == 0 {
		fmt.Fprintln(stdout, "No integrations connected")
		return nil
	}
	fmt.Fprintln(stdout, "provider\tstatus\tlag\tlast_event_at")
	for _, entry := range entries {
		fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", entry.Provider, defaultIfBlank(entry.Status, "unknown"), formatLag(entry.LagSeconds), defaultIfBlank(entry.LastEventAt, "-"))
	}
	return nil
}

func overlayIntegrationListRuntimeStatus(entries []cloudIntegrationListEntry, record workspaceRecord) []cloudIntegrationListEntry {
	if len(entries) == 0 {
		return entries
	}
	runtimeStatus, ok := runtimeSyncStatusForIntegrationList(record)
	if !ok {
		return entries
	}
	overlaid := append([]cloudIntegrationListEntry(nil), entries...)
	for i := range overlaid {
		runtimeProvider, found := syncProviderByName(runtimeStatus, overlaid[i].Provider)
		if !found || !syncProviderHasDataReadyEvidence(runtimeProvider) || !cloudIntegrationListStatusUpgradeable(overlaid[i].Status) {
			continue
		}
		overlaid[i].Status = "ready"
		if strings.TrimSpace(overlaid[i].LastEventAt) == "" && hasNonEmptyString(runtimeProvider.WatermarkTs) {
			overlaid[i].LastEventAt = strings.TrimSpace(*runtimeProvider.WatermarkTs)
		}
	}
	return overlaid
}

func runtimeSyncStatusForIntegrationList(record workspaceRecord) (syncStatusResponse, bool) {
	workspaceID := strings.TrimSpace(record.ID)
	if workspaceID == "" {
		workspaceID = strings.TrimSpace(record.RelayWorkspaceID)
	}
	scopes := normalizedScopeSet(record.Scopes)
	if len(scopes) == 0 {
		scopes = append([]string(nil), defaultJoinScopes...)
	}
	bundle, _, err := loadDelegatedCredentialsForRequest("", workspaceID, scopes)
	if err != nil {
		return syncStatusResponse{}, false
	}
	client, err := newAPIClient(bundle.ServerURL(), bundle.BearerToken())
	if err != nil {
		return syncStatusResponse{}, false
	}
	runtimeWorkspaceID := strings.TrimSpace(bundle.Workspace())
	if runtimeWorkspaceID == "" {
		runtimeWorkspaceID = workspaceID
	}
	// Runtime status only enriches the authoritative Cloud integration list.
	// Keep that optional overlay well inside the control-plane client's deadline
	// so an unhealthy data plane cannot make provider-status time out.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var status syncStatusResponse
	err = client.getJSON(ctx, fmt.Sprintf("/v1/workspaces/%s/sync/status", url.PathEscape(runtimeWorkspaceID)), &status)
	if err != nil {
		return syncStatusResponse{}, false
	}
	return status, true
}

func syncProviderHasDataReadyEvidence(status syncProviderStatus) bool {
	if status.Ready {
		return true
	}
	switch strings.TrimSpace(strings.ToLower(status.Status)) {
	case "ready":
		return true
	case "healthy":
		return hasNonEmptyString(status.Cursor) || hasNonEmptyString(status.WatermarkTs)
	default:
		return false
	}
}

func cloudIntegrationListStatusUpgradeable(status string) bool {
	switch strings.TrimSpace(strings.ToLower(status)) {
	case "connected", "oauth_connected", "sync_queued", "syncing":
		return true
	default:
		return false
	}
}

func runIntegrationDisconnect(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("integration disconnect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	cloudAPIURL := fs.String("cloud-api-url", envOrDefault("RELAYFILE_CLOUD_API_URL", defaultCloudAPIURL), "Relayfile Cloud API URL")
	slotName := fs.String("name", "", "named service-account connection slot to disconnect (default: the provider's default connection)")
	yes := fs.Bool("yes", false, "skip confirmation")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace":     true,
		"cloud-api-url": true,
		"name":          true,
		"yes":           false,
	})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: %s integration disconnect PROVIDER [--workspace NAME] [--name SLOT] [--yes]", programName())
	}
	provider := normalizeProviderID(fs.Arg(0))
	// Only an omitted --name selects the default connection. An explicitly
	// supplied empty value (--name "" or --name=, e.g. an unset variable in
	// automation) is a usage error and must fail before credentials, Cloud
	// or local state are touched; otherwise --yes would silently send an
	// unscoped DELETE for the default row.
	nameProvided := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "name" {
			nameProvided = true
		}
	})
	slot := strings.TrimSpace(*slotName)
	if nameProvided && slot == "" {
		return errors.New("--name requires a non-empty connection slot name")
	}
	record, err := resolveWorkspaceRecord(strings.TrimSpace(*workspaceName))
	if err != nil {
		return err
	}
	if !*yes {
		prompt := fmt.Sprintf("Disconnect %q from workspace %q? [y/N]: ", provider, record.Name)
		if slot != "" {
			prompt = fmt.Sprintf("Disconnect %q connection %q from workspace %q? [y/N]: ", provider, slot, record.Name)
		}
		answer, err := promptLine(stdin, stdout, prompt)
		if err != nil {
			return err
		}
		answer = strings.ToLower(strings.TrimSpace(answer))
		if answer != "y" && answer != "yes" {
			fmt.Fprintln(stdout, "Aborted")
			return nil
		}
	}
	cloudCreds, err := ensureCloudCredentials(strings.TrimSpace(*cloudAPIURL), "", 5*time.Minute, false, io.Discard)
	if err != nil {
		return err
	}
	client, err := newAPIClient(cloudCreds.APIURL, cloudCreds.AccessToken)
	if err != nil {
		return err
	}
	outcome, err := disconnectCloudIntegration(context.Background(), client, record.ID, provider, slot)
	if err != nil {
		return err
	}
	// A named slot is one connection among several; the local mirror for the
	// provider belongs to the default connection and stays as it is.
	if slot == "" {
		if err := markProviderDisconnected(record.LocalDir, provider, record.LocalLayout); err != nil {
			return err
		}
	}
	fmt.Fprint(stdout, formatIntegrationDisconnectOutcome(outcome, record.Name))
	return nil
}

// runIntegrationAdopt asks Cloud to bind an existing Nango connection to the
// current workspace + provider slot without re-running OAuth. Mirrors
// runIntegrationDisconnect's flag parsing and confirmation prompt because the
// failure mode of a bad adopt (overwriting a live binding for a different
// tenant) is comparable to that of a bad disconnect.
//
// The local on-disk state is updated via saveIntegrationConnection so the
// mount + status probes pick up the new connectionId without requiring the
// operator to also run `relayfile integration connect` afterwards. We do this
// only after Cloud reports success, so a 409/404 from Cloud leaves the local
// state untouched.
func runIntegrationAdopt(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("integration adopt", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	cloudAPIURL := fs.String("cloud-api-url", envOrDefault("RELAYFILE_CLOUD_API_URL", defaultCloudAPIURL), "Relayfile Cloud API URL")
	connectionID := fs.String("connection-id", "", "Nango connection id to adopt (required)")
	providerConfigKey := fs.String("provider-config-key", "", "optional Nango providerConfigKey override")
	yes := fs.Bool("yes", false, "skip confirmation")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace":           true,
		"cloud-api-url":       true,
		"connection-id":       true,
		"provider-config-key": true,
		"yes":                 false,
	})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: %s integration adopt PROVIDER --connection-id ID [--workspace NAME] [--provider-config-key KEY] [--yes]", programName())
	}
	provider := normalizeProviderID(fs.Arg(0))
	if err := validateLocalProviderID(provider); err != nil {
		return err
	}
	trimmedConnectionID := strings.TrimSpace(*connectionID)
	if trimmedConnectionID == "" {
		return errors.New("--connection-id is required")
	}
	trimmedProviderConfigKey := strings.TrimSpace(*providerConfigKey)
	if requested := requestedIntegrationProviderID(fs.Arg(0)); trimmedProviderConfigKey == "" && requested != provider {
		trimmedProviderConfigKey = requested
	}
	record, err := resolveWorkspaceRecord(strings.TrimSpace(*workspaceName))
	if err != nil {
		return err
	}
	if !*yes {
		answer, err := promptLine(stdin, stdout, fmt.Sprintf("Adopt %s connection %q into workspace %q? [y/N]: ", provider, trimmedConnectionID, record.Name))
		if err != nil {
			return err
		}
		answer = strings.ToLower(strings.TrimSpace(answer))
		if answer != "y" && answer != "yes" {
			fmt.Fprintln(stdout, "Aborted")
			return nil
		}
	}
	cloudCreds, err := ensureCloudCredentials(strings.TrimSpace(*cloudAPIURL), "", 5*time.Minute, false, io.Discard)
	if err != nil {
		return err
	}
	client, err := newAPIClient(cloudCreds.APIURL, cloudCreds.AccessToken)
	if err != nil {
		return err
	}
	requestBody := map[string]string{"connectionId": trimmedConnectionID}
	if trimmedProviderConfigKey != "" {
		requestBody["providerConfigKey"] = trimmedProviderConfigKey
	}
	bodyBytes, err := json.Marshal(requestBody)
	if err != nil {
		return err
	}
	respBody, _, err := client.do(
		context.Background(),
		http.MethodPost,
		fmt.Sprintf("/api/v1/workspaces/%s/integrations/%s/adopt", url.PathEscape(record.ID), url.PathEscape(provider)),
		bodyBytes,
	)
	if err != nil {
		return err
	}
	var parsed struct {
		Ok                   bool   `json:"ok"`
		ConnectionID         string `json:"connectionId"`
		ReplacedConnectionID string `json:"replacedConnectionId"`
	}
	if len(respBody) > 0 {
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return fmt.Errorf("parse adopt response: %w", err)
		}
	}
	boundConnectionID := strings.TrimSpace(parsed.ConnectionID)
	if boundConnectionID == "" {
		boundConnectionID = trimmedConnectionID
	}
	// Persist the new binding locally only after Cloud confirms success.
	// On a 4xx the saved connection on disk still reflects the previous
	// state, which is what the operator wants — a failed adopt is a no-op
	// for the workspace's local view.
	if err := saveIntegrationConnection(record.LocalDir, integrationConnectionState{
		Provider:          provider,
		ProviderConfigKey: trimmedProviderConfigKey,
		ConnectionID:      boundConnectionID,
		Backend:           "nango",
		ConnectedAt:       time.Now().UTC().Format(time.RFC3339),
		UpdatedAt:         time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return err
	}
	// Remove any disconnect marker left from a prior `disconnect` so the
	// status probe doesn't keep reporting the workspace as disconnected.
	if record.LocalDir != "" {
		markerPath := filepath.Join(record.LocalDir, ".relay", "disconnected", provider+".json")
		if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove disconnect marker: %w", err)
		}
	}
	replaced := strings.TrimSpace(parsed.ReplacedConnectionID)
	if replaced != "" {
		fmt.Fprintf(stdout, "%s adopted into workspace %s (connectionId=%s, replaced previous connection %s)\n", provider, record.Name, boundConnectionID, replaced)
	} else {
		fmt.Fprintf(stdout, "%s adopted into workspace %s (connectionId=%s)\n", provider, record.Name, boundConnectionID)
	}
	return nil
}

// deadLetterRecord matches the on-disk shape produced by the mount writeback
// path per contract §8.4. Fields are kept lenient so we can read records
// written by older syncer versions without failing the list output.
type deadLetterRecord struct {
	OpID            string `json:"opId"`
	Path            string `json:"path,omitempty"`
	Code            string `json:"code,omitempty"`
	Message         string `json:"message,omitempty"`
	CreatedAt       string `json:"createdAt,omitempty"`
	LastAttemptedAt string `json:"lastAttemptedAt,omitempty"`
	Attempts        int    `json:"attempts,omitempty"`
	LastStatus      int    `json:"lastStatus,omitempty"`
	LastBody        string `json:"lastBody,omitempty"`
	Timestamp       string `json:"ts,omitempty"`
	ReplayURL       string `json:"replayUrl,omitempty"`
}

type deadLetterErrorDetail struct {
	Code             string          `json:"code"`
	Message          string          `json:"message"`
	ProviderStatus   int             `json:"providerStatus,omitempty"`
	ProviderResponse json.RawMessage `json:"providerResponse,omitempty"`
	Attempts         int             `json:"attempts"`
	FirstAttemptAt   string          `json:"firstAttemptAt"`
	LastAttemptAt    string          `json:"lastAttemptAt"`
	OpID             string          `json:"opId"`
}

type writebackStatusDeadLetter struct {
	OpID       string `json:"opId"`
	Path       string `json:"path,omitempty"`
	LastStatus int    `json:"lastStatus"`
	TS         string `json:"ts,omitempty"`
}

type writebackStatusReport struct {
	WorkspaceID         string                      `json:"workspaceId"`
	Pending             int                         `json:"pending"`
	Failed              uint64                      `json:"failed"`
	DeadLettered        []writebackStatusDeadLetter `json:"deadLettered"`
	LastErrorByProvider map[string]string           `json:"lastErrorByProvider"`
}

type writebackPushResolvedPath struct {
	LocalPath   string
	MountRoot   string
	WorkspaceID string
	RemoteRoot  string
	RemotePath  string
}

type writebackPushReceipt struct {
	CommandID       string           `json:"commandId"`
	WorkspaceID     string           `json:"workspaceId"`
	RemotePath      string           `json:"remotePath"`
	Action          string           `json:"action,omitempty"`
	ContentType     string           `json:"contentType"`
	Content         string           `json:"content"`
	Encoding        string           `json:"encoding,omitempty"`
	Hash            string           `json:"hash"`
	Exists          bool             `json:"exists"`
	Status          string           `json:"status"`
	FirstSeenAt     string           `json:"firstSeenAt"`
	LastAttemptAt   string           `json:"lastAttemptAt,omitempty"`
	NextAttemptAt   string           `json:"nextAttemptAt,omitempty"`
	AttemptCount    int              `json:"attemptCount"`
	LastError       string           `json:"lastError,omitempty"`
	NeedsAttention  bool             `json:"needsAttention,omitempty"`
	OpID            string           `json:"opId,omitempty"`
	DispatchStatus  string           `json:"dispatchStatus,omitempty"`
	AckedAt         string           `json:"ackedAt,omitempty"`
	Revision        string           `json:"revision,omitempty"`
	CorrelationID   string           `json:"correlationId,omitempty"`
	ContentIdentity *contentIdentity `json:"contentIdentity,omitempty"`
}

// withoutBody returns a copy with the file content stripped. Persisted
// terminal receipts (acked/failed) and any printed receipt must not retain or
// log arbitrary user file contents beyond the in-flight writeback; only the
// transient pending receipt keeps the body so a retry can resend it.
func (r writebackPushReceipt) withoutBody() writebackPushReceipt {
	r.Content = ""
	r.Encoding = ""
	return r
}

type workspaceHealthReport struct {
	WorkspaceID                string                  `json:"workspaceId"`
	Name                       string                  `json:"name,omitempty"`
	LocalDir                   string                  `json:"localDir,omitempty"`
	Status                     string                  `json:"status,omitempty"`
	LastSuccessfulReconcileAt  string                  `json:"lastSuccessfulReconcileAt,omitempty"`
	LastReconcileAt            string                  `json:"lastReconcileAt,omitempty"`
	LastError                  string                  `json:"lastError,omitempty"`
	StuckEventCount            int                     `json:"stuckEventCount"`
	OutboxPending              int                     `json:"outboxPending"`
	OutboxFailed               int                     `json:"outboxFailed"`
	OutboxAcked                int                     `json:"outboxAcked"`
	IncrementalBacklogDraining bool                    `json:"incrementalBacklogDraining,omitempty"`
	EventListener              *syncStateEventListener `json:"eventListener,omitempty"`
	Views                      []workspaceViewHealth   `json:"views,omitempty"`
}

// workspaceViewHealth reports the projection separately from the canonical
// mirror. A healthy workspace never masks a missing, redirected, or stale
// consumer view.
type workspaceViewHealth struct {
	RemotePath                string                  `json:"remotePath"`
	LocalDir                  string                  `json:"localDir"`
	Status                    string                  `json:"status"`
	LastSuccessfulReconcileAt string                  `json:"lastSuccessfulReconcileAt,omitempty"`
	EventListener             *syncStateEventListener `json:"eventListener,omitempty"`
}

var errWritebackFailuresPresent = errors.New("writeback failures present")

type writebackCommandMode string

const (
	writebackCommandPush   writebackCommandMode = "push"
	writebackCommandUpdate writebackCommandMode = "update"
	writebackCommandDelete writebackCommandMode = "delete"
)

func deadLetterDirFor(localDir string) string {
	return filepath.Join(localDir, ".relay", "dead-letter")
}

func validateMountScopeTransition(record workspaceRecord, nextLocalDir, nextLayout string, nextPaths []string) error {
	if strings.TrimSpace(record.LocalLayout) != mountscope.LayoutScoped || nextLayout != mountscope.LayoutScoped {
		return nil
	}
	previousAbs := absolutePathOrClean(record.LocalDir)
	nextAbs := absolutePathOrClean(nextLocalDir)
	sameRoot, err := sameFilesystemPath(previousAbs, nextAbs)
	if err != nil {
		return fmt.Errorf("compare scoped mount roots: %w", err)
	}
	if previousAbs == "" || !sameRoot {
		return nil
	}
	if err := mountscope.ValidateScopedPathSet(record.RemotePaths); err != nil {
		return fmt.Errorf(
			"workspace has a persisted scoped allowlist that cannot be represented safely (%v); choose a new LOCAL_DIR and pass --rehome if changing the registered mirror",
			err,
		)
	}
	nextSet := map[string]struct{}{}
	for _, remotePath := range mountscope.NormalizePaths(nextPaths, "/") {
		nextSet[remotePath] = struct{}{}
	}
	var removed []string
	for _, remotePath := range mountscope.NormalizePaths(record.RemotePaths, "/") {
		if _, ok := nextSet[remotePath]; !ok {
			removed = append(removed, remotePath)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	return fmt.Errorf(
		"workspace scoped allowlist cannot remove %s in place at %s; choose a new LOCAL_DIR and pass --rehome when changing the registered mirror",
		strings.Join(removed, ", "),
		nextAbs,
	)
}

func validateMountLayoutTransition(record workspaceRecord, nextLocalDir, nextLayout string) error {
	previousLocalDir := strings.TrimSpace(record.LocalDir)
	if previousLocalDir == "" {
		return nil
	}
	previousAbs := absolutePathOrClean(previousLocalDir)
	nextAbs := absolutePathOrClean(nextLocalDir)
	sameRoot, err := sameFilesystemPath(previousAbs, nextAbs)
	if err != nil {
		return fmt.Errorf("compare mount layout roots: %w", err)
	}
	if !sameRoot {
		return nil
	}
	previousLayout := strings.TrimSpace(record.LocalLayout)
	if previousLayout == "" {
		// Legacy records predate configurable layout and can continue in the
		// only topology that release knew: exact. They cannot prove a scoped
		// topology when mount state already exists, so enabling scoped in
		// place must refuse rather than orphan that state. A current pre-mount
		// catalog record has no state to orphan and may start scoped.
		if nextLayout == mountscope.LayoutExact {
			return nil
		}
		hasState, err := hasExistingMountState(record, nextAbs)
		if err != nil {
			return err
		}
		if !hasState {
			return nil
		}
		return fmt.Errorf(
			"workspace mirror layout is unknown for the legacy record with existing mount state at %s; choose a new LOCAL_DIR and pass --rehome when changing the registered mirror so relayfile does not orphan the existing exact topology",
			nextAbs,
		)
	}
	if previousLayout == nextLayout {
		return nil
	}
	return fmt.Errorf(
		"workspace mirror layout cannot change in place from %s to %s at %s; choose a new LOCAL_DIR and pass --rehome when changing the registered mirror",
		previousLayout,
		nextLayout,
		nextAbs,
	)
}

func hasExistingMountState(record workspaceRecord, localDir string) (bool, error) {
	candidates := []string{
		filepath.Join(localDir, ".relay", "state.json"),
		filepath.Join(localDir, mountsync.LegacyMountStateFileName),
		filepath.Join(localDir, mountsync.DefaultMountStateDirName, "state.json"),
	}
	resolved, err := mountsync.ResolveMountStatePath(mountsync.MountStatePathOptions{
		WorkspaceID: firstNonBlank(record.ID, record.RelayWorkspaceID, record.Name),
		RemoteRoot:  mountscope.FirstPath(record.RemotePaths, "/"),
		LocalRoot:   localDir,
		StateFile:   record.MountStateFile,
		StateDir:    record.MountStateDir,
		MountKind:   record.MountKind,
	})
	if err != nil {
		return false, fmt.Errorf("resolve existing private mount state: %w", err)
	}
	candidates = append(candidates, resolved.StateFile)
	seen := map[string]struct{}{}
	for _, candidate := range candidates {
		candidate = filepath.Clean(candidate)
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		_, err := os.Stat(candidate)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("inspect existing mount state %s: %w", candidate, err)
		}
	}
	// Private state introduced before the catalog persisted RemotePaths has an
	// opaque mount ID derived partly from the now-unknown exact remote root.
	// Its file cannot be reconstructed from the legacy record. In that state,
	// any private-state entry means prior topology cannot be ruled out, so the
	// safe migration is a new LOCAL_DIR with --rehome.
	if strings.TrimSpace(record.MountStateFile) == "" {
		stateDir := firstNonBlank(record.MountStateDir, mountsync.DefaultMountStateDir())
		entries, err := os.ReadDir(stateDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, fmt.Errorf("inspect private mount state directory %s: %w", stateDir, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			statePath := filepath.Join(stateDir, entry.Name(), "state.json")
			info, err := os.Stat(statePath)
			if err == nil && info.Mode().IsRegular() {
				belongs, attributable, matchErr := privateMountStateMatchesRecord(statePath, record, localDir)
				if matchErr != nil {
					return false, matchErr
				}
				if belongs || !attributable {
					return true, nil
				}
				continue
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return false, fmt.Errorf("inspect private mount state entry %s: %w", statePath, err)
			}
		}
	}
	return false, nil
}

func privateMountStateMatchesRecord(statePath string, record workspaceRecord, localDir string) (belongs, attributable bool, err error) {
	payload, err := safefs.ReadUnder(filepath.Dir(statePath), filepath.Base(statePath))
	if err != nil {
		return false, false, fmt.Errorf("read private mount state identity %s: %w", statePath, err)
	}
	var identity struct {
		WorkspaceID string `json:"workspaceId"`
		LocalRoot   string `json:"localRoot"`
	}
	if err := json.Unmarshal(payload, &identity); err != nil {
		// A legacy or corrupt state file still proves that prior topology may
		// exist, but cannot safely be attributed away from this record.
		return false, false, nil
	}
	workspaceID := strings.TrimSpace(identity.WorkspaceID)
	stateLocalRoot := strings.TrimSpace(identity.LocalRoot)
	if workspaceID == "" || stateLocalRoot == "" {
		return false, false, nil
	}
	wantWorkspaceIDs := []string{record.ID, record.RelayWorkspaceID, record.Name}
	workspaceMatches := false
	for _, candidate := range wantWorkspaceIDs {
		if strings.TrimSpace(candidate) != "" && workspaceID == strings.TrimSpace(candidate) {
			workspaceMatches = true
			break
		}
	}
	if !workspaceMatches {
		return false, true, nil
	}
	sameRoot, err := sameFilesystemPath(stateLocalRoot, localDir)
	if err != nil {
		return false, false, fmt.Errorf("compare private mount state root %s: %w", statePath, err)
	}
	return sameRoot, true, nil
}

func validateMountResetMode(localDir, layout string, resetAfterClobber bool) error {
	if layout != mountscope.LayoutScoped || !resetAfterClobber {
		return nil
	}
	return fmt.Errorf(
		"--reset-after-clobber cannot recover a scoped mount transactionally at %s; choose a new LOCAL_DIR and pass --rehome when changing the registered mirror",
		localDir,
	)
}

func resolveCLIMountRemotePaths(requested, recorded []string, envRemotePath string) []string {
	if len(requested) == 0 && strings.TrimSpace(envRemotePath) == "" && len(recorded) > 0 {
		requested = append([]string(nil), recorded...)
	}
	fallback := strings.TrimSpace(envRemotePath)
	if fallback == "" {
		fallback = "/"
	}
	return mountscope.NormalizePaths(requested, fallback)
}

func validateExplicitPathsFileAllowlist(pathsFile string, fileRemotePaths, directRemotePaths []string) error {
	return mountscope.ValidateExplicitPathsFile(pathsFile, fileRemotePaths, directRemotePaths)
}

func absolutePathOrClean(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	absolute, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	return absolute
}

func sameFilesystemPath(left, right string) (bool, error) {
	left = absolutePathOrClean(left)
	right = absolutePathOrClean(right)
	if left == "" || right == "" {
		return left == right, nil
	}
	if filepath.Clean(left) == filepath.Clean(right) {
		return true, nil
	}
	leftInfo, leftErr := os.Stat(left)
	rightInfo, rightErr := os.Stat(right)
	switch {
	case leftErr == nil && rightErr == nil:
		return os.SameFile(leftInfo, rightInfo), nil
	case leftErr != nil && !errors.Is(leftErr, os.ErrNotExist):
		return false, fmt.Errorf("inspect %s: %w", left, leftErr)
	case rightErr != nil && !errors.Is(rightErr, os.ErrNotExist):
		return false, fmt.Errorf("inspect %s: %w", right, rightErr)
	default:
		return false, nil
	}
}

func acquireMountStartLock(localDir string) (func(), error) {
	canonicalRoot, err := canonicalMountStartLockRoot(localDir)
	if err != nil {
		return nil, fmt.Errorf("resolve mount-start lock identity for %s: %w", localDir, err)
	}
	identity := mountscope.PortableLocalPathIdentity(canonicalRoot)
	sum := sha256.Sum256([]byte(identity))
	// Startup coordination must remain available when HOME/default state is
	// read-only and must not split when callers choose different state-file or
	// state-dir overrides. Use only a trusted per-user runtime/cache parent:
	// a predictable child directly beneath a shared /tmp can be pre-created by
	// another user and turn the lock into a mount-start denial of service.
	userNamespace, err := mountStartLockUserNamespace()
	if err != nil {
		return nil, err
	}
	lockBase, err := trustedMountStartLockBase()
	if err != nil {
		return nil, err
	}
	lockDir := filepath.Join(lockBase, "relayfile-mount-start-locks-"+userNamespace)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("create mount-start lock directory: %w", err)
	}
	if trusted, err := mountStartLockDirectoryTrusted(lockDir); err != nil {
		return nil, fmt.Errorf("inspect mount-start lock directory: %w", err)
	} else if !trusted {
		return nil, fmt.Errorf("mount-start lock directory %s is not owned securely by the current user", lockDir)
	}
	lockPath := filepath.Join(lockDir, hex.EncodeToString(sum[:])+".lock")
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- hashed name in a lock directory verified above to be private to this user
	if err != nil {
		return nil, fmt.Errorf("open mount-start lock: %w", err)
	}
	unlock, acquired, err := tryLockFileExclusive(file)
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("lock mount start for %s: %w", localDir, err)
	}
	if !acquired {
		_ = file.Close()
		return nil, fmt.Errorf(
			"another mount initialization is already in progress for %s; wait for it to finish or stop the active mount before retrying",
			localDir,
		)
	}
	return func() {
		unlock()
		_ = file.Close()
	}, nil
}

func canonicalMountStartLockRoot(localDir string) (string, error) {
	absolute := absolutePathOrClean(localDir)
	if absolute == "" {
		return "", errors.New("local mount root is empty")
	}
	current := absolute
	var missing []string
	for {
		_, err := os.Lstat(current)
		switch {
		case err == nil:
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			for index := len(missing) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, missing[index])
			}
			return filepath.Clean(resolved), nil
		case errors.Is(err, os.ErrNotExist):
			parent := filepath.Dir(current)
			if parent == current {
				return absolute, nil
			}
			missing = append(missing, filepath.Base(current))
			current = parent
			continue
		default:
			return "", err
		}
	}
}

func mountStartLockUserNamespace() (string, error) {
	current, err := user.Current()
	identity := ""
	if err == nil {
		identity = strings.TrimSpace(current.Uid)
		if identity == "" {
			identity = strings.TrimSpace(current.Username)
		}
	}
	if identity == "" {
		identity = firstNonBlank(
			os.Getenv("UID"),
			os.Getenv("USERNAME"),
			os.Getenv("USER"),
		)
	}
	if identity == "" {
		return "", errors.New("cannot identify current user for mount-start lock namespace")
	}
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:8]), nil
}

func trustedMountStartLockBase() (string, error) {
	userCacheDir, _ := os.UserCacheDir()
	privateTempDir := ""
	if namespace, err := mountStartLockUserNamespace(); err == nil {
		privateTempDir = privateMountStartLockTempDir(os.TempDir(), namespace)
	}
	return trustedMountStartLockBaseFrom([]string{
		strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")),
		privateTempDir,
		userCacheDir,
	})
}

func privateMountStartLockTempDir(tempDir, namespace string) string {
	return filepath.Join(tempDir, "relayfile-runtime-"+namespace)
}

func trustedMountStartLockBaseFrom(candidates []string) (string, error) {
	seen := map[string]struct{}{}
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		candidate = filepath.Clean(candidate)
		if _, duplicate := seen[candidate]; duplicate {
			continue
		}
		seen[candidate] = struct{}{}
		if err := os.MkdirAll(candidate, 0o700); err != nil {
			continue
		}
		trusted, err := mountStartLockDirectoryTrusted(candidate)
		if err == nil && trusted {
			return candidate, nil
		}
	}
	return "", errors.New("no trusted per-user runtime or cache directory is available for mount-start coordination")
}

func deadLetterErrorPathFor(localDir, opID string) string {
	return filepath.Join(deadLetterDirFor(localDir), opID+".error.json")
}

func runWritebackPush(args []string, stdout io.Writer) error {
	return runWritebackFileMutation(writebackCommandPush, args, stdout)
}

func runWritebackUpdate(args []string, stdout io.Writer) error {
	return runWritebackFileMutation(writebackCommandUpdate, args, stdout)
}

func runWritebackDelete(args []string, stdout io.Writer) error {
	return runWritebackFileMutation(writebackCommandDelete, args, stdout)
}

func runWritebackFileMutation(mode writebackCommandMode, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("writeback "+string(mode), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	server := fs.String("server", "", "relayfile server URL override")
	tokenOverride := fs.String("token", "", "relayfile token override")
	jsonOutput := fs.Bool("json", false, "emit JSON")
	timeout := fs.Duration("timeout", 90*time.Second, "operation receipt wait timeout")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace": true,
		"server":    true,
		"token":     true,
		"json":      false,
		"timeout":   true,
	})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: %s writeback %s LOCAL_PATH [--workspace WS] [--json] [--timeout 90s]", programName(), mode)
	}

	resolved, err := resolveWritebackPushPath(fs.Arg(0), strings.TrimSpace(*workspaceName))
	if err != nil {
		return err
	}
	if mode != writebackCommandPush && !isCanonicalWritebackTargetPath(resolved.RemotePath) {
		return fmt.Errorf("writeback %s requires a canonical provider record path, got %s", mode, resolved.RemotePath)
	}
	joinScopes, requiredRelayfileScopes, err := writebackPushScopes(resolved.RemotePath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*tokenOverride) == "" {
		if err := ensureWritebackDelegatedCredentials(resolved.WorkspaceID, joinScopes, requiredRelayfileScopes); err != nil {
			return err
		}
	}
	commandClient, err := prepareWorkspaceCommandClient(resolved.WorkspaceID, *server, *tokenOverride, joinScopes)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	firstSeenAt := now.Format(time.RFC3339Nano)
	raw := []byte(nil)
	content := ""
	encoding := ""
	contentType := ""
	contentHash := ""
	var identity *contentIdentity
	exists := mode != writebackCommandDelete
	if exists {
		raw, err = os.ReadFile(resolved.LocalPath)
		if err != nil {
			return err
		}
		content, encoding = encodeLocalWritebackContent(raw)
		contentType = detectContentType(resolved.LocalPath, raw)
		contentHash = hashBytes(raw)
		identity = writebackPushContentIdentity(resolved.WorkspaceID, resolved.RemotePath, contentHash)
	}
	commandID := newWritebackPushCommandID(resolved.WorkspaceID, resolved.RemotePath, string(mode)+":"+contentHash, firstSeenAt)
	pendingReceipt := writebackPushReceipt{
		CommandID:       commandID,
		WorkspaceID:     resolved.WorkspaceID,
		RemotePath:      resolved.RemotePath,
		Action:          string(mode),
		ContentType:     contentType,
		Content:         content,
		Encoding:        encoding,
		Hash:            contentHash,
		Exists:          exists,
		Status:          "pending",
		FirstSeenAt:     firstSeenAt,
		CorrelationID:   commandID,
		ContentIdentity: identity,
	}
	if err := writeWritebackPushReceipt(resolved.MountRoot, pendingReceipt); err != nil {
		return err
	}

	dispatch := writebackDispatchResult{}
	if mode == writebackCommandDelete {
		dispatch, err = dispatchWritebackDelete(commandClient, resolved.RemotePath)
	} else {
		file := bulkWriteFile{
			Path:            resolved.RemotePath,
			ContentType:     contentType,
			Content:         content,
			Encoding:        encoding,
			ContentIdentity: identity,
		}
		if mode == writebackCommandUpdate {
			file.WritebackIntent = "update"
		}
		dispatch, err = dispatchWritebackUpsert(commandClient, file)
	}
	if err != nil {
		failed := pendingReceipt
		failed.Status = "failed"
		failed.LastAttemptAt = time.Now().UTC().Format(time.RFC3339Nano)
		failed.AttemptCount = 1
		failed.LastError = sanitizeCLIReceiptError(err)
		failed.DispatchStatus = "failed"
		if receiptErr := writeWritebackPushReceipt(resolved.MountRoot, failed); receiptErr != nil {
			return fmt.Errorf("push failed: %w; additionally failed to write failure receipt: %v", err, receiptErr)
		}
		return err
	}
	revision := firstNonBlank(dispatch.Revision, "")
	opID := strings.TrimSpace(dispatch.OpID)
	dispatchStatus := firstNonBlank(dispatch.State, "succeeded")
	if mode == writebackCommandDelete && opID == "" {
		err := fmt.Errorf("writeback %s did not return an operation id; provider writeback was not dispatched", mode)
		failed := pendingReceipt
		failed.Status = "failed"
		failed.LastAttemptAt = time.Now().UTC().Format(time.RFC3339Nano)
		failed.AttemptCount = 1
		failed.LastError = sanitizeCLIReceiptError(err)
		failed.DispatchStatus = dispatchStatus
		failed.CorrelationID = firstNonBlank(dispatch.CorrelationID, failed.CorrelationID)
		if receiptErr := writeWritebackPushReceipt(resolved.MountRoot, failed); receiptErr != nil {
			return fmt.Errorf("%w; additionally failed to write failure receipt: %v", err, receiptErr)
		}
		return err
	}
	if mode == writebackCommandUpdate && opID == "" && !isSuccessfulWritebackDispatchStatus(dispatchStatus) {
		err := fmt.Errorf("writeback update did not return an operation id; provider writeback status %q cannot be tracked", dispatchStatus)
		receipt := pendingReceipt
		receipt.Status = "pending"
		receipt.LastAttemptAt = time.Now().UTC().Format(time.RFC3339Nano)
		receipt.AttemptCount = 1
		receipt.LastError = sanitizeCLIReceiptError(err)
		receipt.DispatchStatus = dispatchStatus
		receipt.NeedsAttention = true
		receipt.CorrelationID = firstNonBlank(dispatch.CorrelationID, receipt.CorrelationID)
		if receiptErr := writeWritebackPushReceipt(resolved.MountRoot, receipt); receiptErr != nil {
			return fmt.Errorf("%w; additionally failed to write pending receipt: %v", err, receiptErr)
		}
		return err
	}
	if opID == "" && isTerminalWritebackOpStatus(dispatchStatus) {
		err := fmt.Errorf("writeback operation %s", dispatchStatus)
		failed := pendingReceipt
		failed.Status = "failed"
		failed.LastAttemptAt = time.Now().UTC().Format(time.RFC3339Nano)
		failed.AttemptCount = 1
		failed.LastError = sanitizeCLIReceiptError(err)
		failed.DispatchStatus = dispatchStatus
		failed.CorrelationID = firstNonBlank(dispatch.CorrelationID, failed.CorrelationID)
		if receiptErr := writeWritebackPushReceipt(resolved.MountRoot, failed); receiptErr != nil {
			return fmt.Errorf("%w; additionally failed to write failure receipt: %v", err, receiptErr)
		}
		return err
	}
	if opID != "" {
		waitTimeout := *timeout
		if waitTimeout <= 0 {
			waitTimeout = 90 * time.Second
		}
		waitCtx, cancel := context.WithTimeout(context.Background(), waitTimeout)
		op, err := waitForWritebackOperation(waitCtx, commandClient, opID)
		cancel()
		if err != nil {
			// The write already landed on the cloud (we have an opID). A
			// terminal op status (failed/dead_lettered/canceled) is a real
			// failure; a poll timeout or transient GET error is "unknown" —
			// the op may still succeed cloud-side, so keep the receipt pending
			// (flagged needsAttention) instead of diverging local state with a
			// premature failed receipt.
			receipt := pendingReceipt
			receipt.OpID = opID
			receipt.LastAttemptAt = time.Now().UTC().Format(time.RFC3339Nano)
			receipt.AttemptCount = 1
			receipt.LastError = sanitizeCLIReceiptError(err)
			receipt.CorrelationID = firstNonBlank(dispatch.CorrelationID, receipt.CorrelationID)
			if isTerminalWritebackOpStatus(op.Status) {
				receipt.Status = "failed"
				receipt.DispatchStatus = firstNonBlank(strings.TrimSpace(op.Status), "failed")
			} else {
				receipt.Status = "pending"
				receipt.DispatchStatus = firstNonBlank(strings.TrimSpace(op.Status), "dispatched")
				receipt.NeedsAttention = true
			}
			if receiptErr := writeWritebackPushReceipt(resolved.MountRoot, receipt); receiptErr != nil {
				return fmt.Errorf("%w; additionally failed to write receipt: %v", err, receiptErr)
			}
			return err
		}
		revision = firstNonBlank(revision, op.Revision)
		dispatchStatus = firstNonBlank(op.Status, dispatchStatus)
	}
	acked := pendingReceipt
	acked.Status = "acked"
	acked.LastAttemptAt = time.Now().UTC().Format(time.RFC3339Nano)
	acked.AttemptCount = 1
	acked.OpID = opID
	acked.DispatchStatus = dispatchStatus
	acked.AckedAt = time.Now().UTC().Format(time.RFC3339Nano)
	acked.Revision = revision
	acked.CorrelationID = firstNonBlank(dispatch.CorrelationID, acked.CorrelationID)
	if err := writeWritebackPushReceipt(resolved.MountRoot, acked); err != nil {
		return err
	}
	if *jsonOutput {
		return writeJSON(stdout, acked.withoutBody())
	}
	switch mode {
	case writebackCommandUpdate:
		fmt.Fprintf(stdout, "Updated %s -> %s", resolved.LocalPath, resolved.RemotePath)
	case writebackCommandDelete:
		fmt.Fprintf(stdout, "Deleted %s", resolved.RemotePath)
	default:
		fmt.Fprintf(stdout, "Pushed %s -> %s", resolved.LocalPath, resolved.RemotePath)
	}
	if opID != "" {
		fmt.Fprintf(stdout, " (%s)", opID)
	}
	fmt.Fprintln(stdout)
	return nil
}

type writebackDispatchResult struct {
	OpID          string
	Revision      string
	State         string
	CorrelationID string
}

func dispatchWritebackUpsert(commandClient *workspaceCommandClient, file bulkWriteFile) (writebackDispatchResult, error) {
	var response bulkWriteResponse
	err := commandClient.postWorkspaceJSON(context.Background(), func(workspaceID string) string {
		return fmt.Sprintf("/v1/workspaces/%s/fs/bulk", url.PathEscape(workspaceID))
	}, bulkWriteRequest{Files: []bulkWriteFile{file}}, &response)
	if err != nil {
		return writebackDispatchResult{}, err
	}
	if response.ErrorCount > 0 {
		reason := firstBulkWriteErrorForPath(response.Errors, file.Path)
		if reason == "" {
			reason = fmt.Sprintf("bulk write returned %d error(s)", response.ErrorCount)
		}
		return writebackDispatchResult{CorrelationID: response.CorrelationID}, errors.New(reason)
	}
	result := firstBulkWriteResultForPath(response.Results, file.Path)
	state := "succeeded"
	if result.Writeback != nil && strings.TrimSpace(result.Writeback.State) != "" {
		state = strings.TrimSpace(result.Writeback.State)
	}
	return writebackDispatchResult{
		OpID:          strings.TrimSpace(result.OpID),
		Revision:      result.Revision,
		State:         state,
		CorrelationID: response.CorrelationID,
	}, nil
}

func dispatchWritebackDelete(commandClient *workspaceCommandClient, remotePath string) (writebackDispatchResult, error) {
	var result writeQueuedResponse
	err := commandClient.deleteWorkspaceJSON(context.Background(), func(workspaceID string) string {
		query := url.Values{}
		query.Set("path", remotePath)
		return fmt.Sprintf("/v1/workspaces/%s/fs/file?%s", url.PathEscape(workspaceID), query.Encode())
	}, "*", &result)
	if err != nil {
		return writebackDispatchResult{}, err
	}
	state := result.Writeback.State
	if strings.TrimSpace(state) == "" {
		state = result.Status
	}
	return writebackDispatchResult{
		OpID:     strings.TrimSpace(result.OpID),
		Revision: result.TargetRevision,
		State:    state,
	}, nil
}

type writebackOperationStatus struct {
	OpID     string `json:"opId,omitempty"`
	Path     string `json:"path,omitempty"`
	Status   string `json:"status,omitempty"`
	Revision string `json:"revision,omitempty"`
}

// isTerminalWritebackOpStatus reports whether a cloud op status is a confirmed
// terminal failure. Anything else (empty, in-flight, or unknown) is treated as
// not-yet-final so the push keeps the receipt pending rather than failing it.
func isTerminalWritebackOpStatus(status string) bool {
	switch strings.TrimSpace(status) {
	case "failed", "dead_lettered", "canceled":
		return true
	default:
		return false
	}
}

func isSuccessfulWritebackDispatchStatus(status string) bool {
	switch strings.TrimSpace(status) {
	case "succeeded", "completed":
		return true
	default:
		return false
	}
}

func waitForWritebackOperation(ctx context.Context, commandClient *workspaceCommandClient, opID string) (writebackOperationStatus, error) {
	if strings.TrimSpace(opID) == "" {
		return writebackOperationStatus{Status: "succeeded"}, nil
	}
	for {
		var op writebackOperationStatus
		err := commandClient.getWorkspaceJSON(ctx, func(workspaceID string) string {
			return fmt.Sprintf("/v1/workspaces/%s/ops/%s", url.PathEscape(workspaceID), url.PathEscape(opID))
		}, &op)
		if err == nil {
			switch strings.TrimSpace(op.Status) {
			case "succeeded":
				return op, nil
			case "failed", "dead_lettered", "canceled":
				return op, fmt.Errorf("writeback operation %s %s", opID, strings.TrimSpace(op.Status))
			}
		}
		// A transient poll error (network glitch, 5xx) should not abort the
		// whole push — keep retrying until the context deadline fires. The
		// select also makes the poll cancellable (e.g. Ctrl+C) instead of
		// sleeping blindly.
		select {
		case <-ctx.Done():
			if err != nil {
				return op, fmt.Errorf("timed out waiting for writeback operation %s: %w", opID, err)
			}
			return op, fmt.Errorf("timed out waiting for writeback operation %s: %w", opID, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func ensureWritebackDelegatedCredentials(workspaceID string, joinScopes, requiredRelayfileScopes []string) error {
	if bundle, _, err := loadDelegatedCredentialsForRequest("", workspaceID, joinScopes); err == nil &&
		workspaceRequestMatchesDelegatedCredentials(workspaceID, bundle.Workspace()) &&
		delegatedBundleHasScopes(bundle, requiredRelayfileScopes) {
		return nil
	}
	if _, _, err := bootstrapDelegatedCredentialsFromAgentRelay(workspaceID, joinScopes); err != nil {
		return err
	}
	// Re-validate after bootstrap: if Cloud returns a delegated bundle that
	// omits the compiled relayfile:fs:write:/<provider>/** scope, fail loudly
	// here rather than proceeding to write receipts and call /fs/bulk with an
	// under-scoped token.
	bundle, _, err := loadDelegatedCredentialsForRequest("", workspaceID, joinScopes)
	if err != nil {
		return err
	}
	if !workspaceRequestMatchesDelegatedCredentials(workspaceID, bundle.Workspace()) ||
		!delegatedBundleHasScopes(bundle, requiredRelayfileScopes) {
		return fmt.Errorf("delegated relayfile credentials for workspace %s do not include required scope(s): %s", workspaceID, strings.Join(requiredRelayfileScopes, ", "))
	}
	return nil
}

func delegatedBundleHasScopes(bundle delegatedauth.Bundle, required []string) bool {
	available := append(append([]string(nil), bundle.Scopes...), bundle.RelayfileScopes...)
	for _, want := range required {
		want = strings.TrimSpace(want)
		if want == "" {
			continue
		}
		if !scopeSetAllows(available, want) {
			return false
		}
	}
	return true
}

func resolveWritebackPushPath(localPath, workspaceValue string) (writebackPushResolvedPath, error) {
	abs, err := filepath.Abs(localPath)
	if err != nil {
		return writebackPushResolvedPath{}, err
	}
	if evaluated, err := filepath.EvalSymlinks(abs); err == nil {
		abs = evaluated
	}
	info, err := os.Stat(abs)
	if err != nil {
		return writebackPushResolvedPath{}, err
	}
	if info.IsDir() {
		return writebackPushResolvedPath{}, fmt.Errorf("%s is a directory", abs)
	}
	// Reject FIFOs, device nodes, sockets, etc. os.ReadFile on a special file
	// can hang or read an unintended stream; direct push only accepts regular
	// files.
	if !info.Mode().IsRegular() {
		return writebackPushResolvedPath{}, fmt.Errorf("%s is not a regular file", abs)
	}
	mountRoot, err := findRelayMountRoot(filepath.Dir(abs))
	if err != nil {
		return writebackPushResolvedPath{}, err
	}
	state, err := readWritebackState(mountRoot)
	if err != nil {
		return writebackPushResolvedPath{}, err
	}
	workspaceID := strings.TrimSpace(state.WorkspaceID)
	if workspaceID == "" {
		return writebackPushResolvedPath{}, fmt.Errorf("%s missing workspaceId", filepath.Join(mountRoot, ".relay", "state.json"))
	}
	if strings.TrimSpace(workspaceValue) != "" && !workspaceRequestMatchesDelegatedCredentials(workspaceValue, workspaceID) {
		return writebackPushResolvedPath{}, fmt.Errorf("local path belongs to workspace %s, not %s", workspaceID, workspaceValue)
	}
	root := mountRoot
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return writebackPushResolvedPath{}, err
	}
	if rel == "." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || rel == ".." {
		return writebackPushResolvedPath{}, fmt.Errorf("%s is outside mount root %s", abs, root)
	}
	remotePath := joinRemotePath(readMountRemoteRoot(mountRoot), filepath.ToSlash(rel))
	return writebackPushResolvedPath{
		LocalPath:   abs,
		MountRoot:   mountRoot,
		WorkspaceID: workspaceID,
		RemoteRoot:  readMountRemoteRoot(mountRoot),
		RemotePath:  remotePath,
	}, nil
}

func findRelayMountRoot(start string) (string, error) {
	dir := filepath.Clean(start)
	for {
		if _, err := os.Stat(filepath.Join(dir, ".relay", "state.json")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("could not find .relay/state.json above %s", start)
}

func joinRemotePath(root, rel string) string {
	// Trim a trailing slash from the mount's remoteRoot (e.g. "/linear/") so
	// the join does not produce "/linear//file.json"; the server may treat the
	// double-slash path literally and break path matching/dedupe.
	root = strings.TrimRight(normalizeWritebackFailurePath(root), "/")
	if root == "" {
		root = "/"
	}
	rel = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(rel)), "/")
	if rel == "." || rel == "" {
		return root
	}
	if root == "/" {
		return "/" + rel
	}
	return root + "/" + rel
}

func encodeLocalWritebackContent(raw []byte) (string, string) {
	if utf8.Valid(raw) {
		return string(raw), ""
	}
	return base64.StdEncoding.EncodeToString(raw), "base64"
}

func hashBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func writebackPushScopes(remotePath string) ([]string, []string, error) {
	provider, ok := writebackPushProvider(remotePath)
	if !ok {
		return nil, nil, fmt.Errorf("writeback requires a provider-scoped remote path, got %s", normalizeWritebackFailurePath(remotePath))
	}
	return []string{fmt.Sprintf("fs:write:/%s/**", provider), "ops:read"},
		[]string{fmt.Sprintf("relayfile:fs:write:/%s/**", provider)},
		nil
}

func writebackPushProvider(remotePath string) (string, bool) {
	parts := strings.Split(strings.Trim(normalizeWritebackFailurePath(remotePath), "/"), "/")
	if len(parts) < 2 {
		return "", false
	}
	provider := strings.ToLower(strings.TrimSpace(parts[0]))
	if err := validateLocalProviderID(provider); err != nil {
		return "", false
	}
	return provider, true
}

func writebackPushContentIdentity(workspaceID, remotePath, contentHash string) *contentIdentity {
	if !isWritebackDraftPath(remotePath) {
		return nil
	}
	return &contentIdentity{
		Kind:       "mount-writeback-create-draft",
		Key:        fmt.Sprintf("%s:%s:%s", strings.TrimSpace(workspaceID), normalizeWritebackFailurePath(remotePath), strings.TrimSpace(contentHash)),
		TTLSeconds: 2592000,
	}
}

func isWritebackDraftPath(remotePath string) bool {
	// Remote paths are slash-separated regardless of host OS, so use
	// path.Base (not filepath.Base, which splits on "\\" on Windows).
	base := path.Base(normalizeWritebackFailurePath(remotePath))
	return strings.HasPrefix(base, "factory-create-") && strings.HasSuffix(base, ".json") ||
		relayfile.IsDraftFilePath(remotePath)
}

func isCanonicalWritebackTargetPath(remotePath string) bool {
	remotePath = normalizeWritebackFailurePath(remotePath)
	if remotePath == "" || remotePath == "/" || isWritebackDraftPath(remotePath) {
		return false
	}
	base := path.Base(remotePath)
	return strings.HasSuffix(base, ".json")
}

func newWritebackPushCommandID(workspaceID, remotePath, hash, firstSeenAt string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		strings.TrimSpace(workspaceID),
		normalizeWritebackFailurePath(remotePath),
		strings.TrimSpace(hash),
		strings.TrimSpace(firstSeenAt),
	}, "\x00")))
	return "mountcmd_" + hex.EncodeToString(sum[:])[:32]
}

func writeWritebackPushReceipt(mountRoot string, receipt writebackPushReceipt) error {
	status := strings.TrimSpace(receipt.Status)
	if status == "" {
		status = "pending"
	}
	receipt.Status = status
	if receipt.CorrelationID == "" {
		receipt.CorrelationID = receipt.CommandID
	}
	outboxRoot := filepath.Join(mountRoot, ".relay", "outbox")
	for _, dir := range []string{"pending", "acked", "failed"} {
		if err := safefs.MkdirShared(filepath.Join(outboxRoot, dir)); err != nil {
			return err
		}
	}
	targetDir := "pending"
	// Only the transient pending receipt retains the file body (so a retry can
	// resend it), and it is written 0600 to limit exposure. Terminal receipts
	// drop the body entirely.
	perm := os.FileMode(0o600)
	switch status {
	case "acked":
		targetDir = "acked"
		receipt = receipt.withoutBody()
		perm = 0o644
	case "failed":
		targetDir = "failed"
		receipt = receipt.withoutBody()
		perm = 0o644
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if err := writeFileAtomically(filepath.Join(outboxRoot, targetDir, receipt.CommandID+".json"), data, perm); err != nil {
		return err
	}
	if status != "pending" {
		if err := os.Remove(filepath.Join(outboxRoot, "pending", receipt.CommandID+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func firstBulkWriteResultForPath(results []bulkWriteResult, remotePath string) bulkWriteResult {
	remotePath = normalizeWritebackFailurePath(remotePath)
	for _, result := range results {
		if normalizeWritebackFailurePath(result.Path) == remotePath {
			return result
		}
	}
	if len(results) > 0 {
		return results[0]
	}
	return bulkWriteResult{}
}

func firstBulkWriteErrorForPath(errors []bulkWriteError, remotePath string) string {
	remotePath = normalizeWritebackFailurePath(remotePath)
	for _, item := range errors {
		if normalizeWritebackFailurePath(item.Path) == remotePath {
			return firstNonBlank(item.Message, item.Code)
		}
	}
	if len(errors) > 0 {
		return firstNonBlank(errors[0].Message, errors[0].Code)
	}
	return ""
}

func sanitizeCLIReceiptError(err error) string {
	if err == nil {
		return ""
	}
	message := strings.TrimSpace(err.Error())
	if len(message) > 2000 {
		return message[:2000]
	}
	return message
}

func runWriteback(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("writeback subcommand is required: list, push, update, delete, status, retry, or sweep-drafts")
	}
	switch args[0] {
	case "list":
		return runWritebackList(args[1:], stdout)
	case "push":
		return runWritebackPush(args[1:], stdout)
	case "update":
		return runWritebackUpdate(args[1:], stdout)
	case "delete":
		return runWritebackDelete(args[1:], stdout)
	case "status":
		return runWritebackStatus(args[1:], stdout)
	case "retry":
		return runWritebackRetry(args[1:], stdout)
	case "skip-stuck":
		return runWritebackSkipStuck(args[1:], stdout)
	case "sweep-drafts":
		return runWritebackSweepDrafts(args[1:], stdout)
	default:
		return fmt.Errorf("unknown writeback subcommand %q", args[0])
	}
}

// runWritebackSkipStuck is the operator escape hatch for a wedged events
// cursor. It walks the events cursor forward, dropping consecutive read-404
// ("not readable yet") events immediately without waiting the 5-minute
// treat-as-deleted timer, and reports how many stuck events it skipped.
func runWritebackSkipStuck(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("writeback skip-stuck", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	maxSkips := fs.Int("max", 0, "maximum number of stuck events to skip (0 = unbounded)")
	jsonOutput := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace": true,
		"max":       true,
		"json":      false,
	})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: %s writeback skip-stuck [WORKSPACE] [--workspace WS] [--max N] [--json]", programName())
	}
	if *maxSkips < 0 {
		return errors.New("--max must be >= 0")
	}

	workspaceValue := firstNonBlank(strings.TrimSpace(*workspaceName), firstArg(fs))
	workspaceID, record, err := resolveWorkspaceLikeStatus(workspaceValue)
	if err != nil {
		return err
	}
	if strings.TrimSpace(record.LocalDir) == "" {
		return errors.New("workspace has no local mirror")
	}

	commandClient, err := prepareWorkspaceCommandClient(workspaceID, "", "", defaultJoinScopes)
	if err != nil {
		return err
	}
	tokenValue := commandClient.client.token
	server := strings.TrimSpace(commandClient.client.baseURL)
	timeout := durationEnv("RELAYFILE_MOUNT_TIMEOUT", defaultMountTimeout)
	if timeout <= 0 {
		timeout = defaultMountTimeout
	}
	client := mountsync.NewHTTPClient(server, tokenValue, &http.Client{
		Transport: newWritebackFailureTransport(record.LocalDir, log.Default(), mountsync.NewSyncTransport()),
	})
	remoteRoot := readMountRemoteRoot(record.LocalDir)
	websocketDisabled := false
	syncer, err := mountsync.NewSyncer(client, mountsync.SyncerOptions{
		WorkspaceID: workspaceID,
		RemoteRoot:  remoteRoot,
		LocalRoot:   record.LocalDir,
		WebSocket:   &websocketDisabled,
		RootCtx:     context.Background(),
		Logger:      log.Default(),
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	skipped, syncErr := syncer.SkipStuck(ctx, *maxSkips)
	backlog := syncer.BacklogDraining()

	if *jsonOutput {
		result := struct {
			Workspace string `json:"workspace"`
			Skipped   int    `json:"skipped"`
			Backlog   bool   `json:"backlogRemaining"`
			Error     string `json:"error,omitempty"`
		}{Workspace: workspaceID, Skipped: skipped, Backlog: backlog}
		if syncErr != nil {
			result.Error = syncErr.Error()
		}
		if err := writeJSON(stdout, result); err != nil {
			return err
		}
		return syncErr
	}

	fmt.Fprintf(stdout, "Skipped %d stuck event(s)\n", skipped)
	if backlog {
		fmt.Fprintf(stdout, "Backlog remains — re-run '%s writeback skip-stuck' to continue clearing\n", programName())
	} else {
		fmt.Fprintln(stdout, "Events cursor caught up to live head")
	}
	return syncErr
}

func runWritebackStatus(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("writeback status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOutput := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"json": false,
	})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: %s writeback status [WORKSPACE] [--json]", programName())
	}

	workspaceID, record, err := resolveWorkspaceLikeStatus(firstArg(fs))
	if err != nil {
		return err
	}
	report, err := buildWritebackStatusReport(workspaceID, record.LocalDir)
	if err != nil {
		return err
	}
	if *jsonOutput {
		if err := writeJSON(stdout, report); err != nil {
			return err
		}
	} else {
		printWritebackStatus(stdout, record, report)
	}
	// Exit code reflects ACTIONABLE failures (writebacks still in the
	// dead-letter queue) — not the lifetime `failedWritebacks` counter,
	// which only ever increments. Codex/CodeRabbit flagged on PR #84:
	// once any transient 429/5xx fires, the counter would keep this
	// command exiting non-zero forever even after retries succeed.
	// `Failed` and `Pending` stay in the report for observability.
	if len(report.DeadLettered) > 0 {
		return errWritebackFailuresPresent
	}
	return nil
}

func runWritebackRetry(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("writeback retry", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	opID := fs.String("opId", "", "dead-lettered operation id")
	// --op-id is the kebab-case spelling the relay CLI surface contract
	// requires of a declared flag. --opId stays accepted so existing scripts
	// keep working.
	opIDKebab := fs.String("op-id", "", "dead-lettered operation id (alias for --opId)")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"opId":  true,
		"op-id": true,
	})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: %s writeback retry --op-id OP [WORKSPACE]", programName())
	}
	op := strings.TrimSpace(*opID)
	if op == "" {
		op = strings.TrimSpace(*opIDKebab)
	}
	if op == "" {
		return errors.New("opId is required")
	}
	if strings.ContainsAny(op, `/\`) {
		return fmt.Errorf("invalid opId %q", op)
	}

	workspaceID, record, err := resolveWorkspaceLikeStatus(firstArg(fs))
	if err != nil {
		return err
	}
	if strings.TrimSpace(record.LocalDir) == "" {
		return fmt.Errorf("unknown dead-letter op %q: workspace %s has no local mirror", op, workspaceID)
	}
	recordPath := filepath.Join(deadLetterDirFor(record.LocalDir), op+".json")
	payload, err := safefs.ReadUnder(deadLetterDirFor(record.LocalDir), op+".json")
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("unknown dead-letter op %q", op)
		}
		return err
	}
	var dl deadLetterRecord
	if err := json.Unmarshal(payload, &dl); err != nil {
		return fmt.Errorf("invalid dead-letter record %s: %w", recordPath, err)
	}
	if strings.TrimSpace(dl.OpID) == "" {
		dl.OpID = op
	}
	if dl.OpID != op {
		return fmt.Errorf("dead-letter record %s contains opId %q, expected %q", recordPath, dl.OpID, op)
	}

	if err := retryDeadLetterWriteback(workspaceID, record, dl); err != nil {
		return fmt.Errorf("retry op %s: %w", op, err)
	}
	if err := os.Remove(recordPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("retry queued but failed to remove %s: %w", recordPath, err)
	}
	sidecarPath := deadLetterErrorPathFor(record.LocalDir, op)
	if err := os.Remove(sidecarPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("retry queued but failed to remove %s: %w", sidecarPath, err)
	}
	fmt.Fprintf(stdout, "Retry queued for op %s\n", op)
	return nil
}

func runOps(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("ops subcommand is required: list or replay")
	}
	switch args[0] {
	case "list":
		return runOpsList(args[1:], stdout)
	case "replay":
		return runOpsReplay(args[1:], stdin, stdout)
	default:
		return fmt.Errorf("unknown ops subcommand %q", args[0])
	}
}

func runOpsList(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ops list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	jsonOutput := fs.Bool("json", false, "emit JSON")
	noRefresh := fs.Bool("no-refresh", false, "skip refreshing the local mirror from the server")
	server := fs.String("server", "", "relayfile server URL override")
	tokenOverride := fs.String("token", "", "relayfile token override")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace":  true,
		"json":       false,
		"no-refresh": false,
		"server":     true,
		"token":      true,
	})); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("usage: %s ops list [--workspace NAME] [--json] [--no-refresh]", programName())
	}
	record, err := resolveWorkspaceRecord(strings.TrimSpace(*workspaceName))
	if err != nil {
		return err
	}
	if record.LocalDir == "" {
		if *jsonOutput {
			return writeJSON(stdout, []deadLetterRecord{})
		}
		fmt.Fprintln(stdout, "No dead-lettered ops")
		return nil
	}

	if !*noRefresh {
		// Best-effort refresh: surface the warning but keep showing the
		// local mirror so users can still see and replay known failures
		// when offline.
		if err := refreshDeadLetterMirror(record, strings.TrimSpace(*server), strings.TrimSpace(*tokenOverride)); err != nil {
			fmt.Fprintf(stdout, "warning: could not refresh from server: %v\n", err)
		}
	}

	records, err := readDeadLetterRecords(record.LocalDir)
	if err != nil {
		return err
	}
	if *jsonOutput {
		return writeJSON(stdout, records)
	}
	if len(records) == 0 {
		fmt.Fprintln(stdout, "No dead-lettered ops")
		return nil
	}
	fmt.Fprintln(stdout, "op_id\tpath\tcode\tattempts\tlast_attempted_at")
	for _, r := range records {
		fmt.Fprintf(stdout, "%s\t%s\t%s\t%d\t%s\n",
			r.OpID,
			defaultIfBlank(r.Path, "-"),
			defaultIfBlank(r.Code, "-"),
			r.Attempts,
			defaultIfBlank(r.LastAttemptedAt, "-"),
		)
	}
	return nil
}

func readDeadLetterRecords(localDir string) ([]deadLetterRecord, error) {
	dir := deadLetterDirFor(localDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	records := make([]deadLetterRecord, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || strings.HasSuffix(entry.Name(), ".error.json") {
			continue
		}
		payload, err := safefs.ReadUnder(dir, entry.Name())
		if err != nil {
			return nil, err
		}
		var record deadLetterRecord
		if err := json.Unmarshal(payload, &record); err != nil {
			return nil, fmt.Errorf("invalid dead-letter record %s: %w", entry.Name(), err)
		}
		if strings.TrimSpace(record.OpID) == "" {
			// Use filename as a fallback so the user can still replay it.
			record.OpID = strings.TrimSuffix(entry.Name(), ".json")
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool {
		return records[i].OpID < records[j].OpID
	})
	return records, nil
}

func resolveWorkspaceLikeStatus(value string) (string, workspaceRecord, error) {
	// CodeRabbit flagged on PR #84: `writeback status` should work
	// offline / with expired creds — it only inspects local mirror
	// state. Try the local workspace registry first when the user
	// supplies a name/id; only fall back to the credentials path when
	// nothing local matches (or when no value was given and we need
	// the JWT's `wks` claim to identify the default).
	//
	// When no value is given, resolve the modern selection chain (env
	// RELAYFILE_WORKSPACE, active Agent Relay workspace, catalog default)
	// against the local registry before the credentials path: in the
	// delegated Agent Relay flow credentials.json is removed, so falling
	// straight through to loadCredentials would fail even when a default
	// local mirror exists.
	trimmed := strings.TrimSpace(value)
	candidate := trimmed
	if candidate == "" {
		if name, _ := activeWorkspaceName(""); strings.TrimSpace(name) != "" {
			candidate = strings.TrimSpace(name)
		}
	}
	if candidate != "" {
		if local, ok := workspaceRecordByName(candidate); ok {
			workspaceID := firstNonBlank(strings.TrimSpace(local.RelayWorkspaceID), strings.TrimSpace(local.ID))
			if workspaceID == "" {
				workspaceID = local.Name
			}
			return workspaceID, local, nil
		}
		if local, ok := workspaceRecordByID(candidate); ok {
			return firstNonBlank(strings.TrimSpace(local.RelayWorkspaceID), strings.TrimSpace(local.ID)), local, nil
		}
	}

	creds, err := loadCredentials()
	if err != nil {
		return "", workspaceRecord{}, err
	}
	tokenValue := resolveToken("", creds)
	workspaceID, err := resolveWorkspaceIDWithToken("", tokenValue)
	if trimmed != "" {
		workspaceID, err = resolveWorkspaceIDWithToken(trimmed, tokenValue)
	}
	if err != nil {
		return "", workspaceRecord{}, err
	}
	record, _ := workspaceRecordByID(workspaceID)
	if strings.TrimSpace(record.ID) == "" {
		record.ID = workspaceID
	}
	if strings.TrimSpace(record.Name) == "" {
		record.Name = workspaceID
	}
	return workspaceID, record, nil
}

func buildWritebackStatusReport(workspaceID, localDir string) (writebackStatusReport, error) {
	report := writebackStatusReport{
		WorkspaceID:         workspaceID,
		DeadLettered:        []writebackStatusDeadLetter{},
		LastErrorByProvider: map[string]string{},
	}
	if strings.TrimSpace(localDir) == "" {
		return report, nil
	}

	state, err := readWritebackState(localDir)
	if err != nil {
		return writebackStatusReport{}, err
	}
	report.Pending = state.PendingWriteback
	report.Failed = state.FailedWritebacks
	for _, provider := range state.Providers {
		name := strings.TrimSpace(provider.Provider)
		lastError := strings.TrimSpace(provider.LastError)
		if name != "" && lastError != "" {
			report.LastErrorByProvider[name] = lastError
		}
	}

	records, err := readDeadLetterRecords(localDir)
	if err != nil {
		return writebackStatusReport{}, err
	}
	report.DeadLettered = make([]writebackStatusDeadLetter, 0, len(records))
	for _, record := range records {
		report.DeadLettered = append(report.DeadLettered, writebackStatusDeadLetter{
			OpID:       record.OpID,
			Path:       record.Path,
			LastStatus: record.LastStatus,
			TS:         firstNonBlank(record.Timestamp, record.LastAttemptedAt, record.CreatedAt),
		})
	}
	return report, nil
}

func readWritebackState(localDir string) (syncStateFile, error) {
	payload, err := safefs.ReadUnder(localDir, ".relay", "state.json")
	if err != nil {
		if os.IsNotExist(err) {
			return syncStateFile{}, nil
		}
		return syncStateFile{}, err
	}
	var state syncStateFile
	if err := json.Unmarshal(payload, &state); err != nil {
		return syncStateFile{}, fmt.Errorf("invalid writeback state: %w", err)
	}
	return state, nil
}

func printWritebackStatus(stdout io.Writer, record workspaceRecord, report writebackStatusReport) {
	workspaceLabel := report.WorkspaceID
	if strings.TrimSpace(record.Name) != "" && record.Name != report.WorkspaceID {
		workspaceLabel = fmt.Sprintf("%s (%s)", report.WorkspaceID, record.Name)
	}
	fmt.Fprintf(stdout, "workspace: %s\n", workspaceLabel)
	if strings.TrimSpace(record.LocalDir) != "" {
		fmt.Fprintf(stdout, "local mirror: %s\n", record.LocalDir)
	} else {
		fmt.Fprintln(stdout, "local mirror: not configured")
	}
	fmt.Fprintf(stdout, "pending: %d\n", report.Pending)
	fmt.Fprintf(stdout, "failed: %d\n", report.Failed)
	fmt.Fprintf(stdout, "dead-lettered: %d\n", len(report.DeadLettered))
	if len(report.DeadLettered) > 0 {
		fmt.Fprintln(stdout, "\nDead-lettered ops:")
		fmt.Fprintln(stdout, "op_id\tpath\tlast_status\tts")
		for _, item := range report.DeadLettered {
			lastStatus := "-"
			if item.LastStatus != 0 {
				lastStatus = strconv.Itoa(item.LastStatus)
			}
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n",
				item.OpID,
				defaultIfBlank(item.Path, "-"),
				lastStatus,
				defaultIfBlank(item.TS, "-"),
			)
		}
	}
	if len(report.LastErrorByProvider) > 0 {
		providers := make([]string, 0, len(report.LastErrorByProvider))
		for provider := range report.LastErrorByProvider {
			providers = append(providers, provider)
		}
		sort.Strings(providers)
		fmt.Fprintln(stdout, "\nLast errors by provider:")
		for _, provider := range providers {
			fmt.Fprintf(stdout, "  %s: %s\n", provider, report.LastErrorByProvider[provider])
		}
	}
	if report.Failed == 0 && len(report.DeadLettered) == 0 {
		fmt.Fprintln(stdout, "\nno failures")
	}
}

func retryDeadLetterWriteback(workspaceID string, record workspaceRecord, dl deadLetterRecord) error {
	if strings.TrimSpace(record.LocalDir) == "" {
		return errors.New("workspace has no local mirror")
	}
	paths := deadLetterRetryPaths(dl.Path)
	if len(paths) == 0 {
		return fmt.Errorf("dead-letter record %s has no retryable path", dl.OpID)
	}

	creds, err := loadCredentials()
	if err != nil {
		return err
	}
	tokenValue := resolveToken("", creds)
	if tokenValue == "" {
		return errors.New("token is required; set RELAYFILE_TOKEN or pass explicit relayfile credentials")
	}
	server := strings.TrimSpace(record.Server)
	if server == "" {
		server = resolveServer("", creds)
	}
	retryTimeout := durationEnv("RELAYFILE_MOUNT_TIMEOUT", defaultMountTimeout)
	if retryTimeout <= 0 {
		retryTimeout = defaultMountTimeout
	}
	// No whole-request Timeout: net/http enforces http.Client.Timeout
	// independent of context and would kill a long-but-progressing
	// bootstrap body read. Cancellation is owned by the per-cycle /
	// bootstrap / cursor contexts; the sync transport bounds
	// connect/handshake/time-to-first-byte instead.
	client := mountsync.NewHTTPClient(server, tokenValue, &http.Client{
		Transport: newWritebackFailureTransport(record.LocalDir, log.Default(), mountsync.NewSyncTransport()),
	})
	// Read the live mount's remoteRoot from .relay/state.json instead
	// of hardcoding "/". CodeRabbit flagged on PR #84: a mount created
	// with `--remote-path /github` has dead-letter paths under /github,
	// and retrying with RemoteRoot:"/" would look up `<localDir>/github/...`
	// instead of `<localDir>/...`, so replay would fail even though the
	// mirrored file exists.
	remoteRoot := readMountRemoteRoot(record.LocalDir)
	websocketDisabled := false
	syncer, err := mountsync.NewSyncer(client, mountsync.SyncerOptions{
		WorkspaceID: workspaceID,
		RemoteRoot:  remoteRoot,
		LocalRoot:   record.LocalDir,
		WebSocket:   &websocketDisabled,
		RootCtx:     context.Background(),
		Logger:      log.Default(),
	})
	if err != nil {
		return err
	}

	for _, remotePath := range paths {
		relativePath, err := retryRelativePath(record.LocalDir, remoteRoot, remotePath)
		if err != nil {
			return err
		}
		retryCtx, cancel := context.WithTimeout(context.Background(), retryTimeout)
		err = syncer.HandleLocalChange(retryCtx, relativePath, fsnotify.Write)
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

// readMountRemoteRoot reads the live mount's remoteRoot from
// <localDir>/.relay/state.json. Defaults to "/" when missing or
// unparseable so retry on a root mount works without state.json
// being present.
func readMountRemoteRoot(localDir string) string {
	if strings.TrimSpace(localDir) == "" {
		return "/"
	}
	data, err := safefs.ReadUnder(localDir, ".relay", "state.json")
	if err != nil {
		return "/"
	}
	var s struct {
		RemoteRoot string `json:"remoteRoot"`
	}
	if json.Unmarshal(data, &s) != nil {
		return "/"
	}
	if root := strings.TrimSpace(s.RemoteRoot); root != "" {
		return root
	}
	return "/"
}

func deadLetterRetryPaths(raw string) []string {
	parts := strings.Split(raw, ",")
	paths := make([]string, 0, len(parts))
	for _, part := range parts {
		path := normalizeWritebackFailurePath(part)
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

func retryRelativePath(localDir, remoteRoot, remotePath string) (string, error) {
	remotePath = normalizeWritebackFailurePath(remotePath)
	if remotePath == "" || remotePath == "/" {
		return "", fmt.Errorf("invalid retry path %q", remotePath)
	}
	// Strip the mount's remoteRoot from the dead-letter path so the
	// remaining suffix can be joined to the local mirror's root. For
	// a mount with RemoteRoot=/github and dead-letter path
	// /github/file.md, this yields a relative path of `file.md` which
	// correctly resolves to <localDir>/file.md.
	root := normalizeWritebackFailurePath(remoteRoot)
	relPath := remotePath
	if root != "" && root != "/" {
		if relPath != root && !strings.HasPrefix(relPath, root+"/") {
			return "", fmt.Errorf("retry path %q is not under mount root %q", remotePath, root)
		}
		relPath = strings.TrimPrefix(relPath, root)
	}
	relPath = strings.TrimPrefix(relPath, "/")
	cleanRelative := filepath.Clean(filepath.FromSlash(relPath))
	if cleanRelative == "." || strings.HasPrefix(cleanRelative, ".."+string(os.PathSeparator)) || cleanRelative == ".." {
		return "", fmt.Errorf("invalid retry path %q", remotePath)
	}
	localPath := filepath.Join(localDir, cleanRelative)
	info, err := os.Stat(localPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("local file for retry path %s does not exist", remotePath)
		}
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("local retry path %s is a directory", remotePath)
	}
	return filepath.ToSlash(cleanRelative), nil
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

type opsListResponse struct {
	Items []struct {
		OpID          string  `json:"opId"`
		Path          string  `json:"path,omitempty"`
		Action        string  `json:"action,omitempty"`
		Provider      string  `json:"provider,omitempty"`
		Status        string  `json:"status"`
		AttemptCount  int     `json:"attemptCount"`
		LastError     *string `json:"lastError,omitempty"`
		CreatedAt     string  `json:"createdAt,omitempty"`
		UpdatedAt     string  `json:"updatedAt,omitempty"`
		CorrelationID string  `json:"correlationId,omitempty"`
	} `json:"items"`
	NextCursor *string `json:"nextCursor,omitempty"`
}

// refreshDeadLetterMirror reconciles the local .relay/dead-letter/ directory
// against the server's view per contract §8.4. New dead-lettered ops are
// written; ops the server no longer reports as dead-lettered are pruned so
// the local mirror does not show stale entries after replay or ack.
func refreshDeadLetterMirror(record workspaceRecord, serverOverride, tokenOverride string) error {
	if record.LocalDir == "" {
		return nil
	}
	creds, err := loadCredentials()
	if err != nil {
		return err
	}
	tokenValue := resolveToken(tokenOverride, creds)
	client, err := newAPIClient(resolveServer(serverOverride, creds), tokenValue)
	if err != nil {
		return err
	}

	var feed opsListResponse
	if err := client.getJSON(
		context.Background(),
		fmt.Sprintf("/v1/workspaces/%s/ops?status=dead_lettered&limit=200", url.PathEscape(record.ID)),
		&feed,
	); err != nil {
		return err
	}

	dir := deadLetterDirFor(record.LocalDir)
	if err := safefs.MkdirShared(dir); err != nil {
		return err
	}

	keep := make(map[string]struct{}, len(feed.Items))
	baseURL := strings.TrimRight(client.baseURL, "/")
	for _, item := range feed.Items {
		opID := safeWritebackOpID(item.OpID)
		if opID == "" {
			if trimmed := strings.TrimSpace(item.OpID); trimmed != "" {
				fmt.Fprintf(os.Stderr, "warning: skipping dead-letter op with unsafe id %q\n", trimmed)
			}
			continue
		}
		keep[opID] = struct{}{}
		message := ""
		if item.LastError != nil {
			message = strings.TrimSpace(*item.LastError)
		}
		code := classifyDeadLetterCode(message)
		dl := deadLetterRecord{
			OpID:            opID,
			Path:            item.Path,
			Code:            code,
			Message:         message,
			CreatedAt:       item.CreatedAt,
			LastAttemptedAt: item.UpdatedAt,
			Attempts:        item.AttemptCount,
			ReplayURL: fmt.Sprintf(
				"%s/v1/workspaces/%s/ops/%s/replay",
				baseURL,
				url.PathEscape(record.ID),
				url.PathEscape(opID),
			),
		}
		payload, err := json.MarshalIndent(dl, "", "  ")
		if err != nil {
			return err
		}
		if err := writeFileAtomically(filepath.Join(dir, opID+".json"), payload, 0o644); err != nil {
			return err
		}
	}

	// Prune local payload records the server no longer reports as
	// dead-lettered. Diagnostic sidecars (<opID>.error.json) are bound to
	// their payload's lifecycle: they are skipped here and removed together
	// with the payload, never evaluated as standalone payload records.
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".error.json") {
			continue
		}
		opID := strings.TrimSuffix(name, ".json")
		if _, ok := keep[opID]; ok {
			continue
		}
		_ = os.Remove(filepath.Join(dir, name))
		_ = os.Remove(deadLetterErrorPathFor(record.LocalDir, opID))
	}
	return nil
}

func classifyDeadLetterCode(message string) string {
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, "schema") || strings.Contains(lower, "validation"):
		return "validation_error"
	case strings.Contains(lower, "permission") || strings.Contains(lower, "forbidden"):
		return "forbidden"
	case strings.Contains(lower, "not found"):
		return "not_found"
	case message == "":
		return "non_retryable"
	default:
		return "non_retryable"
	}
}

func runOpsReplay(args []string, stdin io.Reader, stdout io.Writer) error {
	_ = stdin
	fs := flag.NewFlagSet("ops replay", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	cloudAPIURL := fs.String("cloud-api-url", envOrDefault("RELAYFILE_CLOUD_API_URL", defaultCloudAPIURL), "Relayfile Cloud API URL")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace":     true,
		"cloud-api-url": true,
	})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: %s ops replay OPID [--workspace NAME]", programName())
	}
	opID := strings.TrimSpace(fs.Arg(0))
	if opID == "" {
		return errors.New("opId is required")
	}
	record, err := resolveWorkspaceRecord(strings.TrimSpace(*workspaceName))
	if err != nil {
		return err
	}
	cloudCreds, err := ensureCloudCredentials(strings.TrimSpace(*cloudAPIURL), "", 5*time.Minute, false, io.Discard)
	if err != nil {
		return err
	}
	client, err := newAPIClient(cloudCreds.APIURL, cloudCreds.AccessToken)
	if err != nil {
		return err
	}
	if err := client.postJSON(
		context.Background(),
		fmt.Sprintf("/api/v1/workspaces/%s/ops/%s/replay", url.PathEscape(record.ID), url.PathEscape(opID)),
		struct{}{},
		nil,
	); err != nil {
		return err
	}
	// Per contract §8.4, on successful replay the local mirror record is
	// removed so the user's view stays in sync with the queue.
	if record.LocalDir != "" {
		path := filepath.Join(deadLetterDirFor(record.LocalDir), opID+".json")
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(stdout, "warning: replay queued but failed to remove %s: %v\n", path, err)
		}
		sidecar := deadLetterErrorPathFor(record.LocalDir, opID)
		if err := os.Remove(sidecar); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(stdout, "warning: replay queued but failed to remove %s: %v\n", sidecar, err)
		}
	}
	fmt.Fprintf(stdout, "Replay queued for op %s\n", opID)
	return nil
}

func runPull(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	provider := fs.String("provider", "", "provider id (default: refresh all connected providers)")
	reason := fs.String("reason", "manual", "free-form reason recorded server-side")
	server := fs.String("server", "", "relayfile server URL override")
	tokenOverride := fs.String("token", "", "relayfile token override")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace": true,
		"provider":  true,
		"reason":    true,
		"server":    true,
		"token":     true,
	})); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("usage: %s pull [--workspace NAME] [--provider PROVIDER] [--reason TEXT]", programName())
	}

	commandClient, err := prepareWorkspaceCommandClient(strings.TrimSpace(*workspaceName), *server, *tokenOverride, defaultJoinScopes)
	if err != nil {
		return err
	}

	providers, err := resolvePullProviders(commandClient, strings.TrimSpace(*provider))
	if err != nil {
		return err
	}
	if len(providers) == 0 {
		fmt.Fprintln(stdout, "No connected providers to refresh")
		return nil
	}

	for _, p := range providers {
		var queued struct {
			Status string `json:"status"`
			ID     string `json:"id"`
		}
		body := struct {
			Provider string `json:"provider"`
			Reason   string `json:"reason,omitempty"`
		}{Provider: p, Reason: strings.TrimSpace(*reason)}
		if err := commandClient.postWorkspaceJSON(
			context.Background(),
			func(workspaceID string) string {
				return fmt.Sprintf("/v1/workspaces/%s/sync/refresh", url.PathEscape(workspaceID))
			},
			body,
			&queued,
		); err != nil {
			return fmt.Errorf("refresh %s: %w", p, err)
		}
		fmt.Fprintf(stdout, "%s refresh queued (%s)\n", p, defaultIfBlank(queued.ID, "queued"))
	}
	return nil
}

func resolvePullProviders(commandClient *workspaceCommandClient, requested string) ([]string, error) {
	if requested != "" {
		return []string{normalizeProviderID(requested)}, nil
	}
	var status syncStatusResponse
	err := commandClient.getWorkspaceJSON(context.Background(), func(workspaceID string) string {
		return fmt.Sprintf("/v1/workspaces/%s/sync/status", url.PathEscape(workspaceID))
	}, &status)
	if err != nil {
		return nil, err
	}
	providers := make([]string, 0, len(status.Providers))
	for _, entry := range status.Providers {
		if strings.TrimSpace(entry.Provider) == "" {
			continue
		}
		providers = append(providers, entry.Provider)
	}
	return providers, nil
}

func runWorkspaceCreate(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("workspace create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	token := fs.String("token", "", "relayfile token override")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"token": true,
	})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: %s workspace create NAME [--token TOKEN]", programName())
	}

	name := strings.TrimSpace(fs.Arg(0))
	if name == "" {
		return errors.New("workspace name is required")
	}
	explicitToken := resolveExplicitToken(*token)
	hasCloudSession, err := hasConfiguredAgentRelayCloudSession()
	if err != nil {
		return err
	}
	if explicitToken == "" && hasCloudSession {
		cloud, err := cloudCredentialsFromAgentRelay()
		if err != nil {
			return err
		}
		record, _, err := ensureWorkspaceForSetup(cloud, name, "")
		if err != nil {
			return err
		}
		relayWorkspaceID := firstNonEmpty(record.RelayWorkspaceID, record.ID)
		delegated, err := delegatedRelayfileTokenViaCloud(cloud, relayWorkspaceID, record.AgentName, record.Scopes)
		if err != nil {
			return err
		}
		if err := delegatedauth.SaveAtomic(delegatedCredentialsPathForRequest(record.ID, record.Scopes), delegated); err != nil {
			return fmt.Errorf("persist delegated relayfile credentials: %w", err)
		}
		record, err = persistDelegatedWorkspace(record, delegated, "", true)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Workspace %s ready (id: %s)\n", record.Name, record.ID)
		return nil
	}
	if explicitToken == "" {
		if _, err := loadCredentials(); err != nil {
			return err
		}
	}
	record, err := upsertWorkspace(name)
	if err != nil {
		return err
	}
	workspaceID := record.ID
	if workspaceID == "" {
		workspaceID = name
	}
	fmt.Fprintf(stdout, "Workspace %s ready (id: %s)\n", record.Name, workspaceID)
	return nil
}

func runWorkspaceJoin(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("workspace join", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cloudAPIURL := fs.String("cloud-api-url", envOrDefault("RELAYFILE_CLOUD_API_URL", defaultCloudAPIURL), "Relayfile Cloud API URL")
	cloudToken := fs.String("cloud-token", strings.TrimSpace(os.Getenv("RELAYFILE_CLOUD_TOKEN")), "Relayfile Cloud access token; skips browser login when set")
	name := fs.String("name", "", "local workspace name")
	writeAccess := fs.Bool("write", false, "request read/write workspace token scopes")
	noOpen := fs.Bool("no-open", false, "print browser URLs instead of opening them")
	loginTimeout := fs.Duration("login-timeout", 5*time.Minute, "cloud login timeout")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"cloud-api-url": true,
		"cloud-token":   true,
		"name":          true,
		"write":         false,
		"no-open":       false,
		"login-timeout": true,
	})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: %s workspace join WORKSPACE_ID [--name NAME] [--write]", programName())
	}

	workspaceID := strings.TrimSpace(fs.Arg(0))
	if workspaceID == "" {
		return errors.New("workspace id is required")
	}
	localName := strings.TrimSpace(*name)
	if localName == "" {
		if record, ok := workspaceRecordByID(workspaceID); ok && strings.TrimSpace(record.Name) != "" {
			localName = record.Name
		} else {
			localName = workspaceID
		}
	}
	scopes := append([]string(nil), defaultInspectScopes...)
	if *writeAccess {
		scopes = append([]string(nil), defaultJoinScopes...)
	}
	record := workspaceRecord{
		Name:      localName,
		ID:        workspaceID,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		AgentName: "relayfile-cli",
		Scopes:    scopes,
	}
	cloudCreds, err := ensureCloudCredentials(strings.TrimSpace(*cloudAPIURL), strings.TrimSpace(*cloudToken), *loginTimeout, !*noOpen, stdout)
	if err != nil {
		return err
	}
	delegated, err := delegatedRelayfileTokenViaCloud(cloudCreds, workspaceID, record.AgentName, record.Scopes)
	if err != nil {
		return err
	}
	if err := delegatedauth.SaveAtomic(delegatedCredentialsPathForRequest(record.ID, record.Scopes), delegated); err != nil {
		return fmt.Errorf("persist delegated relayfile credentials: %w", err)
	}
	record, err = persistDelegatedWorkspace(record, delegated, "", true)
	if err != nil {
		return err
	}
	mode := "read-only"
	if *writeAccess {
		mode = "read/write"
	}
	fmt.Fprintf(stdout, "Joined workspace %s (id: %s, %s)\n", localName, record.ID, mode)
	return nil
}

func runWorkspaceUse(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("workspace use", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: %s workspace use NAME", programName())
	}

	if err := ensureAgentRelayCLICompatible(); err != nil {
		return err
	}
	cmd := agentRelayCommand(context.Background(), "workspace", "switch", fs.Arg(0))
	cmd.Stdout = stdout
	cmd.Stderr = stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("agent-relay workspace switch failed: %w", err)
	}
	fmt.Fprintln(stdout, "Relayfile uses the active agent-relay workspace.")
	return nil
}

func runWorkspaceList(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("workspace list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", "", "relayfile server URL override")
	token := fs.String("token", "", "relayfile token override")
	namesOnly := fs.Bool("names-only", false, "print bare workspace names without an active marker")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"server":     true,
		"token":      true,
		"names-only": false,
	})); err != nil {
		return err
	}

	creds, _ := loadCredentials()
	tokenValue := resolveExplicitToken(*token)
	hasCloudSession, cloudSessionErr := hasConfiguredAgentRelayCloudSession()
	if cloudSessionErr != nil {
		return cloudSessionErr
	}
	if tokenValue == "" && hasCloudSession {
		cloud, err := cloudCredentialsFromAgentRelay()
		if err != nil {
			return err
		}
		workspaces, err := listCloudWorkspaces(cloud)
		if err != nil {
			return err
		}
		activeName := activeCloudWorkspaceName(workspaces)
		for _, workspace := range workspaces {
			if *namesOnly || activeName == "" {
				fmt.Fprintln(stdout, workspace.Name)
				continue
			}
			marker := "  "
			if workspace.Name == activeName {
				marker = "* "
			}
			fmt.Fprintln(stdout, marker+workspace.Name)
		}
		return nil
	}
	if tokenValue == "" {
		tokenValue = resolveToken("", creds)
	}
	activeName, _ := activeWorkspaceName(tokenValue)
	emit := func(name string) {
		if *namesOnly || activeName == "" {
			fmt.Fprintln(stdout, name)
			return
		}
		marker := "  "
		if name == activeName {
			marker = "* "
		}
		fmt.Fprintln(stdout, marker+name)
	}

	client, err := newAPIClient(resolveServer(*server, creds), tokenValue)
	if err == nil {
		var remote adminWorkspaceList
		err = client.getJSON(context.Background(), "/v1/admin/workspaces", &remote)
		if err != nil {
			err = client.getJSON(context.Background(), "/v1/admin/sync", &remote)
		}
		if err == nil {
			names := remoteWorkspaceNames(remote)
			if len(names) > 0 {
				for _, name := range names {
					emit(name)
				}
				return nil
			}
		}
	}

	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return err
	}
	for _, name := range workspaceCatalogNames(catalog, tokenValue) {
		emit(name)
	}
	return nil
}

// activeWorkspaceName returns the name (preferred) or id of the workspace
// that resolveWorkspaceRecord would pick when no explicit value is passed,
// alongside a short human-readable source ("env RELAYFILE_WORKSPACE",
// "token", "default") for diagnostics. Returns "" if no active workspace
// can be resolved.
func activeWorkspaceName(token string) (string, string) {
	if envValue := strings.TrimSpace(os.Getenv("RELAYFILE_WORKSPACE")); envValue != "" {
		if record, ok := workspaceRecordByName(envValue); ok {
			return record.Name, "env RELAYFILE_WORKSPACE"
		}
		if record, ok := workspaceRecordByID(envValue); ok {
			return record.Name, "env RELAYFILE_WORKSPACE"
		}
		return envValue, "env RELAYFILE_WORKSPACE"
	}
	if tokenWS := workspaceIDFromToken(token); tokenWS != "" {
		if record, ok := workspaceRecordByID(tokenWS); ok {
			return record.Name, "token"
		}
		return tokenWS, "token"
	}
	if workspace, err := activeWorkspaceFromAgentRelay(); err == nil {
		return workspace.Name, "agent-relay"
	}
	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return "", ""
	}
	if name := strings.TrimSpace(catalog.Default); name != "" {
		return name, "default"
	}
	return "", ""
}

func activeCloudWorkspaceName(workspaces []cloudWorkspaceSummary) string {
	if value := strings.TrimSpace(os.Getenv("RELAYFILE_WORKSPACE")); value != "" {
		for _, workspace := range workspaces {
			if value == workspace.ID || value == workspace.Slug || value == workspace.Name {
				return workspace.Name
			}
		}
	}
	if catalog, err := loadWorkspaceCatalog(); err == nil {
		defaultName := strings.TrimSpace(catalog.Default)
		for _, record := range catalog.Workspaces {
			if record.Name != defaultName {
				continue
			}
			for _, workspace := range workspaces {
				if record.ID == workspace.ID || record.RelayWorkspaceID == workspace.ID {
					return workspace.Name
				}
			}
		}
	}
	if len(workspaces) == 1 {
		return workspaces[0].Name
	}
	return ""
}

func runWorkspaceCurrent(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("workspace current", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	token := fs.String("token", "", "relayfile token override")
	verbose := fs.Bool("verbose", false, "include workspace id and selection source")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"token":   true,
		"verbose": false,
	})); err != nil {
		return err
	}

	creds, _ := loadCredentials()
	tokenValue := resolveExplicitToken(*token)
	if tokenValue == "" {
		hasCloudSession, err := hasConfiguredAgentRelayCloudSession()
		if err != nil {
			return err
		}
		if hasCloudSession {
			cloud, err := cloudCredentialsFromAgentRelay()
			if err != nil {
				return err
			}
			workspaces, err := listCloudWorkspaces(cloud)
			if err != nil {
				return err
			}
			if name := activeCloudWorkspaceName(workspaces); name != "" {
				if !*verbose {
					fmt.Fprintln(stdout, name)
					return nil
				}
				fmt.Fprintf(stdout, "%s (source: Agent Relay Cloud session)\n", name)
				return nil
			}
			return errors.New("no active workspace: the Agent Relay Cloud session can access multiple workspaces; set RELAYFILE_WORKSPACE or pass a workspace name")
		}
		tokenValue = resolveToken("", creds)
	}
	name, source := activeWorkspaceName(tokenValue)
	if name == "" {
		return errors.New("no active workspace; pass WORKSPACE, set RELAYFILE_WORKSPACE, or run 'agent-relay workspace switch NAME'")
	}
	if !*verbose {
		fmt.Fprintln(stdout, name)
		return nil
	}
	id := name
	if record, ok := workspaceRecordByName(name); ok && strings.TrimSpace(record.ID) != "" {
		id = record.ID
	}
	if id != "" && id != name {
		fmt.Fprintf(stdout, "%s (id: %s, source: %s)\n", name, id, source)
	} else {
		fmt.Fprintf(stdout, "%s (source: %s)\n", name, source)
	}
	return nil
}

func runWorkspaceView(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("workspace view subcommand is required: add, list, or remove")
	}
	switch args[0] {
	case "add":
		return runWorkspaceViewAdd(args[1:], stdout)
	case "list":
		return runWorkspaceViewList(args[1:], stdout)
	case "remove":
		return runWorkspaceViewRemove(args[1:], stdout)
	default:
		return fmt.Errorf("unknown workspace view subcommand %q", args[0])
	}
}

// runWorkspaceViewAdd creates an alias into the registered canonical mirror.
// It deliberately does not invoke mount: an alias must never acquire its own
// event cursor, watcher, writeback outbox, or workspace registration.
func runWorkspaceViewAdd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("workspace view add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	replace := fs.Bool("replace", false, "replace an existing relayfile view symlink")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace": true,
		"replace":   false,
	})); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return fmt.Errorf("usage: %s workspace view add REMOTE_PATH LOCAL_DIR [--workspace NAME] [--replace]", programName())
	}
	workspaceID, record, err := resolveWorkspaceLikeStatus(strings.TrimSpace(*workspaceName))
	if err != nil {
		return err
	}
	if strings.TrimSpace(record.LocalDir) == "" {
		return fmt.Errorf("workspace %s has no registered canonical mirror; mount it before adding a view", workspaceID)
	}
	remotePath, err := normalizeWorkspaceViewRemotePath(fs.Arg(0))
	if err != nil {
		return err
	}
	localInput := strings.TrimSpace(fs.Arg(1))
	if localInput == "" {
		return errors.New("workspace view local directory is required")
	}
	localDir, err := filepath.Abs(localInput)
	if err != nil {
		return err
	}
	canonicalRoot, err := filepath.Abs(record.LocalDir)
	if err != nil {
		return err
	}
	if workspaceViewPathWithin(canonicalRoot, localDir) {
		return errors.New("workspace view local directory must be outside the canonical mirror")
	}
	target, err := workspaceViewTarget(record.LocalDir, remotePath)
	if err != nil {
		return err
	}
	if filepath.Clean(localDir) == filepath.Clean(target) {
		return errors.New("workspace view local directory must differ from its canonical mirror target")
	}
	previousViews := append([]workspaceViewRecord(nil), record.Views...)
	record.Views = upsertWorkspaceView(record.Views, workspaceViewRecord{
		RemotePath: remotePath,
		LocalDir:   localDir,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
	})
	if _, err := upsertWorkspaceDetails(record); err != nil {
		return err
	}
	if err := installWorkspaceView(localDir, target, *replace); err != nil {
		record.Views = previousViews
		if _, rollbackErr := upsertWorkspaceDetails(record); rollbackErr != nil {
			return errors.Join(err, fmt.Errorf("roll back workspace view registration: %w", rollbackErr))
		}
		return err
	}
	fmt.Fprintf(stdout, "Workspace view added for %s\n", workspaceID)
	return nil
}

func runWorkspaceViewList(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("workspace view list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	jsonOutput := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace": true,
		"json":      false,
	})); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("usage: %s workspace view list [--workspace NAME] [--json]", programName())
	}
	workspaceID, record, err := resolveWorkspaceLikeStatus(strings.TrimSpace(*workspaceName))
	if err != nil {
		return err
	}
	report := buildWorkspaceHealthReport(workspaceID, record)
	if *jsonOutput {
		return writeJSON(stdout, report.Views)
	}
	for _, view := range report.Views {
		fmt.Fprintf(stdout, "%s  %s\n", view.RemotePath, view.Status)
	}
	return nil
}

func runWorkspaceViewRemove(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("workspace view remove", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{"workspace": true})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: %s workspace view remove LOCAL_DIR [--workspace NAME]", programName())
	}
	workspaceID, record, err := resolveWorkspaceLikeStatus(strings.TrimSpace(*workspaceName))
	if err != nil {
		return err
	}
	localInput := strings.TrimSpace(fs.Arg(0))
	if localInput == "" {
		return errors.New("workspace view local directory is required")
	}
	localDir, err := filepath.Abs(localInput)
	if err != nil {
		return err
	}
	view, found := workspaceViewByLocalDir(record.Views, localDir)
	if !found {
		return fmt.Errorf("workspace %s has no registered view at the requested local directory", workspaceID)
	}
	target, err := workspaceViewTarget(record.LocalDir, view.RemotePath)
	if err != nil {
		return err
	}
	if err := removeWorkspaceViewLink(localDir, target); err != nil {
		return err
	}
	filtered := make([]workspaceViewRecord, 0, len(record.Views)-1)
	for _, candidate := range record.Views {
		if filepath.Clean(candidate.LocalDir) != filepath.Clean(localDir) {
			filtered = append(filtered, candidate)
		}
	}
	record.Views = filtered
	if _, err := upsertWorkspaceDetails(record); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Workspace view removed for %s\n", workspaceID)
	return nil
}

func normalizeWorkspaceViewRemotePath(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("workspace view remote path is required")
	}
	value = strings.ReplaceAll(value, "\\", "/")
	if !strings.HasPrefix(value, "/") {
		value = "/" + value
	}
	cleaned := filepath.ToSlash(filepath.Clean(value))
	if cleaned == "." || cleaned == "" {
		return "/", nil
	}
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	return cleaned, nil
}

func workspaceViewTarget(canonicalRoot, remotePath string) (string, error) {
	canonicalRoot, err := filepath.Abs(strings.TrimSpace(canonicalRoot))
	if err != nil {
		return "", err
	}
	remotePath, err = normalizeWorkspaceViewRemotePath(remotePath)
	if err != nil {
		return "", err
	}
	canonicalRemoteRoot, err := normalizeWorkspaceViewRemotePath(readMountRemoteRoot(canonicalRoot))
	if err != nil {
		return "", err
	}
	if !workspaceViewRemotePathWithin(canonicalRemoteRoot, remotePath) {
		return "", fmt.Errorf("workspace view remote path %s is outside the canonical mirror scope %s", remotePath, canonicalRemoteRoot)
	}
	target := canonicalRoot
	if remotePath != canonicalRemoteRoot {
		rel := strings.TrimPrefix(remotePath, canonicalRemoteRoot)
		target = filepath.Join(canonicalRoot, filepath.FromSlash(strings.TrimPrefix(rel, "/")))
	}
	if !workspaceViewPathWithin(canonicalRoot, target) {
		return "", errors.New("workspace view target escapes canonical mirror")
	}
	return target, nil
}

func workspaceViewRemotePathWithin(root, candidate string) bool {
	root, _ = normalizeWorkspaceViewRemotePath(root)
	candidate, _ = normalizeWorkspaceViewRemotePath(candidate)
	return root == "/" || candidate == root || strings.HasPrefix(candidate, root+"/")
}

func workspaceViewPathWithin(root, candidate string) bool {
	if resolved, err := canonicalMountStartLockRoot(root); err == nil {
		root = resolved
	}
	if resolved, err := canonicalMountStartLockRoot(candidate); err == nil {
		candidate = resolved
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(candidate))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func installWorkspaceView(localDir, target string, replace bool) error {
	info, err := os.Lstat(localDir)
	if err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("refusing to replace non-symlink workspace view at %s", localDir)
		}
		matches, matchErr := workspaceViewLinkMatches(localDir, target)
		if matchErr != nil {
			return matchErr
		}
		if matches {
			return nil
		}
		if !replace {
			return fmt.Errorf("workspace view already exists at %s; pass --replace only after verifying the existing symlink", localDir)
		}
		if err := os.Remove(localDir); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := safefs.MkdirShared(filepath.Dir(localDir)); err != nil {
		return err
	}
	return os.Symlink(target, localDir)
}

func removeWorkspaceViewLink(localDir, target string) error {
	info, err := os.Lstat(localDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("refusing to remove non-symlink workspace view at %s", localDir)
	}
	matches, err := workspaceViewLinkMatches(localDir, target)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("refusing to remove workspace view at %s because its target changed", localDir)
	}
	return os.Remove(localDir)
}

func workspaceViewLinkMatches(localDir, target string) (bool, error) {
	linkTarget, err := os.Readlink(localDir)
	if err != nil {
		return false, err
	}
	if !filepath.IsAbs(linkTarget) {
		linkTarget = filepath.Join(filepath.Dir(localDir), linkTarget)
	}
	absTarget, err := filepath.Abs(linkTarget)
	if err != nil {
		return false, err
	}
	return filepath.Clean(absTarget) == filepath.Clean(target), nil
}

func upsertWorkspaceView(views []workspaceViewRecord, update workspaceViewRecord) []workspaceViewRecord {
	update.LocalDir = filepath.Clean(update.LocalDir)
	update.RemotePath, _ = normalizeWorkspaceViewRemotePath(update.RemotePath)
	for i := range views {
		if filepath.Clean(views[i].LocalDir) == update.LocalDir {
			if views[i].CreatedAt != "" {
				update.CreatedAt = views[i].CreatedAt
			}
			views[i] = update
			return views
		}
	}
	return append(views, update)
}

func workspaceViewByLocalDir(views []workspaceViewRecord, localDir string) (workspaceViewRecord, bool) {
	for _, view := range views {
		if filepath.Clean(view.LocalDir) == filepath.Clean(localDir) {
			return view, true
		}
	}
	return workspaceViewRecord{}, false
}

func runWorkspaceStatus(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("workspace status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workspaceName := fs.String("workspace", "", "workspace name or id")
	jsonOutput := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"workspace": true,
		"json":      false,
	})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: %s workspace status [--workspace NAME] [--json]", programName())
	}
	value := strings.TrimSpace(*workspaceName)
	if value == "" && fs.NArg() == 1 {
		value = strings.TrimSpace(fs.Arg(0))
	}
	workspaceID, record, err := resolveWorkspaceLikeStatus(value)
	if err != nil {
		return err
	}
	report := buildWorkspaceHealthReport(workspaceID, record)
	if *jsonOutput {
		return writeJSON(stdout, report)
	}
	printWorkspaceHealthReport(stdout, report)
	return nil
}

func buildWorkspaceHealthReport(workspaceID string, record workspaceRecord) workspaceHealthReport {
	report := workspaceHealthReport{
		WorkspaceID: strings.TrimSpace(workspaceID),
		Name:        strings.TrimSpace(record.Name),
		LocalDir:    strings.TrimSpace(record.LocalDir),
	}
	if report.LocalDir == "" {
		return report
	}
	state := readWritebackStateBestEffort(report.LocalDir)
	report.Status = strings.TrimSpace(state.Status)
	report.LastSuccessfulReconcileAt = strings.TrimSpace(state.LastSuccessfulReconcileAt)
	report.LastReconcileAt = strings.TrimSpace(state.LastReconcileAt)
	report.EventListener = cloneSyncStateEventListener(state.EventListener)
	if state.LastError != nil {
		report.LastError = strings.TrimSpace(firstNonBlank(state.LastError.Message, state.LastError.Code))
	}
	// Use the public sync state's not-ready set as the stuck-event baseline so
	// the count is non-zero even when the private cursor files are absent or
	// the first readable one lacks the field; then take the max with the
	// private cursor health (which also carries the backlog-draining flag).
	report.StuckEventCount = len(state.IncrementalReadNotReadySince)
	cursorStuckCount, backlogDraining := readLocalMountCursorHealth(report.LocalDir)
	if cursorStuckCount > report.StuckEventCount {
		report.StuckEventCount = cursorStuckCount
	}
	report.IncrementalBacklogDraining = backlogDraining
	report.OutboxPending = countJSONFiles(filepath.Join(report.LocalDir, ".relay", "outbox", "pending"))
	report.OutboxFailed = countJSONFiles(filepath.Join(report.LocalDir, ".relay", "outbox", "failed"))
	report.OutboxAcked = countJSONFiles(filepath.Join(report.LocalDir, ".relay", "outbox", "acked"))
	report.Views = buildWorkspaceViewHealth(record, state)
	return report
}

func buildWorkspaceViewHealth(record workspaceRecord, state syncStateFile) []workspaceViewHealth {
	if len(record.Views) == 0 {
		return nil
	}
	views := make([]workspaceViewHealth, 0, len(record.Views))
	for _, view := range record.Views {
		remotePath, err := normalizeWorkspaceViewRemotePath(view.RemotePath)
		if err != nil {
			remotePath = strings.TrimSpace(view.RemotePath)
		}
		report := workspaceViewHealth{
			RemotePath:                remotePath,
			LocalDir:                  strings.TrimSpace(view.LocalDir),
			Status:                    "missing",
			LastSuccessfulReconcileAt: strings.TrimSpace(state.LastSuccessfulReconcileAt),
			EventListener:             cloneSyncStateEventListener(state.EventListener),
		}
		target, targetErr := workspaceViewTarget(record.LocalDir, remotePath)
		if targetErr != nil {
			report.Status = "invalid"
			views = append(views, report)
			continue
		}
		info, statErr := os.Lstat(report.LocalDir)
		if statErr != nil {
			if !errors.Is(statErr, os.ErrNotExist) {
				report.Status = "unreadable"
			}
			views = append(views, report)
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 {
			report.Status = "not-a-symlink"
			views = append(views, report)
			continue
		}
		matches, matchErr := workspaceViewLinkMatches(report.LocalDir, target)
		if matchErr != nil || !matches {
			report.Status = "wrong-target"
			views = append(views, report)
			continue
		}
		if _, statErr := os.Stat(target); statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				report.Status = "target-missing"
			} else {
				report.Status = "unreadable"
			}
			views = append(views, report)
			continue
		}
		report.Status = canonicalViewStatus(state)
		views = append(views, report)
	}
	return views
}

func canonicalViewStatus(state syncStateFile) string {
	if state.Bootstrap != nil {
		if phase := strings.TrimSpace(state.Bootstrap.Phase); phase != "" {
			return phase
		}
		return "bootstrapping"
	}
	if strings.TrimSpace(state.Status) == "" {
		return "not-listening"
	}
	if listener := state.EventListener; listener != nil {
		if strings.EqualFold(listener.Mode, "websocket") && !strings.EqualFold(listener.Status, "listening") {
			return "not-listening"
		}
		if heartbeat, err := time.Parse(time.RFC3339Nano, listener.HeartbeatAt); err == nil && state.IntervalMs > 0 {
			if time.Now().UTC().After(heartbeat.Add(2 * time.Duration(state.IntervalMs) * time.Millisecond)) {
				return "stale"
			}
		}
	}
	return strings.TrimSpace(state.Status)
}

func cloneSyncStateEventListener(listener *syncStateEventListener) *syncStateEventListener {
	if listener == nil {
		return nil
	}
	clone := *listener
	return &clone
}

func readWritebackStateBestEffort(localDir string) syncStateFile {
	state, err := readWritebackState(localDir)
	if err == nil {
		return state
	}
	return syncStateFile{}
}

func readLocalMountCursorHealth(localDir string) (stuckCount int, backlogDraining bool) {
	for _, name := range []string{
		".relayfile-mount-state.json",
		filepath.Join(mountsync.DefaultMountStateDirName, "state.json"),
	} {
		payload, err := safefs.ReadUnder(localDir, name)
		if err != nil {
			continue
		}
		var state struct {
			IncrementalReadNotReadySince map[string]string `json:"incrementalReadNotReadySince"`
			IncrementalBacklogDraining   bool              `json:"incrementalBacklogDraining"`
		}
		if json.Unmarshal(payload, &state) != nil {
			continue
		}
		if count := len(state.IncrementalReadNotReadySince); count > stuckCount {
			stuckCount = count
		}
		backlogDraining = backlogDraining || state.IncrementalBacklogDraining
	}
	return stuckCount, backlogDraining
}

func countJSONFiles(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	count := 0
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			count++
		}
	}
	return count
}

func printWorkspaceHealthReport(stdout io.Writer, report workspaceHealthReport) {
	label := report.WorkspaceID
	if report.Name != "" && report.Name != report.WorkspaceID {
		label = fmt.Sprintf("%s (%s)", report.WorkspaceID, report.Name)
	}
	fmt.Fprintf(stdout, "workspace: %s\n", label)
	if report.LocalDir == "" {
		fmt.Fprintln(stdout, "local mirror: not configured")
		return
	}
	fmt.Fprintf(stdout, "local mirror: %s\n", report.LocalDir)
	fmt.Fprintf(stdout, "status: %s\n", defaultIfBlank(report.Status, "-"))
	fmt.Fprintf(stdout, "last successful reconcile: %s\n", defaultIfBlank(report.LastSuccessfulReconcileAt, "-"))
	fmt.Fprintf(stdout, "last reconcile: %s\n", defaultIfBlank(report.LastReconcileAt, "-"))
	fmt.Fprintf(stdout, "stuck events: %d\n", report.StuckEventCount)
	fmt.Fprintf(stdout, "outbox: pending=%d failed=%d acked=%d\n", report.OutboxPending, report.OutboxFailed, report.OutboxAcked)
	if report.EventListener != nil {
		fmt.Fprintf(stdout, "event listener: %s (%s)\n", report.EventListener.Status, report.EventListener.Mode)
	}
	for _, view := range report.Views {
		fmt.Fprintf(stdout, "view %s: %s\n", view.RemotePath, view.Status)
	}
	if report.LastError != "" {
		fmt.Fprintf(stdout, "last error: %s\n", report.LastError)
	}
	if report.IncrementalBacklogDraining {
		fmt.Fprintln(stdout, "incremental backlog: draining")
	}
}

func runWorkspaceDelete(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("workspace delete", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	yes := fs.Bool("yes", false, "skip confirmation prompt")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"yes": false,
	})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: %s workspace delete NAME [--yes]", programName())
	}

	name := strings.TrimSpace(fs.Arg(0))
	if name == "" {
		return errors.New("workspace name is required")
	}
	if !*yes {
		answer, err := promptLine(stdin, stdout, fmt.Sprintf("Delete workspace %q from local config? [y/N]: ", name))
		if err != nil {
			return err
		}
		answer = strings.ToLower(strings.TrimSpace(answer))
		if answer != "y" && answer != "yes" {
			fmt.Fprintln(stdout, "Aborted")
			return nil
		}
	}

	removed, err := removeWorkspace(name)
	if err != nil {
		return err
	}
	if !removed {
		return fmt.Errorf("workspace %q not found in %s", name, workspacesPath())
	}
	fmt.Fprintf(stdout, "Removed workspace %s from %s\n", name, workspacesPath())
	return nil
}

func runMount(args []string) error {
	fs := flag.NewFlagSet("mount", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	creds, _ := loadCredentials()
	server := fs.String("server", resolveServer("", credentials{}), "relayfile server URL")
	token := fs.String("token", strings.TrimSpace(os.Getenv("RELAYFILE_TOKEN")), "bearer token")
	credsFile := fs.String("creds-file", strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_CREDS_FILE")), "delegated relayfile credentials file")
	var remotePaths mountscope.StringListFlag
	fs.Var(&remotePaths, "remote-path", "remote root path (may be repeated)")
	pathsFile := fs.String("paths-file", strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_PATHS_FILE")), "file containing remote root paths, as a JSON array or newline-separated list")
	localLayout := fs.String("local-layout", envOrDefault("RELAYFILE_MOUNT_LOCAL_LAYOUT", mountscope.LayoutExact), "local directory layout: exact or scoped")
	eventProvider := fs.String("provider", strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_PROVIDER")), "event provider filter")
	stateFile := fs.String("state-file", strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_STATE_FILE")), "state file path")
	stateDir := fs.String("state-dir", envOrDefault("RELAYFILE_MOUNT_STATE_DIR", mountsync.DefaultMountStateDir()), "directory for private mount state")
	mountKind := fs.String("mount-kind", envOrDefault("RELAYFILE_MOUNT_KIND", mountsync.MountKindDaemon), "private state identity kind: daemon, flush, or initial-sync")
	localDirFlag := fs.String("local-dir", "", "local mirror directory")
	mode := fs.String("mode", envOrDefault("RELAYFILE_MOUNT_MODE", defaultMountMode), "mount mode: poll (recommended) or fuse")
	interval := fs.Duration("interval", durationEnv("RELAYFILE_MOUNT_INTERVAL", defaultMountInterval), "sync interval")
	intervalJitter := fs.Float64("interval-jitter", floatEnv("RELAYFILE_MOUNT_INTERVAL_JITTER", 0.2), "sync interval jitter ratio (0.0-1.0)")
	startupJitter := fs.Duration("startup-jitter", durationEnv("RELAYFILE_MOUNT_STARTUP_JITTER", defaultStartupJitter), "maximum random delay before the first sync cycle, so mounts started together (scheduled sandboxes, scoped siblings) do not bootstrap in lockstep (0 disables)")
	timeout := fs.Duration("timeout", durationEnv("RELAYFILE_MOUNT_TIMEOUT", defaultMountTimeout), "per-sync timeout")
	bootstrapTimeout := fs.Duration("bootstrap-timeout", durationEnv("RELAYFILE_BOOTSTRAP_TIMEOUT", 0), "hard cap for the one-time/full-tree bootstrap pull (0 = unbounded while making progress)")
	bootstrapMaxFiles := fs.Int("bootstrap-max-files-per-cycle", intEnv("RELAYFILE_BOOTSTRAP_MAX_FILES_PER_CYCLE", 2000), "maximum files materialized per resumable tree-bootstrap cycle (-1 = legacy unbounded tree behavior)")
	fullPullMinIntervalArg := fs.String("full-pull-min-interval", durationEnv("RELAYFILE_MOUNT_FULL_PULL_MIN_INTERVAL", 24*time.Hour).String(), "minimum wall-clock interval between completed periodic full-tree audits (-1 disables the time guard)")
	cursorTimeout := fs.Duration("cursor-timeout", durationEnv("RELAYFILE_CURSOR_TIMEOUT", 60*time.Second), "independent timeout for events-cursor resolution")
	fullReconcile := fs.Bool("full-reconcile", boolEnv("RELAYFILE_FORCE_FULL_RECONCILE", false), "force one full reconcile regardless of bootstrap-complete state (escape hatch)")
	websocketEnabled := fs.Bool("websocket", boolEnv("RELAYFILE_MOUNT_WEBSOCKET", true), "enable websocket event streaming when available")
	lowMemory := fs.Bool("low-memory", boolEnv("RELAYFILE_MOUNT_LOW_MEMORY", false), "reduce mount memory use by omitting per-file public state and deferring content reads")
	pprofAddr := fs.String("pprof-addr", strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_PPROF_ADDR")), "optional pprof listen address, e.g. 127.0.0.1:6060")
	memlogInterval := fs.Duration("memlog-interval", durationEnv("RELAYFILE_MOUNT_MEMLOG_INTERVAL", 0), "optional interval for logging runtime memory stats")
	background := fs.Bool("background", false, "detach and keep syncing in the background")
	pidFileFlag := fs.String("pid-file", "", "pid file path for background mode")
	logFileFlag := fs.String("log-file", "", "log file path for background mode")
	daemonized := fs.Bool("daemonized", false, "internal flag used by relayfile mount --background")
	once := fs.Bool("once", false, "run one sync cycle and exit")
	resetAfterClobber := fs.Bool("reset-after-clobber", boolEnv("RELAYFILE_RESET_AFTER_CLOBBER", false), "acknowledge a mount-root clobber and authorize daemon to recreate the directory")
	rehome := fs.Bool("rehome", false, "allow re-homing an already-registered workspace mirror to a different LOCAL_DIR")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"server":                        true,
		"token":                         true,
		"creds-file":                    true,
		"remote-path":                   true,
		"paths-file":                    true,
		"local-layout":                  true,
		"provider":                      true,
		"state-file":                    true,
		"state-dir":                     true,
		"mount-kind":                    true,
		"mode":                          true,
		"interval":                      true,
		"interval-jitter":               true,
		"timeout":                       true,
		"bootstrap-timeout":             true,
		"bootstrap-max-files-per-cycle": true,
		"full-pull-min-interval":        true,
		"cursor-timeout":                true,
		"full-reconcile":                false,
		"websocket":                     false,
		"low-memory":                    false,
		"pprof-addr":                    true,
		"memlog-interval":               true,
		"background":                    false,
		"pid-file":                      true,
		"log-file":                      true,
		"daemonized":                    false,
		"once":                          false,
		"reset-after-clobber":           false,
		"rehome":                        false,
		"local-dir":                     true,
	})); err != nil {
		// `--help` / `-h` come back from flag.ContinueOnError as
		// flag.ErrHelp. Per contract A13 §3.6, surface the synced-mirror
		// limitations alongside the flag list so users know what the
		// default mode does and does not provide.
		if errors.Is(err, flag.ErrHelp) {
			printMountHelp(os.Stdout)
			return nil
		}
		return err
	}
	mountCorrelationID := os.Getenv("RELAYFILE_MOUNT_CORRELATION_ID")
	if err := mountsync.ValidateMountCorrelationID(mountCorrelationID); err != nil {
		return fmt.Errorf("invalid mount request correlation: %w", err)
	}
	fullPullMinInterval, fullPullIntervalErr := parseDurationWithNegativeOne(*fullPullMinIntervalArg)
	if fullPullIntervalErr != nil {
		return fmt.Errorf("invalid --full-pull-min-interval: %w", fullPullIntervalErr)
	}
	if fs.NArg() > 2 {
		return fmt.Errorf("usage: %s mount [WORKSPACE] [LOCAL_DIR]", programName())
	}
	localLayoutProvided := false
	stateFileProvided := false
	stateDirProvided := false
	mountKindProvided := false
	serverProvided := false
	fs.Visit(func(parsed *flag.Flag) {
		switch parsed.Name {
		case "server":
			serverProvided = true
		case "local-layout":
			localLayoutProvided = true
		case "state-file":
			stateFileProvided = true
		case "state-dir":
			stateDirProvided = true
		case "mount-kind":
			mountKindProvided = true
		}
	})
	fileRemotePaths, pathsErr := mountscope.ReadPathsFile(*pathsFile)
	if pathsErr != nil {
		return fmt.Errorf("read paths-file: %w", pathsErr)
	}
	if err := validateExplicitPathsFileAllowlist(*pathsFile, fileRemotePaths, remotePaths.Values()); err != nil {
		return err
	}
	allRemotePaths := append(remotePaths.Values(), fileRemotePaths...)

	workspaceID := ""
	localDir := ""
	localDirExplicit := false
	tokenValue := strings.TrimSpace(*token)
	canonicalWorkspaceID := ""
	requestedWorkspace := ""
	delegatedCredsPath := resolveDelegatedCredentialsPath(*credsFile)
	_, delegatedCredsExplicit := explicitDelegatedCredentialsPath(*credsFile)
	usesDelegatedWorkspace := false
	initialCredExpiresAt := ""
	if fs.NArg() > 0 {
		requestedWorkspace = strings.TrimSpace(fs.Arg(0))
	}
	if tokenValue == "" {
		bundle, path, berr := loadDelegatedCredentialsForRequest(*credsFile, requestedWorkspace, defaultJoinScopes)
		if berr != nil {
			if delegatedCredsExplicit {
				return fmt.Errorf("resolve delegated relayfile credentials: %w", berr)
			}
			tokenValue = strings.TrimSpace(creds.Token)
			if tokenValue == "" {
				return fmt.Errorf("resolve delegated relayfile credentials: %w", berr)
			}
			if !serverProvided {
				*server = resolveServer("", creds)
			}
			delegatedCredsPath = ""
		} else {
			delegatedCredsPath = path
			bundle, berr = refreshDelegatedCredentials(path, bundle, false)
			if berr != nil {
				if delegatedCredsExplicit {
					return fmt.Errorf("refresh delegated relayfile credentials: %w", berr)
				}
				tokenValue = strings.TrimSpace(creds.Token)
				if tokenValue == "" {
					return fmt.Errorf("refresh delegated relayfile credentials: %w", berr)
				}
				if !serverProvided {
					*server = resolveServer("", creds)
				}
				delegatedCredsPath = ""
			} else {
				canonicalWorkspaceID = bundle.Workspace()
				if requestedWorkspace != "" && !workspaceRequestMatchesDelegatedCredentials(requestedWorkspace, canonicalWorkspaceID) {
					return fmt.Errorf(
						"relayfile mount without --token uses delegated relayfile workspace %s; pass --token for explicit workspace %q or re-bootstrap delegated credentials for that workspace",
						canonicalWorkspaceID,
						requestedWorkspace,
					)
				}
				tokenValue = bundle.BearerToken()
				initialCredExpiresAt = bundle.BearerExpiresAt()
				*server = strings.TrimRight(bundle.ServerURL(), "/")
				usesDelegatedWorkspace = true
			}
		}
	}
	var err error
	switch fs.NArg() {
	case 0:
		if canonicalWorkspaceID != "" {
			workspaceID = canonicalWorkspaceID
		} else {
			workspaceID, err = resolveWorkspaceIDWithToken("", tokenValue)
		}
		localDir = strings.TrimSpace(*localDirFlag)
		localDirExplicit = localDir != ""
	case 1:
		if canonicalWorkspaceID != "" {
			workspaceID = canonicalWorkspaceID
		} else {
			workspaceID, err = resolveWorkspaceIDWithToken(fs.Arg(0), tokenValue)
		}
		localDir = strings.TrimSpace(*localDirFlag)
		localDirExplicit = localDir != ""
	case 2:
		if strings.TrimSpace(*localDirFlag) != "" {
			return errors.New("local directory specified twice")
		}
		if canonicalWorkspaceID != "" {
			workspaceID = canonicalWorkspaceID
		} else {
			workspaceID, err = resolveWorkspaceIDWithToken(fs.Arg(0), tokenValue)
		}
		localDir = fs.Arg(1)
		localDirExplicit = true
	}
	if err != nil {
		return err
	}
	recordedLocalDir := ""
	recordedRemotePaths := []string(nil)
	recordedLocalLayout := ""
	previousRecord := workspaceRecord{}
	applyRecoveredRecord := func(record workspaceRecord) {
		previousRecord = record
		recordedLocalDir = strings.TrimSpace(record.LocalDir)
		recordedRemotePaths = append(recordedRemotePaths[:0], record.RemotePaths...)
		recordedLocalLayout = strings.TrimSpace(record.LocalLayout)
	}
	if record, ok := workspaceRecordByID(workspaceID); ok {
		applyRecoveredRecord(record)
	} else if record, ok := workspaceRecordByName(workspaceID); ok && strings.TrimSpace(record.ID) == "" {
		applyRecoveredRecord(record)
	}
	if recordedLocalDir == "" && usesDelegatedWorkspace && requestedWorkspace != "" && workspaceRequestMatchesDelegatedCredentials(requestedWorkspace, canonicalWorkspaceID) {
		if record, ok := workspaceRecordByName(requestedWorkspace); ok {
			applyRecoveredRecord(record)
		}
	}
	// Refuse multi-root allowlists before taking the mount-start lock so a
	// running mount on the same root cannot mask this refusal.
	effectiveRemotePaths := resolveCLIMountRemotePaths(
		allRemotePaths,
		recordedRemotePaths,
		os.Getenv("RELAYFILE_REMOTE_PATH"),
	)
	if err := mountscope.ValidateSingleRemotePath(effectiveRemotePaths); err != nil {
		return err
	}
	if localDir == "" {
		localDir = recordedLocalDir
	}
	if localDir == "" {
		return fmt.Errorf(
			"workspace %s has no recorded local mirror directory; pass LOCAL_DIR or --local-dir to choose one",
			workspaceID,
		)
	}
	absLocalDir, err := filepath.Abs(localDir)
	if err != nil {
		return err
	}
	if !*daemonized {
		releaseMountStartLock, lockErr := acquireMountStartLock(absLocalDir)
		if lockErr != nil {
			return lockErr
		}
		defer releaseMountStartLock()
	}
	absRecorded := ""
	sameRecordedRoot := true
	if recordedLocalDir != "" {
		absRecorded, err = filepath.Abs(recordedLocalDir)
		if err != nil {
			absRecorded = recordedLocalDir
		}
		sameRecordedRoot, err = sameFilesystemPath(absRecorded, absLocalDir)
		if err != nil {
			return fmt.Errorf("compare recorded mount root: %w", err)
		}
	}
	if !stateFileProvided &&
		!stateDirProvided &&
		sameRecordedRoot &&
		strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_STATE_FILE")) == "" &&
		strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_STATE_DIR")) == "" &&
		strings.TrimSpace(previousRecord.MountStateFile) != "" {
		*stateFile = previousRecord.MountStateFile
	}
	if !stateDirProvided && strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_STATE_DIR")) == "" && strings.TrimSpace(previousRecord.MountStateDir) != "" {
		*stateDir = previousRecord.MountStateDir
	}
	if !mountKindProvided && strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_KIND")) == "" && strings.TrimSpace(previousRecord.MountKind) != "" {
		*mountKind = previousRecord.MountKind
	}
	resolvedLocalLayout, err := resolveCLIRequestedLocalLayout(
		*localLayout,
		os.Getenv("RELAYFILE_MOUNT_LOCAL_LAYOUT"),
		recordedLocalLayout,
		localLayoutProvided,
	)
	if err != nil {
		return err
	}
	if err := validateMountLayoutTransition(previousRecord, absLocalDir, resolvedLocalLayout); err != nil {
		return err
	}
	if err := validateMountScopeTransition(previousRecord, absLocalDir, resolvedLocalLayout, effectiveRemotePaths); err != nil {
		return err
	}
	mountScopes, err := mountscope.Plan(
		absLocalDir,
		resolvedLocalLayout,
		effectiveRemotePaths,
		"/",
		*stateFile,
	)
	if err != nil {
		return fmt.Errorf("resolve mount scopes: %w", err)
	}
	if err := mountscope.ValidateEventProvider(effectiveRemotePaths, *eventProvider); err != nil {
		return err
	}
	if err := validateMountStatePaths(
		workspaceID,
		mountScopes,
		strings.TrimSpace(*stateFile),
		strings.TrimSpace(*stateDir),
		strings.TrimSpace(*mountKind),
	); err != nil {
		return err
	}
	if localDirExplicit && recordedLocalDir != "" {
		if !sameRecordedRoot && !*rehome {
			return fmt.Errorf(
				"workspace %s is already mirrored at %s; refusing to silently re-home it to %s.\n"+
					"Pass --rehome to move the mirror there, or omit LOCAL_DIR to use the registered directory",
				workspaceID, absRecorded, absLocalDir,
			)
		}
		if !sameRecordedRoot && *rehome {
			if len(previousRecord.Views) > 0 {
				return fmt.Errorf(
					"workspace %s has %d registered view(s); remove them before re-homing the canonical mirror",
					workspaceID, len(previousRecord.Views),
				)
			}
			pid, verified := verifyDaemonProcess(recordedLocalDir, workspaceID)
			if pid != 0 && verified {
				return fmt.Errorf(
					"workspace %s has a running mount at %s (pid %d); stop it before re-homing to %s",
					workspaceID, absRecorded, pid, absLocalDir,
				)
			}
			if pid != 0 && !verified {
				return fmt.Errorf(
					"workspace %s has unverified mount state at %s (pid %d); "+
						"stop the existing mount or remove %s after confirming it is stale before re-homing to %s",
					workspaceID, absRecorded, pid, mountPIDFile(recordedLocalDir), absLocalDir,
				)
			}
		}
	}
	if err := validateMountResetMode(absLocalDir, resolvedLocalLayout, *resetAfterClobber); err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(*mode), "fuse") || boolEnv("RELAYFILE_MOUNT_FUSE", false) {
		return errors.New("fuse mode is not available in this build; rerun with --mode=poll")
	}
	pidFile := strings.TrimSpace(*pidFileFlag)
	if pidFile == "" {
		pidFile = mountPIDFile(absLocalDir)
	}
	logFile := strings.TrimSpace(*logFileFlag)
	if logFile == "" {
		logFile = mountLogFile(absLocalDir)
	}
	backgroundParent := *background && !*daemonized
	if !backgroundParent {
		lease, err := mountlease.Acquire(strings.TrimRight(strings.TrimSpace(*server), "/"), workspaceID, absLocalDir)
		if err != nil {
			return fmt.Errorf("acquire workspace mount lease: %w", err)
		}
		defer lease.Release()
	}
	// Preserve the background parent's process-scan and stale-PID cleanup
	// contract before it spawns. The parent still makes no topology or mirror
	// mutations; the daemonized child acquires the lifetime lease before those.
	if shouldRefuseCompetingMount(*daemonized) {
		running, stalePID, derr := runningMountDaemons(absLocalDir, workspaceID, workspaceNameForStart(workspaceID))
		if derr != nil {
			return fmt.Errorf("check for existing mount daemon: %w", derr)
		}
		if stalePID != 0 {
			if rerr := os.Remove(mountPIDFile(absLocalDir)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return fmt.Errorf("failed to clear stale background mount state for %s: %w", workspaceID, rerr)
			}
		}
		if len(running) > 0 {
			return fmt.Errorf(
				"workspace %s already has a running mount for %s (%s); stop it before starting another",
				workspaceID,
				absLocalDir,
				formatDaemonPIDs(running),
			)
		}
	}
	if backgroundParent {
		resolvedRemotePaths := make([]string, 0, len(mountScopes))
		for _, scope := range mountScopes {
			resolvedRemotePaths = append(resolvedRemotePaths, scope.RemotePath)
		}
		return spawnBackgroundMountProcessFn(args, resolvedRemotePaths, absLocalDir, pidFile, logFile, resolvedLocalLayout)
	}
	// Exact mounts retain the acknowledged reset path. Scoped mounts first
	// inspect every root without authorizing mutation: a reset that recovers
	// only the catalog root would report success while child roots remain
	// clobbered.
	if err := preflightMountRootInvariant(absLocalDir, *resetAfterClobber && resolvedLocalLayout == mountscope.LayoutExact); err != nil {
		return err
	}
	if resolvedLocalLayout == mountscope.LayoutScoped {
		for _, scope := range mountScopes {
			if scope.LocalDir == absLocalDir {
				continue
			}
			if err := preflightScopedMountRootInvariant(absLocalDir, scope.LocalDir); err != nil {
				return fmt.Errorf("preflight scoped local dir for %s: %w", scope.RemotePath, err)
			}
		}
	}
	if !*daemonized {
		if err := reportMountContentPolicy(os.Stdout, absLocalDir, mountScopes); err != nil {
			return err
		}
	}
	// Validate and remove only provably generated catalog artifacts before
	// persisting scoped topology. An unsafe artifact refusal must leave both
	// the filesystem and the prior workspace record unchanged.
	if resolvedLocalLayout == mountscope.LayoutScoped {
		if err := prepareScopedCatalogRoot(absLocalDir); err != nil {
			return err
		}
	}
	// Persist the resolved topology before creating any mirror directory. A
	// current writer must never leave scoped child roots behind a blank
	// LocalLayout if a later initialization step fails.
	if _, err := upsertWorkspace(workspaceID); err != nil {
		return err
	}
	record, _ := workspaceRecordByID(workspaceID)
	record.ID = workspaceID
	if record.Name == "" {
		record.Name = workspaceID
	}
	if localDirExplicit || strings.TrimSpace(record.LocalDir) == "" {
		record.LocalDir = absLocalDir
	}
	record.Server = strings.TrimRight(strings.TrimSpace(*server), "/")
	if record.AgentName == "" {
		record.AgentName = "relayfile-cli"
	}
	if len(record.Scopes) == 0 {
		record.Scopes = append([]string(nil), defaultJoinScopes...)
	}
	record.RemotePaths = make([]string, 0, len(mountScopes))
	for _, scope := range mountScopes {
		record.RemotePaths = append(record.RemotePaths, scope.RemotePath)
	}
	record.LocalLayout = resolvedLocalLayout
	record.MountStateFile = absolutePathIfSet(*stateFile)
	record.MountStateDir = absolutePathIfSet(*stateDir)
	record.MountKind = mountsync.NormalizeMountKind(*mountKind)
	record.mountStateSet = true
	if _, err := upsertWorkspaceDetails(record); err != nil {
		return err
	}
	if err := ensureMirrorLayoutForTopology(absLocalDir, resolvedLocalLayout); err != nil {
		return err
	}
	for _, scope := range mountScopes {
		if scope.LocalDir == absLocalDir {
			continue
		}
		if err := ensureMountRuntimeLayout(scope.LocalDir); err != nil {
			return fmt.Errorf("prepare scoped local dir for %s: %w", scope.RemotePath, err)
		}
	}

	if *interval <= 0 {
		*interval = defaultMountInterval
	}
	*interval = enforcePollIntervalFloor(*interval)
	if *timeout <= 0 {
		*timeout = defaultMountTimeout
	}
	*intervalJitter = clampJitterRatio(*intervalJitter)
	*startupJitter = clampStartupJitter(*startupJitter)

	registerPID := shouldRegisterMountPID(*daemonized, *once)
	if *daemonized {
		if err := rotateLogFile(logFile); err != nil {
			return err
		}
	}
	if registerPID {
		if err := writeDaemonPIDState(pidFile, daemonPIDState{
			PID:         os.Getpid(),
			Registered:  true,
			WorkspaceID: workspaceID,
			LocalDir:    absLocalDir,
			LogFile:     logFile,
			StartedAt:   time.Now().UTC().Format(time.RFC3339),
			Executable:  resolvedSelfExecutable(),
			CheckpointConfig: &checkpointMountConfig{
				Version:                   1,
				Server:                    strings.TrimRight(strings.TrimSpace(*server), "/"),
				CredentialsFile:           absolutePathIfSet(delegatedCredsPath),
				WorkspaceID:               workspaceID,
				LocalRoot:                 absLocalDir,
				RemotePaths:               append([]string(nil), record.RemotePaths...),
				LocalLayout:               resolvedLocalLayout,
				EventProvider:             strings.TrimSpace(*eventProvider),
				StateFile:                 absolutePathIfSet(*stateFile),
				StateDir:                  absolutePathIfSet(*stateDir),
				MountKind:                 mountsync.NormalizeMountKind(*mountKind),
				Mode:                      defaultMountMode,
				Interval:                  interval.String(),
				IntervalJitter:            *intervalJitter,
				Timeout:                   timeout.String(),
				BootstrapTimeout:          bootstrapTimeout.String(),
				BootstrapMaxFilesPerCycle: *bootstrapMaxFiles,
				FullPullMinInterval:       fullPullMinInterval.String(),
				CursorTimeout:             cursorTimeout.String(),
				ForceFullReconcile:        *fullReconcile,
				WebsocketEnabled:          *websocketEnabled,
				LowMemory:                 *lowMemory,
				PprofAddr:                 strings.TrimSpace(*pprofAddr),
				MemlogInterval:            memlogInterval.String(),
			},
		}); err != nil {
			return err
		}
		defer os.Remove(pidFile)
	}

	rootCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if _, err := mountsync.StartDiagnostics(rootCtx, strings.TrimSpace(*pprofAddr), *memlogInterval, log.Default()); err != nil {
		return fmt.Errorf("start diagnostics: %w", err)
	}
	loopDelegatedCredsPath := ""
	if usesDelegatedWorkspace {
		loopDelegatedCredsPath = delegatedCredsPath
	}
	serverURL := strings.TrimRight(strings.TrimSpace(*server), "/")
	var sharedAuthMu sync.Mutex
	return runCLIMountScopes(rootCtx, mountScopes, func(scopeCtx context.Context, scope mountscope.Scope) error {
		// No whole-request Timeout (see dead-letter syncer above): the
		// bootstrap full-pull streams large bodies well past *timeout, and
		// net/http's http.Client.Timeout would abort it mid-stream regardless
		// of context. Per-cycle/bootstrap/cursor contexts own cancellation.
		client, clientErr := mountsync.NewHTTPClientWithMountCorrelationID(serverURL, tokenValue, &http.Client{
			Transport: newWritebackFailureTransport(scope.LocalDir, log.Default(), mountsync.NewSyncTransport()),
		}, mountCorrelationID)
		if clientErr != nil {
			return fmt.Errorf("configure mount request correlation: %w", clientErr)
		}
		// --once immediately performs a force-poll reconciliation and then exits,
		// so it must not spend that command's deadline dialing realtime. Daemon
		// mounts retain the requested realtime mode.
		realtimeEnabled := *websocketEnabled && !*once
		syncer, err := mountsync.NewSyncer(client, mountsync.SyncerOptions{
			WorkspaceID: workspaceID,
			RemoteRoot:  scope.RemotePath,
			// Without this the syncer's interval is the zero value, so its
			// public state advertises intervalMs: 0 and every consumer's
			// staleness check early-returns "fresh" forever. relayfile#412.
			Interval:                  *interval,
			EventProvider:             strings.TrimSpace(*eventProvider),
			ScopedChild:               resolvedLocalLayout == mountscope.LayoutScoped,
			LocalRoot:                 scope.LocalDir,
			StateFile:                 strings.TrimSpace(*stateFile),
			StateDir:                  strings.TrimSpace(*stateDir),
			MountKind:                 strings.TrimSpace(*mountKind),
			ValidateState:             true,
			WebSocket:                 boolPtr(realtimeEnabled),
			LowMemory:                 boolPtr(*lowMemory),
			RootCtx:                   scopeCtx,
			Logger:                    log.Default(),
			BootstrapTimeout:          *bootstrapTimeout,
			BootstrapMaxFilesPerCycle: *bootstrapMaxFiles,
			FullPullMinInterval:       fullPullMinInterval,
			CursorTimeout:             *cursorTimeout,
			ForceFullReconcile:        boolPtr(*fullReconcile),
		})
		if err != nil {
			return fmt.Errorf("failed to initialize mount syncer for %s: %w", scope.RemotePath, err)
		}
		if initialCredExpiresAt != "" {
			syncer.SetCredentialExpiry(initialCredExpiresAt)
		}
		return runMountLoopWithAuthLock(
			scopeCtx,
			syncer,
			scope.LocalDir,
			workspaceID,
			serverURL,
			loopDelegatedCredsPath,
			*timeout,
			*interval,
			*intervalJitter,
			*startupJitter,
			*websocketEnabled,
			*once,
			*daemonized,
			pidFile,
			logFile,
			&sharedAuthMu,
		)
	})
}

// Scoped runtime state is implemented below this CLI boundary, but its
// operator surfaces are not yet complete. Refuse every route that can select
// scoped layout (flag, environment, or recorded catalog inheritance) until
// status/list/retry can see every scoped child state location.
func resolveCLIRequestedLocalLayout(flagValue, envValue, recordedValue string, flagProvided bool) (string, error) {
	resolved := flagValue
	if !flagProvided {
		if strings.TrimSpace(envValue) != "" {
			resolved = envValue
		} else if strings.TrimSpace(recordedValue) != "" {
			resolved = recordedValue
		}
	}
	resolved, err := mountscope.ResolveLayout(resolved)
	if err != nil {
		return "", fmt.Errorf("resolve local layout: %w", err)
	}
	if resolved == mountscope.LayoutScoped {
		return "", fmt.Errorf("--local-layout=%s is temporarily unavailable until scoped operator surfaces are ready; use --local-layout=%s", mountscope.LayoutScoped, mountscope.LayoutExact)
	}
	return resolved, nil
}

type cliMountScopeRunner func(context.Context, mountscope.Scope) error

func validateMountStatePaths(workspaceID string, scopes []mountscope.Scope, stateFile, stateDir, mountKind string) error {
	for _, scope := range scopes {
		if _, err := mountsync.ResolveMountStatePath(mountsync.MountStatePathOptions{
			WorkspaceID:     workspaceID,
			RemoteRoot:      scope.RemotePath,
			LocalRoot:       scope.LocalDir,
			StateFile:       stateFile,
			StateDir:        stateDir,
			MountKind:       mountKind,
			ValidateOutside: true,
		}); err != nil {
			return fmt.Errorf("validate private mount state for %s before updating workspace topology: %w", scope.RemotePath, err)
		}
	}
	return nil
}

func reportMountContentPolicy(w io.Writer, localRoot string, scopes []mountscope.Scope) error {
	excluded := map[string]struct{}{}
	sensitive := map[string]struct{}{}
	for _, scope := range scopes {
		report, err := mountscope.InspectLocalContentPolicy(scope.LocalDir)
		if err != nil {
			return fmt.Errorf("inspect local mount content policy for %s: %w", scope.LocalDir, err)
		}
		relativeRoot, err := filepath.Rel(localRoot, scope.LocalDir)
		if err != nil {
			return fmt.Errorf("describe local mount scope %s: %w", scope.LocalDir, err)
		}
		joinDisplay := func(name string) string {
			if relativeRoot == "." {
				return filepath.ToSlash(name)
			}
			return filepath.ToSlash(filepath.Join(relativeRoot, name))
		}
		for _, name := range report.ExcludedInfrastructure {
			excluded[joinDisplay(name)] = struct{}{}
		}
		for _, name := range report.SensitiveUserContent {
			sensitive[joinDisplay(name)] = struct{}{}
		}
	}
	excludedPaths := sortedStringSet(excluded)
	sensitivePaths := sortedStringSet(sensitive)
	if len(excludedPaths) > 0 {
		fmt.Fprintf(w, "Excluded incidental infrastructure (not synced): %s\n", strings.Join(excludedPaths, ", "))
	}
	if len(sensitivePaths) > 0 {
		fmt.Fprintf(
			w,
			"Warning: convention-sensitive user content will sync: %s. Review or move it before continuing if that is not intended.\n",
			strings.Join(sensitivePaths, ", "),
		)
	}
	return nil
}

func sortedStringSet(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func runCLIMountScopes(rootCtx context.Context, scopes []mountscope.Scope, run cliMountScopeRunner) error {
	if len(scopes) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(rootCtx)
	defer cancel()

	errCh := make(chan error, len(scopes))
	var wg sync.WaitGroup
	for _, scope := range scopes {
		scope := scope
		wg.Add(1)
		go func() {
			defer wg.Done()
			errCh <- run(ctx, scope)
		}()
	}
	go func() {
		wg.Wait()
		close(errCh)
	}()

	var firstErr error
	for err := range errCh {
		if err != nil && firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	return firstErr
}

func shouldRegisterMountPID(daemonized, once bool) bool {
	return daemonized || !once
}

// mountStartBanner formats the user-facing line printed when the mount loop
// starts. Per contract A13 / §3.1, the banner identifies the default mode
// as a "synced mirror" so users do not assume kernel-level FUSE semantics.
func mountStartBanner(localDir string, interval time.Duration, intervalJitter float64) string {
	return fmt.Sprintf(
		"Synced mirror started at %s. Sync interval %s ±%.0f%%. Type 'relayfile status' for live state.",
		localDir,
		interval.Round(time.Second).String(),
		intervalJitter*100,
	)
}

// printMountHelp surfaces the contract §3.6 list of synced-mirror
// limitations alongside `relayfile mount`'s flag summary so that
// `relayfile mount --help` is self-describing per A13.
func printMountHelp(w io.Writer) {
	fmt.Fprintf(w, `Usage: %[1]s mount [WORKSPACE] [LOCAL_DIR]

Mirror a remote workspace to a local directory. The default mode is a
synced mirror (--mode=poll): ordinary files on disk that a daemon polls
the cloud for every 30 s and writes back through. FUSE is opt-in via
--mode=fuse.

Synced-mirror limitations (§3.6 of the productized cloud-mount contract):
  - File handles are not stable across syncs; an editor that holds a
    file open during a remote update will see content change underneath
    it on the next reconcile.
  - mtime reflects the local write time, not the source-of-truth event
    time. Use .relay/state.json for ordering.
  - Directory listings can briefly omit a newly created remote file
    until the next reconcile (default 30 s) or a websocket event.
  - inotify/fsevents watchers downstream of the mirror will see
    synthetic create events on every reconcile of new content; debounce
    >= 1 s if a downstream tool requires single-shot events.

Common flags:
  --workspace NAME     workspace name or id (defaults to the active workspace)
  --local-dir DIR      local mirror directory (defaults to the recorded mirror)
  --remote-path PATH   remote subtree to mount (one path; multiple paths need
                       the scoped layout, which is temporarily unavailable)
  --paths-file FILE    remote subtree as a JSON array or newline-separated list
  --local-layout exact
                       the only supported layout; scoped layout is temporarily
                       unavailable until operator surfaces can enumerate every
                       child runtime directory
  --mode poll|fuse     poll (synced mirror, default) or fuse
  --interval 30s       sync interval (default 30s)
  --background         detach and keep syncing in the background
  --once               run one sync cycle and exit (used by setup/CI)
  --timeout 5m         per-sync timeout
  --bootstrap-timeout 0s
                       hard cap for initial/full-tree bootstrap (0 = progress-based)
  --bootstrap-max-files-per-cycle 2000
                       yield a resumable tree bootstrap after this many files
  --full-pull-min-interval 24h
                       minimum interval between periodic full-tree audits
  --cursor-timeout 60s timeout for events-cursor resolution
  --full-reconcile     force one full reconcile regardless of bootstrap state
  --state-dir DIR      private mount state directory (default $HOME/.relayfile-mount-state)
  --state-file FILE    exact private state file override; wins over --state-dir
  --rehome             allow moving an already-registered mirror to a new LOCAL_DIR
  --no-websocket       disable websocket event streaming
  --low-memory         skip detailed per-file public state and defer content reads
  --pprof-addr ADDR    expose pprof diagnostics, e.g. 127.0.0.1:6060
  --memlog-interval 1m log runtime memory stats periodically

See '%[1]s help' for the full command list and
docs/guides/vfs-cloud-setup.md#known-limitations for details.
`, programName())
}

type workspaceCommandClient struct {
	workspaceID         string
	record              workspaceRecord
	client              *apiClient
	scopes              []string
	directToken         bool
	credsFile           string
	coveringCredentials *coveringCredentialBinding
	// retryBusy opts one-shot GETs (read, tree, status) into a bounded retry
	// on 429/503. Polling commands leave it off because politePoll already
	// owns their backoff.
	retryBusy bool
	// retryNotices receives the one-line notice printed before each retry.
	retryNotices io.Writer
}

const (
	oneShotBusyRetryMaxAttempts = 4
	oneShotBusyRetryBaseDelay   = 500 * time.Millisecond
	// oneShotBusyRetryMaxDelay clamps a server-advertised Retry-After so a
	// one-shot command never sleeps longer than this between attempts.
	oneShotBusyRetryMaxDelay = 30 * time.Second
)

var (
	oneShotBusyRetrySleep = func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
)

func isBusyAPIError(err error) bool {
	var apiErr *apiError
	return errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode == http.StatusServiceUnavailable)
}

// oneShotBusyRetryDelay honors Retry-After when present (exponential backoff
// otherwise), adds up to 25% jitter so concurrent callers do not re-collide,
// and clamps the result to oneShotBusyRetryMaxDelay.
func oneShotBusyRetryDelay(attempt int, retryAfter time.Duration) time.Duration {
	delay := retryAfter
	if delay <= 0 {
		delay = oneShotBusyRetryBaseDelay << (attempt - 1)
	}
	if delay > oneShotBusyRetryMaxDelay {
		delay = oneShotBusyRetryMaxDelay
	}
	delay += jitter.UpTo(delay / 4)
	if delay > oneShotBusyRetryMaxDelay {
		delay = oneShotBusyRetryMaxDelay
	}
	return delay
}

// withBusyRetry runs an idempotent request, retrying 429/503 responses a
// bounded number of times. Only GET helpers call it; writes are never retried.
func (c *workspaceCommandClient) withBusyRetry(ctx context.Context, request func() error) error {
	for attempt := 1; ; attempt++ {
		err := request()
		if err == nil || !c.retryBusy || attempt >= oneShotBusyRetryMaxAttempts || !isBusyAPIError(err) {
			return err
		}
		delay := oneShotBusyRetryDelay(attempt, retryAfterFromErr(err))
		if c.retryNotices != nil {
			fmt.Fprintf(c.retryNotices, "%s; retrying in %s (attempt %d/%d)\n", oneLineNotice(err.Error()), delay.Round(100*time.Millisecond), attempt+1, oneShotBusyRetryMaxAttempts)
		}
		if sleepErr := oneShotBusyRetrySleep(ctx, delay); sleepErr != nil {
			return err
		}
	}
}

// oneLineNotice keeps server-supplied error text to a single line and drops
// control and format characters (newlines, ANSI escapes, bidi overrides)
// before it reaches a terminal.
func oneLineNotice(text string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, text)), " ")
}

func prepareWorkspaceCommandClient(workspaceValue, serverFlag, tokenFlag string, requestedScopes []string) (*workspaceCommandClient, error) {
	creds, _ := loadCredentials()
	tokenValue := resolveExplicitToken(tokenFlag)
	directToken := tokenValue != ""
	credsFile := ""
	_, delegatedCredsExplicit := explicitDelegatedCredentialsPath("")
	coveringCredentials := false
	var coveringBinding *coveringCredentialBinding
	var bundle delegatedauth.Bundle
	var err error
	if !directToken && strings.TrimSpace(tokenValue) == "" {
		if delegatedCredsExplicit {
			bundle, credsFile, err = loadDelegatedCredentialsForRequest("", workspaceValue, requestedScopes)
		} else {
			bundle, credsFile, coveringCredentials, err = loadOrBootstrapDelegatedCredentialsWithCovering(workspaceValue, requestedScopes)
		}
		if err != nil {
			if delegatedCredsExplicit || coveringCredentials {
				return nil, fmt.Errorf("resolve delegated relayfile credentials: %w", err)
			}
			tokenValue = strings.TrimSpace(creds.Token)
			if tokenValue == "" {
				return nil, fmt.Errorf("resolve delegated relayfile credentials: %w", err)
			}
			directToken = true
			credsFile = ""
		} else {
			if coveringCredentials {
				coveringBinding, err = bindCatalogCoveringCredentials(workspaceValue, requestedScopes)
				if err != nil {
					return nil, fmt.Errorf("bind covering relayfile credentials to catalog: %w", err)
				}
			}
			bundle, err = refreshDelegatedCredentialsWithCovering(credsFile, bundle, false, coveringBinding)
			if err != nil {
				if delegatedCredsExplicit || coveringCredentials {
					return nil, fmt.Errorf("refresh delegated relayfile credentials: %w", err)
				}
				tokenValue = strings.TrimSpace(creds.Token)
				if tokenValue == "" {
					return nil, fmt.Errorf("refresh delegated relayfile credentials: %w", err)
				}
				directToken = true
				credsFile = ""
			} else {
				tokenValue = bundle.BearerToken()
				if strings.TrimSpace(serverFlag) == "" {
					serverFlag = bundle.ServerURL()
				}
			}
		}
	}
	workspaceID := ""
	if credsFile != "" {
		workspaceID = bundle.Workspace()
		if !workspaceRequestMatchesDelegatedCredentials(workspaceValue, workspaceID) {
			return nil, fmt.Errorf(
				"delegated relayfile credentials are for workspace %s; pass --token for explicit workspace %q or re-bootstrap delegated credentials for that workspace",
				workspaceID,
				workspaceValue,
			)
		}
	} else {
		workspaceID, err = resolveWorkspaceIDWithToken(workspaceValue, tokenValue)
		if err != nil {
			return nil, err
		}
	}
	record := workspaceRecordForCommand(workspaceValue, workspaceID)
	if credsFile != "" {
		if strings.TrimSpace(record.ID) == "" {
			record.ID = workspaceID
		} else if strings.TrimSpace(record.ID) != workspaceID {
			record.RelayWorkspaceID = workspaceID
		}
		record.Server = strings.TrimRight(bundle.ServerURL(), "/")
		record.CloudAPIURL = ""
		record.LastUsedAt = time.Now().UTC().Format(time.RFC3339)
	}
	scopes := effectiveCommandScopes(record, requestedScopes)
	commandClient := &workspaceCommandClient{
		workspaceID:         workspaceID,
		record:              record,
		scopes:              scopes,
		directToken:         directToken,
		credsFile:           credsFile,
		coveringCredentials: coveringBinding,
	}
	if credsFile != "" {
		persisted, err := upsertWorkspaceDetails(record)
		if err != nil {
			return nil, err
		}
		commandClient.record = persisted
	}

	shouldRefreshDelegated := !directToken && credsFile != "" && (strings.TrimSpace(tokenValue) == "" || relayfileTokenNeedsRefresh(tokenValue))
	if shouldRefreshDelegated {
		if err := commandClient.refreshFromDelegated(); err == nil {
			return commandClient, nil
		} else if strings.TrimSpace(tokenValue) == "" {
			return nil, err
		}
	}

	client, err := newAPIClient(resolveServer(serverFlag, creds), tokenValue)
	if err != nil {
		return nil, err
	}
	commandClient.client = client
	return commandClient, nil
}

func workspaceRecordForCommand(workspaceValue, workspaceID string) workspaceRecord {
	if record, ok := workspaceRecordByID(workspaceID); ok {
		return normalizeWorkspaceCommandRecord(record, workspaceID)
	}
	if record, ok := workspaceRecordByName(strings.TrimSpace(workspaceValue)); ok {
		return normalizeWorkspaceCommandRecord(record, workspaceID)
	}
	return workspaceRecord{
		Name:      workspaceID,
		ID:        workspaceID,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		AgentName: "relayfile-cli",
	}
}

func normalizeWorkspaceCommandRecord(record workspaceRecord, workspaceID string) workspaceRecord {
	if strings.TrimSpace(record.ID) == "" {
		record.ID = workspaceID
	}
	if strings.TrimSpace(record.Name) == "" {
		record.Name = record.ID
	}
	if strings.TrimSpace(record.CreatedAt) == "" {
		record.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if strings.TrimSpace(record.AgentName) == "" {
		record.AgentName = "relayfile-cli"
	}
	return record
}

func effectiveCommandScopes(record workspaceRecord, requestedScopes []string) []string {
	if len(requestedScopes) > 0 {
		return append([]string(nil), requestedScopes...)
	}
	if len(record.Scopes) > 0 {
		return append([]string(nil), record.Scopes...)
	}
	return append([]string(nil), defaultJoinScopes...)
}

func (c *workspaceCommandClient) refreshFromDelegated() error {
	if c == nil {
		return errors.New("workspace command client is nil")
	}
	if strings.TrimSpace(c.credsFile) == "" {
		return delegatedauth.ErrMissingCredentials
	}
	bundle, _, err := loadDelegatedCredentials(c.credsFile)
	if err != nil {
		return err
	}
	if bundle.Workspace() != "" && bundle.Workspace() != c.workspaceID {
		return fmt.Errorf("delegated relayfile credentials are for workspace %s, expected %s", bundle.Workspace(), c.workspaceID)
	}
	renewed, err := refreshDelegatedCredentialsWithCovering(c.credsFile, bundle, true, c.coveringCredentials)
	if err != nil {
		return err
	}
	c.workspaceID = renewed.Workspace()
	record := c.record
	if strings.TrimSpace(record.ID) == "" {
		record.ID = c.workspaceID
	} else if strings.TrimSpace(record.ID) != c.workspaceID {
		record.RelayWorkspaceID = c.workspaceID
	}
	record.Server = strings.TrimRight(renewed.ServerURL(), "/")
	record.CloudAPIURL = ""
	record.LastUsedAt = time.Now().UTC().Format(time.RFC3339)
	record, err = upsertWorkspaceDetails(record)
	if err != nil {
		return err
	}
	client, err := newAPIClient(strings.TrimRight(renewed.ServerURL(), "/"), renewed.BearerToken())
	if err != nil {
		return err
	}
	c.record = record
	c.client = client
	return nil
}

func (c *workspaceCommandClient) getWorkspaceBytes(ctx context.Context, pathForWorkspace func(string) string) ([]byte, string, error) {
	var body []byte
	var contentType string
	err := c.withBusyRetry(ctx, func() error {
		var err error
		body, contentType, err = c.getWorkspaceBytesOnce(ctx, pathForWorkspace)
		return err
	})
	return body, contentType, err
}

func (c *workspaceCommandClient) getWorkspaceBytesOnce(ctx context.Context, pathForWorkspace func(string) string) ([]byte, string, error) {
	body, contentType, err := c.client.getBytes(ctx, pathForWorkspace(c.workspaceID))
	if err == nil || c.directToken || !isAPIAuthError(err) {
		return body, contentType, err
	}
	if refreshErr := c.refreshFromDelegated(); refreshErr != nil {
		return body, contentType, err
	}
	return c.client.getBytes(ctx, pathForWorkspace(c.workspaceID))
}

func (c *workspaceCommandClient) getWorkspaceJSON(ctx context.Context, pathForWorkspace func(string) string, out any) error {
	return c.withBusyRetry(ctx, func() error {
		return c.getWorkspaceJSONOnce(ctx, pathForWorkspace, out)
	})
}

func (c *workspaceCommandClient) getWorkspaceJSONOnce(ctx context.Context, pathForWorkspace func(string) string, out any) error {
	err := c.client.getJSON(ctx, pathForWorkspace(c.workspaceID), out)
	if err == nil || c.directToken || !isAPIAuthError(err) {
		return err
	}
	if refreshErr := c.refreshFromDelegated(); refreshErr != nil {
		return err
	}
	return c.client.getJSON(ctx, pathForWorkspace(c.workspaceID), out)
}

func (c *workspaceCommandClient) postWorkspaceJSON(ctx context.Context, pathForWorkspace func(string) string, body any, out any) error {
	err := c.client.postJSON(ctx, pathForWorkspace(c.workspaceID), body, out)
	if err == nil || c.directToken || !isAPIAuthError(err) {
		return err
	}
	if refreshErr := c.refreshFromDelegated(); refreshErr != nil {
		return err
	}
	return c.client.postJSON(ctx, pathForWorkspace(c.workspaceID), body, out)
}

func (c *workspaceCommandClient) deleteWorkspaceJSON(ctx context.Context, pathForWorkspace func(string) string, ifMatch string, out any) error {
	err := c.client.deleteJSON(ctx, pathForWorkspace(c.workspaceID), ifMatch, out)
	if err == nil || c.directToken || !isAPIAuthError(err) {
		return err
	}
	if refreshErr := c.refreshFromDelegated(); refreshErr != nil {
		return err
	}
	return c.client.deleteJSON(ctx, pathForWorkspace(c.workspaceID), ifMatch, out)
}

func isAPIAuthError(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *apiError
	return errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusUnauthorized || httpErr.StatusCode == http.StatusForbidden)
}

// listenEvent is the wire format for events delivered over /fs/ws.
type listenEvent struct {
	EventID       string `json:"eventId"`
	Type          string `json:"type"`
	Path          string `json:"path"`
	Revision      string `json:"revision"`
	ContentHash   string `json:"contentHash,omitempty"`
	Origin        string `json:"origin,omitempty"`
	Provider      string `json:"provider,omitempty"`
	CorrelationID string `json:"correlationId,omitempty"`
	Timestamp     string `json:"timestamp,omitempty"`
}

const listenRunDuplicateWindow = 2 * time.Second
const listenRunDuplicateSweepInterval = 100

type listenRunDuplicateSuppressor struct {
	window time.Duration
	seen   map[string]time.Time
	calls  int
}

func newListenRunDuplicateSuppressor(window time.Duration) *listenRunDuplicateSuppressor {
	if window <= 0 {
		window = listenRunDuplicateWindow
	}
	return &listenRunDuplicateSuppressor{
		window: window,
		seen:   map[string]time.Time{},
	}
}

func (s *listenRunDuplicateSuppressor) shouldSuppress(evt listenEvent, now time.Time) bool {
	if s == nil {
		return false
	}
	key := listenRunDuplicateKey(evt)
	if key == "" {
		return false
	}
	s.calls++
	if s.calls%listenRunDuplicateSweepInterval == 0 {
		for existingKey, seenAt := range s.seen {
			if now.Sub(seenAt) > s.window {
				delete(s.seen, existingKey)
			}
		}
	}
	if seenAt, ok := s.seen[key]; ok {
		if now.Sub(seenAt) <= s.window {
			return true
		}
		delete(s.seen, key)
	}
	s.seen[key] = now
	return false
}

func listenRunDuplicateKey(evt listenEvent) string {
	eventType := strings.TrimSpace(evt.Type)
	eventPath := strings.TrimSpace(evt.Path)
	if eventType == "" || eventPath == "" {
		return ""
	}
	if contentHash := strings.TrimSpace(evt.ContentHash); contentHash != "" {
		return eventType + "\x00" + eventPath + "\x00hash:" + contentHash
	}
	if correlationID := strings.TrimSpace(evt.CorrelationID); correlationID != "" {
		return eventType + "\x00" + eventPath + "\x00corr:" + correlationID
	}
	return ""
}

func printListenUsage(w io.Writer) {
	fmt.Fprintf(w, `%[1]s listen streams live file events from a workspace and optionally
runs a command for each matching event.

Usage:
  %[1]s listen [WORKSPACE] [--provider PROVIDER] [--path GLOB] [--event TYPE] [--run CMD] [--format text|json]

Flags:
  --provider PROVIDER  filter to a specific integration (linear, notion, hubspot, …)
                       shorthand for --path /PROVIDER/**
  --path GLOB          glob path filter. The workspace tree has alias views that let
                       you filter far below the provider level — by status, label,
                       project, channel, and more. See examples below.
  --event TYPE         filter by event type: file.created, file.updated, file.deleted
                       (default: all types)
  --run CMD            shell command to execute per matching event.
                       Use {{path}}, {{type}}, {{provider}}, {{revision}},
                       {{event}} (full JSON), and {{event_file}} (path to a
                       temp file holding the full JSON) as placeholders.
                       Values are passed as shell variables, so text in an
                       event cannot run as a command. Placeholders are not
                       expanded in a here-document with a quoted delimiter
                       (<<'EOF'). The full event is also piped to the command's stdin. Prefer
                       stdin or {{event_file}} over {{event}} for large events:
                       a multi-MiB {{event}} can exceed the OS argument limit.
  --format text|json   output format when --run is not set (default: text)

Examples:

  # Stream all events from the default workspace
  %[1]s listen

  # --- Linear ---

  # New issue filed anywhere in Linear
  %[1]s listen --provider linear --event file.created \
    --run "claude --print 'New Linear issue at {{path}}. Suggest a priority and owner.'"

  # New issue filed, but only when it lands in the Triage state
  %[1]s listen --path "/linear/issues/by-state/triage/**" --event file.created \
    --run "claude --print 'Untriaged issue at {{path}}. Assign priority, owner, and cycle.'"

  # Any In Progress issue updated (catch status changes, description edits, etc.)
  %[1]s listen --path "/linear/issues/by-state/in-progress/**" --event file.updated \
    --run "claude --print 'In-progress issue changed at {{path}}. Check for blockers.'"

  # --- GitHub ---

  # New PR opened on any repo in the org
  %[1]s listen --path "/github/repos/**/pulls/**" --event file.created \
    --run "claude --print 'New PR at {{path}}. Write a one-paragraph review summary.'"

  # New PR labeled needs-review on a specific repo
  %[1]s listen --path "/github/repos/acme/api/pulls/by-label/needs-review/**" --event file.created \
    --run "claude --print 'PR needs review at {{path}}. Summarise the diff and flag risks.'"

  # --- Notion ---

  # Any page edited across the whole workspace
  %[1]s listen --provider notion --event file.updated \
    --run "claude --print 'Notion page changed at {{path}}. Summarise the update.'"

  # Edits only inside a specific Notion database
  %[1]s listen --path "/notion/databases/roadmap/**" --event file.updated \
    --run "claude --print 'Roadmap item changed at {{path}}. Send a Slack digest.'"

  # --- Slack ---

  # New message in a specific channel
  %[1]s listen --path "/slack/channels/incidents/**" --event file.created \
    --run "claude --print 'New incident message at {{path}}. Draft a status-page update.'"

  # --- HubSpot ---

  # New contact created
  %[1]s listen --path "/hubspot/contacts/**" --event file.created \
    --run "claude --print 'New HubSpot contact at {{path}}. Draft a personalised intro email.'"

  # Deal moved to a new stage
  %[1]s listen --path "/hubspot/deals/**" --event file.updated \
    --run "claude --print 'Deal updated at {{path}}. Draft a follow-up for the new stage.'"

  # --- Asana ---

  # New task in a specific project
  %[1]s listen --path "/asana/projects/q3-launch/**" --event file.created \
    --run "claude --print 'New task in Q3 launch at {{path}}. Break it into subtasks.'"

  # --- Shortcut ---

  # New story under a specific epic
  %[1]s listen --path "/shortcut/stories/by-epic/payments/**" --event file.created \
    --run "claude --print 'New payments story at {{path}}. Suggest an implementation approach.'"

  # --- Granola / Fathom ---

  # New meeting notes → extract action items
  %[1]s listen --provider granola --event file.created \
    --run "claude --print 'New meeting notes at {{path}}. Extract action items and owners.'"

  # New Fathom call recording → follow-up email
  %[1]s listen --provider fathom --event file.created \
    --run "claude --print 'New call at {{path}}. Write a follow-up email with key decisions.'"

  # --- Scripting ---

  # Print raw JSON events for piping
  %[1]s listen --provider linear --format json | jq '.path'

The workspace tree has alias views (by-state/, by-label/, by-epic/, by-name/, by-id/, …)
for every provider. Run '%[1]s tree / --depth 3' to explore what's available.

Want this running headlessly for your whole team — turning issues into reviewed PRs automatically?
See https://github.com/AgentWorkforce/factory
`, programName())
}

// runDev is the zero-friction entry point for reactive local agents.
// It checks credentials and integration status, prints a status header,
// then hands off to the listen loop.
func runDev(args []string, stdin io.Reader, stdout io.Writer) error {
	// Peek at flags without consuming them — runListen re-parses the same slice.
	peek := flag.NewFlagSet("dev-peek", flag.ContinueOnError)
	peek.SetOutput(io.Discard)
	serverPeek := peek.String("server", "", "")
	tokenPeek := peek.String("token", "", "")
	providerPeek := peek.String("provider", "", "")
	_ = peek.Parse(normalizeFlagArgs(args, map[string]bool{
		"server": true, "token": true, "provider": true,
		"path": true, "event": true, "run": true, "format": true,
		"background": false, "daemonized": false,
	}))

	commandClient, err := prepareWorkspaceCommandClient("", *serverPeek, *tokenPeek, defaultInspectScopes)
	if err != nil {
		provider := strings.TrimSpace(*providerPeek)
		if provider == "" {
			provider = "linear"
		}
		fmt.Fprintln(stdout, "Not connected to Agent Relay. Get started with:")
		fmt.Fprintf(stdout, "\n  %s setup --provider %s\n\n", programName(), provider)
		fmt.Fprintf(stdout, "Then re-run: %s dev %s\n", programName(), strings.Join(args, " "))
		return err
	}

	fmt.Fprintf(stdout, "Workspace: %s\n", commandClient.workspaceID)
	if p := strings.TrimSpace(*providerPeek); p != "" {
		fmt.Fprintf(stdout, "Provider filter: %s\n", p)
		fmt.Fprintf(stdout, "Tip: run '%s integration list' to see connected providers.\n", programName())
	}
	fmt.Fprintln(stdout)

	return runListen(args, stdout)
}

// matchListenPath reports whether eventPath matches the glob filter used by
// relayfile listen. It handles the double-star (**) recursive wildcard that
// path.Match does not support: "/**" suffix matches any path rooted at the
// prefix, and "**" alone matches everything.
func matchListenPath(glob, eventPath string) bool {
	if glob == "" || glob == "**" || glob == "/**" {
		return true
	}
	// "/foo/**" matches "/foo" and anything under it.
	if strings.HasSuffix(glob, "/**") {
		prefix := strings.TrimSuffix(glob, "/**")
		return eventPath == prefix || strings.HasPrefix(eventPath, prefix+"/")
	}
	// Fall back to path.Match for single-star globs.
	matched, err := path.Match(glob, eventPath)
	return err == nil && matched
}

// wsEncodeGlob encodes a path glob for a WebSocket URL query parameter,
// preserving /, *, and ? as literal characters so server-side glob matching works.
func wsEncodeGlob(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '/' || r == '*' || r == '?' || r == '-' || r == '_' || r == '.' || r == '~':
			b.WriteRune(r)
		case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		default:
			// QueryEscape encodes spaces as "+"; rewrite to "%20" so the
			// encoded value is unambiguous in both query and path contexts.
			// Both decode to a space server-side via url.Query(), so this is
			// purely a more robust encoding, not a behavior change.
			b.WriteString(strings.ReplaceAll(url.QueryEscape(string(r)), "+", "%20"))
		}
	}
	return b.String()
}

func runListen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("listen", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", "", "relayfile server URL override")
	token := fs.String("token", "", "relayfile token override")
	providerFlag := fs.String("provider", "", "filter to a specific provider (e.g. linear, notion)")
	pathFlag := fs.String("path", "", "glob path filter (e.g. /linear/issues/**)")
	eventFlag := fs.String("event", "", "event type filter: file.created, file.updated, file.deleted")
	runFlag := fs.String("run", "", "shell command per event; supports {{path}}, {{type}}, {{provider}}, {{revision}}, {{event}}")
	formatFlag := fs.String("format", "text", "output format when --run is not set: text or json")
	background := fs.Bool("background", false, "run in background; logs to ~/.relayfile/listen.log")
	daemonized := fs.Bool("daemonized", false, "internal flag used by relayfile listen --background")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"server":     true,
		"token":      true,
		"provider":   true,
		"path":       true,
		"event":      true,
		"run":        true,
		"format":     true,
		"background": false,
		"daemonized": false,
	})); err != nil {
		return err
	}
	var workspaceValue string
	if fs.NArg() > 0 {
		workspaceValue = strings.TrimSpace(fs.Arg(0))
	}

	if *background && !*daemonized {
		return spawnBackgroundListenProcess(args, listenLogFile())
	}
	if *daemonized {
		if err := rotateLogFile(listenLogFile()); err != nil {
			return err
		}
	}

	commandClient, err := prepareWorkspaceCommandClient(workspaceValue, *server, *token, defaultInspectScopes)
	if err != nil {
		return err
	}

	// Build WebSocket URL from the HTTP base URL.
	// relayfile listen connects directly to Agent Relay Cloud — no local
	// daemon or FUSE mount is required.
	base, err := url.Parse(strings.TrimRight(commandClient.client.baseURL, "/"))
	if err != nil {
		return fmt.Errorf("invalid server URL: %w", err)
	}
	switch base.Scheme {
	case "http":
		base.Scheme = "ws"
	case "https":
		base.Scheme = "wss"
	}
	base.Path = fmt.Sprintf("/v1/workspaces/%s/fs/ws", url.PathEscape(commandClient.workspaceID))

	pathFilter := strings.TrimSpace(*pathFlag)
	if pathFilter == "" && strings.TrimSpace(*providerFlag) != "" {
		pathFilter = fmt.Sprintf("/%s/**", strings.TrimSpace(*providerFlag))
	}
	// Build the raw query manually so that path glob characters (/ * ?) are NOT
	// percent-encoded. url.Values.Encode() encodes them, which causes the server
	// glob matcher to receive a literal "%2Flinear%2F%2A%2A" and match nothing.
	rawParts := []string{"from=now"}
	if pathFilter != "" {
		rawParts = append(rawParts, "path="+wsEncodeGlob(pathFilter))
	}
	// Token in query param for WS upgrade (server does not yet support Authorization on upgrade).
	rawParts = append(rawParts, "token="+url.QueryEscape(commandClient.client.token))
	base.RawQuery = strings.Join(rawParts, "&")

	rootCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// WebSocket upgrade requires HTTP/1.1; disable h2 so TLS ALPN negotiation
	// doesn't select HTTP/2 (which rejects the Upgrade header).
	wsTransport := http.DefaultTransport.(*http.Transport).Clone()
	wsTransport.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	wsHTTPClient := &http.Client{Transport: wsTransport}

	typeFilter := strings.TrimSpace(*eventFlag)
	runCmd := strings.TrimSpace(*runFlag)
	format := strings.TrimSpace(*formatFlag)
	var runDuplicateSuppressor *listenRunDuplicateSuppressor
	if runCmd != "" {
		runDuplicateSuppressor = newListenRunDuplicateSuppressor(listenRunDuplicateWindow)
	}

	label := "all events"
	if pathFilter != "" {
		label = pathFilter
	}
	if typeFilter != "" {
		label += " (" + typeFilter + ")"
	}
	if !*daemonized {
		fmt.Fprintf(stdout, "Listening on %s \u2014 Ctrl+C to stop\n", label)
		if runCmd == "" && format == "text" {
			fmt.Fprintln(stdout, "Tip: pass --run to execute a command per event.")
			fmt.Fprintln(stdout, "     See 'relayfile help listen' for examples with Linear, Notion, HubSpot, and more.")
			fmt.Fprintf(stdout, "     Add --background to detach; '%s supervisor install' to survive reboots.\n", programName())
		}
		fmt.Fprintln(stdout)
	}

	cfg := listenSessionConfig{
		dialURL:    base.String(),
		httpClient: wsHTTPClient,
		token:      commandClient.client.token,
		typeFilter: typeFilter,
		pathFilter: pathFilter,
		runCmd:     runCmd,
		format:     format,
		suppressor: runDuplicateSuppressor,
		stdout:     stdout,
	}

	// Reconnect loop: a dropped websocket (server restart, idle timeout, or a
	// transient network blip) must not terminate a long-running listener.
	// Redial with capped exponential backoff until the context is cancelled
	// (Ctrl+C / SIGTERM) or the server closes the stream cleanly. A dial
	// failure on the very first attempt (bad auth/URL) surfaces immediately;
	// once we have connected at least once, every failure is retried.
	const (
		baseBackoff = time.Second
		maxBackoff  = 30 * time.Second
	)
	backoff := baseBackoff
	everConnected := false
	lastCursor := ""
	for {
		cfg.dialURL = listenDialURLWithCursor(cfg.dialURL, lastCursor)
		result, err := runListenSession(rootCtx, cfg)
		if result.cursor != "" {
			lastCursor = result.cursor
		}
		if result.connected {
			everConnected = true
			backoff = baseBackoff
		}
		if err == nil {
			return nil
		}
		if !everConnected && result.status != http.StatusTooManyRequests && result.status != http.StatusServiceUnavailable {
			return fmt.Errorf("connect to event stream: %w", err)
		}
		delay := jitter.UpTo(backoff)
		if result.retryAfter > delay {
			delay = result.retryAfter
		}
		if !*daemonized {
			fmt.Fprintf(os.Stderr, "listen: stream error (%v); reconnecting in %s\n", err, delay)
		}
		select {
		case <-rootCtx.Done():
			return nil
		case <-time.After(delay):
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func listenDialURLWithCursor(rawURL, cursor string) string {
	u, err := url.Parse(rawURL)
	if err != nil || strings.TrimSpace(cursor) == "" {
		return rawURL
	}
	q := u.Query()
	q.Del("from")
	q.Set("cursor", strings.TrimSpace(cursor))
	u.RawQuery = q.Encode()
	return u.String()
}

// listenSessionConfig carries the per-session inputs for runListenSession so a
// dropped connection can be re-established without recomputing filters.
type listenSessionConfig struct {
	dialURL    string
	httpClient *http.Client
	token      string
	typeFilter string
	pathFilter string
	runCmd     string
	format     string
	suppressor *listenRunDuplicateSuppressor
	stdout     io.Writer
}

// runListenSession dials the event stream once and pumps events until the
// context is cancelled, the server closes cleanly, or a read error occurs. The
// bool reports whether the websocket was successfully established, so the
// caller can tell a first-attempt dial failure (fatal) from a mid-flight
// disconnect (retryable).
type listenSessionResult struct {
	connected  bool
	cursor     string
	status     int
	retryAfter time.Duration
}

func runListenSession(rootCtx context.Context, cfg listenSessionConfig) (listenSessionResult, error) {
	conn, response, err := websocket.Dial(rootCtx, cfg.dialURL, &websocket.DialOptions{
		HTTPClient: cfg.httpClient,
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + cfg.token},
		},
	})
	if err != nil {
		result := listenSessionResult{}
		if response != nil {
			result.status = response.StatusCode
			result.retryAfter = parseRetryAfter(response.Header.Get("Retry-After"))
		}
		return result, err
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	// The websocket library defaults to a 32 KiB read limit; a single large
	// event (e.g. an issue with a long description/history) exceeds it and
	// terminates the read with "read limited at 32769 bytes". Match the
	// generous limit the mount consumers use so listen survives large events.
	conn.SetReadLimit(8 << 20) // 8 MiB

	stdout := cfg.stdout
	lastCursor := ""
	for {
		var raw json.RawMessage
		if err := wsjson.Read(rootCtx, conn, &raw); err != nil {
			// Only a local stop request (Ctrl+C / SIGTERM cancels rootCtx)
			// ends the listener. A server-initiated close — including
			// NormalClosure / GoingAway sent on deploys, restarts, or proxy
			// idle-timeouts — is NOT a request to stop watching, so surface it
			// as an error and let the caller reconnect. Returning nil there
			// would exit 0 and a `Restart=on-failure` supervisor unit would
			// not bring the listener back.
			if errors.Is(err, context.Canceled) || rootCtx.Err() != nil {
				return listenSessionResult{connected: true, cursor: lastCursor}, nil
			}
			return listenSessionResult{connected: true, cursor: lastCursor}, fmt.Errorf("event stream error: %w", err)
		}

		var evt listenEvent
		if err := json.Unmarshal(raw, &evt); err != nil || evt.Type == "" || evt.Type == "pong" {
			continue
		}
		if cursor := strings.TrimSpace(evt.EventID); cursor != "" {
			lastCursor = cursor
		}
		if cfg.typeFilter != "" && evt.Type != cfg.typeFilter {
			continue
		}
		if cfg.pathFilter != "" && !matchListenPath(cfg.pathFilter, evt.Path) {
			continue
		}

		if cfg.runCmd != "" {
			if cfg.suppressor.shouldSuppress(evt, time.Now()) {
				continue
			}
			runListenCommand(rootCtx, cfg.runCmd, evt, raw, stdout)
			continue
		}

		if cfg.format == "json" {
			fmt.Fprintf(stdout, "%s\n", string(raw))
			continue
		}

		ts := strings.TrimSpace(evt.Timestamp)
		if ts == "" {
			ts = time.Now().UTC().Format(time.RFC3339)
		}
		provider := strings.TrimSpace(evt.Provider)
		if provider == "" {
			seg := strings.TrimPrefix(evt.Path, "/")
			if i := strings.IndexByte(seg, '/'); i > 0 {
				provider = seg[:i]
			}
		}
		if provider != "" {
			fmt.Fprintf(stdout, "%-20s  %-30s  %s  [%s]\n", evt.Type, evt.Path, ts, provider)
		} else {
			fmt.Fprintf(stdout, "%-20s  %-30s  %s\n", evt.Type, evt.Path, ts)
		}
	}
}

func listenLogFile() string {
	return filepath.Join(configDir(), "listen.log")
}

// backgroundListenChildArgs builds the argv `listen --background` re-invokes
// itself with: the caller's own flags minus `--background`, plus the internal
// `--daemonized` marker.
//
// Every flag here must be one `runListen` registers. Its flagset is
// ContinueOnError with output discarded, so an unrecognised flag makes the
// child exit immediately with nothing on a terminal, while the parent has
// already printed "Listen started in background". `--pid-file` was passed for
// exactly that reason and broke every background listen; nothing read the
// listen pid file, so it was dropped rather than registered.
func backgroundListenChildArgs(originalArgs []string) []string {
	filtered := make([]string, 0, len(originalArgs)+1)
	for _, arg := range originalArgs {
		if arg == "--background" || arg == "-background" ||
			strings.HasPrefix(arg, "--background=") || strings.HasPrefix(arg, "-background=") {
			continue
		}
		filtered = append(filtered, arg)
	}
	return append(filtered, "--daemonized")
}

// openPrivateLog opens a log for appending and makes it owner-only, including
// a log that an older version created with a wider mode.
func openPrivateLog(logFile string) (*os.File, error) {
	handle, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- fixed path in the user's config directory
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(logFile, 0o600); err != nil {
		_ = handle.Close()
		return nil, err
	}
	return handle, nil
}

func spawnBackgroundListenProcess(originalArgs []string, logFile string) error {
	if err := rotateLogFile(logFile); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	childArgs := append([]string{"listen"}, backgroundListenChildArgs(originalArgs)...)
	logHandle, err := openPrivateLog(logFile)
	if err != nil {
		return err
	}
	defer logHandle.Close()
	cmd := exec.Command(executable, childArgs...) // #nosec G204 -- re-executes this binary (os.Executable) with the user's own arguments
	cmd.Stdout = logHandle
	cmd.Stderr = logHandle
	if err := configureDetachedProcess(cmd); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := cmd.Process.Release(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "Listen started in background. Logs: %s\n", logFile)
	return nil
}

// listenTemplateVars maps each --run placeholder to the environment variable
// that carries its value.
var listenTemplateVars = []struct{ placeholder, env string }{
	{"{{path}}", "RELAYFILE_EVENT_PATH"},
	{"{{type}}", "RELAYFILE_EVENT_TYPE"},
	{"{{provider}}", "RELAYFILE_EVENT_PROVIDER"},
	{"{{revision}}", "RELAYFILE_EVENT_REVISION"},
	{"{{event_file}}", "RELAYFILE_EVENT_FILE"},
	{"{{event}}", "RELAYFILE_EVENT_JSON"},
}

// listenExpandTemplate turns a --run template into a shell command plus the
// environment it needs. Event values come from remote providers (an issue
// title can end up in a path), so they never become part of the shell source:
// each placeholder is replaced with a quoted reference to a variable, and the
// shell does not re-parse the result of expanding a variable. The quoting
// matches the quotes already open at the placeholder, so templates can keep
// writing '... {{path}} ...'.
//
// The scan follows quotes, comments, command substitutions and here-documents,
// not the whole shell grammar. If it misjudges the context a value may be
// quoted wrongly, but it is still only ever the value of a variable. The shell
// expands nothing in a here-document with a quoted delimiter (<<'EOF'), so
// placeholders there are left as written.
func listenExpandTemplate(tmpl string, evt listenEvent, raw json.RawMessage, eventFile string) (string, []string) {
	values := map[string]string{
		"RELAYFILE_EVENT_PATH":     evt.Path,
		"RELAYFILE_EVENT_TYPE":     evt.Type,
		"RELAYFILE_EVENT_PROVIDER": evt.Provider,
		"RELAYFILE_EVENT_REVISION": evt.Revision,
		"RELAYFILE_EVENT_FILE":     eventFile,
		"RELAYFILE_EVENT_JSON":     string(raw),
	}
	// Set only what the template uses. A value the OS cannot carry in the
	// environment (too long, or containing a NUL) must not stop a handler that
	// reads the event from stdin or {{event_file}} instead.
	var env []string
	for _, v := range listenTemplateVars {
		if strings.Contains(tmpl, v.placeholder) || strings.Contains(tmpl, v.env) {
			env = append(env, v.env+"="+values[v.env])
		}
	}

	// A command substitution starts a fresh quoting context, even inside
	// double quotes, so contexts nest.
	type context struct {
		quote    byte            // open quote, '<' for a here-document body, or 0
		opener   byte            // '(' for $(...), '`' for backticks, 0 otherwise
		parens   int             // unquoted parentheses open inside this context
		arith    int             // parens depth of an open ((...)), where << is a shift
		heredocs []listenHeredoc // announced on this line or being read
	}
	stack := []context{{}}
	lineStart := false // at the start of a here-document line
	var out strings.Builder
scan:
	for i := 0; i < len(tmpl); {
		top := &stack[len(stack)-1]
		if top.quote == '<' && lineStart {
			lineStart = false
			parent := &stack[len(stack)-2]
			doc := parent.heredocs[0]
			line, _, _ := strings.Cut(tmpl[i:], "\n")
			word := line
			if parent.opener == '`' {
				word, _, _ = strings.Cut(word, "`")
			}
			end := len(word)
			if doc.stripTabs {
				word = strings.TrimLeft(word, "\t")
			}
			if word == doc.delimiter {
				out.WriteString(tmpl[i : i+end])
				i += end
				parent.heredocs = parent.heredocs[1:]
				stack = stack[:len(stack)-1]
				continue
			}
			if doc.literal {
				end = min(len(line)+1, len(tmpl)-i)
				out.WriteString(tmpl[i : i+end])
				i += end
				lineStart = true
				continue
			}
		}
		for _, v := range listenTemplateVars {
			if !strings.HasPrefix(tmpl[i:], v.placeholder) {
				continue
			}
			ref := "${" + v.env + "}"
			switch top.quote {
			case '"', '<':
				out.WriteString(ref)
			case '\'':
				out.WriteString(`'"` + ref + `"'`)
			default:
				out.WriteString(`"` + ref + `"`)
			}
			i += len(v.placeholder)
			continue scan
		}
		c := tmpl[i]
		width := 1
		switch {
		case top.quote == '\'':
			if c == '\'' {
				top.quote = 0
			}
		case c == '\\' && i+1 < len(tmpl):
			width = 2
		case strings.HasPrefix(tmpl[i:], "$("):
			width = 2
			inner := context{opener: '('}
			if strings.HasPrefix(tmpl[i:], "$((") {
				inner.arith = 1
			}
			stack = append(stack, inner)
		case c == '`':
			if top.opener == '`' && top.quote == 0 {
				stack = stack[:len(stack)-1]
			} else {
				stack = append(stack, context{opener: '`'})
			}
		case top.quote == '<':
			lineStart = c == '\n'
		case c == '"':
			top.quote ^= '"'
		case top.quote == '"':
		case c == '\'':
			top.quote = '\''
		case c == '#' && (i == 0 || strings.IndexByte(" \t\n;|&()", tmpl[i-1]) >= 0):
			if end := strings.IndexByte(tmpl[i:], '\n'); end >= 0 {
				width = end
			} else {
				width = len(tmpl) - i
			}
		case c == '\n' && len(top.heredocs) > 0:
			stack = append(stack, context{quote: '<'})
			lineStart = true
		case strings.HasPrefix(tmpl[i:], "<<<"):
			width = 3
		case strings.HasPrefix(tmpl[i:], "<<") && top.arith == 0:
			var doc listenHeredoc
			doc, width = parseListenHeredoc(tmpl[i:])
			top.heredocs = append(top.heredocs, doc)
		case c == '(':
			top.parens++
			if top.arith == 0 && strings.HasPrefix(tmpl[i:], "((") {
				top.arith = top.parens
			}
		case c == ')' && top.parens > 0:
			top.parens--
			if top.parens < top.arith {
				top.arith = 0
			}
		case c == ')' && top.opener == '(':
			stack = stack[:len(stack)-1]
		}
		out.WriteString(tmpl[i : i+width])
		i += width
	}
	return out.String(), env
}

// listenHeredoc is a here-document announced by << or <<-.
type listenHeredoc struct {
	delimiter string
	stripTabs bool // <<- ignores leading tabs
	literal   bool // a quoted delimiter turns off expansion in the body
}

// parseListenHeredoc reads the redirection at the start of s, which begins
// with <<, and returns it with the number of bytes it takes up.
func parseListenHeredoc(s string) (listenHeredoc, int) {
	var doc listenHeredoc
	i := 2
	if i < len(s) && s[i] == '-' {
		doc.stripTabs = true
		i++
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	var word strings.Builder
	var quote byte
	for ; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0 && c == quote:
			quote = 0
		case quote == '"' && c == '\\' && i+1 < len(s) && strings.IndexByte("$`\"\\", s[i+1]) >= 0:
			i++
			word.WriteByte(s[i])
		case quote != 0:
			word.WriteByte(c)
		case c == '\'' || c == '"':
			quote = c
			doc.literal = true
		case c == '\\' && i+1 < len(s):
			i++
			word.WriteByte(s[i])
			doc.literal = true
		case strings.IndexByte(" \t\n;|&()<>`", c) >= 0:
			doc.delimiter = word.String()
			return doc, i
		default:
			word.WriteByte(c)
		}
	}
	doc.delimiter = word.String()
	return doc, i
}

// maxRunListenCommandBytes caps the combined size of the expanded `--run`
// command and the event values it uses. A single argv or environment entry is limited by the OS (Linux MAX_ARG_STRLEN is
// 128 KiB); inlining a multi-MiB event via {{event}} would otherwise make the
// `sh -c` exec fail with E2BIG. Well under that limit, with headroom.
const maxRunListenCommandBytes = 100 * 1024

// runListenCommand executes the user's --run handler for one event. The full
// raw event is always available on the handler's stdin and, for larger events,
// via a temp file referenced by {{event_file}} — either channel avoids the
// argument-size limit that inlining {{event}} into `sh -c` would hit. If the
// expanded command is still too large to exec safely (a big {{event}}), it is
// skipped with an actionable message rather than failing with a cryptic E2BIG.
func runListenCommand(rootCtx context.Context, runCmd string, evt listenEvent, raw json.RawMessage, stdout io.Writer) {
	// Materialize the raw event so {{event_file}} and stdin can carry it
	// regardless of size. This function runs once per event, so a deferred
	// remove is scoped correctly. The temp file is removed whether or not the
	// write succeeds, and a materialization failure is surfaced rather than
	// silently leaving {{event_file}} empty.
	eventFile := ""
	if f, err := os.CreateTemp("", "relayfile-event-*.json"); err != nil {
		fmt.Fprintf(os.Stderr, "run for %s: could not create event file: %v\n", evt.Path, err)
	} else {
		name := f.Name()
		defer func() { _ = os.Remove(name) }()
		_, werr := f.Write(raw)
		cerr := f.Close()
		if werr != nil || cerr != nil {
			if werr == nil {
				werr = cerr
			}
			fmt.Fprintf(os.Stderr, "run for %s: could not write event file: %v\n", evt.Path, werr)
		} else {
			eventFile = name
		}
	}

	// If the handler references {{event_file}} but materialization failed,
	// skip rather than run a command with an empty path. The event is still
	// available on stdin for handlers that read it there.
	if eventFile == "" && strings.Contains(runCmd, "{{event_file}}") {
		fmt.Fprintf(os.Stderr, "run skipped for %s: {{event_file}} requested but the event file could not be created; read the event from stdin instead.\n", evt.Path)
		return
	}

	expanded, env := listenExpandTemplate(runCmd, evt, raw, eventFile)
	size := len(expanded)
	for _, entry := range env {
		size += len(entry)
	}
	if size > maxRunListenCommandBytes {
		fmt.Fprintf(os.Stderr,
			"run skipped for %s: expanded --run command is %d bytes (limit %d) — the event is too large to inline via {{event}}. Read it from the handler's stdin, or reference {{event_file}} instead.\n",
			evt.Path, size, maxRunListenCommandBytes)
		return
	}

	cmd := exec.CommandContext(rootCtx, "sh", "-c", expanded) // #nosec G204 -- running the user's own --run command is the feature; event values reach it only as environment variables
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = bytes.NewReader(raw)
	cmd.Stdout = stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "run error for %s: %v\n", evt.Path, err)
	}
}

func printSupervisorUsage(w io.Writer) {
	fmt.Fprintf(w, `%[1]s supervisor manages the listen daemon as a system service.

On Linux  it writes a systemd user unit (~/.config/systemd/user/relayfile-listen.service).
On macOS  it writes a launchd agent  (~/Library/LaunchAgents/com.relayfile.listen.plist).

Usage:
  %[1]s supervisor install [LISTEN_FILTERS...] install and start the service
  %[1]s supervisor uninstall                   stop, disable, and remove the service
  %[1]s supervisor status                      show service status

Examples:

  # Install: react to every new Linear triage issue
  %[1]s supervisor install \
    --path "/linear/issues/by-state/triage/**" --event file.created \
    --run "claude --print 'New triage issue at {{path}}. Assign it.'"

  # Install: all Linear events, background agent
  %[1]s supervisor install --provider linear --run "my-agent --event '{{event}}'"

  %[1]s supervisor status
  %[1]s supervisor uninstall

The filters accepted by '%[1]s listen' — --server, --token, --provider,
--path, --event, --run, --format — are accepted here and embedded verbatim
into the unit file. Its process-model flags (--background, --daemonized) are
not: the service is what keeps the listener running, so a unit that detached
would exit on every start. The service restarts automatically on failure.
`, programName())
}

const (
	supervisorServiceName  = "relayfile-listen"
	supervisorLaunchdLabel = "com.relayfile.listen"
)

func supervisorSystemdUnitPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "systemd", "user", supervisorServiceName+".service"), nil
}

func supervisorLaunchdPlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", supervisorLaunchdLabel+".plist"), nil
}

func runSupervisor(args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		printSupervisorUsage(stdout)
		return nil
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "install":
		return supervisorInstall(rest, stdout)
	case "uninstall", "remove":
		return supervisorUninstall(stdout)
	case "status":
		return supervisorStatus(stdout)
	default:
		printSupervisorUsage(stdout)
		return fmt.Errorf("unknown supervisor subcommand %q", sub)
	}
}

// rejectSupervisorProcessModelFlags refuses the `listen` flags that choose a
// process model. supervisorInstall copies its argv verbatim into the unit's
// ExecStart, and the supervisor is already the thing that keeps the listener
// running: a unit that detaches exits on every start (see
// listenProcessModelOptions). The command table no longer advertises these, so
// a host parser built from the emitted spec rejects them first; this catches
// the same argv arriving straight at the binary.
func rejectSupervisorProcessModelFlags(listenArgs []string) error {
	for _, arg := range listenArgs {
		for _, name := range listenProcessModelFlagNames() {
			if !argNamesFlag(arg, name) {
				continue
			}
			return fmt.Errorf(
				"supervisor install cannot embed --%s: it controls how `relayfile listen` runs, and the service already keeps the listener running; install the filters only and use 'relayfile supervisor status' to check on it",
				name,
			)
		}
	}
	return nil
}

// argNamesFlag reports whether a single argv entry sets the named flag, in any
// of the spellings Go's flag package accepts.
func argNamesFlag(arg, name string) bool {
	return arg == "--"+name || arg == "-"+name ||
		strings.HasPrefix(arg, "--"+name+"=") || strings.HasPrefix(arg, "-"+name+"=")
}

func supervisorInstall(listenArgs []string, stdout io.Writer) error {
	if err := rejectSupervisorProcessModelFlags(listenArgs); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate relayfile binary: %w", err)
	}
	logFile := listenLogFile()
	// The service manager appends to an existing log but would create a
	// missing one with its own, wider default mode.
	if err := ensureConfigDir(); err != nil {
		return err
	}
	logHandle, err := openPrivateLog(logFile)
	if err != nil {
		return fmt.Errorf("prepare listen log: %w", err)
	}
	if err := logHandle.Close(); err != nil {
		return fmt.Errorf("prepare listen log: %w", err)
	}

	switch runtime.GOOS {
	case "linux":
		return supervisorInstallSystemd(executable, listenArgs, logFile, stdout)
	case "darwin":
		return supervisorInstallLaunchd(executable, listenArgs, logFile, stdout)
	default:
		return fmt.Errorf("supervisor install is not supported on %s; run 'relayfile listen --background' instead", runtime.GOOS)
	}
}

func supervisorInstallSystemd(executable string, listenArgs []string, logFile string, stdout io.Writer) error {
	unitPath, err := supervisorSystemdUnitPath()
	if err != nil {
		return err
	}
	if err := safefs.MkdirPrivate(filepath.Dir(unitPath)); err != nil {
		return fmt.Errorf("create systemd user unit dir: %w", err)
	}

	// Build ExecStart line: quote args that contain spaces or special chars.
	execArgs := []string{executable, "listen"}
	execArgs = append(execArgs, listenArgs...)
	execStart := shelljoin(execArgs)

	unit := fmt.Sprintf(`[Unit]
Description=Relayfile listen — reactive agent event stream
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=%s
Restart=on-failure
RestartSec=5s
StandardOutput=append:%s
StandardError=append:%s

[Install]
WantedBy=default.target
`, execStart, logFile, logFile)

	if err := safefs.WritePrivate(unitPath, []byte(unit)); err != nil {
		return fmt.Errorf("write unit file: %w", err)
	}
	fmt.Fprintf(stdout, "Wrote %s\n", unitPath)

	for _, args := range [][]string{
		{"--user", "daemon-reload"},
		{"--user", "enable", "--now", supervisorServiceName},
	} {
		cmd := exec.Command("systemctl", args...) // #nosec G204 -- every argument is one of the constants above
		cmd.Stdout = stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
		}
	}
	fmt.Fprintf(stdout, "\nService started. Logs: %s\n", logFile)
	fmt.Fprintf(stdout, "Status: systemctl --user status %s\n", supervisorServiceName)
	return nil
}

func launchctlPlistCommand(verb, plistPath string) *exec.Cmd {
	return exec.Command("launchctl", verb, "-w", plistPath) // #nosec G204 -- fixed binary; verb is load or unload, and plistPath is a fixed name under the user's LaunchAgents directory
}

func supervisorInstallLaunchd(executable string, listenArgs []string, logFile string, stdout io.Writer) error {
	plistPath, err := supervisorLaunchdPlistPath()
	if err != nil {
		return err
	}
	if err := safefs.MkdirPrivate(filepath.Dir(plistPath)); err != nil {
		return fmt.Errorf("create LaunchAgents dir: %w", err)
	}

	// Build <array> of <string> elements for ProgramArguments.
	programArgs := append([]string{executable, "listen"}, listenArgs...)
	var argElems strings.Builder
	for _, a := range programArgs {
		argElems.WriteString("\t\t<string>")
		argElems.WriteString(plistEscapeXML(a))
		argElems.WriteString("</string>\n")
	}

	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
%s	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`, supervisorLaunchdLabel, argElems.String(), plistEscapeXML(logFile), plistEscapeXML(logFile))

	if err := safefs.WritePrivate(plistPath, []byte(plist)); err != nil {
		return fmt.Errorf("write plist: %w", err)
	}
	fmt.Fprintf(stdout, "Wrote %s\n", plistPath)

	// Unload first in case an old version is loaded.
	unload := launchctlPlistCommand("unload", plistPath)
	_ = unload.Run()

	load := launchctlPlistCommand("load", plistPath)
	load.Stdout = stdout
	load.Stderr = os.Stderr
	if err := load.Run(); err != nil {
		return fmt.Errorf("launchctl load: %w", err)
	}
	fmt.Fprintf(stdout, "\nService started. Logs: %s\n", logFile)
	fmt.Fprintf(stdout, "Status: launchctl list %s\n", supervisorLaunchdLabel)
	return nil
}

func supervisorUninstall(stdout io.Writer) error {
	switch runtime.GOOS {
	case "linux":
		return supervisorUninstallSystemd(stdout)
	case "darwin":
		return supervisorUninstallLaunchd(stdout)
	default:
		return fmt.Errorf("supervisor uninstall is not supported on %s", runtime.GOOS)
	}
}

func supervisorUninstallSystemd(stdout io.Writer) error {
	cmd := exec.Command("systemctl", "--user", "disable", "--now", supervisorServiceName)
	cmd.Stdout = stdout
	cmd.Stderr = os.Stderr
	_ = cmd.Run() // best-effort; unit may not be loaded
	unitPath, err := supervisorSystemdUnitPath()
	if err != nil {
		return err
	}
	if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove unit file: %w", err)
	}
	exec.Command("systemctl", "--user", "daemon-reload").Run() //nolint
	fmt.Fprintln(stdout, "Service stopped and removed.")
	return nil
}

func supervisorUninstallLaunchd(stdout io.Writer) error {
	plistPath, err := supervisorLaunchdPlistPath()
	if err != nil {
		return err
	}
	unload := launchctlPlistCommand("unload", plistPath)
	unload.Stdout = stdout
	unload.Stderr = os.Stderr
	_ = unload.Run() // best-effort
	if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove plist: %w", err)
	}
	fmt.Fprintln(stdout, "Service stopped and removed.")
	return nil
}

func supervisorStatus(stdout io.Writer) error {
	switch runtime.GOOS {
	case "linux":
		cmd := exec.Command("systemctl", "--user", "status", supervisorServiceName)
		cmd.Stdout = stdout
		cmd.Stderr = os.Stderr
		_ = cmd.Run()
	case "darwin":
		cmd := exec.Command("launchctl", "list", supervisorLaunchdLabel)
		cmd.Stdout = stdout
		cmd.Stderr = os.Stderr
		_ = cmd.Run()
	default:
		fmt.Fprintf(stdout, "supervisor status is not supported on %s\n", runtime.GOOS)
	}
	return nil
}

// shelljoin builds a shell-safe ExecStart string by quoting arguments that
// contain spaces or shell metacharacters.
func shelljoin(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		if strings.ContainsAny(a, " \t\"'\\$`{}[]|&;<>()#~!") {
			a = "\"" + strings.ReplaceAll(a, "\"", "\\\"") + "\""
		}
		quoted[i] = a
	}
	return strings.Join(quoted, " ")
}

// plistEscapeXML escapes the five XML entities that can appear in plist string values.
func plistEscapeXML(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	s = strings.ReplaceAll(s, "'", "&apos;")
	return s
}

func runTree(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("tree", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", "", "relayfile server URL override")
	token := fs.String("token", "", "relayfile token override")
	pathFlag := fs.String("path", "/", "remote path to list")
	depth := fs.Int("depth", 1, "tree depth")
	jsonOutput := fs.Bool("json", false, "print the raw JSON response")
	noRetry := fs.Bool("no-retry", false, "fail immediately on 429/503 instead of retrying")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"server":   true,
		"token":    true,
		"path":     true,
		"depth":    true,
		"json":     false,
		"no-retry": false,
	})); err != nil {
		return err
	}
	if fs.NArg() > 2 {
		return fmt.Errorf("usage: %s tree [WORKSPACE] [PATH] [--depth N] [--json] [--no-retry]", programName())
	}

	remotePath := strings.TrimSpace(*pathFlag)
	var workspaceValue string
	switch fs.NArg() {
	case 0:
	case 1:
		arg := strings.TrimSpace(fs.Arg(0))
		if looksLikeRemotePathArg(arg) {
			remotePath = normalizeCLIPathArg(arg)
		} else {
			workspaceValue = arg
		}
	case 2:
		workspaceValue = strings.TrimSpace(fs.Arg(0))
		remotePath = strings.TrimSpace(fs.Arg(1))
	}
	commandClient, err := prepareWorkspaceCommandClient(workspaceValue, *server, *token, defaultInspectScopes)
	if err != nil {
		return err
	}
	commandClient.retryBusy = !*noRetry
	commandClient.retryNotices = stderr
	if remotePath == "" {
		remotePath = "/"
	}
	if *depth < 0 {
		return errors.New("depth must be greater than or equal to 0")
	}

	query := url.Values{}
	query.Set("path", remotePath)
	query.Set("depth", strconv.Itoa(*depth))
	body, _, err := commandClient.getWorkspaceBytes(context.Background(), func(workspaceID string) string {
		return fmt.Sprintf("/v1/workspaces/%s/fs/tree?%s", url.PathEscape(workspaceID), query.Encode())
	})
	if err != nil {
		return err
	}
	if _, err := upsertWorkspaceDetails(commandClient.record); err != nil {
		return err
	}
	if *jsonOutput {
		return writePrettyJSON(stdout, body)
	}

	var tree treeResponse
	if err := json.Unmarshal(body, &tree); err != nil {
		return err
	}
	if strings.TrimSpace(tree.Path) == "" {
		tree.Path = remotePath
	}
	fmt.Fprintf(stdout, "Tree %s\n", tree.Path)
	if len(tree.Entries) == 0 {
		fmt.Fprintln(stdout, "(empty)")
		return nil
	}
	for _, entry := range tree.Entries {
		entryType := strings.TrimSpace(entry.Type)
		if entryType == "" {
			entryType = "file"
		}
		fmt.Fprintf(stdout, "%-4s %s", entryType, entry.Path)
		if entry.Provider != "" {
			fmt.Fprintf(stdout, "  provider=%s", entry.Provider)
		}
		if entry.Size != nil {
			fmt.Fprintf(stdout, "  size=%d", *entry.Size)
		}
		if entry.Revision != "" {
			fmt.Fprintf(stdout, "  rev=%s", entry.Revision)
		}
		fmt.Fprintln(stdout)
	}
	if tree.NextCursor != nil && strings.TrimSpace(*tree.NextCursor) != "" {
		fmt.Fprintf(stdout, "next cursor: %s\n", strings.TrimSpace(*tree.NextCursor))
	}
	return nil
}

func looksLikeRemotePathArg(arg string) bool {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return false
	}
	if strings.HasPrefix(arg, "/") {
		return true
	}
	if _, ok := catalogWorkspaceID(arg); ok {
		return false
	}
	first, _, ok := strings.Cut(arg, "/")
	if !ok {
		return false
	}
	return knownRemoteRootSegment(first)
}

func normalizeCLIPathArg(arg string) string {
	arg = strings.TrimSpace(arg)
	if arg == "" || strings.HasPrefix(arg, "/") {
		return arg
	}
	return "/" + arg
}

func knownRemoteRootSegment(segment string) bool {
	segment = strings.Trim(strings.TrimSpace(segment), "/")
	if segment == "" {
		return false
	}
	switch segment {
	case "digests", ".skills", ".relay":
		return true
	}
	for _, entry := range fallbackIntegrationCatalog() {
		root := strings.Trim(strings.TrimSpace(entry.VFSRoot), "/")
		if root != "" && segment == root {
			return true
		}
		if dir := providerRootDir(entry.ID); dir != "" && segment == dir {
			return true
		}
	}
	switch segment {
	case "google-mail", "google-calendar", "jira", "confluence":
		return true
	default:
		return false
	}
}

func runRead(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", "", "relayfile server URL override")
	token := fs.String("token", "", "relayfile token override")
	output := fs.String("output", "-", "output file path or - for stdout")
	jsonOutput := fs.Bool("json", false, "print the raw JSON response")
	noRetry := fs.Bool("no-retry", false, "fail immediately on 429/503 instead of retrying")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"server":   true,
		"token":    true,
		"output":   true,
		"json":     false,
		"no-retry": false,
	})); err != nil {
		return err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return fmt.Errorf("usage: %s read [WORKSPACE] PATH [--output FILE] [--json] [--no-retry]", programName())
	}

	var workspaceValue string
	var remotePath string
	if fs.NArg() == 1 {
		remotePath = strings.TrimSpace(fs.Arg(0))
	} else {
		workspaceValue = strings.TrimSpace(fs.Arg(0))
		remotePath = strings.TrimSpace(fs.Arg(1))
	}
	commandClient, err := prepareWorkspaceCommandClient(workspaceValue, *server, *token, defaultInspectScopes)
	if err != nil {
		return err
	}
	commandClient.retryBusy = !*noRetry
	commandClient.retryNotices = stderr
	if remotePath == "" {
		return errors.New("path is required")
	}

	query := url.Values{}
	query.Set("path", remotePath)
	body, _, err := commandClient.getWorkspaceBytes(context.Background(), func(workspaceID string) string {
		return fmt.Sprintf("/v1/workspaces/%s/fs/file?%s", url.PathEscape(workspaceID), query.Encode())
	})
	if err != nil {
		return err
	}
	if _, err := upsertWorkspaceDetails(commandClient.record); err != nil {
		return err
	}
	if *jsonOutput {
		return writePrettyJSON(stdout, body)
	}

	var file readFileResponse
	if err := json.Unmarshal(body, &file); err != nil {
		return err
	}
	content := []byte(file.Content)
	if strings.EqualFold(strings.TrimSpace(file.Encoding), "base64") {
		decoded, err := base64.StdEncoding.DecodeString(file.Content)
		if err != nil {
			return fmt.Errorf("decode base64 content for %s: %w", remotePath, err)
		}
		content = decoded
	}
	if strings.TrimSpace(*output) == "" || strings.TrimSpace(*output) == "-" {
		_, err = stdout.Write(content)
		return err
	}
	outputPath := strings.TrimSpace(*output)
	if err := safefs.MkdirShared(filepath.Dir(outputPath)); err != nil {
		return err
	}
	return os.WriteFile(outputPath, content, 0o644) // #nosec G306 -- the user chose this destination with --output; like any download it follows their umask
}

func runSeed(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("seed", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", "", "relayfile server URL override")
	token := fs.String("token", "", "relayfile token override")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"server": true,
		"token":  true,
	})); err != nil {
		return err
	}
	if fs.NArg() > 2 {
		return fmt.Errorf("usage: %s seed [WORKSPACE] [DIR]", programName())
	}

	creds, err := loadCredentials()
	if err != nil {
		return err
	}
	tokenValue := resolveToken(*token, creds)
	client, err := newAPIClient(resolveServer(*server, creds), tokenValue)
	if err != nil {
		return err
	}

	workspaceID := ""
	dir := "."
	switch fs.NArg() {
	case 0:
		workspaceID, err = resolveWorkspaceIDWithToken("", tokenValue)
	case 1:
		workspaceID, err = resolveWorkspaceIDWithToken(fs.Arg(0), tokenValue)
	case 2:
		workspaceID, err = resolveWorkspaceIDWithToken(fs.Arg(0), tokenValue)
		dir = fs.Arg(1)
	}
	if err != nil {
		return err
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}

	files, err := collectSeedFiles(root, stdout)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		fmt.Fprintln(stdout, "No files to seed")
		return nil
	}

	var response bulkWriteResponse
	if err := client.postJSON(context.Background(), fmt.Sprintf("/v1/workspaces/%s/fs/bulk", url.PathEscape(workspaceID)), bulkWriteRequest{Files: files}, &response); err != nil {
		return err
	}
	if _, err := upsertWorkspace(workspaceID); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Seeded %d files", response.Written)
	if response.ErrorCount > 0 {
		fmt.Fprintf(stdout, " with %d errors", response.ErrorCount)
	}
	fmt.Fprintln(stdout)
	for _, item := range response.Errors {
		fmt.Fprintf(stdout, "%s: %s (%s)\n", item.Path, item.Message, item.Code)
	}
	return nil
}

func runExport(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", "", "relayfile server URL override")
	token := fs.String("token", "", "relayfile token override")
	format := fs.String("format", "json", "export format: tar, json, or patch")
	output := fs.String("output", "-", "output file path or - for stdout")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"server": true,
		"token":  true,
		"format": true,
		"output": true,
	})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: %s export [WORKSPACE] --format FORMAT [--output FILE]", programName())
	}

	workspaceValue := ""
	if fs.NArg() == 1 {
		workspaceValue = strings.TrimSpace(fs.Arg(0))
	}
	commandClient, err := prepareWorkspaceCommandClient(workspaceValue, *server, *token, defaultInspectScopes)
	if err != nil {
		return err
	}
	exportFormat := url.QueryEscape(strings.ToLower(strings.TrimSpace(*format)))
	body, _, err := commandClient.getWorkspaceBytes(context.Background(), func(workspaceID string) string {
		return fmt.Sprintf("/v1/workspaces/%s/fs/export?format=%s", url.PathEscape(workspaceID), exportFormat)
	})
	if err != nil {
		return err
	}
	if _, err := upsertWorkspaceDetails(commandClient.record); err != nil {
		return err
	}
	if strings.TrimSpace(*output) == "" || strings.TrimSpace(*output) == "-" {
		_, err = stdout.Write(body)
		return err
	}
	if err := safefs.MkdirShared(filepath.Dir(*output)); err != nil {
		return err
	}
	return os.WriteFile(*output, body, 0o644) // #nosec G306 -- the user chose this destination with --output; like any download it follows their umask
}

func runStatus(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", "", "relayfile server URL override")
	token := fs.String("token", "", "relayfile token override")
	jsonOutput := fs.Bool("json", false, "emit JSON")
	noRetry := fs.Bool("no-retry", false, "fail immediately on 429/503 instead of retrying")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"server":   true,
		"token":    true,
		"json":     false,
		"no-retry": false,
	})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: %s status [WORKSPACE] [--json] [--no-retry]", programName())
	}

	workspaceValue := ""
	if fs.NArg() == 1 {
		workspaceValue = strings.TrimSpace(fs.Arg(0))
	}
	commandClient, err := prepareWorkspaceCommandClient(workspaceValue, *server, *token, defaultInspectScopes)
	if err != nil {
		return err
	}
	commandClient.retryBusy = !*noRetry
	commandClient.retryNotices = stderr
	var status syncStatusResponse
	err = commandClient.getWorkspaceJSON(context.Background(), func(workspaceID string) string {
		return fmt.Sprintf("/v1/workspaces/%s/sync/status", url.PathEscape(workspaceID))
	}, &status)
	if err != nil {
		if isUnauthorizedAPIError(err) {
			return ErrCloudRefreshExpired
		}
		return err
	}
	var ingress *syncIngressStatusResponse
	if statusNeedsIngressDiagnostics(status) {
		var ingressStatus syncIngressStatusResponse
		// Best-effort diagnostics: a busy workspace should not delay status.
		if err := commandClient.getWorkspaceJSONOnce(context.Background(), func(workspaceID string) string {
			return fmt.Sprintf("/v1/workspaces/%s/sync/ingress", url.PathEscape(workspaceID))
		}, &ingressStatus); err == nil {
			ingress = &ingressStatus
		}
	}
	record, err := upsertWorkspaceDetails(commandClient.record)
	if err != nil {
		return err
	}
	workspaceID := commandClient.workspaceID
	persistedStallReason := readPersistedStallReason(record.LocalDir)
	snapshot := buildSyncStateSnapshot(status, workspaceID, defaultMountMode, defaultMountInterval, record.LocalDir, readDaemonPID(record.LocalDir), persistedStallReason)
	if *jsonOutput {
		return writeJSON(stdout, snapshot)
	}
	workspaceLabel := workspaceID
	if strings.TrimSpace(record.Name) != "" && record.Name != workspaceID {
		workspaceLabel = fmt.Sprintf("%s (%s)", workspaceID, record.Name)
	}
	fmt.Fprintf(stdout, "workspace %s   mode: %s   lag: %s\n", workspaceLabel, snapshot.Mode, formatLag(maxLagSeconds(status.Providers)))
	if mountStatus := operatorMountStatus(snapshot.Status); mountStatus != "" {
		fmt.Fprintf(stdout, "mount: %s\n", mountStatus)
	}
	if authLine := statusAuthLine(record.LocalDir, time.Now().UTC()); authLine != "" {
		fmt.Fprintln(stdout, authLine)
	}
	for _, provider := range status.Providers {
		lastEvent := "-"
		if hasNonEmptyString(provider.WatermarkTs) {
			lastEvent = humanizeRecentTime(strings.TrimSpace(*provider.WatermarkTs))
		}
		eventStatus, eventIdleSeconds := providerEventLiveness(provider, time.Now().UTC(), eventSilenceThreshold())
		line := fmt.Sprintf("  %-12s %-8s queue lag %s", provider.Provider, provider.Status, formatLag(provider.LagSeconds))
		if lastEvent != "-" {
			line += "   event " + eventStatus + "; last event " + lastEvent
		} else {
			line += "   event " + eventStatus
		}
		if provider.LastError != nil && strings.TrimSpace(*provider.LastError) != "" {
			line += "   last error: " + strings.TrimSpace(*provider.LastError)
		}
		if reason := syncProviderLagReason(provider, ingress); reason != "" {
			line += "   reason: " + reason
		}
		fmt.Fprintln(stdout, line)
		// Contract §7.4: warn when the webhook is unhealthy and the watermark
		// has fallen behind, so users know polling is the only thing keeping
		// the mirror current.
		if provider.WebhookHealthy != nil && !*provider.WebhookHealthy && provider.LagSeconds > 60 {
			fmt.Fprintf(stdout, "    %s webhook unhealthy — falling back to periodic sync (lag %s)\n",
				provider.Provider, formatLag(provider.LagSeconds))
		}
		switch eventStatus {
		case "silent":
			fmt.Fprintf(stdout, "    %s event feed silent for %s — queue lag %s only means no queued work\n",
				provider.Provider, formatLag(int(eventIdleSeconds)), formatLag(provider.LagSeconds))
		case "unverified":
			fmt.Fprintf(stdout, "    %s event feed liveness unverified — no valid provider event watermark has been recorded\n", provider.Provider)
		}
	}
	if record.LocalDir != "" {
		fmt.Fprintf(stdout, "\nlocal mirror: %s\n", record.LocalDir)
		fmt.Fprintln(stdout, daemonStatusLine(record))
	}
	if snapshot.Bootstrap != nil {
		phase := strings.ToLower(strings.TrimSpace(snapshot.Bootstrap.Phase))
		prefix := "bootstrapping"
		if phase == "stalled" {
			prefix = "bootstrap stalled"
		}
		line := "\n" + prefix + ": " + formatBootstrapFileProgress(snapshot.Bootstrap)
		if started := strings.TrimSpace(snapshot.Bootstrap.StartedAt); started != "" {
			line += " (started " + humanizeRecentTime(started) + ")"
		}
		fmt.Fprintln(stdout, line)
		if snapshot.Bootstrap.DirectoriesPending > 0 {
			fmt.Fprintf(stdout, "  directories pending: %d\n", snapshot.Bootstrap.DirectoriesPending)
		}
		if currentPath := strings.TrimSpace(snapshot.Bootstrap.CurrentPath); currentPath != "" {
			fmt.Fprintf(stdout, "  current path: %s (page offset %d)\n", currentPath, snapshot.Bootstrap.PageOffset)
		}
		if phase == "stalled" {
			reason := firstNonBlank(snapshot.Bootstrap.Reason, persistedStallReason)
			if reason != "" {
				fmt.Fprintf(stdout, "  reason: %s\n", reason)
			}
		}
	} else if persistedStallReason != "" {
		fmt.Fprintf(stdout, "\nstall: %s\n", persistedStallReason)
	}
	fmt.Fprintf(stdout, "\npending writebacks: %d    conflicts: %d    denied: %d\n", snapshot.PendingWriteback, snapshot.PendingConflicts, snapshot.DeniedPaths)
	return nil
}

func operatorMountStatus(status string) string {
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "ready" {
		return "healthy"
	}
	return status
}

func formatBootstrapFileProgress(bootstrap *syncStateBootstrap) string {
	if bootstrap == nil {
		return "0 files synced"
	}
	if bootstrap.FilesTotal > 0 {
		return fmt.Sprintf("%d/%d files", bootstrap.FilesSynced, bootstrap.FilesTotal)
	}
	return fmt.Sprintf("%d files synced (authoritative total unavailable)", bootstrap.FilesSynced)
}

func readPersistedStallReason(localDir string) string {
	if localDir == "" {
		return ""
	}
	payload, err := safefs.ReadUnder(localDir, ".relay", "state.json")
	if err != nil {
		return ""
	}
	var snapshot syncStateFile
	if err := json.Unmarshal(payload, &snapshot); err != nil {
		return ""
	}
	return strings.TrimSpace(snapshot.StallReason)
}

func statusAuthLine(localDir string, now time.Time) string {
	if line := daemonCredentialFreshnessAuthLine(localDir); line != "" {
		return line
	}
	return cloudCredentialAuthLine(now)
}

func daemonCredentialFreshnessAuthLine(localDir string) string {
	state, ok := readDaemonPIDState(localDir)
	if !ok || strings.TrimSpace(state.StartedAt) == "" {
		return ""
	}
	startedAt, ok := parseRFC3339(state.StartedAt)
	if !ok {
		return ""
	}
	credentialPaths := []string{credentialsPath()}
	// A machine with no resolvable home has no canonical session to compare
	// against; the freshness hint is advisory, so drop it rather than fail.
	if agentRelayAuth, err := agentRelayCloudAuthPath(); err == nil {
		credentialPaths = append(credentialPaths, agentRelayAuth)
	}
	latest, ok := latestCredentialModTime(credentialPaths...)
	if ok && latest.After(startedAt) {
		return "auth: daemon predates last login - restart the daemon"
	}
	return ""
}

func latestCredentialModTime(paths ...string) (time.Time, bool) {
	var latest time.Time
	found := false
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if !found || info.ModTime().After(latest) {
			latest = info.ModTime()
			found = true
		}
	}
	return latest, found
}

func cloudCredentialAuthLine(now time.Time) string {
	if _, err := cloudCredentialsFromAgentRelay(); err != nil {
		return "auth: agent-relay session unavailable - run 'agent-relay cloud login'"
	}
	return "auth: agent-relay session ok"
}

func formatAuthDuration(d time.Duration) string {
	if d <= 0 {
		return "0m"
	}
	minutes := int((d + time.Minute - time.Nanosecond) / time.Minute)
	if minutes < 1 {
		return "<1m"
	}
	return fmt.Sprintf("%dm", minutes)
}

func isUnauthorizedAPIError(err error) bool {
	var apiErr *apiError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized
}

func runStop(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: %s stop [WORKSPACE]", programName())
	}
	record, err := resolveWorkspaceRecord(firstArg(fs))
	if err != nil {
		return err
	}
	return stopWorkspaceMountDaemons(record, stdout, false)
}

// runRestart stops a running daemon (if any) and starts a fresh background
// mount using the workspace's recorded localDir. This is the operationally
// correct way to recover from a stalled daemon: the new daemon's initial
// recursive walk re-subscribes to every directory in the mirror, which is
// what the watcher needs after a sync-down created new nested subtrees
// (see watcher.go addDirRecursive).
//
// Forwarded flags: any flag accepted by `mount` can be passed after the
// workspace name and is propagated to the start phase. The restart always
// runs in `--background` mode (the natural default for a long-running
// mount); pass `--foreground` to override and run attached.
func runRestart(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("restart", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	foreground := fs.Bool("foreground", false, "run the restarted mount in the foreground instead of detaching")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"foreground": false,
	})); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(stdout, "usage: %s restart [WORKSPACE] [--foreground]\n", programName())
			return nil
		}
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: %s restart [WORKSPACE] [--foreground]", programName())
	}

	record, err := resolveWorkspaceRecord(firstArg(fs))
	if err != nil {
		return err
	}
	// Reject workspaces that have no recorded local mirror — passing an
	// empty positional `localDir` to runMount would cause it to fall back
	// to `"."` and mirror into the caller's current working directory.
	localDir := strings.TrimSpace(record.LocalDir)
	if localDir == "" {
		return fmt.Errorf(
			"workspace %s has no recorded local mirror directory; run "+
				"`relayfile start %s <LOCAL_DIR>` first to register one",
			record.Name, record.Name,
		)
	}

	// Stop the current daemon if it's running. Tolerate "not running" so
	// `restart` works as a safe "ensure running" verb.
	if err := stopWorkspaceMountDaemons(record, stdout, true); err != nil {
		return err
	}

	// Start the new daemon. Default is --background; --foreground overrides.
	mountArgs := []string{record.Name, localDir}
	if !*foreground {
		mountArgs = append(mountArgs, "--background")
	}
	return runMount(mountArgs)
}

// isProcessAlreadyGone reports whether a signal-delivery failure means the
// target process has already exited. Treats both `os.ErrProcessDone` (the
// modern Go check) and `syscall.ESRCH` (raw signal failure) as "gone".
func isProcessAlreadyGone(err error) bool {
	return errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH)
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = process.Signal(syscall.Signal(0))
	return err == nil || !isProcessAlreadyGone(err)
}

// waitForDaemonExit polls the pid file and the process itself, returning
// nil once both have gone away. The pid-file check covers the clean-exit
// case (the daemon's `defer os.Remove(pidFile)` runs). The process check
// covers the case where the pid file lingers — for example if the daemon
// was SIGKILL'd by something else after we sent SIGTERM.
//
// Returns an error only if the deadline is reached with the daemon still
// alive AND the pid file still pointing at it. The default deadline (5s)
// is generous: a healthy daemon shuts down in <100ms on every platform.
func waitForDaemonExit(localDir string, oldPid int, timeout time.Duration) error {
	const pollInterval = 50 * time.Millisecond
	deadline := time.Now().Add(timeout)
	for {
		pidNow := readDaemonPID(localDir)
		// Pid file gone, or it's been claimed by a different pid (which
		// shouldn't happen mid-restart but is harmless if it does).
		if pidNow == 0 || pidNow != oldPid {
			return nil
		}
		// Process check: signal 0 reports liveness without delivering anything.
		if process, perr := os.FindProcess(oldPid); perr == nil {
			if serr := process.Signal(syscall.Signal(0)); serr != nil {
				// Signal 0 failed — process is gone even if the pid file lingered.
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon still alive after %s", timeout)
		}
		time.Sleep(pollInterval)
	}
}

func runLogs(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lines := fs.Int("lines", 40, "number of lines to print")
	if err := fs.Parse(normalizeFlagArgs(args, map[string]bool{
		"lines": true,
	})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("usage: %s logs [WORKSPACE] [--lines N]", programName())
	}
	record, err := resolveWorkspaceRecord(firstArg(fs))
	if err != nil {
		return err
	}
	payload, err := safefs.ReadUnder(record.LocalDir, ".relay", "mount.log")
	if err != nil {
		return err
	}
	linesOut := strings.Split(strings.TrimRight(string(payload), "\n"), "\n")
	if *lines > 0 && len(linesOut) > *lines {
		linesOut = linesOut[len(linesOut)-*lines:]
	}
	for _, line := range linesOut {
		fmt.Fprintln(stdout, line)
	}
	return nil
}

// openBrowser opens a link returned by the server. The platform openers also
// launch files and registered applications, so only absolute web URLs pass.
func openBrowser(targetURL string) error {
	parsed, err := url.Parse(targetURL)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return errors.New("refusing to open a link that is not an http(s) URL")
	}
	targetURL = parsed.String()
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", targetURL).Start() // #nosec G204 -- fixed binary; the argument was checked above to be an http(s) URL
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL).Start() // #nosec G204 -- fixed binary; the argument was checked above to be an http(s) URL
	default:
		return exec.Command("xdg-open", targetURL).Start() // #nosec G204 -- fixed binary; the argument was checked above to be an http(s) URL
	}
}

func newAPIClient(server, token string) (*apiClient, error) {
	server = strings.TrimSpace(server)
	token = strings.TrimSpace(token)
	if server == "" {
		server = defaultServerURL
	}
	if token == "" {
		return nil, errors.New("token is required; set RELAYFILE_TOKEN or pass --token")
	}
	return &apiClient{
		baseURL:    strings.TrimRight(server, "/"),
		token:      token,
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}, nil
}

func (c *apiClient) getJSON(ctx context.Context, path string, out any) error {
	body, _, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if out == nil || len(body) == 0 {
		return nil
	}
	return json.Unmarshal(body, out)
}

func (c *apiClient) postJSON(ctx context.Context, path string, input, out any) error {
	bodyBytes, err := json.Marshal(input)
	if err != nil {
		return err
	}
	body, _, err := c.do(ctx, http.MethodPost, path, bodyBytes)
	if err != nil {
		return err
	}
	if out == nil || len(body) == 0 {
		return nil
	}
	return json.Unmarshal(body, out)
}

func (c *apiClient) deleteJSON(ctx context.Context, path string, ifMatch string, out any) error {
	body, _, err := c.doWithHeaders(ctx, http.MethodDelete, path, nil, map[string]string{
		"If-Match": ifMatch,
	})
	if err != nil {
		return err
	}
	if out == nil || len(body) == 0 {
		return nil
	}
	return json.Unmarshal(body, out)
}

func (c *apiClient) getBytes(ctx context.Context, path string) ([]byte, string, error) {
	return c.do(ctx, http.MethodGet, path, nil)
}

func (c *apiClient) do(ctx context.Context, method, path string, body []byte) ([]byte, string, error) {
	return c.doWithHeaders(ctx, method, path, body, nil)
}

func (c *apiClient) doWithHeaders(ctx context.Context, method, path string, body []byte, headers map[string]string) ([]byte, string, error) {
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-Correlation-Id", correlationID())
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		if strings.TrimSpace(value) != "" {
			req.Header.Set(key, value)
		}
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return payload, resp.Header.Get("Content-Type"), nil
	}

	var errPayload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		// Cloud's Next.js routes typically return `{ error, code }` rather
		// than `{ message, code }`. Accept either so commands that hit
		// either shape (e.g. adopt vs. join) produce consistent messages
		// instead of falling through to the raw JSON blob.
		Error string `json:"error"`
	}
	if len(payload) > 0 {
		_ = json.Unmarshal(payload, &errPayload)
	}
	if errPayload.Code == "" {
		switch errPayload.Error {
		case "unknown_provider", "already_connected", "upstream_unavailable":
			errPayload.Code = errPayload.Error
		}
	}
	if errPayload.Message == "" {
		errPayload.Message = errPayload.Error
	}
	if errPayload.Message == "" {
		errPayload.Message = strings.TrimSpace(string(payload))
	}
	return nil, "", &apiError{
		StatusCode: resp.StatusCode,
		Code:       errPayload.Code,
		Message:    errPayload.Message,
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
	}
}

func writePrettyJSON(stdout io.Writer, body []byte) error {
	var out bytes.Buffer
	if err := json.Indent(&out, body, "", "  "); err != nil {
		_, writeErr := stdout.Write(body)
		return writeErr
	}
	out.WriteByte('\n')
	_, err := stdout.Write(out.Bytes())
	return err
}

func collectSeedFiles(root string, stdout io.Writer) ([]bulkWriteFile, error) {
	paths, err := collectSeedPaths(root)
	if err != nil {
		return nil, err
	}
	files := make([]bulkWriteFile, 0, len(paths))
	for idx, path := range paths {
		content, err := os.ReadFile(path) // #nosec G304 -- a regular file found by walking the directory the user asked to seed
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil, err
		}
		entry := bulkWriteFile{
			Path:        "/" + filepath.ToSlash(rel),
			ContentType: detectContentType(path, content),
		}
		if utf8.Valid(content) {
			entry.Content = string(content)
		} else {
			entry.Content = base64.StdEncoding.EncodeToString(content)
			entry.Encoding = "base64"
		}
		files = append(files, entry)
		if stdout != nil {
			fmt.Fprintf(stdout, "\rSeeding %d/%d files...", idx+1, len(paths))
		}
	}
	if stdout != nil && len(paths) > 0 {
		fmt.Fprintln(stdout)
	}
	return files, nil
}

func collectSeedPaths(root string) ([]string, error) {
	paths := make([]string, 0)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		paths = append(paths, path)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	return paths, nil
}

func detectContentType(path string, content []byte) string {
	extType := strings.TrimSpace(mime.TypeByExtension(strings.ToLower(filepath.Ext(path))))
	if extType != "" {
		return extType
	}
	if len(content) == 0 {
		return "application/octet-stream"
	}
	return http.DetectContentType(content)
}

func promptLine(stdin io.Reader, stdout io.Writer, prompt string) (string, error) {
	if _, err := io.WriteString(stdout, prompt); err != nil {
		return "", err
	}
	reader := bufio.NewReader(stdin)
	value, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(value), nil
}

func configDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return configDirName
	}
	return filepath.Join(home, configDirName)
}

func credentialsPath() string {
	return filepath.Join(configDir(), "credentials.json")
}

func cloudCredentialsPath() string {
	return filepath.Join(configDir(), "cloud-credentials.json")
}

func relayIntegrationBindingsPath() string {
	return filepath.Join(configDir(), "bindings.json")
}

func listRelayIntegrationBindings() ([]relayIntegrationBinding, error) {
	relayIntegrationBindingsMu.Lock()
	defer relayIntegrationBindingsMu.Unlock()
	return readRelayIntegrationBindings()
}

func readRelayIntegrationBindings() ([]relayIntegrationBinding, error) {
	payload, err := os.ReadFile(relayIntegrationBindingsPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []relayIntegrationBinding{}, nil
		}
		return nil, err
	}
	var store relayIntegrationBindingStore
	if err := json.Unmarshal(payload, &store); err == nil && len(payload) > 0 && payload[0] == '{' {
		if store.Bindings == nil {
			return []relayIntegrationBinding{}, nil
		}
		return store.Bindings, nil
	}
	var bindings []relayIntegrationBinding
	if err := json.Unmarshal(payload, &bindings); err != nil {
		return nil, fmt.Errorf("parse relay integration bindings: %w", err)
	}
	return bindings, nil
}

func writeRelayIntegrationBindings(bindings []relayIntegrationBinding) error {
	sort.SliceStable(bindings, func(i, j int) bool {
		if bindings[i].Provider == bindings[j].Provider {
			return bindings[i].PathGlob < bindings[j].PathGlob
		}
		return bindings[i].Provider < bindings[j].Provider
	})
	payload, err := json.MarshalIndent(relayIntegrationBindingStore{Bindings: bindings}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeFileAtomically(relayIntegrationBindingsPath(), payload, 0o600)
}

func pathGlobMatchesAny(pathGlob string, candidates []string) bool {
	for _, candidate := range candidates {
		if pathGlob == candidate {
			return true
		}
	}
	return false
}

func fallbackUnbindPathGlobsForNativeResource(provider string) []string {
	switch provider {
	case "slack":
		return []string{"/slack/channels/**", "/slack/channels/*/**"}
	case "telegram":
		return []string{"/telegram/chats/**", "/telegram/chats/*/**"}
	case "linear":
		return []string{"/linear/teams/*"}
	default:
		return nil
	}
}

func delegatedCredentialsPath() string {
	return filepath.Join(configDir(), "delegated-credentials.json")
}

type integrationBindPathResolution struct {
	PathGlob string
	Warning  string
}

type integrationContainerResolver struct {
	Provider       string
	Root           string
	Container      string
	Aliases        []string
	StripSigils    string
	DirectoryGlob  bool
	DirectID       func(string) bool
	AdditionalKeys func(map[string]any) []string
}

func resolveIntegrationBindPathGlob(provider, resource string) (integrationBindPathResolution, error) {
	resource = strings.TrimSpace(resource)
	if resource == "" {
		return integrationBindPathResolution{}, errors.New("PATH_GLOB/resource is required")
	}
	if strings.HasPrefix(resource, "/") {
		return integrationBindPathResolution{PathGlob: resource}, nil
	}

	switch provider {
	case "github":
		return resolveGitHubBindPathGlob(resource)
	case "slack":
		return resolveContainerBindPathGlob(resource, integrationContainerResolver{
			Provider:      "slack",
			Root:          "/slack",
			Container:     "channels",
			Aliases:       []string{"by-name"},
			StripSigils:   "#",
			DirectoryGlob: true,
			DirectID: func(value string) bool {
				return len(value) >= 6 && strings.IndexFunc(value, func(r rune) bool {
					return !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
				}) < 0
			},
		})
	case "telegram":
		return resolveContainerBindPathGlob(resource, integrationContainerResolver{
			Provider:      "telegram",
			Root:          "/telegram",
			Container:     "chats",
			Aliases:       []string{"by-title", "by-username"},
			StripSigils:   "@",
			DirectoryGlob: true,
			DirectID: func(value string) bool {
				trimmed := strings.TrimPrefix(value, "-")
				return trimmed != "" && strings.IndexFunc(trimmed, func(r rune) bool {
					return r < '0' || r > '9'
				}) < 0
			},
		})
	case "linear":
		return resolveContainerBindPathGlob(resource, integrationContainerResolver{
			Provider:      "linear",
			Root:          "/linear",
			Container:     "teams",
			Aliases:       []string{"by-name"},
			StripSigils:   "",
			DirectoryGlob: false,
			DirectID: func(value string) bool {
				return isUUIDLike(value) || strings.HasPrefix(strings.ToLower(value), "team")
			},
			AdditionalKeys: func(row map[string]any) []string {
				return []string{stringField(row, "key"), stringField(row, "team_key")}
			},
		})
	default:
		return integrationBindPathResolution{}, fmt.Errorf("PATH_GLOB must start with /; provider %q has no native resource resolver", provider)
	}
}

func resolveGitHubBindPathGlob(resource string) (integrationBindPathResolution, error) {
	parts := strings.Split(strings.Trim(resource, "/"), "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return integrationBindPathResolution{}, errors.New("github resource must be owner/repo or an explicit /-prefixed path glob")
	}
	return integrationBindPathResolution{
		PathGlob: path.Join("/github/repos", url.PathEscape(parts[0]), url.PathEscape(parts[1]), "**"),
	}, nil
}

func resolveContainerBindPathGlob(resource string, cfg integrationContainerResolver) (integrationBindPathResolution, error) {
	native := strings.TrimSpace(resource)
	lookup := strings.Trim(native, " \t\r\n")
	if cfg.StripSigils != "" {
		lookup = strings.TrimLeft(lookup, cfg.StripSigils)
	}
	if lookup == "" {
		return integrationBindPathResolution{}, fmt.Errorf("%s resource is empty after trimming sigils", cfg.Provider)
	}

	if cfg.DirectID != nil && cfg.DirectID(lookup) {
		if canonical, ok := resolveContainerResourceByID(cfg, lookup); ok {
			return integrationBindPathResolution{PathGlob: canonicalPathToBindGlob(canonical, cfg)}, nil
		}
		if cfg.DirectoryGlob {
			return integrationBindPathResolution{
				PathGlob: path.Join(cfg.Root, cfg.Container, encodeVFSPathSegment(lookup), "**"),
				Warning: fmt.Sprintf("could not find %s resource %q in the active mount; bound %s and it may miss id-slug paths until the mount index is available",
					cfg.Provider, native, path.Join(cfg.Root, cfg.Container, encodeVFSPathSegment(lookup), "**")),
			}, nil
		}
		return integrationBindPathResolution{PathGlob: path.Join(cfg.Root, cfg.Container, encodeVFSPathSegment(lookup)+".json")}, nil
	}

	if canonical, ok := resolveContainerResourceByAliasOrIndex(cfg, lookup); ok {
		return integrationBindPathResolution{PathGlob: canonicalPathToBindGlob(canonical, cfg)}, nil
	}

	fallback := unresolvedContainerFallbackGlob(cfg)
	return integrationBindPathResolution{
		PathGlob: fallback,
		Warning: fmt.Sprintf("could not resolve %s resource %q from the active mount; bound fallback glob %s, which may match more than the requested resource",
			cfg.Provider, native, fallback),
	}, nil
}

func resolveContainerResourceByID(cfg integrationContainerResolver, id string) (string, bool) {
	if canonical, ok := findContainerIndexCanonical(cfg, func(row map[string]any) bool {
		return stringEqualFold(stringField(row, "id"), id) || stringEqualFold(stringField(row, "objectId"), id)
	}); ok {
		return canonical, true
	}
	return findMountedContainerEntry(cfg, id)
}

func resolveContainerResourceByAliasOrIndex(cfg integrationContainerResolver, name string) (string, bool) {
	slug := slugifyNativeResource(name)
	for _, alias := range cfg.Aliases {
		aliasDir := path.Join(cfg.Root, cfg.Container, alias)
		if canonical, ok := readAliasCanonicalPath(path.Join(aliasDir, slug+".json")); ok {
			return canonical, true
		}
		if canonical, ok := scanAliasCanonicalPath(aliasDir, slug); ok {
			return canonical, true
		}
		if alias == "by-username" {
			if canonical, ok := readAliasCanonicalPath(path.Join(aliasDir, strings.TrimPrefix(slug, "@")+".json")); ok {
				return canonical, true
			}
		}
	}
	if canonical, ok := findContainerIndexCanonical(cfg, func(row map[string]any) bool {
		keys := []string{
			stringField(row, "title"),
			stringField(row, "name"),
			stringField(row, "username"),
			stringField(row, "id"),
		}
		if cfg.AdditionalKeys != nil {
			keys = append(keys, cfg.AdditionalKeys(row)...)
		}
		for _, key := range keys {
			if key == "" {
				continue
			}
			if stringEqualFold(key, name) || slugifyNativeResource(key) == slug {
				return true
			}
		}
		return false
	}); ok {
		return canonical, true
	}
	if cfg.Provider == "linear" {
		return scanLinearTeamFiles(name)
	}
	return "", false
}

func scanAliasCanonicalPath(aliasDirRemotePath, slug string) (string, bool) {
	record, ok := activeWorkspaceRecordForMountResolution()
	if !ok || strings.TrimSpace(record.LocalDir) == "" {
		return "", false
	}
	aliasDir := filepath.Join(record.LocalDir, filepath.FromSlash(strings.TrimPrefix(aliasDirRemotePath, "/")))
	entries, err := os.ReadDir(aliasDir)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".json") && (name == slug+".json" || strings.HasPrefix(name, slug+"__")) {
			if canonical, ok := readAliasCanonicalPath(path.Join(aliasDirRemotePath, name)); ok {
				return canonical, true
			}
		}
	}
	return "", false
}

func findContainerIndexCanonical(cfg integrationContainerResolver, match func(map[string]any) bool) (string, bool) {
	rows, ok := readIndexRows(path.Join(cfg.Root, cfg.Container, "_index.json"))
	if !ok {
		return "", false
	}
	for _, row := range rows {
		if !match(row) {
			continue
		}
		if canonical := stringField(row, "canonicalPath"); canonical != "" {
			return canonical, true
		}
		if p := stringField(row, "path"); p != "" {
			return p, true
		}
		if id := stringField(row, "id"); id != "" {
			return findMountedContainerEntry(cfg, id)
		}
	}
	return "", false
}

func readAliasCanonicalPath(remotePath string) (string, bool) {
	var payload map[string]any
	if !readMountedJSON(remotePath, &payload) {
		return "", false
	}
	for _, key := range []string{"canonicalPath", "path", "targetPath"} {
		if value := stringField(payload, key); value != "" {
			return value, true
		}
	}
	if id := stringField(payload, "id"); id != "" {
		if strings.Contains(remotePath, "/slack/channels/") {
			return findMountedContainerEntry(integrationContainerResolver{Root: "/slack", Container: "channels", DirectoryGlob: true}, id)
		}
		if strings.Contains(remotePath, "/telegram/chats/") {
			return findMountedContainerEntry(integrationContainerResolver{Root: "/telegram", Container: "chats", DirectoryGlob: true}, id)
		}
		if strings.Contains(remotePath, "/linear/teams/") {
			return path.Join("/linear/teams", encodeVFSPathSegment(id)+".json"), true
		}
	}
	return "", false
}

func readIndexRows(remotePath string) ([]map[string]any, bool) {
	var raw any
	if !readMountedJSON(remotePath, &raw) {
		return nil, false
	}
	switch value := raw.(type) {
	case []any:
		return mapsFromArray(value), true
	case map[string]any:
		if rows, ok := value["rows"].([]any); ok {
			return mapsFromArray(rows), true
		}
	}
	return nil, false
}

func mapsFromArray(values []any) []map[string]any {
	rows := make([]map[string]any, 0, len(values))
	for _, value := range values {
		if row, ok := value.(map[string]any); ok {
			rows = append(rows, row)
		}
	}
	return rows
}

func findMountedContainerEntry(cfg integrationContainerResolver, id string) (string, bool) {
	record, ok := activeWorkspaceRecordForMountResolution()
	if !ok || strings.TrimSpace(record.LocalDir) == "" {
		return "", false
	}
	dir := filepath.Join(record.LocalDir, filepath.FromSlash(strings.TrimPrefix(path.Join(cfg.Root, cfg.Container), "/")))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	encodedID := encodeVFSPathSegment(id)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "by-") || name == "_index.json" {
			continue
		}
		if cfg.DirectoryGlob {
			if entry.IsDir() && (name == encodedID || strings.HasPrefix(name, encodedID+"__")) {
				return path.Join(cfg.Root, cfg.Container, name), true
			}
			continue
		}
		if !entry.IsDir() && name == encodedID+".json" {
			return path.Join(cfg.Root, cfg.Container, name), true
		}
	}
	return "", false
}

func scanLinearTeamFiles(resource string) (string, bool) {
	record, ok := activeWorkspaceRecordForMountResolution()
	if !ok || strings.TrimSpace(record.LocalDir) == "" {
		return "", false
	}
	dir := filepath.Join(record.LocalDir, "linear", "teams")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	slug := slugifyNativeResource(resource)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, "by-") || !strings.HasSuffix(name, ".json") || name == "_index.json" {
			continue
		}
		var payload map[string]any
		if !readMountedJSON(path.Join("/linear/teams", name), &payload) {
			continue
		}
		recordPayload, _ := payload["payload"].(map[string]any)
		keys := []string{
			stringField(payload, "id"),
			stringField(payload, "key"),
			stringField(payload, "name"),
			stringField(recordPayload, "id"),
			stringField(recordPayload, "key"),
			stringField(recordPayload, "name"),
		}
		for _, key := range keys {
			if key != "" && (stringEqualFold(key, resource) || slugifyNativeResource(key) == slug) {
				return path.Join("/linear/teams", name), true
			}
		}
	}
	return "", false
}

func canonicalPathToBindGlob(canonical string, cfg integrationContainerResolver) string {
	clean := "/" + strings.TrimLeft(strings.TrimSpace(canonical), "/")
	clean = path.Clean(clean)
	if cfg.DirectoryGlob {
		parts := strings.Split(strings.Trim(clean, "/"), "/")
		if len(parts) >= 3 && "/"+parts[0] == cfg.Root && parts[1] == cfg.Container {
			return path.Join(cfg.Root, cfg.Container, parts[2], "**")
		}
		if strings.HasSuffix(clean, "/meta.json") {
			return path.Join(path.Dir(clean), "**")
		}
		return path.Join(clean, "**")
	}
	return clean
}

func unresolvedContainerFallbackGlob(cfg integrationContainerResolver) string {
	if cfg.DirectoryGlob {
		return path.Join(cfg.Root, cfg.Container, "**")
	}
	return path.Join(cfg.Root, cfg.Container, "*")
}

func readMountedJSON(remotePath string, out any) bool {
	record, ok := activeWorkspaceRecordForMountResolution()
	if !ok || strings.TrimSpace(record.LocalDir) == "" {
		return false
	}
	payload, err := safefs.ReadUnder(record.LocalDir, filepath.FromSlash(strings.TrimPrefix(remotePath, "/")))
	if err != nil {
		return false
	}
	return json.Unmarshal(payload, out) == nil
}

var (
	activeWorkspaceRecordCache     workspaceRecord
	activeWorkspaceRecordCacheOK   bool
	activeWorkspaceRecordCacheOnce sync.Once
)

func activeWorkspaceRecordForMountResolution() (workspaceRecord, bool) {
	activeWorkspaceRecordCacheOnce.Do(func() {
		creds, _ := loadCredentials()
		name, _ := activeWorkspaceName(resolveToken("", creds))
		if strings.TrimSpace(name) == "" {
			return
		}
		if record, ok := workspaceRecordByName(name); ok {
			activeWorkspaceRecordCache = record
			activeWorkspaceRecordCacheOK = true
			return
		}
		if record, ok := workspaceRecordByID(name); ok {
			activeWorkspaceRecordCache = record
			activeWorkspaceRecordCacheOK = true
			return
		}
	})
	return activeWorkspaceRecordCache, activeWorkspaceRecordCacheOK
}

func resetActiveWorkspaceRecordForMountResolutionCache() {
	activeWorkspaceRecordCache = workspaceRecord{}
	activeWorkspaceRecordCacheOK = false
	activeWorkspaceRecordCacheOnce = sync.Once{}
}

func stringField(record map[string]any, key string) string {
	if record == nil {
		return ""
	}
	value, ok := record[key]
	if !ok || value == nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case json.Number:
		return strings.TrimSpace(typed.String())
	default:
		return strings.TrimSpace(fmt.Sprint(typed))
	}
}

func stringEqualFold(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func slugifyNativeResource(value string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func encodeVFSPathSegment(value string) string {
	return url.PathEscape(strings.TrimSpace(value))
}

func isUUIDLike(value string) bool {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) == 36 {
		for i := 0; i < len(trimmed); i++ {
			r := rune(trimmed[i])
			if i == 8 || i == 13 || i == 18 || i == 23 {
				if r != '-' {
					return false
				}
				continue
			}
			if !isHexRune(r) {
				return false
			}
		}
		return true
	}
	if len(trimmed) == 32 {
		for i := 0; i < len(trimmed); i++ {
			r := rune(trimmed[i])
			if !isHexRune(r) {
				return false
			}
		}
		return true
	}
	return false
}

func isHexRune(r rune) bool {
	return r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F'
}

func delegatedCredentialsPathForRequest(workspaceValue string, scopes []string) string {
	workspaceKey := workspaceShardKey(workspaceValue)
	scopeKey := delegatedCredentialsScopeKey(scopes)
	return filepath.Join(configDir(), "delegated", workspaceKey, scopeKey+".json")
}

func delegatedCredentialsRawPathForRequest(workspaceValue string, scopes []string) string {
	workspaceKey := rawWorkspaceShardKey(workspaceValue)
	scopeKey := delegatedCredentialsScopeKey(scopes)
	return filepath.Join(configDir(), "delegated", workspaceKey, scopeKey+".json")
}

func workspaceShardKey(workspaceValue string) string {
	workspaceValue = canonicalWorkspaceShardValue(workspaceValue)
	sum := sha256.Sum256([]byte(workspaceValue))
	return hex.EncodeToString(sum[:])[:24]
}

func rawWorkspaceShardKey(workspaceValue string) string {
	workspaceValue = strings.TrimSpace(workspaceValue)
	if workspaceValue == "" {
		workspaceValue = "active"
	}
	sum := sha256.Sum256([]byte(workspaceValue))
	return hex.EncodeToString(sum[:])[:24]
}

func canonicalWorkspaceShardValue(workspaceValue string) string {
	value, _ := canonicalWorkspaceShardValueStatus(workspaceValue)
	return value
}

func canonicalWorkspaceShardValueStatus(workspaceValue string) (string, bool) {
	workspaceValue = strings.TrimSpace(workspaceValue)
	if workspaceValue == "" || strings.EqualFold(workspaceValue, "active") {
		if name, _ := activeWorkspaceName(""); strings.TrimSpace(name) != "" {
			workspaceValue = strings.TrimSpace(name)
		} else if workspaceValue == "" {
			workspaceValue = "active"
		}
	}
	if record, ok := workspaceRecordForShardValue(workspaceValue); ok {
		return strings.TrimSpace(record.ID), true
	}
	return workspaceValue, false
}

func workspaceRecordForShardValue(workspaceValue string) (workspaceRecord, bool) {
	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return workspaceRecord{}, false
	}
	workspaceValue = strings.TrimSpace(workspaceValue)
	var match workspaceRecord
	canonicalID := ""
	for _, record := range catalog.Workspaces {
		if record.Name != workspaceValue && record.ID != workspaceValue && record.RelayWorkspaceID != workspaceValue {
			continue
		}
		recordID := strings.TrimSpace(record.ID)
		if recordID == "" {
			return workspaceRecord{}, false
		}
		if canonicalID == "" {
			canonicalID = recordID
			match = record
			continue
		}
		if canonicalID != recordID {
			return workspaceRecord{}, false
		}
		if strings.TrimSpace(match.Name) == "" {
			match.Name = strings.TrimSpace(record.Name)
		}
		if strings.TrimSpace(match.RelayWorkspaceID) == "" {
			match.RelayWorkspaceID = strings.TrimSpace(record.RelayWorkspaceID)
		}
	}
	if canonicalID == "" {
		return workspaceRecord{}, false
	}
	match.ID = canonicalID
	return match, true
}

func delegatedCredentialsScopeKey(scopes []string) string {
	normalized := normalizedScopeSet(scopes)
	if len(normalized) == 0 {
		normalized = normalizedScopeSet(defaultJoinScopes)
	}
	sum := sha256.Sum256([]byte(strings.Join(normalized, "\n")))
	return hex.EncodeToString(sum[:])[:24]
}

func normalizedScopeSet(scopes []string) []string {
	seen := map[string]struct{}{}
	normalized := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		scope = strings.TrimSpace(scope)
		if scope == "" {
			continue
		}
		if _, ok := seen[scope]; ok {
			continue
		}
		seen[scope] = struct{}{}
		normalized = append(normalized, scope)
	}
	sort.Strings(normalized)
	return normalized
}

func explicitDelegatedCredentialsPath(flagValue string) (string, bool) {
	if value := strings.TrimSpace(flagValue); value != "" {
		return value, true
	}
	if value := strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_CREDS_FILE")); value != "" {
		return value, true
	}
	if value := strings.TrimSpace(os.Getenv("RELAYFILE_DELEGATED_CREDENTIALS_FILE")); value != "" {
		return value, true
	}
	return "", false
}

func resolveDelegatedCredentialsPath(flagValue string) string {
	if value, ok := explicitDelegatedCredentialsPath(flagValue); ok {
		return value
	}
	return delegatedCredentialsPath()
}

func resolveDelegatedCredentialsPathForRequest(flagValue, workspaceValue string, scopes []string) (string, bool) {
	if value, ok := explicitDelegatedCredentialsPath(flagValue); ok {
		return value, true
	}
	if strings.TrimSpace(workspaceValue) != "" || len(scopes) > 0 {
		return delegatedCredentialsPathForRequest(workspaceValue, scopes), false
	}
	return delegatedCredentialsPath(), false
}

func loadDelegatedCredentials(path string) (delegatedauth.Bundle, string, error) {
	resolvedPath := resolveDelegatedCredentialsPath(path)
	bundle, err := delegatedauth.Load(resolvedPath)
	if err != nil {
		if os.IsNotExist(err) {
			return delegatedauth.Bundle{}, resolvedPath, fmt.Errorf("%w: %s not found", delegatedauth.ErrMissingCredentials, resolvedPath)
		}
		return delegatedauth.Bundle{}, resolvedPath, err
	}
	if err := bundle.ValidateForUse(); err != nil {
		return delegatedauth.Bundle{}, resolvedPath, err
	}
	return bundle, resolvedPath, nil
}

func loadDelegatedCredentialsForRequest(path, workspaceValue string, scopes []string) (delegatedauth.Bundle, string, error) {
	canonicalWorkspaceValue, canonicalWorkspaceOK := canonicalWorkspaceShardValueStatus(workspaceValue)
	if !canonicalWorkspaceOK && strings.TrimSpace(workspaceValue) != "" {
		fmt.Fprintf(os.Stderr, "warning: delegated credential workspace %q was not uniquely resolved in %s; using raw workspace shard and probing alias shards\n", canonicalWorkspaceValue, workspacesPath())
	}
	resolvedPath, explicit := resolveDelegatedCredentialsPathForRequest(path, workspaceValue, scopes)
	bundle, loadedPath, err := loadDelegatedCredentials(resolvedPath)
	if err == nil || explicit || resolvedPath == delegatedCredentialsPath() || !errors.Is(err, delegatedauth.ErrMissingCredentials) {
		return bundle, loadedPath, err
	}
	for _, legacyPath := range legacyDelegatedCredentialsPathsForRequest(workspaceValue, scopes) {
		legacyBundle, loadedLegacyPath, legacyErr := loadDelegatedCredentials(legacyPath)
		if legacyErr == nil && delegatedBundleSatisfiesRequestedScopes(legacyBundle, scopes) {
			if created, migrateErr := delegatedauth.SaveAtomicIfMissing(resolvedPath, legacyBundle); migrateErr == nil && created {
				return legacyBundle, resolvedPath, nil
			} else if migrateErr == nil && !created {
				canonicalBundle, canonicalLoadedPath, canonicalErr := loadDelegatedCredentials(resolvedPath)
				if canonicalErr == nil && delegatedBundleSatisfiesRequestedScopes(canonicalBundle, scopes) {
					return canonicalBundle, canonicalLoadedPath, nil
				}
			}
			return legacyBundle, loadedLegacyPath, nil
		}
	}
	legacyBundle, legacyPath, legacyErr := loadDelegatedCredentials(delegatedCredentialsPath())
	if legacyErr == nil && delegatedBundleSatisfiesRequestedScopes(legacyBundle, scopes) {
		return legacyBundle, legacyPath, nil
	}
	return bundle, loadedPath, err
}

func legacyDelegatedCredentialsPathsForRequest(workspaceValue string, scopes []string) []string {
	aliases := legacyDelegatedCredentialsWorkspaceAliases(workspaceValue)
	paths := make([]string, 0, len(aliases))
	seen := map[string]struct{}{delegatedCredentialsPathForRequest(workspaceValue, scopes): {}}
	for _, alias := range aliases {
		path := delegatedCredentialsRawPathForRequest(alias, scopes)
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	return paths
}

func legacyDelegatedCredentialsWorkspaceAliases(workspaceValue string) []string {
	value := strings.TrimSpace(workspaceValue)
	if value == "" || strings.EqualFold(value, "active") {
		if name, _ := activeWorkspaceName(""); strings.TrimSpace(name) != "" {
			value = strings.TrimSpace(name)
		}
	}
	aliases := make([]string, 0, 3)
	addAlias := func(alias string) {
		alias = strings.TrimSpace(alias)
		if alias == "" {
			return
		}
		for _, existing := range aliases {
			if existing == alias {
				return
			}
		}
		aliases = append(aliases, alias)
	}
	addAlias(value)
	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return aliases
	}
	for _, record := range catalog.Workspaces {
		if strings.TrimSpace(record.Name) != value &&
			strings.TrimSpace(record.ID) != value &&
			strings.TrimSpace(record.RelayWorkspaceID) != value {
			continue
		}
		addAlias(record.ID)
		addAlias(record.RelayWorkspaceID)
		addAlias(record.Name)
	}
	return aliases
}

func delegatedBundleSatisfiesRequestedScopes(bundle delegatedauth.Bundle, requested []string) bool {
	requested = normalizedScopeSet(requested)
	if len(requested) == 0 {
		return true
	}
	available := delegatedBundleAvailableScopes(bundle)
	if len(available) == 0 {
		return false
	}
	for _, want := range requested {
		if !scopeSetAllows(available, want) {
			return false
		}
	}
	return true
}

func delegatedBundleAvailableScopes(bundle delegatedauth.Bundle) []string {
	available := append(append([]string(nil), bundle.Scopes...), bundle.RelayfileScopes...)
	if claims, ok := parseJWTClaims(bundle.BearerToken()); ok {
		if raw, ok := claims["scopes"]; ok {
			available = append(available, normalizeScopeClaim(raw)...)
		} else if raw, ok := claims["scope"]; ok {
			available = append(available, normalizeScopeClaim(raw)...)
		}
	}
	return normalizedScopeSet(available)
}

func normalizeScopeClaim(raw any) []string {
	var scopes []string
	add := func(scope string) {
		scope = strings.TrimSpace(scope)
		if scope != "" {
			scopes = append(scopes, scope)
		}
	}
	switch value := raw.(type) {
	case []any:
		for _, item := range value {
			if scope, ok := item.(string); ok {
				add(scope)
			}
		}
	case []string:
		for _, scope := range value {
			add(scope)
		}
	case string:
		for _, scope := range strings.FieldsFunc(value, func(r rune) bool {
			return r == ' ' || r == ',' || r == '\t' || r == '\n' || r == '\r'
		}) {
			add(scope)
		}
	}
	return scopes
}

func scopeSetAllows(available []string, requested string) bool {
	for _, grant := range available {
		if scopeAllows(grant, requested) {
			return true
		}
	}
	return false
}

func scopeAllows(grant, requested string) bool {
	grant = strings.TrimSpace(grant)
	requested = strings.TrimSpace(requested)
	if grant == "" || requested == "" {
		return false
	}
	if grant == requested {
		return true
	}
	grant = strings.TrimPrefix(grant, "relayfile:")
	requested = strings.TrimPrefix(requested, "relayfile:")
	if grant == requested {
		return true
	}
	grantParts := strings.Split(grant, ":")
	requestParts := strings.Split(requested, ":")
	if len(grantParts) < 2 || len(requestParts) < 2 {
		return false
	}
	if grantParts[0] != requestParts[0] || grantParts[1] != requestParts[1] {
		return false
	}
	grantPath := ""
	if len(grantParts) > 2 {
		grantPath = strings.Join(grantParts[2:], ":")
	}
	requestPath := ""
	if len(requestParts) > 2 {
		requestPath = strings.Join(requestParts[2:], ":")
	}
	if grantPath == "" || grantPath == "*" || grantPath == "/*" || grantPath == "/**" {
		return true
	}
	return grantPath == requestPath
}

func refreshDelegatedCredentials(path string, bundle delegatedauth.Bundle, force bool) (delegatedauth.Bundle, error) {
	return refreshDelegatedCredentialsWithCovering(path, bundle, force, nil)
}

func refreshDelegatedCredentialsWithCovering(path string, bundle delegatedauth.Bundle, force bool, covering *coveringCredentialBinding) (delegatedauth.Bundle, error) {
	resolvedPath := resolveDelegatedCredentialsPath(path)
	if covering != nil {
		usable, err := covering.usable(bundle)
		if err != nil {
			return bundle, err
		}
		if !usable {
			return bundle, errors.New("covering credential grant is no longer usable")
		}
	}
	if !force && !relayfileTokenNeedsRefresh(bundle.BearerToken()) {
		return bundle, nil
	}
	var renewed delegatedauth.Bundle
	attemptedToken := strings.TrimSpace(bundle.BearerToken())
	if err := withDelegatedCredentialsLock(resolvedPath, func() error {
		latest, loadErr := delegatedauth.Load(resolvedPath)
		if loadErr == nil {
			bundle = latest
		} else if !errors.Is(loadErr, os.ErrNotExist) {
			return loadErr
		}
		var refreshClient *http.Client
		if covering != nil {
			usable, validationErr := covering.usable(bundle)
			if validationErr != nil {
				return validationErr
			}
			if !usable {
				return errors.New("covering credential grant is no longer usable")
			}
			refreshClient = coveringCredentialRefreshClient()
		}
		latestToken := strings.TrimSpace(bundle.BearerToken())
		if latestToken != "" && latestToken != attemptedToken && !relayfileTokenNeedsRefresh(latestToken) {
			renewed = bundle
			return nil
		}
		if !force && !relayfileTokenNeedsRefresh(bundle.BearerToken()) {
			renewed = bundle
			return nil
		}

		refreshed, changed, err := delegatedauth.RenewFile(context.Background(), refreshClient, resolvedPath, delegatedauth.DefaultRefreshTimeout)
		if err != nil {
			reminted, remintErr := remintDelegatedCredentialsFromCloudWithCovering(resolvedPath, bundle, covering)
			if remintErr == nil {
				renewed = reminted
				return nil
			}
			if errors.Is(err, delegatedauth.ErrRefreshRejected) {
				return fmt.Errorf("%w; cloud re-mint fallback failed: %w", ErrDelegatedRelayfileCredentialsExpired, remintErr)
			}
			return fmt.Errorf("%w; cloud re-mint fallback failed: %w", err, remintErr)
		}
		if !changed {
			renewed = bundle
			return nil
		}
		renewed = refreshed
		return nil
	}); err != nil {
		return bundle, err
	}
	if err := renewed.ValidateForUse(); err != nil {
		return bundle, err
	}
	return renewed, nil
}

func withDelegatedCredentialsLock(path string, fn func() error) error {
	lockPath := path + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- sibling of the credential file the operator configured
	if err != nil {
		return err
	}
	defer file.Close()
	unlock, err := lockFileExclusive(file)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

func remintDelegatedCredentialsFromCloud(path string, bundle delegatedauth.Bundle) (delegatedauth.Bundle, error) {
	return remintDelegatedCredentialsFromCloudWithCovering(path, bundle, nil)
}

func remintDelegatedCredentialsFromCloudWithCovering(path string, bundle delegatedauth.Bundle, covering *coveringCredentialBinding) (delegatedauth.Bundle, error) {
	var workspaceID string
	if covering != nil {
		workspaceID = strings.TrimSpace(covering.record.ID)
	} else {
		workspaceID = cloudWorkspaceIDForDelegatedBundle(bundle)
	}
	if workspaceID == "" {
		return delegatedauth.Bundle{}, errors.New("delegated relayfile credentials missing workspace id")
	}
	scopes := delegatedBundleMintScopes(bundle)
	cloudCreds, err := cloudCredentialsFromAgentRelay()
	if err != nil {
		return delegatedauth.Bundle{}, err
	}
	renewed, err := delegatedRelayfileTokenViaCloud(cloudCreds, workspaceID, bundle.AgentName, scopes)
	if err != nil {
		return delegatedauth.Bundle{}, err
	}
	if covering != nil {
		usable, err := covering.usable(renewed)
		if err != nil {
			return delegatedauth.Bundle{}, err
		}
		if !usable {
			return delegatedauth.Bundle{}, errors.New("re-minted covering credentials do not cover the request")
		}
	}

	if err := delegatedauth.SaveAtomic(path, renewed); err != nil {
		return delegatedauth.Bundle{}, fmt.Errorf("persist re-minted delegated relayfile credentials: %w", err)
	}
	return renewed, nil
}

func cloudWorkspaceIDForDelegatedBundle(bundle delegatedauth.Bundle) string {
	if workspaceID := strings.TrimSpace(bundle.WorkspaceID); workspaceID != "" {
		return workspaceID
	}
	relayWorkspaceID := strings.TrimSpace(bundle.Workspace())
	if relayWorkspaceID == "" {
		return ""
	}
	if record, ok := workspaceRecordByID(relayWorkspaceID); ok && strings.TrimSpace(record.ID) != "" {
		return record.ID
	}
	if record, ok := workspaceRecordByName(relayWorkspaceID); ok && strings.TrimSpace(record.ID) != "" {
		return record.ID
	}
	catalog, err := loadWorkspaceCatalog()
	if err == nil {
		for _, record := range catalog.Workspaces {
			if strings.TrimSpace(record.RelayWorkspaceID) == relayWorkspaceID && strings.TrimSpace(record.ID) != "" {
				return strings.TrimSpace(record.ID)
			}
		}
	}
	return relayWorkspaceID
}

func delegatedBundleMintScopes(bundle delegatedauth.Bundle) []string {
	if len(bundle.Scopes) > 0 {
		return append([]string(nil), bundle.Scopes...)
	}
	if len(bundle.RelayfileScopes) > 0 {
		return append([]string(nil), bundle.RelayfileScopes...)
	}
	return append([]string(nil), defaultJoinScopes...)
}

func workspacesPath() string {
	return filepath.Join(configDir(), "workspaces.json")
}

func ensureConfigDir() error {
	return safefs.MkdirPrivate(configDir())
}

func saveCredentials(creds credentials) error {
	if err := ensureConfigDir(); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeFileAtomically(credentialsPath(), payload, 0o600)
}

func removeCredentialFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func removeCredentialFileIfExists(path string) (bool, error) {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func removeCredentialDirIfExists(path string) (bool, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := os.RemoveAll(path); err != nil {
		return false, err
	}
	return true, nil
}

func clearAuthCredentials() (int, error) {
	removed := 0
	for _, path := range []string{
		credentialsPath(),
		cloudCredentialsPath(),
		delegatedCredentialsPath(),
	} {
		ok, err := removeCredentialFileIfExists(path)
		if err != nil {
			return removed, fmt.Errorf("remove %s: %w", path, err)
		}
		if ok {
			removed++
		}
	}
	ok, err := removeCredentialDirIfExists(filepath.Join(configDir(), "delegated"))
	if err != nil {
		return removed, fmt.Errorf("remove delegated credential cache: %w", err)
	}
	if ok {
		removed++
	}
	return removed, nil
}

// saveLegacyCloudCredentials is retained for stale-store cleanup tests only.
// Relayfile no longer owns the canonical cloud session.
func saveLegacyCloudCredentials(creds cloudCredentials) error {
	if err := ensureConfigDir(); err != nil {
		return err
	}
	if strings.TrimSpace(creds.APIURL) == "" {
		creds.APIURL = defaultCloudAPIURL
	}
	if strings.TrimSpace(creds.UpdatedAt) == "" {
		creds.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	payload, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeFileAtomically(cloudCredentialsPath(), payload, 0o600)
}

func loadCredentials() (credentials, error) {
	var creds credentials
	payload, err := os.ReadFile(credentialsPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return creds, fmt.Errorf("credentials not found at %s; run %s login --api-key for self-hosted credentials or pass --token", credentialsPath(), programName())
		}
		return creds, err
	}
	if err := json.Unmarshal(payload, &creds); err != nil {
		return creds, fmt.Errorf("parse %s: %w", credentialsPath(), err)
	}
	return creds, nil
}

func loadWorkspaceCatalog() (workspaceCatalog, error) {
	var catalog workspaceCatalog
	payload, err := os.ReadFile(workspacesPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return workspaceCatalog{}, nil
		}
		return catalog, err
	}
	if err := json.Unmarshal(payload, &catalog); err != nil {
		return catalog, fmt.Errorf("parse %s: %w", workspacesPath(), err)
	}
	sort.Slice(catalog.Workspaces, func(i, j int) bool {
		return catalog.Workspaces[i].Name < catalog.Workspaces[j].Name
	})
	return catalog, nil
}

func saveWorkspaceCatalog(catalog workspaceCatalog) error {
	if err := ensureConfigDir(); err != nil {
		return err
	}
	sort.Slice(catalog.Workspaces, func(i, j int) bool {
		return catalog.Workspaces[i].Name < catalog.Workspaces[j].Name
	})
	payload, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeFileAtomically(workspacesPath(), payload, 0o600)
}

func setDefaultWorkspace(name string) (workspaceRecord, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return workspaceRecord{}, errors.New("workspace name is required")
	}

	record, err := upsertWorkspace(name)
	if err != nil {
		return workspaceRecord{}, err
	}
	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return workspaceRecord{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	for i := range catalog.Workspaces {
		if catalog.Workspaces[i].Name == record.Name {
			if catalog.Workspaces[i].ID == "" {
				catalog.Workspaces[i].ID = record.Name
			}
			catalog.Workspaces[i].LastUsedAt = now
			record = catalog.Workspaces[i]
			break
		}
	}
	catalog.Default = record.Name
	if err := saveWorkspaceCatalog(catalog); err != nil {
		return workspaceRecord{}, err
	}
	return record, nil
}

func upsertWorkspace(name string) (workspaceRecord, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return workspaceRecord{}, errors.New("workspace name is required")
	}

	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return workspaceRecord{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	for i := range catalog.Workspaces {
		if catalog.Workspaces[i].Name == name {
			if catalog.Workspaces[i].ID == "" {
				catalog.Workspaces[i].ID = name
			}
			catalog.Workspaces[i].LastUsedAt = now
			if err := saveWorkspaceCatalog(catalog); err != nil {
				return workspaceRecord{}, err
			}
			return catalog.Workspaces[i], nil
		}
	}

	record := workspaceRecord{
		Name:       name,
		ID:         name,
		CreatedAt:  now,
		LastUsedAt: now,
	}
	catalog.Workspaces = append(catalog.Workspaces, record)
	if strings.TrimSpace(catalog.Default) == "" {
		catalog.Default = name
	}
	if err := saveWorkspaceCatalog(catalog); err != nil {
		return workspaceRecord{}, err
	}
	return record, nil
}

func removeWorkspace(name string) (bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, errors.New("workspace name is required")
	}

	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return false, err
	}
	filtered := catalog.Workspaces[:0]
	removed := false
	for _, workspace := range catalog.Workspaces {
		if workspace.Name == name {
			removed = true
			continue
		}
		filtered = append(filtered, workspace)
	}
	if !removed {
		return false, nil
	}
	catalog.Workspaces = filtered
	if catalog.Default == name {
		catalog.Default = ""
		if len(catalog.Workspaces) > 0 {
			catalog.Default = catalog.Workspaces[0].Name
		}
	}
	return true, saveWorkspaceCatalog(catalog)
}

func upsertWorkspaceRecord(name, id string) (workspaceRecord, error) {
	name = strings.TrimSpace(name)
	id = strings.TrimSpace(id)
	if name == "" {
		return workspaceRecord{}, errors.New("workspace name is required")
	}
	if id == "" {
		id = name
	}

	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return workspaceRecord{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	for i := range catalog.Workspaces {
		if catalog.Workspaces[i].Name == name || catalog.Workspaces[i].ID == id {
			catalog.Workspaces[i].Name = name
			catalog.Workspaces[i].ID = id
			catalog.Workspaces[i].LastUsedAt = now
			if strings.TrimSpace(catalog.Workspaces[i].CreatedAt) == "" {
				catalog.Workspaces[i].CreatedAt = now
			}
			if err := saveWorkspaceCatalog(catalog); err != nil {
				return workspaceRecord{}, err
			}
			return catalog.Workspaces[i], nil
		}
	}

	record := workspaceRecord{
		Name:       name,
		ID:         id,
		CreatedAt:  now,
		LastUsedAt: now,
	}
	catalog.Workspaces = append(catalog.Workspaces, record)
	if strings.TrimSpace(catalog.Default) == "" {
		catalog.Default = name
	}
	if err := saveWorkspaceCatalog(catalog); err != nil {
		return workspaceRecord{}, err
	}
	return record, nil
}

func upsertWorkspaceDetails(record workspaceRecord) (workspaceRecord, error) {
	record.Name = strings.TrimSpace(record.Name)
	record.ID = strings.TrimSpace(record.ID)
	if record.Name == "" {
		return workspaceRecord{}, errors.New("workspace name is required")
	}
	if record.ID == "" {
		record.ID = record.Name
	}
	if record.CreatedAt == "" {
		record.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	record.LastUsedAt = time.Now().UTC().Format(time.RFC3339)
	record.LocalDir = strings.TrimSpace(record.LocalDir)
	record.Server = strings.TrimRight(strings.TrimSpace(record.Server), "/")
	record.CloudAPIURL = strings.TrimRight(strings.TrimSpace(record.CloudAPIURL), "/")
	record.AgentName = strings.TrimSpace(record.AgentName)
	record.Timezone = strings.TrimSpace(record.Timezone)
	if len(record.RemotePaths) > 0 {
		record.RemotePaths = mountscope.NormalizePaths(record.RemotePaths, "/")
	}
	record.LocalLayout = strings.TrimSpace(record.LocalLayout)
	record.MountStateFile = strings.TrimSpace(record.MountStateFile)
	record.MountStateDir = strings.TrimSpace(record.MountStateDir)
	record.MountKind = strings.TrimSpace(record.MountKind)
	if len(record.Scopes) == 0 {
		record.Scopes = append([]string(nil), defaultJoinScopes...)
	}

	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return workspaceRecord{}, err
	}
	matchIndex := -1
	for i, current := range catalog.Workspaces {
		if (record.ID != "" && (current.ID == record.ID || current.RelayWorkspaceID == record.ID)) ||
			(record.RelayWorkspaceID != "" && (current.ID == record.RelayWorkspaceID || current.RelayWorkspaceID == record.RelayWorkspaceID)) {
			matchIndex = i
			break
		}
	}
	// A Cloud-sourced record has verified identity and must never replace a
	// same-name self-hosted or stale hosted row. Non-Cloud callers retain the
	// legacy name-based update behavior.
	if matchIndex == -1 && record.CloudAPIURL == "" {
		for i, current := range catalog.Workspaces {
			if current.Name == record.Name {
				matchIndex = i
				break
			}
		}
	}
	if matchIndex >= 0 {
		current := catalog.Workspaces[matchIndex]
		if record.CreatedAt == "" {
			record.CreatedAt = current.CreatedAt
		}
		catalog.Workspaces[matchIndex] = mergeWorkspaceRecords(current, record)
		if err := saveWorkspaceCatalog(catalog); err != nil {
			return workspaceRecord{}, err
		}
		return catalog.Workspaces[matchIndex], nil
	}
	catalog.Workspaces = append(catalog.Workspaces, record)
	if strings.TrimSpace(catalog.Default) == "" {
		catalog.Default = record.Name
	}
	if err := saveWorkspaceCatalog(catalog); err != nil {
		return workspaceRecord{}, err
	}
	return record, nil
}

func mergeWorkspaceRecords(current, update workspaceRecord) workspaceRecord {
	merged := current
	if update.Name != "" {
		merged.Name = update.Name
	}
	if update.ID != "" {
		merged.ID = update.ID
	}
	if update.RelayWorkspaceID != "" {
		merged.RelayWorkspaceID = update.RelayWorkspaceID
	}
	if update.CreatedAt != "" {
		merged.CreatedAt = update.CreatedAt
	}
	if update.LastUsedAt != "" {
		merged.LastUsedAt = update.LastUsedAt
	}
	if update.LocalDir != "" {
		merged.LocalDir = update.LocalDir
	}
	if update.Server != "" {
		merged.Server = update.Server
	}
	if update.CloudAPIURL != "" {
		merged.CloudAPIURL = update.CloudAPIURL
	}
	if update.AgentName != "" {
		merged.AgentName = update.AgentName
	}
	if update.Timezone != "" {
		merged.Timezone = update.Timezone
	}
	if len(update.Scopes) > 0 {
		merged.Scopes = append([]string(nil), update.Scopes...)
	}
	if len(update.RemotePaths) > 0 {
		merged.RemotePaths = append([]string(nil), update.RemotePaths...)
	}
	if update.LocalLayout != "" {
		merged.LocalLayout = update.LocalLayout
	}
	if update.mountStateSet {
		merged.MountStateFile = update.MountStateFile
		merged.MountStateDir = update.MountStateDir
		merged.MountKind = update.MountKind
	}
	if update.Views != nil {
		merged.Views = append([]workspaceViewRecord(nil), update.Views...)
	}
	return merged
}

func absolutePathIfSet(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	absolute, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	return absolute
}

func workspaceRecordByName(name string) (workspaceRecord, bool) {
	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return workspaceRecord{}, false
	}
	name = strings.TrimSpace(name)
	for _, record := range catalog.Workspaces {
		if record.Name == name {
			return record, true
		}
	}
	return workspaceRecord{}, false
}

func workspaceRecordByID(id string) (workspaceRecord, bool) {
	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return workspaceRecord{}, false
	}
	id = strings.TrimSpace(id)
	for _, record := range catalog.Workspaces {
		if record.ID == id || record.RelayWorkspaceID == id {
			return record, true
		}
	}
	return workspaceRecord{}, false
}

func resolveWorkspaceRecord(nameOrID string) (workspaceRecord, error) {
	nameOrID = strings.TrimSpace(nameOrID)
	if nameOrID != "" {
		if record, ok := workspaceRecordByName(nameOrID); ok {
			return record, nil
		}
		if record, ok := workspaceRecordByID(nameOrID); ok {
			return record, nil
		}
		return workspaceRecord{}, fmt.Errorf("workspace %q not found in %s", nameOrID, workspacesPath())
	}
	workspaceID, err := resolveWorkspaceIDWithToken("", "")
	if err != nil {
		return workspaceRecord{}, err
	}
	if record, ok := workspaceRecordByID(workspaceID); ok {
		return record, nil
	}
	return workspaceRecord{Name: workspaceID, ID: workspaceID}, nil
}

func resolveWorkspaceIDWithToken(value, token string) (string, error) {
	value = strings.TrimSpace(value)
	if value != "" {
		if id, ok, err := catalogWorkspaceIDForRequest(value, token); err != nil {
			return "", err
		} else if ok {
			return id, nil
		}
		return value, nil
	}

	if workspaceID := strings.TrimSpace(os.Getenv("RELAYFILE_WORKSPACE")); workspaceID != "" {
		if id, ok, err := catalogWorkspaceIDForRequest(workspaceID, token); err != nil {
			return "", err
		} else if ok {
			return id, nil
		}
		return workspaceID, nil
	}

	if workspaceID := workspaceIDFromToken(token); workspaceID != "" {
		if id, ok, err := catalogWorkspaceIDForRequest(workspaceID, token); err != nil {
			return "", err
		} else if ok {
			return id, nil
		}
		return workspaceID, nil
	}

	if workspace, err := activeWorkspaceFromAgentRelay(); err == nil {
		return strings.TrimSpace(workspace.RelayfileWorkspaceID), nil
	}

	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return "", err
	}
	defaultName := strings.TrimSpace(catalog.Default)
	if defaultName != "" {
		if id, ok, err := catalogWorkspaceIDFromCatalogForRequest(catalog, defaultName, token); err != nil {
			return "", err
		} else if ok {
			return id, nil
		}
		return defaultName, nil
	}
	return "", errors.New("workspace is required; pass WORKSPACE, set RELAYFILE_WORKSPACE, or run 'agent-relay workspace switch NAME'")
}

func catalogWorkspaceIDForRequest(name, token string) (string, bool, error) {
	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return "", false, nil
	}
	return catalogWorkspaceIDFromCatalogForRequest(catalog, name, token)
}

func catalogWorkspaceIDFromCatalogForRequest(catalog workspaceCatalog, name, token string) (string, bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false, nil
	}

	// An exact ID is already unambiguous, even if another record happens to
	// reuse that value as its display name.
	for _, workspace := range catalog.Workspaces {
		if strings.TrimSpace(workspace.ID) == name {
			return name, true, nil
		}
	}

	matches := make([]workspaceRecord, 0, 1)
	ids := map[string]struct{}{}
	for _, workspace := range catalog.Workspaces {
		if strings.TrimSpace(workspace.Name) != name {
			continue
		}
		id := strings.TrimSpace(workspace.ID)
		if id == "" {
			id = name
		}
		matches = append(matches, workspace)
		ids[id] = struct{}{}
	}
	if len(ids) == 0 {
		return "", false, nil
	}
	if len(ids) == 1 {
		for id := range ids {
			return id, true, nil
		}
	}

	tokenWorkspaceID := workspaceIDFromToken(token)
	if tokenWorkspaceID != "" {
		matchedID := ""
		for _, workspace := range matches {
			if strings.TrimSpace(workspace.ID) != tokenWorkspaceID && strings.TrimSpace(workspace.RelayWorkspaceID) != tokenWorkspaceID {
				continue
			}
			if matchedID != "" {
				return "", false, fmt.Errorf("workspace %q is ambiguous in %s; pass an exact workspace id", name, workspacesPath())
			}
			matchedID = strings.TrimSpace(workspace.ID)
			if matchedID == "" {
				matchedID = name
			}
		}
		if matchedID != "" {
			return matchedID, true, nil
		}
	}
	return "", false, fmt.Errorf("workspace %q is ambiguous in %s; pass an exact workspace id", name, workspacesPath())
}

func catalogWorkspaceID(name string) (string, bool) {
	catalog, err := loadWorkspaceCatalog()
	if err != nil {
		return "", false
	}
	return catalogWorkspaceIDFromCatalog(catalog, name)
}

func catalogWorkspaceIDFromCatalog(catalog workspaceCatalog, name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}
	for _, workspace := range catalog.Workspaces {
		if workspace.Name == name || workspace.ID == name {
			if strings.TrimSpace(workspace.ID) != "" {
				return strings.TrimSpace(workspace.ID), true
			}
			return strings.TrimSpace(workspace.Name), true
		}
	}
	return "", false
}

func workspaceCatalogNames(catalog workspaceCatalog, token string) []string {
	set := map[string]struct{}{}
	names := make([]string, 0, len(catalog.Workspaces)+3)
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value != "" {
			if _, ok := set[value]; ok {
				return
			}
			set[value] = struct{}{}
			names = append(names, value)
		}
	}
	add(os.Getenv("RELAYFILE_WORKSPACE"))
	add(workspaceIDFromToken(token))
	add(catalog.Default)

	localNames := make([]string, 0, len(catalog.Workspaces))
	for _, workspace := range catalog.Workspaces {
		name := strings.TrimSpace(workspace.Name)
		if name == "" {
			continue
		}
		if _, ok := set[name]; ok {
			continue
		}
		localNames = append(localNames, name)
	}
	sort.Strings(localNames)
	names = append(names, localNames...)
	return names
}

func workspaceIDFromToken(token string) string {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.URLEncoding.DecodeString(parts[1])
	}
	if err != nil {
		return ""
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	for _, key := range []string{"workspace_id", "wks"} {
		if value, ok := claims[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func fetchWorkspaceSyncStatus(client *apiClient, workspaceID string) (syncStatusResponse, error) {
	var status syncStatusResponse
	if err := client.getJSON(context.Background(), fmt.Sprintf("/v1/workspaces/%s/sync/status", url.PathEscape(workspaceID)), &status); err != nil {
		return syncStatusResponse{}, err
	}
	return status, nil
}

func fetchWorkspaceSyncIngressStatus(client *apiClient, workspaceID string) (syncIngressStatusResponse, error) {
	var status syncIngressStatusResponse
	if err := client.getJSON(context.Background(), fmt.Sprintf("/v1/workspaces/%s/sync/ingress", url.PathEscape(workspaceID)), &status); err != nil {
		return syncIngressStatusResponse{}, err
	}
	return status, nil
}

func statusNeedsIngressDiagnostics(status syncStatusResponse) bool {
	for _, provider := range status.Providers {
		if provider.Status == "lagging" && provider.LagSeconds == 0 && !hasNonEmptyString(provider.Cursor) && !hasNonEmptyString(provider.WatermarkTs) {
			return true
		}
	}
	return false
}

func syncProviderLagReason(provider syncProviderStatus, ingress *syncIngressStatusResponse) string {
	if provider.Status != "lagging" || provider.LagSeconds != 0 || hasNonEmptyString(provider.Cursor) || hasNonEmptyString(provider.WatermarkTs) {
		return ""
	}
	if ingress == nil {
		return "no sync cursor or watermark reported"
	}
	providerIngress, ok := ingressProviderStatusFor(ingress, provider.Provider)
	if !ok {
		if observed := unattributedIngressObservedTotal(ingress); observed > 0 {
			return fmt.Sprintf("no sync cursor or watermark; %d workspace ingress event(s) observed without provider breakdown", observed)
		}
		return "no sync cursor or watermark; no provider-specific ingress events recorded"
	}
	if providerIngress.PendingTotal > 0 {
		return fmt.Sprintf("%d pending ingress event(s), oldest %s", providerIngress.PendingTotal, formatLag(providerIngress.OldestPendingAgeSeconds))
	}
	if providerIngress.AcceptedTotal > 0 {
		return fmt.Sprintf("%d ingress event(s) accepted but no cursor or watermark reported", providerIngress.AcceptedTotal)
	}
	if observed := ingressProviderObservedTotal(providerIngress); observed > 0 {
		return fmt.Sprintf("%d ingress event(s) observed but no cursor or watermark reported", observed)
	}
	return "no sync cursor or watermark; no provider-specific ingress events recorded"
}

func hasNonEmptyString(value *string) bool {
	return value != nil && strings.TrimSpace(*value) != ""
}

func eventSilenceThreshold() time.Duration {
	threshold := durationEnv("RELAYFILE_EVENT_SILENCE_THRESHOLD", defaultEventSilenceThreshold)
	if threshold <= 0 {
		return defaultEventSilenceThreshold
	}
	return threshold
}

func providerEventLiveness(provider syncProviderStatus, now time.Time, threshold time.Duration) (string, int64) {
	if !hasNonEmptyString(provider.WatermarkTs) {
		return "unverified", 0
	}
	lastEventAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*provider.WatermarkTs))
	if err != nil {
		return "unverified", 0
	}
	idle := now.UTC().Sub(lastEventAt.UTC())
	if idle < 0 {
		idle = 0
	}
	idleSeconds := int64(idle / time.Second)
	if threshold > 0 && idle >= threshold {
		return "silent", idleSeconds
	}
	return "active", idleSeconds
}

func ingressProviderStatusFor(ingress *syncIngressStatusResponse, provider string) (syncIngressProviderStatus, bool) {
	if ingress == nil || len(ingress.IngressByProvider) == 0 {
		return syncIngressProviderStatus{}, false
	}
	if status, ok := ingress.IngressByProvider[provider]; ok {
		return status, true
	}
	normalizedProvider := normalizeProviderID(provider)
	if status, ok := ingress.IngressByProvider[normalizedProvider]; ok {
		return status, true
	}
	for key, status := range ingress.IngressByProvider {
		if normalizeProviderID(key) == normalizedProvider {
			return status, true
		}
	}
	return syncIngressProviderStatus{}, false
}

func ingressProviderObservedTotal(status syncIngressProviderStatus) int {
	return status.DroppedTotal + status.DedupedTotal + status.CoalescedTotal + status.SuppressedTotal + status.StaleTotal
}

func unattributedIngressObservedTotal(ingress *syncIngressStatusResponse) int {
	if ingress == nil {
		return 0
	}
	total := ingress.DroppedTotal + ingress.DedupedTotal + ingress.CoalescedTotal + ingress.SuppressedTotal + ingress.StaleTotal
	for _, provider := range ingress.IngressByProvider {
		total -= ingressProviderObservedTotal(provider)
	}
	if total < 0 {
		return 0
	}
	return total
}

func syncProviderByName(status syncStatusResponse, provider string) (syncProviderStatus, bool) {
	provider = normalizeProviderID(provider)
	for _, entry := range status.Providers {
		if normalizeProviderID(entry.Provider) == provider {
			return entry, true
		}
	}
	return syncProviderStatus{}, false
}

func providerReadyForMirror(client *apiClient, workspaceID, provider string, status syncProviderStatus) bool {
	switch status.Status {
	case "ready":
		return true
	case "syncing":
		if status.LagSeconds >= 30 {
			return false
		}
		body, _, err := client.getBytes(context.Background(), fmt.Sprintf("/v1/workspaces/%s/fs/tree?path=%s&depth=1", url.PathEscape(workspaceID), url.QueryEscape("/"+providerRootDir(provider))))
		if err != nil {
			return false
		}
		var tree treeResponse
		if err := json.Unmarshal(body, &tree); err != nil {
			return false
		}
		return len(tree.Entries) > 0
	default:
		return false
	}
}

func buildSyncStateSnapshot(status syncStatusResponse, workspaceID, mode string, interval time.Duration, localDir string, pid int, stallReason string) syncStateFile {
	var localState syncStateFile
	var pendingConflicts, deniedPaths int
	if strings.TrimSpace(localDir) != "" {
		localState = readWritebackStateBestEffort(localDir)
		pendingConflicts = countFilesInDir(filepath.Join(localDir, ".relay", "conflicts"))
		deniedPaths = countLines(localDir, ".relay", "permissions-denied.log")
	}
	snapshot := syncStateFile{
		WorkspaceID:                  workspaceID,
		RemoteRoot:                   readMountRemoteRoot(localDir),
		Mode:                         defaultIfBlank(mode, defaultMountMode),
		Status:                       strings.TrimSpace(localState.Status),
		IntervalMs:                   interval.Milliseconds(),
		LastReconcileAt:              strings.TrimSpace(localState.LastReconcileAt),
		LastSuccessfulReconcileAt:    strings.TrimSpace(localState.LastSuccessfulReconcileAt),
		PendingWriteback:             countDirtyTrackedFiles(localDir),
		PendingConflicts:             pendingConflicts,
		DeniedPaths:                  deniedPaths,
		FailedWritebacks:             readPersistedFailedWritebacks(localDir),
		StallReason:                  stallReason,
		LastError:                    localState.LastError,
		IncrementalReadNotReadySince: localState.IncrementalReadNotReadySince,
	}
	if pid != 0 {
		snapshot.Daemon = &syncStateDaemon{
			PID:     pid,
			LogFile: mountLogFile(localDir),
			PIDFile: mountPIDFile(localDir),
		}
	}
	providers := make([]syncStateProvider, 0, len(status.Providers))
	var lastEvent string
	now := time.Now().UTC()
	silenceThreshold := eventSilenceThreshold()
	for _, provider := range status.Providers {
		eventStatus, eventIdleSeconds := providerEventLiveness(provider, now, silenceThreshold)
		item := syncStateProvider{
			Provider:         provider.Provider,
			Status:           provider.Status,
			LagSeconds:       provider.LagSeconds,
			DeadLetteredOps:  provider.DeadLetteredOps,
			EventStatus:      eventStatus,
			EventIdleSeconds: eventIdleSeconds,
		}
		if provider.LastError != nil {
			item.LastError = strings.TrimSpace(*provider.LastError)
		}
		if provider.WatermarkTs != nil {
			item.LastEventAt = strings.TrimSpace(*provider.WatermarkTs)
			if item.LastEventAt > lastEvent {
				lastEvent = item.LastEventAt
			}
		}
		providers = append(providers, item)
	}
	snapshot.Providers = providers
	snapshot.LastEventAt = lastEvent
	snapshot.Guards = readGuardCounters(localDir)
	snapshot.Bootstrap = localState.Bootstrap
	snapshot.EventListener = localState.EventListener
	switch {
	case snapshot.Bootstrap != nil && strings.EqualFold(snapshot.Bootstrap.Phase, "stalled"):
		snapshot.Status = "stalled"
	case snapshot.Bootstrap != nil:
		snapshot.Status = "bootstrapping"
	case strings.TrimSpace(stallReason) != "":
		snapshot.Status = "stalled"
	}
	return snapshot
}

// readBootstrapStatus reads the bootstrap progress block from the
// mountsync public state file under .relay/state.json. Returns nil if the
// file is missing, unparseable, or there is no bootstrap in progress.
// Purely additive status, never load-bearing.
func readBootstrapStatus(localDir string) *syncStateBootstrap {
	if localDir == "" {
		return nil
	}
	payload, err := safefs.ReadUnder(localDir, ".relay", "state.json")
	if err != nil {
		return nil
	}
	var view struct {
		Bootstrap *syncStateBootstrap `json:"bootstrap"`
	}
	if err := json.Unmarshal(payload, &view); err != nil {
		return nil
	}
	return view.Bootstrap
}

// readGuardCounters reads the mountsync public state file under
// .relay/state.json and copies the telemetry counters + circuit snapshot
// into the CLI-surface shape. Returns nil if the state file is missing
// or unparseable; this is purely additive status, never load-bearing.
func readGuardCounters(localDir string) *syncStateGuards {
	if localDir == "" {
		return nil
	}
	payload, err := safefs.ReadUnder(localDir, ".relay", "state.json")
	if err != nil {
		return nil
	}
	var view struct {
		Counters struct {
			SkippedOversizeWriteback uint64 `json:"skippedOversizeWriteback"`
			DeniedRootTarget         uint64 `json:"deniedRootTarget"`
			SnapshotDeleteBlocked    uint64 `json:"snapshotDeleteBlocked"`
			CircuitOpenEvents        uint64 `json:"circuitOpenEvents"`
			TombstonesPending        uint64 `json:"tombstonesPending"`
			TombstonesConfirmed      uint64 `json:"tombstonesConfirmed"`
			TombstonesAgedOut        uint64 `json:"tombstonesAgedOut"`
			PathCollisionQuarantined uint64 `json:"pathCollisionQuarantined"`
		} `json:"counters"`
		LastAppliedRevision string `json:"lastAppliedRevision"`
		Circuit             *struct {
			Open       bool   `json:"open"`
			OpenedAt   string `json:"openedAt"`
			OpenEvents uint64 `json:"openEvents"`
			Failures   int    `json:"failures"`
			NextRetry  string `json:"nextRetry"`
		} `json:"circuit"`
		Guards *syncStateGuards `json:"guards"`
	}
	if err := json.Unmarshal(payload, &view); err != nil {
		return nil
	}
	if view.Guards != nil {
		return view.Guards
	}
	// If everything is zero/empty, return nil so the JSON stays compact.
	zero := view.Counters.SkippedOversizeWriteback == 0 &&
		view.Counters.DeniedRootTarget == 0 &&
		view.Counters.SnapshotDeleteBlocked == 0 &&
		view.Counters.CircuitOpenEvents == 0 &&
		view.Counters.TombstonesPending == 0 &&
		view.Counters.TombstonesConfirmed == 0 &&
		view.Counters.TombstonesAgedOut == 0 &&
		view.Counters.PathCollisionQuarantined == 0 &&
		view.LastAppliedRevision == "" &&
		view.Circuit == nil
	if zero {
		return nil
	}
	g := &syncStateGuards{
		SkippedOversizeWriteback: view.Counters.SkippedOversizeWriteback,
		DeniedRootTarget:         view.Counters.DeniedRootTarget,
		SnapshotDeleteBlocked:    view.Counters.SnapshotDeleteBlocked,
		CircuitOpenEvents:        view.Counters.CircuitOpenEvents,
		TombstonesPending:        view.Counters.TombstonesPending,
		TombstonesConfirmed:      view.Counters.TombstonesConfirmed,
		TombstonesAgedOut:        view.Counters.TombstonesAgedOut,
		PathCollisionQuarantined: view.Counters.PathCollisionQuarantined,
		LastAppliedRevision:      view.LastAppliedRevision,
	}
	if view.Circuit != nil {
		g.Circuit = &syncStateGuardCirc{
			Open:       view.Circuit.Open,
			OpenedAt:   view.Circuit.OpenedAt,
			OpenEvents: view.Circuit.OpenEvents,
			Failures:   view.Circuit.Failures,
			NextRetry:  view.Circuit.NextRetry,
		}
	}
	return g
}

// mirrorStateOwnedKeys are the .relay/state.json keys the CLI mirror writer
// owns. Everything else in the document belongs to the in-process mountsync
// public-state writer (files, states, counters, circuit, outbox, localRoot,
// syncMode, staleAfter, lastAppliedRevision, reconcileAgeSecs,
// credExpiresInSecs, lowMemory) and must survive a mirror write.
//
// Both writers target the identical path from the same process, roughly once
// per second. Before relayfile#412 the mirror writer serialized its own struct
// over the whole file, so whichever writer ran last decided which half of the
// schema existed. That is why consumers saw a document with no `providers`
// (mountsync won) or no `files`/`counters` (the CLI won), and why guards keyed
// on the missing half silently failed open.
var mirrorStateOwnedKeys = []string{
	"workspaceId",
	"remoteRoot",
	"mode",
	"status",
	"lastReconcileAt",
	"lastSuccessfulReconcileAt",
	"lastEventAt",
	"intervalMs",
	"providers",
	"pendingWriteback",
	"pendingConflicts",
	"deniedPaths",
	"failedWritebacks",
	"stallReason",
	"lastError",
	"incrementalReadNotReadySince",
	"daemon",
	"guards",
	"bootstrap",
	"eventListener",
}

func writeMirrorStateFile(localDir string, snapshot syncStateFile) error {
	if localDir == "" {
		return nil
	}
	if err := ensureMountRuntimeLayout(localDir); err != nil {
		return err
	}
	// Only stamp a reconcile time when the mount has not reported one. The
	// unconditional stamp this replaces made the document fresh by
	// construction, so no consumer could ever observe a stale mount.
	if strings.TrimSpace(snapshot.LastReconcileAt) == "" {
		snapshot.LastReconcileAt = time.Now().UTC().Format(time.RFC3339)
	}
	return mountstate.MergeFunc(mountStatePath(localDir), mirrorStateOwnedKeys, func(previous mountstate.Document) (any, error) {
		// Read the persisted failure counter under the same lock the write
		// takes, so a concurrent increment cannot be lost to this snapshot.
		if persisted := previous.Uint64("failedWritebacks"); persisted > snapshot.FailedWritebacks {
			snapshot.FailedWritebacks = persisted
		}
		return snapshot, nil
	})
}

func mountStatePath(localDir string) string {
	return filepath.Join(localDir, ".relay", "state.json")
}

func readPersistedFailedWritebacks(localDir string) uint64 {
	if localDir == "" {
		return 0
	}
	return mountstate.Read(mountStatePath(localDir)).Uint64("failedWritebacks")
}

func incrementFailedWritebacksInState(localDir string) error {
	if strings.TrimSpace(localDir) == "" {
		return nil
	}
	// Both state writers read-modify-write this counter. Incrementing under
	// the lock they publish under means an increment can no longer be
	// overwritten by a snapshot that read the counter before it landed.
	// relayfile#412.
	return mountstate.Increment(mountStatePath(localDir), "failedWritebacks", 1)
}

func countDirtyTrackedFiles(localDir string) int {
	if localDir == "" {
		return 0
	}
	var state struct {
		Files map[string]struct {
			Dirty bool `json:"dirty"`
		} `json:"files"`
	}
	payload, err := safefs.ReadUnder(localDir, ".relayfile-mount-state.json")
	if err != nil {
		return 0
	}
	if err := json.Unmarshal(payload, &state); err != nil {
		return 0
	}
	count := 0
	for _, tracked := range state.Files {
		if tracked.Dirty {
			count++
		}
	}
	return count
}

func countFilesInDir(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	count := 0
	for _, entry := range entries {
		if entry.IsDir() {
			if entry.Name() == "resolved" {
				continue
			}
			count += countFilesInDir(filepath.Join(dir, entry.Name()))
			continue
		}
		if !entry.IsDir() {
			count++
		}
	}
	return count
}

func countLines(root string, elem ...string) int {
	payload, err := safefs.ReadUnder(root, elem...)
	if err != nil || len(payload) == 0 {
		return 0
	}
	return bytes.Count(payload, []byte{'\n'})
}

func mountPIDFile(localDir string) string {
	return filepath.Join(localDir, ".relay", "mount.pid")
}

func mountLogFile(localDir string) string {
	return filepath.Join(localDir, ".relay", "mount.log")
}

func writeDaemonPIDState(path string, state daemonPIDState) error {
	payload, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeFileAtomically(path, payload, 0o644)
}

func readDaemonPID(localDir string) int {
	if localDir == "" {
		return 0
	}
	payload, err := safefs.ReadUnder(localDir, ".relay", "mount.pid")
	if err != nil {
		return 0
	}
	var state daemonPIDState
	if json.Unmarshal(payload, &state) == nil && state.PID > 0 {
		return state.PID
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(payload)))
	if err != nil {
		return 0
	}
	return pid
}

// readDaemonPIDState returns the structured pid state. ok is false for a
// missing, legacy bare-int, or unparseable pid file.
func readDaemonPIDState(localDir string) (daemonPIDState, bool) {
	if localDir == "" {
		return daemonPIDState{}, false
	}
	return readDaemonPIDStateFile(mountPIDFile(localDir))
}

func readDaemonPIDStateFile(pidFile string) (daemonPIDState, bool) {
	if strings.TrimSpace(pidFile) == "" {
		return daemonPIDState{}, false
	}
	payload, err := os.ReadFile(pidFile) // #nosec G304 -- the mount default or the operator's --pid-file; only the parsed fields are used
	if err != nil {
		return daemonPIDState{}, false
	}
	var state daemonPIDState
	if json.Unmarshal(payload, &state) == nil && state.PID > 0 {
		return state, true
	}
	return daemonPIDState{}, false
}

func resolvedSelfExecutable() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		return resolved
	}
	return exe
}

// verifyDaemonProcess decides whether the PID recorded for a workspace
// genuinely belongs to that workspace's relayfile daemon. It guards
// stop/restart against PID reuse and tampered/stale pid files causing a
// SIGTERM to an unrelated same-user process.
//
// Returns the recorded pid and whether it is safe to signal. When pid is
// non-zero but verified is false, the pid file is stale/tampered and the
// caller should clear it instead of signaling.
func verifyDaemonProcess(localDir, workspaceID string) (pid int, verified bool) {
	state, structured := readDaemonPIDState(localDir)
	if !structured {
		// Legacy bare-int or unreadable pid file: preserve the prior
		// liveness-only behavior so pre-existing daemons keep working.
		legacy := readDaemonPID(localDir)
		return legacy, legacy != 0
	}
	if state.PID <= 0 {
		return 0, false
	}
	if ws := strings.TrimSpace(workspaceID); ws != "" &&
		strings.TrimSpace(state.WorkspaceID) != "" && state.WorkspaceID != ws {
		return state.PID, false
	}
	if absLocal, err := filepath.Abs(localDir); err == nil && strings.TrimSpace(state.LocalDir) != "" {
		if filepath.Clean(state.LocalDir) != filepath.Clean(absLocal) {
			return state.PID, false
		}
	}
	// Best-effort: when the platform lets us resolve the running
	// process's executable, it must match the recorded daemon binary.
	if exe, known := processExecutablePath(state.PID); known {
		if state.Executable == "" {
			return state.PID, false
		}
		want := state.Executable
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
			exe = resolved
		}
		if filepath.Clean(exe) != filepath.Clean(want) {
			return state.PID, false
		}
	}
	return state.PID, true
}

func shouldRefuseCompetingMount(daemonized bool) bool {
	// Daemonized children must perform the same read-only discovery as their
	// foreground parent. The caller's own PID is excluded by
	// runningMountDaemons, so this does not self-refuse.
	return true
}

func workspaceNameForStart(workspaceID string) string {
	if record, ok := workspaceRecordByID(workspaceID); ok && strings.TrimSpace(record.Name) != "" {
		return record.Name
	}
	if record, ok := workspaceRecordByName(workspaceID); ok && strings.TrimSpace(record.Name) != "" {
		return record.Name
	}
	return workspaceID
}

func workspaceNameForLocalDir(localDir string) string {
	abs, err := filepath.Abs(localDir)
	if err != nil {
		abs = filepath.Clean(localDir)
	}
	catalog, err := loadWorkspaceCatalog()
	if err == nil {
		for _, record := range catalog.Workspaces {
			recorded, rerr := filepath.Abs(record.LocalDir)
			if rerr == nil && filepath.Clean(recorded) == filepath.Clean(abs) && strings.TrimSpace(record.Name) != "" {
				return record.Name
			}
		}
	}
	return abs
}

func runningMountDaemons(localDir, workspaceID, workspaceName string) ([]mountDaemonProcess, int, error) {
	processes := make([]mountDaemonProcess, 0, 2)
	seen := map[int]struct{}{}
	stalePID := 0

	discovered, err := discoverMountDaemonProcesses(localDir, workspaceID, workspaceName)
	if err != nil {
		return processes, stalePID, err
	}
	for _, process := range discovered {
		if process.PID == os.Getpid() {
			continue
		}
		if _, ok := seen[process.PID]; ok {
			continue
		}
		processes = append(processes, process)
		seen[process.PID] = struct{}{}
	}

	if pid, verified, strong := verifyDaemonProcessForDiscovery(localDir, workspaceID); pid != 0 && pid != os.Getpid() {
		_, foundByScan := seen[pid]
		switch {
		case !processAlive(pid):
			stalePID = pid
		case verified && strong && !foundByScan:
			processes = append(processes, mountDaemonProcess{PID: pid, Source: "pidfile"})
			seen[pid] = struct{}{}
		case verified && foundByScan:
			for i := range processes {
				if processes[i].PID == pid {
					processes[i].Source = "pidfile"
					break
				}
			}
		default:
			stalePID = pid
		}
	}
	return processes, stalePID, nil
}

func verifyDaemonProcessForDiscovery(localDir, workspaceID string) (pid int, verified bool, strong bool) {
	if state, structured := readDaemonPIDState(localDir); structured {
		pid, verified = verifyDaemonProcess(localDir, workspaceID)
		return pid, verified, verified && state.PID == pid
	}
	pid, verified = verifyDaemonProcess(localDir, workspaceID)
	return pid, verified, false
}

func discoverMountDaemonProcesses(localDir, workspaceID, workspaceName string) ([]mountDaemonProcess, error) {
	snapshots, err := listProcessCommands()
	if err != nil {
		return nil, err
	}
	processes := make([]mountDaemonProcess, 0)
	for _, snapshot := range snapshots {
		if snapshot.PID <= 0 || snapshot.PID == os.Getpid() {
			continue
		}
		if mountDaemonCommandMatches(snapshot.Command, localDir, workspaceID, workspaceName) {
			processes = append(processes, mountDaemonProcess{
				PID:     snapshot.PID,
				Command: snapshot.Command,
				Source:  "process-scan",
			})
		}
	}
	return processes, nil
}

func mountDaemonCommandMatches(command, localDir, workspaceID, workspaceName string) bool {
	command = strings.TrimSpace(command)
	if command == "" {
		return false
	}
	fields := strings.Fields(command)
	if len(fields) == 0 || !isRelayfileExecutable(fields[0]) {
		return false
	}
	if !commandHasMountSubcommand(fields) || commandHasOnceFlag(fields) {
		return false
	}
	// `mount --background` is a transient launcher. Only the child carrying
	// `--daemonized` serves the mount and should participate in discovery.
	if commandHasEnabledBoolFlag(fields, "background") && !commandHasEnabledBoolFlag(fields, "daemonized") {
		return false
	}
	targets := daemonWorkspaceTargets(workspaceID, workspaceName)
	if commandMatchesWorkspace(fields, targets) {
		return true
	}
	if commandMatchesLocalDir(command, fields, localDir) {
		return true
	}
	return false
}

func isRelayfileExecutable(arg0 string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(arg0)))
	base = strings.TrimSuffix(base, ".exe")
	if base == "" {
		return false
	}
	if base == "relayfile" {
		return true
	}
	return strings.HasPrefix(base, "relayfile-cli")
}

func commandHasMountSubcommand(fields []string) bool {
	for _, field := range fields {
		if field == "mount" || field == "start" || field == "on" {
			return true
		}
	}
	return false
}

func commandHasOnceFlag(fields []string) bool {
	return commandHasEnabledBoolFlag(fields, "once")
}

func commandHasEnabledBoolFlag(fields []string, name string) bool {
	longFlag := "--" + name
	shortFlag := "-" + name
	for _, field := range fields {
		if field == longFlag || field == shortFlag {
			return true
		}
		if strings.HasPrefix(field, longFlag+"=") || strings.HasPrefix(field, shortFlag+"=") {
			value := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(field, longFlag+"="), shortFlag+"="))
			if value == "" {
				return true
			}
			parsed, err := strconv.ParseBool(value)
			return err != nil || parsed
		}
	}
	return false
}

func daemonWorkspaceTargets(workspaceID, workspaceName string) []string {
	seen := map[string]struct{}{}
	targets := make([]string, 0, 2)
	for _, value := range []string{workspaceID, workspaceName} {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		targets = append(targets, value)
	}
	return targets
}

func commandMatchesWorkspace(fields []string, targets []string) bool {
	if len(targets) == 0 {
		return false
	}
	for i, field := range fields {
		for _, target := range targets {
			if field == target {
				return true
			}
			if strings.HasPrefix(field, "--workspace=") && strings.TrimPrefix(field, "--workspace=") == target {
				return true
			}
			if (field == "--workspace" || field == "-workspace") && i+1 < len(fields) && fields[i+1] == target {
				return true
			}
		}
	}
	return false
}

func commandMatchesLocalDir(_ string, fields []string, localDir string) bool {
	localDir = strings.TrimSpace(localDir)
	if localDir == "" {
		return false
	}
	absLocal, err := filepath.Abs(localDir)
	if err == nil {
		localDir = absLocal
	}
	cleanLocal := filepath.Clean(localDir)
	for i, field := range fields {
		if pathTokenMatchesLocalDir(field, cleanLocal) {
			return true
		}
		if strings.HasPrefix(field, "--local-dir=") &&
			pathTokenMatchesLocalDir(strings.TrimPrefix(field, "--local-dir="), cleanLocal) {
			return true
		}
		if (field == "--local-dir" || field == "-local-dir") && i+1 < len(fields) &&
			pathTokenMatchesLocalDir(fields[i+1], cleanLocal) {
			return true
		}
	}
	return false
}

func pathTokenMatchesLocalDir(token, cleanLocal string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	absToken, err := filepath.Abs(token)
	if err == nil {
		token = absToken
	}
	cleanToken := filepath.Clean(token)
	return cleanToken == cleanLocal ||
		strings.HasPrefix(cleanToken, cleanLocal+string(os.PathSeparator))
}

func defaultListProcessCommands() ([]processCommandSnapshot, error) {
	if runtime.GOOS == "windows" {
		return nil, nil
	}
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return nil, err
	}
	return parseProcessCommandSnapshot(out), nil
}

func parseProcessCommandSnapshot(out []byte) []processCommandSnapshot {
	lines := strings.Split(string(out), "\n")
	snapshots := make([]processCommandSnapshot, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 0 {
			continue
		}
		command := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
		if command == "" {
			continue
		}
		snapshots = append(snapshots, processCommandSnapshot{PID: pid, Command: command})
	}
	return snapshots
}

func daemonStatusLine(record workspaceRecord) string {
	running, _, err := runningMountDaemons(record.LocalDir, record.ID, record.Name)
	if err != nil {
		if pid := readDaemonPID(record.LocalDir); pid != 0 {
			return fmt.Sprintf("daemon: running (pid %d)", pid)
		}
		return "daemon: not running"
	}
	if len(running) == 0 {
		if pid := readDaemonPID(record.LocalDir); pid != 0 {
			return fmt.Sprintf("daemon: running (pid %d)", pid)
		}
		return "daemon: not running"
	}
	if hasPIDFileDaemon(running) {
		pidfileDaemons, orphanDaemons := partitionDaemonSources(running)
		if len(orphanDaemons) > 0 {
			return fmt.Sprintf("daemon: running (%s); orphan (%s)", formatDaemonPIDs(pidfileDaemons), formatDaemonPIDs(orphanDaemons))
		}
		return fmt.Sprintf("daemon: running (%s)", formatDaemonPIDs(pidfileDaemons))
	}
	return fmt.Sprintf("daemon: orphan (%s)", formatDaemonPIDs(running))
}

func partitionDaemonSources(processes []mountDaemonProcess) ([]mountDaemonProcess, []mountDaemonProcess) {
	pidfileDaemons := make([]mountDaemonProcess, 0, len(processes))
	orphanDaemons := make([]mountDaemonProcess, 0)
	for _, process := range processes {
		if process.Source == "pidfile" {
			pidfileDaemons = append(pidfileDaemons, process)
			continue
		}
		orphanDaemons = append(orphanDaemons, process)
	}
	return pidfileDaemons, orphanDaemons
}

func hasPIDFileDaemon(processes []mountDaemonProcess) bool {
	for _, process := range processes {
		if process.Source == "pidfile" {
			return true
		}
	}
	return false
}

func formatDaemonPIDs(processes []mountDaemonProcess) string {
	pids := make([]int, 0, len(processes))
	seen := map[int]struct{}{}
	for _, process := range processes {
		if process.PID <= 0 {
			continue
		}
		if _, ok := seen[process.PID]; ok {
			continue
		}
		seen[process.PID] = struct{}{}
		pids = append(pids, process.PID)
	}
	sort.Ints(pids)
	parts := make([]string, 0, len(pids))
	for _, pid := range pids {
		parts = append(parts, fmt.Sprintf("pid %d", pid))
	}
	return strings.Join(parts, ", ")
}

var (
	daemonGracefulStopTimeout = 5 * time.Second
	daemonForceStopTimeout    = 2 * time.Second
)

func stopWorkspaceMountDaemons(record workspaceRecord, stdout io.Writer, tolerateMissing bool) error {
	running, stalePID, err := runningMountDaemons(record.LocalDir, record.ID, record.Name)
	if err != nil {
		return fmt.Errorf("discover running mounts for %s: %w", record.Name, err)
	}
	if stalePID != 0 {
		if rerr := os.Remove(mountPIDFile(record.LocalDir)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("failed to clear stale background mount state for %s: %w", record.Name, rerr)
		}
		fmt.Fprintf(stdout, "Cleared stale background mount state for %s (pid %d was not a relayfile daemon)\n", record.Name, stalePID)
	}
	if len(running) == 0 {
		if stalePID != 0 {
			return nil
		}
		if tolerateMissing {
			return nil
		}
		return fmt.Errorf("no running mount found for workspace %s", record.Name)
	}
	stopped := make([]mountDaemonProcess, 0, len(running))
	for _, daemon := range running {
		process, perr := os.FindProcess(daemon.PID)
		if perr != nil {
			return fmt.Errorf("failed to find background mount for %s (pid %d): %w", record.Name, daemon.PID, perr)
		}
		if serr := signalDaemonStop(process); serr != nil {
			if isProcessAlreadyGone(serr) {
				if rerr := os.Remove(mountPIDFile(record.LocalDir)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					return fmt.Errorf("failed to clear stale background mount state for %s (pid %d): %w", record.Name, daemon.PID, rerr)
				}
				fmt.Fprintf(stdout, "Cleared stale background mount state for %s (pid %d)\n", record.Name, daemon.PID)
				continue
			}
			return fmt.Errorf("failed to stop background mount for %s (pid %d): %w", record.Name, daemon.PID, serr)
		}
		stopped = append(stopped, daemon)
	}
	if len(stopped) == 0 {
		return nil
	}
	if werr := waitForDaemonDiscoveryClear(record.LocalDir, record.ID, record.Name, stopped, daemonGracefulStopTimeout); werr != nil {
		var aliveErr daemonStillAliveError
		if !errors.As(werr, &aliveErr) {
			return werr
		}
		fmt.Fprintf(stdout, "Background mount for %s did not exit after SIGTERM; sending SIGKILL (%s)\n", record.Name, formatDaemonPIDs(stopped))
		for _, daemon := range stopped {
			process, perr := os.FindProcess(daemon.PID)
			if perr != nil {
				return fmt.Errorf("failed to find background mount for %s (pid %d) for force stop: %w", record.Name, daemon.PID, perr)
			}
			if kerr := forceDaemonStop(process); kerr != nil && !isProcessAlreadyGone(kerr) {
				return fmt.Errorf("failed to force stop background mount for %s (pid %d): %w", record.Name, daemon.PID, kerr)
			}
		}
		if werr := waitForDaemonDiscoveryClear(record.LocalDir, record.ID, record.Name, stopped, daemonForceStopTimeout); werr != nil {
			return werr
		}
	}
	_ = os.Remove(mountPIDFile(record.LocalDir))
	fmt.Fprintf(stdout, "Stopped background mount for %s (%s)\n", record.Name, formatDaemonPIDs(stopped))
	return nil
}

type daemonStillAliveError struct {
	timeout time.Duration
	running []mountDaemonProcess
}

func (e daemonStillAliveError) Error() string {
	return fmt.Sprintf("daemon still alive after %s (%s)", e.timeout, formatDaemonPIDs(e.running))
}

func waitForDaemonDiscoveryClear(localDir, workspaceID, workspaceName string, signaled []mountDaemonProcess, timeout time.Duration) error {
	if len(signaled) == 0 {
		return nil
	}
	const pollInterval = 50 * time.Millisecond
	deadline := time.Now().Add(timeout)
	for {
		running, err := discoverMountDaemonProcesses(localDir, workspaceID, workspaceName)
		if err != nil {
			return fmt.Errorf("confirm daemon stop: %w", err)
		}
		stillAlive := signaledDaemonsStillAlive(signaled, running)
		if len(stillAlive) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return daemonStillAliveError{timeout: timeout, running: stillAlive}
		}
		time.Sleep(pollInterval)
	}
}

func signaledDaemonsStillAlive(signaled, discovered []mountDaemonProcess) []mountDaemonProcess {
	if len(signaled) == 0 {
		return nil
	}
	discoveredByPID := map[int]mountDaemonProcess{}
	for _, daemon := range discovered {
		if daemon.PID > 0 {
			discoveredByPID[daemon.PID] = daemon
		}
	}
	stillAlive := make([]mountDaemonProcess, 0, len(signaled))
	seen := map[int]struct{}{}
	for _, daemon := range signaled {
		if daemon.PID <= 0 {
			continue
		}
		if _, ok := seen[daemon.PID]; ok {
			continue
		}
		seen[daemon.PID] = struct{}{}
		if discoveredDaemon, ok := discoveredByPID[daemon.PID]; ok {
			stillAlive = append(stillAlive, discoveredDaemon)
			continue
		}
		if processAlive(daemon.PID) {
			stillAlive = append(stillAlive, daemon)
		}
	}
	return stillAlive
}

func rotateLogFile(path string) error {
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Size() < 10*1024*1024 {
		return nil
	}
	_ = os.Remove(path + ".3")
	for idx := 2; idx >= 1; idx-- {
		src := fmt.Sprintf("%s.%d", path, idx)
		dst := fmt.Sprintf("%s.%d", path, idx+1)
		if _, err := os.Stat(src); err == nil {
			if err := os.Rename(src, dst); err != nil {
				return err
			}
		}
	}
	return os.Rename(path, path+".1")
}

func integrationConnectionPath(localDir, provider string) string {
	return filepath.Join(localDir, ".relay", "integrations", provider+".json")
}

func saveIntegrationConnection(localDir string, state integrationConnectionState) error {
	if localDir == "" || strings.TrimSpace(state.Provider) == "" {
		return nil
	}
	if err := ensureMountRuntimeLayout(localDir); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeFileAtomically(integrationConnectionPath(localDir, state.Provider), payload, 0o644)
}

func loadSavedConnection(localDir, provider string) integrationConnectionState {
	if localDir == "" || strings.TrimSpace(provider) == "" {
		return integrationConnectionState{}
	}
	payload, err := safefs.ReadUnder(localDir, ".relay", "integrations", provider+".json")
	if err != nil {
		return integrationConnectionState{}
	}
	var state integrationConnectionState
	if err := json.Unmarshal(payload, &state); err != nil {
		return integrationConnectionState{}
	}
	return state
}

func loadSavedConnectionID(localDir, provider string) string {
	state := loadSavedConnection(localDir, provider)
	return strings.TrimSpace(state.ConnectionID)
}

func markProviderDisconnected(localDir, provider, localLayout string) error {
	if localDir == "" {
		return nil
	}
	providerPath := filepath.Join(localDir, providerRootDir(provider))
	if strings.TrimSpace(localLayout) == mountscope.LayoutScoped {
		// Scoped child roots own runtime state under .relay. Remove only
		// mirrored provider content; recursively deleting the child would
		// destroy outbox/dead-letter/retry state while a syncer may use it.
		if err := removeScopedProviderContent(providerPath); err != nil {
			return err
		}
	} else {
		_ = os.RemoveAll(providerPath)
	}
	if err := ensureMountRuntimeLayout(localDir); err != nil {
		return err
	}
	marker := map[string]string{
		"provider":       provider,
		"disconnectedAt": time.Now().UTC().Format(time.RFC3339),
	}
	payload, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if err := writeFileAtomically(filepath.Join(localDir, ".relay", "disconnected", provider+".json"), payload, 0o644); err != nil {
		return err
	}
	_ = os.Remove(integrationConnectionPath(localDir, provider))
	return nil
}

func removeScopedProviderContent(root string) error {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == mountscope.RuntimeTopLevel {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if entry.IsDir() {
			if err := removeScopedProviderContent(path); err != nil {
				return err
			}
			// Remove now-empty mirror directories, but retain any directory
			// that still contains a nested runtime tree.
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) {
				return err
			}
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// providerRootDir maps a provider id to the directory name it occupies
// inside the local mirror. The mapping must stay aligned with the
// `vfsRoot` values that fallbackIntegrationCatalog and the cloud
// catalog endpoint advertise — otherwise status probes and disconnect
// cleanup would target the wrong path for that provider.
func providerRootDir(provider string) string {
	return mountscope.ProviderRoot(provider)
}

func writeJSON(w io.Writer, value any) error {
	payload, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	_, err = w.Write(payload)
	return err
}

func writeFileAtomically(path string, payload []byte, perm os.FileMode) error {
	mkdir := safefs.MkdirShared
	if perm&0o077 == 0 {
		mkdir = safefs.MkdirPrivate
	}
	if err := mkdir(filepath.Dir(path)); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func parseRFC3339(value string) (time.Time, bool) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func defaultIfBlank(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func firstArg(fs *flag.FlagSet) string {
	if fs.NArg() == 0 {
		return ""
	}
	return fs.Arg(0)
}

func formatLag(seconds int) string {
	if seconds <= 0 {
		return "0s"
	}
	return (time.Duration(seconds) * time.Second).String()
}

func humanizeRecentTime(value string) string {
	parsed, ok := parseRFC3339(value)
	if !ok {
		return value
	}
	ago := time.Since(parsed)
	if ago < time.Second {
		return "just now"
	}
	return fmt.Sprintf("%s ago", ago.Round(time.Second).String())
}

func maxLagSeconds(providers []syncProviderStatus) int {
	maxLag := 0
	for _, provider := range providers {
		if provider.LagSeconds > maxLag {
			maxLag = provider.LagSeconds
		}
	}
	return maxLag
}

func syncerClient(syncer *mountsync.Syncer) (*mountsync.HTTPClient, bool) {
	return syncer.HTTPClient()
}

const (
	writebackFailureBodyLimit = 1024
	writebackMaxHTTPAttempts  = 4
)

type writebackFailureTransport struct {
	base     http.RoundTripper
	localDir string
	logger   *log.Logger
	mu       sync.Mutex
	attempts map[string]int
	// firstAttemptAt tracks the timestamp of the first failed attempt per
	// request key so the dead-letter sidecar can populate `firstAttemptAt`
	// when retries are exhausted.
	firstAttemptAt map[string]time.Time
}

type writebackFailureSample struct {
	OpID          string
	Path          string
	Status        int
	Body          string
	BodyTruncated bool
}

type replayReadCloser struct {
	reader io.Reader
	closer io.Closer
}

func (r replayReadCloser) Read(p []byte) (int, error) {
	return r.reader.Read(p)
}

func (r replayReadCloser) Close() error {
	return r.closer.Close()
}

func newWritebackFailureTransport(localDir string, logger *log.Logger, base http.RoundTripper) *writebackFailureTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	if logger == nil {
		logger = log.Default()
	}
	return &writebackFailureTransport{
		base:           base,
		localDir:       localDir,
		logger:         logger,
		attempts:       map[string]int{},
		firstAttemptAt: map[string]time.Time{},
	}
}

func (t *writebackFailureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	writebackRequest := isWritebackRequest(req)
	requestBody := ""
	if writebackRequest {
		requestBody = readAndRestoreWritebackRequestBody(req)
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || !writebackRequest {
		return resp, err
	}
	key := writebackAttemptKey(req)
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		t.clearAttempt(key)
		return resp, nil
	}

	sample := sampleWritebackFailure(req, resp, requestBody)
	attempts, firstAttemptAt := t.recordFailureAttempt(key)
	if t.logger != nil {
		t.logger.Printf("WARN writeback request failed opId=%s path=%s status=%d bodyTruncated=%t body=%q",
			sample.OpID, sample.Path, sample.Status, sample.BodyTruncated, sample.Body)
	}
	if err := incrementFailedWritebacksInState(t.localDir); err != nil && t.logger != nil {
		t.logger.Printf("WARN failed to persist failedWritebacks path=%s error=%v", sample.Path, err)
	}
	if writebackRetriesExhausted(resp.StatusCode, attempts) {
		if err := writeDeadLetterWriteback(t.localDir, sample, attempts, firstAttemptAt); err != nil && t.logger != nil {
			t.logger.Printf("WARN failed to write dead-letter opId=%s path=%s error=%v", sample.OpID, sample.Path, err)
		}
		t.clearAttempt(key)
	}
	return resp, nil
}

func isWritebackRequest(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	switch req.Method {
	case http.MethodPut:
		return strings.HasSuffix(req.URL.Path, "/fs/file")
	case http.MethodPost:
		return strings.HasSuffix(req.URL.Path, "/fs/bulk")
	default:
		return false
	}
}

func writebackAttemptKey(req *http.Request) string {
	if req == nil || req.URL == nil {
		return ""
	}
	return req.Method + " " + req.URL.String()
}

func (t *writebackFailureTransport) recordFailureAttempt(key string) (int, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.attempts[key]++
	if _, ok := t.firstAttemptAt[key]; !ok {
		t.firstAttemptAt[key] = time.Now().UTC()
	}
	return t.attempts[key], t.firstAttemptAt[key]
}

func (t *writebackFailureTransport) clearAttempt(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.attempts, key)
	delete(t.firstAttemptAt, key)
}

func readAndRestoreWritebackRequestBody(req *http.Request) string {
	if req == nil || req.Body == nil {
		return ""
	}
	bodyBytes, err := io.ReadAll(req.Body)
	if err != nil {
		return ""
	}
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	return string(bodyBytes)
}

func sampleWritebackFailure(req *http.Request, resp *http.Response, requestBody string) writebackFailureSample {
	path := writebackFailurePath(req, requestBody)
	var bodyBytes []byte
	bodyTruncated := false
	if resp.Body != nil {
		bodyBytes, _ = io.ReadAll(io.LimitReader(resp.Body, writebackFailureBodyLimit))
		bodyTruncated = responseBodyWasTruncated(resp, len(bodyBytes))
		resp.Body = replayReadCloser{
			reader: io.MultiReader(bytes.NewReader(bodyBytes), resp.Body),
			closer: resp.Body,
		}
	}
	body := string(bodyBytes)
	opID := writebackFailureOpID(req, resp, body)
	return writebackFailureSample{
		OpID:          opID,
		Path:          path,
		Status:        resp.StatusCode,
		Body:          body,
		BodyTruncated: bodyTruncated,
	}
}

func writebackFailurePath(req *http.Request, requestBody string) string {
	if req == nil || req.URL == nil {
		return ""
	}
	if req.Method == http.MethodPut {
		return normalizeWritebackFailurePath(req.URL.Query().Get("path"))
	}
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/fs/bulk") {
		return ""
	}
	var payload struct {
		Files []struct {
			Path string `json:"path"`
		} `json:"files"`
	}
	if err := json.Unmarshal([]byte(requestBody), &payload); err != nil || len(payload.Files) == 0 {
		return ""
	}
	paths := make([]string, 0, len(payload.Files))
	for _, file := range payload.Files {
		if path := normalizeWritebackFailurePath(file.Path); path != "" {
			paths = append(paths, path)
		}
	}
	return strings.Join(paths, ",")
}

func normalizeWritebackFailurePath(path string) string {
	path = strings.TrimSpace(strings.ReplaceAll(path, "\\", "/"))
	if path == "" {
		return ""
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	for strings.Contains(path, "//") {
		path = strings.ReplaceAll(path, "//", "/")
	}
	return path
}

func responseBodyWasTruncated(resp *http.Response, sampled int) bool {
	if resp == nil {
		return false
	}
	if resp.ContentLength > int64(sampled) {
		return true
	}
	return resp.ContentLength < 0 && sampled == writebackFailureBodyLimit
}

func writebackFailureOpID(req *http.Request, resp *http.Response, body string) string {
	for _, key := range []string{"X-Relayfile-Op-Id", "X-Operation-Id", "X-Op-Id"} {
		if resp != nil {
			if value := safeWritebackOpID(resp.Header.Get(key)); value != "" {
				return value
			}
		}
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err == nil {
		for _, key := range []string{"opId", "opID", "operationId", "id"} {
			if value, ok := payload[key].(string); ok {
				if opID := safeWritebackOpID(value); opID != "" {
					return opID
				}
			}
		}
	}
	if req != nil {
		if correlation := strings.TrimSpace(req.Header.Get("X-Correlation-Id")); correlation != "" {
			return "op_failed_" + strings.TrimPrefix(correlation, "corr_")
		}
	}
	return fmt.Sprintf("op_failed_%d", time.Now().UTC().UnixNano())
}

func safeWritebackOpID(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || value == "." || value == ".." || strings.ContainsAny(value, `/\`) {
		return ""
	}
	return value
}

func writebackRetriesExhausted(status, attempts int) bool {
	if status == http.StatusTooManyRequests || (status >= 500 && status <= 599) {
		return attempts >= writebackMaxHTTPAttempts
	}
	return true
}

func writeDeadLetterWriteback(localDir string, sample writebackFailureSample, attempts int, firstAttemptAt time.Time) error {
	opID := safeWritebackOpID(sample.OpID)
	if strings.TrimSpace(localDir) == "" || opID == "" {
		return nil
	}
	now := time.Now().UTC()
	if firstAttemptAt.IsZero() {
		firstAttemptAt = now
	}
	record := struct {
		OpID       string `json:"opId"`
		Path       string `json:"path"`
		Attempts   int    `json:"attempts"`
		LastStatus int    `json:"lastStatus"`
		LastBody   string `json:"lastBody"`
		Timestamp  string `json:"ts"`
	}{
		OpID:       opID,
		Path:       sample.Path,
		Attempts:   attempts,
		LastStatus: sample.Status,
		LastBody:   sample.Body,
		Timestamp:  now.Format(time.RFC3339),
	}
	payload, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	// Marshal the sidecar BEFORE either file lands on disk so a sidecar
	// serialization error fails the whole operation without leaving an
	// orphan payload. Consumers (CLI `writeback list`, FUSE readers,
	// replay tooling) rely on both files being present together.
	sidecar, err := writeback.MarshalSidecar(writeback.ErrorContext{
		Code:             classifyDeadLetterSidecarCode(sample.Status),
		Message:          deadLetterErrorMessage(sample),
		ProviderStatus:   sample.Status,
		ProviderResponse: deadLetterProviderResponse(sample),
		Attempts:         attempts,
		FirstAttemptAt:   firstAttemptAt,
		LastAttemptAt:    now,
		OpID:             opID,
	})
	if err != nil {
		return err
	}
	dir := deadLetterDirFor(localDir)
	if err := safefs.MkdirShared(dir); err != nil {
		return err
	}
	payloadPath := filepath.Join(dir, opID+".json")
	sidecarPath := deadLetterErrorPathFor(localDir, opID)
	if err := writeFileAtomically(payloadPath, payload, 0o644); err != nil {
		return err
	}
	// If the sidecar write fails after the payload has landed, remove the
	// payload so the dead-letter directory never holds a half-committed
	// record. Best-effort: a remove failure is still surfaced as the
	// underlying sidecar-write error, not masked.
	if err := writeFileAtomically(sidecarPath, sidecar, 0o644); err != nil {
		_ = os.Remove(payloadPath)
		return err
	}
	return nil
}

// classifyDeadLetterSidecarCode maps an upstream HTTP status to the four
// sidecar codes enumerated in `schemas/relay/dead-letter-error.schema.json`.
// 4xx (non-429) is non-retryable provider error; 5xx and 429 retried until
// exhaustion become `provider_5xx_exhausted`. Statuses below 400 or zero
// indicate a transport-level failure recorded as a timeout.
func classifyDeadLetterSidecarCode(status int) writeback.ErrorCode {
	switch {
	case status >= 400 && status < 500 && status != http.StatusTooManyRequests:
		return writeback.CodeProvider4xx
	case status == http.StatusTooManyRequests, status >= 500 && status <= 599:
		return writeback.CodeProvider5xxExhaust
	default:
		return writeback.CodeTimeout
	}
}

func deadLetterErrorMessage(sample writebackFailureSample) string {
	if msg := strings.TrimSpace(sample.Body); msg != "" {
		return fmt.Sprintf("writeback failed with HTTP %d: %s", sample.Status, msg)
	}
	return fmt.Sprintf("writeback failed with HTTP %d after retries", sample.Status)
}

// deadLetterProviderResponse returns the provider response body as either a
// decoded object/array (matching the schema's `type: ["object", "array"]`)
// or, when the body is not JSON, an envelope object preserving the raw bytes.
// Returning `nil` would drop the field entirely; the lead plan requires the
// raw upstream response be retained for replay/debugging.
func deadLetterProviderResponse(sample writebackFailureSample) interface{} {
	body := strings.TrimSpace(sample.Body)
	if body == "" {
		return nil
	}
	var decoded interface{}
	if err := json.Unmarshal([]byte(body), &decoded); err == nil {
		switch decoded.(type) {
		case map[string]interface{}, []interface{}:
			return decoded
		}
	}
	return map[string]interface{}{
		"raw":       sample.Body,
		"truncated": sample.BodyTruncated,
	}
}

func readDeadLetterErrorSidecar(localDir, opID string) (deadLetterErrorDetail, bool, error) {
	opID = safeWritebackOpID(opID)
	if strings.TrimSpace(localDir) == "" || opID == "" {
		return deadLetterErrorDetail{}, false, nil
	}
	payload, err := safefs.ReadUnder(deadLetterDirFor(localDir), filepath.Base(deadLetterErrorPathFor(localDir, opID)))
	if err != nil {
		if os.IsNotExist(err) {
			return deadLetterErrorDetail{}, false, nil
		}
		return deadLetterErrorDetail{}, false, err
	}
	var detail deadLetterErrorDetail
	if err := json.Unmarshal(payload, &detail); err != nil {
		return deadLetterErrorDetail{}, false, fmt.Errorf("invalid dead-letter sidecar %s: %w", deadLetterErrorPathFor(localDir, opID), err)
	}
	return detail, true, nil
}

func relayfileTokenNeedsRefresh(token string) bool {
	claims, ok := parseJWTClaims(token)
	if !ok {
		return false
	}
	expUnix, ok := claims["exp"].(float64)
	if !ok {
		return false
	}
	exp := time.Unix(int64(expUnix), 0)
	threshold := 5 * time.Minute
	if iatUnix, ok := claims["iat"].(float64); ok {
		issuedAt := time.Unix(int64(iatUnix), 0)
		lifetime := exp.Sub(issuedAt)
		if lifetime > 0 {
			candidate := lifetime / 10
			if candidate > threshold {
				threshold = candidate
			}
		}
	}
	return !time.Now().UTC().Before(exp.Add(-threshold))
}

func parseJWTClaims(token string) (map[string]any, bool) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.URLEncoding.DecodeString(parts[1])
	}
	if err != nil {
		return nil, false
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, false
	}
	return claims, true
}

func isMountAuthError(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *mountsync.HTTPError
	return errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusUnauthorized || httpErr.StatusCode == http.StatusForbidden)
}

func buildCloudURL(baseURL, path string) (*url.URL, error) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = defaultCloudAPIURL
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("cloud API URL must be absolute: %s", baseURL)
	}
	if !strings.HasSuffix(parsed.Path, "/") {
		parsed.Path += "/"
	}
	return parsed.ResolveReference(&url.URL{Path: strings.TrimLeft(path, "/")}), nil
}

func randomURLSafe(bytesCount int) (string, error) {
	if bytesCount <= 0 {
		bytesCount = 24
	}
	buf := make([]byte, bytesCount)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func remoteWorkspaceNames(response adminWorkspaceList) []string {
	set := map[string]struct{}{}
	for _, workspaceID := range response.WorkspaceIDs {
		workspaceID = strings.TrimSpace(workspaceID)
		if workspaceID != "" {
			set[workspaceID] = struct{}{}
		}
	}
	if len(set) == 0 && len(response.Workspaces) > 0 {
		var workspaceIDs []string
		if err := json.Unmarshal(response.Workspaces, &workspaceIDs); err == nil {
			for _, workspaceID := range workspaceIDs {
				workspaceID = strings.TrimSpace(workspaceID)
				if workspaceID != "" {
					set[workspaceID] = struct{}{}
				}
			}
		} else {
			var workspaceMap map[string]json.RawMessage
			if err := json.Unmarshal(response.Workspaces, &workspaceMap); err == nil {
				for workspaceID := range workspaceMap {
					workspaceID = strings.TrimSpace(workspaceID)
					if workspaceID != "" {
						set[workspaceID] = struct{}{}
					}
				}
			}
		}
	}
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func normalizeFlagArgs(args []string, flags map[string]bool) []string {
	if len(args) == 0 {
		return nil
	}
	flagArgs := make([]string, 0, len(args))
	positionalArgs := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionalArgs = append(positionalArgs, args[i+1:]...)
			break
		}
		name, ok, hasInlineValue := parseFlagName(arg)
		if !ok {
			positionalArgs = append(positionalArgs, arg)
			continue
		}
		flagArgs = append(flagArgs, arg)
		if takesValue, known := flags[name]; known && takesValue && !hasInlineValue && i+1 < len(args) {
			i++
			flagArgs = append(flagArgs, args[i])
		}
	}
	return append(flagArgs, positionalArgs...)
}

func parseFlagName(arg string) (name string, ok bool, hasInlineValue bool) {
	if !strings.HasPrefix(arg, "-") || arg == "-" {
		return "", false, false
	}
	trimmed := strings.TrimLeft(arg, "-")
	if trimmed == "" {
		return "", false, false
	}
	name = trimmed
	if idx := strings.IndexByte(trimmed, '='); idx >= 0 {
		name = trimmed[:idx]
		hasInlineValue = true
	}
	return name, true, hasInlineValue
}

func resolveServer(flagValue string, creds credentials) string {
	if value := strings.TrimSpace(flagValue); value != "" {
		return value
	}
	if value := strings.TrimSpace(os.Getenv("RELAYFILE_SERVER")); value != "" {
		return value
	}
	if value := strings.TrimSpace(os.Getenv("RELAYFILE_BASE_URL")); value != "" {
		return value
	}
	if value := strings.TrimSpace(creds.Server); value != "" {
		return value
	}
	return defaultServerURL
}

func resolveToken(flagValue string, creds credentials) string {
	if value := strings.TrimSpace(flagValue); value != "" {
		return value
	}
	if value := strings.TrimSpace(os.Getenv("RELAYFILE_TOKEN")); value != "" {
		return value
	}
	return strings.TrimSpace(creds.Token)
}

func resolveExplicitToken(flagValue string) string {
	if value := strings.TrimSpace(flagValue); value != "" {
		return value
	}
	return strings.TrimSpace(os.Getenv("RELAYFILE_TOKEN"))
}

func envOrDefault(name, fallback string) string {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	return value
}

func durationEnv(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	if raw == "-1" {
		return -1
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		log.Printf("invalid %s=%q, using fallback %s", name, raw, fallback.String())
		return fallback
	}
	return value
}

func parseDurationWithNegativeOne(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "-1" {
		return -1, nil
	}
	return time.ParseDuration(raw)
}

func intEnv(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		log.Printf("invalid %s=%q, using fallback %d", name, raw, fallback)
		return fallback
	}
	return value
}

func floatEnv(name string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		log.Printf("invalid %s=%q, using fallback %f", name, raw, fallback)
		return fallback
	}
	return value
}

func boolEnv(name string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		log.Printf("invalid %s=%q, using fallback %t", name, raw, fallback)
		return fallback
	}
	return value
}

func boolPtr(value bool) *bool {
	return &value
}

// defaultStartupJitter spreads the first (possibly full-tree) sync of mounts
// that start in the same instant — scheduled sandboxes at a cron boundary, and
// every scoped runner of one mount — so they do not all hit the
// single-threaded workspace Durable Object in the same second. Mirrors
// cmd/relayfile-mount.
const (
	defaultStartupJitter = 5 * time.Second
	maxStartupJitter     = 5 * time.Minute
)

// startupSplaySample draws the uniform sample for the startup splay; tests pin
// it so a wait can be asserted without depending on a random draw.
var startupSplaySample = jitter.Float64

func clampStartupJitter(value time.Duration) time.Duration {
	if value < 0 {
		return 0
	}
	if value > maxStartupJitter {
		return maxStartupJitter
	}
	return value
}

// startupSplayDelay maps a uniform sample in [0,1) onto [0, max).
func startupSplayDelay(max time.Duration, sample float64) time.Duration {
	max = clampStartupJitter(max)
	if max == 0 || sample <= 0 {
		return 0
	}
	if sample >= 1 {
		sample = math.Nextafter(1, 0)
	}
	return time.Duration(sample * float64(max))
}

func clampJitterRatio(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}

func enforcePollIntervalFloor(interval time.Duration) time.Duration {
	if interval > 0 && interval < minMountPollInterval {
		return minMountPollInterval
	}
	return interval
}

func jitteredIntervalWithSample(base time.Duration, jitterRatio, sample float64) time.Duration {
	if base <= 0 {
		return 0
	}
	jitterRatio = clampJitterRatio(jitterRatio)
	if jitterRatio == 0 {
		return enforcePollIntervalFloor(base)
	}
	if sample < 0 {
		sample = 0
	} else if sample > 1 {
		sample = 1
	}
	factor := 1 + ((sample*2)-1)*jitterRatio
	if factor < 0 {
		factor = 0
	}
	delay := time.Duration(float64(base) * factor)
	if delay < time.Millisecond {
		return time.Millisecond
	}
	return enforcePollIntervalFloor(delay)
}

var spawnBackgroundMountProcessFn = spawnBackgroundMountProcess

func spawnBackgroundMountProcess(originalArgs, resolvedRemotePaths []string, localDir, pidFile, logFile, localLayout string) error {
	if err := prepareBackgroundMountLayout(localDir, logFile, localLayout); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	filteredArgs := resolvedBackgroundMountArgs(originalArgs, resolvedRemotePaths)
	childArgs := append([]string{"mount"}, filteredArgs...)
	childArgs = append(childArgs, "--daemonized", "--pid-file", pidFile, "--log-file", logFile)
	logHandle, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644) // #nosec G302 G304 -- .relay/mount.log is a documented mount file that agents read; its path is the mount default or the operator's --log-file
	if err != nil {
		return err
	}
	defer logHandle.Close()
	cmd := exec.Command(executable, childArgs...) // #nosec G204 -- re-executes this binary (os.Executable) with the user's own arguments
	cmd.Stdout = logHandle
	cmd.Stderr = logHandle
	if err := configureDetachedProcess(cmd); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	childPID := cmd.Process.Pid
	childExited := make(chan error, 1)
	go func() {
		childExited <- cmd.Wait()
	}()
	// Publish an ownership record before waiting. The daemon writes its full
	// state once initialization reaches the registration point, but a bounded
	// wait must not release the only exclusion against a second background
	// start while this child is still alive and unregistered.
	if err := writeDaemonPIDStateIfAbsent(pidFile, daemonPIDState{
		PID:        childPID,
		LocalDir:   localDir,
		LogFile:    logFile,
		StartedAt:  time.Now().UTC().Format(time.RFC3339),
		Executable: executable,
	}); err != nil {
		_ = cmd.Process.Kill()
		<-childExited
		return fmt.Errorf("record background mount process %d before registration: %w", childPID, err)
	}
	if err := waitForBackgroundMountRegistration(pidFile, localDir, childPID, childExited, 10*time.Second); err != nil {
		if !processAlive(childPID) {
			if state, structured := readDaemonPIDStateFile(pidFile); structured && state.PID == childPID {
				_ = os.Remove(pidFile)
			}
		}
		return err
	}
	fmt.Fprintf(os.Stdout, "Mirror started in background at %s. Logs: %s\n", localDir, logFile)
	return nil
}

func writeDaemonPIDStateIfAbsent(path string, state daemonPIDState) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("empty daemon pid file path")
	}
	if err := safefs.MkdirShared(filepath.Dir(path)); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) // #nosec G302 G304 -- the pid file is a documented mount file read by other local tools; its path is the mount default or the operator's --pid-file
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	if _, err := file.Write(payload); err != nil {
		_ = os.Remove(path)
		return err
	}
	return file.Close()
}

var backgroundMountRegistrationTimeout = 2 * time.Minute

func waitForBackgroundMountRegistration(pidFile, localDir string, childPID int, childExited <-chan error, slowNoticeAfter time.Duration) error {
	slowNoticeAt := time.Now().Add(slowNoticeAfter)
	deadline := time.Now().Add(backgroundMountRegistrationTimeout)
	slowNoticeLogged := false
	for {
		state, structured := readDaemonPIDStateFile(pidFile)
		if structured && state.Registered && state.PID == childPID {
			return nil
		}
		select {
		case exitErr := <-childExited:
			return fmt.Errorf(
				"background mount process %d exited before registering its daemon state for %s: %v",
				childPID,
				localDir,
				exitErr,
			)
		default:
		}
		if !time.Now().Before(deadline) {
			// The child is still alive but has not become authoritative. Keep the
			// PID/log/state paths intact so an operator can inspect or reconcile a
			// late registration; do not leave the foreground caller waiting forever.
			logPath := mountLogFile(localDir)
			if registeredState, registeredStructured := readDaemonPIDStateFile(pidFile); registeredStructured && strings.TrimSpace(registeredState.LogFile) != "" {
				logPath = registeredState.LogFile
			}
			return fmt.Errorf(
				"background mount process %d did not register daemon state within %s for %s; child may still be initializing (pid file: %s, log: %s). If it remains stuck, run `%s stop %s` to release the mount",
				childPID,
				backgroundMountRegistrationTimeout,
				localDir,
				pidFile,
				logPath,
				programName(),
				workspaceNameForLocalDir(localDir),
			)
		}
		if !slowNoticeLogged && slowNoticeAfter > 0 && time.Now().After(slowNoticeAt) {
			log.Printf(
				"background mount process %d is still initializing for %s; waiting for daemon registration",
				childPID,
				localDir,
			)
			slowNoticeLogged = true
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func resolvedBackgroundMountArgs(originalArgs, resolvedRemotePaths []string) []string {
	filteredArgs := make([]string, 0, len(originalArgs)+len(resolvedRemotePaths)*2+1)
	for i := 0; i < len(originalArgs); i++ {
		arg := originalArgs[i]
		if arg == "--background" || arg == "-background" {
			continue
		}
		if strings.HasPrefix(arg, "--background=") || strings.HasPrefix(arg, "-background=") {
			continue
		}
		if arg == "--paths-file" || arg == "-paths-file" || arg == "--remote-path" || arg == "-remote-path" {
			i++
			continue
		}
		if strings.HasPrefix(arg, "--paths-file=") || strings.HasPrefix(arg, "-paths-file=") ||
			strings.HasPrefix(arg, "--remote-path=") || strings.HasPrefix(arg, "-remote-path=") {
			continue
		}
		filteredArgs = append(filteredArgs, arg)
	}
	// The parent has already read, normalized, validated, and persisted the
	// allowlist. Override any inherited paths-file environment default and
	// hand the resolved roots to the detached child as immutable argv values.
	filteredArgs = append(filteredArgs, "--paths-file=")
	for _, remotePath := range resolvedRemotePaths {
		filteredArgs = append(filteredArgs, "--remote-path", remotePath)
	}
	return filteredArgs
}

func prepareBackgroundMountLayout(localDir, logFile, localLayout string) error {
	// The foreground path has already initialized the topology, but repeat the
	// operation here so the detached-process boundary remains self-contained.
	// It must remain topology-aware: the legacy exact-root initializer creates
	// global digests and skills that a scoped mount cannot honestly populate.
	if err := ensureMirrorLayoutForTopology(localDir, localLayout); err != nil {
		return err
	}
	return rotateLogFile(logFile)
}

// logStuckEventSummary surfaces the stuck-event drain outcome of a reconcile
// cycle. In the request-driven, one-shot pull model a cycle can be canceled
// mid-drain; without this the CLI exits silently and the operator cannot tell
// whether the cursor caught up. When events were skipped or a backlog remains,
// it points the operator at `relayfile writeback skip-stuck`.
func logStuckEventSummary(syncer *mountsync.Syncer, cycleErr error) {
	skipped := syncer.StaleAliasSkips()
	backlog := syncer.BacklogDraining()
	if skipped == 0 && !backlog {
		return
	}
	if backlog || errors.Is(cycleErr, context.Canceled) || errors.Is(cycleErr, context.DeadlineExceeded) {
		log.Printf("stuck-event drain: %d stale index event(s) skipped this cycle; backlog remains — re-run or use 'relayfile writeback skip-stuck' to clear", skipped)
		return
	}
	log.Printf("stuck-event drain: %d stale index event(s) skipped this cycle; events cursor caught up to live head", skipped)
}

func runMountLoop(rootCtx context.Context, syncer *mountsync.Syncer, localDir, workspaceID, serverURL, delegatedCredsFile string, timeout, interval time.Duration, intervalJitter float64, websocketEnabled, once, daemonized bool, pidFile, logFile string) error {
	return runMountLoopWithAuthLock(
		rootCtx,
		syncer,
		localDir,
		workspaceID,
		serverURL,
		delegatedCredsFile,
		timeout,
		interval,
		intervalJitter,
		0,
		websocketEnabled,
		once,
		daemonized,
		pidFile,
		logFile,
		&sync.Mutex{},
	)
}

func runMountLoopWithAuthLock(rootCtx context.Context, syncer *mountsync.Syncer, localDir, workspaceID, serverURL, delegatedCredsFile string, timeout, interval time.Duration, intervalJitter float64, startupJitter time.Duration, websocketEnabled, once, daemonized bool, pidFile, logFile string, authMu *sync.Mutex) error {
	// The loop owns every deferred receipt/checkpoint task admitted by this
	// Syncer. Join them on every exit path before the mount directory can be
	// removed or handed to another process.
	defer syncer.Close()
	interval = enforcePollIntervalFloor(interval)
	httpClient, _ := syncerClient(syncer)
	record, _ := workspaceRecordByID(workspaceID)
	if record.ID == "" {
		record.ID = workspaceID
	}
	if record.Name == "" {
		record.Name = workspaceID
	}
	lastSuccess := time.Now()
	stallReason := ""
	degraded := false
	var lastDegradedNotice time.Time
	// Exponential backoff for degraded credential recovery: base 30s, cap 10m.
	// Avoids hammering the auth endpoint if the operator session is truly gone.
	const degradedBackoffBase = 30 * time.Second
	const degradedBackoffMax = 10 * time.Minute
	const degradedNoticeInterval = time.Minute
	degradedAttempts := 0
	var nextDegradedAttempt time.Time
	var statusMu sync.Mutex
	degradedStallReason := degradedStallReasonFor(nil)
	degradedRecoveryClass := degradedStallClassFor(nil)

	enterDegraded := func(cause error) {
		reason := degradedStallReasonFor(cause)
		class := degradedStallClassFor(cause)
		statusMu.Lock()
		changed := false
		if !degraded {
			degraded = true
			degradedStallReason = reason
			degradedRecoveryClass = class
			stallReason = reason
			lastDegradedNotice = time.Time{}
			nextDegradedAttempt = time.Time{}
			changed = true
		}
		statusMu.Unlock()
		if changed {
			log.Printf("mount entering read-only degraded state: %s", reason)
		}
	}
	// Refresh the recorded cause while degraded: a stall that began as a
	// transient re-mint failure can later become one only a human can clear
	// (the Cloud session fully expires, or Cloud starts refusing the scopes),
	// and the reported reason has to follow it rather than keep promising a
	// retry that can no longer succeed.
	updateDegradedCause := func(cause error) {
		statusMu.Lock()
		if degraded {
			reason, class, classChanged := degradedStallUpdateFor(degradedRecoveryClass, cause)
			degradedStallReason = reason
			degradedRecoveryClass = class
			stallReason = reason
			if classChanged {
				lastDegradedNotice = time.Time{}
			}
		}
		statusMu.Unlock()
	}
	exitDegraded := func() {
		statusMu.Lock()
		changed := false
		if degraded {
			degraded = false
			stallReason = ""
			degradedRecoveryClass = degradedStallUnknown
			lastDegradedNotice = time.Time{}
			degradedAttempts = 0
			nextDegradedAttempt = time.Time{}
			changed = true
		}
		statusMu.Unlock()
		if changed {
			log.Printf("mount exiting degraded state; delegated relayfile credentials restored")
		}
	}
	maybePrintRecovery := func() {
		statusMu.Lock()
		if !degraded {
			statusMu.Unlock()
			return
		}
		if time.Since(lastDegradedNotice) < degradedNoticeInterval {
			statusMu.Unlock()
			return
		}
		lastDegradedNotice = time.Now()
		reason := degradedStallReason
		statusMu.Unlock()
		log.Printf("mount degraded: %s", reason)
	}
	isDegraded := func() bool {
		statusMu.Lock()
		defer statusMu.Unlock()
		return degraded
	}
	setStallReason := func(reason string) {
		statusMu.Lock()
		stallReason = reason
		statusMu.Unlock()
	}
	markCycleSuccess := func() {
		statusMu.Lock()
		stallReason = ""
		lastSuccess = time.Now()
		statusMu.Unlock()
	}
	lastSuccessAt := func() time.Time {
		statusMu.Lock()
		defer statusMu.Unlock()
		return lastSuccess
	}
	currentStallReason := func() string {
		statusMu.Lock()
		defer statusMu.Unlock()
		return stallReason
	}

	if authMu == nil {
		authMu = &sync.Mutex{}
	}
	refreshMountAuth := func(force bool) error {
		authMu.Lock()
		defer authMu.Unlock()
		if httpClient == nil {
			return nil
		}
		if !force && !relayfileTokenNeedsRefresh(httpClient.Token()) {
			return nil
		}
		if strings.TrimSpace(delegatedCredsFile) == "" {
			return nil
		}
		bundle, _, err := loadDelegatedCredentials(delegatedCredsFile)
		if err != nil {
			return err
		}
		if bundle.Workspace() != "" && bundle.Workspace() != workspaceID {
			return fmt.Errorf("delegated relayfile credentials are for workspace %s, expected %s", bundle.Workspace(), workspaceID)
		}
		renewed, err := refreshDelegatedCredentials(delegatedCredsFile, bundle, force)
		if err != nil {
			return err
		}
		httpClient.SetToken(renewed.BearerToken())
		syncer.SetCredentialExpiry(renewed.BearerExpiresAt())
		syncer.ResetWebSocket()
		record.Server = strings.TrimRight(renewed.ServerURL(), "/")
		record.CloudAPIURL = ""
		if _, err := upsertWorkspaceDetails(record); err != nil {
			return err
		}
		return nil
	}

	withAuthRefresh := func(operation func(context.Context) error) error {
		if err := refreshMountAuth(false); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(rootCtx, timeout)
		defer cancel()
		err := operation(ctx)
		if isMountAuthError(err) {
			if refreshErr := refreshMountAuth(true); refreshErr != nil {
				return refreshErr
			}
			retryCtx, retryCancel := context.WithTimeout(rootCtx, timeout)
			defer retryCancel()
			return operation(retryCtx)
		}
		return err
	}

	// writeSnapshot is invoked from many places: each periodic sync cycle, each
	// auth refresh, and — most dangerously — every fsnotify event from the
	// local file watcher. A noisy editor that touches one file repeatedly can
	// fire 30+ events per second, and each one used to call
	// fetchWorkspaceSyncStatus directly. That's the polling-storm shape we hit
	// on 2026-05-14. Wrap the status fetch in a per-daemon rate gate so that
	// snapshots are still written from cached state but the upstream API is
	// hit no more than once per syncStatusMinPollInterval.
	var (
		snapshotMu          sync.Mutex
		lastSnapshotStatus  syncStatusResponse
		lastSnapshotFetchAt time.Time
		hasCachedStatus     bool
	)
	writeSnapshot := func() {
		if httpClient == nil {
			return
		}
		snapshotMu.Lock()
		needFetch := !hasCachedStatus || time.Since(lastSnapshotFetchAt) >= syncStatusMinPollInterval
		cached := lastSnapshotStatus
		hadCachedStatus := hasCachedStatus
		snapshotMu.Unlock()

		status := cached
		if needFetch {
			client, err := newAPIClient(serverURL, httpClient.Token())
			if err != nil {
				return
			}
			fetched, err := fetchWorkspaceSyncStatus(client, workspaceID)
			if err != nil {
				// Fetch failed; fall back to cached snapshot if we have one,
				// otherwise skip this write — we'd rather have a stale
				// snapshot than spin retrying on every file event.
				if !hadCachedStatus {
					return
				}
			} else {
				snapshotMu.Lock()
				lastSnapshotStatus = fetched
				lastSnapshotFetchAt = time.Now()
				hasCachedStatus = true
				snapshotMu.Unlock()
				status = fetched
			}
		}
		_ = writeMirrorStateFile(localDir, buildSyncStateSnapshot(status, workspaceID, defaultMountMode, interval, localDir, readDaemonPID(localDir), currentStallReason()))
	}

	runCycle := func(reconcile bool) error {
		statusMu.Lock()
		currentlyDegraded := degraded
		degradedRetryAt := nextDegradedAttempt
		currentDegradedReason := degradedStallReason
		statusMu.Unlock()
		if currentlyDegraded {
			// Exponential backoff: skip recovery attempts until nextDegradedAttempt.
			// This prevents hammering the auth endpoint on consecutive cycles.
			if !degradedRetryAt.IsZero() && time.Now().Before(degradedRetryAt) {
				maybePrintRecovery()
				writeSnapshot()
				return errors.New(currentDegradedReason)
			}
			// Try to recover by re-running auth refresh.
			if err := refreshMountAuth(true); err != nil {
				// Compute backoff for next attempt: base * 2^attempts, capped.
				// Cap the exponent at 14 to prevent int64 overflow on 30s<<uint(n)
				// after ~28 consecutive failures (would shift to negative).
				statusMu.Lock()
				exp := degradedAttempts
				if exp > 14 {
					exp = 14
				}
				backoff := degradedBackoffBase << uint(exp)
				if backoff > degradedBackoffMax {
					backoff = degradedBackoffMax
				}
				degradedAttempts++
				nextDegradedAttempt = time.Now().Add(backoff)
				statusMu.Unlock()
				if isMountCredentialExpired(err) {
					updateDegradedCause(err)
					maybePrintRecovery()
					writeSnapshot()
					return err
				}
				log.Printf("mount degraded: refresh attempt failed (next retry in %s): %v", backoff, err)
				writeSnapshot()
				return err
			}
			exitDegraded()
		}
		err := withAuthRefresh(func(ctx context.Context) error {
			if reconcile {
				return syncer.Reconcile(ctx)
			}
			return syncer.SyncOnce(ctx)
		})
		if err != nil {
			if isMountCredentialExpired(err) {
				enterDegraded(err)
				maybePrintRecovery()
				writeSnapshot()
				return err
			}
			if mountsync.IsBootstrapTerminalError(err) {
				// The CLI daemon used to treat this typed hard stop as one ordinary
				// failed cycle, which let supervisors and the poll ticker retry the
				// identical checkpoint forever. Persist the actionable reason and
				// let it escape the runner.
				reason := err.Error()
				if bs := readBootstrapStatus(localDir); bs != nil && strings.TrimSpace(bs.Reason) != "" {
					reason = strings.TrimSpace(bs.Reason)
				}
				setStallReason(reason)
				log.Printf("mount bootstrap terminal failure: %v", err)
				writeSnapshot()
				return err
			}
			// Mid-bootstrap, a per-cycle deadline exceeded is expected
			// progress, not a stall: the rootCtx-derived bootstrap
			// context keeps the heavy pull alive across cycles and
			// persists a resume cursor. Suppress the scary "stall:"
			// only for that expected timeout case.
			if errors.Is(err, context.DeadlineExceeded) {
				if bs := readBootstrapStatus(localDir); bs != nil {
					setStallReason("")
					log.Printf("mount bootstrapping: %s (in progress)", formatBootstrapFileProgress(bs))
					writeSnapshot()
					return err
				}
			}
			setStallReason(err.Error())
			log.Printf("mount sync cycle failed: %v", err)
			writeSnapshot()
			return err
		}
		markCycleSuccess()
		log.Printf("mount sync cycle completed")
		writeSnapshot()
		return nil
	}

	// Prefer the watcher before the initial bootstrap so local edits are admitted
	// immediately. When the platform or directory budget makes a recursive
	// watcher unsafe, retain polling reconciliation: every poll performs the same
	// pushLocal scan, so writebacks remain correct without descriptor fan-out.
	var watcher *mountsync.FileWatcher
	var watcherErr error
	if !once {
		changeBatcher := mountsync.NewLocalChangeBatcher(5*time.Millisecond, func(changes []mountsync.LocalChange) {
			if isDegraded() {
				// Local edit observed while delegated credentials are unusable.
				// Leave the dirty state in place so the next successful cycle
				// after re-login picks it up; do not attempt to push now.
				maybePrintRecovery()
				return
			}
			if err := withAuthRefresh(func(ctx context.Context) error {
				return syncer.HandleLocalChanges(ctx, changes)
			}); err != nil {
				if isMountCredentialExpired(err) {
					enterDegraded(err)
					maybePrintRecovery()
					writeSnapshot()
					return
				}
				log.Printf("mount local change failed: %v", err)
			}
			writeSnapshot()
		})
		watcher, watcherErr = syncer.NewFileWatcher(func(relativePath string, op fsnotify.Op) {
			changeBatcher.Add(relativePath, op)
		})
		if watcherErr != nil {
			changeBatcher.Close()
			syncer.EnablePollingLocalChangeDetection()
			log.Printf("file watcher unavailable; continuing with polling reconciliation: %v", watcherErr)
		} else if err := watcher.Start(rootCtx); err != nil {
			_ = watcher.Close()
			changeBatcher.Close()
			syncer.EnablePollingLocalChangeDetection()
			log.Printf("file watcher disabled; continuing with polling reconciliation: %v", err)
		} else {
			defer watcher.Close()
			defer changeBatcher.Close()
		}
	}

	log.Print(mountStartBanner(localDir, interval, intervalJitter))
	// Each runner (one per scope) draws its own splay. The watcher is already
	// admitting local edits, so only the first remote cycle waits.
	if delay := startupSplayDelay(startupJitter, startupSplaySample()); delay > 0 {
		log.Printf("mount startup splay: waiting %s before first sync", delay.Round(time.Millisecond))
		splay := time.NewTimer(delay)
		select {
		case <-splay.C:
		case <-rootCtx.Done():
			splay.Stop()
			if once {
				return fmt.Errorf("initial sync cancelled before first cycle: %w", rootCtx.Err())
			}
			log.Printf("mount sync stopping: %v", rootCtx.Err())
			writeSnapshot()
			return nil
		}
	}
	initialErr := runCycle(true)
	logStuckEventSummary(syncer, initialErr)
	if mountsync.IsBootstrapTerminalError(initialErr) {
		return initialErr
	}
	if once {
		return initialErr
	}

	timer := time.NewTimer(jitteredIntervalWithSample(interval, intervalJitter, jitter.Float64()))
	defer timer.Stop()
	wsTicker := time.NewTicker(mountsync.DefaultWebSocketMaintenanceEvery)
	defer wsTicker.Stop()
	cycle := 0
	for {
		select {
		case <-rootCtx.Done():
			log.Printf("mount sync stopping: %v", rootCtx.Err())
			writeSnapshot()
			return nil
		case <-wsTicker.C:
			if websocketEnabled {
				ctx, cancel := context.WithTimeout(rootCtx, timeout)
				if err := syncer.MaintainWebSocket(ctx); err != nil {
					log.Printf("websocket unavailable; using polling sync: %v", err)
				}
				cancel()
			}
		case <-timer.C:
			cycle++
			watcherHealthy := watcher != nil && watcher.Healthy()
			if watcher != nil && !watcherHealthy {
				syncer.EnablePollingLocalChangeDetection()
				log.Printf("file watcher became unhealthy; continuing with polling reconciliation")
				watcher = nil
			}
			realtimeHealthy := websocketEnabled && watcherHealthy && syncer.WebSocketConnected()
			reconcile := shouldReconcileMountCycle(realtimeHealthy, cycle)
			if reconcile {
				if err := runCycle(true); mountsync.IsBootstrapTerminalError(err) {
					return err
				}
			} else {
				ctx, cancel := context.WithTimeout(rootCtx, timeout)
				err := syncer.RefreshRealtimeStateWithContext(ctx)
				cancel()
				if err != nil {
					log.Printf("real-time state refresh failed: %v", err)
				}
			}
			if !isDegraded() && time.Since(lastSuccessAt()) >= 10*time.Minute {
				if bs := readBootstrapStatus(localDir); bs != nil {
					if strings.EqualFold(bs.Phase, "stalled") {
						reason := firstNonBlank(bs.Reason, currentStallReason())
						setStallReason(reason)
						log.Printf("mount bootstrap stalled: %s; path=%s directories_pending=%d reason=%s", formatBootstrapFileProgress(bs), bs.CurrentPath, bs.DirectoriesPending, reason)
					} else {
						// Long-running initial mirror is making progress
						// across cycles — not a stall.
						setStallReason("")
						log.Printf("mount bootstrapping: %s (in progress)", formatBootstrapFileProgress(bs))
					}
					writeSnapshot()
				} else {
					setStallReason("no successful reconcile for 10m")
					log.Printf("mount stalled: %s", currentStallReason())
					writeSnapshot()
				}
			}
			timer.Reset(jitteredIntervalWithSample(interval, intervalJitter, jitter.Float64()))
		}
	}
}

func shouldReconcileMountCycle(realtimeHealthy bool, _ int) bool {
	return !realtimeHealthy
}

func correlationID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "corr_" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("corr_%d", time.Now().UnixNano())
}
