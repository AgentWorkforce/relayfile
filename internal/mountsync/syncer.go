package mountsync

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/agentworkforce/relayfile/internal/digest"
	"github.com/agentworkforce/relayfile/internal/jitter"
	"github.com/agentworkforce/relayfile/internal/mountscope"
	"github.com/agentworkforce/relayfile/internal/mountstate"
	"github.com/agentworkforce/relayfile/internal/relayfile"
	"github.com/agentworkforce/relayfile/internal/safefs"
	"github.com/fsnotify/fsnotify"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

var ErrConflict = errors.New("revision conflict")

var (
	ErrCheckpointConcurrentMutation = errors.New("local workspace changed while checkpoint seal was being created")
	ErrCheckpointUnmanagedRoot      = errors.New("checkpoint sealing requires an existing managed Relayfile mount")
	ErrCheckpointNonConverged       = errors.New("local and durable Relayfile state did not converge")
	checkpointSessionPattern        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$`)
	checkpointRevisionPattern       = regexp.MustCompile(`^(?:0|rev_[0-9]+)$`)
	checkpointEventCursorPattern    = regexp.MustCompile(`^(?:0|evt_[0-9]+|upstream:v1:[A-Za-z0-9._:\-]{1,500})$`)
	mountCorrelationIDPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{7,127}$`)
)

var sensitiveLogQueryValue = regexp.MustCompile(`(?i)([?&](?:token|access_token|api_key)=)[^&#\s"']*`)

// ErrSchemaValidation is returned when the cloud rejects a writeback because
// the body fails the adapter's declared schema (contract §8.2). The CLI
// quarantines the offending local file and restores the prior remote
// version instead of treating the failure as a fatal sync error.
var ErrSchemaValidation = errors.New("schema validation failed")

// ErrMalformedPagination is returned when a paginated feed reports a non-empty
// cursor that does not advance pagination. The mount fails closed instead of
// retrying the same page until its reconcile context expires.
var ErrMalformedPagination = errors.New("malformed pagination")

// ErrSymlinkUnsupported is returned before a local symlink is uploaded when
// the remote endpoint has not explicitly advertised the symlink-v1 contract.
// This prevents older servers from silently treating the link as an empty
// regular file after ignoring the additive type/target fields.
var ErrSymlinkUnsupported = errors.New("relayfile server does not support symlink-v1")

const (
	remoteTypeFile    = "file"
	remoteTypeSymlink = "symlink"
)

// SchemaValidationError carries the per-file schema-violation message the
// cloud emits alongside `400 schema_validation_failed`.
type SchemaValidationError struct {
	Path    string
	Message string
}

func (e *SchemaValidationError) Error() string {
	if e == nil || strings.TrimSpace(e.Message) == "" {
		return fmt.Sprintf("schema validation failed for %s", e.Path)
	}
	return fmt.Sprintf("schema validation failed for %s: %s", e.Path, e.Message)
}

func (e *SchemaValidationError) Is(target error) bool {
	return target == ErrSchemaValidation
}

const defaultBulkFlushThreshold = 256

// The WebSocket server may inline file payloads up to 1 MiB. nhooyr's client
// default is only 32 KiB, which would disconnect real-time mounts whenever a
// larger inline event (including cursor catch-up) arrived. A 1 MiB inline file
// can expand to six bytes per source byte when encoding/json escapes control or
// HTML-sensitive characters. Leave envelope headroom while retaining a finite
// defensive bound.
const maxWebSocketMessageBytes int64 = 8 << 20

// The socket read pump is intentionally decoupled from materialization. A
// synchronized agent fleet can emit hundreds of events in one save burst; if
// the client stops reading while it atomically writes every file and rewrites
// its complete state document, the server's bounded live subscription can
// overflow even though the mount is otherwise healthy.
const (
	webSocketApplyQueueSize       = 4096
	webSocketCheckpointBatchSize  = 64
	webSocketCheckpointQuietTime  = 5 * time.Millisecond
	localWriteCheckpointQuietTime = 25 * time.Millisecond
	localWriteCheckpointMaxWait   = 250 * time.Millisecond
)

const (
	mountWritebackCreateDraftContentIdentityKind       = "mount-writeback-create-draft"
	mountWritebackCreateDraftContentIdentityTTLSeconds = 2592000
)

// defaultFullPullEvery is the default cadence for the "trust but verify"
// periodic full tree pull that runs from the incremental path. The cycle gate
// is paired with defaultFullPullMinInterval, so the default can run at most
// once per 24 hours even though 20 quiet cycles elapse much sooner. This is the
// safety net for cloud-side revision reuse: even when the events feed says
// "nothing changed at rev_X," the audit eventually re-exports the tree and lets
// applyRemoteFile re-hash and overwrite drift between the daemon's tracked.Hash
// and the actual remote content.
const defaultFullPullEvery = 20

// Bootstrap / cursor timeout defaults. The bootstrap default is the
// "unbounded while making progress" sentinel (<=0): the heavy full-tree
// pull is allowed to run as long as it keeps applying files within
// defaultBootstrapIdleTimeout. The cursor resolution gets its own short
// independent deadline so it can never hang an otherwise healthy cycle.
const (
	defaultBootstrapTimeout     = 0 * time.Second
	defaultBootstrapIdleTimeout = 90 * time.Second
	// defaultBootstrapMaxFilesPerCycle keeps the resumable tree fallback from
	// monopolizing disk and network indefinitely. Atomic exports have separate
	// response-size and timeout bounds; the tree traversal persists its cursor
	// and resumes on the next poll cycle.
	defaultBootstrapMaxFilesPerCycle = 2000
	// bootstrapCheckpointFiles is deliberately smaller than a server tree
	// page (currently up to 1000 entries). Each batch is applied and persisted
	// before the next batch starts, so a process deadline cannot repeatedly
	// discard an otherwise-successful prefix of one slow page. This is a
	// checkpoint granularity, not a workload limit: the same cycle continues
	// reading the already-fetched page until its file budget is exhausted.
	bootstrapCheckpointFiles = 32
	// defaultBootstrapMaxDirectories bounds the number of distinct directory
	// checkpoints a bounded-tree bootstrap may discover. The queue is
	// de-duplicated, so exceeding this limit indicates either a pathologically
	// broad workspace or a server namespace that expands cyclically through
	// ever-new paths. Both require operator action rather than unbounded growth.
	defaultBootstrapMaxDirectories = 50000
	// defaultFullPullMinInterval rate-limits the expensive trust-but-verify
	// audit. Incremental events remain the normal reconciliation path.
	defaultFullPullMinInterval = 24 * time.Hour
	// defaultBootstrapStallCycles is the maximum number of consecutive
	// bootstrap cycles allowed to leave the persisted traversal checkpoint
	// unchanged. It turns a permanently failing resume point into an explicit
	// operator-visible failure instead of silently retrying forever.
	defaultBootstrapStallCycles = 20
	defaultCursorTimeout        = 60 * time.Second
	// defaultExportTimeout bounds the single atomic full-tree export so a slow
	// or 429-contended export yields to the resumable pullRemoteFullTree BEFORE
	// the no-progress bootstrap watchdog (defaultBootstrapIdleTimeout) cancels
	// the whole bootstrap. ExportFiles reports NO incremental progress until
	// its whole body returns, so without this bound a doomed export can burn
	// the entire watchdog window and be cancelled with zero files applied —
	// and, having no resume cursor, restart from scratch every cycle (the
	// #1499/#1516 non-convergence loop). Must stay strictly under
	// defaultBootstrapIdleTimeout.
	defaultExportTimeout = 45 * time.Second
	// defaultGithubTarSeedTimeout bounds the retained GitHub archive seed with
	// its own deadline. The seed performs several reads and then one atomic tar
	// download without reporting applied-file progress; if it consumes the
	// outer bootstrap idle window, the resumable tree fallback never gets a
	// live parent context in the same cycle. Agent37 raises the outer idle
	// window to 240s, leaving two minutes for the fallback to establish and
	// persist its first checkpoint when this 120s seed deadline fires.
	defaultGithubTarSeedTimeout = 120 * time.Second
	// defaultOutboxFlushTimeout bounds a durable writeback/outbox flush with
	// its OWN deadline derived from rootCtx (see outboxContext), independent of
	// the tiny per-cycle RELAYFILE_MOUNT_TIMEOUT. A small outbound write (e.g. a
	// Slack reply draft) must not share — and be starved by — the same 15s
	// budget as a full-tree mirror pull on a large workspace; when it does, the
	// write sits in the outbox retrying across cycles for minutes (the
	// churn-digest "context deadline exceeded" / late-reply failure mode). This
	// mirrors bootstrapContext's "derive from rootCtx, not the per-cycle ctx".
	defaultOutboxFlushTimeout         = 60 * time.Second
	defaultIncrementalReadNotReadyTTL = 5 * time.Minute
	defaultCursorResolutionAttempts   = 3
	defaultCursorRetryBaseDelay       = 250 * time.Millisecond
	defaultBootstrapReadWorkers       = 4
	// Bulk bootstrap reads deliberately match the tree checkpoint size. One
	// request therefore replaces at most 32 point reads without creating a new
	// unbounded response surface. The decoded aggregate stays below 32 MiB and
	// the JSON envelope is capped separately because base64 and JSON escaping
	// can make the wire body larger than the decoded files.
	defaultBulkReadMaxFiles       = 32
	defaultBulkReadMaxBytes int64 = 32 << 20
	// Base64 expands binary content by 4/3. Keep enough wire headroom for an
	// exact 64 MiB decoded file plus JSON framing.
	defaultBulkReadMaxWireBytes     int64 = 96 << 20
	defaultBulkReadMaxPathBytes           = 4096
	defaultBulkReadMaxPathsBytes          = 32 << 10
	defaultBulkReadMaxRequestBytes  int64 = 64 << 10
	defaultIncrementalReadWorkers         = 4
	defaultReceiptSettlementWorkers       = 16
	// fullTreeTraversalDepth bounds each tree request so the client can see and
	// prune a reserved .relay directory before the server reaches deep
	// outbox/acked/mountcmd_* leaves. Depth 3 also covers the common Slack
	// channels/<id>/messages frontier in one request, avoiding one network
	// round trip per message directory.
	fullTreeTraversalDepth           = 3
	defaultIncrementalEventPageLimit = 50
	defaultRetryAfterMaxDelay        = 60 * time.Second
	defaultWebSocketReconnectBase    = 1 * time.Second
	defaultWebSocketReconnectMax     = 60 * time.Second
	defaultWebSocketReconnectJitter  = 200 * time.Millisecond
	defaultWebSocketPingEvery        = 10 * time.Second
	// A same-path remote event must not advance the durable cursor while a
	// local CAS write/delete is unresolved. The event loop waits briefly for
	// the upload acknowledgement or conflict recovery, then reconnects from the
	// last durable cursor if the mutation is still pending.
	webSocketLocalMutationWait       = 2 * time.Second
	DefaultWebSocketMaintenanceEvery = 1 * time.Second
)

// resolveDurationEnv returns the option value if non-zero, else parses the
// named env var, else falls back to def. A negative option/env keeps its
// (possibly sentinel) value.
func resolveDurationEnv(opt time.Duration, env string, def time.Duration, logger Logger) time.Duration {
	if opt != 0 {
		return opt
	}
	if raw := strings.TrimSpace(os.Getenv(env)); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil {
			return parsed
		} else if logger != nil {
			logger.Printf("ignoring invalid %s=%q: %v", env, raw, err)
		}
	}
	return def
}

// resolveBootstrapStallCycles returns the explicit option when set, otherwise
// RELAYFILE_BOOTSTRAP_STALL_CYCLES, otherwise the default. A non-positive
// value is invalid because the guard must remain a bounded hard stop.
func resolveBootstrapStallCycles(opt int, logger Logger) int {
	if opt > 0 {
		return opt
	}
	if opt < 0 && logger != nil {
		logger.Printf("ignoring invalid BootstrapStallCycles=%d; using env/default", opt)
	}
	const env = "RELAYFILE_BOOTSTRAP_STALL_CYCLES"
	if raw := strings.TrimSpace(os.Getenv(env)); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			return parsed
		} else if logger != nil {
			logger.Printf("ignoring invalid %s=%q; expected a positive integer", env, raw)
		}
	}
	return defaultBootstrapStallCycles
}

func resolveBootstrapMaxFilesPerCycle(opt int, logger Logger) int {
	if opt != 0 {
		return opt
	}
	const env = "RELAYFILE_BOOTSTRAP_MAX_FILES_PER_CYCLE"
	if raw := strings.TrimSpace(os.Getenv(env)); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed != 0 {
			return parsed
		} else if logger != nil {
			logger.Printf("ignoring invalid %s=%q; expected a non-zero integer", env, raw)
		}
	}
	return defaultBootstrapMaxFilesPerCycle
}

func resolveBootstrapMaxDirectories(opt int, logger Logger) int {
	if opt > 0 {
		return opt
	}
	if opt < 0 && logger != nil {
		logger.Printf("ignoring invalid BootstrapMaxDirectories=%d; using env/default", opt)
	}
	const env = "RELAYFILE_BOOTSTRAP_MAX_DIRECTORIES"
	if raw := strings.TrimSpace(os.Getenv(env)); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			return parsed
		} else if logger != nil {
			logger.Printf("ignoring invalid %s=%q; expected a positive integer", env, raw)
		}
	}
	return defaultBootstrapMaxDirectories
}

var providerLayoutAliasSegments = []string{
	"by-title",
	"by-id",
	"by-edited",
	"by-name",
	"by-state",
}

type ConflictError struct {
	Path string
}

func (e *ConflictError) Error() string {
	if e.Path == "" {
		return "revision conflict"
	}
	return fmt.Sprintf("revision conflict for %s", e.Path)
}

func (e *ConflictError) Is(target error) bool {
	return target == ErrConflict
}

type HTTPError struct {
	StatusCode int
	Code       string
	Message    string
	Action     string
	Reason     string
}

func (e *HTTPError) Error() string {
	reason := ""
	if e.Reason != "" {
		reason = " (reason: " + e.Reason + ")"
	}
	if e.Code != "" {
		return fmt.Sprintf("http %d %s: %s%s", e.StatusCode, e.Code, e.Message, reason)
	}
	return fmt.Sprintf("http %d: %s%s", e.StatusCode, e.Message, reason)
}

// MalformedPaginationError reports a server response that cannot make a
// pagination walk advance. Cursor values are included so operators can
// identify the broken response and repair the server or upgrade the backend.
type MalformedPaginationError struct {
	Feed       string
	Cursor     string
	NextCursor string
	Reason     string
}

func (e *MalformedPaginationError) Error() string {
	if e == nil {
		return ErrMalformedPagination.Error()
	}
	feed := strings.TrimSpace(e.Feed)
	if feed == "" {
		feed = "events"
	}
	reason := strings.TrimSpace(e.Reason)
	if reason == "" {
		reason = "next cursor did not advance"
	}
	return fmt.Sprintf(
		"malformed %s pagination: %s (cursor %q, next cursor %q); server must return a new cursor or null",
		feed,
		reason,
		strings.TrimSpace(e.Cursor),
		strings.TrimSpace(e.NextCursor),
	)
}

func (e *MalformedPaginationError) Is(target error) bool {
	return target == ErrMalformedPagination
}

// isCursorExpired is the explicit server recovery contract for an event
// cursor that has aged out of the retention window. The action is carried so
// clients can distinguish this from another future 410; older servers that
// omit it are accepted when the stable error code is present.
func isCursorExpired(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) &&
		httpErr.StatusCode == http.StatusGone &&
		strings.EqualFold(strings.TrimSpace(httpErr.Code), "cursor_expired") &&
		(strings.TrimSpace(httpErr.Action) == "" ||
			strings.EqualFold(strings.TrimSpace(httpErr.Action), "full_resync"))
}

type IncrementalReadNotReadyError struct {
	Path       string
	StatusCode int
	Code       string
	Message    string
}

func (e *IncrementalReadNotReadyError) Error() string {
	message := strings.TrimSpace(e.Message)
	if message == "" {
		message = "not readable yet"
	}
	return fmt.Sprintf("changed event for %s is not readable yet: %s", normalizeRemotePath(e.Path), message)
}

// BootstrapStalledError reports that a resumable bootstrap has retried the
// same persisted checkpoint too many times. It is deliberately a typed error
// so callers can distinguish an operator-actionable hard stop from a normal
// transient cloud failure.
type BootstrapStalledError struct {
	Cycles             int
	Limit              int
	Path               string
	Cursor             string
	PageOffset         int
	DirectoriesPending int
	Cause              error
}

func (e *BootstrapStalledError) Error() string {
	message := fmt.Sprintf(
		"bootstrap stalled for %d consecutive checkpoint-stable cycles (limit %d, path %q, page cursor %q, page offset %d, %d directories pending)",
		e.Cycles,
		e.Limit,
		normalizeRemotePath(e.Path),
		e.Cursor,
		e.PageOffset,
		e.DirectoriesPending,
	)
	if e.Cause != nil {
		return message + ": " + e.Cause.Error()
	}
	return message
}

func (e *BootstrapStalledError) Unwrap() error { return e.Cause }

// BootstrapTraversalLimitError is a terminal bootstrap failure raised before
// a pathological/cyclic namespace can grow the persisted directory frontier
// without bound. Raising RELAYFILE_BOOTSTRAP_MAX_DIRECTORIES after inspecting
// and fixing the named subtree deliberately re-arms the saved checkpoint.
type BootstrapTraversalLimitError struct {
	Path                  string
	DirectoriesDiscovered int
	Limit                 int
}

func (e *BootstrapTraversalLimitError) Error() string {
	return fmt.Sprintf(
		"bootstrap directory traversal limit reached at %q (%d distinct directories discovered, limit %d); inspect the subtree for cyclic/expanding aliases, then raise RELAYFILE_BOOTSTRAP_MAX_DIRECTORIES to resume the persisted checkpoint",
		normalizeRemotePath(e.Path),
		e.DirectoriesDiscovered,
		e.Limit,
	)
}

// EmptyRemoteTreeError distinguishes an unverified empty source tree (or a
// listing contradicting its advertised total) from a successfully empty mount.
// It remains retryable: provider materialization can finish on a later cycle.
type EmptyRemoteTreeError struct {
	Path          string
	ExpectedFiles int
}

func (e *EmptyRemoteTreeError) Error() string {
	if e.ExpectedFiles > 0 {
		return fmt.Sprintf("empty remote tree at %q: listing advertised %d files but traversal returned none; check provider sync/materialization and retry", e.Path, e.ExpectedFiles)
	}
	return fmt.Sprintf("empty remote tree at %q: GitHub source materialization is unverified; check provider sync and clone import before retrying (an empty listing does not prove the upstream repository is empty)", e.Path)
}

// IsBootstrapTerminalError identifies bootstrap failures that polling runners
// must return instead of treating as one more retryable cycle failure.
func IsBootstrapTerminalError(err error) bool {
	var stalled *BootstrapStalledError
	if errors.As(err, &stalled) {
		return true
	}
	var traversalLimit *BootstrapTraversalLimitError
	return errors.As(err, &traversalLimit)
}

type TreeEntry struct {
	Path        string `json:"path"`
	Type        string `json:"type"`
	Target      string `json:"target,omitempty"`
	Mode        uint32 `json:"mode,omitempty"`
	Revision    string `json:"revision"`
	ContentHash string `json:"contentHash,omitempty"`
	Size        int64  `json:"size,omitempty"`
	Encoding    string `json:"encoding,omitempty"`
}

type TreeResponse struct {
	Path       string      `json:"path"`
	Entries    []TreeEntry `json:"entries"`
	NextCursor *string     `json:"nextCursor"`
	TotalFiles int         `json:"totalFiles,omitempty"`
}

type FilesystemEvent struct {
	EventID      string             `json:"eventId"`
	Type         string             `json:"type"`
	Path         string             `json:"path"`
	Revision     string             `json:"revision"`
	ContentHash  string             `json:"contentHash,omitempty"`
	Provider     string             `json:"provider,omitempty"`
	Timestamp    string             `json:"timestamp,omitempty"`
	TypeMetadata *entryTypeMetadata `json:"typeMetadata,omitempty"`
}

type entryTypeMetadata struct {
	Type   string `json:"type,omitempty"`
	Target string `json:"target,omitempty"`
	Mode   uint32 `json:"mode,omitempty"`
}

type EventFeed struct {
	Events     []FilesystemEvent `json:"events"`
	NextCursor *string           `json:"nextCursor"`
}

type RemoteFile struct {
	Path        string `json:"path"`
	Type        string `json:"type,omitempty"`
	Target      string `json:"target,omitempty"`
	Mode        uint32 `json:"mode,omitempty"`
	Revision    string `json:"revision"`
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
	Encoding    string `json:"encoding,omitempty"`
	ContentHash string `json:"contentHash,omitempty"`
	// Semantics carries structured file semantics — for `.relayfile.acl`
	// markers this is the authoritative permissions list, which the Content
	// field may not contain.
	Semantics *RemoteFileSemantics `json:"semantics,omitempty"`
}

type RemoteFileSemantics struct {
	Permissions []string `json:"permissions,omitempty"`
}

type BulkReadFileError struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type BulkReadFileResult struct {
	Path        string             `json:"path"`
	Type        string             `json:"type,omitempty"`
	Target      string             `json:"target,omitempty"`
	Mode        uint32             `json:"mode,omitempty"`
	Revision    string             `json:"revision,omitempty"`
	ContentType string             `json:"contentType,omitempty"`
	Content     string             `json:"content,omitempty"`
	Encoding    string             `json:"encoding,omitempty"`
	ContentHash string             `json:"contentHash,omitempty"`
	Error       *BulkReadFileError `json:"error,omitempty"`
	// ContentPresent and ContentTypePresent let in-process bulk-read clients
	// distinguish an explicitly empty field from an omitted field. JSON wire
	// responses populate these automatically in UnmarshalJSON.
	ContentPresent     bool `json:"-"`
	ContentTypePresent bool `json:"-"`
	contentPresent     bool
	contentTypePresent bool
}

// UnmarshalJSON tracks presence separately from value so an explicitly empty
// content/contentType is valid while an omitted field is rejected.
func (r *BulkReadFileResult) UnmarshalJSON(data []byte) error {
	type wireResult BulkReadFileResult
	var decoded wireResult
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*r = BulkReadFileResult(decoded)
	if raw, ok := fields["content"]; ok {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return errors.New("bulk read content must not be null")
		}
		r.contentPresent = true
		r.ContentPresent = true
	}
	if raw, ok := fields["contentType"]; ok {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return errors.New("bulk read contentType must not be null")
		}
		r.contentTypePresent = true
		r.ContentTypePresent = true
	}
	return nil
}

type BulkReadResponse struct {
	Files []BulkReadFileResult `json:"files"`
}

type WriteResult struct {
	OpID           string `json:"opId,omitempty"`
	Status         string `json:"status,omitempty"`
	TargetRevision string `json:"targetRevision"`
	Writeback      struct {
		Provider string `json:"provider,omitempty"`
		State    string `json:"state,omitempty"`
	} `json:"writeback,omitempty"`
}

type RemoteClient interface {
	ListTree(ctx context.Context, workspaceID, path string, depth int, cursor string) (TreeResponse, error)
	ListEvents(ctx context.Context, workspaceID, provider, cursor string, limit int) (EventFeed, error)
	// LatestEventID returns the most recent event id for the workspace
	// (optionally filtered by provider) in a single round trip, using the
	// `direction=desc&limit=1` shape on /fs/events. Returns "" when the
	// workspace has no events. Implementations may return an HTTPError with
	// status 400 or 404 to signal that the server does not support the
	// descending-direction query; callers should treat that as a fallthrough
	// to the legacy page-walk.
	LatestEventID(ctx context.Context, workspaceID, provider string) (string, error)
	ReadFile(ctx context.Context, workspaceID, path string) (RemoteFile, error)
	WriteFile(ctx context.Context, workspaceID, path, baseRevision, contentType, content string) (WriteResult, error)
	WriteFilesBulk(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error)
	GetOperation(ctx context.Context, workspaceID, opID string) (OperationStatus, error)
	DeleteFile(ctx context.Context, workspaceID, path, baseRevision string) error
	// MergeFile requests a three-way merge instead of a whole-file overwrite.
	// Mount rollout uses it to reconcile a same-path conflict before falling
	// back to a conflict artifact. Every
	// error return means the same thing to the caller: "cannot merge, fall
	// back to materializeConflict." A *HTTPError's Code distinguishes why
	// ("merge_conflict", "merge_ineligible", "merge_base_unavailable") for
	// logging only — it never changes the fallback decision.
	MergeFile(ctx context.Context, workspaceID, path, strategy, baseRevision, baseContent, content, contentType string) (MergeResult, error)
}

// descendingEventClient is an optional extension used when a bootstrap needs
// the event cursor for one specific file. Implementations must honor
// newest-first pagination. Newer Relayfile servers support this directly,
// which lets the mount find a recently-written clone sentinel from the tip
// instead of walking the retained feed from its oldest page. Keep this
// optional so older/custom RemoteClient implementations remain
// source-compatible.
type descendingEventClient interface {
	ListEventsDescending(ctx context.Context, workspaceID, provider, cursor string, limit int) (EventFeed, error)
}

// bulkReadClient is optional so custom RemoteClient implementations and old
// servers remain source-compatible. The mount only falls back to ReadFile when
// the server explicitly answers 501 bulk_read_unsupported; ordinary 404s,
// overloads, resets, and malformed responses stay failures and are retried by
// the existing resumable bootstrap machinery.
type bulkReadClient interface {
	ReadFilesBulk(ctx context.Context, workspaceID string, paths []string) (BulkReadResponse, error)
}

// symlinkCapabilityClient is optional for legacy in-process clients. The HTTP
// client implements it by checking the server feature advertisement. A client
// that cannot prove support is rejected before a local symlink is dispatched.
type symlinkCapabilityClient interface {
	EnsureSymlinkSupport(ctx context.Context) error
}

type checkpointSealClient interface {
	IssueCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealRequest) (CheckpointSeal, error)
}

type checkpointSealVerifierClient interface {
	VerifyCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealVerifyRequest) (CheckpointSeal, error)
}

type checkpointSealHandbackClient interface {
	HandbackCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealHandbackRequest) (CheckpointSealOwnership, error)
}

type CheckpointAndSealOptions struct {
	SessionID  string
	Generation uint64
	TTLSeconds int
}

type CheckpointObservedState struct {
	Digest            string `json:"digest"`
	WorkspaceRevision string `json:"workspaceRevision"`
	EventCursor       string `json:"eventCursor"`
}

type CheckpointVerificationHealth struct {
	PendingWriteback     int  `json:"pendingWriteback"`
	Conflicts            int  `json:"conflicts"`
	OutboxPending        int  `json:"outboxPending"`
	OutboxNeedsAttention bool `json:"outboxNeedsAttention"`
}

type CheckpointVerification struct {
	Observed CheckpointObservedState      `json:"observed"`
	Health   CheckpointVerificationHealth `json:"health"`
}

// Merge strategy constants mirror the server's internal/relayfile package.
// They are duplicated here rather than imported to keep internal/mountsync
// free of a dependency on the store package.
const (
	MergeStrategyGoTopLevelFunctions = "go-top-level-functions-v1"
	MergeStrategyThreeWayLines       = "three-way-lines-v1"
)

// MergeResult mirrors internal/relayfile.MergeResponse.
type MergeResult struct {
	TargetRevision        string `json:"targetRevision"`
	Strategy              string `json:"strategy"`
	BaseRevision          string `json:"baseRevision"`
	MergedAgainstRevision string `json:"mergedAgainstRevision"`
}

type exportSnapshotClient interface {
	ExportFiles(ctx context.Context, workspaceID, path string) ([]RemoteFile, error)
}

type githubWorkingTreeTarClient interface {
	ExportGithubWorkingTreeTar(ctx context.Context, workspaceID string, seed GithubWorkingTreeSeedRequest) (GithubWorkingTreeTar, error)
}

type GithubWorkingTreeSeedRequest struct {
	Owner         string
	Repo          string
	PathPrefix    string
	HeadSHA       string
	SourceProfile string
	Gzip          bool
	SourceArchive bool
}

type GithubWorkingTreeTar struct {
	Body            io.ReadCloser
	ContentType     string
	StripComponents int
}

type LazyMaterializeClient interface {
	LazyMaterialize(ctx context.Context, workspaceID, owner, repo string) error
}

type HTTPClient struct {
	baseURL            string
	token              string
	mountCorrelationID string
	tokenMu            sync.RWMutex
	tokenRefreshMu     sync.RWMutex
	tokenRefreshFunc   AuthTokenRefreshFunc
	httpClient         *http.Client
	maxRetries         int
	baseDelay          time.Duration
	maxDelay           time.Duration
	httpStatusLogMu    sync.RWMutex
	httpStatusLogger   Logger
}

// AuthTokenRefreshFunc returns a replacement bearer token after the current
// token has been rejected by the server. changed must be true only when the
// replacement token should be installed and the failed request retried.
type AuthTokenRefreshFunc func(currentToken string) (newToken string, changed bool, err error)

// NewSyncTransport builds the *http.Transport used by every mount-daemon
// HTTP client. It deliberately sets GRANULAR timeouts that bound the parts
// of a request that can wedge against an unresponsive server (connect, TLS
// handshake, time-to-first-byte) but imposes NO total-request deadline.
//
// Why no total-request cap: the bootstrap full-tree pull on a large
// workspace legitimately streams a multi-MB body for far longer than the
// per-cycle RELAYFILE_MOUNT_TIMEOUT (default 15s). An http.Client.Timeout
// is a whole-request wall-clock that net/http enforces INDEPENDENT of
// context — it kills the body read mid-stream regardless of how the
// caller scoped its context. That is precisely the gap that left the
// 581-file workspace stuck ("request canceled ... while reading body").
// Cancellation of a genuinely stuck transfer is instead the job of the
// caller's context: the per-cycle ctx for incremental sync, the
// progress-extending bootstrap ctx (+ idle watchdog) for the full pull,
// and the cursor ctx for event-cursor resolution. ResponseHeaderTimeout
// still bounds a server that accepts the connection but never starts
// responding, without ever capping a body that is actively progressing.
func NewSyncTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		// Intentionally NO total-request timeout here. Bootstrap/poll
		// callers should pair this transport with http.Client.Timeout == 0.
	}
}

// NewSyncHTTPClient returns an *http.Client wired with NewSyncTransport and
// — critically — Timeout: 0. base, if non-nil, is chained beneath the sync
// transport (used to layer the writeback-failure RoundTripper) and is
// responsible for delegating to a NewSyncTransport()-style transport.
func NewSyncHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   0, // no whole-request cap; context is the cancel mechanism
		Transport: NewSyncTransport(),
	}
}

func NewHTTPClient(baseURL, token string, httpClient *http.Client) *HTTPClient {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8080"
	}
	if httpClient == nil {
		// Default to the no-whole-request-timeout sync client so callers
		// that pass nil (tests, embedders) inherit the bootstrap-safe
		// behaviour rather than the old blunt 15s cap.
		httpClient = NewSyncHTTPClient()
	} else {
		// Do not mutate the caller's client. Poll/bootstrap code that needs
		// no whole-request cap passes NewSyncHTTPClient explicitly; other
		// callers (notably FUSE) may intentionally rely on Timeout.
		cloned := *httpClient
		httpClient = &cloned
	}
	return &HTTPClient{
		baseURL:    baseURL,
		token:      strings.TrimSpace(token),
		httpClient: httpClient,
		maxRetries: 3,
		baseDelay:  100 * time.Millisecond,
		maxDelay:   defaultRetryAfterMaxDelay,
	}
}

// NewHTTPClientWithMountCorrelationID configures one stable correlation ID for
// every REST request issued by this mount client, including retries. An empty
// value preserves the default per-request correlation behavior used by other
// HTTPClient consumers.
func NewHTTPClientWithMountCorrelationID(baseURL, token string, httpClient *http.Client, correlationID string) (*HTTPClient, error) {
	client := NewHTTPClient(baseURL, token, httpClient)
	if err := ValidateMountCorrelationID(correlationID); err != nil {
		return nil, err
	}
	client.mountCorrelationID = correlationID
	return client, nil
}

// ValidateMountCorrelationID checks the environment-only mount correlation
// without including its value in any returned error.
func ValidateMountCorrelationID(correlationID string) error {
	if correlationID == "" {
		return nil
	}
	if correlationID != strings.TrimSpace(correlationID) || !mountCorrelationIDPattern.MatchString(correlationID) {
		return errors.New("RELAYFILE_MOUNT_CORRELATION_ID must start with a letter or digit and contain 8-128 letters, digits, '.', '_', ':', or '-'")
	}
	return nil
}

func (c *HTTPClient) correlationIDForRequest() string {
	if c.mountCorrelationID != "" {
		return c.mountCorrelationID
	}
	return correlationID()
}

// EnsureSymlinkSupport is an explicit compatibility gate. The health response
// must advertise "symlink-v1" before the mount sends a local link. Older
// servers return only {"status":"ok"}; treating that as unsupported avoids
// silently flattening the link into a regular file.
func (c *HTTPClient) EnsureSymlinkSupport(ctx context.Context) error {
	var health struct {
		Features []string `json:"features"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/health", nil, nil, &health); err != nil {
		return err
	}
	for _, feature := range health.Features {
		if strings.EqualFold(strings.TrimSpace(feature), "symlink-v1") {
			return nil
		}
	}
	return ErrSymlinkUnsupported
}

func (c *HTTPClient) SetHTTPStatusLogger(logger Logger) {
	c.httpStatusLogMu.Lock()
	defer c.httpStatusLogMu.Unlock()
	c.httpStatusLogger = logger
}

func (c *HTTPClient) SetTokenRefreshFunc(refresh AuthTokenRefreshFunc) {
	c.tokenRefreshMu.Lock()
	defer c.tokenRefreshMu.Unlock()
	c.tokenRefreshFunc = refresh
}

func (c *HTTPClient) logHTTPStatus(method, requestPath string, statusCode int, retryAfter string, attempt int) {
	c.httpStatusLogMu.RLock()
	logger := c.httpStatusLogger
	c.httpStatusLogMu.RUnlock()
	if logger == nil {
		return
	}
	retryAfter = strings.TrimSpace(retryAfter)
	if retryAfter == "" {
		logger.Printf(
			"relayfile http %d method=%s path=%s attempt=%d",
			statusCode,
			method,
			requestPath,
			attempt+1,
		)
		return
	}
	logger.Printf(
		"relayfile http %d method=%s path=%s retry-after=%q attempt=%d",
		statusCode,
		method,
		requestPath,
		retryAfter,
		attempt+1,
	)
}

func (c *HTTPClient) ListTree(ctx context.Context, workspaceID, path string, depth int, cursor string) (TreeResponse, error) {
	q := url.Values{}
	q.Set("path", normalizeRemotePath(path))
	// Relayfile mount owns .relay and its atomic state files as private runtime
	// data. Ask the server to remove those rows before raw SQL pagination so a
	// large acked outbox cannot consume every page before real content appears.
	q.Set("excludeMountRuntime", "true")
	if depth > 0 {
		q.Set("depth", fmt.Sprintf("%d", depth))
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	var out TreeResponse
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/workspaces/%s/fs/tree?%s", url.PathEscape(workspaceID), q.Encode()), nil, nil, &out)
	return out, err
}

func (c *HTTPClient) ListEvents(ctx context.Context, workspaceID, provider, cursor string, limit int) (EventFeed, error) {
	q := url.Values{}
	if strings.TrimSpace(provider) != "" {
		q.Set("provider", strings.TrimSpace(provider))
	}
	if strings.TrimSpace(cursor) != "" {
		q.Set("cursor", strings.TrimSpace(cursor))
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	var out EventFeed
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/workspaces/%s/fs/events?%s", url.PathEscape(workspaceID), q.Encode()), nil, nil, &out)
	return out, err
}

func (c *HTTPClient) ListEventsDescending(ctx context.Context, workspaceID, provider, cursor string, limit int) (EventFeed, error) {
	q := url.Values{}
	if strings.TrimSpace(provider) != "" {
		q.Set("provider", strings.TrimSpace(provider))
	}
	if strings.TrimSpace(cursor) != "" {
		q.Set("cursor", strings.TrimSpace(cursor))
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	q.Set("direction", "desc")
	var out EventFeed
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/workspaces/%s/fs/events?%s", url.PathEscape(workspaceID), q.Encode()), nil, nil, &out)
	return out, err
}

func (c *HTTPClient) LatestEventID(ctx context.Context, workspaceID, provider string) (string, error) {
	q := url.Values{}
	if strings.TrimSpace(provider) != "" {
		q.Set("provider", strings.TrimSpace(provider))
	}
	q.Set("direction", "desc")
	q.Set("limit", "1")
	var out EventFeed
	if err := c.doJSON(ctx, http.MethodGet,
		fmt.Sprintf("/v1/workspaces/%s/fs/events?%s", url.PathEscape(workspaceID), q.Encode()),
		nil, nil, &out); err != nil {
		return "", err
	}
	if len(out.Events) == 0 {
		return "", nil
	}
	return strings.TrimSpace(out.Events[0].EventID), nil
}

func (c *HTTPClient) ReadFile(ctx context.Context, workspaceID, path string) (RemoteFile, error) {
	q := url.Values{}
	q.Set("path", normalizeRemotePath(path))
	var out RemoteFile
	// Binary files are base64 encoded on the JSON wire, so a 64 MiB decoded
	// payload needs more than the ordinary 64 MiB response budget.
	err := c.doJSONWithLimit(ctx, http.MethodGet, fmt.Sprintf("/v1/workspaces/%s/fs/file?%s", url.PathEscape(workspaceID), q.Encode()), nil, nil, &out, 96<<20, false)
	return out, err
}

func (c *HTTPClient) ReadFilesBulk(ctx context.Context, workspaceID string, paths []string) (BulkReadResponse, error) {
	if len(paths) == 0 {
		return BulkReadResponse{}, errors.New("bulk read requires at least one path")
	}
	if len(paths) > defaultBulkReadMaxFiles {
		return BulkReadResponse{}, fmt.Errorf("bulk read has %d paths, limit is %d", len(paths), defaultBulkReadMaxFiles)
	}
	normalized := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	aggregatePathBytes := 0
	for _, filePath := range paths {
		filePath = normalizeRemotePath(filePath)
		if filePath == "/" {
			return BulkReadResponse{}, errors.New("bulk read path must identify a file")
		}
		if len(filePath) > defaultBulkReadMaxPathBytes {
			return BulkReadResponse{}, fmt.Errorf("bulk read path exceeds %d bytes", defaultBulkReadMaxPathBytes)
		}
		aggregatePathBytes += len(filePath)
		if aggregatePathBytes > defaultBulkReadMaxPathsBytes {
			return BulkReadResponse{}, fmt.Errorf("bulk read paths exceed %d aggregate bytes", defaultBulkReadMaxPathsBytes)
		}
		if _, duplicate := seen[filePath]; duplicate {
			return BulkReadResponse{}, fmt.Errorf("bulk read path is duplicated: %s", filePath)
		}
		seen[filePath] = struct{}{}
		normalized = append(normalized, filePath)
	}
	body := struct {
		Paths []string `json:"paths"`
	}{Paths: normalized}
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return BulkReadResponse{}, err
	}
	if int64(len(bodyBytes)) > defaultBulkReadMaxRequestBytes {
		return BulkReadResponse{}, fmt.Errorf("bulk read request exceeds %d bytes", defaultBulkReadMaxRequestBytes)
	}
	var out BulkReadResponse
	err = c.doJSONWithLimit(
		ctx,
		http.MethodPost,
		fmt.Sprintf("/v1/workspaces/%s/fs/bulk-read", url.PathEscape(workspaceID)),
		nil,
		body,
		&out,
		defaultBulkReadMaxWireBytes,
		true,
	)
	if err != nil {
		return BulkReadResponse{}, err
	}
	if err := validateBulkReadResponse(normalized, out); err != nil {
		return BulkReadResponse{}, err
	}
	return out, nil
}

func validateBulkReadResponse(paths []string, response BulkReadResponse) error {
	if len(response.Files) != len(paths) {
		return fmt.Errorf("bulk read returned %d files for %d paths", len(response.Files), len(paths))
	}
	var decodedBytes int64
	for index, result := range response.Files {
		expected := normalizeRemotePath(paths[index])
		if normalizeRemotePath(result.Path) != expected {
			return fmt.Errorf("bulk read result %d path %q does not match request path %q", index, result.Path, expected)
		}
		if result.Error != nil {
			if result.Error.Status < 400 || result.Error.Status > 599 || strings.TrimSpace(result.Error.Code) == "" {
				return fmt.Errorf("bulk read result for %s has an invalid per-file error", expected)
			}
			continue
		}
		if strings.TrimSpace(result.Revision) == "" {
			return fmt.Errorf("bulk read result for %s is missing revision", expected)
		}
		encoding := strings.ToLower(strings.TrimSpace(result.Encoding))
		if encoding != "" && encoding != "utf-8" && encoding != "base64" {
			return fmt.Errorf("bulk read result for %s has unsupported encoding %q", expected, result.Encoding)
		}
		if !result.contentPresent && !result.ContentPresent && result.Content == "" {
			return fmt.Errorf("bulk read result for %s is missing content", expected)
		}
		if !result.contentTypePresent && !result.ContentTypePresent && result.ContentType == "" {
			return fmt.Errorf("bulk read result for %s is missing contentType", expected)
		}
		size, err := decodedRemoteContentSize(result.Content, result.Encoding)
		if err != nil {
			return fmt.Errorf("bulk read result for %s: %w", expected, err)
		}
		if size > defaultBulkReadMaxBytes-decodedBytes {
			return fmt.Errorf("bulk read decoded content exceeds %d bytes", defaultBulkReadMaxBytes)
		}
		decodedBytes += size
	}
	return nil
}

func decodedRemoteContentSize(content, encoding string) (int64, error) {
	if normalizeEncoding(encoding) != "base64" {
		return int64(len(content)), nil
	}
	for _, decoderEncoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} {
		decodedBytes, err := io.Copy(io.Discard, base64.NewDecoder(decoderEncoding, strings.NewReader(content)))
		if err == nil {
			return decodedBytes, nil
		}
	}
	return 0, errors.New("invalid base64 content")
}

func (c *HTTPClient) WriteFile(ctx context.Context, workspaceID, path, baseRevision, contentType, content string) (WriteResult, error) {
	return c.writeFile(ctx, workspaceID, path, baseRevision, contentType, content, "")
}

func (c *HTTPClient) writeFile(ctx context.Context, workspaceID, path, baseRevision, contentType, content, encoding string) (WriteResult, error) {
	if contentType == "" {
		contentType = "text/markdown"
	}
	body := map[string]any{
		"contentType": contentType,
		"content":     content,
	}
	if strings.TrimSpace(encoding) != "" {
		body["encoding"] = strings.TrimSpace(encoding)
	}
	q := url.Values{}
	q.Set("path", normalizeRemotePath(path))
	headers := map[string]string{
		"If-Match": baseRevision,
	}
	var out WriteResult
	err := c.doJSON(ctx, http.MethodPut, fmt.Sprintf("/v1/workspaces/%s/fs/file?%s", url.PathEscape(workspaceID), q.Encode()), headers, body, &out)
	return out, err
}

func (c *HTTPClient) writeFilesBulkJSON(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
	if len(files) == 0 {
		return BulkWriteResponse{}, ErrEmptyBulkWrite
	}
	body := struct {
		Files []BulkWriteFile `json:"files"`
	}{
		Files: files,
	}
	if wireBytes := bulkWriteRequestSize(files); wireBytes > 96<<20 {
		return BulkWriteResponse{}, fmt.Errorf("bulk write request exceeds %d wire bytes (got %d)", 96<<20, wireBytes)
	}
	var out BulkWriteResponse
	err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/workspaces/%s/fs/bulk", url.PathEscape(workspaceID)), nil, body, &out)
	return out, err
}

func (c *HTTPClient) GetOperation(ctx context.Context, workspaceID, opID string) (OperationStatus, error) {
	var out OperationStatus
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/workspaces/%s/ops/%s", url.PathEscape(workspaceID), url.PathEscape(opID)), nil, nil, &out)
	return out, err
}

func (c *HTTPClient) MergeFile(ctx context.Context, workspaceID, path, strategy, baseRevision, baseContent, content, contentType string) (MergeResult, error) {
	if contentType == "" {
		contentType = "text/plain"
	}
	body := map[string]any{
		"strategy":        strategy,
		"content":         content,
		"baseRevision":    baseRevision,
		"baseContent":     baseContent,
		"contentType":     contentType,
		"contentIdentity": mountRolloutMergeContentIdentity(workspaceID, path, strategy, baseRevision, hashString(content)),
	}
	q := url.Values{}
	q.Set("path", normalizeRemotePath(path))
	var out MergeResult
	err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/workspaces/%s/fs/merge?%s", url.PathEscape(workspaceID), q.Encode()), nil, body, &out)
	return out, err
}

func (c *HTTPClient) DeleteFile(ctx context.Context, workspaceID, path, baseRevision string) error {
	q := url.Values{}
	q.Set("path", normalizeRemotePath(path))
	headers := map[string]string{
		"If-Match": baseRevision,
	}
	return c.doJSON(ctx, http.MethodDelete, fmt.Sprintf("/v1/workspaces/%s/fs/file?%s", url.PathEscape(workspaceID), q.Encode()), headers, nil, nil)
}

func (c *HTTPClient) IssueCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealRequest) (CheckpointSeal, error) {
	var out CheckpointSeal
	err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/workspaces/%s/sync/checkpoint-seals", url.PathEscape(workspaceID)), nil, request, &out)
	return out, err
}

func (c *HTTPClient) ConsumeCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealConsumeRequest) (CheckpointSeal, error) {
	var out CheckpointSeal
	err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/workspaces/%s/sync/checkpoint-seals/consume", url.PathEscape(workspaceID)), nil, request, &out)
	return out, err
}

func (c *HTTPClient) RecoverConsumedCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealConsumeRecoveryRequest) (CheckpointSeal, error) {
	var out CheckpointSeal
	err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/workspaces/%s/sync/checkpoint-seals/recover-consume", url.PathEscape(workspaceID)), nil, request, &out)
	return out, err
}

func (c *HTTPClient) VerifyCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealVerifyRequest) (CheckpointSeal, error) {
	var out CheckpointSeal
	err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/workspaces/%s/sync/checkpoint-seals/verify", url.PathEscape(workspaceID)), nil, request, &out)
	return out, err
}

func (c *HTTPClient) HandbackCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealHandbackRequest) (CheckpointSealOwnership, error) {
	var out CheckpointSealOwnership
	err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/workspaces/%s/sync/checkpoint-seals/handback", url.PathEscape(workspaceID)), nil, request, &out)
	return out, err
}

func (c *HTTPClient) ResumeCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealResumeRequest) (CheckpointSealOwnership, error) {
	var out CheckpointSealOwnership
	err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/v1/workspaces/%s/sync/checkpoint-seals/resume", url.PathEscape(workspaceID)), nil, request, &out)
	return out, err
}

func (c *HTTPClient) ExportFiles(ctx context.Context, workspaceID, path string) ([]RemoteFile, error) {
	q := url.Values{}
	q.Set("format", "json")
	q.Set("path", normalizeRemotePath(path))
	var out []struct {
		Path        string `json:"path"`
		Type        string `json:"type"`
		Target      string `json:"target"`
		Mode        uint32 `json:"mode"`
		Revision    string `json:"revision"`
		ContentType string `json:"contentType"`
		Content     string `json:"content"`
		Encoding    string `json:"encoding"`
	}
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/v1/workspaces/%s/fs/export?%s", url.PathEscape(workspaceID), q.Encode()), nil, nil, &out)
	if err != nil {
		return nil, err
	}
	files := make([]RemoteFile, 0, len(out))
	for _, file := range out {
		remotePath := normalizeRemotePath(file.Path)
		if remotePath == "/" {
			continue
		}
		files = append(files, RemoteFile{
			Path:        remotePath,
			Type:        strings.TrimSpace(file.Type),
			Target:      file.Target,
			Mode:        file.Mode,
			Revision:    file.Revision,
			ContentType: file.ContentType,
			Content:     file.Content,
			Encoding:    strings.TrimSpace(file.Encoding),
		})
	}
	return files, nil
}

func (c *HTTPClient) ExportGithubWorkingTreeTar(ctx context.Context, workspaceID string, seed GithubWorkingTreeSeedRequest) (GithubWorkingTreeTar, error) {
	q := url.Values{}
	q.Set("format", "tar")
	q.Set("decode", "github-working-tree")
	q.Set("pathPrefix", normalizeRemotePath(seed.PathPrefix))
	q.Set("headSha", strings.TrimSpace(seed.HeadSHA))
	if sourceProfile := strings.TrimSpace(seed.SourceProfile); sourceProfile != "" {
		q.Set("sourceProfile", sourceProfile)
	}
	if !seed.Gzip {
		q.Set("gzip", "0")
	}
	if seed.SourceArchive {
		q.Set("sourceArchive", "1")
	}
	requestPath := fmt.Sprintf("/v1/workspaces/%s/fs/export?%s", url.PathEscape(workspaceID), q.Encode())

	authRefreshTried := false
	for attempt := 0; ; attempt++ {
		requestToken := c.Token()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+requestPath, nil)
		if err != nil {
			return GithubWorkingTreeTar{}, err
		}
		req.Header.Set("Authorization", "Bearer "+requestToken)
		req.Header.Set("X-Correlation-Id", c.correlationIDForRequest())
		resp, err := c.httpClient.Do(req)
		if err != nil {
			if attempt < c.maxRetries {
				if waitErr := waitWithContext(ctx, c.retryDelay(attempt+1, "")); waitErr != nil {
					return GithubWorkingTreeTar{}, waitErr
				}
				continue
			}
			return GithubWorkingTreeTar{}, err
		}
		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			stripComponents, stripErr := parseTarStripComponents(
				resp.Header.Get("X-Relayfile-Tar-Strip-Components"),
			)
			if stripErr != nil {
				_ = resp.Body.Close()
				return GithubWorkingTreeTar{}, stripErr
			}
			c.logHTTPStatus(http.MethodGet, requestPath, resp.StatusCode, resp.Header.Get("Retry-After"), attempt)
			return GithubWorkingTreeTar{
				Body:            resp.Body,
				ContentType:     resp.Header.Get("Content-Type"),
				StripComponents: stripComponents,
			}, nil
		}
		payloadBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return GithubWorkingTreeTar{}, readErr
		}
		c.logHTTPStatus(http.MethodGet, requestPath, resp.StatusCode, resp.Header.Get("Retry-After"), attempt)
		if resp.StatusCode == http.StatusUnauthorized && !authRefreshTried {
			authRefreshTried = true
			if c.refreshTokenAfterUnauthorized(requestToken) {
				continue
			}
		}
		if (resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 599)) && attempt < c.maxRetries {
			if waitErr := waitWithContext(ctx, c.retryDelay(attempt+1, resp.Header.Get("Retry-After"))); waitErr != nil {
				return GithubWorkingTreeTar{}, waitErr
			}
			continue
		}
		var errPayload struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Action  string `json:"action"`
			Details struct {
				Reason string `json:"reason"`
			} `json:"details"`
		}
		_ = json.Unmarshal(payloadBytes, &errPayload)
		return GithubWorkingTreeTar{}, &HTTPError{
			StatusCode: resp.StatusCode,
			Code:       errPayload.Code,
			Message:    errPayload.Message,
			Reason:     errPayload.Details.Reason,
		}
	}
}

func parseTarStripComponents(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(trimmed)
	if err != nil || value != 1 {
		return 0, fmt.Errorf("invalid X-Relayfile-Tar-Strip-Components value %q", raw)
	}
	return value, nil
}

func (c *HTTPClient) LazyMaterialize(ctx context.Context, workspaceID, owner, repo string) error {
	return c.doJSON(
		ctx,
		http.MethodPost,
		fmt.Sprintf(
			"/v1/workspaces/%s/integrations/github/repos/%s/%s/materialize",
			url.PathEscape(workspaceID),
			url.PathEscape(strings.TrimSpace(owner)),
			url.PathEscape(strings.TrimSpace(repo)),
		),
		nil,
		nil,
		nil,
	)
}

func (c *HTTPClient) doJSON(
	ctx context.Context,
	method, requestPath string,
	headers map[string]string,
	body any,
	out any,
) error {
	return c.doJSONWithLimit(ctx, method, requestPath, headers, body, out, 64<<20, false)
}

type responseProgressKey struct{}

func withResponseProgress(ctx context.Context, touch func()) context.Context {
	if touch == nil {
		return ctx
	}
	return context.WithValue(ctx, responseProgressKey{}, touch)
}

func responseProgress(ctx context.Context) func() {
	touch, _ := ctx.Value(responseProgressKey{}).(func())
	return touch
}

func readResponseBody(body io.Reader, limit int64, touch func()) ([]byte, error) {
	if limit <= 0 {
		limit = 64 << 20
	}
	result := bytes.NewBuffer(nil)
	buffer := make([]byte, 32*1024)
	for {
		count, err := body.Read(buffer)
		if count > 0 {
			remaining := limit - int64(result.Len())
			if int64(count) > remaining {
				count = int(remaining)
			}
			if count == 0 {
				return result.Bytes(), nil
			}
			_, _ = result.Write(buffer[:count])
			if touch != nil {
				touch()
			}
			if int64(result.Len()) >= limit {
				return result.Bytes(), nil
			}
		}
		if err != nil {
			if err == io.EOF {
				return result.Bytes(), nil
			}
			return result.Bytes(), err
		}
	}
}

func (c *HTTPClient) doJSONWithLimit(
	ctx context.Context,
	method, requestPath string,
	headers map[string]string,
	body any,
	out any,
	maxResponseSize int64,
	retryBodyReadErrors bool,
) error {
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	return c.doBytesWithLimit(ctx, method, requestPath, headers, bodyBytes, out, maxResponseSize, retryBodyReadErrors)
}

func (c *HTTPClient) doBytesWithLimit(ctx context.Context, method, requestPath string, headers map[string]string, bodyBytes []byte, out any, maxResponseSize int64, retryBodyReadErrors bool) error {
	authRefreshTried := false
	for attempt := 0; ; attempt++ {
		var bodyReader io.Reader
		if bodyBytes != nil {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		requestToken := c.Token()
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+requestPath, bodyReader)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+requestToken)
		req.Header.Set("X-Correlation-Id", c.correlationIDForRequest())
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if attempt < c.maxRetries {
				if waitErr := waitWithContext(ctx, c.retryDelay(attempt+1, "")); waitErr != nil {
					return waitErr
				}
				continue
			}
			return err
		}
		if maxResponseSize <= 0 {
			maxResponseSize = 64 << 20
		}
		payloadBytes, readErr := readResponseBody(resp.Body, maxResponseSize+1, responseProgress(ctx))
		_ = resp.Body.Close()
		if readErr != nil {
			// Read-only bulk requests may be replayed after a peer or intermediary
			// resets the connection after response headers arrive. Mutating calls
			// intentionally do not opt in: their side effect may have committed.
			// The existing retry budget and caller context keep recovery bounded.
			if retryBodyReadErrors && attempt < c.maxRetries {
				if waitErr := waitWithContext(ctx, c.retryDelay(attempt+1, "")); waitErr != nil {
					return waitErr
				}
				continue
			}
			return readErr
		}
		if int64(len(payloadBytes)) > maxResponseSize {
			return fmt.Errorf("relayfile response exceeds %d bytes", maxResponseSize)
		}
		c.logHTTPStatus(method, requestPath, resp.StatusCode, resp.Header.Get("Retry-After"), attempt)
		var errPayload struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Action  string `json:"action"`
			Details struct {
				Reason string `json:"reason"`
			} `json:"details"`
		}
		_ = json.Unmarshal(payloadBytes, &errPayload)

		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			if out == nil || len(payloadBytes) == 0 {
				return nil
			}
			return json.Unmarshal(payloadBytes, out)
		}

		if resp.StatusCode == http.StatusUnauthorized && !authRefreshTried {
			authRefreshTried = true
			if c.refreshTokenAfterUnauthorized(requestToken) {
				continue
			}
		}
		if resp.StatusCode == http.StatusNotImplemented && errPayload.Code == "bulk_read_unsupported" {
			return &HTTPError{
				StatusCode: resp.StatusCode,
				Code:       errPayload.Code,
				Message:    errPayload.Message,
			}
		}

		if (resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 599)) && attempt < c.maxRetries {
			if waitErr := waitWithContext(ctx, c.retryDelay(attempt+1, resp.Header.Get("Retry-After"))); waitErr != nil {
				return waitErr
			}
			continue
		}

		// Only a plain revision conflict (the shape WriteFile/WriteFilesBulk/
		// DeleteFile return) collapses to the untyped ErrConflict sentinel.
		// A differently-coded 409 (e.g. merge_conflict, merge_base_unavailable
		// from MergeFile) falls through to the typed HTTPError below so its
		// Code survives — callers that don't recognize a given code already
		// treat any error as "operation failed," so this is purely additive.
		if resp.StatusCode == http.StatusConflict && (errPayload.Code == "" || errPayload.Code == "revision_conflict") {
			return &ConflictError{Path: requestPath}
		}
		return &HTTPError{
			StatusCode: resp.StatusCode,
			Code:       errPayload.Code,
			Message:    errPayload.Message,
			Action:     errPayload.Action,
			Reason:     errPayload.Details.Reason,
		}
	}
}

func (c *HTTPClient) Token() string {
	c.tokenMu.RLock()
	defer c.tokenMu.RUnlock()
	return c.token
}

func (c *HTTPClient) SetToken(token string) {
	c.tokenMu.Lock()
	c.token = strings.TrimSpace(token)
	c.tokenMu.Unlock()
}

func (c *HTTPClient) refreshTokenAfterUnauthorized(attemptedToken string) bool {
	attemptedToken = strings.TrimSpace(attemptedToken)
	current := c.Token()
	if attemptedToken != "" && current != attemptedToken {
		return true
	}
	c.tokenRefreshMu.RLock()
	refresh := c.tokenRefreshFunc
	c.tokenRefreshMu.RUnlock()
	if refresh == nil {
		return false
	}
	next, changed, err := refresh(current)
	if err != nil || !changed {
		return false
	}
	next = strings.TrimSpace(next)
	if next == "" || next == current {
		return false
	}
	c.SetToken(next)
	return true
}

type SyncerOptions struct {
	// ObjectCacheRoot overrides the content-addressed cache directory. The
	// default HTTP mount cache is ~/.relayfile/cache/objects.
	ObjectCacheRoot string
	WorkspaceID     string
	RemoteRoot      string
	LocalRoot       string
	StateFile       string
	StateDir        string
	MountKind       string
	ValidateState   bool
	EventProvider   string
	// ScopedChild identifies a Syncer whose local root is one child beneath a
	// catalog root. Provider paths that resemble catalog-only artifacts are
	// ordinary content there; exact mounts keep those artifacts reserved.
	ScopedChild bool
	Scopes      []string
	WebSocket   *bool
	RootCtx     context.Context
	Logger      Logger
	Mode        string
	SyncMode    string
	Interval    time.Duration
	// FullPullEvery controls how often the incremental pull path forces a
	// full tree pull as a "trust but verify" safety net against cloud-side
	// revision reuse (see fix/cloud-side-rev-reuse-defense). 0 means use
	// the default (defaultFullPullEvery). The separate wall-clock guard keeps
	// this cheap cycle counter from triggering repeated heavy pulls. A negative
	// value disables the periodic full pull entirely.
	FullPullEvery int
	// FullPullMinInterval is a second, wall-clock guard on periodic full-tree
	// audits. Zero uses RELAYFILE_MOUNT_FULL_PULL_MIN_INTERVAL and then the
	// 24-hour default. A negative value disables only this time guard.
	FullPullMinInterval time.Duration
	// BootstrapTimeout caps the one-time full-tree bootstrap / periodic
	// full pull. It is derived from the Syncer's RootCtx (NOT the inbound
	// per-cycle ctx) so a tiny per-cycle deadline cannot starve a large
	// initial mirror. 0 falls back to env RELAYFILE_BOOTSTRAP_TIMEOUT;
	// the resolved default is the "unbounded while making progress"
	// sentinel (<=0): the bootstrap runs to completion as long as it keeps
	// applying files within the idle window.
	BootstrapTimeout time.Duration
	// BootstrapMaxFilesPerCycle bounds initial materialization work in the
	// resumable tree fallback before it yields to the mount loop. Atomic exports
	// remain separately bounded by response size and ExportTimeout. Zero uses
	// RELAYFILE_BOOTSTRAP_MAX_FILES_PER_CYCLE and then the default (2000). A
	// negative value preserves the legacy unbounded bootstrap behavior.
	BootstrapMaxFilesPerCycle int
	// BootstrapStallCycles is the maximum number of consecutive bootstrap
	// cycles that may leave the persisted traversal checkpoint unchanged. 0
	// falls back to RELAYFILE_BOOTSTRAP_STALL_CYCLES, then the default (20).
	BootstrapStallCycles int
	// BootstrapMaxDirectories bounds distinct directory checkpoints discovered
	// by the bounded-tree fallback. 0 uses
	// RELAYFILE_BOOTSTRAP_MAX_DIRECTORIES, then the default (50000).
	BootstrapMaxDirectories int
	// CursorTimeout bounds each resolveLatestEventCursor attempt with its OWN
	// deadline derived from RootCtx. Timeout-class failures are retried with
	// backoff before the caller decides whether a full pull is safe.
	//
	// 0 falls back to env RELAYFILE_CURSOR_TIMEOUT, default 60s.
	CursorTimeout time.Duration
	// ExportTimeout bounds each atomic full-tree export (ExportFiles) with its
	// OWN deadline derived from the bootstrap ctx, kept strictly under
	// bootstrapIdleTimeout. When the export does not finish in time the syncer
	// falls through to the resumable, per-page pullRemoteFullTree instead of
	// retrying a doomed one-shot export. 0 falls back to env
	// RELAYFILE_EXPORT_TIMEOUT, default 45s; values >= bootstrapIdleTimeout are
	// clamped below it so the fall-through always fires before the watchdog.
	ExportTimeout time.Duration
	// GithubTarSeedTimeout bounds the retained GitHub archive seed with its OWN
	// deadline derived from the bootstrap ctx. When it expires while the parent
	// remains live, the syncer falls through to pullRemoteFullTree in the same
	// cycle. 0 uses RELAYFILE_GITHUB_TAR_SEED_TIMEOUT, default 120s; it is
	// clamped below the active bootstrap idle/hard-cap window.
	GithubTarSeedTimeout time.Duration
	// OutboxFlushTimeout bounds a durable writeback/outbox flush with its OWN
	// deadline derived from RootCtx (see outboxContext), so the tiny per-cycle
	// RELAYFILE_MOUNT_TIMEOUT that bounds a mirror cycle cannot starve an
	// outbound write. 0 falls back to env RELAYFILE_OUTBOX_TIMEOUT, default 60s.
	OutboxFlushTimeout time.Duration
	// IncrementalReadNotReadyTTL bounds how long an incremental create/update
	// event may keep returning ReadFile 404 before the syncer treats it as a
	// delete and advances past the event. 0 falls back to env
	// RELAYFILE_INCREMENTAL_READ_NOT_READY_TTL, default 5m.
	IncrementalReadNotReadyTTL time.Duration
	// ForceFullReconcile, when non-nil and true, forces one full reconcile
	// regardless of BootstrapComplete (escape hatch / clobber-remnant
	// recovery). nil falls back to env RELAYFILE_FORCE_FULL_RECONCILE.
	ForceFullReconcile *bool
	// LazyRepos controls lazy GitHub repo subtree hydration. nil falls back to env.
	LazyRepos *bool
	// LazySkipUntrackedPush controls whether pushLocal excludes local files
	// under a lazy GitHub repo subtree that this daemon never tracked in
	// s.state.Files (see SkippedLazyUntrackedPush). Only takes effect when
	// LazyRepos is true. nil falls back to env RELAYFILE_LAZY_SKIP_UNTRACKED_PUSH,
	// default true.
	LazySkipUntrackedPush *bool
	// LowMemory avoids expensive diagnostic/public-state scans and large
	// in-memory snapshots. nil falls back to RELAYFILE_MOUNT_LOW_MEMORY.
	LowMemory *bool
	// ProviderLayoutRegistrar receives deterministic per-provider layout
	// manifests derived from remote snapshots. Mount layers can implement
	// this to expose virtual <provider>/LAYOUT.md files; legacy
	// <provider>/.layout.md remains a compatibility alias.
	ProviderLayoutRegistrar ProviderLayoutRegistrar
	DigestSource            digest.ChangeEventSource
	DigestProviders         []string
	DigestTimezone          string
	DigestNow               func() time.Time
	// Now overrides the wall clock used by the outbox writeback path
	// (first-seen stamping, retry-backoff scheduling, due-ness, ack time).
	// Defaults to time.Now when nil. Tests inject a controllable clock to make
	// retry-backoff and dead-letter timing deterministic without real sleeps.
	Now func() time.Time
}

type Logger interface {
	Printf(format string, args ...any)
}

func StartDiagnostics(ctx context.Context, addr string, memlogInterval time.Duration, logger Logger) (*http.Server, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" && memlogInterval <= 0 {
		return nil, nil
	}
	if logger == nil {
		logger = noopLogger{}
	}
	if memlogInterval > 0 {
		go logMemoryStats(ctx, memlogInterval, logger)
	}
	if addr == "" {
		return nil, nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	go func() {
		logger.Printf("relayfile diagnostics listening on http://%s/debug/pprof/", addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Printf("relayfile diagnostics server failed: %v", err)
		}
	}()
	return server, nil
}

type noopLogger struct{}

func (noopLogger) Printf(string, ...any) {}

func normalizeSyncMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "pull-only":
		return "pull-only"
	case "write-only":
		return "write-only"
	default:
		return "mirror"
	}
}

func logMemoryStats(ctx context.Context, interval time.Duration, logger Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		logMemoryStatSample(logger)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func logMemoryStatSample(logger Logger) {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	logger.Printf(
		"relayfile memory: alloc=%s total_alloc=%s sys=%s heap_alloc=%s heap_sys=%s heap_objects=%d goroutines=%d next_gc=%s num_gc=%d",
		formatBytes(stats.Alloc),
		formatBytes(stats.TotalAlloc),
		formatBytes(stats.Sys),
		formatBytes(stats.HeapAlloc),
		formatBytes(stats.HeapSys),
		stats.HeapObjects,
		runtime.NumGoroutine(),
		formatBytes(stats.NextGC),
		stats.NumGC,
	)
}

func formatBytes(value uint64) string {
	const unit = 1024
	if value < unit {
		return fmt.Sprintf("%dB", value)
	}
	div, exp := uint64(unit), 0
	for n := value / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(value)/float64(div), "KMGTPE"[exp])
}

type Syncer struct {
	client               RemoteClient
	objectCache          *objectCache
	workspace            string
	remoteRoot           string
	localRoot            string
	localDir             string
	stateFile            string
	publicStatePath      string
	conflictsDir         string
	resolvedConflictsDir string
	mountShadowDir       string
	deadLetterDir        string
	outboxDir            string
	eventProvider        string
	scopedChild          bool
	scopes               []string
	logger               Logger
	denialLogPath        string // path to .relay/permissions-denied.log
	state                mountState
	loaded               bool
	bootstrapped         bool
	// bulkReadUnsupported remembers the server's explicit compatibility
	// response for this Syncer. Without this latch, every 32-file bootstrap
	// checkpoint would probe the unsupported endpoint again before falling back.
	bulkReadUnsupported atomic.Bool
	// recoverStartupDrift is true only for this process instance's first
	// complete pushLocal pass. Before that pass, the watcher could not have
	// observed edits made while the daemon was stopped. In watcher mode,
	// Dirty/DeletePending remain the authoritative steady-state mutation
	// signals. pollLocalChanges is enabled only when the watcher is unavailable;
	// it deliberately promotes hash drift and missing tracked files found by the
	// existing scan to those explicit signals.
	recoverStartupDrift bool
	pollLocalChanges    bool
	localWatcherActive  bool
	// localMutationMu preserves the filesystem watcher's observed save order
	// while handleLocalChanges deliberately releases mu during cloud I/O. Peer
	// WebSocket events still apply concurrently through mu; only local mutation
	// batches from this mount are serialized.
	localMutationMu           sync.Mutex
	websocket                 bool
	rootCtx                   context.Context
	backgroundCtx             context.Context
	backgroundCancel          context.CancelFunc
	backgroundMu              sync.Mutex
	backgroundClosed          bool
	backgroundWG              sync.WaitGroup
	wsConn                    *websocket.Conn
	wsCancel                  context.CancelFunc
	wsNextAttempt             time.Time
	wsReconnectFailures       int
	wsConnecting              bool
	wsGeneration              int64
	wsLastConnectedAt         time.Time
	wsLastAttemptAt           time.Time
	wsLastPingAt              time.Time
	listenerHeartbeatAt       time.Time
	bulkFlushThreshold        int
	bulkUploadConcurrency     int
	mode                      string
	interval                  time.Duration
	fullPullEvery             int
	fullPullMinInterval       time.Duration
	bootstrapMaxFilesPerCycle int
	cursorTimeout             time.Duration
	exportTimeout             time.Duration
	githubTarSeedTimeout      time.Duration
	outboxFlushTimeout        time.Duration
	bootstrapTimeout          time.Duration
	bootstrapIdleTimeout      time.Duration
	bootstrapStallCycles      int
	bootstrapMaxDirectories   int
	readNotReadyTTL           time.Duration
	forceFullReconcile        bool
	incrementalCycles         int
	// staleAliasSkips counts stale provider-layout-alias events drained in the
	// current reconcile cycle. Reset at the start of each cycle and surfaced to
	// the CLI (e.g. `relayfile pull` summary, `workspace status`) so operators
	// can see the stuck-event drain making progress.
	staleAliasSkips int
	// skip-stuck escape hatch (`relayfile writeback skip-stuck`). When
	// skipStuckMode is set, the incremental drain drops every read-404 event
	// immediately — not just provider-layout-alias paths — without waiting the
	// read-not-ready TTL. skipStuckMax bounds the number of events dropped
	// (0 = unbounded); skipStuckCount tracks how many were dropped.
	skipStuckMode  bool
	skipStuckMax   int
	skipStuckCount int
	syncActive     bool
	// fullPullActive is true only while a normal SyncOnce/Reconcile cycle is
	// applying a point-in-time full snapshot. The cycle still owns mu for all
	// state mutation, but releases it around remote/downstream I/O so watcher
	// writeback and durable receipt settlement can take priority. Paths touched
	// by that up-path are remembered for the lifetime of the snapshot so stale
	// export/tree data cannot overwrite or tombstone a concurrent local write.
	fullPullActive        bool
	fullPullAuthoritative bool
	fullPullUpPaths       map[string]struct{}
	oversizedLogged       map[string]struct{}
	controlSkipLogged     map[string]struct{}
	lazyUntrackedLogged   map[string]struct{}
	quarantinedPaths      map[string]struct{}
	lazyRepos             bool
	lazySkipUntrackedPush bool
	lowMemory             bool
	pullOnly              bool
	writeOnly             bool
	layoutRegistrar       ProviderLayoutRegistrar
	githubWorkingTree     *githubWorkingTreeMount
	closeScheduler        *CloseScheduler
	rollingCoalescer      *RollingDigestCoalescer
	circuit               *CloudErrorCircuit
	maxOutboxAttempts     int
	nowFn                 func() time.Time

	// retainPushLocalScan asks pushLocal to keep its hash-only scan in
	// lastPushLocalScan so a one-shot caller can derive the public state from
	// it instead of re-hashing the whole tree (PushLocalAndFlushOnce).
	retainPushLocalScan bool
	lastPushLocalScan   map[string]localSnapshot

	// Test seam for proving that background local-tree hashing yields the
	// real-time state lock. Production uses readLocalSnapshot directly.
	readLocalSnapshotFn func(string, bool) (localSnapshot, error)
	checkpointTestHook  func(string)
	// checkpointDeferred records a coalesced checkpoint that could not be
	// scheduled because shutdown already began; Close flushes it synchronously.
	checkpointDeferred bool
	// credExpiresAt is the RFC3339 expiry of the delegated access token,
	// set by the CLI layer via SetCredentialExpiry and included in the
	// public state as credExpiresInSecs so operators get advance warning.
	credExpiresAt     string
	mu                sync.Mutex
	receiptMu         sync.Mutex
	receiptActive     map[string]struct{}
	receiptSem        chan struct{}
	outboxIndexMu     sync.Mutex
	outboxIndexLoaded bool
	outboxByPath      map[string]map[string]outboxRecord
	checkpointMu      sync.Mutex
	checkpointTimer   *time.Timer
	checkpointStarted time.Time
	checkpointVersion uint64
}

// InitialBootstrapComplete reports the authoritative private-state bootstrap
// flag after applying load-time migrations such as a write-only to mirror or
// pull-only transition. Callers must not infer this solely from the public
// state file: that view can still describe the previous completed mode when a
// cycle fails before the transition can publish its required new bootstrap.
func (s *Syncer) InitialBootstrapComplete() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadState(); err != nil {
		return false, err
	}
	return s.state.BootstrapComplete, nil
}

// runFullPullIO temporarily releases the Syncer's state mutex around a remote
// read that belongs to a full snapshot. Callers enter with mu held and must not
// access mutable Syncer state from fn. Direct low-level tests that invoke full
// pull helpers without a reserved sync cycle leave fullPullActive false, so
// they retain their historical lock-free calling convention.
func (s *Syncer) runFullPullIO(fn func()) {
	if !s.fullPullActive {
		fn()
		return
	}
	s.mu.Unlock()
	defer s.mu.Lock()
	fn()
}

// runReservedSyncIO is the same lock split for bounded down-path I/O that
// brackets a full pull (for example, resolving the event cursor immediately
// before/after bootstrap). These calls are not inside pullRemoteFull itself,
// but leaving the mutex held for their independent 60s deadline would recreate
// the same up-path starvation at the edge of the heavy mirror operation.
func (s *Syncer) runReservedSyncIO(fn func()) {
	if !s.syncActive {
		fn()
		return
	}
	s.mu.Unlock()
	defer s.mu.Lock()
	fn()
}

// yieldFullPullStateLock gives an already-waiting watcher/outbox operation a
// scheduling point between local snapshot applications. Remote export can
// return thousands of files at once, so releasing only around the HTTP body
// would still let the subsequent disk apply monopolize mu for a long time.
func (s *Syncer) yieldFullPullStateLock() {
	if !s.fullPullActive {
		return
	}
	s.mu.Unlock()
	runtime.Gosched()
	s.mu.Lock()
}

func (s *Syncer) fullPullPathTouchedByUpPath(remotePath string) bool {
	if !s.fullPullActive {
		return false
	}
	_, ok := s.fullPullUpPaths[normalizeRemotePath(remotePath)]
	return ok
}

func (s *Syncer) markFullPullUpPath(remotePath string) {
	if !s.fullPullActive {
		return
	}
	s.fullPullUpPaths[normalizeRemotePath(remotePath)] = struct{}{}
}

// now returns the current time using the injected clock when set (tests),
// otherwise the wall clock. Used by the outbox writeback path so retry-backoff
// and dead-letter timing are deterministic under test without real sleeps.
func (s *Syncer) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *Syncer) readLocalSnapshot(path string, includeContent bool) (localSnapshot, error) {
	if s.readLocalSnapshotFn != nil {
		return s.readLocalSnapshotFn(path, includeContent)
	}
	return readLocalSnapshotLimitedUnderRoot(s.localRoot, path, includeContent, maxWritebackBytes())
}

type mountState struct {
	WorkspaceID  string                 `json:"workspaceId,omitempty"`
	RemoteRoot   string                 `json:"remoteRoot,omitempty"`
	LocalRoot    string                 `json:"localRoot,omitempty"`
	Files        map[string]trackedFile `json:"files"`
	EventsCursor string                 `json:"eventsCursor,omitempty"`
	// PendingFullReconcile is durable recovery state for pathless control
	// events. The cursor may advance before the authoritative pull runs; keep
	// the request across a process restart so acknowledging the control event
	// cannot strand revoked content until the periodic audit.
	PendingFullReconcile       bool                   `json:"pendingFullReconcile,omitempty"`
	IncrementalCheckpoint      *incrementalCheckpoint `json:"incrementalCheckpoint,omitempty"`
	IncrementalBacklogDraining bool                   `json:"incrementalBacklogDraining,omitempty"`
	LastReconcileAt            string                 `json:"lastReconcileAt,omitempty"`
	LastSuccessfulReconcileAt  string                 `json:"lastSuccessfulReconcileAt,omitempty"`
	LastEventAt                string                 `json:"lastEventAt,omitempty"`
	LastError                  *statusError           `json:"lastError,omitempty"`
	// LastAppliedRevision is the highest cloud revision the daemon has
	// successfully reconciled. Snapshot deletes refuse to fire unless the
	// freshly-observed revision strictly advances past this value, which
	// prevents an older replayed listing from authorizing destructive ops.
	LastAppliedRevision string `json:"lastAppliedRevision,omitempty"`
	// Counters carries telemetry that the public status JSON surfaces.
	Counters telemetryCounters `json:"counters,omitempty"`
	// Bootstrap* track the one-time full-tree bootstrap so it can resume
	// after interruption and so the fast-path can refuse to short-circuit
	// until the workspace has been fully mirrored at least once. All fields
	// are additive/omitempty: legacy state files load with zero values
	// (BootstrapComplete=false), which self-heals by forcing a full
	// reconcile on the next cycle.
	BootstrapComplete    bool     `json:"bootstrapComplete,omitempty"`
	BootstrapDirectories []string `json:"bootstrapDirectories,omitempty"`
	BootstrapCursor      string   `json:"bootstrapCursor,omitempty"`
	// BootstrapPageOffset resumes within a server page that exceeds the
	// per-cycle file budget. It is scoped by BootstrapDirectories[0] and
	// BootstrapCursor and resets whenever either advances.
	BootstrapPageOffset  int `json:"bootstrapPageOffset,omitempty"`
	BootstrapFilesSynced int `json:"bootstrapFilesSynced,omitempty"`
	// BootstrapStrictFilesSeen is the durable count of materializable files
	// enumerated for a strict complete-v1 GitHub traversal. It is separate
	// from FilesSynced because denied, skipped, and already-materialized files
	// do not all advance that progress counter in the same way.
	BootstrapStrictFilesSeen int `json:"bootstrapStrictFilesSeen,omitempty"`
	// BootstrapAclMarkers durably records live `.relayfile.acl` rows observed
	// during a resumable strict traversal. The count persists across cycles
	// (BootstrapStrictFilesSeen), so the marker evidence must too — otherwise
	// a resume that started after the marker's page would lose the only proof
	// that an undercount is ACL-filtered rather than corrupt.
	BootstrapAclMarkers []string `json:"bootstrapAclMarkers,omitempty"`
	BootstrapFilesTotal int      `json:"bootstrapFilesTotal,omitempty"`
	// BootstrapFilesTotalUnavailable is persisted once traversal prunes a
	// reserved runtime subtree. The server's total includes those descendants,
	// but the mount intentionally never enumerates them, so retaining that
	// denominator would make N/M unreachable across page and process resumes.
	BootstrapFilesTotalUnavailable bool   `json:"bootstrapFilesTotalUnavailable,omitempty"`
	BootstrapStartedAt             string `json:"bootstrapStartedAt,omitempty"`
	// BootstrapDirectoriesDiscovered is monotonic for one bootstrap and backs
	// the runaway-directory guard across process restarts. BootstrapBlockedPath
	// names the first directory refused by that guard.
	BootstrapDirectoriesDiscovered int    `json:"bootstrapDirectoriesDiscovered,omitempty"`
	BootstrapBlockedPath           string `json:"bootstrapBlockedPath,omitempty"`
	// LastFullPullAt persists the last completed authoritative full-tree audit
	// so process restarts cannot accidentally re-arm an expensive audit storm.
	LastFullPullAt string `json:"lastFullPullAt,omitempty"`
	// BootstrapStallCycles counts consecutive bootstrap cycles that did not
	// advance the resumable directory/page-offset/cursor checkpoint. It is persisted so a
	// process restart cannot evade the hard-stall guard.
	BootstrapStallCycles int `json:"bootstrapStallCycles,omitempty"`
	// QuarantinedPaths holds remote paths that cannot be materialized locally
	// due to file/directory name collisions. Persisted across cycle restarts
	// so the daemon does not re-fetch these paths from the cloud until the
	// adapter emitting the collision is fixed. Cleared on bootstrap completion
	// so a fixed adapter gets a clean slate on the next full cycle.
	QuarantinedPaths map[string]string `json:"quarantinedPaths,omitempty"`
	// SkippedMaterializations durably retains per-path local apply failures
	// after the traversal cursor advances. Later cycles retry these paths
	// directly, so skip-and-continue cannot turn into silent mirror data loss.
	SkippedMaterializations        map[string]skippedMaterialization `json:"skippedMaterializations,omitempty"`
	SyncMode                       string                            `json:"syncMode,omitempty"`
	GithubWorkingTreeHeadSHA       string                            `json:"githubWorkingTreeHeadSha,omitempty"`
	GithubWorkingTreeSourceProfile string                            `json:"githubWorkingTreeSourceProfile,omitempty"`
	GithubWorkingTreeFilesExpected *int                              `json:"githubWorkingTreeFilesExpected,omitempty"`
	// IncrementalReadNotReadySince records first-seen timestamps for
	// incremental create/update events whose remote content was not readable
	// yet. The daemon retries these without advancing EventsCursor until the
	// TTL expires, then treats a still-unreadable path as deleted so
	// create-then-delete events cannot wedge the mount forever.
	IncrementalReadNotReadySince map[string]string `json:"incrementalReadNotReadySince,omitempty"`
}

type incrementalCheckpoint struct {
	Cursor     string `json:"cursor,omitempty"`
	PageCursor string `json:"pageCursor,omitempty"`
	Phase      string `json:"phase,omitempty"`
	Path       string `json:"path,omitempty"`
}

// telemetryCounters tracks defensive-guard activity so operators can see at
// a glance whether the breaker has fired, oversized writebacks have been
// dropped, root-target denials have hit, etc.
type telemetryCounters struct {
	SkippedOversizeWriteback uint64 `json:"skippedOversizeWriteback,omitempty"`
	DeniedRootTarget         uint64 `json:"deniedRootTarget,omitempty"`
	// PathMaterializationSkipped counts remote files that could not be
	// represented at one local path (for example ENAMETOOLONG/ELOOP). These
	// failures are isolated to the file so one pathological provider record
	// cannot prevent bootstrap checkpoint progress for the rest of the mount.
	PathMaterializationSkipped uint64 `json:"pathMaterializationSkipped,omitempty"`
	SnapshotDeleteBlocked      uint64 `json:"snapshotDeleteBlocked,omitempty"`
	CircuitOpenEvents          uint64 `json:"circuitOpenEvents,omitempty"`
	TombstonesPending          uint64 `json:"tombstonesPending,omitempty"`
	TombstonesConfirmed        uint64 `json:"tombstonesConfirmed,omitempty"`
	TombstonesAgedOut          uint64 `json:"tombstonesAgedOut,omitempty"`
	// PathCollisionQuarantined counts apply attempts skipped because a remote
	// path could not be represented on the local filesystem — an ancestor
	// component exists as a regular file (or the target is a directory). The
	// fix belongs in the emitting adapter (do not emit one name as both a file
	// and a directory); the daemon quarantines the path so a single collision
	// can't wedge the whole mount. See isRemotePathCollision.
	PathCollisionQuarantined uint64 `json:"pathCollisionQuarantined,omitempty"`
	// SkippedLazyUntrackedPush counts real push-skip decisions for local
	// files excluded because they sit under a lazy GitHub repo subtree
	// (isLazyGithubRepoSubtreePath) this daemon never tracked in
	// s.state.Files — e.g. a canonical record materialized by an isolated
	// non-lazy pre-pull with its own state file. Without this guard, an
	// untracked-file push path would treat the pre-pulled record as a
	// brand-new local write and push it upstream as agent_write. Writeback
	// drafts/commands (isMountWritebackCreateDraftPath,
	// isGithubAdapterCreateCommandPath) are exempt and still push. Increments
	// only at the two actual skip decision points — pushLocal's
	// SkipWriteback check and preparePendingBulkWrite (the watcher-path
	// choke point) — never from scanLocalFiles/savePublicState's
	// status-display scans, so a state save cannot inflate this counter.
	SkippedLazyUntrackedPush uint64 `json:"skippedLazyUntrackedPush,omitempty"`
}

// quarantineRemotePath records a remote path that can't be materialized
// locally because of a file/directory name collision. It counts every
// occurrence (consistent with the other defensive counters), but logs each
// distinct path only once per process so a persistently-colliding path does not
// spam the log on every sync cycle. Mirrors the oversizedLogged dedup pattern.
func (s *Syncer) quarantineRemotePath(remotePath, detail string, cause error) {
	s.state.Counters.PathCollisionQuarantined++
	if s.quarantinedPaths == nil {
		s.quarantinedPaths = map[string]struct{}{}
	}
	if _, seen := s.quarantinedPaths[remotePath]; seen {
		return
	}
	s.quarantinedPaths[remotePath] = struct{}{}
	if s.state.QuarantinedPaths == nil {
		s.state.QuarantinedPaths = map[string]string{}
	}
	s.state.QuarantinedPaths[remotePath] = detail
	s.logf("quarantining remote path %s: %s (%v); skipping so the sync cycle can complete — fix is adapter-side (a name emitted as both a file and a directory)", remotePath, detail, cause)
}

// isRemotePathCollision reports whether err is a POSIX path-shape collision:
// an ancestor path component is a regular file (ENOTDIR), or the target name is
// already a directory / already exists with the wrong type (EISDIR/os.ErrExist).
// This happens when an adapter emits the same name as both a file and a
// directory — e.g. the Slack adapter writing a thread reply leaf
// `replies/<ts>.json` while also nesting that reply's children under a
// directory at the same stem. Such a path can never be materialized here, so
// failing the sync cycle on it would wedge the mount forever (bootstrap never
// completes, the teardown writeback flush hangs and is killed at its timeout,
// and the run is marked FAILED). The daemon logs + counts it and moves on.
func isRemotePathCollision(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.EISDIR) ||
		errors.Is(err, os.ErrExist)
}

// isPathLocalMaterializationError reports failures caused by one local path's
// representation or permissions. They differ from process/system failures
// such as EMFILE or ENOSPC: retrying the same provider path cannot make them
// succeed, while aborting the whole page prevents unrelated files from being
// mirrored and wedges the bootstrap checkpoint forever.
func isPathLocalMaterializationError(err error) bool {
	return errors.Is(err, syscall.ENAMETOOLONG) ||
		errors.Is(err, syscall.ELOOP) ||
		errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EROFS)
}

func (s *Syncer) skipPathLocalMaterializationError(remotePath, operation string, err error) bool {
	if !isPathLocalMaterializationError(err) {
		return false
	}
	s.recordSkippedMaterialization(remotePath, operation, err)
	s.state.Counters.PathMaterializationSkipped++
	s.logf("warning: skipping remote file %s after local %s failed: %v; continuing sync cycle", normalizeRemotePath(remotePath), operation, err)
	return true
}

func (s *Syncer) recordSkippedMaterialization(remotePath, operation string, err error) {
	remotePath = normalizeRemotePath(remotePath)
	now := s.now().UTC().Format(time.RFC3339Nano)
	if s.state.SkippedMaterializations == nil {
		s.state.SkippedMaterializations = map[string]skippedMaterialization{}
	}
	record := s.state.SkippedMaterializations[remotePath]
	if record.FirstSeenAt == "" {
		record.FirstSeenAt = now
	}
	record.LastAttemptAt = now
	record.AttemptCount++
	record.Operation = strings.TrimSpace(operation)
	record.LastError = sanitizeOutboxError(err)
	s.state.SkippedMaterializations[remotePath] = record
}

func (s *Syncer) clearSkippedMaterialization(remotePath string) {
	if s.state.SkippedMaterializations == nil {
		return
	}
	delete(s.state.SkippedMaterializations, normalizeRemotePath(remotePath))
	if len(s.state.SkippedMaterializations) == 0 {
		s.state.SkippedMaterializations = nil
	}
}

type skippedMaterialization struct {
	Operation     string `json:"operation,omitempty"`
	FirstSeenAt   string `json:"firstSeenAt"`
	LastAttemptAt string `json:"lastAttemptAt"`
	AttemptCount  int    `json:"attemptCount"`
	LastError     string `json:"lastError"`
}

type trackedFile struct {
	Revision    string `json:"revision"`
	ContentType string `json:"contentType"`
	Encoding    string `json:"encoding,omitempty"`
	Type        string `json:"type,omitempty"`
	Target      string `json:"target,omitempty"`
	Mode        uint32 `json:"mode,omitempty"`
	Hash        string `json:"hash"`
	Dirty       bool   `json:"dirty,omitempty"`
	// LocalRelativePath preserves the identity of a valid user-created local
	// name when the mirror's conservative atomic-write limit would otherwise
	// shorten it. Remote-origin names still use deterministic shortening.
	LocalRelativePath string `json:"localRelativePath,omitempty"`
	// DeletePending is set only by an observed local delete. A missing file
	// during one scan is not enough evidence to delete cloud state.
	DeletePending bool `json:"deletePending,omitempty"`
	// MissingPolls counts consecutive watcherless scans that did not observe a
	// tracked local file. Requiring a second observation prevents the gap
	// between an editor's atomic rename and replacement from becoming a remote
	// delete. It resets as soon as the file is observed again.
	MissingPolls int `json:"missingPolls,omitempty"`
	// Denied — the server denied reading this path. The local copy (if any)
	// has been removed and future syncs ignore it.
	Denied bool `json:"denied,omitempty"`
	// WriteDenied — the server denied creating this path from local. Unlike
	// Denied, the local copy is preserved. Future sync cycles skip the push
	// attempt as long as the file's hash still matches DeniedHash; if the
	// user modifies the file we retry the write on the next cycle.
	WriteDenied bool   `json:"writeDenied,omitempty"`
	DeniedHash  string `json:"deniedHash,omitempty"`
	ReadOnly    bool   `json:"readonly,omitempty"`
}

type githubWorkingTreeMount struct {
	Owner        string
	Repo         string
	RepoRoot     string
	ContentsRoot string
	HeadSHA      string
}

type localSnapshot struct {
	RawContent    []byte
	WireContent   string
	ContentType   string
	Encoding      string
	Type          string
	Target        string
	Mode          uint32
	Hash          string
	LocalPath     string
	SkipWriteback bool
}

type pendingBulkWrite struct {
	remotePath string
	localPath  string
	snapshot   localSnapshot
	tracked    trackedFile
	exists     bool
}

type websocketEvent struct {
	EventID       string             `json:"eventId,omitempty"`
	Type          string             `json:"type"`
	Path          string             `json:"path,omitempty"`
	Revision      string             `json:"revision,omitempty"`
	ContentHash   string             `json:"contentHash,omitempty"`
	ContentType   string             `json:"contentType,omitempty"`
	Content       string             `json:"content,omitempty"`
	Encoding      string             `json:"encoding,omitempty"`
	InlineContent bool               `json:"inlineContent,omitempty"`
	Timestamp     string             `json:"timestamp,omitempty"`
	TypeMetadata  *entryTypeMetadata `json:"typeMetadata,omitempty"`
}

type statusError struct {
	Kind       string `json:"kind"`
	StatusCode int    `json:"statusCode,omitempty"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"message"`
	At         string `json:"at"`
}

type publicState struct {
	WorkspaceID               string                     `json:"workspaceId"`
	RemoteRoot                string                     `json:"remoteRoot"`
	LocalRoot                 string                     `json:"localRoot"`
	Mode                      string                     `json:"mode"`
	SyncMode                  string                     `json:"syncMode,omitempty"`
	IntervalMs                int64                      `json:"intervalMs"`
	LastReconcileAt           string                     `json:"lastReconcileAt,omitempty"`
	LastSuccessfulReconcileAt string                     `json:"lastSuccessfulReconcileAt,omitempty"`
	LastEventAt               string                     `json:"lastEventAt,omitempty"`
	StaleAfter                string                     `json:"staleAfter,omitempty"`
	Status                    string                     `json:"status"`
	States                    publicStateFlags           `json:"states"`
	PendingWriteback          int                        `json:"pendingWriteback"`
	PendingConflicts          int                        `json:"pendingConflicts"`
	DeniedPaths               int                        `json:"deniedPaths"`
	FailedWritebacks          uint64                     `json:"failedWritebacks,omitempty"`
	LastError                 *statusError               `json:"lastError,omitempty"`
	Files                     map[string]publicFileState `json:"files,omitempty"`
	LowMemory                 bool                       `json:"lowMemory,omitempty"`
	// Counters mirrors the in-state telemetry counters so consumers of
	// .relay/state.json can see breaker activity, oversize-writeback
	// drops, and tombstone progress without parsing the private state
	// file. Existing consumers can ignore unknown fields.
	Counters telemetryCounters `json:"counters,omitempty"`
	// Circuit summarises the cloud-error breaker state.
	Circuit *CircuitState `json:"circuit,omitempty"`
	// Outbox summarizes durable upload commands that are waiting for a
	// server ACK, have exhausted retry budget, or have completed.
	Outbox outboxSummary `json:"outbox,omitempty"`
	// LastAppliedRevision is the highest cloud revision the daemon has
	// reconciled. Useful for operator status display.
	LastAppliedRevision string `json:"lastAppliedRevision,omitempty"`
	// Bootstrap surfaces in-progress full-tree bootstrap so operators see
	// "bootstrapping N/M files" instead of a misleading stall. The resume
	// cursor is intentionally NOT exposed (internal-only).
	Bootstrap *bootstrapStatus `json:"bootstrap,omitempty"`
	// ReconcileAgeSecs is seconds elapsed since the last successful reconcile.
	// 0 when no successful reconcile has been recorded yet.
	ReconcileAgeSecs int64 `json:"reconcileAgeSecs,omitempty"`
	// CredExpiresInSecs is seconds until the delegated access token expires.
	// Negative means already expired. Omitted (0) when unknown.
	CredExpiresInSecs int64 `json:"credExpiresInSecs,omitempty"`
	// EventListener is a liveness signal, not an event-volume metric. An idle
	// websocket can be healthy with no new events; a reconnecting or disabled
	// listener is a different operational state and must be surfaced as such.
	EventListener eventListenerHealth `json:"eventListener"`
}

type eventListenerHealth struct {
	Mode            string `json:"mode"`
	Status          string `json:"status"`
	HeartbeatAt     string `json:"heartbeatAt,omitempty"`
	LastConnectedAt string `json:"lastConnectedAt,omitempty"`
	LastAttemptAt   string `json:"lastAttemptAt,omitempty"`
	NextAttemptAt   string `json:"nextAttemptAt,omitempty"`
}

// bootstrapStatus is the public, cursor-free view of bootstrap progress.
type bootstrapStatus struct {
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

type publicStateFlags struct {
	Stale                bool `json:"stale"`
	Offline              bool `json:"offline"`
	Syncing              bool `json:"syncing,omitempty"`
	HasConflicts         bool `json:"hasConflicts"`
	HasPendingWriteback  bool `json:"hasPendingWriteback"`
	OutboxNeedsAttention bool `json:"outboxNeedsAttention,omitempty"`
}

type publicFileState struct {
	Revision    string `json:"revision,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	Encoding    string `json:"encoding,omitempty"`
	Dirty       bool   `json:"dirty,omitempty"`
	Denied      bool   `json:"denied,omitempty"`
	WriteDenied bool   `json:"writeDenied,omitempty"`
	ReadOnly    bool   `json:"readonly,omitempty"`
	Status      string `json:"status"`
}

func NewSyncer(client RemoteClient, opts SyncerOptions) (*Syncer, error) {
	if client == nil {
		return nil, fmt.Errorf("client is required")
	}
	workspace := strings.TrimSpace(opts.WorkspaceID)
	if workspace == "" {
		return nil, fmt.Errorf("workspace id is required")
	}
	localRootRaw := strings.TrimSpace(opts.LocalRoot)
	if localRootRaw == "" {
		return nil, fmt.Errorf("local root is required")
	}
	localRoot := filepath.Clean(localRootRaw)
	remoteRoot := normalizeRemotePath(opts.RemoteRoot)
	if remoteRoot == "" {
		remoteRoot = "/"
	}
	eventProvider := strings.TrimSpace(opts.EventProvider)
	if eventProvider == "" {
		eventProvider = inferProviderFromRoot(remoteRoot)
	}
	stateFileOpt := opts.StateFile
	if strings.TrimSpace(stateFileOpt) == "" && strings.TrimSpace(opts.StateDir) == "" && !opts.ValidateState {
		stateFileOpt = filepath.Join(localRoot, LegacyMountStateFileName)
	}
	statePath, err := ResolveMountStatePath(MountStatePathOptions{
		WorkspaceID:     workspace,
		RemoteRoot:      remoteRoot,
		LocalRoot:       localRoot,
		StateFile:       stateFileOpt,
		StateDir:        opts.StateDir,
		MountKind:       opts.MountKind,
		ValidateOutside: opts.ValidateState,
	})
	if err != nil {
		return nil, err
	}
	stateFile := statePath.StateFile
	if !statePath.Override {
		if removed, cleanupErr := cleanupStaleMountStateTemps(stateFile, time.Now()); cleanupErr != nil {
			if opts.Logger != nil {
				opts.Logger.Printf("warning: failed to clean stale private mount state temp files: %v", cleanupErr)
			}
		} else if removed > 0 && opts.Logger != nil {
			opts.Logger.Printf("removed %d stale private mount state temp file(s)", removed)
		}
	}
	publicStatePath := filepath.Join(localRoot, ".relay", "state.json")
	conflictsDir := filepath.Join(localRoot, ".relay", "conflicts")
	resolvedConflictsDir := filepath.Join(conflictsDir, "resolved")
	mountShadowDir := filepath.Join(localRoot, ".relay", ".mount-shadow")
	deadLetterDir := filepath.Join(localRoot, ".relay", "dead-letter")
	outboxDir := filepath.Join(localRoot, ".relay", "outbox")
	scopes := normalizeScopes(opts.Scopes)
	if len(scopes) == 0 {
		if httpClient, ok := client.(*HTTPClient); ok {
			scopes = parseScopesFromJWT(httpClient.token)
		}
	}
	if err := safefs.MkdirShared(localRoot); err != nil {
		return nil, err
	}
	if err := safefs.MkdirShared(filepath.Join(localRoot, ".relay")); err != nil {
		return nil, err
	}
	if err := safefs.MkdirShared(conflictsDir); err != nil {
		return nil, err
	}
	if err := safefs.MkdirShared(resolvedConflictsDir); err != nil {
		return nil, err
	}
	if err := safefs.MkdirPrivate(mountShadowDir); err != nil {
		return nil, err
	}
	if err := safefs.MkdirShared(deadLetterDir); err != nil {
		return nil, err
	}
	if opts.ValidateState && !statePath.Override {
		if moved, err := QuarantineLegacyMountState(localRoot, statePath.StateDir); err != nil {
			if opts.Logger != nil {
				opts.Logger.Printf("warning: failed to quarantine legacy private mount state: %v", err)
			}
		} else if len(moved) > 0 && opts.Logger != nil {
			opts.Logger.Printf("quarantined %d legacy private mount state file(s) outside mounted tree", len(moved))
		}
	}
	for _, dir := range []string{outboxDir, filepath.Join(outboxDir, "pending"), filepath.Join(outboxDir, "acked"), filepath.Join(outboxDir, "failed")} {
		if err := safefs.MkdirShared(dir); err != nil {
			return nil, err
		}
	}
	websocketEnabled := true
	if opts.WebSocket != nil {
		websocketEnabled = *opts.WebSocket
	}
	rootCtx := opts.RootCtx
	if rootCtx == nil {
		rootCtx = context.Background()
	}
	fullPullEvery := opts.FullPullEvery
	if fullPullEvery == 0 {
		if raw := strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_FULL_PULL_EVERY")); raw != "" {
			if parsed, perr := strconv.Atoi(raw); perr == nil {
				fullPullEvery = parsed
			} else if opts.Logger != nil {
				opts.Logger.Printf("ignoring invalid RELAYFILE_MOUNT_FULL_PULL_EVERY=%q: %v", raw, perr)
			}
		}
		if fullPullEvery == 0 {
			fullPullEvery = defaultFullPullEvery
		}
	}
	fullPullMinInterval := opts.FullPullMinInterval
	if fullPullMinInterval == 0 {
		const env = "RELAYFILE_MOUNT_FULL_PULL_MIN_INTERVAL"
		fallback := func() time.Duration {
			if opts.FullPullEvery != 0 {
				// Explicit cycle cadences retain their historical semantics
				// unless the caller also opts into the wall-clock guard.
				return -1
			}
			return defaultFullPullMinInterval
		}
		if raw := strings.TrimSpace(os.Getenv(env)); raw != "" {
			if raw == "-1" {
				fullPullMinInterval = -1
			} else if parsed, err := time.ParseDuration(raw); err == nil && parsed != 0 {
				fullPullMinInterval = parsed
			} else {
				fullPullMinInterval = fallback()
				if opts.Logger != nil {
					opts.Logger.Printf("ignoring invalid or zero %s=%q; using fallback %s", env, raw, fullPullMinInterval)
				}
			}
		} else {
			fullPullMinInterval = fallback()
		}
	}
	bootstrapMaxFilesPerCycle := resolveBootstrapMaxFilesPerCycle(opts.BootstrapMaxFilesPerCycle, opts.Logger)
	cursorTimeout := resolveDurationEnv(opts.CursorTimeout, "RELAYFILE_CURSOR_TIMEOUT", defaultCursorTimeout, opts.Logger)
	if cursorTimeout <= 0 {
		cursorTimeout = defaultCursorTimeout
	}
	bootstrapTimeout := resolveDurationEnv(opts.BootstrapTimeout, "RELAYFILE_BOOTSTRAP_TIMEOUT", defaultBootstrapTimeout, opts.Logger)
	bootstrapIdleTimeout := resolveDurationEnv(0, "RELAYFILE_BOOTSTRAP_IDLE_TIMEOUT", defaultBootstrapIdleTimeout, opts.Logger)
	if bootstrapIdleTimeout <= 0 {
		bootstrapIdleTimeout = defaultBootstrapIdleTimeout
	}
	bootstrapStallCycles := resolveBootstrapStallCycles(opts.BootstrapStallCycles, opts.Logger)
	bootstrapMaxDirectories := resolveBootstrapMaxDirectories(opts.BootstrapMaxDirectories, opts.Logger)
	exportTimeout := resolveDurationEnv(opts.ExportTimeout, "RELAYFILE_EXPORT_TIMEOUT", defaultExportTimeout, opts.Logger)
	if exportTimeout <= 0 {
		exportTimeout = defaultExportTimeout
	}
	githubTarSeedTimeout := resolveDurationEnv(opts.GithubTarSeedTimeout, "RELAYFILE_GITHUB_TAR_SEED_TIMEOUT", defaultGithubTarSeedTimeout, opts.Logger)
	if githubTarSeedTimeout <= 0 {
		githubTarSeedTimeout = defaultGithubTarSeedTimeout
	}
	outboxFlushTimeout := resolveDurationEnv(opts.OutboxFlushTimeout, "RELAYFILE_OUTBOX_TIMEOUT", defaultOutboxFlushTimeout, opts.Logger)
	if outboxFlushTimeout <= 0 {
		outboxFlushTimeout = defaultOutboxFlushTimeout
	}
	// The export's own deadline MUST elapse before the bootstrap context can
	// be canceled so a slow export yields to the resumable tree pull while the
	// bootstrap ctx is still alive. Clamp to a fraction of the active bootstrap
	// window so misconfiguration can't let the export outlive either the
	// no-progress watchdog or a hard bootstrap cap (a positive
	// RELAYFILE_BOOTSTRAP_TIMEOUT would otherwise cancel the parent ctx before
	// the export sub-deadline, defeating the same-cycle tree fall-through and
	// re-creating the #1499/#1516 stall loop).
	maxBootstrapSubdeadline := bootstrapIdleTimeout * 3 / 4
	if bootstrapTimeout > 0 {
		hardCapMax := bootstrapTimeout * 3 / 4
		if maxBootstrapSubdeadline <= 0 || hardCapMax < maxBootstrapSubdeadline {
			maxBootstrapSubdeadline = hardCapMax
		}
	}
	if maxBootstrapSubdeadline > 0 && exportTimeout > maxBootstrapSubdeadline {
		if opts.Logger != nil {
			opts.Logger.Printf("clamping exportTimeout from %s to %s (must stay strictly under the active bootstrap window — no-progress watchdog %s, hard cap %s — so the export yields to the resumable tree pull before the bootstrap ctx is canceled)", exportTimeout, maxBootstrapSubdeadline, bootstrapIdleTimeout, bootstrapTimeout)
		}
		exportTimeout = maxBootstrapSubdeadline
	}
	if maxBootstrapSubdeadline > 0 && githubTarSeedTimeout > maxBootstrapSubdeadline {
		if opts.Logger != nil {
			opts.Logger.Printf("clamping githubTarSeedTimeout from %s to %s (must stay strictly under the active bootstrap window — no-progress watchdog %s, hard cap %s — so the seed yields to the resumable tree pull before the bootstrap ctx is canceled)", githubTarSeedTimeout, maxBootstrapSubdeadline, bootstrapIdleTimeout, bootstrapTimeout)
		}
		githubTarSeedTimeout = maxBootstrapSubdeadline
	}
	readNotReadyTTL := resolveDurationEnv(opts.IncrementalReadNotReadyTTL, "RELAYFILE_INCREMENTAL_READ_NOT_READY_TTL", defaultIncrementalReadNotReadyTTL, opts.Logger)
	if readNotReadyTTL <= 0 {
		readNotReadyTTL = defaultIncrementalReadNotReadyTTL
	}
	forceFullReconcile := false
	if opts.ForceFullReconcile != nil {
		forceFullReconcile = *opts.ForceFullReconcile
	} else if raw := strings.TrimSpace(os.Getenv("RELAYFILE_FORCE_FULL_RECONCILE")); raw != "" {
		if parsed, perr := strconv.ParseBool(raw); perr == nil {
			forceFullReconcile = parsed
		} else if opts.Logger != nil {
			opts.Logger.Printf("ignoring invalid RELAYFILE_FORCE_FULL_RECONCILE=%q: %v", raw, perr)
		}
	}
	lazyRepos := false
	if opts.LazyRepos != nil {
		lazyRepos = *opts.LazyRepos
	} else if raw := strings.TrimSpace(os.Getenv("RELAYFILE_LAZY_REPOS")); raw != "" {
		if parsed, perr := strconv.ParseBool(raw); perr == nil {
			lazyRepos = parsed
		} else if opts.Logger != nil {
			opts.Logger.Printf("ignoring invalid RELAYFILE_LAZY_REPOS=%q: %v", raw, perr)
		}
	} else if raw := strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_LAZY_GITHUB_REPOS")); raw != "" {
		if parsed, perr := strconv.ParseBool(raw); perr == nil {
			lazyRepos = parsed
		} else if opts.Logger != nil {
			opts.Logger.Printf("ignoring invalid RELAYFILE_MOUNT_LAZY_GITHUB_REPOS=%q: %v", raw, perr)
		}
	}
	lazySkipUntrackedPush := true
	if opts.LazySkipUntrackedPush != nil {
		lazySkipUntrackedPush = *opts.LazySkipUntrackedPush
	} else if raw := strings.TrimSpace(os.Getenv("RELAYFILE_LAZY_SKIP_UNTRACKED_PUSH")); raw != "" {
		if parsed, perr := strconv.ParseBool(raw); perr == nil {
			lazySkipUntrackedPush = parsed
		} else if opts.Logger != nil {
			opts.Logger.Printf("ignoring invalid RELAYFILE_LAZY_SKIP_UNTRACKED_PUSH=%q: %v", raw, perr)
		}
	}
	lowMemory := false
	if opts.LowMemory != nil {
		lowMemory = *opts.LowMemory
	} else if raw := strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_LOW_MEMORY")); raw != "" {
		if parsed, perr := strconv.ParseBool(raw); perr == nil {
			lowMemory = parsed
		} else if opts.Logger != nil {
			opts.Logger.Printf("ignoring invalid RELAYFILE_MOUNT_LOW_MEMORY=%q: %v", raw, perr)
		}
	}
	bulkFlushThreshold := defaultBulkFlushThreshold
	if lowMemory {
		bulkFlushThreshold = 16
	}
	var closeScheduler *CloseScheduler
	var rollingCoalescer *RollingDigestCoalescer
	if opts.DigestSource != nil {
		tz, err := digest.ResolveTZ(digest.WorkspaceTZConfig{Timezone: opts.DigestTimezone})
		if err != nil {
			return nil, err
		}
		closeScheduler = &CloseScheduler{
			MountRoot: localRoot,
			TZ:        tz,
			Providers: append([]string(nil), opts.DigestProviders...),
			Source:    opts.DigestSource,
			Now:       opts.DigestNow,
		}
		rollingCoalescer = &RollingDigestCoalescer{
			Interval: 30 * time.Second,
			Now:      opts.DigestNow,
		}
	}
	githubWorkingTree := detectGithubWorkingTreeMount(remoteRoot)
	var cache *objectCache
	if root := strings.TrimSpace(opts.ObjectCacheRoot); root != "" {
		cache = &objectCache{root: root}
	} else if _, ok := client.(*HTTPClient); ok {
		cache = defaultObjectCache()
	}
	// Create the owned lifecycle context only after every constructor path that
	// can still return an error. From here it is transferred directly to the
	// Syncer and released by Close.
	backgroundCtx, backgroundCancel := context.WithCancel(rootCtx)
	return &Syncer{
		client:                    client,
		objectCache:               cache,
		workspace:                 workspace,
		remoteRoot:                remoteRoot,
		localRoot:                 localRoot,
		localDir:                  localRoot,
		stateFile:                 stateFile,
		publicStatePath:           publicStatePath,
		conflictsDir:              conflictsDir,
		resolvedConflictsDir:      resolvedConflictsDir,
		mountShadowDir:            mountShadowDir,
		deadLetterDir:             deadLetterDir,
		outboxDir:                 outboxDir,
		eventProvider:             eventProvider,
		scopedChild:               opts.ScopedChild,
		scopes:                    scopes,
		websocket:                 websocketEnabled,
		recoverStartupDrift:       true,
		rootCtx:                   rootCtx,
		backgroundCtx:             backgroundCtx,
		backgroundCancel:          backgroundCancel,
		logger:                    opts.Logger,
		denialLogPath:             filepath.Join(localRoot, ".relay", "permissions-denied.log"),
		bulkFlushThreshold:        bulkFlushThreshold,
		bulkUploadConcurrency:     bulkUploadConcurrencyFromEnv(opts.Logger),
		mode:                      strings.TrimSpace(opts.Mode),
		pullOnly:                  normalizeSyncMode(opts.SyncMode) == "pull-only",
		writeOnly:                 normalizeSyncMode(opts.SyncMode) == "write-only",
		interval:                  opts.Interval,
		fullPullEvery:             fullPullEvery,
		fullPullMinInterval:       fullPullMinInterval,
		bootstrapMaxFilesPerCycle: bootstrapMaxFilesPerCycle,
		cursorTimeout:             cursorTimeout,
		exportTimeout:             exportTimeout,
		githubTarSeedTimeout:      githubTarSeedTimeout,
		outboxFlushTimeout:        outboxFlushTimeout,
		bootstrapTimeout:          bootstrapTimeout,
		bootstrapIdleTimeout:      bootstrapIdleTimeout,
		bootstrapStallCycles:      bootstrapStallCycles,
		bootstrapMaxDirectories:   bootstrapMaxDirectories,
		readNotReadyTTL:           readNotReadyTTL,
		forceFullReconcile:        forceFullReconcile,
		oversizedLogged:           map[string]struct{}{},
		quarantinedPaths:          map[string]struct{}{},
		lazyRepos:                 lazyRepos,
		lazySkipUntrackedPush:     lazySkipUntrackedPush,
		lowMemory:                 lowMemory,
		layoutRegistrar:           opts.ProviderLayoutRegistrar,
		githubWorkingTree:         githubWorkingTree,
		closeScheduler:            closeScheduler,
		rollingCoalescer:          rollingCoalescer,
		circuit:                   NewCloudErrorCircuit(),
		maxOutboxAttempts:         defaultOutboxMaxAttempts,
		nowFn:                     opts.Now,
		state: mountState{
			WorkspaceID: workspace,
			RemoteRoot:  remoteRoot,
			LocalRoot:   localRoot,
			Files:       map[string]trackedFile{},
		},
	}, nil
}

// Close cancels and joins every deferred receipt and checkpoint writer owned by
// the Syncer. Callers must stop admitting foreground work before calling Close.
// Close is idempotent and does not return until no owned background task can
// write beneath the mount root.
func (s *Syncer) Close() {
	if s == nil {
		return
	}
	s.backgroundMu.Lock()
	if !s.backgroundClosed {
		s.backgroundClosed = true
		if s.backgroundCancel != nil {
			s.backgroundCancel()
		}
	}
	s.backgroundMu.Unlock()
	// A websocket reader owns a second receive goroutine and may be blocked in
	// the transport even after its context is canceled. Closing the connection
	// wakes that read; both goroutines are joined through backgroundWG below.
	s.ResetWebSocket()

	// Prevent a pending checkpoint timer from becoming a writer after shutdown.
	// Timers whose callbacks already started remain counted in backgroundWG and
	// are joined below.
	s.checkpointMu.Lock()
	s.checkpointVersion++
	if s.checkpointTimer != nil && s.checkpointTimer.Stop() {
		s.backgroundWG.Done()
		s.checkpointDeferred = true
	}
	s.checkpointTimer = nil
	s.checkpointStarted = time.Time{}
	s.checkpointMu.Unlock()

	s.backgroundWG.Wait()

	// A coalesced checkpoint that was still pending (or was requested while
	// workers drained) must not be discarded: it carries private recovery
	// state the next mount reads before its first reconcile. Flush it once,
	// synchronously, now that no background writer remains.
	s.checkpointMu.Lock()
	flush := s.checkpointDeferred
	s.checkpointDeferred = false
	s.checkpointMu.Unlock()
	if flush {
		s.mu.Lock()
		err := s.savePrivateState()
		s.mu.Unlock()
		if err != nil {
			s.logf("final local-write checkpoint failed during shutdown: %v", err)
		}
	}
}

func (s *Syncer) startBackground(run func(context.Context)) bool {
	s.backgroundMu.Lock()
	defer s.backgroundMu.Unlock()
	if s.backgroundClosed {
		return false
	}
	ctx := s.backgroundCtx
	if ctx == nil {
		ctx = context.Background()
	}
	s.backgroundWG.Add(1)
	go func() {
		defer s.backgroundWG.Done()
		run(ctx)
	}()
	return true
}

// Circuit returns the cloud-error breaker for tests and status reporters.
func (s *Syncer) Circuit() *CloudErrorCircuit { return s.circuit }

// SetCredentialExpiry records the RFC3339 expiry of the delegated access token
// so it can be surfaced in the public state as credExpiresInSecs. Call this
// from the CLI layer whenever credentials are loaded or refreshed.
func (s *Syncer) SetCredentialExpiry(expiresAt string) {
	s.mu.Lock()
	s.credExpiresAt = strings.TrimSpace(expiresAt)
	s.mu.Unlock()
}

// NewFileWatcher creates a watcher with the same local/remote mapping as this
// Syncer so path-collision guards cannot diverge between event and scan paths.
func (s *Syncer) NewFileWatcher(onChange func(string, fsnotify.Op)) (*FileWatcher, error) {
	return s.NewFileWatcherWithTimings(FileWatcherTimings{}, onChange)
}

// NewFileWatcherWithTimings creates the same topology-safe watcher while
// allowing the mount daemon and certification harnesses to tune settle delays.
func (s *Syncer) NewFileWatcherWithTimings(timings FileWatcherTimings, onChange func(string, fsnotify.Op)) (*FileWatcher, error) {
	if !recursiveWatcherAllowed() {
		return nil, fmt.Errorf("%w: fsnotify uses descriptor-per-file kqueue on macOS; continuing with polling reconciliation (set RELAYFILE_MOUNT_FORCE_RECURSIVE_WATCHER=1 only for a deliberately small mirror)", ErrRecursiveWatcherUnsafe)
	}
	watcher, err := NewFileWatcherForTopologyWithTimings(s.localRoot, s.remoteRoot, s.scopedChild, timings, onChange)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.localWatcherActive = true
	s.mu.Unlock()
	return watcher, nil
}

// EnablePollingLocalChangeDetection makes each existing local-tree scan treat
// hash drift and missing tracked files as explicit local mutations. Mount loops
// call this only when their recursive watcher cannot run. scanLocalFiles already
// hashes the tree on every reconciliation, so this changes write eligibility
// without adding another traversal.
func (s *Syncer) EnablePollingLocalChangeDetection() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pollLocalChanges = true
}

func parseScopesFromJWT(token string) []string {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return nil
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims struct {
		Scopes []string `json:"scopes"`
	}
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil
	}
	return claims.Scopes
}

func (s *Syncer) SyncOnce(ctx context.Context) error {
	return s.sync(ctx, false)
}

func (s *Syncer) Reconcile(ctx context.Context) error {
	return s.sync(ctx, true)
}

// StaleAliasSkips returns the number of stale provider-layout-alias events the
// most recent reconcile cycle drained without waiting the read-not-ready TTL.
// Operators use this (via `relayfile pull` / `workspace status`) to confirm the
// stuck-event drain is making progress.
func (s *Syncer) StaleAliasSkips() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.staleAliasSkips
}

// BacklogDraining reports whether the events feed still has unprocessed pages
// after the most recent cycle (e.g. the cycle was canceled mid-drain). The CLI
// uses this to tell the operator to re-run or run `writeback skip-stuck`.
func (s *Syncer) BacklogDraining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.IncrementalBacklogDraining
}

// SkipStuck is the operator escape hatch for a wedged events cursor. It runs a
// reconcile cycle that drops every read-404 ("not readable yet") event
// immediately — without waiting the read-not-ready TTL — so the cursor walks
// forward past consecutive stuck events in one invocation. max bounds the
// number of events dropped (0 = unbounded). It returns the number of stuck
// events skipped along with any reconcile error.
func (s *Syncer) SkipStuck(ctx context.Context, max int) (int, error) {
	s.mu.Lock()
	if s.syncActive {
		s.mu.Unlock()
		return 0, errors.New("sync already in progress")
	}
	s.syncActive = true
	s.skipStuckMode = true
	s.skipStuckMax = max
	s.skipStuckCount = 0
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.skipStuckMode = false
		s.skipStuckMax = 0
		s.syncActive = false
		s.mu.Unlock()
	}()
	err := s.syncReserved(ctx, true)
	s.mu.Lock()
	count := s.skipStuckCount
	s.mu.Unlock()
	return count, err
}

// FlushOutboxOnce uploads only persisted durable outbox records and exits
// without reconciling the local mirror. It is intentionally O(outbox): no
// local tree scan, pushLocal, pullRemote, websocket, or digest work.
func (s *Syncer) FlushOutboxOnce(ctx context.Context) error {
	if s.pullOnly {
		return errors.New("outbox flush is disabled in pull-only sync mode")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.loadState(); err != nil {
		return err
	}
	if err := s.flushOutboxRecords(ctx, nil, true, true); err != nil {
		s.markSyncError(err)
		_ = s.saveStateWithoutLocalScan()
		return err
	}
	outbox := s.summarizeOutbox()
	if outbox.NeedsAttention > 0 {
		err := fmt.Errorf("outbox needs attention: %d command(s)", outbox.NeedsAttention)
		s.markSyncError(err)
		_ = s.saveStateWithoutLocalScan()
		return err
	}
	if outbox.Pending > 0 {
		err := fmt.Errorf("outbox pending remains: %d command(s)", outbox.Pending)
		s.markSyncError(err)
		_ = s.saveStateWithoutLocalScan()
		return err
	}
	s.markSyncSuccess()
	return s.saveStateWithoutLocalScan()
}

// PushLocalAndFlushOnce ingests pending local writeback drafts with a single
// pushLocal pass, then flushes the durable outbox, and exits — without
// pullRemote, digest, websocket, or a full reconcile cycle.
//
// It is the teardown drain. Local writeback drafts are normally ingested into
// the outbox by the running daemon's sync cycle (watcher + pushLocal). A draft
// written after that daemon's last cycle and just before shutdown — e.g. a
// final fire-and-forget reply right before a one-shot sandbox is torn down — is
// still on disk but not yet in the outbox, so FlushOutboxOnce (outbox-only, no
// local scan) silently drops it. Running pushLocal here, in the fresh cleanup
// process that scans the on-disk mirror, ingests those drafts before flushing.
//
// The local scan is the cost (the same O(tree) work FlushOutboxOnce exists to
// avoid), so callers should invoke this only when pending local writes are
// detected and keep FlushOutboxOnce for the no-pending-writes fast path. Unlike
// a full reconcile it still skips pullRemote/digest/websocket, so it cannot
// reintroduce the pull-side flush-124 stalls.
func (s *Syncer) PushLocalAndFlushOnce(ctx context.Context) error {
	if s.pullOnly {
		return errors.New("local push is disabled in pull-only sync mode")
	}
	// Same top-of-cycle invariant as syncReserved: pushLocal scans and mutates
	// the local mirror, so refuse to run if the mount root was wiped/clobbered
	// (recovery is gated behind --reset-after-clobber). FlushOutboxOnce skips
	// this because it is outbox-only and never touches the mirror.
	if err := s.assertMountRootInvariant(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.loadState(); err != nil {
		return err
	}
	s.retainPushLocalScan = true
	s.lastPushLocalScan = nil
	defer func() {
		s.retainPushLocalScan = false
		s.lastPushLocalScan = nil
	}()
	conflicted, err := s.pushLocal(ctx)
	if err != nil {
		s.markSyncError(err)
		_ = s.saveStateWithoutLocalScan()
		return err
	}
	if err := s.flushOutboxRecords(ctx, conflicted, true, true); err != nil {
		s.markSyncError(err)
		_ = s.saveStateWithoutLocalScan()
		return err
	}
	outbox := s.summarizeOutbox()
	if outbox.NeedsAttention > 0 {
		err := fmt.Errorf("outbox needs attention: %d command(s)", outbox.NeedsAttention)
		s.markSyncError(err)
		_ = s.saveStateWithoutLocalScan()
		return err
	}
	if outbox.Pending > 0 {
		err := fmt.Errorf("outbox pending remains: %d command(s)", outbox.Pending)
		s.markSyncError(err)
		_ = s.saveStateWithoutLocalScan()
		return err
	}
	s.markSyncSuccess()
	if s.lastPushLocalScan != nil {
		// pushLocal just walked and hashed the tree. Reuse that scan rather
		// than hashing every file a third time. The public state reads only
		// presence and skip status from it, and the flush can remove local
		// files (e.g. materializeSchemaInvalid deletes a rejected new draft),
		// so first drop entries whose files have since vanished.
		return s.saveStateWithLocalFiles(s.dropVanishedPushScanEntries(s.lastPushLocalScan))
	}
	return s.saveState()
}

// CheckpointAndSeal is the teardown boundary for a managed mount. It drains
// missed local writes (including deletes), proves the local tree is stable
// across repeated hash scans, and asks Relayfile to issue a one-use seal from
// its own durable digest/cursor under the server mutation lock.
//
// The caller must already have stopped the agent at a turn boundary. No
// filesystem API can prevent an unrelated process from writing after this
// method returns; changes during the operation are detected and fail closed.
func (s *Syncer) CheckpointAndSeal(ctx context.Context, options CheckpointAndSealOptions) (CheckpointSeal, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sessionID := strings.TrimSpace(options.SessionID)
	if !checkpointSessionPattern.MatchString(sessionID) || options.Generation == 0 || options.TTLSeconds < 0 || options.TTLSeconds > int(MaxCheckpointSealTTL/time.Second) {
		return CheckpointSeal{}, fmt.Errorf("%w: invalid checkpoint session, generation, or TTL", ErrCheckpointNonConverged)
	}
	if err := ctx.Err(); err != nil {
		return CheckpointSeal{}, fmt.Errorf("%w: %v", ErrCheckpointNonConverged, err)
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	if s.pullOnly {
		return CheckpointSeal{}, fmt.Errorf("%w: pull-only mounts cannot drain local changes", ErrCheckpointNonConverged)
	}
	if len(s.scopes) > 0 && !checkpointScopeGrantsOpsRead(s.scopes) {
		return CheckpointSeal{}, fmt.Errorf("%w: checkpoint drain requires ops:read to settle asynchronous write receipts", ErrCheckpointNonConverged)
	}
	if s.remoteRoot != "/" {
		return CheckpointSeal{}, fmt.Errorf("%w: live checkpoint v1 supports only the full remote root /", ErrCheckpointUnmanagedRoot)
	}
	issuer, ok := s.client.(checkpointSealClient)
	if !ok {
		return CheckpointSeal{}, fmt.Errorf("%w: server/client checkpoint seal contract unavailable", ErrCheckpointNonConverged)
	}
	if err := s.assertManagedCheckpointRoot(); err != nil {
		return CheckpointSeal{}, err
	}
	if err := s.assertMountRootInvariant(); err != nil {
		return CheckpointSeal{}, err
	}

	s.localMutationMu.Lock()
	defer s.localMutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadState(); err != nil {
		return CheckpointSeal{}, fmt.Errorf("%w: load private mount state: %v", ErrCheckpointUnmanagedRoot, err)
	}
	if !s.state.BootstrapComplete {
		return CheckpointSeal{}, fmt.Errorf("%w: mount bootstrap is incomplete", ErrCheckpointNonConverged)
	}
	if s.localWatcherActive {
		return CheckpointSeal{}, fmt.Errorf("%w: sealing requires a stopped, watcherless mount", ErrCheckpointNonConverged)
	}
	if len(s.state.QuarantinedPaths) > 0 || len(s.state.SkippedMaterializations) > 0 || s.state.IncrementalBacklogDraining || s.state.IncrementalCheckpoint != nil || len(s.state.IncrementalReadNotReadySince) > 0 {
		return CheckpointSeal{}, fmt.Errorf("%w: mount has quarantined, skipped, or incomplete remote state", ErrCheckpointNonConverged)
	}

	// The daemon may have been stopped before its watcher observed the final
	// mutation. Force watcherless detection and run two passes so missing-file
	// deletion uses its existing two-observation safety gate.
	previousPolling := s.pollLocalChanges
	previousRecovery := s.recoverStartupDrift
	previousRootCtx := s.rootCtx
	s.pollLocalChanges = true
	s.recoverStartupDrift = true
	s.rootCtx = ctx
	defer func() {
		s.pollLocalChanges = previousPolling
		s.recoverStartupDrift = previousRecovery
		s.rootCtx = previousRootCtx
	}()
	for pass := 0; pass < 2; pass++ {
		conflicted, err := s.pushLocal(ctx)
		if err != nil {
			return CheckpointSeal{}, fmt.Errorf("%w: drain local changes: %v", ErrCheckpointNonConverged, err)
		}
		if len(conflicted) > 0 {
			return CheckpointSeal{}, fmt.Errorf("%w: %d conflict(s) materialized during drain", ErrCheckpointNonConverged, len(conflicted))
		}
		if err := s.settleCheckpointOutbox(ctx); err != nil {
			return CheckpointSeal{}, fmt.Errorf("%w: settle durable outbox: %v", ErrCheckpointNonConverged, err)
		}
	}
	health, err := s.checkpointVerificationHealthLocked()
	if err != nil {
		return CheckpointSeal{}, fmt.Errorf("%w: inspect final drain health: %v", ErrCheckpointNonConverged, err)
	}
	if health.PendingWriteback != 0 || health.Conflicts != 0 || health.OutboxPending != 0 || health.OutboxNeedsAttention {
		return CheckpointSeal{}, fmt.Errorf("%w: final drain pendingWriteback=%d conflicts=%d outboxPending=%d outboxNeedsAttention=%t", ErrCheckpointNonConverged, health.PendingWriteback, health.Conflicts, health.OutboxPending, health.OutboxNeedsAttention)
	}
	s.markSyncSuccess()
	if err := s.saveStateWithoutLocalScan(); err != nil {
		return CheckpointSeal{}, fmt.Errorf("persist drained mount state: %w", err)
	}

	firstDigest, err := s.checkpointLocalDigestLocked()
	if err != nil {
		return CheckpointSeal{}, err
	}
	s.runCheckpointTestHook("after-first-scan")
	secondDigest, err := s.checkpointLocalDigestLocked()
	if err != nil {
		return CheckpointSeal{}, fmt.Errorf("%w: %v", ErrCheckpointConcurrentMutation, err)
	}
	if firstDigest != secondDigest {
		return CheckpointSeal{}, ErrCheckpointConcurrentMutation
	}

	seal, err := issuer.IssueCheckpointSeal(ctx, s.workspace, CheckpointSealRequest{
		Root:                   s.remoteRoot,
		SessionID:              sessionID,
		Generation:             options.Generation,
		ExpectedDigest:         secondDigest,
		TTLSeconds:             options.TTLSeconds,
		IssuanceIdempotencyKey: checkpointIssuanceIdempotencyKey(s.workspace, s.remoteRoot, sessionID, options.Generation, secondDigest, options.TTLSeconds),
	})
	if err != nil {
		return CheckpointSeal{}, fmt.Errorf("%w: issue authoritative server seal: %w", ErrCheckpointNonConverged, err)
	}
	s.runCheckpointTestHook("after-issue")
	finalDigest, err := s.checkpointLocalDigestLocked()
	if err != nil {
		return CheckpointSeal{}, fmt.Errorf("%w: %v", ErrCheckpointConcurrentMutation, err)
	}
	if finalDigest != secondDigest || seal.Digest != secondDigest || seal.WorkspaceID != s.workspace || seal.Root != s.remoteRoot || seal.SessionID != sessionID || seal.Generation != options.Generation || strings.TrimSpace(seal.SealToken) == "" {
		return CheckpointSeal{}, ErrCheckpointConcurrentMutation
	}
	return seal, nil
}

func checkpointIssuanceIdempotencyKey(workspaceID, root, sessionID string, generation uint64, digest string, ttlSeconds int) string {
	h := sha256.New()
	for _, value := range []string{
		strings.TrimSpace(workspaceID), root, strings.TrimSpace(sessionID),
		strconv.FormatUint(generation, 10), strings.TrimSpace(digest), strconv.Itoa(ttlSeconds),
	} {
		_, _ = fmt.Fprintf(h, "%d:%s\x00", len(value), value)
	}
	return "checkpoint-issue-" + hex.EncodeToString(h.Sum(nil)[:16])
}

// HandbackCheckpoint drains a stopped destination and atomically releases its
// server-side ownership back to the original source. It intentionally does not
// issue a second seal (which would be the same-generation replay); the original
// consumer identity and an independent handback key bind this transition.
func (s *Syncer) HandbackCheckpoint(ctx context.Context, consumed CheckpointSeal, consumerKey, handbackKey string) (CheckpointSealOwnership, CheckpointVerificationHealth, error) {
	var health CheckpointVerificationHealth
	if ctx == nil {
		ctx = context.Background()
	}
	consumerKey = strings.TrimSpace(consumerKey)
	handbackKey = strings.TrimSpace(handbackKey)
	if err := validateConsumedCheckpointReceipt(consumed); err != nil || !checkpointSessionPattern.MatchString(consumerKey) || !checkpointSessionPattern.MatchString(handbackKey) {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: invalid consumed receipt or handback identity", ErrCheckpointNonConverged)
	}
	if err := ctx.Err(); err != nil {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: %v", ErrCheckpointNonConverged, err)
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	if s.pullOnly {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: pull-only mounts cannot drain local changes", ErrCheckpointNonConverged)
	}
	if len(s.scopes) > 0 && !checkpointScopeGrantsOpsRead(s.scopes) {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: handback drain requires ops:read to settle asynchronous write receipts", ErrCheckpointNonConverged)
	}
	if s.remoteRoot != "/" || consumed.Root != "/" || consumed.WorkspaceID != s.workspace {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: handback v1 requires the exact full workspace root", ErrCheckpointUnmanagedRoot)
	}
	handbackClient, ok := s.client.(checkpointSealHandbackClient)
	if !ok {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: server/client checkpoint handback contract unavailable", ErrCheckpointNonConverged)
	}
	if err := s.assertManagedCheckpointRoot(); err != nil {
		return CheckpointSealOwnership{}, health, err
	}
	if err := s.assertMountRootInvariant(); err != nil {
		return CheckpointSealOwnership{}, health, err
	}

	s.localMutationMu.Lock()
	defer s.localMutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadState(); err != nil {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: load private mount state: %v", ErrCheckpointUnmanagedRoot, err)
	}
	if !s.state.BootstrapComplete {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: destination mount bootstrap is incomplete", ErrCheckpointNonConverged)
	}
	if s.localWatcherActive {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: handback requires a stopped, watcherless destination verifier", ErrCheckpointNonConverged)
	}
	if len(s.state.QuarantinedPaths) > 0 || len(s.state.SkippedMaterializations) > 0 || s.state.IncrementalBacklogDraining || s.state.IncrementalCheckpoint != nil || len(s.state.IncrementalReadNotReadySince) > 0 {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: destination has quarantined, skipped, or incomplete remote state", ErrCheckpointNonConverged)
	}

	previousPolling := s.pollLocalChanges
	previousRecovery := s.recoverStartupDrift
	previousRootCtx := s.rootCtx
	s.pollLocalChanges = true
	s.recoverStartupDrift = true
	s.rootCtx = ctx
	defer func() {
		s.pollLocalChanges = previousPolling
		s.recoverStartupDrift = previousRecovery
		s.rootCtx = previousRootCtx
	}()
	for pass := 0; pass < 2; pass++ {
		conflicted, err := s.pushLocal(ctx)
		if err != nil {
			return CheckpointSealOwnership{}, health, fmt.Errorf("%w: drain destination changes: %v", ErrCheckpointNonConverged, err)
		}
		if len(conflicted) > 0 {
			return CheckpointSealOwnership{}, health, fmt.Errorf("%w: %d conflict(s) materialized during handback drain", ErrCheckpointNonConverged, len(conflicted))
		}
		if err := s.settleCheckpointOutbox(ctx); err != nil {
			return CheckpointSealOwnership{}, health, fmt.Errorf("%w: settle destination outbox: %v", ErrCheckpointNonConverged, err)
		}
	}
	var err error
	health, err = s.checkpointVerificationHealthLocked()
	if err != nil {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: inspect handback health: %v", ErrCheckpointNonConverged, err)
	}
	if health.PendingWriteback != 0 || health.Conflicts != 0 || health.OutboxPending != 0 || health.OutboxNeedsAttention {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: handback pendingWriteback=%d conflicts=%d outboxPending=%d outboxNeedsAttention=%t", ErrCheckpointNonConverged, health.PendingWriteback, health.Conflicts, health.OutboxPending, health.OutboxNeedsAttention)
	}
	s.markSyncSuccess()
	if err := s.saveStateWithoutLocalScan(); err != nil {
		return CheckpointSealOwnership{}, health, fmt.Errorf("persist handback mount state: %w", err)
	}
	firstDigest, err := s.checkpointLocalDigestLocked()
	if err != nil {
		return CheckpointSealOwnership{}, health, err
	}
	s.runCheckpointTestHook("handback-after-first-scan")
	secondDigest, err := s.checkpointLocalDigestLocked()
	if err != nil || firstDigest != secondDigest {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: destination changed during handback", ErrCheckpointConcurrentMutation)
	}
	request := CheckpointSealHandbackRequest{
		Phase:  CheckpointHandbackPhasePrepare,
		SealID: consumed.SealID, Root: consumed.Root, SessionID: consumed.SessionID,
		Generation: consumed.Generation, ConsumedAt: consumed.ConsumedAt,
		ConsumerIdempotencyKey: consumerKey, HandbackIdempotencyKey: handbackKey,
		ExpectedDigest: secondDigest,
	}
	prepared, err := handbackClient.HandbackCheckpointSeal(ctx, s.workspace, request)
	if err != nil {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: prepare destination handback: %w", ErrCheckpointNonConverged, err)
	}
	// A commit can succeed durably while its response is lost. Exact retries
	// restart at prepare; the server returns the already-released proof bound to
	// the same handback key and digest. Accept that terminal replay rather than
	// requiring a second (impossible) transition.
	if prepared.Status == "released" {
		if prepared.SealID != consumed.SealID || prepared.WorkspaceID != s.workspace || prepared.Root != "/" || prepared.SessionID != consumed.SessionID || prepared.Generation != consumed.Generation ||
			prepared.Digest != secondDigest || !checkpointEventCursorPattern.MatchString(prepared.EventCursor) || !checkpointRevisionPattern.MatchString(strings.TrimSpace(prepared.WorkspaceRevision)) || prepared.ConsumedAt != consumed.ConsumedAt || strings.TrimSpace(prepared.PreparedAt) == "" || strings.TrimSpace(prepared.ReleasedAt) == "" || prepared.SourceResumedAt != "" {
			return CheckpointSealOwnership{}, health, fmt.Errorf("%w: server returned a changed released handback replay", ErrCheckpointNonConverged)
		}
		for _, raw := range []string{prepared.PreparedAt, prepared.ReleasedAt} {
			if _, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); err != nil {
				return CheckpointSealOwnership{}, health, fmt.Errorf("%w: server returned malformed released handback replay time", ErrCheckpointNonConverged)
			}
		}
		// The released proof is durable recovery for a commit whose response was
		// lost. It still cannot be reported as a successful local handback until
		// a scan performed after this RPC proves no process appended while the
		// proof was in flight.
		postReplayDigest, err := s.checkpointLocalDigestLocked()
		if err != nil || postReplayDigest != secondDigest {
			return CheckpointSealOwnership{}, health, fmt.Errorf("%w: destination changed while recovering released handback proof", ErrCheckpointConcurrentMutation)
		}
		return prepared, health, nil
	}
	if prepared.Status != "prepared" || prepared.SealID != consumed.SealID || prepared.WorkspaceID != s.workspace || prepared.Root != "/" || prepared.SessionID != consumed.SessionID || prepared.Generation != consumed.Generation ||
		prepared.Digest != secondDigest || !checkpointEventCursorPattern.MatchString(prepared.EventCursor) || !checkpointRevisionPattern.MatchString(strings.TrimSpace(prepared.WorkspaceRevision)) || prepared.ConsumedAt != consumed.ConsumedAt || strings.TrimSpace(prepared.PreparedAt) == "" || prepared.ReleasedAt != "" || prepared.SourceResumedAt != "" {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: server returned a changed handback preparation", ErrCheckpointNonConverged)
	}
	if _, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(prepared.PreparedAt)); err != nil {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: server returned malformed handback preparation time", ErrCheckpointNonConverged)
	}
	s.runCheckpointTestHook("handback-after-prepare")
	closingDigest, err := s.checkpointLocalDigestLocked()
	if err != nil || closingDigest != secondDigest {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: destination changed after handback preparation", ErrCheckpointConcurrentMutation)
	}

	request.Phase = CheckpointHandbackPhaseCommit
	proof, err := handbackClient.HandbackCheckpointSeal(ctx, s.workspace, request)
	if err != nil {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: commit destination handback: %w", ErrCheckpointNonConverged, err)
	}
	// Commit releases remote ownership. A local append can occur inside the
	// commit RPC even though the mount daemon and watcher are stopped, so the
	// pre-commit closing scan is not sufficient. Fail fenced instead of
	// reporting success if the local bytes no longer match the released proof.
	postCommitDigest, postCommitErr := s.checkpointLocalDigestLocked()
	if postCommitErr != nil || postCommitDigest != secondDigest {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: destination changed while committing handback; remote release outcome must be recovered with the same handback identity", ErrCheckpointConcurrentMutation)
	}
	if proof.Status != "released" || proof.SealID != consumed.SealID || proof.WorkspaceID != s.workspace || proof.Root != "/" || proof.SessionID != consumed.SessionID || proof.Generation != consumed.Generation ||
		proof.Digest != secondDigest || proof.WorkspaceRevision != prepared.WorkspaceRevision || proof.EventCursor != prepared.EventCursor || proof.ConsumedAt != consumed.ConsumedAt || proof.PreparedAt != prepared.PreparedAt || strings.TrimSpace(proof.ReleasedAt) == "" || proof.SourceResumedAt != "" {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: server returned a changed handback proof", ErrCheckpointNonConverged)
	}
	if _, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(proof.ReleasedAt)); err != nil {
		return CheckpointSealOwnership{}, health, fmt.Errorf("%w: server returned malformed handback time", ErrCheckpointNonConverged)
	}
	return proof, health, nil
}

func (s *Syncer) settleCheckpointOutbox(ctx context.Context) error {
	for {
		if err := s.flushOutboxRecords(ctx, nil, true, true); err != nil {
			return err
		}
		outbox := s.summarizeOutbox()
		if outbox.Pending == 0 && outbox.NeedsAttention == 0 {
			return nil
		}
		if outbox.NeedsAttention > 0 {
			return fmt.Errorf("outbox pending=%d needsAttention=%d", outbox.Pending, outbox.NeedsAttention)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("outbox pending=%d needsAttention=%d: %w", outbox.Pending, outbox.NeedsAttention, ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func checkpointScopeGrantsOpsRead(scopes []string) bool {
	for _, scope := range scopes {
		switch strings.TrimSpace(scope) {
		case "ops:read", "ops:*", "*:*", "relayfile:ops:read", "relayfile:ops:*", "relayfile:*:*":
			return true
		}
	}
	return false
}

// VerifyCheckpoint proves that a stopped destination mount contains exactly
// the bytes/revisions named by a consumed server seal. Relayfile owns both
// halves of the proof: this process recomputes the canonical local digest and
// the server re-attests the consumed receipt against current durable state.
// Callers receive an exit-0 style verdict; they must not duplicate the digest
// algorithm or infer convergence from elapsed sync time.
func (s *Syncer) VerifyCheckpoint(ctx context.Context, expected CheckpointSeal) (CheckpointVerification, error) {
	var verification CheckpointVerification
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateConsumedCheckpointReceipt(expected); err != nil {
		return verification, fmt.Errorf("%w: %v", ErrCheckpointNonConverged, err)
	}
	if err := ctx.Err(); err != nil {
		return verification, fmt.Errorf("%w: %v", ErrCheckpointNonConverged, err)
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	if s.remoteRoot != "/" || expected.Root != "/" || expected.WorkspaceID != s.workspace {
		return verification, fmt.Errorf("%w: destination verification v1 requires the exact full workspace root", ErrCheckpointUnmanagedRoot)
	}
	verifier, ok := s.client.(checkpointSealVerifierClient)
	if !ok {
		return verification, fmt.Errorf("%w: server/client checkpoint verification contract unavailable", ErrCheckpointNonConverged)
	}
	if err := s.assertManagedCheckpointRoot(); err != nil {
		return verification, err
	}
	if err := s.assertMountRootInvariant(); err != nil {
		return verification, err
	}

	s.localMutationMu.Lock()
	defer s.localMutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadState(); err != nil {
		return verification, fmt.Errorf("%w: load private mount state: %v", ErrCheckpointUnmanagedRoot, err)
	}
	if !s.state.BootstrapComplete || s.state.LastSuccessfulReconcileAt == "" || s.state.LastError != nil {
		return verification, fmt.Errorf("%w: destination mount is not successfully bootstrapped", ErrCheckpointNonConverged)
	}
	if len(s.state.QuarantinedPaths) > 0 || len(s.state.SkippedMaterializations) > 0 || s.state.IncrementalBacklogDraining || s.state.IncrementalCheckpoint != nil || len(s.state.IncrementalReadNotReadySince) > 0 {
		return verification, fmt.Errorf("%w: destination has quarantined, skipped, or incomplete remote state", ErrCheckpointNonConverged)
	}

	health, err := s.checkpointVerificationHealthLocked()
	if err != nil {
		return verification, fmt.Errorf("%w: inspect destination health: %v", ErrCheckpointNonConverged, err)
	}
	verification.Health = health
	if health.PendingWriteback != 0 || health.Conflicts != 0 || health.OutboxPending != 0 || health.OutboxNeedsAttention {
		return verification, fmt.Errorf("%w: pendingWriteback=%d conflicts=%d outboxPending=%d outboxNeedsAttention=%t", ErrCheckpointNonConverged, health.PendingWriteback, health.Conflicts, health.OutboxPending, health.OutboxNeedsAttention)
	}

	firstDigest, err := s.checkpointLocalDigestLocked()
	if err != nil {
		return verification, err
	}
	s.runCheckpointTestHook("verify-after-first-scan")
	secondDigest, err := s.checkpointLocalDigestLocked()
	if err != nil || secondDigest != firstDigest {
		return verification, fmt.Errorf("%w: destination changed during local verification", ErrCheckpointConcurrentMutation)
	}
	verification.Observed.Digest = secondDigest
	verification.Observed.EventCursor = normalizedCheckpointEventCursor(s.state.EventsCursor)
	if secondDigest != expected.Digest || verification.Observed.EventCursor != expected.EventCursor {
		return verification, fmt.Errorf("%w: local digest/cursor does not match consumed receipt", ErrCheckpointNonConverged)
	}

	serverSeal, err := verifier.VerifyCheckpointSeal(ctx, s.workspace, checkpointVerifyRequestFromSeal(expected))
	if err != nil {
		return verification, fmt.Errorf("%w: server re-attestation failed: %w", ErrCheckpointNonConverged, err)
	}
	if !sameCheckpointReceiptIdentity(serverSeal, expected) || serverSeal.SealToken != "" {
		return verification, fmt.Errorf("%w: server returned a changed or bearer-bearing verification receipt", ErrCheckpointNonConverged)
	}
	s.runCheckpointTestHook("verify-after-rpc")
	closingDigest, err := s.checkpointLocalDigestLocked()
	if err != nil || closingDigest != secondDigest {
		return verification, fmt.Errorf("%w: destination changed after server re-attestation", ErrCheckpointConcurrentMutation)
	}
	verification.Observed.WorkspaceRevision = serverSeal.WorkspaceRevision
	return verification, nil
}

// VerifyCheckpointOwnership is the source-side admission gate after the server
// has durably returned ownership. Process health alone is insufficient: a
// restarted source can be healthy while it is still missing the destination's
// final turn. This method proves the source's tracked local bytes/revisions and
// event cursor exactly match the server-issued resume proof before Cloud admits
// another turn.
func (s *Syncer) VerifyCheckpointOwnership(ctx context.Context, proof CheckpointSealOwnership) (CheckpointVerification, error) {
	var verification CheckpointVerification
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return verification, fmt.Errorf("%w: %v", ErrCheckpointNonConverged, err)
	}
	if proof.Status != "source-resumed" || strings.TrimSpace(proof.SealID) == "" || proof.WorkspaceID != s.workspace || proof.Root != "/" || s.remoteRoot != "/" ||
		!checkpointSessionPattern.MatchString(strings.TrimSpace(proof.SessionID)) || proof.Generation == 0 || !validCheckpointDigestString(proof.Digest) ||
		!checkpointRevisionPattern.MatchString(strings.TrimSpace(proof.WorkspaceRevision)) || !checkpointEventCursorPattern.MatchString(proof.EventCursor) ||
		strings.TrimSpace(proof.ReleasedAt) == "" || strings.TrimSpace(proof.SourceResumedAt) == "" {
		return verification, fmt.Errorf("%w: malformed or mismatched source-resume proof", ErrCheckpointNonConverged)
	}
	for _, raw := range []string{proof.ReleasedAt, proof.SourceResumedAt} {
		if _, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); err != nil {
			return verification, fmt.Errorf("%w: malformed source-resume proof timestamp", ErrCheckpointNonConverged)
		}
	}
	if strings.TrimSpace(proof.ConsumedAt) != "" {
		if _, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(proof.ConsumedAt)); err != nil {
			return verification, fmt.Errorf("%w: malformed source-resume consume timestamp", ErrCheckpointNonConverged)
		}
	}
	if err := s.assertManagedCheckpointRoot(); err != nil {
		return verification, err
	}
	if err := s.assertMountRootInvariant(); err != nil {
		return verification, err
	}

	s.localMutationMu.Lock()
	defer s.localMutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadState(); err != nil {
		return verification, fmt.Errorf("%w: load private mount state: %v", ErrCheckpointUnmanagedRoot, err)
	}
	if !s.state.BootstrapComplete || s.state.LastSuccessfulReconcileAt == "" || s.state.LastError != nil {
		return verification, fmt.Errorf("%w: resumed source mount is not successfully reconciled", ErrCheckpointNonConverged)
	}
	if len(s.state.QuarantinedPaths) > 0 || len(s.state.SkippedMaterializations) > 0 || s.state.IncrementalBacklogDraining || s.state.IncrementalCheckpoint != nil || len(s.state.IncrementalReadNotReadySince) > 0 {
		return verification, fmt.Errorf("%w: resumed source has quarantined, skipped, or incomplete remote state", ErrCheckpointNonConverged)
	}
	health, err := s.checkpointVerificationHealthLocked()
	if err != nil {
		return verification, fmt.Errorf("%w: inspect resumed source health: %v", ErrCheckpointNonConverged, err)
	}
	verification.Health = health
	if health.PendingWriteback != 0 || health.Conflicts != 0 || health.OutboxPending != 0 || health.OutboxNeedsAttention {
		return verification, fmt.Errorf("%w: resumed source pendingWriteback=%d conflicts=%d outboxPending=%d outboxNeedsAttention=%t", ErrCheckpointNonConverged, health.PendingWriteback, health.Conflicts, health.OutboxPending, health.OutboxNeedsAttention)
	}
	firstDigest, err := s.checkpointLocalDigestLocked()
	if err != nil {
		return verification, err
	}
	s.runCheckpointTestHook("resume-proof-after-first-scan")
	secondDigest, err := s.checkpointLocalDigestLocked()
	if err != nil || firstDigest != secondDigest {
		return verification, fmt.Errorf("%w: resumed source changed during admission verification", ErrCheckpointConcurrentMutation)
	}
	verification.Observed = CheckpointObservedState{
		Digest: secondDigest, WorkspaceRevision: proof.WorkspaceRevision,
		EventCursor: normalizedCheckpointEventCursor(s.state.EventsCursor),
	}
	if verification.Observed.Digest != proof.Digest || verification.Observed.EventCursor != proof.EventCursor {
		return verification, fmt.Errorf("%w: resumed source digest/cursor does not match ownership proof", ErrCheckpointNonConverged)
	}
	return verification, nil
}

func validateConsumedCheckpointReceipt(seal CheckpointSeal) error {
	if strings.TrimSpace(seal.SealID) == "" || strings.TrimSpace(seal.SealToken) != "" || strings.TrimSpace(seal.WorkspaceID) == "" || seal.Root != "/" ||
		!checkpointSessionPattern.MatchString(strings.TrimSpace(seal.SessionID)) || seal.Generation == 0 || !validCheckpointDigestString(seal.Digest) || !checkpointRevisionPattern.MatchString(strings.TrimSpace(seal.WorkspaceRevision)) || !checkpointEventCursorPattern.MatchString(seal.EventCursor) || strings.TrimSpace(seal.ConsumedAt) == "" {
		return errors.New("receipt must be an exact consumed full-root seal without sealToken")
	}
	for _, raw := range []string{seal.IssuedAt, seal.ExpiresAt, seal.ConsumedAt} {
		if _, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); err != nil {
			return errors.New("receipt timestamps must be RFC3339")
		}
	}
	return nil
}

func normalizedCheckpointEventCursor(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "0"
	}
	return value
}

func validCheckpointDigestString(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) != len("sha256:")+sha256.Size*2 || !strings.HasPrefix(value, "sha256:") {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil
}

func checkpointVerifyRequestFromSeal(seal CheckpointSeal) CheckpointSealVerifyRequest {
	return CheckpointSealVerifyRequest{
		SealID: seal.SealID, Root: seal.Root, SessionID: seal.SessionID, Generation: seal.Generation,
		Digest: seal.Digest, WorkspaceRevision: seal.WorkspaceRevision, EventCursor: seal.EventCursor,
		IssuedAt: seal.IssuedAt, ExpiresAt: seal.ExpiresAt, ConsumedAt: seal.ConsumedAt,
	}
}

func sameCheckpointReceiptIdentity(left, right CheckpointSeal) bool {
	return left.SealID == right.SealID && left.WorkspaceID == right.WorkspaceID && left.Root == right.Root && left.SessionID == right.SessionID && left.Generation == right.Generation &&
		left.Digest == right.Digest && left.WorkspaceRevision == right.WorkspaceRevision && left.EventCursor == right.EventCursor && left.IssuedAt == right.IssuedAt && left.ExpiresAt == right.ExpiresAt && left.ConsumedAt == right.ConsumedAt
}

func (s *Syncer) checkpointVerificationHealthLocked() (CheckpointVerificationHealth, error) {
	var health CheckpointVerificationHealth
	for remotePath, tracked := range s.state.Files {
		if isUnderRemoteRoot(s.remoteRoot, remotePath) && (tracked.Dirty || tracked.DeletePending || tracked.Denied || tracked.WriteDenied) {
			health.PendingWriteback++
		}
	}
	_, conflicts, err := s.listConflictArtifacts()
	if err != nil {
		return health, err
	}
	health.Conflicts = conflicts
	pending, err := s.listPendingOutboxRecords()
	if err != nil {
		return health, err
	}
	health.OutboxPending = len(pending)
	failed, err := countCheckpointJSONFiles(s.outboxFailedDir())
	if err != nil {
		return health, err
	}
	attention, err := countCheckpointSuffixFiles(s.outboxAttentionDir(), ".marker")
	if err != nil {
		return health, err
	}
	health.OutboxNeedsAttention = failed > 0 || attention > 0
	return health, nil
}

func countCheckpointJSONFiles(dir string) (int, error) {
	return countCheckpointSuffixFiles(dir, ".json")
}

func countCheckpointSuffixFiles(dir, suffix string) (int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), suffix) {
			count++
		}
	}
	return count, nil
}

func (s *Syncer) assertManagedCheckpointRoot() error {
	private, err := os.Stat(s.stateFile)
	if err != nil || !private.Mode().IsRegular() {
		return fmt.Errorf("%w: private mount state is missing", ErrCheckpointUnmanagedRoot)
	}
	payload, err := safefs.ReadUnder(s.localRoot, ".relay", filepath.Base(s.publicStatePath))
	if err != nil {
		return fmt.Errorf("%w: public mount identity is missing", ErrCheckpointUnmanagedRoot)
	}
	var state publicState
	if err := json.Unmarshal(payload, &state); err != nil {
		return fmt.Errorf("%w: malformed public mount identity", ErrCheckpointUnmanagedRoot)
	}
	if strings.TrimSpace(state.LocalRoot) == "" || strings.TrimSpace(state.WorkspaceID) == "" || strings.TrimSpace(state.RemoteRoot) == "" {
		return fmt.Errorf("%w: public mount identity is incomplete", ErrCheckpointUnmanagedRoot)
	}
	wantRoot, err := filepath.Abs(s.localRoot)
	if err != nil {
		return fmt.Errorf("%w: resolve local root", ErrCheckpointUnmanagedRoot)
	}
	gotRoot, err := filepath.Abs(strings.TrimSpace(state.LocalRoot))
	if err != nil || state.WorkspaceID != s.workspace || normalizeRemotePath(state.RemoteRoot) != s.remoteRoot || filepath.Clean(gotRoot) != filepath.Clean(wantRoot) {
		return fmt.Errorf("%w: mount identity does not match workspace/root", ErrCheckpointUnmanagedRoot)
	}
	return nil
}

func (s *Syncer) checkpointLocalDigestLocked() (string, error) {
	localFiles, err := s.scanLocalFiles()
	if err != nil {
		return "", fmt.Errorf("%w: scan local root: %v", ErrCheckpointNonConverged, err)
	}
	entries := make([]relayfile.CheckpointDigestEntry, 0, len(localFiles))
	seen := make(map[string]struct{}, len(localFiles))
	for remotePath, snapshot := range localFiles {
		if !isUnderRemoteRoot(s.remoteRoot, remotePath) || snapshot.SkipWriteback {
			return "", fmt.Errorf("%w: unsealable local path %s", ErrCheckpointNonConverged, remotePath)
		}
		tracked, ok := s.state.Files[remotePath]
		if !ok || tracked.Denied || tracked.WriteDenied || tracked.Dirty || tracked.DeletePending || strings.TrimSpace(tracked.Revision) == "" || strings.TrimSpace(tracked.Hash) == "" || tracked.Hash != snapshot.Hash {
			return "", fmt.Errorf("%w: local path %s is not tracked at its durable hash/revision (tracked=%t dirty=%t deletePending=%t denied=%t writeDenied=%t hashMatch=%t revisionPresent=%t)", ErrCheckpointNonConverged, remotePath, ok, tracked.Dirty, tracked.DeletePending, tracked.Denied, tracked.WriteDenied, tracked.Hash == snapshot.Hash, strings.TrimSpace(tracked.Revision) != "")
		}
		seen[remotePath] = struct{}{}
		entries = append(entries, relayfile.CheckpointDigestEntry{Path: remotePath, Revision: tracked.Revision, ContentHash: snapshot.Hash})
	}
	for remotePath, tracked := range s.state.Files {
		if !isUnderRemoteRoot(s.remoteRoot, remotePath) {
			continue
		}
		if tracked.Denied || tracked.WriteDenied || tracked.Dirty || tracked.DeletePending {
			return "", fmt.Errorf("%w: tracked path %s is denied or unsettled", ErrCheckpointNonConverged, remotePath)
		}
		if _, ok := seen[remotePath]; !ok {
			return "", fmt.Errorf("%w: tracked durable path %s is missing locally", ErrCheckpointNonConverged, remotePath)
		}
	}
	digest, err := relayfile.ComputeCheckpointDigest(s.remoteRoot, entries)
	if err != nil {
		return "", fmt.Errorf("%w: canonical digest: %v", ErrCheckpointNonConverged, err)
	}
	return digest, nil
}

func (s *Syncer) runCheckpointTestHook(stage string) {
	if s.checkpointTestHook != nil {
		s.checkpointTestHook(stage)
	}
}

// HandleLocalChange routes a local filesystem event to the appropriate
// writeback action.
//
// Routing is state-driven (does the file exist on disk?) rather than
// op-driven (what flag did fsnotify deliver?). This is load-bearing on
// macOS and behind several editors that perform atomic save-via-rename
// or end a save with a Chmod:
//
//   - Vim, VSCode, JetBrains, and similar editors typically emit
//     Write → Rename → Chmod or just Rename → Chmod. With per-path
//     debouncing in queueChange, only the *last* op survives the 100ms
//     window. If we routed by op alone, a save ending in Chmod would
//     hit the no-op Chmod branch and silently never queue a writeback.
//
//   - An atomic rename-replace leaves the file present on disk. Routing
//     a Rename op to `pushSingleDelete` would wrongly delete the cloud
//     file even though the user just *saved* it.
//
// Instead: stat the local path, and dispatch by whether the file still
// exists. The downstream handlers (`handleLocalWriteOrCreate`,
// `pushSingleDelete`) hash-check internally and short-circuit if there
// is no actual content change, so spurious events (Chmod-only on an
// unmodified file) do not generate noise on the wire.
func (s *Syncer) HandleLocalChange(ctx context.Context, relativePath string, op fsnotify.Op) error {
	return s.handleLocalChanges(ctx, []LocalChange{{RelativePath: relativePath, Op: op}}, false)
}

// HandleLocalChanges admits a settled watcher burst under one state lock and
// flushes every write/create in that burst through one durable bulk request.
// Deletes and readonly reversions keep their existing per-path semantics.
func (s *Syncer) HandleLocalChanges(ctx context.Context, changes []LocalChange) error {
	return s.handleLocalChanges(ctx, changes, true)
}

func (s *Syncer) handleLocalChanges(ctx context.Context, changes []LocalChange, deferReceipts bool) error {
	s.localMutationMu.Lock()
	defer s.localMutationMu.Unlock()

	traceStarted := time.Now()
	if s.pullOnly {
		return nil
	}
	if len(changes) == 0 {
		return nil
	}

	// Coalesce duplicate path notifications before taking the state lock. The
	// current on-disk file is authoritative, so OR-ing fsnotify flags is enough.
	byPath := make(map[string]LocalChange, len(changes))
	for _, change := range changes {
		relativePath := filepath.ToSlash(strings.TrimSpace(filepath.Clean(change.RelativePath)))
		if relativePath == "" || relativePath == "." {
			continue
		}
		if isMountRuntimeRelativePath(relativePath) {
			s.logMountControlPathSkipped(relativePath)
			continue
		}
		if first := strings.SplitN(relativePath, "/", 2)[0]; reservedTopLevel(s.scopedChild, s.localRoot, first) {
			if mountscope.IsInfrastructureTopLevelAt(s.localRoot, first) {
				s.logLocalInfrastructureSkipped(first)
			}
			continue
		}
		coalesced := byPath[relativePath]
		coalesced.RelativePath = relativePath
		coalesced.Op |= change.Op
		byPath[relativePath] = coalesced
	}
	if len(byPath) == 0 {
		return nil
	}
	paths := make([]string, 0, len(byPath))
	for relativePath := range byPath {
		paths = append(paths, relativePath)
	}
	sort.Strings(paths)

	s.mu.Lock()
	defer s.mu.Unlock()
	// ObserveChange mutates coalescer state that Due()/MarkFlushed() read
	// under s.mu (runRollingDigestJobsLocked). It must run under the same
	// lock to avoid races while the watcher is processing local churn.
	if s.rollingCoalescer != nil {
		for _, relativePath := range paths {
			s.rollingCoalescer.ObserveChange(relativePath)
		}
	}
	if err := s.loadState(); err != nil {
		return err
	}
	s.traceLatency("local_change_state_loaded", traceStarted, "paths", len(paths))

	persistState := s.saveState
	if deferReceipts {
		// The watcher already supplied the exact changed paths. Re-scanning and
		// hashing the entire mount here makes every small edit O(tree) and causes
		// latency to grow with workspace age. Preserve full private/public state
		// without the redundant local scan; periodic fallback reconciliation is
		// still responsible for discovering events missed by an unhealthy watcher.
		persistState = s.saveStateWithoutLocalScan
	}
	saveWithStatus := func(run func() error) error {
		if err := run(); err != nil {
			s.markSyncError(err)
			_ = persistState()
			return err
		}
		s.markSyncSuccess()
		if deferReceipts {
			// The durable outbox was written before upload and the accepted
			// receipt is persisted by the flush. Private/public mount state is
			// derived recovery/observability data, so checkpoint it after the
			// visibility-critical path and coalesce bursts of agent saves.
			s.scheduleLocalWriteCheckpoint()
			return nil
		}
		return persistState()
	}

	return saveWithStatus(func() error {
		pendingWrites := make([]pendingBulkWrite, 0, len(paths))
		for _, relativePath := range paths {
			remotePath := s.localRelativeToRemotePath(relativePath)
			if remotePath == "/" || !isUnderRemoteRoot(s.remoteRoot, remotePath) {
				continue
			}
			if isEphemeralAtomicSaveRelativePath(relativePath) {
				if _, tracked := s.state.Files[remotePath]; !tracked {
					continue
				}
			}
			localPath, pathErr := safeLocalPath(s.localRoot, relativePath)
			if pathErr != nil {
				return pathErr
			}
			info, statErr := os.Lstat(localPath)
			if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				return statErr
			}
			fileExists := statErr == nil && !info.IsDir()
			if statErr == nil && info.IsDir() {
				continue
			}
			if max := maxWritebackBytes(); max > 0 && fileExists && info.Mode().IsRegular() && info.Size() > max {
				s.logf("skipping oversized local file %s (%d bytes > %d byte writeback cap); not enqueued", localPath, info.Size(), max)
				s.state.Counters.SkippedOversizeWriteback++
				continue
			}

			if !fileExists {
				// Untracked missing paths are transient editor files. Tracked
				// readonly paths are restored; writable paths preserve the
				// existing explicit-delete conflict behavior.
				tracked, exists := s.state.Files[remotePath]
				if !exists {
					continue
				}
				if tracked.ReadOnly {
					if err := s.revertReadonlyFile(ctx, remotePath, localPath, tracked, ""); err != nil {
						return err
					}
					continue
				}
				if err := s.pushSingleDelete(ctx, remotePath, localPath); err != nil {
					return err
				}
				continue
			}

			snapshot, err := s.readLocalSnapshot(localPath, true)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					if err := s.pushSingleDelete(ctx, remotePath, localPath); err != nil {
						return err
					}
					continue
				}
				return err
			}
			tracked, exists := s.state.Files[remotePath]
			if exists && tracked.ReadOnly {
				if err := s.revertReadonlyFile(ctx, remotePath, localPath, tracked, snapshot.ContentType); err != nil {
					return err
				}
				continue
			}
			pendingWrite, err := s.preparePendingBulkWrite(ctx, remotePath, localPath, snapshot, tracked, exists)
			if err != nil {
				return err
			}
			if pendingWrite != nil {
				pendingWrites = append(pendingWrites, *pendingWrite)
			}
		}
		s.traceLatency("local_change_prepared", traceStarted, "paths", len(paths), "writes", len(pendingWrites))
		if deferReceipts {
			err := s.flushPendingBulkWritesFast(ctx, pendingWrites, nil)
			s.traceLatency("local_change_flushed", traceStarted, "paths", len(paths), "writes", len(pendingWrites))
			return err
		}
		return s.flushPendingBulkWrites(ctx, pendingWrites, nil)
	})
}

func (s *Syncer) handleLocalWriteOrCreate(ctx context.Context, remotePath, localPath string) error {
	snapshot, err := s.readLocalSnapshot(localPath, true)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s.pushSingleDelete(ctx, remotePath, localPath)
		}
		return err
	}
	tracked, exists := s.state.Files[remotePath]
	if exists && tracked.ReadOnly {
		return s.revertReadonlyFile(ctx, remotePath, localPath, tracked, snapshot.ContentType)
	}
	return s.pushSingleFile(ctx, remotePath, localPath, snapshot, tracked, exists, nil)
}

func (s *Syncer) pushSingleFile(
	ctx context.Context,
	remotePath, localPath string,
	snapshot localSnapshot,
	tracked trackedFile,
	exists bool,
	conflicted map[string]struct{},
) error {
	pendingWrite, err := s.preparePendingBulkWrite(ctx, remotePath, localPath, snapshot, tracked, exists)
	if err != nil || pendingWrite == nil {
		return err
	}
	return s.flushPendingBulkWrites(ctx, []pendingBulkWrite{*pendingWrite}, conflicted)
}

func (s *Syncer) preparePendingBulkWrite(
	ctx context.Context,
	remotePath, localPath string,
	snapshot localSnapshot,
	tracked trackedFile,
	exists bool,
) (*pendingBulkWrite, error) {
	tracked = s.trackLocalPathIdentity(remotePath, localPath, tracked)
	// Shared choke point for both push paths: pushLocal (via scanLocalFiles)
	// and the filesystem-watcher path (HandleLocalChange ->
	// handleLocalWriteOrCreate -> pushSingleFile). The watcher path never
	// calls scanLocalFiles, so it cannot rely on snapshot.SkipWriteback —
	// without this check here, a watcher-delivered write/create event for an
	// untracked file under a lazy GitHub repo subtree would push regardless
	// of shouldSkipLazyUntrackedPush. pushLocal already filters these out
	// earlier via scanLocalFiles's SkipWriteback flag (to avoid a full
	// content re-read for large pre-pulled files), so for that path this
	// check is a defense-in-depth no-op and never double-counts the skip.
	if s.shouldSkipLazyUntrackedPush(remotePath) {
		s.logLazyUntrackedPushSkipped(remotePath)
		s.state.Counters.SkippedLazyUntrackedPush++
		return nil, nil
	}
	canWrite := s.canWritePath(remotePath)
	tracked.ReadOnly = !canWrite
	if !canWrite {
		// If content was modified (chmod bypass), revert to server version
		if snapshot.Hash != tracked.Hash && tracked.Hash != "" {
			return nil, s.revertReadonlyFile(ctx, remotePath, localPath, tracked, snapshot.ContentType)
		}
		if err := s.applyLocalPermissionsForMode(localPath, false, tracked.Mode); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		tracked.Dirty = false
		s.state.Files[remotePath] = tracked
		return nil, nil
	}
	if isSymlinkType(snapshot.Type) {
		if err := validateSymlinkTarget(s.localRoot, localPath, snapshot.Target); err != nil {
			return nil, fmt.Errorf("refusing local symlink %s: %w", remotePath, err)
		}
	}

	if exists && !tracked.Dirty && localSnapshotMatchesTracked(snapshot, tracked) {
		if tracked.ContentType == "" {
			tracked.ContentType = snapshot.ContentType
		}
		tracked.ReadOnly = false
		s.state.Files[remotePath] = tracked
		// The local copy is confirmed to exactly match the server's content
		// at tracked.Revision right now — refresh the mount-rollout merge
		// base cache while we have proof of that equivalence. This is the
		// only point in the sync loop where that proof exists; a future
		// local edit's base can only be trusted if captured here, not
		// reconstructed later.
		s.recordShadowContent(remotePath, tracked.Revision, snapshot.RawContent)
		return nil, nil
	}

	if exists && tracked.Dirty {
		// Atomic saves commonly produce a second fsnotify burst after the first
		// watcher batch has already persisted and dispatched its durable outbox
		// command. Treat an identical pending command as proof that this content
		// is already in flight. Re-reading the remote file here would hold the
		// Syncer state mutex for a network round trip and prevent peer WebSocket
		// events (and the original upload response) from being applied.
		pendingRecords, outboxErr := s.findPendingOutboxByPath(remotePath)
		if outboxErr != nil {
			return nil, outboxErr
		}
		for _, record := range pendingRecords {
			if record.Hash == snapshot.Hash &&
				normalizeRemoteType(record.Type) == normalizeRemoteType(snapshot.Type) &&
				record.Target == snapshot.Target &&
				record.Mode == snapshot.Mode {
				return nil, nil
			}
		}
		remoteFile, readErr := s.client.ReadFile(ctx, s.workspace, remotePath)
		if readErr == nil {
			remoteBytes, decodeErr := decodeRemoteFileContent(remoteFile)
			if decodeErr == nil && hashBytes(remoteBytes) == snapshot.Hash {
				contentType := strings.TrimSpace(remoteFile.ContentType)
				if contentType == "" {
					contentType = snapshot.ContentType
				}
				tracked.Revision = remoteFile.Revision
				tracked.ContentType = contentType
				tracked.Encoding = normalizeEncoding(remoteFile.Encoding)
				tracked.Type = normalizeRemoteType(remoteFile.Type)
				tracked.Target = remoteFile.Target
				tracked.Mode = remoteFile.Mode
				tracked.Hash = snapshot.Hash
				tracked.Dirty = false
				s.state.Files[remotePath] = tracked
				return nil, nil
			}
		}
	}

	tracked.ContentType = snapshot.ContentType
	tracked.Encoding = normalizeEncoding(snapshot.Encoding)
	tracked.Type = normalizeRemoteType(snapshot.Type)
	tracked.Target = snapshot.Target
	tracked.Mode = snapshot.Mode
	tracked.Hash = snapshot.Hash
	tracked.Dirty = true
	tracked.DeletePending = false
	tracked.Denied = false
	tracked.WriteDenied = false
	tracked.DeniedHash = ""
	tracked.ReadOnly = false
	s.state.Files[remotePath] = tracked

	return &pendingBulkWrite{
		remotePath: remotePath,
		localPath:  localPath,
		snapshot:   snapshot,
		tracked:    tracked,
		exists:     exists,
	}, nil
}

func localSnapshotMatchesTracked(snapshot localSnapshot, tracked trackedFile) bool {
	if tracked.Hash != snapshot.Hash || normalizeRemoteType(tracked.Type) != normalizeRemoteType(snapshot.Type) {
		return false
	}
	if isSymlinkType(snapshot.Type) && tracked.Target != snapshot.Target {
		return false
	}
	// Mode was absent from legacy state. Keep those records stable until a
	// server has returned mode metadata, while allowing a new executable bit
	// to be uploaded once the mode-aware contract is in use.
	return tracked.Mode == 0 || tracked.Mode == snapshot.Mode
}

func localSnapshotMatchesReadonlyTracked(snapshot localSnapshot, tracked trackedFile) bool {
	// Read-only materialization deliberately clears the write bits while
	// preserving all other Git mode information, including executability.
	// Compare against that effective on-disk mode or every clean read-only
	// executable looks locally modified on every reconciliation cycle.
	if tracked.Mode != 0 && !isSymlinkType(snapshot.Type) {
		tracked.Mode &^= 0o222
	}
	return localSnapshotMatchesTracked(snapshot, tracked)
}

func (s *Syncer) flushPendingBulkWrites(ctx context.Context, pending []pendingBulkWrite, conflicted map[string]struct{}) error {
	return s.flushPendingBulkWritesWithReceiptMode(ctx, pending, conflicted, true, false)
}

func (s *Syncer) flushPendingBulkWritesFast(ctx context.Context, pending []pendingBulkWrite, conflicted map[string]struct{}) error {
	return s.flushPendingBulkWritesWithReceiptMode(ctx, pending, conflicted, false, true)
}

func (s *Syncer) flushPendingBulkWritesWithReceiptMode(ctx context.Context, pending []pendingBulkWrite, conflicted map[string]struct{}, settleReceipts, unlockDuringUpload bool) error {
	traceStarted := time.Now()
	if len(pending) == 0 {
		return nil
	}
	// Circuit breaker: while open, refuse writebacks. The local dirty
	// state is preserved (pendingWrite.tracked is unchanged) so the next
	// healthy cycle picks the pending bytes back up.
	if s.circuit != nil && s.circuit.IsOpen() {
		s.logf("writeback flush refused: cloud-error circuit breaker is open; %d file(s) remain pending", len(pending))
		return nil
	}
	records := make([]outboxRecord, 0, len(pending))
	for _, pendingWrite := range pending {
		record, err := s.ensureOutboxRecord(pendingWrite)
		if err != nil {
			return err
		}
		records = append(records, record)
	}
	s.traceLatency("outbox_ensured", traceStarted, "writes", len(pending))
	// The watcher just persisted these exact records. Dispatch them directly
	// instead of re-reading every unrelated pending receipt in the mount's
	// durable outbox. The maintenance/restart path still scans the whole
	// outbox; the visibility-critical save path is O(changed files), not
	// O(workspace history).
	err := s.flushSelectedOutboxRecords(ctx, records, conflicted, settleReceipts, unlockDuringUpload)
	s.traceLatency("outbox_flushed", traceStarted, "writes", len(pending))
	return err
}

func (s *Syncer) flushSelectedOutboxRecords(ctx context.Context, records []outboxRecord, conflicted map[string]struct{}, settleReceipts, unlockDuringUpload bool) error {
	now := s.now().UTC()
	due := make([]outboxRecord, 0, len(records))
	for _, record := range records {
		if migrateLegacyMissingReceipt(&record) {
			if err := s.saveOutboxRecord(record); err != nil {
				return err
			}
		}
		if record.AttemptCount >= s.maxOutboxAttemptsValue() && !record.NeedsAttention {
			record.NeedsAttention = true
			if err := s.saveOutboxRecord(record); err != nil {
				return err
			}
		}
		if s.outboxDue(record, now) {
			due = append(due, record)
		}
	}
	if len(due) == 0 {
		return nil
	}
	flushCtx, cancel := s.outboxContext(ctx)
	defer cancel()
	return s.flushOutboxChunks(flushCtx, chunkOutboxRecords(due, maxWritebackBatchBytes()), conflicted, settleReceipts, unlockDuringUpload)
}

func (s *Syncer) flushDueOutboxRecords(ctx context.Context, conflicted map[string]struct{}) error {
	return s.flushOutboxRecords(ctx, conflicted, false, true)
}

func (s *Syncer) flushOutboxRecords(ctx context.Context, conflicted map[string]struct{}, forceDue, settleReceipts bool) error {
	if s.pullOnly {
		return nil
	}
	if s.circuit != nil && s.circuit.IsOpen() {
		return nil
	}
	records, err := s.listPendingOutboxRecords()
	if err != nil {
		return err
	}
	now := s.now().UTC()
	due := make([]outboxRecord, 0, len(records))
	for _, record := range records {
		if migrateLegacyMissingReceipt(&record) {
			if err := s.saveOutboxRecord(record); err != nil {
				return err
			}
		}
		if record.AttemptCount >= s.maxOutboxAttemptsValue() && !record.NeedsAttention {
			record.NeedsAttention = true
			if err := s.saveOutboxRecord(record); err != nil {
				return err
			}
		}
		if forceDue && !record.NeedsAttention && record.AttemptCount < s.maxOutboxAttemptsValue() {
			due = append(due, record)
			continue
		}
		if s.outboxDue(record, now) {
			due = append(due, record)
		}
	}
	if len(due) == 0 {
		return nil
	}
	// The actual cloud upload runs under its OWN rootCtx-derived deadline, not
	// the inbound per-cycle ctx, so a 15s mirror budget cannot cancel a
	// writeback mid-flight and leave it retrying for minutes (see outboxContext).
	flushCtx, cancel := s.outboxContext(ctx)
	defer cancel()
	return s.flushOutboxChunks(flushCtx, chunkOutboxRecords(due, maxWritebackBatchBytes()), conflicted, settleReceipts, false)
}

// flushOutboxChunks flushes chunks in order. With a single chunk, a
// concurrency of 1, or unlockDuringUpload (the watcher path, whose state lock
// handoff is per request), it is the original serial loop.
//
// Otherwise it pipelines up to bulkUploadConcurrency POSTs while keeping
// every state transition serial and in chunk order on the calling goroutine,
// which holds s.mu throughout:
//
//   - prepare (receipt settlement, capability gate) runs under s.mu, in order;
//   - only the immutable request upload runs on a worker goroutine;
//   - responses are applied under s.mu strictly in chunk order, so acks,
//     failures, backoff and conflict handling see the same sequence as the
//     serial loop, and a record is acked only after the server confirmed it;
//   - a chunk sharing any path with an in-flight chunk waits for it, so two
//     commands for one path are never in flight together;
//   - completed uploads (not only the head) are inspected before every
//     refill: a transport error or a failed receipt stops dispatch for good,
//     and a completed chunk with per-path errors pauses dispatch until it has
//     been applied, so no chunk is sent once a failure is observable (the
//     serial loop's stop-on-first-error). Uploads already in flight are
//     still applied, so a write the server accepted is acked, not re-sent.
func (s *Syncer) flushOutboxChunks(ctx context.Context, chunks [][]outboxRecord, conflicted map[string]struct{}, settleReceipts, unlockDuringUpload bool) error {
	limit := s.bulkUploadConcurrencyValue()
	if len(chunks) <= 1 || limit <= 1 || unlockDuringUpload {
		for _, chunk := range chunks {
			if err := s.flushOutboxRecordChunk(ctx, chunk, conflicted, settleReceipts, unlockDuringUpload); err != nil {
				return err
			}
		}
		return nil
	}

	type uploadResult struct {
		response BulkWriteResponse
		err      error
	}
	type inflightChunk struct {
		upload  outboxChunkUpload
		paths   []string
		started time.Time
		done    chan uploadResult
		result  *uploadResult // set once the upload has completed
	}
	var (
		queue        []*inflightChunk
		inflightBy   = map[string]int{}
		next         int
		firstErr     error
		stopDispatch bool
	)
	conflictsInflight := func(chunk []outboxRecord) bool {
		for _, record := range chunk {
			if inflightBy[normalizeRemotePath(record.RemotePath)] > 0 {
				return true
			}
		}
		return false
	}
	// observeCompleted collects every upload that has already finished —
	// not only the head — so a failure is acted on before any refill. It
	// returns true while dispatch must pause: a completed chunk carries
	// per-path errors whose handling (applied in order) may still fail the
	// flush. A transport error always fails its chunk, so it stops dispatch
	// for good, exactly as the serial loop stops at the first failed chunk.
	observeCompleted := func() (hold bool) {
		for _, item := range queue {
			if item.result == nil {
				select {
				case result := <-item.done:
					item.result = &result
				default:
					continue
				}
			}
			if item.result.err != nil {
				stopDispatch = true
			}
			if len(item.result.response.Errors) > 0 || item.result.response.ErrorCount > 0 {
				hold = true
			}
		}
		return hold
	}
	for {
		for next < len(chunks) && len(queue) < limit && !conflictsInflight(chunks[next]) {
			if hold := observeCompleted(); hold || stopDispatch {
				break
			}
			chunk := chunks[next]
			next++
			upload, done, err := s.prepareOutboxChunkUpload(ctx, chunk, settleReceipts)
			if done {
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
					stopDispatch = true
				}
				continue
			}
			if upload.firstErr != nil {
				// A receipt in this chunk already failed; the chunk's own new
				// records still upload (as in the serial loop), but nothing
				// after it may be sent.
				stopDispatch = true
			}
			item := &inflightChunk{upload: upload, started: time.Now(), done: make(chan uploadResult, 1)}
			for _, record := range upload.records {
				path := normalizeRemotePath(record.RemotePath)
				item.paths = append(item.paths, path)
				inflightBy[path]++
			}
			queue = append(queue, item)
			go func(files []BulkWriteFile, done chan<- uploadResult) {
				response, err := s.client.WriteFilesBulk(ctx, s.workspace, files)
				done <- uploadResult{response: response, err: err}
			}(upload.files, item.done)
		}
		if len(queue) == 0 {
			break
		}
		head := queue[0]
		queue = queue[1:]
		if head.result == nil {
			result := <-head.done
			head.result = &result
		}
		result := *head.result
		for _, path := range head.paths {
			if inflightBy[path]--; inflightBy[path] <= 0 {
				delete(inflightBy, path)
			}
		}
		s.traceLatency("bulk_response", head.started, "records", len(head.upload.records))
		if err := s.applyOutboxChunkResponse(ctx, head.upload, result.response, result.err, conflicted, settleReceipts); err != nil && firstErr == nil {
			firstErr = err
			stopDispatch = true
		}
	}
	return firstErr
}

func (s *Syncer) flushOutboxRecordChunk(ctx context.Context, records []outboxRecord, conflicted map[string]struct{}, settleReceipts, unlockDuringUpload bool) error {
	traceStarted := time.Now()
	upload, done, err := s.prepareOutboxChunkUpload(ctx, records, settleReceipts)
	if done {
		return err
	}
	var response BulkWriteResponse
	if unlockDuringUpload {
		// The watcher has already persisted immutable outbox records, so the
		// network wait no longer needs exclusive access to mount state. Let the
		// WebSocket apply loop materialize peer edits while our own POST is in
		// flight; reacquire before interpreting the response or mutating state.
		s.mu.Unlock()
		response, err = s.client.WriteFilesBulk(ctx, s.workspace, upload.files)
		s.mu.Lock()
	} else {
		response, err = s.client.WriteFilesBulk(ctx, s.workspace, upload.files)
	}
	s.traceLatency("bulk_response", traceStarted, "records", len(upload.records))
	return s.applyOutboxChunkResponse(ctx, upload, response, err, conflicted, settleReceipts)
}

// outboxChunkUpload is the network-only part of one outbox chunk flush: the
// records that still need a POST and their immutable request files. The
// upload itself touches no Syncer state, so it may run without s.mu and
// concurrently with other chunks' uploads (see flushOutboxChunks).
type outboxChunkUpload struct {
	records  []outboxRecord
	files    []BulkWriteFile
	firstErr error
}

// prepareOutboxChunkUpload runs the state-touching pre-upload half of a chunk
// flush under s.mu: control-path skips, receipt settlement for records that
// already hold an opId, and the symlink capability gate. done reports that
// nothing remains to upload, in which case err is the chunk's result.
func (s *Syncer) prepareOutboxChunkUpload(ctx context.Context, records []outboxRecord, settleReceipts bool) (outboxChunkUpload, bool, error) {
	var firstErr error
	uploadRecords := make([]outboxRecord, 0, len(records))
	for _, record := range records {
		if isMountRuntimeRemotePath(record.RemotePath) {
			s.logMountControlPathSkipped(strings.TrimPrefix(normalizeRemotePath(record.RemotePath), "/"))
			if err := s.skipOutboxRecord(record, "skipped_control_path"); err != nil && firstErr == nil {
				firstErr = err
			}
			continue
		}
		if strings.TrimSpace(record.OpID) != "" {
			if settleReceipts {
				if err := s.settleOutboxRecord(ctx, record); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			continue
		}
		uploadRecords = append(uploadRecords, record)
	}
	if len(uploadRecords) == 0 {
		return outboxChunkUpload{}, true, firstErr
	}

	files := outboxRecordsAsBulkFiles(uploadRecords)
	if hasSymlinkBulkWrite(files) {
		capabilityClient, ok := s.client.(symlinkCapabilityClient)
		if !ok {
			return outboxChunkUpload{}, true, fmt.Errorf("%w: client did not advertise a capability check", ErrSymlinkUnsupported)
		}
		if err := capabilityClient.EnsureSymlinkSupport(ctx); err != nil {
			for _, record := range uploadRecords {
				if incErr := s.incrementOutboxAttempt(record, err); incErr != nil && firstErr == nil {
					firstErr = incErr
				}
			}
			if firstErr != nil {
				return outboxChunkUpload{}, true, firstErr
			}
			return outboxChunkUpload{}, true, err
		}
	}
	return outboxChunkUpload{records: uploadRecords, files: files, firstErr: firstErr}, false, nil
}

// applyOutboxChunkResponse is the post-upload half of a chunk flush, run under
// s.mu: it records the cloud outcome and acks, fails, or schedules a retry
// for every uploaded record. Records are acknowledged only from a server
// response; a transport error leaves them pending with backoff.
func (s *Syncer) applyOutboxChunkResponse(ctx context.Context, upload outboxChunkUpload, response BulkWriteResponse, err error, conflicted map[string]struct{}, settleReceipts bool) error {
	firstErr := upload.firstErr
	uploadRecords := upload.records
	deferredReceipts := make([]outboxRecord, 0, len(uploadRecords))
	if err != nil {
		s.recordCloudFailure(err)
		for _, record := range uploadRecords {
			if incErr := s.incrementOutboxAttempt(record, err); incErr != nil {
				return incErr
			}
		}
		return err
	}
	s.recordCloudSuccess()

	errorsByPath := make(map[string]BulkWriteError, len(response.Errors))
	for _, writeErr := range response.Errors {
		errorsByPath[normalizeRemotePath(writeErr.Path)] = writeErr
	}
	resultsByPath := response.resultsByPath()

	for _, record := range uploadRecords {
		tracked, exists := s.state.Files[record.RemotePath]
		pendingWrite, pendingErr := s.outboxRecordAsPending(record, tracked, exists)
		if pendingErr != nil {
			if firstErr == nil {
				firstErr = pendingErr
			}
			continue
		}
		if writeErr, ok := errorsByPath[record.RemotePath]; ok {
			idempotent, err := s.handleWriteError(
				ctx,
				pendingWrite.remotePath,
				pendingWrite.localPath,
				pendingWrite.snapshot,
				pendingWrite.tracked,
				pendingWrite.exists,
				conflicted,
				bulkWriteErrorAsError(writeErr),
			)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			switch {
			case err != nil:
				if incErr := s.incrementOutboxAttempt(record, err); incErr != nil && firstErr == nil {
					firstErr = incErr
				}
			case idempotent:
				// The write already landed — the remote holds our exact bytes.
				// Acknowledge it like any other delivered write. Filing it under
				// outbox/failed instead would leave an unresolved entry for a
				// SUCCESSFUL delivery, and the warm-start audit refuses to boot a
				// sandbox that has one (relayfile_mount_intent_warm_audit_unresolved_outbox).
				// That is the whole bug this path exists to fix.
				//
				// Claim up-path ownership for the same reason the accepted-write
				// branch below does: this IS an admitted write, so a full pull still
				// in flight must not replay the path with older bytes or infer it
				// absent. Marked before the ack, so the window cannot be lost.
				s.markFullPullUpPath(pendingWrite.remotePath)
				record.Revision = s.state.Files[pendingWrite.remotePath].Revision
				if ackErr := s.ackOutboxRecord(
					record,
					record.Revision,
					response.CorrelationID,
				); ackErr != nil && firstErr == nil {
					firstErr = ackErr
				}
			default:
				if failErr := s.failOutboxRecord(record, writeErr.Message); failErr != nil && firstErr == nil {
					firstErr = failErr
				}
			}
			continue
		}
		// The cloud accepted this record. Only now claim up-path ownership:
		// watcher noise and per-path bulk errors must leave the point-in-time
		// snapshot authoritative, while an admitted write must not be replayed
		// with older bytes (or inferred absent) when the full pull resumes.
		s.markFullPullUpPath(record.RemotePath)
		if result, ok := resultsByPath[pendingWrite.remotePath]; ok && strings.TrimSpace(result.ContentType) != "" {
			pendingWrite.snapshot.ContentType = result.ContentType
		}
		result := resultsByPath[pendingWrite.remotePath]
		if err := s.reconcileBulkWrite(ctx, pendingWrite, result.Revision); err != nil {
			// The cloud accepted the batch, but old prod may omit per-file
			// results and leave us doing a follow-up ReadFile for revision
			// discovery. Keep the outbox record pending so restart/reconnect
			// can retry with the same contentIdentity instead of silently
			// losing the command.
			if incErr := s.incrementOutboxAttempt(record, err); incErr != nil && firstErr == nil {
				firstErr = incErr
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		revision := result.Revision
		if strings.TrimSpace(revision) == "" {
			revision = s.state.Files[pendingWrite.remotePath].Revision
		}
		record.Revision = revision
		if strings.TrimSpace(response.CorrelationID) != "" {
			record.CorrelationID = strings.TrimSpace(response.CorrelationID)
		}
		record.OpID = strings.TrimSpace(result.OpID)
		if result.Writeback != nil {
			record.DispatchStatus = strings.TrimSpace(result.Writeback.State)
		}
		if record.OpID == "" {
			// Legacy servers only prove upload acceptance. Keep compatibility
			// with v0.8.20-era clouds; v0.8.21+ receipts use opId below.
			if err := s.ackOutboxRecord(record, revision, response.CorrelationID); err != nil && firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := s.saveOutboxRecord(record); err != nil && firstErr == nil {
			firstErr = err
			continue
		}
		if !settleReceipts && isPendingWritebackState(record.DispatchStatus) {
			// The content and its filesystem event are already committed. Keep
			// the operation receipt durable and let the maintenance path settle
			// it without adding one GET round trip per saved file here.
			deferredReceipts = append(deferredReceipts, record)
			continue
		}
		if err := s.settleOutboxRecord(ctx, record); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.scheduleOutboxReceiptSettlements(deferredReceipts)
	return firstErr
}

func isPendingWritebackState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "pending", "queued", "running":
		return true
	default:
		return false
	}
}

func (s *Syncer) settleOutboxRecord(ctx context.Context, record outboxRecord) error {
	op, err := s.client.GetOperation(ctx, s.workspace, record.OpID)
	return s.applyOutboxOperationResult(record, op, err)
}

func (s *Syncer) applyOutboxOperationResult(record outboxRecord, op OperationStatus, err error) error {
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			// The provider dispatch was accepted and returned an opID, but the
			// operation record may be eventually consistent. Keep the durable
			// receipt retryable and poll it on a later cycle instead of turning
			// the first 404 into a permanent receiptless NeedsAttention state.
			return s.scheduleOutboxReceiptPoll(record, err)
		}
		s.recordCloudFailure(err)
		return s.incrementOutboxAttempt(record, err)
	}
	s.recordCloudSuccess()

	status := strings.TrimSpace(op.Status)
	if status == "" {
		status = "pending"
	}
	record.DispatchStatus = status
	if strings.TrimSpace(op.OpID) != "" {
		record.OpID = strings.TrimSpace(op.OpID)
	}
	switch status {
	case "succeeded":
		revision := strings.TrimSpace(record.Revision)
		if revision == "" {
			revision = strings.TrimSpace(op.Revision)
		}
		return s.ackOutboxRecord(record, revision, record.CorrelationID)
	case "failed", "dead_lettered", "canceled":
		reason := ""
		if op.LastError != nil && strings.TrimSpace(*op.LastError) != "" {
			reason = strings.TrimSpace(*op.LastError)
		} else {
			reason = fmt.Sprintf("writeback op %s status %s", record.OpID, status)
		}
		if err := s.failOutboxRecordNeedsAttention(record, reason); err != nil {
			return err
		}
		return errors.New(reason)
	case "pending", "running", "queued":
		record.ReceiptPollCount = 0
		record.LastError = ""
		record.NextAttemptAt = ""
		return s.saveOutboxRecord(record)
	default:
		record.LastError = fmt.Sprintf("writeback op %s status %s", record.OpID, status)
		return s.saveOutboxRecord(record)
	}
}

// scheduleOutboxReceiptSettlements polls accepted operation receipts outside
// the Syncer's state mutex. The visibility-critical bulk POST can therefore
// return immediately, while receipt GETs run with bounded concurrency and only
// take the state lock for their short durable ack/failure transition.
func (s *Syncer) scheduleOutboxReceiptSettlements(records []outboxRecord) {
	for _, record := range records {
		record := record
		opID := strings.TrimSpace(record.OpID)
		if opID == "" {
			continue
		}
		s.receiptMu.Lock()
		if s.receiptActive == nil {
			s.receiptActive = make(map[string]struct{})
		}
		if s.receiptSem == nil {
			s.receiptSem = make(chan struct{}, defaultReceiptSettlementWorkers)
		}
		if _, active := s.receiptActive[opID]; active {
			s.receiptMu.Unlock()
			continue
		}
		s.receiptActive[opID] = struct{}{}
		sem := s.receiptSem
		s.receiptMu.Unlock()

		started := s.startBackground(func(root context.Context) {
			defer func() {
				s.receiptMu.Lock()
				delete(s.receiptActive, opID)
				s.receiptMu.Unlock()
			}()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-root.Done():
				return
			}
			timeout := s.outboxFlushTimeout
			if timeout <= 0 {
				timeout = defaultOutboxFlushTimeout
			}
			ctx, cancel := context.WithTimeout(root, timeout)
			op, opErr := s.client.GetOperation(ctx, s.workspace, opID)
			cancel()
			// Owner shutdown leaves the durable receipt pending for the next
			// mount; it must not consume retries or affect cloud health.
			if root.Err() != nil {
				return
			}

			s.mu.Lock()
			current, readErr := s.readOutboxRecord(s.pendingOutboxPath(record.CommandID))
			if errors.Is(readErr, os.ErrNotExist) {
				s.mu.Unlock()
				return
			}
			if readErr != nil {
				s.logf("async writeback receipt reload failed for %s: %v", opID, readErr)
				s.mu.Unlock()
				return
			}
			if strings.TrimSpace(current.OpID) != opID {
				s.mu.Unlock()
				return
			}
			if err := s.applyOutboxOperationResult(current, op, opErr); err != nil {
				s.markSyncError(err)
				s.logf("async writeback receipt settlement failed for %s: %v", opID, err)
			}
			s.mu.Unlock()
			// The outbox record above is the durable receipt. Coalesce the
			// derived state document instead of making every receipt worker hold
			// the main state mutex through a full outbox summary scan.
			s.scheduleLocalWriteCheckpoint()
		})
		if !started {
			s.receiptMu.Lock()
			delete(s.receiptActive, opID)
			s.receiptMu.Unlock()
		}
	}
}

func (s *Syncer) scheduleLocalWriteCheckpoint() {
	s.checkpointMu.Lock()
	defer s.checkpointMu.Unlock()

	now := time.Now()
	if s.checkpointStarted.IsZero() {
		s.checkpointStarted = now
	}
	s.checkpointVersion++
	version := s.checkpointVersion
	delay := localWriteCheckpointQuietTime
	if remaining := localWriteCheckpointMaxWait - now.Sub(s.checkpointStarted); remaining < delay {
		delay = remaining
	}
	if delay <= 0 {
		delay = time.Nanosecond
	}
	if s.checkpointTimer != nil {
		if s.checkpointTimer.Stop() {
			s.backgroundWG.Done()
		}
	}
	s.backgroundMu.Lock()
	if s.backgroundClosed {
		s.backgroundMu.Unlock()
		s.checkpointTimer = nil
		s.checkpointStarted = time.Time{}
		s.checkpointDeferred = true
		return
	}
	s.backgroundWG.Add(1)
	s.backgroundMu.Unlock()
	s.checkpointTimer = time.AfterFunc(delay, func() {
		defer s.backgroundWG.Done()
		s.checkpointMu.Lock()
		if s.checkpointVersion != version {
			s.checkpointMu.Unlock()
			return
		}
		s.checkpointTimer = nil
		s.checkpointStarted = time.Time{}
		s.checkpointMu.Unlock()

		s.runCheckpointTestHook("local-write-checkpoint-before-save")
		s.mu.Lock()
		// Match the WebSocket checkpoint contract: persist only the private
		// recovery cursor/state on the burst path. The public .relay/state.json
		// document is derived observability data and is refreshed by the next
		// normal reconcile instead of scanning the complete outbox here.
		err := s.savePrivateState()
		s.mu.Unlock()
		if err != nil {
			s.logf("coalesced local-write checkpoint failed: %v", err)
		}
	})
}

func chunkOutboxRecords(records []outboxRecord, maxBytes int64) [][]outboxRecord {
	if len(records) == 0 {
		return nil
	}
	if maxBytes <= 0 {
		return [][]outboxRecord{records}
	}
	// Each record is encoded exactly once and the request size is tracked
	// incrementally. The boundaries are byte-identical to measuring
	// bulkWriteRequestSize(current+record) on every append (see
	// TestChunkOutboxRecordsMatchesLegacyBoundaries), without re-encoding the
	// whole pending chunk per record — that was O(n^2) in bytes and dominated
	// large --push-local-once seeds.
	chunks := make([][]outboxRecord, 0, 1)
	current := make([]outboxRecord, 0, len(records))
	var sizer bulkWriteRequestSizer
	for _, record := range records {
		itemSize, ok := bulkWriteFileEncodedSize(outboxRecordAsBulkFile(record))
		if len(current) > 0 && sizer.sizeWith(itemSize, ok) > maxBytes {
			chunks = append(chunks, append([]outboxRecord(nil), current...))
			current = current[:0]
			sizer = bulkWriteRequestSizer{}
		}
		current = append(current, record)
		sizer.add(itemSize, ok)
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	return chunks
}

func outboxRecordsAsBulkFiles(records []outboxRecord) []BulkWriteFile {
	files := make([]BulkWriteFile, 0, len(records))
	for _, record := range records {
		files = append(files, outboxRecordAsBulkFile(record))
	}
	return files
}

func outboxRecordAsBulkFile(record outboxRecord) BulkWriteFile {
	return BulkWriteFile{
		Path:            record.RemotePath,
		Type:            normalizeRemoteType(record.Type),
		Target:          record.Target,
		Mode:            record.Mode,
		ContentType:     record.ContentType,
		Content:         record.Content,
		Encoding:        record.Encoding,
		ContentIdentity: outboxRecordContentIdentity(record),
		IfMatch:         record.ExpectedRevision,
	}
}

// outboxRecordContentIdentity derives the server-side dedupe key for a durable
// outbox record. Writeback "create draft" paths must dedupe on
// (workspace, path, content hash) — the same identity used by the in-flight
// `bulkWriteFilesForPending` path and by the CLI's direct `relayfile writeback
// push`. Keying those on the per-record commandId instead would mint a second
// idempotency key for identical content, so a direct push racing a mount-daemon
// flush of the same pending receipt could create duplicate provider
// drafts/tickets. Non-draft mount commands keep the commandId identity, which is
// stable across reconnect/restart.
func outboxRecordContentIdentity(record outboxRecord) *ContentIdentity {
	if identity := mountWritebackCreateDraftContentIdentity(record.WorkspaceID, record.RemotePath, record.Hash); identity != nil {
		return identity
	}
	return &ContentIdentity{
		Kind:       "mount-command",
		Key:        record.CommandID,
		TTLSeconds: 7 * 24 * 60 * 60,
	}
}

func bulkWriteFilesForPending(workspaceID string, pending []pendingBulkWrite) []BulkWriteFile {
	files := make([]BulkWriteFile, 0, len(pending))
	for _, pendingWrite := range pending {
		files = append(files, bulkWriteFileForPending(workspaceID, pendingWrite))
	}
	return files
}

func bulkWriteFileForPending(workspaceID string, pendingWrite pendingBulkWrite) BulkWriteFile {
	return BulkWriteFile{
		Path:            pendingWrite.remotePath,
		Type:            normalizeRemoteType(pendingWrite.snapshot.Type),
		Target:          pendingWrite.snapshot.Target,
		Mode:            pendingWrite.snapshot.Mode,
		ContentType:     pendingWrite.snapshot.ContentType,
		Content:         pendingWrite.snapshot.WireContent,
		Encoding:        pendingWrite.snapshot.Encoding,
		ContentIdentity: mountWritebackCreateDraftContentIdentity(workspaceID, pendingWrite.remotePath, pendingWrite.snapshot.Hash),
	}
}

func hasSymlinkBulkWrite(files []BulkWriteFile) bool {
	for _, file := range files {
		if isSymlinkType(file.Type) {
			return true
		}
	}
	return false
}

func mountWritebackCreateDraftContentIdentity(workspaceID, normalizedRemotePath, contentHash string) *ContentIdentity {
	if !isMountWritebackCreateDraftPath(normalizedRemotePath) {
		return nil
	}
	return newMountWritebackCreateDraftContentIdentity(workspaceID, normalizedRemotePath, contentHash)
}

func isMountWritebackCreateDraftPath(remotePath string) bool {
	if relayfile.IsDraftFilePath(remotePath) {
		return true
	}
	base := path.Base(normalizeRemotePath(remotePath))
	return strings.HasPrefix(base, "factory-create-") && strings.HasSuffix(base, ".json")
}

func newMountWritebackCreateDraftContentIdentity(workspaceID, normalizedRemotePath, contentHash string) *ContentIdentity {
	return &ContentIdentity{
		Kind:       mountWritebackCreateDraftContentIdentityKind,
		Key:        fmt.Sprintf("%s:%s:%s", workspaceID, normalizedRemotePath, contentHash),
		TTLSeconds: mountWritebackCreateDraftContentIdentityTTLSeconds,
	}
}

const mountRolloutMergeContentIdentityKind = "mount-rollout-merge"
const mountRolloutMergeContentIdentityTTLSeconds = 7 * 24 * 60 * 60

// mountRolloutMergeContentIdentity derives a stable dedupe key for a mount
// rollout merge request from its logical inputs (not a timestamp), so that
// doJSON's automatic retry on a 5xx/429/lost-response resends the identical
// key and the server's operation dedup (findExistingMergeOpLocked) returns
// the original result instead of committing the same merge twice — each
// double-commit would otherwise mint an extra revision, filesystem event,
// and provider writeback for content that already landed.
func mountRolloutMergeContentIdentity(workspaceID, remotePath, strategy, baseRevision, contentHash string) *ContentIdentity {
	return &ContentIdentity{
		Kind:       mountRolloutMergeContentIdentityKind,
		Key:        fmt.Sprintf("%s:%s:%s:%s:%s", workspaceID, normalizeRemotePath(remotePath), strategy, baseRevision, contentHash),
		TTLSeconds: mountRolloutMergeContentIdentityTTLSeconds,
	}
}

func chunkPendingBulkWrites(workspaceID string, pending []pendingBulkWrite, maxBytes int64) [][]pendingBulkWrite {
	if len(pending) == 0 {
		return nil
	}
	if maxBytes <= 0 {
		return [][]pendingBulkWrite{pending}
	}
	chunks := make([][]pendingBulkWrite, 0, 1)
	current := make([]pendingBulkWrite, 0, len(pending))
	var sizer bulkWriteRequestSizer
	for _, item := range pending {
		itemSize, ok := bulkWriteFileEncodedSize(bulkWriteFileForPending(workspaceID, item))
		if len(current) > 0 && sizer.sizeWith(itemSize, ok) > maxBytes {
			chunks = append(chunks, append([]pendingBulkWrite(nil), current...))
			current = current[:0]
			sizer = bulkWriteRequestSizer{}
		}
		current = append(current, item)
		sizer.add(itemSize, ok)
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	return chunks
}

func bulkWriteRequestSize(files []BulkWriteFile) int64 {
	body := struct {
		Files []BulkWriteFile `json:"files"`
	}{Files: files}
	data, err := json.Marshal(body)
	if err != nil {
		return 0
	}
	return int64(len(data))
}

// bulkWriteRequestEnvelopeBytes is len(`{"files":[`) + len(`]}`): the fixed
// framing json.Marshal emits around a non-empty files array.
const bulkWriteRequestEnvelopeBytes int64 = int64(len(`{"files":[`) + len(`]}`))

// bulkWriteFileEncodedSize returns the length of file's JSON encoding as an
// element of the bulk request array. encoding/json encodes slice elements
// with the same encoder state (including HTML escaping) as a standalone
// json.Marshal of the element, so the request body is exactly the envelope
// plus each element plus one comma between elements.
func bulkWriteFileEncodedSize(file BulkWriteFile) (int64, bool) {
	data, err := json.Marshal(file)
	if err != nil {
		return 0, false
	}
	return int64(len(data)), true
}

// bulkWriteRequestSizer incrementally tracks bulkWriteRequestSize for a
// growing files slice. It reproduces bulkWriteRequestSize exactly, including
// its "0 on encode error" result, so callers keep identical batch boundaries.
type bulkWriteRequestSizer struct {
	count     int
	itemBytes int64
	invalid   bool
}

func (z *bulkWriteRequestSizer) add(itemSize int64, ok bool) {
	if !ok {
		z.invalid = true
	}
	z.count++
	z.itemBytes += itemSize
}

// size is bulkWriteRequestSize of the files added so far (non-empty).
func (z bulkWriteRequestSizer) size() int64 {
	if z.invalid || z.count == 0 {
		return 0
	}
	return bulkWriteRequestEnvelopeBytes + z.itemBytes + int64(z.count-1)
}

// sizeWith is bulkWriteRequestSize of the files added so far plus one more
// element of itemSize bytes.
func (z bulkWriteRequestSizer) sizeWith(itemSize int64, ok bool) int64 {
	z.add(itemSize, ok)
	return z.size()
}

func (s *Syncer) reconcileBulkWrite(ctx context.Context, pendingWrite pendingBulkWrite, revision string) error {
	tracked := pendingWrite.tracked
	contentType := strings.TrimSpace(pendingWrite.snapshot.ContentType)
	revision = strings.TrimSpace(revision)
	if revision == "" {
		remoteFile, err := s.client.ReadFile(ctx, s.workspace, pendingWrite.remotePath)
		if err != nil {
			return err
		}
		revision = remoteFile.Revision
		if contentType == "" {
			contentType = strings.TrimSpace(remoteFile.ContentType)
		}
		if remoteFile.Type != "" {
			pendingWrite.snapshot.Type = normalizeRemoteType(remoteFile.Type)
			pendingWrite.snapshot.Target = remoteFile.Target
			pendingWrite.snapshot.Mode = remoteFile.Mode
		}
	}
	// The realtime watcher path deliberately releases s.mu while the bulk POST
	// is in flight. A later WebSocket revision can therefore be applied before
	// this acknowledgement is processed. Never let the older ACK rewind the
	// tracked revision/hash (or the working tree) after that advancement.
	if current, ok := s.state.Files[pendingWrite.remotePath]; ok &&
		current.Revision != "" && current.Revision != revision &&
		current.Revision != pendingWrite.tracked.Revision {
		return nil
	}
	tracked.ContentType = contentType
	s.state.Files[pendingWrite.remotePath] = trackedFile{
		Revision:          revision,
		ContentType:       tracked.ContentType,
		Encoding:          normalizeEncoding(pendingWrite.snapshot.Encoding),
		Type:              normalizeRemoteType(pendingWrite.snapshot.Type),
		Target:            pendingWrite.snapshot.Target,
		Mode:              pendingWrite.snapshot.Mode,
		Hash:              pendingWrite.snapshot.Hash,
		Dirty:             false,
		LocalRelativePath: tracked.LocalRelativePath,
		ReadOnly:          false,
	}
	s.resolveConflictArtifacts(pendingWrite.remotePath)
	return nil
}

func (s *Syncer) handleWriteError(
	ctx context.Context,
	remotePath, localPath string,
	snapshot localSnapshot,
	tracked trackedFile,
	exists bool,
	conflicted map[string]struct{},
	err error,
) (idempotent bool, handledErr error) {
	if errors.Is(err, ErrConflict) {
		// Idempotent write success: our own write already landed.
		//
		// The transport retries 429/5xx internally, so a write whose response
		// was lost is re-sent carrying the same expectedRevision the first
		// attempt used. The server — now holding the revision that first
		// attempt created — answers 409. Nothing diverged: the remote holds
		// exactly the bytes we were trying to write.
		//
		// Treating that as a conflict is not merely noisy. It materializes a
		// conflict artifact and leaves the outbox entry unresolved, and the
		// warm-start audit then refuses to boot the sandbox at all
		// (relayfile_mount_intent_warm_audit_unresolved_outbox) — so a
		// delivery that SUCCEEDED wedges every later run of the agent, and
		// only destroying the sandbox clears it. Observed 2026-09-04 on
		// repo-intel: two Slack messages byte-identical to the remote, filed
		// as failed, blocking every subsequent run.
		//
		// This mirrors the idempotent-delete case in the delete path below,
		// which already treats "the remote is already in the state I asked
		// for" as success rather than as a conflict.
		//
		// The comparison is on content, never on revision: an equal hash is
		// positive evidence the remote is what we wanted. A read error, a
		// decode error, an empty local hash, or any mismatch falls straight
		// through to the conflict handling below — this may only ever turn a
		// false conflict into a success, never suppress a real one.
		if snapshot.Hash != "" {
			if remoteFile, readErr := s.client.ReadFile(ctx, s.workspace, remotePath); readErr == nil {
				// A matching hash is not enough: the revision has to be usable too.
				// Adopting an empty one clears the tracked revision, and the next local
				// edit then falls back to ExpectedRevision "0", which Store.BulkWrite
				// rejects against an existing file — the path would never sync again.
				// Fall through to the normal conflict handling instead, which keeps the
				// record retryable.
				if remoteBytes, decodeErr := decodeRemoteFileContent(remoteFile); decodeErr == nil &&
					strings.TrimSpace(remoteFile.Revision) != "" &&
					hashBytes(remoteBytes) == snapshot.Hash {
					s.logf("write conflict on %s resolved as idempotent: remote content already matches", remotePath)
					contentType := strings.TrimSpace(snapshot.ContentType)
					if contentType == "" {
						contentType = strings.TrimSpace(remoteFile.ContentType)
					}
					remoteRevision := strings.TrimSpace(remoteFile.Revision)
					// Never let this older acknowledgement rewind tracked state.
					// The realtime watcher releases s.mu while the bulk POST is in
					// flight, so a WebSocket revision can already have advanced the
					// tracked file past the revision we just read back. Mirrors the
					// guard in reconcileBulkWrite, for the same race. The write still
					// landed, so this is still an idempotent success — we simply do
					// not overwrite newer state to say so.
					if current, ok := s.state.Files[remotePath]; !ok ||
						current.Revision == "" || current.Revision == remoteRevision ||
						current.Revision == tracked.Revision {
						s.state.Files[remotePath] = trackedFile{
							Revision:          remoteRevision,
							ContentType:       contentType,
							Encoding:          normalizeEncoding(snapshot.Encoding),
							Hash:              snapshot.Hash,
							Dirty:             false,
							LocalRelativePath: tracked.LocalRelativePath,
							ReadOnly:          false,
						}
					}
					s.resolveConflictArtifacts(remotePath)
					return true, nil
				}
			}
		}

		// Mount rollout: for a merge-eligible path with a verified base in
		// the shadow cache, try a three-way line merge before treating this
		// as a conflict at all. Any miss or failure here — cache miss,
		// merge_conflict, merge_ineligible, merge_base_unavailable, a
		// transport error, an unreadable readback — falls straight through
		// to today's conflict-artifact behavior below; a failed merge
		// attempt must never be worse than not having attempted one.
		if s.attemptMountRolloutMerge(ctx, remotePath, localPath, snapshot, tracked) {
			return false, nil
		}
		if conflicted != nil {
			conflicted[remotePath] = struct{}{}
		}
		return false, s.materializeConflict(ctx, remotePath, localPath, snapshot, tracked)
	}

	var schemaErr *SchemaValidationError
	if errors.As(err, &schemaErr) {
		// Per contract §8.2, a schema-validation failure is a graceful
		// per-file degradation: quarantine the local body, restore the
		// last known remote, and let the user fix the offending file
		// without aborting the cycle.
		return false, s.materializeSchemaInvalid(ctx, remotePath, localPath, snapshot, tracked, schemaErr.Message)
	}

	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusForbidden {
		if !exists {
			// The server rejected the create. Do NOT delete the local file —
			// destroying user data on permission failure is worse than the
			// workspace drifting out of sync. Record the denial + hash so the
			// next cycle skips re-pushing (no log spam) unless the file
			// changes, in which case we retry.
			s.logDenial(
				"WRITE_DENIED",
				remotePath,
				"agent does not have write permission; local copy preserved",
			)
			s.state.Files[remotePath] = trackedFile{
				ContentType:       snapshot.ContentType,
				Hash:              snapshot.Hash,
				LocalRelativePath: tracked.LocalRelativePath,
				WriteDenied:       true,
				DeniedHash:        snapshot.Hash,
			}
			return false, nil
		}
		return false, s.revertReadonlyFile(ctx, remotePath, localPath, tracked, snapshot.ContentType)
	}

	return false, err
}

func (s *Syncer) materializeConflict(ctx context.Context, remotePath, localPath string, snapshot localSnapshot, tracked trackedFile) error {
	artifactPath, artifactErr := s.writeConflictArtifact(remotePath, tracked.Revision, snapshot.RawContent)
	if artifactErr != nil {
		return artifactErr
	}

	remoteFile, readErr := s.client.ReadFile(ctx, s.workspace, remotePath)
	if readErr != nil {
		tracked.ContentType = snapshot.ContentType
		tracked.Encoding = normalizeEncoding(snapshot.Encoding)
		tracked.Hash = snapshot.Hash
		tracked.Dirty = true
		s.state.Files[remotePath] = tracked
		return readErr
	}

	remoteBytes, decodeErr := decodeRemoteFileContent(remoteFile)
	if decodeErr != nil {
		return decodeErr
	}
	remoteFile.Type = normalizeRemoteType(remoteFile.Type)
	if isSymlinkType(remoteFile.Type) {
		if err := validateSymlinkTarget(s.localRoot, localPath, remoteFile.Target); err != nil {
			return err
		}
	}
	if err := s.assertNotMountRoot(localPath); err != nil {
		s.logf("skipping conflict materialization for %s: %v", remotePath, err)
		return nil
	}
	if err := ensureSecureParentDirectory(s.localRoot, localPath); err != nil {
		return err
	}
	var writeErr error
	if isSymlinkType(remoteFile.Type) {
		writeErr = writeSymlinkAtomicSecure(s.localRoot, localPath, remoteFile.Target)
	} else {
		writeErr = writeFileAtomicSecure(s.localRoot, localPath, remoteBytes, 0o644)
	}
	if writeErr != nil {
		return writeErr
	}
	if err := s.applyLocalPermissionsForMode(localPath, s.canWritePath(remotePath), remoteFile.Mode); err != nil {
		return err
	}

	contentType := strings.TrimSpace(remoteFile.ContentType)
	if contentType == "" {
		contentType = snapshot.ContentType
	}
	s.state.Files[remotePath] = trackedFile{
		Revision:          remoteFile.Revision,
		ContentType:       contentType,
		Encoding:          normalizeEncoding(remoteFile.Encoding),
		Type:              remoteFile.Type,
		Target:            remoteFile.Target,
		Mode:              remoteFile.Mode,
		Hash:              hashBytes(remoteBytes),
		LocalRelativePath: tracked.LocalRelativePath,
		ReadOnly:          !s.canWritePath(remotePath),
	}
	s.logf("conflict at %s; local saved at %s", remotePath, artifactPath)
	return nil
}

// attemptMountRolloutMerge tries to resolve a same-path push conflict via
// Store.MergeFile before the caller falls back to materializeConflict's
// conflict-artifact-and-revert behavior. Returns true only when the merge
// was requested, applied on the server, AND the merged content was
// successfully confirmed and written to the local mirror — i.e. only when
// it is fully safe for the caller to treat this conflict as resolved. Any
// other outcome (no cached base, a merge_conflict/merge_ineligible/
// merge_base_unavailable response, a transport error, a readback or local
// write failure) returns false and leaves tracked/state untouched, so the
// caller's existing conflict handling runs exactly as it does today.
func (s *Syncer) attemptMountRolloutMerge(ctx context.Context, remotePath, localPath string, snapshot localSnapshot, tracked trackedFile) bool {
	if !mountRolloutMergeEligible(remotePath) {
		return false
	}
	baseContent, ok := s.readShadowContent(remotePath, tracked.Revision)
	if !ok {
		return false
	}
	contentType := snapshot.ContentType
	if contentType == "" {
		contentType = "text/plain"
	}
	result, err := s.client.MergeFile(ctx, s.workspace, remotePath, MergeStrategyThreeWayLines, tracked.Revision, string(baseContent), string(snapshot.RawContent), contentType)
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) {
			s.logf("mount rollout: merge attempt for %s did not apply (%s), falling back to conflict handling", remotePath, httpErr.Code)
		} else {
			s.logf("mount rollout: merge attempt for %s failed (%v), falling back to conflict handling", remotePath, err)
		}
		return false
	}

	// The merge landed on the server. From here on, any failure to confirm
	// and mirror it locally falls back rather than guesses — the fallback
	// path re-reads the server's current (now-merged) state on its own, so
	// worst case is a redundant conflict artifact, never a wrong local file.
	remoteFile, readErr := s.client.ReadFile(ctx, s.workspace, remotePath)
	if readErr != nil {
		s.logf("mount rollout: merge for %s applied (revision %s) but readback failed (%v), falling back to conflict handling", remotePath, result.TargetRevision, readErr)
		return false
	}
	if isSymlinkType(remoteFile.Type) {
		// A successful text merge cannot produce a symlink. Defer to the
		// ordinary conflict path so the remote link is materialized with its
		// target metadata instead of being flattened into a regular file.
		return false
	}
	remoteBytes, decodeErr := decodeRemoteFileContent(remoteFile)
	if decodeErr != nil {
		s.logf("mount rollout: merge for %s applied but readback content was undecodable (%v), falling back to conflict handling", remotePath, decodeErr)
		return false
	}
	if err := s.assertNotMountRoot(localPath); err != nil {
		s.logf("skipping merge materialization for %s: %v", remotePath, err)
		return false
	}
	if err := ensureSecureParentDirectory(s.localRoot, localPath); err != nil {
		s.logf("mount rollout: merge for %s applied but local write failed (%v), falling back to conflict handling", remotePath, err)
		return false
	}
	if err := writeFileAtomicSecure(s.localRoot, localPath, remoteBytes, 0o644); err != nil {
		s.logf("mount rollout: merge for %s applied but local write failed (%v), falling back to conflict handling", remotePath, err)
		return false
	}
	if err := s.applyLocalPermissionsForMode(localPath, s.canWritePath(remotePath), remoteFile.Mode); err != nil {
		s.logf("mount rollout: merge for %s applied but permission apply failed (%v), falling back to conflict handling", remotePath, err)
		return false
	}

	contentTypeOut := strings.TrimSpace(remoteFile.ContentType)
	if contentTypeOut == "" {
		contentTypeOut = snapshot.ContentType
	}
	// Mutate the existing tracked entry rather than rebuilding it: only the
	// fields the merge actually determined (revision/content type/encoding/
	// hash/read-only) should change. DeletePending/Denied/WriteDenied/
	// DeniedHash are unrelated to a same-path write conflict and must not
	// silently reset just because this particular write happened to go
	// through the merge path instead of an ordinary push.
	tracked.Revision = remoteFile.Revision
	tracked.ContentType = contentTypeOut
	tracked.Encoding = normalizeEncoding(remoteFile.Encoding)
	tracked.Hash = hashBytes(remoteBytes)
	tracked.Dirty = false
	tracked.ReadOnly = !s.canWritePath(remotePath)
	s.state.Files[remotePath] = tracked
	s.recordShadowContent(remotePath, remoteFile.Revision, remoteBytes)
	s.logf("mount rollout: auto-merged %s (base %s -> %s)", remotePath, tracked.Revision, remoteFile.Revision)
	return true
}

// materializeSchemaInvalid implements contract §8.2: park the local body in
// .relay/conflicts/<path>.invalid.<ts>, restore the prior remote into the
// original path, and clear the dirty/pending flags so reconcile does not
// keep retrying the same invalid body. If the remote does not yet exist
// (the offending write was a CREATE), the local file is removed so the
// invalid body does not stay in the mirror.
func (s *Syncer) materializeSchemaInvalid(
	ctx context.Context,
	remotePath, localPath string,
	snapshot localSnapshot,
	tracked trackedFile,
	violation string,
) error {
	artifactPath, artifactErr := s.writeSchemaInvalidArtifact(remotePath, time.Now().UTC(), snapshot.RawContent)
	if artifactErr != nil {
		return artifactErr
	}

	violationDescription := strings.TrimSpace(violation)
	if violationDescription == "" {
		violationDescription = "body did not match the adapter schema"
	}

	remoteFile, readErr := s.client.ReadFile(ctx, s.workspace, remotePath)
	if readErr != nil {
		// No prior remote version to restore — typical for a CREATE that
		// violated the schema. Remove the local file and stop tracking
		// it so the next reconcile does not re-push.
		_ = removeLocalNoFollow(s.localRoot, localPath)
		delete(s.state.Files, remotePath)
		s.logf("schema validation failed at %s (%s); local saved at %s; no prior remote version to restore",
			remotePath, violationDescription, artifactPath)
		return nil
	}

	remoteBytes, decodeErr := decodeRemoteFileContent(remoteFile)
	if decodeErr != nil {
		return decodeErr
	}
	remoteFile.Type = normalizeRemoteType(remoteFile.Type)
	if isSymlinkType(remoteFile.Type) {
		if err := validateSymlinkTarget(s.localRoot, localPath, remoteFile.Target); err != nil {
			return err
		}
	}
	if err := s.assertNotMountRoot(localPath); err != nil {
		s.logf("skipping schema-invalid materialization for %s: %v", remotePath, err)
		return nil
	}
	if err := ensureSecureParentDirectory(s.localRoot, localPath); err != nil {
		return err
	}
	var writeErr error
	if isSymlinkType(remoteFile.Type) {
		writeErr = writeSymlinkAtomicSecure(s.localRoot, localPath, remoteFile.Target)
	} else {
		writeErr = writeFileAtomicSecure(s.localRoot, localPath, remoteBytes, 0o644)
	}
	if writeErr != nil {
		return writeErr
	}
	if err := s.applyLocalPermissionsForMode(localPath, s.canWritePath(remotePath), remoteFile.Mode); err != nil {
		return err
	}

	contentType := strings.TrimSpace(remoteFile.ContentType)
	if contentType == "" {
		contentType = snapshot.ContentType
	}
	s.state.Files[remotePath] = trackedFile{
		Revision:          remoteFile.Revision,
		ContentType:       contentType,
		Encoding:          normalizeEncoding(remoteFile.Encoding),
		Type:              remoteFile.Type,
		Target:            remoteFile.Target,
		Mode:              remoteFile.Mode,
		Hash:              hashBytes(remoteBytes),
		LocalRelativePath: tracked.LocalRelativePath,
		ReadOnly:          !s.canWritePath(remotePath),
	}
	s.logf("schema validation failed at %s (%s); local saved at %s, remote restored",
		remotePath, violationDescription, artifactPath)
	return nil
}

func (s *Syncer) writeSchemaInvalidArtifact(remotePath string, ts time.Time, content []byte) (string, error) {
	if err := safefs.MkdirShared(s.conflictsDir); err != nil {
		return "", err
	}
	artifactPath := schemaInvalidArtifactPath(s.conflictsDir, remotePath, ts)
	if err := safefs.MkdirShared(filepath.Dir(artifactPath)); err != nil {
		return "", err
	}
	return artifactPath, writeFileAtomic(artifactPath, content, 0o644)
}

func schemaInvalidArtifactPath(baseDir, remotePath string, ts time.Time) string {
	rel := strings.TrimPrefix(normalizeRemotePath(remotePath), "/")
	stamp := ts.UTC().Format("20060102T150405Z")
	return filepath.Join(baseDir, filepath.FromSlash(rel)+".invalid."+stamp)
}

func bulkWriteErrorAsError(writeErr BulkWriteError) error {
	statusCode := 0
	switch strings.TrimSpace(writeErr.Code) {
	case "forbidden":
		statusCode = http.StatusForbidden
	case "not_found":
		statusCode = http.StatusNotFound
	case "precondition_failed":
		statusCode = http.StatusPreconditionFailed
	case "conflict", "revision_conflict":
		return &ConflictError{Path: normalizeRemotePath(writeErr.Path)}
	case "schema_validation_failed", "validation_error":
		return &SchemaValidationError{
			Path:    normalizeRemotePath(writeErr.Path),
			Message: writeErr.Message,
		}
	}
	if statusCode != 0 || writeErr.Code != "" || writeErr.Message != "" {
		return &HTTPError{
			StatusCode: statusCode,
			Code:       writeErr.Code,
			Message:    writeErr.Message,
		}
	}
	return fmt.Errorf("bulk write failed for %s", normalizeRemotePath(writeErr.Path))
}

// defaultBulkUploadConcurrency bounds concurrent /fs/bulk POSTs while one
// flush drains several outbox chunks. Two full 8 MiB chunks fit the Cloud
// workspace's 16 MiB in-flight body budget; a third would only trade time for
// 429 workspace_busy retries.
const defaultBulkUploadConcurrency = 2

// maxBulkUploadConcurrency caps RELAYFILE_MOUNT_BULK_UPLOAD_CONCURRENCY.
const maxBulkUploadConcurrency = 8

func (s *Syncer) bulkUploadConcurrencyValue() int {
	if s.bulkUploadConcurrency > 0 {
		return s.bulkUploadConcurrency
	}
	return defaultBulkUploadConcurrency
}

// bulkUploadConcurrencyFromEnv reads RELAYFILE_MOUNT_BULK_UPLOAD_CONCURRENCY:
// a positive integer (1 restores strictly serial uploads), clamped to
// maxBulkUploadConcurrency. Invalid values keep the default.
func bulkUploadConcurrencyFromEnv(logger Logger) int {
	raw := strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_BULK_UPLOAD_CONCURRENCY"))
	if raw == "" {
		return defaultBulkUploadConcurrency
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		if logger != nil {
			logger.Printf("ignoring invalid RELAYFILE_MOUNT_BULK_UPLOAD_CONCURRENCY=%q", raw)
		}
		return defaultBulkUploadConcurrency
	}
	if v > maxBulkUploadConcurrency {
		return maxBulkUploadConcurrency
	}
	return v
}

func (s *Syncer) bulkFlushThresholdValue() int {
	if s.bulkFlushThreshold > 0 {
		return s.bulkFlushThreshold
	}
	return defaultBulkFlushThreshold
}

func (s *Syncer) revertReadonlyFile(ctx context.Context, remotePath, localPath string, tracked trackedFile, fallbackContentType string) error {
	s.logDenial("WRITE_DENIED", remotePath, "agent does not have write permission")
	if err := s.assertNotMountRoot(localPath); err != nil {
		s.logf("skipping readonly revert for %s: %v", remotePath, err)
		return nil
	}
	remoteFile, readErr := s.client.ReadFile(ctx, s.workspace, remotePath)
	if readErr == nil {
		remoteFile.Type = normalizeRemoteType(remoteFile.Type)
		if isSymlinkType(remoteFile.Type) {
			if err := validateSymlinkTarget(s.localRoot, localPath, remoteFile.Target); err != nil {
				return err
			}
		}
		remoteBytes, decodeErr := decodeRemoteFileContent(remoteFile)
		if decodeErr != nil {
			return decodeErr
		}
		contentType := strings.TrimSpace(remoteFile.ContentType)
		if contentType == "" {
			contentType = strings.TrimSpace(fallbackContentType)
			if contentType == "" {
				contentType = detectContentType(localPath)
			}
		}
		if err := ensureSecureParentDirectory(s.localRoot, localPath); err != nil {
			return err
		}
		var writeErr error
		if isSymlinkType(remoteFile.Type) {
			writeErr = writeSymlinkAtomicSecure(s.localRoot, localPath, remoteFile.Target)
		} else {
			writeErr = writeFileAtomicSecure(s.localRoot, localPath, remoteBytes, 0o444)
		}
		if writeErr != nil {
			return writeErr
		}
		if err := s.applyLocalPermissionsForMode(localPath, false, remoteFile.Mode); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		tracked.Revision = remoteFile.Revision
		tracked.ContentType = contentType
		tracked.Encoding = normalizeEncoding(remoteFile.Encoding)
		tracked.Type = remoteFile.Type
		tracked.Target = remoteFile.Target
		tracked.Mode = remoteFile.Mode
		tracked.Hash = hashBytes(remoteBytes)
		s.logDenial("WRITE_REVERTED", remotePath, "file is read-only; content reverted to server version")
	} else {
		if err := s.applyLocalPermissionsForMode(localPath, false, tracked.Mode); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if tracked.ContentType == "" {
			tracked.ContentType = strings.TrimSpace(fallbackContentType)
			if tracked.ContentType == "" {
				tracked.ContentType = detectContentType(localPath)
			}
		}
	}
	tracked.Dirty = false
	tracked.Denied = false
	tracked.ReadOnly = true
	s.state.Files[remotePath] = tracked
	s.logf("write denied, reverted: %s", remotePath)
	return nil
}

func (s *Syncer) pushSingleDelete(ctx context.Context, remotePath, localPath string) error {
	tracked, exists := s.state.Files[remotePath]
	if !exists {
		delete(s.state.Files, remotePath)
		return nil
	}

	if !s.canWritePath(remotePath) || tracked.ReadOnly {
		return s.revertReadonlyFile(ctx, remotePath, localPath, tracked, "")
	}

	tracked.DeletePending = true
	tracked.Dirty = false
	s.state.Files[remotePath] = tracked

	err := s.client.DeleteFile(ctx, s.workspace, remotePath, tracked.Revision)
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			// Idempotent delete success: the remote is already absent, so a
			// snapshot captured before this observation must not restore it.
			s.markFullPullUpPath(remotePath)
			delete(s.state.Files, remotePath)
			return nil
		}
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusForbidden {
			tracked.DeletePending = false
			s.state.Files[remotePath] = tracked
			return s.revertReadonlyFile(ctx, remotePath, localPath, tracked, "")
		}
		if errors.Is(err, ErrConflict) {
			s.logf("conflict deleting %s; remote changed", remotePath)
			remoteFile, readErr := s.client.ReadFile(ctx, s.workspace, remotePath)
			if readErr == nil {
				return s.applyRemoteFile(remotePath, remoteFile, nil)
			}
			return nil
		}
		return err
	}
	s.markFullPullUpPath(remotePath)
	delete(s.state.Files, remotePath)
	return nil
}

func (s *Syncer) sync(ctx context.Context, forcePoll bool) error {
	s.mu.Lock()
	if s.syncActive {
		s.mu.Unlock()
		return errors.New("sync already in progress")
	}
	s.syncActive = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.syncActive = false
		s.mu.Unlock()
	}()
	return s.syncReserved(ctx, forcePoll)
}

func (s *Syncer) syncReserved(ctx context.Context, forcePoll bool) error {
	traceStarted := time.Now()
	// Top-of-cycle invariant: the mount root must exist and be a
	// directory. If a previous cycle, an external process, or a cloud
	// clobber wiped it out, refuse to continue rather than recreating
	// it under the daemon's feet. The recovery path is gated behind an
	// explicit operator acknowledgment (--reset-after-clobber).
	if err := s.assertMountRootInvariant(); err != nil {
		return err
	}
	s.mu.Lock()
	if err := s.loadState(); err != nil {
		s.mu.Unlock()
		return err
	}
	s.traceLatency("sync_state_loaded", traceStarted)
	// Write-only mounts never run the read-side bootstrap traversal (below,
	// they call markBootstrapComplete unconditionally), so a bootstrap
	// terminal error persisted before a mount was reconfigured write-only
	// must not permanently block it: skip the gate entirely rather than let
	// a stale read-side stall wedge writes that no longer depend on it.
	if !s.writeOnly {
		if terminalErr := s.persistedBootstrapTerminalError(); terminalErr != nil {
			// A process/supervisor restart must not silently re-arm a checkpoint
			// that already exhausted its bounded retry policy. Re-publish the saved
			// structured status and return before making any cloud request. Local
			// writes must not pause indefinitely just because the read-side
			// bootstrap is terminally wedged: keep draining the outbox so pending
			// writebacks are still delivered while the mount reports stalled.
			if !s.pullOnly {
				terminalConflicted := map[string]struct{}{}
				if flushErr := s.flushDueOutboxRecords(ctx, terminalConflicted); flushErr != nil {
					s.logf("outbox flush failed while bootstrap is terminally stalled: %v", flushErr)
				}
			}
			_ = s.saveState()
			s.mu.Unlock()
			return terminalErr
		}
	}

	s.mu.Unlock()

	if !s.writeOnly {
		if err := s.MaintainWebSocket(ctx); err != nil {
			s.logf("websocket unavailable; using polling sync: %v", err)
		}
	}
	s.traceLatency("sync_websocket_maintained", traceStarted)

	// Re-acquire lock for the remainder of the sync operation.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listenerHeartbeatAt = time.Now().UTC()
	s.markReconcileStarted()
	s.staleAliasSkips = 0
	if !s.pullOnly {
		if err := s.runClosingDigestJobsLocked(ctx); err != nil {
			s.markSyncError(err)
			_ = s.saveState()
			return err
		}
		if err := s.runRollingDigestJobsLocked(ctx); err != nil {
			s.markSyncError(err)
			_ = s.saveState()
			return err
		}
	}
	s.traceLatency("sync_digest_jobs_completed", traceStarted)

	conflicted := map[string]struct{}{}
	if !s.pullOnly {
		if err := s.flushDueOutboxRecords(ctx, conflicted); err != nil {
			s.markSyncError(err)
			_ = s.saveState()
			return err
		}
	}
	s.traceLatency("sync_outbox_flushed", traceStarted)
	didPoll := false
	if s.writeOnly {
		if !s.state.BootstrapComplete {
			s.markBootstrapComplete()
		}
	} else if !s.state.BootstrapComplete || s.forceFullReconcile {
		previousBootstrapCursor := s.state.BootstrapCursor
		previousBootstrapDirectories := append([]string(nil), s.state.BootstrapDirectories...)
		previousBootstrapPageOffset := s.state.BootstrapPageOffset
		pullErr := s.pullRemote(ctx, conflicted)
		if stallErr := s.recordBootstrapCycle(previousBootstrapCursor, previousBootstrapDirectories, previousBootstrapPageOffset, pullErr); stallErr != nil {
			s.markSyncError(stallErr)
			_ = s.saveState()
			return stallErr
		}
		if pullErr != nil {
			s.markSyncError(pullErr)
			_ = s.saveState()
			return pullErr
		}
		s.bootstrapped = true
		didPoll = true
	}

	if !s.pullOnly {
		var err error
		conflicted, err = s.pushLocal(ctx)
		if err != nil {
			s.markSyncError(err)
			_ = s.saveState()
			return err
		}
	}
	s.traceLatency("sync_local_push_completed", traceStarted)

	shouldPoll := !didPoll && (forcePoll || !s.bootstrapped || s.wsConn == nil)
	if shouldPoll && !s.writeOnly {
		if err := s.pullRemote(ctx, conflicted); err != nil {
			s.markSyncError(err)
			_ = s.saveState()
			return err
		}
		s.bootstrapped = true
	}
	s.traceLatency("sync_remote_pull_completed", traceStarted)
	s.markSyncSuccess()
	// A recursive watcher already maintains Dirty/DeletePending plus the
	// durable outbox. Re-walking and hashing a large repository solely to build
	// the public status document can monopolize the real-time state lane for an
	// entire polling interval. The first startup-recovery scan still ran in
	// pushLocal above; watcherless mounts retain the scan on every cycle.
	if !s.pullOnly && s.localWatcherActive && !s.pollLocalChanges {
		err := s.saveStateWithoutLocalScan()
		s.traceLatency("sync_state_saved", traceStarted)
		return err
	}
	err := s.saveState()
	s.traceLatency("sync_state_saved", traceStarted)
	return err
}

func (s *Syncer) persistedBootstrapTerminalError() error {
	if s.state.BootstrapComplete || s.state.LastError == nil {
		return nil
	}
	switch s.state.LastError.Code {
	case "bootstrap_stall_cycle_limit":
		limit := s.bootstrapStallCycles
		if limit <= 0 {
			limit = defaultBootstrapStallCycles
		}
		if s.state.BootstrapStallCycles < limit {
			// The operator raised the bounded retry limit after addressing the
			// checkpoint. Re-arm in place without discarding cursor progress.
			s.state.LastError = nil
			return nil
		}
		return &BootstrapStalledError{
			Cycles:             s.state.BootstrapStallCycles,
			Limit:              limit,
			Path:               s.bootstrapCurrentPath(),
			Cursor:             strings.TrimSpace(s.state.BootstrapCursor),
			PageOffset:         s.state.BootstrapPageOffset,
			DirectoriesPending: len(s.state.BootstrapDirectories),
		}
	case "bootstrap_traversal_limit":
		limit := s.bootstrapMaxDirectories
		if limit <= 0 {
			limit = defaultBootstrapMaxDirectories
		}
		if s.state.BootstrapDirectoriesDiscovered < limit {
			s.state.LastError = nil
			s.state.BootstrapBlockedPath = ""
			return nil
		}
		return &BootstrapTraversalLimitError{
			Path:                  s.bootstrapCurrentPath(),
			DirectoriesDiscovered: s.state.BootstrapDirectoriesDiscovered,
			Limit:                 limit,
		}
	default:
		return nil
	}
}

func (s *Syncer) runClosingDigestJobsLocked(ctx context.Context) error {
	if s.closeScheduler == nil {
		return nil
	}
	_, err := s.closeScheduler.Tick(ctx)
	return err
}

func (s *Syncer) runRollingDigestJobsLocked(ctx context.Context) error {
	if s.rollingCoalescer == nil || s.closeScheduler == nil || !s.rollingCoalescer.Due() {
		return nil
	}
	tz := s.closeScheduler.TZ
	if tz == nil {
		tz = time.UTC
	}
	clock := s.closeScheduler.Now
	if clock == nil {
		clock = time.Now
	}
	now := clock()
	if _, err := digest.WriteToday(ctx, s.closeScheduler.MountRoot, s.closeScheduler.Source, s.closeScheduler.Providers, now, tz, digest.BuildOptions{}); err != nil {
		return err
	}
	if _, err := digest.WriteThisWeek(ctx, s.closeScheduler.MountRoot, s.closeScheduler.Source, digest.ThisWeekWindow(now, now, s.closeScheduler.Providers, tz)); err != nil {
		return err
	}
	s.rollingCoalescer.MarkFlushed()
	return nil
}

func (s *Syncer) connectWebSocket(ctx context.Context) error {
	s.mu.Lock()
	if !s.websocketConnectDueLocked(time.Now()) {
		s.mu.Unlock()
		return nil
	}
	s.wsConnecting = true
	s.wsLastAttemptAt = time.Now().UTC()
	generation := s.wsGeneration
	cursor := strings.TrimSpace(s.state.EventsCursor)
	s.mu.Unlock()

	httpClient, ok := s.client.(*HTTPClient)
	if !ok {
		s.finishWebSocketConnectFailure(generation, 0)
		return nil
	}

	wsURL, err := httpClient.websocketURL(s.workspace, cursor, s.remoteRoot)
	if err != nil {
		s.finishWebSocketConnectFailure(generation, 0)
		return err
	}
	conn, response, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + httpClient.Token()},
		},
	})
	if err != nil {
		retryAfter := retryAfterFromResponse(response)
		s.finishWebSocketConnectFailure(generation, retryAfter)
		return webSocketDialError{err: err, retryAfter: retryAfter}
	}
	conn.SetReadLimit(maxWebSocketMessageBytes)

	readCtx, cancel := context.WithCancel(s.backgroundCtx)

	s.mu.Lock()
	if s.wsGeneration != generation || s.wsConn != nil {
		if s.wsGeneration == generation {
			s.wsConnecting = false
		}
		s.mu.Unlock()
		cancel()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return nil
	}
	s.wsConnecting = false
	s.wsConn = conn
	s.wsCancel = cancel
	s.wsNextAttempt = time.Time{}
	s.wsReconnectFailures = 0
	s.wsLastConnectedAt = time.Now().UTC()
	s.mu.Unlock()

	if !s.startBackground(func(context.Context) {
		s.readWebSocketLoop(readCtx, conn)
	}) {
		cancel()
		s.ResetWebSocket()
	}
	return nil
}

func (s *Syncer) readWebSocketLoop(ctx context.Context, conn *websocket.Conn) {
	defer s.handleWebSocketDisconnect(conn)
	ctx, cancelReader := context.WithCancel(ctx)

	eventCh := make(chan websocketEvent, webSocketApplyQueueSize)
	readErrCh := make(chan error, 1)
	var readerWG sync.WaitGroup
	readerWG.Add(1)
	go func() {
		defer readerWG.Done()
		for {
			var event websocketEvent
			if err := wsjson.Read(ctx, conn, &event); err != nil {
				select {
				case readErrCh <- err:
				case <-ctx.Done():
				}
				return
			}
			select {
			case eventCh <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	defer func() {
		// The apply loop can stop before the transport read does (for example,
		// after a persistence failure). Cancel first, then join, so the nested
		// reader cannot survive the lifecycle owner or deadlock its return path.
		cancelReader()
		readerWG.Wait()
	}()

	var checkpointTimer *time.Timer
	var checkpointC <-chan time.Time
	pendingCheckpoint := 0
	stopCheckpointTimer := func() {
		if checkpointTimer != nil && !checkpointTimer.Stop() {
			select {
			case <-checkpointTimer.C:
			default:
			}
		}
		checkpointC = nil
	}
	armCheckpointTimer := func() {
		stopCheckpointTimer()
		if checkpointTimer == nil {
			checkpointTimer = time.NewTimer(webSocketCheckpointQuietTime)
		} else {
			checkpointTimer.Reset(webSocketCheckpointQuietTime)
		}
		checkpointC = checkpointTimer.C
	}
	flushCheckpoint := func() error {
		if pendingCheckpoint == 0 {
			return nil
		}
		stopCheckpointTimer()
		s.mu.Lock()
		err := s.savePrivateState()
		s.mu.Unlock()
		if err == nil {
			pendingCheckpoint = 0
		}
		return err
	}
	defer stopCheckpointTimer()

	for {
		select {
		case <-ctx.Done():
			if err := flushCheckpoint(); err != nil {
				s.logf("websocket checkpoint flush failed during shutdown: %v", err)
			}
			return
		case err := <-readErrCh:
			if flushErr := flushCheckpoint(); flushErr != nil {
				s.logf("websocket checkpoint flush failed after read stopped: %v", flushErr)
			}
			if websocket.CloseStatus(err) == websocket.StatusNormalClosure ||
				websocket.CloseStatus(err) == websocket.StatusGoingAway ||
				errors.Is(err, context.Canceled) {
				return
			}
			s.logf("websocket read failed; falling back to polling: %v", err)
			return
		case <-checkpointC:
			checkpointC = nil
			if err := flushCheckpoint(); err != nil {
				s.logf("websocket checkpoint flush failed; falling back to polling: %v", err)
				return
			}
		case event := <-eventCh:
			eventApplyStarted := time.Now()
			if err := s.applyWebSocketEventWithPersistence(ctx, event, false); err != nil {
				if flushErr := flushCheckpoint(); flushErr != nil {
					s.logf("websocket checkpoint flush failed after apply error: %v", flushErr)
				}
				s.logf("websocket event apply failed for %s: %v", strings.TrimSpace(event.Path), err)
				// Cursor safety requires a contiguous applied prefix. Stop at the
				// first failed event so reconnect catch-up starts from the last
				// durable cursor instead of silently advancing around a gap.
				return
			}
			s.traceLatency(
				"websocket_event_applied",
				eventApplyStarted,
				"event_id", strings.TrimSpace(event.EventID),
				"inline", event.InlineContent,
			)
			if websocketEventNeedsCheckpoint(event) {
				pendingCheckpoint++
				if pendingCheckpoint >= webSocketCheckpointBatchSize {
					if err := flushCheckpoint(); err != nil {
						s.logf("websocket checkpoint flush failed; falling back to polling: %v", err)
						return
					}
				} else {
					armCheckpointTimer()
				}
			}
		}
	}
}

func (s *Syncer) checkpointWebSocketEvent(event websocketEvent, eventAt string) error {
	return s.checkpointWebSocketEventWithPersistence(event, eventAt, true)
}

func (s *Syncer) checkpointWebSocketEventWithPersistence(event websocketEvent, eventAt string, persist bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markWebSocketEventAppliedLocked(event, eventAt)
	return s.persistWebSocketStateLocked(persist)
}

func websocketEventNeedsCheckpoint(event websocketEvent) bool {
	eventType := strings.TrimSpace(event.Type)
	return eventType != "" && eventType != "pong"
}

func (s *Syncer) persistWebSocketStateLocked(persist bool) error {
	if !persist {
		return nil
	}
	return s.savePrivateState()
}

func (s *Syncer) markWebSocketEventAppliedLocked(event websocketEvent, eventAt string) {
	s.state.LastEventAt = eventAt
	s.listenerHeartbeatAt = time.Now().UTC()
	if eventID := strings.TrimSpace(event.EventID); eventID != "" {
		s.state.EventsCursor = advanceEventCursor(s.state.EventsCursor, eventID)
	}
	s.markSyncSuccess()
}

func (s *Syncer) applyWebSocketEvent(ctx context.Context, event websocketEvent) error {
	return s.applyWebSocketEventWithPersistence(ctx, event, true)
}

func localMutationPending(tracked trackedFile, ok bool) bool {
	return ok && (tracked.Dirty || tracked.DeletePending)
}

func localMutationPendingError(remotePath string) error {
	return fmt.Errorf("same-path local mutation still pending for %s", remotePath)
}

func (s *Syncer) waitForLocalMutationToSettle(ctx context.Context, remotePath string) error {
	deadline := time.NewTimer(webSocketLocalMutationWait)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()

	for {
		s.mu.Lock()
		tracked, ok := s.state.Files[remotePath]
		pending := localMutationPending(tracked, ok)
		s.mu.Unlock()
		if !pending {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return localMutationPendingError(remotePath)
		case <-ticker.C:
		}
	}
}

func (s *Syncer) applyWebSocketEventWithPersistence(ctx context.Context, event websocketEvent, persist bool) error {
	eventAt := strings.TrimSpace(event.Timestamp)
	if eventAt == "" {
		eventAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	switch eventType := strings.TrimSpace(event.Type); eventType {
	case "", "pong":
		return nil
	case "sync.reconcile":
		// The server intentionally omits paths from this control event. It
		// requests a full authoritative pull without disclosing or guessing
		// which hidden file changed.
		s.mu.Lock()
		s.forceFullReconcile = true
		s.markWebSocketEventAppliedLocked(event, eventAt)
		err := s.persistWebSocketStateLocked(persist)
		s.mu.Unlock()
		return err
	case "file.created", "file.updated":
		remotePath := normalizeRemotePath(event.Path)
		if remotePath == "/" || !isUnderRemoteRoot(s.remoteRoot, remotePath) {
			return s.checkpointWebSocketEventWithPersistence(event, eventAt, persist)
		}
		// The writeback path releases s.mu around cloud I/O. Preserve ordered
		// event semantics by waiting without the lock until the same path's local
		// mutation either commits or completes conflict recovery. On timeout the
		// read loop reconnects from the previous cursor, replaying this event.
		if err := s.waitForLocalMutationToSettle(ctx, remotePath); err != nil {
			return err
		}
		if event.InlineContent {
			file := RemoteFile{
				Path:        remotePath,
				Revision:    strings.TrimSpace(event.Revision),
				ContentType: strings.TrimSpace(event.ContentType),
				Content:     event.Content,
				Encoding:    strings.TrimSpace(event.Encoding),
				ContentHash: strings.TrimSpace(event.ContentHash),
			}
			if event.TypeMetadata != nil {
				file.Type = normalizeRemoteType(event.TypeMetadata.Type)
				file.Target = event.TypeMetadata.Target
				file.Mode = event.TypeMetadata.Mode
			}
			content, err := decodeRemoteFileContent(file)
			if err != nil {
				return fmt.Errorf("decode inline websocket content for %s: %w", remotePath, err)
			}
			if file.ContentHash != "" && hashBytes(content) != file.ContentHash {
				return fmt.Errorf("inline websocket content hash mismatch for %s", remotePath)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if tracked, ok := s.state.Files[remotePath]; localMutationPending(tracked, ok) {
				return localMutationPendingError(remotePath)
			}
			if err := s.applyRemoteFile(remotePath, file, nil); err != nil {
				return err
			}
			s.markWebSocketEventAppliedLocked(event, eventAt)
			return s.persistWebSocketStateLocked(persist)
		}
		// ReadFile intentionally runs without mu so local writeback is not
		// blocked by remote I/O. Remember the path state before that read: a
		// watcher callback can otherwise push a local edit while ReadFile is in
		// flight, and the stale response would then use the post-write hash as
		// its divergence base and overwrite the newer working copy.
		s.mu.Lock()
		observedTracked, observedTrackedExists := s.state.Files[remotePath]
		s.mu.Unlock()
		file, err := s.client.ReadFile(ctx, s.workspace, remotePath)
		if err != nil {
			var httpErr *HTTPError
			if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
				s.mu.Lock()
				defer s.mu.Unlock()
				currentTracked, currentTrackedExists := s.state.Files[remotePath]
				if localMutationPending(currentTracked, currentTrackedExists) {
					return localMutationPendingError(remotePath)
				}
				if currentTrackedExists != observedTrackedExists ||
					(currentTrackedExists && currentTracked != observedTracked) {
					s.logf("discarding stale websocket absence for %s after tracked state advanced", remotePath)
					s.markWebSocketEventAppliedLocked(event, eventAt)
					return s.persistWebSocketStateLocked(persist)
				}
				// The event feed is an ordered mutation log, while ReadFile returns
				// authoritative current state. If a historical create/update is
				// absent now, a later delete already superseded it. Treat current
				// absence as the materialized state and advance the cursor; retrying
				// this same historical event forever prevents every later stable
				// file from reaching the mount.
				if deleteErr := s.applyRemoteDelete(remotePath, nil); deleteErr != nil {
					return deleteErr
				}
				s.logf("websocket event for %s was superseded by current remote absence; advancing cursor", remotePath)
				s.markWebSocketEventAppliedLocked(event, eventAt)
				return s.persistWebSocketStateLocked(persist)
			}
			if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusForbidden {
				s.logf("skipping denied file: %s", remotePath)
				s.mu.Lock()
				defer s.mu.Unlock()
				if tracked, ok := s.state.Files[remotePath]; localMutationPending(tracked, ok) {
					return localMutationPendingError(remotePath)
				}
				if markErr := s.markReadDenied(remotePath); markErr != nil {
					return markErr
				}
				s.markWebSocketEventAppliedLocked(event, eventAt)
				return s.persistWebSocketStateLocked(persist)
			}
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		currentTracked, currentTrackedExists := s.state.Files[remotePath]
		if localMutationPending(currentTracked, currentTrackedExists) {
			return localMutationPendingError(remotePath)
		}
		if currentTrackedExists != observedTrackedExists ||
			(currentTrackedExists && currentTracked != observedTracked) {
			s.logf("discarding stale websocket read for %s after tracked state advanced", remotePath)
			s.markWebSocketEventAppliedLocked(event, eventAt)
			return s.persistWebSocketStateLocked(persist)
		}
		if err := s.applyRemoteFile(remotePath, file, nil); err != nil {
			return err
		}
		s.markWebSocketEventAppliedLocked(event, eventAt)
		return s.persistWebSocketStateLocked(persist)
	case "file.deleted":
		remotePath := normalizeRemotePath(event.Path)
		if remotePath == "/" || !isUnderRemoteRoot(s.remoteRoot, remotePath) {
			return s.checkpointWebSocketEventWithPersistence(event, eventAt, persist)
		}
		if err := s.waitForLocalMutationToSettle(ctx, remotePath); err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if tracked, ok := s.state.Files[remotePath]; localMutationPending(tracked, ok) {
			return localMutationPendingError(remotePath)
		}
		if err := s.applyRemoteDelete(remotePath, nil); err != nil {
			return err
		}
		s.markWebSocketEventAppliedLocked(event, eventAt)
		return s.persistWebSocketStateLocked(persist)
	case "directory.created":
		remotePath := normalizeRemotePath(event.Path)
		if remotePath == "/" || !isUnderRemoteRoot(s.remoteRoot, remotePath) {
			return s.checkpointWebSocketEventWithPersistence(event, eventAt, persist)
		}
		provider, _, ok := providerLayoutParts(s.remoteRoot, remotePath)
		if !ok {
			return s.checkpointWebSocketEventWithPersistence(event, eventAt, persist)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.ensureProviderLayout(provider); err != nil {
			return err
		}
		s.markWebSocketEventAppliedLocked(event, eventAt)
		return s.persistWebSocketStateLocked(persist)
	default:
		return s.checkpointWebSocketEventWithPersistence(event, eventAt, persist)
	}
}

func (s *Syncer) handleWebSocketDisconnect(conn *websocket.Conn) {
	_ = conn.Close(websocket.StatusNormalClosure, "")

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.wsConn != conn {
		return
	}
	if s.wsCancel != nil {
		s.wsCancel()
		s.wsCancel = nil
	}
	s.wsConn = nil
	s.scheduleWebSocketReconnectLocked(0)
}

func (s *Syncer) ResetWebSocket() {
	s.mu.Lock()
	conn := s.wsConn
	cancel := s.wsCancel
	s.wsConn = nil
	s.wsCancel = nil
	s.wsNextAttempt = time.Time{}
	s.wsReconnectFailures = 0
	s.wsConnecting = false
	s.wsLastPingAt = time.Time{}
	s.wsGeneration++
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if conn != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}
}

func (s *Syncer) MaintainWebSocket(ctx context.Context) error {
	s.mu.Lock()
	conn := s.wsConn
	if conn != nil && time.Since(s.wsLastPingAt) >= defaultWebSocketPingEvery {
		s.wsLastPingAt = time.Now().UTC()
		s.mu.Unlock()
		if err := conn.Ping(ctx); err != nil {
			s.ResetWebSocket()
			return fmt.Errorf("websocket heartbeat failed: %w", err)
		}
		s.mu.Lock()
		if s.wsConn == conn {
			s.listenerHeartbeatAt = time.Now().UTC()
		}
		s.mu.Unlock()
		return nil
	}
	needsWS := s.websocketConnectDueLocked(time.Now())
	s.mu.Unlock()
	if !needsWS {
		return nil
	}
	if err := s.connectWebSocket(ctx); err != nil {
		return err
	}
	return nil
}

// WebSocketConnected reports whether the real-time listener is currently
// available. Mount loops use this to fall back to polling only when the stream
// is absent, rather than pausing live event application for periodic O(tree)
// safety scans. MaintainWebSocket actively probes established connections.
func (s *Syncer) WebSocketConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wsConn != nil
}

// RefreshRealtimeState updates durable and operator-visible state without an
// O(tree) local scan. It is the healthy WebSocket/watcher mount heartbeat;
// unhealthy real-time transports still take the ordinary polling reconcile.
//
// Deprecated: mount loops should use RefreshRealtimeStateWithContext so
// provider receipt polling remains bounded by their normal cycle timeout.
func (s *Syncer) RefreshRealtimeState() error {
	return s.RefreshRealtimeStateWithContext(context.Background())
}

// RefreshRealtimeStateWithContext performs the lightweight real-time
// heartbeat and settles any due durable writeback receipts. Healthy
// WebSocket/watcher mounts skip the O(tree) reconciliation path, but accepted
// provider operations must still be polled until they reach terminal state.
func (s *Syncer) RefreshRealtimeStateWithContext(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadState(); err != nil {
		return err
	}
	s.listenerHeartbeatAt = time.Now().UTC()
	if !s.pullOnly {
		if err := s.flushDueOutboxRecords(ctx, nil); err != nil {
			s.markSyncError(err)
			_ = s.saveStateWithoutLocalScan()
			return err
		}
	}
	if !s.writeOnly && s.forceFullReconcile {
		// A pathless sync.reconcile websocket event cannot identify the
		// hidden path that changed. Healthy realtime mounts still need to
		// consume the durable request here; otherwise the normal heartbeat
		// would keep skipping O(tree) reconciliation until the websocket
		// failed or an operator manually pulled. pullRemote clears the flag
		// only after the authoritative pull completes successfully.
		if err := s.pullRemote(ctx, nil); err != nil {
			s.markSyncError(err)
			_ = s.saveStateWithoutLocalScan()
			return err
		}
	}
	s.markSyncSuccess()
	return s.saveStateWithoutLocalScan()
}

func (s *Syncer) websocketConnectDueLocked(now time.Time) bool {
	if !s.websocket || s.wsConn != nil || s.wsConnecting {
		return false
	}
	return s.wsNextAttempt.IsZero() || !now.Before(s.wsNextAttempt)
}

func (s *Syncer) scheduleWebSocketReconnectLocked(retryAfter time.Duration) {
	if s.wsConn != nil {
		return
	}
	s.wsReconnectFailures++
	delay := retryAfter
	if delay <= 0 {
		delay = websocketReconnectDelay(s.wsReconnectFailures)
	}
	s.wsNextAttempt = time.Now().Add(delay)
}

func (s *Syncer) finishWebSocketConnectFailure(
	generation int64,
	retryAfter time.Duration,
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wsGeneration != generation {
		return
	}
	s.wsConnecting = false
	s.scheduleWebSocketReconnectLocked(retryAfter)
}

func websocketReconnectDelay(failures int) time.Duration {
	if failures <= 0 {
		failures = 1
	}
	delay := defaultWebSocketReconnectBase
	for i := 1; i < failures; i++ {
		delay *= 2
		if delay >= defaultWebSocketReconnectMax {
			delay = defaultWebSocketReconnectMax
			break
		}
	}
	return jitter.UpTo(delay)
}

// listenerHealthLocked returns listener state independently of LastEventAt.
// Callers that publish public state already hold s.mu, so this intentionally
// does not take the lock itself.
func (s *Syncer) listenerHealthLocked() eventListenerHealth {
	health := eventListenerHealth{
		HeartbeatAt:     formatListenerTime(s.listenerHeartbeatAt),
		LastConnectedAt: formatListenerTime(s.wsLastConnectedAt),
		LastAttemptAt:   formatListenerTime(s.wsLastAttemptAt),
		NextAttemptAt:   formatListenerTime(s.wsNextAttempt),
	}
	if s.writeOnly {
		health.Mode = "disabled"
		health.Status = "disabled"
		return health
	}
	if !s.websocket {
		health.Mode = "poll"
		health.Status = "polling"
		return health
	}
	health.Mode = "websocket"
	switch {
	case s.wsConn != nil:
		health.Status = "listening"
	case s.wsConnecting:
		health.Status = "connecting"
	default:
		health.Status = "reconnecting"
	}
	return health
}

func formatListenerTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func (s *Syncer) HTTPClient() (*HTTPClient, bool) {
	client, ok := s.client.(*HTTPClient)
	return client, ok
}

// bootstrapProgress carries the watchdog "touch" mechanism back to the
// heavy full-pull loops so they can signal liveness. The internal
// idle-cancel tracking (last) is a no-op in hard-cap mode, but the state
// file mtime refresh below still applies there too.
//
// touch() also refreshes the on-disk state file's mtime via a cheap
// os.Chtimes — deliberately NOT a full saveState()/savePublicState() —
// every time it fires. An external supervisor that starts/monitors this
// process (e.g. a sandbox orchestrator's shell-level idle watchdog)
// frequently has no way to observe this process's internal touch() calls;
// the state file's mtime is the only liveness signal it can see. Without
// this, the file's mtime would only advance at persistTraversal()'s
// boundaries, which historically (before per-chunk checkpointing) meant
// once per FULLY COMPLETED page, so a single page with many/large files
// could leave the file's mtime frozen well past an external idle timeout
// while this process was making real per-file progress (touch() already
// fires per file read and per ListTree page) the whole time. Observed in
// production as a false-positive external cancellation ("relayfile initial
// sync made no progress for 60s; canceling") on a bounded-tree bootstrap
// reconcile that was never actually stalled — 873 entries / 758 files were
// seen across 4 ListTree pages in the ~56s before the external watchdog
// killed it, none of which registered as "progress" externally because no
// page had yet fully completed and reached persistTraversal()'s durable
// write. persistTraversal() now checkpoints the durable, cheap private
// state every bootstrapCheckpointFiles (32) files, which closed the
// original gap independently of touch(); touch()'s mtime refresh remains
// for the per-file/per-request granularity in between checkpoints.
type bootstrapProgress struct {
	last      *atomic.Int64
	stateFile string
}

func (p bootstrapProgress) touch() {
	if p.last != nil {
		p.last.Store(time.Now().UnixNano())
	}
	if p.stateFile != "" {
		now := time.Now()
		// Best-effort: bootstrapContext creates a valid private-state file
		// before starting a full pull, so production progress touches have a
		// watchdog-visible target from the first page onward. Keep this call
		// tolerant for zero-value/unit-test progress values and for a target
		// removed by an external process after bootstrap starts.
		_ = os.Chtimes(p.stateFile, now, now)
	}
}

// bootstrapContext returns a context for the heavy one-time bootstrap /
// periodic full-tree pull. It is derived from s.rootCtx (NOT the inbound
// per-cycle ctx) so a tiny RELAYFILE_MOUNT_TIMEOUT cannot starve a large
// initial mirror. Two modes:
//
//   - hard-cap (bootstrapTimeout > 0): WithTimeout(rootCtx, bootstrapTimeout).
//   - progress-extension (default, bootstrapTimeout <= 0): WithCancel +
//     a watchdog goroutine that cancels only if no progress touch() has
//     landed within bootstrapIdleTimeout.
//
// Callers MUST defer the returned CancelFunc on every exit path; doing so
// also tears the watchdog goroutine down (no leak).
func (s *Syncer) bootstrapContext(parent context.Context) (context.Context, context.CancelFunc, bootstrapProgress, error) {
	_ = parent // intentionally derive from rootCtx, not the per-cycle ctx
	if !s.state.BootstrapComplete && strings.TrimSpace(s.state.BootstrapStartedAt) == "" {
		s.state.BootstrapStartedAt = s.now().UTC().Format(time.RFC3339Nano)
	}
	if err := s.ensureBootstrapProgressStateFile(); err != nil {
		return nil, nil, bootstrapProgress{}, fmt.Errorf("initialize bootstrap progress state file: %w", err)
	}
	prog := bootstrapProgress{stateFile: s.stateFile}
	if s.bootstrapTimeout > 0 {
		ctx, cancel := context.WithTimeout(s.rootCtx, s.bootstrapTimeout)
		prog.touch()
		return ctx, cancel, prog, nil
	}
	ctx, cancel := context.WithCancel(s.rootCtx)
	prog.last = &atomic.Int64{}
	prog.touch()
	idle := s.bootstrapIdleTimeout
	if idle <= 0 {
		idle = defaultBootstrapIdleTimeout
	}
	// Poll at most every 10s, but for short idle windows poll
	// proportionally faster so cancellation lands promptly (and tests
	// stay fast). Never below 10ms.
	pollEvery := 10 * time.Second
	if third := idle / 3; third < pollEvery {
		pollEvery = third
	}
	if pollEvery < 10*time.Millisecond {
		pollEvery = 10 * time.Millisecond
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(pollEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				last := prog.last.Load()
				if last == 0 {
					continue
				}
				if time.Since(time.Unix(0, last)) > idle {
					s.logf("bootstrap watchdog: no progress for %s; cancelling full pull (will resume next cycle)", idle)
					cancel()
					return
				}
			}
		}
	}()
	wrapped := func() {
		close(done)
		cancel()
		<-stopped
	}
	return ctx, wrapped, prog, nil
}

// outboxContext returns a deadline for a durable writeback/outbox flush. Like
// bootstrapContext, it is derived from s.rootCtx (NOT the inbound per-cycle
// ctx) so the tiny per-cycle RELAYFILE_MOUNT_TIMEOUT that bounds a mirror cycle
// cannot starve an outbound write — a small Slack/Notion writeback must not
// share, and lose, the same 15s budget as a full-tree pull on a large
// workspace. rootCtx cancellation (process shutdown) still propagates.
//
// Callers MUST defer the returned CancelFunc.
func (s *Syncer) outboxContext(parent context.Context) (context.Context, context.CancelFunc) {
	root := s.rootCtx
	if root == nil {
		// Defensive: NewSyncer always sets rootCtx, but never derive from a nil
		// parent — fall back to the inbound ctx so behaviour degrades to the
		// pre-fix per-cycle deadline rather than panicking.
		root = parent
	}
	timeout := s.outboxFlushTimeout
	if timeout <= 0 {
		timeout = defaultOutboxFlushTimeout
	}
	return context.WithTimeout(root, timeout)
}

// retrySkippedMaterializations revisits remote paths that a prior traversal
// deliberately skipped after a path-local filesystem failure. The retry runs
// before the normal events fast-path, so a quiet workspace still repairs the
// mirror once the local obstruction disappears. Records survive cursor/page
// advancement and process restart until materialization succeeds or the
// remote file is authoritatively gone.
func (s *Syncer) retrySkippedMaterializations(ctx context.Context, conflicted map[string]struct{}) error {
	if len(s.state.SkippedMaterializations) == 0 {
		return nil
	}
	paths := make([]string, 0, len(s.state.SkippedMaterializations))
	for remotePath := range s.state.SkippedMaterializations {
		remotePath = normalizeRemotePath(remotePath)
		if remotePath == "/" || !isUnderRemoteRoot(s.remoteRoot, remotePath) {
			s.clearSkippedMaterialization(remotePath)
			continue
		}
		paths = append(paths, remotePath)
	}
	sort.Strings(paths)
	for _, remotePath := range paths {
		if conflicted != nil {
			if _, skip := conflicted[remotePath]; skip {
				continue
			}
		}
		var file RemoteFile
		var err error
		s.runReservedSyncIO(func() {
			file, err = s.client.ReadFile(ctx, s.workspace, remotePath)
		})
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			var httpErr *HTTPError
			if errors.As(err, &httpErr) {
				switch httpErr.StatusCode {
				case http.StatusNotFound:
					s.logf("clearing skipped local materialization for deleted remote file %s", remotePath)
					s.clearSkippedMaterialization(remotePath)
					continue
				case http.StatusForbidden:
					if markErr := s.markReadDenied(remotePath); markErr != nil {
						return markErr
					}
					s.clearSkippedMaterialization(remotePath)
					continue
				}
			}
			s.recordSkippedMaterialization(remotePath, "retry read", err)
			s.logf("warning: deferred retry read for skipped remote file %s failed: %v; keeping it queued", remotePath, err)
			continue
		}
		if err := s.applyRemoteFile(remotePath, file, conflicted); err != nil {
			return err
		}
		if _, pending := s.state.SkippedMaterializations[remotePath]; !pending {
			s.logf("recovered skipped local materialization for remote file %s", remotePath)
		}
	}
	return nil
}

func (s *Syncer) pullRemote(ctx context.Context, conflicted map[string]struct{}) error {
	if err := s.retrySkippedMaterializations(ctx, conflicted); err != nil {
		return err
	}
	if s.state.BootstrapComplete && s.state.EventsCursor != "" && !s.forceFullReconcile {
		// Skip-if-no-events short-circuit. Most reconcile cycles on a
		// quiet workspace have nothing to pull; turning that into a
		// single cheap ListEvents probe avoids the worst-case full-tree
		// fetch (sequential ReadFile per entry) that times out on
		// workspaces with hundreds of files. If the events feed reports
		// no new events since our last cursor, we can usually return
		// immediately. The low-frequency periodic full-pull cadence still
		// bypasses the short-circuit so records written without fs events
		// eventually self-heal.
		//
		// If the events feed itself is unavailable (404) we fall through
		// to the existing incremental/full-pull path, which will hit the
		// 404 again and degrade to the full-tree fetch. That preserves
		// pre-fix behaviour for backends without an events feed.
		// "Trust but verify": every Nth incremental cycle, force a full
		// tree pull regardless of cursor health. This self-heals any stale
		// state caused by cloud-side revision reuse — applyRemoteFile
		// re-hashes content and overwrites when the on-disk hash diverges
		// from what cloud now serves under the same revision identifier.
		// Tracks production failure mode where rev counter rolled back
		// mid-envelope, leaving the daemon and cloud both calling distinct
		// content "rev_96".
		forceFullPull := func(reason string) error {
			s.incrementalCycles = 0
			s.logf("%s", reason)
			// Periodic full pull is the same heavy op as bootstrap — give
			// it the rootCtx-derived bootstrap deadline, not the tiny
			// per-cycle one. The surrounding ListEvents probe above stays
			// on the inbound per-cycle ctx (no latency regression).
			// Bound the bootstrap context cancel to this one operation
			// with a closure so the watchdog is always torn down — even
			// if pullRemoteFull panics — without the defer accumulating
			// across loop iterations. Matches the deferred-cancel pattern
			// used on the post-fast-path full-pull sibling below.
			if err := func() error {
				bctx, bcancel, bprog, bootstrapErr := s.bootstrapContext(ctx)
				if bootstrapErr != nil {
					return bootstrapErr
				}
				defer bcancel()
				return s.pullRemoteFull(bctx, conflicted, bprog)
			}(); err != nil {
				return err
			}
			// Intentionally leave s.state.EventsCursor unchanged. A naive
			// resolveLatestEventCursor here introduces a race: any remote
			// change committed after pullRemoteFull listed/read the tree
			// but before the cursor resolution would be skipped forever
			// (advanced past). Replaying from the prior cursor is safe —
			// applyRemoteFile is idempotent and will no-op when on-disk
			// content already matches.
			s.state.IncrementalCheckpoint = nil
			s.state.IncrementalBacklogDraining = false
			s.clearAllIncrementalReadNotReady()
			return nil
		}
		feed, err := s.client.ListEvents(ctx, s.workspace, s.eventProvider, s.state.EventsCursor, 1)
		if err == nil && len(feed.Events) == 0 {
			s.state.IncrementalBacklogDraining = false
			if s.fullPullEvery > 0 {
				if s.incrementalCycles < s.fullPullEvery {
					s.incrementalCycles++
				}
				if s.incrementalCycles >= s.fullPullEvery && s.periodicFullPullDue() {
					return forceFullPull(fmt.Sprintf("forcing periodic full tree pull (every %d quiet/incremental cycles) as defense against cloud-side revision reuse and missing events", s.fullPullEvery))
				}
			}
			return nil
		}
		if s.fullPullEvery > 0 && s.incrementalCycles < s.fullPullEvery {
			s.incrementalCycles++
		}
		if s.fullPullEvery > 0 && s.incrementalCycles >= s.fullPullEvery && s.periodicFullPullDue() {
			return forceFullPull(fmt.Sprintf("forcing periodic full tree pull (every %d quiet/incremental cycles) as defense against cloud-side revision reuse and missing events", s.fullPullEvery))
		}

		nextCursor, err := s.pullRemoteIncremental(ctx, conflicted, s.state.EventsCursor)
		if err == nil {
			s.state.EventsCursor = advanceEventCursor(s.state.EventsCursor, nextCursor)
			if s.forceFullReconcile {
				// A pathless reconciliation control event is intentionally
				// handled without naming any hidden path. Run the authoritative
				// pull in this same cycle so a revoked/deleted local copy is not
				// left until the periodic audit.
				return s.pullRemote(ctx, conflicted)
			}
			return nil
		}
		if strings.TrimSpace(nextCursor) != "" && nextCursor != s.state.EventsCursor {
			s.state.EventsCursor = advanceEventCursor(s.state.EventsCursor, nextCursor)
		}
		var notReadyErr *IncrementalReadNotReadyError
		if errors.As(err, &notReadyErr) {
			return err
		}
		var httpErr *HTTPError
		cursorExpired := isCursorExpired(err)
		if !errors.As(err, &httpErr) ||
			(httpErr.StatusCode != http.StatusNotFound && !cursorExpired) {
			return err
		}
		if cursorExpired {
			s.logf("events cursor expired; clearing watermark and performing full resync")
			// A cursor gap means the event stream can no longer prove that the
			// existing materialized tree is complete. Prevent the restart fast
			// path from merely seeding a fresh tip over that gap; the flag is
			// cleared by markBootstrapComplete after one authoritative pull.
			s.forceFullReconcile = true
		} else {
			s.logf("events feed unavailable; falling back to full pull")
		}
		s.state.EventsCursor = ""
		s.state.IncrementalCheckpoint = nil
		s.state.IncrementalBacklogDraining = false
		s.clearAllIncrementalReadNotReady()
	}

	// Restart fast-path. When EventsCursor is empty but the state file
	// already records tracked files AND a prior LastEventAt — meaning a
	// previous daemon successfully observed events from this workspace
	// — this is a daemon restart against a workspace we have synced
	// before. The full-tree fetch (export or per-file ReadFile loop) on
	// workspaces with hundreds of files routinely exceeds the per-cycle
	// deadline (RELAYFILE_MOUNT_TIMEOUT, default 15s), trapping the
	// daemon in a permanent stall:
	//
	//   mount sync cycle failed: context deadline exceeded
	//   mount stalled: no successful reconcile for 10m
	//
	// Skip the bootstrap full pull: seed the events cursor against the
	// current tip and trust the existing on-disk state. Any drift between
	// local and remote will be caught either by the next incremental
	// cycle (if events fired during downtime) or by the periodic full
	// pull cadence (every fullPullEvery cycles). If resolving the cursor
	// fails — including on backends without an events feed — fall
	// through to the full pull as before so this is purely additive on
	// supported backends.
	//
	// Correctness gate: the restart fast-path may ONLY skip the bootstrap
	// full pull when the workspace has been *completely* mirrored at least
	// once (BootstrapComplete). The previous LastEventAt heuristic let a
	// partially-populated state file (e.g. a clobber remnant, or a state
	// written by an interrupted prior bootstrap) short-circuit the full
	// pull forever, leaving the mirror permanently incomplete
	// (rw_517d60b6). BootstrapComplete is set only by a full-tree/export
	// pull that mirrored the whole remote, so it is the authoritative
	// signal. The escape hatch / clobber-remnant auto-recovery falls out
	// for free: a non-empty Files map with BootstrapComplete=false (or an
	// explicit --full-reconcile) forces the full pull below.
	if len(s.state.Files) > 0 && !s.state.BootstrapComplete {
		if strings.TrimSpace(s.state.BootstrapCursor) != "" {
			s.logf("detected non-empty state without completed bootstrap; will resume from persisted cursor (%d files already synced)", s.state.BootstrapFilesSynced)
		} else {
			s.logf("detected non-empty state without completed bootstrap; forcing full reconcile (%d tracked files)", len(s.state.Files))
		}
	}
	if s.state.BootstrapComplete && !s.forceFullReconcile && len(s.state.Files) > 0 {
		var cursor string
		var err error
		s.runReservedSyncIO(func() {
			cursor, err = s.resolveLatestEventCursor(ctx)
		})
		if err == nil && strings.TrimSpace(cursor) != "" {
			// Only short-circuit when the events feed yielded a real
			// tip. An empty cursor means the feed has no usable
			// watermark (no events, or an always-empty/unusable feed):
			// seeding "" and returning would skip the full pull AND
			// never re-arm the periodic full-pull cadence (which keys
			// off a non-empty EventsCursor), so new remote files would
			// never land. Fall through to the full pull instead — it is
			// idempotent and self-heals. This restores the safety the
			// old LastEventAt gate provided without reintroducing the
			// rw_517d60b6 partial-mirror hazard (still gated on
			// BootstrapComplete).
			s.state.EventsCursor = advanceEventCursor(s.state.EventsCursor, cursor)
			s.state.IncrementalCheckpoint = nil
			s.state.IncrementalBacklogDraining = false
			s.logf("restart fast-path: seeded events cursor %q from %d tracked files; skipping bootstrap full pull", cursor, len(s.state.Files))
			return nil
		}
		if err == nil {
			s.logf("restart fast-path: events feed returned no usable cursor; falling through to full pull")
		}
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			// No events feed on this backend — fall through to the
			// full-pull bootstrap path. (Pre-fix behaviour.)
		} else if isCursorResolutionRetryable(err) {
			// A completed prior bootstrap with tracked files is reusable
			// state. Under load, falling through from a transient cursor
			// timeout to a full export recreates the production stall loop:
			// full export exceeds the bootstrap watchdog, the cursor stays
			// empty, and the next reuse repeats the same expensive path.
			// Surface the cycle failure instead; the daemon will retry the
			// cheap cursor path next reconcile without destroying progress.
			return err
		} else {
			s.logf("restart fast-path: cursor resolution failed (%v); falling through to full pull", err)
		}
	}

	// Bootstrap / full-pull path. Derive the deadline from rootCtx (NOT
	// the inbound per-cycle ctx) so a large initial mirror is not starved
	// by a tiny RELAYFILE_MOUNT_TIMEOUT. resolveLatestEventCursor already
	// owns its own short rootCtx-derived deadline (Step 3) so it is also
	// safe under a tiny inbound ctx.
	bctx, bcancel, bprog, bootstrapErr := s.bootstrapContext(ctx)
	if bootstrapErr != nil {
		return bootstrapErr
	}
	defer bcancel()
	if err := s.pullRemoteFull(bctx, conflicted, bprog); err != nil {
		return err
	}
	// A budgeted tree pull returns successfully after persisting a resume
	// checkpoint. Do not seed an events fast-path until every bootstrap page has
	// materialized, or the next cycle can skip the saved tree cursor forever.
	if !s.state.BootstrapComplete {
		return nil
	}
	s.state.IncrementalCheckpoint = nil
	s.state.IncrementalBacklogDraining = false
	s.clearAllIncrementalReadNotReady()
	if s.wsConn != nil {
		return nil
	}
	if strings.TrimSpace(s.state.EventsCursor) != "" {
		return nil
	}
	var cursor string
	var err error
	s.runReservedSyncIO(func() {
		cursor, err = s.resolveLatestEventCursor(bctx)
	})
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			return nil
		}
		return err
	}
	s.state.EventsCursor = advanceEventCursor(s.state.EventsCursor, cursor)
	return nil
}

func (s *Syncer) periodicFullPullDue() bool {
	if s.fullPullMinInterval <= 0 {
		return true
	}
	raw := strings.TrimSpace(s.state.LastFullPullAt)
	if raw == "" {
		return true
	}
	last, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		now := s.now().UTC()
		s.state.LastFullPullAt = now.Format(time.RFC3339Nano)
		s.logf("invalid lastFullPullAt %q; resetting the periodic full-pull guard baseline", raw)
		return false
	}
	now := s.now()
	if last.After(now) {
		return true
	}
	return !now.Before(last.Add(s.fullPullMinInterval))
}

func (s *Syncer) pullRemoteFull(ctx context.Context, conflicted map[string]struct{}, prog bootstrapProgress) (returnErr error) {
	s.fullPullAuthoritative = false
	defer func() {
		if returnErr == nil && s.fullPullAuthoritative {
			s.state.LastFullPullAt = s.now().UTC().Format(time.RFC3339Nano)
		}
	}()
	// syncActive means this full pull was entered through SyncOnce/Reconcile,
	// where the caller holds mu. Low-level tests also call pullRemoteFull
	// directly without that reservation; keep those calls on the historical
	// non-yielding path so we never unlock a mutex they do not own.
	prioritizeUpPath := s.syncActive
	if prioritizeUpPath {
		s.fullPullActive = true
		s.fullPullUpPaths = make(map[string]struct{})
		defer func() {
			s.fullPullActive = false
			s.fullPullUpPaths = nil
		}()
	}
	var seedErr error
	seedTimedOut := false
	if client, ok := s.client.(githubWorkingTreeTarClient); ok {
		seedCtx := ctx
		var cancelSeed context.CancelFunc
		if s.githubTarSeedTimeout > 0 {
			seedCtx, cancelSeed = context.WithTimeout(ctx, s.githubTarSeedTimeout)
		}
		used, err := s.pullRemoteFullGithubTarSeed(seedCtx, client, conflicted, prog)
		seedTimedOut = err != nil && ctx.Err() == nil && seedCtx.Err() != nil
		if cancelSeed != nil {
			cancelSeed()
		}
		if seedTimedOut {
			s.logf("github tar seed did not complete within %s; falling back to resumable tree pull", s.githubTarSeedTimeout)
		}
		if used {
			if err == nil {
				return nil
			}
			s.logf("github tar seed failed; falling back to resumable tree pull: %v", err)
			seedErr = err
		} else {
			seedErr = err
		}
	}
	if seedTimedOut {
		s.logf("skipping atomic export after github tar seed deadline; using bounded resumable tree pull")
	} else if !s.state.BootstrapComplete {
		s.logf("skipping atomic export for initial bootstrap; using bounded resumable tree pull")
	} else if client, ok := s.client.(exportSnapshotClient); ok {
		used, err := s.pullRemoteFullExport(ctx, client, conflicted, prog)
		if used {
			return err
		}
	}
	err := s.pullRemoteFullTree(ctx, conflicted, prog)
	if err != nil && seedErr != nil {
		// Preserve the diagnostic without making an optional seed timeout turn
		// the tree's failure into a resumable deadline yield in the --once runner.
		return fmt.Errorf("%w; github tar seed unavailable: %v", err, seedErr)
	}
	return err
}

type githubCloneManifest struct {
	HeadSHA       string
	DefaultBranch string
	EventsCursor  string
	EventID       string
	SourceProfile string
	FilesExpected *int
	Path          string
	Revision      string
}

func (s *Syncer) pullRemoteFullGithubTarSeed(ctx context.Context, client githubWorkingTreeTarClient, conflicted map[string]struct{}, prog bootstrapProgress) (bool, error) {
	if s.githubWorkingTree == nil || s.lazyRepos {
		return false, nil
	}
	var manifest githubCloneManifest
	var err error
	s.runFullPullIO(func() {
		err = fullPullReadGate.do(ctx, func() error {
			var readErr error
			manifest, readErr = s.readGithubCloneManifest(ctx)
			return readErr
		})
	})
	if err != nil {
		if exportSnapshotUnsupported(err) {
			return false, err
		}
		s.logf("github tar seed unavailable: read clone manifest failed: %v", err)
		return false, err
	}
	headSHA := strings.TrimSpace(manifest.HeadSHA)
	if headSHA == "" {
		return false, nil
	}
	s.githubWorkingTree.HeadSHA = headSHA
	s.state.GithubWorkingTreeHeadSHA = headSHA
	s.state.GithubWorkingTreeSourceProfile = strings.TrimSpace(manifest.SourceProfile)
	if strings.EqualFold(strings.TrimSpace(manifest.SourceProfile), "complete-v1") {
		if manifest.FilesExpected == nil || *manifest.FilesExpected < 0 {
			return true, fmt.Errorf("complete-v1 clone manifest must declare a non-negative filesExpected count")
		}
		expected := *manifest.FilesExpected
		s.state.GithubWorkingTreeFilesExpected = &expected
	} else {
		s.state.GithubWorkingTreeFilesExpected = nil
	}

	cursor := strings.TrimSpace(manifest.EventsCursor)
	if cursor == "" {
		cursor = strings.TrimSpace(manifest.EventID)
	}
	if cursor == "" {
		s.runFullPullIO(func() {
			cursor, err = s.resolveGithubCloneManifestCursor(ctx, manifest)
		})
		if err != nil {
			s.logf("github tar seed unavailable: resolve clone manifest cursor failed: %v", err)
			return false, err
		}
	}
	if cursor == "" {
		s.logf("github tar seed unavailable: clone manifest has no event cursor")
		return false, fmt.Errorf("clone manifest has no event cursor")
	}

	var tree map[string]githubTreeFile
	var maxObservedRevision string
	var aclMarkers []string
	s.runFullPullIO(func() {
		tree, maxObservedRevision, aclMarkers, err = s.githubWorkingTreeSnapshot(ctx, prog, strings.EqualFold(strings.TrimSpace(manifest.SourceProfile), "complete-v1"))
	})
	if err != nil {
		s.logf("github tar seed unavailable: tree verification snapshot failed: %v", err)
		return false, err
	}
	if manifest.FilesExpected != nil && len(tree) != *manifest.FilesExpected {
		countErr := fmt.Errorf("github tar seed verification failed: tree listed %d entries, clone manifest expected %d", len(tree), *manifest.FilesExpected)
		if len(tree) > *manifest.FilesExpected {
			return true, countErr
		}
		// An undercount is only legitimate when workspace ACL markers can hide
		// part of the caller's view — the tar↔tree checks below still verify
		// every visible entry against the downloaded archive.
		aclMayFilter, aclErr := s.workspaceAclMayFilterView(ctx, s.githubWorkingTree.ContentsRoot, aclMarkers)
		if aclErr != nil {
			return true, fmt.Errorf("%w; acl marker probe failed: %v", countErr, aclErr)
		}
		if !aclMayFilter {
			return true, countErr
		}
		s.logf("github tar seed: tree listed %d of %d manifest entries; workspace ACL markers filter this caller's view — continuing with strict tar verification", len(tree), *manifest.FilesExpected)
	}

	// The tar stream is the largest full-pull read: hold one process-wide slot
	// from the export request until its body is closed, not just until the
	// response headers arrive. Wait for the slot inside runFullPullIO so the
	// Syncer mutex is free while sibling scopes own every slot.
	var tarBody GithubWorkingTreeTar
	var releaseTarSlot func()
	var slotErr error
	s.runFullPullIO(func() {
		releaseTarSlot, slotErr = fullPullReadGate.acquire(ctx)
		if slotErr != nil {
			return
		}
		tarBody, err = client.ExportGithubWorkingTreeTar(ctx, s.workspace, GithubWorkingTreeSeedRequest{
			Owner:         s.githubWorkingTree.Owner,
			Repo:          s.githubWorkingTree.Repo,
			PathPrefix:    s.githubWorkingTree.ContentsRoot,
			HeadSHA:       headSHA,
			SourceProfile: manifest.SourceProfile,
			// Raw tar, not gzip: the flag only affects server-generated
			// tars — the retained source archive is served from R2 either
			// way. A gzipped generated tar is held to the server's 128 MiB
			// buffered ceiling, so any repo past that size 413s on the
			// merged/base-snapshot paths (including the ACL deny
			// fall-through) and drops to per-file pulls. Raw tar gets the
			// multi-GiB streaming ceiling and skips the CompressionStream
			// CPU the ceiling exists to protect.
			Gzip:          false,
			SourceArchive: true,
		})
	})
	if slotErr != nil {
		return true, slotErr
	}
	defer releaseTarSlot()
	if err != nil {
		if exportSnapshotUnsupported(err) {
			return false, nil
		}
		s.recordCloudFailure(err)
		return true, err
	}
	defer func() {
		s.runFullPullIO(func() { _ = tarBody.Body.Close() })
	}()
	s.recordCloudSuccess()

	remotePaths, err := s.applyGithubWorkingTreeTarSeedStrict(ctx, tarBody, tree, conflicted, prog, strings.EqualFold(strings.TrimSpace(manifest.SourceProfile), "complete-v1"))
	if err != nil {
		return true, err
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if len(remotePaths) != len(tree) {
		return true, fmt.Errorf("github tar seed verification failed: tar contained %d verified files, tree expected %d", len(remotePaths), len(tree))
	}
	if s.snapshotDeleteUnsafe(len(remotePaths)) {
		s.logf("skipping snapshot delete pass (github tar seed): fresh remote tree has %d files but %d are tracked locally (suspected partial/empty cloud listing); preserving local state", len(remotePaths), len(s.state.Files))
		s.markBootstrapComplete()
		s.state.EventsCursor = advanceEventCursor(s.state.EventsCursor, cursor)
		return true, nil
	}
	if err := s.applyRemoteSnapshotDeletesRev(remotePaths, conflicted, maxObservedRevision); err != nil {
		return true, err
	}
	s.fullPullAuthoritative = true
	s.markBootstrapComplete()
	s.state.EventsCursor = advanceEventCursor(s.state.EventsCursor, cursor)
	s.state.IncrementalCheckpoint = nil
	s.state.IncrementalBacklogDraining = false
	s.logf("github tar seed complete for %s/%s at %s: %d files, events cursor %q", s.githubWorkingTree.Owner, s.githubWorkingTree.Repo, headSHA, len(remotePaths), cursor)
	return true, nil
}

func (s *Syncer) pullRemoteFullExport(ctx context.Context, client exportSnapshotClient, conflicted map[string]struct{}, prog bootstrapProgress) (bool, error) {
	// Bound the atomic export with its OWN deadline, strictly under the
	// no-progress bootstrap watchdog. ExportFiles is a single HTTP call that
	// reports NO incremental progress until the whole body returns, so on a
	// large/slow/429-throttled workspace it can consume the entire watchdog
	// window and be cancelled with zero files applied — and, being a one-shot
	// mirror with no resume cursor, every retry restarts from scratch and is
	// cancelled again (the #1499/#1516 "non-empty without completed bootstrap
	// -> forcing full reconcile" loop). The sub-deadline makes a doomed export
	// fail EARLY, while the parent bootstrap ctx is still alive, so we can fall
	// through to the resumable, per-page pullRemoteFullTree.
	exportCtx := ctx
	if s.exportTimeout > 0 {
		var cancel context.CancelFunc
		exportCtx, cancel = context.WithTimeout(ctx, s.exportTimeout)
		defer cancel()
	}
	var files []RemoteFile
	var err error
	s.runFullPullIO(func() {
		err = fullPullReadGate.do(exportCtx, func() error {
			var exportErr error
			files, exportErr = client.ExportFiles(exportCtx, s.workspace, s.remoteRoot)
			return exportErr
		})
	})
	if err != nil {
		if exportSnapshotUnsupported(err) {
			return false, nil
		}
		// The export's own sub-deadline elapsed (or it was otherwise
		// cancelled) while the PARENT bootstrap ctx is still alive: the atomic
		// export is too slow/contended for this workspace. Yield to the
		// resumable tree pull rather than retrying a doomed full export. If the
		// parent ctx itself is done (the outer watchdog fired), propagate — the
		// next cycle's shorter export sub-deadline fires before the watchdog
		// and converges via the tree path.
		if ctx.Err() == nil && exportCtx.Err() != nil {
			s.logf("export snapshot did not complete within %s; falling back to resumable tree pull", s.exportTimeout)
			return false, nil
		}
		s.recordCloudFailure(err)
		return true, err
	}
	s.recordCloudSuccess()
	if len(files) == 0 && s.githubWorkingTree != nil && !s.lazyRepos {
		// An empty export cannot establish source readiness either. Recheck via
		// the tree path, which surfaces unverified materialization explicitly.
		return false, nil
	}
	sort.Slice(files, func(i, j int) bool {
		return normalizeRemotePath(files[i].Path) < normalizeRemotePath(files[j].Path)
	})
	if !s.state.BootstrapComplete {
		s.state.BootstrapFilesSynced = 0
		s.state.BootstrapStrictFilesSeen = 0
		s.state.BootstrapAclMarkers = nil
		if s.lazyRepos {
			// The export total includes intentionally-unhydrated GitHub repo
			// contents, so it is not a valid materialization denominator.
			s.state.BootstrapFilesTotal = 0
			s.state.BootstrapFilesTotalUnavailable = true
		} else {
			s.state.BootstrapFilesTotal = len(files)
			s.state.BootstrapFilesTotalUnavailable = false
		}
	}
	remotePaths := map[string]struct{}{}
	maxObservedRevision := ""
	for i := range files {
		remotePath := normalizeRemotePath(files[i].Path)
		if remotePath == "/" || !isUnderRemoteRoot(s.remoteRoot, remotePath) {
			continue
		}
		if revisionAdvances(maxObservedRevision, files[i].Revision) {
			maxObservedRevision = files[i].Revision
		}
		// Contract: lazy GitHub repos do not eagerly hydrate per-repo content at startup.
		if s.lazyRepos && isUnderLazyGithubRepoSubtree(s.remoteRoot, remotePath) {
			continue
		}
		if tracked, ok := s.state.Files[remotePath]; ok && tracked.Denied {
			continue
		}
		files[i].Path = remotePath
		if err := s.applyRemoteFile(remotePath, files[i], conflicted); err != nil {
			return true, err
		}
		s.yieldFullPullStateLock()
		prog.touch()
		remotePaths[remotePath] = struct{}{}
		if !s.state.BootstrapComplete {
			s.state.BootstrapFilesSynced++
		}
		files[i].Content = ""
	}

	// Circuit breaker: an empty or drastically truncated export response
	// (degraded cloud / partial provider listing) would otherwise authorize
	// applyRemoteSnapshotDeletesRev to wipe every locally-mirrored file.
	// Skip the delete pass when the fresh listing is unsafe; the next
	// healthy cycle will reconcile correctly. Mirrors the safeguard in
	// pullRemoteFullTree.
	if s.snapshotDeleteUnsafe(len(remotePaths)) {
		// A 0/drastically-shrunk export for a workspace we KNOW has tracked
		// files is NOT an authoritative mirror (the production empty-200
		// export, #1499/#1516). Do NOT markBootstrapComplete here: that would
		// lock in the stale/empty snapshot and let the restart fast-path skip
		// recovery forever. Fall through to pullRemoteFullTree, whose paginated
		// ListTree re-reads the real content via a DIFFERENT cloud code path
		// and only marks bootstrap complete on a full traversal. If the tree
		// listing is ALSO empty, its own circuit breaker preserves local state
		// without marking complete, so the next cycle retries instead of
		// converging on an empty mirror.
		s.logf("export returned %d files but %d are tracked locally (suspected partial/empty cloud export); falling back to tree pull for an authoritative listing", len(remotePaths), len(s.state.Files))
		return false, nil
	}

	if err := s.applyRemoteSnapshotDeletesRev(remotePaths, conflicted, maxObservedRevision); err != nil {
		return true, err
	}
	// Export is atomic: a successful ExportFiles + apply is a complete
	// one-shot mirror with no resume cursor.
	s.fullPullAuthoritative = true
	s.markBootstrapComplete()
	return true, nil
}

func (s *Syncer) readGithubCloneManifest(ctx context.Context) (githubCloneManifest, error) {
	if s.githubWorkingTree == nil {
		return githubCloneManifest{}, fmt.Errorf("not a github working-tree mount")
	}
	paths := []string{s.githubWorkingTree.cloneSentinelPath(), s.githubWorkingTree.legacyMetaPath()}
	var lastErr error
	for _, manifestPath := range paths {
		file, err := s.client.ReadFile(ctx, s.workspace, manifestPath)
		if err != nil {
			var httpErr *HTTPError
			if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
				lastErr = err
				continue
			}
			return githubCloneManifest{}, err
		}
		payload, err := decodeRemoteFileContent(file)
		if err != nil {
			return githubCloneManifest{}, err
		}
		manifest, ok := parseGithubCloneManifest(payload)
		if !ok {
			lastErr = fmt.Errorf("clone manifest %s missing headSha", manifestPath)
			continue
		}
		manifest.Path = manifestPath
		manifest.Revision = strings.TrimSpace(file.Revision)
		return manifest, nil
	}
	if lastErr != nil {
		return githubCloneManifest{}, lastErr
	}
	return githubCloneManifest{}, &HTTPError{StatusCode: http.StatusNotFound, Code: "not_found", Message: "github clone manifest not found"}
}

func parseGithubCloneManifest(payload []byte) (githubCloneManifest, bool) {
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return githubCloneManifest{}, false
	}
	read := func(keys ...string) string {
		for _, key := range keys {
			if value, ok := raw[key].(string); ok && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
		return ""
	}
	readInt := func(keys ...string) *int {
		for _, key := range keys {
			value, ok := raw[key]
			if !ok || value == nil {
				continue
			}
			var parsed int
			switch typed := value.(type) {
			case float64:
				if typed < 0 || typed != math.Trunc(typed) || typed > float64(^uint(0)>>1) {
					continue
				}
				parsed = int(typed)
			case string:
				candidate, err := strconv.Atoi(strings.TrimSpace(typed))
				if err != nil || candidate < 0 {
					continue
				}
				parsed = candidate
			default:
				continue
			}
			return &parsed
		}
		return nil
	}
	manifest := githubCloneManifest{
		HeadSHA:       read("headSha", "headSHA", "head_sha"),
		DefaultBranch: read("defaultBranch", "default_branch"),
		EventsCursor:  read("eventsCursor", "events_cursor", "eventCursor", "event_cursor", "fsEventsCursor", "fs_events_cursor", "cursor"),
		EventID:       read("eventId", "eventID", "event_id"),
		SourceProfile: read("sourceProfile", "source_profile"),
		FilesExpected: readInt("filesExpected", "files_expected"),
	}
	return manifest, manifest.HeadSHA != ""
}

func (s *Syncer) resolveGithubCloneManifestCursor(ctx context.Context, manifest githubCloneManifest) (string, error) {
	manifestPath := normalizeRemotePath(manifest.Path)
	if manifestPath == "/" {
		return "", nil
	}
	manifestRevision := strings.TrimSpace(manifest.Revision)
	matchesManifest := func(event FilesystemEvent) bool {
		if normalizeRemotePath(event.Path) != manifestPath || strings.TrimSpace(event.EventID) == "" {
			return false
		}
		return manifestRevision == "" || strings.TrimSpace(event.Revision) == manifestRevision
	}
	// Without an exact revision, a server that silently ignores direction=desc
	// could make the first path match the oldest sentinel event. Preserve the
	// legacy full scan in that compatibility case so it selects the latest
	// matching event instead.
	if client, ok := s.client.(descendingEventClient); ok && manifestRevision != "" {
		cursor := ""
		seenCursors := make(map[string]struct{})
		for {
			feed, err := client.ListEventsDescending(ctx, s.workspace, s.eventProvider, cursor, 200)
			if err != nil {
				var httpErr *HTTPError
				if !errors.As(err, &httpErr) || (httpErr.StatusCode != http.StatusBadRequest && httpErr.StatusCode != http.StatusNotFound) {
					return "", err
				}
				// Older servers do not understand direction=desc. Preserve the
				// legacy oldest-to-newest scan below for compatibility.
				break
			}
			for _, event := range feed.Events {
				if matchesManifest(event) {
					return strings.TrimSpace(event.EventID), nil
				}
			}
			nextCursor := ""
			if feed.NextCursor != nil {
				nextCursor = strings.TrimSpace(*feed.NextCursor)
			}
			if nextCursor == "" {
				return "", nil
			}
			reason := "next cursor did not advance"
			if nextCursor != cursor {
				reason = "next cursor repeated a previous page"
			}
			if _, seen := seenCursors[nextCursor]; seen || nextCursor == cursor {
				return "", &MalformedPaginationError{
					Feed:       "github clone manifest events",
					Cursor:     cursor,
					NextCursor: nextCursor,
					Reason:     reason,
				}
			}
			seenCursors[nextCursor] = struct{}{}
			cursor = nextCursor
		}
	}
	cursor := ""
	latest := ""
	seenCursors := make(map[string]struct{})
	for {
		feed, err := s.client.ListEvents(ctx, s.workspace, s.eventProvider, cursor, 200)
		if err != nil {
			return "", err
		}
		for _, event := range feed.Events {
			if matchesManifest(event) {
				latest = strings.TrimSpace(event.EventID)
			}
		}
		nextCursor := ""
		if feed.NextCursor != nil {
			nextCursor = strings.TrimSpace(*feed.NextCursor)
		}
		if nextCursor == "" {
			break
		}
		reason := "next cursor did not advance"
		if nextCursor != cursor {
			reason = "next cursor repeated a previous page"
		}
		if _, seen := seenCursors[nextCursor]; seen || nextCursor == cursor {
			return "", &MalformedPaginationError{
				Feed:       "github clone manifest events",
				Cursor:     cursor,
				NextCursor: nextCursor,
				Reason:     reason,
			}
		}
		seenCursors[nextCursor] = struct{}{}
		cursor = nextCursor
	}
	return latest, nil
}

type githubTreeFile struct {
	RemotePath  string
	Revision    string
	ContentHash string
	Encoding    string
	Size        int64
	Type        string
	Target      string
	Mode        uint32
}

// githubWorkingTreeSnapshot returns the caller-visible projection of one
// GitHub snapshot head: the working-tree files, the maximum observed
// revision, and whether the listing saw a live (unencoded) `.relayfile.acl`
// row inside the contents subtree — live markers filter the caller's view,
// so their presence means an undercount against the manifest's filesExpected
// may be legitimate rather than corrupt. Marker paths (capped) are returned
// so the verifier can re-read each and confirm it carries a read-deny rule
// covering the subtree.
func (s *Syncer) githubWorkingTreeSnapshot(ctx context.Context, prog bootstrapProgress, strictComplete bool) (map[string]githubTreeFile, string, []string, error) {
	files := map[string]githubTreeFile{}
	cursor := ""
	seenCursors := make(map[string]struct{})
	maxObservedRevision := ""
	var aclMarkers []string
	for {
		pageStartCursor := cursor
		var page TreeResponse
		err := fullPullReadGate.do(ctx, func() error {
			var listErr error
			page, listErr = s.client.ListTree(ctx, s.workspace, s.githubWorkingTree.ContentsRoot, 200, cursor)
			return listErr
		})
		if err != nil {
			return nil, "", nil, err
		}
		s.recordCloudSuccess()
		prog.touch()
		for _, entry := range page.Entries {
			if !isMaterializableTreeEntryType(entry.Type) {
				if strictComplete && entry.Type != "dir" {
					return nil, "", nil, fmt.Errorf("complete-v1 github tree contains unsupported entry type %q at %s", entry.Type, entry.Path)
				}
				continue
			}
			// Live ACL markers inside the snapshot subtree appear as plain
			// (unencoded) rows — a manifest-carried marker keeps the `@<sha>`
			// suffix and fails closed server-side instead.
			if remote := normalizeRemotePath(entry.Path); path.Base(remote) == relayfile.DirectoryPermissionMarkerFile && len(aclMarkers) < aclMarkerEvidenceLimit {
				aclMarkers = append(aclMarkers, remote)
			}
			if revisionAdvances(maxObservedRevision, entry.Revision) {
				maxObservedRevision = entry.Revision
			}
			if headSHA := strings.TrimSpace(s.githubWorkingTree.HeadSHA); headSHA != "" && !strings.HasSuffix(normalizeRemotePath(entry.Path), "@"+headSHA+".json") {
				continue
			}
			rel, ok := s.githubWorkingTree.remotePathToWorkingTreeRel(entry.Path)
			if !ok {
				continue
			}
			contentHash := strings.TrimSpace(entry.ContentHash)
			if contentHash == "" {
				return nil, "", nil, fmt.Errorf("tree entry %s missing contentHash", entry.Path)
			}
			files[rel] = githubTreeFile{
				RemotePath:  normalizeRemotePath(entry.Path),
				Revision:    entry.Revision,
				ContentHash: contentHash,
				Encoding:    normalizeEncoding(entry.Encoding),
				Size:        entry.Size,
				Type:        normalizeRemoteType(entry.Type),
				Target:      entry.Target,
				Mode:        entry.Mode,
			}
		}
		nextCursor := ""
		if page.NextCursor != nil {
			nextCursor = strings.TrimSpace(*page.NextCursor)
		}
		if nextCursor == "" {
			break
		}
		reason := "next cursor did not advance"
		if nextCursor != pageStartCursor {
			reason = "next cursor repeated a previous page"
		}
		if _, seen := seenCursors[nextCursor]; seen || nextCursor == pageStartCursor {
			return nil, "", nil, &MalformedPaginationError{
				Feed:       "github working-tree",
				Cursor:     pageStartCursor,
				NextCursor: nextCursor,
				Reason:     reason,
			}
		}
		seenCursors[nextCursor] = struct{}{}
		cursor = nextCursor
	}
	return files, maxObservedRevision, aclMarkers, nil
}

// aclMarkerEvidenceLimit bounds how many marker paths one traversal records
// for later probing. The probe loop early-exits on the first marker carrying
// read-deny evidence, so the cap only bounds pathological marker-only trees —
// it must be generous enough that legitimate markers beyond it are unlikely.
const aclMarkerEvidenceLimit = 256

// aclMarkerDeniesReadUnder reports whether marker content carries at least one
// deny rule that can hide reads under root. Marker bodies carry rules either as
// newline-delimited `deny:scope:...` text or as a
// `{"semantics":{"permissions":[...]}}` JSON blob (bulk-write seeding). A
// marker that exists but denies no reads under this subtree is NOT evidence —
// presence alone cannot prove which manifest entries were filtered.
func aclMarkerDeniesReadUnder(content, root string) bool {
	for _, rule := range aclMarkerRules(content) {
		if aclRuleDeniesReadUnder(rule, root) {
			return true
		}
	}
	return false
}

// aclMarkerRules extracts raw permission rule strings from a marker body.
func aclMarkerRules(content string) []string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var decoded struct {
			Semantics struct {
				Permissions []string `json:"permissions"`
			} `json:"semantics"`
		}
		if err := json.Unmarshal([]byte(trimmed), &decoded); err == nil && len(decoded.Semantics.Permissions) > 0 {
			return decoded.Semantics.Permissions
		}
	}
	if strings.HasPrefix(trimmed, "[") {
		var asArray []string
		if err := json.Unmarshal([]byte(trimmed), &asArray); err == nil && len(asArray) > 0 {
			return asArray
		}
	}
	var rules []string
	for _, line := range strings.Split(trimmed, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			rules = append(rules, line)
		}
	}
	return rules
}

// aclRuleDeniesReadUnder reports whether one raw ACL rule denies reads beneath
// root. Only `deny:scope:...` rules carry filesystem actions; the scope's path
// glob must intersect the subtree — its literal prefix (everything before the
// first glob metachar) must be a string-prefix of root or vice versa, because a
// glob can match mid-segment. Rules without a path glob (e.g. `fs:read`) cover
// the whole workspace.
func aclRuleDeniesReadUnder(rule, root string) bool {
	rule = strings.TrimSpace(rule)
	lower := strings.ToLower(rule)
	if !strings.HasPrefix(lower, "deny:") {
		return false
	}
	rest := strings.TrimSpace(rule[len("deny:"):])
	if !strings.HasPrefix(strings.ToLower(rest), "scope:") {
		return false
	}
	scope := strings.TrimSpace(rest[len("scope:"):])
	segs := strings.SplitN(scope, ":", 4)
	var action, glob string
	switch {
	case len(segs) == 2 && segs[0] == "fs":
		action = segs[1]
	case len(segs) == 4:
		action, glob = segs[2], segs[3]
	default:
		return false
	}
	if action != "read" && action != "manage" && action != "*" {
		return false
	}
	if glob == "" {
		return true
	}
	literalPrefix := glob
	if idx := strings.IndexAny(glob, "*?["); idx >= 0 {
		literalPrefix = glob[:idx]
	}
	normalizedRoot := normalizeRemotePath(root)
	// literalPrefix extending past root must break on a path boundary —
	// `.../contents-old/` must not count as covering `.../contents`. The
	// reverse direction needs no boundary: a glob literal prefix can end
	// mid-segment (`.../cont` still covers `.../contents/x`).
	return strings.HasPrefix(normalizedRoot, literalPrefix) ||
		strings.HasPrefix(literalPrefix, normalizedRoot+"/")
}

// workspaceAclMayFilterView reports whether workspace ACL markers could
// legitimately hide part of the caller's view under root — the only reason a
// strict complete-v1 listing may undercount the clone manifest's
// filesExpected. Evidence requires a marker that actually denies reads under
// root: a marker observed in the listing is re-read to confirm it carries a
// read-deny rule covering this subtree, and markers at ancestors of root (which
// never appear in the listing) are probed directly the same way. A denied
// marker read (403) proves ACL enforcement is active on this caller. Probe
// failures fail closed: the caller keeps the strict count check rather than
// guessing.
func (s *Syncer) workspaceAclMayFilterView(ctx context.Context, root string, subtreeMarkers []string) (bool, error) {
	normalizedRoot := normalizeRemotePath(root)
	probeMarker := func(markerPath string) (bool, error) {
		var marker RemoteFile
		var err error
		s.runFullPullIO(func() {
			err = fullPullReadGate.do(ctx, func() error {
				var readErr error
				marker, readErr = s.client.ReadFile(ctx, s.workspace, markerPath)
				return readErr
			})
		})
		if err == nil {
			// Mirror the server's precedence: structured semantics is the
			// authoritative rule source when populated; the body only
			// carries rules when seeded as text or a semantics JSON blob.
			rules := aclMarkerRules(marker.Content)
			if marker.Semantics != nil && len(marker.Semantics.Permissions) > 0 {
				rules = marker.Semantics.Permissions
			}
			for _, rule := range rules {
				if aclRuleDeniesReadUnder(rule, normalizedRoot) {
					return true, nil
				}
			}
			return false, nil
		}
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) {
			return false, err
		}
		switch httpErr.StatusCode {
		case http.StatusForbidden:
			// The read itself was ACL-enforced — filtering is active.
			return true, nil
		case http.StatusNotFound:
			return false, nil
		default:
			return false, err
		}
	}
	for _, markerPath := range subtreeMarkers {
		filtered, err := probeMarker(markerPath)
		if err != nil {
			return false, err
		}
		if filtered {
			return true, nil
		}
	}
	dir := normalizedRoot
	for {
		markerPath := dir
		if markerPath == "/" {
			markerPath = "/" + relayfile.DirectoryPermissionMarkerFile
		} else {
			markerPath += "/" + relayfile.DirectoryPermissionMarkerFile
		}
		filtered, err := probeMarker(markerPath)
		if err != nil {
			return false, err
		}
		if filtered {
			return true, nil
		}
		parent := path.Dir(dir)
		if parent == dir || parent == "." {
			break
		}
		dir = parent
	}
	return false, nil
}

func (s *Syncer) applyGithubWorkingTreeTarSeed(tarBody GithubWorkingTreeTar, tree map[string]githubTreeFile, conflicted map[string]struct{}, prog bootstrapProgress) (map[string]struct{}, error) {
	return s.applyGithubWorkingTreeTarSeedStrict(context.Background(), tarBody, tree, conflicted, prog, false)
}

func stripTarPathComponents(name string, count int) (string, error) {
	normalized := strings.ReplaceAll(name, "\\", "/")
	cleaned := path.Clean(normalized)
	if count == 0 {
		return cleaned, nil
	}
	if count != 1 || cleaned == "" || cleaned == "." || path.IsAbs(cleaned) || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return "", fmt.Errorf("github source archive contains unsafe path %q", name)
	}
	parts := strings.Split(cleaned, "/")
	if len(parts) <= count || parts[0] == "" || parts[0] == "." || parts[0] == ".." {
		return "", fmt.Errorf("github source archive path %q has no file after stripping %d component", name, count)
	}
	return strings.Join(parts[count:], "/"), nil
}

func (s *Syncer) applyGithubWorkingTreeTarSeedStrict(ctx context.Context, tarBody GithubWorkingTreeTar, tree map[string]githubTreeFile, conflicted map[string]struct{}, prog bootstrapProgress, strictComplete bool) (map[string]struct{}, error) {
	const maxAbandonedStagingEntries = 100000
	type localPathObservation struct {
		snapshot localSnapshot
		existed  bool
		readable bool
		readErr  error
	}
	// Capture the local baseline before consuming any archive bytes. Otherwise
	// an edit made while a large tar entry streams could become the baseline and
	// then be overwritten during publication.
	localBaselines := make(map[string]localPathObservation, len(tree))
	baselinePaths := make([]string, 0, len(tree))
	for rel := range tree {
		baselinePaths = append(baselinePaths, rel)
	}
	sort.Strings(baselinePaths)
	for _, rel := range baselinePaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		localPath, err := safeLocalPath(s.localRoot, rel)
		if err != nil {
			return nil, err
		}
		if err := s.assertNotMountRoot(localPath); err != nil {
			return nil, err
		}
		snapshot, readErr := s.readLocalSnapshot(localPath, false)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		observation := localPathObservation{snapshot: snapshot, existed: readErr == nil, readable: readErr == nil || errors.Is(readErr, os.ErrNotExist), readErr: readErr}
		localBaselines[rel] = observation
		// A warm mount can hash thousands of local files here. Yield between
		// paths so watcher/outbox work remains responsive, and expose liveness
		// to both the internal and state-file watchdogs.
		s.yieldFullPullStateLock()
		prog.touch()
	}
	// Keep the unverified tree outside the visible mount root. Besides making
	// publication explicit, this prevents the watcher from observing staging
	// writes and avoids following a user-controlled infrastructure symlink.
	stagingRoot := filepath.Join(
		filepath.Dir(s.localRoot),
		".relayfile-github-tar-stage-"+hashString(filepath.Clean(s.localRoot))[:16],
	)
	// The name is stable per mount root, so a restart after SIGKILL reclaims
	// the abandoned tree instead of accumulating another full repository copy.
	// Cleanup first verifies ownership and a fixed entry budget without following
	// symlinks; subsequent secure writes also open every directory component
	// with O_NOFOLLOW.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := removeOwnedStagingTreeBounded(stagingRoot, maxAbandonedStagingEntries); err != nil {
		return nil, fmt.Errorf("remove abandoned github tar staging directory: %w", err)
	}
	if err := os.Mkdir(stagingRoot, 0o700); err != nil {
		return nil, fmt.Errorf("create github tar staging directory: %w", err)
	}
	defer os.RemoveAll(stagingRoot)
	type pendingPublish struct {
		remotePath    string
		localPath     string
		stagedPath    string
		localObserved localSnapshot
		localExisted  bool
		state         trackedFile
		observedState trackedFile
		observed      bool
		canWrite      bool
		mode          uint32
	}
	pending := make([]pendingPublish, 0, len(tree))
	reader := io.Reader(tarBody.Body)
	buffered := bufio.NewReader(reader)
	if strings.Contains(strings.ToLower(tarBody.ContentType), "gzip") {
		var gz *gzip.Reader
		var err error
		s.runFullPullIO(func() {
			gz, err = gzip.NewReader(buffered)
		})
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		reader = gz
	} else {
		reader = buffered
	}
	tr := tar.NewReader(reader)
	remotePaths := map[string]struct{}{}
	seen := map[string]struct{}{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var header *tar.Header
		var err error
		s.runFullPullIO(func() {
			header, err = tr.Next()
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if header == nil || header.FileInfo().IsDir() {
			continue
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			// GitHub/git-archive source tarballs carry repository-wide PAX
			// metadata (notably the commit id). It is not a working-tree entry.
			continue
		}
		isRegular := header.Typeflag == tar.TypeReg || header.Typeflag == tar.TypeRegA
		isSymlink := header.Typeflag == tar.TypeSymlink
		if !isRegular && !isSymlink {
			if strictComplete && !header.FileInfo().IsDir() {
				return nil, fmt.Errorf("complete-v1 github tar seed contains unsupported entry type %d at %s", header.Typeflag, header.Name)
			}
			continue
		}
		rel, err := stripTarPathComponents(header.Name, tarBody.StripComponents)
		if err != nil {
			return nil, err
		}
		rel = path.Clean(strings.ReplaceAll(rel, "\\", "/"))
		rel = strings.TrimPrefix(rel, "/")
		if rel == "" || rel == "." || strings.HasPrefix(rel, "../") || strings.Contains(rel, "/../") {
			return nil, fmt.Errorf("github tar seed contains unsafe path %q", header.Name)
		}
		if _, ok := seen[rel]; ok {
			return nil, fmt.Errorf("github tar seed contains duplicate file %s", rel)
		}
		seen[rel] = struct{}{}
		meta, ok := tree[rel]
		if !ok {
			return nil, fmt.Errorf("github tar seed contains unexpected file %s", rel)
		}
		if isSymlink != isSymlinkType(meta.Type) {
			return nil, fmt.Errorf("github tar seed entry type mismatch for %s", rel)
		}
		if conflicted != nil {
			if _, skip := conflicted[meta.RemotePath]; skip {
				remotePaths[meta.RemotePath] = struct{}{}
				continue
			}
		}
		var data []byte
		if isSymlink {
			data = []byte(header.Linkname)
		} else {
			if header.Size < 0 {
				return nil, fmt.Errorf("github tar seed contains invalid negative size for %s", rel)
			}
			if max := maxWritebackBytes(); max > 0 && header.Size > max {
				return nil, fmt.Errorf("github tar seed file %s is %d bytes, exceeds %d byte writeback limit", rel, header.Size, max)
			}
			s.runFullPullIO(func() {
				data, err = io.ReadAll(io.LimitReader(tr, header.Size+1))
			})
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if err != nil {
				return nil, err
			}
			if int64(len(data)) != header.Size {
				return nil, fmt.Errorf("github tar seed truncated file %s: read=%d header=%d", rel, len(data), header.Size)
			}
		}
		hash := hashBytes(data)
		if hash != meta.ContentHash {
			return nil, fmt.Errorf("github tar seed contentHash mismatch for %s: tar=%s tree=%s", rel, hash, meta.ContentHash)
		}
		if s.fullPullPathTouchedByUpPath(meta.RemotePath) {
			// The tar/tree pair is a point-in-time snapshot too. A watcher
			// writeback that completed while this body streamed owns the newer
			// bytes; count the remote path as present but never replay the stale
			// archive entry over it.
			remotePaths[meta.RemotePath] = struct{}{}
			s.yieldFullPullStateLock()
			continue
		}
		localPath, err := safeLocalPath(s.localRoot, rel)
		if err != nil {
			return nil, err
		}
		if s.excludeInfrastructureLocalPath(localPath, meta.RemotePath, conflicted) {
			remotePaths[meta.RemotePath] = struct{}{}
			continue
		}
		if err := s.assertNotMountRoot(localPath); err != nil {
			return nil, err
		}
		if isSymlink {
			if header.Linkname != meta.Target {
				return nil, fmt.Errorf("github tar seed symlink target mismatch for %s", rel)
			}
			if max := maxWritebackBytes(); max > 0 && int64(len(header.Linkname)) > max {
				return nil, fmt.Errorf("github tar seed symlink %s target exceeds %d byte writeback limit", rel, max)
			}
			if err := validateSymlinkTarget(s.localRoot, localPath, header.Linkname); err != nil {
				return nil, fmt.Errorf("github tar seed contains unsafe symlink %s: %w", rel, err)
			}
		}
		tracked, trackedExists := s.state.Files[meta.RemotePath]
		canWrite := s.canWritePath(meta.RemotePath)
		if tracked.Dirty {
			tracked.ReadOnly = !canWrite
			pending = append(pending, pendingPublish{
				remotePath:    meta.RemotePath,
				localPath:     localPath,
				state:         tracked,
				observedState: tracked,
				observed:      trackedExists,
				canWrite:      canWrite,
				mode:          tracked.Mode,
			})
			remotePaths[meta.RemotePath] = struct{}{}
			prog.touch()
			continue
		}
		localBaseline := localBaselines[rel]
		if !localBaseline.readable {
			// A transient editor replacement, unsupported local type, or
			// oversized local file is not evidence that the remote is invalid.
			// Preserve this path and continue publishing unrelated entries.
			s.recordGithubSourceArchiveSkipped(meta.RemotePath, "github source archive baseline snapshot", localBaseline.readErr)
			remotePaths[meta.RemotePath] = struct{}{}
			prog.touch()
			continue
		}
		shouldWrite := true
		if isSymlink && localBaseline.existed && isSymlinkType(localBaseline.snapshot.Type) && localBaseline.snapshot.Target == header.Linkname {
			shouldWrite = false
		} else if !isSymlink && localBaseline.existed && localBaseline.snapshot.Type == remoteTypeFile && localBaseline.snapshot.Hash == hash {
			shouldWrite = false
		}
		stagedPath := ""
		if shouldWrite {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			stagedPath, err = safeLocalPath(stagingRoot, rel)
			if err != nil {
				return nil, err
			}
			if err := ensureSecureParentDirectory(stagingRoot, stagedPath); err != nil {
				return nil, err
			}
			var writeErr error
			if isSymlink {
				writeErr = writeSymlinkAtomicSecure(stagingRoot, stagedPath, header.Linkname)
			} else {
				// Staging is private and must remain readable by the publisher
				// even when legacy metadata reports mode 0000. The authoritative
				// mode is applied only to the final path after publication.
				writeErr = writeFileAtomicSecure(stagingRoot, stagedPath, data, 0o600)
			}
			if writeErr != nil {
				return nil, writeErr
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		contentType := detectContentType(localPath)
		pending = append(pending, pendingPublish{
			remotePath:    meta.RemotePath,
			localPath:     localPath,
			stagedPath:    stagedPath,
			localObserved: localBaseline.snapshot,
			localExisted:  localBaseline.existed,
			state: trackedFile{
				Revision:    meta.Revision,
				ContentType: contentType,
				Encoding:    meta.Encoding,
				Type:        meta.Type,
				Target:      meta.Target,
				Mode:        meta.Mode,
				Hash:        hash,
				Dirty:       false,
				Denied:      false,
				ReadOnly:    !canWrite,
			},
			observedState: tracked,
			observed:      trackedExists,
			canWrite:      canWrite,
			mode:          meta.Mode,
		})
		remotePaths[meta.RemotePath] = struct{}{}
		s.yieldFullPullStateLock()
		prog.touch()
	}
	for rel, meta := range tree {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, ok := remotePaths[meta.RemotePath]; !ok {
			return nil, fmt.Errorf("github tar seed missing tree file %s", rel)
		}
	}
	// Nothing under the visible mount root changes until the complete archive
	// has passed count/path/hash verification. Publish each staged entry with
	// the existing secure atomic writer; a crash leaves only an ignored staging
	// directory outside the mount, and the next bootstrap can restart cleanly.
	for _, entry := range pending {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Give watcher/outbox work a turn between each disk publication, then
		// fence on both accepted writes and pending/failed local edits. The
		// archive entry was staged against observedState; any newer tracked
		// state owns the path even if its cloud write has not succeeded yet.
		s.yieldFullPullStateLock()
		current, currentExists := s.state.Files[entry.remotePath]
		if s.fullPullPathTouchedByUpPath(entry.remotePath) ||
			current.Dirty ||
			currentExists != entry.observed ||
			(currentExists && current != entry.observedState) {
			// A local writeback may have landed after this entry was staged but
			// before the full archive finished verification. Preserve that newer
			// local state just as the streaming path does before staging.
			if currentExists {
				current.ReadOnly = !entry.canWrite
				s.state.Files[entry.remotePath] = current
				if err := s.applyLocalPermissionsForMode(entry.localPath, entry.canWrite, current.Mode); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, err
				}
			}
			prog.touch()
			continue
		}
		localNow, localReadErr := s.readLocalSnapshot(entry.localPath, false)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		localExistsNow := localReadErr == nil
		if localReadErr != nil && !errors.Is(localReadErr, os.ErrNotExist) {
			// Treat an unreadable final snapshot as a local concurrent change.
			// Skipping one uncertain path must not discard the verified archive
			// or prevent unrelated staged entries from being published.
			s.recordGithubSourceArchiveSkipped(entry.remotePath, "github source archive final snapshot", localReadErr)
			prog.touch()
			continue
		}
		if localExistsNow != entry.localExisted ||
			(localExistsNow && !sameLocalSnapshotIdentity(localNow, entry.localObserved)) {
			// The watcher may still be inside its debounce window, so tracked
			// state can look clean even though the destination changed after
			// staging. Preserve the newer disk state and let the watcher own it.
			prog.touch()
			continue
		}
		if entry.stagedPath != "" {
			if err := movePathAtomicSecure(stagingRoot, entry.stagedPath, s.localRoot, entry.localPath, localPermissionsForMode(entry.canWrite, entry.mode)); err != nil {
				return nil, err
			}
		} else {
			if err := s.applyLocalPermissionsForMode(entry.localPath, entry.canWrite, entry.mode); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
		s.state.Files[entry.remotePath] = entry.state
		s.clearSkippedMaterialization(entry.remotePath)
		prog.touch()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return remotePaths, nil
}

func (s *Syncer) recordGithubSourceArchiveSkipped(remotePath, operation string, err error) {
	s.recordSkippedMaterialization(remotePath, operation, err)
	s.state.Counters.PathMaterializationSkipped++
	s.logf("warning: preserving local file %s because %s failed: %v; queued for retry", normalizeRemotePath(remotePath), operation, err)
}

func sameLocalSnapshotIdentity(left, right localSnapshot) bool {
	return normalizeRemoteType(left.Type) == normalizeRemoteType(right.Type) &&
		left.Target == right.Target &&
		left.Mode == right.Mode &&
		left.Hash == right.Hash
}

func exportSnapshotUnsupported(err error) bool {
	if exportSnapshotTruncated(err) || exportSnapshotOverloaded(err) {
		return true
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	if httpErr.StatusCode == http.StatusNotFound {
		return true
	}
	// The full-tree export serializes the entire workspace into one body.
	// Large workspaces exceed the cloud export cap, which responds 413 and
	// explicitly directs clients to the paginated tree/read APIs. Fall
	// through to pullRemoteFullTree rather than retrying an export that can
	// never fit.
	if httpErr.StatusCode == http.StatusRequestEntityTooLarge {
		return true
	}
	// HTTP 429 workspace_busy: the WorkspaceDO is persistently busy and doJSON
	// has already exhausted its Retry-After backoff. Retrying the same atomic
	// export keeps contending for the one overloaded invocation; fall through
	// to pullRemoteFullTree, whose paginated ListTree + per-file reads are
	// individually bounded, individually retried, and resume from the persisted
	// cursor instead of restarting the whole export. Other 429 classes (for
	// example global rate limits or queue pressure) are not export-specific and
	// should remain visible to the caller after retries are exhausted.
	if httpErr.StatusCode == http.StatusTooManyRequests && strings.EqualFold(httpErr.Code, "workspace_busy") {
		return true
	}
	return httpErr.StatusCode == http.StatusBadRequest && strings.EqualFold(httpErr.Code, "bad_request")
}

// exportSnapshotOverloaded reports whether err is a cloud Durable Object
// overload (HTTP 5xx with an "overloaded" signal). The single full-tree
// export forces the DO to serialize the entire workspace in one invocation;
// on large workspaces that reliably trips the DO's request-queue/memory
// limits and the cycle spins on the export forever. Treating it as
// "unsupported" lets pullRemoteFull fall through to pullRemoteFullTree, whose
// paginated ListTree + per-file reads are individually bounded and resume
// from the persisted cursor. A bare 5xx without the overload signal is left
// alone so genuinely transient server errors still retry the export.
func exportSnapshotOverloaded(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.StatusCode >= 500 && strings.Contains(strings.ToLower(httpErr.Message), "overloaded") {
			return true
		}
	}
	return strings.Contains(strings.ToLower(err.Error()), "durable object is overloaded")
}

func exportSnapshotTruncated(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return true
	}
	return strings.Contains(err.Error(), "unexpected end of JSON input")
}

func isUnderLazyGithubRepoSubtree(remoteRoot, remotePath string) bool {
	remoteRoot = normalizeRemotePath(remoteRoot)
	remotePath = normalizeRemotePath(remotePath)
	if !isUnderRemoteRoot(remoteRoot, remotePath) {
		return false
	}
	absolute := strings.TrimPrefix(remotePath, "/")
	return isLazyGithubRepoSubtreePath(absolute)
}

func isLazyGithubRepoSubtreePath(path string) bool {
	if path == "" {
		return false
	}
	segments := strings.Split(path, "/")
	for i := 0; i+1 < len(segments); i++ {
		if segments[i] == "github" && segments[i+1] == "repos" {
			return len(segments[i:]) >= 5
		}
	}
	return false
}

// markBootstrapTotalUnavailable persistently suppresses the bootstrap file
// total once a reserved runtime subtree is discovered anywhere in the
// traversal. totalFiles counts every caller-visible remote file, including
// reserved mount runtime descendants, but this traversal prunes those
// subtrees before enumeration, so their exact contribution is unknown; an
// already-suppressed total is left alone rather than logged again.
func (s *Syncer) markBootstrapTotalUnavailable(runtimeRoot string) {
	if s.state.BootstrapFilesTotalUnavailable {
		return
	}
	s.state.BootstrapFilesTotal = 0
	s.state.BootstrapFilesTotalUnavailable = true
	s.logf("bootstrap file total unavailable after pruning reserved runtime subtree %s", runtimeRoot)
}

func (s *Syncer) pullRemoteFullTree(ctx context.Context, conflicted map[string]struct{}, prog bootstrapProgress) (returnErr error) {
	strictCompleteGithubSource := s.githubWorkingTree != nil && strings.EqualFold(strings.TrimSpace(s.state.GithubWorkingTreeSourceProfile), "complete-v1")
	maxDirectories := s.bootstrapMaxDirectories
	if maxDirectories <= 0 {
		maxDirectories = defaultBootstrapMaxDirectories
	}
	metrics := fullTreeTraversalMetrics{startedAt: time.Now()}
	expectedFiles := 0
	strictFilesSeen := 0
	if strictCompleteGithubSource {
		if s.state.GithubWorkingTreeFilesExpected == nil || *s.state.GithubWorkingTreeFilesExpected < 0 {
			return fmt.Errorf("complete-v1 source is missing a verified filesExpected count")
		}
		expectedFiles = *s.state.GithubWorkingTreeFilesExpected
	}
	defer func() {
		s.logf(
			"mount full-tree traversal summary remote_root=%q list_calls=%d entries_seen=%d files_seen=%d directories_seen=%d bytes_seen=%d runtime_entries_seen=%d runtime_subtrees_pruned=%d traversal_complete=%t traversal_failed=%t duration_ms=%d",
			s.remoteRoot,
			metrics.listCalls,
			metrics.entriesSeen,
			metrics.filesSeen,
			metrics.directoriesSeen,
			metrics.bytesSeen,
			metrics.runtimeEntriesSeen,
			metrics.runtimeSubtreesPruned,
			metrics.traversalComplete && returnErr == nil,
			returnErr != nil,
			time.Since(metrics.startedAt).Milliseconds(),
		)
	}()
	remotePaths := map[string]struct{}{}
	var traversalAclMarkers []string
	// Traverse in bounded-depth chunks. A depth=200 ListTree request makes the
	// server enumerate every descendant before the client can reject reserved
	// runtime paths. A small fixed depth sees a nested .relay directory before
	// it reaches deep outbox/acked/mountcmd_* leaves, while advancing through a
	// representative Slack tree in a few requests rather than one per directory.
	directories := []string{s.remoteRoot}
	cursor := ""
	pageOffset := 0
	startedFromEmpty := true
	if !s.state.BootstrapComplete && len(s.state.BootstrapDirectories) > 0 {
		resumedDirectories := make([]string, 0, len(s.state.BootstrapDirectories))
		for _, directory := range s.state.BootstrapDirectories {
			directory = normalizeRemotePath(directory)
			if !isUnderRemoteRoot(s.remoteRoot, directory) || isMountRuntimeRemotePath(directory) {
				continue
			}
			resumedDirectories = append(resumedDirectories, directory)
		}
		if len(resumedDirectories) > 0 {
			directories = resumedDirectories
			cursor = strings.TrimSpace(s.state.BootstrapCursor)
			pageOffset = s.state.BootstrapPageOffset
			startedFromEmpty = false
			// The root's advertised total belongs to the saved traversal, even
			// when this frontier no longer lists the root (or its later pages
			// omit totalFiles). Keep it across retries and daemon restarts so an
			// empty-tree failure cannot become successful on the next cycle.
			// Fresh traversals must not inherit a historical bootstrap total.
			if !strictCompleteGithubSource {
				expectedFiles = s.state.BootstrapFilesTotal
			}
			strictFilesSeen = s.state.BootstrapStrictFilesSeen
			traversalAclMarkers = append(traversalAclMarkers, s.state.BootstrapAclMarkers...)
			if strictCompleteGithubSource && strictFilesSeen == 0 && s.state.BootstrapFilesSynced > 0 {
				// Older checkpoints predate the strict counter. Their synced
				// count is a safe lower-bound compatibility signal; any denied
				// or otherwise uncounted entry still fails closed below.
				strictFilesSeen = s.state.BootstrapFilesSynced
			}
			s.logf("resuming bootstrap bounded-tree pull at %s from persisted cursor and page offset %d (%d directories pending, %d files already synced)", directories[0], pageOffset, len(directories), s.state.BootstrapFilesSynced)
		}
	} else if !s.state.BootstrapComplete && strings.TrimSpace(s.state.BootstrapCursor) != "" {
		// v0.10.28 and older persisted a cursor into one depth=200 listing.
		// That cursor is invalid for a bounded-depth directory page, so restart from
		// the root. The local-hash fast path avoids re-reading unchanged files.
		s.logf("discarding legacy deep-tree bootstrap cursor and restarting bounded traversal from %s", s.remoteRoot)
		s.state.BootstrapCursor = ""
		s.state.BootstrapPageOffset = 0
	}
	queuedDirectories := make(map[string]struct{}, len(directories))
	for _, directory := range directories {
		queuedDirectories[directory] = struct{}{}
	}
	if startedFromEmpty {
		// A fresh traversal (initial bootstrap start, or a periodic/forced
		// full-tree audit of an already-BootstrapComplete mount) is not
		// resuming a persisted directory frontier, so any counter value left
		// over from a prior traversal (including one that hit the limit and
		// failed) does not describe this run. Reset rather than extend, or a
		// completed mount whose earlier audit tripped the limit would start
		// every subsequent audit already pinned at the limit and fail
		// immediately regardless of this run's actual traversal size.
		s.state.BootstrapDirectoriesDiscovered = len(queuedDirectories)
	} else if s.state.BootstrapDirectoriesDiscovered < len(queuedDirectories) {
		s.state.BootstrapDirectoriesDiscovered = len(queuedDirectories)
	}
	if !startedFromEmpty && s.state.BootstrapDirectoriesDiscovered >= maxDirectories {
		// A resumed checkpoint can already sit at or past the limit if an
		// operator lowered RELAYFILE_BOOTSTRAP_MAX_DIRECTORIES, or an older
		// build persisted a frontier before this guard existed. Refuse the
		// oversized frontier as a terminal error up front rather than issuing
		// ListTree against it: the in-loop check only catches a NEWLY
		// discovered directory, so it would never fire here and would keep
		// silently retrying a checkpoint this limit already forbids.
		s.state.BootstrapBlockedPath = directories[0]
		return &BootstrapTraversalLimitError{
			Path:                  directories[0],
			DirectoriesDiscovered: s.state.BootstrapDirectoriesDiscovered,
			Limit:                 maxDirectories,
		}
	}
	if s.state.BootstrapStartedAt == "" {
		s.state.BootstrapStartedAt = s.now().UTC().Format(time.RFC3339Nano)
	}
	// persistTraversal is the durable resume checkpoint: the private state
	// write (cursor, page offset, directory queue, files-synced count) is
	// everything a restart needs to resume without rereading committed
	// files. It also refreshes the public "relayfile status" bootstrap
	// block on every call — via the cheap saveStateWithoutLocalScan() path,
	// which skips scanning the local mirror's per-file status — so operators
	// see live progress every bootstrapCheckpointFiles (32) chunk without
	// paying for a full local-file scan that often. refreshPublicState opts
	// into that full per-file status scan too, worth its cost once per
	// page/directory/cycle boundary but not on every chunk: at the default
	// 2000-file cycle budget an unconditional full scan would run up to ~62
	// times per cycle for no resume-durability benefit.
	persistTraversal := func(filesThisPage int, refreshPublicState bool) error {
		if s.state.BootstrapComplete {
			return nil
		}
		s.state.BootstrapDirectories = append([]string(nil), directories...)
		s.state.BootstrapCursor = cursor
		s.state.BootstrapPageOffset = pageOffset
		s.state.BootstrapFilesSynced += filesThisPage
		prog.touch()
		if refreshPublicState {
			if err := s.saveState(); err != nil {
				return err
			}
		} else if err := s.saveStateWithoutLocalScan(); err != nil {
			return err
		}
		prog.touch()
		return nil
	}
	maxObservedRevision := ""
	filesThisTraversal := 0
	shouldYieldBootstrap := func() bool {
		return !s.state.BootstrapComplete &&
			s.bootstrapMaxFilesPerCycle > 0 &&
			filesThisTraversal >= s.bootstrapMaxFilesPerCycle
	}
	var transientBootstrapAbort bool
	invalidCursorRestarts := 0
	prunedRuntimeRoots := map[string]struct{}{}
	var page TreeResponse
	pageLoaded := false
	loadedDirectory := ""
	loadedCursor := ""
	for len(directories) > 0 {
		currentDirectory := directories[0]
		if !pageLoaded || loadedDirectory != currentDirectory || loadedCursor != cursor {
			var err error
			s.runFullPullIO(func() {
				err = fullPullReadGate.do(ctx, func() error {
					var listErr error
					page, listErr = s.client.ListTree(ctx, s.workspace, currentDirectory, fullTreeTraversalDepth, cursor)
					return listErr
				})
			})
			metrics.listCalls++
			if err != nil {
				if cursor != "" && isInvalidTreeCursorError(err) {
					invalidCursorRestarts++
					invalidCursor := cursor
					cursor = ""
					pageOffset = 0
					pageLoaded = false
					if strictCompleteGithubSource {
						// The complete-v1 count is an exact traversal invariant. A
						// rejected cursor makes it impossible to know how much of the
						// current directory is already represented by the persisted
						// global count, so restart the entire frontier and its counters.
						// Replaying from the root is safe through the local-hash fast
						// path and avoids double-counting the page prefix.
						directories = []string{s.remoteRoot}
						queuedDirectories = map[string]struct{}{s.remoteRoot: {}}
						strictFilesSeen = 0
						filesThisTraversal = 0
						traversalAclMarkers = nil
						s.state.BootstrapAclMarkers = nil
						s.state.BootstrapStrictFilesSeen = 0
						s.state.BootstrapFilesSynced = 0
						s.state.BootstrapDirectoriesDiscovered = 1
						s.state.BootstrapBlockedPath = ""
					}
					// Replaying the current directory and its local-hash fast path is
					// idempotent. It is not safe to grant snapshot-delete authority to
					// this recovery traversal because it began from a persisted frontier.
					startedFromEmpty = false
					if persistErr := persistTraversal(0, true); persistErr != nil {
						return persistErr
					}
					if invalidCursorRestarts > 1 {
						s.recordCloudFailure(err)
						return fmt.Errorf("relayfile tree cursor recovery exhausted after clearing invalid cursor: %w", err)
					}
					s.logf("relayfile rejected persisted tree cursor for %s; cleared cursor and restarting the current traversal without snapshot deletes (cursor_length=%d)", currentDirectory, len(invalidCursor))
					continue
				}
				s.recordCloudFailure(err)
				return err
			}
			s.recordCloudSuccess()
			prog.touch()
			pageLoaded = true
			loadedDirectory = currentDirectory
			loadedCursor = cursor
			if !s.state.BootstrapFilesTotalUnavailable {
				// The per-cycle file budget below only walks a chunk of page.Entries,
				// so a reserved runtime subtree can sit past that chunk on this very
				// page. Scan the full page up front: trusting totalFiles before this
				// check would persist an unreachable denominator for every cycle
				// between now and whichever later cycle happens to walk that entry.
				for _, entry := range page.Entries {
					if runtimeRoot := mountRuntimeRemoteRoot(normalizeRemotePath(entry.Path)); runtimeRoot != "" {
						s.markBootstrapTotalUnavailable(runtimeRoot)
						break
					}
				}
			}
			if currentDirectory == s.remoteRoot && !strictCompleteGithubSource && !s.lazyRepos && !s.state.BootstrapFilesTotalUnavailable && page.TotalFiles > 0 {
				expectedFiles = page.TotalFiles
				// totalFiles is stable across server pagination and counts the full
				// caller-visible subtree, not just this page. Persist it on the root
				// frontier so N/M is an actual completion denominator. Older servers
				// omit it (zero), in which case status intentionally renders N only.
				//
				// A runtime subtree that only appears on a later page of the root
				// frontier's own pagination can still leave this total transiently
				// wrong until that later page is walked and markBootstrapTotalUnavailable
				// self-corrects it (both scans above run on every page). Deferring
				// publication until the root frontier's pagination fully drains would
				// close that window, but it also delays the very early-progress signal
				// this field exists for during a large, slow, multi-page bootstrap
				// (TestBootstrapStallCycleGuardPersistsAndFailsHard depends on the
				// eager value surfacing across repeatedly-retried, never-draining
				// cycles). Eager-and-self-correcting is the intentional tradeoff.
				s.state.BootstrapFilesTotal = page.TotalFiles
			}
		}
		entryStart := pageOffset
		if entryStart < 0 || entryStart > len(page.Entries) {
			s.logf("discarding invalid bootstrap page offset %d for page with %d entries", entryStart, len(page.Entries))
			entryStart = 0
			pageOffset = 0
		}
		entryEnd := len(page.Entries)
		fileEntriesThisChunk := 0
		remainingFileBudget := -1
		if s.bootstrapMaxFilesPerCycle > 0 {
			remainingFileBudget = s.bootstrapMaxFilesPerCycle - filesThisTraversal
			if remainingFileBudget <= 0 {
				if err := persistTraversal(0, true); err != nil {
					return err
				}
				return nil
			}
		}
		for i := entryStart; i < len(page.Entries); i++ {
			if !isMaterializableTreeEntryType(page.Entries[i].Type) {
				if strictCompleteGithubSource && page.Entries[i].Type != "dir" {
					return fmt.Errorf("complete-v1 github tree contains unsupported entry type %q at %s", page.Entries[i].Type, page.Entries[i].Path)
				}
				continue
			}
			if strictCompleteGithubSource &&
				(page.Entries[i].Type == remoteTypeFile || page.Entries[i].Type == remoteTypeSymlink) &&
				s.githubWorkingTreeRemotePathHasStaleHead(page.Entries[i].Path) {
				continue
			}
			if remainingFileBudget >= 0 && fileEntriesThisChunk >= remainingFileBudget {
				entryEnd = i
				break
			}
			if fileEntriesThisChunk >= bootstrapCheckpointFiles {
				entryEnd = i
				break
			}
			fileEntriesThisChunk++
		}
		pageComplete := entryEnd == len(page.Entries)
		filesThisPage := 0
		strictFilesThisChunk := 0
		readJobs := make([]bootstrapReadJob, 0, entryEnd-entryStart)
		for _, entry := range page.Entries[entryStart:entryEnd] {
			remotePath := normalizeRemotePath(entry.Path)
			metrics.entriesSeen++
			switch entry.Type {
			case "file", "symlink":
				metrics.filesSeen++
				if entry.Size > 0 {
					metrics.bytesSeen += entry.Size
				}
				// A live `.relayfile.acl` row inside the mounted subtree can
				// legitimately filter the caller's view below the manifest's
				// filesExpected count.
				if path.Base(remotePath) == relayfile.DirectoryPermissionMarkerFile &&
					len(traversalAclMarkers) < aclMarkerEvidenceLimit {
					traversalAclMarkers = append(traversalAclMarkers, remotePath)
					s.state.BootstrapAclMarkers = traversalAclMarkers
				}
			case "dir":
				metrics.directoriesSeen++
			}
			runtimeRoot := mountRuntimeRemoteRoot(remotePath)
			if runtimeRoot != "" {
				metrics.runtimeEntriesSeen++
				s.markBootstrapTotalUnavailable(runtimeRoot)
			}
			if !isUnderRemoteRoot(s.remoteRoot, remotePath) {
				continue
			}
			if strictCompleteGithubSource &&
				(entry.Type == remoteTypeFile || entry.Type == remoteTypeSymlink) &&
				s.githubWorkingTreeRemotePathHasStaleHead(remotePath) {
				continue
			}
			// Live markers are not manifest entries — counting them would
			// mask a missing snapshot file or force a false overcount.
			if strictCompleteGithubSource &&
				(entry.Type == remoteTypeFile || entry.Type == remoteTypeSymlink) &&
				runtimeRoot == "" &&
				path.Base(remotePath) != relayfile.DirectoryPermissionMarkerFile {
				strictFilesThisChunk++
			}
			if runtimeRoot != "" {
				if _, pruned := prunedRuntimeRoots[runtimeRoot]; !pruned {
					prunedRuntimeRoots[runtimeRoot] = struct{}{}
					metrics.runtimeSubtreesPruned++
					s.skipMountRuntimeRemotePath(runtimeRoot, conflicted)
				}
				continue
			}
			// Contract: lazy GitHub repos do not eagerly hydrate per-repo content at startup.
			if s.lazyRepos && isUnderLazyGithubRepoSubtree(s.remoteRoot, remotePath) {
				continue
			}
			if entry.Type == "dir" {
				if remoteDescendantDepth(currentDirectory, remotePath) >= fullTreeTraversalDepth {
					if _, exists := queuedDirectories[remotePath]; exists {
						continue
					}
					if s.state.BootstrapDirectoriesDiscovered >= maxDirectories {
						s.state.BootstrapBlockedPath = remotePath
						s.state.BootstrapDirectories = append([]string(nil), directories...)
						s.state.BootstrapCursor = cursor
						s.state.BootstrapPageOffset = pageOffset
						return &BootstrapTraversalLimitError{
							Path:                  remotePath,
							DirectoriesDiscovered: s.state.BootstrapDirectoriesDiscovered,
							Limit:                 maxDirectories,
						}
					}
					queuedDirectories[remotePath] = struct{}{}
					s.state.BootstrapDirectoriesDiscovered++
					directories = append(directories, remotePath)
				}
				continue
			}
			if !isMaterializableTreeEntryType(entry.Type) {
				if strictCompleteGithubSource {
					return fmt.Errorf("complete-v1 github tree contains unsupported entry type %q at %s", entry.Type, entry.Path)
				}
				continue
			}
			if revisionAdvances(maxObservedRevision, entry.Revision) {
				maxObservedRevision = entry.Revision
			}
			if tracked, ok := s.state.Files[remotePath]; ok && tracked.Denied {
				continue
			}
			// Defensive logging for cloud-side revision reuse: if the tree
			// entry surfaces a content hash that diverges from what we
			// tracked under the same revision, that's the production bug
			// signature. applyRemoteFile already re-hashes content and
			// overwrites local state when hashes diverge, so this is
			// purely diagnostic — treat as changed (i.e. re-fetch, which
			// the loop already does unconditionally).
			if entry.ContentHash != "" {
				if tracked, ok := s.state.Files[remotePath]; ok &&
					tracked.Revision == entry.Revision &&
					tracked.Hash != "" &&
					tracked.Hash != entry.ContentHash {
					s.logf("tree revision %s reused for %s with divergent content hash (tracked=%s remote=%s); refetching", entry.Revision, remotePath, tracked.Hash, entry.ContentHash)
				}
			}
			skipped, err := s.trySkipBootstrapRead(remotePath, entry)
			if err != nil {
				return err
			}
			if skipped {
				prog.touch()
				remotePaths[remotePath] = struct{}{}
				filesThisPage++
				continue
			}
			// Skip paths quarantined in a prior cycle due to a file/directory
			// name collision. Treat as present so the snapshot delete pass does
			// not remove any locally-mirrored copy. The quarantine is cleared by
			// markBootstrapComplete so a fixed adapter gets a clean slate.
			if detail, quarantined := s.state.QuarantinedPaths[remotePath]; quarantined {
				s.logf("skipping quarantined path %s (%s); fix is adapter-side", remotePath, detail)
				remotePaths[remotePath] = struct{}{}
				filesThisPage++
				continue
			}
			readJobs = append(readJobs, bootstrapReadJob{
				Index:      len(readJobs),
				RemotePath: remotePath,
				Size:       entry.Size,
				Entry:      entry,
			})
		}
		var readErr error
		s.runFullPullIO(func() {
			readErr = s.readBootstrapFilesEach(ctx, readJobs, prog, func(result bootstrapReadResult) error {
				// runFullPullIO releases mu for the whole read stream. Reacquire it
				// only while applying each result so state mutation and the existing
				// yieldFullPullStateLock scheduling point retain their lock contract.
				if s.fullPullActive {
					s.mu.Lock()
					defer s.mu.Unlock()
				}
				if result.Err != nil {
					// Context canceled/deadline exceeded — propagate; the cycle is
					// being torn down and the next one will resume from the cursor.
					if ctx.Err() != nil {
						return result.Err
					}
					var httpErr *HTTPError
					if errors.As(result.Err, &httpErr) {
						if httpErr.StatusCode == http.StatusForbidden {
							s.logf("skipping denied file: %s", result.RemotePath)
							if markErr := s.markReadDenied(result.RemotePath); markErr != nil {
								return markErr
							}
							filesThisPage++
							return nil
						}
						// Transient HTTP error (503, 429, etc.): stop the current
						// page immediately without advancing the cursor. On a full
						// bootstrap (startedFromEmpty) this guarantees the failing
						// path is retried next cycle rather than permanently skipped.
						// On a resumed traversal (startedFromEmpty=false) the cursor
						// already points past this page, so stopping here is still
						// safe — the delete pass is skipped on resumed cycles anyway.
						s.logf("transient error reading %s (status %d); aborting page without advancing cursor so it is retried next cycle: %v", result.RemotePath, httpErr.StatusCode, result.Err)
						transientBootstrapAbort = true
						// Preserve any previously-synced files processed on this page
						// before the abort so the delete pass (if it runs) does not
						// remove local copies that are still on the server.
						if _, prevSynced := s.state.Files[result.RemotePath]; prevSynced {
							remotePaths[result.RemotePath] = struct{}{}
						}
						return errBootstrapReadStop
					}
					return result.Err
				}
				if err := s.applyRemoteFile(result.RemotePath, result.File, conflicted); err != nil {
					return err
				}
				s.yieldFullPullStateLock()
				prog.touch()
				remotePaths[result.RemotePath] = struct{}{}
				filesThisPage++
				return nil
			})
		})
		if readErr != nil && !errors.Is(readErr, errBootstrapReadStop) {
			return readErr
		}
		// A transient read error stopped the page early. Do not advance the
		// cursor so the same page (including the failing path) is retried next
		// cycle. Save state up to the last successfully-committed cursor.
		if transientBootstrapAbort {
			// The page checkpoint intentionally does not advance when a transient
			// read fails. Do not add its successfully-applied prefix to the durable
			// progress counter either: the next cycle will revisit that prefix, and
			// counting it twice can make FilesSynced exceed the authoritative total.
			if err := persistTraversal(0, true); err != nil {
				return err
			}
			break
		}
		strictFilesSeen += strictFilesThisChunk
		if strictCompleteGithubSource {
			s.state.BootstrapStrictFilesSeen = strictFilesSeen
			s.state.BootstrapAclMarkers = traversalAclMarkers
		}
		pageOffset = entryEnd
		filesThisTraversal += fileEntriesThisChunk
		if !pageComplete {
			yielding := shouldYieldBootstrap()
			if err := persistTraversal(filesThisPage, yielding); err != nil {
				return err
			}
			if yielding {
				s.logf("bootstrap file budget reached (%d files this cycle, max %d); yielding at entry %d of the current server page", filesThisTraversal, s.bootstrapMaxFilesPerCycle, pageOffset)
				return nil
			}
			// Logged at a coarser cadence than the checkpoint itself: a
			// 1000-entry page persists a checkpoint every bootstrapCheckpointFiles
			// (32) but only needs a periodic progress line, not one per chunk.
			if pageOffset%(bootstrapCheckpointFiles*8) == 0 {
				s.logf("bootstrap page checkpoint persisted at entry %d after %d files this cycle; continuing current server page", pageOffset, filesThisTraversal)
			}
			continue
		}
		pageLoaded = false
		pageOffset = 0
		if page.NextCursor != nil && *page.NextCursor != "" {
			cursor = *page.NextCursor
			if err := persistTraversal(filesThisPage, true); err != nil {
				return err
			}
			if shouldYieldBootstrap() {
				s.logf("bootstrap file budget reached (%d files this cycle, max %d); yielding and resuming from persisted cursor on the next cycle", filesThisTraversal, s.bootstrapMaxFilesPerCycle)
				return nil
			}
			continue
		}
		// This directory is exhausted. Persist the remaining queue before
		// requesting its next member so cancellation resumes at a directory
		// boundary instead of restarting the root.
		directories = directories[1:]
		cursor = ""
		if len(directories) > 0 {
			if err := persistTraversal(filesThisPage, true); err != nil {
				return err
			}
			if shouldYieldBootstrap() {
				s.logf("bootstrap file budget reached (%d files this cycle, max %d); yielding and resuming from persisted directory queue on the next cycle", filesThisTraversal, s.bootstrapMaxFilesPerCycle)
				return nil
			}
			continue
		}
		metrics.traversalComplete = true
	}

	// A transient read error stopped the page scan early. Bootstrap is not
	// complete; the cursor is left at the page boundary so the next cycle
	// retries the failing paths. Skip the delete pass entirely.
	if transientBootstrapAbort {
		s.logf("bootstrap paused due to transient read error(s); will resume from last cursor next cycle")
		return nil
	}

	// A drained cursor only proves enumeration ended. With no files, a source
	// mount has no evidence that its upstream tree was ever materialized. A
	// positive server total independently proves an empty listing is incomplete.
	// A resumed final page may legitimately contain no files after earlier
	// cycles mirrored the prefix, and pruned/lazy totals are not comparable.
	aclFilteredUndercount := false
	if strictCompleteGithubSource && strictFilesSeen != expectedFiles {
		countErr := fmt.Errorf("complete-v1 github tree verification failed: listed %d files, manifest expected %d", strictFilesSeen, expectedFiles)
		if strictFilesSeen > expectedFiles {
			return countErr
		}
		// An undercount is only legitimate when workspace ACL markers can hide
		// part of the caller's view — every listed file was still verified
		// against the snapshot above.
		aclMayFilter, aclErr := s.workspaceAclMayFilterView(ctx, s.githubWorkingTree.ContentsRoot, traversalAclMarkers)
		if aclErr != nil {
			return fmt.Errorf("%w; acl marker probe failed: %v", countErr, aclErr)
		}
		if !aclMayFilter {
			return countErr
		}
		aclFilteredUndercount = true
		s.logf("complete-v1 github tree listed %d of %d manifest files; workspace ACL markers filter this caller's view", strictFilesSeen, expectedFiles)
	}
	if len(remotePaths) == 0 && (startedFromEmpty || s.state.BootstrapFilesSynced == 0) && !s.lazyRepos && !aclFilteredUndercount && !(strictCompleteGithubSource && expectedFiles == 0) {
		if s.state.BootstrapFilesTotalUnavailable {
			expectedFiles = 0
		}
		if s.githubWorkingTree != nil || expectedFiles > 0 {
			return &EmptyRemoteTreeError{Path: s.remoteRoot, ExpectedFiles: expectedFiles}
		}
	}

	// Resumed/partial traversal safety: only run the authoritative
	// snapshot delete pass when this process traversed the ENTIRE tree
	// (started from the root with an empty directory queue). If the
	// traversal began from a persisted directory/cursor boundary, remotePaths only
	// covers the tail of the tree, so deleting "everything not in
	// remotePaths" would wipe the already-mirrored prefix — exactly the
	// #164/#165 clobber failure mode. Skip the delete pass this cycle;
	// the next full cycle (fresh empty-cursor traversal) does the
	// authoritative delete.
	if !startedFromEmpty {
		s.logf("skipping snapshot delete pass: bootstrap resumed from a persisted cursor so the fresh listing is partial; deferring deletes to the next full cycle")
		// Bootstrap is now complete (we reached the end of the tree),
		// just not authoritative for deletes this cycle.
		s.markBootstrapComplete()
		return nil
	}

	// Circuit breaker: a cloud OOM / 5xx storm can return a successful but
	// empty or drastically truncated tree. Treating that as authoritative
	// would delete every locally-mirrored file. If we have a meaningful
	// amount of tracked state but the fresh listing came back empty (or
	// shrank past the safety ratio), skip the delete pass and leave local
	// state intact — the next healthy cycle will reconcile correctly.
	if s.snapshotDeleteUnsafe(len(remotePaths)) {
		s.state.Counters.SnapshotDeleteBlocked++
		s.logf("skipping snapshot delete pass: fresh remote tree has %d files but %d are tracked locally (suspected partial/empty cloud listing); preserving local state", len(remotePaths), len(s.state.Files))
		return nil
	}

	if err := s.applyRemoteSnapshotDeletesRev(remotePaths, conflicted, maxObservedRevision); err != nil {
		return err
	}
	s.fullPullAuthoritative = true
	s.markBootstrapComplete()
	return nil
}

func isInvalidTreeCursorError(err error) bool {
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadRequest {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(httpErr.Code))
	message := strings.ToLower(strings.TrimSpace(httpErr.Message))
	return code == "invalid_cursor" || code == "invalid_tree_cursor" ||
		(code == "bad_request" && strings.Contains(message, "invalid tree cursor"))
}

type fullTreeTraversalMetrics struct {
	startedAt             time.Time
	listCalls             int
	entriesSeen           int
	filesSeen             int
	directoriesSeen       int
	bytesSeen             int64
	runtimeEntriesSeen    int
	runtimeSubtreesPruned int
	traversalComplete     bool
}

type bootstrapReadJob struct {
	Index          int
	RemotePath     string
	Size           int64
	ForcePointRead bool
	Entry          TreeEntry
}

type bootstrapReadResult struct {
	Index      int
	RemotePath string
	File       RemoteFile
	Err        error
}

var errBootstrapReadStop = errors.New("bootstrap read stopped after transient error")

func (s *Syncer) trySkipBootstrapRead(remotePath string, entry TreeEntry) (bool, error) {
	if strings.TrimSpace(entry.ContentHash) == "" {
		return false, nil
	}
	tracked, ok := s.state.Files[remotePath]
	if ok {
		if tracked.Dirty || tracked.Denied {
			return false, nil
		}
	}
	localPath, err := s.remoteToLocalPath(remotePath)
	if err != nil {
		return false, nil
	}
	if err := s.assertNotMountRoot(localPath); err != nil {
		s.logf("skipping local hash probe for %s: %v", remotePath, err)
		return false, nil
	}
	snapshot, err := s.readLocalSnapshot(localPath, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		s.logf("local hash probe failed for %s (%s): %v", remotePath, localPath, err)
		return false, nil
	}
	if snapshot.Hash != entry.ContentHash || normalizeRemoteType(snapshot.Type) != normalizeRemoteType(entry.Type) ||
		(isSymlinkType(entry.Type) && snapshot.Target != entry.Target) ||
		(entry.Mode != 0 && snapshot.Mode != entry.Mode) {
		return false, nil
	}
	canWrite := s.canWritePath(remotePath)
	if err := s.applyLocalPermissionsForMode(localPath, canWrite, entry.Mode); err != nil {
		if s.skipPathLocalMaterializationError(remotePath, "permission update", err) {
			return true, nil
		}
		return false, err
	}
	s.state.Files[remotePath] = trackedFile{
		Revision:          entry.Revision,
		ContentType:       snapshot.ContentType,
		Type:              normalizeRemoteType(entry.Type),
		Target:            entry.Target,
		Mode:              entry.Mode,
		Hash:              snapshot.Hash,
		Dirty:             false,
		LocalRelativePath: tracked.LocalRelativePath,
		Denied:            false,
		ReadOnly:          !canWrite,
	}
	s.clearSkippedMaterialization(remotePath)
	return true, nil
}

func (s *Syncer) readBootstrapFiles(ctx context.Context, jobs []bootstrapReadJob, prog bootstrapProgress) []bootstrapReadResult {
	if len(jobs) == 0 {
		return nil
	}
	results := make([]bootstrapReadResult, 0, len(jobs))
	_ = s.readBootstrapFilesEach(ctx, jobs, prog, func(result bootstrapReadResult) error {
		results = append(results, result)
		return nil
	})
	sort.Slice(results, func(i, j int) bool { return results[i].Index < results[j].Index })
	return results
}

// cachedBootstrapFile materializes a bootstrap job from the local
// content-addressed store when the authorizing tree entry names a hash the
// store already holds. The store holds bytes only; every piece of path
// metadata comes from this mount's own tree entry.
func (s *Syncer) cachedBootstrapFile(job bootstrapReadJob) (RemoteFile, bool) {
	cached, ok := s.objectCache.get(job.Entry.ContentHash, job.Entry.Encoding)
	if !ok {
		return RemoteFile{}, false
	}
	cached.Path, cached.Revision = job.RemotePath, job.Entry.Revision
	cached.Type, cached.Target, cached.Mode = job.Entry.Type, job.Entry.Target, job.Entry.Mode
	return cached, true
}

// readBootstrapFilesEach dispatches bulk reads and oversized point reads in
// index order. Oversized point reads are each passed as a singleton, so their
// response body is released before the next oversized read begins. The
// compatibility/individual path retains its bounded read set until all reads
// complete; callers that need incremental oversized reads stay on the bulk
// path above.
func (s *Syncer) readBootstrapFilesEach(ctx context.Context, jobs []bootstrapReadJob, prog bootstrapProgress, handle func(bootstrapReadResult) error) error {
	if len(jobs) == 0 {
		return nil
	}
	remaining := make([]bootstrapReadJob, 0, len(jobs))
	for _, job := range jobs {
		cached, ok := s.cachedBootstrapFile(job)
		if !ok {
			remaining = append(remaining, job)
			continue
		}
		prog.touch()
		if err := handle(bootstrapReadResult{Index: job.Index, RemotePath: job.RemotePath, File: cached}); err != nil {
			return err
		}
	}
	jobs = remaining
	if len(jobs) == 0 {
		return nil
	}
	// Keep the watchdog progress hook on both bulk and compatibility paths.
	// Once a server has returned 501, future cycles dispatch directly to the
	// individual reader and must still refresh liveness while a body streams.
	ctx = withResponseProgress(ctx, prog.touch)
	if client, ok := s.client.(bulkReadClient); ok && !s.bulkReadUnsupported.Load() {
		return s.readBootstrapFilesBulkEach(ctx, client, jobs, prog, handle)
	}
	return s.readBootstrapFilesIndividuallyEach(ctx, jobs, prog, handle)
}

func (s *Syncer) readBootstrapFilesBulkEach(ctx context.Context, client bulkReadClient, jobs []bootstrapReadJob, prog bootstrapProgress, handle func(bootstrapReadResult) error) error {
	ctx = withResponseProgress(ctx, prog.touch)
	var unsupported *bulkReadUnsupportedError
	var executeBatch func(batch, remaining []bootstrapReadJob) error
	executeBatch = func(batch, remaining []bootstrapReadJob) error {
		if len(batch) == 1 && (batch[0].ForcePointRead || batch[0].Size > defaultBulkReadMaxBytes || len(normalizeRemotePath(batch[0].RemotePath)) > defaultBulkReadMaxPathBytes) {
			// Bulk requests deliberately exclude oversized bodies; keep the
			// singleton point-read path so its response can be released before
			// the next segment is dispatched.
			return s.readBootstrapFilesIndividuallyEach(ctx, batch, prog, handle)
		}
		paths := make([]string, len(batch))
		for index, job := range batch {
			paths[index] = job.RemotePath
		}
		var response BulkReadResponse
		err := fullPullReadGate.do(ctx, func() error {
			var readErr error
			response, readErr = client.ReadFilesBulk(ctx, s.workspace, paths)
			return readErr
		})
		if err != nil {
			if isBulkReadUnsupported(err) {
				unsupported = &bulkReadUnsupportedError{remaining: append([]bootstrapReadJob(nil), remaining...)}
				return unsupported
			}
			if isBulkReadResponseTooLarge(err) {
				if len(batch) == 1 {
					// A singleton can still exceed the bulk response wire budget
					// because JSON escaping expands its body. Use the bounded point
					// read path as the final fallback.
					return s.readBootstrapFilesIndividuallyEach(ctx, batch, prog, handle)
				}
				midpoint := len(batch) / 2
				if splitErr := executeBatch(batch[:midpoint], remaining); splitErr != nil {
					return splitErr
				}
				return executeBatch(batch[midpoint:], remaining[midpoint:])
			}
			for _, job := range batch {
				if callbackErr := handle(bootstrapReadResult{Index: job.Index, RemotePath: job.RemotePath, Err: err}); callbackErr != nil {
					return callbackErr
				}
			}
			return nil
		}
		if err := validateBulkReadResponse(paths, response); err != nil {
			for _, job := range batch {
				if callbackErr := handle(bootstrapReadResult{Index: job.Index, RemotePath: job.RemotePath, Err: err}); callbackErr != nil {
					return callbackErr
				}
			}
			return nil
		}
		for index, result := range response.Files {
			job := batch[index]
			if result.Error != nil {
				if callbackErr := handle(bootstrapReadResult{
					Index:      job.Index,
					RemotePath: job.RemotePath,
					Err: &HTTPError{
						StatusCode: result.Error.Status,
						Code:       result.Error.Code,
						Message:    result.Error.Message,
					},
				}); callbackErr != nil {
					return callbackErr
				}
				continue
			}
			prog.touch()
			file := RemoteFile{
				Path: result.Path, Type: result.Type, Target: result.Target, Mode: result.Mode,
				Revision: result.Revision, ContentType: result.ContentType, Content: result.Content,
				Encoding: result.Encoding, ContentHash: result.ContentHash,
			}
			s.objectCache.put(file)
			if callbackErr := handle(bootstrapReadResult{
				Index:      job.Index,
				RemotePath: job.RemotePath,
				File:       file,
			}); callbackErr != nil {
				return callbackErr
			}
		}
		return nil
	}
	err := s.readBootstrapFilesSegmentedEach(ctx, jobs, executeBatch)
	if unsupported != nil && errors.Is(err, unsupported) {
		s.bulkReadUnsupported.Store(true)
		return s.readBootstrapFilesIndividuallyEach(ctx, unsupported.remaining, prog, handle)
	}
	return err
}

type bulkReadUnsupportedError struct {
	remaining []bootstrapReadJob
}

func (e *bulkReadUnsupportedError) Error() string { return "bulk read unsupported" }

// readBootstrapFilesSegmentedEach keeps the original job order while splitting
// normal files into bounded batches and isolating oversized files. The batch
// executor receives the current batch and all jobs that have not yet run so a
// caller can switch implementations without rereading completed jobs.
func (s *Syncer) readBootstrapFilesSegmentedEach(ctx context.Context, jobs []bootstrapReadJob, execute func(batch, remaining []bootstrapReadJob) error) error {
	orderedJobs := append([]bootstrapReadJob(nil), jobs...)
	sort.SliceStable(orderedJobs, func(i, j int) bool { return orderedJobs[i].Index < orderedJobs[j].Index })
	for jobIndex := 0; jobIndex < len(orderedJobs); {
		if orderedJobs[jobIndex].Size > defaultBulkReadMaxBytes {
			if err := execute(orderedJobs[jobIndex:jobIndex+1], orderedJobs[jobIndex:]); err != nil {
				return err
			}
			jobIndex++
			continue
		}
		segmentStart := jobIndex
		for jobIndex < len(orderedJobs) && orderedJobs[jobIndex].Size <= defaultBulkReadMaxBytes {
			jobIndex++
		}
		batchOffset := 0
		for _, batch := range chunkBootstrapReadJobs(orderedJobs[segmentStart:jobIndex]) {
			if err := execute(batch, orderedJobs[segmentStart+batchOffset:]); err != nil {
				return err
			}
			batchOffset += len(batch)
		}
	}
	return nil
}

func chunkBootstrapReadJobs(jobs []bootstrapReadJob) [][]bootstrapReadJob {
	var batches [][]bootstrapReadJob
	current := make([]bootstrapReadJob, 0, defaultBulkReadMaxFiles)
	var declaredBytes int64
	seenPaths := make(map[string]struct{}, len(jobs))
	for _, job := range jobs {
		path := normalizeRemotePath(job.RemotePath)
		_, duplicatePath := seenPaths[path]
		seenPaths[path] = struct{}{}
		if len(path) > defaultBulkReadMaxPathBytes || duplicatePath {
			job.ForcePointRead = true
			if len(current) > 0 {
				batches = append(batches, current)
				current = make([]bootstrapReadJob, 0, defaultBulkReadMaxFiles)
				declaredBytes = 0
			}
			batches = append(batches, []bootstrapReadJob{job})
			continue
		}
		size := job.Size
		if size < 0 {
			size = 0
		}
		requestSize := bulkReadRequestSize(current, job.RemotePath)
		pathBytes := bulkReadPathBytes(current, job.RemotePath)
		if len(current) > 0 && (len(current) >= defaultBulkReadMaxFiles || size > defaultBulkReadMaxBytes-declaredBytes || requestSize > defaultBulkReadMaxRequestBytes || pathBytes > defaultBulkReadMaxPathsBytes) {
			batches = append(batches, current)
			current = make([]bootstrapReadJob, 0, defaultBulkReadMaxFiles)
			declaredBytes = 0
		}
		current = append(current, job)
		declaredBytes += size
	}
	if len(current) > 0 {
		batches = append(batches, current)
	}
	return batches
}

func bulkReadRequestSize(paths []bootstrapReadJob, nextPath string) int64 {
	allPaths := make([]string, 0, len(paths)+1)
	for _, job := range paths {
		allPaths = append(allPaths, normalizeRemotePath(job.RemotePath))
	}
	allPaths = append(allPaths, normalizeRemotePath(nextPath))
	body := struct {
		Paths []string `json:"paths"`
	}{Paths: allPaths}
	data, err := json.Marshal(body)
	if err != nil {
		return defaultBulkReadMaxRequestBytes + 1
	}
	return int64(len(data))
}

func bulkReadPathBytes(paths []bootstrapReadJob, nextPath string) int {
	total := len(normalizeRemotePath(nextPath))
	for _, job := range paths {
		total += len(normalizeRemotePath(job.RemotePath))
	}
	return total
}

func isBulkReadUnsupported(err error) bool {
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	switch httpErr.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

func isBulkReadResponseTooLarge(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) &&
		httpErr.StatusCode == http.StatusRequestEntityTooLarge &&
		httpErr.Code == "bulk_read_response_too_large"
}

func (s *Syncer) readBootstrapFilesIndividuallyEach(ctx context.Context, jobs []bootstrapReadJob, prog bootstrapProgress, handle func(bootstrapReadResult) error) error {
	return s.readBootstrapFilesSegmentedEach(ctx, jobs, func(batch, _ []bootstrapReadJob) error {
		return s.readBootstrapFilesIndividuallyBatchEach(ctx, batch, prog, handle)
	})
}

func (s *Syncer) readBootstrapFilesIndividuallyBatchEach(ctx context.Context, jobs []bootstrapReadJob, prog bootstrapProgress, handle func(bootstrapReadResult) error) error {
	workers := bootstrapReadWorkers()
	if workers > len(jobs) {
		workers = len(jobs)
	}
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobCh := make(chan bootstrapReadJob, len(jobs))
	for _, job := range jobs {
		jobCh <- job
	}
	close(jobCh)

	resultCh := make(chan bootstrapReadResult, len(jobs))
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobCh {
				if cached, ok := s.cachedBootstrapFile(job); ok {
					prog.touch()
					resultCh <- bootstrapReadResult{Index: job.Index, RemotePath: job.RemotePath, File: cached}
					continue
				}
				var file RemoteFile
				err := fullPullReadGate.do(readCtx, func() error {
					var readErr error
					file, readErr = s.client.ReadFile(readCtx, s.workspace, job.RemotePath)
					return readErr
				})
				if err == nil {
					s.objectCache.put(file)
					prog.touch()
				}
				resultCh <- bootstrapReadResult{
					Index:      job.Index,
					RemotePath: job.RemotePath,
					File:       file,
					Err:        err,
				}
			}
		}()
	}
	wg.Wait()
	close(resultCh)

	var handleErr error
	results := make([]bootstrapReadResult, 0, len(jobs))
	for result := range resultCh {
		results = append(results, result)
	}
	sort.SliceStable(results, func(i, j int) bool { return results[i].Index < results[j].Index })
	for _, result := range results {
		if handleErr = handle(result); handleErr != nil {
			break
		}
	}
	return handleErr
}

func bootstrapReadWorkers() int {
	raw := strings.TrimSpace(os.Getenv("RELAYFILE_BOOTSTRAP_READ_CONCURRENCY"))
	if raw == "" {
		return defaultBootstrapReadWorkers
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return defaultBootstrapReadWorkers
	}
	if v > 4 {
		return 4
	}
	return v
}

// markBootstrapComplete records that a full-tree (or export) pull has
// fully mirrored the remote at least once. Completion is set ONLY here
// (and the export path) — never in markSyncSuccess — so the fast-path
// gate (Step 5) cannot be satisfied by a partial pull.
func (s *Syncer) markBootstrapComplete() {
	s.state.BootstrapComplete = true
	s.state.BootstrapDirectories = nil
	s.state.BootstrapCursor = ""
	s.state.BootstrapPageOffset = 0
	s.state.BootstrapStartedAt = ""
	s.state.BootstrapFilesSynced = 0
	s.state.BootstrapStrictFilesSeen = 0
	s.state.BootstrapAclMarkers = nil
	s.state.BootstrapFilesTotal = 0
	s.state.BootstrapFilesTotalUnavailable = false
	s.state.BootstrapStallCycles = 0
	s.state.BootstrapDirectoriesDiscovered = 0
	s.state.BootstrapBlockedPath = ""
	// Clear persisted quarantine so a fixed adapter gets a clean slate.
	s.state.QuarantinedPaths = nil
	s.clearAllIncrementalReadNotReady()
	s.state.PendingFullReconcile = false
	// One-shot escape hatch / clobber-remnant recovery: after a single
	// successful full reconcile, clear the in-memory force flag so
	// subsequent cycles can use the fast-path again.
	s.forceFullReconcile = false
}

// bootstrapCheckpointAdvanced reports whether this cycle moved the persisted
// resumable traversal checkpoint. Directory queue and page-offset changes
// matter just as much as a page cursor change: bounded-depth traversals can
// finish a directory and begin the next one with an empty page cursor.
func (s *Syncer) bootstrapCheckpointAdvanced(previousCursor string, previousDirectories []string, previousPageOffset int) bool {
	if strings.TrimSpace(s.state.BootstrapCursor) != strings.TrimSpace(previousCursor) {
		return true
	}
	if s.state.BootstrapPageOffset != previousPageOffset {
		return true
	}
	if len(s.state.BootstrapDirectories) != len(previousDirectories) {
		return true
	}
	for i, directory := range s.state.BootstrapDirectories {
		if directory != previousDirectories[i] {
			return true
		}
	}
	return false
}

// recordBootstrapCycle updates the persisted bootstrap stall guard after a
// bootstrap attempt. It resets only when the traversal checkpoint advances or
// completes, so retries across process restarts cannot spin forever at the
// same cursor. At the configured limit it returns a typed hard failure and
// intentionally leaves BootstrapComplete false.
func (s *Syncer) recordBootstrapCycle(previousCursor string, previousDirectories []string, previousPageOffset int, cause error) error {
	if s.state.BootstrapComplete {
		s.state.BootstrapStallCycles = 0
		s.state.BootstrapBlockedPath = ""
		return nil
	}
	if s.bootstrapCheckpointAdvanced(previousCursor, previousDirectories, previousPageOffset) {
		s.state.BootstrapStallCycles = 0
		if !IsBootstrapTerminalError(cause) {
			s.state.BootstrapBlockedPath = ""
		}
		return nil
	}
	// Root-context cancellation means this runner is intentionally stopping,
	// not that the remote checkpoint has made a retryable failed attempt. Keep
	// the persisted count intact so shutdown/restart does not consume a stall
	// budget. A deadline remains a real failed attempt and continues below.
	if errors.Is(cause, context.Canceled) {
		return nil
	}
	s.state.BootstrapStallCycles++
	limit := s.bootstrapStallCycles
	if limit <= 0 {
		limit = defaultBootstrapStallCycles
	}
	if s.state.BootstrapStallCycles < limit {
		return nil
	}
	return &BootstrapStalledError{
		Cycles:             s.state.BootstrapStallCycles,
		Limit:              limit,
		Path:               s.bootstrapCurrentPath(),
		Cursor:             strings.TrimSpace(s.state.BootstrapCursor),
		PageOffset:         s.state.BootstrapPageOffset,
		DirectoriesPending: len(s.state.BootstrapDirectories),
		Cause:              cause,
	}
}

func (s *Syncer) bootstrapCurrentPath() string {
	if blocked := strings.TrimSpace(s.state.BootstrapBlockedPath); blocked != "" {
		return normalizeRemotePath(blocked)
	}
	if len(s.state.BootstrapDirectories) > 0 {
		return normalizeRemotePath(s.state.BootstrapDirectories[0])
	}
	return s.remoteRoot
}

// snapshotDeleteUnsafe reports whether running snapshot-driven deletes is
// unsafe given how many files the fresh remote listing returned versus how
// many we currently track. It guards against a degraded cloud response
// (empty or drastically truncated tree) wiping the local mirror.
func (s *Syncer) snapshotDeleteUnsafe(remoteCount int) bool {
	tracked := s.reconcilableTrackedFileCount()
	if tracked == 0 {
		return false
	}
	// Empty fresh listing while we track files is the classic OOM/500
	// signature — never delete on that basis.
	if remoteCount == 0 {
		return true
	}
	// Configurable floor for "drastic shrink". By default, refuse the
	// delete pass if the fresh listing dropped to less than 50% of tracked
	// files while tracking a non-trivial number of files.
	const minTrackedForRatioCheck = 10
	ratio := snapshotDeleteMinRatio()
	if tracked >= minTrackedForRatioCheck && float64(remoteCount) < float64(tracked)*ratio {
		return true
	}
	return false
}

func (s *Syncer) reconcilableTrackedFileCount() int {
	tracked := 0
	for _, file := range s.state.Files {
		// Keep this baseline aligned with applyRemoteDelete: these states
		// do not result in snapshot-driven local deletes, so they should
		// not make a filtered remotePaths listing look unsafe.
		if file.Denied || file.WriteDenied || file.Dirty {
			continue
		}
		tracked++
	}
	return tracked
}

// snapshotDeleteMinRatio is the minimum fraction of tracked files the fresh
// remote listing must contain before snapshot deletes are allowed. Tunable
// via RELAYFILE_SNAPSHOT_DELETE_MIN_RATIO (clamped to (0,1]); defaults to 0.5.
func snapshotDeleteMinRatio() float64 {
	const def = 0.5
	raw := strings.TrimSpace(os.Getenv("RELAYFILE_SNAPSHOT_DELETE_MIN_RATIO"))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v <= 0 || v > 1 {
		return def
	}
	return v
}

// recordCloudFailure feeds the cloud-error circuit when a remote call
// returns a 5xx, gateway timeout, or transport-level reset. Non-failure
// errors (e.g. 404 not found, 401 unauthorized, 4xx contract violations)
// do NOT count — they indicate logical state, not a cloud outage.
func (s *Syncer) recordCloudFailure(err error) {
	if s.circuit == nil || err == nil {
		return
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		if IsCloudFailureStatus(httpErr.StatusCode) {
			if s.circuit.RecordFailure() {
				s.logf("cloud-error circuit breaker opened: %d failures within window", s.circuit.Snapshot().Failures)
			}
		}
		return
	}
	if IsCloudFailureError(err) {
		if s.circuit.RecordFailure() {
			s.logf("cloud-error circuit breaker opened: transport failure %v", err)
		}
	}
}

// recordCloudSuccess feeds the breaker on a successful remote call.
func (s *Syncer) recordCloudSuccess() {
	if s.circuit == nil {
		return
	}
	s.circuit.RecordSuccess()
}

// defaultMaxWritebackBytes caps the decoded size of a local file eligible for
// writeback. The live repository contract supports binaries through 64 MiB;
// request chunking below accounts for base64/JSON expansion on the wire.
const defaultMaxWritebackBytes int64 = 64 << 20

// defaultMaxWritebackBatchBytes caps the serialized /fs/bulk request body.
// Keep ordinary batches below the Cloud Worker 10 MiB JSON body limit.
// Individual large files use raw streaming rather than base64 JSON.
const defaultMaxWritebackBatchBytes int64 = 8 << 20

// maxWritebackBytes returns the writeback body size cap in bytes.
// Configurable via RELAYFILE_MAX_WRITEBACK_BYTES (positive integer).
// A value of 0 or a negative override disables the cap.
func maxWritebackBytes() int64 {
	raw := strings.TrimSpace(os.Getenv("RELAYFILE_MAX_WRITEBACK_BYTES"))
	if raw == "" {
		return defaultMaxWritebackBytes
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return defaultMaxWritebackBytes
	}
	if v <= 0 {
		return 0
	}
	return v
}

func maxWritebackBatchBytes() int64 {
	raw := strings.TrimSpace(os.Getenv("RELAYFILE_MAX_WRITEBACK_BATCH_BYTES"))
	if raw == "" {
		return defaultMaxWritebackBatchBytes
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return defaultMaxWritebackBatchBytes
	}
	if v <= 0 {
		return 0
	}
	return v
}

func (s *Syncer) applyRemoteSnapshot(remoteFiles map[string]RemoteFile, conflicted map[string]struct{}) error {
	remotePaths := make([]string, 0, len(remoteFiles))
	for remotePath := range remoteFiles {
		remotePaths = append(remotePaths, remotePath)
	}
	sort.Strings(remotePaths)

	for _, remotePath := range remotePaths {
		if err := s.applyRemoteFile(remotePath, remoteFiles[remotePath], conflicted); err != nil {
			return err
		}
	}
	if err := s.materializeProviderLayouts(remoteFiles); err != nil {
		return err
	}

	statePaths := make([]string, 0, len(s.state.Files))
	for remotePath := range s.state.Files {
		statePaths = append(statePaths, remotePath)
	}
	sort.Strings(statePaths)
	for _, remotePath := range statePaths {
		if _, ok := remoteFiles[remotePath]; ok {
			continue
		}
		if err := s.applyRemoteDelete(remotePath, conflicted); err != nil {
			return err
		}
	}
	return nil
}

func (s *Syncer) applyRemoteSnapshotDeletes(remotePaths map[string]struct{}, conflicted map[string]struct{}) error {
	return s.applyRemoteSnapshotDeletesRev(remotePaths, conflicted, "")
}

// applyRemoteSnapshotDeletesRev is the revision-gated, tombstone-protected
// snapshot delete pass. observedRevision is the maximum revision seen
// across the fresh listing (empty string means "unknown / no advancement
// signal" — destructive deletes are then refused even after tombstone
// confirmation).
//
// Protocol:
//  1. Refuse the destructive pass entirely when the cloud-error circuit
//     is open (read-only mirror remains; the next healthy cycle catches
//     up). Layout materialization is still safe to run.
//  2. Treat the first complete bootstrap observation with no revision as a
//     non-destructive no-op. This lets the caller persist bootstrap completion
//     without creating or confirming tombstones.
//  3. Refuse when the observedRevision does not strictly advance past
//     state.LastAppliedRevision — an older or equal listing must not
//     authorize deletes.
//  4. For every tracked path missing from the fresh listing, write or
//     confirm a tombstone under .relay/pending-deletes. Only the second
//     consecutive confirmation actually deletes; the first observation
//     is recorded and skipped.
//  5. After the pass, prune tombstones for paths that have reappeared.
//  6. On a clean pass, advance state.LastAppliedRevision.
func (s *Syncer) applyRemoteSnapshotDeletesRev(remotePaths map[string]struct{}, conflicted map[string]struct{}, observedRevision string) error {
	if err := s.materializeProviderLayoutsFromPaths(remotePaths); err != nil {
		return err
	}

	// Circuit breaker: while open, refuse destructive ops entirely.
	if s.circuit != nil && s.circuit.IsOpen() {
		s.state.Counters.SnapshotDeleteBlocked++
		s.logf("snapshot delete pass refused: cloud-error circuit breaker is open; %d tracked files preserved", len(s.state.Files))
		return nil
	}

	// The first completed bootstrap traversal may legitimately have no
	// revision. Let the caller record that completion, but do not allow this
	// unversioned observation to enter tombstone creation or confirmation.
	// BootstrapComplete is persisted immediately after the successful
	// traversal, so later unversioned observations fall through to the normal
	// revision gate and are counted as blocked.
	if strings.TrimSpace(observedRevision) == "" &&
		strings.TrimSpace(s.state.LastAppliedRevision) == "" &&
		!s.state.BootstrapComplete {
		s.logf("snapshot delete pass skipped: first bootstrap observation has no revision; destructive reconciliation deferred")
		return nil
	}

	// Revision gate: refuse to act on a listing that does not strictly
	// advance the highest-applied revision.
	if !revisionAdvances(s.state.LastAppliedRevision, observedRevision) {
		s.state.Counters.SnapshotDeleteBlocked++
		s.logf("snapshot delete pass refused: observed revision %q does not advance past last applied %q",
			observedRevision, s.state.LastAppliedRevision)
		return nil
	}

	statePaths := make([]string, 0, len(s.state.Files))
	for remotePath := range s.state.Files {
		statePaths = append(statePaths, remotePath)
	}
	sort.Strings(statePaths)

	stillMissing := map[string]struct{}{}
	for _, remotePath := range statePaths {
		if _, ok := remotePaths[remotePath]; ok {
			s.yieldFullPullStateLock()
			continue
		}
		if s.fullPullPathTouchedByUpPath(remotePath) {
			// The snapshot predates this local write. Treat the up-path as the
			// authoritative observation for this cycle and do not even create a
			// first-pass tombstone from the stale absence.
			s.yieldFullPullStateLock()
			continue
		}
		stillMissing[remotePath] = struct{}{}
		allow, tErr := s.observePendingDelete(remotePath, observedRevision)
		if tErr != nil {
			s.logf("tombstone update failed for %s: %v", remotePath, tErr)
			s.yieldFullPullStateLock()
			continue
		}
		if !allow {
			// First observation (or aged-out reset) — record and skip.
			s.yieldFullPullStateLock()
			continue
		}
		if err := s.applyRemoteDelete(remotePath, conflicted); err != nil {
			return err
		}
		// Confirmed delete fired; clear the marker.
		s.removeTombstone(remotePath)
		delete(stillMissing, remotePath)
		s.yieldFullPullStateLock()
	}

	// Drop markers whose paths have reappeared.
	s.pruneStaleTombstones(stillMissing)

	// Advance the gate on a clean, non-empty observation.
	if observedRevision != "" {
		s.state.LastAppliedRevision = observedRevision
	}
	return nil
}

// revisionAdvances reports whether observed is strictly newer than last.
// Revisions in this codebase look like "rev_<int>" (see fakeClient) but
// real cloud revisions may be opaque; we compare numerically when both
// match the rev_<int> shape, and lexicographically otherwise. An empty
// observed is never an advancement. Bootstrap callers that need to accept a
// first unversioned observation must keep that exception local to their
// persisted bootstrap-completion gate; this generic predicate is also used by
// strict candidate ordering.
func revisionAdvances(last, observed string) bool {
	observed = strings.TrimSpace(observed)
	last = strings.TrimSpace(last)
	if observed == "" {
		return false
	}
	if last == "" {
		return true
	}
	if a, aOk := parseRevSeq(last); aOk {
		if b, bOk := parseRevSeq(observed); bOk {
			return b > a
		}
	}
	return observed > last
}

// parseRevSeq extracts the integer portion of a "rev_<int>" identifier.
func parseRevSeq(rev string) (int64, bool) {
	rev = strings.TrimSpace(rev)
	if !strings.HasPrefix(rev, "rev_") {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(rev, "rev_"), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func (s *Syncer) materializeProviderLayouts(remoteFiles map[string]RemoteFile) error {
	if s.layoutRegistrar == nil {
		return nil
	}

	remotePaths := make(map[string]struct{}, len(remoteFiles))
	for remotePath := range remoteFiles {
		remotePaths[remotePath] = struct{}{}
	}
	return s.materializeProviderLayoutsFromPaths(remotePaths)
}

func (s *Syncer) materializeProviderLayoutsFromPaths(remotePaths map[string]struct{}) error {
	if s.layoutRegistrar == nil {
		return nil
	}

	providerManifests := map[string]struct {
		resources map[string]struct{}
		aliases   map[string]struct{}
	}{}
	for remotePath := range remotePaths {
		provider, resource, alias, ok := providerLayoutPartsWithAlias(s.remoteRoot, remotePath)
		if !ok {
			continue
		}
		manifest := providerManifests[provider]
		if manifest.resources == nil {
			manifest.resources = map[string]struct{}{}
		}
		if resource != "" {
			manifest.resources[resource] = struct{}{}
		}
		if alias != "" {
			if manifest.aliases == nil {
				manifest.aliases = map[string]struct{}{}
			}
			manifest.aliases[alias] = struct{}{}
		}
		providerManifests[provider] = manifest
	}

	providers := make([]string, 0, len(providerManifests))
	for provider := range providerManifests {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	for _, provider := range providers {
		parts := providerManifests[provider]
		manifest := providerLayoutManifest(provider, parts.resources, parts.aliases)
		if err := s.layoutRegistrar.RegisterProviderLayout(provider, manifest); err != nil {
			return fmt.Errorf("register provider layout for %s: %w", provider, err)
		}
	}
	return nil
}

func (s *Syncer) ensureProviderLayout(provider string) error {
	if s.layoutRegistrar == nil {
		return nil
	}
	provider = strings.TrimSpace(provider)
	if provider == "" || isReservedProviderLayoutSegment(provider) {
		return nil
	}
	return s.layoutRegistrar.RegisterProviderLayout(provider, providerLayoutManifest(provider, nil, nil))
}

func providerLayoutManifest(provider string, resources map[string]struct{}, observedAliases map[string]struct{}) ProviderLayoutManifest {
	resourceNames := make([]string, 0, len(resources))
	for resource := range resources {
		resourceNames = append(resourceNames, resource)
	}
	sort.Strings(resourceNames)

	aliases := make(map[string]struct{}, len(observedAliases))
	for alias := range observedAliases {
		if isProviderLayoutAliasSegment(alias) {
			aliases[alias] = struct{}{}
		}
	}
	aliasNames := make([]string, 0, len(aliases))
	for alias := range aliases {
		aliasNames = append(aliasNames, alias)
	}
	sort.Strings(aliasNames)

	return ProviderLayoutManifest{
		Provider:      provider,
		Resources:     resourceNames,
		AliasSegments: aliasNames,
	}
}

func providerLayoutParts(remoteRoot, remotePath string) (provider, resource string, ok bool) {
	provider, resource, _, ok = providerLayoutPartsWithAlias(remoteRoot, remotePath)
	return provider, resource, ok
}

func providerLayoutPartsWithAlias(remoteRoot, remotePath string) (provider, resource, alias string, ok bool) {
	remoteRoot = normalizeRemotePath(remoteRoot)
	remotePath = normalizeRemotePath(remotePath)
	if !isUnderRemoteRoot(remoteRoot, remotePath) {
		return "", "", "", false
	}

	rel := strings.TrimPrefix(remotePath, remoteRoot)
	if remoteRoot == "/" {
		rel = strings.TrimPrefix(remotePath, "/")
	} else {
		rel = strings.TrimPrefix(rel, "/")
	}
	rel = strings.Trim(rel, "/")
	rootSegments := providerLayoutPathSegments(remoteRoot)
	relSegments := providerLayoutPathSegments(rel)
	if remoteRoot != "/" && len(rootSegments) > 0 {
		provider = strings.TrimSpace(rootSegments[0])
		if provider == "" || isReservedProviderLayoutSegment(provider) {
			return "", "", "", false
		}
		if len(rootSegments) > 1 {
			resource = providerLayoutRootResourceSegment(rootSegments[1:])
		}
		if resource == "" {
			resource = providerLayoutResourceSegment(relSegments)
		}
		alias = providerLayoutAliasSegment(append(rootSegments[1:], relSegments...))
		return provider, resource, alias, true
	}
	if len(relSegments) == 0 {
		return "", "", "", false
	}

	provider = strings.TrimSpace(relSegments[0])
	if provider == "" || isReservedProviderLayoutSegment(provider) {
		return "", "", "", false
	}
	resource = providerLayoutResourceSegment(relSegments[1:])
	alias = providerLayoutAliasSegment(relSegments[1:])
	return provider, resource, alias, true
}

func providerLayoutPathSegments(path string) []string {
	path = strings.Trim(path, "/")
	if path == "" {
		return nil
	}
	return strings.Split(path, "/")
}

func providerLayoutRootResourceSegment(segments []string) string {
	if len(segments) == 0 {
		return ""
	}
	return providerLayoutCleanResourceSegment(segments[0])
}

func providerLayoutResourceSegment(segments []string) string {
	if len(segments) < 2 {
		return ""
	}
	return providerLayoutCleanResourceSegment(segments[0])
}

func providerLayoutCleanResourceSegment(segment string) string {
	candidate := strings.TrimSpace(segment)
	if candidate == "" || isReservedProviderLayoutSegment(candidate) || isProviderLayoutAliasSegment(candidate) {
		return ""
	}
	return candidate
}

func providerLayoutAliasSegment(segments []string) string {
	for _, segment := range segments {
		candidate := strings.TrimSpace(segment)
		if isProviderLayoutAliasSegment(candidate) {
			return candidate
		}
	}
	return ""
}

func isReservedProviderLayoutSegment(segment string) bool {
	switch strings.TrimSpace(segment) {
	case "", ".relay", ".skills", "digests", "_index.json", "LAYOUT.md", ".relayfile-mount-state.json":
		return true
	default:
		return false
	}
}

func isProviderLayoutAliasSegment(segment string) bool {
	for _, alias := range providerLayoutAliasSegments {
		if segment == alias {
			return true
		}
	}
	return false
}

// isProviderLayoutAliasRemotePath reports whether remotePath lives under a
// provider layout alias index (by-state, by-id, by-title, ...). Those paths are
// derived index views: the emitter removes the alias entry when the underlying
// record changes state, but the events feed may still carry the now-dangling
// path. A read 404 on such a path means the event is stale, not slow — the
// alias mirror is reconstructable from the canonical record and the periodic
// full pull — so the cycle can skip it immediately instead of holding the
// events cursor for the full read-not-ready TTL.
func isProviderLayoutAliasRemotePath(remotePath string) bool {
	for _, segment := range strings.Split(strings.Trim(normalizeRemotePath(remotePath), "/"), "/") {
		if isProviderLayoutAliasSegment(segment) {
			return true
		}
	}
	return false
}

func (s *Syncer) pullRemoteIncremental(ctx context.Context, conflicted map[string]struct{}, cursor string) (string, error) {
	currentCursor := strings.TrimSpace(cursor)
	safeCursor := currentCursor
	madeProgress := false
	seenCursors := make(map[string]struct{})
	if currentCursor != "" {
		seenCursors[currentCursor] = struct{}{}
	}

	for {
		pageStartCursor := currentCursor
		feed, err := s.client.ListEvents(ctx, s.workspace, s.eventProvider, currentCursor, defaultIncrementalEventPageLimit)
		if err != nil {
			if madeProgress && errors.Is(err, context.DeadlineExceeded) {
				s.state.IncrementalBacklogDraining = true
				return safeCursor, nil
			}
			return safeCursor, err
		}
		nextCursor := ""
		if feed.NextCursor != nil {
			nextCursor = strings.TrimSpace(*feed.NextCursor)
		}
		hasMore := nextCursor != ""
		if hasMore {
			reason := "next cursor did not advance"
			if nextCursor != pageStartCursor {
				reason = "next cursor repeated a previous page"
			}
			if _, seen := seenCursors[nextCursor]; seen {
				return safeCursor, &MalformedPaginationError{
					Feed:       "events",
					Cursor:     pageStartCursor,
					NextCursor: nextCursor,
					Reason:     reason,
				}
			}
			seenCursors[nextCursor] = struct{}{}
		}
		changed := map[string]FilesystemEvent{}
		deleted := map[string]struct{}{}
		pageCursor := currentCursor
		pageLastEventAt := ""
		for _, event := range feed.Events {
			eventID := strings.TrimSpace(event.EventID)
			if eventID != "" {
				pageCursor = eventID
			}
			if ts := strings.TrimSpace(event.Timestamp); ts != "" {
				pageLastEventAt = ts
			}
			if event.Type == "sync.reconcile" {
				s.forceFullReconcile = true
				continue
			}
			remotePath := normalizeRemotePath(event.Path)
			if remotePath == "/" || !isUnderRemoteRoot(s.remoteRoot, remotePath) {
				continue
			}
			if s.skipMountRuntimeRemotePath(remotePath, conflicted) {
				continue
			}
			if tracked, ok := s.state.Files[remotePath]; ok && tracked.Denied {
				continue
			}
			switch event.Type {
			case "file.created", "file.updated":
				changed[remotePath] = event
				delete(deleted, remotePath)
				// Defensive cross-check against cloud-side revision reuse:
				// if cloud surfaces a content hash and it diverges from
				// what we have tracked under the same revision, force a
				// re-fetch even though the revision matches. Without this
				// check, a buggy cloud that reuses a revision identifier
				// for new content would leave the local file stale forever
				// because the standard rev-equality short-circuit would
				// hide the drift. The field is omitted on cloud versions
				// that have not yet been updated, in which case this
				// branch is a no-op.
				if event.ContentHash != "" {
					if tracked, ok := s.state.Files[remotePath]; ok &&
						tracked.Revision == event.Revision &&
						tracked.Hash != "" &&
						tracked.Hash != event.ContentHash {
						// Path is already in `changed` from the unconditional
						// add above for file.created/file.updated; this branch
						// exists purely to surface the rev-reuse anomaly in
						// logs so operators can spot the cloud-side bug.
						s.logf("revision %s reused for %s with divergent content hash (tracked=%s remote=%s); forcing re-fetch", event.Revision, remotePath, tracked.Hash, event.ContentHash)
					}
				}
			case "file.deleted":
				deleted[remotePath] = struct{}{}
				delete(changed, remotePath)
			}
		}
		checkpoint := s.incrementalCheckpointForPage(pageStartCursor, pageCursor)
		if err := s.applyIncrementalChanges(ctx, changed, deleted, conflicted, pageStartCursor, pageCursor, checkpoint); err != nil {
			return safeCursor, err
		}
		resumeCursor := strings.TrimSpace(pageCursor)
		if hasMore {
			resumeCursor = nextCursor
		}
		if strings.TrimSpace(pageCursor) != "" {
			currentCursor = strings.TrimSpace(pageCursor)
			safeCursor = currentCursor
		}
		if resumeCursor != "" {
			s.state.EventsCursor = advanceEventCursor(s.state.EventsCursor, resumeCursor)
			safeCursor = s.state.EventsCursor
			madeProgress = safeCursor != strings.TrimSpace(cursor)
		}
		s.state.IncrementalBacklogDraining = hasMore
		s.state.IncrementalCheckpoint = nil
		if pageLastEventAt != "" {
			s.state.LastEventAt = pageLastEventAt
		}
		if resumeCursor != "" {
			if err := s.saveState(); err != nil {
				return safeCursor, err
			}
		}
		if !hasMore {
			break
		}
		currentCursor = nextCursor
		if currentCursor != "" {
			safeCursor = currentCursor
		}
	}

	if safeCursor == "" {
		safeCursor = cursor
	}
	return safeCursor, nil
}

func (s *Syncer) incrementalCheckpointForPage(cursor, pageCursor string) incrementalCheckpoint {
	if s.state.IncrementalCheckpoint == nil {
		return incrementalCheckpoint{}
	}
	checkpoint := *s.state.IncrementalCheckpoint
	checkpoint.Cursor = strings.TrimSpace(checkpoint.Cursor)
	checkpoint.PageCursor = strings.TrimSpace(checkpoint.PageCursor)
	checkpoint.Phase = strings.TrimSpace(checkpoint.Phase)
	checkpoint.Path = normalizeRemotePath(checkpoint.Path)
	if checkpoint.Cursor != strings.TrimSpace(cursor) || checkpoint.PageCursor != strings.TrimSpace(pageCursor) {
		return incrementalCheckpoint{}
	}
	if checkpoint.Phase != "changed" && checkpoint.Phase != "deleted" {
		return incrementalCheckpoint{}
	}
	if checkpoint.Path == "/" || strings.TrimSpace(checkpoint.Path) == "" {
		return incrementalCheckpoint{}
	}
	return checkpoint
}

func (s *Syncer) applyIncrementalChanges(
	ctx context.Context,
	changed map[string]FilesystemEvent,
	deleted map[string]struct{},
	conflicted map[string]struct{},
	pageStartCursor, pageCursor string,
	checkpoint incrementalCheckpoint,
) error {
	changedPaths := make([]string, 0, len(changed))
	for remotePath := range changed {
		changedPaths = append(changedPaths, remotePath)
	}
	sort.Strings(changedPaths)
	reads := make([]incrementalRead, 0, len(changedPaths))
	for _, remotePath := range changedPaths {
		event := changed[remotePath]
		if checkpoint.Phase == "changed" && remotePath <= checkpoint.Path {
			continue
		}
		if checkpoint.Phase == "deleted" {
			continue
		}
		if conflicted != nil {
			if _, skip := conflicted[remotePath]; skip {
				reads = append(reads, incrementalRead{remotePath: remotePath, event: event, skip: true})
				continue
			}
		}
		skipped, err := s.trySkipIncrementalRead(remotePath, event)
		if err != nil {
			return err
		}
		if skipped {
			reads = append(reads, incrementalRead{remotePath: remotePath, event: event, skip: true, clearNotReady: true})
			continue
		}
		observedTracked, observedExists := s.state.Files[remotePath]
		reads = append(reads, incrementalRead{
			remotePath:      remotePath,
			event:           event,
			observedTracked: observedTracked,
			observedExists:  observedExists,
		})
	}

	// Only remote I/O runs concurrently and outside the reserved sync lock.
	// Results are still applied in lexical event order below, preserving the
	// durable page checkpoint and all existing conflict/error semantics.
	s.runReservedSyncIO(func() {
		s.readIncrementalFiles(ctx, reads)
	})
	for _, read := range reads {
		remotePath := read.remotePath
		if read.skip {
			if read.clearNotReady {
				s.clearIncrementalReadNotReady(remotePath)
			}
			s.markIncrementalCheckpoint(pageStartCursor, pageCursor, "changed", remotePath)
			continue
		}
		currentTracked, currentExists := s.state.Files[remotePath]
		if currentExists != read.observedExists || (currentExists && currentTracked != read.observedTracked) {
			s.logf("discarding stale incremental read for %s after tracked state advanced", remotePath)
			s.markIncrementalCheckpoint(pageStartCursor, pageCursor, "changed", remotePath)
			continue
		}
		file, err := read.file, read.err
		if err != nil {
			var httpErr *HTTPError
			if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
				// Operator escape hatch (`relayfile writeback skip-stuck`): drop
				// every unreadable event immediately, regardless of path shape
				// or TTL, until the optional max budget is exhausted. Once the
				// budget is hit, preserve the cursor so a follow-up run resumes
				// from here.
				if s.skipStuckMode {
					if s.skipStuckMax > 0 && s.skipStuckCount >= s.skipStuckMax {
						s.logf("skip-stuck: reached max=%d skipped events; preserving events cursor for next run", s.skipStuckMax)
						return &IncrementalReadNotReadyError{
							Path:       remotePath,
							StatusCode: httpErr.StatusCode,
							Code:       httpErr.Code,
							Message:    httpErr.Message,
						}
					}
					s.skipStuckCount++
					s.logf("skip-stuck: dropping unreadable event for %s (404); advancing events cursor", remotePath)
					if err := s.applyRemoteDelete(remotePath, conflicted); err != nil {
						return err
					}
					s.markIncrementalCheckpoint(pageStartCursor, pageCursor, "changed", remotePath)
					continue
				}
				// In-cycle drain of the stuck-event class. A read 404 on a
				// provider-layout-alias path (by-state, by-id, ...) is a stale
				// index event: the emitter dropped the alias entry when the
				// record changed state, but the events feed still carries the
				// dangling path. Skip it immediately and keep draining the rest
				// of the page in this same cycle rather than holding the cursor
				// for the full read-not-ready TTL and exiting after one event.
				// Canonical records are reconstructable independently, so this
				// cannot lose committed data; the periodic full pull self-heals
				// any alias mirror that should still exist.
				if isProviderLayoutAliasRemotePath(remotePath) {
					s.staleAliasSkips++
					s.logf("changed event for %s is a stale index-alias path (read 404); skipping immediately and continuing drain", remotePath)
					if err := s.applyRemoteDelete(remotePath, conflicted); err != nil {
						return err
					}
					s.markIncrementalCheckpoint(pageStartCursor, pageCursor, "changed", remotePath)
					continue
				}
				if s.incrementalReadNotReadyExpired(remotePath, time.Now().UTC()) {
					s.logf("changed event for %s remained unreadable for at least %s; treating as deleted and advancing events cursor", remotePath, s.readNotReadyTTL)
					if err := s.applyRemoteDelete(remotePath, conflicted); err != nil {
						return err
					}
					s.markIncrementalCheckpoint(pageStartCursor, pageCursor, "changed", remotePath)
					continue
				}
				s.logf("changed event for %s is not readable yet; preserving events cursor for retry", remotePath)
				return &IncrementalReadNotReadyError{
					Path:       remotePath,
					StatusCode: httpErr.StatusCode,
					Code:       httpErr.Code,
					Message:    httpErr.Message,
				}
			}
			if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusForbidden {
				s.logf("skipping denied file: %s", remotePath)
				if markErr := s.markReadDenied(remotePath); markErr != nil {
					return markErr
				}
				s.clearIncrementalReadNotReady(remotePath)
				s.markIncrementalCheckpoint(pageStartCursor, pageCursor, "changed", remotePath)
				continue
			}
			return err
		}
		if err := s.applyRemoteFile(remotePath, file, conflicted); err != nil {
			return err
		}
		s.markIncrementalCheckpoint(pageStartCursor, pageCursor, "changed", remotePath)
	}

	deletedPaths := make([]string, 0, len(deleted))
	for remotePath := range deleted {
		deletedPaths = append(deletedPaths, remotePath)
	}
	sort.Strings(deletedPaths)
	for _, remotePath := range deletedPaths {
		if checkpoint.Phase == "deleted" && remotePath <= checkpoint.Path {
			continue
		}
		if err := s.applyRemoteDelete(remotePath, conflicted); err != nil {
			return err
		}
		s.markIncrementalCheckpoint(pageStartCursor, pageCursor, "deleted", remotePath)
	}
	return nil
}

type incrementalRead struct {
	remotePath      string
	event           FilesystemEvent
	file            RemoteFile
	err             error
	skip            bool
	clearNotReady   bool
	observedTracked trackedFile
	observedExists  bool
}

func (s *Syncer) readIncrementalFiles(ctx context.Context, reads []incrementalRead) {
	jobs := make([]int, 0, len(reads))
	for index := range reads {
		if !reads[index].skip {
			jobs = append(jobs, index)
		}
	}
	if len(jobs) == 0 {
		return
	}
	workers := incrementalReadWorkers()
	if workers > len(jobs) {
		workers = len(jobs)
	}
	jobCh := make(chan int, len(jobs))
	for _, index := range jobs {
		jobCh <- index
	}
	close(jobCh)
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobCh {
				read := &reads[index]
				read.file, read.err = s.client.ReadFile(ctx, s.workspace, read.remotePath)
			}
		}()
	}
	wg.Wait()
}

func incrementalReadWorkers() int {
	raw := strings.TrimSpace(os.Getenv("RELAYFILE_INCREMENTAL_READ_CONCURRENCY"))
	if raw == "" {
		return defaultIncrementalReadWorkers
	}
	workers, err := strconv.Atoi(raw)
	if err != nil || workers <= 0 {
		return defaultIncrementalReadWorkers
	}
	if workers > 4 {
		return 4
	}
	return workers
}

func advanceEventCursor(current, candidate string) string {
	current = strings.TrimSpace(current)
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return current
	}
	if current == "" || current == candidate {
		return candidate
	}
	currentOrdinal, currentOK := relayfileEventCursorOrdinal(current)
	candidateOrdinal, candidateOK := relayfileEventCursorOrdinal(candidate)
	if currentOK && candidateOK && candidateOrdinal < currentOrdinal {
		return current
	}
	return candidate
}

func relayfileEventCursorOrdinal(cursor string) (uint64, bool) {
	value := strings.TrimPrefix(strings.TrimSpace(cursor), "evt_")
	if value == "" || value == cursor {
		return 0, false
	}
	ordinal, err := strconv.ParseUint(value, 10, 64)
	return ordinal, err == nil
}

func (s *Syncer) trySkipIncrementalRead(remotePath string, event FilesystemEvent) (bool, error) {
	contentHash := strings.TrimSpace(event.ContentHash)
	if contentHash == "" {
		return false, nil
	}
	tracked, ok := s.state.Files[remotePath]
	if ok && (tracked.Dirty || tracked.Denied) {
		return false, nil
	}
	localPath, err := s.remoteToLocalPath(remotePath)
	if err != nil {
		return false, nil
	}
	if err := s.assertNotMountRoot(localPath); err != nil {
		s.logf("skipping local hash probe for %s: %v", remotePath, err)
		return false, nil
	}
	snapshot, err := s.readLocalSnapshot(localPath, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		s.logf("local hash probe failed for %s (%s): %v", remotePath, localPath, err)
		return false, nil
	}
	if snapshot.Hash != contentHash {
		return false, nil
	}
	canWrite := s.canWritePath(remotePath)
	desiredType := normalizeRemoteType(tracked.Type)
	desiredTarget := tracked.Target
	desiredMode := tracked.Mode
	if event.TypeMetadata != nil {
		desiredType = normalizeRemoteType(event.TypeMetadata.Type)
		desiredTarget = event.TypeMetadata.Target
		desiredMode = event.TypeMetadata.Mode
	}
	if normalizeRemoteType(snapshot.Type) != desiredType ||
		(isSymlinkType(desiredType) && snapshot.Target != desiredTarget) ||
		(desiredMode != 0 && snapshot.Mode != desiredMode) {
		return false, nil
	}
	if err := s.applyLocalPermissionsForMode(localPath, canWrite, desiredMode); err != nil {
		return false, err
	}
	revision := strings.TrimSpace(event.Revision)
	if revision == "" {
		revision = tracked.Revision
	}
	s.state.Files[remotePath] = trackedFile{
		Revision:          revision,
		ContentType:       snapshot.ContentType,
		Type:              desiredType,
		Target:            desiredTarget,
		Mode:              desiredMode,
		Hash:              snapshot.Hash,
		Dirty:             false,
		LocalRelativePath: tracked.LocalRelativePath,
		Denied:            false,
		ReadOnly:          !canWrite,
	}
	s.clearSkippedMaterialization(remotePath)
	return true, nil
}

func (s *Syncer) markIncrementalCheckpoint(pageStartCursor, pageCursor, phase, remotePath string) {
	s.state.IncrementalCheckpoint = &incrementalCheckpoint{
		Cursor:     strings.TrimSpace(pageStartCursor),
		PageCursor: strings.TrimSpace(pageCursor),
		Phase:      strings.TrimSpace(phase),
		Path:       normalizeRemotePath(remotePath),
	}
}

func (s *Syncer) incrementalReadNotReadyExpired(remotePath string, now time.Time) bool {
	remotePath = normalizeRemotePath(remotePath)
	if s.state.IncrementalReadNotReadySince == nil {
		s.state.IncrementalReadNotReadySince = map[string]string{}
	}
	raw := strings.TrimSpace(s.state.IncrementalReadNotReadySince[remotePath])
	if raw == "" {
		s.state.IncrementalReadNotReadySince[remotePath] = now.Format(time.RFC3339Nano)
		return false
	}
	firstSeen, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		s.state.IncrementalReadNotReadySince[remotePath] = now.Format(time.RFC3339Nano)
		return false
	}
	return !now.Before(firstSeen.Add(s.readNotReadyTTL))
}

func (s *Syncer) clearIncrementalReadNotReady(remotePath string) {
	if s.state.IncrementalReadNotReadySince == nil {
		return
	}
	delete(s.state.IncrementalReadNotReadySince, normalizeRemotePath(remotePath))
	if len(s.state.IncrementalReadNotReadySince) == 0 {
		s.state.IncrementalReadNotReadySince = nil
	}
}

func (s *Syncer) clearAllIncrementalReadNotReady() {
	s.state.IncrementalReadNotReadySince = nil
}

func (s *Syncer) resolveLatestEventCursor(ctx context.Context) (string, error) {
	var lastErr error
	attempts := defaultCursorResolutionAttempts
	if attempts < 1 {
		attempts = 1
	}
	for attempt := 0; attempt < attempts; attempt++ {
		cursor, err := s.resolveLatestEventCursorOnce(ctx, s.cursorTimeout)
		if err == nil {
			return cursor, nil
		}
		lastErr = err
		if !isCursorResolutionRetryable(err) || attempt == attempts-1 {
			return "", err
		}
		delay := cursorResolutionRetryDelay(s.cursorTimeout, attempt)
		s.logf("cursor resolution attempt %d/%d failed (%v); retrying in %s", attempt+1, attempts, err, delay)
		if waitErr := waitWithContext(s.rootCtx, delay); waitErr != nil {
			return "", waitErr
		}
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", nil
}

func (s *Syncer) resolveLatestEventCursorOnce(ctx context.Context, timeout time.Duration) (string, error) {
	// Derive an OWN deadline from rootCtx so a slow/hanging events feed can
	// never wedge an otherwise healthy cycle (and is independent of whatever
	// inbound per-cycle/bootstrap ctx the caller passed). The signature/return
	// contract is unchanged; the inbound ctx is observed only for cancellation
	// before starting an attempt.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cctx, cancel := context.WithTimeout(s.rootCtx, timeout)
	defer cancel()

	// Preferred path (post cloud#927): /fs/events?direction=desc&limit=1
	// returns the latest event id in one round trip. Walking the whole feed
	// to the tail is O(N) pages and reliably exceeded cursorTimeout on
	// workspaces with >~50k events.
	if latest, err := s.client.LatestEventID(cctx, s.workspace, s.eventProvider); err == nil {
		return latest, nil
	} else {
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || (httpErr.StatusCode != http.StatusBadRequest && httpErr.StatusCode != http.StatusNotFound) {
			return "", err
		}
		// Fall through: older self-host cloud may not yet support
		// direction=desc; degrade to the legacy page-walk.
	}

	cursor := ""
	latest := ""
	for {
		feed, err := s.client.ListEvents(cctx, s.workspace, s.eventProvider, cursor, 1000)
		if err != nil {
			return "", err
		}
		if len(feed.Events) > 0 {
			eventID := strings.TrimSpace(feed.Events[len(feed.Events)-1].EventID)
			if eventID != "" {
				latest = eventID
			}
		}
		if feed.NextCursor == nil || *feed.NextCursor == "" {
			break
		}
		cursor = *feed.NextCursor
	}
	return latest, nil
}

func isCursorResolutionRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func cursorResolutionRetryDelay(timeout time.Duration, attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	delay := defaultCursorRetryBaseDelay
	for i := 0; i < attempt; i++ {
		delay *= 2
	}
	maxDelay := 2 * time.Second
	if timeout > 0 && timeout/10 < maxDelay {
		maxDelay = timeout / 10
	}
	if maxDelay < time.Millisecond {
		maxDelay = time.Millisecond
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

func (s *Syncer) applyRemoteFile(remotePath string, file RemoteFile, conflicted map[string]struct{}) (err error) {
	materialized := false
	defer func() {
		if err == nil {
			s.clearIncrementalReadNotReady(remotePath)
			if materialized {
				s.clearSkippedMaterialization(remotePath)
			}
		}
	}()
	if s.skipMountRuntimeRemotePath(remotePath, conflicted) {
		return nil
	}
	if conflicted != nil {
		if _, skip := conflicted[remotePath]; skip {
			return nil
		}
	}
	if s.fullPullPathTouchedByUpPath(remotePath) {
		return nil
	}
	localPath, err := s.remoteToLocalPath(remotePath)
	if err != nil {
		return nil
	}
	if err := ensureNoSymlinkParents(s.localRoot, localPath); err != nil {
		return fmt.Errorf("refusing materialization under symlinked parent: %w", err)
	}
	if s.excludeInfrastructureLocalPath(localPath, remotePath, conflicted) {
		return nil
	}
	file.Type = normalizeRemoteType(file.Type)
	var remoteBytes []byte
	if file.Type == remoteTypeSymlink {
		if err := validateSymlinkTarget(s.localRoot, localPath, file.Target); err != nil {
			return fmt.Errorf("refusing remote symlink %s: %w", remotePath, err)
		}
	} else {
		var decodeErr error
		remoteBytes, decodeErr = decodeRemoteFileContent(file)
		if decodeErr != nil {
			return decodeErr
		}
	}
	if file.Type == remoteTypeSymlink {
		remoteBytes = []byte(file.Target)
	}
	remoteHash := hashBytes(remoteBytes)
	tracked, trackedExists := s.state.Files[remotePath]
	canWrite := s.canWritePath(remotePath)
	tracked.ReadOnly = !canWrite
	tracked.Denied = false
	if tracked.MissingPolls > 0 {
		// A watcherless poll has observed this path missing once, but has not
		// confirmed a deletion yet. Do not let the down-path in the same cycle
		// recreate a genuinely deleted file and make a second confirming scan
		// impossible. If the file already reappeared (the normal atomic-rename
		// case), clear the candidate and reconcile it normally.
		if _, statErr := os.Lstat(localPath); errors.Is(statErr, os.ErrNotExist) {
			s.state.Files[remotePath] = tracked
			return nil
		} else if statErr != nil {
			return statErr
		}
		tracked.MissingPolls = 0
		s.state.Files[remotePath] = tracked
	}
	if tracked.Dirty {
		tracked.LocalRelativePath = s.state.Files[remotePath].LocalRelativePath
		if err := s.assertNotMountRoot(localPath); err != nil {
			s.logf("skipping remote file %s: %v", remotePath, err)
			return nil
		}
		if err := s.applyLocalPermissionsForMode(localPath, canWrite, tracked.Mode); err != nil {
			if s.skipPathLocalMaterializationError(remotePath, "permission update", err) {
				return nil
			}
			return err
		}
		s.state.Files[remotePath] = tracked
		materialized = true
		return nil
	}
	tracked.LocalRelativePath = s.state.Files[remotePath].LocalRelativePath
	if err := s.assertNotMountRoot(localPath); err != nil {
		s.logf("skipping remote file %s: %v", remotePath, err)
		return nil
	}
	// _index.json files and nested <integration>/.layout.md dotfiles are
	// first-class remote payloads. Do not filter or normalize them here; only
	// the internal .relayfile-mount-state.json family is reserved elsewhere.
	// Virtual <provider>/.layout.md manifests are registered from snapshots by
	// materializeProviderLayouts; remote-supplied .layout.md payloads still
	// pass through to disk unchanged.
	if err := ensureSecureParentDirectory(s.localRoot, localPath); err != nil {
		if isRemotePathCollision(err) {
			s.quarantineRemotePath(remotePath, "cannot create parent directory", err)
			return nil
		}
		if s.skipPathLocalMaterializationError(remotePath, "parent directory creation", err) {
			return nil
		}
		return err
	}
	shouldWrite := true
	if file.Type == remoteTypeSymlink {
		currentTarget, readlinkErr := readLocalSymlinkNoFollow(s.localRoot, localPath, maxWritebackBytes())
		if readlinkErr == nil && normalizeRemoteType(tracked.Type) == remoteTypeSymlink && currentTarget == file.Target && tracked.Mode == file.Mode {
			shouldWrite = false
		}
	} else if currentSnapshot, readErr := s.readLocalSnapshot(localPath, true); readErr == nil && currentSnapshot.Type == remoteTypeFile {
		current := currentSnapshot.RawContent
		localHash := currentSnapshot.Hash
		if localHash == remoteHash {
			shouldWrite = false
		} else {
			// A local filesystem event is debounced for 100ms before
			// HandleLocalChange marks the tracked entry Dirty. A competing
			// writer's WebSocket update can arrive inside that window. Treat
			// on-disk divergence from the last confirmed base as local work
			// before replacing the working copy, otherwise the remote update
			// silently erases the edit before it ever reaches the outbox CAS.
			//
			// Revisions are opaque identifiers, not ordered clocks, so decide
			// from content alone: both local and remote must diverge from the
			// last confirmed base, and from each other. A duplicate remote event
			// whose content still equals the base therefore stays harmless. If
			// the base hash is unavailable, fail safe and preserve. For an
			// untracked path, the simultaneous-create case has no base and uses
			// create-only revision "0" in the artifact name.
			baseHashUnavailable := trackedExists && tracked.Hash == ""
			localDivergedFromBase := !trackedExists || baseHashUnavailable || localHash != tracked.Hash
			remoteDivergedFromBase := !trackedExists || baseHashUnavailable || remoteHash != tracked.Hash
			if canWrite && !tracked.Dirty && localDivergedFromBase && !remoteDivergedFromBase {
				// A duplicate or stale remote event still represents the tracked
				// base, so it must not replace a newer local edit or create a
				// conflict artifact. The local writeback path remains responsible
				// for the local bytes, including its size and policy limits.
				shouldWrite = false
			} else if canWrite && !tracked.Dirty && localDivergedFromBase && remoteDivergedFromBase {
				baseRevision := tracked.Revision
				if !trackedExists {
					baseRevision = "0"
				}
				artifactPath, artifactErr := s.writeConflictArtifact(remotePath, baseRevision, current)
				if artifactErr != nil {
					return artifactErr
				}
				if conflicted != nil {
					conflicted[remotePath] = struct{}{}
				}
				s.logf("conflict at %s before remote apply; debounced local edit saved at %s", remotePath, artifactPath)
			}
		}
	} else if readErr != nil && errors.Is(readErr, errLocalSnapshotTooLarge) {
		// A bounded local read must never turn an oversized local edit into a
		// remote overwrite during pull. Preserve it as dirty; the scan phase
		// will mark it writeback-skipped and surface the size cap.
		tracked.Dirty = true
		s.state.Files[remotePath] = tracked
		s.logf("preserving oversized local file %s during remote apply: %v", remotePath, readErr)
		return nil
	} else if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		// A failed read of an existing local file is not evidence that it is
		// safe to replace. Preserve it and retry once the path is readable.
		// Directories are the deliberate exception: the secure atomic writer
		// below rejects that type collision and records it in quarantine.
		info, statErr := os.Lstat(localPath)
		if statErr == nil && !info.IsDir() {
			return fmt.Errorf("read existing local path before remote apply: %w", readErr)
		}
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			if isRemotePathCollision(statErr) {
				s.quarantineRemotePath(remotePath, "local read preflight path collision", statErr)
				return nil
			}
			if s.skipPathLocalMaterializationError(remotePath, "local read preflight", statErr) {
				return nil
			}
			return fmt.Errorf("inspect unreadable local path before remote apply: %w", statErr)
		}
	}
	if shouldWrite {
		var writeErr error
		if file.Type == remoteTypeSymlink {
			writeErr = writeSymlinkAtomicSecure(s.localRoot, localPath, file.Target)
		} else {
			writeErr = writeFileAtomicSecure(s.localRoot, localPath, remoteBytes, 0o644)
		}
		if writeErr != nil {
			if isRemotePathCollision(writeErr) {
				s.quarantineRemotePath(remotePath, "cannot materialize remote entry (path collision)", writeErr)
				return nil
			}
			if s.skipPathLocalMaterializationError(remotePath, "atomic materialization", writeErr) {
				return nil
			}
			return writeErr
		}
	}
	if err := s.applyLocalPermissionsForMode(localPath, canWrite, file.Mode); err != nil {
		if s.skipPathLocalMaterializationError(remotePath, "permission update", err) {
			return nil
		}
		return err
	}
	contentType := strings.TrimSpace(file.ContentType)
	if contentType == "" {
		contentType = detectContentType(localPath)
	}
	tracked.ReadOnly = !canWrite
	s.state.Files[remotePath] = trackedFile{
		Revision:          file.Revision,
		ContentType:       contentType,
		Encoding:          normalizeEncoding(file.Encoding),
		Type:              file.Type,
		Target:            file.Target,
		Mode:              file.Mode,
		Hash:              remoteHash,
		Dirty:             false,
		LocalRelativePath: tracked.LocalRelativePath,
		Denied:            false,
		ReadOnly:          !canWrite,
	}
	materialized = true
	return nil
}

func (s *Syncer) skipMountRuntimeRemotePath(remotePath string, conflicted map[string]struct{}) bool {
	remotePath = mountRuntimeRemoteRoot(remotePath)
	if remotePath == "" {
		return false
	}
	s.logf("skipping mount runtime path surfaced as workspace content: %s", remotePath)
	prefix := strings.TrimSuffix(remotePath, "/") + "/"
	for trackedPath := range s.state.Files {
		if trackedPath != remotePath && !strings.HasPrefix(trackedPath, prefix) {
			continue
		}
		delete(s.state.Files, trackedPath)
		s.clearIncrementalReadNotReady(trackedPath)
		if conflicted != nil {
			delete(conflicted, trackedPath)
		}
	}
	for notReadyPath := range s.state.IncrementalReadNotReadySince {
		if notReadyPath == remotePath || strings.HasPrefix(notReadyPath, prefix) {
			s.clearIncrementalReadNotReady(notReadyPath)
		}
	}
	if localPath, err := s.remoteToLocalPath(remotePath); err == nil {
		if s.isActiveMountRuntimeLocalPath(localPath) {
			// A leaked remote /.relay entry maps onto this daemon's own public
			// runtime directory. Reject the remote entry, but never delete the
			// live local state/outbox while doing so.
		} else if err := s.assertNotMountRoot(localPath); err != nil {
			s.logf("failed to clean local mount runtime path %s: %v", remotePath, err)
		} else if removeErr := os.RemoveAll(localPath); removeErr != nil {
			s.logf("failed to remove local mount runtime subtree %s (%s): %v", remotePath, localPath, removeErr)
		}
	}
	s.clearIncrementalReadNotReady(remotePath)
	return true
}

func (s *Syncer) isActiveMountRuntimeLocalPath(localPath string) bool {
	localPath = filepath.Clean(localPath)
	publicRuntimeRoot := filepath.Join(filepath.Clean(s.localRoot), ".relay")
	if relative, err := filepath.Rel(publicRuntimeRoot, localPath); err == nil &&
		(relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))) {
		return true
	}
	stateFile := filepath.Clean(s.stateFile)
	if localPath == stateFile {
		return true
	}
	stateTempPrefix := strings.TrimSuffix(atomicTempPattern(stateFile), "*")
	return filepath.Dir(localPath) == filepath.Dir(stateFile) &&
		strings.HasPrefix(filepath.Base(localPath), stateTempPrefix)
}

func (s *Syncer) applyLocalPermissions(localPath string, canWrite bool) error {
	return s.applyLocalPermissionsForMode(localPath, canWrite, 0)
}

func (s *Syncer) applyLocalPermissionsForMode(localPath string, canWrite bool, remoteMode uint32) error {
	info, err := os.Lstat(localPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		// chmod follows links on Unix. Never apply mount permissions through a
		// symlink, even when a remote event races a local type replacement.
		return nil
	}
	return os.Chmod(localPath, localPermissionsForMode(canWrite, remoteMode))
}

func localPermissionsForMode(canWrite bool, remoteMode uint32) os.FileMode {
	mode := os.FileMode(remoteMode & 0o7777)
	if mode.Perm() == 0 {
		mode = 0o644
	}
	if !canWrite {
		mode &^= 0o222
	}
	return mode.Perm()
}

// enforceSyncModePermissionsOnTransition applies the current scope-derived
// permissions whenever a mount enters or leaves pull-only. It runs before a
// quiet incremental cycle can skip unchanged files, so mirror->pull-only makes
// existing files read-only immediately and pull-only->mirror restores only the
// paths the current scopes permit to write.
func (s *Syncer) enforceSyncModePermissionsOnTransition() error {
	previousMode := normalizeSyncMode(s.state.SyncMode)
	currentMode := s.currentSyncMode()
	if previousMode == currentMode || (previousMode != "pull-only" && currentMode != "pull-only") {
		return nil
	}

	remotePaths := make([]string, 0, len(s.state.Files))
	for remotePath := range s.state.Files {
		remotePaths = append(remotePaths, remotePath)
	}
	sort.Strings(remotePaths)

	changed := 0
	for _, remotePath := range remotePaths {
		localPath, err := s.remoteToLocalPath(remotePath)
		if err != nil {
			return fmt.Errorf("resolve tracked path %s for sync-mode transition: %w", remotePath, err)
		}
		canWrite := s.canWritePath(remotePath)
		tracked := s.state.Files[remotePath]
		tracked.ReadOnly = !canWrite
		s.state.Files[remotePath] = tracked

		info, err := os.Lstat(localPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect tracked path %s for sync-mode transition: %w", remotePath, err)
		}
		if !info.Mode().IsRegular() {
			// Lstat deliberately avoids following symlinks. A local replacement
			// must not let chmod escape the mount or wedge every healthy path.
			s.logf("skipping non-regular tracked path %s during %s->%s transition", remotePath, previousMode, currentMode)
			continue
		}
		desiredMode := os.FileMode(tracked.Mode & 0o7777)
		if desiredMode.Perm() == 0 {
			desiredMode = 0o644
		}
		if !canWrite {
			desiredMode &^= 0o222
		}
		if info.Mode().Perm() != desiredMode {
			if err := s.applyLocalPermissionsForMode(localPath, canWrite, tracked.Mode); err != nil {
				return fmt.Errorf("apply permissions to tracked path %s during %s->%s transition: %w", remotePath, previousMode, currentMode, err)
			}
			changed++
		}
	}
	if changed > 0 {
		s.logf("sync-mode transition %s->%s updated permissions on %d tracked files", previousMode, currentMode, changed)
	}
	return nil
}

func (s *Syncer) canWritePath(filePath string) bool {
	if s.pullOnly {
		return false
	}
	if len(s.scopes) == 0 {
		return true
	}
	normalizedPath := normalizeRemotePath(filePath)
	for _, scope := range s.scopes {
		if scopeGrantsWrite(scope, normalizedPath) {
			return true
		}
	}
	return false
}

func scopeGrantsWrite(scope, filePath string) bool {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return false
	}
	// Short-form scope without plane prefix.
	if strings.EqualFold(scope, "fs:write") || strings.EqualFold(scope, "fs:manage") {
		return true
	}

	segments := strings.SplitN(scope, ":", 4)
	if len(segments) < 3 {
		return false
	}

	plane := strings.ToLower(strings.TrimSpace(segments[0]))
	res := strings.ToLower(strings.TrimSpace(segments[1]))
	act := strings.ToLower(strings.TrimSpace(segments[2]))

	// Plane must be "relayfile" or wildcard.
	if plane != "relayfile" && plane != "*" {
		return false
	}
	// Resource must be "fs" or wildcard.
	if res != "fs" && res != "*" {
		return false
	}
	// Action must grant write: "write", "manage", or wildcard.
	if act != "write" && act != "manage" && act != "*" {
		return false
	}

	// If there is a path restriction (4th segment), check it.
	if len(segments) == 4 {
		allowedPrefix := strings.TrimSpace(segments[3])
		if allowedPrefix == "" {
			return false
		}
		if allowedPrefix == "*" {
			return true
		}
		allowedPrefix = normalizeRemotePath(allowedPrefix)
		if strings.HasSuffix(allowedPrefix, "/*") {
			allowedPrefix = strings.TrimSuffix(allowedPrefix, "/*")
			allowedPrefix = normalizeRemotePath(allowedPrefix)
		}
		if allowedPrefix == "/" {
			return true
		}
		if allowedPrefix == "" {
			return false
		}
		return filePath == allowedPrefix || strings.HasPrefix(filePath, allowedPrefix+"/")
	}

	return true
}

func (s *Syncer) applyRemoteDelete(remotePath string, conflicted map[string]struct{}) (err error) {
	defer func() {
		if err == nil {
			s.clearIncrementalReadNotReady(remotePath)
		}
	}()
	if conflicted != nil {
		if _, skip := conflicted[remotePath]; skip {
			return nil
		}
	}
	localPath, pathErr := s.remoteToLocalPath(remotePath)
	if pathErr == nil && s.excludeInfrastructureLocalPath(localPath, remotePath, conflicted) {
		return nil
	}
	// An authoritative remote delete resolves any earlier local
	// materialization failure even when the file was never tracked locally.
	s.clearSkippedMaterialization(remotePath)
	tracked, ok := s.state.Files[remotePath]
	if !ok || tracked.Dirty {
		return nil
	}
	if tracked.Denied {
		return nil
	}
	// Write-denied files were never on the remote — absence from the remote
	// snapshot is expected and must not trigger a local delete.
	if tracked.WriteDenied {
		return nil
	}
	localPath, err = s.remoteToLocalPath(remotePath)
	if err != nil {
		delete(s.state.Files, remotePath)
		return nil
	}
	if err := s.assertNotMountRoot(localPath); err != nil {
		s.logf("skipping remote delete for %s: %v", remotePath, err)
		delete(s.state.Files, remotePath)
		return nil
	}
	if snapshot, snapshotErr := s.readLocalSnapshot(localPath, true); snapshotErr == nil {
		matches := snapshot.Hash == tracked.Hash && normalizeRemoteType(snapshot.Type) == normalizeRemoteType(tracked.Type)
		if matches && isSymlinkType(tracked.Type) {
			matches = snapshot.Target == tracked.Target
		}
		if matches {
			_ = removeLocalNoFollow(s.localRoot, localPath)
		}
	}
	delete(s.state.Files, remotePath)
	return nil
}

func (s *Syncer) pushLocal(ctx context.Context) (map[string]struct{}, error) {
	if s.pullOnly {
		return map[string]struct{}{}, nil
	}
	conflicted := map[string]struct{}{}
	// After the one startup-drift recovery pass, the recursive watcher is the
	// authoritative local mutation source. Its changes are already durable in
	// the outbox and were flushed at the top of this sync cycle. Re-hashing the
	// complete repository every 30 seconds adds no correctness in watcher mode
	// and can starve WebSocket application on large trees.
	if !s.recoverStartupDrift && s.localWatcherActive && !s.pollLocalChanges {
		return conflicted, nil
	}
	localFiles, capturedContent, err := s.scanLocalFilesCapturing(true)
	if err != nil {
		return nil, err
	}
	if s.retainPushLocalScan {
		s.lastPushLocalScan = localFiles
	}

	localRemotePaths := make([]string, 0, len(localFiles))
	for remotePath := range localFiles {
		localRemotePaths = append(localRemotePaths, remotePath)
	}
	sort.Strings(localRemotePaths)

	pendingWrites := make([]pendingBulkWrite, 0, len(localRemotePaths))

	for _, remotePath := range localRemotePaths {
		snapshot := localFiles[remotePath]
		tracked, exists := s.state.Files[remotePath]
		localPath := snapshot.LocalPath
		if strings.TrimSpace(localPath) == "" {
			localPath, err = s.remoteToLocalPath(remotePath)
			if err != nil {
				return nil, err
			}
		}
		canWrite := s.canWritePath(remotePath)
		tracked.ReadOnly = !canWrite
		if exists && tracked.MissingPolls != 0 {
			tracked.MissingPolls = 0
			s.state.Files[remotePath] = tracked
		}
		if (s.recoverStartupDrift || s.pollLocalChanges) &&
			exists &&
			canWrite &&
			!tracked.Dirty &&
			!localSnapshotMatchesTracked(snapshot, tracked) {
			// A fresh process cannot have observed edits made while the daemon
			// was stopped. A watcherless process must likewise infer edits from
			// the hash scan it already performs. In watcher mode, later passes
			// preserve the explicit-mutation invariant. Only writable files
			// qualify — a read-only file's drift is a chmod-bypass tamper, not a
			// recoverable edit, and is handled by the read-only revert branch.
			tracked.Dirty = true
			tracked.DeletePending = false
			s.state.Files[remotePath] = tracked
			s.logf("recovering local change not observed by the watcher: %s", remotePath)
		}
		if exists && tracked.Denied {
			if err := s.assertNotMountRoot(localPath); err != nil {
				s.logf("skipping denied-file removal for %s: %v", remotePath, err)
				continue
			}
			if err := removeLocalNoFollow(s.localRoot, localPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			tracked.Dirty = false
			s.state.Files[remotePath] = tracked
			continue
		}
		if exists && tracked.ReadOnly {
			// Check if agent modified the readonly file (e.g. via chmod bypass)
			if !localSnapshotMatchesReadonlyTracked(snapshot, tracked) {
				// Revert through the directory-FD anchored writer. A read-only
				// tracked path may have been replaced by a symlink, so a direct
				// os.WriteFile would follow it outside the mount root.
				if err := s.revertReadonlyFile(ctx, remotePath, localPath, tracked, snapshot.ContentType); err != nil {
					return nil, err
				}
			}
			if err := s.applyLocalPermissionsForMode(localPath, false, tracked.Mode); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			// A read-only file is never writeback-eligible regardless of how
			// Dirty was set — clear it explicitly so a stale Dirty flag can't
			// survive to trigger a push if permissions are later relaxed.
			tracked.Dirty = false
			s.state.Files[remotePath] = tracked
			continue
		}
		if exists && !canWrite {
			if err := s.applyLocalPermissionsForMode(localPath, false, tracked.Mode); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			tracked.Dirty = false
			s.state.Files[remotePath] = tracked
			continue
		}
		if exists && !tracked.Dirty && localSnapshotMatchesTracked(snapshot, tracked) {
			// This is pushLocal's own confirmed-clean short-circuit — it
			// returns before ever calling preparePendingBulkWrite, so it is
			// the only place the default poll-mode scan proves an eligible text
			// file's on-disk content exactly matches tracked.Revision. Without this
			// call here, mount rollout's shadow cache would only ever
			// populate via the filesystem-watcher path (HandleLocalChange),
			// never via periodic polling — silently inert in the default,
			// recommended mount mode.
			//
			// snapshot here came from scanLocalFiles's cheap hash-only read
			// (readLocalSnapshot(path, false)) — snapshot.RawContent is
			// always empty at this call site, unlike every other caller of
			// recordShadowContent. Caching that empty slice would produce a
			// cache "hit" with the WRONG content (empty), which the
			// server's provenance hash check would then reject on every
			// merge attempt — mount rollout would silently never succeed,
			// worse than never attempting it. s.refreshShadowContentFromDisk
			// does the one real extra read this requires, bounded to eligible
			// text paths and skipped entirely once this exact revision is already
			// cached, so steady-state clean files cost nothing
			// beyond the stat this branch already implies).
			s.refreshShadowContentFromDisk(remotePath, tracked.Revision, localPath)
			continue
		}
		// Skip re-pushing a previously write-denied file whose content hasn't
		// changed — no point spamming the denial log. If the user edits it,
		// Hash differs from DeniedHash and we fall through to pushSingleFile
		// which will retry (and may succeed or log a fresh denial).
		if exists && tracked.WriteDenied && tracked.DeniedHash == snapshot.Hash {
			continue
		}
		if snapshot.SkipWriteback {
			// snapshot.SkipWriteback is a general "don't push this" flag set
			// by scanLocalFiles for two distinct reasons (oversize body,
			// lazy-untracked). Recomputing shouldSkipLazyUntrackedPush here
			// (cheap: no I/O, same inputs as the scan) attributes the
			// increment to the correct counter only when this is actually
			// the lazy-untracked reason, and only at the real pushLocal skip
			// decision — not on every scanLocalFiles call (see scanLocalFiles).
			if s.shouldSkipLazyUntrackedPush(remotePath) {
				s.state.Counters.SkippedLazyUntrackedPush++
			}
			continue
		}
		if exists && !tracked.Dirty {
			tracked.ContentType = snapshot.ContentType
			tracked.Encoding = normalizeEncoding(snapshot.Encoding)
			tracked.ReadOnly = false
			s.state.Files[remotePath] = tracked
			continue
		}
		if captured, ok := capturedContent[remotePath]; ok && !exists && captured.fresh(localPath) {
			// The scan already read this untracked file whole and it is
			// provably unchanged since (same inode, size and mtime as before
			// that read). Release the map's reference so content is retained
			// only as long as the pending batch needs it.
			delete(capturedContent, remotePath)
			snapshot = captured.snapshot
		} else {
			// Not captured, or the file changed after the scan read it: read
			// the current bytes, exactly as before content capture existed.
			delete(capturedContent, remotePath)
			fullSnapshot, err := s.readLocalSnapshot(localPath, true)
			if err != nil {
				return nil, err
			}
			snapshot = fullSnapshot
		}
		pendingWrite, err := s.preparePendingBulkWrite(ctx, remotePath, localPath, snapshot, tracked, exists)
		if err != nil {
			return nil, err
		}
		if pendingWrite == nil {
			continue
		}
		pendingWrites = append(pendingWrites, *pendingWrite)
		if len(pendingWrites) < s.bulkFlushThresholdValue() {
			continue
		}
		if err := s.flushPendingBulkWrites(ctx, pendingWrites, conflicted); err != nil {
			return nil, err
		}
		pendingWrites = pendingWrites[:0]
	}

	if err := s.flushPendingBulkWrites(ctx, pendingWrites, conflicted); err != nil {
		return nil, err
	}

	statePaths := make([]string, 0, len(s.state.Files))
	for remotePath := range s.state.Files {
		statePaths = append(statePaths, remotePath)
	}
	sort.Strings(statePaths)

	for _, remotePath := range statePaths {
		tracked := s.state.Files[remotePath]
		tracked.ReadOnly = !s.canWritePath(remotePath)
		// Write-denied files never made it to the remote — there's nothing to
		// delete remotely and we must not delete the local copy.
		if tracked.Denied || tracked.ReadOnly || tracked.WriteDenied {
			s.state.Files[remotePath] = tracked
			continue
		}
		if _, ok := localFiles[remotePath]; ok {
			continue
		}
		if s.pollLocalChanges && !tracked.DeletePending {
			tracked.MissingPolls++
			if tracked.MissingPolls < 2 {
				s.state.Files[remotePath] = tracked
				s.logf("deferring watcherless deletion until a second missing scan confirms it: %s", remotePath)
				continue
			}
			tracked.DeletePending = true
			tracked.Dirty = false
			s.state.Files[remotePath] = tracked
			s.logf("recovering local deletion confirmed by consecutive watcherless scans: %s", remotePath)
		}
		if !tracked.DeletePending {
			s.state.Files[remotePath] = tracked
			continue
		}
		err := s.client.DeleteFile(ctx, s.workspace, remotePath, tracked.Revision)
		if err != nil {
			var httpErr *HTTPError
			if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
				delete(s.state.Files, remotePath)
				continue
			}
			if errors.Is(err, ErrConflict) {
				s.logf("conflict deleting %s; remote changed", remotePath)
				remoteFile, readErr := s.client.ReadFile(ctx, s.workspace, remotePath)
				if readErr == nil {
					// The newer remote revision wins the failed delete CAS. Clear
					// the local-delete candidate so applyRemoteFile can restore it
					// instead of preserving a now-stale missing-poll marker.
					current := s.state.Files[remotePath]
					current.DeletePending = false
					current.MissingPolls = 0
					s.state.Files[remotePath] = current
					if applyErr := s.applyRemoteFile(remotePath, remoteFile, nil); applyErr != nil {
						return nil, applyErr
					}
				}
				continue
			}
			return nil, err
		}
		delete(s.state.Files, remotePath)
	}
	s.recoverStartupDrift = false
	return conflicted, nil
}

func (s *Syncer) markReadDenied(remotePath string) error {
	tracked := s.state.Files[remotePath]
	tracked.Denied = true
	tracked.Dirty = false
	tracked.ReadOnly = false
	s.state.Files[remotePath] = tracked

	localPath, err := s.remoteToLocalPath(remotePath)
	if err != nil {
		return nil
	}
	s.logDenial("READ_DENIED", remotePath, "agent does not have read permission; file removed")
	if err := removeLocalNoFollow(s.localRoot, localPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Syncer) logDenial(action, filePath, reason string) {
	entry := fmt.Sprintf("[%s] %s %s: %s\n",
		time.Now().Format(time.RFC3339), action, filePath, reason)
	f, err := os.OpenFile(s.denialLogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) // #nosec G302 -- documented mount file that agents read to learn why a path was refused; it holds paths and reasons, not contents
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(entry)
}

func (s *Syncer) applyWriteDenied(ctx context.Context, remotePath, localPath string, snapshot localSnapshot, tracked trackedFile) error {
	return s.revertReadonlyFile(ctx, remotePath, localPath, tracked, snapshot.ContentType)
}

func (s *Syncer) scanLocalFiles() (map[string]localSnapshot, error) {
	results, _, err := s.scanLocalFilesCapturing(false)
	return results, err
}

// capturedLocalFile is a full snapshot read during pushLocal's scan plus the
// Lstat taken immediately before that read.
type capturedLocalFile struct {
	snapshot localSnapshot
	info     os.FileInfo
}

// fresh reports whether localPath is still the same regular file, with the
// same size and modification time, that was observed before the captured
// read. Any write that began during or after the read moves mtime past the
// pre-read stat, so a match proves the captured bytes are still current.
func (c capturedLocalFile) fresh(localPath string) bool {
	if c.info == nil {
		return false
	}
	current, err := os.Lstat(localPath)
	if err != nil || !current.Mode().IsRegular() {
		return false
	}
	return os.SameFile(c.info, current) &&
		current.Size() == c.info.Size() &&
		current.ModTime().Equal(c.info.ModTime()) &&
		current.Mode() == c.info.Mode()
}

const (
	// localScanCaptureMaxFileBytes bounds which untracked files pushLocal's
	// scan keeps in memory instead of hashing and then re-reading them.
	localScanCaptureMaxFileBytes int64 = 1 << 20
	// localScanCaptureBudgetBytes bounds the total raw bytes captured by one
	// scan. Beyond it the scan falls back to hash-only reads, so a huge
	// untracked tree costs no more memory than before.
	localScanCaptureBudgetBytes int64 = 64 << 20
)

// scanLocalFilesCapturing is scanLocalFiles that, when captureUntracked is
// set, reads small untracked regular files whole during the walk and returns
// those full snapshots in captured (keyed by remote path), together with the
// file's pre-read Lstat. pushLocal must read every untracked file in full
// anyway; capturing it here turns the hash-then-reread double read into one
// read. The scan map keeps its usual hash-only shape, derived from the very
// same read, so the hash and the captured content always agree. Consumers
// must check capturedLocalFile.fresh before using the content; a file that
// changed after the scan read it is re-read, so the latest bytes are pushed.
func (s *Syncer) scanLocalFilesCapturing(captureUntracked bool) (map[string]localSnapshot, map[string]capturedLocalFile, error) {
	results := map[string]localSnapshot{}
	var captured map[string]capturedLocalFile
	captureBudget := localScanCaptureBudgetBytes
	if captureUntracked && !s.lowMemory {
		captured = map[string]capturedLocalFile{}
	}
	githubPathIndex := s.githubWorkingTreePathIndex()
	statePathAbs, err := filepath.Abs(s.stateFile)
	if err != nil {
		return nil, nil, err
	}
	err = filepath.WalkDir(s.localRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".relay" {
				return filepath.SkipDir
			}
			if rel, relErr := filepath.Rel(s.localRoot, path); relErr == nil && rel != "." {
				if isMountRuntimeRelativePath(rel) {
					s.logMountControlPathSkipped(rel)
					return filepath.SkipDir
				}
				first := strings.SplitN(rel, string(os.PathSeparator), 2)[0]
				if first == d.Name() && mountscope.IsInfrastructureTopLevelAt(s.localRoot, first) {
					s.logLocalInfrastructureSkipped(first)
					return filepath.SkipDir
				}
			}
			return nil
		}
		// Data-loss guard for root mounts: skip a top-level entry whose name
		// collides with the mount directory's own basename. Non-root mounts map
		// the same entry beneath remoteRoot, where it is a valid descendant.
		relativePath, relativeErr := filepath.Rel(s.localRoot, path)
		if relativeErr == nil {
			if isMountRuntimeRelativePath(relativePath) {
				s.logMountControlPathSkipped(relativePath)
				return nil
			}
			first := strings.SplitN(relativePath, string(os.PathSeparator), 2)[0]
			if reservedTopLevel(s.scopedChild, s.localRoot, first) || collidesWithMountRootBasename(s.localRoot, s.remoteRoot, first) {
				if mountscope.IsInfrastructureTopLevelAt(s.localRoot, first) {
					s.logLocalInfrastructureSkipped(first)
				}
				return nil
			}
		}
		absPath, err := filepath.Abs(path)
		if err == nil && absPath == statePathAbs {
			return nil
		}
		// DirEntry.Info may follow a symlink on some platforms. Lstat is
		// mandatory here: a local link must be uploaded as a link target and
		// must never cause the scanner to read outside the mount root.
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			remotePath, err := s.localPathToRemotePath(path, githubPathIndex)
			if err != nil {
				return nil
			}
			if relativeErr == nil && isEphemeralAtomicSaveRelativePath(relativePath) {
				if _, tracked := s.state.Files[remotePath]; !tracked {
					return nil
				}
			}
			snapshot, readErr := s.readLocalSnapshot(path, true)
			if readErr != nil {
				if errors.Is(readErr, os.ErrNotExist) {
					return nil
				}
				return readErr
			}
			if s.shouldSkipLazyUntrackedPush(remotePath) {
				snapshot.SkipWriteback = true
				s.logLazyUntrackedPushSkipped(remotePath)
			}
			results[remotePath] = snapshot
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		remotePath, err := s.localPathToRemotePath(path, githubPathIndex)
		if err != nil {
			return nil
		}
		if relativeErr == nil && isEphemeralAtomicSaveRelativePath(relativePath) {
			if _, tracked := s.state.Files[remotePath]; !tracked {
				return nil
			}
		}
		// Writeback body size cap: an oversized local file must not be
		// enqueued for writeback (it both stresses the cloud and was part
		// of the clobber pathology). Surface it and skip.
		if max := maxWritebackBytes(); max > 0 && info.Size() > max {
			logKey := fmt.Sprintf("%s:%d:%d", remotePath, info.Size(), max)
			if s.oversizedLogged == nil {
				s.oversizedLogged = map[string]struct{}{}
			}
			if _, seen := s.oversizedLogged[logKey]; !seen {
				s.logf("skipping oversized local file %s (%d bytes > %d byte writeback cap); not enqueued", path, info.Size(), max)
				s.oversizedLogged[logKey] = struct{}{}
			}
			// The size check above already proves this path cannot be written.
			// Keep the scan bounded: do not hash the entire oversized file just
			// to produce a snapshot that will be skipped.
			snapshot := localSnapshot{
				ContentType: detectContentType(path),
				Type:        remoteTypeFile,
				Mode:        uint32(info.Mode().Perm()),
				LocalPath:   path,
			}
			snapshot.SkipWriteback = true
			results[remotePath] = snapshot
			s.state.Counters.SkippedOversizeWriteback++
			return nil
		}
		skipLazyUntracked := s.shouldSkipLazyUntrackedPush(remotePath)
		capture := false
		if captured != nil && !skipLazyUntracked && info.Size() <= localScanCaptureMaxFileBytes && info.Size() <= captureBudget {
			_, tracked := s.state.Files[remotePath]
			capture = !tracked
		}
		var snapshot localSnapshot
		s.runReservedSyncIO(func() {
			snapshot, err = s.readLocalSnapshot(path, capture)
		})
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if capture && !isSymlinkType(snapshot.Type) {
			captureBudget -= int64(len(snapshot.RawContent))
			captured[remotePath] = capturedLocalFile{snapshot: snapshot, info: info}
			snapshot = localSnapshot{
				ContentType: snapshot.ContentType,
				Type:        snapshot.Type,
				Mode:        snapshot.Mode,
				Hash:        snapshot.Hash,
				LocalPath:   snapshot.LocalPath,
			}
		}
		if skipLazyUntracked {
			// Only flag the snapshot here; do NOT increment
			// Counters.SkippedLazyUntrackedPush in this function.
			// scanLocalFiles also runs from savePublicState (status-display
			// only, not a push decision), so counting here would inflate the
			// counter on every state save instead of only on real pushLocal
			// skip decisions. The counter increments where the skip actually
			// happens: pushLocal's SkipWriteback check, and
			// preparePendingBulkWrite for the watcher path.
			snapshot.SkipWriteback = true
			s.logLazyUntrackedPushSkipped(remotePath)
		}
		results[remotePath] = snapshot
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return results, captured, nil
}

// githubAdapterCreateCommandPathPatterns enumerate the GitHub Relayfile
// adapter's writeback command roots that accept an arbitrary (noncanonical)
// leaf filename to create a new provider record. Each entry's pattern
// capture group is the leaf id; a leaf that ALSO matches the adapter's
// canonical id pattern is a materialized record (the adapter's PATCH-by-
// editing-record surface), not a create command, and must stay classified
// as non-create so it remains subject to shouldSkipLazyUntrackedPush.
//
// Semantics cited to ../relayfile-adapters:
//   - adapter-core classifyWrite: a path matches a resource's pathPattern,
//     the leaf id is extracted, and canonical-id-match => "patch" while
//     non-canonical => "create" (packages/core/src/runtime/file-native-router.ts:148-186).
//   - issues:                    packages/github/src/writeback.ts:35-36 (ISSUE_WRITEBACK_PATH)
//     packages/github/src/resources.ts:12-18 (idPattern ^[1-9]\d*$)
//   - issue comments:            packages/github/src/writeback.ts:41-42 (ISSUE_COMMENT_WRITEBACK_PATH)
//     packages/github/src/resources.ts:19-26 (idPattern ^(?:meta|\d+)$ — the
//     literal "meta" leaf, e.g. comments/42/meta.json, is canonical too)
//   - PR reviews:                packages/github/src/writeback.ts:31-32 (REVIEW_WRITEBACK_PATH)
//     packages/github/src/resources.ts:27-34 (idPattern ^\d+$)
//   - PR review-comment replies: packages/github/src/writeback.ts:43-45 (PR_COMMENT_REPLY_WRITEBACK_PATH)
//     packages/github/src/resources.ts:43-50 (idPattern ^\d+$)
//
// merge.json (packages/github/src/writeback.ts:33-34, resources.ts:35-42) has
// no arbitrary-leaf variant — the leaf is always the literal "merge.json" —
// so it is matched separately by githubMergeCommandPathPattern below rather
// than through this table.
var githubAdapterCreateCommandPathPatterns = []struct {
	pattern   *regexp.Regexp
	canonical *regexp.Regexp
}{
	{
		pattern:   regexp.MustCompile(`^github/repos/[^/]+/[^/]+/issues/([^/]+?)(?:\.json)?$`),
		canonical: regexp.MustCompile(`^[1-9]\d*$`),
	},
	{
		pattern:   regexp.MustCompile(`^github/repos/[^/]+/[^/]+/issues/[1-9]\d*(?:__[^/]+)?/comments/([^/]+?)(?:\.json|/meta\.json)?$`),
		canonical: regexp.MustCompile(`^(?:meta|\d+)$`),
	},
	{
		pattern:   regexp.MustCompile(`^github/repos/[^/]+/[^/]+/pulls/[1-9]\d*(?:__[^/]+)?/reviews/([^/]+?)(?:\.json)?$`),
		canonical: regexp.MustCompile(`^\d+$`),
	},
	{
		pattern:   regexp.MustCompile(`^github/repos/[^/]+/[^/]+/pulls/[1-9]\d*(?:__[^/]+)?/review-comments/[1-9]\d*/replies/([^/]+?)(?:\.json)?$`),
		canonical: regexp.MustCompile(`^\d+$`),
	},
}

// githubMergeCommandPathPattern matches the exact merge.json command file
// (packages/github/src/writeback.ts:33-34). It is always pushable as a
// create-only command leaf: unlike the other roots it has no numeric-leaf
// canonical variant of its own (the enclosing PR-number segment is what
// classifyWrite treats as the id, and a PR number is always numeric —
// merge.json itself is the fixed command name).
var githubMergeCommandPathPattern = regexp.MustCompile(`^github/repos/[^/]+/[^/]+/pulls/[1-9]\d*(?:__[^/]+)?/merge\.json$`)

// isGithubAdapterReservedAuxiliaryLeaf reports whether basename is a
// provider-emitted auxiliary/index payload rather than an agent-authored
// writeback command. Cloud's pre-pull of a GitHub repo's /issues (and
// /pulls) root always materializes a resource-level `_index.json`
// alongside the canonical records (relayfile-adapters
// packages/github/src/layout-prompt.ts:8-10,24 and
// emit-auxiliary-files.ts:13-21). That index is a first-class remote
// payload, not a command: applyRemoteFile passes `_index.json` files and
// nested `<integration>/.layout.md` dotfiles through unchanged
// (syncer.go:5242-5244, the comment this function centralizes on). Without
// this exclusion, `issues/_index.json` has a nonnumeric leaf (`_index`)
// that would otherwise match the issues create-root pattern below and get
// pushed as a bogus issue-create — reopening the exact pre-pull hazard this
// guard exists to close. The exclusion matches EXACT reserved names only —
// the existing isReservedProviderLayoutSegment literal set (reused rather
// than duplicated; covers `_index.json` and `LAYOUT.md`). It deliberately
// does NOT ban `_`/`.` name prefixes: the adapter's create contract has no
// prefix reservation (adapter-core file-native-router.ts:148-186,637-710
// reserves only exact `.schema`/`.create.example`/`.adapter`/`.tmp`/
// `.partial` stem variants), so `issues/_draft.json` or `issues/.draft.json`
// are VALID create commands that a prefix rule would silently suppress —
// the over-skip loss class this review rejected twice.
func isGithubAdapterReservedAuxiliaryLeaf(basename string) bool {
	if isReservedProviderLayoutSegment(basename) {
		return true
	}
	return isGithubAdapterReservedWritebackStem(basename)
}

// isGithubAdapterReservedWritebackStem mirrors the adapter runtime's
// authoritative isReservedWritebackFilename (adapter-core
// packages/core/src/runtime/file-native-router.ts:695-706): the router
// explicitly ignores these exact stems and .tmp/.partial suffixes instead of
// treating them as create commands, so pushing them from a lazy mount would
// only manufacture the spurious revision/event this guard exists to prevent
// (cubic P1 on 20c374db). The stem is the basename minus a trailing ".json",
// exactly like the router computes it. Everything else — including
// `_draft.json` and `.draft.json` — remains a valid create leaf.
func isGithubAdapterReservedWritebackStem(basename string) bool {
	stem := strings.TrimSuffix(basename, ".json")
	switch stem {
	case ".schema", ".create.example", ".adapter", ".tmp", ".partial", "partial":
		return true
	}
	return strings.HasSuffix(stem, ".tmp") || strings.HasSuffix(stem, ".partial")
}

// isGithubAdapterCreateCommandPath reports whether remotePath is a
// noncanonical (arbitrary-name) leaf under one of the GitHub adapter's
// create command roots, or the exact merge.json command. See
// githubAdapterCreateCommandPathPatterns for the adapter contract citations.
// Numeric/meta canonical leaves — the adapter's PATCH-by-editing-record
// surface, e.g. pulls/7/reviews/991.json or comments/42/meta.json —
// deliberately return false: they are materialized records, not commands.
// Reserved/auxiliary provider payloads (isGithubAdapterReservedAuxiliaryLeaf,
// e.g. `_index.json`) are excluded before any create-root pattern is
// consulted, regardless of which root's directory they happen to sit under.
func isGithubAdapterCreateCommandPath(remotePath string) bool {
	normalized := strings.TrimPrefix(normalizeRemotePath(remotePath), "/")
	if isGithubAdapterReservedAuxiliaryLeaf(path.Base(normalized)) {
		return false
	}
	if githubMergeCommandPathPattern.MatchString(normalized) {
		return true
	}
	for _, root := range githubAdapterCreateCommandPathPatterns {
		match := root.pattern.FindStringSubmatch(normalized)
		if match == nil {
			continue
		}
		leaf := match[1]
		return !root.canonical.MatchString(leaf)
	}
	return false
}

// shouldSkipLazyUntrackedPush reports whether a locally-scanned file must be
// excluded from pushLocal's writeback path because it sits under a lazy
// GitHub repo subtree (isLazyGithubRepoSubtreePath) that this daemon never
// tracked in s.state.Files. This happens when a separate, isolated
// non-lazy pre-pull (its own state file) has already materialized a
// canonical record under a broad-root daemon's localDir before the lazy
// daemon's first cycle. Without this guard, scanLocalFiles's untracked-file
// path treats the pre-pulled record as a brand-new local write and pushLocal
// pushes it upstream as agent_write — minting a spurious revision,
// file.updated event, and provider writeback for content the agent never
// touched.
//
// Two independent OR'd exemptions cover real agent-authored writes that must
// still push even when untracked: (1) isMountWritebackCreateDraftPath, the
// pre-existing Relayfile-owned `<resource> <uuid>.json` / `factory-create-*`
// draft contract, and (2) isGithubAdapterCreateCommandPath, the GitHub
// adapter's actual create-command surface (arbitrary-name leaves under
// issues/comments/reviews/replies, plus merge.json) — the narrower
// isMountWritebackCreateDraftPath check alone misses these real command
// paths (e.g. review-comments/<id>/replies/new-reply.json), which is a
// blocking gap the first version of this guard had.
//
// Accepted trade-off: a numeric/meta canonical leaf under a lazy subtree
// (e.g. pulls/7/reviews/991.json) is the adapter's PATCH-by-editing-record
// surface too — an agent editing a pre-pulled canonical record's local copy
// won't have that edit pushed under a lazy mount. This does not regress
// anything that works today: that flow is already nonfunctional under lazy
// mounts (the record never materializes locally in the first place without
// an external pre-pull). The skip is still logged (logLazyUntrackedPushSkipped)
// so a future persona author debugging a silent patch gets a breadcrumb.
// Patch-under-lazy is a follow-up (daemon consulting pre-pull state hashes),
// not this guard.
func (s *Syncer) shouldSkipLazyUntrackedPush(remotePath string) bool {
	if !s.lazyRepos || !s.lazySkipUntrackedPush {
		return false
	}
	if !isUnderLazyGithubRepoSubtree(s.remoteRoot, remotePath) {
		return false
	}
	if _, tracked := s.state.Files[normalizeRemotePath(remotePath)]; tracked {
		return false
	}
	if isMountWritebackCreateDraftPath(remotePath) {
		return false
	}
	return !isGithubAdapterCreateCommandPath(remotePath)
}

// logLazyUntrackedPushSkipped logs each distinct skipped path only once per
// process, mirroring the oversizedLogged/controlSkipLogged dedup pattern so a
// large pre-pulled subtree does not spam the log every sync cycle.
func (s *Syncer) logLazyUntrackedPushSkipped(remotePath string) {
	normalized := normalizeRemotePath(remotePath)
	if s.lazyUntrackedLogged == nil {
		s.lazyUntrackedLogged = map[string]struct{}{}
	}
	if _, seen := s.lazyUntrackedLogged[normalized]; seen {
		return
	}
	s.lazyUntrackedLogged[normalized] = struct{}{}
	s.logf("skipping untracked local file under lazy GitHub repo subtree: %s (not enqueued for writeback)", normalized)
}

func normalizeScopes(scopes []string) []string {
	normalized := make([]string, 0, len(scopes))
	seen := map[string]struct{}{}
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
	return normalized
}

func isMountRuntimeRemotePath(path string) bool {
	return mountRuntimeRemoteRoot(path) != ""
}

func isMountRuntimeRelativePath(path string) bool {
	return mountRuntimeRemoteRoot("/"+strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(path)), "/")) != ""
}

// mountRuntimeRemoteRoot returns the reserved runtime subtree containing path.
// Canonicalizing descendants to their first reserved segment lets a bounded
// tree page clean/log one .relay root without treating its state/outbox
// children as separate subtrees.
func mountRuntimeRemoteRoot(path string) string {
	normalized := strings.TrimPrefix(filepath.ToSlash(normalizeRemotePath(path)), "/")
	if normalized == "" || normalized == "." {
		return ""
	}
	segments := strings.Split(normalized, "/")
	for index, segment := range segments {
		if segment == "" || segment == "." {
			continue
		}
		if mountscope.IsReservedRuntimeSegment(segment) {
			return normalizeRemotePath("/" + strings.Join(segments[:index+1], "/"))
		}
	}
	return ""
}

func (s *Syncer) logMountControlPathSkipped(relativePath string) {
	normalized := filepath.ToSlash(strings.TrimSpace(relativePath))
	if normalized == "" || normalized == "." {
		return
	}
	if s.controlSkipLogged == nil {
		s.controlSkipLogged = map[string]struct{}{}
	}
	if _, seen := s.controlSkipLogged[normalized]; seen {
		return
	}
	s.controlSkipLogged[normalized] = struct{}{}
	s.logf("skipping mount control path before upload: %s", normalized)
}

func (s *Syncer) logLocalInfrastructureSkipped(relativePath string) {
	normalized := filepath.ToSlash(strings.TrimSpace(relativePath))
	if normalized == "" || normalized == "." {
		return
	}
	key := "infrastructure:" + normalized
	if s.controlSkipLogged == nil {
		s.controlSkipLogged = map[string]struct{}{}
	}
	if _, seen := s.controlSkipLogged[key]; seen {
		return
	}
	s.controlSkipLogged[key] = struct{}{}
	s.logf("excluded incidental local infrastructure from sync: %s", normalized)
}

// excludeInfrastructureLocalPath enforces the infrastructure boundary in the
// remote-to-local direction. Without this guard, suppressing watcher/writeback
// events alone would still allow remote hydration or deletion to modify source
// control metadata under the mirror root.
func (s *Syncer) excludeInfrastructureLocalPath(localPath, remotePath string, conflicted map[string]struct{}) bool {
	rel, err := filepath.Rel(s.localRoot, localPath)
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "" || rel == "." || strings.HasPrefix(rel, "../") {
		return false
	}
	first := strings.SplitN(rel, "/", 2)[0]
	// Remote hydration uses the target filesystem's identity even before a
	// path exists. An absent `.Git` is the future `.git` on an insensitive
	// filesystem, but remains ordinary user content on a sensitive one. This
	// must agree with local scanning or the two directions diverge.
	if !mountscope.IsInfrastructureTopLevelAt(s.localRoot, first) {
		return false
	}
	s.logLocalInfrastructureSkipped(first)
	delete(s.state.Files, remotePath)
	s.clearIncrementalReadNotReady(remotePath)
	if conflicted != nil {
		delete(conflicted, remotePath)
	}
	return true
}

func (s *Syncer) loadState() error {
	if s.loaded {
		return nil
	}
	s.loaded = true
	data, err := os.ReadFile(s.stateFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.state.Files = map[string]trackedFile{}
			return nil
		}
		return err
	}
	var state mountState
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	if state.Files == nil {
		state.Files = map[string]trackedFile{}
	}
	s.state = state
	s.state.WorkspaceID = s.workspace
	s.state.RemoteRoot = s.remoteRoot
	s.state.LocalRoot = s.localRoot
	if s.state.PendingFullReconcile {
		s.forceFullReconcile = true
	}
	if err := s.enforceSyncModePermissionsOnTransition(); err != nil {
		// loadState marks the state loaded optimistically. Re-arm it here so a
		// transient chmod/stat failure cannot let the next cycle bypass an
		// incomplete permissions migration.
		s.loaded = false
		return err
	}
	if s.state.BootstrapComplete && s.state.SyncMode == "write-only" && !s.writeOnly {
		s.logf("syncMode transition write-only->mirror detected; resetting BootstrapComplete to force a full bootstrap pull (backfills records missed while write-only)")
		s.state.BootstrapComplete = false
		s.state.BootstrapDirectories = nil
		s.state.BootstrapCursor = ""
		s.state.BootstrapPageOffset = 0
		s.state.BootstrapStartedAt = ""
		s.state.BootstrapFilesSynced = 0
		s.state.BootstrapFilesTotal = 0
		s.state.BootstrapFilesTotalUnavailable = false
		s.state.BootstrapStallCycles = 0
		s.state.BootstrapDirectoriesDiscovered = 0
		s.state.BootstrapBlockedPath = ""
	}
	if s.state.BootstrapComplete && s.fullPullMinInterval > 0 && strings.TrimSpace(s.state.LastFullPullAt) == "" {
		// Completed state written by an older version has no audit timestamp.
		// Seed it at upgrade/load time so a coordinated fleet restart does not
		// trigger one full-tree audit per mount after the short cycle gate.
		s.state.LastFullPullAt = s.now().UTC().Format(time.RFC3339Nano)
		s.logf("initialized periodic full-pull guard for legacy completed mount state")
	}
	if s.githubWorkingTree != nil && strings.TrimSpace(s.state.GithubWorkingTreeHeadSHA) != "" {
		s.githubWorkingTree.HeadSHA = strings.TrimSpace(s.state.GithubWorkingTreeHeadSHA)
	}
	return nil
}

func (s *Syncer) currentSyncMode() string {
	if s.pullOnly {
		return "pull-only"
	}
	if s.writeOnly {
		return "write-only"
	}
	return "mirror"
}

func (s *Syncer) savePrivateState() error {
	s.state.SyncMode = s.currentSyncMode()
	s.state.PendingFullReconcile = s.forceFullReconcile
	data, err := json.Marshal(s.state)
	if err != nil {
		return err
	}
	if err := safefs.MkdirPrivate(filepath.Dir(s.stateFile)); err != nil {
		return err
	}
	if err := writeFileAtomic(s.stateFile, data, 0o600); err != nil {
		return err
	}
	return nil
}

// ensureBootstrapProgressStateFile establishes the watchdog-visible liveness
// target before any potentially slow bootstrap page begins. loadState keeps a
// missing state file in memory only, so without this prologue a from-scratch
// bootstrap cannot expose touch() progress until its first page is completely
// read and persistTraversal saves the first checkpoint.
func (s *Syncer) ensureBootstrapProgressStateFile() error {
	if _, err := os.Stat(s.stateFile); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.savePrivateState()
}

func (s *Syncer) saveState() error {
	if err := s.savePrivateState(); err != nil {
		return err
	}
	return s.savePublicState()
}

func (s *Syncer) saveStateWithoutLocalScan() error {
	if err := s.savePrivateState(); err != nil {
		return err
	}
	return s.savePublicStateWithLocalScan(false)
}

func (s *Syncer) savePublicState() error {
	return s.savePublicStateWithLocalScan(!s.lowMemory)
}

func (s *Syncer) savePublicStateWithLocalScan(scanLocal bool) error {
	currentFiles := map[string]localSnapshot{}
	if scanLocal && !s.lowMemory {
		var err error
		currentFiles, err = s.scanLocalFiles()
		if err != nil {
			return err
		}
	}
	return s.savePublicStateWithLocalFiles(currentFiles, scanLocal)
}

// dropVanishedPushScanEntries removes, from a scan taken before a flush, the
// paths whose local files no longer exist. Only entries the public state
// would publish from the scan itself are checked — untracked paths (listed as
// writeback-pending/skipped) and tracked DeletePending paths — so after a
// successful drain this is a handful of Lstats, not a tree walk.
func (s *Syncer) dropVanishedPushScanEntries(scan map[string]localSnapshot) map[string]localSnapshot {
	for remotePath, snapshot := range scan {
		if tracked, ok := s.state.Files[remotePath]; ok && !tracked.DeletePending {
			continue
		}
		localPath := snapshot.LocalPath
		if strings.TrimSpace(localPath) == "" {
			var err error
			if localPath, err = s.remoteToLocalPath(remotePath); err != nil {
				continue
			}
		}
		if _, err := os.Lstat(localPath); errors.Is(err, os.ErrNotExist) {
			delete(scan, remotePath)
		}
	}
	return scan
}

// saveStateWithLocalFiles is saveState with a caller-supplied local scan
// (the hash-only map scanLocalFiles returns) instead of a fresh tree walk.
func (s *Syncer) saveStateWithLocalFiles(currentFiles map[string]localSnapshot) error {
	if err := s.savePrivateState(); err != nil {
		return err
	}
	return s.savePublicStateWithLocalFiles(currentFiles, !s.lowMemory)
}

func (s *Syncer) savePublicStateWithLocalFiles(currentFiles map[string]localSnapshot, scanLocal bool) error {
	conflictsByPath, pendingConflicts, err := s.listConflictArtifacts()
	if err != nil {
		return err
	}
	// failedWritebacks is carried forward inside the merge below, under the
	// state lock, so an increment landing between a read here and the write
	// could not be lost. relayfile#412.
	deniedPaths := 0
	pendingWriteback := 0
	var files map[string]publicFileState
	if !s.lowMemory {
		files = make(map[string]publicFileState, len(s.state.Files))
	}

	for remotePath, tracked := range s.state.Files {
		fileStatus := "ready"
		switch {
		case conflictsByPath[remotePath] > 0:
			fileStatus = "conflict"
		case tracked.WriteDenied:
			fileStatus = "write-denied"
		case tracked.Denied:
			fileStatus = "read-denied"
		case tracked.Dirty || tracked.DeletePending:
			fileStatus = "writeback-pending"
		}
		if scanLocal && !s.lowMemory {
			if snapshot, ok := currentFiles[remotePath]; ok {
				if snapshot.SkipWriteback && !tracked.Denied && !tracked.WriteDenied {
					fileStatus = "writeback-skipped"
				}
			} else if tracked.DeletePending && !tracked.Denied && !tracked.WriteDenied && fileStatus == "ready" {
				fileStatus = "writeback-pending"
			}
		}
		if fileStatus == "writeback-pending" {
			pendingWriteback++
		}
		if tracked.Denied || tracked.WriteDenied {
			deniedPaths++
		}
		if !s.lowMemory {
			files[remotePath] = publicFileState{
				Revision:    tracked.Revision,
				ContentType: tracked.ContentType,
				Encoding:    tracked.Encoding,
				Dirty:       tracked.Dirty,
				Denied:      tracked.Denied,
				WriteDenied: tracked.WriteDenied,
				ReadOnly:    tracked.ReadOnly,
				Status:      fileStatus,
			}
		}
	}
	if scanLocal && !s.lowMemory {
		for remotePath, snapshot := range currentFiles {
			if _, ok := files[remotePath]; ok {
				continue
			}
			if snapshot.SkipWriteback {
				files[remotePath] = publicFileState{
					ContentType: snapshot.ContentType,
					Encoding:    snapshot.Encoding,
					Status:      "writeback-skipped",
				}
				continue
			}
			pendingWriteback++
			files[remotePath] = publicFileState{
				ContentType: snapshot.ContentType,
				Encoding:    snapshot.Encoding,
				Status:      "writeback-pending",
			}
		}
	}

	states := publicStateFlags{
		Offline:             s.state.LastError != nil && s.state.LastError.Kind == "offline",
		Syncing:             s.state.IncrementalBacklogDraining,
		HasConflicts:        pendingConflicts > 0,
		HasPendingWriteback: pendingWriteback > 0,
	}
	outbox := s.summarizeOutbox()
	if outbox.Pending > 0 {
		states.HasPendingWriteback = true
	}
	if outbox.NeedsAttention > 0 {
		states.OutboxNeedsAttention = true
	}
	staleAfter := ""
	if lastOK, err := parseStateTime(s.state.LastSuccessfulReconcileAt); err == nil && !lastOK.IsZero() && s.interval > 0 {
		staleAfter = lastOK.Add(2 * s.interval).UTC().Format(time.RFC3339Nano)
		states.Stale = time.Now().UTC().After(lastOK.Add(2 * s.interval))
	}
	status := "ready"
	switch {
	case states.Offline:
		status = "offline"
	case states.OutboxNeedsAttention:
		status = "writeback-needs-attention"
	case states.HasConflicts:
		status = "conflict"
	case states.HasPendingWriteback:
		status = "writeback-pending"
	case states.Syncing:
		status = "syncing"
	case states.Stale:
		status = "stale"
	}

	// Bootstrap state overrides "stale"/"ready"/"offline" only. A terminal
	// bootstrap stall is always surfaced as the final safety net, even over
	// an otherwise more urgent status. "offline" here is the generic
	// last-cloud-call-failed bucket (5xx/429/timeout, see
	// classifyStatusError) that fires routinely on ordinary transient
	// retries mid-bootstrap — masking it behind "bootstrapping" is the
	// existing, intentional behavior (TestBootstrapStatusSurfacesPhase), not
	// a gap: an operator should not be paged for a single retried page
	// fetch. Genuinely independent, actionable states unrelated to the
	// read-side bootstrap — "writeback-needs-attention" and "conflict" —
	// still carry their own operator action and must not be hidden by a
	// long-running bootstrap. The nested `states`/`bootstrap` detail is
	// always populated either way, so no information is lost — only the
	// top-level status precedence changes.
	var bootstrap *bootstrapStatus
	if !s.state.BootstrapComplete && strings.TrimSpace(s.state.BootstrapStartedAt) != "" {
		phase := "bootstrapping"
		reason := ""
		if s.state.LastError != nil && s.state.LastError.Kind == "bootstrap_stalled" {
			phase = "stalled"
			status = "stalled"
			reason = s.state.LastError.Message
		} else if status == "ready" || status == "stale" || status == "offline" {
			status = "bootstrapping"
		}
		bootstrap = &bootstrapStatus{
			Phase:                 phase,
			FilesSynced:           s.state.BootstrapFilesSynced,
			FilesTotal:            s.state.BootstrapFilesTotal,
			StartedAt:             s.state.BootstrapStartedAt,
			CurrentPath:           s.bootstrapCurrentPath(),
			PageOffset:            s.state.BootstrapPageOffset,
			DirectoriesPending:    len(s.state.BootstrapDirectories),
			DirectoriesDiscovered: s.state.BootstrapDirectoriesDiscovered,
			StallCycles:           s.state.BootstrapStallCycles,
			StallLimit:            s.bootstrapStallCycles,
			Reason:                reason,
		}
	}

	mode := s.mode
	if mode == "" {
		mode = "poll"
	}
	public := publicState{
		WorkspaceID:               s.workspace,
		RemoteRoot:                s.remoteRoot,
		LocalRoot:                 s.localRoot,
		Mode:                      mode,
		SyncMode:                  s.currentSyncMode(),
		IntervalMs:                s.interval.Milliseconds(),
		LastReconcileAt:           s.state.LastReconcileAt,
		LastSuccessfulReconcileAt: s.state.LastSuccessfulReconcileAt,
		LastEventAt:               s.state.LastEventAt,
		StaleAfter:                staleAfter,
		Status:                    status,
		States:                    states,
		PendingWriteback:          pendingWriteback,
		PendingConflicts:          pendingConflicts,
		DeniedPaths:               deniedPaths,
		FailedWritebacks:          0, // replaced under the state lock below
		LastError:                 s.state.LastError,
		Files:                     files,
		LowMemory:                 s.lowMemory,
		Counters:                  s.state.Counters,
		Outbox:                    outbox,
		LastAppliedRevision:       s.state.LastAppliedRevision,
		Bootstrap:                 bootstrap,
		EventListener:             s.listenerHealthLocked(),
	}
	if s.circuit != nil {
		snap := s.circuit.Snapshot()
		// Reconcile the in-state CircuitOpenEvents counter with the
		// breaker's own counter so the .relay/state.json view is the
		// canonical surface for operators.
		if snap.OpenEvents > s.state.Counters.CircuitOpenEvents {
			s.state.Counters.CircuitOpenEvents = snap.OpenEvents
			public.Counters.CircuitOpenEvents = snap.OpenEvents
		}
		public.Circuit = &snap
	}
	// ReconcileAgeSecs: seconds since last successful reconcile.
	if lastOK, err := parseStateTime(s.state.LastSuccessfulReconcileAt); err == nil && !lastOK.IsZero() {
		public.ReconcileAgeSecs = int64(time.Since(lastOK).Seconds())
	}
	// CredExpiresInSecs: seconds until access token expires (negative = expired).
	if s.credExpiresAt != "" {
		if exp, err := time.Parse(time.RFC3339, s.credExpiresAt); err == nil {
			public.CredExpiresInSecs = int64(time.Until(exp).Seconds())
		}
	}
	// Merge rather than replace: the CLI mirrors provider, daemon and guard
	// state into this same file, and serializing publicState over the whole
	// document would delete those keys on every cycle — including on the
	// realtime-refresh path, which publishes state without a following CLI
	// snapshot. relayfile#412.
	return mountstate.MergeFunc(s.publicStatePath, publicStateOwnedKeys, func(previous mountstate.Document) (any, error) {
		// Never regress the published failure counter: the CLI increments it
		// in the same file, and reading it here means the read and the write
		// share one lock hold.
		public.FailedWritebacks = previous.Uint64("failedWritebacks")
		return public, nil
	})
}

// publicStateOwnedKeys are the state.json keys this writer owns. Pinned to the
// publicState JSON surface by TestPublicStateOwnedKeysMatchStruct so a new
// field cannot silently stop being republished.
var publicStateOwnedKeys = []string{
	"workspaceId",
	"remoteRoot",
	"localRoot",
	"mode",
	"syncMode",
	"intervalMs",
	"lastReconcileAt",
	"lastSuccessfulReconcileAt",
	"lastEventAt",
	"staleAfter",
	"status",
	"states",
	"pendingWriteback",
	"pendingConflicts",
	"deniedPaths",
	"failedWritebacks",
	"lastError",
	"files",
	"lowMemory",
	"counters",
	"circuit",
	"outbox",
	"lastAppliedRevision",
	"bootstrap",
	"reconcileAgeSecs",
	"credExpiresInSecs",
	"eventListener",
}

func (s *Syncer) listConflictArtifacts() (map[string]int, int, error) {
	counts := map[string]int{}
	total := 0
	err := filepath.WalkDir(s.conflictsDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path == s.resolvedConflictsDir {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(s.conflictsDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "" {
			return nil
		}
		remotePath := conflictArtifactToRemotePath(rel)
		if remotePath == "" {
			return nil
		}
		counts[remotePath]++
		total++
		return nil
	})
	return counts, total, err
}

func (s *Syncer) writeConflictArtifact(remotePath, baseRevision string, content []byte) (string, error) {
	if err := safefs.MkdirShared(s.conflictsDir); err != nil {
		return "", err
	}
	artifactPath := conflictArtifactPath(s.conflictsDir, remotePath, baseRevision)
	if err := safefs.MkdirShared(filepath.Dir(artifactPath)); err != nil {
		return "", err
	}
	return artifactPath, writeFileAtomic(artifactPath, content, 0o644)
}

// mountRolloutMergeEligible reports whether remotePath is a candidate for the
// language-agnostic three-way line merge attempted by mount rollout before
// falling back to a conflict artifact. Text-like paths are eligible; known
// binary content types are excluded.
func mountRolloutMergeEligible(remotePath string) bool {
	return isTextLikeContentType(detectContentType(remotePath))
}

// recordShadowContent opportunistically caches the bytes known to exactly
// match the server's content at revision, for later use as a merge base if a
// future local edit to this path conflicts on push. It is a best-effort
// cache, not a source of truth: callers must treat a cache miss as "cannot
// attempt a merge, fall back to the existing conflict-artifact behavior,"
// never as an error. Scoped to merge-eligible paths to bound disk cost —
// most tracked files never need a merge base.
func (s *Syncer) recordShadowContent(remotePath, revision string, content []byte) {
	if !mountRolloutMergeEligible(remotePath) || strings.TrimSpace(revision) == "" {
		return
	}
	artifactPath := shadowArtifactPath(s.mountShadowDir, remotePath, revision)
	// Steady-state fast path: this is called on every clean-file observation
	// (every scan/push cycle, for every tracked merge-eligible text file), but
	// the cached
	// base for a given revision is immutable once written — a size match is
	// enough to skip the atomic write + glob + prune below, which would
	// otherwise be real per-cycle disk I/O across a large source tree for
	// content that's already cached almost every time.
	if info, statErr := os.Stat(artifactPath); statErr == nil && info.Size() == int64(len(content)) {
		return
	}
	if err := safefs.MkdirPrivate(filepath.Dir(artifactPath)); err != nil {
		return
	}
	if err := writeFileAtomic(artifactPath, content, 0o600); err != nil {
		return
	}
	// Prune shadow entries for this path at other revisions — only the
	// current one is ever a valid merge base.
	pattern := shadowArtifactGlob(s.mountShadowDir, remotePath)
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return
	}
	for _, match := range matches {
		if match == artifactPath {
			continue
		}
		_ = os.Remove(match)
	}
}

// readShadowContent returns the cached base content for remotePath at
// exactly revision, if present. A false return is a normal, expected outcome
// (never logged as an error) — it means mount rollout cannot attempt a merge
// for this conflict and must fall back to materializeConflict.
func (s *Syncer) readShadowContent(remotePath, revision string) ([]byte, bool) {
	if !mountRolloutMergeEligible(remotePath) || strings.TrimSpace(revision) == "" {
		return nil, false
	}
	path := shadowArtifactPath(s.mountShadowDir, remotePath, revision)
	content, err := safefs.ReadUnder(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return nil, false
	}
	return content, true
}

// refreshShadowContentFromDisk populates the shadow cache for a confirmed-
// clean path when the caller only has a content-less snapshot in hand
// (scanLocalFiles's cheap readLocalSnapshot(path, false) hash-only read,
// used by pushLocal's own confirmed-clean short-circuit). No-op for
// ineligible paths. Skips the extra read entirely when this exact revision
// is already cached — steady-state clean files pay nothing beyond the stat
// pushLocal's own hash check already required. If the read fails (file
// removed between the hash check and here, permissions, etc.) it is treated
// the same as any other shadow-cache miss: silently skipped, never an error
// — a missed caching opportunity, not a correctness problem.
func (s *Syncer) refreshShadowContentFromDisk(remotePath, revision, localPath string) {
	if !mountRolloutMergeEligible(remotePath) {
		return
	}
	var (
		content []byte
		err     error
		cached  bool
		regular bool
	)
	s.runReservedSyncIO(func() {
		_, cached = s.readShadowContent(remotePath, revision)
		if !cached {
			var snapshot localSnapshot
			snapshot, err = s.readLocalSnapshot(localPath, true)
			if err == nil && snapshot.Type == remoteTypeFile {
				content = snapshot.RawContent
				regular = true
			}
		}
	})
	if cached || err != nil || !regular {
		return
	}
	// A live event may have advanced this path while the disk read ran without
	// mu. Never install that now-stale revision as the merge base.
	tracked, ok := s.state.Files[normalizeRemotePath(remotePath)]
	if !ok || tracked.Revision != revision || tracked.Dirty {
		return
	}
	s.recordShadowContent(remotePath, revision, content)
}

func shadowArtifactPath(baseDir, remotePath, revision string) string {
	rel := strings.TrimPrefix(normalizeRemotePath(remotePath), "/")
	return filepath.Join(baseDir, filepath.FromSlash(rel)+"."+sanitizeRevision(revision)+".shadow")
}

func shadowArtifactGlob(baseDir, remotePath string) string {
	rel := strings.TrimPrefix(normalizeRemotePath(remotePath), "/")
	return filepath.Join(baseDir, filepath.FromSlash(rel)+".*.shadow")
}

func (s *Syncer) resolveConflictArtifacts(remotePath string) {
	pattern := conflictArtifactGlob(s.conflictsDir, remotePath)
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return
	}
	for _, match := range matches {
		rel, err := filepath.Rel(s.conflictsDir, match)
		if err != nil {
			continue
		}
		target := filepath.Join(s.resolvedConflictsDir, rel)
		if err := safefs.MkdirShared(filepath.Dir(target)); err != nil {
			continue
		}
		if err := os.Rename(match, target); err != nil {
			continue
		}
	}
}

func (s *Syncer) markReconcileStarted() {
	s.state.LastReconcileAt = time.Now().UTC().Format(time.RFC3339Nano)
}

func (s *Syncer) markSyncSuccess() {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	s.state.LastReconcileAt = now
	if !s.state.IncrementalBacklogDraining {
		s.state.LastSuccessfulReconcileAt = now
	}
	s.state.LastError = nil
}

func (s *Syncer) markSyncError(err error) {
	now := time.Now().UTC()
	s.state.LastReconcileAt = now.Format(time.RFC3339Nano)
	s.state.LastError = classifyStatusError(err)
}

func parseStateTime(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, value)
}

func conflictArtifactPath(baseDir, remotePath, baseRevision string) string {
	rel := strings.TrimPrefix(normalizeRemotePath(remotePath), "/")
	revision := sanitizeRevision(baseRevision)
	return filepath.Join(baseDir, filepath.FromSlash(rel)+"."+revision+".local")
}

func conflictArtifactGlob(baseDir, remotePath string) string {
	rel := strings.TrimPrefix(normalizeRemotePath(remotePath), "/")
	return filepath.Join(baseDir, filepath.FromSlash(rel)+".*.local")
}

func conflictArtifactToRemotePath(rel string) string {
	trimmed := strings.TrimSuffix(rel, ".local")
	if trimmed == rel {
		return ""
	}
	lastDot := strings.LastIndex(trimmed, ".")
	if lastDot <= 0 {
		return ""
	}
	return normalizeRemotePath(trimmed[:lastDot])
}

func sanitizeRevision(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}
	value = strings.ReplaceAll(value, "/", "_")
	value = strings.ReplaceAll(value, string(filepath.Separator), "_")
	return value
}

func newLocalSnapshot(path string, data []byte) localSnapshot {
	return newLocalSnapshotWithMode(path, data, 0o644)
}

func newLocalSnapshotWithMode(path string, data []byte, mode uint32) localSnapshot {
	contentType := detectContentType(path)
	encoding := ""
	wireContent := string(data)
	if shouldEncodeLocalContentAsBase64(data, contentType) {
		encoding = "base64"
		wireContent = base64.StdEncoding.EncodeToString(data)
	}
	return localSnapshot{
		RawContent:  data,
		WireContent: wireContent,
		ContentType: contentType,
		Encoding:    encoding,
		Type:        remoteTypeFile,
		Mode:        mode & 0o7777,
		Hash:        hashBytes(data),
		LocalPath:   path,
	}
}

func readLocalSnapshot(path string, includeContent bool) (localSnapshot, error) {
	return readLocalSnapshotLimitedUnderRoot("", path, includeContent, maxWritebackBytes())
}

var errLocalSnapshotTooLarge = errors.New("local file exceeds the writeback size limit")

func readLocalSnapshotLimited(path string, includeContent bool, maxBytes int64) (localSnapshot, error) {
	return readLocalSnapshotLimitedUnderRoot("", path, includeContent, maxBytes)
}

func readLocalSnapshotLimitedUnderRoot(localRoot, path string, includeContent bool, maxBytes int64) (localSnapshot, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return localSnapshot{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := readLocalSymlinkNoFollow(localRoot, path, maxBytes)
		if err != nil {
			return localSnapshot{}, err
		}
		if maxBytes > 0 && int64(len(target)) > maxBytes {
			return localSnapshot{}, fmt.Errorf("%w: %s symlink target is %d bytes (limit %d)", errLocalSnapshotTooLarge, path, len(target), maxBytes)
		}
		return localSnapshot{
			RawContent:  []byte(target),
			WireContent: target,
			ContentType: "application/x-symlink",
			Encoding:    "utf-8",
			Type:        remoteTypeSymlink,
			Target:      target,
			Mode:        0o777,
			Hash:        hashBytes([]byte(target)),
			LocalPath:   path,
		}, nil
	}
	if !info.Mode().IsRegular() {
		return localSnapshot{}, fmt.Errorf("unsupported local file type at %s: %s", path, info.Mode().String())
	}
	if includeContent {
		f, err := openLocalRegularNoFollow(localRoot, path)
		if err != nil {
			return localSnapshot{}, err
		}
		openedInfo, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return localSnapshot{}, statErr
		}
		var reader io.Reader = f
		if maxBytes > 0 {
			reader = io.LimitReader(f, maxBytes+1)
		}
		data, readErr := io.ReadAll(reader)
		closeErr := f.Close()
		if readErr != nil {
			return localSnapshot{}, readErr
		}
		if closeErr != nil {
			return localSnapshot{}, closeErr
		}
		if maxBytes > 0 && int64(len(data)) > maxBytes {
			return localSnapshot{}, fmt.Errorf("%w: %s is %d bytes (limit %d)", errLocalSnapshotTooLarge, path, len(data), maxBytes)
		}
		return newLocalSnapshotWithMode(path, data, uint32(openedInfo.Mode().Perm())), nil
	}
	f, err := openLocalRegularNoFollow(localRoot, path)
	if err != nil {
		return localSnapshot{}, err
	}
	defer f.Close()
	openedInfo, statErr := f.Stat()
	if statErr != nil {
		return localSnapshot{}, statErr
	}
	h := sha256.New()
	var reader io.Reader = f
	if maxBytes > 0 {
		reader = io.LimitReader(f, maxBytes+1)
	}
	n, err := io.Copy(h, reader)
	if err != nil {
		return localSnapshot{}, err
	}
	if maxBytes > 0 && n > maxBytes {
		return localSnapshot{}, fmt.Errorf("%w: %s is larger than %d bytes", errLocalSnapshotTooLarge, path, maxBytes)
	}
	return localSnapshot{
		ContentType: detectContentType(path),
		Type:        remoteTypeFile,
		Mode:        uint32(openedInfo.Mode().Perm()),
		Hash:        hex.EncodeToString(h.Sum(nil)),
		LocalPath:   path,
	}, nil
}

func shouldEncodeLocalContentAsBase64(data []byte, contentType string) bool {
	if !utf8.Valid(data) || !isTextLikeContentType(contentType) {
		return true
	}
	if containsNonTextControlBytes(data) {
		return true
	}
	// JSON's HTML-safe encoder expands '<', '>', and '&' to six-byte
	// escapes. A 64 MiB otherwise-valid text file can therefore exceed the
	// 96 MiB request budget even though base64 would fit. Estimate the escaped
	// string size without allocating a second copy and choose base64 whenever
	// the raw representation would overflow the wire cap.
	maxWire := int64(96 << 20)
	if maxWire <= 0 {
		return false
	}
	raw := jsonEscapedStringSize(data) + 4096
	base64Size := int64((len(data)+2)/3*4) + 4096
	return raw > maxWire && base64Size <= maxWire
}

func jsonEscapedStringSize(data []byte) int64 {
	size := int64(0)
	for index := 0; index < len(data); {
		r, width := utf8.DecodeRune(data[index:])
		if width == 0 {
			break
		}
		size += int64(width)
		switch r {
		case '"', '\\':
			size++
		case '\t', '\n', '\r':
			// encoding/json emits these one-byte controls as two-byte
			// escapes (\\t, \\n, or \\r).
			size++
		case '<', '>', '&':
			size += 5 // one byte becomes six bytes (\\u00xx)
		case '\u2028', '\u2029':
			size += 6 - int64(width) // encoding/json emits a six-byte escape
		}
		index += width
	}
	return size
}

func containsNonTextControlBytes(data []byte) bool {
	for _, b := range data {
		switch b {
		case '\t', '\n', '\r':
			continue
		}
		if b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func isTextLikeContentType(contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	switch {
	case strings.HasPrefix(contentType, "text/"):
		return true
	case contentType == "application/json",
		contentType == "application/xml",
		contentType == "application/javascript",
		contentType == "application/x-javascript",
		contentType == "image/svg+xml":
		return true
	default:
		return false
	}
}

func normalizeEncoding(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "", "utf-8", "utf8":
		return ""
	case "base64":
		return value
	default:
		return value
	}
}

func normalizeRemoteType(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), remoteTypeSymlink) {
		return remoteTypeSymlink
	}
	return remoteTypeFile
}

func isSymlinkType(value string) bool {
	return normalizeRemoteType(value) == remoteTypeSymlink
}

func isMaterializableTreeEntryType(value string) bool {
	return value == remoteTypeFile || value == remoteTypeSymlink
}

func decodeRemoteFileContent(file RemoteFile) ([]byte, error) {
	if isSymlinkType(file.Type) {
		if max := maxWritebackBytes(); max > 0 && int64(len(file.Target)) > max {
			return nil, fmt.Errorf("symlink target exceeds %d byte limit", max)
		}
		return []byte(file.Target), nil
	}
	if normalizeEncoding(file.Encoding) != "base64" {
		if max := maxWritebackBytes(); max > 0 && int64(len(file.Content)) > max {
			return nil, fmt.Errorf("remote content exceeds %d byte limit", max)
		}
		return []byte(file.Content), nil
	}
	// DecodedLen is an upper bound: padding can put an exactly-at-limit
	// file two bytes over it. Bound actual decoded bytes instead, also
	// handling permitted CR/LF without allocating an oversized output.
	encoding := base64.StdEncoding
	if !strings.Contains(file.Content, "=") {
		encoding = base64.RawStdEncoding
	}
	var reader io.Reader = base64.NewDecoder(encoding, strings.NewReader(file.Content))
	max := maxWritebackBytes()
	if max > 0 && max < math.MaxInt64 {
		reader = io.LimitReader(reader, max+1)
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if max > 0 && int64(len(decoded)) > max {
		return nil, fmt.Errorf("remote base64 content exceeds %d byte limit", max)
	}
	return decoded, nil
}

func classifyStatusError(err error) *statusError {
	if err == nil {
		return nil
	}
	status := &statusError{
		Kind:    "error",
		Message: err.Error(),
		At:      time.Now().UTC().Format(time.RFC3339Nano),
	}
	var emptyTree *EmptyRemoteTreeError
	if errors.As(err, &emptyTree) {
		status.Kind = "source_unavailable"
		status.Code = "empty_remote_tree"
		return status
	}
	var bootstrapStalled *BootstrapStalledError
	if errors.As(err, &bootstrapStalled) {
		status.Kind = "bootstrap_stalled"
		status.Code = "bootstrap_stall_cycle_limit"
		return status
	}
	var traversalLimit *BootstrapTraversalLimitError
	if errors.As(err, &traversalLimit) {
		status.Kind = "bootstrap_stalled"
		status.Code = "bootstrap_traversal_limit"
		return status
	}
	var malformedPagination *MalformedPaginationError
	if errors.As(err, &malformedPagination) {
		status.Code = "malformed_pagination"
		return status
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		status.StatusCode = httpErr.StatusCode
		status.Code = httpErr.Code
		if httpErr.StatusCode == http.StatusTooManyRequests || httpErr.StatusCode >= 500 {
			status.Kind = "offline"
		} else {
			status.Kind = "http"
		}
		return status
	}
	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) {
		status.Kind = "offline"
		return status
	}
	if errors.Is(err, ErrConflict) {
		status.Kind = "conflict"
	}
	return status
}

func (s *Syncer) logf(format string, args ...any) {
	if s.logger == nil {
		return
	}
	s.logger.Printf("%s", redactSensitiveLogQueryValues(fmt.Sprintf(format, args...)))
}

func (s *Syncer) traceLatency(stage string, started time.Time, fields ...any) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("RELAYFILE_MOUNT_LATENCY_TRACE"))) {
	case "1", "true", "yes", "on":
	default:
		return
	}
	parts := []string{
		"mount_latency",
		"stage=" + strings.TrimSpace(stage),
		fmt.Sprintf("elapsed_ms=%.3f", time.Since(started).Seconds()*1000),
	}
	for index := 0; index+1 < len(fields); index += 2 {
		parts = append(parts, fmt.Sprintf("%v=%v", fields[index], fields[index+1]))
	}
	s.logf("%s", strings.Join(parts, " "))
}

// redactSensitiveLogQueryValues removes bearer/API credentials embedded in
// URLs carried by wrapped transport errors. The WebSocket endpoint currently
// authenticates through a token query parameter, and net/http includes the
// complete request URL in dial failures. Sanitizing at the logging boundary
// preserves the original error for retry and classification while ensuring it
// cannot leak through any Syncer logf call.
func redactSensitiveLogQueryValues(value string) string {
	return sensitiveLogQueryValue.ReplaceAllString(value, `${1}[REDACTED]`)
}

func normalizeRemotePath(path string) string {
	return mountscope.NormalizePath(path)
}

func inferProviderFromRoot(remoteRoot string) string {
	normalized := normalizeRemotePath(remoteRoot)
	if normalized == "/" {
		return ""
	}
	trimmed := strings.TrimPrefix(normalized, "/")
	if trimmed == "" {
		return ""
	}
	if idx := strings.Index(trimmed, "/"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	return strings.TrimSpace(trimmed)
}

func isUnderRemoteRoot(remoteRoot, remotePath string) bool {
	remoteRoot = normalizeRemotePath(remoteRoot)
	remotePath = normalizeRemotePath(remotePath)
	if remoteRoot == "/" {
		return true
	}
	return remotePath == remoteRoot || strings.HasPrefix(remotePath, remoteRoot+"/")
}

func remoteDescendantDepth(remoteRoot, remotePath string) int {
	remoteRoot = normalizeRemotePath(remoteRoot)
	remotePath = normalizeRemotePath(remotePath)
	if remotePath == remoteRoot || !isUnderRemoteRoot(remoteRoot, remotePath) {
		return 0
	}
	relative := strings.TrimPrefix(remotePath, remoteRoot)
	relative = strings.TrimPrefix(relative, "/")
	if relative == "" {
		return 0
	}
	return len(strings.Split(relative, "/"))
}

func remoteToLocalPath(localRoot, remoteRoot, remotePath string) (string, error) {
	return remoteToLocalPathWithShortening(localRoot, remoteRoot, remotePath, true)
}

func remoteToLocalPathWithShortening(localRoot, remoteRoot, remotePath string, shorten bool) (string, error) {
	localRoot = filepath.Clean(localRoot)
	remoteRoot = normalizeRemotePath(remoteRoot)
	remotePath = normalizeRemotePath(remotePath)
	if !isUnderRemoteRoot(remoteRoot, remotePath) {
		return "", fmt.Errorf("remote path %s is outside root %s", remotePath, remoteRoot)
	}
	rel := ""
	if remoteRoot == "/" {
		rel = strings.TrimPrefix(remotePath, "/")
	} else {
		rel = strings.TrimPrefix(remotePath, remoteRoot)
		rel = strings.TrimPrefix(rel, "/")
	}
	if rel == "" {
		return "", fmt.Errorf("remote path %s cannot map to local root", remotePath)
	}
	// Reject path traversal components in the relative path.
	relSlash := filepath.ToSlash(rel)
	if strings.HasPrefix(relSlash, "../") || relSlash == ".." || strings.Contains(relSlash, "/../") {
		return "", fmt.Errorf("path %s escapes local root", remotePath)
	}
	// A provider basename can exceed the local filesystem's NAME_MAX even when
	// the full remote path is valid. Shorten each overlong component
	// deterministically for the mirror. The Syncer resolves the inverse from
	// its persisted remote-path state before writeback, preserving the exact
	// provider name rather than sending the shortened local representation.
	if shorten {
		rel = shortenLocalRelativePath(rel)
	}
	joined := filepath.Join(localRoot, filepath.FromSlash(rel))
	cleanJoined := filepath.Clean(joined)
	// Data-loss guard: a remote path whose only relative component is the
	// basename of the mount directory (e.g. remoteRoot="/" and
	// remotePath="/relayfile-mount" when localRoot=".../relayfile-mount")
	// resolves directly onto the mount root itself. Writing a file there
	// would clobber the entire mount directory. Reject it — only genuine
	// children may map onto the local tree.
	if cleanJoined == localRoot {
		return "", fmt.Errorf("remote path %s resolves onto the mount root %s", remotePath, localRoot)
	}
	// Final safety check: resolved path must be strictly under localRoot.
	if !strings.HasPrefix(cleanJoined, localRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("resolved path %s escapes local root %s", joined, localRoot)
	}
	return joined, nil
}

func (s *Syncer) remoteToLocalPath(remotePath string) (string, error) {
	remotePath = normalizeRemotePath(remotePath)
	if tracked, ok := s.state.Files[remotePath]; ok {
		if strings.TrimSpace(tracked.LocalRelativePath) != "" {
			localPath, err := safeLocalPath(s.localRoot, tracked.LocalRelativePath)
			if err != nil {
				return "", fmt.Errorf("invalid preserved local path for %s: %w", remotePath, err)
			}
			return localPath, nil
		}
		if localPath, rel, found := s.existingPreShorteningLocalPath(remotePath); found {
			tracked.LocalRelativePath = rel
			s.state.Files[remotePath] = tracked
			return localPath, nil
		}
	}
	return s.defaultRemoteToLocalPath(remotePath)
}

func (s *Syncer) existingPreShorteningLocalPath(remotePath string) (string, string, bool) {
	if s.githubWorkingTree != nil ||
		!pathHasComponentLongerThan(remotePath, maxLocalMirrorBasenameBytes) ||
		pathHasComponentLongerThan(remotePath, maxLocalFilesystemBasenameBytes) {
		return "", "", false
	}
	// Migration is only unambiguous when the deterministic post-fix path is
	// absent. If both names exist, keep the shortened mirror authoritative so
	// it cannot reappear in a scan as a new literal remote path.
	defaultPath, err := s.defaultRemoteToLocalPath(remotePath)
	if err != nil {
		return "", "", false
	}
	if _, err := os.Lstat(defaultPath); err == nil || !errors.Is(err, os.ErrNotExist) {
		return "", "", false
	}
	localPath, err := remoteToLocalPathWithShortening(s.localRoot, s.remoteRoot, remotePath, false)
	if err != nil {
		return "", "", false
	}
	info, err := os.Lstat(localPath)
	if err != nil || info.IsDir() {
		return "", "", false
	}
	mappedRemote, err := localToRemotePath(s.localRoot, s.remoteRoot, localPath)
	if err != nil || normalizeRemotePath(mappedRemote) != normalizeRemotePath(remotePath) {
		return "", "", false
	}
	rel, err := filepath.Rel(s.localRoot, localPath)
	if err != nil {
		return "", "", false
	}
	rel = filepath.ToSlash(rel)
	resolved, err := safeLocalPath(s.localRoot, rel)
	if err != nil || filepath.Clean(resolved) != filepath.Clean(localPath) {
		return "", "", false
	}
	return localPath, rel, true
}

func (s *Syncer) defaultRemoteToLocalPath(remotePath string) (string, error) {
	if s.githubWorkingTree != nil {
		if rel, ok := s.githubWorkingTree.remotePathToWorkingTreeRel(remotePath); ok {
			return safeLocalPath(s.localRoot, rel)
		}
	}
	return remoteToLocalPath(s.localRoot, s.remoteRoot, remotePath)
}

func (s *Syncer) trackLocalPathIdentity(remotePath, localPath string, tracked trackedFile) trackedFile {
	if strings.TrimSpace(tracked.LocalRelativePath) != "" || s.githubWorkingTree != nil {
		return tracked
	}
	defaultPath, err := s.defaultRemoteToLocalPath(remotePath)
	if err != nil || filepath.Clean(defaultPath) == filepath.Clean(localPath) {
		return tracked
	}
	mappedRemote, err := localToRemotePath(s.localRoot, s.remoteRoot, localPath)
	if err != nil || normalizeRemotePath(mappedRemote) != normalizeRemotePath(remotePath) {
		return tracked
	}
	rel, err := filepath.Rel(s.localRoot, localPath)
	if err != nil {
		return tracked
	}
	rel = filepath.ToSlash(rel)
	resolved, err := safeLocalPath(s.localRoot, rel)
	if err != nil || filepath.Clean(resolved) != filepath.Clean(localPath) {
		return tracked
	}
	tracked.LocalRelativePath = rel
	return tracked
}

func (s *Syncer) localPathToRemotePath(localPath string, githubPathIndex map[string]string) (string, error) {
	if remotePath, ok := s.trackedRemotePathForLocalPath(localPath); ok {
		return remotePath, nil
	}
	if s.githubWorkingTree != nil {
		rel, err := RelativeRemotePathFromLocalUnderRoot(s.localRoot, s.remoteRoot, localPath)
		if err != nil {
			return "", err
		}
		if remotePath := s.githubRemotePathForWorkingTreeRel(rel.Slash(), githubPathIndex); remotePath != "" {
			return remotePath, nil
		}
		return s.githubWorkingTree.workingTreeRelToRemotePath(rel.Slash()), nil
	}
	return localToRemotePath(s.localRoot, s.remoteRoot, localPath)
}

func (s *Syncer) localRelativeToRemotePath(relativePath string) string {
	relativePath = filepath.ToSlash(strings.TrimSpace(relativePath))
	if localPath, err := safeLocalPath(s.localRoot, relativePath); err == nil {
		if remotePath, ok := s.trackedRemotePathForLocalPath(localPath); ok {
			return remotePath
		}
	}
	if s.githubWorkingTree != nil {
		if remotePath := s.githubRemotePathForWorkingTreeRel(relativePath, nil); remotePath != "" {
			return remotePath
		}
		return s.githubWorkingTree.workingTreeRelToRemotePath(relativePath)
	}
	return normalizeRemotePath(filepath.Join(s.remoteRoot, filepath.FromSlash(relativePath)))
}

// trackedRemotePathForLocalPath reverses deterministic local-name shortening
// through the persisted remote-path keys in mount state. There is no lossless
// stateless encoding from an arbitrary >NAME_MAX basename into <=NAME_MAX
// bytes; state is therefore the Path Contract's authoritative inverse. Sorting
// keeps the result deterministic even in the astronomically unlikely event of
// a truncated SHA-256 collision.
func (s *Syncer) trackedRemotePathForLocalPath(localPath string) (string, bool) {
	want := filepath.Clean(localPath)
	if !localPathMayContainShortenedName(want) {
		return "", false
	}
	var remotePaths []string
	for remotePath := range s.state.Files {
		// Only a remote path with an overlong component can map to a local
		// path containing the shortening marker. Avoid hashing every ordinary
		// tracked file when one shortened path is written back.
		if pathHasComponentLongerThan(remotePath, maxLocalMirrorBasenameBytes) {
			remotePaths = append(remotePaths, remotePath)
		}
	}
	sort.Strings(remotePaths)
	for _, remotePath := range remotePaths {
		mapped, err := s.remoteToLocalPath(remotePath)
		if err == nil && filepath.Clean(mapped) == want {
			return remotePath, true
		}
	}
	return "", false
}

func localPathMayContainShortenedName(localPath string) bool {
	return strings.Contains(localPath, "~rf-")
}

const (
	// POSIX NAME_MAX is commonly 255 bytes. Atomic mirror writes prepend a dot
	// and append a randomized ".tmp-*" suffix, so leave ample headroom for the
	// temporary basename as well as the final target.
	maxLocalMirrorBasenameBytes     = 220
	maxLocalFilesystemBasenameBytes = 255
	localNameHashBytes              = 16
	maxPreservedExtensionBytes      = 32
)

func shortenLocalRelativePath(rel string) string {
	rel = filepath.ToSlash(rel)
	if !pathHasComponentLongerThan(rel, maxLocalMirrorBasenameBytes) {
		return rel
	}
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		parts[i] = shortenLocalBasename(part)
	}
	return strings.Join(parts, "/")
}

func pathHasComponentLongerThan(path string, maxBytes int) bool {
	componentBytes := 0
	for i := 0; i < len(path); i++ {
		if path[i] == '/' {
			if componentBytes > maxBytes {
				return true
			}
			componentBytes = 0
			continue
		}
		componentBytes++
	}
	return componentBytes > maxBytes
}

func shortenLocalBasename(base string) string {
	if len(base) <= maxLocalMirrorBasenameBytes {
		return base
	}
	sum := sha256.Sum256([]byte(base))
	hashSuffix := "~rf-" + hex.EncodeToString(sum[:localNameHashBytes])
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" || len(ext) > maxPreservedExtensionBytes {
		ext = ""
		stem = base
	}
	prefixBytes := maxLocalMirrorBasenameBytes - len(hashSuffix) - len(ext)
	if prefixBytes < 0 {
		prefixBytes = 0
	}
	prefix := truncateValidUTF8(stem, prefixBytes)
	return prefix + hashSuffix + ext
}

func truncateValidUTF8(value string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(value) <= maxBytes {
		return value
	}
	value = value[:maxBytes]
	for value != "" && !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}

func (s *Syncer) githubRemotePathForWorkingTreeRel(rel string, githubPathIndex map[string]string) string {
	if s.githubWorkingTree == nil || len(s.state.Files) == 0 {
		return ""
	}
	rel = filepath.ToSlash(filepath.Clean(filepath.ToSlash(strings.TrimSpace(rel))))
	rel = strings.TrimPrefix(rel, "/")
	if githubPathIndex != nil {
		return githubPathIndex[rel]
	}
	return s.githubWorkingTreePathIndex()[rel]
}

func (s *Syncer) githubWorkingTreePathIndex() map[string]string {
	if s.githubWorkingTree == nil || len(s.state.Files) == 0 {
		return nil
	}
	index := map[string]string{}
	revisions := map[string]string{}
	paths := make([]string, 0, len(s.state.Files))
	for remotePath := range s.state.Files {
		paths = append(paths, remotePath)
	}
	sort.Strings(paths)
	for _, remotePath := range paths {
		rel, ok := s.githubWorkingTree.remotePathToWorkingTreeRel(remotePath)
		if !ok {
			continue
		}
		current := index[rel]
		revision := s.state.Files[remotePath].Revision
		if current == "" || s.githubWorkingTreePathCandidatePreferred(remotePath, revision, current, revisions[rel]) {
			index[rel] = remotePath
			revisions[rel] = revision
		}
	}
	return index
}

func (s *Syncer) githubWorkingTreePathCandidatePreferred(candidatePath, candidateRevision, currentPath, currentRevision string) bool {
	candidateMatchesHead := s.githubWorkingTreeRemotePathMatchesHead(candidatePath)
	currentMatchesHead := s.githubWorkingTreeRemotePathMatchesHead(currentPath)
	if candidateMatchesHead != currentMatchesHead {
		return candidateMatchesHead
	}
	return revisionAdvances(currentRevision, candidateRevision)
}

func (s *Syncer) githubWorkingTreeRemotePathMatchesHead(remotePath string) bool {
	if s.githubWorkingTree == nil {
		return false
	}
	headSHA := strings.TrimSpace(s.githubWorkingTree.HeadSHA)
	if headSHA == "" {
		return false
	}
	return strings.HasSuffix(normalizeRemotePath(remotePath), "@"+headSHA+".json")
}

func (s *Syncer) githubWorkingTreeRemotePathHasStaleHead(remotePath string) bool {
	if s.githubWorkingTree == nil {
		return false
	}
	headSHA := strings.TrimSpace(s.githubWorkingTree.HeadSHA)
	if headSHA == "" {
		return false
	}
	normalized := normalizeRemotePath(remotePath)
	if strings.HasSuffix(normalized, "@"+headSHA+".json") {
		return false
	}
	if _, ok := s.githubWorkingTree.remotePathToWorkingTreeRel(normalized); !ok {
		return false
	}
	return true
}

func safeLocalPath(localRoot, rel string) (string, error) {
	localRoot = filepath.Clean(localRoot)
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	if rel == "" || rel == "." || strings.HasPrefix(rel, "/") {
		return "", fmt.Errorf("invalid working tree path %q", rel)
	}
	cleanRel := filepath.ToSlash(filepath.Clean(rel))
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || strings.Contains(cleanRel, "/../") {
		return "", fmt.Errorf("path %s escapes local root", rel)
	}
	joined := filepath.Join(localRoot, filepath.FromSlash(cleanRel))
	cleanJoined := filepath.Clean(joined)
	if cleanJoined == localRoot {
		return "", fmt.Errorf("path %s resolves onto the mount root %s", rel, localRoot)
	}
	if !strings.HasPrefix(cleanJoined, localRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("resolved path %s escapes local root %s", joined, localRoot)
	}
	if err := ensureNoSymlinkParents(localRoot, cleanJoined); err != nil {
		return "", err
	}
	return cleanJoined, nil
}

// ensureNoSymlinkParents prevents MkdirAll, Open, and Rename from following
// an attacker-controlled directory link that already exists beneath the
// mount. The final path itself may be a symlink because materialization
// atomically replaces that entry; every existing ancestor must be a real
// directory rooted at localRoot.
func ensureNoSymlinkParents(localRoot, localPath string) error {
	root, err := filepath.Abs(filepath.Clean(localRoot))
	if err != nil {
		return err
	}
	pathAbs, err := filepath.Abs(filepath.Clean(localPath))
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, pathAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("path %s escapes local root %s", localPath, localRoot)
	}
	if info, statErr := os.Lstat(root); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("mount root %s is a symlink", localRoot)
	}
	parts := strings.Split(rel, string(filepath.Separator))
	current := root
	for index, part := range parts {
		if part == "" || (index == len(parts)-1) {
			break
		}
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		if errors.Is(statErr, os.ErrNotExist) {
			break
		}
		if errors.Is(statErr, syscall.ENOTDIR) {
			return nil
		}
		if statErr != nil {
			return statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path component %s is a symlink", current)
		}
		// A regular-file collision is handled by the existing materialization
		// quarantine path. Only symlink ancestors are rejected here because
		// they can redirect a supposedly rooted write outside the mount.
	}
	return nil
}

func ensureNoSymlinkPathComponents(localRoot, localPath string) error {
	root, err := filepath.Abs(filepath.Clean(localRoot))
	if err != nil {
		return err
	}
	pathAbs, err := filepath.Abs(filepath.Clean(localPath))
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, pathAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("path %s escapes local root %s", localPath, localRoot)
	}
	current := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		if errors.Is(statErr, os.ErrNotExist) {
			break
		}
		if statErr != nil {
			return statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path component %s is a symlink", current)
		}
	}
	return nil
}

func detectGithubWorkingTreeMount(remoteRoot string) *githubWorkingTreeMount {
	remoteRoot = normalizeRemotePath(remoteRoot)
	segments := strings.Split(strings.Trim(remoteRoot, "/"), "/")
	if len(segments) != 5 || segments[0] != "github" || segments[1] != "repos" || segments[4] != "contents" {
		return nil
	}
	owner, err := url.PathUnescape(segments[2])
	if err != nil || strings.TrimSpace(owner) == "" {
		return nil
	}
	repo, err := url.PathUnescape(segments[3])
	if err != nil || strings.TrimSpace(repo) == "" {
		return nil
	}
	repoRoot := normalizeRemotePath(strings.Join(segments[:4], "/"))
	return &githubWorkingTreeMount{
		Owner:        owner,
		Repo:         repo,
		RepoRoot:     repoRoot,
		ContentsRoot: remoteRoot,
	}
}

func (g *githubWorkingTreeMount) cloneSentinelPath() string {
	return normalizeRemotePath(g.RepoRoot + "/.relayfile/clone.json")
}

func (g *githubWorkingTreeMount) legacyMetaPath() string {
	return normalizeRemotePath(g.RepoRoot + "/meta.json")
}

func (g *githubWorkingTreeMount) remotePathToWorkingTreeRel(remotePath string) (string, bool) {
	remotePath = normalizeRemotePath(remotePath)
	if !isUnderRemoteRoot(g.ContentsRoot, remotePath) {
		return "", false
	}
	rel := strings.TrimPrefix(remotePath, g.ContentsRoot)
	rel = strings.TrimPrefix(rel, "/")
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", false
	}
	suffix := "@" + strings.TrimSpace(g.HeadSHA) + ".json"
	if strings.TrimSpace(g.HeadSHA) != "" && strings.HasSuffix(rel, suffix) {
		rel = strings.TrimSuffix(rel, suffix)
	} else if idx := strings.LastIndex(rel, "@"); idx >= 0 && strings.HasSuffix(rel, ".json") {
		rel = rel[:idx]
	} else {
		return "", false
	}
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		decoded, err := url.PathUnescape(part)
		if err != nil {
			return "", false
		}
		parts[i] = decoded
	}
	return filepath.ToSlash(filepath.Clean(strings.Join(parts, "/"))), true
}

func (g *githubWorkingTreeMount) workingTreeRelToRemotePath(rel string) string {
	rel = filepath.ToSlash(strings.TrimSpace(filepath.Clean(filepath.ToSlash(rel))))
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || rel == "." {
		return g.ContentsRoot
	}
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	suffix := ""
	if strings.TrimSpace(g.HeadSHA) != "" {
		suffix = "@" + strings.TrimSpace(g.HeadSHA) + ".json"
	}
	parts[len(parts)-1] += suffix
	return normalizeRemotePath(g.ContentsRoot + "/" + strings.Join(parts, "/"))
}

func localToRemotePath(localRoot, remoteRoot, localPath string) (string, error) {
	// Boundary gate: route through the typed RelativeRemotePath constructor
	// so the round-trip-onto-root collision (a child whose name equals the
	// mount-dir basename) is rejected by construction. Existing callers
	// still receive the legacy string return value; the newtype is purely
	// defensive here. Empty / "." / leading-".." paths are also rejected.
	typed, err := RelativeRemotePathFromLocalUnderRoot(localRoot, remoteRoot, localPath)
	if err != nil {
		return "", err
	}
	rel := typed.Slash()
	remoteRoot = normalizeRemotePath(remoteRoot)
	var remotePath string
	if remoteRoot == "/" {
		remotePath = normalizeRemotePath("/" + rel)
	} else {
		remotePath = normalizeRemotePath(remoteRoot + "/" + rel)
	}
	// Data-loss guard: refuse to generate a remote path that would
	// round-trip back onto the mount root via remoteToLocalPath. This
	// happens when a child file's name equals the mount-dir basename
	// (e.g. localRoot=".../relayfile-mount" with a child
	// "relayfile-mount" mapping to remote "/relayfile-mount", which
	// then resolves back onto the root directory).
	if back, err := remoteToLocalPath(localRoot, remoteRoot, remotePath); err != nil {
		return "", fmt.Errorf("local path %s maps to a remote path that escapes the mount root: %w", localPath, err)
	} else if filepath.Clean(back) == filepath.Clean(localRoot) {
		return "", fmt.Errorf("local path %s maps to remote %s which round-trips onto the mount root", localPath, remotePath)
	}
	return remotePath, nil
}

// assertNotMountRoot is a defense-in-depth guard: it returns an error if
// localPath, once cleaned, equals the mount root. Callers that mutate the
// filesystem (writes, deletes) invoke this to ensure a malformed or
// adversarial remote path can never operate on the mount directory itself.
func (s *Syncer) assertNotMountRoot(localPath string) error {
	if filepath.Clean(localPath) == filepath.Clean(s.localRoot) {
		s.state.Counters.DeniedRootTarget++
		return fmt.Errorf("refusing filesystem operation on mount root %s", s.localRoot)
	}
	return nil
}

func detectContentType(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".md" || ext == ".markdown" {
		return "text/markdown"
	}
	// Go's MIME registry maps .ts to video/mp2t (MPEG transport stream),
	// but in a source workspace this extension conventionally denotes a
	// TypeScript text file. Prefer the source-code meaning so text handling
	// and mount rollout merge eligibility are correct.
	if ext == ".ts" {
		return "text/typescript"
	}
	m := mime.TypeByExtension(ext)
	if m == "" {
		return "text/plain"
	}
	if idx := strings.Index(m, ";"); idx >= 0 {
		m = m[:idx]
	}
	return m
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hashString(s string) string {
	return hashBytes([]byte(s))
}

func correlationID() string {
	return fmt.Sprintf("mount_%d", time.Now().UnixNano())
}

// websocketURL builds the /fs/ws dial URL. remoteRoot scopes the subscription
// to the mount's own subtree: the server authorizes an unscoped dial (no
// ?path=) against a workspace-WIDE fs:read capability, so a path-scoped mount
// token is rejected with 403 and the daemon silently falls back to polling.
func (c *HTTPClient) websocketURL(workspaceID, cursor, remoteRoot string) (string, error) {
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return "", err
	}
	switch base.Scheme {
	case "http":
		base.Scheme = "ws"
	case "https":
		base.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported base url scheme %q", base.Scheme)
	}
	base.Path = fmt.Sprintf("/v1/workspaces/%s/fs/ws", url.PathEscape(workspaceID))
	// TODO: Remove query-param token once server supports Authorization header on WS upgrade.
	q := url.Values{}
	q.Set("token", c.Token())
	if cursor = strings.TrimSpace(cursor); cursor != "" {
		q.Set("cursor", cursor)
	} else {
		// A fresh socket must begin at the live edge. Omitting both cursor and
		// from=now asks the server's legacy default to replay history, which
		// can turn startup into an unbounded event catch-up before bootstrap.
		q.Set("from", "now")
	}
	// Root mounts keep the historical unscoped dial: the server treats a
	// missing/"/" path as the workspace-wide subscription those tokens carry.
	//
	// Scoped mounts send two filters. The server ORs them when matching events
	// but authorizes against the FIRST, so the bare root leads (that is what
	// the mount token is scoped to) and the subtree glob follows. The glob is
	// required because the matcher compares segment counts, not prefixes:
	// "/a" does not match "/a/b.md", so without it a scoped mount would
	// authorize successfully and then receive nothing.
	if root := normalizeRemotePath(remoteRoot); root != "" && root != "/" {
		q.Add("path", root)
		q.Add("path", strings.TrimSuffix(root, "/")+"/**")
	}
	base.RawQuery = q.Encode()
	return base.String(), nil
}

type webSocketDialError struct {
	err        error
	retryAfter time.Duration
}

func (e webSocketDialError) Error() string {
	if e.err == nil {
		return "websocket dial failed"
	}
	// WebSocket authentication currently uses a query parameter. Dial errors
	// include the full request URL and escape Syncer's logger when callers log
	// the returned maintenance error themselves, so redact at the error boundary.
	return redactSensitiveLogQueryValues(e.err.Error())
}

func (e webSocketDialError) Unwrap() error {
	return e.err
}

func retryAfterFromResponse(response *http.Response) time.Duration {
	if response == nil {
		return 0
	}
	return parseRetryAfter(response.Header.Get("Retry-After"))
}

func (c *HTTPClient) retryDelay(attempt int, retryAfterHeader string) time.Duration {
	maxDelay := c.maxDelay
	if maxDelay <= 0 {
		maxDelay = defaultRetryAfterMaxDelay
	}
	retryAfter := parseRetryAfter(retryAfterHeader)
	delay := c.baseDelay
	if delay <= 0 {
		delay = 100 * time.Millisecond
	}
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= maxDelay {
			delay = maxDelay
			break
		}
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	jittered := jitter.UpTo(delay)
	if retryAfter > jittered {
		return retryAfter
	}
	return jittered
}

func parseRetryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(header); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if ts, err := time.Parse(time.RFC1123, header); err == nil {
		delta := time.Until(ts)
		if delta > 0 {
			return delta
		}
	}
	return 0
}

func waitWithContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// atomicTempPattern returns the pattern writeFileAtomic passes to
// os.CreateTemp for a given target path. Extracted so the temp-naming
// contract can be unit-tested directly — by the time writeFileAtomic
// returns, the temp file has already been renamed or removed, so an
// after-the-fact ReadDir cannot observe it.
//
// The pattern always produces a hidden temp (single-dot prefix), even
// when the target itself is hidden. Pre-fix, this function double-
// prefixed dot-leading targets and produced
// "..relayfile-mount-state.json.tmp-*", which the file watcher's
// shouldSkip didn't recognize as internal.
func atomicTempPattern(path string) string {
	// A user-created basename may be valid at 221-255 bytes even though
	// prefixing it and appending the randomized temp suffix would exceed the
	// filesystem's NAME_MAX. The temp name does not participate in the Path
	// Contract, so shorten only the disposable temp basename.
	base := shortenLocalBasename(filepath.Base(path))
	if !strings.HasPrefix(base, ".") {
		base = "." + base
	}
	return base + ".tmp-*"
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmpFile, err := os.CreateTemp(dir, atomicTempPattern(path))
	if err != nil {
		return err
	}
	tmpName := tmpFile.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Chmod(mode); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	// Data-loss guard: never rename a file over an existing directory.
	// os.Rename onto a directory would (on some platforms) or would
	// otherwise be the mechanism by which the mount root was clobbered
	// by an 11MB file. If the target exists and is a directory, refuse.
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		return fmt.Errorf("refusing to replace directory %s with a file: %w", path, os.ErrExist)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	committed = true
	return nil
}

// maxSymlinkChainHops bounds how many in-root links validateSymlinkTarget
// follows through a chain such as GEMINI.md -> CLAUDE.md -> AGENTS.md, so a
// cycle is refused instead of recursing forever.
const maxSymlinkChainHops = 8

func validateSymlinkTarget(localRoot, localPath, target string) error {
	return validateSymlinkTargetHops(localRoot, localPath, target, 0)
}

func validateSymlinkTargetHops(localRoot, localPath, target string, hops int) error {
	if target == "" || strings.ContainsRune(target, '\x00') || strings.ContainsAny(target, "\r\n") {
		return errors.New("empty or control-character target")
	}
	normalizedTarget := strings.ReplaceAll(target, "\\", "/")
	if filepath.IsAbs(target) || path.IsAbs(normalizedTarget) || filepath.VolumeName(target) != "" || isWindowsDrivePath(normalizedTarget) {
		return errors.New("absolute target is not allowed")
	}
	resolved := filepath.Clean(filepath.Join(filepath.Dir(localPath), filepath.FromSlash(target)))
	root, err := filepath.Abs(localRoot)
	if err != nil {
		return err
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return errors.New("target escapes the mount root")
	}
	// Only the target's directories must be real: a symlinked directory there
	// could redirect the link outside the mount. The target itself may be
	// another link (a chain), because creating a link never follows its
	// target; that next hop is validated by the same rules instead of being
	// refused, so the verdict no longer depends on whether it was
	// materialized first.
	if resolved != root {
		if err := ensureNoSymlinkPathComponents(localRoot, filepath.Dir(resolved)); err != nil {
			return fmt.Errorf("target traverses a symlinked path component: %w", err)
		}
		if info, statErr := os.Lstat(resolved); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			if hops >= maxSymlinkChainHops {
				return fmt.Errorf("symlink chain exceeds %d hops", maxSymlinkChainHops)
			}
			next, err := os.Readlink(resolved)
			if err != nil {
				return err
			}
			if err := validateSymlinkTargetHops(localRoot, resolved, next, hops+1); err != nil {
				return fmt.Errorf("chained target %s: %w", relative, err)
			}
		}
	}
	if err := ensureNoSymlinkParents(localRoot, localPath); err != nil {
		return fmt.Errorf("symlink path traverses a symlinked parent: %w", err)
	}
	return nil
}

// filepath.VolumeName is intentionally host-specific. Symlink targets are a
// wire contract, so reject Windows drive prefixes even when the mount runs on
// Unix (where filepath.VolumeName("C:/...") is empty).
func isWindowsDrivePath(target string) bool {
	return len(target) >= 2 && ((target[0] >= 'a' && target[0] <= 'z') || (target[0] >= 'A' && target[0] <= 'Z')) && target[1] == ':'
}
