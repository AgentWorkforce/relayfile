package digest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

type emptyDigestSource struct{}

func (emptyDigestSource) Events(Window) ([]ChangeEvent, error) { return nil, nil }
