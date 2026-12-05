import Foundation
import GlovCore
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI

/// `vm.status` reports the settings from the daemon's own vm.json: a client may run on another Mac (`--remote`), whose
/// vm.json of the same name is another VM's.
@Suite struct VMStatusTests {
    private func status(_ d: Dispatcher, _ vm: String, method: String = Method.vmStatus, _ extra: [String: JSONValue] = [:]) async throws -> Results.VMInfo {
        let r = await d.handle(RPCRequest(id: 1, method: method, params: .object(extra.merging(["vm": .string(vm)]) { $1 })))
        return try #require(r.result, "\(String(describing: r.error))").decode(Results.VMInfo.self)
    }

    @Test func statusCarriesTheSettingsOfTheDaemonsVM() async throws {
        let home = GlovHome(path: try shortTempDir())
        defer { try? FileManager.default.removeItem(atPath: home.path) }
        let records = home.path + "/records"
        try FileManager.default.createDirectory(atPath: records + "/a", withIntermediateDirectories: true)
        try Data(count: 1000).write(to: URL(fileURLWithPath: records + "/a/one.jsonl"))
        try Data(count: 24).write(to: URL(fileURLWithPath: records + "/two.jsonl"))
        try Data(count: 4096).write(to: URL(fileURLWithPath: home.path + "/code.fd"))
        try home.create(VMConfig(
            name: "win", directory: home.directory(of: "win"), firmwareCode: home.path + "/code.fd", tpm: false, sshPort: 2222,
            portForwards: [.init(host: 8080, guest: 80)], dns: ["1.1.1.1", "8.8.8.8"]))
        try home.create(VMConfig(
            name: "iso", directory: home.directory(of: "iso"), engine: .vz, firmwareCode: "", tpm: false, sshPort: 2223,
            shares: [.init(name: HarnessSessions.shareName, hostPath: records, guestPath: "/home/glov/.claude/projects")],
            isolated: true, egress: .init(allow: ["example.com", "example.org"])))
        try home.create(VMConfig(name: "plain", directory: home.directory(of: "plain"), engine: .vz, firmwareCode: "", tpm: false))
        let d = Dispatcher(home: home)

        let win = try await status(d, "win")
        #expect(win.ssh == .init(port: 2222, keyPath: WindowsProvisioner.privateKeyPath(home.directory(of: "win"))))
        #expect(win.forwards == [.init(host: 8080, guest: 80)] && win.dns == ["1.1.1.1", "8.8.8.8"])
        #expect(win.egress == nil && win.records == nil)

        // The VZ engine has no SSH port forward, so a stray sshPort is not reported.
        let iso = try await status(d, "iso")
        #expect(iso.egress == .init(open: false, allowed: 2) && iso.ssh == nil && iso.forwards == nil && iso.dns == nil)
        #expect(iso.records == .init(path: records, files: 2, bytes: 1024))

        let plain = try await status(d, "plain")
        #expect(plain.egress == nil && plain.ssh == nil && plain.forwards == nil && plain.dns == nil && plain.records == nil)

        // Other results carry the settings too, but only vm.status counts the records.
        try home.update("win") { $0.shares = [.init(name: HarnessSessions.shareName, hostPath: records, guestPath: "C:\\records")] }
        let configured = try await status(d, "win", method: Method.vmConfigure, ["cpus": 3])
        #expect(configured.records == .init(path: records) && configured.ssh == win.ssh)
    }
}
