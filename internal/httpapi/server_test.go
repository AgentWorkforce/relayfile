package httpapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentworkforce/relayfile/internal/relayfile"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

func TestAuthRequired(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	req := httptest.NewRequest(http.MethodGet, "/v1/workspaces/ws_1/fs/tree?path=/", nil)
	rec := httptest.NewRecorder()

	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestHealthAdvertisesSymlinkCapability(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d", rec.Code)
	}
	var payload struct {
		Features []string `json:"features"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	for _, feature := range payload.Features {
		if feature == "symlink-v1" {
			return
		}
	}
	t.Fatalf("health features = %v, want symlink-v1", payload.Features)
}

func TestDashboardRoute(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/dashboard",
	})

	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("Content-Type"); !strings.Contains(got, "text/html") {
		t.Fatalf("expected text/html content type, got %q", got)
	}
	if !strings.Contains(resp.Body.String(), "RelayFile Control Surface") {
		t.Fatalf("expected dashboard html title in response body")
	}
}

func TestDashboardRouteRejectsNonGET(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/dashboard",
	})

	if resp.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d (%s)", resp.Code, resp.Body.String())
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode error payload: %v", err)
	}
	if payload["code"] != "not_found" {
		t.Fatalf("expected not_found code, got %v", payload["code"])
	}
}

func TestFileEventsWebSocketCatchUpAndPingPong(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID:   "ws_socket",
		Path:          "/notion/Docs/One.md",
		IfMatch:       "0",
		ContentType:   "text/markdown",
		Content:       "# one",
		CorrelationID: "corr_socket_1",
	}); err != nil {
		t.Fatalf("seed write failed: %v", err)
	}

	server := httptest.NewServer(NewServer(store))
	defer server.Close()

	token := mustTestJWT(t, "dev-secret", "ws_socket", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/workspaces/ws_socket/fs/ws?token=" + token

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	var catchUp map[string]any
	if err := wsjson.Read(ctx, conn, &catchUp); err != nil {
		t.Fatalf("read catch-up event failed: %v", err)
	}
	if catchUp["type"] != "file.created" {
		t.Fatalf("expected file.created catch-up event, got %v", catchUp["type"])
	}
	if catchUp["path"] != "/notion/Docs/One.md" {
		t.Fatalf("unexpected catch-up path: %v", catchUp["path"])
	}
	if catchUp["inlineContent"] != true || catchUp["content"] != "# one" {
		t.Fatalf("catch-up event did not inline current file content: %+v", catchUp)
	}
	if catchUp["contentType"] != "text/markdown" || catchUp["contentHash"] == "" {
		t.Fatalf("catch-up event did not carry content metadata: %+v", catchUp)
	}

	if err := wsjson.Write(ctx, conn, map[string]any{"type": "ping"}); err != nil {
		t.Fatalf("write ping failed: %v", err)
	}
	var pong map[string]any
	if err := wsjson.Read(ctx, conn, &pong); err != nil {
		t.Fatalf("read pong failed: %v", err)
	}
	if pong["type"] != "pong" {
		t.Fatalf("expected pong response, got %v", pong["type"])
	}

	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID:   "ws_socket",
		Path:          "/notion/Docs/Two.md",
		IfMatch:       "0",
		ContentType:   "text/markdown",
		Content:       "# two",
		CorrelationID: "corr_socket_2",
	}); err != nil {
		t.Fatalf("live write failed: %v", err)
	}

	var live map[string]any
	if err := wsjson.Read(ctx, conn, &live); err != nil {
		t.Fatalf("read live event failed: %v", err)
	}
	if live["type"] != "file.created" {
		t.Fatalf("expected file.created live event, got %v", live["type"])
	}
	if live["path"] != "/notion/Docs/Two.md" {
		t.Fatalf("unexpected live event path: %v", live["path"])
	}
	if live["origin"] != "agent_write" {
		t.Fatalf("expected live write event origin=agent_write, got %v", live["origin"])
	}
	if live["inlineContent"] != true || live["content"] != "# two" {
		t.Fatalf("live event did not inline current file content: %+v", live)
	}
}

func TestFileEventsWebSocketEnvelopeCarriesTypeMetadata(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	const workspaceID = "ws_socket_metadata"
	if _, _, errs := store.BulkWrite(workspaceID, []relayfile.BulkWriteFile{{
		Path: "/seed", Type: "file", Mode: 0o755, ContentType: "text/plain", Content: "seed",
	}}); len(errs) != 0 {
		t.Fatalf("seed writes failed: %v", errs)
	}
	server := httptest.NewServer(NewServer(store))
	defer server.Close()
	token := mustTestJWT(t, "dev-secret", workspaceID, "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/workspaces/"+workspaceID+"/fs/ws?token="+token, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	var seedEvent map[string]any
	if err := wsjson.Read(ctx, conn, &seedEvent); err != nil {
		t.Fatalf("read seed event failed: %v", err)
	}
	if _, err := store.WriteFile(relayfile.WriteRequest{WorkspaceID: workspaceID, Path: "/link", IfMatch: "0", Type: "symlink", Target: "bin/run", Mode: 0o777, ContentType: "application/x-symlink", Content: "bin/run", Encoding: "utf-8"}); err != nil {
		t.Fatalf("write symlink failed: %v", err)
	}
	var message map[string]any
	if err := wsjson.Read(ctx, conn, &message); err != nil {
		t.Fatalf("read event failed: %v", err)
	}
	metadata, ok := message["typeMetadata"].(map[string]any)
	if !ok || metadata["type"] != "symlink" || metadata["target"] != "bin/run" || metadata["mode"] != float64(0o777) {
		t.Fatalf("websocket metadata = %#v, full message=%#v", message["typeMetadata"], message)
	}
}

func TestGithubWorkingTreeTarExportFiltersAndPreservesMetadata(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	const workspaceID, prefix, sha = "ws_tar_metadata", "/github/repos/acme/repo/contents", "abc123"
	_, _, errs := store.BulkWrite(workspaceID, []relayfile.BulkWriteFile{
		{Path: prefix + "/dir%20name/README.md@" + sha + ".json", Type: "file", Mode: 0o755, ContentType: "text/plain", Content: "hello"},
		{Path: prefix + "/link@" + sha + ".json", Type: "symlink", Target: "README.md", Mode: 0o777, ContentType: "application/x-symlink", Content: "README.md", Encoding: "utf-8"},
		{Path: prefix + "/.git/config@" + sha + ".json", Type: "file", ContentType: "text/plain", Content: "secret"},
		{Path: prefix + "/.git%2Fhooks/pre-commit@" + sha + ".json", Type: "file", ContentType: "text/plain", Content: "secret"},
		{Path: prefix + "/.github/workflows/ci@" + sha + ".json", Type: "file", ContentType: "text/plain", Content: "name: ci"},
		{Path: "/other/file@" + sha + ".json", Type: "file", ContentType: "text/plain", Content: "outside"},
	})
	if len(errs) != 0 {
		t.Fatalf("seed writes failed: %v", errs)
	}
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", workspaceID, "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
	req := httptest.NewRequest(http.MethodGet, "/v1/workspaces/"+workspaceID+"/fs/export?format=tar&decode=github-working-tree&pathPrefix="+url.QueryEscape(prefix)+"&headSha="+sha, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Correlation-Id", "corr_tar_metadata")
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("export status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	gz, err := gzip.NewReader(bytes.NewReader(recorder.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]*tar.Header{}
	for {
		header, nextErr := tr.Next()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			t.Fatalf("tar: %v", nextErr)
		}
		copyHeader := *header
		seen[header.Name] = &copyHeader
	}
	if len(seen) != 3 || seen["dir name/README.md"] == nil || seen["link"] == nil || seen[".github/workflows/ci"] == nil {
		t.Fatalf("tar entries=%v", seen)
	}
	if seen["dir name/README.md"].Mode&0o777 != 0o755 || seen["link"].Typeflag != tar.TypeSymlink || seen["link"].Linkname != "README.md" {
		t.Fatalf("metadata not preserved: readme=%+v link=%+v", seen["dir name/README.md"], seen["link"])
	}
}

func TestSingularPutClearsStaleSymlinkMetadata(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	const workspaceID, filePath = "ws_put_metadata_http", "/current"
	_, _, errs := store.BulkWrite(workspaceID, []relayfile.BulkWriteFile{{
		Path: filePath, Type: "symlink", Target: "old", Mode: 0o777,
		ContentType: "application/x-symlink", Content: "old", Encoding: "utf-8",
	}})
	if len(errs) != 0 {
		t.Fatalf("seed writes failed: %v", errs)
	}
	file, err := store.ReadFile(workspaceID, filePath)
	if err != nil {
		t.Fatalf("read seed: %v", err)
	}
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", workspaceID, "Worker1", []string{"fs:write"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=" + url.QueryEscape(filePath),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_put_metadata",
			"If-Match":         file.Revision,
		},
		body: map[string]any{"contentType": "text/plain", "content": "regular"},
	})
	if resp.Code != http.StatusOK && resp.Code != http.StatusAccepted {
		t.Fatalf("PUT status=%d body=%s", resp.Code, resp.Body.String())
	}
	updated, err := store.ReadFile(workspaceID, filePath)
	if err != nil {
		t.Fatalf("read updated file: %v", err)
	}
	if updated.Type != "file" || updated.Target != "" || updated.Content != "regular" {
		t.Fatalf("stale metadata after PUT: %+v", updated)
	}
}

func TestSingularPutInvalidTypeMetadataReturnsBadRequest(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	const workspaceID, filePath = "ws_put_invalid_metadata", "/current"
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", workspaceID, "Worker1", []string{"fs:write"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=" + url.QueryEscape(filePath),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_put_invalid_metadata",
			"If-Match":         "0",
		},
		body: map[string]any{"type": "symlink", "content": "target", "encoding": "base64"},
	})
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("invalid symlink metadata status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestACLFiltersHTTPEventsAndWebSocketCatchUpAndLive(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	workspaceID := "ws_acl_event_filter"
	write := func(path, content string, semantics relayfile.FileSemantics) {
		t.Helper()
		if _, err := store.WriteFile(relayfile.WriteRequest{
			WorkspaceID: workspaceID,
			Path:        path,
			IfMatch:     "0",
			ContentType: "text/plain",
			Content:     content,
			Semantics:   semantics,
		}); err != nil {
			t.Fatalf("seed %s failed: %v", path, err)
		}
	}
	write("/public.md", "public", relayfile.FileSemantics{})
	write("/secret/.relayfile.acl", `{"semantics":{"permissions":["deny:agent:Limited"]}}`, relayfile.FileSemantics{Permissions: []string{"deny:agent:Limited"}})
	write("/secret/hidden.md", "secret", relayfile.FileSemantics{})

	server := httptest.NewServer(NewServer(store))
	defer server.Close()
	limitedToken := mustTestJWT(t, "dev-secret", workspaceID, "Limited", []string{"fs:read"}, time.Now().Add(time.Hour))
	headers := map[string]string{
		"Authorization":    "Bearer " + limitedToken,
		"X-Correlation-Id": "corr_acl_event_filter",
	}
	for _, direction := range []string{"", "desc"} {
		path := "/v1/workspaces/" + workspaceID + "/fs/events?limit=100"
		if direction != "" {
			path += "&direction=" + direction
		}
		resp := doRequest(t, NewServer(store), request{method: http.MethodGet, path: path, headers: headers})
		if resp.Code != http.StatusOK {
			t.Fatalf("events %s returned %d: %s", direction, resp.Code, resp.Body.String())
		}
		var feed relayfile.EventFeed
		if err := json.NewDecoder(resp.Body).Decode(&feed); err != nil {
			t.Fatalf("decode events %s: %v", direction, err)
		}
		for _, event := range feed.Events {
			if strings.Contains(event.Path, "/secret/") {
				t.Fatalf("ACL-hidden event leaked in %s feed: %+v", direction, event)
			}
		}
		if len(feed.Events) != 1 || feed.Events[0].Path != "/public.md" {
			t.Fatalf("unexpected visible events in %s feed: %+v", direction, feed.Events)
		}
		if feed.NextCursor != nil {
			t.Fatalf("hidden events leaked through cursor in %s feed: %v", direction, *feed.NextCursor)
		}
	}

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/workspaces/" + workspaceID + "/fs/ws?token=" + limitedToken
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	var catchUp map[string]any
	if err := wsjson.Read(ctx, conn, &catchUp); err != nil {
		t.Fatalf("read visible catch-up event: %v", err)
	}
	if catchUp["path"] != "/public.md" || catchUp["content"] != "public" || catchUp["inlineContent"] != true {
		t.Fatalf("unexpected catch-up event: %+v", catchUp)
	}
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "ping"}); err != nil {
		t.Fatalf("write ping failed: %v", err)
	}
	var pong map[string]any
	if err := wsjson.Read(ctx, conn, &pong); err != nil || pong["type"] != "pong" {
		t.Fatalf("expected pong after filtered catch-up, got %+v (%v)", pong, err)
	}
	write("/secret/live-hidden.md", "secret-live", relayfile.FileSemantics{})
	write("/public-live.md", "public-live", relayfile.FileSemantics{})
	var live map[string]any
	if err := wsjson.Read(ctx, conn, &live); err != nil {
		t.Fatalf("read visible live event: %v", err)
	}
	if live["path"] != "/public-live.md" || live["content"] != "public-live" || live["inlineContent"] != true {
		t.Fatalf("unexpected visible live event: %+v", live)
	}
}

func TestACLDeleteEventSnapshotAndPathNormalization(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	workspaceID := "ws_acl_delete_snapshot"
	created, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: workspaceID,
		Path:        "/docs/deleted.md",
		IfMatch:     "0",
		Content:     "secret",
		Semantics:   relayfile.FileSemantics{Permissions: []string{"deny:agent:Limited"}},
	})
	if err != nil {
		t.Fatalf("seed protected file failed: %v", err)
	}
	if _, err := store.DeleteFile(relayfile.DeleteRequest{WorkspaceID: workspaceID, Path: "/docs/deleted.md", IfMatch: created.TargetRevision}); err != nil {
		t.Fatalf("delete protected file failed: %v", err)
	}
	feed, err := store.GetEvents(workspaceID, "", "", 100)
	if err != nil || len(feed.Events) != 2 {
		t.Fatalf("unexpected event feed: %+v (%v)", feed, err)
	}
	server := NewServer(store)
	claims := tokenClaims{WorkspaceID: workspaceID, AgentName: "Limited", Scopes: map[string]struct{}{"fs:read": {}}}
	for _, event := range feed.Events {
		if event.Type != "file.deleted" {
			continue
		}
		if s := event.ACLPermissions; len(s) == 0 {
			t.Fatalf("delete event lost ACL snapshot: %+v", event)
		}
		if server.eventVisibleToClaims(workspaceID, claims, event) {
			t.Fatalf("protected delete event became visible: %+v", event)
		}
	}
	deleteEvent := relayfile.Event{Type: "file.deleted", Path: "/docs/deleted.md"}
	for _, event := range feed.Events {
		if event.Type == "file.deleted" {
			deleteEvent = event
			break
		}
	}
	deleteEvent.Path = "/docs/../docs/deleted.md"
	if server.eventVisibleToClaims(workspaceID, claims, deleteEvent) {
		t.Fatal("normalized protected path was treated as visible")
	}
}

// TestACLAckRenameDeleteEventHiddenFromDeniedAgent is the adversarial,
// real-code end-to-end proof for the ack-rename half of ACL-423:
// reconcileAckedDraftLocked emits the draft's file.deleted directly via
// appendWorkspaceEventLocked (classification-exempt, bypassing
// recordWriteWithACLPermissionsLocked), so it must independently snapshot
// the draft's ACL before the File record disappears from ws.Files. This
// drives the real WriteFile -> AcknowledgeWriteback production path (not a
// synthetic relayfile.Event) and asserts what a file-level-denied agent
// actually receives over both the HTTP events feed and the websocket
// catch-up feed.
func TestACLAckRenameDeleteEventHiddenFromDeniedAgent(t *testing.T) {
	t.Parallel()
	const workspaceID = "ws_acl_ack_rename_delete"
	const draftPath = "/slack/channels/C0ALQ06AAUT/messages/messages 0e89a031-65f0-480e-a823-ab1d94b324ea.json"
	const canonicalPath = "/slack/channels/C0ALQ06AAUT/messages/1780018871.351819.json"
	const denyRule = "deny:agent:Limited"

	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true, ExternalWritebackMode: true})
	t.Cleanup(store.Close)
	created, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: workspaceID,
		Path:        draftPath,
		IfMatch:     "0",
		ContentType: "application/json",
		Content:     `{"text":"hi"}`,
		// allow:public makes this an ordinary "everyone but Limited" ACL —
		// filePermissionAllows fails closed for ANY agent once an
		// enforceable rule exists with no matching allow, so a bare
		// deny:agent:Limited alone would (correctly) also hide this from
		// Trusted, and the test needs a genuine visible/hidden split to be
		// adversarial.
		Semantics:     relayfile.FileSemantics{Permissions: []string{"allow:public", denyRule}},
		CorrelationID: "corr_draft_write",
	})
	if err != nil {
		t.Fatalf("seed protected draft failed: %v", err)
	}
	if _, err := store.AcknowledgeWriteback(workspaceID, created.OpID, relayfile.WritebackAck{
		Success:    true,
		ExternalID: "1780018871.351819",
	}, "corr_ack_1"); err != nil {
		t.Fatalf("ack failed: %v", err)
	}
	if _, err := store.ReadFile(workspaceID, canonicalPath); err != nil {
		t.Fatalf("expected the draft renamed to the canonical path: %v", err)
	}

	server := httptest.NewServer(NewServer(store))
	// Cleanup (not defer): a parallel subtest resumes only after this
	// function body returns, which happens immediately once t.Run hits
	// t.Parallel() — a plain defer here would close the server out from
	// under the still-pending subtests.
	t.Cleanup(server.Close)

	cases := []struct {
		name        string
		agentName   string
		wantVisible bool
	}{
		{name: "file_level_denied_agent_cannot_see_draft_ever_existed", agentName: "Limited", wantVisible: false},
		{name: "unrestricted_agent_sees_the_full_rename", agentName: "Trusted", wantVisible: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			token := mustTestJWT(t, "dev-secret", workspaceID, tc.agentName, []string{"fs:read"}, time.Now().Add(time.Hour))
			headers := map[string]string{"Authorization": "Bearer " + token, "X-Correlation-Id": "corr_" + tc.name}

			resp := doRequest(t, NewServer(store), request{method: http.MethodGet, path: "/v1/workspaces/" + workspaceID + "/fs/events?limit=100", headers: headers})
			if resp.Code != http.StatusOK {
				t.Fatalf("events returned %d: %s", resp.Code, resp.Body.String())
			}
			var feed relayfile.EventFeed
			if err := json.NewDecoder(resp.Body).Decode(&feed); err != nil {
				t.Fatalf("decode events: %v", err)
			}
			var sawDraftDelete, sawCanonicalCreate bool
			for _, event := range feed.Events {
				if event.Type == "file.deleted" && event.Path == draftPath {
					sawDraftDelete = true
				}
				if event.Type == "file.created" && event.Path == canonicalPath {
					sawCanonicalCreate = true
				}
			}
			if sawDraftDelete != tc.wantVisible {
				t.Fatalf("HTTP feed: draft delete visibility = %v, want %v (events=%+v)", sawDraftDelete, tc.wantVisible, feed.Events)
			}
			if sawCanonicalCreate != tc.wantVisible {
				t.Fatalf("HTTP feed: canonical create visibility = %v, want %v (events=%+v)", sawCanonicalCreate, tc.wantVisible, feed.Events)
			}

			wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/workspaces/" + workspaceID + "/fs/ws?token=" + token
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, _, err := websocket.Dial(ctx, wsURL, nil)
			if err != nil {
				t.Fatalf("websocket dial failed: %v", err)
			}
			defer conn.Close(websocket.StatusNormalClosure, "")

			if tc.wantVisible {
				var originalCreated map[string]any
				if err := wsjson.Read(ctx, conn, &originalCreated); err != nil {
					t.Fatalf("read original draft-created catch-up event: %v", err)
				}
				if originalCreated["type"] != "file.created" || originalCreated["path"] != draftPath {
					t.Fatalf("unexpected first catch-up event: %+v", originalCreated)
				}
				var deleted map[string]any
				if err := wsjson.Read(ctx, conn, &deleted); err != nil {
					t.Fatalf("read draft-deleted catch-up event: %v", err)
				}
				if deleted["type"] != "file.deleted" || deleted["path"] != draftPath {
					t.Fatalf("unexpected second catch-up event: %+v", deleted)
				}
				var createdEvt map[string]any
				if err := wsjson.Read(ctx, conn, &createdEvt); err != nil {
					t.Fatalf("read canonical-created catch-up event: %v", err)
				}
				if createdEvt["type"] != "file.created" || createdEvt["path"] != canonicalPath {
					t.Fatalf("unexpected third catch-up event: %+v", createdEvt)
				}
			}
			// Whether or not the rename was visible, no further catch-up
			// events remain queued: for the denied agent this proves ZERO
			// leakage (not even a truncated/garbled event — the original
			// draft creation is denied the same way), and for the
			// unrestricted agent it proves nothing beyond the three expected
			// events was emitted.
			if err := wsjson.Write(ctx, conn, map[string]any{"type": "ping"}); err != nil {
				t.Fatalf("write ping failed: %v", err)
			}
			var pong map[string]any
			if err := wsjson.Read(ctx, conn, &pong); err != nil || pong["type"] != "pong" {
				t.Fatalf("expected pong immediately after catch-up (wantVisible=%v), got %+v (%v)", tc.wantVisible, pong, err)
			}
		})
	}
}

// TestACLSweepDeleteEventHiddenFromDeniedAgent is the adversarial, real-code
// end-to-end proof for the sweep half of ACL-423: SweepWritebackDrafts's
// removal also goes through removeDraftLocked's classification-exempt
// appendWorkspaceEventLocked call. This drives WriteFile -> ack (clearing the
// pending op, mirroring how a delivered draft's op stops blocking the sweep)
// -> the real SweepWritebackDrafts entry point, then asserts visibility over
// the real HTTP events endpoint for a file-level-denied agent vs. an
// unrestricted one.
func TestACLSweepDeleteEventHiddenFromDeniedAgent(t *testing.T) {
	t.Parallel()
	const workspaceID = "ws_acl_sweep_delete"
	const residuePath = "/slack/channels/C0ALQ06AAUT/messages/messages 15250fcf-de54-44b0-a808-c8e514480647.json"
	const denyRule = "deny:agent:Limited"

	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true, ExternalWritebackMode: true})
	t.Cleanup(store.Close)
	created, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: workspaceID,
		Path:        residuePath,
		IfMatch:     "0",
		ContentType: "application/json",
		Content:     `{"text":"old"}`,
		// allow:public + deny:agent:Limited: see the comment in
		// TestACLAckRenameDeleteEventHiddenFromDeniedAgent on why a bare
		// deny rule alone can't produce a visible/hidden split here.
		Semantics:     relayfile.FileSemantics{Permissions: []string{"allow:public", denyRule}},
		CorrelationID: "corr_residue_write",
	})
	if err != nil {
		t.Fatalf("seed protected residue failed: %v", err)
	}
	// Ack without an externalId: the op stops blocking the sweep (no longer
	// pending/running) while the draft itself is left untouched — exactly
	// the "delivered, but pre-dates the rename-at-ack contract" residue
	// shape SweepWritebackDrafts exists to drain.
	if _, err := store.AcknowledgeWriteback(workspaceID, created.OpID, relayfile.WritebackAck{Success: true}, "corr_ack_1"); err != nil {
		t.Fatalf("ack failed: %v", err)
	}
	if _, err := store.ReadFile(workspaceID, residuePath); err != nil {
		t.Fatalf("draft must remain until swept: %v", err)
	}
	sweepResult, err := store.SweepWritebackDrafts(workspaceID, relayfile.SweepDraftsRequest{Apply: true, CorrelationID: "corr_sweep_1"})
	if err != nil {
		t.Fatalf("sweep failed: %v", err)
	}
	if len(sweepResult.Removed) != 1 || sweepResult.Removed[0].Path != residuePath {
		t.Fatalf("expected the protected residue swept, got %v", sweepResult.Removed)
	}

	server := NewServer(store)

	cases := []struct {
		name        string
		agentName   string
		wantVisible bool
	}{
		{name: "file_level_denied_agent_cannot_see_swept_residue", agentName: "Limited", wantVisible: false},
		{name: "unrestricted_agent_sees_swept_residue", agentName: "Trusted", wantVisible: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			token := mustTestJWT(t, "dev-secret", workspaceID, tc.agentName, []string{"fs:read"}, time.Now().Add(time.Hour))
			headers := map[string]string{"Authorization": "Bearer " + token, "X-Correlation-Id": "corr_" + tc.name}
			resp := doRequest(t, server, request{method: http.MethodGet, path: "/v1/workspaces/" + workspaceID + "/fs/events?limit=100", headers: headers})
			if resp.Code != http.StatusOK {
				t.Fatalf("events returned %d: %s", resp.Code, resp.Body.String())
			}
			var feed relayfile.EventFeed
			if err := json.NewDecoder(resp.Body).Decode(&feed); err != nil {
				t.Fatalf("decode events: %v", err)
			}
			var sawResidueDelete bool
			for _, event := range feed.Events {
				if event.Type == "file.deleted" && event.Path == residuePath {
					sawResidueDelete = true
				}
			}
			if sawResidueDelete != tc.wantVisible {
				t.Fatalf("residue delete visibility = %v, want %v (events=%+v)", sawResidueDelete, tc.wantVisible, feed.Events)
			}
		})
	}
}

// TestLegacyFileDeletedEventWithoutACLSnapshotFailsClosedAfterUpgrade covers
// finding (2): a state.json written before the ACL-snapshot mechanism
// existed (or by any producer that failed to snapshot) has file.deleted
// events with no recoverable ACL history. Since the deleted file's own File
// record — the only place a file-level permission could have lived — is
// gone, there is no way to tell "definitely never restricted" apart from
// "restricted, but we can no longer prove it". This simulates that upgrade
// by round-tripping a real on-disk snapshot through the JSON state backend
// and surgically removing one event's recorded ACL snapshot (as if it had
// been written by code that pre-dates ACLPermissionsByEvent), then asserts:
//   - the reloaded legacy event comes back with ACLPermissions == nil
//     (relayfile-side migration signal for "unknown"),
//   - it fails closed over both the internal visibility check and the real
//     HTTP events endpoint, even for an agent with no matching deny rule —
//     because we cannot rule one out,
//   - a sibling delete event whose (empty) snapshot DID survive reload
//     stays visible, and a brand-new delete created after the reload in the
//     same process also stays visible — the fail-closed rule must not
//     swallow ordinary, fully-verified post-upgrade behavior.
func TestLegacyFileDeletedEventWithoutACLSnapshotFailsClosedAfterUpgrade(t *testing.T) {
	t.Parallel()
	const workspaceID = "ws_legacy_acl_upgrade"
	const protectedPath = "/legacy/protected.md"
	const unrestrictedPath = "/legacy/public.md"
	const denyRule = "deny:agent:Limited"

	statePath := filepath.Join(t.TempDir(), "state.json")
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		StateBackend:   relayfile.NewJSONFileStateBackend(statePath),
		DisableWorkers: true,
	})

	protected, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: workspaceID,
		Path:        protectedPath,
		IfMatch:     "0",
		Content:     "secret",
		Semantics:   relayfile.FileSemantics{Permissions: []string{denyRule}},
	})
	if err != nil {
		t.Fatalf("seed protected file failed: %v", err)
	}
	if _, err := store.DeleteFile(relayfile.DeleteRequest{WorkspaceID: workspaceID, Path: protectedPath, IfMatch: protected.TargetRevision}); err != nil {
		t.Fatalf("delete protected file failed: %v", err)
	}
	unrestricted, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: workspaceID,
		Path:        unrestrictedPath,
		IfMatch:     "0",
		Content:     "public",
	})
	if err != nil {
		t.Fatalf("seed unrestricted file failed: %v", err)
	}
	if _, err := store.DeleteFile(relayfile.DeleteRequest{WorkspaceID: workspaceID, Path: unrestrictedPath, IfMatch: unrestricted.TargetRevision}); err != nil {
		t.Fatalf("delete unrestricted file failed: %v", err)
	}

	feed, err := store.GetEvents(workspaceID, "", "", 100)
	if err != nil {
		t.Fatalf("get events failed: %v", err)
	}
	var protectedDeleteID, unrestrictedDeleteID string
	for _, event := range feed.Events {
		switch {
		case event.Type == "file.deleted" && event.Path == protectedPath:
			protectedDeleteID = event.EventID
		case event.Type == "file.deleted" && event.Path == unrestrictedPath:
			unrestrictedDeleteID = event.EventID
		}
	}
	if protectedDeleteID == "" || unrestrictedDeleteID == "" {
		t.Fatalf("expected both delete events recorded, got %+v", feed.Events)
	}
	store.Close()

	// Surgically strip the recorded ACL snapshot for the protected delete
	// only, simulating a state.json written before ACLPermissionsByEvent
	// existed (the unrestricted delete's entry — empty but present — is left
	// alone, simulating an entry that DID survive from a version with this
	// fix already applied).
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	var snapshot map[string]any
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}
	workspaces, _ := snapshot["workspaces"].(map[string]any)
	wsSnapshot, _ := workspaces[workspaceID].(map[string]any)
	aclMap, _ := wsSnapshot["aclPermissionsByEvent"].(map[string]any)
	if aclMap == nil {
		t.Fatalf("expected aclPermissionsByEvent in persisted snapshot: %+v", wsSnapshot)
	}
	if _, ok := aclMap[protectedDeleteID]; !ok {
		t.Fatalf("expected a persisted ACL snapshot entry for the protected delete before stripping it: %+v", aclMap)
	}
	delete(aclMap, protectedDeleteID)
	patched, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal patched state.json: %v", err)
	}
	if err := os.WriteFile(statePath, patched, 0o644); err != nil {
		t.Fatalf("write patched state.json: %v", err)
	}

	// Reopen exactly as a fresh process would on upgrade.
	reloaded := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		StateBackend:   relayfile.NewJSONFileStateBackend(statePath),
		DisableWorkers: true,
	})
	t.Cleanup(reloaded.Close)
	server := NewServer(reloaded)
	// AnyAgent carries no ACL rule targeting it anywhere: the point is that
	// fail-closed hides the legacy event even from an agent nothing denies.
	claims := tokenClaims{WorkspaceID: workspaceID, AgentName: "AnyAgent", Scopes: map[string]struct{}{"fs:read": {}}}

	reloadedFeed, err := reloaded.GetEvents(workspaceID, "", "", 100)
	if err != nil {
		t.Fatalf("get reloaded events failed: %v", err)
	}
	var checkedProtected, checkedUnrestricted bool
	for _, event := range reloadedFeed.Events {
		switch event.EventID {
		case protectedDeleteID:
			checkedProtected = true
			if event.ACLPermissions != nil {
				t.Fatalf("expected the legacy delete event to reload with ACLPermissions == nil (unknown), got %v", event.ACLPermissions)
			}
			if server.eventVisibleToClaims(workspaceID, claims, event) {
				t.Fatal("legacy delete event with no recoverable ACL snapshot must fail closed, even for an agent no rule names — the deleted file may have had a file-level deny we can no longer verify")
			}
		case unrestrictedDeleteID:
			checkedUnrestricted = true
			if event.ACLPermissions == nil {
				t.Fatal("expected the sibling delete event's surviving (empty) ACL snapshot to reload as non-nil")
			}
			if !server.eventVisibleToClaims(workspaceID, claims, event) {
				t.Fatal("preserving allowed behavior: a delete event whose ACL snapshot survived reload (even empty) must remain visible")
			}
		}
	}
	if !checkedProtected || !checkedUnrestricted {
		t.Fatalf("expected to find both delete events after reload, got %+v", reloadedFeed.Events)
	}

	// A brand-new delete created after the upgrade, in the same reloaded
	// process, must also stay visible: the fail-closed rule is scoped to
	// genuinely unsnapshotted events, not "any file.deleted with no
	// permissions".
	freshPath := "/legacy/fresh.md"
	fresh, err := reloaded.WriteFile(relayfile.WriteRequest{WorkspaceID: workspaceID, Path: freshPath, IfMatch: "0", Content: "fresh"})
	if err != nil {
		t.Fatalf("seed fresh file failed: %v", err)
	}
	if _, err := reloaded.DeleteFile(relayfile.DeleteRequest{WorkspaceID: workspaceID, Path: freshPath, IfMatch: fresh.TargetRevision}); err != nil {
		t.Fatalf("delete fresh file failed: %v", err)
	}
	freshFeed, err := reloaded.GetEvents(workspaceID, "", "", 100)
	if err != nil {
		t.Fatalf("get fresh events failed: %v", err)
	}
	var freshVisible, sawFresh bool
	for _, event := range freshFeed.Events {
		if event.Type == "file.deleted" && event.Path == freshPath {
			sawFresh = true
			freshVisible = server.eventVisibleToClaims(workspaceID, claims, event)
		}
	}
	if !sawFresh {
		t.Fatalf("expected the fresh post-upgrade delete event, got %+v", freshFeed.Events)
	}
	if !freshVisible {
		t.Fatal("a fresh, fully-snapshotted post-upgrade delete event must remain visible")
	}

	// And confirm the leak is actually closed over the real HTTP surface,
	// not just the internal helper.
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	token := mustTestJWT(t, "dev-secret", workspaceID, "AnyAgent", []string{"fs:read"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method:  http.MethodGet,
		path:    "/v1/workspaces/" + workspaceID + "/fs/events?limit=100",
		headers: map[string]string{"Authorization": "Bearer " + token, "X-Correlation-Id": "corr_legacy_http"},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("events returned %d: %s", resp.Code, resp.Body.String())
	}
	var httpFeed relayfile.EventFeed
	if err := json.NewDecoder(resp.Body).Decode(&httpFeed); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	for _, event := range httpFeed.Events {
		if event.Path == protectedPath && event.Type == "file.deleted" {
			t.Fatalf("legacy unsnapshotted delete leaked over HTTP: %+v", event)
		}
	}
}

// waitForStoreCondition polls check until it reports true or timeout
// elapses. Used to await state produced by the async envelope worker (real
// production code — IngestEnvelope only enqueues, it does not process
// synchronously), which the test cannot otherwise be notified of.
func waitForStoreCondition(t *testing.T, timeout time.Duration, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if check() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %s", timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type wsEventExpect struct{ typ, path string }

// TestACLProviderSyncDeleteEventHiddenFromDeniedAgent is the regression
// test for finding P1 of the fresh review on commit b0df4ad4:
// applyProviderDeleteLocked — the provider-webhook delete path, distinct
// from DeleteFile and the draft-reconcile paths already covered by earlier
// ACL-423 tests — still assigned
// `event.ACLPermissions = append([]string(nil), aclPermissions...)`
// instead of routing through snapshotACLPermissions. For an UNRESTRICTED
// file that collapses right back to nil (append of zero elements onto a
// nil slice returns nil), which is indistinguishable from "never
// snapshotted" — so once eventVisibleToClaims started failing closed on
// Type=="file.deleted" && ACLPermissions==nil (the fix for finding (2) of
// the original review), this bug turned into an over-blocking regression:
// an ordinary, unrestricted provider-sync delete became invisible to EVERY
// agent, not just a denied one.
//
// This drives the real HTTP webhook-ingest endpoint end to end — through
// ParseGenericEnvelope and the async envelope worker, not a direct call to
// the unexported applyProviderDeleteLocked — for both an unrestricted file
// (must stay visible to everyone) and a file-level-protected one (must
// stay hidden from the denied agent only), and checks both HTTP history
// and WebSocket catch-up AND live delivery.
func TestACLProviderSyncDeleteEventHiddenFromDeniedAgent(t *testing.T) {
	t.Parallel()
	const workspaceID = "ws_acl_provider_sync_delete"
	const provider = "acltestprovider"
	const denyRule = "deny:agent:Limited"
	const unrestrictedPath = "/acltestprovider/public.md"
	const protectedPath = "/acltestprovider/protected.md"

	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{})
	t.Cleanup(store.Close)
	ingestToken := mustTestJWT(t, "dev-secret", workspaceID, "Ingestor", []string{"fs:read", "fs:write", "sync:read", "sync:trigger"}, time.Now().Add(time.Hour))

	deliverySeq := 0
	ingest := func(t *testing.T, eventType, path string, data map[string]any) {
		t.Helper()
		deliverySeq++
		deliveryID := fmt.Sprintf("dlv_acl_provider_delete_%d", deliverySeq)
		body := map[string]any{
			"provider":    provider,
			"event_type":  eventType,
			"path":        path,
			"delivery_id": deliveryID,
			"timestamp":   time.Now().UTC().Format(time.RFC3339),
		}
		if data != nil {
			body["data"] = data
		}
		resp := doRequest(t, NewServer(store), request{
			method:  http.MethodPost,
			path:    "/v1/workspaces/" + workspaceID + "/webhooks/ingest",
			headers: map[string]string{"Authorization": "Bearer " + ingestToken, "X-Correlation-Id": "corr_" + deliveryID},
			body:    body,
		})
		if resp.Code != http.StatusAccepted {
			t.Fatalf("webhook ingest %s %s returned %d: %s", eventType, path, resp.Code, resp.Body.String())
		}
	}
	waitForFile := func(t *testing.T, path string) {
		t.Helper()
		waitForStoreCondition(t, 5*time.Second, func() bool {
			_, err := store.ReadFile(workspaceID, path)
			return err == nil
		})
	}
	waitForDelete := func(t *testing.T, path string) {
		t.Helper()
		waitForStoreCondition(t, 5*time.Second, func() bool {
			feed, err := store.GetEvents(workspaceID, "", "", 1000)
			if err != nil {
				return false
			}
			for _, event := range feed.Events {
				if event.Type == "file.deleted" && event.Path == path {
					return true
				}
			}
			return false
		})
	}
	protectedSemantics := map[string]any{"semantics": map[string]any{"permissions": []any{"allow:public", denyRule}}}

	// Catch-up target: create then delete both files via the real provider
	// webhook path (applyProviderDeleteLocked), waiting for each async step
	// so the create->delete pairs never coalesce into a single envelope.
	ingest(t, "file.created", unrestrictedPath, map[string]any{"content": "public", "contentType": "text/plain"})
	waitForFile(t, unrestrictedPath)
	ingest(t, "file.created", protectedPath, mergeMaps(map[string]any{"content": "secret", "contentType": "text/plain"}, protectedSemantics))
	waitForFile(t, protectedPath)
	ingest(t, "file.deleted", unrestrictedPath, nil)
	waitForDelete(t, unrestrictedPath)
	ingest(t, "file.deleted", protectedPath, nil)
	waitForDelete(t, protectedPath)

	// Pin the exact regression: the unrestricted delete's snapshot must be
	// non-nil (empty), not nil — nil is what made it fail closed for
	// everyone instead of just the denied agent.
	feed, err := store.GetEvents(workspaceID, "", "", 1000)
	if err != nil {
		t.Fatalf("get events failed: %v", err)
	}
	for _, event := range feed.Events {
		if event.Type != "file.deleted" {
			continue
		}
		switch event.Path {
		case unrestrictedPath:
			if event.ACLPermissions == nil {
				t.Fatalf("regression: applyProviderDeleteLocked left ACLPermissions nil for an unrestricted file (%+v) — this is exactly the P1 bug, and now hides the event from every agent, not just a denied one", event)
			}
		case protectedPath:
			if len(event.ACLPermissions) == 0 {
				t.Fatalf("expected the protected file's provider-sync delete to carry its deny rule, got %+v", event)
			}
		}
	}

	server := httptest.NewServer(NewServer(store))
	t.Cleanup(server.Close)
	limitedToken := mustTestJWT(t, "dev-secret", workspaceID, "Limited", []string{"fs:read"}, time.Now().Add(time.Hour))
	trustedToken := mustTestJWT(t, "dev-secret", workspaceID, "Trusted", []string{"fs:read"}, time.Now().Add(time.Hour))

	// --- HTTP history ---
	for _, tc := range []struct {
		agent                   string
		token                   string
		wantUnrestrictedVisible bool
		wantProtectedVisible    bool
	}{
		{"Limited", limitedToken, true, false},
		{"Trusted", trustedToken, true, true},
	} {
		resp := doRequest(t, NewServer(store), request{
			method:  http.MethodGet,
			path:    "/v1/workspaces/" + workspaceID + "/fs/events?limit=1000",
			headers: map[string]string{"Authorization": "Bearer " + tc.token, "X-Correlation-Id": "corr_http_" + tc.agent},
		})
		if resp.Code != http.StatusOK {
			t.Fatalf("[%s] events returned %d: %s", tc.agent, resp.Code, resp.Body.String())
		}
		var httpFeed relayfile.EventFeed
		if err := json.NewDecoder(resp.Body).Decode(&httpFeed); err != nil {
			t.Fatalf("[%s] decode events: %v", tc.agent, err)
		}
		var sawUnrestrictedDelete, sawProtectedDelete bool
		for _, event := range httpFeed.Events {
			if event.Type != "file.deleted" {
				continue
			}
			if event.Path == unrestrictedPath {
				sawUnrestrictedDelete = true
			}
			if event.Path == protectedPath {
				sawProtectedDelete = true
			}
		}
		if sawUnrestrictedDelete != tc.wantUnrestrictedVisible {
			t.Fatalf("[%s] HTTP history: unrestricted provider delete visibility = %v, want %v", tc.agent, sawUnrestrictedDelete, tc.wantUnrestrictedVisible)
		}
		if sawProtectedDelete != tc.wantProtectedVisible {
			t.Fatalf("[%s] HTTP history: protected provider delete visibility = %v, want %v", tc.agent, sawProtectedDelete, tc.wantProtectedVisible)
		}
	}

	// --- WebSocket catch-up ---
	dial := func(t *testing.T, token string) *websocket.Conn {
		t.Helper()
		wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/workspaces/" + workspaceID + "/fs/ws?token=" + token
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		conn, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("websocket dial failed: %v", err)
		}
		return conn
	}
	readExact := func(t *testing.T, agent string, conn *websocket.Conn, phase string, want []wsEventExpect) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for i, w := range want {
			var msg map[string]any
			if err := wsjson.Read(ctx, conn, &msg); err != nil {
				t.Fatalf("[%s/%s] read event %d: %v", agent, phase, i, err)
			}
			if msg["type"] != w.typ || msg["path"] != w.path {
				t.Fatalf("[%s/%s] event %d = %+v, want type=%s path=%s", agent, phase, i, msg, w.typ, w.path)
			}
		}
		if err := wsjson.Write(ctx, conn, map[string]any{"type": "ping"}); err != nil {
			t.Fatalf("[%s/%s] write ping failed: %v", agent, phase, err)
		}
		var pong map[string]any
		if err := wsjson.Read(ctx, conn, &pong); err != nil || pong["type"] != "pong" {
			t.Fatalf("[%s/%s] expected pong immediately after drain, got %+v (%v)", agent, phase, pong, err)
		}
	}

	limitedConn := dial(t, limitedToken)
	defer limitedConn.Close(websocket.StatusNormalClosure, "")
	readExact(t, "Limited", limitedConn, "catch-up", []wsEventExpect{
		{"file.created", unrestrictedPath},
		{"file.deleted", unrestrictedPath},
	})
	trustedConn := dial(t, trustedToken)
	defer trustedConn.Close(websocket.StatusNormalClosure, "")
	// Setup order was create(unrestricted), create(protected),
	// delete(unrestricted), delete(protected) — all creates before either
	// delete — so Trusted's unfiltered catch-up preserves that order.
	readExact(t, "Trusted", trustedConn, "catch-up", []wsEventExpect{
		{"file.created", unrestrictedPath},
		{"file.created", protectedPath},
		{"file.deleted", unrestrictedPath},
		{"file.deleted", protectedPath},
	})

	// --- WebSocket live delivery: both connections stay open, one more
	// unrestricted and one more protected create+delete pair land while
	// connected, and each socket must independently see exactly its own
	// authorized subset. Ingests run from this single goroutine (no
	// parallel subtests touching the shared store) so there is no
	// cross-connection ordering race between the two already-open sockets.
	const liveUnrestrictedPath = "/acltestprovider/public-live.md"
	const liveProtectedPath = "/acltestprovider/protected-live.md"
	ingest(t, "file.created", liveUnrestrictedPath, map[string]any{"content": "public-live", "contentType": "text/plain"})
	waitForFile(t, liveUnrestrictedPath)
	ingest(t, "file.deleted", liveUnrestrictedPath, nil)
	waitForDelete(t, liveUnrestrictedPath)
	ingest(t, "file.created", liveProtectedPath, mergeMaps(map[string]any{"content": "protected-live", "contentType": "text/plain"}, protectedSemantics))
	waitForFile(t, liveProtectedPath)
	ingest(t, "file.deleted", liveProtectedPath, nil)
	waitForDelete(t, liveProtectedPath)

	readExact(t, "Limited", limitedConn, "live", []wsEventExpect{
		{"file.created", liveUnrestrictedPath},
		{"file.deleted", liveUnrestrictedPath},
	})
	readExact(t, "Trusted", trustedConn, "live", []wsEventExpect{
		{"file.created", liveUnrestrictedPath},
		{"file.deleted", liveUnrestrictedPath},
		{"file.created", liveProtectedPath},
		{"file.deleted", liveProtectedPath},
	})
}

func mergeMaps(base, extra map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func TestACLPathlessReconcileControlDoesNotLeakOrLookLikeDelete(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	server := NewServer(store)
	claims := tokenClaims{Scopes: map[string]struct{}{"fs:read": {}}}

	if server.eventVisibleToClaims("ws_acl_pathless_control", claims, relayfile.Event{
		Type:           "file.deleted",
		ACLPermissions: []string{},
	}) {
		t.Fatal("pathless file.deleted with a present ACL snapshot must remain hidden")
	}
	reconcile := relayfile.Event{Type: "sync.reconcile", Origin: "provider_sync"}
	if !server.eventVisibleToClaims("ws_acl_pathless_control", claims, reconcile) {
		t.Fatal("pathless reconciliation control event should be visible without a file path")
	}
	if !webSocketEventMatchesPaths(reconcile, []string{"/secret/**"}) {
		t.Fatal("pathless reconciliation control event must reach path-filtered mounts")
	}
	payload, err := json.Marshal(fileEventMessage{Type: reconcile.Type, Origin: reconcile.Origin})
	if err != nil {
		t.Fatalf("marshal pathless control event: %v", err)
	}
	if strings.Contains(string(payload), `"path"`) {
		t.Fatalf("pathless reconciliation control event disclosed a path field: %s", payload)
	}
}

// TestACLEmptyPathUnsnapshottedFileDeletedFailsClosed is the regression
// test for finding P2 of the fresh review on commit b0df4ad4:
// eventVisibleToClaims returned true for ANY event with an empty Path via
// its unconditional fast path, evaluated BEFORE the file.deleted
// nil-ACLPermissions fail-closed guard added for finding (2) of the
// original ACL-423 fix. A malformed or corrupted persisted file.deleted
// event carrying an empty Path — which no current in-process producer can
// create; DeleteFile, CommitForkWithValidator, applyProviderDeleteLocked,
// applyProviderUpsertLocked, reconcileAckedDraftLocked and
// removeDraftLocked all normalize a non-"/" path before emitting — would
// therefore slip past the fail-closed guard entirely and be treated as
// unconditionally visible, regardless of whether it ever had an ACL
// snapshot.
//
// This simulates that malformed state the only way it can actually arise
// — hand-edited or corrupted persisted JSON, e.g. from truncation or a
// future producer bug — by round-tripping a real on-disk snapshot and
// injecting one such event (with no aclPermissionsByEvent entry, so it
// reloads with ACLPermissions == nil like any other unsnapshotted delete),
// then checks it is hidden over the internal visibility check, the real
// HTTP events endpoint, and the real WebSocket catch-up feed — while a
// normal sibling delete event AND a legitimate non-file empty-path
// progress event (proving the fast path itself is preserved, not removed)
// both remain visible.
func TestACLEmptyPathUnsnapshottedFileDeletedFailsClosed(t *testing.T) {
	t.Parallel()
	const workspaceID = "ws_acl_empty_path_malformed"
	const visiblePath = "/malformed/visible.md"
	const malformedEventID = "evt_malformed_empty_path"
	const nonFileEventID = "evt_nonfile_empty_path"

	statePath := filepath.Join(t.TempDir(), "state.json")
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		StateBackend:   relayfile.NewJSONFileStateBackend(statePath),
		DisableWorkers: true,
	})
	seeded, err := store.WriteFile(relayfile.WriteRequest{WorkspaceID: workspaceID, Path: visiblePath, IfMatch: "0", Content: "visible"})
	if err != nil {
		t.Fatalf("seed visible file failed: %v", err)
	}
	if _, err := store.DeleteFile(relayfile.DeleteRequest{WorkspaceID: workspaceID, Path: visiblePath, IfMatch: seeded.TargetRevision}); err != nil {
		t.Fatalf("delete visible file failed: %v", err)
	}
	store.Close()

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	var snapshot map[string]any
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("unmarshal state.json: %v", err)
	}
	workspaces, _ := snapshot["workspaces"].(map[string]any)
	wsSnapshot, _ := workspaces[workspaceID].(map[string]any)
	events, _ := wsSnapshot["events"].([]any)
	if len(events) == 0 {
		t.Fatalf("expected seeded events in persisted snapshot, got %+v", wsSnapshot)
	}
	events = append(events,
		// The malformed event under test: file.deleted, empty path, no
		// recorded ACL snapshot.
		map[string]any{
			"eventId":       malformedEventID,
			"type":          "file.deleted",
			"path":          "",
			"revision":      "rev_malformed",
			"origin":        "system",
			"correlationId": "corr_malformed",
			"timestamp":     time.Now().UTC().Format(time.RFC3339Nano),
		},
		// A legitimate non-file, empty-path progress event: the fast path
		// exists for exactly this shape and must keep working.
		map[string]any{
			"eventId":       nonFileEventID,
			"type":          "sync.suppressed",
			"path":          "",
			"revision":      "",
			"origin":        "provider_sync",
			"correlationId": "corr_nonfile",
			"timestamp":     time.Now().UTC().Format(time.RFC3339Nano),
		},
	)
	wsSnapshot["events"] = events
	workspaces[workspaceID] = wsSnapshot
	snapshot["workspaces"] = workspaces
	patched, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal patched state.json: %v", err)
	}
	if err := os.WriteFile(statePath, patched, 0o644); err != nil {
		t.Fatalf("write patched state.json: %v", err)
	}

	reloaded := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		StateBackend:   relayfile.NewJSONFileStateBackend(statePath),
		DisableWorkers: true,
	})
	t.Cleanup(reloaded.Close)
	server := NewServer(reloaded)
	claims := tokenClaims{WorkspaceID: workspaceID, AgentName: "AnyAgent", Scopes: map[string]struct{}{"fs:read": {}}}

	reloadedFeed, err := reloaded.GetEvents(workspaceID, "", "", 100)
	if err != nil {
		t.Fatalf("get reloaded events failed: %v", err)
	}
	var checkedMalformed, checkedNonFile, checkedVisible bool
	for _, event := range reloadedFeed.Events {
		switch {
		case event.EventID == malformedEventID:
			checkedMalformed = true
			if event.ACLPermissions != nil {
				t.Fatalf("expected the malformed event to reload with ACLPermissions == nil, got %v", event.ACLPermissions)
			}
			if event.Path != "" {
				t.Fatalf("expected the malformed event's empty path to survive reload, got %q", event.Path)
			}
			if server.eventVisibleToClaims(workspaceID, claims, event) {
				t.Fatal("malformed empty-path unsnapshotted file.deleted event must fail closed, not fall through the empty-path fast path")
			}
		case event.EventID == nonFileEventID:
			checkedNonFile = true
			if !server.eventVisibleToClaims(workspaceID, claims, event) {
				t.Fatal("a legitimate non-file empty-path event must still take the always-visible fast path — it must not have been collateral damage from the P2 fix")
			}
		case event.Type == "file.deleted" && event.Path == visiblePath:
			checkedVisible = true
			if !server.eventVisibleToClaims(workspaceID, claims, event) {
				t.Fatal("normal sibling delete event (real ACL snapshot, empty permissions) must remain visible")
			}
		}
	}
	if !checkedMalformed || !checkedNonFile || !checkedVisible {
		t.Fatalf("expected to find all three events after reload: malformed=%v nonfile=%v visible=%v (events=%+v)", checkedMalformed, checkedNonFile, checkedVisible, reloadedFeed.Events)
	}

	// --- Real HTTP surface ---
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	token := mustTestJWT(t, "dev-secret", workspaceID, "AnyAgent", []string{"fs:read"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method:  http.MethodGet,
		path:    "/v1/workspaces/" + workspaceID + "/fs/events?limit=100",
		headers: map[string]string{"Authorization": "Bearer " + token, "X-Correlation-Id": "corr_malformed_http"},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("events returned %d: %s", resp.Code, resp.Body.String())
	}
	var httpFeed relayfile.EventFeed
	if err := json.NewDecoder(resp.Body).Decode(&httpFeed); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	var sawMalformed, sawNonFile, sawVisible bool
	for _, event := range httpFeed.Events {
		if event.EventID == malformedEventID {
			sawMalformed = true
		}
		if event.EventID == nonFileEventID {
			sawNonFile = true
		}
		if event.Type == "file.deleted" && event.Path == visiblePath {
			sawVisible = true
		}
	}
	if sawMalformed {
		t.Fatal("malformed empty-path unsnapshotted delete leaked over HTTP")
	}
	if !sawNonFile {
		t.Fatal("legitimate non-file empty-path event incorrectly hidden over HTTP")
	}
	if !sawVisible {
		t.Fatal("normal sibling delete incorrectly hidden over HTTP")
	}

	// --- Real WebSocket catch-up: collect until pong rather than asserting
	// a fixed order/count, since the malformed and non-file events share
	// the same empty Path (and fileEventMessage.Path is `omitempty`) —
	// what matters is the malformed event never arrives and the other two
	// do.
	wsURL := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/v1/workspaces/" + workspaceID + "/fs/ws?token=" + token
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "ping"}); err != nil {
		t.Fatalf("write ping failed: %v", err)
	}
	var sawWSVisibleDelete, sawWSNonFile bool
	for {
		var msg map[string]any
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatalf("websocket read failed: %v", err)
		}
		if msg["type"] == "pong" {
			break
		}
		if msg["type"] == "file.deleted" {
			if msg["path"] == visiblePath {
				sawWSVisibleDelete = true
			} else {
				t.Fatalf("unexpected file.deleted over websocket catch-up: %+v (malformed empty-path event must never be delivered)", msg)
			}
		}
		if msg["type"] == "sync.suppressed" {
			sawWSNonFile = true
		}
	}
	if !sawWSVisibleDelete {
		t.Fatal("normal sibling delete incorrectly hidden over websocket catch-up")
	}
	if !sawWSNonFile {
		t.Fatal("legitimate non-file empty-path event incorrectly hidden over websocket catch-up")
	}
}

func TestFileEventsWebSocketCursorCatchUpDrainsMoreThanOnePage(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: "ws_socket_cursor_pages",
		Path:        "/docs/anchor.md",
		IfMatch:     "0",
		ContentType: "text/markdown",
		Content:     "anchor",
	}); err != nil {
		t.Fatalf("seed anchor failed: %v", err)
	}
	feed, err := store.GetEvents("ws_socket_cursor_pages", "", "", 1)
	if err != nil || len(feed.Events) != 1 {
		t.Fatalf("get anchor event: feed=%+v err=%v", feed, err)
	}
	anchor := feed.Events[0].EventID
	for i := 0; i < 205; i++ {
		if _, err := store.WriteFile(relayfile.WriteRequest{
			WorkspaceID: "ws_socket_cursor_pages",
			Path:        fmt.Sprintf("/docs/%03d.md", i),
			IfMatch:     "0",
			ContentType: "text/markdown",
			Content:     fmt.Sprintf("doc-%03d", i),
		}); err != nil {
			t.Fatalf("seed event %d failed: %v", i, err)
		}
	}

	server := httptest.NewServer(NewServer(store))
	defer server.Close()
	token := mustTestJWT(t, "dev-secret", "ws_socket_cursor_pages", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/workspaces/ws_socket_cursor_pages/fs/ws?token=" + token + "&cursor=" + url.QueryEscape(anchor)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	for i := 0; i < 205; i++ {
		var event map[string]any
		if err := wsjson.Read(ctx, conn, &event); err != nil {
			t.Fatalf("read catch-up event %d failed: %v", i, err)
		}
		wantPath := fmt.Sprintf("/docs/%03d.md", i)
		if event["path"] != wantPath || event["content"] != fmt.Sprintf("doc-%03d", i) {
			t.Fatalf("catch-up event %d = %+v, want path %s with inline content", i, event, wantPath)
		}
	}
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "ping"}); err != nil {
		t.Fatalf("write ping failed: %v", err)
	}
	var pong map[string]any
	if err := wsjson.Read(ctx, conn, &pong); err != nil {
		t.Fatalf("read pong failed: %v", err)
	}
	if pong["type"] != "pong" {
		t.Fatalf("unexpected event remained after paginated catch-up: %+v", pong)
	}
}

func TestFileEventsWebSocketFromNowSkipsBackfillOnSubscribeAndReconnect(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: "ws_socket_now",
		Path:        "/slack/channels/C1/messages/old.json",
		IfMatch:     "0",
		ContentType: "application/json",
		Content:     "{}",
	}); err != nil {
		t.Fatalf("seed write failed: %v", err)
	}

	server := httptest.NewServer(NewServer(store))
	defer server.Close()

	token := mustTestJWT(t, "dev-secret", "ws_socket_now", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/workspaces/ws_socket_now/fs/ws?token=" + token + "&from=now"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "ping"}); err != nil {
		t.Fatalf("write ping failed: %v", err)
	}
	var pong map[string]any
	if err := wsjson.Read(ctx, conn, &pong); err != nil {
		t.Fatalf("read pong failed: %v", err)
	}
	if pong["type"] != "pong" {
		t.Fatalf("from=now must not backfill seeded event before pong, got %+v", pong)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: "ws_socket_now",
		Path:        "/slack/channels/C1/messages/disconnected.json",
		IfMatch:     "0",
		ContentType: "application/json",
		Content:     "{}",
	}); err != nil {
		t.Fatalf("disconnected write failed: %v", err)
	}

	conn, _, err = websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("reconnect websocket dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "ping"}); err != nil {
		t.Fatalf("write reconnect ping failed: %v", err)
	}
	pong = map[string]any{}
	if err := wsjson.Read(ctx, conn, &pong); err != nil {
		t.Fatalf("read reconnect pong failed: %v", err)
	}
	if pong["type"] != "pong" {
		t.Fatalf("from=now reconnect must not backfill disconnected event before pong, got %+v", pong)
	}

	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: "ws_socket_now",
		Path:        "/slack/channels/C1/messages/live.json",
		IfMatch:     "0",
		ContentType: "application/json",
		Content:     "{}",
	}); err != nil {
		t.Fatalf("live write failed: %v", err)
	}
	var live map[string]any
	if err := wsjson.Read(ctx, conn, &live); err != nil {
		t.Fatalf("read live event failed: %v", err)
	}
	if live["path"] != "/slack/channels/C1/messages/live.json" {
		t.Fatalf("unexpected live path after from=now reconnect: %+v", live)
	}
}

func TestFileEventsWebSocketCursorCatchUpIsExclusive(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	for _, path := range []string{"/docs/one.md", "/docs/two.md", "/docs/three.md"} {
		if _, err := store.WriteFile(relayfile.WriteRequest{
			WorkspaceID: "ws_socket_cursor",
			Path:        path,
			IfMatch:     "0",
			ContentType: "text/markdown",
			Content:     "# doc",
		}); err != nil {
			t.Fatalf("seed write %s failed: %v", path, err)
		}
	}
	feed, err := store.GetEvents("ws_socket_cursor", "", "", 100)
	if err != nil {
		t.Fatalf("get events failed: %v", err)
	}
	if len(feed.Events) != 3 {
		t.Fatalf("expected 3 seeded events, got %d", len(feed.Events))
	}

	server := httptest.NewServer(NewServer(store))
	defer server.Close()

	token := mustTestJWT(t, "dev-secret", "ws_socket_cursor", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/workspaces/ws_socket_cursor/fs/ws?token=" + token + "&cursor=" + url.QueryEscape(feed.Events[0].EventID)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	var event map[string]any
	if err := wsjson.Read(ctx, conn, &event); err != nil {
		t.Fatalf("read first cursor catch-up event failed: %v", err)
	}
	if event["eventId"] != feed.Events[1].EventID || event["path"] != "/docs/two.md" {
		t.Fatalf("expected exclusive cursor catch-up to start at second event, got %+v", event)
	}
	if err := wsjson.Read(ctx, conn, &event); err != nil {
		t.Fatalf("read second cursor catch-up event failed: %v", err)
	}
	if event["eventId"] != feed.Events[2].EventID || event["path"] != "/docs/three.md" {
		t.Fatalf("expected second catch-up event after cursor, got %+v", event)
	}
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "ping"}); err != nil {
		t.Fatalf("write ping failed: %v", err)
	}
	var pong map[string]any
	if err := wsjson.Read(ctx, conn, &pong); err != nil {
		t.Fatalf("read pong failed: %v", err)
	}
	if pong["type"] != "pong" {
		t.Fatalf("expected no additional catch-up events before pong, got %+v", pong)
	}
}

func TestFileEventsWebSocketPathFilterConstrainsServerFanout(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	server := httptest.NewServer(NewServer(store))
	defer server.Close()

	token := mustTestJWT(t, "dev-secret", "ws_socket_path", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/workspaces/ws_socket_path/fs/ws?token=" + token + "&from=now&path=" + url.QueryEscape("/slack/channels/C1/**")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: "ws_socket_path",
		Path:        "/slack/channels/C2/messages/ignored.json",
		IfMatch:     "0",
		ContentType: "application/json",
		Content:     "{}",
	}); err != nil {
		t.Fatalf("non-matching write failed: %v", err)
	}
	type readResult struct {
		event map[string]any
		err   error
	}
	readCh := make(chan readResult, 1)
	go func() {
		var event map[string]any
		err := wsjson.Read(ctx, conn, &event)
		readCh <- readResult{event: event, err: err}
	}()
	select {
	case result := <-readCh:
		if result.err != nil {
			t.Fatalf("read after non-matching write failed: %v", result.err)
		}
		t.Fatalf("path filter must suppress non-matching event, got %+v", result.event)
	case <-time.After(150 * time.Millisecond):
	}

	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: "ws_socket_path",
		Path:        "/slack/channels/C1/messages/live.json",
		IfMatch:     "0",
		ContentType: "application/json",
		Content:     "{}",
	}); err != nil {
		t.Fatalf("matching write failed: %v", err)
	}
	var event map[string]any
	select {
	case result := <-readCh:
		if result.err != nil {
			t.Fatalf("read matching event failed: %v", result.err)
		}
		event = result.event
	case <-ctx.Done():
		t.Fatalf("timed out waiting for matching event: %v", ctx.Err())
	}
	if event["path"] != "/slack/channels/C1/messages/live.json" {
		t.Fatalf("expected matching path event, got %+v", event)
	}
}

func TestFileEventsWebSocketEnforcesPathScopedMountGrant(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	server := httptest.NewServer(NewServer(store))
	defer server.Close()

	token := mustTestJWT(t, "dev-secret", "ws_socket_scope", "MountSync", []string{
		"fs:read",
		"workspace:mount-sponsor:read:/allowed/**",
	}, time.Now().Add(time.Hour))

	tests := []struct {
		name     string
		query    string
		wantCode int
	}{
		{
			name:     "allows subscribed path inside grant",
			query:    "&from=now&path=" + url.QueryEscape("/allowed/**"),
			wantCode: http.StatusSwitchingProtocols,
		},
		{
			name:     "denies subscribed path outside grant",
			query:    "&from=now&path=" + url.QueryEscape("/secret/**"),
			wantCode: http.StatusForbidden,
		},
		{
			name:     "denies whole workspace subscription",
			query:    "&from=now",
			wantCode: http.StatusForbidden,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/workspaces/ws_socket_scope/fs/ws?token=" + token + tt.query
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			conn, resp, err := websocket.Dial(ctx, wsURL, nil)
			if tt.wantCode == http.StatusSwitchingProtocols {
				if err != nil {
					t.Fatalf("websocket dial failed: %v", err)
				}
				defer conn.Close(websocket.StatusNormalClosure, "")
				return
			}
			if err == nil {
				defer conn.Close(websocket.StatusNormalClosure, "")
				t.Fatalf("expected websocket dial to fail with %d", tt.wantCode)
			}
			if resp == nil {
				t.Fatalf("expected websocket dial response with status %d, got nil response: %v", tt.wantCode, err)
			}
			if resp.StatusCode != tt.wantCode {
				t.Fatalf("expected websocket status %d, got %d", tt.wantCode, resp.StatusCode)
			}
		})
	}
}

func TestFileEventsWebSocketWritebackMaterializationCarriesAgentWriteOrigin(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		ProviderWriteAction: func(action relayfile.WritebackAction) (map[string]any, error) {
			return nil, nil
		},
	})
	t.Cleanup(store.Close)

	server := httptest.NewServer(NewServer(store))
	defer server.Close()

	token := mustTestJWT(t, "dev-secret", "ws_socket_writeback_origin", "Worker1", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/workspaces/ws_socket_writeback_origin/fs/ws?token=" + token + "&from=now&path=" + url.QueryEscape("/external/**")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	// Flake fix (#245): websocket.Dial returns once the HTTP upgrade
	// completes, but the server registers its store subscription slightly
	// later — a write landing in that window is lost for a from=now
	// subscriber (no catch-up), which made this test time out on loaded CI
	// runners. The ping→pong round-trip is a deterministic barrier: the pong
	// is only written by the handler's main loop, which starts after the
	// subscription is live (the sibling from=now tests use the same
	// pattern).
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "ping"}); err != nil {
		t.Fatalf("write ping failed: %v", err)
	}
	var pong map[string]any
	if err := wsjson.Read(ctx, conn, &pong); err != nil {
		t.Fatalf("read pong failed: %v", err)
	}
	if pong["type"] != "pong" {
		t.Fatalf("from=now must not backfill before pong, got %+v", pong)
	}

	writeResp := doRequest(t, NewServer(store), request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_socket_writeback_origin/fs/file?path=/external/Writeback.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ws_writeback_origin",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# writeback",
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}

	// Order-tolerant scan (#245): await the materialization event rather
	// than asserting the first frame. The origin assertion below stays
	// strict — the tolerance is about WHICH frame carries the event, never
	// about what origin it carries.
	var event map[string]any
	for {
		var frame map[string]any
		if err := wsjson.Read(ctx, conn, &frame); err != nil {
			t.Fatalf("read writeback materialization event failed: %v", err)
		}
		if frame["type"] == "file.created" && frame["path"] == "/external/Writeback.md" {
			event = frame
			break
		}
	}
	if event["origin"] != "agent_write" {
		t.Fatalf("expected writeback materialization origin=agent_write, got %+v", event)
	}
}

func TestLifecycleAndConflicts(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	token := mustTestJWT(t, "dev-secret", "ws_1", "Worker1", []string{"fs:read", "fs:write", "ops:read", "sync:read"}, time.Now().Add(time.Hour))

	writeResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_1/fs/file?path=/notion/Engineering/Auth.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# v1",
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on create write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}

	var queued relayfile.WriteResult
	if err := json.NewDecoder(writeResp.Body).Decode(&queued); err != nil {
		t.Fatalf("decode write response: %v", err)
	}

	readResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_1/fs/file?path=/notion/Engineering/Auth.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_2",
		},
	})
	if readResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on read, got %d (%s)", readResp.Code, readResp.Body.String())
	}
	var file relayfile.File
	if err := json.NewDecoder(readResp.Body).Decode(&file); err != nil {
		t.Fatalf("decode read response: %v", err)
	}

	staleResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_1/fs/file?path=/notion/Engineering/Auth.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_3",
			"If-Match":         "rev_stale",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# stale",
		},
	})
	if staleResp.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale write, got %d (%s)", staleResp.Code, staleResp.Body.String())
	}
	var stalePayload map[string]any
	if err := json.NewDecoder(staleResp.Body).Decode(&stalePayload); err != nil {
		t.Fatalf("decode stale payload: %v", err)
	}
	if stalePayload["expectedRevision"] == nil || stalePayload["currentRevision"] == nil {
		t.Fatalf("expected revision metadata in conflict payload, got %v", stalePayload)
	}
	if stalePayload["currentContentPreview"] == nil {
		t.Fatalf("expected currentContentPreview in conflict payload, got %v", stalePayload)
	}

	delResp := doRequest(t, server, request{
		method: http.MethodDelete,
		path:   "/v1/workspaces/ws_1/fs/file?path=/notion/Engineering/Auth.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_4",
			"If-Match":         file.Revision,
		},
	})
	if delResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on delete, got %d (%s)", delResp.Code, delResp.Body.String())
	}

	opResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_1/ops/" + queued.OpID,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_5",
		},
	})
	if opResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on op status, got %d (%s)", opResp.Code, opResp.Body.String())
	}
	var opPayload map[string]any
	if err := json.NewDecoder(opResp.Body).Decode(&opPayload); err != nil {
		t.Fatalf("decode op response: %v", err)
	}
	if opPayload["action"] != "file_upsert" {
		t.Fatalf("expected op action file_upsert, got %v", opPayload["action"])
	}
	if opPayload["provider"] != "notion" {
		t.Fatalf("expected op provider notion, got %v", opPayload["provider"])
	}
	if opPayload["path"] != "/notion/Engineering/Auth.md" {
		t.Fatalf("expected op path to be set, got %v", opPayload["path"])
	}
	if opPayload["revision"] == nil || opPayload["revision"] == "" {
		t.Fatalf("expected op revision to be set, got %v", opPayload["revision"])
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		opsListResp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_1/ops?status=succeeded&limit=10",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_6",
			},
		})
		if opsListResp.Code != http.StatusOK {
			t.Fatalf("expected 200 on ops list, got %d (%s)", opsListResp.Code, opsListResp.Body.String())
		}
		var opsFeed map[string]any
		if err := json.NewDecoder(opsListResp.Body).Decode(&opsFeed); err != nil {
			t.Fatalf("decode ops list response: %v", err)
		}
		items, _ := opsFeed["items"].([]any)
		if len(items) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if time.Now().After(deadline) {
		t.Fatalf("expected ops list to include at least one succeeded operation")
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		opsDeleteListResp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_1/ops?status=succeeded&action=file_delete&limit=10",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_7",
			},
		})
		if opsDeleteListResp.Code != http.StatusOK {
			t.Fatalf("expected 200 on action-filtered ops list, got %d (%s)", opsDeleteListResp.Code, opsDeleteListResp.Body.String())
		}
		var deleteFeed relayfile.OperationFeed
		if err := json.NewDecoder(opsDeleteListResp.Body).Decode(&deleteFeed); err != nil {
			t.Fatalf("decode action-filtered ops list response: %v", err)
		}
		if len(deleteFeed.Items) == 0 {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		for _, item := range deleteFeed.Items {
			if item.Action != "file_delete" {
				t.Fatalf("expected only file_delete actions, got %s", item.Action)
			}
		}
		return
	}
	t.Fatalf("expected at least one file_delete operation in filtered list")
}

func TestMergeFileHTTPContract(t *testing.T) {
	t.Parallel()

	const (
		strategy = relayfile.MergeStrategyGoTopLevelFunctions
		filePath = "/src/merge.go"
		base     = "package sample\n\nfunc Alpha() int { return 1 }\n\nfunc Beta() int { return 1 }\n"
	)

	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "auto-merges disjoint functions and returns revisions",
			run: func(t *testing.T) {
				const workspaceID = "ws_merge_success"
				server := newMergeTestServer(t)
				token := forkTestToken(t, workspaceID)
				seed := writeFileForTest(t, server, token, workspaceID, filePath, "0", base, "corr_merge_success_seed")
				liveContent := "package sample\n\nfunc Alpha() int { return 1 }\n\nfunc Beta() int { return 3 }\n"
				live := writeFileForTest(t, server, token, workspaceID, filePath, seed.TargetRevision, liveContent, "corr_merge_success_live")

				resp := postMergeFileForTest(t, server, token, relayfile.MergeRequest{
					WorkspaceID:     workspaceID,
					Path:            filePath,
					Strategy:        strategy,
					Content:         "package sample\n\nfunc Alpha() int { return 2 }\n\nfunc Beta() int { return 1 }\n",
					BaseRevision:    seed.TargetRevision,
					BaseContent:     base,
					ContentType:     "text/x-go",
					CorrelationID:   "corr_merge_success",
					ContentIdentity: &relayfile.ContentIdentity{Kind: "merge-test", Key: "success"},
				})
				if resp.Code != http.StatusOK {
					t.Fatalf("expected 200 merging file, got %d (%s)", resp.Code, resp.Body.String())
				}
				var result relayfile.MergeResponse
				if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
					t.Fatalf("decode merge response: %v", err)
				}
				if result.TargetRevision == "" || result.TargetRevision == live.TargetRevision ||
					result.Strategy != strategy ||
					result.BaseRevision != seed.TargetRevision ||
					result.MergedAgainstRevision != live.TargetRevision {
					t.Fatalf("unexpected merge response: %+v", result)
				}

				merged := readFileForTest(t, server, token, workspaceID, filePath, "corr_merge_success_read")
				if !strings.Contains(merged.Content, "func Alpha() int { return 2 }") ||
					!strings.Contains(merged.Content, "func Beta() int { return 3 }") {
					t.Fatalf("expected both disjoint edits in merged content, got:\n%s", merged.Content)
				}
				if merged.Revision != result.TargetRevision || merged.ContentType != "text/x-go" {
					t.Fatalf("unexpected merged file metadata: %+v", merged)
				}
			},
		},
		{
			name: "reports per-unit details for a genuine conflict",
			run: func(t *testing.T) {
				const workspaceID = "ws_merge_conflict"
				server := newMergeTestServer(t)
				token := forkTestToken(t, workspaceID)
				seed := writeFileForTest(t, server, token, workspaceID, filePath, "0", base, "corr_merge_conflict_seed")
				liveContent := "package sample\n\nfunc Alpha() int { return 3 }\n\nfunc Beta() int { return 1 }\n"
				live := writeFileForTest(t, server, token, workspaceID, filePath, seed.TargetRevision, liveContent, "corr_merge_conflict_live")

				resp := postMergeFileForTest(t, server, token, relayfile.MergeRequest{
					WorkspaceID:   workspaceID,
					Path:          filePath,
					Strategy:      strategy,
					Content:       "package sample\n\nfunc Alpha() int { return 2 }\n\nfunc Beta() int { return 1 }\n",
					BaseRevision:  seed.TargetRevision,
					BaseContent:   base,
					CorrelationID: "corr_merge_conflict",
				})
				if resp.Code != http.StatusConflict {
					t.Fatalf("expected 409 merging conflicting file, got %d (%s)", resp.Code, resp.Body.String())
				}
				var payload struct {
					Code            string                          `json:"code"`
					CorrelationID   string                          `json:"correlationId"`
					CurrentRevision string                          `json:"currentRevision"`
					Conflicts       []relayfile.MergeConflictDetail `json:"conflicts"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
					t.Fatalf("decode merge conflict response: %v", err)
				}
				if payload.Code != "merge_conflict" || payload.CorrelationID != "corr_merge_conflict" || payload.CurrentRevision != live.TargetRevision {
					t.Fatalf("unexpected merge conflict envelope: %+v", payload)
				}
				if len(payload.Conflicts) != 1 {
					t.Fatalf("expected one unit conflict, got %+v", payload.Conflicts)
				}
				conflict := payload.Conflicts[0]
				if conflict.Unit != "Alpha" || conflict.Reason != "concurrently changed" ||
					conflict.Base != "func Alpha() int { return 1 }" ||
					conflict.Mine != "func Alpha() int { return 2 }" ||
					conflict.Theirs != "func Alpha() int { return 3 }" {
					t.Fatalf("unexpected per-unit conflict details: %+v", conflict)
				}
				unchanged := readFileForTest(t, server, token, workspaceID, filePath, "corr_merge_conflict_read")
				if unchanged.Content != liveContent || unchanged.Revision != live.TargetRevision {
					t.Fatalf("conflicting merge must not mutate live file: %+v", unchanged)
				}
			},
		},
		{
			name: "reports an unverifiable base",
			run: func(t *testing.T) {
				const workspaceID = "ws_merge_base_unavailable"
				server := newMergeTestServer(t)
				token := forkTestToken(t, workspaceID)
				seed := writeFileForTest(t, server, token, workspaceID, filePath, "0", base, "corr_merge_base_seed")

				resp := postMergeFileForTest(t, server, token, relayfile.MergeRequest{
					WorkspaceID:   workspaceID,
					Path:          filePath,
					Strategy:      strategy,
					Content:       "package sample\n\nfunc Alpha() int { return 2 }\n\nfunc Beta() int { return 1 }\n",
					BaseRevision:  "rev_unknown",
					BaseContent:   base,
					CorrelationID: "corr_merge_base_unavailable",
				})
				if resp.Code != http.StatusConflict {
					t.Fatalf("expected 409 for unavailable merge base, got %d (%s)", resp.Code, resp.Body.String())
				}
				var payload map[string]any
				if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
					t.Fatalf("decode merge base error: %v", err)
				}
				if payload["code"] != "merge_base_unavailable" || payload["correlationId"] != "corr_merge_base_unavailable" {
					t.Fatalf("unexpected merge base error: %+v", payload)
				}
				unchanged := readFileForTest(t, server, token, workspaceID, filePath, "corr_merge_base_read")
				if unchanged.Content != base || unchanged.Revision != seed.TargetRevision {
					t.Fatalf("unverifiable merge base must not mutate live file: %+v", unchanged)
				}
			},
		},
		{
			name: "reports an ineligible merge with its reason",
			run: func(t *testing.T) {
				const workspaceID = "ws_merge_ineligible"
				server := newMergeTestServer(t)
				token := forkTestToken(t, workspaceID)
				seed := writeFileForTest(t, server, token, workspaceID, filePath, "0", base, "corr_merge_ineligible_seed")

				resp := postMergeFileForTest(t, server, token, relayfile.MergeRequest{
					WorkspaceID:   workspaceID,
					Path:          filePath,
					Strategy:      "unsupported",
					Content:       base,
					BaseRevision:  seed.TargetRevision,
					BaseContent:   base,
					CorrelationID: "corr_merge_ineligible",
				})
				if resp.Code != http.StatusUnprocessableEntity {
					t.Fatalf("expected 422 for ineligible merge, got %d (%s)", resp.Code, resp.Body.String())
				}
				var payload map[string]any
				if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
					t.Fatalf("decode merge ineligible error: %v", err)
				}
				if payload["code"] != "merge_ineligible" ||
					payload["correlationId"] != "corr_merge_ineligible" ||
					!strings.Contains(fmt.Sprint(payload["reason"]), "unsupported strategy") {
					t.Fatalf("unexpected merge ineligible error: %+v", payload)
				}
			},
		},
		{
			name: "maps invalid store input to bad request",
			run: func(t *testing.T) {
				const workspaceID = "ws_merge_invalid"
				server := newMergeTestServer(t)
				token := forkTestToken(t, workspaceID)
				writeFileForTest(t, server, token, workspaceID, filePath, "0", base, "corr_merge_invalid_seed")

				resp := postMergeFileForTest(t, server, token, relayfile.MergeRequest{
					WorkspaceID:   workspaceID,
					Path:          filePath,
					Strategy:      strategy,
					Content:       base,
					BaseContent:   base,
					CorrelationID: "corr_merge_invalid",
				})
				if resp.Code != http.StatusBadRequest {
					t.Fatalf("expected 400 for invalid merge input, got %d (%s)", resp.Code, resp.Body.String())
				}
				var payload map[string]any
				if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
					t.Fatalf("decode invalid merge error: %v", err)
				}
				if payload["code"] != "bad_request" || payload["correlationId"] != "corr_merge_invalid" {
					t.Fatalf("unexpected invalid merge error: %+v", payload)
				}
			},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(t)
		})
	}
}

func TestMergeFileEnforcesPathScopedWriteAuthorization(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		scopes     []string
		wantStatus int
	}{
		{name: "requires fs write", scopes: []string{"fs:read"}, wantStatus: http.StatusForbidden},
		{name: "rejects a grant outside the target path", scopes: []string{"relayfile:fs:write:/allowed/*"}, wantStatus: http.StatusForbidden},
		{name: "accepts a grant covering the target path", scopes: []string{"relayfile:fs:write:/src/*"}, wantStatus: http.StatusOK},
	}

	for i, tt := range tests {
		i, tt := i, tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			workspaceID := fmt.Sprintf("ws_merge_auth_%d", i)
			server := newMergeTestServer(t)
			ownerToken := forkTestToken(t, workspaceID)
			const base = "package sample\n\nfunc Alpha() int { return 1 }\n"
			seed := writeFileForTest(t, server, ownerToken, workspaceID, "/src/merge.go", "0", base, "corr_merge_auth_seed")
			limitedToken := mustTestJWT(t, "dev-secret", workspaceID, "Limited", tt.scopes, time.Now().Add(time.Hour))

			resp := postMergeFileForTest(t, server, limitedToken, relayfile.MergeRequest{
				WorkspaceID:   workspaceID,
				Path:          "/src/merge.go",
				Strategy:      relayfile.MergeStrategyGoTopLevelFunctions,
				Content:       "package sample\n\nfunc Alpha() int { return 2 }\n",
				BaseRevision:  seed.TargetRevision,
				BaseContent:   base,
				CorrelationID: fmt.Sprintf("corr_merge_auth_%d", i),
			})
			if resp.Code != tt.wantStatus {
				t.Fatalf("expected %d for path-scoped merge, got %d (%s)", tt.wantStatus, resp.Code, resp.Body.String())
			}
			if tt.wantStatus == http.StatusOK {
				var payload relayfile.MergeResponse
				if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
					t.Fatalf("decode authorized merge response: %v", err)
				}
				if payload.TargetRevision == "" {
					t.Fatalf("expected authorized merge to return a target revision: %+v", payload)
				}
				return
			}
			var payload map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
				t.Fatalf("decode authorization error: %v", err)
			}
			if payload["code"] != "forbidden" {
				t.Fatalf("expected forbidden error code, got %+v", payload)
			}
		})
	}
}

func TestForkWriteReadOverlay(t *testing.T) {
	server := newForkTestServer(t)
	token := forkTestToken(t, "ws_fork_overlay")
	fork := createForkForTest(t, server, token, "ws_fork_overlay", "proposal-overlay", nil)

	write := writeForkFileForTest(t, server, token, "ws_fork_overlay", fork.ForkID, "/notion/Fork.md", "0", "# forked", "corr_fork_overlay_write")
	if !strings.HasPrefix(write.TargetRevision, "fork:"+fork.ForkID+":") {
		t.Fatalf("expected fork overlay revision, got %q", write.TargetRevision)
	}

	file := readForkFileForTest(t, server, token, "ws_fork_overlay", fork.ForkID, "/notion/Fork.md", "corr_fork_overlay_read")
	if file.Content != "# forked" {
		t.Fatalf("expected fork overlay content, got %q", file.Content)
	}
}

func TestForkReadFallsThroughToParent(t *testing.T) {
	server := newForkTestServer(t)
	token := forkTestToken(t, "ws_fork_parent")
	seed := writeFileForTest(t, server, token, "ws_fork_parent", "/notion/Parent.md", "0", "# parent", "corr_fork_parent_seed")
	fork := createForkForTest(t, server, token, "ws_fork_parent", "proposal-parent", nil)

	file := readForkFileForTest(t, server, token, "ws_fork_parent", fork.ForkID, "/notion/Parent.md", "corr_fork_parent_read")
	if file.Content != "# parent" || file.Revision != seed.TargetRevision {
		t.Fatalf("expected parent content/revision through fork, got content=%q revision=%q", file.Content, file.Revision)
	}
}

func TestForkDeleteTombstoneMasksParent(t *testing.T) {
	server := newForkTestServer(t)
	token := forkTestToken(t, "ws_fork_delete")
	seed := writeFileForTest(t, server, token, "ws_fork_delete", "/notion/Delete.md", "0", "# parent", "corr_fork_delete_seed")
	fork := createForkForTest(t, server, token, "ws_fork_delete", "proposal-delete", nil)

	deleteResp := doRequest(t, server, request{
		method: http.MethodDelete,
		path:   "/v1/workspaces/ws_fork_delete/fs/file?path=/notion/Delete.md&forkId=" + fork.ForkID,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_fork_delete",
			"If-Match":         seed.TargetRevision,
		},
	})
	if deleteResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 deleting in fork, got %d (%s)", deleteResp.Code, deleteResp.Body.String())
	}

	masked := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_fork_delete/fs/file?path=/notion/Delete.md&forkId=" + fork.ForkID,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_fork_delete_read",
		},
	})
	if masked.Code != http.StatusNotFound {
		t.Fatalf("expected 404 reading fork tombstone, got %d (%s)", masked.Code, masked.Body.String())
	}

	parent := readFileForTest(t, server, token, "ws_fork_delete", "/notion/Delete.md", "corr_fork_delete_parent")
	if parent.Content != "# parent" {
		t.Fatalf("expected parent content to remain, got %q", parent.Content)
	}
}

func TestForkCommitPromotesOverlayToParent(t *testing.T) {
	server := newForkTestServer(t)
	token := forkTestToken(t, "ws_fork_commit")
	fork := createForkForTest(t, server, token, "ws_fork_commit", "proposal-commit", nil)
	writeForkFileForTest(t, server, token, "ws_fork_commit", fork.ForkID, "/notion/Commit.md", "0", "# committed", "corr_fork_commit_write")

	commit := commitForkForTest(t, server, token, "ws_fork_commit", fork.ForkID, "corr_fork_commit")
	if commit.WrittenCount != 1 || commit.DeletedCount != 0 || commit.Revision == "" {
		t.Fatalf("unexpected commit response: %+v", commit)
	}
	parent := readFileForTest(t, server, token, "ws_fork_commit", "/notion/Commit.md", "corr_fork_commit_parent")
	if parent.Content != "# committed" || parent.Revision != commit.Revision {
		t.Fatalf("expected committed parent content/revision, got content=%q revision=%q commit=%q", parent.Content, parent.Revision, commit.Revision)
	}
}

func TestForkCommitAllowsDisjointParentWrite(t *testing.T) {
	server := newForkTestServer(t)
	token := forkTestToken(t, "ws_fork_conflict")
	fork := createForkForTest(t, server, token, "ws_fork_conflict", "proposal-conflict", nil)
	writeForkFileForTest(t, server, token, "ws_fork_conflict", fork.ForkID, "/notion/Fork.md", "0", "# fork", "corr_fork_conflict_overlay")
	writeFileForTest(t, server, token, "ws_fork_conflict", "/notion/ParentMove.md", "0", "# parent move", "corr_fork_conflict_parent")
	commit := commitForkForTest(t, server, token, "ws_fork_conflict", fork.ForkID, "corr_fork_conflict_commit")
	if commit.WrittenCount != 1 {
		t.Fatalf("expected disjoint fork commit to write one file, got %+v", commit)
	}
	parent := readFileForTest(t, server, token, "ws_fork_conflict", "/notion/Fork.md", "corr_fork_conflict_read")
	if parent.Content != "# fork" {
		t.Fatalf("expected fork content to commit after disjoint parent write, got %q", parent.Content)
	}
}

func TestForkRebaseClean(t *testing.T) {
	server := newForkTestServer(t)
	const workspaceID = "ws_fork_rebase_clean"
	token := forkTestToken(t, workspaceID)
	seed := writeFileForTest(t, server, token, workspaceID, "/notion/Fork.md", "0", "# base", "corr_fork_rebase_clean_seed")
	fork := createForkForTest(t, server, token, workspaceID, "proposal-rebase-clean", nil)
	writeForkFileForTest(t, server, token, workspaceID, fork.ForkID, "/notion/Fork.md", seed.TargetRevision, "# fork", "corr_fork_rebase_clean_overlay")
	writeFileForTest(t, server, token, workspaceID, "/notion/Unrelated.md", "0", "# unrelated", "corr_fork_rebase_clean_parent")

	rebase := rebaseForkForTest(t, server, token, workspaceID, fork.ForkID, "corr_fork_rebase_clean")
	if rebase.ParentRevision == "" || rebase.CleanCount != 1 || len(rebase.Conflicts) != 0 {
		t.Fatalf("unexpected clean rebase response: %+v", rebase)
	}
}

func TestForkRebaseReportsGenuineConflict(t *testing.T) {
	server := newForkTestServer(t)
	const (
		workspaceID = "ws_fork_rebase_conflict"
		path        = "/notion/Fork.md"
	)
	token := forkTestToken(t, workspaceID)
	seed := writeFileForTest(t, server, token, workspaceID, path, "0", "# base", "corr_fork_rebase_conflict_seed")
	fork := createForkForTest(t, server, token, workspaceID, "proposal-rebase-conflict", nil)
	writeForkFileForTest(t, server, token, workspaceID, fork.ForkID, path, seed.TargetRevision, "# fork edit", "corr_fork_rebase_conflict_overlay")
	live := writeFileForTest(t, server, token, workspaceID, path, seed.TargetRevision, "# live edit", "corr_fork_rebase_conflict_parent")

	rebase := rebaseForkForTest(t, server, token, workspaceID, fork.ForkID, "corr_fork_rebase_conflict")
	if rebase.CleanCount != 0 || len(rebase.Conflicts) != 1 {
		t.Fatalf("expected exactly one rebase conflict, got %+v", rebase)
	}
	conflict := rebase.Conflicts[0]
	if conflict.Path != path ||
		conflict.ForkType != "write" ||
		!conflict.LiveExists ||
		conflict.LiveRevision != live.TargetRevision ||
		conflict.LiveContentPreview != "# live edit" {
		t.Fatalf("unexpected rebase conflict: %+v", conflict)
	}
}

func TestForkRebaseResolveThenCommit(t *testing.T) {
	server := newForkTestServer(t)
	const (
		workspaceID = "ws_fork_rebase_resolve"
		path        = "/notion/Fork.md"
	)
	token := forkTestToken(t, workspaceID)
	seed := writeFileForTest(t, server, token, workspaceID, path, "0", "# base", "corr_fork_rebase_resolve_seed")
	fork := createForkForTest(t, server, token, workspaceID, "proposal-rebase-resolve", nil)
	writeForkFileForTest(t, server, token, workspaceID, fork.ForkID, path, seed.TargetRevision, "# fork edit", "corr_fork_rebase_resolve_overlay")
	writeFileForTest(t, server, token, workspaceID, path, seed.TargetRevision, "# live edit", "corr_fork_rebase_resolve_parent")

	rebase := rebaseForkForTest(t, server, token, workspaceID, fork.ForkID, "corr_fork_rebase_resolve")
	if len(rebase.Conflicts) != 1 {
		t.Fatalf("expected one rebase conflict, got %+v", rebase)
	}
	writeForkFileForTest(
		t,
		server,
		token,
		workspaceID,
		fork.ForkID,
		path,
		rebase.Conflicts[0].LiveRevision,
		"# reconciled edit",
		"corr_fork_rebase_resolve_rewrite",
	)
	commit := commitForkForTest(t, server, token, workspaceID, fork.ForkID, "corr_fork_rebase_resolve_commit")
	if commit.WrittenCount != 1 || commit.DeletedCount != 0 {
		t.Fatalf("unexpected resolved commit response: %+v", commit)
	}
	parent := readFileForTest(t, server, token, workspaceID, path, "corr_fork_rebase_resolve_read")
	if parent.Content != "# reconciled edit" {
		t.Fatalf("expected reconciled content after commit, got %q", parent.Content)
	}
}

func TestForkCommitReturnsParentMovedConflict(t *testing.T) {
	server := newForkTestServer(t)
	token := forkTestToken(t, "ws_fork_conflict")
	seed := writeFileForTest(t, server, token, "ws_fork_conflict", "/notion/Fork.md", "0", "# base", "corr_fork_conflict_seed")
	first := createForkForTest(t, server, token, "ws_fork_conflict", "proposal-conflict-first", nil)
	second := createForkForTest(t, server, token, "ws_fork_conflict", "proposal-conflict-second", nil)
	writeForkFileForTest(t, server, token, "ws_fork_conflict", first.ForkID, "/notion/Fork.md", seed.TargetRevision, "# first", "corr_fork_conflict_first")
	writeForkFileForTest(t, server, token, "ws_fork_conflict", second.ForkID, "/notion/Fork.md", seed.TargetRevision, "# second", "corr_fork_conflict_second")
	commitForkForTest(t, server, token, "ws_fork_conflict", first.ForkID, "corr_fork_conflict_first_commit")

	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_fork_conflict/forks/" + second.ForkID + "/commit",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_fork_conflict_commit",
		},
	})
	if resp.Code != http.StatusConflict {
		t.Fatalf("expected 409 parent_moved, got %d (%s)", resp.Code, resp.Body.String())
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode conflict payload: %v", err)
	}
	if payload["code"] != "parent_moved" || payload["message"] != "parent moved" || payload["currentRevision"] == "" {
		t.Fatalf("unexpected parent_moved payload: %+v", payload)
	}
	details, ok := payload["details"].(map[string]any)
	if !ok || details["currentRevision"] != payload["currentRevision"] {
		t.Fatalf("expected parent_moved details to include currentRevision, got %+v", payload)
	}
}

func TestForkCommitEnforcesPathScopedWriteAccess(t *testing.T) {
	server := newForkTestServer(t)
	workspaceID := "ws_fork_commit_scope"
	ownerToken := forkTestToken(t, workspaceID)
	limitedToken := mustTestJWT(t, "dev-secret", workspaceID, "Limited", []string{"relayfile:fs:write:/notion/Allowed/*"}, time.Now().Add(time.Hour))
	fork := createForkForTest(t, server, ownerToken, workspaceID, "proposal-scope", nil)
	writeForkFileForTest(t, server, ownerToken, workspaceID, fork.ForkID, "/notion/Secret.md", "0", "# secret", "corr_fork_scope_write")

	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/" + workspaceID + "/forks/" + fork.ForkID + "/commit",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_fork_scope_commit",
		},
	})
	if resp.Code != http.StatusForbidden {
		t.Fatalf("expected 403 path-scoped fork commit, got %d (%s)", resp.Code, resp.Body.String())
	}
	parentRead := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/notion/Secret.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + ownerToken,
			"X-Correlation-Id": "corr_fork_scope_parent",
		},
	})
	if parentRead.Code != http.StatusNotFound {
		t.Fatalf("expected denied commit to leave parent untouched, got %d (%s)", parentRead.Code, parentRead.Body.String())
	}
}

func TestForkCommitEnforcesParentACL(t *testing.T) {
	server := newForkTestServer(t)
	workspaceID := "ws_fork_commit_acl"
	ownerToken := mustTestJWT(t, "dev-secret", workspaceID, "Owner", []string{"fs:read", "fs:write", "finance"}, time.Now().Add(time.Hour))
	limitedToken := mustTestJWT(t, "dev-secret", workspaceID, "Limited", []string{"fs:write"}, time.Now().Add(time.Hour))
	seed := writeFileForTest(t, server, ownerToken, workspaceID, "/notion/Protected.md", "0", "# protected", "corr_fork_acl_seed")

	protectResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/notion/Protected.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + ownerToken,
			"X-Correlation-Id": "corr_fork_acl_protect",
			"If-Match":         seed.TargetRevision,
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# protected",
			"semantics": map[string]any{
				"permissions": []string{"scope:finance"},
			},
		},
	})
	if protectResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 protecting parent file, got %d (%s)", protectResp.Code, protectResp.Body.String())
	}
	var protected relayfile.WriteResult
	if err := json.NewDecoder(protectResp.Body).Decode(&protected); err != nil {
		t.Fatalf("decode protected write: %v", err)
	}

	fork := createForkForTest(t, server, ownerToken, workspaceID, "proposal-acl", nil)
	writeForkFileForTest(t, server, ownerToken, workspaceID, fork.ForkID, "/notion/Protected.md", protected.TargetRevision, "# staged", "corr_fork_acl_overlay")

	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/" + workspaceID + "/forks/" + fork.ForkID + "/commit",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_fork_acl_commit",
		},
	})
	if resp.Code != http.StatusForbidden {
		t.Fatalf("expected 403 ACL-protected fork commit, got %d (%s)", resp.Code, resp.Body.String())
	}
	parent := readFileForTest(t, server, ownerToken, workspaceID, "/notion/Protected.md", "corr_fork_acl_parent")
	if parent.Content != "# protected" {
		t.Fatalf("expected denied commit to preserve parent content, got %q", parent.Content)
	}
}

func TestForkDiscardIsIdempotentAndRemovesOverlay(t *testing.T) {
	server := newForkTestServer(t)
	token := forkTestToken(t, "ws_fork_discard")
	fork := createForkForTest(t, server, token, "ws_fork_discard", "proposal-discard", nil)
	writeForkFileForTest(t, server, token, "ws_fork_discard", fork.ForkID, "/notion/Discard.md", "0", "# discard", "corr_fork_discard_write")

	for i := 0; i < 2; i++ {
		resp := doRequest(t, server, request{
			method: http.MethodDelete,
			path:   "/v1/workspaces/ws_fork_discard/forks/" + fork.ForkID,
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": fmt.Sprintf("corr_fork_discard_%d", i),
			},
		})
		if resp.Code != http.StatusNoContent {
			t.Fatalf("expected idempotent 204 discard, got %d (%s)", resp.Code, resp.Body.String())
		}
	}

	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_fork_discard/fs/file?path=/notion/Discard.md&forkId=" + fork.ForkID,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_fork_discard_read",
		},
	})
	if resp.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after discard, got %d (%s)", resp.Code, resp.Body.String())
	}
}

func TestForkCreateIsIdempotentByProposal(t *testing.T) {
	server := newForkTestServer(t)
	token := forkTestToken(t, "ws_fork_idempotent")

	first := createForkForTest(t, server, token, "ws_fork_idempotent", "proposal-same", nil)
	second := createForkForTest(t, server, token, "ws_fork_idempotent", "proposal-same", nil)
	if first.ForkID != second.ForkID {
		t.Fatalf("expected same fork id for same proposal, got %q and %q", first.ForkID, second.ForkID)
	}
}

func TestForkExpiresAndCommitReturnsGone(t *testing.T) {
	server := newForkTestServer(t)
	token := forkTestToken(t, "ws_fork_expire")
	ttl := int64(1)
	fork := createForkForTest(t, server, token, "ws_fork_expire", "proposal-expire", &ttl)
	writeForkFileForTest(t, server, token, "ws_fork_expire", fork.ForkID, "/notion/Expire.md", "0", "# expire", "corr_fork_expire_write")

	expiresAt, err := time.Parse(time.RFC3339Nano, fork.ExpiresAt)
	if err != nil {
		t.Fatalf("parse fork expiresAt: %v", err)
	}
	if wait := time.Until(expiresAt) + 50*time.Millisecond; wait > 0 {
		time.Sleep(wait)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp := doRequest(t, server, request{
			method: http.MethodPost,
			path:   "/v1/workspaces/ws_fork_expire/forks/" + fork.ForkID + "/commit",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_fork_expire_commit",
			},
		})
		if resp.Code == http.StatusGone {
			var payload map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
				t.Fatalf("decode expired payload: %v", err)
			}
			if payload["error"] != "fork_expired" {
				t.Fatalf("expected fork_expired payload, got %+v", payload)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected 410 after expiry, last response %d (%s)", resp.Code, resp.Body.String())
		}
		time.Sleep(25 * time.Millisecond)
	}

	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_fork_expire/fs/file?path=/notion/Expire.md&forkId=" + fork.ForkID,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_fork_expire_read",
		},
	})
	if resp.Code != http.StatusNotFound {
		t.Fatalf("expected expired fork read to be 404, got %d (%s)", resp.Code, resp.Body.String())
	}
}

func TestForkTreeMergesParentOverlayWritesAndDeletes(t *testing.T) {
	server := newForkTestServer(t)
	token := forkTestToken(t, "ws_fork_tree")
	seed := writeFileForTest(t, server, token, "ws_fork_tree", "/notion/Tree/Parent.md", "0", "# parent", "corr_fork_tree_seed")
	fork := createForkForTest(t, server, token, "ws_fork_tree", "proposal-tree", nil)
	writeForkFileForTest(t, server, token, "ws_fork_tree", fork.ForkID, "/notion/Tree/Overlay.md", "0", "# overlay", "corr_fork_tree_overlay")

	deleteResp := doRequest(t, server, request{
		method: http.MethodDelete,
		path:   "/v1/workspaces/ws_fork_tree/fs/file?path=/notion/Tree/Parent.md&forkId=" + fork.ForkID,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_fork_tree_delete",
			"If-Match":         seed.TargetRevision,
		},
	})
	if deleteResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 deleting in fork tree test, got %d (%s)", deleteResp.Code, deleteResp.Body.String())
	}

	treeResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_fork_tree/fs/tree?path=/notion/Tree&depth=1&forkId=" + fork.ForkID,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_fork_tree_read",
		},
	})
	if treeResp.Code != http.StatusOK {
		t.Fatalf("expected 200 fork tree, got %d (%s)", treeResp.Code, treeResp.Body.String())
	}
	var tree relayfile.TreeResponse
	if err := json.NewDecoder(treeResp.Body).Decode(&tree); err != nil {
		t.Fatalf("decode fork tree: %v", err)
	}
	paths := map[string]bool{}
	for _, entry := range tree.Entries {
		paths[entry.Path] = true
	}
	if !paths["/notion/Tree/Overlay.md"] {
		t.Fatalf("expected overlay file in fork tree, got %+v", tree.Entries)
	}
	if paths["/notion/Tree/Parent.md"] {
		t.Fatalf("expected deleted parent file hidden from fork tree, got %+v", tree.Entries)
	}
}

func TestWriteFilePayloadTooLarge(t *testing.T) {
	server := mustNewServerWithConfig(t, relayfile.NewStore(), ServerConfig{
		MaxBodyBytes: 128,
	})
	token := mustTestJWT(t, "dev-secret", "ws_payload_limit", "Worker1", []string{"fs:write"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_payload_limit/fs/file?path=/notion/Large.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_payload_limit",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     strings.Repeat("x", 1024),
		},
	})
	if resp.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized write payload, got %d (%s)", resp.Code, resp.Body.String())
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode payload-too-large response: %v", err)
	}
	if payload["code"] != "payload_too_large" {
		t.Fatalf("expected payload_too_large code, got %v", payload["code"])
	}
}

func TestBinaryEncodingRoundTripAndExport(t *testing.T) {
	server := mustNewServerWithConfig(t, relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true}), ServerConfig{})
	token := mustTestJWT(t, "dev-secret", "ws_binary", "Worker1", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))
	encoded := base64.StdEncoding.EncodeToString([]byte{0x00, 0x7f, 0xff, 0x10})

	writeResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_binary/fs/file?path=/external/blob.bin",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_binary_write",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "application/octet-stream",
			"content":     encoded,
			"encoding":    "base64",
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on binary write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}

	readResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_binary/fs/file?path=/external/blob.bin",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_binary_read",
		},
	})
	if readResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on binary read, got %d (%s)", readResp.Code, readResp.Body.String())
	}
	var file relayfile.File
	if err := json.NewDecoder(readResp.Body).Decode(&file); err != nil {
		t.Fatalf("decode binary read response: %v", err)
	}
	if file.Encoding != "base64" {
		t.Fatalf("expected base64 encoding in read response, got %+v", file)
	}

	exportResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_binary/fs/export?format=tar",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_binary_export",
		},
	})
	if exportResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on tar export, got %d (%s)", exportResp.Code, exportResp.Body.String())
	}
	gzr, err := gzip.NewReader(bytes.NewReader(exportResp.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	header, err := tr.Next()
	if err != nil {
		t.Fatalf("tar next: %v", err)
	}
	if header.Name != "external/blob.bin" {
		t.Fatalf("unexpected tar entry name: %s", header.Name)
	}
	content, err := io.ReadAll(tr)
	if err != nil {
		t.Fatalf("read tar content: %v", err)
	}
	if !bytes.Equal(content, []byte{0x00, 0x7f, 0xff, 0x10}) {
		t.Fatalf("unexpected tar content bytes: %v", content)
	}
}

func TestBulkWriteAndJSONExportEndpoints(t *testing.T) {
	server := NewServer(relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true}))
	token := mustTestJWT(t, "dev-secret", "ws_bulk_api", "Worker1", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

	bulkResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_bulk_api/fs/bulk",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_bulk",
		},
		body: map[string]any{
			"files": []map[string]any{
				{
					"path":        "/external/A.md",
					"contentType": "text/markdown",
					"content":     "# A",
				},
				{
					"path":        "/external/B.md",
					"contentType": "text/markdown",
					"content":     "# B",
				},
			},
		},
	})
	if bulkResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on bulk write, got %d (%s)", bulkResp.Code, bulkResp.Body.String())
	}
	var bulkPayload map[string]any
	if err := json.NewDecoder(bulkResp.Body).Decode(&bulkPayload); err != nil {
		t.Fatalf("decode bulk response: %v", err)
	}
	if int(bulkPayload["written"].(float64)) != 2 {
		t.Fatalf("expected written=2, got %v", bulkPayload["written"])
	}

	exportResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_bulk_api/fs/export?format=json",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_export_json",
		},
	})
	if exportResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on json export, got %d (%s)", exportResp.Code, exportResp.Body.String())
	}
	var files []relayfile.File
	if err := json.NewDecoder(exportResp.Body).Decode(&files); err != nil {
		t.Fatalf("decode export response: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 exported files, got %d", len(files))
	}
	if files[0].Path != "/external/A.md" || files[1].Path != "/external/B.md" {
		t.Fatalf("unexpected exported file ordering: %+v", files)
	}
}

func TestBulkReadEndpointPreservesOrderErrorsAndPathScope(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	server := NewServer(store)
	writeToken := mustTestJWT(t, "dev-secret", "ws_bulk_read", "Writer", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

	writeResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_bulk_read/fs/bulk",
		headers: map[string]string{
			"Authorization":    "Bearer " + writeToken,
			"X-Correlation-Id": "corr_bulk_read_seed",
		},
		body: map[string]any{"files": []map[string]any{
			{"path": "/allowed/a.md", "contentType": "text/plain", "content": "alpha"},
			{"path": "/allowed/b.md", "contentType": "text/plain", "content": "bravo"},
			{"path": "/allowed/empty.txt", "contentType": "text/plain", "content": ""},
		}},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("seed status = %d (%s)", writeResp.Code, writeResp.Body.String())
	}

	readToken := mustTestJWT(t, "dev-secret", "ws_bulk_read", "Reader", []string{"relayfile:fs:read:/allowed/**"}, time.Now().Add(time.Hour))
	readResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_bulk_read/fs/bulk-read",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_bulk_read",
		},
		body: map[string]any{"paths": []string{"/allowed/b.md", "/allowed/missing.md", "/allowed/a.md", "/allowed/empty.txt"}},
	})
	if readResp.Code != http.StatusOK {
		t.Fatalf("bulk-read status = %d (%s)", readResp.Code, readResp.Body.String())
	}
	var payload struct {
		Files []bulkReadFileResult `json:"files"`
	}
	if err := json.NewDecoder(readResp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode bulk-read response: %v", err)
	}
	if len(payload.Files) != 4 {
		t.Fatalf("files = %d, want 4", len(payload.Files))
	}
	if payload.Files[0].Path != "/allowed/b.md" || payload.Files[0].Content == nil || *payload.Files[0].Content != "bravo" || payload.Files[0].Revision == "" {
		t.Fatalf("first result = %#v", payload.Files[0])
	}
	if payload.Files[1].Path != "/allowed/missing.md" || payload.Files[1].Error == nil || payload.Files[1].Error.Status != http.StatusNotFound {
		t.Fatalf("missing result = %#v", payload.Files[1])
	}
	if payload.Files[2].Path != "/allowed/a.md" || payload.Files[2].Content == nil || *payload.Files[2].Content != "alpha" {
		t.Fatalf("third result = %#v", payload.Files[2])
	}
	if payload.Files[3].Path != "/allowed/empty.txt" || payload.Files[3].Content == nil || *payload.Files[3].Content != "" {
		t.Fatalf("empty-file result = %#v", payload.Files[3])
	}

	denied := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_bulk_read/fs/bulk-read",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_bulk_read_denied",
		},
		body: map[string]any{"paths": []string{"/allowed/a.md", "/secret/b.md"}},
	})
	if denied.Code != http.StatusForbidden {
		t.Fatalf("out-of-scope status = %d, want 403 (%s)", denied.Code, denied.Body.String())
	}
}

func TestBulkReadErrorOmitsSuccessOnlyFields(t *testing.T) {
	payload, err := json.Marshal(bulkReadError("/missing.txt", http.StatusNotFound, "not_found", "file not found"))
	if err != nil {
		t.Fatalf("marshal bulk-read error: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatalf("decode bulk-read error: %v", err)
	}
	if _, ok := fields["semantics"]; ok {
		t.Fatalf("bulk-read error unexpectedly includes empty semantics: %s", payload)
	}
	if _, ok := fields["content"]; ok {
		t.Fatalf("bulk-read error unexpectedly includes content: %s", payload)
	}
}

func TestBulkReadSuccessPreservesEmptyContentType(t *testing.T) {
	payload, err := json.Marshal(bulkReadResult(relayfile.File{
		Path:        "/legacy.txt",
		Revision:    "rev_legacy",
		Content:     "legacy",
		ContentType: "",
	}))
	if err != nil {
		t.Fatalf("marshal bulk-read success: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatalf("decode bulk-read success: %v", err)
	}
	contentType, ok := fields["contentType"]
	if !ok || string(contentType) != `""` {
		t.Fatalf("contentType = %s, want explicit empty string in %s", contentType, payload)
	}
}

func TestBulkReadEndpointRejectsDecodedContentOverflow(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	const path = "/large.txt"
	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: "ws_bulk_read_content_limit",
		Path:        path,
		IfMatch:     "0",
		Content:     strings.Repeat("x", maxBulkReadContentBytes+1),
	}); err != nil {
		t.Fatalf("seed oversized file: %v", err)
	}
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_bulk_read_content_limit", "Reader", []string{"fs:read"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_bulk_read_content_limit/fs/bulk-read",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_bulk_read_content_limit",
		},
		body: map[string]any{"paths": []string{path}},
	})
	if resp.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (%s)", resp.Code, resp.Body.String())
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode overflow response: %v", err)
	}
	if payload["code"] != "bulk_read_response_too_large" {
		t.Fatalf("error code = %v, want bulk_read_response_too_large", payload["code"])
	}
}

func TestBulkReadEndpointRejectsWireResponseOverflow(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	const path = "/wide-type.txt"
	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: "ws_bulk_read_wire_limit",
		Path:        path,
		IfMatch:     "0",
		Content:     "x",
		ContentType: strings.Repeat("x", maxBulkReadResponseBytes),
	}); err != nil {
		t.Fatalf("seed wide content type: %v", err)
	}
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_bulk_read_wire_limit", "Reader", []string{"fs:read"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_bulk_read_wire_limit/fs/bulk-read",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_bulk_read_wire_limit",
		},
		body: map[string]any{"paths": []string{path}},
	})
	if resp.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (%s)", resp.Code, resp.Body.String())
	}
}

func TestBulkReadEndpointRejectsMoreThan32Paths(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	server := NewServer(store)
	paths := make([]string, maxBulkReadPaths+1)
	for index := range paths {
		paths[index] = fmt.Sprintf("/file/%d", index)
	}
	token := mustTestJWT(t, "dev-secret", "ws_bulk_read_limit", "Reader", []string{"fs:read"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_bulk_read_limit/fs/bulk-read",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_bulk_read_limit",
		},
		body: map[string]any{"paths": paths},
	})
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", resp.Code, resp.Body.String())
	}

	oversized := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_bulk_read_limit/fs/bulk-read",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_bulk_read_body_limit",
		},
		body: map[string]any{
			"paths":   []string{"/file/0"},
			"padding": strings.Repeat("x", maxBulkReadRequestBytes),
		},
	})
	if oversized.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413 (%s)", oversized.Code, oversized.Body.String())
	}
}

func TestBulkReadInheritedACLDoesNotProbeDeniedPaths(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	server := NewServer(store)
	owner := mustTestJWT(t, "dev-secret", "ws_bulk_acl", "Owner", []string{"fs:read", "fs:write", "finance"}, time.Now().Add(time.Hour))
	limited := mustTestJWT(t, "dev-secret", "ws_bulk_acl", "Limited", []string{"fs:read"}, time.Now().Add(time.Hour))
	for _, item := range []struct {
		path string
		body map[string]any
	}{
		{path: "/private/.relayfile.acl", body: map[string]any{"contentType": "text/plain", "content": "acl", "semantics": map[string]any{"permissions": []string{"scope:finance"}}}},
		{path: "/private/exists.txt", body: map[string]any{"contentType": "text/plain", "content": "secret"}},
	} {
		resp := doRequest(t, server, request{method: http.MethodPut, path: "/v1/workspaces/ws_bulk_acl/fs/file?path=" + url.QueryEscape(item.path), headers: map[string]string{"Authorization": "Bearer " + owner, "X-Correlation-Id": "corr_bulk_acl_seed", "If-Match": "0"}, body: item.body})
		if resp.Code != http.StatusAccepted {
			t.Fatalf("seed %s status = %d (%s)", item.path, resp.Code, resp.Body.String())
		}
	}
	resp := doRequest(t, server, request{method: http.MethodPost, path: "/v1/workspaces/ws_bulk_acl/fs/bulk-read", headers: map[string]string{"Authorization": "Bearer " + limited, "X-Correlation-Id": "corr_bulk_acl_read"}, body: map[string]any{"paths": []string{"/private/exists.txt", "/private/missing.txt"}}})
	if resp.Code != http.StatusOK {
		t.Fatalf("bulk-read status = %d (%s)", resp.Code, resp.Body.String())
	}
	var payload struct {
		Files []bulkReadFileResult `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode bulk-read response: %v", err)
	}
	if len(payload.Files) != 2 || payload.Files[0].Error == nil || payload.Files[1].Error == nil || payload.Files[0].Error.Status != http.StatusForbidden || payload.Files[1].Error.Status != http.StatusForbidden {
		t.Fatalf("denied existing/missing results = %#v", payload.Files)
	}
}

func TestBulkReadRevalidatesTargetACLFromReturnedRevision(t *testing.T) {
	returned := relayfile.File{
		Path:     "/private/file.txt",
		Revision: "rev-before-tightening",
		Semantics: relayfile.FileSemantics{
			Permissions: []string{"public"},
		},
	}
	// Simulate the ACL store changing after the file snapshot was read. The
	// target reader must use permissions from that returned revision, while the
	// ancestor reader remains fresh.
	freshACLReader := func(path string) ([]byte, error) {
		if normalizeACLPath(path) == returned.Path {
			return json.Marshal([]string{"scope:finance"})
		}
		return nil, nil
	}
	permissions := resolveBulkReadPermissionsForReturnedFile(freshACLReader, "/private//./file.txt", returned)
	if len(permissions) != 1 || permissions[0] != "public" {
		t.Fatalf("target permissions = %#v, want returned-revision public grant", permissions)
	}
}

func TestBulkWriteEndpoint(t *testing.T) {
	server := NewServer(relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true}))
	token := mustTestJWT(t, "dev-secret", "ws_bulk_endpoint", "Worker1", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_bulk_endpoint/fs/bulk",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_bulk_endpoint",
		},
		body: map[string]any{
			"files": []map[string]any{
				{
					"path":        "/external/Success.md",
					"contentType": "text/markdown",
					"content":     "# success",
				},
				{
					"path":        "/external/BadEncoding.md",
					"contentType": "text/markdown",
					"content":     "# invalid",
					"encoding":    "utf16",
				},
			},
		},
	})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on bulk write, got %d (%s)", resp.Code, resp.Body.String())
	}

	var payload struct {
		Written       int                         `json:"written"`
		ErrorCount    int                         `json:"errorCount"`
		Errors        []relayfile.BulkWriteError  `json:"errors"`
		Results       []relayfile.BulkWriteResult `json:"results"`
		CorrelationID string                      `json:"correlationId"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode bulk response: %v", err)
	}
	if payload.Written != 1 {
		t.Fatalf("expected written=1, got %d", payload.Written)
	}
	if payload.ErrorCount != 1 {
		t.Fatalf("expected errorCount=1, got %d", payload.ErrorCount)
	}
	if len(payload.Results) != payload.Written {
		t.Fatalf("expected len(results)==written, got %d results and written=%d", len(payload.Results), payload.Written)
	}
	if len(payload.Errors) != payload.ErrorCount {
		t.Fatalf("expected len(errors)==errorCount, got %d errors and errorCount=%d", len(payload.Errors), payload.ErrorCount)
	}
	if len(payload.Results) != 1 {
		t.Fatalf("expected one successful result, got %+v", payload.Results)
	}
	if payload.Results[0].Path != "/external/Success.md" {
		t.Fatalf("unexpected success path: %+v", payload.Results[0])
	}
	if payload.Results[0].Revision == "" {
		t.Fatalf("expected non-empty revision in result: %+v", payload.Results[0])
	}
	if payload.Results[0].ContentType != "text/markdown" {
		t.Fatalf("expected markdown content type in result, got %+v", payload.Results[0])
	}
	if len(payload.Errors) != 1 {
		t.Fatalf("expected one bulk error, got %+v", payload.Errors)
	}
	if payload.Errors[0].Path != "/external/BadEncoding.md" || payload.Errors[0].Code != "invalid_encoding" {
		t.Fatalf("unexpected bulk error: %+v", payload.Errors[0])
	}
	for _, result := range payload.Results {
		if result.Path == payload.Errors[0].Path {
			t.Fatalf("failed path %q must not appear in results: %+v", result.Path, payload.Results)
		}
	}
}

func TestBulkWriteEndpointEnforcesPathScopedTokenPerFile(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_bulk_scope", "Worker1", []string{"relayfile:fs:write:/linear/**"}, time.Now().Add(time.Hour))

	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_bulk_scope/fs/bulk",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_bulk_scope",
		},
		body: map[string]any{
			"files": []map[string]any{
				{
					"path":        "/linear/issues/ISS-1.json",
					"contentType": "application/json",
					"content":     `{"id":"ISS-1"}`,
				},
				{
					"path":        "/github/issues/1.json",
					"contentType": "application/json",
					"content":     `{"id":1}`,
				},
			},
		},
	})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on partially scoped bulk write, got %d (%s)", resp.Code, resp.Body.String())
	}

	var payload struct {
		Written    int                        `json:"written"`
		ErrorCount int                        `json:"errorCount"`
		Errors     []relayfile.BulkWriteError `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode bulk response: %v", err)
	}
	if payload.Written != 1 {
		t.Fatalf("written = %d, want 1", payload.Written)
	}
	if payload.ErrorCount != 1 || len(payload.Errors) != 1 {
		t.Fatalf("expected one path-scope error, got errorCount=%d errors=%+v", payload.ErrorCount, payload.Errors)
	}
	if got := payload.Errors[0]; got.Path != "/github/issues/1.json" || got.Code != "forbidden" || got.Message != "file access denied by path scope" {
		t.Fatalf("unexpected path-scope error: %+v", got)
	}
	if _, err := store.ReadFile("ws_bulk_scope", "/linear/issues/ISS-1.json"); err != nil {
		t.Fatalf("in-scope file was not written: %v", err)
	}
	if _, err := store.ReadFile("ws_bulk_scope", "/github/issues/1.json"); err == nil {
		t.Fatal("out-of-scope file was written")
	}
}

// TestBulkWriteReadImmediatelyAfter202 documents the OSS contract for issue #306:
// a 202 from POST /fs/bulk means every file in the results array is immediately
// readable — the handler is synchronous so "accepted" and "written" are the same.
func TestBulkWriteReadImmediatelyAfter202(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		ws      string // stable, unique workspace suffix per case
		files   []map[string]any
		want    []string // paths expected to be readable
		written int
	}{
		{
			name: "single file readable after bulk write",
			ws:   "single",
			files: []map[string]any{
				{"path": "/sync/Record.md", "contentType": "text/markdown", "content": "# record"},
			},
			want:    []string{"/sync/Record.md"},
			written: 1,
		},
		{
			name: "multiple files all readable after bulk write",
			ws:   "multi",
			files: []map[string]any{
				{"path": "/sync/Alpha.md", "contentType": "text/markdown", "content": "# alpha"},
				{"path": "/sync/Beta.md", "contentType": "text/plain", "content": "beta"},
				{"path": "/sync/Gamma.json", "contentType": "application/json", "content": `{"ok":true}`},
			},
			want:    []string{"/sync/Alpha.md", "/sync/Beta.md", "/sync/Gamma.json"},
			written: 3,
		},
		{
			name: "partial batch: valid files readable, invalid files reported in errors",
			ws:   "partial",
			files: []map[string]any{
				{"path": "/sync/Good.md", "contentType": "text/markdown", "content": "# good"},
				{"path": "/sync/Bad.md", "contentType": "text/markdown", "content": "# bad", "encoding": "utf16"},
			},
			want:    []string{"/sync/Good.md"},
			written: 1,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
			t.Cleanup(store.Close)
			server := NewServer(store)
			wsID := "ws_read_after_202_" + tc.ws
			token := mustTestJWT(t, "dev-secret", wsID, "Worker1", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

			bulkResp := doRequest(t, server, request{
				method: http.MethodPost,
				path:   "/v1/workspaces/" + wsID + "/fs/bulk",
				headers: map[string]string{
					"Authorization":    "Bearer " + token,
					"X-Correlation-Id": "corr_rar202",
				},
				body: map[string]any{"files": tc.files},
			})
			if bulkResp.Code != http.StatusAccepted {
				t.Fatalf("expected 202, got %d: %s", bulkResp.Code, bulkResp.Body.String())
			}
			var payload struct {
				Written int `json:"written"`
			}
			if err := json.NewDecoder(bulkResp.Body).Decode(&payload); err != nil {
				t.Fatalf("decode bulk response: %v", err)
			}
			if payload.Written != tc.written {
				t.Fatalf("expected written=%d, got %d", tc.written, payload.Written)
			}

			for _, path := range tc.want {
				file := readFileForTest(t, server, token, wsID, path, "corr_read_after_bulk")
				if file.Path != path {
					t.Errorf("path mismatch: want %q got %q", path, file.Path)
				}
				if file.Content == "" {
					t.Errorf("file %q has empty content after bulk write", path)
				}
			}
		})
	}
}

// TestBulkWriteResyncPattern documents that sequential bulk writes (simulating a
// provider re-sync) produce a consistent readable state: both original and updated
// paths are immediately available after each round, and updated content is reflected.
// This is the OSS analogue of the full_resync scenario in issue #306: the OSS handler
// is synchronous, so there is no window between "accepted" and "readable".
func TestBulkWriteResyncPattern(t *testing.T) {
	t.Parallel()
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	server := NewServer(store)
	const wsID = "ws_resync_pattern"
	token := mustTestJWT(t, "dev-secret", wsID, "Worker1", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

	bulkWrite := func(files []map[string]any) {
		t.Helper()
		resp := doRequest(t, server, request{
			method: http.MethodPost,
			path:   "/v1/workspaces/" + wsID + "/fs/bulk",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_resync",
			},
			body: map[string]any{"files": files},
		})
		if resp.Code != http.StatusAccepted {
			t.Fatalf("bulk write: expected 202, got %d: %s", resp.Code, resp.Body.String())
		}
	}

	// Round 1: initial provider sync.
	bulkWrite([]map[string]any{
		{"path": "/provider/A.md", "contentType": "text/markdown", "content": "v1-A"},
		{"path": "/provider/B.md", "contentType": "text/markdown", "content": "v1-B"},
		{"path": "/provider/C.md", "contentType": "text/markdown", "content": "v1-C"},
	})

	for _, path := range []string{"/provider/A.md", "/provider/B.md", "/provider/C.md"} {
		f := readFileForTest(t, server, token, wsID, path, "corr_resync_r1")
		if f.Content == "" {
			t.Errorf("round 1: %q has empty content", path)
		}
	}

	// Round 2: re-sync with updated B, new D — simulates a provider resync batch.
	bulkWrite([]map[string]any{
		{"path": "/provider/B.md", "contentType": "text/markdown", "content": "v2-B"},
		{"path": "/provider/D.md", "contentType": "text/markdown", "content": "v2-D"},
	})

	updated := readFileForTest(t, server, token, wsID, "/provider/B.md", "corr_resync_r2")
	if updated.Content != "v2-B" {
		t.Errorf("expected updated content %q, got %q", "v2-B", updated.Content)
	}
	newFile := readFileForTest(t, server, token, wsID, "/provider/D.md", "corr_resync_r2")
	if newFile.Content != "v2-D" {
		t.Errorf("expected new file content %q, got %q", "v2-D", newFile.Content)
	}
}

func TestExportJSON(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	if written, _, errs := store.BulkWrite("ws_export_json", []relayfile.BulkWriteFile{
		{Path: "/external/A.md", ContentType: "text/markdown", Content: "# A"},
		{Path: "/external/B.txt", ContentType: "text/plain", Content: "B"},
	}); written != 2 || len(errs) != 0 {
		t.Fatalf("seed bulk write failed: written=%d errs=%+v", written, errs)
	}

	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_export_json", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))

	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_export_json/fs/export?format=json",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_export_json_case",
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 on json export, got %d (%s)", resp.Code, resp.Body.String())
	}

	var files []relayfile.File
	if err := json.NewDecoder(resp.Body).Decode(&files); err != nil {
		t.Fatalf("decode export json response: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 exported files, got %d", len(files))
	}
	if files[0].Path != "/external/A.md" || files[0].Content != "# A" {
		t.Fatalf("unexpected first exported file: %+v", files[0])
	}
	if files[1].Path != "/external/B.txt" || files[1].Content != "B" {
		t.Fatalf("unexpected second exported file: %+v", files[1])
	}
}

func TestExportJSONPathFilter(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	if written, _, errs := store.BulkWrite("ws_export_json_path", []relayfile.BulkWriteFile{
		{Path: "/github/repos/demo/README.md", ContentType: "text/markdown", Content: "# Demo"},
		{Path: "/notion/pages/A.md", ContentType: "text/markdown", Content: "# A"},
	}); written != 2 || len(errs) != 0 {
		t.Fatalf("seed bulk write failed: written=%d errs=%+v", written, errs)
	}

	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_export_json_path", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))

	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_export_json_path/fs/export?format=json&path=/github",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_export_json_path_case",
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 on json export, got %d (%s)", resp.Code, resp.Body.String())
	}

	var files []relayfile.File
	if err := json.NewDecoder(resp.Body).Decode(&files); err != nil {
		t.Fatalf("decode export json response: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 exported file, got %d", len(files))
	}
	if files[0].Path != "/github/repos/demo/README.md" || files[0].Content != "# Demo" {
		t.Fatalf("unexpected exported file: %+v", files[0])
	}
}

func TestForkExportUsesOverlayDeletionAndACLMarkers(t *testing.T) {
	server := newForkTestServer(t)
	workspaceID := "ws_export_fork_overlay"
	token := forkTestToken(t, workspaceID)
	parent := writeFileForTest(t, server, token, workspaceID, "/docs/Parent.md", "0", "parent", "corr_export_fork_parent")
	writeFileForTest(t, server, token, workspaceID, "/docs/Keep.md", "0", "keep", "corr_export_fork_keep")
	marker := writeFileForTest(t, server, token, workspaceID, "/docs/.relayfile.acl", "0", "parent marker", "corr_export_fork_marker")
	fork := createForkForTest(t, server, token, workspaceID, "proposal-export-fork", nil)

	deleteResp := doRequest(t, server, request{
		method: http.MethodDelete,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/docs/Parent.md&forkId=" + fork.ForkID,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_export_fork_delete",
			"If-Match":         parent.TargetRevision,
		},
	})
	if deleteResp.Code != http.StatusAccepted {
		t.Fatalf("expected fork delete 202, got %d (%s)", deleteResp.Code, deleteResp.Body.String())
	}
	writeForkFileForTest(t, server, token, workspaceID, fork.ForkID, "/docs/.relayfile.acl", marker.TargetRevision, "fork marker", "corr_export_fork_marker_overlay")

	for _, format := range []string{"json", "tar", "patch"} {
		resp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/" + workspaceID + "/fs/export?format=" + format + "&forkId=" + fork.ForkID,
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_export_fork_" + format,
			},
		})
		if resp.Code != http.StatusOK {
			t.Fatalf("expected fork %s export 200, got %d (%s)", format, resp.Code, resp.Body.String())
		}
		body := resp.Body.String()
		if strings.Contains(body, "parent") || strings.Contains(body, "Parent.md") {
			t.Fatalf("fork %s export leaked deleted parent file: %s", format, body)
		}
		if !strings.Contains(body, "Keep.md") && format != "tar" {
			t.Fatalf("fork %s export omitted retained overlay view: %s", format, body)
		}
	}
}

func TestExportEnforcesPathScopedMountGrant(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	workspaceID := "ws_export_scope"
	if written, _, errs := store.BulkWrite(workspaceID, []relayfile.BulkWriteFile{
		{Path: "/allowed/A.md", ContentType: "text/markdown", Content: "# A"},
		{Path: "/secret/B.md", ContentType: "text/markdown", Content: "# B"},
	}); written != 2 || len(errs) != 0 {
		t.Fatalf("seed bulk write failed: written=%d errs=%+v", written, errs)
	}

	server := NewServer(store)
	scopedToken := mustTestJWT(t, "dev-secret", workspaceID, "MountSync", []string{
		"fs:read",
		"workspace:mount-sponsor:read:/allowed/**",
	}, time.Now().Add(time.Hour))
	fullToken := mustTestJWT(t, "dev-secret", workspaceID, "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))

	tests := []struct {
		name      string
		token     string
		path      string
		wantCode  int
		wantFiles []string
	}{
		{
			name:      "path-scoped mount token exports inside subtree",
			token:     scopedToken,
			path:      "/v1/workspaces/" + workspaceID + "/fs/export?format=json&path=/allowed",
			wantCode:  http.StatusOK,
			wantFiles: []string{"/allowed/A.md"},
		},
		{
			name:     "path-scoped mount token cannot export outside subtree",
			token:    scopedToken,
			path:     "/v1/workspaces/" + workspaceID + "/fs/export?format=json&path=/secret",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "path-scoped mount token cannot export whole workspace by omitting path",
			token:    scopedToken,
			path:     "/v1/workspaces/" + workspaceID + "/fs/export?format=json",
			wantCode: http.StatusForbidden,
		},
		{
			name:      "pure bare fs read token can still export whole workspace",
			token:     fullToken,
			path:      "/v1/workspaces/" + workspaceID + "/fs/export?format=json",
			wantCode:  http.StatusOK,
			wantFiles: []string{"/allowed/A.md", "/secret/B.md"},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			resp := doRequest(t, server, request{
				method: http.MethodGet,
				path:   tt.path,
				headers: map[string]string{
					"Authorization":    "Bearer " + tt.token,
					"X-Correlation-Id": "corr_export_scope",
				},
			})
			if resp.Code != tt.wantCode {
				t.Fatalf("expected %d, got %d (%s)", tt.wantCode, resp.Code, resp.Body.String())
			}
			if tt.wantCode != http.StatusOK {
				return
			}

			var files []relayfile.File
			if err := json.NewDecoder(resp.Body).Decode(&files); err != nil {
				t.Fatalf("decode export response: %v", err)
			}
			if len(files) != len(tt.wantFiles) {
				t.Fatalf("expected %d exported files, got %d: %+v", len(tt.wantFiles), len(files), files)
			}
			for i, wantPath := range tt.wantFiles {
				if files[i].Path != wantPath {
					t.Fatalf("expected exported file %d path %q, got %q", i, wantPath, files[i].Path)
				}
			}
		})
	}
}

func TestGithubWorkingTreeExportUsesPathPrefixScopeAndRawTar(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	const workspaceID = "ws_export_github_scope"
	const prefix = "/github/repos/acme/repo/contents"
	const sha = "abc123"
	if written, _, errs := store.BulkWrite(workspaceID, []relayfile.BulkWriteFile{
		{Path: prefix + "/README.md@" + sha + ".json", ContentType: "text/plain", Content: "hello"},
		{Path: prefix + "/src/app.ts@" + sha + ".json", ContentType: "text/plain", Content: "export const ok = true;\n"},
		{Path: prefix + "/link@" + sha + ".json", Type: "symlink", Target: "README.md", Mode: 0o777, ContentType: "application/x-symlink", Content: "README.md", Encoding: "utf-8"},
		{Path: prefix + "/.git%2Fconfig@" + sha + ".json", ContentType: "text/plain", Content: "secret"},
	}); written != 4 || len(errs) != 0 {
		t.Fatalf("seed bulk write failed: written=%d errs=%+v", written, errs)
	}
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", workspaceID, "MountSync", []string{
		"fs:read",
		"workspace:mount-sponsor:read:" + prefix + "/**",
	}, time.Now().Add(time.Hour))
	req := httptest.NewRequest(http.MethodGet, "/v1/workspaces/"+workspaceID+"/fs/export?format=tar&decode=github-working-tree&pathPrefix="+url.QueryEscape(prefix)+"&headSha="+sha+"&gzip=0", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Correlation-Id", "corr_export_github_scope")
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("export status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("Content-Type"); got != "application/x-tar" {
		t.Fatalf("raw export content type=%q", got)
	}
	tr := tar.NewReader(bytes.NewReader(recorder.Body.Bytes()))
	entries := map[string]struct {
		content  []byte
		linkname string
		typeflag byte
		mode     int64
	}{}
	for {
		header, nextErr := tr.Next()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			t.Fatalf("read raw tar header: %v", nextErr)
		}
		content, readErr := io.ReadAll(tr)
		if readErr != nil {
			t.Fatalf("read raw tar entry %q: %v", header.Name, readErr)
		}
		entries[header.Name] = struct {
			content  []byte
			linkname string
			typeflag byte
			mode     int64
		}{content: content, linkname: header.Linkname, typeflag: header.Typeflag, mode: header.Mode}
	}
	if len(entries) != 3 {
		t.Fatalf("raw tar entries=%v, want README, app, and symlink", entries)
	}
	for _, name := range []string{"README.md", "src/app.ts", "link"} {
		if _, ok := entries[name]; !ok {
			t.Fatalf("raw tar missing expected entry %q: %v", name, entries)
		}
	}
	if _, filtered := entries[".git/config"]; filtered {
		t.Fatal("raw tar included decoded .git entry")
	}
	if got := string(entries["README.md"].content); got != "hello" {
		t.Fatalf("README content=%q", got)
	}
	if got := string(entries["src/app.ts"].content); got != "export const ok = true;\n" {
		t.Fatalf("app content=%q", got)
	}
	if entries["link"].typeflag != tar.TypeSymlink || entries["link"].linkname != "README.md" || entries["link"].mode != 0o777 || len(entries["link"].content) != 0 {
		t.Fatalf("symlink entry=%+v", entries["link"])
	}
	rawBody := recorder.Body.Bytes()
	if len(rawBody) < 1024 || !bytes.Equal(rawBody[len(rawBody)-1024:], make([]byte, 1024)) {
		t.Fatal("raw tar stream is missing its two zero termination blocks")
	}
}

func TestExportFailsClosedAtConfiguredFileAndByteBounds(t *testing.T) {
	t.Run("file count", func(t *testing.T) {
		store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
		t.Cleanup(store.Close)
		if written, _, errs := store.BulkWrite("ws_export_count_limit", []relayfile.BulkWriteFile{
			{Path: "/one", ContentType: "text/plain", Content: "1"},
			{Path: "/two", ContentType: "text/plain", Content: "2"},
		}); written != 2 || len(errs) != 0 {
			t.Fatalf("seed bulk write failed: written=%d errs=%+v", written, errs)
		}
		server := mustNewServerWithConfig(t, store, ServerConfig{MaxExportFiles: 1})
		token := mustTestJWT(t, "dev-secret", "ws_export_count_limit", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
		resp := doRequest(t, server, request{method: http.MethodGet, path: "/v1/workspaces/ws_export_count_limit/fs/export?format=json", headers: map[string]string{"Authorization": "Bearer " + token, "X-Correlation-Id": "corr_export_count_limit"}})
		if resp.Code != http.StatusRequestEntityTooLarge || !strings.Contains(resp.Body.String(), "export_too_large") {
			t.Fatalf("count bound response=%d body=%s", resp.Code, resp.Body.String())
		}
	})

	t.Run("decoded and tar bytes", func(t *testing.T) {
		store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
		t.Cleanup(store.Close)
		if written, _, errs := store.BulkWrite("ws_export_byte_limit", []relayfile.BulkWriteFile{{Path: "/large", ContentType: "text/plain", Content: strings.Repeat("x", 32)}}); written != 1 || len(errs) != 0 {
			t.Fatalf("seed bulk write failed: written=%d errs=%+v", written, errs)
		}
		server := mustNewServerWithConfig(t, store, ServerConfig{MaxExportDecodedBytes: 16, MaxExportTarBodyBytes: 4096})
		token := mustTestJWT(t, "dev-secret", "ws_export_byte_limit", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
		resp := doRequest(t, server, request{method: http.MethodGet, path: "/v1/workspaces/ws_export_byte_limit/fs/export?format=tar&gzip=0", headers: map[string]string{"Authorization": "Bearer " + token, "X-Correlation-Id": "corr_export_byte_limit"}})
		if resp.Code != http.StatusRequestEntityTooLarge || !strings.Contains(resp.Body.String(), "export_too_large") {
			t.Fatalf("decoded bound response=%d body=%s", resp.Code, resp.Body.String())
		}
	})

	t.Run("tar body", func(t *testing.T) {
		store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
		t.Cleanup(store.Close)
		if written, _, errs := store.BulkWrite("ws_export_tar_limit", []relayfile.BulkWriteFile{{Path: "/file", ContentType: "text/plain", Content: "small"}}); written != 1 || len(errs) != 0 {
			t.Fatalf("seed bulk write failed: written=%d errs=%+v", written, errs)
		}
		server := mustNewServerWithConfig(t, store, ServerConfig{MaxExportDecodedBytes: 1024, MaxExportTarBodyBytes: 1024})
		token := mustTestJWT(t, "dev-secret", "ws_export_tar_limit", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
		resp := doRequest(t, server, request{method: http.MethodGet, path: "/v1/workspaces/ws_export_tar_limit/fs/export?format=tar&gzip=0", headers: map[string]string{"Authorization": "Bearer " + token, "X-Correlation-Id": "corr_export_tar_limit"}})
		if resp.Code != http.StatusRequestEntityTooLarge || !strings.Contains(resp.Body.String(), "export_too_large") {
			t.Fatalf("tar bound response=%d body=%s", resp.Code, resp.Body.String())
		}
	})
}

func TestExportTar(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	if written, _, errs := store.BulkWrite("ws_export_tar", []relayfile.BulkWriteFile{
		{
			Path:        "/external/blob.bin",
			ContentType: "application/octet-stream",
			Content:     base64.StdEncoding.EncodeToString([]byte{0x01, 0x02, 0x03, 0x04}),
			Encoding:    "base64",
		},
	}); written != 1 || len(errs) != 0 {
		t.Fatalf("seed bulk write failed: written=%d errs=%+v", written, errs)
	}

	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_export_tar", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))

	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_export_tar/fs/export?format=tar",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_export_tar_case",
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 on tar export, got %d (%s)", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("Content-Type"); got != "application/gzip" {
		t.Fatalf("expected application/gzip content type, got %q", got)
	}

	gzr, err := gzip.NewReader(bytes.NewReader(resp.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)

	header, err := tr.Next()
	if err != nil {
		t.Fatalf("tar next: %v", err)
	}
	if header.Name != "external/blob.bin" {
		t.Fatalf("unexpected tar entry name: %s", header.Name)
	}
	content, err := io.ReadAll(tr)
	if err != nil {
		t.Fatalf("read tar content: %v", err)
	}
	if !bytes.Equal(content, []byte{0x01, 0x02, 0x03, 0x04}) {
		t.Fatalf("unexpected tar content bytes: %v", content)
	}
}

func TestWebSocketEvents(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	server := httptest.NewServer(NewServer(store))
	defer server.Close()

	token := mustTestJWT(t, "dev-secret", "ws_websocket_events", "Worker1", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/workspaces/ws_websocket_events/fs/ws?token=" + token

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	writeResp := doRequest(t, NewServer(store), request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_websocket_events/fs/file?path=/external/Event.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ws_event_write",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# event",
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}

	var event map[string]any
	if err := wsjson.Read(ctx, conn, &event); err != nil {
		t.Fatalf("read websocket event failed: %v", err)
	}
	if event["type"] != "file.created" {
		t.Fatalf("expected file.created event, got %v", event["type"])
	}
	if event["path"] != "/external/Event.md" {
		t.Fatalf("unexpected event path: %v", event["path"])
	}
}

func TestIfMatchQuotedETagAccepted(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	token := mustTestJWT(t, "dev-secret", "ws_ifmatch", "Worker1", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

	createResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_ifmatch/fs/file?path=/notion/IfMatch.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ifmatch_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# v1",
		},
	})
	if createResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 create, got %d (%s)", createResp.Code, createResp.Body.String())
	}

	readResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_ifmatch/fs/file?path=/notion/IfMatch.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ifmatch_2",
		},
	})
	if readResp.Code != http.StatusOK {
		t.Fatalf("expected 200 read, got %d (%s)", readResp.Code, readResp.Body.String())
	}
	var file relayfile.File
	if err := json.NewDecoder(readResp.Body).Decode(&file); err != nil {
		t.Fatalf("decode read response: %v", err)
	}

	updateResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_ifmatch/fs/file?path=/notion/IfMatch.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ifmatch_3",
			"If-Match":         `"` + file.Revision + `"`,
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# v2",
		},
	})
	if updateResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 update with quoted If-Match, got %d (%s)", updateResp.Code, updateResp.Body.String())
	}

	readUpdated := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_ifmatch/fs/file?path=/notion/IfMatch.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ifmatch_4",
		},
	})
	if readUpdated.Code != http.StatusOK {
		t.Fatalf("expected 200 read updated, got %d (%s)", readUpdated.Code, readUpdated.Body.String())
	}
	var updated relayfile.File
	if err := json.NewDecoder(readUpdated.Body).Decode(&updated); err != nil {
		t.Fatalf("decode updated response: %v", err)
	}

	deleteResp := doRequest(t, server, request{
		method: http.MethodDelete,
		path:   "/v1/workspaces/ws_ifmatch/fs/file?path=/notion/IfMatch.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ifmatch_5",
			"If-Match":         `W/"` + updated.Revision + `"`,
		},
	})
	if deleteResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 delete with weak quoted If-Match, got %d (%s)", deleteResp.Code, deleteResp.Body.String())
	}
}

func TestTreeEndpointHonorsDepth(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	token := mustTestJWT(t, "dev-secret", "ws_tree_api", "Worker1", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

	writes := []request{
		{
			method: http.MethodPut,
			path:   "/v1/workspaces/ws_tree_api/fs/file?path=/notion/Engineering/Auth.md",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_tree_api_1",
				"If-Match":         "0",
			},
			body: map[string]any{
				"contentType": "text/markdown",
				"content":     "# auth",
			},
		},
		{
			method: http.MethodPut,
			path:   "/v1/workspaces/ws_tree_api/fs/file?path=/notion/Engineering/Security/Policy.md",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_tree_api_2",
				"If-Match":         "0",
			},
			body: map[string]any{
				"contentType": "text/markdown",
				"content":     "# policy",
			},
		},
		{
			method: http.MethodPut,
			path:   "/v1/workspaces/ws_tree_api/fs/file?path=/notion/Product/Roadmap.md",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_tree_api_3",
				"If-Match":         "0",
			},
			body: map[string]any{
				"contentType": "text/markdown",
				"content":     "# roadmap",
			},
		},
	}
	for _, writeReq := range writes {
		resp := doRequest(t, server, writeReq)
		if resp.Code != http.StatusAccepted {
			t.Fatalf("expected 202 write for %s, got %d (%s)", writeReq.path, resp.Code, resp.Body.String())
		}
	}

	depth1Resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_tree_api/fs/tree?path=/notion&depth=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_tree_api_4",
		},
	})
	if depth1Resp.Code != http.StatusOK {
		t.Fatalf("expected 200 depth=1 tree, got %d (%s)", depth1Resp.Code, depth1Resp.Body.String())
	}
	var depth1 relayfile.TreeResponse
	if err := json.NewDecoder(depth1Resp.Body).Decode(&depth1); err != nil {
		t.Fatalf("decode depth=1 tree response: %v", err)
	}
	if len(depth1.Entries) != 2 {
		t.Fatalf("expected 2 depth-1 entries, got %d", len(depth1.Entries))
	}
	if depth1.Entries[0].Path != "/notion/Engineering" || depth1.Entries[0].Type != "dir" {
		t.Fatalf("unexpected first depth-1 entry: %+v", depth1.Entries[0])
	}
	if depth1.Entries[1].Path != "/notion/Product" || depth1.Entries[1].Type != "dir" {
		t.Fatalf("unexpected second depth-1 entry: %+v", depth1.Entries[1])
	}

	depth2Resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_tree_api/fs/tree?path=/notion&depth=2",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_tree_api_5",
		},
	})
	if depth2Resp.Code != http.StatusOK {
		t.Fatalf("expected 200 depth=2 tree, got %d (%s)", depth2Resp.Code, depth2Resp.Body.String())
	}
	var depth2 relayfile.TreeResponse
	if err := json.NewDecoder(depth2Resp.Body).Decode(&depth2); err != nil {
		t.Fatalf("decode depth=2 tree response: %v", err)
	}
	expected := map[string]string{
		"/notion/Engineering":          "dir",
		"/notion/Engineering/Auth.md":  "file",
		"/notion/Engineering/Security": "dir",
		"/notion/Product":              "dir",
		"/notion/Product/Roadmap.md":   "file",
	}
	if len(depth2.Entries) != len(expected) {
		t.Fatalf("expected %d depth-2 entries, got %d", len(expected), len(depth2.Entries))
	}
	for _, entry := range depth2.Entries {
		expectedType, ok := expected[entry.Path]
		if !ok {
			t.Fatalf("unexpected depth-2 entry: %+v", entry)
		}
		if expectedType != entry.Type {
			t.Fatalf("expected %s to be %s, got %s", entry.Path, expectedType, entry.Type)
		}
	}
}

func TestTreeEndpointPaginatesBoundedEntries(t *testing.T) {
	store := relayfile.NewStore()
	t.Cleanup(store.Close)
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_tree_api_paged", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))

	for index := 0; index < 1002; index++ {
		path := fmt.Sprintf("/notion/Paged/File%04d.md", index)
		if _, err := store.WriteFile(relayfile.WriteRequest{
			WorkspaceID:   "ws_tree_api_paged",
			Path:          path,
			IfMatch:       "0",
			ContentType:   "text/markdown",
			Content:       "# paged",
			CorrelationID: fmt.Sprintf("corr_tree_api_paged_%04d", index),
		}); err != nil {
			t.Fatalf("write failed for %s: %v", path, err)
		}
	}

	pageOneResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_tree_api_paged/fs/tree?path=/notion/Paged&depth=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_tree_api_paged_read_1",
		},
	})
	if pageOneResp.Code != http.StatusOK {
		t.Fatalf("expected 200 page-one tree, got %d (%s)", pageOneResp.Code, pageOneResp.Body.String())
	}
	var pageOne relayfile.TreeResponse
	if err := json.NewDecoder(pageOneResp.Body).Decode(&pageOne); err != nil {
		t.Fatalf("decode page-one tree response: %v", err)
	}
	if len(pageOne.Entries) != 1000 {
		t.Fatalf("expected 1000 page-one entries, got %d", len(pageOne.Entries))
	}
	if pageOne.TotalFiles != 1002 {
		t.Fatalf("page-one totalFiles = %d, want 1002", pageOne.TotalFiles)
	}
	if pageOne.NextCursor == nil || *pageOne.NextCursor != "/notion/Paged/File0999.md" {
		t.Fatalf("unexpected page-one next cursor: %v", pageOne.NextCursor)
	}

	pageTwoResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_tree_api_paged/fs/tree?path=/notion/Paged&depth=1&cursor=" + url.QueryEscape(*pageOne.NextCursor),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_tree_api_paged_read_2",
		},
	})
	if pageTwoResp.Code != http.StatusOK {
		t.Fatalf("expected 200 page-two tree, got %d (%s)", pageTwoResp.Code, pageTwoResp.Body.String())
	}
	var pageTwo relayfile.TreeResponse
	if err := json.NewDecoder(pageTwoResp.Body).Decode(&pageTwo); err != nil {
		t.Fatalf("decode page-two tree response: %v", err)
	}
	if len(pageTwo.Entries) != 2 {
		t.Fatalf("expected 2 page-two entries, got %d", len(pageTwo.Entries))
	}
	if pageTwo.TotalFiles != 1002 {
		t.Fatalf("page-two totalFiles = %d, want stable total 1002", pageTwo.TotalFiles)
	}
	if pageTwo.NextCursor != nil {
		t.Fatalf("expected nil page-two next cursor, got %q", *pageTwo.NextCursor)
	}
}

func TestCollectionEndpointsDoNotExpandExactPathScopes(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	server := NewServer(store)
	workspaceID := "ws_collection_exact_scope"
	for index, seed := range []struct {
		path        string
		content     string
		permissions []string
	}{
		{path: "/private/Plain.md", content: "plain secret"},
		{path: "/private/Public.md", content: "public secret", permissions: []string{"public"}},
		{path: "/private/Tagged.md", content: "tagged secret", permissions: []string{"role:finance"}},
	} {
		if _, err := store.WriteFile(relayfile.WriteRequest{
			WorkspaceID: workspaceID, Path: seed.path, IfMatch: "0", ContentType: "text/markdown",
			Content: seed.content, Semantics: relayfile.FileSemantics{Permissions: seed.permissions},
			CorrelationID: fmt.Sprintf("corr_collection_exact_seed_%d", index),
		}); err != nil {
			t.Fatalf("seed write failed for %s: %v", seed.path, err)
		}
	}
	fork, err := store.CreateFork(workspaceID, "proposal-collection-exact-scope", 3600)
	if err != nil {
		t.Fatalf("create fork: %v", err)
	}

	for _, scopePath := range []string{"/", "/private"} {
		scopePath := scopePath
		t.Run(scopePath, func(t *testing.T) {
			token := mustTestJWT(t, "dev-secret", workspaceID, "ExactScope", []string{"relayfile:fs:read:" + scopePath}, time.Now().Add(time.Hour))
			requestPath := url.QueryEscape(scopePath)
			for _, forkQuery := range []string{"", "&forkId=" + url.QueryEscape(fork.ForkID)} {
				for _, endpoint := range []string{"tree", "query"} {
					resp := doRequest(t, server, request{
						method: http.MethodGet,
						path:   "/v1/workspaces/" + workspaceID + "/fs/" + endpoint + "?path=" + requestPath + forkQuery,
						headers: map[string]string{
							"Authorization":    "Bearer " + token,
							"X-Correlation-Id": "corr_collection_exact_" + endpoint,
						},
					})
					if resp.Code != http.StatusOK {
						t.Fatalf("expected %s%s 200, got %d (%s)", endpoint, forkQuery, resp.Code, resp.Body.String())
					}
					if endpoint == "tree" {
						var payload relayfile.TreeResponse
						if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
							t.Fatalf("decode tree response: %v", err)
						}
						if len(payload.Entries) != 0 || payload.TotalFiles != 0 || payload.NextCursor != nil {
							t.Fatalf("exact scope exposed descendant tree state: %+v", payload)
						}
						continue
					}
					var payload relayfile.FileQueryResponse
					if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
						t.Fatalf("decode query response: %v", err)
					}
					if len(payload.Items) != 0 || payload.NextCursor != nil {
						t.Fatalf("exact scope exposed descendant query state: %+v", payload)
					}
				}
			}

			for _, format := range []string{"json", "tar"} {
				resp := doRequest(t, server, request{
					method: http.MethodGet,
					path:   "/v1/workspaces/" + workspaceID + "/fs/export?format=" + format + "&path=" + requestPath,
					headers: map[string]string{
						"Authorization":    "Bearer " + token,
						"X-Correlation-Id": "corr_collection_exact_export_" + format,
					},
				})
				if resp.Code != http.StatusOK {
					t.Fatalf("expected %s export 200, got %d (%s)", format, resp.Code, resp.Body.String())
				}
				if strings.Contains(resp.Body.String(), "secret") || strings.Contains(resp.Body.String(), "/private/") {
					t.Fatalf("exact scope exposed descendant %s export bytes", format)
				}
			}
		})
	}
}

func TestTreePaginationUsesOnlyACLVisibleCursors(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	server := NewServer(store)
	workspaceID := "ws_tree_acl_cursor"
	token := mustTestJWT(t, "dev-secret", workspaceID, "Limited", []string{"fs:read"}, time.Now().Add(time.Hour))

	for index := 0; index < 1002; index++ {
		permissions := []string{"scope:finance"}
		if index == 1001 {
			permissions = nil
		}
		path := fmt.Sprintf("/private/File%04d.md", index)
		if _, err := store.WriteFile(relayfile.WriteRequest{
			WorkspaceID: workspaceID, Path: path, IfMatch: "0", ContentType: "text/markdown",
			Content: "classified", Semantics: relayfile.FileSemantics{Permissions: permissions},
			CorrelationID: fmt.Sprintf("corr_tree_acl_cursor_%04d", index),
		}); err != nil {
			t.Fatalf("write failed for %s: %v", path, err)
		}
	}
	fork, err := store.CreateFork(workspaceID, "proposal-tree-acl-cursor", 3600)
	if err != nil {
		t.Fatalf("create fork: %v", err)
	}

	for _, forkQuery := range []string{"", "&forkId=" + url.QueryEscape(fork.ForkID)} {
		resp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/" + workspaceID + "/fs/tree?path=/private&depth=1" + forkQuery,
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_tree_acl_cursor_read",
			},
		})
		if resp.Code != http.StatusOK {
			t.Fatalf("expected tree%s 200, got %d (%s)", forkQuery, resp.Code, resp.Body.String())
		}
		var payload relayfile.TreeResponse
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatalf("decode tree response: %v", err)
		}
		if len(payload.Entries) != 1 || payload.Entries[0].Path != "/private/File1001.md" {
			t.Fatalf("expected only the visible tail entry, got %+v", payload.Entries)
		}
		if payload.TotalFiles != 1 || payload.NextCursor != nil {
			t.Fatalf("hidden tree page boundary leaked through totals/cursor: %+v", payload)
		}
	}
}

func TestTreePaginationFillsPagesAcrossHiddenBoundaries(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	server := NewServer(store)
	workspaceID := "ws_tree_acl_mixed_cursor"
	token := mustTestJWT(t, "dev-secret", workspaceID, "Limited", []string{"fs:read"}, time.Now().Add(time.Hour))

	for index := 0; index < 1002; index++ {
		var permissions []string
		if index == 999 {
			permissions = []string{"scope:finance"}
		}
		path := fmt.Sprintf("/mixed/File%04d.md", index)
		if _, err := store.WriteFile(relayfile.WriteRequest{
			WorkspaceID: workspaceID, Path: path, IfMatch: "0", ContentType: "text/markdown",
			Content: "mixed", Semantics: relayfile.FileSemantics{Permissions: permissions},
			CorrelationID: fmt.Sprintf("corr_tree_acl_mixed_%04d", index),
		}); err != nil {
			t.Fatalf("write failed for %s: %v", path, err)
		}
	}

	readPage := func(cursor string) relayfile.TreeResponse {
		t.Helper()
		requestPath := "/v1/workspaces/" + workspaceID + "/fs/tree?path=/mixed&depth=1"
		if cursor != "" {
			requestPath += "&cursor=" + url.QueryEscape(cursor)
		}
		resp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   requestPath,
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_tree_acl_mixed_read",
			},
		})
		if resp.Code != http.StatusOK {
			t.Fatalf("expected tree 200, got %d (%s)", resp.Code, resp.Body.String())
		}
		var payload relayfile.TreeResponse
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatalf("decode tree response: %v", err)
		}
		return payload
	}

	pageOne := readPage("")
	if len(pageOne.Entries) != 1000 || pageOne.TotalFiles != 1001 || pageOne.NextCursor == nil {
		t.Fatalf("unexpected mixed page one: entries=%d total=%d cursor=%v", len(pageOne.Entries), pageOne.TotalFiles, pageOne.NextCursor)
	}
	if *pageOne.NextCursor != "/mixed/File1000.md" {
		t.Fatalf("nextCursor must name the last visible entry, got %q", *pageOne.NextCursor)
	}
	for _, entry := range pageOne.Entries {
		if entry.Path == "/mixed/File0999.md" {
			t.Fatalf("hidden page-boundary entry was returned")
		}
	}
	pageTwo := readPage(*pageOne.NextCursor)
	if len(pageTwo.Entries) != 1 || pageTwo.Entries[0].Path != "/mixed/File1001.md" || pageTwo.NextCursor != nil {
		t.Fatalf("unexpected mixed page two: %+v", pageTwo)
	}
}

func TestQueryFilesEndpoint(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	token := mustTestJWT(t, "dev-secret", "ws_query_api", "Worker1", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

	writeResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_query_api/fs/file?path=/notion/Investments/Seed.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_query_api_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# seed",
			"semantics": map[string]any{
				"properties": map[string]any{
					"topic": "investments",
					"stage": "seed",
				},
				"relations":   []string{"page_cap_table"},
				"permissions": []string{"role:finance"},
				"comments":    []string{"comment_a"},
			},
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}

	fileResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_query_api/fs/file?path=/notion/Investments/Seed.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_query_api_2",
		},
	})
	if fileResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on read, got %d (%s)", fileResp.Code, fileResp.Body.String())
	}
	var file relayfile.File
	if err := json.NewDecoder(fileResp.Body).Decode(&file); err != nil {
		t.Fatalf("decode file response: %v", err)
	}
	if got := file.Semantics.Properties["topic"]; got != "investments" {
		t.Fatalf("expected topic semantic to round-trip, got %q", got)
	}

	queryResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_query_api/fs/query?path=/notion&property.topic=investments&relation=page_cap_table&permission=role:finance&comment=comment_a&limit=10",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_query_api_3",
		},
	})
	if queryResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on query, got %d (%s)", queryResp.Code, queryResp.Body.String())
	}
	var queryPayload relayfile.FileQueryResponse
	if err := json.NewDecoder(queryResp.Body).Decode(&queryPayload); err != nil {
		t.Fatalf("decode query response: %v", err)
	}
	if len(queryPayload.Items) != 1 {
		t.Fatalf("expected one query result, got %d", len(queryPayload.Items))
	}
	if queryPayload.Items[0].Path != "/notion/Investments/Seed.md" {
		t.Fatalf("unexpected query path: %s", queryPayload.Items[0].Path)
	}
	if queryPayload.Items[0].Properties["stage"] != "seed" {
		t.Fatalf("expected stage semantic, got %q", queryPayload.Items[0].Properties["stage"])
	}
}

func TestQueryFilesEnforcesPathScopedMountGrant(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	workspaceID := "ws_query_scope"
	if written, _, errs := store.BulkWrite(workspaceID, []relayfile.BulkWriteFile{
		{Path: "/allowed/A.md", ContentType: "text/markdown", Content: "# A"},
		{Path: "/secret/B.md", ContentType: "text/markdown", Content: "# B"},
	}); written != 2 || len(errs) != 0 {
		t.Fatalf("seed bulk write failed: written=%d errs=%+v", written, errs)
	}

	server := NewServer(store)
	scopedToken := mustTestJWT(t, "dev-secret", workspaceID, "MountSync", []string{
		"fs:read",
		"workspace:mount-sponsor:read:/allowed/**",
	}, time.Now().Add(time.Hour))
	fullToken := mustTestJWT(t, "dev-secret", workspaceID, "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))

	tests := []struct {
		name      string
		token     string
		path      string
		wantCode  int
		wantItems []string
	}{
		{
			name:      "path-scoped mount token queries inside subtree",
			token:     scopedToken,
			path:      "/v1/workspaces/" + workspaceID + "/fs/query?path=/allowed",
			wantCode:  http.StatusOK,
			wantItems: []string{"/allowed/A.md"},
		},
		{
			name:     "path-scoped mount token cannot query outside subtree",
			token:    scopedToken,
			path:     "/v1/workspaces/" + workspaceID + "/fs/query?path=/secret",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "path-scoped mount token cannot query whole workspace by omitting path",
			token:    scopedToken,
			path:     "/v1/workspaces/" + workspaceID + "/fs/query",
			wantCode: http.StatusForbidden,
		},
		{
			name:      "pure bare fs read token can still query whole workspace",
			token:     fullToken,
			path:      "/v1/workspaces/" + workspaceID + "/fs/query",
			wantCode:  http.StatusOK,
			wantItems: []string{"/allowed/A.md", "/secret/B.md"},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			resp := doRequest(t, server, request{
				method: http.MethodGet,
				path:   tt.path,
				headers: map[string]string{
					"Authorization":    "Bearer " + tt.token,
					"X-Correlation-Id": "corr_query_scope",
				},
			})
			if resp.Code != tt.wantCode {
				t.Fatalf("expected %d, got %d (%s)", tt.wantCode, resp.Code, resp.Body.String())
			}
			if tt.wantCode != http.StatusOK {
				return
			}

			var payload relayfile.FileQueryResponse
			if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
				t.Fatalf("decode query response: %v", err)
			}
			if len(payload.Items) != len(tt.wantItems) {
				t.Fatalf("expected %d query items, got %d: %+v", len(tt.wantItems), len(payload.Items), payload.Items)
			}
			for i, wantPath := range tt.wantItems {
				if payload.Items[i].Path != wantPath {
					t.Fatalf("expected query item %d path %q, got %q", i, wantPath, payload.Items[i].Path)
				}
			}
		})
	}
}

func TestTreeAndEventsEnforcePathScopedMountGrant(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)

	workspaceID := "ws_tree_events_scope"
	if written, _, errs := store.BulkWrite(workspaceID, []relayfile.BulkWriteFile{
		{Path: "/allowed/A.md", ContentType: "text/markdown", Content: "# A"},
		{Path: "/secret/B.md", ContentType: "text/markdown", Content: "# B"},
	}); written != 2 || len(errs) != 0 {
		t.Fatalf("seed bulk write failed: written=%d errs=%+v", written, errs)
	}

	server := NewServer(store)
	scopedToken := mustTestJWT(t, "dev-secret", workspaceID, "MountSync", []string{
		"fs:read",
		"workspace:mount-sponsor:read:/allowed/**",
	}, time.Now().Add(time.Hour))
	fullToken := mustTestJWT(t, "dev-secret", workspaceID, "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))

	tests := []struct {
		name     string
		token    string
		path     string
		wantCode int
	}{
		{
			name:     "path-scoped mount token can read tree inside subtree",
			token:    scopedToken,
			path:     "/v1/workspaces/" + workspaceID + "/fs/tree?path=/allowed",
			wantCode: http.StatusOK,
		},
		{
			name:     "path-scoped mount token cannot read tree outside subtree",
			token:    scopedToken,
			path:     "/v1/workspaces/" + workspaceID + "/fs/tree?path=/secret",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "path-scoped mount token cannot read whole tree by omitting path",
			token:    scopedToken,
			path:     "/v1/workspaces/" + workspaceID + "/fs/tree",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "path-scoped mount token cannot read whole event stream",
			token:    scopedToken,
			path:     "/v1/workspaces/" + workspaceID + "/fs/events?limit=10",
			wantCode: http.StatusForbidden,
		},
		{
			name:     "pure bare fs read token can still read whole event stream",
			token:    fullToken,
			path:     "/v1/workspaces/" + workspaceID + "/fs/events?limit=10",
			wantCode: http.StatusOK,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			resp := doRequest(t, server, request{
				method: http.MethodGet,
				path:   tt.path,
				headers: map[string]string{
					"Authorization":    "Bearer " + tt.token,
					"X-Correlation-Id": "corr_tree_events_scope",
				},
			})
			if resp.Code != tt.wantCode {
				t.Fatalf("expected %d, got %d (%s)", tt.wantCode, resp.Code, resp.Body.String())
			}
		})
	}
}

func TestFilePermissionPolicyScopeEnforced(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	ownerToken := mustTestJWT(t, "dev-secret", "ws_perm_scope", "Owner", []string{"fs:read", "fs:write", "finance"}, time.Now().Add(time.Hour))
	limitedToken := mustTestJWT(t, "dev-secret", "ws_perm_scope", "Limited", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

	writeResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_perm_scope/fs/file?path=/notion/Restricted.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + ownerToken,
			"X-Correlation-Id": "corr_perm_scope_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# restricted",
			"semantics": map[string]any{
				"permissions": []string{"scope:finance"},
			},
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on restricted write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}

	ownerRead := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_perm_scope/fs/file?path=/notion/Restricted.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + ownerToken,
			"X-Correlation-Id": "corr_perm_scope_2",
		},
	})
	if ownerRead.Code != http.StatusOK {
		t.Fatalf("expected owner read 200, got %d (%s)", ownerRead.Code, ownerRead.Body.String())
	}
	var restricted relayfile.File
	if err := json.NewDecoder(ownerRead.Body).Decode(&restricted); err != nil {
		t.Fatalf("decode owner read: %v", err)
	}

	limitedRead := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_perm_scope/fs/file?path=/notion/Restricted.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_perm_scope_3",
		},
	})
	if limitedRead.Code != http.StatusForbidden {
		t.Fatalf("expected limited read 403, got %d (%s)", limitedRead.Code, limitedRead.Body.String())
	}

	limitedWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_perm_scope/fs/file?path=/notion/Restricted.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_perm_scope_4",
			"If-Match":         restricted.Revision,
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# unauthorized",
		},
	})
	if limitedWrite.Code != http.StatusForbidden {
		t.Fatalf("expected limited write 403, got %d (%s)", limitedWrite.Code, limitedWrite.Body.String())
	}

	limitedDelete := doRequest(t, server, request{
		method: http.MethodDelete,
		path:   "/v1/workspaces/ws_perm_scope/fs/file?path=/notion/Restricted.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_perm_scope_5",
			"If-Match":         restricted.Revision,
		},
	})
	if limitedDelete.Code != http.StatusForbidden {
		t.Fatalf("expected limited delete 403, got %d (%s)", limitedDelete.Code, limitedDelete.Body.String())
	}

	limitedQuery := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_perm_scope/fs/query?path=/notion&limit=20",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_perm_scope_6",
		},
	})
	if limitedQuery.Code != http.StatusOK {
		t.Fatalf("expected limited query 200, got %d (%s)", limitedQuery.Code, limitedQuery.Body.String())
	}
	var limitedPayload relayfile.FileQueryResponse
	if err := json.NewDecoder(limitedQuery.Body).Decode(&limitedPayload); err != nil {
		t.Fatalf("decode limited query response: %v", err)
	}
	if len(limitedPayload.Items) != 0 {
		t.Fatalf("expected no query items for limited token, got %d", len(limitedPayload.Items))
	}
}

func TestTreeEndpointFiltersUnauthorizedFiles(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	ownerToken := mustTestJWT(t, "dev-secret", "ws_perm_tree", "Owner", []string{"fs:read", "fs:write", "finance"}, time.Now().Add(time.Hour))
	limitedToken := mustTestJWT(t, "dev-secret", "ws_perm_tree", "Limited", []string{"fs:read"}, time.Now().Add(time.Hour))

	restrictedWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_perm_tree/fs/file?path=/notion/private/Secret.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + ownerToken,
			"X-Correlation-Id": "corr_perm_tree_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# secret",
			"semantics": map[string]any{
				"permissions": []string{"scope:finance"},
			},
		},
	})
	if restrictedWrite.Code != http.StatusAccepted {
		t.Fatalf("expected restricted write 202, got %d (%s)", restrictedWrite.Code, restrictedWrite.Body.String())
	}

	publicWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_perm_tree/fs/file?path=/notion/public/Guide.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + ownerToken,
			"X-Correlation-Id": "corr_perm_tree_2",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# guide",
		},
	})
	if publicWrite.Code != http.StatusAccepted {
		t.Fatalf("expected public write 202, got %d (%s)", publicWrite.Code, publicWrite.Body.String())
	}

	treeResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_perm_tree/fs/tree?path=/notion&depth=3",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_perm_tree_3",
		},
	})
	if treeResp.Code != http.StatusOK {
		t.Fatalf("expected limited tree 200, got %d (%s)", treeResp.Code, treeResp.Body.String())
	}
	var tree relayfile.TreeResponse
	if err := json.NewDecoder(treeResp.Body).Decode(&tree); err != nil {
		t.Fatalf("decode limited tree response: %v", err)
	}
	paths := map[string]string{}
	for _, entry := range tree.Entries {
		paths[entry.Path] = entry.Type
	}
	if _, ok := paths["/notion/public/Guide.md"]; !ok {
		t.Fatalf("expected public file in tree, got %+v", tree.Entries)
	}
	if _, ok := paths["/notion/public"]; !ok {
		t.Fatalf("expected public dir in tree, got %+v", tree.Entries)
	}
	if _, ok := paths["/notion/private/Secret.md"]; ok {
		t.Fatalf("expected restricted file to be hidden from tree")
	}
	if _, ok := paths["/notion/private"]; ok {
		t.Fatalf("expected restricted dir to be hidden when no accessible descendants")
	}
	if tree.TotalFiles != 1 {
		t.Fatalf("permission-filtered totalFiles = %d, want 1 caller-visible file", tree.TotalFiles)
	}
}

func TestQueryRejectsExistingACLHiddenCursor(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	server := NewServer(store)
	workspaceID := "ws_query_acl_cursor"
	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: workspaceID, Path: "/docs/Hidden.md", IfMatch: "0", ContentType: "text/markdown",
		Content: "hidden", Semantics: relayfile.FileSemantics{Permissions: []string{"allow:agent:Finance"}}, CorrelationID: "corr_query_acl_hidden",
	}); err != nil {
		t.Fatalf("write hidden file: %v", err)
	}
	if _, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: workspaceID, Path: "/docs/Visible.md", IfMatch: "0", ContentType: "text/markdown",
		Content: "visible", CorrelationID: "corr_query_acl_visible",
	}); err != nil {
		t.Fatalf("write visible file: %v", err)
	}
	token := mustTestJWT(t, "dev-secret", workspaceID, "Limited", []string{"fs:read"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/" + workspaceID + "/fs/query?path=/docs&cursor=" + url.QueryEscape("/docs/Hidden.md"),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_query_acl_hidden_cursor",
		},
	})
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for ACL-hidden query cursor, got %d (%s)", resp.Code, resp.Body.String())
	}
	fork, err := store.CreateFork(workspaceID, "proposal-query-acl-cursor", 3600)
	if err != nil {
		t.Fatalf("create query ACL cursor fork: %v", err)
	}
	forkResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/" + workspaceID + "/fs/query?path=/docs&forkId=" + url.QueryEscape(fork.ForkID) + "&cursor=" + url.QueryEscape("/docs/Hidden.md"),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_query_acl_hidden_cursor_fork",
		},
	})
	if forkResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for ACL-hidden fork query cursor, got %d (%s)", forkResp.Code, forkResp.Body.String())
	}
}

func TestTreeEndpointAllowsDescendantScopedACL(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	workspaceID := "ws_tree_descendant"
	ownerToken := mustTestJWT(t, "dev-secret", workspaceID, "Owner", []string{"relayfile:fs:read:*", "relayfile:fs:write:*"}, time.Now().Add(time.Hour))
	limitedToken := mustTestJWT(t, "dev-secret", workspaceID, "Limited", []string{"relayfile:fs:read:/allowed/**"}, time.Now().Add(time.Hour))

	writeFileForTest(t, server, ownerToken, workspaceID, "/allowed/document.md", "0", "descendant", "corr_tree_descendant_file")
	writeFileForTest(t, server, ownerToken, workspaceID, "/allowed/sibling-secret.md", "0", "secret", "corr_tree_descendant_sibling")

	aclWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/allowed/.relayfile.acl",
		headers: map[string]string{
			"Authorization":    "Bearer " + ownerToken,
			"X-Correlation-Id": "corr_tree_descendant_acl",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/plain",
			"content":     "marker",
			"semantics": map[string]any{
				"permissions": []string{"allow:scope:relayfile:fs:read:/allowed/document.md"},
			},
		},
	})
	if aclWrite.Code != http.StatusAccepted {
		t.Fatalf("expected ACL marker write 202, got %d (%s)", aclWrite.Code, aclWrite.Body.String())
	}

	rootACLWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/.relayfile.acl",
		headers: map[string]string{
			"Authorization":    "Bearer " + ownerToken,
			"X-Correlation-Id": "corr_tree_descendant_root_acl",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/plain",
			"content":     "unrelated root policy",
			"semantics": map[string]any{
				"permissions": []string{"allow:agent:Unrelated"},
			},
		},
	})
	if rootACLWrite.Code != http.StatusAccepted {
		t.Fatalf("expected root ACL marker write 202, got %d (%s)", rootACLWrite.Code, rootACLWrite.Body.String())
	}

	treeResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/" + workspaceID + "/fs/tree?path=/allowed",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_tree_descendant",
		},
	})
	if treeResp.Code != http.StatusOK {
		t.Fatalf("expected tree 200 for descendant ACL, got %d (%s)", treeResp.Code, treeResp.Body.String())
	}
	var tree relayfile.TreeResponse
	if err := json.NewDecoder(treeResp.Body).Decode(&tree); err != nil {
		t.Fatalf("decode tree response: %v", err)
	}
	found := false
	for _, entry := range tree.Entries {
		if entry.Path == "/allowed/document.md" {
			found = true
		}
		if entry.Path == "/allowed/sibling-secret.md" {
			t.Fatalf("expected sibling denied by descendant ACL to be hidden, got %+v", tree.Entries)
		}
	}
	if !found {
		t.Fatalf("expected descendant file in tree entries, got %+v", tree.Entries)
	}

	siblingRead := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/allowed/sibling-secret.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_tree_descendant_sibling_read",
		},
	})
	if siblingRead.Code != http.StatusForbidden {
		t.Fatalf("expected direct sibling read 403, got %d (%s)", siblingRead.Code, siblingRead.Body.String())
	}
}

func TestFilePermissionPolicyDenyOverridesAllowAndPublic(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	ownerToken := mustTestJWT(t, "dev-secret", "ws_perm_deny", "Owner", []string{"fs:read", "fs:write", "finance"}, time.Now().Add(time.Hour))
	limitedToken := mustTestJWT(t, "dev-secret", "ws_perm_deny", "Limited", []string{"fs:read", "fs:write", "finance"}, time.Now().Add(time.Hour))

	writeResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_perm_deny/fs/file?path=/notion/Deny.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + ownerToken,
			"X-Correlation-Id": "corr_perm_deny_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# deny",
			"semantics": map[string]any{
				"permissions": []string{"public", "scope:finance", "deny:agent:Limited"},
			},
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on deny file write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}

	ownerRead := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_perm_deny/fs/file?path=/notion/Deny.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + ownerToken,
			"X-Correlation-Id": "corr_perm_deny_2",
		},
	})
	if ownerRead.Code != http.StatusOK {
		t.Fatalf("expected owner read 200, got %d (%s)", ownerRead.Code, ownerRead.Body.String())
	}

	limitedRead := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_perm_deny/fs/file?path=/notion/Deny.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_perm_deny_3",
		},
	})
	if limitedRead.Code != http.StatusForbidden {
		t.Fatalf("expected deny override 403, got %d (%s)", limitedRead.Code, limitedRead.Body.String())
	}
}

func TestFilePermissionPolicyInheritanceFromAclMarker(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	financeToken := mustTestJWT(t, "dev-secret", "ws_perm_inherit", "FinanceAgent", []string{"fs:read", "fs:write", "finance"}, time.Now().Add(time.Hour))
	limitedToken := mustTestJWT(t, "dev-secret", "ws_perm_inherit", "Limited", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))

	aclWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_perm_inherit/fs/file?path=/notion/private/.relayfile.acl",
		headers: map[string]string{
			"Authorization":    "Bearer " + financeToken,
			"X-Correlation-Id": "corr_perm_inherit_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/plain",
			"content":     "acl marker",
			"semantics": map[string]any{
				"permissions": []string{"scope:finance"},
			},
		},
	})
	if aclWrite.Code != http.StatusAccepted {
		t.Fatalf("expected acl marker write 202, got %d (%s)", aclWrite.Code, aclWrite.Body.String())
	}

	childWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_perm_inherit/fs/file?path=/notion/private/Inherited.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + financeToken,
			"X-Correlation-Id": "corr_perm_inherit_2",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# inherited",
		},
	})
	if childWrite.Code != http.StatusAccepted {
		t.Fatalf("expected child write 202, got %d (%s)", childWrite.Code, childWrite.Body.String())
	}

	limitedRead := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_perm_inherit/fs/file?path=/notion/private/Inherited.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_perm_inherit_3",
		},
	})
	if limitedRead.Code != http.StatusForbidden {
		t.Fatalf("expected inherited policy to deny read, got %d (%s)", limitedRead.Code, limitedRead.Body.String())
	}

	financeRead := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_perm_inherit/fs/file?path=/notion/private/Inherited.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + financeToken,
			"X-Correlation-Id": "corr_perm_inherit_4",
		},
	})
	if financeRead.Code != http.StatusOK {
		t.Fatalf("expected finance read 200, got %d (%s)", financeRead.Code, financeRead.Body.String())
	}

	limitedQuery := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_perm_inherit/fs/query?path=/notion/private&permission=scope:finance&limit=20",
		headers: map[string]string{
			"Authorization":    "Bearer " + limitedToken,
			"X-Correlation-Id": "corr_perm_inherit_5",
		},
	})
	if limitedQuery.Code != http.StatusOK {
		t.Fatalf("expected limited query 200, got %d (%s)", limitedQuery.Code, limitedQuery.Body.String())
	}
	var limitedPayload relayfile.FileQueryResponse
	if err := json.NewDecoder(limitedQuery.Body).Decode(&limitedPayload); err != nil {
		t.Fatalf("decode limited inherited query: %v", err)
	}
	if len(limitedPayload.Items) != 0 {
		t.Fatalf("expected no inherited query results for limited agent, got %d", len(limitedPayload.Items))
	}

	financeQuery := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_perm_inherit/fs/query?path=/notion/private&permission=scope:finance&limit=20",
		headers: map[string]string{
			"Authorization":    "Bearer " + financeToken,
			"X-Correlation-Id": "corr_perm_inherit_6",
		},
	})
	if financeQuery.Code != http.StatusOK {
		t.Fatalf("expected finance query 200, got %d (%s)", financeQuery.Code, financeQuery.Body.String())
	}
	var financePayload relayfile.FileQueryResponse
	if err := json.NewDecoder(financeQuery.Body).Decode(&financePayload); err != nil {
		t.Fatalf("decode finance inherited query: %v", err)
	}
	if len(financePayload.Items) != 2 {
		t.Fatalf("expected marker + child for finance query, got %d", len(financePayload.Items))
	}
}

func TestFilePermissionPolicyPathOverridesWithRelayAuthScopes(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	workspaceID := "ws_perm_path_overrides"
	token := mustTestJWT(
		t,
		"dev-secret",
		workspaceID,
		"relayfile-local",
		[]string{"relayfile:fs:read:*", "relayfile:fs:write:*"},
		time.Now().Add(time.Hour),
	)

	allowed := writeFileForTest(t, server, token, workspaceID, "/allowed/document.md", "0", "allowed", "corr_perm_path_1")
	protected := writeFileForTest(t, server, token, workspaceID, "/protected/document.md", "0", "protected", "corr_perm_path_2")
	ignored := writeFileForTest(t, server, token, workspaceID, "/ignored/document.md", "0", "ignored", "corr_perm_path_3")

	aclWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/.relayfile.acl",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_perm_path_4",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/plain",
			"content":     "# Managed by workspace API\n",
			"semantics": map[string]any{
				"permissions": []string{
					"allow:scope:fs:read",
					"allow:scope:fs:write",
					"deny:scope:relayfile:fs:write:/protected/*",
					"deny:scope:relayfile:fs:read:/ignored/*",
					"deny:scope:relayfile:fs:write:/ignored/*",
				},
			},
		},
	})
	if aclWrite.Code != http.StatusAccepted {
		t.Fatalf("expected ACL marker write 202, got %d (%s)", aclWrite.Code, aclWrite.Body.String())
	}

	protectedRead := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/protected/document.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_perm_path_5",
		},
	})
	if protectedRead.Code != http.StatusOK {
		t.Fatalf("expected readonly path read 200, got %d (%s)", protectedRead.Code, protectedRead.Body.String())
	}

	protectedWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/protected/document.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_perm_path_6",
			"If-Match":         protected.TargetRevision,
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "must stay protected",
		},
	})
	if protectedWrite.Code != http.StatusForbidden {
		t.Fatalf("expected readonly path write 403, got %d (%s)", protectedWrite.Code, protectedWrite.Body.String())
	}

	relativeProtectedWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=protected/document.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_perm_relative_2",
			"If-Match":         protected.TargetRevision,
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "still protected",
		},
	})
	if relativeProtectedWrite.Code != http.StatusForbidden {
		t.Fatalf("expected normalized relative write 403, got %d (%s)", relativeProtectedWrite.Code, relativeProtectedWrite.Body.String())
	}

	ignoredRead := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/ignored/document.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_perm_path_7",
		},
	})
	if ignoredRead.Code != http.StatusForbidden {
		t.Fatalf("expected ignored path read 403, got %d (%s)", ignoredRead.Code, ignoredRead.Body.String())
	}

	ignoredWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/ignored/document.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_perm_path_8",
			"If-Match":         ignored.TargetRevision,
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "must stay ignored",
		},
	})
	if ignoredWrite.Code != http.StatusForbidden {
		t.Fatalf("expected ignored path write 403, got %d (%s)", ignoredWrite.Code, ignoredWrite.Body.String())
	}

	updated := writeFileForTest(
		t,
		server,
		token,
		workspaceID,
		"/allowed/document.md",
		allowed.TargetRevision,
		"updated",
		"corr_perm_path_9",
	)
	if updated.TargetRevision == allowed.TargetRevision {
		t.Fatalf("expected allowed path write to advance revision")
	}
}

func TestCloudProducerScopeShape(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	workspaceID := "ws_cloud_scope_shape"
	ownerToken := mustTestJWT(t, "dev-secret", workspaceID, "Owner", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))
	workerToken := mustTestJWT(t, "dev-secret", workspaceID, "Worker", []string{"relayfile:fs:read:*", "relayfile:fs:write:*"}, time.Now().Add(time.Hour))

	writeFileForTest(t, server, ownerToken, workspaceID, "/protected/Document.md", "0", "protected", "corr_cloud_scope_protected")
	writeFileForTest(t, server, ownerToken, workspaceID, "/secret/Doc.md", "0", "secret", "corr_cloud_scope_secret")
	writeFileForTest(t, server, ownerToken, workspaceID, "/public/Doc.md", "0", "public", "corr_cloud_scope_public")

	markerResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=/.relayfile.acl",
		headers: map[string]string{
			"Authorization":    "Bearer " + ownerToken,
			"X-Correlation-Id": "corr_cloud_scope_acl",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/plain",
			"content":     "cloud marker",
			"semantics": map[string]any{
				"permissions": []string{
					"allow:scope:workspace:relayfile-local:read:*",
					"allow:scope:workspace:relayfile-local:write:*",
					"deny:scope:relayfile:fs:write:/protected/*",
					"deny:scope:relayfile:fs:read:/secret/*",
					"deny:scope:relayfile:fs:write:/secret/*",
				},
			},
		},
	})
	if markerResp.Code != http.StatusAccepted {
		t.Fatalf("expected ACL marker 202, got %d (%s)", markerResp.Code, markerResp.Body.String())
	}

	for _, tt := range []struct {
		name       string
		path       string
		method     string
		wantStatus int
	}{
		{"protected read", "/protected/Document.md", http.MethodGet, http.StatusOK},
		{"protected write", "/protected/Document.md", http.MethodPut, http.StatusForbidden},
		{"secret read", "/secret/Doc.md", http.MethodGet, http.StatusForbidden},
		{"secret write", "/secret/Doc.md", http.MethodPut, http.StatusForbidden},
		{"public read", "/public/Doc.md", http.MethodGet, http.StatusOK},
	} {
		req := request{
			method: tt.method,
			path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=" + tt.path,
			headers: map[string]string{
				"Authorization":    "Bearer " + workerToken,
				"X-Correlation-Id": "corr_cloud_scope_" + tt.name,
			},
		}
		if tt.method == http.MethodPut {
			req.headers["If-Match"] = "0"
			req.body = map[string]any{"contentType": "text/markdown", "content": "test"}
		}
		resp := doRequest(t, server, req)
		if resp.Code != tt.wantStatus {
			t.Fatalf("%s: expected %d, got %d (%s)", tt.name, tt.wantStatus, resp.Code, resp.Body.String())
		}
	}
}

func TestOpsListProviderFilterEndpoint(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		Adapters: []relayfile.ProviderAdapter{
			serverStaticAdapter{
				provider: "custom",
				actions: []relayfile.ApplyAction{
					{
						Type:             relayfile.ActionFileUpsert,
						Path:             "/custom/OpsProvider.md",
						Content:          "# custom",
						ContentType:      "text/markdown",
						ProviderObjectID: "custom_ops_provider_1",
					},
				},
			},
		},
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	ingestEnvelope := map[string]any{
		"envelopeId":    "env_ops_provider_api_1",
		"workspaceId":   "ws_ops_provider_api",
		"provider":      "custom",
		"deliveryId":    "delivery_ops_provider_api_1",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339Nano),
		"payload":       map[string]any{"type": "custom.upsert"},
		"correlationId": "corr_ops_provider_api_1",
	}
	body, err := json.Marshal(ingestEnvelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(body))
	ingest := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_ops_provider_api_1",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: body,
	})
	if ingest.Code != http.StatusAccepted {
		t.Fatalf("expected 202 custom ingest, got %d (%s)", ingest.Code, ingest.Body.String())
	}

	token := mustTestJWT(t, "dev-secret", "ws_ops_provider_api", "Worker1", []string{"fs:read", "fs:write", "ops:read"}, time.Now().Add(time.Hour))
	var customFile relayfile.File
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		readResp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_ops_provider_api/fs/file?path=/custom/OpsProvider.md",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_ops_provider_api_2",
			},
		})
		if readResp.Code == http.StatusOK {
			if err := json.NewDecoder(readResp.Body).Decode(&customFile); err != nil {
				t.Fatalf("decode custom file: %v", err)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if customFile.Revision == "" {
		t.Fatalf("expected custom file to be available before provider filter test")
	}

	customWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_ops_provider_api/fs/file?path=/custom/OpsProvider.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ops_provider_api_3",
			"If-Match":         customFile.Revision,
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# custom updated",
		},
	})
	if customWrite.Code != http.StatusAccepted {
		t.Fatalf("expected custom write accepted, got %d (%s)", customWrite.Code, customWrite.Body.String())
	}

	notionWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_ops_provider_api/fs/file?path=/notion/OpsProvider.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ops_provider_api_4",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# notion",
		},
	})
	if notionWrite.Code != http.StatusAccepted {
		t.Fatalf("expected notion write accepted, got %d (%s)", notionWrite.Code, notionWrite.Body.String())
	}

	customOps := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_ops_provider_api/ops?provider=custom&limit=20",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ops_provider_api_5",
		},
	})
	if customOps.Code != http.StatusOK {
		t.Fatalf("expected custom provider ops list 200, got %d (%s)", customOps.Code, customOps.Body.String())
	}
	var customFeed relayfile.OperationFeed
	if err := json.NewDecoder(customOps.Body).Decode(&customFeed); err != nil {
		t.Fatalf("decode custom provider feed: %v", err)
	}
	if len(customFeed.Items) == 0 {
		t.Fatalf("expected provider-filtered custom ops to be non-empty")
	}
	for _, item := range customFeed.Items {
		if item.Provider != "custom" {
			t.Fatalf("expected only custom provider ops, got %s", item.Provider)
		}
	}

	customOpsMixedCase := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_ops_provider_api/ops?provider=CuStOm&limit=20",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ops_provider_api_5b",
		},
	})
	if customOpsMixedCase.Code != http.StatusOK {
		t.Fatalf("expected mixed-case custom provider ops list 200, got %d (%s)", customOpsMixedCase.Code, customOpsMixedCase.Body.String())
	}
	var customMixedFeed relayfile.OperationFeed
	if err := json.NewDecoder(customOpsMixedCase.Body).Decode(&customMixedFeed); err != nil {
		t.Fatalf("decode mixed-case custom provider feed: %v", err)
	}
	if len(customMixedFeed.Items) == 0 {
		t.Fatalf("expected mixed-case provider-filtered custom ops to be non-empty")
	}
	for _, item := range customMixedFeed.Items {
		if item.Provider != "custom" {
			t.Fatalf("expected only custom provider ops for mixed-case filter, got %s", item.Provider)
		}
	}

	notionOps := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_ops_provider_api/ops?provider=notion&limit=20",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ops_provider_api_6",
		},
	})
	if notionOps.Code != http.StatusOK {
		t.Fatalf("expected notion provider ops list 200, got %d (%s)", notionOps.Code, notionOps.Body.String())
	}
	var notionFeed relayfile.OperationFeed
	if err := json.NewDecoder(notionOps.Body).Decode(&notionFeed); err != nil {
		t.Fatalf("decode notion provider feed: %v", err)
	}
	if len(notionFeed.Items) == 0 {
		t.Fatalf("expected provider-filtered notion ops to be non-empty")
	}
	for _, item := range notionFeed.Items {
		if item.Provider != "notion" {
			t.Fatalf("expected only notion provider ops, got %s", item.Provider)
		}
	}
}

// eventIDOrdinal extracts the numeric suffix from an "evt_N" event id.
// Used by ordering assertions that must tolerate concurrent event
// emission (digest regeneration, background writebacks) between
// adjacent /fs/events calls.
func eventIDOrdinal(t *testing.T, id string) int {
	t.Helper()
	n, err := strconv.Atoi(strings.TrimPrefix(id, "evt_"))
	if err != nil {
		t.Fatalf("unexpected event id shape %q: %v", id, err)
	}
	return n
}

func TestEventsAndSyncStatus(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	token := mustTestJWT(t, "dev-secret", "ws_2", "Worker1", []string{"fs:read", "fs:write", "ops:read", "sync:read"}, time.Now().Add(time.Hour))

	_ = doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_2/fs/file?path=/notion/Product/Roadmap.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_evt_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# roadmap",
		},
	})
	_ = doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_2/fs/file?path=/custom/Product/Notes.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_evt_1b",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# notes",
		},
	})

	eventsResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_2/fs/events?limit=10",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_evt_2",
		},
	})
	if eventsResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on events, got %d (%s)", eventsResp.Code, eventsResp.Body.String())
	}
	var feed relayfile.EventFeed
	if err := json.NewDecoder(eventsResp.Body).Decode(&feed); err != nil {
		t.Fatalf("decode events response: %v", err)
	}
	if len(feed.Events) == 0 {
		t.Fatalf("expected events to be present")
	}

	filteredEventsResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_2/fs/events?provider=custom&limit=10",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_evt_2b",
		},
	})
	if filteredEventsResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on provider-filtered events, got %d (%s)", filteredEventsResp.Code, filteredEventsResp.Body.String())
	}
	var filteredFeed relayfile.EventFeed
	if err := json.NewDecoder(filteredEventsResp.Body).Decode(&filteredFeed); err != nil {
		t.Fatalf("decode filtered events response: %v", err)
	}
	if len(filteredFeed.Events) == 0 {
		t.Fatalf("expected custom provider events to be present")
	}
	for _, event := range filteredFeed.Events {
		if event.Provider != "custom" {
			t.Fatalf("expected only custom provider events, got provider=%q path=%q type=%q", event.Provider, event.Path, event.Type)
		}
	}

	// direction=desc&limit=1 must return the NEWEST event, not the oldest
	// (and crucially must not silently ignore the direction param — see
	// review feedback on PR #196 / cloud#926).
	descResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_2/fs/events?direction=desc&limit=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_evt_desc",
		},
	})
	if descResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on direction=desc, got %d (%s)", descResp.Code, descResp.Body.String())
	}
	var descFeed relayfile.EventFeed
	if err := json.NewDecoder(descResp.Body).Decode(&descFeed); err != nil {
		t.Fatalf("decode desc events response: %v", err)
	}
	if len(descFeed.Events) != 1 {
		t.Fatalf("expected 1 event for desc&limit=1, got %d", len(descFeed.Events))
	}
	// Race-tolerant assertion: desc must return an event whose numeric id
	// is >= the asc tail's id. Strict equality races with any background
	// activity (e.g. digest regeneration) that emits an event between the
	// asc and desc calls. The bug we care about — server silently ignoring
	// direction and returning the OLDEST event — would give a desc id of
	// 1 and fail this check loudly.
	if len(feed.Events) > 0 {
		ascTail := eventIDOrdinal(t, feed.Events[len(feed.Events)-1].EventID)
		descHead := eventIDOrdinal(t, descFeed.Events[0].EventID)
		if descHead < ascTail {
			t.Fatalf("desc&limit=1 must return newest-or-later event (id >= %d), got %d (%q)",
				ascTail, descHead, descFeed.Events[0].EventID)
		}
	}

	badDirResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_2/fs/events?direction=sideways&limit=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_evt_bad_dir",
		},
	})
	if badDirResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown direction, got %d (%s)", badDirResp.Code, badDirResp.Body.String())
	}

	// Descending pagination must respect cursor: a follow-up call using
	// the previous page's NextCursor walks one page older, never repeats
	// the newest page. CodeRabbit caught the original GetEventsTail
	// signature omitting cursor entirely — guard against regressing back
	// to that.
	descPage1 := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_2/fs/events?direction=desc&limit=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_evt_desc_p1",
		},
	})
	if descPage1.Code != http.StatusOK {
		t.Fatalf("desc page1: expected 200, got %d (%s)", descPage1.Code, descPage1.Body.String())
	}
	var descPage1Feed relayfile.EventFeed
	if err := json.NewDecoder(descPage1.Body).Decode(&descPage1Feed); err != nil {
		t.Fatalf("decode desc page1: %v", err)
	}
	if len(descPage1Feed.Events) != 1 || descPage1Feed.NextCursor == nil || *descPage1Feed.NextCursor == "" {
		t.Fatalf("desc page1: expected 1 event + a non-empty NextCursor, got events=%d nextCursor=%v",
			len(descPage1Feed.Events), descPage1Feed.NextCursor)
	}
	descPage2 := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_2/fs/events?direction=desc&limit=1&cursor=" + *descPage1Feed.NextCursor,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_evt_desc_p2",
		},
	})
	if descPage2.Code != http.StatusOK {
		t.Fatalf("desc page2: expected 200, got %d (%s)", descPage2.Code, descPage2.Body.String())
	}
	var descPage2Feed relayfile.EventFeed
	if err := json.NewDecoder(descPage2.Body).Decode(&descPage2Feed); err != nil {
		t.Fatalf("decode desc page2: %v", err)
	}
	if len(descPage2Feed.Events) != 1 {
		t.Fatalf("desc page2: expected 1 event, got %d", len(descPage2Feed.Events))
	}
	if descPage2Feed.Events[0].EventID == descPage1Feed.Events[0].EventID {
		t.Fatalf("desc page2: must advance past page1; both returned %q", descPage2Feed.Events[0].EventID)
	}

	syncResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_2/sync/status",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_evt_3",
		},
	})
	if syncResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on sync status, got %d (%s)", syncResp.Code, syncResp.Body.String())
	}
}

func TestSyncStatusEndpointReportsLaggingProvider(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		DisableWorkers: true,
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	envelope := map[string]any{
		"envelopeId":    "env_sync_status_lag_api_1",
		"workspaceId":   "ws_sync_status_lag_api",
		"provider":      "notion",
		"deliveryId":    "delivery_sync_status_lag_api_1",
		"receivedAt":    time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339Nano),
		"payload":       map[string]any{"type": "sync"},
		"correlationId": "corr_sync_status_lag_api_1",
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(body))
	ingest := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_sync_status_lag_api_1",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: body,
	})
	if ingest.Code != http.StatusAccepted {
		t.Fatalf("expected 202 ingest, got %d (%s)", ingest.Code, ingest.Body.String())
	}

	token := mustTestJWT(t, "dev-secret", "ws_sync_status_lag_api", "Worker1", []string{"sync:read"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_sync_status_lag_api/sync/status?provider=notion",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_sync_status_lag_api_2",
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 on sync status, got %d (%s)", resp.Code, resp.Body.String())
	}
	var payload relayfile.SyncStatus
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode sync status: %v", err)
	}
	if len(payload.Providers) != 1 {
		t.Fatalf("expected one provider, got %d", len(payload.Providers))
	}
	if payload.Providers[0].Status != "lagging" {
		t.Fatalf("expected lagging provider status, got %s", payload.Providers[0].Status)
	}
	if payload.Providers[0].LagSeconds < 100 {
		t.Fatalf("expected lagSeconds >= 100, got %d", payload.Providers[0].LagSeconds)
	}
}

func TestSyncStatusEndpointReportsErrorFromDeadLetter(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		MaxEnvelopeAttempts: 1,
		Adapters: []relayfile.ProviderAdapter{
			serverFailingAdapter{provider: "custom"},
		},
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	envelope := map[string]any{
		"envelopeId":    "env_sync_status_error_api_1",
		"workspaceId":   "ws_sync_status_error_api",
		"provider":      "custom",
		"deliveryId":    "delivery_sync_status_error_api_1",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339Nano),
		"payload":       map[string]any{"type": "custom.dead"},
		"correlationId": "corr_sync_status_error_api_1",
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(body))
	ingest := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_sync_status_error_api_1",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: body,
	})
	if ingest.Code != http.StatusAccepted {
		t.Fatalf("expected 202 ingest, got %d (%s)", ingest.Code, ingest.Body.String())
	}

	token := mustTestJWT(t, "dev-secret", "ws_sync_status_error_api", "Worker1", []string{"sync:read"}, time.Now().Add(time.Hour))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_sync_status_error_api/sync/status?provider=custom",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_sync_status_error_api_2",
			},
		})
		if resp.Code != http.StatusOK {
			t.Fatalf("expected 200 on sync status, got %d (%s)", resp.Code, resp.Body.String())
		}
		var payload relayfile.SyncStatus
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatalf("decode sync status: %v", err)
		}
		if len(payload.Providers) == 1 && payload.Providers[0].Status == "error" {
			if payload.Providers[0].LastError == nil || *payload.Providers[0].LastError == "" {
				t.Fatalf("expected lastError for provider status=error")
			}
			if payload.Providers[0].FailureCodes["unknown"] < 1 {
				t.Fatalf("expected failureCodes aggregation for provider status=error, got %+v", payload.Providers[0].FailureCodes)
			}
			if payload.Providers[0].DeadLetteredEnvelopes < 1 {
				t.Fatalf("expected dead-lettered envelope count, got %d", payload.Providers[0].DeadLetteredEnvelopes)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected provider sync status to transition to error from dead-letter")
}

func TestSyncStatusEndpointIncludesProviderFromOperations(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		MaxWritebackAttempts: 1,
		WritebackDelay:       5 * time.Millisecond,
		ProviderWriteAction: func(action relayfile.WritebackAction) (map[string]any, error) {
			if action.Type == relayfile.WritebackActionFileDelete {
				return nil, fmt.Errorf("delete failure for provider discovery")
			}
			return nil, nil
		},
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	token := mustTestJWT(t, "dev-secret", "ws_sync_ops_provider_api", "Worker1", []string{"fs:write", "fs:read", "sync:read"}, time.Now().Add(time.Hour))
	createResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_sync_ops_provider_api/fs/file?path=/custom/OpsProvider.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_sync_ops_provider_api_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# custom",
		},
	})
	if createResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 create, got %d (%s)", createResp.Code, createResp.Body.String())
	}

	var file relayfile.File
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		readResp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_sync_ops_provider_api/fs/file?path=/custom/OpsProvider.md",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_sync_ops_provider_api_2",
			},
		})
		if readResp.Code == http.StatusOK {
			if err := json.NewDecoder(readResp.Body).Decode(&file); err != nil {
				t.Fatalf("decode file failed: %v", err)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if file.Revision == "" {
		t.Fatalf("expected created file to be readable before delete")
	}

	deleteResp := doRequest(t, server, request{
		method: http.MethodDelete,
		path:   "/v1/workspaces/ws_sync_ops_provider_api/fs/file?path=/custom/OpsProvider.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_sync_ops_provider_api_3",
			"If-Match":         file.Revision,
		},
	})
	if deleteResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 delete, got %d (%s)", deleteResp.Code, deleteResp.Body.String())
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		statusResp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_sync_ops_provider_api/sync/status",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_sync_ops_provider_api_4",
			},
		})
		if statusResp.Code != http.StatusOK {
			t.Fatalf("expected 200 on sync status, got %d (%s)", statusResp.Code, statusResp.Body.String())
		}
		var status relayfile.SyncStatus
		if err := json.NewDecoder(statusResp.Body).Decode(&status); err != nil {
			t.Fatalf("decode sync status failed: %v", err)
		}
		for _, providerStatus := range status.Providers {
			if providerStatus.Provider != "custom" {
				continue
			}
			if providerStatus.Status == "error" && providerStatus.LastError != nil && *providerStatus.LastError != "" && providerStatus.DeadLetteredOps >= 1 {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected sync status to include custom provider from operations")
}

func TestScopeAndWorkspaceClaimsEnforced(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	readOnlyToken := mustTestJWT(t, "dev-secret", "ws_3", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))

	deniedWrite := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_3/fs/file?path=/notion/X.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + readOnlyToken,
			"X-Correlation-Id": "corr_scope_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# denied",
		},
	})
	if deniedWrite.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for missing fs:write, got %d (%s)", deniedWrite.Code, deniedWrite.Body.String())
	}

	wrongWorkspaceToken := mustTestJWT(t, "dev-secret", "ws_other", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
	wrongWorkspace := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_3/fs/tree?path=/",
		headers: map[string]string{
			"Authorization":    "Bearer " + wrongWorkspaceToken,
			"X-Correlation-Id": "corr_scope_2",
		},
	})
	if wrongWorkspace.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for workspace mismatch, got %d (%s)", wrongWorkspace.Code, wrongWorkspace.Body.String())
	}

	wrongAudience := mustTestJWTWithAudience(
		t,
		"dev-secret",
		"ws_3",
		"Worker1",
		[]string{"fs:read"},
		"time-travel",
		time.Now().Add(time.Hour),
	)
	badAudResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_3/fs/tree?path=/",
		headers: map[string]string{
			"Authorization":    "Bearer " + wrongAudience,
			"X-Correlation-Id": "corr_scope_3",
		},
	})
	if badAudResp.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid audience, got %d (%s)", badAudResp.Code, badAudResp.Body.String())
	}
}

func TestAudienceArrayClaimAccepted(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	allowed := mustTestJWTWithAudienceClaim(
		t,
		"dev-secret",
		"ws_aud_array",
		"Worker1",
		[]string{"fs:read"},
		[]string{"other-service", "relayfile"},
		time.Now().Add(time.Hour),
	)
	okResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_aud_array/fs/tree?path=/",
		headers: map[string]string{
			"Authorization":    "Bearer " + allowed,
			"X-Correlation-Id": "corr_aud_array_1",
		},
	})
	if okResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for aud array containing relayfile, got %d (%s)", okResp.Code, okResp.Body.String())
	}

	denied := mustTestJWTWithAudienceClaim(
		t,
		"dev-secret",
		"ws_aud_array",
		"Worker1",
		[]string{"fs:read"},
		[]string{"other-service", "not-relayfile"},
		time.Now().Add(time.Hour),
	)
	deniedResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_aud_array/fs/tree?path=/",
		headers: map[string]string{
			"Authorization":    "Bearer " + denied,
			"X-Correlation-Id": "corr_aud_array_2",
		},
	})
	if deniedResp.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for aud array missing relayfile, got %d (%s)", deniedResp.Code, deniedResp.Body.String())
	}
}

func TestInternalWebhookIngressHMAC(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	body := map[string]any{
		"envelopeId":    "env_1",
		"workspaceId":   "ws_4",
		"provider":      "notion",
		"deliveryId":    "del_1",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"type": "sync"},
		"correlationId": "corr_internal_1",
	}
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(bodyBytes))

	okResp := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_internal_1",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: bodyBytes,
	})
	if okResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for valid internal ingress, got %d (%s)", okResp.Code, okResp.Body.String())
	}

	badResp := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_internal_2",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": "bad_signature",
			"Content-Type":      "application/json",
		},
		body: bodyBytes,
	})
	if badResp.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid internal signature, got %d (%s)", badResp.Code, badResp.Body.String())
	}

	staleTs := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	staleSig := mustHMAC("dev-internal-secret", staleTs+"\n"+string(bodyBytes))
	staleResp := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_internal_3",
			"X-Relay-Timestamp": staleTs,
			"X-Relay-Signature": staleSig,
			"Content-Type":      "application/json",
		},
		body: bodyBytes,
	})
	if staleResp.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for stale internal timestamp, got %d (%s)", staleResp.Code, staleResp.Body.String())
	}
}

func TestInternalWebhookIngressPayloadTooLarge(t *testing.T) {
	server := mustNewServerWithConfig(t, relayfile.NewStore(), ServerConfig{
		InternalHMACSecret: "dev-internal-secret",
		MaxBodyBytes:       256,
	})
	body := map[string]any{
		"envelopeId":    "env_oversized",
		"workspaceId":   "ws_oversized",
		"provider":      "notion",
		"deliveryId":    "del_oversized",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"blob": strings.Repeat("z", 4096)},
		"correlationId": "corr_internal_oversized",
	}
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal oversized body: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(bodyBytes))

	resp := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_internal_oversized",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: bodyBytes,
	})
	if resp.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized internal ingress payload, got %d (%s)", resp.Code, resp.Body.String())
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode payload-too-large response: %v", err)
	}
	if payload["code"] != "payload_too_large" {
		t.Fatalf("expected payload_too_large code, got %v", payload["code"])
	}
}

func TestInternalWebhookIngressRejectsReplay(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	body := map[string]any{
		"envelopeId":    "env_replay_1",
		"workspaceId":   "ws_replay_guard",
		"provider":      "notion",
		"deliveryId":    "delivery_replay_1",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"type": "sync"},
		"correlationId": "corr_replay_guard_1",
	}
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(bodyBytes))

	first := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_replay_guard_1",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: bodyBytes,
	})
	if first.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for first internal ingress, got %d (%s)", first.Code, first.Body.String())
	}

	replayed := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_replay_guard_2",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: bodyBytes,
	})
	if replayed.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for replayed internal ingress, got %d (%s)", replayed.Code, replayed.Body.String())
	}
}

func TestInternalWebhookIngressQueueFull(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		DisableWorkers:    true,
		EnvelopeQueueSize: 1,
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	first := map[string]any{
		"envelopeId":    "env_qf_1",
		"workspaceId":   "ws_qf",
		"provider":      "notion",
		"deliveryId":    "delivery_qf_1",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"type": "sync"},
		"correlationId": "corr_qf_1",
	}
	firstBody, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal first envelope: %v", err)
	}
	firstTs := time.Now().UTC().Format(time.RFC3339)
	firstSig := mustHMAC("dev-internal-secret", firstTs+"\n"+string(firstBody))
	firstResp := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_qf_1",
			"X-Relay-Timestamp": firstTs,
			"X-Relay-Signature": firstSig,
			"Content-Type":      "application/json",
		},
		body: firstBody,
	})
	if firstResp.Code != http.StatusAccepted {
		t.Fatalf("expected first ingress accepted, got %d (%s)", firstResp.Code, firstResp.Body.String())
	}

	second := map[string]any{
		"envelopeId":    "env_qf_2",
		"workspaceId":   "ws_qf",
		"provider":      "notion",
		"deliveryId":    "delivery_qf_2",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"type": "sync"},
		"correlationId": "corr_qf_2",
	}
	secondBody, err := json.Marshal(second)
	if err != nil {
		t.Fatalf("marshal second envelope: %v", err)
	}
	secondTs := time.Now().UTC().Format(time.RFC3339)
	secondSig := mustHMAC("dev-internal-secret", secondTs+"\n"+string(secondBody))
	secondResp := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_qf_2",
			"X-Relay-Timestamp": secondTs,
			"X-Relay-Signature": secondSig,
			"Content-Type":      "application/json",
		},
		body: secondBody,
	})
	if secondResp.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when ingress queue is full, got %d (%s)", secondResp.Code, secondResp.Body.String())
	}
	var errPayload map[string]any
	if err := json.NewDecoder(secondResp.Body).Decode(&errPayload); err != nil {
		t.Fatalf("decode queue-full response: %v", err)
	}
	if errPayload["code"] != "queue_full" {
		t.Fatalf("expected queue_full code, got %v", errPayload["code"])
	}
}

func TestSyncIngressStatusEndpoint(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		DisableWorkers:    true,
		EnvelopeQueueSize: 1,
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	first := map[string]any{
		"envelopeId":    "env_stats_1",
		"workspaceId":   "ws_stats",
		"provider":      "notion",
		"deliveryId":    "delivery_stats_1",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"type": "sync"},
		"correlationId": "corr_stats_1",
	}
	firstBody, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal first envelope: %v", err)
	}
	firstTs := time.Now().UTC().Format(time.RFC3339)
	firstSig := mustHMAC("dev-internal-secret", firstTs+"\n"+string(firstBody))
	_ = doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_stats_1",
			"X-Relay-Timestamp": firstTs,
			"X-Relay-Signature": firstSig,
			"Content-Type":      "application/json",
		},
		body: firstBody,
	})

	second := map[string]any{
		"envelopeId":    "env_stats_2",
		"workspaceId":   "ws_stats",
		"provider":      "notion",
		"deliveryId":    "delivery_stats_2",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"type": "sync"},
		"correlationId": "corr_stats_2",
	}
	secondBody, err := json.Marshal(second)
	if err != nil {
		t.Fatalf("marshal second envelope: %v", err)
	}
	secondTs := time.Now().UTC().Format(time.RFC3339)
	secondSig := mustHMAC("dev-internal-secret", secondTs+"\n"+string(secondBody))
	_ = doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_stats_2",
			"X-Relay-Timestamp": secondTs,
			"X-Relay-Signature": secondSig,
			"Content-Type":      "application/json",
		},
		body: secondBody,
	})

	token := mustTestJWT(t, "dev-secret", "ws_stats", "Worker1", []string{"sync:read"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_stats/sync/ingress",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_stats_3",
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 for sync ingress status, got %d (%s)", resp.Code, resp.Body.String())
	}
	var status relayfile.IngressStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatalf("decode ingress status: %v", err)
	}
	if status.WorkspaceID != "ws_stats" {
		t.Fatalf("expected workspace ws_stats, got %s", status.WorkspaceID)
	}
	if status.QueueCapacity != 1 || status.QueueDepth != 1 {
		t.Fatalf("expected queue depth/capacity 1/1, got %d/%d", status.QueueDepth, status.QueueCapacity)
	}
	if status.QueueUtilization != 1 {
		t.Fatalf("expected queue utilization 1, got %f", status.QueueUtilization)
	}
	if status.PendingTotal != 1 {
		t.Fatalf("expected one pending envelope, got %d", status.PendingTotal)
	}
	if status.DeadLetterTotal != 0 {
		t.Fatalf("expected zero dead letters, got %d", status.DeadLetterTotal)
	}
	if len(status.DeadLetterByProvider) != 0 {
		t.Fatalf("expected empty dead-letter breakdown, got %+v", status.DeadLetterByProvider)
	}
	if status.AcceptedTotal != 1 || status.DroppedTotal != 1 || status.DedupedTotal != 0 || status.CoalescedTotal != 0 || status.SuppressedTotal != 0 || status.StaleTotal != 0 {
		t.Fatalf("unexpected counters: %+v", status)
	}
	if status.DedupeRate != 0 || status.CoalesceRate != 0 {
		t.Fatalf("expected zero dedupe/coalesce rates, got dedupe=%f coalesce=%f", status.DedupeRate, status.CoalesceRate)
	}
	notionIngress, ok := status.IngressByProvider["notion"]
	if !ok || notionIngress.AcceptedTotal != 1 || notionIngress.DroppedTotal != 1 || notionIngress.PendingTotal != 1 {
		t.Fatalf("expected notion ingress breakdown accepted=1 dropped=1, got %+v", status.IngressByProvider)
	}
}

func TestSyncIngressStatusEndpointProviderFilter(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		DisableWorkers:    true,
		EnvelopeQueueSize: 4,
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	envelopes := []map[string]any{
		{
			"envelopeId":    "env_stats_provider_1",
			"workspaceId":   "ws_stats_provider",
			"provider":      "notion",
			"deliveryId":    "delivery_stats_provider_1",
			"receivedAt":    time.Now().UTC().Format(time.RFC3339Nano),
			"payload":       map[string]any{"type": "sync"},
			"correlationId": "corr_stats_provider_1",
		},
		{
			"envelopeId":    "env_stats_provider_2",
			"workspaceId":   "ws_stats_provider",
			"provider":      "custom",
			"deliveryId":    "delivery_stats_provider_2",
			"receivedAt":    time.Now().UTC().Format(time.RFC3339Nano),
			"payload":       map[string]any{"type": "sync"},
			"correlationId": "corr_stats_provider_2",
		},
	}
	for _, envelope := range envelopes {
		body, err := json.Marshal(envelope)
		if err != nil {
			t.Fatalf("marshal envelope: %v", err)
		}
		ts := time.Now().UTC().Format(time.RFC3339)
		sig := mustHMAC("dev-internal-secret", ts+"\n"+string(body))
		_ = doRawRequest(t, server, rawRequest{
			method: http.MethodPost,
			path:   "/v1/internal/webhook-envelopes",
			headers: map[string]string{
				"X-Correlation-Id":  envelope["correlationId"].(string),
				"X-Relay-Timestamp": ts,
				"X-Relay-Signature": sig,
				"Content-Type":      "application/json",
			},
			body: body,
		})
	}

	token := mustTestJWT(t, "dev-secret", "ws_stats_provider", "Worker1", []string{"sync:read"}, time.Now().Add(time.Hour))
	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_stats_provider/sync/ingress?provider=custom",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_stats_provider_3",
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 for provider-filtered ingress status, got %d (%s)", resp.Code, resp.Body.String())
	}
	var status relayfile.IngressStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatalf("decode provider-filtered ingress status: %v", err)
	}
	if status.PendingTotal != 1 || status.AcceptedTotal != 1 || status.QueueDepth != 1 {
		t.Fatalf("unexpected provider-filtered ingress status: %+v", status)
	}
	if len(status.IngressByProvider) != 1 {
		t.Fatalf("expected one provider in ingressByProvider, got %+v", status.IngressByProvider)
	}
	customIngress, ok := status.IngressByProvider["custom"]
	if !ok || customIngress.PendingTotal != 1 || customIngress.AcceptedTotal != 1 {
		t.Fatalf("expected custom-only provider metrics, got %+v", status.IngressByProvider)
	}
}

func TestSyncDeadLetterEndpoint(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		MaxEnvelopeAttempts: 1,
		Adapters: []relayfile.ProviderAdapter{
			serverFailingAdapter{provider: "custom"},
		},
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	envelope := map[string]any{
		"envelopeId":    "env_dead_api_1",
		"workspaceId":   "ws_dead_api",
		"provider":      "custom",
		"deliveryId":    "delivery_dead_api_1",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"type": "custom.dead"},
		"correlationId": "corr_dead_api_1",
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(body))
	ingest := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_dead_api_1",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: body,
	})
	if ingest.Code != http.StatusAccepted {
		t.Fatalf("expected 202 ingest, got %d (%s)", ingest.Code, ingest.Body.String())
	}

	token := mustTestJWT(t, "dev-secret", "ws_dead_api", "Worker1", []string{"sync:read"}, time.Now().Add(time.Hour))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_dead_api/sync/dead-letter?limit=10",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_dead_api_2",
			},
		})
		if resp.Code != http.StatusOK {
			t.Fatalf("expected 200 on dead-letter endpoint, got %d (%s)", resp.Code, resp.Body.String())
		}
		var feed relayfile.DeadLetterFeed
		if err := json.NewDecoder(resp.Body).Decode(&feed); err != nil {
			t.Fatalf("decode dead-letter feed: %v", err)
		}
		if len(feed.Items) == 1 {
			if feed.Items[0].EnvelopeID != "env_dead_api_1" {
				t.Fatalf("unexpected dead-letter envelope id: %s", feed.Items[0].EnvelopeID)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected dead-letter endpoint to return one failed envelope")
}

func TestSyncDeadLetterItemEndpoint(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		MaxEnvelopeAttempts: 1,
		Adapters: []relayfile.ProviderAdapter{
			serverFailingAdapter{provider: "custom"},
		},
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	envelope := map[string]any{
		"envelopeId":    "env_dead_item_api_1",
		"workspaceId":   "ws_dead_item_api",
		"provider":      "custom",
		"deliveryId":    "delivery_dead_item_api_1",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"type": "custom.dead"},
		"correlationId": "corr_dead_item_api_1",
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(body))
	ingest := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_dead_item_api_1",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: body,
	})
	if ingest.Code != http.StatusAccepted {
		t.Fatalf("expected 202 ingest, got %d (%s)", ingest.Code, ingest.Body.String())
	}

	token := mustTestJWT(t, "dev-secret", "ws_dead_item_api", "Worker1", []string{"sync:read"}, time.Now().Add(time.Hour))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_dead_item_api/sync/dead-letter/env_dead_item_api_1",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_dead_item_api_2",
			},
		})
		if resp.Code == http.StatusOK {
			var item relayfile.EnvelopeDeadLetter
			if err := json.NewDecoder(resp.Body).Decode(&item); err != nil {
				t.Fatalf("decode dead-letter item: %v", err)
			}
			if item.EnvelopeID != "env_dead_item_api_1" {
				t.Fatalf("unexpected envelope id: %s", item.EnvelopeID)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected dead-letter item endpoint to return failed envelope")
}

func TestSyncDeadLetterEndpointProviderFilter(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		MaxEnvelopeAttempts: 1,
		Adapters: []relayfile.ProviderAdapter{
			serverFailingAdapter{provider: "custom"},
			serverFailingAdapter{provider: "custom2"},
		},
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	envelopes := []map[string]any{
		{
			"envelopeId":    "env_dead_filter_api_1",
			"workspaceId":   "ws_dead_filter_api",
			"provider":      "custom",
			"deliveryId":    "delivery_dead_filter_api_1",
			"receivedAt":    time.Now().UTC().Format(time.RFC3339),
			"payload":       map[string]any{"type": "custom.dead"},
			"correlationId": "corr_dead_filter_api_1",
		},
		{
			"envelopeId":    "env_dead_filter_api_2",
			"workspaceId":   "ws_dead_filter_api",
			"provider":      "custom2",
			"deliveryId":    "delivery_dead_filter_api_2",
			"receivedAt":    time.Now().UTC().Format(time.RFC3339),
			"payload":       map[string]any{"type": "custom2.dead"},
			"correlationId": "corr_dead_filter_api_2",
		},
	}
	for _, envelope := range envelopes {
		body, err := json.Marshal(envelope)
		if err != nil {
			t.Fatalf("marshal envelope: %v", err)
		}
		ts := time.Now().UTC().Format(time.RFC3339)
		sig := mustHMAC("dev-internal-secret", ts+"\n"+string(body))
		ingest := doRawRequest(t, server, rawRequest{
			method: http.MethodPost,
			path:   "/v1/internal/webhook-envelopes",
			headers: map[string]string{
				"X-Correlation-Id":  envelope["correlationId"].(string),
				"X-Relay-Timestamp": ts,
				"X-Relay-Signature": sig,
				"Content-Type":      "application/json",
			},
			body: body,
		})
		if ingest.Code != http.StatusAccepted {
			t.Fatalf("expected 202 ingest, got %d (%s)", ingest.Code, ingest.Body.String())
		}
	}

	token := mustTestJWT(t, "dev-secret", "ws_dead_filter_api", "Worker1", []string{"sync:read"}, time.Now().Add(time.Hour))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_dead_filter_api/sync/dead-letter?provider=custom2&limit=10",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_dead_filter_api_3",
			},
		})
		if resp.Code != http.StatusOK {
			t.Fatalf("expected 200 dead-letter list, got %d (%s)", resp.Code, resp.Body.String())
		}
		var feed relayfile.DeadLetterFeed
		if err := json.NewDecoder(resp.Body).Decode(&feed); err != nil {
			t.Fatalf("decode dead-letter feed: %v", err)
		}
		if len(feed.Items) == 1 {
			if feed.Items[0].Provider != "custom2" {
				t.Fatalf("expected provider custom2, got %s", feed.Items[0].Provider)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected provider-filtered dead-letter endpoint result")
}

func TestSyncDeadLetterReplayEndpoint(t *testing.T) {
	var allowReplay atomic.Bool
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		MaxEnvelopeAttempts: 1,
		Adapters: []relayfile.ProviderAdapter{
			serverToggleAdapter{provider: "custom", allowReplay: &allowReplay},
		},
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	envelope := map[string]any{
		"envelopeId":    "env_dead_replay_api_1",
		"workspaceId":   "ws_dead_replay_api",
		"provider":      "custom",
		"deliveryId":    "delivery_dead_replay_api_1",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"type": "custom.dead"},
		"correlationId": "corr_dead_replay_api_1",
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(body))
	ingest := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_dead_replay_api_1",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: body,
	})
	if ingest.Code != http.StatusAccepted {
		t.Fatalf("expected 202 ingest, got %d (%s)", ingest.Code, ingest.Body.String())
	}

	readToken := mustTestJWT(t, "dev-secret", "ws_dead_replay_api", "Worker1", []string{"sync:read", "fs:read"}, time.Now().Add(time.Hour))
	replayToken := mustTestJWT(t, "dev-secret", "ws_dead_replay_api", "Worker1", []string{"sync:trigger"}, time.Now().Add(time.Hour))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_dead_replay_api/sync/dead-letter?limit=10",
			headers: map[string]string{
				"Authorization":    "Bearer " + readToken,
				"X-Correlation-Id": "corr_dead_replay_api_2",
			},
		})
		if resp.Code != http.StatusOK {
			t.Fatalf("expected 200 listing dead letters, got %d (%s)", resp.Code, resp.Body.String())
		}
		var feed relayfile.DeadLetterFeed
		if err := json.NewDecoder(resp.Body).Decode(&feed); err != nil {
			t.Fatalf("decode dead-letter feed: %v", err)
		}
		if len(feed.Items) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	deniedReplay := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_dead_replay_api/sync/dead-letter/env_dead_replay_api_1/replay",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_dead_replay_api_denied",
		},
	})
	if deniedReplay.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when missing sync:trigger, got %d (%s)", deniedReplay.Code, deniedReplay.Body.String())
	}

	allowReplay.Store(true)
	replay := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_dead_replay_api/sync/dead-letter/env_dead_replay_api_1/replay",
		headers: map[string]string{
			"Authorization":    "Bearer " + replayToken,
			"X-Correlation-Id": "corr_dead_replay_api_3",
		},
	})
	if replay.Code != http.StatusAccepted {
		t.Fatalf("expected 202 replay endpoint, got %d (%s)", replay.Code, replay.Body.String())
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		readResp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_dead_replay_api/fs/file?path=/custom/Replayed.md",
			headers: map[string]string{
				"Authorization":    "Bearer " + readToken,
				"X-Correlation-Id": "corr_dead_replay_api_4",
			},
		})
		if readResp.Code == http.StatusOK {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected replayed dead-letter envelope to apply file update")
}

func TestSyncDeadLetterAckEndpoint(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		MaxEnvelopeAttempts: 1,
		Adapters: []relayfile.ProviderAdapter{
			serverFailingAdapter{provider: "custom"},
		},
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	envelope := map[string]any{
		"envelopeId":    "env_dead_ack_api_1",
		"workspaceId":   "ws_dead_ack_api",
		"provider":      "custom",
		"deliveryId":    "delivery_dead_ack_api_1",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"type": "custom.dead"},
		"correlationId": "corr_dead_ack_api_1",
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(body))
	ingest := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_dead_ack_api_1",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: body,
	})
	if ingest.Code != http.StatusAccepted {
		t.Fatalf("expected 202 ingest, got %d (%s)", ingest.Code, ingest.Body.String())
	}

	readToken := mustTestJWT(t, "dev-secret", "ws_dead_ack_api", "Worker1", []string{"sync:read"}, time.Now().Add(time.Hour))
	triggerToken := mustTestJWT(t, "dev-secret", "ws_dead_ack_api", "Worker1", []string{"sync:trigger"}, time.Now().Add(time.Hour))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_dead_ack_api/sync/dead-letter?limit=10",
			headers: map[string]string{
				"Authorization":    "Bearer " + readToken,
				"X-Correlation-Id": "corr_dead_ack_api_2",
			},
		})
		if resp.Code == http.StatusOK {
			var feed relayfile.DeadLetterFeed
			if err := json.NewDecoder(resp.Body).Decode(&feed); err == nil && len(feed.Items) == 1 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	deniedAck := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_dead_ack_api/sync/dead-letter/env_dead_ack_api_1/ack",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_dead_ack_api_denied",
		},
	})
	if deniedAck.Code != http.StatusForbidden {
		t.Fatalf("expected 403 ack without sync:trigger, got %d (%s)", deniedAck.Code, deniedAck.Body.String())
	}

	ackResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_dead_ack_api/sync/dead-letter/env_dead_ack_api_1/ack",
		headers: map[string]string{
			"Authorization":    "Bearer " + triggerToken,
			"X-Correlation-Id": "corr_dead_ack_api_3",
		},
	})
	if ackResp.Code != http.StatusOK {
		t.Fatalf("expected 200 ack response, got %d (%s)", ackResp.Code, ackResp.Body.String())
	}

	afterResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_dead_ack_api/sync/dead-letter?limit=10",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_dead_ack_api_4",
		},
	})
	if afterResp.Code != http.StatusOK {
		t.Fatalf("expected 200 dead-letter list after ack, got %d (%s)", afterResp.Code, afterResp.Body.String())
	}
	var feed relayfile.DeadLetterFeed
	if err := json.NewDecoder(afterResp.Body).Decode(&feed); err != nil {
		t.Fatalf("decode dead-letter feed after ack: %v", err)
	}
	if len(feed.Items) != 0 {
		t.Fatalf("expected no dead letters after ack, got %d", len(feed.Items))
	}
}

func TestWorkspaceOperationReplayEndpoint(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		MaxWritebackAttempts: 1,
		WritebackDelay:       5 * time.Millisecond,
		ProviderWrite: func(workspaceID, path, revision string) (map[string]any, error) {
			return nil, fmt.Errorf("forced writeback failure")
		},
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	writeToken := mustTestJWT(t, "dev-secret", "ws_ops_replay", "Worker1", []string{"fs:write", "ops:read", "ops:replay"}, time.Now().Add(time.Hour))
	writeResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_ops_replay/fs/file?path=/notion/ReplayOp.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + writeToken,
			"X-Correlation-Id": "corr_ops_replay_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# replay-op",
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}
	var queued relayfile.WriteResult
	if err := json.NewDecoder(writeResp.Body).Decode(&queued); err != nil {
		t.Fatalf("decode queued write: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		opResp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_ops_replay/ops/" + queued.OpID,
			headers: map[string]string{
				"Authorization":    "Bearer " + writeToken,
				"X-Correlation-Id": "corr_ops_replay_2",
			},
		})
		if opResp.Code == http.StatusOK {
			var op relayfile.OperationStatus
			if err := json.NewDecoder(opResp.Body).Decode(&op); err == nil && op.Status == "dead_lettered" {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	replayResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_ops_replay/ops/" + queued.OpID + "/replay",
		headers: map[string]string{
			"Authorization":    "Bearer " + writeToken,
			"X-Correlation-Id": "corr_ops_replay_3",
		},
	})
	if replayResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on workspace op replay, got %d (%s)", replayResp.Code, replayResp.Body.String())
	}

	readOnlyToken := mustTestJWT(t, "dev-secret", "ws_ops_replay", "Worker1", []string{"ops:read"}, time.Now().Add(time.Hour))
	denied := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_ops_replay/ops/" + queued.OpID + "/replay",
		headers: map[string]string{
			"Authorization":    "Bearer " + readOnlyToken,
			"X-Correlation-Id": "corr_ops_replay_4",
		},
	})
	if denied.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when ops:replay is missing, got %d (%s)", denied.Code, denied.Body.String())
	}
}

func TestWorkspaceOperationReplayEndpointRejectsNonDeadLetteredOp(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	token := mustTestJWT(t, "dev-secret", "ws_ops_replay_state", "Worker1", []string{"fs:write", "ops:replay", "ops:read"}, time.Now().Add(time.Hour))

	writeResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_ops_replay_state/fs/file?path=/notion/ReplayState.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ops_replay_state_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# replay-state",
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}
	var queued relayfile.WriteResult
	if err := json.NewDecoder(writeResp.Body).Decode(&queued); err != nil {
		t.Fatalf("decode queued write: %v", err)
	}

	waitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeadline) {
		opResp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_ops_replay_state/ops/" + queued.OpID,
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": "corr_ops_replay_state_2",
			},
		})
		if opResp.Code == http.StatusOK {
			var op relayfile.OperationStatus
			if err := json.NewDecoder(opResp.Body).Decode(&op); err == nil && op.Status == "succeeded" {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	replayResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_ops_replay_state/ops/" + queued.OpID + "/replay",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ops_replay_state_3",
		},
	})
	if replayResp.Code != http.StatusConflict {
		t.Fatalf("expected 409 for replaying non-dead-letter op, got %d (%s)", replayResp.Code, replayResp.Body.String())
	}
}

func TestListEndpointsRejectInvalidCursor(t *testing.T) {
	server := NewServer(relayfile.NewStore())

	opsToken := mustTestJWT(t, "dev-secret", "ws_cursor", "Worker1", []string{"ops:read"}, time.Now().Add(time.Hour))
	opsResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_cursor/ops?cursor=op_missing",
		headers: map[string]string{
			"Authorization":    "Bearer " + opsToken,
			"X-Correlation-Id": "corr_cursor_1",
		},
	})
	if opsResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid ops cursor, got %d (%s)", opsResp.Code, opsResp.Body.String())
	}

	deadResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_cursor/sync/dead-letter?cursor=env_missing",
		headers: map[string]string{
			"Authorization":    "Bearer " + mustTestJWT(t, "dev-secret", "ws_cursor", "Worker1", []string{"sync:read"}, time.Now().Add(time.Hour)),
			"X-Correlation-Id": "corr_cursor_2",
		},
	})
	if deadResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid dead-letter cursor, got %d (%s)", deadResp.Code, deadResp.Body.String())
	}
}

func TestAdminReplayAndSyncRefresh(t *testing.T) {
	server := NewServer(relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		MaxWritebackAttempts: 1,
		WritebackDelay:       5 * time.Millisecond,
		ProviderWrite: func(workspaceID, path, revision string) (map[string]any, error) {
			return nil, fmt.Errorf("forced dead-letter for replay")
		},
	}))

	// Seed an envelope through internal ingress.
	envelope := map[string]any{
		"envelopeId":    "env_admin_1",
		"workspaceId":   "ws_admin",
		"provider":      "external",
		"deliveryId":    "delivery_admin_1",
		"receivedAt":    time.Now().UTC().Format(time.RFC3339),
		"payload":       map[string]any{"event_type": "file.created", "path": "/docs/seed.md", "content": "# seed"},
		"correlationId": "corr_admin_internal_1",
	}
	envelopeBytes, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(envelopeBytes))

	seed := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_admin_internal_1",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: envelopeBytes,
	})
	if seed.Code != http.StatusAccepted {
		t.Fatalf("expected 202 seeding envelope, got %d (%s)", seed.Code, seed.Body.String())
	}

	adminToken := mustTestJWT(
		t,
		"dev-secret",
		"ws_admin",
		"Lead",
		[]string{"admin:replay", "sync:trigger", "sync:read", "fs:read", "ops:read"},
		time.Now().Add(time.Hour),
	)
	replay := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/admin/replay/envelope/env_admin_1",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_1",
		},
	})
	if replay.Code != http.StatusAccepted {
		t.Fatalf("expected 202 replay envelope, got %d (%s)", replay.Code, replay.Body.String())
	}
	replayLegacy := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/admin/replay/envelopes/env_admin_1",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_1b",
		},
	})
	if replayLegacy.Code != http.StatusAccepted {
		t.Fatalf("expected 202 replay envelope (legacy path), got %d (%s)", replayLegacy.Code, replayLegacy.Body.String())
	}

	noAdmin := mustTestJWT(
		t,
		"dev-secret",
		"ws_admin",
		"Lead",
		[]string{"fs:read"},
		time.Now().Add(time.Hour),
	)
	replayDenied := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/admin/replay/envelope/env_admin_1",
		headers: map[string]string{
			"Authorization":    "Bearer " + noAdmin,
			"X-Correlation-Id": "corr_admin_2",
		},
	})
	if replayDenied.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for missing admin:replay scope, got %d (%s)", replayDenied.Code, replayDenied.Body.String())
	}

	syncRefresh := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_admin/sync/refresh",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_3",
		},
		body: map[string]any{
			"provider": "notion",
			"reason":   "manual",
		},
	})
	if syncRefresh.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for sync refresh, got %d (%s)", syncRefresh.Code, syncRefresh.Body.String())
	}

	// In provider-agnostic system, any provider name is accepted
	syncRefreshAnyProvider := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_admin/sync/refresh",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_3b",
		},
		body: map[string]any{
			"provider": "unknown-provider",
			"reason":   "manual",
		},
	})
	if syncRefreshAnyProvider.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for any provider on sync refresh, got %d (%s)", syncRefreshAnyProvider.Code, syncRefreshAnyProvider.Body.String())
	}

	write := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_admin/fs/file?path=/notion/Admin.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + mustTestJWT(t, "dev-secret", "ws_admin", "Lead", []string{"fs:write"}, time.Now().Add(time.Hour)),
			"X-Correlation-Id": "corr_admin_4",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# admin",
		},
	})
	if write.Code != http.StatusAccepted {
		t.Fatalf("expected 202 creating op for replay, got %d (%s)", write.Code, write.Body.String())
	}
	var queued relayfile.WriteResult
	if err := json.NewDecoder(write.Body).Decode(&queued); err != nil {
		t.Fatalf("decode write queued: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		opResp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_admin/ops/" + queued.OpID,
			headers: map[string]string{
				"Authorization":    "Bearer " + adminToken,
				"X-Correlation-Id": "corr_admin_4b",
			},
		})
		if opResp.Code == http.StatusOK {
			var op relayfile.OperationStatus
			if err := json.NewDecoder(opResp.Body).Decode(&op); err == nil && op.Status == "dead_lettered" {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	replayOp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/admin/replay/op/" + queued.OpID,
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_5",
		},
	})
	if replayOp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 replay op, got %d (%s)", replayOp.Code, replayOp.Body.String())
	}
}

func TestAdminBackendsEndpoint(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		DisableWorkers: true,
		StateBackend:   relayfile.NewInMemoryStateBackend(),
		EnvelopeQueue:  relayfile.NewInMemoryEnvelopeQueue(5),
		WritebackQueue: relayfile.NewInMemoryWritebackQueue(6),
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	readToken := mustTestJWT(
		t,
		"dev-secret",
		"ws_admin_backends",
		"Lead",
		[]string{"admin:read"},
		time.Now().Add(time.Hour),
	)
	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/backends",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_backends_1",
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin backends endpoint, got %d (%s)", resp.Code, resp.Body.String())
	}
	var payload relayfile.BackendStatus
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode admin backends payload: %v", err)
	}
	if payload.EnvelopeQueueCap != 5 || payload.WritebackQueueCap != 6 {
		t.Fatalf("expected queue capacities 5/6, got %+v", payload)
	}
	if payload.BackendProfile != "custom" {
		t.Fatalf("expected default backend profile custom, got %+v", payload)
	}

	replayToken := mustTestJWT(
		t,
		"dev-secret",
		"ws_admin_backends",
		"Lead",
		[]string{"admin:replay"},
		time.Now().Add(time.Hour),
	)
	replayResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/backends",
		headers: map[string]string{
			"Authorization":    "Bearer " + replayToken,
			"X-Correlation-Id": "corr_admin_backends_1b",
		},
	})
	if replayResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin:replay token on admin backends endpoint, got %d (%s)", replayResp.Code, replayResp.Body.String())
	}

	deniedToken := mustTestJWT(
		t,
		"dev-secret",
		"ws_admin_backends",
		"Worker1",
		[]string{"fs:read"},
		time.Now().Add(time.Hour),
	)
	denied := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/backends",
		headers: map[string]string{
			"Authorization":    "Bearer " + deniedToken,
			"X-Correlation-Id": "corr_admin_backends_2",
		},
	})
	if denied.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for missing admin scope, got %d (%s)", denied.Code, denied.Body.String())
	}
}

func TestAdminIngressEndpoint(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		DisableWorkers:    true,
		EnvelopeQueueSize: 8,
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	receivedAt := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := store.IngestEnvelope(relayfile.WebhookEnvelopeRequest{
		EnvelopeID:    "env_admin_ingress_1",
		WorkspaceID:   "ws_admin_ingress_1",
		Provider:      "notion",
		DeliveryID:    "delivery_admin_ingress_1",
		ReceivedAt:    receivedAt,
		Payload:       map[string]any{"type": "sync"},
		CorrelationID: "corr_admin_ingress_1",
	})
	if err != nil {
		t.Fatalf("ingest ws_admin_ingress_1 failed: %v", err)
	}
	_, err = store.IngestEnvelope(relayfile.WebhookEnvelopeRequest{
		EnvelopeID:    "env_admin_ingress_2",
		WorkspaceID:   "ws_admin_ingress_2",
		Provider:      "custom",
		DeliveryID:    "delivery_admin_ingress_2",
		ReceivedAt:    receivedAt,
		Payload:       map[string]any{"type": "sync"},
		CorrelationID: "corr_admin_ingress_2",
	})
	if err != nil {
		t.Fatalf("ingest ws_admin_ingress_2 failed: %v", err)
	}

	readToken := mustTestJWT(
		t,
		"dev-secret",
		"ws_admin_ingress_1",
		"Lead",
		[]string{"admin:read"},
		time.Now().Add(time.Hour),
	)
	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_3",
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin ingress endpoint, got %d (%s)", resp.Code, resp.Body.String())
	}
	var payload struct {
		AlertProfile           string   `json:"alertProfile"`
		EffectiveAlertProfile  string   `json:"effectiveAlertProfile"`
		WorkspaceCount         int      `json:"workspaceCount"`
		ReturnedWorkspaceCount int      `json:"returnedWorkspaceCount"`
		WorkspaceIDs           []string `json:"workspaceIds"`
		NextCursor             *string  `json:"nextCursor"`
		PendingTotal           int      `json:"pendingTotal"`
		Thresholds             struct {
			Pending    int     `json:"pending"`
			DeadLetter int     `json:"deadLetter"`
			Stale      int     `json:"stale"`
			DropRate   float64 `json:"dropRate"`
		} `json:"thresholds"`
		AlertTotals struct {
			Total    int            `json:"total"`
			Critical int            `json:"critical"`
			Warning  int            `json:"warning"`
			ByType   map[string]int `json:"byType"`
		} `json:"alertTotals"`
		AlertsTruncated bool                               `json:"alertsTruncated"`
		Alerts          []map[string]any                   `json:"alerts"`
		Workspaces      map[string]relayfile.IngressStatus `json:"workspaces"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode admin ingress payload: %v", err)
	}
	if payload.WorkspaceCount < 2 {
		t.Fatalf("expected workspaceCount >= 2, got %d", payload.WorkspaceCount)
	}
	if payload.AlertProfile != "balanced" {
		t.Fatalf("expected default alertProfile=balanced, got %q", payload.AlertProfile)
	}
	if payload.EffectiveAlertProfile != "balanced" {
		t.Fatalf("expected default effectiveAlertProfile=balanced, got %q", payload.EffectiveAlertProfile)
	}
	if payload.ReturnedWorkspaceCount < 2 {
		t.Fatalf("expected returnedWorkspaceCount >= 2, got %d", payload.ReturnedWorkspaceCount)
	}
	if len(payload.WorkspaceIDs) != payload.ReturnedWorkspaceCount {
		t.Fatalf("expected workspaceIds length to match returnedWorkspaceCount, got ids=%d count=%d", len(payload.WorkspaceIDs), payload.ReturnedWorkspaceCount)
	}
	if payload.NextCursor != nil {
		t.Fatalf("expected nil nextCursor for full response, got %q", *payload.NextCursor)
	}
	if payload.PendingTotal < 2 {
		t.Fatalf("expected pendingTotal >= 2, got %d", payload.PendingTotal)
	}
	if payload.Thresholds.Pending != 100 || payload.Thresholds.DeadLetter != 1 || payload.Thresholds.Stale != 10 || payload.Thresholds.DropRate != 0.05 {
		t.Fatalf("unexpected default threshold payload: %+v", payload.Thresholds)
	}
	if payload.AlertTotals.Total != 0 || payload.AlertTotals.Critical != 0 || payload.AlertTotals.Warning != 0 || len(payload.AlertTotals.ByType) != 0 {
		t.Fatalf("unexpected zero-alert totals payload: %+v", payload.AlertTotals)
	}
	if payload.AlertsTruncated {
		t.Fatalf("expected alertsTruncated=false for baseline payload")
	}
	if len(payload.Alerts) != 0 {
		t.Fatalf("expected no alerts for baseline admin ingress test payload, got %+v", payload.Alerts)
	}
	summaryOnlyResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?includeWorkspaces=false",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_3_summary_only",
		},
	})
	if summaryOnlyResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for summary-only admin ingress endpoint, got %d (%s)", summaryOnlyResp.Code, summaryOnlyResp.Body.String())
	}
	var summaryOnlyPayload struct {
		WorkspaceCount         int                                `json:"workspaceCount"`
		ReturnedWorkspaceCount int                                `json:"returnedWorkspaceCount"`
		WorkspaceIDs           []string                           `json:"workspaceIds"`
		NextCursor             *string                            `json:"nextCursor"`
		Workspaces             map[string]relayfile.IngressStatus `json:"workspaces"`
	}
	if err := json.NewDecoder(summaryOnlyResp.Body).Decode(&summaryOnlyPayload); err != nil {
		t.Fatalf("decode summary-only admin ingress payload: %v", err)
	}
	if summaryOnlyPayload.WorkspaceCount < 2 || summaryOnlyPayload.ReturnedWorkspaceCount != 0 || len(summaryOnlyPayload.WorkspaceIDs) != 0 || len(summaryOnlyPayload.Workspaces) != 0 || summaryOnlyPayload.NextCursor != nil {
		t.Fatalf("unexpected summary-only payload: %+v", summaryOnlyPayload)
	}
	summaryOnlyWithCursorResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?includeWorkspaces=false&cursor=missing_workspace&limit=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_3_summary_only_cursor",
		},
	})
	if summaryOnlyWithCursorResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for summary-only admin ingress with cursor params, got %d (%s)", summaryOnlyWithCursorResp.Code, summaryOnlyWithCursorResp.Body.String())
	}
	var summaryOnlyWithCursorPayload struct {
		ReturnedWorkspaceCount int                                `json:"returnedWorkspaceCount"`
		WorkspaceIDs           []string                           `json:"workspaceIds"`
		NextCursor             *string                            `json:"nextCursor"`
		Workspaces             map[string]relayfile.IngressStatus `json:"workspaces"`
	}
	if err := json.NewDecoder(summaryOnlyWithCursorResp.Body).Decode(&summaryOnlyWithCursorPayload); err != nil {
		t.Fatalf("decode summary-only-with-cursor payload: %v", err)
	}
	if summaryOnlyWithCursorPayload.ReturnedWorkspaceCount != 0 || len(summaryOnlyWithCursorPayload.WorkspaceIDs) != 0 || len(summaryOnlyWithCursorPayload.Workspaces) != 0 || summaryOnlyWithCursorPayload.NextCursor != nil {
		t.Fatalf("unexpected summary-only-with-cursor payload: %+v", summaryOnlyWithCursorPayload)
	}
	ws1, ok := payload.Workspaces["ws_admin_ingress_1"]
	if !ok {
		t.Fatalf("expected ws_admin_ingress_1 in admin ingress payload")
	}
	if ws1.AcceptedTotal != 1 || ws1.PendingTotal != 1 {
		t.Fatalf("unexpected ws_admin_ingress_1 status: %+v", ws1)
	}
	ws2, ok := payload.Workspaces["ws_admin_ingress_2"]
	if !ok {
		t.Fatalf("expected ws_admin_ingress_2 in admin ingress payload")
	}
	if ws2.AcceptedTotal != 1 || ws2.PendingTotal != 1 {
		t.Fatalf("unexpected ws_admin_ingress_2 status: %+v", ws2)
	}

	filteredWorkspace := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?workspaceId=ws_admin_ingress_2",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_3b",
		},
	})
	if filteredWorkspace.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin ingress workspace filter, got %d (%s)", filteredWorkspace.Code, filteredWorkspace.Body.String())
	}
	var workspacePayload struct {
		WorkspaceCount int                                `json:"workspaceCount"`
		PendingTotal   int                                `json:"pendingTotal"`
		Workspaces     map[string]relayfile.IngressStatus `json:"workspaces"`
	}
	if err := json.NewDecoder(filteredWorkspace.Body).Decode(&workspacePayload); err != nil {
		t.Fatalf("decode admin ingress workspace-filter payload: %v", err)
	}
	if workspacePayload.WorkspaceCount != 1 || workspacePayload.PendingTotal != 1 {
		t.Fatalf("unexpected workspace-filter summary: workspaceCount=%d pendingTotal=%d", workspacePayload.WorkspaceCount, workspacePayload.PendingTotal)
	}
	if len(workspacePayload.Workspaces) != 1 {
		t.Fatalf("expected one workspace in admin ingress workspace filter payload, got %d", len(workspacePayload.Workspaces))
	}
	if workspacePayload.Workspaces["ws_admin_ingress_2"].AcceptedTotal != 1 {
		t.Fatalf("expected workspace filter to return ws_admin_ingress_2 acceptedTotal=1, got %+v", workspacePayload.Workspaces)
	}

	filteredProvider := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?provider=custom",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_3c",
		},
	})
	if filteredProvider.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin ingress provider filter, got %d (%s)", filteredProvider.Code, filteredProvider.Body.String())
	}
	var providerPayload struct {
		WorkspaceCount int                                `json:"workspaceCount"`
		PendingTotal   int                                `json:"pendingTotal"`
		Workspaces     map[string]relayfile.IngressStatus `json:"workspaces"`
	}
	if err := json.NewDecoder(filteredProvider.Body).Decode(&providerPayload); err != nil {
		t.Fatalf("decode admin ingress provider-filter payload: %v", err)
	}
	if providerPayload.WorkspaceCount < 2 || providerPayload.PendingTotal != 1 {
		t.Fatalf("unexpected provider-filter summary: workspaceCount=%d pendingTotal=%d", providerPayload.WorkspaceCount, providerPayload.PendingTotal)
	}
	providerStatus, ok := providerPayload.Workspaces["ws_admin_ingress_2"]
	if !ok {
		t.Fatalf("expected ws_admin_ingress_2 in provider-filter payload")
	}
	if providerStatus.AcceptedTotal != 1 || providerStatus.PendingTotal != 1 {
		t.Fatalf("expected provider-filtered ws_admin_ingress_2 metrics, got %+v", providerStatus)
	}
	ws1Filtered, ok := providerPayload.Workspaces["ws_admin_ingress_1"]
	if !ok {
		t.Fatalf("expected ws_admin_ingress_1 in provider-filter payload")
	}
	if ws1Filtered.AcceptedTotal != 0 || ws1Filtered.PendingTotal != 0 {
		t.Fatalf("expected zeroed ws_admin_ingress_1 metrics for custom provider filter, got %+v", ws1Filtered)
	}

	pageOneResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?limit=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_3d_page1",
		},
	})
	if pageOneResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin ingress page one, got %d (%s)", pageOneResp.Code, pageOneResp.Body.String())
	}
	var pageOne struct {
		WorkspaceCount         int      `json:"workspaceCount"`
		ReturnedWorkspaceCount int      `json:"returnedWorkspaceCount"`
		WorkspaceIDs           []string `json:"workspaceIds"`
		NextCursor             *string  `json:"nextCursor"`
	}
	if err := json.NewDecoder(pageOneResp.Body).Decode(&pageOne); err != nil {
		t.Fatalf("decode admin ingress page one payload: %v", err)
	}
	if pageOne.WorkspaceCount < 2 || pageOne.ReturnedWorkspaceCount != 1 || len(pageOne.WorkspaceIDs) != 1 || pageOne.NextCursor == nil {
		t.Fatalf("unexpected page one payload: %+v", pageOne)
	}

	pageTwoResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?limit=1&cursor=" + *pageOne.NextCursor,
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_3d_page2",
		},
	})
	if pageTwoResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin ingress page two, got %d (%s)", pageTwoResp.Code, pageTwoResp.Body.String())
	}
	var pageTwo struct {
		ReturnedWorkspaceCount int      `json:"returnedWorkspaceCount"`
		WorkspaceIDs           []string `json:"workspaceIds"`
	}
	if err := json.NewDecoder(pageTwoResp.Body).Decode(&pageTwo); err != nil {
		t.Fatalf("decode admin ingress page two payload: %v", err)
	}
	if pageTwo.ReturnedWorkspaceCount != 1 || len(pageTwo.WorkspaceIDs) != 1 {
		t.Fatalf("unexpected page two payload: %+v", pageTwo)
	}
	if pageTwo.WorkspaceIDs[0] == pageOne.WorkspaceIDs[0] {
		t.Fatalf("expected page two workspace id to differ from page one")
	}

	invalidCursorResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?limit=1&cursor=missing_workspace",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_3d_bad_cursor",
		},
	})
	if invalidCursorResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid admin ingress cursor, got %d (%s)", invalidCursorResp.Code, invalidCursorResp.Body.String())
	}

	invalidProfileResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?alertProfile=unknown",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_bad_profile",
		},
	})
	if invalidProfileResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid admin ingress alertProfile, got %d (%s)", invalidProfileResp.Code, invalidProfileResp.Body.String())
	}
	invalidPendingThresholdResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?pendingThreshold=oops",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_bad_pending_threshold",
		},
	})
	if invalidPendingThresholdResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid pendingThreshold, got %d (%s)", invalidPendingThresholdResp.Code, invalidPendingThresholdResp.Body.String())
	}
	invalidLimitResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?limit=0",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_bad_limit",
		},
	})
	if invalidLimitResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid limit, got %d (%s)", invalidLimitResp.Code, invalidLimitResp.Body.String())
	}
	invalidIncludeAlertsResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?includeAlerts=maybe",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_bad_include_alerts",
		},
	})
	if invalidIncludeAlertsResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid includeAlerts boolean, got %d (%s)", invalidIncludeAlertsResp.Code, invalidIncludeAlertsResp.Body.String())
	}

	filteredProviderNonZero := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?provider=custom&nonZeroOnly=true&limit=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_3d",
		},
	})
	if filteredProviderNonZero.Code != http.StatusOK {
		t.Fatalf("expected 200 for nonZeroOnly provider filter, got %d (%s)", filteredProviderNonZero.Code, filteredProviderNonZero.Body.String())
	}
	var nonZeroPayload struct {
		WorkspaceCount         int                                `json:"workspaceCount"`
		ReturnedWorkspaceCount int                                `json:"returnedWorkspaceCount"`
		PendingTotal           int                                `json:"pendingTotal"`
		Workspaces             map[string]relayfile.IngressStatus `json:"workspaces"`
	}
	if err := json.NewDecoder(filteredProviderNonZero.Body).Decode(&nonZeroPayload); err != nil {
		t.Fatalf("decode admin ingress non-zero provider payload: %v", err)
	}
	if nonZeroPayload.WorkspaceCount != 1 || nonZeroPayload.ReturnedWorkspaceCount != 1 || nonZeroPayload.PendingTotal != 1 {
		t.Fatalf("unexpected nonZeroOnly summary: workspaceCount=%d returnedWorkspaceCount=%d pendingTotal=%d", nonZeroPayload.WorkspaceCount, nonZeroPayload.ReturnedWorkspaceCount, nonZeroPayload.PendingTotal)
	}
	if len(nonZeroPayload.Workspaces) != 1 {
		t.Fatalf("expected one workspace in nonZeroOnly provider filter payload, got %d", len(nonZeroPayload.Workspaces))
	}
	if _, ok := nonZeroPayload.Workspaces["ws_admin_ingress_2"]; !ok {
		t.Fatalf("expected ws_admin_ingress_2 in nonZeroOnly provider filter payload, got %+v", nonZeroPayload.Workspaces)
	}

	orderedAlertsResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?pendingThreshold=1&deadLetterThreshold=1000000&staleThreshold=1000000&dropRateThreshold=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_3e",
		},
	})
	if orderedAlertsResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for ordered alert response, got %d (%s)", orderedAlertsResp.Code, orderedAlertsResp.Body.String())
	}
	var orderedPayload struct {
		Alerts []struct {
			WorkspaceID string `json:"workspaceId"`
			Type        string `json:"type"`
			Severity    string `json:"severity"`
		} `json:"alerts"`
	}
	if err := json.NewDecoder(orderedAlertsResp.Body).Decode(&orderedPayload); err != nil {
		t.Fatalf("decode ordered alert payload: %v", err)
	}
	if len(orderedPayload.Alerts) != 2 {
		t.Fatalf("expected two pending_backlog alerts, got %+v", orderedPayload.Alerts)
	}
	if orderedPayload.Alerts[0].WorkspaceID != "ws_admin_ingress_1" || orderedPayload.Alerts[0].Type != "pending_backlog" || orderedPayload.Alerts[0].Severity != "warning" {
		t.Fatalf("unexpected first sorted alert: %+v", orderedPayload.Alerts[0])
	}
	if orderedPayload.Alerts[1].WorkspaceID != "ws_admin_ingress_2" || orderedPayload.Alerts[1].Type != "pending_backlog" || orderedPayload.Alerts[1].Severity != "warning" {
		t.Fatalf("unexpected second sorted alert: %+v", orderedPayload.Alerts[1])
	}

	truncatedAlertsResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?pendingThreshold=1&deadLetterThreshold=1000000&staleThreshold=1000000&dropRateThreshold=1&maxAlerts=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + readToken,
			"X-Correlation-Id": "corr_admin_ingress_3f",
		},
	})
	if truncatedAlertsResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for truncated alerts response, got %d (%s)", truncatedAlertsResp.Code, truncatedAlertsResp.Body.String())
	}
	var truncatedPayload struct {
		EffectiveAlertProfile string `json:"effectiveAlertProfile"`
		AlertsTruncated       bool   `json:"alertsTruncated"`
		AlertTotals           struct {
			Total int `json:"total"`
		} `json:"alertTotals"`
		Alerts []map[string]any `json:"alerts"`
	}
	if err := json.NewDecoder(truncatedAlertsResp.Body).Decode(&truncatedPayload); err != nil {
		t.Fatalf("decode truncated alert payload: %v", err)
	}
	if !truncatedPayload.AlertsTruncated {
		t.Fatalf("expected alertsTruncated=true for maxAlerts=1 payload")
	}
	if truncatedPayload.EffectiveAlertProfile != "custom" {
		t.Fatalf("expected effectiveAlertProfile=custom when thresholds are overridden, got %q", truncatedPayload.EffectiveAlertProfile)
	}
	if truncatedPayload.AlertTotals.Total != 2 {
		t.Fatalf("expected alertTotals.total=2 despite truncation, got %+v", truncatedPayload.AlertTotals)
	}
	if len(truncatedPayload.Alerts) != 1 {
		t.Fatalf("expected one returned alert after truncation, got %+v", truncatedPayload.Alerts)
	}

	deniedToken := mustTestJWT(
		t,
		"dev-secret",
		"ws_admin_ingress_1",
		"Worker1",
		[]string{"sync:read"},
		time.Now().Add(time.Hour),
	)
	denied := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress",
		headers: map[string]string{
			"Authorization":    "Bearer " + deniedToken,
			"X-Correlation-Id": "corr_admin_ingress_4",
		},
	})
	if denied.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for missing admin scope on admin ingress endpoint, got %d (%s)", denied.Code, denied.Body.String())
	}
}

func TestAdminIngressEndpointIncludesDeadLetterAlert(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		MaxEnvelopeAttempts: 1,
		EnvelopeRetryDelay:  5 * time.Millisecond,
		Adapters: []relayfile.ProviderAdapter{
			serverFailingAdapter{provider: "customdead"},
		},
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	_, err := store.IngestEnvelope(relayfile.WebhookEnvelopeRequest{
		EnvelopeID:    "env_admin_ingress_alert_1",
		WorkspaceID:   "ws_admin_ingress_alert",
		Provider:      "customdead",
		DeliveryID:    "delivery_admin_ingress_alert_1",
		ReceivedAt:    time.Now().UTC().Format(time.RFC3339Nano),
		Payload:       map[string]any{"type": "customdead.event"},
		CorrelationID: "corr_admin_ingress_alert_1",
	})
	if err != nil {
		t.Fatalf("ingest alert envelope failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		status, statusErr := store.GetIngressStatus("ws_admin_ingress_alert")
		if statusErr == nil && status.DeadLetterTotal >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	adminToken := mustTestJWT(
		t,
		"dev-secret",
		"ws_admin_ingress_alert",
		"Lead",
		[]string{"admin:read"},
		time.Now().Add(time.Hour),
	)
	highThresholdResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?workspaceId=ws_admin_ingress_alert&deadLetterThreshold=2",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_ingress_alert_2a",
		},
	})
	if highThresholdResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin ingress alert endpoint with high deadLetterThreshold, got %d (%s)", highThresholdResp.Code, highThresholdResp.Body.String())
	}
	var highThresholdPayload struct {
		AlertProfile          string `json:"alertProfile"`
		EffectiveAlertProfile string `json:"effectiveAlertProfile"`
		Thresholds            struct {
			DeadLetter int `json:"deadLetter"`
		} `json:"thresholds"`
		Alerts []map[string]any `json:"alerts"`
	}
	if err := json.NewDecoder(highThresholdResp.Body).Decode(&highThresholdPayload); err != nil {
		t.Fatalf("decode high-threshold admin ingress payload: %v", err)
	}
	if highThresholdPayload.Thresholds.DeadLetter != 2 {
		t.Fatalf("expected deadLetterThreshold=2 in response, got %+v", highThresholdPayload.Thresholds)
	}
	if highThresholdPayload.AlertProfile != "balanced" {
		t.Fatalf("expected alertProfile=balanced for default profile with deadLetter override, got %q", highThresholdPayload.AlertProfile)
	}
	if highThresholdPayload.EffectiveAlertProfile != "custom" {
		t.Fatalf("expected effectiveAlertProfile=custom for deadLetter override, got %q", highThresholdPayload.EffectiveAlertProfile)
	}
	if len(highThresholdPayload.Alerts) != 0 {
		t.Fatalf("expected no alerts when deadLetterThreshold=2 for single dead letter, got %+v", highThresholdPayload.Alerts)
	}

	relaxedProfileResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?workspaceId=ws_admin_ingress_alert&alertProfile=relaxed",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_ingress_alert_2_relaxed",
		},
	})
	if relaxedProfileResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for relaxed alert profile payload, got %d (%s)", relaxedProfileResp.Code, relaxedProfileResp.Body.String())
	}
	var relaxedProfilePayload struct {
		AlertProfile          string `json:"alertProfile"`
		EffectiveAlertProfile string `json:"effectiveAlertProfile"`
		Thresholds            struct {
			DeadLetter int `json:"deadLetter"`
		} `json:"thresholds"`
		AlertTotals struct {
			Total int `json:"total"`
		} `json:"alertTotals"`
		Alerts []map[string]any `json:"alerts"`
	}
	if err := json.NewDecoder(relaxedProfileResp.Body).Decode(&relaxedProfilePayload); err != nil {
		t.Fatalf("decode relaxed profile payload: %v", err)
	}
	if relaxedProfilePayload.AlertProfile != "relaxed" || relaxedProfilePayload.Thresholds.DeadLetter != 5 {
		t.Fatalf("unexpected relaxed profile payload: %+v", relaxedProfilePayload)
	}
	if relaxedProfilePayload.EffectiveAlertProfile != "relaxed" {
		t.Fatalf("expected effectiveAlertProfile=relaxed without threshold overrides, got %q", relaxedProfilePayload.EffectiveAlertProfile)
	}
	if relaxedProfilePayload.AlertTotals.Total != 0 || len(relaxedProfilePayload.Alerts) != 0 {
		t.Fatalf("expected no alerts for relaxed profile single dead-letter payload, got totals=%+v alerts=%+v", relaxedProfilePayload.AlertTotals, relaxedProfilePayload.Alerts)
	}

	summaryOnlyAlertsResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?workspaceId=ws_admin_ingress_alert&includeAlerts=false",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_ingress_alert_2b",
		},
	})
	if summaryOnlyAlertsResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for includeAlerts=false payload, got %d (%s)", summaryOnlyAlertsResp.Code, summaryOnlyAlertsResp.Body.String())
	}
	var summaryOnlyAlertsPayload struct {
		AlertsTruncated bool `json:"alertsTruncated"`
		AlertTotals     struct {
			Total    int            `json:"total"`
			Critical int            `json:"critical"`
			ByType   map[string]int `json:"byType"`
		} `json:"alertTotals"`
		Alerts []map[string]any `json:"alerts"`
	}
	if err := json.NewDecoder(summaryOnlyAlertsResp.Body).Decode(&summaryOnlyAlertsPayload); err != nil {
		t.Fatalf("decode includeAlerts=false payload: %v", err)
	}
	if summaryOnlyAlertsPayload.AlertsTruncated {
		t.Fatalf("expected alertsTruncated=false when includeAlerts=false")
	}
	if len(summaryOnlyAlertsPayload.Alerts) != 0 {
		t.Fatalf("expected zero alerts when includeAlerts=false, got %+v", summaryOnlyAlertsPayload.Alerts)
	}
	if summaryOnlyAlertsPayload.AlertTotals.Total < 1 || summaryOnlyAlertsPayload.AlertTotals.Critical < 1 || summaryOnlyAlertsPayload.AlertTotals.ByType["dead_letters"] < 1 {
		t.Fatalf("expected alertTotals to remain available when includeAlerts=false, got %+v", summaryOnlyAlertsPayload.AlertTotals)
	}

	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/ingress?workspaceId=ws_admin_ingress_alert",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_ingress_alert_2",
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin ingress alert endpoint, got %d (%s)", resp.Code, resp.Body.String())
	}
	var payload struct {
		AlertTotals struct {
			Total    int            `json:"total"`
			Critical int            `json:"critical"`
			Warning  int            `json:"warning"`
			ByType   map[string]int `json:"byType"`
		} `json:"alertTotals"`
		AlertsTruncated bool `json:"alertsTruncated"`
		Alerts          []struct {
			WorkspaceID string `json:"workspaceId"`
			Type        string `json:"type"`
			Severity    string `json:"severity"`
		} `json:"alerts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode admin ingress alert payload: %v", err)
	}
	found := false
	for _, alert := range payload.Alerts {
		if alert.WorkspaceID == "ws_admin_ingress_alert" && alert.Type == "dead_letters" && alert.Severity == "critical" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected dead_letters critical alert in payload, got %+v", payload.Alerts)
	}
	if payload.AlertTotals.Total < 1 || payload.AlertTotals.Critical < 1 || payload.AlertTotals.ByType["dead_letters"] < 1 {
		t.Fatalf("expected dead-letter alert totals in payload, got %+v", payload.AlertTotals)
	}
	if payload.AlertsTruncated {
		t.Fatalf("expected alertsTruncated=false for single-alert payload")
	}
}

func TestAdminSyncEndpoint(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{
		MaxEnvelopeAttempts: 1,
		EnvelopeRetryDelay:  5 * time.Millisecond,
		Adapters: []relayfile.ProviderAdapter{
			serverFailingAdapter{provider: "customdead"},
		},
	})
	t.Cleanup(store.Close)
	server := NewServer(store)

	_, err := store.IngestEnvelope(relayfile.WebhookEnvelopeRequest{
		EnvelopeID:    "env_admin_sync_healthy_1",
		WorkspaceID:   "ws_admin_sync_healthy",
		Provider:      "notion",
		DeliveryID:    "delivery_admin_sync_healthy_1",
		ReceivedAt:    time.Now().UTC().Format(time.RFC3339Nano),
		Payload:       map[string]any{"type": "sync"},
		CorrelationID: "corr_admin_sync_healthy_1",
	})
	if err != nil {
		t.Fatalf("ingest healthy sync envelope failed: %v", err)
	}
	_, err = store.IngestEnvelope(relayfile.WebhookEnvelopeRequest{
		EnvelopeID:    "env_admin_sync_error_1",
		WorkspaceID:   "ws_admin_sync_error",
		Provider:      "customdead",
		DeliveryID:    "delivery_admin_sync_error_1",
		ReceivedAt:    time.Now().UTC().Format(time.RFC3339Nano),
		Payload:       map[string]any{"type": "customdead.event"},
		CorrelationID: "corr_admin_sync_error_1",
	})
	if err != nil {
		t.Fatalf("ingest error sync envelope failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		status, statusErr := store.GetSyncStatus("ws_admin_sync_error", "customdead")
		if statusErr != nil {
			t.Fatalf("sync status lookup failed: %v", statusErr)
		}
		if len(status.Providers) == 1 && status.Providers[0].DeadLetteredEnvelopes >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	adminToken := mustTestJWT(
		t,
		"dev-secret",
		"ws_admin_sync_healthy",
		"Lead",
		[]string{"admin:read"},
		time.Now().Add(time.Hour),
	)
	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_sync_2",
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin sync endpoint, got %d (%s)", resp.Code, resp.Body.String())
	}
	var payload struct {
		WorkspaceCount             int      `json:"workspaceCount"`
		ReturnedWorkspaceCount     int      `json:"returnedWorkspaceCount"`
		WorkspaceIDs               []string `json:"workspaceIds"`
		NextCursor                 *string  `json:"nextCursor"`
		ProviderStatusCount        int      `json:"providerStatusCount"`
		ErrorCount                 int      `json:"errorCount"`
		DeadLetteredEnvelopesTotal int      `json:"deadLetteredEnvelopesTotal"`
		Thresholds                 struct {
			StatusError           int `json:"statusError"`
			LagSeconds            int `json:"lagSeconds"`
			DeadLetteredEnvelopes int `json:"deadLetteredEnvelopes"`
			DeadLetteredOps       int `json:"deadLetteredOps"`
		} `json:"thresholds"`
		AlertTotals struct {
			Total    int            `json:"total"`
			Critical int            `json:"critical"`
			Warning  int            `json:"warning"`
			ByType   map[string]int `json:"byType"`
		} `json:"alertTotals"`
		AlertsTruncated bool                            `json:"alertsTruncated"`
		Alerts          []map[string]any                `json:"alerts"`
		FailureCodes    map[string]int                  `json:"failureCodes"`
		Workspaces      map[string]relayfile.SyncStatus `json:"workspaces"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode admin sync payload: %v", err)
	}
	if payload.WorkspaceCount < 2 {
		t.Fatalf("expected at least two workspaces in admin sync payload, got %d", payload.WorkspaceCount)
	}
	if payload.ReturnedWorkspaceCount < 2 {
		t.Fatalf("expected at least two returned workspaces in admin sync payload, got %d", payload.ReturnedWorkspaceCount)
	}
	if len(payload.WorkspaceIDs) != payload.ReturnedWorkspaceCount || payload.NextCursor != nil {
		t.Fatalf("unexpected workspace pagination payload: ids=%d returned=%d nextCursor=%v", len(payload.WorkspaceIDs), payload.ReturnedWorkspaceCount, payload.NextCursor)
	}
	if payload.ProviderStatusCount < 2 {
		t.Fatalf("expected at least two provider statuses in admin sync payload, got %d", payload.ProviderStatusCount)
	}
	if payload.ErrorCount < 1 || payload.DeadLetteredEnvelopesTotal < 1 || payload.FailureCodes["unknown"] < 1 {
		t.Fatalf("expected aggregated error counters in admin sync payload, got %+v", payload)
	}
	if payload.Thresholds.StatusError != 1 || payload.Thresholds.LagSeconds != 30 || payload.Thresholds.DeadLetteredEnvelopes != 1 || payload.Thresholds.DeadLetteredOps != 1 {
		t.Fatalf("unexpected default admin sync thresholds: %+v", payload.Thresholds)
	}
	if payload.AlertTotals.Total < 2 || payload.AlertTotals.Critical < 2 || payload.AlertTotals.ByType["status_error"] < 1 || payload.AlertTotals.ByType["dead_lettered_envelopes"] < 1 {
		t.Fatalf("expected status_error and dead_lettered_envelopes alerts in admin sync payload, got %+v", payload.AlertTotals)
	}
	if payload.AlertsTruncated {
		t.Fatalf("expected alertsTruncated=false for baseline admin sync payload")
	}
	if len(payload.Alerts) < 2 {
		t.Fatalf("expected at least two admin sync alerts in baseline payload, got %+v", payload.Alerts)
	}
	if _, ok := payload.Workspaces["ws_admin_sync_healthy"]; !ok {
		t.Fatalf("expected ws_admin_sync_healthy in admin sync payload")
	}
	if _, ok := payload.Workspaces["ws_admin_sync_error"]; !ok {
		t.Fatalf("expected ws_admin_sync_error in admin sync payload")
	}
	summaryOnlyResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync?includeWorkspaces=false&cursor=missing_workspace&limit=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_sync_2_summary_only",
		},
	})
	if summaryOnlyResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for summary-only admin sync endpoint, got %d (%s)", summaryOnlyResp.Code, summaryOnlyResp.Body.String())
	}
	var summaryOnlyPayload struct {
		WorkspaceCount         int                             `json:"workspaceCount"`
		ReturnedWorkspaceCount int                             `json:"returnedWorkspaceCount"`
		WorkspaceIDs           []string                        `json:"workspaceIds"`
		NextCursor             *string                         `json:"nextCursor"`
		Workspaces             map[string]relayfile.SyncStatus `json:"workspaces"`
	}
	if err := json.NewDecoder(summaryOnlyResp.Body).Decode(&summaryOnlyPayload); err != nil {
		t.Fatalf("decode summary-only admin sync payload: %v", err)
	}
	if summaryOnlyPayload.WorkspaceCount < 2 || summaryOnlyPayload.ReturnedWorkspaceCount != 0 || len(summaryOnlyPayload.WorkspaceIDs) != 0 || len(summaryOnlyPayload.Workspaces) != 0 || summaryOnlyPayload.NextCursor != nil {
		t.Fatalf("unexpected summary-only admin sync payload: %+v", summaryOnlyPayload)
	}
	pageOneResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync?limit=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_sync_2_page_one",
		},
	})
	if pageOneResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for page one admin sync endpoint, got %d (%s)", pageOneResp.Code, pageOneResp.Body.String())
	}
	var pageOnePayload struct {
		WorkspaceCount         int      `json:"workspaceCount"`
		ReturnedWorkspaceCount int      `json:"returnedWorkspaceCount"`
		WorkspaceIDs           []string `json:"workspaceIds"`
		NextCursor             *string  `json:"nextCursor"`
	}
	if err := json.NewDecoder(pageOneResp.Body).Decode(&pageOnePayload); err != nil {
		t.Fatalf("decode page one admin sync payload: %v", err)
	}
	if pageOnePayload.WorkspaceCount < 2 || pageOnePayload.ReturnedWorkspaceCount != 1 || len(pageOnePayload.WorkspaceIDs) != 1 || pageOnePayload.NextCursor == nil {
		t.Fatalf("unexpected page one admin sync payload: %+v", pageOnePayload)
	}
	pageTwoResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync?limit=1&cursor=" + *pageOnePayload.NextCursor,
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_sync_2_page_two",
		},
	})
	if pageTwoResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for page two admin sync endpoint, got %d (%s)", pageTwoResp.Code, pageTwoResp.Body.String())
	}
	var pageTwoPayload struct {
		ReturnedWorkspaceCount int      `json:"returnedWorkspaceCount"`
		WorkspaceIDs           []string `json:"workspaceIds"`
	}
	if err := json.NewDecoder(pageTwoResp.Body).Decode(&pageTwoPayload); err != nil {
		t.Fatalf("decode page two admin sync payload: %v", err)
	}
	if pageTwoPayload.ReturnedWorkspaceCount != 1 || len(pageTwoPayload.WorkspaceIDs) != 1 {
		t.Fatalf("unexpected page two admin sync payload: %+v", pageTwoPayload)
	}
	if pageTwoPayload.WorkspaceIDs[0] == pageOnePayload.WorkspaceIDs[0] {
		t.Fatalf("expected page two workspace id to differ from page one for admin sync endpoint")
	}
	invalidCursorResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync?limit=1&cursor=missing_workspace",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_sync_bad_cursor",
		},
	})
	if invalidCursorResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid admin sync cursor, got %d (%s)", invalidCursorResp.Code, invalidCursorResp.Body.String())
	}

	filteredResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync?provider=customdead&nonZeroOnly=true",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_sync_3",
		},
	})
	if filteredResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for provider-filtered admin sync endpoint, got %d (%s)", filteredResp.Code, filteredResp.Body.String())
	}
	var filteredPayload struct {
		WorkspaceCount      int                             `json:"workspaceCount"`
		ProviderStatusCount int                             `json:"providerStatusCount"`
		Workspaces          map[string]relayfile.SyncStatus `json:"workspaces"`
	}
	if err := json.NewDecoder(filteredResp.Body).Decode(&filteredPayload); err != nil {
		t.Fatalf("decode provider-filtered admin sync payload: %v", err)
	}
	if filteredPayload.WorkspaceCount != 1 || filteredPayload.ProviderStatusCount != 1 {
		t.Fatalf("unexpected provider-filtered admin sync summary: %+v", filteredPayload)
	}
	if _, ok := filteredPayload.Workspaces["ws_admin_sync_error"]; !ok {
		t.Fatalf("expected ws_admin_sync_error in provider-filtered admin sync payload, got %+v", filteredPayload.Workspaces)
	}
	summaryOnlyAlertsResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync?workspaceId=ws_admin_sync_error&includeAlerts=false",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_sync_4",
		},
	})
	if summaryOnlyAlertsResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for includeAlerts=false admin sync endpoint, got %d (%s)", summaryOnlyAlertsResp.Code, summaryOnlyAlertsResp.Body.String())
	}
	var summaryOnlyAlertsPayload struct {
		AlertTotals struct {
			Total    int            `json:"total"`
			Critical int            `json:"critical"`
			ByType   map[string]int `json:"byType"`
		} `json:"alertTotals"`
		AlertsTruncated bool             `json:"alertsTruncated"`
		Alerts          []map[string]any `json:"alerts"`
	}
	if err := json.NewDecoder(summaryOnlyAlertsResp.Body).Decode(&summaryOnlyAlertsPayload); err != nil {
		t.Fatalf("decode includeAlerts=false admin sync payload: %v", err)
	}
	if summaryOnlyAlertsPayload.AlertsTruncated {
		t.Fatalf("expected alertsTruncated=false when includeAlerts=false for admin sync")
	}
	if len(summaryOnlyAlertsPayload.Alerts) != 0 {
		t.Fatalf("expected no alerts when includeAlerts=false for admin sync, got %+v", summaryOnlyAlertsPayload.Alerts)
	}
	if summaryOnlyAlertsPayload.AlertTotals.Total < 2 || summaryOnlyAlertsPayload.AlertTotals.Critical < 2 || summaryOnlyAlertsPayload.AlertTotals.ByType["status_error"] < 1 {
		t.Fatalf("expected alert totals to remain when includeAlerts=false for admin sync, got %+v", summaryOnlyAlertsPayload.AlertTotals)
	}
	truncatedAlertsResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync?workspaceId=ws_admin_sync_error&maxAlerts=1",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_sync_5",
		},
	})
	if truncatedAlertsResp.Code != http.StatusOK {
		t.Fatalf("expected 200 for truncated admin sync alert payload, got %d (%s)", truncatedAlertsResp.Code, truncatedAlertsResp.Body.String())
	}
	var truncatedAlertsPayload struct {
		AlertsTruncated bool `json:"alertsTruncated"`
		AlertTotals     struct {
			Total int `json:"total"`
		} `json:"alertTotals"`
		Alerts []map[string]any `json:"alerts"`
	}
	if err := json.NewDecoder(truncatedAlertsResp.Body).Decode(&truncatedAlertsPayload); err != nil {
		t.Fatalf("decode truncated admin sync alert payload: %v", err)
	}
	if !truncatedAlertsPayload.AlertsTruncated {
		t.Fatalf("expected alertsTruncated=true for admin sync maxAlerts=1 payload")
	}
	if truncatedAlertsPayload.AlertTotals.Total < 2 || len(truncatedAlertsPayload.Alerts) != 1 {
		t.Fatalf("expected admin sync alert totals to remain untruncated with one returned alert, got totals=%+v alerts=%+v", truncatedAlertsPayload.AlertTotals, truncatedAlertsPayload.Alerts)
	}

	invalidNonZeroOnlyResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync?nonZeroOnly=maybe",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_sync_bad_nonzero",
		},
	})
	if invalidNonZeroOnlyResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid admin sync nonZeroOnly, got %d (%s)", invalidNonZeroOnlyResp.Code, invalidNonZeroOnlyResp.Body.String())
	}
	invalidIncludeWorkspacesResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync?includeWorkspaces=maybe",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_sync_bad_include_workspaces",
		},
	})
	if invalidIncludeWorkspacesResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid admin sync includeWorkspaces, got %d (%s)", invalidIncludeWorkspacesResp.Code, invalidIncludeWorkspacesResp.Body.String())
	}
	invalidLagThresholdResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync?lagSecondsThreshold=0",
		headers: map[string]string{
			"Authorization":    "Bearer " + adminToken,
			"X-Correlation-Id": "corr_admin_sync_bad_lag_threshold",
		},
	})
	if invalidLagThresholdResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid admin sync lagSecondsThreshold, got %d (%s)", invalidLagThresholdResp.Code, invalidLagThresholdResp.Body.String())
	}

	deniedToken := mustTestJWT(
		t,
		"dev-secret",
		"ws_admin_sync_healthy",
		"Worker1",
		[]string{"sync:read"},
		time.Now().Add(time.Hour),
	)
	deniedResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/admin/sync",
		headers: map[string]string{
			"Authorization":    "Bearer " + deniedToken,
			"X-Correlation-Id": "corr_admin_sync_denied",
		},
	})
	if deniedResp.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for missing admin scope on admin sync endpoint, got %d (%s)", deniedResp.Code, deniedResp.Body.String())
	}
}

func TestInternalIngressAppliesToFilesystemAPI(t *testing.T) {
	server := NewServer(relayfile.NewStore())

	envelope := map[string]any{
		"envelopeId":  "env_apply_api_1",
		"workspaceId": "ws_apply_api",
		"provider":    "external",
		"deliveryId":  "delivery_apply_api_1",
		"receivedAt":  time.Now().UTC().Format(time.RFC3339),
		"payload": map[string]any{
			"event_type": "file.created",
			"path":       "/documents/Ingress.md",
			"content":    "# ingress",
		},
		"correlationId": "corr_apply_api_1",
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	sig := mustHMAC("dev-internal-secret", ts+"\n"+string(body))

	ingestResp := doRawRequest(t, server, rawRequest{
		method: http.MethodPost,
		path:   "/v1/internal/webhook-envelopes",
		headers: map[string]string{
			"X-Correlation-Id":  "corr_apply_api_1",
			"X-Relay-Timestamp": ts,
			"X-Relay-Signature": sig,
			"Content-Type":      "application/json",
		},
		body: body,
	})
	if ingestResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 ingest, got %d (%s)", ingestResp.Code, ingestResp.Body.String())
	}

	readToken := mustTestJWT(t, "dev-secret", "ws_apply_api", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		readResp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_apply_api/fs/file?path=/documents/Ingress.md",
			headers: map[string]string{
				"Authorization":    "Bearer " + readToken,
				"X-Correlation-Id": "corr_apply_api_2",
			},
		})
		if readResp.Code == http.StatusOK {
			var file relayfile.File
			if err := json.NewDecoder(readResp.Body).Decode(&file); err != nil {
				t.Fatalf("decode file: %v", err)
			}
			if file.Content == "# ingress" {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected ingested envelope to be visible via fs read API")
}

func TestRateLimitingByWorkspaceAndAgent(t *testing.T) {
	server := mustNewServerWithConfig(t, relayfile.NewStore(), ServerConfig{
		InternalHMACSecret: "dev-internal-secret",
		RateLimitMax:       2,
		RateLimitWindow:    time.Minute,
	})
	token := mustTestJWT(t, "dev-secret", "ws_rate", "Worker1", []string{"fs:read"}, time.Now().Add(time.Hour))

	for i := 0; i < 2; i++ {
		resp := doRequest(t, server, request{
			method: http.MethodGet,
			path:   "/v1/workspaces/ws_rate/fs/tree?path=/",
			headers: map[string]string{
				"Authorization":    "Bearer " + token,
				"X-Correlation-Id": fmt.Sprintf("corr_rate_%d", i),
			},
		})
		if resp.Code != http.StatusOK {
			t.Fatalf("expected request %d to be allowed, got %d (%s)", i, resp.Code, resp.Body.String())
		}
	}

	denied := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_rate/fs/tree?path=/",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_rate_denied",
		},
	})
	if denied.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after rate limit exceeded, got %d (%s)", denied.Code, denied.Body.String())
	}
	if denied.Header().Get("Retry-After") != "60" {
		t.Fatalf("expected Retry-After=60 on rate limit response, got %q", denied.Header().Get("Retry-After"))
	}
}

func TestParseBoundedInt(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		fallback int
		min      int
		max      int
		want     int
	}{
		{
			name:     "empty uses fallback",
			raw:      "",
			fallback: 100,
			min:      1,
			max:      1000,
			want:     100,
		},
		{
			name:     "valid value",
			raw:      "250",
			fallback: 100,
			min:      1,
			max:      1000,
			want:     250,
		},
		{
			name:     "non numeric uses fallback",
			raw:      "abc",
			fallback: 100,
			min:      1,
			max:      1000,
			want:     100,
		},
		{
			name:     "below min uses fallback",
			raw:      "0",
			fallback: 100,
			min:      1,
			max:      1000,
			want:     100,
		},
		{
			name:     "above max clamps",
			raw:      "5000",
			fallback: 100,
			min:      1,
			max:      1000,
			want:     1000,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseBoundedInt(tc.raw, tc.fallback, tc.min, tc.max)
			if got != tc.want {
				t.Fatalf("expected %d, got %d", tc.want, got)
			}
		})
	}
}

func TestParseBoundedFloat(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		fallback float64
		min      float64
		max      float64
		want     float64
	}{
		{
			name:     "empty uses fallback",
			raw:      "",
			fallback: 0.05,
			min:      0,
			max:      1,
			want:     0.05,
		},
		{
			name:     "valid value",
			raw:      "0.2",
			fallback: 0.05,
			min:      0,
			max:      1,
			want:     0.2,
		},
		{
			name:     "non numeric uses fallback",
			raw:      "oops",
			fallback: 0.05,
			min:      0,
			max:      1,
			want:     0.05,
		},
		{
			name:     "below min clamps",
			raw:      "-1",
			fallback: 0.05,
			min:      0,
			max:      1,
			want:     0,
		},
		{
			name:     "above max clamps",
			raw:      "5",
			fallback: 0.05,
			min:      0,
			max:      1,
			want:     1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseBoundedFloat(tc.raw, tc.fallback, tc.min, tc.max)
			if got != tc.want {
				t.Fatalf("expected %f, got %f", tc.want, got)
			}
		})
	}
}

func TestParseBool(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		fallback bool
		want     bool
	}{
		{name: "empty uses fallback", raw: "", fallback: false, want: false},
		{name: "valid true", raw: "true", fallback: false, want: true},
		{name: "valid false", raw: "false", fallback: true, want: false},
		{name: "valid numeric true", raw: "1", fallback: false, want: true},
		{name: "invalid uses fallback", raw: "oops", fallback: true, want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseBool(tc.raw, tc.fallback)
			if got != tc.want {
				t.Fatalf("expected %t, got %t", tc.want, got)
			}
		})
	}
}

func TestParseOptionalBoundedInt(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		fallback int
		min      int
		max      int
		want     int
		wantErr  bool
	}{
		{name: "empty uses fallback", raw: "", fallback: 3, min: 1, max: 10, want: 3},
		{name: "valid value", raw: "5", fallback: 3, min: 1, max: 10, want: 5},
		{name: "non numeric errors", raw: "oops", fallback: 3, min: 1, max: 10, wantErr: true},
		{name: "below min errors", raw: "0", fallback: 3, min: 1, max: 10, wantErr: true},
		{name: "above max errors", raw: "11", fallback: 3, min: 1, max: 10, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseOptionalBoundedInt(tc.raw, tc.fallback, tc.min, tc.max)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (value=%d)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if got != tc.want {
				t.Fatalf("expected %d, got %d", tc.want, got)
			}
		})
	}
}

func TestParseOptionalBoundedFloat(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		fallback float64
		min      float64
		max      float64
		want     float64
		wantErr  bool
	}{
		{name: "empty uses fallback", raw: "", fallback: 0.25, min: 0, max: 1, want: 0.25},
		{name: "valid value", raw: "0.75", fallback: 0.25, min: 0, max: 1, want: 0.75},
		{name: "non numeric errors", raw: "oops", fallback: 0.25, min: 0, max: 1, wantErr: true},
		{name: "below min errors", raw: "-0.1", fallback: 0.25, min: 0, max: 1, wantErr: true},
		{name: "above max errors", raw: "1.1", fallback: 0.25, min: 0, max: 1, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseOptionalBoundedFloat(tc.raw, tc.fallback, tc.min, tc.max)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (value=%f)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if got != tc.want {
				t.Fatalf("expected %f, got %f", tc.want, got)
			}
		})
	}
}

func TestParseOptionalBool(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		fallback bool
		want     bool
		wantErr  bool
	}{
		{name: "empty uses fallback", raw: "", fallback: true, want: true},
		{name: "valid true", raw: "true", fallback: false, want: true},
		{name: "valid false", raw: "false", fallback: true, want: false},
		{name: "invalid errors", raw: "maybe", fallback: true, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseOptionalBool(tc.raw, tc.fallback)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (value=%t)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if got != tc.want {
				t.Fatalf("expected %t, got %t", tc.want, got)
			}
		})
	}
}

// Tests for Phase 1: Generic webhook ingestion API (provider-agnostic)

func TestGenericWebhookIngestion(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	token := mustTestJWT(t, "dev-secret", "ws_1", "Worker1", []string{"fs:read", "fs:write", "sync:read", "sync:trigger"}, time.Now().Add(time.Hour))

	// Test 1: Ingest generic webhook with provider="notion"
	ingestResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_1/webhooks/ingest",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_webhook_1",
		},
		body: map[string]any{
			"provider":   "notion",
			"event_type": "file.updated",
			"path":       "/documents/page123.md",
			"data": map[string]any{
				"content": "# Updated Page",
				"title":   "Page 123",
			},
			"delivery_id": "evt_123",
			"timestamp":   time.Now().UTC().Format(time.RFC3339),
		},
	})

	if ingestResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d (%s)", ingestResp.Code, ingestResp.Body.String())
	}

	var queuedResp relayfile.QueuedResponse
	if err := json.NewDecoder(ingestResp.Body).Decode(&queuedResp); err != nil {
		t.Fatalf("failed to decode queued response: %v", err)
	}
	if queuedResp.Status != "queued" {
		t.Fatalf("expected status 'queued', got %q", queuedResp.Status)
	}
	if queuedResp.ID == "" {
		t.Fatalf("expected envelope ID in response")
	}
}

func TestGenericWebhookIngestionMultipleProviders(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	token := mustTestJWT(t, "dev-secret", "ws_1", "Worker1", []string{"fs:read", "fs:write", "sync:read", "sync:trigger"}, time.Now().Add(time.Hour))

	testCases := []struct {
		name      string
		provider  string
		eventType string
	}{
		{
			name:      "Notion provider",
			provider:  "notion",
			eventType: "file.updated",
		},
		{
			name:      "Salesforce provider",
			provider:  "salesforce",
			eventType: "object.changed",
		},
		{
			name:      "Generic provider",
			provider:  "custom",
			eventType: "custom.event",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ingestResp := doRequest(t, server, request{
				method: http.MethodPost,
				path:   "/v1/workspaces/ws_1/webhooks/ingest",
				headers: map[string]string{
					"Authorization":    "Bearer " + token,
					"X-Correlation-Id": "corr_webhook_" + tc.provider,
				},
				body: map[string]any{
					"provider":   tc.provider,
					"event_type": tc.eventType,
					"path":       "/path/to/file",
					"data": map[string]any{
						"key": "value",
					},
					"delivery_id": "evt_" + tc.provider,
					"timestamp":   time.Now().UTC().Format(time.RFC3339),
				},
			})

			if ingestResp.Code != http.StatusAccepted {
				t.Fatalf("expected 202 Accepted, got %d (%s)", ingestResp.Code, ingestResp.Body.String())
			}
		})
	}
}

func TestGenericWebhookIngestionMissingFields(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	token := mustTestJWT(t, "dev-secret", "ws_1", "Worker1", []string{"fs:read", "fs:write", "sync:read", "sync:trigger"}, time.Now().Add(time.Hour))

	testCases := []struct {
		name   string
		body   map[string]any
		expect int
	}{
		{
			name: "Missing provider",
			body: map[string]any{
				"event_type":  "file.updated",
				"path":        "/doc.md",
				"data":        map[string]any{},
				"delivery_id": "evt_1",
				"timestamp":   time.Now().UTC().Format(time.RFC3339),
			},
			expect: http.StatusBadRequest,
		},
		{
			name: "Missing event_type",
			body: map[string]any{
				"provider":    "notion",
				"path":        "/doc.md",
				"data":        map[string]any{},
				"delivery_id": "evt_1",
				"timestamp":   time.Now().UTC().Format(time.RFC3339),
			},
			expect: http.StatusBadRequest,
		},
		{
			name: "Missing path",
			body: map[string]any{
				"provider":    "notion",
				"event_type":  "file.updated",
				"data":        map[string]any{},
				"delivery_id": "evt_1",
				"timestamp":   time.Now().UTC().Format(time.RFC3339),
			},
			expect: http.StatusBadRequest,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resp := doRequest(t, server, request{
				method: http.MethodPost,
				path:   "/v1/workspaces/ws_1/webhooks/ingest",
				headers: map[string]string{
					"Authorization":    "Bearer " + token,
					"X-Correlation-Id": "corr_webhook_test",
				},
				body: tc.body,
			})

			if resp.Code != tc.expect {
				t.Fatalf("expected %d, got %d (%s)", tc.expect, resp.Code, resp.Body.String())
			}
		})
	}
}

func TestWritebackQueueAPI(t *testing.T) {
	store := relayfile.NewStore()
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_1", "Worker1", []string{"fs:read", "fs:write", "sync:read", "sync:trigger"}, time.Now().Add(time.Hour))

	// Test 1: Get empty writeback queue
	pendingResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_1/writeback/pending",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_query_1",
		},
	})

	if pendingResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", pendingResp.Code, pendingResp.Body.String())
	}

	var items []map[string]any
	if err := json.NewDecoder(pendingResp.Body).Decode(&items); err != nil {
		t.Fatalf("failed to decode pending response: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected empty queue, got %d items", len(items))
	}
}

func TestGenericPassthroughForUnknownProvider(t *testing.T) {
	server := NewServer(relayfile.NewStore())
	token := mustTestJWT(t, "dev-secret", "ws_1", "Worker1", []string{"fs:read", "fs:write", "sync:read", "sync:trigger"}, time.Now().Add(time.Hour))

	// Ingest a webhook for an unknown provider with generic format
	ingestResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_1/webhooks/ingest",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_generic_1",
		},
		body: map[string]any{
			"provider":   "custom-system",
			"event_type": "file.updated",
			"path":       "/data/record_123.json",
			"data": map[string]any{
				"content":          `{"id": 123, "name": "Test Record"}`,
				"contentType":      "application/json",
				"providerObjectId": "obj_123",
			},
			"delivery_id": "evt_custom_1",
			"timestamp":   time.Now().UTC().Format(time.RFC3339),
		},
	})

	if ingestResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d (%s)", ingestResp.Code, ingestResp.Body.String())
	}

	var queuedResp relayfile.QueuedResponse
	if err := json.NewDecoder(ingestResp.Body).Decode(&queuedResp); err != nil {
		t.Fatalf("failed to decode queued response: %v", err)
	}
	if queuedResp.Status != "queued" {
		t.Fatalf("expected status 'queued', got %q", queuedResp.Status)
	}

	// Wait for async processing
	time.Sleep(50 * time.Millisecond)

	// Verify the file was created via generic processor
	readResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_1/fs/file?path=/data/record_123.json",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_read_1",
		},
	})

	if readResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on read, got %d (%s)", readResp.Code, readResp.Body.String())
	}

	var fileResp map[string]any
	if err := json.NewDecoder(readResp.Body).Decode(&fileResp); err != nil {
		t.Fatalf("failed to decode file response: %v", err)
	}
	if fileResp["path"] != "/data/record_123.json" {
		t.Fatalf("expected path /data/record_123.json, got %v", fileResp["path"])
	}
	if fileResp["content"] != `{"id": 123, "name": "Test Record"}` {
		t.Fatalf("expected content preserved, got %v", fileResp["content"])
	}
}

func TestWritebackQueueACK(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	defer store.Close()
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_1", "Worker1", []string{"fs:read", "fs:write", "sync:read", "sync:trigger", "ops:read", "ops:replay"}, time.Now().Add(time.Hour))

	// Create a file write that will queue a writeback
	writeResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_1/fs/file?path=/test.md",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_write_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     "# Test",
		},
	})

	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}

	var writeResult relayfile.WriteResult
	if err := json.NewDecoder(writeResp.Body).Decode(&writeResult); err != nil {
		t.Fatalf("failed to decode write response: %v", err)
	}

	// Query pending writebacks
	pendingResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_1/writeback/pending",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_query_1",
		},
	})

	if pendingResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", pendingResp.Code, pendingResp.Body.String())
	}

	var items []map[string]any
	if err := json.NewDecoder(pendingResp.Body).Decode(&items); err != nil {
		t.Fatalf("failed to decode pending response: %v", err)
	}
	if len(items) == 0 {
		t.Fatalf("expected writeback items in queue")
	}

	// Get first item and acknowledge it
	item := items[0]
	itemID, ok := item["id"].(string)
	if !ok || itemID == "" {
		t.Fatalf("expected item id in response")
	}

	ackResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_1/writeback/" + itemID + "/ack",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ack_1",
		},
		body: map[string]any{
			"success": true,
		},
	})

	if ackResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on ack, got %d (%s)", ackResp.Code, ackResp.Body.String())
	}

	opResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_1/ops/" + itemID,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ack_2",
		},
	})
	if opResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK fetching op after ack, got %d (%s)", opResp.Code, opResp.Body.String())
	}
	var op relayfile.OperationStatus
	if err := json.NewDecoder(opResp.Body).Decode(&op); err != nil {
		t.Fatalf("failed to decode op response: %v", err)
	}
	if op.Status != "succeeded" {
		t.Fatalf("expected acked op to be succeeded, got %q", op.Status)
	}

	pendingAfterResp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_1/writeback/pending",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_query_2",
		},
	})
	if pendingAfterResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK querying pending after ack, got %d (%s)", pendingAfterResp.Code, pendingAfterResp.Body.String())
	}

	var itemsAfter []map[string]any
	if err := json.NewDecoder(pendingAfterResp.Body).Decode(&itemsAfter); err != nil {
		t.Fatalf("failed to decode pending response after ack: %v", err)
	}
	for _, pending := range itemsAfter {
		if pendingID, _ := pending["id"].(string); pendingID == itemID {
			t.Fatalf("expected acked item %q to be filtered from pending writebacks, got %+v", itemID, itemsAfter)
		}
	}
}

// Issue #242: an ack carrying externalId reconciles the agent-authored draft
// (draftFile() rename contract) and reports the disposition.
func TestWritebackAckWithExternalIDReconcilesDraft(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{ExternalWritebackMode: true})
	defer store.Close()
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_1", "Worker1", []string{"fs:read", "fs:write", "sync:read", "sync:trigger"}, time.Now().Add(time.Hour))

	draftPath := "/slack/channels/C0ALQ06AAUT/messages/messages 0e89a031-65f0-480e-a823-ab1d94b324ea.json"
	writeResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_1/fs/file?path=" + url.QueryEscape(draftPath),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_write_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "application/json",
			"content":     `{"text":"hi"}`,
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on draft write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}
	var writeResult relayfile.WriteResult
	if err := json.NewDecoder(writeResp.Body).Decode(&writeResult); err != nil {
		t.Fatalf("failed to decode write response: %v", err)
	}

	ackResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_1/writeback/" + writeResult.OpID + "/ack",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ack_1",
		},
		body: map[string]any{
			"success":    true,
			"externalId": "1780018871.351819",
		},
	})
	if ackResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on ack, got %d (%s)", ackResp.Code, ackResp.Body.String())
	}
	var ackBody map[string]any
	if err := json.NewDecoder(ackResp.Body).Decode(&ackBody); err != nil {
		t.Fatalf("failed to decode ack response: %v", err)
	}
	draft, _ := ackBody["draft"].(map[string]any)
	if draft == nil || draft["action"] != "renamed" {
		t.Fatalf("expected renamed draft disposition, got %v", ackBody)
	}

	readDraft := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_1/fs/file?path=" + url.QueryEscape(draftPath),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_read_1",
		},
	})
	if readDraft.Code != http.StatusNotFound {
		t.Fatalf("expected draft gone after ack, got %d", readDraft.Code)
	}
	canonicalPath := "/slack/channels/C0ALQ06AAUT/messages/1780018871.351819.json"
	readCanonical := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_1/fs/file?path=" + url.QueryEscape(canonicalPath),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_read_2",
		},
	})
	if readCanonical.Code != http.StatusOK {
		t.Fatalf("expected canonical-id file after ack, got %d (%s)", readCanonical.Code, readCanonical.Body.String())
	}
}

// Issue #3033: the provider-style Slack receipt may carry its native ts
// without a duplicated externalId field. The HTTP ack boundary treats that
// receipt as terminal, reconciles locally, and makes a delayed failure replay
// idempotent instead of downgrading delivery or generating another write.
func TestWritebackAckSlackReceiptIsTerminalWithoutExplicitExternalID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		success bool
		body    map[string]any
	}{
		{"delayed failure", false, map[string]any{"error": "late failure"}},
		{"conflicting success", true, map[string]any{"externalId": "999.000002"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{ExternalWritebackMode: true})
			defer store.Close()
			server := NewServer(store)
			token := mustTestJWT(t, "dev-secret", "ws_receipt", "Worker1", []string{"fs:read", "fs:write", "sync:trigger"}, time.Now().Add(time.Hour))

			draftPath := "/slack/channels/CTESTRECEIPT/messages/1786747000_000001/replies/replies 0e89a031-65f0-480e-a823-ab1d94b324ea.json"
			write, err := store.WriteFile(relayfile.WriteRequest{
				WorkspaceID:   "ws_receipt",
				Path:          draftPath,
				IfMatch:       "0",
				ContentType:   "application/json",
				Content:       `{"text":"shipping the fix"}`,
				CorrelationID: "corr_receipt_write",
			})
			if err != nil {
				t.Fatalf("write reply draft: %v", err)
			}

			ack := func(success bool, body map[string]any) map[string]any {
				t.Helper()
				body["success"] = success
				resp := doRequest(t, server, request{
					method: http.MethodPost,
					path:   "/v1/workspaces/ws_receipt/writeback/" + write.OpID + "/ack",
					headers: map[string]string{
						"Authorization":    "Bearer " + token,
						"X-Correlation-Id": "corr_receipt_ack",
					},
					body: body,
				})
				if resp.Code != http.StatusOK {
					t.Fatalf("ack status = %d (%s)", resp.Code, resp.Body.String())
				}
				var decoded map[string]any
				if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
					t.Fatalf("decode ack response: %v", err)
				}
				return decoded
			}

			first := ack(true, map[string]any{
				"providerResult": map[string]any{
					"provider":       "slack",
					"action":         "reply_in_thread",
					"endpoint":       "/chat.postMessage",
					"status":         200,
					"channel":        "CTESTRECEIPT",
					"ts":             "1786747030.233189",
					"acknowledgedAt": "2026-08-14T22:37:11.171Z",
				},
			})
			if first["success"] != true {
				t.Fatalf("successful receipt response = %+v", first)
			}
			draft, _ := first["draft"].(map[string]any)
			if draft == nil || draft["action"] != "renamed" {
				t.Fatalf("Slack ts did not reconcile draft: %+v", first)
			}
			canonicalPath := "/slack/channels/CTESTRECEIPT/messages/1786747000_000001/replies/1786747030.233189.json"
			if _, err := store.ReadFile("ws_receipt", canonicalPath); err != nil {
				t.Fatalf("read receipt-reconciled reply: %v", err)
			}

			replayed := ack(tc.success, tc.body)
			if replayed["success"] != true || replayed["replayed"] != true {
				t.Fatalf("replay contradicted terminal receipt: %+v", replayed)
			}
			op, err := store.GetOperation("ws_receipt", write.OpID)
			if err != nil {
				t.Fatalf("get terminal operation: %v", err)
			}
			if op.Status != "succeeded" || op.LastError != nil || op.ProviderResult["externalId"] != "1786747030.233189" {
				t.Fatalf("terminal operation lost receipt evidence: %+v", op)
			}
		})
	}
}

func TestWritebackAckRejectsMissingSuccess(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{ExternalWritebackMode: true})
	defer store.Close()
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_1", "Worker1", []string{"fs:write", "sync:read", "sync:trigger"}, time.Now().Add(time.Hour))

	writeResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_1/fs/file?path=" + url.QueryEscape("/slack/channels/C0ALQ06AAUT/messages/messages 0e89a031-65f0-480e-a823-ab1d94b324ea.json"),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_write_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "application/json",
			"content":     `{"text":"hi"}`,
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on draft write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}
	var writeResult relayfile.WriteResult
	if err := json.NewDecoder(writeResp.Body).Decode(&writeResult); err != nil {
		t.Fatalf("failed to decode write response: %v", err)
	}

	ackResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_1/writeback/" + writeResult.OpID + "/ack",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ack_1",
		},
		body: map[string]any{"error": "missing success"},
	})
	if ackResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on malformed ack, got %d (%s)", ackResp.Code, ackResp.Body.String())
	}
	ops, err := store.ListOperations("ws_1", "", "", "", "", 10)
	if err != nil {
		t.Fatalf("list operations failed: %v", err)
	}
	if len(ops.Items) != 1 || ops.Items[0].Status != "pending" {
		t.Fatalf("malformed ack must leave operation pending, got %+v", ops.Items)
	}
}

// Issue #242: POST /writeback/sweep-drafts drains accumulated draft residue.
func TestWritebackSweepDraftsEndpoint(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{ExternalWritebackMode: true})
	defer store.Close()
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_1", "Worker1", []string{"fs:read", "fs:write", "sync:read", "sync:trigger"}, time.Now().Add(time.Hour))

	draftPath := "/slack/channels/C0ALQ06AAUT/messages/messages 0e89a031-65f0-480e-a823-ab1d94b324ea.json"
	writeResp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/ws_1/fs/file?path=" + url.QueryEscape(draftPath),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_write_1",
			"If-Match":         "0",
		},
		body: map[string]any{
			"contentType": "application/json",
			"content":     `{"text":"old"}`,
		},
	})
	if writeResp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on draft write, got %d (%s)", writeResp.Code, writeResp.Body.String())
	}
	var writeResult relayfile.WriteResult
	if err := json.NewDecoder(writeResp.Body).Decode(&writeResult); err != nil {
		t.Fatalf("failed to decode write response: %v", err)
	}
	// Mark the writeback delivered (legacy path, no externalId) so the file
	// becomes residue rather than an in-flight draft.
	ackResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_1/writeback/" + writeResult.OpID + "/ack",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_ack_1",
		},
		body: map[string]any{"success": true},
	})
	if ackResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on ack, got %d (%s)", ackResp.Code, ackResp.Body.String())
	}

	// Default is a dry run: candidates reported, nothing removed.
	dryResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_1/writeback/sweep-drafts",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_sweep_1",
		},
		body: map[string]any{},
	})
	if dryResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on dry-run sweep, got %d (%s)", dryResp.Code, dryResp.Body.String())
	}
	var dryResult relayfile.SweepDraftsResult
	if err := json.NewDecoder(dryResp.Body).Decode(&dryResult); err != nil {
		t.Fatalf("failed to decode sweep response: %v", err)
	}
	if !dryResult.DryRun || len(dryResult.Removed) != 1 || dryResult.Removed[0].Path != draftPath {
		t.Fatalf("unexpected dry-run result: %+v", dryResult)
	}

	applyResp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_1/writeback/sweep-drafts",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_sweep_2",
		},
		body: map[string]any{"apply": true},
	})
	if applyResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on apply sweep, got %d (%s)", applyResp.Code, applyResp.Body.String())
	}
	var applyResult relayfile.SweepDraftsResult
	if err := json.NewDecoder(applyResp.Body).Decode(&applyResult); err != nil {
		t.Fatalf("failed to decode sweep response: %v", err)
	}
	if applyResult.DryRun || len(applyResult.Removed) != 1 {
		t.Fatalf("unexpected apply result: %+v", applyResult)
	}

	readDraft := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/ws_1/fs/file?path=" + url.QueryEscape(draftPath),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_read_1",
		},
	})
	if readDraft.Code != http.StatusNotFound {
		t.Fatalf("expected residue gone after apply sweep, got %d", readDraft.Code)
	}
}

type request struct {
	method  string
	path    string
	headers map[string]string
	body    map[string]any
}

type rawRequest struct {
	method  string
	path    string
	headers map[string]string
	body    []byte
}

func doRequest(t *testing.T, server http.Handler, r request) *httptest.ResponseRecorder {
	t.Helper()
	var bodyBytes []byte
	if r.body != nil {
		data, err := json.Marshal(r.body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		bodyBytes = data
	}
	req := httptest.NewRequest(r.method, r.path, bytes.NewReader(bodyBytes))
	for k, v := range r.headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	return rec
}

func doRawRequest(t *testing.T, server http.Handler, r rawRequest) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(r.method, r.path, bytes.NewReader(r.body))
	for k, v := range r.headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	return rec
}

func newForkTestServer(t *testing.T) http.Handler {
	t.Helper()
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	return NewServer(store)
}

func TestCheckpointSealHTTPServerComputesAndConsumesAuthoritativeSeal(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	write, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: "ws_checkpoint_http",
		Path:        "/sessions/transcript.jsonl",
		IfMatch:     "0",
		Content:     "turn one\n",
	})
	if err != nil {
		t.Fatalf("seed checkpoint file: %v", err)
	}
	contentHash := sha256.Sum256([]byte("turn one\n"))
	digest, err := relayfile.ComputeCheckpointDigest("/sessions", []relayfile.CheckpointDigestEntry{{
		Path: "/sessions/transcript.jsonl", Revision: write.TargetRevision, ContentHash: fmt.Sprintf("%x", contentHash[:]),
	}})
	if err != nil {
		t.Fatalf("compute checkpoint digest: %v", err)
	}
	server := NewServer(store)
	fullToken := mustTestJWT(t, "dev-secret", "ws_checkpoint_http", "LocalController", []string{"fs:read", "fs:write", "sync:trigger"}, time.Now().Add(time.Hour))
	issue := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals",
		headers: map[string]string{
			"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-checkpoint-issue",
		},
		body: map[string]any{"root": "/sessions", "sessionId": "thread-http", "generation": 4, "expectedDigest": digest, "issuanceIdempotencyKey": "issue-http-1"},
	})
	if issue.Code != http.StatusCreated {
		t.Fatalf("issue status = %d: %s", issue.Code, issue.Body.String())
	}
	var seal relayfile.CheckpointSeal
	if err := json.NewDecoder(issue.Body).Decode(&seal); err != nil {
		t.Fatalf("decode issued seal: %v", err)
	}
	if seal.Digest != digest || seal.SealToken == "" || seal.EventCursor == "" {
		t.Fatalf("issued seal = %+v", seal)
	}
	firstToken := seal.SealToken
	retriedIssue := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals",
		headers: map[string]string{
			"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-checkpoint-issue-retry",
		},
		body: map[string]any{"root": "/sessions", "sessionId": "thread-http", "generation": 4, "expectedDigest": digest, "issuanceIdempotencyKey": "issue-http-1"},
	})
	var retriedSeal relayfile.CheckpointSeal
	if retriedIssue.Code != http.StatusCreated || json.NewDecoder(retriedIssue.Body).Decode(&retriedSeal) != nil {
		t.Fatalf("retry issue = %d: %s", retriedIssue.Code, retriedIssue.Body.String())
	}
	if retriedSeal.SealID != seal.SealID || retriedSeal.SealToken == "" || retriedSeal.SealToken == firstToken {
		t.Fatalf("retry did not preserve seal identity and rotate bearer: first=%+v retry=%+v", seal, retriedSeal)
	}
	seal = retriedSeal

	syncOnlyToken := mustTestJWT(t, "dev-secret", "ws_checkpoint_http", "CloudAcquire", []string{"sync:trigger"}, time.Now().Add(time.Hour))
	consumeBody := map[string]any{"sealToken": seal.SealToken, "root": "/sessions", "sessionId": "thread-http", "generation": 4, "consumerIdempotencyKey": "cloud-acquire-http-1"}
	deniedConsume := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/consume",
		headers: map[string]string{
			"Authorization": "Bearer " + syncOnlyToken, "X-Correlation-Id": "corr-checkpoint-consume-no-files",
		},
		body: consumeBody,
	})
	if deniedConsume.Code != http.StatusForbidden {
		t.Fatalf("consume without complete root authority = %d: %s", deniedConsume.Code, deniedConsume.Body.String())
	}
	scopedElsewhereToken := mustTestJWT(t, "dev-secret", "ws_checkpoint_http", "CloudAcquire", []string{"sync:trigger", "relayfile:fs:read:/other/**", "relayfile:fs:write:/other/**"}, time.Now().Add(time.Hour))
	deniedScopedConsume := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/consume",
		headers: map[string]string{
			"Authorization": "Bearer " + scopedElsewhereToken, "X-Correlation-Id": "corr-checkpoint-consume-wrong-scope",
		},
		body: consumeBody,
	})
	if deniedScopedConsume.Code != http.StatusForbidden {
		t.Fatalf("consume with incomplete root authority = %d: %s", deniedScopedConsume.Code, deniedScopedConsume.Body.String())
	}
	cloudToken := mustTestJWT(t, "dev-secret", "ws_checkpoint_http", "CloudAcquire", []string{"fs:read", "fs:write", "sync:trigger"}, time.Now().Add(time.Hour))
	lostTokenConsume := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/consume",
		headers: map[string]string{
			"Authorization": "Bearer " + cloudToken, "X-Correlation-Id": "corr-checkpoint-consume-lost-token",
		},
		body: map[string]any{"sealToken": firstToken, "root": "/sessions", "sessionId": "thread-http", "generation": 4, "consumerIdempotencyKey": "cloud-acquire-lost-token"},
	})
	if lostTokenConsume.Code != http.StatusNotFound {
		t.Fatalf("rotated lost token consume = %d: %s", lostTokenConsume.Code, lostTokenConsume.Body.String())
	}
	consume := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/consume",
		headers: map[string]string{
			"Authorization": "Bearer " + cloudToken, "X-Correlation-Id": "corr-checkpoint-consume",
		},
		body: consumeBody,
	})
	if consume.Code != http.StatusOK {
		t.Fatalf("consume status = %d: %s", consume.Code, consume.Body.String())
	}
	var consumed relayfile.CheckpointSeal
	if err := json.NewDecoder(consume.Body).Decode(&consumed); err != nil {
		t.Fatalf("decode consumed seal: %v", err)
	}
	if consumed.SealToken != "" || consumed.ConsumedAt == "" {
		t.Fatalf("consume must return a safe receipt without sealToken: %+v", consumed)
	}
	recoveryToken := mustTestJWT(t, "dev-secret", "ws_checkpoint_http", "CloudAcquire", []string{"fs:read", "sync:trigger"}, time.Now().Add(2*time.Hour))
	recoverConsume := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/recover-consume",
		headers: map[string]string{
			"Authorization": "Bearer " + recoveryToken, "X-Correlation-Id": "corr-checkpoint-recover-consume",
		},
		body: map[string]any{"root": "/sessions", "sessionId": "thread-http", "generation": 4, "consumerIdempotencyKey": "cloud-acquire-http-1"},
	})
	if recoverConsume.Code != http.StatusOK || strings.Contains(recoverConsume.Body.String(), "sealToken") {
		t.Fatalf("same-principal consume recovery = %d %s", recoverConsume.Code, recoverConsume.Body.String())
	}
	var recovered relayfile.CheckpointSeal
	if err := json.NewDecoder(recoverConsume.Body).Decode(&recovered); err != nil || recovered.SealID != consumed.SealID || recovered.ConsumedAt != consumed.ConsumedAt {
		t.Fatalf("recovered receipt = %+v err=%v", recovered, err)
	}
	otherPrincipalToken := mustTestJWT(t, "dev-secret", "ws_checkpoint_http", "OtherAgent", []string{"fs:read", "fs:write", "sync:trigger"}, time.Now().Add(time.Hour))
	wrongPrincipalRecovery := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/recover-consume",
		headers: map[string]string{
			"Authorization": "Bearer " + otherPrincipalToken, "X-Correlation-Id": "corr-checkpoint-recover-wrong-principal",
		},
		body: map[string]any{"root": "/sessions", "sessionId": "thread-http", "generation": 4, "consumerIdempotencyKey": "cloud-acquire-http-1"},
	})
	if wrongPrincipalRecovery.Code != http.StatusConflict || !strings.Contains(wrongPrincipalRecovery.Body.String(), "checkpoint_consumer_conflict") {
		t.Fatalf("wrong-principal consume recovery = %d %s", wrongPrincipalRecovery.Code, wrongPrincipalRecovery.Body.String())
	}
	verifyBody := map[string]any{
		"sealId": consumed.SealID, "root": consumed.Root, "sessionId": consumed.SessionID,
		"generation": consumed.Generation, "digest": consumed.Digest, "workspaceRevision": consumed.WorkspaceRevision,
		"eventCursor": consumed.EventCursor, "issuedAt": consumed.IssuedAt, "expiresAt": consumed.ExpiresAt, "consumedAt": consumed.ConsumedAt,
	}
	verify := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/verify",
		headers: map[string]string{
			"Authorization": "Bearer " + recoveryToken, "X-Correlation-Id": "corr-checkpoint-verify",
		},
		body: verifyBody,
	})
	if verify.Code != http.StatusOK || strings.Contains(verify.Body.String(), "sealToken") {
		t.Fatalf("verify status = %d, response must not echo seal token: %s", verify.Code, verify.Body.String())
	}
	verifyBody["sealToken"] = seal.SealToken
	verifyWithBearer := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/verify",
		headers: map[string]string{
			"Authorization": "Bearer " + recoveryToken, "X-Correlation-Id": "corr-checkpoint-verify-bearer",
		},
		body: verifyBody,
	})
	if verifyWithBearer.Code != http.StatusBadRequest {
		t.Fatalf("verify accepted sealToken in body: %d %s", verifyWithBearer.Code, verifyWithBearer.Body.String())
	}
	delete(verifyBody, "sealToken")
	verifyWrongPrincipal := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/verify",
		headers: map[string]string{
			"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-checkpoint-verify-wrong-principal",
		},
		body: verifyBody,
	})
	if verifyWrongPrincipal.Code != http.StatusConflict || !strings.Contains(verifyWrongPrincipal.Body.String(), "checkpoint_consumer_conflict") {
		t.Fatalf("verify with wrong principal = %d: %s", verifyWrongPrincipal.Code, verifyWrongPrincipal.Body.String())
	}
	verifyWithoutRead := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/verify",
		headers: map[string]string{
			"Authorization": "Bearer " + syncOnlyToken, "X-Correlation-Id": "corr-checkpoint-verify-no-read",
		},
		body: verifyBody,
	})
	if verifyWithoutRead.Code != http.StatusForbidden {
		t.Fatalf("verify without full-root read authority = %d: %s", verifyWithoutRead.Code, verifyWithoutRead.Body.String())
	}
	replay := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/consume",
		headers: map[string]string{
			"Authorization": "Bearer " + cloudToken, "X-Correlation-Id": "corr-checkpoint-replay",
		},
		body: consumeBody,
	})
	if replay.Code != http.StatusOK {
		t.Fatalf("idempotent replay status = %d: %s", replay.Code, replay.Body.String())
	}
	var replayed relayfile.CheckpointSeal
	if err := json.NewDecoder(replay.Body).Decode(&replayed); err != nil {
		t.Fatalf("decode replayed consume: %v", err)
	}
	if replayed.SealToken != "" || replayed.ConsumedAt != consumed.ConsumedAt || replayed.SealID != consumed.SealID {
		t.Fatalf("consume replay changed or leaked safe receipt: first=%+v replay=%+v", consumed, replayed)
	}
	wrongPrincipalConsume := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/consume",
		headers: map[string]string{
			"Authorization": "Bearer " + otherPrincipalToken, "X-Correlation-Id": "corr-checkpoint-consume-wrong-principal",
		},
		body: consumeBody,
	})
	if wrongPrincipalConsume.Code != http.StatusConflict || !strings.Contains(wrongPrincipalConsume.Body.String(), "checkpoint_consumer_conflict") {
		t.Fatalf("wrong-principal consume replay = %d %s", wrongPrincipalConsume.Code, wrongPrincipalConsume.Body.String())
	}
	differentConsumer := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/consume",
		headers: map[string]string{
			"Authorization": "Bearer " + cloudToken, "X-Correlation-Id": "corr-checkpoint-other-consumer",
		},
		body: map[string]any{"sealToken": seal.SealToken, "root": "/sessions", "sessionId": "thread-http", "generation": 4, "consumerIdempotencyKey": "cloud-acquire-http-2"},
	})
	if differentConsumer.Code != http.StatusConflict || !strings.Contains(differentConsumer.Body.String(), "checkpoint_replayed") {
		t.Fatalf("different consumer replay status = %d: %s", differentConsumer.Code, differentConsumer.Body.String())
	}
	changedIdentity := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_http/sync/checkpoint-seals/consume",
		headers: map[string]string{
			"Authorization": "Bearer " + cloudToken, "X-Correlation-Id": "corr-checkpoint-key-conflict",
		},
		body: map[string]any{"sealToken": seal.SealToken, "root": "/other", "sessionId": "thread-http", "generation": 4, "consumerIdempotencyKey": "cloud-acquire-http-1"},
	})
	if changedIdentity.Code != http.StatusConflict || !strings.Contains(changedIdentity.Body.String(), "checkpoint_consumer_conflict") {
		t.Fatalf("consumer identity conflict status = %d: %s", changedIdentity.Code, changedIdentity.Body.String())
	}
}

func TestCheckpointSealInternalPersistenceErrorIsNotLeaked(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "state.json")
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{StateFile: stateFile, DisableWorkers: true})
	t.Cleanup(store.Close)
	write, err := store.WriteFile(relayfile.WriteRequest{
		WorkspaceID: "ws_checkpoint_error", Path: "/transcript.jsonl", IfMatch: "0", Content: "turn one\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("turn one\n"))
	digest, err := relayfile.ComputeCheckpointDigest("/", []relayfile.CheckpointDigestEntry{{
		Path: "/transcript.jsonl", Revision: write.TargetRevision, ContentHash: fmt.Sprintf("%x", hash[:]),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(stateFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(stateFile, 0o700); err != nil {
		t.Fatal(err)
	}
	server := NewServer(store)
	token := mustTestJWT(t, "dev-secret", "ws_checkpoint_error", "LocalController", []string{"fs:read", "fs:write", "sync:trigger"}, time.Now().Add(time.Hour))
	response := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/workspaces/ws_checkpoint_error/sync/checkpoint-seals",
		headers: map[string]string{"Authorization": "Bearer " + token, "X-Correlation-Id": "corr-checkpoint-persist-error"},
		body:    map[string]any{"root": "/", "sessionId": "thread-error", "generation": 1, "expectedDigest": digest, "issuanceIdempotencyKey": "issue-error-1"},
	})
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), stateFile) || !strings.Contains(response.Body.String(), "checkpoint seal operation failed") {
		t.Fatalf("internal persistence detail leaked or generic message missing: %s", response.Body.String())
	}
}

func TestAdminCheckpointSealRetentionAndReconciliationHTTP(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	now := time.Now().UTC()
	write, err := store.WriteFile(relayfile.WriteRequest{WorkspaceID: "ws_admin_checkpoint", Path: "/transcript.jsonl", IfMatch: "0", Content: "turn\n"})
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("turn\n"))
	digest, err := relayfile.ComputeCheckpointDigest("/", []relayfile.CheckpointDigestEntry{{Path: "/transcript.jsonl", Revision: write.TargetRevision, ContentHash: fmt.Sprintf("%x", hash[:])}})
	if err != nil {
		t.Fatal(err)
	}
	issued, err := store.IssueCheckpointSeal("ws_admin_checkpoint", relayfile.CheckpointSealRequest{
		Root: "/", SessionID: "thread-admin-http", Generation: 1, ExpectedDigest: digest,
		IssuanceIdempotencyKey: "issue-admin-http-1", Issuer: "LocalController",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(store)
	readToken := mustTestJWT(t, "dev-secret", "ws_admin_checkpoint", "Observer", []string{"admin:read"}, now.Add(time.Hour))
	replayToken := mustTestJWT(t, "dev-secret", "ws_admin_checkpoint", "Operator", []string{"admin:replay"}, now.Add(time.Hour))
	status := doRequest(t, server, request{
		method: http.MethodGet, path: "/v1/admin/checkpoint-seals?workspaceId=ws_admin_checkpoint",
		headers: map[string]string{"Authorization": "Bearer " + readToken, "X-Correlation-Id": "corr-admin-checkpoint-status"},
	})
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), `"unresumedTotal":1`) || strings.Contains(status.Body.String(), issued.SealToken) {
		t.Fatalf("admin status = %d: %s", status.Code, status.Body.String())
	}
	body := map[string]any{
		"workspaceId": "ws_admin_checkpoint", "root": "/", "sessionId": issued.SessionID,
		"generation": issued.Generation, "expectedOwnershipStatus": "unconsumed",
		"reconciliationIdempotencyKey": "admin-reconcile-http-1", "confirmSourceReady": true,
	}
	denied := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/admin/checkpoint-seals/" + issued.SealID + "/reconcile-source",
		headers: map[string]string{"Authorization": "Bearer " + readToken, "X-Correlation-Id": "corr-admin-checkpoint-denied"}, body: body,
	})
	if denied.Code != http.StatusForbidden {
		t.Fatalf("admin read token reconciled ownership: %d %s", denied.Code, denied.Body.String())
	}
	reconciled := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/admin/checkpoint-seals/" + issued.SealID + "/reconcile-source",
		headers: map[string]string{"Authorization": "Bearer " + replayToken, "X-Correlation-Id": "corr-admin-checkpoint-reconcile"}, body: body,
	})
	if reconciled.Code != http.StatusOK || !strings.Contains(reconciled.Body.String(), `"ownershipStatus":"source-resumed"`) {
		t.Fatalf("admin reconcile = %d: %s", reconciled.Code, reconciled.Body.String())
	}
}

func TestCheckpointHandbackHTTPIsStrictTokenlessAndSourceGated(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	write, err := store.WriteFile(relayfile.WriteRequest{WorkspaceID: "ws_handback_http", Path: "/transcript.jsonl", IfMatch: "0", Content: "turn\n"})
	if err != nil {
		t.Fatal(err)
	}
	contentHash := sha256.Sum256([]byte("turn\n"))
	digest, err := relayfile.ComputeCheckpointDigest("/", []relayfile.CheckpointDigestEntry{{Path: "/transcript.jsonl", Revision: write.TargetRevision, ContentHash: fmt.Sprintf("%x", contentHash[:])}})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(store)
	fullToken := mustTestJWT(t, "dev-secret", "ws_handback_http", "CutoverController", []string{"fs:read", "fs:write", "sync:trigger"}, time.Now().Add(time.Hour))
	syncOnlyToken := mustTestJWT(t, "dev-secret", "ws_handback_http", "CutoverController", []string{"sync:trigger"}, time.Now().Add(time.Hour))
	issue := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/workspaces/ws_handback_http/sync/checkpoint-seals",
		headers: map[string]string{"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-handback-issue"},
		body:    map[string]any{"root": "/", "sessionId": "thread-handback-http", "generation": 1, "expectedDigest": digest, "issuanceIdempotencyKey": "issue-handback-http-1"},
	})
	var issued relayfile.CheckpointSeal
	if issue.Code != http.StatusCreated || json.NewDecoder(issue.Body).Decode(&issued) != nil {
		t.Fatalf("issue = %d %s", issue.Code, issue.Body.String())
	}
	consumerKey := "cutover-http-one"
	consume := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/workspaces/ws_handback_http/sync/checkpoint-seals/consume",
		headers: map[string]string{"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-handback-consume"},
		body:    map[string]any{"sealToken": issued.SealToken, "root": "/", "sessionId": issued.SessionID, "generation": issued.Generation, "consumerIdempotencyKey": consumerKey},
	})
	var consumed relayfile.CheckpointSeal
	if consume.Code != http.StatusOK || json.NewDecoder(consume.Body).Decode(&consumed) != nil {
		t.Fatalf("consume = %d %s", consume.Code, consume.Body.String())
	}
	resumeBody := map[string]any{
		"sealToken": issued.SealToken, "root": "/", "sessionId": issued.SessionID,
		"generation": issued.Generation, "resumeIdempotencyKey": "source-resume-http-one",
	}
	premature := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/workspaces/ws_handback_http/sync/checkpoint-seals/resume",
		headers: map[string]string{"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-handback-premature-resume"}, body: resumeBody,
	})
	if premature.Code != http.StatusConflict || !strings.Contains(premature.Body.String(), "checkpoint_handback_required") {
		t.Fatalf("premature resume = %d %s", premature.Code, premature.Body.String())
	}
	handbackBody := map[string]any{
		"phase":  "prepare",
		"sealId": consumed.SealID, "root": "/", "sessionId": consumed.SessionID,
		"generation": consumed.Generation, "consumedAt": consumed.ConsumedAt,
		"consumerIdempotencyKey": consumerKey, "handbackIdempotencyKey": "handback-http-one",
		"expectedDigest": consumed.Digest,
	}
	forbidden := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/workspaces/ws_handback_http/sync/checkpoint-seals/handback",
		headers: map[string]string{"Authorization": "Bearer " + syncOnlyToken, "X-Correlation-Id": "corr-handback-forbidden"}, body: handbackBody,
	})
	if forbidden.Code != http.StatusForbidden {
		t.Fatalf("handback without file authority = %d %s", forbidden.Code, forbidden.Body.String())
	}
	handbackBody["sealToken"] = issued.SealToken
	strict := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/workspaces/ws_handback_http/sync/checkpoint-seals/handback",
		headers: map[string]string{"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-handback-strict"}, body: handbackBody,
	})
	if strict.Code != http.StatusBadRequest {
		t.Fatalf("handback accepted sealToken = %d %s", strict.Code, strict.Body.String())
	}
	delete(handbackBody, "sealToken")
	otherFullToken := mustTestJWT(t, "dev-secret", "ws_handback_http", "OtherAgent", []string{"fs:read", "fs:write", "sync:trigger"}, time.Now().Add(time.Hour))
	wrongPrincipal := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/workspaces/ws_handback_http/sync/checkpoint-seals/handback",
		headers: map[string]string{"Authorization": "Bearer " + otherFullToken, "X-Correlation-Id": "corr-handback-wrong-principal"}, body: handbackBody,
	})
	if wrongPrincipal.Code != http.StatusConflict || !strings.Contains(wrongPrincipal.Body.String(), "checkpoint_consumer_conflict") {
		t.Fatalf("wrong-principal handback = %d %s", wrongPrincipal.Code, wrongPrincipal.Body.String())
	}
	prepare := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/workspaces/ws_handback_http/sync/checkpoint-seals/handback",
		headers: map[string]string{"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-handback-prepare"}, body: handbackBody,
	})
	if prepare.Code != http.StatusOK || strings.Contains(prepare.Body.String(), "sealToken") || !strings.Contains(prepare.Body.String(), `"status":"prepared"`) || strings.Contains(prepare.Body.String(), `"releasedAt"`) {
		t.Fatalf("prepare handback = %d %s", prepare.Code, prepare.Body.String())
	}
	prematureAfterPrepare := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/workspaces/ws_handback_http/sync/checkpoint-seals/resume",
		headers: map[string]string{"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-handback-prepared-resume"}, body: resumeBody,
	})
	if prematureAfterPrepare.Code != http.StatusConflict || !strings.Contains(prematureAfterPrepare.Body.String(), "checkpoint_handback_required") {
		t.Fatalf("resume after prepare = %d %s", prematureAfterPrepare.Code, prematureAfterPrepare.Body.String())
	}
	handbackBody["phase"] = "commit"
	handback := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/workspaces/ws_handback_http/sync/checkpoint-seals/handback",
		headers: map[string]string{"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-handback-release"}, body: handbackBody,
	})
	if handback.Code != http.StatusOK || strings.Contains(handback.Body.String(), "sealToken") || !strings.Contains(handback.Body.String(), `"status":"released"`) {
		t.Fatalf("handback = %d %s", handback.Code, handback.Body.String())
	}
	resume := doRequest(t, server, request{
		method: http.MethodPost, path: "/v1/workspaces/ws_handback_http/sync/checkpoint-seals/resume",
		headers: map[string]string{"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-handback-resume"}, body: resumeBody,
	})
	if resume.Code != http.StatusOK || strings.Contains(resume.Body.String(), "sealToken") || !strings.Contains(resume.Body.String(), `"status":"source-resumed"`) {
		t.Fatalf("resume = %d %s", resume.Code, resume.Body.String())
	}
}

func TestCheckpointSealHTTPRequiresCompleteRootAuthorityAndRejectsCallerDigest(t *testing.T) {
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	server := NewServer(store)
	readOnlyToken := mustTestJWT(t, "dev-secret", "ws_checkpoint_auth", "LocalController", []string{"fs:read", "sync:trigger"}, time.Now().Add(time.Hour))
	denied := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_auth/sync/checkpoint-seals",
		headers: map[string]string{
			"Authorization": "Bearer " + readOnlyToken, "X-Correlation-Id": "corr-checkpoint-denied",
		},
		body: map[string]any{"root": "/", "sessionId": "thread-auth", "generation": 1, "expectedDigest": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "issuanceIdempotencyKey": "issue-auth-denied-1"},
	})
	if denied.Code != http.StatusForbidden {
		t.Fatalf("read-only issue status = %d: %s", denied.Code, denied.Body.String())
	}
	fullToken := mustTestJWT(t, "dev-secret", "ws_checkpoint_auth", "LocalController", []string{"fs:read", "fs:write", "sync:trigger"}, time.Now().Add(time.Hour))
	diverged := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/ws_checkpoint_auth/sync/checkpoint-seals",
		headers: map[string]string{
			"Authorization": "Bearer " + fullToken, "X-Correlation-Id": "corr-checkpoint-diverged",
		},
		body: map[string]any{"root": "/", "sessionId": "thread-auth", "generation": 1, "expectedDigest": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "issuanceIdempotencyKey": "issue-auth-diverged-1"},
	})
	if diverged.Code != http.StatusConflict || !strings.Contains(diverged.Body.String(), "checkpoint_diverged") {
		t.Fatalf("caller digest status = %d: %s", diverged.Code, diverged.Body.String())
	}
}

func newMergeTestServer(t *testing.T) http.Handler {
	t.Helper()
	store := relayfile.NewStoreWithOptions(relayfile.StoreOptions{DisableWorkers: true})
	t.Cleanup(store.Close)
	return NewServer(store)
}

func postMergeFileForTest(t *testing.T, server http.Handler, token string, input relayfile.MergeRequest) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{
		"strategy":     input.Strategy,
		"content":      input.Content,
		"baseRevision": input.BaseRevision,
		"baseContent":  input.BaseContent,
	}
	if input.ContentType != "" {
		body["contentType"] = input.ContentType
	}
	if input.ContentIdentity != nil {
		body["contentIdentity"] = input.ContentIdentity
	}
	return doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/" + input.WorkspaceID + "/fs/merge?path=" + url.QueryEscape(input.Path),
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": input.CorrelationID,
		},
		body: body,
	})
}

func forkTestToken(t *testing.T, workspaceID string) string {
	t.Helper()
	return mustTestJWT(t, "dev-secret", workspaceID, "Worker1", []string{"fs:read", "fs:write"}, time.Now().Add(time.Hour))
}

func createForkForTest(t *testing.T, server http.Handler, token, workspaceID, proposalID string, ttlSeconds *int64) relayfile.ForkHandle {
	t.Helper()
	body := map[string]any{
		"proposalId": proposalID,
	}
	if ttlSeconds != nil {
		body["ttlSeconds"] = *ttlSeconds
	}
	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/" + workspaceID + "/forks",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": "corr_create_" + proposalID,
		},
		body: body,
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 creating fork, got %d (%s)", resp.Code, resp.Body.String())
	}
	var handle relayfile.ForkHandle
	if err := json.NewDecoder(resp.Body).Decode(&handle); err != nil {
		t.Fatalf("decode fork handle: %v", err)
	}
	if handle.ForkID == "" || handle.ProposalID != proposalID || handle.WorkspaceID != workspaceID || handle.ExpiresAt == "" {
		t.Fatalf("unexpected fork handle: %+v", handle)
	}
	return handle
}

func writeFileForTest(t *testing.T, server http.Handler, token, workspaceID, filePath, ifMatch, content, correlationID string) relayfile.WriteResult {
	t.Helper()
	resp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=" + filePath,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": correlationID,
			"If-Match":         ifMatch,
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     content,
		},
	})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 writing file, got %d (%s)", resp.Code, resp.Body.String())
	}
	var result relayfile.WriteResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode write result: %v", err)
	}
	return result
}

func writeForkFileForTest(t *testing.T, server http.Handler, token, workspaceID, forkID, filePath, ifMatch, content, correlationID string) relayfile.WriteResult {
	t.Helper()
	resp := doRequest(t, server, request{
		method: http.MethodPut,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=" + filePath + "&forkId=" + forkID,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": correlationID,
			"If-Match":         ifMatch,
		},
		body: map[string]any{
			"contentType": "text/markdown",
			"content":     content,
		},
	})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("expected 202 writing fork file, got %d (%s)", resp.Code, resp.Body.String())
	}
	var result relayfile.WriteResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode fork write result: %v", err)
	}
	return result
}

func readFileForTest(t *testing.T, server http.Handler, token, workspaceID, filePath, correlationID string) relayfile.File {
	t.Helper()
	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=" + filePath,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": correlationID,
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 reading file, got %d (%s)", resp.Code, resp.Body.String())
	}
	var file relayfile.File
	if err := json.NewDecoder(resp.Body).Decode(&file); err != nil {
		t.Fatalf("decode file: %v", err)
	}
	return file
}

func readForkFileForTest(t *testing.T, server http.Handler, token, workspaceID, forkID, filePath, correlationID string) relayfile.File {
	t.Helper()
	resp := doRequest(t, server, request{
		method: http.MethodGet,
		path:   "/v1/workspaces/" + workspaceID + "/fs/file?path=" + filePath + "&forkId=" + forkID,
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": correlationID,
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 reading fork file, got %d (%s)", resp.Code, resp.Body.String())
	}
	var file relayfile.File
	if err := json.NewDecoder(resp.Body).Decode(&file); err != nil {
		t.Fatalf("decode fork file: %v", err)
	}
	return file
}

func commitForkForTest(t *testing.T, server http.Handler, token, workspaceID, forkID, correlationID string) relayfile.ForkCommitResponse {
	t.Helper()
	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/" + workspaceID + "/forks/" + forkID + "/commit",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": correlationID,
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 committing fork, got %d (%s)", resp.Code, resp.Body.String())
	}
	var result relayfile.ForkCommitResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode fork commit response: %v", err)
	}
	return result
}

func rebaseForkForTest(t *testing.T, server http.Handler, token, workspaceID, forkID, correlationID string) relayfile.RebaseResponse {
	t.Helper()
	resp := doRequest(t, server, request{
		method: http.MethodPost,
		path:   "/v1/workspaces/" + workspaceID + "/forks/" + forkID + "/rebase",
		headers: map[string]string{
			"Authorization":    "Bearer " + token,
			"X-Correlation-Id": correlationID,
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 rebasing fork, got %d (%s)", resp.Code, resp.Body.String())
	}
	var result relayfile.RebaseResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode fork rebase response: %v", err)
	}
	return result
}

func mustTestJWT(t *testing.T, secret, workspaceID, agentName string, scopes []string, exp time.Time) string {
	return mustTestJWTWithAudience(t, secret, workspaceID, agentName, scopes, "relayfile", exp)
}

func mustNewServerWithConfig(t *testing.T, store *relayfile.Store, cfg ServerConfig) *Server {
	t.Helper()

	server, err := NewServerWithConfig(store, cfg)
	if err != nil {
		t.Fatalf("NewServerWithConfig returned error: %v", err)
	}
	return server
}

func mustTestJWTWithAudience(t *testing.T, secret, workspaceID, agentName string, scopes []string, aud string, exp time.Time) string {
	return mustTestJWTWithAudienceClaim(t, secret, workspaceID, agentName, scopes, aud, exp)
}

func mustTestJWTWithAudienceClaim(t *testing.T, secret, workspaceID, agentName string, scopes []string, aud any, exp time.Time) string {
	t.Helper()
	_ = secret

	return mustTestRS256JWT(t, testBearerPrivateKey, testBearerJWTKID, map[string]any{
		"wks":          workspaceID,
		"workspace_id": workspaceID,
		"sub":          agentName,
		"agent_name":   agentName,
		"scopes":       scopes,
		"exp":          exp.Unix(),
		"aud":          aud,
	})
}

func mustHMAC(secret, data string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(data))
	return fmt.Sprintf("%x", mac.Sum(nil))
}

type serverFailingAdapter struct {
	provider string
}

func (a serverFailingAdapter) Provider() string {
	return a.provider
}

func (a serverFailingAdapter) ParseEnvelope(req relayfile.WebhookEnvelopeRequest) ([]relayfile.ApplyAction, error) {
	return nil, fmt.Errorf("intentional parse failure")
}

type serverToggleAdapter struct {
	provider    string
	allowReplay *atomic.Bool
}

func (a serverToggleAdapter) Provider() string {
	return a.provider
}

func (a serverToggleAdapter) ParseEnvelope(req relayfile.WebhookEnvelopeRequest) ([]relayfile.ApplyAction, error) {
	if a.allowReplay == nil || !a.allowReplay.Load() {
		return nil, fmt.Errorf("blocked until replay enabled")
	}
	return []relayfile.ApplyAction{
		{
			Type:        relayfile.ActionFileUpsert,
			Path:        "/custom/Replayed.md",
			Content:     "# replayed",
			ContentType: "text/markdown",
		},
	}, nil
}

type serverStaticAdapter struct {
	provider string
	actions  []relayfile.ApplyAction
}

func (a serverStaticAdapter) Provider() string {
	return a.provider
}

func (a serverStaticAdapter) ParseEnvelope(req relayfile.WebhookEnvelopeRequest) ([]relayfile.ApplyAction, error) {
	return append([]relayfile.ApplyAction(nil), a.actions...), nil
}
