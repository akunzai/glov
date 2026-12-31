import Foundation
import GlovCore

/// Puts glovd into the glov home, reloads its LaunchAgent, waits for it to answer and brings back what the reload
/// interrupted. launchctl, the file copies and the daemon's RPC come from outside, so a test needs no LaunchAgent.
public struct DaemonInstall: Sendable {
    public struct Options: Sendable {
        /// Leave the Linux VMs that were running stopped.
        public var noRestart: Bool
        /// Leave outdated Guest Services as they are.
        public var noGuestUpdate: Bool
        public init(noRestart: Bool = false, noGuestUpdate: Bool = false) {
            self.noRestart = noRestart; self.noGuestUpdate = noGuestUpdate
        }
    }

    public typealias Launchctl = @Sendable (_ arguments: [String]) async throws -> (status: Int32, output: String)

    let home: GlovHome
    let plistPath: String
    let reload: DaemonReload
    let launchctl: Launchctl
    /// Copies glovd and what it needs into the home's bin; runs off the cooperative pool.
    let copyFiles: @Sendable () throws -> Void

    public init(
        home: GlovHome, plistPath: String = LaunchAgent.plistPath, reload: DaemonReload, launchctl: @escaping Launchctl,
        copyFiles: @escaping @Sendable () throws -> Void
    ) {
        self.home = home; self.plistPath = plistPath; self.reload = reload; self.launchctl = launchctl; self.copyFiles = copyFiles
    }

    /// Returns what happened to each VM, nil when no glovd answered before (a first install). `confirm` throws to stop
    /// before anything changes.
    public func run(_ options: Options = Options(), confirm: (DaemonReload.Impact) throws -> Void) async throws -> [DaemonReload.Outcome]? {
        // No daemon answering (a first install): nothing to interrupt or restart.
        let impact = try? await reload.impact()
        var outcomes: [DaemonReload.Outcome] = []
        if let impact {
            try confirm(impact)
            outcomes += await reload.stop(impact.linuxVMs)
        }
        try await Blocking.run { [self] in
            try copyFiles()
            try writePlist()
        }
        try await load()
        await waitUntilItAnswers()
        guard let impact else { return nil }
        if !options.noRestart { outcomes += await reload.restart(impact) }
        if !options.noGuestUpdate { outcomes += await reload.updateGuestServices() }
        return outcomes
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
            try await Task.sleep(for: .milliseconds(250))
            result = try await launchctl(["bootstrap", "gui/\(getuid())", plistPath])
        }
        guard result.status == 0 else { throw LaunchctlError(output: result.output) }
    }

    /// Returns once the daemon answers, so a command run right after the install finds it.
    private func waitUntilItAnswers() async {
        for _ in 0..<50 where (try? await reload.rpc(Method.vmList, .null)) == nil { try? await Task.sleep(for: .milliseconds(100)) }
    }
}
