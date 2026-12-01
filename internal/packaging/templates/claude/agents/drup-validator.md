---
name: drup-validator
description: Runs scan/validate/upgrade_scan analysis and reports structured findings — never fixes, never approves
context: fork
agent: general-purpose
model: {{MODEL_DEFAULT:drup-validator}}
allowed-tools: MCP
---
{{SHARED_BODY}}