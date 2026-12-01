package installer

import (
	"os"

	"github.com/nireneko/drup/internal/atomicfile"
)

// homeDir returns the user's home directory. Package-level var for testability.
var homeDir = os.UserHomeDir

// getCWD returns the current working directory. Package-level var for testability.
var getCWD = os.Getwd

// FileStatus represents the change detection result for a single file.
type FileStatus string

const (
	FileNew       FileStatus = "new"
	FileModified  FileStatus = "modified"
	FileUnchanged FileStatus = "unchanged"
)

// SyncFileResult holds the outcome for one synced file.
type SyncFileResult struct {
	Path   string     // Absolute path of the file
	Status FileStatus // new, modified, or unchanged
}

// AgentAdapter is the interface for agent-specific installation.
type AgentAdapter interface {
	ID() string
	Detect() bool
	SkillsDir() string
	AgentsDir() string
	CommandsDir() string
	MCPConfigPath() string
	WriteSkill(name, content string) error
	WriteAgent(name, content string) error
	WriteCommand(name, content string) error
	WriteMCPConfig(content string) error
	RenderMCPConfig(snippet string) (string, error)
	RemoveSkill(name string, dryRun bool) (string, error)
	RemoveAgent(name string, dryRun bool) (string, error)
	RemoveCommand(name string, dryRun bool) (string, error)
	RemoveMCPConfig(dryRun bool) (string, error)
}

func writeAtomic(path string, content []byte) error {
	return atomicfile.WriteFile(path, content, 0o600)
}

// DetectAgents returns all detected agent adapters.
func DetectAgents() []AgentAdapter {
	home, err := homeDir()
	if err != nil {
		return nil
	}

	adapters := []AgentAdapter{
		&ClaudeAdapter{HomeDir: home},
		&OpenCodeAdapter{HomeDir: home},
		&CodexAdapter{HomeDir: home},
	}

	var detected []AgentAdapter
	for _, a := range adapters {
		if a.Detect() {
			detected = append(detected, a)
		}
	}
	return detected
}
