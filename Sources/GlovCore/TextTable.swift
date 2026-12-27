import Foundation

/// The CLI's plain-text tables.
public enum TextTable {
    /// Lays rows of equal length out in columns as wide as their longest cell, two spaces apart. Cells are never cut, so a
    /// VM name can be copied from the output.
    public static func lines(_ rows: [[String]]) -> [String] {
        let widths = (rows.first ?? []).indices.map { i in rows.map { $0[i].count }.max() ?? 0 }
        return rows.map { row in
            row.enumerated().map { i, cell in i == row.count - 1 ? cell : cell.padding(toLength: widths[i], withPad: " ", startingAt: 0) }
                .joined(separator: "  ")
        }
    }
}
