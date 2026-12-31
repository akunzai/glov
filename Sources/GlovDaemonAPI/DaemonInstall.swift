import Foundation
import GlovCore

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
        /// Not installed, or declined: the glovd that ran before is still the installed one.
        case failed = 1
        /// glovd was replaced and runs, but a VM that was running is not back as it was.
        case vmsNotBack = 3

        /// The verdict of a `glov host install` into `home` that `run` starts and that returns its exit code. Releases before
        /// `vmsNotBack` exit 1 for it too; there a replaced glovd tells the two apart.
        public static func ofInstall(in home: GlovHome, _ run: () async throws -> Int32) async rethrows -> Verdict {
            func installed() -> [Int] {
                var st = stat()
                guard stat(LaunchAgent.installedExecutable(home: home), &st) == 0 else { return [] }
                return [Int(st.st_ino), st.st_mtimespec.tv_sec, st.st_mtimespec.tv_nsec]
            }
            let before = installed()
            let code = try await run()
            if code == failed.rawValue, installed() != before { return .vmsNotBack }
            return Verdict(rawValue: code) ?? .failed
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
    var answerTimeout: Duration = .seconds(30)
    var retryDelay: Duration = .milliseconds(250)

    public init(
        home: GlovHome, plistPath: String = LaunchAgent.plistPath, reload: DaemonReload, launchctl: @escaping Launchctl,
        copyFiles: @escaping @Sendable () throws -> Void
    ) {
        self.home = home; self.plistPath = plistPath; self.reload = reload; self.launchctl = launchctl; self.copyFiles = copyFiles
    }

    /// `ask` puts a question to the user; nil without a terminal, where an install that interrupts anything needs `yes`.
    public func run(_ options: Options = Options(), ask: ((String) -> String?)?) async -> Result {
        // No daemon answering (a first install): nothing to interrupt or restart.
        let impact = try? await reload.impact()
        switch DaemonReload.decide(impact, verb: "installing", yes: options.yes, isTerminal: ask != nil, ask: ask ?? { _ in nil }) {
        case .proceed: break
        case .declined: return .declined
        case .refused(let message): return .failed(message)
        }
        let previous: PreviousFiles
        do {
            previous = try await Blocking.run { [self] in try PreviousFiles(bin: home.path + "/bin", plistPath: plistPath) }
        } catch { return .failed("cannot keep the installed glovd to go back to: \(error)") }
        do {
            // While the running glovd, which keeps its open file, still runs its VMs: a failure here costs nothing.
            try await Blocking.run { [self] in
                try copyFiles()
                try writePlist()
            }
        } catch {
            return .failed("\(error)\n" + (await restoreFiles(previous) ?? "glovd was not replaced"))
        }
        var outcomes: [DaemonReload.Outcome] = []
        if let impact { outcomes += await reload.stop(impact.linuxVMs) }
        let vms: [Results.VMInfo]
        do {
            try await load()
            guard let answer = await vmsOnceItAnswers() else {
                throw ProvisionError("glovd did not answer within \(answerTimeout.components.seconds) s; its log is \(home.logPath)")
            }
            vms = answer
        } catch { return .failed("\(error)\n" + (await goBack(to: previous, impact, options))) }
        await Blocking.run { previous.discard() }
        guard let impact else { return .installed(nil) }
        outcomes += reload.missing(impact, in: vms)
        if !options.noRestart { outcomes += await reload.restart(impact) }
        if !options.noGuestUpdate { outcomes += await reload.updateGuestServices() }
        return .installed(outcomes)
    }

    /// Puts the previous glovd back and in charge of the VMs it ran, after the new one failed; returns what came of it.
    private func goBack(to previous: PreviousFiles, _ impact: DaemonReload.Impact?, _ options: Options) async -> String {
        _ = try? await launchctl(["bootout", "gui/\(getuid())/\(LaunchAgent.label)"])
        if let problem = await restoreFiles(previous) { return problem }
        // Another home's too: there is one LaunchAgent, whichever home its plist names.
        if previous.hadPlist { try? await load() }
        guard previous.hadGlovd else { return "glovd is not installed; once that is solved, run glov host install again" }
        guard let impact else { return "the previous glovd is back in place; run glov host install again" }
        guard let vms = await vmsOnceItAnswers() else {
            let stopped = impact.linuxVMs.isEmpty ? "" : " (stopped VMs: \(impact.linuxVMs.joined(separator: ", ")))"
            return "the previous glovd is back in place but does not answer either; run glov host install again" + stopped
        }
        var failures = reload.missing(impact, in: vms)
        if !options.noRestart { failures += await reload.restart(impact).filter { $0.failed } }
        return "the previous glovd is back and runs" + (failures.isEmpty ? "" : "; " + DaemonReload.summary(failures))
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
        ).write(to: URL(fileURLWithPath: plistPath))
    }

    private func load() async throws {
        _ = try await launchctl(["bootout", "gui/\(getuid())/\(LaunchAgent.label)"])  // reload cleanly if already loaded
        // bootout returns before launchd has let go of the service, and a bootstrap in that window fails with
        // "Bootstrap failed: 5: Input/output error"; retry for a few seconds.
        var result = try await launchctl(["bootstrap", "gui/\(getuid())", plistPath])
        for _ in 0..<20 where result.status != 0 {
            try await Task.sleep(for: retryDelay)
            result = try await launchctl(["bootstrap", "gui/\(getuid())", plistPath])
        }
        guard result.status == 0 else { throw LaunchctlError(output: result.output) }
    }

    /// The VMs the daemon lists as soon as it answers, so a command run right after the install finds it; nil when it
    /// does not in time, whether it is gone or accepts the connection and says nothing.
    private func vmsOnceItAnswers() async -> [Results.VMInfo]? {
        await withTaskGroup(of: [Results.VMInfo]?.self) { group in
            group.addTask {
                while !Task.isCancelled {
                    if let vms = try? await reload.vms() { return vms }
                    try? await Task.sleep(for: .milliseconds(100))
                }
                return nil
            }
            group.addTask {
                try? await Task.sleep(for: answerTimeout)
                return nil
            }
            defer { group.cancelAll() }
            return await group.next() ?? nil
        }
    }
}

/// What an install replaces, kept beside it until the new glovd answers.
private struct PreviousFiles: Sendable {
    private static let names = ["glovd", DiskImageTool.name, "guest-services"]
    private let bin: String, kept: String, plistPath: String
    private let plist: Data?
    let hadGlovd: Bool
    var hadPlist: Bool { plist != nil }

    init(bin: String, plistPath: String) throws {
        let fm = FileManager.default
        self.bin = bin; self.plistPath = plistPath
        kept = bin + "/.previous"
        plist = fm.contents(atPath: plistPath)
        hadGlovd = fm.fileExists(atPath: bin + "/glovd")
        try? fm.removeItem(atPath: kept)  // of an install that was killed
        for name in Self.names where fm.fileExists(atPath: bin + "/" + name) {
            try fm.createDirectory(atPath: kept, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            // Hard links: each file is replaced by a rename, never written to, and going back gives the same file, with the
            // modification time install.sh compares.
            try fm.linkItem(atPath: bin + "/" + name, toPath: kept + "/" + name)
        }
    }

    /// Puts everything back as it was, which removes what was not there.
    func restore() throws {
        let fm = FileManager.default
        for name in Self.names {
            let target = bin + "/" + name, previous = kept + "/" + name
            if fm.fileExists(atPath: target) { try fm.removeItem(atPath: target) }
            if fm.fileExists(atPath: previous) { try fm.moveItem(atPath: previous, toPath: target) }
        }
        if let plist {
            try plist.write(to: URL(fileURLWithPath: plistPath))
        } else if fm.fileExists(atPath: plistPath) {
            try fm.removeItem(atPath: plistPath)
        }
        discard()
    }

    func discard() { try? FileManager.default.removeItem(atPath: kept) }
}
