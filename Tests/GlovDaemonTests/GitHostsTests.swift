import Foundation
import GlovDaemonAPI
import Testing

@testable import glov

@Suite struct GitHostsTests {
    let gh = Results.Secret(name: "gh", source: "stored", hosts: ["github.com", "api.github.com"], forge: "github")
    let npm = Results.Secret(name: "npm", source: "stored", hosts: ["registry.npmjs.org"])

    func offer(_ granted: [Results.Secret], allow: [String] = [], open: Bool? = nil, terminal: Bool = true, answer: String? = "y") -> (allow: [String], asked: [String], said: [String]) {
        var asked: [String] = [], said: [String] = []
        let hosts = gitHostsToAllow(
            vm: "box", granted: granted, egress: .init(vm: "box", allow: allow, open: open), isTerminal: terminal,
            ask: { asked.append($0); return answer }, say: { said.append($0) })
        return (hosts, asked, said)
    }

    @Test func aYesAllowsWhatTheSignInLacks() {
        let all = offer([gh, npm], answer: " Y ")
        #expect(all.allow == gh.hosts && all.asked.count == 1 && all.said.isEmpty)
        #expect(offer([gh], allow: ["github.com"]).allow == ["api.github.com"])
    }

    @Test(arguments: ["", "n", nil]) func anythingElseOnlySaysHow(answer: String?) {
        let r = offer([gh], answer: answer)
        #expect(r.allow.isEmpty && r.asked.count == 1 && r.said.first?.contains("glov egress allow box github.com api.github.com") == true)
    }

    @Test func withoutATerminalNothingIsAskedOrAllowed() {
        let r = offer([gh], terminal: false)
        #expect(r.allow.isEmpty && r.asked.isEmpty && r.said.count == 1)
    }

    @Test func nothingIsSaidWhenThereIsNothingToAllow() {
        for r in [offer([gh], allow: ["github.com", "*.github.com"]), offer([gh], open: true), offer([npm])] {
            #expect(r.allow.isEmpty && r.asked.isEmpty && r.said.isEmpty)
        }
    }
}
