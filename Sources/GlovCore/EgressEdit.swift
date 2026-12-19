/// An edit of a VM's egress that carries a security rule, and why one is refused.
extension VMConfig.Egress {
    public enum Edit: Equatable, Sendable {
        /// `glov egress allow` or `remove`, from an MCP client (`mcp`) or the CLI. Only the gate is applied here; the
        /// allowlist itself changes through `allowing` and `removing`.
        case allowlist(allow: Bool, mcp: Bool, private: Bool)
        /// `glov vm configure --egress open` (`open`) or `restricted`.
        case mode(open: Bool, allowPlainSecrets: Bool)
        case grant(names: [String], allowPlainSecrets: Bool)
        case revoke(names: [String])
    }

    /// What refuses an `Edit`: `message` is what the caller is told, `retry` the command that goes through once the
    /// owner agrees (nil when nothing but a different edit does).
    public struct Refusal: Error, Equatable, Sendable {
        public enum Code: String, Sendable { case failed, plainSecrets }
        public var code: Code
        public var retry: String?
        public var message: String
    }

    /// These settings of VM `vm` with `edit` applied, or the refusal. `tmpfs` are the secrets the VM's harnesses take
    /// as real values in tmpfs (`HarnessProfile.Secret.delivery`).
    ///
    /// - An MCP client may change the allowlist only where `mcpEdits` is on, and never allows a private-network host.
    /// - Opening the VM, or granting a secret to an open one, that would hold a `tmpfs` secret as a real value needs
    ///   `allowPlainSecrets`; those secrets become `plainSecrets`. Restricting clears `plainSecrets`; a revoke leaves it.
    ///
    /// The Windows edition's `egress.Settings.Applying` holds the same rules; `testdata/egress/edits.json` keeps the
    /// two in step.
    public func applying(_ edit: Edit, vm: String, tmpfs: Set<String>) throws -> VMConfig.Egress {
        var e = self
        switch edit {
        case .allowlist(let allow, let mcp, let `private`):
            if mcp, mcpEdits != true {
                throw Refusal(
                    code: .failed, retry: nil,
                    message: "VM \(vm) does not let MCP clients change its egress allowlist: ask the user to run glov egress \(allow ? "allow" : "remove") \(vm) ..., or to opt in with glov egress mcp \(vm) on")
            }
            if `private`, mcp {
                throw Refusal(
                    code: .failed, retry: nil,
                    message: "MCP clients cannot allow private-network hosts: ask the user to run glov egress allow \(vm) <host> --private")
            }
        case .mode(let open, let allowPlainSecrets):
            guard open else {
                e.open = nil
                e.plainSecrets = nil
                break
            }
            let plain = (secrets ?? []).filter(tmpfs.contains)
            if !plain.isEmpty, !allowPlainSecrets {
                throw Self.plainSecretsRefusal(vm, plain, retry: "glov vm configure \(vm) --egress open --allow-plain-secrets")
            }
            e.open = true
            e.plainSecrets = plain.isEmpty ? nil : plain
        case .grant(let names, let allowPlainSecrets):
            var granted = secrets ?? []
            let plain = names.filter(tmpfs.contains)
            if open == true, !plain.isEmpty {
                guard allowPlainSecrets else {
                    throw Self.plainSecretsRefusal(vm, plain, retry: "glov secret grant \(vm) \(names.joined(separator: " ")) --allow-plain-secrets")
                }
                var allowed = plainSecrets ?? []
                for n in plain where !allowed.contains(n) { allowed.append(n) }
                e.plainSecrets = allowed
            }
            for n in names where !granted.contains(n) { granted.append(n) }
            e.secrets = granted.isEmpty ? nil : granted
        case .revoke(let names):
            var granted = secrets ?? []
            let missing = names.filter { !granted.contains($0) }
            guard missing.isEmpty else {
                throw Refusal(code: .failed, retry: nil, message: "VM \(vm) was not granted \(missing.joined(separator: ", "))")
            }
            granted.removeAll { names.contains($0) }
            e.secrets = granted.isEmpty ? nil : granted
        }
        return e
    }

    /// The granted secrets of `tmpfs` that the guest may hold as real values, in grant order, and those withheld: while
    /// open, only the ones in `plainSecrets` reach it, since any host could otherwise receive the rest.
    public func tmpfsSecrets(_ tmpfs: Set<String>) -> (deliver: [String], withheld: [String]) {
        let allowed = open == true ? Set(plainSecrets ?? []) : nil
        var deliver: [String] = [], withheld: [String] = []
        for secret in secrets ?? [] where tmpfs.contains(secret) {
            if let allowed, !allowed.contains(secret) { withheld.append(secret) } else { deliver.append(secret) }
        }
        return (deliver, withheld)
    }

    private static func plainSecretsRefusal(_ vm: String, _ plain: [String], retry: String) -> Refusal {
        Refusal(
            code: .plainSecrets, retry: retry,
            message: "VM \(vm) would hold \(plain.joined(separator: ", ")) as real values in tmpfs while open, and then any host could receive them; if that is acceptable, run \(retry)")
    }
}
