import Foundation

/// Owns the qemu and swtpm child processes of one VM and its QMP connection.
public actor VirtualMachine: DisplaySizeOffering {
    public let config: VMConfig
    /// Needed to start only: a QEMU that runs is attached to and stopped without them, as while Homebrew upgrades them.
    private let tools: Result<(qemu: String, swtpm: String?), any Error>
    private var qemu: Process?
    private var swtpm: Process?
    private var qmp: QMPClient?
    /// The D-Bus connection to QEMU's display, once opened; `displayRefused` once QEMU has none (started without it).
    private var display: DBusPeer?
    private var displayRefused = false
    private var displayOpening: Task<DBusPeer?, any Error>?
    private var pointerFeed: Task<PointerFeed?, Never>?
    /// No feed is asked for before then, after one failed.
    private var pointerRetry = ContinuousClock.now
    /// A qemu this actor did not spawn (found through `qemu.pid` after a daemon restart).
    private var attached: RunningProcess?
    private var attachedPid: Int32? { attached?.pid }

    /// Resolves `qemu-system-aarch64` (glov-qemu first, see `findQEMU`) and `swtpm` when the config has a TPM on PATH,
    /// /opt/homebrew/bin or /usr/local/bin, because a LaunchAgent starts with a minimal PATH. `start` throws when one is missing.
    public init(config: VMConfig) {
        self.config = config
        tools = Result { (try Self.findQEMU(), config.tpm ? try Self.find("swtpm") : nil) }
    }

    /// Where the `akunzai/tap/glov-qemu` formula installs: keg-only, so it is never on PATH.
    public static let glovQEMUPrefixes = ["/opt/homebrew/opt/glov-qemu", "/usr/local/opt/glov-qemu"]

    /// `qemu-system-aarch64` from glov-qemu when it is installed (its virtio-balloon frees memory on macOS),
    /// else the first one `find` sees.
    public static func findQEMU(prefixes: [String] = glovQEMUPrefixes) throws -> String {
        try findQEMUTool("qemu-system-aarch64", prefixes: prefixes)
    }

    /// `qemu-img` from glov-qemu when it is installed, else the first one `find` sees.
    public static func findQEMUImg(prefixes: [String] = glovQEMUPrefixes) throws -> String {
        try findQEMUTool("qemu-img", prefixes: prefixes)
    }

    private static func findQEMUTool(_ name: String, prefixes: [String]) throws -> String {
        for prefix in prefixes {
            let candidate = prefix + "/bin/" + name
            if FileManager.default.isExecutableFile(atPath: candidate) { return candidate }
        }
        return try find(name)
    }

    /// Where glov looks for the EDK2 firmware that ships with a QEMU, under its prefix.
    public static let firmwareCodeSuffix = "/share/qemu/edk2-aarch64-code.fd"

    /// The firmware code to boot `configured` (`VMConfig.firmwareCode`) with the QEMU at `qemu`. A VM whose firmware is
    /// the one some QEMU install ships (Homebrew's qemu, glov-qemu, `WindowsProvisioner.defaultFirmware`, or
    /// `$(brew --prefix qemu)/...` given to `--firmware-code`) gets the one that ships with `qemu`, when that has one:
    /// the two formulas upgrade apart, and glov-qemu 11.1.3 hangs before Windows Boot Manager on the EDK2
    /// (stable202608) that Homebrew's qemu 11.2.0 ships (https://github.com/akunzai/glov/issues/88). Any other firmware
    /// is used as is.
    public static func firmwareCode(
        _ configured: String, qemu: String, exists: (String) -> Bool = { FileManager.default.fileExists(atPath: $0) }
    ) -> String {
        guard configured.hasSuffix(firmwareCodeSuffix), qemu.hasSuffix("/bin/qemu-system-aarch64") else { return configured }
        let own = String(qemu.dropLast("/bin/qemu-system-aarch64".count)) + firmwareCodeSuffix
        return exists(own) ? own : configured
    }

    /// True for a `qemu-system-aarch64 --version` of glov-qemu, which marks itself with this package version.
    public static func isBalloonBuild(version: String) -> Bool { version.contains("(glov-balloon)") }

    private static let versions = QEMUVersionCache()

    /// Whether the QEMU at `path` is glov-qemu, asked once per binary and remembered.
    public static func supportsBalloon(qemu path: String) -> Bool { isBalloonBuild(version: qemuVersion(of: path) ?? "") }

    /// Whether the QEMU at `path` tells the host each new pointer image of a Windows guest: others tell the one before it
    /// (https://github.com/virtio-win/kvm-guest-drivers-windows/issues/977). glov-qemu does from 11.1.3_2, whose
    /// `--version` is that of 11.1.3_1, so this goes by the Homebrew keg the binary is in.
    public static func sendsPointerImage(qemu path: String) -> Bool {
        let parts = URL(fileURLWithPath: path).resolvingSymlinksInPath().pathComponents
        guard let keg = parts.firstIndex(of: "glov-qemu"), keg > 0, parts[keg - 1] == "Cellar", keg + 1 < parts.count else { return false }
        return parts[keg + 1].compare("11.1.3_2", options: .numeric) != .orderedAscending
    }

    /// The first line of `qemu-system-aarch64 --version` at `path` ("QEMU emulator version 11.1.3 (glov-balloon)"),
    /// asked once per binary and remembered; nil when it cannot be run.
    public static func qemuVersion(of path: String) -> String? {
        versions.value(for: path) { path in
            versionOutput(of: path)?.split(whereSeparator: \.isNewline).first.map { $0.trimmingCharacters(in: .whitespaces) }
        }
    }

    private static func versionOutput(of qemu: String) -> String? {
        guard let result = try? Subprocess.run(qemu, ["--version"], errors: .discard) else { return nil }
        return String(decoding: result.output, as: UTF8.self)
    }

    /// The QEMU binary of the running VM: the one this actor spawned, or the attached process's.
    public func runningQEMUPath() -> String? {
        guard isRunning else { return nil }
        // The binary the process runs, not the one found: that is a Homebrew symlink an upgrade repoints under it.
        if let qemu { return Self.executablePath(of: qemu.processIdentifier) ?? (try? tools.get().qemu) }
        return attachedPid.flatMap { Self.executablePath(of: $0) }
    }

    public static func find(_ name: String) throws -> String {
        let path = (ProcessInfo.processInfo.environment["PATH"] ?? "").split(separator: ":").map(String.init)
        for dir in path + ["/opt/homebrew/bin", "/usr/local/bin"] {
            let candidate = dir + "/" + name
            if FileManager.default.isExecutableFile(atPath: candidate) { return candidate }
        }
        throw GlovError.executableNotFound(name)
    }

    public var isRunning: Bool {
        if let qemu { return qemu.isRunning }
        if let attached { return attached.isRunning }
        return false
    }
    public var processID: Int32? { isRunning ? (qemu?.processIdentifier ?? attachedPid) : nil }

    /// The pid in `qemu.pid` if it is alive and really is `qemu-system-aarch64` (a recycled pid is not).
    func liveQEMUPid() -> Int32? { Self.liveQEMUPid(pidFile: config.pidFilePath) }

    /// The pid in `pidFile` if it is alive and really is `qemu-system-aarch64`: a QEMU VM running with or without a daemon.
    public static func liveQEMUPid(pidFile: String) -> Int32? {
        guard let text = try? String(contentsOfFile: pidFile, encoding: .utf8),
            let pid = Int32(text.trimmingCharacters(in: .whitespacesAndNewlines)), kill(pid, 0) == 0
        else { return nil }
        guard executablePath(of: pid)?.hasSuffix("/qemu-system-aarch64") == true else { return nil }
        // After a crash of the Mac the file stays, and another VM's QEMU may have that pid now: it names its own file.
        if let arguments = processArguments(pid)?.arguments, let i = arguments.firstIndex(of: "-pidfile"), i + 1 < arguments.count {
            var own = stat(), this = stat()
            if stat(arguments[i + 1], &own) == 0, stat(pidFile, &this) == 0, own.st_ino != this.st_ino || own.st_dev != this.st_dev { return nil }
        }
        return pid
    }

    /// The executable `pid` runs. Once that file is deleted (a Homebrew upgrade removes the old keg while the VM runs)
    /// `proc_pidpath` fails, so this falls back to the path the process was started from, as the kernel recorded it.
    static func executablePath(of pid: Int32) -> String? {
        var buf = [UInt8](repeating: 0, count: 4 * Int(MAXPATHLEN))
        let n = proc_pidpath(pid, &buf, UInt32(buf.count))
        if n > 0 { return String(decoding: buf[..<Int(n)], as: UTF8.self) }
        guard let path = processArguments(pid)?.path, !path.isEmpty else { return nil }
        return path
    }

    /// The exec path and arguments `pid` was started with, as the kernel recorded them.
    public static func processArguments(_ pid: Int32) -> (path: String, arguments: [String])? {
        // KERN_PROCARGS2: argc (Int32), the exec path, NUL padding, then argc arguments and the environment, each NUL-terminated.
        var mib: [Int32] = [CTL_KERN, KERN_PROCARGS2, pid]
        let header = MemoryLayout<Int32>.size
        var size = 0
        guard sysctl(&mib, 3, nil, &size, nil, 0) == 0, size > header else { return nil }
        var bytes = [UInt8](repeating: 0, count: size)
        guard sysctl(&mib, 3, &bytes, &size, nil, 0) == 0, size > header else { return nil }
        let count = bytes.withUnsafeBytes { $0.loadUnaligned(as: Int32.self) }
        let body = bytes[header..<size]
        let path = body.prefix { $0 != 0 }
        let arguments = body.dropFirst(path.count).drop { $0 == 0 }.split(separator: 0, maxSplits: Int(max(count, 0)), omittingEmptySubsequences: false)
        return (String(decoding: path, as: UTF8.self), arguments.prefix(Int(max(count, 0))).map { String(decoding: $0, as: UTF8.self) })
    }

    /// Whether the running QEMU was started without the network cut that vm.json now asks for (`VMConfig.restrictsNetwork`):
    /// vm.json was edited, or the daemon died, between its start and now; or the install that needed the network failed. True too when that cannot be told.
    public var hasForbiddenNetwork: Bool {
        guard config.restrictsNetwork || (config.isolated && config.install?.failure != nil), let pid = processID ?? liveQEMUPid() else { return false }
        return Self.processArguments(pid)?.arguments.contains { $0.hasPrefix(VMConfig.restrictedNetdev) } != true
    }

    /// Reconnects to a qemu left running by a previous daemon. False if none is running.
    /// Throws if it runs but QMP does not answer within `timeout` (it hangs, or another client holds the socket).
    public func attach(timeout: Duration = .seconds(10)) async throws -> Bool {
        if isRunning { return qmp != nil }
        guard let pid = liveQEMUPid() else { return false }
        do { qmp = try await QMPClient.connect(socketPath: config.qmpSocketPath, timeout: timeout) } catch {
            throw GlovError.startFailed("qemu (pid \(pid)) is running but QMP is unreachable: \(error)")
        }
        attached = RunningProcess(pid: pid)
        return true
    }

    /// Lets go of a QEMU this attached to, which keeps running: it takes one QMP client at a time.
    public func detach() async {
        await qmp?.close()
        (qmp, attached) = (nil, nil)
    }

    /// A console bound to the live QMP connection.
    public func console(maxWidth: Int = 1280) throws -> Console {
        guard isRunning, let qmp else { throw GlovError.notRunning }
        return Console(qmp: qmp, scratchPath: URL(fileURLWithPath: config.directory).appendingPathComponent("screen.ppm").path, maxWidth: maxWidth,
            pointer: { [weak self] in await self?.pointer() })
    }

    /// The guest's pointer when it shows and its driver leaves it to the host (`VMConfig.hostPointer`); nil otherwise. The first
    /// call connects a listener to QEMU's display, which ends when no one has asked for a while.
    func pointer() async -> GuestPointer? {
        if let feed = await pointerFeed?.value, let state = feed.pointer() { return state.visible }
        guard isRunning, !displayRefused, ContinuousClock.now >= pointerRetry else { return nil }
        // Set before anything waits, so that two screenshots at once share one feed.
        pointerRetry = .now + .seconds(30)
        let opening = Task { () -> PointerFeed? in
            do {
                let feed = try await self.openPointerFeed()
                // QEMU answers before the listener's connection is up, which can still fail.
                if feed?.pointer()?.told == true { self.pointerRetry = .now }
                return feed
            } catch {
                DaemonLog.write("\(self.config.name): cannot follow the guest's pointer: \(error)")
                return nil
            }
        }
        pointerFeed = opening
        return await opening.value?.pointer()?.visible
    }

    private func openPointerFeed() async throws -> PointerFeed? {
        guard let peer = try await displayPeer() else { return nil }
        var pair: [Int32] = [-1, -1]
        guard socketpair(AF_UNIX, SOCK_STREAM, 0, &pair) == 0 else { throw GlovError.startFailed("socketpair: \(String(cString: strerror(errno)))") }
        let (mine, theirs) = (pair[0], pair[1])
        // It answers QEMU's side of the new connection, which QEMU may wait for before it answers the call.
        let feed = PointerFeed(fd: mine)
        do {
            defer { close(theirs) }
            try await Blocking.run {
                try peer.call(path: Self.displayConsole, interface: "org.qemu.Display1.Console", member: "RegisterListener", arguments: [.descriptor], passing: theirs)
            }
        } catch {
            feed.end()
            peer.close()
            if display === peer { display = nil }
            throw error
        }
        await feed.ready()
        return feed
    }

    private static let displayConsole = "/org/qemu/Display1/Console_0"

    /// The connection to QEMU's display, opened when there is none; nil when this QEMU has no D-Bus display.
    private func displayPeer() async throws -> DBusPeer? {
        if let display { return display }
        // A viewer that connects asks for a size and for the pointer at once: both wait for one connection.
        if let displayOpening { return try await displayOpening.value }
        guard !displayRefused else { return nil }
        let opening = Task { try await self.openDisplay() }
        displayOpening = opening
        defer { displayOpening = nil }
        return try await opening.value
    }

    /// Tells the guest's virtio-gpu display the size of the window showing it (QEMU's D-Bus display, `SetUIInfo`), which
    /// adds that size to the modes the guest's driver offers. False when this QEMU has no D-Bus display: one started
    /// before glovd asked for it, whose guest offers only its fixed modes.
    public func offerDisplaySize(width: Int, height: Int) async throws -> Bool {
        guard let peer = try await displayPeer() else { return false }
        do {
            try await Blocking.run {
                try peer.call(
                    path: Self.displayConsole, interface: "org.qemu.Display1.Console", member: "SetUIInfo",
                    arguments: [.uint16(0), .uint16(0), .int32(0), .int32(0), .uint32(UInt32(width)), .uint32(UInt32(height))])
            }
        } catch {
            // A broken connection is opened again next time.
            peer.close()
            if display === peer { display = nil }
            throw error
        }
        return true
    }

    /// Hands QEMU one end of a new socket pair as a D-Bus display client and authenticates on the other.
    private func openDisplay() async throws -> DBusPeer? {
        let qmp = try qmpClient()
        var pair: [Int32] = [-1, -1]
        guard socketpair(AF_UNIX, SOCK_STREAM, 0, &pair) == 0 else { throw GlovError.startFailed("socketpair: \(String(cString: strerror(errno)))") }
        let (mine, theirs) = (pair[0], pair[1])
        do {
            defer { close(theirs) }
            _ = try await qmp.execute("getfd", ["fdname": "glov-display"], passing: theirs)
            _ = try await qmp.execute("add_client", ["protocol": "@dbus-display", "fdname": "glov-display"])
        } catch QMPError.command {
            close(mine)
            _ = try? await qmp.execute("closefd", ["fdname": "glov-display"])
            displayRefused = true
            return nil
        } catch {
            close(mine)
            throw error
        }
        let peer = try await Blocking.run { try DBusPeer(fd: mine) }
        display = peer
        return peer
    }

    /// The QMP connection, for commands and events (for example SHUTDOWN).
    public func qmpClient() throws -> QMPClient {
        guard isRunning, let qmp else { throw GlovError.notRunning }
        return qmp
    }

    /// Unplugs `extraDrives[i]` for each index from the running guest and waits (up to `timeout`) until QEMU has dropped
    /// its block backend, which happens once the guest lets the device go. Throws if one is still there.
    public func detachDrives(_ indices: [Int], timeout: Duration = .seconds(10)) async throws {
        let qmp = try qmpClient()
        for i in indices { _ = try await qmp.execute("device_del", ["id": .string(VMConfig.driveDeviceID(i))]) }
        let ids = Set(indices.map { "extra\($0)" })
        let deadline = ContinuousClock.now + timeout
        while true {
            guard case .array(let block) = try await qmp.execute("query-block") else { return }
            let left = block.compactMap { b -> String? in if case .string(let d)? = b["device"], ids.contains(d) { d } else { nil } }
            if left.isEmpty { return }
            if ContinuousClock.now > deadline { throw GlovError.unsupported("drives \(left.sorted().joined(separator: ", ")) still attached after \(timeout)") }
            try await Task.sleep(for: .milliseconds(200))
        }
    }

    /// Starts swtpm (if configured) and qemu, and returns once QMP is connected.
    /// With `loadSnapshot`, qemu starts paused, loads that live snapshot and then resumes, so the guest continues from it.
    /// `displaySize` is virtio-gpu's preferred mode (`VMConfig.qemuArguments`).
    public func start(timeout: Duration = .seconds(30), loadSnapshot: String? = nil, displaySize: PixelSize? = nil) async throws {
        if let pid = processID ?? liveQEMUPid() { throw GlovError.alreadyRunning(pid: pid) }
        let (qemuPath, swtpmPath) = try tools.get()
        let balloon = await Blocking.run { Self.supportsBalloon(qemu: qemuPath) }
        var launch = config
        launch.firmwareCode = Self.firmwareCode(config.firmwareCode, qemu: qemuPath)
        let args = try launch.qemuArguments(paused: loadSnapshot != nil, balloonSupported: balloon, displaySize: displaySize)
        let fm = FileManager.default
        try fm.createDirectory(atPath: config.directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        try? fm.removeItem(atPath: config.qmpSocketPath)
        try? fm.removeItem(atPath: config.guestSocketPath)

        do {
            if let swtpmPath {
                try fm.createDirectory(atPath: config.tpmDirectory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
                try? fm.removeItem(atPath: config.tpmSocketPath)
                // Supervised child, not --daemon: we hold its Process to kill it, and --terminate ends it
                // when QEMU disconnects, so it cannot outlive the VM.
                swtpm = try spawn(swtpmPath, [
                    "socket", "--tpm2", "--terminate", "--tpmstate", "dir=\(config.tpmDirectory)",
                    "--ctrl", "type=unixio,path=\(config.tpmSocketPath)",
                    "--log", "file=\(config.tpmDirectory)/swtpm.log",
                ], log: nil)
                try await waitFor(timeout: .seconds(5), "swtpm socket") {
                    fm.fileExists(atPath: self.config.tpmSocketPath) || !(self.swtpm?.isRunning ?? false)
                }
                guard swtpm?.isRunning ?? false else { throw GlovError.startFailed("swtpm exited, see \(config.tpmDirectory)/swtpm.log") }
            }

            let q = try spawn(qemuPath, args, log: config.logPath)
            qemu = q
            let deadline = ContinuousClock.now + timeout
            while true {
                if !q.isRunning { throw GlovError.startFailed("qemu exited, see \(config.logPath)") }
                if let c = try? await QMPClient.connect(socketPath: config.qmpSocketPath) {
                    qmp = c
                    if let loadSnapshot {
                        try await runSnapshotJob("snapshot-load", name: loadSnapshot)
                        _ = try await c.execute("cont")
                    }
                    return
                }
                if ContinuousClock.now > deadline { throw GlovError.startFailed("QMP socket not ready after \(timeout)") }
                try await Task.sleep(for: .milliseconds(100))
            }
        } catch {
            await stop(timeout: .zero)
            throw error
        }
    }

    /// system_powerdown, then after `timeout` quit, then SIGKILL. Returns when qemu has exited.
    public func stop(timeout: Duration = .seconds(60)) async {
        if isRunning, let pid = processID {
            if let qmp {
                // Replies are not awaited: a vCPU stuck in Hypervisor.framework keeps QEMU from ever answering `quit`.
                Task { _ = try? await qmp.execute("system_powerdown") }
                if timeout > .zero { _ = await waitUntilExit(timeout: timeout) }
                if isRunning {
                    Task { _ = try? await qmp.execute("quit") }
                    _ = await waitUntilExit(timeout: .seconds(5))
                }
            }
            if isRunning {
                kill(pid, SIGKILL)
                _ = await waitUntilExit(timeout: .seconds(5))
            }
        }
        await qmp?.close()
        qmp = nil
        display?.close()
        display = nil
        displayRefused = false
        pointerFeed = nil  // its connection ended with qemu
        pointerRetry = .now
        if let t = swtpm, t.isRunning {
            t.terminate()
            let deadline = ContinuousClock.now + .seconds(5)
            while t.isRunning && ContinuousClock.now < deadline { try? await Task.sleep(for: .milliseconds(50)) }
        }
        qemu = nil
        swtpm = nil
        attached = nil
        // A QEMU that failed to start never wrote the file; one still named in it is another live VM process.
        if Self.liveQEMUPid(pidFile: config.pidFilePath) == nil { try? FileManager.default.removeItem(atPath: config.pidFilePath) }
    }

    /// True if qemu has exited (or was never started) within `timeout`.
    public func waitUntilExit(timeout: Duration) async -> Bool {
        let deadline = ContinuousClock.now + timeout
        while isRunning && ContinuousClock.now < deadline { try? await Task.sleep(for: .milliseconds(50)) }
        return !isRunning
    }

    private func waitFor(timeout: Duration, _ what: String, _ ready: () -> Bool) async throws {
        let deadline = ContinuousClock.now + timeout
        while !ready() {
            if ContinuousClock.now > deadline { throw GlovError.startFailed("\(what) not ready after \(timeout)") }
            try await Task.sleep(for: .milliseconds(50))
        }
    }

    private func spawn(_ exe: String, _ args: [String], log: String?) throws -> Process {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: exe)
        p.arguments = args
        p.standardInput = FileHandle.nullDevice
        if let log {
            FileManager.default.createFile(atPath: log, contents: nil, attributes: [.posixPermissions: 0o600])
            let h = try FileHandle(forWritingTo: URL(fileURLWithPath: log))
            p.standardOutput = h
            p.standardError = h
        } else {
            p.standardOutput = FileHandle.nullDevice
            p.standardError = FileHandle.nullDevice
        }
        try p.run()
        return p
    }
}

/// Remembers each QEMU binary's version line, so a VM start runs `--version` once per binary.
///
/// Keyed by `identity`, by default the real path and modification date: `findQEMU` returns a Homebrew symlink that
/// `brew upgrade` repoints, and a version kept for the old binary would be recorded with a snapshot of the new one.
final class QEMUVersionCache: @unchecked Sendable {
    private let lock = NSLock()
    private var known: [String: String?] = [:]
    private let identity: @Sendable (String) -> String

    init(identity: @escaping @Sendable (String) -> String = QEMUVersionCache.binaryIdentity) { self.identity = identity }

    static func binaryIdentity(_ path: String) -> String {
        let real = URL(fileURLWithPath: path).resolvingSymlinksInPath().path
        let modified = (try? FileManager.default.attributesOfItem(atPath: real)[.modificationDate] as? Date)?.timeIntervalSince1970
        return "\(real)@\(modified.map { "\($0)" } ?? "-")"
    }

    func value(for path: String, compute: (String) -> String?) -> String? {
        let key = identity(path)
        lock.lock()
        if let v = known[key] { lock.unlock(); return v }
        lock.unlock()
        let v = compute(path)
        lock.lock(); known[key] = v; lock.unlock()
        return v
    }
}

/// A process that is not our child, whose pid goes to another once it ended: known by when it started too.
struct RunningProcess {
    let pid: Int32
    let started: [UInt64]?

    init(pid: Int32, started: [UInt64]?) { (self.pid, self.started) = (pid, started) }
    init(pid: Int32) { self.init(pid: pid, started: Self.start(of: pid)) }

    var isRunning: Bool { kill(pid, 0) == 0 && Self.start(of: pid) == started }

    private static func start(of pid: Int32) -> [UInt64]? {
        var info = proc_bsdinfo()
        let size = Int32(MemoryLayout<proc_bsdinfo>.size)
        guard proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &info, size) == size else { return nil }
        return [info.pbi_start_tvsec, info.pbi_start_tvusec]
    }
}
