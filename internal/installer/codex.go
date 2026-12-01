package installer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// CodexAdapter handles Codex installation.
type CodexAdapter struct {
	HomeDir string
}

var codexAgentNames = []string{
	"drup-contrib",
	"drup-custom",
	"drup-preflight",
	"drup-rector",
	"drup-theme",
	"drup-validator",
}

func (a *CodexAdapter) ID() string { return "codex" }

func (a *CodexAdapter) Detect() bool {
	dir := filepath.Join(a.HomeDir, ".codex")
	_, err := os.Stat(dir)
	return err == nil
}

func (a *CodexAdapter) SkillsDir() string {
	return filepath.Join(a.HomeDir, ".codex", "skills")
}

func (a *CodexAdapter) MCPConfigPath() string {
	return filepath.Join(a.HomeDir, ".codex", "config.toml")
}

func (a *CodexAdapter) AgentsDir() string {
	return filepath.Join(a.HomeDir, ".codex", "agents")
}

func (a *CodexAdapter) CommandsDir() string {
	// Codex custom prompts are exposed as /prompts:<name>.
	return filepath.Join(a.HomeDir, ".codex", "prompts")
}

func (a *CodexAdapter) WriteSkill(name, content string) error {
	dir := filepath.Join(a.SkillsDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644)
}

func (a *CodexAdapter) WriteAgent(name, content string) error {
	dir := a.AgentsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
}

func (a *CodexAdapter) WriteCommand(name, content string) error {
	dir := a.CommandsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
}

func (a *CodexAdapter) RenderMCPConfig(snippet string) (string, error) {
	var parsed struct {
		Command    string   `json:"command"`
		Args       []string `json:"args"`
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(snippet), &parsed); err != nil {
		return "", fmt.Errorf("invalid Codex MCP snippet: %w", err)
	}
	drup, ok := parsed.MCPServers["drup"]
	if !ok {
		drup.Command = parsed.Command
		drup.Args = parsed.Args
	}
	if drup.Command == "" {
		return "", fmt.Errorf("invalid Codex MCP snippet: missing drup command")
	}

	configPath := a.MCPConfigPath()
	data, err := os.ReadFile(configPath)
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("read %s: %w", configPath, err)
	}

	section := "[mcp_servers.drup]\ncommand = " + strconv.Quote(drup.Command) + "\nargs = ["
	for i, arg := range drup.Args {
		if i > 0 {
			section += ", "
		}
		section += strconv.Quote(arg)
	}
	section += "]\n"
	config := replaceCodexMCPSection(string(data), section)
	return replaceCodexAgentSections(config, a.AgentsDir()), nil
}

func (a *CodexAdapter) WriteMCPConfig(content string) error {
	merged, err := a.RenderMCPConfig(content)
	if err != nil {
		return err
	}
	return writeAtomic(a.MCPConfigPath(), []byte(merged))
}

func (a *CodexAdapter) RemoveSkill(name string, dryRun bool) (string, error) {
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

func (a *CodexAdapter) RemoveAgent(name string, dryRun bool) (string, error) {
	// Current Codex installs use TOML role configs. Also remove legacy Markdown
	// files left by older drup releases.
	names := []string{name}
	if strings.HasSuffix(name, ".md") {
		names = append(names, strings.TrimSuffix(name, ".md")+".toml")
	}
	var matches []string
	for _, candidate := range names {
		found, err := filepath.Glob(filepath.Join(a.AgentsDir(), candidate))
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

func (a *CodexAdapter) RemoveCommand(name string, dryRun bool) (string, error) {
	path := filepath.Join(a.CommandsDir(), name)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return "", nil
	}
	if !dryRun {
		if err := os.Remove(path); err != nil {
			return "", err
		}
	}
	return path, nil
}

func (a *CodexAdapter) RemoveMCPConfig(dryRun bool) (string, error) {
	path := a.MCPConfigPath()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return "", nil
	}
	if dryRun {
		return path, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	updated := removeCodexMCPSection(string(data))
	updated = removeCodexAgentSections(updated)
	if updated == string(data) {
		return "", nil
	}
	// Nothing but drup's own tables were in the file: drop it instead of
	// leaving an empty config behind.
	if strings.TrimSpace(updated) == "" {
		if err := os.Remove(path); err != nil {
			return "", err
		}
		return path, nil
	}
	if err := writeAtomic(path, []byte(updated)); err != nil {
		return "", err
	}
	return path, nil
}

// replaceCodexMCPSection updates only drup's TOML table, preserving every
// other Codex setting and MCP server.
func replaceCodexMCPSection(config, section string) string {
	config = removeCodexMCPSection(config)
	if config != "" && !strings.HasSuffix(config, "\n") {
		config += "\n"
	}
	if config != "" {
		config += "\n"
	}
	return config + section
}

func replaceCodexAgentSections(config, agentsDir string) string {
	// Every part ends with a newline, so joining with one more newline leaves
	// exactly one blank line between TOML tables.
	var parts []string
	if existing := strings.TrimRight(removeCodexAgentSections(config), "\n"); existing != "" {
		parts = append(parts, existing+"\n")
	}
	for _, name := range codexAgentNames {
		parts = append(parts, "[agents."+name+"]\n"+
			"description = "+strconv.Quote("Drup "+strings.TrimPrefix(name, "drup-")+" migration agent")+"\n"+
			"config_file = "+strconv.Quote(filepath.Join(agentsDir, name+".toml"))+"\n")
	}
	return strings.Join(parts, "\n")
}

func removeCodexAgentSections(config string) string {
	lines := strings.SplitAfter(config, "\n")
	var kept []string
	removing := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			name := strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
			removing = false
			for _, agentName := range codexAgentNames {
				if name == "agents."+agentName || strings.HasPrefix(name, "agents."+agentName+".") {
					removing = true
					break
				}
			}
		}
		if !removing {
			kept = append(kept, line)
		}
	}
	remaining := strings.TrimRight(strings.Join(kept, ""), "\n")
	if remaining == "" {
		return ""
	}
	return remaining + "\n"
}

func removeCodexMCPSection(config string) string {
	lines := strings.SplitAfter(config, "\n")
	var kept []string
	removing := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			name := strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
			removing = name == "mcp_servers.drup" || name == `mcp_servers."drup"` || strings.HasPrefix(name, "mcp_servers.drup.") || strings.HasPrefix(name, `mcp_servers."drup".`)
		}
		if !removing {
			kept = append(kept, line)
		}
	}
	remaining := strings.TrimRight(strings.Join(kept, ""), "\n")
	if remaining == "" {
		return ""
	}
	return remaining + "\n"
}
