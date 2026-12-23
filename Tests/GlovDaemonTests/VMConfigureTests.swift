import Foundation
import GlovCore
import Synchronization
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI

@Suite struct VMConfigureTests {
    @Test func vzConfigurationUpdatesCPUsMemoryAndGrowsRawDiskWithoutShrinking() throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let dir = home.directory(of: "lin")
        try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        let disk = dir + "/disk.img"
        FileManager.default.createFile(atPath: disk, contents: nil)
        let handle = try FileHandle(forWritingTo: URL(fileURLWithPath: disk))
        try handle.truncate(atOffset: 32 << 30)
        try handle.close()

        let config = VMConfig(name: "lin", directory: dir, engine: .vz, cpus: 2, memory: "4G", disk: disk, firmwareCode: "", tpm: false)
        try home.create(config)

        let configurator = VMConfigurator()
        #expect(throws: ProvisionError.self) { try configurator.configure(config) }
        #expect(throws: ProvisionError.self) { try configurator.configure(config, cpus: 0) }
        #expect(throws: ProvisionError.self) { try configurator.configure(config, memory: "bad") }
        #expect(throws: ProvisionError.self) { try configurator.configure(config, diskSize: "16G") }

        let updated = try configurator.configure(config, cpus: 6, memory: "8G", diskSize: "64G")
        #expect(!updated.grewQEMUDisk)
        #expect(updated.config.cpus == 6)
        #expect(updated.config.memory == "8G")
        let size = try FileManager.default.attributesOfItem(atPath: disk)[.size] as? UInt64
        #expect(size == (64 << 30))
    }

    @Test func qemuConfigurationResizesQcow2RecordsPartitionMarkerAndRefusesSnapshotsOrShrinking() throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let dir = home.directory(of: "win")
        try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        let fw = home.path + "/code.fd"
        let disk = dir + "/disk.qcow2"
        FileManager.default.createFile(atPath: fw, contents: Data(count: 64))
        FileManager.default.createFile(atPath: disk, contents: Data("qcow2".utf8))
        let config = VMConfig(name: "win", directory: dir, engine: .qemu, cpus: 4, memory: "8G", disk: disk, firmwareCode: fw)
        try home.create(config)

        let calls = ToolCalls()
        var configurator = VMConfigurator()
        configurator.findTool = { "/fake/" + $0 }
        var snapshotsJSON = "[]"
        configurator.run = { exe, args in
            calls.add(URL(fileURLWithPath: exe).lastPathComponent, args)
            if args.first == "info" {
                return (0, #"{"virtual-size": \#(100 << 30), "snapshots": \#(snapshotsJSON)}"#)
            }
            return (0, "")
        }

        // Refuse shrinking below 100 GiB.
        #expect(throws: ProvisionError.self) { try configurator.configure(config, diskSize: "80G") }
        #expect(!PendingGuestWork.isPending(.partitionResize, in: dir))

        // Refuse resizing when snapshots exist.
        snapshotsJSON = #"[{"name":"clean","date-sec":1700000000,"vm-state-size":0}]"#
        #expect(throws: ProvisionError.self) { try configurator.configure(config, diskSize: "150G") }
        #expect(!PendingGuestWork.isPending(.partitionResize, in: dir))

        // Unchanged size reports no QEMU disk growth.
        snapshotsJSON = "[]"
        let unchanged = try configurator.configure(config, diskSize: "100G")
        #expect(!unchanged.grewQEMUDisk)

        // Grow to 150 GiB when no snapshots exist; VMConfigurator reports growth without writing markers itself.
        let updated = try configurator.configure(config, cpus: 8, memory: "16G", diskSize: "150G")
        #expect(updated.config.cpus == 8 && updated.config.memory == "16G" && updated.grewQEMUDisk)
        #expect(!PendingGuestWork.isPending(.partitionResize, in: dir))
        #expect(calls.list.contains { $0.0 == "qemu-img" && $0.1 == ["resize", disk, String(150 << 30)] })
    }

    @Test(.timeLimit(.minutes(1)))
    func dispatcherReconfiguresStoppedVMs() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let name = "lin"
        let dir = home.directory(of: name)
        try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        let disk = dir + "/disk.img"
        FileManager.default.createFile(atPath: disk, contents: nil)
        let handle = try FileHandle(forWritingTo: URL(fileURLWithPath: disk))
        try handle.truncate(atOffset: 64 << 30)
        try handle.close()
        let config = VMConfig(name: name, directory: dir, engine: .vz, cpus: 4, memory: "4G", disk: disk, firmwareCode: "", tpm: false)
        try home.create(config)

        let dispatcher = Dispatcher(home: home)
        let configured = await dispatcher.handle(
            .init(id: 1, method: Method.vmConfigure, params: try JSONValue(encoding: Params.Configure(vm: name, cpus: 6, memory: "8G", diskSize: "80G"))))
        #expect(configured.error == nil)
        let reloaded = try home.loadConfig(name)
        #expect(reloaded.cpus == 6 && reloaded.memory == "8G")
        #expect((try FileManager.default.attributesOfItem(atPath: disk)[.size] as? UInt64) == (80 << 30))
    }

    @Test func balloonSwitchesOnlyForQEMUVMs() throws {
        let win = VMConfig(name: "win", directory: "/vm/win", engine: .qemu, memory: "8G", firmwareCode: "/fw/code.fd")
        let lin = VMConfig(name: "lin", directory: "/vm/lin", engine: .vz, memory: "4G", firmwareCode: "", tpm: false)
        let configurator = VMConfigurator()
        #expect(try configurator.configure(win, balloon: true).config.balloon)
        #expect(try !configurator.configure(win, balloon: false).config.balloon)
        #expect(throws: ProvisionError.self) { try configurator.configure(lin, balloon: true) }
    }

    @Test(.timeLimit(.minutes(1)))
    func vmBalloonExplainsWhatIsMissing() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let fw = home.path + "/code.fd"
        FileManager.default.createFile(atPath: fw, contents: Data(count: 64))
        for (name, engine) in [("win", VMConfig.Engine.qemu), ("lin", .vz)] {
            let dir = home.directory(of: name)
            try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
            try home.create(VMConfig(name: name, directory: dir, engine: engine, memory: "4G", firmwareCode: engine == .qemu ? fw : "", tpm: false))
        }
        let dispatcher = Dispatcher(home: home)
        func balloon(_ vm: String, _ size: String? = nil, auto: Bool? = nil) async throws -> String? {
            await dispatcher.handle(.init(id: 1, method: Method.vmBalloon, params: try JSONValue(encoding: Params.Balloon(vm: vm, size: size, auto: auto)))).error?.message
        }
        func configure(_ vm: String, _ on: Bool) async throws -> String? {
            await dispatcher.handle(.init(id: 1, method: Method.vmConfigure, params: try JSONValue(encoding: Params.Configure(vm: vm, balloon: on)))).error?.message
        }

        #expect(try await balloon("lin")?.contains("not supported for VZ") == true)
        #expect(try await balloon("win")?.contains("glov vm configure win --balloon on") == true)
        #expect(try await configure("win", true) == nil)
        #expect(try home.loadConfig("win").balloon)
        // Stopped: the choice is saved for the next start.
        #expect(try await balloon("win") == nil)
        #expect(try await balloon("win", "3G") == nil)
        #expect(try home.loadConfig("win").balloonTarget == 3 << 30 && !home.loadConfig("win").balloonAuto)
        #expect(try await balloon("win", auto: true) == nil)
        #expect(try home.loadConfig("win").balloonAuto && home.loadConfig("win").balloonTarget == nil, "auto keeps no target")
        #expect(try await balloon("win", "4G") == nil)
        #expect(try home.loadConfig("win").balloonTarget == nil && !home.loadConfig("win").balloonAuto, "the full size keeps all")
        #expect(try await balloon("win", "8G")?.contains("more than VM win's memory (4G)") == true)
        #expect(try await balloon("win", "lots")?.contains("cannot read size lots") == true)
        #expect(try await configure("lin", true)?.contains("--balloon is for QEMU") == true)
        #expect(try await configure("win", false) == nil)
        #expect(try !home.loadConfig("win").balloon)
    }

    @Test(.timeLimit(.minutes(1)))
    func windowsGuestServiceExpandsSystemPartitionOnNextSessionAndClearsMarker() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let dir = f.home.directory(of: "win11")
        let agent = try #require(await f.dispatcher.guestServiceForTesting("win11"))
        let gen = await agent.waitForReconciliation()
        let marker = PendingGuestWork.partitionResize.path(in: dir)
        FileManager.default.createFile(atPath: marker, contents: Data())
        let ranResize = Box("no")
        f.fake.script = { argv in
            if argv.first == "powershell.exe", argv.last == PendingGuestWork.windowsResizePartitionScript {
                ranResize.value = "yes"
            }
            return [.exit(0)]
        }
        f.fake.dropConnection()
        await agent.waitForReconciliation(after: gen)
        #expect(!PendingGuestWork.isPending(.partitionResize, in: dir))
        #expect(ranResize.value == "yes")
    }

    @Test func windowsDNSScriptTargetsVirtIOOrUpAdaptersWithoutLocalizedNames() {
        let setScript = VMConfigurator.windowsDNSScript(["1.1.1.1", "8.8.8.8"])
        #expect(setScript.contains("InterfaceDescription -like '*VirtIO*'"))
        #expect(setScript.contains("$_.Status -eq 'Up'"))
        #expect(setScript.contains("Set-DnsClientServerAddress -InterfaceIndex $n.ifIndex -ServerAddresses @('1.1.1.1','8.8.8.8')"))
        #expect(!setScript.contains("'Ethernet'"))

        let resetScript = VMConfigurator.windowsDNSScript([])
        #expect(resetScript.contains("Set-DnsClientServerAddress -InterfaceIndex $n.ifIndex -ResetServerAddresses"))
    }

    @Test(.timeLimit(.minutes(1)))
    func dispatcherSavesAndAppliesGuestDNSOnStoppedAndRunningWindowsVMs() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let fw = home.path + "/code.fd"
        FileManager.default.createFile(atPath: fw, contents: Data(count: 64))
        try home.create(VMConfig(name: "win", directory: home.directory(of: "win"), engine: .qemu, firmwareCode: fw))
        try home.create(VMConfig(name: "lin", directory: home.directory(of: "lin"), engine: .vz, firmwareCode: "", tpm: false))

        let dispatcher = Dispatcher(home: home)
        func callDNS(_ vm: String, _ servers: [String]) async throws -> RPCResponse {
            await dispatcher.handle(.init(id: 1, method: Method.vmDNS, params: try JSONValue(encoding: Params.DNS(vm: vm, servers: servers))))
        }

        let vz = try await callDNS("lin", ["1.1.1.1"])
        #expect(vz.error?.message.contains("QEMU (Windows)") == true)
        let badIP = try await callDNS("win", ["example.com"])
        #expect(badIP.error?.message.contains("invalid --dns address") == true)

        let setResp = try await callDNS("win", ["1.1.1.1", "[2606:4700:4700:0:0:0:0:1111]"])
        let setResult = try #require(try setResp.result?.decode(Results.DNS.self))
        #expect(setResult == .init(vm: "win", servers: ["1.1.1.1", "2606:4700:4700::1111"], applied: false))
        #expect(try home.loadConfig("win").dns == ["1.1.1.1", "2606:4700:4700::1111"])
        #expect(!PendingGuestWork.isPending(.dnsReset, in: home.directory(of: "win")))

        let resetResp = try await callDNS("win", [])
        let resetResult = try #require(try resetResp.result?.decode(Results.DNS.self))
        #expect(resetResult == .init(vm: "win", servers: [], applied: false))
        #expect(try home.loadConfig("win").dns == nil)
        #expect(PendingGuestWork.isPending(.dnsReset, in: home.directory(of: "win")))

        let setAgain = try await callDNS("win", ["8.8.8.8"])
        #expect(try setAgain.result?.decode(Results.DNS.self).servers == ["8.8.8.8"])
        #expect(!PendingGuestWork.isPending(.dnsReset, in: home.directory(of: "win")))
    }

    @Test(.timeLimit(.minutes(1)))
    func liveAndSessionGuestDNSSyncFollowsConfigWithoutOverwritingManualVMs() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let commands = Mutex<[String]>([])
        f.fake.script = { argv in
            if argv.first == "powershell.exe", let cmd = argv.last, cmd.contains("Set-DnsClientServerAddress") {
                commands.withLock { $0.append(cmd) }
            }
            return [.exit(0)]
        }

        let agent = try #require(await f.dispatcher.guestServiceForTesting("win11"))
        let gen0 = await agent.waitForReconciliation()

        // Unconfigured VM (dns == nil, no reset marker) leaves guest DNS untouched across sessions.
        f.fake.dropConnection()
        let gen1 = await agent.waitForReconciliation(after: gen0)
        #expect(commands.withLock { $0.isEmpty })

        // Live set updates immediately and persists for future sessions.
        let setResult = try await f.client.call(Method.vmDNS, Params.DNS(vm: "win11", servers: ["1.1.1.1", "8.8.8.8"]), as: Results.DNS.self)
        #expect(setResult == .init(vm: "win11", servers: ["1.1.1.1", "8.8.8.8"], applied: true))
        #expect(commands.withLock { $0.last } == VMConfigurator.windowsDNSScript(["1.1.1.1", "8.8.8.8"]))

        let countBeforeReconnect = commands.withLock { $0.count }
        f.fake.dropConnection()
        let gen2 = await agent.waitForReconciliation(after: gen1)
        #expect(commands.withLock { $0.count } > countBeforeReconnect)
        #expect(commands.withLock { $0.last } == VMConfigurator.windowsDNSScript(["1.1.1.1", "8.8.8.8"]))

        // Live reset restores DHCP and clears the reset marker.
        let resetResult = try await f.client.call(Method.vmDNS, Params.DNS(vm: "win11", servers: []), as: Results.DNS.self)
        #expect(resetResult == .init(vm: "win11", servers: [], applied: true))
        #expect(commands.withLock { $0.last } == VMConfigurator.windowsDNSScript([]))
        #expect(!PendingGuestWork.isPending(.dnsReset, in: f.config.directory))

        // Pending reset marker when disconnected runs once on reconnect and is removed.
        let marker = PendingGuestWork.dnsReset.path(in: f.config.directory)
        FileManager.default.createFile(atPath: marker, contents: Data())
        let countBeforeResetReconnect = commands.withLock { $0.count }
        f.fake.dropConnection()
        await agent.waitForReconciliation(after: gen2)
        #expect(!PendingGuestWork.isPending(.dnsReset, in: f.config.directory))
        #expect(commands.withLock { $0.count } == countBeforeResetReconnect + 1)
        #expect(commands.withLock { $0.last } == VMConfigurator.windowsDNSScript([]))
    }

    @Test func portForwardsConfigureIncrementallyAndRejectConflicts() throws {
        let win = VMConfig(name: "win", directory: "/vm/win", engine: .qemu, memory: "8G", firmwareCode: "/fw/code.fd", sshPort: 2222)
        let lin = VMConfig(name: "lin", directory: "/vm/lin", engine: .vz, memory: "4G", firmwareCode: "", tpm: false)
        let configurator = VMConfigurator()

        #expect(throws: ProvisionError.self) {
            try configurator.configure(lin, addForwards: [.init(host: 8080, guest: 80)])
        }
        #expect(throws: ProvisionError.self) {
            try configurator.configure(win, addForwards: [.init(host: 2222, guest: 80)])
        }
        #expect(throws: ProvisionError.self) {
            try configurator.configure(win, removeForwardHostPorts: [2222])
        }
        #expect(throws: ProvisionError.self) {
            try configurator.configure(win, removeForwardHostPorts: [9999])
        }

        let added = try configurator.configure(win, addForwards: [.init(host: 8080, guest: 80), .init(host: 8443, guest: 443)]).config
        #expect(added.portForwards == [.init(host: 8080, guest: 80), .init(host: 8443, guest: 443)])

        // Adding the exact same mapping is idempotent.
        let idempotent = try configurator.configure(added, addForwards: [.init(host: 8080, guest: 80)]).config
        #expect(idempotent.portForwards == added.portForwards)

        // Same host port mapped to a different guest port fails.
        #expect(throws: ProvisionError.self) {
            try configurator.configure(added, addForwards: [.init(host: 8080, guest: 8080)])
        }

        // Removing and re-adding the same host port in one call works.
        let replaced = try configurator.configure(added, addForwards: [.init(host: 8080, guest: 8080)], removeForwardHostPorts: [8080]).config
        #expect(replaced.portForwards == [.init(host: 8443, guest: 443), .init(host: 8080, guest: 8080)])
    }

    @Test func ensureSSHKeyCreatesPreservesAndRecoversPublicKey() throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let dir = home.directory(of: "win")
        try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)

        let first = try WindowsProvisioner.ensureSSHKey(in: dir, vmName: "win")
        #expect(first.created && first.publicKey.hasPrefix("ssh-ed25519 "))
        let keyPath = WindowsProvisioner.privateKeyPath(dir)
        #expect(try FileManager.default.attributesOfItem(atPath: keyPath)[.posixPermissions] as? Int == 0o600)

        let second = try WindowsProvisioner.ensureSSHKey(in: dir, vmName: "win")
        #expect(!second.created && second.publicKey == first.publicKey)

        // Missing .pub is regenerated from the existing private key without replacing it.
        let privateBefore = try Data(contentsOf: URL(fileURLWithPath: keyPath))
        try FileManager.default.removeItem(atPath: keyPath + ".pub")
        let recovered = try WindowsProvisioner.ensureSSHKey(in: dir, vmName: "win")
        #expect(!recovered.created && recovered.publicKey.hasPrefix("ssh-ed25519 "))
        #expect(try Data(contentsOf: URL(fileURLWithPath: keyPath)) == privateBefore)
        #expect(FileManager.default.fileExists(atPath: keyPath + ".pub"))
    }

    @Test func openSSHInstallCommandConfiguresProfileRunsScriptAndCleansUp() throws {
        let cmd = WindowsAssets.openSSHInstallCommand(scriptPath: #"C:\Windows\Temp\s.ps1"#, publicKey: "ssh-ed25519 AAAAC3 user's@host\n")
        #expect(cmd.contains("Set-NetConnectionProfile -NetworkCategory Private"))
        #expect(cmd.contains("& 'C:\\Windows\\Temp\\s.ps1' -UseWin32OpenSSH -PublicKey 'ssh-ed25519 AAAAC3 user''s@host' -DisablePasswordAuth"))
        // An existing OpenSSH setup keeps no other administrator key, but loses them only once the script succeeded.
        let checked = try #require(cmd.range(of: "setup-openssh-server.ps1 exited $LASTEXITCODE"))
        let onlyOurs = try #require(cmd.range(
            of: #"Set-Content -LiteralPath "$env:ProgramData\ssh\administrators_authorized_keys" -Encoding ascii -Value 'ssh-ed25519 AAAAC3 user''s@host'"#))
        #expect(checked.upperBound < onlyOurs.lowerBound)
        #expect(cmd.contains("finally { Remove-Item -Force -ErrorAction SilentlyContinue 'C:\\Windows\\Temp\\s.ps1' }"))
    }

    @Test(.timeLimit(.minutes(1)))
    func dispatcherConfiguresSSHOnStoppedAndRunningWindowsVMs() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let fw = home.path + "/code.fd"
        FileManager.default.createFile(atPath: fw, contents: Data(count: 64))
        try home.create(VMConfig(
            name: "win", directory: home.directory(of: "win"), engine: .qemu, firmwareCode: fw,
            portForwards: [.init(host: 8080, guest: 80)]))
        try home.create(VMConfig(name: "installing", directory: home.directory(of: "installing"), engine: .qemu, firmwareCode: fw, install: .init(drives: [])))
        try home.create(VMConfig(name: "lin", directory: home.directory(of: "lin"), engine: .vz, firmwareCode: "", tpm: false))

        let dispatcher = Dispatcher(home: home)
        func callSSH(_ vm: String, port: Int? = nil) async throws -> RPCResponse {
            await dispatcher.handle(.init(id: 1, method: Method.vmSSH, params: try JSONValue(encoding: Params.SSH(vm: vm, port: port))))
        }

        #expect(try await callSSH("lin").error?.message.contains("QEMU (Windows)") == true)
        #expect(try await callSSH("installing").error?.message.contains("unfinished Windows install") == true)
        #expect(try await callSSH("win", port: 0).error?.message.contains("1-65535") == true)
        #expect(try await callSSH("win", port: 8080).error?.message.contains("already forwarded") == true)

        let stopped = try #require(try await callSSH("win").result?.decode(Results.SSH.self))
        #expect(!stopped.applied && !stopped.restartRequired && (1024...65535).contains(stopped.port))
        #expect(try home.loadConfig("win").sshPort == stopped.port)
        #expect(FileManager.default.fileExists(atPath: stopped.keyPath))
        #expect(PendingGuestWork.isPending(.sshSetup, in: home.directory(of: "win")))

        // Re-running without --ssh-port keeps the assigned port and key.
        let keyData = try Data(contentsOf: URL(fileURLWithPath: stopped.keyPath))
        let again = try #require(try await callSSH("win").result?.decode(Results.SSH.self))
        #expect(again.port == stopped.port && !again.applied && !again.restartRequired)
        #expect(try Data(contentsOf: URL(fileURLWithPath: again.keyPath)) == keyData)

        // Running VM with GuestServiceFixture: failure keeps marker, reconnect syncs DNS before OpenSSH.
        let f = try await GuestServiceFixture(running: true, pid: 555)
        defer { f.cleanup() }
        let commands = Mutex<[String]>([])
        let sshExit = Mutex<Int>(1)
        f.fake.script = { argv in
            if argv.first == "powershell.exe", let cmd = argv.last {
                commands.withLock { $0.append(cmd) }
                if cmd.contains("glov-setup-openssh-server.ps1") {
                    return [.exit(sshExit.withLock { $0 })]
                }
            }
            return [.exit(0)]
        }

        let explicitPort = try WindowsProvisioner.freePort()
        let failed = await f.failure(Method.vmSSH, ["vm": "win11", "port": .int(explicitPort)])
        #expect(failed?.message.contains("saved SSH port \(explicitPort)") == true)
        let sshMarker = PendingGuestWork.sshSetup.path(in: f.config.directory)
        #expect(FileManager.default.fileExists(atPath: sshMarker))

        // Configure DNS as well, then allow SSH setup to succeed on reconnect.
        let sshAgent = try #require(await f.dispatcher.guestServiceForTesting("win11"))
        let beforeSSHReconnect = await sshAgent.waitForReconciliation()
        try f.home.update("win11") { $0.dns = ["1.1.1.1"] }
        sshExit.withLock { $0 = 0 }
        commands.withLock { $0.removeAll() }
        f.fake.dropConnection()
        await sshAgent.waitForReconciliation(after: beforeSSHReconnect)
        #expect(!FileManager.default.fileExists(atPath: sshMarker))
        let ran = commands.withLock { $0 }
        #expect(ran.count == 2)
        #expect(ran[0].contains("Set-DnsClientServerAddress") && ran[1].contains("glov-setup-openssh-server.ps1"))
        #expect(f.fake.files[WindowsAssets.tempOpenSSHScriptPath] == Data(WindowsAssets.vendoredOpenSSHScript.utf8))

        // Calling vm.ssh again on the running VM reports restartRequired: true (running machine still has sshPort == nil).
        let live = try await f.client.call(Method.vmSSH, Params.SSH(vm: "win11", port: explicitPort), as: Results.SSH.self)
        #expect(live.applied && live.restartRequired && live.port == explicitPort)

        // When the running machine already started with that sshPort, restartRequired is false.
        let f2 = try await GuestServiceFixture(running: false)
        defer { f2.cleanup() }
        try f2.home.update("win11") { $0.sshPort = explicitPort }
        let startedConfig = try f2.home.loadConfig("win11")
        await f2.dispatcher.attachMachineForTesting(FixtureMachine(config: startedConfig, processID: 556))
        f2.fake.script = { _ in [.exit(0)] }
        let matched = try await f2.client.call(Method.vmSSH, Params.SSH(vm: "win11", port: explicitPort), as: Results.SSH.self)
        #expect(matched.applied && !matched.restartRequired && matched.port == explicitPort)
    }
}
