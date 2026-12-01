// Package mcp implements the MCP (Model Context Protocol) transport layer
// over stdio JSON-RPC 2.0. The handlers in this file are non-functional
// placeholders generated directly from ToolSpecs(). They are intentionally
// overridable via Server.RegisterTool:
//
//   - In production, internal/app.WireMCPTools installs the real handlers
//     which perform the actual work — drush, composer, rector, Drupal.org HTTP, etc.
//   - In tests or when WireMCPTools is NOT called, these stubs keep the
//     server crash-free so tools/list still produces a valid catalog.
//
// If you need real behavior, never edit this file. Implement it in
// internal/app/mcp_tools.go and register it with s.RegisterTool(name, ...).
package mcp

import (
	"encoding/json"
)

// defaultTools returns uniform placeholder handlers for every stub-marked
// descriptor in ToolSpecs(), exposed before internal/app.WireMCPTools overrides
// them with production handlers.
func defaultTools() map[string]ToolHandler {
	specs := ToolSpecs()
	tools := make(map[string]ToolHandler, len(specs))
	for _, spec := range specs {
		if !spec.Stub {
			continue
		}
		tools[spec.Name] = unwiredStubHandler(spec.Name)
	}
	return tools
}

func unwiredStubHandler(toolName string) ToolHandler {
	return func(args json.RawMessage) (json.RawMessage, error) {
		if len(args) > 0 {
			var decoded map[string]any
			if err := json.Unmarshal(args, &decoded); err != nil {
				return nil, err
			}
		}
		return json.Marshal(map[string]any{
			"tool":    toolName,
			"success": false,
			"message": "tool requires production wiring",
		})
	}
}
