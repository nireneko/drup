package installer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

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

func dirExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func writeSkillFile(skillsDir, name, content string) error {
	dir := filepath.Join(skillsDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644)
}

func writeDirFile(dir, name, content string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
}

func removeSkillDir(skillsDir, name string, dryRun bool) (string, error) {
	dir := filepath.Join(skillsDir, name)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return "", nil
	}
	if !dryRun {
		if err := os.RemoveAll(dir); err != nil {
			return "", err
		}
	}
	return dir, nil
}

func removeGlobFiles(dir string, patterns []string, dryRun bool) (string, error) {
	var matches []string
	for _, p := range patterns {
		found, err := filepath.Glob(filepath.Join(dir, p))
		if err != nil {
			return "", err
		}
		matches = append(matches, found...)
	}
	if len(matches) == 0 {
		return "", nil
	}
	if !dryRun {
		for _, match := range matches {
			if err := os.Remove(match); err != nil {
				return "", err
			}
		}
	}
	return matches[0], nil
}

func renderJSONMCPConfig(configPath, sectionKey, snippet string) (string, error) {
	var config map[string]any
	data, err := os.ReadFile(configPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("read %s: %w", configPath, err)
		}
		config = make(map[string]any)
	} else if err := json.Unmarshal(data, &config); err != nil {
		return "", fmt.Errorf("corrupt config %s: %w", configPath, err)
	}

	var snippetVal any
	if err := json.Unmarshal([]byte(snippet), &snippetVal); err != nil {
		return "", fmt.Errorf("invalid MCP snippet: %w", err)
	}

	section, ok := config[sectionKey].(map[string]any)
	if !ok {
		section = make(map[string]any)
	}
	section["drup"] = snippetVal
	config[sectionKey] = section

	merged, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal merged config: %w", err)
	}
	return string(merged), nil
}

func writeMCPConfig(render func(string) (string, error), configPath, content string) error {
	merged, err := render(content)
	if err != nil {
		return err
	}
	return writeAtomic(configPath, []byte(merged))
}

func removeJSONMCPConfig(configPath, sectionKey string, removeIfEmpty, dryRun bool) (string, error) {
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		return "", nil
	}
	if dryRun {
		return configPath, nil
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", configPath, err)
	}

	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		return "", fmt.Errorf("corrupt config %s: %w", configPath, err)
	}

	section, ok := config[sectionKey].(map[string]any)
	if !ok {
		return "", nil
	}
	delete(section, "drup")
	if len(section) == 0 {
		delete(config, sectionKey)
	}

	if removeIfEmpty && len(config) == 0 {
		if err := os.Remove(configPath); err != nil {
			return "", err
		}
		return configPath, nil
	}

	updated, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal updated config: %w", err)
	}
	if err := writeAtomic(configPath, updated); err != nil {
		return "", err
	}
	return configPath, nil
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
