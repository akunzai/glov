import Foundation
import Synchronization

private let recordEncoder: JSONEncoder = {
    let e = JSONEncoder()
    e.outputFormatting = .sortedKeys
    return e
}()

/// Records kept as JSON lines in a file, which is renamed to `<path>.1` (replacing it) past `cap`.
public final class RecordLog<Record: Codable & Sendable>: Sendable {
    public let path: String
    let cap: Int
    private let lock = Mutex(())

    public init(path: String, cap: Int = 1 << 20) {
        self.path = path
        self.cap = cap
    }

    /// Appends one line. A failure to write is dropped: the daemon log has the same line.
    public func append(_ record: Record) {
        guard var data = try? recordEncoder.encode(record) else { return }
        data.append(0x0a)
        lock.withLock { _ in
            var st = stat()
            if stat(path, &st) == 0, Int(st.st_size) >= cap { _ = rename(path, path + ".1") }
            let fd = open(path, O_WRONLY | O_CREAT | O_APPEND | O_CLOEXEC, 0o600)
            guard fd >= 0 else { return }
            defer { close(fd) }
            // O_APPEND puts each write at the end; a short one is finished, so lines never interleave.
            var offset = 0
            while offset < data.count {
                let n = data.withUnsafeBytes { write(fd, $0.baseAddress!.advanced(by: offset), data.count - offset) }
                if n < 0 && errno == EINTR { continue }
                guard n > 0 else { return }
                offset += n
            }
        }
    }

    public struct Page: Sendable {
        public var records: [Record]
        /// Pass it back to read only what comes after.
        public var cursor: String
    }

    /// Records after `cursor` (all of them), or without one the last `limit`, of those `keep` takes.
    /// The cursor names the file and offset read up to, so it survives one rotation.
    public static func read(path: String, cursor: String?, limit: Int, keep: (Record) -> Bool = { _ in true }) -> Page {
        var records: [Record] = []
        let current: Chunk
        if let cursor, let (inode, offset) = parse(cursor) {
            let same = lines(path, from: offset, ifInode: inode)
            if same.inode == inode {
                current = same
            } else {
                // Rotated since: finish the file the cursor was in, then read the new one from its start.
                records = lines(path + ".1", from: offset, ifInode: inode).records
                current = lines(path, from: 0)
            }
        } else {
            records = lines(path + ".1", from: 0).records
            current = lines(path, from: 0)
        }
        records += current.records
        records = records.filter(keep)
        if cursor == nil { records = Array(records.suffix(limit)) }
        return Page(records: records, cursor: "\(current.inode):\(current.end)")
    }

    struct Chunk {
        var records: [Record] = []
        /// Of the file actually read (0: none), so a rotation during the read cannot pair it with another file's offset.
        var inode: UInt64 = 0
        var end = 0
    }

    private static func parse(_ cursor: String) -> (UInt64, Int)? {
        let parts = cursor.split(separator: ":")
        guard parts.count == 2, let inode = UInt64(parts[0]), let offset = Int(parts[1]), offset >= 0 else { return nil }
        return (inode, offset)
    }

    /// The complete lines from `offset` on, and the offset after the last one (a line still being written waits). With
    /// `ifInode`, only when the open file is that one (else just its inode, offset 0, nothing read).
    private static func lines(_ path: String, from offset: Int, ifInode: UInt64? = nil) -> Chunk {
        guard let h = FileHandle(forReadingAtPath: path) else { return Chunk() }
        defer { try? h.close() }
        var st = stat()
        guard fstat(h.fileDescriptor, &st) == 0 else { return Chunk() }
        var chunk = Chunk(inode: st.st_ino, end: offset)
        guard ifInode.map({ $0 == st.st_ino }) ?? true, Int(st.st_size) >= offset else { chunk.end = 0; return chunk }
        guard (try? h.seek(toOffset: UInt64(offset))) != nil, let data = try? h.readToEnd(), let last = data.lastIndex(of: 0x0a) else { return chunk }
        let complete = data[data.startIndex...last]
        chunk.records = complete.split(separator: 0x0a).compactMap { try? JSONDecoder().decode(Record.self, from: Data($0)) }
        chunk.end = offset + complete.count
        return chunk
    }
}
