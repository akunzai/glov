import Foundation

/// What JSON from a guest must keep to before `JSONSerialization` reads it: that recurses, and a few KB of open braces run
/// it off the end of a thread's stack.
public enum JSONLimits {
    public static let maxDepth = 128

    /// `object` as JSON, or nil. `JSONSerialization` reads `-1e400` as minus infinity, and to write that it raises an
    /// Objective-C exception, which no `try` catches: it would end the process.
    public static func encode(_ object: Any, options: JSONSerialization.WritingOptions = []) -> Data? {
        guard JSONSerialization.isValidJSONObject(object) else { return nil }
        return try? JSONSerialization.data(withJSONObject: object, options: options)
    }

    /// Whether `body` nests no deeper than `maxDepth`, and is not UTF-16 or UTF-32, which `JSONSerialization` takes as well.
    public static func fits(_ body: Data) -> Bool {
        var depth = 0, quoted = false, escaped = false
        for c in body {
            if c == 0 { return false }
            if escaped {
                escaped = false
            } else if quoted, c == UInt8(ascii: "\\") {
                escaped = true
            } else if c == UInt8(ascii: "\"") {
                quoted.toggle()
            } else if !quoted, c == UInt8(ascii: "{") || c == UInt8(ascii: "[") {
                depth += 1
                if depth > maxDepth { return false }
            } else if !quoted, c == UInt8(ascii: "}") || c == UInt8(ascii: "]") {
                depth -= 1
            }
        }
        return true
    }
}
