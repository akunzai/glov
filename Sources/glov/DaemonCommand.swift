import ArgumentParser
import Foundation
import GlovCore
import GlovDaemonAPI

struct DaemonCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "host", abstract: "Set up this Mac: install, upgrade or remove the glovd LaunchAgent, build Windows install media.",
        subcommands: [Install.self, Uninstall.self, UpgradeCommand.self, MediaCommand.self])

    struct Install: AsyncParsableCommand {
        static let configuration = CommandConfiguration(
            abstract: "Copy glovd into the glov home, sign it, and load the LaunchAgent that runs it.",
            discussion: """
                Run it again after rebuilding or upgrading glov: the LaunchAgent runs <home>/bin/glovd, not the build output.

                Replacing a running daemon powers off every Linux VM (they run inside it) and cuts off \
                running exec jobs and share syncs on every VM; Windows VMs keep running. When anything would be interrupted it asks \
                first, and without a terminal it refuses unless --yes is given. Linux VMs are shut down cleanly (as vm stop does) \
                before the reload, started again afterwards and waited for (up to 300 s each), and then every idle VM whose Guest \
                Service is older than the bundled one is updated; a busy one is skipped, never forced.

                A glovd that does not run within 30 s gives way to the previous one. One that runs but does not answer yet is \
                waited for, up to 10 minutes, and then left in place.

                Exits 0 when glovd runs and every VM is back, 3 when glovd was replaced and runs but a VM that was running \
                does not run again or its Guest Service update failed, and 1 when glovd was not installed or does not answer, or \
                you declined.
                """)
        @Flag(name: .shortAndLong, help: "Do not ask before interrupting running VMs and work.") var yes = false
        @Flag(help: "Leave the Linux VMs that were running stopped.") var noRestart = false
        @Flag(help: "Do not update outdated Guest Services after the reload.") var noGuestUpdate = false
        func run() async throws {
            try await report {
                let home = GlovHome.resolve()
                let install = DaemonInstall(home: home, reload: .cli(home), launchctl: launchctl) {
                    let source = try daemonExecutable()
                    let assets = (source as NSString).deletingLastPathComponent
                    try FileManager.default.createDirectory(atPath: home.path, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
                    try GuestServiceDistribution.install(from: assets, to: home.path + "/bin")
                    try DiskImageTool.install(from: assets, to: home.path + "/bin")
                    _ = try LaunchAgent.installExecutable(from: source, home: home)
                }
                let result = await install.run(.init(yes: yes, noRestart: noRestart, noGuestUpdate: noGuestUpdate), ask: terminalAsk())
                switch result {
                case .declined: standardError("nothing changed")
                case .failed(let message): throw ProvisionError(message)
                case .installed(let vms):
                    print("installed \(LaunchAgent.plistPath); glovd runs \(LaunchAgent.installedExecutable(home: home)) for \(home.path)")
                    if let vms { print(DaemonReload.summary(vms)) }
                    if let note = WindowsProvisioner.missingHostToolsNote(WindowsProvisioner.missingHostTools()) { standardError(note) }
                    if result.verdict == .vmsNotBack {
                        standardError("glov: glovd was replaced and runs, but not every VM is back: see glov vm list and the failures above")
                    }
                }
                try result.verdict.exit()
            }
        }
    }

    struct Uninstall: AsyncParsableCommand {
        static let configuration = CommandConfiguration(
            abstract: "Unload the LaunchAgent and delete its plist.",
            discussion: """
                Windows VMs keep running. Linux VMs run inside the daemon: they are shut down cleanly \
                first and stay stopped, and running exec jobs and share syncs on every VM are cut off. When anything would be \
                interrupted it asks first, and without a terminal it refuses unless --yes is given.
                """)
        @Flag(name: .shortAndLong, help: "Do not ask before interrupting running VMs and work.") var yes = false
        func run() async throws {
            try await report {
                let home = GlovHome.resolve()
                // Without a home there is no install to keep away from, and none is made for the lock.
                let lock = FileManager.default.fileExists(atPath: home.path) ? try InstallLock(home: home) : nil
                defer { lock?.release() }
                let reload = DaemonReload.cli(home)
                var outcomes: [DaemonReload.Outcome] = []
                switch await reload.running() {
                case .none: break
                case .answers(let impact):
                    try confirm(impact, verb: "uninstalling", yes: yes)
                    DaemonInstall.forgetPrevious(home: home)
                    outcomes = await reload.stop(impact.linuxVMs)
                case .silent:
                    try confirm(.init(work: ["whatever glovd does: it runs but does not answer"]), verb: "uninstalling", yes: yes)
                }
                _ = try await launchctl(["bootout", "gui/\(getuid())/\(LaunchAgent.label)"])
                try? FileManager.default.removeItem(atPath: LaunchAgent.plistPath)
                print("uninstalled \(LaunchAgent.label)")
                if outcomes.contains(where: \.failed) { throw ExitCode.failure }
            }
        }
    }
}

extension DaemonReload {
    static func cli(_ home: GlovHome) -> DaemonReload {
        let client = DaemonClient(socketPath: home.socketPath)
        return DaemonReload(rpc: { try await client.call($0, $1) }, log: { FileHandle.standardError.write(Data(($0 + "\n").utf8)) })
    }
}

extension DaemonInstall.Verdict {
    /// Ends the command with this verdict's exit code.
    func exit() throws { if self != .ready { throw ExitCode(rawValue) } }
}

func standardError(_ line: String) { FileHandle.standardError.write(Data((line + "\n").utf8)) }

/// Asks on the terminal; nil when there is none.
func terminalAsk() -> ((String) -> String?)? {
    guard isatty(STDIN_FILENO) == 1 else { return nil }
    return { question in
        FileHandle.standardError.write(Data(question.utf8))
        return readLine()
    }
}

/// Throws unless the reload may go ahead: declined at the prompt, or refused without a terminal.
func confirm(_ impact: DaemonReload.Impact, verb: String, yes: Bool, ask: ((String) -> String?)? = terminalAsk()) throws {
    let decision = DaemonReload.decide(impact, verb: verb, yes: yes, isTerminal: ask != nil, ask: ask ?? { _ in nil })
    switch decision {
    case .proceed: return
    case .declined:
        standardError("nothing changed")
        try DaemonInstall.Verdict.failed.exit()
    case .refused(let message): throw ProvisionError(message)
    }
}

/// `glovd` next to this binary.
private func daemonExecutable() throws -> String {
    let me = URL(fileURLWithPath: Bundle.main.executablePath ?? CommandLine.arguments[0]).resolvingSymlinksInPath()
    let path = me.deletingLastPathComponent().appendingPathComponent("glovd").path
    guard FileManager.default.isExecutableFile(atPath: path) else { throw LaunchctlError(output: "glovd not found next to \(me.path)") }
    return path
}

/// Off the cooperative pool, since it waits for launchctl to exit.
@Sendable private func launchctl(_ arguments: [String]) async throws -> (status: Int32, output: String) {
    try await Blocking.run {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/bin/launchctl")
        p.arguments = arguments
        let pipe = Pipe()
        p.standardOutput = pipe
        p.standardError = pipe
        try p.run()
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        return (p.terminationStatus, String(decoding: data, as: UTF8.self))
    }
}
