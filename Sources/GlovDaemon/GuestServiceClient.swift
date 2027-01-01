import Foundation
import GlovCore
import GlovDaemonAPI

/// The Guest Service answered `-32601` (method not found): it predates the method the host just called.
struct GuestServiceTooOld: Error, CustomStringConvertible {
    var vm: String
    /// What the host wanted to do, in words for the sentence "too old for ...".
    var what: String

    var description: String { "the Guest Service in VM \(vm) is too old for \(what): glov vm guest update \(vm)" }
}

/// The host's side of the Guest Service's methods (docs/guest-protocol.md): one typed call per method, over a VM's
/// `GuestChannel`. The method names, the shape of each reply, and the "too old" and "unexpected reply" errors live here
/// and nowhere else in the daemon. The channel's session handshake and its exec notifications are not part of it.
struct GuestServiceClient: Sendable {
    /// What a call goes through: `GuestChannel.request`, or the request closure of `GuestReconciler.GuestOps`.
    typealias Transport = @Sendable (_ method: String, _ params: JSONValue?, _ timeout: Duration, _ cancellable: Bool) async throws -> JSONValue

    let vm: String
    private let transport: Transport

    init(vm: String, channel: GuestChannel) {
        self.vm = vm
        transport = { method, params, timeout, cancellable in
            try await channel.request(method, params, timeout: timeout, cancellable: cancellable)
        }
    }

    init(vm: String, transport: @escaping Transport) {
        self.vm = vm
        self.transport = transport
    }

    // MARK: one call

    /// `what` names the capability for the "too old" error; the method name when nil.
    private func call<Reply: Decodable>(
        _ method: String, _ params: (some Encodable)?, as _: Reply.Type = Reply.self, what: String? = nil, timeout: Duration = .seconds(30), cancellable: Bool = false
    ) async throws -> Reply {
        let reply = try await send(method, params, what: what, timeout: timeout, cancellable: cancellable)
        do {
            return try JSONDecoder().decode(Reply.self, from: JSONEncoder().encode(reply))
        } catch {
            throw GuestServiceError.protocolViolation("\(method) answered with an unexpected reply: \(Self.describe(error))")
        }
    }

    private func send(_ method: String, _ params: (some Encodable)?, what: String?, timeout: Duration, cancellable: Bool) async throws -> JSONValue {
        let encoded = try params.map { try JSONValue(encoding: $0) }
        do {
            return try await transport(method, encoded, timeout, cancellable)
        } catch GuestServiceError.remote(let code, _) where code == RPCError.methodNotFound {
            throw GuestServiceTooOld(vm: vm, what: what ?? method)
        }
    }

    private static func describe(_ error: any Error) -> String {
        guard let e = error as? DecodingError else { return "\(error)" }
        switch e {
        case .keyNotFound(let k, _): return "no \(k.stringValue)"
        case .typeMismatch(_, let c), .valueNotFound(_, let c), .dataCorrupted(let c):
            return c.codingPath.map(\.stringValue).joined(separator: ".") + ": " + c.debugDescription
        @unknown default: return "\(e)"
        }
    }

    private struct Empty: Decodable { init(from decoder: any Decoder) throws {} }
    private struct NoParams: Encodable {}

    // MARK: files (file.*)

    struct FileStat: Decodable, Equatable {
        /// False for a missing path: `file.stat` answers `{exists: false}` rather than an error (docs/guest-protocol.md).
        var exists: Bool
        var isDir: Bool
        var size: Int

        init(exists: Bool, isDir: Bool = false, size: Int = 0) { self.exists = exists; self.isDir = isDir; self.size = size }

        init(from decoder: any Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            exists = try c.decodeIfPresent(Bool.self, forKey: .exists) ?? false
            isDir = try c.decodeIfPresent(Bool.self, forKey: .isDir) ?? false
            size = try c.decodeIfPresent(Int.self, forKey: .size) ?? 0
        }
        private enum CodingKeys: String, CodingKey { case exists, isDir, size }
    }

    struct FileChunk: Decodable, Equatable {
        var data: Data
        /// The end of the file; also true for an empty chunk.
        var eof: Bool

        init(data: Data, eof: Bool) { self.data = data; self.eof = eof }

        init(from decoder: any Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            data = try c.decode(Data.self, forKey: .data)
            eof = try c.decodeIfPresent(Bool.self, forKey: .eof) ?? false || data.isEmpty
        }
        private enum CodingKeys: String, CodingKey { case data, eof }
    }

    struct FileEntry: Decodable, Equatable {
        var name: String
        var isDir: Bool
        /// Nothing `file.read` can give: a link to a folder or to nothing, a special file, a name that is not UTF-8.
        var other = false

        init(name: String, isDir: Bool = false, other: Bool = false) { self.name = name; self.isDir = isDir; self.other = other }

        init(from decoder: any Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            name = try c.decode(String.self, forKey: .name)
            isDir = try c.decodeIfPresent(Bool.self, forKey: .isDir) ?? false
            other = try c.decodeIfPresent(Bool.self, forKey: .other) ?? false
        }
        private enum CodingKeys: String, CodingKey { case name, isDir, other }
    }

    func fileStat(_ path: String) async throws -> FileStat {
        struct P: Encodable { var path: String }
        return try await call("file.stat", P(path: path))
    }

    func fileRead(_ path: String, offset: Int, length: Int, timeout: Duration = .seconds(30)) async throws -> FileChunk {
        struct P: Encodable { var path: String; var offset: Int; var length: Int }
        return try await call("file.read", P(path: path, offset: offset, length: length), timeout: timeout)
    }

    /// Writes `data` at `offset`; `truncate` first empties the file, `mkdirs` creates its parent directories.
    func fileWrite(_ path: String, offset: Int, data: Data, truncate: Bool = false, mkdirs: Bool = false) async throws {
        struct P: Encodable { var path: String; var offset: Int; var data: Data; var truncate: Bool?; var mkdirs: Bool? }
        let _: Empty = try await call("file.write", P(path: path, offset: offset, data: data, truncate: truncate ? true : nil, mkdirs: mkdirs ? true : nil))
    }

    private static let maxListParts = 400

    func fileList(_ path: String) async throws -> [FileEntry] {
        // In parts, as an answer holds 1 MiB; an older Guest Service answers with all of it at once.
        struct P: Encodable { var path: String, after: Data?, limit = 500 }
        struct R: Decodable { var entries: [FileEntry]; var next: Data? }
        var all: [FileEntry] = [], after: Data?
        for _ in 0..<Self.maxListParts {
            let part = try await call("file.list", P(path: path, after: after), as: R.self)
            all += part.entries
            guard let next = part.next, !next.isEmpty else { return all }
            after = next
        }
        // A hostile guest could go on for ever.
        throw GuestServiceError.protocolViolation("\(path) lists too many entries")
    }

    // MARK: processes (exec.*)

    struct ExecStart: Encodable {
        var argv: [String]
        /// Whether the host will send standard input with `exec.stdin`.
        var stdin: Bool
        var cwd: String?
        var env: [String: String]?
        var `as`: String?
        /// The channel's `lease`, for a command that must end with the session.
        var lease: String?
    }

    struct Started: Decodable {
        var pid: Int
        /// Nil from a Guest Service that knows no leases.
        var leased: Bool?
    }

    /// Starts a process. Output and exit come as `GuestEvent`s on the channel.
    func execStart(_ p: ExecStart) async throws -> Started {
        try await call("exec.start", p)
    }

    func execStdin(pid: Int, data: Data, eof: Bool) async throws {
        struct P: Encodable { var pid: Int; var data: Data; var eof: Bool }
        let _: Empty = try await call("exec.stdin", P(pid: pid, data: data, eof: eof))
    }

    func execKill(pid: Int) async throws {
        struct P: Encodable { var pid: Int }
        let _: Empty = try await call("exec.kill", P(pid: pid))
    }

    // MARK: guest settings and state

    /// A Windows guest's screen mode after `display.set`.
    func displaySet(width: Int, height: Int) async throws -> (width: Int, height: Int) {
        struct P: Encodable { var width: Int; var height: Int }
        struct R: Decodable { var width: Int; var height: Int }
        let r = try await call("display.set", P(width: width, height: height), as: R.self, what: "setting the screen size")
        return (r.width, r.height)
    }

    /// Replaces the tmpfs secrets of a Linux guest with `secrets` (name and plaintext), owned by `owner`.
    func secretsSync(owner: String, secrets: [(name: String, value: String)]) async throws {
        struct Secret: Encodable { var name: String; var data: Data }
        struct P: Encodable { var owner: String; var secrets: [Secret] }
        let list = secrets.map { Secret(name: $0.name, data: Data($0.value.utf8)) }
        let _: Empty = try await call("secrets.sync", P(owner: owner, secrets: list), what: "tmpfs secrets")
    }

    func guestStats() async throws -> Results.GuestStats {
        try await call("guest.stats", NoParams?.none, what: "guest stats", timeout: .seconds(5), cancellable: true)
    }

    func timeSync(unixMillis: Int) async throws {
        struct P: Encodable { var unixMillis: Int }
        let _: Empty = try await call("time.sync", P(unixMillis: unixMillis))
    }

    func powerReboot() async throws {
        let _: Empty = try await call("power.reboot", NoParams?.none, what: "rebooting")
    }

    // MARK: share sync (sync.*)

    private static let syncWhat = "share sync"

    /// What the guest is doing for a share's call, while `busy`.
    struct SyncStatus: Decodable, Equatable {
        var busy: Bool
        var phase: String
        var path: String
        var files: Int
        var bytes: Int
        var seconds: Double

        init(busy: Bool, phase: String = "", path: String = "", files: Int = 0, bytes: Int = 0, seconds: Double = 0) {
            self.busy = busy; self.phase = phase; self.path = path; self.files = files; self.bytes = bytes; self.seconds = seconds
        }

        init(from decoder: any Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            busy = try c.decodeIfPresent(Bool.self, forKey: .busy) ?? false
            phase = try c.decodeIfPresent(String.self, forKey: .phase) ?? ""
            path = try c.decodeIfPresent(String.self, forKey: .path) ?? ""
            files = try c.decodeIfPresent(Int.self, forKey: .files) ?? 0
            bytes = try c.decodeIfPresent(Int.self, forKey: .bytes) ?? 0
            seconds = try c.decodeIfPresent(Double.self, forKey: .seconds) ?? 0
        }
        private enum CodingKeys: String, CodingKey { case busy, phase, path, files, bytes, seconds }
    }

    func syncStatus(share id: String) async throws -> SyncStatus {
        struct P: Encodable { var id: String }
        return try await call("sync.status", P(id: id), what: Self.syncWhat, timeout: .seconds(5), cancellable: true)
    }

    func syncCancel(share id: String) async throws {
        struct P: Encodable { var id: String }
        let _: Empty = try await call("sync.cancel", P(id: id), what: Self.syncWhat, timeout: .seconds(5))
    }

    struct SyncManifest: Encodable {
        var id: String
        var root: String
        var subdir: String
        var verify: Bool
        var exclude: [ShareExcludes.Rule]
        var offset: Int
        /// Only hashes on record: the guest reads no file, and one it has no record of has an empty hash.
        var recorded: Bool?
    }

    struct SyncChunk: Codable, Equatable {
        var data: Data
        var size: Int
        /// The file's stat key when this was read: another one in the next chunk means it changed.
        var key: String
        var eof: Bool

        init(from decoder: any Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            data = try c.decode(Data.self, forKey: .data)
            size = try c.decode(Int.self, forKey: .size)
            key = try c.decode(String.self, forKey: .key)
            eof = try c.decodeIfPresent(Bool.self, forKey: .eof) ?? false
        }
    }

    /// At most 512 KiB of the file `path` below `root`, reached through no link.
    func syncRead(share id: String, root: String, path: String, offset: Int) async throws -> SyncChunk {
        struct P: Encodable { var id: String; var root: String; var path: String; var offset: Int }
        return try await call("sync.read", P(id: id, root: root, path: path, offset: offset), what: "copying from its peer folder", cancellable: true)
    }

    struct SyncManifestEntry: Codable, Equatable {
        var path: String
        var dir: Bool
        var size: Int
        var hash: String
        var modified: Bool

        init(from decoder: any Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            path = try c.decode(String.self, forKey: .path)
            dir = try c.decodeIfPresent(Bool.self, forKey: .dir) ?? false
            size = try c.decodeIfPresent(Int.self, forKey: .size) ?? 0
            hash = try c.decodeIfPresent(String.self, forKey: .hash) ?? ""
            modified = try c.decodeIfPresent(Bool.self, forKey: .modified) ?? false
        }
        private enum CodingKeys: String, CodingKey { case path, dir, size, hash, modified }
    }

    /// One page of the guest tree: `total` counts all entries, `hashed` the files the guest had to hash for it.
    struct SyncManifestPage: Decodable {
        var entries: [SyncManifestEntry]
        var total: Int
        var hashed: Int

        init(from decoder: any Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            entries = try c.decode([SyncManifestEntry].self, forKey: .entries)
            total = try c.decode(Int.self, forKey: .total)
            hashed = try c.decodeIfPresent(Int.self, forKey: .hashed) ?? 0
        }
        private enum CodingKeys: String, CodingKey { case entries, total, hashed }
    }

    func syncManifest(_ p: SyncManifest, timeout: Duration) async throws -> SyncManifestPage {
        try await call("sync.manifest", p, what: Self.syncWhat, timeout: timeout, cancellable: true)
    }

    /// One step of a mirror: `delete`, `rmdir` and `mkdir` carry a path; `write` also a chunk of the file.
    struct SyncOp: Codable {
        var op: String
        var path: String
        var offset: Int?
        var data: Data?
        var end: Bool?
        var hash: String?

        static func delete(_ path: String) -> SyncOp { .init(op: "delete", path: path) }
        static func rmdir(_ path: String) -> SyncOp { .init(op: "rmdir", path: path) }
        static func mkdir(_ path: String) -> SyncOp { .init(op: "mkdir", path: path) }
        /// The chunk at `offset`; the last one (`end`) carries the whole file's `hash`.
        static func write(_ path: String, offset: Int, data: Data, end: Bool, hash: String) -> SyncOp {
            .init(op: "write", path: path, offset: offset, data: data, end: end ? true : nil, hash: end ? hash : nil)
        }
    }

    struct SyncFailure: Codable, Equatable {
        var path: String
        var message: String
        var locked: Bool
        var denied: Bool

        init(from decoder: any Decoder) throws {
            let c = try decoder.container(keyedBy: CodingKeys.self)
            path = try c.decode(String.self, forKey: .path)
            message = try c.decodeIfPresent(String.self, forKey: .message) ?? ""
            locked = try c.decodeIfPresent(Bool.self, forKey: .locked) ?? false
            denied = try c.decodeIfPresent(Bool.self, forKey: .denied) ?? false
        }
        private enum CodingKeys: String, CodingKey { case path, message, locked, denied }
    }

    /// Applies `ops` to the share's guest folder; `commit` ends the sync and records the guest manifest. Answers what failed.
    func syncApply(share id: String, root: String, ops: [SyncOp], commit: Bool) async throws -> [SyncFailure] {
        struct P: Encodable { var id: String; var root: String; var ops: [SyncOp]; var commit: Bool }
        struct R: Decodable { var failures: [SyncFailure]? }
        return try await call("sync.apply", P(id: id, root: root, ops: ops, commit: commit), as: R.self, what: Self.syncWhat, timeout: .seconds(120), cancellable: true).failures ?? []
    }
}
