// setup-openssh-server.ps1, written next to setup.ps1 on the unattend image of a VM created with --ssh. It is an unmodified
// copy of https://gist.github.com/akunzai/1a61e403f38948fcdbcaf5f139be0728 at revision 74c1a2e: update it from there, byte
// for byte, together with its SHA-256 in WindowsProvisionerTests.

extension WindowsAssets {
    static let openSSHScript = ##"""
<#
.SYNOPSIS
  Quickly install and configure Windows OpenSSH Server with public key authentication and strict ACLs.
.DESCRIPTION
  Supports Windows 10/11 and Windows Server 2019/2022/2025:
  1. Checks Administrator elevation.
  2. Supports uninstallation (-Uninstall): stops services, removes Feature on Demand (FOD) or Win32-OpenSSH service, and cleans firewall rules (-PurgeData to purge config/keys).
  3. Supports dual installation modes:
     - Default mode (Standalone Win32-OpenSSH): Downloads latest official Win32-OpenSSH from GitHub (recommended for all Windows versions; avoids FOD libcrypto missing entrypoint, logs ACL crash, and service startup timeout bugs).
     - FOD mode (-UseFOD / -UseFeatureOnDemand): Installs Windows native OpenSSH.Server via Feature on Demand (FOD).
  4. Supports standalone ACL repair (-FixPermissions) to resolve Error 1067 / Event ID 7034.
  5. Sets sshd service startup type to Automatic and starts the service.
  6. Creates or reconciles the Windows Defender Firewall inbound rule (OpenSSH-Server-In-TCP): the configured TCP
     port, the Domain and Private profiles (-FirewallProfile to change; Public only on request), bound to the sshd.exe
     in use. Warns when the current network is not covered or Group Policy ignores local firewall rules.
  7. Deploys public keys with strict ACLs using Well-Known SIDs (*S-1-5-18 and *S-1-5-32-544) for cross-language Windows compatibility:
     - Administrator (default): %ProgramData%\ssh\administrators_authorized_keys (SYSTEM and Administrators Full Control only).
     - Specific user (-ForUser <username>): C:\Users\<username>\.ssh\authorized_keys (User and SYSTEM Full Control only).
     - If no key is provided, creates an empty authorized keys file with verified ACLs.
  8. Provides option to disable password authentication (-DisablePasswordAuth).
  9. Supports skipping installation (-SkipInstall, or auto-skipped if sshd already exists when providing a key).
.EXAMPLE
  # Install official standalone Win32-OpenSSH (default), start service, and configure empty authorized keys ACL
  .\setup-openssh-server.ps1

  # Explicitly opt-in to install via Windows native Feature on Demand (FOD)
  .\setup-openssh-server.ps1 -UseFOD

  # Fix folder and key ACL permissions and restart sshd (fixes Error 1067 / Event 7034)
  .\setup-openssh-server.ps1 -FixPermissions

  # Uninstall OpenSSH Server (preserves ProgramData\ssh configuration and keys)
  .\setup-openssh-server.ps1 -Uninstall

  # Completely uninstall OpenSSH Server and purge ProgramData\ssh
  .\setup-openssh-server.ps1 -Uninstall -PurgeData

  # Skip installation and append public key to existing OpenSSH server
  .\setup-openssh-server.ps1 -SkipInstall -PublicKey "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5... user@host"

  # Pass public key directly (auto-skips install if server already exists)
  .\setup-openssh-server.ps1 -PublicKey "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5... user@host"

  # Read public key from file
  .\setup-openssh-server.ps1 -KeyFilePath "id_ed25519.pub"

  # Configure authorized_keys for specific standard user
  .\setup-openssh-server.ps1 -PublicKey "ssh-ed25519 ..." -ForUser "alice"

  # Deploy public key and disable password authentication
  .\setup-openssh-server.ps1 -PublicKey "ssh-ed25519 ..." -DisablePasswordAuth

  # Auto-detect PowerShell 7 and configure as DefaultShell (runs by default during setup and -FixPermissions)
  .\setup-openssh-server.ps1

  # Explicitly specify custom DefaultShell path
  .\setup-openssh-server.ps1 -DefaultShell "C:\Program Files\PowerShell\7\pwsh.exe"

  # Skip configuring or modifying DefaultShell
  .\setup-openssh-server.ps1 -SkipDefaultShell

  # Also allow SSH on Public networks (default: Domain and Private only)
  .\setup-openssh-server.ps1 -FirewallProfile Domain, Private, Public
#>
[CmdletBinding()]
param(
  [Parameter(Position = 0)]
  [string]$PublicKey = '',

  [Parameter()]
  [string]$KeyFilePath = '',

  [Parameter()]
  [string]$ForUser = '',

  [Parameter()]
  [switch]$DisablePasswordAuth,

  [Parameter()]
  [int]$Port = 22,

  [Parameter()]
  [Alias('UseFeatureOnDemand')]
  [switch]$UseFOD,

  # No-op: standalone Win32-OpenSSH is already the default. Kept so older command lines keep working.
  [Parameter()]
  [switch]$UseWin32OpenSSH,

  [Parameter()]
  [switch]$SkipInstall,

  [Parameter()]
  [switch]$Uninstall,

  [Parameter()]
  [switch]$PurgeData,

  [Parameter()]
  [switch]$FixPermissions,

  [Parameter()]
  [ValidateSet('Domain', 'Private', 'Public', 'Any')]
  [string[]]$FirewallProfile = @('Domain', 'Private'),

  [Parameter()]
  [string]$DefaultShell = '',

  [Parameter()]
  [switch]$SkipDefaultShell
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

# 1. Check Administrator elevation
$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $isAdmin) {
  Write-Error "This script must be executed with Administrator privileges in PowerShell!"
}

# Check if sshd service is already present
$existingSshdService = Get-Service -Name sshd -ErrorAction SilentlyContinue
$win32InstallDir = "$env:ProgramFiles\OpenSSH"
$isWin32Installed = (Test-Path "$win32InstallDir\sshd.exe")

# Resolve OpenSSH binary directory
$openSshBinDir = if ($isWin32Installed) {
  $win32InstallDir
} elseif ($existingSshdService) {
  try {
    $svcPath = (Get-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Services\sshd").ImagePath
    if ($svcPath) {
      $resolvedExe = ($svcPath -replace '"', '').Trim()
      Split-Path -Parent $resolvedExe
    } else {
      "$env:SystemRoot\System32\OpenSSH"
    }
  } catch {
    "$env:SystemRoot\System32\OpenSSH"
  }
} else {
  "$env:SystemRoot\System32\OpenSSH"
}

# Core ACL repair function (Strict SDDL, logs directory permission, host keys and authorized keys ACL)
function Repair-OpenSshPermissions {
  [CmdletBinding()]
  param(
    [string]$BinDir = "$env:SystemRoot\System32\OpenSSH"
  )

  Write-Host "=== Repairing OpenSSH Directory and Key ACL Permissions ===" -ForegroundColor Cyan
  $sshDataDir = "$env:ProgramData\ssh"
  if (-not (Test-Path $sshDataDir)) {
    New-Item -ItemType Directory -Path $sshDataDir -Force | Out-Null
  }

  # Ensure host keys exist
  $sshKeygenExe = Join-Path $BinDir "ssh-keygen.exe"
  if (-not (Test-Path $sshKeygenExe)) { $sshKeygenExe = "ssh-keygen" }
  $hostKeys = Get-ChildItem -Path $sshDataDir -Filter "ssh_host_*_key" -ErrorAction SilentlyContinue
  if (-not $hostKeys) {
    Write-Host "Generating OpenSSH host keys (ssh-keygen -A)..." -ForegroundColor Yellow
    try {
      & $sshKeygenExe -A | Out-Null
    } catch {
      Write-Warning "Failed to execute ssh-keygen -A: $($_.Exception.Message)"
    }
  }

  # Apply Microsoft recommended SDDL (SYSTEM and BUILTIN\Administrators Full Control, Authenticated Users Read)
  # Uses Well-Known SIDs to ensure compatibility with non-English Windows locales (SYSTEM: *S-1-5-18, Administrators: *S-1-5-32-544)
  try {
    $sddl = "O:BAD:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;AU)"
    $secDesc = New-Object System.Security.AccessControl.RawSecurityDescriptor $sddl

    foreach ($dir in @($sshDataDir, "$sshDataDir\logs")) {
      if (-not (Test-Path $dir)) {
        New-Item -ItemType Directory -Path $dir -Force | Out-Null
      }
      $acl = Get-Acl -Path $dir
      $acl.SetSecurityDescriptorSddlForm($secDesc.GetSddlForm('All'))
      Set-Acl -Path $dir -AclObject $acl
    }

    # Grant NT SERVICE\sshd Full Control on logs folder (fixes OpenSSH 9.5.2.1 startup crash)
    try {
      & icacls.exe "$sshDataDir\logs" /grant "NT SERVICE\sshd:(OI)(CI)(F)" 2>$null | Out-Null
    } catch {}

    # Host keys must be owned by SYSTEM or Administrators, and no other user may have access, or sshd (running as
    # SYSTEM) rejects them and exits with "no hostkeys available". ssh-keygen -A run from a user session (e.g. an
    # unattended first-logon command) leaves that user as the owner with an explicit Modify ACE, which
    # /inheritance:r keeps, so take ownership and drop that ACE first.
    # https://github.com/PowerShell/Win32-OpenSSH/wiki/Security-protection-of-various-files-in-Win32-OpenSSH
    Get-ChildItem -Path $sshDataDir -Filter "ssh_host_*_key*" -ErrorAction SilentlyContinue | ForEach-Object {
      & icacls.exe $_.FullName /setowner "*S-1-5-18" /q | Out-Null
      & icacls.exe $_.FullName /remove:g $env:USERNAME /q | Out-Null
    }

    # Lock down private host keys: remove inheritance, grant SYSTEM and Administrators Full Control
    Get-ChildItem -Path $sshDataDir -Filter "ssh_host_*_key" -ErrorAction SilentlyContinue | ForEach-Object {
      & icacls.exe $_.FullName /inheritance:r /grant "*S-1-5-18:F" /grant "*S-1-5-32-544:F" | Out-Null
    }

    # Allow read permissions on public host keys
    Get-ChildItem -Path $sshDataDir -Filter "ssh_host_*_key.pub" -ErrorAction SilentlyContinue | ForEach-Object {
      & icacls.exe $_.FullName /inheritance:r /grant "*S-1-5-18:F" /grant "*S-1-5-32-544:F" /grant "*S-1-5-11:R" | Out-Null
    }

    # Allow read permissions on sshd_config
    if (Test-Path "$sshDataDir\sshd_config") {
      & icacls.exe "$sshDataDir\sshd_config" /inheritance:r /grant "*S-1-5-18:F" /grant "*S-1-5-32-544:F" /grant "*S-1-5-11:R" | Out-Null
    }

    # Lock down administrator authorized keys file if present
    $adminKeys = "$sshDataDir\administrators_authorized_keys"
    if (Test-Path $adminKeys) {
      & icacls.exe $adminKeys /inheritance:r /grant "*S-1-5-32-544:F" /grant "*S-1-5-18:F" | Out-Null
    }

    Write-Host "Directory and key ACL permissions repaired successfully." -ForegroundColor Green
  } catch {
    Write-Warning "Warning while configuring ACL for ${sshDataDir}: $($_.Exception.Message)"
  }
}

function Show-OpenSshStartupFailureAdvice {
  [CmdletBinding()]
  param(
    [string]$CurrentBinDir = "$env:SystemRoot\System32\OpenSSH"
  )

  Write-Host ""
  Write-Host "==========================================================================" -ForegroundColor Red
  Write-Host "[!] RECOMMENDATION: SWITCH TO OFFICIAL STANDALONE Win32-OpenSSH" -ForegroundColor Red
  Write-Host "==========================================================================" -ForegroundColor Red
  Write-Host "The native Windows Feature on Demand (FOD) OpenSSH service frequently fails" -ForegroundColor Yellow
  Write-Host "to start on Windows Server 2025/2019 due to known system package and ACL bugs." -ForegroundColor Yellow
  Write-Host ""
  Write-Host "To resolve this, uninstall the native FOD feature and install Win32-OpenSSH:" -ForegroundColor Cyan
  Write-Host "  Step 1 (Uninstall FOD):" -ForegroundColor White
  Write-Host "    .\setup-openssh-server.ps1 -Uninstall" -ForegroundColor Green
  Write-Host "  Step 2 (Install official standalone Win32-OpenSSH from GitHub, the default mode):" -ForegroundColor White
  Write-Host "    .\setup-openssh-server.ps1" -ForegroundColor Green
  Write-Host "==========================================================================" -ForegroundColor Red
  Write-Host ""
}

function Configure-OpenSshDefaultShell {
  [CmdletBinding()]
  param(
    [string]$ExplicitShell = '',
    [switch]$Skip
  )

  if ($Skip.IsPresent) {
    Write-Host "[*] Skipping OpenSSH DefaultShell configuration (-SkipDefaultShell specified)." -ForegroundColor DarkGray
    return
  }

  Write-Host "=== Configuring OpenSSH DefaultShell ===" -ForegroundColor Cyan
  $regPath = "HKLM:\SOFTWARE\OpenSSH"
  if (-not (Test-Path $regPath)) {
    New-Item -Path $regPath -Force | Out-Null
  }

  $currentShell = (Get-ItemProperty -Path $regPath -Name DefaultShell -ErrorAction SilentlyContinue).DefaultShell

  # 1. Explicit shell specified by user
  if ($ExplicitShell) {
    if ($ExplicitShell -match '(?i)WindowsApps|Microsoft\.PowerShell_') {
      Write-Host ""
      Write-Host "==========================================================================" -ForegroundColor Red
      Write-Host "[!] WARNING: Specified DefaultShell appears to be a Microsoft Store app:" -ForegroundColor Red
      Write-Host "    $ExplicitShell" -ForegroundColor Red
      Write-Host "==========================================================================" -ForegroundColor Red
      Write-Host "Due to UWP AppExecutionAlias sandbox isolation and SYSTEM service token constraints," -ForegroundColor Yellow
      Write-Host "OpenSSH Server cannot launch Store-installed apps during SSH key logons." -ForegroundColor Yellow
      Write-Host "==========================================================================" -ForegroundColor Red
      Write-Host ""
    }
    if (-not (Test-Path -LiteralPath $ExplicitShell)) {
      Write-Warning "Specified DefaultShell path does not exist on disk: $ExplicitShell"
    }
    Set-ItemProperty -Path $regPath -Name DefaultShell -Value $ExplicitShell -Type String -Force
    Write-Host "Set OpenSSH DefaultShell to: $ExplicitShell" -ForegroundColor Green
    return
  }

  # 2. Auto-detect native non-sandboxed PowerShell 7+ (pwsh.exe)
  $detectedPwsh = $null
  $pwshCandidates = @(
    "$env:ProgramFiles\PowerShell\7\pwsh.exe",
    "$env:ProgramFiles\PowerShell\7-preview\pwsh.exe",
    "${env:ProgramFiles(x86)}\PowerShell\7\pwsh.exe"
  )
  foreach ($cand in $pwshCandidates) {
    if (Test-Path -LiteralPath $cand) {
      $detectedPwsh = $cand
      break
    }
  }

  if (-not $detectedPwsh) {
    $pwshCmd = Get-Command pwsh.exe -ErrorAction SilentlyContinue
    if ($pwshCmd -and $pwshCmd.Source) {
      if ($pwshCmd.Source -notmatch '(?i)WindowsApps|Microsoft\.PowerShell_') {
        if (Test-Path -LiteralPath $pwshCmd.Source) {
          $detectedPwsh = $pwshCmd.Source
        }
      }
    }
  }

  if ($detectedPwsh) {
    if ($currentShell -ne $detectedPwsh) {
      Set-ItemProperty -Path $regPath -Name DefaultShell -Value $detectedPwsh -Type String -Force
      Write-Host "Auto-detected PowerShell 7: $detectedPwsh" -ForegroundColor Green
      Write-Host "Configured OpenSSH DefaultShell to: $detectedPwsh" -ForegroundColor Green
    } else {
      Write-Host "OpenSSH DefaultShell is already configured to: $currentShell" -ForegroundColor DarkGray
    }
    return
  }

  # 3. Check if Store-installed pwsh is present
  $storePwsh = $null
  $pwshCmd = Get-Command pwsh.exe -ErrorAction SilentlyContinue
  if ($pwshCmd -and $pwshCmd.Source -match '(?i)WindowsApps|Microsoft\.PowerShell_') {
    $storePwsh = $pwshCmd.Source
  } elseif (Test-Path "$env:LOCALAPPDATA\Microsoft\WindowsApps\pwsh.exe") {
    $storePwsh = "$env:LOCALAPPDATA\Microsoft\WindowsApps\pwsh.exe"
  }

  # 4. Check if existing DefaultShell in registry points to Store app or invalid path
  if ($currentShell) {
    if ($currentShell -match '(?i)WindowsApps|Microsoft\.PowerShell_') {
      Write-Host ""
      Write-Host "==========================================================================" -ForegroundColor Red
      Write-Host "[!] CRITICAL: Current DefaultShell points to Microsoft Store PowerShell:" -ForegroundColor Red
      Write-Host "    $currentShell" -ForegroundColor Red
      Write-Host "==========================================================================" -ForegroundColor Red
      Write-Host "Store-installed pwsh CANNOT be launched by OpenSSH under key-based logons" -ForegroundColor Yellow
      Write-Host "due to UWP sandbox restrictions (causes ERROR_ACCESS_DENIED / password prompt fallback)." -ForegroundColor Yellow
      Write-Host "Removing invalid DefaultShell registry entry to prevent SSH login failures." -ForegroundColor Yellow
      Remove-ItemProperty -Path $regPath -Name DefaultShell -Force -ErrorAction SilentlyContinue
      $currentShell = $null
      Write-Host "==========================================================================" -ForegroundColor Red
      Write-Host ""
    } elseif (-not (Test-Path -LiteralPath $currentShell)) {
      Write-Warning "Current OpenSSH DefaultShell points to '$currentShell', but the file does not exist!"
    }
  }

  Write-Host ""
  Write-Host "--------------------------------------------------------------------------" -ForegroundColor Yellow
  if ($storePwsh) {
    Write-Host "[!] NOTICE: PowerShell 7 was detected in Microsoft Store sandbox ($storePwsh)." -ForegroundColor Yellow
    Write-Host "Due to UWP AppExecutionAlias sandbox isolation and background Windows service (SYSTEM)" -ForegroundColor Yellow
    Write-Host "token constraints, OpenSSH Server CANNOT execute Store-installed PowerShell during" -ForegroundColor Yellow
    Write-Host "SSH key logins (results in ERROR_ACCESS_DENIED or password prompt fallback)." -ForegroundColor Yellow
    Write-Host "DefaultShell was NOT configured to the Store version." -ForegroundColor Yellow
  } else {
    Write-Host "[*] PowerShell 7 (pwsh.exe) was not found on this system." -ForegroundColor Yellow
    if ($currentShell) {
      Write-Host "Current OpenSSH DefaultShell remains: $currentShell" -ForegroundColor DarkGray
    } else {
      Write-Host "OpenSSH Server will use the Windows system default shell (cmd.exe)." -ForegroundColor DarkGray
    }
  }
  Write-Host ""
  Write-Host "RECOMMENDATION: Install PowerShell 7 (MSI) with Administrator privileges:" -ForegroundColor Cyan
  Write-Host "  iex `"& { `$(`irm https://aka.ms/install-powershell.ps1) } -UseMSI`"" -ForegroundColor White
  Write-Host "Or via Winget with machine scope:" -ForegroundColor Cyan
  Write-Host "  winget install --id Microsoft.PowerShell --source winget --scope machine" -ForegroundColor White
  Write-Host "--------------------------------------------------------------------------" -ForegroundColor Yellow
  Write-Host ""
}

function Set-OpenSshFirewallRule {
  [CmdletBinding()]
  param(
    [int]$ListenPort = 22,
    [string[]]$Profiles = @('Domain', 'Private'),
    [string]$SshdPath = "$env:SystemRoot\System32\OpenSSH\sshd.exe"
  )

  # Create the inbound rule, or reconcile an existing one. Merely enabling an existing rule is not enough:
  # - A rule created by another installer may be scoped to the Private profile only, while a domain-joined
  #   host applies the Domain profile, so remote connections are silently dropped (client sees a timeout).
  # - A rule created by the Feature on Demand package is bound to %SystemRoot%\System32\OpenSSH\sshd.exe; once
  #   the standalone Win32-OpenSSH (%ProgramFiles%\OpenSSH\sshd.exe) serves the port, that program filter no
  #   longer matches and the traffic is dropped as well.
  # The rule is therefore set to exactly the requested profiles (Domain and Private by default, so a laptop on
  # public Wi-Fi does not expose SSH unless -FirewallProfile Public/Any is passed) and bound to the sshd.exe
  # that actually serves the port, re-checked on every run.
  # https://learn.microsoft.com/windows-server/administration/openssh/openssh_install_firstuse
  # https://learn.microsoft.com/powershell/module/netsecurity/set-netfirewallrule
  # The registered service is the source of truth for which sshd.exe listens; fall back to the given path.
  $imagePath = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Services\sshd' -ErrorAction SilentlyContinue).ImagePath
  if ($imagePath -and $imagePath -match '^\s*"?([^"]+?\.exe)') { $SshdPath = [Environment]::ExpandEnvironmentVariables($Matches[1]) }

  $ruleName = if ($ListenPort -eq 22) { 'OpenSSH-Server-In-TCP' } else { "OpenSSH-Server-In-TCP-Custom$ListenPort" }
  $displayName = if ($ListenPort -eq 22) { 'OpenSSH SSH Server (sshd)' } else { "OpenSSH SSH Server (sshd) Port $ListenPort" }
  $wantProfiles = if ($Profiles -contains 'Any') { 'Any' } else { ($Profiles | Sort-Object -Unique) -join ', ' }
  $profileLabel = if ($wantProfiles -eq 'Any') { 'all profiles' } else { "profiles $wantProfiles" }

  $rule = Get-NetFirewallRule -Name $ruleName -ErrorAction SilentlyContinue
  if (-not $rule) {
    New-NetFirewallRule -Name $ruleName -DisplayName $displayName `
      -Enabled True -Direction Inbound -Protocol TCP -Action Allow `
      -LocalPort $ListenPort -Profile $Profiles -Program $SshdPath | Out-Null
    Write-Host "Created firewall rule $ruleName (TCP $ListenPort, $profileLabel, $SshdPath)." -ForegroundColor Green
  } else {
    $portFilter = $rule | Get-NetFirewallPortFilter
    $appFilter = $rule | Get-NetFirewallApplicationFilter
    $haveProfiles = if ("$($rule.Profile)" -eq 'Any') { 'Any' } else { ("$($rule.Profile)" -split ',\s*' | Sort-Object -Unique) -join ', ' }
    $haveProgram = [Environment]::ExpandEnvironmentVariables("$($appFilter.Program)")
    $drift = @()
    if ($rule.Enabled -ne 'True') { $drift += 'Enabled' }
    if ($rule.Action -ne 'Allow') { $drift += 'Action' }
    if ($haveProfiles -ne $wantProfiles) { $drift += "Profile ($haveProfiles)" }
    if ($haveProgram -ne $SshdPath) { $drift += "Program ($($appFilter.Program))" }
    if ($portFilter.Protocol -ne 'TCP' -or "$($portFilter.LocalPort)" -ne "$ListenPort") { $drift += "Port ($($portFilter.Protocol) $($portFilter.LocalPort))" }

    if ($drift) {
      Set-NetFirewallRule -Name $ruleName -Enabled True -Direction Inbound -Action Allow `
        -Protocol TCP -LocalPort $ListenPort -Profile $Profiles -Program $SshdPath
      Write-Host "Reconciled firewall rule $ruleName to TCP $ListenPort, $profileLabel, $SshdPath (was: $($drift -join ', '))." -ForegroundColor Green
    } else {
      Write-Host "Firewall rule $ruleName already allows TCP $ListenPort on $profileLabel for $SshdPath." -ForegroundColor DarkGray
    }
  }

  # Say so when the network this host is on now is not covered, and when a domain Group Policy makes Windows
  # ignore locally defined rules altogether.
  # https://learn.microsoft.com/windows/security/operating-system-security/network-security/windows-firewall/configure
  try {
    $activeProfiles = (Get-NetConnectionProfile -ErrorAction SilentlyContinue).NetworkCategory |
      ForEach-Object { if ("$_" -eq 'DomainAuthenticated') { 'Domain' } else { "$_" } } | Select-Object -Unique
    if ($wantProfiles -ne 'Any') {
      foreach ($active in $activeProfiles) {
        if ($Profiles -notcontains $active) {
          Write-Warning "This host is on a $active network, which rule $ruleName does not cover: SSH is unreachable over it. Pass -FirewallProfile $active (or Any) only if SSH should be reachable there."
        }
      }
    }
    foreach ($fwProfile in Get-NetFirewallProfile -PolicyStore ActiveStore -ErrorAction SilentlyContinue) {
      if ($activeProfiles -contains $fwProfile.Name -and $fwProfile.Enabled -ne 'False' -and $fwProfile.AllowLocalFirewallRules -eq 'False') {
        Write-Warning "Group Policy disallows local firewall rules on the active $($fwProfile.Name) profile; rule $ruleName has no effect. Ask your domain administrator to allow inbound TCP $ListenPort."
      }
    }
  } catch {}
}

# Add a key to an authorized keys file without dropping the keys already there. The file is rewritten as ASCII,
# which also repairs a file previously written as UTF-16 by `echo ... >>` in Windows PowerShell (sshd cannot read it).
function Add-AuthorizedKey {
  [CmdletBinding()]
  param(
    [Parameter(Mandatory)][string]$Path,
    [Parameter(Mandatory)][string]$Key
  )
  $existing = @()
  if (Test-Path -LiteralPath $Path) {
    $existing = @(Get-Content -LiteralPath $Path | Where-Object { $_.Trim() })
  }
  $newKeys = @($Key -split "`r?`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ -and $existing -notcontains $_ })
  if ($newKeys) {
    Set-Content -LiteralPath $Path -Value ($existing + $newKeys) -Force -Encoding ascii
    Write-Host "Added $($newKeys.Count) public key(s) to: $Path" -ForegroundColor Green
  } else {
    Write-Host "Public key already present in: $Path" -ForegroundColor DarkGray
  }
}

# Handle standalone permission repair mode (-FixPermissions)
if ($FixPermissions.IsPresent) {
  Repair-OpenSshPermissions -BinDir $openSshBinDir
  Configure-OpenSshDefaultShell -ExplicitShell $DefaultShell -Skip:$SkipDefaultShell
  Set-OpenSshFirewallRule -ListenPort $Port -Profiles $FirewallProfile -SshdPath (Join-Path $openSshBinDir 'sshd.exe')

  Set-Service -Name sshd -StartupType 'Automatic'
  Write-Host "Attempting to start sshd service..." -ForegroundColor Yellow
  try {
    Start-Service -Name sshd -ErrorAction Stop
    Write-Host "sshd service status: Running (Automatic)" -ForegroundColor Green
  } catch {
    Write-Warning "sshd service failed to start directly. Fetching diagnostic information..."
    $sshdExe = Join-Path $openSshBinDir "sshd.exe"
    if (Test-Path $sshdExe) {
      $diagOutput = (& cmd.exe /c "`"$sshdExe`" -t 2>&1")
      if ($diagOutput) {
        Write-Warning "sshd configuration check (sshd.exe -t) output: $diagOutput"
      }
    }
    Show-OpenSshStartupFailureAdvice -CurrentBinDir $openSshBinDir
    Write-Error "Failed to start sshd service! Follow the recommendation above to switch to Win32-OpenSSH."
  }
  return
}

# Handle uninstallation mode (-Uninstall)
if ($Uninstall.IsPresent) {
  Write-Host "=== Uninstalling OpenSSH Server ===" -ForegroundColor Cyan

  # Stop services
  if ($existingSshdService) {
    Write-Host "Stopping sshd service..." -ForegroundColor Yellow
    Stop-Service -Name sshd -Force -ErrorAction SilentlyContinue
  }
  $sshAgentService = Get-Service -Name ssh-agent -ErrorAction SilentlyContinue
  if ($sshAgentService) {
    Write-Host "Stopping ssh-agent service..." -ForegroundColor Yellow
    Stop-Service -Name ssh-agent -Force -ErrorAction SilentlyContinue
  }

  # Uninstall Windows native Feature on Demand (FOD)
  try {
    $capability = Get-WindowsCapability -Online -ErrorAction SilentlyContinue | Where-Object { $_.Name -like 'OpenSSH.Server*' }
    if ($capability -and $capability.State -eq 'Installed') {
      Write-Host "Removing Windows native OpenSSH.Server Feature on Demand (FOD)..." -ForegroundColor Yellow
      Remove-WindowsCapability -Online -Name $capability.Name | Out-Null
      Write-Host "OpenSSH.Server native feature removed successfully." -ForegroundColor Green
    } else {
      Write-Host "OpenSSH.Server native feature is not installed on this system." -ForegroundColor DarkGray
    }
  } catch {
    Write-Warning "Error removing OpenSSH.Server optional feature: $($_.Exception.Message)"
  }

  # Uninstall Win32-OpenSSH standalone distribution (if present)
  if (Test-Path "$win32InstallDir\uninstall-sshd.ps1") {
    Write-Host "Detected Win32-OpenSSH. Running uninstall-sshd.ps1 to unregister service..." -ForegroundColor Yellow
    & powershell.exe -NoProfile -ExecutionPolicy Bypass -File "$win32InstallDir\uninstall-sshd.ps1" | Out-Null
  }
  if (Get-Service -Name sshd -ErrorAction SilentlyContinue) {
    & sc.exe delete sshd | Out-Null
  }

  # Remove firewall rules
  $fwRules = @("OpenSSH-Server-In-TCP")
  if ($Port -ne 22) {
    $fwRules += "OpenSSH-Server-In-TCP-Custom$Port"
  }
  foreach ($rule in $fwRules) {
    if (Get-NetFirewallRule -Name $rule -ErrorAction SilentlyContinue) {
      Remove-NetFirewallRule -Name $rule -ErrorAction SilentlyContinue
      Write-Host "Removed firewall rule: $rule" -ForegroundColor Green
    }
  }

  # Handle configuration directory
  if ($PurgeData.IsPresent) {
    if (Test-Path "$env:ProgramData\ssh") {
      Write-Host "Purging directory $env:ProgramData\ssh..." -ForegroundColor Yellow
      Remove-Item -Path "$env:ProgramData\ssh" -Recurse -Force -ErrorAction SilentlyContinue
      Write-Host "Directory $env:ProgramData\ssh purged." -ForegroundColor Green
    }
    if (Test-Path "HKLM:\SOFTWARE\OpenSSH") {
      Write-Host "Purging registry key HKLM:\SOFTWARE\OpenSSH..." -ForegroundColor Yellow
      Remove-Item -Path "HKLM:\SOFTWARE\OpenSSH" -Recurse -Force -ErrorAction SilentlyContinue
      Write-Host "Registry key HKLM:\SOFTWARE\OpenSSH purged." -ForegroundColor Green
    }
  } else {
    Write-Host "Notice: Retained $env:ProgramData\ssh configuration and key files (use -PurgeData to remove)." -ForegroundColor DarkGray
  }

  Write-Host "OpenSSH Server uninstallation complete!" -ForegroundColor Green
  Write-Host "======================================" -ForegroundColor Cyan
  return
}

# Determine whether installation is needed:
# 1) Skip if -SkipInstall is specified
# 2) If a key is provided and sshd service / files already exist, auto-skip installation
$shouldInstall = $true
if ($SkipInstall.IsPresent) {
  $shouldInstall = $false
} elseif ($PublicKey.Trim() -or $KeyFilePath) {
  if ($existingSshdService -or $isWin32Installed) {
    $shouldInstall = $false
    Write-Host "[*] Detected existing sshd service. Automatically skipping installation to avoid re-triggering FOD." -ForegroundColor Cyan
  }
}

# Determine installation mode: Official standalone Win32-OpenSSH from GitHub is now default.
# Only use Windows native Feature on Demand if -UseFOD is explicitly specified.
$installWin32 = -not $UseFOD.IsPresent

Write-Host "=== Starting OpenSSH Server Installation and Configuration ===" -ForegroundColor Cyan

# 2. Install OpenSSH server (if not skipped)
if ($shouldInstall) {
  if ($installWin32) {
    $openSshBinDir = $win32InstallDir
    Write-Host "[*] Installation mode: Official standalone Win32-OpenSSH" -ForegroundColor Yellow

    # Stop existing FOD sshd service if running
    if ($existingSshdService) {
      Stop-Service -Name sshd -Force -ErrorAction SilentlyContinue
    }

    if (-not (Test-Path "$win32InstallDir\sshd.exe")) {
      Write-Host "Downloading latest official Win32-OpenSSH release from GitHub..." -ForegroundColor Yellow
      if (-not (Test-Path $win32InstallDir)) {
        New-Item -ItemType Directory -Path $win32InstallDir -Force | Out-Null
      }

      $zipUrl = "https://github.com/PowerShell/Win32-OpenSSH/releases/latest/download/OpenSSH-Win64.zip"
      $zipPath = "$env:TEMP\OpenSSH-Win64.zip"
      $unzipTemp = "$env:TEMP\OpenSSH_unzip_temp"

      try {
        [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
        # -UseBasicParsing: Windows PowerShell 5.1 otherwise needs the IE engine, absent on Server Core
        Invoke-WebRequest -Uri $zipUrl -OutFile $zipPath -UseBasicParsing
        Expand-Archive -Path $zipPath -DestinationPath $unzipTemp -Force
        Copy-Item -Path "$unzipTemp\OpenSSH-Win64\*" -Destination $win32InstallDir -Recurse -Force
        Write-Host "Win32-OpenSSH deployed to: $win32InstallDir" -ForegroundColor Green
      } finally {
        Remove-Item -Path $zipPath, $unzipTemp -Recurse -Force -ErrorAction SilentlyContinue
      }
    } else {
      Write-Host "Win32-OpenSSH is already present ($win32InstallDir), skipping download." -ForegroundColor DarkGray
    }

    # Register Win32-OpenSSH service
    $installScript = "$win32InstallDir\install-sshd.ps1"
    if (Test-Path $installScript) {
      & powershell.exe -NoProfile -ExecutionPolicy Bypass -File $installScript | Out-Null
    }

    # Add to Machine PATH environment variable if not already present
    $machinePath = [Environment]::GetEnvironmentVariable('Path', 'Machine')
    if ($machinePath -split ';' -notcontains $win32InstallDir) {
      [Environment]::SetEnvironmentVariable('Path', "$win32InstallDir;$machinePath", 'Machine')
      $env:Path = "$win32InstallDir;$env:Path"
      Write-Host "Added $win32InstallDir to Machine PATH environment variable." -ForegroundColor Green
    }

  } else {
    Write-Host "[*] Installation mode: Windows Feature on Demand (FOD)" -ForegroundColor DarkGray
    $capability = Get-WindowsCapability -Online | Where-Object { $_.Name -like 'OpenSSH.Server*' }
    if ($capability.State -ne 'Installed') {
      Write-Host "Installing OpenSSH.Server Feature on Demand..." -ForegroundColor Yellow
      Add-WindowsCapability -Online -Name $capability.Name | Out-Null
      Write-Host "OpenSSH.Server installation completed." -ForegroundColor Green
    } else {
      Write-Host "OpenSSH.Server is already installed, skipping installation." -ForegroundColor DarkGray
    }
  }
} else {
  Write-Host "[*] Skipping server installation (already installed or explicitly skipped)." -ForegroundColor DarkGray
}

# 3. Initialize host keys and ProgramData\ssh permissions
Repair-OpenSshPermissions -BinDir $openSshBinDir

# 4. Set service to Automatic and start
Set-Service -Name sshd -StartupType 'Automatic'
if ((Get-Service -Name sshd).Status -ne 'Running') {
  Write-Host "Starting sshd service..." -ForegroundColor Yellow
  try {
    Start-Service -Name sshd -ErrorAction Stop
  } catch {
    Write-Warning "sshd service failed to start directly. Fetching diagnostic information..."
    $sshdExe = Join-Path $openSshBinDir "sshd.exe"
    if (Test-Path $sshdExe) {
      $diagOutput = (& cmd.exe /c "`"$sshdExe`" -t 2>&1")
      if ($diagOutput) {
        Write-Warning "sshd configuration check (sshd.exe -t) output: $diagOutput"
      }
    }

    # Query event viewer for recent OpenSSH errors
    try {
      $recentLog = Get-WinEvent -FilterHashtable @{ LogName = 'Application'; ProviderName = 'OpenSSH'; StartTime = (Get-Date).AddMinutes(-2) } -MaxEvents 3 -ErrorAction SilentlyContinue
      if ($recentLog) {
        $recentLog | ForEach-Object { Write-Warning "System Event Log [OpenSSH]: $($_.Message)" }
      }
    } catch {}

    # Retry starting service
    try {
      Start-Service -Name sshd -ErrorAction Stop
    } catch {
      Show-OpenSshStartupFailureAdvice -CurrentBinDir $openSshBinDir
      Write-Error "Failed to start sshd service! Follow the recommendation above to switch to Win32-OpenSSH, or run `"$sshdExe`" -d in an elevated console for interactive diagnostics."
    }
  }
}
Write-Host "sshd service status: Running (Automatic)" -ForegroundColor Green

# 5. Configure Windows Defender Firewall
Set-OpenSshFirewallRule -ListenPort $Port -Profiles $FirewallProfile -SshdPath (Join-Path $openSshBinDir 'sshd.exe')

# 6. Parse public key content
$keyContent = $PublicKey.Trim()
if (-not $keyContent -and $KeyFilePath) {
  if (Test-Path $KeyFilePath) {
    $keyContent = (Get-Content -Path $KeyFilePath -Raw).Trim()
  } else {
    Write-Warning "Specified key file does not exist: $KeyFilePath"
  }
}

# 7. Configure public key authorization and ACL permissions
if ($ForUser) {
  # Resolve the real profile path from the registry: it is not always C:\Users\<name>
  # (e.g. <name>.<DOMAIN> for domain accounts, or a relocated profiles directory).
  $userProfileDir = $null
  try {
    $userSid = ([Security.Principal.NTAccount]$ForUser).Translate([Security.Principal.SecurityIdentifier]).Value
    $userProfileDir = (Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList\$userSid" -ErrorAction Stop).ProfileImagePath
  } catch {}
  if (-not $userProfileDir) {
    $userProfileDir = Join-Path (Split-Path -Parent $env:PUBLIC) ($ForUser -replace '^.*\\', '')
  }
  if (-not (Test-Path $userProfileDir)) {
    Write-Error "User profile directory not found: $userProfileDir (the user must sign in once to create it)"
  }
  $sshDir = "$userProfileDir\.ssh"
  if (-not (Test-Path $sshDir)) {
    New-Item -ItemType Directory -Path $sshDir -Force | Out-Null
  }
  $authKeysPath = "$sshDir\authorized_keys"

  if ($keyContent) {
    Add-AuthorizedKey -Path $authKeysPath -Key $keyContent
  } elseif (-not (Test-Path $authKeysPath)) {
    New-Item -ItemType File -Path $authKeysPath -Force | Out-Null
  }

  # ACL: remove inheritance, grant user and SYSTEM Full Control
  & icacls.exe $authKeysPath /inheritance:r /grant "${ForUser}:F" /grant "*S-1-5-18:F" | Out-Null
  Write-Host "Corrected ACL permissions: $authKeysPath (owner $ForUser and SYSTEM only)" -ForegroundColor Green

} else {
  # Administrator path
  $programDataSsh = "$env:ProgramData\ssh"
  if (-not (Test-Path $programDataSsh)) {
    New-Item -ItemType Directory -Path $programDataSsh -Force | Out-Null
  }
  $adminKeysPath = "$programDataSsh\administrators_authorized_keys"

  if ($keyContent) {
    Add-AuthorizedKey -Path $adminKeysPath -Key $keyContent
  } elseif (-not (Test-Path $adminKeysPath)) {
    New-Item -ItemType File -Path $adminKeysPath -Force | Out-Null
    Write-Host "Created empty authorized keys file (paste key content here): $adminKeysPath" -ForegroundColor Yellow
  }

  # ACL: remove inheritance, grant Administrators (*S-1-5-32-544) and SYSTEM (*S-1-5-18) Full Control
  & icacls.exe $adminKeysPath /inheritance:r /grant "*S-1-5-32-544:F" /grant "*S-1-5-18:F" | Out-Null
  Write-Host "Corrected ACL permissions: $adminKeysPath (Administrators and SYSTEM only)" -ForegroundColor Green
}

# 8. Adjust sshd_config options (if disabling password auth or using custom port)
$sshdConfigPath = "$env:ProgramData\ssh\sshd_config"
$needsRestart = $false

if (Test-Path $sshdConfigPath) {
  $configModified = $false
  $configLines = Get-Content -Path $sshdConfigPath

  if ($DisablePasswordAuth) {
    # sshd uses the first value it reads, a Match block can override it, and without any the default is yes. So put one
    # line first and drop the others, wherever they are. https://man.openbsd.org/sshd_config
    $hardened = @('PasswordAuthentication no') + @(@($configLines) -notmatch '^\s*"?PasswordAuthentication\b')
    if (($hardened -join "`n") -ne (@($configLines) -join "`n")) {
      $configLines = $hardened
      $configModified = $true
      Write-Host "Disabled password authentication in sshd_config (PasswordAuthentication no)." -ForegroundColor Yellow
    }
  }

  if ($Port -ne 22) {
    if (-not ($configLines -match "^\s*Port\s+$Port\b")) {
      $configLines = $configLines -replace '^\s*#?\s*Port\s+.*', "Port $Port"
      $configModified = $true
      Write-Host "Set custom port in sshd_config: $Port." -ForegroundColor Yellow
    }
  }

  if ($configModified) {
    Set-Content -Path $sshdConfigPath -Value $configLines -Encoding ascii
    $needsRestart = $true
  }
}

# 9. Configure DefaultShell (auto-detect pwsh or display advice)
Configure-OpenSshDefaultShell -ExplicitShell $DefaultShell -Skip:$SkipDefaultShell

# 10. Restart sshd service to apply all changes
Write-Host "Restarting sshd service to apply configuration changes..." -ForegroundColor Yellow
Restart-Service -Name sshd

# 11. Verify sshd listens on the configured port
Start-Sleep -Seconds 2
if (Get-NetTCPConnection -LocalPort $Port -State Listen -ErrorAction SilentlyContinue) {
  Write-Host "sshd is listening on TCP $Port. From another host, verify with: ssh -p $Port <user>@$env:COMPUTERNAME" -ForegroundColor Green
} else {
  Write-Warning "sshd is not listening on TCP $Port. Check the Port setting in $sshdConfigPath and the OpenSSH event log."
}
Write-Host "OpenSSH Server configuration complete!" -ForegroundColor Green
Write-Host "======================================" -ForegroundColor Cyan

"""##
}
