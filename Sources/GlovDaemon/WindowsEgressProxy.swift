import GlovCore

/// The proxy settings of an isolated Windows guest. They only show programs the way: QEMU stops whatever ignores them.
enum WindowsEgressProxy {
    static let environment: [String: String] = {
        let url = "http://\(VMConfig.guestProxy)", local = "localhost,127.0.0.1,::1"
        return ["HTTP_PROXY": url, "HTTPS_PROXY": url, "NO_PROXY": local]
    }()

    /// Sets (`on`) or removes the three settings Windows programs read; prints `changed` when one was different:
    /// - WinHTTP's, machine-wide: Windows Update and other services.
    ///   https://learn.microsoft.com/windows/deployment/update/windows-update-troubleshooting
    /// - WinINET's, the "Windows proxy" of browsers, .NET Framework and .NET. The `ProxySettingsPerUser` policy makes every
    ///   user share the machine's, so SYSTEM and later users have it too.
    /// - The variables, machine-wide: Git, curl, NuGet, Node and others. Windows finds them in any case.
    static func script(on: Bool) -> String {
        let policy = #"HKLM:\SOFTWARE\Policies\Microsoft\Windows\CurrentVersion\Internet Settings"#
        let settings = #"@('HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Internet Settings','HKLM:\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Internet Settings')"#
        var s = "$ErrorActionPreference = 'Stop'; $changed = $false; "
            + "$proxy = '\(VMConfig.guestProxy)'; $policy = '\(policy)'; $settings = \(settings); "
        s += """
            function Set-Value($path, $name, $value, $type) { \
            $now = (Get-ItemProperty -Path $path -Name $name -ErrorAction SilentlyContinue).$name; \
            if ($now -ne $value) { \
            if (-not (Test-Path $path)) { New-Item -Path $path -Force | Out-Null }; \
            if ($null -eq $value) { Remove-ItemProperty -Path $path -Name $name } \
            else { New-ItemProperty -Path $path -Name $name -Value $value -PropertyType $type -Force | Out-Null }; \
            $script:changed = $true } }; \

            """
        s += on
            ? "Set-Value $policy 'ProxySettingsPerUser' 0 'DWord'; "
                + "foreach ($p in $settings) { Set-Value $p 'ProxyEnable' 1 'DWord'; Set-Value $p 'ProxyServer' $proxy 'String'; Set-Value $p 'ProxyOverride' '<local>' 'String' }; "
            : "Set-Value $policy 'ProxySettingsPerUser' $null 'DWord'; "
                + "foreach ($p in $settings) { Set-Value $p 'ProxyEnable' 0 'DWord'; Set-Value $p 'ProxyServer' $null 'String'; Set-Value $p 'ProxyOverride' $null 'String' }; "
        for (name, value) in environment.sorted(by: { $0.key < $1.key }) {
            let wanted = on ? "'\(value)'" : "$null"
            s += "if ([Environment]::GetEnvironmentVariable('\(name)','Machine') -ne \(wanted)) { [Environment]::SetEnvironmentVariable('\(name)',\(wanted),'Machine'); $changed = $true }; "
        }
        s += on ? "$n = netsh winhttp set proxy proxy-server=$proxy 'bypass-list=<local>'; " : "$n = netsh winhttp reset proxy; "
        return s + "if ($LASTEXITCODE -ne 0) { throw \"netsh: $n\" }; if ($changed) { 'changed' }; exit 0"
    }
}
