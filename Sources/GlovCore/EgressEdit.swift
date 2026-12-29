/// Every edit of a VM's egress settings after its creation, and why one is refused. A list left empty is stored as nil.
extension VMConfig.Egress {
    public enum Edit: Equatable, Sendable {
        /// `glov egress allow` or `remove` of `hosts`, from an MCP client (`mcp`) or the CLI.
        case allowlist(_ hosts: [String], allow: Bool, mcp: Bool, private: Bool)
        /// `glov egress mcp on` or `off`.
        case mcpEdits(Bool)
        /// `glov vm configure --egress open` (`open`) or `restricted`.
        case mode(open: Bool, allowPlainSecrets: Bool)
        case grant(names: [String], allowPlainSecrets: Bool)
        case revoke(names: [String])
        /// The secret `name` is gone from the Mac: a VM without a grant for it stays as it is.
        case forget(name: String)
        /// `glov vm trust add` (one of the same name is replaced) and `remove`.
        case trust(Trust)
        case untrust(name: String)
        /// `glov secret repos --add` and `--remove`, as `RepoPattern` texts.
        case repos(add: [String], remove: [String])
        /// A subscription sign-in of `harness`, with the hosts and secrets it uses, and the sign-out, with those to take back.
        case signIn(harness: String, hosts: [String], secrets: [String])
        case signOut(harness: String, hosts: [String], secrets: [String])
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
    /// The Windows edition's `egress.Settings.Applying` holds these two rules as well; `testdata/egress/edits.json` keeps
    /// them in step. An invalid or unlisted allowlist host throws an `EgressError`.
    public func applying(_ edit: Edit, vm: String, tmpfs: Set<String>) throws -> VMConfig.Egress {
        var e = self
        switch edit {
        case .allowlist(let hosts, let allow, let mcp, let `private`):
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
            e = try allow ? allowing(hosts, privateNetworks: `private`) : removing(hosts)
        case .mcpEdits(let on):
            e.mcpEdits = on ? true : nil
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
            e.plainSecrets = Self.stored(plain)
        case .grant(let names, let allowPlainSecrets):
            let plain = names.filter(tmpfs.contains)
            if open == true, !plain.isEmpty {
                guard allowPlainSecrets else {
                    throw Self.plainSecretsRefusal(vm, plain, retry: "glov secret grant \(vm) \(names.joined(separator: " ")) --allow-plain-secrets")
                }
                e.plainSecrets = Self.adding(plain, to: plainSecrets)
            }
            e.secrets = Self.adding(names, to: secrets)
        case .revoke(let names):
            let missing = names.filter { secrets?.contains($0) != true }
            guard missing.isEmpty else {
                throw Refusal(code: .failed, retry: nil, message: "VM \(vm) was not granted \(missing.joined(separator: ", "))")
            }
            e.secrets = Self.removing(names, from: secrets)
        case .forget(let name):
            e.secrets = Self.removing([name], from: secrets)
        case .trust(let certificate):
            var list = trust ?? []
            if let i = list.firstIndex(where: { $0.name == certificate.name }) { list[i] = certificate } else { list.append(certificate) }
            e.trust = list
        case .untrust(let name):
            guard let list = trust, list.contains(where: { $0.name == name }) else {
                throw Refusal(code: .failed, retry: nil, message: "VM \(vm) has no trusted certificate named \(name): see glov vm trust list \(vm)")
            }
            e.trust = Self.stored(list.filter { $0.name != name })
        case .repos(let add, let remove):
            let missing = remove.filter { repos?.contains($0) != true }
            guard missing.isEmpty else {
                throw Refusal(code: .failed, retry: nil, message: "VM \(vm) has no repository \(missing.joined(separator: ", "))")
            }
            e.repos = Self.adding(add, to: Self.removing(remove, from: repos))
        case .signIn(let harness, let hosts, let names):
            e.subscriptions = Self.adding([harness], to: subscriptions)
            e.allow = Self.adding(hosts, to: allow) ?? []
            e.secrets = Self.adding(names, to: secrets)
        case .signOut(let harness, let hosts, let names):
            e.subscriptions = Self.removing([harness], from: subscriptions)
            e.allow.removeAll(where: hosts.contains)
            e.secrets = Self.removing(names, from: secrets)
        }
        return e
    }

    private static func stored<T>(_ list: [T]) -> [T]? { list.isEmpty ? nil : list }

    private static func adding(_ new: [String], to list: [String]?) -> [String]? {
        var all = list ?? []
        for n in new where !all.contains(n) { all.append(n) }
        return stored(all)
    }

    private static func removing(_ old: [String], from list: [String]?) -> [String]? { stored((list ?? []).filter { !old.contains($0) }) }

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
