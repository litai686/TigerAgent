# Build script for Windows (PowerShell).
$ErrorActionPreference = "Stop"
# Avoid console-host progress rendering crash (IndexOutOfRange in Write-Progress/Out-LineOutput)
$ProgressPreference = "SilentlyContinue"
# Ensure UTF-8 output to avoid console buffer issues with mixed encoding
[System.Console]::OutputEncoding = [System.Text.Encoding]::UTF8

$ROOT = Split-Path -Parent $MyInvocation.MyCommand.Definition
Push-Location $ROOT
# Keep .NET APIs (e.g. [System.IO.File]) on the same directory as the script
[Environment]::CurrentDirectory = $ROOT

# Load .NET compression assembly (avoids Compress-Archive's Write-Progress crash)
Add-Type -AssemblyName System.IO.Compression.FileSystem

$DIST = Join-Path $ROOT "dist"
$STAGE = Join-Path $DIST ".stage"

$VERSION = Select-String -Path "internal/version/version.go" -Pattern 'Version = "([^"]*)"' | ForEach-Object { $_.Matches.Groups[1].Value }
if (-not $VERSION) {
    Write-Error "Error: failed to extract version from internal/version/version.go"
    exit 1
}
$COMMIT = "unknown"
try {
    $commitOutput = git rev-parse --short=6 HEAD 2>$null
    if ($commitOutput) { $COMMIT = $commitOutput }
} catch {
    $COMMIT = "unknown"
}

Remove-Item -Recurse -Force $DIST -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force -Path $DIST | Out-Null

# Build
$env:CGO_ENABLED = "0"
$env:GOEXPERIMENT = "greenteagc"
go build `
  -trimpath `
  -ldflags "-s -w -X github.com/tigerAgent/tigerAgent/internal/version.Version=${VERSION} -X github.com/tigerAgent/tigerAgent/internal/version.Commit=${COMMIT} -X github.com/tigerAgent/tigerAgent/internal/version.BuildID=${COMMIT}" `
  -o "$DIST\tigerAgent.exe" .
Write-Host "Built $DIST\tigerAgent.exe"

# Generate completions and manpages
New-Item -ItemType Directory -Force -Path "$STAGE\completions", "$STAGE\manpages" | Out-Null
go run . completion bash > "$STAGE\completions\tigerAgent.bash"
go run . completion zsh > "$STAGE\completions\tigerAgent.zsh"
go run . completion fish > "$STAGE\completions\tigerAgent.fish"
$manOutput = ((go run . man) -join "`n") + "`n"
$bytes = [System.Text.Encoding]::UTF8.GetBytes($manOutput)
$outputStream = [System.IO.File]::Create("$STAGE\manpages\tigerAgent.1.gz")
$gzipStream = New-Object System.IO.Compression.GZipStream($outputStream, [System.IO.Compression.CompressionMode]::Compress)
$gzipStream.Write($bytes, 0, $bytes.Length)
$gzipStream.Close()
$outputStream.Close()

# Detect OS/ARCH for package name
$OS = go env GOOS
$ARCH = go env GOARCH
if ($ARCH -eq "amd64") { $ARCH = "x86_64" }
# Capitalize OS name (windows -> Windows)
$OS = $OS.Substring(0,1).ToUpper() + $OS.Substring(1)

$PKG_NAME = "tigerAgent_${VERSION}_${OS}_${ARCH}_server"
$PKG_DIR = Join-Path $DIST $PKG_NAME
$PKG_FILE = Join-Path $DIST "${PKG_NAME}.zip"

# Package
New-Item -ItemType Directory -Force -Path "$PKG_DIR\completions", "$PKG_DIR\manpages" | Out-Null
Copy-Item "$DIST\tigerAgent.exe" "$PKG_DIR\"
Copy-Item "LICENSE.md", "README.md" "$PKG_DIR\"
Copy-Item "$STAGE\completions\*" "$PKG_DIR\completions\"
Copy-Item "$STAGE\manpages\*" "$PKG_DIR\manpages\"
# Use .NET ZipFile instead of Compress-Archive to avoid Write-Progress crash
if (Test-Path $PKG_FILE) { Remove-Item -Force $PKG_FILE }
[System.IO.Compression.ZipFile]::CreateFromDirectory($PKG_DIR, $PKG_FILE)
Write-Host "Packaged $PKG_FILE"

# Cleanup temp files
Remove-Item -Recurse -Force $STAGE, $PKG_DIR

Pop-Location
