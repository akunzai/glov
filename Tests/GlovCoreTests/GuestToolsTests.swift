import Foundation
import Testing

@testable import GlovCore

@Suite struct GuestToolsTests {
    @Test func everySetSaysItsTitleAndHosts() {
        for t in [GuestTools.base] + GuestTools.optional {
            #expect(!t.title.isEmpty && !t.hosts.isEmpty, "\(t.name)")
            for h in t.hosts { #expect(EgressPolicy.canonical(h) == h, "\(t.name): \(h)") }
            #expect(t.script.contains("\nset -eu\n"), "\(t.name)")
            // In `curl ... | sh` a failed download feeds the shell nothing and the script still exits 0.
            #expect(t.script.firstMatch(of: /\|\s*(sudo\s+)?(ba|z)?sh\b/) == nil, "\(t.name): download the installer to a file first")
        }
    }

    @Test func dockerIsInstalledOnlyWhenAskedFor() throws {
        #expect(try GuestTools.selection(with: []).map(\.name) == ["base"])
        #expect(try GuestTools.selection(with: ["docker", "docker"]).map(\.name) == ["base", "docker"])
        #expect(throws: GuestTools.Unknown(name: "podman")) { try GuestTools.selection(with: ["podman"]) }
    }

    /// The scripts name the proxy themselves; they must follow the address the guest's proxy listens on.
    @Test func dockerUsesTheGuestsProxy() throws {
        let docker = try #require(GuestTools.optional.first { $0.name == "docker" }).script
        #expect(docker.contains("HTTPS_PROXY=\(CloudInitSeed.proxyURL)\""))
        #expect(docker.contains(" TCP:\(CloudInitSeed.proxyURL.dropFirst("http://".count))\n"))
    }
}
