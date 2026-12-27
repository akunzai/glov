import Foundation
import GlovCore
import GlovDaemonAPI

/// After `granted` were granted to `vm`: offers to allow the hosts of the git sign-ins among them that its allowlist
/// lacks, since a sign-in for a host the VM cannot reach does nothing. Every allowed host is a way out of the VM, so the
/// answer defaults to no, and without a terminal it only says how. Returns the hosts to allow.
func gitHostsToAllow(
    vm: String, granted: [Results.Secret], egress: Results.Egress, isTerminal: Bool, ask: (_ question: String) -> String?, say: (_ line: String) -> Void
) -> [String] {
    guard egress.open != true else { return [] }
    let git = granted.filter { $0.forge != nil }
    let hosts = EgressPolicy(allow: egress.allow).lacking(git.flatMap(\.hosts))
    guard !hosts.isEmpty else { return [] }
    let list = hosts.joined(separator: ", ")
    if isTerminal {
        let answer = ask("\(vm) does not allow \(list), which \(git.map(\.name).joined(separator: ", ")) signs in to; allow? [y/N] ")
        if ["y", "yes"].contains((answer ?? "").trimmingCharacters(in: .whitespaces).lowercased()) { return hosts }
    }
    say("\(vm) does not allow \(list); to reach it: glov egress allow \(vm) \(hosts.joined(separator: " "))")
    return []
}
