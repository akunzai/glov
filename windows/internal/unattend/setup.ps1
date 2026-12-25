# First-logon setup, written by glov vm create: power settings, the Guest Service, PowerShell 7.
# Windows PowerShell reads a script without a byte order mark in the ANSI code page: keep it ASCII.
$ErrorActionPreference = 'Stop'
Start-Transcript -Path 'C:\glov-setup.log' -Append
Remove-Item -Force -ErrorAction SilentlyContinue 'C:\glov-setup.failed'

$step = 'setup'
try {
    $step = 'cleaning unattend files'
    # Windows Setup keeps copies of the answer file, plain-text admin password included; AutoLogon no longer needs them.
    Remove-Item -Force -ErrorAction SilentlyContinue "$env:windir\Panther\unattend*.xml", "$env:windir\Panther\Unattend\unattend*.xml", "$env:windir\System32\Sysprep\unattend.xml"

    $step = 'power and clock settings'
    powercfg /hibernate off
    powercfg /change standby-timeout-ac 0
    powercfg /change monitor-timeout-ac 0
    # The VM's hardware clock is UTC.
    reg add HKLM\SYSTEM\CurrentControlSet\Control\TimeZoneInformation /v RealTimeIsUniversal /t REG_QWORD /d 1 /f

    $step = 'Guest Service'
    # Before anything that may fail, so that the VM is reachable.
    # It runs as LocalSystem, so its binary must live where only administrators can write.
    $guestServiceDir = "$env:ProgramFiles\glov"
    New-Item -ItemType Directory -Force $guestServiceDir | Out-Null
    Copy-Item "$PSScriptRoot\glov-guest.exe" $guestServiceDir -Force
    $global:LASTEXITCODE = 0
    & "$guestServiceDir\glov-guest.exe" install
    if ($LASTEXITCODE -and $LASTEXITCODE -ne 0) { throw "glov-guest.exe install exited $LASTEXITCODE" }

    $step = 'password'
    # Windows expires a local password after 42 days, and AutoLogon then fails at every boot. The password is random and never typed.
    Set-LocalUser -Name glov -PasswordNeverExpires $true

    $step = 'PowerShell 7'
    # Optional: a failure is logged only.
    # https://learn.microsoft.com/en-us/powershell/scripting/install/install-powershell-on-windows
    try {
        $msi = Start-Process msiexec.exe -Wait -PassThru -ArgumentList @('/i', "`"$PSScriptRoot\powershell.msi`"", '/qn', '/norestart',
            '/l*', 'C:\glov-setup-powershell.log', 'ADD_PATH=1', 'REGISTER_MANIFEST=1', 'USE_MU=1', 'ENABLE_MU=1')
        # 3010: installed, a restart is pending.
        if ($msi.ExitCode -notin 0, 3010) { throw "msiexec exited $($msi.ExitCode), see C:\glov-setup-powershell.log" }
    } catch { Write-Warning "PowerShell 7: $_" }

    try { Stop-Transcript } catch {}
    Set-Content -Path 'C:\glov-setup.done' -Value (Get-Date -Format o)
} catch {
    $message = if ($_.Exception -and $_.Exception.Message) { $_.Exception.Message } else { "$_" }
    $err = "${step}: ${message}"
    Write-Output "glov setup failed at $err"
    try { Stop-Transcript } catch {}
    [System.IO.File]::WriteAllText('C:\glov-setup.failed', $err, [System.Text.UTF8Encoding]::new($false))
    throw
}
