import Foundation
import GlovCore
import GlovDaemonAPI

/// A FIFO mutex for async code: snapshot operations, start and stop of one VM never overlap.
actor AsyncMutex {
    private var locked = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    func lock() async {
        if !locked { locked = true; return }
        await withCheckedContinuation { waiters.append($0) }
    }

    func unlock() {
        if waiters.isEmpty { locked = false } else { waiters.removeFirst().resume() }
    }
}

/// Owns the VMs (QEMU `VirtualMachine` and in-process `VZMachine` actors) and answers JSON-RPC requests.
/// A client going away never touches a VM.
public actor Dispatcher {
    private let instanceID = UUID().uuidString
    private let home: GlovHome
    private let guestServiceDirectory: String
    private var machines: [String: any Machine] = [:]
    private var consoles: [String: Console] = [:]
    private var agents: [String: VMGuestService] = [:]
    private var locks: [String: AsyncMutex] = [:]
    private var installs: [String: Task<Void, Never>] = [:]
    /// QEMU VMs' balloon targets (`BalloonController`), from start to stop.
    private var balloons: [String: BalloonController] = [:]
    private let installTiming: InstallTiming
    /// The owner's named secrets (`glov secret`) and their values, for the egress proxy.
    let secrets: SecretBroker
    /// Times Guest Service channels, share syncs, Guest Service updates and Windows installs.
    private let clock: any GlovClock
    /// The VM engines, by the engine a VM's config names.
    private let engines: [VMConfig.Engine: any VMEngine]
    /// What isolated VMs do on the VMs their owner allowed them (`glov peer`).
    nonisolated let peers: PeerRelay

    public init(home: GlovHome, installTiming: InstallTiming = .windows, guestServiceDirectory: String = GuestServiceDistribution.directory) {
        self.init(
            home: home, installTiming: installTiming, guestServiceDirectory: guestServiceDirectory,
            secrets: SecretBroker(home: home, values: KeychainValues()))
    }

    init(
        home: GlovHome, installTiming: InstallTiming = .windows, guestServiceDirectory: String = GuestServiceDistribution.directory,
        secrets: SecretBroker? = nil, engines: [VMConfig.Engine: any VMEngine]? = nil, clock: any GlovClock = .system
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
                let config = try home.loadConfig(name)
                if let vm = try await engine(config).reattach(config) {
                    machines[name] = vm
                    attached.append(name)
                    await startGuestService(config)
                    await startBalloon(vm, config, resuming: true)
                    // The Mac may have slept while no daemon watched for the wake: set the clock once the Guest Service answers.
                    await agents[name]?.expectTimeSync()
                    if config.install?.started != nil && config.install?.failure == nil { watchInstall(name, typeBoot: false) }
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
    func setHarnessProfilesForTesting(_ profiles: [HarnessProfile]) { harnessProfiles = profiles }
    func attachMachineForTesting(_ machine: any Machine) { machines[machine.config.name] = machine }
    func setDisplayDriverForTesting(_ files: @escaping @Sendable () throws -> [String: Data]) { displayDriverFiles = files }

    func guestServiceForTesting(_ name: String) -> VMGuestService? { agents[name] }

    /// Whether any VM runs now, however it was started or stopped.
    public func anyVMRunning() async -> Bool {
        for vm in machines.values {
            if await vm.isRunning { return true }
        }
        return false
    }

    /// Every guest's clock may have stood still while the Mac slept.
    public func hostWoke() async {
        for agent in agents.values { await agent.hostWoke() }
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
            return try await exclusive(name) { try JSONValue(encoding: try await self.display(self.home.loadConfig(name)).configure(p.display, guest: self.agents[name]) { try self.requireControl(name) }) }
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
            return try JSONValue(encoding: try await editEgress(name) { egress in
                egress = try Self.applying(egress, .allowlist(allow: allow, mcp: p.mcp == true, private: p.private == true), vm: name, tmpfs: [])
                egress = try allow ? egress.allowing(hosts, privateNetworks: p.private == true) : egress.removing(hosts)
            })
        case Method.egressMCP:
            let p = try params.decode(Params.EgressMCP.self)
            return try JSONValue(encoding: try await editEgress(try resolve(p.vm)) { $0.mcpEdits = p.enabled ? true : nil })
        case Method.egressMode:
            let p = try params.decode(Params.EgressMode.self)
            let name = try resolve(p.vm)
            let declared = try tmpfsDeclared(home.loadConfig(name))
            let (before, after) = try await changeEgress(name) { egress in
                egress = try Self.applying(egress, .mode(open: p.open, allowPlainSecrets: p.allowPlainSecrets == true), vm: name, tmpfs: declared)
            }
            try await guestFollows([(name, before, after)])
            return try JSONValue(encoding: Self.egressResult(name, after))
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
            let added: VMConfig.Egress.Trust?
            if method == Method.trustAdd {
                guard let pem = p.certificate else { throw RPCError(code: RPCError.invalidParams, message: "certificate: give the PEM text") }
                do { added = try TrustedCertificate.make(name: label, pem: pem) } catch { throw RPCError(code: RPCError.failed, message: error.description) }
            } else { added = nil }
            let (before, after) = try await changeEgress(name, linux: true) { egress in
                var list = egress.trust ?? []
                if let added {
                    if let i = list.firstIndex(where: { $0.name == added.name }) { list[i] = added } else { list.append(added) }
                } else {
                    guard list.contains(where: { $0.name == label }) else {
                        throw RPCError(code: RPCError.failed, message: "VM \(name) has no trusted certificate named \(label): see glov vm trust list \(name)")
                    }
                    list.removeAll { $0.name == label }
                }
                egress.trust = list.isEmpty ? nil : list
            }
            try await guestFollows([(name, before, after)])
            return try JSONValue(encoding: Self.trustResult(name, after))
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
            try await guestFollows(holders.map { ($0.name, $0, $0) }, requests: [.secretValues])
            return try JSONValue(encoding: try await secrets.definition(name)?.summary)
        case Method.secretList:
            return try JSONValue(encoding: Results.Secrets(secrets: try await secrets.list().map(\.summary)))
        case Method.secretRemove:
            let p = try params.decode(Params.Secret.self)
            guard let name = p.name else { throw RPCError(code: RPCError.invalidParams, message: "name: name the secret") }
            guard try await secrets.remove(name) else { throw RPCError(code: RPCError.failed, message: "no secret named \(name)") }
            let holders = home.vmNames().filter { (try? home.loadConfig($0))?.egress?.secrets?.contains(name) == true }
            var changes: [(name: String, before: VMConfig, after: VMConfig)] = []
            for vm in holders {
                let (before, after) = try await changeEgress(vm, linux: true) { egress in
                    egress.secrets = egress.secrets?.filter { $0 != name }
                    if egress.secrets?.isEmpty == true { egress.secrets = nil }
                }
                changes.append((vm, before, after))
            }
            try await guestFollows(changes)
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
            let grant = method == Method.secretGrant
            let declared = try tmpfsDeclared(home.loadConfig(name))
            let (before, after) = try await changeEgress(name, linux: true) { egress in
                let edit: VMConfig.Egress.Edit = grant ? .grant(names: names, allowPlainSecrets: p.allowPlainSecrets == true) : .revoke(names: names)
                egress = try Self.applying(egress, edit, vm: name, tmpfs: declared)
            }
            try await guestFollows([(name, before, after)])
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
            _ = try await editEgress(name, linux: true) { egress in
                var repos = egress.repos ?? []
                let missing = remove.filter { !repos.contains($0) }
                guard missing.isEmpty else { throw RPCError(code: RPCError.failed, message: "VM \(name) has no repository \(missing.joined(separator: ", "))") }
                repos.removeAll { remove.contains($0) }
                for r in add where !repos.contains(r) { repos.append(r) }
                egress.repos = repos.isEmpty ? nil : repos
            }
            return try JSONValue(encoding: Results.SecretRepos(vm: name, repos: try home.loadConfig(name).egress?.repos ?? []))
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
            return try await exclusive(name) {
                guard let vm = await self.machines[name], await vm.isRunning else { throw GlovError.notRunning }
                await vm.stop(timeout: p.force == true ? .zero : .seconds(60))
                await self.dropConsole(name)
                await self.stopGuestService(name)
                return try JSONValue(encoding: await self.info(name))
            }
        case Method.vmReboot:
            let p = try params.decode(Params.Reboot.self)
            return try JSONValue(encoding: await rebootVM(try resolve(p.vm), timeout: p.timeout ?? Params.Reboot.defaultTimeout, force: p.force == true))
        case Method.snapshotList:
            let name = try resolve(params.decode(Params.VM.self).vm)
            return try await exclusive(name) { try JSONValue(encoding: Results.SnapshotList(snapshots: try await self.listSnapshots(name))) }
        case Method.snapshotCreate:
            let p = try params.decode(Params.Snapshot.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) {
                try await self.createSnapshot(name, p.name)
                return try JSONValue(encoding: Results.SnapshotList(snapshots: try await self.listSnapshots(name)))
            }
        case Method.snapshotRevert:
            let p = try params.decode(Params.Snapshot.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) {
                try await self.revertSnapshot(name, p.name, mcp: p.mcp == true)
                return try JSONValue(encoding: await self.info(name))
            }
        case Method.snapshotDelete:
            let p = try params.decode(Params.Snapshot.self)
            let name = try resolve(p.vm)
            return try await exclusive(name) {
                try await self.deleteSnapshot(name, p.name)
                return try JSONValue(encoding: Results.SnapshotList(snapshots: try await self.listSnapshots(name)))
            }
        case Method.vmWait:
            let p = try params.decode(Params.Wait.self)
            guard p.state == "running" || p.state == "guest-ready" else {
                throw RPCError(code: RPCError.invalidParams, message: "state must be \"running\" or \"guest-ready\"")
            }
            let deadline = ContinuousClock.now + .seconds(p.timeout ?? 60)
            if p.state == "guest-ready" {
                // Looked up each time: a VM created isolated restarts at the end of its install, with a new one.
                var (name, agent) = try agent(p.vm, control: false)
                // During a Windows install the Guest Service answers before setup.ps1 is done: ready means the install finished.
                func installing() throws -> Bool {
                    guard let install = (try? home.loadConfig(name))?.install else { return isolating.contains(name) }
                    if let failure = install.failure {
                        throw RPCError(code: RPCError.failed, message: "the Windows install of VM \(name) failed: \(failure)")
                    }
                    return true
                }
                while true {
                    let pending = try installing()
                    if !pending { agent = try self.agent(name, control: false).1 }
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
                maxWidth: p.maxWidth, region: p.region.map { PixelRect(x: $0.x, y: $0.y, width: $0.width, height: $0.height) })
            return try JSONValue(encoding: Results.Screenshot(
                png: shot.png.base64EncodedString(), width: shot.size.width, height: shot.size.height,
                frameWidth: shot.frame.width, frameHeight: shot.frame.height))
        case Method.screenFit:
            let p = try params.decode(Params.ScreenFit.self)
            let (name, agent) = try agent(p.vm)
            return try JSONValue(encoding: try await display(home.loadConfig(name)).fit(width: p.width, height: p.height, guest: agent))
        case Method.execRun:
            let p = try params.decode(Params.Exec.self)
            return try JSONValue(encoding: await agent(p.vm).1.execRun(p))
        case Method.execStart:
            let p = try params.decode(Params.Exec.self)
            return try JSONValue(encoding: await agent(p.vm).1.execStart(p))
        case Method.execRead:
            let p = try params.decode(Params.ExecRead.self)
            return try JSONValue(encoding: await agent(p.vm).1.execRead(p))
        case Method.execKill:
            let p = try params.decode(Params.ExecKill.self)
            try await agent(p.vm).1.execKill(p)
            return try ok()
        case Method.fileRead:
            let p = try params.decode(Params.FileRead.self)
            return try JSONValue(encoding: await agent(p.vm).1.fileRead(p))
        case Method.fileWrite:
            let p = try params.decode(Params.FileWrite.self)
            return try JSONValue(encoding: await agent(p.vm).1.fileWrite(p))
        case Method.copyToVM:
            let p = try params.decode(Params.CopyToVM.self)
            let (name, agent) = try agent(p.vm)
            return try JSONValue(encoding: await agent.copyToVM(p, current: try home.loadConfig(name)))
        case Method.copyFromVM:
            let p = try params.decode(Params.CopyFromVM.self)
            let (name, agent) = try agent(p.vm)
            return try JSONValue(encoding: await agent.copyFromVM(p, current: try home.loadConfig(name)))
        case Method.shareSync:
            let p = try params.decode(Params.ShareSync.self)
            return try JSONValue(encoding: await shareSync(p))
        case Method.shareStatus:
            let p = try params.decode(Params.ShareStatus.self)
            let (name, agent) = try agent(p.vm)
            if let share = p.share { _ = try home.loadConfig(name).share(try ShareReference.parse(share).0) }
            return try JSONValue(encoding: Results.ShareStatus(syncs: await agent.shareStatus(p.share.map { try ShareReference.parse($0).0 })))
        case Method.click:
            let p = try params.decode(Params.Click.self)
            try await console(p.vm).click(x: p.x, y: p.y, button: p.button ?? "left", count: p.count ?? 1)
            return try ok()
        case Method.move:
            let p = try params.decode(Params.Move.self)
            try await console(p.vm).move(x: p.x, y: p.y)
            return try ok()
        case Method.drag:
            let p = try params.decode(Params.Drag.self)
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
            try await console(p.vm).scroll(x: p.x, y: p.y, dx: p.dx ?? 0, dy: p.dy ?? 0)
            return try ok()
        default:
            throw RPCError(code: RPCError.methodNotFound, message: "unknown method \(method)")
        }
    }

    private func exclusive<T: Sendable>(_ name: String, _ body: @Sendable () async throws -> T) async throws -> T {
        let mutex = locks[name] ?? AsyncMutex()
        locks[name] = mutex
        await mutex.lock()
        do {
            let value = try await body()
            await mutex.unlock()
            return value
        } catch {
            await mutex.unlock()
            throw error
        }
    }

    private func dropConsole(_ name: String) { consoles[name] = nil }

    private func configureVM(
        _ name: String, cpus: Int?, memory: String?, diskSize: String?, balloon: Bool? = nil,
        addForwards: [VMConfig.PortForward] = [], removeForwards: [Int] = [], requireChange: Bool
    ) async throws {
        if let vm = machines[name], await vm.isRunning {
            throw ProvisionError("stop VM \(name) before reconfiguring CPU, memory, disk size, balloon or port forwards")
        }
        // The VM is stopped: the markers `updateConfig` leaves carry a grown disk to the guest's next session.
        _ = try await Blocking.run { [self] in
            try updateConfig(name) { config, requests in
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
        let (before, after) = try await Blocking.run { [self] in
            try updateConfig(name, requests: [.dnsAgain]) { $0.dns = canonical.isEmpty ? nil : canonical }
        }
        let applied = try await guestFollows([(name, before, after)], requests: [.dnsAgain])
        return Results.DNS(vm: name, servers: canonical, applied: applied)
    }

    private func configureSSH(_ name: String, port requestedPort: Int?) async throws -> Results.SSH {
        let current = try home.loadConfig(name)
        if let refusal = engine(current).refusal(.sshForward, vm: name) { throw refusal }
        guard current.install == nil else {
            throw ProvisionError("VM \(name) has an unfinished Windows install")
        }
        if let requestedPort, !(1...65535).contains(requestedPort) {
            throw ProvisionError("--ssh-port must be 1-65535")
        }
        let port = try requestedPort ?? current.sshPort ?? WindowsProvisioner.freePort()
        if let clash = current.portForwards.first(where: { $0.host == port }) {
            throw ProvisionError("host port \(port) is already forwarded to guest port \(clash.guest) on VM \(name); pick another --ssh-port or remove the forward first")
        }
        let (before, after) = try await Blocking.run { [self] in
            _ = try WindowsProvisioner.ensureSSHKey(in: current.directory, vmName: name)
            return try updateConfig(name, requests: [.sshAgain]) { $0.sshPort = port }
        }
        let runningMachine = machines[name]
        let isRunning = if let runningMachine { await runningMachine.isRunning } else { false }
        let restartRequired = isRunning && runningMachine?.config.sshPort != port
        let keyPath = WindowsProvisioner.privateKeyPath(current.directory)
        let applied = try await guestFollows([(name, before, after)], requests: [.sshAgain], lead: "saved SSH port \(port)")
        return Results.SSH(vm: name, port: port, keyPath: keyPath, applied: applied, restartRequired: restartRequired)
    }

    /// The display of `config`'s VM (`VMDisplay`), as saved and as it runs now.
    private func display(_ config: VMConfig) -> VMDisplay {
        VMDisplay(
            home: home, saved: config, running: machines[config.name], engine: engine(config), clock: clock, fitWait: screenFitWait,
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
            await stopBalloon(name)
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
                await startBalloon(vm, config, resuming: true, actual: actual)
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
        guard let controller = balloons[name] else {
            return Results.Balloon(vm: name, memory: actual, configured: configured, target: config.balloonTarget, mode: mode)
        }
        let target = await controller.currentTarget
        return Results.Balloon(
            vm: name, memory: actual, configured: configured, target: target < configured ? target : nil, mode: mode,
            reason: config.balloonAuto ? await controller.reason : nil, used: await controller.used,
            pressure: await controller.lastPressure?.rawValue)
    }

    /// Starts applying a QEMU VM's saved balloon target, and in auto keeps choosing it, until the VM stops.
    /// `resuming`: the VM was already running, so auto starts from what the guest has rather than all of `-m`.
    private func startBalloon(_ machine: any Machine, _ config: VMConfig, resuming: Bool = false, actual: UInt64? = nil) async {
        await stopBalloon(config.name)
        guard let vm = machine as? VirtualMachine, config.balloon, config.balloonAuto || config.balloonTarget != nil else { return }
        let name = config.name
        let controller = BalloonController(
            config: config, device: QMPBalloon(vm: vm), resuming: resuming, actual: actual, pressure: MacPressureSource.current)
        balloons[name] = controller
        await controller.start()
    }

    private func stopBalloon(_ name: String) async {
        if let controller = balloons.removeValue(forKey: name) { await controller.stop() }
    }

    /// Starts (or reattaches to) the VM; with `loadSnapshot` it boots straight into that live snapshot.
    /// `keepGuestService` leaves the existing `VMGuestService` in place (its jobs are marked lost and its channel reset) instead of replacing it.
    private func startVM(_ name: String, loadSnapshot: String? = nil, keepGuestService: Bool = false) async throws {
        if let vm = machines[name], await vm.isRunning {
            if let pid = await vm.processID { throw GlovError.alreadyRunning(pid: pid) }
            throw GlovError.unsupported("VM \(name) is already running")
        }
        // Rebuilt from vm.json each time, so edits to the config apply on the next start.
        let config = try home.loadConfig(name)
        let launch = try await engine(config).start(config, loadSnapshot: loadSnapshot)
        machines[name] = launch.machine
        consoles[name] = nil
        if keepGuestService, let agent = agents[name] { await agent.guestRestored() } else {
            await startGuestService(config)
            if loadSnapshot != nil { await agents[name]?.expectTimeSync() }
        }
        // After the Guest Service: starting that stops the VM's balloon controller with its old Guest Service.
        await startBalloon(launch.machine, config, resuming: launch.attached)
        // A Windows install is watched from its first boot, or again when its machine is attached mid-install.
        if let install = config.install, install.failure == nil, !launch.attached || install.started != nil {
            watchInstall(name, typeBoot: !launch.attached)
        }
    }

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
            guard let vm = await self.machines[name], await vm.isRunning else { throw GlovError.notRunning }
            let config = try self.home.loadConfig(name)
            if config.install != nil {
                throw RPCError(code: RPCError.failed, message: "VM \(name) is still installing Windows: 'glov vm wait \(name) guest-ready' first")
            }
            let manual = "'glov vm stop \(name)' (with --force if it does not stop) and 'glov vm start \(name)'"
            guard config.guestService, let agent = await self.agents[name] else {
                throw RPCError(code: RPCError.failed, message: "VM \(name) has the Guest Service disabled, so a reboot cannot tell when the new boot is ready; restart it with \(manual)")
            }
            let status = await agent.status()
            let previous = status.state == "ready" ? status.bootId : nil
            if await self.engine(vm.config).reboot == .host {
                try await agent.prepareReboot(force: force)
                await vm.stop(timeout: .seconds(60))
                await self.dropConsole(name)
                await self.stopGuestService(name)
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
        let deadline = ContinuousClock.now + .seconds(timeout)
        while true {
            guard let vm = machines[name], await vm.isRunning else {
                throw RPCError(code: RPCError.failed, message: "VM \(name) stopped while rebooting; start it with 'glov vm start \(name)'")
            }
            let status = await agents[name]?.status()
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

    // Windows install (see WindowsInstall): the first start boots the installer; once the Guest Service answers and setup.ps1
    // is done, the install drives are unplugged and left out of vm.json.

    private func watchInstall(_ name: String, typeBoot: Bool) {
        installs[name]?.cancel()
        installs[name] = Task { await self.runInstall(name, typeBoot: typeBoot) }
    }

    /// Tests stand in for the guest: no agent runs in the UEFI shell.
    func watchInstallForTesting(_ name: String, typeBoot: Bool = false) { watchInstall(name, typeBoot: typeBoot) }

    /// Waits for the running install of `name` to end (tests).
    func installFinishedForTesting(_ name: String) async { await installs[name]?.value }

    private func runInstall(_ name: String, typeBoot: Bool) async {
        guard let started = (try? home.loadConfig(name))?.install?.started else { return }
        let outcome = await WindowsInstall.watch(
            started: started, timing: installTiming, typeBoot: typeBoot, clock: clock,
            send: { step in try await self.sendInstallStep(name, step) },
            isRunning: {
                guard let vm = await self.machines[name] else { return false }
                return await vm.isRunning
            },
            poll: { await self.installPoll(name) },
            log: { DaemonLog.write("\(name): \($0)") })
        switch outcome {
        case .cancelled: return  // a newer watch owns the install now
        case .finished: await finishInstall(name)
        case .failed(let reason):
            DaemonLog.write("\(name): Windows install failed: \(reason)")
            await failInstall(name, reason)
        case .timedOut:
            let log = await setupLogTail(name)
            let reason = WindowsInstall.formatTimeoutFailure(minutes: Int(installTiming.timeout.components.seconds / 60), logTail: log)
            DaemonLog.write("\(name): Windows install timed out: \(reason)")
            await failInstall(name, reason)
        case .stopped: await failInstall(name, "the VM stopped before the install finished")
        }
        installs[name] = nil
    }

    private func sendInstallStep(_ name: String, _ step: WindowsInstall.Step) async throws {
        let console = try await console(name, input: false)  // the daemon's own input: agentControl does not apply
        switch step {
        case .type(let text): try await console.type(text)
        case .key(let key): try await console.key(key)
        case .pause(let d): try await clock.sleep(for: d)
        }
    }

    /// Tests stand in for the guest: no agent runs in the UEFI shell.
    private var installPollCheck: (@Sendable (String) async -> WindowsInstall.PollResult)?
    func setInstallPollCheckForTesting(_ check: @escaping @Sendable (String) async -> WindowsInstall.PollResult) { installPollCheck = check }

    private func setupLogTail(_ name: String) async -> String? {
        guard let agent = agents[name], await agent.isReady else { return nil }
        return await agent.guestFileTail(WindowsAssets.setupLogPath, maxBytes: 8192)
    }

    private func installPoll(_ name: String) async -> WindowsInstall.PollResult {
        if let installPollCheck { return await installPollCheck(name) }
        guard let agent = agents[name], await agent.isReady else { return .pending }
        if await agent.guestFileExists(WindowsAssets.setupDoneMarker) { return .finished }
        if await agent.guestFileExists(WindowsAssets.setupFailedMarker) {
            let marker = await agent.guestFileTail(WindowsAssets.setupFailedMarker, maxBytes: 4096)
            let log = await agent.guestFileTail(WindowsAssets.setupLogPath, maxBytes: 8192)
            return .failed(WindowsInstall.formatSetupFailure(marker: marker, logTail: log))
        }
        return .pending
    }

    /// Unplugs the install drives from the running guest (so a live snapshot matches the next start) and drops them
    /// from vm.json; deletes the ones in the VM's secrets (the unattend image holds the password).
    private func finishInstall(_ name: String) async {
        guard let config = try? home.loadConfig(name), config.install != nil else { return }
        if let vm = await runningVM(name) {
            do { try await vm.detachDrives(config.installDriveIndices) } catch {
                DaemonLog.write("\(name): cannot unplug the install drives, they go at the next start: \(error)")
            }
        }
        if config.isolated { return await isolateInstalled(config) }
        let finished: VMConfig
        do { finished = try home.update(name) { config in if config.install != nil { config = config.finishingInstall() } } } catch {
            DaemonLog.write("\(name): cannot record the finished install: \(error)")
            return
        }
        deleteSecretDrives(config)
        // The session's pass skipped the Windows setup (the password that must not expire among it) while installing:
        // run it now rather than at the next start or daemon reload, which may be weeks away.
        _ = try? await guestFollows([(name, config, finished)])
    }

    /// VMs whose install is over and that now restart without the network it needed (`VMConfig.restrictsNetwork`).
    private var isolating: Set<String> = []

    /// Ends the install of a VM created isolated and restarts it, cut off from now on. The new session does the Windows
    /// setup that installing held back. vm.json says the install is over only once the machine with the network is gone:
    /// a daemon that dies before that leaves an unfinished install, never a VM that passes for isolated and is not.
    private func isolateInstalled(_ config: VMConfig) async {
        let name = config.name
        isolating.insert(name)
        defer { isolating.remove(name) }
        do {
            try await exclusive(name) {
                let vm = await self.machineIfRunning(name)
                // Now, so the services of the next boot already start with the proxy's variables.
                if vm != nil, let problem = await self.agents[name]?.reconcile(.egressProxy) { DaemonLog.write("\(name): \(problem)") }
                // setup.ps1 runs inside the first sign-in, and Windows does not finish a shutdown, asked by ACPI or in the
                // guest, while that goes on: wait for the desktop first.
                let shutdown = "for ($i = 0; $i -lt 90 -and -not (Get-Process explorer -ErrorAction SilentlyContinue); $i++) { Start-Sleep 2 }; Start-Sleep 10; shutdown.exe /s /f /t 0"
                if vm != nil { _ = try? await self.agents[name]?.execRun(.init(vm: name, argv: ["powershell.exe", "-NoProfile", "-Command", shutdown], timeout: 240), maintenance: true) }
                for _ in 0..<120 {
                    guard await vm?.isRunning == true else { break }
                    try await self.clock.sleep(for: .seconds(1))
                }
                await vm?.stop(timeout: .zero)
                await self.dropConsole(name)
                await self.stopGuestService(name)
                _ = try self.home.update(name) { config in if config.install != nil { config = config.finishingInstall() } }
                await self.deleteSecretDrives(config)
                if vm != nil { try await self.startVM(name) }
            }
        } catch { DaemonLog.write("\(name): installed, but cannot start it isolated: \(error)") }
    }

    func finishInstallForTesting(_ name: String) async { await finishInstall(name) }

    /// An install that is not resumed: recorded as failed, and the unattend image (plain-text password) deleted.
    /// A VM created isolated is also stopped: the network the install needed must not outlive it.
    private func failInstall(_ name: String, _ reason: String) async {
        guard let config = try? home.loadConfig(name), config.install != nil else { return }
        _ = try? home.update(name) { config in config.install?.failure = reason }
        deleteSecretDrives(config)
        guard config.isolated, let vm = machines[name] else { return }
        await vm.stop(timeout: .zero)
        dropConsole(name)
        await stopGuestService(name)
    }

    private func deleteSecretDrives(_ config: VMConfig) {
        for path in config.install?.drives ?? [] where path.hasPrefix(config.secretsDirectory + "/") {
            try? FileManager.default.removeItem(atPath: path)
        }
    }

    /// How long `screen.fit` waits for the guest's driver to list an offered size.
    var screenFitWait = Duration.seconds(3)

    /// The running QEMU machine of `name`, if any.
    private func runningVM(_ name: String) async -> VirtualMachine? {
        if let vm = machines[name] as? VirtualMachine, await vm.isRunning { return vm }
        return nil
    }

    /// Powers off every VM that runs inside this process (VZ), which would otherwise die with it. QEMU VMs keep running.
    public func stopInProcessVMs(timeout: Duration) async {
        await withTaskGroup(of: Void.self) { group in
            for vm in machines.values where engine(vm.config).runsInDaemon { group.addTask { await vm.stop(timeout: timeout) } }
        }
    }

    /// The engine that runs `config`'s VM.
    private func engine(_ config: VMConfig) -> any VMEngine {
        guard let engine = engines[config.engine] else { preconditionFailure("no VM engine for \(config.engine)") }
        return engine
    }

    /// The machine of `name` while it runs.
    private func machineIfRunning(_ name: String) async -> (any Machine)? {
        if let vm = machines[name], await vm.isRunning { return vm }
        return nil
    }

    private func listSnapshots(_ name: String) async throws -> [SnapshotInfo] {
        let config = try home.loadConfig(name)
        return try await engine(config).listSnapshots(config, running: await machineIfRunning(name))
    }

    private func createSnapshot(_ name: String, _ snapshot: String) async throws {
        let config = try home.loadConfig(name)
        let running = await machineIfRunning(name)
        // A live snapshot saves the guest's memory, tmpfs included.
        if running != nil, await agents[name]?.holdsTmpfsSecrets == true {
            throw RPCError(code: RPCError.failed, message: "VM \(name) was given tmpfs secrets since it booted, and a live snapshot would save them: stop it (glov vm stop \(name)) to take a disk-only snapshot")
        }
        try await engine(config).createSnapshot(snapshot, of: config, running: running)
    }

    private func deleteSnapshot(_ name: String, _ snapshot: String) async throws {
        let config = try home.loadConfig(name)
        try await engine(config).deleteSnapshot(snapshot, of: config, running: await machineIfRunning(name))
    }

    /// An isolated VM first gets its restored egress (`VMConfig.Egress.restored`), when its engine saved egress
    /// settings with the snapshot; the guest is switched to match at its next Guest Service session.
    private func revertSnapshot(_ name: String, _ snapshot: String, mcp: Bool) async throws {
        let config = try home.loadConfig(name)
        let running = await machineIfRunning(name)
        if running != nil { consoles[name] = nil }  // the guest is about to run from the snapshot
        let home = home, profiles = harnessProfiles
        let outcome = try await engine(config).revertSnapshot(snapshot, of: config, running: running) { saved in
            _ = try home.update(name) { config in
                config.egress = .restored(vm: name, saved: saved, current: config.egress, profiles: profiles, mcp: mcp)
            }
        }
        switch outcome {
        case .reverted: break
        case .resumed:
            if let agent = agents[name] { await agent.guestRestored() } else {
                await startGuestService(config)
                await agents[name]?.expectTimeSync()
            }
        case .start(let keepGuestService): try await startVM(name, loadSnapshot: snapshot, keepGuestService: keepGuestService)
        }
    }

    private func ok() throws -> JSONValue { try JSONValue(encoding: Results.OK()) }

    private func resolve(_ reference: String) throws -> String { try home.resolve(reference) }

    /// A connection to the SSH relay of a running VZ VM's Guest Service (`SSHRelay`), as a blocking descriptor the caller owns.
    func openSSH(_ reference: String) async throws -> Int32 {
        let name = try resolve(reference)
        let config = try home.loadConfig(name)
        if let refusal = engine(config).refusal(.sshRelay, vm: name) { throw refusal }
        guard let vm = machines[name] as? any VsockMachine, await vm.isRunning else {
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
        if isolating.contains(name) { return .init(name: name, state: "installing", engine: config?.engine.rawValue) }
        if let vm = machines[name], await vm.isRunning {
            var agent: Results.GuestServiceStatus?
            if let running = agents[name] { agent = Self.withMacPressure(await running.status(), mac: MacResources.memory()) } else if config?.guestService == false {
                agent = await unavailableGuestService(config: config, state: "disabled", reason: "Guest Service is disabled")
            }
            var info = Results.VMInfo(
                name: name, state: WindowsInstall.state(running: true, install: install), pid: await vm.processID, agent: agent,
                engine: vm.config.engine.rawValue, installFailure: install?.failure)
            if info.state == "installing", let started = install?.started {
                info.install = WindowsInstall.progress(started: started, now: clock.date, timing: installTiming, guestReady: agent?.state == "ready")
            }
            return info
        }
        if machines[name] != nil { await stopGuestService(name) }  // the guest went away on its own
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
        for (other, vm) in machines.sorted(by: { $0.key < $1.key }) where other != name {
            if await vm.isRunning { running.append((other, vm.config.memoryBytes ?? 0)) }
        }
        return MemoryBudget.warning(starting: (name, memory), running: running, mac: MacResources.memory())
    }

    /// `vm.stats` of `reference`, or of every running VM.
    private func stats(_ reference: String?) async throws -> Results.Stats {
        var running: [(String, any Machine)] = []
        if let reference { running = [try await runningMachine(reference)] } else {
            for (name, vm) in machines.sorted(by: { $0.key < $1.key }) where await vm.isRunning { running.append((name, vm)) }
        }
        var subjects: [StatsCollector.Subject] = []
        for (name, vm) in running {
            let config = vm.config
            let (pid, problem) = await engine(config).process(of: vm)
            let agent = agents[name], enabled = config.guestService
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

    /// (Re)starts the channel to the Guest Service of a VM that is running; a no-op when `guestService` is off.
    func startGuestService(_ config: VMConfig) async {
        await stopGuestService(config.name)
        guard config.guestService else { return }
        guard let channel = engine(config).guestChannel(config, machine: machines[config.name]) else { return }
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
        if config.engine == .qemu { desired.egressProxy = { (try? home.loadConfig(name))?.isolated } }
        let agent = VMGuestService(
            config: config, channel: channel, guestServiceDirectory: guestServiceDirectory, defaultOS: engine(config).guestOS, clock: clock,
            desiredState: desired)
        await agent.start()
        agents[config.name] = agent
    }

    func stopGuestServiceForTesting(_ name: String) async { await stopGuestService(name) }

    private func stopGuestService(_ name: String) async {
        await stopBalloon(name)
        if let agent = agents.removeValue(forKey: name) { await agent.stop() }
    }

    /// Changes an isolated VM's egress settings in vm.json through `GlovHome.update`, so no other vm.json writer
    /// (`glov share add` included) loses it, and under the VM's lock so it waits for a snapshot revert. The proxy
    /// re-reads vm.json for every connection, so this applies to the next one.
    private func editEgress(_ name: String, linux: Bool = false, _ change: @escaping @Sendable (inout VMConfig.Egress) throws -> Void) async throws -> Results.Egress {
        Self.egressResult(name, try await changeEgress(name, linux: linux, change).after)
    }

    /// `editEgress`, answering with the VM's vm.json before and after, for `guestFollows`.
    private func changeEgress(
        _ name: String, linux: Bool = false, _ change: @escaping @Sendable (inout VMConfig.Egress) throws -> Void
    ) async throws -> (before: VMConfig, after: VMConfig) {
        try await exclusive(name) {
            _ = try await self.isolatedConfig(name, linux: linux)
            return try self.updateConfig(name) { config in
                var egress = config.egress ?? .init()
                try change(&egress)
                config.egress = egress
            }
        }
    }

    /// VM `name`'s harness profiles and the ones on a subscription; nil when it has no harness.
    func harnessMode(_ name: String) async -> (profiles: [HarnessProfile], subscribed: Set<String>)? {
        guard let config = try? home.loadConfig(name), !(config.harnesses ?? []).isEmpty else { return nil }
        return (profiles(config), Set(config.egress?.subscriptions ?? []))
    }

    /// The profile of `harness`, one VM `name` was created with that has a subscription sign-in.
    private func subscriptionProfile(_ name: String, _ harness: String) throws -> (HarnessProfile, HarnessProfile.Subscription) {
        let config = try isolatedConfig(name)
        guard (config.harnesses ?? []).contains(harness), let profile = harnessProfiles.first(where: { $0.name == harness }) else {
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
        let (before, after) = try await changeEgress(name) { egress in
            var subscribed = egress.subscriptions ?? []
            if !subscribed.contains(harness) { subscribed.append(harness) }
            egress.subscriptions = subscribed
            for host in sub.runtime where !egress.allow.contains(host) { egress.allow.append(host) }
            var granted = egress.secrets ?? []
            for n in names where !granted.contains(n) { granted.append(n) }
            egress.secrets = granted
        }
        try await guestFollows([(name, before, after)], requests: [.harnessSignIn, .secretValues], lead: "signed in on the Mac")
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
        let (before, after) = try await changeEgress(name) { egress in
            egress.subscriptions = egress.subscriptions?.filter { $0 != harness }
            if egress.subscriptions?.isEmpty == true { egress.subscriptions = nil }
            egress.allow.removeAll { sub.runtime.contains($0) && !needed.contains($0) }
            egress.secrets = egress.secrets?.filter { !names.contains($0) }
            if egress.secrets?.isEmpty == true { egress.secrets = nil }
        }
        for n in names { _ = try await secrets.remove(n) }
        try await guestFollows([(name, before, after)], requests: [.harnessSignIn, .secretValues], lead: "signed out on the Mac")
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

    /// Changes VM `name`'s vm.json with `edit`, which may add requests vm.json does not show, and leaves the pending-work
    /// markers the change implies (`GuestSettingChange`) while still holding the vm.json lock, so that of two changes in a
    /// row the later one's markers stay. Answers vm.json before and after, for `guestFollows`.
    private nonisolated func updateConfig(
        _ name: String, requests: Set<GuestSettingChange.Request> = [],
        _ edit: (inout VMConfig, inout Set<GuestSettingChange.Request>) throws -> Void
    ) throws -> (before: VMConfig, after: VMConfig) {
        var before: VMConfig?
        let after = try home.update(name) { config in
            before = config
            var requests = requests
            try edit(&config, &requests)
            GuestSettingChange.derive(from: before ?? config, to: config, requests: requests).writeMarkers(in: config.directory)
        }
        return (before ?? after, after)
    }

    private nonisolated func updateConfig(
        _ name: String, requests: Set<GuestSettingChange.Request> = [], _ edit: (inout VMConfig) throws -> Void
    ) throws -> (before: VMConfig, after: VMConfig) {
        try updateConfig(name, requests: requests) { config, _ in try edit(&config) }
    }

    /// Brings each VM's guest in line with a change to it (`GuestSettingChange`, from its vm.json before and after, and
    /// `requests`; `updateConfig` left its pending-work markers): applies the affected guest settings now where the
    /// Guest Service runs, the Windows setup only where it answers. Throws `<lead>, but <problems>; the next Guest Service session retries`
    /// when one did not apply, so the caller hears of a revoked value still in a guest. Returns whether every guest had a
    /// session to apply them in.
    @discardableResult
    private func guestFollows(
        _ changes: [(name: String, before: VMConfig, after: VMConfig)], requests: Set<GuestSettingChange.Request> = [],
        lead: String = "saved"
    ) async throws -> Bool {
        var problems: [String] = []
        var applied = true, tmpfs = false
        for (name, before, after) in changes {
            let change = GuestSettingChange.derive(from: before, to: after, requests: requests)
            tmpfs = tmpfs || change.settings.contains(.tmpfsSecrets)
            guard let agent = agents[name] else {
                applied = false
                continue
            }
            let ready = await agent.isReady
            if !ready { applied = false }
            if change.sessionPass { await agent.reconcileSession() }
            for setting in change.settings where ready || !GuestSettingChange.waitsForAnsweringGuest.contains(setting) {
                if let problem = await agent.reconcile(setting, force: setting == .harnessMode && requests.contains(.harnessSignIn)) {
                    problems.append("\(name): \(problem)")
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

    /// `egress` with `edit` applied (`VMConfig.Egress.applying`); a refusal reaches the caller as its RPC error.
    static func applying(_ egress: VMConfig.Egress, _ edit: VMConfig.Egress.Edit, vm: String, tmpfs: Set<String>) throws -> VMConfig.Egress {
        do { return try egress.applying(edit, vm: vm, tmpfs: tmpfs) } catch let refusal as VMConfig.Egress.Refusal {
            throw RPCError(code: refusal.code == .plainSecrets ? RPCError.plainSecrets : RPCError.failed, message: refusal.message)
        }
    }

    private static func trustResult(_ name: String, _ config: VMConfig) -> Results.Trust {
        Results.Trust(vm: name, certificates: (config.egress?.trust ?? []).map(TrustedCertificate.summary))
    }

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
        let (_, guest) = try agent(name)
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
            _ = try self.updateConfig(name) { config in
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
            _ = try self.updateConfig(name) { config in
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
        guard config.install == nil else { throw RPCError(code: RPCError.failed, message: "VM \(name) has an unfinished Windows install") }
        guard config.guestService else { throw RPCError(code: RPCError.failed, message: "VM \(name) has the Guest Service disabled, which sets Windows up for the egress proxy") }
        // The process too: one this daemon could not attach to is not in `machines`.
        let attached = await machineIfRunning(name) != nil
        if attached || VirtualMachine.liveQEMUPid(pidFile: config.pidFilePath) != nil {
            throw RPCError(code: RPCError.failed, message: "stop VM \(name) first (glov vm stop \(name)): isolation applies when it starts")
        }
        _ = try updateConfig(name) { config in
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

    /// The Guest Service of a running VM, after the `agentControl` check unless `control` is false.
    private func agent(_ reference: String, control: Bool = true) throws -> (String, VMGuestService) {
        let name = try resolve(reference)
        if control { try requireControl(name) }
        guard let agent = agents[name] else {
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
        if config.install != nil {
            throw RPCError(code: RPCError.failed, message: "VM \(name) is still installing Windows: vm_wait guest-ready, then sync")
        }
        let (_, agent) = try agent(name)  // fails with "not running" when it is not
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
        guard let vm = machines[name], await vm.isRunning else { throw GlovError.notRunning }
        return (name, vm)
    }

    /// One console per running VM, so it keeps the size of the last screenshot for pointer input.
    private func console(_ reference: String, input: Bool = true) async throws -> Console {
        let name = try resolve(reference)
        if input { try requireControl(name) }
        let (_, machine) = try await runningMachine(reference)
        if let c = consoles[name] { return c }
        let c: Console
        switch machine {
        case let vm as VirtualMachine: c = try await vm.console()
        case let vm as VZMachine: c = try await vm.console()
        default: throw machine.config.engine.unsupported("screen access")
        }
        consoles[name] = c
        return c
    }
}
