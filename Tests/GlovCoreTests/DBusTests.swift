import Foundation
import Testing

@testable import GlovCore

@Suite struct DBusTests {
    @Test func aMethodCallIsLaidOutAsTheSpecificationSays() {
        let m = DBus.methodCall(serial: 7, path: "/a", interface: "b.C", member: "M", arguments: [.uint16(1), .uint16(2), .int32(-1), .uint32(1512)])
        #expect(Array(m.prefix(4)) == [UInt8(ascii: "l"), 1, 0, 1], "little-endian method call, version 1")
        #expect(DBus.u32(m, 4) == 12, "q q i u: 2 + 2 + 4 + 4 bytes")
        #expect(DBus.u32(m, 8) == 7)
        #expect(m.count % 8 == 4 && (m.count - 12) % 8 == 0, "the body starts 8-aligned")
        let body = Array(m.suffix(12))
        #expect(body == [1, 0, 2, 0, 0xff, 0xff, 0xff, 0xff, 0xe8, 0x05, 0, 0])
        #expect((try? DBus.messageLength(header: Array(m.prefix(16)))) == m.count)
        let text = String(decoding: m, as: UTF8.self)
        #expect(text.contains("/a") && text.contains("b.C") && text.contains("qqiu"))
    }

    @Test func repliesErrorsAndSignalsAreToldApart() throws {
        let ok = try DBus.reply(Self.message(type: 2, replySerial: 3))
        #expect(ok == .init(replySerial: 3))
        let failed = try DBus.reply(Self.message(type: 3, replySerial: 4, error: ("org.freedesktop.DBus.Error.Failed", "no console")))
        #expect(failed == .init(replySerial: 4, errorName: "org.freedesktop.DBus.Error.Failed", errorMessage: "no console"))
        let signal = try DBus.reply(Self.message(type: 4, replySerial: nil))
        #expect(signal == nil)
        #expect(throws: DBus.Failure.self) { try DBus.messageLength(header: [UInt8(ascii: "B")] + [UInt8](repeating: 0, count: 15)) }
    }

    @Test(.timeLimit(.minutes(1))) func aPeerAuthenticatesSkipsSignalsAndReportsErrors() async throws {
        var pair: [Int32] = [-1, -1]
        #expect(socketpair(AF_UNIX, SOCK_STREAM, 0, &pair) == 0)
        let (client, server) = (pair[0], pair[1])
        defer { close(server) }
        let uid = String(getuid()).utf8.map { String(format: "%02x", $0) }.joined()
        let seen = Thread.detach {
            var got: [UInt8] = []
            func readUntil(_ suffix: String) {
                var b: UInt8 = 0
                while !String(decoding: got, as: UTF8.self).hasSuffix(suffix), read(server, &b, 1) == 1 { got.append(b) }
            }
            readUntil("\r\n")
            _ = UnixSocket.write(fd: server, Data("OK 0123456789abcdef\r\n".utf8))
            readUntil("NEGOTIATE_UNIX_FD\r\n")
            _ = UnixSocket.write(fd: server, Data("AGREE_UNIX_FD\r\n".utf8))
            readUntil("BEGIN\r\n")
            for (serial, answer) in [(UInt32(1), [Self.message(type: 4, replySerial: nil), Self.message(type: 2, replySerial: 1)]),
                                     (2, [Self.message(type: 3, replySerial: 2, error: ("org.qemu.Failed", "bad size"))])] {
                var header = [UInt8](repeating: 0, count: 16)
                _ = header.withUnsafeMutableBytes { recv(server, $0.baseAddress, 16, MSG_WAITALL) }
                var rest = [UInt8](repeating: 0, count: (try? DBus.messageLength(header: header)).map { $0 - 16 } ?? 0)
                _ = rest.withUnsafeMutableBytes { recv(server, $0.baseAddress, $0.count, MSG_WAITALL) }
                #expect(DBus.u32(header, 8) == serial)
                for a in answer { _ = UnixSocket.write(fd: server, Data(a)) }
            }
            return String(decoding: got, as: UTF8.self)
        }
        let peer = try await Blocking.run { try DBusPeer(fd: client) }
        try await Blocking.run { try peer.call(path: "/p", interface: "i.I", member: "Ok", arguments: []) }
        await #expect(throws: DBus.Failure("Bad: org.qemu.Failed: bad size")) {
            try await Blocking.run { try peer.call(path: "/p", interface: "i.I", member: "Bad", arguments: [.string("x")]) }
        }
        let auth = await seen.value
        #expect(auth.hasPrefix("\0AUTH EXTERNAL \(uid)\r\n") && auth.hasSuffix("BEGIN\r\n"))
        peer.close()
    }

    @Test func aPassedDescriptorIsCountedInTheHeader() throws {
        let m = try DBus.message(DBus.methodCall(serial: 1, path: "/a", interface: "b.C", member: "RegisterListener", arguments: [.descriptor]))
        #expect(m.member == "RegisterListener" && m.signature == "h" && m.body == [0, 0, 0, 0])
        let raw = DBus.methodCall(serial: 1, path: "/a", interface: "b.C", member: "M", arguments: [.descriptor])
        #expect(raw.indices.dropLast(7).contains { Array(raw[$0..<($0 + 8)]) == [9, 1, UInt8(ascii: "u"), 0, 1, 0, 0, 0] }, "unix_fds = 1")
    }

    @Test func aReturnListsTheInterfacesOfTheObject() throws {
        let m = try DBus.message(DBus.methodReturn(serial: 2, to: 9, interfaces: ["a.B"]))
        #expect(m.type == 2 && m.replySerial == 9 && m.signature == "a{sv}")
        // The array's length, padding to its 8-aligned entry, then "Interfaces": <["a.B"]>.
        #expect(DBus.u32(m.body, 0) == 32 && m.body.count == 40)
        #expect(DBus.u32(m.body, 8) == 10 && String(decoding: m.body[12..<22], as: UTF8.self) == "Interfaces")
        #expect(Array(m.body[23..<27]) == [2, UInt8(ascii: "a"), UInt8(ascii: "s"), 0])
        #expect(DBus.u32(m.body, 28) == 8 && DBus.u32(m.body, 32) == 3 && Array(m.body[36...]) == Array("a.B".utf8) + [0])
        #expect(try DBus.message(DBus.methodReturn(serial: 2, to: 9)).body.isEmpty)
    }

    /// A reply (2), error (3) or signal (4) as a peer would send it.
    static func message(type: UInt8, replySerial: UInt32?, error: (name: String, message: String)? = nil) -> [UInt8] {
        var body = DBus.Writer()
        if let error { body.string(error.message) }
        var fields = DBus.Writer(offset: 16)
        if let replySerial {
            fields.align(8); fields.bytes.append(5); fields.signature("u"); fields.align(4); fields.append(replySerial)
        }
        if let error {
            fields.align(8); fields.bytes.append(4); fields.signature("s"); fields.string(error.name)
            fields.align(8); fields.bytes.append(8); fields.signature("g"); fields.signature("s")
        }
        if type == 4 {
            fields.align(8); fields.bytes.append(1); fields.signature("o"); fields.string("/org/qemu/Display1/Console_0")
        }
        var m = DBus.Writer()
        m.bytes += [UInt8(ascii: "l"), type, 1, 1]
        m.append(UInt32(body.bytes.count)); m.append(UInt32(99)); m.append(UInt32(fields.bytes.count))
        m.bytes += fields.bytes
        m.align(8)
        return m.bytes + body.bytes
    }
}

extension Thread {
    /// Runs `body` on a thread of its own (it blocks), and gives its result to async code.
    static func detach<T: Sendable>(_ body: @escaping @Sendable () -> T) -> Task<T, Never> {
        Task { await withCheckedContinuation { c in Thread.detachNewThread { c.resume(returning: body()) } } }
    }
}
