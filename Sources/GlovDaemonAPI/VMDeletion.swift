import Foundation
import GlovCore

/// `glov vm delete`: removes a VM's directory (disk, UEFI variables, TPM state, secrets, snapshots). CLI only.
public enum VMDeletion {
    public enum Outcome: Equatable {
        case deleted
        case declined
    }

    /// Deletes `<home>/<name>`, stopping a running VM immediately when `force` is true and `confirm` (given the
    /// question) agrees. `name` must be the exact name: a prefix is not enough for something that cannot be undone.
    public static func delete(
        _ name: String, in home: GlovHome, force: Bool = false,
        isRunning: (String) async throws -> Bool,
        stop: ((String) async throws -> Void)? = nil,
        confirm: (String) -> Bool
    ) async throws -> Outcome {
        guard home.vmNames().contains(name) else { throw HomeError.noSuchVM(name, known: home.vmNames()) }
        let config = try? home.loadConfig(name)  // one that cannot be read is still deleted
        if let config { try GlovHome.requireStorageThere(config) }
        let running = try await isRunning(name)
        if running, !force { throw ProvisionError("VM \(name) is running: stop it first (glov vm stop \(name)) or pass --force") }
        let dir = home.directory(of: name)
        let action = running ? "Stop and delete" : "Delete"
        guard confirm("\(action) VM \(name) and everything in \(dir)\(config?.storage.map { " and \($0)" } ?? "") (disk, secrets, snapshots)? This cannot be undone. [y/N] ") else { return .declined }
        // Started while the question waited, by an MCP client or in another terminal.
        if !running, try await isRunning(name) { throw ProvisionError("VM \(name) was started meanwhile, so it was not deleted: stop it first (glov vm stop \(name))") }
        if running {
            try await (stop ?? { try await Self.forceStop($0, in: home) })(name)
        }
        // vm.json goes last, so a deletion that fails here can be repeated.
        if let config { try GlovHome.removeStorage(config) }
        try FileManager.default.removeItem(atPath: dir)
        // Grants to use it (glov peer) end with it. One left here allows nothing either: a later VM of this name has another uuid.
        for other in home.vmNames() where (try? home.loadConfig(other))?.peers?.contains(where: { $0.vm == name }) == true {
            try home.update(other) { config in
                config.peers?.removeAll { $0.vm == name }
                if config.peers?.isEmpty == true { config.peers = nil }
            }
        }
        return .deleted
    }

    /// What became of a deleted VM's subscription tokens.
    public struct Tokens: Equatable {
        public var removed: [String] = []
        /// Still stored: another VM uses them (or may, as its vm.json cannot be read), or removing them failed.
        public var left: [String] = []
    }

    /// Removes the tokens `glov secret login` stored for the deleted VM `gone`: with it gone, `glov secret logout` cannot.
    /// A failure does not undo the deletion, so it only ends in `left`.
    public static func removeTokens(
        of gone: VMConfig, in home: GlovHome, defined: () async -> Set<String>?, remove: (String) async throws -> Void
    ) async -> Tokens {
        let own = HarnessProfile.all.flatMap { p in (p.subscription?.secrets ?? []).map { p.secretName(vm: gone.name, $0.name) } }
        // Nil when a VM's settings cannot be read: it may use any of them.
        let used = try? Set(home.vmNames().filter { $0 != gone.name }.flatMap { try home.loadConfig($0).egress?.secrets ?? [] })
        // Without the list, those the VM was signed in with.
        let stored = await defined() ?? Set(gone.egress?.secrets ?? [])
        var tokens = Tokens()
        for name in own where stored.contains(name) {
            guard let used, !used.contains(name) else { tokens.left.append(name); continue }
            do { try await remove(name); tokens.removed.append(name) } catch { tokens.left.append(name) }
        }
        return tokens
    }

    /// Force-stops `name` through the daemon, or kills a stray QEMU process directly when the daemon is not running.
    public static func forceStop(_ name: String, in home: GlovHome) async throws {
        do {
            _ = try await DaemonClient(socketPath: home.socketPath).call(Method.vmStop, Params.Stop(vm: name, force: true), as: Results.VMInfo.self)
            return
        } catch let error as RPCError where error.message.contains("not running") {
            return
        } catch is DaemonClientError {
            let pidFile = home.directory(of: name) + "/qemu.pid"
            guard let pid = VirtualMachine.liveQEMUPid(pidFile: pidFile) else { return }
            guard kill(pid, SIGKILL) == 0 || errno == ESRCH else {
                throw ProvisionError("cannot stop VM \(name) (pid \(pid)): \(String(cString: strerror(errno)))")
            }
            for _ in 0..<100 {
                if VirtualMachine.liveQEMUPid(pidFile: pidFile) == nil { return }
                try await Task.sleep(for: .milliseconds(50))
            }
            throw ProvisionError("VM \(name) (pid \(pid)) did not exit after SIGKILL")
        }
    }

    /// Asks the daemon; without one, a QEMU VM may still run on its own, so its `qemu.pid` is checked.
    public static func isRunning(_ name: String, in home: GlovHome) async throws -> Bool {
        do {
            let info = try await DaemonClient(socketPath: home.socketPath).call(Method.vmStatus, Params.VM(vm: name), as: Results.VMInfo.self)
            return runs(info)
        } catch is DaemonClientError {
            return VirtualMachine.liveQEMUPid(pidFile: home.directory(of: name) + "/qemu.pid") != nil
        }
    }

    /// A QEMU VM runs while it has a pid, whatever its install state says; a VZ VM has none and reports "running". A VM
    /// that is "installing" without one is restarting at the end of its Windows install, its QEMU process up or about to be.
    static func runs(_ info: Results.VMInfo) -> Bool {
        ["running", "installing"].contains(info.state) || info.pid != nil
    }

    /// "y" or "yes", any case.
    public static func isYes(_ answer: String?) -> Bool {
        ["y", "yes"].contains(answer?.trimmingCharacters(in: .whitespaces).lowercased() ?? "")
    }
}
