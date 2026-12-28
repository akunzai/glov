import Foundation

/// The little of the D-Bus wire protocol glovd needs to call QEMU's display over a peer-to-peer connection, and to take
/// the calls it makes to a display listener: method calls with basic arguments, and their replies. https://dbus.freedesktop.org/doc/dbus-specification.html#message-protocol
public enum DBus {
    /// A basic argument of a method call.
    public enum Argument: Sendable, Equatable {
        case uint16(UInt16), int32(Int32), uint32(UInt32), string(String)
        /// The file descriptor passed along with the call (one at most).
        case descriptor

        var signature: Character {
            switch self {
            case .uint16: "q"
            case .int32: "i"
            case .uint32: "u"
            case .string: "s"
            case .descriptor: "h"
            }
        }
    }

    /// A message of any type: the header fields glovd uses, and the body as it came.
    public struct Message: Sendable, Equatable {
        /// 1 a method call, 2 its return, 3 an error, 4 a signal.
        public var type: UInt8
        public var serial: UInt32
        /// A call whose sender does not want an answer.
        public var noReply: Bool
        public var replySerial: UInt32?
        public var errorName: String?
        public var member: String?
        public var signature = ""
        public var body: [UInt8]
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
            case .descriptor: body.align(4); body.append(UInt32(0))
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
        if arguments.contains(.descriptor) { fields.number(9, 1) }
        return message(type: 1, serial: serial, fields: fields, body: body)
    }

    /// The return of the call `replySerial`: empty, or with `interfaces` the properties (`a{sv}`) of an object whose
    /// `Interfaces` property lists them.
    static func methodReturn(serial: UInt32, to replySerial: UInt32, interfaces: [String]? = nil) -> [UInt8] {
        var fields = Writer(offset: 16), body = Writer()
        fields.number(5, replySerial)
        if let interfaces {
            fields.align(8)
            fields.bytes.append(8)
            fields.signature("g")
            fields.signature("a{sv}")
            var names = Writer()
            for i in interfaces { names.string(i) }
            var entry = Writer()
            entry.string("Interfaces")
            entry.signature("as")
            entry.align(4)
            entry.append(UInt32(names.bytes.count))
            entry.bytes += names.bytes
            body.append(UInt32(entry.bytes.count))
            body.align(8)
            body.bytes += entry.bytes
        }
        return message(type: 2, serial: serial, fields: fields, body: body)
    }

    private static func message(type: UInt8, serial: UInt32, fields: Writer, body: Writer) -> [UInt8] {
        var m = Writer()
        m.bytes += [UInt8(ascii: "l"), type, 0, 1]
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
    public static func reply(_ bytes: [UInt8]) throws -> Reply? {
        let m = try message(bytes)
        guard m.type == 2 || m.type == 3 else { return nil }
        var r = Reply(replySerial: m.replySerial, errorName: m.errorName)
        if r.errorName != nil, m.signature.hasPrefix("s"), m.body.count >= 4 {
            let n = Int(u32(m.body, 0))
            if 4 + n <= m.body.count { r.errorMessage = String(decoding: m.body[4..<(4 + n)], as: UTF8.self) }
        }
        return r
    }

    /// Reads a whole message.
    public static func message(_ m: [UInt8]) throws -> Message {
        guard m.count >= 16 else { throw Failure("short D-Bus message") }
        let fieldsEnd = 16 + Int(u32(m, 12)), bodyStart = (fieldsEnd + 7) / 8 * 8
        guard bodyStart <= m.count else { throw Failure("short D-Bus message") }
        var r = Message(type: m[1], serial: u32(m, 8), noReply: m[2] & 1 != 0, body: Array(m[bodyStart...]))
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
                if code == 3 { r.member = s }
                if code == 4 { r.errorName = s }
            case "g":
                guard i < fieldsEnd else { throw Failure("bad D-Bus header") }
                let n = Int(m[i])
                guard i + 1 + n < m.count else { throw Failure("bad D-Bus header") }
                if code == 8 { r.signature = String(decoding: m[(i + 1)..<(i + 1 + n)], as: UTF8.self) }
                i += n + 2
            default:
                throw Failure("unexpected D-Bus header field type \(type)")
            }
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
        /// A header field holding a number.
        mutating func number(_ code: UInt8, _ v: UInt32) {
            align(8)
            bytes.append(code)
            signature("u")
            align(4)
            append(v)
        }
    }
}

/// One peer-to-peer D-Bus connection over a connected socket, such as the one QEMU's `-display dbus,p2p=yes` takes
/// through QMP `add_client`. Calls are serial and blocking: use it through `Blocking.run`. It either makes calls (`call`)
/// or takes them (`serve`).
public final class DBusPeer: @unchecked Sendable {
    private let fd: Int32
    private let lock = NSLock()
    private var serial: UInt32 = 0
    private var closed = false
    private let timeout: Duration
    private var passesDescriptors = false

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
            try write(Array("NEGOTIATE_UNIX_FD\r\n".utf8))
            passesDescriptors = try readLine().hasPrefix("AGREE_UNIX_FD")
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

    /// Calls `member` and waits for its reply, skipping any signal on the way; throws on an error reply. `passing` is the
    /// descriptor a `.descriptor` argument stands for; the caller keeps its own.
    @available(*, noasync, message: "blocks on the socket; run it through Blocking.run")
    public func call(path: String, interface: String, member: String, arguments: [DBus.Argument], passing descriptor: Int32? = nil) throws {
        try lock.withLock {
            guard !closed else { throw DBus.Failure("D-Bus connection closed") }
            serial += 1
            let mine = serial
            let message = DBus.methodCall(serial: mine, path: path, interface: interface, member: member, arguments: arguments)
            if let descriptor {
                guard passesDescriptors else { throw DBus.Failure("D-Bus peer takes no file descriptors") }
                guard UnixSocket.sendFirstByte(fd: fd, Data(message), passing: descriptor) else { throw writeFailure() }
                try write(Array(message.dropFirst()))
            } else {
                try write(message)
            }
            while true {
                guard let reply = try DBus.reply(receiveMessage()), reply.replySerial == mine else { continue }
                if let name = reply.errorName { throw DBus.Failure("\(member): \(name)" + (reply.errorMessage.map { ": \($0)" } ?? "")) }
                return
            }
        }
    }

    /// Takes the peer's calls until `done` says so (asked at least once a second) or the connection ends. `handle` gets
    /// each call. Every one is answered with an empty return, and one for properties with `interfaces` as the object's
    /// `Interfaces`: QEMU waits for some answers with its main loop, and so with the guest.
    @available(*, noasync, message: "blocks on the socket; run it on a thread of its own")
    public func serve(interfaces: [String], until done: () -> Bool, _ handle: (DBus.Message) -> Void) throws {
        while !done() {
            var p = pollfd(fd: fd, events: Int16(POLLIN), revents: 0)
            guard poll(&p, 1, 1000) > 0 else { continue }
            let m = try DBus.message(receiveMessage())
            guard m.type == 1 else { continue }
            handle(m)
            guard !m.noReply else { continue }
            serial += 1
            try write(DBus.methodReturn(serial: serial, to: m.serial, interfaces: m.member == "GetAll" ? interfaces : nil))
        }
    }

    private func receiveMessage() throws -> [UInt8] {
        let header = try receive(16)
        return try header + receive(DBus.messageLength(header: header) - 16)
    }

    private func writeFailure() -> DBus.Failure { DBus.Failure("D-Bus write failed: \(String(cString: strerror(errno)))") }

    private func write(_ bytes: [UInt8]) throws {
        guard UnixSocket.write(fd: fd, Data(bytes)) else { throw writeFailure() }
    }

    private func receive(_ count: Int) throws -> [UInt8] {
        var out = [UInt8](repeating: 0, count: count)
        var got = 0
        while got < count {
            let n = out.withUnsafeMutableBytes { UnixSocket.readWhenReadable(fd, UnsafeMutableRawBufferPointer(rebasing: $0[got...]), timeout: timeout, closingDescriptors: true) }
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
