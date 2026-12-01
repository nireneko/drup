package installer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// OpenCodeAdapter handles OpenCode installation.
type OpenCodeAdapter struct {
	HomeDir string
}

func (a *OpenCodeAdapter) ID() string { return "opencode" }

func (a *OpenCodeAdapter) Detect() bool {
	dir := filepath.Join(a.HomeDir, ".config", "opencode")
	_, err := os.Stat(dir)
	return err == nil
}

func (a *OpenCodeAdapter) SkillsDir() string {
	return filepath.Join(a.HomeDir, ".config", "opencode", "skills")
}

func (a *OpenCodeAdapter) MCPConfigPath() string {
	return filepath.Join(a.HomeDir, ".config", "opencode", "opencode.json")
}

func (a *OpenCodeAdapter) AgentsDir() string {
	return filepath.Join(a.HomeDir, ".config", "opencode", "agents")
}

func (a *OpenCodeAdapter) CommandsDir() string {
	return filepath.Join(a.HomeDir, ".config", "opencode", "commands")
}

func (a *OpenCodeAdapter) WriteSkill(name, content string) error {
	// OpenCode skills are directories: ~/.config/opencode/skills/<name>/SKILL.md
	dir := filepath.Join(a.SkillsDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644)
}

func (a *OpenCodeAdapter) WriteAgent(name, content string) error {
	dir := a.AgentsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
}

func (a *OpenCodeAdapter) WriteCommand(name, content string) error {
	dir := a.CommandsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
}

func (a *OpenCodeAdapter) RenderMCPConfig(snippet string) (string, error) {
	configPath := a.MCPConfigPath()

	// Read existing config or start fresh.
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

	// Parse the rendered snippet.
	var snippetVal any
	if err := json.Unmarshal([]byte(snippet), &snippetVal); err != nil {
		return "", fmt.Errorf("invalid MCP snippet: %w", err)
	}

	// Ensure "mcp" key exists.
	mcp, ok := config["mcp"].(map[string]any)
	if !ok {
		mcp = make(map[string]any)
	}
	mcp["drup"] = snippetVal
	config["mcp"] = mcp

	merged, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal merged config: %w", err)
	}
	return string(merged), nil
}

func (a *OpenCodeAdapter) WriteMCPConfig(content string) error {
	merged, err := a.RenderMCPConfig(content)
	if err != nil {
		return err
	}

	configPath := a.MCPConfigPath()
	return writeAtomic(configPath, []byte(merged))
}

func (a *OpenCodeAdapter) RemoveSkill(name string, dryRun bool) (string, error) {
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

func (a *OpenCodeAdapter) RemoveAgent(name string, dryRun bool) (string, error) {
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

func (a *OpenCodeAdapter) RemoveCommand(name string, dryRun bool) (string, error) {
	pattern := filepath.Join(a.CommandsDir(), name)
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

func (a *OpenCodeAdapter) RemoveMCPConfig(dryRun bool) (string, error) {
	configPath := a.MCPConfigPath()
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		return "", nil
	}

	if dryRun {
		return configPath, nil
	}

	// Read existing config.
	data, err := os.ReadFile(configPath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", configPath, err)
	}

	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		return "", fmt.Errorf("corrupt config %s: %w", configPath, err)
	}

	// Delete drup key from mcp.
	mcp, ok := config["mcp"].(map[string]any)
	if !ok {
		return "", nil // no mcp key, nothing to remove
	}
	delete(mcp, "drup")

	// If mcp is now empty, remove the mcp key too.
	if len(mcp) == 0 {
		delete(config, "mcp")
	}

	// Marshal with indent.
	updated, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal updated config: %w", err)
	}

	if err := writeAtomic(configPath, updated); err != nil {
		return "", err
	}
	return configPath, nil
}
