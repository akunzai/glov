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

/// One VM from its start to its end: its machine and what glovd runs beside it (the channel to its Guest Service, its
/// console, its balloon's controller). Everything that starts or ends with the machine does so here, in one order, on
/// every way in (start, attach, revert) and out (stop, a guest that powers itself off). It outlives the machine: the
/// dispatcher keeps one per VM name, also while the VM is stopped.
///
/// The methods that change it (start, stop, snapshots, balloon) are for a caller inside `exclusive`; the others are not.
actor VMRuntime {
    /// What a runtime needs of the daemon.
    struct Host: Sendable {
        var home: GlovHome
        var engine: @Sendable (VMConfig) -> any VMEngine
        var guestServiceDirectory: String
        var clock: any GlovClock
        /// What the guest of a VM is to be set to.
        var desiredState: @Sendable (VMConfig) -> GuestReconciler.DesiredState
        /// How long a forced stop waits for what holds the VM before it kills the machine's process.
        var forcedStopGrace: Duration = .seconds(10)
    }

    nonisolated let name: String
    private let host: Host
    private let mutex = AsyncMutex()
    /// Odd while a revert replaces the machine: that it is off then does not end what runs beside it. Counted, so that
    /// who saw it off before the revert can tell that it was restarted since, maybe in the same `Machine`.
    private var reverts = 0
    /// The last machine, which may have ended since.
    private(set) var machine: (any Machine)?
    private var service: VMGuestService?
    /// The Guest Service of a guest that powered itself off, for what its jobs left, until the next start or stop.
    private var lastService: VMGuestService?
    private var openConsole: Console?
    /// While `start` runs, whose machine is not there yet although its process may be.
    private var starting = false
    /// A QEMU VM's balloon target, from start to stop.
    private(set) var balloon: BalloonController?
    /// The running machine's storage (`VMConfig.storage`), opened when it started. It dies with the mount, so it tells that
    /// the drive went also after it is back, when the machine still holds the dead files.
    private var storageHandle: Int32?

    init(name: String, host: Host) {
        self.name = name
        self.host = host
    }

    /// Runs `body` while no other change to the VM runs, in the order asked.
    nonisolated func exclusive<T: Sendable>(_ body: @Sendable () async throws -> T) async throws -> T {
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

    // MARK: what runs now

    /// The machine while it runs. A guest that powered itself off is noticed here.
    func running() async -> (any Machine)? {
        guard let vm = machine else { return nil }
        let before = reverts
        if await vm.isRunning { return vm }
        // Another call may have started the VM again meanwhile.
        if machine === vm, reverts == before, reverts.isMultiple(of: 2) { await ended(byItself: true) }
        return nil
    }

    func requireRunning() async throws -> any Machine {
        guard let vm = await running() else { throw GlovError.notRunning }
        return vm
    }

    /// The process of a VM that runs without a machine here: glovd found it running but could not attach to it. Such a VM
    /// is not stopped, although `running` is nil.
    func unattached() async -> Int32? {
        guard await running() == nil, !starting, let config = try? host.home.loadConfig(name) else { return nil }
        return host.engine(config).process(leftRunning: config)
    }

    /// Throws while the VM's process runs unattached: what is for a stopped VM would then change a running one.
    func requireAttached() async throws {
        if let pid = await unattached() { throw unreachable(pid) }
    }

    private func unreachable(_ pid: Int32, _ error: (any Error)? = nil) -> GlovError {
        .unsupported(
            "VM \(name) runs (pid \(pid)), but glovd is not connected to it\(error.map { ": \($0)" } ?? ""). glov vm start \(name) tries to connect again; glov vm stop --force \(name) ends it")
    }

    /// The channel to the Guest Service; nil while the VM is stopped or has it disabled.
    func guestService() async -> VMGuestService? {
        if machine != nil { _ = await running() }
        return service
    }

    /// The Guest Service to read a job from: also that of a guest that powered itself off, as the job may have asked it to.
    func jobReader() async -> VMGuestService? { await guestService() ?? lastService }

    /// One console per running VM, so it keeps the size of the last screenshot for pointer input.
    func console() async throws -> Console {
        let machine = try await requireRunning()
        if let openConsole { return openConsole }
        let console: Console
        switch machine {
        case let vm as VirtualMachine: console = try await vm.console()
        case let vm as VZMachine: console = try await vm.console()
        default: throw machine.config.engine.unsupported("screen access")
        }
        openConsole = console
        return console
    }

    // MARK: starting

    /// What `start` and `revert` started.
    struct Started: Sendable {
        var config: VMConfig
        /// The machine was already running and was attached, not booted.
        var attached: Bool
    }

    /// Attaches to the machine of a VM that kept running while no daemon did; nil when it did not.
    func reattach() async throws -> Started? {
        let config = try host.home.loadConfig(name)
        guard let vm = try await host.engine(config).reattach(config) else { return nil }
        // The Mac may have slept while no daemon watched for the wake.
        await began(vm, config, resuming: true, clockStood: true)
        return .init(config: config, attached: true)
    }

    /// Starts (or attaches to) the VM; with `loadSnapshot` it boots straight into that live snapshot.
    /// `keepGuestService` leaves the existing `VMGuestService` in place (its jobs are marked lost and its channel reset)
    /// instead of replacing it.
    func start(loadSnapshot: String? = nil, keepGuestService: Bool = false) async throws -> Started {
        if let vm = machine, await vm.isRunning {
            if let pid = await vm.processID { throw GlovError.alreadyRunning(pid: pid) }
            throw GlovError.unsupported("VM \(name) is already running")
        }
        starting = true
        defer { starting = false }
        // Rebuilt from vm.json each time, so edits to the config apply on the next start.
        let config = try host.home.loadConfig(name)
        try host.home.checkBeforeStart(config)
        let launch = try await host.engine(config).start(config, loadSnapshot: loadSnapshot)
        await began(launch.machine, config, resuming: launch.attached, clockStood: loadSnapshot != nil, keepGuestService: keepGuestService)
        return .init(config: config, attached: launch.attached)
    }

    private func began(_ vm: any Machine, _ config: VMConfig, resuming: Bool, clockStood: Bool, keepGuestService: Bool = false) async {
        machine = vm
        (openConsole, lastService) = (nil, nil)
        closeStorageHandle()
        // O_EVTONLY does not keep the drive from being ejected.
        if let storage = config.storage { storageHandle = open(storage, O_EVTONLY | O_CLOEXEC) }
        if keepGuestService, let service { await service.guestRestored() } else { await startGuestService(config, clockStood: clockStood) }
        await startBalloon(config, resuming: resuming)
    }

    /// (Re)starts the channel to the Guest Service; a no-op when `guestService` is off. With `clockStood` the guest's
    /// clock is set once its Guest Service answers.
    func startGuestService(_ config: VMConfig, clockStood: Bool = false) async {
        await stopGuestService()
        guard config.guestService, let channel = host.engine(config).guestChannel(config, machine: machine) else { return }
        let service = VMGuestService(
            config: config, channel: channel, guestServiceDirectory: host.guestServiceDirectory, defaultOS: host.engine(config).guestOS,
            clock: host.clock, desiredState: host.desiredState(config))
        self.service = service  // before it starts, so that a guest that is gone meanwhile ends it
        await service.start()
        if clockStood { await service.expectTimeSync() }
    }

    // MARK: ending

    /// Powers the VM off (`Machine.stop`).
    func stop(timeout: Duration) async {
        await machine?.stop(timeout: timeout)
        await ended()
    }

    /// Powers a running VM off, attached or not, for a caller outside `exclusive`. `force` skips the graceful shutdown, and
    /// does not wait for long either: an operation that holds the VM while its QEMU hangs never ends by itself.
    nonisolated func powerOff(force: Bool) async throws {
        let ran = await isUp()
        // Again and again: what holds the VM may start another process, as a revert does.
        let hurry = force ? Task {
            var ended = false
            while (try? await Task.sleep(for: host.forcedStopGrace)) != nil { ended = await endProcess(ended ? SIGKILL : SIGTERM) || ended }
            return ended
        } : nil
        defer { hurry?.cancel() }
        try await exclusive {
            hurry?.cancel()
            let ended = await hurry?.value ?? false
            try await self.stopWhateverRuns(force: force, ran: ran || ended)
        }
    }

    private func isUp() async -> Bool {
        if await running() != nil { return true }
        return await unattached() != nil
    }

    private func stopWhateverRuns(force: Bool, ran: Bool) async throws {
        if await running() == nil, let pid = await unattached() {
            if force { return try await killUnattached(pid) }
            do { _ = try await reattach() } catch { throw unreachable(pid, error) }
            if await running() == nil, await unattached() == nil { return await ended() }  // attaching to it ended it
        }
        if await running() == nil, force, ran { return }  // it ended meanwhile
        _ = try await requireRunning()
        await stop(timeout: force ? .zero : .seconds(60))
    }

    /// SIGTERM lets a QEMU that still can write its disk image out first.
    private func endProcess(_ signal: Int32) async -> Bool {
        guard !Task.isCancelled, let config = try? host.home.loadConfig(name) else { return false }
        var pid = await machine?.processID
        if pid == nil { pid = host.engine(config).process(leftRunning: config) }
        // Not after the VM was let go meanwhile: the process may then be a later start's.
        guard let pid, !Task.isCancelled else { return false }
        DaemonLog.write("\(name): forced to stop while something else holds it: ending its process \(pid) with \(signal == SIGKILL ? "SIGKILL" : "SIGTERM")")
        return kill(pid, signal) == 0
    }

    private func killUnattached(_ pid: Int32) async throws {
        for signal in [SIGTERM, SIGKILL] {
            guard kill(pid, signal) == 0 || errno == ESRCH else {
                throw GlovError.unsupported("cannot stop VM \(name) (pid \(pid)): \(String(cString: strerror(errno)))")
            }
            for _ in 0..<100 {
                if await unattached() == nil { return }
                try await Task.sleep(for: .milliseconds(50))
            }
        }
        throw GlovError.unsupported("VM \(name) (pid \(pid)) did not exit after SIGKILL")
    }

    /// Ends what ran beside the machine, which is off. Running it twice does no harm.
    private func ended(byItself: Bool = false) async {
        // Taken before anything waits, so that a start meanwhile keeps its own.
        let (oldBalloon, oldService) = (balloon, service)
        (openConsole, balloon, service, lastService) = (nil, nil, nil, byItself ? service ?? lastService : nil)
        closeStorageHandle()
        await oldBalloon?.stop()
        await oldService?.stop()
    }

    private func closeStorageHandle() {
        if let storageHandle, storageHandle >= 0 { close(storageHandle) }
        storageHandle = nil
    }

    /// The storage of the running machine, when its drive has gone since it started, even if it is back.
    private func lostStorage() async -> String? {
        guard let config = await running()?.config, let storage = config.storage else { return nil }
        var s = stat()
        let isDead = storageHandle.map { fstat($0, &s) != 0 } ?? false
        return isDead || GlovHome.missingStorage(config) != nil ? storage : nil
    }

    /// Force-stops the machine when its drive has gone. The hypervisors do not notice: such a VM looks healthy while
    /// nothing its guest writes reaches a disk.
    func stopWithoutStorage() async {
        guard let storage = await lostStorage() else { return }
        DaemonLog.write("\(name): force-stopping it: the drive of its storage \(storage) went away; start it again once the drive is back")
        // Not through QMP, and before waiting for `exclusive`: a QEMU stuck on the lost disk may answer neither this nor the
        // operation that holds the VM.
        if let pid = await machine?.processID { kill(pid, SIGKILL) }
        try? await exclusive { if await self.lostStorage() != nil { await self.stop(timeout: .zero) } }
        _ = await running()  // ends what ran beside a machine that is off by now
    }

    func stopGuestService() async {
        guard let old = service else { return }
        service = nil
        await old.stop()
    }

    // MARK: snapshots

    // Each refuses before it gives anything up, and tells the engine the settings of now: a machine only knows those it
    // started with.

    private func storedConfig() async throws -> VMConfig {
        try await requireAttached()
        let config = try host.home.loadConfig(name)
        try GlovHome.requireStorage(config)
        return config
    }

    func snapshots() async throws -> [SnapshotInfo] {
        let config = try await storedConfig()
        return try await host.engine(config).listSnapshots(config, running: await running())
    }

    /// A live snapshot of a running VM, a disk-only one of a stopped VM.
    func takeSnapshot(_ snapshot: String) async throws {
        let config = try await storedConfig()
        let running = await running()
        // A live snapshot saves the guest's memory, tmpfs included.
        if running != nil, await service?.holdsTmpfsSecrets == true {
            throw RPCError(code: RPCError.failed, message: "VM \(name) was given tmpfs secrets since it booted, and a live snapshot would save them: stop it (glov vm stop \(name)) to take a disk-only snapshot")
        }
        try await host.engine(config).createSnapshot(snapshot, of: config, running: running)
    }

    func deleteSnapshot(_ snapshot: String) async throws {
        let config = try await storedConfig()
        try await host.engine(config).deleteSnapshot(snapshot, of: config, running: await running())
    }

    /// Reverts to `snapshot` (`VMEngine.revertSnapshot`), and returns what it started when that took a new machine. An
    /// isolated VM first gets its restored egress (`VMConfig.Egress.restored`), when its engine saved egress settings with
    /// the snapshot; the guest is switched to match at its next Guest Service session.
    func revert(to snapshot: String, mcp: Bool, profiles: [HarnessProfile]) async throws -> Started? {
        let config = try await storedConfig()
        let engine = host.engine(config), running = await running()
        reverts += 1
        defer { reverts += 1 }
        openConsole = nil  // the guest is about to run from the snapshot
        switch try await engine.revertSnapshot(snapshot, of: config, running: running, checkStart: { [home = host.home, name] in
            try home.checkBeforeStart(config)
            // A machine in glovd is restarted with the settings it has.
            guard engine.runsInDaemon, let running else { return }
            do { try home.checkBeforeStart(running.config) } catch {
                throw RPCError(code: RPCError.failed, message: "VM \(name) still runs with settings that have changed since: \(error). Stop it (glov vm stop \(name)), then revert")
            }
        }, restoreEgress: { [home = host.home, name] saved in
            // The disk loses what `glov vm harness add` did since; `glov <harness>` adds again what the list does not have.
            let harnesses = VZSnapshots.savedHarnesses(config, snapshot)
            _ = try home.update(name) { config in
                if let harnesses { config.harnesses = harnesses.isEmpty ? nil : harnesses }
                config.egress = .restored(vm: name, saved: saved, current: config.egress, profiles: profiles, mcp: mcp)
            }
        }) {
        case .reverted: return nil
        case .resumed:
            if let service { await service.guestRestored() } else { await startGuestService(config, clockStood: true) }
            return nil
        case .start(let keepGuestService): return try await start(loadSnapshot: snapshot, keepGuestService: keepGuestService)
        }
    }

    // MARK: balloon

    /// Starts applying a running QEMU VM's saved balloon target, and in auto keeps choosing it, until the VM stops.
    /// `resuming`: the VM was already running, so auto starts from what the guest has (`actual`) rather than all of `-m`.
    func startBalloon(_ config: VMConfig, resuming: Bool, actual: UInt64? = nil) async {
        await stopBalloon()
        guard let vm = machine as? VirtualMachine, config.balloon, config.balloonAuto || config.balloonTarget != nil else { return }
        let controller = BalloonController(
            config: config, device: QMPBalloon(vm: vm), resuming: resuming, actual: actual, pressure: MacPressureSource.current)
        balloon = controller
        await controller.start()
    }

    func stopBalloon() async {
        guard let old = balloon else { return }
        balloon = nil
        await old.stop()
    }

    func attachForTesting(_ machine: any Machine) { self.machine = machine }
}
