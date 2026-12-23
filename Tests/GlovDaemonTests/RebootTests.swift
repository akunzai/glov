import Foundation
import GlovCore
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI

/// `vm.reboot` through the daemon: a Windows (QEMU) guest restarts through the Guest Service's `power.reboot`, a Linux
/// (VZ) guest is stopped and started by the daemon; both return once a Guest Service from a new boot is ready.
@Suite struct RebootTests {
    private func reboot(_ f: GuestServiceFixture, timeout: Double? = 10, force: Bool? = nil) async throws -> Results.VMInfo {
        try await f.client.call(Method.vmReboot, Params.Reboot(vm: "win11", timeout: timeout, force: force), as: Results.VMInfo.self)
    }

    private func failure(_ f: GuestServiceFixture, vm: String = "win11", timeout: Double? = 10, force: Bool? = nil) async throws -> RPCError? {
        await f.failure(Method.vmReboot, try JSONValue(encoding: Params.Reboot(vm: vm, timeout: timeout, force: force)))
    }

    @Test(.timeLimit(.minutes(1)))
    func aWindowsRebootReturnsOnlyOnceTheNewBootIsReady() async throws {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        // The old boot keeps answering for a while after power.reboot: that must not count as the new one.
        f.fake.rebootsAfterAnswering(to: "boot-2", goingDown: 0.5)
        let info = try await reboot(f)
        #expect(f.fake.requests("power.reboot").count == 1)
        #expect(info.name == "win11" && info.state == "running")
        #expect(info.agent?.state == "ready" && info.agent?.bootId == "boot-2")
        // The same machine (QEMU process) keeps running.
        #expect(await f.dispatcher.guestServiceForTesting("win11") != nil)
    }

    @Test(.timeLimit(.minutes(1)))
    func aTimeoutReportsTheStatesAndSuggestsAScreenshotBeforeForcing() async throws {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        // power.reboot is answered but the guest never comes back with a new boot.
        let error = try #require(try await failure(f, timeout: 0.5))
        #expect(error.message.contains("running") && error.message.contains("Guest Service ready"), "\(error.message)")
        #expect(error.message.contains("glov vm screenshot win11") && error.message.contains("glov vm stop --force win11"), "\(error.message)")
        let screenshot = try #require(error.message.range(of: "glov vm screenshot"))
        let stop = try #require(error.message.range(of: "glov vm stop --force"))
        #expect(screenshot.lowerBound < stop.lowerBound)
        #expect(f.fake.requests("power.reboot").count == 1)
        // Nothing was forced: the VM still runs.
        let status: Results.VMInfo = try await f.client.call(Method.vmStatus, Params.VM(vm: "win11"))
        #expect(status.state == "running")
    }

    /// A reboot that times out on a machine that reports resets, with `during` run once power.reboot was asked for.
    private func timeoutMessage(resetBefore: Bool = false, during: @Sendable (ResettingMachine) async -> Void = { _ in }) async throws -> String {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        let machine = ResettingMachine(config: f.config)
        await f.dispatcher.attachMachineForTesting(machine)
        if resetBefore { await machine.reset() }
        async let failed = failure(f, timeout: 2)
        await eventually { !f.fake.requests("power.reboot").isEmpty }
        await during(machine)
        return try #require(try await failed).message
    }

    @Test(.timeLimit(.minutes(1)))
    func aTimeoutAfterAResetSaysTheNewBootDidNotFinish() async throws {
        let message = try await timeoutMessage { await $0.reset() }
        #expect(message.contains("the machine was reset ") && message.contains(" s ago"), "\(message)")
        #expect(!message.contains("has not been reset"), "\(message)")
        // This process stands in for QEMU's.
        #expect(message.contains("% CPU, where 100% is one busy vCPU of "), "\(message)")
    }

    @Test(.timeLimit(.minutes(1)))
    func aTimeoutWithoutAResetSaysWindowsDidNotFinishShuttingDown() async throws {
        let message = try await timeoutMessage()
        #expect(message.contains("has not been reset since the restart was requested"), "\(message)")
    }

    @Test(.timeLimit(.minutes(1)))
    func aResetFromBeforeTheRequestDoesNotCount() async throws {
        let message = try await timeoutMessage(resetBefore: true)
        #expect(message.contains("has not been reset since the restart was requested"), "\(message)")
    }

    @Test(.timeLimit(.minutes(1)))
    func theWatchLogsEachReset() async throws {
        let machine = ResettingMachine(config: VMConfig(name: "win11", directory: "/tmp", firmwareCode: "/code.fd", tpm: false))
        let logged = Counter()
        let watch = await RebootWatch(machine) { if $0.contains("reset the machine") { logged.add() } }
        await machine.reset()
        await eventually { logged.value == 1 }
        await machine.reset()
        await eventually { logged.value == 2 }
        #expect(watch.summary()?.contains("the machine was reset 0 s ago") == true)
    }

    @Test func aMachineThatReportsNoResetsClaimsNothingAboutThem() {
        #expect(RebootWatch.describe(watching: false, sinceReset: nil, cpuPercent: nil, cpus: 6) == nil)
        #expect(RebootWatch.describe(watching: false, sinceReset: nil, cpuPercent: 99.6, cpus: 6) == "the VM uses 100% CPU, where 100% is one busy vCPU of 6")
    }

    @Test(.timeLimit(.minutes(1)))
    func aWindowsGuestWhoseGuestServiceIsNotReadyIsNotRebooted() async throws {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        f.fake.answering = false
        f.fake.dropConnection()
        let a = try #require(await f.dispatcher.guestServiceForTesting("win11"))
        await eventually { await a.status().state == "connecting" }
        let error = try #require(try await failure(f))
        #expect(error.message.contains("not ready"), "\(error.message)")
        #expect(error.message.contains("glov vm stop win11") && error.message.contains("--force") && error.message.contains("glov vm start win11"), "\(error.message)")
        #expect(f.fake.requests("power.reboot").isEmpty)
        let status: Results.VMInfo = try await f.client.call(Method.vmStatus, Params.VM(vm: "win11"))
        #expect(status.state == "running")
    }

    @Test(.timeLimit(.minutes(1)))
    func runningJobsBlockARebootUnlessForced() async throws {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        f.fake.script = { argv in argv == ["hold"] ? [.hold] : [.exit(0)] }
        let started: Results.JobStarted = try await f.client.call(Method.execStart, Params.Exec(vm: "win11", argv: ["hold"]))
        let error = try #require(try await failure(f))
        #expect(error.message.contains("job \(started.jobId)") && error.message.contains("--force"), "\(error.message)")
        #expect(f.fake.requests("power.reboot").isEmpty)

        f.fake.rebootsAfterAnswering(to: "boot-2")
        let info = try await reboot(f, force: true)
        #expect(info.agent?.bootId == "boot-2")
        let read: Results.ExecRead = try await f.client.call(Method.execRead, Params.ExecRead(vm: "win11", jobId: started.jobId))
        #expect(read.lost)
    }

    @Test(.timeLimit(.minutes(1)))
    func aShareSyncBlocksARebootAndForceCancelsIt() async throws {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        let host = f.home.path + "/proj"
        try FileManager.default.createDirectory(atPath: host, withIntermediateDirectories: true)
        try f.home.update("win11") { config in config = try config.adding(.init(name: "proj", hostPath: host, guestPath: "C:\\work\\proj")) }
        f.fake.holdManifest = true
        let sync = Task { try await f.client.call(Method.shareSync, Params.ShareSync(vm: "win11", share: "proj"), as: Results.ShareSync.self) }
        await eventually { !f.fake.requests("sync.manifest").isEmpty }

        let error = try #require(try await failure(f))
        #expect(error.message.contains("share sync proj") && error.message.contains("--force"), "\(error.message)")
        #expect(f.fake.requests("power.reboot").isEmpty)

        f.fake.rebootsAfterAnswering(to: "boot-2")
        let info = try await reboot(f, force: true)
        #expect(info.agent?.bootId == "boot-2")
        await #expect(throws: (any Error).self) { _ = try await sync.value }
        let a = try #require(await f.dispatcher.guestServiceForTesting("win11"))
        #expect(await a.syncing.isEmpty)
    }

    @Test(.timeLimit(.minutes(1)))
    func aLinuxGuestIsStoppedAndStartedByTheDaemon() async throws {
        // The running machine is a host-restarted engine's; vm.json keeps QEMU's, whose Guest Service channel the fake answers.
        let starts = Counter(), started = Started()
        let restart = FixtureEngine { config in
            starts.add()
            started.fake?.bootId = "boot-2"
            return FixtureMachine(config: config)
        }
        let f = try await GuestServiceFixture(running: true, engines: [.qemu: restart, .vz: FixtureEngine(runsInDaemon: true, reboot: .host)])
        defer { f.cleanup() }
        started.fake = f.fake
        f.fake.os = "linux"
        let vz = { var c = f.config; c.engine = .vz; return c }()
        let old = FixtureMachine(config: vz)
        await f.dispatcher.attachMachineForTesting(old)
        let info = try await reboot(f)
        #expect(starts.value == 1)
        #expect(await old.isRunning == false)
        #expect(f.fake.requests("power.reboot").isEmpty)
        #expect(info.state == "running" && info.agent?.state == "ready" && info.agent?.bootId == "boot-2")
    }

    @Test(.timeLimit(.minutes(1)))
    func aStoppedVMIsNotRebooted() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let error = try #require(try await failure(f))
        #expect(error.message.contains("not running"), "\(error.message)")
        #expect(f.fake.requests("power.reboot").isEmpty)
    }
}

/// A machine whose resets the test makes, as QEMU's RESET events; this process stands in for QEMU's.
private actor ResettingMachine: ResetReporting {
    nonisolated let config: VMConfig
    var isRunning = true
    var processID: Int32? { getpid() }
    private var watchers: [AsyncStream<Void>.Continuation] = []
    init(config: VMConfig) { self.config = config }
    func guestIsRunning() async -> Bool { isRunning }
    func stop(timeout: Duration) async { isRunning = false }
    func reset() { for w in watchers { w.yield() } }
    func resets() -> AsyncStream<Void> {
        let (stream, cont) = AsyncStream<Void>.makeStream()
        watchers.append(cont)
        return stream
    }
}

/// A count shared with a `@Sendable` closure.
private final class Counter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    var value: Int { lock.withLock { count } }
    func add() { lock.withLock { count += 1 } }
}

/// The fixture's fake Guest Service, for an engine made before the fixture.
private final class Started: @unchecked Sendable {
    private let lock = NSLock()
    private var _fake: FakeGuestService?
    var fake: FakeGuestService? {
        get { lock.withLock { _fake } }
        set { lock.withLock { _fake = newValue } }
    }
}
