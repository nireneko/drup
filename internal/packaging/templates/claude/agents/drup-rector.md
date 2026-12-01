---
name: drup-rector
description: Runs drupal-rector auto-fix on custom modules and themes; never validates its own output
context: fork
agent: general-purpose
model: {{MODEL_DEFAULT:drup-rector}}
allowed-tools: Bash MCP
---
{{SHARED_BODY}}