import Foundation
import GlovCore
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI

/// The typed Guest Service client against `FakeGuestService`, over a real channel.
struct GuestServiceClientTests {
    private func client(_ f: GuestServiceFixture) async throws -> GuestServiceClient {
        let service = try #require(await f.dispatcher.guestServiceForTesting("win11"))
        return GuestServiceClient(vm: "win11", channel: await service.channel)
    }

    @Test(.timeLimit(.minutes(1)))
    func filesRoundTripThroughTypedCalls() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let guest = try await client(f)
        f.fake.dirs = ["C:\\work"]

        try await guest.fileWrite("C:\\work\\a.txt", offset: 0, data: Data("hello ".utf8), truncate: true, mkdirs: true)
        try await guest.fileWrite("C:\\work\\a.txt", offset: 6, data: Data("world".utf8))
        let sent = f.fake.requests("file.write")
        #expect(sent[0]["truncate"] == .bool(true) && sent[0]["mkdirs"] == .bool(true))
        #expect(sent[1]["truncate"] == nil && sent[1]["mkdirs"] == nil && sent[1]["offset"] == .int(6))

        #expect(try await guest.fileStat("C:\\work\\a.txt") == .init(exists: true, isDir: false, size: 11))
        #expect(try await guest.fileStat("C:\\work").isDir)
        let chunk = try await guest.fileRead("C:\\work\\a.txt", offset: 6, length: 100)
        #expect(chunk == .init(data: Data("world".utf8), eof: true))
        let entries = try await guest.fileList("C:\\work")
        #expect(entries == [.init(name: "a.txt", isDir: false)])
        f.fake.files = Dictionary(uniqueKeysWithValues: (0..<1201).map { ("C:\\work\\\($0)", Data()) })
        #expect(Set(try await guest.fileList("C:\\work").map(\.name)).count == 1201)
    }

    @Test(.timeLimit(.minutes(1)))
    func aMissingPathIsNotAnError() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let stat = try await client(f).fileStat("C:\\nothing")
        #expect(!stat.exists && !stat.isDir && stat.size == 0)
    }

    @Test(.timeLimit(.minutes(1)))
    func aGuestErrorKeepsItsCode() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let guest = try await client(f)
        f.fake.files = ["C:\\x": Data("data".utf8)]
        f.fake.failedFileReadOffset = 0
        await #expect(throws: GuestServiceError.remote(code: GuestErrorCode.permission, message: "read denied")) {
            _ = try await guest.fileRead("C:\\x", offset: 0, length: 4)
        }
        f.fake.failedFileReadOffset = nil
        await #expect(throws: GuestServiceError.remote(code: GuestErrorCode.notFound, message: "not found")) {
            _ = try await guest.fileRead("C:\\missing", offset: 0, length: 4)
        }
    }

    @Test
    func theGuestErrorCodesMatchTheGuestServiceSource() throws {
        let codes: [Int] = [GuestErrorCode.os, GuestErrorCode.notFound, GuestErrorCode.permission, GuestErrorCode.noUser]
        #expect(codes == [1, 2, 3, 4])
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let source = try String(contentsOf: root.appendingPathComponent("guest/proto/errors.go"), encoding: .utf8)
        for (name, code) in [("CodeOS", 1), ("CodeNotFound", 2), ("CodePermission", 3), ("CodeNoUser", 4)] {
            #expect(source.contains(try Regex("\\b\(name)\\s*=\\s*\(code)\\b")), "\(name) = \(code)")
        }
    }

    @Test(.timeLimit(.minutes(1)))
    func processesStartReceiveInputAndAreKilled() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let guest = try await client(f)
        f.fake.script = { _ in [.hold] }

        let pid = try await guest.execStart(.init(argv: ["cat"], stdin: true, cwd: "C:\\", env: ["A": "b"], as: "system")).pid
        let started = try #require(f.fake.requests("exec.start").first)
        #expect(started["argv"] == ["cat"] && started["stdin"] == .bool(true) && started["cwd"] == "C:\\")
        #expect(started["env"] == ["A": "b"] && started["as"] == "system")

        try await guest.execStdin(pid: pid, data: Data("in".utf8), eof: true)
        #expect(f.fake.stdin(pid) == Data("in".utf8))
        try await guest.execKill(pid: pid)
        #expect(f.fake.requests("exec.kill").first?["pid"] == .int(pid))

        _ = try await guest.execStart(.init(argv: ["true"], stdin: false))
        let plain = try #require(f.fake.requests("exec.start").last)
        #expect(plain["cwd"] == nil && plain["env"] == nil && plain["as"] == nil)
    }

    @Test(.timeLimit(.minutes(1)))
    func displayStatsAndSecretsDecode() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let guest = try await client(f)

        let size = try await guest.displaySet(width: 2560, height: 1440)
        #expect(size.width == 1920 && size.height == 1080)
        let stats = try await guest.guestStats()
        let expected = try FakeGuestService.stats.decode(Results.GuestStats.self)
        #expect(stats == expected)

        f.fake.os = "linux"
        try await guest.secretsSync(owner: "dev", secrets: [(name: "TOKEN", value: "s3cret")])
        let sent = try #require(f.fake.requests("secrets.sync").first)
        #expect(sent["owner"] == "dev")
        #expect(sent["secrets"]?.arrayValue?.first?["name"] == "TOKEN")
        #expect(sent["secrets"]?.arrayValue?.first?["data"] == .string(Data("s3cret".utf8).base64EncodedString()))
    }

    @Test(.timeLimit(.minutes(1)))
    func aGuestServiceWithoutTheMethodIsTooOldInOneWording() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let guest = try await client(f)
        f.fake.supportsDisplay = false
        f.fake.supportsStats = false
        f.fake.supportsSync = false

        func message(_ body: () async throws -> Void) async -> String {
            do { try await body(); return "no error" } catch let e as GuestServiceTooOld { return e.description } catch { return "other: \(error)" }
        }
        let tail = ": glov vm guest update win11"
        let sync = "the Guest Service in VM win11 is too old for share sync" + tail
        #expect(await message { _ = try await guest.displaySet(width: 1, height: 1) } == "the Guest Service in VM win11 is too old for setting the screen size" + tail)
        #expect(await message { _ = try await guest.guestStats() } == "the Guest Service in VM win11 is too old for guest stats" + tail)
        #expect(await message { _ = try await guest.syncStatus(share: "s") } == sync)
        #expect(await message { try await guest.syncCancel(share: "s") } == sync)
        #expect(await message { _ = try await guest.syncApply(share: "s", root: "C:\\s", ops: [], commit: true) } == sync)
        let manifest = GuestServiceClient.SyncManifest(id: "s", root: "C:\\s", subdir: "", verify: false, exclude: [], offset: 0)
        #expect(await message { _ = try await guest.syncManifest(manifest, timeout: .seconds(5)) } == sync)
    }

    @Test(.timeLimit(.minutes(1)))
    func syncCallsCarryTheirParametersAndDecodeTheirReplies() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let guest = try await client(f)
        f.fake.syncStatus = ["busy": true, "phase": "listing", "path": "C:\\s\\x", "files": 3, "bytes": 9, "seconds": .double(1.5)]

        let status = try await guest.syncStatus(share: "s")
        #expect(status == .init(busy: true, phase: "listing", path: "C:\\s\\x", files: 3, bytes: 9, seconds: 1.5))

        let hash = FakeGuestService.sha(Data("abc".utf8))
        let failures = try await guest.syncApply(
            share: "s", root: "C:\\s",
            ops: [.mkdir(""), .write("a.txt", offset: 0, data: Data("abc".utf8), end: true, hash: hash)], commit: true)
        #expect(failures.isEmpty)
        let sent = try #require(f.fake.requests("sync.apply").first)
        #expect(sent["commit"] == .bool(true) && sent["root"] == "C:\\s")
        let ops = try #require(sent["ops"]?.arrayValue)
        #expect(ops[0] == ["op": "mkdir", "path": ""])
        #expect(ops[1]["data"] == .string(Data("abc".utf8).base64EncodedString()) && ops[1]["end"] == .bool(true) && ops[1]["hash"] == .string(hash))

        let manifest = GuestServiceClient.SyncManifest(id: "s", root: "C:\\s", subdir: "", verify: false, exclude: [], offset: 0)
        let page = try await guest.syncManifest(manifest, timeout: .seconds(10))
        #expect(page.entries.map(\.path) == ["a.txt"] && page.entries[0].size == 3 && page.total == 1)
    }

    @Test(.timeLimit(.minutes(1)))
    func aReplyWithoutItsFieldsIsAProtocolError() async throws {
        let f = try await GuestServiceFixture()
        defer { f.cleanup() }
        let guest = GuestServiceClient(vm: "win11") { _, _, _, _ in ["pid": "not a number"] }
        do {
            _ = try await guest.execStart(.init(argv: ["x"], stdin: false))
            Issue.record("expected an error")
        } catch GuestServiceError.protocolViolation(let m) {
            #expect(m.hasPrefix("exec.start answered with an unexpected reply"), "\(m)")
        }
    }
}

extension JSONValue {
    fileprivate var arrayValue: [JSONValue]? { if case .array(let a) = self { a } else { nil } }
}
