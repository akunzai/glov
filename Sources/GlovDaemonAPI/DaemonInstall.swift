import Foundation
import GlovCore
import Synchronization

/// Puts glovd into the glov home, reloads its LaunchAgent, waits for it to answer and brings back what the reload
/// interrupted. launchctl, the file copies and the daemon's RPC come from outside, so a test needs no LaunchAgent.
public struct DaemonInstall: Sendable {
    public struct Options: Sendable {
        /// Interrupt running VMs and work without asking.
        public var yes: Bool
        /// Leave the Linux VMs that were running stopped.
        public var noRestart: Bool
        /// Leave outdated Guest Services as they are.
        public var noGuestUpdate: Bool
        public init(yes: Bool = false, noRestart: Bool = false, noGuestUpdate: Bool = false) {
            self.yes = yes; self.noRestart = noRestart; self.noGuestUpdate = noGuestUpdate
        }
    }

    /// How an install ended, as the exit code of `glov host install` and `glov host upgrade`.
    public enum Verdict: Int32, Sendable {
        case ready = 0
        /// Not installed, declined, or installed but silent for so long that nobody can say whether it works.
        case failed = 1
        /// glovd was replaced and runs, but a VM that was running does not run again, or its Guest Service update failed.
        case vmsNotBack = 3

        /// The verdict of a `glov host install` into `home` that `run` starts and that returns its exit code. Releases before
        /// `vmsNotBack` exit 1 for it too; there a replaced glovd that answers tells the two apart.
        /// `replaced`: whether there is a new glovd, which after `failed` does not answer.
        public static func ofInstall(
            in home: GlovHome, answers: () async -> Bool, _ run: () async throws -> Int32
        ) async rethrows -> (verdict: Verdict, replaced: Bool) {
            func installed() -> [Int] {
                var st = stat()
                guard stat(LaunchAgent.installedExecutable(home: home), &st) == 0 else { return [] }
                return [Int(st.st_ino), st.st_mtimespec.tv_sec, st.st_mtimespec.tv_nsec]
            }
            let before = installed()
            let code = try await run()
            let replaced = installed() != before
            if code == failed.rawValue, replaced, await answers() { return (.vmsNotBack, replaced) }
            return (Verdict(rawValue: code) ?? .failed, replaced)
        }
    }

    public enum Result: Equatable, Sendable {
        /// The new glovd answers. What happened to each VM, nil when no glovd ran before.
        case installed([DaemonReload.Outcome]?)
        case declined
        case failed(String)

        public var verdict: Verdict {
            switch self {
            case .installed(let vms): vms?.contains { $0.failed } == true ? .vmsNotBack : .ready
            case .declined, .failed: .failed
            }
        }
    }

    public typealias Launchctl = @Sendable (_ arguments: [String]) async throws -> (status: Int32, output: String)

    let home: GlovHome
    let plistPath: String
    let reload: DaemonReload
    let launchctl: Launchctl
    /// Copies glovd and what it needs into the home's bin; runs off the cooperative pool.
    let copyFiles: @Sendable () throws -> Void
    /// How long glovd may take to listen. One that dies in a loop does not hold a connection open past it.
    var answerTimeout: Duration = .seconds(30)
    /// How long one that listens may take to answer: it first attaches to the running VMs, one after another.
    var patience: Duration = .seconds(600)
    /// For tests: called between steps, where a kill could end the install.
    var betweenSteps: @Sendable () -> Void = {}
    var retryDelay: Duration = .milliseconds(250)

    public init(
        home: GlovHome, plistPath: String = LaunchAgent.plistPath, reload: DaemonReload, launchctl: @escaping Launchctl,
        copyFiles: @escaping @Sendable () throws -> Void
    ) {
        self.home = home; self.plistPath = plistPath; self.reload = reload; self.launchctl = launchctl; self.copyFiles = copyFiles
    }

    /// `ask` puts a question to the user; nil without a terminal, where an install that interrupts anything needs `yes`.
    public func run(_ options: Options = Options(), ask: ((String) -> String?)?) async -> Result {
        let lock: InstallLock
        do { lock = try InstallLock(home: home) } catch { return .failed("\(error)") }
        defer { lock.release() }
        let impact: DaemonReload.Impact?
        switch await reload.running(within: answerTimeout) {
        case .none: impact = nil  // a first install: nothing to interrupt or restart
        case .answers(let running): impact = running
        case .silent: return .failed(DaemonReload.silentRefusal(log: home.logPath))
        }
        switch DaemonReload.decide(impact, verb: "installing", yes: options.yes, isTerminal: ask != nil, ask: ask ?? { _ in nil }) {
        case .proceed: break
        case .declined: return .declined
        case .refused(let message): return .failed(message)
        }
        let previous: PreviousFiles
        do {
            previous = try await Blocking.run { [self] in
                try PreviousFiles(home: home, plistPath: plistPath, answering: impact != nil, betweenSteps: betweenSteps)
            }
        } catch { return .failed("cannot keep the installed glovd to go back to: \(error)") }
        do {
            // While the running glovd, which keeps its open file, still runs its VMs: a failure here costs nothing.
            try await Blocking.run { [self] in
                try copyFiles()
                betweenSteps()
                try writePlist()
                betweenSteps()
            }
        } catch {
            return .failed("\(error)\n" + (await restoreFiles(previous) ?? "glovd was not replaced"))
        }
        var outcomes: [DaemonReload.Outcome] = []
        // A stop that failed is no failure of the install: the VM is off after the reload, and its start tells the rest.
        if let impact { outcomes += await reload.stop(impact.linuxVMs).map { .init(vm: $0.vm, step: $0.step, result: $0.result) } }
        let vms: [Results.VMInfo]
        do {
            try await load { try previous.markReplaced() }
            switch await waitForGlovd() {
            case .answers(let list): vms = list
            case .dead: throw ProvisionError("glovd does not run; its log is \(home.logPath)")
            case .silent:
                // It holds the socket and may be attaching to a VM that hangs, where the previous one would hang as well.
                return .failed(
                    "the new glovd is installed and runs, but did not answer within \(patience.components.seconds) s; its log is \(home.logPath)"
                        + startHint(options.noRestart ? [] : impact?.linuxVMs ?? [], when: "once glov vm list answers"))
            }
        } catch { return .failed("\(error)\n" + (await goBack(to: previous, impact, options))) }
        await Blocking.run { previous.discard() }
        guard let impact else { return .installed(nil) }
        outcomes += reload.missing(impact, in: vms)
        if !options.noRestart { outcomes += await reload.restart(impact) }
        if !options.noGuestUpdate { outcomes += await reload.updateGuestServices() }
        return .installed(outcomes)
    }

    /// Forgets the files a killed or silent install kept, once `host uninstall` had an answer from the glovd that replaced
    /// them: with it gone, the next install could not tell that it worked. Not covered: a glovd that worked but crashed
    /// or was ended by hand before any install or uninstall asked it; a failed install then still goes back to the older one.
    public static func forgetPrevious(home: GlovHome) {
        let kept = home.path + "/bin/.previous"
        if FileManager.default.fileExists(atPath: kept + "/replaced") { PreviousFiles.remove(kept) }
    }

    /// Puts the previous glovd back and in charge of the VMs it ran, after the new one failed; returns what came of it.
    private func goBack(to previous: PreviousFiles, _ impact: DaemonReload.Impact?, _ options: Options) async -> String {
        let stopped = options.noRestart ? [] : impact?.linuxVMs ?? []
        _ = try? await launchctl(["bootout", "gui/\(getuid())/\(LaunchAgent.label)"])
        if let problem = await restoreFiles(previous) { return problem + startHint(stopped, when: "once glovd runs") }
        var problem = ""
        // Another home's too: there is one LaunchAgent, whichever home its plist names.
        if previous.hadPlist {
            do { try await load() } catch { problem = ": \(error)" }
        }
        guard previous.hadGlovd else { return "glovd is not installed\(problem); once that is solved, run glov host install again" }
        guard let impact else { return "the previous glovd is back in place\(problem); run glov host install again" }
        switch problem.isEmpty ? await waitForGlovd() : .dead {
        case .answers(let vms):
            var failures = reload.missing(impact, in: vms)
            if !options.noRestart { failures += await reload.restart(impact).filter { $0.failed } }
            return "the previous glovd is back and runs"
                + (failures.isEmpty ? "" : "; \(DaemonReload.summary(failures))" + startHint(failures.map(\.vm), when: "once that is solved"))
        case .dead:
            return "the previous glovd is back in place but does not run\(problem); run glov host install again" + startHint(stopped, when: "once glovd runs")
        case .silent:
            return "the previous glovd is back and runs, but does not answer yet" + startHint(stopped, when: "once glov vm list answers")
        }
    }

    private func startHint(_ vms: [String], when: String) -> String {
        vms.isEmpty ? "" : "\nThese VMs are stopped; \(when), run: " + vms.map { "glov vm start \($0)" }.joined(separator: "; ")
    }

    /// Returns what went wrong, if anything did.
    private func restoreFiles(_ previous: PreviousFiles) async -> String? {
        do {
            try await Blocking.run { try previous.restore() }
            return nil
        } catch { return "the previous glovd could not be put back either: \(error)" }
    }

    private func writePlist() throws {
        let fm = FileManager.default
        try fm.createDirectory(atPath: (plistPath as NSString).deletingLastPathComponent, withIntermediateDirectories: true)
        try LaunchAgent.plist(
            executable: LaunchAgent.installedExecutable(home: home), home: home, installed: fm.contents(atPath: plistPath)
        ).write(to: URL(fileURLWithPath: plistPath), options: .atomic)
    }

    /// `beforeStart` runs once the glovd that was loaded no longer listens.
    private func load(beforeStart: @escaping @Sendable () throws -> Void = {}) async throws {
        _ = try await launchctl(["bootout", "gui/\(getuid())/\(LaunchAgent.label)"])  // reload cleanly if already loaded
        // bootout returns before launchd has let go of the service, and a bootstrap in that window fails with
        // "Bootstrap failed: 5: Input/output error". It lasts as long as glovd takes to end, which may be the 15 s it gives
        // a Linux VM that still runs; launchd kills it after 20 s.
        try await Blocking.run { try beforeStart() }
        betweenSteps()
        var result = try await launchctl(["bootstrap", "gui/\(getuid())", plistPath])
        for _ in 0..<100 where result.status != 0 {
            try await Task.sleep(for: retryDelay)
            result = try await launchctl(["bootstrap", "gui/\(getuid())", plistPath])
        }
        guard result.status == 0 else { throw LaunchctlError(output: result.output) }
    }

    private enum Answer { case answers([Results.VMInfo]), dead, silent }

    /// A class: not every Swift 6 compiler lets a task capture a local Mutex.
    private final class Probe: Sendable {
        struct State { var asking = false, vms: [Results.VMInfo]? }
        let state = Mutex(State())
    }

    /// Waits until glovd lists its VMs, so a command run right after the install finds it. Once `answerTimeout` is over, a
    /// connection that stays open is all that tells a slow glovd, which listens before it answers, from a dead one.
    private func waitForGlovd() async -> Answer {
        let probe = Probe()
        let start = ContinuousClock.now
        var toldToWait = false
        return await withTaskGroup(of: Void.self) { group in
            group.addTask {
                while !Task.isCancelled {
                    probe.state.withLock { $0.asking = true }
                    do {
                        let vms = try await reload.vms()
                        return probe.state.withLock { $0.vms = vms }
                    } catch is RPCError {} catch { probe.state.withLock { $0.asking = false } }
                    try? await Task.sleep(for: .milliseconds(100))
                }
            }
            defer { group.cancelAll() }
            reload.log("Waiting for glovd to answer...")
            while true {
                betweenSteps()
                try? await Task.sleep(for: .milliseconds(50))
                let now = probe.state.withLock { $0 }, waited = ContinuousClock.now - start
                if let vms = now.vms { return .answers(vms) }
                if waited < answerTimeout { continue }
                if !now.asking { return .dead }
                if waited > patience { return .silent }
                if !toldToWait {
                    toldToWait = true
                    reload.log("glovd runs but does not answer yet: it attaches to the running VMs first. Waiting up to \(patience.components.seconds) s...")
                }
            }
        }
    }
}

/// Held for the whole of an install or uninstall: two at once would each take the other's files for the previous ones.
public struct InstallLock: Sendable {
    private let fd: Int32

    public init(home: GlovHome) throws {
        try FileManager.default.createDirectory(atPath: home.path, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        // The file stays: removing it would let two processes lock two files. O_CLOEXEC, so no child keeps the lock.
        fd = open(home.path + "/install.lock", O_CREAT | O_RDWR | O_EXLOCK | O_NONBLOCK | O_CLOEXEC, 0o600)
        guard fd >= 0 else {
            throw ProvisionError(errno == EWOULDBLOCK
                ? "another glov host install or uninstall is running: nothing changed; try again when it is done"
                : "cannot lock \(home.path)/install.lock: \(String(cString: strerror(errno)))")
        }
    }

    /// Unlocks first: a process that is just starting holds a copy of the descriptor until its exec, which would keep the lock.
    public func release() {
        flock(fd, LOCK_UN)
        close(fd)
    }
}

/// What an install replaces, kept in `bin/.previous` until a new glovd answers. A directory of that name is complete: it is
/// filled, and removed, under another name. An install that finds one was killed before it knew whether its glovd works.
private struct PreviousFiles: Sendable {
    private static let names = ["glovd", DiskImageTool.name, "guest-services"]
    private let bin: String, kept: String, plistPath: String
    private let betweenSteps: @Sendable () -> Void
    private var keptPlist: String { kept + "/LaunchAgent.plist" }
    /// There once the glovd it holds was unloaded, so that a glovd which answers is the one that replaced it.
    private var replaced: String { kept + "/replaced" }
    let hadGlovd: Bool, hadPlist: Bool

    /// `answering`: whether a glovd answers now.
    init(home: GlovHome, plistPath: String, answering: Bool, betweenSteps: @escaping @Sendable () -> Void) throws {
        let fm = FileManager.default
        bin = home.path + "/bin"; kept = bin + "/.previous"
        self.plistPath = plistPath; self.betweenSteps = betweenSteps
        for dir in [home.path, bin] {
            try fm.createDirectory(atPath: dir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        }
        if !fm.fileExists(atPath: kept) || (answering && fm.fileExists(atPath: kept + "/replaced")) {
            Self.remove(kept)
            let partial = kept + ".partial"
            try fm.createDirectory(atPath: partial, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
            for name in Self.names where fm.fileExists(atPath: bin + "/" + name) {
                betweenSteps()
                // Hard links: each file is replaced by a rename, never written to, and going back gives the same file, with
                // the modification time install.sh compares.
                try fm.linkItem(atPath: bin + "/" + name, toPath: partial + "/" + name)
            }
            if let plist = fm.contents(atPath: plistPath) { try plist.write(to: URL(fileURLWithPath: partial + "/LaunchAgent.plist")) }
            betweenSteps()
            try Self.rename(partial, kept)
        }
        betweenSteps()
        hadGlovd = fm.fileExists(atPath: kept + "/glovd")
        hadPlist = fm.fileExists(atPath: kept + "/LaunchAgent.plist")
    }

    func markReplaced() throws { try Data().write(to: URL(fileURLWithPath: replaced)) }

    /// Puts everything back as it was, which removes what was not there. `kept` stays whole until all of it is done.
    func restore() throws {
        let fm = FileManager.default
        // Without it nothing tells what was not there before from what is lost.
        guard fm.fileExists(atPath: kept) else { throw ProvisionError("\(kept) is gone; the installed files stay as they are") }
        try? fm.removeItem(atPath: replaced)
        for name in Self.names {
            betweenSteps()
            let target = bin + "/" + name, previous = kept + "/" + name, staged = kept + ".partial"
            guard fm.fileExists(atPath: previous) else {
                if fm.fileExists(atPath: target) { try fm.removeItem(atPath: target) }
                continue
            }
            try? fm.removeItem(atPath: staged)
            try fm.linkItem(atPath: previous, toPath: staged)
            betweenSteps()
            // rename replaces a file but no directory with something in it.
            if name == "guest-services" { try? fm.removeItem(atPath: target) }
            betweenSteps()
            try Self.rename(staged, target)
        }
        betweenSteps()
        if let plist = fm.contents(atPath: keptPlist) {
            try plist.write(to: URL(fileURLWithPath: plistPath), options: .atomic)
        } else if fm.fileExists(atPath: plistPath) {
            try fm.removeItem(atPath: plistPath)
        }
        betweenSteps()
        discard()
        betweenSteps()
    }

    func discard() { Self.remove(kept) }

    static func remove(_ kept: String) {
        let partial = kept + ".partial"
        try? FileManager.default.removeItem(atPath: partial)
        try? rename(kept, partial)
        try? FileManager.default.removeItem(atPath: partial)
    }

    private static func rename(_ from: String, _ to: String) throws {
        guard Foundation.rename(from, to) == 0 else {
            throw ProvisionError("cannot move \(from) to \(to): \(String(cString: strerror(errno)))")
        }
    }
}
