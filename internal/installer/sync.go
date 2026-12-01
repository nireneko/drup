package installer

import (
	"bytes"
	"fmt"
	"github.com/nireneko/drup/internal/packaging"
	"os"
	"path/filepath"
	"strings"
)

func resolveFilePath(agent AgentAdapter, path string) string {
	switch {
	case path == "SKILL.md":
		return filepath.Join(agent.SkillsDir(), "drup", "SKILL.md")
	case path == ".mcp.json" || path == "mcp.json":
		return agent.MCPConfigPath()
	case path == "CLAUDE.md":
		projectDir, _ := getCWD()
		return filepath.Join(projectDir, "CLAUDE.md")
	case path == "copilot-instructions.md":
		projectDir, _ := getCWD()
		return filepath.Join(projectDir, ".github", "copilot-instructions.md")
	case strings.HasPrefix(path, "agents/"):
		name := strings.TrimPrefix(path, "agents/")
		return filepath.Join(agent.AgentsDir(), name)
	case strings.HasPrefix(path, "commands/"):
		name := strings.TrimPrefix(path, "commands/")
		return filepath.Join(agent.CommandsDir(), name)
	case strings.HasPrefix(path, "skills/"):
		// Strip all leading "skills/" prefixes to avoid nested skills/skills/ paths.
		rest := path
		for strings.HasPrefix(rest, "skills/") {
			rest = strings.TrimPrefix(rest, "skills/")
		}
		// Deduplicate SKILL.md appearing as a directory segment (SKILL.md/SKILL.md → SKILL.md).
		rest = strings.ReplaceAll(rest, "SKILL.md/", "")
		// If the path ends with SKILL.md, use it directly; otherwise append SKILL.md.
		if strings.HasSuffix(rest, "SKILL.md") {
			return filepath.Join(agent.SkillsDir(), rest)
		}
		return filepath.Join(agent.SkillsDir(), rest, "SKILL.md")
	default:
		return filepath.Join(agent.SkillsDir(), path, "SKILL.md")
	}
}

// computeIntendedContent returns the content to compare/write for a given file.
// For .mcp.json, it uses the adapter's RenderMCPConfig to get the post-merge content.
func computeIntendedContent(agent AgentAdapter, path, content string) (string, error) {
	if path == ".mcp.json" || path == "mcp.json" {
		return agent.RenderMCPConfig(content)
	}
	return content, nil
}

// writeFileContent writes content to the given path, creating parent directories as needed.
func writeFileContent(agent AgentAdapter, path, content string) error {
	absPath := resolveFilePath(agent, path)
	dir := filepath.Dir(absPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create dir for %s: %w", absPath, err)
	}
	return os.WriteFile(absPath, []byte(content), 0o644)
}

// Install writes skill files, agent definitions, and MCP config to all detected agents.
// It compares intended content against existing files, skips unchanged files,
// and creates a backup only when at least one file is new or modified.
// Returns []SyncFileResult with one entry per file per agent.
func Install(agents []AgentAdapter, binaryPath string, files map[string]string) ([]SyncFileResult, error) {
	// Phase 1: Compute status for all files across all agents.
	type filePlan struct {
		agent   AgentAdapter
		path    string
		content string
		status  FileStatus
	}
	var allPlans []filePlan
	var allResults []SyncFileResult

	for _, agent := range agents {
		for path, content := range files {
			// contracts/ is render-time metadata consumed by packaging tests. It is
			// not an agent skill and must never be routed through the default
			// skill-path fallback.
			if strings.HasPrefix(path, "contracts/") {
				continue
			}
			intended, err := computeIntendedContent(agent, path, content)
			if err != nil {
				return nil, fmt.Errorf("compute content for %s/%s: %w", agent.ID(), path, err)
			}

			absPath := resolveFilePath(agent, path)
			status := FileNew

			existing, err := os.ReadFile(absPath)
			if err == nil {
				if bytes.Equal(existing, []byte(intended)) {
					status = FileUnchanged
				} else {
					status = FileModified
				}
			}

			allPlans = append(allPlans, filePlan{agent: agent, path: path, content: intended, status: status})
			allResults = append(allResults, SyncFileResult{Path: absPath, Status: status})
		}
	}

	// Phase 2: Backup agents that have any new or modified files. The MCP
	// config is backed up separately because it lives outside the skills
	// directory and belongs to the user, not to drup.
	backedUp := make(map[string]bool)
	for _, p := range allPlans {
		if p.status != FileUnchanged && !backedUp[p.agent.ID()] {
			if err := BackupConfig(p.agent.SkillsDir()); err != nil {
				return nil, fmt.Errorf("backup config for %s: %w", p.agent.ID(), err)
			}
			if err := BackupFile(p.agent.MCPConfigPath()); err != nil {
				return nil, fmt.Errorf("backup MCP config for %s: %w", p.agent.ID(), err)
			}
			backedUp[p.agent.ID()] = true
		}
	}

	// Phase 3: Write only new or modified files.
	for _, p := range allPlans {
		if p.status == FileUnchanged {
			continue
		}
		if err := writeFileContent(p.agent, p.path, p.content); err != nil {
			return nil, fmt.Errorf("write %s to %s: %w", p.path, p.agent.ID(), err)
		}
	}

	return allResults, nil
}

// Uninstall removes skill files, agent definitions, and MCP config from all provided agents.
// It returns the list of paths removed (or would-be-removed in dry-run mode).
func Uninstall(agents []AgentAdapter, dryRun bool) ([]string, error) {
	var paths []string

	for _, agent := range agents {
		// Remove every skill directory drup installed, not just the main one.
		skills, err := packaging.SkillNames(agent.ID())
		if err != nil {
			return paths, fmt.Errorf("resolve skills for %s: %w", agent.ID(), err)
		}
		for _, skill := range skills {
			if path, err := agent.RemoveSkill(skill, dryRun); err != nil {
				return paths, fmt.Errorf("remove skill from %s: %w", agent.ID(), err)
			} else if path != "" {
				paths = append(paths, path)
			}
		}

		// Remove agent files using glob pattern.
		if path, err := agent.RemoveAgent("drup-*.md", dryRun); err != nil {
			return paths, fmt.Errorf("remove agents from %s: %w", agent.ID(), err)
		} else if path != "" {
			paths = append(paths, path)
		}

		// Remove command files.
		if path, err := agent.RemoveCommand("drup.md", dryRun); err != nil {
			return paths, fmt.Errorf("remove command from %s: %w", agent.ID(), err)
		} else if path != "" {
			paths = append(paths, path)
		}

		// Remove MCP config.
		if path, err := agent.RemoveMCPConfig(dryRun); err != nil {
			return paths, fmt.Errorf("remove MCP config from %s: %w", agent.ID(), err)
		} else if path != "" {
			paths = append(paths, path)
		}
	}

	return paths, nil
}
