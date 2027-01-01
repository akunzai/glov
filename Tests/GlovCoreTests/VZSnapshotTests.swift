import Foundation
import Testing

@testable import GlovCore

/// A stopped VZ VM with a small raw disk and EFI variable store holding known bytes.
private struct VZDiskFixture {
    let config: VMConfig

    init() throws {
        let dir = try shortTempDir()
        config = VMConfig(
            name: "ubuntu", directory: dir, engine: .vz, disk: dir + "/disk.img", firmwareCode: "", firmwareVars: dir + "/efi-vars.fd", tpm: false)
        try write(disk: "disk-1", vars: "vars-1")
    }

    func write(disk: String, vars: String) throws {
        try Data(disk.utf8).write(to: URL(fileURLWithPath: config.disk!))
        try Data(vars.utf8).write(to: URL(fileURLWithPath: config.firmwareVars))
    }

    var contents: (disk: String, vars: String) {
        (String(decoding: FileManager.default.contents(atPath: config.disk!) ?? Data(), as: UTF8.self),
            String(decoding: FileManager.default.contents(atPath: config.firmwareVars) ?? Data(), as: UTF8.self))
    }

    func cleanup() { try? FileManager.default.removeItem(atPath: config.directory) }
}

@Suite struct VZSnapshotTests {
    @Test func aStoppedSnapshotClonesTheDiskAndVarsAndRevertingBringsThemBack() throws {
        let f = try VZDiskFixture()
        defer { f.cleanup() }
        #expect(try VZSnapshots.list(f.config).isEmpty)

        try VZSnapshots.createStopped(f.config, name: "clean")
        let list = try VZSnapshots.list(f.config)
        #expect(list.map(\.name) == ["clean"])
        #expect(list.first?.live == false)
        #expect(list.first?.vmStateSize == 0)

        try f.write(disk: "disk-2", vars: "vars-2")
        #expect(throws: SnapshotError.exists("clean")) { try VZSnapshots.createStopped(f.config, name: "Clean") }
        try VZSnapshots.revertStopped(f.config, name: "clean")
        #expect(f.contents == ("disk-1", "vars-1"))

        // Reverting again starts from the snapshot, not from the first revert's result.
        try f.write(disk: "disk-3", vars: "vars-3")
        try VZSnapshots.revertStopped(f.config, name: "clean")
        #expect(f.contents == ("disk-1", "vars-1"))

        try VZSnapshots.delete(f.config, name: "clean")
        #expect(try VZSnapshots.list(f.config).isEmpty)
        #expect(!FileManager.default.fileExists(atPath: f.config.snapshotsDirectory + "/clean"))
    }

    @Test func aLiveSnapshotKeepsTheEgressPolicyOfItsMomentNotOfTheMachinesStart() throws {
        let f = try VZDiskFixture()
        defer { f.cleanup() }
        var started = f.config
        started.egress = .init(allow: ["example.com", "example.org"])
        let staging = try VZSnapshots.begin(started, name: "live")
        try VZSnapshots.commit(started, name: "live", staging: staging, stateSize: 1, egress: .init(allow: ["example.org"]))
        #expect(VZSnapshots.savedEgress(started, "live") == .init(allow: ["example.org"]))
    }

    @Test func namesDuplicatesAndUnknownSnapshotsAreRefusedLikeQEMU() throws {
        let f = try VZDiskFixture()
        defer { f.cleanup() }
        #expect(throws: SnapshotError.invalidName("../x")) { try VZSnapshots.createStopped(f.config, name: "../x") }
        #expect(throws: SnapshotError.invalidName(".partial-a")) { try VZSnapshots.revertStopped(f.config, name: ".partial-a") }
        try VZSnapshots.createStopped(f.config, name: "a")
        #expect(throws: SnapshotError.exists("a")) { try VZSnapshots.createStopped(f.config, name: "a") }
        #expect(throws: SnapshotError.notFound("b", known: ["a"])) { try VZSnapshots.revertStopped(f.config, name: "b") }
        #expect(throws: SnapshotError.notFound("b", known: ["a"])) { try VZSnapshots.delete(f.config, name: "b") }
    }

    @Test func anUnfinishedSnapshotIsNotListed() throws {
        let f = try VZDiskFixture()
        defer { f.cleanup() }
        let staging = try VZSnapshots.begin(f.config, name: "half")
        try FileManager.default.createDirectory(atPath: VZSnapshots.directory(f.config, "nojson"), withIntermediateDirectories: true)
        #expect(try VZSnapshots.list(f.config).isEmpty)
        try VZSnapshots.commit(f.config, name: "half", staging: staging, stateSize: 42, egress: nil)
        #expect(try VZSnapshots.list(f.config).map(\.live) == [true])
        #expect(!FileManager.default.fileExists(atPath: staging))
    }

    /// The refusal to revert to a live snapshot taken on `saved`, now that vm.json holds `config`.
    private func refusal(taken saved: VMConfig, now config: VMConfig, running: VMConfig? = nil) throws -> SnapshotError? {
        if try VZSnapshots.list(saved).isEmpty {
            try VZSnapshots.commit(saved, name: "live", staging: try VZSnapshots.begin(saved, name: "live"), stateSize: 1, egress: nil)
        }
        do { try VZSnapshots.requireMachine(config, running: running, name: "live") } catch let e as SnapshotError { return e }
        return nil
    }

    private func share(_ name: String, _ hostPath: String? = nil, _ mode: VMConfig.Share.Mode = .rw) -> VMConfig.Share {
        .init(name: name, hostPath: hostPath ?? "/host/\(name)", guestPath: "/mnt/\(name)", mode: mode)
    }

    @Test func aLiveSnapshotOfAnotherMachineIsRefusedNamingEachChangeAndItsFix() throws {
        let f = try VZDiskFixture()
        defer { f.cleanup() }
        var saved = f.config, now = f.config
        (saved.cpus, saved.memory, saved.shares) = (2, "2G", [share("a", "/host/my a", .ro)])
        (now.cpus, now.memory, now.shares) = (3, "3G", [share("b")])
        let e = try refusal(taken: saved, now: now)
        #expect(e?.description == #"live snapshot "live" was taken on another machine than VM ubuntu would start now (cpus 2 → 3; memory 2G → 3G; shares a → b), so macOS could not load it: put it back (glov vm configure ubuntu --cpus 2; glov vm configure ubuntu --memory 2G; glov share remove ubuntu b; glov share add ubuntu a '/host/my a' /mnt/a --ro), or revert a disk-only snapshot with the VM stopped, or take a new live snapshot"#)

        // The same commands need a running VM stopped first.
        guard case .machineChanged(_, _, let changes, _)? = try refusal(taken: saved, now: now, running: now) else { Issue.record("not refused"); return }
        #expect(changes.first?.fix == "glov vm stop ubuntu; glov vm configure ubuntu --cpus 2")
    }

    /// VZ compares the shares' names in order, and `share add` only appends.
    @Test(arguments: [
        ("", "a", "none → a", "glov share remove ubuntu a"),
        ("a", "", "a → none", "glov share add ubuntu a /host/a /mnt/a"),
        ("ab", "ba", "a, b → b, a", "glov share remove ubuntu b; glov share add ubuntu b /host/b /mnt/b"),
        ("abc", "ac", "a, b, c → a, c", "glov share remove ubuntu c; glov share add ubuntu b /host/b /mnt/b; glov share add ubuntu c /host/c /mnt/c"),
    ])
    func changedSharesNameTheCommandsThatPutThemBack(old: String, new: String, change: String, fix: String) throws {
        let f = try VZDiskFixture()
        defer { f.cleanup() }
        var saved = f.config, now = f.config
        (saved.shares, now.shares) = (old.map { share("\($0)") }, new.map { share("\($0)") })
        guard case .machineChanged(_, _, let changes, _)? = try refusal(taken: saved, now: now) else { Issue.record("not refused"); return }
        #expect(changes.map { "\($0.old) → \($0.new)" } == [change] && changes.map(\.fix) == [fix])
    }

    @Test func whatVZRestoresAnywayIsNotRefused() throws {
        let f = try VZDiskFixture()
        defer { f.cleanup() }
        var saved = f.config, now = f.config
        (saved.memory, saved.shares) = ("2G", [share("a")])
        (now.memory, now.shares) = ("2097153K", [.init(name: "a", hostPath: "/elsewhere", guestPath: "/srv/a", mode: .ro)])
        #expect(try refusal(taken: saved, now: now) == nil)
        try FileManager.default.removeItem(atPath: VZSnapshots.directory(saved, "live") + "/" + VZSnapshots.machineFile)
        now.cpus += 1
        #expect(try refusal(taken: saved, now: now) == nil, "taken before glov recorded the machine")
    }

    /// A revert of a running VM restarts its machine with the settings it started with.
    @Test func theMachineThatRunsIsComparedRatherThanTheSettingsOfNow() throws {
        let f = try VZDiskFixture()
        defer { f.cleanup() }
        var shared = f.config
        shared.shares = [share("a")]
        let e = try refusal(taken: f.config, now: f.config, running: shared)
        #expect(e?.description == #"VM ubuntu still runs with settings that have changed since (snapshot "live" → running: shares none → a), so macOS could not load the snapshot. Stop it (glov vm stop ubuntu), then revert"#)
        #expect(try refusal(taken: f.config, now: shared, running: f.config) == nil)
    }

    @Test func aVMWithoutADiskHasNothingToSnapshot() throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let config = VMConfig(name: "n", directory: dir, engine: .vz, firmwareCode: "", tpm: false)
        #expect(throws: SnapshotError.noDisk) { try VZSnapshots.createStopped(config, name: "a") }
        #expect(throws: SnapshotError.noDisk) { try VZSnapshots.list(config) }
    }

    @Test func aDirectoryOffAPFSIsRefusedBeforeAnythingIsCopied() throws {
        try VZSnapshots.requireAPFS(NSTemporaryDirectory())
        #expect {
            try VZSnapshots.requireAPFS("/dev")
        } throws: { error in
            "\(error)".contains("needs APFS") && "\(error)".contains("devfs")
        }
    }
}
