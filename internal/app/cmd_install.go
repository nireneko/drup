package app

import (
	"fmt"
	"github.com/nireneko/drup/internal/gitops"
	"github.com/nireneko/drup/internal/installer"
	"github.com/nireneko/drup/internal/packaging"
	statepkg "github.com/nireneko/drup/internal/state"
	"github.com/nireneko/drup/internal/update"
	"os"
	"runtime"
	"strings"
)

func RunInstall(args []string) error {
	locked := installLockedRequested(args)

	agents := installer.DetectAgents()
	if len(agents) == 0 {
		return fmt.Errorf("no agents detected — install Claude Code, OpenCode, or Codex first")
	}

	binaryPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("get binary path: %w", err)
	}

	// Load state before rendering so any configured model_assignments apply
	// on first install too, not only on later `drup sync` runs.
	s, err := statepkg.Load()
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}

	// Render templates for each detected agent. A failure on one agent (for
	// example a corrupt config file) must not block the remaining agents.
	agentIDs, failures := installAgents(agents, binaryPath, "install", locked, s.ModelAssignments)
	if len(agentIDs) == 0 {
		return fmt.Errorf("install failed for every detected agent:\n  %s", strings.Join(failures, "\n  "))
	}
	reportInstallFailures(failures)

	// Update state.
	s.InstalledAgents = agentIDs
	s.Version = Version
	if err := statepkg.Save(s); err != nil {
		return fmt.Errorf("save state: %w", err)
	}

	fmt.Println("\nRestart your agents to load the drup MCP server. Agents write their own config files, so a session running during the install may overwrite this registration, and a server already running keeps the previous binary in memory.")

	return nil
}

// RunSync re-applies agent assets. --locked selects locked mode
// (specs/installer "User opts into locked mode"): the re-installed mcp.json
// launches `drup mcp --locked` for every previously installed agent.
func RunSync(args []string) error {
	locked := installLockedRequested(args)

	s, err := statepkg.Load()
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}

	if len(s.InstalledAgents) == 0 {
		return fmt.Errorf("no agents installed — run 'drup install' first")
	}

	binaryPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("get binary path: %w", err)
	}

	// Re-install to all previously installed agents.
	agents := installer.DetectAgents()
	synced, failures := installAgents(agents, binaryPath, "sync", locked, s.ModelAssignments)
	if len(synced) == 0 {
		return fmt.Errorf("sync failed for every detected agent:\n  %s", strings.Join(failures, "\n  "))
	}
	reportInstallFailures(failures)

	fmt.Println("\nRestart your agents. A running MCP server keeps the previous binary in memory, so an agent that stays open keeps calling the old code — including tools this build fixed.")

	// Keep the flag set when an agent still needs a successful sync.
	s.PendingSync = len(failures) > 0
	if err := statepkg.Save(s); err != nil {
		return fmt.Errorf("save state: %w", err)
	}

	return nil
}

// installAgents renders and installs assets for each agent independently.
// It returns the agents that succeeded and a message per agent that failed,
// so one broken agent config cannot block the others. locked selects whether
// the rendered mcp.json launches `drup mcp --locked` (specs/installer "User
// opts into locked mode"); false renders byte-identically to before locked
// mode existed.
func installAgents(agents []installer.AgentAdapter, binaryPath, action string, locked bool, assignments map[string]map[string]statepkg.ModelPhaseAssignment) (succeeded []string, failures []string) {
	for _, agent := range agents {
		files, err := packaging.RenderLocked(agent.ID(), binaryPath, locked, assignments)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: render templates: %v", agent.ID(), err))
			continue
		}
		results, err := installer.Install([]installer.AgentAdapter{agent}, binaryPath, files)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %s: %v", agent.ID(), action, err))
			continue
		}
		printSyncResults(agent.ID(), results)
		succeeded = append(succeeded, agent.ID())
	}
	return succeeded, failures
}

// reportInstallFailures warns about skipped agents without failing the run.
func reportInstallFailures(failures []string) {
	for _, f := range failures {
		fmt.Fprintf(os.Stderr, "Warning: skipped %s\n", f)
	}
}

// printSyncResults displays per-file sync status grouped by agent.
func printSyncResults(agentID string, results []installer.SyncFileResult) {
	fmt.Printf("Synced drup to %s\n", agentID)
	for _, r := range results {
		fmt.Printf("  %s: %s\n", r.Status, r.Path)
	}
}

// checkLatestFn and upgradeFn wrap the update package's entry points.
// Package-level vars for testability.
var checkLatestFn = update.CheckLatest
var upgradeFn = update.Upgrade

// RunUninstall override points for testability.
var stateLoadFn = statepkg.Load
var osExecutableFn = os.Executable
var osUserHomeDirFn = os.UserHomeDir
var stateRemoveFn = statepkg.Remove

// RunUpgradeCore override points for testability.
var getwdFn = os.Getwd
var isCleanFn = gitops.IsClean

// doValidateFn wraps DoValidate for testability.
var doValidateFn = DoValidate

// RunUpgrade self-updates the binary. It uses the runtime's actual
// GOOS/GOARCH for asset selection — GOOS/GOARCH environment overrides are
// never honored — and delegates the download/verify/extract/replace flow to
// update.Upgrade.
func RunUpgrade() error {
	version, _, err := checkLatestFn("nireneko", "drup", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return fmt.Errorf("check for updates: %w", err)
	}

	if version == Version {
		fmt.Println("Already up to date.")
		return nil
	}

	fmt.Printf("New version available: %s (current: %s)\n", version, Version)
	fmt.Println("Downloading and installing update...")

	opts := update.UpgradeOptions{
		Owner:   "nireneko",
		Repo:    "drup",
		Binary:  "drup",
		Version: version,
	}
	if err := upgradeFn(opts); err != nil {
		return fmt.Errorf("upgrade: %w", err)
	}

	// Set pending_sync in state.
	s, _ := statepkg.Load()
	s.PendingSync = true
	s.Version = version
	if err := statepkg.Save(s); err != nil {
		return fmt.Errorf("save state: %w", err)
	}

	fmt.Printf("Updated to version %s. Run 'drup sync' to update agent configs.\n", version)
	return nil
}

// Preflight check categories. The distinction decides what blocks a run:
// the environment must work before anything else can, while readiness
// describes the upgrade the pipeline exists to perform.
func RunUninstall(args []string) error {
	// Parse flags manually (matching existing pattern).
	dryRun := false
	force := false
	for _, arg := range args {
		switch arg {
		case "--dry-run":
			dryRun = true
		case "--force":
			force = true
		}
	}

	// Load state.
	s, err := stateLoadFn()
	if err != nil {
		if force {
			fmt.Fprintf(os.Stderr, "Warning: could not load state: %v\n", err)
			fmt.Fprintln(os.Stderr, "Proceeding with --force...")
			s = &statepkg.State{}
		} else {
			return fmt.Errorf("load state: %w (use --force to override)", err)
		}
	}

	// Check if state is empty.
	if len(s.InstalledAgents) == 0 {
		if force {
			fmt.Fprintln(os.Stderr, "Warning: no agents in state, but proceeding with --force...")
		} else {
			return fmt.Errorf("no agents installed — state is empty (use --force to override)")
		}
	}

	// Build adapter list from state.
	home, err := osUserHomeDirFn()
	if err != nil {
		return fmt.Errorf("get home directory: %w", err)
	}

	var adapters []installer.AgentAdapter
	for _, agentID := range s.InstalledAgents {
		switch agentID {
		case "claude":
			adapters = append(adapters, &installer.ClaudeAdapter{HomeDir: home})
		case "opencode":
			adapters = append(adapters, &installer.OpenCodeAdapter{HomeDir: home})
		case "codex":
			adapters = append(adapters, &installer.CodexAdapter{HomeDir: home})
		}
	}

	if len(adapters) == 0 && !force {
		return fmt.Errorf("no valid adapters found in state")
	}

	// Confirmation prompt (skip in dry-run or force mode).
	if !dryRun && !force {
		fmt.Println("This will remove drup from the following agents:")
		for _, agent := range adapters {
			fmt.Printf("  - %s\n", agent.ID())
		}
		fmt.Println("\nState directory (~/.config/drup/) will be removed, including the config backups drup took before editing your agent configs.")
		fmt.Print("\nContinue? [y/N] ")

		var response string
		fmt.Scanln(&response)
		if response != "y" && response != "Y" {
			fmt.Println("Uninstall cancelled.")
			return nil
		}
	}

	// Uninstall from adapters.
	paths, err := installer.Uninstall(adapters, dryRun)
	if err != nil {
		return fmt.Errorf("uninstall: %w", err)
	}

	if dryRun {
		fmt.Println("Dry-run mode — the following would be removed:")
		for _, path := range paths {
			fmt.Printf("  %s\n", path)
		}
		return nil
	}

	// Remove state directory.
	if err := stateRemoveFn(); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not remove state directory: %v\n", err)
	}

	// Attempt binary self-removal.
	executable, err := osExecutableFn()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not determine executable path: %v\n", err)
	} else {
		if err := os.Remove(executable); err != nil {
			fmt.Fprintf(os.Stderr, "Could not remove binary %s: %v\n", executable, err)
			fmt.Fprintf(os.Stderr, "Please remove it manually: rm %s\n", executable)
		}
	}

	fmt.Println("Uninstall complete.")
	return nil
}
