import Foundation

/// Command-line tools `glov vm harness install` puts in a harness VM besides the harnesses: `base` always, the others
/// on request (`--with <name>`). One shell script per set in `GuestTools/`, compiled into the binary; its first lines
/// say its title and the hosts it downloads from (`# title: ...`, `# hosts: ...`).
public struct GuestTools: Sendable, Equatable {
    public let name: String
    /// What the install says it installs.
    public let title: String
    /// Allowed only while the script runs.
    public let hosts: [String]
    /// Run as the guest user by /bin/sh. It can run again on a VM that has the tools.
    public let script: String

    init(name: String, script: String) {
        func header(_ key: String) -> String {
            let prefix = "# \(key): "
            return script.split(separator: "\n").first { $0.hasPrefix(prefix) }.map { String($0.dropFirst(prefix.count)) } ?? ""
        }
        self.name = name
        self.script = script
        title = header("title")
        hosts = header("hosts").split(separator: " ").map(String.init)
    }

    public static let base = GuestTools(name: "base", script: String(decoding: PackageResources.base_sh, as: UTF8.self))
    public static let optional = [GuestTools(name: "docker", script: String(decoding: PackageResources.docker_sh, as: UTF8.self))]

    public struct Unknown: Error, Equatable, CustomStringConvertible {
        public var name: String
        public var description: String { "unknown tool \(name): --with takes \(GuestTools.optional.map(\.name).joined(separator: ", "))" }
    }

    /// `base`, then each of `names` once.
    public static func selection(with names: [String]) throws(Unknown) -> [GuestTools] {
        var tools = [base]
        for name in names {
            guard let t = optional.first(where: { $0.name == name }) else { throw Unknown(name: name) }
            if !tools.contains(t) { tools.append(t) }
        }
        return tools
    }
}
