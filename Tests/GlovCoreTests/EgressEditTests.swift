import Foundation
import Testing

@testable import GlovCore

/// The shared egress edit cases (`testdata/egress/edits.json`), which the Windows edition's tests read too.
@Suite struct EgressEditTests {
    let fixture: [String: Any] = {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try! Data(contentsOf: root.appendingPathComponent("testdata/egress/edits.json"))
        return try! JSONSerialization.jsonObject(with: data) as! [String: Any]
    }()

    func egress(_ json: Any?) throws -> VMConfig.Egress {
        try JSONDecoder().decode(VMConfig.Egress.self, from: JSONSerialization.data(withJSONObject: json!))
    }

    func edit(_ c: [String: Any]) -> VMConfig.Egress.Edit {
        let allowPlain = c["allowPlainSecrets"] as? Bool ?? false
        switch c["kind"] as! String {
        case "allowlist": return .allowlist([], allow: c["allow"] as! Bool, mcp: c["mcp"] as! Bool, private: c["private"] as! Bool)
        case "mode": return .mode(open: c["open"] as! Bool, allowPlainSecrets: allowPlain)
        case "grant": return .grant(names: c["names"] as! [String], allowPlainSecrets: allowPlain)
        default: return .revoke(names: c["names"] as! [String])
        }
    }

    @Test func editsAreAcceptedOrRefusedAsTheFixtureSays() throws {
        let cases = fixture["edits"] as! [[String: Any]]
        #expect(!cases.isEmpty)
        for c in cases {
            let before = try egress(c["before"])
            let tmpfs = Set(c["tmpfs"] as! [String])
            let run = { try before.applying(edit(c["edit"] as! [String: Any]), vm: c["vm"] as! String, tmpfs: tmpfs) }
            if let refusal = c["refusal"] as? [String: Any] {
                do {
                    _ = try run()
                    Issue.record("\(c["name"]!): accepted")
                } catch let r as VMConfig.Egress.Refusal {
                    #expect(r.code.rawValue == refusal["code"] as! String, "\(c["name"]!)")
                    #expect(r.retry == refusal["retry"] as? String, "\(c["name"]!)")
                    #expect(!r.message.isEmpty, "\(c["name"]!)")
                }
            } else {
                #expect(try run() == egress(c["after"]), "\(c["name"]!)")
            }
        }
    }

    /// The edits the Windows edition does not take through `Settings.Applying`.
    @Test func anEditChangesItsOwnListAndLeavesNoEmptyOne() throws {
        typealias Egress = VMConfig.Egress
        func ca(_ name: String, _ pem: String = "PEM") -> Egress.Trust { .init(name: name, certificate: pem) }
        let signedIn = Egress(allow: ["a.example", "api.example"], secrets: ["gh", "box.h.token"], subscriptions: ["h"])
        let cases: [(before: Egress, edit: Egress.Edit, after: Egress?)] = [
            (.init(), .allowlist(["A.example."], allow: true, mcp: false, private: false), .init(allow: ["a.example"])),
            (.init(allow: ["a.example"], privateAllow: ["a.example"]), .allowlist(["a.example"], allow: false, mcp: false, private: false), .init()),
            (.init(), .mcpEdits(true), .init(mcpEdits: true)),
            (.init(mcpEdits: true), .mcpEdits(false), .init()),
            (.init(secrets: ["a", "b"]), .forget(name: "a"), .init(secrets: ["b"])),
            (.init(secrets: ["a"]), .forget(name: "a"), .init()),
            (.init(secrets: ["a"]), .forget(name: "other"), .init(secrets: ["a"])),
            (.init(), .trust(ca("x")), .init(trust: [ca("x")])),
            (.init(trust: [ca("x"), ca("y")]), .trust(ca("x", "NEW")), .init(trust: [ca("x", "NEW"), ca("y")])),
            (.init(trust: [ca("x")]), .untrust(name: "x"), .init()),
            (.init(trust: [ca("x")]), .untrust(name: "y"), nil),
            (.init(repos: ["h/o/a"]), .repos(add: ["h/o/b", "h/o/b"], remove: ["h/o/a"]), .init(repos: ["h/o/b"])),
            (.init(repos: ["h/o/a"]), .repos(add: [], remove: ["h/o/a"]), .init()),
            (.init(repos: ["h/o/a"]), .repos(add: ["h/o/b"], remove: ["h/o/c"]), nil),
            (.init(allow: ["a.example"], secrets: ["gh"]), .signIn(harness: "h", hosts: ["api.example"], secrets: ["box.h.token"]), signedIn),
            (signedIn, .signIn(harness: "h", hosts: ["api.example"], secrets: ["box.h.token"]), signedIn),
            (signedIn, .signOut(harness: "h", hosts: ["api.example"], secrets: ["box.h.token"]), .init(allow: ["a.example"], secrets: ["gh"])),
        ]
        for c in cases {
            if let after = c.after {
                #expect(try c.before.applying(c.edit, vm: "box", tmpfs: []) == after, "\(c.edit)")
            } else {
                #expect(throws: Egress.Refusal.self, "\(c.edit)") { try c.before.applying(c.edit, vm: "box", tmpfs: []) }
            }
        }
    }

    @Test func aRefusedPlainSecretsEditNamesItsRetryCommandInItsMessage() throws {
        let before = VMConfig.Egress(secrets: ["anthropic"])
        #expect(throws: VMConfig.Egress.Refusal.self) { try before.applying(.mode(open: true, allowPlainSecrets: false), vm: "box", tmpfs: ["anthropic"]) }
        do { _ = try before.applying(.mode(open: true, allowPlainSecrets: false), vm: "box", tmpfs: ["anthropic"]) } catch let r as VMConfig.Egress.Refusal {
            #expect(r.message.hasSuffix("run \(r.retry!)"))
        }
    }

    @Test func onlyTheTmpfsSecretsAnOpenVMMayHoldReachTheGuest() throws {
        let cases = fixture["withholding"] as! [[String: Any]]
        #expect(!cases.isEmpty)
        for c in cases {
            let result = try egress(c["egress"]).tmpfsSecrets(Set(c["tmpfs"] as! [String]))
            #expect(result.deliver == c["deliver"] as! [String], "\(c["name"]!)")
            #expect(result.withheld == c["withheld"] as! [String], "\(c["name"]!)")
        }
    }
}
