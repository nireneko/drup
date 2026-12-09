# drup-api.nireneko.com Integration & Credentials

- **Objective**: Integrate `https://drup-api.nireneko.com` as the primary module compatibility and upgrade-history provider for `drup` with automatic fallback to `updates.drupal.org`, backed by a global `~/.config/drup/credentials.json` store and `drup auth` CLI.
- **Branch**: `feat/drup-api-integration`
- **Test runner**: `go vet ./...` and `go test -race ./...`

## Specs

- **S1**: Store API credentials globally in `~/.config/drup/credentials.json` (`0600` permissions, keyed by provider name e.g. `drup_api` with `base_url` defaulting to `https://drup-api.nireneko.com` and `api_key`), managed via `drup auth set-key <provider>`, `drup auth status`, and `drup auth remove <provider>` (never exposing secrets in CLI positional args by default; support `--stdin` and no-echo prompt).
- **S2**: Implement `internal/drupapi` HTTP client for `GET /api/v1/drupal-modules/versions` (batched up to 20 modules, `ETag`/`If-None-Match`), `GET /api/v1/drupal-modules/upgrades`, and `POST /api/v1/drupal-modules/upgrades`. Auth flow: if no `api_key` is configured, do not connect and return `ErrNoAPIKey` immediately to trigger fallback; if `api_key` is configured, try without `X-Drup-Key` first, retry with `X-Drup-Key` on `401`/`403`, and return an error on continued failure to trigger fallback.
- **S3**: Wire `internal/drupapi` into `internal/drupalorg` (`ModuleReleaseInfo`, `UpgradePath`, `CheckRelease`, plus batch/history/report helpers) with transparent fallback to `updates.drupal.org`, and expose upgrade history/reporting in CLI/MCP (`internal/app`, `internal/mcp` + `go generate ./...`).
- **S4**: Verify with unit tests (`httptest`), `go vet ./...`, `go test -race ./...`, and real live requests against `https://drup-api.nireneko.com` (including `GET /versions`, `GET /upgrades`, `POST /upgrades`).

## Tasks

- [x] **T1** (`S1`) | route: inline | risk: item 2 (security/credentials) | status: done | commit: `cc238ab`
- [x] **T2** (`S2`) | route: inline | risk: item 2 (security/auth header) | status: done | commit: `af7926f`
- [x] **T3** (`S3`) | route: inline | risk: item 3 (MCP/CLI contracts) | status: done | commit: `b7dcaec`
- [x] **T4** (`S4`) | route: inline | risk: none | status: done | commit: `925836a`

## Log

- **L1** (2026-12-09): User request verbatim:
  - "X-Drup-Key me parece una cabecera valida, en el futuro ya la añadiré al otro proyecto, y por ahora, podriamos hacer probar sin API key, si falla probar con API key, si falla fallback en d.o?? de esa manera, en el futuro podemos quitar la opción sin API key y todo funcionará igual, y actualmente no habrá problemas porque está abierta, y en caso de que no exista una API key que nisiquiera intente conectarse y salte directamente al fallback. Incluye tambien los POST. De echo, puedes hacer pruebas reales, yo borraré los registros en la bbdd de producción cuando termines, el proyecto apenas lleva 30 minutos online y nadie sabe que existe."
- **L2** (2026-12-09): Full verification passed: `go vet ./...`, `go test -race ./...` (all packages), and live E2E against `https://drup-api.nireneko.com` (`drup auth set-key`, `drup contrib pathauto`, MCP `contrib_report_upgrade` id=1, `contrib_upgrade_history` total=1).
