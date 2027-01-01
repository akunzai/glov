import Foundation
import GlovCore
import GlovDaemonAPI
import Synchronization

/// One process started through `exec.start`. Output is kept twice: the last `ringCapacity` bytes in memory
/// and everything in `logPath`. Confined to its `VMGuestService`.
final class Job {
    static let ringCapacity = 1 << 20

    let id: String
    let pid: Int
    let logPath: String
    private var log: FileHandle?
    private(set) var ring: [UInt8] = []
    /// Bytes of output seen so far; `ring` holds the last `ring.count` of them.
    private(set) var total = 0
    private var newlines = 0
    private var endsWithNewline = true
    var code: Int?
    var lost = false
    enum Kind {
        case user
        /// The daemon's own work: not in `busyWork`, and its log goes when it ends.
        case maintenance
        /// An isolated VM's command (`PeerRelay`), whose log goes when `endPeerJob` says it was read.
        case peer
    }
    var kind = Kind.user
    /// A peer's command wrote more than `VMGuestService.maxPeerOutput`, so it was stopped and the rest dropped.
    var overflowed = false
    /// The guest ends it with the session.
    var leased = false
    private var discarded = false

    init(id: String, pid: Int, logPath: String) throws {
        self.id = id
        self.pid = pid
        self.logPath = logPath
        FileManager.default.createFile(atPath: logPath, contents: nil, attributes: [.posixPermissions: 0o600])
        log = try FileHandle(forWritingTo: URL(fileURLWithPath: logPath))
    }

    var finished: Bool { code != nil || lost }
    var lineCount: Int { newlines + (endsWithNewline ? 0 : 1) }
    var ringStart: Int { total - ring.count }

    func append(_ data: Data) {
        guard !data.isEmpty, !finished, !discarded else { return }
        try? log?.write(contentsOf: data)
        ring += data
        if ring.count > Self.ringCapacity { ring.removeFirst(ring.count - Self.ringCapacity) }
        total += data.count
        newlines += data.reduce(0) { $0 + ($1 == 10 ? 1 : 0) }
        endsWithNewline = data.last == 10
    }

    func close() {
        try? log?.close()
        log = nil
    }

    /// Drops what it wrote and all it still writes: a Guest Service taken over by the guest may never report its exit.
    func discard() {
        close()
        discarded = true
        ring = []
    }

    /// The last `lines` lines, at most `maxBytes`, with CRLF turned into LF.
    func tail(lines: Int = 50, maxBytes: Int = 32 * 1024) -> String {
        var seen = 0
        var start = ring.count
        while start > 0 {
            if ring[start - 1] == 10, start != ring.count { seen += 1; if seen == lines { break } }
            start -= 1
        }
        if ring.count - start > maxBytes { start = ring.count - maxBytes }
        return Self.text(ring[start...])
    }

    /// Length of `bytes` without a UTF-8 sequence cut off at its end.
    static func completeLength(_ bytes: ArraySlice<UInt8>) -> Int {
        var end = bytes.endIndex
        if let lead = (max(bytes.startIndex, end - 4)..<end).last(where: { bytes[$0] & 0xC0 != 0x80 }) {
            let b = bytes[lead]
            let needed = b >= 0xF0 ? 4 : b >= 0xE0 ? 3 : b >= 0xC0 ? 2 : 1
            if lead + needed > end { end = lead }
        }
        return end - bytes.startIndex
    }

    static func text(_ bytes: ArraySlice<UInt8>) -> String {
        String(decoding: bytes, as: UTF8.self).replacingOccurrences(of: "\r\n", with: "\n")
    }
}

/// Everything the daemon does with one VM's Guest Service: the channel, jobs, file and copy operations.
public actor VMGuestService {
    static let maxFinishedJobs = 50

    let config: VMConfig
    let channel: GuestChannel
    /// Every request to the Guest Service goes through this, not through `channel` (which keeps the session and its events).
    let client: GuestServiceClient
    private var jobs: [String: Job] = [:]
    private var running: [Int: Job] = [:]
    private var finishedOrder: [String] = []
    private var nextJob: Int
    /// Output that arrived for a pid before `exec.start` returned it, while a start is in flight.
    private var orphans: [Int: [GuestEvent]] = [:]
    /// What `orphans` holds, in bytes: a command that runs already has its answer on the way, so more is a hostile guest.
    private var orphaned = 0
    static let maxOrphaned = 16 << 20
    private var startsInFlight = 0
    private var pump: Task<Void, Never>?
    /// Shares being synced now, with the task syncing each: one sync per share at a time.
    var syncing: [String: Task<Results.ShareSync, any Error>] = [:]
    /// Where each running sync is, for `share.status`.
    var syncProgress: [String: SyncStage] = [:]
    /// How often a sync asks the guest how its listing is going, and how long the listing may make no progress.
    var syncWatch: (interval: Duration, stall: Duration, clock: any GlovClock)
    /// Timeout for a single `file.read` chunk request (`readChunk`); shortened in tests.
    var fileReadTimeout: Duration = .seconds(30)
    /// The most output an isolated VM's command may write, all of it kept on the Mac until the VM has read it.
    var maxPeerOutput = 512 << 20
    /// What isolated VMs do here now besides their commands (`beginPeerWork`), as `busyWork` names it.
    private var peerWork: [UUID: String] = [:]
    private var stopped = false
    /// Set when the guest was restored from a snapshot: its clock is from the past, so the next session starts with `time.sync`.
    private var syncTimeOnSession = false
    /// VZ shares: how each was mounted since the session began (`mountShares`).
    private var shareMounts: [Results.ShareMount] = []
    private var mounting: Task<Void, Never>?
    /// A session arrived during an update; its mounts run once the update ends.
    private var mountsPending = false
    private var checking: Task<Void, Never>?
    private var sessionID = UUID()
    private var updateStatus = Results.GuestServiceCheck(state: "unknown", problem: "not checked yet")
    private let guestServiceDirectory: String
    public private(set) var isUpdating = false
    private let reconciler: GuestReconciler

    private struct WeakBox: @unchecked Sendable {
        weak var value: VMGuestService?
    }

    private final class ServiceRef: Sendable {
        let box = Mutex(WeakBox())
    }

    /// The QEMU virtio-serial channel (`guestSocketPath`).
    public init(config: VMConfig, guestServiceDirectory: String = GuestServiceDistribution.directory) {
        self.init(config: config, channel: GuestChannel(socketPath: config.guestSocketPath, log: DaemonLog.vm(config.name)), guestServiceDirectory: guestServiceDirectory)
    }

    /// `defaultOS` is the guest OS to assume before the Guest Service has said (its VM engine's `guestOS`).
    /// `clock` times share syncs' progress watch and Guest Service updates, and gives the time a guest is set to.
    public init(
        config: VMConfig, channel: GuestChannel, guestServiceDirectory: String = GuestServiceDistribution.directory, defaultOS: String = "windows",
        clock: any GlovClock = .system, desiredState: GuestReconciler.DesiredState? = nil
    ) {
        self.clock = clock
        syncWatch = (.seconds(10), .seconds(120), clock)
        self.defaultOS = defaultOS
        self.guestServiceDirectory = guestServiceDirectory
        self.config = config
        self.channel = channel
        client = GuestServiceClient(vm: config.name, channel: channel)
        // Log files outlive the daemon; never reuse a job id whose log is still on disk. Those of an earlier daemon
        // count as finished jobs: the newest are kept within `maxFinishedJobs`, and later jobs push them out in turn.
        let existing = (try? FileManager.default.contentsOfDirectory(atPath: config.jobsDirectory)) ?? []
        let numbers = existing.compactMap { $0.hasPrefix("j") && $0.hasSuffix(".log") ? Int($0.dropFirst().dropLast(4)) : nil }.sorted()
        nextJob = numbers.last.map { $0 + 1 } ?? 1
        for n in numbers.dropLast(Self.maxFinishedJobs) { try? FileManager.default.removeItem(atPath: config.jobsDirectory + "/j\(n).log") }
        finishedOrder = numbers.suffix(Self.maxFinishedJobs).map { "j\($0)" }
        // A maintenance or peer job's log is removed when it ends; one left by a daemon that stopped first is of no use.
        for name in existing where name.hasPrefix("maintenance-") || name.hasPrefix("peer-") { try? FileManager.default.removeItem(atPath: config.jobsDirectory + "/" + name) }
        let serviceRef = ServiceRef()
        reconciler = GuestReconciler(
            vmName: config.name,
            vmDirectory: config.directory,
            desired: desiredState ?? .init(allowWindowsSetup: { [installed = config.install == nil] in installed }),
            ops: GuestReconciler.GuestOps(
                sessionInfo: { [channel] in await channel.info },
                request: { [channel] method, params in try await channel.request(method, params) },
                execMaintenance: { [serviceRef] params in
                    guard let service = serviceRef.box.withLock({ $0.value }) else { throw GuestServiceError.notConnected }
                    return try await service.execRun(params, maintenance: true)
                },
                writeFile: { [serviceRef, vmName = config.name] path, text in
                    guard let service = serviceRef.box.withLock({ $0.value }) else { throw GuestServiceError.notConnected }
                    _ = try await service.fileWrite(.init(vm: vmName, path: path, text: text))
                }
            )
        )
        serviceRef.box.withLock { $0.value = self }
    }

    public func start() async {
        let events = await channel.events()
        pump = Task { for await e in events { await self.handle(e) } }
        await channel.start()
    }

    public func stop() async {
        mounting?.cancel()
        checking?.cancel()
        await reconciler.stop()
        await channel.stop()
        pump?.cancel()
        stopped = true
        loseRunningJobs()
        for job in jobs.values { job.close() }
    }

    /// The guest was restored from a snapshot: jobs from before are gone, the session is reopened and the guest clock set once the Guest Service answers.
    public func guestRestored() async {
        syncTimeOnSession = true
        loseRunningJobs()
        await channel.reset()
    }

    /// Called for a VM started straight into a snapshot, whose channel is new.
    public func expectTimeSync() { syncTimeOnSession = true }

    /// The Mac woke: a QEMU guest's clock stood still while it slept. Set it now if the Guest Service answers,
    /// else when its next session opens. The flag goes first, so a session opening during the check takes it over.
    public func hostWoke() async {
        syncTimeOnSession = true
        guard await channel.isReady, syncTimeOnSession else {
            DaemonLog.write("\(config.name): host woke; setting the guest clock on its next session")
            return
        }
        syncTimeOnSession = false
        DaemonLog.write("\(config.name): host woke; setting the guest clock")
        await syncGuestClock()
    }

    func syncGuestClock() async {
        let millis = Int(clock.date.timeIntervalSince1970 * 1000)
        do { _ = try await client.timeSync(unixMillis: millis) } catch {
            DaemonLog.write("time.sync failed for \(config.name): \(error)")
            // A session event handled late (after guestRestored reset the channel) sends this while the channel
            // reconnects; leave the clock to the next session rather than drop it.
            switch error as? GuestServiceError {
            case .notConnected?, .notResponding?: syncTimeOnSession = true
            default: break
            }
        }
    }

    public var isReady: Bool { get async { await channel.isReady } }

    /// A share sync's progress watch at test speed, on `clock` (the Guest Service's own by default) so that a test can
    /// move the watch's time on without timing out the requests it makes.
    func setSyncWatchForTesting(interval: Duration, stall: Duration, clock: (any GlovClock)? = nil) { syncWatch = (interval, stall, clock ?? self.clock) }
    func setFileReadTimeoutForTesting(_ timeout: Duration) { fileReadTimeout = timeout }

    /// Whether `path` exists in the guest; false too when the Guest Service cannot answer.
    func guestFileExists(_ path: String) async -> Bool {
        (try? await client.fileStat(path))?.exists == true
    }

    /// Reads up to the last `maxBytes` of `path` from the guest; nil when missing, a directory, or unreadable.
    func guestFileTail(_ path: String, maxBytes: Int = 8192) async -> String? {
        guard let stat = try? await client.fileStat(path), stat.exists, !stat.isDir else { return nil }
        let size = stat.size
        if size <= 0 { return "" }
        let length = min(size, maxBytes, 524_288)
        let offset = size - length
        guard let chunk = try? await client.fileRead(path, offset: offset, length: length) else { return nil }
        return WindowsInstall.decodeGuestText(chunk.data, dropPartialFirstLine: offset > 0)
    }

    public func status() async -> Results.GuestServiceStatus {
        guard let info = await channel.info else {
            return .init(state: await channel.problem == nil ? "connecting" : "incompatible", problem: await channel.problem, update: .init(state: "unknown", problem: "Guest Service is not connected"))
        }
        let shares = shareMounts.isEmpty ? nil : shareMounts
        let busy = busyWork.map(\.label)
        if await channel.unresponsive {
            // The user and boot seen last may no longer be true: the guest may be rebooting.
            return .init(state: "unresponsive", os: info.os, version: info.version, problem: await channel.problem, shares: shares, update: .init(state: "unknown", currentVersion: info.version, problem: "Guest Service is not responding"), busy: busy)
        }
        return .init(
            state: "ready", os: info.os, version: info.version, user: info.user, bootId: info.bootId, problem: await channel.problem,
            shares: shares, update: updateStatus, connectionID: sessionID.uuidString, busy: busy)
    }

    /// The guest's `guest.stats`, or why there is none: not ready, too old, or no answer.
    func guestStats() async -> (Results.GuestStats?, String?) {
        let status = await status()
        guard status.state == "ready" else { return (nil, "Guest Service \(status.state)" + (status.problem.map { ": " + $0 } ?? "")) }
        do {
            return (try await client.guestStats(), nil)
        } catch {
            return (nil, "\(error)")
        }
    }

    // MARK: agent maintenance

    private func updater(binary: String, home: GlovHome) -> GuestServiceUpdate {
        var update = GuestServiceUpdate(vm: config.name, binary: binary, home: home,
            status: { [self] in .init(name: config.name, state: "running", agent: await status()) },
            execute: { [self] argv, timeout in
                try await execRun(.init(vm: config.name, argv: argv, timeout: timeout), maintenance: true)
            }, copy: { [self] source, target in
                _ = try await copyToVM(.init(vm: config.name, hostPath: source, guestPath: target), current: try home.loadConfig(config.name))
            })
        update.clock = clock
        return update
    }

    public func checkGuestService(binary: String? = nil) async -> Results.GuestServiceCheck {
        if isUpdating { return .init(state: "unknown", problem: "Guest Service update in progress") }
        let generation = sessionID
        let session = await channel.info
        var result: Results.GuestServiceCheck
        do {
            let os = session?.os ?? defaultOS
            let target = try await Blocking.run { [guestServiceDirectory] in try GuestServiceDistribution.target(os: os, binary: binary, directory: guestServiceDirectory) }
            var check = updater(binary: target.path, home: GlovHome(path: (config.directory as NSString).deletingLastPathComponent))
            check.targetVersion = target.version
            result = await check.check()
        } catch {
            result = .init(state: "unknown", currentVersion: session?.version, problem: "\(error)")
        }
        // A result from an old connection must never overwrite the next session's check.
        if binary == nil, generation == sessionID, !isUpdating, !Task.isCancelled { updateStatus = result }
        return result
    }

    public func updateGuestService(_ p: Params.GuestService, home: GlovHome) async throws -> GuestServiceUpdate.Outcome {
        guard !isUpdating else { throw GuestServiceUpdateError("a Guest Service update is already running") }
        let work = busyWork.map(\.label)
        let busy = work.isEmpty ? [] : [work.joined(separator: ", ")]
        guard busy.isEmpty || p.force == true else {
            throw GuestServiceUpdateError("\(busy.joined(separator: "; ")); wait for them or use --force to allow interruption")
        }
        // A sync can be repeated and holds no job: --force cancels it rather than waiting for it.
        if p.force == true { await cancelSyncs() }
        // --force interrupts jobs only; whatever else runs now (an exec start, a mount, or work begun during the wait
        // above) must finish first.
        let pending = busyWork.filter { $0.kind != .job }.map(\.label)
        guard pending.isEmpty else {
            throw GuestServiceUpdateError("\(pending.joined(separator: ", ")) in progress; wait and retry the Guest Service update (--force cancels a share sync, not an exec start or share mount)")
        }
        isUpdating = true
        await reconciler.setUpdating(true)
        func endUpdate() async {
            isUpdating = false
            await reconciler.setUpdating(false)
            if mountsPending {
                mountsPending = false
                mounting = Task { await self.mountShares() }
            }
        }
        var update: GuestServiceUpdate
        do {
            // Let the session's read-only check finish before replacing the service.
            await checking?.value
            let os = (await channel.info)?.os ?? defaultOS
            let target = try await Blocking.run { [guestServiceDirectory] in try GuestServiceDistribution.target(os: os, binary: p.binary, directory: guestServiceDirectory) }
            let timeout = p.timeout ?? 120
            guard timeout.isFinite, timeout > 0, timeout <= 3600 else { throw GuestServiceUpdateError("timeout must be between 0 and 3600 seconds") }
            update = updater(binary: target.path, home: home)
            update.timeout = timeout
            update.beforeInstall = { [self] in await stopPeerJobs() }
        } catch {
            await endUpdate()
            throw error
        }
        updateStatus = .init(state: "unknown", problem: "Guest Service update in progress")
        do {
            let outcome = try await update.run()
            await endUpdate()
            _ = await checkGuestService()
            return outcome
        } catch {
            updateStatus = .init(state: "unknown", currentVersion: (await channel.info)?.version, problem: "update failed: \(error)")
            await endUpdate()
            throw error
        }
    }

    // MARK: reboot

    /// Readies the guest for `vm.reboot`: refuses while managed work runs, naming it, unless `force`, which cancels share
    /// syncs and mounts (a reboot ends jobs anyway, and a new session mounts the shares again).
    func prepareReboot(force: Bool) async throws {
        let busy = busyWork.map(\.label)
        guard busy.isEmpty || force else {
            throw RPCError(code: RPCError.failed, message: "VM \(config.name) is busy: \(busy.joined(separator: ", ")); wait for them, or reboot with --force to interrupt them")
        }
        guard force else { return }
        await cancelSyncs()
        mounting?.cancel()
    }

    // MARK: managed work

    /// One piece of managed work a Guest Service update or a reboot would cut off.
    struct BusyWork: Equatable {
        enum Kind { case job, execStart, shareSync, shareMount, update }
        var kind: Kind
        var label: String
    }

    /// Everything managed running in the guest, in the words `status().busy`, an update and a reboot all use. Maintenance
    /// execs (the Guest Service update's own) are left out.
    var busyWork: [BusyWork] {
        running.values.filter { $0.kind != .maintenance }.map(\.id).sorted().map { .init(kind: .job, label: "job \($0)") }
            + (startsInFlight > 0 ? [.init(kind: .execStart, label: "an exec start")] : [])
            + peerWork.values.sorted().map { .init(kind: .shareSync, label: $0) }
            + syncing.keys.sorted().map { .init(kind: .shareSync, label: "share sync \($0)") }
            + shareMounts.filter { $0.state == "mounting" }.map { .init(kind: .shareMount, label: "share mount \($0.name)") }
            + (isUpdating ? [.init(kind: .update, label: "a Guest Service update")] : [])
    }

    /// Cancels every share sync and waits for each to end.
    private func cancelSyncs() async {
        let syncs = Array(syncing.values)
        for sync in syncs { sync.cancel() }
        for sync in syncs { _ = try? await sync.value }
    }

    /// The jobs from before a new session or a snapshot restore are gone: report each as lost.
    private func loseRunningJobs() {
        for job in running.values { finish(job, lost: true) }
        running = [:]
    }

    /// The guest OS to assume before the Guest Service has said.
    private let defaultOS: String
    let clock: any GlovClock

    /// Asks a Windows Guest Service to restart the guest; it answers before the guest goes down.
    func requestReboot() async throws { try await client.powerReboot() }

    // MARK: share mounts

    /// Mounts each of the VM's shares (virtiofs devices attached at start) through the Guest Service's exec, as root: the
    /// directory is created, a path that already is a mount point is left alone. A failure is logged and shown in the
    /// agent status; the VM carries on. A new session (a reboot) runs this again, since mounts do not survive one.
    func mountShares() async {
        for (i, share) in config.shares.enumerated() {
            if Task.isCancelled { return }
            var state = Results.ShareMount(name: share.name, guestPath: share.guestPath, state: "mounted")
            do { try await mount(share) } catch {
                if Task.isCancelled { return }
                let why = (error as? ShareMountFailure)?.message ?? "\(error)"
                state.state = "failed"
                state.problem = why
                DaemonLog.write("\(config.name): cannot mount share \(share.name) at \(share.guestPath): \(why)")
            }
            if i < shareMounts.count, shareMounts[i].name == share.name { shareMounts[i] = state }
        }
    }

    /// Mounts one share as root without trusting the guest's file system: every directory from `/` down to the guest
    /// path must be a real directory owned by root and not writable by group or others (so no other user can swap a
    /// component for a link between the check and the mount); missing ones are created one at a time with mode 0755 and
    /// checked again. Any failed check skips the share. A path that already is a mount point is left alone.
    private func mount(_ share: VMConfig.Share) async throws {
        let components = ShareMount.components(of: share.guestPath)
        var exists = true
        for (i, path) in components.enumerated() {
            let last = i == components.count - 1
            if last, exists, try await run(ShareMount.isMountedArguments(share)).code == 0 { return }  // its root is the host's folder
            if exists {
                let r = try await run(ShareMount.statArguments(path))
                if r.code == 0 {
                    if let problem = ShareMount.directoryProblem(path, statOutput: r.tail) { throw ShareMountFailure(message: problem) }
                    continue
                }
                exists = false  // everything below a missing directory is missing too
            }
            let made = try await run(ShareMount.createComponentArguments(path))
            guard made.code == 0 else { throw ShareMountFailure(message: failure("mkdir", made)) }
            let r = try await run(ShareMount.statArguments(path))
            if r.code != 0 { throw ShareMountFailure(message: failure("stat", r)) }
            if let problem = ShareMount.directoryProblem(path, statOutput: r.tail) { throw ShareMountFailure(message: problem) }
        }
        let r = try await run(ShareMount.mountArguments(share))
        guard r.code == 0 else { throw ShareMountFailure(message: failure("mount", r)) }
    }

    private func failure(_ command: String, _ r: Results.ExecRun) -> String {
        let output = r.tail.trimmingCharacters(in: .whitespacesAndNewlines)
        return "\(command) " + (r.exited ? "exited with \(r.code ?? -1)" : "did not finish") + (output.isEmpty ? "" : ": " + output)
    }

    private struct ShareMountFailure: Error { var message: String }

    private func run(_ argv: [String]) async throws -> Results.ExecRun {
        try await execRun(.init(vm: config.name, argv: argv, timeout: 30))
    }

    // MARK: reconciliation

    var holdsTmpfsSecrets: Bool { get async { await reconciler.holdsTmpfsSecrets } }
    var reconciliationGeneration: UInt64 { get async { await reconciler.completedPasses } }

    @discardableResult
    func reconcile(_ setting: GuestSetting, force: Bool = false, endingInstall: Bool = false) async -> String? {
        await reconciler.reconcile(setting, force: force, endingInstall: endingInstall)
    }

    /// Runs the session's whole reconciliation again, as when the Guest Service connects (`GuestSettingChange.sessionPass`).
    func reconcileSession() async { await reconciler.onSession() }

    @discardableResult
    public func waitForReconciliation(after previous: UInt64 = 0) async -> UInt64 {
        await reconciler.waitForReconciliation(after: previous)
    }

    // MARK: events

    private func handle(_ event: GuestEvent) async {
        switch event {
        case .session:
            sessionID = UUID()
            checking?.cancel()
            updateStatus = .init(state: "unknown", problem: isUpdating ? "Guest Service update in progress" : "check in progress")
            if !isUpdating { checking = Task { _ = await self.checkGuestService() } }
            // A new session (a reconnect, or a new boot): whatever was running before is no longer reported on.
            loseRunningJobs()
            if syncTimeOnSession {
                syncTimeOnSession = false
                Task { await self.syncGuestClock() }
            }
            if isUpdating { await reconciler.deferSession() } else { await reconciler.onSession() }
            if config.engine == .vz, !config.shares.isEmpty {
                mounting?.cancel()
                shareMounts = config.shares.map { .init(name: $0.name, guestPath: $0.guestPath, state: "mounting") }
                // An update restarts the Guest Service before releasing its exec guard; mount after that guard is released.
                if isUpdating { mountsPending = true } else { mounting = Task { await self.mountShares() } }
            }
        case .output, .exit:
            handleJobEvent(event)
        }
    }

    private func handleJobEvent(_ event: GuestEvent) {
        switch event {
        case .session:
            break
        case .output(let pid, _, let data):
            if let job = running[pid] { append(data, to: job) } else { keep(event, pid: pid, size: data.count) }
        case .exit(let pid, let code):
            if let job = running[pid] {
                running[pid] = nil
                if job.lost { return }  // `stopPeerJobs` ended it: the code is not the command's own
                job.code = code
                finish(job, lost: false)
            } else {
                keep(event, pid: pid, size: 0)
            }
        }
    }

    /// Keeps an event that came before the answer to its `exec.start`.
    private func keep(_ event: GuestEvent, pid: Int, size: Int) {
        guard startsInFlight > 0, orphaned <= Self.maxOrphaned else { return }
        orphaned += 256 + size
        orphans[pid, default: []].append(event)
    }

    var orphanedForTesting: Int { orphaned }

    private func append(_ data: Data, to job: Job) {
        if job.kind == .peer, jobs[job.id] != nil, job.total + data.count > maxPeerOutput {
            if !job.overflowed {
                job.overflowed = true
                Task { try? await client.execKill(pid: job.pid) }
            }
            return
        }
        job.append(data)
    }

    private func finish(_ job: Job, lost: Bool) {
        if lost { job.lost = true }
        job.close()
        if job.kind == .peer { return }
        if job.kind == .maintenance {
            jobs[job.id] = nil
            try? FileManager.default.removeItem(atPath: job.logPath)
            return
        }
        finishedOrder.append(job.id)
        while finishedOrder.count > Self.maxFinishedJobs {
            let old = finishedOrder.removeFirst()
            jobs[old] = nil
            try? FileManager.default.removeItem(atPath: config.jobsDirectory + "/" + old + ".log")
        }
    }

    // MARK: exec

    private func startJob(_ p: Params.Exec, kind: Job.Kind = .user) async throws -> Job {
        // Asked for first: between the guard and `startsInFlight` nothing may wait. If the session changes before the start
        // arrives, the guest ends the command at the next heartbeat.
        let lease = kind == .peer ? await channel.lease : nil
        guard !isUpdating || kind == .maintenance else { throw GuestServiceUpdateError("Guest Service update in progress; retry after it finishes") }
        guard !p.argv.isEmpty else { throw RPCError(code: RPCError.invalidParams, message: "argv must not be empty") }
        // The Guest Service hands its own variables to a command as SYSTEM: those of its boot, maybe from before isolation.
        let env = config.restrictsNetwork ? WindowsEgressProxy.environment.merging(p.env ?? [:]) { $1 } : p.env
        let start = GuestServiceClient.ExecStart(argv: p.argv, stdin: p.stdin != nil, cwd: p.cwd, env: env, as: p.as, lease: lease)

        startsInFlight += 1
        defer { startsInFlight -= 1; if startsInFlight == 0 { orphans = [:]; orphaned = 0 } }
        let started = try await client.execStart(start)
        let pid = started.pid

        try FileManager.default.createDirectory(atPath: config.jobsDirectory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        let id = switch kind {
        case .user: "j\(nextJob)"
        case .maintenance: "maintenance-" + UUID().uuidString
        case .peer: "peer-" + UUID().uuidString
        }
        let job = try Job(id: id, pid: pid, logPath: config.jobsDirectory + "/" + id + ".log")
        job.kind = kind
        job.leased = started.leased == true
        if kind == .user { nextJob += 1 }
        jobs[job.id] = job
        running[pid] = job
        for event in orphans.removeValue(forKey: pid) ?? [] { handleJobEvent(event) }

        if let text = p.stdin {
            do { try await client.execStdin(pid: pid, data: Data(text.utf8), eof: true) } catch {
                try? await client.execKill(pid: pid)
                throw error
            }
        }
        return job
    }

    func execStart(_ p: Params.Exec) async throws -> Results.JobStarted { .init(jobId: try await startJob(p).id) }

    func execRun(_ p: Params.Exec, maintenance: Bool = false) async throws -> Results.ExecRun {
        let job = try await startJob(p, kind: maintenance ? .maintenance : .user)
        let cap: Double = maintenance ? 300 : 50
        let deadline = ContinuousClock.now + .seconds(min(max(p.timeout ?? 30, 0), cap))
        // shortcut: polling every 25 ms, fine for a 50 s wait; use continuations if many runs wait at once.
        while !job.finished && ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(25)) }
        return .init(
            jobId: job.id, exited: job.code != nil, code: job.code, lost: job.lost, tail: job.tail(), lineCount: job.lineCount, logPath: job.logPath)
    }

    // MARK: an isolated VM's work (PeerRelay)

    /// Names a sync or copy among the VM's busy work until `endPeerWork`; refused during a Guest Service update.
    func beginPeerWork(_ label: String) throws -> UUID {
        guard !isUpdating else { throw GuestServiceUpdateError("VM \(config.name)'s Guest Service is being updated; try again when that is done") }
        let id = UUID()
        peerWork[id] = label
        return id
    }

    func endPeerWork(_ id: UUID) { peerWork[id] = nil }

    /// Starts a command as the signed-in user; the caller follows its log and ends it with `endPeerJob`.
    func startPeerJob(argv: [String], cwd: String) async throws -> (id: String, logPath: String, leased: Bool) {
        let job = try await startJob(.init(vm: config.name, argv: argv, cwd: cwd, as: "user"), kind: .peer)
        return (job.id, job.logPath, job.leased)
    }

    struct PeerJobState { var total: Int; var code: Int?; var lost: Bool; var overflowed: Bool }

    func peerJobState(_ id: String) -> PeerJobState {
        guard let job = jobs[id] else { return .init(total: 0, code: nil, lost: true, overflowed: false) }
        return .init(total: job.total, code: job.code, lost: job.lost || stopped, overflowed: job.overflowed)
    }

    /// Stops the command if it still runs, and removes its log.
    func endPeerJob(_ id: String) async {
        guard let job = jobs[id] else { return }
        if !job.finished { do { try await client.execKill(pid: job.pid) } catch { killOnceItAnswers(job) } }
        jobs[id] = nil
        job.discard()
        // Still in `running` until its exit arrives: busyWork names what may not have ended.
        try? FileManager.default.removeItem(atPath: job.logPath)
    }

    /// Stops every isolated VM's command before the Guest Service is replaced: one that knows no leases would leave them
    /// running, and the new one does not know them.
    private func stopPeerJobs() async {
        for job in running.values where job.kind == .peer && !job.finished {
            finish(job, lost: true)
            do { try await client.execKill(pid: job.pid) } catch { DaemonLog.write("\(config.name): cannot stop an isolated VM's command before the update: \(error)") }
        }
    }

    /// For a command whose kill did not arrive: the session may recover, and the command with it. A session that does not
    /// marks it lost, and the guest ends it by its lease.
    private func killOnceItAnswers(_ job: Job) {
        Task {
            while running[job.pid] === job, !stopped {
                do { return try await client.execKill(pid: job.pid) } catch GuestServiceError.remote { return } catch {}
                try? await clock.sleep(for: .seconds(1))
            }
        }
    }

    func setMaxPeerOutputForTesting(_ bytes: Int) { maxPeerOutput = bytes }

    private func job(_ id: String) throws -> Job {
        guard let job = jobs[id] else {
            throw RPCError(code: RPCError.failed, message: "no job \(String(reflecting: id)) on this VM (known: \(jobs.keys.sorted().joined(separator: ", ")); only the last \(Self.maxFinishedJobs) finished jobs are kept)")
        }
        return job
    }

    func execRead(_ p: Params.ExecRead) throws -> Results.ExecRead {
        let job = try job(p.jobId)
        let wanted = min(max(p.cursor ?? 0, 0), job.total)
        let from = max(wanted, job.ringStart)
        let limit = min(max(p.maxBytes ?? 32 * 1024, 1), 256 * 1024)
        let end = min(job.total, from + limit)
        let slice = job.ring[(from - job.ringStart)..<(end - job.ringStart)]
        // A UTF-8 sequence cut by maxBytes is left for the next read, unless nothing more will come.
        var keep = end == job.total && job.finished ? slice.count : Job.completeLength(slice)
        if keep == 0, slice.count == limit { keep = limit }  // maxBytes holds no whole character: else it would wait forever
        return .init(
            data: Job.text(slice.prefix(keep)), cursor: from + keep, exited: job.code != nil, code: job.code, lost: job.lost,
            dropped: wanted < job.ringStart, logPath: job.logPath)
    }

    func execKill(_ p: Params.ExecKill) async throws {
        let job = try job(p.jobId)
        if job.lost { throw RPCError(code: RPCError.failed, message: "job \(job.id) was lost when the Guest Service reconnected; it may still run in the guest, so kill it by name with exec") }
        if let code = job.code { throw RPCError(code: RPCError.failed, message: "job \(job.id) already exited with code \(code)") }
        try await client.execKill(pid: job.pid)
    }
}
