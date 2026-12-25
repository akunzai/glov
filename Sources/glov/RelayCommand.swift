import ArgumentParser
import Foundation
import GlovCore
import GlovDaemonAPI

/// What `glov --remote` of another computer runs on this one over SSH: it answers on stdin and stdout from the local glovd
/// (`Relay.serve`, docs/remote.md).
struct RelayCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "relay", abstract: "Pass requests on stdin to the local glovd, for glov --remote of another computer.",
        shouldDisplay: false)

    func run() async throws {
        try await report {
            try await Blocking.run {
                try Relay.serve(input: STDIN_FILENO, output: STDOUT_FILENO, version: GlovVersion.string, home: GlovHome.resolve())
            }
        }
    }
}
