import ArgumentParser
import Foundation
import GlovCore
import GlovDaemonAPI

struct PeerCommand: AsyncParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "peer", abstract: "Let an isolated VM use a Windows VM: sync its project there, run commands and copy files back.",
        discussion: """
            In the isolated VM, glov-peer sync <vm>, glov-peer exec <vm> -- <command> and glov-peer cp <vm>:<path> <destination> \
            then work on C:\\glov-peer\\<isolated vm>\\<project>. Commands run as the user signed in to the Windows VM. \
            Starting and stopping VMs, snapshots, screenshots and input stay with you. glov mcp has no tool for this command.
            """,
        subcommands: [List.self, Allow.self, Remove.self, Log.self])

    /// What a grant opens, said before it is given.
    /// `egress` is the Windows VM's, when it is isolated.
    static func warning(_ vm: String, _ peer: String, egress: Results.Egress?) -> String {
        let network = switch egress {
        case nil: "the network \(peer) has: the internet, and services on this Mac (at 10.0.2.2), those on 127.0.0.1 included"
        case let e? where e.open == true: "any public host: \(peer) is isolated, with its egress open" + ((e.private ?? []).isEmpty ? "" : ", and private hosts: \(e.private!.joined(separator: ", "))")
        case let e?: "the hosts \(peer) may reach: \(e.allow.isEmpty ? "none yet" : e.allow.joined(separator: ", ")) (glov egress list \(peer))"
        }
        return """
        This lets every program in \(vm) run any command on \(peer) as its signed-in user, and so reach, whatever \(vm)'s egress allowlist says:
          - \(network)
          - everything stored or signed in on \(peer)
        Running as the user is no security boundary: glov's own user on a Windows VM is an administrator. Use a VM you keep for tests.

        """
    }

    struct List: AsyncParsableCommand {
        static let configuration = CommandConfiguration(abstract: "Print which isolated VM may use which Windows VM.", aliases: ["ls"])
        @Argument(help: "Only this isolated VM's (name or unique prefix).") var vm: String?
        func run() async throws {
            try await report { printPeers(try await daemonClient().call(Method.peerList, Params.Peer(vm: vm), as: Results.Peers.self)) }
        }
    }

    struct Allow: AsyncParsableCommand {
        static let configuration = CommandConfiguration(
            abstract: "Let one isolated VM use one Windows VM, until you remove it or delete either VM.",
            discussion: "Prints what it opens and asks first; without a terminal it needs --yes.", aliases: ["add"])
        @Argument(help: "The isolated Linux VM (name or unique prefix).") var vm: String
        @Argument(help: "The Windows VM it may use (name or unique prefix).") var peer: String
        @Flag(name: .shortAndLong, help: "Do not ask for confirmation.") var yes = false
        func run() async throws {
            try await report {
                let client = daemonClient()
                // Full names in the question, whatever prefix was typed.
                let name = try await client.call(Method.vmStatus, Params.VM(vm: vm), as: Results.VMInfo.self).name
                let target = try await client.call(Method.vmStatus, Params.VM(vm: peer), as: Results.VMInfo.self)
                let other = target.name
                let egress = target.egress == nil ? nil : try await client.call(Method.egressList, Params.Egress(vm: other), as: Results.Egress.self)
                FileHandle.standardError.write(Data(PeerCommand.warning(name, other, egress: egress).utf8))
                if !yes {
                    guard isatty(STDIN_FILENO) == 1 else { throw ValidationError("not allowed: confirm with --yes") }
                    FileHandle.standardError.write(Data("Allow \(name) to use \(other)? [y/N] ".utf8))
                    guard VMDeletion.isYes(readLine()) else { throw ValidationError("not allowed") }
                }
                printPeers(try await client.call(Method.peerAllow, Params.Peer(vm: name, peer: other), as: Results.Peers.self))
            }
        }
    }

    struct Remove: AsyncParsableCommand {
        static let configuration = CommandConfiguration(
            abstract: "Take the permission back at once, stopping the commands that run through it.",
            discussion: "What was synced stays in C:\\glov-peer on the Windows VM.", aliases: ["rm"])
        @Argument(help: "The isolated Linux VM (name or unique prefix).") var vm: String
        @Argument(help: "The Windows VM (name or unique prefix).") var peer: String
        func run() async throws {
            try await report { printPeers(try await daemonClient().call(Method.peerRemove, Params.Peer(vm: vm, peer: peer), as: Results.Peers.self)) }
        }
    }

    struct Log: AsyncParsableCommand {
        static let configuration = CommandConfiguration(
            abstract: "Print what an isolated VM did on other VMs: time (UTC), VMs, action, project, exit code, bytes, duration, command.",
            discussion: "Written when an action ends, refused ones included; never a command's output. Kept in <vm>/peer.log and peer.log.1 (8 MiB each), which no guest can read. A command line may hold a secret.")
        @Argument(help: "The isolated Linux VM (name or unique prefix).") var vm: String
        @Flag(name: .shortAndLong, help: "Keep printing new actions until interrupted.") var follow = false
        @Option(name: [.customShort("n"), .long], help: "How many of the latest actions to print first.") var lines = Params.EgressLogRead.defaultLimit
        func run() async throws {
            try await report {
                let client = daemonClient()
                var page = try await client.call(Method.peerLog, Params.PeerLogRead(vm: vm, limit: lines), as: Results.PeerLogPage.self)
                while true {
                    for record in page.records { print(record.summary) }
                    guard follow else { return }
                    fflush(stdout)
                    try await Task.sleep(for: .seconds(1))
                    page = try await client.call(Method.peerLog, Params.PeerLogRead(vm: vm, cursor: page.cursor), as: Results.PeerLogPage.self)
                }
            }
        }
    }
}

private func printPeers(_ r: Results.Peers) {
    if r.grants.isEmpty { return print("no VM may use another") }
    for g in r.grants { print("\(g.vm) -> \(g.peer)  (\(g.state == "gone" ? "deleted; the grant allows nothing" : g.state))") }
}
