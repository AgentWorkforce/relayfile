package mountsync

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/agentworkforce/relayfile/internal/safefs"
)

const (
	defaultOutboxMaxAttempts = 5
	outboxBackoffBase        = 500 * time.Millisecond
	outboxBackoffMax         = 30 * time.Second

	outboxCapabilitiesSchemaVersion = 2
)

type outboxStatus string

const (
	outboxStatusPending outboxStatus = "pending"
	outboxStatusAcked   outboxStatus = "acked"
	outboxStatusFailed  outboxStatus = "failed"
)

type outboxRecord struct {
	CommandID         string       `json:"commandId"`
	WorkspaceID       string       `json:"workspaceId"`
	RemotePath        string       `json:"remotePath"`
	ContentType       string       `json:"contentType"`
	Content           string       `json:"content"`
	Encoding          string       `json:"encoding,omitempty"`
	Type              string       `json:"type,omitempty"`
	Target            string       `json:"target,omitempty"`
	Mode              uint32       `json:"mode,omitempty"`
	Hash              string       `json:"hash"`
	Exists            bool         `json:"exists"`
	Status            outboxStatus `json:"status"`
	FirstSeenAt       string       `json:"firstSeenAt"`
	LastAttemptAt     string       `json:"lastAttemptAt,omitempty"`
	NextAttemptAt     string       `json:"nextAttemptAt,omitempty"`
	AttemptCount      int          `json:"attemptCount"`
	ReceiptPollCount  int          `json:"receiptPollCount,omitempty"`
	LastError         string       `json:"lastError,omitempty"`
	NeedsAttention    bool         `json:"needsAttention,omitempty"`
	OpID              string       `json:"opId,omitempty"`
	DispatchStatus    string       `json:"dispatchStatus,omitempty"`
	AckedAt           string       `json:"ackedAt,omitempty"`
	Revision          string       `json:"revision,omitempty"`
	CorrelationID     string       `json:"correlationId,omitempty"`
	LocalRelativePath string       `json:"localRelativePath,omitempty"`
	// ExpectedRevision is the base revision this record's edit was made
	// against — the tracked (last-known-synced) revision at the moment the
	// local change was detected, or "0" if the path had no prior tracked
	// state (a genuinely new local file). Sent as BulkWriteFile.IfMatch so
	// the server can detect a write that raced another writer instead of
	// silently overwriting it. Set once at record creation; never mutated.
	ExpectedRevision string `json:"expectedRevision,omitempty"`
}

type outboxSummary struct {
	Pending        int `json:"pending"`
	NeedsAttention int `json:"needsAttention"`
	Failed         int `json:"failed"`
	Acked          int `json:"acked"`
}

type outboxCapabilities struct {
	SchemaVersion    int  `json:"schemaVersion"`
	DispatchReceipts bool `json:"dispatchReceipts"`
}

func (s *Syncer) outboxPendingDir() string { return filepath.Join(s.outboxDir, "pending") }
func (s *Syncer) outboxAckedDir() string   { return filepath.Join(s.outboxDir, "acked") }
func (s *Syncer) outboxFailedDir() string  { return filepath.Join(s.outboxDir, "failed") }
func (s *Syncer) outboxAttentionDir() string {
	return filepath.Join(s.outboxDir, "attention")
}
func (s *Syncer) outboxCapabilitiesPath() string {
	return filepath.Join(s.outboxDir, "capabilities.json")
}

func (s *Syncer) ensureOutboxDirs() error {
	for _, dir := range []string{s.outboxDir, s.outboxPendingDir(), s.outboxAckedDir(), s.outboxFailedDir(), s.outboxAttentionDir()} {
		if err := safefs.MkdirShared(dir); err != nil {
			return err
		}
	}
	if err := s.ensureOutboxCapabilities(); err != nil {
		return err
	}
	return nil
}

func (s *Syncer) ensureOutboxCapabilities() error {
	capabilities := outboxCapabilities{
		SchemaVersion:    outboxCapabilitiesSchemaVersion,
		DispatchReceipts: true,
	}
	data, err := json.Marshal(capabilities)
	if err != nil {
		return err
	}
	path := s.outboxCapabilitiesPath()
	existing, err := safefs.ReadUnder(s.outboxDir, filepath.Base(path))
	if err == nil {
		// Compare decoded values rather than raw bytes so a field reorder or
		// whitespace difference does not cause a spurious rewrite.
		var current outboxCapabilities
		if json.Unmarshal(existing, &current) == nil && current == capabilities {
			return nil
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeFileAtomic(path, data, 0o644)
}

func (s *Syncer) pendingOutboxPath(commandID string) string {
	return filepath.Join(s.outboxPendingDir(), commandID+".json")
}

func (s *Syncer) ackedOutboxPath(commandID string) string {
	return filepath.Join(s.outboxAckedDir(), commandID+".json")
}

func (s *Syncer) failedOutboxPath(commandID string) string {
	return filepath.Join(s.outboxFailedDir(), commandID+".json")
}

func (s *Syncer) outboxAttentionPath(commandID string) string {
	return filepath.Join(s.outboxAttentionDir(), commandID+".marker")
}

func (s *Syncer) saveOutboxRecord(record outboxRecord) error {
	if err := s.ensureOutboxDirs(); err != nil {
		return err
	}
	if strings.TrimSpace(record.CommandID) == "" {
		return errors.New("mountsync: outbox command id is required")
	}
	record.Status = outboxStatusPending
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.pendingOutboxPath(record.CommandID), data, 0o644); err != nil {
		return err
	}
	s.cachePendingOutboxRecord(record)
	return nil
}

func (s *Syncer) readOutboxRecord(path string) (outboxRecord, error) {
	data, err := safefs.ReadUnder(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return outboxRecord{}, err
	}
	var record outboxRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return outboxRecord{}, err
	}
	record.RemotePath = normalizeRemotePath(record.RemotePath)
	record.CommandID = strings.TrimSpace(record.CommandID)
	record.WorkspaceID = strings.TrimSpace(record.WorkspaceID)
	record.ContentType = strings.TrimSpace(record.ContentType)
	record.Encoding = normalizeEncoding(record.Encoding)
	record.Type = normalizeRemoteType(record.Type)
	record.Hash = strings.TrimSpace(record.Hash)
	record.OpID = strings.TrimSpace(record.OpID)
	record.DispatchStatus = strings.TrimSpace(record.DispatchStatus)
	record.CorrelationID = strings.TrimSpace(record.CorrelationID)
	if record.CorrelationID == "" {
		record.CorrelationID = record.CommandID
	}
	if record.Status == "" {
		record.Status = outboxStatusPending
	}
	return record, nil
}

func (s *Syncer) listPendingOutboxRecords() ([]outboxRecord, error) {
	if err := s.ensureOutboxDirs(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.outboxPendingDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	records := make([]outboxRecord, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		record, err := s.readOutboxRecord(filepath.Join(s.outboxPendingDir(), entry.Name()))
		if err != nil {
			return nil, err
		}
		if record.Status == outboxStatusPending {
			records = append(records, record)
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].FirstSeenAt == records[j].FirstSeenAt {
			return records[i].CommandID < records[j].CommandID
		}
		return records[i].FirstSeenAt < records[j].FirstSeenAt
	})
	return records, nil
}

func (s *Syncer) findPendingOutboxByPath(remotePath string) ([]outboxRecord, error) {
	remotePath = normalizeRemotePath(remotePath)
	if err := s.ensurePendingOutboxIndex(); err != nil {
		return nil, err
	}
	s.outboxIndexMu.Lock()
	byCommand := s.outboxByPath[remotePath]
	matched := make([]outboxRecord, 0, len(byCommand))
	for _, record := range byCommand {
		matched = append(matched, record)
	}
	s.outboxIndexMu.Unlock()
	sortOutboxRecords(matched)
	return matched, nil
}

func (s *Syncer) ensurePendingOutboxIndex() error {
	s.outboxIndexMu.Lock()
	defer s.outboxIndexMu.Unlock()
	if s.outboxIndexLoaded {
		return nil
	}
	records, err := s.listPendingOutboxRecords()
	if err != nil {
		return err
	}
	if s.outboxByPath == nil {
		s.outboxByPath = make(map[string]map[string]outboxRecord)
	}
	for _, record := range records {
		s.cachePendingOutboxRecordLocked(record)
	}
	s.outboxIndexLoaded = true
	return nil
}

func (s *Syncer) cachePendingOutboxRecord(record outboxRecord) {
	s.outboxIndexMu.Lock()
	defer s.outboxIndexMu.Unlock()
	s.cachePendingOutboxRecordLocked(record)
}

func (s *Syncer) cachePendingOutboxRecordLocked(record outboxRecord) {
	remotePath := normalizeRemotePath(record.RemotePath)
	commandID := strings.TrimSpace(record.CommandID)
	if remotePath == "/" || commandID == "" {
		return
	}
	if s.outboxByPath == nil {
		s.outboxByPath = make(map[string]map[string]outboxRecord)
	}
	if s.outboxByPath[remotePath] == nil {
		s.outboxByPath[remotePath] = make(map[string]outboxRecord)
	}
	record.RemotePath = remotePath
	record.CommandID = commandID
	s.outboxByPath[remotePath][commandID] = record
}

func (s *Syncer) removePendingOutboxRecordFromCache(record outboxRecord) {
	s.outboxIndexMu.Lock()
	defer s.outboxIndexMu.Unlock()
	remotePath := normalizeRemotePath(record.RemotePath)
	byCommand := s.outboxByPath[remotePath]
	delete(byCommand, strings.TrimSpace(record.CommandID))
	if len(byCommand) == 0 {
		delete(s.outboxByPath, remotePath)
	}
}

func sortOutboxRecords(records []outboxRecord) {
	sort.Slice(records, func(i, j int) bool {
		if records[i].FirstSeenAt == records[j].FirstSeenAt {
			return records[i].CommandID < records[j].CommandID
		}
		return records[i].FirstSeenAt < records[j].FirstSeenAt
	})
}

func (s *Syncer) ensureOutboxRecord(pending pendingBulkWrite) (outboxRecord, error) {
	matches, err := s.findPendingOutboxByPath(pending.remotePath)
	if err != nil {
		return outboxRecord{}, err
	}
	for _, record := range matches {
		if record.Hash == pending.snapshot.Hash &&
			record.Type == normalizeRemoteType(pending.snapshot.Type) &&
			record.Target == pending.snapshot.Target &&
			record.Mode == pending.snapshot.Mode {
			// Stability rule: once a command exists, the persisted record is
			// the sole source of truth for commandId across reconnect/restart.
			return record, nil
		}
		if err := s.skipOutboxRecord(record, "superseded_by_newer_local_content"); err != nil {
			return outboxRecord{}, err
		}
	}
	now := s.now().UTC().Format(time.RFC3339Nano)
	// Default to create-only ("0"): the local side has no confirmed remote
	// revision for this path, so the fail-safe precondition is "only succeed
	// if the path is still absent" — never force. This also covers
	// pending.exists=true with an empty tracked.Revision (e.g. a tracked
	// entry left over from a create whose write was ACL-denied before ever
	// syncing a revision): using "*" there would let this local write
	// silently overwrite a genuinely different file another writer created
	// at the same path in the meantime, exactly the race this check exists
	// to catch.
	expectedRevision := "0"
	if pending.exists && pending.tracked.Revision != "" {
		expectedRevision = pending.tracked.Revision
	}
	record := outboxRecord{
		CommandID:         newOutboxCommandID(s.workspace, pending.remotePath, pending.snapshot.Hash, now),
		WorkspaceID:       s.workspace,
		RemotePath:        pending.remotePath,
		ContentType:       pending.snapshot.ContentType,
		Content:           pending.snapshot.WireContent,
		Encoding:          normalizeEncoding(pending.snapshot.Encoding),
		Type:              normalizeRemoteType(pending.snapshot.Type),
		Target:            pending.snapshot.Target,
		Mode:              pending.snapshot.Mode,
		Hash:              pending.snapshot.Hash,
		Exists:            pending.exists,
		Status:            outboxStatusPending,
		FirstSeenAt:       now,
		CorrelationID:     "",
		LocalRelativePath: pending.tracked.LocalRelativePath,
		ExpectedRevision:  expectedRevision,
	}
	record.CorrelationID = record.CommandID
	if err := s.saveOutboxRecord(record); err != nil {
		return outboxRecord{}, err
	}
	return record, nil
}

func newOutboxCommandID(workspaceID, remotePath, hash, firstSeenAt string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		strings.TrimSpace(workspaceID),
		normalizeRemotePath(remotePath),
		strings.TrimSpace(hash),
		strings.TrimSpace(firstSeenAt),
	}, "\x00")))
	return "mountcmd_" + hex.EncodeToString(sum[:])[:32]
}

func (s *Syncer) incrementOutboxAttempt(record outboxRecord, err error) error {
	record.AttemptCount++
	now := s.now().UTC()
	record.LastAttemptAt = now.Format(time.RFC3339Nano)
	record.LastError = sanitizeOutboxError(err)
	if record.AttemptCount >= s.maxOutboxAttemptsValue() {
		record.NeedsAttention = true
		record.NextAttemptAt = ""
	} else {
		record.NextAttemptAt = now.Add(outboxBackoff(record.AttemptCount)).Format(time.RFC3339Nano)
	}
	return s.saveOutboxRecord(record)
}

func (s *Syncer) scheduleOutboxReceiptPoll(record outboxRecord, err error) error {
	record.ReceiptPollCount++
	now := s.now().UTC()
	record.LastAttemptAt = now.Format(time.RFC3339Nano)
	record.LastError = sanitizeOutboxError(err)
	record.NextAttemptAt = now.Add(outboxBackoff(record.ReceiptPollCount)).Format(time.RFC3339Nano)
	return s.saveOutboxRecord(record)
}

func migrateLegacyMissingReceipt(record *outboxRecord) bool {
	if record == nil || record.Status != outboxStatusPending ||
		!record.NeedsAttention || strings.TrimSpace(record.OpID) == "" ||
		strings.TrimSpace(record.DispatchStatus) != "not_found" {
		return false
	}
	record.AttemptCount = 0
	record.ReceiptPollCount = 0
	record.NeedsAttention = false
	record.LastError = ""
	record.NextAttemptAt = ""
	return true
}

func outboxBackoff(attempt int) time.Duration {
	if attempt <= 0 {
		return outboxBackoffBase
	}
	delay := outboxBackoffBase
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= outboxBackoffMax {
			return outboxBackoffMax
		}
	}
	return delay
}

func sanitizeOutboxError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	if len(msg) > 500 {
		msg = msg[:500]
	}
	return msg
}

func (s *Syncer) outboxDue(record outboxRecord, now time.Time) bool {
	if record.NeedsAttention || record.AttemptCount >= s.maxOutboxAttemptsValue() {
		return false
	}
	if strings.TrimSpace(record.NextAttemptAt) == "" {
		return true
	}
	next, err := time.Parse(time.RFC3339Nano, record.NextAttemptAt)
	if err != nil {
		return true
	}
	return !now.Before(next)
}

func (s *Syncer) ackOutboxRecord(record outboxRecord, revision, correlationID string) error {
	if err := s.ensureOutboxDirs(); err != nil {
		return err
	}
	record.Status = outboxStatusAcked
	record.AckedAt = s.now().UTC().Format(time.RFC3339Nano)
	record.DispatchStatus = "succeeded"
	record.Revision = strings.TrimSpace(revision)
	if strings.TrimSpace(correlationID) != "" {
		record.CorrelationID = strings.TrimSpace(correlationID)
	}
	record.NeedsAttention = false
	record.ReceiptPollCount = 0
	record.LastError = ""
	record.NextAttemptAt = ""
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.ackedOutboxPath(record.CommandID), data, 0o644); err != nil {
		return err
	}
	if err := os.Remove(s.pendingOutboxPath(record.CommandID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.removePendingOutboxRecordFromCache(record)
	if err := os.Remove(s.outboxAttentionPath(record.CommandID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Syncer) skipOutboxRecord(record outboxRecord, reason string) error {
	if err := s.ensureOutboxDirs(); err != nil {
		return err
	}
	record.Status = outboxStatusAcked
	record.AckedAt = s.now().UTC().Format(time.RFC3339Nano)
	record.DispatchStatus = strings.TrimSpace(reason)
	record.Revision = ""
	record.CorrelationID = ""
	record.NeedsAttention = false
	record.ReceiptPollCount = 0
	record.LastError = ""
	record.NextAttemptAt = ""
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.ackedOutboxPath(record.CommandID), data, 0o644); err != nil {
		return err
	}
	if err := os.Remove(s.pendingOutboxPath(record.CommandID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.removePendingOutboxRecordFromCache(record)
	if err := os.Remove(s.outboxAttentionPath(record.CommandID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Syncer) failOutboxRecord(record outboxRecord, reason string) error {
	record.NeedsAttention = false
	return s.saveFailedOutboxRecord(record, reason)
}

func (s *Syncer) failOutboxRecordNeedsAttention(record outboxRecord, reason string) error {
	record.NeedsAttention = true
	return s.saveFailedOutboxRecord(record, reason)
}

func (s *Syncer) saveFailedOutboxRecord(record outboxRecord, reason string) error {
	if err := s.ensureOutboxDirs(); err != nil {
		return err
	}
	record.Status = outboxStatusFailed
	record.LastError = strings.TrimSpace(reason)
	record.NextAttemptAt = ""
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if record.NeedsAttention {
		if err := writeFileAtomic(s.outboxAttentionPath(record.CommandID), []byte("attention\n"), 0o644); err != nil {
			return err
		}
	}
	if err := writeFileAtomic(s.failedOutboxPath(record.CommandID), data, 0o644); err != nil {
		return err
	}
	if !record.NeedsAttention {
		if err := os.Remove(s.outboxAttentionPath(record.CommandID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Remove(s.pendingOutboxPath(record.CommandID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.removePendingOutboxRecordFromCache(record)
	return nil
}

func (s *Syncer) summarizeOutbox() outboxSummary {
	var summary outboxSummary
	pending, err := s.listPendingOutboxRecords()
	if err == nil {
		for _, record := range pending {
			summary.Pending++
			if record.NeedsAttention || record.AttemptCount >= s.maxOutboxAttemptsValue() {
				summary.NeedsAttention++
			}
		}
	}
	if entries, err := os.ReadDir(s.outboxFailedDir()); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
				summary.Failed++
			}
		}
	}
	if entries, err := os.ReadDir(s.outboxAttentionDir()); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".marker") {
				summary.NeedsAttention++
			}
		}
	}
	if entries, err := os.ReadDir(s.outboxAckedDir()); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
				summary.Acked++
			}
		}
	}
	return summary
}

func (s *Syncer) maxOutboxAttemptsValue() int {
	if s.maxOutboxAttempts > 0 {
		return s.maxOutboxAttempts
	}
	return defaultOutboxMaxAttempts
}

func (s *Syncer) outboxRecordAsPending(record outboxRecord, tracked trackedFile, exists bool) (pendingBulkWrite, error) {
	var localPath string
	var err error
	if strings.TrimSpace(record.LocalRelativePath) != "" {
		localPath, err = safeLocalPath(s.localRoot, record.LocalRelativePath)
		if err == nil {
			var mappedRemote string
			mappedRemote, err = localToRemotePath(s.localRoot, s.remoteRoot, localPath)
			if err == nil && normalizeRemotePath(mappedRemote) != normalizeRemotePath(record.RemotePath) {
				err = fmt.Errorf("outbox local path %s maps to %s, want %s", record.LocalRelativePath, mappedRemote, record.RemotePath)
			}
		}
		if err == nil && strings.TrimSpace(tracked.LocalRelativePath) == "" {
			tracked.LocalRelativePath = filepath.ToSlash(record.LocalRelativePath)
		}
	} else {
		if migratedPath, rel, found := s.existingPreShorteningLocalPath(record.RemotePath); found {
			localPath = migratedPath
			if strings.TrimSpace(tracked.LocalRelativePath) == "" {
				tracked.LocalRelativePath = rel
			}
		} else {
			localPath, err = s.remoteToLocalPath(record.RemotePath)
		}
	}
	if err != nil {
		return pendingBulkWrite{}, err
	}
	contentType := strings.TrimSpace(record.ContentType)
	if contentType == "" {
		contentType = "text/markdown"
	}
	rawContent := []byte(record.Content)
	if normalizeEncoding(record.Encoding) == "base64" {
		if decoded, err := base64.StdEncoding.DecodeString(record.Content); err == nil {
			rawContent = decoded
		}
	}
	exists = record.Exists
	return pendingBulkWrite{
		remotePath: record.RemotePath,
		localPath:  localPath,
		snapshot: localSnapshot{
			RawContent:  rawContent,
			WireContent: record.Content,
			ContentType: contentType,
			Encoding:    normalizeEncoding(record.Encoding),
			Type:        normalizeRemoteType(record.Type),
			Target:      record.Target,
			Mode:        record.Mode,
			Hash:        strings.TrimSpace(record.Hash),
		},
		tracked: tracked,
		exists:  exists,
	}, nil
}

func outboxHTTPError(record outboxRecord) error {
	if strings.TrimSpace(record.LastError) == "" {
		return fmt.Errorf("outbox command %s needs attention", record.CommandID)
	}
	return fmt.Errorf("outbox command %s needs attention: %s", record.CommandID, record.LastError)
}
