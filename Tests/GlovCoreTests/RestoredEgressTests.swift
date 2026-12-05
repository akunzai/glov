import Foundation
import Testing

@testable import GlovCore

/// One case of `testdata/restored-egress.json`, which the Windows edition's tests read too.
private struct RestoredEgressCase: Decodable, CustomTestStringConvertible {
    var name: String
    var vm: String
    var mcp: Bool
    var saved: VMConfig.Egress
    var current: VMConfig.Egress?
    var restored: VMConfig.Egress
    var testDescription: String { name }

    static let all: [RestoredEgressCase] = {
        struct Table: Decodable { var cases: [RestoredEgressCase] }
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try! Data(contentsOf: root.appendingPathComponent("testdata/restored-egress.json"))
        return try! JSONDecoder().decode(Table.self, from: data).cases
    }()
}

@Suite struct RestoredEgressTests {
    @Test(arguments: RestoredEgressCase.all)
    fileprivate func restoresTheSnapshotsEgressWithoutUndoingWhatWasTakenAway(_ c: RestoredEgressCase) {
        #expect(VMConfig.Egress.restored(vm: c.vm, saved: c.saved, current: c.current, profiles: HarnessProfile.all, mcp: c.mcp) == c.restored)
    }
}
