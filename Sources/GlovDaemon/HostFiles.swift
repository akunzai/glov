import Foundation
import GlovCore
import GlovDaemonAPI

/// Which host paths `copy.toVM` / `copy.fromVM` may touch: those that, after resolving symbolic links,
/// lie inside one of the allowlisted directories.
struct HostPathPolicy {
    let roots: [String]

    /// Creates missing allowlist directories (they are the defaults on a fresh VM) and resolves them. `shares` are the
    /// host folders of shares, which are never created: a missing one is simply not allowed.
    init(allowlist: [String], shares: [String] = []) {
        roots = allowlist.compactMap { entry in
            let path = (entry as NSString).expandingTildeInPath
            guard path.hasPrefix("/") else { return nil }
            try? FileManager.default.createDirectory(atPath: path, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            return HostPath.realpath(path)
        } + shares.compactMap { $0.hasPrefix("/") ? HostPath.realpath($0) : nil }
    }

    /// The directories a copy may touch on `config`'s host: every share's folder for reads, `rw` ones for writes.
    init(_ config: VMConfig, hostWrites: Bool) {
        let a = config.copyAllowlist(hostWrites: hostWrites)
        self.init(allowlist: a.configured, shares: a.shares)
    }

    /// The canonical form of `path` (which need not exist yet), or an error naming the allowlist.
    func resolve(_ raw: String) throws -> String {
        let path = (raw as NSString).expandingTildeInPath
        guard path.hasPrefix("/") else { throw refusal("host path \(String(reflecting: raw)) must be absolute") }
        var existing = path
        var tail: [String] = []
        while HostPath.realpath(existing) == nil, existing != "/" {
            tail.insert((existing as NSString).lastPathComponent, at: 0)
            existing = (existing as NSString).deletingLastPathComponent
        }
        // A ".." after a missing directory cannot be resolved without trusting the text.
        guard !tail.contains("..") else { throw refusal("host path \(String(reflecting: raw)) contains '..' below a directory that does not exist") }
        let resolved = ([HostPath.realpath(existing) ?? "/"] + tail).joined(separator: "/").replacingOccurrences(of: "//", with: "/")
        guard roots.contains(where: { resolved == $0 || resolved.hasPrefix($0 + "/") }) else {
            throw refusal("host path \(String(reflecting: raw)) is outside the allowlist (\(roots.joined(separator: ", "))); put the file in one of those directories")
        }
        return resolved
    }

    /// `resolved`, which `resolve` gave, as an allowlisted directory and the path below it. To open it by these, without
    /// following links: in a live share the guest may put one in the way at any time.
    func below(_ resolved: String) throws -> (root: String, path: String) {
        guard let root = roots.first(where: { resolved == $0 || resolved.hasPrefix($0 + "/") }) else {
            throw refusal("host path \(String(reflecting: resolved)) is outside the allowlist")
        }
        var isDirectory = ObjCBool(false)
        if resolved == root, FileManager.default.fileExists(atPath: root, isDirectory: &isDirectory), !isDirectory.boolValue {
            return ((root as NSString).deletingLastPathComponent, (root as NSString).lastPathComponent)  // a file is allowlisted
        }
        return (root, String(Substring(resolved.utf8.dropFirst(root.utf8.count).drop { $0 == UInt8(ascii: "/") })))
    }

    private func refusal(_ m: String) -> RPCError { RPCError(code: RPCError.failed, message: m) }
}

extension VMGuestService {
    static let chunk = 512 * 1024
    static let maxReadFile = 256 * 1024
    private static let maxDepth = 32

    private var separator: String { get async { await channel.info?.os == "windows" ? "\\" : "/" } }

    private func join(_ base: String, _ name: String) async -> String {
        let sep = await separator
        return base.hasSuffix(sep) || base.hasSuffix("/") ? base + name : base + sep + name
    }


    private func readChunk(_ path: String, offset: Int) async throws -> (Data, eof: Bool) {
        var retried = false
        while true {
            do {
                let chunk = try await client.fileRead(path, offset: offset, length: Self.chunk, timeout: fileReadTimeout)
                return (chunk.data, chunk.eof)
            } catch {
                // Reads are safe to repeat at the same offset; never retry a write whose reply was lost.
                if case GuestServiceError.timeout = error, !retried {
                    retried = true
                    continue
                }
                throw RPCError(code: RPCError.failed, message: "cannot read \(path) at byte offset \(offset): \(error)")
            }
        }
    }

    private func writeChunk(_ path: String, offset: Int, _ data: Data) async throws {
        try await client.fileWrite(path, offset: offset, data: data, truncate: offset == 0, mkdirs: offset == 0)
    }

    // MARK: text files

    func fileRead(_ p: Params.FileRead) async throws -> Results.FileRead {
        let limit = min(p.maxBytes ?? Self.maxReadFile, Self.maxReadFile)
        let info = try await client.fileStat(p.path)
        guard info.exists else { throw RPCError(code: RPCError.failed, message: "no such file in the guest: \(p.path)") }
        guard !info.isDir else { throw RPCError(code: RPCError.failed, message: "\(p.path) is a directory in the guest; use copy_from_vm for directories") }
        guard info.size <= limit else {
            throw RPCError(code: RPCError.failed, message: "\(p.path) is \(info.size) bytes, over the \(limit) byte limit for file_read; use copy_from_vm to fetch it to the host")
        }
        var data = Data()
        while true {
            let (part, eof) = try await readChunk(p.path, offset: data.count)
            data += part
            // The guest gave the size; only what came counts.
            guard data.count <= limit else {
                throw RPCError(code: RPCError.failed, message: "\(p.path) is over the \(limit) byte limit for file_read; use copy_from_vm to fetch it to the host")
            }
            if eof { break }
        }
        guard let text = String(data: data, encoding: .utf8) else {
            throw RPCError(code: RPCError.failed, message: "\(p.path) is not valid UTF-8 text; use copy_from_vm to fetch it to the host")
        }
        return .init(text: text, size: data.count)
    }

    func fileWrite(_ p: Params.FileWrite) async throws -> Results.FileWrite {
        let data = Data(p.text.utf8)
        try await push(data: data, to: p.path)
        return .init(size: data.count)
    }

    func push(data: Data, to path: String) async throws {
        var offset = 0
        repeat {
            let part = data.dropFirst(offset).prefix(Self.chunk)
            try await writeChunk(path, offset: offset, Data(part))
            offset += part.count
        } while offset < data.count
    }

    // MARK: copy

    /// `current` is the VM's vm.json as it is now, so a share added while the VM runs counts at once.
    func copyToVM(_ p: Params.CopyToVM, current: VMConfig) async throws -> Results.Copy {
        let policy = HostPathPolicy(current, hostWrites: false)
        let root = try policy.resolve(p.hostPath)
        guard FileManager.default.fileExists(atPath: root) else {
            throw RPCError(code: RPCError.failed, message: "no such host path: \(p.hostPath)")
        }
        var summary = Results.Copy(files: 0, bytes: 0, skipped: [])
        // shortcut: empty directories are not recreated (the protocol has no mkdir), add one if it matters.
        func send(_ host: String, _ guest: String, depth: Int) async throws {
            guard depth <= Self.maxDepth else { throw RPCError(code: RPCError.failed, message: "directory tree deeper than \(Self.maxDepth) levels at \(host)") }
            let type = try FileManager.default.attributesOfItem(atPath: host)[.type] as? FileAttributeType
            switch type {
            case .typeDirectory:
                for name in try FileManager.default.contentsOfDirectory(atPath: host).sorted() {
                    try await send(host + "/" + name, await join(guest, name), depth: depth + 1)
                }
            case .typeRegular:
                // Re-resolve per file: the tree may have changed since the root was checked.
                let file = try policy.below(try policy.resolve(host))
                let handle = FileHandle(fileDescriptor: try HostTree.openBelow(root: file.root, file.path, directory: false), closeOnDealloc: true)
                defer { try? handle.close() }
                var offset = 0
                repeat {
                    let part = try handle.read(upToCount: Self.chunk) ?? Data()
                    try await writeChunk(guest, offset: offset, part)
                    offset += part.count
                    if part.isEmpty { break }
                } while true
                summary.files += 1
                summary.bytes += offset
            default:
                summary.skipped.append(host)
            }
        }
        try await send(root, p.guestPath, depth: 0)
        return summary
    }

    func copyFromVM(_ p: Params.CopyFromVM, current: VMConfig) async throws -> Results.Copy {
        let policy = HostPathPolicy(current, hostWrites: true)
        var dest = try policy.resolve(p.hostPath)
        let source = try await client.fileStat(p.guestPath)
        guard source.exists else { throw RPCError(code: RPCError.failed, message: "no such path in the guest: \(p.guestPath)") }
        var summary = Results.Copy(files: 0, bytes: 0, skipped: [])
        let fm = FileManager.default

        func fetch(_ guest: String, _ host: String) async throws {
            let target = try policy.resolve(host)
            var existing = ObjCBool(false)
            if fm.fileExists(atPath: target, isDirectory: &existing), existing.boolValue {
                throw RPCError(code: RPCError.failed, message: "\(host) is a directory on the host")
            }
            let file = try policy.below(target), name = (file.path as NSString).lastPathComponent
            let directory = try HostTree.makeBelow(root: file.root, (file.path as NSString).deletingLastPathComponent)
            defer { close(directory) }
            // Keep the destination intact until every chunk arrives; stage on the same filesystem for rename.
            let staging = ".glov-copy-" + UUID().uuidString
            let fd = openat(directory, staging, O_RDWR | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0o600)
            guard fd >= 0 else { throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO) }
            let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            defer {
                try? handle.close()
                unlinkat(directory, staging, 0)
            }
            var offset = 0
            while true {
                let (part, eof) = try await readChunk(guest, offset: offset)
                try handle.write(contentsOf: part)
                offset += part.count
                if eof { break }
            }
            try handle.close()
            _ = try policy.resolve(host)
            guard renameat(directory, staging, directory, name) == 0 else { throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO) }
            summary.files += 1
            summary.bytes += offset
        }

        func fetchTree(_ guest: String, _ host: String, depth: Int) async throws {
            guard depth <= Self.maxDepth else { throw RPCError(code: RPCError.failed, message: "directory tree deeper than \(Self.maxDepth) levels at \(guest)") }
            let folder = try policy.below(try policy.resolve(host))
            close(try HostTree.makeBelow(root: folder.root, folder.path))
            for entry in try await client.fileList(guest) {
                let name = entry.name
                // The names come from the guest: one that is a path would write outside the destination.
                // By bytes: a letter with an accent after the slash is another Character.
                guard !name.isEmpty, name != ".", name != "..", !name.utf8.contains(where: { "/\\:\0".utf8.contains($0) }), !entry.other else {
                    summary.skipped.append(guest + ": " + String(reflecting: name))
                    continue
                }
                if entry.isDir {
                    try await fetchTree(await join(guest, name), host + "/" + name, depth: depth + 1)
                } else {
                    try await fetch(await join(guest, name), host + "/" + name)
                }
            }
        }

        if source.isDir {
            try await fetchTree(p.guestPath, dest, depth: 0)
        } else {
            var isDir = ObjCBool(false)
            if fm.fileExists(atPath: dest, isDirectory: &isDir), isDir.boolValue {
                dest += "/" + (p.guestPath.split(whereSeparator: { "/\\".contains($0) }).last.map(String.init) ?? "file")
            }
            try await fetch(p.guestPath, dest)
        }
        return summary
    }
}
