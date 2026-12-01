---
name: drup-preflight
description: Detects Drupal environment, checks prerequisites, installs missing dev dependencies
context: fork
agent: general-purpose
model: {{MODEL_DEFAULT:drup-preflight}}
allowed-tools: Bash MCP
---
{{SHARED_BODY}}