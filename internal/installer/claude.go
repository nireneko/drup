package installer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// ClaudeAdapter handles Claude Code installation.
type ClaudeAdapter struct {
	HomeDir string
}

func (a *ClaudeAdapter) ID() string { return "claude" }

func (a *ClaudeAdapter) Detect() bool {
	dir := filepath.Join(a.HomeDir, ".claude")
	_, err := os.Stat(dir)
	return err == nil
}

func (a *ClaudeAdapter) SkillsDir() string {
	return filepath.Join(a.HomeDir, ".claude", "skills")
}

func (a *ClaudeAdapter) MCPConfigPath() string {
	// Claude Code stores user-scoped MCP servers in ~/.claude.json. Installing
	// there makes drup available from every project instead of only the
	// directory where `drup install` happened to run.
	return filepath.Join(a.HomeDir, ".claude.json")
}

func (a *ClaudeAdapter) AgentsDir() string {
	return filepath.Join(a.HomeDir, ".claude", "agents")
}

func (a *ClaudeAdapter) CommandsDir() string {
	return "" // Claude Code does not support a commands directory
}

func (a *ClaudeAdapter) WriteSkill(name, content string) error {
	// Claude Code skills are directories: ~/.claude/skills/<name>/SKILL.md
	// The directory name becomes the slash command: /drup
	dir := filepath.Join(a.SkillsDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644)
}

func (a *ClaudeAdapter) WriteAgent(name, content string) error {
	dir := a.AgentsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
}

func (a *ClaudeAdapter) WriteCommand(name, content string) error {
	// Claude Code does not support custom commands; commands are implicit via SKILL.md
	return nil
}

func (a *ClaudeAdapter) RenderMCPConfig(snippet string) (string, error) {
	configPath := a.MCPConfigPath()

	// Read existing .mcp.json or start fresh.
	var config map[string]any
	data, err := os.ReadFile(configPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("read %s: %w", configPath, err)
		}
		config = make(map[string]any)
	} else {
		if err := json.Unmarshal(data, &config); err != nil {
			return "", fmt.Errorf("corrupt config %s: %w", configPath, err)
		}
	}

	// Parse the rendered snippet (command + args object).
	var snippetVal any
	if err := json.Unmarshal([]byte(snippet), &snippetVal); err != nil {
		return "", fmt.Errorf("invalid MCP snippet: %w", err)
	}

	// Ensure "mcpServers" key exists.
	mcpServers, ok := config["mcpServers"].(map[string]any)
	if !ok {
		mcpServers = make(map[string]any)
	}
	mcpServers["drup"] = snippetVal
	config["mcpServers"] = mcpServers

	merged, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal merged config: %w", err)
	}
	return string(merged), nil
}

func (a *ClaudeAdapter) WriteMCPConfig(content string) error {
	merged, err := a.RenderMCPConfig(content)
	if err != nil {
		return err
	}

	configPath := a.MCPConfigPath()
	return writeAtomic(configPath, []byte(merged))
}

func (a *ClaudeAdapter) RemoveSkill(name string, dryRun bool) (string, error) {
	dir := filepath.Join(a.SkillsDir(), name)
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

func (a *ClaudeAdapter) RemoveAgent(name string, dryRun bool) (string, error) {
	// Support glob patterns like "drup-*.md"
	pattern := filepath.Join(a.AgentsDir(), name)
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return "", err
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

func (a *ClaudeAdapter) RemoveCommand(name string, dryRun bool) (string, error) {
	// Claude Code does not support custom commands
	return "", nil
}

func (a *ClaudeAdapter) RemoveMCPConfig(dryRun bool) (string, error) {
	path := a.MCPConfigPath()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return "", nil
	}

	if dryRun {
		return path, nil
	}

	// Read existing .mcp.json.
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}

	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		return "", fmt.Errorf("corrupt config %s: %w", path, err)
	}

	// Delete drup key from mcpServers.
	mcpServers, ok := config["mcpServers"].(map[string]any)
	if !ok {
		return "", nil // no mcpServers key, nothing to remove
	}
	delete(mcpServers, "drup")

	// If mcpServers is now empty, remove the mcpServers key too.
	if len(mcpServers) == 0 {
		delete(config, "mcpServers")
	}

	// If config is now empty, delete the file.
	if len(config) == 0 {
		if err := os.Remove(path); err != nil {
			return "", err
		}
		return path, nil
	}

	// Marshal with indent.
	updated, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal updated config: %w", err)
	}

	if err := writeAtomic(path, updated); err != nil {
		return "", err
	}
	return path, nil
}
