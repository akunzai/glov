import Foundation
import GlovCore
import Testing

@testable import GlovDaemonAPI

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

    init() throws { home = GlovHome(path: try shortTempDir()) }
    func cleanup() { try? FileManager.default.removeItem(atPath: home.path) }

    var plistPath: String { home.path + "/agents/glovd.plist" }
    var running: String? { lock.withLock { _running } }
    var calls: [String] { lock.withLock { _calls } }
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

    func install(_ build: String) -> DaemonInstall {
        DaemonInstall(
            home: home, plistPath: plistPath, reload: DaemonReload(rpc: { try self.rpc($0, $1) }, log: { _ in }),
            launchctl: { self.launchctl($0) }, copyFiles: { try self.copy(build) })
    }
}

@Suite struct DaemonInstallTests {
    @Test func aFirstInstallLoadsGlovd() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        let outcomes = try await mac.install("new").run { _ in Issue.record("asked") }
        #expect(outcomes == nil)
        #expect(mac.running == "new")
        #expect(FileManager.default.contents(atPath: mac.plistPath).map { String(decoding: $0, as: UTF8.self) }?.contains(mac.home.path + "/bin/glovd") == true)
    }

    @Test func aReloadBringsTheVMsBack() async throws {
        let mac = try FakeMac()
        defer { mac.cleanup() }
        try mac.runs("old", vms: [("lin", "vz"), ("win", "qemu")])
        let ran = try await mac.install("new").run { #expect($0.linuxVMs == ["lin"]) }
        let outcomes = try #require(ran)
        #expect(mac.running == "new" && mac.state("lin") == "running" && mac.state("win") == "running")
        #expect(outcomes.allSatisfy { !$0.failed })
    }
}
