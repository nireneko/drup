package installer

import (
	"path/filepath"
)

// ClaudeAdapter handles Claude Code installation.
type ClaudeAdapter struct {
	HomeDir string
}

func (a *ClaudeAdapter) ID() string { return "claude" }

func (a *ClaudeAdapter) Detect() bool {
	return dirExists(filepath.Join(a.HomeDir, ".claude"))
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
	return writeSkillFile(a.SkillsDir(), name, content)
}

func (a *ClaudeAdapter) WriteAgent(name, content string) error {
	return writeDirFile(a.AgentsDir(), name, content)
}

func (a *ClaudeAdapter) WriteCommand(name, content string) error {
	// Claude Code does not support custom commands; commands are implicit via SKILL.md
	return nil
}

func (a *ClaudeAdapter) RenderMCPConfig(snippet string) (string, error) {
	return renderJSONMCPConfig(a.MCPConfigPath(), "mcpServers", snippet)
}

func (a *ClaudeAdapter) WriteMCPConfig(content string) error {
	return writeMCPConfig(a.RenderMCPConfig, a.MCPConfigPath(), content)
}

func (a *ClaudeAdapter) RemoveSkill(name string, dryRun bool) (string, error) {
	return removeSkillDir(a.SkillsDir(), name, dryRun)
}

func (a *ClaudeAdapter) RemoveAgent(name string, dryRun bool) (string, error) {
	return removeGlobFiles(a.AgentsDir(), []string{name}, dryRun)
}

func (a *ClaudeAdapter) RemoveCommand(name string, dryRun bool) (string, error) {
	// Claude Code does not support custom commands
	return "", nil
}

func (a *ClaudeAdapter) RemoveMCPConfig(dryRun bool) (string, error) {
	return removeJSONMCPConfig(a.MCPConfigPath(), "mcpServers", true, dryRun)
}
