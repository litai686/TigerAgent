# Build script for Windows (PowerShell).
$ErrorActionPreference = "Stop"

$ROOT = Split-Path -Parent $MyInvocation.MyCommand.Definition
Push-Location $ROOT

$env:CGO_ENABLED = "0"
$env:GOEXPERIMENT = "greenteagc"
$COMMIT = git rev-parse --short=6 HEAD
go build -ldflags "-X github.com/admAgent/admAgent/internal/version.Commit=$COMMIT" -o admAgent.exe .
Write-Host "Built ./admAgent.exe"

Pop-Location
