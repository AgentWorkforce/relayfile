package mountsync

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The mount contract keeps the workspace tree traversable by other users,
// while the daemon's own state is private.
func TestMountTreeIsSharedAndDaemonStateIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	mode := func(path string) os.FileMode {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Mode().Perm()
	}
	base := t.TempDir()
	// A control directory accounts for the umask of the machine running this.
	control := filepath.Join(base, "control")
	if err := os.Mkdir(control, 0o755); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(base, "mount")
	stateFile := filepath.Join(base, "state", "mount", "state.json")
	syncer, err := NewSyncer(&fakeClient{}, SyncerOptions{
		WorkspaceID: "ws_modes",
		RemoteRoot:  "/",
		LocalRoot:   local,
		StateFile:   stateFile,
	})
	if err != nil {
		t.Fatalf("new syncer: %v", err)
	}
	if err := syncer.savePrivateState(); err != nil {
		t.Fatalf("save private state: %v", err)
	}
	syncer.recordShadowContent("/docs/a.md", "rev_1", []byte("base"))

	for _, dir := range []string{"", ".relay", ".relay/outbox/pending", ".relay/conflicts", ".relay/dead-letter"} {
		if got, want := mode(filepath.Join(local, dir)), mode(control); got != want {
			t.Errorf("%q mode = %o, want %o", dir, got, want)
		}
	}
	shadow := shadowArtifactPath(syncer.mountShadowDir, "/docs/a.md", "rev_1")
	for path, want := range map[string]os.FileMode{
		stateFile:               0o600,
		filepath.Dir(stateFile): 0o700,
		syncer.mountShadowDir:   0o700,
		filepath.Dir(shadow):    0o700,
		shadow:                  0o600,
	} {
		if got := mode(path); got != want {
			t.Errorf("%s mode = %o, want %o", path, got, want)
		}
	}
}
