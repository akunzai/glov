import Foundation
import GlovCore
import GlovDaemonAPI

/// The Windows install of one VM, from the first boot of the installer to a VM that is installed, or to an install that
/// failed: types the boot line, waits for the guest to be done, then unplugs the install drives, records the end in
/// vm.json and cuts a VM created isolated off from the network the install needed. The dispatcher keeps one per VM name;
/// it does nothing for a VM without an install. `WindowsInstall` holds the rules it follows.
actor WindowsInstallRun {
    /// Whether the guest is done, as asked at every poll.
    typealias Check = @Sendable (VMRuntime) async -> WindowsInstall.PollResult

    private let vm: VMRuntime
    private let home: GlovHome
    private let timing: InstallTiming
    private let clock: any GlovClock
    private let check: Check
    /// Applies what the finished install changed in vm.json to the guest.
    private let guestFollows: @Sendable (SavedSettings) async -> Void
    private var watch: Task<Void, Never>?
    /// The install is over, and the VM restarts without the network it needed (`VMConfig.restrictsNetwork`).
    private(set) var restarting = false

    init(
        vm: VMRuntime, home: GlovHome, timing: InstallTiming, clock: any GlovClock, check: @escaping Check = WindowsInstallRun.setupMarkers,
        guestFollows: @escaping @Sendable (SavedSettings) async -> Void
    ) {
        self.vm = vm
        self.home = home
        self.timing = timing
        self.clock = clock
        self.check = check
        self.guestFollows = guestFollows
    }

    /// Watches the install a VM that was just started or attached to is in: from its first boot, or again when a daemon
    /// attaches to its machine mid-install.
    func follow(_ started: VMRuntime.Started) {
        guard let install = started.config.install, install.failure == nil, !started.attached || install.started != nil else { return }
        watch?.cancel()
        watch = Task { await run(typeBoot: !started.attached || install.awaitsBoot == true) }
    }

    /// Returns once the watched install ended.
    func ended() async { await watch?.value }

    /// Whether the VM still installs Windows, or is restarting after that; throws when the install failed.
    func pending() throws -> Bool {
        guard let install = (try? home.loadConfig(vm.name))?.install else { return restarting }
        if let failure = install.failure {
            throw RPCError(code: RPCError.failed, message: "the Windows install of VM \(vm.name) failed: \(failure)")
        }
        return true
    }

    /// Where the running install is, for `vm status`.
    func progress(started: Date, guestReady: Bool) -> Results.InstallProgress {
        WindowsInstall.progress(started: started, now: clock.date, timing: timing, guestReady: guestReady)
    }

    // MARK: the watch

    private func run(typeBoot: Bool) async {
        guard let config = try? home.loadConfig(vm.name), let started = config.install?.started else { return }
        let vm = vm, check = check
        let outcome = await WindowsInstall.watch(
            started: started, timing: timing, typeBoot: typeBoot, clock: clock,
            send: { step in try await self.send(step) },
            isRunning: { await vm.running() != nil },
            poll: { await check(vm) },
            log: { DaemonLog.write("\(vm.name): \($0)") })
        switch outcome {
        case .cancelled: return  // a newer watch owns the install now
        case .finished: await finish(config.uuid)
        case .failed(let reason): await fail(config.uuid, reason)
        case .timedOut:
            let log = await Self.setupLog(vm)
            await fail(config.uuid, WindowsInstall.formatTimeoutFailure(minutes: Int(timing.timeout.components.seconds / 60), logTail: log))
        case .stopped: await fail(config.uuid, "the VM stopped before the install finished")
        }
    }

    private func send(_ step: WindowsInstall.Step) async throws {
        let console = try await vm.console()  // the daemon's own input: agentControl does not apply
        switch step {
        case .type(let text):
            // First: typed again, it would land in the running installer.
            _ = try? home.update(vm.name) { $0.install?.awaitsBoot = nil }
            try await console.type(text)
        case .key(let key): try await console.key(key)
        case .pause(let d): try await clock.sleep(for: d)
        }
    }

    /// Whether `setup.ps1` left its marker, once the Guest Service answers.
    static let setupMarkers: Check = { vm in
        guard let agent = await vm.guestService(), await agent.isReady else { return .pending }
        if await agent.guestFileExists(WindowsAssets.setupDoneMarker) { return .finished }
        if await agent.guestFileExists(WindowsAssets.setupFailedMarker) {
            let marker = await agent.guestFileTail(WindowsAssets.setupFailedMarker, maxBytes: 4096)
            return .failed(WindowsInstall.formatSetupFailure(marker: marker, logTail: await setupLog(vm)))
        }
        return .pending
    }

    private static func setupLog(_ vm: VMRuntime) async -> String? {
        guard let agent = await vm.guestService(), await agent.isReady else { return nil }
        return await agent.guestFileTail(WindowsAssets.setupLogPath, maxBytes: 8192)
    }

    // MARK: the end

    /// The VM's config while its install is unfinished and it still is the VM `uuid`, which was watched: it can have been
    /// deleted, and created again, before its lock was free.
    private func unfinished(_ uuid: String?) -> VMConfig? {
        guard let config = try? home.loadConfig(vm.name), config.uuid == uuid, config.install != nil else { return nil }
        return config
    }

    /// Unplugs the install drives from the running guest (so a live snapshot matches the next start) and drops them
    /// from vm.json; deletes the ones in the VM's secrets (the unattend image holds the password).
    private func finish(_ uuid: String?) async {
        var ended: SavedSettings?
        do {
            ended = try await vm.exclusive {
                guard let config = await self.unfinished(uuid) else { return nil }
                if let machine = await self.vm.running() as? VirtualMachine {
                    do { try await machine.detachDrives(config.installDriveIndices) } catch {
                        DaemonLog.write("\(config.name): cannot unplug the install drives, they go at the next start: \(error)")
                    }
                }
                if config.isolated {
                    try await self.isolate(config)
                    return nil
                }
                return try await self.recordEnd(config)
            }
        } catch { DaemonLog.write("\(vm.name): installed, but cannot finish its setup: \(error)") }
        // The session's pass skipped the Windows setup (the password that must not expire among it) while installing:
        // run it now rather than at the next start or daemon reload, which may be weeks away.
        if let ended { await guestFollows(ended) }
    }

    @discardableResult
    private func recordEnd(_ config: VMConfig) throws -> SavedSettings {
        let finished = try home.change(config.name) { config in if config.install != nil { config = config.finishingInstall() } }
        deleteSecretDrives(config)
        return finished
    }

    /// Ends the install of a VM created isolated and restarts it, cut off from now on; the VM's lock is held. The new
    /// session does the Windows setup that installing held back. vm.json says the install is over only once the machine
    /// with the network is gone: a daemon that dies before that leaves an unfinished install, never a VM that passes for
    /// isolated and is not.
    private func isolate(_ config: VMConfig) async throws {
        restarting = true
        defer { restarting = false }
        let machine = await vm.running()
        if let machine {
            let guest = await vm.guestService()
            // Now, so the services of the next boot already start with the proxy's variables.
            if let problem = await guest?.reconcile(.egressProxy, endingInstall: true) { DaemonLog.write("\(config.name): \(problem)") }
            // setup.ps1 runs inside the first sign-in, and Windows does not finish a shutdown, asked by ACPI or in the
            // guest, while that goes on: wait for the desktop first.
            let shutdown = "for ($i = 0; $i -lt 90 -and -not (Get-Process explorer -ErrorAction SilentlyContinue); $i++) { Start-Sleep 2 }; Start-Sleep 10; shutdown.exe /s /f /t 0"
            _ = try? await guest?.execRun(.init(vm: config.name, argv: ["powershell.exe", "-NoProfile", "-Command", shutdown], timeout: 240), maintenance: true)
            for _ in 0..<120 {
                guard await machine.isRunning else { break }
                try await clock.sleep(for: .seconds(1))
            }
        }
        await vm.stop(timeout: .zero)
        try recordEnd(config)
        if machine != nil { _ = try await vm.start() }
    }

    /// An install that is not resumed: recorded as failed, and the unattend image (plain-text password) deleted.
    /// A VM created isolated is also stopped: the network the install needed must not outlive it.
    private func fail(_ uuid: String?, _ reason: String) async {
        DaemonLog.write("\(vm.name): Windows install failed: \(reason)")
        try? await vm.exclusive {
            guard let config = await self.unfinished(uuid) else { return }
            _ = try? self.home.update(config.name) { config in config.install?.failure = reason }
            await self.deleteSecretDrives(config)
            if config.isolated { await self.vm.stop(timeout: .zero) }
        }
    }

    private func deleteSecretDrives(_ config: VMConfig) {
        for path in config.install?.drives ?? [] where path.hasPrefix(config.secretsDirectory + "/") {
            try? FileManager.default.removeItem(atPath: path)
        }
    }
}
