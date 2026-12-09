package installer

import (
	"path/filepath"
)

// OpenCodeAdapter handles OpenCode installation.
type OpenCodeAdapter struct {
	HomeDir string
}

func (a *OpenCodeAdapter) ID() string { return "opencode" }

func (a *OpenCodeAdapter) Detect() bool {
	return dirExists(filepath.Join(a.HomeDir, ".config", "opencode"))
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
	return writeSkillFile(a.SkillsDir(), name, content)
}

func (a *OpenCodeAdapter) WriteAgent(name, content string) error {
	return writeDirFile(a.AgentsDir(), name, content)
}

func (a *OpenCodeAdapter) WriteCommand(name, content string) error {
	return writeDirFile(a.CommandsDir(), name, content)
}

func (a *OpenCodeAdapter) RenderMCPConfig(snippet string) (string, error) {
	return renderJSONMCPConfig(a.MCPConfigPath(), "mcp", snippet)
}

func (a *OpenCodeAdapter) WriteMCPConfig(content string) error {
	return writeMCPConfig(a.RenderMCPConfig, a.MCPConfigPath(), content)
}

func (a *OpenCodeAdapter) RemoveSkill(name string, dryRun bool) (string, error) {
	return removeSkillDir(a.SkillsDir(), name, dryRun)
}

func (a *OpenCodeAdapter) RemoveAgent(name string, dryRun bool) (string, error) {
	return removeGlobFiles(a.AgentsDir(), []string{name}, dryRun)
}

func (a *OpenCodeAdapter) RemoveCommand(name string, dryRun bool) (string, error) {
	return removeGlobFiles(a.CommandsDir(), []string{name}, dryRun)
}

func (a *OpenCodeAdapter) RemoveMCPConfig(dryRun bool) (string, error) {
	return removeJSONMCPConfig(a.MCPConfigPath(), "mcp", false, dryRun)
}
