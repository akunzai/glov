import Foundation

/// One connection through an isolated VM's egress proxy: metadata only, never a body or a header value.
public struct EgressRecord: Codable, Sendable, Equatable {
    public enum Decision: String, Codable, Sendable {
        case allow
        /// Refused by the policy.
        case deny
        /// Allowed, but unreachable.
        case fail
    }

    public var time: Date
    public var vm: String
    public var decision: Decision
    /// Nil for a request too malformed to name one.
    public var host: String?
    public var port: Int?
    /// Bytes to the guest and from it.
    public var bytesIn: Int
    public var bytesOut: Int
    public var reason: String?
    /// A model-API or intercepted request: its method, path (without the query) and response status.
    public var method: String?
    public var path: String?
    public var status: Int?
    /// The secrets substituted into the request (docs/networking.md "Secrets"): names only, never a value.
    public var secrets: [String]?

    public init(
        time: Date = Date(), vm: String, decision: Decision, host: String?, port: Int?, bytesIn: Int = 0, bytesOut: Int = 0, reason: String? = nil,
        method: String? = nil, path: String? = nil, status: Int? = nil, secrets: [String]? = nil
    ) {
        self.time = time
        self.vm = vm
        self.decision = decision
        self.host = host
        self.port = port
        self.bytesIn = bytesIn
        self.bytesOut = bytesOut
        self.reason = reason
        self.method = method
        self.path = path
        self.status = status
        self.secrets = secrets
    }

    enum CodingKeys: String, CodingKey {
        case time, vm, decision, host, port, reason, method, path, status, secrets
        case bytesIn = "in", bytesOut = "out"
    }

    /// `time` is an ISO 8601 UTC string, readable in the log file and over RPC whatever date strategy the coder uses.
    public init(from decoder: any Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        let text = try c.decode(String.self, forKey: .time)
        guard let time = try? Date(text, strategy: .iso8601) else {
            throw DecodingError.dataCorruptedError(forKey: .time, in: c, debugDescription: "not an ISO 8601 date: \(text)")
        }
        self.init(
            time: time, vm: try c.decode(String.self, forKey: .vm), decision: try c.decode(Decision.self, forKey: .decision),
            host: try c.decodeIfPresent(String.self, forKey: .host), port: try c.decodeIfPresent(Int.self, forKey: .port),
            bytesIn: try c.decode(Int.self, forKey: .bytesIn), bytesOut: try c.decode(Int.self, forKey: .bytesOut),
            reason: try c.decodeIfPresent(String.self, forKey: .reason), method: try c.decodeIfPresent(String.self, forKey: .method),
            path: try c.decodeIfPresent(String.self, forKey: .path), status: try c.decodeIfPresent(Int.self, forKey: .status),
            secrets: try c.decodeIfPresent([String].self, forKey: .secrets))
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(time.formatted(.iso8601), forKey: .time)
        try c.encode(vm, forKey: .vm)
        try c.encode(decision, forKey: .decision)
        try c.encodeIfPresent(host, forKey: .host)
        try c.encodeIfPresent(port, forKey: .port)
        try c.encode(bytesIn, forKey: .bytesIn)
        try c.encode(bytesOut, forKey: .bytesOut)
        try c.encodeIfPresent(reason, forKey: .reason)
        try c.encodeIfPresent(method, forKey: .method)
        try c.encodeIfPresent(path, forKey: .path)
        try c.encodeIfPresent(status, forKey: .status)
        try c.encodeIfPresent(secrets, forKey: .secrets)
    }

    /// `host:port`, `[v6]:port`, or `-`.
    public var target: String {
        guard let host, let port else { return "-" }
        return host.contains(":") ? "[\(host)]:\(port)" : "\(host):\(port)"
    }

    /// `<decision> <target>[ <method> <path>][ <status>] in=<bytes> out=<bytes>[ secrets=<a,b>][ (<reason>)]`.
    public var summary: String {
        var text = "\(decision.rawValue) \(target)"
        if let method, let path { text += " \(method) \(path)" }
        if let status { text += " \(status)" }
        text += " in=\(bytesIn) out=\(bytesOut)"
        if let secrets, !secrets.isEmpty { text += " secrets=\(secrets.joined(separator: ","))" }
        // The guest chose the path, and names in the reason.
        return PeerRecord.printable(text + (reason.map { " (\($0))" } ?? ""))
    }

    /// The daemon-log form: `egress <summary>`.
    public var line: String { "egress " + summary }
}

/// An isolated VM's egress records, `<vm>/egress.log`.
public typealias EgressLog = RecordLog<EgressRecord>

extension RecordLog where Record == EgressRecord {
    /// `deniedOnly` keeps `deny` and `fail`.
    public static func read(path: String, cursor: String?, deniedOnly: Bool, limit: Int) -> Page {
        Self.read(path: path, cursor: cursor, limit: limit) { !deniedOnly || $0.decision != .allow }
    }
}
