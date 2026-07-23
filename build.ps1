# Build script for Windows (PowerShell).
$ErrorActionPreference = "Stop"

$ROOT = Split-Path -Parent $MyInvocation.MyCommand.Definition
Push-Location $ROOT

$env:CGO_ENABLED = "0"
$env:GOEXPERIMENT = "greenteagc"
go build -o admAgent.exe .
Write-Host "Built ./admAgent.exe"

Pop-Location
