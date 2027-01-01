import Foundation
import GlovCore
import GlovDaemonAPI

/// Owns the VMs (QEMU `VirtualMachine` and in-process `VZMachine` actors) and answers JSON-RPC requests.
/// A client going away never touches a VM.
public actor Dispatcher {
    private let instanceID = UUID().uuidString
    private let home: GlovHome
    private let guestServiceDirectory: String
    /// The VMs asked for since the daemon started, running or not.
    private var runtimes: [String: VMRuntime] = [:]
    /// The VMs `stopVMsWithoutStorage` is looking at.
    private var storageStops: Set<String> = []
    /// Their Windows installs, over or not.
    private var installs: [String: WindowsInstallRun] = [:]
    private let installTiming: InstallTiming
    private let installCheck: WindowsInstallRun.Check
    /// The owner's named secrets (`glov secret`) and their values, for the egress proxy.
    let secrets: SecretBroker
    /// Times Guest Service channels, share syncs, Guest Service updates and Windows installs.
    private let clock: any GlovClock
    /// The VM engines, by the engine a VM's config names.
    private nonisolated let engines: [VMConfig.Engine: any VMEngine]
    /// What isolated VMs do on the VMs their owner allowed them (`glov peer`).
    nonisolated let peers: PeerRelay

    public init(home: GlovHome, installTiming: InstallTiming = .windows, guestServiceDirectory: String = GuestServiceDistribution.directory) {
        self.init(
            home: home, installTiming: installTiming, guestServiceDirectory: guestServiceDirectory,
            secrets: SecretBroker(home: home, values: KeychainValues()))
    }

    init(
        home: GlovHome, installTiming: InstallTiming = .windows, guestServiceDirectory: String = GuestServiceDistribution.directory,
        secrets: SecretBroker? = nil, engines: [VMConfig.Engine: any VMEngine]? = nil, clock: any GlovClock = .system,
        installCheck: @escaping WindowsInstallRun.Check = WindowsInstallRun.setupMarkers
    ) {
        let secrets = secrets ?? SecretBroker(home: home, values: MemoryValues())
        self.clock = clock
        let peers = PeerRelay(home: home)
        self.peers = peers
        self.engines = engines ?? [.qemu: QEMUEngine(home: home, secrets: secrets, clock: clock), .vz: VZEngine(home: home, secrets: secrets, peers: peers, clock: clock)]
        self.secrets = secrets
        self.guestServiceDirectory = guestServiceDirectory
        self.home = home
        self.installTiming = installTiming
        self.installCheck = installCheck
        peers.connect(
            target: { [weak self] name in
                guard let self else { throw CancellationError() }
                return try await self.peerTarget(name)
            },
            state: { [weak self] name in await self?.info(name).state ?? "unknown" })
    }

    /// Reattaches to every VM whose qemu survived a daemon restart. Returns the names attached.
    public func attachRunning() async -> [String] {
        var attached: [String] = []
        for name in home.vmNames() {
            do {
                if let started = try await runtime(name).reattach() {
                    attached.append(name)
                    await install(name).follow(started)
                }
            } catch { DaemonLog.write("cannot reattach \(name): \(error)") }
        }
        return attached
    }

    public func handle(_ request: RPCRequest) async -> RPCResponse {
        let id = request.id ?? .null
        do { return RPCResponse(id: id, result: try await call(request.method, request.params ?? [:])) } catch let e as RPCError {
            return RPCResponse(id: id, error: e)
        } catch {
            let message = error is CocoaError ? error.localizedDescription : "\(error)"
            if case GuestServiceError.remote(GuestErrorCode.noUser, _) = error { return RPCResponse(id: id, error: RPCError(code: RPCError.noUser, message: message)) }
            return RPCResponse(id: id, error: RPCError(code: RPCError.failed, message: message))
        }
    }

    /// The harness profiles a VM's `harnesses` name.
    private var harnessProfiles = HarnessProfile.all
    /// viogpudo's files for `vm.display`, from the media cache.
    private var displayDriverFiles: @Sendable () throws -> [String: Data] = { try WindowsMedia().displayDriver() }
    private var sendsPointerImage: @Sendable (String) -> Bool = { VirtualMachine.sendsPointerImage(qemu: $0) }
    private var installedQEMU: @Sendable () -> String? = { try? VirtualMachine.findQEMU() }
    func setInstalledQEMUForTesting(_ path: String?) { installedQEMU = { path } }
    func setSendsPointerImageForTesting(_ sends: @escaping @Sendable (String) -> Bool) { sendsPointerImage = sends }
    func setHarnessProfilesForTesting(_ profiles: [HarnessProfile]) { harnessProfiles = profiles }
    func attachMachineForTesting(_ machine: any Machine) async { await runtime(machine.config.name).attachForTesting(machine) }
    func setDisplayDriverForTesting(_ files: @escaping @Sendable () throws -> [String: Data]) { displayDriverFiles = files }

    func guestServiceForTesting(_ name: String) async -> VMGuestService? { await guestService(name) }

    /// Whether any VM runs now, however it was started or stopped.
    public func anyVMRunning() async -> Bool {
        for vm in runtimes.values where await vm.running() != nil { return true }
        return false
    }

    /// Force-stops the running VMs whose drive has gone (`VMRuntime.stopWithoutStorage`). A VM that an earlier call still
    /// stops is left to it.
    public func stopVMsWithoutStorage() async {
        await withTaskGroup(of: Void.self) { group in
            for (name, runtime) in runtimes where storageStops.insert(name).inserted {
                group.addTask {
                    await runtime.stopWithoutStorage()
                    await self.endStorageStop(name)
                }
            }
        }
    }

    private func endStorageStop(_ name: String) { storageStops.remove(name) }

    /// Every guest's clock may have stood still while the Mac slept.
    public func hostWoke() async {
        for vm in runtimes.values { await vm.guestService()?.hostWoke() }
    }

    private func call(_ method: String, _ params: JSONValue) async throws -> JSONValue {
        switch method {
        case Method.daemonInfo:
            return try JSONValue(encoding: Results.DaemonInfo(protocolVersion: DaemonProtocol.version, instanceID: instanceID))
        case Method.vmList:
            var vms: [Results.VMInfo] = []
            for name in home.vmNames() { vms.append(await info(name)) }
            return try JSONValue(encoding: Results.List(vms: vms))
        case Method.vmStatus:
            return try JSONValue(encoding: await info(try resolve(params.decode(Params.VM.self).vm), countingRecords: true))
        case Method.vmConfigure:
            let p = try params.decode(Params.Configure.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) {
                try await self.configureVM(
                    name, cpus: p.cpus, memory: p.memory, diskSize: p.diskSize, balloon: p.balloon,
                    addForwards: p.addForwards ?? [], removeForwards: p.removeForwards ?? [], requireChange: true)
                return try JSONValue(encoding: await self.info(name))
            }
        case Method.vmIsolate:
            let p = try params.decode(Params.Isolate.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) {
                try await self.setIsolated(name, p.isolated)
                return try JSONValue(encoding: await self.info(name))
            }
        case Method.vmDNS:
            let p = try params.decode(Params.DNS.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) {
                try JSONValue(encoding: try await self.setDNS(name, servers: p.servers))
            }
        case Method.vmSSH:
            let p = try params.decode(Params.SSH.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) {
                try JSONValue(encoding: try await self.configureSSH(name, port: p.port))
            }
        case Method.vmDisplay:
            let p = try params.decode(Params.Display.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) { try JSONValue(encoding: try await self.display(self.home.loadConfig(name)).configure(p.display, guest: self.guestService(name)) { try self.requireControl(name) }) }
        case Method.vmHostPointer:
            let p = try params.decode(Params.HostPointer.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) { try JSONValue(encoding: try await self.setHostPointer(name, on: p.on)) }
        case Method.vmBalloon:
            let p = try params.decode(Params.Balloon.self)
            let name = try resolve(p.vm)
            // A change waits for a start or stop under way; a report does not.
            guard p.size != nil || p.auto == true else { return try JSONValue(encoding: try await balloon(name, size: nil, auto: false)) }
            return try await exclusive(name) { try JSONValue(encoding: try await self.balloon(name, size: p.size, auto: p.auto == true)) }
        case Method.guestServiceCheck:
            let p = try params.decode(Params.GuestService.self)
            let name = try resolve(p.vm)
            try requireControl(name)
            let current = await info(name)
            do { _ = try GuestServiceUpdate.requireReadyGuestService(current) } catch {
                return try JSONValue(encoding: Results.GuestServiceCheck(state: "unknown", currentVersion: current.agent?.version, targetVersion: current.agent?.update?.targetVersion, problem: "\(error)"))
            }
            return try JSONValue(encoding: await agent(name).1.checkGuestService(binary: p.binary))
        case Method.guestServiceUpdate:
            let p = try params.decode(Params.GuestService.self)
            let name = try resolve(p.vm)
            try requireControl(name)
            return try await exclusive(name) {
                _ = try GuestServiceUpdate.requireReadyGuestService(await self.info(name))
                let a = try await self.agent(name).1
                return try JSONValue(encoding: await a.updateGuestService(p, home: self.home))
            }
        case Method.vmStart:
            let name = try resolve(params.decode(Params.VM.self).vm)
            return try await exclusive(name) {
                let warning = await self.startWarning(name)
                try await self.startVM(name)
                var started = await self.info(name)
                started.warning = warning
                return try JSONValue(encoding: started)
            }
        case Method.egressList:
            let name = try resolve(params.decode(Params.Egress.self).vm)
            return try JSONValue(encoding: Self.egressResult(name, try isolatedConfig(name)))
        case Method.egressAllow, Method.egressRemove:
            let p = try params.decode(Params.Egress.self)
            let name = try resolve(p.vm)
            guard let hosts = p.hosts, !hosts.isEmpty else { throw RPCError(code: RPCError.invalidParams, message: "hosts: name at least one host") }
            let allow = method == Method.egressAllow
            return try JSONValue(encoding: try await Self.egressResult(editEgress(name, .allowlist(hosts, allow: allow, mcp: p.mcp == true, private: p.private == true))))
        case Method.egressMCP:
            let p = try params.decode(Params.EgressMCP.self)
            return try JSONValue(encoding: try await Self.egressResult(editEgress(resolve(p.vm), .mcpEdits(p.enabled))))
        case Method.egressMode:
            let p = try params.decode(Params.EgressMode.self)
            let name = try resolve(p.vm)
            let saved = try await editEgress(name, .mode(open: p.open, allowPlainSecrets: p.allowPlainSecrets == true))
            try await guestFollows([saved])
            return try JSONValue(encoding: Self.egressResult(saved))
        case Method.peerList:
            let vm = try params.decode(Params.Peer.self).vm
            return try JSONValue(encoding: await peerGrants(of: vm.map { try resolve($0) }))
        case Method.peerAllow:
            let p = try params.decode(Params.Peer.self)
            return try JSONValue(encoding: try await allowPeer(p))
        case Method.peerRemove:
            let p = try params.decode(Params.Peer.self)
            return try JSONValue(encoding: try await removePeer(p))
        case Method.peerLog:
            let p = try params.decode(Params.PeerLogRead.self)
            let path = try home.loadConfig(resolve(p.vm)).peerLogPath
            let limit = min(max(p.limit ?? Params.EgressLogRead.defaultLimit, 1), Params.EgressLogRead.maxLimit)
            let page = await Blocking.run { RecordLog<PeerRecord>.read(path: path, cursor: p.cursor, limit: limit) }
            return try JSONValue(encoding: Results.PeerLogPage(records: page.records, cursor: page.cursor))
        case Method.trustList:
            let name = try resolve(params.decode(Params.Trust.self).vm)
            return try JSONValue(encoding: Self.trustResult(name, try isolatedConfig(name, linux: true)))
        case Method.trustAdd, Method.trustRemove:
            let p = try params.decode(Params.Trust.self)
            let name = try resolve(p.vm)
            guard let label = p.name else { throw RPCError(code: RPCError.invalidParams, message: "name: name the certificate") }
            let edit: VMConfig.Egress.Edit
            if method == Method.trustAdd {
                guard let pem = p.certificate else { throw RPCError(code: RPCError.invalidParams, message: "certificate: give the PEM text") }
                do { edit = .trust(try TrustedCertificate.make(name: label, pem: pem)) } catch { throw RPCError(code: RPCError.failed, message: error.description) }
            } else { edit = .untrust(name: label) }
            let saved = try await editEgress(name, edit, linux: true)
            try await guestFollows([saved])
            return try JSONValue(encoding: Self.trustResult(name, saved.config))
        case Method.secretSet, Method.secretSource:
            let p = try params.decode(Params.Secret.self)
            guard let name = p.name else { throw RPCError(code: RPCError.invalidParams, message: "name: name the secret") }
            var forge: Forge?
            if let f = p.forge {
                guard let parsed = Forge(rawValue: f) else {
                    throw RPCError(code: RPCError.invalidParams, message: "forge \(f): use \(Forge.allCases.map(\.rawValue).joined(separator: " or "))")
                }
                forge = parsed
            }
            if method == Method.secretSet {
                try await secrets.set(name, hosts: p.hosts ?? [], value: p.value ?? "", forge: forge)
            } else {
                try await secrets.source(name, hosts: p.hosts ?? [], command: p.command ?? [], forge: forge)
            }
            let holders = home.vmNames().compactMap { try? home.loadConfig($0) }.filter { $0.egress?.secrets?.contains(name) == true }
            try await guestFollows(holders.map { SavedSettings(unchanged: $0, requests: [.secretValues]) })
            return try JSONValue(encoding: try await secrets.definition(name)?.summary)
        case Method.secretList:
            return try JSONValue(encoding: Results.Secrets(secrets: try await secrets.list().map(\.summary)))
        case Method.secretRemove:
            let p = try params.decode(Params.Secret.self)
            guard let name = p.name else { throw RPCError(code: RPCError.invalidParams, message: "name: name the secret") }
            guard let deleted = try await secrets.definition(name) else { throw RPCError(code: RPCError.failed, message: "no secret named \(name)") }
            // Taken from every VM first and deleted last: one that fails halfway can be run again, and no VM keeps a
            // grant that a later secret of the same name would fill.
            var holders: [String] = []
            for vm in home.vmNames() {
                do { if try home.loadConfig(vm).egress?.secrets?.contains(name) == true { holders.append(vm) } } catch {
                    throw RPCError(code: RPCError.failed, message: "the secret was kept: cannot tell whether VM \(vm) has it: \(error)")
                }
            }
            var saved: [SavedSettings] = []
            do {
                for vm in holders {
                    do { saved.append(try await editEgress(vm, .forget(name: name), linux: true, deleted: deleted)) } catch {
                        throw RPCError(code: RPCError.failed, message: "the secret was kept: taking it from VM \(vm): \(error)")
                    }
                }
                _ = try await secrets.remove(name)
            } catch {
                // A guest already without the grant must not go on holding the value.
                _ = try? await guestFollows(saved)
                throw error
            }
            try await guestFollows(saved)
            return .object([:])
        case Method.secretGrant, Method.secretRevoke:
            let p = try params.decode(Params.SecretGrant.self)
            let name = try resolve(p.vm)
            guard let names = p.names, !names.isEmpty else { throw RPCError(code: RPCError.invalidParams, message: "names: name at least one secret") }
            if method == Method.secretGrant {
                let defined = Set(try await secrets.list().map(\.name))
                let unknown = names.filter { !defined.contains($0) }
                guard unknown.isEmpty else {
                    throw RPCError(code: RPCError.failed, message: "no secret named \(unknown.joined(separator: ", ")): define it with glov secret set or glov secret source")
                }
            }
            let edit: VMConfig.Egress.Edit =
                method == Method.secretGrant ? .grant(names: names, allowPlainSecrets: p.allowPlainSecrets == true) : .revoke(names: names)
            let saved = try await editEgress(name, edit, linux: true)
            try await guestFollows([saved])
            return try JSONValue(encoding: try await secretGrants(name))
        case Method.secretLogin:
            let p = try params.decode(Params.SecretLogin.self)
            return try JSONValue(encoding: try await login(try resolve(p.vm), p.harness, value: p.value))
        case Method.secretLogout:
            let p = try params.decode(Params.SecretLogin.self)
            return try JSONValue(encoding: try await logout(try resolve(p.vm), p.harness))
        case Method.secretRepos:
            let p = try params.decode(Params.SecretRepos.self)
            let name = try resolve(p.vm)
            func patterns(_ texts: [String]?) throws -> [String] {
                try (texts ?? []).map { text in
                    guard let pattern = RepoPattern(text) else {
                        throw RPCError(code: RPCError.invalidParams, message: "repository \(text): give <host>/<owner>/<repo> or <host>/<group>/*")
                    }
                    return pattern.text
                }
            }
            let add = try patterns(p.add), remove = try patterns(p.remove)
            if add.isEmpty && remove.isEmpty {
                return try JSONValue(encoding: Results.SecretRepos(vm: name, repos: try isolatedConfig(name, linux: true).egress?.repos ?? []))
            }
            let saved = try await editEgress(name, .repos(add: add, remove: remove), linux: true)
            return try JSONValue(encoding: Results.SecretRepos(vm: name, repos: saved.config.egress?.repos ?? []))
        case Method.secretGrants:
            let p = try params.decode(Params.SecretGrant.self)
            let name = try resolve(p.vm)
            _ = try isolatedConfig(name, linux: true)
            return try JSONValue(encoding: try await secretGrants(name))
        case Method.egressLog:
            let p = try params.decode(Params.EgressLogRead.self)
            let config = try isolatedConfig(try resolve(p.vm))
            let limit = min(max(p.limit ?? Params.EgressLogRead.defaultLimit, 1), Params.EgressLogRead.maxLimit)
            let page = await Blocking.run { EgressLog.read(path: config.egressLogPath, cursor: p.cursor, deniedOnly: p.denied ?? false, limit: limit) }
            return try JSONValue(encoding: Results.EgressLogPage(records: page.records, cursor: page.cursor))
        case Method.vmStats:
            return try JSONValue(encoding: await stats(try params.decode(Params.Stats.self).vm))
        case Method.vmStop:
            let p = try params.decode(Params.Stop.self)
            let name = try resolve(p.vm)
            try await runtime(name).powerOff(force: p.force == true)
            return try JSONValue(encoding: await info(name))
        case Method.vmReboot:
            let p = try params.decode(Params.Reboot.self)
            return try JSONValue(encoding: await rebootVM(try resolve(p.vm), timeout: p.timeout ?? Params.Reboot.defaultTimeout, force: p.force == true))
        case Method.snapshotList:
            let name = try resolve(params.decode(Params.VM.self).vm)
            return try await exclusive(name) { try JSONValue(encoding: Results.SnapshotList(snapshots: try await self.runtime(name).snapshots())) }
        case Method.snapshotCreate:
            let p = try params.decode(Params.Snapshot.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) {
                try await self.runtime(name).takeSnapshot(p.name)
                return try JSONValue(encoding: Results.SnapshotList(snapshots: try await self.runtime(name).snapshots()))
            }
        case Method.snapshotRevert:
            let p = try params.decode(Params.Snapshot.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) {
                if let started = try await self.runtime(name).revert(to: p.name, mcp: p.mcp == true, profiles: self.harnessProfiles) {
                    await self.install(name).follow(started)
                }
                return try JSONValue(encoding: await self.info(name))
            }
        case Method.snapshotDelete:
            let p = try params.decode(Params.Snapshot.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) {
                try await self.runtime(name).deleteSnapshot(p.name)
                return try JSONValue(encoding: Results.SnapshotList(snapshots: try await self.runtime(name).snapshots()))
            }
        case Method.vmWait:
            let p = try params.decode(Params.Wait.self)
            guard p.state == "running" || p.state == "guest-ready" else {
                throw RPCError(code: RPCError.invalidParams, message: "state must be \"running\" or \"guest-ready\"")
            }
            let deadline = ContinuousClock.now + .seconds(try Self.seconds(p.timeout ?? 60))
            if p.state == "guest-ready" {
                // Looked up each time: a VM created isolated restarts at the end of its install, with a new one.
                var (name, agent) = try await agent(p.vm, control: false)
                while true {
                    // During a Windows install the Guest Service answers before setup.ps1 is done: ready means the install finished.
                    let pending = try await install(name).pending()
                    if !pending { agent = try await self.agent(name, control: false).1 }
                    if !pending, await agent.isReady { break }
                    if ContinuousClock.now >= deadline, pending {
                        throw RPCError(
                            code: RPCError.failed,
                            message: "timed out waiting for the Windows install of VM \(name) (installing; it takes 10 to 15 minutes, at most 60): call vm_wait again, or screenshot to watch")
                    }
                    if ContinuousClock.now >= deadline {
                        let status = await agent.status()
                        throw RPCError(
                            code: RPCError.failed,
                            message: "timed out waiting for the Guest Service (\(status.state)\(status.problem.map { ": " + $0 } ?? "")); a guest can need minutes to boot (Linux: cloud-init installs the Guest Service on first boot), and the Guest Service must be installed in it")
                    }
                    try await Task.sleep(for: .milliseconds(100))
                }
                var ready = await info(name)
                ready.agent = await agent.status()
                return try JSONValue(encoding: ready)
            }
            let (name, vm) = try await runningMachine(p.vm)
            while true {
                if await vm.guestIsRunning() { break }
                if ContinuousClock.now >= deadline { throw RPCError(code: RPCError.failed, message: "timed out waiting for the VM to be running") }
                try await Task.sleep(for: .milliseconds(250))
            }
            return try JSONValue(encoding: await info(name))
        case Method.screenshot:
            let p = try params.decode(Params.Screenshot.self)
            let shot = try await console(p.vm, input: false).screenshot(
                maxWidth: p.maxWidth, region: p.region.map { PixelRect(x: $0.x, y: $0.y, width: $0.width, height: $0.height) },
                separatePointer: p.separatePointer == true)
            return try JSONValue(encoding: Results.Screenshot(
                png: shot.png.base64EncodedString(), width: shot.size.width, height: shot.size.height,
                frameWidth: shot.frame.width, frameHeight: shot.frame.height,
                pointer: shot.pointer.map { .init(png: try $0.png().base64EncodedString(), hotX: $0.hotX, hotY: $0.hotY) }))
        case Method.screenFit:
            let p = try params.decode(Params.ScreenFit.self)
            let (name, agent) = try await agent(p.vm)
            return try await JSONValue(encoding: display(home.loadConfig(name)).fit(width: p.width, height: p.height, guest: agent))
        case Method.execRun:
            let p = try params.decode(Params.Exec.self)
            return try JSONValue(encoding: try await agent(p.vm).1.execRun(p))
        case Method.execStart:
            let p = try params.decode(Params.Exec.self)
            return try JSONValue(encoding: try await agent(p.vm).1.execStart(p))
        case Method.execRead:
            let p = try params.decode(Params.ExecRead.self)
            return try JSONValue(encoding: try await agent(p.vm, reading: true).1.execRead(p))
        case Method.execKill:
            let p = try params.decode(Params.ExecKill.self)
            try await agent(p.vm).1.execKill(p)
            return try ok()
        case Method.fileRead:
            let p = try params.decode(Params.FileRead.self)
            return try JSONValue(encoding: try await agent(p.vm).1.fileRead(p))
        case Method.fileWrite:
            let p = try params.decode(Params.FileWrite.self)
            return try JSONValue(encoding: try await agent(p.vm).1.fileWrite(p))
        case Method.copyToVM:
            let p = try params.decode(Params.CopyToVM.self)
            let (name, agent) = try await agent(p.vm)
            return try JSONValue(encoding: await agent.copyToVM(p, current: try home.loadConfig(name)))
        case Method.copyFromVM:
            let p = try params.decode(Params.CopyFromVM.self)
            let (name, agent) = try await agent(p.vm)
            return try JSONValue(encoding: await agent.copyFromVM(p, current: try home.loadConfig(name)))
        case Method.shareSync:
            let p = try params.decode(Params.ShareSync.self)
            return try JSONValue(encoding: await shareSync(p))
        case Method.shareStatus:
            let p = try params.decode(Params.ShareStatus.self)
            let (name, agent) = try await agent(p.vm)
            if let share = p.share { _ = try home.loadConfig(name).share(try ShareReference.parse(share).0) }
            return try JSONValue(encoding: Results.ShareStatus(syncs: await agent.shareStatus(p.share.map { try ShareReference.parse($0).0 })))
        case Method.click:
            let p = try params.decode(Params.Click.self)
            try Self.checkInput(points: [p.x, p.y], clicks: p.count ?? 1)
            try await console(p.vm).click(x: p.x, y: p.y, button: p.button ?? "left", count: p.count ?? 1)
            return try ok()
        case Method.move:
            let p = try params.decode(Params.Move.self)
            try Self.checkInput(points: [p.x, p.y])
            try await console(p.vm).move(x: p.x, y: p.y)
            return try ok()
        case Method.drag:
            let p = try params.decode(Params.Drag.self)
            try Self.checkInput(points: [p.fromX, p.fromY, p.toX, p.toY])
            try await console(p.vm).drag(fromX: p.fromX, fromY: p.fromY, toX: p.toX, toY: p.toY, button: p.button ?? "left")
            return try ok()
        case Method.type:
            let p = try params.decode(Params.TypeText.self)
            try await console(p.vm).type(p.text)
            return try ok()
        case Method.key:
            let p = try params.decode(Params.Key.self)
            try await console(p.vm).key(p.key)
            return try ok()
        case Method.scroll:
            let p = try params.decode(Params.Scroll.self)
            try Self.checkInput(points: [p.x, p.y], ticks: [p.dx ?? 0, p.dy ?? 0])
            try await console(p.vm).scroll(x: p.x, y: p.y, dx: p.dx ?? 0, dy: p.dy ?? 0)
            return try ok()
        default:
            throw RPCError(code: RPCError.methodNotFound, message: "unknown method \(method)")
        }
    }

    /// VM `name`'s runtime, which also a stopped VM has.
    private func runtime(_ name: String) -> VMRuntime {
        if let runtime = runtimes[name] { return runtime }
        let runtime = VMRuntime(name: name, host: .init(
            home: home, engine: { [self] in engine($0) }, guestServiceDirectory: guestServiceDirectory, clock: clock,
            desiredState: { [self] in desiredState($0) }))
        runtimes[name] = runtime
        return runtime
    }

    private func exclusive<T: Sendable>(_ name: String, _ body: @Sendable () async throws -> T) async throws -> T {
        try await runtime(name).exclusive(body)
    }

    /// The channel to `name`'s Guest Service; nil while the VM is stopped or has it disabled.
    private func guestService(_ name: String) async -> VMGuestService? { await runtimes[name]?.guestService() }

    private func configureVM(
        _ name: String, cpus: Int?, memory: String?, diskSize: String?, balloon: Bool? = nil,
        addForwards: [VMConfig.PortForward] = [], removeForwards: [Int] = [], requireChange: Bool
    ) async throws {
        if await machineIfRunning(name) != nil {
            throw ProvisionError("stop VM \(name) before reconfiguring CPU, memory, disk size, balloon or port forwards")
        }
        try await runtime(name).requireAttached()
        // The VM is stopped: the markers `GlovHome.change` leaves carry a grown disk to the guest's next session.
        _ = try await Blocking.run { [self] in
            try home.change(name) { config, requests in
                try GlovHome.requireStorage(config)
                let outcome = try VMConfigurator().configure(
                    config, cpus: cpus, memory: memory, diskSize: diskSize, balloon: balloon,
                    addForwards: addForwards, removeForwardHostPorts: removeForwards, requireChange: requireChange)
                config = outcome.config
                if outcome.grewQEMUDisk { requests.insert(.diskGrew) }
            }
        }
    }

    private func setDNS(_ name: String, servers: [String]) async throws -> Results.DNS {
        let current = try home.loadConfig(name)
        if let refusal = engine(current).refusal(.dns, vm: name) { throw refusal }
        let canonical = servers.isEmpty ? [] : try VMConfig.parseDNS(servers, allowAuto: false)
        let saved = try await Blocking.run { [self] in
            try home.change(name, requests: [.dnsAgain]) { $0.dns = canonical.isEmpty ? nil : canonical }
        }
        let applied = try await guestFollows([saved])
        return Results.DNS(vm: name, servers: canonical, applied: applied)
    }

    private func setHostPointer(_ name: String, on: Bool) async throws -> Results.HostPointer {
        let current = try home.loadConfig(name)
        if let refusal = engine(current).refusal(.display, vm: name) { throw refusal }
        try WindowsInstall.requireFinished(current)
        if on { try await display(current).requireHostPointer(qemu: installedQEMU(), sendsPointerImage: sendsPointerImage) }
        let saved = try await Blocking.run { [self] in
            try home.change(name, requests: [.hostPointerAgain]) { $0.hostPointer = on }
        }
        let applied = try await guestFollows([saved])
        let restartRequired = if on, await machineIfRunning(name) != nil { await hostPointer(name) != true } else { false }
        return .init(vm: name, on: on, applied: applied, restartRequired: restartRequired)
    }

    /// Whether VM `name`'s Windows is to leave its pointer to the host now: only while its QEMU can tell its shape. Nil,
    /// to leave it alone, also while it runs with ramfb, as during Windows Setup: glovd cannot follow the pointer there,
    /// and the first session on virtio-gpu alone applies the setting.
    private func hostPointer(_ name: String) async -> Bool? {
        guard let on = (try? home.loadConfig(name))?.hostPointer, let vm = await runtime(name).running() as? any DisplaySizeOffering,
            vm.config.displayDevices == [.virtioGPU], let qemu = await vm.runningQEMUPath()
        else { return nil }
        return on && sendsPointerImage(qemu)
    }

    private func configureSSH(_ name: String, port requestedPort: Int?) async throws -> Results.SSH {
        let current = try home.loadConfig(name)
        if let refusal = engine(current).refusal(.sshForward, vm: name) { throw refusal }
        try WindowsInstall.requireFinished(current)
        if let requestedPort, !(1...65535).contains(requestedPort) {
            throw ProvisionError("--ssh-port must be 1-65535")
        }
        let port = try requestedPort ?? current.sshPort ?? WindowsProvisioner.freePort()
        if let clash = current.portForwards.first(where: { $0.host == port }) {
            throw ProvisionError("host port \(port) is already forwarded to guest port \(clash.guest) on VM \(name); pick another --ssh-port or remove the forward first")
        }
        let saved = try await Blocking.run { [self] in
            _ = try WindowsProvisioner.ensureSSHKey(in: current.directory, vmName: name)
            return try home.change(name, requests: [.sshAgain]) { $0.sshPort = port }
        }
        let running = await machineIfRunning(name)
        let restartRequired = running.map { $0.config.sshPort != port } ?? false
        let keyPath = WindowsProvisioner.privateKeyPath(current.directory)
        let applied = try await guestFollows([saved], lead: "saved SSH port \(port)")
        return Results.SSH(vm: name, port: port, keyPath: keyPath, applied: applied, restartRequired: restartRequired)
    }

    /// The display of `config`'s VM (`VMDisplay`), as saved and as it runs now.
    private func display(_ config: VMConfig) async -> VMDisplay {
        VMDisplay(
            home: home, saved: config, running: await runtimes[config.name]?.machine, engine: engine(config), clock: clock, fitWait: screenFitWait,
            driverFiles: displayDriverFiles)
    }

    /// `vm.balloon`: fixes (with `size`) or hands to glovd (`auto`) how much memory a QEMU guest keeps through its
    /// virtio-balloon, saving the choice in vm.json for every start, and reports it.
    private func balloon(_ name: String, size: String?, auto: Bool) async throws -> Results.Balloon {
        var config = try home.loadConfig(name)
        if let refusal = engine(config).refusal(.balloon, vm: name) { throw refusal }
        guard let configured = config.memoryBytes else { throw ProvisionError("cannot read VM \(name)'s memory \(config.memory)") }
        var fixed: UInt64?
        if let size {
            guard let bytes = VMConfig.bytes(size) else { throw ProvisionError("cannot read size \(size)") }
            guard bytes <= configured else {
                throw ProvisionError("size \(size) is more than VM \(name)'s memory (\(config.memory)); give at most \(config.memory)")
            }
            fixed = bytes
        }
        guard config.balloon else {
            throw ProvisionError(
                "VM \(name) has no balloon device: glov vm stop \(name), glov vm configure \(name) --balloon on, then glov vm start \(name)")
        }
        let vm = await runningVM(name)
        if let vm {
            let qemu = await vm.runningQEMUPath()
            let supported = await Blocking.run { qemu.map(VirtualMachine.supportsBalloon(qemu:)) ?? false }
            guard supported else {
                throw ProvisionError(
                    "VM \(name) runs on a QEMU (\(qemu ?? "unknown")) that does not give the memory a balloon takes back to macOS: "
                        + "brew install akunzai/tap/glov-qemu, then restart the VM (glov vm stop \(name), glov vm start \(name))")
            }
        }
        if fixed != nil || auto {
            let home = home
            let fixed = fixed
            await runtime(name).stopBalloon()
            config = try await Blocking.run {
                try home.update(name) { c in
                    c.balloonAuto = auto
                    c.balloonTarget = fixed.flatMap { $0 < configured ? $0 : nil }
                }
            }
            if let vm {
                var actual: UInt64?
                do {
                    // A fixed size is sent here so a guest without the device is reported now, not in the log.
                    if let fixed { try await QMPBalloon(vm: vm).setTarget(fixed) }
                    else { actual = try await QMPBalloon(vm: vm).actual() }
                } catch QMPError.command(let cls, let desc) where cls == "DeviceNotActive" || desc.contains("No balloon device") {
                    throw ProvisionError(
                        "VM \(name) was started without its balloon device: restart it (glov vm stop \(name), glov vm start \(name))")
                }
                await runtime(name).startBalloon(config, resuming: true, actual: actual)
            }
        }
        let mode = config.balloonAuto ? "auto" : "fixed"
        guard let vm else {
            // Auto starts with all of it.
            return Results.Balloon(vm: name, memory: nil, configured: configured, target: config.balloonAuto ? nil : config.balloonTarget, mode: mode)
        }
        let actual: UInt64
        do { actual = try await QMPBalloon(vm: vm).actual() } catch QMPError.command(let cls, let desc)
            where cls == "DeviceNotActive" || desc.contains("No balloon device")
        {
            throw ProvisionError("VM \(name) was started without its balloon device: restart it (glov vm stop \(name), glov vm start \(name))")
        }
        guard let controller = await runtime(name).balloon else {
            return Results.Balloon(vm: name, memory: actual, configured: configured, target: config.balloonTarget, mode: mode)
        }
        let target = await controller.currentTarget
        return Results.Balloon(
            vm: name, memory: actual, configured: configured, target: target < configured ? target : nil, mode: mode,
            reason: config.balloonAuto ? await controller.reason : nil, used: await controller.used,
            pressure: await controller.lastPressure?.rawValue)
    }

    /// Starts (or reattaches to) the VM, and watches the Windows install it is in.
    private func startVM(_ name: String) async throws { await install(name).follow(try await runtime(name).start()) }

    /// VM `name`'s Windows install, also when it has none.
    private func install(_ name: String) -> WindowsInstallRun {
        if let install = installs[name] { return install }
        let install = WindowsInstallRun(vm: runtime(name), home: home, timing: installTiming, clock: clock, check: installCheck) {
            [self] saved in _ = try? await guestFollows([saved])
        }
        installs[name] = install
        return install
    }

    /// Returns once the watched install of `name` ended.
    func installEndedForTesting(_ name: String) async { await install(name).ended() }

    /// `vm.reboot`: restarts the guest and returns once a Guest Service from a new boot is ready, so a caller never takes
    /// the old boot for the new one. A Windows (QEMU) guest restarts itself through `power.reboot` (a real restart, never
    /// a Fast Startup shutdown; the QEMU process stays); a Linux (VZ) guest is stopped with ACPI and started again by the
    /// host, which needs no Guest Service and so also restarts a guest whose Guest Service is not answering (a guest that
    /// reboots itself would stay in the same VZ process). Only the restart holds the VM's lock: the wait
    /// leaves `vm stop` free. On timeout nothing is forced, and the error says whether a Windows guest got as far as
    /// resetting the machine (`RebootWatch`).
    private func rebootVM(_ name: String, timeout: Double, force: Bool) async throws -> Results.VMInfo {
        guard timeout.isFinite, timeout > 0 else { throw RPCError(code: RPCError.invalidParams, message: "timeout must be a positive number of seconds") }
        let (previous, watch): (String?, RebootWatch?) = try await exclusive(name) {
            let runtime = await self.runtime(name)
            let vm = try await runtime.requireRunning()
            let config = try self.home.loadConfig(name)
            try WindowsInstall.requireFinished(config)
            let manual = "'glov vm stop \(name)' (with --force if it does not stop) and 'glov vm start \(name)'"
            guard config.guestService, let agent = await runtime.guestService() else {
                throw RPCError(code: RPCError.failed, message: "VM \(name) has the Guest Service disabled, so a reboot cannot tell when the new boot is ready; restart it with \(manual)")
            }
            let status = await agent.status()
            let previous = status.state == "ready" ? status.bootId : nil
            if self.engine(vm.config).reboot == .host {
                try self.home.checkBeforeStart(config)  // while the VM still runs
                try await agent.prepareReboot(force: force)
                await runtime.stop(timeout: .seconds(60))
                try await self.startVM(name)
                return (previous, nil)
            }
            // Never a hard reset: without a Guest Service to ask, the caller decides how to restart.
            guard status.state == "ready" else {
                throw RPCError(
                    code: RPCError.failed,
                    message: "the Guest Service of VM \(name) is not ready (\(status.state)\(status.problem.map { ": " + $0 } ?? "")), so it cannot restart Windows; restart the VM with \(manual)")
            }
            try await agent.prepareReboot(force: force)
            let watch = await RebootWatch(vm, log: DaemonLog.vm(name))
            try await agent.requestReboot()
            return (previous, watch)
        }
        let deadline = ContinuousClock.now + .seconds(try Self.seconds(timeout))
        while true {
            guard await machineIfRunning(name) != nil else {
                throw RPCError(code: RPCError.failed, message: "VM \(name) stopped while rebooting; start it with 'glov vm start \(name)'")
            }
            let status = await guestService(name)?.status()
            if let status, status.state == "ready", status.bootId != previous {
                var rebooted = await info(name)
                rebooted.agent = status
                return rebooted
            }
            if ContinuousClock.now >= deadline - .seconds(1) { watch?.sampleCPU() }
            if ContinuousClock.now >= deadline {
                let seen = watch?.summary().map { ": \($0)" } ?? ""
                let current = await info(name)
                let agent = current.agent ?? status
                let state = (agent?.state ?? "stopped") + (agent?.problem.map { ": " + $0 } ?? "")
                    + (agent?.state == "ready" ? ", still the boot from before the reboot" : "")
                throw RPCError(
                    code: RPCError.failed,
                    message: "VM \(name) did not finish rebooting within \(timeout.formatted()) s (VM \(current.state), Guest Service \(state))\(seen); look at the guest with 'glov vm screenshot \(name) -o <file>' before deciding on 'glov vm stop --force \(name)'")
            }
            try await Task.sleep(for: .milliseconds(100))
        }
    }

    /// How long `screen.fit` waits for the guest's driver to list an offered size.
    var screenFitWait = Duration.seconds(3)

    /// The running QEMU machine of `name`, if any.
    private func runningVM(_ name: String) async -> VirtualMachine? {
        await machineIfRunning(name) as? VirtualMachine
    }

    /// Powers off every VM that runs inside this process (VZ), which would otherwise die with it. QEMU VMs keep running.
    public func stopInProcessVMs(timeout: Duration) async {
        await withTaskGroup(of: Void.self) { group in
            for runtime in runtimes.values {
                guard let vm = await runtime.machine, engine(vm.config).runsInDaemon else { continue }
                group.addTask { await vm.stop(timeout: timeout) }
            }
        }
    }

    /// The engine that runs `config`'s VM.
    private nonisolated func engine(_ config: VMConfig) -> any VMEngine {
        guard let engine = engines[config.engine] else { preconditionFailure("no VM engine for \(config.engine)") }
        return engine
    }

    /// The machine of `name` while it runs.
    private func machineIfRunning(_ name: String) async -> (any Machine)? { await runtimes[name]?.running() }

    private func ok() throws -> JSONValue { try JSONValue(encoding: Results.OK()) }

    private func resolve(_ reference: String) throws -> String { try home.resolve(reference) }

    /// A connection to the SSH relay of a running VZ VM's Guest Service (`SSHRelay`), as a blocking descriptor the caller owns.
    func openSSH(_ reference: String) async throws -> Int32 {
        let name = try resolve(reference)
        let config = try home.loadConfig(name)
        if let refusal = engine(config).refusal(.sshRelay, vm: name) { throw refusal }
        guard let vm = await machineIfRunning(name) as? any VsockMachine else {
            throw RPCError(code: RPCError.failed, message: "VM \(name) is not running; start it with glov vm start \(name)")
        }
        do { return try await vm.connect(port: VZConfiguration.sshPort) } catch GuestServiceError.notConnected {
            // Nothing listens there before the Guest Service learned to relay SSH, or while it starts.
            throw RPCError(code: RPCError.failed, message: "VM \(name)'s Guest Service does not relay SSH yet: wait for glov vm wait \(name) guest-ready, or update it with glov vm guest update \(name)")
        }
    }

    /// `name`'s state, with the settings its vm.json holds; `countingRecords` also counts its conversation records (vm.status).
    private func info(_ name: String, countingRecords: Bool = false) async -> Results.VMInfo {
        let config = try? home.loadConfig(name)
        var info = await runState(name, config: config)
        if let config { await addSettings(of: config, to: &info, countingRecords: countingRecords) }
        return info
    }

    /// Whether `name` runs, with its Guest Service and install progress.
    private func runState(_ name: String, config: VMConfig?) async -> Results.VMInfo {
        let install = config?.install
        if await installs[name]?.restarting == true { return .init(name: name, state: "installing", engine: config?.engine.rawValue) }
        if let vm = await machineIfRunning(name) {
            var agent: Results.GuestServiceStatus?
            if let running = await guestService(name) { agent = Self.withMacPressure(await running.status(), mac: MacResources.memory()) } else if config?.guestService == false {
                agent = await unavailableGuestService(config: config, state: "disabled", reason: "Guest Service is disabled")
            }
            var info = Results.VMInfo(
                name: name, state: WindowsInstall.state(running: true, install: install), pid: await vm.processID, agent: agent,
                engine: vm.config.engine.rawValue, installFailure: install?.failure)
            if info.state == "installing", let started = install?.started {
                info.install = await self.install(name).progress(started: started, guestReady: agent?.state == "ready")
            }
            return info
        }
        if let config, let pid = await runtime(name).unattached() {
            let reason = "glovd is not connected to the VM: glov vm start \(name) tries again, glov vm stop --force \(name) ends it"
            var agent = await unavailableGuestService(config: config, state: config.guestService ? "connecting" : "disabled", reason: reason)
            agent.problem = reason
            return .init(
                name: name, state: WindowsInstall.state(running: true, install: install), pid: pid, agent: agent, engine: config.engine.rawValue,
                installFailure: install?.failure)
        }
        if let config, let missing = GlovHome.missingStorage(config) {
            var agent = await unavailableGuestService(config: config, state: "stopped", reason: "VM is not running")
            agent.problem = "\(missing) is not there; connect its drive"
            return .init(name: name, state: "storage unavailable", agent: agent, engine: config.engine.rawValue)
        }
        let state = WindowsInstall.state(running: false, install: install)
        return .init(
            name: name, state: state,
            agent: await unavailableGuestService(config: config, state: config?.guestService == false ? "disabled" : "stopped",
                reason: config?.guestService == false ? "Guest Service is disabled" : "VM is not running"),
            engine: config?.engine.rawValue,
            installFailure: install?.failure ?? (state == "install-failed" ? "interrupted" : nil))
    }

    /// What `glov vm status` shows beside the state, from the daemon's own vm.json (a client's may be another Mac's).
    private func addSettings(of config: VMConfig, to info: inout Results.VMInfo, countingRecords: Bool) async {
        if config.isolated {
            let egress = config.egress ?? .init()
            info.egress = .init(open: egress.open == true, allowed: egress.allow.count)
        }
        if engine(config).refusal(.sshForward, vm: config.name) == nil {
            if let port = config.sshPort { info.ssh = .init(port: port, keyPath: WindowsProvisioner.privateKeyPath(config.directory)) }
            if !config.portForwards.isEmpty { info.forwards = config.portForwards }
        }
        if let dns = config.dns, !dns.isEmpty { info.dns = dns }
        if engine(config).refusal(.display, vm: config.name) == nil {
            info.display = config.effectiveDisplay.rawValue
            info.screenFits = await display(config).screenFits()
        }
        if let share = config.shares.first(where: { $0.name == HarnessSessions.shareName }) {
            info.records = .init(path: share.hostPath)
            // Walks the folder: off the actor.
            if countingRecords, let used = await Blocking.run({ HarnessSessions.usage(share.hostPath) }) {
                info.records?.files = used.files
                info.records?.bytes = used.bytes
            }
        }
    }

    /// An unresponsive Guest Service on a Mac under memory pressure is most likely starved of memory: its `problem` says so.
    static func withMacPressure(_ status: Results.GuestServiceStatus, mac: MacMemory) -> Results.GuestServiceStatus {
        guard status.state == "unresponsive", let note = MemoryBudget.pressureNote(mac) else { return status }
        var named = status
        named.problem = (status.problem.map { $0 + "; " } ?? "") + note + ", which can starve the guest: see 'glov vm stats'"
        return named
    }

    /// The warning for starting `name` now (`MemoryBudget`), or nil.
    private func startWarning(_ name: String) async -> String? {
        guard let config = try? home.loadConfig(name), let memory = config.memoryBytes else { return nil }
        var running: [(name: String, memory: UInt64)] = []
        for (other, vm) in await runningMachines() where other != name { running.append((other, vm.config.memoryBytes ?? 0)) }
        return MemoryBudget.warning(starting: (name, memory), running: running, mac: MacResources.memory())
    }

    /// `vm.stats` of `reference`, or of every running VM.
    private func stats(_ reference: String?) async throws -> Results.Stats {
        let running = if let reference { [try await runningMachine(reference)] } else { await runningMachines() }
        var subjects: [StatsCollector.Subject] = []
        for (name, vm) in running {
            let config = vm.config
            let (pid, problem) = await engine(config).process(of: vm)
            let agent = await guestService(name), enabled = config.guestService
            var subject = StatsCollector.Subject(config: config, pid: pid, macProblem: problem) {
                guard let agent else { return (nil, enabled ? "Guest Service is not connected" : "Guest Service is disabled") }
                return await agent.guestStats()
            }
            // The device is the running VM's; the mode is vm.json's, which `vm balloon` changes while the VM runs.
            if config.balloon, let qemu = vm as? VirtualMachine {
                let saved = (try? home.loadConfig(name)) ?? config
                subject.balloonMode = saved.balloonAuto ? "auto" : saved.balloonTarget != nil ? "fixed" : nil
                subject.balloon = { try? await QMPBalloon(vm: qemu).actual() }
            }
            subjects.append(subject)
        }
        return await StatsCollector.collect(subjects, mac: MacResources.memory())
    }

    private func unavailableGuestService(config: VMConfig?, state: String, reason: String) async -> Results.GuestServiceStatus {
        let os = config.map { engine($0).guestOS } ?? "windows"
        let version = try? await Blocking.run { [guestServiceDirectory] in try GuestServiceDistribution.target(os: os, directory: guestServiceDirectory).version }
        return .init(state: state, os: os, update: .init(state: "unknown", targetVersion: version, problem: reason))
    }

    /// Every running VM's machine, by name.
    private func runningMachines() async -> [(String, any Machine)] {
        var running: [(String, any Machine)] = []
        for (name, runtime) in runtimes.sorted(by: { $0.key < $1.key }) {
            if let vm = await runtime.running() { running.append((name, vm)) }
        }
        return running
    }

    /// What `config`'s guest is to be set to at each Guest Service session, read when it is asked for.
    private nonisolated func desiredState(_ config: VMConfig) -> GuestReconciler.DesiredState {
        let name = config.name
        let home = home
        var desired = GuestReconciler.DesiredState(
            tmpfsSecrets: { [weak self] in await self?.tmpfsSecretValues(name) ?? nil },
            harnessMode: { [weak self] in await self?.harnessMode(name) ?? nil },
            allowWindowsSetup: { (try? home.loadConfig(name))?.install == nil }
        )
        if config.egress != nil {
            desired.gitSignIns = { [weak self] in await self?.gitSignIns(name) ?? nil }
            // Nil (no config to read) skips the sync; an empty list empties the guest's store.
            desired.trust = {
                guard let config = try? home.loadConfig(name) else { return nil }
                return config.egress?.trust ?? []
            }
        }
        if engine(config).refusal(.dns, vm: name) == nil {
            desired.dns = {
                guard let config = try? home.loadConfig(name) else { return nil }
                return config.dns
            }
        }
        if config.engine == .qemu {
            desired.egressProxy = { (try? home.loadConfig(name))?.isolated }
            desired.hostPointer = { [weak self] in await self?.hostPointer(name) }
        }
        return desired
    }

    /// Tests stand in for the VM: these run the channel to its Guest Service without a machine.
    func startGuestServiceForTesting(_ config: VMConfig) async { await runtime(config.name).startGuestService(config) }
    func stopGuestServiceForTesting(_ name: String) async { await runtime(name).stopGuestService() }

    /// Applies `edit` to an isolated VM's egress settings in vm.json through `GlovHome.change`, so no other vm.json writer
    /// (`glov share add` included) loses it, and under the VM's lock so it waits for a snapshot revert. The proxy
    /// re-reads vm.json for every connection, so this applies to the next one; the guest follows with `guestFollows`.
    /// What the edit takes away ends the project setup step that gives it, in the same write (`VMConfig.Project.endSteps`);
    /// `deleted` is a secret whose definition is gone already.
    /// `timeout` in seconds, refused when no Duration holds it: converting it would end glovd, and its VZ VMs.
    static func seconds(_ timeout: Double) throws -> Double {
        guard timeout.magnitude <= 1e9 else { throw RPCError(code: RPCError.invalidParams, message: "timeout: \(timeout) seconds is too long") }
        return timeout
    }

    /// Refuses input whose arithmetic would overflow, which would end glovd too, or that would keep it busy for good.
    static func checkInput(points: [Int], clicks: Int = 1, ticks: [Int] = []) throws {
        guard points.allSatisfy({ $0.magnitude <= 1_000_000 }) else { throw RPCError(code: RPCError.invalidParams, message: "coordinates must be pixels of the screen") }
        guard (0...1000).contains(clicks) else { throw RPCError(code: RPCError.invalidParams, message: "count must be 0 to 1000") }
        guard ticks.allSatisfy({ $0.magnitude <= 1000 }) else { throw RPCError(code: RPCError.invalidParams, message: "a scroll is at most 1000 ticks each way") }
    }

    private func editEgress(
        _ name: String, _ edit: VMConfig.Egress.Edit, linux: Bool = false, requests: Set<GuestSettingChange.Request> = [],
        deleted: SecretDefinition? = nil
    ) async throws -> SavedSettings {
        try await exclusive(name) {
            var definitions = [deleted].compactMap(\.self)
            do { definitions += try await self.secrets.list() } catch {
                DaemonLog.write("\(name): cannot read the secrets, so a git secret taken away ends no setup step: \(error)")
            }
            let git = Set(definitions.filter { $0.forge != nil }.map(\.name))
            let profiles = await self.harnessProfiles
            let tmpfs = await self.tmpfsDeclared(try self.isolatedConfig(name, linux: linux))
            do {
                return try self.home.change(name, requests: requests) {
                    let before = $0.egress ?? .init()
                    let after = try before.applying(edit, vm: name, tmpfs: tmpfs)
                    $0.egress = after
                    $0.project?.endSteps(from: before, to: after, profiles: profiles, git: git)
                }
            } catch let refusal as VMConfig.Egress.Refusal {
                throw RPCError(code: refusal.code == .plainSecrets ? RPCError.plainSecrets : RPCError.failed, message: refusal.message)
            }
        }
    }

    /// VM `name`'s harness profiles and the ones on a subscription; nil when it has no harness.
    func harnessMode(_ name: String) async -> (profiles: [HarnessProfile], subscribed: Set<String>)? {
        guard let config = try? home.loadConfig(name), !(config.harnesses ?? []).isEmpty else { return nil }
        return (profiles(config), Set(config.egress?.subscriptions ?? []))
    }

    /// The profile of `harness`, one VM `name` has, that has a subscription sign-in. One it is signed in to counts too: a
    /// revert takes a harness off the list and keeps the sign-in, which the owner must be able to end.
    private func subscriptionProfile(_ name: String, _ harness: String) throws -> (HarnessProfile, HarnessProfile.Subscription) {
        let config = try isolatedConfig(name)
        guard (config.harnesses ?? []).contains(harness) || config.egress?.subscriptions?.contains(harness) == true, let profile = harnessProfiles.first(where: { $0.name == harness }) else {
            throw RPCError(code: RPCError.failed, message: "VM \(name) has no harness \(harness): its harnesses are \((config.harnesses ?? []).joined(separator: ", ")), see glov vm harness list")
        }
        guard let sub = profile.subscription else { throw RPCError(code: RPCError.failed, message: "harness \(harness) has no subscription sign-in") }
        return (profile, sub)
    }

    /// Signs VM `name`'s `harness` in to the owner's subscription (docs/isolated-harness-vms.md "Subscriptions"): its
    /// tokens become secrets `<vm>.<harness>.<name>`, granted to the VM; its runtime hosts are allowed; and the guest is
    /// switched to the subscription now if it runs, else at its next Guest Service session.
    private func login(_ name: String, _ harness: String, value: String?) async throws -> Results.SecretLogin {
        let (profile, sub) = try subscriptionProfile(name, harness)
        let names = sub.secrets.map { profile.secretName(vm: name, $0.name) }
        if sub.signIn == nil {
            guard let value, !value.isEmpty, let secret = sub.secrets.first else {
                throw RPCError(code: RPCError.invalidParams, message: "value: paste the token (\(sub.pasteHint ?? "see the harness's docs"))")
            }
            try await secrets.set(profile.secretName(vm: name, secret.name), hosts: secret.hosts, value: value)
        }
        let saved = try await editEgress(
            name, .signIn(harness: harness, hosts: sub.runtime, secrets: names), requests: [.harnessSignIn, .secretValues])
        try await guestFollows([saved], lead: "signed in on the Mac")
        let defined = Set(try await secrets.list().map(\.name))
        return .init(vm: name, harness: harness, command: sub.signIn, missing: names.filter { !defined.contains($0) })
    }

    /// Undoes `login`: removes the harness's subscription secrets and their grants, the runtime hosts no other harness of
    /// the VM needs, and switches the guest back to the API key. The caller runs the profile's `signOut` in the guest
    /// first, while the proxy can still put the real token into a revocation.
    private func logout(_ name: String, _ harness: String) async throws -> Results.SecretLogin {
        let (profile, sub) = try subscriptionProfile(name, harness)
        guard try home.loadConfig(name).egress?.subscriptions?.contains(harness) == true else {
            throw RPCError(code: RPCError.failed, message: "harness \(harness) of VM \(name) is not signed in to a subscription: glov secret login \(name) \(harness)")
        }
        let names = sub.secrets.map { profile.secretName(vm: name, $0.name) }
        let others = (try home.loadConfig(name).harnesses ?? []).filter { $0 != harness }.compactMap { h in harnessProfiles.first { $0.name == h } }
        let subscribedOthers = Set(try home.loadConfig(name).egress?.subscriptions ?? [])
        let needed = Set(others.flatMap { p in p.runtime + (subscribedOthers.contains(p.name) ? p.subscription?.runtime ?? [] : []) } + profile.runtime)
        let saved = try await editEgress(
            name, .signOut(harness: harness, hosts: sub.runtime.filter { !needed.contains($0) }, secrets: names),
            requests: [.harnessSignIn, .secretValues])
        for n in names { _ = try await secrets.remove(n) }
        try await guestFollows([saved], lead: "signed out on the Mac")
        return .init(vm: name, harness: harness)
    }

    /// The `tmpfs` secrets VM `name` should hold: those its harnesses declare that it is granted and that are defined,
    /// with their values; nil when its harnesses declare none. A value that cannot be read is left out and logged, and so
    /// is one an open VM was not allowed to hold (`Egress.plainSecrets`), since any host could then receive it.
    func tmpfsSecretValues(_ name: String) async -> [(name: String, value: String)]? {
        guard let config = try? home.loadConfig(name) else { return nil }
        let declared = tmpfsDeclared(config)
        guard !declared.isEmpty else { return nil }
        let defined = Set((try? await secrets.list().map(\.name)) ?? [])
        let (deliver, withheld) = config.egress?.tmpfsSecrets(declared) ?? ([], [])
        for secret in withheld where defined.contains(secret) {
            DaemonLog.write("\(name): tmpfs secret \(secret) withheld: the VM is open and the owner did not allow it (--allow-plain-secrets)")
        }
        var out: [(name: String, value: String)] = []
        for secret in deliver where defined.contains(secret) {
            do { out.append((secret, try await secrets.value(secret))) } catch {
                DaemonLog.write("\(name): tmpfs secret \(secret) left out: \(error)")
            }
        }
        return out
    }

    /// The git secrets granted to isolated VM `name`; nil when its config or the definitions cannot be read.
    func gitSignIns(_ name: String) async -> [GitSignIn.Entry]? {
        guard let config = try? home.loadConfig(name), config.egress != nil, let definitions = try? await secrets.list() else { return nil }
        let granted = Set(config.egress?.secrets ?? [])
        return definitions.compactMap { d in
            guard granted.contains(d.name), let forge = d.forge else { return nil }
            return GitSignIn.Entry(name: d.name, forge: forge, hosts: d.hosts)
        }
    }

    /// Brings each VM's guest in line with what was saved for it (`GlovHome.change`, which left the pending-work markers):
    /// applies the affected guest settings now where the Guest Service runs, the Windows setup only where it answers.
    /// Throws `<lead>, but <problems>; the next Guest Service session retries` when one did not apply, so the caller hears
    /// of a revoked value still in a guest. Returns whether every guest had a session to apply them in.
    @discardableResult
    private func guestFollows(_ saved: [SavedSettings], lead: String = "saved") async throws -> Bool {
        var problems: [String] = []
        var applied = true, tmpfs = false
        for saved in saved {
            let name = saved.config.name, change = saved.change
            guard let agent = await guestService(name) else {
                applied = false
                continue
            }
            let ready = await agent.isReady
            if !ready { applied = false }
            if change.sessionPass { await agent.reconcileSession() }
            for setting in change.settings where ready || !setting.isWindowsSetup {
                if let problem = await agent.reconcile(setting, force: setting == .harnessMode && change.rewritesHarnessMode) {
                    problems.append("\(name): \(problem)")
                    tmpfs = tmpfs || setting == .tmpfsSecrets
                }
            }
        }
        guard problems.isEmpty else {
            throw RPCError(
                code: RPCError.failed,
                message: "\(lead), but \(problems.joined(separator: "; ")); the next Guest Service session retries"
                    + (tmpfs ? ", or stop the VM to clear its tmpfs" : ""))
        }
        return applied
    }

    private func secretGrants(_ name: String) async throws -> Results.SecretGrants {
        let granted = try home.loadConfig(name).egress?.secrets ?? []
        let defined = Set(try await secrets.list().map(\.name))
        return Results.SecretGrants(vm: name, names: granted, missing: granted.filter { !defined.contains($0) })
    }

    /// The secrets the harnesses of `config` take as real values in tmpfs (`HarnessProfile.Secret.delivery`).
    func tmpfsDeclared(_ config: VMConfig) -> Set<String> {
        Set(profiles(config).flatMap(\.secrets).filter { $0.delivery == .tmpfs }.map(\.name))
    }

    /// The harness profiles `config`'s VM was created or extended with.
    private func profiles(_ config: VMConfig) -> [HarnessProfile] {
        (config.harnesses ?? []).compactMap { h in harnessProfiles.first { $0.name == h } }
    }

    private static func trustResult(_ name: String, _ config: VMConfig) -> Results.Trust {
        Results.Trust(vm: name, certificates: (config.egress?.trust ?? []).map(TrustedCertificate.summary))
    }

    private static func egressResult(_ saved: SavedSettings) -> Results.Egress { egressResult(saved.config.name, saved.config) }

    private static func egressResult(_ name: String, _ config: VMConfig) -> Results.Egress {
        Results.Egress(
            vm: name, allow: config.egress?.allow ?? [], mcpEdits: config.egress?.mcpEdits == true, private: config.egress?.privateAllow,
            open: config.egress?.open)
    }

    // MARK: peers (glov peer)

    /// The Guest Service of a VM an isolated VM may use. Nothing here starts a VM: the errors go to the isolated VM, and
    /// name the command its owner runs on the Mac.
    private func peerTarget(_ name: String) async throws -> VMGuestService {
        func refuse(_ message: String) -> RPCError { RPCError(code: RPCError.failed, message: message) }
        guard await machineIfRunning(name) != nil else { throw refuse("VM \(name) is not running: its owner can start it, on the host, with: glov vm start \(name)") }
        let (_, guest) = try await agent(name)
        guard try home.loadConfig(name).install == nil else { throw refuse("VM \(name) is still installing Windows") }
        guard await guest.isReady else { throw refuse("VM \(name) is not ready yet (on the host: glov vm wait \(name) guest-ready); try again in a minute") }
        return guest
    }

    private func peerGrants(of vm: String?) async -> Results.Peers {
        var grants: [Results.Peers.Grant] = []
        for name in home.vmNames() where vm == nil || vm == name {
            for peer in (try? home.loadConfig(name))?.peers ?? [] {
                let there = (try? home.loadConfig(peer.vm)).map { $0.uuid == peer.uuid } ?? false
                grants.append(.init(vm: name, peer: peer.vm, state: there ? await info(peer.vm).state : "gone"))
            }
        }
        return .init(grants: grants)
    }

    private func allowPeer(_ p: Params.Peer) async throws -> Results.Peers {
        guard let vm = p.vm, let peer = p.peer else { throw RPCError(code: RPCError.invalidParams, message: "name the isolated VM and the Windows VM") }
        let name = try resolve(vm), other = try resolve(peer)
        func refuse(_ message: String) -> RPCError { RPCError(code: RPCError.failed, message: message) }
        guard case let from = try home.loadConfig(name), from.isolated, from.engine == .vz else { throw refuse("VM \(name) is not an isolated Linux VM (glov vm create --engine vz --isolated, or glov claude), the only kind that can use another VM") }
        let target = try home.loadConfig(other)
        guard target.engine == .qemu else { throw refuse("VM \(other) is not a Windows VM, the only kind another VM can use") }
        guard HostTree.windowsName(name) else { throw refuse("Windows cannot hold a folder named \(name), which is where the VM's projects would go") }
        try await exclusive(name) {
            _ = try self.home.change(name) { config in
                config.peers = (config.peers ?? []).filter { $0.vm != other } + [.init(vm: other, uuid: target.uuid)]
            }
        }
        return await peerGrants(of: name)
    }

    /// Also takes the name of a VM that is gone, whose grant was left behind.
    private func removePeer(_ p: Params.Peer) async throws -> Results.Peers {
        guard let vm = p.vm, let peer = p.peer else { throw RPCError(code: RPCError.invalidParams, message: "name the isolated VM and the Windows VM") }
        let name = try resolve(vm)
        let granted = try home.loadConfig(name).peers?.map(\.vm) ?? []
        let matches = granted.contains(peer) ? [peer] : granted.filter { !peer.isEmpty && $0.hasPrefix(peer) }
        guard matches.count == 1, let other = matches.first else {
            throw RPCError(code: RPCError.failed, message: "VM \(name) has no grant for \(peer)" + (granted.isEmpty ? "" : " (it has: \(granted.joined(separator: ", ")))"))
        }
        try await exclusive(name) {
            _ = try self.home.change(name) { config in
                config.peers?.removeAll { $0.vm == other }
                if config.peers?.isEmpty == true { config.peers = nil }
            }
        }
        await peers.end(from: name, to: other)
        return await peerGrants(of: name)
    }

    /// The VM's config, refusing one that is not isolated: only those have an egress policy. `linux` also refuses a
    /// Windows VM: secrets and trusted certificates need the egress CA in the guest, which only Linux guests get.
    private func isolatedConfig(_ name: String, linux: Bool = false) throws -> VMConfig {
        let config = try home.loadConfig(name)
        guard config.isolated else {
            throw RPCError(
                code: RPCError.failed,
                message: "VM \(name) is not isolated: egress policy applies only to VMs created with glov vm create \(config.engine == .vz ? "--engine vz " : "")--isolated"
                    + (config.engine == .qemu ? ", and to a stopped Windows VM after glov vm configure \(name) --isolated" : ""))
        }
        if linux, config.engine == .qemu {
            throw RPCError(code: RPCError.failed, message: "VM \(name) is a Windows VM: secrets and trusted certificates are for isolated Linux VMs")
        }
        return config
    }

    /// `vm.isolate`: from the next start, cuts a Windows VM off from all but its egress allowlist, or gives its network back.
    /// Not part of `vm.configure`, which MCP clients may call.
    private func setIsolated(_ name: String, _ isolated: Bool) async throws {
        let config = try home.loadConfig(name)
        guard config.engine == .qemu else {
            throw RPCError(code: RPCError.failed, message: "VM \(name) is a Linux VM, which is isolated or not from its creation (glov vm create --engine vz --isolated)")
        }
        try WindowsInstall.requireFinished(config)
        guard config.guestService else { throw RPCError(code: RPCError.failed, message: "VM \(name) has the Guest Service disabled, which sets Windows up for the egress proxy") }
        let attached = await machineIfRunning(name) != nil, unattached = await runtime(name).unattached() != nil
        if attached || unattached {
            throw RPCError(code: RPCError.failed, message: "stop VM \(name) first (glov vm stop \(name)): isolation applies when it starts")
        }
        _ = try home.change(name) { config in
            config.isolated = isolated
            if isolated {
                config.network = true  // the way to the proxy is QEMU's network device
                config.egress = config.egress ?? .init()
            }
        }
    }

    /// Refuses a VM whose `agentControl` is off. Read from vm.json each time, so a change applies at once.
    private nonisolated func requireControl(_ name: String) throws {
        let config = try home.loadConfig(name)
        if config.isolated, let install = config.install {
            // The network is still open: whoever acts in the guest now could keep it so by making the install fail.
            throw RPCError(code: RPCError.failed, message: "VM \(name) \(install.failure == nil ? "is still installing Windows and is not isolated until that ends (vm_wait guest-ready)" : "has a failed install: delete it and create it again")")
        }
        if config.agentControl == false {
            throw RPCError(
                code: RPCError.failed,
                message: "agent control is disabled for VM \(name) (\"agentControl\": false in its vm.json): exec, file, copy and input tools are refused; screenshots still work")
        }
    }

    /// The Guest Service of a running VM, after the `agentControl` check unless `control` is false. `reading` a job, it
    /// is also that of a guest that powered itself off.
    private func agent(_ reference: String, control: Bool = true, reading: Bool = false) async throws -> (String, VMGuestService) {
        let name = try resolve(reference)
        if control { try requireControl(name) }
        let agent = reading ? await runtimes[name]?.jobReader() : await guestService(name)
        guard let agent else {
            let enabled = (try? home.loadConfig(name))?.guestService ?? true
            throw RPCError(
                code: RPCError.failed,
                message: enabled ? "VM \(name) is not running, so it has no Guest Service (vm_start it, then vm_wait guest-ready)" : "VM \(name) has the Guest Service disabled (\"agent\": false in its vm.json)")
        }
        return (name, agent)
    }

    /// `share.sync`: from vm.json as it is now, on a running QEMU VM (a VZ share is a live mount: refused) whose Guest Service is ready.
    private func shareSync(_ p: Params.ShareSync) async throws -> Results.ShareSync {
        let name = try resolve(p.vm)
        try requireControl(name)
        let config = try home.loadConfig(name)
        if let refusal = engine(config).refusal(.shareSync, vm: name) { throw refusal }
        let (shareName, subdir) = try ShareReference.parse(p.share)
        let share = try config.share(shareName)
        try WindowsInstall.requireFinished(config)
        let (_, agent) = try await agent(name)  // fails with "not running" when it is not
        guard await agent.isReady else {
            let status = await agent.status()
            throw RPCError(
                code: RPCError.failed,
                message: "the Guest Service of VM \(name) is not ready (\(status.state)\(status.problem.map { ": " + $0 } ?? "")): vm_wait guest-ready, then sync")
        }
        return try await agent.shareSync(share, subdir: subdir, verify: p.verify ?? false, cacheDirectory: config.directory + "/sync")
    }

    private func runningMachine(_ reference: String) async throws -> (String, any Machine) {
        let name = try resolve(reference)
        return (name, try await runtime(name).requireRunning())
    }

    private func console(_ reference: String, input: Bool = true) async throws -> Console {
        let name = try resolve(reference)
        if input { try requireControl(name) }
        return try await runtime(name).console()
    }
}
