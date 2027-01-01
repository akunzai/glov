import Foundation
@testable import GlovCore
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI

// The limit is far above what a watch needs (about 150 ms), since a loaded CI runner stalls for seconds at a time.
private let fast = InstallTiming(bootDelay: .milliseconds(50), cdKeyDelay: .milliseconds(30), timeout: .seconds(30), poll: .milliseconds(20))

/// What a watch sent and how often it was asked.
private final class Recorder: @unchecked Sendable {
    private let lock = NSLock()
    private var _steps: [WindowsInstall.Step] = []
    private var _polls = 0
    var steps: [WindowsInstall.Step] { lock.withLock { _steps } }
    var polls: Int { lock.withLock { _polls } }
    func add(_ s: WindowsInstall.Step) { lock.withLock { _steps.append(s) } }
    func poll() -> Int { lock.withLock { _polls += 1; return _polls } }
}

/// Engines whose QEMU VM kept running while no daemon did: `Dispatcher.attachRunning` then watches its install.
func attaching(_ machine: @escaping @Sendable (VMConfig) -> any Machine) -> [VMConfig.Engine: any VMEngine] {
    [.qemu: FixtureEngine(running: machine), .vz: FixtureEngine()]
}

private func attaching(pid: Int32) -> [VMConfig.Engine: any VMEngine] { attaching { FixtureMachine(config: $0, processID: pid) } }

@Suite struct WindowsInstallTests {
    @Test func theBootLineIsTypedAfterTheDelayThenTheCDKey() {
        #expect(WindowsInstall.bootSteps(.windows) == [
            .pause(.seconds(30)), .type(#"fs0:\efi\boot\bootaa64.efi"#), .key("enter"), .pause(.milliseconds(1500)), .key("space"),
        ])
        #expect(InstallTiming.windows.timeout == .seconds(3600))
        // Every character of the boot line can be typed on a US layout.
        #expect(throws: Never.self) { for c in #"fs0:\efi\boot\bootaa64.efi"# { _ = try Input.qcodes(for: c) } }
    }

    /// A watch on `clock` with the real timing, as a task: tests move its time on by hand, so nothing is waited out.
    private func watching(
        _ clock: ManualClock, started: Date? = nil, timing: InstallTiming = .windows, typeBoot: Bool, send: @escaping @Sendable (WindowsInstall.Step) async throws -> Void = { _ in },
        isRunning: @escaping @Sendable () async -> Bool = { true }, poll: @escaping @Sendable () async -> WindowsInstall.PollResult,
        log: @escaping @Sendable (String) -> Void = { _ in }
    ) -> Task<WindowsInstall.Outcome, Never> {
        let started = started ?? clock.date
        return Task {
            await WindowsInstall.watch(started: started, timing: timing, typeBoot: typeBoot, clock: clock, send: send, isRunning: isRunning, poll: poll, log: log)
        }
    }

    @Test(.timeLimit(.minutes(1))) func aFirstStartTypesTheBootLineAndFinishesWhenTheGuestIsDone() async {
        let r = Recorder(), clock = ManualClock()
        let start = clock.now
        let watch = watching(clock, typeBoot: true, send: { r.add($0) }, poll: { r.poll() >= 3 ? .finished : .pending })
        await clock.runSleeps(4)  // the boot delay, the CD key delay, then two polls
        #expect(await watch.value == .finished)
        #expect(r.steps == [.type(#"fs0:\efi\boot\bootaa64.efi"#), .key("enter"), .key("space")])
        #expect(clock.now - start == .seconds(30) + .milliseconds(1500) + .seconds(4), "the boot delay and the CD key delay are waited out")
    }

    @Test(.timeLimit(.minutes(1))) func aReattachedInstallTypesNothing() async {
        let r = Recorder()
        let watch = watching(ManualClock(), typeBoot: false, send: { r.add($0) }, poll: { .finished })
        #expect(await watch.value == .finished && r.steps.isEmpty)
    }

    @Test(.timeLimit(.minutes(1))) func aFailureMarkerEndsTheWatchAtOnce() async {
        let r = Recorder(), clock = ManualClock()
        let watch = watching(clock, typeBoot: false, poll: { r.poll() >= 2 ? .failed("setup.ps1 failed at OpenSSH: DNS failed") : .pending })
        await clock.runSleeps(1)
        #expect(await watch.value == .failed("setup.ps1 failed at OpenSSH: DNS failed"))
        #expect(r.polls == 2)
    }

    @Test(.timeLimit(.minutes(1))) func theLimitRunsFromTheFirstStart() async {
        let clock = ManualClock()
        let watch = watching(clock, started: clock.date.addingTimeInterval(-3599), typeBoot: false, poll: { .pending })
        await clock.runSleeps(1)
        #expect(await watch.value == .timedOut)
        // 60 minutes after the first start, a daemon that restarted gives up at once.
        let late = watching(clock, started: clock.date.addingTimeInterval(-3601), typeBoot: false, poll: { .pending })
        #expect(await late.value == .timedOut)
    }

    @Test(.timeLimit(.minutes(1))) func aVMThatStopsEndsTheWatch() async {
        let r = Recorder(), clock = ManualClock()
        let watch = watching(clock, typeBoot: true, send: { r.add($0) }, isRunning: { r.poll() < 3 }, poll: { .pending })
        await clock.runSleeps(1)
        #expect(await watch.value == .stopped)
        #expect(r.steps == [.type(#"fs0:\efi\boot\bootaa64.efi"#)])
    }

    @Test(.timeLimit(.minutes(1))) func aTypingFailureIsLoggedAndTheWaitGoesOn() async {
        struct Boom: Error {}
        let logged = Recorder(), clock = ManualClock()
        let watch = watching(clock, typeBoot: true, send: { _ in throw Boom() }, poll: { .finished }, log: { _ in logged.add(.key("logged")) })
        await clock.runSleeps(1)
        #expect(await watch.value == .finished && logged.steps.count == 1)
    }

    @Test(.timeLimit(.minutes(1))) func aCancelledWatchEndsAtOnceWithoutPolling() async {
        let r = Recorder(), clock = ManualClock()
        let polling = watching(clock, typeBoot: false, send: { r.add($0) }, poll: { _ = r.poll(); return .pending }, log: { _ in r.add(.key("logged")) })
        await clock.sleepers(atLeast: 1)
        polling.cancel()
        #expect(await polling.value == .cancelled)
        #expect(r.polls == 1, "a cancelled watch polls no more")

        // Cancelled while waiting to type the boot line: no "typing failed" is logged.
        let typing = watching(clock, typeBoot: true, send: { r.add($0) }, poll: { .pending }, log: { _ in r.add(.key("logged")) })
        await clock.sleepers(atLeast: 1)
        typing.cancel()
        #expect(await typing.value == .cancelled)
        #expect(r.steps.isEmpty)
    }

    @Test func guestTextDecodingAndLogFormattingHandleBOMTailAndCaps() {
        #expect(WindowsInstall.decodeGuestText(Data([0xEF, 0xBB, 0xBF]) + Data("hello\r\nworld".utf8)) == "hello\r\nworld")
        var utf16 = Data([0xFF, 0xFE])
        for u in "hi\nthere".utf16 {
            var le = u.littleEndian
            utf16.append(Data(bytes: &le, count: 2))
        }
        #expect(WindowsInstall.decodeGuestText(utf16) == "hi\nthere")
        #expect(WindowsInstall.decodeGuestText(Data("partial\nsecond\nthird".utf8), dropPartialFirstLine: true) == "second\nthird")

        let manyLines = (1...25).map { "line \($0)" }.joined(separator: "\r\n") + "\r\n\r\n"
        let tail = WindowsInstall.logTail(manyLines)
        #expect(tail?.hasPrefix("line 6\n") == true && tail?.hasSuffix("\nline 25") == true)
        #expect(WindowsInstall.logTail("   \r\n  ") == nil)

        let longText = (1...30).map { "line \($0): " + String(repeating: "x", count: 120) }.joined(separator: "\n")
        let capped = WindowsInstall.logTail(longText, maxLines: 30, maxChars: 500)
        #expect((capped?.count ?? 0) <= 500 && capped?.contains("line 30:") == true && capped?.hasPrefix("line ") == true)

        let formatted = WindowsInstall.formatSetupFailure(marker: "  OpenSSH: remote name could not be resolved \n", logTail: "step 1\nstep 2\n")
        #expect(formatted == "setup.ps1 failed at OpenSSH: remote name could not be resolved\n  C:\\glov-setup.log (tail):\n    step 1\n    step 2")
        #expect(WindowsInstall.formatSetupFailure(marker: nil, logTail: nil) == "setup.ps1 failed")
        #expect(WindowsInstall.formatTimeoutFailure(minutes: 60, logTail: "still downloading") == "the Guest Service and setup.ps1 were not done within 60 minutes\n  C:\\glov-setup.log (tail):\n    still downloading")
    }

    @Test func editionsHaveOneCheck() throws {
        #expect(try WindowsAssets.edition("core") == "Core" && WindowsAssets.edition("PROFESSIONAL") == "Professional")
        #expect(throws: ProvisionError.self) { try WindowsAssets.edition("Education") }
        #expect(WindowsProvisioner(name: "w", iso: "", virtio: "", guestServiceBinary: "", firmwareCode: "").diskSize == 200 << 30)
    }

    @Test(.timeLimit(.minutes(1))) func guestServiceReadyWaitsForTheInstallAndFailsWithIt() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        var config = try f.home.loadConfig("win11")
        config.install = .init(drives: [], started: Date())
        try f.home.update("win11") { [c = config] config in config = c }
        // The Guest Service answers, but setup.ps1 is not done.
        let pending = await f.failure(Method.vmWait, ["vm": "win11", "state": "guest-ready", "timeout": .double(0.3)])
        #expect(pending?.message.contains("timed out waiting for the Windows install") == true, "\(pending?.message ?? "no error")")

        // It finishes while a wait is under way: the wait returns.
        let waiting = Task { try await f.client.call(Method.vmWait, Params.Wait(vm: "win11", state: "guest-ready", timeout: 10), as: Results.VMInfo.self) }
        try await Task.sleep(for: .milliseconds(300))
        try f.home.update("win11") { [c = config.finishingInstall()] config in config = c }
        #expect(try await waiting.value.agent?.state == "ready")

        // A failed install fails the wait at once.
        config.install?.failure = "the VM stopped before the install finished"
        try f.home.update("win11") { [c = config] config in config = c }
        let start = ContinuousClock.now
        let failed = await f.failure(Method.vmWait, ["vm": "win11", "state": "guest-ready", "timeout": 30])
        #expect(failed?.message.contains("failed: the VM stopped") == true && ContinuousClock.now - start < .seconds(25))
    }

    @Test(.timeLimit(.minutes(1))) func aGuestFailureMarkerAndTimeoutSurfaceSetupLogTail() async throws {
        var timing = fast
        timing.timeout = .seconds(60)
        let f = try await GuestServiceFixture(installTiming: timing, engines: attaching(pid: 4321))
        defer { f.cleanup() }
        let unattend = f.config.secretsDirectory + "/unattend.cdr"
        try FileManager.default.createDirectory(atPath: f.config.secretsDirectory, withIntermediateDirectories: true)
        FileManager.default.createFile(atPath: unattend, contents: Data("secret".utf8))
        try f.home.update("win11") { $0.install = .init(drives: [unattend], started: Date()) }

        f.fake.files[WindowsAssets.setupLogPath] = Data("Installing OpenSSH\r\nThe remote name could not be resolved: 'github.com'\r\n".utf8)
        f.fake.files[WindowsAssets.setupFailedMarker] = Data("OpenSSH: The remote name could not be resolved: 'github.com'".utf8)

        // Attached first: that replaces the fixture's Guest Service channel, and a wait in between says the VM is not running.
        #expect(await f.dispatcher.attachRunning() == ["win11"])
        let waiting = Task { await f.failure(Method.vmWait, ["vm": "win11", "state": "guest-ready", "timeout": 30]) }
        await f.dispatcher.installEndedForTesting("win11")

        let status = try await f.client.call(Method.vmStatus, Params.VM(vm: "win11"), as: Results.VMInfo.self)
        #expect(status.state == "install-failed" && status.pid == 4321)
        #expect(status.installFailure?.contains("setup.ps1 failed at OpenSSH: The remote name could not be resolved") == true)
        #expect(status.installFailure?.contains("C:\\glov-setup.log (tail):") == true)
        #expect(status.installFailure?.contains("The remote name could not be resolved: 'github.com'") == true)
        #expect(!FileManager.default.fileExists(atPath: unattend))
        let waitErr = await waiting.value
        #expect(waitErr?.message.contains("setup.ps1 failed at OpenSSH") == true, "\(waitErr?.message ?? "no error")")

        // Timeout while the Guest Service is ready still captures the tail of C:\glov-setup.log.
        var short = fast
        short.timeout = .seconds(5)  // time for the Guest Service to answer; vm.json keeps whole seconds
        let t = try await GuestServiceFixture(installTiming: short, engines: attaching(pid: 4322))
        defer { t.cleanup() }
        try t.home.update("win11") { $0.install = .init(drives: [], started: Date()) }
        t.fake.files[WindowsAssets.setupLogPath] = Data("Downloading Win32-OpenSSH...\n".utf8)
        #expect(await t.dispatcher.attachRunning() == ["win11"])
        await t.dispatcher.installEndedForTesting("win11")
        let timedOut = try await t.client.call(Method.vmStatus, Params.VM(vm: "win11"), as: Results.VMInfo.self)
        #expect(timedOut.state == "install-failed")
        #expect(timedOut.installFailure?.contains("not done within") == true)
        #expect(timedOut.installFailure?.contains("Downloading Win32-OpenSSH...") == true)
    }

    @Test func progressNamesThePhaseFromTheStartAndTheGuestService() {
        let start = Date(timeIntervalSince1970: 0), t = InstallTiming.windows
        func phase(_ s: Double, ready: Bool = false) -> String {
            WindowsInstall.progress(started: start, now: start + s, timing: t, guestReady: ready).phase
        }
        #expect(phase(10) == "booting the installer" && phase(31) == "booting the installer")
        #expect(phase(33) == "Windows Setup" && phase(600) == "Windows Setup")
        #expect(phase(600, ready: true) == "first sign-in and setup script")
        let p = WindowsInstall.progress(started: start, now: start + 125.7, timing: t, guestReady: false)
        #expect(p.elapsedSeconds == 125 && p.limitSeconds == 3600 && !p.overdue)
        #expect(WindowsInstall.progress(started: start, now: start + 901, timing: t, guestReady: false).overdue)
        #expect(WindowsInstall.progress(started: start + 5, now: start, timing: t, guestReady: false).elapsedSeconds == 0, "a clock step back")
    }

    @Test func stateAndRefusalFollowTheInstall() {
        let started = Date()
        #expect(WindowsInstall.state(running: true, install: nil) == "running")
        #expect(WindowsInstall.state(running: false, install: nil) == "stopped")
        #expect(WindowsInstall.state(running: false, install: .init(drives: [])) == "stopped")
        #expect(WindowsInstall.state(running: true, install: .init(drives: [], started: started)) == "installing")
        #expect(WindowsInstall.state(running: false, install: .init(drives: [], started: started)) == "install-failed")
        #expect(WindowsInstall.state(running: true, install: .init(drives: [], started: started, failure: "x")) == "install-failed")

        #expect(WindowsInstall.refusal("w", nil) == nil)
        #expect(WindowsInstall.refusal("w", .init(drives: [])) == nil)
        let interrupted = WindowsInstall.refusal("w", .init(drives: [], started: started))
        #expect(interrupted?.contains("was interrupted") == true && interrupted?.contains("glov vm delete w") == true)
        #expect(WindowsInstall.refusal("w", .init(drives: [], started: started, failure: "timed out"))?.contains("failed: timed out") == true)
    }
}

let qemuFirmware: String? = {
    guard (try? VirtualMachine.find("qemu-system-aarch64")) != nil else { return nil }
    return ["/opt/homebrew/share/qemu", "/usr/local/share/qemu"].map { $0 + "/edk2-aarch64-code.fd" }
        .first { FileManager.default.fileExists(atPath: $0) }
}()

/// The daemon side of an install under real QEMU, booting EDK2 with stand-in install drives. No Guest Service runs in the
/// UEFI shell, so the test says when the guest is done.
@Suite struct WindowsInstallQEMUTests {
    private func makeVM(_ home: GlovHome, _ name: String, code: String) throws -> VMConfig {
        let dir = home.directory(of: name)
        try FileManager.default.createDirectory(atPath: dir + "/secrets", withIntermediateDirectories: true)
        let drives = [home.path + "/win.iso", home.path + "/virtio.iso", dir + "/secrets/unattend.cdr"]
        for d in drives where !FileManager.default.fileExists(atPath: d) { FileManager.default.createFile(atPath: d, contents: Data(count: 1 << 20)) }
        FileManager.default.createFile(atPath: home.path + "/mine.img", contents: Data(count: 1 << 20))
        try home.create(VMConfig(
            name: name, directory: dir, cpus: 1, memory: "512M", firmwareCode: code, tpm: false, network: true,
            extraDrives: [.init(path: drives[0], cdrom: true, bootIndex: 1), .init(path: drives[1], cdrom: true),
                .init(path: drives[2], removable: true), .init(path: home.path + "/mine.img")],
            install: .init(drives: drives)))
        return try home.loadConfig(name)
    }

    @Test(.enabled(if: qemuFirmware != nil, "qemu-system-aarch64 and the EDK2 firmware are required"), .timeLimit(.minutes(2)))
    func anInstallFinishesUnpluggingItsDrivesOrFailsAndIsNotResumed() async throws {
        let code = try #require(qemuFirmware)
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        // Each VM has its own daemon: the one that finishes gets a limit a loaded test host cannot hit.
        var patient = fast
        patient.timeout = .seconds(60)
        let launched = LaunchedQEMU(home: home)
        let done = Recorder()
        let finishing = Dispatcher(
            home: home, installTiming: patient, engines: [.qemu: launched, .vz: FixtureEngine()], installCheck: { _ in done.poll() >= 10 ? .finished : .pending })
        var quick = fast
        quick.timeout = .seconds(2)
        let failing = Dispatcher(home: home, installTiming: quick, installCheck: { _ in .pending })
        func call<T: Decodable>(_ method: String, _ params: JSONValue, as: T.Type) async throws -> T {
            let dispatcher = params["vm"] == "ok" ? finishing : failing
            let r = await dispatcher.handle(RPCRequest(id: 1, method: method, params: params))
            if let e = r.error { throw e }
            return try #require(r.result).decode(T.self)
        }
        func stopAll() async {
            for (d, n) in [(finishing, "ok"), (failing, "slow")] { _ = await d.handle(RPCRequest(id: 1, method: Method.vmStop, params: ["vm": .string(n), "force": true])) }
        }

        // Finishes: drives unplugged live, gone from vm.json, the secret one deleted, the user's drive kept.
        let ok = try makeVM(home, "ok", code: code)
        defer { Task { await stopAll() } }
        let started = try await call(Method.vmStart, ["vm": "ok"], as: Results.VMInfo.self)
        #expect(started.state == "installing")
        #expect(try home.loadConfig("ok").install?.started != nil)
        await finishing.installEndedForTesting("ok")
        let after = try home.loadConfig("ok")
        #expect(after.install == nil && after.extraDrives == [.init(path: home.path + "/mine.img")])
        #expect(!FileManager.default.fileExists(atPath: ok.directory + "/secrets/unattend.cdr"))
        #expect(FileManager.default.fileExists(atPath: home.path + "/win.iso"), "shared media are never deleted")
        #expect(try await call(Method.vmStatus, ["vm": "ok"], as: Results.VMInfo.self).state == "running")
        let vm = try #require(launched.machine(of: "ok"))
        guard case .array(let block) = try await vm.qmpClient().execute("query-block") else { Issue.record("query-block"); return }
        let devices = block.compactMap { b -> String? in if case .string(let d)? = b["device"] { d } else { nil } }
        #expect(!devices.contains("extra0") && !devices.contains("extra1") && !devices.contains("extra2") && devices.contains("extra3"), "\(devices)")

        // Fails: the limit passes without the guest being done; the VM keeps running for a look, and no start resumes it.
        _ = try makeVM(home, "slow", code: code)
        _ = try await call(Method.vmStart, ["vm": "slow"], as: Results.VMInfo.self)
        await failing.installEndedForTesting("slow")
        let failed = try await call(Method.vmStatus, ["vm": "slow"], as: Results.VMInfo.self)
        #expect(failed.state == "install-failed" && failed.pid != nil)
        #expect(failed.installFailure?.contains("not done within") == true)
        #expect(!FileManager.default.fileExists(atPath: home.directory(of: "slow") + "/secrets/unattend.cdr"), "a failed install keeps no password")
        #expect(FileManager.default.fileExists(atPath: home.path + "/win.iso"))
        await #expect(throws: RPCError.self) { try await call(Method.vmWait, ["vm": "slow", "state": "guest-ready", "timeout": 5], as: Results.VMInfo.self) }
        _ = try await call(Method.vmStop, ["vm": "slow", "force": true], as: Results.VMInfo.self)
        do {
            _ = try await call(Method.vmStart, ["vm": "slow"], as: Results.VMInfo.self)
            Issue.record("a failed install must not start again")
        } catch let e as RPCError { #expect(e.message.contains("not resumed")) }
        await stopAll()
    }
}

@Suite struct VMInfoCodingTests {
    /// `VMInfo` spells out its `CodingKeys`, so a field left out of them is silently dropped on the way to the CLI.
    @Test func everyFieldSurvivesTheWire() throws {
        var info = Results.VMInfo(name: "w", state: "installing", pid: 1, agent: .init(state: "ready"), engine: "qemu", installFailure: "x")
        info.os = "windows"
        info.install = .init(phase: "Windows Setup", elapsedSeconds: 1, limitSeconds: 2)
        info.warning = "low memory"
        info.egress = .init(open: true, allowed: 3)
        info.ssh = .init(port: 2222, keyPath: "/k")
        info.forwards = [.init(host: 8080, guest: 80)]
        info.dns = ["1.1.1.1"]
        info.records = .init(path: "/r", files: 1, bytes: 2)
        info.display = "virtio-gpu"
        info.screenFits = true
        let unset = Mirror(reflecting: info).children.filter { "\($0.value)" == "nil" }.map { $0.label ?? "?" }
        #expect(unset.isEmpty, "set the new fields here too: \(unset)")
        #expect(try JSONDecoder().decode(Results.VMInfo.self, from: JSONEncoder().encode(info)) == info)
    }
}

/// The real QEMU engine, keeping each machine it starts so a test can ask QEMU itself.
private struct LaunchedQEMU: VMEngine {
    let qemu: QEMUEngine
    private let machines = Machines()
    init(home: GlovHome) { qemu = QEMUEngine(home: home, secrets: SecretBroker(home: home, values: MemoryValues())) }
    func machine(of name: String) -> VirtualMachine? { machines.get(name) }

    var runsInDaemon: Bool { qemu.runsInDaemon }
    var reboot: RebootStrategy { qemu.reboot }
    var guestOS: String { qemu.guestOS }
    func refusal(_ feature: EngineFeature, vm name: String) -> (any Error)? { qemu.refusal(feature, vm: name) }
    func guestChannel(_ config: VMConfig, machine: (any Machine)?) -> GuestChannel? { qemu.guestChannel(config, machine: machine) }
    func process(of machine: any Machine) async -> (pid: Int32?, problem: String?) { await qemu.process(of: machine) }
    func start(_ config: VMConfig, loadSnapshot: String?) async throws -> Launch {
        let launch = try await qemu.start(config, loadSnapshot: loadSnapshot)
        machines.set(config.name, launch.machine as? VirtualMachine)
        return launch
    }
    func reattach(_ config: VMConfig) async throws -> (any Machine)? { try await qemu.reattach(config) }
    func listSnapshots(_ config: VMConfig, running: (any Machine)?) async throws -> [SnapshotInfo] { try await qemu.listSnapshots(config, running: running) }
    func createSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws {
        try await qemu.createSnapshot(snapshot, of: config, running: running)
    }
    func deleteSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws {
        try await qemu.deleteSnapshot(snapshot, of: config, running: running)
    }
    func revertSnapshot(
        _ snapshot: String, of config: VMConfig, running: (any Machine)?, checkStart: @Sendable () throws -> Void,
        restoreEgress: @Sendable (VMConfig.Egress) throws -> Void
    ) async throws -> SnapshotRevert {
        try await qemu.revertSnapshot(snapshot, of: config, running: running, checkStart: checkStart, restoreEgress: restoreEgress)
    }

    private final class Machines: @unchecked Sendable {
        private let lock = NSLock()
        private var byName: [String: VirtualMachine] = [:]
        func get(_ name: String) -> VirtualMachine? { lock.withLock { byName[name] } }
        func set(_ name: String, _ vm: VirtualMachine?) { lock.withLock { byName[name] = vm } }
    }
}

@Suite struct FinishedInstallTests {
    @Test(.timeLimit(.minutes(1)))
    func finishingAnInstallRunsTheWindowsSetupAtOnce() async throws {
        let f = try await GuestServiceFixture(engines: attaching { FixtureMachine(config: $0) })
        defer { f.cleanup() }
        let marker = CompletedGuestWork.passwordNeverExpires.path(in: f.config.directory)
        try FileManager.default.removeItem(atPath: marker)
        _ = try f.home.update("win11") { $0.install = .init(drives: [], started: Date()) }
        f.fake.files[WindowsAssets.setupDoneMarker] = Data()

        _ = await f.dispatcher.attachRunning()
        await f.dispatcher.installEndedForTesting("win11")
        #expect(try f.home.loadConfig("win11").install == nil)
        for _ in 0..<200 where !FileManager.default.fileExists(atPath: marker) { try await Task.sleep(for: .milliseconds(50)) }
        #expect(FileManager.default.fileExists(atPath: marker), "no restart needed for the password to stop expiring")
        #expect(f.fake.requests("exec.start").contains { "\($0)".contains("PasswordNeverExpires") })
    }

    /// A daemon that starts before the boot line was typed has to know.
    @Test func vmJSONKeepsThatTheBootLineIsToBeTyped() throws {
        var install = VMConfig.Install(drives: ["/a.iso"], started: Date(timeIntervalSince1970: 1_800_000_000))
        #expect(try JSONDecoder().decode(VMConfig.Install.self, from: JSONEncoder().encode(install)) == install)
        install.awaitsBoot = true
        #expect(try JSONDecoder().decode(VMConfig.Install.self, from: JSONEncoder().encode(install)) == install)
    }

    /// The end of an install waits for the VM's lock, and by then the VM can be another one of the same name.
    @Test(.timeLimit(.minutes(1)))
    func theEndOfAnInstallLeavesALaterVMOfTheNameAlone() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        try Data(count: 4096).write(to: URL(fileURLWithPath: home.path + "/code.fd"))
        @Sendable func create() throws {
            try home.create(VMConfig(
                name: "w", directory: home.directory(of: "w"), firmwareCode: home.path + "/code.fd", tpm: false,
                install: .init(drives: [], started: Date()), uuid: UUID().uuidString))
        }
        try create()
        let machine = FixtureMachine(config: try home.loadConfig("w")), engine = FixtureEngine(running: { _ in machine })
        let vm = VMRuntime(name: "w", host: .init(
            home: home, engine: { _ in engine }, guestServiceDirectory: home.path, clock: SystemClock(), desiredState: { _ in .init() }))
        let install = WindowsInstallRun(vm: vm, home: home, timing: fast, clock: SystemClock(), check: { _ in .pending }) { _ in }
        try await vm.exclusive {
            await install.follow(try #require(try await vm.reattach()))
            await machine.stop(timeout: .zero)
            try await Task.sleep(for: .milliseconds(200))  // the watch sees the end, and waits for the lock
            #expect(try home.loadConfig("w").install?.failure == nil)
            try FileManager.default.removeItem(atPath: home.directory(of: "w"))
            try create()
        }
        await install.ended()
        #expect(try home.loadConfig("w").install?.failure == nil)
    }
}
