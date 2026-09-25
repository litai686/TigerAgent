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

$VERSION = Select-String -Path "internal/version/version.go" -Pattern 'Version = "([^"]*)"' | ForEach-Object { $_.Matches.Groups[1].Value }
if (-not $VERSION) {
    Write-Error "Error: failed to extract version from internal/version/version.go"
    exit 1
}
$COMMIT = git rev-parse --short=6 HEAD 2>$null
if (-not $COMMIT) { $COMMIT = "unknown" }

# Build
$env:CGO_ENABLED = "0"
$env:GOEXPERIMENT = "greenteagc"
go build `
  -trimpath `
  -ldflags "-s -w -X github.com/admAgent/admAgent/internal/version.Version=${VERSION} -X github.com/admAgent/admAgent/internal/version.Commit=${COMMIT} -X github.com/admAgent/admAgent/internal/version.BuildID=${COMMIT}" `
  -o admAgent.exe .
Write-Host "Built ./admAgent.exe"

# Generate completions and manpages
Remove-Item -Recurse -Force completions, manpages -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force -Path completions, manpages | Out-Null
go run . completion bash > ./completions/admAgent.bash
go run . completion zsh > ./completions/admAgent.zsh
go run . completion fish > ./completions/admAgent.fish
$manOutput = ((go run . man) -join "`n") + "`n"
$bytes = [System.Text.Encoding]::UTF8.GetBytes($manOutput)
$outputStream = [System.IO.File]::Create("./manpages/admAgent.1.gz")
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

$PKG_NAME = "admAgent_${VERSION}_${OS}_${ARCH}"
$PKG_FILE = "${PKG_NAME}.zip"

# Package
New-Item -ItemType Directory -Force -Path "${PKG_NAME}/completions", "${PKG_NAME}/manpages" | Out-Null
Copy-Item "admAgent.exe" "${PKG_NAME}/"
Copy-Item "LICENSE.md", "README.md" "${PKG_NAME}/"
Copy-Item "completions/*" "${PKG_NAME}/completions/"
Copy-Item "manpages/*" "${PKG_NAME}/manpages/"
# Use .NET ZipFile instead of Compress-Archive to avoid Write-Progress crash
if (Test-Path "${PKG_FILE}") { Remove-Item -Force "${PKG_FILE}" }
[System.IO.Compression.ZipFile]::CreateFromDirectory("${PKG_NAME}", "${PKG_FILE}")
Write-Host "Packaged ${PKG_FILE}"

# Copy to ../adm-binaries (binary repo shared with the ADM desktop app)
$BINARIES_DIR = Join-Path $ROOT "..\adm-binaries"
New-Item -ItemType Directory -Force -Path $BINARIES_DIR | Out-Null
Copy-Item "${PKG_FILE}" $BINARIES_DIR -Force
Write-Host "Copied to ${BINARIES_DIR}\${PKG_FILE}"

# Cleanup temp files
Remove-Item -Recurse -Force completions, manpages, $PKG_NAME

Pop-Location
