import GlovCore

/// The proxy settings of an isolated Windows guest. They only show programs the way: QEMU stops whatever ignores them.
enum WindowsEgressProxy {
    static let environment: [String: String] = {
        let url = "http://\(VMConfig.guestProxy)", local = "localhost,127.0.0.1,::1"
        return ["HTTP_PROXY": url, "HTTPS_PROXY": url, "NO_PROXY": local]
    }()

    /// WinINET's own record of a fixed proxy, as decimal bytes: version, counter and flags (direct, proxy), then the proxy,
    /// the bypass list and the script's address, each after its length, and 32 reserved bytes. Not documented; this is
    /// what Windows 11 writes for a proxy set by hand.
    private static let connectionSettings: String = {
        func number(_ n: Int) -> [UInt8] { withUnsafeBytes(of: UInt32(n).littleEndian) { Array($0) } }
        func text(_ s: String) -> [UInt8] { number(s.utf8.count) + Array(s.utf8) }
        let bytes = number(0x46) + number(1) + number(3) + text(VMConfig.guestProxy) + text("<local>") + text("") + [UInt8](repeating: 0, count: 32)
        return bytes.map(String.init).joined(separator: ",")
    }()

    /// Sets (`on`) or removes the three settings Windows programs read; prints `changed` when one was different:
    /// - WinHTTP's, machine-wide: Windows Update and other services.
    ///   https://learn.microsoft.com/windows/deployment/update/windows-update-troubleshooting
    /// - WinINET's, the "Windows proxy" of browsers, .NET Framework and .NET. The `ProxySettingsPerUser` policy makes every
    ///   user share the machine's, so SYSTEM and later users have it too.
    ///   Windows reads `DefaultConnectionSettings`; the named values are what other programs look at.
    /// - The variables, machine-wide: Git, curl, NuGet, Node and others. Windows finds them in any case.
    ///
    /// Also makes Windows take its network for a private one. A restricted network has no gateway, so Windows cannot identify
    /// it and treats it as public, where its firewall drops the forwarded SSH port and others. The policy is "Unidentified
    /// Networks: private" of the Network List Manager, whose key is the same on every Windows.
    static func script(on: Bool) -> String {
        let unidentified = #"HKLM:\SOFTWARE\Policies\Microsoft\Windows NT\CurrentVersion\NetworkList\Signatures\010103000F0000F0010000000F0000F0C967A3643C3AD745950DA7859209176EF5B87C875FA20DF21951640E807D7C24"#
        let policy = #"HKLM:\SOFTWARE\Policies\Microsoft\Windows\CurrentVersion\Internet Settings"#
        let settings = #"@('HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Internet Settings','HKLM:\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Internet Settings')"#
        var s = "$ErrorActionPreference = 'Stop'; $changed = $false; "
            + "$proxy = '\(VMConfig.guestProxy)'; $policy = '\(policy)'; $settings = \(settings); "
        s += """
            function Set-Value($path, $name, $value, $type) { \
            $now = (Get-ItemProperty -Path $path -Name $name -ErrorAction SilentlyContinue).$name; \
            if ("$now" -ne "$value") { \
            if (-not (Test-Path $path)) { New-Item -Path $path -Force | Out-Null }; \
            if ($null -eq $value) { Remove-ItemProperty -Path $path -Name $name } \
            else { New-ItemProperty -Path $path -Name $name -Value $value -PropertyType $type -Force | Out-Null }; \
            $script:changed = $true } }; \

            """
        s += on
            ? "Set-Value $policy 'ProxySettingsPerUser' 0 'DWord'; "
                + "foreach ($p in $settings) { Set-Value $p 'ProxyEnable' 1 'DWord'; Set-Value $p 'ProxyServer' $proxy 'String'; Set-Value $p 'ProxyOverride' '<local>' 'String'; Set-Value \"$p\\Connections\" 'DefaultConnectionSettings' ([byte[]](\(connectionSettings))) 'Binary' }; "
            : "Set-Value $policy 'ProxySettingsPerUser' $null 'DWord'; "
                + "foreach ($p in $settings) { Set-Value $p 'ProxyEnable' 0 'DWord'; Set-Value $p 'ProxyServer' $null 'String'; Set-Value $p 'ProxyOverride' $null 'String'; Set-Value \"$p\\Connections\" 'DefaultConnectionSettings' $null 'Binary' }; "
        s += "Set-Value '\(unidentified)' 'Category' \(on ? "1" : "$null") 'DWord'; "
        // The policy applies to the next connection; this one is switched now.
        if on { s += "Get-NetConnectionProfile -ErrorAction SilentlyContinue | Where-Object NetworkCategory -eq 'Public' | Set-NetConnectionProfile -NetworkCategory Private -ErrorAction SilentlyContinue; " }
        for (name, value) in environment.sorted(by: { $0.key < $1.key }) {
            let wanted = on ? "'\(value)'" : "$null"
            s += "if ([Environment]::GetEnvironmentVariable('\(name)','Machine') -ne \(wanted)) { [Environment]::SetEnvironmentVariable('\(name)',\(wanted),'Machine'); $changed = $true }; "
        }
        s += on ? "$n = netsh winhttp set proxy proxy-server=$proxy 'bypass-list=<local>'; " : "$n = netsh winhttp reset proxy; "
        return s + "if ($LASTEXITCODE -ne 0) { throw \"netsh: $n\" }; if ($changed) { 'changed' }; exit 0"
    }
}
