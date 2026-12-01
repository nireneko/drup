package session

import (
	"os"
	"path/filepath"
	"testing"
)

func TestManager_IsolatedParallelSessions(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"proj-a", "proj-b"} {
		name := name
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "composer.json"), []byte(`{}`), 0o644); err != nil {
				t.Fatal(err)
			}

			mgr := NewManager()
			if _, ok := mgr.Current(); ok {
				t.Fatal("fresh Manager must have no active session")
			}
			sess, err := mgr.Open(dir)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			cur, ok := mgr.Current()
			if !ok || cur.Root != sess.Root {
				t.Fatalf("Current = (%v, %v), want root %q", cur, ok, sess.Root)
			}
			mgr.Reset()
			if _, ok := mgr.Current(); ok {
				t.Fatal("Reset should clear active session")
			}
		})
	}
}
