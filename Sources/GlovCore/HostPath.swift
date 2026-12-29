import Foundation

public enum HostPath {
    /// `path` with every symbolic link, `.` and `..` resolved, or nil when it does not exist.
    public static func realpath(_ path: String) -> String? {
        guard let p = Foundation.realpath(path, nil) else { return nil }
        defer { free(p) }
        return String(cString: p)
    }

    /// Whether one of two resolved paths is the other or lies inside it. The root holds everything.
    public static func overlap(_ a: String, _ b: String) -> Bool {
        func holds(_ outer: String, _ inner: String) -> Bool { inner == outer || inner.hasPrefix(outer.hasSuffix("/") ? outer : outer + "/") }
        return holds(a, b) || holds(b, a)
    }
}
