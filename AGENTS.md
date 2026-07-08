# Crush Development Guide

Terminal-based AI coding assistant by [Charm](https://charm.land). Module
path: `github.com/charmbracelet/crush`.

## Build

Crush builds with CGO disabled. The version string is written into
`internal/version/version.go` at build time in the form
`v0.0.1-<short-git-hash>` and the working tree is left clean afterwards.

Use the platform build script (preferred — sets `CGO_ENABLED=0` and
`GOEXPERIMENT=greenteagc` automatically and stamps the version):

```
./build.sh     # Linux / macOS
.\build.ps1    # Windows (PowerShell)
```

For a manual build without the scripts:

```
CGO_ENABLED=0 GOEXPERIMENT=greenteagc go build .
```

## Test

```
go test -race -failfast ./...      # all tests
go test ./internal/agent -run TestFoo  # single test
go test ./... -update              # regenerate .golden files
```

CI runs on ubuntu, macos, and windows. Tests use `-race -failfast`.

### Golden file debugging (internal/ui/diffview/)

Update golden files:

```
cd internal/ui/diffview && go test ./... -update
```

Inspect a golden file by printing it directly, e.g.:

```
cat internal/ui/diffview/testdata/TestDiffViewWidth/Unified/*.golden
```

## Lint & Format

```
./scripts/check_log_capitalization.sh                                   # log msgs must start with a capital
golangci-lint run --path-mode=abs --config=".golangci.yml" --timeout=5m # lint
golangci-lint run --path-mode=abs --config=".golangci.yml" --timeout=5m --fix  # auto-fix
gofumpt -w .                                                            # format
```

`scripts/check_log_capitalization.sh` checks that log messages start with a
capital letter. This is enforced in CI.

golangci-lint config is `.golangci.yml`. Notable: `errcheck`, `ineffassign`,
and `unused` are disabled. `gofumpt` and `goimports` are enabled as
formatters.

## Codegen

```
sqlc generate                                                                  # Go from SQL queries
go run github.com/swaggo/swag/cmd/swag@v1.16.6 init \                            # OpenAPI spec
  --generalInfo main.go --dir . --output internal/swagger \
  --packageName swagger --parseDependency --parseInternal --parseDepth 5
go run main.go schema > schema.json                                            # config schema.json
```

Migrations live in `internal/db/migrations/`. SQL queries in `internal/db/sql/`.

## Architecture

```
main.go                     CLI entry (cobra via internal/cmd)
internal/
  app/app.go                Top-level wiring: DB, config, agents, LSP, MCP, events
  cmd/                      CLI commands (root, run, login, models, stats, sessions)
  config/                   Config struct, crush.json loading, provider resolution
  agent/                    SessionAgent, Coordinator, tools, prompt templates
    tools/                  Built-in tools — each has .go + .md description
    templates/              System prompt Go templates (*.md.tpl)
    mcp/                    MCP client integration
  hooks/                    Hook engine: user shell commands on tool events
  session/                  Session CRUD (SQLite)
  message/                  Message model and content types
  db/                       SQLite via sqlc (sql/, migrations/)
  lsp/                      LSP client manager, auto-discovery
  ui/                       Bubble Tea v2 TUI (see internal/ui/AGENTS.md)
  permission/               Tool permission checking
  skills/                   Skill file discovery and loading
  shell/                    Bash execution with background job support
  pubsub/                   Internal pub/sub
  server/                   API server (Unix socket / named pipe)
```

## Key Patterns

- **Config is a Service**: accessed via `config.Service`, not global state.
- **Tools are self-documenting**: `.go` implementation + `.md` description
  in `internal/agent/tools/`.
- **System prompts are Go templates**: `internal/agent/templates/*.md.tpl`
  with runtime data injected.
- **Context files**: Crush reads AGENTS.md, CRUSH.md, CLAUDE.md, GEMINI.md
  (and `.local` variants) from the working directory.
- **Hooks run before permission checks**. Engine is `internal/hooks/`,
  decorator is `internal/agent/hooked_tool.go`. See `HOOKS.md` for the
  user-facing protocol.

## Code Style

- Format with `gofumpt` (stricter than gofmt). Run `gofumpt -w .` before
  committing.
- Imports: `goimports` grouping (stdlib, external, internal).
- Testing: use `require` (not `assert`), `t.Parallel()`, `t.SetEnv()`,
  `t.Tempdir()` (auto-cleaned).
- Log messages: capital letter start, enforced by
  `scripts/check_log_capitalization.sh`.
- Comments: capital letter start, period end. Wrap at 78 columns.
- JSON tags: snake_case. File permissions: octal (0o755, 0o644).

## Committing

Use semantic commits: `fix:`, `feat:`, `chore:`, `refactor:`, `docs:`,
`sec:`. Keep to one line when possible.

## TUI

For TUI work, read `internal/ui/AGENTS.md` first — it covers the hybrid
rendering pipeline, centralized message handling, component patterns, and
file organization.
