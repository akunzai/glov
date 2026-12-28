import CoreGraphics
import Foundation
import ImageIO
import Testing

@testable import GlovCore

@Suite struct PointerFeedTests {
    static func call(_ member: String, _ signature: String, _ ints: [Int32], bytes: [UInt8] = []) -> DBus.Message {
        var body = DBus.Writer()
        for i in ints { body.append(UInt32(bitPattern: i)) }
        return DBus.Message(type: 1, serial: 1, noReply: false, member: member, signature: signature, body: body.bytes + bytes)
    }

    /// A 2x1 pointer: an opaque red pixel, then a transparent one.
    static let pixels: [UInt8] = [0, 0, 255, 255, 0, 0, 0, 0]
    static let define = call("CursorDefine", "iiiiay", [2, 1, 1, 0, 8], bytes: pixels)

    @Test func aPointerShowsWithAShapeAndAPlace() {
        var s = PointerState()
        #expect(!s.told && s.visible == nil)
        s.take(Self.call("MouseSet", "iii", [5, 6, 1]))
        #expect(s.told && s.visible == nil, "no shape yet")
        s.take(Self.define)
        #expect(s.visible == GuestPointer(x: 5, y: 6, hotX: 1, hotY: 0, width: 2, height: 1, pixels: Data(Self.pixels)))
        s.take(Self.call("MouseSet", "iii", [-1, 9, 1]))
        #expect(s.visible?.x == -1 && s.visible?.y == 9)
        s.take(Self.call("MouseSet", "iii", [0, 0, 1]))
        #expect(s.visible == nil, "where viogpudo parks a hidden pointer")
        s.take(Self.call("MouseSet", "iii", [5, 6, 0]))
        #expect(s.visible == nil)
    }

    @Test func aBrokenShapeIsIgnored() {
        var s = PointerState()
        s.take(Self.call("MouseSet", "iii", [5, 6, 1]))
        for bad in [
            Self.call("CursorDefine", "iiiiay", [2, 1, 0, 0, 8], bytes: [1, 2, 3]), Self.call("CursorDefine", "iiiiay", [2, 2, 0, 0, 8], bytes: Self.pixels),
            Self.call("CursorDefine", "iiiiay", [-2, -1, 0, 0, 8], bytes: Self.pixels), Self.call("CursorDefine", "iiiiay", [2]),
            Self.call("MouseSet", "iii", [7]),
        ] { s.take(bad) }
        #expect(s.visible == nil)
    }

    struct Screen: ScreenDevice {
        var shown: GuestPointer?
        func capture() async throws -> CGImage {
            let ctx = CGContext(
                data: nil, width: 8, height: 4, bitsPerComponent: 8, bytesPerRow: 0, space: CGColorSpace(name: CGColorSpace.sRGB)!,
                bitmapInfo: CGImageAlphaInfo.noneSkipLast.rawValue)!
            ctx.setFillColor(red: 0, green: 0, blue: 1, alpha: 1)
            ctx.fill(CGRect(x: 0, y: 0, width: 8, height: 4))
            return ctx.makeImage()!
        }
        func pointer() async -> GuestPointer? { shown }
        func move(x: Int, y: Int, frame: PixelSize) async throws {}
        func button(_ name: String, down: Bool) async throws {}
        func keys(_ qcodes: [String]) async throws {}
    }

    /// The pixels of a PNG as RGB rows from the top.
    static func rgb(_ png: Data) throws -> [[[UInt8]]] {
        let source = try #require(CGImageSourceCreateWithData(png as CFData, nil))
        let image = try #require(CGImageSourceCreateImageAtIndex(source, 0, nil))
        let (w, h) = (image.width, image.height)
        var data = [UInt8](repeating: 0, count: w * h * 4)
        data.withUnsafeMutableBytes {
            CGContext(
                data: $0.baseAddress, width: w, height: h, bitsPerComponent: 8, bytesPerRow: w * 4, space: CGColorSpace(name: CGColorSpace.sRGB)!,
                bitmapInfo: CGImageAlphaInfo.noneSkipLast.rawValue)!.draw(image, in: CGRect(x: 0, y: 0, width: w, height: h))
        }
        return (0..<h).map { y in (0..<w).map { x in Array(data[(y * w + x) * 4..<(y * w + x) * 4 + 3]) } }
    }

    @Test func aScreenshotHasThePointerUnlessItIsAskedForApart() async throws {
        let pointer = GuestPointer(x: 3, y: 1, hotX: 1, hotY: 0, width: 2, height: 1, pixels: Data(Self.pixels))
        let console = Console(device: Screen(shown: pointer), maxWidth: 1280)
        let red: [UInt8] = [255, 0, 0], blue: [UInt8] = [0, 0, 255]

        let drawn = try await console.screenshot()
        #expect(drawn.pointer == nil)
        let rows = try Self.rgb(drawn.png)
        #expect(rows[1] == [blue, blue, blue, red, blue, blue, blue, blue])
        #expect([rows[0], rows[2], rows[3]].allSatisfy { $0.allSatisfy { $0 == blue } })

        let apart = try await console.screenshot(separatePointer: true)
        #expect(apart.pointer == pointer)
        #expect(try Self.rgb(apart.png).joined().allSatisfy { $0 == blue })
        #expect(try Self.rgb(pointer.png())[0][0] == red)

        let none = try await Console(device: Screen(shown: nil), maxWidth: 1280).screenshot(separatePointer: true)
        #expect(none.pointer == nil)
    }

    /// QEMU's side: authenticates the feed, then sends `calls` and reads each answer.
    static func qemu(_ fd: Int32, _ calls: [(DBus.Message, passing: Int32?)]) -> [DBus.Message] {
        var line: [UInt8] = []
        func readUntil(_ suffix: String) {
            var b: UInt8 = 0
            while !String(decoding: line, as: UTF8.self).hasSuffix(suffix), read(fd, &b, 1) == 1 { line.append(b) }
        }
        readUntil("\r\n")
        _ = UnixSocket.write(fd: fd, Data("OK 0123456789abcdef\r\n".utf8))
        readUntil("NEGOTIATE_UNIX_FD\r\n")
        _ = UnixSocket.write(fd: fd, Data("AGREE_UNIX_FD\r\n".utf8))
        readUntil("BEGIN\r\n")
        return calls.compactMap { call, passing in
            var fields = DBus.Writer(offset: 16)
            fields.align(8); fields.bytes.append(3); fields.signature("s"); fields.string(call.member ?? "")
            fields.align(8); fields.bytes.append(8); fields.signature("g"); fields.signature(call.signature)
            var m = DBus.Writer()
            m.bytes += [UInt8(ascii: "l"), 1, 0, 1]
            m.append(UInt32(call.body.count)); m.append(UInt32(42)); m.append(UInt32(fields.bytes.count))
            m.bytes += fields.bytes
            m.align(8)
            let data = Data(m.bytes + call.body)
            if let passing {
                _ = UnixSocket.sendFirstByte(fd: fd, data, passing: passing)
                _ = UnixSocket.write(fd: fd, data.dropFirst())
            } else {
                _ = UnixSocket.write(fd: fd, data)
            }
            var header = [UInt8](repeating: 0, count: 16)
            guard header.withUnsafeMutableBytes({ recv(fd, $0.baseAddress, 16, MSG_WAITALL) }) == 16, let length = try? DBus.messageLength(header: header) else { return nil }
            var rest = [UInt8](repeating: 0, count: length - 16)
            _ = rest.withUnsafeMutableBytes { recv(fd, $0.baseAddress, $0.count, MSG_WAITALL) }
            return try? DBus.message(header + rest)
        }
    }

    @Test(.timeLimit(.minutes(1))) func aFeedAnswersEveryCallAndKeepsNoDescriptor() async throws {
        var pair: [Int32] = [-1, -1], passed: [Int32] = [-1, -1]
        #expect(socketpair(AF_UNIX, SOCK_STREAM, 0, &pair) == 0 && pipe(&passed) == 0)
        let (mine, theirs, readEnd, writeEnd) = (pair[0], pair[1], passed[0], passed[1])
        defer { close(theirs); close(readEnd) }
        let feed = PointerFeed(fd: mine, idle: .seconds(600))  // never, however slow the machine
        let answers = Thread.detach {
            let r = Self.qemu(theirs, [
                (Self.call("GetAll", "s", [0], bytes: [0]), nil), (Self.call("ScanoutMap", "huuuuu", [0, 0, 1, 1, 4, 0]), writeEnd),
                (Self.define, nil), (Self.call("MouseSet", "iii", [5, 6, 1]), nil),
            ])
            close(writeEnd)
            return r
        }
        await feed.ready(limit: .seconds(20))
        #expect(feed.pointer()?.visible?.x == 5)
        let got = await answers.value
        #expect(got.count == 4 && got.allSatisfy { $0.type == 2 && $0.replySerial == 42 })
        #expect(got.first?.signature == "a{sv}" && got.dropFirst().allSatisfy { $0.body.isEmpty })
        // Every copy of the write end is closed, so the pipe is at its end.
        var p = pollfd(fd: readEnd, events: Int16(POLLIN), revents: 0)
        #expect(poll(&p, 1, 5000) == 1 && p.revents & Int16(POLLHUP) != 0, "the descriptor QEMU passed is still open here")
        feed.end()
    }

    @Test(.timeLimit(.minutes(1))) func anUnusedFeedClosesItsConnection() async throws {
        var pair: [Int32] = [-1, -1]
        #expect(socketpair(AF_UNIX, SOCK_STREAM, 0, &pair) == 0)
        let (mine, theirs) = (pair[0], pair[1])
        defer { close(theirs) }
        let feed = PointerFeed(fd: mine, idle: .zero)
        let ended = await Thread.detach {
            _ = Self.qemu(theirs, [])
            var b: UInt8 = 0
            return read(theirs, &b, 1) == 0
        }.value
        #expect(ended)
        while feed.pointer() != nil { try await Task.sleep(for: .milliseconds(5)) }
    }

    @Test func onlyAPatchedGlovQEMUSendsPointerImages() {
        func sends(_ p: String) -> Bool { VirtualMachine.sendsPointerImage(qemu: p) }
        #expect(sends("/nowhere/Cellar/glov-qemu/11.1.3_2/bin/qemu-system-aarch64"))
        #expect(sends("/nowhere/Cellar/glov-qemu/11.1.3_10/bin/qemu-system-aarch64"))
        #expect(sends("/nowhere/Cellar/glov-qemu/11.2.0/bin/qemu-system-aarch64"))
        #expect(!sends("/nowhere/Cellar/glov-qemu/11.1.3_1/bin/qemu-system-aarch64"))
        #expect(!sends("/nowhere/Cellar/glov-qemu/11.1.3/bin/qemu-system-aarch64"))
        #expect(!sends("/nowhere/Cellar/qemu/12.0.0/bin/qemu-system-aarch64"))
        #expect(!sends("/usr/local/bin/qemu-system-aarch64"))
    }
}
