# Build script for Windows (PowerShell).
#
# Writes the version ("v0.0.1-<git-short-hash>") into
# internal/version/version.go, builds the binary, then restores version.go
# so the working tree stays clean.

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

$NEW_VERSION = "v0.0.1-$HASH"
Write-Host "Building version $NEW_VERSION"

# Back up, inject the version, build, then restore the original file.
Copy-Item $VERSION_FILE $BACKUP
(Get-Content $BACKUP -Raw) -replace '(?m)^var Version = .*', "var Version = `"$NEW_VERSION`"" |
    Set-Content $VERSION_FILE -NoNewline

try {
    $env:CGO_ENABLED = "0"
    $env:GOEXPERIMENT = "greenteagc"
    go build -o crush.exe .
    Write-Host "Built ./crush.exe ($NEW_VERSION)"
} finally {
    Move-Item $BACKUP $VERSION_FILE -Force
}
