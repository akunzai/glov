import Foundation
import GlovCore
import Testing

@testable import GlovDaemonAPI

/// Messages the Windows edition's tests read too.
private struct Examples: Decodable {
    struct Open: Decodable { var home: String; var line: JSONValue }
    struct Hello: Decodable {
        var line: String, `protocol`: Int, version: String, os: String, instanceID: String
        var error: Int?
    }
    struct Request: Decodable { var method: String; var params: JSONValue? }
    struct Clean: Decodable { var text: String; var want: String }
    var open: [Open], hello: [Hello], notHello: [String], requests: [Request], refused: [String]
    var results: [String: JSONValue], errors: [String: Int], clean: [Clean]

    static func read() throws -> Examples {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        return try JSONDecoder().decode(Examples.self, from: Data(contentsOf: root.appendingPathComponent("windows/internal/relay/testdata/messages.json")))
    }
}

@Suite struct RelayMessageTests {
    @Test func clientsSayWhatTheExamplesDo() throws {
        let e = try Examples.read()
        for open in e.open {
            let request = RPCRequest(method: Relay.openMethod, params: try JSONValue(encoding: Relay.Open(protocol: 1, home: open.home.isEmpty ? nil : open.home)))
            #expect(try JSONDecoder().decode(JSONValue.self, from: Relay.line(request)) == open.line)
        }
        for hello in e.hello {
            let got = try #require(Relay.parseHello(Data(hello.line.utf8)), "\(hello.line)")
            #expect(got.protocol == hello.protocol && got.version == hello.version && (got.os ?? "") == hello.os)
            #expect((got.instanceID ?? "") == hello.instanceID && got.error?.code == hello.error)
        }
        for line in e.notHello { #expect(Relay.parseHello(Data(line.utf8)) == nil, "\(line)") }
        for c in e.clean { #expect(Relay.clean(c.text) == c.want) }
        #expect(Set(e.requests.map(\.method)) == Relay.methods)
        #expect(e.errors == [
            "failed": RPCError.failed, "noUser": RPCError.noUser, "staleInput": RPCError.staleInput, "notRunning": RPCError.notRunning,
            "methodNotFound": RPCError.methodNotFound, "invalidParams": RPCError.invalidParams,
        ])
    }

    @Test func theViewersInputNamesThePictureItWasMadeOn() throws {
        let seen = Params.Seen(width: 1280, height: 800, connectionID: "7/0")
        let made: [String: JSONValue] = try [
            Method.vmStatus: JSONValue(encoding: Params.VM(vm: "win")),
            Method.screenFit: JSONValue(encoding: Params.ScreenFit(vm: "win", width: 1280, height: 800)),
            Method.click: JSONValue(encoding: Params.Click(vm: "win", x: 10, y: 20, button: "left", count: 2, seen: seen)),
            Method.move: JSONValue(encoding: Params.Move(vm: "win", x: 10, y: 20, seen: seen)),
            Method.drag: JSONValue(encoding: Params.Drag(vm: "win", fromX: 1, fromY: 2, toX: 3, toY: 4, button: "right", seen: seen)),
            Method.scroll: JSONValue(encoding: Params.Scroll(vm: "win", x: 10, y: 20, dx: 1, dy: -3, seen: seen)),
            Method.type: JSONValue(encoding: Params.TypeText(vm: "win", text: "a\n\"b\"", seen: seen)),
            Method.key: JSONValue(encoding: Params.Key(vm: "win", key: "ctrl+alt+delete", seen: seen)),
        ]
        for request in try Examples.read().requests {
            if let params = made[request.method] { #expect(params == request.params, "\(request.method)") }
        }
        // A Mac's glovd names no picture, and hears nothing new.
        #expect(try JSONValue(encoding: Params.Key(vm: "a", key: "b")) == ["vm": "a", "key": "b"])
        #expect(try JSONValue(encoding: Params.Move(vm: "a", x: 1, y: 2)) == ["vm": "a", "x": 1, "y": 2])
    }

    @Test func resultsOfAWindowsPCAreRead() throws {
        let results = try Examples.read().results
        let vms = try #require(results[Method.vmList]).decode(Results.List.self).vms
        #expect(vms.map(\.name) == ["win", "dev"] && vms.map(\.os) == ["windows", nil] && vms[0].agent?.state == "ready")
        let vm = try #require(results[Method.vmStatus]).decode(Results.VMInfo.self)
        #expect(vm.screenFits == true && vm.agent?.update?.state == "update-available" && vm.agent?.user == "glov")
        let shot = try #require(results[Method.screenshot]).decode(Results.Screenshot.self)
        #expect(shot.connectionID == "7/0" && shot.frameWidth == 1280)
    }

    @Test func onlyAPNGOfAScreensSizeIsAPicture() {
        func png(_ width: [UInt8], _ height: [UInt8]) -> Data {
            Data([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13] + Array("IHDR".utf8) + width + height + [8, 6])
        }
        #expect(Relay.isPicture(png([0, 0, 32, 0], [0, 0, 0, 1])))
        #expect(!Relay.isPicture(png([0, 0, 32, 1], [0, 0, 0, 1])))
        #expect(!Relay.isPicture(png([0, 0, 0, 1], [0, 0, 0, 0])))
        #expect(!Relay.isPicture(png([0x80, 0, 0, 1], [0, 0, 0, 1])))
        #expect(!Relay.isPicture(Data("II*\0".utf8)) && !Relay.isPicture(Data()))
    }
}

/// `glov relay` as ssh runs it, on a daemon that answers with the examples.
@Suite struct RelayCommandTests {
    @Test(.timeLimit(.minutes(1)))
    func answersAsTheExamplesDoAndEndsWithItsInput() async throws {
        let e = try Examples.read()
        let peer = try ExamplePeer(e.results)
        defer { peer.stop() }
        let relay = try RelayProcess(home: peer.home)
        try await relay.send(e.open[0].line)
        let hello = try await relay.hello()
        #expect(hello.protocol == 1 && hello.os == "macos" && hello.instanceID == "peer" && hello.error == nil && !hello.version.isEmpty)
        for request in e.requests {
            let response = try await relay.ask(request.method, request.params)
            // The peer answers input with its parameters.
            #expect(response.id == 5 && response.result == e.results[request.method] ?? request.params, "\(request.method)")
        }
        for method in e.refused { #expect(try await relay.ask(method, nil).error?.code == RPCError.methodNotFound) }
        #expect(await relay.finish() == 0)
    }

    @Test(.timeLimit(.minutes(1)))
    func saysWhyItCannotServe() async throws {
        let empty = GlovHome(path: try shortTempDir()), other = try ExamplePeer([:], version: 99), good = try ExamplePeer([:])
        defer { other.stop(); good.stop(); try? FileManager.default.removeItem(atPath: empty.path) }
        for (home, open, code) in [
            (empty, #"{"protocol":1}"#, RPCError.notRunning), (other.home, #"{"protocol":1}"#, RPCError.failed),
            (empty, #"{"protocol":1,"home":"\#(good.home.path)"}"#, nil), (good.home, #"{"protocol":7}"#, nil),
        ] as [(GlovHome, String, Int?)] {
            let relay = try RelayProcess(home: home)
            try await relay.send(RPCRequestLine(open))
            let hello = try await relay.hello()
            #expect(hello.error?.code == code && hello.protocol == 1, "\(open)")
            #expect(await relay.finish() == 0)
        }
        let relay = try RelayProcess(home: good.home)
        try await relay.send(["jsonrpc": "2.0", "id": 1, "method": "vm.list"])
        #expect(await relay.next() == nil)
        #expect(await relay.finish() == 1)
    }

    /// One that stopped takes no more requests than fit in its socket.
    @Test(.timeLimit(.minutes(1)))
    func endsWithItsInputWhenItsDaemonTakesNothing() async throws {
        for closes in [true, false] {
            let peer = try ExamplePeer([:], stalls: true)
            defer { peer.stop() }
            let relay = try RelayProcess(home: peer.home)
            try await relay.send(RPCRequestLine(#"{"protocol":1}"#))
            _ = await relay.next()
            let text = JSONValue.string(String(repeating: "x", count: 512 << 10))
            for i in 0..<(closes ? 8 : 80) { try? await relay.send(["jsonrpc": "2.0", "id": .int(i), "method": "input.type", "params": text]) }
            let status = closes ? await relay.finish() : await relay.exitStatus()
            #expect(status == (closes ? 0 : 1))
        }
    }

    @Test(.timeLimit(.minutes(1)))
    func endsWithItsDaemon() async throws {
        let peer = try ExamplePeer([:])
        defer { peer.stop() }
        let relay = try RelayProcess(home: peer.home)
        try await relay.send(RPCRequestLine(#"{"protocol":1}"#))
        _ = await relay.next()
        try await relay.send(["jsonrpc": "2.0", "id": 1, "method": "input.key", "params": "hang up"])
        #expect(await relay.next() == nil)
        #expect(await relay.exitStatus() == 1)
    }

    private func RPCRequestLine(_ params: String) throws -> JSONValue {
        ["jsonrpc": "2.0", "method": "relay.open", "params": try JSONDecoder().decode(JSONValue.self, from: Data(params.utf8))]
    }
}

/// `--remote` of a host that is not a Mac, or whose relay fails, with a stand-in for ssh.
@Suite struct RelayClientTests {
    @Test(.timeLimit(.minutes(1)))
    func failuresAreToldApart() async throws {
        let ssh = SSHStandIn()
        defer { ssh.remove() }
        for (what, relay, reason, text) in [
            ("sign-in", "die(255, 'user@pc: Permission denied (publickey).\\r\\n')", .sshFailed, "Permission denied (publickey). (ran "),
            ("host key", "die(255, '@@@@\\r\\n@ WARNING @\\r\\n@@@@\\r\\nHost key verification failed.\\r\\n')", .sshFailed, "Host key verification failed."),
            ("zsh", "die(127, 'zsh:1: command not found: glov\\n')", .noGlov, "no glov on the PATH"),
            ("PowerShell", "die(1, 'profile noise\\n\\x1b[31;1mglov: \\x1b[31;1m無法將 \\'glov\\' 字詞辨識為 Cmdlet\\x1b[0m\\n')", .noGlov, "install it there: glov: 無法將 'glov'"),
            ("cmd", "die(1, '\\'glov\\' is not recognized as an internal or external command,\\r\\n')", .noGlov, "no glov on the PATH"),
            ("old Mac", "die(64, 'Error: Unexpected argument \\'relay\\'\\n  See \\'glov --help\\' for more.\\n')", .tooOld, "too old"),
            ("old PC", "die(1, 'profile noise\\nglov: unknown command \"relay\"\\nsee glov help\\n')", .tooOld, "too old"),
            ("odd", "die(3, 'something else\\n')", .unexplained, "status 3: something else"),
            ("noise", "\nwhile True: say('noise ' * 100)", .unexplained, "64 KiB"),
            ("empty lines", "\nwhile True: say('')", .unexplained, "64 KiB"),
            ("silent", "sys.stdin.read()", .unexplained, "within 2"),
            ("newer", "say('glov-relay: {\"protocol\":2,\"version\":\"9.0.0\"}')", .incompatible, "protocol 2, this glov 1"),
            ("stopped", "say('glov-relay: {\"protocol\":1,\"version\":\"1\",\"error\":{\"code\":-32010,\"message\":\"sign in\\\\u001b[2J there\"}}')", .notRunning, "glovd is not running on other-pc: sign in there"),
        ] as [(String, String, RelayError.Reason, String)] {
            let remote = RemoteDaemon(host: "other-pc", sshExecutable: try ssh.make(relay), timeout: what == "silent" ? .seconds(2) : .seconds(20))
            do {
                _ = try await remote.call(Method.vmList, nil)
                Issue.record("\(what) must fail")
            } catch let error as RelayError {
                #expect(error.reason == reason && error.description.contains(text) && error.description.contains("other-pc"), "\(what): \(error)")
                #expect(!error.description.unicodeScalars.contains { $0.properties.generalCategory == .control }, "\(what)")
            }
        }
        let missing = RemoteDaemon(host: "other-pc", sshExecutable: "/nonexistent/ssh")
        await #expect { _ = try await missing.call(Method.vmList, nil) } throws: { "\($0)".contains("other-pc") }
    }

    @Test(.timeLimit(.minutes(1)))
    func aRealRelayServesAHostThatIsNotAMac() async throws {
        let f = try await GuestServiceFixture(agent: false)
        defer { f.server.stop(); try? FileManager.default.removeItem(atPath: f.home.path) }
        let ssh = SSHStandIn()
        defer { ssh.remove() }
        let run = "sys.stdout.write('Welcome'); sys.stdout.flush(); os.environ['GLOV_HOME'] = '\(f.home.path)'; os.execv('\(try builtBinary("glov"))', ['glov', 'relay'])"
        let remote = RemoteDaemon(host: "other-pc", sshExecutable: try ssh.make(run))
        let first = try await remote.call(Method.vmList, nil)
        #expect(try first.result.decode(Results.List.self).vms.map(\.name) == ["win11"])
        let second = try await remote.call(Method.vmStatus, ["vm": "win11"], expectedConnectionID: first.connectionID)
        #expect(second.connectionID == first.connectionID)
        await #expect(throws: RPCError.self) { _ = try await remote.call(Method.vmStatus, ["vm": "nope"]) }
        // What a relay does not have is refused before one is run for it.
        do {
            _ = try await remote.call(Method.vmStop, ["vm": "win11"])
            Issue.record("vm.stop must be refused")
        } catch let error as RelayError { #expect(error.reason == .unsupported && error.description.contains("other-pc is not a Mac")) }
        #expect(try ssh.commands().count { $0 == "glov relay" } == 1)
        let unused = try ssh.make(run)
        let fresh = RemoteDaemon(host: "other-pc", sshExecutable: unused)
        await #expect(throws: RelayError.self) { _ = try await fresh.call(Method.execStart, ["vm": "win11"]) }
        let mcp = RemoteDaemon(host: "other-pc", sshExecutable: unused, relays: false)
        await #expect(throws: RelayError.self) { _ = try await mcp.call(Method.vmList, nil) }
        #expect(try ssh.commands().contains("glov relay") == false)
    }

    /// Git Bash answers the question for the home as a Mac does, but forwards to no socket.
    @Test(.timeLimit(.minutes(1)))
    func aHostThatOnlyLooksLikeAMacGetsARelay() async throws {
        let ssh = SSHStandIn()
        defer { ssh.remove() }
        for home in [nil, "/Users/x/glov"] {
            let remote = RemoteDaemon(host: "other-pc", home: home, sshExecutable: try ssh.make(answering, posix: true, uname: "MINGW64_NT-10.0"))
            #expect(try await remote.call(Method.vmList, nil).result == ["vms": .array([])])
            #expect(try ssh.commands().suffix(2) == ["identify", "glov relay"])
        }
    }

    @Test(.timeLimit(.minutes(1)))
    func aMacWithoutItsDaemonGetsNoRelay() async throws {
        let ssh = SSHStandIn()
        defer { ssh.remove() }
        // Its profile prints before both answers, without a line end.
        let noisy = RemoteDaemon(host: "other-mac", sshExecutable: try ssh.make(answering, posix: true, uname: "noise Darwin", home: "noise "))
        await #expect { _ = try await noisy.call(Method.execStart, nil) } throws: { "\($0)".contains("--remote-home") }
        #expect(try ssh.commands().contains("glov relay") == false)
        let path = try ssh.make(answering, posix: true, uname: "Darwin")
        let remote = RemoteDaemon(host: "other-mac", sshExecutable: path)
        for _ in 0..<2 {
            do {
                _ = try await remote.call(Method.vmList, nil)
                Issue.record("there is no daemon")
            } catch RemoteDaemonError.connection(let reason) { #expect(reason.contains("other-mac")) }
        }
        let commands = try ssh.commands()
        #expect(!commands.contains("glov relay") && commands.count { $0 == "identify" } == 1)
    }

    /// A login file, or ssh, that fails once says nothing about the host.
    @Test(.timeLimit(.minutes(1)))
    func aFailureDoesNotMakeAMacAnotherHost() async throws {
        let f = try await GuestServiceFixture(agent: false)
        defer { f.server.stop(); try? FileManager.default.removeItem(atPath: f.home.path) }
        let ssh = SSHStandIn()
        defer { ssh.remove() }
        // On the first contact a failure of the host's shell has it asked what it is, which fails the same way.
        for (failure, count) in [("die(1, 'login file failed')", 2), ("os.kill(os.getpid(), 9)", 1), ("say('x' * 70000); time.sleep(20)", 1)] {
            let path = try ssh.makeMac(f.home.path, failing: failure, first: 1, count: count)
            let remote = RemoteDaemon(host: "other-mac", sshExecutable: path)
            await #expect(throws: RemoteDaemonError.self, "\(failure)") { _ = try await remote.call(Method.vmList, nil) }
            #expect(try await remote.call(Method.vmList, nil).connectionID != nil)
            #expect(try !ssh.commands().contains("glov relay"))
            // Known by now, it loses its connection, and the next one fails.
            let known = RemoteDaemon(host: "other-mac", sshExecutable: try ssh.makeMac(f.home.path, failing: failure, first: 3, count: 1))
            _ = try await known.call(Method.vmList, nil)
            try ssh.dropTunnel()
            for _ in 0..<2 { await #expect(throws: RemoteDaemonError.self, "\(failure)") { _ = try await known.call(Method.vmList, nil) } }
            #expect(try await known.call(Method.vmList, nil).connectionID != nil)
            #expect(try !ssh.commands().contains { ["glov relay", "identify"].contains($0) })
        }
    }

    /// A glovd that hangs after the hello must not do later what was asked of it.
    @Test(.timeLimit(.minutes(1)))
    func anAnswerIsNotAwaitedForever() async throws {
        let ssh = SSHStandIn()
        defer { ssh.remove() }
        let remote = RemoteDaemon(host: "other-pc", sshExecutable: try ssh.make(answering + "\nsys.stdin.read()"), answerTimeout: .seconds(2))
        let first = try await remote.call(Method.vmList, nil).connectionID
        do {
            _ = try await remote.call(Method.key, ["vm": "a", "key": "b"], expectedConnectionID: first)
            Issue.record("nothing answered")
        } catch let error as RelayError {
            #expect(error.reason == .lost && error.description.contains("no answer within 2") && error.description.contains("may have taken effect"))
        }
        #expect(try await remote.call(Method.vmList, nil).connectionID != first)
    }

    @Test(.timeLimit(.minutes(1)))
    func whatIsNoAnswerEndsTheConnection() async throws {
        let ssh = SSHStandIn()
        defer { ssh.remove() }
        let remote = RemoteDaemon(host: "other-pc", sshExecutable: try ssh.make(answering + """

        sys.stdin.readline()
        say('{"jsonrpc":"2.0","id":"junk"}'); sys.stdin.read()
        """))
        _ = try await remote.call(Method.vmList, nil)
        await #expect { _ = try await remote.call(Method.vmList, nil) } throws: { "\($0)".contains("something else than an answer") }
    }

    @Test(.timeLimit(.minutes(1)))
    func answersComeInAnyOrder() async throws {
        let ssh = SSHStandIn()
        defer { ssh.remove() }
        // Holds the picture back until the input was answered.
        let remote = RemoteDaemon(host: "other-pc", sshExecutable: try ssh.make(answering + """

        picture = json.loads(sys.stdin.readline())
        key = json.loads(sys.stdin.readline())
        if picture['method'] != 'screen.screenshot': picture, key = key, picture
        reply(key, key['params']); reply(picture, picture['params'])
        sys.stdin.read()
        """))
        #expect(try await remote.call(Method.vmList, nil).result == ["vms": .array([])])
        async let picture = remote.call(Method.screenshot, ["vm": "a"], relayed: ["aside": true])
        async let key = remote.call(Method.key, ["vm": "a", "key": "b"])
        #expect(try await key.result == ["vm": "a", "key": "b"])
        #expect(try await picture.result == ["vm": "a", "aside": true])
    }

    @Test(.timeLimit(.minutes(1)))
    func aLostConnectionIsReplacedButNotForItsInput() async throws {
        let ssh = SSHStandIn()
        defer { ssh.remove() }
        let remote = RemoteDaemon(host: "other-pc", sshExecutable: try ssh.make("say('profile', sys.stderr)\n" + answering + """

        line = sys.stdin.readline()
        if line: die(255, 'client_loop: send disconnect: Connection reset\\r\\n')
        """))
        let first = try await remote.call(Method.vmList, nil).connectionID
        do {
            _ = try await remote.call(Method.type, ["vm": "a", "text": "b"], expectedConnectionID: first)
            Issue.record("the connection was lost")
        } catch let error as RelayError {
            #expect(error.reason == .lost && error.description.contains("other-pc") && error.description.contains("Connection reset"))
            #expect(error.description.contains("may have taken effect") && !error.description.contains("profile"))
        }
        let runs = try ssh.commands().count
        await #expect { _ = try await remote.call(Method.type, ["vm": "a", "text": "c"], expectedConnectionID: first) } throws: {
            if case RemoteDaemonError.staleInput = $0 { true } else { false }
        }
        #expect(try ssh.commands().count == runs, "stale input makes no connection")
        let second = try await remote.call(Method.vmList, nil).connectionID
        #expect(second != nil && second != first)
        await #expect { _ = try await remote.call(Method.type, ["vm": "a", "text": "c"], expectedConnectionID: first) } throws: {
            if case RemoteDaemonError.staleInput = $0 { true } else { false }
        }
    }

    @Test(.timeLimit(.minutes(1)))
    func linesAreBounded() async throws {
        let ssh = SSHStandIn()
        defer { ssh.remove() }
        let long = RemoteDaemon(host: "other-pc", sshExecutable: try ssh.make(answering + """

        sys.stdin.readline()
        for _ in range(65): sys.stdout.write('x' * (1 << 20))
        sys.stdout.flush(); sys.stdin.read()
        """))
        _ = try await long.call(Method.vmList, nil)
        await #expect { _ = try await long.call(Method.vmList, nil) } throws: { "\($0)".contains("size limit") }
        let big = RemoteDaemon(host: "other-pc", sshExecutable: try ssh.make(answering + """

        reply(json.loads(sys.stdin.readline()), 'x' * (20 << 20))
        sys.stdin.read()
        """))
        _ = try await big.call(Method.vmList, nil)
        guard case .string(let picture) = try await big.call(Method.screenshot, nil).result else { Issue.record("no picture"); return }
        #expect(picture.utf8.count == 20 << 20)
    }

    /// Dropping the daemon ends ssh, whose stdin ends.
    @Test(.timeLimit(.minutes(1)))
    func sshEndsWithItsClient() async throws {
        let ssh = SSHStandIn()
        defer { ssh.remove() }
        do {
            let remote = RemoteDaemon(host: "other-pc", sshExecutable: try ssh.make(answering + "\nopen(os.path.dirname(__file__) + '/pid', 'w').write(str(os.getpid()))\nsys.stdin.read()"))
            _ = try await remote.call(Method.vmList, nil)
            for _ in 0..<100 where !FileManager.default.fileExists(atPath: ssh.directory + "/pid") { try await Task.sleep(for: .milliseconds(50)) }
        }
        let pid = try #require(Int32(String(contentsOfFile: ssh.directory + "/pid", encoding: .utf8)))
        for _ in 0..<100 where kill(pid, 0) == 0 { try await Task.sleep(for: .milliseconds(50)) }
        #expect(kill(pid, 0) != 0)
    }

    /// Python that says hello and answers one request, vm.list, as the relay of a PC without VMs.
    private var answering: String {
        """
        say('glov-relay: {"protocol":1,"version":"1","os":"windows","instanceID":"i"}')
        sys.stdin.readline()
        line = sys.stdin.readline()
        if line: reply(json.loads(line), {'vms': []})
        """
    }
}

/// Writes programs that stand in for ssh and for the host behind it.
private final class SSHStandIn {
    let directory = (try? shortTempDir()) ?? "/tmp"
    private var made = 0
    private var log: String { directory + "/log\(made)" }
    func remove() { try? FileManager.default.removeItem(atPath: directory) }

    /// A host where `glov relay` runs the Python `relay`. With `posix`, its shell knows what a Mac's does and `uname -s` prints
    /// `uname`, but no socket is forwarded; without, it is PowerShell.
    func make(_ relay: String, posix: Bool = false, uname: String = "", home: String = "") throws -> String {
        made += 1
        let path = directory + "/ssh\(made)"
        let source = """
        #!/usr/bin/env python3
        import json, os, socket, sys, time
        def say(text, to=sys.stdout): to.write(text + '\\n'); to.flush()
        def die(status, text): sys.stderr.write(text); sys.stderr.flush(); os._exit(status)
        def reply(request, result): say(json.dumps({'jsonrpc': '2.0', 'id': request['id'], 'result': result}))
        command = sys.argv[-1]
        open('\(log)', 'a').write(command + '\\n')
        def relay():
        \(relay.split(separator: "\n", omittingEmptySubsequences: false).map { "    " + $0 }.joined(separator: "\n"))
        if command == 'glov relay': relay()
        elif command.startswith('echo glov-os/'):
            say('glov-os/%OS%/' + ('Windows_NT' if 'MINGW' in '\(uname)' else '') + '/:OS'); say('\(uname)')
        elif not \(posix ? "True" : "False"): die(1, '\\'printf\\' is not recognized as an internal or external command,\\r\\n')
        elif '-L' in sys.argv:
            server = socket.socket(socket.AF_UNIX)
            server.bind(sys.argv[sys.argv.index('-L') + 1].split(':', 1)[0])
            server.listen()
            while True: server.accept()[0].close()
        else: say('\(home)/c/Users/x/Library/Application Support/glov')
        """
        try source.write(toFile: path, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: path)
        return path
    }

    /// A Mac whose glovd is that of the root `home`, over a tunnel, but for its ssh's runs from `first` on, `count` of them,
    /// which do `failing` instead.
    func makeMac(_ home: String, failing: String, first: Int, count: Int) throws -> String {
        made += 1
        let path = directory + "/ssh\(made)"
        try """
        #!/usr/bin/env python3
        import os, signal, sys, time
        def say(text): sys.stdout.write(text + '\\n'); sys.stdout.flush()
        def die(status, text): sys.stderr.write(text); sys.stderr.flush(); os._exit(status)
        command = sys.argv[-1]
        open('\(log)', 'a').write(command + '\\n')
        run = len(open('\(log)').readlines())
        if \(first) <= run < \(first + count): \(failing)
        elif command.startswith('echo glov-os/'): say('glov-os/%OS%//:OS'); say('Darwin')
        elif '-L' in sys.argv:
            os.symlink('\(home)/glovd.sock', sys.argv[sys.argv.index('-L') + 1].split(':', 1)[0])
            open('\(directory)/tunnel', 'w').write(str(os.getpid()))
            sys.stdin.read()
        else: say('/Users/x/Library/Application Support/glov')
        """.write(toFile: path, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: path)
        return path
    }

    /// Kills the latest tunnel, which its owner notices by the time of its next call.
    func dropTunnel() throws {
        let pid = try #require(Int32(String(contentsOfFile: directory + "/tunnel", encoding: .utf8)))
        kill(pid, SIGKILL)
        usleep(300_000)
    }

    /// The remote commands the latest one was run with.
    func commands() throws -> [String] {
        try String(contentsOfFile: log, encoding: .utf8).split(separator: "\n").map { $0.hasPrefix("echo glov-os/") ? "identify" : String($0) }
    }
}

/// A daemon that answers with `results`, or else with the request's parameters, and hangs up on "hang up".
private final class ExamplePeer {
    let home: GlovHome
    private let listener: UnixSocket.Listener
    /// With `stalls` it reads nothing after its first answer.
    init(_ results: [String: JSONValue], version: Int = DaemonProtocol.version, stalls: Bool = false) throws {
        home = GlovHome(path: try shortTempDir())
        listener = UnixSocket.Listener(fd: try UnixSocket.listen(path: home.socketPath))
        listener.start { fd in
            if stalls {
                Thread.detachNewThread {
                    var reader = Relay.LineReader(fd: fd)
                    guard (try? reader.next(limit: 1000)) != nil else { return }
                    let info: JSONValue = ["protocolVersion": .int(version), "instanceID": "peer"]
                    if let data = try? Relay.line(RPCResponse(id: 0, result: info)) { _ = UnixSocket.write(fd: fd, data) }
                }
                return
            }
            let handle = UnixSocket.Handle(fd: fd)
            Task {
                for await line in UnixSocket.lines(fd: fd, onEnd: { handle.close() }) {
                    guard let request = try? JSONDecoder().decode(RPCRequest.self, from: line), request.params != "hang up" else { handle.shutdown(); break }
                    let result = request.method == Method.daemonInfo ? ["protocolVersion": .int(version), "instanceID": "peer"] : results[request.method] ?? request.params ?? .null
                    guard let data = try? Relay.line(RPCResponse(id: request.id ?? .null, result: result)) else { break }
                    _ = await handle.send(data)
                }
            }
        }
    }
    func stop() { listener.stop(); try? FileManager.default.removeItem(atPath: home.path) }
}

/// `glov relay` as a child process.
private final class RelayProcess {
    private let process = Process(), stdin = Pipe(), stdout = Pipe()
    private var lines: AsyncStream<Data>.Iterator
    private let (exited, exit) = AsyncStream<Void>.makeStream()

    init(home: GlovHome) throws {
        process.executableURL = URL(fileURLWithPath: try builtBinary("glov"))
        process.arguments = ["relay"]
        process.environment = ProcessInfo.processInfo.environment.merging(["GLOV_HOME": home.path]) { $1 }
        process.standardInput = stdin; process.standardOutput = stdout; process.standardError = FileHandle.nullDevice
        process.terminationHandler = { [exit] _ in exit.yield(); exit.finish() }
        try process.run()
        lines = UnixSocket.lines(fd: stdout.fileHandleForReading.fileDescriptor).makeAsyncIterator()
    }

    func send(_ message: JSONValue) async throws {
        let data = try Relay.line(message), input = stdin.writerToChild
        try await Blocking.run { try input.write(contentsOf: data) }
    }
    func next() async -> Data? { await lines.next() }
    func hello() async throws -> Relay.Hello {
        let next = await next()
        let line = try #require(next)
        return try #require(Relay.parseHello(line))
    }
    func ask(_ method: String, _ params: JSONValue?) async throws -> RPCResponse {
        try await send(try JSONValue(encoding: RPCRequest(id: 5, method: method, params: params)))
        let next = await next()
        return try JSONDecoder().decode(RPCResponse.self, from: try #require(next))
    }
    /// Ends its input.
    func finish() async -> Int32 { try? stdin.writerToChild.close(); return await exitStatus() }
    func exitStatus() async -> Int32 { for await _ in exited {}; return process.terminationStatus }
}
