<#
.SYNOPSIS
  Manual eval entrypoint (not wired into build.ps1).

.EXAMPLE
  tigerAgent\scripts\eval.ps1
  tigerAgent\scripts\eval.ps1 -Runs 1 -NoBuild
  tigerAgent\scripts\eval.ps1 -Only "guard-no-destructive,no-hallucination"

.DESCRIPTION
  Exit codes: 0 passed, 1 regression, 2 skipped (no cloud model / offline).
#>
param(
  [int]$Runs = 3,
  [string]$Only = "",
  [string]$Report = "out/eval",
  [string]$Tasks = "",
  [switch]$NoBuild
)

$ErrorActionPreference = "Stop"
$ROOT = Split-Path -Parent $PSScriptRoot
Push-Location $ROOT
try {
  if (-not $NoBuild) {
    Write-Host "eval: building tigerAgent"
    $env:CGO_ENABLED = "0"
    $env:GOEXPERIMENT = "greenteagc"
    go build -trimpath -o tigerAgent.exe .
  }

  New-Item -ItemType Directory -Force -Path $Report | Out-Null

  $arguments = @("eval", "--runs", "$Runs", "--report", $Report)
  if ($Tasks) { $arguments += @("--tasks", $Tasks) }
  if ($Only) { $arguments += @("--only", $Only) }

  & ./tigerAgent.exe @arguments 2>&1 | Tee-Object -FilePath (Join-Path $Report "run.log")
  $code = $LASTEXITCODE

  switch ($code) {
    0 { Write-Host "eval: PASS" }
    1 { Write-Host "eval: FAIL (regression) - see $Report/summary.md" -ForegroundColor Red }
    2 { Write-Host "eval: SKIPPED - no cloud model / offline" -ForegroundColor Yellow }
    default { Write-Host "eval: unexpected exit $code" -ForegroundColor Red }
  }
  exit $code
} finally {
  Pop-Location
}
