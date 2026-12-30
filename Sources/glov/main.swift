import Dispatch
import Foundation
import GlovCore
import GlovDaemonAPI

let invocation: ClientInvocation
do { invocation = try ClientInvocation(Array(CommandLine.arguments.dropFirst())) }
catch { Glov.exit(withError: error) }
#if DEBUG
// For tests of glov itself, which cannot give /usr/bin/ssh another configuration. A release has no such setting.
let sshExecutable = ProcessInfo.processInfo.environment["GLOV_TEST_SSH"] ?? "/usr/bin/ssh"
#else
let sshExecutable = "/usr/bin/ssh"
#endif
let remoteDaemon = invocation.options.remote.map {
    // An MCP server has far more tools than a relay passes on.
    RemoteDaemon(host: $0, home: invocation.options.remoteHome, sshExecutable: sshExecutable, relays: invocation.arguments.first != "mcp")
}

// `glov view` is a plain synchronous command so AppKit gets the main thread; everything else is async.
// `glov claude ...` is `glov agent claude ...`, for every harness profile's command or name.
var arguments = invocation.arguments
if let word = arguments.first, ProjectAgent.harness(for: word) != nil,
    !Glov.configuration.subcommands.contains(where: { $0.configuration.commandName == word }) {
    arguments.insert("agent", at: 0)
}
if arguments.first == "view" {
    View.main(Array(arguments.dropFirst()))
} else {
    let notice: Task<String?, Never>? = {
        guard remoteDaemon == nil, arguments.first != RelayCommand.configuration.commandName else { return nil }
        let version = GlovVersion.string
        let exePath = UpgradeCommand.resolvedExecutablePath()
        let env = ProcessInfo.processInfo.environment
        guard UpdateCheck.shouldRunNotice(
            arguments: arguments, environment: env, isStderrTTY: isatty(STDERR_FILENO) == 1, version: version, executablePath: exePath)
        else { return nil }
        let layout = SelfUpgrade.classifyInstall(executablePath: exePath, version: version)
        let statePath = UpdateCheck.statePath(environment: env)
        let fetcher = SelfUpgrade.GitHubReleaseFetcher(userAgent: "glov/\(version)", environment: env)
        // An agent's session takes the terminal over for hours: tell the user before it, from the last check, and leave
        // this one to the next run.
        let isAgent = arguments.first == AgentCommand.configuration.commandName
        if isAgent, let line = UpdateCheck.cachedNotice(currentVersion: version, layout: layout, statePath: statePath) {
            FileHandle.standardError.write(Data((line + "\n").utf8))
        }
        let check = Task {
            await UpdateCheck.checkNotice(currentVersion: version, layout: layout, statePath: statePath, fetcher: fetcher)
        }
        if isAgent { AgentCommand.updateCheck = check }
        return isAgent ? nil : check
    }()
    Task {
        await Glov.main(arguments)  // exits the process itself on failure or --help
        if let line = await notice?.value {
            FileHandle.standardError.write(Data((line + "\n").utf8))
        }
        exit(0)
    }
    dispatchMain()
}
