package exec

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"reflect"
	"sync"
	"syscall"
	"time"
)

const defaultKillGrace = 250 * time.Millisecond

// running tracks live child processes so they can be terminated with the
// process that spawned them. Without this, killing drup (a timeout, Ctrl-C, an
// agent giving up) leaves drush and composer running inside the container.
var (
	runningMu sync.Mutex
	running   = map[int]*exec.Cmd{}
)

func trackProcess(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	runningMu.Lock()
	running[cmd.Process.Pid] = cmd
	runningMu.Unlock()
}

func untrackProcess(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	runningMu.Lock()
	delete(running, cmd.Process.Pid)
	runningMu.Unlock()
}

// KillChildren terminates every running child process group. Call it before
// exiting on a signal so long analyses do not outlive the command.
func KillChildren() {
	runningMu.Lock()
	cmds := make([]*exec.Cmd, 0, len(running))
	for _, cmd := range running {
		cmds = append(cmds, cmd)
	}
	running = map[int]*exec.Cmd{}
	runningMu.Unlock()

	for _, cmd := range cmds {
		if cmd.Process == nil {
			continue
		}
		// Negative pid signals the whole process group.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
}

// commandRunner abstracts command execution for testability.
type commandRunner interface {
	Output() (stdout, stderr string, exitCode int, err error)
}

func defaultExecCommandInDir(dir, cmd string, args ...string) commandRunner {
	return newRealCmd(context.Background(), dir, nil, cmd, args...)
}

func defaultExecCommand(cmd string, args ...string) commandRunner {
	return newRealCmd(context.Background(), "", nil, cmd, args...)
}

// execCommandInDir builds a runner whose working directory is dir. Container
// CLIs resolve the project from the current directory, so a command issued
// from anywhere else fails or, worse, acts on the wrong project.
var execCommandInDir = defaultExecCommandInDir

// execCommand creates a commandRunner. Package-level var for test overrides.
var execCommand = defaultExecCommand

func newRealCmd(ctx context.Context, dir string, stdin io.Reader, cmd string, args ...string) *realCmd {
	if ctx == nil {
		ctx = context.Background()
	}
	c := exec.Command(cmd, args...)
	c.Dir = dir
	c.Stdin = stdin
	// Own process group: lets the whole tree be signalled at once.
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return &realCmd{cmd: c, ctx: ctx}
}

// realCmd wraps exec.Cmd to implement commandRunner.
type realCmd struct {
	cmd *exec.Cmd
	ctx context.Context
}

func (r *realCmd) Output() (stdout, stderr string, exitCode int, err error) {
	ctx := r.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", "", -1, fmt.Errorf("command timed out: %w", err)
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	r.cmd.Stdout = &stdoutBuf
	r.cmd.Stderr = &stderrBuf

	if err = r.cmd.Start(); err != nil {
		return "", "", -1, err
	}
	trackProcess(r.cmd)

	pid := r.cmd.Process.Pid
	waitDone := make(chan struct{})
	var watchDone chan struct{}
	if ctx.Done() != nil {
		watchDone = make(chan struct{})
		go func() {
			defer close(watchDone)
			select {
			case <-waitDone:
				return
			case <-ctx.Done():
				// Signal only this command's process group, then escalate to
				// SIGKILL if the group ignores SIGTERM.
				_ = syscall.Kill(-pid, syscall.SIGTERM)
				timer := time.NewTimer(defaultKillGrace)
				defer timer.Stop()
				select {
				case <-waitDone:
					return
				case <-timer.C:
					_ = syscall.Kill(-pid, syscall.SIGKILL)
				}
			}
		}()
	}

	err = r.cmd.Wait()
	close(waitDone)
	untrackProcess(r.cmd)
	if watchDone != nil {
		<-watchDone
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", "", -1, fmt.Errorf("command timed out: %w", ctxErr)
	}

	stdout = stdoutBuf.String()
	stderr = stderrBuf.String()

	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return stdout, stderr, exitErr.ExitCode(), nil
		}
		return stdout, stderr, -1, err
	}

	return stdout, stderr, 0, nil
}

func sameFunc(a, b any) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func defaultRun(cmd string, args ...string) (stdout, stderr string, exitCode int, err error) {
	return execCommand(cmd, args...).Output()
}

func defaultRunWithEnv(dir string, prefix []string, cmd string, args ...string) (stdout, stderr string, exitCode int, err error) {
	fullArgs := make([]string, 0, len(prefix)+1+len(args))
	fullArgs = append(fullArgs, prefix...)
	fullArgs = append(fullArgs, cmd)
	fullArgs = append(fullArgs, args...)
	name, rest := fullArgs[0], fullArgs[1:]
	if dir == "" {
		return execCommand(name, rest...).Output()
	}
	return execCommandInDir(dir, name, rest...).Output()
}

func defaultRunWithEnvInput(prefix []string, input io.Reader, cmd string, args ...string) (stdout, stderr string, exitCode int, err error) {
	fullArgs := make([]string, 0, len(prefix)+1+len(args))
	fullArgs = append(fullArgs, prefix...)
	fullArgs = append(fullArgs, cmd)
	fullArgs = append(fullArgs, args...)
	return newRealCmd(context.Background(), "", input, fullArgs[0], fullArgs[1:]...).Output()
}

// Run executes cmd with args and returns stdout, stderr, exit code, and error.
// A non-zero exit code is NOT an error — it's returned in exitCode.
// An error is only returned if the command cannot be started (e.g., not found).
// Package-level var for test overrides.
var Run = defaultRun

// RunWithEnv prepends prefix tokens to cmd and runs it from dir.
// Example: RunWithEnv("/srv/site", []string{"ddev", "exec"}, "composer", "require", "pkg")
// executes: ddev exec composer require pkg, with /srv/site as the working
// directory. The directory is explicit because container CLIs resolve the
// project from it, and drup is usually driven by an MCP server whose own
// working directory has nothing to do with the project. An empty dir inherits
// the process working directory.
// Package-level var for test overrides.
var RunWithEnv = defaultRunWithEnv

// RunWithEnvInput executes a command with stdin without invoking a shell.
var RunWithEnvInput = defaultRunWithEnvInput

// boundedResult carries a (stdout, stderr, exitCode, err) tuple across the
// goroutine boundary when running a test-overridden function var under a ctx.
type boundedResult struct {
	stdout, stderr string
	exitCode       int
	err            error
}

// runBoundedOverride bounds a test-overridden function var by ctx without
// touching global process tracking.
func runBoundedOverride(ctx context.Context, fn func() (stdout, stderr string, exitCode int, err error)) (string, string, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan boundedResult, 1)
	go func() {
		so, se, ec, e := fn()
		done <- boundedResult{so, se, ec, e}
	}()
	select {
	case r := <-done:
		return r.stdout, r.stderr, r.exitCode, r.err
	case <-ctx.Done():
		return "", "", -1, fmt.Errorf("command timed out: %w", ctx.Err())
	}
}

// RunCtx behaves like Run but bounds execution by ctx.
var RunCtx = func(ctx context.Context, cmd string, args ...string) (stdout, stderr string, exitCode int, err error) {
	runFn := Run
	if sameFunc(runFn, defaultRun) && sameFunc(execCommand, defaultExecCommand) {
		return newRealCmd(ctx, "", nil, cmd, args...).Output()
	}
	return runBoundedOverride(ctx, func() (string, string, int, error) {
		return runFn(cmd, args...)
	})
}

// RunWithEnvCtx behaves like RunWithEnv but bounds execution by ctx.
var RunWithEnvCtx = func(ctx context.Context, dir string, prefix []string, cmd string, args ...string) (stdout, stderr string, exitCode int, err error) {
	runFn := RunWithEnv
	if sameFunc(runFn, defaultRunWithEnv) && sameFunc(execCommand, defaultExecCommand) && sameFunc(execCommandInDir, defaultExecCommandInDir) {
		fullArgs := make([]string, 0, len(prefix)+1+len(args))
		fullArgs = append(fullArgs, prefix...)
		fullArgs = append(fullArgs, cmd)
		fullArgs = append(fullArgs, args...)
		return newRealCmd(ctx, dir, nil, fullArgs[0], fullArgs[1:]...).Output()
	}
	return runBoundedOverride(ctx, func() (string, string, int, error) {
		return runFn(dir, prefix, cmd, args...)
	})
}

// RunWithEnvInputCtx behaves like RunWithEnvInput but bounds execution by ctx.
var RunWithEnvInputCtx = func(ctx context.Context, prefix []string, input io.Reader, cmd string, args ...string) (stdout, stderr string, exitCode int, err error) {
	runFn := RunWithEnvInput
	if sameFunc(runFn, defaultRunWithEnvInput) {
		fullArgs := make([]string, 0, len(prefix)+1+len(args))
		fullArgs = append(fullArgs, prefix...)
		fullArgs = append(fullArgs, cmd)
		fullArgs = append(fullArgs, args...)
		return newRealCmd(ctx, "", input, fullArgs[0], fullArgs[1:]...).Output()
	}
	return runBoundedOverride(ctx, func() (string, string, int, error) {
		return runFn(prefix, input, cmd, args...)
	})
}
