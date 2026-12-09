# Architecture & Stability Refactoring

- **Objective**: Fix all identified architectural, concurrency, persistence, reliability, and maintainability issues in `drup`, with one reviewable Conventional Commit per fix.
- **Branch**: `refactor/architecture-stability` (from `main` at `f83c299`)
- **Delivery strategy**: `exception-ok` (user explicitly requested: "Muy bien, corrigelos todos, crea un commit por cada fix.")
- **Test runner**: `go vet ./...` and `go test -race ./...` (all 32 packages passing)

## Specs

- **S1**: Fix `internal/exec` subprocess lifecycle — `Setpgid: true` everywhere, per-command process-group termination + `SIGKILL` escalation, capture overridden runner funcs before spawning goroutines.
- **S2**: Unify atomic file writes (`internal/atomicfile`) and add `sync.Mutex` + advisory `flock` locking for `.drup/` persistence.
- **S3**: Fix reliability gaps — check ignored `os.WriteFile` errors, log recovered panics in `internal/metrics`, harden `internal/update` HTTP reads with `io.LimitReader` + transient retries, deduplicate `drupalorg` URL var + context-aware retries.
- **S4**: Extract `internal/pathutil` (`ResolveSymlinks`) and merge `guardedSpecCall` + `guardedSpecCallLegacy` in `internal/app/guard.go`.
- **S5**: Clean up `internal/mcp` — deduplicate `init()` 19-tool loop, replace 41 placeholder stubs in `tools.go` with uniform `ToolSpecs()` fallback, harden `isTransientError`.
- **S6**: Deduplicate `internal/packaging/templates` across Claude/Codex/OpenCode using shared contracts/skills/bodies with platform frontmatter composition.
- **S7**: Split monolithic `internal/installer/installer.go` into cohesive per-adapter and concern files.
- **S8**: Split monolithic `internal/runstate/runstate.go` into cohesive state-machine, checkpoint, inventory, and store files.
- **S9**: Split monolithic `internal/app/commands.go` and `internal/app/mcp_tools.go` into cohesive domain files.
- **S10**: Introduce injectable dependency constructors (`metrics.NewCollector`, `mcp.Server.SetMetrics`, `session.NewManager`) with parallel tests and full `-race` verification.

## Tasks

- [x] **T1** (`S1`) | route: inline | risk: item 4 (concurrency) | status: done | commits: `ae85278`, `7aa57dd`
- [x] **T2** (`S2`) | route: inline | risk: item 4 (concurrency/persistence) | status: done | commit: `1c20d89`
- [x] **T3** (`S3`) | route: inline | risk: none | status: done | commit: `af3eb0e`
- [x] **T4** (`S4`) | route: inline | risk: item 2 (security/guard) | status: done | commit: `547d662`
- [x] **T5** (`S5`) | route: inline | risk: item 3 (MCP contracts) | status: done | commit: `c910707`
- [x] **T6** (`S6`) | route: inline | risk: item 3 (packaging contracts) | status: done | commit: `2bf9fe8`
- [x] **T7** (`S7`) | route: inline | risk: none | status: done | commit: `8d37ecf`
- [x] **T8** (`S8`) | route: inline | risk: none | status: done | commit: `165d046`
- [x] **T9** (`S9`) | route: inline | risk: none | status: done | commits: `9483d75`, `39026dd`
- [x] **T10** (`S10`) | route: inline | risk: item 4 (concurrency) | status: done | commit: `1a15e7f`

## Log

- **L1** (2026-12-01): User request verbatim:
  - "Analiza la arquitectura del proyecto y comprueba que mejoras o refactorizaciones pueden hacerse para mejorar su mantenimiento y estabilidad."
  - "Muy bien, corrigelos todos, crea un commit por cada fix."
- **L2** (2026-12-01): Baseline verified on branch `refactor/architecture-stability` (from `f83c299`): `go test ./...` passed across all 30 packages.
- **L3** (2026-12-01): All 10 tasks completed across 12 atomic Conventional Commits (`ae85278`..`1a15e7f`). Final verification: `go vet ./...` exited 0; `go test -race ./...` passed across all 32 packages with 0 data races.
