package relayfile

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrNotFound             = errors.New("not found")
	ErrRevisionConflict     = errors.New("revision conflict")
	ErrMissingPrecondition  = errors.New("missing precondition")
	ErrInvalidInput         = errors.New("invalid input")
	ErrInvalidState         = errors.New("invalid state")
	ErrQueueFull            = errors.New("queue full")
	ErrNotImplemented       = errors.New("not implemented")
	ErrForkProposalConflict = errors.New("fork proposal conflict")
	ErrForkExpired          = errors.New("fork expired")
	ErrParentMoved          = errors.New("parent moved")
)

const DirectoryPermissionMarkerFile = ".relayfile.acl"
const DefaultForkTTLSeconds int64 = 7 * 24 * 60 * 60
const MaxForkTTLSeconds int64 = 30 * 24 * 60 * 60
const maxTreeEntriesPerPage = 1000

type ConflictError struct {
	ExpectedRevision      string
	CurrentRevision       string
	CurrentContentPreview string
}

func (e *ConflictError) Error() string {
	return "revision conflict"
}

func (e *ConflictError) Is(target error) bool {
	return target == ErrRevisionConflict
}

type ParentMovedError struct {
	CurrentRevision string
}

func (e *ParentMovedError) Error() string {
	return "parent moved"
}

func (e *ParentMovedError) Is(target error) bool {
	return target == ErrParentMoved
}

type TreeEntry struct {
	Path             string `json:"path"`
	Type             string `json:"type"`
	Target           string `json:"target,omitempty"`
	Mode             uint32 `json:"mode,omitempty"`
	Revision         string `json:"revision"`
	ContentHash      string `json:"contentHash,omitempty"`
	Provider         string `json:"provider,omitempty"`
	ProviderObjectID string `json:"providerObjectId,omitempty"`
	Size             int64  `json:"size,omitempty"`
	UpdatedAt        string `json:"updatedAt,omitempty"`
	PropertyCount    int    `json:"propertyCount,omitempty"`
	RelationCount    int    `json:"relationCount,omitempty"`
	PermissionCount  int    `json:"permissionCount,omitempty"`
	CommentCount     int    `json:"commentCount,omitempty"`
}

type TreeResponse struct {
	Path       string      `json:"path"`
	Entries    []TreeEntry `json:"entries"`
	NextCursor *string     `json:"nextCursor"`
	// TotalFiles is the authoritative number of files below Path before
	// pagination. HTTP handlers replace it with the caller-visible count after
	// permission filtering. Clients can therefore render real N/M bootstrap
	// progress instead of treating a missing total as zero.
	TotalFiles int `json:"totalFiles,omitempty"`
}

type FileSemantics struct {
	Properties  map[string]string `json:"properties,omitempty"`
	Relations   []string          `json:"relations,omitempty"`
	Permissions []string          `json:"permissions,omitempty"`
	Comments    []string          `json:"comments,omitempty"`
}

type File struct {
	Path             string        `json:"path"`
	Type             string        `json:"type,omitempty"`
	Target           string        `json:"target,omitempty"`
	Mode             uint32        `json:"mode,omitempty"`
	Revision         string        `json:"revision"`
	ContentHash      string        `json:"contentHash,omitempty"`
	ContentType      string        `json:"contentType"`
	Content          string        `json:"content"`
	Encoding         string        `json:"encoding,omitempty"`
	Provider         string        `json:"provider,omitempty"`
	ProviderObjectID string        `json:"providerObjectId,omitempty"`
	LastEditedAt     string        `json:"lastEditedAt,omitempty"`
	Semantics        FileSemantics `json:"semantics,omitempty"`
}

// FileTypeMetadata is the filesystem identity carried with a file event.  It
// is deliberately kept separate from content so clients can materialize
// symlinks and executable modes without guessing from the payload.
type FileTypeMetadata struct {
	Type   string `json:"type,omitempty"`
	Target string `json:"target,omitempty"`
	Mode   uint32 `json:"mode,omitempty"`
}

type ForkHandle struct {
	ForkID         string `json:"forkId"`
	ProposalID     string `json:"proposalId"`
	WorkspaceID    string `json:"workspaceId"`
	ExpiresAt      string `json:"expiresAt"`
	ParentRevision string `json:"parentRevision"`
}

type ForkOverlayEntry struct {
	Type         string `json:"type"`
	File         *File  `json:"file,omitempty"`
	Revision     string `json:"revision,omitempty"`
	BaseRevision string `json:"baseRevision,omitempty"`
	DeletedAt    string `json:"deletedAt,omitempty"`
}

type ForkCommitResponse struct {
	Revision     string `json:"revision"`
	WrittenCount int    `json:"writtenCount"`
	DeletedCount int    `json:"deletedCount"`
}

// RebaseResponse is the result of re-pinning a fork against the live parent.
// Paths whose BaseRevision already matched live state are silently updated
// (a no-op in practice) and counted in CleanCount. Paths that diverged are
// NOT auto-mutated — they're reported in Conflicts as data so the caller can
// decide how to resolve each one (re-write/delete citing the reported
// LiveRevision to explicitly resolve, per WriteForkFile/DeleteForkFile's
// rebase-resolution handling; or leave it, in which case commit will still
// correctly fail for that path).
type RebaseResponse struct {
	ParentRevision string           `json:"parentRevision"`
	CleanCount     int              `json:"cleanCount"`
	Conflicts      []RebaseConflict `json:"conflicts"`
}

type RebaseConflict struct {
	Path         string `json:"path"`
	ForkType     string `json:"forkType"`
	LiveExists   bool   `json:"liveExists"`
	LiveRevision string `json:"liveRevision"`
	// LiveContentPreview is empty for a path the fork deleted or wrote that
	// no longer exists live.
	LiveContentPreview string `json:"liveContentPreview,omitempty"`
}

type ForkCommitEntry struct {
	Path        string
	Type        string
	Permissions []string
}

type ForkCommitValidator func([]ForkCommitEntry) error

type forkState struct {
	ForkID                 string                      `json:"forkId"`
	WorkspaceID            string                      `json:"workspaceId"`
	ProposalID             string                      `json:"proposalId"`
	ParentRevision         string                      `json:"parentRevision"`
	CreatedAt              string                      `json:"createdAt"`
	ExpiresAt              string                      `json:"expiresAt"`
	Overlay                map[string]ForkOverlayEntry `json:"overlay"`
	OverlayRevisionCounter uint64                      `json:"overlayRevisionCounter"`
}

type Event struct {
	EventID       string            `json:"eventId"`
	Type          string            `json:"type"`
	Path          string            `json:"path"`
	Revision      string            `json:"revision"`
	ContentHash   string            `json:"contentHash,omitempty"`
	Origin        string            `json:"origin"`
	Provider      string            `json:"provider,omitempty"`
	CorrelationID string            `json:"correlationId"`
	Timestamp     string            `json:"timestamp"`
	TypeMetadata  *FileTypeMetadata `json:"typeMetadata,omitempty"`
	// ACLPermissions is an internal snapshot used to keep delete and rename
	// events subject to the permissions that governed the file revision. It is
	// deliberately excluded from the public event payload.
	ACLPermissions []string `json:"-"`
}

type EventFeed struct {
	Events     []Event `json:"events"`
	NextCursor *string `json:"nextCursor"`
}

type WriteRequest struct {
	WorkspaceID   string
	Path          string
	IfMatch       string
	ContentType   string
	Content       string
	Encoding      string
	Type          string
	Target        string
	Mode          uint32
	Semantics     FileSemantics
	CorrelationID string
}

type ContentIdentity struct {
	Kind       string `json:"kind"`
	Key        string `json:"key"`
	TTLSeconds int    `json:"ttlSeconds,omitempty"`
}

func cloneContentIdentity(identity *ContentIdentity) *ContentIdentity {
	if identity == nil {
		return nil
	}
	return &ContentIdentity{
		Kind:       identity.Kind,
		Key:        identity.Key,
		TTLSeconds: identity.TTLSeconds,
	}
}

type BulkWriteFile struct {
	Path            string           `json:"path"`
	Type            string           `json:"type,omitempty"`
	Target          string           `json:"target,omitempty"`
	Mode            uint32           `json:"mode,omitempty"`
	ContentType     string           `json:"contentType"`
	Content         string           `json:"content"`
	Encoding        string           `json:"encoding"`
	ContentIdentity *ContentIdentity `json:"contentIdentity,omitempty"`
	WritebackIntent string           `json:"writebackIntent,omitempty"`
	// IfMatch is an optional per-file optimistic-concurrency precondition,
	// same semantics as WriteRequest.IfMatch: "0" creates only if absent, an
	// exact revision requires an unchanged base, and "*" forces.
	// Empty means no check (preserves prior unconditional-overwrite
	// behavior for callers that don't track revisions, e.g. tarball import).
	IfMatch string `json:"ifMatch,omitempty"`
}

type BulkWriteError struct {
	Path             string `json:"path"`
	Code             string `json:"code"`
	Message          string `json:"message"`
	ExpectedRevision string `json:"expectedRevision,omitempty"`
	CurrentRevision  string `json:"currentRevision,omitempty"`
}

type BulkWriteResult struct {
	Path            string                    `json:"path"`
	Revision        string                    `json:"revision"`
	ContentType     string                    `json:"contentType,omitempty"`
	OpID            string                    `json:"opId,omitempty"`
	ContentIdentity *ContentIdentity          `json:"contentIdentity,omitempty"`
	Writeback       *BulkWriteWritebackResult `json:"writeback,omitempty"`
}

type BulkWriteWritebackResult struct {
	Provider string `json:"provider,omitempty"`
	State    string `json:"state,omitempty"`
}

type DeleteRequest struct {
	WorkspaceID   string
	Path          string
	IfMatch       string
	CorrelationID string
}

type WriteResult struct {
	OpID           string `json:"opId"`
	Status         string `json:"status"`
	TargetRevision string `json:"targetRevision"`
	Writeback      struct {
		Provider string `json:"provider"`
		State    string `json:"state"`
	} `json:"writeback"`
}

type OperationStatus struct {
	OpID          string  `json:"opId"`
	Path          string  `json:"path,omitempty"`
	Revision      string  `json:"revision,omitempty"`
	Action        string  `json:"action,omitempty"`
	Provider      string  `json:"provider,omitempty"`
	Status        string  `json:"status"`
	AttemptCount  int     `json:"attemptCount"`
	NextAttemptAt *string `json:"nextAttemptAt,omitempty"`
	LastError     *string `json:"lastError,omitempty"`
	// BookkeepingError reports a post-delivery local reconciliation or
	// persistence failure. It never changes a provider-confirmed succeeded
	// status and is intentionally separate from LastError, which describes the
	// provider delivery outcome.
	BookkeepingError *string          `json:"bookkeepingError,omitempty"`
	ProviderResult   map[string]any   `json:"providerResult,omitempty"`
	ContentIdentity  *ContentIdentity `json:"contentIdentity,omitempty"`
	CorrelationID    string           `json:"correlationId,omitempty"`
	CreatedAt        string           `json:"createdAt,omitempty"`
	UpdatedAt        string           `json:"updatedAt,omitempty"`
	CompletedAt      *string          `json:"completedAt,omitempty"`
}

type OperationFeed struct {
	Items      []OperationStatus `json:"items"`
	NextCursor *string           `json:"nextCursor"`
}

type FileQueryRequest struct {
	PathPrefix string
	Provider   string
	Relation   string
	Permission string
	Comment    string
	Properties map[string]string
	Cursor     string
	Limit      int
}

type FileQueryItem struct {
	Path             string            `json:"path"`
	Revision         string            `json:"revision"`
	ContentType      string            `json:"contentType"`
	Provider         string            `json:"provider,omitempty"`
	ProviderObjectID string            `json:"providerObjectId,omitempty"`
	LastEditedAt     string            `json:"lastEditedAt,omitempty"`
	Size             int64             `json:"size"`
	Properties       map[string]string `json:"properties,omitempty"`
	Relations        []string          `json:"relations,omitempty"`
	Permissions      []string          `json:"permissions,omitempty"`
	Comments         []string          `json:"comments,omitempty"`
}

type FileQueryResponse struct {
	Items      []FileQueryItem `json:"items"`
	NextCursor *string         `json:"nextCursor"`
}

type SyncProviderStatus struct {
	Provider              string         `json:"provider"`
	Status                string         `json:"status"`
	Cursor                *string        `json:"cursor,omitempty"`
	WatermarkTs           *string        `json:"watermarkTs,omitempty"`
	LagSeconds            int            `json:"lagSeconds,omitempty"`
	LastError             *string        `json:"lastError,omitempty"`
	FailureCodes          map[string]int `json:"failureCodes,omitempty"`
	DeadLetteredEnvelopes int            `json:"deadLetteredEnvelopes,omitempty"`
	DeadLetteredOps       int            `json:"deadLetteredOps,omitempty"`
}

type SyncStatus struct {
	WorkspaceID string               `json:"workspaceId"`
	Providers   []SyncProviderStatus `json:"providers"`
}

type IngressStatus struct {
	WorkspaceID             string                           `json:"workspaceId"`
	QueueDepth              int                              `json:"queueDepth"`
	QueueCapacity           int                              `json:"queueCapacity"`
	QueueUtilization        float64                          `json:"queueUtilization"`
	PendingTotal            int                              `json:"pendingTotal"`
	OldestPendingAgeSeconds int                              `json:"oldestPendingAgeSeconds"`
	DeadLetterTotal         int                              `json:"deadLetterTotal"`
	DeadLetterByProvider    map[string]int                   `json:"deadLetterByProvider"`
	AcceptedTotal           uint64                           `json:"acceptedTotal"`
	DroppedTotal            uint64                           `json:"droppedTotal"`
	DedupedTotal            uint64                           `json:"dedupedTotal"`
	CoalescedTotal          uint64                           `json:"coalescedTotal"`
	DedupeRate              float64                          `json:"dedupeRate"`
	CoalesceRate            float64                          `json:"coalesceRate"`
	SuppressedTotal         uint64                           `json:"suppressedTotal"`
	StaleTotal              uint64                           `json:"staleTotal"`
	IngressByProvider       map[string]IngressProviderStatus `json:"ingressByProvider"`
}

type IngressProviderStatus struct {
	AcceptedTotal           uint64  `json:"acceptedTotal"`
	DroppedTotal            uint64  `json:"droppedTotal"`
	DedupedTotal            uint64  `json:"dedupedTotal"`
	CoalescedTotal          uint64  `json:"coalescedTotal"`
	PendingTotal            int     `json:"pendingTotal"`
	OldestPendingAgeSeconds int     `json:"oldestPendingAgeSeconds"`
	SuppressedTotal         uint64  `json:"suppressedTotal"`
	StaleTotal              uint64  `json:"staleTotal"`
	DedupeRate              float64 `json:"dedupeRate"`
	CoalesceRate            float64 `json:"coalesceRate"`
}

type EnvelopeDeadLetter struct {
	EnvelopeID    string `json:"envelopeId"`
	WorkspaceID   string `json:"workspaceId"`
	Provider      string `json:"provider"`
	DeliveryID    string `json:"deliveryId"`
	CorrelationID string `json:"correlationId,omitempty"`
	FailedAt      string `json:"failedAt"`
	AttemptCount  int    `json:"attemptCount"`
	LastError     string `json:"lastError"`
}

type DeadLetterFeed struct {
	Items      []EnvelopeDeadLetter `json:"items"`
	NextCursor *string              `json:"nextCursor"`
}

type BackendStatus struct {
	BackendProfile      string `json:"backendProfile,omitempty"`
	StateBackend        string `json:"stateBackend"`
	EnvelopeQueue       string `json:"envelopeQueue"`
	EnvelopeQueueDepth  int    `json:"envelopeQueueDepth"`
	EnvelopeQueueCap    int    `json:"envelopeQueueCapacity"`
	WritebackQueue      string `json:"writebackQueue"`
	WritebackQueueDepth int    `json:"writebackQueueDepth"`
	WritebackQueueCap   int    `json:"writebackQueueCapacity"`
}

type StoreOptions struct {
	StateFile              string
	StateBackend           StateBackend
	MaxWritebackAttempts   int
	WritebackDelay         time.Duration
	MaxEnvelopeAttempts    int
	EnvelopeRetryDelay     time.Duration
	SuppressionWindow      time.Duration
	CoalesceWindow         time.Duration
	MaxStoredEnvelopes     int
	ProviderWrite          ProviderWriteFunc
	ProviderWriteAction    ProviderWriteActionFunc
	DisableWorkers         bool
	ExternalWritebackMode  bool
	EnvelopeQueueSize      int
	EnvelopeQueue          EnvelopeQueue
	WritebackQueue         WritebackQueue
	BackendProfile         string
	EnvelopeWorkers        int
	WritebackWorkers       int
	ProviderMaxConcurrency int
	Adapters               []ProviderAdapter
	// DeleteStormThreshold enables the delete-storm breaker (#249) when > 0:
	// a workspace admitting more than this many file_delete mutations within
	// DeleteStormWindow gets further deletes refused, and a boot-time scan
	// quarantines rehydrated pending delete bursts instead of re-arming them.
	DeleteStormThreshold int
	// DeleteStormWindow is the sliding window for DeleteStormThreshold
	// (default 1m when the breaker is enabled).
	DeleteStormWindow time.Duration
	// StaleRunningOpThreshold enables the boot staleness gate (#249,
	// op_20440 class) when > 0: an op found "running" at boot whose
	// UpdatedAt is older than this is quarantined instead of re-armed —
	// verb-agnostic, since a stuck-running upsert is an armed duplicate
	// just like a stuck delete. Fresh running ops keep at-least-once
	// crash semantics.
	StaleRunningOpThreshold time.Duration
}

// ProviderWriteFunc and ProviderWriteActionFunc execute a writeback against
// the external provider. They return an optional providerResult map: terminal
// receipt fields owned by the provider (e.g. a Slack message `ts`, the created
// issue id). The receipt is surfaced on the operation's ProviderResult so
// agents can recover server-assigned ids without a second round-trip; it is
// never reused as write input. A nil map means "nothing to surface".
type ProviderWriteFunc func(workspaceID, path, revision string) (map[string]any, error)
type ProviderWriteActionFunc func(action WritebackAction) (map[string]any, error)

type WritebackActionType string

const (
	WritebackActionFileUpsert WritebackActionType = "file_upsert"
	WritebackActionFileDelete WritebackActionType = "file_delete"
)

type WritebackAction struct {
	WorkspaceID      string              `json:"workspaceId"`
	Path             string              `json:"path"`
	Revision         string              `json:"revision"`
	Type             WritebackActionType `json:"type"`
	ContentType      string              `json:"contentType,omitempty"`
	Content          string              `json:"content,omitempty"`
	ContentIdentity  *ContentIdentity    `json:"contentIdentity,omitempty"`
	Provider         string              `json:"provider,omitempty"`
	ProviderObjectID string              `json:"providerObjectId,omitempty"`
	CorrelationID    string              `json:"correlationId,omitempty"`
}

type QueuedResponse struct {
	Status        string `json:"status"`
	ID            string `json:"id"`
	CorrelationID string `json:"correlationId,omitempty"`
}

type EnvelopeQueue interface {
	TryEnqueue(envelopeID string) bool
	Enqueue(ctx context.Context, envelopeID string) bool
	Dequeue(ctx context.Context) (string, bool)
	Depth() int
	Capacity() int
	Close() error
}

type WritebackQueue interface {
	TryEnqueue(task WritebackQueueItem) bool
	Enqueue(ctx context.Context, task WritebackQueueItem) bool
	Dequeue(ctx context.Context) (WritebackQueueItem, bool)
	Depth() int
	Capacity() int
	Close() error
}

type envelopeQueueSnapshotter interface {
	SnapshotEnvelopeIDs() []string
}

type writebackQueueSnapshotter interface {
	SnapshotWritebacks() []WritebackQueueItem
}

type AckResponse struct {
	Status        string `json:"status"`
	ID            string `json:"id"`
	CorrelationID string `json:"correlationId,omitempty"`
}

type WebhookEnvelopeRequest struct {
	EnvelopeID    string            `json:"envelopeId"`
	WorkspaceID   string            `json:"workspaceId"`
	Provider      string            `json:"provider"`
	DeliveryID    string            `json:"deliveryId"`
	ReceivedAt    string            `json:"receivedAt"`
	Headers       map[string]string `json:"headers,omitempty"`
	Payload       map[string]any    `json:"payload"`
	CorrelationID string            `json:"correlationId"`
}

type eventSubscriber struct {
	events     chan<- Event
	overflow   chan<- struct{}
	overflowed atomic.Bool
}

type Store struct {
	// loadErr records the state backend Load error observed at construction
	// (#569). It is written once in NewStoreWithOptions before the Store is
	// shared and is read-only afterwards.
	loadErr                 error
	mu                      sync.RWMutex
	queueMu                 sync.Mutex
	subscriberMu            sync.RWMutex
	workspaces              map[string]*workspaceState
	forks                   map[string]*forkState
	forkByWorkspaceProposal map[string]string
	forkByProposal          map[string]string
	expiredForks            map[string]time.Time
	forkTimers              map[string]*time.Timer
	revCounter              uint64
	opCounter               uint64
	eventCounter            uint64
	envelopesByID           map[string]WebhookEnvelopeRequest
	deliveryIndex           map[string]string
	processedEnvs           map[string]bool
	processingEnvs          map[string]bool
	stateBackend            StateBackend
	writebackQueue          WritebackQueue
	envelopeQueue           EnvelopeQueue
	queuedWritebacks        map[string]struct{}
	queuedEnvelopes         map[string]struct{}
	ingressByWS             map[string]ingressCounter
	coalesceIndex           map[string]string
	envelopeAttempts        map[string]int
	envelopeNextAttempt     map[string]time.Time
	deadLetters             map[string]EnvelopeDeadLetter
	checkpointSeals         map[string]checkpointSealRecord
	checkpointGenerations   map[string]uint64
	checkpointConsumerKeys  map[string]checkpointConsumerBinding
	providerWrite           ProviderWriteFunc
	providerWriteConfigured bool
	providerWriteAction     ProviderWriteActionFunc
	adapters                map[string]ProviderAdapter
	// revisionProvenance is an in-memory-only, bounded ledger of
	// (workspaceID, path, revision) -> content hash, used by MergeFile to
	// verify a caller-supplied merge base actually matches what was really
	// at that revision before trusting it for a three-way merge. Keyed by
	// workspaceID+"\x00"+path; not persisted (a restart just means an
	// in-flight merge citing a pre-restart revision safely falls back to
	// merge_base_unavailable, the same fail-closed behavior as any other
	// provenance miss).
	revisionProvenance      map[string][]revisionProvenanceEntry
	backendProfile          string
	maxAttempts             int
	retryDelay              time.Duration
	maxEnvelopeAttempts     int
	envelopeRetryDelay      time.Duration
	suppressionWindow       time.Duration
	coalesceWindow          time.Duration
	suppressions            map[string]time.Time
	maxStoredEnvelopes      int
	providerMaxConcurrency  int
	providerSemMu           sync.Mutex
	providerSemaphores      map[string]chan struct{}
	subscribers             map[string]map[uint64]*eventSubscriber
	subscriberCounter       uint64
	deleteStormThreshold    int
	deleteStormWindow       time.Duration
	deleteStormAdmissions   map[string][]time.Time
	staleRunningOpThreshold time.Duration
	closed                  chan struct{}
	queueCtx                context.Context
	queueCancel             context.CancelFunc
	closeOnce               sync.Once
	wg                      sync.WaitGroup
}

type workspaceState struct {
	Revision              string                     `json:"revision,omitempty"`
	Files                 map[string]File            `json:"files"`
	Events                []Event                    `json:"events"`
	ACLPermissionsByEvent map[string][]string        `json:"aclPermissionsByEvent,omitempty"`
	Ops                   map[string]OperationStatus `json:"ops"`
	RequestedWrites       map[string]requestedWrite  `json:"requestedWrites,omitempty"`
	ProviderIndex         map[string]string          `json:"providerIndex,omitempty"`
	ProviderWatermarks    map[string]string          `json:"providerWatermarks,omitempty"`
}

// requestedWrite is the immutable provider input captured when an operation
// is created. It is persisted separately from both the mutable materialized
// file and the provider-owned receipt on OperationStatus.ProviderResult.
type requestedWrite struct {
	Type             WritebackActionType `json:"type"`
	Provider         string              `json:"provider,omitempty"`
	ProviderObjectID string              `json:"providerObjectId,omitempty"`
	ContentType      string              `json:"contentType,omitempty"`
	Content          string              `json:"content,omitempty"`
}

type WritebackQueueItem struct {
	WorkspaceID     string           `json:"workspaceId"`
	OpID            string           `json:"opId"`
	Path            string           `json:"path"`
	Revision        string           `json:"revision"`
	ContentIdentity *ContentIdentity `json:"contentIdentity,omitempty"`
	CorrelationID   string           `json:"correlationId"`
}

type writebackTask = WritebackQueueItem

type ingressCounter struct {
	AcceptedTotal   uint64                            `json:"acceptedTotal"`
	DroppedTotal    uint64                            `json:"droppedTotal"`
	DedupedTotal    uint64                            `json:"dedupedTotal"`
	CoalescedTotal  uint64                            `json:"coalescedTotal"`
	SuppressedTotal uint64                            `json:"suppressedTotal"`
	StaleTotal      uint64                            `json:"staleTotal"`
	ByProvider      map[string]providerIngressCounter `json:"byProvider,omitempty"`
}

type providerIngressCounter struct {
	AcceptedTotal   uint64 `json:"acceptedTotal"`
	DroppedTotal    uint64 `json:"droppedTotal"`
	DedupedTotal    uint64 `json:"dedupedTotal"`
	CoalescedTotal  uint64 `json:"coalescedTotal"`
	SuppressedTotal uint64 `json:"suppressedTotal"`
	StaleTotal      uint64 `json:"staleTotal"`
}

type persistedState struct {
	RevCounter             uint64                               `json:"revCounter"`
	OpCounter              uint64                               `json:"opCounter"`
	EventCounter           uint64                               `json:"eventCounter"`
	Workspaces             map[string]*workspaceState           `json:"workspaces"`
	Forks                  map[string]*forkState                `json:"forks,omitempty"`
	EnvelopesByID          map[string]WebhookEnvelopeRequest    `json:"envelopesById"`
	DeliveryIndex          map[string]string                    `json:"deliveryIndex"`
	ProcessedEnvs          map[string]bool                      `json:"processedEnvs"`
	IngressByWorkspace     map[string]ingressCounter            `json:"ingressByWorkspace"`
	EnvelopeAttempts       map[string]int                       `json:"envelopeAttempts"`
	EnvelopeNextAttempt    map[string]time.Time                 `json:"envelopeNextAttempt"`
	DeadLetters            map[string]EnvelopeDeadLetter        `json:"deadLetters"`
	Suppressions           map[string]time.Time                 `json:"suppressions"`
	CheckpointSeals        map[string]checkpointSealRecord      `json:"checkpointSeals,omitempty"`
	CheckpointGenerations  map[string]uint64                    `json:"checkpointGenerations,omitempty"`
	CheckpointConsumerKeys map[string]checkpointConsumerBinding `json:"checkpointConsumerKeys,omitempty"`
}

type StateBackend interface {
	Load() (*persistedState, error)
	Save(state *persistedState) error
}

type stateBackendCloser interface {
	Close() error
}

type JSONFileStateBackend struct {
	Path string
}

type inMemoryEnvelopeQueue struct {
	ch chan string
}

func NewInMemoryEnvelopeQueue(capacity int) EnvelopeQueue {
	if capacity <= 0 {
		capacity = 1024
	}
	return &inMemoryEnvelopeQueue{
		ch: make(chan string, capacity),
	}
}

func (q *inMemoryEnvelopeQueue) TryEnqueue(envelopeID string) bool {
	if q == nil || envelopeID == "" {
		return false
	}
	select {
	case q.ch <- envelopeID:
		return true
	default:
		return false
	}
}

func (q *inMemoryEnvelopeQueue) Enqueue(ctx context.Context, envelopeID string) bool {
	if q == nil || envelopeID == "" {
		return false
	}
	select {
	case q.ch <- envelopeID:
		return true
	case <-ctx.Done():
		return false
	}
}

func (q *inMemoryEnvelopeQueue) Dequeue(ctx context.Context) (string, bool) {
	if q == nil {
		return "", false
	}
	select {
	case envelopeID := <-q.ch:
		return envelopeID, true
	case <-ctx.Done():
		return "", false
	}
}

func (q *inMemoryEnvelopeQueue) Depth() int {
	if q == nil {
		return 0
	}
	return len(q.ch)
}

func (q *inMemoryEnvelopeQueue) Capacity() int {
	if q == nil {
		return 0
	}
	return cap(q.ch)
}

func (q *inMemoryEnvelopeQueue) Close() error {
	return nil
}

type inMemoryWritebackQueue struct {
	ch    chan WritebackQueueItem
	items map[string]WritebackQueueItem
	mu    sync.Mutex
}

func NewInMemoryWritebackQueue(capacity int) WritebackQueue {
	if capacity <= 0 {
		capacity = 1024
	}
	return &inMemoryWritebackQueue{
		ch:    make(chan WritebackQueueItem, capacity),
		items: make(map[string]WritebackQueueItem),
	}
}

func (q *inMemoryWritebackQueue) TryEnqueue(task WritebackQueueItem) bool {
	if q == nil || task.OpID == "" {
		return false
	}
	q.mu.Lock()
	q.items[task.OpID] = task
	q.mu.Unlock()
	select {
	case q.ch <- task:
		return true
	default:
		q.mu.Lock()
		delete(q.items, task.OpID)
		q.mu.Unlock()
		return false
	}
}

func (q *inMemoryWritebackQueue) Enqueue(ctx context.Context, task WritebackQueueItem) bool {
	if q == nil || task.OpID == "" {
		return false
	}
	q.mu.Lock()
	q.items[task.OpID] = task
	q.mu.Unlock()
	select {
	case q.ch <- task:
		return true
	case <-ctx.Done():
		q.mu.Lock()
		delete(q.items, task.OpID)
		q.mu.Unlock()
		return false
	}
}

func (q *inMemoryWritebackQueue) Dequeue(ctx context.Context) (WritebackQueueItem, bool) {
	if q == nil {
		return WritebackQueueItem{}, false
	}
	select {
	case task := <-q.ch:
		q.mu.Lock()
		delete(q.items, task.OpID)
		q.mu.Unlock()
		return task, true
	case <-ctx.Done():
		return WritebackQueueItem{}, false
	}
}

func (q *inMemoryWritebackQueue) SnapshotWritebacks() []WritebackQueueItem {
	if q == nil {
		return []WritebackQueueItem{}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	result := make([]WritebackQueueItem, 0, len(q.items))
	for _, item := range q.items {
		result = append(result, item)
	}
	return result
}

func (q *inMemoryWritebackQueue) Depth() int {
	if q == nil {
		return 0
	}
	return len(q.ch)
}

func (q *inMemoryWritebackQueue) Capacity() int {
	if q == nil {
		return 0
	}
	return cap(q.ch)
}

func (q *inMemoryWritebackQueue) Close() error {
	return nil
}

func NewJSONFileStateBackend(path string) *JSONFileStateBackend {
	return &JSONFileStateBackend{Path: strings.TrimSpace(path)}
}

func (b *JSONFileStateBackend) Load() (*persistedState, error) {
	if b == nil || strings.TrimSpace(b.Path) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(b.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var snapshot persistedState
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func (b *JSONFileStateBackend) Save(state *persistedState) error {
	if b == nil || strings.TrimSpace(b.Path) == "" || state == nil {
		return nil
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	dir := filepath.Dir(b.Path)
	if dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := b.Path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, b.Path)
}

// LoadErr returns the error, if any, returned by the state backend when the
// Store loaded its persisted state during construction. A non-nil value means
// the Store is running on empty in-memory state rather than durable state.
func (s *Store) LoadErr() error {
	if s == nil {
		return nil
	}
	return s.loadErr
}

func NewStore() *Store {
	return NewStoreWithOptions(StoreOptions{})
}

func NewStoreWithOptions(opts StoreOptions) *Store {
	maxAttempts := opts.MaxWritebackAttempts
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	retryDelay := opts.WritebackDelay
	if retryDelay <= 0 {
		retryDelay = 50 * time.Millisecond
	}
	maxEnvelopeAttempts := opts.MaxEnvelopeAttempts
	if maxEnvelopeAttempts <= 0 {
		maxEnvelopeAttempts = 3
	}
	envelopeRetryDelay := opts.EnvelopeRetryDelay
	if envelopeRetryDelay <= 0 {
		envelopeRetryDelay = 50 * time.Millisecond
	}
	suppressionWindow := opts.SuppressionWindow
	if suppressionWindow <= 0 {
		suppressionWindow = 2 * time.Minute
	}
	coalesceWindow := opts.CoalesceWindow
	if coalesceWindow <= 0 {
		coalesceWindow = 3 * time.Second
	}
	maxStoredEnvelopes := opts.MaxStoredEnvelopes
	if maxStoredEnvelopes <= 0 {
		maxStoredEnvelopes = 10000
	}
	queueSize := opts.EnvelopeQueueSize
	if queueSize <= 0 {
		queueSize = 1024
	}
	envelopeQueue := opts.EnvelopeQueue
	if envelopeQueue == nil {
		envelopeQueue = NewInMemoryEnvelopeQueue(queueSize)
	}
	writebackQueue := opts.WritebackQueue
	if writebackQueue == nil {
		writebackQueue = NewInMemoryWritebackQueue(1024)
	}
	envelopeWorkers := opts.EnvelopeWorkers
	if envelopeWorkers <= 0 {
		envelopeWorkers = 1
	}
	writebackWorkers := opts.WritebackWorkers
	if writebackWorkers <= 0 {
		writebackWorkers = 1
	}
	providerMaxConcurrency := opts.ProviderMaxConcurrency
	if providerMaxConcurrency <= 0 {
		providerMaxConcurrency = 1
	}
	writer := opts.ProviderWrite
	legacyWriterConfigured := writer != nil
	if writer == nil {
		writer = func(workspaceID, path, revision string) (map[string]any, error) {
			return nil, nil
		}
	}
	actionWriter := opts.ProviderWriteAction
	stateBackend := opts.StateBackend
	if stateBackend == nil && strings.TrimSpace(opts.StateFile) != "" {
		stateBackend = NewJSONFileStateBackend(opts.StateFile)
	}
	queueCtx, queueCancel := context.WithCancel(context.Background())

	adapters := map[string]ProviderAdapter{}
	for _, adapter := range opts.Adapters {
		if adapter == nil || adapter.Provider() == "" {
			continue
		}
		adapters[adapter.Provider()] = adapter
	}
	backendProfile := normalizeProvider(opts.BackendProfile)
	if backendProfile == "" {
		backendProfile = "custom"
	}

	s := &Store{
		workspaces:              map[string]*workspaceState{},
		forks:                   map[string]*forkState{},
		forkByWorkspaceProposal: map[string]string{},
		forkByProposal:          map[string]string{},
		expiredForks:            map[string]time.Time{},
		forkTimers:              map[string]*time.Timer{},
		envelopesByID:           map[string]WebhookEnvelopeRequest{},
		deliveryIndex:           map[string]string{},
		processedEnvs:           map[string]bool{},
		processingEnvs:          map[string]bool{},
		stateBackend:            stateBackend,
		writebackQueue:          writebackQueue,
		envelopeQueue:           envelopeQueue,
		queuedWritebacks:        map[string]struct{}{},
		queuedEnvelopes:         map[string]struct{}{},
		ingressByWS:             map[string]ingressCounter{},
		coalesceIndex:           map[string]string{},
		envelopeAttempts:        map[string]int{},
		envelopeNextAttempt:     map[string]time.Time{},
		deadLetters:             map[string]EnvelopeDeadLetter{},
		checkpointSeals:         map[string]checkpointSealRecord{},
		checkpointGenerations:   map[string]uint64{},
		checkpointConsumerKeys:  map[string]checkpointConsumerBinding{},
		revisionProvenance:      map[string][]revisionProvenanceEntry{},
		providerWrite:           writer,
		providerWriteConfigured: legacyWriterConfigured,
		providerWriteAction:     actionWriter,
		adapters:                adapters,
		backendProfile:          backendProfile,
		maxAttempts:             maxAttempts,
		retryDelay:              retryDelay,
		maxEnvelopeAttempts:     maxEnvelopeAttempts,
		envelopeRetryDelay:      envelopeRetryDelay,
		suppressionWindow:       suppressionWindow,
		coalesceWindow:          coalesceWindow,
		suppressions:            map[string]time.Time{},
		maxStoredEnvelopes:      maxStoredEnvelopes,
		providerMaxConcurrency:  providerMaxConcurrency,
		providerSemaphores:      map[string]chan struct{}{},
		subscribers:             map[string]map[uint64]*eventSubscriber{},
		deleteStormThreshold:    opts.DeleteStormThreshold,
		deleteStormWindow:       opts.DeleteStormWindow,
		deleteStormAdmissions:   map[string][]time.Time{},
		staleRunningOpThreshold: opts.StaleRunningOpThreshold,
		closed:                  make(chan struct{}),
		queueCtx:                queueCtx,
		queueCancel:             queueCancel,
	}
	s.seedQueuedIndexesFromQueues()
	// #569: keep the constructor signature, but retain the load error so the
	// caller (cmd/relayfile) can refuse to start and /health can report the
	// store as degraded instead of serving an empty in-memory store as ready.
	s.loadErr = s.loadFromDisk()
	// #249: quarantine rehydrated delete storms BEFORE the boot re-enqueue
	// scan below — a deploy is a restart, and the scan would otherwise hand
	// a pending file_delete burst to the new executor.
	s.quarantineBootDeleteStorms()
	s.rebuildForkIndexesLocked()
	s.rebuildCoalesceIndexLocked()
	s.scheduleForkExpiryTimers()
	// When ExternalWritebackMode is enabled, writeback workers are not
	// started so items remain in the queue for external consumers to poll
	// via /writeback/pending and ACK via /writeback/{id}/ack.
	//
	// #569: when the state backend failed to load, never start workers. A
	// durable queue can still be readable while state is not (corrupt state
	// file, Postgres state SELECT failing with queue tables reachable), and
	// Dequeue persists the removal: a worker would pop an entry, fail to find
	// its envelope/op in the empty in-memory state and drop it for good before
	// cmd/relayfile has even seen LoadErr(). Leaving the queue untouched keeps
	// the work for a healthy consumer or the next, repaired, start.
	if !opts.DisableWorkers && s.loadErr == nil {
		workerCount := envelopeWorkers
		if !opts.ExternalWritebackMode {
			workerCount += writebackWorkers
		}
		s.wg.Add(workerCount)
		if !opts.ExternalWritebackMode {
			for i := 0; i < writebackWorkers; i++ {
				go func() {
					defer s.wg.Done()
					s.writebackWorker()
				}()
			}
		}
		for i := 0; i < envelopeWorkers; i++ {
			go func() {
				defer s.wg.Done()
				s.envelopeWorker()
			}()
		}
		s.mu.RLock()
		type delayedEnvelopeTask struct {
			id    string
			delay time.Duration
		}
		pendingEnvelopes := make([]string, 0, len(s.envelopesByID))
		delayedEnvelopes := make([]delayedEnvelopeTask, 0)
		for envelopeID := range s.envelopesByID {
			if !s.processedEnvs[envelopeID] {
				if nextAttempt, ok := s.envelopeNextAttempt[envelopeID]; ok {
					if until := time.Until(nextAttempt); until > 0 {
						delayedEnvelopes = append(delayedEnvelopes, delayedEnvelopeTask{id: envelopeID, delay: until})
						continue
					}
				}
				pendingEnvelopes = append(pendingEnvelopes, envelopeID)
			}
		}
		type delayedWritebackTask struct {
			task  writebackTask
			delay time.Duration
		}
		pendingWritebacks := make([]writebackTask, 0)
		delayedWritebacks := make([]delayedWritebackTask, 0)
		for workspaceID, ws := range s.workspaces {
			for opID, op := range ws.Ops {
				if op.Status != "pending" && op.Status != "running" {
					continue
				}
				task := writebackTask{
					WorkspaceID:     workspaceID,
					OpID:            opID,
					Path:            op.Path,
					Revision:        op.Revision,
					ContentIdentity: cloneContentIdentity(op.ContentIdentity),
					CorrelationID:   op.CorrelationID,
				}
				delay := time.Duration(0)
				if op.NextAttemptAt != nil {
					if nextAt, err := time.Parse(time.RFC3339Nano, *op.NextAttemptAt); err == nil {
						if until := time.Until(nextAt); until > 0 {
							delay = until
						}
					}
				}
				if delay > 0 {
					delayedWritebacks = append(delayedWritebacks, delayedWritebackTask{task: task, delay: delay})
					continue
				}
				pendingWritebacks = append(pendingWritebacks, task)
			}
		}
		s.mu.RUnlock()
		for _, envelopeID := range pendingEnvelopes {
			s.enqueueEnvelope(envelopeID)
		}
		for _, delayed := range delayedEnvelopes {
			s.scheduleEnvelopeRetry(delayed.id, delayed.delay)
		}
		for _, task := range pendingWritebacks {
			s.enqueueWriteback(task)
		}
		for _, scheduled := range delayedWritebacks {
			scheduledTask := scheduled.task
			scheduledDelay := scheduled.delay
			time.AfterFunc(scheduledDelay, func() {
				select {
				case <-s.closed:
					return
				default:
					s.enqueueWriteback(scheduledTask)
				}
			})
		}
	}
	return s
}

func (s *Store) seedQueuedIndexesFromQueues() {
	if s.envelopeQueue != nil {
		if snapshotter, ok := s.envelopeQueue.(envelopeQueueSnapshotter); ok {
			for _, envelopeID := range snapshotter.SnapshotEnvelopeIDs() {
				if strings.TrimSpace(envelopeID) == "" {
					continue
				}
				s.queuedEnvelopes[envelopeID] = struct{}{}
			}
		}
	}
	if s.writebackQueue != nil {
		if snapshotter, ok := s.writebackQueue.(writebackQueueSnapshotter); ok {
			for _, task := range snapshotter.SnapshotWritebacks() {
				if strings.TrimSpace(task.OpID) == "" {
					continue
				}
				s.queuedWritebacks[task.OpID] = struct{}{}
			}
		}
	}
}

func (s *Store) Close() {
	s.closeOnce.Do(func() {
		close(s.closed)
		s.mu.Lock()
		for _, timer := range s.forkTimers {
			timer.Stop()
		}
		s.forkTimers = map[string]*time.Timer{}
		s.mu.Unlock()
		s.subscriberMu.Lock()
		s.subscribers = map[string]map[uint64]*eventSubscriber{}
		s.subscriberMu.Unlock()
		if s.queueCancel != nil {
			s.queueCancel()
		}
		if s.envelopeQueue != nil {
			_ = s.envelopeQueue.Close()
		}
		if s.writebackQueue != nil {
			_ = s.writebackQueue.Close()
		}
		if closer, ok := s.stateBackend.(stateBackendCloser); ok && closer != nil {
			_ = closer.Close()
		}
		s.wg.Wait()
	})
}

func (s *Store) ListTree(workspaceID, path string, depth int, cursor string) (TreeResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok {
		return TreeResponse{Path: normalizePath(path), Entries: []TreeEntry{}, NextCursor: nil}, nil
	}

	return listTreeFromFiles(ws.Files, path, depth, cursor)
}

func (s *Store) ReadFile(workspaceID, path string) (File, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok {
		return File{}, ErrNotFound
	}
	file, ok := ws.Files[normalizePath(path)]
	if !ok {
		return File{}, ErrNotFound
	}
	return file, nil
}

func (s *Store) ResolveFilePermissions(workspaceID, path string, includeTarget bool) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok {
		return nil
	}
	target := normalizePath(path)
	permissions := make([]string, 0, 8)
	for _, dir := range ancestorDirectories(target) {
		markerPath := joinPath(dir, DirectoryPermissionMarkerFile)
		if markerPath == target {
			continue
		}
		marker, exists := ws.Files[markerPath]
		if !exists || len(marker.Semantics.Permissions) == 0 {
			continue
		}
		permissions = append(permissions, marker.Semantics.Permissions...)
	}
	if includeTarget {
		if file, exists := ws.Files[target]; exists && len(file.Semantics.Permissions) > 0 {
			permissions = append(permissions, file.Semantics.Permissions...)
		}
	}
	if len(permissions) == 0 {
		return nil
	}
	out := make([]string, len(permissions))
	copy(out, permissions)
	return out
}

func (s *Store) QueryFiles(workspaceID string, req FileQueryRequest) (FileQueryResponse, error) {
	if workspaceID == "" {
		return FileQueryResponse{}, ErrInvalidInput
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok {
		if strings.TrimSpace(req.Cursor) != "" {
			return FileQueryResponse{}, ErrInvalidInput
		}
		return FileQueryResponse{Items: []FileQueryItem{}, NextCursor: nil}, nil
	}
	return queryFilesFromMap(ws.Files, req)
}

func (s *Store) WriteFile(req WriteRequest) (WriteResult, error) {
	if req.IfMatch == "" {
		return WriteResult{}, ErrMissingPrecondition
	}
	if req.WorkspaceID == "" || req.Path == "" {
		return WriteResult{}, ErrInvalidInput
	}
	encoding, err := normalizeEncoding(req.Encoding)
	if err != nil {
		return WriteResult{}, err
	}
	if err := validateEncodedContent(req.Content, encoding); err != nil {
		return WriteResult{}, err
	}

	s.mu.Lock()
	ws := s.ensureWorkspaceLocked(req.WorkspaceID)
	path := normalizePath(req.Path)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	contentType := req.ContentType
	semantics := normalizeSemantics(req.Semantics)
	if contentType == "" {
		contentType = "text/markdown"
	}

	existing, exists := ws.Files[path]
	metadata, metadataErr := normalizeWriteTypeMetadata(req, existing, exists, encoding)
	if metadataErr != nil {
		s.mu.Unlock()
		return WriteResult{}, fmt.Errorf("%w: %v", ErrInvalidInput, metadataErr)
	}
	if !exists {
		if req.IfMatch != "0" && req.IfMatch != "*" {
			s.mu.Unlock()
			return WriteResult{}, ErrNotFound
		}
		revision := s.nextRevisionLocked()
		provider := inferProviderFromPath(path)
		ws.Files[path] = File{
			Path:         path,
			Revision:     revision,
			ContentHash:  contentHashForEncodedContent(req.Content, encoding),
			ContentType:  contentType,
			Content:      req.Content,
			Encoding:     encoding,
			Type:         metadata.Type,
			Target:       metadata.Target,
			Mode:         metadata.Mode,
			Provider:     provider,
			LastEditedAt: now,
			Semantics:    semantics,
		}
		ws.Revision = revision
		result, task := s.recordWriteLocked(ws, path, revision, "file.created", ws.Files[path].Provider, req.CorrelationID)
		_ = s.saveLocked()
		s.mu.Unlock()
		s.enqueueWriteback(task)
		return result, nil
	}

	if req.IfMatch != "*" && req.IfMatch != existing.Revision {
		s.mu.Unlock()
		return WriteResult{}, &ConflictError{
			ExpectedRevision:      req.IfMatch,
			CurrentRevision:       existing.Revision,
			CurrentContentPreview: truncatePreview(existing.Content),
		}
	}

	revision := s.nextRevisionLocked()
	existing.Revision = revision
	existing.ContentType = contentType
	existing.Content = req.Content
	existing.Encoding = encoding
	existing.Type = metadata.Type
	existing.Target = metadata.Target
	existing.Mode = metadata.Mode
	existing.ContentHash = contentHashForEncodedContent(req.Content, encoding)
	existing.LastEditedAt = now
	if !isZeroSemantics(semantics) {
		existing.Semantics = semantics
	}
	ws.Files[path] = existing
	ws.Revision = revision

	result, task := s.recordWriteLocked(ws, path, revision, "file.updated", existing.Provider, req.CorrelationID)
	_ = s.saveLocked()
	s.mu.Unlock()
	s.enqueueWriteback(task)
	return result, nil
}

func (s *Store) BulkWrite(workspaceID string, files []BulkWriteFile) (int, []BulkWriteResult, []BulkWriteError) {
	if strings.TrimSpace(workspaceID) == "" {
		return 0, nil, []BulkWriteError{{
			Code:    "invalid_input",
			Message: ErrInvalidInput.Error(),
		}}
	}
	if len(files) == 0 {
		return 0, nil, nil
	}

	type queuedTask struct {
		task writebackTask
	}

	s.mu.Lock()
	ws := s.ensureWorkspaceLocked(workspaceID)
	now := time.Now().UTC()
	written := 0
	results := make([]BulkWriteResult, 0, len(files))
	errorsOut := make([]BulkWriteError, 0)
	tasks := make([]queuedTask, 0, len(files))

	for _, input := range files {
		path := normalizePath(input.Path)
		if strings.TrimSpace(input.Path) == "" {
			errorsOut = append(errorsOut, BulkWriteError{
				Path:    input.Path,
				Code:    "invalid_path",
				Message: "missing path",
			})
			continue
		}
		encoding, err := normalizeEncoding(input.Encoding)
		if err != nil {
			errorsOut = append(errorsOut, BulkWriteError{
				Path:    path,
				Code:    "invalid_encoding",
				Message: err.Error(),
			})
			continue
		}
		if err := validateEncodedContent(input.Content, encoding); err != nil {
			errorsOut = append(errorsOut, BulkWriteError{
				Path:    path,
				Code:    "invalid_content",
				Message: err.Error(),
			})
			continue
		}
		contentType := strings.TrimSpace(input.ContentType)
		if contentType == "" {
			contentType = "text/markdown"
		}
		if existingOp, ok := findOperationByContentIdentityLocked(ws, input.ContentIdentity, now); ok {
			results = append(results, bulkWriteResultFromOperationLocked(ws, existingOp, path, contentType))
			continue
		}
		existingFile, existed := ws.Files[path]
		metadata, metadataErr := normalizeBulkWriteTypeMetadata(input, existingFile, existed, encoding)
		if metadataErr != nil {
			errorsOut = append(errorsOut, BulkWriteError{Path: path, Code: "invalid_type", Message: metadataErr.Error()})
			continue
		}
		ifMatch := strings.TrimSpace(input.IfMatch)
		if ifMatch != "" {
			if !existed {
				if ifMatch != "0" && ifMatch != "*" {
					errorsOut = append(errorsOut, BulkWriteError{
						Path:             path,
						Code:             "conflict",
						Message:          fmt.Sprintf("expected revision %q but %s does not exist", ifMatch, path),
						ExpectedRevision: ifMatch,
					})
					continue
				}
			} else if ifMatch != "*" && ifMatch != existingFile.Revision {
				errorsOut = append(errorsOut, BulkWriteError{
					Path:             path,
					Code:             "conflict",
					Message:          fmt.Sprintf("expected revision %q but current revision is %q", ifMatch, existingFile.Revision),
					ExpectedRevision: ifMatch,
					CurrentRevision:  existingFile.Revision,
				})
				continue
			}
		}
		revision := s.nextRevisionLocked()
		file := ws.Files[path]
		file.Path = path
		file.Revision = revision
		file.ContentType = contentType
		file.Content = input.Content
		file.Encoding = encoding
		file.ContentHash = contentHashForEncodedContent(input.Content, encoding)
		file.Type = metadata.Type
		file.Target = metadata.Target
		file.Mode = metadata.Mode
		if file.Provider == "" {
			file.Provider = inferProviderFromPath(path)
		}
		file.LastEditedAt = now.Format(time.RFC3339Nano)
		ws.Files[path] = file
		ws.Revision = revision

		eventType := "file.created"
		if existed {
			eventType = "file.updated"
		}
		result, task := s.recordWriteWithContentIdentityLocked(ws, path, revision, eventType, file.Provider, "", input.ContentIdentity)
		results = append(results, BulkWriteResult{
			Path:            path,
			Revision:        revision,
			ContentType:     contentType,
			OpID:            result.OpID,
			ContentIdentity: cloneContentIdentity(input.ContentIdentity),
			Writeback: &BulkWriteWritebackResult{
				Provider: result.Writeback.Provider,
				State:    result.Writeback.State,
			},
		})
		tasks = append(tasks, queuedTask{task: task})
		written++
	}

	_ = s.saveLocked()
	s.mu.Unlock()

	for _, queued := range tasks {
		s.enqueueWriteback(queued.task)
	}
	return written, results, errorsOut
}

func normalizeBulkWriteTypeMetadata(input BulkWriteFile, existing File, exists bool, encoding string) (FileTypeMetadata, error) {
	mode := input.Mode
	typeName := strings.ToLower(strings.TrimSpace(input.Type))
	if typeName == "" {
		typeName = "file"
	}
	// Older bulk clients omitted mode. Preserve executable bits on an
	// existing regular file rather than interpreting the omitted uint32 as an
	// explicit request to clear them.
	if mode == 0 && exists && typeName == "file" && !strings.EqualFold(strings.TrimSpace(existing.Type), "symlink") {
		mode = existing.Mode
	}
	return normalizeTypeMetadata(input.Type, input.Target, mode, encoding, input.Content)
}

func normalizeWriteTypeMetadata(input WriteRequest, existing File, exists bool, encoding string) (FileTypeMetadata, error) {
	mode := input.Mode
	// A legacy singular PUT has no mode field. Preserve an existing regular
	// file's executable bits in that case, while an omitted type deliberately
	// means a regular file so stale symlink identity cannot survive a PUT.
	if mode == 0 && exists && existing.Type != "symlink" {
		mode = existing.Mode
	}
	return normalizeTypeMetadata(input.Type, input.Target, mode, encoding, input.Content)
}

func normalizeTypeMetadata(rawType, target string, mode uint32, rawEncoding, content string) (FileTypeMetadata, error) {
	typeName := strings.ToLower(strings.TrimSpace(rawType))
	if typeName == "" {
		typeName = "file"
	}
	switch typeName {
	case "file":
		if strings.TrimSpace(target) != "" {
			return FileTypeMetadata{}, errors.New("regular files cannot carry a symlink target")
		}
		return FileTypeMetadata{Type: "file", Mode: mode}, nil
	case "symlink":
		if strings.TrimSpace(target) == "" {
			return FileTypeMetadata{}, errors.New("symlink target is required")
		}
		if rawEncoding != "" && !strings.EqualFold(strings.TrimSpace(rawEncoding), "utf-8") {
			return FileTypeMetadata{}, errors.New("symlink content must use utf-8 encoding")
		}
		if content != target {
			return FileTypeMetadata{}, errors.New("symlink content must equal target")
		}
		return FileTypeMetadata{Type: "symlink", Target: target, Mode: mode}, nil
	default:
		return FileTypeMetadata{}, fmt.Errorf("unsupported file type %q", rawType)
	}
}

func findOperationByContentIdentityLocked(ws *workspaceState, identity *ContentIdentity, now time.Time) (OperationStatus, bool) {
	if ws == nil || identity == nil {
		return OperationStatus{}, false
	}
	kind := strings.TrimSpace(identity.Kind)
	key := strings.TrimSpace(identity.Key)
	if kind == "" || key == "" {
		return OperationStatus{}, false
	}
	var matched OperationStatus
	found := false
	for _, op := range ws.Ops {
		if op.ContentIdentity == nil || strings.TrimSpace(op.ContentIdentity.Kind) != kind || strings.TrimSpace(op.ContentIdentity.Key) != key {
			continue
		}
		if contentIdentityExpired(op.ContentIdentity, op.CreatedAt, now) {
			continue
		}
		if !found || op.CreatedAt < matched.CreatedAt || (op.CreatedAt == matched.CreatedAt && op.OpID < matched.OpID) {
			matched = op
			found = true
		}
	}
	return matched, found
}

func contentIdentityExpired(identity *ContentIdentity, createdAt string, now time.Time) bool {
	if identity == nil || identity.TTLSeconds <= 0 {
		return false
	}
	created, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(createdAt))
	if err != nil {
		return false
	}
	return !now.Before(created.Add(time.Duration(identity.TTLSeconds) * time.Second))
}

func bulkWriteResultFromOperationLocked(ws *workspaceState, op OperationStatus, fallbackPath, fallbackContentType string) BulkWriteResult {
	path := normalizePath(op.Path)
	if path == "/" || path == "" {
		path = normalizePath(fallbackPath)
	}
	revision := strings.TrimSpace(op.Revision)
	contentType := strings.TrimSpace(fallbackContentType)
	if file, ok := ws.Files[path]; ok {
		if revision == "" {
			revision = file.Revision
		}
		if strings.TrimSpace(file.ContentType) != "" {
			contentType = file.ContentType
		}
	}
	result := BulkWriteResult{
		Path:            path,
		Revision:        revision,
		ContentType:     contentType,
		OpID:            op.OpID,
		ContentIdentity: cloneContentIdentity(op.ContentIdentity),
		Writeback: &BulkWriteWritebackResult{
			Provider: op.Provider,
			State:    op.Status,
		},
	}
	return result
}

func (s *Store) ExportWorkspace(workspaceID string) ([]File, error) {
	if strings.TrimSpace(workspaceID) == "" {
		return nil, ErrInvalidInput
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok {
		return []File{}, nil
	}
	return sortedFilesFromMap(ws.Files), nil
}

// ExportForkWorkspace returns the fork's merged view, including overlay
// writes and deletions. Callers must use this instead of exporting the live
// workspace when a forkId is supplied.
func (s *Store) ExportForkWorkspace(workspaceID, forkID string) ([]File, error) {
	if strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(forkID) == "" {
		return nil, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fork, err := s.getLiveForkLocked(workspaceID, forkID, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return sortedFilesFromMap(s.mergedForkFilesLocked(fork)), nil
}

func (s *Store) DeleteFile(req DeleteRequest) (WriteResult, error) {
	if req.IfMatch == "" {
		return WriteResult{}, ErrMissingPrecondition
	}
	if req.WorkspaceID == "" || req.Path == "" {
		return WriteResult{}, ErrInvalidInput
	}

	s.mu.Lock()
	ws := s.ensureWorkspaceLocked(req.WorkspaceID)
	path := normalizePath(req.Path)
	existing, exists := ws.Files[path]
	if !exists {
		s.mu.Unlock()
		return WriteResult{}, ErrNotFound
	}
	if req.IfMatch != "*" && req.IfMatch != existing.Revision {
		s.mu.Unlock()
		return WriteResult{}, &ConflictError{
			ExpectedRevision:      req.IfMatch,
			CurrentRevision:       existing.Revision,
			CurrentContentPreview: truncatePreview(existing.Content),
		}
	}
	// #249: the delete-storm breaker refuses the fs mutation itself — the
	// 2026-06-06 incident destroyed records even though every provider call
	// failed, so guarding only the writeback would guard the wrong harm.
	if err := s.admitDeleteLocked(req.WorkspaceID, time.Now().UTC()); err != nil {
		s.mu.Unlock()
		return WriteResult{}, err
	}
	aclPermissions := resolvePermissionsFromFiles(ws.Files, path, true)
	delete(ws.Files, path)

	revision := s.nextRevisionLocked()
	ws.Revision = revision
	result, task := s.recordWriteWithACLPermissionsLocked(ws, path, revision, "file.deleted", existing.Provider, req.CorrelationID, aclPermissions)
	_ = s.saveLocked()
	s.mu.Unlock()
	s.enqueueWriteback(task)
	return result, nil
}

func (s *Store) CreateFork(workspaceID, proposalID string, ttlSeconds int64) (ForkHandle, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	proposalID = strings.TrimSpace(proposalID)
	if workspaceID == "" || proposalID == "" {
		return ForkHandle{}, ErrInvalidInput
	}

	now := time.Now().UTC()
	s.mu.Lock()
	s.expireForksLocked(now)

	key := forkWorkspaceProposalKey(workspaceID, proposalID)
	if existingForkID := s.forkByWorkspaceProposal[key]; existingForkID != "" {
		if existing := s.forks[existingForkID]; existing != nil {
			handle := existing.handle()
			s.mu.Unlock()
			return handle, nil
		}
		delete(s.forkByWorkspaceProposal, key)
	}
	if existingForkID := s.forkByProposal[proposalID]; existingForkID != "" {
		if existing := s.forks[existingForkID]; existing != nil && existing.WorkspaceID != workspaceID {
			s.mu.Unlock()
			return ForkHandle{}, ErrForkProposalConflict
		}
	}

	forkID := newForkID()
	createdAt := now.Format(time.RFC3339Nano)
	expiresAt := now.Add(normalizeForkTTL(ttlSeconds)).Format(time.RFC3339Nano)
	fork := &forkState{
		ForkID:                 forkID,
		WorkspaceID:            workspaceID,
		ProposalID:             proposalID,
		ParentRevision:         s.currentWorkspaceRevisionLocked(workspaceID),
		CreatedAt:              createdAt,
		ExpiresAt:              expiresAt,
		Overlay:                map[string]ForkOverlayEntry{},
		OverlayRevisionCounter: 0,
	}
	s.forks[forkID] = fork
	s.forkByWorkspaceProposal[key] = forkID
	s.forkByProposal[proposalID] = forkID
	delete(s.expiredForks, forkID)
	_ = s.saveLocked()
	handle := fork.handle()
	s.mu.Unlock()

	s.scheduleForkExpiry(forkID, expiresAt)
	return handle, nil
}

func (s *Store) DiscardFork(workspaceID, forkID string) error {
	workspaceID = strings.TrimSpace(workspaceID)
	forkID = strings.TrimSpace(forkID)
	if workspaceID == "" || forkID == "" {
		return ErrInvalidInput
	}

	s.mu.Lock()
	fork := s.forks[forkID]
	if fork == nil || fork.WorkspaceID != workspaceID {
		s.mu.Unlock()
		return nil
	}
	s.deleteForkLocked(forkID, false)
	_ = s.saveLocked()
	s.mu.Unlock()
	return nil
}

func (s *Store) CommitFork(workspaceID, forkID, correlationID string) (ForkCommitResponse, error) {
	return s.CommitForkWithValidator(workspaceID, forkID, correlationID, nil)
}

func (s *Store) CommitForkWithValidator(workspaceID, forkID, correlationID string, validate ForkCommitValidator) (ForkCommitResponse, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	forkID = strings.TrimSpace(forkID)
	if workspaceID == "" || forkID == "" {
		return ForkCommitResponse{}, ErrInvalidInput
	}

	s.mu.Lock()
	fork, err := s.getLiveForkLocked(workspaceID, forkID, time.Now().UTC())
	if err != nil {
		s.mu.Unlock()
		return ForkCommitResponse{}, err
	}

	currentRevision := s.currentWorkspaceRevisionLocked(workspaceID)
	ws := s.ensureWorkspaceLocked(workspaceID)
	paths := make([]string, 0, len(fork.Overlay))
	for path := range fork.Overlay {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		entry := fork.Overlay[path]
		if entry.BaseRevision == "" {
			// Overlay entry persisted by a pre-Phase-1 binary, before
			// BaseRevision existed — Go's JSON unmarshal leaves it as the
			// zero value "". New code always sets an explicit "0" for a
			// path that didn't exist at first-touch (writeForkOverlayLocked,
			// DeleteForkFile), so an empty string unambiguously means
			// "we don't know this path's real base revision." Treating that
			// as "0" would wrongly assume the path never existed, which can
			// spuriously conflict (or worse, wrongly NOT conflict) — fall
			// back to the old whole-workspace check for this fork instead,
			// which is what a pre-Phase-1 binary would have done.
			if currentRevision != fork.ParentRevision {
				s.mu.Unlock()
				return ForkCommitResponse{}, &ParentMovedError{CurrentRevision: currentRevision}
			}
			continue
		}
		currentPathRevision := "0"
		if current, exists := ws.Files[path]; exists {
			currentPathRevision = current.Revision
		}
		if currentPathRevision != entry.BaseRevision {
			s.mu.Unlock()
			return ForkCommitResponse{}, &ParentMovedError{CurrentRevision: currentRevision}
		}
	}

	if validate != nil {
		entries := make([]ForkCommitEntry, 0, len(paths))
		for _, path := range paths {
			entry := fork.Overlay[path]
			if entry.Type != "write" && entry.Type != "delete" {
				continue
			}
			_, parentExists := ws.Files[path]
			entries = append(entries, ForkCommitEntry{
				Path:        normalizePath(path),
				Type:        entry.Type,
				Permissions: resolvePermissionsFromFiles(ws.Files, path, parentExists || entry.Type == "delete"),
			})
		}
		if err := validate(entries); err != nil {
			s.mu.Unlock()
			return ForkCommitResponse{}, err
		}
	}

	writtenCount := 0
	deletedCount := 0
	revision := currentRevision
	tasks := make([]writebackTask, 0, len(paths))
	now := time.Now().UTC().Format(time.RFC3339Nano)

	for _, path := range paths {
		entry := fork.Overlay[path]
		switch entry.Type {
		case "write":
			if entry.File == nil {
				continue
			}
			existing, existed := ws.Files[path]
			file := *entry.File
			file.Path = normalizePath(path)
			revision = s.nextRevisionLocked()
			file.Revision = revision
			if file.ContentType == "" {
				file.ContentType = "text/markdown"
			}
			if file.Provider == "" {
				if existing.Provider != "" {
					file.Provider = existing.Provider
				} else {
					file.Provider = inferProviderFromPath(file.Path)
				}
			}
			if file.LastEditedAt == "" {
				file.LastEditedAt = now
			}
			ws.Files[file.Path] = file
			ws.Revision = revision
			eventType := "file.created"
			if existed {
				eventType = "file.updated"
			}
			_, task := s.recordWriteLocked(ws, file.Path, revision, eventType, file.Provider, correlationID)
			tasks = append(tasks, task)
			writtenCount++
		case "delete":
			existing, existed := ws.Files[path]
			if existed {
				aclPermissions := resolvePermissionsFromFiles(ws.Files, path, true)
				delete(ws.Files, path)
				revision = s.nextRevisionLocked()
				ws.Revision = revision
				_, task := s.recordWriteWithACLPermissionsLocked(ws, path, revision, "file.deleted", existing.Provider, correlationID, aclPermissions)
				tasks = append(tasks, task)
			}
			if existed {
				if existed {
					deletedCount++
				}
			}
		}
	}

	s.deleteForkLocked(forkID, false)
	_ = s.saveLocked()
	s.mu.Unlock()

	for _, task := range tasks {
		s.enqueueWriteback(task)
	}

	return ForkCommitResponse{
		Revision:     revision,
		WrittenCount: writtenCount,
		DeletedCount: deletedCount,
	}, nil
}

// RebaseFork re-pins a fork against the current live parent state instead
// of forcing a hard discard-and-redo on parent_moved. Paths whose
// BaseRevision already matches live are silently re-pinned (a no-op).
// Paths that diverged are reported as RebaseConflict entries and left
// untouched in the overlay — the caller resolves each one explicitly via
// WriteForkFile/DeleteForkFile citing the reported LiveRevision as IfMatch
// (see writeForkOverlayLocked's resolvedBaseRevision handling), then can
// retry commit. A legacy overlay entry (BaseRevision == "", persisted by a
// pre-Phase-1 binary) is always reported as a conflict — there's no reliable
// per-path base to compare, so it can't be silently cleared the way a
// modern matching entry can.
func (s *Store) RebaseFork(workspaceID, forkID string) (RebaseResponse, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	forkID = strings.TrimSpace(forkID)
	if workspaceID == "" || forkID == "" {
		return RebaseResponse{}, ErrInvalidInput
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	fork, err := s.getLiveForkLocked(workspaceID, forkID, time.Now().UTC())
	if err != nil {
		return RebaseResponse{}, err
	}

	ws := s.ensureWorkspaceLocked(workspaceID)
	paths := make([]string, 0, len(fork.Overlay))
	for path := range fork.Overlay {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	cleanCount := 0
	conflicts := make([]RebaseConflict, 0)
	for _, path := range paths {
		entry := fork.Overlay[path]
		liveFile, liveExists := ws.Files[path]
		liveRevision := "0"
		if liveExists {
			liveRevision = liveFile.Revision
		}

		if entry.BaseRevision != "" && entry.BaseRevision == liveRevision {
			cleanCount++
			continue
		}

		conflict := RebaseConflict{
			Path:         path,
			ForkType:     entry.Type,
			LiveExists:   liveExists,
			LiveRevision: liveRevision,
		}
		if liveExists {
			conflict.LiveContentPreview = truncatePreview(liveFile.Content)
		}
		conflicts = append(conflicts, conflict)
	}

	fork.ParentRevision = s.currentWorkspaceRevisionLocked(workspaceID)
	_ = s.saveLocked()

	return RebaseResponse{
		ParentRevision: fork.ParentRevision,
		CleanCount:     cleanCount,
		Conflicts:      conflicts,
	}, nil
}

func (s *Store) ReadForkFile(workspaceID, forkID, path string) (File, error) {
	if strings.TrimSpace(path) == "" {
		return File{}, ErrInvalidInput
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	fork, err := s.getLiveForkLocked(workspaceID, forkID, time.Now().UTC())
	if err != nil {
		return File{}, err
	}
	file, ok := s.readForkFileLocked(fork, normalizePath(path))
	if !ok {
		return File{}, ErrNotFound
	}
	return file, nil
}

func (s *Store) WriteForkFile(req WriteRequest, forkID string) (WriteResult, error) {
	if req.IfMatch == "" {
		return WriteResult{}, ErrMissingPrecondition
	}
	if req.WorkspaceID == "" || req.Path == "" || strings.TrimSpace(forkID) == "" {
		return WriteResult{}, ErrInvalidInput
	}
	encoding, err := normalizeEncoding(req.Encoding)
	if err != nil {
		return WriteResult{}, err
	}
	if err := validateEncodedContent(req.Content, encoding); err != nil {
		return WriteResult{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	fork, err := s.getLiveForkLocked(req.WorkspaceID, forkID, time.Now().UTC())
	if err != nil {
		return WriteResult{}, err
	}
	path := normalizePath(req.Path)
	existing, exists := s.readForkFileLocked(fork, path)
	metadata, metadataErr := normalizeWriteTypeMetadata(req, existing, exists, encoding)
	if metadataErr != nil {
		return WriteResult{}, fmt.Errorf("%w: %v", ErrInvalidInput, metadataErr)
	}
	var resolvedBaseRevision *string
	if exists && req.IfMatch != "*" && req.IfMatch != existing.Revision {
		// The fork's own overlay revision didn't match. If this path was
		// already touched in this fork, the caller may be resolving a
		// rebase conflict (RebaseFork reports the live parent's current
		// revision for a conflicting path) rather than continuing a normal
		// edit sequence — accept it if IfMatch cites that live revision
		// exactly, and reset BaseRevision to it so a subsequent commit
		// no longer sees this path as conflicting.
		if _, touched := fork.Overlay[path]; touched {
			ws := s.ensureWorkspaceLocked(req.WorkspaceID)
			liveRevision := "0"
			if liveFile, liveExists := ws.Files[path]; liveExists {
				liveRevision = liveFile.Revision
			}
			if req.IfMatch == liveRevision {
				resolvedBaseRevision = &liveRevision
			} else {
				return WriteResult{}, &ConflictError{
					ExpectedRevision:      req.IfMatch,
					CurrentRevision:       existing.Revision,
					CurrentContentPreview: truncatePreview(existing.Content),
				}
			}
		} else {
			return WriteResult{}, &ConflictError{
				ExpectedRevision:      req.IfMatch,
				CurrentRevision:       existing.Revision,
				CurrentContentPreview: truncatePreview(existing.Content),
			}
		}
	}
	if !exists && req.IfMatch != "0" && req.IfMatch != "*" {
		return WriteResult{}, ErrNotFound
	}

	result := s.writeForkOverlayLocked(fork, WriteRequest{
		WorkspaceID:   req.WorkspaceID,
		Path:          path,
		IfMatch:       req.IfMatch,
		ContentType:   req.ContentType,
		Content:       req.Content,
		Encoding:      encoding,
		Type:          metadata.Type,
		Target:        metadata.Target,
		Mode:          metadata.Mode,
		Semantics:     req.Semantics,
		CorrelationID: req.CorrelationID,
	}, existing, exists, resolvedBaseRevision)
	_ = s.saveLocked()
	return result, nil
}

func (s *Store) BulkWriteFork(workspaceID, forkID string, files []BulkWriteFile) (int, []BulkWriteResult, []BulkWriteError) {
	if strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(forkID) == "" {
		return 0, nil, []BulkWriteError{{
			Code:    "invalid_input",
			Message: ErrInvalidInput.Error(),
		}}
	}
	if len(files) == 0 {
		return 0, nil, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	fork, err := s.getLiveForkLocked(workspaceID, forkID, time.Now().UTC())
	if err != nil {
		return 0, nil, []BulkWriteError{{
			Code:    forkBulkErrorCode(err),
			Message: err.Error(),
		}}
	}

	written := 0
	results := make([]BulkWriteResult, 0, len(files))
	errorsOut := make([]BulkWriteError, 0)
	for _, input := range files {
		path := normalizePath(input.Path)
		if strings.TrimSpace(input.Path) == "" {
			errorsOut = append(errorsOut, BulkWriteError{
				Path:    input.Path,
				Code:    "invalid_path",
				Message: "missing path",
			})
			continue
		}
		encoding, err := normalizeEncoding(input.Encoding)
		if err != nil {
			errorsOut = append(errorsOut, BulkWriteError{
				Path:    path,
				Code:    "invalid_encoding",
				Message: err.Error(),
			})
			continue
		}
		if err := validateEncodedContent(input.Content, encoding); err != nil {
			errorsOut = append(errorsOut, BulkWriteError{
				Path:    path,
				Code:    "invalid_content",
				Message: err.Error(),
			})
			continue
		}
		existing, exists := s.readForkFileLocked(fork, path)
		metadata, metadataErr := normalizeBulkWriteTypeMetadata(input, existing, exists, encoding)
		if metadataErr != nil {
			errorsOut = append(errorsOut, BulkWriteError{Path: path, Code: "invalid_type", Message: metadataErr.Error()})
			continue
		}
		ifMatch := strings.TrimSpace(input.IfMatch)
		if ifMatch != "" {
			if !exists {
				if ifMatch != "0" && ifMatch != "*" {
					errorsOut = append(errorsOut, BulkWriteError{
						Path:             path,
						Code:             "conflict",
						Message:          fmt.Sprintf("expected revision %q but %s does not exist", ifMatch, path),
						ExpectedRevision: ifMatch,
					})
					continue
				}
			} else if ifMatch != "*" && ifMatch != existing.Revision {
				errorsOut = append(errorsOut, BulkWriteError{
					Path:             path,
					Code:             "conflict",
					Message:          fmt.Sprintf("expected revision %q but current revision is %q", ifMatch, existing.Revision),
					ExpectedRevision: ifMatch,
					CurrentRevision:  existing.Revision,
				})
				continue
			}
		}
		result := s.writeForkOverlayLocked(fork, WriteRequest{
			WorkspaceID: workspaceID,
			Path:        path,
			IfMatch:     "*",
			ContentType: input.ContentType,
			Content:     input.Content,
			Encoding:    encoding,
			Type:        metadata.Type,
			Target:      metadata.Target,
			Mode:        metadata.Mode,
		}, existing, exists, nil)
		if entry, ok := fork.Overlay[path]; ok && entry.File != nil {
			entry.File.Type = metadata.Type
			entry.File.Target = metadata.Target
			entry.File.Mode = metadata.Mode
			fork.Overlay[path] = entry
		}
		contentType := strings.TrimSpace(input.ContentType)
		if contentType == "" {
			contentType = "text/markdown"
		}
		results = append(results, BulkWriteResult{
			Path:        path,
			Revision:    result.TargetRevision,
			ContentType: contentType,
		})
		written++
	}
	_ = s.saveLocked()
	return written, results, errorsOut
}

func (s *Store) DeleteForkFile(req DeleteRequest, forkID string) (WriteResult, error) {
	if req.IfMatch == "" {
		return WriteResult{}, ErrMissingPrecondition
	}
	if req.WorkspaceID == "" || req.Path == "" || strings.TrimSpace(forkID) == "" {
		return WriteResult{}, ErrInvalidInput
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	fork, err := s.getLiveForkLocked(req.WorkspaceID, forkID, time.Now().UTC())
	if err != nil {
		return WriteResult{}, err
	}
	path := normalizePath(req.Path)
	existing, exists := s.readForkFileLocked(fork, path)
	if !exists {
		return WriteResult{}, ErrNotFound
	}
	var resolvedBaseRevision *string
	if req.IfMatch != "*" && req.IfMatch != existing.Revision {
		// Same rebase-conflict-resolution allowance as WriteForkFile: if
		// this path was already touched and IfMatch cites the live
		// parent's current revision instead of the fork's own overlay
		// revision, accept the delete and reset BaseRevision to it.
		if _, touched := fork.Overlay[path]; touched {
			ws := s.ensureWorkspaceLocked(req.WorkspaceID)
			liveRevision := "0"
			if liveFile, liveExists := ws.Files[path]; liveExists {
				liveRevision = liveFile.Revision
			}
			if req.IfMatch == liveRevision {
				resolvedBaseRevision = &liveRevision
			} else {
				return WriteResult{}, &ConflictError{
					ExpectedRevision:      req.IfMatch,
					CurrentRevision:       existing.Revision,
					CurrentContentPreview: truncatePreview(existing.Content),
				}
			}
		} else {
			return WriteResult{}, &ConflictError{
				ExpectedRevision:      req.IfMatch,
				CurrentRevision:       existing.Revision,
				CurrentContentPreview: truncatePreview(existing.Content),
			}
		}
	}

	var baseRevision string
	switch {
	case resolvedBaseRevision != nil:
		baseRevision = *resolvedBaseRevision
	default:
		baseRevision = "0"
		if entry, touched := fork.Overlay[path]; touched {
			baseRevision = entry.BaseRevision
		} else if exists {
			baseRevision = existing.Revision
		}
	}
	revision := s.nextForkOverlayRevisionLocked(fork)
	fork.Overlay[path] = ForkOverlayEntry{
		Type:         "delete",
		Revision:     revision,
		BaseRevision: baseRevision,
		DeletedAt:    time.Now().UTC().Format(time.RFC3339Nano),
	}
	_ = s.saveLocked()
	result := WriteResult{OpID: "fork:" + fork.ForkID + ":op:" + strconv.FormatUint(fork.OverlayRevisionCounter, 10), Status: "queued", TargetRevision: revision}
	result.Writeback.Provider = existing.Provider
	result.Writeback.State = "pending"
	return result, nil
}

func (s *Store) ListForkTree(workspaceID, forkID, path string, depth int, cursor string) (TreeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fork, err := s.getLiveForkLocked(workspaceID, forkID, time.Now().UTC())
	if err != nil {
		return TreeResponse{}, err
	}
	ws := s.workspaces[workspaceID]
	if ws == nil {
		return TreeResponse{Path: normalizePath(path), Entries: []TreeEntry{}, NextCursor: nil}, nil
	}
	return listTreeFromForkEntries(ws.Files, fork.Overlay, path, depth, cursor)
}

func (s *Store) QueryForkFiles(workspaceID, forkID string, req FileQueryRequest) (FileQueryResponse, error) {
	if workspaceID == "" || strings.TrimSpace(forkID) == "" {
		return FileQueryResponse{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fork, err := s.getLiveForkLocked(workspaceID, forkID, time.Now().UTC())
	if err != nil {
		return FileQueryResponse{}, err
	}
	ws := s.workspaces[workspaceID]
	if ws == nil {
		if strings.TrimSpace(req.Cursor) != "" {
			return FileQueryResponse{}, ErrInvalidInput
		}
		return FileQueryResponse{Items: []FileQueryItem{}, NextCursor: nil}, nil
	}
	return queryFilesFromForkEntries(ws.Files, fork.Overlay, req)
}

func (s *Store) ResolveForkFilePermissions(workspaceID, forkID, path string, includeTarget bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	fork, err := s.getLiveForkLocked(workspaceID, forkID, time.Now().UTC())
	if err != nil {
		return nil
	}
	ws := s.workspaces[workspaceID]
	if ws == nil {
		return nil
	}
	return resolvePermissionsFromForkEntries(ws.Files, fork.Overlay, path, includeTarget)
}

func (s *Store) GetEvents(workspaceID, provider, cursor string, limit int) (EventFeed, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok || len(ws.Events) == 0 {
		return EventFeed{Events: []Event{}, NextCursor: nil}, nil
	}
	if limit <= 0 {
		limit = 200
	}
	events := ws.Events
	normalizedProvider := normalizeProvider(provider)
	if normalizedProvider != "" {
		filtered := make([]Event, 0, len(ws.Events))
		for _, event := range ws.Events {
			if eventProvider(event) == normalizedProvider {
				filtered = append(filtered, event)
			}
		}
		events = filtered
	}
	if len(events) == 0 {
		return EventFeed{Events: []Event{}, NextCursor: nil}, nil
	}

	start := 0
	if cursor != "" {
		for i := range events {
			if events[i].EventID == cursor {
				start = i + 1
				break
			}
		}
	}
	if start >= len(events) {
		return EventFeed{Events: []Event{}, NextCursor: nil}, nil
	}
	end := start + limit
	if end > len(events) {
		end = len(events)
	}
	chunk := append([]Event(nil), events[start:end]...)

	var nextCursor *string
	if end < len(events) {
		next := events[end-1].EventID
		nextCursor = &next
	}

	return EventFeed{Events: chunk, NextCursor: nextCursor}, nil
}

// GetEventsTail returns up to `limit` events for the workspace in reverse
// chronological order (newest first), optionally filtered by provider.
// Mirrors the cloud's /fs/events?direction=desc semantics so daemon
// clients can resolve the latest event id in one round trip instead of
// paginating the whole feed.
//
// `cursor` is treated as an exclusive upper bound: only events older than
// (occurring before) the cursored event are returned. Pass "" to start
// from the newest event. When more older events remain, the returned
// NextCursor points to the oldest event in the returned page so a
// follow-up call with that cursor advances to the next older page.
func (s *Store) GetEventsTail(workspaceID, provider, cursor string, limit int) (EventFeed, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok || len(ws.Events) == 0 {
		return EventFeed{Events: []Event{}, NextCursor: nil}, nil
	}
	if limit <= 0 {
		limit = 200
	}
	events := ws.Events
	normalizedProvider := normalizeProvider(provider)
	if normalizedProvider != "" {
		filtered := make([]Event, 0, len(ws.Events))
		for _, event := range ws.Events {
			if eventProvider(event) == normalizedProvider {
				filtered = append(filtered, event)
			}
		}
		events = filtered
	}
	if len(events) == 0 {
		return EventFeed{Events: []Event{}, NextCursor: nil}, nil
	}
	end := len(events)
	if cursor != "" {
		end = 0
		for i := range events {
			if events[i].EventID == cursor {
				end = i
				break
			}
		}
	}
	if end <= 0 {
		return EventFeed{Events: []Event{}, NextCursor: nil}, nil
	}
	start := end - limit
	if start < 0 {
		start = 0
	}
	tail := events[start:end]
	chunk := make([]Event, len(tail))
	for i := range tail {
		chunk[i] = tail[len(tail)-1-i]
	}
	var nextCursor *string
	if start > 0 {
		next := events[start].EventID
		nextCursor = &next
	}
	return EventFeed{Events: chunk, NextCursor: nextCursor}, nil
}

func (s *Store) GetRecentEvents(workspaceID string, limit int) ([]Event, error) {
	if workspaceID == "" {
		return []Event{}, ErrInvalidInput
	}
	if limit <= 0 {
		return []Event{}, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok || len(ws.Events) == 0 {
		return []Event{}, nil
	}
	start := len(ws.Events) - limit
	if start < 0 {
		start = 0
	}
	return append([]Event(nil), ws.Events[start:]...), nil
}

func (s *Store) GetEventsAfterCursor(workspaceID, cursor string, limit int) ([]Event, error) {
	if workspaceID == "" || strings.TrimSpace(cursor) == "" {
		return []Event{}, ErrInvalidInput
	}
	if limit <= 0 {
		return []Event{}, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok || len(ws.Events) == 0 {
		return []Event{}, nil
	}
	cursorOrdinal, ok := parseEventIDOrdinal(cursor)
	if !ok {
		return []Event{}, nil
	}
	index := sort.Search(len(ws.Events), func(i int) bool {
		ordinal, ok := parseEventIDOrdinal(ws.Events[i].EventID)
		return ok && ordinal >= cursorOrdinal
	})
	if index >= len(ws.Events) || ws.Events[index].EventID != cursor {
		return []Event{}, nil
	}
	start := index + 1
	if start >= len(ws.Events) {
		return []Event{}, nil
	}
	end := start + limit
	if end > len(ws.Events) {
		end = len(ws.Events)
	}
	return append([]Event(nil), ws.Events[start:end]...), nil
}

func parseEventIDOrdinal(eventID string) (uint64, bool) {
	value := strings.TrimPrefix(strings.TrimSpace(eventID), "evt_")
	if value == "" || value == eventID {
		return 0, false
	}
	ordinal, err := strconv.ParseUint(value, 10, 64)
	return ordinal, err == nil
}

func (s *Store) Subscribe(workspaceID string, ch chan<- Event) func() {
	return s.SubscribeWithOverflow(workspaceID, ch, nil)
}

// SubscribeWithOverflow registers a live event subscriber and signals the
// supplied overflow channel exactly once if its event buffer fills. Once a
// gap is observed the subscription is latched: no later event is admitted.
// Consumers can therefore reconnect from their last contiguous event cursor
// without accidentally advancing past the missing event. The overflow channel
// is producer-owned and must be empty and buffered with capacity of at least
// one; the caller must not send to or close it. This guarantees the single
// latched signal cannot itself be dropped.
func (s *Store) SubscribeWithOverflow(workspaceID string, ch chan<- Event, overflow chan<- struct{}) func() {
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID == "" || ch == nil {
		return func() {}
	}
	if overflow != nil && (cap(overflow) < 1 || len(overflow) != 0) {
		panic("relayfile: overflow signal channel must be empty and buffered")
	}
	s.subscriberMu.Lock()
	s.subscriberCounter++
	subID := s.subscriberCounter
	if s.subscribers == nil {
		s.subscribers = map[string]map[uint64]*eventSubscriber{}
	}
	if s.subscribers[workspaceID] == nil {
		s.subscribers[workspaceID] = map[uint64]*eventSubscriber{}
	}
	s.subscribers[workspaceID][subID] = &eventSubscriber{events: ch, overflow: overflow}
	s.subscriberMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.subscriberMu.Lock()
			defer s.subscriberMu.Unlock()
			subscribers := s.subscribers[workspaceID]
			if subscribers == nil {
				return
			}
			delete(subscribers, subID)
			if len(subscribers) == 0 {
				delete(s.subscribers, workspaceID)
			}
		})
	}
}

func (s *Store) GetOperation(workspaceID, opID string) (OperationStatus, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok {
		return OperationStatus{}, ErrNotFound
	}
	op, ok := ws.Ops[opID]
	if !ok {
		return OperationStatus{}, ErrNotFound
	}
	return op, nil
}

func (s *Store) ListOperations(workspaceID, status, action, provider, cursor string, limit int) (OperationFeed, error) {
	if workspaceID == "" {
		return OperationFeed{}, ErrInvalidInput
	}
	provider = normalizeProvider(provider)
	if limit <= 0 {
		limit = 100
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok {
		if cursor != "" {
			return OperationFeed{}, ErrInvalidInput
		}
		return OperationFeed{Items: []OperationStatus{}, NextCursor: nil}, nil
	}
	opIDs := make([]string, 0, len(ws.Ops))
	for opID, op := range ws.Ops {
		if status != "" && op.Status != status {
			continue
		}
		if action != "" && op.Action != action {
			continue
		}
		if provider != "" && op.Provider != provider {
			continue
		}
		opIDs = append(opIDs, opID)
	}
	sort.Slice(opIDs, func(i, j int) bool {
		left := operationIDSeq(opIDs[i])
		right := operationIDSeq(opIDs[j])
		if left == right {
			return opIDs[i] > opIDs[j]
		}
		return left > right
	})
	start := 0
	if cursor != "" {
		found := false
		for i := range opIDs {
			if opIDs[i] == cursor {
				start = i + 1
				found = true
				break
			}
		}
		if !found {
			return OperationFeed{}, ErrInvalidInput
		}
	}
	if start >= len(opIDs) {
		return OperationFeed{Items: []OperationStatus{}, NextCursor: nil}, nil
	}
	end := start + limit
	if end > len(opIDs) {
		end = len(opIDs)
	}
	items := make([]OperationStatus, 0, end-start)
	for _, opID := range opIDs[start:end] {
		items = append(items, ws.Ops[opID])
	}
	var next *string
	if end < len(opIDs) {
		cursorValue := opIDs[end-1]
		next = &cursorValue
	}
	return OperationFeed{Items: items, NextCursor: next}, nil
}

func (s *Store) GetSyncStatus(workspaceID string, provider string) (SyncStatus, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.buildSyncStatusLocked(workspaceID, provider), nil
}

func (s *Store) ListSyncStatuses(provider string) map[string]SyncStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	normalizedProvider := normalizeProvider(provider)

	type syncProviderAggregate struct {
		latestProcessedAt         time.Time
		latestProcessedEnvelopeID string
		oldestPendingAt           time.Time
		latestDeadLetterAt        time.Time
		lastDeadLetterError       string
		deadLetteredEnvelopes     int
		latestDeadLetteredOpSeq   int64
		lastDeadLetteredOpError   string
		deadLetteredOps           int
		failureCodes              map[string]int
	}
	type syncWorkspaceAggregate struct {
		providers map[string]*syncProviderAggregate
	}

	workspaceSet := make(map[string]struct{}, len(s.workspaces)+len(s.ingressByWS))
	workspaceAggregates := map[string]*syncWorkspaceAggregate{}
	ensureWorkspace := func(workspaceID string) *syncWorkspaceAggregate {
		if workspaceID == "" {
			return nil
		}
		workspaceSet[workspaceID] = struct{}{}
		aggregate := workspaceAggregates[workspaceID]
		if aggregate == nil {
			aggregate = &syncWorkspaceAggregate{
				providers: map[string]*syncProviderAggregate{},
			}
			workspaceAggregates[workspaceID] = aggregate
		}
		return aggregate
	}
	ensureProvider := func(workspaceAggregate *syncWorkspaceAggregate, providerName string) *syncProviderAggregate {
		if workspaceAggregate == nil {
			return nil
		}
		providerName = normalizeProvider(providerName)
		if providerName == "" {
			return nil
		}
		aggregate := workspaceAggregate.providers[providerName]
		if aggregate == nil {
			aggregate = &syncProviderAggregate{
				failureCodes: map[string]int{},
			}
			workspaceAggregate.providers[providerName] = aggregate
		}
		return aggregate
	}

	for workspaceID := range s.workspaces {
		ensureWorkspace(workspaceID)
	}
	for workspaceID := range s.ingressByWS {
		ensureWorkspace(workspaceID)
	}
	for envelopeID, envelope := range s.envelopesByID {
		workspaceAggregate := ensureWorkspace(envelope.WorkspaceID)
		providerAggregate := ensureProvider(workspaceAggregate, envelope.Provider)
		if providerAggregate == nil {
			continue
		}
		receivedAt, err := time.Parse(time.RFC3339Nano, envelope.ReceivedAt)
		if err != nil {
			continue
		}
		if s.processedEnvs[envelopeID] {
			if providerAggregate.latestProcessedAt.IsZero() ||
				receivedAt.After(providerAggregate.latestProcessedAt) ||
				(receivedAt.Equal(providerAggregate.latestProcessedAt) && envelopeID > providerAggregate.latestProcessedEnvelopeID) {
				providerAggregate.latestProcessedAt = receivedAt
				providerAggregate.latestProcessedEnvelopeID = envelopeID
			}
			continue
		}
		if providerAggregate.oldestPendingAt.IsZero() || receivedAt.Before(providerAggregate.oldestPendingAt) {
			providerAggregate.oldestPendingAt = receivedAt
		}
	}
	for _, dead := range s.deadLetters {
		workspaceAggregate := ensureWorkspace(dead.WorkspaceID)
		providerAggregate := ensureProvider(workspaceAggregate, dead.Provider)
		if providerAggregate == nil {
			continue
		}
		providerAggregate.deadLetteredEnvelopes++
		providerAggregate.failureCodes[normalizeFailureCode(dead.LastError)]++
		failedAt, err := time.Parse(time.RFC3339Nano, dead.FailedAt)
		if err != nil {
			continue
		}
		if providerAggregate.latestDeadLetterAt.IsZero() || failedAt.After(providerAggregate.latestDeadLetterAt) {
			providerAggregate.latestDeadLetterAt = failedAt
			providerAggregate.lastDeadLetterError = dead.LastError
		}
	}
	for workspaceID, workspace := range s.workspaces {
		workspaceAggregate := ensureWorkspace(workspaceID)
		for _, file := range workspace.Files {
			_ = ensureProvider(workspaceAggregate, file.Provider)
		}
		for opID, op := range workspace.Ops {
			providerAggregate := ensureProvider(workspaceAggregate, op.Provider)
			if providerAggregate == nil || op.Status != "dead_lettered" || op.LastError == nil || *op.LastError == "" {
				continue
			}
			providerAggregate.deadLetteredOps++
			providerAggregate.failureCodes[normalizeFailureCode(*op.LastError)]++
			seq := operationIDSeq(opID)
			if seq > providerAggregate.latestDeadLetteredOpSeq {
				providerAggregate.latestDeadLetteredOpSeq = seq
				providerAggregate.lastDeadLetteredOpError = *op.LastError
			}
		}
	}

	now := time.Now().UTC()
	statuses := make(map[string]SyncStatus, len(workspaceSet))
	for workspaceID := range workspaceSet {
		workspaceAggregate := workspaceAggregates[workspaceID]
		providerNames := []string{}
		if normalizedProvider != "" {
			providerNames = append(providerNames, normalizedProvider)
		} else {
			providerSet := map[string]struct{}{}
			if workspaceAggregate != nil {
				for providerName := range workspaceAggregate.providers {
					if providerName == "" {
						continue
					}
					providerSet[providerName] = struct{}{}
				}
			}
			providerNames = make([]string, 0, len(providerSet))
			for providerName := range providerSet {
				providerNames = append(providerNames, providerName)
			}
			sort.Strings(providerNames)
		}

		providerStatuses := make([]SyncProviderStatus, 0, len(providerNames))
		for _, providerName := range providerNames {
			providerStatus := SyncProviderStatus{
				Provider: providerName,
				Status:   "healthy",
			}
			var providerAggregate *syncProviderAggregate
			if workspaceAggregate != nil {
				providerAggregate = workspaceAggregate.providers[providerName]
			}
			if providerAggregate != nil {
				if providerAggregate.latestProcessedEnvelopeID != "" {
					cursor := providerAggregate.latestProcessedEnvelopeID
					providerStatus.Cursor = &cursor
				}
				if !providerAggregate.latestProcessedAt.IsZero() {
					watermark := providerAggregate.latestProcessedAt.Format(time.RFC3339Nano)
					providerStatus.WatermarkTs = &watermark
				}
				if !providerAggregate.oldestPendingAt.IsZero() {
					lagSeconds := int(now.Sub(providerAggregate.oldestPendingAt).Seconds())
					if lagSeconds < 0 {
						lagSeconds = 0
					}
					providerStatus.LagSeconds = lagSeconds
					if lagSeconds > 30 {
						providerStatus.Status = "lagging"
					}
				}
				if providerAggregate.lastDeadLetterError != "" {
					providerStatus.Status = "error"
					lastError := providerAggregate.lastDeadLetterError
					providerStatus.LastError = &lastError
				} else if providerAggregate.lastDeadLetteredOpError != "" {
					providerStatus.Status = "error"
					lastError := providerAggregate.lastDeadLetteredOpError
					providerStatus.LastError = &lastError
				}
				providerStatus.DeadLetteredEnvelopes = providerAggregate.deadLetteredEnvelopes
				providerStatus.DeadLetteredOps = providerAggregate.deadLetteredOps
				if len(providerAggregate.failureCodes) > 0 {
					providerStatus.FailureCodes = providerAggregate.failureCodes
				}
			}
			providerStatuses = append(providerStatuses, providerStatus)
		}
		statuses[workspaceID] = SyncStatus{
			WorkspaceID: workspaceID,
			Providers:   providerStatuses,
		}
	}
	return statuses
}

func (s *Store) buildSyncStatusLocked(workspaceID string, provider string) SyncStatus {
	provider = normalizeProvider(provider)

	providers := map[string]struct{}{}
	if provider != "" {
		providers[provider] = struct{}{}
	} else {
		for envelopeID, envelope := range s.envelopesByID {
			if envelopeID == "" {
				continue
			}
			if envelope.WorkspaceID != workspaceID || envelope.Provider == "" {
				continue
			}
			providers[envelope.Provider] = struct{}{}
		}
		for _, dead := range s.deadLetters {
			if dead.WorkspaceID != workspaceID || dead.Provider == "" {
				continue
			}
			providers[dead.Provider] = struct{}{}
		}
		if ws, ok := s.workspaces[workspaceID]; ok {
			for _, file := range ws.Files {
				if file.Provider != "" {
					providers[file.Provider] = struct{}{}
				}
			}
			for _, op := range ws.Ops {
				if op.Provider != "" {
					providers[op.Provider] = struct{}{}
				}
			}
		}
	}

	providerNames := make([]string, 0, len(providers))
	for name := range providers {
		providerNames = append(providerNames, name)
	}
	sort.Strings(providerNames)

	statuses := make([]SyncProviderStatus, 0, len(providerNames))
	for _, providerName := range providerNames {
		statuses = append(statuses, s.buildProviderSyncStatusLocked(workspaceID, providerName))
	}
	return SyncStatus{WorkspaceID: workspaceID, Providers: statuses}
}

func (s *Store) buildProviderSyncStatusLocked(workspaceID, provider string) SyncProviderStatus {
	status := SyncProviderStatus{
		Provider: provider,
		Status:   "healthy",
	}
	failureCodes := map[string]int{}
	now := time.Now().UTC()
	var latestProcessedAt time.Time
	var latestProcessedEnvelopeID string
	var oldestPendingAt time.Time

	for envelopeID, envelope := range s.envelopesByID {
		if envelope.WorkspaceID != workspaceID || envelope.Provider != provider {
			continue
		}
		receivedAt, err := time.Parse(time.RFC3339Nano, envelope.ReceivedAt)
		if err != nil {
			continue
		}
		if s.processedEnvs[envelopeID] {
			if latestProcessedAt.IsZero() || receivedAt.After(latestProcessedAt) {
				latestProcessedAt = receivedAt
				latestProcessedEnvelopeID = envelopeID
			}
			continue
		}
		if oldestPendingAt.IsZero() || receivedAt.Before(oldestPendingAt) {
			oldestPendingAt = receivedAt
		}
	}

	if latestProcessedEnvelopeID != "" {
		cursor := latestProcessedEnvelopeID
		status.Cursor = &cursor
	}
	if !latestProcessedAt.IsZero() {
		watermark := latestProcessedAt.Format(time.RFC3339Nano)
		status.WatermarkTs = &watermark
	}
	if !oldestPendingAt.IsZero() {
		lagSeconds := int(now.Sub(oldestPendingAt).Seconds())
		if lagSeconds < 0 {
			lagSeconds = 0
		}
		status.LagSeconds = lagSeconds
		if lagSeconds > 30 {
			status.Status = "lagging"
		}
	}

	var latestFailedAt time.Time
	var lastError string
	deadLetteredEnvelopes := 0
	for _, dead := range s.deadLetters {
		if dead.WorkspaceID != workspaceID || dead.Provider != provider {
			continue
		}
		deadLetteredEnvelopes++
		failedAt, err := time.Parse(time.RFC3339Nano, dead.FailedAt)
		if err != nil {
			continue
		}
		if latestFailedAt.IsZero() || failedAt.After(latestFailedAt) {
			latestFailedAt = failedAt
			lastError = dead.LastError
		}
		failureCodes[normalizeFailureCode(dead.LastError)]++
	}
	if lastError != "" {
		status.Status = "error"
		status.LastError = &lastError
	}
	status.DeadLetteredEnvelopes = deadLetteredEnvelopes
	if ws, ok := s.workspaces[workspaceID]; ok {
		latestDeadLetteredOpSeq := int64(-1)
		lastOpError := ""
		deadLetteredOps := 0
		for opID, op := range ws.Ops {
			if op.Provider != provider || op.Status != "dead_lettered" || op.LastError == nil || *op.LastError == "" {
				continue
			}
			deadLetteredOps++
			seq := operationIDSeq(opID)
			if seq > latestDeadLetteredOpSeq {
				latestDeadLetteredOpSeq = seq
				lastOpError = *op.LastError
			}
			failureCodes[normalizeFailureCode(*op.LastError)]++
		}
		if lastOpError != "" && status.LastError == nil {
			status.Status = "error"
			status.LastError = &lastOpError
		}
		status.DeadLetteredOps = deadLetteredOps
	}
	if len(failureCodes) > 0 {
		status.FailureCodes = failureCodes
	}

	return status
}

func (s *Store) GetIngressStatus(workspaceID string) (IngressStatus, error) {
	if workspaceID == "" {
		return IngressStatus{}, ErrInvalidInput
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	counter := s.ingressByWS[workspaceID]
	pending := 0
	pendingByProvider := map[string]int{}
	deadLetters := 0
	deadLettersByProvider := map[string]int{}
	var oldestPending time.Time
	oldestPendingByProvider := map[string]time.Time{}
	now := time.Now().UTC()
	for envelopeID, envelope := range s.envelopesByID {
		if envelope.WorkspaceID != workspaceID {
			continue
		}
		if !s.processedEnvs[envelopeID] {
			pending++
			pendingByProvider[envelope.Provider]++
			if ts, err := time.Parse(time.RFC3339Nano, envelope.ReceivedAt); err == nil {
				if oldestPending.IsZero() || ts.Before(oldestPending) {
					oldestPending = ts
				}
				if providerOldest, ok := oldestPendingByProvider[envelope.Provider]; !ok || ts.Before(providerOldest) {
					oldestPendingByProvider[envelope.Provider] = ts
				}
			}
		}
	}
	for _, dead := range s.deadLetters {
		if dead.WorkspaceID == workspaceID {
			deadLetters++
			deadLettersByProvider[dead.Provider]++
		}
	}
	utilization := 0.0
	queueDepth := 0
	queueCapacity := 0
	if s.envelopeQueue != nil {
		queueDepth = s.envelopeQueue.Depth()
		queueCapacity = s.envelopeQueue.Capacity()
	}
	if queueCapacity > 0 {
		utilization = float64(queueDepth) / float64(queueCapacity)
	}
	totalIngressAttempts := counter.AcceptedTotal + counter.DroppedTotal + counter.DedupedTotal + counter.CoalescedTotal
	dedupeRate := 0.0
	coalesceRate := 0.0
	if totalIngressAttempts > 0 {
		dedupeRate = float64(counter.DedupedTotal) / float64(totalIngressAttempts)
		coalesceRate = float64(counter.CoalescedTotal) / float64(totalIngressAttempts)
	}
	ingressByProvider := map[string]IngressProviderStatus{}
	providers := map[string]struct{}{}
	for provider := range counter.ByProvider {
		providers[provider] = struct{}{}
	}
	for provider := range pendingByProvider {
		providers[provider] = struct{}{}
	}
	for provider := range deadLettersByProvider {
		providers[provider] = struct{}{}
	}
	for provider := range providers {
		providerCounter := counter.ByProvider[provider]
		providerAttempts := providerCounter.AcceptedTotal + providerCounter.DroppedTotal + providerCounter.DedupedTotal + providerCounter.CoalescedTotal
		providerDedupeRate := 0.0
		providerCoalesceRate := 0.0
		if providerAttempts > 0 {
			providerDedupeRate = float64(providerCounter.DedupedTotal) / float64(providerAttempts)
			providerCoalesceRate = float64(providerCounter.CoalescedTotal) / float64(providerAttempts)
		}
		providerOldestPendingAgeSeconds := 0
		if providerOldestPending, ok := oldestPendingByProvider[provider]; ok {
			age := int(now.Sub(providerOldestPending).Seconds())
			if age > 0 {
				providerOldestPendingAgeSeconds = age
			}
		}
		ingressByProvider[provider] = IngressProviderStatus{
			AcceptedTotal:           providerCounter.AcceptedTotal,
			DroppedTotal:            providerCounter.DroppedTotal,
			DedupedTotal:            providerCounter.DedupedTotal,
			CoalescedTotal:          providerCounter.CoalescedTotal,
			PendingTotal:            pendingByProvider[provider],
			OldestPendingAgeSeconds: providerOldestPendingAgeSeconds,
			SuppressedTotal:         providerCounter.SuppressedTotal,
			StaleTotal:              providerCounter.StaleTotal,
			DedupeRate:              providerDedupeRate,
			CoalesceRate:            providerCoalesceRate,
		}
	}
	oldestPendingAgeSeconds := 0
	if !oldestPending.IsZero() {
		age := int(now.Sub(oldestPending).Seconds())
		if age > 0 {
			oldestPendingAgeSeconds = age
		}
	}
	return IngressStatus{
		WorkspaceID:             workspaceID,
		QueueDepth:              queueDepth,
		QueueCapacity:           queueCapacity,
		QueueUtilization:        utilization,
		PendingTotal:            pending,
		OldestPendingAgeSeconds: oldestPendingAgeSeconds,
		DeadLetterTotal:         deadLetters,
		DeadLetterByProvider:    deadLettersByProvider,
		AcceptedTotal:           counter.AcceptedTotal,
		DroppedTotal:            counter.DroppedTotal,
		DedupedTotal:            counter.DedupedTotal,
		CoalescedTotal:          counter.CoalescedTotal,
		DedupeRate:              dedupeRate,
		CoalesceRate:            coalesceRate,
		SuppressedTotal:         counter.SuppressedTotal,
		StaleTotal:              counter.StaleTotal,
		IngressByProvider:       ingressByProvider,
	}, nil
}

func (s *Store) GetIngressStatusForProvider(workspaceID, provider string) (IngressStatus, error) {
	provider = normalizeProvider(provider)
	if provider == "" {
		return s.GetIngressStatus(workspaceID)
	}
	status, err := s.GetIngressStatus(workspaceID)
	if err != nil {
		return IngressStatus{}, err
	}
	providerStatus, ok := status.IngressByProvider[provider]
	if !ok {
		providerStatus = IngressProviderStatus{}
	}
	filteredDeadLetters := map[string]int{}
	if deadCount, ok := status.DeadLetterByProvider[provider]; ok && deadCount > 0 {
		filteredDeadLetters[provider] = deadCount
	}
	status.QueueDepth = providerStatus.PendingTotal
	if status.QueueCapacity > 0 {
		status.QueueUtilization = float64(providerStatus.PendingTotal) / float64(status.QueueCapacity)
	} else {
		status.QueueUtilization = 0
	}
	status.PendingTotal = providerStatus.PendingTotal
	status.OldestPendingAgeSeconds = providerStatus.OldestPendingAgeSeconds
	status.DeadLetterTotal = filteredDeadLetters[provider]
	status.DeadLetterByProvider = filteredDeadLetters
	status.AcceptedTotal = providerStatus.AcceptedTotal
	status.DroppedTotal = providerStatus.DroppedTotal
	status.DedupedTotal = providerStatus.DedupedTotal
	status.CoalescedTotal = providerStatus.CoalescedTotal
	status.DedupeRate = providerStatus.DedupeRate
	status.CoalesceRate = providerStatus.CoalesceRate
	status.SuppressedTotal = providerStatus.SuppressedTotal
	status.StaleTotal = providerStatus.StaleTotal
	status.IngressByProvider = map[string]IngressProviderStatus{
		provider: providerStatus,
	}
	return status, nil
}

func (s *Store) ListIngressStatuses() map[string]IngressStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()

	type pendingWorkspace struct {
		total            int
		byProvider       map[string]int
		oldest           time.Time
		oldestByProvider map[string]time.Time
	}
	type deadWorkspace struct {
		total      int
		byProvider map[string]int
	}

	workspaceSet := make(map[string]struct{}, len(s.workspaces)+len(s.ingressByWS))
	for workspaceID := range s.workspaces {
		workspaceSet[workspaceID] = struct{}{}
	}
	for workspaceID := range s.ingressByWS {
		workspaceSet[workspaceID] = struct{}{}
	}

	pendingByWorkspace := map[string]*pendingWorkspace{}
	for envelopeID, envelope := range s.envelopesByID {
		workspaceID := envelope.WorkspaceID
		if workspaceID == "" {
			continue
		}
		workspaceSet[workspaceID] = struct{}{}
		if s.processedEnvs[envelopeID] {
			continue
		}
		pending := pendingByWorkspace[workspaceID]
		if pending == nil {
			pending = &pendingWorkspace{
				byProvider:       map[string]int{},
				oldestByProvider: map[string]time.Time{},
			}
			pendingByWorkspace[workspaceID] = pending
		}
		pending.total++
		pending.byProvider[envelope.Provider]++
		if ts, err := time.Parse(time.RFC3339Nano, envelope.ReceivedAt); err == nil {
			if pending.oldest.IsZero() || ts.Before(pending.oldest) {
				pending.oldest = ts
			}
			if providerOldest, ok := pending.oldestByProvider[envelope.Provider]; !ok || ts.Before(providerOldest) {
				pending.oldestByProvider[envelope.Provider] = ts
			}
		}
	}

	deadByWorkspace := map[string]*deadWorkspace{}
	for _, dead := range s.deadLetters {
		workspaceID := dead.WorkspaceID
		if workspaceID == "" {
			continue
		}
		workspaceSet[workspaceID] = struct{}{}
		entry := deadByWorkspace[workspaceID]
		if entry == nil {
			entry = &deadWorkspace{byProvider: map[string]int{}}
			deadByWorkspace[workspaceID] = entry
		}
		entry.total++
		entry.byProvider[dead.Provider]++
	}

	queueDepth := 0
	queueCapacity := 0
	if s.envelopeQueue != nil {
		queueDepth = s.envelopeQueue.Depth()
		queueCapacity = s.envelopeQueue.Capacity()
	}
	utilization := 0.0
	if queueCapacity > 0 {
		utilization = float64(queueDepth) / float64(queueCapacity)
	}

	now := time.Now().UTC()
	statuses := make(map[string]IngressStatus, len(workspaceSet))
	for workspaceID := range workspaceSet {
		counter := s.ingressByWS[workspaceID]
		pending := pendingByWorkspace[workspaceID]
		dead := deadByWorkspace[workspaceID]

		pendingTotal := 0
		oldestPendingAgeSeconds := 0
		pendingByProvider := map[string]int{}
		oldestPendingByProvider := map[string]time.Time{}
		if pending != nil {
			pendingTotal = pending.total
			pendingByProvider = pending.byProvider
			oldestPendingByProvider = pending.oldestByProvider
			if !pending.oldest.IsZero() {
				if age := int(now.Sub(pending.oldest).Seconds()); age > 0 {
					oldestPendingAgeSeconds = age
				}
			}
		}

		deadLetterTotal := 0
		deadLetterByProvider := map[string]int{}
		if dead != nil {
			deadLetterTotal = dead.total
			deadLetterByProvider = dead.byProvider
		}

		totalIngressAttempts := counter.AcceptedTotal + counter.DroppedTotal + counter.DedupedTotal + counter.CoalescedTotal
		dedupeRate := 0.0
		coalesceRate := 0.0
		if totalIngressAttempts > 0 {
			dedupeRate = float64(counter.DedupedTotal) / float64(totalIngressAttempts)
			coalesceRate = float64(counter.CoalescedTotal) / float64(totalIngressAttempts)
		}

		providers := map[string]struct{}{}
		for provider := range counter.ByProvider {
			providers[provider] = struct{}{}
		}
		for provider := range pendingByProvider {
			providers[provider] = struct{}{}
		}
		for provider := range deadLetterByProvider {
			providers[provider] = struct{}{}
		}

		ingressByProvider := map[string]IngressProviderStatus{}
		for provider := range providers {
			providerCounter := counter.ByProvider[provider]
			providerAttempts := providerCounter.AcceptedTotal + providerCounter.DroppedTotal + providerCounter.DedupedTotal + providerCounter.CoalescedTotal
			providerDedupeRate := 0.0
			providerCoalesceRate := 0.0
			if providerAttempts > 0 {
				providerDedupeRate = float64(providerCounter.DedupedTotal) / float64(providerAttempts)
				providerCoalesceRate = float64(providerCounter.CoalescedTotal) / float64(providerAttempts)
			}
			providerOldestPendingAgeSeconds := 0
			if providerOldestPending, ok := oldestPendingByProvider[provider]; ok {
				if age := int(now.Sub(providerOldestPending).Seconds()); age > 0 {
					providerOldestPendingAgeSeconds = age
				}
			}
			ingressByProvider[provider] = IngressProviderStatus{
				AcceptedTotal:           providerCounter.AcceptedTotal,
				DroppedTotal:            providerCounter.DroppedTotal,
				DedupedTotal:            providerCounter.DedupedTotal,
				CoalescedTotal:          providerCounter.CoalescedTotal,
				PendingTotal:            pendingByProvider[provider],
				OldestPendingAgeSeconds: providerOldestPendingAgeSeconds,
				SuppressedTotal:         providerCounter.SuppressedTotal,
				StaleTotal:              providerCounter.StaleTotal,
				DedupeRate:              providerDedupeRate,
				CoalesceRate:            providerCoalesceRate,
			}
		}

		statuses[workspaceID] = IngressStatus{
			WorkspaceID:             workspaceID,
			QueueDepth:              queueDepth,
			QueueCapacity:           queueCapacity,
			QueueUtilization:        utilization,
			PendingTotal:            pendingTotal,
			OldestPendingAgeSeconds: oldestPendingAgeSeconds,
			DeadLetterTotal:         deadLetterTotal,
			DeadLetterByProvider:    deadLetterByProvider,
			AcceptedTotal:           counter.AcceptedTotal,
			DroppedTotal:            counter.DroppedTotal,
			DedupedTotal:            counter.DedupedTotal,
			CoalescedTotal:          counter.CoalescedTotal,
			DedupeRate:              dedupeRate,
			CoalesceRate:            coalesceRate,
			SuppressedTotal:         counter.SuppressedTotal,
			StaleTotal:              counter.StaleTotal,
			IngressByProvider:       ingressByProvider,
		}
	}
	return statuses
}

func (s *Store) ListDeadLetters(workspaceID, provider, cursor string, limit int) (DeadLetterFeed, error) {
	if workspaceID == "" {
		return DeadLetterFeed{}, ErrInvalidInput
	}
	provider = normalizeProvider(provider)
	if limit <= 0 {
		limit = 100
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	items := make([]EnvelopeDeadLetter, 0, len(s.deadLetters))
	for _, dead := range s.deadLetters {
		if dead.WorkspaceID != workspaceID {
			continue
		}
		if provider != "" && dead.Provider != provider {
			continue
		}
		items = append(items, dead)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].FailedAt == items[j].FailedAt {
			return items[i].EnvelopeID < items[j].EnvelopeID
		}
		return items[i].FailedAt > items[j].FailedAt
	})

	start := 0
	if cursor != "" {
		found := false
		for i := range items {
			if items[i].EnvelopeID == cursor {
				start = i + 1
				found = true
				break
			}
		}
		if !found {
			return DeadLetterFeed{}, ErrInvalidInput
		}
	}
	if start >= len(items) {
		return DeadLetterFeed{Items: []EnvelopeDeadLetter{}, NextCursor: nil}, nil
	}
	end := start + limit
	if end > len(items) {
		end = len(items)
	}
	slice := append([]EnvelopeDeadLetter(nil), items[start:end]...)
	var next *string
	if end < len(items) {
		cursorValue := items[end-1].EnvelopeID
		next = &cursorValue
	}
	return DeadLetterFeed{Items: slice, NextCursor: next}, nil
}

func (s *Store) GetDeadLetter(workspaceID, envelopeID string) (EnvelopeDeadLetter, error) {
	if workspaceID == "" || envelopeID == "" {
		return EnvelopeDeadLetter{}, ErrInvalidInput
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	item, ok := s.deadLetters[envelopeID]
	if !ok || item.WorkspaceID != workspaceID {
		return EnvelopeDeadLetter{}, ErrNotFound
	}
	return item, nil
}

func (s *Store) AcknowledgeDeadLetter(workspaceID, envelopeID, correlationID string) (AckResponse, error) {
	if workspaceID == "" || envelopeID == "" {
		return AckResponse{}, ErrInvalidInput
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	item, ok := s.deadLetters[envelopeID]
	if !ok || item.WorkspaceID != workspaceID {
		return AckResponse{}, ErrNotFound
	}
	delete(s.deadLetters, envelopeID)
	_ = s.saveLocked()
	return AckResponse{
		Status:        "acknowledged",
		ID:            envelopeID,
		CorrelationID: correlationID,
	}, nil
}

// GetPendingWritebacks returns all pending writeback items for a workspace
func (s *Store) GetPendingWritebacks(workspaceID string) []map[string]any {
	if s.writebackQueue == nil {
		return []map[string]any{}
	}

	// Try to snapshot writebacks if the queue supports it
	snapshotter, ok := s.writebackQueue.(writebackQueueSnapshotter)
	if !ok {
		return []map[string]any{}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[workspaceID]
	if !ok {
		return []map[string]any{}
	}

	items := snapshotter.SnapshotWritebacks()
	result := make([]map[string]any, 0)
	for _, item := range items {
		if item.WorkspaceID != workspaceID {
			continue
		}
		op, ok := ws.Ops[item.OpID]
		if !ok {
			continue
		}
		// External consumers should only see work that still needs processing.
		if op.Status != "pending" && op.Status != "running" {
			continue
		}
		itemOut := map[string]any{
			"id":            item.OpID,
			"workspaceId":   item.WorkspaceID,
			"path":          item.Path,
			"revision":      item.Revision,
			"correlationId": item.CorrelationID,
		}
		if item.ContentIdentity != nil {
			itemOut["contentIdentity"] = item.ContentIdentity
		} else if op.ContentIdentity != nil {
			itemOut["contentIdentity"] = op.ContentIdentity
		}
		result = append(result, itemOut)
	}
	return result
}

// AcknowledgeWriteback acknowledges a writeback item as processed. On a
// successful ack carrying an ExternalID it also reconciles the agent-authored
// draft file per the draftFile() rename contract (issue #242); that mutation
// is classification-exempt and can never enqueue a new writeback. Any
// provider-echoed fields the consumer reports (ack.ExternalID and
// ack.ProviderResult, e.g. a Slack message ts/channel) are surfaced on the
// operation's providerResult.
func (s *Store) AcknowledgeWriteback(workspaceID, itemID string, ack WritebackAck, correlationID string) (map[string]any, error) {
	if workspaceID == "" || itemID == "" {
		return nil, ErrInvalidInput
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Find the operation with the matching ID
	ws, ok := s.workspaces[workspaceID]
	if !ok {
		return nil, ErrNotFound
	}

	op, ok := ws.Ops[itemID]
	if !ok {
		return nil, ErrNotFound
	}
	response := map[string]any{
		"status":        "acknowledged",
		"id":            itemID,
		"correlationId": correlationID,
		"success":       ack.Success,
	}
	if op.Status == "succeeded" {
		// The first provider-confirmed receipt is immutable terminal evidence.
		// A replay may repair storage, but cannot change the provider receipt.
		response["replayed"] = true
		response["success"] = true
		if op.BookkeepingError != nil {
			op.BookkeepingError = nil
			ws.Ops[itemID] = op
			if err := s.saveLocked(); err != nil {
				message := err.Error()
				op.BookkeepingError = &message
				ws.Ops[itemID] = op
				response["bookkeepingError"] = message
			}
		}
		return response, nil
	}

	// Update operation status based on acknowledgment
	nowTS := nowRFC3339NanoUTC()
	if ack.Success {
		op.Status = "succeeded"
		op.LastError = nil
		op.BookkeepingError = nil
		op.CompletedAt = &nowTS
		// Merge the receipt into prior terminal evidence. A provider-native Slack
		// ts is accepted as the external id, but the receipt remains operation
		// output and is never routed through write classification.
		op.ProviderResult = mergeProviderResult(op.Revision, op.ProviderResult, ack.ProviderResult)
		externalID := providerReceiptExternalID(op.Provider, ack.ExternalID, op.ProviderResult)
		if externalID != "" {
			op.ProviderResult["externalId"] = externalID
		}
		delete(ws.RequestedWrites, itemID)
	} else {
		op.Status = "dead_lettered"
		if ack.Error != "" {
			errMsg := ack.Error
			op.LastError = &errMsg
		}
		op.CompletedAt = &nowTS
	}
	op.NextAttemptAt = nil
	op.UpdatedAt = nowTS

	ws.Ops[itemID] = op

	if ack.Success {
		receiptAck := ack
		receiptAck.ExternalID = providerReceiptExternalID(op.Provider, ack.ExternalID, op.ProviderResult)
		if strings.TrimSpace(receiptAck.CanonicalPath) == "" {
			receiptAck.CanonicalPath = providerReceiptCanonicalPath(op.ProviderResult)
		}
		if receiptAck.ExternalID != "" {
			disposition := s.reconcileAckedDraftLocked(workspaceID, ws, op, receiptAck, correlationID)
			draft := map[string]any{"action": disposition.Action}
			if disposition.From != "" {
				draft["from"] = disposition.From
			}
			if disposition.To != "" {
				draft["to"] = disposition.To
			}
			response["draft"] = draft
		}
	}
	if saveErr := s.saveLocked(); saveErr != nil && ack.Success {
		// The provider outcome is already known. Retain succeeded and report the
		// persistence/reconciliation problem separately so callers cannot mistake
		// it for a failed delivery and retry the provider action.
		bookkeepingError := saveErr.Error()
		op.BookkeepingError = &bookkeepingError
		ws.Ops[itemID] = op
		response["bookkeepingError"] = bookkeepingError
		// Best-effort repair persists the terminal outcome and its separate
		// bookkeeping diagnostic without ever re-entering provider dispatch.
		_ = s.saveLocked()
	}

	return response, nil
}

func (s *Store) TriggerSyncRefresh(workspaceID, provider, reason, correlationID string) (QueuedResponse, error) {
	if workspaceID == "" || provider == "" {
		return QueuedResponse{}, ErrInvalidInput
	}
	provider = normalizeProvider(provider)
	// Allow any provider to trigger refresh; no adapter requirement (provider-agnostic)
	jobID := fmt.Sprintf("sync_%d", time.Now().UnixNano())
	return QueuedResponse{
		Status:        "queued",
		ID:            jobID,
		CorrelationID: correlationID,
	}, nil
}

func (s *Store) GetBackendStatus() BackendStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stateBackendType := "none"
	if s.stateBackend != nil {
		stateBackendType = fmt.Sprintf("%T", s.stateBackend)
	}
	envelopeQueueType := "none"
	envelopeQueueDepth := 0
	envelopeQueueCap := 0
	if s.envelopeQueue != nil {
		envelopeQueueType = fmt.Sprintf("%T", s.envelopeQueue)
		envelopeQueueDepth = s.envelopeQueue.Depth()
		envelopeQueueCap = s.envelopeQueue.Capacity()
	}
	writebackQueueType := "none"
	writebackQueueDepth := 0
	writebackQueueCap := 0
	if s.writebackQueue != nil {
		writebackQueueType = fmt.Sprintf("%T", s.writebackQueue)
		writebackQueueDepth = s.writebackQueue.Depth()
		writebackQueueCap = s.writebackQueue.Capacity()
	}
	return BackendStatus{
		BackendProfile:      s.backendProfile,
		StateBackend:        stateBackendType,
		EnvelopeQueue:       envelopeQueueType,
		EnvelopeQueueDepth:  envelopeQueueDepth,
		EnvelopeQueueCap:    envelopeQueueCap,
		WritebackQueue:      writebackQueueType,
		WritebackQueueDepth: writebackQueueDepth,
		WritebackQueueCap:   writebackQueueCap,
	}
}

func (s *Store) IngestEnvelope(req WebhookEnvelopeRequest) (QueuedResponse, error) {
	req.WorkspaceID = strings.TrimSpace(req.WorkspaceID)
	req.Provider = normalizeProvider(req.Provider)
	req.DeliveryID = strings.TrimSpace(req.DeliveryID)
	if req.WorkspaceID == "" || req.Provider == "" {
		return QueuedResponse{}, ErrInvalidInput
	}
	// DeliveryID is optional; generate one if not provided (for deduplication)
	if req.DeliveryID == "" {
		req.DeliveryID = fmt.Sprintf("dlv_%d", time.Now().UnixNano())
	}
	if req.ReceivedAt == "" {
		req.ReceivedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	envelopeID := req.EnvelopeID
	if envelopeID == "" {
		envelopeID = fmt.Sprintf("env_%d", time.Now().UnixNano())
		req.EnvelopeID = envelopeID
	}

	s.mu.Lock()
	key := deliveryKey(req.WorkspaceID, req.Provider, req.DeliveryID)
	if existingID, exists := s.deliveryIndex[key]; exists {
		s.adjustIngressCountsLocked(req.WorkspaceID, req.Provider, 0, 0, 1, 0, 0, 0)
		_ = s.saveLocked()
		s.mu.Unlock()
		return QueuedResponse{Status: "queued", ID: existingID, CorrelationID: req.CorrelationID}, nil
	}
	coalesceKey := coalesceObjectKey(req)
	if coalesceKey != "" {
		if existingID, exists := s.coalesceIndex[coalesceKey]; exists {
			if !s.processedEnvs[existingID] && !s.processingEnvs[existingID] {
				if existingReq, ok := s.envelopesByID[existingID]; ok && withinCoalesceWindow(existingReq.ReceivedAt, req.ReceivedAt, s.coalesceWindow) {
					existingReq.Headers = req.Headers
					existingReq.Payload = req.Payload
					existingReq.ReceivedAt = req.ReceivedAt
					if req.CorrelationID != "" {
						existingReq.CorrelationID = req.CorrelationID
					}
					s.envelopesByID[existingID] = existingReq
					s.deliveryIndex[key] = existingID
					s.adjustIngressCountsLocked(req.WorkspaceID, req.Provider, 0, 0, 0, 1, 0, 0)
					_ = s.saveLocked()
					s.mu.Unlock()
					return QueuedResponse{Status: "queued", ID: existingID, CorrelationID: req.CorrelationID}, nil
				}
			} else {
				delete(s.coalesceIndex, coalesceKey)
			}
		}
	}
	s.envelopesByID[envelopeID] = req
	s.deliveryIndex[key] = envelopeID
	if coalesceKey != "" {
		s.coalesceIndex[coalesceKey] = envelopeID
	}
	s.processedEnvs[envelopeID] = false
	s.adjustIngressCountsLocked(req.WorkspaceID, req.Provider, 1, 0, 0, 0, 0, 0)
	_ = s.saveLocked()
	s.mu.Unlock()

	if !s.tryEnqueueEnvelope(envelopeID) {
		s.mu.Lock()
		delete(s.envelopesByID, envelopeID)
		delete(s.deliveryIndex, key)
		if coalesceKey != "" {
			if currentID, ok := s.coalesceIndex[coalesceKey]; ok && currentID == envelopeID {
				delete(s.coalesceIndex, coalesceKey)
			}
		}
		delete(s.processedEnvs, envelopeID)
		delete(s.envelopeAttempts, envelopeID)
		delete(s.envelopeNextAttempt, envelopeID)
		s.adjustIngressCountsLocked(req.WorkspaceID, req.Provider, -1, 1, 0, 0, 0, 0)
		_ = s.saveLocked()
		s.mu.Unlock()
		return QueuedResponse{}, ErrQueueFull
	}

	return QueuedResponse{Status: "queued", ID: envelopeID, CorrelationID: req.CorrelationID}, nil
}

func (s *Store) ReplayEnvelope(envelopeID, correlationID string) (QueuedResponse, error) {
	s.mu.Lock()
	req, ok := s.envelopesByID[envelopeID]
	if !ok {
		s.mu.Unlock()
		return QueuedResponse{}, ErrNotFound
	}
	s.processedEnvs[envelopeID] = false
	delete(s.envelopeAttempts, envelopeID)
	delete(s.envelopeNextAttempt, envelopeID)
	delete(s.deadLetters, envelopeID)
	if req.CorrelationID == "" {
		req.CorrelationID = correlationID
		s.envelopesByID[envelopeID] = req
	}
	if key := coalesceObjectKey(req); key != "" {
		s.coalesceIndex[key] = envelopeID
	}
	_ = s.saveLocked()
	s.mu.Unlock()
	s.enqueueEnvelope(envelopeID)
	return QueuedResponse{Status: "queued", ID: envelopeID, CorrelationID: correlationID}, nil
}

func (s *Store) ReplayEnvelopeForWorkspace(workspaceID, envelopeID, correlationID string) (QueuedResponse, error) {
	s.mu.RLock()
	req, ok := s.envelopesByID[envelopeID]
	_, deadLettered := s.deadLetters[envelopeID]
	s.mu.RUnlock()
	if !ok {
		return QueuedResponse{}, ErrNotFound
	}
	if !deadLettered {
		return QueuedResponse{}, ErrNotFound
	}
	if req.WorkspaceID != workspaceID {
		return QueuedResponse{}, ErrNotFound
	}
	return s.ReplayEnvelope(envelopeID, correlationID)
}

func (s *Store) ReplayOperation(workspaceID, opID, correlationID string) (QueuedResponse, error) {
	s.mu.Lock()
	ws, ok := s.workspaces[workspaceID]
	if !ok {
		s.mu.Unlock()
		return QueuedResponse{}, ErrNotFound
	}
	op, ok := ws.Ops[opID]
	if !ok {
		s.mu.Unlock()
		return QueuedResponse{}, ErrNotFound
	}
	if op.Status != "dead_lettered" {
		s.mu.Unlock()
		return QueuedResponse{}, ErrInvalidState
	}
	op.Status = "pending"
	op.AttemptCount = 0
	op.LastError = nil
	op.CorrelationID = correlationID
	op.NextAttemptAt = nil
	op.CompletedAt = nil
	op.UpdatedAt = nowRFC3339NanoUTC()
	ws.Ops[opID] = op
	_ = s.saveLocked()
	s.mu.Unlock()

	s.enqueueWriteback(writebackTask{
		WorkspaceID:   workspaceID,
		OpID:          opID,
		Path:          op.Path,
		Revision:      op.Revision,
		CorrelationID: correlationID,
	})
	return QueuedResponse{Status: "queued", ID: opID, CorrelationID: correlationID}, nil
}

func (s *Store) ReplayOperationAny(opID, correlationID string) (QueuedResponse, error) {
	s.mu.RLock()
	var workspaceID string
	for wsID, ws := range s.workspaces {
		if _, ok := ws.Ops[opID]; ok {
			workspaceID = wsID
			break
		}
	}
	s.mu.RUnlock()
	if workspaceID == "" {
		return QueuedResponse{}, ErrNotFound
	}
	return s.ReplayOperation(workspaceID, opID, correlationID)
}

func (s *Store) ensureWorkspaceLocked(workspaceID string) *workspaceState {
	ws, ok := s.workspaces[workspaceID]
	if ok {
		if ws.RequestedWrites == nil {
			ws.RequestedWrites = map[string]requestedWrite{}
		}
		if ws.ProviderIndex == nil {
			ws.ProviderIndex = map[string]string{}
		}
		if ws.ProviderWatermarks == nil {
			ws.ProviderWatermarks = map[string]string{}
		}
		if ws.ACLPermissionsByEvent == nil {
			ws.ACLPermissionsByEvent = map[string][]string{}
		}
		return ws
	}
	ws = &workspaceState{
		Revision:              "0",
		Files:                 map[string]File{},
		Events:                []Event{},
		Ops:                   map[string]OperationStatus{},
		ACLPermissionsByEvent: map[string][]string{},
		RequestedWrites:       map[string]requestedWrite{},
		ProviderIndex:         map[string]string{},
		ProviderWatermarks:    map[string]string{},
	}
	s.workspaces[workspaceID] = ws
	return ws
}

func (s *Store) nextRevisionLocked() string {
	s.revCounter++
	return fmt.Sprintf("rev_%d", s.revCounter)
}

func (s *Store) nextOperationIDLocked() string {
	s.opCounter++
	return fmt.Sprintf("op_%d", s.opCounter)
}

func (s *Store) nextEventIDLocked() string {
	s.eventCounter++
	return fmt.Sprintf("evt_%d", s.eventCounter)
}

func nowRFC3339NanoUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// maxRevisionProvenancePerPath bounds how many past (revision -> hash)
// entries are retained per path — a ring buffer, not full history. Only
// needs to cover the realistic staleness window a merge caller might cite;
// older entries age out and a merge against them safely reports
// merge_base_unavailable (fail-closed, not an error).
const maxRevisionProvenancePerPath = 20

type revisionProvenanceEntry struct {
	Revision string
	Hash     string
	Deleted  bool
}

func revisionProvenanceKey(workspaceID, path string) string {
	return workspaceID + "\x00" + normalizePath(path)
}

func (s *Store) recordRevisionProvenanceLocked(workspaceID, path, revision, hash string) {
	key := revisionProvenanceKey(workspaceID, path)
	entries := s.revisionProvenance[key]
	entries = append(entries, revisionProvenanceEntry{
		Revision: revision,
		Hash:     hash,
		Deleted:  hash == "",
	})
	if len(entries) > maxRevisionProvenancePerPath {
		entries = entries[len(entries)-maxRevisionProvenancePerPath:]
	}
	s.revisionProvenance[key] = entries
}

// lookupRevisionProvenanceLocked returns the recorded content hash for
// (workspaceID, path, revision), and whether it was found at all. A miss
// means the revision is too old (evicted), was never recorded (pre-Phase-3
// data, or a restart since — the ledger is in-memory only), or never
// existed — callers must treat a miss as "cannot verify," not "matches."
func (s *Store) lookupRevisionProvenanceLocked(workspaceID, path, revision string) (revisionProvenanceEntry, bool) {
	key := revisionProvenanceKey(workspaceID, path)
	for _, entry := range s.revisionProvenance[key] {
		if entry.Revision == revision {
			return entry, true
		}
	}
	return revisionProvenanceEntry{}, false
}

func (s *Store) recordWriteLocked(ws *workspaceState, path, revision, eventType, provider, correlationID string) (WriteResult, writebackTask) {
	return s.recordWriteWithContentIdentityLocked(ws, path, revision, eventType, provider, correlationID, nil)
}

func (s *Store) recordWriteWithContentIdentityLocked(ws *workspaceState, path, revision, eventType, provider, correlationID string, contentIdentity *ContentIdentity) (WriteResult, writebackTask) {
	return s.recordWriteWithContentIdentityAndACLPermissionsLocked(ws, path, revision, eventType, provider, correlationID, contentIdentity, nil, false)
}

func (s *Store) recordWriteWithACLPermissionsLocked(ws *workspaceState, path, revision, eventType, provider, correlationID string, aclPermissions []string) (WriteResult, writebackTask) {
	return s.recordWriteWithContentIdentityAndACLPermissionsLocked(ws, path, revision, eventType, provider, correlationID, nil, aclPermissions, true)
}

func (s *Store) recordWriteWithContentIdentityAndACLPermissionsLocked(ws *workspaceState, path, revision, eventType, provider, correlationID string, contentIdentity *ContentIdentity, aclPermissions []string, snapshotACL bool) (WriteResult, writebackTask) {
	if provider == "" {
	}
	workspaceID := s.workspaceIDForStateLocked(ws)
	opID := s.nextOperationIDLocked()
	nowTS := nowRFC3339NanoUTC()
	op := OperationStatus{
		OpID:            opID,
		Path:            path,
		Revision:        revision,
		Action:          string(writebackActionFromEventType(eventType)),
		Provider:        provider,
		Status:          "pending",
		AttemptCount:    0,
		ContentIdentity: cloneContentIdentity(contentIdentity),
		CorrelationID:   correlationID,
		CreatedAt:       nowTS,
		UpdatedAt:       nowTS,
	}
	ws.Ops[opID] = op
	if op.Action == string(WritebackActionFileUpsert) {
		if file, exists := ws.Files[path]; exists {
			if ws.RequestedWrites == nil {
				ws.RequestedWrites = map[string]requestedWrite{}
			}
			requestProvider := file.Provider
			if requestProvider == "" {
				requestProvider = provider
			}
			ws.RequestedWrites[opID] = requestedWrite{
				Type:             WritebackActionFileUpsert,
				Provider:         requestProvider,
				ProviderObjectID: file.ProviderObjectID,
				ContentType:      file.ContentType,
				Content:          providerWritableContent(requestProvider, file.Content),
			}
		}
	}

	contentHash := ""
	if eventType != "file.deleted" {
		contentHash = storedContentHashForFile(ws.Files[path])
	}
	s.recordRevisionProvenanceLocked(workspaceID, path, revision, contentHash)
	event := Event{
		EventID:       s.nextEventIDLocked(),
		Type:          eventType,
		Path:          path,
		Revision:      revision,
		ContentHash:   contentHash,
		Origin:        "agent_write",
		Provider:      provider,
		CorrelationID: correlationID,
		Timestamp:     nowTS,
	}
	if file, ok := ws.Files[path]; ok && eventType != "file.deleted" {
		event.TypeMetadata = &FileTypeMetadata{Type: file.Type, Target: file.Target, Mode: file.Mode}
	}
	if strings.HasPrefix(eventType, "file.") {
		if !snapshotACL {
			aclPermissions = resolvePermissionsFromFiles(ws.Files, path, eventType != "file.deleted")
		}
		// Always non-nil (snapshotACLPermissions), even when aclPermissions is
		// nil/empty: a nil Event.ACLPermissions must mean "never evaluated",
		// not "evaluated, no rules applied" — see snapshotACLPermissions.
		event.ACLPermissions = snapshotACLPermissions(aclPermissions)
	}
	s.appendWorkspaceEventLocked(workspaceID, ws, event)

	result := WriteResult{OpID: opID, Status: "queued", TargetRevision: revision}
	result.Writeback.Provider = provider
	result.Writeback.State = "pending"

	task := writebackTask{WorkspaceID: workspaceID, OpID: opID, Path: path, Revision: revision, ContentIdentity: cloneContentIdentity(contentIdentity), CorrelationID: correlationID}
	return result, task
}

func (s *Store) enqueueWriteback(task writebackTask) {
	if task.OpID == "" || s.writebackQueue == nil {
		return
	}
	select {
	case <-s.closed:
		return
	default:
	}
	s.queueMu.Lock()
	if _, exists := s.queuedWritebacks[task.OpID]; exists {
		s.queueMu.Unlock()
		return
	}
	s.queuedWritebacks[task.OpID] = struct{}{}
	s.queueMu.Unlock()
	if s.writebackQueue.TryEnqueue(task) {
		return
	}
	go func() {
		if !s.writebackQueue.Enqueue(s.queueCtx, task) {
			s.queueMu.Lock()
			delete(s.queuedWritebacks, task.OpID)
			s.queueMu.Unlock()
		}
	}()
}

// mergeProviderResult builds the ProviderResult map stored on a succeeded
// operation. It overlays any fields the provider echoed back (e.g. a Slack
// message `ts`), letting agents recover server-assigned ids from
// GET /ops/{opId} without a second request, then stamps the server-owned
// providerRevision last so a provider- or caller-supplied value can never
// overwrite it (keeping providerRevision a stable, server-authoritative field).
func mergeProviderResult(revision string, providerResults ...map[string]any) map[string]any {
	result := make(map[string]any)
	for _, providerResult := range providerResults {
		for k, v := range providerResult {
			result[k] = v
		}
	}
	result["providerRevision"] = revision
	return result
}

func (s *Store) writebackWorker() {
	for {
		task, ok := s.writebackQueue.Dequeue(s.queueCtx)
		if !ok {
			return
		}
		s.markWritebackDequeued(task)
		if !s.usesBuiltinNoopWriteback() {
			s.processWriteback(task)
			continue
		}

		// The built-in provider writer is an immediate no-op used when
		// Relayfile is the authoritative collaboration store. Drain its burst
		// before persisting completion metadata: otherwise an eleven-file save
		// rewrites the entire durable workspace once for the bulk mutation and
		// eleven more times for identical no-op receipts.
		batch := []writebackTask{task}
		for len(batch) < 256 {
			drainCtx, cancel := context.WithTimeout(s.queueCtx, 10*time.Millisecond)
			next, nextOK := s.writebackQueue.Dequeue(drainCtx)
			cancel()
			if !nextOK {
				break
			}
			s.markWritebackDequeued(next)
			batch = append(batch, next)
		}
		mutated := false
		for _, queued := range batch {
			mutated = s.processWritebackMutation(queued) || mutated
		}
		if mutated {
			s.mu.Lock()
			_ = s.saveLocked()
			s.mu.Unlock()
		}
	}
}

func (s *Store) markWritebackDequeued(task writebackTask) {
	s.queueMu.Lock()
	delete(s.queuedWritebacks, task.OpID)
	s.queueMu.Unlock()
}

func (s *Store) usesBuiltinNoopWriteback() bool {
	return !s.providerWriteConfigured && s.providerWriteAction == nil && len(s.adapters) == 0
}

func (s *Store) tryEnqueueEnvelope(envelopeID string) bool {
	if envelopeID == "" || s.envelopeQueue == nil {
		return false
	}
	select {
	case <-s.closed:
		return false
	default:
	}
	s.queueMu.Lock()
	if _, exists := s.queuedEnvelopes[envelopeID]; exists {
		s.queueMu.Unlock()
		return true
	}
	s.queuedEnvelopes[envelopeID] = struct{}{}
	s.queueMu.Unlock()
	if s.envelopeQueue.TryEnqueue(envelopeID) {
		return true
	}
	s.queueMu.Lock()
	delete(s.queuedEnvelopes, envelopeID)
	s.queueMu.Unlock()
	return false
}

func (s *Store) enqueueEnvelope(envelopeID string) {
	if envelopeID == "" || s.envelopeQueue == nil {
		return
	}
	select {
	case <-s.closed:
		return
	default:
	}
	s.queueMu.Lock()
	if _, exists := s.queuedEnvelopes[envelopeID]; exists {
		s.queueMu.Unlock()
		return
	}
	s.queuedEnvelopes[envelopeID] = struct{}{}
	s.queueMu.Unlock()
	if s.envelopeQueue.TryEnqueue(envelopeID) {
		return
	}
	go func() {
		if !s.envelopeQueue.Enqueue(s.queueCtx, envelopeID) {
			s.queueMu.Lock()
			delete(s.queuedEnvelopes, envelopeID)
			s.queueMu.Unlock()
		}
	}()
}

func (s *Store) envelopeWorker() {
	for {
		envelopeID, ok := s.envelopeQueue.Dequeue(s.queueCtx)
		if !ok {
			return
		}
		s.queueMu.Lock()
		delete(s.queuedEnvelopes, envelopeID)
		s.queueMu.Unlock()
		release := s.acquireProviderSlot(envelopeID)
		s.processEnvelope(envelopeID)
		release()
	}
}

func (s *Store) acquireProviderSlot(envelopeID string) func() {
	if s.providerMaxConcurrency <= 0 {
		return func() {}
	}
	s.mu.RLock()
	req, ok := s.envelopesByID[envelopeID]
	s.mu.RUnlock()
	if !ok {
		return func() {}
	}
	provider := normalizeProvider(req.Provider)
	if provider == "" {
		return func() {}
	}
	workspace := strings.TrimSpace(req.WorkspaceID)
	if workspace == "" {
		return func() {}
	}
	key := workspace + "|" + provider

	s.providerSemMu.Lock()
	sem, exists := s.providerSemaphores[key]
	if !exists {
		sem = make(chan struct{}, s.providerMaxConcurrency)
		s.providerSemaphores[key] = sem
	}
	s.providerSemMu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() {
			select {
			case <-sem:
			default:
			}
		}
	case <-s.closed:
		return func() {}
	}
}

func (s *Store) scheduleEnvelopeRetry(envelopeID string, delay time.Duration) {
	if envelopeID == "" {
		return
	}
	if delay <= 0 {
		delay = s.envelopeRetryDelay
	}
	time.AfterFunc(delay, func() {
		select {
		case <-s.closed:
			return
		default:
			s.enqueueEnvelope(envelopeID)
		}
	})
}

func (s *Store) processEnvelope(envelopeID string) {
	s.mu.Lock()
	req, ok := s.envelopesByID[envelopeID]
	if !ok {
		s.mu.Unlock()
		return
	}
	if s.processedEnvs[envelopeID] || s.processingEnvs[envelopeID] {
		s.mu.Unlock()
		return
	}
	s.processingEnvs[envelopeID] = true
	ws := s.ensureWorkspaceLocked(req.WorkspaceID)

	adapter, ok := s.adapters[req.Provider]
	// If no provider-specific adapter found, we'll use generic pass-through later
	// This allows any provider to submit webhooks
	if s.shouldSuppressEnvelopeLocked(req, time.Now().UTC()) {
		s.appendWorkspaceEventLocked(req.WorkspaceID, ws, Event{
			EventID:       s.nextEventIDLocked(),
			Type:          "sync.suppressed",
			Path:          "/",
			Revision:      "",
			Origin:        "provider_sync",
			Provider:      req.Provider,
			CorrelationID: req.CorrelationID,
			Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
		})
		s.adjustIngressCountsLocked(req.WorkspaceID, req.Provider, 0, 0, 0, 0, 1, 0)
		s.processedEnvs[envelopeID] = true
		s.clearCoalesceIndexLocked(req, envelopeID)
		delete(s.envelopeAttempts, envelopeID)
		delete(s.envelopeNextAttempt, envelopeID)
		delete(s.deadLetters, envelopeID)
		delete(s.processingEnvs, envelopeID)
		s.pruneProcessedEnvelopesLocked()
		_ = s.saveLocked()
		s.mu.Unlock()
		return
	}

	attempt := s.envelopeAttempts[envelopeID] + 1
	s.envelopeAttempts[envelopeID] = attempt
	s.mu.Unlock()

	// Parse envelope using provider-specific adapter, or generic pass-through
	var actions []ApplyAction
	var parseErr error
	if ok {
		// Provider-specific adapter available
		actions, parseErr = adapter.ParseEnvelope(req)
	} else {
		// Use generic pass-through parser for unknown providers
		actions, parseErr = ParseGenericEnvelope(req)
	}

	s.mu.Lock()
	req, ok = s.envelopesByID[envelopeID]
	if !ok || s.processedEnvs[envelopeID] {
		delete(s.processingEnvs, envelopeID)
		s.mu.Unlock()
		return
	}
	ws = s.ensureWorkspaceLocked(req.WorkspaceID)
	if parseErr != nil {
		errText := parseErr.Error()
		retryDelay := time.Duration(0)
		if attempt >= s.maxEnvelopeAttempts {
			s.appendWorkspaceEventLocked(req.WorkspaceID, ws, Event{
				EventID:       s.nextEventIDLocked(),
				Type:          "sync.error",
				Path:          "/",
				Revision:      "",
				Origin:        "provider_sync",
				Provider:      req.Provider,
				CorrelationID: req.CorrelationID,
				Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
			})
			s.processedEnvs[envelopeID] = true
			s.clearCoalesceIndexLocked(req, envelopeID)
			s.deadLetters[envelopeID] = EnvelopeDeadLetter{
				EnvelopeID:    envelopeID,
				WorkspaceID:   req.WorkspaceID,
				Provider:      req.Provider,
				DeliveryID:    req.DeliveryID,
				CorrelationID: req.CorrelationID,
				FailedAt:      time.Now().UTC().Format(time.RFC3339Nano),
				AttemptCount:  attempt,
				LastError:     errText,
			}
			delete(s.envelopeAttempts, envelopeID)
			delete(s.envelopeNextAttempt, envelopeID)
			s.pruneProcessedEnvelopesLocked()
		} else {
			nextAttempt := time.Now().UTC().Add(s.envelopeRetryDelay)
			s.envelopeNextAttempt[envelopeID] = nextAttempt
			retryDelay = time.Until(nextAttempt)
		}
		delete(s.processingEnvs, envelopeID)
		_ = s.saveLocked()
		s.mu.Unlock()
		if attempt < s.maxEnvelopeAttempts {
			s.scheduleEnvelopeRetry(envelopeID, retryDelay)
		}
		return
	}
	for _, action := range actions {
		action = canonicalizeProviderActionLocked(ws, req.Provider, action)
		if s.isStaleProviderActionLocked(ws, req.Provider, action, req.ReceivedAt) {
			s.appendWorkspaceEventLocked(req.WorkspaceID, ws, Event{
				EventID:       s.nextEventIDLocked(),
				Type:          "sync.stale",
				Path:          normalizePath(action.Path),
				Revision:      "",
				Origin:        "provider_sync",
				Provider:      req.Provider,
				CorrelationID: req.CorrelationID,
				Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
			})
			s.adjustIngressCountsLocked(req.WorkspaceID, req.Provider, 0, 0, 0, 0, 0, 1)
			continue
		}
		switch action.Type {
		case ActionFileUpsert:
			s.applyProviderUpsertLocked(ws, req.Provider, action, req.CorrelationID)
		case ActionFileDelete:
			s.applyProviderDeleteLocked(ws, req.Provider, action, req.CorrelationID)
		default:
			s.appendWorkspaceEventLocked(req.WorkspaceID, ws, Event{
				EventID:       s.nextEventIDLocked(),
				Type:          "sync.ignored",
				Path:          "/",
				Revision:      "",
				Origin:        "provider_sync",
				Provider:      req.Provider,
				CorrelationID: req.CorrelationID,
				Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
			})
		}
	}
	s.processedEnvs[envelopeID] = true
	s.clearCoalesceIndexLocked(req, envelopeID)
	delete(s.envelopeAttempts, envelopeID)
	delete(s.envelopeNextAttempt, envelopeID)
	delete(s.deadLetters, envelopeID)
	delete(s.processingEnvs, envelopeID)
	s.pruneProcessedEnvelopesLocked()
	_ = s.saveLocked()
	s.mu.Unlock()
}

func (s *Store) processWriteback(task writebackTask) {
	if !s.processWritebackMutation(task) {
		return
	}
	s.mu.Lock()
	_ = s.saveLocked()
	s.mu.Unlock()
}

func (s *Store) processWritebackMutation(task writebackTask) bool {
	// Step 1: capture current op state under lock.
	s.mu.Lock()
	ws, ok := s.workspaces[task.WorkspaceID]
	if !ok {
		s.mu.Unlock()
		return false
	}
	op, ok := ws.Ops[task.OpID]
	if !ok {
		s.mu.Unlock()
		return false
	}
	if op.Status != "pending" && op.Status != "running" {
		s.mu.Unlock()
		return false
	}
	// Backfill path/revision for replay tasks if omitted.
	if task.Path == "" {
		task.Path = op.Path
	}
	if task.Revision == "" {
		task.Revision = op.Revision
	}
	writeAction := WritebackAction{
		WorkspaceID:     task.WorkspaceID,
		Path:            task.Path,
		Revision:        task.Revision,
		ContentIdentity: cloneContentIdentity(task.ContentIdentity),
		CorrelationID:   task.CorrelationID,
	}
	if writeAction.ContentIdentity == nil {
		writeAction.ContentIdentity = cloneContentIdentity(op.ContentIdentity)
	}
	if op.Provider != "" {
		writeAction.Provider = op.Provider
	}
	if op.Action != "" {
		writeAction.Type = WritebackActionType(op.Action)
	}
	requested, hasRequestedWrite := ws.RequestedWrites[task.OpID]
	if hasRequestedWrite {
		writeAction.Type = requested.Type
		writeAction.Provider = requested.Provider
		writeAction.ProviderObjectID = requested.ProviderObjectID
		writeAction.ContentType = requested.ContentType
		writeAction.Content = requested.Content
	}
	if writeAction.Type == "" {
		if _, exists := ws.Files[task.Path]; exists {
			writeAction.Type = WritebackActionFileUpsert
		} else {
			writeAction.Type = WritebackActionFileDelete
		}
	}
	if file, exists := ws.Files[task.Path]; exists && !hasRequestedWrite {
		writeAction.Provider = file.Provider
		writeAction.ProviderObjectID = file.ProviderObjectID
		if writeAction.Type == WritebackActionFileUpsert {
			writeAction.ContentType = file.ContentType
			// A canonical provider record can contain receipt-owned fields (for
			// Slack, ts/id/timestamps). Derive a writable request payload without
			// mutating the enriched local record.
			writeAction.Content = providerWritableContent(file.Provider, file.Content)
		}
	}
	if writeAction.Provider == "" {
	}
	attempt := op.AttemptCount + 1
	s.mu.Unlock()

	// Step 2: execute provider write outside the lock.
	var err error
	var providerResult map[string]any
	if s.providerWriteAction != nil {
		providerResult, err = s.providerWriteAction(writeAction)
	} else if s.providerWriteConfigured {
		providerResult, err = s.providerWrite(task.WorkspaceID, task.Path, task.Revision)
	} else if adapter, ok := s.adapters[writeAction.Provider]; ok {
		if outbound, ok := adapter.(ProviderWritebackAdapter); ok {
			providerResult, err = outbound.ApplyWriteback(writeAction)
		} else {
			providerResult, err = s.providerWrite(task.WorkspaceID, task.Path, task.Revision)
		}
	} else {
		providerResult, err = s.providerWrite(task.WorkspaceID, task.Path, task.Revision)
	}

	// Step 3: persist state update and emit event.
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, ok = s.workspaces[task.WorkspaceID]
	if !ok {
		return false
	}
	// An acknowledgment can complete delivery while the provider callback runs.
	op, ok = ws.Ops[task.OpID]
	if !ok || op.Status == "succeeded" {
		return false
	}
	op.AttemptCount = attempt
	op.Path = task.Path
	op.Revision = task.Revision
	op.CorrelationID = task.CorrelationID
	if op.Provider == "" {
		op.Provider = writeAction.Provider
	}

	now := time.Now().UTC()
	nowTS := now.Format(time.RFC3339Nano)
	if err == nil {
		op.Status = "succeeded"
		op.LastError = nil
		op.BookkeepingError = nil
		op.NextAttemptAt = nil
		op.ProviderResult = mergeProviderResult(task.Revision, op.ProviderResult, providerResult)
		externalID := providerReceiptExternalID(writeAction.Provider, "", op.ProviderResult)
		if externalID != "" {
			op.ProviderResult["externalId"] = externalID
		}
		op.UpdatedAt = nowTS
		op.CompletedAt = &nowTS
		ws.Ops[task.OpID] = op
		delete(ws.RequestedWrites, task.OpID)
		s.appendWorkspaceEventLocked(task.WorkspaceID, ws, Event{
			EventID:       s.nextEventIDLocked(),
			Type:          "writeback.succeeded",
			Path:          task.Path,
			Revision:      task.Revision,
			Origin:        "system",
			Provider:      writeAction.Provider,
			CorrelationID: task.CorrelationID,
			Timestamp:     nowTS,
		})
		s.recordSuppressionLocked(task.WorkspaceID, writeAction.Provider, task.OpID, task.CorrelationID, now)

		// The provider receipt is terminal output, not a second provider input.
		// Reconcile an agent-authored draft directly under the store lock using
		// the classification-exempt system path. A native Slack ts is accepted
		// when the provider has not normalized it to externalId yet.
		receiptAck := WritebackAck{
			Success:        true,
			ExternalID:     externalID,
			CanonicalPath:  providerReceiptCanonicalPath(op.ProviderResult),
			ProviderResult: op.ProviderResult,
		}
		if receiptAck.ExternalID != "" {
			s.reconcileAckedDraftLocked(task.WorkspaceID, ws, op, receiptAck, task.CorrelationID)
		}

		if s.usesBuiltinNoopWriteback() {
			return true // The worker persists built-in no-op receipts as a batch.
		}
		if saveErr := s.saveLocked(); saveErr != nil {
			// Delivery is already confirmed. Preserve succeeded and report only
			// the local bookkeeping failure on its dedicated channel.
			bookkeepingError := saveErr.Error()
			op.BookkeepingError = &bookkeepingError
			ws.Ops[task.OpID] = op
			// Best-effort repair persists the terminal outcome and its separate
			// bookkeeping diagnostic without ever re-entering provider dispatch.
			_ = s.saveLocked()
		}
		return false // The provider receipt has already been saved.
	}

	errText := err.Error()
	op.LastError = &errText
	if attempt >= s.maxAttempts {
		op.Status = "dead_lettered"
		op.NextAttemptAt = nil
		op.UpdatedAt = nowTS
		op.CompletedAt = &nowTS
		ws.Ops[task.OpID] = op
		s.appendWorkspaceEventLocked(task.WorkspaceID, ws, Event{
			EventID:       s.nextEventIDLocked(),
			Type:          "writeback.failed",
			Path:          task.Path,
			Revision:      task.Revision,
			Origin:        "system",
			Provider:      writeAction.Provider,
			CorrelationID: task.CorrelationID,
			Timestamp:     nowTS,
		})
		return true
	}

	op.Status = "pending"
	nextAt := now.Add(s.retryDelay).Format(time.RFC3339Nano)
	op.NextAttemptAt = &nextAt
	op.UpdatedAt = nowTS
	op.CompletedAt = nil
	ws.Ops[task.OpID] = op

	retryTask := task
	time.AfterFunc(s.retryDelay, func() {
		select {
		case <-s.closed:
			return
		default:
			s.enqueueWriteback(retryTask)
		}
	})
	return true
}

func (s *Store) applyProviderUpsertLocked(ws *workspaceState, provider string, action ApplyAction, correlationID string) {
	workspaceID := s.workspaceIDForStateLocked(ws)
	path := normalizePath(action.Path)
	objectID := strings.TrimSpace(action.ProviderObjectID)
	if path == "/" && objectID != "" {
		resolvedPath, ok := resolveProviderObjectUpsertPathLocked(ws, provider, objectID)
		if !ok {
			// A pathless provider action must never overwrite a path whose
			// ownership cannot be proven. Ask mounts to perform an authoritative
			// reconciliation rather than materializing an unsafe projection.
			s.appendWorkspaceEventLocked(workspaceID, ws, Event{
				EventID:       s.nextEventIDLocked(),
				Type:          "sync.reconcile",
				Origin:        "provider_sync",
				Provider:      provider,
				CorrelationID: correlationID,
				Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
			})
			return
		}
		path = resolvedPath
	}
	if path == "/" {
		return
	}
	content := action.Content
	contentType := action.ContentType
	if contentType == "" {
		contentType = "text/markdown"
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// Canonical identity: object ID is authoritative, path is projection.
	if objectID != "" {
		key := providerObjectKey(provider, objectID)
		if previousPath, ok := ws.ProviderIndex[key]; ok && previousPath != path {
			previousFile, previousExists := ws.Files[previousPath]
			if previousExists && providerObjectMatchesFile(previousFile, provider, objectID) {
				aclPermissions := resolvePermissionsFromFiles(ws.Files, previousPath, true)
				delete(ws.Files, previousPath)
				moveRevision := s.nextRevisionLocked()
				ws.Revision = moveRevision
				event := Event{
					EventID:       s.nextEventIDLocked(),
					Type:          "file.deleted",
					Path:          previousPath,
					Revision:      moveRevision,
					Origin:        "provider_sync",
					Provider:      provider,
					CorrelationID: correlationID,
					Timestamp:     now,
				}
				event.ACLPermissions = snapshotACLPermissions(aclPermissions)
				s.appendWorkspaceEventLocked(workspaceID, ws, event)
			} else {
				// The index was stale or pointed at a different object's file.
				// It is not an authorization to delete that file; discard only
				// the bad index entry before recording the new projection.
				delete(ws.ProviderIndex, key)
			}
		}
	}

	existing, exists := ws.Files[path]
	revision := s.nextRevisionLocked()
	semantics := normalizeSemantics(action.Semantics)
	if exists && isZeroSemantics(semantics) {
		semantics = normalizeSemantics(existing.Semantics)
	}
	file := File{
		Path:             path,
		Revision:         revision,
		ContentHash:      contentHashForEncodedContent(content, ""),
		ContentType:      contentType,
		Content:          content,
		Encoding:         "",
		Provider:         provider,
		ProviderObjectID: objectID,
		LastEditedAt:     now,
		Semantics:        semantics,
	}
	ws.Files[path] = file
	ws.Revision = revision
	if objectID != "" {
		ws.ProviderIndex[providerObjectKey(provider, objectID)] = path
	}

	fsEvent := "file.created"
	if exists {
		fsEvent = "file.updated"
		if existing.Content == file.Content && existing.Path == file.Path {
			// Keep update event for sync observability, but still revision-incremented.
		}
	}
	event := Event{
		EventID:       s.nextEventIDLocked(),
		Type:          fsEvent,
		Path:          path,
		Revision:      revision,
		ContentHash:   storedContentHashForFile(file),
		Origin:        "provider_sync",
		Provider:      provider,
		CorrelationID: correlationID,
		Timestamp:     now,
	}
	event.TypeMetadata = &FileTypeMetadata{Type: file.Type, Target: file.Target, Mode: file.Mode}
	event.ACLPermissions = snapshotACLPermissions(resolvePermissionsFromFiles(ws.Files, path, true))
	s.appendWorkspaceEventLocked(workspaceID, ws, event)
}

func (s *Store) applyProviderDeleteLocked(ws *workspaceState, provider string, action ApplyAction, correlationID string) {
	workspaceID := s.workspaceIDForStateLocked(ws)
	objectID := strings.TrimSpace(action.ProviderObjectID)
	path := normalizePath(action.Path)
	now := time.Now().UTC().Format(time.RFC3339Nano)

	if objectID != "" {
		if path == "/" {
			if resolved, ok := resolveProviderObjectPathLocked(ws, provider, objectID); ok {
				path = resolved
			}
		} else if file, exists := ws.Files[path]; !exists || !providerObjectMatchesFile(file, provider, objectID) {
			// When an envelope carries both fields, never let a stale path
			// override the provider object identity. Recover through the same
			// verified index/unique-metadata resolver used by pathless deletes.
			if resolved, ok := resolveProviderObjectPathLocked(ws, provider, objectID); ok {
				path = resolved
			} else {
				path = "/"
			}
		}
	}
	if path == "/" {
		if strings.TrimSpace(action.Path) == "" || objectID != "" {
			// A provider delete without a resolvable path cannot safely name a
			// local file. Emit only a pathless control event so mounts perform
			// an authoritative reconciliation; never emit file.deleted with an
			// empty path, which could be confused with malformed persisted data.
			s.appendWorkspaceEventLocked(workspaceID, ws, Event{
				EventID:       s.nextEventIDLocked(),
				Type:          "sync.reconcile",
				Origin:        "provider_sync",
				Provider:      provider,
				CorrelationID: correlationID,
				Timestamp:     now,
			})
		}
		return
	}
	if _, ok := ws.Files[path]; !ok {
		if strings.TrimSpace(action.Path) == "" {
			// A stale provider index is no safer than an unknown object: the
			// server cannot produce a path-backed ACL snapshot for this delete.
			// Ask mounts to reconcile without exposing the indexed path.
			s.appendWorkspaceEventLocked(workspaceID, ws, Event{
				EventID:       s.nextEventIDLocked(),
				Type:          "sync.reconcile",
				Origin:        "provider_sync",
				Provider:      provider,
				CorrelationID: correlationID,
				Timestamp:     now,
			})
		}
		return
	}
	// A path supplied by the provider is authoritative for path-based
	// adapters. For object-identity deletes, however, the resolved path must
	// have been verified by resolveProviderObjectPathLocked above.
	aclPermissions := resolvePermissionsFromFiles(ws.Files, path, true)
	delete(ws.Files, path)
	if objectID != "" {
		delete(ws.ProviderIndex, providerObjectKey(provider, objectID))
	}
	revision := s.nextRevisionLocked()
	ws.Revision = revision
	event := Event{
		EventID:       s.nextEventIDLocked(),
		Type:          "file.deleted",
		Path:          path,
		Revision:      revision,
		Origin:        "provider_sync",
		Provider:      provider,
		CorrelationID: correlationID,
		Timestamp:     now,
	}
	event.ACLPermissions = snapshotACLPermissions(aclPermissions)
	s.appendWorkspaceEventLocked(workspaceID, ws, event)
}

// resolveProviderObjectPathLocked resolves an object-identity delete to a
// currently materialized file. The persisted index is only a hint: legacy
// state and interrupted writes can leave it absent or pointing at an
// unrelated path. In those cases, a unique metadata match is safe to use and
// repairs the index. Zero or multiple matches fail closed.
func resolveProviderObjectPathLocked(ws *workspaceState, provider, objectID string) (string, bool) {
	if ws == nil || strings.TrimSpace(objectID) == "" {
		return "", false
	}
	normalizedProvider := normalizeProvider(provider)
	if normalizedProvider == "" {
		return "", false
	}
	objectID = strings.TrimSpace(objectID)
	if ws.ProviderIndex != nil {
		if indexed, ok := ws.ProviderIndex[providerObjectKey(provider, objectID)]; ok {
			if file, exists := ws.Files[indexed]; exists &&
				providerObjectMatchesFile(file, provider, objectID) {
				return normalizePath(indexed), true
			}
		}
	}

	candidate := ""
	matches := 0
	for filePath, file := range ws.Files {
		if !providerObjectMatchesFile(file, provider, objectID) {
			continue
		}
		matches++
		candidate = normalizePath(filePath)
		if matches > 1 {
			return "", false
		}
	}
	if matches != 1 {
		return "", false
	}
	if ws.ProviderIndex == nil {
		ws.ProviderIndex = map[string]string{}
	}
	ws.ProviderIndex[providerObjectKey(provider, objectID)] = candidate
	return candidate, true
}

func providerObjectMatchesFile(file File, provider, objectID string) bool {
	return normalizeProvider(file.Provider) == normalizeProvider(provider) &&
		normalizeProvider(provider) != "" &&
		strings.TrimSpace(file.ProviderObjectID) == strings.TrimSpace(objectID)
}

// resolveProviderObjectUpsertPathLocked resolves the identity projection for
// a pathless provider upsert. The persisted index is only a hint; unlike the
// old pathless path, every indexed hit is checked against the live file's
// provider/object identity before it can be overwritten. If no existing
// identity can be proved, retain the legacy projection when it is free and
// deterministically disambiguate only when that projection is occupied by a
// different object.
func resolveProviderObjectUpsertPathLocked(ws *workspaceState, provider, objectID string) (string, bool) {
	if ws == nil || strings.TrimSpace(objectID) == "" || normalizeProvider(provider) == "" {
		return "", false
	}
	objectID = strings.TrimSpace(objectID)
	if resolved, ok := resolveProviderObjectPathLocked(ws, provider, objectID); ok {
		return resolved, true
	}
	// A failed lookup can mean either no projection or an ambiguous corrupt
	// state with multiple projections for the same identity. Only the former
	// may allocate a fallback path; choosing one of several matches would make
	// a pathless upsert mutate an arbitrary duplicate instead of failing closed.
	for _, file := range ws.Files {
		if providerObjectMatchesFile(file, provider, objectID) {
			return "", false
		}
	}

	legacyPath := fallbackProviderPath(provider, objectID)
	if legacyPath == "/" {
		return "", false
	}
	if existing, exists := ws.Files[legacyPath]; !exists || providerObjectMatchesFile(existing, provider, objectID) {
		return legacyPath, true
	}

	// Keep the legacy path for the first object (backward compatibility), but
	// never let sanitized IDs such as "a/b" and "a_b" overwrite one another.
	// Include the canonical provider and raw object ID in the digest so the
	// disambiguated projection is stable across restarts and index loss.
	digest := sha256.Sum256([]byte(normalizeProvider(provider) + "\x00" + objectID))
	base := strings.TrimSuffix(legacyPath, ".md")
	for _, suffix := range []string{hex.EncodeToString(digest[:8]), hex.EncodeToString(digest[:])} {
		candidate := normalizePath(base + "-" + suffix + ".md")
		if existing, exists := ws.Files[candidate]; !exists || providerObjectMatchesFile(existing, provider, objectID) {
			return candidate, true
		}
	}
	// A full digest collision is extraordinarily unlikely, but do not turn
	// that assumption into a destructive overwrite. A bounded deterministic
	// suffix gives a corrupt/adversarial workspace a safe escape hatch.
	for attempt := 2; attempt <= 1024; attempt++ {
		candidate := normalizePath(fmt.Sprintf("%s-%s-%d.md", base, hex.EncodeToString(digest[:]), attempt))
		if existing, exists := ws.Files[candidate]; !exists || providerObjectMatchesFile(existing, provider, objectID) {
			return candidate, true
		}
	}
	return "", false
}

func canonicalizeProviderActionLocked(ws *workspaceState, provider string, action ApplyAction) ApplyAction {
	switch action.Type {
	case ActionFileUpsert, ActionFileDelete:
	default:
		return action
	}
	if strings.TrimSpace(action.Path) == "" {
		// Preserve object-identity actions without a path. Upserts can fall
		// back to their provider-object projection; deletes can request a
		// safe workspace reconciliation when identity cannot resolve locally.
		return action
	}
	canonicalPath, ok := canonicalProviderEnvelopePath(provider, action.Path)
	if !ok {
		action.Type = ActionIgnored
		action.Path = "/"
		return action
	}
	action.Path = canonicalizeExistingProviderAliasPath(ws, provider, canonicalPath)
	return action
}

func canonicalizeExistingProviderAliasPath(ws *workspaceState, provider, rawPath string) string {
	path := normalizePath(rawPath)
	if ws == nil || normalizeProvider(provider) != "slack" {
		return path
	}
	return canonicalizeSlackChannelAliasPath(ws.Files, path)
}

func canonicalizeSlackChannelAliasPath(files map[string]File, rawPath string) string {
	path := normalizePath(rawPath)
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) < 3 || parts[0] != "slack" || parts[1] != "channels" {
		return path
	}
	channelSegment := parts[2]
	if channelSegment == "" || strings.Contains(channelSegment, "__") {
		return path
	}

	candidates := make([]string, 0)
	for filePath := range files {
		fileParts := strings.Split(strings.TrimPrefix(normalizePath(filePath), "/"), "/")
		if len(fileParts) < 3 || fileParts[0] != "slack" || fileParts[1] != "channels" {
			continue
		}
		candidate := fileParts[2]
		candidateID, _, hasAlias := strings.Cut(candidate, "__")
		if hasAlias && candidateID == channelSegment {
			candidates = append(candidates, candidate)
		}
	}
	if len(candidates) == 0 {
		return path
	}
	sort.Strings(candidates)
	parts[2] = candidates[0]
	return normalizePath("/" + strings.Join(parts, "/"))
}

func (s *Store) loadFromDisk() error {
	if s.stateBackend == nil {
		return nil
	}
	snapshot, err := s.stateBackend.Load()
	if err != nil {
		return err
	}
	if snapshot == nil {
		return nil
	}
	if snapshot.Workspaces != nil {
		s.workspaces = snapshot.Workspaces
		for _, ws := range s.workspaces {
			if ws.Files == nil {
				ws.Files = map[string]File{}
			}
			for path, file := range ws.Files {
				ws.Files[path] = ensureStoredContentHash(file)
			}
			if ws.Ops == nil {
				ws.Ops = map[string]OperationStatus{}
			}
			if ws.RequestedWrites == nil {
				ws.RequestedWrites = map[string]requestedWrite{}
			}
			if ws.ProviderIndex == nil {
				ws.ProviderIndex = map[string]string{}
			}
			if ws.ProviderWatermarks == nil {
				ws.ProviderWatermarks = map[string]string{}
			}
			if ws.ACLPermissionsByEvent == nil {
				ws.ACLPermissionsByEvent = map[string][]string{}
			}
			for index := range ws.Events {
				// A present map entry (even one whose value is empty/nil)
				// means this event's ACL snapshot was actually computed —
				// restore it as a non-nil slice so it stays distinguishable
				// from a legacy event, which has no entry at all here and is
				// left with ACLPermissions == nil. httpapi.eventVisibleToClaims
				// fails closed on Type=="file.deleted" with a nil snapshot,
				// so an absent entry (pre-dating this snapshot mechanism, or
				// written by a version with the now-fixed nil-collapse bug)
				// is hidden rather than assumed unrestricted.
				if permissions, ok := ws.ACLPermissionsByEvent[ws.Events[index].EventID]; ok {
					ws.Events[index].ACLPermissions = snapshotACLPermissions(permissions)
				}
			}
		}
	}
	if snapshot.Forks != nil {
		s.forks = snapshot.Forks
		for _, fork := range s.forks {
			if fork.Overlay == nil {
				fork.Overlay = map[string]ForkOverlayEntry{}
			}
			for path, entry := range fork.Overlay {
				if entry.File == nil {
					continue
				}
				file := ensureStoredContentHash(*entry.File)
				entry.File = &file
				fork.Overlay[path] = entry
			}
		}
	}
	if snapshot.EnvelopesByID != nil {
		s.envelopesByID = snapshot.EnvelopesByID
	}
	if snapshot.DeliveryIndex != nil {
		s.deliveryIndex = snapshot.DeliveryIndex
	}
	if snapshot.ProcessedEnvs != nil {
		s.processedEnvs = snapshot.ProcessedEnvs
	}
	if snapshot.IngressByWorkspace != nil {
		s.ingressByWS = snapshot.IngressByWorkspace
	}
	if snapshot.EnvelopeAttempts != nil {
		s.envelopeAttempts = snapshot.EnvelopeAttempts
	}
	if snapshot.EnvelopeNextAttempt != nil {
		s.envelopeNextAttempt = snapshot.EnvelopeNextAttempt
	}
	if snapshot.DeadLetters != nil {
		s.deadLetters = snapshot.DeadLetters
	}
	if snapshot.Suppressions != nil {
		s.suppressions = snapshot.Suppressions
	}
	if snapshot.CheckpointSeals != nil {
		s.checkpointSeals = snapshot.CheckpointSeals
	}
	if snapshot.CheckpointGenerations != nil {
		s.checkpointGenerations = snapshot.CheckpointGenerations
	}
	if snapshot.CheckpointConsumerKeys != nil {
		s.checkpointConsumerKeys = snapshot.CheckpointConsumerKeys
	}
	s.revCounter = snapshot.RevCounter
	s.opCounter = snapshot.OpCounter
	s.eventCounter = snapshot.EventCounter
	return nil
}

func (s *Store) saveLocked() error {
	if s.stateBackend == nil {
		return nil
	}
	snapshot := persistedState{
		RevCounter:             s.revCounter,
		OpCounter:              s.opCounter,
		EventCounter:           s.eventCounter,
		Workspaces:             s.workspaces,
		Forks:                  s.forks,
		EnvelopesByID:          s.envelopesByID,
		DeliveryIndex:          s.deliveryIndex,
		ProcessedEnvs:          s.processedEnvs,
		IngressByWorkspace:     s.ingressByWS,
		EnvelopeAttempts:       s.envelopeAttempts,
		EnvelopeNextAttempt:    s.envelopeNextAttempt,
		DeadLetters:            s.deadLetters,
		Suppressions:           s.suppressions,
		CheckpointSeals:        s.checkpointSeals,
		CheckpointGenerations:  s.checkpointGenerations,
		CheckpointConsumerKeys: s.checkpointConsumerKeys,
	}
	return s.stateBackend.Save(&snapshot)
}

func (f *forkState) handle() ForkHandle {
	if f == nil {
		return ForkHandle{}
	}
	return ForkHandle{
		ForkID:         f.ForkID,
		ProposalID:     f.ProposalID,
		WorkspaceID:    f.WorkspaceID,
		ExpiresAt:      f.ExpiresAt,
		ParentRevision: f.ParentRevision,
	}
}

func (s *Store) currentWorkspaceRevisionLocked(workspaceID string) string {
	if ws, ok := s.workspaces[workspaceID]; ok && strings.TrimSpace(ws.Revision) != "" {
		return ws.Revision
	}
	return "0"
}

func (s *Store) rebuildForkIndexesLocked() {
	s.forkByWorkspaceProposal = map[string]string{}
	s.forkByProposal = map[string]string{}
	now := time.Now().UTC()
	for forkID, fork := range s.forks {
		if fork == nil || fork.ForkID == "" {
			delete(s.forks, forkID)
			continue
		}
		if fork.Overlay == nil {
			fork.Overlay = map[string]ForkOverlayEntry{}
		}
		if isForkExpiredAt(fork, now) {
			s.deleteForkLocked(forkID, true)
			continue
		}
		s.forkByWorkspaceProposal[forkWorkspaceProposalKey(fork.WorkspaceID, fork.ProposalID)] = fork.ForkID
		s.forkByProposal[fork.ProposalID] = fork.ForkID
	}
}

func (s *Store) scheduleForkExpiryTimers() {
	s.mu.RLock()
	expiries := make(map[string]string, len(s.forks))
	for forkID, fork := range s.forks {
		if fork != nil {
			expiries[forkID] = fork.ExpiresAt
		}
	}
	s.mu.RUnlock()
	for forkID, expiresAt := range expiries {
		s.scheduleForkExpiry(forkID, expiresAt)
	}
}

func (s *Store) scheduleForkExpiry(forkID, expiresAt string) {
	expires, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(expiresAt))
	if err != nil {
		return
	}
	delay := time.Until(expires)
	if delay < 0 {
		delay = 0
	}
	s.mu.Lock()
	if existing := s.forkTimers[forkID]; existing != nil {
		existing.Stop()
	}
	s.forkTimers[forkID] = time.AfterFunc(delay, func() {
		s.expireForkByTimer(forkID)
	})
	s.mu.Unlock()
}

func (s *Store) expireForkByTimer(forkID string) {
	s.mu.Lock()
	fork := s.forks[forkID]
	if fork == nil || !isForkExpiredAt(fork, time.Now().UTC()) {
		s.mu.Unlock()
		return
	}
	s.deleteForkLocked(forkID, true)
	_ = s.saveLocked()
	s.mu.Unlock()
}

func (s *Store) expireForksLocked(now time.Time) {
	for forkID, fork := range s.forks {
		if fork != nil && isForkExpiredAt(fork, now) {
			s.deleteForkLocked(forkID, true)
		}
	}
}

func (s *Store) getLiveForkLocked(workspaceID, forkID string, now time.Time) (*forkState, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	forkID = strings.TrimSpace(forkID)
	if workspaceID == "" || forkID == "" {
		return nil, ErrInvalidInput
	}
	fork := s.forks[forkID]
	if fork == nil {
		if _, expired := s.expiredForks[forkID]; expired {
			return nil, ErrForkExpired
		}
		return nil, ErrNotFound
	}
	if fork.WorkspaceID != workspaceID {
		return nil, ErrNotFound
	}
	if isForkExpiredAt(fork, now) {
		s.deleteForkLocked(forkID, true)
		_ = s.saveLocked()
		return nil, ErrForkExpired
	}
	return fork, nil
}

func (s *Store) deleteForkLocked(forkID string, markExpired bool) {
	fork := s.forks[forkID]
	if timer := s.forkTimers[forkID]; timer != nil {
		timer.Stop()
	}
	delete(s.forkTimers, forkID)
	if fork == nil {
		return
	}
	delete(s.forks, forkID)
	delete(s.forkByWorkspaceProposal, forkWorkspaceProposalKey(fork.WorkspaceID, fork.ProposalID))
	delete(s.forkByProposal, fork.ProposalID)
	if markExpired {
		if expiresAt, err := time.Parse(time.RFC3339Nano, fork.ExpiresAt); err == nil {
			s.expiredForks[forkID] = expiresAt
		} else {
			s.expiredForks[forkID] = time.Now().UTC()
		}
	} else {
		delete(s.expiredForks, forkID)
	}
}

func (s *Store) readForkFileLocked(fork *forkState, path string) (File, bool) {
	path = normalizePath(path)
	if entry, ok := fork.Overlay[path]; ok {
		switch entry.Type {
		case "delete":
			return File{}, false
		case "write":
			if entry.File == nil {
				return File{}, false
			}
			file := *entry.File
			file.Path = path
			file.Revision = entry.Revision
			return file, true
		}
	}
	if ws, ok := s.workspaces[fork.WorkspaceID]; ok {
		file, ok := ws.Files[path]
		return file, ok
	}
	return File{}, false
}

// writeForkOverlayLocked writes path into fork's overlay. baseRevision is
// pinned at first-touch (later writes to the same path keep the original
// base) UNLESS resolvedBaseRevision is non-nil, in which case it's used
// directly — the caller (WriteForkFile, resolving a reported rebase
// conflict by citing the live parent's current revision) has already
// determined the correct new base and re-pinning must happen even though
// the path was touched before.
func (s *Store) writeForkOverlayLocked(fork *forkState, req WriteRequest, existing File, exists bool, resolvedBaseRevision *string) WriteResult {
	path := normalizePath(req.Path)
	contentType := strings.TrimSpace(req.ContentType)
	if contentType == "" {
		contentType = "text/markdown"
	}
	semantics := normalizeSemantics(req.Semantics)
	if exists && isZeroSemantics(semantics) {
		semantics = normalizeSemantics(existing.Semantics)
	}
	provider := existing.Provider
	if provider == "" {
		provider = inferProviderFromPath(path)
	}
	var baseRevision string
	switch {
	case resolvedBaseRevision != nil:
		baseRevision = *resolvedBaseRevision
	default:
		baseRevision = "0"
		if entry, touched := fork.Overlay[path]; touched {
			baseRevision = entry.BaseRevision
		} else if exists {
			baseRevision = existing.Revision
		}
	}
	revision := s.nextForkOverlayRevisionLocked(fork)
	file := File{
		Path:         path,
		Revision:     revision,
		ContentHash:  contentHashForEncodedContent(req.Content, req.Encoding),
		ContentType:  contentType,
		Content:      req.Content,
		Encoding:     req.Encoding,
		Type:         req.Type,
		Target:       req.Target,
		Mode:         req.Mode,
		Provider:     provider,
		LastEditedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Semantics:    semantics,
	}
	fork.Overlay[path] = ForkOverlayEntry{
		Type:         "write",
		File:         &file,
		Revision:     revision,
		BaseRevision: baseRevision,
	}
	result := WriteResult{
		OpID:           "fork:" + fork.ForkID + ":op:" + strconv.FormatUint(fork.OverlayRevisionCounter, 10),
		Status:         "queued",
		TargetRevision: revision,
	}
	result.Writeback.Provider = provider
	result.Writeback.State = "pending"
	return result
}

func (s *Store) nextForkOverlayRevisionLocked(fork *forkState) string {
	fork.OverlayRevisionCounter++
	return "fork:" + fork.ForkID + ":" + strconv.FormatUint(fork.OverlayRevisionCounter, 10)
}

func (s *Store) mergedForkFilesLocked(fork *forkState) map[string]File {
	files := map[string]File{}
	if ws, ok := s.workspaces[fork.WorkspaceID]; ok {
		for path, file := range ws.Files {
			files[path] = file
		}
	}
	for path, entry := range fork.Overlay {
		normalized := normalizePath(path)
		switch entry.Type {
		case "delete":
			delete(files, normalized)
		case "write":
			if entry.File == nil {
				continue
			}
			file := *entry.File
			file.Path = normalized
			file.Revision = entry.Revision
			files[normalized] = file
		}
	}
	return files
}

func sortedFilesFromMap(files map[string]File) []File {
	result := make([]File, 0, len(files))
	for _, file := range files {
		result = append(result, file)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result
}

func listTreeFromFiles(files map[string]File, path string, depth int, cursor string) (TreeResponse, error) {
	return listTreeFromEntries(func(visit func(string, File)) {
		for filePath, file := range files {
			visit(filePath, file)
		}
	}, path, depth, cursor)
}

func listTreeFromForkEntries(files map[string]File, overlay map[string]ForkOverlayEntry, path string, depth int, cursor string) (TreeResponse, error) {
	return listTreeFromEntries(func(visit func(string, File)) {
		for filePath, file := range files {
			if _, touched := overlay[normalizePath(filePath)]; touched {
				continue
			}
			visit(filePath, file)
		}
		for filePath, entry := range overlay {
			if entry.Type != "write" || entry.File == nil {
				continue
			}
			file := *entry.File
			normalized := normalizePath(filePath)
			file.Path = normalized
			file.Revision = entry.Revision
			visit(normalized, file)
		}
	}, path, depth, cursor)
}

func listTreeFromEntries(iterate func(func(string, File)), path string, depth int, cursor string) (TreeResponse, error) {
	base := normalizePath(path)
	if depth <= 0 {
		depth = 1
	}

	// Keep one page plus a sentinel entry while walking the source map. The
	// previous implementation retained every descendant entry before sorting;
	// a large workspace could therefore consume memory proportional to the
	// entire tree for a single request.
	const retainedEntries = maxTreeEntriesPerPage + 1
	entryMap := make(map[string]TreeEntry, retainedEntries)
	totalFiles := 0
	cursorFound := cursor == ""
	iterate(func(filePath string, file File) {
		if !withinBase(base, filePath) {
			return
		}
		rest := strings.TrimPrefix(filePath, base)
		rest = strings.TrimPrefix(rest, "/")
		if rest == "" {
			return
		}
		totalFiles++
		parts := strings.Split(rest, "/")
		if len(parts) == 0 {
			return
		}
		maxLevel := depth
		if len(parts) < maxLevel {
			maxLevel = len(parts)
		}
		for level := 1; level <= maxLevel; level++ {
			child := joinPath(base, strings.Join(parts[:level], "/"))
			if child == cursor {
				cursorFound = true
			}
			if cursor != "" && child <= cursor {
				continue
			}
			if level == len(parts) {
				entryMap[child] = TreeEntry{
					Path: child,
					Type: func() string {
						if strings.TrimSpace(file.Type) == "" {
							return "file"
						}
						return file.Type
					}(),
					Target:           file.Target,
					Mode:             file.Mode,
					Revision:         file.Revision,
					ContentHash:      storedContentHashForFile(file),
					Provider:         file.Provider,
					ProviderObjectID: file.ProviderObjectID,
					Size:             int64(len(file.Content)),
					UpdatedAt:        file.LastEditedAt,
					PropertyCount:    len(file.Semantics.Properties),
					RelationCount:    len(file.Semantics.Relations),
					PermissionCount:  len(file.Semantics.Permissions),
					CommentCount:     len(file.Semantics.Comments),
				}
			} else if _, exists := entryMap[child]; !exists {
				entryMap[child] = TreeEntry{Path: child, Type: "dir", Revision: "dir"}
			}
			if len(entryMap) > retainedEntries {
				var greatest string
				for candidate := range entryMap {
					if greatest == "" || candidate > greatest {
						greatest = candidate
					}
				}
				delete(entryMap, greatest)
			}
		}
	})
	if !cursorFound {
		return TreeResponse{}, ErrInvalidInput
	}

	entries := make([]TreeEntry, 0, len(entryMap))
	for _, entry := range entryMap {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	if len(entries) > maxTreeEntriesPerPage {
		entries = entries[:maxTreeEntriesPerPage]
	}
	var nextCursor *string
	if len(entryMap) > maxTreeEntriesPerPage {
		cursorValue := entries[len(entries)-1].Path
		nextCursor = &cursorValue
	}

	return TreeResponse{Path: base, Entries: entries, NextCursor: nextCursor, TotalFiles: totalFiles}, nil
}

func queryFilesFromMap(files map[string]File, req FileQueryRequest) (FileQueryResponse, error) {
	return queryFilesFromEntries(func(visit func(string, File)) {
		for path, file := range files {
			visit(path, file)
		}
	}, req)
}

func queryFilesFromForkEntries(files map[string]File, overlay map[string]ForkOverlayEntry, req FileQueryRequest) (FileQueryResponse, error) {
	return queryFilesFromEntries(func(visit func(string, File)) {
		for path, file := range files {
			if _, touched := overlay[normalizePath(path)]; touched {
				continue
			}
			visit(path, file)
		}
		for path, entry := range overlay {
			if entry.Type != "write" || entry.File == nil {
				continue
			}
			file := *entry.File
			normalized := normalizePath(path)
			file.Path = normalized
			file.Revision = entry.Revision
			visit(normalized, file)
		}
	}, req)
}

func queryFilesFromEntries(iterate func(func(string, File)), req FileQueryRequest) (FileQueryResponse, error) {
	base := normalizePath(req.PathPrefix)
	if req.PathPrefix == "" {
		base = "/"
	}
	provider := normalizeProvider(req.Provider)
	relation := strings.TrimSpace(req.Relation)
	permission := strings.TrimSpace(req.Permission)
	comment := strings.TrimSpace(req.Comment)
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	properties := normalizeProperties(req.Properties)

	cursor := normalizePath(req.Cursor)
	cursorFound := strings.TrimSpace(req.Cursor) == ""
	// Retain only one public page plus a sentinel while scanning the map. The
	// old implementation first materialized and sorted every path in the
	// workspace, which made each paged request proportional to workspace size.
	candidates := make(map[string]FileQueryItem, limit+1)
	iterate(func(path string, file File) {
		if path == cursor {
			cursorFound = true
		}
		if strings.TrimSpace(req.Cursor) != "" && path <= cursor {
			return
		}
		if !withinBase(base, path) {
			return
		}
		if provider != "" && normalizeProvider(file.Provider) != provider {
			return
		}
		semantics := normalizeSemantics(file.Semantics)
		if relation != "" && !stringSliceContains(semantics.Relations, relation) {
			return
		}
		if permission != "" && !stringSliceContains(semantics.Permissions, permission) {
			return
		}
		if comment != "" && !stringSliceContains(semantics.Comments, comment) {
			return
		}
		if !propertiesMatch(semantics.Properties, properties) {
			return
		}
		candidates[path] = FileQueryItem{
			Path:             path,
			Revision:         file.Revision,
			ContentType:      file.ContentType,
			Provider:         file.Provider,
			ProviderObjectID: file.ProviderObjectID,
			LastEditedAt:     file.LastEditedAt,
			Size:             int64(len(file.Content)),
			Properties:       copyStringMap(semantics.Properties),
			Relations:        append([]string(nil), semantics.Relations...),
			Permissions:      append([]string(nil), semantics.Permissions...),
			Comments:         append([]string(nil), semantics.Comments...),
		}
		if len(candidates) <= limit+1 {
			return
		}
		var greatest string
		for candidate := range candidates {
			if greatest == "" || candidate > greatest {
				greatest = candidate
			}
		}
		delete(candidates, greatest)
	})
	if !cursorFound {
		return FileQueryResponse{}, ErrInvalidInput
	}

	paths := make([]string, 0, len(candidates))
	for path := range candidates {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	items := make([]FileQueryItem, 0, len(paths))
	for _, path := range paths {
		items = append(items, candidates[path])
	}
	var nextCursor *string
	if len(items) > limit {
		cursorValue := items[limit-1].Path
		nextCursor = &cursorValue
		items = items[:limit]
	}

	return FileQueryResponse{Items: items, NextCursor: nextCursor}, nil
}

// snapshotACLPermissions returns a defensive copy of permissions that is
// NEVER nil, even when permissions is nil/empty. Event.ACLPermissions relies
// on the nil/non-nil distinction to tell "no ACL snapshot was ever computed
// for this event" (nil — legacy, pre-dates the snapshot mechanism, or a
// producer bug) apart from "ACL was evaluated and no rules applied" (non-nil
// empty slice). Every delete-event producer must route its computed
// permissions through this helper before assigning Event.ACLPermissions;
// skipping it silently reintroduces the nil ambiguity that lets a legacy or
// unsnapshotted delete fail open instead of closed. See
// httpapi.eventVisibleToClaims, which fails closed on Type=="file.deleted"
// with ACLPermissions == nil.
func snapshotACLPermissions(permissions []string) []string {
	out := make([]string, len(permissions))
	copy(out, permissions)
	return out
}

func resolvePermissionsFromFiles(files map[string]File, path string, includeTarget bool) []string {
	target := normalizePath(path)
	permissions := make([]string, 0, 8)
	for _, dir := range ancestorDirectories(target) {
		markerPath := joinPath(dir, DirectoryPermissionMarkerFile)
		if markerPath == target {
			continue
		}
		marker, exists := files[markerPath]
		if !exists || len(marker.Semantics.Permissions) == 0 {
			continue
		}
		permissions = append(permissions, marker.Semantics.Permissions...)
	}
	if includeTarget {
		if file, exists := files[target]; exists && len(file.Semantics.Permissions) > 0 {
			permissions = append(permissions, file.Semantics.Permissions...)
		}
	}
	if len(permissions) == 0 {
		return nil
	}
	out := make([]string, len(permissions))
	copy(out, permissions)
	return out
}

func resolvePermissionsFromForkEntries(files map[string]File, overlay map[string]ForkOverlayEntry, path string, includeTarget bool) []string {
	lookup := func(target string) (File, bool) {
		target = normalizePath(target)
		if entry, touched := overlay[target]; touched {
			if entry.Type != "write" || entry.File == nil {
				return File{}, false
			}
			file := *entry.File
			file.Path = target
			file.Revision = entry.Revision
			return file, true
		}
		file, exists := files[target]
		return file, exists
	}

	target := normalizePath(path)
	permissions := make([]string, 0, 8)
	for _, dir := range ancestorDirectories(target) {
		markerPath := joinPath(dir, DirectoryPermissionMarkerFile)
		if markerPath == target {
			continue
		}
		marker, exists := lookup(markerPath)
		if !exists || len(marker.Semantics.Permissions) == 0 {
			continue
		}
		permissions = append(permissions, marker.Semantics.Permissions...)
	}
	if includeTarget {
		if file, exists := lookup(target); exists && len(file.Semantics.Permissions) > 0 {
			permissions = append(permissions, file.Semantics.Permissions...)
		}
	}
	if len(permissions) == 0 {
		return nil
	}
	out := make([]string, len(permissions))
	copy(out, permissions)
	return out
}

func forkWorkspaceProposalKey(workspaceID, proposalID string) string {
	return workspaceID + "\x00" + proposalID
}

func normalizeForkTTL(ttlSeconds int64) time.Duration {
	if ttlSeconds <= 0 {
		ttlSeconds = DefaultForkTTLSeconds
	}
	if ttlSeconds > MaxForkTTLSeconds {
		ttlSeconds = MaxForkTTLSeconds
	}
	return time.Duration(ttlSeconds) * time.Second
}

func isForkExpiredAt(fork *forkState, now time.Time) bool {
	if fork == nil {
		return true
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, fork.ExpiresAt)
	if err != nil {
		return true
	}
	return !now.Before(expiresAt)
}

func forkBulkErrorCode(err error) string {
	switch err {
	case ErrForkExpired:
		return "fork_expired"
	case ErrNotFound:
		return "not_found"
	default:
		return "invalid_input"
	}
}

func newForkID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "fork_" + strconv.FormatInt(time.Now().UTC().UnixNano(), 36)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("fork_%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func normalizePath(path string) string {
	if path == "" {
		return "/"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if len(path) > 1 {
		path = strings.TrimSuffix(path, "/")
	}
	return path
}

func withinBase(base, candidate string) bool {
	base = normalizePath(base)
	candidate = normalizePath(candidate)
	if base == "/" {
		return true
	}
	return candidate == base || strings.HasPrefix(candidate, base+"/")
}

func joinPath(base, child string) string {
	base = normalizePath(base)
	if base == "/" {
		return "/" + child
	}
	return base + "/" + child
}

func ancestorDirectories(path string) []string {
	path = normalizePath(path)
	dirs := []string{"/"}

	parent := path
	if lastSlash := strings.LastIndex(path, "/"); lastSlash >= 0 {
		parent = path[:lastSlash]
		if parent == "" {
			parent = "/"
		}
	}
	if parent == "/" {
		return dirs
	}
	parts := strings.Split(strings.TrimPrefix(parent, "/"), "/")
	current := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		current = current + "/" + part
		dirs = append(dirs, current)
	}
	return dirs
}

func inferProviderFromPath(path string) string {
	normalized := normalizePath(path)
	trimmed := strings.TrimPrefix(normalized, "/")
	if trimmed == "" {
		return ""
	}
	parts := strings.SplitN(trimmed, "/", 2)
	provider := strings.TrimSpace(parts[0])
	if provider == "" {
		return ""
	}
	return strings.ToLower(provider)
}

func fallbackProviderPath(provider, objectID string) string {
	objectID = strings.TrimSpace(objectID)
	if objectID == "" {
		return "/"
	}
	normalizedProvider := normalizeProvider(provider)
	if normalizedProvider == "" {
		normalizedProvider = provider
	}
	replacer := strings.NewReplacer("/", "_", "\\", "_", " ", "_")
	safeObjectID := replacer.Replace(objectID)
	if safeObjectID == "" {
		safeObjectID = "object"
	}
	return normalizePath("/" + normalizedProvider + "/" + safeObjectID + ".md")
}

func normalizeProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

func eventProvider(event Event) string {
	if normalized := normalizeProvider(event.Provider); normalized != "" {
		return normalized
	}
	path := normalizePath(event.Path)
	if path == "/" {
		return ""
	}
	return inferProviderFromPath(path)
}

func deliveryKey(workspaceID, provider, deliveryID string) string {
	return workspaceID + "|" + provider + "|" + deliveryID
}

func coalesceObjectKey(req WebhookEnvelopeRequest) string {
	if req.WorkspaceID == "" || req.Provider == "" {
		return ""
	}
	objectID := strings.TrimSpace(toString(req.Payload["providerObjectId"]))
	if objectID == "" {
		objectID = strings.TrimSpace(toString(req.Payload["objectId"]))
	}
	if objectID != "" {
		return req.WorkspaceID + "|" + req.Provider + "|object:" + objectID
	}
	rawPath := strings.TrimSpace(toString(req.Payload["path"]))
	path, ok := canonicalProviderEnvelopePath(req.Provider, rawPath)
	if !ok {
		return ""
	}
	if path != "/" {
		return req.WorkspaceID + "|" + req.Provider + "|path:" + path
	}
	return ""
}

func withinCoalesceWindow(existingReceivedAt, incomingReceivedAt string, window time.Duration) bool {
	if window <= 0 {
		return true
	}
	existingTS, err := time.Parse(time.RFC3339Nano, existingReceivedAt)
	if err != nil {
		return false
	}
	incomingTS, err := time.Parse(time.RFC3339Nano, incomingReceivedAt)
	if err != nil {
		return false
	}
	if incomingTS.Before(existingTS) {
		return false
	}
	return incomingTS.Sub(existingTS) <= window
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func normalizeProperties(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, v := range in {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		out[key] = strings.TrimSpace(v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := map[string]struct{}{}
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

func normalizeSemantics(in FileSemantics) FileSemantics {
	out := FileSemantics{
		Properties:  normalizeProperties(in.Properties),
		Relations:   normalizeStringSlice(in.Relations),
		Permissions: normalizeStringSlice(in.Permissions),
		Comments:    normalizeStringSlice(in.Comments),
	}
	return out
}

func isZeroSemantics(in FileSemantics) bool {
	return len(in.Properties) == 0 &&
		len(in.Relations) == 0 &&
		len(in.Permissions) == 0 &&
		len(in.Comments) == 0
}

func stringSliceContains(values []string, needle string) bool {
	needle = strings.TrimSpace(needle)
	if needle == "" {
		return false
	}
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}

func propertiesMatch(actual map[string]string, expected map[string]string) bool {
	if len(expected) == 0 {
		return true
	}
	for key, value := range expected {
		if actual == nil {
			return false
		}
		if actual[key] != value {
			return false
		}
	}
	return true
}

func truncatePreview(content string) string {
	if len(content) <= 4000 {
		return content
	}
	return content[:4000]
}

func providerObjectKey(provider, objectID string) string {
	if provider == "" {
		return objectID
	}
	return provider + "|" + objectID
}

func normalizeFailureCode(errText string) string {
	normalized := strings.ToLower(strings.TrimSpace(errText))
	if normalized == "" {
		return "unknown"
	}
	switch {
	case strings.Contains(normalized, "429"), strings.Contains(normalized, "rate limit"), strings.Contains(normalized, "rate_limited"):
		return "rate_limited"
	case strings.Contains(normalized, "timeout"), strings.Contains(normalized, "timed out"), strings.Contains(normalized, "deadline exceeded"):
		return "timeout"
	case strings.Contains(normalized, "401"), strings.Contains(normalized, "unauthorized"):
		return "unauthorized"
	case strings.Contains(normalized, "403"), strings.Contains(normalized, "forbidden"):
		return "forbidden"
	case strings.Contains(normalized, "404"), strings.Contains(normalized, "not found"):
		return "not_found"
	case strings.Contains(normalized, "409"), strings.Contains(normalized, "conflict"):
		return "conflict"
	case strings.Contains(normalized, "500"), strings.Contains(normalized, "502"), strings.Contains(normalized, "503"), strings.Contains(normalized, "504"), strings.Contains(normalized, "internal server"):
		return "provider_unavailable"
	default:
		return "unknown"
	}
}

func normalizeEncoding(raw string) (string, error) {
	encoding := strings.ToLower(strings.TrimSpace(raw))
	switch encoding {
	case "", "utf-8", "utf8":
		return "", nil
	case "base64":
		return "base64", nil
	default:
		return "", ErrInvalidInput
	}
}

func validateEncodedContent(content, encoding string) error {
	if encoding != "base64" {
		return nil
	}
	if _, err := base64.StdEncoding.DecodeString(content); err == nil {
		return nil
	}
	if _, err := base64.RawStdEncoding.DecodeString(content); err == nil {
		return nil
	}
	return ErrInvalidInput
}

func contentHashForFile(file File) string {
	return contentHashForEncodedContent(file.Content, file.Encoding)
}

func contentHashForEncodedContent(content, encoding string) string {
	data := []byte(content)
	if normalizeEncodingForHash(encoding) == "base64" {
		if decoded, err := base64.StdEncoding.DecodeString(content); err == nil {
			data = decoded
		} else if decoded, err := base64.RawStdEncoding.DecodeString(content); err == nil {
			data = decoded
		}
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func storedContentHashForFile(file File) string {
	if strings.TrimSpace(file.ContentHash) != "" {
		return file.ContentHash
	}
	return contentHashForFile(file)
}

func ensureStoredContentHash(file File) File {
	if strings.TrimSpace(file.ContentHash) == "" {
		file.ContentHash = contentHashForFile(file)
	}
	return file
}

func normalizeEncodingForHash(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "base64":
		return "base64"
	default:
		return ""
	}
}

func providerWatermarkKey(provider string, action ApplyAction) string {
	if action.ProviderObjectID != "" {
		return "object:" + providerObjectKey(provider, action.ProviderObjectID)
	}
	path := normalizePath(action.Path)
	if path != "/" {
		return "path:" + provider + "|" + path
	}
	return ""
}

func (s *Store) isStaleProviderActionLocked(ws *workspaceState, provider string, action ApplyAction, receivedAtRaw string) bool {
	if ws == nil {
		return false
	}
	key := providerWatermarkKey(provider, action)
	if key == "" {
		return false
	}
	receivedAt, err := time.Parse(time.RFC3339Nano, receivedAtRaw)
	if err != nil {
		return false
	}
	if ws.ProviderWatermarks == nil {
		ws.ProviderWatermarks = map[string]string{}
	}
	if watermarkRaw, ok := ws.ProviderWatermarks[key]; ok {
		watermark, err := time.Parse(time.RFC3339Nano, watermarkRaw)
		if err == nil && receivedAt.Before(watermark) {
			return true
		}
	}
	ws.ProviderWatermarks[key] = receivedAt.Format(time.RFC3339Nano)
	return false
}

func operationIDSeq(opID string) int64 {
	if !strings.HasPrefix(opID, "op_") {
		return -1
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(opID, "op_"), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

func writebackActionFromEventType(eventType string) WritebackActionType {
	if eventType == "file.deleted" {
		return WritebackActionFileDelete
	}
	return WritebackActionFileUpsert
}

func (s *Store) recordSuppressionLocked(workspaceID, provider, opID, correlationID string, now time.Time) {
	if s.suppressionWindow <= 0 || workspaceID == "" || provider == "" {
		return
	}
	s.pruneSuppressionsLocked(now)
	expiresAt := now.Add(s.suppressionWindow)
	if opID != "" {
		s.suppressions[suppressionKey(workspaceID, provider, "op:"+opID)] = expiresAt
	}
	if correlationID != "" {
		s.suppressions[suppressionKey(workspaceID, provider, "corr:"+correlationID)] = expiresAt
	}
}

func (s *Store) shouldSuppressEnvelopeLocked(req WebhookEnvelopeRequest, now time.Time) bool {
	if s.suppressionWindow <= 0 {
		return false
	}
	origin := strings.ToLower(strings.TrimSpace(toString(req.Payload["origin"])))
	if origin != "relayfile" {
		return false
	}
	s.pruneSuppressionsLocked(now)
	markers := make([]string, 0, 3)
	if opID := strings.TrimSpace(toString(req.Payload["opId"])); opID != "" {
		markers = append(markers, "op:"+opID)
	}
	if payloadCorr := strings.TrimSpace(toString(req.Payload["correlationId"])); payloadCorr != "" {
		markers = append(markers, "corr:"+payloadCorr)
	}
	if req.CorrelationID != "" {
		markers = append(markers, "corr:"+strings.TrimSpace(req.CorrelationID))
	}
	for _, marker := range markers {
		key := suppressionKey(req.WorkspaceID, req.Provider, marker)
		if expiresAt, ok := s.suppressions[key]; ok {
			if now.Before(expiresAt) {
				return true
			}
			delete(s.suppressions, key)
		}
	}
	return false
}

func (s *Store) pruneSuppressionsLocked(now time.Time) {
	for key, expiresAt := range s.suppressions {
		if !now.Before(expiresAt) {
			delete(s.suppressions, key)
		}
	}
}

func suppressionKey(workspaceID, provider, marker string) string {
	return workspaceID + "|" + provider + "|" + marker
}

func applyIngressDelta(current uint64, delta int64) uint64 {
	if delta >= 0 {
		return current + uint64(delta)
	}
	dec := uint64(-delta)
	if current < dec {
		return 0
	}
	return current - dec
}

func (s *Store) adjustIngressCountsLocked(workspaceID, provider string, acceptedDelta, droppedDelta, dedupedDelta, coalescedDelta, suppressedDelta, staleDelta int64) {
	counter := s.ingressByWS[workspaceID]
	counter.AcceptedTotal = applyIngressDelta(counter.AcceptedTotal, acceptedDelta)
	counter.DroppedTotal = applyIngressDelta(counter.DroppedTotal, droppedDelta)
	counter.DedupedTotal = applyIngressDelta(counter.DedupedTotal, dedupedDelta)
	counter.CoalescedTotal = applyIngressDelta(counter.CoalescedTotal, coalescedDelta)
	counter.SuppressedTotal = applyIngressDelta(counter.SuppressedTotal, suppressedDelta)
	counter.StaleTotal = applyIngressDelta(counter.StaleTotal, staleDelta)
	if provider != "" {
		if counter.ByProvider == nil {
			counter.ByProvider = map[string]providerIngressCounter{}
		}
		providerCounter := counter.ByProvider[provider]
		providerCounter.AcceptedTotal = applyIngressDelta(providerCounter.AcceptedTotal, acceptedDelta)
		providerCounter.DroppedTotal = applyIngressDelta(providerCounter.DroppedTotal, droppedDelta)
		providerCounter.DedupedTotal = applyIngressDelta(providerCounter.DedupedTotal, dedupedDelta)
		providerCounter.CoalescedTotal = applyIngressDelta(providerCounter.CoalescedTotal, coalescedDelta)
		providerCounter.SuppressedTotal = applyIngressDelta(providerCounter.SuppressedTotal, suppressedDelta)
		providerCounter.StaleTotal = applyIngressDelta(providerCounter.StaleTotal, staleDelta)
		counter.ByProvider[provider] = providerCounter
	}
	s.ingressByWS[workspaceID] = counter
}

func (s *Store) clearCoalesceIndexLocked(req WebhookEnvelopeRequest, envelopeID string) {
	key := coalesceObjectKey(req)
	if key == "" {
		return
	}
	if currentID, ok := s.coalesceIndex[key]; ok && currentID == envelopeID {
		delete(s.coalesceIndex, key)
	}
}

func (s *Store) rebuildCoalesceIndexLocked() {
	s.coalesceIndex = map[string]string{}
	latestByKey := map[string]struct {
		id         string
		receivedAt time.Time
		hasTime    bool
	}{}
	for envelopeID, req := range s.envelopesByID {
		if s.processedEnvs[envelopeID] {
			continue
		}
		key := coalesceObjectKey(req)
		if key == "" {
			continue
		}
		receivedAt, parseErr := time.Parse(time.RFC3339Nano, req.ReceivedAt)
		candidate := struct {
			id         string
			receivedAt time.Time
			hasTime    bool
		}{
			id:         envelopeID,
			receivedAt: receivedAt,
			hasTime:    parseErr == nil,
		}
		current, exists := latestByKey[key]
		if !exists {
			latestByKey[key] = candidate
			continue
		}
		switch {
		case candidate.hasTime && !current.hasTime:
			latestByKey[key] = candidate
		case candidate.hasTime && current.hasTime && candidate.receivedAt.After(current.receivedAt):
			latestByKey[key] = candidate
		case candidate.hasTime == current.hasTime && candidate.receivedAt.Equal(current.receivedAt) && candidate.id > current.id:
			latestByKey[key] = candidate
		}
	}
	for key, candidate := range latestByKey {
		s.coalesceIndex[key] = candidate.id
	}
}

func (s *Store) workspaceIDForStateLocked(target *workspaceState) string {
	for wsID, candidate := range s.workspaces {
		if candidate == target {
			return wsID
		}
	}
	return ""
}

func (s *Store) appendWorkspaceEventLocked(workspaceID string, ws *workspaceState, event Event) {
	if ws == nil {
		return
	}
	ws.Events = append(ws.Events, event)
	if event.ACLPermissions != nil {
		if ws.ACLPermissionsByEvent == nil {
			ws.ACLPermissionsByEvent = map[string][]string{}
		}
		ws.ACLPermissionsByEvent[event.EventID] = snapshotACLPermissions(event.ACLPermissions)
	}
	s.publishEvent(workspaceID, event)
}

func (s *Store) publishEvent(workspaceID string, event Event) {
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID == "" {
		return
	}
	s.subscriberMu.RLock()
	subscribers := s.subscribers[workspaceID]
	if len(subscribers) == 0 {
		s.subscriberMu.RUnlock()
		return
	}
	targets := make([]*eventSubscriber, 0, len(subscribers))
	for _, subscriber := range subscribers {
		targets = append(targets, subscriber)
	}
	s.subscriberMu.RUnlock()
	for _, subscriber := range targets {
		if subscriber == nil {
			continue
		}
		if subscriber.overflow == nil {
			// Preserve Subscribe's historical best-effort behavior for
			// in-process consumers that did not opt into recovery signaling.
			select {
			case subscriber.events <- event:
			default:
			}
			continue
		}
		if subscriber.overflowed.Load() {
			continue
		}
		select {
		case subscriber.events <- event:
		default:
			if subscriber.overflowed.CompareAndSwap(false, true) && subscriber.overflow != nil {
				subscriber.overflow <- struct{}{}
			}
		}
	}
}

func (s *Store) pruneProcessedEnvelopesLocked() {
	if s.maxStoredEnvelopes <= 0 {
		return
	}
	if len(s.envelopesByID) <= s.maxStoredEnvelopes {
		return
	}

	type candidate struct {
		id         string
		receivedAt time.Time
	}
	candidates := make([]candidate, 0, len(s.envelopesByID))
	for envelopeID, req := range s.envelopesByID {
		if !s.processedEnvs[envelopeID] {
			continue
		}
		if _, isDead := s.deadLetters[envelopeID]; isDead {
			continue
		}
		ts, _ := time.Parse(time.RFC3339Nano, req.ReceivedAt)
		candidates = append(candidates, candidate{id: envelopeID, receivedAt: ts})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].receivedAt.Equal(candidates[j].receivedAt) {
			return candidates[i].id < candidates[j].id
		}
		if candidates[i].receivedAt.IsZero() {
			return true
		}
		if candidates[j].receivedAt.IsZero() {
			return false
		}
		return candidates[i].receivedAt.Before(candidates[j].receivedAt)
	})

	for _, item := range candidates {
		if len(s.envelopesByID) <= s.maxStoredEnvelopes {
			return
		}
		req, ok := s.envelopesByID[item.id]
		if !ok {
			continue
		}
		s.clearCoalesceIndexLocked(req, item.id)
		delete(s.envelopesByID, item.id)
		delete(s.processedEnvs, item.id)
		delete(s.envelopeAttempts, item.id)
		delete(s.envelopeNextAttempt, item.id)
		key := deliveryKey(req.WorkspaceID, req.Provider, req.DeliveryID)
		if existingID, ok := s.deliveryIndex[key]; ok && existingID == item.id {
			delete(s.deliveryIndex, key)
		}
	}
}
