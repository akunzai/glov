import Foundation

/// Snapshots of a VZ guest, one directory each under `config.snapshotsDirectory`: APFS clones of the raw disk and the
/// EFI variable store, `snapshot.json` (a `SnapshotInfo`), and for a live snapshot the saved machine state
/// (`VZVirtualMachine.saveMachineStateTo`) and the settings of its machine (`VZSnapshotMachine`). A directory is complete
/// once `snapshot.json` is in it; one being written is named `.partial-<name>`, which no valid snapshot name can be. A VM
/// with `storage` keeps the disk clone and the machine state in `<storage>/snapshots/<name>` instead, as a clone must be
/// on its source's volume; the rest stays with vm.json, so whoever can write to that drive cannot change the egress
/// policy a revert restores.
public enum VZSnapshots {
    static let diskFile = "disk.img"
    static let varsFile = "efi-vars.fd"
    static let stateFile = "machine.vzvmsave"
    static let infoFile = "snapshot.json"
    static let machineFile = "machine.json"
    /// An isolated VM's egress policy when the snapshot was taken, which reverting restores.
    public static let egressFile = "egress.json"
    /// The harnesses the VM had, whose setup in the guest the disk holds.
    static let harnessesFile = "harnesses.json"

    public static func directory(_ config: VMConfig, _ name: String) -> String { config.snapshotsDirectory + "/" + name }

    /// The saved machine state of a live snapshot.
    public static func statePath(_ config: VMConfig, _ name: String) -> String { bulkDirectory(config, name) + "/" + stateFile }

    /// Where snapshot `name` has its disk clone and machine state: `directory` unless the VM has `storage`.
    static func bulkDirectory(_ config: VMConfig, _ name: String) -> String {
        config.storage.map { $0 + "/snapshots/" + name } ?? directory(config, name)
    }

    private static func partial(_ name: String) -> String { ".partial-" + name }

    /// Where a live snapshot saves its machine state between `begin` and `commit`.
    static func stagedStatePath(_ config: VMConfig, _ name: String) -> String { bulkDirectory(config, partial(name)) + "/" + stateFile }

    /// Removes what `begin` made.
    static func discard(_ config: VMConfig, name: String) {
        for dir in Set([directory(config, partial(name)), bulkDirectory(config, partial(name))]) { try? FileManager.default.removeItem(atPath: dir) }
    }

    /// The complete snapshots, oldest first.
    public static func list(_ config: VMConfig) throws -> [SnapshotInfo] {
        guard config.disk != nil else { throw SnapshotError.noDisk }
        let fm = FileManager.default
        let names = (try? fm.contentsOfDirectory(atPath: config.snapshotsDirectory)) ?? []
        return names.compactMap { name -> SnapshotInfo? in
            guard (try? Snapshots.validate(name: name)) != nil,
                let data = fm.contents(atPath: directory(config, name) + "/" + infoFile),
                var info = try? JSONDecoder().decode(SnapshotInfo.self, from: data)
            else { return nil }
            info.name = name
            return info
        }.sorted { ($0.created, $0.name) < ($1.created, $1.name) }
    }

    /// The snapshot `name`, or `SnapshotError.notFound`.
    public static func find(_ config: VMConfig, _ name: String) throws -> SnapshotInfo {
        try Snapshots.validate(name: name)
        let known = try list(config)
        guard let found = known.first(where: { $0.name == name }) else { throw SnapshotError.notFound(name, known: known.map(\.name)) }
        return found
    }

    /// Fails when the clones a revert to `info` needs are not there, before anything is given up for it.
    public static func requireClones(_ config: VMConfig, _ info: SnapshotInfo) throws {
        let dir = bulkDirectory(config, info.name)
        for file in [diskFile] + (info.live ? [stateFile] : []) where !FileManager.default.fileExists(atPath: dir + "/" + file) {
            throw SnapshotError.failed("snapshot \(info.name) is incomplete: \(dir)/\(file) is missing")
        }
    }

    /// Refuses a revert to live snapshot `name` when VZ could not restore it into the machine it would use: the one that
    /// runs, restarted with the settings `running` it started with, else one started with `config`. A snapshot taken
    /// before glov recorded its machine is not checked.
    public static func requireMachine(_ config: VMConfig, running: VMConfig?, name: String) throws {
        let path = directory(config, name) + "/" + machineFile
        guard let data = FileManager.default.contents(atPath: path) else { return }
        let saved: VZSnapshotMachine
        do { saved = try JSONDecoder().decode(VZSnapshotMachine.self, from: data) } catch {
            throw SnapshotError.failed("cannot read \(path): \(error)")
        }
        let used = saved.changes(to: VZSnapshotMachine(running ?? config), vm: config.name)
        guard !used.isEmpty else { return }
        var changes = saved.changes(to: VZSnapshotMachine(config), vm: config.name)
        if changes.isEmpty { throw SnapshotError.runsWithOldSettings(name, vm: config.name, changes: used) }
        // Settings put back reach the machine only at its next start.
        if running != nil { changes[0].fix = "glov vm stop \(config.name); " + changes[0].fix }
        throw SnapshotError.machineChanged(name, vm: config.name, changes: changes, hypervisor: "macOS")
    }

    /// A disk-only snapshot of a stopped VM.
    public static func createStopped(_ config: VMConfig, name: String) throws {
        let staging = try begin(config, name: name)
        do { try commit(config, name: name, staging: staging, stateSize: 0, egress: config.egress, harnesses: config.harnesses) } catch {
            discard(config, name: name)
            throw error
        }
    }

    /// Checks `name` is free and the VM directory can hold clones, and returns an empty staging directory for the snapshot.
    /// A live snapshot saves its machine state into `stagedStatePath` before `commit`.
    static func begin(_ config: VMConfig, name: String) throws -> String {
        try Snapshots.validate(name: name)
        try Snapshots.requireFree(name, known: try list(config))
        try requireAPFS(config.directory)
        if let storage = config.storage { try requireAPFS(storage) }
        discard(config, name: name)
        // The clones of a snapshot that never got its snapshot.json, or lost it.
        if config.storage != nil { try? FileManager.default.removeItem(atPath: bulkDirectory(config, name)) }
        let staging = directory(config, partial(name))
        for dir in Set([staging, bulkDirectory(config, partial(name))]) {
            try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        }
        return staging
    }

    /// Clones the disk and the variable store into `staging` and makes it the snapshot `name`. The guest must not run.
    /// `egress` and `harnesses` are apart from `config` because a running machine only knows the settings it started with.
    static func commit(_ config: VMConfig, name: String, staging: String, stateSize: Int, egress: VMConfig.Egress?, harnesses: [String]? = nil) throws {
        guard let disk = config.disk else { throw SnapshotError.noDisk }
        try clone(disk, to: bulkDirectory(config, partial(name)) + "/" + diskFile, noFollow: config.storage != nil)
        try clone(config.firmwareVars, to: staging + "/" + varsFile)
        let info = SnapshotInfo(name: name, created: ISO8601DateFormatter().string(from: Date()), vmStateSize: stateSize, live: stateSize > 0)
        try JSONEncoder().encode(info).write(to: URL(fileURLWithPath: staging + "/" + infoFile))
        if info.live { try JSONEncoder().encode(VZSnapshotMachine(config)).write(to: URL(fileURLWithPath: staging + "/" + machineFile)) }
        if let egress {
            try JSONEncoder().encode(egress).write(to: URL(fileURLWithPath: staging + "/" + egressFile))
            try JSONEncoder().encode(harnesses ?? []).write(to: URL(fileURLWithPath: staging + "/" + harnessesFile))
        }
        if config.storage != nil {
            try FileManager.default.moveItem(atPath: bulkDirectory(config, partial(name)), toPath: bulkDirectory(config, name))
        }
        try FileManager.default.moveItem(atPath: staging, toPath: directory(config, name))
    }

    /// Puts the disk and the variable store of a disk-only snapshot back; the VM must be stopped.
    public static func revertStopped(_ config: VMConfig, name: String) throws {
        _ = try find(config, name)
        try restoreFiles(config, name)
    }

    /// Replaces the disk and the variable store with fresh clones of the snapshot's, so the snapshot itself stays as taken.
    static func restoreFiles(_ config: VMConfig, _ name: String) throws {
        guard let disk = config.disk else { throw SnapshotError.noDisk }
        let dir = directory(config, name)
        for (source, target) in [(bulkDirectory(config, name) + "/" + diskFile, disk), (dir + "/" + varsFile, config.firmwareVars)] {
            let temp = target + ".revert"
            try? FileManager.default.removeItem(atPath: temp)
            try clone(source, to: temp, noFollow: config.storage != nil)
            guard rename(temp, target) == 0 else {
                let message = String(cString: strerror(errno))
                try? FileManager.default.removeItem(atPath: temp)
                throw SnapshotError.failed("cannot replace \(target): \(message)")
            }
        }
    }

    /// The egress policy saved with snapshot `name`; nil for a VM that is not isolated or a snapshot older than the file.
    public static func savedEgress(_ config: VMConfig, _ name: String) -> VMConfig.Egress? {
        FileManager.default.contents(atPath: directory(config, name) + "/" + egressFile).flatMap { try? JSONDecoder().decode(VMConfig.Egress.self, from: $0) }
    }

    /// The harnesses saved with snapshot `name`; nil for a snapshot older than the file.
    public static func savedHarnesses(_ config: VMConfig, _ name: String) -> [String]? {
        FileManager.default.contents(atPath: directory(config, name) + "/" + harnessesFile).flatMap { try? JSONDecoder().decode([String].self, from: $0) }
    }

    public static func delete(_ config: VMConfig, name: String) throws {
        _ = try find(config, name)
        let bulk = bulkDirectory(config, name)
        if config.storage != nil, FileManager.default.fileExists(atPath: bulk) { try FileManager.default.removeItem(atPath: bulk) }
        try FileManager.default.removeItem(atPath: directory(config, name))
    }

    /// Fails unless `path` is on APFS: a snapshot clones multi-GiB disks, which only APFS does without copying them.
    static func requireAPFS(_ path: String) throws {
        var fs = statfs()
        guard statfs(path, &fs) == 0 else { throw SnapshotError.failed("cannot inspect \(path): \(String(cString: strerror(errno)))") }
        let type = withUnsafeBytes(of: fs.f_fstypename) { String(decoding: $0.prefix { $0 != 0 }, as: UTF8.self) }
        guard type == "apfs" else {
            throw SnapshotError.failed("VZ snapshots clone the disk, which needs APFS; \(path) is on \(type)")
        }
    }

    /// `noFollow`: a link put in a disk's place on an external drive is not read through.
    static func clone(_ source: String, to target: String, noFollow: Bool = false) throws {
        guard clonefile(source, target, noFollow ? UInt32(CLONE_NOFOLLOW) : 0) == 0 else {
            throw SnapshotError.failed("cannot clone \(source) to \(target): \(String(cString: strerror(errno)))")
        }
    }
}

/// What decides whether VZ can restore a live snapshot into a machine: written as `machine.json` in the snapshot's
/// directory. Of the shares VZ compares only the names (the virtiofs tags) and their order; the rest is kept to name the
/// command that puts one back.
struct VZSnapshotMachine: Codable {
    var cpus: Int
    var memory: String
    var shares: [VMConfig.Share]

    init(_ config: VMConfig) { (cpus, memory, shares) = (config.cpus, config.memory, config.shares) }

    /// How `now` differs from this machine, each with how to put it back for VM `vm`.
    func changes(to now: VZSnapshotMachine, vm: String) -> [SnapshotMachine.Change] {
        var changes: [SnapshotMachine.Change] = []
        if VZConfiguration.cpuCount(cpus) != VZConfiguration.cpuCount(now.cpus) {
            changes.append(.init(field: "cpus", old: "\(cpus)", new: "\(now.cpus)", fix: "glov vm configure \(vm) --cpus \(cpus)"))
        }
        if VZConfiguration.memorySize(memory) != VZConfiguration.memorySize(now.memory) {
            changes.append(.init(field: "memory", old: memory, new: now.memory, fix: "glov vm configure \(vm) --memory \(memory)"))
        }
        if shares.map(\.name) != now.shares.map(\.name) {
            func names(_ shares: [VMConfig.Share]) -> String { shares.isEmpty ? "none" : shares.map(\.name).joined(separator: ", ") }
            changes.append(.init(field: "shares", old: names(shares), new: names(now.shares), fix: shareFix(now.shares, vm: vm)))
        }
        return changes
    }

    /// `share add` appends, so only the shares that already lead in the snapshot's order can stay.
    private func shareFix(_ now: [VMConfig.Share], vm: String) -> String {
        var kept = 0
        var commands: [String] = []
        for share in now {
            if kept < shares.count, share.name == shares[kept].name { kept += 1 } else { commands.append("glov share remove \(vm) \(share.name)") }
        }
        for old in shares[kept...] {
            let share = now.first { $0.name == old.name } ?? old  // one only moved keeps its folder and mode of now
            commands.append("glov share add \(vm) \(share.name) " + ProjectAgent.shellQuote(share.hostPath) + " " + ProjectAgent.shellQuote(share.guestPath)
                + (share.mode == .ro ? " --ro" : ""))
        }
        return commands.joined(separator: "; ")
    }
}
