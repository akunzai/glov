import Foundation
import Testing
@testable import GlovCore
@testable import GlovDaemon
@testable import GlovDaemonAPI

@Suite struct VMRuntimeTests {
    /// A runtime of VM "win11", whose Guest Service nobody answers.
    private func fixture(_ engine: any VMEngine = FixtureEngine()) throws -> (GlovHome, VMRuntime) {
        let home = GlovHome(path: try shortTempDir())
        try Data(count: 4096).write(to: URL(fileURLWithPath: home.path + "/code.fd"))
        try home.create(VMConfig(name: "win11", directory: home.directory(of: "win11"), firmwareCode: home.path + "/code.fd", tpm: false))
        return (home, VMRuntime(name: "win11", host: .init(
            home: home, engine: { _ in engine }, guestServiceDirectory: home.path, clock: SystemClock(), desiredState: { _ in .init() })))
    }

    @Test func startAndStopBringTheGuestServiceUpAndDown() async throws {
        let (home, vm) = try fixture()
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        #expect(await vm.guestService() == nil)
        await #expect(throws: GlovError.self) { _ = try await vm.requireRunning() }
        #expect(try await vm.start().attached == false)
        #expect(await vm.guestService() != nil)
        await #expect(throws: GlovError.self) { _ = try await vm.start() }
        await vm.stop(timeout: .zero)
        #expect(await vm.running() == nil)
        #expect(await vm.guestService() == nil)
        await vm.stop(timeout: .zero)
    }

    @Test func aGuestThatPowersItselfOffLeavesNothingBehind() async throws {
        let (home, vm) = try fixture()
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        _ = try await vm.start()
        let first = try #require(await vm.guestService())
        await vm.machine?.stop(timeout: .zero)
        #expect(await vm.guestService() == nil)
        _ = try await vm.start()
        let second = try #require(await vm.guestService())
        #expect(first !== second)
        await vm.stop(timeout: .zero)
    }

    /// `exec_read` of the command that shut the guest down.
    @Test(.timeLimit(.minutes(1))) func aJobIsStillReadAfterItsGuestPoweredItselfOff() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        f.fake.script = { argv in argv == ["endless"] ? [] : [.out("stdout", "bye"), .exit(7)] }
        let machine = FixtureMachine(config: f.config)
        await f.dispatcher.attachMachineForTesting(machine)
        func start(_ argv: [String]) async throws -> String {
            try await f.client.call(Method.execStart, Params.Exec(vm: "win11", argv: argv), as: Results.JobStarted.self).jobId
        }
        let done = try await start(["shutdown"]), endless = try await start(["endless"])
        while try await !f.read(done).exited { try await Task.sleep(for: .milliseconds(20)) }
        await machine.stop(timeout: .zero)
        #expect(await f.dispatcher.anyVMRunning() == false)
        let read = try await f.read(done)
        #expect(read.data == "bye" && read.code == 7)
        let unfinished = try await f.read(endless)
        #expect(unfinished.lost == true, "it cannot be running")
        let refused = await f.failure(Method.execRun, ["vm": "win11", "argv": ["x"]])
        #expect(refused?.message.contains("is not running") == true)
    }

    /// `inPlace` as VZ does it, else as QEMU does.
    @Test(arguments: [false, true]) func aRevertKeepsTheGuestService(inPlace: Bool) async throws {
        let gate = Gate()
        let (home, vm) = try fixture(RevertingEngine(gate: gate, inPlace: inPlace))
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        _ = try await vm.start()
        let service = try #require(await vm.guestService())
        async let reverted = vm.revert(to: "clean", mcp: false, profiles: [])
        await gate.reached()
        // As `vm.list` asks, between the old machine's end and the new one's start.
        #expect(await vm.running() == nil)
        await gate.open()
        let started = try await reverted
        #expect((started != nil) == !inPlace)
        #expect(await vm.running() != nil)
        #expect(await vm.guestService() === service)
        await vm.stop(timeout: .zero)
    }
}

/// Holds a revert until the test looked at it.
private actor Gate {
    private var isReached = false, isOpen = false
    private var waiting: [CheckedContinuation<Void, Never>] = []
    private func wake() { for w in waiting { w.resume() }; waiting = [] }
    func pass() async {
        isReached = true
        wake()
        while !isOpen { await withCheckedContinuation { waiting.append($0) } }
    }
    func reached() async { while !isReached { await withCheckedContinuation { waiting.append($0) } } }
    func open() { isOpen = true; wake() }
}

private actor RestartableMachine: Machine {
    nonisolated let config: VMConfig
    var isRunning = true
    var processID: Int32? { nil }
    init(config: VMConfig) { self.config = config }
    func guestIsRunning() async -> Bool { isRunning }
    func stop(timeout: Duration) async { isRunning = false }
    func restart() { isRunning = true }
}

/// Stops the machine for a revert, and starts it again itself (`inPlace`) or has a new one started.
private struct RevertingEngine: VMEngine {
    let gate: Gate
    let inPlace: Bool
    private let base = FixtureEngine { RestartableMachine(config: $0) }
    init(gate: Gate, inPlace: Bool) { self.gate = gate; self.inPlace = inPlace }
    var runsInDaemon: Bool { base.runsInDaemon }
    var reboot: RebootStrategy { base.reboot }
    var guestOS: String { base.guestOS }
    func start(_ config: VMConfig, loadSnapshot: String?) async throws -> Launch { try await base.start(config, loadSnapshot: loadSnapshot) }
    func reattach(_ config: VMConfig) async throws -> (any Machine)? { nil }
    func refusal(_ feature: EngineFeature, vm name: String) -> (any Error)? { nil }
    func guestChannel(_ config: VMConfig, machine: (any Machine)?) -> GuestChannel? { base.guestChannel(config, machine: machine) }
    func process(of machine: any Machine) async -> (pid: Int32?, problem: String?) { (nil, nil) }
    func listSnapshots(_ config: VMConfig, running: (any Machine)?) async throws -> [SnapshotInfo] { [] }
    func createSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws {}
    func deleteSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws {}
    func revertSnapshot(
        _ snapshot: String, of config: VMConfig, running: (any Machine)?, checkStart: @Sendable () throws -> Void,
        restoreEgress: @Sendable (VMConfig.Egress) throws -> Void
    ) async throws -> SnapshotRevert {
        await running?.stop(timeout: .zero)
        await gate.pass()
        guard inPlace else { return .start(keepGuestService: true) }
        await (running as? RestartableMachine)?.restart()
        return .resumed
    }
}
