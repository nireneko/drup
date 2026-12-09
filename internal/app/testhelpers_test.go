package app

import (
	"bytes"
	"io"
	"os"
	"testing"

	drupexec "github.com/nireneko/drup/internal/exec"
)

type runWithEnvFunc = func(dir string, prefix []string, cmd string, args ...string) (string, string, int, error)

func drupexecRunWithEnv() runWithEnvFunc  { return drupexec.RunWithEnv }
func setRunWithEnv(fn runWithEnvFunc)     { drupexec.RunWithEnv = fn }
func restoreRunWithEnv(fn runWithEnvFunc) { drupexec.RunWithEnv = fn }

func captureFile(t *testing.T, target **os.File, fn func()) string {
	t.Helper()
	orig := *target
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	*target = w
	defer func() { *target = orig }()

	fn()
	_ = w.Close()

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String()
}

func captureStdout(t *testing.T, fn func()) string { return captureFile(t, &os.Stdout, fn) }
func captureStderr(t *testing.T, fn func()) string { return captureFile(t, &os.Stderr, fn) }
