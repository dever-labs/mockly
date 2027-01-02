#!/usr/bin/env pwsh
<#
.SYNOPSIS
  Install Mockly from GitHub Releases on Windows.

.DESCRIPTION
  Downloads the mockly-windows-amd64.exe release asset and installs it as
  mockly.exe, then adds the install directory to the current user's PATH
  if it isn't there already.

.PARAMETER Version
  Release tag to install (default: latest). Can also be set via the
  MOCKLY_VERSION environment variable. While the latest release is still
  being published (its binaries are attached a few minutes after it
  appears), "latest" installs the newest release that has them. "latest" is
  resolved on the GitHub API at https://api.github.com, or at the
  MOCKLY_GITHUB_API_URL environment variable.

.PARAMETER InstallDir
  Directory to place the binary (default: $env:LOCALAPPDATA\mockly). Can
  also be set via the INSTALL_DIR environment variable.

.PARAMETER BaseUrl
  Where release assets are downloaded from, e.g. an Artifactory mirror of
  GitHub releases (default: https://github.com/dever-labs/mockly/releases/download).
  Assets are fetched from <BaseUrl>/<Version>/<asset>, as the SDKs do. Can
  also be set via the MOCKLY_DOWNLOAD_BASE_URL environment variable. "latest"
  is still resolved on GitHub, so set the version with a mirror. Must be
  https:// unless the MOCKLY_ALLOW_INSECURE_DOWNLOAD environment variable
  is 1.

.EXAMPLE
  irm https://raw.githubusercontent.com/dever-labs/mockly/main/install.ps1 | iex

.EXAMPLE
  $env:MOCKLY_VERSION = "v0.14.0"
  irm https://raw.githubusercontent.com/dever-labs/mockly/main/install.ps1 | iex

.EXAMPLE
  .\install.ps1 -Version v0.14.0 -InstallDir C:\tools\mockly
#>
[CmdletBinding()]
param(
  [string]$Version = $(if ($env:MOCKLY_VERSION) { $env:MOCKLY_VERSION } else { "latest" }),
  [string]$InstallDir = $(if ($env:INSTALL_DIR) { $env:INSTALL_DIR } else { "$env:LOCALAPPDATA\mockly" }),
  [string]$BaseUrl = $(if ($env:MOCKLY_DOWNLOAD_BASE_URL) { $env:MOCKLY_DOWNLOAD_BASE_URL } else { "https://github.com/dever-labs/mockly/releases/download" })
)

$ErrorActionPreference = "Stop"
$Repo = "dever-labs/mockly"
$ApiUrl = $(if ($env:MOCKLY_GITHUB_API_URL) { $env:MOCKLY_GITHUB_API_URL } else { "https://api.github.com" }).TrimEnd("/")
$BaseUrl = $BaseUrl.TrimEnd("/")
# checksums.txt comes from the same place as the binary, so it only catches a
# corrupted download, not a tampered one, over a connection anyone can change.
if (-not $BaseUrl.StartsWith("https://", [StringComparison]::OrdinalIgnoreCase)) {
  if ($env:MOCKLY_ALLOW_INSECURE_DOWNLOAD -ne "1") {
    throw "The download base URL must be an https:// URL: $BaseUrl`nSet `$env:MOCKLY_ALLOW_INSECURE_DOWNLOAD = '1' to download over it anyway."
  }
  Write-Warning "Downloading over an insecure connection ($BaseUrl); the checksum does not protect against tampering."
}

# ── Detect arch ────────────────────────────────────────────────────────────
$Arch = switch ($env:PROCESSOR_ARCHITECTURE) {
  "AMD64" { "amd64" }
  default {
    throw "Unsupported architecture: $($env:PROCESSOR_ARCHITECTURE) (only amd64 Windows binaries are published)"
  }
}

$BinaryName = "mockly-windows-$Arch.exe"

# ── Resolve version ────────────────────────────────────────────────────────
# Whether the release has this platform's binary and checksums.txt where
# they are downloaded from.
function Test-ReleaseAssets([string]$Tag) {
  foreach ($name in @($BinaryName, "checksums.txt")) {
    try {
      Invoke-WebRequest -UseBasicParsing -Method Head -Uri "$BaseUrl/$Tag/$name" | Out-Null
    } catch {
      return $false
    }
  }
  return $true
}

if ($Version -eq "latest") {
  Write-Host "Resolving latest Mockly version..."
  $headers = @{ "Accept" = "application/vnd.github+json" }
  $release = Invoke-RestMethod -UseBasicParsing -Headers $headers `
    -Uri "$ApiUrl/repos/$Repo/releases/latest"
  $Version = $release.tag_name
  # A new release is created a few minutes before its binaries are attached.
  # In that window, install the newest release that has them.
  if (-not [string]::IsNullOrWhiteSpace($Version) -and -not (Test-ReleaseAssets $Version)) {
    $latest = $Version
    $releases = Invoke-RestMethod -UseBasicParsing -Headers $headers `
      -Uri "$ApiUrl/repos/$Repo/releases?per_page=10"
    $ready = @($releases) | Where-Object {
      -not $_.draft -and -not $_.prerelease -and
      (@($_.assets.name) -contains $BinaryName) -and (@($_.assets.name) -contains "checksums.txt")
    } | Select-Object -First 1
    if (-not $ready) {
      throw "The latest release, $latest, has no $BinaryName yet, and no recent release has one. Set -Version or `$env:MOCKLY_VERSION explicitly."
    }
    $Version = $ready.tag_name
    Write-Warning "The latest release, $latest, has no $BinaryName yet (it is still being published); installing $Version."
  }
}

if ([string]::IsNullOrWhiteSpace($Version)) {
  throw "Failed to resolve version. Set -Version or `$env:MOCKLY_VERSION explicitly."
}

# ── Download ───────────────────────────────────────────────────────────────
$DownloadUrl = "$BaseUrl/$Version/$BinaryName"
$ChecksumsUrl = "$BaseUrl/$Version/checksums.txt"
$TmpFile = New-TemporaryFile
$TmpChecksums = New-TemporaryFile

try {
  Write-Host "Installing mockly $Version (windows/$Arch)..."
  Invoke-WebRequest -UseBasicParsing -Uri $DownloadUrl -OutFile $TmpFile

  # ── Verify checksum ────────────────────────────────────────────────────────
  Invoke-WebRequest -UseBasicParsing -Uri $ChecksumsUrl -OutFile $TmpChecksums

  $checksumLine = Select-String -Path $TmpChecksums -Pattern " $([regex]::Escape($BinaryName))$" |
    Select-Object -First 1
  if (-not $checksumLine) {
    throw "Failed to find a checksum for $BinaryName in $ChecksumsUrl"
  }
  $expectedSha256 = ($checksumLine.Line -split "\s+")[0]

  $actualSha256 = (Get-FileHash -Path $TmpFile -Algorithm SHA256).Hash
  if ($actualSha256 -ne $expectedSha256.ToUpperInvariant()) {
    throw "Checksum mismatch for ${BinaryName}:`n  expected: $expectedSha256`n  actual:   $actualSha256"
  }
  Write-Host "Checksum verified."

  # ── Install ──────────────────────────────────────────────────────────────
  New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
  $TargetPath = Join-Path $InstallDir "mockly.exe"
  Move-Item -Force -Path $TmpFile -Destination $TargetPath
} finally {
  Remove-Item -Force -ErrorAction SilentlyContinue $TmpFile, $TmpChecksums
}

# ── Add to PATH (current user) if not already present ─────────────────────
$UserPath = [Environment]::GetEnvironmentVariable("Path", "User")
if (-not ($UserPath -split ";" | Where-Object { $_ -eq $InstallDir })) {
  Write-Host "Adding $InstallDir to your user PATH (restart your shell to pick it up)..."
  [Environment]::SetEnvironmentVariable("Path", "$UserPath;$InstallDir", "User")
}

Write-Host "mockly $Version installed to $TargetPath"
