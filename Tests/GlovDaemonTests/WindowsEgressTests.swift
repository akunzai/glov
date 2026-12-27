import Foundation
import GlovCore
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI

/// An isolated Windows VM: QEMU cuts its network off, and only the egress proxy is left.
@Suite struct WindowsEgressTests {
    private func config(_ home: GlovHome, install: VMConfig.Install? = nil, isolated: Bool = true, sshPort: Int? = nil) -> VMConfig {
        VMConfig(
            name: "win", directory: home.directory(of: "win"), firmwareCode: "/bin/ls", tpm: false, sshPort: sshPort, network: true, install: install,
            isolated: isolated, egress: isolated ? .init(allow: ["example.com"]) : nil)
    }

    private func netdev(_ c: VMConfig) throws -> String {
        let a = try c.qemuArguments()
        return a[try #require(a.firstIndex(of: "-netdev")) + 1]
    }

    @Test func qemuLetsAnIsolatedVMReachOnlyTheProxy() throws {
        let home = GlovHome(path: "/h,o'me x")
        let cut = try netdev(config(home, sshPort: 2222))
        #expect(cut == #"user,id=net0,ipv6=off,restrict=on,guestfwd=tcp:10.0.2.100:3128-cmd:'/usr/bin/nc' '-U' '/h,,o'\''me x/win/egress.sock',hostfwd=tcp:127.0.0.1:2222-:22"#)
        #expect(try netdev(config(home, isolated: false)) == "user,id=net0")
        // Windows installs with the network; the VM restarts without it before it is ready.
        #expect(try netdev(config(home, install: .init(drives: []))) == "user,id=net0")
    }

    /// The relay command as QEMU runs it: a process per connection, on the VM's socket.
    @Test func theRelayReachesTheVMsOwnProxy() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        try home.create(config(home))
        let c = try home.loadConfig("win")
        let sockets = EgressSockets()
        let secrets = SecretBroker(home: home, values: MemoryValues())
        try sockets.serve(c, EgressGate(proxy: EgressProxy(config: c, home: home, tls: nil, secrets: secrets)))
        #expect(try FileManager.default.attributesOfItem(atPath: c.egressSocketPath)[.posixPermissions] as? Int == 0o600)
        let request = URL(fileURLWithPath: home.path + "/request"), answer = URL(fileURLWithPath: home.path + "/answer")
        try Data("CONNECT other.example:443 HTTP/1.1\r\n\r\n".utf8).write(to: request)
        func ask() async throws -> String {
            try Data().write(to: answer)
            let p = Process()
            p.executableURL = URL(fileURLWithPath: "/usr/bin/nc")
            p.arguments = ["-U", c.egressSocketPath]
            p.standardInput = try FileHandle(forReadingFrom: request)
            p.standardOutput = try FileHandle(forWritingTo: answer)
            p.standardError = FileHandle.nullDevice
            try await runToExit(p)
            return try String(contentsOf: answer, encoding: .utf8)
        }
        #expect(try await ask().contains("403 Forbidden"))
        #expect(EgressLog.read(path: c.egressLogPath, cursor: nil, deniedOnly: true, limit: 9).records.map(\.host) == ["other.example"])
        // Again, as a daemon that attaches does, and then not at all.
        try sockets.serve(c, EgressGate(proxy: EgressProxy(config: c, home: home, tls: nil, secrets: secrets)))
        #expect(try await ask().contains("403 Forbidden"))
        try sockets.serve(c, nil)
        #expect(!FileManager.default.fileExists(atPath: c.egressSocketPath))
    }

    /// vm.json says isolated while a QEMU from before still has the network: a daemon must not take that VM for isolated.
    @Test(.enabled(if: qemuFirmware != nil, "qemu-system-aarch64 and the EDK2 firmware are required"), .timeLimit(.minutes(1)))
    func aRunningQEMUWithTheNetworkOpenIsStoppedAndARestrictedOneKept() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        func engine() -> QEMUEngine { QEMUEngine(home: home, secrets: SecretBroker(home: home, values: MemoryValues())) }
        for open in [true, false] {
            let name = open ? "open" : "cut"
            try home.create(VMConfig(
                name: name, directory: home.directory(of: name), cpus: 1, memory: "256M", firmwareCode: try #require(qemuFirmware), tpm: false,
                network: true, isolated: !open))
            // As a daemon before this one started it.
            let before = try home.loadConfig(name), qemu = Process()
            qemu.executableURL = URL(fileURLWithPath: try VirtualMachine.findQEMU())
            qemu.arguments = try before.qemuArguments()
            qemu.standardOutput = FileHandle.nullDevice
            qemu.standardError = FileHandle.nullDevice
            try qemu.run()
            defer { qemu.terminate() }
            for _ in 0..<100 where VirtualMachine.liveQEMUPid(pidFile: before.pidFilePath) == nil { try await Task.sleep(for: .milliseconds(50)) }
            _ = try home.update(name) { $0.isolated = true }
            // A new daemon's engine, which knows the process only by its pid file.
            let config = try home.loadConfig(name)
            let found = try await engine().reattach(config)
            #expect((found == nil) == open)
            #expect((VirtualMachine.liveQEMUPid(pidFile: config.pidFilePath) == nil) == open)
            if let found { await found.stop(timeout: .zero) }
        }
    }

    /// A guest that stops reading keeps its relay process blocked after the proxy is done with it.
    @Test(.timeLimit(.minutes(1))) func aBlockedRelayIsEndedAndAnotherProcessLeftAlone() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let path = home.path + "/e.sock"
        let server = UnixSocket.Listener(fd: try UnixSocket.listen(path: path))
        server.start { _ in }  // never answers, never closes
        defer { server.stop() }
        let relay = Process()
        relay.executableURL = URL(fileURLWithPath: "/usr/bin/nc")
        relay.arguments = ["-U", path]
        relay.standardInput = Pipe()
        try relay.run()
        let pid = relay.processIdentifier
        await Blocking.run { EgressSockets.end(pid, home.path + "/other.sock", grace: .zero) }
        #expect(relay.isRunning, "not this VM's relay")
        await Blocking.run { EgressSockets.end(pid, path, grace: .milliseconds(200)) }
        for _ in 0..<100 where relay.isRunning { try await Task.sleep(for: .milliseconds(50)) }
        #expect(!relay.isRunning)
    }

    /// The network an install needs goes with it, and nobody acts in the guest meanwhile.
    @Test(.timeLimit(.minutes(1))) func aFailedInstallOfAnIsolatedVMStopsIt() async throws {
        let f = try await GuestServiceFixture(engines: attaching { FixtureMachine(config: $0) }, installCheck: { _ in .failed("setup") })
        defer { f.cleanup() }
        _ = try f.home.update("win11") { $0.isolated = true; $0.install = .init(drives: [], started: Date()) }
        #expect(await f.failure(Method.execRun, ["vm": "win11", "argv": ["x"]])?.message.contains("still installing Windows") == true)
        _ = await f.dispatcher.attachRunning()
        await f.dispatcher.installEndedForTesting("win11")
        let info = try await f.client.call(Method.vmStatus, Params.VM(vm: "win11"), as: Results.VMInfo.self)
        #expect(info.state == "install-failed" && info.agent?.state == "stopped")
        #expect(await f.failure(Method.vmStop, ["vm": "win11"]) != nil, "it is stopped")
    }

    @Test func aStoppedWindowsVMIsIsolatedAndBack() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        func isolate(_ on: Bool) async throws -> Results.VMInfo {
            try await f.client.call(Method.vmIsolate, Params.Isolate(vm: "win11", isolated: on), as: Results.VMInfo.self)
        }
        #expect(await f.failure(Method.egressAllow, ["vm": "win11", "hosts": ["a.example"]])?.message.contains("glov vm configure win11 --isolated") == true)
        #expect(try await isolate(true).egress == .init(open: false, allowed: 0))
        #expect(try f.home.loadConfig("win11").restrictsNetwork && f.home.loadConfig("win11").network)
        _ = try await f.client.call(Method.egressAllow, ["vm": "win11", "hosts": ["a.example"]])
        #expect(try await isolate(false).egress == nil)
        #expect(PendingGuestWork.isPending(.proxyReset, in: f.config.directory))
        #expect(try await isolate(true).egress?.allowed == 1, "the list is kept")
        #expect(!PendingGuestWork.isPending(.proxyReset, in: f.config.directory))
        // What needs glov's CA in the guest is refused, rather than saved and never working.
        for (method, params) in [
            (Method.trustList, ["vm": "win11"]), (Method.secretGrants, ["vm": "win11"]), (Method.trustRemove, ["vm": "win11", "name": "x"]),
            (Method.secretGrant, ["vm": "win11", "names": ["x"]]),
        ] as [(String, JSONValue)] {
            #expect(await f.failure(method, params) != nil, "\(method)")
        }
        #expect(await f.failure(Method.peerAllow, ["vm": "win11", "peer": "win11"])?.message.contains("not an isolated Linux VM") == true)
    }

    @Test func aRunningOrLinuxVMIsNotSwitched() async throws {
        let f = try await GuestServiceFixture(running: true)
        defer { f.cleanup() }
        try f.home.create(VMConfig(name: "box", directory: f.home.directory(of: "box"), engine: .vz, firmwareCode: "", tpm: false, isolated: true))
        #expect(await f.failure(Method.vmIsolate, ["vm": "win11", "isolated": true])?.message.contains("stop VM win11 first") == true)
        #expect(await f.failure(Method.vmIsolate, ["vm": "box", "isolated": false])?.message.contains("is a Linux VM") == true)
        #expect(try f.home.loadConfig("box").isolated)
    }

    @Test func anMCPClientCannotGiveTheNetworkBack() throws {
        let relayed = try String(contentsOf: URL(fileURLWithPath: #filePath).deletingLastPathComponent().appendingPathComponent("../../Sources/glov/MCPCommand.swift"), encoding: .utf8)
        #expect(!relayed.contains("vmIsolate"))
        // vm.configure, which it does relay, ignores the setting.
        let p = try JSONValue.object(["vm": "w", "isolated": false]).decode(Params.Configure.self)
        #expect(try JSONValue(encoding: p) == ["vm": "w"])
    }

    @Test func windowsIsPointedAtTheProxyAndBack() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let agent = try #require(await f.dispatcher.guestServiceForTesting("win11"))
        func scripts() -> [String] { f.fake.requests("exec.start").map { "\($0)" }.filter { $0.contains("ProxySettingsPerUser") } }
        #expect(await agent.reconcile(.egressProxy) == nil)
        #expect(scripts().isEmpty, "a VM that never was isolated is left alone")
        _ = try f.home.update("win11") { $0.isolated = true }
        _ = try f.home.update("win11") { $0.install = .init(drives: [], started: Date()) }
        #expect(await agent.reconcile(.egressProxy) == nil)
        #expect(scripts().isEmpty, "nothing is set up before Windows is installed")
        _ = try f.home.update("win11") { $0.install = nil }
        #expect(await agent.reconcile(.egressProxy) == nil)
        #expect(scripts().count == 1 && scripts()[0].contains("winhttp set proxy") && scripts()[0].contains("NetworkCategory Private"))
        _ = try f.home.update("win11") { $0.isolated = false }
        PendingGuestWork.mark(.proxyReset, in: f.config.directory)
        #expect(await agent.reconcile(.egressProxy) == nil)
        #expect(scripts().count == 2 && scripts()[1].contains("winhttp reset proxy"))
        #expect(!PendingGuestWork.isPending(.proxyReset, in: f.config.directory))
    }

    @Test(.timeLimit(.minutes(1))) func aVMCreatedIsolatedRestartsBeforeItIsReady() async throws {
        let starts = Starts()
        let attached = Attached()
        let engine = FixtureEngine(start: { starts.add($0); return FixtureMachine(config: $0) }, running: { _ in attached.machine })
        let f = try await GuestServiceFixture(engines: [.qemu: engine, .vz: engine])
        defer { f.cleanup() }
        _ = try f.home.update("win11") { $0.isolated = true; $0.install = .init(drives: [], started: Date()) }
        let home = f.home
        let open = OpenMachine(config: f.config) { (try? home.loadConfig("win11"))?.install != nil }
        attached.machine = open
        f.fake.script = { argv in
            if argv.last?.contains("shutdown.exe") == true { Task { await open.powerOff() } }
            return [.exit(0)]
        }
        _ = await f.dispatcher.attachRunning()
        async let waited = f.client.call(Method.vmWait, Params.Wait(vm: "win11", state: "guest-ready", timeout: 30), as: Results.VMInfo.self)
        try await Task.sleep(for: .milliseconds(200))
        #expect(starts.configs.isEmpty)
        f.fake.files[WindowsAssets.setupDoneMarker] = Data()
        #expect(try await waited.state == "running")
        #expect(await open.installingAtStop == true, "vm.json calls the VM isolated only once the machine with the network is gone")
        #expect(starts.configs.map(\.restrictsNetwork) == [true])
        let sent = f.fake.requests("exec.start").map { "\($0)" }
        let proxy = try #require(sent.firstIndex { $0.contains("ProxySettingsPerUser") }, "Windows was not pointed at the proxy")
        #expect(proxy < sent.firstIndex { $0.contains("shutdown.exe") } ?? 0, "so that the next boot's services start with it")
        // Its commands get the variables, whatever the Guest Service was started with.
        _ = try await f.run(["x"])
        let env = f.fake.requests("exec.start").last?["env"]
        #expect(env?["HTTPS_PROXY"] == "http://10.0.2.100:3128")
    }

    /// The machine Windows installed on, noting what vm.json says when it stops.
    private actor OpenMachine: Machine {
        nonisolated let config: VMConfig
        nonisolated let installing: @Sendable () -> Bool
        var isRunning = true
        var processID: Int32? { nil }
        private(set) var installingAtStop: Bool?
        init(config: VMConfig, installing: @escaping @Sendable () -> Bool) { self.config = config; self.installing = installing }
        func guestIsRunning() async -> Bool { isRunning }
        func powerOff() { installingAtStop = installing(); isRunning = false }
        func stop(timeout: Duration) async { if !isRunning { return }; installingAtStop = installing(); isRunning = false }
    }

    /// The machine a new daemon finds running, made after the fixture.
    private final class Attached: @unchecked Sendable {
        private let lock = NSLock()
        private var _machine: (any Machine)?
        var machine: (any Machine)? {
            get { lock.withLock { _machine } }
            set { lock.withLock { _machine = newValue } }
        }
    }

    private final class Starts: @unchecked Sendable {
        private let lock = NSLock()
        private var list: [VMConfig] = []
        var configs: [VMConfig] { lock.withLock { list } }
        func add(_ c: VMConfig) { lock.withLock { list.append(c) } }
    }
}
