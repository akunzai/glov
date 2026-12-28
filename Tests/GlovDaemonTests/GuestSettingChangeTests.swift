import Foundation
import GlovCore
import Testing

@testable import GlovDaemon

@Suite struct GuestSettingChangeTests {
    static let base = VMConfig(name: "v", directory: "/vm/v", firmwareCode: "/fw", tpm: false)
    static var isolated: VMConfig {
        var c = base
        c.egress = .init(allow: ["example.com"])
        return c
    }

    struct Case: CustomTestStringConvertible, Sendable {
        let name: String
        let old: VMConfig
        let new: VMConfig
        var requests: Set<GuestSettingChange.Request> = []
        let expected: GuestSettingChange
        var testDescription: String { name }
    }

    static func edit(_ config: VMConfig, _ change: (inout VMConfig) -> Void) -> VMConfig {
        var c = config
        change(&c)
        return c
    }

    static let cases: [Case] = [
        Case(name: "nothing changed", old: isolated, new: isolated, expected: .init()),
        Case(name: "only the allowlist changed", old: isolated, new: edit(isolated) { $0.egress?.allow.append("b.example") }, expected: .init()),
        Case(
            name: "trust added", old: isolated, new: edit(isolated) { $0.egress?.trust = [.init(name: "ca", certificate: "PEM")] },
            expected: .init(settings: [.trust])),
        Case(
            name: "a secret granted", old: isolated, new: edit(isolated) { $0.egress?.secrets = ["s"] },
            expected: .init(settings: [.tmpfsSecrets, .gitSignIns])),
        Case(
            name: "opened", old: isolated, new: edit(isolated) { $0.egress?.open = true },
            expected: .init(settings: [.tmpfsSecrets, .gitSignIns])),
        Case(
            name: "plain secrets allowed", old: isolated, new: edit(isolated) { $0.egress?.plainSecrets = ["s"] },
            expected: .init(settings: [.tmpfsSecrets, .gitSignIns])),
        Case(
            name: "signed in again with a new token", old: edit(isolated) { $0.egress?.subscriptions = ["claude"] },
            new: edit(isolated) { $0.egress?.subscriptions = ["claude"] }, requests: [.harnessSignIn, .secretValues],
            expected: .init(settings: [.tmpfsSecrets, .harnessMode, .gitSignIns])),
        Case(
            name: "a secret's value changed", old: isolated, new: isolated, requests: [.secretValues],
            expected: .init(settings: [.tmpfsSecrets, .gitSignIns])),
        Case(
            name: "signed in to a subscription",
            old: isolated,
            new: edit(isolated) { $0.egress?.subscriptions = ["claude"]; $0.egress?.secrets = ["v.claude.token"] },
            requests: [.harnessSignIn, .secretValues],
            expected: .init(settings: [.tmpfsSecrets, .harnessMode, .gitSignIns])),
        Case(name: "host pointer on", old: base, new: edit(base) { $0.hostPointer = true }, expected: .init(settings: [.hostPointer])),
        Case(name: "host pointer again", old: base, new: base, requests: [.hostPointerAgain], expected: .init(settings: [.hostPointer])),
        Case(
            name: "DNS servers set", old: base, new: edit(base) { $0.dns = ["1.1.1.1"] }, requests: [.dnsAgain],
            expected: .init(settings: [.dns], clear: [.dnsReset])),
        Case(
            name: "DNS back to DHCP", old: edit(base) { $0.dns = ["1.1.1.1"] }, new: base, requests: [.dnsAgain],
            expected: .init(settings: [.dns], mark: [.dnsReset])),
        Case(
            name: "DHCP asked for again", old: base, new: base, requests: [.dnsAgain],
            expected: .init(settings: [.dns], mark: [.dnsReset])),
        Case(
            name: "an SSH port set", old: base, new: edit(base) { $0.sshPort = 2222 }, requests: [.sshAgain],
            expected: .init(settings: [.ssh], mark: [.sshSetup])),
        Case(
            name: "SSH set up again on the same port", old: edit(base) { $0.sshPort = 2222 }, new: edit(base) { $0.sshPort = 2222 },
            requests: [.sshAgain], expected: .init(settings: [.ssh], mark: [.sshSetup])),
        Case(
            name: "the disk grew", old: base, new: base, requests: [.diskGrew],
            expected: .init(settings: [.partitionResize], mark: [.partitionResize])),
        Case(
            name: "isolated, with DNS servers", old: base, new: edit(base) { $0.isolated = true; $0.dns = ["1.1.1.1"] },
            expected: .init(settings: [.egressProxy, .dns], clear: [.proxyReset, .dnsReset])),
        Case(
            name: "the install finished", old: edit(base) { $0.install = .init(drives: [], started: Date(timeIntervalSince1970: 0)) }, new: base,
            expected: .init(sessionPass: true)),
    ]

    @Test(arguments: cases)
    func aChangeAppliesTheGuestSettingsItAffects(_ c: Case) {
        #expect(GuestSettingChange.derive(from: c.old, to: c.new, requests: c.requests) == c.expected)
    }

    @Test func theMarkersAreLeftInTheVMsDirectory() throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        PendingGuestWork.mark(.dnsReset, in: dir)
        GuestSettingChange(mark: [.sshSetup, .partitionResize], clear: [.dnsReset]).writeMarkers(in: dir)
        #expect(PendingGuestWork.allCases.filter { PendingGuestWork.isPending($0, in: dir) } == [.partitionResize, .sshSetup])
    }
}
