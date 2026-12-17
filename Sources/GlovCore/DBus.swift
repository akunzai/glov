import Foundation

/// The little of the D-Bus wire protocol glovd needs to call QEMU's display over a peer-to-peer connection: method calls
/// with basic arguments, and their replies. https://dbus.freedesktop.org/doc/dbus-specification.html#message-protocol
public enum DBus {
    /// A basic argument of a method call.
    public enum Argument: Sendable, Equatable {
        case uint16(UInt16), int32(Int32), uint32(UInt32), string(String)

        var signature: Character {
            switch self {
            case .uint16: "q"
            case .int32: "i"
            case .uint32: "u"
            case .string: "s"
            }
        }
    }

    public struct Reply: Sendable, Equatable {
        public var replySerial: UInt32?
        /// Set on an error reply, with the error's message when it carries one.
        public var errorName: String?
        public var errorMessage: String?
    }

    public struct Failure: Error, Equatable, CustomStringConvertible {
        public var description: String
        public init(_ description: String) { self.description = description }
    }

    /// A METHOD_CALL message, little-endian. No reply is wanted only when the flag says so; this always wants one.
    public static func methodCall(serial: UInt32, path: String, interface: String, member: String, arguments: [Argument]) -> [UInt8] {
        var body = Writer()
        for a in arguments {
            switch a {
            case .uint16(let v): body.align(2); body.append(v)
            case .int32(let v): body.align(4); body.append(UInt32(bitPattern: v))
            case .uint32(let v): body.align(4); body.append(v)
            case .string(let v): body.string(v)
            }
        }
        var fields = Writer(offset: 16)
        func field(_ code: UInt8, _ type: Character, _ value: String) {
            fields.align(8)
            fields.bytes.append(code)
            fields.signature(String(type))
            if type == "g" { fields.signature(value) } else { fields.string(value) }
        }
        field(1, "o", path)
        field(2, "s", interface)
        field(3, "s", member)
        if !arguments.isEmpty { field(8, "g", String(arguments.map(\.signature))) }

        var m = Writer()
        m.bytes += [UInt8(ascii: "l"), 1, 0, 1]
        m.append(UInt32(body.bytes.count))
        m.append(serial)
        m.append(UInt32(fields.bytes.count))
        m.bytes += fields.bytes
        m.align(8)
        return m.bytes + body.bytes
    }

    /// The length of a whole message from its first 16 bytes.
    public static func messageLength(header: [UInt8]) throws -> Int {
        guard header.count >= 16, header[0] == UInt8(ascii: "l") else { throw Failure("not a little-endian D-Bus message") }
        let body = Int(u32(header, 4)), fields = Int(u32(header, 12))
        guard body < 1 << 26, fields < 1 << 26 else { throw Failure("D-Bus message too large") }
        return (16 + fields + 7) / 8 * 8 + body
    }

    /// The reply fields of a whole message; nil for one that is not a reply (a signal, or a call to us).
    public static func reply(_ m: [UInt8]) throws -> Reply? {
        guard m.count >= 16 else { throw Failure("short D-Bus message") }
        let type = m[1]
        guard type == 2 || type == 3 else { return nil }
        let fieldsEnd = 16 + Int(u32(m, 12)), bodyStart = (fieldsEnd + 7) / 8 * 8
        guard bodyStart <= m.count else { throw Failure("short D-Bus message") }
        var r = Reply()
        var bodySignature = ""
        var i = 16
        func string(_ at: inout Int) throws -> String {
            at = (at + 3) / 4 * 4
            guard at + 4 <= fieldsEnd else { throw Failure("bad D-Bus header") }
            let n = Int(u32(m, at)), start = at + 4
            guard start + n < m.count else { throw Failure("bad D-Bus header") }
            at = start + n + 1
            return String(decoding: m[start..<start + n], as: UTF8.self)
        }
        while i < fieldsEnd {
            i = (i + 7) / 8 * 8
            guard i + 2 < fieldsEnd else { break }
            let code = m[i], sigLength = Int(m[i + 1])
            guard i + 3 + sigLength <= fieldsEnd else { throw Failure("bad D-Bus header") }
            let type = String(decoding: m[(i + 2)..<(i + 2 + sigLength)], as: UTF8.self)
            i += 3 + sigLength
            switch type {
            case "u":
                i = (i + 3) / 4 * 4
                guard i + 4 <= fieldsEnd else { throw Failure("bad D-Bus header") }
                if code == 5 { r.replySerial = u32(m, i) }
                i += 4
            case "s", "o":
                let s = try string(&i)
                if code == 4 { r.errorName = s }
            case "g":
                guard i < fieldsEnd else { throw Failure("bad D-Bus header") }
                let n = Int(m[i])
                guard i + 1 + n < m.count else { throw Failure("bad D-Bus header") }
                if code == 8 { bodySignature = String(decoding: m[(i + 1)..<(i + 1 + n)], as: UTF8.self) }
                i += n + 2
            default:
                throw Failure("unexpected D-Bus header field type \(type)")
            }
        }
        if r.errorName != nil, bodySignature.hasPrefix("s"), bodyStart + 4 <= m.count {
            let n = Int(u32(m, bodyStart))
            if bodyStart + 4 + n <= m.count { r.errorMessage = String(decoding: m[(bodyStart + 4)..<(bodyStart + 4 + n)], as: UTF8.self) }
        }
        return r
    }

    static func u32(_ b: [UInt8], _ at: Int) -> UInt32 {
        UInt32(b[at]) | UInt32(b[at + 1]) << 8 | UInt32(b[at + 2]) << 16 | UInt32(b[at + 3]) << 24
    }

    struct Writer {
        var bytes: [UInt8] = []
        /// Where `bytes` starts in the message, for alignment.
        var offset = 0
        mutating func align(_ n: Int) { while (offset + bytes.count) % n != 0 { bytes.append(0) } }
        mutating func append(_ v: UInt16) { bytes += [UInt8(v & 0xff), UInt8(v >> 8)] }
        mutating func append(_ v: UInt32) { bytes += (0..<4).map { UInt8((v >> (8 * $0)) & 0xff) } }
        mutating func string(_ s: String) {
            align(4)
            let utf8 = Array(s.utf8)
            append(UInt32(utf8.count))
            bytes += utf8 + [0]
        }
        mutating func signature(_ s: String) {
            let utf8 = Array(s.utf8)
            bytes.append(UInt8(utf8.count))
            bytes += utf8 + [0]
        }
    }
}

/// One peer-to-peer D-Bus connection over a connected socket, such as the one QEMU's `-display dbus,p2p=yes` takes
/// through QMP `add_client`. Calls are serial and blocking: use it through `Blocking.run`.
public final class DBusPeer: @unchecked Sendable {
    private let fd: Int32
    private let lock = NSLock()
    private var serial: UInt32 = 0
    private var closed = false
    private let timeout: Duration

    /// Takes over `fd`, and authenticates as this user (EXTERNAL), as a peer-to-peer server expects.
    @available(*, noasync, message: "blocks on the socket; run it through Blocking.run")
    public init(fd: Int32, timeout: Duration = .seconds(5)) throws {
        self.fd = fd
        self.timeout = timeout
        var on: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &on, socklen_t(MemoryLayout<Int32>.size))
        let uid = String(getuid()).utf8.map { String(format: "%02x", $0) }.joined()
        do {
            try write([0] + Array("AUTH EXTERNAL \(uid)\r\n".utf8))
            let answer = try readLine()
            guard answer.hasPrefix("OK ") else { throw DBus.Failure("D-Bus authentication refused: \(answer)") }
            try write(Array("BEGIN\r\n".utf8))
        } catch {
            Foundation.close(fd)
            closed = true
            throw error
        }
    }

    deinit { close() }

    public func close() {
        lock.withLock {
            if !closed { closed = true; Foundation.close(fd) }
        }
    }

    /// Calls `member` and waits for its reply, skipping any signal on the way; throws on an error reply.
    @available(*, noasync, message: "blocks on the socket; run it through Blocking.run")
    public func call(path: String, interface: String, member: String, arguments: [DBus.Argument]) throws {
        try lock.withLock {
            guard !closed else { throw DBus.Failure("D-Bus connection closed") }
            serial += 1
            let mine = serial
            try write(DBus.methodCall(serial: mine, path: path, interface: interface, member: member, arguments: arguments))
            while true {
                var header = try receive(16)
                header += try receive(DBus.messageLength(header: header) - 16)
                guard let reply = try DBus.reply(header), reply.replySerial == mine else { continue }
                if let name = reply.errorName { throw DBus.Failure("\(member): \(name)" + (reply.errorMessage.map { ": \($0)" } ?? "")) }
                return
            }
        }
    }

    private func write(_ bytes: [UInt8]) throws {
        guard UnixSocket.write(fd: fd, Data(bytes)) else { throw DBus.Failure("D-Bus write failed: \(String(cString: strerror(errno)))") }
    }

    private func receive(_ count: Int) throws -> [UInt8] {
        var out = [UInt8](repeating: 0, count: count)
        var got = 0
        while got < count {
            let n = out.withUnsafeMutableBytes { UnixSocket.readWhenReadable(fd, UnsafeMutableRawBufferPointer(rebasing: $0[got...]), timeout: timeout) }
            if n < 0 && errno == EINTR { continue }
            if n < 0 && errno == EAGAIN { throw DBus.Failure("D-Bus peer did not answer within \(timeout)") }
            if n <= 0 { throw DBus.Failure("D-Bus connection closed") }
            got += n
        }
        return out
    }

    /// Reads an authentication line one byte at a time: nothing past its end may be consumed.
    private func readLine() throws -> String {
        var line: [UInt8] = []
        while line.count < 4096 {
            line += try receive(1)
            if line.suffix(2) == [13, 10] { return String(decoding: line.dropLast(2), as: UTF8.self) }
        }
        throw DBus.Failure("D-Bus authentication line too long")
    }
}
