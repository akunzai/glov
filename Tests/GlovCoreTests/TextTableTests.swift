import Foundation
import Testing

@testable import GlovCore

struct TextTableTests {
    @Test func keepsLongNamesWholeAndApartFromTheNextColumn() {
        // The longest name glov gives a project's VM.
        let name = ProjectAgent.vmName(project: "/src/a-project-folder-with-a-very-long-name")
        #expect(name.count > 24)
        #expect(TextTable.lines([[name, "vz", "running"], ["win11", "qemu", "stopped"]]) == [
            name + "  vz    running",
            "win11" + String(repeating: " ", count: name.count - 5) + "  qemu  stopped",
        ])
    }

    @Test func hasNoLinesWithoutRows() {
        #expect(TextTable.lines([]).isEmpty)
    }
}
