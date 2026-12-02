$ErrorActionPreference = "Stop"

# One-command installer for agy-byom on Windows (PowerShell).
$RepoDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$BinDir = Join-Path $env:LOCALAPPDATA "agy-byom\bin"
$BinPath = Join-Path $BinDir "agy-byom.exe"

New-Item -ItemType Directory -Force -Path $BinDir | Out-Null
$Prebuilt = @(
    (Join-Path $RepoDir "agy-byom.exe"),
    (Join-Path $RepoDir "dist\agy-byom-windows-amd64.exe")
) | Where-Object { Test-Path $_ } | Select-Object -First 1

if (Get-Command go -ErrorAction SilentlyContinue) {
    Write-Host "==> Building agy-byom.exe..."
    Push-Location $RepoDir
    try {
        & go build -trimpath -ldflags="-s -w" -o $BinPath .\cmd\agy-byom
        if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    } finally {
        Pop-Location
    }
} elseif ($Prebuilt) {
    Write-Host "==> Using prebuilt binary: $Prebuilt"
    Copy-Item -Force $Prebuilt $BinPath
} else {
    Write-Error "Go 1.26+ is required to build agy-byom from source (or place a prebuilt agy-byom.exe in $RepoDir)."
    exit 1
}
Write-Host "Installed binary: $BinPath"

# Add BinDir to User PATH if missing
$UserPath = [Environment]::GetEnvironmentVariable("Path", "User")
if (-not ($UserPath -split ";" | Where-Object { $_ -eq $BinDir })) {
    $NewPath = if ([string]::IsNullOrWhiteSpace($UserPath)) { $BinDir } else { "$UserPath;$BinDir" }
    [Environment]::SetEnvironmentVariable("Path", $NewPath, "User")
    $env:Path = "$env:Path;$BinDir"
    Write-Host "Added $BinDir to User PATH."
}

Write-Host "==> Installing Startup launcher & Antigravity integration..."
& $BinPath install --sync

Write-Host "==> Installing Antigravity plugin (BYOM Studio, MCP, Hooks)..."
& $BinPath install-plugin --source (Join-Path $RepoDir "plugin")

Write-Host "==> Running diagnostics..."
& $BinPath doctor

Write-Host ""
Write-Host "Ready!"
Write-Host "  1. Open Antigravity IDE -> right pane -> BYOM Studio"
Write-Host "  2. Add a provider, paste your Base URL & API key, pick or fetch models, and click Save & Apply."
