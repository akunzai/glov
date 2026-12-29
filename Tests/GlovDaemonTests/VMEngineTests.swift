import Foundation
import GlovCore
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI

/// A VM engine that records what the dispatcher asks of it.
private final class RecordingEngine: VMEngine, @unchecked Sendable {
    private let lock = NSLock()
    private var _calls: [String] = []
    var calls: [String] { lock.withLock { _calls } }
    let revert: SnapshotRevert
    let savedEgress: VMConfig.Egress?
    init(revert: SnapshotRevert = .reverted, savedEgress: VMConfig.Egress? = nil) { self.revert = revert; self.savedEgress = savedEgress }

    var runsInDaemon: Bool { false }
    var reboot: RebootStrategy { .guest }
    func start(_ config: VMConfig, loadSnapshot: String?) async throws -> Launch {
        record("start \(config.name)" + (loadSnapshot.map { " into \($0)" } ?? ""), nil)
        return Launch(machine: FixtureMachine(config: config), attached: false)
    }
    func reattach(_ config: VMConfig) async throws -> (any Machine)? { nil }
    var guestOS: String { "windows" }
    func refusal(_ feature: EngineFeature, vm name: String) -> (any Error)? { nil }
    func guestChannel(_ config: VMConfig, machine: (any Machine)?) -> GuestChannel? {
        GuestChannel(socketPath: config.guestSocketPath, log: DaemonLog.vm(config.name))
    }
    func process(of machine: any Machine) async -> (pid: Int32?, problem: String?) { (await machine.processID, nil) }

    private func record(_ call: String, _ running: (any Machine)?) { lock.withLock { _calls.append(call + (running == nil ? " stopped" : " running")) } }

    func listSnapshots(_ config: VMConfig, running: (any Machine)?) async throws -> [SnapshotInfo] {
        record("list \(config.name)", running)
        return [SnapshotInfo(name: "clean", created: "", vmStateSize: 0, live: running != nil)]
    }
    func createSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws { record("create \(snapshot)", running) }
    func deleteSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws { record("delete \(snapshot)", running) }
    func revertSnapshot(
        _ snapshot: String, of config: VMConfig, running: (any Machine)?, restoreEgress: @Sendable (VMConfig.Egress) throws -> Void
    ) async throws -> SnapshotRevert {
        record("revert \(snapshot)", running)
        if let savedEgress { try restoreEgress(savedEgress) }
        return revert
    }
}

@Suite struct VMEngineTests {
    private func call(_ d: Dispatcher, _ method: String, _ params: JSONValue) async -> RPCResponse {
        await d.handle(RPCRequest(id: 1, method: method, params: params))
    }

    @Test func snapshotsGoToTheEngineTheVMsConfigNames() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        try Data(count: 4096).write(to: URL(fileURLWithPath: home.path + "/code.fd"))
        try home.create(VMConfig(name: "win11", directory: home.directory(of: "win11"), firmwareCode: home.path + "/code.fd", tpm: false))
        try home.create(VMConfig(name: "ubuntu", directory: home.directory(of: "ubuntu"), engine: .vz, firmwareCode: "", tpm: false))
        let qemu = RecordingEngine(), vz = RecordingEngine()
        let d = Dispatcher(home: home, engines: [.qemu: qemu, .vz: vz])
        await d.attachMachineForTesting(FixtureMachine(config: try home.loadConfig("ubuntu")))

        let listed = try #require(await call(d, Method.snapshotList, ["vm": "win11"]).result).decode(Results.SnapshotList.self)
        #expect(listed.snapshots.map(\.name) == ["clean"])
        #expect(await call(d, Method.snapshotCreate, ["vm": "ubuntu", "name": "a"]).error == nil)
        #expect(await call(d, Method.snapshotRevert, ["vm": "ubuntu", "name": "a"]).error == nil)
        #expect(await call(d, Method.snapshotDelete, ["vm": "win11", "name": "a"]).error == nil)

        #expect(qemu.calls == ["list win11 stopped", "delete a stopped", "list win11 stopped"])
        #expect(vz.calls == ["create a running", "list ubuntu running", "revert a running"])
    }

    @Test func theEgressAnEngineRestoresIsNarrowedForAnMCPRevert() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let current = VMConfig.Egress(allow: ["example.com"])
        try home.create(VMConfig(
            name: "iso", directory: home.directory(of: "iso"), engine: .vz, firmwareCode: "", tpm: false, isolated: true, egress: current))
        let engine = RecordingEngine(savedEgress: .init(allow: ["example.com", "old.example"], mcpEdits: true))
        let d = Dispatcher(home: home, engines: [.qemu: RecordingEngine(), .vz: engine])

        #expect(await call(d, Method.snapshotRevert, ["vm": "iso", "name": "ready", "mcp": true]).error == nil)
        #expect(try home.loadConfig("iso").egress == current)
        #expect(await call(d, Method.snapshotRevert, ["vm": "iso", "name": "ready"]).error == nil)
        #expect(try home.loadConfig("iso").egress == .init(allow: ["example.com", "old.example"], mcpEdits: true))
    }

    @Test func aRevertIntoALiveSnapshotStartsTheVMThroughItsEngine() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        try home.create(VMConfig(name: "ubuntu", directory: home.directory(of: "ubuntu"), engine: .vz, firmwareCode: "", tpm: false, guestService: false))
        let vz = RecordingEngine(revert: .start(keepGuestService: false))
        let d = Dispatcher(home: home, engines: [.qemu: RecordingEngine(), .vz: vz])
        #expect(await call(d, Method.snapshotRevert, ["vm": "ubuntu", "name": "live"]).error == nil)
        #expect(vz.calls == ["revert live stopped", "start ubuntu into live stopped"])
        #expect(try #require(await call(d, Method.vmStatus, ["vm": "ubuntu"]).result).decode(Results.VMInfo.self).state == "running")
    }

    @Test func onlyTheVMsOfAnEngineThatRunsInTheDaemonStopWithIt() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let d = Dispatcher(home: home, engines: [.qemu: FixtureEngine(), .vz: FixtureEngine(runsInDaemon: true)])
        let qemu = FixtureMachine(config: VMConfig(name: "win11", directory: home.directory(of: "win11"), firmwareCode: "", tpm: false))
        let vz = FixtureMachine(config: VMConfig(name: "ubuntu", directory: home.directory(of: "ubuntu"), engine: .vz, firmwareCode: "", tpm: false))
        await d.attachMachineForTesting(qemu)
        await d.attachMachineForTesting(vz)
        await d.stopInProcessVMs(timeout: .zero)
        let qemuRuns = await qemu.isRunning, vzRuns = await vz.isRunning
        #expect(qemuRuns && !vzRuns)
    }

    @Test func eachEngineRefusesOnlyTheFeaturesOfTheOther() throws {
        let home = GlovHome(path: "/nonexistent")
        let qemu = QEMUEngine(home: home, secrets: SecretBroker(home: home, values: MemoryValues())), vz = VZEngine(home: home, secrets: SecretBroker(home: home, values: MemoryValues()))
        let features: [EngineFeature] = [.dns, .sshForward, .balloon, .shareSync, .sshRelay]
        #expect(features.filter { qemu.refusal($0, vm: "w") != nil } == [.sshRelay])
        #expect(features.filter { vz.refusal($0, vm: "u") != nil } == [.dns, .sshForward, .balloon, .shareSync])
        #expect("\(try #require(vz.refusal(.balloon, vm: "u")))".contains("not supported for VZ (Linux) VMs"))
        #expect([qemu.guestOS, vz.guestOS] == ["windows", "linux"])
    }

    @Test func aLiveSnapshotOfAVZVMIsRefusedWhileTheMacIsLocked() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let config = VMConfig(name: "u", directory: home.directory(of: "u"), engine: .vz, disk: home.directory(of: "u") + "/disk.img", firmwareCode: "", tpm: false)
        for (name, live) in [("live", true), ("disk", false)] {
            let dir = VZSnapshots.directory(config, name)
            try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
            try JSONEncoder().encode(SnapshotInfo(name: name, created: "2026-01-01T00:00:00Z", vmStateSize: live ? 1 : 0, live: live))
                .write(to: URL(fileURLWithPath: dir + "/snapshot.json"))
        }
        for file in ["disk.img", "machine.vzvmsave"] {
            FileManager.default.createFile(atPath: VZSnapshots.directory(config, "live") + "/" + file, contents: nil)
        }
        let egress = try JSONEncoder().encode(VMConfig.Egress(allow: []))
        try egress.write(to: URL(fileURLWithPath: VZSnapshots.directory(config, "live") + "/" + VZSnapshots.egressFile))
        var vz = VZEngine(home: home, secrets: SecretBroker(home: home, values: MemoryValues()))
        vz.screenLocked = { true }
        let restored = Box("")
        func revert(_ snapshot: String) async throws -> SnapshotRevert {
            try await vz.revertSnapshot(snapshot, of: config, running: nil) { _ in restored.value = "egress" }
        }
        await #expect(throws: SnapshotError.screenLocked("live")) { try await revert("live") }
        #expect(restored.value.isEmpty, "a refused revert leaves the policy alone")
        // A disk-only one needs no saved state: it gets as far as its missing disk.
        let error = await #expect(throws: (any Error).self) { try await revert("disk") }
        #expect(error as? SnapshotError != .screenLocked("disk"))
        vz.screenLocked = { false }
        let outcome = try await revert("live")
        #expect(outcome == .start(keepGuestService: false) && restored.value == "egress")
    }

    @Test func aVZVMWithoutAVsockMachineGetsNoGuestServiceChannel() {
        let config = VMConfig(name: "u", directory: "/nonexistent/u", engine: .vz, firmwareCode: "", tpm: false)
        let home = GlovHome(path: "/nonexistent")
        let vz = VZEngine(home: home, secrets: SecretBroker(home: home, values: MemoryValues()))
        #expect(vz.guestChannel(config, machine: nil) == nil)
        #expect(vz.guestChannel(config, machine: FixtureMachine(config: config)) == nil)
    }
}
