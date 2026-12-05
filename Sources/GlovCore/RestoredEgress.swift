extension VMConfig.Egress {
    /// The restored egress of VM `vm`: the settings `saved` with a snapshot, as reverting to it gives them back.
    ///
    /// A revert never lets a guest run under what a later task was allowed, and never undoes what the owner took away
    /// since: a secret revoked since stays revoked, a VM restricted since stays restricted (and a tmpfs secret it may no
    /// longer hold while open stays withheld), and a certificate or repository removed since stays out. The
    /// subscriptions are `current`'s, with their tokens' grants and runtime hosts: signing in and out is the owner's on
    /// the host, so a snapshot taken before a `glov secret login` keeps it, and one taken before a logout does not undo
    /// it. A revert through `glov mcp` (`mcp`) gives back no host, private host or MCP edits the VM lacks now.
    ///
    /// The Windows edition's `restoredEgress` and `narrowForMCP` hold the same rule; `testdata/restored-egress.json`
    /// keeps the two in step.
    public static func restored(
        vm: String, saved: VMConfig.Egress, current: VMConfig.Egress?, profiles: [HarnessProfile], mcp: Bool
    ) -> VMConfig.Egress {
        var e = saved
        let granted = current?.secrets ?? []
        e.secrets = nonEmpty(saved.secrets?.filter(granted.contains))
        e.open = saved.open == true && current?.open == true ? true : nil
        e.plainSecrets = e.open == true ? nonEmpty(saved.plainSecrets?.filter((current?.plainSecrets ?? []).contains)) : nil
        e.trust = nonEmpty(saved.trust?.filter((current?.trust ?? []).contains))
        e.repos = nonEmpty(saved.repos?.filter((current?.repos ?? []).contains))
        e.subscriptions = current?.subscriptions
        for name in e.subscriptions ?? [] {
            guard let profile = profiles.first(where: { $0.name == name }), let sub = profile.subscription else { continue }
            for n in sub.secrets.map({ profile.secretName(vm: vm, $0.name) }) where granted.contains(n) && e.secrets?.contains(n) != true {
                e.secrets = (e.secrets ?? []) + [n]
            }
            for host in sub.runtime where !e.allow.contains(host) { e.allow.append(host) }
        }
        if mcp {
            e.allow = e.allow.filter((current?.allow ?? []).contains)
            e.privateAllow = nonEmpty(e.privateAllow?.filter((current?.privateAllow ?? []).contains))
            e.mcpEdits = e.mcpEdits == true && current?.mcpEdits == true ? true : nil
        }
        return e
    }

    private static func nonEmpty<T>(_ list: [T]?) -> [T]? { list?.isEmpty == false ? list : nil }
}
