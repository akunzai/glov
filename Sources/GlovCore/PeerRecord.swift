import Foundation

/// One thing an isolated VM did, or was refused, on a peer VM (`glov peer log`). Metadata only: never a command's output or
/// a file's content. The command is kept as given, so the log may hold a secret written on a command line.
public struct PeerRecord: Codable, Sendable, Equatable {
    public enum Action: String, Codable, Sendable { case sync, exec, copy }

    public static let maxCommand = 4096

    /// ISO 8601, UTC: when it ended.
    public var time: String
    public var vm: String
    public var peer: String
    public var action: Action
    public var project: String?
    /// `exec`: the arguments, joined by spaces and cut at `maxCommand` bytes, which it then says.
    public var command: String?
    /// `exec`: the exit code, when the command ran to its end.
    public var code: Int?
    /// Sent to the peer (`sync`), or received from it (`exec` output, `copy`).
    public var bytes: Int
    public var seconds: Double
    /// Why it was refused or did not finish.
    public var problem: String?

    public init(
        time: Date = Date(), vm: String, peer: String, action: Action, project: String? = nil, command: [String]? = nil, code: Int? = nil,
        bytes: Int = 0, seconds: Double = 0, problem: String? = nil
    ) {
        self.time = time.formatted(.iso8601)
        self.vm = vm; self.peer = peer; self.action = action; self.project = project
        self.command = command.map { Self.cut($0.joined(separator: " "), Self.maxCommand) }
        self.code = code; self.bytes = bytes; self.seconds = (seconds * 10).rounded() / 10
        self.problem = problem.map { Self.cut($0, 1024) }
    }

    /// `<time> <vm> -> <peer> <action> [<project>] [exit=<code>] bytes=<n> <s>s [(<problem>)] [$ <command>]`. A guest wrote the
    /// command, so control characters are shown escaped: they could otherwise drive the owner's terminal.
    public var summary: String {
        var text = "\(time) \(vm) -> \(peer) \(action.rawValue)"
        if let project { text += " \(project)" }
        if let code { text += " exit=\(code)" }
        text += " bytes=\(bytes) \(seconds)s"
        if let problem { text += " (\(problem))" }
        if let command { text += " $ \(command)" }
        return Self.printable(text)
    }

    /// In bytes: one character may be of any length.
    private static func cut(_ text: String, _ limit: Int) -> String {
        text.utf8.count <= limit ? text : String(decoding: text.utf8.prefix(limit), as: UTF8.self) + " [cut: \(text.utf8.count) bytes in all]"
    }

    /// `text` with control and invisible characters escaped.
    public static func printable(_ text: String) -> String {
        String(String.UnicodeScalarView(text.unicodeScalars.flatMap { c -> [Unicode.Scalar] in
            switch c.properties.generalCategory {
            case .control, .format, .lineSeparator, .paragraphSeparator, .surrogate, .privateUse: Array("\\u{\(String(c.value, radix: 16))}".unicodeScalars)
            default: [c]
            }
        }))
    }
}
