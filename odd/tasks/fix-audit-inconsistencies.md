# Fix Audit Bugs & Inconsistencies

- **Objective**: Fix all bugs, guard gaps, contract/doc mismatches, and repo hygiene issues found during the 2026-12-09 codebase audit, with one Conventional Commit per fix directly on `main`.
- **Branch**: `main` (from `ed77b04`)
- **Delivery strategy**: `exception-ok` (user explicitly requested: "Corrige absolutamente todo lo que has encontrado, por cada punto que corrijas, crea un commit, puedes hacerlo directamente en main.")
- **Test runner**: `go vet ./...` and `go test -race ./...`

## Specs

- **S1**: Allow `checkpoint_commit` (in `checkpointPhase`) and `test_backup_delete` (in `PhaseInitialBackup`/`PhaseCleanup`/`PhaseReport`) in `internal/runstate/state_machine.go` (`toolAllowed`) with unit tests.
- **S2**: Fix `drup test-backup-restore` argument indexing in `internal/app/app.go` (`len(args) < 4 || args[3] != "--confirm"`, passing `args[1]` and `args[2]`) with unit tests.
- **S3**: Allow `core_upgrade_apply` with `dry_run: true` without `ActionConfirmCoreUpgrade` in `internal/app/guard.go` / `internal/runstate` with unit tests.
- **S4**: Enforce `backup.HasIncompleteRestore` check in `inventory_capture` / `contrib_plan` (`internal/runstate/inventory.go`) with unit tests.
- **S5**: Preserve `credentials.json` in `internal/state/state.go` (`Remove()`) by removing `state.json` and only removing `~/.config/drup/` if empty, with unit tests.
- **S6**: Check `patch.ReverseInPackage` error in `internal/app/mcp_patch.go`, remove unused `doValidatePostD11` in `internal/app/commands.go`, and fix misaligned doc comments in `mcp_scan.go`, `run_tools.go`, and `mcp_patch.go`.
- **S7**: Align `internal/packaging/templates/shared/contracts/agent-contract.json` phases with `internal/runstate/runstate.go` (and update `multiharness` if needed).
- **S8**: Fix `CLAUDE.md`, `SKILL.body.md`, `docs/cli-reference.md`, and `docs/mcp-tools.md` drift and duplicate section numbers.
- **S9**: Update `odd/tasks/drup-api-integration.md` (`S2`), commit `odd/tasks/architecture-stability-refactor.md` and `odd/tasks/fix-audit-inconsistencies.md`, and clean up/handle untracked `docs/online-*.md` and `graphify-out/`.

## Tasks

- [x] **T1** (`S1`) | route: inline | risk: item 2 (security/guard) | status: done | commit: `98654e3`
- [x] **T2** (`S2`) | route: inline | risk: none | status: done | commit: `7bb0833`
- [x] **T3** (`S3`) | route: inline | risk: item 2 (security/guard) | status: done | commit: `10afbd4`
- [x] **T4** (`S4`) | route: inline | risk: item 2 (security/guard) | status: done | commit: `11270c1`
- [x] **T5** (`S5`) | route: inline | risk: item 1 (data/credentials) | status: done | commit: `0788a4a`
- [x] **T6** (`S6`) | route: inline | risk: none | status: done | commit: `fd420a5`
- [x] **T7** (`S7`) | route: inline | risk: item 3 (packaging contracts) | status: done | commit: `41b5ffa`
- [x] **T8** (`S8`) | route: inline | risk: none | status: done | commit: `3a45f4b`
- [x] **T9** (`S9`) | route: inline | risk: none | status: done

## Log

- **L1** (2026-12-09): User request verbatim:
  - "Corrige absolutamente todo lo que has encontrado, por cada punto que corrijas, crea un commit, puedes hacerlo directamente en main."
- **L2** (2026-12-09): Full verification passed after `T1`–`T8` and `S9` edits: `go vet ./...` exited 0; `go test -race -count=1 ./...` passed across all 35 test packages with 0 failures and 0 data races.
