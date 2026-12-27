import Foundation
import GlovCore
import Testing

@testable import GlovDaemon
@testable import GlovDaemonAPI

/// The guest's end of a peer connection: frames written and read by hand, as a hostile guest may.
private final class PeerCaller: Sendable {
    let fd: Int32
    init(_ relay: PeerRelay, from vm: String) throws {
        var pair: [Int32] = [0, 0]
        guard socketpair(AF_UNIX, SOCK_STREAM, 0, &pair) == 0 else { throw POSIXError(.EIO) }
        fd = pair[0]
        var one: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
        relay.accept(from: vm)(pair[1])
    }
    /// Ends the connection; the descriptor itself is closed with the object, after its last read.
    func leave() { shutdown(fd, SHUT_RDWR) }
    deinit { close(fd) }

    func raw(_ data: Data) async { _ = await Blocking.run { [fd] in UnixSocket.write(fd: fd, data) } }

    func send(_ method: String, _ params: JSONValue) async throws {
        let body = try JSONEncoder().encode(JSONValue.object(["jsonrpc": "2.0", "id": 1, "method": .string(method), "params": params]))
        var length = UInt32(body.count).bigEndian
        await raw(Data(bytes: &length, count: 4) + body)
    }

    /// The next message; nil when the connection ended.
    func next() async -> JSONValue? {
        await Blocking.run { [fd] in
            func exactly(_ n: Int) -> Data? {
                var out = [UInt8](repeating: 0, count: n), got = 0
                while got < n {
                    let r = out.withUnsafeMutableBytes {
                        UnixSocket.readWhenReadable(fd, UnsafeMutableRawBufferPointer(rebasing: $0[got...]), timeout: .seconds(20))
                    }
                    guard r > 0 else { return nil }
                    got += r
                }
                return Data(out)
            }
            guard let header = exactly(4), let body = exactly(header.reduce(0) { $0 << 8 | Int($1) }) else { return nil }
            return try? JSONDecoder().decode(JSONValue.self, from: body)
        }
    }

    func call(_ method: String, _ params: JSONValue) async throws -> JSONValue {
        try await send(method, params)
        return try #require(await next())
    }

    func failure(_ method: String, _ params: JSONValue) async throws -> String {
        guard case .string(let message)? = try await call(method, params)["error"]?["message"] else { return "" }
        return message
    }
}

/// Isolated VMs "box" and "other", and the running Windows VM "win11" of `GuestServiceFixture`.
private struct PeerFixture {
    let f: GuestServiceFixture
    var relay: PeerRelay { f.dispatcher.peers }
    static let root = #"C:\glov-peer\box\app"#
    static let app: JSONValue = ["vm": "win11", "project": "app"]

    init(allowed: Bool = true, running: Bool = true, agentControl: Bool = true) async throws {
        f = try await GuestServiceFixture(agentControl: agentControl, running: running)
        for name in ["box", "other"] {
            try f.home.create(VMConfig(name: name, directory: f.home.directory(of: name), engine: .vz, firmwareCode: "", tpm: false, isolated: true, egress: .init()))
        }
        if allowed { _ = try await peers(Method.peerAllow) }
        f.fake.dirs.insert(Self.root)
    }

    @discardableResult
    func peers(_ method: String, vm: String = "box", peer: String = "win11") async throws -> [Results.Peers.Grant] {
        try await f.client.call(method, Params.Peer(vm: vm, peer: peer), as: Results.Peers.self).grants
    }

    func caller(from vm: String = "box") throws -> PeerCaller { try PeerCaller(relay, from: vm) }

    /// The log's records, once there are `count`: each is written just after its connection ended.
    func log(_ count: Int, vm: String = "box") async throws -> [PeerRecord] {
        for _ in 0..<400 {
            let page = try await f.client.call(Method.peerLog, Params.PeerLogRead(vm: vm), as: Results.PeerLogPage.self)
            if page.records.count >= count { return page.records }
            try await Task.sleep(for: .milliseconds(25))
        }
        Issue.record("no \(count) records")
        return []
    }

    func exec(_ argv: [String], extra: [String: JSONValue] = [:]) -> JSONValue {
        .object(["vm": "win11", "project": "app", "argv": .array(argv.map { .string($0) })].merging(extra) { $1 })
    }
}

private func write(_ path: String, _ text: String) -> JSONValue {
    ["op": "write", "path": .string(path), "offset": 0, "data": .string(Data(text.utf8).base64EncodedString()), "end": true, "hash": .string(FakeGuestService.sha(Data(text.utf8)))]
}

@Suite struct PeerTests {
    // MARK: the grant

    @Test func anOwnerAllowsListsAndRemovesOnePair() async throws {
        let p = try await PeerFixture(allowed: false)
        defer { p.f.cleanup() }
        #expect(try await p.peers(Method.peerAllow, vm: "bo", peer: "win") == [.init(vm: "box", peer: "win11", state: "running")])
        try await p.peers(Method.peerAllow)
        #expect(try p.f.home.loadConfig("box").peers == [.init(vm: "win11", uuid: nil)])
        #expect(try p.f.home.loadConfig("other").peers == nil)
        #expect(try await p.peers(Method.peerRemove) == [])
        #expect(try p.f.home.loadConfig("box").peers == nil)
        #expect(await p.f.failure(Method.peerRemove, ["vm": "box", "peer": "win11"])?.message == "VM box has no grant for win11")
    }

    @Test func onlyAnIsolatedVMMayUseAndOnlyAWindowsVMMayBeUsed() async throws {
        let p = try await PeerFixture(allowed: false)
        defer { p.f.cleanup() }
        #expect(await p.f.failure(Method.peerAllow, ["vm": "win11", "peer": "win11"])?.message.contains("not an isolated Linux VM") == true)
        #expect(await p.f.failure(Method.peerAllow, ["vm": "box", "peer": "other"])?.message.contains("not a Windows VM") == true)
        #expect(await p.f.failure(Method.peerAllow, ["vm": "box", "peer": ""]) != nil)
    }

    @Test func aGrantEndsWithEitherVM() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        let outcome = try await VMDeletion.delete("win11", in: p.f.home, isRunning: { _ in false }, confirm: { _ in true })
        #expect(outcome == .deleted)
        #expect(try p.f.home.loadConfig("box").peers == nil)
    }

    @Test func aLaterVMOfTheSameNameIsNotAllowed() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        try p.f.home.update("win11") { $0.uuid = "another" }
        let c = try p.caller()
        #expect(try await c.failure("peer.sync", PeerFixture.app).contains("is not allowed to use VM win11"))
        #expect(try await p.f.client.call(Method.peerList, Params.Peer(), as: Results.Peers.self).grants == [.init(vm: "box", peer: "win11", state: "gone")])
        #expect(try await p.caller().call("peer.list", [:])["result"] == ["peers": []])
    }

    // MARK: refusals

    @Test func aVMWithoutAGrantIsToldWhatItsOwnerRuns() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        for method in ["peer.sync", "peer.copy", "peer.exec"] {
            let message = try await p.caller(from: "other").failure(method, p.exec(["whoami"]))
            #expect(message == "VM other is not allowed to use VM win11: its owner can allow it, on the host, with: glov peer allow other win11")
        }
        // The same words for a VM that does not exist: a guest learns nothing about the others.
        #expect(try await p.caller().failure("peer.sync", ["vm": "nope", "project": "app"])
            == "VM box is not allowed to use VM nope: its owner can allow it, on the host, with: glov peer allow box nope")
        #expect(try await p.caller(from: "other").call("peer.list", [:])["result"] == ["peers": []])
        #expect(p.f.fake.requests("exec.start").isEmpty && p.f.fake.requests("sync.manifest").isEmpty)
        #expect(try await p.log(3, vm: "other").allSatisfy { $0.problem?.contains("not allowed") == true })
    }

    @Test func aNameTheGuestSendsForItselfIsIgnored() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        let message = try await p.caller(from: "other").failure("peer.sync", ["vm": "win11", "project": "app", "from": "box", "caller": "box"])
        #expect(message.hasPrefix("VM other is not allowed"))
    }

    @Test func noDaemonMethodIsReachable() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        for method in [Method.vmList, Method.vmStart, Method.vmStop, Method.execRun, Method.snapshotRevert, Method.screenshot, Method.click, Method.peerAllow, Method.egressAllow, "sync.apply"] {
            let answer = try await p.caller().call(method, ["vm": "win11", "peer": "win11", "name": "x"])
            #expect(answer["error"]?["code"] == .int(RPCError.methodNotFound), "\(method)")
        }
        // Nor one operation's methods in another.
        let c = try p.caller()
        _ = try await c.call("peer.copy", PeerFixture.app)
        #expect(try await c.failure("sync.apply", ["ops": [], "commit": true]) == "not available in a copy")
        #expect(try await c.failure("exec.start", ["argv": ["cmd"]]) == "not available in a copy")
    }

    @Test func aVMThatDoesNotRunIsNotStarted() async throws {
        let p = try await PeerFixture(running: false)
        defer { p.f.cleanup() }
        #expect(try await p.caller().failure("peer.exec", p.exec(["x"]))
            == "VM win11 is not running: its owner can start it, on the host, with: glov vm start win11")
    }

    @Test func aVMClosedToAgentsStaysClosed() async throws {
        let p = try await PeerFixture(agentControl: false)
        defer { p.f.cleanup() }
        #expect(try await p.caller().failure("peer.exec", p.exec(["x"])).contains("agent control is disabled for VM win11"))
    }

    @Test func nothingLeavesTheProjectsFolder() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        for project in ["", "..", ".", ".git", "a/b", #"a\b"#, "a:b", "con", "NUL.x", "x.", String(repeating: "a", count: 65)] {
            for method in ["peer.sync", "peer.copy", "peer.exec"] {
                #expect(try await p.caller().failure(method, ["vm": "win11", "project": .string(project), "argv": ["x"]]).contains("project name"), "\(project)")
            }
        }
        let bad = ["..", "../x", "a/../../x", #"..\x"#, #"C:\x"#, "/x", "a//b", "a:stream", "./x", "../\u{301}x", "a/..\u{2f}\u{301}x"]
        let sync = try p.caller()
        _ = try await sync.call("peer.sync", PeerFixture.app)
        for path in bad {
            for op in ["write", "delete", "rmdir", "mkdir"] {
                #expect(try await sync.failure("sync.apply", ["ops": [["op": .string(op), "path": .string(path)]], "commit": false]).contains("must stay below"), "\(op) \(path)")
            }
            #expect(try await sync.failure("sync.manifest", ["subdir": .string(path)]).contains("must stay below"))
        }
        sync.leave()
        while await p.f.dispatcher.guestServiceForTesting("win11")?.busyWork.isEmpty == false { try await Task.sleep(for: .milliseconds(20)) }
        let copy = try p.caller()
        _ = try await copy.call("peer.copy", PeerFixture.app)
        for path in bad { #expect(try await copy.failure("sync.read", ["path": .string(path), "offset": 0]).contains("must stay below")) }
        for path in bad { #expect(try await p.caller().failure("peer.exec", p.exec(["x"], extra: ["cwd": .string(path)])).contains("must stay below")) }
        #expect(p.f.fake.requests("sync.read").isEmpty && p.f.fake.requests("exec.start").isEmpty)
        #expect(p.f.fake.requests("sync.apply").allSatisfy { $0["ops"] == [] })
    }

    /// Enough levels to overflow the stack of the thread that decodes them.
    private static let deep: Data = {
        let body = Data((#"{"method":"peer.list","id":"# + String(repeating: "[", count: 5000) + String(repeating: "]", count: 5000) + "}").utf8)
        var length = UInt32(body.count).bigEndian
        return Data(bytes: &length, count: 4) + body
    }()

    @Test func nestingIsLimitedOutsideStrings() {
        let brackets = String(repeating: "[", count: 99)
        #expect(JSONNesting.isTooDeep(Data(brackets.utf8)))
        #expect(!JSONNesting.isTooDeep(Data(#"["\"\\\"\#(brackets)",{"a":[1]}]"#.utf8)))
        for encoding in [String.Encoding.utf16, .utf16LittleEndian, .utf16BigEndian, .utf32, .utf32LittleEndian] {
            // U+2222 holds the byte of a quote, which would hide the brackets.
            #expect(JSONNesting.isTooDeep(("[\"\u{2222}\"," + brackets).data(using: encoding)!))
        }
        #expect(JSONNesting.isTooDeep(Data((#"["\\","# + brackets).utf8)))
    }

    @Test func brokenFramesEndTheConnection() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        for bytes in [Data([0xFF, 0xFF, 0xFF, 0xFF]), Data([0, 0, 0, 2]) + Data("{]".utf8), Data([0, 0, 0, 2]) + Data("[]".utf8), Self.deep] {
            let c = try p.caller()
            await c.raw(bytes)
            #expect(await c.next() == nil)
        }
    }

    @Test func connectionsAndCommandsAreLimited() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        p.f.fake.script = { _ in [.hold] }
        var held: [PeerCaller] = []
        for _ in 0..<PeerRelay.maxCommands {
            let c = try p.caller()
            #expect(try await c.call("peer.exec", p.exec(["x"]))["result"] != nil)
            held.append(c)
        }
        #expect(try await p.caller().failure("peer.exec", p.exec(["x"])).contains("already runs 8 commands"))
        for _ in 0..<PeerRelay.maxConnections { held.append(try p.caller()) }
        #expect(await held.last?.next() == nil, "one connection too many is closed at once")
        for c in held { c.leave() }
    }

    @Test func refusalsCannotPushTheRestOutOfTheLog() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        _ = try await p.caller().failure("peer.sync", ["vm": .string(String(repeating: "a", count: 256)), "project": "app"])
        for _ in 0..<PeerRelay.maxRefusals + 10 { _ = try await p.caller(from: "other").failure("peer.sync", PeerFixture.app) }
        let records = try await p.log(PeerRelay.maxRefusals, vm: "other")
        #expect(records.count == PeerRelay.maxRefusals && records.last?.problem?.hasSuffix("not logged for a minute") == true)
        #expect(!FileManager.default.fileExists(atPath: p.f.home.directory(of: "box") + "/peer.log"), "nor is a name no VM can have")
    }

    // MARK: sync and copy

    @Test func aSyncWritesBelowItsOwnFolderOnly() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        let c = try p.caller()
        #expect(try await c.call("peer.sync", PeerFixture.app)["result"] == ["path": .string(PeerFixture.root)])
        _ = try await c.call("sync.manifest", ["offset": 0, "root": #"C:\Windows"#, "id": "proj"])
        let manifest = try #require(p.f.fake.requests("sync.manifest").first)
        #expect(manifest["root"] == .string(PeerFixture.root) && manifest["id"] == "peer-3-box-app" && manifest["recorded"] == true)
        #expect(manifest["exclude"] == [["pattern": #"^(?:.*/)?\.git$"#, "negate": false, "dirOnly": false]])
        let applied = try await c.call("sync.apply", ["ops": [write("src/a.cs", "hello")], "commit": true, "root": #"C:\Windows"#])
        #expect(applied["result"] == ["failures": []])
        #expect(p.f.fake.files == [PeerFixture.root + #"\src\a.cs"#: Data("hello".utf8)])
        #expect(try await p.caller().failure("peer.sync", PeerFixture.app) == "a sync or copy of project app is already running on VM win11")
        // Another project's sync may run meanwhile.
        #expect(try await p.caller().call("peer.sync", ["vm": "win11", "project": "lib"])["result"] != nil)
        c.leave()
        let record = try #require(try await p.log(3).first { $0.project == "app" && $0.problem == nil })
        #expect(record.action == .sync && record.bytes == 5 && record.peer == "win11" && record.command == nil)
    }

    @Test func aSyncCutShortDropsHalfWrittenFilesAndSaysSo() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        let c = try p.caller()
        _ = try await c.call("peer.sync", PeerFixture.app)
        _ = try await c.call("sync.apply", ["ops": [["op": "write", "path": "a", "offset": 0, "data": "eA=="]], "commit": false])
        c.leave()
        #expect(try await p.log(1).first?.problem == "glov-peer ended before the sync was complete")
        #expect(p.f.fake.requests("sync.apply").last?["commit"] == true)
        #expect(try await p.caller().call("peer.sync", PeerFixture.app)["result"] != nil, "the project is free again")
    }

    /// Such base64 is all slashes: escaped, the chunk would not fit a frame.
    @Test func aFileOfOnesIsCopied() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        p.f.fake.files[PeerFixture.root + #"\d\rom"#] = Data(repeating: 0xFF, count: 600_000)
        let c = try p.caller()
        _ = try await c.call("peer.copy", PeerFixture.app)
        var got = 0
        for offset in [0, 512 << 10] {
            guard case .string(let d)? = try await c.call("sync.read", ["path": "d/rom", "offset": .int(offset)])["result"]?["data"] else { break }
            got += Data(base64Encoded: d)?.count ?? 0
        }
        #expect(got == 600_000)
        c.leave()
        #expect(try await p.log(1).first?.bytes == 600_000)
    }

    @Test func anEndedCommandKeepsNothingItStillWrites() throws {
        let path = try shortTempDir() + "/log"
        let job = try Job(id: "peer-x", pid: 1, logPath: path)
        job.append(Data("before".utf8))
        job.discard()
        job.append(Data(repeating: 1, count: 1000))
        #expect(job.total == 6 && job.ring.isEmpty)
        #expect(try Data(contentsOf: URL(fileURLWithPath: path)) == Data("before".utf8))
    }

    // MARK: exec

    @Test func aCommandRunsAsTheUserWithItsOutputAndExitCode() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        p.f.fake.script = { _ in [.out("stdout", "one\r\n"), .pause(0.2), .out("stderr", "two"), .exit(3)] }
        p.f.fake.dirs.insert(PeerFixture.root + #"\src\t"#)
        let c = try p.caller()
        #expect(try await c.call("peer.exec", p.exec(["dotnet", "test"], extra: ["cwd": "src/t", "as": "system", "env": ["A": "b"]]))["result"] == [:])
        var output = Data(), exit: JSONValue?
        while let m = await c.next() {
            if m["method"] == "exec.output", case .string(let d)? = m["params"]?["data"] { output += Data(base64Encoded: d)! } else { exit = m; break }
        }
        #expect(output == Data("one\r\ntwo".utf8))
        #expect(exit?["method"] == "exec.exit" && exit?["params"] == ["code": 3])
        let start = try #require(p.f.fake.requests("exec.start").first)
        #expect(start["as"] == "user" && start["cwd"] == .string(PeerFixture.root + #"\src\t"#) && start["env"] == nil)
        let record = try #require(try await p.log(1).first)
        #expect(record.command == "dotnet test" && record.code == 3 && record.bytes == 8 && record.problem == nil)
        #expect(try FileManager.default.contentsOfDirectory(atPath: p.f.config.jobsDirectory).isEmpty, "the output is not kept")
        #expect(try !String(contentsOfFile: p.f.home.directory(of: "box") + "/peer.log", encoding: .utf8).contains("two"))
    }

    @Test func aCommandEndsWithTheSessionItWasStartedIn() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        p.f.fake.script = { _ in [.hold] }
        let c = try p.caller()
        _ = try await c.call("peer.exec", p.exec(["sleep"]))
        let lease = try #require(p.f.fake.requests("exec.start").first?["lease"])
        #expect(p.f.fake.requests("guest.info").last?["lease"] == lease)
        p.f.fake.dropConnection()
        #expect(await c.next()?["params"]?["error"] == "lost the command: the VM or its Guest Service stopped")
        #expect(p.f.fake.requests("guest.info").last?["lease"] != lease, "which tells the guest to end it")
    }

    @Test func theOwnersOwnCommandHasNoLease() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        _ = try await p.f.dispatcher.guestServiceForTesting("win11")?.execStart(.init(vm: "win11", argv: ["x"]))
        #expect(p.f.fake.requests("exec.start").first?["lease"] == nil)
    }

    @Test func aStopWhileTheGuestServiceIsSilentReachesItOnceItAnswers() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        p.f.fake.script = { _ in [.hold] }
        let c = try p.caller()
        _ = try await c.call("peer.exec", p.exec(["sleep"]))
        let guest = try #require(await p.f.dispatcher.guestServiceForTesting("win11"))
        p.f.fake.answering = false
        await eventually("still ready") { await !guest.isReady }
        c.leave()
        _ = try await p.log(1)
        #expect(p.f.fake.requests("exec.kill").isEmpty)
        p.f.fake.answering = true
        await eventually("the command runs on") { p.f.fake.requests("exec.kill").count == 1 }
    }

    @Test func anOldGuestServiceIsNamedWhenACommandStarts() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        p.f.fake.supportsLeases = false
        guard case .string(let note)? = try await p.caller().call("peer.exec", p.exec(["x"]))["result"]?["note"] else { Issue.record("no note"); return }
        #expect(note.contains("glov vm guest update win11"))
    }

    @Test func aRelativeProgramIsTheProjectsOwn() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        for program in [#"bin\x.exe"#, "bin/x.exe", "dotnet", #"C:\x.exe"#, #"\x.exe"#] { _ = try await p.caller().call("peer.exec", p.exec([program, "a/b"])) }
        let started = p.f.fake.requests("exec.start").compactMap { $0["argv"] }
        let own: JSONValue = [.string(PeerFixture.root + #"\bin\x.exe"#), "a/b"]
        #expect(started.count == 5 && [own, ["dotnet", "a/b"], [#"C:\x.exe"#, "a/b"], [#"\x.exe"#, "a/b"]].allSatisfy(started.contains))
    }

    @Test func aCommandNeedsASyncAndASignedInUser() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        #expect(try await p.caller().failure("peer.exec", ["vm": "win11", "project": "new", "argv": ["x"]])
            == #"there is no folder C:\glov-peer\box\new on VM win11: run glov-peer sync win11 first"#)
        #expect(try await p.caller().failure("peer.exec", p.exec([])) == "give a command")
        p.f.fake.user = nil
        #expect(try await p.caller().call("peer.exec", p.exec(["x"]))["error"]?["code"] == .int(GuestErrorCode.noUser))
    }

    @Test func leavingStopsTheCommand() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        p.f.fake.script = { _ in [.hold] }
        let c = try p.caller()
        _ = try await c.call("peer.exec", p.exec(["sleep"]))
        c.leave()
        #expect(try await p.log(1).first?.problem == "stopped: glov-peer ended")
        #expect(p.f.fake.requests("exec.kill").count == 1)
    }

    @Test func removingTheGrantStopsWhatRunsAtOnce() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        p.f.fake.script = { _ in [.hold] }
        let command = try p.caller(), sync = try p.caller()
        _ = try await command.call("peer.exec", p.exec(["sleep"]))
        _ = try await sync.call("peer.sync", ["vm": "win11", "project": "lib"])
        try await p.peers(Method.peerRemove)
        #expect(p.f.fake.requests("exec.kill").count == 1, "stopped by the time remove answers")
        try? await sync.send("sync.apply", ["ops": [write("late", "x")], "commit": true])
        #expect(await sync.next() == nil)
        #expect(p.f.fake.files.isEmpty)
        #expect(try await p.log(2).allSatisfy { $0.problem == "stopped: the grant was removed" })
        #expect(try await p.caller().failure("peer.exec", p.exec(["x"])).contains("not allowed"))
    }

    @Test(arguments: [true, false]) func anEditOfVmJsonEndsWhatIsUnderWay(grant: Bool) async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        p.f.fake.script = { _ in [.hold] }
        let command = try p.caller(), sync = try p.caller()
        _ = try await command.call("peer.exec", p.exec(["sleep"]))
        _ = try await sync.call("peer.sync", ["vm": "win11", "project": "lib"])
        if grant { try p.f.home.update("box") { $0.peers = nil } } else { try p.f.home.update("win11") { $0.agentControl = false } }
        try await sync.send("sync.apply", ["ops": [write("late", "x")], "commit": true])
        #expect(await sync.next() == nil)
        #expect(p.f.fake.files.isEmpty)
        #expect(await command.next()?["params"]?["error"] == "stopped: VM box may no longer use VM win11")
        #expect(p.f.fake.requests("exec.kill").count == 1)
    }

    @Test func aGuestThatReadsNothingCannotHoldUpARemoval() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        let chunk = String(repeating: "x", count: 60_000)
        p.f.fake.script = { _ in (0..<60).map { _ in .out("stdout", chunk) } + [.hold] }
        let c = try p.caller()
        try await c.send("peer.exec", p.exec(["flood"]))
        while p.f.fake.requests("exec.start").isEmpty { try await Task.sleep(for: .milliseconds(20)) }
        try await Task.sleep(for: .milliseconds(300))
        try await p.peers(Method.peerRemove)
        #expect(p.f.fake.requests("exec.kill").count == 1)
    }

    @Test func aCommandThatWritesTooMuchIsStopped() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        await p.f.dispatcher.guestServiceForTesting("win11")?.setMaxPeerOutputForTesting(1 << 20)
        let chunk = String(repeating: "x", count: 60_000)
        p.f.fake.script = { _ in (0..<30).map { _ in .out("stdout", chunk) } + [.hold] }
        let c = try p.caller()
        _ = try await c.call("peer.exec", p.exec(["flood"]))
        var last: JSONValue?
        while let m = await c.next() { last = m }
        #expect(last?["params"]?["error"] == "stopped: the command wrote more than 1 MiB")
        #expect(!p.f.fake.requests("exec.kill").isEmpty)
    }

    @Test func aStoppedVMEndsTheCommand() async throws {
        let p = try await PeerFixture()
        defer { p.f.cleanup() }
        p.f.fake.script = { _ in [.hold] }
        let c = try p.caller()
        _ = try await c.call("peer.exec", p.exec(["sleep"]))
        await p.f.dispatcher.stopGuestServiceForTesting("win11")
        #expect(await c.next()?["params"]?["error"] == "lost the command: the VM or its Guest Service stopped")
    }

    @Test func aGuestCannotDriveTheOwnersTerminalThroughTheLog() {
        let r = PeerRecord(vm: "box", peer: "win", action: .exec, project: "app", command: ["echo", "\u{1b}[2J\n\u{202e}x", String(repeating: "y", count: 5000)], code: 0)
        #expect(r.summary.contains(#"$ echo \u{1b}[2J\u{a}\u{202e}x y"#) && r.command?.hasSuffix("y [cut: 5015 bytes in all]") == true)
        let long = PeerRecord(vm: "box", peer: "win", action: .exec, command: ["a" + String(repeating: "\u{301}", count: 100_000)])
        #expect(long.command.map { $0.utf8.count < PeerRecord.maxCommand + 100 } == true, "one character of any length")
    }
}
