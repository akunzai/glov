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
    /// Whether the engine's VMs run inside the daemon and end with it: the daemon powers them off when it stops.
    var runsInDaemon: Bool { get }
    /// How `vm.reboot` restarts the guest.
    var reboot: RebootStrategy { get }

    func listSnapshots(_ config: VMConfig, running: (any Machine)?) async throws -> [SnapshotInfo]
    /// A live snapshot of a running VM, a disk-only one of a stopped VM.
    func createSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws
    func deleteSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws
    /// Reverts the VM to `snapshot`, or says what the dispatcher must do to finish it. An engine that saves egress
    /// settings with a snapshot hands them to `restoreEgress` once the revert can no longer be refused for its own
    /// reasons, before the guest runs from the snapshot.
    func revertSnapshot(
        _ snapshot: String, of config: VMConfig, running: (any Machine)?, restoreEgress: @Sendable (VMConfig.Egress) throws -> Void
    ) async throws -> SnapshotRevert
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
    var runsInDaemon: Bool { false }
    var reboot: RebootStrategy { .guest }

    /// A Windows install starts its 60-minute limit when the installer first boots, recorded in vm.json.
    func start(_ config: VMConfig, loadSnapshot: String?) async throws -> Launch {
        let vm = try VirtualMachine(config: config)
        if try await vm.attach() { return Launch(machine: vm, attached: true) }
        if let refusal = WindowsInstall.refusal(config.name, config.install) { throw GlovError.unsupported(refusal) }
        try await vm.start(loadSnapshot: loadSnapshot)
        if config.install != nil {
            // Whole seconds: vm.json keeps them, and the 60-minute limit runs from here.
            let started = Date(timeIntervalSince1970: Date().timeIntervalSince1970.rounded(.down))
            do { _ = try home.update(config.name) { config in config.install?.started = started } } catch {
                await vm.stop(timeout: .zero)
                throw error
            }
        }
        return Launch(machine: vm, attached: false)
    }

    func reattach(_ config: VMConfig) async throws -> (any Machine)? {
        let vm = try VirtualMachine(config: config)
        return try await vm.attach() ? vm : nil
    }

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
        _ snapshot: String, of config: VMConfig, running machine: (any Machine)?, restoreEgress: @Sendable (VMConfig.Egress) throws -> Void
    ) async throws -> SnapshotRevert {
        if let vm = await running(machine) {
            // snapshot-load into a running guest aborts QEMU, so the running machine is discarded (it is being
            // replaced anyway) and QEMU is started afresh straight into the snapshot.
            try await vm.requireLiveSnapshot(snapshot)
            try await Snapshots.requireMachine(config, name: snapshot)
            await vm.stop(timeout: .zero)
            return .start(keepGuestService: true)
        }
        let known = try await Snapshots.listStopped(config)
        guard let found = known.first(where: { $0.name == snapshot }) else { throw SnapshotError.notFound(snapshot, known: known.map(\.name)) }
        if found.live {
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
    /// The egress proxy's certificate authority, loaded (or made) at the first start of an isolated VM.
    let tls = EgressTLSSource()
    var runsInDaemon: Bool { true }
    /// A guest that rebooted itself would stay in the same VZ process.
    var reboot: RebootStrategy { .host }

    /// An isolated VM reaches the network only through its egress proxy, made here.
    func start(_ config: VMConfig, loadSnapshot: String?) async throws -> Launch {
        let gate = config.isolated
            ? EgressGate(proxy: EgressProxy(config: config, home: home, tls: try await tls.get(home), secrets: secrets)) : nil
        let vm = VZMachine(config: config, egress: gate?.accept)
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
        if let vm = await running(machine) { return try await vm.createSnapshot(snapshot) }
        try VZSnapshots.createStopped(config, name: snapshot)
    }

    func deleteSnapshot(_ snapshot: String, of config: VMConfig, running: (any Machine)?) async throws {
        try VZSnapshots.delete(config, name: snapshot)
    }

    /// Like QEMU: a live snapshot restarts (or starts) the guest into it, a disk-only one needs the VM stopped and
    /// leaves it so. An isolated VM first gets the egress settings saved with the snapshot; a refused revert leaves its
    /// policy alone.
    func revertSnapshot(
        _ snapshot: String, of config: VMConfig, running machine: (any Machine)?, restoreEgress: @Sendable (VMConfig.Egress) throws -> Void
    ) async throws -> SnapshotRevert {
        let found = try VZSnapshots.find(config, snapshot)
        let vm = await running(machine)
        if vm != nil, !found.live { throw SnapshotError.needsStoppedVM(snapshot) }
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
