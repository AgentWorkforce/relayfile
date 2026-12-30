package mountsync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/agentworkforce/relayfile/internal/httpapi"
	"github.com/agentworkforce/relayfile/internal/mountscope"
	"github.com/agentworkforce/relayfile/internal/relayfile"
	"github.com/fsnotify/fsnotify"
)

func boolPtr(value bool) *bool {
	return &value
}

func eventCursorPtr(value string) *string {
	return &value
}

func markLocalDirtyForTest(t *testing.T, syncer *Syncer, remotePath, localPath string) {
	t.Helper()
	snapshot, err := readLocalSnapshot(localPath, true)
	if err != nil {
		t.Fatalf("read dirty snapshot for %s: %v", remotePath, err)
	}
	tracked := syncer.state.Files[normalizeRemotePath(remotePath)]
	tracked.ContentType = snapshot.ContentType
	tracked.Encoding = normalizeEncoding(snapshot.Encoding)
	tracked.Hash = snapshot.Hash
	tracked.Dirty = true
	tracked.DeletePending = false
	syncer.state.Files[normalizeRemotePath(remotePath)] = tracked
}

func TestHTTPClientRetryDelayHonorsRetryAfter(t *testing.T) {
	client := NewHTTPClient("https://example.test", "token", nil)
	if got := client.retryDelay(1, "30"); got != 30*time.Second {
		t.Fatalf("expected Retry-After 30s, got %s", got)
	}
	if got := client.retryDelay(1, "999"); got != 999*time.Second {
		t.Fatalf("expected Retry-After floor 999s, got %s", got)
	}
}

func TestSyncerLogfRedactsWebSocketTokenFromWrappedDialError(t *testing.T) {
	const secret = "eyJhbGciOiJSUzI1NiJ9.super-secret.signature"
	logger := &captureLogger{}
	syncer := &Syncer{logger: logger}
	dialErr := webSocketDialError{err: fmt.Errorf(
		`failed to WebSocket dial: failed to send handshake request: Get "http://127.0.0.1:18081/v1/workspaces/ws/fs/ws?cursor=evt_7&token=%s&mode=poll": dial tcp 127.0.0.1:18081: connect: connection refused`,
		secret,
	)}

	syncer.logf("websocket unavailable; using polling sync: %v", dialErr)

	if len(logger.lines) != 1 {
		t.Fatalf("log lines = %d, want 1", len(logger.lines))
	}
	got := logger.lines[0]
	if strings.Contains(got, secret) {
		t.Fatalf("log leaked websocket bearer token: %s", got)
	}
	for _, want := range []string{
		"websocket unavailable; using polling sync",
		"cursor=evt_7",
		"token=[REDACTED]",
		"mode=poll",
		"connect: connection refused",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("redacted log %q does not contain %q", got, want)
		}
	}
}

func TestWebSocketDialErrorRedactsTokenForExternalCallers(t *testing.T) {
	const secret = "external-caller-secret"
	err := webSocketDialError{err: fmt.Errorf(
		`Get "ws://example.test/fs/ws?token=%s": connection refused`,
		secret,
	)}

	got := err.Error()
	if strings.Contains(got, secret) {
		t.Fatalf("websocket dial error leaked token: %s", got)
	}
	if !strings.Contains(got, "token=[REDACTED]") {
		t.Fatalf("websocket dial error did not preserve a redaction marker: %s", got)
	}
}

func TestRedactSensitiveLogQueryValues(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "token",
			input: `Get "wss://example.test/fs/ws?token=secret.jwt": EOF`,
			want:  `Get "wss://example.test/fs/ws?token=[REDACTED]": EOF`,
		},
		{
			name:  "multiple sensitive values and safe query",
			input: `https://example.test/ws?api_key=first&cursor=7&ACCESS_TOKEN=second`,
			want:  `https://example.test/ws?api_key=[REDACTED]&cursor=7&ACCESS_TOKEN=[REDACTED]`,
		},
		{
			name:  "ordinary error unchanged",
			input: "dial tcp 127.0.0.1:18081: connect: connection refused",
			want:  "dial tcp 127.0.0.1:18081: connect: connection refused",
		},
		{
			name:  "similarly named key unchanged",
			input: "https://example.test/ws?not_token=public&cursor=7",
			want:  "https://example.test/ws?not_token=public&cursor=7",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := redactSensitiveLogQueryValues(tt.input); got != tt.want {
				t.Fatalf("redacted value = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWebSocketReconnectDelayBounds(t *testing.T) {
	if got := websocketReconnectDelay(1); got < 0 || got > defaultWebSocketReconnectBase {
		t.Fatalf("first reconnect delay out of bounds: %s", got)
	}
	if got := websocketReconnectDelay(20); got < 0 || got > defaultWebSocketReconnectMax {
		t.Fatalf("capped reconnect delay out of bounds: %s", got)
	}
}

func TestWebSocketConnectDueRespectsScheduledBackoff(t *testing.T) {
	syncer := &Syncer{websocket: true}
	now := time.Now()
	if !syncer.websocketConnectDueLocked(now) {
		t.Fatal("expected websocket connect to be due before a backoff is scheduled")
	}
	syncer.wsNextAttempt = now.Add(time.Minute)
	if syncer.websocketConnectDueLocked(now) {
		t.Fatal("expected websocket connect to wait for scheduled backoff")
	}
	syncer.wsNextAttempt = time.Time{}
	syncer.wsConnecting = true
	if syncer.websocketConnectDueLocked(now) {
		t.Fatal("expected websocket connect to wait while another dial is in progress")
	}
}

func TestScanLocalFilesIncludesBasenameNamedDescendantForNonRootMount(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "Docs")
	for _, relativePath := range []string{
		filepath.Join("Docs", "page.md"),
		filepath.Join("digests", "page.md"),
		filepath.Join(".skills", "page.md"),
		filepath.Join("node_modules", "page.md"),
		"_PERMISSIONS.md",
	} {
		localPath := filepath.Join(localRoot, relativePath)
		if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(localPath, []byte("draft"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, infrastructureRoot := range mountscope.InfrastructureTopLevelNames() {
		metadataPath := filepath.Join(localRoot, infrastructureRoot, "credential-bearing-config")
		if err := os.MkdirAll(filepath.Dir(metadataPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(metadataPath, []byte("https://token@example.test/repo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	syncer, err := NewSyncer(
		NewHTTPClient("http://127.0.0.1", "test-token", http.DefaultClient),
		SyncerOptions{
			WorkspaceID: "ws_scoped",
			RemoteRoot:  "/notion/Docs",
			LocalRoot:   localRoot,
			ScopedChild: true,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if syncer.state.WorkspaceID != "ws_scoped" ||
		syncer.state.RemoteRoot != "/notion/Docs" ||
		syncer.state.LocalRoot != localRoot {
		t.Fatalf("private state identity = %#v", syncer.state)
	}

	files, err := syncer.scanLocalFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, remotePath := range []string{
		"/notion/Docs/Docs/page.md",
		"/notion/Docs/digests/page.md",
		"/notion/Docs/.skills/page.md",
		"/notion/Docs/node_modules/page.md",
		"/notion/Docs/_PERMISSIONS.md",
	} {
		if _, ok := files[remotePath]; !ok {
			t.Fatalf("scoped provider descendant %s missing from scan: %#v", remotePath, files)
		}
	}
	for _, infrastructureRoot := range mountscope.InfrastructureTopLevelNames() {
		remotePath := "/notion/Docs/" + infrastructureRoot + "/credential-bearing-config"
		if _, ok := files[remotePath]; ok {
			t.Fatalf("local infrastructure metadata %s entered scoped provider scan: %#v", remotePath, files)
		}
	}
}

func TestScanLocalFilesPreservesCaseDistinctTopLevelNames(t *testing.T) {
	localRoot := t.TempDir()
	for _, relativePath := range []string{
		filepath.Join("Digests", "page.md"),
		filepath.Join("NODE_MODULES", "package.json"),
		filepath.Join(".Git", "config"),
	} {
		localPath := filepath.Join(localRoot, relativePath)
		if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(localPath, []byte("provider content"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_case_distinct",
		RemoteRoot:  "/",
		LocalRoot:   localRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	files, err := syncer.scanLocalFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, remotePath := range []string{"/Digests/page.md", "/NODE_MODULES/package.json"} {
		if _, ok := files[remotePath]; !ok {
			t.Fatalf("case-distinct provider path %s missing from scan: %#v", remotePath, files)
		}
	}
	_, canonicalGitErr := os.Stat(filepath.Join(localRoot, ".git"))
	_, scannedCaseVariant := files["/.Git/config"]
	if canonicalGitErr == nil {
		if scannedCaseVariant {
			t.Fatalf("filesystem-equivalent .Git alias bypassed .git infrastructure exclusion: %#v", files)
		}
	} else if !errors.Is(canonicalGitErr, os.ErrNotExist) {
		t.Fatalf("inspect filesystem case identity: %v", canonicalGitErr)
	} else if !scannedCaseVariant {
		t.Fatalf("case-distinct provider path /.Git/config missing on a case-sensitive filesystem: %#v", files)
	}
}

func TestRemoteHydrationCannotModifyLocalInfrastructure(t *testing.T) {
	localRoot := t.TempDir()
	metadataPath := filepath.Join(localRoot, ".git", "config")
	if err := os.MkdirAll(filepath.Dir(metadataPath), 0o755); err != nil {
		t.Fatal(err)
	}
	const localMetadata = "[remote \"origin\"]\n\turl = https://local-token@example.test/repo.git\n"
	if err := os.WriteFile(metadataPath, []byte(localMetadata), 0o600); err != nil {
		t.Fatal(err)
	}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_remote_infrastructure",
		RemoteRoot:  "/notion/Docs",
		LocalRoot:   localRoot,
		ScopedChild: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	remotePath := "/notion/Docs/.git/config"
	syncer.state.Files[remotePath] = trackedFile{
		Hash: hashBytes([]byte(localMetadata)),
	}

	if err := syncer.applyRemoteFile(remotePath, RemoteFile{
		Path:        remotePath,
		Revision:    "rev_remote",
		ContentType: "text/plain",
		Content:     "[remote \"origin\"]\n\turl = https://remote-token@example.test/repo.git\n",
	}, nil); err != nil {
		t.Fatalf("apply excluded remote infrastructure file: %v", err)
	}
	if err := syncer.applyRemoteDelete(remotePath, nil); err != nil {
		t.Fatalf("apply excluded remote infrastructure delete: %v", err)
	}

	got, err := os.ReadFile(metadataPath)
	if err != nil {
		t.Fatalf("read preserved local infrastructure: %v", err)
	}
	if string(got) != localMetadata {
		t.Fatalf("remote hydration changed local infrastructure: %q", got)
	}
	if _, tracked := syncer.state.Files[remotePath]; tracked {
		t.Fatalf("excluded infrastructure remained in tracked remote state")
	}
}

func TestRemoteHydrationUsesFilesystemIdentityForAbsentCaseFoldedInfrastructure(t *testing.T) {
	localRoot := t.TempDir()
	probeRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(probeRoot, ".Git"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, canonicalProbeErr := os.Stat(filepath.Join(probeRoot, ".git"))
	caseInsensitive := canonicalProbeErr == nil
	if canonicalProbeErr != nil && !errors.Is(canonicalProbeErr, os.ErrNotExist) {
		t.Fatalf("inspect filesystem case behavior: %v", canonicalProbeErr)
	}
	if !mountscope.IsInfrastructureTopLevelIdentity(".Git") {
		t.Fatal("case-folded infrastructure identity is not recognized")
	}
	if got := mountscope.IsInfrastructureTopLevelAt(localRoot, ".Git"); got != caseInsensitive {
		t.Fatalf("absent infrastructure identity at %q = %t, want filesystem case behavior %t", localRoot, got, caseInsensitive)
	}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_remote_folded_infrastructure",
		RemoteRoot:  "/",
		LocalRoot:   localRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	remotePath := "/.Git/config"
	if err := syncer.applyRemoteFile(remotePath, RemoteFile{
		Path:        remotePath,
		Revision:    "rev_remote",
		ContentType: "text/plain",
		Content:     "[remote \"origin\"]\n\turl = https://remote-token@example.test/repo.git\n",
	}, nil); err != nil {
		t.Fatalf("apply case-folded remote infrastructure file: %v", err)
	}
	content, readErr := os.ReadFile(filepath.Join(localRoot, ".Git", "config"))
	if caseInsensitive {
		if !errors.Is(readErr, os.ErrNotExist) {
			t.Fatalf("remote hydration created case-folded infrastructure on insensitive filesystem: %v", readErr)
		}
		return
	}
	if readErr != nil {
		t.Fatalf("remote hydration dropped case-distinct user content on sensitive filesystem: %v", readErr)
	}
	if !strings.Contains(string(content), "remote-token") {
		t.Fatalf("unexpected hydrated case-distinct content: %q", content)
	}
}

func TestScanLocalFilesKeepsGeneratedArtifactsReservedForExactSubtree(t *testing.T) {
	localRoot := t.TempDir()
	generatedPath := filepath.Join(localRoot, ".skills", "activity-summary.md")
	if err := os.MkdirAll(filepath.Dir(generatedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(generatedPath, []byte("generated skill"), 0o644); err != nil {
		t.Fatal(err)
	}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_exact_subtree",
		RemoteRoot:  "/github",
		LocalRoot:   localRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	files, err := syncer.scanLocalFiles()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files["/github/.skills/activity-summary.md"]; ok {
		t.Fatalf("generated artifact entered exact-subtree scan: %#v", files)
	}
}

func TestMaintainWebSocketHonorsRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "17")
		http.Error(w, "busy", http.StatusTooManyRequests)
	}))
	defer server.Close()

	client := NewHTTPClient(server.URL, "token", server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_retry_after",
		RemoteRoot:  "/",
		LocalRoot:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}

	before := time.Now()
	if err := syncer.MaintainWebSocket(context.Background()); err == nil {
		t.Fatal("expected websocket dial to fail")
	}

	syncer.mu.Lock()
	nextAttempt := syncer.wsNextAttempt
	connecting := syncer.wsConnecting
	syncer.mu.Unlock()

	if connecting {
		t.Fatal("expected websocket connecting flag to be cleared after failed dial")
	}
	if nextAttempt.Before(before.Add(16*time.Second)) || nextAttempt.After(before.Add(18*time.Second)) {
		t.Fatalf("expected Retry-After based reconnect around 17s, got %s from now", time.Until(nextAttempt))
	}
}

func TestWebSocketConnectFailureDoesNotClearNewGeneration(t *testing.T) {
	syncer := &Syncer{
		websocket:    true,
		wsConnecting: true,
		wsGeneration: 2,
	}

	syncer.finishWebSocketConnectFailure(1, 17*time.Second)

	syncer.mu.Lock()
	defer syncer.mu.Unlock()
	if !syncer.wsConnecting {
		t.Fatal("stale dial failure cleared the current generation's connecting flag")
	}
	if !syncer.wsNextAttempt.IsZero() {
		t.Fatalf("stale dial failure scheduled backoff for current generation: %s", syncer.wsNextAttempt)
	}
}

func TestResetWebSocketInvalidatesInFlightDialGeneration(t *testing.T) {
	syncer := &Syncer{
		websocket:    true,
		wsConnecting: true,
	}

	syncer.ResetWebSocket()
	syncer.finishWebSocketConnectFailure(0, 17*time.Second)

	syncer.mu.Lock()
	defer syncer.mu.Unlock()
	if syncer.wsGeneration != 1 {
		t.Fatalf("expected reset to advance websocket generation, got %d", syncer.wsGeneration)
	}
	if !syncer.wsNextAttempt.IsZero() {
		t.Fatalf("stale dial scheduled backoff after reset: %s", syncer.wsNextAttempt)
	}
}

type fakeProviderLayoutRegistrar struct {
	calls    []string
	manifest map[string]ProviderLayoutManifest
}

func (r *fakeProviderLayoutRegistrar) RegisterProviderLayout(provider string, manifest ProviderLayoutManifest) error {
	if r.manifest == nil {
		r.manifest = map[string]ProviderLayoutManifest{}
	}
	r.calls = append(r.calls, provider)
	r.manifest[provider] = manifest
	return nil
}

func TestSyncOncePullsRemoteAndPushesLocalEdits(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_1",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	localFile := filepath.Join(localDir, "Docs", "A.md")
	data, err := os.ReadFile(localFile)
	if err != nil {
		t.Fatalf("read local mirrored file failed: %v", err)
	}
	if string(data) != "# A" {
		t.Fatalf("expected pulled content '# A', got %q", string(data))
	}

	if err := os.WriteFile(localFile, []byte("# A edited"), 0o644); err != nil {
		t.Fatalf("write local edit failed: %v", err)
	}
	if err := syncer.HandleLocalChange(context.Background(), "Docs/A.md", fsnotify.Write); err != nil {
		t.Fatalf("handle local edit failed: %v", err)
	}

	remote := client.files["/notion/Docs/A.md"]
	if remote.Content != "# A edited" {
		t.Fatalf("expected remote content to update, got %q", remote.Content)
	}
	if remote.Revision == "rev_1" {
		t.Fatalf("expected remote revision to advance")
	}
}

func TestSyncOnceWriteOnlySkipsRemotePullButPushesLocalFiles(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/slack/channels/C123/messages/history.json": {
				Path:        "/slack/channels/C123/messages/history.json",
				Revision:    "rev_1",
				ContentType: "application/json",
				Content:     `{"text":"history"}`,
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_write_only",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
		SyncMode:    "write-only",
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	localDraft := filepath.Join(localDir, "wb-pear-ack.json")
	if err := os.WriteFile(localDraft, []byte(`{"text":"ack"}`), 0o644); err != nil {
		t.Fatalf("write local draft failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("write-only sync failed: %v", err)
	}

	if client.listTreeCalls != 0 || client.listEventsCalls != 0 || client.readFileCalls != 0 {
		t.Fatalf("write-only sync should not pull remote records; tree=%d events=%d read=%d", client.listTreeCalls, client.listEventsCalls, client.readFileCalls)
	}
	if got := len(client.bulkWriteBatches); got != 1 {
		t.Fatalf("expected one bulk write batch, got %d", got)
	}
	if got, want := client.bulkWriteBatches[0][0].Path, "/slack/channels/C123/messages/wb-pear-ack.json"; got != want {
		t.Fatalf("expected canonical write path %q, got %q", want, got)
	}
	if _, err := os.Stat(filepath.Join(localDir, ".relay", "dead-letter")); err != nil {
		t.Fatalf("expected write-only mount to keep dead-letter feedback dir: %v", err)
	}
	var public struct {
		Mode          string              `json:"mode"`
		SyncMode      string              `json:"syncMode"`
		EventListener eventListenerHealth `json:"eventListener"`
	}
	data, err := os.ReadFile(filepath.Join(localDir, ".relay", "state.json"))
	if err != nil {
		t.Fatalf("read public state: %v", err)
	}
	if err := json.Unmarshal(data, &public); err != nil {
		t.Fatalf("decode public state: %v", err)
	}
	if public.Mode != "poll" || public.SyncMode != "write-only" {
		t.Fatalf("expected public state mode poll/write-only, got %+v", public)
	}
	if public.EventListener.Mode != "disabled" || public.EventListener.Status != "disabled" {
		t.Fatalf("expected write-only listener health to be disabled, got %+v", public.EventListener)
	}
	if _, err := os.Stat(filepath.Join(localDir, "history.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write-only sync mirrored provider history, stat err=%v", err)
	}
}

func TestSyncOncePullOnlyPullsRemoteWithoutAnyWriteback(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_pull_only",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		SyncMode:    "pull-only",
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull-only sync failed: %v", err)
	}

	localFile := filepath.Join(localDir, "Docs", "A.md")
	assertLocalFileContent(t, localFile, "# A")
	if client.listTreeCalls == 0 || client.readFileCalls == 0 {
		t.Fatalf("pull-only sync did not pull remote records; tree=%d read=%d", client.listTreeCalls, client.readFileCalls)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(localFile)
		if err != nil {
			t.Fatalf("stat mirrored file: %v", err)
		}
		if got := info.Mode().Perm() & 0o222; got != 0 {
			t.Fatalf("pull-only mirrored file has write bits %#o, want none", got)
		}
	}

	// Simulate a local process bypassing the read-only mode bits. Neither the
	// watcher entry point nor a later reconcile may send that edit upstream.
	if err := os.Chmod(localFile, 0o644); err != nil {
		t.Fatalf("make local file editable for test: %v", err)
	}
	if err := os.WriteFile(localFile, []byte("# local edit"), 0o644); err != nil {
		t.Fatalf("write local edit: %v", err)
	}
	if err := syncer.HandleLocalChange(context.Background(), "Docs/A.md", fsnotify.Write); err != nil {
		t.Fatalf("pull-only watcher event failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "local-draft.md"), []byte("draft"), 0o644); err != nil {
		t.Fatalf("write local draft: %v", err)
	}

	// A pending record from a previous mirror-mode run must stay durable and
	// must not leak through the pull-only cycle.
	record := outboxRecord{
		CommandID:     "cmd_stale_before_pull_only",
		WorkspaceID:   "ws_pull_only",
		RemotePath:    "/notion/Docs/stale.md",
		ContentType:   "text/markdown",
		Content:       "stale",
		Status:        outboxStatusPending,
		FirstSeenAt:   time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano),
		NextAttemptAt: time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano),
	}
	if err := syncer.saveOutboxRecord(record); err != nil {
		t.Fatalf("save stale outbox record: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("second pull-only sync failed: %v", err)
	}
	if client.writeFileCalls != 0 || client.bulkWriteCalls != 0 || len(client.deleteCalls) != 0 {
		t.Fatalf("pull-only sync wrote remotely: writes=%d bulk=%d deletes=%d", client.writeFileCalls, client.bulkWriteCalls, len(client.deleteCalls))
	}
	if got := client.files["/notion/Docs/A.md"].Content; got != "# A" {
		t.Fatalf("pull-only sync changed remote content to %q", got)
	}
	if _, err := os.Stat(syncer.pendingOutboxPath(record.CommandID)); err != nil {
		t.Fatalf("pull-only sync consumed stale outbox record: %v", err)
	}
	if err := syncer.FlushOutboxOnce(context.Background()); err == nil {
		t.Fatal("pull-only outbox flush unexpectedly succeeded")
	}
	if err := syncer.PushLocalAndFlushOnce(context.Background()); err == nil {
		t.Fatal("pull-only local push unexpectedly succeeded")
	}

	private := loadPersistedState(t, localDir)
	if private.SyncMode != "pull-only" || !private.BootstrapComplete {
		t.Fatalf("private state did not persist completed pull-only mode: %+v", private)
	}
	public := readPublicStateFile(t, localDir)
	if public.SyncMode != "pull-only" {
		t.Fatalf("public state syncMode = %q, want pull-only", public.SyncMode)
	}
}

func TestSyncOncePullOnlyTransitionRoundTripRestoresScopeDerivedPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits are not enforced on Windows")
	}

	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
			"/notion/Docs/B.md": {
				Path:        "/notion/Docs/B.md",
				Revision:    "rev_2",
				ContentType: "text/markdown",
				Content:     "# B",
			},
		},
		revisionCounter: 2,
	}
	localDir := t.TempDir()
	webSocket := false
	scopes := []string{"relayfile:fs:write:/notion/Docs/A.md"}
	mirror, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_pull_only_transition",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		SyncMode:    "mirror",
		WebSocket:   &webSocket,
		Scopes:      scopes,
	})
	if err != nil {
		t.Fatalf("new mirror syncer failed: %v", err)
	}
	if err := mirror.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial mirror sync failed: %v", err)
	}

	writableFile := filepath.Join(localDir, "Docs", "A.md")
	readOnlyFile := filepath.Join(localDir, "Docs", "B.md")
	info, err := os.Stat(writableFile)
	if err != nil {
		t.Fatalf("stat mirrored file: %v", err)
	}
	if got := info.Mode().Perm() & 0o222; got == 0 {
		t.Fatalf("mirror file unexpectedly has no write bits: mode=%#o", info.Mode().Perm())
	}
	info, err = os.Stat(readOnlyFile)
	if err != nil {
		t.Fatalf("stat scope-read-only mirror file: %v", err)
	}
	if got := info.Mode().Perm() & 0o222; got != 0 {
		t.Fatalf("scope-read-only mirror file has write bits %#o, want none", got)
	}
	// Model a mature mirror whose persisted cursor is already at the event
	// feed tip. The pull-only transition must chmod its existing files even
	// though the next incremental probe has no changed content to apply.
	client.events = append(client.events, FilesystemEvent{EventID: "evt_tip"})
	mirror.state.EventsCursor = "evt_tip"
	if err := mirror.saveState(); err != nil {
		t.Fatalf("persist usable events cursor: %v", err)
	}
	readsBeforeTransition := client.requestedReadCalls()

	pullOnly, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_pull_only_transition",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		SyncMode:    "pull-only",
		WebSocket:   &webSocket,
		Scopes:      scopes,
	})
	if err != nil {
		t.Fatalf("new pull-only syncer failed: %v", err)
	}
	if err := pullOnly.SyncOnce(context.Background()); err != nil {
		t.Fatalf("quiet pull-only transition failed: %v", err)
	}

	info, err = os.Stat(writableFile)
	if err != nil {
		t.Fatalf("stat transitioned file: %v", err)
	}
	if got := info.Mode().Perm() & 0o222; got != 0 {
		t.Fatalf("transitioned file has write bits %#o, want none", got)
	}
	if got := client.requestedReadCalls(); got != readsBeforeTransition {
		t.Fatalf("quiet transition fetched unchanged remote content: reads=%d, want %d", got, readsBeforeTransition)
	}
	state := loadPersistedState(t, localDir)
	if state.SyncMode != "pull-only" || !state.Files["/notion/Docs/A.md"].ReadOnly {
		t.Fatalf("transition state did not persist pull-only permissions: %+v", state)
	}

	mirrorAgain, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_pull_only_transition",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		SyncMode:    "mirror",
		WebSocket:   &webSocket,
		Scopes:      scopes,
	})
	if err != nil {
		t.Fatalf("new resumed mirror syncer failed: %v", err)
	}
	if err := mirrorAgain.SyncOnce(context.Background()); err != nil {
		t.Fatalf("quiet transition back to mirror failed: %v", err)
	}

	info, err = os.Stat(writableFile)
	if err != nil {
		t.Fatalf("stat restored writable file: %v", err)
	}
	if got := info.Mode().Perm() & 0o222; got == 0 {
		t.Fatalf("write-scoped file stayed read-only after returning to mirror: mode=%#o", info.Mode().Perm())
	}
	info, err = os.Stat(readOnlyFile)
	if err != nil {
		t.Fatalf("stat restored scope-read-only file: %v", err)
	}
	if got := info.Mode().Perm() & 0o222; got != 0 {
		t.Fatalf("scope-read-only file became writable after returning to mirror: mode=%#o", info.Mode().Perm())
	}
	state = loadPersistedState(t, localDir)
	if state.SyncMode != "mirror" || state.Files["/notion/Docs/A.md"].ReadOnly || !state.Files["/notion/Docs/B.md"].ReadOnly {
		t.Fatalf("mirror transition did not restore scope-derived state: %+v", state)
	}

	if err := os.WriteFile(writableFile, []byte("# local after mirror"), 0o644); err != nil {
		t.Fatalf("edit restored writable file: %v", err)
	}
	if err := mirrorAgain.HandleLocalChange(context.Background(), "Docs/A.md", fsnotify.Write); err != nil {
		t.Fatalf("write back after returning to mirror: %v", err)
	}
	if got := client.files["/notion/Docs/A.md"].Content; got != "# local after mirror" {
		t.Fatalf("restored mirror did not write local edit remotely: %q", got)
	}
}

func TestSyncOncePullOnlyTransitionSkipsNonRegularTrackedPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink and POSIX mode behavior differs on Windows")
	}

	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/directory.md": {Path: "/notion/Docs/directory.md", Revision: "rev_1", Content: "directory replacement"},
			"/notion/Docs/symlink.md":   {Path: "/notion/Docs/symlink.md", Revision: "rev_2", Content: "symlink replacement"},
			"/notion/Docs/healthy.md":   {Path: "/notion/Docs/healthy.md", Revision: "rev_3", Content: "healthy"},
		},
		revisionCounter: 3,
	}
	localDir := t.TempDir()
	webSocket := false
	mirror, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_pull_only_non_regular",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		SyncMode:    "mirror",
		WebSocket:   &webSocket,
	})
	if err != nil {
		t.Fatalf("new mirror syncer failed: %v", err)
	}
	if err := mirror.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial mirror sync failed: %v", err)
	}

	directoryPath := filepath.Join(localDir, "Docs", "directory.md")
	symlinkPath := filepath.Join(localDir, "Docs", "symlink.md")
	healthyPath := filepath.Join(localDir, "Docs", "healthy.md")
	if err := os.Remove(directoryPath); err != nil {
		t.Fatalf("remove tracked file for directory replacement: %v", err)
	}
	if err := os.Mkdir(directoryPath, 0o755); err != nil {
		t.Fatalf("replace tracked file with directory: %v", err)
	}
	if err := os.Remove(symlinkPath); err != nil {
		t.Fatalf("remove tracked file for symlink replacement: %v", err)
	}
	externalFile := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(externalFile, []byte("outside"), 0o644); err != nil {
		t.Fatalf("write external symlink target: %v", err)
	}
	if err := os.Symlink(externalFile, symlinkPath); err != nil {
		t.Fatalf("replace tracked file with symlink: %v", err)
	}
	client.events = append(client.events, FilesystemEvent{EventID: "evt_tip"})
	mirror.state.EventsCursor = "evt_tip"
	if err := mirror.saveState(); err != nil {
		t.Fatalf("persist usable events cursor: %v", err)
	}

	pullOnly, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_pull_only_non_regular",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		SyncMode:    "pull-only",
		WebSocket:   &webSocket,
	})
	if err != nil {
		t.Fatalf("new pull-only syncer failed: %v", err)
	}
	if err := pullOnly.SyncOnce(context.Background()); err != nil {
		t.Fatalf("pull-only transition with non-regular paths failed: %v", err)
	}

	if info, err := os.Lstat(directoryPath); err != nil || !info.IsDir() {
		t.Fatalf("directory replacement changed during transition: info=%v err=%v", info, err)
	}
	if info, err := os.Lstat(symlinkPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink replacement changed during transition: info=%v err=%v", info, err)
	}
	if info, err := os.Stat(externalFile); err != nil {
		t.Fatalf("stat external symlink target: %v", err)
	} else if got := info.Mode().Perm() & 0o222; got == 0 {
		t.Fatalf("transition followed symlink and changed external permissions: mode=%#o", info.Mode().Perm())
	}
	if info, err := os.Stat(healthyPath); err != nil {
		t.Fatalf("stat healthy tracked file: %v", err)
	} else if got := info.Mode().Perm() & 0o222; got != 0 {
		t.Fatalf("healthy tracked file has write bits %#o, want none", got)
	}
}

func TestOneShotStatusUpdatesDoNotRefreshListenerHeartbeat(t *testing.T) {
	baseline := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)
	syncer := &Syncer{listenerHeartbeatAt: baseline}

	syncer.markSyncSuccess()
	if !syncer.listenerHeartbeatAt.Equal(baseline) {
		t.Fatalf("one-shot success refreshed listener heartbeat to %s", syncer.listenerHeartbeatAt)
	}
	syncer.markSyncError(errors.New("writeback failed"))
	if !syncer.listenerHeartbeatAt.Equal(baseline) {
		t.Fatalf("one-shot error refreshed listener heartbeat to %s", syncer.listenerHeartbeatAt)
	}
}

func TestHandleLocalChangeIgnoresAlreadyTrackedContent(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_watcher_echo",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	localFile := filepath.Join(localDir, "Docs", "A.md")
	assertLocalFileContent(t, localFile, "# A")

	if err := syncer.HandleLocalChange(context.Background(), "Docs/A.md", fsnotify.Write); err != nil {
		t.Fatalf("handle unchanged local write failed: %v", err)
	}

	if client.writeFileCalls != 0 || client.bulkWriteCalls != 0 {
		t.Fatalf("expected unchanged watcher event not to push, got %d write calls and %d bulk calls", client.writeFileCalls, client.bulkWriteCalls)
	}
	remote := client.files["/notion/Docs/A.md"]
	if remote.Revision != "rev_1" {
		t.Fatalf("expected remote revision to remain rev_1, got %q", remote.Revision)
	}
}

func TestLazyReposSkipsEagerFetchOfIssuesOnStartup(t *testing.T) {
	t.Setenv("RELAYFILE_LAZY_REPOS", "")
	t.Setenv("RELAYFILE_MOUNT_LAZY_GITHUB_REPOS", "")

	client := &fakeClient{
		files: map[string]RemoteFile{
			"/github/repos/octocat/hello-world/_index.json": {
				Path:        "/github/repos/octocat/hello-world/_index.json",
				Revision:    "rev_index",
				ContentType: "application/json",
				Content:     `{"repo":"hello-world"}`,
			},
			"/github/repos/octocat/hello-world/issues/issue-1.json": {
				Path:        "/github/repos/octocat/hello-world/issues/issue-1.json",
				Revision:    "rev_issue_1",
				ContentType: "application/json",
				Content:     `{"id":1}`,
			},
		},
		revisionCounter: 2,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_lazy_repos_on",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
		LazyRepos:   boolPtr(true),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("lazy-repos sync failed: %v", err)
	}

	if got := client.readFileCallsByPath["/github/repos/octocat/hello-world/issues/issue-1.json"]; got != 0 {
		t.Fatalf("expected zero eager issue reads in lazy mode, got %d", got)
	}
	if client.listTreeCalls != 1 {
		t.Fatalf("expected one bootstrap ListTree call, got %d", client.listTreeCalls)
	}
}

func TestLazyReposDefaultsToEagerFetchOfIssues(t *testing.T) {
	t.Setenv("RELAYFILE_LAZY_REPOS", "")
	t.Setenv("RELAYFILE_MOUNT_LAZY_GITHUB_REPOS", "")

	client := &fakeClient{
		files: map[string]RemoteFile{
			"/github/repos/octocat/hello-world/_index.json": {
				Path:        "/github/repos/octocat/hello-world/_index.json",
				Revision:    "rev_index",
				ContentType: "application/json",
				Content:     `{"repo":"hello-world"}`,
			},
			"/github/repos/octocat/hello-world/issues/issue-1.json": {
				Path:        "/github/repos/octocat/hello-world/issues/issue-1.json",
				Revision:    "rev_issue_1",
				ContentType: "application/json",
				Content:     `{"id":1}`,
			},
		},
		revisionCounter: 2,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_lazy_repos_default",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("default sync failed: %v", err)
	}

	if got := client.readFileCallsByPath["/github/repos/octocat/hello-world/issues/issue-1.json"]; got < 1 {
		t.Fatalf("expected eager issue reads by default, got %d", got)
	}
}

func TestLazyReposEnvFallbackStillSkipsEagerFetchOfIssues(t *testing.T) {
	t.Setenv("RELAYFILE_LAZY_REPOS", "true")
	t.Setenv("RELAYFILE_MOUNT_LAZY_GITHUB_REPOS", "")

	client := &fakeClient{
		files: map[string]RemoteFile{
			"/github/repos/octocat/hello-world/_index.json": {
				Path:        "/github/repos/octocat/hello-world/_index.json",
				Revision:    "rev_index",
				ContentType: "application/json",
				Content:     `{"repo":"hello-world"}`,
			},
			"/github/repos/octocat/hello-world/issues/issue-1.json": {
				Path:        "/github/repos/octocat/hello-world/issues/issue-1.json",
				Revision:    "rev_issue_1",
				ContentType: "application/json",
				Content:     `{"id":1}`,
			},
		},
		revisionCounter: 2,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_lazy_repos_env",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("env lazy sync failed: %v", err)
	}

	if got := client.readFileCallsByPath["/github/repos/octocat/hello-world/issues/issue-1.json"]; got != 0 {
		t.Fatalf("expected zero eager issue reads when env opts into lazy mode, got %d", got)
	}
}

func TestLazyReposOffStillFetchesIssues(t *testing.T) {
	t.Setenv("RELAYFILE_LAZY_REPOS", "")
	t.Setenv("RELAYFILE_MOUNT_LAZY_GITHUB_REPOS", "")

	client := &fakeClient{
		files: map[string]RemoteFile{
			"/github/repos/octocat/hello-world/_index.json": {
				Path:        "/github/repos/octocat/hello-world/_index.json",
				Revision:    "rev_index",
				ContentType: "application/json",
				Content:     `{"repo":"hello-world"}`,
			},
			"/github/repos/octocat/hello-world/issues/issue-1.json": {
				Path:        "/github/repos/octocat/hello-world/issues/issue-1.json",
				Revision:    "rev_issue_1",
				ContentType: "application/json",
				Content:     `{"id":1}`,
			},
		},
		revisionCounter: 2,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_lazy_repos_off",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
		LazyRepos:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("non-lazy sync failed: %v", err)
	}

	if got := client.readFileCallsByPath["/github/repos/octocat/hello-world/issues/issue-1.json"]; got < 1 {
		t.Fatalf("expected eager issue reads when lazy mode is off, got %d", got)
	}
}

func TestLazyReposExplicitFalseOverridesEnv(t *testing.T) {
	t.Setenv("RELAYFILE_LAZY_REPOS", "true")
	t.Setenv("RELAYFILE_MOUNT_LAZY_GITHUB_REPOS", "")

	client := &fakeClient{
		files: map[string]RemoteFile{
			"/github/repos/octocat/hello-world/_index.json": {
				Path:        "/github/repos/octocat/hello-world/_index.json",
				Revision:    "rev_index",
				ContentType: "application/json",
				Content:     `{"repo":"hello-world"}`,
			},
			"/github/repos/octocat/hello-world/issues/issue-1.json": {
				Path:        "/github/repos/octocat/hello-world/issues/issue-1.json",
				Revision:    "rev_issue_1",
				ContentType: "application/json",
				Content:     `{"id":1}`,
			},
		},
		revisionCounter: 2,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_lazy_repos_explicit_false",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
		LazyRepos:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("explicit non-lazy sync failed: %v", err)
	}

	if got := client.readFileCallsByPath["/github/repos/octocat/hello-world/issues/issue-1.json"]; got < 1 {
		t.Fatalf("expected eager issue reads when explicit lazy mode is off, got %d", got)
	}
}

func TestIsUnderLazyGithubRepoSubtree(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		remoteRoot string
		remotePath string
		want       bool
	}{
		{
			name:       "repos root",
			remoteRoot: "/",
			remotePath: "/github/repos",
			want:       false,
		},
		{
			name:       "repo root",
			remoteRoot: "/",
			remotePath: "/github/repos/octocat/hello-world",
			want:       false,
		},
		{
			name:       "repo subtree file",
			remoteRoot: "/",
			remotePath: "/github/repos/octocat/hello-world/issues/issue-1.json",
			want:       true,
		},
		{
			name:       "repo subtree trailing slash",
			remoteRoot: "/",
			remotePath: "/github/repos/octocat/hello-world/issues/",
			want:       true,
		},
		{
			name:       "other integration",
			remoteRoot: "/",
			remotePath: "/notion/pages/x.json",
			want:       false,
		},
		{
			name:       "slack integration",
			remoteRoot: "/",
			remotePath: "/slack/channels/C123/messages/1711111000_000100.json",
			want:       false,
		},
		{
			name:       "memory integration",
			remoteRoot: "/",
			remotePath: "/memory/workspace/daily-ship.md",
			want:       false,
		},
		{
			name:       "root github dir",
			remoteRoot: "/",
			remotePath: "/github",
			want:       false,
		},
		{
			name:       "nested remote root",
			remoteRoot: "/relay",
			remotePath: "/relay/github/repos/octocat/hello-world/issues/issue-1.json",
			want:       true,
		},
		{
			name:       "scoped org remote root repo subtree file",
			remoteRoot: "/github/repos/AgentWorkforce",
			remotePath: "/github/repos/AgentWorkforce/cloud/pulls/123.json",
			want:       true,
		},
		{
			name:       "scoped org and repo remote root repo subtree file",
			remoteRoot: "/github/repos/AgentWorkforce/cloud/pulls",
			remotePath: "/github/repos/AgentWorkforce/cloud/pulls/123.json",
			want:       true,
		},
		{
			name:       "scoped org remote root repo root",
			remoteRoot: "/github/repos/AgentWorkforce",
			remotePath: "/github/repos/AgentWorkforce/cloud",
			want:       false,
		},
		{
			name:       "outside scoped org remote root",
			remoteRoot: "/github/repos/AgentWorkforce",
			remotePath: "/github/repos/OtherOrg/cloud/pulls/123.json",
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isUnderLazyGithubRepoSubtree(tt.remoteRoot, tt.remotePath); got != tt.want {
				t.Fatalf("isUnderLazyGithubRepoSubtree(%q, %q) = %v, want %v", tt.remoteRoot, tt.remotePath, got, tt.want)
			}
		})
	}
}

// TestShouldSkipLazyUntrackedPush pins the exact contract of the guard added
// to fix the daily-ship materialization push hazard: a broad-root lazy daemon
// must not treat a pre-pulled (untracked) canonical record under a lazy
// GitHub repo subtree as a new local write, but must still push writeback
// drafts/commands and must never suppress pushes when lazy mode (or the
// guard itself) is off.
func TestShouldSkipLazyUntrackedPush(t *testing.T) {
	t.Parallel()

	newSyncerFor := func(t *testing.T, lazyRepos, lazySkip bool, tracked map[string]struct{}) *Syncer {
		t.Helper()
		client := &fakeClient{files: map[string]RemoteFile{}}
		syncer, err := NewSyncer(client, SyncerOptions{
			WorkspaceID:           "ws_should_skip",
			RemoteRoot:            "/",
			LocalRoot:             t.TempDir(),
			LazyRepos:             boolPtr(lazyRepos),
			LazySkipUntrackedPush: boolPtr(lazySkip),
		})
		if err != nil {
			t.Fatalf("NewSyncer: %v", err)
		}
		for remotePath := range tracked {
			syncer.state.Files[normalizeRemotePath(remotePath)] = trackedFile{}
		}
		return syncer
	}

	const subtreeFile = "/github/repos/octocat/hello-world/pulls/pr-1.json"
	const draftFile = "/github/repos/octocat/hello-world/pulls/factory-create-1.json"
	const outsideFile = "/notion/pages/x.json"

	tests := []struct {
		name       string
		lazyRepos  bool
		lazySkip   bool
		tracked    map[string]struct{}
		remotePath string
		want       bool
	}{
		{
			name:       "untracked lazy subtree file skipped",
			lazyRepos:  true,
			lazySkip:   true,
			remotePath: subtreeFile,
			want:       true,
		},
		{
			name:       "tracked lazy subtree file still pushes",
			lazyRepos:  true,
			lazySkip:   true,
			tracked:    map[string]struct{}{subtreeFile: {}},
			remotePath: subtreeFile,
			want:       false,
		},
		{
			name:       "untracked draft under lazy subtree still pushes",
			lazyRepos:  true,
			lazySkip:   true,
			remotePath: draftFile,
			want:       false,
		},
		{
			name:       "untracked file outside lazy subtree still pushes",
			lazyRepos:  true,
			lazySkip:   true,
			remotePath: outsideFile,
			want:       false,
		},
		{
			name:       "lazy repos off never skips",
			lazyRepos:  false,
			lazySkip:   true,
			remotePath: subtreeFile,
			want:       false,
		},
		{
			name:       "guard disabled never skips",
			lazyRepos:  true,
			lazySkip:   false,
			remotePath: subtreeFile,
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			syncer := newSyncerFor(t, tt.lazyRepos, tt.lazySkip, tt.tracked)
			if got := syncer.shouldSkipLazyUntrackedPush(tt.remotePath); got != tt.want {
				t.Fatalf("shouldSkipLazyUntrackedPush(%q) = %v, want %v", tt.remotePath, got, tt.want)
			}
		})
	}
}

// TestLazyDaemonReconcileSkipsPushForPrePulledUntrackedSubtree is the
// acceptance test for the daily-ship materialization push hazard: cloud's
// scoped non-lazy pre-pull (its own isolated state) materializes a GitHub PR
// subtree into a broad-root daemon's localDir before the daemon's first
// cycle. The broad daemon then runs with --lazy-repos and an fs:write
// provider-root scope, but its OWN state is fresh/isolated and never tracked
// those files. Before the fix, scanLocalFiles walked the whole localDir with
// no lazy filter, so pushLocal treated the pre-pulled records as brand-new
// local writes and pushed them upstream as agent_write — minting a spurious
// revision, file.updated event, and provider writeback for content the agent
// never touched. This test asserts zero BulkWrite operations for that
// subtree after the fix.
func TestLazyDaemonReconcileSkipsPushForPrePulledUntrackedSubtree(t *testing.T) {
	const remoteRoot = "/github/repos/octocat/hello-world/pulls"
	const prOne = remoteRoot + "/pr-1.json"
	const prTwo = remoteRoot + "/pr-2.json"

	client := &fakeClient{
		files: map[string]RemoteFile{
			prOne: {Path: prOne, Revision: "rev_pr_1", ContentType: "application/json", Content: `{"number":1}`},
			prTwo: {Path: prTwo, Revision: "rev_pr_2", ContentType: "application/json", Content: `{"number":2}`},
		},
		revisionCounter: 2,
	}

	localRootBase := t.TempDir()
	scopedLocal := filepath.Join(localRootBase, filepath.FromSlash(strings.TrimPrefix(remoteRoot, "/")))
	if err := os.MkdirAll(scopedLocal, 0o755); err != nil {
		t.Fatalf("mkdir scoped local dir: %v", err)
	}

	// Step 1: scoped, non-lazy pre-pull with its own state file materializes
	// the PR subtree into the broad daemon's localDir.
	prePull, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_daily_ship",
		RemoteRoot:  remoteRoot,
		LocalRoot:   scopedLocal,
		StateFile:   filepath.Join(t.TempDir(), "prepull-state.json"),
		LazyRepos:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("NewSyncer prePull: %v", err)
	}
	if err := prePull.SyncOnce(context.Background()); err != nil {
		t.Fatalf("prePull.SyncOnce: %v", err)
	}
	if _, err := os.Stat(filepath.Join(scopedLocal, "pr-1.json")); err != nil {
		t.Fatalf("expected pre-pulled pr-1.json on disk: %v", err)
	}

	bulkWriteCallsBeforeDaemon := client.bulkWriteCalls

	// Step 2: broad-root lazy daemon, isolated default state, fs:write
	// provider-root scope, same localDir base.
	daemon, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_daily_ship",
		RemoteRoot:  "/",
		LocalRoot:   localRootBase,
		StateFile:   filepath.Join(t.TempDir(), "daemon-state.json"),
		LazyRepos:   boolPtr(true),
		Scopes:      []string{"relayfile:fs:write:/"},
	})
	if err != nil {
		t.Fatalf("NewSyncer daemon: %v", err)
	}
	if err := daemon.Reconcile(context.Background()); err != nil {
		t.Fatalf("daemon.Reconcile: %v", err)
	}

	if got := client.bulkWriteCalls; got != bulkWriteCallsBeforeDaemon {
		t.Fatalf("expected zero BulkWrite calls from the lazy daemon for the pre-pulled subtree, got %d new call(s); batches=%+v", got-bulkWriteCallsBeforeDaemon, client.bulkWriteBatches)
	}
	for remotePath := range client.files {
		if remotePath == prOne || remotePath == prTwo {
			if got := client.files[remotePath].Revision; got != "rev_pr_1" && got != "rev_pr_2" {
				t.Fatalf("expected pre-pull revision to be unchanged for %s, got %s", remotePath, got)
			}
		}
	}
	if got := daemon.state.Counters.SkippedLazyUntrackedPush; got < 2 {
		t.Fatalf("expected SkippedLazyUntrackedPush >= 2, got %d", got)
	}
	if _, tracked := daemon.state.Files[normalizeRemotePath(prOne)]; tracked {
		t.Fatalf("pre-pulled subtree file must remain untracked by the lazy daemon's own state")
	}
}

// TestLazyDaemonStillPushesUntrackedDraftUnderLazySubtree is the regression
// test proving the exemption for real agent-authored writeback drafts: even
// though a draft file is untracked and sits under a lazy GitHub repo
// subtree, it is a genuine local write (isMountWritebackCreateDraftPath) and
// must still push.
func TestLazyDaemonStillPushesUntrackedDraftUnderLazySubtree(t *testing.T) {
	const remoteRoot = "/github/repos/octocat/hello-world/pulls"
	const draftRemotePath = remoteRoot + "/factory-create-comment.json"

	client := &fakeClient{files: map[string]RemoteFile{}}
	localDir := t.TempDir()
	scopedLocal := filepath.Join(localDir, filepath.FromSlash(strings.TrimPrefix(remoteRoot, "/")))
	if err := os.MkdirAll(scopedLocal, 0o755); err != nil {
		t.Fatalf("mkdir scoped local dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(scopedLocal, "factory-create-comment.json"), []byte(`{"body":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed draft file: %v", err)
	}

	daemon, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_daily_ship_draft",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
		StateFile:   filepath.Join(t.TempDir(), "daemon-state.json"),
		LazyRepos:   boolPtr(true),
		Scopes:      []string{"relayfile:fs:write:/"},
	})
	if err != nil {
		t.Fatalf("NewSyncer daemon: %v", err)
	}
	if err := daemon.Reconcile(context.Background()); err != nil {
		t.Fatalf("daemon.Reconcile: %v", err)
	}

	if client.bulkWriteCalls == 0 {
		t.Fatalf("expected the untracked draft under the lazy subtree to push via BulkWrite")
	}
	if _, ok := client.files[normalizeRemotePath(draftRemotePath)]; !ok {
		t.Fatalf("expected draft file %s to have been written upstream, got files=%+v", draftRemotePath, client.files)
	}
	if got := daemon.state.Counters.SkippedLazyUntrackedPush; got != 0 {
		t.Fatalf("expected the draft push not to be counted as a lazy-untracked skip, got %d", got)
	}
}

// TestNonLazyMountStillPushesUntrackedSubtreeFile is the regression test
// proving the new guard is a no-op when --lazy-repos is off: a non-lazy
// mount must keep pushing any untracked local file exactly as before,
// including one that happens to sit under what would be a lazy GitHub repo
// subtree path.
func TestNonLazyMountStillPushesUntrackedSubtreeFile(t *testing.T) {
	const remoteRoot = "/github/repos/octocat/hello-world/pulls"
	const fileRemotePath = remoteRoot + "/pr-3.json"

	client := &fakeClient{files: map[string]RemoteFile{}}
	localDir := t.TempDir()
	scopedLocal := filepath.Join(localDir, filepath.FromSlash(strings.TrimPrefix(remoteRoot, "/")))
	if err := os.MkdirAll(scopedLocal, 0o755); err != nil {
		t.Fatalf("mkdir scoped local dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(scopedLocal, "pr-3.json"), []byte(`{"number":3}`), 0o644); err != nil {
		t.Fatalf("seed local file: %v", err)
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_non_lazy",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
		StateFile:   filepath.Join(t.TempDir(), "state.json"),
		LazyRepos:   boolPtr(false),
		Scopes:      []string{"relayfile:fs:write:/"},
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if client.bulkWriteCalls == 0 {
		t.Fatalf("expected non-lazy mount to push the untracked local file")
	}
	if _, ok := client.files[normalizeRemotePath(fileRemotePath)]; !ok {
		t.Fatalf("expected %s to have been written upstream, got files=%+v", fileRemotePath, client.files)
	}
	if got := syncer.state.Counters.SkippedLazyUntrackedPush; got != 0 {
		t.Fatalf("expected zero SkippedLazyUntrackedPush for a non-lazy mount, got %d", got)
	}
}

// TestIsGithubAdapterCreateCommandPath pins the enumerated GitHub adapter
// create-command table (see the doc comment on
// githubAdapterCreateCommandPathPatterns for file:line citations into
// ../relayfile-adapters). Positive cases cover every create root the
// adapter accepts, including arbitrary-name leaves; negative cases cover
// the adapter's canonical/patch surface (numeric ids, the literal "meta"
// leaf) and a path outside every command root.
func TestIsGithubAdapterCreateCommandPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		remotePath string
		want       bool
	}{
		// issues (writeback.ts:35-36, resources.ts:12-18 idPattern ^[1-9]\d*$)
		{"issue numeric leaf is canonical patch", "/github/repos/octocat/hello-world/issues/42.json", false},
		{"issue arbitrary leaf is create", "/github/repos/octocat/hello-world/issues/draft.json", true},
		{"issue factory-style leaf is create", "/github/repos/octocat/hello-world/issues/new-issue.json", true},

		// issue comments (writeback.ts:41-42, resources.ts:19-26 idPattern ^(?:meta|\d+)$)
		{"issue comment numeric leaf is canonical patch", "/github/repos/octocat/hello-world/issues/42/comments/7.json", false},
		{"issue comment meta.json is canonical patch", "/github/repos/octocat/hello-world/issues/42/comments/7/meta.json", false},
		{"issue comment arbitrary leaf is create", "/github/repos/octocat/hello-world/issues/42/comments/new-comment.json", true},

		// reviews (writeback.ts:31-32, resources.ts:27-34 idPattern ^\d+$)
		{"review numeric leaf is canonical patch", "/github/repos/octocat/hello-world/pulls/7/reviews/991.json", false},
		{"review arbitrary leaf is create", "/github/repos/octocat/hello-world/pulls/7/reviews/draft.json", true},
		{"review arbitrary leaf under slugged PR is create", "/github/repos/octocat/hello-world/pulls/7__fix-bug/reviews/draft.json", true},

		// PR review-comment replies (writeback.ts:43-45, resources.ts:43-50 idPattern ^\d+$)
		{"reply numeric leaf is canonical patch", "/github/repos/octocat/hello-world/pulls/7/review-comments/991/replies/55.json", false},
		{"reply draft.json is create", "/github/repos/octocat/hello-world/pulls/7/review-comments/991/replies/draft.json", true},
		{"reply reply-draft.json is create", "/github/repos/octocat/hello-world/pulls/7/review-comments/991/replies/reply-draft.json", true},
		{"reply new-reply.json is create", "/github/repos/octocat/hello-world/pulls/7/review-comments/991/replies/new-reply.json", true},
		{"reply under slugged PR new-reply.json is create", "/github/repos/octocat/hello-world/pulls/7__fix-bug/review-comments/991/replies/new-reply.json", true},

		// merge (writeback.ts:33-34, resources.ts:35-42) — always the exact
		// command leaf, no numeric-leaf variant of its own.
		{"merge.json is always a create command", "/github/repos/octocat/hello-world/pulls/7/merge.json", true},
		{"merge.json under slugged PR is always a create command", "/github/repos/octocat/hello-world/pulls/7__fix-bug/merge.json", true},

		// outside every command root
		{"draft.json outside any command root is not a create command", "/github/repos/octocat/hello-world/pulls/draft.json", false},
		{"path outside github entirely is not a create command", "/notion/pages/draft.json", false},

		// reserved/auxiliary provider payloads (go-verify fresh-eyes finding
		// on 8d02e074): _index.json resource indexes and dotfile manifests
		// are first-class remote payloads (applyRemoteFile,
		// syncer.go:5242-5244), not commands, even though their nonnumeric
		// leaf would otherwise match a create root.
		{"issues/_index.json is a reserved auxiliary payload, not a create command", "/github/repos/octocat/hello-world/issues/_index.json", false},
		{"issue comments _index.json is a reserved auxiliary payload", "/github/repos/octocat/hello-world/issues/42/comments/_index.json", false},
		{"reviews _index.json is a reserved auxiliary payload", "/github/repos/octocat/hello-world/pulls/7/reviews/_index.json", false},
		{"replies _index.json is a reserved auxiliary payload", "/github/repos/octocat/hello-world/pulls/7/review-comments/991/replies/_index.json", false},
		// The reserved exclusion is EXACT-name only: the adapter create
		// contract has no `_`/`.` prefix reservation (adapter-core
		// file-native-router.ts:148-186,637-710), so prefix-named leaves are
		// valid create commands and MUST classify as create.
		{"underscore-prefixed leaf under issues is a valid create command", "/github/repos/octocat/hello-world/issues/_draft.json", true},
		{"dotfile leaf under issues is a valid create command", "/github/repos/octocat/hello-world/issues/.draft.json", true},

		// adapter-core's router explicitly ignores reserved writeback stems
		// (isReservedWritebackFilename, file-native-router.ts:695-706) —
		// pushing them would only create spurious revisions/events, so the
		// guard keeps them skipped (cubic P1 on 20c374db).
		{"tmp dotfile stem is reserved, not a create", "/github/repos/octocat/hello-world/issues/.tmp.json", false},
		{"tmp-suffixed stem is reserved, not a create", "/github/repos/octocat/hello-world/issues/foo.tmp.json", false},
		{"partial-suffixed stem is reserved, not a create", "/github/repos/octocat/hello-world/issues/bar.partial.json", false},
		{"schema stem is reserved, not a create", "/github/repos/octocat/hello-world/issues/.schema.json", false},
		{"bare partial stem is reserved, not a create", "/github/repos/octocat/hello-world/issues/partial.json", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isGithubAdapterCreateCommandPath(tt.remotePath); got != tt.want {
				t.Fatalf("isGithubAdapterCreateCommandPath(%q) = %v, want %v", tt.remotePath, got, tt.want)
			}
		})
	}
}

// TestShouldSkipLazyUntrackedPushGithubAdapterCreateRoots exercises the full
// shouldSkipLazyUntrackedPush guard (not just the pure classifier) across
// every adapter create root plus the negative canonical/out-of-root cases
// the converged review spec called out explicitly: numeric review/reply
// leaves, comments/<id>/meta.json, and a draft.json OUTSIDE any command
// root must all still be skipped.
func TestShouldSkipLazyUntrackedPushGithubAdapterCreateRoots(t *testing.T) {
	t.Parallel()

	newUntrackedSyncer := func(t *testing.T) *Syncer {
		t.Helper()
		client := &fakeClient{files: map[string]RemoteFile{}}
		syncer, err := NewSyncer(client, SyncerOptions{
			WorkspaceID:           "ws_adapter_roots",
			RemoteRoot:            "/",
			LocalRoot:             t.TempDir(),
			LazyRepos:             boolPtr(true),
			LazySkipUntrackedPush: boolPtr(true),
		})
		if err != nil {
			t.Fatalf("NewSyncer: %v", err)
		}
		return syncer
	}

	tests := []struct {
		name       string
		remotePath string
		wantSkip   bool
	}{
		{"issue arbitrary leaf pushes", "/github/repos/octocat/hello-world/issues/draft.json", false},
		{"issue comment arbitrary leaf pushes", "/github/repos/octocat/hello-world/issues/42/comments/new-comment.json", false},
		{"review draft.json pushes", "/github/repos/octocat/hello-world/pulls/7/reviews/draft.json", false},
		{"reply new-reply.json pushes", "/github/repos/octocat/hello-world/pulls/7/review-comments/991/replies/new-reply.json", false},
		{"reply reply-draft.json pushes", "/github/repos/octocat/hello-world/pulls/7/review-comments/991/replies/reply-draft.json", false},
		{"merge.json pushes", "/github/repos/octocat/hello-world/pulls/7/merge.json", false},
		{"review numeric leaf stays skipped", "/github/repos/octocat/hello-world/pulls/7/reviews/991.json", true},
		{"reply numeric leaf stays skipped", "/github/repos/octocat/hello-world/pulls/7/review-comments/991/replies/55.json", true},
		{"comment meta.json stays skipped", "/github/repos/octocat/hello-world/issues/42/comments/7/meta.json", true},
		{"issue numeric leaf stays skipped", "/github/repos/octocat/hello-world/issues/42.json", true},
		{"draft.json outside any command root stays skipped", "/github/repos/octocat/hello-world/pulls/draft.json", true},
		{"issues _index.json stays skipped", "/github/repos/octocat/hello-world/issues/_index.json", true},
		{"issues _draft.json is a valid create and must push", "/github/repos/octocat/hello-world/issues/_draft.json", false},
		{"issues .draft.json is a valid create and must push", "/github/repos/octocat/hello-world/issues/.draft.json", false},
		{"issue comments _index.json stays skipped", "/github/repos/octocat/hello-world/issues/42/comments/_index.json", true},
		{"reviews _index.json stays skipped", "/github/repos/octocat/hello-world/pulls/7/reviews/_index.json", true},
		{"replies _index.json stays skipped", "/github/repos/octocat/hello-world/pulls/7/review-comments/991/replies/_index.json", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			syncer := newUntrackedSyncer(t)
			if got := syncer.shouldSkipLazyUntrackedPush(tt.remotePath); got != tt.wantSkip {
				t.Fatalf("shouldSkipLazyUntrackedPush(%q) = %v, want %v", tt.remotePath, got, tt.wantSkip)
			}
		})
	}
}

// TestLazyDaemonPushesArbitraryLeafGithubAdapterCreateCommands is the
// end-to-end acceptance test for item 1 of the converged review spec: an
// untracked arbitrary-name leaf under a GitHub adapter create root (not
// just the pre-existing Relayfile draftFile()/factory-create-* spellings)
// must still push through a lazy daemon. Uses the PR review-comment-reply
// root go-verify's fresh-eyes review specifically flagged as missed by the
// original isMountWritebackCreateDraftPath-only exemption.
func TestLazyDaemonPushesArbitraryLeafGithubAdapterCreateCommands(t *testing.T) {
	const remoteRoot = "/github/repos/octocat/hello-world/pulls/7/review-comments/991/replies"
	const newReplyRemotePath = remoteRoot + "/new-reply.json"

	client := &fakeClient{files: map[string]RemoteFile{}}
	localDir := t.TempDir()
	scopedLocal := filepath.Join(localDir, filepath.FromSlash(strings.TrimPrefix(remoteRoot, "/")))
	if err := os.MkdirAll(scopedLocal, 0o755); err != nil {
		t.Fatalf("mkdir scoped local dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(scopedLocal, "new-reply.json"), []byte(`{"body":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed create-command file: %v", err)
	}

	daemon, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_adapter_create_push",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
		StateFile:   filepath.Join(t.TempDir(), "daemon-state.json"),
		LazyRepos:   boolPtr(true),
		Scopes:      []string{"relayfile:fs:write:/"},
	})
	if err != nil {
		t.Fatalf("NewSyncer daemon: %v", err)
	}
	if err := daemon.Reconcile(context.Background()); err != nil {
		t.Fatalf("daemon.Reconcile: %v", err)
	}

	if client.bulkWriteCalls == 0 {
		t.Fatalf("expected the untracked new-reply.json create command to push via BulkWrite")
	}
	if _, ok := client.files[normalizeRemotePath(newReplyRemotePath)]; !ok {
		t.Fatalf("expected %s to have been written upstream, got files=%+v", newReplyRemotePath, client.files)
	}
	if got := daemon.state.Counters.SkippedLazyUntrackedPush; got != 0 {
		t.Fatalf("expected the create-command push not to be counted as a lazy-untracked skip, got %d", got)
	}
}

// TestLazyDaemonSkipsCanonicalGithubAdapterLeaves is the negative
// counterpart: numeric/meta canonical leaves (the adapter's
// PATCH-by-editing-record surface) and a draft-named file OUTSIDE any
// command root must all remain skipped, proving the classifier does not
// over-exempt and reopen the original canonical-push hazard.
func TestLazyDaemonSkipsCanonicalGithubAdapterLeaves(t *testing.T) {
	const remoteRoot = "/github/repos/octocat/hello-world/pulls/7"

	client := &fakeClient{files: map[string]RemoteFile{}}
	localDir := t.TempDir()
	scopedLocal := filepath.Join(localDir, filepath.FromSlash(strings.TrimPrefix(remoteRoot, "/")))
	if err := os.MkdirAll(filepath.Join(scopedLocal, "reviews"), 0o755); err != nil {
		t.Fatalf("mkdir reviews dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(scopedLocal, "review-comments", "991", "replies"), 0o755); err != nil {
		t.Fatalf("mkdir replies dir: %v", err)
	}
	// Numeric review leaf: canonical patch surface, must stay skipped.
	if err := os.WriteFile(filepath.Join(scopedLocal, "reviews", "991.json"), []byte(`{"id":991}`), 0o644); err != nil {
		t.Fatalf("seed numeric review leaf: %v", err)
	}
	// Numeric reply leaf: canonical patch surface, must stay skipped.
	if err := os.WriteFile(filepath.Join(scopedLocal, "review-comments", "991", "replies", "55.json"), []byte(`{"id":55}`), 0o644); err != nil {
		t.Fatalf("seed numeric reply leaf: %v", err)
	}
	// draft.json directly under the PR root — not inside any adapter
	// command root (issues/comments/reviews/replies/merge.json) — must
	// stay skipped even though its basename looks draft-like.
	if err := os.WriteFile(filepath.Join(scopedLocal, "draft.json"), []byte(`{"not":"a command"}`), 0o644); err != nil {
		t.Fatalf("seed out-of-root draft.json: %v", err)
	}

	daemon, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_adapter_create_skip",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
		StateFile:   filepath.Join(t.TempDir(), "daemon-state.json"),
		LazyRepos:   boolPtr(true),
		Scopes:      []string{"relayfile:fs:write:/"},
	})
	if err != nil {
		t.Fatalf("NewSyncer daemon: %v", err)
	}
	if err := daemon.Reconcile(context.Background()); err != nil {
		t.Fatalf("daemon.Reconcile: %v", err)
	}

	if got := client.bulkWriteCalls; got != 0 {
		t.Fatalf("expected zero BulkWrite calls for canonical/out-of-root leaves, got %d; batches=%+v", got, client.bulkWriteBatches)
	}
	if got := daemon.state.Counters.SkippedLazyUntrackedPush; got != 3 {
		t.Fatalf("expected SkippedLazyUntrackedPush == 3 (reviews/991.json, replies/55.json, draft.json), got %d", got)
	}
}

// TestLazyDaemonSkipsPrePulledIndexJsonAcrossAdapterRoots is the regression
// for go-verify's fresh-eyes finding on 8d02e074: Cloud's pre-pull of a
// GitHub repo's /issues (and /pulls) root always materializes a
// resource-level `_index.json` alongside the canonical records
// (relayfile-adapters packages/github/src/layout-prompt.ts:8-10,24,
// emit-auxiliary-files.ts:13-21). `_index.json`'s leaf (`_index`) is
// nonnumeric, so without isGithubAdapterReservedAuxiliaryLeaf it would
// match the enclosing root's create pattern and get bulk-written upstream
// as a bogus create — reopening the pre-pull push hazard this whole guard
// exists to close. Covers `_index.json` directly under every adapter create
// root (issues, issue comments, reviews, replies), not just the confirmed
// issues/_index.json case.
func TestLazyDaemonSkipsPrePulledIndexJsonAcrossAdapterRoots(t *testing.T) {
	const remoteRoot = "/github/repos/octocat/hello-world"

	client := &fakeClient{files: map[string]RemoteFile{}}
	localDir := t.TempDir()
	scopedLocal := filepath.Join(localDir, filepath.FromSlash(strings.TrimPrefix(remoteRoot, "/")))

	seed := func(relDirs ...string) {
		dir := filepath.Join(append([]string{scopedLocal}, relDirs...)...)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "_index.json"), []byte(`{"items":[]}`), 0o644); err != nil {
			t.Fatalf("seed %s/_index.json: %v", dir, err)
		}
	}
	seed("issues")
	seed("issues", "42", "comments")
	seed("pulls", "7", "reviews")
	seed("pulls", "7", "review-comments", "991", "replies")

	daemon, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_adapter_index_json",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
		StateFile:   filepath.Join(t.TempDir(), "daemon-state.json"),
		LazyRepos:   boolPtr(true),
		Scopes:      []string{"relayfile:fs:write:/"},
	})
	if err != nil {
		t.Fatalf("NewSyncer daemon: %v", err)
	}
	if err := daemon.Reconcile(context.Background()); err != nil {
		t.Fatalf("daemon.Reconcile: %v", err)
	}

	if got := client.bulkWriteCalls; got != 0 {
		t.Fatalf("expected zero BulkWrite calls for pre-pulled _index.json payloads, got %d; batches=%+v", got, client.bulkWriteBatches)
	}
	if got := daemon.state.Counters.SkippedLazyUntrackedPush; got != 4 {
		t.Fatalf("expected SkippedLazyUntrackedPush == 4 (issues/_index.json, comments/_index.json, reviews/_index.json, replies/_index.json), got %d", got)
	}
}

// TestHandleLocalChangeSkipsUntrackedLazySubtreeFile is the watcher-path
// regression for the choke-point fix (bot findings codex-connector P2 /
// cubic P1): HandleLocalChange -> handleLocalWriteOrCreate ->
// preparePendingBulkWrite never calls scanLocalFiles, so before this fix an
// untracked pre-pulled canonical record delivered via a filesystem-watcher
// event (not a pushLocal scan cycle) would push regardless of
// shouldSkipLazyUntrackedPush.
func TestHandleLocalChangeSkipsUntrackedLazySubtreeFile(t *testing.T) {
	const remoteRoot = "/github/repos/octocat/hello-world/pulls"
	const relativePath = "github/repos/octocat/hello-world/pulls/pr-1.json"

	client := &fakeClient{files: map[string]RemoteFile{}}
	localDir := t.TempDir()
	scopedLocal := filepath.Join(localDir, filepath.FromSlash(strings.TrimPrefix(remoteRoot, "/")))
	if err := os.MkdirAll(scopedLocal, 0o755); err != nil {
		t.Fatalf("mkdir scoped local dir: %v", err)
	}
	// Simulate a canonical record materialized on disk by an out-of-band
	// pre-pull (e.g. cloud's scoped non-lazy pre-pull) that this daemon's
	// own state never tracked, then deliver a watcher event for it directly
	// — bypassing scanLocalFiles/pushLocal entirely.
	if err := os.WriteFile(filepath.Join(scopedLocal, "pr-1.json"), []byte(`{"number":1}`), 0o644); err != nil {
		t.Fatalf("seed pre-pulled file: %v", err)
	}

	daemon, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_watcher_lazy_untracked",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
		StateFile:   filepath.Join(t.TempDir(), "daemon-state.json"),
		LazyRepos:   boolPtr(true),
		Scopes:      []string{"relayfile:fs:write:/"},
	})
	if err != nil {
		t.Fatalf("NewSyncer daemon: %v", err)
	}

	if err := daemon.HandleLocalChange(context.Background(), relativePath, fsnotify.Create); err != nil {
		t.Fatalf("HandleLocalChange: %v", err)
	}

	if got := client.bulkWriteCalls; got != 0 {
		t.Fatalf("expected zero BulkWrite calls from the watcher path for a pre-pulled untracked file, got %d; batches=%+v", got, client.bulkWriteBatches)
	}
	if got := client.writeFileCalls; got != 0 {
		t.Fatalf("expected zero WriteFile calls from the watcher path for a pre-pulled untracked file, got %d", got)
	}
	if _, tracked := daemon.state.Files[normalizeRemotePath("/"+relativePath)]; tracked {
		t.Fatalf("pre-pulled subtree file must remain untracked by the daemon's own state")
	}
	if got := daemon.state.Counters.SkippedLazyUntrackedPush; got != 1 {
		t.Fatalf("expected SkippedLazyUntrackedPush == 1 from the watcher-path choke point, got %d", got)
	}
}

// TestSavePublicStateDoesNotInflateSkippedLazyUntrackedPushCounter pins item
// 3 of the converged review spec (cubic P2): scanLocalFiles runs from
// savePublicState purely to compute status-display state, not to make a
// push decision, so repeated state saves must not inflate the counter.
// Only a real pushLocal skip decision may increment it.
func TestSavePublicStateDoesNotInflateSkippedLazyUntrackedPushCounter(t *testing.T) {
	const remoteRoot = "/github/repos/octocat/hello-world/pulls"

	client := &fakeClient{
		files: map[string]RemoteFile{
			remoteRoot + "/pr-1.json": {Path: remoteRoot + "/pr-1.json", Revision: "rev_pr_1", ContentType: "application/json", Content: `{"number":1}`},
		},
		revisionCounter: 1,
	}
	localRootBase := t.TempDir()
	scopedLocal := filepath.Join(localRootBase, filepath.FromSlash(strings.TrimPrefix(remoteRoot, "/")))
	if err := os.MkdirAll(scopedLocal, 0o755); err != nil {
		t.Fatalf("mkdir scoped local dir: %v", err)
	}
	prePull, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_public_state_counter",
		RemoteRoot:  remoteRoot,
		LocalRoot:   scopedLocal,
		StateFile:   filepath.Join(t.TempDir(), "prepull-state.json"),
		LazyRepos:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("NewSyncer prePull: %v", err)
	}
	if err := prePull.SyncOnce(context.Background()); err != nil {
		t.Fatalf("prePull.SyncOnce: %v", err)
	}

	daemon, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_public_state_counter",
		RemoteRoot:  "/",
		LocalRoot:   localRootBase,
		StateFile:   filepath.Join(t.TempDir(), "daemon-state.json"),
		LazyRepos:   boolPtr(true),
		Scopes:      []string{"relayfile:fs:write:/"},
	})
	if err != nil {
		t.Fatalf("NewSyncer daemon: %v", err)
	}
	if err := daemon.Reconcile(context.Background()); err != nil {
		t.Fatalf("daemon.Reconcile: %v", err)
	}
	afterReconcile := daemon.state.Counters.SkippedLazyUntrackedPush
	if afterReconcile == 0 {
		t.Fatalf("expected the pre-pulled subtree file to be counted as a real pushLocal skip")
	}

	// savePublicState (status display only) is called repeatedly by the
	// daemon's normal cycle (e.g. from saveState). It must not touch the
	// counter, no matter how many times it re-scans the local tree.
	for i := 0; i < 3; i++ {
		if err := daemon.savePublicState(); err != nil {
			t.Fatalf("savePublicState[%d]: %v", i, err)
		}
	}
	if got := daemon.state.Counters.SkippedLazyUntrackedPush; got != afterReconcile {
		t.Fatalf("expected SkippedLazyUntrackedPush to stay at %d after repeated savePublicState calls, got %d", afterReconcile, got)
	}
}

// TestHandleLocalChangePushesOnChmodOnlyEvent pins the regression that
// motivated the state-driven dispatch: editors (Vim, VSCode, JetBrains)
// often end a save sequence with a Chmod event, and the per-path
// debounce in the watcher only retains the *last* op within its 100ms
// window. Pre-fix, an op of `fsnotify.Chmod` alone hit a no-op branch
// and silently failed to queue a writeback for the new content. Now we
// dispatch by file state — the file exists with new content, so we
// hash-check and push the update.
func TestHandleLocalChangePushesOnChmodOnlyEvent(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_chmod_only",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	// Modify the file content as an editor would, then deliver only
	// fsnotify.Chmod (the surviving op after debounce-collapse on macOS).
	localFile := filepath.Join(localDir, "Docs", "A.md")
	if err := os.WriteFile(localFile, []byte("# A — edited"), 0o644); err != nil {
		t.Fatalf("edit local file: %v", err)
	}

	if err := syncer.HandleLocalChange(context.Background(), "Docs/A.md", fsnotify.Chmod); err != nil {
		t.Fatalf("handle chmod-only event failed: %v", err)
	}

	if client.bulkWriteCalls == 0 && client.writeFileCalls == 0 {
		t.Fatalf("expected chmod-only event with new content to push update; bulk=%d write=%d",
			client.bulkWriteCalls, client.writeFileCalls)
	}
	remote := client.files["/notion/Docs/A.md"]
	if remote.Content != "# A — edited" {
		t.Fatalf("expected remote content to reflect local edit, got %q", remote.Content)
	}
}

// TestHandleLocalChangeTreatsAtomicRenameAsUpdate pins the second
// regression: editors that save-via-rename (Vim's default, many IDEs)
// can deliver a Rename event for the target path even though the file
// is still present afterward. Pre-fix, the Remove|Rename branch
// blindly called pushSingleDelete and removed the cloud file. Now we
// stat the path; if it exists, we route as an update.
func TestHandleLocalChangeTreatsAtomicRenameAsUpdate(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_atomic_rename",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	// Simulate atomic save-via-rename: write the new content (as if a
	// .swp file had just been renamed over the target), then deliver
	// only fsnotify.Rename for the target path.
	localFile := filepath.Join(localDir, "Docs", "A.md")
	if err := os.WriteFile(localFile, []byte("# A — atomically saved"), 0o644); err != nil {
		t.Fatalf("write replacement content: %v", err)
	}

	if err := syncer.HandleLocalChange(context.Background(), "Docs/A.md", fsnotify.Rename); err != nil {
		t.Fatalf("handle atomic rename failed: %v", err)
	}

	// Must have pushed the update, not deleted the file.
	if _, exists := client.files["/notion/Docs/A.md"]; !exists {
		t.Fatalf("atomic rename should not have deleted the cloud file")
	}
	remote := client.files["/notion/Docs/A.md"]
	if remote.Content != "# A — atomically saved" {
		t.Fatalf("expected remote content to reflect the atomically-renamed content, got %q",
			remote.Content)
	}
}

// TestHandleLocalChangeDeletesWhenFileGone confirms that an actual
// removal — file no longer present on disk — still routes to a delete
// post-fix. The Remove|Rename branch is gone, but the state-driven
// dispatch must still treat a missing local file as a delete signal.
func TestHandleLocalChangeDeletesWhenFileGone(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_actual_delete",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	localFile := filepath.Join(localDir, "Docs", "A.md")
	if err := os.Remove(localFile); err != nil {
		t.Fatalf("remove local file: %v", err)
	}
	if err := syncer.HandleLocalChange(context.Background(), "Docs/A.md", fsnotify.Remove); err != nil {
		t.Fatalf("handle remove failed: %v", err)
	}
	if _, exists := client.files["/notion/Docs/A.md"]; exists {
		t.Fatalf("expected cloud file to be deleted after local removal")
	}
}

func TestHandleLocalChangeSkipsNestedMountRuntimeState(t *testing.T) {
	client := &fakeClient{
		files:           map[string]RemoteFile{},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_nested_relay_change",
		RemoteRoot:    "/slack",
		LocalRoot:     localDir,
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	runtimeRel := filepath.ToSlash(filepath.Join("channels", "C123", "messages", ".relay", "state.json"))
	runtimeLocal := filepath.Join(localDir, filepath.FromSlash(runtimeRel))
	if err := os.MkdirAll(filepath.Dir(runtimeLocal), 0o755); err != nil {
		t.Fatalf("mkdir nested .relay: %v", err)
	}
	if err := os.WriteFile(runtimeLocal, []byte(`{"status":"writeback-pending"}`), 0o644); err != nil {
		t.Fatalf("write nested .relay state: %v", err)
	}

	if err := syncer.HandleLocalChange(context.Background(), runtimeRel, fsnotify.Write); err != nil {
		t.Fatalf("handle nested runtime change failed: %v", err)
	}

	if client.bulkWriteCalls != 0 || client.writeFileCalls != 0 {
		t.Fatalf("nested mount runtime file must not be uploaded, bulk=%d write=%d", client.bulkWriteCalls, client.writeFileCalls)
	}
	if len(syncer.state.Files) != 0 {
		t.Fatalf("nested mount runtime file must not be tracked, got %#v", syncer.state.Files)
	}
}

func TestReconcileUsesBoundedTreeForFreshScopedInitialPull(t *testing.T) {
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/github/repos/demo/README.md": {
				Path:        "/github/repos/demo/README.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# Demo",
			},
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_2",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
	}
	client := &fakeExportClient{fakeClient: base}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_export",
		RemoteRoot:  "/github",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	if client.exportCalls != 0 {
		t.Fatalf("fresh scoped bootstrap must skip atomic export, got %d calls", client.exportCalls)
	}
	if base.listTreeCalls == 0 {
		t.Fatal("fresh scoped bootstrap did not use bounded tree traversal")
	}
	if client.readFileCalls == 0 {
		t.Fatal("fresh scoped bootstrap did not read its bounded tree results")
	}
	assertLocalFileContent(t, filepath.Join(localDir, "repos", "demo", "README.md"), "# Demo")
	if _, err := os.Stat(filepath.Join(localDir, "notion", "Docs", "A.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected remote root filter to exclude notion file, stat err=%v", err)
	}
}

func TestBootstrapCompleteFullRepullPreservesUntouchedSnapshotFilesAfterAgentEdit(t *testing.T) {
	const (
		workspaceID  = "ws_complete_snapshot_export"
		contentsRoot = "/github/repos/AgentWorkforce/cloud/contents"
		headSHA      = "head123"
		editedRel    = "src/app.ts"
	)
	remotePath := func(rel string) string {
		return contentsRoot + "/" + rel + "@" + headSHA + ".json"
	}
	initial := map[string]string{
		"README.md":     "# Cloud\n",
		"docs/guide.md": "# Guide\n",
		editedRel:       "export const answer = 41;\n",
		"src/config.ts": "export const enabled = true;\n",
	}
	const agentEdit = "export const answer = 42;\n"

	newMountedSnapshot := func(t *testing.T) (*Syncer, *fakeJSONExportClient, string) {
		t.Helper()
		base := &fakeClient{
			files:           make(map[string]RemoteFile, len(initial)),
			revisionCounter: len(initial),
		}
		client := &fakeJSONExportClient{fakeClient: base}
		localDir := t.TempDir()
		syncer, err := NewSyncer(client, SyncerOptions{
			WorkspaceID:   workspaceID,
			RemoteRoot:    contentsRoot,
			LocalRoot:     localDir,
			WebSocket:     boolPtr(false),
			FullPullEvery: -1,
		})
		if err != nil {
			t.Fatalf("NewSyncer: %v", err)
		}
		syncer.githubWorkingTree.HeadSHA = headSHA
		syncer.state.GithubWorkingTreeHeadSHA = headSHA
		syncer.state.BootstrapComplete = true
		syncer.state.LastAppliedRevision = "rev_4"

		rels := make([]string, 0, len(initial))
		for rel := range initial {
			rels = append(rels, rel)
		}
		sort.Strings(rels)
		for index, rel := range rels {
			content := initial[rel]
			path := remotePath(rel)
			revision := fmt.Sprintf("rev_%d", index+1)
			base.files[path] = RemoteFile{
				Path:        path,
				Revision:    revision,
				ContentType: detectContentType(rel),
				Content:     content,
				ContentHash: hashString(content),
			}
			localPath := filepath.Join(localDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", rel, err)
			}
			if err := os.WriteFile(localPath, []byte(content), 0o644); err != nil {
				t.Fatalf("seed %s: %v", rel, err)
			}
			syncer.state.Files[path] = trackedFile{
				Revision:    revision,
				ContentType: detectContentType(rel),
				Hash:        hashString(content),
			}
		}
		if err := syncer.saveState(); err != nil {
			t.Fatalf("persist bootstrap-complete snapshot state: %v", err)
		}

		editedPath := filepath.Join(localDir, filepath.FromSlash(editedRel))
		if err := os.WriteFile(editedPath, []byte(agentEdit), 0o644); err != nil {
			t.Fatalf("write agent edit: %v", err)
		}
		if err := syncer.HandleLocalChange(context.Background(), editedRel, fsnotify.Write); err != nil {
			t.Fatalf("push agent edit: %v", err)
		}
		if got := base.files[remotePath(editedRel)].Content; got != agentEdit {
			t.Fatalf("agent edit was not written through before re-pull: got %q", got)
		}
		return syncer, client, localDir
	}

	t.Run("complete format=json export preserves every untouched file", func(t *testing.T) {
		syncer, client, localDir := newMountedSnapshot(t)

		if err := syncer.pullRemoteFull(context.Background(), nil, bootstrapProgress{}); err != nil {
			t.Fatalf("full re-pull: %v", err)
		}

		if client.exportCalls != 1 || len(client.exportPaths) != 1 || client.exportPaths[0] != contentsRoot {
			t.Fatalf("full re-pull did not use one ExportFiles format=json snapshot for %s: calls=%d paths=%v", contentsRoot, client.exportCalls, client.exportPaths)
		}
		if client.listTreeCalls != 0 {
			t.Fatalf("full re-pull unexpectedly used tree fallback: calls=%d", client.listTreeCalls)
		}
		if got := len(syncer.state.Files); got != len(initial) {
			t.Fatalf("tracked files after complete export = %d, want %d", got, len(initial))
		}
		for rel, content := range initial {
			want := content
			if rel == editedRel {
				want = agentEdit
			}
			localPath := filepath.Join(localDir, filepath.FromSlash(rel))
			assertLocalFileContent(t, localPath, want)
			if _, err := os.Stat(syncer.tombstoneFile(remotePath(rel))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("complete export created a delete tombstone for %s: %v", rel, err)
			}
		}
	})

	t.Run("incomplete format=json export would delete an omitted untouched file", func(t *testing.T) {
		syncer, client, localDir := newMountedSnapshot(t)
		omittedRel := "docs/guide.md"
		omittedRemote := remotePath(omittedRel)
		client.omitPaths = map[string]struct{}{omittedRemote: {}}

		advanceExportRevision := func(revision string) {
			readmeRemote := remotePath("README.md")
			readme := client.files[readmeRemote]
			readme.Revision = revision
			client.files[readmeRemote] = readme
		}
		advanceExportRevision("rev_6")
		if err := syncer.pullRemoteFull(context.Background(), nil, bootstrapProgress{}); err != nil {
			t.Fatalf("first incomplete full re-pull: %v", err)
		}
		omittedLocal := filepath.Join(localDir, filepath.FromSlash(omittedRel))
		if _, err := os.Stat(omittedLocal); err != nil {
			t.Fatalf("first incomplete observation must retain %s pending confirmation: %v", omittedRel, err)
		}
		pending, err := syncer.loadTombstone(omittedRemote)
		if err != nil || pending == nil || pending.Attempts != 1 {
			t.Fatalf("first incomplete export did not record one pending delete observation: tombstone=%+v err=%v", pending, err)
		}

		advanceExportRevision("rev_7")
		if err := syncer.pullRemoteFull(context.Background(), nil, bootstrapProgress{}); err != nil {
			t.Fatalf("second incomplete full re-pull: %v", err)
		}
		if _, tracked := syncer.state.Files[omittedRemote]; tracked {
			t.Fatalf("omitted snapshot file remained tracked after confirmed incomplete exports")
		}
		if _, err := os.Stat(omittedLocal); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("two advancing incomplete exports should demonstrate deletion of omitted %s; stat err=%v", omittedRel, err)
		}
		assertLocalFileContent(t, filepath.Join(localDir, filepath.FromSlash(editedRel)), agentEdit)
	})
}

func TestReconcileSkipsAtomicExportForWorkspaceRoot(t *testing.T) {
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/README.md": {
				Path:        "/README.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# Root",
			},
		},
	}
	client := &fakeExportClient{fakeClient: base}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_root",
		RemoteRoot:  "/",
		LocalRoot:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	if client.exportCalls != 0 {
		t.Fatalf("root bootstrap must skip non-resumable export, got %d calls", client.exportCalls)
	}
	if base.listTreeCalls == 0 || client.readFileCalls == 0 {
		t.Fatalf("root bootstrap did not use resumable tree/read path: tree=%d read=%d", base.listTreeCalls, client.readFileCalls)
	}
}

func TestReconcileSkipsAtomicExportWhenTreeCheckpointExists(t *testing.T) {
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/github/README.md": {
				Path:        "/github/README.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# GitHub",
			},
		},
	}
	client := &fakeExportClient{fakeClient: base}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_resume",
		RemoteRoot:  "/github",
		LocalRoot:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.BootstrapDirectories = []string{"/github"}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	if client.exportCalls != 0 {
		t.Fatalf("resumed bootstrap must not restart atomic export, got %d calls", client.exportCalls)
	}
	if base.listTreeCalls == 0 {
		t.Fatal("resumed bootstrap did not continue bounded tree traversal")
	}
}

func TestReconcileSkipsAtomicExportWhenOnlyTreeCursorCheckpointExists(t *testing.T) {
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/github/README.md": {
				Path:        "/github/README.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# GitHub",
			},
		},
	}
	client := &fakeExportClient{fakeClient: base}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_cursor_resume",
		RemoteRoot:  "/github",
		LocalRoot:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.BootstrapCursor = "/github/README.md"

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	if client.exportCalls != 0 {
		t.Fatalf("cursor-only resume must not restart atomic export, got %d calls", client.exportCalls)
	}
	if base.listTreeCalls == 0 {
		t.Fatal("cursor-only resume did not continue bounded tree traversal")
	}
}

func TestReconcileFallsBackToTreeWhenExportJSONTruncated(t *testing.T) {
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
	}
	client := &fakeExportClient{
		fakeClient: base,
		exportErr:  errors.New("unexpected end of JSON input"),
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_truncated_export",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.BootstrapComplete = true

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile should fall back to tree after truncated export: %v", err)
	}

	if client.exportCalls != 1 {
		t.Fatalf("expected one export snapshot attempt, got %d", client.exportCalls)
	}
	if base.listTreeCalls != 1 {
		t.Fatalf("expected truncated export to fall back to list tree once, got %d calls", base.listTreeCalls)
	}
	if client.readFileCalls != 1 {
		t.Fatalf("expected tree fallback to read one file, got %d calls", client.readFileCalls)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "A.md"), "# A")
}

func TestReconcileFallsBackToTreeWhenExportDurableObjectOverloaded(t *testing.T) {
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
	}
	client := &fakeExportClient{
		fakeClient: base,
		exportErr: &HTTPError{
			StatusCode: 500,
			Code:       "internal_error",
			Message:    "Durable Object is overloaded. Requests queued for too long.",
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_overloaded_export",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.BootstrapComplete = true

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile should fall back to tree after DO overload: %v", err)
	}

	if client.exportCalls != 1 {
		t.Fatalf("expected one export snapshot attempt, got %d", client.exportCalls)
	}
	if base.listTreeCalls != 1 {
		t.Fatalf("expected DO overload to fall back to list tree once, got %d calls", base.listTreeCalls)
	}
	if client.readFileCalls != 1 {
		t.Fatalf("expected tree fallback to read one file, got %d calls", client.readFileCalls)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "A.md"), "# A")
}

func TestExportSnapshotOverloadedClassification(t *testing.T) {
	unsupported := []error{
		&HTTPError{StatusCode: 500, Code: "internal_error", Message: "Durable Object is overloaded. Requests queued for too long."},
		&HTTPError{StatusCode: 503, Message: "Worker overloaded"},
		errors.New("http 500 internal_error: Durable Object is overloaded. Requests queued for too long."),
		&HTTPError{StatusCode: 413, Code: "payload_too_large", Message: "workspace export body is 3524788058 bytes, which exceeds the export body limit of 134217728; use paginated tree/read APIs instead"},
		&HTTPError{StatusCode: 429, Code: "workspace_busy", Message: "workspace durable object is busy; retry after the advertised delay"},
	}
	for _, err := range unsupported {
		if !exportSnapshotUnsupported(err) {
			t.Fatalf("expected error to be classified as unsupported: %v", err)
		}
	}

	supported := []error{
		&HTTPError{StatusCode: 500, Code: "internal_error", Message: "boom"},
		&HTTPError{StatusCode: 502, Message: "bad gateway"},
		&HTTPError{StatusCode: 429, Code: "rate_limited", Message: "rate limit exceeded"},
		&HTTPError{StatusCode: 429, Code: "queue_full", Message: "cloud write queue is full"},
		errors.New("http2: server sent GOAWAY and closed the connection"),
	}
	for _, err := range supported {
		if exportSnapshotUnsupported(err) {
			t.Fatalf("expected transient error to retry export, not fall back: %v", err)
		}
	}
}

func TestReconcileFallsBackToTreeWhenExportPayloadTooLarge(t *testing.T) {
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
	}
	client := &fakeExportClient{
		fakeClient: base,
		exportErr: &HTTPError{
			StatusCode: 413,
			Code:       "payload_too_large",
			Message:    "workspace export body is 3524788058 bytes, which exceeds the export body limit of 134217728; use paginated tree/read APIs instead",
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_oversized_export",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.BootstrapComplete = true

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile should fall back to tree after 413: %v", err)
	}

	if client.exportCalls != 1 {
		t.Fatalf("expected one export snapshot attempt, got %d", client.exportCalls)
	}
	if base.listTreeCalls != 1 {
		t.Fatalf("expected 413 to fall back to list tree once, got %d calls", base.listTreeCalls)
	}
	if client.readFileCalls != 1 {
		t.Fatalf("expected tree fallback to read one file, got %d calls", client.readFileCalls)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "A.md"), "# A")
}

// TestReconcileFallsBackToTreeWhenExportExceedsSubDeadline is the core #1499/
// #1516 convergence regression: a slow atomic export that would otherwise run
// until the no-progress bootstrap watchdog cancels it (with zero files applied
// and no resume cursor -> permanent "non-empty without completed bootstrap"
// loop) must instead hit its OWN short sub-deadline while the bootstrap ctx is
// still alive, and fall through to the resumable, per-page pullRemoteFullTree.
func TestReconcileFallsBackToTreeWhenExportExceedsSubDeadline(t *testing.T) {
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
	}
	client := &fakeExportClient{fakeClient: base, exportBlockUntilCancel: true}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_slow_export",
		RemoteRoot:    "/notion",
		LocalRoot:     localDir,
		ExportTimeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.BootstrapComplete = true

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile should fall back to tree after export sub-deadline: %v", err)
	}

	if client.exportCalls != 1 {
		t.Fatalf("expected one export snapshot attempt, got %d", client.exportCalls)
	}
	if base.listTreeCalls != 1 {
		t.Fatalf("expected slow export to fall back to list tree once, got %d calls", base.listTreeCalls)
	}
	if client.readFileCalls != 1 {
		t.Fatalf("expected tree fallback to read one file, got %d calls", client.readFileCalls)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "A.md"), "# A")
	if !syncer.state.BootstrapComplete {
		t.Fatalf("tree fallback should complete the bootstrap; loop would otherwise persist")
	}
}

// TestReconcileFallsBackToTreeWhenExportExceedsHardBootstrapCap covers the
// companion clamp: when a positive RELAYFILE_BOOTSTRAP_TIMEOUT (hard cap) is
// shorter than the configured export sub-deadline, exportTimeout is clamped
// below the hard cap so the export still yields to the resumable tree pull
// while the parent bootstrap ctx is alive (rather than the hard cap cancelling
// the parent first and propagating instead of falling through).
func TestReconcileFallsBackToTreeWhenExportExceedsHardBootstrapCap(t *testing.T) {
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
	}
	client := &fakeExportClient{fakeClient: base, exportBlockUntilCancel: true}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_slow_export_hard_cap",
		RemoteRoot:       "/notion",
		LocalRoot:        localDir,
		BootstrapTimeout: 200 * time.Millisecond,
		ExportTimeout:    time.Second,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.BootstrapComplete = true

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile should fall back to tree before hard bootstrap cap: %v", err)
	}
	if client.exportCalls != 1 {
		t.Fatalf("expected one export snapshot attempt, got %d", client.exportCalls)
	}
	if base.listTreeCalls != 1 {
		t.Fatalf("expected hard-cap-clamped export to fall back to list tree once, got %d calls", base.listTreeCalls)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "A.md"), "# A")
	if !syncer.state.BootstrapComplete {
		t.Fatalf("tree fallback should complete the bootstrap before the hard cap")
	}
}

// TestReconcileFallsBackToTreeWhenExportWorkspaceBusy covers the HTTP 429
// workspace_busy signal (ProbeV085's prod evidence): after doJSON exhausts its
// Retry-After backoff, the busy DO surfaces a 429 that must fall through to the
// per-file-bounded tree path instead of retrying the contended atomic export.
func TestReconcileFallsBackToTreeWhenExportWorkspaceBusy(t *testing.T) {
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
	}
	client := &fakeExportClient{
		fakeClient: base,
		exportErr: &HTTPError{
			StatusCode: 429,
			Code:       "workspace_busy",
			Message:    "workspace durable object is busy; retry after the advertised delay",
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_busy_export",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.BootstrapComplete = true

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile should fall back to tree after 429 workspace_busy: %v", err)
	}
	if client.exportCalls != 1 {
		t.Fatalf("expected one export snapshot attempt, got %d", client.exportCalls)
	}
	if base.listTreeCalls != 1 {
		t.Fatalf("expected 429 workspace_busy to fall back to list tree once, got %d calls", base.listTreeCalls)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "A.md"), "# A")
}

// TestExportEmptyButPopulatedTreeRecoversViaTreePull covers the empty-200
// export (ProbeV085's "fresh remote export has 0 files but N tracked locally"):
// a successful-but-empty export for a workspace we KNOW has tracked files must
// NOT markBootstrapComplete (locking in the stale/empty mirror); it falls
// through to the tree pull, which re-reads the real content via a different
// cloud code path and recovers.
func TestExportEmptyButPopulatedTreeRecoversViaTreePull(t *testing.T) {
	disableWS := false
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
	}
	client := &fakeExportClient{fakeClient: base, exportReturnsEmpty: true}
	localDir := t.TempDir()
	stateFile := filepath.Join(localDir, ".relayfile-mount-state.json")
	if err := writeMountState(stateFile, mountState{
		BootstrapComplete: true,
		Files: map[string]trackedFile{
			"/notion/Docs/A.md": {Revision: "rev_1", ContentType: "text/markdown", Hash: hashString("# A")},
		},
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_empty200_export",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		StateFile:   stateFile,
		WebSocket:   &disableWS,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile should recover via tree pull after empty-200 export: %v", err)
	}
	if client.exportCalls != 1 {
		t.Fatalf("expected one export snapshot attempt, got %d", client.exportCalls)
	}
	if base.listTreeCalls != 1 {
		t.Fatalf("expected empty-200 export to fall back to list tree once, got %d calls", base.listTreeCalls)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "A.md"), "# A")
	if !syncer.state.BootstrapComplete {
		t.Fatalf("tree recovery should complete bootstrap; empty export must not have short-circuited it")
	}
}

// TestFailedPostBootstrapExportDoesNotAdvanceCursor pins the cursor-safety
// property for the remaining audit-export path.
func TestFailedPostBootstrapExportDoesNotAdvanceCursor(t *testing.T) {
	base := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
	}
	client := &fakeExportClient{
		fakeClient: base,
		exportErr:  &HTTPError{StatusCode: 502, Message: "bad gateway"},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_failed_export",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.BootstrapComplete = true

	if err := syncer.Reconcile(context.Background()); err == nil {
		t.Fatalf("expected a propagated 502 export error, got nil")
	}
	if client.exportCalls != 1 {
		t.Fatalf("expected one export snapshot attempt, got %d", client.exportCalls)
	}
	if base.listTreeCalls != 0 {
		t.Fatalf("transient 5xx should retry export, not fall to tree; got %d list tree calls", base.listTreeCalls)
	}
	if strings.TrimSpace(syncer.state.EventsCursor) != "" {
		t.Fatalf("failed export must not advance the events cursor, got %q", syncer.state.EventsCursor)
	}
	if !syncer.state.BootstrapComplete {
		t.Fatalf("failed post-bootstrap export must not clear bootstrap completion")
	}
}

// TestResolveLatestEventCursorPrefersLatestEventID guards against regressing
// from the one-shot /fs/events?direction=desc&limit=1 lookup back to the
// O(N) page-walk. resolveLatestEventCursor must call LatestEventID first and
// MUST NOT issue any ListEvents calls when LatestEventID succeeds, because
// the page-walk reliably exceeds cursorTimeout on workspaces with large
// event histories (cloud#926).
func TestResolveLatestEventCursorPrefersLatestEventID(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{},
		events: []FilesystemEvent{
			{EventID: "evt_1"}, {EventID: "evt_2"}, {EventID: "evt_3"},
		},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_latest",
		LocalRoot:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	cursor, err := syncer.resolveLatestEventCursor(context.Background())
	if err != nil {
		t.Fatalf("resolveLatestEventCursor failed: %v", err)
	}
	if cursor != "evt_3" {
		t.Fatalf("expected latest cursor evt_3, got %q", cursor)
	}
	if client.latestEventIDCalls != 1 {
		t.Fatalf("expected exactly 1 LatestEventID call, got %d", client.latestEventIDCalls)
	}
	if client.listEventsCalls != 0 {
		t.Fatalf("expected zero ListEvents calls (one-shot path), got %d", client.listEventsCalls)
	}
}

// TestResolveLatestEventCursorFallsBackOnUnsupported covers older self-host
// cloud deployments that don't implement direction=desc. A 400 bad_request
// from LatestEventID must transparently fall through to the legacy
// page-walk, not surface as a cycle failure.
func TestResolveLatestEventCursorFallsBackOnUnsupported(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{},
		events: []FilesystemEvent{
			{EventID: "evt_1"}, {EventID: "evt_2"}, {EventID: "evt_3"},
		},
		latestEventIDUnsupported: true,
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_legacy",
		LocalRoot:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	cursor, err := syncer.resolveLatestEventCursor(context.Background())
	if err != nil {
		t.Fatalf("resolveLatestEventCursor failed: %v", err)
	}
	if cursor != "evt_3" {
		t.Fatalf("expected legacy fallback to return latest evt_3, got %q", cursor)
	}
	if client.latestEventIDCalls != 1 {
		t.Fatalf("expected one LatestEventID attempt before fallback, got %d", client.latestEventIDCalls)
	}
	if client.listEventsCalls == 0 {
		t.Fatalf("expected fallback to use ListEvents page-walk, got 0 calls")
	}
}

func TestSyncOnceCreatesAndDeletesRemoteFiles(t *testing.T) {
	client := &fakeClient{
		files:           map[string]RemoteFile{},
		revisionCounter: 0,
	}
	localDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(localDir, "Docs"), 0o755); err != nil {
		t.Fatalf("mkdir docs failed: %v", err)
	}
	localFile := filepath.Join(localDir, "Docs", "New.md")
	if err := os.WriteFile(localFile, []byte("# New"), 0o644); err != nil {
		t.Fatalf("seed local file failed: %v", err)
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_2",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync create failed: %v", err)
	}
	if _, ok := client.files["/notion/Docs/New.md"]; !ok {
		t.Fatalf("expected remote file to be created")
	}

	if err := os.Remove(localFile); err != nil {
		t.Fatalf("remove local file failed: %v", err)
	}
	if err := syncer.HandleLocalChange(context.Background(), "Docs/New.md", fsnotify.Remove); err != nil {
		t.Fatalf("handle delete failed: %v", err)
	}
	if _, ok := client.files["/notion/Docs/New.md"]; ok {
		t.Fatalf("expected remote file to be deleted")
	}
}

func TestPullRemoteFullTreeSkipsReadFileWhenLocalHashMatchesContentHash(t *testing.T) {
	content := "# A"
	remotePath := "/notion/Docs/A.md"
	client := &fakeClient{
		files: map[string]RemoteFile{
			remotePath: {
				Path:        remotePath,
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     content,
				ContentHash: hashString(content),
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "Docs", "A.md")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local dir failed: %v", err)
	}
	if err := os.WriteFile(localPath, []byte(content), 0o644); err != nil {
		t.Fatalf("seed local file failed: %v", err)
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_skip_hash",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.pullRemoteFullTree(context.Background(), nil, bootstrapProgress{}); err != nil {
		t.Fatalf("pull full tree failed: %v", err)
	}

	if got := client.requestedReadCalls(); got != 0 {
		t.Fatalf("expected matching contentHash to skip ReadFile, got %d read(s)", got)
	}
	tracked := syncer.state.Files[remotePath]
	if tracked.Revision != "rev_1" || tracked.Hash != hashString(content) || tracked.Dirty {
		t.Fatalf("unexpected tracked state after skip: %+v", tracked)
	}
	assertLocalFileContent(t, localPath, content)
}

func TestPullRemoteFullGithubWorkingTreeTarSeedsAndStoresCursor(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	readme := []byte("# Cloud\n")
	app := []byte("export const ok = true;\n")
	readmeRemote := contentsRoot + "/README.md@" + headSHA + ".json"
	appRemote := contentsRoot + "/src/app.ts@" + headSHA + ".json"
	sentinelPath := "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json"
	client := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				sentinelPath: {
					Path:        sentinelPath,
					Revision:    "rev_1",
					ContentType: "application/json",
					Content:     `{"headSha":"` + headSHA + `","defaultBranch":"main","sourceProfile":"complete-v1","filesExpected":2}`,
				},
				readmeRemote: {
					Path:        readmeRemote,
					Revision:    "rev_2",
					ContentType: "application/json",
					Content:     string(readme),
					ContentHash: hashBytes(readme),
				},
				appRemote: {
					Path:        appRemote,
					Revision:    "rev_3",
					ContentType: "application/json",
					Content:     string(app),
					ContentHash: hashBytes(app),
				},
			},
			events: []FilesystemEvent{
				{EventID: "evt_1", Type: "file.created", Path: readmeRemote, Revision: "rev_2", ContentHash: hashBytes(readme)},
				{EventID: "evt_2", Type: "file.updated", Path: sentinelPath, Revision: "rev_1"},
			},
		},
		tarFiles: map[string][]byte{
			"README.md":  readme,
			"src/app.ts": app,
		},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_tar_seed",
		RemoteRoot:    contentsRoot,
		LocalRoot:     localDir,
		StateFile:     filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if client.tarCalls != 1 {
		t.Fatalf("expected github tar export to be used once, got %d", client.tarCalls)
	}
	if client.lastTarSeed.SourceProfile != "complete-v1" {
		t.Fatalf("expected complete source profile on tar export, got %q", client.lastTarSeed.SourceProfile)
	}
	if !client.lastTarSeed.SourceArchive || client.lastTarSeed.Gzip {
		t.Fatalf("expected source archive request with raw (gzip=0) generated tar, got %+v", client.lastTarSeed)
	}
	gotReadme, err := os.ReadFile(filepath.Join(localDir, "README.md"))
	if err != nil {
		t.Fatalf("read seeded README: %v", err)
	}
	if !bytes.Equal(gotReadme, readme) {
		t.Fatalf("unexpected README content: %q", string(gotReadme))
	}
	if _, err := os.Stat(filepath.Join(localDir, "README.md@"+headSHA+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected decoded working-tree path without relayfile suffix, stat err=%v", err)
	}
	if syncer.state.EventsCursor != "evt_2" {
		t.Fatalf("expected events cursor at clone sentinel evt_2, got %q", syncer.state.EventsCursor)
	}
	if syncer.state.GithubWorkingTreeHeadSHA != headSHA {
		t.Fatalf("expected head sha persisted, got %q", syncer.state.GithubWorkingTreeHeadSHA)
	}
	if tracked := syncer.state.Files[readmeRemote]; tracked.Hash != hashBytes(readme) || tracked.Revision != "rev_2" {
		t.Fatalf("unexpected tracked README state: %+v", tracked)
	}
	if got := syncer.localRelativeToRemotePath("src/app.ts"); got != appRemote {
		t.Fatalf("local write path should map back to content object with head sha: got %q want %q", got, appRemote)
	}

	client.files[sentinelPath] = RemoteFile{
		Path:        sentinelPath,
		Revision:    "rev_4",
		ContentType: "application/json",
		Content:     `{"headSha":"` + headSHA + `","defaultBranch":"main","sourceProfile":"complete-v1","filesExpected":3}`,
	}
	client.events = append(client.events, FilesystemEvent{
		EventID: "evt_4", Type: "file.updated", Path: sentinelPath, Revision: "rev_4",
	})
	mismatchDir := t.TempDir()
	mismatchSyncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_tar_seed_count_mismatch",
		RemoteRoot:    contentsRoot,
		LocalRoot:     mismatchDir,
		StateFile:     filepath.Join(mismatchDir, ".relayfile-mount-state.json"),
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer for count mismatch failed: %v", err)
	}
	err = mismatchSyncer.Reconcile(context.Background())
	if err == nil || !strings.Contains(err.Error(), "tree listed 2 entries, clone manifest expected 3") {
		t.Fatalf("expected strict clone manifest count mismatch, got %v", err)
	}
	if client.tarCalls != 1 {
		t.Fatalf("count mismatch must fail before tar export; got %d total tar calls", client.tarCalls)
	}
}

func TestPullRemoteFullGithubTarSeedToleratesAclFilteredCount(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	readme := []byte("# Cloud\n")
	app := []byte("export const ok = true;\n")
	readmeRemote := contentsRoot + "/README.md@" + headSHA + ".json"
	appRemote := contentsRoot + "/src/app.ts@" + headSHA + ".json"
	sentinelPath := "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json"
	markerPath := "/.relayfile.acl"
	// The manifest counted 3 files but the workspace ACL hides one
	// (credentials.ts) from this caller — the same shape production hit when a
	// root `/.relayfile.acl` denied `**/credentials*` reads on the import
	// workspace.
	client := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				sentinelPath: {
					Path:        sentinelPath,
					Revision:    "rev_1",
					ContentType: "application/json",
					Content:     `{"headSha":"` + headSHA + `","defaultBranch":"main","sourceProfile":"complete-v1","filesExpected":3}`,
				},
				markerPath: {
					Path:        markerPath,
					Revision:    "rev_9",
					ContentType: "application/json",
					Content:     "deny:scope:workspace:noop:read:/**/credentials*",
				},
				readmeRemote: {
					Path:        readmeRemote,
					Revision:    "rev_2",
					ContentType: "application/json",
					Content:     string(readme),
					ContentHash: hashBytes(readme),
				},
				appRemote: {
					Path:        appRemote,
					Revision:    "rev_3",
					ContentType: "application/json",
					Content:     string(app),
					ContentHash: hashBytes(app),
				},
			},
			events: []FilesystemEvent{
				{EventID: "evt_1", Type: "file.created", Path: readmeRemote, Revision: "rev_2", ContentHash: hashBytes(readme)},
				{EventID: "evt_2", Type: "file.updated", Path: sentinelPath, Revision: "rev_1"},
			},
		},
		// The merged tar export is ACL-filtered server-side, so it matches the
		// caller-visible tree exactly (2 of 3 manifest files).
		tarFiles: map[string][]byte{
			"README.md":  readme,
			"src/app.ts": app,
		},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_tar_seed_acl_filtered",
		RemoteRoot:    contentsRoot,
		LocalRoot:     localDir,
		StateFile:     filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile failed with ACL-filtered view: %v", err)
	}
	if client.tarCalls != 1 {
		t.Fatalf("expected github tar export to be used once, got %d", client.tarCalls)
	}
	gotReadme, err := os.ReadFile(filepath.Join(localDir, "README.md"))
	if err != nil {
		t.Fatalf("read seeded README: %v", err)
	}
	if !bytes.Equal(gotReadme, readme) {
		t.Fatalf("unexpected README content: %q", string(gotReadme))
	}
	if got := client.readFileCallsByPath[markerPath]; got != 1 {
		t.Fatalf("expected one ancestor ACL marker probe, got %d", got)
	}
}

func TestPullRemoteFullGithubTarSeedRejectsUndercountWithoutAclMarkers(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	readme := []byte("# Cloud\n")
	readmeRemote := contentsRoot + "/README.md@" + headSHA + ".json"
	sentinelPath := "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json"
	// No ACL markers anywhere: the missing file must stay a hard failure so a
	// broken server projection cannot silently materialize a partial tree.
	client := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				sentinelPath: {
					Path:        sentinelPath,
					Revision:    "rev_1",
					ContentType: "application/json",
					Content:     `{"headSha":"` + headSHA + `","defaultBranch":"main","sourceProfile":"complete-v1","filesExpected":2}`,
				},
				readmeRemote: {
					Path:        readmeRemote,
					Revision:    "rev_2",
					ContentType: "application/json",
					Content:     string(readme),
					ContentHash: hashBytes(readme),
				},
			},
			events: []FilesystemEvent{
				{EventID: "evt_1", Type: "file.created", Path: readmeRemote, Revision: "rev_2", ContentHash: hashBytes(readme)},
				{EventID: "evt_2", Type: "file.updated", Path: sentinelPath, Revision: "rev_1"},
			},
		},
		tarFiles: map[string][]byte{"README.md": readme},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_tar_seed_no_acl",
		RemoteRoot:    contentsRoot,
		LocalRoot:     localDir,
		StateFile:     filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	err = syncer.Reconcile(context.Background())
	if err == nil || !strings.Contains(err.Error(), "tree listed 1 entries, clone manifest expected 2") {
		t.Fatalf("expected strict count mismatch without ACL markers, got %v", err)
	}
	if client.tarCalls != 0 {
		t.Fatalf("tar export must not run after the count check fails, got %d calls", client.tarCalls)
	}
}

func TestAclMarkerDeniesReadUnder(t *testing.T) {
	const root = "/github/repos/AgentWorkforce/cloud/contents"
	cases := []struct {
		name    string
		content string
		want    bool
	}{
		{"read deny wildcard", "deny:scope:workspace:noop:read:/**/*.key", true},
		{"read deny covering subtree", "deny:scope:relayfile:fs:read:" + root + "/private/**", true},
		{"read deny unrelated subtree", "deny:scope:relayfile:fs:read:/other/repo/**", false},
		{"write deny only", "deny:scope:workspace:noop:write:/**/*.key", false},
		{"allow rule", "allow:scope:workspace:noop:read:/**/*.key", false},
		{"agent deny", "deny:agent:code-agent", false},
		{"fs shorthand read", "deny:scope:fs:read", true},
		{"json semantics blob", `{"semantics":{"permissions":["deny:scope:workspace:noop:read:/**/*.pem"]}}`, true},
		{"json semantics write-only", `{"semantics":{"permissions":["deny:scope:workspace:noop:write:/**"]}}`, false},
		{"empty", "", false},
		{"multiline mixed", "# comment\nallow:public\ndeny:scope:workspace:noop:read:/**/secret/*\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := aclMarkerDeniesReadUnder(tc.content, root); got != tc.want {
				t.Fatalf("aclMarkerDeniesReadUnder(%q, %q) = %v, want %v", tc.content, root, got, tc.want)
			}
		})
	}
}

func TestPullRemoteFullGithubTarSeedRejectsUndercountWithWriteOnlyMarker(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	readme := []byte("# Cloud\n")
	readmeRemote := contentsRoot + "/README.md@" + headSHA + ".json"
	sentinelPath := "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json"
	markerPath := "/.relayfile.acl"
	// A marker exists but denies only writes — it cannot explain the missing
	// file, so the undercount must still fail closed.
	client := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				sentinelPath: {
					Path:        sentinelPath,
					Revision:    "rev_1",
					ContentType: "application/json",
					Content:     `{"headSha":"` + headSHA + `","defaultBranch":"main","sourceProfile":"complete-v1","filesExpected":2}`,
				},
				markerPath: {
					Path:        markerPath,
					Revision:    "rev_9",
					ContentType: "application/json",
					Content:     "deny:scope:workspace:noop:write:/**",
				},
				readmeRemote: {
					Path:        readmeRemote,
					Revision:    "rev_2",
					ContentType: "application/json",
					Content:     string(readme),
					ContentHash: hashBytes(readme),
				},
			},
			events: []FilesystemEvent{
				{EventID: "evt_1", Type: "file.created", Path: readmeRemote, Revision: "rev_2", ContentHash: hashBytes(readme)},
				{EventID: "evt_2", Type: "file.updated", Path: sentinelPath, Revision: "rev_1"},
			},
		},
		tarFiles: map[string][]byte{"README.md": readme},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_tar_seed_write_marker",
		RemoteRoot:    contentsRoot,
		LocalRoot:     localDir,
		StateFile:     filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	err = syncer.Reconcile(context.Background())
	if err == nil || !strings.Contains(err.Error(), "tree listed 1 entries, clone manifest expected 2") {
		t.Fatalf("expected strict count mismatch for write-only marker, got %v", err)
	}
	if client.tarCalls != 0 {
		t.Fatalf("tar export must not run after the count check fails, got %d calls", client.tarCalls)
	}
}

func TestPullRemoteFullGithubTarSeedToleratesAclFilteredCountWithSemanticsMarker(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	readme := []byte("# Cloud\n")
	readmeRemote := contentsRoot + "/README.md@" + headSHA + ".json"
	sentinelPath := "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json"
	markerPath := "/.relayfile.acl"
	// Production markers keep rules in structured semantics; the body is not
	// guaranteed to contain them.
	client := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				sentinelPath: {
					Path:        sentinelPath,
					Revision:    "rev_1",
					ContentType: "application/json",
					Content:     `{"headSha":"` + headSHA + `","defaultBranch":"main","sourceProfile":"complete-v1","filesExpected":2}`,
				},
				markerPath: {
					Path:        markerPath,
					Revision:    "rev_9",
					ContentType: "application/json",
					Semantics: &RemoteFileSemantics{
						Permissions: []string{"deny:scope:workspace:noop:read:/**/credentials*"},
					},
				},
				readmeRemote: {
					Path:        readmeRemote,
					Revision:    "rev_2",
					ContentType: "application/json",
					Content:     string(readme),
					ContentHash: hashBytes(readme),
				},
			},
			events: []FilesystemEvent{
				{EventID: "evt_1", Type: "file.created", Path: readmeRemote, Revision: "rev_2", ContentHash: hashBytes(readme)},
				{EventID: "evt_2", Type: "file.updated", Path: sentinelPath, Revision: "rev_1"},
			},
		},
		tarFiles: map[string][]byte{"README.md": readme},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_tar_seed_semantics_marker",
		RemoteRoot:    contentsRoot,
		LocalRoot:     localDir,
		StateFile:     filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile failed with semantics-only ACL marker: %v", err)
	}
	if client.tarCalls != 1 {
		t.Fatalf("expected github tar export to be used once, got %d", client.tarCalls)
	}
}

type descendingManifestEventClient struct {
	*fakeClient
	feeds            []EventFeed
	requestedCursors []string
}

func (c *descendingManifestEventClient) ListEventsDescending(_ context.Context, _, _ string, cursor string, _ int) (EventFeed, error) {
	c.requestedCursors = append(c.requestedCursors, cursor)
	if len(c.feeds) == 0 {
		return EventFeed{}, errors.New("descending event feed exhausted")
	}
	feed := c.feeds[0]
	c.feeds = c.feeds[1:]
	return feed, nil
}

func TestResolveGithubCloneManifestCursorSearchesNewestEventsFirst(t *testing.T) {
	sentinelPath := "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json"
	older := "older-page"
	client := &descendingManifestEventClient{
		fakeClient: &fakeClient{},
		feeds: []EventFeed{
			{
				Events: []FilesystemEvent{
					{EventID: "evt_500", Path: "/github/repos/AgentWorkforce/other/.relayfile/clone.json"},
					{EventID: "evt_499", Path: sentinelPath, Revision: "rev_newer"},
				},
				NextCursor: &older,
			},
			{
				Events: []FilesystemEvent{
					{EventID: "evt_498", Path: sentinelPath, Revision: "rev_manifest"},
				},
			},
		},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_manifest_cursor",
		RemoteRoot:  "/github/repos/AgentWorkforce/cloud/contents",
		LocalRoot:   t.TempDir(),
		WebSocket:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}

	cursor, err := syncer.resolveGithubCloneManifestCursor(context.Background(), githubCloneManifest{
		Path:     sentinelPath,
		Revision: "rev_manifest",
	})
	if err != nil {
		t.Fatalf("resolveGithubCloneManifestCursor failed: %v", err)
	}
	if cursor != "evt_498" {
		t.Fatalf("cursor = %q, want evt_498", cursor)
	}
	if len(client.requestedCursors) != 2 || client.requestedCursors[0] != "" || client.requestedCursors[1] != older {
		t.Fatalf("descending cursors = %#v, want tip then %q", client.requestedCursors, older)
	}
	if client.listEventsCalls != 0 {
		t.Fatalf("legacy oldest-first feed was called %d time(s)", client.listEventsCalls)
	}
}

func TestResolveGithubCloneManifestCursorRejectsRepeatedDescendingCursor(t *testing.T) {
	repeated := "repeat"
	client := &descendingManifestEventClient{
		fakeClient: &fakeClient{},
		feeds: []EventFeed{
			{NextCursor: &repeated},
			{NextCursor: &repeated},
		},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_manifest_cursor_cycle",
		RemoteRoot:  "/github/repos/AgentWorkforce/cloud/contents",
		LocalRoot:   t.TempDir(),
		WebSocket:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}

	_, err = syncer.resolveGithubCloneManifestCursor(context.Background(), githubCloneManifest{
		Path:     "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json",
		Revision: "rev_manifest",
	})
	var paginationErr *MalformedPaginationError
	if !errors.As(err, &paginationErr) {
		t.Fatalf("error = %v, want MalformedPaginationError", err)
	}
	if len(client.requestedCursors) != 2 {
		t.Fatalf("descending cursors = %#v, want two bounded requests", client.requestedCursors)
	}
}

func TestResolveGithubCloneManifestCursorWithoutRevisionUsesLatestLegacyMatch(t *testing.T) {
	sentinelPath := "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json"
	client := &descendingManifestEventClient{
		fakeClient: &fakeClient{events: []FilesystemEvent{
			{EventID: "evt_1", Path: sentinelPath, Revision: "rev_1"},
			{EventID: "evt_2", Path: sentinelPath, Revision: "rev_2"},
		}},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_manifest_cursor_no_revision",
		RemoteRoot:  "/github/repos/AgentWorkforce/cloud/contents",
		LocalRoot:   t.TempDir(),
		WebSocket:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}

	cursor, err := syncer.resolveGithubCloneManifestCursor(context.Background(), githubCloneManifest{Path: sentinelPath})
	if err != nil {
		t.Fatalf("resolveGithubCloneManifestCursor failed: %v", err)
	}
	if cursor != "evt_2" {
		t.Fatalf("cursor = %q, want latest legacy match evt_2", cursor)
	}
	if len(client.requestedCursors) != 0 {
		t.Fatalf("descending feed used without an exact manifest revision: %#v", client.requestedCursors)
	}
	if client.listEventsCalls != 1 {
		t.Fatalf("legacy feed calls = %d, want 1", client.listEventsCalls)
	}
}

func TestResolveGithubCloneManifestCursorRejectsRepeatedLegacyCursor(t *testing.T) {
	repeated := "repeat"
	client := &scriptedEventFeedClient{
		fakeClient: &fakeClient{},
		feeds: []EventFeed{
			{NextCursor: &repeated},
			{NextCursor: &repeated},
		},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_manifest_cursor_legacy_cycle",
		RemoteRoot:  "/github/repos/AgentWorkforce/cloud/contents",
		LocalRoot:   t.TempDir(),
		WebSocket:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}

	_, err = syncer.resolveGithubCloneManifestCursor(context.Background(), githubCloneManifest{
		Path: "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json",
	})
	var paginationErr *MalformedPaginationError
	if !errors.As(err, &paginationErr) {
		t.Fatalf("error = %v, want MalformedPaginationError", err)
	}
	if len(client.requestedCursors) != 2 {
		t.Fatalf("legacy cursors = %#v, want two bounded requests", client.requestedCursors)
	}
}

func TestPullRemoteFullGithubWorkingTreeTarSeedFallsBackToTree(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	readme := []byte("# Cloud\n")
	app := []byte("export const ok = true;\n")
	readmeRemote := contentsRoot + "/README.md@" + headSHA + ".json"
	appRemote := contentsRoot + "/src/app.ts@" + headSHA + ".json"
	sentinelPath := "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json"
	client := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				sentinelPath: {
					Path:        sentinelPath,
					Revision:    "rev_1",
					ContentType: "application/json",
					Content:     `{"headSha":"` + headSHA + `","defaultBranch":"main","sourceProfile":"complete-v1","filesExpected":2}`,
				},
				readmeRemote: {
					Path:        readmeRemote,
					Revision:    "rev_2",
					ContentType: "application/json",
					Content:     string(readme),
					ContentHash: hashBytes(readme),
				},
				appRemote: {
					Path:        appRemote,
					Revision:    "rev_3",
					ContentType: "application/json",
					Content:     string(app),
					ContentHash: hashBytes(app),
				},
			},
			events: []FilesystemEvent{
				{EventID: "evt_1", Type: "file.created", Path: readmeRemote, Revision: "rev_2", ContentHash: hashBytes(readme)},
				{EventID: "evt_2", Type: "file.updated", Path: sentinelPath, Revision: "rev_1"},
			},
		},
		tarErr: errors.New("transient github tar seed export failure"),
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_tar_seed_fallback",
		RemoteRoot:    contentsRoot,
		LocalRoot:     localDir,
		StateFile:     filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile should fall back to tree after tar seed failure: %v", err)
	}
	if client.tarCalls != 1 {
		t.Fatalf("expected github tar export to be attempted once, got %d", client.tarCalls)
	}
	if client.listTreeCalls == 0 {
		t.Fatal("expected fallback tree traversal after tar seed failure")
	}
	gotReadme, err := os.ReadFile(filepath.Join(localDir, "README.md"))
	if err != nil {
		t.Fatalf("read README from tree fallback: %v", err)
	}
	if !bytes.Equal(gotReadme, readme) {
		t.Fatalf("unexpected README content from tree fallback: %q", string(gotReadme))
	}
	if got := syncer.state.EventsCursor; got != "evt_2" {
		t.Fatalf("expected events cursor to advance after tree fallback, got %q", got)
	}
	if tracked := syncer.state.Files[appRemote]; tracked.Hash != hashBytes(app) || tracked.Revision != "rev_3" {
		t.Fatalf("unexpected tracked app state after tree fallback: %+v", tracked)
	}
}

func TestGithubWorkingTreeTarSeedDeadlineLeavesBootstrapFallbackBudget(t *testing.T) {
	t.Run("agent37 idle window keeps the 120 second seed deadline", func(t *testing.T) {
		t.Setenv("RELAYFILE_BOOTSTRAP_IDLE_TIMEOUT", "240s")
		t.Setenv("RELAYFILE_BOOTSTRAP_TIMEOUT", "")
		t.Setenv("RELAYFILE_GITHUB_TAR_SEED_TIMEOUT", "")
		syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
			WorkspaceID: "ws_tar_seed_agent37_budget",
			RemoteRoot:  "/github/repos/AgentWorkforce/cloud/contents",
			LocalRoot:   t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewSyncer failed: %v", err)
		}
		if got, want := syncer.githubTarSeedTimeout, 120*time.Second; got != want {
			t.Fatalf("unexpected github tar seed timeout: got %s, want %s", got, want)
		}
	})

	t.Run("shorter outer window clamps the seed below its parent", func(t *testing.T) {
		t.Setenv("RELAYFILE_BOOTSTRAP_IDLE_TIMEOUT", "80s")
		t.Setenv("RELAYFILE_BOOTSTRAP_TIMEOUT", "")
		t.Setenv("RELAYFILE_GITHUB_TAR_SEED_TIMEOUT", "")
		syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
			WorkspaceID:          "ws_tar_seed_clamped_budget",
			RemoteRoot:           "/github/repos/AgentWorkforce/cloud/contents",
			LocalRoot:            t.TempDir(),
			GithubTarSeedTimeout: 2 * time.Minute,
		})
		if err != nil {
			t.Fatalf("NewSyncer failed: %v", err)
		}
		if got, want := syncer.githubTarSeedTimeout, 60*time.Second; got != want {
			t.Fatalf("unexpected clamped github tar seed timeout: got %s, want %s", got, want)
		}
	})
}

func TestPullRemoteFullGithubWorkingTreeTarSeedDeadlineFallsBackToTreeInSameCycle(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	readme := []byte("# Cloud\n")
	readmeRemote := contentsRoot + "/README.md@" + headSHA + ".json"
	sentinelPath := "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json"
	client := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				sentinelPath: {
					Path:        sentinelPath,
					Revision:    "rev_1",
					ContentType: "application/json",
					Content:     `{"headSha":"` + headSHA + `","defaultBranch":"main","sourceProfile":"complete-v1","filesExpected":1}`,
				},
				readmeRemote: {
					Path:        readmeRemote,
					Revision:    "rev_2",
					ContentType: "application/json",
					Content:     string(readme),
					ContentHash: hashBytes(readme),
				},
			},
			events: []FilesystemEvent{
				{EventID: "evt_1", Type: "file.created", Path: readmeRemote, Revision: "rev_2", ContentHash: hashBytes(readme)},
				{EventID: "evt_2", Type: "file.updated", Path: sentinelPath, Revision: "rev_1"},
			},
		},
		tarBlockUntilCancel:    true,
		exportBlockUntilCancel: true,
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:          "ws_tar_seed_deadline_fallback",
		RemoteRoot:           contentsRoot,
		LocalRoot:            localDir,
		StateFile:            filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:            boolPtr(false),
		FullPullEvery:        -1,
		GithubTarSeedTimeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	// A completed mount would normally try the atomic JSON export after a tar
	// seed failure. A tar deadline must skip that second atomic request so the
	// resumable tree receives the remaining parent bootstrap window.
	syncer.state.BootstrapComplete = true

	started := time.Now()
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile should fall back to tree after tar seed deadline: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("tar seed deadline did not yield promptly to tree fallback: %s", elapsed)
	}
	if client.tarCalls != 1 {
		t.Fatalf("expected github tar export once, got %d", client.tarCalls)
	}
	if client.exportCalls != 0 {
		t.Fatalf("atomic export ran after tar seed deadline: %d calls", client.exportCalls)
	}
	if client.listTreeCalls < 2 {
		t.Fatalf("expected verification snapshot plus same-cycle tree fallback, got %d list calls", client.listTreeCalls)
	}
	if client.readFileCalls == 0 {
		t.Fatal("expected same-cycle tree fallback to read the remote file")
	}
	assertLocalFileContent(t, filepath.Join(localDir, "README.md"), string(readme))
	if !syncer.state.BootstrapComplete {
		t.Fatal("same-cycle tree fallback did not complete bootstrap")
	}
}

func TestApplyGithubWorkingTreeTarSeedHonorsCanceledContext(t *testing.T) {
	localDir := t.TempDir()
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_tar_seed_canceled_apply",
		RemoteRoot:  "/github/repos/AgentWorkforce/cloud/contents",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = syncer.applyGithubWorkingTreeTarSeedStrict(
		ctx,
		GithubWorkingTreeTar{Body: io.NopCloser(strings.NewReader(""))},
		map[string]githubTreeFile{
			"README.md": {
				RemotePath: "/github/repos/AgentWorkforce/cloud/contents/README.md@head.json",
				Type:       remoteTypeFile,
			},
		},
		nil,
		bootstrapProgress{},
		true,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("tar seed apply error = %v, want context canceled", err)
	}
	if _, statErr := os.Stat(filepath.Join(localDir, "README.md")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceled tar seed published README.md: %v", statErr)
	}
}

type unsupportedGithubTreeClient struct{ *fakeClient }

func (c *unsupportedGithubTreeClient) ListTree(context.Context, string, string, int, string) (TreeResponse, error) {
	return TreeResponse{Entries: []TreeEntry{{Path: "/github/repos/o/r/contents/device", Type: "fifo"}}}, nil
}

func TestGithubWorkingTreeSnapshotRejectsUnsupportedCompleteEntry(t *testing.T) {
	localDir := t.TempDir()
	client := &unsupportedGithubTreeClient{fakeClient: &fakeClient{}}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_unsupported_tree", RemoteRoot: "/github/repos/o/r/contents",
		LocalRoot: localDir, StateFile: filepath.Join(localDir, ".state.json"), WebSocket: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	_, _, _, err = syncer.githubWorkingTreeSnapshot(context.Background(), bootstrapProgress{}, true)
	if err == nil || !strings.Contains(err.Error(), `unsupported entry type "fifo"`) {
		t.Fatalf("unsupported complete-v1 entry error = %v", err)
	}
}

type repeatedGithubTreeCursorClient struct {
	*fakeClient
	requestedCursors []string
}

func (c *repeatedGithubTreeCursorClient) ListTree(_ context.Context, _, _ string, _ int, cursor string) (TreeResponse, error) {
	c.requestedCursors = append(c.requestedCursors, cursor)
	next := "page-2"
	return TreeResponse{NextCursor: &next}, nil
}

func TestGithubWorkingTreeSnapshotRejectsRepeatedCursor(t *testing.T) {
	localDir := t.TempDir()
	client := &repeatedGithubTreeCursorClient{fakeClient: &fakeClient{}}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_repeated_github_cursor", RemoteRoot: "/github/repos/o/r/contents",
		LocalRoot: localDir, StateFile: filepath.Join(localDir, ".state.json"), WebSocket: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}

	_, _, _, err = syncer.githubWorkingTreeSnapshot(context.Background(), bootstrapProgress{}, true)
	var paginationErr *MalformedPaginationError
	if !errors.As(err, &paginationErr) {
		t.Fatalf("error = %v, want MalformedPaginationError", err)
	}
	if !errors.Is(err, ErrMalformedPagination) {
		t.Fatalf("error = %v, want ErrMalformedPagination", err)
	}
	if paginationErr.Feed != "github working-tree" || paginationErr.Cursor != "page-2" || paginationErr.NextCursor != "page-2" {
		t.Fatalf("unexpected pagination error: %#v", paginationErr)
	}
	if got, want := client.requestedCursors, []string{"", "page-2"}; !slices.Equal(got, want) {
		t.Fatalf("ListTree cursors = %#v, want %#v", got, want)
	}
}

type repeatedGithubSnapshotCursorClient struct {
	*fakeExportClient
	snapshotCursors []string
}

func (c *repeatedGithubSnapshotCursorClient) ListTree(ctx context.Context, workspaceID, path string, depth int, cursor string) (TreeResponse, error) {
	if depth == 200 {
		c.snapshotCursors = append(c.snapshotCursors, cursor)
		next := "page-2"
		return TreeResponse{Path: path, NextCursor: &next}, nil
	}
	return c.fakeClient.ListTree(ctx, workspaceID, path, depth, cursor)
}

func TestReconcileFallsBackToBoundedTreeWhenGithubSnapshotCursorRepeats(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	readme := []byte("# Cloud\n")
	readmeRemote := contentsRoot + "/README.md@" + headSHA + ".json"
	sentinelPath := "/github/repos/AgentWorkforce/cloud/.relayfile/clone.json"
	base := &fakeExportClient{fakeClient: &fakeClient{files: map[string]RemoteFile{
		sentinelPath: {
			Path: sentinelPath, Revision: "rev_1", ContentType: "application/json",
			Content: `{"headSha":"` + headSHA + `","defaultBranch":"main","sourceProfile":"complete-v1","filesExpected":1,"eventsCursor":"evt_1"}`,
		},
		readmeRemote: {
			Path: readmeRemote, Revision: "rev_2", ContentType: "application/json",
			Content: string(readme), ContentHash: hashBytes(readme),
		},
	}}}
	client := &repeatedGithubSnapshotCursorClient{fakeExportClient: base}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_repeated_github_cursor_fallback", RemoteRoot: contentsRoot,
		LocalRoot: localDir, StateFile: filepath.Join(localDir, ".state.json"),
		WebSocket: boolPtr(false), FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile should fall back to bounded tree traversal: %v", err)
	}
	if got, want := client.snapshotCursors, []string{"", "page-2"}; !slices.Equal(got, want) {
		t.Fatalf("snapshot ListTree cursors = %#v, want %#v", got, want)
	}
	if client.tarCalls != 0 {
		t.Fatalf("tar export must not run after its verification snapshot fails, got %d calls", client.tarCalls)
	}
	if base.listTreeCalls == 0 {
		t.Fatal("bounded tree fallback did not run")
	}
	if !syncer.state.BootstrapComplete {
		t.Fatal("bounded tree fallback did not complete bootstrap")
	}
	assertLocalFileContent(t, filepath.Join(localDir, "README.md"), string(readme))
}

func TestValidateSymlinkTargetAcceptsInRootSymlinkChain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires developer mode or elevated privileges on Windows")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("# rules\n"), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	gemini := filepath.Join(root, "GEMINI.md")
	// The verdict must not depend on materialization order: validate the
	// chain both before and after its intermediate link exists locally.
	if err := validateSymlinkTarget(root, gemini, "CLAUDE.md"); err != nil {
		t.Fatalf("chain rejected before the intermediate link exists: %v", err)
	}
	if err := os.Symlink("AGENTS.md", filepath.Join(root, "CLAUDE.md")); err != nil {
		t.Fatalf("create CLAUDE.md link: %v", err)
	}
	if err := validateSymlinkTarget(root, gemini, "CLAUDE.md"); err != nil {
		t.Fatalf("in-root symlink chain rejected: %v", err)
	}
}

func TestValidateSymlinkTargetRejectsChainWhoseNextHopEscapes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires developer mode or elevated privileges on Windows")
	}
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "CLAUDE.md")); err != nil {
		t.Fatalf("create escaping link: %v", err)
	}
	if err := validateSymlinkTarget(root, filepath.Join(root, "GEMINI.md"), "CLAUDE.md"); err == nil {
		t.Fatal("chain whose next hop escapes the mount was accepted")
	}
	if err := os.Remove(filepath.Join(root, "CLAUDE.md")); err != nil {
		t.Fatalf("remove escaping link: %v", err)
	}
	if err := os.Symlink("../"+filepath.Base(outside)+"/secret", filepath.Join(root, "CLAUDE.md")); err != nil {
		t.Fatalf("create relative escaping link: %v", err)
	}
	if err := validateSymlinkTarget(root, filepath.Join(root, "GEMINI.md"), "CLAUDE.md"); err == nil {
		t.Fatal("chain whose relative next hop escapes the mount was accepted")
	}
}

func TestValidateSymlinkTargetRejectsSymlinkCycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires developer mode or elevated privileges on Windows")
	}
	root := t.TempDir()
	if err := os.Symlink("b", filepath.Join(root, "a")); err != nil {
		t.Fatalf("create a: %v", err)
	}
	if err := os.Symlink("a", filepath.Join(root, "b")); err != nil {
		t.Fatalf("create b: %v", err)
	}
	if err := validateSymlinkTarget(root, filepath.Join(root, "c"), "a"); err == nil {
		t.Fatal("symlink cycle accepted")
	}
}

func TestGithubWorkingTreeTarSeedMaterializesInRootSymlinkChain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires developer mode or elevated privileges on Windows")
	}
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/relay/contents"
	headSHA := "head-chain"
	agentsBody := []byte("# rules\n")
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_tar_chain",
		RemoteRoot:  contentsRoot,
		LocalRoot:   localDir,
		StateFile:   filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	syncer.githubWorkingTree.HeadSHA = headSHA

	// Relay's own tree: GEMINI.md -> CLAUDE.md -> AGENTS.md, in git's tar
	// order, so CLAUDE.md is already a local link when GEMINI.md arrives.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Name: "AGENTS.md", Mode: 0o644, Size: int64(len(agentsBody)), Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatalf("write AGENTS.md header: %v", err)
	}
	if _, err := tw.Write(agentsBody); err != nil {
		t.Fatalf("write AGENTS.md body: %v", err)
	}
	for _, link := range []struct{ name, target string }{{"CLAUDE.md", "AGENTS.md"}, {"GEMINI.md", "CLAUDE.md"}} {
		if err := tw.WriteHeader(&tar.Header{
			Name: link.name, Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: link.target,
		}); err != nil {
			t.Fatalf("write %s header: %v", link.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}

	remotePaths, err := syncer.applyGithubWorkingTreeTarSeed(
		GithubWorkingTreeTar{
			Body: io.NopCloser(bytes.NewReader(buf.Bytes())), ContentType: "application/x-tar",
		},
		map[string]githubTreeFile{
			"AGENTS.md": {
				RemotePath: contentsRoot + "/AGENTS.md@" + headSHA + ".json", Revision: "rev_1",
				ContentHash: hashBytes(agentsBody), Type: remoteTypeFile, Mode: 0o644,
			},
			"CLAUDE.md": {
				RemotePath: contentsRoot + "/CLAUDE.md@" + headSHA + ".json", Revision: "rev_2",
				ContentHash: hashBytes([]byte("AGENTS.md")), Type: remoteTypeSymlink, Target: "AGENTS.md", Mode: 0o777,
			},
			"GEMINI.md": {
				RemotePath: contentsRoot + "/GEMINI.md@" + headSHA + ".json", Revision: "rev_3",
				ContentHash: hashBytes([]byte("CLAUDE.md")), Type: remoteTypeSymlink, Target: "CLAUDE.md", Mode: 0o777,
			},
		},
		nil,
		bootstrapProgress{},
	)
	if err != nil {
		t.Fatalf("apply tar seed with in-root symlink chain: %v", err)
	}
	if len(remotePaths) != 3 {
		t.Fatalf("expected 3 materialized paths, got %d", len(remotePaths))
	}
	for name, want := range map[string]string{"CLAUDE.md": "AGENTS.md", "GEMINI.md": "CLAUDE.md"} {
		got, err := os.Readlink(filepath.Join(localDir, name))
		if err != nil || got != want {
			t.Fatalf("%s link = %q, %v; want %q", name, got, err, want)
		}
	}
	data, err := os.ReadFile(filepath.Join(localDir, "GEMINI.md"))
	if err != nil || !bytes.Equal(data, agentsBody) {
		t.Fatalf("reading through the chain = %q, %v; want %q", data, err, agentsBody)
	}
}

func TestGithubWorkingTreeTarSeedPreservesSymlinkAndExecutableMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires developer mode or elevated privileges on Windows")
	}
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head-metadata"
	runBody := []byte("#!/bin/sh\n")
	runRemote := contentsRoot + "/bin/run@" + headSHA + ".json"
	linkRemote := contentsRoot + "/current@" + headSHA + ".json"
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_tar_metadata",
		RemoteRoot:  contentsRoot,
		LocalRoot:   localDir,
		StateFile:   filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	syncer.githubWorkingTree.HeadSHA = headSHA

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Name: "bin/run", Mode: 0o755, Size: int64(len(runBody)), Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatalf("write executable header: %v", err)
	}
	if _, err := tw.Write(runBody); err != nil {
		t.Fatalf("write executable body: %v", err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: "current", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "bin/run",
	}); err != nil {
		t.Fatalf("write symlink header: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}

	remotePaths, err := syncer.applyGithubWorkingTreeTarSeed(
		GithubWorkingTreeTar{
			Body: io.NopCloser(bytes.NewReader(buf.Bytes())), ContentType: "application/x-tar",
		},
		map[string]githubTreeFile{
			"bin/run": {
				RemotePath: runRemote, Revision: "rev_1", ContentHash: hashBytes(runBody),
				Type: remoteTypeFile, Mode: 0o755,
			},
			"current": {
				RemotePath: linkRemote, Revision: "rev_2", ContentHash: hashBytes([]byte("bin/run")),
				Type: remoteTypeSymlink, Target: "bin/run", Mode: 0o777,
			},
		},
		nil,
		bootstrapProgress{},
	)
	if err != nil {
		t.Fatalf("apply tar seed: %v", err)
	}
	if len(remotePaths) != 2 {
		t.Fatalf("expected 2 materialized paths, got %d", len(remotePaths))
	}
	info, err := os.Stat(filepath.Join(localDir, "bin", "run"))
	if err != nil {
		t.Fatalf("stat executable: %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("expected executable mode 0755, got %04o", info.Mode().Perm())
	}
	if target, err := os.Readlink(filepath.Join(localDir, "current")); err != nil || target != "bin/run" {
		t.Fatalf("expected current -> bin/run, target=%q err=%v", target, err)
	}
	if tracked := syncer.state.Files[linkRemote]; tracked.Type != remoteTypeSymlink || tracked.Target != "bin/run" {
		t.Fatalf("unexpected tracked symlink state: %+v", tracked)
	}
}

func TestParseGithubCloneManifestAcceptsSnakeCaseCursor(t *testing.T) {
	manifest, ok := parseGithubCloneManifest([]byte(`{
		"head_sha": "head123",
		"default_branch": "main",
		"events_cursor": "evt_cursor",
		"event_id": "evt_id",
		"source_profile": "complete-v1",
		"files_expected": 42
	}`))
	if !ok {
		t.Fatalf("expected snake_case clone manifest to parse")
	}
	if manifest.HeadSHA != "head123" {
		t.Fatalf("unexpected head sha %q", manifest.HeadSHA)
	}
	if manifest.EventsCursor != "evt_cursor" {
		t.Fatalf("unexpected events cursor %q", manifest.EventsCursor)
	}
	if manifest.EventID != "evt_id" {
		t.Fatalf("unexpected event id %q", manifest.EventID)
	}
	if manifest.SourceProfile != "complete-v1" {
		t.Fatalf("unexpected source profile %q", manifest.SourceProfile)
	}
	if manifest.FilesExpected == nil || *manifest.FilesExpected != 42 {
		t.Fatalf("unexpected files expected %#v", manifest.FilesExpected)
	}
}

func TestGithubWorkingTreeLocalMappingPrefersCurrentHeadSHA(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	oldRemote := contentsRoot + "/src/app.ts@oldsha.json"
	newRemote := contentsRoot + "/src/app.ts@newsha.json"
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID:   "ws_head_change",
		RemoteRoot:    contentsRoot,
		LocalRoot:     localDir,
		StateFile:     filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	syncer.githubWorkingTree.HeadSHA = "newsha"
	syncer.state.Files = map[string]trackedFile{
		oldRemote: {Revision: "rev_999", Hash: "old"},
		newRemote: {Revision: "rev_010", Hash: "new"},
	}

	if got := syncer.localRelativeToRemotePath("src/app.ts"); got != newRemote {
		t.Fatalf("local write path should prefer current head object: got %q want %q", got, newRemote)
	}
}

func TestCompleteGithubTreeStrictTraversalIgnoresStaleHeadRecords(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	readme := []byte("# Cloud\n")
	currentApp := []byte("export const ok = true;\n")
	staleApp := []byte("export const ok = false;\n")
	readmeRemote := contentsRoot + "/README.md@" + headSHA + ".json"
	currentAppRemote := contentsRoot + "/src/app.ts@" + headSHA + ".json"
	staleAppRemote := contentsRoot + "/src/app.ts@oldsha.json"
	client := &fakeClient{files: map[string]RemoteFile{
		readmeRemote: {
			Path:        readmeRemote,
			Revision:    "rev_1",
			Content:     string(readme),
			ContentHash: hashBytes(readme),
		},
		currentAppRemote: {
			Path:        currentAppRemote,
			Revision:    "rev_2",
			Content:     string(currentApp),
			ContentHash: hashBytes(currentApp),
		},
		staleAppRemote: {
			Path:        staleAppRemote,
			Revision:    "rev_999",
			Content:     string(staleApp),
			ContentHash: hashBytes(staleApp),
		},
	}}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_complete_strict_stale_head",
		RemoteRoot:    contentsRoot,
		LocalRoot:     localDir,
		StateFile:     filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	syncer.githubWorkingTree.HeadSHA = headSHA
	expected := 2
	syncer.state.GithubWorkingTreeSourceProfile = "complete-v1"
	syncer.state.GithubWorkingTreeFilesExpected = &expected

	if err := syncer.pullRemoteFullTree(context.Background(), nil, bootstrapProgress{}); err != nil {
		t.Fatalf("strict complete-v1 traversal should ignore stale head records: %v", err)
	}
	if !syncer.state.BootstrapComplete {
		t.Fatal("strict complete-v1 traversal did not complete")
	}
	if _, tracked := syncer.state.Files[staleAppRemote]; tracked {
		t.Fatalf("stale head record was tracked in mount state")
	}
	if got := len(syncer.state.Files); got != expected {
		t.Fatalf("tracked file count=%d, want %d", got, expected)
	}
	gotApp, err := os.ReadFile(filepath.Join(localDir, "src", "app.ts"))
	if err != nil {
		t.Fatalf("read app.ts: %v", err)
	}
	if !bytes.Equal(gotApp, currentApp) {
		t.Fatalf("app.ts content = %q, want current head content %q", string(gotApp), string(currentApp))
	}
}

func TestGithubWorkingTreeTarSeedRejectsDuplicateEntries(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	readme := []byte("# Cloud\n")
	readmeRemote := contentsRoot + "/README.md@" + headSHA + ".json"
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID:   "ws_dup_tar",
		RemoteRoot:    contentsRoot,
		LocalRoot:     localDir,
		StateFile:     filepath.Join(localDir, ".relayfile-mount-state.json"),
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	syncer.githubWorkingTree.HeadSHA = headSHA
	syncer.state.Files = map[string]trackedFile{}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for i := 0; i < 2; i++ {
		if err := tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0o644, Size: int64(len(readme))}); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write(readme); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}

	_, err = syncer.applyGithubWorkingTreeTarSeed(GithubWorkingTreeTar{
		Body:        io.NopCloser(bytes.NewReader(buf.Bytes())),
		ContentType: "application/x-tar",
	}, map[string]githubTreeFile{
		"README.md": {
			RemotePath:  readmeRemote,
			Revision:    "rev_1",
			ContentHash: hashBytes(readme),
		},
	}, nil, bootstrapProgress{})
	if err == nil || !strings.Contains(err.Error(), "duplicate file README.md") {
		t.Fatalf("expected duplicate tar entry error, got %v", err)
	}
}

func TestGithubWorkingTreeSourceArchiveStripsTopLevelDirectory(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	body := []byte("# Cloud\n")
	remotePath := contentsRoot + "/README.md@" + headSHA + ".json"
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_source_archive", RemoteRoot: contentsRoot, LocalRoot: localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader,
		PAXRecords: map[string]string{"comment": headSHA},
	}); err != nil {
		t.Fatalf("write pax global header: %v", err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "cloud-head123/README.md", Mode: 0, Size: int64(len(body))}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatalf("write tar body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}

	remotePaths, err := syncer.applyGithubWorkingTreeTarSeedStrict(context.Background(), GithubWorkingTreeTar{
		Body: io.NopCloser(bytes.NewReader(buf.Bytes())), ContentType: "application/x-tar", StripComponents: 1,
	}, map[string]githubTreeFile{
		"README.md": {RemotePath: remotePath, Revision: "rev_1", ContentHash: hashBytes(body), Type: remoteTypeFile, Mode: 0},
	}, nil, bootstrapProgress{}, true)
	if err != nil {
		t.Fatalf("apply source archive: %v", err)
	}
	if _, ok := remotePaths[remotePath]; !ok {
		t.Fatalf("source archive did not materialize %s", remotePath)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "README.md"), string(body))
	info, err := os.Stat(filepath.Join(localDir, "README.md"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("zero remote mode should publish with default 0644, info=%v err=%v", info, err)
	}
	if _, err := os.Stat(filepath.Join(localDir, "cloud-head123")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("top-level archive directory leaked into mount: %v", err)
	}
}

func TestGithubWorkingTreeTarSeedStagesBeforePublishing(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	firstBody := []byte("first\n")
	secondBody := []byte("corrupt\n")
	firstRemote := contentsRoot + "/first.txt@" + headSHA + ".json"
	secondRemote := contentsRoot + "/second.txt@" + headSHA + ".json"
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_staged_archive", RemoteRoot: contentsRoot, LocalRoot: localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		body []byte
	}{{"cloud-head123/first.txt", firstBody}, {"cloud-head123/second.txt", secondBody}} {
		if err := tw.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.body))}); err != nil {
			t.Fatalf("write %s header: %v", entry.name, err)
		}
		if _, err := tw.Write(entry.body); err != nil {
			t.Fatalf("write %s body: %v", entry.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}

	_, err = syncer.applyGithubWorkingTreeTarSeedStrict(context.Background(), GithubWorkingTreeTar{
		Body: io.NopCloser(bytes.NewReader(buf.Bytes())), ContentType: "application/x-tar", StripComponents: 1,
	}, map[string]githubTreeFile{
		"first.txt":  {RemotePath: firstRemote, Revision: "rev_1", ContentHash: hashBytes(firstBody), Type: remoteTypeFile, Mode: 0o644},
		"second.txt": {RemotePath: secondRemote, Revision: "rev_2", ContentHash: hashBytes([]byte("expected\n")), Type: remoteTypeFile, Mode: 0o644},
	}, nil, bootstrapProgress{}, true)
	if err == nil || !strings.Contains(err.Error(), "contentHash mismatch for second.txt") {
		t.Fatalf("expected late hash mismatch, got %v", err)
	}
	for _, name := range []string{"first.txt", "second.txt"} {
		if _, statErr := os.Stat(filepath.Join(localDir, name)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s became visible before archive verification completed: %v", name, statErr)
		}
	}
	if len(syncer.state.Files) != 0 {
		t.Fatalf("mount state changed before archive verification completed: %#v", syncer.state.Files)
	}
	stages, err := filepath.Glob(filepath.Join(filepath.Dir(localDir), ".relayfile-github-tar-stage-*"))
	if err != nil {
		t.Fatalf("glob staging directories: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("failed archive left staging directories: %v", stages)
	}
}

func TestGithubWorkingTreeTarSeedReclaimsAbandonedPerMountStage(t *testing.T) {
	localDir := t.TempDir()
	stagingRoot := filepath.Join(
		filepath.Dir(localDir),
		".relayfile-github-tar-stage-"+hashString(filepath.Clean(localDir))[:16],
	)
	if err := os.Mkdir(stagingRoot, 0o700); err != nil {
		t.Fatalf("create abandoned stage: %v", err)
	}
	marker := filepath.Join(stagingRoot, "abandoned.txt")
	if err := os.WriteFile(marker, []byte("old partial tree"), 0o600); err != nil {
		t.Fatalf("write abandoned stage marker: %v", err)
	}
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	body := []byte("fresh\n")
	remotePath := contentsRoot + "/fresh.txt@head123.json"
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_reclaim_stage", RemoteRoot: contentsRoot, LocalRoot: localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "fresh.txt", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatalf("write tar body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	_, err = syncer.applyGithubWorkingTreeTarSeedStrict(context.Background(), GithubWorkingTreeTar{
		Body: io.NopCloser(bytes.NewReader(buf.Bytes())), ContentType: "application/x-tar",
	}, map[string]githubTreeFile{
		"fresh.txt": {RemotePath: remotePath, Revision: "rev_1", ContentHash: hashBytes(body), Type: remoteTypeFile, Mode: 0o644},
	}, nil, bootstrapProgress{}, true)
	if err != nil {
		t.Fatalf("apply archive after abandoned stage: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned staging marker survived restart cleanup: %v", err)
	}
	if _, err := os.Stat(stagingRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging root survived successful publish: %v", err)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "fresh.txt"), string(body))
}

func TestGithubWorkingTreeTarSeedPreservesEditThatBecomesDirtyAfterStaging(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	staleBody := []byte("stale remote\n")
	localBody := []byte("unsent local edit\n")
	secondBody := []byte("second remote\n")
	firstRemote := contentsRoot + "/first.txt@" + headSHA + ".json"
	secondRemote := contentsRoot + "/second.txt@" + headSHA + ".json"
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_dirty_during_stage", RemoteRoot: contentsRoot, LocalRoot: localDir,
		SyncMode: "pull-only",
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	firstPath := filepath.Join(localDir, "first.txt")
	syncer.state.Files[firstRemote] = trackedFile{
		Revision: "rev_old", Hash: hashBytes(staleBody), Type: remoteTypeFile, Mode: 0o644,
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		body []byte
	}{{"first.txt", staleBody}, {"second.txt", secondBody}} {
		if err := tw.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.body))}); err != nil {
			t.Fatalf("write %s header: %v", entry.name, err)
		}
		if _, err := tw.Write(entry.body); err != nil {
			t.Fatalf("write %s body: %v", entry.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	secondEntryBlocked := make(chan struct{})
	releaseSecondEntry := make(chan struct{})
	body := &blockingOffsetReader{
		reader: bytes.NewReader(buf.Bytes()), remaining: 1024,
		blocked: secondEntryBlocked, release: releaseSecondEntry,
	}
	tree := map[string]githubTreeFile{
		"first.txt":  {RemotePath: firstRemote, Revision: "rev_1", ContentHash: hashBytes(staleBody), Type: remoteTypeFile, Mode: 0o644},
		"second.txt": {RemotePath: secondRemote, Revision: "rev_2", ContentHash: hashBytes(secondBody), Type: remoteTypeFile, Mode: 0o644},
	}
	applyDone := make(chan error, 1)
	go func() {
		syncer.mu.Lock()
		syncer.fullPullActive = true
		_, applyErr := syncer.applyGithubWorkingTreeTarSeedStrict(context.Background(), GithubWorkingTreeTar{
			Body: io.NopCloser(body), ContentType: "application/x-tar",
		}, tree, nil, bootstrapProgress{}, true)
		syncer.fullPullActive = false
		syncer.mu.Unlock()
		applyDone <- applyErr
	}()
	select {
	case <-secondEntryBlocked:
	case <-time.After(time.Second):
		t.Fatal("archive did not block after staging first entry")
	}
	if err := os.WriteFile(firstPath, localBody, 0o644); err != nil {
		t.Fatalf("write concurrent local edit: %v", err)
	}
	syncer.mu.Lock()
	tracked := syncer.state.Files[firstRemote]
	tracked.Hash = hashBytes(localBody)
	tracked.Dirty = true
	syncer.state.Files[firstRemote] = tracked
	syncer.mu.Unlock()
	close(releaseSecondEntry)
	if err := <-applyDone; err != nil {
		t.Fatalf("apply staged tar: %v", err)
	}

	assertLocalFileContent(t, firstPath, string(localBody))
	if tracked := syncer.state.Files[firstRemote]; !tracked.Dirty || tracked.Hash != hashBytes(localBody) || !tracked.ReadOnly {
		t.Fatalf("pending local edit state was overwritten: %+v", tracked)
	}
	if info, err := os.Stat(firstPath); err != nil || info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("dirty skipped path did not receive pull-only permissions: mode=%v err=%v", info, err)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "second.txt"), string(secondBody))
}

func TestGithubWorkingTreeTarSeedPreservesEditBeforeWatcherMarksDirty(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	staleBody := []byte("stale remote\n")
	updatedBody := bytes.Repeat([]byte("updated remote body\n"), 256)
	localBody := []byte("edit still inside watcher debounce\n")
	secondBody := []byte("second remote\n")
	firstRemote := contentsRoot + "/first.txt@" + headSHA + ".json"
	secondRemote := contentsRoot + "/second.txt@" + headSHA + ".json"
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_edit_before_dirty", RemoteRoot: contentsRoot, LocalRoot: localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	firstPath := filepath.Join(localDir, "first.txt")
	if err := os.WriteFile(firstPath, staleBody, 0o644); err != nil {
		t.Fatalf("write initial local file: %v", err)
	}
	syncer.state.Files[firstRemote] = trackedFile{
		Revision: "rev_old", Hash: hashBytes(staleBody), Type: remoteTypeFile, Mode: 0o644,
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		body []byte
	}{{"first.txt", updatedBody}, {"second.txt", secondBody}} {
		if err := tw.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.body))}); err != nil {
			t.Fatalf("write %s header: %v", entry.name, err)
		}
		if _, err := tw.Write(entry.body); err != nil {
			t.Fatalf("write %s body: %v", entry.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	secondEntryBlocked := make(chan struct{})
	releaseSecondEntry := make(chan struct{})
	body := &blockingOffsetReader{
		reader: bytes.NewReader(buf.Bytes()), remaining: 1024,
		blocked: secondEntryBlocked, release: releaseSecondEntry,
	}
	tree := map[string]githubTreeFile{
		"first.txt":  {RemotePath: firstRemote, Revision: "rev_1", ContentHash: hashBytes(updatedBody), Type: remoteTypeFile, Mode: 0o644},
		"second.txt": {RemotePath: secondRemote, Revision: "rev_2", ContentHash: hashBytes(secondBody), Type: remoteTypeFile, Mode: 0o644},
	}
	applyDone := make(chan error, 1)
	go func() {
		syncer.mu.Lock()
		syncer.fullPullActive = true
		_, applyErr := syncer.applyGithubWorkingTreeTarSeedStrict(context.Background(), GithubWorkingTreeTar{
			Body: io.NopCloser(body), ContentType: "application/x-tar",
		}, tree, nil, bootstrapProgress{}, true)
		syncer.fullPullActive = false
		syncer.mu.Unlock()
		applyDone <- applyErr
	}()
	select {
	case <-secondEntryBlocked:
	case <-time.After(time.Second):
		t.Fatal("archive did not block after staging first entry")
	}
	if err := os.WriteFile(firstPath, localBody, 0o644); err != nil {
		t.Fatalf("write concurrent local edit: %v", err)
	}
	// Deliberately do not update syncer.state: this is the watcher debounce
	// window where the disk has changed but the tracked entry is still clean.
	close(releaseSecondEntry)
	if err := <-applyDone; err != nil {
		t.Fatalf("apply staged tar: %v", err)
	}

	assertLocalFileContent(t, firstPath, string(localBody))
	assertLocalFileContent(t, filepath.Join(localDir, "second.txt"), string(secondBody))
}

func TestGithubWorkingTreeTarSeedSkipsUnreadableChangedPathAndPublishesOthers(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head123"
	staleBody := []byte("stale local\n")
	updatedBody := []byte("updated remote\n")
	secondBody := []byte("second remote\n")
	firstPath := filepath.Join(localDir, "first.txt")
	if err := os.WriteFile(firstPath, staleBody, 0o644); err != nil {
		t.Fatalf("write initial local file: %v", err)
	}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_unreadable_publish_fence", RemoteRoot: contentsRoot, LocalRoot: localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	firstReads := 0
	syncer.readLocalSnapshotFn = func(localPath string, includeContent bool) (localSnapshot, error) {
		if localPath == firstPath {
			firstReads++
			if firstReads > 1 {
				return localSnapshot{}, errors.New("transient editor replacement")
			}
		}
		return readLocalSnapshotLimitedUnderRoot(localDir, localPath, includeContent, maxWritebackBytes())
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		body []byte
	}{{"first.txt", updatedBody}, {"second.txt", secondBody}} {
		if err := tw.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.body))}); err != nil {
			t.Fatalf("write %s header: %v", entry.name, err)
		}
		if _, err := tw.Write(entry.body); err != nil {
			t.Fatalf("write %s body: %v", entry.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	_, err = syncer.applyGithubWorkingTreeTarSeedStrict(context.Background(), GithubWorkingTreeTar{
		Body: io.NopCloser(bytes.NewReader(buf.Bytes())), ContentType: "application/x-tar",
	}, map[string]githubTreeFile{
		"first.txt": {
			RemotePath: contentsRoot + "/first.txt@" + headSHA + ".json", Revision: "rev_1",
			ContentHash: hashBytes(updatedBody), Type: remoteTypeFile, Mode: 0o644,
		},
		"second.txt": {
			RemotePath: contentsRoot + "/second.txt@" + headSHA + ".json", Revision: "rev_2",
			ContentHash: hashBytes(secondBody), Type: remoteTypeFile, Mode: 0o644,
		},
	}, nil, bootstrapProgress{}, true)
	if err != nil {
		t.Fatalf("unreadable changed path aborted archive publish: %v", err)
	}
	assertLocalFileContent(t, firstPath, string(staleBody))
	assertLocalFileContent(t, filepath.Join(localDir, "second.txt"), string(secondBody))
	firstRemote := contentsRoot + "/first.txt@" + headSHA + ".json"
	retry, ok := syncer.state.SkippedMaterializations[firstRemote]
	if !ok || retry.AttemptCount != 1 || retry.Operation != "github source archive final snapshot" {
		t.Fatalf("unreadable path retry record = %+v, exists=%v", retry, ok)
	}
}

func TestGithubWorkingTreeTarSeedPreScanYieldsAndTouchesProgress(t *testing.T) {
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	body := []byte("remote body\n")
	localPath := filepath.Join(localDir, "file.txt")
	if err := os.WriteFile(localPath, []byte("local body\n"), 0o644); err != nil {
		t.Fatalf("write initial local file: %v", err)
	}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_prescan_yield", RemoteRoot: contentsRoot, LocalRoot: localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}
	lockYielded := make(chan struct{})
	waiterDone := make(chan struct{})
	released := make(chan struct{})
	var yieldOnce sync.Once
	// Set before the apply goroutine starts, so this Syncer copies the hook
	// under mu before it unlocks. Other Syncers never see it.
	syncer.yieldFullPullForTest = func() {
		yieldOnce.Do(func() {
			close(released)
			<-waiterDone
		})
	}

	var tarBytes bytes.Buffer
	tw := tar.NewWriter(&tarBytes)
	if err := tw.WriteHeader(&tar.Header{Name: "file.txt", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatalf("write tar body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	bodyStarted := make(chan struct{})
	releaseBody := make(chan struct{})
	reader := &blockingOffsetReader{
		reader: bytes.NewReader(tarBytes.Bytes()), remaining: 0,
		blocked: bodyStarted, release: releaseBody,
	}
	lastProgress := &atomic.Int64{}
	lastProgress.Store(1)
	lockHeld := make(chan struct{})
	startApply := make(chan struct{})
	applyDone := make(chan error, 1)
	go func() {
		syncer.mu.Lock()
		syncer.fullPullActive = true
		close(lockHeld)
		<-startApply
		_, applyErr := syncer.applyGithubWorkingTreeTarSeedStrict(context.Background(), GithubWorkingTreeTar{
			Body: io.NopCloser(reader), ContentType: "application/x-tar",
		}, map[string]githubTreeFile{
			"file.txt": {
				RemotePath: contentsRoot + "/file.txt@head123.json", Revision: "rev_1",
				ContentHash: hashBytes(body), Type: remoteTypeFile, Mode: 0o644,
			},
		}, nil, bootstrapProgress{last: lastProgress}, true)
		syncer.fullPullActive = false
		syncer.mu.Unlock()
		applyDone <- applyErr
	}()
	<-lockHeld
	go func() {
		<-released
		syncer.mu.Lock()
		close(lockYielded)
		syncer.mu.Unlock()
		close(waiterDone)
	}()
	close(startApply)
	select {
	case <-bodyStarted:
	case <-time.After(time.Second):
		close(releaseBody)
		t.Fatal("archive body read did not start")
	}
	yieldedBeforeBody := false
	select {
	case <-lockYielded:
		yieldedBeforeBody = true
	default:
	}
	touchedBeforeBody := lastProgress.Load() > 1
	close(releaseBody)
	if err := <-applyDone; err != nil {
		t.Fatalf("apply staged tar: %v", err)
	}
	if !yieldedBeforeBody {
		t.Fatal("pre-scan did not yield the full-pull state lock before reading the archive")
	}
	if !touchedBeforeBody {
		t.Fatal("pre-scan did not touch bootstrap progress before reading the archive")
	}
}

func TestGithubWorkingTreeSourceArchiveMaterializesRealisticTree(t *testing.T) {
	const fileCount = 5_884
	localDir := t.TempDir()
	contentsRoot := "/github/repos/AgentWorkforce/cloud/contents"
	headSHA := "head-realistic"
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_realistic_archive", RemoteRoot: contentsRoot, LocalRoot: localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer failed: %v", err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tree := make(map[string]githubTreeFile, fileCount)
	for index := 0; index < fileCount; index++ {
		rel := fmt.Sprintf("src/file-%04d.txt", index)
		body := []byte(fmt.Sprintf("content-%04d\n", index))
		if err := tw.WriteHeader(&tar.Header{
			Name: "cloud-head-realistic/" + rel, Mode: 0o644, Size: int64(len(body)),
		}); err != nil {
			t.Fatalf("write tar header %d: %v", index, err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("write tar body %d: %v", index, err)
		}
		tree[rel] = githubTreeFile{
			RemotePath: contentsRoot + "/" + rel + "@" + headSHA + ".json",
			Revision:   fmt.Sprintf("rev_%d", index+1), ContentHash: hashBytes(body),
			Type: remoteTypeFile, Mode: 0o644,
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}

	remotePaths, err := syncer.applyGithubWorkingTreeTarSeedStrict(context.Background(), GithubWorkingTreeTar{
		Body: io.NopCloser(bytes.NewReader(buf.Bytes())), ContentType: "application/gzip", StripComponents: 1,
	}, tree, nil, bootstrapProgress{}, true)
	if err != nil {
		t.Fatalf("apply realistic source archive: %v", err)
	}
	if len(remotePaths) != fileCount || len(syncer.state.Files) != fileCount {
		t.Fatalf("materialized=%d tracked=%d, want %d", len(remotePaths), len(syncer.state.Files), fileCount)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "src", "file-0000.txt"), "content-0000\n")
	assertLocalFileContent(t, filepath.Join(localDir, "src", "file-5883.txt"), "content-5883\n")
}

func TestReconcileBootstrapSkipsMatchingKeptMirrorBeforePushLocal(t *testing.T) {
	content := "# A"
	remotePath := "/notion/Docs/A.md"
	client := &fakeClient{
		files: map[string]RemoteFile{
			remotePath: {
				Path:        remotePath,
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     content,
				ContentHash: hashString(content),
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "Docs", "A.md")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local dir failed: %v", err)
	}
	if err := os.WriteFile(localPath, []byte(content), 0o644); err != nil {
		t.Fatalf("seed kept mirror failed: %v", err)
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_kept_mirror",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	if got := client.requestedReadCalls(); got != 0 {
		t.Fatalf("expected matching kept mirror to skip ReadFile, got %d read(s)", got)
	}
	if client.bulkWriteCalls != 0 {
		t.Fatalf("expected bootstrap to track kept mirror before pushLocal, got %d bulk write(s)", client.bulkWriteCalls)
	}
	tracked := syncer.state.Files[remotePath]
	if tracked.Revision != "rev_1" || tracked.Hash != hashString(content) || tracked.Dirty {
		t.Fatalf("unexpected tracked state after reconcile: %+v", tracked)
	}
	assertLocalFileContent(t, localPath, content)
}

func TestSyncOnceWritesPublicStateFile(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	interval := 30 * time.Second
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_public_state",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		Mode:        "poll",
		Interval:    interval,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync failed: %v", err)
	}

	state := readPublicState(t, localDir)
	if state.WorkspaceID != "ws_mount_public_state" {
		t.Fatalf("expected workspace id in public state, got %+v", state)
	}
	if state.Status != "ready" {
		t.Fatalf("expected ready status, got %+v", state)
	}
	if state.Mode != "poll" || state.IntervalMs != interval.Milliseconds() {
		t.Fatalf("expected mode/interval in public state, got %+v", state)
	}
	if state.PendingWriteback != 0 || state.PendingConflicts != 0 || state.DeniedPaths != 0 {
		t.Fatalf("expected clean public state, got %+v", state)
	}
	if fileState := state.Files["/notion/Docs/A.md"]; fileState.Status != "ready" {
		t.Fatalf("expected mirrored file state ready, got %+v", fileState)
	}
}

func TestBinaryFileRoundTripsThroughMirror(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/external/blob.bin": {
				Path:        "/external/blob.bin",
				Revision:    "rev_1",
				ContentType: "application/octet-stream",
				Content:     base64.StdEncoding.EncodeToString([]byte{0x00, 0x7f, 0xff, 0x10}),
				Encoding:    "base64",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_binary_roundtrip",
		RemoteRoot:  "/external",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial binary sync failed: %v", err)
	}

	localPath := filepath.Join(localDir, "blob.bin")
	assertLocalFileBytes(t, localPath, []byte{0x00, 0x7f, 0xff, 0x10})

	updated := []byte{0x01, 0x02, 0x03, 0x04}
	if err := os.WriteFile(localPath, updated, 0o644); err != nil {
		t.Fatalf("write binary local edit failed: %v", err)
	}
	if err := syncer.HandleLocalChange(context.Background(), "blob.bin", fsnotify.Write); err != nil {
		t.Fatalf("binary local change failed: %v", err)
	}

	remote := client.files["/external/blob.bin"]
	if remote.Encoding != "base64" {
		t.Fatalf("expected remote encoding=base64, got %+v", remote)
	}
	decoded, err := base64.StdEncoding.DecodeString(remote.Content)
	if err != nil {
		t.Fatalf("decode remote base64 failed: %v", err)
	}
	if !bytes.Equal(decoded, updated) {
		t.Fatalf("expected remote bytes %v, got %v", updated, decoded)
	}
	state := readPublicState(t, localDir)
	if state.Files["/external/blob.bin"].Encoding != "base64" {
		t.Fatalf("expected public state to track base64 encoding, got %+v", state.Files["/external/blob.bin"])
	}
}

func TestLargeWriteFailureLeavesPendingWritebackVisible(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{},
		bulkWriteResponseFunc: func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
			return BulkWriteResponse{}, &HTTPError{
				StatusCode: http.StatusRequestEntityTooLarge,
				Code:       "payload_too_large",
				Message:    "payload too large",
			}
		},
	}
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "Large.md"), []byte(strings.Repeat("A", 1024)), 0o644); err != nil {
		t.Fatalf("seed large local file failed: %v", err)
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_large_write_failure",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		Mode:        "poll",
		Interval:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected large write sync to fail")
	}

	assertLocalFileContent(t, filepath.Join(localDir, "Large.md"), strings.Repeat("A", 1024))
	state := readPublicState(t, localDir)
	if state.Status != "writeback-pending" {
		t.Fatalf("expected writeback-pending state, got %+v", state)
	}
	if state.PendingWriteback != 1 {
		t.Fatalf("expected one pending writeback, got %+v", state)
	}
	if state.LastError == nil || state.LastError.StatusCode != http.StatusRequestEntityTooLarge || state.LastError.Code != "payload_too_large" {
		t.Fatalf("expected 413 surfaced in public state, got %+v", state.LastError)
	}
}

func TestBulkWrite_SingleCallForNFiles(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{},
	}
	localDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(localDir, "Docs"), 0o755); err != nil {
		t.Fatalf("mkdir docs failed: %v", err)
	}
	expectedPaths := make([]string, 0, 5)
	for idx := 0; idx < 5; idx++ {
		name := fmt.Sprintf("File%d.md", idx+1)
		path := filepath.Join(localDir, "Docs", name)
		if err := os.WriteFile(path, []byte(fmt.Sprintf("# %d", idx+1)), 0o644); err != nil {
			t.Fatalf("seed local file %s failed: %v", name, err)
		}
		expectedPaths = append(expectedPaths, "/notion/Docs/"+name)
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_bulk_single_call",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync once failed: %v", err)
	}

	if client.bulkWriteCalls != 1 {
		t.Fatalf("expected one bulk write call, got %d", client.bulkWriteCalls)
	}
	if client.writeFileCalls != 0 {
		t.Fatalf("expected zero per-file write calls, got %d", client.writeFileCalls)
	}
	if got := len(client.bulkWriteBatches); got != 1 {
		t.Fatalf("expected one recorded bulk batch, got %d", got)
	}
	if got := len(client.bulkWriteBatches[0]); got != 5 {
		t.Fatalf("expected five files in bulk batch, got %d", got)
	}
	gotPaths := make([]string, 0, len(client.bulkWriteBatches[0]))
	for _, file := range client.bulkWriteBatches[0] {
		gotPaths = append(gotPaths, normalizeRemotePath(file.Path))
	}
	sort.Strings(gotPaths)
	if strings.Join(gotPaths, ",") != strings.Join(expectedPaths, ",") {
		t.Fatalf("expected bulk paths %v, got %v", expectedPaths, gotPaths)
	}
}

func TestBulkWrite_ContentIdentityGoldenVector(t *testing.T) {
	const (
		workspaceID = "ws_test"
		remotePath  = "/slack/channels/C123/messages/messages 5ab77d67.json"
		content     = "{\"channel\":\"C123\",\"text\":\"hello writeback idempotency\"}\n"
		contentHash = "751f9591557700f69b5ceefcdec7ead8563a10f0a712c501a5028699be021511"
		key         = "ws_test:/slack/channels/C123/messages/messages 5ab77d67.json:751f9591557700f69b5ceefcdec7ead8563a10f0a712c501a5028699be021511"
	)

	snapshot := newLocalSnapshot(remotePath, []byte(content))
	if snapshot.Hash != contentHash {
		t.Fatalf("golden vector hash = %q, want %q", snapshot.Hash, contentHash)
	}
	identity := newMountWritebackCreateDraftContentIdentity(workspaceID, remotePath, snapshot.Hash)
	if identity.Kind != mountWritebackCreateDraftContentIdentityKind {
		t.Fatalf("content identity kind = %q, want %q", identity.Kind, mountWritebackCreateDraftContentIdentityKind)
	}
	if identity.Key != key {
		t.Fatalf("content identity key = %q, want %q", identity.Key, key)
	}
	if identity.TTLSeconds != mountWritebackCreateDraftContentIdentityTTLSeconds {
		t.Fatalf("content identity ttl = %d, want %d", identity.TTLSeconds, mountWritebackCreateDraftContentIdentityTTLSeconds)
	}
	if identity.TTLSeconds != 2592000 {
		t.Fatalf("golden vector ttl = %d, want 2592000", identity.TTLSeconds)
	}
	if strings.TrimSpace(identity.Key) != identity.Key {
		t.Fatalf("golden vector key should be trim-stable: %q", identity.Key)
	}
	if !strings.Contains(identity.Key, "messages 5ab77d67.json") {
		t.Fatalf("golden vector key should preserve the internal path space: %q", identity.Key)
	}
}

func TestBulkWrite_ContentIdentityStabilityAndIsolation(t *testing.T) {
	const (
		workspaceID = "ws_test"
		remotePath  = "/slack/channels/C123/messages/messages 5ab77d67-1111-4111-8111-123456789abc.json"
	)

	snapshot := newLocalSnapshot(remotePath, []byte("{\"text\":\"same\"}\n"))
	files := bulkWriteFilesForPending(workspaceID, []pendingBulkWrite{{
		remotePath: remotePath,
		snapshot:   snapshot,
	}})
	reupload := bulkWriteFilesForPending(workspaceID, []pendingBulkWrite{{
		remotePath: remotePath,
		snapshot:   snapshot,
	}})
	if files[0].ContentIdentity == nil || reupload[0].ContentIdentity == nil {
		t.Fatal("expected content identity on both bulk files")
	}
	if files[0].ContentIdentity.Key != reupload[0].ContentIdentity.Key {
		t.Fatalf("same draft re-upload key changed: %q vs %q", files[0].ContentIdentity.Key, reupload[0].ContentIdentity.Key)
	}

	edited := bulkWriteFilesForPending(workspaceID, []pendingBulkWrite{{
		remotePath: remotePath,
		snapshot:   newLocalSnapshot(remotePath, []byte("{\"text\":\"edited\"}\n")),
	}})
	if edited[0].ContentIdentity.Key == files[0].ContentIdentity.Key {
		t.Fatalf("edited draft content should change key %q", edited[0].ContentIdentity.Key)
	}

	otherPath := bulkWriteFilesForPending(workspaceID, []pendingBulkWrite{{
		remotePath: "/slack/channels/C123/messages/messages 6ab77d67-2222-4222-8222-123456789abc.json",
		snapshot:   snapshot,
	}})
	if otherPath[0].ContentIdentity.Key == files[0].ContentIdentity.Key {
		t.Fatalf("different draft path should change key %q", otherPath[0].ContentIdentity.Key)
	}

	otherWorkspace := bulkWriteFilesForPending("ws_other", []pendingBulkWrite{{
		remotePath: remotePath,
		snapshot:   snapshot,
	}})
	if otherWorkspace[0].ContentIdentity.Key == files[0].ContentIdentity.Key {
		t.Fatalf("different workspace should change key %q", otherWorkspace[0].ContentIdentity.Key)
	}
}

func TestBulkWrite_ContentIdentityOnlyForCreateDraftPaths(t *testing.T) {
	const workspaceID = "ws_test"
	snapshot := newLocalSnapshot("/notion/pages/pages 5ab77d67-1111-4111-8111-123456789abc.json", []byte("{}\n"))

	draft := bulkWriteFilesForPending(workspaceID, []pendingBulkWrite{{
		remotePath: "/notion/pages/pages 5ab77d67-1111-4111-8111-123456789abc.json",
		snapshot:   snapshot,
	}})
	if draft[0].ContentIdentity == nil {
		t.Fatal("expected content identity for space-uuid create draft path")
	}

	factoryCreate := bulkWriteFilesForPending(workspaceID, []pendingBulkWrite{{
		remotePath: "/linear/issues/factory-create-ar-272-test.json",
		snapshot:   snapshot,
	}})
	if factoryCreate[0].ContentIdentity == nil {
		t.Fatal("expected content identity for factory-create writeback path")
	}

	stable := bulkWriteFilesForPending(workspaceID, []pendingBulkWrite{{
		remotePath: "/notion/pages/page-1.md",
		snapshot:   snapshot,
	}})
	if stable[0].ContentIdentity != nil {
		t.Fatalf("stable non-draft path should not carry content identity: %+v", stable[0].ContentIdentity)
	}

	nonUUID := bulkWriteFilesForPending(workspaceID, []pendingBulkWrite{{
		remotePath: "/slack/channels/C123/messages/messages not-a-uuid.json",
		snapshot:   snapshot,
	}})
	if nonUUID[0].ContentIdentity != nil {
		t.Fatalf("non-uuid draft-like path should not carry content identity: %+v", nonUUID[0].ContentIdentity)
	}
}

func TestBulkWrite_ContentIdentityOmittedForStablePathRevert(t *testing.T) {
	const (
		workspaceID = "ws_test"
		remotePath  = "/notion/pages/page-1.md"
	)

	for _, content := range []string{"# C\n", "# D\n", "# C\n"} {
		files := bulkWriteFilesForPending(workspaceID, []pendingBulkWrite{{
			remotePath: remotePath,
			snapshot:   newLocalSnapshot(remotePath, []byte(content)),
		}})
		if files[0].ContentIdentity != nil {
			t.Fatalf("stable path content %q should not carry content identity: %+v", content, files[0].ContentIdentity)
		}
	}
}

func TestBulkWrite_FlushSendsContentIdentity(t *testing.T) {
	const (
		workspaceID = "ws_test"
		content     = "{\"channel\":\"C123\",\"text\":\"hello writeback idempotency\"}\n"
		draftID     = "5ab77d67-1111-4111-8111-123456789abc"
	)

	client := &fakeClient{files: map[string]RemoteFile{}}
	localDir := t.TempDir()
	messageDir := filepath.Join(localDir, "slack", "channels", "C123", "messages")
	if err := os.MkdirAll(messageDir, 0o755); err != nil {
		t.Fatalf("mkdir message dir failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(messageDir, "messages "+draftID+".json"), []byte(content), 0o644); err != nil {
		t.Fatalf("write draft failed: %v", err)
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: workspaceID,
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync once failed: %v", err)
	}
	if got := len(client.bulkWriteBatches); got != 1 {
		t.Fatalf("expected one bulk write batch, got %d", got)
	}
	if got := len(client.bulkWriteBatches[0]); got != 1 {
		t.Fatalf("expected one bulk write file, got %d", got)
	}
	identity := client.bulkWriteBatches[0][0].ContentIdentity
	if identity == nil {
		t.Fatal("expected flushed bulk file to carry content identity")
	}
	acked := readOutboxRecordsInDirForTest(t, filepath.Join(localDir, ".relay", "outbox", "acked"))
	if len(acked) != 1 {
		t.Fatalf("expected one acked outbox record, got %+v", acked)
	}
	// A draft-create flush must dedupe on the create-draft identity
	// (workspace:path:hash) — the same key the in-flight pending path and the
	// CLI's direct `writeback push` use — so a daemon flush of a pending push
	// receipt collides with the direct push instead of minting a second
	// idempotency key (which would create duplicate provider drafts).
	remotePath := acked[0].RemotePath
	want := newMountWritebackCreateDraftContentIdentity(workspaceID, remotePath, acked[0].Hash)
	if identity.Kind != mountWritebackCreateDraftContentIdentityKind {
		t.Fatalf("flushed identity kind = %q, want %q", identity.Kind, mountWritebackCreateDraftContentIdentityKind)
	}
	if identity.Key != want.Key {
		t.Fatalf("flushed identity key = %q, want create-draft key %q", identity.Key, want.Key)
	}
	if identity.TTLSeconds != mountWritebackCreateDraftContentIdentityTTLSeconds {
		t.Fatalf("flushed identity ttl = %d, want %d", identity.TTLSeconds, mountWritebackCreateDraftContentIdentityTTLSeconds)
	}
}

func TestOutboxPersistsBeforeBulkWriteFailure(t *testing.T) {
	localDir := t.TempDir()
	client := &fakeClient{
		files: map[string]RemoteFile{},
		bulkWriteResponseFunc: func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
			_ = ctx
			_ = workspaceID
			_ = files
			records := readPendingOutboxRecordsForTest(t, localDir)
			if len(records) != 1 {
				t.Fatalf("expected outbox record persisted before upload, got %d", len(records))
			}
			if records[0].CommandID == "" || records[0].CorrelationID != records[0].CommandID {
				t.Fatalf("expected stable command/correlation id before upload, got %+v", records[0])
			}
			return BulkWriteResponse{}, context.Canceled
		},
	}
	if err := os.WriteFile(filepath.Join(localDir, "command.json"), []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed local command failed: %v", err)
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_outbox_persist_first",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected canceled upload to fail")
	}
	records := readPendingOutboxRecordsForTest(t, localDir)
	if len(records) != 1 || records[0].AttemptCount != 1 {
		t.Fatalf("expected one attempted pending outbox record, got %+v", records)
	}
}

// TestOutboxFlushUsesIndependentDeadlineNotPerCycleCtx proves the fix for the
// churn-digest "context deadline exceeded" / minutes-late-reply failure: the
// durable writeback upload must run under its OWN rootCtx-derived deadline
// (outboxContext), so a tiny per-cycle RELAYFILE_MOUNT_TIMEOUT — or even an
// already-expired inbound ctx — cannot starve or cancel it. Without the fix the
// inbound (expired) ctx flows straight into WriteFilesBulk and the flush fails.
func TestOutboxFlushUsesIndependentDeadlineNotPerCycleCtx(t *testing.T) {
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "command.json"), []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed local command failed: %v", err)
	}

	// First pass: persist a pending outbox record via a canceled upload.
	firstClient := &fakeClient{
		files: map[string]RemoteFile{},
		bulkWriteResponseFunc: func(ctx context.Context, _ string, _ []BulkWriteFile) (BulkWriteResponse, error) {
			_ = ctx
			return BulkWriteResponse{}, context.Canceled
		},
	}
	first, err := NewSyncer(firstClient, SyncerOptions{
		WorkspaceID: "ws_outbox_deadline",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer first: %v", err)
	}
	if err := first.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected first upload to fail")
	}
	forcePendingOutboxDueForTest(t, localDir)

	// Second pass: hand the flush an ALREADY-EXPIRED per-cycle ctx. The upload
	// must still run, under the rootCtx-derived outbox deadline (30s here).
	var sawRemaining time.Duration
	secondClient := &fakeClient{
		files: map[string]RemoteFile{},
		bulkWriteResponseFunc: func(ctx context.Context, _ string, _ []BulkWriteFile) (BulkWriteResponse, error) {
			if dl, ok := ctx.Deadline(); !ok {
				t.Error("expected outbox upload ctx to carry a deadline")
			} else {
				sawRemaining = time.Until(dl)
			}
			// A per-cycle-sized expiry must not cancel the upload mid-flight.
			time.Sleep(40 * time.Millisecond)
			if ctx.Err() != nil {
				t.Errorf("outbox upload ctx cancelled mid-flight: %v", ctx.Err())
			}
			return BulkWriteResponse{}, nil
		},
	}
	second, err := NewSyncer(secondClient, SyncerOptions{
		WorkspaceID:        "ws_outbox_deadline",
		RemoteRoot:         "/slack/channels/C123/messages",
		LocalRoot:          localDir,
		RootCtx:            context.Background(),
		OutboxFlushTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSyncer second: %v", err)
	}

	tinyCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	time.Sleep(20 * time.Millisecond) // the inbound per-cycle ctx is now expired
	if tinyCtx.Err() == nil {
		t.Fatal("precondition: expected inbound per-cycle ctx to be already expired")
	}

	if err := second.flushDueOutboxRecords(tinyCtx, nil); err != nil {
		t.Fatalf("outbox flush should survive an expired per-cycle ctx, got: %v", err)
	}
	if secondClient.bulkWriteCalls != 1 {
		t.Fatalf("expected exactly one upload, got %d", secondClient.bulkWriteCalls)
	}
	if sawRemaining < 5*time.Second {
		t.Fatalf("expected upload to run under the ~30s outbox deadline, saw %s remaining (looks like the expired per-cycle ctx leaked through)", sawRemaining)
	}
	if pending := readPendingOutboxRecordsForTest(t, localDir); len(pending) != 0 {
		t.Fatalf("expected pending outbox empty after ack, got %+v", pending)
	}
}

func TestOutboxRecordContentIdentityDraftMatchesDirectPush(t *testing.T) {
	const (
		workspaceID = "ws_test"
		contentHash = "751f9591557700f69b5ceefcdec7ead8563a10f0a712c501a5028699be021511"
		draftPath   = "/slack/channels/C123/messages/messages 5ab77d67-1111-2222-3333-444455556666.json"
	)

	// A draft "create" outbox record must dedupe on the create-draft identity
	// (workspace:path:hash) so a mount-daemon flush of the CLI's pending receipt
	// collides with the CLI's direct `writeback push`, not on the per-record
	// commandId. Otherwise the server sees two idempotency keys for identical
	// content and can mint duplicate provider drafts.
	if !isMountWritebackCreateDraftPath(draftPath) {
		t.Fatalf("expected %q to be recognized as a create-draft path", draftPath)
	}
	draftRecord := outboxRecord{
		CommandID:   "mountcmd_should_not_be_used",
		WorkspaceID: workspaceID,
		RemotePath:  draftPath,
		Hash:        contentHash,
	}
	got := outboxRecordContentIdentity(draftRecord)
	want := newMountWritebackCreateDraftContentIdentity(workspaceID, draftPath, contentHash)
	if got == nil || got.Kind != want.Kind || got.Key != want.Key || got.TTLSeconds != want.TTLSeconds {
		t.Fatalf("draft record identity = %+v, want %+v", got, want)
	}

	// Non-draft mount commands keep the stable commandId identity.
	plainRecord := outboxRecord{
		CommandID:   "mountcmd_abc123",
		WorkspaceID: workspaceID,
		RemotePath:  "/slack/channels/C123/messages/command.json",
		Hash:        contentHash,
	}
	plain := outboxRecordContentIdentity(plainRecord)
	if plain == nil || plain.Kind != "mount-command" || plain.Key != plainRecord.CommandID {
		t.Fatalf("plain record identity = %+v, want mount-command keyed by commandId", plain)
	}
}

func TestOutboxRestartReloadsPendingAndFlushesWithPersistedCommandID(t *testing.T) {
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "command.json"), []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed local command failed: %v", err)
	}
	firstClient := &fakeClient{
		files: map[string]RemoteFile{},
		bulkWriteResponseFunc: func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
			_ = ctx
			_ = workspaceID
			_ = files
			return BulkWriteResponse{}, context.Canceled
		},
	}
	first, err := NewSyncer(firstClient, SyncerOptions{
		WorkspaceID: "ws_outbox_restart",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer first: %v", err)
	}
	if err := first.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected first upload to fail")
	}
	record := forcePendingOutboxDueForTest(t, localDir)
	commandID := record.CommandID

	secondClient := &fakeClient{files: map[string]RemoteFile{}}
	second, err := NewSyncer(secondClient, SyncerOptions{
		WorkspaceID: "ws_outbox_restart",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer second: %v", err)
	}
	if err := second.SyncOnce(context.Background()); err != nil {
		t.Fatalf("restart flush failed: %v", err)
	}
	if secondClient.bulkWriteCalls != 1 {
		t.Fatalf("expected restart to flush pending outbox once, got %d", secondClient.bulkWriteCalls)
	}
	gotIdentity := secondClient.bulkWriteBatches[0][0].ContentIdentity
	if gotIdentity == nil || gotIdentity.Key != commandID || gotIdentity.Kind != "mount-command" {
		t.Fatalf("expected persisted command id in retry contentIdentity, got %+v (want %s)", gotIdentity, commandID)
	}
	if pending := readPendingOutboxRecordsForTest(t, localDir); len(pending) != 0 {
		t.Fatalf("expected pending outbox empty after ack, got %+v", pending)
	}
	acked := readOutboxRecordsInDirForTest(t, filepath.Join(localDir, ".relay", "outbox", "acked"))
	if len(acked) != 1 || acked[0].CommandID != commandID {
		t.Fatalf("expected acked outbox record for %s, got %+v", commandID, acked)
	}
}

func TestOutboxRetryAfterServerCommitUsesSameCommandIDAndDedupes(t *testing.T) {
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "command.json"), []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed local command failed: %v", err)
	}
	var seenIdentity string
	var committedEvents int
	client := &fakeClient{
		files:                          map[string]RemoteFile{},
		bulkWriteResponseFuncOwnsWrite: true,
	}
	client.bulkWriteResponseFunc = func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
		_ = ctx
		_ = workspaceID
		if len(files) != 1 || files[0].ContentIdentity == nil {
			t.Fatalf("expected one content-identified write, got %+v", files)
		}
		path := normalizeRemotePath(files[0].Path)
		if seenIdentity == "" {
			seenIdentity = files[0].ContentIdentity.Key
			client.revisionCounter++
			revision := fmt.Sprintf("rev_%d", client.revisionCounter)
			client.files[path] = RemoteFile{
				Path:        path,
				Revision:    revision,
				ContentType: files[0].ContentType,
				Content:     files[0].Content,
			}
			client.appendEvent("file.created", path, revision)
			committedEvents++
			return BulkWriteResponse{}, context.Canceled
		}
		if files[0].ContentIdentity.Key != seenIdentity {
			t.Fatalf("retry minted a new command id: got %s want %s", files[0].ContentIdentity.Key, seenIdentity)
		}
		remote := client.files[path]
		return BulkWriteResponse{
			Written:       0,
			ErrorCount:    0,
			Errors:        []BulkWriteError{},
			Results:       []BulkWriteResult{{Path: remote.Path, Revision: remote.Revision, ContentType: remote.ContentType}},
			CorrelationID: "corr_deduped",
		}, nil
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_outbox_commit_lost_response",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected first lost response to fail")
	}
	forcePendingOutboxDueForTest(t, localDir)
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("retry after lost response failed: %v", err)
	}
	if client.bulkWriteCalls != 2 {
		t.Fatalf("expected exactly two upload attempts, got %d", client.bulkWriteCalls)
	}
	if committedEvents != 1 || len(client.events) != 1 {
		t.Fatalf("expected one provider-facing mutation after deduped retry, committed=%d events=%d", committedEvents, len(client.events))
	}
	if pending := readPendingOutboxRecordsForTest(t, localDir); len(pending) != 0 {
		t.Fatalf("expected outbox acked after deduped retry, got %+v", pending)
	}
}

func TestOutboxAcksOnlyAfterWritebackOperationSucceeded(t *testing.T) {
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "command.json"), []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed local command failed: %v", err)
	}
	client := &fakeClient{
		files:      map[string]RemoteFile{},
		operations: map[string]OperationStatus{},
	}
	client.bulkWriteResponseFunc = func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
		_ = ctx
		_ = workspaceID
		if len(files) != 1 {
			t.Fatalf("expected one outbox file, got %+v", files)
		}
		path := normalizeRemotePath(files[0].Path)
		client.revisionCounter++
		revision := fmt.Sprintf("rev_%d", client.revisionCounter)
		client.files[path] = RemoteFile{Path: path, Revision: revision, ContentType: files[0].ContentType, Content: files[0].Content}
		opID := "op_dispatch_receipt_1"
		client.operations[opID] = OperationStatus{
			OpID:     opID,
			Path:     path,
			Revision: revision,
			Provider: "slack",
			Status:   "running",
		}
		return BulkWriteResponse{
			Written: 1,
			Results: []BulkWriteResult{{
				Path:        path,
				Revision:    revision,
				ContentType: files[0].ContentType,
				OpID:        opID,
				Writeback:   &relayfile.BulkWriteWritebackResult{Provider: "slack", State: "pending"},
			}},
			CorrelationID: "corr_receipt_pending",
		}, nil
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_outbox_dispatch_receipt",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync with running op should keep pending without failing: %v", err)
	}
	pending := readPendingOutboxRecordsForTest(t, localDir)
	if len(pending) != 1 || pending[0].OpID != "op_dispatch_receipt_1" || pending[0].DispatchStatus != "running" {
		t.Fatalf("expected pending outbox with running op id, got %+v", pending)
	}
	if acked := readOutboxRecordsInDirForTest(t, filepath.Join(localDir, ".relay", "outbox", "acked")); len(acked) != 0 {
		t.Fatalf("expected no acked record before op succeeded, got %+v", acked)
	}

	client.operations["op_dispatch_receipt_1"] = OperationStatus{
		OpID:     "op_dispatch_receipt_1",
		Path:     "/slack/channels/C123/messages/command.json",
		Revision: pending[0].Revision,
		Provider: "slack",
		Status:   "succeeded",
	}
	// A healthy WebSocket/watcher mount skips full reconciliation. Its
	// lightweight heartbeat must still poll this durable receipt to terminal
	// state instead of leaving writeback-pending indefinitely.
	if err := syncer.RefreshRealtimeStateWithContext(context.Background()); err != nil {
		t.Fatalf("real-time heartbeat after op success failed: %v", err)
	}
	if client.bulkWriteCalls != 1 {
		t.Fatalf("expected success polling to avoid re-upload, got %d bulk calls", client.bulkWriteCalls)
	}
	if pending := readPendingOutboxRecordsForTest(t, localDir); len(pending) != 0 {
		t.Fatalf("expected pending empty after op success, got %+v", pending)
	}
	acked := readOutboxRecordsInDirForTest(t, filepath.Join(localDir, ".relay", "outbox", "acked"))
	if len(acked) != 1 || acked[0].OpID != "op_dispatch_receipt_1" || acked[0].DispatchStatus != "succeeded" {
		t.Fatalf("expected acked succeeded receipt, got %+v", acked)
	}
}

// A full down-mirror is allowed to take minutes on a large workspace, but it
// must not own the state lock for that entire wall-clock interval. Local
// writeback is the latency-sensitive path: the watcher must still be able to
// admit a newly-created draft to /fs/bulk and settle its operation receipt
// while the point-in-time export remains blocked. The stale export must also
// leave that concurrent draft alone when it eventually applies.
func TestFullPullDoesNotStarveLocalDraftAdmissionOrReceiptSettlement(t *testing.T) {
	const (
		workspaceID = "ws_full_pull_up_path_priority"
		draftRel    = "slack/channels/C123/messages/messages 5ab77d67-1111-4111-8111-123456789abc.json"
		draftRemote = "/" + draftRel
		opID        = "op_full_pull_up_path_priority"
	)

	localDir := t.TempDir()
	exportStarted := make(chan struct{})
	exportRelease := make(chan struct{})
	client := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				"/notion/reference.md": {
					Path:        "/notion/reference.md",
					Revision:    "rev_1",
					ContentType: "text/markdown",
					Content:     "# Reference\n",
				},
			},
			revisionCounter: 1,
			operations: map[string]OperationStatus{
				opID: {
					OpID:     opID,
					Path:     draftRemote,
					Revision: "rev_2",
					Provider: "slack",
					Status:   "succeeded",
				},
			},
		},
		exportStarted: exportStarted,
		exportRelease: exportRelease,
	}
	client.bulkWriteResponseFunc = func(_ context.Context, _ string, files []BulkWriteFile) (BulkWriteResponse, error) {
		if len(files) != 1 {
			return BulkWriteResponse{}, fmt.Errorf("bulk admission got %d files, want 1", len(files))
		}
		return BulkWriteResponse{
			Written: 1,
			Results: []BulkWriteResult{{
				Path:        draftRemote,
				Revision:    "rev_2",
				ContentType: files[0].ContentType,
				OpID:        opID,
				Writeback:   &relayfile.BulkWriteWritebackResult{Provider: "slack", State: "running"},
			}},
			CorrelationID: "corr_full_pull_up_path_priority",
		}, nil
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: workspaceID,
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	syncer.state.BootstrapComplete = true

	pullDone := make(chan error, 1)
	go func() { pullDone <- syncer.SyncOnce(context.Background()) }()
	select {
	case <-exportStarted:
	case <-time.After(time.Second):
		t.Fatal("full export did not start")
	}

	draftPath := filepath.Join(localDir, filepath.FromSlash(draftRel))
	if err := os.MkdirAll(filepath.Dir(draftPath), 0o755); err != nil {
		close(exportRelease)
		<-pullDone
		t.Fatalf("mkdir draft parent: %v", err)
	}
	const draftBody = `{"channel":"C123","text":"ship it"}`
	if err := os.WriteFile(draftPath, []byte(draftBody), 0o644); err != nil {
		close(exportRelease)
		<-pullDone
		t.Fatalf("write local draft: %v", err)
	}

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- syncer.HandleLocalChange(context.Background(), draftRel, fsnotify.Create)
	}()

	select {
	case err := <-writeDone:
		if err != nil {
			close(exportRelease)
			<-pullDone
			t.Fatalf("local writeback while export blocked: %v", err)
		}
	case <-time.After(750 * time.Millisecond):
		close(exportRelease)
		pullErr := <-pullDone
		writeErr := <-writeDone
		t.Fatalf("local /fs/bulk admission and receipt settlement were starved by the blocked full pull (pull=%v write=%v)", pullErr, writeErr)
	}

	select {
	case err := <-pullDone:
		close(exportRelease)
		t.Fatalf("full pull completed before release (err=%v); test did not hold down-mirror I/O", err)
	default:
	}
	if got := client.bulkWriteCalls; got != 1 {
		close(exportRelease)
		<-pullDone
		t.Fatalf("bulk admissions = %d, want 1", got)
	}
	if got := client.getOperationCalls; got != 1 {
		close(exportRelease)
		<-pullDone
		t.Fatalf("operation settlement polls = %d, want 1", got)
	}
	if pending := readPendingOutboxRecordsForTest(t, localDir); len(pending) != 0 {
		close(exportRelease)
		<-pullDone
		t.Fatalf("receipt remained pending while full pull blocked: %+v", pending)
	}
	acked := readOutboxRecordsInDirForTest(t, filepath.Join(localDir, ".relay", "outbox", "acked"))
	if len(acked) != 1 || acked[0].OpID != opID || acked[0].DispatchStatus != "succeeded" {
		close(exportRelease)
		<-pullDone
		t.Fatalf("settled receipt = %+v, want one succeeded %s", acked, opID)
	}

	close(exportRelease)
	if err := <-pullDone; err != nil {
		t.Fatalf("full pull after release: %v", err)
	}
	assertLocalFileContent(t, draftPath, draftBody)
	if _, err := os.Stat(syncer.tombstoneFile(draftRemote)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale full snapshot tombstoned concurrent local write: %v", err)
	}
}

func TestGithubTarFullPullDoesNotStarveOrClobberConcurrentWriteback(t *testing.T) {
	const (
		workspaceID  = "ws_github_tar_up_path_priority"
		contentsRoot = "/github/repos/acme/widgets/contents"
		headSHA      = "head123"
		localRel     = "README.md"
		remotePath   = contentsRoot + "/README.md@" + headSHA + ".json"
		sentinelPath = "/github/repos/acme/widgets/.relayfile/clone.json"
		opID         = "op_github_tar_up_path_priority"
	)
	oldBody := []byte("# stale remote snapshot\n")
	newBody := []byte("# local writeback wins\n")
	tarStarted := make(chan struct{})
	tarRelease := make(chan struct{})
	base := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				sentinelPath: {
					Path:        sentinelPath,
					Revision:    "rev_1",
					ContentType: "application/json",
					Content:     `{"headSha":"` + headSHA + `","eventsCursor":"evt_seed"}`,
				},
				remotePath: {
					Path:        remotePath,
					Revision:    "rev_2",
					ContentType: "text/markdown",
					Content:     string(oldBody),
					ContentHash: hashBytes(oldBody),
				},
			},
			operations: map[string]OperationStatus{
				opID: {
					OpID:     opID,
					Path:     remotePath,
					Revision: "rev_3",
					Provider: "github",
					Status:   "succeeded",
				},
			},
		},
		tarFiles: map[string][]byte{localRel: oldBody},
	}
	base.bulkWriteResponseFunc = successfulReceiptBulkResponse(remotePath, opID, "rev_3")
	client := &blockingGithubTarClient{
		fakeExportClient: base,
		tarStarted:       tarStarted,
		tarRelease:       tarRelease,
	}

	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   workspaceID,
		RemoteRoot:    contentsRoot,
		LocalRoot:     localDir,
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}

	pullDone := make(chan error, 1)
	go func() { pullDone <- syncer.SyncOnce(context.Background()) }()
	select {
	case <-tarStarted:
	case <-time.After(time.Second):
		t.Fatal("github tar snapshot did not block")
	}

	localPath := filepath.Join(localDir, localRel)
	if err := os.WriteFile(localPath, newBody, 0o644); err != nil {
		close(tarRelease)
		<-pullDone
		t.Fatalf("write local github file: %v", err)
	}
	writeDone := make(chan error, 1)
	go func() { writeDone <- syncer.HandleLocalChange(context.Background(), localRel, fsnotify.Create) }()
	assertWritebackSettlesWhilePullBlocked(t, localDir, base.fakeClient, remotePath, opID, writeDone, tarRelease, pullDone)

	close(tarRelease)
	if err := <-pullDone; err != nil {
		t.Fatalf("github tar full pull after release: %v", err)
	}
	if base.tarCalls != 1 || base.exportCalls != 0 {
		t.Fatalf("full-pull dispatch tar=%d export=%d, want tar=1 export=0", base.tarCalls, base.exportCalls)
	}
	assertLocalFileContent(t, localPath, string(newBody))
}

func TestTreeFullPullDoesNotStarveOrClobberConcurrentWriteback(t *testing.T) {
	const (
		workspaceID = "ws_tree_up_path_priority"
		localRel    = "Docs/A.md"
		remotePath  = "/notion/Docs/A.md"
		opID        = "op_tree_up_path_priority"
	)
	oldBody := "# stale tree snapshot\n"
	newBody := "# local writeback wins\n"
	readStarted := make(chan struct{})
	readRelease := make(chan struct{})
	base := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				remotePath: {
					Path:        remotePath,
					Revision:    "rev_1",
					ContentType: "text/markdown",
					Content:     oldBody,
					ContentHash: hashString(oldBody),
				},
			},
			operations: map[string]OperationStatus{
				opID: {
					OpID:     opID,
					Path:     remotePath,
					Revision: "rev_2",
					Provider: "notion",
					Status:   "succeeded",
				},
			},
		},
		exportErr: &HTTPError{StatusCode: http.StatusNotFound, Code: "not_found", Message: "export unsupported"},
	}
	base.bulkWriteResponseFunc = successfulReceiptBulkResponse(remotePath, opID, "rev_2")
	client := &blockingTreeReadClient{
		fakeExportClient: base,
		blockedPath:      remotePath,
		readStarted:      readStarted,
		readRelease:      readRelease,
	}

	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   workspaceID,
		RemoteRoot:    "/notion",
		LocalRoot:     localDir,
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	syncer.state.BootstrapComplete = true

	pullDone := make(chan error, 1)
	go func() { pullDone <- syncer.SyncOnce(context.Background()) }()
	select {
	case <-readStarted:
	case <-time.After(time.Second):
		t.Fatal("tree bootstrap ReadFile did not block")
	}

	localPath := filepath.Join(localDir, filepath.FromSlash(localRel))
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		close(readRelease)
		<-pullDone
		t.Fatalf("mkdir local tree file parent: %v", err)
	}
	if err := os.WriteFile(localPath, []byte(newBody), 0o644); err != nil {
		close(readRelease)
		<-pullDone
		t.Fatalf("write local tree file: %v", err)
	}
	writeDone := make(chan error, 1)
	go func() { writeDone <- syncer.HandleLocalChange(context.Background(), localRel, fsnotify.Create) }()
	assertWritebackSettlesWhilePullBlocked(t, localDir, base.fakeClient, remotePath, opID, writeDone, readRelease, pullDone)

	close(readRelease)
	if err := <-pullDone; err != nil {
		t.Fatalf("tree full pull after release: %v", err)
	}
	if base.exportCalls != 1 || base.listTreeCalls == 0 || base.tarCalls != 0 {
		t.Fatalf("full-pull dispatch export=%d tree=%d tar=%d, want unsupported export then tree", base.exportCalls, base.listTreeCalls, base.tarCalls)
	}
	assertLocalFileContent(t, localPath, newBody)
}

func TestNoopWatcherEventDuringFullPullDoesNotSuppressRemoteUpdate(t *testing.T) {
	const (
		workspaceID = "ws_full_pull_noop_event"
		localRel    = "Docs/A.md"
		remotePath  = "/notion/Docs/A.md"
	)
	oldBody := "# tracked local bytes\n"
	newBody := "# authoritative remote update\n"
	base := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				remotePath: {
					Path:        remotePath,
					Revision:    "rev_1",
					ContentType: "text/markdown",
					Content:     oldBody,
					ContentHash: hashString(oldBody),
				},
			},
			eventsUnsupported: true,
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(base, SyncerOptions{
		WorkspaceID:   workspaceID,
		RemoteRoot:    "/notion",
		LocalRoot:     localDir,
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial full pull: %v", err)
	}
	localPath := filepath.Join(localDir, filepath.FromSlash(localRel))
	assertLocalFileContent(t, localPath, oldBody)

	base.files[remotePath] = RemoteFile{
		Path:        remotePath,
		Revision:    "rev_2",
		ContentType: "text/markdown",
		Content:     newBody,
		ContentHash: hashString(newBody),
	}
	exportStarted := make(chan struct{})
	exportRelease := make(chan struct{})
	base.exportStarted = exportStarted
	base.exportRelease = exportRelease
	syncer.forceFullReconcile = true
	pullDone := make(chan error, 1)
	go func() { pullDone <- syncer.SyncOnce(context.Background()) }()
	select {
	case <-exportStarted:
	case <-time.After(time.Second):
		t.Fatal("authoritative export did not block")
	}

	if err := syncer.HandleLocalChange(context.Background(), localRel, fsnotify.Chmod); err != nil {
		close(exportRelease)
		<-pullDone
		t.Fatalf("no-op Chmod event: %v", err)
	}
	if got := base.bulkWriteCalls; got != 0 {
		close(exportRelease)
		<-pullDone
		t.Fatalf("no-op event admitted %d writes, want 0", got)
	}
	close(exportRelease)
	if err := <-pullDone; err != nil {
		t.Fatalf("authoritative export after release: %v", err)
	}
	assertLocalFileContent(t, localPath, newBody)
}

func TestNoopWatcherEventDuringFullPullDoesNotSuppressRemoteDelete(t *testing.T) {
	const (
		workspaceID = "ws_full_pull_noop_remote_delete"
		localRel    = "Docs/A.md"
		remotePath  = "/notion/Docs/A.md"
		keepPath    = "/notion/Docs/B.md"
	)
	body := "# tracked local bytes\n"
	keepBody := "# remains remote\n"
	base := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				remotePath: {
					Path:        remotePath,
					Revision:    "rev_1",
					ContentType: "text/markdown",
					Content:     body,
					ContentHash: hashString(body),
				},
				keepPath: {
					Path:        keepPath,
					Revision:    "rev_2",
					ContentType: "text/markdown",
					Content:     keepBody,
					ContentHash: hashString(keepBody),
				},
			},
			eventsUnsupported: true,
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(base, SyncerOptions{
		WorkspaceID:   workspaceID,
		RemoteRoot:    "/notion",
		LocalRoot:     localDir,
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial full pull: %v", err)
	}
	localPath := filepath.Join(localDir, filepath.FromSlash(localRel))
	assertLocalFileContent(t, localPath, body)

	delete(base.files, remotePath)
	keep := base.files[keepPath]
	keep.Revision = "rev_3"
	base.files[keepPath] = keep
	syncer.forceFullReconcile = true
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("first remote-delete observation: %v", err)
	}
	if _, err := os.Stat(localPath); err != nil {
		t.Fatalf("first delete observation should retain local file: %v", err)
	}

	exportStarted := make(chan struct{})
	exportRelease := make(chan struct{})
	keep = base.files[keepPath]
	keep.Revision = "rev_4"
	base.files[keepPath] = keep
	base.exportStarted = exportStarted
	base.exportRelease = exportRelease
	syncer.forceFullReconcile = true
	pullDone := make(chan error, 1)
	go func() { pullDone <- syncer.SyncOnce(context.Background()) }()
	select {
	case <-exportStarted:
	case <-time.After(time.Second):
		t.Fatal("authoritative empty export did not block")
	}

	if err := syncer.HandleLocalChange(context.Background(), localRel, fsnotify.Chmod); err != nil {
		close(exportRelease)
		<-pullDone
		t.Fatalf("no-op Chmod event: %v", err)
	}
	if got := base.bulkWriteCalls; got != 0 {
		close(exportRelease)
		<-pullDone
		t.Fatalf("no-op event admitted %d writes, want 0", got)
	}
	close(exportRelease)
	if err := <-pullDone; err != nil {
		t.Fatalf("confirmed remote-delete pull after release: %v", err)
	}
	if _, err := os.Stat(localPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no-op event suppressed authoritative remote delete: %v", err)
	}
}

func TestSuccessfulLocalDeleteDuringFullPullOwnsPathAgainstStaleSnapshot(t *testing.T) {
	const (
		workspaceID = "ws_full_pull_local_delete"
		localRel    = "Docs/A.md"
		remotePath  = "/notion/Docs/A.md"
	)
	body := "# stale snapshot must not restore this\n"
	base := &fakeExportClient{
		fakeClient: &fakeClient{
			files: map[string]RemoteFile{
				remotePath: {
					Path:        remotePath,
					Revision:    "rev_1",
					ContentType: "text/markdown",
					Content:     body,
					ContentHash: hashString(body),
				},
			},
			eventsUnsupported: true,
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(base, SyncerOptions{
		WorkspaceID:   workspaceID,
		RemoteRoot:    "/notion",
		LocalRoot:     localDir,
		WebSocket:     boolPtr(false),
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial full pull: %v", err)
	}
	localPath := filepath.Join(localDir, filepath.FromSlash(localRel))

	exportStarted := make(chan struct{})
	exportRelease := make(chan struct{})
	base.exportStarted = exportStarted
	base.exportRelease = exportRelease
	syncer.forceFullReconcile = true
	pullDone := make(chan error, 1)
	go func() { pullDone <- syncer.SyncOnce(context.Background()) }()
	select {
	case <-exportStarted:
	case <-time.After(time.Second):
		t.Fatal("stale export did not block")
	}
	if err := os.Remove(localPath); err != nil {
		close(exportRelease)
		<-pullDone
		t.Fatalf("remove local file: %v", err)
	}
	if err := syncer.HandleLocalChange(context.Background(), localRel, fsnotify.Remove); err != nil {
		close(exportRelease)
		<-pullDone
		t.Fatalf("local delete writeback: %v", err)
	}
	if len(base.deleteCalls) != 1 || base.deleteCalls[0].Path != remotePath {
		close(exportRelease)
		<-pullDone
		t.Fatalf("delete calls = %+v, want one %s", base.deleteCalls, remotePath)
	}
	close(exportRelease)
	if err := <-pullDone; err != nil {
		t.Fatalf("stale full pull after local delete: %v", err)
	}
	if _, err := os.Stat(localPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale snapshot restored successfully-deleted local file: %v", err)
	}
}

func successfulReceiptBulkResponse(remotePath, opID, revision string) func(context.Context, string, []BulkWriteFile) (BulkWriteResponse, error) {
	return func(_ context.Context, _ string, files []BulkWriteFile) (BulkWriteResponse, error) {
		if len(files) != 1 || normalizeRemotePath(files[0].Path) != normalizeRemotePath(remotePath) {
			return BulkWriteResponse{}, fmt.Errorf("bulk admission paths = %+v, want %s", files, remotePath)
		}
		return BulkWriteResponse{
			Written: 1,
			Results: []BulkWriteResult{{
				Path:        remotePath,
				Revision:    revision,
				ContentType: files[0].ContentType,
				OpID:        opID,
				Writeback:   &relayfile.BulkWriteWritebackResult{State: "running"},
			}},
			CorrelationID: "corr_" + opID,
		}, nil
	}
}

func assertWritebackSettlesWhilePullBlocked(
	t *testing.T,
	localDir string,
	client *fakeClient,
	remotePath, opID string,
	writeDone <-chan error,
	pullRelease chan struct{},
	pullDone <-chan error,
) {
	t.Helper()
	select {
	case err := <-writeDone:
		if err != nil {
			close(pullRelease)
			<-pullDone
			t.Fatalf("local writeback while full pull blocked: %v", err)
		}
	case <-time.After(750 * time.Millisecond):
		close(pullRelease)
		pullErr := <-pullDone
		writeErr := <-writeDone
		t.Fatalf("local admission/receipt settlement starved while full pull blocked (pull=%v write=%v)", pullErr, writeErr)
	}
	select {
	case err := <-pullDone:
		close(pullRelease)
		t.Fatalf("full pull completed before release (err=%v)", err)
	default:
	}
	if got := client.bulkWriteCalls; got != 1 {
		close(pullRelease)
		<-pullDone
		t.Fatalf("bulk admissions = %d, want 1 for %s", got, remotePath)
	}
	if got := client.getOperationCalls; got != 1 {
		close(pullRelease)
		<-pullDone
		t.Fatalf("operation settlement polls = %d, want 1", got)
	}
	if pending := readPendingOutboxRecordsForTest(t, localDir); len(pending) != 0 {
		close(pullRelease)
		<-pullDone
		t.Fatalf("receipt remained pending: %+v", pending)
	}
	acked := readOutboxRecordsInDirForTest(t, filepath.Join(localDir, ".relay", "outbox", "acked"))
	if len(acked) != 1 || acked[0].OpID != opID || acked[0].DispatchStatus != "succeeded" {
		close(pullRelease)
		<-pullDone
		t.Fatalf("settled receipt = %+v, want one succeeded %s", acked, opID)
	}
}

func TestOutboxRestartDuringInFlightOperationResumesPolling(t *testing.T) {
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "command.json"), []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed local command failed: %v", err)
	}
	const opID = "op_restart_in_flight_1"
	firstClient := &fakeClient{
		files:      map[string]RemoteFile{},
		operations: map[string]OperationStatus{},
	}
	firstClient.bulkWriteResponseFunc = func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
		_ = ctx
		_ = workspaceID
		if len(files) != 1 {
			t.Fatalf("expected one outbox file, got %+v", files)
		}
		path := normalizeRemotePath(files[0].Path)
		firstClient.revisionCounter++
		revision := fmt.Sprintf("rev_%d", firstClient.revisionCounter)
		firstClient.files[path] = RemoteFile{Path: path, Revision: revision, ContentType: files[0].ContentType, Content: files[0].Content}
		firstClient.operations[opID] = OperationStatus{
			OpID:     opID,
			Path:     path,
			Revision: revision,
			Provider: "slack",
			Status:   "running",
		}
		return BulkWriteResponse{
			Written: 1,
			Results: []BulkWriteResult{{
				Path:        path,
				Revision:    revision,
				ContentType: files[0].ContentType,
				OpID:        opID,
				Writeback:   &relayfile.BulkWriteWritebackResult{Provider: "slack", State: "pending"},
			}},
			CorrelationID: "corr_restart_in_flight",
		}, nil
	}
	first, err := NewSyncer(firstClient, SyncerOptions{
		WorkspaceID: "ws_outbox_restart_in_flight",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer first: %v", err)
	}
	// Command accepted by the cloud, writeback op still in flight: the record
	// stays pending with the op id persisted, and the syncer "dies" here.
	if err := first.SyncOnce(context.Background()); err != nil {
		t.Fatalf("first sync with in-flight op failed: %v", err)
	}
	pending := readPendingOutboxRecordsForTest(t, localDir)
	if len(pending) != 1 || pending[0].OpID != opID || pending[0].DispatchStatus != "running" {
		t.Fatalf("expected one pending record carrying in-flight op id, got %+v", pending)
	}
	commandID := pending[0].CommandID
	remotePath := pending[0].RemotePath

	// Restart with a fresh syncer and client; meanwhile the op has succeeded
	// server-side.
	secondClient := &fakeClient{
		files: map[string]RemoteFile{
			remotePath: firstClient.files[remotePath],
		},
		operations: map[string]OperationStatus{
			opID: {
				OpID:     opID,
				Path:     remotePath,
				Revision: pending[0].Revision,
				Provider: "slack",
				Status:   "succeeded",
			},
		},
	}
	second, err := NewSyncer(secondClient, SyncerOptions{
		WorkspaceID: "ws_outbox_restart_in_flight",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer second: %v", err)
	}
	forcePendingOutboxDueForTest(t, localDir)
	if err := second.SyncOnce(context.Background()); err != nil {
		t.Fatalf("restart sync failed: %v", err)
	}
	if secondClient.bulkWriteCalls != 0 {
		t.Fatalf("expected restart to resume polling without re-uploading, got %d bulk calls", secondClient.bulkWriteCalls)
	}
	if secondClient.getOperationCalls == 0 {
		t.Fatal("expected restart to poll the in-flight operation")
	}
	if remaining := readPendingOutboxRecordsForTest(t, localDir); len(remaining) != 0 {
		t.Fatalf("expected pending outbox empty after op success, got %+v", remaining)
	}
	acked := readOutboxRecordsInDirForTest(t, filepath.Join(localDir, ".relay", "outbox", "acked"))
	if len(acked) != 1 || acked[0].CommandID != commandID || acked[0].OpID != opID || acked[0].DispatchStatus != "succeeded" {
		t.Fatalf("expected exactly one acked record for %s, got %+v", commandID, acked)
	}

	// A further cycle must not re-dispatch or ack a second time.
	if err := second.SyncOnce(context.Background()); err != nil {
		t.Fatalf("steady-state sync after ack failed: %v", err)
	}
	if secondClient.bulkWriteCalls != 0 {
		t.Fatalf("expected no upload after ack, got %d bulk calls", secondClient.bulkWriteCalls)
	}
	acked = readOutboxRecordsInDirForTest(t, filepath.Join(localDir, ".relay", "outbox", "acked"))
	if len(acked) != 1 || acked[0].CommandID != commandID {
		t.Fatalf("expected outbox entry acked exactly once, got %+v", acked)
	}
}

func TestOutboxLostBulkResponseRetryRecoversOpIDWithoutDuplicateDispatch(t *testing.T) {
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "command.json"), []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed local command failed: %v", err)
	}
	client := &fakeClient{
		files:                          map[string]RemoteFile{},
		operations:                     map[string]OperationStatus{},
		bulkWriteResponseFuncOwnsWrite: true,
	}
	var seenIdentity string
	var providerDispatches int
	client.bulkWriteResponseFunc = func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
		_ = ctx
		_ = workspaceID
		if len(files) != 1 || files[0].ContentIdentity == nil {
			t.Fatalf("expected one content-identified write, got %+v", files)
		}
		path := normalizeRemotePath(files[0].Path)
		opID := "op_lost_response_1"
		if seenIdentity == "" {
			seenIdentity = files[0].ContentIdentity.Key
			client.revisionCounter++
			revision := fmt.Sprintf("rev_%d", client.revisionCounter)
			client.files[path] = RemoteFile{Path: path, Revision: revision, ContentType: files[0].ContentType, Content: files[0].Content}
			client.operations[opID] = OperationStatus{OpID: opID, Path: path, Revision: revision, Provider: "slack", Status: "succeeded"}
			providerDispatches++
			return BulkWriteResponse{}, context.Canceled
		}
		if files[0].ContentIdentity.Key != seenIdentity {
			t.Fatalf("retry minted new content identity: got %s want %s", files[0].ContentIdentity.Key, seenIdentity)
		}
		remote := client.files[path]
		return BulkWriteResponse{
			Written: 0,
			Results: []BulkWriteResult{{
				Path:            remote.Path,
				Revision:        remote.Revision,
				ContentType:     remote.ContentType,
				OpID:            opID,
				ContentIdentity: files[0].ContentIdentity,
				Writeback:       &relayfile.BulkWriteWritebackResult{Provider: "slack", State: "succeeded"},
			}},
			CorrelationID: "corr_lost_response_recovered",
		}, nil
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_outbox_lost_response_receipt",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected first lost response to fail")
	}
	forcePendingOutboxDueForTest(t, localDir)
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("retry after lost response failed: %v", err)
	}
	if client.bulkWriteCalls != 2 {
		t.Fatalf("expected exactly two upload attempts, got %d", client.bulkWriteCalls)
	}
	if providerDispatches != 1 {
		t.Fatalf("expected one provider dispatch after deduped retry, got %d", providerDispatches)
	}
	if pending := readPendingOutboxRecordsForTest(t, localDir); len(pending) != 0 {
		t.Fatalf("expected pending outbox empty after recovered receipt, got %+v", pending)
	}
	acked := readOutboxRecordsInDirForTest(t, filepath.Join(localDir, ".relay", "outbox", "acked"))
	if len(acked) != 1 || acked[0].OpID != "op_lost_response_1" || acked[0].DispatchStatus != "succeeded" {
		t.Fatalf("expected acked receipt for recovered op, got %+v", acked)
	}
}

func TestOutboxRetryCapSurfacesNeedsAttention(t *testing.T) {
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "command.json"), []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed local command failed: %v", err)
	}
	client := &fakeClient{
		files: map[string]RemoteFile{},
		bulkWriteResponseFunc: func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
			_ = ctx
			_ = workspaceID
			_ = files
			return BulkWriteResponse{}, context.Canceled
		},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_outbox_retry_cap",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
		Mode:        "poll",
		Interval:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	syncer.maxOutboxAttempts = 2
	if err := syncer.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected first upload to fail")
	}
	forcePendingOutboxDueForTest(t, localDir)
	if err := syncer.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected second upload to fail")
	}
	state := readPublicState(t, localDir)
	if state.Status != "writeback-needs-attention" || !state.States.OutboxNeedsAttention || state.Outbox.NeedsAttention != 1 {
		t.Fatalf("expected needs-attention public state, got %+v", state)
	}
	calls := client.bulkWriteCalls
	forcePendingOutboxDueForTest(t, localDir)
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("needs-attention steady-state sync should not retry: %v", err)
	}
	if client.bulkWriteCalls != calls {
		t.Fatalf("expected retry cap to stop further uploads, got %d -> %d", calls, client.bulkWriteCalls)
	}
}

func TestFlushOutboxOnceFlushesPendingWithoutMirrorScan(t *testing.T) {
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "command.json"), []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed local command failed: %v", err)
	}
	firstClient := &fakeClient{
		files: map[string]RemoteFile{},
		bulkWriteResponseFunc: func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
			_ = ctx
			_ = workspaceID
			_ = files
			return BulkWriteResponse{}, context.Canceled
		},
	}
	first, err := NewSyncer(firstClient, SyncerOptions{
		WorkspaceID: "ws_flush_outbox_once",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer first: %v", err)
	}
	if err := first.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected first upload to fail")
	}
	record := readPendingOutboxRecordsForTest(t, localDir)[0]
	if strings.TrimSpace(record.NextAttemptAt) == "" {
		t.Fatalf("expected retry backoff to be set on pending record: %+v", record)
	}
	if err := os.WriteFile(filepath.Join(localDir, "untracked-local.txt"), []byte("do not scan me"), 0o644); err != nil {
		t.Fatalf("seed untracked file failed: %v", err)
	}

	baseClient := &fakeClient{files: map[string]RemoteFile{}}
	secondClient := &fakeExportClient{fakeClient: baseClient}
	second, err := NewSyncer(secondClient, SyncerOptions{
		WorkspaceID: "ws_flush_outbox_once",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
		Interval:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSyncer second: %v", err)
	}
	if err := second.FlushOutboxOnce(context.Background()); err != nil {
		t.Fatalf("FlushOutboxOnce failed: %v", err)
	}
	if baseClient.bulkWriteCalls != 1 {
		t.Fatalf("expected one outbox bulk upload, got %d", baseClient.bulkWriteCalls)
	}
	if secondClient.exportCalls != 0 || baseClient.listTreeCalls != 0 || baseClient.listEventsCalls != 0 {
		t.Fatalf("FlushOutboxOnce reconciled remote tree: export=%d listTree=%d listEvents=%d", secondClient.exportCalls, baseClient.listTreeCalls, baseClient.listEventsCalls)
	}
	if pending := readPendingOutboxRecordsForTest(t, localDir); len(pending) != 0 {
		t.Fatalf("expected pending outbox empty after flush, got %+v", pending)
	}
	state := readPublicState(t, localDir)
	if state.Status != "ready" || state.States.HasPendingWriteback || state.PendingWriteback != 0 || state.Outbox.Pending != 0 || state.Outbox.NeedsAttention != 0 {
		t.Fatalf("expected drained public state without scanning untracked local file, got %+v", state)
	}
	if state.LowMemory {
		t.Fatal("expected no-scan flush to preserve the configured full-state representation")
	}
	if len(state.Files) != 1 {
		t.Fatalf("expected no-scan flush to preserve one tracked file, got %+v", state.Files)
	}
	for remotePath := range state.Files {
		if strings.HasSuffix(remotePath, "/untracked-local.txt") {
			t.Fatalf("no-scan flush unexpectedly discovered untracked local file %q", remotePath)
		}
	}
}

// A draft written but never ingested by a sync cycle (the teardown race: a
// final fire-and-forget reply right before shutdown) is on disk but not in the
// outbox. FlushOutboxOnce drops it (outbox-only, no local scan);
// PushLocalAndFlushOnce ingests it by scanning the on-disk mirror, then flushes.
func TestPushLocalAndFlushOnceIngestsUnsyncedLocalDraft(t *testing.T) {
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "command.json"), []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed local command failed: %v", err)
	}

	// Baseline: FlushOutboxOnce must NOT ingest the unsynced draft (the bug).
	flushClient := &fakeClient{files: map[string]RemoteFile{}}
	flushOnly, err := NewSyncer(flushClient, SyncerOptions{
		WorkspaceID: "ws_push_local_once",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer flushOnly: %v", err)
	}
	if err := flushOnly.FlushOutboxOnce(context.Background()); err != nil {
		t.Fatalf("FlushOutboxOnce failed: %v", err)
	}
	if flushClient.bulkWriteCalls != 0 {
		t.Fatalf("FlushOutboxOnce must not ingest an unsynced local draft, got %d uploads", flushClient.bulkWriteCalls)
	}

	// Fix: PushLocalAndFlushOnce scans the on-disk mirror, ingests the draft,
	// uploads it, and drains the outbox.
	pushClient := &fakeClient{files: map[string]RemoteFile{}}
	drain, err := NewSyncer(pushClient, SyncerOptions{
		WorkspaceID: "ws_push_local_once",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer drain: %v", err)
	}
	if err := drain.PushLocalAndFlushOnce(context.Background()); err != nil {
		t.Fatalf("PushLocalAndFlushOnce failed: %v", err)
	}
	if pushClient.bulkWriteCalls != 1 {
		t.Fatalf("expected the unsynced draft to be ingested + uploaded once, got %d", pushClient.bulkWriteCalls)
	}
	if pending := readPendingOutboxRecordsForTest(t, localDir); len(pending) != 0 {
		t.Fatalf("expected outbox drained after push+flush, got %+v", pending)
	}
}

func TestPushLocalAndFlushOnceSkipsSelfReferentialOutboxControlFiles(t *testing.T) {
	localDir := t.TempDir()
	client := &fakeClient{files: map[string]RemoteFile{}}
	logger := &captureLogger{}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_skip_outbox_control",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}

	remotePath := "/slack/channels/C123/messages/1781905242_715929/.relay/outbox/pending/mountcmd_self.json"
	if err := syncer.saveOutboxRecord(outboxRecord{
		CommandID:   "mountcmd_self",
		WorkspaceID: "ws_skip_outbox_control",
		RemotePath:  remotePath,
		ContentType: "application/json",
		Content:     `{"path":"/slack/channels/C123/messages/1781905242_715929/plan-ack.json"}`,
		Hash:        "sha256:control",
		Exists:      true,
		FirstSeenAt: time.Now().UTC().Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatalf("seed self-referential outbox record: %v", err)
	}

	if err := syncer.PushLocalAndFlushOnce(context.Background()); err != nil {
		t.Fatalf("PushLocalAndFlushOnce failed: %v", err)
	}

	if client.bulkWriteCalls != 0 || client.writeFileCalls != 0 {
		t.Fatalf("control outbox file must not be uploaded, bulk=%d write=%d", client.bulkWriteCalls, client.writeFileCalls)
	}
	if pending := readPendingOutboxRecordsForTest(t, localDir); len(pending) != 0 {
		t.Fatalf("expected self-referential control record removed from pending outbox, got %+v", pending)
	}
	acked := readOutboxRecordsInDirForTest(t, filepath.Join(localDir, ".relay", "outbox", "acked"))
	if len(acked) != 1 || acked[0].CommandID != "mountcmd_self" || acked[0].DispatchStatus != "skipped_control_path" {
		t.Fatalf("expected skipped control record in acked diagnostics, got %+v", acked)
	}
	skipLogs := 0
	for _, line := range logger.lines {
		if strings.Contains(line, "skipping mount control path before upload") &&
			strings.Contains(line, "1781905242_715929/.relay/outbox/pending/mountcmd_self.json") {
			skipLogs++
		}
	}
	if skipLogs != 1 {
		t.Fatalf("expected one control skip log, got %d lines: %#v", skipLogs, logger.lines)
	}
}

func TestFlushOutboxOnceWritesReceiptCapabilityMarkerWithEmptyOutbox(t *testing.T) {
	localDir := t.TempDir()
	client := &fakeClient{files: map[string]RemoteFile{}}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_flush_outbox_capabilities",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
		Interval:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	if err := syncer.FlushOutboxOnce(context.Background()); err != nil {
		t.Fatalf("FlushOutboxOnce with empty outbox failed: %v", err)
	}
	capabilitiesPath := filepath.Join(localDir, ".relay", "outbox", "capabilities.json")
	data, err := os.ReadFile(capabilitiesPath)
	if err != nil {
		t.Fatalf("expected outbox capabilities marker: %v", err)
	}
	var capabilities outboxCapabilities
	if err := json.Unmarshal(data, &capabilities); err != nil {
		t.Fatalf("decode outbox capabilities marker: %v", err)
	}
	if capabilities.SchemaVersion != outboxCapabilitiesSchemaVersion || !capabilities.DispatchReceipts {
		t.Fatalf("unexpected capabilities marker: %+v", capabilities)
	}

	// A second flush must not rewrite an up-to-date marker.
	firstStat, err := os.Stat(capabilitiesPath)
	if err != nil {
		t.Fatalf("stat capabilities marker: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := syncer.FlushOutboxOnce(context.Background()); err != nil {
		t.Fatalf("second FlushOutboxOnce failed: %v", err)
	}
	secondStat, err := os.Stat(capabilitiesPath)
	if err != nil {
		t.Fatalf("stat capabilities marker after second flush: %v", err)
	}
	if !secondStat.ModTime().Equal(firstStat.ModTime()) {
		t.Fatalf("expected capabilities marker not rewritten, mtime %v -> %v", firstStat.ModTime(), secondStat.ModTime())
	}
	secondData, err := os.ReadFile(capabilitiesPath)
	if err != nil {
		t.Fatalf("read capabilities marker after second flush: %v", err)
	}
	if !bytes.Equal(secondData, data) {
		t.Fatalf("expected capabilities marker content unchanged, got %s", secondData)
	}

	// A semantically-equal marker with reordered fields and different
	// whitespace must also be left untouched.
	reordered := []byte(fmt.Sprintf("{\n  \"dispatchReceipts\": true,\n  \"schemaVersion\": %d\n}\n", outboxCapabilitiesSchemaVersion))
	if err := os.WriteFile(capabilitiesPath, reordered, 0o644); err != nil {
		t.Fatalf("rewrite capabilities marker: %v", err)
	}
	if err := syncer.FlushOutboxOnce(context.Background()); err != nil {
		t.Fatalf("third FlushOutboxOnce failed: %v", err)
	}
	got, err := os.ReadFile(capabilitiesPath)
	if err != nil {
		t.Fatalf("read capabilities marker after third flush: %v", err)
	}
	if !bytes.Equal(got, reordered) {
		t.Fatalf("expected semantically-equal capabilities marker to be preserved, got %s", got)
	}
}

func TestFlushOutboxOnceReturnsErrorAndPreservesPendingState(t *testing.T) {
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "command.json"), []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("seed local command failed: %v", err)
	}
	client := &fakeClient{
		files: map[string]RemoteFile{},
		bulkWriteResponseFunc: func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
			_ = ctx
			_ = workspaceID
			_ = files
			return BulkWriteResponse{}, context.Canceled
		},
	}
	first, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_flush_outbox_once_failure",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer first: %v", err)
	}
	if err := first.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected first upload to fail")
	}
	attemptsAfterSetup := client.bulkWriteCalls

	second, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_flush_outbox_once_failure",
		RemoteRoot:  "/slack/channels/C123/messages",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("NewSyncer second: %v", err)
	}
	if err := second.FlushOutboxOnce(context.Background()); err == nil {
		t.Fatal("expected FlushOutboxOnce to fail when upload fails")
	}
	if client.bulkWriteCalls != attemptsAfterSetup+1 {
		t.Fatalf("expected exactly one forced flush attempt, got %d -> %d", attemptsAfterSetup, client.bulkWriteCalls)
	}
	pending := readPendingOutboxRecordsForTest(t, localDir)
	if len(pending) != 1 {
		t.Fatalf("expected pending outbox preserved after failed flush, got %+v", pending)
	}
	state := readPublicState(t, localDir)
	if state.Status != "writeback-pending" || !state.States.HasPendingWriteback || state.Outbox.Pending != 1 {
		t.Fatalf("expected failed flush public state to surface pending outbox, got %+v", state)
	}
}

func TestBulkWrite_MixedCreateAndUpdateBatch(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_mixed_bulk",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	localA := filepath.Join(localDir, "Docs", "A.md")
	if err := os.WriteFile(localA, []byte("# A updated"), 0o644); err != nil {
		t.Fatalf("update local file failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "Docs", "B.md"), []byte("# B"), 0o644); err != nil {
		t.Fatalf("create local file failed: %v", err)
	}
	markLocalDirtyForTest(t, syncer, "/notion/Docs/A.md", localA)

	client.bulkWriteCalls = 0
	client.bulkWriteBatches = nil
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("mixed batch sync failed: %v", err)
	}

	if client.bulkWriteCalls != 1 {
		t.Fatalf("expected one mixed bulk write call, got %d", client.bulkWriteCalls)
	}
	if got := len(client.bulkWriteBatches); got != 1 {
		t.Fatalf("expected one mixed bulk batch, got %d", got)
	}
	gotPaths := make([]string, 0, len(client.bulkWriteBatches[0]))
	for _, file := range client.bulkWriteBatches[0] {
		gotPaths = append(gotPaths, normalizeRemotePath(file.Path))
	}
	sort.Strings(gotPaths)
	wantPaths := []string{"/notion/Docs/A.md", "/notion/Docs/B.md"}
	if strings.Join(gotPaths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("expected mixed bulk paths %v, got %v", wantPaths, gotPaths)
	}
}

func TestBulkWrite_OverwritesRemoteChangeInSingleCycle(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_conflict_recovery",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	localFile := filepath.Join(localDir, "Docs", "A.md")
	client.files["/notion/Docs/A.md"] = RemoteFile{
		Path:        "/notion/Docs/A.md",
		Revision:    "rev_remote",
		ContentType: "text/markdown",
		Content:     "# remote",
	}
	if err := os.WriteFile(localFile, []byte("# local"), 0o644); err != nil {
		t.Fatalf("write local edit failed: %v", err)
	}
	markLocalDirtyForTest(t, syncer, "/notion/Docs/A.md", localFile)
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("bulk write sync failed: %v", err)
	}

	localAfterWrite, err := os.ReadFile(localFile)
	if err != nil {
		t.Fatalf("read local file after bulk write failed: %v", err)
	}
	if string(localAfterWrite) != "# local" {
		t.Fatalf("expected local buffer to remain '# local', got %q", string(localAfterWrite))
	}
	if client.files["/notion/Docs/A.md"].Content != "# local" {
		t.Fatalf("expected bulk write to push local content immediately, got %q", client.files["/notion/Docs/A.md"].Content)
	}
	if syncer.state.Files["/notion/Docs/A.md"].Dirty {
		t.Fatalf("expected tracked file to be clean after bulk reconciliation")
	}
}

func TestBulkWrite_SkipsRedundantWriteAfterReconcile(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_bulk_reconcile",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	localFile := filepath.Join(localDir, "Docs", "A.md")
	if err := os.WriteFile(localFile, []byte("# local"), 0o644); err != nil {
		t.Fatalf("write local edit failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("bulk write sync failed: %v", err)
	}

	client.bulkWriteCalls = 0
	client.bulkWriteBatches = nil
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("steady-state sync failed: %v", err)
	}
	if client.bulkWriteCalls != 0 {
		t.Fatalf("expected no redundant bulk write after reconciliation, got %d", client.bulkWriteCalls)
	}
}

func TestSyncOnceUsesEventCursorForIncrementalPull(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_1",
				Type:     "file.created",
				Path:     "/notion/Docs/A.md",
				Revision: "rev_1",
			},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_events",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	if client.listTreeCalls != 1 {
		t.Fatalf("expected one full tree pull on initial sync, got %d", client.listTreeCalls)
	}

	client.files["/notion/Docs/A.md"] = RemoteFile{
		Path:        "/notion/Docs/A.md",
		Revision:    "rev_2",
		ContentType: "text/markdown",
		Content:     "# A v2",
	}
	client.appendEvent("file.updated", "/notion/Docs/A.md", "rev_2")
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("incremental sync failed: %v", err)
	}
	if client.listTreeCalls != 1 {
		t.Fatalf("expected second sync to avoid full tree pull, got %d", client.listTreeCalls)
	}
	localFile := filepath.Join(localDir, "Docs", "A.md")
	data, err := os.ReadFile(localFile)
	if err != nil {
		t.Fatalf("read local file failed: %v", err)
	}
	if string(data) != "# A v2" {
		t.Fatalf("expected incremental event update to mirror new content, got %q", string(data))
	}
}

func TestSyncOnceFallsBackToFullPullWhenEventsUnavailable(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter:   1,
		eventsUnsupported: true,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_events_fallback",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	if client.listTreeCalls != 1 {
		t.Fatalf("expected one full tree pull on initial sync, got %d", client.listTreeCalls)
	}

	client.files["/notion/Docs/A.md"] = RemoteFile{
		Path:        "/notion/Docs/A.md",
		Revision:    "rev_2",
		ContentType: "text/markdown",
		Content:     "# A fallback",
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("fallback sync failed: %v", err)
	}
	if client.listTreeCalls != 2 {
		t.Fatalf("expected second sync to use full tree fallback, got %d list-tree calls", client.listTreeCalls)
	}
	localFile := filepath.Join(localDir, "Docs", "A.md")
	data, err := os.ReadFile(localFile)
	if err != nil {
		t.Fatalf("read local file failed: %v", err)
	}
	if string(data) != "# A fallback" {
		t.Fatalf("expected fallback pull to refresh local content, got %q", string(data))
	}
}

func TestFullReconcileBypassesQuietEventsShortCircuit(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_1",
				Type:     "file.created",
				Path:     "/notion/Docs/A.md",
				Revision: "rev_1",
			},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_force_full_quiet",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	syncer.state.IncrementalBacklogDraining = true
	if err := syncer.saveState(); err != nil {
		t.Fatalf("persist stale backlog-draining state: %v", err)
	}

	client.files["/notion/Docs/B.md"] = RemoteFile{
		Path:        "/notion/Docs/B.md",
		Revision:    "rev_2",
		ContentType: "text/markdown",
		Content:     "# B",
	}
	syncer.forceFullReconcile = true
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("forced reconcile failed: %v", err)
	}
	if syncer.state.IncrementalBacklogDraining {
		t.Fatalf("forced full reconcile should clear stale backlog-draining state")
	}
	status := readPublicState(t, localDir)
	if status.Status != "ready" || status.States.Syncing {
		t.Fatalf("expected forced full reconcile to report ready, got %+v", status)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "B.md"), "# B")
}

func TestBulkSeedThenSync(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	workspaceID := "ws_mount_bulk_seed"
	handler := newMountsyncAPIHandler(t, store)
	api := httptest.NewServer(handler)
	defer api.Close()

	token := mustMountsyncTestJWT(t, "dev-secret", workspaceID, "MountSync", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

	body, err := json.Marshal(map[string]any{
		"files": []map[string]any{
			{
				"path":        "/notion/Docs/A.md",
				"contentType": "text/markdown",
				"content":     "# A",
			},
			{
				"path":        "/notion/Docs/B.md",
				"contentType": "text/markdown",
				"content":     "# B",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal bulk seed body failed: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, api.URL+"/v1/workspaces/"+workspaceID+"/fs/bulk", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new bulk request failed: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Correlation-Id", "corr_mount_bulk_seed")
	req.Header.Set("Content-Type", "application/json")

	resp, err := api.Client().Do(req)
	if err != nil {
		t.Fatalf("bulk seed request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 202 from bulk seed, got %d (%s)", resp.StatusCode, string(payload))
	}

	localDir := t.TempDir()
	client := NewHTTPClient(api.URL, token, api.Client())
	disableWebSocket := false
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: workspaceID,
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync once failed: %v", err)
	}

	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "A.md"), "# A")
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "B.md"), "# B")
}

func TestBulkWrite_FirstWriteNoIfMatch(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	workspaceID := "ws_mount_first_write_bulk"
	handler := newMountsyncAPIHandler(t, store)

	var bulkCalls atomic.Int32
	var filePutCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/fs/bulk") && r.Method == http.MethodPost:
			bulkCalls.Add(1)
		case strings.HasSuffix(r.URL.Path, "/fs/file") && r.Method == http.MethodPut:
			filePutCalls.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	defer api.Close()

	token := mustMountsyncTestJWT(t, "dev-secret", workspaceID, "MountSync", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(localDir, "Docs"), 0o755); err != nil {
		t.Fatalf("mkdir docs failed: %v", err)
	}
	localPath := filepath.Join(localDir, "Docs", "First.md")
	if err := os.WriteFile(localPath, []byte("# First"), 0o644); err != nil {
		t.Fatalf("write local file failed: %v", err)
	}

	client := NewHTTPClient(api.URL, token, api.Client())
	websocketEnabled := false
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: workspaceID,
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &websocketEnabled,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync once failed: %v", err)
	}

	if bulkCalls.Load() != 1 {
		t.Fatalf("expected one bulk write call, got %d", bulkCalls.Load())
	}
	if filePutCalls.Load() != 0 {
		t.Fatalf("expected zero per-file PUTs for first write, got %d", filePutCalls.Load())
	}
	remoteFile, err := client.ReadFile(context.Background(), workspaceID, "/notion/Docs/First.md")
	if err != nil {
		t.Fatalf("read first written remote file failed: %v", err)
	}
	if remoteFile.Content != "# First" {
		t.Fatalf("expected remote content '# First', got %q", remoteFile.Content)
	}
}

func TestBulkMigrationReducesHTTPCalls(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	workspaceID := "ws_mount_bulk_http_volume"
	handler := newMountsyncAPIHandler(t, store)

	var requestCounts sync.Map
	var requestsMu sync.Mutex
	requests := make([]string, 0)
	var fsFileRequestsMu sync.Mutex
	fsFileRequests := make([]string, 0)
	counterFor := func(path string) *atomic.Int32 {
		counter, _ := requestCounts.LoadOrStore(path, &atomic.Int32{})
		return counter.(*atomic.Int32)
	}

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		counterFor(r.URL.Path).Add(1)
		requestsMu.Lock()
		requests = append(requests, r.Method+" "+r.URL.String())
		requestsMu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/fs/file") {
			fsFileRequestsMu.Lock()
			fsFileRequests = append(fsFileRequests, r.Method+" "+r.URL.String())
			fsFileRequestsMu.Unlock()
		}

		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)

		for key, values := range recorder.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(recorder.Code)
		if _, err := w.Write(recorder.Body.Bytes()); err != nil {
			t.Fatalf("write recorded response failed: %v", err)
		}
	}))
	defer api.Close()

	token := mustMountsyncTestJWT(t, "dev-secret", workspaceID, "MountSync", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(localDir, "Docs"), 0o755); err != nil {
		t.Fatalf("mkdir docs failed: %v", err)
	}
	for idx := 0; idx < 10; idx++ {
		name := fmt.Sprintf("File%02d.md", idx+1)
		path := filepath.Join(localDir, "Docs", name)
		if err := os.WriteFile(path, []byte(fmt.Sprintf("# File %d", idx+1)), 0o644); err != nil {
			t.Fatalf("write local file %s failed: %v", name, err)
		}
	}

	client := NewHTTPClient(api.URL, token, api.Client())
	websocketEnabled := false
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: workspaceID,
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &websocketEnabled,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync once failed: %v", err)
	}

	bulkPath := fmt.Sprintf("/v1/workspaces/%s/fs/bulk", workspaceID)
	if got := counterFor(bulkPath).Load(); got != 1 {
		t.Fatalf("expected exactly one bulk request to %s, got %d", bulkPath, got)
	}

	if got := len(fsFileRequests); got != 0 {
		t.Fatalf("expected zero /fs/file requests after bulk migration, got %d: %v", got, fsFileRequests)
	}
	t.Logf("bulk migration verified: 1 POST /fs/bulk, 0 total requests on /fs/file")
}

func TestBulkWrite_ChunkAtThreshold(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{},
	}
	localDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(localDir, "Docs"), 0o755); err != nil {
		t.Fatalf("mkdir docs failed: %v", err)
	}
	for idx := 0; idx < 300; idx++ {
		name := fmt.Sprintf("File%03d.md", idx+1)
		path := filepath.Join(localDir, "Docs", name)
		if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
			t.Fatalf("seed file %s failed: %v", name, err)
		}
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_chunked_bulk",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.bulkFlushThreshold = 256

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("chunked sync failed: %v", err)
	}

	if client.bulkWriteCalls != 2 {
		t.Fatalf("expected two bulk write calls, got %d", client.bulkWriteCalls)
	}
	if got := len(client.bulkWriteBatches); got != 2 {
		t.Fatalf("expected two recorded bulk batches, got %d", got)
	}
	if got := len(client.bulkWriteBatches[0]); got != 256 {
		t.Fatalf("expected first batch size 256, got %d", got)
	}
	if got := len(client.bulkWriteBatches[1]); got != 44 {
		t.Fatalf("expected second batch size 44, got %d", got)
	}
}

func TestBulkWrite_ChunksBySerializedRequestSize(t *testing.T) {
	t.Setenv("RELAYFILE_MAX_WRITEBACK_BATCH_BYTES", "650")

	client := &fakeClient{
		files: map[string]RemoteFile{},
	}
	localDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(localDir, "Docs"), 0o755); err != nil {
		t.Fatalf("mkdir docs failed: %v", err)
	}
	for idx := 0; idx < 4; idx++ {
		name := fmt.Sprintf("Chunk%02d.md", idx+1)
		path := filepath.Join(localDir, "Docs", name)
		if err := os.WriteFile(path, []byte(strings.Repeat(name, 20)), 0o644); err != nil {
			t.Fatalf("seed file %s failed: %v", name, err)
		}
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_chunked_bulk_bytes",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("chunked sync failed: %v", err)
	}

	if client.bulkWriteCalls < 2 {
		t.Fatalf("expected serialized-size chunking to split bulk writes, got %d call(s)", client.bulkWriteCalls)
	}
	for idx, batch := range client.bulkWriteBatches {
		if size := bulkWriteRequestSize(batch); size > maxWritebackBatchBytes() {
			t.Fatalf("batch %d serialized to %d bytes, over cap %d", idx, size, maxWritebackBatchBytes())
		}
	}
}

func TestPushLocalRecoversTrackedHashDriftWithoutWatcherEvent(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_hash_drift_no_push",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	localFile := filepath.Join(localDir, "Docs", "A.md")
	if err := os.WriteFile(localFile, []byte("# local drift"), 0o644); err != nil {
		t.Fatalf("write local drift failed: %v", err)
	}

	restarted, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_hash_drift_no_push",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new restarted syncer failed: %v", err)
	}
	client.bulkWriteCalls = 0
	client.bulkWriteBatches = nil
	if err := restarted.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync after local drift failed: %v", err)
	}

	if client.bulkWriteCalls == 0 {
		t.Fatal("expected tracked hash drift to be recovered when the watcher missed the edit")
	}
	if got := client.files["/notion/Docs/A.md"].Content; got != "# local drift" {
		t.Fatalf("expected remote content to contain recovered local drift, got %q", got)
	}
}

func TestPushLocalDoesNotPromoteSteadyStateTrackedHashDrift(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_steady_state_hash_drift",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	remotePath := "/notion/Docs/A.md"
	tracked := syncer.state.Files[remotePath]
	tracked.Hash = hashString("# stale tracked hash")
	tracked.Dirty = false
	tracked.DeletePending = false
	syncer.state.Files[remotePath] = tracked

	client.bulkWriteCalls = 0
	client.bulkWriteBatches = nil
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("steady-state sync after tracked hash drift failed: %v", err)
	}

	if client.bulkWriteCalls != 0 {
		t.Fatalf("expected steady-state tracked hash drift without Dirty not to write back, got %d bulk calls", client.bulkWriteCalls)
	}
	if got := client.files[remotePath].Content; got != "# A" {
		t.Fatalf("remote content = %q, want unchanged server content", got)
	}
	if got := syncer.state.Files[remotePath]; got.Dirty {
		t.Fatalf("steady-state tracked hash drift was promoted to Dirty: %+v", got)
	}
}

func TestFreshProcessDriftRecoverySkipsReadOnlyFiles(t *testing.T) {
	disableWebSocket := false
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_readonly_startup_drift", "MountSync", []string{"relayfile:fs:read:/readonly/notes.md"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	server := newMockMountsyncServer(t, map[string]RemoteFile{
		"/notion/readonly/notes.md": {
			Path:        "/notion/readonly/notes.md",
			Revision:    "rev_1",
			ContentType: "text/markdown",
			Content:     "# readonly",
		},
	}, nil, map[string]struct{}{"/notion/readonly/notes.md": {}})
	defer server.Close()

	client := NewHTTPClient(server.URL, token, server.Client())
	first, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_readonly_startup_drift",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new first syncer failed: %v", err)
	}
	if err := first.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull failed: %v", err)
	}

	// Simulate a chmod-bypass tamper made while no daemon process was
	// running to catch it via the watcher or the readonly-revert path.
	localPath := filepath.Join(localDir, "readonly", "notes.md")
	if err := os.Chmod(localPath, 0o644); err != nil {
		t.Fatalf("chmod writable for tamper failed: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("# tampered while offline"), 0o644); err != nil {
		t.Fatalf("tamper local file failed: %v", err)
	}

	// A fresh process (recoverStartupDrift=true) must still treat this
	// drift as a chmod-bypass tamper to revert, not a local edit to push —
	// read-only status takes priority over startup-drift recovery.
	restarted, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_readonly_startup_drift",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new restarted syncer failed: %v", err)
	}
	if err := restarted.SyncOnce(context.Background()); err != nil {
		t.Fatalf("restart sync failed: %v", err)
	}

	assertLocalFileContent(t, localPath, "# readonly")
	mode, err := os.Stat(localPath)
	if err != nil {
		t.Fatalf("stat local file failed: %v", err)
	}
	if mode.Mode().Perm() != 0o444 {
		t.Fatalf("expected reverted readonly file mode 0444, got %o", mode.Mode().Perm())
	}
	if got := restarted.state.Files["/notion/readonly/notes.md"]; got.Dirty {
		t.Fatalf("reverted readonly file left Dirty after startup drift recovery: %+v", got)
	}
}

func TestReadOnlySymlinkReplacementCannotOverwriteOutsideMount(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink privileges are unavailable in the Windows test environment")
	}
	localDir := t.TempDir()
	outsideDir := t.TempDir()
	outsidePath := filepath.Join(outsideDir, "victim.txt")
	if err := os.WriteFile(outsidePath, []byte("outside"), 0o644); err != nil {
		t.Fatalf("seed outside file: %v", err)
	}
	remotePath := "/notion/readonly.txt"
	client := &fakeClient{files: map[string]RemoteFile{
		remotePath: {Path: remotePath, Revision: "rev_1", ContentType: "text/plain", Content: "server"},
	}}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_readonly_symlink_replace",
		RemoteRoot:    "/notion",
		LocalRoot:     localDir,
		Scopes:        []string{"fs:read"},
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull: %v", err)
	}
	localPath := filepath.Join(localDir, "readonly.txt")
	if err := os.Chmod(localPath, 0o644); err != nil {
		t.Fatalf("make local path writable: %v", err)
	}
	if err := os.Remove(localPath); err != nil {
		t.Fatalf("remove local path: %v", err)
	}
	if err := os.Symlink(outsidePath, localPath); err != nil {
		t.Fatalf("replace with symlink: %v", err)
	}
	if err := syncer.PushLocalAndFlushOnce(context.Background()); err != nil {
		t.Fatalf("readonly restore: %v", err)
	}
	if got, err := os.ReadFile(outsidePath); err != nil || string(got) != "outside" {
		t.Fatalf("outside target was modified: content=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(localPath); err != nil || string(got) != "server" {
		t.Fatalf("readonly path was not restored safely: content=%q err=%v", got, err)
	}
}

func TestRestartRecoversTrackedHashDriftWrittenWhileOffline(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	first, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_offline_hash_drift",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new first syncer failed: %v", err)
	}
	if err := first.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	localFile := filepath.Join(localDir, "Docs", "A.md")
	if err := os.WriteFile(localFile, []byte("# offline local edit"), 0o644); err != nil {
		t.Fatalf("write offline local edit failed: %v", err)
	}

	restarted, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_offline_hash_drift",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new restarted syncer failed: %v", err)
	}
	if err := restarted.SyncOnce(context.Background()); err != nil {
		t.Fatalf("restart sync failed: %v", err)
	}

	if client.bulkWriteCalls == 0 {
		t.Fatal("expected restart to durably upload the offline local edit before pulling")
	}
	if got := client.files["/notion/Docs/A.md"].Content; got != "# offline local edit" {
		t.Fatalf("remote content = %q, want recovered offline edit", got)
	}
	if got := restarted.state.Files["/notion/Docs/A.md"]; got.Dirty {
		t.Fatalf("recovered file remained dirty after acknowledged write: %+v", got)
	}
}

func TestRemotePullPreservesUnmarkedLocalDriftInConflictArtifact(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		events: []FilesystemEvent{{
			EventID:  "evt_1",
			Type:     "file.created",
			Path:     "/notion/Docs/A.md",
			Revision: "rev_1",
		}},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_remote_overwrites_unmarked_drift",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	localFile := filepath.Join(localDir, "Docs", "A.md")
	if err := os.WriteFile(localFile, []byte("# local drift"), 0o644); err != nil {
		t.Fatalf("write local drift failed: %v", err)
	}
	client.files["/notion/Docs/A.md"] = RemoteFile{
		Path:        "/notion/Docs/A.md",
		Revision:    "rev_2",
		ContentType: "text/markdown",
		Content:     "# remote v2",
	}
	client.appendEvent("file.updated", "/notion/Docs/A.md", "rev_2")

	restarted, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_remote_overwrites_unmarked_drift",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new restarted syncer failed: %v", err)
	}
	client.bulkWriteCalls = 0
	client.bulkWriteBatches = nil
	client.bulkWriteResponseFunc = func(_ context.Context, _ string, files []BulkWriteFile) (BulkWriteResponse, error) {
		if len(files) != 1 {
			t.Fatalf("expected one recovered drift write, got %d", len(files))
		}
		return BulkWriteResponse{
			Errors: []BulkWriteError{{
				Path:    "/notion/Docs/A.md",
				Code:    "conflict",
				Message: "expected revision rev_1 but current revision is rev_2",
			}},
		}, nil
	}

	if err := restarted.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync after remote update failed: %v", err)
	}

	if client.bulkWriteCalls == 0 {
		t.Fatal("expected unmarked local drift to be submitted before the remote pull")
	}
	assertLocalFileContent(t, localFile, "# remote v2")
	artifact := conflictArtifactPath(restarted.conflictsDir, "/notion/Docs/A.md", "rev_1")
	artifactBytes, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatalf("read preserved local drift artifact: %v", err)
	}
	if got := string(artifactBytes); got != "# local drift" {
		t.Fatalf("conflict artifact = %q, want local drift", got)
	}
	if restarted.state.Files["/notion/Docs/A.md"].Dirty {
		t.Fatalf("expected remote pull to keep tracked file clean")
	}
}

func TestMissingTrackedFileRequiresDeletePending(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_missing_without_delete_event",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	localFile := filepath.Join(localDir, "Docs", "A.md")
	if err := os.Remove(localFile); err != nil {
		t.Fatalf("remove local file failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync after unmarked local removal failed: %v", err)
	}

	if len(client.deleteCalls) != 0 {
		t.Fatalf("expected no remote delete without deletePending, got %+v", client.deleteCalls)
	}
	if _, exists := client.files["/notion/Docs/A.md"]; !exists {
		t.Fatalf("expected remote file to remain after unmarked local removal")
	}
}

func TestPollingDeleteRequiresTwoConsecutiveMissingScans(t *testing.T) {
	remotePath := "/notion/Docs/A.md"
	content := []byte("# A")
	client := &fakeClient{
		files: map[string]RemoteFile{
			remotePath: {
				Path:        remotePath,
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     string(content),
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "Docs", "A.md")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local file: %v", err)
	}
	if err := os.WriteFile(localPath, content, 0o644); err != nil {
		t.Fatalf("write local file: %v", err)
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_polling_confirm_delete",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	syncer.recoverStartupDrift = false
	syncer.EnablePollingLocalChangeDetection()
	syncer.state.Files[remotePath] = trackedFile{
		Revision:    "rev_1",
		ContentType: "text/markdown",
		Hash:        hashBytes(content),
	}

	var disappearOnce atomic.Bool
	disappearOnce.Store(true)
	syncer.readLocalSnapshotFn = func(path string, includeContent bool) (localSnapshot, error) {
		if path == localPath && disappearOnce.CompareAndSwap(true, false) {
			return localSnapshot{}, os.ErrNotExist
		}
		return readLocalSnapshot(path, includeContent)
	}
	if _, err := syncer.pushLocal(context.Background()); err != nil {
		t.Fatalf("poll through transient disappearance: %v", err)
	}
	if len(client.deleteCalls) != 0 {
		t.Fatalf("transient read disappearance deleted remote file: %+v", client.deleteCalls)
	}
	if got := syncer.state.Files[remotePath].MissingPolls; got != 1 {
		t.Fatalf("missing polls after transient disappearance = %d, want 1", got)
	}

	if _, err := syncer.pushLocal(context.Background()); err != nil {
		t.Fatalf("poll after replacement appeared: %v", err)
	}
	if got := syncer.state.Files[remotePath].MissingPolls; got != 0 {
		t.Fatalf("missing polls after file reappeared = %d, want 0", got)
	}
	if len(client.deleteCalls) != 0 {
		t.Fatalf("replacement recovery deleted remote file: %+v", client.deleteCalls)
	}

	if err := os.Remove(localPath); err != nil {
		t.Fatalf("remove local file: %v", err)
	}
	if _, err := syncer.pushLocal(context.Background()); err != nil {
		t.Fatalf("first confirmed-missing poll: %v", err)
	}
	if len(client.deleteCalls) != 0 {
		t.Fatalf("first missing poll deleted remote file: %+v", client.deleteCalls)
	}
	if _, err := syncer.pushLocal(context.Background()); err != nil {
		t.Fatalf("second confirmed-missing poll: %v", err)
	}
	if len(client.deleteCalls) != 1 || client.deleteCalls[0].Path != remotePath {
		t.Fatalf("consecutive missing scans did not produce one delete: %+v", client.deleteCalls)
	}
}

func TestPollingLocalChangeDetectionPushesHashDrift(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_polling_hash_drift",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	syncer.EnablePollingLocalChangeDetection()
	client.bulkWriteCalls = 0

	localFile := filepath.Join(localDir, "Docs", "A.md")
	if err := os.WriteFile(localFile, []byte("# polling edit"), 0o644); err != nil {
		t.Fatalf("write polling edit failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("polling sync failed: %v", err)
	}

	if client.bulkWriteCalls != 1 {
		t.Fatalf("bulk write calls = %d, want 1", client.bulkWriteCalls)
	}
	if got := client.files["/notion/Docs/A.md"].Content; got != "# polling edit" {
		t.Fatalf("remote content = %q, want polling edit", got)
	}
}

func TestPollingLocalChangeDetectionPushesDeletion(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_polling_delete",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	syncer.EnablePollingLocalChangeDetection()

	localFile := filepath.Join(localDir, "Docs", "A.md")
	if err := os.Remove(localFile); err != nil {
		t.Fatalf("remove local file failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("first polling sync failed: %v", err)
	}
	if len(client.deleteCalls) != 0 {
		t.Fatalf("first missing scan must defer deletion, got %+v", client.deleteCalls)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("second polling sync failed: %v", err)
	}

	if len(client.deleteCalls) != 1 || client.deleteCalls[0].Path != "/notion/Docs/A.md" {
		t.Fatalf("delete calls = %+v, want /notion/Docs/A.md", client.deleteCalls)
	}
	if _, exists := client.files["/notion/Docs/A.md"]; exists {
		t.Fatal("remote file remained after polling deletion")
	}
}

func TestBulkWrite_PartialErrors(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{},
		bulkWriteResponseFunc: func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
			return BulkWriteResponse{
				Written:    len(files) - 1,
				ErrorCount: 1,
				Errors: []BulkWriteError{{
					Path:    "/notion/Docs/Denied.md",
					Code:    "forbidden",
					Message: "denied",
				}},
			}, nil
		},
	}
	localDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(localDir, "Docs"), 0o755); err != nil {
		t.Fatalf("mkdir docs failed: %v", err)
	}
	files := map[string]string{
		"AllowedA.md": "# Allowed A",
		"AllowedB.md": "# Allowed B",
		"Denied.md":   "# Denied",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(localDir, "Docs", name), []byte(content), 0o644); err != nil {
			t.Fatalf("seed local file %s failed: %v", name, err)
		}
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_partial_bulk",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("partial bulk sync failed: %v", err)
	}

	allowed := syncer.state.Files["/notion/Docs/AllowedA.md"]
	if allowed.Revision == "" || allowed.WriteDenied {
		t.Fatalf("expected allowed file to reconcile successfully, got %+v", allowed)
	}
	denied := syncer.state.Files["/notion/Docs/Denied.md"]
	if !denied.WriteDenied || denied.DeniedHash == "" || denied.Revision != "" {
		t.Fatalf("expected denied file to remain write-denied, got %+v", denied)
	}

	callsBefore := client.bulkWriteCalls
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("steady-state sync after denial failed: %v", err)
	}
	if client.bulkWriteCalls != callsBefore {
		t.Fatalf("expected denied file to be skipped on unchanged retry, got %d -> %d bulk calls", callsBefore, client.bulkWriteCalls)
	}
}

func TestBulkWrite_PerFileConflictCreatesArtifactAndRefreshesRemote(t *testing.T) {
	partialError := true
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# remote",
			},
		},
		revisionCounter: 1,
		bulkWriteResponseFunc: func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
			if !partialError {
				return BulkWriteResponse{}, nil
			}
			partialError = false
			return BulkWriteResponse{
				Written:    len(files) - 1,
				ErrorCount: 1,
				Errors: []BulkWriteError{{
					Path:    "/notion/Docs/A.md",
					Code:    "conflict",
					Message: "revision conflict",
				}},
			}, nil
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_partial_retry",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	client.files["/notion/Docs/A.md"] = RemoteFile{
		Path:        "/notion/Docs/A.md",
		Revision:    "rev_remote",
		ContentType: "text/markdown",
		Content:     "# remote newer",
	}
	localA := filepath.Join(localDir, "Docs", "A.md")
	if err := os.WriteFile(localA, []byte("# local A"), 0o644); err != nil {
		t.Fatalf("write local A failed: %v", err)
	}
	markLocalDirtyForTest(t, syncer, "/notion/Docs/A.md", localA)
	localB := filepath.Join(localDir, "Docs", "B.md")
	if err := os.WriteFile(localB, []byte("# local B"), 0o644); err != nil {
		t.Fatalf("write local B failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync with per-file bulk error failed: %v", err)
	}

	trackedA := syncer.state.Files["/notion/Docs/A.md"]
	if trackedA.Revision != "rev_remote" {
		t.Fatalf("expected failed path to refresh tracked revision to remote state, got %+v", trackedA)
	}
	if trackedA.Dirty {
		t.Fatalf("expected failed path to reconcile to remote clean state, got %+v", trackedA)
	}
	if trackedA.Hash != hashString("# remote newer") {
		t.Fatalf("expected failed path to track remote hash after refresh, got %+v", trackedA)
	}
	trackedB := syncer.state.Files["/notion/Docs/B.md"]
	if trackedB.Dirty || trackedB.Revision == "" {
		t.Fatalf("expected successful path to reconcile in same cycle, got %+v", trackedB)
	}
	if client.files["/notion/Docs/A.md"].Content != "# remote newer" {
		t.Fatalf("expected failed path to leave remote content untouched, got %q", client.files["/notion/Docs/A.md"].Content)
	}
	if client.files["/notion/Docs/B.md"].Content != "# local B" {
		t.Fatalf("expected successful path to be written during partial failure cycle, got %q", client.files["/notion/Docs/B.md"].Content)
	}
	assertLocalFileContent(t, localA, "# remote newer")
	conflictPath := filepath.Join(localDir, ".relay", "conflicts", "notion", "Docs", "A.md.rev_1.local")
	assertLocalFileContent(t, conflictPath, "# local A")

	state := readPublicState(t, localDir)
	if state.Status != "conflict" || state.PendingConflicts != 1 {
		t.Fatalf("expected conflict status in public state, got %+v", state)
	}
	if state.Files["/notion/Docs/A.md"].Status != "conflict" {
		t.Fatalf("expected file state conflict, got %+v", state.Files["/notion/Docs/A.md"])
	}

	if err := os.WriteFile(localA, []byte("# local A resolved"), 0o644); err != nil {
		t.Fatalf("write resolved local A failed: %v", err)
	}
	markLocalDirtyForTest(t, syncer, "/notion/Docs/A.md", localA)
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("resolved retry sync failed: %v", err)
	}
	if client.files["/notion/Docs/A.md"].Content != "# local A resolved" {
		t.Fatalf("expected resolved retry to write local A, got %q", client.files["/notion/Docs/A.md"].Content)
	}
	if _, err := os.Stat(filepath.Join(localDir, ".relay", "conflicts", "resolved", "notion", "Docs", "A.md.rev_1.local")); err != nil {
		t.Fatalf("expected conflict artifact moved to resolved, got %v", err)
	}
	state = readPublicState(t, localDir)
	if state.PendingConflicts != 0 || state.Status != "ready" {
		t.Fatalf("expected ready status after resolution, got %+v", state)
	}
}

func TestBulkWrite_SchemaValidationQuarantinesLocalAndRestoresRemote(t *testing.T) {
	rejectOnce := true
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/github/repos/acme/api/pulls/42/reviews/draft.json": {
				Path:        "/github/repos/acme/api/pulls/42/reviews/draft.json",
				Revision:    "rev_1",
				ContentType: "application/json",
				Content:     `{"event":"APPROVE"}`,
			},
		},
		revisionCounter: 1,
		bulkWriteResponseFunc: func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
			if !rejectOnce {
				return BulkWriteResponse{}, nil
			}
			rejectOnce = false
			return BulkWriteResponse{
				Written:    0,
				ErrorCount: 1,
				Errors: []BulkWriteError{{
					Path:    "/github/repos/acme/api/pulls/42/reviews/draft.json",
					Code:    "schema_validation_failed",
					Message: "body.event must be one of APPROVE,REQUEST_CHANGES,COMMENT (line 3)",
				}},
			}, nil
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_schema_invalid",
		RemoteRoot:  "/github",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	localPath := filepath.Join(localDir, "repos", "acme", "api", "pulls", "42", "reviews", "draft.json")
	if err := os.WriteFile(localPath, []byte(`{"event":"PLEASE_APPROVE"}`), 0o644); err != nil {
		t.Fatalf("write local draft failed: %v", err)
	}
	markLocalDirtyForTest(t, syncer, "/github/repos/acme/api/pulls/42/reviews/draft.json", localPath)

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync with schema validation failure failed: %v", err)
	}

	assertLocalFileContent(t, localPath, `{"event":"APPROVE"}`)

	conflictsRoot := filepath.Join(localDir, ".relay", "conflicts", "github", "repos", "acme", "api", "pulls", "42", "reviews")
	matches, err := filepath.Glob(filepath.Join(conflictsRoot, "draft.json.invalid.*"))
	if err != nil {
		t.Fatalf("glob conflict artifact failed: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected exactly one .invalid.<ts> artifact, got %d (%v)", len(matches), matches)
	}
	body, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read invalid artifact failed: %v", err)
	}
	if string(body) != `{"event":"PLEASE_APPROVE"}` {
		t.Fatalf("expected invalid artifact to hold local body, got %q", body)
	}

	tracked := syncer.state.Files["/github/repos/acme/api/pulls/42/reviews/draft.json"]
	if tracked.Dirty {
		t.Fatalf("expected tracked entry to clear dirty flag after restore, got %+v", tracked)
	}
	if tracked.Revision != "rev_1" {
		t.Fatalf("expected tracked entry to reflect restored remote revision, got %+v", tracked)
	}
}

func TestBulkWrite_SchemaValidationOnCreateRemovesLocal(t *testing.T) {
	rejectOnce := true
	client := &fakeClient{
		files: map[string]RemoteFile{},
		bulkWriteResponseFunc: func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
			if !rejectOnce {
				return BulkWriteResponse{}, nil
			}
			rejectOnce = false
			return BulkWriteResponse{
				Written:    0,
				ErrorCount: 1,
				Errors: []BulkWriteError{{
					Path:    "/github/repos/acme/api/pulls/42/reviews/draft.json",
					Code:    "schema_validation_failed",
					Message: "missing required property: event",
				}},
			}, nil
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_schema_create_invalid",
		RemoteRoot:  "/github",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	localPath := filepath.Join(localDir, "repos", "acme", "api", "pulls", "42", "reviews", "draft.json")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local path failed: %v", err)
	}
	if err := os.WriteFile(localPath, []byte(`{"unexpected":"shape"}`), 0o644); err != nil {
		t.Fatalf("write local create body failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync with schema validation create failure failed: %v", err)
	}

	if _, err := os.Stat(localPath); !os.IsNotExist(err) {
		t.Fatalf("expected invalid create body removed from mirror, got err=%v", err)
	}
	conflictsRoot := filepath.Join(localDir, ".relay", "conflicts", "github", "repos", "acme", "api", "pulls", "42", "reviews")
	matches, err := filepath.Glob(filepath.Join(conflictsRoot, "draft.json.invalid.*"))
	if err != nil {
		t.Fatalf("glob conflict artifact failed: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected exactly one .invalid.<ts> artifact, got %d (%v)", len(matches), matches)
	}
	if _, ok := syncer.state.Files["/github/repos/acme/api/pulls/42/reviews/draft.json"]; ok {
		t.Fatalf("expected tracked entry cleared for unrestorable schema-invalid create")
	}
}

func TestBulkWrite_DeletesStayPerFile(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_delete_per_file",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	client.bulkWriteCalls = 0
	client.bulkWriteBatches = nil
	client.deleteCalls = nil

	localPath := filepath.Join(localDir, "Docs", "A.md")
	if err := os.Remove(localPath); err != nil {
		t.Fatalf("remove local file failed: %v", err)
	}
	if err := syncer.HandleLocalChange(context.Background(), "Docs/A.md", fsnotify.Remove); err != nil {
		t.Fatalf("delete local change failed: %v", err)
	}

	if client.bulkWriteCalls != 0 {
		t.Fatalf("expected no bulk write for delete cycle, got %d", client.bulkWriteCalls)
	}
	if got := len(client.deleteCalls); got != 1 {
		t.Fatalf("expected one delete call, got %d", got)
	}
	if client.deleteCalls[0].Path != "/notion/Docs/A.md" || client.deleteCalls[0].BaseRevision != "rev_1" {
		t.Fatalf("expected delete to use tracked revision rev_1, got %+v", client.deleteCalls[0])
	}
	state := readPublicState(t, localDir)
	if state.PendingWriteback != 0 || state.Status != "ready" {
		t.Fatalf("expected delete cycle to settle cleanly, got %+v", state)
	}
}

func TestBulkWrite_ReconcileUsesResponseRevision(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		revisionCounter: 1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_bulk_response_revision",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	localPath := filepath.Join(localDir, "Docs", "A.md")
	if err := os.WriteFile(localPath, []byte("# A updated"), 0o644); err != nil {
		t.Fatalf("write local file failed: %v", err)
	}
	markLocalDirtyForTest(t, syncer, "/notion/Docs/A.md", localPath)
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("bulk write sync failed: %v", err)
	}

	if len(client.lastBulkWriteResponse.Results) != 1 {
		t.Fatalf("expected one bulk result, got %+v", client.lastBulkWriteResponse)
	}
	got := syncer.state.Files["/notion/Docs/A.md"].Revision
	want := client.lastBulkWriteResponse.Results[0].Revision
	if got != want {
		t.Fatalf("expected tracked revision %q from bulk response, got %q", want, got)
	}
	if got == "rev_1" {
		t.Fatalf("expected tracked revision to advance beyond pre-write revision")
	}
}

func TestReconcileBulkWriteWhitespaceContentTypeFallsBackToRemote(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_2",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_bulk_whitespace_content_type",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.loadState(); err != nil {
		t.Fatalf("load state failed: %v", err)
	}

	pendingWrite := pendingBulkWrite{
		remotePath: "/notion/Docs/A.md",
		localPath:  filepath.Join(localDir, "Docs", "A.md"),
		snapshot: localSnapshot{
			ContentType: " \t ",
			Hash:        "hash_a",
		},
	}
	// An empty revision forces the remote ReadFile fallback. The
	// all-whitespace snapshot content type must fall through to the remote
	// file's content type instead of being kept as whitespace.
	if err := syncer.reconcileBulkWrite(context.Background(), pendingWrite, ""); err != nil {
		t.Fatalf("reconcileBulkWrite failed: %v", err)
	}
	tracked := syncer.state.Files["/notion/Docs/A.md"]
	if tracked.ContentType != "text/markdown" {
		t.Fatalf("expected remote content type fallback, got %q", tracked.ContentType)
	}
	if tracked.Revision != "rev_2" {
		t.Fatalf("expected remote revision, got %q", tracked.Revision)
	}
}

func TestSyncOnceUsesWebSocketForRealtimeUpdatesAndSkipsPollingWhileConnected(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	workspaceID := "ws_mount_websocket"
	handler := newMountsyncAPIHandler(t, store)
	token := mustMountsyncTestJWT(t, "dev-secret", workspaceID, "MountSync", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

	var treeCalls atomic.Int32
	var eventCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/fs/tree"):
			treeCalls.Add(1)
		case strings.HasSuffix(r.URL.Path, "/fs/events"):
			eventCalls.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	defer api.Close()

	writeMountsyncRemoteFile(t, api.Client(), api.URL, token, workspaceID, "/notion/Docs/A.md", "0", "# A")

	localDir := t.TempDir()
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	client := NewHTTPClient(api.URL, token, api.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: workspaceID,
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		RootCtx:     rootCtx,
	})
	if err != nil {
		cancelRoot()
		t.Fatalf("new syncer failed: %v", err)
	}
	defer func() {
		// SyncOnce leaves the realtime listener running under RootCtx. Stop it
		// and wait for its final state checkpoint before t.TempDir removes the
		// mount; otherwise the checkpoint can recreate a file during cleanup.
		cancelRoot()
		deadline := time.Now().Add(2 * time.Second)
		for {
			syncer.mu.Lock()
			stopped := syncer.wsConn == nil && !syncer.wsConnecting
			syncer.mu.Unlock()
			if stopped {
				break
			}
			if time.Now().After(deadline) {
				t.Error("websocket listener did not stop before temporary mount cleanup")
				break
			}
			time.Sleep(time.Millisecond)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("initial websocket sync failed: %v", err)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "A.md"), "# A")

	treeBefore := treeCalls.Load()
	eventsBefore := eventCalls.Load()

	remoteFile, err := client.ReadFile(context.Background(), workspaceID, "/notion/Docs/A.md")
	if err != nil {
		t.Fatalf("read seeded remote file failed: %v", err)
	}
	// Use the maximum inline file size with bytes that encoding/json expands to
	// six-byte escapes. This exceeds 2 MiB on the wire and pins the transport
	// limit to the server's encoded 1 MiB inline-content contract.
	websocketContent := strings.Repeat("<", 1<<20)
	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: workspaceID,
		Path:        "/notion/Docs/A.md",
		IfMatch:     remoteFile.Revision,
		ContentType: "text/markdown",
		Content:     websocketContent,
	}); err != nil {
		t.Fatalf("write maximum escaped inline event: %v", err)
	}
	waitForLocalContent(t, filepath.Join(localDir, "Docs", "A.md"), websocketContent)

	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if err := syncer.SyncOnce(ctx2); err != nil {
		t.Fatalf("follow-up sync failed: %v", err)
	}
	if treeCalls.Load() != treeBefore {
		t.Fatalf("expected websocket-connected sync to skip tree polling, got %d -> %d calls", treeBefore, treeCalls.Load())
	}
	if eventCalls.Load() != eventsBefore {
		t.Fatalf("expected websocket-connected sync to skip event polling, got %d -> %d calls", eventsBefore, eventCalls.Load())
	}
}

func TestPullSkipsDeniedFiles(t *testing.T) {
	disableWebSocket := false
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_mount_denied_read", "MountSync", []string{"fs:read"}, time.Now().Add(time.Hour))
	server := newMockMountsyncServer(t, map[string]RemoteFile{
		"/notion/secrets/key.txt": {
			Path:        "/notion/secrets/key.txt",
			Revision:    "rev_1",
			ContentType: "text/markdown",
			Content:     "# secret",
		},
	}, map[string]struct{}{"/notion/secrets/key.txt": {}}, nil)
	defer server.Close()

	localDir := t.TempDir()
	client := NewHTTPClient(server.URL, token, server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_denied_read",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync for denied file failed: %v", err)
	}

	localPath := filepath.Join(localDir, "secrets", "key.txt")
	if _, err := os.Stat(localPath); err == nil {
		t.Fatalf("expected denied remote file not to be created locally, got %s", localPath)
	}

	stateFile := filepath.Join(localDir, ".relayfile-mount-state.json")
	assertStateMarksPathDenied(t, stateFile, "/notion/secrets/key.txt")
}

func TestPullDeletesLocalDeniedFile(t *testing.T) {
	disableWebSocket := false
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_mount_denied_delete", "MountSync", []string{"fs:read"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "secrets", "key.txt")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local dir failed: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("# local secret"), 0o644); err != nil {
		t.Fatalf("write local denied file failed: %v", err)
	}

	initialState := mountState{
		Files: map[string]trackedFile{
			"/notion/secrets/key.txt": {
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Hash:        hashString("# local secret"),
			},
		},
	}
	stateFile := filepath.Join(localDir, ".relayfile-mount-state.json")
	if err := writeMountState(stateFile, initialState); err != nil {
		t.Fatalf("seed state file failed: %v", err)
	}

	server := newMockMountsyncServer(t, map[string]RemoteFile{
		"/notion/secrets/key.txt": {
			Path:        "/notion/secrets/key.txt",
			Revision:    "rev_1",
			ContentType: "text/markdown",
			Content:     "# secret",
		},
	}, map[string]struct{}{"/notion/secrets/key.txt": {}}, nil)
	defer server.Close()

	client := NewHTTPClient(server.URL, token, server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_denied_delete",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
		StateFile:   stateFile,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("sync denied file failed: %v", err)
	}
	if _, err := os.Stat(localPath); !os.IsNotExist(err) {
		t.Fatalf("expected denied local file to be deleted, got err=%v", err)
	}
	assertStateMarksPathDenied(t, stateFile, "/notion/secrets/key.txt")
}

func TestWriteRejectionRevertsFile(t *testing.T) {
	disableWebSocket := false
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_mount_write_reject", "MountSync", []string{"fs:read"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	server := newMockMountsyncServer(t, map[string]RemoteFile{
		"/notion/readonly/notes.md": {
			Path:        "/notion/readonly/notes.md",
			Revision:    "rev_1",
			ContentType: "text/markdown",
			Content:     "# readonly",
		},
	}, nil, map[string]struct{}{"/notion/readonly/notes.md": {}})
	defer server.Close()

	client := NewHTTPClient(server.URL, token, server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_write_reject",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
		Scopes:      []string{"fs:read"},
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull failed: %v", err)
	}

	localPath := filepath.Join(localDir, "readonly", "notes.md")
	// Simulate agent chmod bypass
	if err := os.Chmod(localPath, 0o644); err != nil {
		t.Fatalf("chmod bypass failed: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("# local change"), 0o644); err != nil {
		t.Fatalf("modify local file failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("write-rejected sync failed: %v", err)
	}
	assertLocalFileContent(t, localPath, "# readonly")
	if mode, err := os.Stat(localPath); err != nil {
		t.Fatalf("stat local file failed: %v", err)
	} else if mode.Mode().Perm() != 0o444 {
		t.Fatalf("expected denied-write file mode 0444, got %o", mode.Mode().Perm())
	}
}

func TestReadonlyFilesGetChmod444(t *testing.T) {
	disableWebSocket := false
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_mount_readonly_mode", "MountSync", []string{"fs:read"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	server := newMockMountsyncServer(t, map[string]RemoteFile{
		"/notion/docs/notes.md": {
			Path:        "/notion/docs/notes.md",
			Revision:    "rev_1",
			ContentType: "text/markdown",
			Content:     "# notes",
		},
	}, nil, nil)
	defer server.Close()

	client := NewHTTPClient(server.URL, token, server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_readonly_mode",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull failed: %v", err)
	}

	localPath := filepath.Join(localDir, "docs", "notes.md")
	mode, err := os.Stat(localPath)
	if err != nil {
		t.Fatalf("stat local file failed: %v", err)
	}
	if mode.Mode().Perm() != 0o444 {
		t.Fatalf("expected read-only mode 0444, got %o", mode.Mode().Perm())
	}
}

func TestWritableFilesGetChmod644(t *testing.T) {
	disableWebSocket := false
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_mount_rw_mode", "MountSync", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	server := newMockMountsyncServer(t, map[string]RemoteFile{
		"/notion/docs/notes.md": {
			Path:        "/notion/docs/notes.md",
			Revision:    "rev_1",
			ContentType: "text/markdown",
			Content:     "# notes",
		},
	}, nil, nil)
	defer server.Close()

	client := NewHTTPClient(server.URL, token, server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_mount_rw_mode",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull failed: %v", err)
	}

	localPath := filepath.Join(localDir, "docs", "notes.md")
	mode, err := os.Stat(localPath)
	if err != nil {
		t.Fatalf("stat local file failed: %v", err)
	}
	if mode.Mode().Perm() != 0o644 {
		t.Fatalf("expected writable mode 0644, got %o", mode.Mode().Perm())
	}
}

func TestCanWritePathWithShortScopes(t *testing.T) {
	writeToken := mustMountsyncTestJWT(t, "dev-secret", "ws_scope_short", "MountSync", []string{"fs:write"}, time.Now().Add(time.Hour))
	readToken := mustMountsyncTestJWT(t, "dev-secret", "ws_scope_short", "MountSync", []string{"fs:read"}, time.Now().Add(time.Hour))

	writeScopes := parseMountsyncTokenScopes(t, writeToken)
	readScopes := parseMountsyncTokenScopes(t, readToken)

	if !canWritePath(writeScopes, "/notion/docs/readme.md") {
		t.Fatalf("expected fs:write token to permit write for all paths")
	}
	if canWritePath(readScopes, "/notion/docs/readme.md") {
		t.Fatalf("expected fs:read-only token to deny writes")
	}
}

func TestCanWritePathWithRelayauthScopes(t *testing.T) {
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_scope_relayer", "MountSync", []string{"relayfile:fs:write:/src/*"}, time.Now().Add(time.Hour))
	scopes := parseMountsyncTokenScopes(t, token)

	if !canWritePath(scopes, "/src/app.ts") {
		t.Fatalf("expected scoped write token to permit path under /src")
	}
	if canWritePath(scopes, "/docs/readme.md") {
		t.Fatalf("expected scoped write token to deny path outside /src")
	}
}

func TestScopeGrantsWritePreservesPathCase(t *testing.T) {
	if !scopeGrantsWrite("relayfile:fs:write:/README.md/*", "/README.md") {
		t.Fatalf("write scope over /README.md must grant /README.md (case preserved)")
	}
	if !scopeGrantsWrite("relayfile:fs:write:/packages/web/lib/MyComponent/*", "/packages/web/lib/MyComponent/index.ts") {
		t.Fatalf("write scope over /packages/web/lib/MyComponent must grant files under it")
	}
	if !scopeGrantsWrite("RELAYFILE:FS:WRITE:/Foo/*", "/Foo/bar.ts") {
		t.Fatalf("plane/resource/action must stay case-insensitive")
	}
	if scopeGrantsWrite("relayfile:fs:write:/Foo/*", "/foo/bar.ts") {
		t.Fatalf("case-mismatched path must NOT be granted (paths are case-sensitive)")
	}
}

func TestCanReadPathWithPerFileScopes(t *testing.T) {
	scopes := map[string]struct{}{
		"relayfile:fs:read:/src/app.ts": {},
		"relayfile:fs:read:/README.md":  {},
	}

	if !canReadPath(scopes, "/src/app.ts") {
		t.Fatalf("expected /src/app.ts to be readable")
	}
	if canReadPath(scopes, "/.env") {
		t.Fatalf("expected /.env to be unreadable")
	}
	if canReadPath(scopes, "/secrets/key.txt") {
		t.Fatalf("expected /secrets/key.txt to be unreadable")
	}
}

func TestCanReadPathFromTokenPerFileScopes(t *testing.T) {
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_scope_read_from_token", "MountSync", []string{
		"relayfile:fs:read:/src/app.ts",
		"relayfile:fs:read:/notes/*",
	}, time.Now().Add(time.Hour))

	scopes := parseMountsyncTokenScopes(t, token)

	if !canReadPath(scopes, "/src/app.ts") {
		t.Fatalf("expected /src/app.ts to be readable from scoped token")
	}
	if !canReadPath(scopes, "/notes/today.md") {
		t.Fatalf("expected /notes/today.md to be readable from scoped token")
	}
	if canReadPath(scopes, "/docs/readme.md") {
		t.Fatalf("expected /docs/readme.md to be unreadable from scoped token")
	}
}

func TestCanReadPathWithWildcard(t *testing.T) {
	scopes := map[string]struct{}{
		"relayfile:fs:read:/src/*": {},
	}

	if !canReadPath(scopes, "/src/api/handler.ts") {
		t.Fatalf("expected /src/api/handler.ts to be readable")
	}
	if canReadPath(scopes, "/docs/readme.md") {
		t.Fatalf("expected /docs/readme.md to be unreadable")
	}
}

func TestCanReadPathEmpty(t *testing.T) {
	scopes := map[string]struct{}{}

	if !canReadPath(scopes, "/anything") {
		t.Fatalf("expected empty scope set to allow read")
	}
}

func TestPullSkipsUnreadableFiles(t *testing.T) {
	disableWebSocket := false
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_scope_read_filter", "MountSync", []string{"relayfile:fs:read:/src/app.ts"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	server := newMockMountsyncServer(t, map[string]RemoteFile{
		"/notion/src/app.ts": {
			Path:        "/notion/src/app.ts",
			Revision:    "rev_1",
			ContentType: "text/markdown",
			Content:     "# app",
		},
		"/notion/.env": {
			Path:        "/notion/.env",
			Revision:    "rev_1",
			ContentType: "text/plain",
			Content:     "SECRET=abc",
		},
	}, map[string]struct{}{
		"/notion/.env": {},
	}, nil)
	defer server.Close()

	client := NewHTTPClient(server.URL, token, server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_scope_read_filter",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull failed: %v", err)
	}

	stateFile := filepath.Join(localDir, ".relayfile-mount-state.json")

	if _, err := os.Stat(filepath.Join(localDir, "src", "app.ts")); err != nil {
		t.Fatalf("expected readable file to exist, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localDir, ".env")); !os.IsNotExist(err) {
		t.Fatalf("expected unreadable file to be absent, got err=%v", err)
	}
	assertStateMarksPathDenied(t, stateFile, "/notion/.env")
}

func TestReadonlyRevertAfterChmodBypass(t *testing.T) {
	disableWebSocket := false
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_readonly_chmod_bypass", "MountSync", []string{"relayfile:fs:read:/readonly/notes.md"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	server := newMockMountsyncServer(t, map[string]RemoteFile{
		"/notion/readonly/notes.md": {
			Path:        "/notion/readonly/notes.md",
			Revision:    "rev_1",
			ContentType: "text/markdown",
			Content:     "# readonly",
		},
	}, nil, map[string]struct{}{"/notion/readonly/notes.md": {}})
	defer server.Close()

	client := NewHTTPClient(server.URL, token, server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_readonly_chmod_bypass",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull failed: %v", err)
	}

	localPath := filepath.Join(localDir, "readonly", "notes.md")
	if err := os.Chmod(localPath, 0o644); err != nil {
		t.Fatalf("chmod writable before modify failed: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("# changed"), 0o644); err != nil {
		t.Fatalf("modify local file failed: %v", err)
	}

	if err := syncer.HandleLocalChange(context.Background(), filepath.ToSlash(filepath.Join("readonly", "notes.md")), fsnotify.Write); err != nil {
		t.Fatalf("handle local write failed: %v", err)
	}

	assertLocalFileContent(t, localPath, "# readonly")
	mode, err := os.Stat(localPath)
	if err != nil {
		t.Fatalf("stat local file failed: %v", err)
	}
	if mode.Mode().Perm() != 0o444 {
		t.Fatalf("expected reverted readonly file mode 0444, got %o", mode.Mode().Perm())
	}
}

func TestReadonlyRevertOnModify(t *testing.T) {
	disableWebSocket := false
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_readonly_modify", "MountSync", []string{"relayfile:fs:read:/readonly/notes.md"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	server := newMockMountsyncServer(t, map[string]RemoteFile{
		"/notion/readonly/notes.md": {
			Path:        "/notion/readonly/notes.md",
			Revision:    "rev_1",
			ContentType: "text/markdown",
			Content:     "# readonly",
		},
	}, nil, nil)
	defer server.Close()

	client := NewHTTPClient(server.URL, token, server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_readonly_modify",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull failed: %v", err)
	}

	localPath := filepath.Join(localDir, "readonly", "notes.md")
	if err := os.Chmod(localPath, 0o644); err != nil {
		t.Fatalf("chmod writable before modify failed: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("# changed"), 0o644); err != nil {
		t.Fatalf("modify local file failed: %v", err)
	}

	if err := syncer.HandleLocalChange(context.Background(), filepath.ToSlash(filepath.Join("readonly", "notes.md")), fsnotify.Write); err != nil {
		t.Fatalf("handle local modify failed: %v", err)
	}

	assertLocalFileContent(t, localPath, "# readonly")
	mode, err := os.Stat(localPath)
	if err != nil {
		t.Fatalf("stat local file failed: %v", err)
	}
	if mode.Mode().Perm() != 0o444 {
		t.Fatalf("expected reverted readonly file mode 0444, got %o", mode.Mode().Perm())
	}

	denialLogPath := filepath.Join(localDir, ".relay", "permissions-denied.log")
	logData, err := os.ReadFile(denialLogPath)
	if err != nil {
		t.Fatalf("read denial log failed: %v", err)
	}
	if !strings.Contains(string(logData), "WRITE_DENIED") {
		t.Fatalf("expected WRITE_DENIED in denial log, got: %q", string(logData))
	}
}

// TestLocalCreatePreservedWhenServerDeniesWrite guards the regression where
// relayfile-mount was destroying local files if the server rejected the
// push with 403. The correct behavior: keep the local file, log the
// denial, skip future push attempts until the content changes, and never
// re-enter the delete path on subsequent reconciles.
func TestLocalCreatePreservedWhenServerDeniesWrite(t *testing.T) {
	disableWebSocket := true
	token := mustMountsyncTestJWT(
		t,
		"dev-secret",
		"ws_local_create_denied",
		"MountSync",
		[]string{"relayfile:fs:write"},
		time.Now().Add(time.Hour),
	)
	localDir := t.TempDir()
	// Server: empty workspace, but configured to reject ANY write to /notion/*.
	server := newMockMountsyncServer(
		t,
		map[string]RemoteFile{},
		nil,
		map[string]struct{}{"/notion/intro-agent.md": {}},
	)
	defer server.Close()

	client := NewHTTPClient(server.URL, token, server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_local_create_denied",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	// Initial pull — workspace is empty, nothing to download.
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull failed: %v", err)
	}

	// Agent writes a new local file.
	localPath := filepath.Join(localDir, "intro-agent.md")
	const expected = "# Hello from the agent"
	if err := os.WriteFile(localPath, []byte(expected), 0o644); err != nil {
		t.Fatalf("write local file failed: %v", err)
	}

	// Watcher fires → mount pushes → server returns 403.
	if err := syncer.HandleLocalChange(
		context.Background(),
		"intro-agent.md",
		fsnotify.Create,
	); err != nil {
		t.Fatalf("handle local create failed: %v", err)
	}

	// Invariant #1: local file must be preserved.
	assertLocalFileContent(t, localPath, expected)

	// Invariant #2: denial must be logged.
	denialLogPath := filepath.Join(localDir, ".relay", "permissions-denied.log")
	logData, err := os.ReadFile(denialLogPath)
	if err != nil {
		t.Fatalf("read denial log failed: %v", err)
	}
	if !strings.Contains(string(logData), "WRITE_DENIED /notion/intro-agent.md") {
		t.Fatalf("expected WRITE_DENIED entry for /intro-agent.md, got: %q", string(logData))
	}

	// Invariant #3: a subsequent reconcile (full pull + push) must NOT
	// delete the local file or re-push / re-log the denial for the same
	// content. We simulate this by running two more reconcile cycles.
	startingLogLen := len(logData)
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("second reconcile failed: %v", err)
	}
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("third reconcile failed: %v", err)
	}
	assertLocalFileContent(t, localPath, expected)
	logData2, err := os.ReadFile(denialLogPath)
	if err != nil {
		t.Fatalf("read denial log (2nd) failed: %v", err)
	}
	if len(logData2) != startingLogLen {
		t.Fatalf(
			"expected denial log unchanged across reconciles (len=%d → %d), diff: %q",
			startingLogLen,
			len(logData2),
			string(logData2[startingLogLen:]),
		)
	}

	// Invariant #4: when the user edits the file, we retry the push.
	// With the mock still denying writes the retry fails again, but the
	// fresh denial line must appear (proving we didn't silently skip
	// legitimate content changes).
	if err := os.WriteFile(localPath, []byte("# Updated"), 0o644); err != nil {
		t.Fatalf("update local file failed: %v", err)
	}
	if err := syncer.HandleLocalChange(
		context.Background(),
		"intro-agent.md",
		fsnotify.Write,
	); err != nil {
		t.Fatalf("handle local update failed: %v", err)
	}
	assertLocalFileContent(t, localPath, "# Updated")
	logData3, err := os.ReadFile(denialLogPath)
	if err != nil {
		t.Fatalf("read denial log (3rd) failed: %v", err)
	}
	denialLines := strings.Count(string(logData3), "WRITE_DENIED /notion/intro-agent.md")
	if denialLines < 2 {
		t.Fatalf("expected a second WRITE_DENIED entry after file edit, got: %q", string(logData3))
	}
}

func TestReadonlyRevertOnDelete(t *testing.T) {
	disableWebSocket := false
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_readonly_delete", "MountSync", []string{"relayfile:fs:read:/readonly/notes.md"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	server := newMockMountsyncServer(t, map[string]RemoteFile{
		"/notion/readonly/notes.md": {
			Path:        "/notion/readonly/notes.md",
			Revision:    "rev_1",
			ContentType: "text/markdown",
			Content:     "# readonly",
		},
	}, nil, nil)
	defer server.Close()

	client := NewHTTPClient(server.URL, token, server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_readonly_delete",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull failed: %v", err)
	}

	localPath := filepath.Join(localDir, "readonly", "notes.md")
	if err := os.Remove(localPath); err != nil {
		t.Fatalf("delete local file failed: %v", err)
	}
	if err := syncer.HandleLocalChange(context.Background(), filepath.ToSlash(filepath.Join("readonly", "notes.md")), fsnotify.Remove); err != nil {
		t.Fatalf("handle local delete failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("post-delete sync failed: %v", err)
	}

	assertLocalFileContent(t, localPath, "# readonly")
}

func TestFsnotifyTriggersRevert(t *testing.T) {
	disableWebSocket := false
	token := mustMountsyncTestJWT(t, "dev-secret", "ws_readonly_fsnotify", "MountSync", []string{"relayfile:fs:read:/readonly/notes.md"}, time.Now().Add(time.Hour))
	localDir := t.TempDir()
	server := newMockMountsyncServer(t, map[string]RemoteFile{
		"/notion/readonly/notes.md": {
			Path:        "/notion/readonly/notes.md",
			Revision:    "rev_1",
			ContentType: "text/markdown",
			Content:     "# readonly",
		},
	}, nil, nil)
	defer server.Close()

	client := NewHTTPClient(server.URL, token, server.Client())
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_readonly_fsnotify",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		WebSocket:   &disableWebSocket,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial pull failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	fwErr := make(chan error, 4)
	watcher, err := NewFileWatcher(localDir, func(relativePath string, op fsnotify.Op) {
		if err := syncer.HandleLocalChange(context.Background(), relativePath, op); err != nil {
			select {
			case fwErr <- err:
			default:
			}
		}
	})
	if err != nil {
		t.Fatalf("new watcher failed: %v", err)
	}
	if err := watcher.Start(ctx); err != nil {
		t.Fatalf("start watcher failed: %v", err)
	}
	t.Cleanup(func() {
		_ = watcher.Close()
	})

	localPath := filepath.Join(localDir, "readonly", "notes.md")
	if err := os.Chmod(localPath, 0o644); err != nil {
		t.Fatalf("chmod writable before modify failed: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("# tampered"), 0o644); err != nil {
		t.Fatalf("modify local file failed: %v", err)
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case <-fwErr:
			t.Fatal("watcher callback returned error during revert")
		default:
		}
		data, readErr := os.ReadFile(localPath)
		if readErr != nil {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		if string(data) == "# readonly" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	assertLocalFileContent(t, localPath, "# readonly")
	mode, err := os.Stat(localPath)
	if err != nil {
		t.Fatalf("stat local file failed: %v", err)
	}
	if mode.Mode().Perm() != 0o444 {
		t.Fatalf("expected reverted readonly file mode 0444, got %o", mode.Mode().Perm())
	}
}

func TestRemoteToLocalAndLocalToRemotePath(t *testing.T) {
	localRoot := filepath.Join("tmp", "mirror")
	localPath, err := remoteToLocalPath(localRoot, "/notion", "/notion/Folder/File.md")
	if err != nil {
		t.Fatalf("remoteToLocalPath failed: %v", err)
	}
	if !strings.HasSuffix(filepath.ToSlash(localPath), "tmp/mirror/Folder/File.md") {
		t.Fatalf("unexpected local path mapping: %s", filepath.ToSlash(localPath))
	}

	remotePath, err := localToRemotePath(localRoot, "/notion", filepath.Join(localRoot, "Folder", "File.md"))
	if err != nil {
		t.Fatalf("localToRemotePath failed: %v", err)
	}
	if remotePath != "/notion/Folder/File.md" {
		t.Fatalf("unexpected remote path mapping: %s", remotePath)
	}
}

func TestApplyRemoteFile_IndexAndLayoutFiles(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_index_layout",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	indexBody := "{\n  \"title\": \"Caf\\u00e9 \\u2615\",\n  \"rows\": [\n    {\"title\": \"Alpha\", \"file\": \"alpha__page-1.md\"}\n  ]\n}\n"
	layoutBody := "# notion layout\n\nRead `_index.json` first.\n"

	if err := syncer.applyRemoteFile("/notion/pages/_index.json", RemoteFile{
		Path:        "/notion/pages/_index.json",
		Revision:    "rev_index",
		ContentType: "application/json",
		Content:     indexBody,
	}, nil); err != nil {
		t.Fatalf("applyRemoteFile(_index.json) failed: %v", err)
	}
	if err := syncer.applyRemoteFile("/notion/.layout.md", RemoteFile{
		Path:        "/notion/.layout.md",
		Revision:    "rev_layout",
		ContentType: "text/markdown",
		Content:     layoutBody,
	}, nil); err != nil {
		t.Fatalf("applyRemoteFile(.layout.md) failed: %v", err)
	}

	indexPath := filepath.Join(localDir, "notion", "pages", "_index.json")
	layoutPath := filepath.Join(localDir, "notion", ".layout.md")
	indexBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read %s failed: %v", indexPath, err)
	}
	layoutBytes, err := os.ReadFile(layoutPath)
	if err != nil {
		t.Fatalf("read %s failed: %v", layoutPath, err)
	}
	if string(indexBytes) != indexBody {
		t.Fatalf("_index.json content mismatch: got %q, want %q", string(indexBytes), indexBody)
	}
	if string(layoutBytes) != layoutBody {
		t.Fatalf(".layout.md content mismatch: got %q, want %q", string(layoutBytes), layoutBody)
	}
	if got, want := hashBytes(indexBytes), hashBytes([]byte(indexBody)); got != want {
		t.Fatalf("_index.json hash = %s, want %s", got, want)
	}
	if got, want := hashBytes(layoutBytes), hashBytes([]byte(layoutBody)); got != want {
		t.Fatalf(".layout.md hash = %s, want %s", got, want)
	}
	if info, err := os.Stat(filepath.Join(localDir, "notion", "pages")); err != nil {
		t.Fatalf("stat notion/pages failed: %v", err)
	} else if !info.IsDir() {
		t.Fatalf("expected notion/pages to be a directory")
	}
}

// TestApplyRemoteFile_QuarantinesPathCollision pins the resilience fix for the
// Slack-adapter file/dir collision: a thread reply emitted as a leaf file
// `replies/<ts>.json` whose children are also nested under a directory at the
// same stem. The child cannot be materialized (its parent is a regular file →
// ENOTDIR), but that single path must NOT fail the apply — it is quarantined so
// the sync cycle completes and bootstrap can finish. Before the fix this
// returned ENOTDIR, which aborted every cycle and wedged the mount forever.
func TestApplyRemoteFile_QuarantinesPathCollision(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_path_collision",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	// The reply leaf applies fine as a regular file.
	leaf := "/slack/channels/C1/threads/T1/replies/1780911014_625209.json"
	if err := syncer.applyRemoteFile(leaf, RemoteFile{
		Path:        leaf,
		Revision:    "rev_leaf",
		ContentType: "application/json",
		Content:     "{\"text\":\"reply\"}\n",
	}, nil); err != nil {
		t.Fatalf("applyRemoteFile(leaf) failed: %v", err)
	}

	// A child UNDER the leaf forces mkdir of a path whose parent is a regular
	// file. With the fix this is quarantined (nil error), not propagated.
	child := leaf + "/reactions/tada--U1.json"
	if err := syncer.applyRemoteFile(child, RemoteFile{
		Path:        child,
		Revision:    "rev_child",
		ContentType: "application/json",
		Content:     "{\"emoji\":\"tada\"}\n",
	}, nil); err != nil {
		t.Fatalf("applyRemoteFile(child) should quarantine the collision, got error: %v", err)
	}

	// The collision counter advanced, the leaf is intact, and the colliding
	// child was not (and cannot be) materialized.
	if got := syncer.state.Counters.PathCollisionQuarantined; got == 0 {
		t.Fatalf("expected PathCollisionQuarantined > 0, got %d", got)
	}
	leafLocal := filepath.Join(localDir, "slack", "channels", "C1", "threads", "T1", "replies", "1780911014_625209.json")
	if info, err := os.Stat(leafLocal); err != nil {
		t.Fatalf("stat leaf failed: %v", err)
	} else if info.IsDir() {
		t.Fatalf("expected reply leaf to be a regular file, got directory")
	}
	if _, ok := syncer.state.Files[child]; ok {
		t.Fatalf("quarantined child must not be recorded as a tracked file")
	}

	// The inverse collision is also non-fatal: a remote file targets a local
	// path that already exists as a directory.
	dirRemotePath := "/slack/channels/C1/threads/T1/replies"
	if err := syncer.applyRemoteFile(dirRemotePath, RemoteFile{
		Path:        dirRemotePath,
		Revision:    "rev_dir_collision",
		ContentType: "application/json",
		Content:     "{\"kind\":\"file\"}\n",
	}, nil); err != nil {
		t.Fatalf("applyRemoteFile(directory target) should quarantine the collision, got error: %v", err)
	}
	if got := syncer.state.Counters.PathCollisionQuarantined; got < 2 {
		t.Fatalf("expected both path collisions to be counted, got %d", got)
	}
	if info, err := os.Stat(filepath.Join(localDir, "slack", "channels", "C1", "threads", "T1", "replies")); err != nil {
		t.Fatalf("stat replies directory failed: %v", err)
	} else if !info.IsDir() {
		t.Fatalf("expected replies path to remain a directory")
	}

	// Re-applying the SAME colliding path counts each occurrence (cumulative,
	// like the other guard counters) but is logged only once — so a persistent
	// collision doesn't spam the log every cycle.
	countBefore := syncer.state.Counters.PathCollisionQuarantined
	distinctBefore := len(syncer.quarantinedPaths)
	if err := syncer.applyRemoteFile(child, RemoteFile{
		Path:        child,
		Revision:    "rev_child_again",
		ContentType: "application/json",
		Content:     "{\"emoji\":\"tada\"}\n",
	}, nil); err != nil {
		t.Fatalf("re-applying the colliding child should still quarantine, got error: %v", err)
	}
	if got := syncer.state.Counters.PathCollisionQuarantined; got != countBefore+1 {
		t.Fatalf("counter should increment per occurrence: got %d, want %d", got, countBefore+1)
	}
	if got := len(syncer.quarantinedPaths); got != distinctBefore {
		t.Fatalf("distinct quarantined paths should not grow on a repeat: got %d, want %d", got, distinctBefore)
	}
}

func TestApplyRemoteFileQuarantinesAncestorSwapDuringLocalRead(t *testing.T) {
	localDir := t.TempDir()
	parent := filepath.Join(localDir, "parent")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatalf("create parent fixture: %v", err)
	}
	localPath := filepath.Join(parent, "child.txt")
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_remote_apply_ancestor_swap",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	syncer.readLocalSnapshotFn = func(path string, includeContent bool) (localSnapshot, error) {
		if path != localPath || !includeContent {
			return readLocalSnapshot(path, includeContent)
		}
		if removeErr := os.Remove(parent); removeErr != nil {
			t.Fatalf("remove parent during read: %v", removeErr)
		}
		if writeErr := os.WriteFile(parent, []byte("replacement"), 0o644); writeErr != nil {
			t.Fatalf("replace parent during read: %v", writeErr)
		}
		return localSnapshot{}, syscall.ENOTDIR
	}

	remotePath := "/parent/child.txt"
	if err := syncer.applyRemoteFile(remotePath, RemoteFile{
		Path: remotePath, Revision: "rev_1", Type: remoteTypeFile, Mode: 0o644, Content: "remote",
	}, nil); err != nil {
		t.Fatalf("ancestor swap should quarantine, got: %v", err)
	}
	if got := syncer.state.Counters.PathCollisionQuarantined; got != 1 {
		t.Fatalf("path collisions quarantined = %d, want 1", got)
	}
	if info, statErr := os.Stat(parent); statErr != nil || !info.Mode().IsRegular() {
		t.Fatalf("replacement ancestor changed: info=%v err=%v", info, statErr)
	}
	if _, tracked := syncer.state.Files[remotePath]; tracked {
		t.Fatal("quarantined descendant was recorded as materialized")
	}
}

func TestApplyRemoteFile_NestedIndexAndLayout(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_nested_indexes",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	cases := []struct {
		remotePath string
		revision   string
		content    string
	}{
		{
			remotePath: "/linear/issues/_index.json",
			revision:   "rev_linear",
			content:    "{\n  \"rows\": [{\"title\": \"Bug 106\", \"file\": \"bug-106__issue-1.md\"}]\n}\n",
		},
		{
			remotePath: "/github/repos/_index.json",
			revision:   "rev_github",
			content:    "{\n  \"rows\": [{\"title\": \"relayfile\", \"file\": \"relayfile__repo-1.md\"}]\n}\n",
		},
	}

	for _, tc := range cases {
		if err := syncer.applyRemoteFile(tc.remotePath, RemoteFile{
			Path:        tc.remotePath,
			Revision:    tc.revision,
			ContentType: "application/json",
			Content:     tc.content,
		}, nil); err != nil {
			t.Fatalf("applyRemoteFile(%s) failed: %v", tc.remotePath, err)
		}
		localPath := filepath.Join(localDir, filepath.FromSlash(strings.TrimPrefix(tc.remotePath, "/")))
		data, err := os.ReadFile(localPath)
		if err != nil {
			t.Fatalf("read %s failed: %v", localPath, err)
		}
		if string(data) != tc.content {
			t.Fatalf("%s content mismatch: got %q, want %q", localPath, string(data), tc.content)
		}
		if got, want := hashBytes(data), hashBytes([]byte(tc.content)); got != want {
			t.Fatalf("%s hash = %s, want %s", localPath, got, want)
		}
		if info, err := os.Stat(filepath.Dir(localPath)); err != nil {
			t.Fatalf("stat %s failed: %v", filepath.Dir(localPath), err)
		} else if !info.IsDir() {
			t.Fatalf("expected %s to be a directory", filepath.Dir(localPath))
		}
	}
}

func TestApplyRemoteSnapshot_PreservesNestedLayoutDotfiles(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_snapshot_layout",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	remoteFiles := map[string]RemoteFile{
		"/notion/.layout.md": {
			Path:        "/notion/.layout.md",
			Revision:    "rev_snapshot_layout",
			ContentType: "text/markdown",
			Content:     "# snapshot layout\n",
		},
		"/notion/pages/_index.json": {
			Path:        "/notion/pages/_index.json",
			Revision:    "rev_snapshot_index",
			ContentType: "application/json",
			Content:     "{\n  \"rows\": []\n}\n",
		},
	}
	if err := syncer.applyRemoteSnapshot(remoteFiles, nil); err != nil {
		t.Fatalf("applyRemoteSnapshot failed: %v", err)
	}

	assertLocalFileContent(t, filepath.Join(localDir, "notion", ".layout.md"), "# snapshot layout\n")
	assertLocalFileContent(t, filepath.Join(localDir, "notion", "pages", "_index.json"), "{\n  \"rows\": []\n}\n")
}

func TestApplyRemoteSnapshot_MaterializesProviderLayouts(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	registrar := &fakeProviderLayoutRegistrar{}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID:             "ws_snapshot_provider_layouts",
		RemoteRoot:              "/",
		LocalRoot:               localDir,
		ProviderLayoutRegistrar: registrar,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	remoteFiles := map[string]RemoteFile{
		"/linear/issues/AGE-16__issue-1.json": {
			Path:        "/linear/issues/AGE-16__issue-1.json",
			Revision:    "rev_linear_issue",
			ContentType: "application/json",
			Content:     `{"identifier":"AGE-16"}`,
		},
		"/linear/issues/by-state/open/AGE-16__issue-1.json": {
			Path:        "/linear/issues/by-state/open/AGE-16__issue-1.json",
			Revision:    "rev_linear_alias",
			ContentType: "application/json",
			Content:     `{"identifier":"AGE-16"}`,
		},
		"/notion/pages/page-1.md": {
			Path:        "/notion/pages/page-1.md",
			Revision:    "rev_notion_page",
			ContentType: "text/markdown",
			Content:     "# Page",
		},
		"/github/repos/octocat/hello-world/README.md": {
			Path:        "/github/repos/octocat/hello-world/README.md",
			Revision:    "rev_github_readme",
			ContentType: "text/markdown",
			Content:     "# hello-world",
		},
		"/digests/yesterday.md": {
			Path:        "/digests/yesterday.md",
			Revision:    "rev_digest",
			ContentType: "text/markdown",
			Content:     "_no activity_",
		},
		"/.skills/activity-summary.md": {
			Path:        "/.skills/activity-summary.md",
			Revision:    "rev_activity_summary",
			ContentType: "text/markdown",
			Content:     "# activity-summary\n",
		},
		"/.relay/dead-letter/payload.json": {
			Path:        "/.relay/dead-letter/payload.json",
			Revision:    "rev_dead",
			ContentType: "application/json",
			Content:     `{}`,
		},
	}

	if err := syncer.applyRemoteSnapshot(remoteFiles, nil); err != nil {
		t.Fatalf("applyRemoteSnapshot failed: %v", err)
	}

	if got, want := registrar.calls, []string{"github", "linear", "notion"}; !slices.Equal(got, want) {
		t.Fatalf("registered providers = %#v, want %#v", got, want)
	}
	if got, want := registrar.manifest["linear"].Resources, []string{"issues"}; !slices.Equal(got, want) {
		t.Fatalf("linear resources = %#v, want %#v", got, want)
	}
	if got, want := registrar.manifest["github"].Resources, []string{"repos"}; !slices.Equal(got, want) {
		t.Fatalf("github resources = %#v, want %#v", got, want)
	}
	if got, want := registrar.manifest["notion"].Resources, []string{"pages"}; !slices.Equal(got, want) {
		t.Fatalf("notion resources = %#v, want %#v", got, want)
	}
	if got, want := registrar.manifest["linear"].AliasSegments, []string{"by-state"}; !slices.Equal(got, want) {
		t.Fatalf("alias segments = %#v, want %#v", got, want)
	}
	if slices.Contains(registrar.manifest["linear"].AliasSegments, "by-edited") {
		t.Fatalf("linear canonical layout unexpectedly advertised by-edited: %#v", registrar.manifest["linear"].AliasSegments)
	}
	if _, ok := registrar.manifest["digests"]; ok {
		t.Fatalf("reserved digests root should not be registered as a provider")
	}
	if _, ok := registrar.manifest[".relay"]; ok {
		t.Fatalf("reserved .relay root should not be registered as a provider")
	}
	if _, ok := registrar.manifest[".skills"]; ok {
		t.Fatalf("reserved .skills root should not be registered as a provider")
	}
	if _, err := os.Stat(filepath.Join(localDir, "linear", ".layout.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("provider layout registration should not write a disk .layout.md, stat err=%v", err)
	}
}

func TestApplyRemoteSnapshot_ProviderLayoutDoesNotAdvertiseAliasesForCanonicalFiles(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	registrar := &fakeProviderLayoutRegistrar{}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID:             "ws_snapshot_provider_layouts_no_by_edited",
		RemoteRoot:              "/",
		LocalRoot:               localDir,
		ProviderLayoutRegistrar: registrar,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.applyRemoteSnapshot(map[string]RemoteFile{
		"/linear/issues/AGE-16__issue-1.json": {
			Path:        "/linear/issues/AGE-16__issue-1.json",
			Revision:    "rev_linear_issue",
			ContentType: "application/json",
			Content:     `{"identifier":"AGE-16"}`,
		},
	}, nil); err != nil {
		t.Fatalf("applyRemoteSnapshot failed: %v", err)
	}

	manifest, ok := registrar.manifest["linear"]
	if !ok {
		t.Fatalf("expected linear provider layout to be registered")
	}
	if got, want := manifest.Resources, []string{"issues"}; !slices.Equal(got, want) {
		t.Fatalf("linear resources = %#v, want %#v", got, want)
	}
	if len(manifest.AliasSegments) != 0 {
		t.Fatalf("canonical-only provider layout advertised aliases: %#v", manifest.AliasSegments)
	}
}

func TestApplyRemoteSnapshot_ProviderLayoutAdvertisesOnlyObservedAliasesForProvider(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	registrar := &fakeProviderLayoutRegistrar{}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID:             "ws_snapshot_provider_layouts_observed_by_edited",
		RemoteRoot:              "/",
		LocalRoot:               localDir,
		ProviderLayoutRegistrar: registrar,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.applyRemoteSnapshot(map[string]RemoteFile{
		"/linear/issues/by-id/AGE-16.json": {
			Path:        "/linear/issues/by-id/AGE-16.json",
			Revision:    "rev_linear_by_id",
			ContentType: "application/json",
			Content:     `{"identifier":"AGE-16"}`,
		},
		"/linear/issues/by-state/open/AGE-16__issue-1.json": {
			Path:        "/linear/issues/by-state/open/AGE-16__issue-1.json",
			Revision:    "rev_linear_by_state",
			ContentType: "application/json",
			Content:     `{"identifier":"AGE-16"}`,
		},
		"/notion/pages/by-edited/2026-05-12/page-123__123.json": {
			Path:        "/notion/pages/by-edited/2026-05-12/page-123__123.json",
			Revision:    "rev_notion_by_edited",
			ContentType: "application/json",
			Content:     `{"id":"123"}`,
		},
		"/notion/pages/by-title/Roadmap.json": {
			Path:        "/notion/pages/by-title/Roadmap.json",
			Revision:    "rev_notion_by_title",
			ContentType: "application/json",
			Content:     `{"id":"roadmap"}`,
		},
		"/github/repos/by-name/octocat__hello-world.json": {
			Path:        "/github/repos/by-name/octocat__hello-world.json",
			Revision:    "rev_github_by_name",
			ContentType: "application/json",
			Content:     `{"name":"hello-world"}`,
		},
	}, nil); err != nil {
		t.Fatalf("applyRemoteSnapshot failed: %v", err)
	}

	linearManifest, ok := registrar.manifest["linear"]
	if !ok {
		t.Fatalf("expected linear provider layout to be registered")
	}
	if got, want := linearManifest.AliasSegments, []string{"by-id", "by-state"}; !slices.Equal(got, want) {
		t.Fatalf("linear aliases = %#v, want %#v", got, want)
	}

	notionManifest, ok := registrar.manifest["notion"]
	if !ok {
		t.Fatalf("expected notion provider layout to be registered")
	}
	if got, want := notionManifest.Resources, []string{"pages"}; !slices.Equal(got, want) {
		t.Fatalf("notion resources = %#v, want %#v", got, want)
	}
	if got, want := notionManifest.AliasSegments, []string{"by-edited", "by-title"}; !slices.Equal(got, want) {
		t.Fatalf("notion aliases = %#v, want %#v", got, want)
	}

	githubManifest, ok := registrar.manifest["github"]
	if !ok {
		t.Fatalf("expected github provider layout to be registered")
	}
	if got, want := githubManifest.AliasSegments, []string{"by-name"}; !slices.Equal(got, want) {
		t.Fatalf("github aliases = %#v, want %#v", got, want)
	}
}

func TestApplyRemoteSnapshot_RemoteLayoutPassthroughStillRegistersProviderLayout(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	registrar := &fakeProviderLayoutRegistrar{}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID:             "ws_snapshot_layout_passthrough",
		RemoteRoot:              "/",
		LocalRoot:               localDir,
		ProviderLayoutRegistrar: registrar,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	remoteFiles := map[string]RemoteFile{
		"/notion/.layout.md": {
			Path:        "/notion/.layout.md",
			Revision:    "rev_snapshot_layout",
			ContentType: "text/markdown",
			Content:     "# remote-authored\n",
		},
		"/notion/pages/page-1.md": {
			Path:        "/notion/pages/page-1.md",
			Revision:    "rev_page",
			ContentType: "text/markdown",
			Content:     "# Page",
		},
	}
	if err := syncer.applyRemoteSnapshot(remoteFiles, nil); err != nil {
		t.Fatalf("applyRemoteSnapshot failed: %v", err)
	}

	assertLocalFileContent(t, filepath.Join(localDir, "notion", ".layout.md"), "# remote-authored\n")
	manifest, ok := registrar.manifest["notion"]
	if !ok {
		t.Fatalf("expected notion provider layout to be registered")
	}
	if got, want := manifest.Resources, []string{"pages"}; !slices.Equal(got, want) {
		t.Fatalf("notion resources = %#v, want %#v", got, want)
	}
}

func TestApplyRemoteSnapshot_ProviderLayoutsNoRegistrarNoOp(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_snapshot_provider_layouts_no_registrar",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.applyRemoteSnapshot(map[string]RemoteFile{
		"/linear/issues/AGE-16__issue-1.json": {
			Path:        "/linear/issues/AGE-16__issue-1.json",
			Revision:    "rev_linear_issue",
			ContentType: "application/json",
			Content:     `{"identifier":"AGE-16"}`,
		},
	}, nil); err != nil {
		t.Fatalf("applyRemoteSnapshot without registrar failed: %v", err)
	}
}

func TestApplyRemoteSnapshot_ProviderLayoutsSkipReservedRoots(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	registrar := &fakeProviderLayoutRegistrar{}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID:             "ws_snapshot_provider_layouts_reserved",
		RemoteRoot:              "/",
		LocalRoot:               localDir,
		ProviderLayoutRegistrar: registrar,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.applyRemoteSnapshot(map[string]RemoteFile{
		"/.relay/dead-letter/payload.json": {
			Path:        "/.relay/dead-letter/payload.json",
			Revision:    "rev_dead_letter",
			ContentType: "application/json",
			Content:     `{}`,
		},
		"/digests/yesterday.md": {
			Path:        "/digests/yesterday.md",
			Revision:    "rev_digest",
			ContentType: "text/markdown",
			Content:     "_no activity_",
		},
		"/.skills/activity-summary.md": {
			Path:        "/.skills/activity-summary.md",
			Revision:    "rev_activity_summary",
			ContentType: "text/markdown",
			Content:     "# activity-summary\n",
		},
		"/_index.json": {
			Path:        "/_index.json",
			Revision:    "rev_index",
			ContentType: "application/json",
			Content:     `{"rows":[]}`,
		},
		"/LAYOUT.md": {
			Path:        "/LAYOUT.md",
			Revision:    "rev_layout",
			ContentType: "text/markdown",
			Content:     "# Layout\n",
		},
		"/.relayfile-mount-state.json": {
			Path:        "/.relayfile-mount-state.json",
			Revision:    "rev_state",
			ContentType: "application/json",
			Content:     `{}`,
		},
	}, nil); err != nil {
		t.Fatalf("applyRemoteSnapshot failed: %v", err)
	}

	if len(registrar.calls) != 0 {
		t.Fatalf("reserved roots registered provider layouts: %#v", registrar.calls)
	}
}

func TestApplyRemoteSnapshot_ProviderLayoutsUseNonRootProvider(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	registrar := &fakeProviderLayoutRegistrar{}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID:             "ws_snapshot_provider_layouts_subroot",
		RemoteRoot:              "/notion",
		LocalRoot:               localDir,
		ProviderLayoutRegistrar: registrar,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.applyRemoteSnapshot(map[string]RemoteFile{
		"/notion/pages/page-1.md": {
			Path:        "/notion/pages/page-1.md",
			Revision:    "rev_page",
			ContentType: "text/markdown",
			Content:     "# Page",
		},
	}, nil); err != nil {
		t.Fatalf("applyRemoteSnapshot failed: %v", err)
	}

	if got, want := registrar.calls, []string{"notion"}; !slices.Equal(got, want) {
		t.Fatalf("registered providers = %#v, want %#v", got, want)
	}
	if got, want := registrar.manifest["notion"].Resources, []string{"pages"}; !slices.Equal(got, want) {
		t.Fatalf("notion resources = %#v, want %#v", got, want)
	}
	if _, ok := registrar.manifest["pages"]; ok {
		t.Fatalf("remote root child should not be registered as a provider")
	}
}

func TestProviderLayoutPartsUsesResourceFromNonRootRemoteRoot(t *testing.T) {
	provider, resource, ok := providerLayoutParts("/github/repos", "/github/repos/octocat/hello-world/README.md")
	if !ok {
		t.Fatalf("expected provider layout parts")
	}
	if provider != "github" {
		t.Fatalf("provider = %q, want github", provider)
	}
	if resource != "repos" {
		t.Fatalf("resource = %q, want repos", resource)
	}
}

func TestProviderLayoutPartsKeepsResourceForByEditedAliases(t *testing.T) {
	provider, resource, ok := providerLayoutParts("/", "/notion/pages/by-edited/2026-05-12/page-123__123.json")
	if !ok {
		t.Fatalf("expected provider layout parts")
	}
	if provider != "notion" {
		t.Fatalf("provider = %q, want notion", provider)
	}
	if resource != "pages" {
		t.Fatalf("resource = %q, want pages", resource)
	}
}

func TestApplyWebSocketEvent_PreservesNestedLayoutDotfiles(t *testing.T) {
	t.Parallel()

	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/.layout.md": {
				Path:        "/notion/.layout.md",
				Revision:    "rev_ws_layout",
				ContentType: "text/markdown",
				Content:     "# websocket layout\n",
			},
		},
	}

	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_event_layout",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.applyWebSocketEvent(context.Background(), websocketEvent{
		Type:      "file.updated",
		Path:      "/notion/.layout.md",
		Timestamp: "2026-05-09T00:00:00Z",
	}); err != nil {
		t.Fatalf("applyWebSocketEvent failed: %v", err)
	}

	assertLocalFileContent(t, filepath.Join(localDir, "notion", ".layout.md"), "# websocket layout\n")
	if client.readFileCalls != 1 {
		t.Fatalf("expected websocket layout update to perform one ReadFile, got %d", client.readFileCalls)
	}
	if strings.TrimSpace(syncer.state.LastSuccessfulReconcileAt) == "" {
		t.Fatalf("expected websocket apply to mark sync success")
	}
	if syncer.state.LastError != nil {
		t.Fatalf("expected websocket apply to clear last error, got %#v", syncer.state.LastError)
	}
	if got := syncer.state.LastEventAt; got != "2026-05-09T00:00:00Z" {
		t.Fatalf("expected websocket timestamp to be preserved, got %q", got)
	}
}

func TestApplyWebSocketEvent_DirectoryCreatedTriggersProviderLayout(t *testing.T) {
	t.Parallel()

	registrar := &fakeProviderLayoutRegistrar{}
	localDir := t.TempDir()
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID:             "ws_event_provider_layout",
		RemoteRoot:              "/",
		LocalRoot:               localDir,
		ProviderLayoutRegistrar: registrar,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.applyWebSocketEvent(context.Background(), websocketEvent{
		Type:      "directory.created",
		Path:      "/linear/",
		Timestamp: "2026-05-09T01:02:03Z",
	}); err != nil {
		t.Fatalf("applyWebSocketEvent failed: %v", err)
	}

	manifest, ok := registrar.manifest["linear"]
	if !ok {
		t.Fatalf("expected linear provider layout to be registered")
	}
	if manifest.Provider != "linear" {
		t.Fatalf("manifest provider = %q, want linear", manifest.Provider)
	}
	if len(manifest.Resources) != 0 {
		t.Fatalf("directory event manifest resources = %#v, want empty", manifest.Resources)
	}
	if strings.TrimSpace(syncer.state.LastSuccessfulReconcileAt) == "" {
		t.Fatalf("expected directory-created apply to mark sync success")
	}
	if got := syncer.state.LastEventAt; got != "2026-05-09T01:02:03Z" {
		t.Fatalf("expected websocket timestamp to be preserved, got %q", got)
	}
}

func TestScanLocalFilesIncludesSymlinkedDirectoriesAsLinks(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	targetDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(targetDir, "ignored.txt"), []byte("ignored"), 0o644); err != nil {
		t.Fatalf("seed target dir failed: %v", err)
	}
	if err := os.Symlink(targetDir, filepath.Join(localDir, "node_modules_link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "note.md"), []byte("# ok"), 0o644); err != nil {
		t.Fatalf("seed local file failed: %v", err)
	}

	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_scan_symlink_dir",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	files, err := syncer.scanLocalFiles()
	if err != nil {
		t.Fatalf("scanLocalFiles failed: %v", err)
	}
	if _, ok := files["/note.md"]; !ok {
		t.Fatalf("expected regular file to be scanned, got keys %#v", files)
	}
	if got := files["/note.md"]; len(got.RawContent) != 0 || got.WireContent != "" {
		t.Fatalf("expected scanLocalFiles to defer content reads, got raw=%d wire=%q", len(got.RawContent), got.WireContent)
	}
	link, ok := files["/node_modules_link"]
	if !ok {
		t.Fatalf("expected symlinked directory to be scanned as a link")
	}
	if link.Type != remoteTypeSymlink || link.Target != targetDir {
		t.Fatalf("symlink snapshot = type %q target %q, want link to %q", link.Type, link.Target, targetDir)
	}
}

func TestScanLocalFilesSkipsNestedMountRuntimeState(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	realPath := filepath.Join(localDir, "slack", "channels", "C123", "messages", "1780145510_376649.json")
	if err := os.MkdirAll(filepath.Dir(realPath), 0o755); err != nil {
		t.Fatalf("mkdir real message dir: %v", err)
	}
	if err := os.WriteFile(realPath, []byte(`{"text":"hello"}`), 0o644); err != nil {
		t.Fatalf("write real message: %v", err)
	}
	runtimePath := filepath.Join(localDir, "slack", "channels", "C123", "messages", ".relay", "state.json")
	if err := os.MkdirAll(filepath.Dir(runtimePath), 0o755); err != nil {
		t.Fatalf("mkdir nested .relay: %v", err)
	}
	if err := os.WriteFile(runtimePath, []byte(`{"pendingWriteback":200}`), 0o644); err != nil {
		t.Fatalf("write nested .relay state: %v", err)
	}

	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_scan_nested_relay",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	files, err := syncer.scanLocalFiles()
	if err != nil {
		t.Fatalf("scanLocalFiles failed: %v", err)
	}

	if _, ok := files["/slack/channels/C123/messages/1780145510_376649.json"]; !ok {
		t.Fatalf("expected real provider file to be scanned, got keys %#v", files)
	}
	if _, ok := files["/slack/channels/C123/messages/.relay/state.json"]; ok {
		t.Fatalf("nested .relay/state.json must not be scanned as provider content")
	}
}

func TestLowMemoryPublicStateOmitsPerFileDetails(t *testing.T) {
	t.Parallel()

	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "new.md"), []byte("# local"), 0o644); err != nil {
		t.Fatalf("seed local file failed: %v", err)
	}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_low_memory_public_state",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
		LowMemory:   boolPtr(true),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.Files["/tracked.md"] = trackedFile{
		Revision:    "rev_1",
		ContentType: "text/markdown",
		Hash:        hashString("# tracked"),
		Dirty:       true,
	}
	syncer.state.Files["/clean.md"] = trackedFile{
		Revision:    "rev_2",
		ContentType: "text/markdown",
		Hash:        hashString("# clean"),
	}

	if err := syncer.saveState(); err != nil {
		t.Fatalf("save state failed: %v", err)
	}

	state := readPublicState(t, localDir)
	if !state.LowMemory {
		t.Fatalf("expected public state to record low-memory mode")
	}
	if len(state.Files) != 0 {
		t.Fatalf("expected low-memory public state to omit per-file details, got %#v", state.Files)
	}
	if state.PendingWriteback != 1 {
		t.Fatalf("expected only tracked dirty file to count as pending, got %d", state.PendingWriteback)
	}
	if !state.States.HasPendingWriteback {
		t.Fatalf("expected dirty tracked file to keep pending writeback flag set")
	}
}

func TestInferProviderFromRoot(t *testing.T) {
	if got := inferProviderFromRoot("/notion"); got != "notion" {
		t.Fatalf("expected notion, got %q", got)
	}
	if got := inferProviderFromRoot("/custom/root"); got != "custom" {
		t.Fatalf("expected custom, got %q", got)
	}
	if got := inferProviderFromRoot("/"); got != "" {
		t.Fatalf("expected empty provider for root mount, got %q", got)
	}
}

func TestWriteFileAtomicReplacesExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "A.md")
	if err := os.WriteFile(path, []byte("# old"), 0o644); err != nil {
		t.Fatalf("seed file failed: %v", err)
	}
	if err := writeFileAtomic(path, []byte("# new"), 0o644); err != nil {
		t.Fatalf("atomic write failed: %v", err)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read updated file failed: %v", err)
	}
	if string(updated) != "# new" {
		t.Fatalf("expected updated content, got %q", string(updated))
	}
}

func TestWriteFileAtomicFailureLeavesOriginalContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "A.md")
	if err := os.WriteFile(path, []byte("# old"), 0o644); err != nil {
		t.Fatalf("seed file failed: %v", err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Skipf("chmod unsupported in this environment: %v", err)
	}
	defer func() {
		_ = os.Chmod(dir, 0o755)
	}()
	err := writeFileAtomic(path, []byte("# new"), 0o644)
	if err == nil {
		t.Skip("atomic write unexpectedly succeeded with read-only directory")
	}
	current, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("read file after failure failed: %v", readErr)
	}
	if string(current) != "# old" {
		t.Fatalf("expected original content to remain, got %q", string(current))
	}
}

// TestAtomicTempPatternHidesTempForDotPrefixedTarget pins the bug where
// writeFileAtomic produced a double-dot-prefixed temp pattern for a
// dot-prefixed target ("..relayfile-mount-state.json.tmp-*"). The
// watcher's exact-name skip missed those temps, so it raced its own
// state writes.
//
// The end-to-end TestWriteFileAtomicReplacesExistingFile above can't
// observe this regression because the temp file is already gone by the
// time the test reads the directory. Testing the pure pattern function
// directly keeps the assertion deterministic.
func TestAtomicTempPatternHidesTempForDotPrefixedTarget(t *testing.T) {
	cases := []struct {
		name string
		path string
		want string
	}{
		{
			name: "dot prefixed target uses single dot",
			path: "/x/.relayfile-mount-state.json",
			want: ".relayfile-mount-state.json.tmp-*",
		},
		{
			name: "regular file gets a leading dot to stay hidden",
			path: "/x/notes.md",
			want: ".notes.md.tmp-*",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := atomicTempPattern(tc.path)
			if strings.HasPrefix(got, "..") {
				t.Fatalf("temp pattern used a double-dot prefix: %q", got)
			}
			if got != tc.want {
				t.Fatalf("unexpected temp pattern: got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckpointAndSealDetectsConcurrentAppendBeforeIssuance(t *testing.T) {
	client := &fakeClient{}
	syncer, localPath := newManagedCheckpointSyncer(t, client)
	mutated := false
	syncer.checkpointTestHook = func(stage string) {
		if stage == "after-first-scan" && !mutated {
			mutated = true
			if err := os.WriteFile(localPath, []byte("turn one\nturn two\n"), 0o644); err != nil {
				t.Fatalf("concurrent append: %v", err)
			}
		}
	}
	_, err := syncer.CheckpointAndSeal(context.Background(), CheckpointAndSealOptions{SessionID: "thread-append", Generation: 1})
	if !errors.Is(err, ErrCheckpointConcurrentMutation) {
		t.Fatalf("checkpoint error = %v, want concurrent mutation", err)
	}
	if client.checkpointIssueCalls != 0 {
		t.Fatalf("server seal was issued before local stability: %d calls", client.checkpointIssueCalls)
	}
}

func TestCheckpointAndSealDetectsConcurrentAppendAfterIssuance(t *testing.T) {
	client := &fakeClient{}
	syncer, localPath := newManagedCheckpointSyncer(t, client)
	syncer.checkpointTestHook = func(stage string) {
		if stage == "after-issue" {
			if err := os.WriteFile(localPath, []byte("turn one\nlate append\n"), 0o644); err != nil {
				t.Fatalf("late concurrent append: %v", err)
			}
		}
	}
	_, err := syncer.CheckpointAndSeal(context.Background(), CheckpointAndSealOptions{SessionID: "thread-late", Generation: 2})
	if !errors.Is(err, ErrCheckpointConcurrentMutation) {
		t.Fatalf("checkpoint error = %v, want concurrent mutation", err)
	}
	if client.checkpointIssueCalls != 1 {
		t.Fatalf("server issue calls = %d, want 1", client.checkpointIssueCalls)
	}
}

func TestCheckpointAndSealHonorsDeadlineAndRemoteNonConvergence(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		client := &fakeClient{checkpointIssueFunc: func(ctx context.Context, _ string, _ CheckpointSealRequest) (CheckpointSeal, error) {
			<-ctx.Done()
			return CheckpointSeal{}, ctx.Err()
		}}
		syncer, _ := newManagedCheckpointSyncer(t, client)
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		started := time.Now()
		_, err := syncer.CheckpointAndSeal(ctx, CheckpointAndSealOptions{SessionID: "thread-timeout", Generation: 3})
		if !errors.Is(err, ErrCheckpointNonConverged) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline error = %v", err)
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("checkpoint ignored deadline: %s", elapsed)
		}
	})

	t.Run("server divergence", func(t *testing.T) {
		client := &fakeClient{checkpointIssueFunc: func(context.Context, string, CheckpointSealRequest) (CheckpointSeal, error) {
			return CheckpointSeal{}, &HTTPError{StatusCode: http.StatusConflict, Code: "checkpoint_diverged", Message: "server digest differs"}
		}}
		syncer, _ := newManagedCheckpointSyncer(t, client)
		_, err := syncer.CheckpointAndSeal(context.Background(), CheckpointAndSealOptions{SessionID: "thread-diverged", Generation: 4})
		if !errors.Is(err, ErrCheckpointNonConverged) || !strings.Contains(err.Error(), "checkpoint_diverged") {
			t.Fatalf("divergence error = %v", err)
		}
	})
}

func TestCheckpointAndSealRejectsUnmanagedOrMismatchedRoot(t *testing.T) {
	localRoot := t.TempDir()
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{WorkspaceID: "ws_unmanaged", RemoteRoot: "/sessions", LocalRoot: localRoot, StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("new unmanaged syncer: %v", err)
	}
	if _, err := syncer.CheckpointAndSeal(context.Background(), CheckpointAndSealOptions{SessionID: "thread-unmanaged", Generation: 1}); !errors.Is(err, ErrCheckpointUnmanagedRoot) {
		t.Fatalf("unmanaged root error = %v", err)
	}

	managed, _ := newManagedCheckpointSyncer(t, &fakeClient{})
	payload, err := os.ReadFile(managed.publicStatePath)
	if err != nil {
		t.Fatalf("read public state: %v", err)
	}
	var public map[string]any
	if err := json.Unmarshal(payload, &public); err != nil {
		t.Fatalf("decode public state: %v", err)
	}
	public["workspaceId"] = "ws_other"
	payload, err = json.Marshal(public)
	if err != nil {
		t.Fatalf("encode altered public state: %v", err)
	}
	if err := os.WriteFile(managed.publicStatePath, payload, 0o600); err != nil {
		t.Fatalf("write altered public state: %v", err)
	}
	if _, err := managed.CheckpointAndSeal(context.Background(), CheckpointAndSealOptions{SessionID: "thread-mismatch", Generation: 1}); !errors.Is(err, ErrCheckpointUnmanagedRoot) {
		t.Fatalf("mismatched root error = %v", err)
	}
}

func TestCheckpointAndSealReturnsBoundAuthoritativeSeal(t *testing.T) {
	client := &fakeClient{}
	syncer, _ := newManagedCheckpointSyncer(t, client)
	seal, err := syncer.CheckpointAndSeal(context.Background(), CheckpointAndSealOptions{SessionID: "thread-success", Generation: 9, TTLSeconds: 45})
	if err != nil {
		t.Fatalf("checkpoint and seal: %v", err)
	}
	if seal.WorkspaceID != "ws_checkpoint" || seal.Root != "/" || seal.SessionID != "thread-success" || seal.Generation != 9 || seal.SealToken == "" || !strings.HasPrefix(seal.Digest, "sha256:") {
		t.Fatalf("bound seal = %+v", seal)
	}
	if len(client.checkpointIssueRequests) != 1 || !checkpointSessionPattern.MatchString(client.checkpointIssueRequests[0].IssuanceIdempotencyKey) {
		t.Fatalf("checkpoint request lacks stable issuance identity: %+v", client.checkpointIssueRequests)
	}
	wantKey := checkpointIssuanceIdempotencyKey("ws_checkpoint", "/", "thread-success", 9, seal.Digest, 45)
	if client.checkpointIssueRequests[0].IssuanceIdempotencyKey != wantKey {
		t.Fatalf("issuance key = %q, want %q", client.checkpointIssueRequests[0].IssuanceIdempotencyKey, wantKey)
	}
}

func TestCheckpointAndSealRejectsInvalidIdentityBeforeDraining(t *testing.T) {
	client := &fakeClient{}
	syncer, _ := newManagedCheckpointSyncer(t, client)
	for name, options := range map[string]CheckpointAndSealOptions{
		"bad session":     {SessionID: "bad session", Generation: 1},
		"zero generation": {SessionID: "thread-valid"},
		"negative ttl":    {SessionID: "thread-valid", Generation: 1, TTLSeconds: -1},
		"oversize ttl":    {SessionID: "thread-valid", Generation: 1, TTLSeconds: 301},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := syncer.CheckpointAndSeal(context.Background(), options); !errors.Is(err, ErrCheckpointNonConverged) {
				t.Fatalf("invalid identity error = %v", err)
			}
		})
	}
	if client.checkpointIssueCalls != 0 || client.writeFileCalls != 0 || client.bulkWriteCalls != 0 {
		t.Fatalf("invalid input reached drain/server path: issue=%d write=%d bulk=%d", client.checkpointIssueCalls, client.writeFileCalls, client.bulkWriteCalls)
	}
}

func TestCheckpointAndHandbackRequireOpsReadBeforeDrain(t *testing.T) {
	client := &fakeClient{}
	syncer, _ := newManagedCheckpointSyncer(t, client)
	syncer.scopes = []string{"fs:read", "fs:write", "sync:trigger"}
	if _, err := syncer.CheckpointAndSeal(context.Background(), CheckpointAndSealOptions{SessionID: "thread-scope", Generation: 1}); !errors.Is(err, ErrCheckpointNonConverged) || !strings.Contains(err.Error(), "ops:read") {
		t.Fatalf("checkpoint scope error = %v", err)
	}
	receipt := consumedCheckpointReceiptForTest(t, syncer)
	if _, _, err := syncer.HandbackCheckpoint(context.Background(), receipt, "cutover-scope", "handback-scope"); !errors.Is(err, ErrCheckpointNonConverged) || !strings.Contains(err.Error(), "ops:read") {
		t.Fatalf("handback scope error = %v", err)
	}
	if client.checkpointIssueCalls != 0 || client.checkpointHandbackCalls != 0 || client.writeFileCalls != 0 || client.bulkWriteCalls != 0 {
		t.Fatalf("missing ops:read reached drain/server: %+v", client)
	}
}

func TestCheckpointAndSealRejectsNonQuiescentMountBeforeDrain(t *testing.T) {
	for name, mutate := range map[string]func(*Syncer){
		"active watcher": func(syncer *Syncer) {
			syncer.localWatcherActive = true
		},
		"incremental checkpoint": func(syncer *Syncer) {
			syncer.state.IncrementalCheckpoint = &incrementalCheckpoint{Cursor: "evt_1"}
			if err := syncer.saveStateWithoutLocalScan(); err != nil {
				t.Fatalf("persist incremental checkpoint: %v", err)
			}
		},
		"read not ready marker": func(syncer *Syncer) {
			syncer.state.IncrementalReadNotReadySince = map[string]string{"/transcript.jsonl": time.Now().UTC().Format(time.RFC3339Nano)}
			if err := syncer.saveStateWithoutLocalScan(); err != nil {
				t.Fatalf("persist read-not-ready marker: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := &fakeClient{}
			syncer, _ := newManagedCheckpointSyncer(t, client)
			mutate(syncer)
			_, err := syncer.CheckpointAndSeal(context.Background(), CheckpointAndSealOptions{SessionID: "thread-quiescence", Generation: 1})
			if !errors.Is(err, ErrCheckpointNonConverged) {
				t.Fatalf("non-quiescent checkpoint error = %v", err)
			}
			if client.checkpointIssueCalls != 0 || client.writeFileCalls != 0 || client.bulkWriteCalls != 0 {
				t.Fatalf("non-quiescent mount reached drain/server: issue=%d write=%d bulk=%d", client.checkpointIssueCalls, client.writeFileCalls, client.bulkWriteCalls)
			}
		})
	}
}

func TestCheckpointAndSealRejectsPreexistingConflictBeforeIssuance(t *testing.T) {
	client := &fakeClient{}
	syncer, _ := newManagedCheckpointSyncer(t, client)
	artifact := conflictArtifactPath(syncer.conflictsDir, "/transcript.jsonl", "rev_1")
	if err := os.MkdirAll(filepath.Dir(artifact), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifact, []byte("unresolved local conflict\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := syncer.CheckpointAndSeal(context.Background(), CheckpointAndSealOptions{SessionID: "thread-conflict", Generation: 1})
	if !errors.Is(err, ErrCheckpointNonConverged) || !strings.Contains(err.Error(), "conflicts=1") {
		t.Fatalf("pre-existing conflict error = %v", err)
	}
	if client.checkpointIssueCalls != 0 {
		t.Fatalf("server seal issued with pre-existing conflict: %d", client.checkpointIssueCalls)
	}
}

func TestHandbackCheckpointDrainsAndReturnsAuthoritativeRelease(t *testing.T) {
	client := &fakeClient{}
	syncer, _ := newManagedCheckpointSyncer(t, client)
	receipt := consumedCheckpointReceiptForTest(t, syncer)
	localDestinationWrite := filepath.Join(syncer.localRoot, "destination.txt")
	if err := os.WriteFile(localDestinationWrite, []byte("destination turn\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	proof, health, err := syncer.HandbackCheckpoint(context.Background(), receipt, "cutover-job-one", "handback-job-one")
	if err != nil {
		t.Fatalf("handback: %v", err)
	}
	if client.checkpointHandbackCalls != 2 || client.checkpointHandbackRequest.Phase != CheckpointHandbackPhaseCommit || client.writeFileCalls+client.bulkWriteCalls == 0 {
		t.Fatalf("handback calls=%d writes=%d bulkWrites=%d", client.checkpointHandbackCalls, client.writeFileCalls, client.bulkWriteCalls)
	}
	if proof.Status != "released" || proof.Digest != client.checkpointHandbackRequest.ExpectedDigest || !checkpointEventCursorPattern.MatchString(proof.EventCursor) || proof.SourceResumedAt != "" {
		t.Fatalf("handback proof=%+v request=%+v", proof, client.checkpointHandbackRequest)
	}
	if health != (CheckpointVerificationHealth{}) {
		t.Fatalf("handback health=%+v", health)
	}
}

func TestHandbackCheckpointAcceptsReleasedPrepareReplayAfterLostCommitResponse(t *testing.T) {
	client := &fakeClient{}
	syncer, _ := newManagedCheckpointSyncer(t, client)
	receipt := consumedCheckpointReceiptForTest(t, syncer)
	preparedAt := time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano)
	releasedAt := time.Now().UTC().Format(time.RFC3339Nano)
	client.checkpointHandbackProof = CheckpointSealOwnership{
		SealID: receipt.SealID, WorkspaceID: receipt.WorkspaceID, Root: receipt.Root,
		SessionID: receipt.SessionID, Generation: receipt.Generation, Status: "released",
		Digest: receipt.Digest, WorkspaceRevision: "rev_3", EventCursor: "evt_3",
		ConsumedAt: receipt.ConsumedAt, PreparedAt: preparedAt, ReleasedAt: releasedAt,
	}
	proof, health, err := syncer.HandbackCheckpoint(context.Background(), receipt, "cutover-lost-commit-response", "handback-lost-commit-response")
	if err != nil {
		t.Fatalf("recover released handback: %v", err)
	}
	if proof != client.checkpointHandbackProof || health != (CheckpointVerificationHealth{}) {
		t.Fatalf("released replay proof=%+v health=%+v", proof, health)
	}
	if client.checkpointHandbackCalls != 1 || client.checkpointHandbackRequest.Phase != CheckpointHandbackPhasePrepare {
		t.Fatalf("released replay calls=%d phase=%q", client.checkpointHandbackCalls, client.checkpointHandbackRequest.Phase)
	}
}

func TestHandbackCheckpointFailsBeforeReleaseOnMutationOrPendingHealth(t *testing.T) {
	t.Run("concurrent mutation", func(t *testing.T) {
		client := &fakeClient{}
		syncer, localPath := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		syncer.checkpointTestHook = func(stage string) {
			if stage == "handback-after-first-scan" {
				if err := os.WriteFile(localPath, []byte("late destination write\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, _, err := syncer.HandbackCheckpoint(context.Background(), receipt, "cutover-job-two", "handback-job-two"); !errors.Is(err, ErrCheckpointConcurrentMutation) {
			t.Fatalf("mutation error=%v", err)
		}
		if client.checkpointHandbackCalls != 0 {
			t.Fatalf("mutating handback reached server: %d", client.checkpointHandbackCalls)
		}
	})

	t.Run("mutation during prepare never commits release", func(t *testing.T) {
		client := &fakeClient{}
		syncer, localPath := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		syncer.checkpointTestHook = func(stage string) {
			if stage == "handback-after-prepare" {
				if err := os.WriteFile(localPath, []byte("callback append during prepare\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, _, err := syncer.HandbackCheckpoint(context.Background(), receipt, "cutover-job-prepare-race", "handback-job-prepare-race"); !errors.Is(err, ErrCheckpointConcurrentMutation) {
			t.Fatalf("prepare race error=%v", err)
		}
		if client.checkpointHandbackCalls != 1 || client.checkpointHandbackRequest.Phase != CheckpointHandbackPhasePrepare {
			t.Fatalf("unsafe handback calls=%d lastPhase=%q", client.checkpointHandbackCalls, client.checkpointHandbackRequest.Phase)
		}
	})

	t.Run("append inside commit callback releases remotely but fails fenced locally", func(t *testing.T) {
		client := &fakeClient{}
		syncer, localPath := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		preparedAt := time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano)
		releasedAt := time.Now().UTC().Format(time.RFC3339Nano)
		authoritativeDigest := ""
		released := false
		client.checkpointHandbackFunc = func(_ context.Context, workspaceID string, request CheckpointSealHandbackRequest) (CheckpointSealOwnership, error) {
			status := "prepared"
			proofReleasedAt := ""
			if authoritativeDigest == "" {
				authoritativeDigest = request.ExpectedDigest
			}
			if released {
				status = "released"
				proofReleasedAt = releasedAt
			} else if request.Phase == CheckpointHandbackPhaseCommit {
				file, err := os.OpenFile(localPath, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := file.WriteString("append during commit callback\n"); err != nil {
					_ = file.Close()
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
				released = true
				status = "released"
				proofReleasedAt = releasedAt
			}
			return CheckpointSealOwnership{
				SealID: request.SealID, WorkspaceID: workspaceID, Root: request.Root,
				SessionID: request.SessionID, Generation: request.Generation, Status: status,
				Digest: authoritativeDigest, WorkspaceRevision: "rev_3", EventCursor: "evt_3",
				ConsumedAt: request.ConsumedAt, PreparedAt: preparedAt, ReleasedAt: proofReleasedAt,
			}, nil
		}

		proof, _, err := syncer.HandbackCheckpoint(context.Background(), receipt, "cutover-job-commit-race", "handback-job-commit-race")
		if !errors.Is(err, ErrCheckpointConcurrentMutation) || proof != (CheckpointSealOwnership{}) || !released {
			t.Fatalf("commit append proof=%+v released=%v err=%v", proof, released, err)
		}
		if client.checkpointHandbackCalls != 2 || client.checkpointHandbackRequest.Phase != CheckpointHandbackPhaseCommit {
			t.Fatalf("commit append calls=%d lastPhase=%q", client.checkpointHandbackCalls, client.checkpointHandbackRequest.Phase)
		}

		// The same durable handback identity can be retried, but the released
		// server proof excludes the appended bytes. The retry must remain fenced
		// and must never attempt a second commit.
		if retryProof, _, retryErr := syncer.HandbackCheckpoint(context.Background(), receipt, "cutover-job-commit-race", "handback-job-commit-race"); !errors.Is(retryErr, ErrCheckpointNonConverged) || retryProof != (CheckpointSealOwnership{}) {
			t.Fatalf("commit append retry proof=%+v err=%v", retryProof, retryErr)
		}
		if client.checkpointHandbackCalls != 3 || client.checkpointHandbackRequest.Phase != CheckpointHandbackPhasePrepare {
			t.Fatalf("commit append retry calls=%d lastPhase=%q", client.checkpointHandbackCalls, client.checkpointHandbackRequest.Phase)
		}
	})

	t.Run("active watcher is not safe handback quiescence", func(t *testing.T) {
		client := &fakeClient{}
		syncer, _ := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		syncer.localWatcherActive = true
		if _, _, err := syncer.HandbackCheckpoint(context.Background(), receipt, "cutover-job-watcher", "handback-job-watcher"); !errors.Is(err, ErrCheckpointNonConverged) || !strings.Contains(err.Error(), "watcherless") {
			t.Fatalf("watcher quiescence error=%v", err)
		}
		if client.checkpointHandbackCalls != 0 {
			t.Fatalf("active watcher reached server: %d", client.checkpointHandbackCalls)
		}
	})

	t.Run("pre-existing conflict", func(t *testing.T) {
		client := &fakeClient{}
		syncer, _ := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		artifact := conflictArtifactPath(syncer.conflictsDir, "/transcript.jsonl", "rev_1")
		if err := os.MkdirAll(filepath.Dir(artifact), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(artifact, []byte("conflict\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, health, err := syncer.HandbackCheckpoint(context.Background(), receipt, "cutover-job-three", "handback-job-three")
		if !errors.Is(err, ErrCheckpointNonConverged) || health.Conflicts != 1 {
			t.Fatalf("conflict health=%+v err=%v", health, err)
		}
		if client.checkpointHandbackCalls != 0 {
			t.Fatalf("conflicted handback reached server: %d", client.checkpointHandbackCalls)
		}
	})
}

func TestCheckpointOwnershipEndToEndHandbackPreservesDestinationTurn(t *testing.T) {
	store := relayfile.NewStore()
	t.Cleanup(store.Close)
	workspaceID := "ws_checkpoint_handoff_e2e"
	if _, err := store.WriteFile(relayfile.WriteRequest{WorkspaceID: workspaceID, Path: "/seed.txt", IfMatch: "0", Content: "seed\n"}); err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(newMountsyncAPIHandler(t, store))
	defer api.Close()
	sourceToken := mustMountsyncTestJWT(t, "dev-secret", workspaceID, "local-source", []string{"fs:read", "fs:write", "sync:trigger", "ops:read"}, time.Now().Add(time.Hour))
	destinationPrincipal := "live-teleport-e2e-proof"
	destinationToken := mustMountsyncTestJWT(t, "dev-secret", workspaceID, destinationPrincipal, []string{"fs:read", "fs:write", "sync:trigger", "ops:read"}, time.Now().Add(time.Hour))
	sourceClient := NewHTTPClient(api.URL, sourceToken, api.Client())
	destinationClient := NewHTTPClient(api.URL, destinationToken, api.Client())

	newE2ESyncer := func(localRoot string, client *HTTPClient) *Syncer {
		syncer, err := NewSyncer(client, SyncerOptions{
			WorkspaceID: workspaceID, RemoteRoot: "/", LocalRoot: localRoot,
			StateDir: t.TempDir(), RootCtx: context.Background(), FullPullEvery: -1, WebSocket: boolPtr(false),
		})
		if err != nil {
			t.Fatalf("new syncer: %v", err)
		}
		if err := syncer.SyncOnce(context.Background()); err != nil {
			t.Fatalf("initial sync: %v", err)
		}
		return syncer
	}

	sourceRoot := t.TempDir()
	source := newE2ESyncer(sourceRoot, sourceClient)
	if err := os.WriteFile(filepath.Join(sourceRoot, "source-turn.txt"), []byte("source turn\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	issued, err := source.CheckpointAndSeal(context.Background(), CheckpointAndSealOptions{SessionID: "thread-e2e", Generation: 1})
	if err != nil {
		t.Fatalf("source checkpoint: %v", err)
	}
	consumerKey := "cutover-e2e-one"
	consumed, err := destinationClient.ConsumeCheckpointSeal(context.Background(), workspaceID, CheckpointSealConsumeRequest{
		SealToken: issued.SealToken, Root: "/", SessionID: issued.SessionID,
		Generation: issued.Generation, ConsumerIdempotencyKey: consumerKey,
	})
	if err != nil {
		t.Fatalf("destination consume: %v", err)
	}
	if consumed.SealToken != "" || consumed.ConsumedAt == "" {
		t.Fatalf("unsafe consumed receipt: %+v", consumed)
	}
	if _, err := sourceClient.ResumeCheckpointSeal(context.Background(), workspaceID, CheckpointSealResumeRequest{
		SealToken: issued.SealToken, Root: "/", SessionID: issued.SessionID,
		Generation: issued.Generation, ResumeIdempotencyKey: "source-resume-e2e",
	}); err == nil {
		t.Fatal("source resumed before destination handback")
	} else {
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || httpErr.Code != "checkpoint_handback_required" {
			t.Fatalf("premature source resume error = %v", err)
		}
	}

	destinationRoot := t.TempDir()
	destination := newE2ESyncer(destinationRoot, destinationClient)
	if _, err := destination.VerifyCheckpoint(context.Background(), consumed); err != nil {
		t.Fatalf("destination verify: %v", err)
	}
	if err := os.WriteFile(filepath.Join(destinationRoot, "destination-turn.txt"), []byte("destination turn\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	proof, health, err := destination.HandbackCheckpoint(context.Background(), consumed, consumerKey, "handback-e2e-one")
	if err != nil {
		t.Fatalf("destination handback: %v", err)
	}
	if proof.Status != "released" || proof.Digest == consumed.Digest || health != (CheckpointVerificationHealth{}) {
		t.Fatalf("handback proof=%+v health=%+v", proof, health)
	}
	resumed, err := sourceClient.ResumeCheckpointSeal(context.Background(), workspaceID, CheckpointSealResumeRequest{
		SealToken: issued.SealToken, Root: "/", SessionID: issued.SessionID,
		Generation: issued.Generation, ResumeIdempotencyKey: "source-resume-e2e",
	})
	if err != nil || resumed.Status != "source-resumed" || resumed.Digest != proof.Digest {
		t.Fatalf("source resume proof=%+v err=%v", resumed, err)
	}
	if _, statErr := os.Stat(filepath.Join(sourceRoot, "destination-turn.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("destination turn materialized before admission check: %v", statErr)
	}
	if _, err := source.VerifyCheckpointOwnership(context.Background(), resumed); !errors.Is(err, ErrCheckpointNonConverged) {
		t.Fatalf("source admitted before pulling destination turn: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sourceRoot, "destination-turn.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination turn materialized before source reconcile: %v", err)
	}
	source.forceFullReconcile = true
	if err := source.Reconcile(context.Background()); err != nil {
		t.Fatalf("source reconcile after handback: %v", err)
	}
	assertLocalFileContent(t, filepath.Join(sourceRoot, "destination-turn.txt"), "destination turn\n")
	if _, err := source.VerifyCheckpointOwnership(context.Background(), resumed); !errors.Is(err, ErrCheckpointNonConverged) {
		t.Fatalf("source admitted before durable event cursor caught up: %v", err)
	}
	if err := source.SyncOnce(context.Background()); err != nil {
		t.Fatalf("source incremental cursor catch-up after handback: %v", err)
	}
	admission, err := source.VerifyCheckpointOwnership(context.Background(), resumed)
	if err != nil || admission.Observed.Digest != resumed.Digest || admission.Observed.EventCursor != resumed.EventCursor || admission.Observed.WorkspaceRevision != resumed.WorkspaceRevision || admission.Health != (CheckpointVerificationHealth{}) {
		t.Fatalf("source admission=%+v err=%v", admission, err)
	}
	assertLocalFileContent(t, filepath.Join(sourceRoot, "source-turn.txt"), "source turn\n")
	assertLocalFileContent(t, filepath.Join(sourceRoot, "destination-turn.txt"), "destination turn\n")
}

func TestVerifyCheckpointRequiresLocalExactnessAndServerReattestation(t *testing.T) {
	t.Run("upstream cursor is opaque and server-attested", func(t *testing.T) {
		client := &fakeClient{}
		syncer, _ := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		receipt.EventCursor = "upstream:v1:linear:issue_123:2"
		client.checkpointVerifySeal = receipt
		syncer.state.EventsCursor = receipt.EventCursor
		if err := syncer.saveStateWithoutLocalScan(); err != nil {
			t.Fatal(err)
		}
		verification, err := syncer.VerifyCheckpoint(context.Background(), receipt)
		if err != nil {
			t.Fatalf("verify upstream cursor: %v", err)
		}
		if verification.Observed.EventCursor != receipt.EventCursor || client.checkpointVerifyCalls != 1 {
			t.Fatalf("verification=%+v calls=%d", verification, client.checkpointVerifyCalls)
		}
	})

	t.Run("empty local cursor normalizes to canonical zero", func(t *testing.T) {
		client := &fakeClient{}
		syncer, _ := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		receipt.EventCursor = "0"
		client.checkpointVerifySeal = receipt
		syncer.state.EventsCursor = ""
		if err := syncer.saveStateWithoutLocalScan(); err != nil {
			t.Fatal(err)
		}
		verification, err := syncer.VerifyCheckpoint(context.Background(), receipt)
		if err != nil {
			t.Fatalf("verify canonical zero cursor: %v", err)
		}
		if verification.Observed.EventCursor != "0" || client.checkpointVerifyCalls != 1 {
			t.Fatalf("verification=%+v calls=%d", verification, client.checkpointVerifyCalls)
		}
	})

	t.Run("delete-latest workspace revision is server-attested", func(t *testing.T) {
		client := &fakeClient{}
		syncer, _ := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		// A delete-only latest mutation advances the server workspace revision
		// beyond every surviving file revision. The verifier must not compare
		// this field to the mount's max surviving revision.
		syncer.state.LastAppliedRevision = "rev_1"
		receipt.WorkspaceRevision = "rev_2"
		client.checkpointVerifySeal = receipt
		if err := syncer.saveStateWithoutLocalScan(); err != nil {
			t.Fatal(err)
		}
		verification, err := syncer.VerifyCheckpoint(context.Background(), receipt)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		if client.checkpointVerifyCalls != 1 || verification.Observed.WorkspaceRevision != "rev_2" || verification.Observed.Digest != receipt.Digest || verification.Observed.EventCursor != receipt.EventCursor {
			t.Fatalf("verification=%+v calls=%d", verification, client.checkpointVerifyCalls)
		}
	})

	t.Run("local divergence fails before server", func(t *testing.T) {
		client := &fakeClient{}
		syncer, localPath := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		if err := os.WriteFile(localPath, []byte("diverged\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := syncer.VerifyCheckpoint(context.Background(), receipt); !errors.Is(err, ErrCheckpointNonConverged) {
			t.Fatalf("local divergence error = %v", err)
		}
		if client.checkpointVerifyCalls != 0 {
			t.Fatalf("divergent local state reached server: %d", client.checkpointVerifyCalls)
		}
	})

	t.Run("stale cursor and pending writeback fail closed", func(t *testing.T) {
		client := &fakeClient{}
		syncer, _ := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		syncer.state.EventsCursor = "evt_stale"
		if err := syncer.saveStateWithoutLocalScan(); err != nil {
			t.Fatal(err)
		}
		if _, err := syncer.VerifyCheckpoint(context.Background(), receipt); !errors.Is(err, ErrCheckpointNonConverged) {
			t.Fatalf("stale cursor error = %v", err)
		}
		syncer.state.EventsCursor = receipt.EventCursor
		tracked := syncer.state.Files["/transcript.jsonl"]
		tracked.Dirty = true
		syncer.state.Files["/transcript.jsonl"] = tracked
		if err := syncer.saveStateWithoutLocalScan(); err != nil {
			t.Fatal(err)
		}
		verification, err := syncer.VerifyCheckpoint(context.Background(), receipt)
		if !errors.Is(err, ErrCheckpointNonConverged) || verification.Health.PendingWriteback != 1 {
			t.Fatalf("pending verification=%+v err=%v", verification, err)
		}
	})

	t.Run("server unavailable or changed response fails closed", func(t *testing.T) {
		client := &fakeClient{checkpointVerifyErr: errors.New("server unavailable")}
		syncer, _ := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		if _, err := syncer.VerifyCheckpoint(context.Background(), receipt); !errors.Is(err, ErrCheckpointNonConverged) || !strings.Contains(err.Error(), "server unavailable") {
			t.Fatalf("server unavailable error = %v", err)
		}
		client.checkpointVerifyErr = nil
		changed := receipt
		changed.WorkspaceRevision = "rev_999"
		client.checkpointVerifySeal = changed
		if _, err := syncer.VerifyCheckpoint(context.Background(), receipt); !errors.Is(err, ErrCheckpointNonConverged) {
			t.Fatalf("changed re-attestation error = %v", err)
		}
	})

	t.Run("mutation during server re-attestation fails the closing scan", func(t *testing.T) {
		client := &fakeClient{}
		syncer, localPath := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		client.checkpointVerifyFunc = func(_ context.Context, workspaceID string, request CheckpointSealVerifyRequest) (CheckpointSeal, error) {
			if err := os.WriteFile(localPath, []byte("callback append during verify RPC\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return CheckpointSeal{
				SealID: request.SealID, WorkspaceID: workspaceID, Root: request.Root,
				SessionID: request.SessionID, Generation: request.Generation,
				Digest: request.Digest, WorkspaceRevision: request.WorkspaceRevision,
				EventCursor: request.EventCursor, IssuedAt: request.IssuedAt,
				ExpiresAt: request.ExpiresAt, ConsumedAt: request.ConsumedAt,
			}, nil
		}
		if _, err := syncer.VerifyCheckpoint(context.Background(), receipt); !errors.Is(err, ErrCheckpointConcurrentMutation) || !strings.Contains(err.Error(), "after server re-attestation") {
			t.Fatalf("closing scan error=%v", err)
		}
		if client.checkpointVerifyCalls != 1 {
			t.Fatalf("verification RPC calls=%d", client.checkpointVerifyCalls)
		}
	})

	t.Run("issued bearer is rejected", func(t *testing.T) {
		client := &fakeClient{}
		syncer, _ := newManagedCheckpointSyncer(t, client)
		receipt := consumedCheckpointReceiptForTest(t, syncer)
		receipt.SealToken = "must-not-cross-destination-verifier"
		if _, err := syncer.VerifyCheckpoint(context.Background(), receipt); !errors.Is(err, ErrCheckpointNonConverged) {
			t.Fatalf("bearer receipt error = %v", err)
		}
		if client.checkpointVerifyCalls != 0 {
			t.Fatalf("bearer receipt reached server: %d", client.checkpointVerifyCalls)
		}
	})

	t.Run("non-native revision and cursor are rejected before server", func(t *testing.T) {
		for name, mutate := range map[string]func(*CheckpointSeal){
			"bare revision": func(receipt *CheckpointSeal) { receipt.WorkspaceRevision = "12" },
			"bare cursor":   func(receipt *CheckpointSeal) { receipt.EventCursor = "12" },
			"padded cursor": func(receipt *CheckpointSeal) { receipt.EventCursor = " evt_2 " },
		} {
			t.Run(name, func(t *testing.T) {
				client := &fakeClient{}
				syncer, _ := newManagedCheckpointSyncer(t, client)
				receipt := consumedCheckpointReceiptForTest(t, syncer)
				mutate(&receipt)
				if _, err := syncer.VerifyCheckpoint(context.Background(), receipt); !errors.Is(err, ErrCheckpointNonConverged) {
					t.Fatalf("non-native receipt error = %v", err)
				}
				if client.checkpointVerifyCalls != 0 {
					t.Fatalf("invalid receipt reached server: %d", client.checkpointVerifyCalls)
				}
			})
		}
	})
}

func TestUpstreamCheckpointHandbackAndResume(t *testing.T) {
	client := &fakeClient{}
	syncer, _ := newManagedCheckpointSyncer(t, client)
	receipt := consumedCheckpointReceiptForTest(t, syncer)
	cursor := "upstream:v1:" + strings.Repeat("p", 64) + ":" + strings.Repeat("i", 384) + ":2"
	receipt.EventCursor = cursor
	syncer.state.EventsCursor = cursor
	if err := syncer.saveStateWithoutLocalScan(); err != nil {
		t.Fatal(err)
	}
	preparedAt := time.Now().UTC().Format(time.RFC3339Nano)
	client.checkpointHandbackFunc = func(_ context.Context, workspaceID string, request CheckpointSealHandbackRequest) (CheckpointSealOwnership, error) {
		now := preparedAt
		proof := CheckpointSealOwnership{SealID: request.SealID, WorkspaceID: workspaceID, Root: request.Root,
			SessionID: request.SessionID, Generation: request.Generation, Digest: request.ExpectedDigest,
			WorkspaceRevision: "rev_1", EventCursor: cursor, ConsumedAt: request.ConsumedAt, PreparedAt: now, Status: "prepared"}
		if request.Phase == CheckpointHandbackPhaseCommit {
			proof.Status = "released"
			proof.ReleasedAt = now
		}
		return proof, nil
	}
	proof, _, err := syncer.HandbackCheckpoint(context.Background(), receipt, "cutover-upstream", "handback-upstream")
	if err != nil {
		t.Fatalf("upstream prepare/commit: %v", err)
	}
	if client.checkpointHandbackCalls != 2 || proof.EventCursor != cursor {
		t.Fatalf("proof=%+v calls=%d", proof, client.checkpointHandbackCalls)
	}
	proof.Status = "source-resumed"
	proof.SourceResumedAt = time.Now().UTC().Format(time.RFC3339Nano)
	verification, err := syncer.VerifyCheckpointOwnership(context.Background(), proof)
	if err != nil || verification.Observed.EventCursor != cursor {
		t.Fatalf("upstream resume: %+v, %v", verification, err)
	}
}

func TestCheckpointEventCursorPattern(t *testing.T) {
	valid := []string{
		"0",
		"evt_42",
		"upstream:v1:linear:issue_123",
		"upstream:v1:linear:issue_123:2",
		"upstream:v1:" + strings.Repeat("a", 500),
	}
	invalid := []string{
		"",
		"   ",
		"evt_",
		"12",
		"upstream:v1:",
		"upstream:v1:linear issue_123",
		" upstream:v1:linear:issue_123 ",
		"upstream:v1:linear/issue_123",
		"upstream:v1:linear\nissue_123",
		"upstream:v1:slack:bad\\id", "upstream:v1:slack:bad\x7fid", "upstream:v1:" + strings.Repeat("a", 501),
	}
	for _, cursor := range valid {
		if !checkpointEventCursorPattern.MatchString(cursor) {
			t.Errorf("valid cursor rejected: %q", cursor)
		}
	}
	for _, cursor := range invalid {
		if checkpointEventCursorPattern.MatchString(cursor) {
			t.Errorf("invalid cursor accepted: %q", cursor)
		}
	}
}

func consumedCheckpointReceiptForTest(t *testing.T, syncer *Syncer) CheckpointSeal {
	t.Helper()
	digest, err := syncer.checkpointLocalDigestLocked()
	if err != nil {
		t.Fatalf("checkpoint digest: %v", err)
	}
	now := time.Now().UTC()
	syncer.state.EventsCursor = "evt_2"
	syncer.state.LastSuccessfulReconcileAt = now.Format(time.RFC3339Nano)
	if err := syncer.saveStateWithoutLocalScan(); err != nil {
		t.Fatalf("persist verification state: %v", err)
	}
	return CheckpointSeal{
		SealID: "cps_consumed", WorkspaceID: syncer.workspace, Root: "/", SessionID: "thread-verify", Generation: 1,
		Digest: digest, WorkspaceRevision: "rev_1", EventCursor: "evt_2",
		IssuedAt: now.Add(-time.Minute).Format(time.RFC3339Nano), ExpiresAt: now.Add(time.Minute).Format(time.RFC3339Nano), ConsumedAt: now.Format(time.RFC3339Nano),
	}
}

func newManagedCheckpointSyncer(t *testing.T, client *fakeClient) (*Syncer, string) {
	t.Helper()
	localRoot := t.TempDir()
	localPath := filepath.Join(localRoot, "transcript.jsonl")
	content := []byte("turn one\n")
	if err := os.WriteFile(localPath, content, 0o644); err != nil {
		t.Fatalf("write checkpoint fixture: %v", err)
	}
	remotePath := "/transcript.jsonl"
	client.files = map[string]RemoteFile{remotePath: {
		Path: remotePath, Revision: "rev_1", ContentType: "application/octet-stream", Content: string(content), ContentHash: hashBytes(content),
	}}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_checkpoint", RemoteRoot: "/", LocalRoot: localRoot,
		StateDir: t.TempDir(), RootCtx: context.Background(), FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("new checkpoint syncer: %v", err)
	}
	syncer.state.Files[remotePath] = trackedFile{Revision: "rev_1", ContentType: detectContentType(localPath), Hash: hashBytes(content)}
	syncer.state.BootstrapComplete = true
	if err := syncer.saveState(); err != nil {
		t.Fatalf("persist managed checkpoint state: %v", err)
	}
	return syncer, localPath
}

type fakeClient struct {
	mu                             sync.Mutex
	files                          map[string]RemoteFile
	events                         []FilesystemEvent
	revisionCounter                int
	eventCounter                   int
	listTreeCalls                  int
	listEventsCalls                int
	latestEventIDCalls             int
	latestEventIDErr               error
	latestEventIDHook              func(call int) (string, error)
	latestEventIDUnsupported       bool
	readFileCalls                  int
	readFileCallsByPath            map[string]int
	writeFileCalls                 int
	bulkWriteCalls                 int
	bulkWriteBatches               [][]BulkWriteFile
	lastBulkWriteResponse          BulkWriteResponse
	bulkWriteResponseFunc          func(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error)
	bulkWriteResponseFuncOwnsWrite bool
	operations                     map[string]OperationStatus
	getOperationCalls              int
	deleteCalls                    []deleteCall
	eventsUnsupported              bool
	listEventsErrAfter             int
	listEventsErr                  error
	listEventsHook                 func(call int, cursor string, limit int)
	listEventsNextCursorByCall     map[int]string
	eventCursorAliases             map[string]string
	readFileErrAfter               int
	readFileErr                    error
	readFileErrByPath              map[string]error
	mergeFileCalls                 int
	mergeFileFunc                  func(ctx context.Context, workspaceID, path, strategy, baseRevision, baseContent, content, contentType string) (MergeResult, error)
	checkpointIssueCalls           int
	checkpointIssueRequests        []CheckpointSealRequest
	checkpointIssueFunc            func(context.Context, string, CheckpointSealRequest) (CheckpointSeal, error)
	checkpointVerifyCalls          int
	checkpointVerifyFunc           func(context.Context, string, CheckpointSealVerifyRequest) (CheckpointSeal, error)
	checkpointVerifySeal           CheckpointSeal
	checkpointVerifyErr            error
	checkpointHandbackCalls        int
	checkpointHandbackFunc         func(context.Context, string, CheckpointSealHandbackRequest) (CheckpointSealOwnership, error)
	checkpointHandbackRequest      CheckpointSealHandbackRequest
	checkpointHandbackProof        CheckpointSealOwnership
	checkpointHandbackErr          error
	checkpointHandbackPreparedAt   string
}

type scriptedEventFeedClient struct {
	*fakeClient
	feeds            []EventFeed
	requestedCursors []string
}

func (c *scriptedEventFeedClient) ListEvents(_ context.Context, _, _, cursor string, _ int) (EventFeed, error) {
	c.requestedCursors = append(c.requestedCursors, cursor)
	if len(c.feeds) == 0 {
		return EventFeed{}, errors.New("scripted event feed exhausted")
	}
	feed := c.feeds[0]
	c.feeds = c.feeds[1:]
	return feed, nil
}

func (c *fakeClient) IssueCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealRequest) (CheckpointSeal, error) {
	c.checkpointIssueCalls++
	c.checkpointIssueRequests = append(c.checkpointIssueRequests, request)
	if c.checkpointIssueFunc != nil {
		return c.checkpointIssueFunc(ctx, workspaceID, request)
	}
	return CheckpointSeal{
		SealID: "cps_fake", SealToken: "fake-one-use-token", WorkspaceID: workspaceID,
		Root: request.Root, SessionID: request.SessionID, Generation: request.Generation,
		Digest: request.ExpectedDigest, WorkspaceRevision: "rev_2", EventCursor: "evt_2",
		IssuedAt: time.Now().UTC().Format(time.RFC3339Nano), ExpiresAt: time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano),
	}, nil
}

func (c *fakeClient) VerifyCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealVerifyRequest) (CheckpointSeal, error) {
	c.checkpointVerifyCalls++
	if c.checkpointVerifyFunc != nil {
		return c.checkpointVerifyFunc(ctx, workspaceID, request)
	}
	if c.checkpointVerifyErr != nil {
		return CheckpointSeal{}, c.checkpointVerifyErr
	}
	if c.checkpointVerifySeal.SealID != "" {
		return c.checkpointVerifySeal, nil
	}
	return CheckpointSeal{
		SealID: request.SealID, WorkspaceID: "ws_checkpoint", Root: request.Root, SessionID: request.SessionID, Generation: request.Generation,
		Digest: request.Digest, WorkspaceRevision: request.WorkspaceRevision, EventCursor: request.EventCursor,
		IssuedAt: request.IssuedAt, ExpiresAt: request.ExpiresAt, ConsumedAt: request.ConsumedAt,
	}, nil
}

func (c *fakeClient) HandbackCheckpointSeal(ctx context.Context, workspaceID string, request CheckpointSealHandbackRequest) (CheckpointSealOwnership, error) {
	c.checkpointHandbackCalls++
	c.checkpointHandbackRequest = request
	if c.checkpointHandbackFunc != nil {
		return c.checkpointHandbackFunc(ctx, workspaceID, request)
	}
	if c.checkpointHandbackErr != nil {
		return CheckpointSealOwnership{}, c.checkpointHandbackErr
	}
	if c.checkpointHandbackProof.SealID != "" {
		return c.checkpointHandbackProof, nil
	}
	if c.checkpointHandbackPreparedAt == "" {
		c.checkpointHandbackPreparedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	status := "prepared"
	releasedAt := ""
	if request.Phase == CheckpointHandbackPhaseCommit {
		status = "released"
		releasedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return CheckpointSealOwnership{
		SealID: request.SealID, WorkspaceID: workspaceID, Root: request.Root,
		SessionID: request.SessionID, Generation: request.Generation, Status: status,
		Digest: request.ExpectedDigest, WorkspaceRevision: "rev_3", EventCursor: "evt_3",
		ConsumedAt: request.ConsumedAt, PreparedAt: c.checkpointHandbackPreparedAt, ReleasedAt: releasedAt,
	}, nil
}

// requestedReadCalls returns the cumulative number of ReadFile calls made
// against this fake client. Used by tests asserting that quiet reconcile
// cycles do not perform per-file remote reads.
func (c *fakeClient) requestedReadCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readFileCalls
}

type deleteCall struct {
	Path         string
	BaseRevision string
}

type fakeExportClient struct {
	*fakeClient
	exportCalls int
	tarCalls    int
	lastTarSeed GithubWorkingTreeSeedRequest
	tarFiles    map[string][]byte
	tarErr      error
	// tarBlockUntilCancel simulates a retained archive whose headers/body do
	// not arrive before the seed sub-deadline.
	tarBlockUntilCancel bool
	readFileCalls       int
	exportErr           error
	// exportBlockUntilCancel makes ExportFiles block until its ctx is
	// cancelled, simulating a slow atomic export that exceeds the export
	// sub-deadline (or the bootstrap watchdog).
	exportBlockUntilCancel bool
	// exportReturnsEmpty makes ExportFiles return a successful but empty
	// slice regardless of the populated tree, simulating the production
	// empty-200 export for a workspace that DOES have records.
	exportReturnsEmpty bool
	// exportStarted/exportRelease let concurrency tests hold a full export
	// after its point-in-time snapshot has been captured. This reproduces a
	// large down-mirror body that is still in flight while a local writeback
	// arrives.
	exportStarted chan struct{}
	exportRelease <-chan struct{}
}

// fakeJSONExportClient implements the atomic ExportFiles path without also
// implementing the GitHub tar-seed interface. That lets post-bootstrap tests
// exercise the same /fs/export?format=json dispatch used by published mounts.
type fakeJSONExportClient struct {
	*fakeClient
	exportCalls int
	exportPaths []string
	omitPaths   map[string]struct{}
}

func (c *fakeJSONExportClient) ExportFiles(_ context.Context, _ string, path string) ([]RemoteFile, error) {
	c.exportCalls++
	base := normalizeRemotePath(path)
	c.exportPaths = append(c.exportPaths, base)
	files := make([]RemoteFile, 0, len(c.files))
	for remotePath, file := range c.files {
		remotePath = normalizeRemotePath(remotePath)
		if !isUnderRemoteRoot(base, remotePath) {
			continue
		}
		if _, omitted := c.omitPaths[remotePath]; omitted {
			continue
		}
		files = append(files, file)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

type blockingGithubTarClient struct {
	*fakeExportClient
	tarStarted chan struct{}
	tarRelease <-chan struct{}
}

type blockingOffsetReader struct {
	reader    *bytes.Reader
	remaining int
	blocked   chan<- struct{}
	release   <-chan struct{}
	once      sync.Once
}

func (r *blockingOffsetReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		r.once.Do(func() { close(r.blocked) })
		<-r.release
		return r.reader.Read(p)
	}
	if len(p) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.reader.Read(p)
	r.remaining -= n
	return n, err
}

func (c *blockingGithubTarClient) ExportGithubWorkingTreeTar(ctx context.Context, workspaceID string, seed GithubWorkingTreeSeedRequest) (GithubWorkingTreeTar, error) {
	tarBody, err := c.fakeExportClient.ExportGithubWorkingTreeTar(ctx, workspaceID, seed)
	if err != nil {
		return GithubWorkingTreeTar{}, err
	}
	close(c.tarStarted)
	select {
	case <-c.tarRelease:
		return tarBody, nil
	case <-ctx.Done():
		_ = tarBody.Body.Close()
		return GithubWorkingTreeTar{}, ctx.Err()
	}
}

type blockingTreeReadClient struct {
	*fakeExportClient
	blockedPath string
	readStarted chan struct{}
	readRelease <-chan struct{}
	once        sync.Once
}

type delayedBootstrapReadClient struct {
	*fakeClient
	delay  time.Duration
	active atomic.Int32
}

func (c *delayedBootstrapReadClient) ReadFile(ctx context.Context, workspaceID, path string) (RemoteFile, error) {
	c.active.Add(1)
	defer c.active.Add(-1)
	timer := time.NewTimer(c.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return c.fakeClient.ReadFile(ctx, workspaceID, path)
	case <-ctx.Done():
		return RemoteFile{}, ctx.Err()
	}
}

func (c *blockingTreeReadClient) ReadFile(ctx context.Context, workspaceID, path string) (RemoteFile, error) {
	file, err := c.fakeExportClient.ReadFile(ctx, workspaceID, path)
	if normalizeRemotePath(path) != normalizeRemotePath(c.blockedPath) {
		return file, err
	}
	shouldBlock := false
	c.once.Do(func() {
		shouldBlock = true
		close(c.readStarted)
	})
	if !shouldBlock {
		return file, err
	}
	select {
	case <-c.readRelease:
		return file, err
	case <-ctx.Done():
		return RemoteFile{}, ctx.Err()
	}
}

func (c *fakeExportClient) ExportFiles(ctx context.Context, workspaceID, path string) ([]RemoteFile, error) {
	_ = workspaceID
	c.exportCalls++
	if c.exportBlockUntilCancel {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if c.exportErr != nil {
		return nil, c.exportErr
	}
	if c.exportReturnsEmpty {
		return []RemoteFile{}, nil
	}
	base := normalizeRemotePath(path)
	files := make([]RemoteFile, 0, len(c.files))
	for remotePath, file := range c.files {
		if !isUnderRemoteRoot(base, remotePath) {
			continue
		}
		files = append(files, file)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	if c.exportStarted != nil {
		select {
		case <-c.exportStarted:
		default:
			close(c.exportStarted)
		}
	}
	if c.exportRelease != nil {
		select {
		case <-c.exportRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return files, nil
}

func (c *fakeExportClient) ReadFile(ctx context.Context, workspaceID, path string) (RemoteFile, error) {
	c.readFileCalls++
	return c.fakeClient.ReadFile(ctx, workspaceID, path)
}

func (c *fakeExportClient) ExportGithubWorkingTreeTar(ctx context.Context, workspaceID string, seed GithubWorkingTreeSeedRequest) (GithubWorkingTreeTar, error) {
	_ = workspaceID
	c.tarCalls++
	c.lastTarSeed = seed
	if c.tarBlockUntilCancel {
		<-ctx.Done()
		return GithubWorkingTreeTar{}, ctx.Err()
	}
	if c.tarErr != nil {
		return GithubWorkingTreeTar{}, c.tarErr
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	names := make([]string, 0, len(c.tarFiles))
	for name := range c.tarFiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		data := c.tarFiles[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
			return GithubWorkingTreeTar{}, err
		}
		if _, err := tw.Write(data); err != nil {
			return GithubWorkingTreeTar{}, err
		}
	}
	if err := tw.Close(); err != nil {
		return GithubWorkingTreeTar{}, err
	}
	return GithubWorkingTreeTar{
		Body:        io.NopCloser(bytes.NewReader(buf.Bytes())),
		ContentType: "application/x-tar",
	}, nil
}

func (c *fakeClient) ListTree(ctx context.Context, workspaceID, path string, depth int, cursor string) (TreeResponse, error) {
	_ = ctx
	_ = workspaceID
	_ = depth
	_ = cursor
	c.listTreeCalls++
	base := normalizeRemotePath(path)
	entries := make([]TreeEntry, 0, len(c.files))
	for remotePath, file := range c.files {
		if !isUnderRemoteRoot(base, remotePath) {
			continue
		}
		entries = append(entries, TreeEntry{
			Path:        remotePath,
			Type:        "file",
			Revision:    file.Revision,
			ContentHash: file.ContentHash,
			Size:        int64(len(file.Content)),
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return TreeResponse{
		Path:       base,
		Entries:    entries,
		NextCursor: nil,
	}, nil
}

type hierarchicalTreeCall struct {
	path    string
	depth   int
	entries int
}

type pagedTreeClient struct {
	*fakeClient
	pageSize int
	// totalFiles, when nonzero, is reported on every page as TreeResponse.TotalFiles,
	// mirroring the production contract that the total is stable across
	// server pagination.
	totalFiles int
}

func (c *pagedTreeClient) ListTree(_ context.Context, _ string, path string, _ int, cursor string) (TreeResponse, error) {
	c.listTreeCalls++
	base := normalizeRemotePath(path)
	paths := make([]string, 0, len(c.files))
	for remotePath := range c.files {
		if isUnderRemoteRoot(base, remotePath) {
			paths = append(paths, remotePath)
		}
	}
	sort.Strings(paths)
	start := 0
	if cursor != "" {
		parsed, err := strconv.Atoi(cursor)
		if err != nil {
			return TreeResponse{}, err
		}
		start = parsed
	}
	end := start + c.pageSize
	if end > len(paths) {
		end = len(paths)
	}
	entries := make([]TreeEntry, 0, end-start)
	for _, remotePath := range paths[start:end] {
		file := c.files[remotePath]
		entries = append(entries, TreeEntry{
			Path:        remotePath,
			Type:        "file",
			Revision:    file.Revision,
			ContentHash: file.ContentHash,
			Size:        int64(len(file.Content)),
		})
	}
	var next *string
	if end < len(paths) {
		value := strconv.Itoa(end)
		next = &value
	}
	return TreeResponse{Path: base, Entries: entries, NextCursor: next, TotalFiles: c.totalFiles}, nil
}

// hierarchicalTreeClient mirrors the production tree contract: a request
// returns files and synthesized directories only through the requested depth.
// It lets traversal tests distinguish pruning before descent from filtering a
// flat depth=200 response after the server has already enumerated every leaf.
type hierarchicalTreeClient struct {
	*fakeClient
	calls           []hierarchicalTreeCall
	entriesReturned int
	returnedPaths   []string
	listDelay       time.Duration
	failAtCall      int
	failErr         error
}

func (c *hierarchicalTreeClient) ListTree(ctx context.Context, _ string, path string, depth int, cursor string) (TreeResponse, error) {
	base := normalizeRemotePath(path)
	if depth <= 0 {
		depth = 1
	}
	if c.listDelay > 0 {
		select {
		case <-time.After(c.listDelay):
		case <-ctx.Done():
			return TreeResponse{}, ctx.Err()
		}
	}
	callNumber := len(c.calls) + 1
	if c.failAtCall == callNumber {
		c.calls = append(c.calls, hierarchicalTreeCall{path: base, depth: depth})
		c.failAtCall = 0
		if c.failErr != nil {
			return TreeResponse{}, c.failErr
		}
		return TreeResponse{}, errors.New("synthetic ListTree failure")
	}
	entriesByPath := map[string]TreeEntry{}
	totalFiles := 0
	for remotePath, file := range c.files {
		remotePath = normalizeRemotePath(remotePath)
		if !isUnderRemoteRoot(base, remotePath) || remotePath == base {
			continue
		}
		totalFiles++
		relative := strings.TrimPrefix(strings.TrimPrefix(remotePath, base), "/")
		parts := strings.Split(relative, "/")
		levels := depth
		if len(parts) < levels {
			levels = len(parts)
		}
		for level := 1; level <= levels; level++ {
			entryPath := normalizeRemotePath(strings.TrimSuffix(base, "/") + "/" + strings.Join(parts[:level], "/"))
			if level == len(parts) {
				entriesByPath[entryPath] = TreeEntry{
					Path:        entryPath,
					Type:        "file",
					Revision:    file.Revision,
					ContentHash: file.ContentHash,
					Size:        int64(len(file.Content)),
				}
				continue
			}
			if _, exists := entriesByPath[entryPath]; !exists {
				entriesByPath[entryPath] = TreeEntry{Path: entryPath, Type: "dir", Revision: "dir"}
			}
		}
	}
	entries := make([]TreeEntry, 0, len(entriesByPath))
	for _, entry := range entriesByPath {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	if cursor != "" {
		start := len(entries)
		for index, entry := range entries {
			if entry.Path == cursor {
				start = index + 1
				break
			}
		}
		entries = entries[start:]
	}
	c.calls = append(c.calls, hierarchicalTreeCall{path: base, depth: depth, entries: len(entries)})
	c.entriesReturned += len(entries)
	for _, entry := range entries {
		c.returnedPaths = append(c.returnedPaths, entry.Path)
	}
	return TreeResponse{Path: base, Entries: entries, TotalFiles: totalFiles}, nil
}

func (c *fakeClient) LatestEventID(ctx context.Context, workspaceID, provider string) (string, error) {
	_ = ctx
	_ = workspaceID
	_ = provider
	c.mu.Lock()
	defer c.mu.Unlock()
	c.latestEventIDCalls++
	if c.latestEventIDHook != nil {
		return c.latestEventIDHook(c.latestEventIDCalls)
	}
	if c.latestEventIDUnsupported {
		return "", &HTTPError{StatusCode: http.StatusBadRequest, Code: "bad_request", Message: "direction=desc unsupported"}
	}
	if c.latestEventIDErr != nil {
		return "", c.latestEventIDErr
	}
	if c.eventsUnsupported {
		return "", &HTTPError{StatusCode: 404, Code: "not_found", Message: "not found"}
	}
	if len(c.events) == 0 {
		return "", nil
	}
	return c.events[len(c.events)-1].EventID, nil
}

func (c *fakeClient) ListEvents(ctx context.Context, workspaceID, provider, cursor string, limit int) (EventFeed, error) {
	_ = ctx
	_ = workspaceID
	_ = provider
	c.listEventsCalls++
	if c.listEventsHook != nil {
		c.listEventsHook(c.listEventsCalls, cursor, limit)
	}
	if c.eventsUnsupported {
		return EventFeed{}, &HTTPError{StatusCode: 404, Code: "not_found", Message: "not found"}
	}
	if c.listEventsErr != nil && c.listEventsCalls > c.listEventsErrAfter {
		return EventFeed{}, c.listEventsErr
	}
	if limit <= 0 {
		limit = 200
	}
	start := 0
	if cursor != "" {
		searchCursor := cursor
		if c.eventCursorAliases != nil {
			if aliased, ok := c.eventCursorAliases[cursor]; ok {
				searchCursor = aliased
			}
		}
		for i := range c.events {
			if c.events[i].EventID == searchCursor {
				start = i + 1
				break
			}
		}
	}
	if start >= len(c.events) {
		return EventFeed{Events: []FilesystemEvent{}, NextCursor: nil}, nil
	}
	end := start + limit
	if end > len(c.events) {
		end = len(c.events)
	}
	chunk := append([]FilesystemEvent(nil), c.events[start:end]...)
	var nextCursor *string
	if end < len(c.events) {
		next := c.events[end-1].EventID
		if c.listEventsNextCursorByCall != nil {
			if override, ok := c.listEventsNextCursorByCall[c.listEventsCalls]; ok {
				next = override
			}
		}
		nextCursor = &next
	}
	return EventFeed{
		Events:     chunk,
		NextCursor: nextCursor,
	}, nil
}

func (c *fakeClient) ReadFile(ctx context.Context, workspaceID, path string) (RemoteFile, error) {
	_ = ctx
	_ = workspaceID
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readFileCalls++
	path = normalizeRemotePath(path)
	if c.readFileCallsByPath == nil {
		c.readFileCallsByPath = make(map[string]int)
	}
	c.readFileCallsByPath[path]++
	if pathErr := c.readFileErrByPath[path]; pathErr != nil {
		return RemoteFile{}, pathErr
	}
	if c.readFileErr != nil && c.readFileCalls > c.readFileErrAfter {
		return RemoteFile{}, c.readFileErr
	}
	file, ok := c.files[path]
	if !ok {
		return RemoteFile{}, &HTTPError{StatusCode: 404, Code: "not_found", Message: "not found"}
	}
	return file, nil
}

func (c *fakeClient) WriteFile(ctx context.Context, workspaceID, path, baseRevision, contentType, content string) (WriteResult, error) {
	_ = ctx
	_ = workspaceID
	c.writeFileCalls++
	if c.files == nil {
		c.files = make(map[string]RemoteFile)
	}
	path = normalizeRemotePath(path)
	current, exists := c.files[path]
	if !exists && baseRevision != "0" {
		return WriteResult{}, &HTTPError{StatusCode: 404, Code: "not_found", Message: "not found"}
	}
	if exists && current.Revision != baseRevision {
		return WriteResult{}, &ConflictError{Path: path}
	}
	c.revisionCounter++
	revision := fmt.Sprintf("rev_%d", c.revisionCounter)
	eventType := "file.updated"
	if !exists {
		eventType = "file.created"
	}
	c.files[path] = RemoteFile{
		Path:        path,
		Revision:    revision,
		ContentType: contentType,
		Content:     content,
		Encoding:    "",
	}
	c.appendEvent(eventType, path, revision)
	return WriteResult{TargetRevision: revision}, nil
}

func (c *fakeClient) WriteFilesBulk(ctx context.Context, workspaceID string, files []BulkWriteFile) (BulkWriteResponse, error) {
	_ = workspaceID
	if len(files) == 0 {
		return BulkWriteResponse{}, ErrEmptyBulkWrite
	}
	if c.files == nil {
		c.files = make(map[string]RemoteFile)
	}

	c.bulkWriteCalls++
	batch := append([]BulkWriteFile(nil), files...)
	c.bulkWriteBatches = append(c.bulkWriteBatches, batch)

	response := BulkWriteResponse{}
	var err error
	if c.bulkWriteResponseFunc != nil {
		response, err = c.bulkWriteResponseFunc(ctx, workspaceID, batch)
		if err != nil {
			return BulkWriteResponse{}, err
		}
		if c.bulkWriteResponseFuncOwnsWrite {
			c.lastBulkWriteResponse = response
			return response, nil
		}
	}

	errorPaths := make(map[string]BulkWriteError, len(response.Errors))
	for _, writeErr := range response.Errors {
		errorPaths[normalizeRemotePath(writeErr.Path)] = writeErr
	}

	written := 0
	results := make([]BulkWriteResult, 0, len(batch))
	for _, file := range batch {
		path := normalizeRemotePath(file.Path)
		if _, failed := errorPaths[path]; failed {
			continue
		}
		contentType := strings.TrimSpace(file.ContentType)
		if contentType == "" {
			contentType = "text/markdown"
		}
		current, exists := c.files[path]
		c.revisionCounter++
		revision := fmt.Sprintf("rev_%d", c.revisionCounter)
		eventType := "file.updated"
		if !exists {
			eventType = "file.created"
		}
		c.files[path] = RemoteFile{
			Path:        path,
			Revision:    revision,
			ContentType: contentType,
			Content:     file.Content,
			Encoding:    strings.TrimSpace(file.Encoding),
		}
		results = append(results, BulkWriteResult{
			Path:        path,
			Revision:    revision,
			ContentType: contentType,
		})
		c.appendEvent(eventType, path, revision)
		written++
		_ = current
	}

	response.Written = written
	if response.ErrorCount == 0 && len(response.Errors) > 0 {
		response.ErrorCount = len(response.Errors)
	}
	if len(response.Results) == 0 {
		response.Results = results
	}
	c.lastBulkWriteResponse = response
	return response, nil
}

func (c *fakeClient) GetOperation(ctx context.Context, workspaceID, opID string) (OperationStatus, error) {
	_ = ctx
	_ = workspaceID
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getOperationCalls++
	op, ok := c.operations[opID]
	if !ok {
		return OperationStatus{}, &HTTPError{StatusCode: 404, Code: "not_found", Message: "not found"}
	}
	return op, nil
}

func (c *fakeClient) DeleteFile(ctx context.Context, workspaceID, path, baseRevision string) error {
	_ = ctx
	_ = workspaceID
	path = normalizeRemotePath(path)
	c.deleteCalls = append(c.deleteCalls, deleteCall{
		Path:         path,
		BaseRevision: baseRevision,
	})
	current, exists := c.files[path]
	if !exists {
		return &HTTPError{StatusCode: 404, Code: "not_found", Message: "not found"}
	}
	if current.Revision != baseRevision {
		return &ConflictError{Path: path}
	}
	delete(c.files, path)
	c.appendEvent("file.deleted", path, current.Revision)
	return nil
}

// MergeFile defaults to merge_ineligible (never silently participates in
// mount rollout) unless a test opts in via mergeFileFunc — matching
// bootstrapClient's conservative default and keeping every test that
// predates mount rollout unaffected.
func (c *fakeClient) MergeFile(ctx context.Context, workspaceID, path, strategy, baseRevision, baseContent, content, contentType string) (MergeResult, error) {
	c.mu.Lock()
	c.mergeFileCalls++
	hook := c.mergeFileFunc
	c.mu.Unlock()
	if hook != nil {
		return hook(ctx, workspaceID, path, strategy, baseRevision, baseContent, content, contentType)
	}
	return MergeResult{}, &HTTPError{StatusCode: 422, Code: "merge_ineligible", Message: "not supported by fakeClient"}
}

func assertLocalFileContent(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read local file %s failed: %v", path, err)
	}
	if string(data) != want {
		t.Fatalf("expected %s to contain %q, got %q", path, want, string(data))
	}
}

func newMockMountsyncServer(
	t *testing.T,
	files map[string]RemoteFile,
	readDenied map[string]struct{},
	writeDenied map[string]struct{},
) *httptest.Server {
	t.Helper()

	normalizedFiles := map[string]RemoteFile{}
	for path, file := range files {
		normalizedFiles[normalizeRemotePath(path)] = file
	}
	normalizedReadDenied := map[string]struct{}{}
	for path := range readDenied {
		normalizedReadDenied[normalizeRemotePath(path)] = struct{}{}
	}
	normalizedWriteDenied := map[string]struct{}{}
	for path := range writeDenied {
		normalizedWriteDenied[normalizeRemotePath(path)] = struct{}{}
	}
	revisionCounter := len(normalizedFiles)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/fs/bulk-read") && r.Method == http.MethodPost:
			writeJSONResponse(t, w, http.StatusNotImplemented, map[string]any{
				"code":    "bulk_read_unsupported",
				"message": "mock server exercises the legacy point-read path",
			})
		case strings.HasSuffix(r.URL.Path, "/fs/tree") && r.Method == http.MethodGet:
			entries := make([]TreeEntry, 0, len(normalizedFiles))
			for path, file := range normalizedFiles {
				entries = append(entries, TreeEntry{
					Path:     path,
					Type:     "file",
					Revision: file.Revision,
				})
			}
			sort.Slice(entries, func(i, j int) bool {
				return entries[i].Path < entries[j].Path
			})
			writeJSONResponse(t, w, http.StatusOK, TreeResponse{
				Path:       "/notion",
				Entries:    entries,
				NextCursor: nil,
			})
		case strings.HasSuffix(r.URL.Path, "/fs/events") && r.Method == http.MethodGet:
			writeJSONResponse(t, w, http.StatusOK, EventFeed{
				Events:     []FilesystemEvent{},
				NextCursor: nil,
			})
		case strings.HasSuffix(r.URL.Path, "/fs/file") && r.Method == http.MethodGet:
			path := normalizeRemotePath(r.URL.Query().Get("path"))
			if _, denied := normalizedReadDenied[path]; denied {
				writeJSONResponse(t, w, http.StatusForbidden, map[string]any{
					"code":    "forbidden",
					"message": "denied",
				})
				return
			}
			file, ok := normalizedFiles[path]
			if !ok {
				writeJSONResponse(t, w, http.StatusNotFound, map[string]any{
					"code":    "not_found",
					"message": "not found",
				})
				return
			}
			writeJSONResponse(t, w, http.StatusOK, file)
		case strings.HasSuffix(r.URL.Path, "/fs/bulk") && r.Method == http.MethodPost:
			var payload struct {
				Files []BulkWriteFile `json:"files"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				writeJSONResponse(t, w, http.StatusBadRequest, map[string]any{
					"code":    "bad_request",
					"message": "invalid json",
				})
				return
			}
			if len(payload.Files) == 0 {
				writeJSONResponse(t, w, http.StatusBadRequest, map[string]any{
					"code":    "bad_request",
					"message": "missing files",
				})
				return
			}
			errorsOut := make([]BulkWriteError, 0)
			resultsOut := make([]BulkWriteResult, 0, len(payload.Files))
			written := 0
			for _, file := range payload.Files {
				path := normalizeRemotePath(file.Path)
				if _, denied := normalizedWriteDenied[path]; denied {
					errorsOut = append(errorsOut, BulkWriteError{
						Path:    path,
						Code:    "forbidden",
						Message: "denied",
					})
					continue
				}
				current := normalizedFiles[path]
				current.Path = path
				current.Content = file.Content
				if strings.TrimSpace(file.ContentType) != "" {
					current.ContentType = file.ContentType
				} else if current.ContentType == "" {
					current.ContentType = "text/markdown"
				}
				current.Encoding = strings.TrimSpace(file.Encoding)
				revisionCounter++
				current.Revision = fmt.Sprintf("rev_%d", revisionCounter)
				normalizedFiles[path] = current
				resultsOut = append(resultsOut, BulkWriteResult{
					Path:        path,
					Revision:    current.Revision,
					ContentType: current.ContentType,
				})
				written++
			}
			writeJSONResponse(t, w, http.StatusAccepted, BulkWriteResponse{
				Written:       written,
				ErrorCount:    len(errorsOut),
				Errors:        errorsOut,
				Results:       resultsOut,
				CorrelationID: "corr_mock_bulk",
			})
		case strings.HasSuffix(r.URL.Path, "/fs/file") && r.Method == http.MethodPut:
			path := normalizeRemotePath(r.URL.Query().Get("path"))
			if _, denied := normalizedWriteDenied[path]; denied {
				writeJSONResponse(t, w, http.StatusForbidden, map[string]any{
					"code":    "forbidden",
					"message": "denied",
				})
				return
			}
			var payload struct {
				Content     string `json:"content"`
				ContentType string `json:"contentType"`
				Encoding    string `json:"encoding"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				writeJSONResponse(t, w, http.StatusBadRequest, map[string]any{
					"code":    "bad_request",
					"message": "invalid json",
				})
				return
			}
			file := normalizedFiles[path]
			file.Path = path
			file.Content = payload.Content
			if payload.ContentType != "" {
				file.ContentType = payload.ContentType
			}
			file.Encoding = strings.TrimSpace(payload.Encoding)
			if file.Revision == "" {
				file.Revision = "rev_1"
			} else {
				file.Revision = "rev_2"
			}
			normalizedFiles[path] = file
			writeJSONResponse(t, w, http.StatusOK, WriteResult{
				TargetRevision: file.Revision,
			})
		case strings.HasSuffix(r.URL.Path, "/fs/file") && r.Method == http.MethodDelete:
			path := normalizeRemotePath(r.URL.Query().Get("path"))
			if _, denied := normalizedWriteDenied[path]; denied {
				writeJSONResponse(t, w, http.StatusForbidden, map[string]any{
					"code":    "forbidden",
					"message": "denied",
				})
				return
			}
			delete(normalizedFiles, path)
			writeJSONResponse(t, w, http.StatusOK, map[string]any{})
		default:
			writeJSONResponse(t, w, http.StatusNotFound, map[string]any{
				"code":    "not_found",
				"message": "route not found",
			})
		}
	}))
}

func writeJSONResponse(t *testing.T, w http.ResponseWriter, status int, payload any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if payload == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Fatalf("write JSON response failed: %v", err)
	}
}

func parseMountsyncTokenScopes(t *testing.T, token string) map[string]struct{} {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		t.Fatalf("invalid token format: %q", token)
	}

	payloadJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode token payload failed: %v", err)
	}
	var claims struct {
		Scopes []string `json:"scopes"`
	}
	if err := json.Unmarshal(payloadJSON, &claims); err != nil {
		t.Fatalf("decode token claims failed: %v", err)
	}

	out := map[string]struct{}{}
	for _, scope := range claims.Scopes {
		scope = strings.TrimSpace(scope)
		if scope != "" {
			out[scope] = struct{}{}
		}
	}
	return out
}

func canWritePath(scopes map[string]struct{}, path string) bool {
	target := normalizeRemotePath(path)
	for scope := range scopes {
		if canWritePathForScope(scope, target) {
			return true
		}
	}
	return false
}

func canReadPath(scopes map[string]struct{}, path string) bool {
	if len(scopes) == 0 {
		return true
	}
	target := normalizeRemotePath(path)
	for scope := range scopes {
		if canReadPathForScope(scope, target) {
			return true
		}
	}
	return false
}

func canWritePathForScope(scope, path string) bool {
	scope = strings.TrimSpace(scope)
	if scope == "fs:write" {
		return true
	}
	parts := strings.Split(scope, ":")
	if len(parts) < 3 {
		return false
	}
	plane := strings.ToLower(parts[0])
	resource := strings.ToLower(parts[1])
	action := strings.ToLower(parts[2])
	if plane != "relayfile" && plane != "*" {
		return false
	}
	if resource != "fs" && resource != "*" {
		return false
	}
	if action != "write" && action != "manage" && action != "*" {
		return false
	}

	pathPattern := ""
	if len(parts) >= 4 {
		pathPattern = strings.TrimSpace(parts[3])
	}
	if pathPattern == "" || pathPattern == "*" {
		return true
	}
	if strings.HasSuffix(pathPattern, "/*") {
		base := strings.TrimSuffix(pathPattern, "/*")
		if base == "" {
			return true
		}
		return path == base || strings.HasPrefix(path, base+"/")
	}

	return path == normalizeRemotePath(pathPattern)
}

func canReadPathForScope(scope, path string) bool {
	scope = strings.ToLower(strings.TrimSpace(scope))
	if scope == "" {
		return false
	}
	if scope == "fs:read" {
		return true
	}
	parts := strings.Split(scope, ":")
	if len(parts) < 3 {
		return false
	}
	plane := strings.ToLower(strings.TrimSpace(parts[0]))
	resource := strings.ToLower(strings.TrimSpace(parts[1]))
	action := strings.ToLower(strings.TrimSpace(parts[2]))
	if plane != "relayfile" && plane != "*" {
		return false
	}
	if resource != "fs" && resource != "*" {
		return false
	}
	if action != "read" && action != "manage" && action != "*" {
		return false
	}

	pathPattern := ""
	if len(parts) >= 4 {
		pathPattern = strings.TrimSpace(parts[3])
	}
	if pathPattern == "" || pathPattern == "*" {
		return true
	}
	pathPattern = normalizeRemotePath(pathPattern)
	if pathPattern == "/" {
		return true
	}
	if strings.HasSuffix(pathPattern, "/*") {
		prefix := strings.TrimSuffix(pathPattern, "/*")
		if prefix == "" {
			return true
		}
		return path == prefix || strings.HasPrefix(path, prefix+"/")
	}

	return path == pathPattern
}

func assertStateMarksPathDenied(t *testing.T, stateFile, remotePath string) {
	t.Helper()
	data, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("read state file failed: %v", err)
	}
	var raw struct {
		Files map[string]json.RawMessage `json:"files"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal state failed: %v", err)
	}
	blob, ok := raw.Files[remotePath]
	if !ok {
		t.Fatalf("expected state file to track path %q", remotePath)
	}
	var entry struct {
		Denied *bool `json:"denied"`
	}
	if err := json.Unmarshal(blob, &entry); err != nil {
		t.Fatalf("unmarshal state entry failed: %v", err)
	}
	if entry.Denied == nil || !*entry.Denied {
		t.Fatalf("expected state path %q marked denied", remotePath)
	}
}

func readPublicState(t *testing.T, localDir string) publicState {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(localDir, ".relay", "state.json"))
	if err != nil {
		t.Fatalf("read public state failed: %v", err)
	}
	var state publicState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("unmarshal public state failed: %v", err)
	}
	return state
}

func readPendingOutboxRecordsForTest(t *testing.T, localDir string) []outboxRecord {
	t.Helper()
	return readOutboxRecordsInDirForTest(t, filepath.Join(localDir, ".relay", "outbox", "pending"))
}

func readOutboxRecordsInDirForTest(t *testing.T, dir string) []outboxRecord {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatalf("read outbox dir %s failed: %v", dir, err)
	}
	records := make([]outboxRecord, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("read outbox record failed: %v", err)
		}
		var record outboxRecord
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatalf("unmarshal outbox record failed: %v", err)
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].CommandID < records[j].CommandID })
	return records
}

func forcePendingOutboxDueForTest(t *testing.T, localDir string) outboxRecord {
	t.Helper()
	records := readPendingOutboxRecordsForTest(t, localDir)
	if len(records) != 1 {
		t.Fatalf("expected one pending outbox record, got %+v", records)
	}
	record := records[0]
	record.NextAttemptAt = time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)
	record.NeedsAttention = false
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal outbox record failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localDir, ".relay", "outbox", "pending", record.CommandID+".json"), data, 0o644); err != nil {
		t.Fatalf("write outbox record failed: %v", err)
	}
	return record
}

func assertLocalFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read local file %s failed: %v", path, err)
	}
	if !bytes.Equal(data, want) {
		t.Fatalf("expected %s to contain %v, got %v", path, want, data)
	}
}

func writeMountState(stateFile string, state mountState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return os.WriteFile(stateFile, data, 0o644)
}

func waitForLocalContent(t *testing.T, path, want string) {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && string(data) == want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}

	assertLocalFileContent(t, path, want)
}

func writeMountsyncRemoteFile(t *testing.T, client *http.Client, baseURL, token, workspaceID, path, baseRevision, content string) {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"contentType": "text/markdown",
		"content":     content,
	})
	if err != nil {
		t.Fatalf("marshal remote file body failed: %v", err)
	}

	req, err := http.NewRequest(http.MethodPut, baseURL+"/v1/workspaces/"+workspaceID+"/fs/file?path="+url.QueryEscape(path), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build remote file request failed: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Correlation-Id", correlationID())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", baseRevision)

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("write remote file request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200/202 writing remote file, got %d (%s)", resp.StatusCode, strings.TrimSpace(string(payload)))
	}
}

const mountsyncTestJWTKID = "mountsync-test-kid"

var (
	mountsyncTestJWKSOnce   sync.Once
	mountsyncTestJWKSURL    string
	mountsyncTestPrivateKey *rsa.PrivateKey
)

func ensureMountsyncJWTVerifier(t testing.TB) {
	t.Helper()

	mountsyncTestJWKSOnce.Do(func() {
		privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(fmt.Sprintf("generate rsa key: %v", err))
		}
		mountsyncTestPrivateKey = privateKey

		jwksServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			exponent := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(privateKey.PublicKey.E)).Bytes())
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{
					{
						"kid": mountsyncTestJWTKID,
						"kty": "RSA",
						"alg": "RS256",
						"use": "sig",
						"n":   base64.RawURLEncoding.EncodeToString(privateKey.PublicKey.N.Bytes()),
						"e":   exponent,
					},
				},
			})
		}))
		mountsyncTestJWKSURL = jwksServer.URL
	})
}

func newMountsyncAPIHandler(t testing.TB, store *relayfile.Store) http.Handler {
	t.Helper()
	ensureMountsyncJWTVerifier(t)

	handler, err := httpapi.NewServerWithConfig(store, httpapi.ServerConfig{
		JWKSURL:          mountsyncTestJWKSURL,
		JWKSFetchTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new mountsync api handler: %v", err)
	}
	return handler
}

func mustMountsyncTestJWT(t testing.TB, secret, workspaceID, agentName string, scopes []string, exp time.Time) string {
	t.Helper()
	_ = secret
	ensureMountsyncJWTVerifier(t)

	headerBytes, err := json.Marshal(map[string]any{
		"alg": "RS256",
		"typ": "JWT",
		"kid": mountsyncTestJWTKID,
	})
	if err != nil {
		t.Fatalf("marshal jwt header: %v", err)
	}
	payloadBytes, err := json.Marshal(map[string]any{
		"wks":          workspaceID,
		"workspace_id": workspaceID,
		"sub":          agentName,
		"agent_name":   agentName,
		"scopes":       scopes,
		"exp":          exp.Unix(),
		"aud":          "relayfile",
	})
	if err != nil {
		t.Fatalf("marshal jwt payload: %v", err)
	}

	h := base64.RawURLEncoding.EncodeToString(headerBytes)
	p := base64.RawURLEncoding.EncodeToString(payloadBytes)
	signingInput := h + "." + p

	sum := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, mountsyncTestPrivateKey, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func (c *fakeClient) appendEvent(eventType, path, revision string) {
	c.eventCounter++
	c.events = append(c.events, FilesystemEvent{
		EventID:  fmt.Sprintf("evt_%d", c.eventCounter),
		Type:     eventType,
		Path:     path,
		Revision: revision,
	})
}

func (c *fakeClient) appendEventWithHash(eventType, path, revision, contentHash string) {
	c.eventCounter++
	c.events = append(c.events, FilesystemEvent{
		EventID:     fmt.Sprintf("evt_%d", c.eventCounter),
		Type:        eventType,
		Path:        path,
		Revision:    revision,
		ContentHash: contentHash,
	})
}

// TestPullDetectsRevReuseViaContentHash exercises end-to-end recovery when
// the cloud reuses a revision identifier with new content. file.updated
// events are unconditionally added to the changed set today, so this test
// would still pass even with the ContentHash cross-check removed; what it
// validates is that applyRemoteFile re-hashes content and overwrites stale
// local data when the cloud serves divergent bytes under a reused rev.
// The ContentHash cross-check itself is a logging hook — see syncer.go
// line ~1640 — which surfaces the rev-reuse anomaly to operators without
// changing the changed-set membership.
func TestPullDetectsRevReuseViaContentHash(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_96",
				ContentType: "text/markdown",
				Content:     "# A original",
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_1",
				Type:     "file.created",
				Path:     "/notion/Docs/A.md",
				Revision: "rev_96",
			},
		},
		revisionCounter: 96,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_rev_reuse",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		// Disable periodic full pull so we isolate the cross-check path.
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	localFile := filepath.Join(localDir, "Docs", "A.md")
	if data, err := os.ReadFile(localFile); err != nil || string(data) != "# A original" {
		t.Fatalf("expected initial content mirrored, got %q err=%v", string(data), err)
	}

	// Simulate the cloud bug: rev_96 is reused, but the content has
	// changed. The events feed surfaces the new ContentHash so the daemon
	// can detect the drift even though tracked.Revision == event.Revision.
	newContent := "# A reused-rev"
	newHash := hashBytes([]byte(newContent))
	client.files["/notion/Docs/A.md"] = RemoteFile{
		Path:        "/notion/Docs/A.md",
		Revision:    "rev_96", // intentionally reused
		ContentType: "text/markdown",
		Content:     newContent,
		ContentHash: newHash,
	}
	client.appendEventWithHash("file.updated", "/notion/Docs/A.md", "rev_96", newHash)

	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("incremental sync after rev reuse failed: %v", err)
	}

	data, err := os.ReadFile(localFile)
	if err != nil {
		t.Fatalf("read local after rev reuse: %v", err)
	}
	if string(data) != newContent {
		t.Fatalf("expected ContentHash divergence to trigger re-fetch; got %q want %q", string(data), newContent)
	}
}

func TestPullRemoteIncrementalSkipsReadFileWhenLocalHashMatchesContentHash(t *testing.T) {
	content := "# A"
	remotePath := "/notion/Docs/A.md"
	contentHash := hashString(content)
	client := &fakeClient{
		files: map[string]RemoteFile{
			remotePath: {
				Path:        remotePath,
				Revision:    "rev_2",
				ContentType: "text/markdown",
				Content:     content,
				ContentHash: contentHash,
			},
		},
		events: []FilesystemEvent{
			{
				EventID:     "evt_1",
				Type:        "file.updated",
				Path:        remotePath,
				Revision:    "rev_2",
				ContentHash: contentHash,
			},
		},
		revisionCounter: 2,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "Docs", "A.md")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local dir failed: %v", err)
	}
	if err := os.WriteFile(localPath, []byte(content), 0o644); err != nil {
		t.Fatalf("seed local file failed: %v", err)
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_incremental_skip_hash",
		RemoteRoot:       "/notion",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files: map[string]trackedFile{
			remotePath: {
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Hash:        contentHash,
			},
		},
		EventsCursor:      "evt_0",
		BootstrapComplete: true,
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("incremental sync failed: %v", err)
	}

	if got := client.requestedReadCalls(); got != 0 {
		t.Fatalf("expected matching incremental contentHash to skip ReadFile, got %d read(s)", got)
	}
	tracked := syncer.state.Files[remotePath]
	if tracked.Revision != "rev_2" || tracked.Hash != contentHash || tracked.Dirty {
		t.Fatalf("unexpected tracked state after incremental skip: %+v", tracked)
	}
	assertLocalFileContent(t, localPath, content)
}

// TestPullPeriodicFullCycle asserts that every Nth incremental cycle, a
// full tree pull is forced even when the events cursor is healthy. This is
// the "trust but verify" mitigation for environments where the cloud has
// not yet been updated to surface ContentHash. The full pull self-heals
// any stale state because applyRemoteFile re-hashes content and overwrites
// when on-disk hashes diverge.
//
// Note: each post-bootstrap cycle in this test appends a fresh event so
// that the skip-if-no-events short-circuit (see pullRemote) does not
// suppress incremental pulls. The periodic full-pull cadence is gated on
// non-empty cycles; that is by design — when nothing has happened, there
// is nothing to verify, and forcing a full-tree fetch on a quiet
// workspace was the cause of the production reconcile-stall failure mode.
func TestPullPeriodicFullCycle(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_1",
				Type:     "file.created",
				Path:     "/notion/Docs/A.md",
				Revision: "rev_1",
			},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	const everyN = 3
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_periodic_full",
		RemoteRoot:    "/notion",
		LocalRoot:     localDir,
		FullPullEvery: everyN,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	// First sync bootstraps via full pull (EventsCursor empty).
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("bootstrap sync: %v", err)
	}
	if client.listTreeCalls != 1 {
		t.Fatalf("expected 1 list-tree call after bootstrap, got %d", client.listTreeCalls)
	}

	// Subsequent syncs should run incremental. The Nth one (cycles >= N)
	// should force a full pull. Counter increments before the check, so
	// the Nth incremental call (3rd post-bootstrap sync) triggers the
	// forced pull. Append a fresh event before each cycle so that the
	// skip-if-no-events short-circuit does not suppress the incremental
	// pull and prevent the cadence counter from advancing.
	for i := 1; i < everyN; i++ {
		client.appendEvent("file.updated", "/notion/Docs/A.md", fmt.Sprintf("rev_step_%d", i))
		if err := syncer.SyncOnce(context.Background()); err != nil {
			t.Fatalf("incremental sync %d: %v", i, err)
		}
	}
	if client.listTreeCalls != 1 {
		t.Fatalf("expected list-tree calls to stay at 1 across %d incremental cycles, got %d", everyN-1, client.listTreeCalls)
	}

	// Nth incremental cycle: forces a full tree pull regardless of cursor
	// health. Again, append an event so the cycle is non-empty.
	client.appendEvent("file.updated", "/notion/Docs/A.md", "rev_step_full")
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("forced periodic full pull sync: %v", err)
	}
	if client.listTreeCalls != 2 {
		t.Fatalf("expected periodic full pull to bump list-tree calls to 2, got %d", client.listTreeCalls)
	}

	// Counter resets — next cycle should be incremental again. With no
	// new events, the cycle short-circuits before any incremental work,
	// so list-tree count is unchanged.
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("post-reset incremental sync: %v", err)
	}
	if client.listTreeCalls != 2 {
		t.Fatalf("expected counter reset (no list-tree on cycle after periodic full pull); got %d", client.listTreeCalls)
	}
}

// TestPullShortCircuitsWhenNoNewEvents pins the reconcile-stall fix.
//
// Pre-fix, every reconcile cycle on a workspace past the periodic
// full-pull cadence (defaultFullPullEvery cycles) would fire a
// pullRemoteFullTree, which on workspaces with hundreds of files
// performs N+1 sequential ReadFile calls and routinely exceeds the
// per-cycle 15s deadline (RELAYFILE_MOUNT_TIMEOUT). On Notion-shaped
// workspaces (132 pages), this manifested as repeating log lines:
//
//	mount sync cycle failed: context deadline exceeded
//	mount stalled: no successful reconcile for 10m
//
// Post-fix, pullRemote consults the events feed first with limit=1.
// When ListEvents reports no new events since the cursor, the cycle
// returns immediately without touching ListTree, ExportFiles, or
// ReadFile. Only the cheap ListEvents probe is on the hot path.
func TestPullShortCircuitsWhenNoNewEvents(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_1",
				Type:     "file.created",
				Path:     "/notion/Docs/A.md",
				Revision: "rev_1",
			},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_short_circuit",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		// Disable the periodic full-pull cadence so this test isolates
		// the quiet-cycle short-circuit itself.
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	// Bootstrap. This fires the initial full pull and resolves the
	// events cursor.
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("bootstrap sync: %v", err)
	}
	listTreeAtBootstrap := client.listTreeCalls
	readFileAtBootstrap := client.requestedReadCalls()

	// Reset the events probe counter so we can measure post-bootstrap
	// short-circuit calls in isolation.
	client.listEventsCalls = 0

	// Run several quiet reconcile cycles with periodic full pulls disabled.
	// With no new events on the
	// feed, each cycle should:
	//   1. Issue exactly one ListEvents probe.
	//   2. NOT issue a ListTree call (would block reconcile on huge
	//      workspaces).
	//   3. NOT issue any ReadFile calls.
	//   4. Mark the cycle successful so status does not report a stall.
	const quietCycles = 5
	for i := 0; i < quietCycles; i++ {
		if err := syncer.Reconcile(context.Background()); err != nil {
			t.Fatalf("quiet reconcile %d: %v", i, err)
		}
	}

	if client.listEventsCalls != quietCycles {
		t.Fatalf("expected exactly %d ListEvents probes (one per quiet cycle); got %d",
			quietCycles, client.listEventsCalls)
	}
	if client.listTreeCalls != listTreeAtBootstrap {
		t.Fatalf("expected no full-tree pulls during quiet cycles; list-tree went %d -> %d",
			listTreeAtBootstrap, client.listTreeCalls)
	}
	if got := client.requestedReadCalls(); got != readFileAtBootstrap {
		t.Fatalf("expected no ReadFile calls during quiet cycles; read-file went %d -> %d",
			readFileAtBootstrap, got)
	}

	// Confirm the short-circuit still bumps LastSuccessfulReconcileAt
	// so the daemon's stall detector stays clear.
	status := readPublicState(t, localDir)
	if strings.TrimSpace(status.LastSuccessfulReconcileAt) == "" {
		t.Fatalf("expected short-circuited cycle to mark sync success; got empty LastSuccessfulReconcileAt")
	}

	// And once a real event arrives, the next reconcile must do work
	// (no stale short-circuit).
	client.files["/notion/Docs/A.md"] = RemoteFile{
		Path:        "/notion/Docs/A.md",
		Revision:    "rev_2",
		ContentType: "text/markdown",
		Content:     "# A v2",
	}
	client.appendEvent("file.updated", "/notion/Docs/A.md", "rev_2")
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile with new event: %v", err)
	}
	if got := client.requestedReadCalls(); got <= readFileAtBootstrap {
		t.Fatalf("expected new event to trigger ReadFile; read-file count %d", got)
	}
	data, err := os.ReadFile(filepath.Join(localDir, "Docs", "A.md"))
	if err != nil {
		t.Fatalf("read mirrored file: %v", err)
	}
	if string(data) != "# A v2" {
		t.Fatalf("expected mirrored file to update after event; got %q", string(data))
	}
}

func TestPullRemoteIncrementalPersistsAppliedPageCursorOnListEventsError(t *testing.T) {
	files := map[string]RemoteFile{}
	pageLimit := defaultIncrementalEventPageLimit
	events := make([]FilesystemEvent, 0, pageLimit+1)
	for i := 1; i <= pageLimit+1; i++ {
		remotePath := fmt.Sprintf("/notion/Docs/%03d.md", i)
		revision := fmt.Sprintf("rev_%03d", i)
		files[remotePath] = RemoteFile{
			Path:        remotePath,
			Revision:    revision,
			ContentType: "text/markdown",
			Content:     fmt.Sprintf("# %03d", i),
		}
		events = append(events, FilesystemEvent{
			EventID:  fmt.Sprintf("evt_%03d", i),
			Type:     "file.created",
			Path:     remotePath,
			Revision: revision,
		})
	}
	localDir := t.TempDir()
	statePath := filepath.Join(localDir, ".relayfile-mount-state.json")
	var checkpointErr error
	var sawResumeCursor bool
	client := &fakeClient{
		files:                      files,
		events:                     events,
		revisionCounter:            pageLimit + 1,
		eventCounter:               pageLimit + 1,
		listEventsErrAfter:         2,
		listEventsErr:              context.DeadlineExceeded,
		listEventsNextCursorByCall: map[int]string{2: "cursor_after_page"},
		eventCursorAliases:         map[string]string{"cursor_after_page": fmt.Sprintf("evt_%03d", pageLimit)},
		listEventsHook: func(call int, cursor string, limit int) {
			if call == 2 && limit != defaultIncrementalEventPageLimit {
				checkpointErr = fmt.Errorf("incremental ListEvents limit = %d, want %d", limit, defaultIncrementalEventPageLimit)
			}
			if call == 3 && cursor == "cursor_after_page" {
				sawResumeCursor = true
			}
			if call != 3 {
				return
			}
			data, err := os.ReadFile(statePath)
			if err != nil {
				checkpointErr = fmt.Errorf("read persisted checkpoint before next page: %w", err)
				return
			}
			var persisted mountState
			if err := json.Unmarshal(data, &persisted); err != nil {
				checkpointErr = fmt.Errorf("unmarshal persisted checkpoint before next page: %w", err)
				return
			}
			if persisted.EventsCursor != "cursor_after_page" {
				checkpointErr = fmt.Errorf("persisted EventsCursor before next page = %q, want cursor_after_page", persisted.EventsCursor)
				return
			}
			if persisted.IncrementalCheckpoint != nil {
				checkpointErr = fmt.Errorf("persisted IncrementalCheckpoint before next page = %#v, want nil", persisted.IncrementalCheckpoint)
			}
		},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_backlog",
		RemoteRoot:       "/notion",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files:             map[string]trackedFile{},
		EventsCursor:      "evt_000",
		BootstrapComplete: true,
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("expected list-events deadline after first applied page to end cleanly after cursor checkpoint, got %v", err)
	}
	if checkpointErr != nil {
		t.Fatal(checkpointErr)
	}
	if !sawResumeCursor {
		t.Fatalf("expected next ListEvents request to use persisted feed resume cursor")
	}
	if got := syncer.state.EventsCursor; got != "cursor_after_page" {
		t.Fatalf("EventsCursor = %q, want first applied page cursor cursor_after_page", got)
	}
	if syncer.state.LastError != nil {
		t.Fatalf("expected checkpointed deadline to avoid recording a sync error, got %#v", syncer.state.LastError)
	}
	if !syncer.state.IncrementalBacklogDraining {
		t.Fatalf("expected backlog-draining state while event feed still has more pages")
	}
	status := readPublicState(t, localDir)
	if status.Status != "syncing" || !status.States.Syncing {
		t.Fatalf("expected public state to report syncing while draining backlog, got %+v", status)
	}
	if strings.TrimSpace(status.LastSuccessfulReconcileAt) != "" {
		t.Fatalf("partial backlog progress should not advance LastSuccessfulReconcileAt, got %q", status.LastSuccessfulReconcileAt)
	}
	if _, err := os.ReadFile(filepath.Join(localDir, "Docs", fmt.Sprintf("%03d.md", pageLimit))); err != nil {
		t.Fatalf("expected page-one file to be applied before cursor advance: %v", err)
	}
	if _, err := os.ReadFile(filepath.Join(localDir, "Docs", fmt.Sprintf("%03d.md", pageLimit+1))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("event after failed page should not be applied yet; stat err=%v", err)
	}

	client.listEventsErr = nil
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile after backlog error failed: %v", err)
	}
	wantFinalCursor := fmt.Sprintf("evt_%03d", pageLimit+1)
	if got := syncer.state.EventsCursor; got != wantFinalCursor {
		t.Fatalf("EventsCursor = %q, want final cursor %s", got, wantFinalCursor)
	}
	if syncer.state.IncrementalBacklogDraining {
		t.Fatalf("expected backlog-draining state to clear after reaching feed tail")
	}
	status = readPublicState(t, localDir)
	if status.Status != "ready" || status.States.Syncing {
		t.Fatalf("expected public state to return ready after reaching feed tail, got %+v", status)
	}
	if strings.TrimSpace(status.LastSuccessfulReconcileAt) == "" {
		t.Fatalf("expected completed backlog sync to mark LastSuccessfulReconcileAt")
	}
	data, err := os.ReadFile(filepath.Join(localDir, "Docs", fmt.Sprintf("%03d.md", pageLimit+1)))
	if err != nil {
		t.Fatalf("expected remaining event to apply on retry: %v", err)
	}
	wantContent := fmt.Sprintf("# %03d", pageLimit+1)
	if string(data) != wantContent {
		t.Fatalf("unexpected remaining file content: %q", data)
	}
}

func TestPullRemoteIncrementalReturnsDeadlineWhenNoPageProgress(t *testing.T) {
	client := &fakeClient{
		files:              map[string]RemoteFile{},
		events:             []FilesystemEvent{{EventID: "evt_001", Type: "file.created", Path: "/notion/Docs/001.md", Revision: "rev_001"}},
		listEventsErrAfter: 0,
		listEventsErr:      context.DeadlineExceeded,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_no_progress_deadline",
		RemoteRoot:       "/notion",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files:             map[string]trackedFile{},
		EventsCursor:      "evt_000",
		BootstrapComplete: true,
	}

	err = syncer.Reconcile(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline before page progress to be returned, got %v", err)
	}
	if got := syncer.state.EventsCursor; got != "evt_000" {
		t.Fatalf("EventsCursor = %q, want unchanged evt_000", got)
	}
	if syncer.state.IncrementalBacklogDraining {
		t.Fatalf("deadline before page progress should not mark backlog draining")
	}
	if syncer.state.LastError == nil {
		t.Fatalf("expected no-progress deadline to record LastError")
	}
	status := readPublicState(t, localDir)
	if status.LastError == nil || status.Status == "syncing" || status.States.Syncing {
		t.Fatalf("expected public state to record no-progress error without syncing status, got %+v", status)
	}
}

func TestPullRemoteCursorExpiredClearsWatermarkAndBootstraps(t *testing.T) {
	localDir := t.TempDir()
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/fresh.md": {
				Path:        "/notion/Docs/fresh.md",
				Revision:    "rev_fresh",
				ContentType: "text/markdown",
				Content:     "# Fresh\n",
			},
		},
		events: []FilesystemEvent{{
			EventID: "evt_fresh", Type: "file.updated",
			Path: "/notion/Docs/fresh.md", Revision: "rev_fresh",
		}},
		listEventsErrAfter: 0,
		listEventsErr: &HTTPError{
			StatusCode: http.StatusGone,
			Code:       "cursor_expired",
			Action:     "full_resync",
			Message:    "event cursor is no longer available",
		},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_cursor_expired",
		RemoteRoot:       "/notion",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewSyncer: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files: map[string]trackedFile{
			"/notion/Docs/stale.md": {Revision: "rev_stale"},
		},
		EventsCursor:      "evt_pruned",
		BootstrapComplete: true,
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("cursor-expired reconcile should perform full resync: %v", err)
	}
	if got := syncer.state.EventsCursor; got != "evt_fresh" {
		t.Fatalf("EventsCursor = %q, want resynced evt_fresh", got)
	}
	if client.listTreeCalls == 0 {
		t.Fatal("cursor expiry did not enter the full-tree resync path")
	}
}

func TestPullRemoteIncrementalResumesWithinAppliedPage(t *testing.T) {
	files := map[string]RemoteFile{}
	events := make([]FilesystemEvent, 0, 10)
	for i := 1; i <= 10; i++ {
		remotePath := fmt.Sprintf("/notion/Docs/%03d.md", i)
		revision := fmt.Sprintf("rev_%03d", i)
		files[remotePath] = RemoteFile{
			Path:        remotePath,
			Revision:    revision,
			ContentType: "text/markdown",
			Content:     fmt.Sprintf("# %03d", i),
		}
		events = append(events, FilesystemEvent{
			EventID:  fmt.Sprintf("evt_%03d", i),
			Type:     "file.created",
			Path:     remotePath,
			Revision: revision,
		})
	}
	client := &fakeClient{
		files:           files,
		events:          events,
		revisionCounter: 10,
		eventCounter:    10,
		readFileErrByPath: map[string]error{
			"/notion/Docs/004.md": context.DeadlineExceeded,
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_page_resume",
		RemoteRoot:       "/notion",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files:             map[string]trackedFile{},
		EventsCursor:      "evt_000",
		BootstrapComplete: true,
	}

	err = syncer.Reconcile(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected read-file deadline inside first page, got %v", err)
	}
	if got := syncer.state.EventsCursor; got != "evt_000" {
		t.Fatalf("EventsCursor should stay on the unapplied page cursor; got %q", got)
	}
	if syncer.state.IncrementalCheckpoint == nil {
		t.Fatalf("expected checkpoint after partial page")
	}
	if checkpoint := *syncer.state.IncrementalCheckpoint; checkpoint.Cursor != "evt_000" ||
		checkpoint.PageCursor != "evt_010" ||
		checkpoint.Phase != "changed" ||
		checkpoint.Path != "/notion/Docs/003.md" {
		t.Fatalf("unexpected checkpoint after partial page: %#v", checkpoint)
	}
	var persisted mountState
	stateBytes, err := os.ReadFile(filepath.Join(localDir, ".relayfile-mount-state.json"))
	if err != nil {
		t.Fatalf("read persisted partial-page checkpoint: %v", err)
	}
	if err := json.Unmarshal(stateBytes, &persisted); err != nil {
		t.Fatalf("unmarshal persisted partial-page checkpoint: %v", err)
	}
	if checkpoint := persisted.IncrementalCheckpoint; checkpoint == nil ||
		checkpoint.Cursor != "evt_000" ||
		checkpoint.PageCursor != "evt_010" ||
		checkpoint.Phase != "changed" ||
		checkpoint.Path != "/notion/Docs/003.md" {
		t.Fatalf("unexpected persisted checkpoint after partial page: %#v", checkpoint)
	}
	for i := 1; i <= 3; i++ {
		path := filepath.Join(localDir, "Docs", fmt.Sprintf("%03d.md", i))
		if _, err := os.ReadFile(path); err != nil {
			t.Fatalf("expected file %03d to be applied before timeout: %v", i, err)
		}
	}

	client.readFileErrByPath = nil
	before := make(map[string]int, len(client.readFileCallsByPath))
	for path, calls := range client.readFileCallsByPath {
		before[path] = calls
	}
	resumedSyncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_page_resume",
		RemoteRoot:       "/notion",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new resumed syncer failed: %v", err)
	}
	if err := resumedSyncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile after partial page failed: %v", err)
	}
	for i := 1; i <= 3; i++ {
		remotePath := fmt.Sprintf("/notion/Docs/%03d.md", i)
		if got := client.readFileCallsByPath[remotePath]; got != before[remotePath] {
			t.Fatalf("expected %s to be skipped on resume; read calls went %d -> %d", remotePath, before[remotePath], got)
		}
	}
	if got := client.readFileCallsByPath["/notion/Docs/004.md"]; got == 0 {
		t.Fatalf("expected resume to continue after checkpoint path")
	}
	if got := resumedSyncer.state.EventsCursor; got != "evt_010" {
		t.Fatalf("EventsCursor = %q, want completed page cursor evt_010", got)
	}
	if checkpoint := resumedSyncer.state.IncrementalCheckpoint; checkpoint != nil {
		t.Fatalf("expected checkpoint to clear after completed page, got %#v", checkpoint)
	}
	data, err := os.ReadFile(filepath.Join(localDir, "Docs", "010.md"))
	if err != nil {
		t.Fatalf("expected final file to apply on resume: %v", err)
	}
	if string(data) != "# 010" {
		t.Fatalf("unexpected final file content: %q", data)
	}
}

func TestPullRemoteIncrementalChangedPath404RetriesWithoutAdvancingCursor(t *testing.T) {
	files := map[string]RemoteFile{
		"/notion/Docs/001.md": {
			Path:        "/notion/Docs/001.md",
			Revision:    "rev_001",
			ContentType: "text/markdown",
			Content:     "# 001",
		},
		"/notion/Docs/003.md": {
			Path:        "/notion/Docs/003.md",
			Revision:    "rev_003",
			ContentType: "text/markdown",
			Content:     "# 003",
		},
	}
	client := &fakeClient{
		files: files,
		events: []FilesystemEvent{
			{EventID: "evt_001", Type: "file.updated", Path: "/notion/Docs/001.md", Revision: "rev_001"},
			{EventID: "evt_002", Type: "file.updated", Path: "/notion/Docs/002.md", Revision: "rev_002"},
			{EventID: "evt_003", Type: "file.updated", Path: "/notion/Docs/003.md", Revision: "rev_003"},
		},
		revisionCounter: 3,
		eventCounter:    3,
	}
	localDir := t.TempDir()
	missingPath := filepath.Join(localDir, "Docs", "002.md")
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_changed_404_retry",
		RemoteRoot:       "/notion",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files: map[string]trackedFile{
			"/notion/Docs/002.md": {
				Revision:    "rev_old",
				ContentType: "text/markdown",
				Hash:        hashBytes([]byte("# stale")),
			},
		},
		EventsCursor:      "evt_000",
		BootstrapComplete: true,
	}

	err = syncer.Reconcile(context.Background())
	var notReadyErr *IncrementalReadNotReadyError
	if !errors.As(err, &notReadyErr) || notReadyErr.Path != "/notion/Docs/002.md" {
		t.Fatalf("expected changed-path 404 to fail the cycle for retry, got %v (listEvents=%d readFile=%d readsByPath=%v)", err, client.listEventsCalls, client.readFileCalls, client.readFileCallsByPath)
	}
	if got := syncer.state.EventsCursor; got != "evt_000" {
		t.Fatalf("EventsCursor = %q, want unchanged evt_000", got)
	}
	if _, err := os.Stat(missingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unreadable changed path to remain absent locally; stat err=%v", err)
	}
	if _, ok := syncer.state.Files["/notion/Docs/002.md"]; !ok {
		t.Fatalf("expected 404 changed path to remain tracked for retry")
	}
	if _, ok := syncer.state.IncrementalReadNotReadySince["/notion/Docs/002.md"]; !ok {
		t.Fatalf("expected read-not-ready timestamp to be recorded for retry")
	}
	if checkpoint := syncer.state.IncrementalCheckpoint; checkpoint == nil ||
		checkpoint.Phase != "changed" ||
		checkpoint.Path != "/notion/Docs/001.md" {
		t.Fatalf("unexpected checkpoint before unreadable changed path: %#v", checkpoint)
	}
	stateBytes, err := os.ReadFile(filepath.Join(localDir, ".relayfile-mount-state.json"))
	if err != nil {
		t.Fatalf("read persisted retry checkpoint: %v", err)
	}
	var persisted mountState
	if err := json.Unmarshal(stateBytes, &persisted); err != nil {
		t.Fatalf("unmarshal persisted retry checkpoint: %v", err)
	}
	if persisted.EventsCursor != "evt_000" {
		t.Fatalf("persisted EventsCursor = %q, want unchanged evt_000", persisted.EventsCursor)
	}
	if _, ok := persisted.IncrementalReadNotReadySince["/notion/Docs/002.md"]; !ok {
		t.Fatalf("expected persisted read-not-ready timestamp for retry")
	}
	if checkpoint := persisted.IncrementalCheckpoint; checkpoint == nil ||
		checkpoint.Phase != "changed" ||
		checkpoint.Path != "/notion/Docs/001.md" {
		t.Fatalf("unexpected persisted retry checkpoint: %#v", checkpoint)
	}

	beforeFirstReads := client.readFileCallsByPath["/notion/Docs/001.md"]
	client.files["/notion/Docs/002.md"] = RemoteFile{
		Path:        "/notion/Docs/002.md",
		Revision:    "rev_002",
		ContentType: "text/markdown",
		Content:     "# 002",
	}
	resumedSyncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_changed_404_retry",
		RemoteRoot:       "/notion",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new resumed syncer failed: %v", err)
	}
	if err := resumedSyncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile after changed path became readable failed: %v", err)
	}
	if got := client.readFileCallsByPath["/notion/Docs/001.md"]; got != beforeFirstReads {
		t.Fatalf("expected checkpointed path to be skipped on resume; read calls went %d -> %d", beforeFirstReads, got)
	}
	if got := resumedSyncer.state.EventsCursor; got != "evt_003" {
		t.Fatalf("EventsCursor = %q, want completed page cursor evt_003", got)
	}
	if checkpoint := resumedSyncer.state.IncrementalCheckpoint; checkpoint != nil {
		t.Fatalf("expected checkpoint to clear after completed page, got %#v", checkpoint)
	}
	if resumedSyncer.state.IncrementalReadNotReadySince != nil {
		t.Fatalf("expected read-not-ready state to clear after materialization, got %#v", resumedSyncer.state.IncrementalReadNotReadySince)
	}
	assertLocalFileContent(t, missingPath, "# 002")
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "003.md"), "# 003")
}

// TestPullRemoteIncrementalDrainsStaleAliasEventsInOneCycle verifies the
// stuck-event drain (AR-272 Part 2a): a read 404 on a provider-layout-alias
// path (by-state index) is treated as a stale event and skipped immediately,
// so a single cycle chews through several consecutive stuck events instead of
// exiting after the first one. Real (non-alias) records on either side of the
// stuck run are still applied.
func TestPullRemoteIncrementalDrainsStaleAliasEventsInOneCycle(t *testing.T) {
	files := map[string]RemoteFile{
		"/linear/issues/AR-1.json": {
			Path:        "/linear/issues/AR-1.json",
			Revision:    "rev_001",
			ContentType: "application/json",
			Content:     `{"id":"AR-1"}`,
		},
		"/linear/issues/AR-4.json": {
			Path:        "/linear/issues/AR-4.json",
			Revision:    "rev_004",
			ContentType: "application/json",
			Content:     `{"id":"AR-4"}`,
		},
	}
	client := &fakeClient{
		files: files,
		events: []FilesystemEvent{
			{EventID: "evt_001", Type: "file.updated", Path: "/linear/issues/AR-1.json", Revision: "rev_001"},
			// Two by-state alias paths the emitter dropped when the issues
			// left ready-for-agent — the events feed still carries them, and
			// reads 404. These are the stuck-event class.
			{EventID: "evt_002", Type: "file.updated", Path: "/linear/issues/by-state/ready-for-agent/AR-2.json", Revision: "rev_002"},
			{EventID: "evt_003", Type: "file.updated", Path: "/linear/issues/by-state/ready-for-agent/AR-3.json", Revision: "rev_003"},
			{EventID: "evt_004", Type: "file.updated", Path: "/linear/issues/AR-4.json", Revision: "rev_004"},
		},
		revisionCounter: 4,
		eventCounter:    4,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_alias_drain",
		RemoteRoot:       "/linear",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files:             map[string]trackedFile{},
		EventsCursor:      "evt_000",
		BootstrapComplete: true,
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("expected stale alias events to drain in one cycle, got %v", err)
	}
	if got := syncer.state.EventsCursor; got != "evt_004" {
		t.Fatalf("EventsCursor = %q, want fully-drained evt_004", got)
	}
	if got := syncer.StaleAliasSkips(); got != 2 {
		t.Fatalf("StaleAliasSkips = %d, want 2", got)
	}
	if syncer.state.IncrementalReadNotReadySince != nil {
		t.Fatalf("expected no read-not-ready timestamps for stale alias paths, got %#v", syncer.state.IncrementalReadNotReadySince)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "issues", "AR-1.json"), `{"id":"AR-1"}`)
	assertLocalFileContent(t, filepath.Join(localDir, "issues", "AR-4.json"), `{"id":"AR-4"}`)
}

// TestSkipStuckDropsConsecutiveUnreadableEvents verifies the operator escape
// hatch (AR-272 Part 2b): SkipStuck advances the events cursor past every
// read-404 event — including non-alias canonical paths — without waiting the
// read-not-ready TTL, and reports the number skipped.
func TestSkipStuckDropsConsecutiveUnreadableEvents(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/004.md": {
				Path:        "/notion/Docs/004.md",
				Revision:    "rev_004",
				ContentType: "text/markdown",
				Content:     "# 004",
			},
		},
		events: []FilesystemEvent{
			// Non-alias canonical paths that 404 — normally these retry for
			// the full TTL; skip-stuck drops them immediately.
			{EventID: "evt_001", Type: "file.updated", Path: "/notion/Docs/001.md", Revision: "rev_001"},
			{EventID: "evt_002", Type: "file.updated", Path: "/notion/Docs/002.md", Revision: "rev_002"},
			{EventID: "evt_003", Type: "file.updated", Path: "/notion/Docs/003.md", Revision: "rev_003"},
			{EventID: "evt_004", Type: "file.updated", Path: "/notion/Docs/004.md", Revision: "rev_004"},
		},
		revisionCounter: 4,
		eventCounter:    4,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_skip_stuck",
		RemoteRoot:       "/notion",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files:             map[string]trackedFile{},
		EventsCursor:      "evt_000",
		BootstrapComplete: true,
	}

	skipped, err := syncer.SkipStuck(context.Background(), 0)
	if err != nil {
		t.Fatalf("SkipStuck failed: %v", err)
	}
	if skipped != 3 {
		t.Fatalf("skipped = %d, want 3 unreadable events dropped", skipped)
	}
	if got := syncer.state.EventsCursor; got != "evt_004" {
		t.Fatalf("EventsCursor = %q, want evt_004 (caught up to head)", got)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "004.md"), "# 004")
}

func TestSkipStuckRefusesConcurrentSync(t *testing.T) {
	syncer, err := NewSyncer(&fakeClient{files: map[string]RemoteFile{}}, SyncerOptions{
		WorkspaceID: "ws_skip_stuck_busy",
		RemoteRoot:  "/",
		LocalRoot:   t.TempDir(),
		WebSocket:   boolPtr(false),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.mu.Lock()
	syncer.syncActive = true
	syncer.mu.Unlock()

	skipped, err := syncer.SkipStuck(context.Background(), 0)
	if err == nil || !strings.Contains(err.Error(), "sync already in progress") {
		t.Fatalf("expected concurrent sync error, skipped=%d err=%v", skipped, err)
	}
	syncer.mu.Lock()
	defer syncer.mu.Unlock()
	if syncer.skipStuckMode || syncer.skipStuckMax != 0 {
		t.Fatalf("skip-stuck state leaked after refusal: mode=%v max=%d", syncer.skipStuckMode, syncer.skipStuckMax)
	}
}

func TestPullRemoteIncrementalCreatedThreadReply404RetriesWithoutAdvancingCursor(t *testing.T) {
	const replyPath = "/slack/channels/C123ABC__proj-cloud/threads/1780871788_370329/replies/1780914176_827829.json"
	client := &fakeClient{
		files: map[string]RemoteFile{},
		events: []FilesystemEvent{
			{EventID: "evt_168287", Type: "file.created", Path: replyPath, Revision: "rev_reply"},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_thread_reply_404_retry",
		RemoteRoot:       "/slack/channels/C123ABC__proj-cloud/threads",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files:             map[string]trackedFile{},
		EventsCursor:      "evt_168286",
		BootstrapComplete: true,
	}

	err = syncer.Reconcile(context.Background())
	var notReadyErr *IncrementalReadNotReadyError
	if !errors.As(err, &notReadyErr) || notReadyErr.Path != replyPath {
		t.Fatalf("expected created thread reply 404 to fail the cycle for retry, got %v (listEvents=%d readFile=%d readsByPath=%v)", err, client.listEventsCalls, client.readFileCalls, client.readFileCallsByPath)
	}
	if got := syncer.state.EventsCursor; got != "evt_168286" {
		t.Fatalf("EventsCursor = %q, want unchanged evt_168286", got)
	}
	localReplyPath := filepath.Join(localDir, "1780871788_370329", "replies", "1780914176_827829.json")
	if _, err := os.Stat(localReplyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unreadable thread reply to remain absent locally; stat err=%v", err)
	}

	client.files[replyPath] = RemoteFile{
		Path:        replyPath,
		Revision:    "rev_reply",
		ContentType: "application/json",
		Content:     `{"text":"materialized reply"}`,
	}
	resumedSyncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_thread_reply_404_retry",
		RemoteRoot:       "/slack/channels/C123ABC__proj-cloud/threads",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new resumed syncer failed: %v", err)
	}
	if err := resumedSyncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile after thread reply became readable failed: %v", err)
	}
	if got := resumedSyncer.state.EventsCursor; got != "evt_168287" {
		t.Fatalf("EventsCursor = %q, want evt_168287", got)
	}
	assertLocalFileContent(t, localReplyPath, `{"text":"materialized reply"}`)
}

func TestPullRemoteIncrementalReadNotReadyBeforeTTLStillRetriesAndMaterializes(t *testing.T) {
	const remotePath = "/notion/Docs/slow.md"
	ttl := time.Hour
	client := &fakeClient{
		files: map[string]RemoteFile{},
		events: []FilesystemEvent{
			{EventID: "evt_001", Type: "file.created", Path: remotePath, Revision: "rev_001"},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:                "ws_not_ready_before_ttl",
		RemoteRoot:                 "/notion",
		LocalRoot:                  localDir,
		FullPullEvery:              -1,
		WebSocket:                  boolPtr(false),
		CursorTimeout:              time.Second,
		BootstrapTimeout:           time.Second,
		IncrementalReadNotReadyTTL: ttl,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files:             map[string]trackedFile{},
		EventsCursor:      "evt_000",
		BootstrapComplete: true,
		IncrementalReadNotReadySince: map[string]string{
			remotePath: time.Now().UTC().Add(-ttl + time.Minute).Format(time.RFC3339Nano),
		},
	}

	err = syncer.Reconcile(context.Background())
	var notReadyErr *IncrementalReadNotReadyError
	if !errors.As(err, &notReadyErr) || notReadyErr.Path != remotePath {
		t.Fatalf("expected under-TTL 404 to remain retryable, got %v", err)
	}
	if got := syncer.state.EventsCursor; got != "evt_000" {
		t.Fatalf("EventsCursor = %q, want unchanged evt_000", got)
	}
	if _, err := os.Stat(filepath.Join(localDir, "Docs", "slow.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("under-TTL unreadable file should remain absent locally; stat err=%v", err)
	}

	client.files[remotePath] = RemoteFile{
		Path:        remotePath,
		Revision:    "rev_001",
		ContentType: "text/markdown",
		Content:     "# slow",
	}
	resumedSyncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:                "ws_not_ready_before_ttl",
		RemoteRoot:                 "/notion",
		LocalRoot:                  localDir,
		FullPullEvery:              -1,
		WebSocket:                  boolPtr(false),
		CursorTimeout:              time.Second,
		BootstrapTimeout:           time.Second,
		IncrementalReadNotReadyTTL: ttl,
	})
	if err != nil {
		t.Fatalf("new resumed syncer failed: %v", err)
	}
	if err := resumedSyncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile after under-TTL file appeared failed: %v", err)
	}
	if got := resumedSyncer.state.EventsCursor; got != "evt_001" {
		t.Fatalf("EventsCursor = %q, want evt_001", got)
	}
	if resumedSyncer.state.IncrementalReadNotReadySince != nil {
		t.Fatalf("expected read-not-ready state to clear after materialization, got %#v", resumedSyncer.state.IncrementalReadNotReadySince)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "slow.md"), "# slow")
}

func TestPullRemoteIncrementalPersistentReadNotReadyAfterTTLAdvancesAsDelete(t *testing.T) {
	const remotePath = "/notion/Docs/gone.md"
	ttl := time.Minute
	client := &fakeClient{
		files: map[string]RemoteFile{},
		events: []FilesystemEvent{
			{EventID: "evt_001", Type: "file.created", Path: remotePath, Revision: "rev_001"},
			{EventID: "evt_002", Type: "file.created", Path: "/notion/Docs/after.md", Revision: "rev_002"},
		},
		revisionCounter: 2,
		eventCounter:    2,
	}
	client.files["/notion/Docs/after.md"] = RemoteFile{
		Path:        "/notion/Docs/after.md",
		Revision:    "rev_002",
		ContentType: "text/markdown",
		Content:     "# after",
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:                "ws_not_ready_after_ttl",
		RemoteRoot:                 "/notion",
		LocalRoot:                  localDir,
		FullPullEvery:              -1,
		WebSocket:                  boolPtr(false),
		CursorTimeout:              time.Second,
		BootstrapTimeout:           time.Second,
		IncrementalReadNotReadyTTL: ttl,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files:             map[string]trackedFile{},
		EventsCursor:      "evt_000",
		BootstrapComplete: true,
		IncrementalReadNotReadySince: map[string]string{
			remotePath: time.Now().UTC().Add(-ttl - time.Second).Format(time.RFC3339Nano),
		},
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("expired read-not-ready should advance as delete, got %v", err)
	}
	if got := syncer.state.EventsCursor; got != "evt_002" {
		t.Fatalf("EventsCursor = %q, want evt_002", got)
	}
	if syncer.state.IncrementalReadNotReadySince != nil {
		t.Fatalf("expected expired read-not-ready state to clear, got %#v", syncer.state.IncrementalReadNotReadySince)
	}
	if _, ok := syncer.state.Files[remotePath]; ok {
		t.Fatalf("expired persistent 404 should not remain tracked")
	}
	if _, err := os.Stat(filepath.Join(localDir, "Docs", "gone.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired persistent 404 should not materialize locally; stat err=%v", err)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "after.md"), "# after")
}

func TestPullRemoteIncrementalRecreatedPathAfterMarkerClearGetsFreshTTL(t *testing.T) {
	const remotePath = "/notion/Docs/recreated.md"
	ttl := time.Minute
	oldMarker := time.Now().UTC().Add(-ttl - time.Minute).Format(time.RFC3339Nano)
	client := &fakeClient{
		files: map[string]RemoteFile{},
		events: []FilesystemEvent{
			{EventID: "evt_001", Type: "file.created", Path: remotePath, Revision: "rev_recreated"},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:                "ws_not_ready_recreated_fresh_ttl",
		RemoteRoot:                 "/notion",
		LocalRoot:                  localDir,
		FullPullEvery:              -1,
		WebSocket:                  boolPtr(false),
		CursorTimeout:              time.Second,
		BootstrapTimeout:           time.Second,
		IncrementalReadNotReadyTTL: ttl,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files:             map[string]trackedFile{},
		EventsCursor:      "evt_000",
		BootstrapComplete: true,
		IncrementalReadNotReadySince: map[string]string{
			remotePath: oldMarker,
		},
	}

	if err := syncer.applyRemoteFile(remotePath, RemoteFile{
		Path:        remotePath,
		Revision:    "rev_old_incarnation",
		ContentType: "text/markdown",
		Content:     "# old incarnation",
	}, nil); err != nil {
		t.Fatalf("apply old incarnation: %v", err)
	}
	if syncer.state.IncrementalReadNotReadySince != nil {
		t.Fatalf("expected successful materialization to clear stale marker, got %#v", syncer.state.IncrementalReadNotReadySince)
	}

	err = syncer.Reconcile(context.Background())
	var notReadyErr *IncrementalReadNotReadyError
	if !errors.As(err, &notReadyErr) || notReadyErr.Path != remotePath {
		t.Fatalf("expected recreated path 404 to get fresh retry window, got %v", err)
	}
	if got := syncer.state.EventsCursor; got != "evt_000" {
		t.Fatalf("EventsCursor = %q, want unchanged evt_000", got)
	}
	gotMarker := syncer.state.IncrementalReadNotReadySince[remotePath]
	if gotMarker == "" {
		t.Fatalf("expected recreated path to record a fresh read-not-ready marker")
	}
	if gotMarker == oldMarker {
		t.Fatalf("expected recreated path marker to be refreshed, still %q", gotMarker)
	}
	if _, ok := syncer.state.Files[remotePath]; !ok {
		t.Fatalf("fresh retry should not delete recreated path state")
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "recreated.md"), "# old incarnation")
}

func TestApplyWebSocketEventClearsReadNotReadyMarker(t *testing.T) {
	const remotePath = "/notion/Docs/ws.md"
	client := &fakeClient{
		files: map[string]RemoteFile{
			remotePath: {
				Path:        remotePath,
				Revision:    "rev_ws",
				ContentType: "text/markdown",
				Content:     "# websocket",
			},
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_event_clears_not_ready",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.IncrementalReadNotReadySince = map[string]string{
		remotePath: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano),
	}

	if err := syncer.applyWebSocketEvent(context.Background(), websocketEvent{
		Type:      "file.updated",
		Path:      remotePath,
		Timestamp: "2026-06-08T12:00:00Z",
	}); err != nil {
		t.Fatalf("apply websocket event: %v", err)
	}
	if syncer.state.IncrementalReadNotReadySince != nil {
		t.Fatalf("expected websocket materialization to clear marker, got %#v", syncer.state.IncrementalReadNotReadySince)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "ws.md"), "# websocket")
}

func TestPathlessReconcileEventRequestsPromptAuthoritativePull(t *testing.T) {
	const remotePath = "/notion/Docs/revoked.md"
	const allowedPath = "/notion/Docs/allowed.md"
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "Docs", "revoked.md")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local doc dir: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("revoked content"), 0o644); err != nil {
		t.Fatalf("write stale local doc: %v", err)
	}
	client := &fakeClient{files: map[string]RemoteFile{
		allowedPath: {
			Path:        allowedPath,
			Revision:    "rev_allowed",
			ContentType: "text/markdown",
			Content:     "allowed content",
		},
	}}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_pathless_reconcile",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.BootstrapComplete = true
	syncer.state.EventsCursor = "evt_before_reconcile"
	syncer.state.Files[remotePath] = trackedFile{Revision: "rev_secret", Hash: hashString("revoked content")}
	syncer.state.Files[allowedPath] = trackedFile{Revision: "rev_allowed", Hash: hashString("allowed content")}

	if err := syncer.applyWebSocketEvent(context.Background(), websocketEvent{
		EventID: "evt_pathless_reconcile",
		Type:    "sync.reconcile",
	}); err != nil {
		t.Fatalf("apply pathless reconcile event: %v", err)
	}
	if !syncer.forceFullReconcile {
		t.Fatal("pathless reconcile event did not arm an authoritative pull")
	}
	restarted, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_pathless_reconcile",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
		StateFile:   syncer.stateFile,
	})
	if err != nil {
		t.Fatalf("new restarted syncer failed: %v", err)
	}
	if err := restarted.loadState(); err != nil {
		t.Fatalf("load restarted syncer state: %v", err)
	}
	if !restarted.forceFullReconcile {
		t.Fatal("pathless reconcile request was not durable across restart")
	}
	if _, err := os.Stat(localPath); err != nil {
		t.Fatalf("pathless control event should not guess/delete a local path before reconciliation: %v", err)
	}

	if err := syncer.pullRemote(context.Background(), nil); err != nil {
		t.Fatalf("prompt authoritative pull failed: %v", err)
	}
	if syncer.forceFullReconcile {
		t.Fatal("authoritative pull did not clear the reconciliation request")
	}
	if _, err := os.Stat(localPath); err != nil {
		t.Fatalf("first authoritative observation should retain content pending delete confirmation: %v", err)
	}
	client.files[allowedPath] = RemoteFile{
		Path:        allowedPath,
		Revision:    "rev_allowed_2",
		ContentType: "text/markdown",
		Content:     "allowed content",
	}
	syncer.forceFullReconcile = true
	if err := syncer.pullRemote(context.Background(), nil); err != nil {
		t.Fatalf("confirmed authoritative pull failed: %v", err)
	}
	if _, err := os.Stat(localPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("authoritative reconciliation did not remove revoked content, stat err=%v", err)
	}
}

func TestHealthyRealtimeHeartbeatConsumesPathlessReconcileRequest(t *testing.T) {
	const remotePath = "/notion/Docs/changed.md"
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "Docs", "changed.md")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local doc dir: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("old content"), 0o644); err != nil {
		t.Fatalf("write stale local doc: %v", err)
	}
	client := &fakeClient{files: map[string]RemoteFile{
		remotePath: {
			Path:        remotePath,
			Revision:    "rev_new",
			ContentType: "text/markdown",
			Content:     "new content",
		},
	}}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_healthy_realtime_reconcile",
		RemoteRoot:    "/notion",
		LocalRoot:     localDir,
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.BootstrapComplete = true
	syncer.state.EventsCursor = "evt_before_reconcile"
	syncer.state.Files[remotePath] = trackedFile{Revision: "rev_old", Hash: hashString("old content")}
	if err := syncer.applyWebSocketEvent(context.Background(), websocketEvent{
		EventID: "evt_healthy_reconcile",
		Type:    "sync.reconcile",
	}); err != nil {
		t.Fatalf("apply pathless reconcile event: %v", err)
	}
	if !syncer.forceFullReconcile {
		t.Fatal("pathless reconcile event did not arm an authoritative pull")
	}
	beforeListTree := client.listTreeCalls
	if err := syncer.RefreshRealtimeStateWithContext(context.Background()); err != nil {
		t.Fatalf("healthy realtime heartbeat did not consume reconcile request: %v", err)
	}
	if client.listTreeCalls <= beforeListTree {
		t.Fatalf("healthy realtime heartbeat skipped the requested authoritative pull: listTreeCalls=%d before=%d", client.listTreeCalls, beforeListTree)
	}
	if syncer.forceFullReconcile {
		t.Fatal("successful heartbeat pull left the durable reconcile request armed")
	}
	assertLocalFileContent(t, localPath, "new content")
}

func TestApplyRemoteSnapshotDeletesRevClearsReadNotReadyMarkerAfterConfirmedDelete(t *testing.T) {
	const remotePath = "/notion/Docs/deleted.md"
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "Docs", "deleted.md")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local doc dir: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("# deleted"), 0o644); err != nil {
		t.Fatalf("write local doc: %v", err)
	}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_snapshot_delete_clears_not_ready",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.Files[remotePath] = trackedFile{
		Revision:    "rev_old",
		ContentType: "text/markdown",
		Hash:        hashBytes([]byte("# deleted")),
	}
	syncer.state.LastAppliedRevision = "rev_001"
	syncer.state.IncrementalReadNotReadySince = map[string]string{
		remotePath: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano),
	}

	if err := syncer.applyRemoteSnapshotDeletesRev(map[string]struct{}{}, nil, "rev_002"); err != nil {
		t.Fatalf("first snapshot delete observation: %v", err)
	}
	if syncer.state.IncrementalReadNotReadySince == nil {
		t.Fatalf("first tombstone observation should not clear marker before delete succeeds")
	}
	if err := syncer.applyRemoteSnapshotDeletesRev(map[string]struct{}{}, nil, "rev_003"); err != nil {
		t.Fatalf("confirmed snapshot delete: %v", err)
	}
	if syncer.state.IncrementalReadNotReadySince != nil {
		t.Fatalf("expected confirmed snapshot delete to clear marker, got %#v", syncer.state.IncrementalReadNotReadySince)
	}
	if _, ok := syncer.state.Files[remotePath]; ok {
		t.Fatalf("expected confirmed snapshot delete to remove tracked state")
	}
	if _, err := os.Stat(localPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected confirmed snapshot delete to remove local file; stat err=%v", err)
	}
}

func TestMarkBootstrapCompleteClearsReadNotReadyMarkers(t *testing.T) {
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_bootstrap_clears_not_ready",
		RemoteRoot:  "/notion",
		LocalRoot:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.state.IncrementalReadNotReadySince = map[string]string{
		"/notion/Docs/a.md": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano),
	}

	syncer.markBootstrapComplete()

	if syncer.state.IncrementalReadNotReadySince != nil {
		t.Fatalf("expected bootstrap completion to clear markers, got %#v", syncer.state.IncrementalReadNotReadySince)
	}
}

func TestLoadStateResetsBootstrapCompleteOnlyOnWriteOnlyToMirrorSyncMode(t *testing.T) {
	tests := []struct {
		name                  string
		syncMode              string
		writeOnly             bool
		wantBootstrapComplete bool
		wantCleared           bool
	}{
		{
			name:                  "write-only to mirror resets bootstrap",
			syncMode:              "write-only",
			writeOnly:             false,
			wantBootstrapComplete: false,
			wantCleared:           true,
		},
		{
			name:                  "mirror to mirror keeps bootstrap",
			syncMode:              "mirror",
			writeOnly:             false,
			wantBootstrapComplete: true,
		},
		{
			name:                  "legacy unknown to mirror keeps bootstrap",
			syncMode:              "",
			writeOnly:             false,
			wantBootstrapComplete: true,
		},
		{
			name:                  "write-only stays write-only keeps bootstrap",
			syncMode:              "write-only",
			writeOnly:             true,
			wantBootstrapComplete: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stateFile := filepath.Join(t.TempDir(), ".relayfile-mount-state.json")
			if err := writeMountState(stateFile, mountState{
				Files: map[string]trackedFile{
					"/notion/Docs/a.md": {
						Revision:    "rev_1",
						ContentType: "text/markdown",
						Hash:        hashString("# A"),
					},
				},
				BootstrapComplete:    true,
				BootstrapCursor:      "cursor_1",
				BootstrapStartedAt:   time.Now().UTC().Format(time.RFC3339Nano),
				BootstrapFilesSynced: 3,
				BootstrapFilesTotal:  9,
				BootstrapStallCycles: 2,
				SyncMode:             tc.syncMode,
			}); err != nil {
				t.Fatalf("seed state: %v", err)
			}

			syncer := &Syncer{stateFile: stateFile, writeOnly: tc.writeOnly}
			if err := syncer.loadState(); err != nil {
				t.Fatalf("load state: %v", err)
			}

			if got := syncer.state.BootstrapComplete; got != tc.wantBootstrapComplete {
				t.Fatalf("BootstrapComplete = %v, want %v", got, tc.wantBootstrapComplete)
			}
			if tc.wantCleared {
				if len(syncer.state.BootstrapDirectories) != 0 {
					t.Fatalf("BootstrapDirectories = %#v, want empty", syncer.state.BootstrapDirectories)
				}
				if syncer.state.BootstrapCursor != "" {
					t.Fatalf("BootstrapCursor = %q, want empty", syncer.state.BootstrapCursor)
				}
				if syncer.state.BootstrapStartedAt != "" {
					t.Fatalf("BootstrapStartedAt = %q, want empty", syncer.state.BootstrapStartedAt)
				}
				if syncer.state.BootstrapFilesSynced != 0 {
					t.Fatalf("BootstrapFilesSynced = %d, want 0", syncer.state.BootstrapFilesSynced)
				}
				if syncer.state.BootstrapFilesTotal != 0 {
					t.Fatalf("BootstrapFilesTotal = %d, want 0", syncer.state.BootstrapFilesTotal)
				}
				if syncer.state.BootstrapStallCycles != 0 {
					t.Fatalf("BootstrapStallCycles = %d, want 0", syncer.state.BootstrapStallCycles)
				}
			}
		})
	}
}

func TestInitialBootstrapCompleteAppliesWriteOnlyToMirrorMigration(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), ".relayfile-mount-state.json")
	if err := writeMountState(stateFile, mountState{
		Files: map[string]trackedFile{
			"/notion/Docs/a.md": {
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Hash:        hashString("# A"),
			},
		},
		BootstrapComplete: true,
		SyncMode:          "write-only",
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	syncer := &Syncer{stateFile: stateFile, writeOnly: false}
	complete, err := syncer.InitialBootstrapComplete()
	if err != nil {
		t.Fatalf("inspect initial bootstrap completion: %v", err)
	}
	if complete {
		t.Fatal("write-only -> mirror migration must re-arm the authoritative bootstrap")
	}
	if !syncer.loaded {
		t.Fatal("bootstrap inspection must load and migrate private state")
	}
}

// A resolved provider-object delete is emitted as one path-backed file.deleted
// event. The mount must converge the local mirror from that single event; it
// must not require a second full-pull observation.
func TestPullRemoteIncrementalResolvedProviderDeleteConvergesInOneEvent(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{},
		events: []FilesystemEvent{
			{EventID: "evt_001", Type: "file.deleted", Path: "/notion/Docs/001.md", Revision: "rev_001"},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "Docs", "001.md")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local doc dir: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("# stale"), 0o644); err != nil {
		t.Fatalf("write stale local file: %v", err)
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:      "ws_deleted_event",
		RemoteRoot:       "/notion",
		LocalRoot:        localDir,
		FullPullEvery:    -1,
		WebSocket:        boolPtr(false),
		CursorTimeout:    time.Second,
		BootstrapTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	syncer.loaded = true
	syncer.state = mountState{
		Files: map[string]trackedFile{
			"/notion/Docs/001.md": {
				Revision:    "rev_001",
				ContentType: "text/markdown",
				Hash:        hashBytes([]byte("# stale")),
			},
		},
		EventsCursor:      "evt_000",
		BootstrapComplete: true,
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile delete event: %v", err)
	}
	if _, err := os.Stat(localPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected delete event to remove local file; stat err=%v", err)
	}
	if _, ok := syncer.state.Files["/notion/Docs/001.md"]; ok {
		t.Fatalf("expected delete event to remove tracked state")
	}
	if got := syncer.state.EventsCursor; got != "evt_001" {
		t.Fatalf("EventsCursor = %q, want evt_001", got)
	}
}

func TestPullRemoteIncrementalPathlessReconcileArmsFullPull(t *testing.T) {
	client := &fakeClient{events: []FilesystemEvent{
		{EventID: "evt_reconcile", Type: "sync.reconcile"},
	}}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_incremental_reconcile",
		RemoteRoot:  "/notion",
		LocalRoot:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	cursor, err := syncer.pullRemoteIncremental(context.Background(), nil, "evt_before")
	if err != nil {
		t.Fatalf("pullRemoteIncremental failed: %v", err)
	}
	if cursor != "evt_reconcile" {
		t.Fatalf("cursor = %q, want evt_reconcile", cursor)
	}
	if !syncer.forceFullReconcile {
		t.Fatal("pathless reconciliation event did not request an authoritative pull")
	}
}

func TestPullRemoteIncrementalRejectsMalformedPagination(t *testing.T) {
	tests := []struct {
		name                string
		startCursor         string
		feeds               []EventFeed
		wantCursor          string
		wantErrorCursor     string
		wantErrorNextCursor string
		wantReason          string
	}{
		{
			name:        "repeated current cursor",
			startCursor: "evt_000",
			feeds: []EventFeed{
				{Events: []FilesystemEvent{{EventID: "evt_001", Type: "sync.reconcile"}}, NextCursor: eventCursorPtr("evt_001")},
				{Events: []FilesystemEvent{{EventID: "evt_001", Type: "sync.reconcile"}}, NextCursor: eventCursorPtr("evt_001")},
			},
			wantCursor:          "evt_001",
			wantErrorCursor:     "evt_001",
			wantErrorNextCursor: "evt_001",
			wantReason:          "next cursor did not advance",
		},
		{
			name:        "cyclic cursors",
			startCursor: "evt_a",
			feeds: []EventFeed{
				{Events: []FilesystemEvent{{EventID: "evt_b", Type: "sync.reconcile"}}, NextCursor: eventCursorPtr("evt_b")},
				{Events: []FilesystemEvent{{EventID: "evt_c", Type: "sync.reconcile"}}, NextCursor: eventCursorPtr("evt_a")},
			},
			wantCursor:          "evt_b",
			wantErrorCursor:     "evt_b",
			wantErrorNextCursor: "evt_a",
			wantReason:          "next cursor repeated a previous page",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &scriptedEventFeedClient{
				fakeClient: &fakeClient{},
				feeds:      tc.feeds,
			}
			syncer, err := NewSyncer(client, SyncerOptions{
				WorkspaceID:   "ws_malformed_pagination",
				RemoteRoot:    "/notion",
				LocalRoot:     t.TempDir(),
				StateDir:      t.TempDir(),
				FullPullEvery: -1,
				WebSocket:     boolPtr(false),
			})
			if err != nil {
				t.Fatalf("new syncer failed: %v", err)
			}

			started := time.Now()
			gotCursor, err := syncer.pullRemoteIncremental(context.Background(), nil, tc.startCursor)
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Fatalf("malformed pagination took too long: %s", elapsed)
			}
			if gotCursor != tc.wantCursor {
				t.Fatalf("cursor = %q, want %q", gotCursor, tc.wantCursor)
			}
			var paginationErr *MalformedPaginationError
			if !errors.As(err, &paginationErr) {
				t.Fatalf("error = %v, want MalformedPaginationError", err)
			}
			if !errors.Is(err, ErrMalformedPagination) {
				t.Fatalf("error = %v, want ErrMalformedPagination", err)
			}
			if paginationErr.Cursor != tc.wantErrorCursor || paginationErr.NextCursor != tc.wantErrorNextCursor {
				t.Fatalf("pagination error cursors = (%q, %q), want (%q, %q)", paginationErr.Cursor, paginationErr.NextCursor, tc.wantErrorCursor, tc.wantErrorNextCursor)
			}
			if paginationErr.Reason != tc.wantReason {
				t.Fatalf("pagination error reason = %q, want %q", paginationErr.Reason, tc.wantReason)
			}
			if got := len(client.requestedCursors); got != len(tc.feeds) {
				t.Fatalf("ListEvents calls = %d, want %d (%#v)", got, len(tc.feeds), client.requestedCursors)
			}
		})
	}
}

func TestScanLocalFilesLogsOversizedFileOncePerSize(t *testing.T) {
	t.Setenv("RELAYFILE_MAX_WRITEBACK_BYTES", "4")

	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "big.md"), []byte("too large"), 0o644); err != nil {
		t.Fatalf("write oversized file: %v", err)
	}
	logger := &captureLogger{}
	syncer, err := NewSyncer(&fakeClient{files: map[string]RemoteFile{}}, SyncerOptions{
		WorkspaceID:   "ws_oversized",
		RemoteRoot:    "/",
		LocalRoot:     localDir,
		Logger:        logger,
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	for i := 0; i < 2; i++ {
		files, err := syncer.scanLocalFiles()
		if err != nil {
			t.Fatalf("scan %d failed: %v", i, err)
		}
		if snapshot, ok := files["/big.md"]; !ok || !snapshot.SkipWriteback {
			t.Fatalf("scan %d did not mark oversized file as skipped: %#v", i, files["/big.md"])
		}
	}

	oversizedLogs := 0
	for _, line := range logger.lines {
		if strings.Contains(line, "skipping oversized local file") {
			oversizedLogs++
		}
	}
	if oversizedLogs != 1 {
		t.Fatalf("expected one oversized-file log across repeated scans, got %d lines: %#v", oversizedLogs, logger.lines)
	}
}

func TestPullRemoteFullTreeSkipsNestedMountRuntimeState(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/slack/channels/C123/messages/1780145510_376649.json": {
				Path:        "/slack/channels/C123/messages/1780145510_376649.json",
				Revision:    "rev_msg",
				ContentType: "application/json",
				Content:     `{"text":"hello"}`,
			},
			"/slack/channels/C123/messages/.relay/state.json": {
				Path:        "/slack/channels/C123/messages/.relay/state.json",
				Revision:    "rev_runtime",
				ContentType: "application/json",
				Content:     `{"pendingWriteback":200}`,
			},
		},
	}
	localDir := t.TempDir()
	logger := &captureLogger{}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_pull_nested_relay",
		RemoteRoot:  "/slack",
		LocalRoot:   localDir,
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	runtimeLocal := filepath.Join(localDir, "channels", "C123", "messages", ".relay", "state.json")
	if err := os.MkdirAll(filepath.Dir(runtimeLocal), 0o755); err != nil {
		t.Fatalf("mkdir stale nested .relay: %v", err)
	}
	if err := os.WriteFile(runtimeLocal, []byte(`{"stale":true}`), 0o644); err != nil {
		t.Fatalf("write stale nested .relay: %v", err)
	}
	syncer.state.Files["/slack/channels/C123/messages/.relay/state.json"] = trackedFile{
		Revision: "rev_old",
		Hash:     hashString(`{"stale":true}`),
	}

	if err := syncer.pullRemoteFullTree(context.Background(), nil, bootstrapProgress{}); err != nil {
		t.Fatalf("pullRemoteFullTree failed: %v", err)
	}

	realLocal := filepath.Join(localDir, "channels", "C123", "messages", "1780145510_376649.json")
	if _, err := os.Stat(realLocal); err != nil {
		t.Fatalf("expected real message mirrored locally: %v", err)
	}
	if _, err := os.Stat(runtimeLocal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nested mount runtime file should be absent after full pull, stat err=%v", err)
	}
	if _, ok := syncer.state.Files["/slack/channels/C123/messages/.relay/state.json"]; ok {
		t.Fatalf("nested mount runtime path should not remain tracked")
	}
	if got := client.readFileCallsByPath["/slack/channels/C123/messages/.relay/state.json"]; got != 0 {
		t.Fatalf("nested mount runtime path should not be read from remote, got %d reads", got)
	}
	var summary string
	for _, line := range logger.lines {
		if strings.Contains(line, "mount full-tree traversal summary") {
			summary = line
		}
	}
	if summary == "" {
		t.Fatalf("expected a full-tree traversal summary, logs: %#v", logger.lines)
	}
	for _, field := range []string{
		"list_calls=1",
		"entries_seen=2",
		"files_seen=2",
		"directories_seen=0",
		"runtime_entries_seen=1",
		"traversal_complete=true",
	} {
		if !strings.Contains(summary, field) {
			t.Fatalf("traversal summary %q missing %q", summary, field)
		}
	}
}

func TestIsMountRuntimeRelativePathExcludesOnlyReservedRuntimeArtifacts(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{path: ".relay", want: true},
		{path: "slack/channels/C123/messages/1/.relay/state.json", want: true},
		{path: "slack/channels/C123/messages/1/.relay/outbox/acked/mountcmd_1.json", want: true},
		{path: "slack/channels/C123/messages/1/.relayfile-mount-state.json", want: true},
		{path: "slack/channels/C123/messages/1/relay/state.json", want: false},
		{path: "slack/channels/C123/messages/1/.relay-notes/state.json", want: false},
		{path: "slack/channels/C123/messages/1/outbox/acked/mountcmd_1.json", want: false},
		{path: "slack/channels/C123/messages/1/notes/mountcmd_1.json", want: false},
		{path: "slack/channels/C123/messages/1/.relayfile-mount-state.json.backup", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if got := isMountRuntimeRelativePath(tt.path); got != tt.want {
				t.Fatalf("isMountRuntimeRelativePath(%q) = %t, want %t", tt.path, got, tt.want)
			}
		})
	}
}

func TestSkipMountRuntimeRemotePathPreservesActiveRootRuntime(t *testing.T) {
	localDir := t.TempDir()
	activeState := filepath.Join(localDir, ".relay", "state.json")
	activeOutbox := filepath.Join(localDir, ".relay", "outbox", "pending", "mountcmd_live.json")
	activeLegacyState := filepath.Join(localDir, LegacyMountStateFileName)
	activeLegacyTemp := filepath.Join(localDir, ".relayfile-mount-state.json.tmp-live")
	if err := os.MkdirAll(filepath.Dir(activeOutbox), 0o755); err != nil {
		t.Fatalf("mkdir active runtime tree: %v", err)
	}
	if err := os.WriteFile(activeState, []byte(`{"ready":true}`), 0o644); err != nil {
		t.Fatalf("write active state: %v", err)
	}
	if err := os.WriteFile(activeOutbox, []byte(`{"pending":true}`), 0o644); err != nil {
		t.Fatalf("write active outbox: %v", err)
	}
	if err := os.WriteFile(activeLegacyState, []byte(`{"ready":true}`), 0o644); err != nil {
		t.Fatalf("write active legacy state: %v", err)
	}
	if err := os.WriteFile(activeLegacyTemp, []byte(`{"pending":true}`), 0o644); err != nil {
		t.Fatalf("write active legacy state temp: %v", err)
	}
	syncer, err := NewSyncer(&fakeClient{files: map[string]RemoteFile{}}, SyncerOptions{
		WorkspaceID: "ws_active_runtime",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	for _, remoteRuntimePath := range []string{
		"/.relay",
		"/.relayfile-mount-state.json",
		"/.relayfile-mount-state.json.tmp-live",
	} {
		if !syncer.skipMountRuntimeRemotePath(remoteRuntimePath, nil) {
			t.Fatalf("expected remote %s to be classified as runtime", remoteRuntimePath)
		}
	}
	for _, activePath := range []string{activeState, activeOutbox, activeLegacyState, activeLegacyTemp} {
		if _, err := os.Stat(activePath); err != nil {
			t.Fatalf("active mount runtime %s was removed: %v", activePath, err)
		}
	}
}

func TestBootstrapProgressSuppressesRuntimeInclusiveTotalAcrossRestart(t *testing.T) {
	files := map[string]RemoteFile{
		"/workspace/.relay/state.json": {
			Path: "/workspace/.relay/state.json", Revision: "rev_runtime", Content: `{"runtime":true}`,
		},
		"/workspace/a.txt": {Path: "/workspace/a.txt", Revision: "rev_a", Content: "a"},
		"/workspace/b.txt": {Path: "/workspace/b.txt", Revision: "rev_b", Content: "b"},
	}
	localDir := t.TempDir()
	newSyncer := func(client RemoteClient) *Syncer {
		t.Helper()
		syncer, err := NewSyncer(client, SyncerOptions{
			WorkspaceID:               "ws_runtime_total",
			RemoteRoot:                "/workspace",
			LocalRoot:                 localDir,
			BootstrapMaxFilesPerCycle: 1,
			BootstrapStallCycles:      5,
		})
		if err != nil {
			t.Fatalf("new syncer failed: %v", err)
		}
		return syncer
	}

	first := newSyncer(&hierarchicalTreeClient{fakeClient: &fakeClient{files: files}})
	if err := first.SyncOnce(context.Background()); err != nil {
		t.Fatalf("first bootstrap cycle failed: %v", err)
	}
	state := loadPersistedState(t, localDir)
	if state.BootstrapComplete {
		t.Fatalf("first bounded cycle unexpectedly completed bootstrap")
	}
	if state.BootstrapFilesTotal != 0 || !state.BootstrapFilesTotalUnavailable {
		t.Fatalf("runtime-inclusive total remained publishable: total=%d unavailable=%t", state.BootstrapFilesTotal, state.BootstrapFilesTotalUnavailable)
	}

	// A fresh process revisits the root page with the server's raw total, but
	// must honor the persisted invalidation instead of restoring an unreachable
	// denominator after the saved page offset.
	second := newSyncer(&hierarchicalTreeClient{fakeClient: &fakeClient{files: files}})
	if err := second.SyncOnce(context.Background()); err != nil {
		t.Fatalf("resumed bootstrap cycle failed: %v", err)
	}
	state = loadPersistedState(t, localDir)
	if state.BootstrapFilesSynced != 1 {
		t.Fatalf("resumed files synced = %d, want 1", state.BootstrapFilesSynced)
	}
	if state.BootstrapFilesTotal != 0 || !state.BootstrapFilesTotalUnavailable {
		t.Fatalf("process restart restored runtime-inclusive total: total=%d unavailable=%t", state.BootstrapFilesTotal, state.BootstrapFilesTotalUnavailable)
	}

	publicBytes, err := os.ReadFile(filepath.Join(localDir, ".relay", "state.json"))
	if err != nil {
		t.Fatalf("read public state: %v", err)
	}
	var public struct {
		Bootstrap map[string]json.RawMessage `json:"bootstrap"`
	}
	if err := json.Unmarshal(publicBytes, &public); err != nil {
		t.Fatalf("decode public state: %v", err)
	}
	if _, published := public.Bootstrap["filesTotal"]; published {
		t.Fatalf("public state published unreachable runtime-inclusive total: %s", publicBytes)
	}
}

// TestBootstrapProgressSuppressesTotalWhenRuntimeSubtreeOutlivesFileBudget
// covers a runtime subtree whose entries sort after enough real files to
// fall outside the per-cycle file budget's processed chunk on the very page
// that already reported an authoritative-looking page.TotalFiles. The
// runtime dir/file never enter s.state via the budget-limited entry loop
// this cycle, so only a full-page scan ahead of persisting the total catches
// it; persisting page.TotalFiles here renders an unreachable N/M until some
// later cycle happens to walk that entry.
func TestBootstrapProgressSuppressesTotalWhenRuntimeSubtreeOutlivesFileBudget(t *testing.T) {
	files := map[string]RemoteFile{
		"/workspace/a.txt": {Path: "/workspace/a.txt", Revision: "rev_a", Content: "a"},
		"/workspace/b.txt": {Path: "/workspace/b.txt", Revision: "rev_b", Content: "b"},
		"/workspace/z/.relay/state.json": {
			Path: "/workspace/z/.relay/state.json", Revision: "rev_runtime", Content: `{"runtime":true}`,
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(&hierarchicalTreeClient{fakeClient: &fakeClient{files: files}}, SyncerOptions{
		WorkspaceID:               "ws_runtime_total_budget",
		RemoteRoot:                "/workspace",
		LocalRoot:                 localDir,
		BootstrapMaxFilesPerCycle: 1,
		BootstrapStallCycles:      5,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	// The single-file budget's chunk this cycle covers only a.txt: b.txt and
	// the nested runtime subtree sort after it and stay outside the loop that
	// would otherwise discover the runtime path and suppress the total.
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("first bootstrap cycle failed: %v", err)
	}
	state := loadPersistedState(t, localDir)
	if state.BootstrapFilesSynced != 1 {
		t.Fatalf("files synced = %d, want 1 (only a.txt processed this cycle)", state.BootstrapFilesSynced)
	}
	if state.BootstrapFilesTotal != 0 || !state.BootstrapFilesTotalUnavailable {
		t.Fatalf("runtime subtree outside the budgeted chunk left an unreachable total publishable: total=%d unavailable=%t", state.BootstrapFilesTotal, state.BootstrapFilesTotalUnavailable)
	}
}

// TestBootstrapProgressSelfCorrectsWhenRuntimeSubtreeIsOnALaterRootPage
// covers a pruned runtime subtree that only appears on a later cursor page
// of the remote root's own listing. The first root page reports a positive
// totalFiles and contains no runtime entries, so it is published eagerly
// (matching TestBootstrapStallCycleGuardPersistsAndFailsHard's expectation
// that a large, slow, multi-page bootstrap gets an early progress signal
// rather than none at all while its own pagination is still in flight). The
// total is transiently optimistic until the runtime-bearing page is reached,
// at which point it must self-correct to unavailable rather than staying
// published as an unreachable denominator forever.
func TestBootstrapProgressSelfCorrectsWhenRuntimeSubtreeIsOnALaterRootPage(t *testing.T) {
	files := map[string]RemoteFile{
		"/workspace/a.txt": {Path: "/workspace/a.txt", Revision: "rev_a", Content: "a"},
		"/workspace/b.txt": {Path: "/workspace/b.txt", Revision: "rev_b", Content: "b"},
		"/workspace/z/.relay/state.json": {
			Path: "/workspace/z/.relay/state.json", Revision: "rev_runtime", Content: `{"runtime":true}`,
		},
		// Real work still pending after the runtime page keeps bootstrap
		// incomplete past cycle 2, so the self-corrected flag persists long
		// enough to assert on rather than being cleared by completion.
		"/workspace/zz_extra1.txt": {Path: "/workspace/zz_extra1.txt", Revision: "rev_e1", Content: "e1"},
		"/workspace/zz_extra2.txt": {Path: "/workspace/zz_extra2.txt", Revision: "rev_e2", Content: "e2"},
	}
	localDir := t.TempDir()
	client := &pagedTreeClient{fakeClient: &fakeClient{files: files}, pageSize: 2, totalFiles: 5}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:               "ws_runtime_total_paginated_root",
		RemoteRoot:                "/workspace",
		LocalRoot:                 localDir,
		BootstrapMaxFilesPerCycle: 2,
		BootstrapStallCycles:      5,
		FullPullEvery:             -1,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	// Root page 1 (a.txt, b.txt) exactly fills this cycle's budget and
	// reports totalFiles=5; the runtime subtree is not on this page, so the
	// total is published eagerly as the early progress signal.
	if err := syncer.pullRemoteFullTree(context.Background(), nil, bootstrapProgress{}); err != nil {
		t.Fatalf("first bootstrap cycle failed: %v", err)
	}
	if got := syncer.state.BootstrapFilesSynced; got != 2 {
		t.Fatalf("files synced = %d, want 2 (root page 1 only)", got)
	}
	if syncer.state.BootstrapFilesTotal != 5 {
		t.Fatalf("root page 1's totalFiles was not published eagerly: total=%d", syncer.state.BootstrapFilesTotal)
	}
	if syncer.state.BootstrapCursor == "" {
		t.Fatalf("expected a persisted cursor into root page 2, got none")
	}

	// Root page 2, reached by cursor, carries the pruned runtime subtree.
	// The previously-published total must self-correct to unavailable
	// instead of staying published as an unreachable denominator.
	if err := syncer.pullRemoteFullTree(context.Background(), nil, bootstrapProgress{}); err != nil {
		t.Fatalf("second bootstrap cycle failed: %v", err)
	}
	if syncer.state.BootstrapComplete {
		t.Fatalf("bootstrap unexpectedly completed with root pagination still pending")
	}
	if syncer.state.BootstrapFilesTotal != 0 || !syncer.state.BootstrapFilesTotalUnavailable {
		t.Fatalf("runtime subtree on a later root pagination page left an unreachable total published: total=%d unavailable=%t", syncer.state.BootstrapFilesTotal, syncer.state.BootstrapFilesTotalUnavailable)
	}
}

func TestPullRemoteFullTreePrunesNestedMountRuntimeBeforeDescendantEnumeration(t *testing.T) {
	files := map[string]RemoteFile{
		"/slack/channels/C123/messages/1780145510_376649.json": {
			Path: "/slack/channels/C123/messages/1780145510_376649.json", Revision: "rev_msg", Content: `{"text":"hello"}`,
		},
		"/slack/channels/C123/messages/1780145510_376649/.relay-notes/keep.md": {
			Path: "/slack/channels/C123/messages/1780145510_376649/.relay-notes/keep.md", Revision: "rev_notes", Content: "real notes",
		},
		"/slack/channels/C123/messages/1780145510_376649/outbox/acked/mountcmd_real.json": {
			Path: "/slack/channels/C123/messages/1780145510_376649/outbox/acked/mountcmd_real.json", Revision: "rev_real_cmd", Content: `{"real":true}`,
		},
		"/slack/channels/C123/messages/1780145510_376649/.relayfile-mount-state.json.backup": {
			Path: "/slack/channels/C123/messages/1780145510_376649/.relayfile-mount-state.json.backup", Revision: "rev_real_backup", Content: `{"backup":true}`,
		},
	}
	for message := 0; message < 200; message++ {
		messageID := fmt.Sprintf("1780145510_%06d", message)
		statePath := fmt.Sprintf("/slack/channels/C123/messages/%s/.relay/state.json", messageID)
		files[statePath] = RemoteFile{Path: statePath, Revision: fmt.Sprintf("rev_runtime_state_%03d", message), Content: `{"pendingWriteback":2}`}
		for artifact := 0; artifact < 2; artifact++ {
			path := fmt.Sprintf("/slack/channels/C123/messages/%s/.relay/outbox/acked/mountcmd_%03d.json", messageID, artifact)
			files[path] = RemoteFile{Path: path, Revision: fmt.Sprintf("rev_runtime_%03d_%d", message, artifact), Content: `{"runtime":true}`}
		}
	}
	baseClient := &fakeClient{files: files}
	client := &hierarchicalTreeClient{fakeClient: baseClient, listDelay: 5 * time.Millisecond}
	logger := &captureLogger{}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_prune_nested_relay",
		RemoteRoot:  "/slack",
		LocalRoot:   localDir,
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	runtimeDir := filepath.Join(localDir, "channels", "C123", "messages", "1780145510_000000", ".relay")
	staleRuntimePath := filepath.Join(runtimeDir, "outbox", "acked", "mountcmd_stale.json")
	if err := os.MkdirAll(filepath.Dir(staleRuntimePath), 0o755); err != nil {
		t.Fatalf("mkdir stale runtime tree: %v", err)
	}
	if err := os.WriteFile(staleRuntimePath, []byte(`{"stale":true}`), 0o644); err != nil {
		t.Fatalf("write stale runtime artifact: %v", err)
	}
	staleRemotePath := "/slack/channels/C123/messages/1780145510_000000/.relay/outbox/acked/mountcmd_stale.json"
	syncer.state.Files[staleRemotePath] = trackedFile{Revision: "rev_stale", Hash: hashString(`{"stale":true}`)}

	startedAt := time.Now()
	if err := syncer.pullRemoteFullTree(context.Background(), nil, bootstrapProgress{}); err != nil {
		t.Fatalf("pullRemoteFullTree failed: %v", err)
	}
	elapsed := time.Since(startedAt)

	if len(client.calls) != 3 {
		t.Fatalf("representative Slack traversal used %d ListTree calls, want exactly 3: %#v", len(client.calls), client.calls)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("representative Slack traversal exceeded bounded latency: %s across %d delayed calls", elapsed, len(client.calls))
	}
	if client.entriesReturned >= 1000 {
		t.Fatalf("runtime subtree traversal was not bounded: returned %d entries across calls %#v", client.entriesReturned, client.calls)
	}
	for _, call := range client.calls {
		if isMountRuntimeRemotePath(call.path) {
			t.Fatalf("ListTree descended into reserved runtime subtree: %#v", call)
		}
		if call.depth != fullTreeTraversalDepth {
			t.Fatalf("ListTree depth = %d for %s, want bounded depth %d", call.depth, call.path, fullTreeTraversalDepth)
		}
	}
	for _, returnedPath := range client.returnedPaths {
		if strings.Contains(filepath.Base(returnedPath), "mountcmd_") && isMountRuntimeRemotePath(returnedPath) {
			t.Fatalf("deep runtime artifact was enumerated before pruning: %s", returnedPath)
		}
	}
	for _, realPath := range []string{
		filepath.Join(localDir, "channels", "C123", "messages", "1780145510_376649.json"),
		filepath.Join(localDir, "channels", "C123", "messages", "1780145510_376649", ".relay-notes", "keep.md"),
		filepath.Join(localDir, "channels", "C123", "messages", "1780145510_376649", "outbox", "acked", "mountcmd_real.json"),
		filepath.Join(localDir, "channels", "C123", "messages", "1780145510_376649", ".relayfile-mount-state.json.backup"),
	} {
		if _, err := os.Stat(realPath); err != nil {
			t.Fatalf("expected real workspace content %s to remain mirrored: %v", realPath, err)
		}
	}
	assertLocalFileContent(t, filepath.Join(localDir, "channels", "C123", "messages", "1780145510_376649", ".relayfile-mount-state.json.backup"), `{"backup":true}`)
	if _, err := os.Stat(runtimeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nested runtime subtree should be absent after pruning, stat err=%v", err)
	}
	if _, exists := syncer.state.Files[staleRemotePath]; exists {
		t.Fatalf("stale nested runtime artifact remained tracked")
	}
	for path, calls := range baseClient.readFileCallsByPath {
		if isMountRuntimeRemotePath(path) && calls > 0 {
			t.Fatalf("runtime artifact %s was read %d time(s)", path, calls)
		}
	}
	var summary string
	for _, line := range logger.lines {
		if strings.Contains(line, "mount full-tree traversal summary") {
			summary = line
		}
	}
	if !strings.Contains(summary, "runtime_subtrees_pruned=200") {
		t.Fatalf("expected traversal summary to report 200 pruned runtime subtrees, got %q", summary)
	}
	if !strings.Contains(summary, "list_calls=3") {
		t.Fatalf("expected traversal summary to report the measured three-call frontier, got %q", summary)
	}
}

func TestPullRemoteFullTreeResumesPersistedShallowDirectoryQueue(t *testing.T) {
	files := map[string]RemoteFile{
		"/a/level1/level2/one.md":   {Path: "/a/level1/level2/one.md", Revision: "rev_a", Content: "one"},
		"/b/level1/level2/two.md":   {Path: "/b/level1/level2/two.md", Revision: "rev_b", Content: "two"},
		"/c/level1/level2/three.md": {Path: "/c/level1/level2/three.md", Revision: "rev_c", Content: "three"},
	}
	client := &hierarchicalTreeClient{
		fakeClient: &fakeClient{files: files},
		failAtCall: 3,
		failErr:    &HTTPError{StatusCode: http.StatusBadGateway, Code: "bad_gateway", Message: "synthetic interruption"},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_shallow_resume",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	preservedPrefixPath := filepath.Join(localDir, "preserved-prefix.md")
	if err := os.WriteFile(preservedPrefixPath, []byte("prefix mirrored before interruption"), 0o644); err != nil {
		t.Fatalf("seed tracked prefix: %v", err)
	}
	syncer.state.Files["/preserved-prefix.md"] = trackedFile{
		Revision: "rev_prefix",
		Hash:     hashString("prefix mirrored before interruption"),
	}
	if err := syncer.pullRemoteFullTree(context.Background(), nil, bootstrapProgress{}); err == nil {
		t.Fatalf("expected first traversal to fail")
	}
	if got := syncer.state.BootstrapDirectories; len(got) == 0 || got[0] != "/b/level1/level2" {
		t.Fatalf("persisted directory queue = %#v, want /b/level1/level2 at the resume boundary", got)
	}
	if err := syncer.pullRemoteFullTree(context.Background(), nil, bootstrapProgress{}); err != nil {
		t.Fatalf("resumed traversal failed: %v", err)
	}
	if len(client.calls) < 4 || client.calls[3].path != "/b/level1/level2" {
		t.Fatalf("resumed traversal did not restart at /b/level1/level2: %#v", client.calls)
	}
	if !syncer.state.BootstrapComplete {
		t.Fatalf("resumed traversal did not mark bootstrap complete")
	}
	if len(syncer.state.BootstrapDirectories) != 0 {
		t.Fatalf("completed traversal retained directory queue: %#v", syncer.state.BootstrapDirectories)
	}
	if _, tracked := syncer.state.Files["/preserved-prefix.md"]; !tracked {
		t.Fatalf("resumed partial traversal applied an authoritative delete to the tracked prefix")
	}
	assertLocalFileContent(t, preservedPrefixPath, "prefix mirrored before interruption")
	for _, localPath := range []string{
		filepath.Join(localDir, "a", "level1", "level2", "one.md"),
		filepath.Join(localDir, "b", "level1", "level2", "two.md"),
		filepath.Join(localDir, "c", "level1", "level2", "three.md"),
	} {
		if _, err := os.Stat(localPath); err != nil {
			t.Fatalf("expected resumed traversal to mirror %s: %v", localPath, err)
		}
	}
}

func TestPullRemoteIncrementalSkipsNestedMountRuntimeState(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/slack/channels/C123/messages/1780145510_376649.json": {
				Path:        "/slack/channels/C123/messages/1780145510_376649.json",
				Revision:    "rev_msg",
				ContentType: "application/json",
				Content:     `{"text":"hello"}`,
			},
			"/slack/channels/C123/messages/.relay/state.json": {
				Path:        "/slack/channels/C123/messages/.relay/state.json",
				Revision:    "rev_runtime",
				ContentType: "application/json",
				Content:     `{"pendingWriteback":200}`,
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_runtime",
				Type:     "file.created",
				Path:     "/slack/channels/C123/messages/.relay/state.json",
				Revision: "rev_runtime",
			},
			{
				EventID:  "evt_msg",
				Type:     "file.created",
				Path:     "/slack/channels/C123/messages/1780145510_376649.json",
				Revision: "rev_msg",
			},
		},
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_incremental_nested_relay",
		RemoteRoot:  "/slack",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	runtimeLocal := filepath.Join(localDir, "channels", "C123", "messages", ".relay", "state.json")
	if err := os.MkdirAll(filepath.Dir(runtimeLocal), 0o755); err != nil {
		t.Fatalf("mkdir stale nested .relay: %v", err)
	}
	if err := os.WriteFile(runtimeLocal, []byte(`{"stale":true}`), 0o644); err != nil {
		t.Fatalf("write stale nested .relay: %v", err)
	}
	syncer.state.Files["/slack/channels/C123/messages/.relay/state.json"] = trackedFile{Revision: "rev_old"}

	cursor, err := syncer.pullRemoteIncremental(context.Background(), nil, "")
	if err != nil {
		t.Fatalf("pullRemoteIncremental failed: %v", err)
	}
	if cursor != "evt_msg" {
		t.Fatalf("cursor = %q, want evt_msg", cursor)
	}
	if got := client.readFileCallsByPath["/slack/channels/C123/messages/.relay/state.json"]; got != 0 {
		t.Fatalf("nested mount runtime path should not be read from remote, got %d reads", got)
	}
	if _, err := os.Stat(runtimeLocal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nested mount runtime file should be absent after incremental pull, stat err=%v", err)
	}
	realLocal := filepath.Join(localDir, "channels", "C123", "messages", "1780145510_376649.json")
	if _, err := os.Stat(realLocal); err != nil {
		t.Fatalf("expected real message mirrored locally: %v", err)
	}
}

func TestQuietEventCyclesEventuallyRunPeriodicFullPull(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_1",
				Type:     "file.created",
				Path:     "/notion/Docs/A.md",
				Revision: "rev_1",
			},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_quiet_periodic_full",
		RemoteRoot:    "/notion",
		LocalRoot:     localDir,
		FullPullEvery: 2,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("bootstrap sync: %v", err)
	}

	client.files["/notion/Docs/B.md"] = RemoteFile{
		Path:        "/notion/Docs/B.md",
		Revision:    "rev_2",
		ContentType: "text/markdown",
		Content:     "# B",
	}
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("first quiet reconcile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localDir, "Docs", "B.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("quiet cycle before cadence should not pull B.md yet; stat err=%v", err)
	}
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("second quiet reconcile: %v", err)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "Docs", "B.md"), "# B")
}

func TestPeriodicFullPullHonorsPersistedWallClockGuard(t *testing.T) {
	now := time.Date(2026, time.August, 11, 12, 0, 0, 0, time.UTC)
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:     "/notion/Docs/A.md",
				Revision: "rev_1",
				Content:  "# A",
			},
		},
		events: []FilesystemEvent{{
			EventID:  "evt_1",
			Type:     "file.created",
			Path:     "/notion/Docs/A.md",
			Revision: "rev_1",
		}},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:         "ws_periodic_time_guard",
		RemoteRoot:          "/notion",
		LocalRoot:           t.TempDir(),
		FullPullEvery:       1,
		FullPullMinInterval: 24 * time.Hour,
		Now:                 func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if client.listTreeCalls != 1 {
		t.Fatalf("bootstrap list calls = %d, want 1", client.listTreeCalls)
	}
	if syncer.state.LastFullPullAt == "" {
		t.Fatal("completed bootstrap did not persist lastFullPullAt")
	}

	now = now.Add(time.Hour)
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("guarded reconcile: %v", err)
	}
	if client.listTreeCalls != 1 {
		t.Fatalf("full pull repeated inside 24h guard: list calls = %d", client.listTreeCalls)
	}

	now = now.Add(24 * time.Hour)
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("due reconcile: %v", err)
	}
	if client.listTreeCalls != 2 {
		t.Fatalf("full pull did not run after guard elapsed: list calls = %d", client.listTreeCalls)
	}
}

func TestPeriodicFullPullDoesNotStayDeferredAfterClockMovesBackward(t *testing.T) {
	now := time.Date(2026, time.August, 11, 12, 0, 0, 0, time.UTC)
	syncer := &Syncer{
		fullPullMinInterval: 24 * time.Hour,
		nowFn:               func() time.Time { return now },
		state: mountState{
			LastFullPullAt: now.Add(time.Hour).Format(time.RFC3339Nano),
		},
	}
	if !syncer.periodicFullPullDue() {
		t.Fatal("future lastFullPullAt should fail open after a backward clock adjustment")
	}
}

func TestLegacyCompletedStateSeedsFullPullGuardAtLoadTime(t *testing.T) {
	now := time.Date(2026, time.August, 11, 12, 0, 0, 0, time.UTC)
	localDir := t.TempDir()
	stateFile := filepath.Join(localDir, ".relay", "mount-state.json")
	if err := os.MkdirAll(filepath.Dir(stateFile), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	persisted := mountState{
		WorkspaceID:       "ws_legacy_full_pull_guard",
		RemoteRoot:        "/notion",
		LocalRoot:         localDir,
		BootstrapComplete: true,
		EventsCursor:      "evt_1",
		Files:             map[string]trackedFile{},
	}
	payload, err := json.Marshal(persisted)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if err := os.WriteFile(stateFile, payload, 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	client := &fakeClient{files: map[string]RemoteFile{}, events: []FilesystemEvent{{EventID: "evt_1"}}}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:         "ws_legacy_full_pull_guard",
		RemoteRoot:          "/notion",
		LocalRoot:           localDir,
		StateFile:           stateFile,
		FullPullEvery:       1,
		FullPullMinInterval: 24 * time.Hour,
		Now:                 func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("legacy-state reconcile: %v", err)
	}
	if syncer.state.LastFullPullAt != now.Format(time.RFC3339Nano) {
		t.Fatalf("lastFullPullAt = %q, want load baseline %q", syncer.state.LastFullPullAt, now.Format(time.RFC3339Nano))
	}
	if client.listTreeCalls != 0 {
		t.Fatalf("legacy state triggered immediate full pull: %d tree calls", client.listTreeCalls)
	}
}

func TestTransientFullPullDoesNotAdvanceAuditTimestamp(t *testing.T) {
	baseline := time.Date(2026, time.August, 10, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {Path: "/notion/Docs/A.md", Revision: "rev_1", Content: "# A"},
		},
		readFileErrAfter: 0,
		readFileErr:      &HTTPError{StatusCode: http.StatusServiceUnavailable, Code: "unavailable", Message: "synthetic interruption"},
	}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_incomplete_audit_timestamp",
		RemoteRoot:  "/notion",
		LocalRoot:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	syncer.state.BootstrapComplete = true
	syncer.state.LastFullPullAt = baseline
	if err := syncer.pullRemoteFull(context.Background(), nil, bootstrapProgress{}); err != nil {
		t.Fatalf("transient tree pull should pause for retry: %v", err)
	}
	if syncer.state.LastFullPullAt != baseline {
		t.Fatalf("incomplete audit advanced timestamp from %q to %q", baseline, syncer.state.LastFullPullAt)
	}
}

func TestInvalidFullPullIntervalEnvKeepsSafeDefault(t *testing.T) {
	for _, raw := range []string{"0", "invalid"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("RELAYFILE_MOUNT_FULL_PULL_MIN_INTERVAL", raw)
			syncer, err := NewSyncer(&fakeClient{files: map[string]RemoteFile{}}, SyncerOptions{
				WorkspaceID: "ws_invalid_full_pull_env",
				RemoteRoot:  "/",
				LocalRoot:   t.TempDir(),
			})
			if err != nil {
				t.Fatalf("new syncer: %v", err)
			}
			if syncer.fullPullMinInterval != defaultFullPullMinInterval {
				t.Fatalf("interval = %s, want safe default %s", syncer.fullPullMinInterval, defaultFullPullMinInterval)
			}
		})
	}
}

func TestInitialTreeBootstrapYieldsAtFileBudgetAndResumes(t *testing.T) {
	files := map[string]RemoteFile{}
	for i := 0; i < 5; i++ {
		path := fmt.Sprintf("/notion/Docs/%d.md", i)
		files[path] = RemoteFile{Path: path, Revision: fmt.Sprintf("rev_%d", i), Content: fmt.Sprintf("# %d", i)}
	}
	base := &fakeClient{files: files}
	client := &pagedTreeClient{fakeClient: base, pageSize: 5}
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:               "ws_bounded_bootstrap",
		RemoteRoot:                "/notion",
		LocalRoot:                 t.TempDir(),
		BootstrapMaxFilesPerCycle: 2,
		FullPullEvery:             -1,
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	// An existing cursor must not divert an incomplete, budgeted bootstrap to
	// the incremental path on subsequent reconciles.
	syncer.state.EventsCursor = "evt_existing"

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("first bounded bootstrap cycle: %v", err)
	}
	if syncer.state.BootstrapComplete {
		t.Fatal("bootstrap completed despite remaining pages")
	}
	if got := len(syncer.state.Files); got != 2 {
		t.Fatalf("first cycle materialized %d files, want 2", got)
	}
	if syncer.state.BootstrapCursor != "" || syncer.state.BootstrapPageOffset != 2 {
		t.Fatalf("first cycle checkpoint = cursor %q offset %d, want same page offset 2", syncer.state.BootstrapCursor, syncer.state.BootstrapPageOffset)
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("second bounded bootstrap cycle: %v", err)
	}
	if got := len(syncer.state.Files); got != 4 {
		t.Fatalf("second cycle materialized %d files, want 4", got)
	}
	if syncer.state.BootstrapCursor != "" || syncer.state.BootstrapPageOffset != 4 {
		t.Fatalf("second cycle checkpoint = cursor %q offset %d, want same page offset 4", syncer.state.BootstrapCursor, syncer.state.BootstrapPageOffset)
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("final bounded bootstrap cycle: %v", err)
	}
	if !syncer.state.BootstrapComplete {
		t.Fatal("bootstrap did not complete after final page")
	}
	if got := len(syncer.state.Files); got != 5 {
		t.Fatalf("final cycle materialized %d files, want 5", got)
	}
	if syncer.state.LastFullPullAt != "" {
		t.Fatalf("resumed non-authoritative traversal stamped lastFullPullAt %q", syncer.state.LastFullPullAt)
	}
}

func TestCompleteGithubTreeStrictCountResumesWithManifestDenominator(t *testing.T) {
	files := make(map[string]RemoteFile, 5)
	for i := 0; i < 5; i++ {
		path := fmt.Sprintf("/github/repos/acme/repo/contents/%d.txt", i)
		files[path] = RemoteFile{Path: path, Revision: fmt.Sprintf("rev_%d", i), Content: fmt.Sprintf("%d", i)}
	}
	localDir := t.TempDir()
	syncer, err := NewSyncer(&pagedTreeClient{fakeClient: &fakeClient{files: files}, pageSize: 5, totalFiles: 1}, SyncerOptions{
		WorkspaceID:               "ws_complete_strict_resume",
		RemoteRoot:                "/github/repos/acme/repo/contents",
		LocalRoot:                 localDir,
		BootstrapMaxFilesPerCycle: 2,
		FullPullEvery:             -1,
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	expected := 5
	syncer.githubWorkingTree = &githubWorkingTreeMount{}
	syncer.state.GithubWorkingTreeSourceProfile = "complete-v1"
	syncer.state.GithubWorkingTreeFilesExpected = &expected
	if err := syncer.pullRemoteFullTree(context.Background(), nil, bootstrapProgress{}); err != nil {
		t.Fatalf("first strict cycle: %v", err)
	}
	if syncer.state.BootstrapStrictFilesSeen != 2 {
		t.Fatalf("first strict count=%d, want 2", syncer.state.BootstrapStrictFilesSeen)
	}
	// An old/non-strict progress denominator must not replace the verified
	// complete-v1 manifest count when the traversal resumes.
	syncer.state.BootstrapFilesTotal = 1
	if err := syncer.pullRemoteFullTree(context.Background(), nil, bootstrapProgress{}); err != nil {
		t.Fatalf("second strict cycle: %v", err)
	}
	if syncer.state.BootstrapStrictFilesSeen != 4 {
		t.Fatalf("second strict count=%d, want 4", syncer.state.BootstrapStrictFilesSeen)
	}
	if err := syncer.pullRemoteFullTree(context.Background(), nil, bootstrapProgress{}); err != nil {
		t.Fatalf("final strict cycle: %v", err)
	}
	if !syncer.state.BootstrapComplete {
		t.Fatal("strict traversal did not complete")
	}
}

func TestJSONEscapedStringSizeMatchesEncodingJSON(t *testing.T) {
	data := []byte("line\n\r\t\"\\<>&\u2028")
	encoded, err := json.Marshal(string(data))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := int64(len(encoded) - 2) // exclude the surrounding JSON quotes
	if got := jsonEscapedStringSize(data); got != want {
		t.Fatalf("escaped size=%d, want %d for JSON %q", got, want, encoded)
	}
}

func TestLocalSnapshotMatchesTrackedIncludesFilesystemMetadata(t *testing.T) {
	base := localSnapshot{Hash: "same", Type: remoteTypeFile, Mode: 0o644}
	tracked := trackedFile{Hash: "same", Type: remoteTypeFile, Mode: 0o644}
	if !localSnapshotMatchesTracked(base, tracked) {
		t.Fatal("identical file snapshot did not match tracked state")
	}
	modeOnly := base
	modeOnly.Mode = 0o755
	if localSnapshotMatchesTracked(modeOnly, tracked) {
		t.Fatal("mode-only change was treated as clean")
	}
	symlink := base
	symlink.Type = remoteTypeSymlink
	symlink.Target = "same"
	if localSnapshotMatchesTracked(symlink, tracked) {
		t.Fatal("equal-hash type change was treated as clean")
	}
	readonlyExecutable := base
	readonlyExecutable.Mode = 0o555
	trackedExecutable := tracked
	trackedExecutable.Mode = 0o755
	if !localSnapshotMatchesReadonlyTracked(readonlyExecutable, trackedExecutable) {
		t.Fatal("read-only executable mode was treated as modified")
	}
	readonlyExecutable.Mode = 0o444
	if localSnapshotMatchesReadonlyTracked(readonlyExecutable, trackedExecutable) {
		t.Fatal("missing executable bits were treated as clean")
	}
}

func TestReadonlyExecutableStaysCleanAndExecutableAcrossPushScan(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits are not enforced on Windows")
	}
	remotePath := "/repo/tool.sh"
	client := &fakeClient{files: map[string]RemoteFile{
		remotePath: {
			Path:        remotePath,
			Revision:    "rev_1",
			ContentType: "text/x-shellscript",
			Content:     "#!/bin/sh\nexit 0\n",
			Mode:        0o755,
		},
	}}
	localDir := t.TempDir()
	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_readonly_executable",
		RemoteRoot:    "/repo",
		LocalRoot:     localDir,
		Scopes:        []string{"relayfile:fs:read:/repo/tool.sh"},
		FullPullEvery: -1,
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	localPath := filepath.Join(localDir, "tool.sh")
	info, err := os.Stat(localPath)
	if err != nil {
		t.Fatalf("stat executable: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o555 {
		t.Fatalf("initial read-only executable mode = %04o, want 0555", got)
	}
	readsBefore := client.readFileCalls
	if _, err := syncer.pushLocal(context.Background()); err != nil {
		t.Fatalf("clean read-only push scan: %v", err)
	}
	if client.readFileCalls != readsBefore {
		t.Fatalf("clean read-only executable was re-read from remote: before=%d after=%d", readsBefore, client.readFileCalls)
	}
	info, err = os.Stat(localPath)
	if err != nil {
		t.Fatalf("stat executable after push scan: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o555 {
		t.Fatalf("read-only executable mode after push scan = %04o, want 0555", got)
	}
}

func TestApplyRemoteFilePreservesExistingFileWhenLocalReadFails(t *testing.T) {
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "notes.md")
	localContent := []byte("local edit\n")
	if err := os.WriteFile(localPath, localContent, 0o644); err != nil {
		t.Fatalf("write local fixture: %v", err)
	}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_remote_apply_read_failure",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	remotePath := "/notes.md"
	syncer.state.Files[remotePath] = trackedFile{
		Revision: "rev_base",
		Type:     remoteTypeFile,
		Mode:     0o644,
		Hash:     hashString("base\n"),
	}
	syncer.readLocalSnapshotFn = func(path string, includeContent bool) (localSnapshot, error) {
		if path == localPath && includeContent {
			return localSnapshot{}, fs.ErrPermission
		}
		return readLocalSnapshot(path, includeContent)
	}

	err = syncer.applyRemoteFile(remotePath, RemoteFile{
		Path:     remotePath,
		Revision: "rev_remote",
		Type:     remoteTypeFile,
		Mode:     0o644,
		Content:  "remote edit\n",
	}, nil)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("remote apply error = %v, want permission failure", err)
	}
	if got, readErr := os.ReadFile(localPath); readErr != nil || !bytes.Equal(got, localContent) {
		t.Fatalf("local file after failed read = %q, err=%v; want preserved", got, readErr)
	}
	if got := syncer.state.Files[remotePath].Revision; got != "rev_base" {
		t.Fatalf("tracked revision advanced to %q after failed local read", got)
	}
}

func TestRefreshShadowContentSkipsSymlinkSnapshots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink behavior differs on Windows")
	}
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "notes.md")
	if err := os.Symlink("target.md", localPath); err != nil {
		t.Fatalf("create symlink fixture: %v", err)
	}
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_shadow_symlink",
		RemoteRoot:  "/",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	remotePath := "/notes.md"
	syncer.state.Files[remotePath] = trackedFile{
		Revision: "rev_symlink",
		Type:     remoteTypeSymlink,
		Target:   "target.md",
		Mode:     0o777,
		Hash:     hashString("target.md"),
	}

	syncer.refreshShadowContentFromDisk(remotePath, "rev_symlink", localPath)
	if content, ok := syncer.readShadowContent(remotePath, "rev_symlink"); ok {
		t.Fatalf("symlink snapshot created a shadow merge base: %q", content)
	}
}

func TestTreeBootstrapPersistsWithinPageBeforeDeadlineAndResumes(t *testing.T) {
	files := make(map[string]RemoteFile, 140)
	for i := 0; i < 140; i++ {
		path := fmt.Sprintf("/neon/advisors/by-project/project-%03d/advisor.json", i)
		files[path] = RemoteFile{
			Path:        path,
			Revision:    fmt.Sprintf("rev_%03d", i),
			ContentType: "application/json",
			Content:     fmt.Sprintf(`{"advisor":%d}`, i),
		}
	}
	base := &fakeClient{files: files}
	client := &delayedBootstrapReadClient{
		fakeClient: base,
		delay:      60 * time.Millisecond,
	}
	stateFile := filepath.Join(t.TempDir(), "state.json")
	localDir := t.TempDir()

	first, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_neon_checkpoint",
		RemoteRoot:  "/neon/advisors/by-project",
		LocalRoot:   localDir,
		StateFile:   stateFile,
		// Four polite bootstrap workers need eight 60ms waves to cross the
		// 32-file durable checkpoint without completing the 140-file page.
		BootstrapTimeout:          550 * time.Millisecond,
		BootstrapMaxFilesPerCycle: -1,
		FullPullEvery:             -1,
	})
	if err != nil {
		t.Fatalf("new first syncer: %v", err)
	}
	if err := first.SyncOnce(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first bootstrap error = %v, want deadline exceeded", err)
	}
	if first.state.BootstrapComplete {
		t.Fatal("deadline-limited bootstrap unexpectedly completed")
	}
	if got := first.state.BootstrapPageOffset; got < bootstrapCheckpointFiles || got >= len(files) {
		t.Fatalf("durable within-page offset = %d, want [%d,%d)", got, bootstrapCheckpointFiles, len(files))
	}
	checkpoint := first.state.BootstrapPageOffset
	if got := first.state.BootstrapFilesSynced; got != checkpoint {
		t.Fatalf("durable files synced = %d, want checkpoint %d", got, checkpoint)
	}
	if got := client.active.Load(); got != 0 {
		t.Fatalf("read workers still active after deadline: %d", got)
	}

	restarted, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:               "ws_neon_checkpoint",
		RemoteRoot:                "/neon/advisors/by-project",
		LocalRoot:                 localDir,
		StateFile:                 stateFile,
		BootstrapTimeout:          3 * time.Second,
		BootstrapMaxFilesPerCycle: -1,
		FullPullEvery:             -1,
	})
	if err != nil {
		t.Fatalf("new restarted syncer: %v", err)
	}
	if err := restarted.SyncOnce(context.Background()); err != nil {
		t.Fatalf("restarted bootstrap: %v", err)
	}
	if !restarted.state.BootstrapComplete {
		t.Fatal("restarted bootstrap did not complete")
	}
	if got := len(restarted.state.Files); got != len(files) {
		t.Fatalf("restarted bootstrap tracked %d files, want %d", got, len(files))
	}
	firstPath := "/neon/advisors/by-project/project-000/advisor.json"
	base.mu.Lock()
	firstPathReads := base.readFileCallsByPath[firstPath]
	base.mu.Unlock()
	if firstPathReads != 1 {
		t.Fatalf("restart reread committed prefix %s %d times, want once", firstPath, firstPathReads)
	}
	if got := client.active.Load(); got != 0 {
		t.Fatalf("read workers still active after completion: %d", got)
	}
}

func TestSyncerDisablesRecursiveWatcherOnDarwinByDefault(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS kqueue safety policy")
	}
	t.Setenv("RELAYFILE_MOUNT_FORCE_RECURSIVE_WATCHER", "")
	syncer, err := NewSyncer(&fakeClient{files: map[string]RemoteFile{}}, SyncerOptions{
		WorkspaceID: "ws_watcher_guard",
		RemoteRoot:  "/",
		LocalRoot:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	watcher, err := syncer.NewFileWatcher(func(string, fsnotify.Op) {})
	if watcher != nil || !errors.Is(err, ErrRecursiveWatcherUnsafe) {
		t.Fatalf("watcher = %#v, err = %v; want macOS safety refusal", watcher, err)
	}
}

// TestPullRestartFastPathSkipsFullPull pins the daemon-restart half of
// the reconcile-stall fix.
//
// On restart against a workspace that has been synced before, the state
// file persists tracked.Files but loses EventsCursor whenever the prior
// daemon never completed a successful bootstrap (the failure mode this
// PR fixes — once a workspace crosses the file-count threshold, the
// initial full pull times out and the cursor is never seeded). Without
// the fast-path, every restart re-tries that same doomed full pull and
// the daemon stays stalled forever.
//
// The fix: when EventsCursor is empty but tracked.Files is non-empty,
// trust the on-disk state and seed the cursor against the events tip
// instead of performing the bootstrap full pull. The trust-but-verify
// periodic full pull (every fullPullEvery cycles) eventually catches
// any drift on a non-empty cycle.
func TestPullRestartFastPathSkipsFullPull(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_seed",
				Type:     "file.created",
				Path:     "/notion/Docs/A.md",
				Revision: "rev_1",
			},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()

	// Pre-populate the state file as if a prior daemon had successfully
	// mirrored the workspace but never resolved an events cursor (this
	// is exactly the production failure mode: pullRemoteFull populated
	// state.Files but resolveLatestEventCursor was never reached because
	// the cycle's context deadline expired first). Note: we also need
	// the local file on disk for state-load consistency.
	if err := os.MkdirAll(filepath.Join(localDir, "Docs"), 0o755); err != nil {
		t.Fatalf("mkdir local: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "Docs", "A.md"), []byte("# A"), 0o644); err != nil {
		t.Fatalf("seed local: %v", err)
	}
	persisted := mountState{
		Files: map[string]trackedFile{
			"/notion/Docs/A.md": {
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Hash:        hashBytes([]byte("# A")),
			},
		},
		// EventsCursor intentionally empty — the prior daemon never got
		// past the bootstrap full pull. LastEventAt set because a
		// previous daemon did successfully observe events at some
		// point; this is the production failure shape (state.json with
		// tracked files + lastEventAt but null eventsCursor).
		LastEventAt: time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano),
		// BootstrapComplete is now the authoritative fast-path gate
		// (the LastEventAt heuristic was unsafe — it let a partial
		// mirror short-circuit the full pull forever, rw_517d60b6).
		// A genuine prior restart that fully mirrored the workspace
		// would have this set; seed it so the fast-path engages.
		BootstrapComplete: true,
	}
	stateBytes, err := json.Marshal(persisted)
	if err != nil {
		t.Fatalf("marshal seed state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localDir, ".relayfile-mount-state.json"), stateBytes, 0o644); err != nil {
		t.Fatalf("write seed state: %v", err)
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_restart_fast_path",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("restart reconcile: %v", err)
	}

	// The fast-path must:
	//   (a) NOT call ListTree (the slow path that times out on big
	//       workspaces).
	//   (b) NOT call ReadFile (would scale per-file).
	//   (c) Seed the events cursor against the current tip so the next
	//       cycle uses the incremental path / short-circuit.
	if client.listTreeCalls != 0 {
		t.Fatalf("expected restart fast-path to skip ListTree; got %d calls", client.listTreeCalls)
	}
	if client.readFileCalls != 0 {
		t.Fatalf("expected restart fast-path to skip ReadFile; got %d calls", client.readFileCalls)
	}
	status := readPublicState(t, localDir)
	if strings.TrimSpace(status.LastSuccessfulReconcileAt) == "" {
		t.Fatalf("expected restart fast-path to mark sync success")
	}

	// Quiet next cycle — short-circuit should now apply because the
	// cursor was seeded.
	listEventsBefore := client.listEventsCalls
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("post-fast-path quiet reconcile: %v", err)
	}
	if client.listEventsCalls-listEventsBefore != 1 {
		t.Fatalf("expected exactly one ListEvents probe on quiet cycle, got %d", client.listEventsCalls-listEventsBefore)
	}
	if client.listTreeCalls != 0 || client.readFileCalls != 0 {
		t.Fatalf("expected quiet post-restart cycle to remain a pure no-op; tree=%d read=%d",
			client.listTreeCalls, client.readFileCalls)
	}
}

func TestPullReusedMountWithPersistedCursorUsesIncrementalOnly(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_2",
				ContentType: "text/markdown",
				Content:     "# A v2",
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_1",
				Type:     "file.created",
				Path:     "/notion/Docs/A.md",
				Revision: "rev_1",
			},
			{
				EventID:  "evt_2",
				Type:     "file.updated",
				Path:     "/notion/Docs/A.md",
				Revision: "rev_2",
			},
		},
		revisionCounter: 2,
		eventCounter:    2,
	}
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "Docs", "A.md")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("# A v1"), 0o644); err != nil {
		t.Fatalf("seed local: %v", err)
	}
	if err := writeMountState(filepath.Join(localDir, ".relayfile-mount-state.json"), mountState{
		Files: map[string]trackedFile{
			"/notion/Docs/A.md": {
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Hash:        hashBytes([]byte("# A v1")),
			},
		},
		EventsCursor:      "evt_1",
		BootstrapComplete: true,
	}); err != nil {
		t.Fatalf("write seed state: %v", err)
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID: "ws_reuse_cursor",
		RemoteRoot:  "/notion",
		LocalRoot:   localDir,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("reused cursor reconcile: %v", err)
	}

	if client.listTreeCalls != 0 {
		t.Fatalf("expected persisted cursor reuse to skip full tree pull; got %d ListTree call(s)", client.listTreeCalls)
	}
	if client.latestEventIDCalls != 0 {
		t.Fatalf("expected persisted cursor reuse not to resolve latest cursor; got %d call(s)", client.latestEventIDCalls)
	}
	assertLocalFileContent(t, localPath, "# A v2")
	if got := strings.TrimSpace(syncer.state.EventsCursor); got != "evt_2" {
		t.Fatalf("expected cursor to advance to evt_2, got %q", got)
	}
}

func TestPullRestartFastPathRetriesCursorDeadlineBeforeFullPull(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_seed",
				Type:     "file.created",
				Path:     "/notion/Docs/A.md",
				Revision: "rev_1",
			},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	client.latestEventIDHook = func(call int) (string, error) {
		if call == 1 {
			return "", context.DeadlineExceeded
		}
		return "evt_seed", nil
	}
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "Docs", "A.md")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("# A"), 0o644); err != nil {
		t.Fatalf("seed local: %v", err)
	}
	if err := writeMountState(filepath.Join(localDir, ".relayfile-mount-state.json"), mountState{
		Files: map[string]trackedFile{
			"/notion/Docs/A.md": {
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Hash:        hashBytes([]byte("# A")),
			},
		},
		BootstrapComplete: true,
	}); err != nil {
		t.Fatalf("write seed state: %v", err)
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_restart_cursor_retry",
		RemoteRoot:    "/notion",
		LocalRoot:     localDir,
		CursorTimeout: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("restart reconcile should retry cursor resolution: %v", err)
	}

	if client.latestEventIDCalls != 2 {
		t.Fatalf("expected cursor resolution to retry once, got %d call(s)", client.latestEventIDCalls)
	}
	if client.listTreeCalls != 0 || client.readFileCalls != 0 {
		t.Fatalf("expected retrying fast-path to avoid full pull; tree=%d read=%d", client.listTreeCalls, client.readFileCalls)
	}
	if got := strings.TrimSpace(syncer.state.EventsCursor); got != "evt_seed" {
		t.Fatalf("expected retry to seed evt_seed, got %q", got)
	}
}

func TestPullRestartFastPathTimeoutDoesNotFallBackToFullPull(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/notion/Docs/A.md": {
				Path:        "/notion/Docs/A.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# A",
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_seed",
				Type:     "file.created",
				Path:     "/notion/Docs/A.md",
				Revision: "rev_1",
			},
		},
		latestEventIDErr: context.DeadlineExceeded,
		revisionCounter:  1,
		eventCounter:     1,
	}
	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "Docs", "A.md")
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		t.Fatalf("mkdir local: %v", err)
	}
	if err := os.WriteFile(localPath, []byte("# A"), 0o644); err != nil {
		t.Fatalf("seed local: %v", err)
	}
	if err := writeMountState(filepath.Join(localDir, ".relayfile-mount-state.json"), mountState{
		Files: map[string]trackedFile{
			"/notion/Docs/A.md": {
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Hash:        hashBytes([]byte("# A")),
			},
		},
		BootstrapComplete: true,
	}); err != nil {
		t.Fatalf("write seed state: %v", err)
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_restart_cursor_timeout",
		RemoteRoot:    "/notion",
		LocalRoot:     localDir,
		CursorTimeout: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.Reconcile(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline after cursor retries, got %v", err)
	}

	if client.latestEventIDCalls != defaultCursorResolutionAttempts {
		t.Fatalf("expected %d cursor attempts, got %d", defaultCursorResolutionAttempts, client.latestEventIDCalls)
	}
	if client.listTreeCalls != 0 || client.readFileCalls != 0 {
		t.Fatalf("expected cursor timeout to avoid full pull fallback; tree=%d read=%d", client.listTreeCalls, client.readFileCalls)
	}
	if got := strings.TrimSpace(syncer.state.EventsCursor); got != "" {
		t.Fatalf("expected cursor to remain empty after failed resolution, got %q", got)
	}
}

func TestPullRestartFastPathPeriodicFullPullStillSkipsLazyGithubRepos(t *testing.T) {
	client := &fakeClient{
		files: map[string]RemoteFile{
			"/README.md": {
				Path:        "/README.md",
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Content:     "# README v1",
			},
			"/github/repos/octocat/hello-world/_index.json": {
				Path:        "/github/repos/octocat/hello-world/_index.json",
				Revision:    "rev_repo_index",
				ContentType: "application/json",
				Content:     `{"repo":"hello-world"}`,
			},
			"/github/repos/octocat/hello-world/issues/issue-1.json": {
				Path:        "/github/repos/octocat/hello-world/issues/issue-1.json",
				Revision:    "rev_issue_1",
				ContentType: "application/json",
				Content:     `{"id":1}`,
			},
		},
		events: []FilesystemEvent{
			{
				EventID:  "evt_seed",
				Type:     "file.created",
				Path:     "/README.md",
				Revision: "rev_1",
			},
		},
		revisionCounter: 1,
		eventCounter:    1,
	}
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "README.md"), []byte("# README v1"), 0o644); err != nil {
		t.Fatalf("seed local readme: %v", err)
	}
	if err := writeMountState(filepath.Join(localDir, ".relayfile-mount-state.json"), mountState{
		Files: map[string]trackedFile{
			"/README.md": {
				Revision:    "rev_1",
				ContentType: "text/markdown",
				Hash:        hashBytes([]byte("# README v1")),
			},
		},
		LastEventAt: time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano),
		// BootstrapComplete: the workspace was fully mirrored by a prior
		// daemon, so the restart fast-path may legitimately skip the
		// bootstrap full pull (authoritative gate, replaces the unsafe
		// LastEventAt-only heuristic).
		BootstrapComplete: true,
	}); err != nil {
		t.Fatalf("write seed state: %v", err)
	}

	syncer, err := NewSyncer(client, SyncerOptions{
		WorkspaceID:   "ws_restart_lazy_periodic",
		RemoteRoot:    "/",
		LocalRoot:     localDir,
		LazyRepos:     boolPtr(true),
		FullPullEvery: 2,
	})
	if err != nil {
		t.Fatalf("new syncer failed: %v", err)
	}

	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("restart reconcile: %v", err)
	}
	if client.listTreeCalls != 0 {
		t.Fatalf("expected restart fast-path to skip ListTree; got %d calls", client.listTreeCalls)
	}
	if client.readFileCalls != 0 {
		t.Fatalf("expected restart fast-path to skip ReadFile; got %d calls", client.readFileCalls)
	}

	client.files["/README.md"] = RemoteFile{
		Path:        "/README.md",
		Revision:    "rev_2",
		ContentType: "text/markdown",
		Content:     "# README v2",
	}
	client.appendEvent("file.updated", "/README.md", "rev_2")
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("incremental reconcile after restart: %v", err)
	}

	client.files["/README.md"] = RemoteFile{
		Path:        "/README.md",
		Revision:    "rev_3",
		ContentType: "text/markdown",
		Content:     "# README v3",
	}
	client.appendEvent("file.updated", "/README.md", "rev_3")
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatalf("periodic full-pull reconcile after restart: %v", err)
	}

	if client.listTreeCalls != 1 {
		t.Fatalf("expected exactly one periodic ListTree call, got %d", client.listTreeCalls)
	}
	if got := client.readFileCallsByPath["/github/repos/octocat/hello-world/_index.json"]; got != 0 {
		t.Fatalf("expected periodic full pull to skip repo _index reads in lazy mode, got %d", got)
	}
	if got := client.readFileCallsByPath["/github/repos/octocat/hello-world/issues/issue-1.json"]; got != 0 {
		t.Fatalf("expected periodic full pull to skip issue reads in lazy mode, got %d", got)
	}
	assertLocalFileContent(t, filepath.Join(localDir, "README.md"), "# README v3")
}
