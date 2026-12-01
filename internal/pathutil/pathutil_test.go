package pathutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveSymlinks_ResolvesSymlink(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}

	want, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ResolveSymlinks(link)
	if err != nil {
		t.Fatalf("ResolveSymlinks error: %v", err)
	}
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestResolveSymlinks_RejectsInvalidPaths(t *testing.T) {
	t.Parallel()

	for _, tc := range []string{"", "relative/path", "/tmp/../etc", "../escape"} {
		if _, err := ResolveSymlinks(tc); err == nil {
			t.Errorf("ResolveSymlinks(%q) = nil error, want rejection", tc)
		}
	}
}
