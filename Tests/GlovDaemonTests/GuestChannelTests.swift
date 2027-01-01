import Foundation
import Testing

@testable import GlovCore

/// Waits until `condition` holds (polling) or fails the test after `seconds`. The deadline is generous on purpose:
/// with one cooperative thread (`LIBDISPATCH_COOPERATIVE_POOL_STRICT`) on a 3-core CI runner, the hundreds of tests
/// starting at once hold back every test's continuations for seconds, and a passing wait never reaches it.
func eventually(_ message: Comment = "condition never held", within seconds: Double = 30, _ condition: () async -> Bool) async {
    let deadline = ContinuousClock.now + .seconds(seconds)
    while !(await condition()) {
        if ContinuousClock.now > deadline { Issue.record(message); return }
        try? await Task.sleep(for: .milliseconds(10))
    }
}

private func channel(_ path: String) -> GuestChannel {
    GuestChannel(socketPath: path, retryInterval: .milliseconds(20), probeInterval: .milliseconds(100))
}

@Suite struct GuestChannelTests {
    @Test func framesAreBigEndianLengthPlusPayload() {
        #expect(GuestFraming.encode(Data("{}".utf8)) == Data([0, 0, 0, 2, 0x7b, 0x7d]))
    }

    @Test func connectsWhenTheGuestServiceAnnouncesItself() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let fake = try FakeGuestService(socketPath: dir + "/guest.sock")
        defer { fake.stop() }
        let c = channel(fake.path)
        await c.start()
        defer { Task { await c.stop() } }
        await eventually { await c.isReady }
        #expect(await c.info?.bootId == "boot-1")
        #expect(await c.info?.os == "windows")
        // guest.ready is followed by an guest.info call before the session counts.
        #expect(fake.requests("guest.info").count >= 1)
    }

    @Test func retriesUntilTheSocketExistsAndProbesAGuestServiceThatAlreadyRanBeforeTheHostConnected() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let c = channel(dir + "/guest.sock")
        await c.start()
        defer { Task { await c.stop() } }
        try await Task.sleep(for: .milliseconds(150))
        #expect(await c.isReady == false)
        let fake = try FakeGuestService(socketPath: dir + "/guest.sock")
        fake.sendReadyOnConnect = false  // the Guest Service opened the port long ago and says nothing new
        defer { fake.stop() }
        await eventually { await c.isReady }
    }

    @Test func aSenderFasterThanItsReaderWaits() async throws {
        var fds: [Int32] = [0, 0]
        #expect(socketpair(AF_UNIX, SOCK_STREAM, 0, &fds) == 0)
        let (ours, theirs) = (fds[0], fds[1])
        defer { close(ours) }
        let frames = GuestFraming.frames(fd: theirs, backlog: 256 << 10, onEnd: { close(theirs) })
        _ = fcntl(ours, F_SETFL, O_NONBLOCK)
        let frame = [UInt8](GuestFraming.encode(Data(count: 64 << 10)))
        // Nobody takes a frame yet: what the reader holds and the socket's buffers fill, then no byte more goes in.
        var sent = 0, idle = 0
        while idle < 50, sent < 64 << 20 {
            let at = sent % frame.count
            let n = frame[at...].withUnsafeBytes { write(ours, $0.baseAddress, $0.count) }
            if n > 0 { sent += n; idle = 0 } else { idle += 1; try await Task.sleep(for: .milliseconds(10)) }
        }
        #expect(sent < 4 << 20)
        shutdown(ours, SHUT_WR)
        var got = 0
        for await f in frames { got += f.count + 4 }
        #expect(got == sent / frame.count * frame.count)
    }

    @Test func outputNobodyTakesEndsTheSessionNotTheDaemon() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let fake = try FakeGuestService(socketPath: dir + "/guest.sock")
        defer { fake.stop() }
        let lines = ProjectRepoTests.Lines()
        let c = GuestChannel(socketPath: fake.path, retryInterval: .milliseconds(20), probeInterval: .milliseconds(100), log: { lines.add($0) })
        await c.start()
        defer { Task { await c.stop() } }
        await eventually { await c.isReady }
        let events = await c.events()
        let chunk = JSONValue.string(Data(count: 512 << 10).base64EncodedString())
        for _ in 0..<150 { fake.notify("exec.output", ["pid": 7, "stream": "stdout", "data": chunk]) }
        await eventually { lines.text.contains("faster than it is taken") }
        withExtendedLifetime(events) {}
    }

    @Test func requestsFailBeforeAndAfterTheSession() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let c = channel(dir + "/guest.sock")
        await #expect(throws: GuestServiceError.notConnected) { try await c.request("test.delay", ["ms": 0]) }
    }

    @Test func answersArriveByIdAndNotificationsInterleave() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let fake = try FakeGuestService(socketPath: dir + "/guest.sock")
        defer { fake.stop() }
        let c = channel(fake.path)
        await c.start()
        defer { Task { await c.stop() } }
        await eventually { await c.isReady }
        let events = await c.events()
        async let slow = c.request("test.delay", ["ms": 300, "value": "slow"])
        async let quick = c.request("test.delay", ["ms": 0, "value": "quick"])
        try await Task.sleep(for: .milliseconds(100))
        fake.notify("exec.output", ["pid": 7, "stream": "neither", "data": ""])  // dropped
        fake.notify("exec.output", ["pid": 7, "stream": "stdout", "data": .string(Data("hi".utf8).base64EncodedString())])
        fake.notify("exec.exit", ["pid": 7, "code": 3])
        #expect(try await quick["value"] == "quick")
        #expect(try await slow["value"] == "slow")
        var seen: [GuestEvent] = []
        for await e in events {
            seen.append(e)
            if seen.count == 2 { break }
        }
        #expect(seen == [.output(pid: 7, stream: "stdout", data: Data("hi".utf8)), .exit(pid: 7, code: 3)])
    }

    @Test(arguments: ["file.write", "sync.apply"])
    func slashHeavyBinaryChunksReachTheGuestIntact(method: String) async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let fake = try FakeGuestService(socketPath: dir + "/guest.sock")
        defer { fake.stop() }
        let c = channel(fake.path)
        await c.start()
        defer { Task { await c.stop() } }
        await eventually { await c.isReady }
        // A full binary chunk whose base64 consists almost entirely of slashes.
        let data = Data(repeating: 0xff, count: 512 * 1024)
        let path = "C:\\transfer\\payload.bin"
        let params: JSONValue
        if method == "file.write" {
            params = ["path": .string(path), "offset": 0, "data": .string(data.base64EncodedString()), "truncate": true, "mkdirs": true]
        } else {
            let op: JSONValue = [
                "op": "write", "path": "payload.bin", "offset": 0, "data": .string(data.base64EncodedString()),
                "end": true, "hash": .string(FakeGuestService.sha(data)),
            ]
            params = ["id": "transfer", "root": "C:\\transfer", "ops": .array([op]), "commit": true]
        }
        _ = try await c.request(method, params)
        #expect(fake.files[path] == data)
    }

    @Test func remoteErrorsTimeoutsAndOversizedRequestsAreReported() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let fake = try FakeGuestService(socketPath: dir + "/guest.sock")
        defer { fake.stop() }
        let c = channel(fake.path)
        await c.start()
        defer { Task { await c.stop() } }
        await eventually { await c.isReady }
        await #expect(throws: GuestServiceError.remote(code: 3, message: "denied")) { try await c.request("test.fail") }
        await #expect(throws: GuestServiceError.timeout("test.silent")) { try await c.request("test.silent", timeout: .milliseconds(100)) }
        let big = JSONValue.string(String(repeating: "x", count: 2 << 20))
        await #expect(throws: GuestServiceError.self) { try await c.request("test.delay", ["value": big]) }
        // Still usable afterwards.
        #expect(try await c.request("test.delay", ["ms": 0, "value": 1])["value"] == 1)
    }

    @Test func aFrameOverOneMiBDropsTheConnectionAndTheHostReconnects() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let fake = try FakeGuestService(socketPath: dir + "/guest.sock")
        defer { fake.stop() }
        let c = channel(fake.path)
        await c.start()
        defer { Task { await c.stop() } }
        await eventually { await c.isReady }
        let before = fake.accepted
        fake.rawWrite(Data([0x00, 0x10, 0x00, 0x01]))  // claims 1 MiB + 1 bytes
        await eventually { fake.accepted > before }
        await eventually { await c.isReady }
    }

    @Test(.timeLimit(.minutes(1))) func aReconnectIsANewSession() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let fake = try FakeGuestService(socketPath: dir + "/guest.sock")
        defer { fake.stop() }
        let c = channel(fake.path)
        await c.start()
        defer { Task { await c.stop() } }
        await eventually { await c.isReady }
        let events = await c.events()
        fake.bootId = "boot-2"
        fake.dropConnection()
        var session: GuestInfo?
        // A probe answered on the old connection may still announce boot-1 first.
        for await e in events { if case .session(let i) = e, i.bootId == "boot-2" { session = i; break } }
        #expect(session?.bootId == "boot-2")
        #expect(fake.requests("guest.info").count >= 2)
    }

    @Test func aNewerProtocolIsRefused() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let fake = try FakeGuestService(socketPath: dir + "/guest.sock")
        fake.protocolVersion = 2
        defer { fake.stop() }
        let c = channel(fake.path)
        await c.start()
        defer { Task { await c.stop() } }
        await eventually { await c.problem != nil }
        #expect(await c.isReady == false)
    }
}

/// A transport like VZ's vsock: connecting fails until the Guest Service listens.
private final class RefusingConnector: @unchecked Sendable {
    private let lock = NSLock()
    private var _attempts = 0
    private var _listening = false
    let path: String
    init(path: String) { self.path = path }
    var attempts: Int { lock.withLock { _attempts } }
    var listening: Bool { get { lock.withLock { _listening } } set { lock.withLock { _listening = newValue } } }
    func connect() async throws -> Int32 {
        let up = lock.withLock { _attempts += 1; return _listening }
        guard up else { throw GuestServiceError.notConnected }
        return try await Blocking.run { [path] in try UnixSocket.connect(path: path) }
    }
}

@Suite struct GuestChannelConnectorTests {
    /// A session whose socket no longer takes writes is over, though no EOF may ever come to say so (macOS can lose the
    /// wakeup of a reader blocked on a socket the peer shut down): the channel ends it and connects again rather than
    /// staying "ready" with every request failing.
    @Test(.timeLimit(.minutes(1))) func aSessionThatCannotBeWrittenToEndsAndTheChannelReconnects() async throws {
        let guest = SilentOnEOFGuest()
        defer { guest.close() }
        let c = GuestChannel(retryInterval: .milliseconds(20), probeInterval: .milliseconds(100)) { guest.connect() }
        await c.start()
        defer { Task { await c.stop() } }
        await eventually { await c.isReady }
        // Writes fail from now on, and the guest end stays open, so the reader never sees EOF.
        shutdown(guest.hostEnds[0], SHUT_WR)
        await #expect(throws: GuestServiceError.notConnected) { try await c.request("guest.info", timeout: .seconds(30)) }
        await eventually("the channel never connected again") { guest.hostEnds.count >= 2 }
        await eventually { await c.isReady }
    }

    @Test func aRefusedConnectBacksOffAndTheChannelConnectsOnceTheGuestServiceListens() async throws {
        let dir = try shortTempDir()
        defer { try? FileManager.default.removeItem(atPath: dir) }
        let fake = try FakeGuestService(socketPath: dir + "/guest.sock")
        defer { fake.stop() }
        let connector = RefusingConnector(path: fake.path)
        let c = GuestChannel(retryInterval: .milliseconds(20), maxRetryInterval: .milliseconds(160), probeInterval: .milliseconds(100)) {
            try await connector.connect()
        }
        await c.start()
        defer { Task { await c.stop() } }
        // A loaded host only slows the retries, so wait for the first few rather than counting them after a fixed sleep.
        await eventually("the channel never retried") { connector.attempts >= 3 }
        try await Task.sleep(for: .milliseconds(700))
        // Without backoff that would be about 45 attempts; doubling to 160 ms gives under 10.
        #expect(connector.attempts <= 10)
        #expect(await c.isReady == false)
        connector.listening = true
        await eventually { await c.isReady }
        #expect(await c.info?.bootId == "boot-1")

        // A dropped connection reconnects at the base interval, as a new session.
        let events = await c.events()
        fake.bootId = "boot-2"
        fake.dropConnection()
        var session: GuestInfo?
        // A probe answered on the old connection may still announce boot-1 first.
        for await e in events { if case .session(let i) = e, i.bootId == "boot-2" { session = i; break } }
        #expect(session?.bootId == "boot-2")
    }
}

/// A Guest Service on socket pairs that answers every request with its info, and on EOF stops reading but keeps its
/// end open, as a guest does whose host end was shut down for writing only.
private final class SilentOnEOFGuest: @unchecked Sendable {
    private let lock = NSLock()
    private var host: [Int32] = [], guest: [Int32] = []
    var hostEnds: [Int32] { lock.withLock { host } }

    func connect() -> Int32 {
        var pair: [Int32] = [0, 0]
        socketpair(AF_UNIX, SOCK_STREAM, 0, &pair)
        var one: Int32 = 1
        setsockopt(pair[0], SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
        lock.withLock { host.append(pair[0]); guest.append(pair[1]) }
        Thread.detachNewThread { [fd = pair[1]] in Self.answer(fd) }
        return pair[0]
    }

    /// Closes the guest ends; the channel owns and closes the host ends.
    func close() { lock.withLock { for fd in guest { Foundation.close(fd) } } }

    private static func answer(_ fd: Int32) {
        let info: JSONValue = ["protocolVersion": 1, "version": "0.0-fake", "os": "linux", "arch": "arm64", "hostname": "FAKE", "user": .null, "bootId": "boot-1"]
        func readExactly(_ n: Int) -> [UInt8]? {
            var out = [UInt8](repeating: 0, count: n), got = 0
            while got < n {
                let r = out.withUnsafeMutableBytes { UnixSocket.readWhenReadable(fd, UnsafeMutableRawBufferPointer(rebasing: $0[got..<n])) }
                if r <= 0 { return nil }
                got += r
            }
            return out
        }
        while let header = readExactly(4), let body = readExactly(header.reduce(0) { Int($0) << 8 | Int($1) }) {
            guard let request = try? JSONDecoder().decode(JSONValue.self, from: Data(body)), let id = request["id"] else { continue }
            let reply: JSONValue = ["jsonrpc": "2.0", "id": id, "result": info]
            guard let data = try? JSONEncoder().encode(reply), UnixSocket.write(fd: fd, GuestFraming.encode(data)) else { return }
        }
    }
}
