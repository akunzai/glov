import Foundation
import GlovCore
import Testing

@testable import GlovDaemonAPI
@testable import glov

/// A Mac without launchd: glovd's files and plist are real files under a temporary home, and `launchctl` starts
/// whichever glovd is installed there, which answers unless its build is in `broken`.
final class FakeMac: @unchecked Sendable {
    let home: GlovHome
    private let lock = NSLock()
    private var _running: String?
    private var _vms: [String: Results.VMInfo] = [:]
    private var _calls: [String] = []
    /// Builds of glovd that never listen, ones that listen and die at once, and ones launchctl refuses to start.
    var broken: Set<String> = [], crashing: Set<String> = [], refused: Set<String> = []
    /// Builds that listen but answer only after so many milliseconds, as one attaching to its VMs does.
    var slow: [String: Int] = [:]
    /// Called between the steps of an install, where a kill could end it.
    var betweenSteps: @Sendable () -> Void = {}
    private var _log = ""
    /// VMs that fail to start again, or that a reload loses.
    var failsToStart: Set<String> = [], lost: Set<String> = []
    var failsToStop: Set<String> = []
    var failsToCopy = false
    /// Instead of what `install` picks.
    var answerTimeout: Duration?

    init() throws { home = GlovHome(path: try shortTempDir()) }

    /// What is left of `killed`, at a moment its files were copied to `path`: they, and no glovd that runs.
    init(leftBy path: String) { home = GlovHome(path: path) }

    var log: String { lock.withLock { _log } }
    func cleanup() { try? FileManager.default.removeItem(atPath: home.path) }

    var plistPath: String { home.path + "/agents/glovd.plist" }
    var running: String? { lock.withLock { _running } }
    var calls: [String] { lock.withLock { _calls } }
    var plist: String? { FileManager.default.contents(atPath: plistPath).map { String(decoding: $0, as: UTF8.self) } }
    var installed: String? { try? String(contentsOfFile: home.path + "/bin/glovd", encoding: .utf8) }
    func state(_ vm: String) -> String? { lock.withLock { _vms[vm]?.state } }

    /// The installed glovd runs, as after a login.
    func starts() { lock.withLock { _running = installed } }

    /// A glovd that is installed and runs these VMs.
    func runs(_ build: String, vms: [(String, engine: String)] = []) throws {
        try copy(build)
        try FileManager.default.createDirectory(atPath: home.path + "/agents", withIntermediateDirectories: true)
        try Data("plist of \(build)".utf8).write(to: URL(fileURLWithPath: plistPath))
        lock.withLock {
            _running = build
            for (name, engine) in vms { _vms[name] = .init(name: name, state: "running", agent: .init(state: "ready", busy: []), engine: engine) }
        }
    }

    func copy(_ build: String) throws {
        let bin = home.path + "/bin", fm = FileManager.default
        try fm.createDirectory(atPath: bin, withIntermediateDirectories: true)
        let guests = bin + "/guest-services"
        try? fm.removeItem(atPath: guests)
        betweenSteps()
        try fm.createDirectory(atPath: guests, withIntermediateDirectories: true)
        try Data(build.utf8).write(to: URL(fileURLWithPath: guests + "/guest"))
        for name in ["glov-image", "glovd"] {
            betweenSteps()
            try Data(build.utf8).write(to: URL(fileURLWithPath: bin + "/" + name), options: .atomic)
        }
    }

    /// The build of every installed file and what else is in bin, such as "old old old".
    var files: String {
        let bin = home.path + "/bin/"
        let builds = ["glovd", "glov-image", "guest-services/guest"].map { (try? String(contentsOfFile: bin + $0, encoding: .utf8)) ?? "-" }
        let others = ((try? FileManager.default.contentsOfDirectory(atPath: bin)) ?? []).filter { !["glovd", "glov-image", "guest-services"].contains($0) }
        return (builds + others.sorted()).joined(separator: " ")
    }

    private func launchctl(_ arguments: [String]) -> (status: Int32, output: String) {
        lock.withLock {
            _calls.append(arguments[0])
            if arguments[0] == "bootout" {
                _running = nil
                for name in _vms.keys where _vms[name]?.engine == "vz" || lost.contains(name) { _vms[name]?.state = "stopped" }
                return (0, "")
            }
            guard let build = installed, !refused.contains(build) else { return (5, "Bootstrap failed: 5: Input/output error") }
            _running = build
            return (0, "")
        }
    }

    private func rpc(_ method: String, _ params: JSONValue) async throws -> JSONValue {
        if let build = running, let delay = slow[build] {
            let ready = ContinuousClock.now + .milliseconds(delay)
            while ContinuousClock.now < ready {
                try await Task.sleep(for: .milliseconds(5))
                if running != build { throw DaemonClientError.closed }
            }
            slow[build] = nil
        }
        if let build = running, crashing.contains(build) {
            try await Task.sleep(for: .milliseconds(20))
            throw DaemonClientError.closed
        }
        return try lock.withLock {
            guard let running = _running, !broken.contains(running) else { throw DaemonClientError.notRunning(socketPath: home.socketPath) }
            _calls.append(method)
            let vm = try? params.decode(Params.VM.self).vm
            switch method {
            case Method.vmList: return try JSONValue(encoding: Results.List(vms: _vms.values.sorted { $0.name < $1.name }))
            case Method.vmStop:
                if failsToStop.contains(vm!) { throw RPCError(code: RPCError.failed, message: "VM is not running") }
                _vms[vm!]?.state = "stopped"
            case Method.vmStart:
                if failsToStart.contains(vm!) { throw RPCError(code: RPCError.failed, message: "no disk") }
                _vms[vm!]?.state = "running"
            case Method.guestServiceCheck: return try JSONValue(encoding: Results.GuestServiceCheck(state: "up-to-date"))
            default: break
            }
            return .null
        }
    }

    /// Runs the install; the user answers `answer` when asked, and there is no terminal when it is nil.
    func install(_ build: String, _ options: DaemonInstall.Options = .init(), answer: String? = "y") async -> DaemonInstall.Result {
        var install = DaemonInstall(
            home: home, plistPath: plistPath, reload: DaemonReload(
                rpc: { try await self.rpc($0, $1) }, log: { line in self.lock.withLock { self._log += line + "\n" } }),
            launchctl: { self.launchctl($0) },
            copyFiles: {
                try self.copy(build)
                if self.failsToCopy { throw ProvisionError("disk full") }
            })
        // Short only where the install waits it out: a busy machine may take seconds for an answer that comes.
        let waitsItOut = [build, running].contains { $0.map { broken.contains($0) || crashing.contains($0) || slow[$0, default: 0] >= 60_000 } ?? false }
        install.answerTimeout = answerTimeout ?? (waitsItOut ? .seconds(2) : .seconds(30))
        install.patience = waitsItOut ? .seconds(4) : .seconds(60)
        install.betweenSteps = betweenSteps
        install.retryDelay = .milliseconds(1)
        return await install.run(options, ask: answer.map { answer in { _ in answer } })
    }
}

@Suite struct DaemonInstallTests {
    private func failure(_ result: DaemonInstall.Result) -> String {
        if case .failed(let message) = result { return message }
        Issue.record("not a failure: \(result)")
        return ""
    }

    @Test func aFirstInstallLoadsGlovd() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        let result = await mac.install("new", answer: nil)
        #expect(result == .installed(nil) && result.verdict.rawValue == 0)
        #expect(mac.running == "new")
        #expect(mac.plist?.contains(mac.home.path + "/bin/glovd") == true)
    }

    @Test func aFirstGlovdThatNeverAnswersIsNotInstalled() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        mac.broken = ["new"]
        let result = await mac.install("new")
        #expect(result.verdict.rawValue == 1)
        let message = failure(result)
        #expect(message.contains("does not run") && message.contains(mac.home.logPath) && message.contains("glov host install"), "\(message)")
        // Not left to be started again and again.
        #expect(mac.running == nil && mac.installed == nil && mac.plist == nil)
    }

    /// GLOV_HOME named another home before: its glovd runs again.
    @Test func aFailedInstallLoadsTheLaunchAgentOfAnotherHomeAgain() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        mac.broken = ["new"]
        try FileManager.default.createDirectory(atPath: mac.home.path + "/agents", withIntermediateDirectories: true)
        try Data("plist of another home".utf8).write(to: URL(fileURLWithPath: mac.plistPath))
        #expect(await mac.install("new").verdict == .failed)
        #expect(mac.plist == "plist of another home" && mac.calls.last == "bootstrap")
    }

    @Test func aReloadBringsTheVMsBack() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz"), ("win", "qemu")])
        let result = await mac.install("new")
        #expect(result == .installed([.init(vm: "lin", step: "stop", result: "stopped"), .init(vm: "lin", step: "start", result: "ready")]))
        #expect(result.verdict.rawValue == 0)
        #expect(mac.running == "new" && mac.state("lin") == "running" && mac.state("win") == "running")
        #expect(try FileManager.default.contentsOfDirectory(atPath: mac.home.path + "/bin").sorted() == ["glov-image", "glovd", "guest-services"])
    }

    @Test(arguments: ["lin", "win"]) func aVMThatDoesNotComeBackIsNamed(_ vm: String) async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz"), ("win", "qemu")])
        mac.failsToStart = [vm]
        mac.lost = [vm]
        let result = await mac.install("new")
        #expect(result.verdict.rawValue == 3)
        #expect(mac.running == "new")
        guard case .installed(let outcomes?) = result else { Issue.record("\(result)"); return }
        #expect(outcomes.filter(\.failed).map(\.vm) == [vm])
    }

    @Test func vmsLeftStoppedOnRequestAreNotMissing() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz")])
        #expect(await mac.install("new", .init(yes: true, noRestart: true), answer: nil).verdict == .ready)
        #expect(mac.state("lin") == "stopped")
    }

    @Test func decliningChangesNothing() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz")])
        let declined = await mac.install("new", answer: "n")
        #expect(declined == .declined && declined.verdict.rawValue == 1)
        let refused = await mac.install("new", answer: nil)
        #expect(failure(refused).contains("--yes") && refused.verdict.rawValue == 1)
        #expect(mac.running == "old" && mac.installed == "old" && mac.state("lin") == "running")
    }

    @Test func aFailedCopyLeavesGlovdAndItsVMsRunning() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz")])
        mac.failsToCopy = true
        let result = await mac.install("new")
        #expect(failure(result).contains("disk full"))
        #expect(mac.running == "old" && mac.files == "old old old" && mac.plist == "plist of old")
        #expect(!mac.calls.contains(Method.vmStop) && !mac.calls.contains("bootout"))
    }

    /// install.sh of releases that need it tells a replaced glovd by its modification time.
    @Test(arguments: [true, false]) func aGlovdThatDoesNotRunGivesWayToThePreviousOne(_ starts: Bool) async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz")])
        let glovd = mac.home.path + "/bin/glovd"
        func modified() throws -> Date? { try FileManager.default.attributesOfItem(atPath: glovd)[.modificationDate] as? Date }
        let before = try modified()
        if starts { mac.broken = ["new"] } else { mac.refused = ["new"] }
        let result = await mac.install("new")
        #expect(result.verdict.rawValue == 1)
        let message = failure(result)
        #expect(message.contains(starts ? "does not run" : "Bootstrap failed") && message.contains("previous glovd"), "\(message)")
        #expect(mac.running == "old" && mac.files == "old old old" && mac.plist == "plist of old" && mac.state("lin") == "running")
        #expect(try modified() == before)
        #expect(try FileManager.default.contentsOfDirectory(atPath: mac.home.path + "/bin").sorted() == ["glov-image", "glovd", "guest-services"])
    }

    @Test func aSlowGlovdIsWaitedForAndGetsItsVMsBack() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz")])
        mac.slow = ["new": 3_000]
        mac.answerTimeout = .seconds(2)
        #expect(await mac.install("new").verdict == .ready)
        #expect(mac.running == "new" && mac.state("lin") == "running")
        #expect(mac.log.contains("does not answer yet"), "\(mac.log)")
    }

    @Test func aGlovdThatStaysSilentIsLeftInPlace() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz")])
        mac.slow = ["new": 60_000]
        let result = await mac.install("new")
        #expect(result.verdict == .failed)
        let message = failure(result)
        #expect(message.contains(mac.home.logPath) && message.contains("glov vm start lin"), "\(message)")
        #expect(mac.running == "new" && mac.installed == "new")
    }

    @Test func aGlovdThatDiesInALoopGivesWay() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz")])
        mac.crashing = ["new"]
        #expect(await mac.install("new").verdict == .failed)
        #expect(mac.running == "old" && mac.files == "old old old" && mac.state("lin") == "running")
    }

    @Test func thePreviousGlovdIsWaitedForToo() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz")])
        mac.broken = ["new"]
        mac.betweenSteps = { mac.slow = ["old": 500] }
        // The impact is asked before the first step, so only the restored glovd is slow.
        #expect(await mac.install("new").verdict == .failed)
        #expect(mac.running == "old" && mac.state("lin") == "running")
    }

    @Test(arguments: [false, true]) func vmsThatStayStoppedAreNamedWithTheirCommand(_ loads: Bool) async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("a", "vz"), ("b", "vz")])
        mac.broken = ["new"]
        if loads { mac.failsToStart = ["b"] } else { mac.refused = ["old"] }
        let message = failure(await mac.install("new"))
        #expect(message.contains("glov vm start b") && message.contains("glov vm start a") == !loads, "\(message)")
        #expect(loads || message.contains("Bootstrap failed"), "\(message)")
    }

    @Test func aVMThatWasOffWhenItWasToBeStoppedButStartsIsBack() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz")])
        mac.failsToStop = ["lin"]
        #expect(await mac.install("new").verdict == .ready)
        #expect(mac.state("lin") == "running")
    }

    /// Kills an install that would be rolled back at every step, and runs a second one that fails too: whatever the first
    /// left, the glovd that worked is the one that comes back.
    @Test(arguments: [true, false]) func aKilledInstallNeverCostsTheGlovdThatWorked(_ installedBefore: Bool) async throws {
        let mac = try FakeMac(), left = try shortTempDir()
        defer { mac.cleanup(); try? FileManager.default.removeItem(atPath: left) }
        if installedBefore { try mac.runs("old") }
        mac.broken = ["bad"]
        let kills = Box("")
        mac.betweenSteps = {
            let path = left + "/\(kills.value.count)"
            do { try FileManager.default.copyItem(atPath: mac.home.path, toPath: path) } catch { Issue.record("\(error)") }
            kills.value += "x"
        }
        #expect(await mac.install("bad").verdict == .failed)
        #expect(kills.value.count > 10)
        for kill in 0..<kills.value.count {
            let again = FakeMac(leftBy: left + "/\(kill)")
            again.broken = ["worse"]
            again.answerTimeout = .milliseconds(200)
            #expect(await again.install("worse").verdict == .failed)
            #expect(again.files == (installedBefore ? "old old old" : "- - -"), "killed at step \(kill)")
            #expect(again.plist == (installedBefore ? "plist of old" : nil), "killed at step \(kill)")
            again.answerTimeout = nil
            #expect(await again.install("good").verdict == .ready)
            #expect(again.files == "good good good", "killed at step \(kill)")
        }
    }

    /// Killed while it waited for a glovd that then worked: that one is what a later install goes back to.
    @Test func aGlovdThatCameUpAfterAKillIsThePreviousOne() async throws {
        let mac = try FakeMac(), left = try shortTempDir()
        defer { mac.cleanup(); try? FileManager.default.removeItem(atPath: left) }
        try mac.runs("old")
        mac.slow = ["new": 100]
        mac.betweenSteps = {
            guard mac.running == "new" else { return }
            try? FileManager.default.copyItem(atPath: mac.home.path, toPath: left + "/killed")
        }
        #expect(await mac.install("new").verdict == .ready)
        let again = FakeMac(leftBy: left + "/killed")
        #expect(again.files == "new new new .previous")
        again.broken = ["worse"]
        again.starts()
        #expect(await again.install("worse").verdict == .failed)
        #expect(again.files == "new new new" && again.running == "new")
    }

    @Test func aSecondInstallAtOnceIsRefusedAndHarmsNothing() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz")])
        mac.slow = ["new": 300]
        async let first = mac.install("new")
        await eventually { mac.running == "new" }
        let second = await mac.install("other")
        #expect(failure(second).contains("another glov host install"))
        #expect(await first.verdict == .ready)
        #expect(mac.files == "new new new" && mac.plist?.contains("bin/glovd") == true)
    }

    /// As when an install of a release without the lock ran beside this one.
    @Test func withoutThePreviousFilesNothingIsRemoved() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old")
        mac.broken = ["new"]
        mac.betweenSteps = {
            if mac.running == "new" { try? FileManager.default.removeItem(atPath: mac.home.path + "/bin/.previous") }
        }
        #expect(failure(await mac.install("new")).contains("could not be put back"))
        #expect(mac.files == "new new new" && mac.plist != nil)
    }

    @Test func aProcessStartedDuringAnInstallDoesNotKeepTheLock() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let lock = try InstallLock(home: home)
        let child = Process()
        child.executableURL = URL(fileURLWithPath: "/bin/sleep")
        child.arguments = ["30"]
        try child.run()
        defer { child.terminate() }
        #expect(throws: ProvisionError.self) { try InstallLock(home: home) }
        lock.release()
        try InstallLock(home: home).release()
    }

    @Test func aSilentGlovdIsNotTakenForNone() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz")])
        mac.slow = ["old": 60_000]
        let start = ContinuousClock.now
        let message = failure(await mac.install("new", .init(yes: true), answer: nil))
        #expect(ContinuousClock.now - start < .seconds(30))
        #expect(message.contains(mac.home.logPath) && message.contains("glov host uninstall"), "\(message)")
        #expect(mac.log.contains("does not answer yet"))
        #expect(mac.running == "old" && mac.files == "old old old" && !mac.calls.contains("bootout"))
    }

    /// v2 was silent, worked later and was uninstalled; v3 fails.
    @Test func anUninstalledGlovdThatWorkedDoesNotBringBackTheOneBefore() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("v1")
        mac.slow = ["v2": 60_000]
        #expect(await mac.install("v2").verdict == .failed)
        DaemonInstall.forgetPrevious(home: mac.home)
        mac.broken = ["v2", "v3"]
        #expect(await mac.install("v3").verdict == .failed)
        #expect(mac.files == "v2 v2 v2")
    }
}

@Suite struct ConfirmTests {
    @Test func decliningEndsTheCommandWithExitCode1() throws {
        let declined = #expect(throws: (any Error).self) { try confirm(.init(linuxVMs: ["lin"]), verb: "upgrading", yes: false) { _ in "n" } }
        #expect((declined as? any RawRepresentable)?.rawValue as? Int32 == 1)
        #expect(throws: ProvisionError.self) { try confirm(.init(linuxVMs: ["lin"]), verb: "upgrading", yes: false, ask: nil) }
        try confirm(.init(linuxVMs: ["lin"]), verb: "upgrading", yes: true, ask: nil)
    }
}
