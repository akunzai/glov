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
    /// Builds of glovd that never answer, and ones launchctl refuses to start.
    var broken: Set<String> = [], refused: Set<String> = []
    /// VMs that fail to start again, or that a reload loses.
    var failsToStart: Set<String> = [], lost: Set<String> = []
    var failsToCopy = false

    init() throws { home = GlovHome(path: try shortTempDir()) }
    func cleanup() { try? FileManager.default.removeItem(atPath: home.path) }

    var plistPath: String { home.path + "/agents/glovd.plist" }
    var running: String? { lock.withLock { _running } }
    var calls: [String] { lock.withLock { _calls } }
    var plist: String? { FileManager.default.contents(atPath: plistPath).map { String(decoding: $0, as: UTF8.self) } }
    var installed: String? { try? String(contentsOfFile: home.path + "/bin/glovd", encoding: .utf8) }
    func state(_ vm: String) -> String? { lock.withLock { _vms[vm]?.state } }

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
        let bin = home.path + "/bin"
        try FileManager.default.createDirectory(atPath: bin, withIntermediateDirectories: true)
        try Data(build.utf8).write(to: URL(fileURLWithPath: bin + "/glovd"), options: .atomic)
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

    private func rpc(_ method: String, _ params: JSONValue) throws -> JSONValue {
        try lock.withLock {
            guard let running = _running, !broken.contains(running) else { throw DaemonClientError.notRunning(socketPath: home.socketPath) }
            _calls.append(method)
            let vm = try? params.decode(Params.VM.self).vm
            switch method {
            case Method.vmList: return try JSONValue(encoding: Results.List(vms: _vms.values.sorted { $0.name < $1.name }))
            case Method.vmStop: _vms[vm!]?.state = "stopped"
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
            home: home, plistPath: plistPath, reload: DaemonReload(rpc: { try self.rpc($0, $1) }, log: { _ in }),
            launchctl: { self.launchctl($0) },
            copyFiles: {
                try self.copy(build)
                if self.failsToCopy { throw ProvisionError("disk full") }
            })
        install.answerTimeout = .milliseconds(300)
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
        #expect(message.contains("did not answer") && message.contains(mac.home.logPath) && message.contains("glov host install"), "\(message)")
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
        #expect(try FileManager.default.contentsOfDirectory(atPath: mac.home.path + "/bin") == ["glovd"])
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
        #expect(mac.running == "old" && mac.installed == "old" && mac.plist == "plist of old")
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
        #expect(message.contains(starts ? "did not answer" : "Bootstrap failed") && message.contains("previous glovd"), "\(message)")
        #expect(mac.running == "old" && mac.installed == "old" && mac.plist == "plist of old" && mac.state("lin") == "running")
        #expect(try modified() == before)
        #expect(try FileManager.default.contentsOfDirectory(atPath: mac.home.path + "/bin") == ["glovd"])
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
