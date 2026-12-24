package digest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentworkforce/relayfile/internal/safefs"
)

func TestDigestWriterReplacesSymlinkInsteadOfReadingThroughIt(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "mount")
	secret := filepath.Join(base, "secret")
	link := filepath.Join(root, filepath.FromSlash(YesterdayPath))
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	now := time.Date(2026, 5, 12, 0, 5, 0, 0, time.UTC)
	if err := writeYesterdayMarker(root, "2026-05-11"); err != nil {
		t.Fatal(err)
	}
	result, err := CloseLocalDay(context.Background(), root, emptyDigestSource{}, now, nil, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Written || strings.Contains(string(result.Bytes), "secret") {
		t.Fatalf("result = %+v", result)
	}
	if info, err := os.Lstat(link); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("digest is not a regular file: %v, %v", info, err)
	}
	if got, _ := os.ReadFile(secret); string(got) != "secret" {
		t.Fatalf("symlink target was modified: %q", got)
	}
}

func TestDigestWritersRefuseRedirectedDirectory(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "mount")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{root, outside} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, digestsDir)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	now := time.Date(2026, 5, 12, 0, 5, 0, 0, time.UTC)
	if _, err := CloseLocalDay(context.Background(), root, emptyDigestSource{}, now, nil, time.UTC); !errors.Is(err, safefs.ErrOutsideRoot) {
		t.Errorf("CloseLocalDay error = %v, want ErrOutsideRoot", err)
	}
	window := DateStampedWindow(now, now, nil, time.UTC)
	if _, err := WriteDateStamped(context.Background(), root, emptyDigestSource{}, window); !errors.Is(err, safefs.ErrOutsideRoot) {
		t.Errorf("WriteDateStamped error = %v, want ErrOutsideRoot", err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("wrote outside the mount: %v, %v", entries, err)
	}
}

type emptyDigestSource struct{}

func (emptyDigestSource) Events(Window) ([]ChangeEvent, error) { return nil, nil }
