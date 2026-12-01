package pathutil

import (
	"fmt"
	"path/filepath"
	"strings"
)

// ResolveSymlinks resolves path to its canonical, symlink-evaluated form:
// it must be non-empty, absolute, free of ".." traversal segments, and must
// exist (filepath.EvalSymlinks requires the path to be resolvable on disk).
func ResolveSymlinks(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("project_path must not be empty")
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("project_path must be an absolute path: %s", path)
	}
	if containsDotDotSegment(path) {
		return "", fmt.Errorf("project_path must not contain '..' segments")
	}

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve project_path: %w", err)
	}
	return resolved, nil
}

// containsDotDotSegment reports whether path has a literal ".." path
// segment, as opposed to a mere ".." substring (e.g. "/srv/foo..bar" is not
// traversal).
func containsDotDotSegment(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." {
			return true
		}
	}
	return false
}
