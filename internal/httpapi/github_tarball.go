package httpapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentworkforce/relayfile/internal/relayfile"
)

// GitHub tarball import — server-side companion to the cloud
// github-clone-tar-importer client. Three endpoints:
//
//	POST /v1/workspaces/{id}/fs/import/github-tarball          (direct gzip body)
//	POST /v1/workspaces/{id}/fs/import/github-tarball/fetch    (server-side fetch job)
//	GET  /v1/workspaces/{id}/fs/import/github-tarball/jobs/{jobId}
//
// Extracted entries are written into the workspace via the existing store
// bulk-write machinery so every imported file emits a normal filesystem
// event (digest regeneration consumes those events; see
// .claude/rules/relayfile-integration-digests.md).

const (
	githubTarballMaxFileBytes            = 1 << 20 // per-file cap, mirrors cloud walker
	githubTarballCompleteMaxArchiveBytes = 128 << 20
	githubTarballCompleteMaxFileBytes    = 64 << 20
	githubTarballBinarySniffSize         = 8 << 10
	githubTarballBulkChunkSize           = 200
	defaultMaxGithubTarballBytes         = int64(1) << 30
	githubTarballJobRetention            = time.Hour
	githubTarballFetchTimeout            = 15 * time.Minute
	githubTarballActiveJobTTL            = githubTarballFetchTimeout + time.Minute
)

var githubTarballIgnoreDirs = map[string]struct{}{
	".git": {}, "node_modules": {}, ".next": {}, ".open-next": {},
	"dist": {}, "build": {}, "coverage": {}, ".turbo": {}, ".yarn": {},
}

var githubTarballIgnoreFiles = map[string]struct{}{
	"package-lock.json": {}, "yarn.lock": {}, "pnpm-lock.yaml": {}, "bun.lockb": {},
}

var githubTarballIgnoreExts = []string{".min.js", ".min.css", ".map"}

var githubTarballBinaryExts = []string{
	".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".pdf", ".zip",
	".tar", ".gz", ".woff", ".woff2", ".ttf", ".otf", ".eot", ".mp4",
	".mov", ".wasm",
}

type githubTarImportSkip struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// githubTarImportJob is the pollable state for an async fetch+import job.
// Status values match the cloud importer contract:
// queued | fetching | importing | completed | failed.
type githubTarImportJob struct {
	expired       bool
	JobID         string                     `json:"jobId"`
	WorkspaceID   string                     `json:"workspaceId"`
	Owner         string                     `json:"owner"`
	Repo          string                     `json:"repo"`
	Ref           string                     `json:"ref,omitempty"`
	HeadSha       string                     `json:"headSha"`
	Status        string                     `json:"status"`
	Imported      int                        `json:"imported"`
	ErrorCount    int                        `json:"errorCount"`
	Errors        []relayfile.BulkWriteError `json:"errors"`
	Skipped       []githubTarImportSkip      `json:"skipped"`
	BytesWritten  int64                      `json:"bytesWritten"`
	FilesExpected *int                       `json:"filesExpected,omitempty"`
	SourceProfile string                     `json:"sourceProfile,omitempty"`
	LastError     string                     `json:"lastError,omitempty"`
	CreatedAt     string                     `json:"createdAt"`
	UpdatedAt     string                     `json:"updatedAt"`
	CompletedAt   string                     `json:"completedAt,omitempty"`

	tarballURL string
	cancel     context.CancelFunc
	writing    bool
}

type githubTarImportSummary struct {
	Imported      int
	Errors        []relayfile.BulkWriteError
	Skipped       []githubTarImportSkip
	BytesWritten  int64
	FilesExpected *int
	SourceProfile string
}

type githubTarballEntry struct {
	repoPath string
	file     relayfile.BulkWriteFile
	size     int64
}

type githubTarballExtraction struct {
	entries []githubTarballEntry
	skipped []githubTarImportSkip
}

func normalizeGithubTarballSourceProfile(value string) (string, bool) {
	switch strings.TrimSpace(value) {
	case "", "filtered-v1":
		return "filtered-v1", true
	case "complete-v1":
		return "complete-v1", true
	default:
		return "", false
	}
}

func githubTarballCompleteSource(sourceProfile string) bool {
	return sourceProfile == "complete-v1"
}

// validGithubSlugComponent rejects owner/repo values that could distort the
// destination workspace path (separators, traversal segments, whitespace).
func validGithubSlugComponent(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	return !strings.ContainsAny(value, "/\\ \t\r\n")
}

func newGithubTarballJobID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("job-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func (s *Server) maxGithubTarballBytes() int64 {
	if s.cfg.MaxGithubTarballBytes > 0 {
		return s.cfg.MaxGithubTarballBytes
	}
	return defaultMaxGithubTarballBytes
}

// ── handlers ────────────────────────────────────────────────────────────────

func (s *Server) handleGithubTarballImport(w http.ResponseWriter, r *http.Request, workspaceID, correlationID string, claims tokenClaims) {
	owner := strings.TrimSpace(r.URL.Query().Get("owner"))
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	headSha := strings.TrimSpace(r.URL.Query().Get("headSha"))
	jobID := strings.TrimSpace(r.URL.Query().Get("jobId"))
	sourceProfile, ok := normalizeGithubTarballSourceProfile(r.URL.Query().Get("sourceProfile"))
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_request", "sourceProfile must be filtered-v1 or complete-v1", correlationID)
		return
	}
	if githubTarballCompleteSource(sourceProfile) {
		writeError(w, http.StatusBadRequest, "bad_request", "complete-v1 imports require the asynchronous GitHub fetch endpoint", correlationID)
		return
	}
	if owner == "" || repo == "" || headSha == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "missing owner, repo, or headSha query parameter", correlationID)
		return
	}
	if !validGithubSlugComponent(owner) || !validGithubSlugComponent(repo) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid owner or repo", correlationID)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.maxGithubTarballBytes())
	extraction, err := extractGithubTarball(r.Body, sourceProfile, nil)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "tarball exceeds configured limit", correlationID)
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_tarball", "failed to extract gzip tarball: "+err.Error(), correlationID)
		return
	}

	summary := s.importGithubTarballEntries(workspaceID, owner, repo, headSha, "", jobID, sourceProfile, correlationID, extraction, claims, nil)
	if jobID != "" {
		s.recordCompletedGithubTarballJob(workspaceID, owner, repo, "", headSha, jobID, summary)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"imported":      summary.Imported,
		"errorCount":    len(summary.Errors),
		"errors":        summary.Errors,
		"skipped":       summary.Skipped,
		"bytesWritten":  summary.BytesWritten,
		"sourceProfile": summary.SourceProfile,
		"correlationId": correlationID,
	})
}

func (s *Server) handleGithubTarballFetch(w http.ResponseWriter, r *http.Request, workspaceID, correlationID string, claims tokenClaims) {
	var body struct {
		Owner         string `json:"owner"`
		Repo          string `json:"repo"`
		Ref           string `json:"ref"`
		HeadSha       string `json:"headSha"`
		JobID         string `json:"jobId"`
		TarballURL    string `json:"tarballUrl"`
		SourceProfile string `json:"sourceProfile"`
	}
	if !s.decodeJSONBody(w, r, correlationID, &body) {
		return
	}
	owner := strings.TrimSpace(body.Owner)
	repo := strings.TrimSpace(body.Repo)
	headSha := strings.TrimSpace(body.HeadSha)
	tarballURL := strings.TrimSpace(body.TarballURL)
	sourceProfile, ok := normalizeGithubTarballSourceProfile(body.SourceProfile)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_request", "sourceProfile must be filtered-v1 or complete-v1", correlationID)
		return
	}
	if owner == "" || repo == "" || headSha == "" || tarballURL == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "missing owner, repo, headSha, or tarballUrl", correlationID)
		return
	}
	if !validGithubSlugComponent(owner) || !validGithubSlugComponent(repo) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid owner or repo", correlationID)
		return
	}
	parsed, err := url.Parse(tarballURL)
	if err != nil || !validGithubTarballSource(parsed, owner, repo) {
		writeError(w, http.StatusBadRequest, "bad_request", "tarballUrl must be an HTTPS api.github.com tarball URL for the requested repository", correlationID)
		return
	}
	if githubTarballCompleteSource(sourceProfile) {
		if len(headSha) != 40 {
			writeError(w, http.StatusBadRequest, "bad_request", "complete-v1 requires a full 40-digit hexadecimal commit SHA", correlationID)
			return
		}
		if _, err := hex.DecodeString(headSha); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid complete-v1 headSha", correlationID)
			return
		}
		pinned := url.URL{Scheme: "https", Host: "api.github.com", Path: "/repos/" + owner + "/" + repo + "/tarball/" + headSha}
		tarballURL = pinned.String()
	}
	jobID := strings.TrimSpace(body.JobID)
	if jobID == "" {
		jobID = newGithubTarballJobID()
	}
	githubToken := strings.TrimSpace(r.Header.Get("X-GitHub-Token"))

	now := time.Now().UTC().Format(time.RFC3339Nano)

	s.githubTarJobsMu.Lock()
	s.pruneGithubTarballJobsLocked(time.Now().UTC())
	if existing, ok := s.githubTarJobs[githubTarballJobKey(workspaceID, jobID)]; ok {
		if existing.Owner != owner || existing.Repo != repo || existing.HeadSha != headSha || existing.SourceProfile != sourceProfile {
			s.githubTarJobsMu.Unlock()
			writeError(w, http.StatusConflict, "conflict", "jobId belongs to a different import", correlationID)
			return
		}
		if !existing.expired {
			snapshot := existing.snapshot()
			s.githubTarJobsMu.Unlock()
			writeJSON(w, http.StatusAccepted, snapshot)
			return
		}
	}
	if active := s.activeGithubTarballJobLocked(workspaceID, owner, repo, headSha, sourceProfile); active != nil {
		snapshot := active.snapshot()
		s.githubTarJobsMu.Unlock()
		writeJSON(w, http.StatusAccepted, snapshot)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &githubTarImportJob{
		cancel:        cancel,
		JobID:         jobID,
		WorkspaceID:   workspaceID,
		Owner:         owner,
		Repo:          repo,
		Ref:           strings.TrimSpace(body.Ref),
		HeadSha:       headSha,
		SourceProfile: sourceProfile,
		Status:        "queued",
		Errors:        []relayfile.BulkWriteError{},
		Skipped:       []githubTarImportSkip{},
		CreatedAt:     now,
		UpdatedAt:     now,
		tarballURL:    tarballURL,
	}
	s.githubTarJobs[githubTarballJobKey(workspaceID, jobID)] = job
	snapshot := job.snapshot()
	s.githubTarJobsMu.Unlock()

	go s.runGithubTarballFetchJob(ctx, job, githubToken, correlationID, claims)

	writeJSON(w, http.StatusAccepted, snapshot)
}

func (s *Server) handleGithubTarballJob(w http.ResponseWriter, _ *http.Request, workspaceID, jobID, correlationID string) {
	s.githubTarJobsMu.Lock()
	s.pruneGithubTarballJobsLocked(time.Now().UTC())
	job, ok := s.githubTarJobs[githubTarballJobKey(workspaceID, jobID)]
	var snapshot githubTarImportJob
	if ok {
		snapshot = job.snapshot()
	}
	s.githubTarJobsMu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "github tarball import job not found", correlationID)
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

// ── job lifecycle ───────────────────────────────────────────────────────────

func githubTarballJobKey(workspaceID, jobID string) string {
	return workspaceID + "|" + jobID
}

func (j *githubTarImportJob) snapshot() githubTarImportJob {
	copied := *j
	copied.Errors = append([]relayfile.BulkWriteError(nil), j.Errors...)
	copied.Skipped = append([]githubTarImportSkip(nil), j.Skipped...)
	return copied
}

func (s *Server) activeGithubTarballJobLocked(workspaceID, owner, repo, headSha, sourceProfile string) *githubTarImportJob {
	var active *githubTarImportJob
	for _, job := range s.githubTarJobs {
		if job.WorkspaceID != workspaceID || job.Owner != owner || job.Repo != repo || job.HeadSha != headSha || job.SourceProfile != sourceProfile {
			continue
		}
		switch job.Status {
		case "queued", "fetching", "importing":
			if active == nil || job.CreatedAt < active.CreatedAt {
				active = job
			}
		}
	}
	return active
}

func (s *Server) pruneGithubTarballJobsLocked(now time.Time) {
	for key, job := range s.githubTarJobs {
		switch job.Status {
		case "queued", "fetching", "importing":
			updatedAt, err := time.Parse(time.RFC3339Nano, job.UpdatedAt)
			if err == nil && now.Sub(updatedAt) > githubTarballActiveJobTTL {
				if job.writing {
					continue
				}
				if job.cancel != nil {
					job.cancel()
				}
				job.expired = true
				job.Status = "failed"
				job.LastError = "github tarball import job expired while active"
				job.UpdatedAt = now.Format(time.RFC3339Nano)
				job.CompletedAt = job.UpdatedAt
			}
		}
		if job.CompletedAt == "" {
			continue
		}
		completedAt, err := time.Parse(time.RFC3339Nano, job.CompletedAt)
		if err != nil {
			continue
		}
		if now.Sub(completedAt) > githubTarballJobRetention {
			delete(s.githubTarJobs, key)
		}
	}
}

func (s *Server) setGithubTarballJobStatus(job *githubTarImportJob, status string) bool {
	s.githubTarJobsMu.Lock()
	if job.CompletedAt != "" {
		s.githubTarJobsMu.Unlock()
		return false
	}

	job.Status = status
	job.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	s.githubTarJobsMu.Unlock()
	return true
}

func (s *Server) completeGithubTarballJob(job *githubTarImportJob, summary githubTarImportSummary) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	s.githubTarJobsMu.Lock()
	if job.CompletedAt != "" {
		s.githubTarJobsMu.Unlock()
		return
	}

	job.Status = "completed"
	if githubTarballCompleteSource(summary.SourceProfile) && len(summary.Errors) > 0 {
		job.Status = "failed"
		job.LastError = summary.Errors[0].Message
	}
	job.Imported = summary.Imported
	job.ErrorCount = len(summary.Errors)
	job.Errors = summary.Errors
	job.Skipped = summary.Skipped
	job.BytesWritten = summary.BytesWritten
	job.FilesExpected = summary.FilesExpected
	job.SourceProfile = summary.SourceProfile
	job.UpdatedAt = now
	job.CompletedAt = now
	s.githubTarJobsMu.Unlock()
}

func (s *Server) failGithubTarballJob(job *githubTarImportJob, message string) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	s.githubTarJobsMu.Lock()
	if job.CompletedAt != "" {
		s.githubTarJobsMu.Unlock()
		return
	}

	job.Status = "failed"
	job.LastError = message
	job.UpdatedAt = now
	job.CompletedAt = now
	s.githubTarJobsMu.Unlock()
}

func (s *Server) recordCompletedGithubTarballJob(workspaceID, owner, repo, ref, headSha, jobID string, summary githubTarImportSummary) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	job := &githubTarImportJob{
		JobID:         jobID,
		WorkspaceID:   workspaceID,
		Owner:         owner,
		Repo:          repo,
		Ref:           ref,
		HeadSha:       headSha,
		Status:        "completed",
		Imported:      summary.Imported,
		ErrorCount:    len(summary.Errors),
		Errors:        summary.Errors,
		Skipped:       summary.Skipped,
		BytesWritten:  summary.BytesWritten,
		FilesExpected: summary.FilesExpected,
		SourceProfile: summary.SourceProfile,
		CreatedAt:     now,
		UpdatedAt:     now,
		CompletedAt:   now,
	}
	s.githubTarJobsMu.Lock()
	s.pruneGithubTarballJobsLocked(time.Now().UTC())
	s.githubTarJobs[githubTarballJobKey(workspaceID, jobID)] = job
	s.githubTarJobsMu.Unlock()
}

func validGithubTarballSource(u *url.URL, owner, repo string) bool {
	if !trustedGithubTarballURL(u) || !strings.EqualFold(u.Host, "api.github.com") {
		return false
	}
	parts := strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 5)
	if len(parts) < 4 || parts[0] != "repos" || !strings.EqualFold(parts[1], owner) || !strings.EqualFold(parts[2], repo) || parts[3] != "tarball" {
		return false
	}
	// A branch may contain slashes. Reject path segments that change the route.
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func trustedGithubTarballURL(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil {
		return false
	}
	switch strings.ToLower(u.Host) {
	case "api.github.com", "github.com", "codeload.github.com":
		return true
	}
	return false
}

func (s *Server) githubTarballFetchClient() *http.Client {
	client := http.Client{Timeout: githubTarballFetchTimeout}
	if s.githubTarballClient != nil {
		client = *s.githubTarballClient
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || !trustedGithubTarballURL(req.URL) {
			return errors.New("disallowed GitHub tarball redirect")
		}
		if !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
			req.Header.Del("Authorization")
		}
		return nil
	}
	return &client
}

func (s *Server) runGithubTarballFetchJob(ctx context.Context, job *githubTarImportJob, githubToken, correlationID string, claims tokenClaims) {
	defer job.cancel()
	s.setGithubTarballJobStatus(job, "fetching")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, job.tarballURL, nil)
	if err != nil {
		s.failGithubTarballJob(job, "invalid tarball url: "+err.Error())
		return
	}
	if githubToken != "" {
		req.Header.Set("Authorization", "token "+githubToken)
	}
	req.Header.Set("User-Agent", "relayfile-github-tarball-import")
	resp, err := s.githubTarballFetchClient().Do(req)
	if err != nil {
		s.failGithubTarballJob(job, "github tarball fetch failed: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		s.failGithubTarballJob(job, fmt.Sprintf("github tarball fetch failed: unexpected status %d", resp.StatusCode))
		return
	}

	s.setGithubTarballJobStatus(job, "importing")
	limited := io.LimitReader(resp.Body, s.maxGithubTarballBytes()+1)
	lastProgress := time.Now()
	progress := func() error {
		if time.Since(lastProgress) >= time.Minute {
			s.setGithubTarballJobStatus(job, "importing")
			lastProgress = time.Now()
		}
		return ctx.Err()
	}
	extraction, err := extractGithubTarball(limited, job.SourceProfile, progress)
	if err != nil {
		s.failGithubTarballJob(job, "failed to extract gzip tarball: "+err.Error())
		return
	}

	summary := s.importGithubTarballEntries(job.WorkspaceID, job.Owner, job.Repo, job.HeadSha, job.Ref, job.JobID, job.SourceProfile, correlationID, extraction, claims, job)
	s.completeGithubTarballJob(job, summary)
}

// ── extraction ──────────────────────────────────────────────────────────────

// normalizeGithubTarballPath strips the tarball's single leading directory
// (GitHub archives wrap everything in `{owner}-{repo}-{sha}/`) and rejects
// unsafe entries. Returns "" when the entry should be silently dropped.
func normalizeGithubTarballPath(entryPath string) string {
	if entryPath == "" || strings.ContainsRune(entryPath, 0) {
		return ""
	}
	unixPath := strings.ReplaceAll(entryPath, "\\", "/")
	stripped := strings.TrimLeft(unixPath, "/")
	for strings.HasPrefix(stripped, "./") {
		stripped = strings.TrimPrefix(stripped, "./")
	}
	if stripped == "" {
		return ""
	}
	parts := make([]string, 0, 8)
	for _, part := range strings.Split(stripped, "/") {
		if part == "" {
			continue
		}
		if part == "." || part == ".." {
			return ""
		}
		parts = append(parts, part)
	}
	if len(parts) < 2 {
		return ""
	}
	repoPath := path.Clean(strings.Join(parts[1:], "/"))
	if repoPath == "" || repoPath == "." || strings.HasPrefix(repoPath, "../") {
		return ""
	}
	return repoPath
}

func githubTarballPathIgnored(repoPath, sourceProfile string) bool {
	lowerPath := strings.ToLower(repoPath)
	parts := strings.Split(lowerPath, "/")
	for _, part := range parts {
		if _, ok := githubTarballIgnoreDirs[part]; ok && (!githubTarballCompleteSource(sourceProfile) || part == ".git") {
			return true
		}
	}
	if githubTarballCompleteSource(sourceProfile) {
		return false
	}
	if _, ok := githubTarballIgnoreFiles[parts[len(parts)-1]]; ok {
		return true
	}
	for _, ext := range githubTarballIgnoreExts {
		if strings.HasSuffix(lowerPath, ext) {
			return true
		}
	}
	return false
}

func githubTarballKnownBinary(repoPath string) bool {
	lowerPath := strings.ToLower(repoPath)
	for _, ext := range githubTarballBinaryExts {
		if strings.HasSuffix(lowerPath, ext) {
			return true
		}
	}
	return false
}

func githubTarballLooksBinary(repoPath string, content []byte) bool {
	if githubTarballKnownBinary(repoPath) {
		return true
	}
	sniff := content
	if len(sniff) > githubTarballBinarySniffSize {
		sniff = sniff[:githubTarballBinarySniffSize]
	}
	for _, b := range sniff {
		if b == 0 {
			return true
		}
	}
	return !utf8.Valid(content)
}

func normalizeGithubTarballSymlinkTarget(target string) (string, bool) {
	if target == "" || strings.ContainsAny(target, "\x00\r\n") {
		return "", false
	}
	if strings.HasPrefix(target, "/") || strings.Contains(target, "\\") || (len(target) >= 2 && target[1] == ':') {
		return "", false
	}
	// Imported links can change the meaning of a parent step during resolution.
	for _, component := range strings.Split(target, "/") {
		if component == ".." {
			return "", false
		}
	}
	return target, true
}

// extractGithubTarball walks a gzipped GitHub source tarball and converts
// regular file entries into bulk-write inputs. Paths in skip/error records
// are repo-relative, matching the cloud importer contract.
func extractGithubTarball(r io.Reader, sourceProfile string, progress func() error) (*githubTarballExtraction, error) {
	return extractGithubTarballWithLimit(r, sourceProfile, progress, githubTarballCompleteMaxArchiveBytes)
}

func extractGithubTarballWithLimit(r io.Reader, sourceProfile string, progress func() error, limit int64) (*githubTarballExtraction, error) {
	gzr, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("invalid gzip stream: %w", err)
	}
	defer gzr.Close()

	if githubTarballCompleteSource(sourceProfile) {
		// Charge headers and padding as well as file data, including empty files and symlinks.
		limited := &io.LimitedReader{R: gzr, N: limit + 1}
		extraction, err := readGithubTarEntries(limited, sourceProfile, progress, limit)
		if err == nil {
			err = validateGithubTarPadding(limited)
			if err != nil {
				extraction = nil
			}
		}
		if limited.N == 0 {
			return nil, fmt.Errorf("complete-v1 archive exceeds the %d-byte uncompressed extraction limit", limit)
		}
		return extraction, err
	}
	return readGithubTarEntries(gzr, sourceProfile, progress, limit)
}

// Tar EOF can precede gzip EOF. Read through the checksum and accept only zero padding.
func validateGithubTarPadding(r io.Reader) error {
	var buf [32 * 1024]byte
	for {
		n, err := r.Read(buf[:])
		if err != nil && err != io.EOF {
			return fmt.Errorf("invalid gzip stream: %w", err)
		}
		if len(bytes.Trim(buf[:n], "\x00")) != 0 {
			return fmt.Errorf("invalid tar stream: nonzero trailing data after end-of-archive")
		}
		if err == io.EOF {
			return nil
		}
	}
}

func readGithubTarEntries(r io.Reader, sourceProfile string, progress func() error, limit int64) (*githubTarballExtraction, error) {
	extraction := &githubTarballExtraction{skipped: []githubTarImportSkip{}}
	remaining := limit
	tr := tar.NewReader(r)
	for {
		if progress != nil {
			if err := progress(); err != nil {
				return nil, err
			}
		}
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid tar stream: %w", err)
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		completeSource := githubTarballCompleteSource(sourceProfile)
		if completeSource && strings.Contains(header.Name, "\\") {
			return nil, fmt.Errorf("complete-v1 source export cannot represent a backslash in archive path %q", header.Name)
		}
		repoPath := normalizeGithubTarballPath(header.Name)
		if header.Typeflag == tar.TypeSymlink && completeSource {
			if repoPath == "" {
				return nil, fmt.Errorf("complete-v1 source export cannot represent a symlink with an invalid path")
			}
			if githubTarballPathIgnored(repoPath, sourceProfile) {
				extraction.skipped = append(extraction.skipped, githubTarImportSkip{Path: repoPath, Reason: "ignored"})
				continue
			}
			target, ok := normalizeGithubTarballSymlinkTarget(header.Linkname)
			if !ok {
				return nil, fmt.Errorf("complete-v1 source export cannot represent unsafe symlink %s", repoPath)
			}
			extraction.entries = append(extraction.entries, githubTarballEntry{
				repoPath: repoPath,
				file: relayfile.BulkWriteFile{
					Type:        "symlink",
					Target:      target,
					Mode:        0o777,
					Content:     target,
					Encoding:    "utf-8",
					ContentType: "application/x-symlink",
				},
				size: 0,
			})
			continue
		}
		if header.Typeflag != tar.TypeReg {
			if completeSource && header.Typeflag != tar.TypeDir {
				return nil, fmt.Errorf("complete-v1 source export cannot represent non-regular tar entry type %d", header.Typeflag)
			}
			continue
		}
		if repoPath == "" {
			if completeSource {
				return nil, fmt.Errorf("complete-v1 source export cannot represent a tar entry with an invalid path")
			}
			continue
		}
		if githubTarballPathIgnored(repoPath, sourceProfile) {
			extraction.skipped = append(extraction.skipped, githubTarImportSkip{Path: repoPath, Reason: "ignored"})
			continue
		}
		maxFileBytes := githubTarballMaxFileBytes
		if completeSource {
			maxFileBytes = githubTarballCompleteMaxFileBytes
		}
		if header.Size > int64(maxFileBytes) {
			if completeSource {
				return nil, fmt.Errorf("complete-v1 source export cannot represent tracked file %s: exceeds the %d-byte Relayfile file limit", repoPath, githubTarballCompleteMaxFileBytes)
			}
			extraction.skipped = append(extraction.skipped, githubTarImportSkip{Path: repoPath, Reason: "too-large"})
			continue
		}
		if completeSource {
			// Sparse entries can expose more logical file data than their tar records occupy.
			if header.Size > remaining {
				return nil, fmt.Errorf("complete-v1 files exceed the %d-byte logical extraction limit", limit)
			}
			remaining -= header.Size
		}
		content, err := io.ReadAll(io.LimitReader(tr, int64(maxFileBytes)+1))
		if err != nil {
			return nil, fmt.Errorf("read tar entry %q: %w", repoPath, err)
		}
		if len(content) > maxFileBytes {
			if completeSource {
				return nil, fmt.Errorf("complete-v1 source export cannot represent tracked file %s: exceeds the %d-byte Relayfile file limit", repoPath, githubTarballCompleteMaxFileBytes)
			}
			extraction.skipped = append(extraction.skipped, githubTarImportSkip{Path: repoPath, Reason: "too-large"})
			continue
		}
		file := relayfile.BulkWriteFile{}
		if completeSource {
			file.Mode = uint32(header.Mode) & 0o777
		}
		if githubTarballLooksBinary(repoPath, content) {
			file.Content = base64.StdEncoding.EncodeToString(content)
			file.Encoding = "base64"
			file.ContentType = "application/octet-stream"
		} else {
			file.Content = string(content)
			file.Encoding = "utf8"
			file.ContentType = "text/plain"
		}
		extraction.entries = append(extraction.entries, githubTarballEntry{
			repoPath: repoPath,
			file:     file,
			size:     int64(len(content)),
		})
	}
	return extraction, nil
}

// ── import ──────────────────────────────────────────────────────────────────

func githubTarballWorkspacePath(owner, repo, repoPath string) string {
	return normalizeRoutePath("/github/repos/" + owner + "/" + repo + "/contents/" + repoPath)
}

// importGithubTarballEntries writes extracted entries into the workspace via
// the store bulk-write path so every file emits a filesystem event. Each file
// is permission-checked the same way the /fs/bulk endpoint checks writes.
func (s *Server) importGithubTarballEntries(workspaceID, owner, repo, headSha, ref, jobID, sourceProfile, correlationID string, extraction *githubTarballExtraction, claims tokenClaims, job *githubTarImportJob) githubTarImportSummary {
	summary := githubTarImportSummary{
		Errors:        []relayfile.BulkWriteError{},
		Skipped:       extraction.skipped,
		SourceProfile: sourceProfile,
	}

	allowed := make([]relayfile.BulkWriteFile, 0, len(extraction.entries))
	sizeByPath := make(map[string]int64, len(extraction.entries))
	for i, entry := range extraction.entries {
		if job != nil && i%githubTarballBulkChunkSize == 0 {
			if !s.setGithubTarballJobStatus(job, "importing") {
				return summary
			}
		}
		repoPath := entry.repoPath
		if githubTarballCompleteSource(sourceProfile) {
			parts := strings.Split(repoPath, "/")
			for i, part := range parts {
				parts[i] = url.PathEscape(part)
			}
			repoPath = strings.Join(parts, "/") + "@" + headSha + ".json"
		}
		workspacePath := githubTarballWorkspacePath(owner, repo, repoPath)
		if writeErr := s.githubTarballWritePermissionError(workspaceID, workspacePath, claims); writeErr != nil {
			summary.Errors = append(summary.Errors, relayfile.BulkWriteError{
				Path:    workspacePath,
				Code:    writeErr.Code,
				Message: writeErr.Message,
			})
			continue
		}
		file := entry.file
		file.Path = workspacePath
		allowed = append(allowed, file)
		sizeByPath[workspacePath] = entry.size
	}

	for start := 0; start < len(allowed); start += githubTarballBulkChunkSize {
		end := start + githubTarballBulkChunkSize
		if end > len(allowed) {
			end = len(allowed)
		}
		if !s.beginGithubTarballWrite(job) {
			return summary
		}
		written, results, storeErrors := s.store.BulkWrite(workspaceID, allowed[start:end])
		s.endGithubTarballWrite(job)
		summary.Imported += written
		summary.Errors = append(summary.Errors, storeErrors...)
		for _, result := range results {
			summary.BytesWritten += sizeByPath[result.Path]
		}
	}
	if githubTarballCompleteSource(sourceProfile) {
		expected := len(extraction.entries)
		summary.FilesExpected = &expected
	}

	if githubTarballCompleteSource(sourceProfile) && len(summary.Errors) > 0 {
		return summary
	}
	markerPath := githubTarballCloneMarkerPath(owner, repo)
	if writeErr := s.githubTarballWritePermissionError(workspaceID, markerPath, claims); writeErr != nil {
		summary.Errors = append(summary.Errors, relayfile.BulkWriteError{
			Path:    markerPath,
			Code:    writeErr.Code,
			Message: writeErr.Message,
		})
		return summary
	}
	if !s.beginGithubTarballWrite(job) {
		return summary
	}
	defer s.endGithubTarballWrite(job)
	summary.Errors = append(summary.Errors, s.writeGithubTarballCloneMarker(workspaceID, owner, repo, headSha, ref, jobID, summary)...)
	return summary
}

// Fence each store mutation against expiry. Pruning skips an in-flight write.
func (s *Server) beginGithubTarballWrite(job *githubTarImportJob) bool {
	if job == nil {
		return true
	}
	s.githubTarJobsMu.Lock()
	defer s.githubTarJobsMu.Unlock()
	if job.CompletedAt != "" {
		return false
	}
	job.writing = true
	return true
}

func (s *Server) endGithubTarballWrite(job *githubTarImportJob) {
	if job == nil {
		return
	}
	s.githubTarJobsMu.Lock()
	job.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	job.writing = false
	s.githubTarJobsMu.Unlock()
}

func (s *Server) githubTarballWritePermissionError(workspaceID, workspacePath string, claims tokenClaims) *relayfile.BulkWriteError {
	if !scopeMatchesPath(claims.Scopes, "fs:write", workspacePath) {
		return &relayfile.BulkWriteError{
			Code:    "forbidden",
			Message: "file access denied by path scope",
		}
	}
	_, readErr := s.readFile(workspaceID, "", workspacePath)
	var permissions []string
	if readErr == nil {
		permissions = s.resolveFilePermissions(workspaceID, "", workspacePath, true)
	} else if readErr == relayfile.ErrNotFound || readErr == relayfile.ErrForkExpired {
		permissions = s.resolveFilePermissions(workspaceID, "", workspacePath, false)
	} else {
		return &relayfile.BulkWriteError{
			Code:    "internal_error",
			Message: "failed to check file permissions",
		}
	}
	if !filePermissionAllows(permissions, workspaceID, &claims, "write", workspacePath) {
		return &relayfile.BulkWriteError{
			Code:    "forbidden",
			Message: "file access denied by permission policy",
		}
	}
	return nil
}

func githubTarballCloneMarkerPath(owner, repo string) string {
	return normalizeRoutePath("/github/repos/" + owner + "/" + repo + "/.relayfile/clone.json")
}

// writeGithubTarballCloneMarker records the imported head SHA as workspace
// data. The marker is not counted in the import summary, but it does emit a
// normal file event like any other provider mutation.
func (s *Server) writeGithubTarballCloneMarker(workspaceID, owner, repo, headSha, ref, jobID string, summary githubTarImportSummary) []relayfile.BulkWriteError {
	marker := map[string]any{
		"owner":      owner,
		"repo":       repo,
		"headSha":    headSha,
		"importedAt": time.Now().UTC().Format(time.RFC3339Nano),
	}
	if githubTarballCompleteSource(summary.SourceProfile) {
		marker["sourceProfile"] = summary.SourceProfile
		marker["filesExpected"] = summary.FilesExpected
	}
	if ref != "" {
		marker["ref"] = ref
	}
	if jobID != "" {
		marker["jobId"] = jobID
	}
	content, err := json.Marshal(marker)
	markerPath := githubTarballCloneMarkerPath(owner, repo)
	if err != nil {
		return []relayfile.BulkWriteError{{Path: markerPath, Code: "internal_error", Message: err.Error()}}
	}
	ifMatch := ""
	if !githubTarballCompleteSource(summary.SourceProfile) {
		previous, readErr := s.readFile(workspaceID, "", markerPath)
		switch readErr {
		case nil:
			var active struct{ HeadSha, SourceProfile string }
			if json.Unmarshal([]byte(previous.Content), &active) == nil && active.HeadSha == headSha && githubTarballCompleteSource(active.SourceProfile) {
				return nil
			}
			ifMatch = previous.Revision
		case relayfile.ErrNotFound, relayfile.ErrForkExpired:
			ifMatch = "0"
		default:
			return []relayfile.BulkWriteError{{Path: markerPath, Code: "internal_error", Message: "failed to read clone marker"}}
		}
	}
	_, _, errs := s.store.BulkWrite(workspaceID, []relayfile.BulkWriteFile{{
		Path:        markerPath,
		IfMatch:     ifMatch,
		ContentType: "application/json",
		Content:     string(content),
		Encoding:    "utf8",
	}})
	return errs
}
