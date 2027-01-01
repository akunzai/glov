import Foundation
import GlovCore
import GlovDaemonAPI

/// What a VM engine does differently from the other, behind one interface: the dispatcher picks the engine of a VM by
/// its `engine` and never asks again. An engine holds no state: the dispatcher keeps the running machines, their locks
/// and Guest Services, and passes the VM's running machine (`running`, nil when it is stopped) to each call.
protocol VMEngine: Sendable {
    /// Starts the stopped VM of `config`, straight into the live snapshot `loadSnapshot` if given, or attaches to its
    /// machine when that kept running across a daemon restart.
    func start(_ config: VMConfig, loadSnapshot: String?) async throws -> Launch
    /// The machine of `config`'s VM attached as the daemon starts, when it kept running across the restart; nil when it
    /// did not, or when the engine's VMs end with the daemon (`runsInDaemon`).
    func reattach(_ config: VMConfig) async throws -> (any Machine)?
    /// The process that runs `config`'s VM, whether or not the daemon could attach to it; nil when there is none, or when
    /// the engine's VMs end with the daemon.
    func process(leftRunning config: VMConfig) -> Int32?
    /// Whether the engine's VMs run inside the daemon and end with it: the daemon powers them off when it stops.
    var runsInDaemon: Bool { get }
    /// How `vm.reboot` restarts the guest.
    var reboot: RebootStrategy { get }
    /// The guest OS the engine runs (`windows` or `linux`), as told before its Guest Service reports one.
    var guestOS: String { get }
    /// Why the engine's VMs lack `feature`, as the error to answer with; nil when they have it.
    func refusal(_ feature: EngineFeature, vm name: String) -> (any Error)?
    /// The channel to the Guest Service of `config`'s VM, whose machine is `machine`; nil when there is no machine that
    /// can carry one. The channel connects (and reconnects) by itself while the guest boots.
    func guestChannel(_ config: VMConfig, machine: (any Machine)?) -> GuestChannel?
    /// The Mac process that runs `machine`, or why none was found.
    func process(of machine: any Machine) async -> (pid: Int32?, problem: String?)

    func listSnapshots(_ config: VMConfig, running: (any Machine)?) async throws -> [SnapshotInfo]
    /// A live snapshot of a running VM, a disk-only one of a stopped VM.
    func createSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws
    func deleteSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws
    /// Reverts the VM to `snapshot`, or says what `VMRuntime` must do to finish it. When the guest runs afterwards, calls
    /// `checkStart`, which throws what would keep it from starting, before giving anything up. An engine that saves egress
    /// settings with a snapshot hands them to `restoreEgress` once the revert can no longer be refused for its own
    /// reasons, before the guest runs from the snapshot.
    func revertSnapshot(
        _ snapshot: String, of config: VMConfig, running: (any Machine)?, checkStart: @Sendable () throws -> Void,
        restoreEgress: @Sendable (VMConfig.Egress) throws -> Void
    ) async throws -> SnapshotRevert
}

extension VMEngine {
    func process(leftRunning config: VMConfig) -> Int32? { nil }
}

/// What only one engine's VMs have.
enum EngineFeature {
    /// `--dns`: DNS servers set in the guest (QEMU).
    case dns
    /// `--ssh`: an SSH port forwarded from the Mac (QEMU).
    case sshForward
    /// `vm balloon`: guest memory handed back to macOS (QEMU).
    case balloon
    /// `share sync`: a share mirrored into the guest on request (QEMU); VZ shares are live mounts.
    case shareSync
    /// `glov ssh` through the Guest Service's SSH relay over vsock (VZ).
    case sshRelay
    /// `vm display` and `screen.fit`: a display device to choose, and a screen to fit (QEMU).
    case display
}

/// A started machine.
struct Launch {
    var machine: any Machine
    /// The machine was already running (it outlived the daemon that started it) and was attached, not booted.
    var attached: Bool
}

/// How `vm.reboot` restarts a guest.
enum RebootStrategy: Equatable {
    /// The guest restarts itself on request through its Guest Service (`power.reboot`), in the same machine.
    case guest
    /// The host stops the machine with ACPI and starts it again, which needs no answering Guest Service.
    case host
}

/// How a snapshot revert ends.
enum SnapshotRevert: Equatable {
    /// A disk-only snapshot is back on the stopped VM, which stays stopped.
    case reverted
    /// The running machine took the live snapshot in place: its Guest Service reconnects without being replaced.
    case resumed
    /// The dispatcher starts the VM straight into the live snapshot. `keepGuestService` keeps the running VM's Guest
    /// Service (its jobs are lost and its channel reset) instead of replacing it.
    case start(keepGuestService: Bool)
}

/// QEMU runs each VM in its own process, which outlives the daemon, and keeps snapshots inside the qcow2 disk.
struct QEMUEngine: VMEngine {
    let home: GlovHome
    /// For the egress proxy of isolated VMs, which substitutes no secret here (their guests do not trust its CA).
    let secrets: SecretBroker
    /// How long a running QEMU may take to answer when the daemon attaches to it.
    var attachTimeout: Duration = .seconds(10)
    private let egress = EgressSockets()
    init(home: GlovHome, secrets: SecretBroker, clock: any GlovClock = .system) {
        self.home = home
        self.secrets = secrets
        self.clock = clock
    }

    private func serveEgress(_ config: VMConfig) throws {
        try egress.serve(config, config.isolated ? EgressGate(proxy: EgressProxy(config: config, home: home, tls: nil, secrets: secrets)) : nil)
    }

    var clock: any GlovClock = .system
    var runsInDaemon: Bool { false }
    var reboot: RebootStrategy { .guest }
    var guestOS: String { "windows" }

    func refusal(_ feature: EngineFeature, vm name: String) -> (any Error)? {
        guard feature == .sshRelay else { return nil }
        return RPCError(code: RPCError.failed, message: "VM \(name) is a QEMU VM: glov ssh reaches it through its forwarded sshPort")
    }

    /// The virtio-serial channel (`guestSocketPath`).
    func guestChannel(_ config: VMConfig, machine: (any Machine)?) -> GuestChannel? {
        GuestChannel(socketPath: config.guestSocketPath, clock: clock, log: DaemonLog.vm(config.name))
    }

    func process(of machine: any Machine) async -> (pid: Int32?, problem: String?) {
        let pid = await machine.processID
        return (pid, pid == nil ? "no qemu process" : nil)
    }

    /// A Windows install starts its 60-minute limit when the installer first boots, recorded in vm.json.
    func start(_ config: VMConfig, loadSnapshot: String?) async throws -> Launch {
        let vm = VirtualMachine(config: config)
        if try await attach(vm, config) {
            return Launch(machine: vm, attached: true)
        }
        if let refusal = WindowsInstall.refusal(config.name, config.install) { throw GlovError.unsupported(refusal) }
        let displaySize = config.effectiveDisplay == .virtioGPU ? await HostScreen.fullScreenSize() : nil
        try serveEgress(config)
        try await vm.start(loadSnapshot: loadSnapshot, displaySize: displaySize)
        if config.install != nil {
            // Whole seconds: vm.json keeps them, and the 60-minute limit runs from here.
            let started = Date(timeIntervalSince1970: clock.date.timeIntervalSince1970.rounded(.down))
            do { _ = try home.update(config.name) { config in config.install?.started = started; config.install?.awaitsBoot = true } } catch {
                await vm.stop(timeout: .zero)
                throw error
            }
        }
        return Launch(machine: vm, attached: false)
    }

    func reattach(_ config: VMConfig) async throws -> (any Machine)? {
        let vm = VirtualMachine(config: config)
        return try await attach(vm, config) ? vm : nil
    }

    /// Attaches to the running QEMU and serves its egress. An isolated VM whose QEMU still has the network is stopped
    /// instead: only a new process can take it away.
    private func attach(_ vm: VirtualMachine, _ config: VMConfig) async throws -> Bool {
        guard try await vm.attach(timeout: attachTimeout) else { return false }
        if await vm.hasForbiddenNetwork {
            DaemonLog.write("\(config.name): isolated, but running with its network open: stopping it")
            await vm.stop(timeout: .zero)
            return false
        }
        do { try serveEgress(config) } catch {
            await vm.detach()  // else its QMP connection stays taken, and the next attach gets no answer
            throw error
        }
        return true
    }

    func process(leftRunning config: VMConfig) -> Int32? { VirtualMachine.liveQEMUPid(pidFile: config.pidFilePath) }

    private func running(_ machine: (any Machine)?) async -> VirtualMachine? {
        if let vm = machine as? VirtualMachine, await vm.isRunning { return vm }
        return nil
    }

    func listSnapshots(_ config: VMConfig, running machine: (any Machine)?) async throws -> [SnapshotInfo] {
        if let vm = await running(machine) { return try await vm.listSnapshots() }
        return try await Snapshots.listStopped(config)
    }

    func createSnapshot(_ snapshot: String, of config: VMConfig, running machine: (any Machine)?) async throws {
        if let vm = await running(machine) { return try await vm.createSnapshot(snapshot) }
        try await Snapshots.createStopped(config, name: snapshot)
    }

    func deleteSnapshot(_ snapshot: String, of config: VMConfig, running machine: (any Machine)?) async throws {
        if let vm = await running(machine) { return try await vm.deleteSnapshot(snapshot) }
        try await Snapshots.deleteStopped(config, name: snapshot)
    }

    func revertSnapshot(
        _ snapshot: String, of config: VMConfig, running machine: (any Machine)?, checkStart: @Sendable () throws -> Void,
        restoreEgress: @Sendable (VMConfig.Egress) throws -> Void
    ) async throws -> SnapshotRevert {
        if let vm = await running(machine) {
            // snapshot-load into a running guest aborts QEMU, so the running machine is discarded (it is being
            // replaced anyway) and QEMU is started afresh straight into the snapshot.
            try await vm.requireLiveSnapshot(snapshot)
            try await Snapshots.requireMachine(config, name: snapshot)
            try checkStart()
            if let refusal = WindowsInstall.refusal(config.name, config.install) { throw GlovError.unsupported(refusal) }
            await vm.stop(timeout: .zero)
            return .start(keepGuestService: true)
        }
        let known = try await Snapshots.listStopped(config)
        guard let found = known.first(where: { $0.name == snapshot }) else { throw SnapshotError.notFound(snapshot, known: known.map(\.name)) }
        if found.live {
            try await Snapshots.requireLoadable(config, name: snapshot)
            try await Snapshots.requireMachine(config, name: snapshot)
            return .start(keepGuestService: false)
        }
        try await Snapshots.revertStopped(config, name: snapshot)
        return .reverted
    }
}

/// Virtualization.framework runs each VM inside the daemon, and keeps snapshots as clones under the VM's snapshots
/// directory (`VZSnapshots`), each with the egress settings of an isolated VM.
struct VZEngine: VMEngine {
    let home: GlovHome
    let secrets: SecretBroker
    /// Serves what isolated VMs do on the VMs they were allowed.
    var peers: PeerRelay?
    var clock: any GlovClock = .system
    var screenLocked: @Sendable () -> Bool = { HostScreen.isLocked() }
    /// The egress proxy's certificate authority, loaded (or made) at the first start of an isolated VM.
    let tls = EgressTLSSource()
    var runsInDaemon: Bool { true }
    /// A guest that rebooted itself would stay in the same VZ process.
    var reboot: RebootStrategy { .host }
    var guestOS: String { "linux" }

    func refusal(_ feature: EngineFeature, vm name: String) -> (any Error)? {
        switch feature {
        case .dns: ProvisionError("--dns is for QEMU (Windows) VMs")
        case .sshForward: ProvisionError("--ssh is for QEMU (Windows) VMs; VZ VMs already support glov ssh over vsock")
        case .balloon: VMConfig.Engine.vz.unsupported("vm balloon")
        case .shareSync: RPCError(code: RPCError.failed, message: "share sync: " + VMConfig.Share.liveMount)
        case .sshRelay: nil
        case .display: ProvisionError("VM \(name) runs on Virtualization.framework, which has no display setting")
        }
    }

    /// A vsock connection, which fails until the Guest Service listens: that takes a boot (and on first boot, cloud-init).
    func guestChannel(_ config: VMConfig, machine: (any Machine)?) -> GuestChannel? {
        guard let vm = machine as? any VsockMachine else { return nil }
        return GuestChannel(maxRetryInterval: .seconds(2), clock: clock, log: DaemonLog.vm(config.name)) { try await vm.connect(port: VZConfiguration.guestServicePort) }
    }

    /// The machine runs in this process, so it is found by the disk (or UEFI store) it holds open.
    func process(of machine: any Machine) async -> (pid: Int32?, problem: String?) {
        if let pid = await machine.processID { return (pid, nil) }
        let held = machine.config.disk ?? machine.config.firmwareVars
        if let pid = MacResources.process(holding: held) { return (pid, nil) }
        return (nil, "no Virtualization.framework process holds \(held) open")
    }

    /// An isolated VM reaches the network only through its egress proxy, made here, and other VMs only through `peers`.
    func start(_ config: VMConfig, loadSnapshot: String?) async throws -> Launch {
        let gate = config.isolated
            ? EgressGate(proxy: EgressProxy(config: config, home: home, tls: try await tls.get(home), secrets: secrets)) : nil
        let vm = VZMachine(config: config, egress: gate?.accept, peer: config.isolated ? peers?.accept(from: config.name) : nil)
        try await vm.start(restoring: loadSnapshot)
        return Launch(machine: vm, attached: false)
    }

    /// A VZ guest ran inside the previous daemon and ended with it.
    func reattach(_ config: VMConfig) async throws -> (any Machine)? { nil }

    private func running(_ machine: (any Machine)?) async -> VZMachine? {
        if let vm = machine as? VZMachine, await vm.isRunning { return vm }
        return nil
    }

    func listSnapshots(_ config: VMConfig, running: (any Machine)?) async throws -> [SnapshotInfo] {
        try VZSnapshots.list(config)
    }

    func createSnapshot(_ snapshot: String, of config: VMConfig, running machine: (any Machine)?) async throws {
        if let vm = await running(machine) { return try await vm.createSnapshot(snapshot, egress: config.egress, harnesses: config.harnesses) }
        try VZSnapshots.createStopped(config, name: snapshot)
    }

    func deleteSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws {
        try VZSnapshots.delete(config, name: snapshot)
    }

    /// Like QEMU: a live snapshot restarts (or starts) the guest into it, a disk-only one needs the VM stopped and
    /// leaves it so. An isolated VM first gets the egress settings saved with the snapshot; a refused revert leaves its
    /// policy alone.
    func revertSnapshot(
        _ snapshot: String, of config: VMConfig, running machine: (any Machine)?, checkStart: @Sendable () throws -> Void,
        restoreEgress: @Sendable (VMConfig.Egress) throws -> Void
    ) async throws -> SnapshotRevert {
        let found = try VZSnapshots.find(config, snapshot)
        try VZSnapshots.requireClones(config, found)
        let vm = await running(machine)
        if vm != nil, !found.live { throw SnapshotError.needsStoppedVM(snapshot) }
        if found.live { try VZSnapshots.requireMachine(config, running: vm?.config, name: snapshot) }
        // Its restore fails with "permission denied" then, after the running machine was given up.
        if found.live, screenLocked() { throw SnapshotError.screenLocked(snapshot) }
        if vm != nil || found.live { try checkStart() }
        if let egress = VZSnapshots.savedEgress(config, snapshot) { try restoreEgress(egress) }
        if let vm {
            // VZ restores only into a stopped machine. The same actor is restarted, so the Guest Service channel's
            // vsock connector stays valid.
            await vm.stop(timeout: .zero)
            try await vm.start(restoring: snapshot)
            return .resumed
        }
        if found.live { return .start(keepGuestService: false) }
        try VZSnapshots.revertStopped(config, name: snapshot)
        return .reverted
    }
}

/// Loads the egress proxy's TLS authority once and keeps it for the daemon's lifetime.
actor EgressTLSSource {
    private var tls: EgressTLS?
    func get(_ home: GlovHome) throws -> EgressTLS {
        if let tls { return tls }
        let loaded = try EgressTLS(ca: try EgressCA.loadOrCreate(home: home))
        tls = loaded
        return loaded
    }
}
