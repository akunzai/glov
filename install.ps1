<#
.SYNOPSIS
  Installs or upgrades glov on an x64 Windows 11 PC: downloads a release, checks its SHA-256 and runs its
  glov host install, which asks for administrator approval only when glov-broker is missing or too old.

.DESCRIPTION
  From a normal (not elevated) PowerShell:
    irm https://raw.githubusercontent.com/akunzai/glov/main/install.ps1 | iex

  With options:
    & ([scriptblock]::Create((irm https://raw.githubusercontent.com/akunzai/glov/main/install.ps1))) -Version v0.11.0

.PARAMETER Version
  Install that release instead of the latest.

.PARAMETER Yes
  Do not ask before restarting a running glovd.
#>
param([string]$Version = 'latest', [switch]$Yes)

# In a child scope: under iex these settings would otherwise stay in the user's session.
& {
  param([string]$Version, [bool]$Yes)
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue'  # it slows Windows PowerShell's downloads many times over
  # Windows PowerShell may not offer TLS 1.2, which GitHub requires.
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
  $repo = 'akunzai/glov'

  if ($env:OS -ne 'Windows_NT') { throw "This installs glov on Windows; for macOS see https://github.com/$repo/blob/main/docs/install.md" }
  # PROCESSOR_ARCHITEW6432 is the PC's in a 32-bit PowerShell.
  $arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
  if ($arch -ne 'AMD64') { throw "glov needs an x64 PC; this one is $arch" }
  $me = [Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()
  if ($me.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'Run this from a normal PowerShell, not an elevated one: glovd runs as you, and Windows asks for approval when it is needed'
  }

  if ($Version -eq 'latest') {
    $Version = (Invoke-RestMethod -UseBasicParsing "https://api.github.com/repos/$repo/releases/latest").tag_name
    if (-not $Version) { throw 'Cannot tell the latest release' }
  }
  $Version = 'v' + $Version.TrimStart('v')

  $glovHome = if ($env:GLOV_HOME) { $env:GLOV_HOME } else { Join-Path $env:LOCALAPPDATA 'glov' }
  $bin = Join-Path $glovHome 'bin'
  $running = Get-Process glovd -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq (Join-Path $bin 'glovd.exe') }
  if ($running -and -not $Yes) {
    $what = 'glovd restarts, which cuts off running exec jobs and share syncs; VMs keep running.'
    if (-not [Environment]::UserInteractive -or [Console]::IsInputRedirected) { throw "$what Not upgrading without confirmation: pass -Yes" }
    if ((Read-Host "Install glov ${Version}? $what [y/N]") -notmatch '^(y|yes)$') { Write-Host 'nothing changed'; return }
  }

  $name = "glov-$($Version.TrimStart('v'))-windows-x64"
  $base = "https://github.com/$repo/releases/download/$Version"
  $work = Join-Path ([IO.Path]::GetTempPath()) "glov-install-$([Guid]::NewGuid())"
  New-Item -ItemType Directory $work | Out-Null
  try {
    $zip = Join-Path $work "$name.zip"
    Write-Host "downloading glov $Version"
    try {
      Invoke-WebRequest -UseBasicParsing "$base/$name.zip" -OutFile $zip
      Invoke-WebRequest -UseBasicParsing "$base/$name.zip.sha256" -OutFile "$zip.sha256"
    } catch { throw "Cannot download $name.zip and its checksum: is $Version a release? $($_.Exception.Message)" }
    $expected, $file = ([IO.File]::ReadAllText("$zip.sha256")).Trim() -split '\s+'
    # .NET, not Get-FileHash: Windows PowerShell cannot load that when it inherits PowerShell 7's PSModulePath.
    $sha256 = [Security.Cryptography.SHA256]::Create()
    $stream = [IO.File]::OpenRead($zip)
    try { $actual = [BitConverter]::ToString($sha256.ComputeHash($stream)) -replace '-' } finally { $stream.Dispose() }
    if ($file -ne "$name.zip" -or $expected -ne $actual) {
      throw "The SHA-256 of $name.zip does not match: nothing installed"
    }
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    [IO.Compression.ZipFile]::ExtractToDirectory($zip, $work)

    & (Join-Path $work "$name\glov.exe") host install
    if ($LASTEXITCODE -ne 0) { throw "glov host install failed ($LASTEXITCODE)" }
  } finally {
    Remove-Item -Recurse -Force $work -ErrorAction SilentlyContinue
  }

  # glov host install put it on the user's PATH, which this session does not see yet.
  if (($env:Path -split ';') -notcontains $bin) { $env:Path = "$env:Path;$bin" }
  Write-Host "glov $Version is installed: glov --help"
} $Version $Yes.IsPresent
