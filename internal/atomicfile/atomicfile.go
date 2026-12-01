package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

var (
	lockMapMu sync.Mutex
	lockMap   = map[string]*sync.Mutex{}
)

func mutexFor(path string) *sync.Mutex {
	cleaned := filepath.Clean(path)
	lockMapMu.Lock()
	defer lockMapMu.Unlock()
	mu, ok := lockMap[cleaned]
	if !ok {
		mu = &sync.Mutex{}
		lockMap[cleaned] = mu
	}
	return mu
}

// WriteFile atomically replaces path with data using CreateTemp -> Write ->
// Chmod -> Sync -> Close -> Rename in the target directory.
func WriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create parent dir: %w", err)
		}
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace target file: %w", err)
	}
	return nil
}

// WithLock acquires both an in-process mutex and an advisory cross-process
// flock on lockPath for the duration of fn.
func WithLock(lockPath string, fn func() error) error {
	dir := filepath.Dir(lockPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create lock dir: %w", err)
		}
	}

	mu := mutexFor(lockPath)
	mu.Lock()
	defer mu.Unlock()

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open lock file: %w", err)
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("acquire file lock: %w", err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()

	return fn()
}
