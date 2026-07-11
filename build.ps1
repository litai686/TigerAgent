# Build script for Windows (PowerShell).
#
# Writes the version ("v0.0.1-<git-short-hash>") into
# internal/version/version.go, builds the binary, then restores version.go
# so the working tree stays clean.
#
# Usage:
#   .\build.ps1                # Release build  -> ./admAgent.exe
#   .\build.ps1 -debug          # Debug build    -> ./admAgent_dbg.exe
#                            #   Unoptimized (no inlining) so it can be attached with
#                            #   delve. Run it with $env:ADMAGENT_DBG_LOOP=1 to emit the
#                            #   [loop] STEP/END/EMPTY_STOP_RETRY logs to ~/admAgent_loop.log.

param(
    # Plain [switch]$Debug: we deliberately omit [CmdletBinding()] so its
    # auto-injected common -Debug parameter does NOT collide with this one.
    # PowerShell binding is case-insensitive, so `-debug` and `-Debug` both work.
    [switch]$Debug
)

$ErrorActionPreference = "Stop"

$ROOT = Split-Path -Parent $MyInvocation.MyCommand.Definition
Push-Location $ROOT

$VERSION_FILE = "internal/version/version.go"
$BACKUP = "$VERSION_FILE.bak"

# Determine the short git hash (6 chars). Fall back when not in a git repo.
try {
    $HASH = (git rev-parse --short=6 HEAD 2>$null).Trim()
    if (-not $HASH) { $HASH = "000000" }
} catch {
    $HASH = "000000"
}

$NEW_VERSION = "v0.0.2-$HASH"
Write-Host "Building version $NEW_VERSION"

# Back up, inject the version, build, then restore the original file.
Copy-Item $VERSION_FILE $BACKUP
(Get-Content $BACKUP -Raw) -replace '(?m)^var Version = .*', "var Version = `"$NEW_VERSION`"" |
    Set-Content $VERSION_FILE -NoNewline

try {
    $env:CGO_ENABLED = "0"
    $env:GOEXPERIMENT = "greenteagc"

    if ($Debug) {
        go build -gcflags="all=-N -l" -o admAgent_dbg.exe .
        Write-Host "Built ./admAgent_dbg.exe ($NEW_VERSION) — unoptimized debug build."
        Write-Host "Tip: run with `$env:ADMAGENT_DBG_LOOP=1 to emit [loop] logs to ~/admAgent_loop.log"
    } else {
        go build -o admAgent.exe .
        Write-Host "Built ./admAgent.exe ($NEW_VERSION)"
    }
} finally {
    Move-Item $BACKUP $VERSION_FILE -Force
}
