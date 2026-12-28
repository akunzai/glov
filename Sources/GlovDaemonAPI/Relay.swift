import Foundation
import GlovCore

/// Both ends of `glov --remote` where the remote glovd's socket cannot simply be forwarded: `glov relay`, which the
/// remote host runs over SSH (`serve`), and what its client (`RelayConnection`) shares with it. `docs/remote.md`
/// describes the messages; the examples in `windows/internal/relay/testdata/messages.json` are tests of both editions.
public enum Relay {
    /// Changes when an older glov would misread the other end. The hello's marker and its `protocol` and `version`
    /// fields stay as they are.
    public static let protocolVersion = 1
    /// Begins the hello line. A login shell's profile may print before it.
    static let marker = "glov-relay: "
    /// The client's first message, a notification.
    static let openMethod = "relay.open"

    /// The longest line of the relay's: a picture of 48 MiB in Base64.
    static let maxLine = 64 << 20
    /// The longest line of the client's.
    static let maxRequest = 1 << 20
    /// The most that may come before the hello, and the longest hello.
    static let maxNoise = 64 << 10
    /// The longest side of a screen, and of its picture.
    public static let maxSide = 8192

    /// What a relay passes on.
    static let methods: Set<String> = [
        Method.vmList, Method.vmStatus, Method.screenshot, Method.screenFit,
        Method.click, Method.move, Method.drag, Method.type, Method.key, Method.scroll,
    ]

    struct Open: Codable, Equatable {
        var `protocol`: Int
        /// Another glov root on the host than its user's, for a Mac.
        var home: String?
    }

    /// What a relay says of itself and its host first.
    public struct Hello: Codable, Sendable, Equatable {
        public var `protocol`: Int
        public var version: String
        /// "macos" or "windows".
        public var os: String?
        /// Names the running glovd. The relay ends with that.
        public var instanceID: String?
        /// Why the relay cannot serve; it ends after saying so.
        public var error: RPCError?
    }

    /// The hello in `line`, which noise without a newline may precede.
    static func parseHello(_ line: Data) -> Hello? {
        var rest = line[...]
        while let found = rest.range(of: Data(marker.utf8)) {
            rest = rest[found.upperBound...]
            if let hello = try? JSONDecoder().decode(Hello.self, from: Data(rest)), hello.protocol > 0 { return hello }
        }
        return nil
    }

    static func line(_ message: some Encodable, prefix: String = "") throws -> Data {
        try Data(prefix.utf8) + JSONEncoder().encode(message) + Data("\n".utf8)
    }

    /// Makes text of a remote host safe to print on a terminal: without control characters, escape sequences or changes
    /// of direction, its lines joined by `separator`.
    public static func clean(_ text: String, separator: String = "; ") -> String { cleanLines(text).joined(separator: separator) }

    /// Whether a shell, in any language, says in `text` that it does not find `name`: PowerShell and cmd quote it. A quote of
    /// another code page is U+FFFD.
    static func names(_ name: String, asNotFoundIn text: String) -> Bool {
        let quote = "['\"‘’“”„«»\u{fffd}]"
        return text.range(of: "\(quote)\(name)\(quote)|\(name): (command )?not found|command not found: \(name)", options: .regularExpression) != nil
    }

    static func cleanLines(_ text: String) -> [String] {
        printable(text).split(separator: "\n").compactMap { line in
            let line = line.replacingOccurrences(of: "\t", with: " ").trimmingCharacters(in: .whitespaces)
            // ssh frames a warning in @.
            return line.allSatisfy { $0 == "@" } ? nil : line
        }
    }

    /// `text` without what a terminal would act on but line ends and tabs.
    private static func printable(_ text: String) -> String {
        let plain = text.replacingOccurrences(
            of: "\u{1b}(\\[[0-?]*[ -/]*[@-~]|\\][^\u{07}\u{1b}]*(\u{07}|\u{1b}\\\\)?)", with: "", options: .regularExpression)
        var kept = String.UnicodeScalarView()
        for c in plain.unicodeScalars where c == "\n" || c == "\t" || c.properties.generalCategory != .control && !c.properties.isBidiControl { kept.append(c) }
        return String(kept)
    }

    /// `value`, the result of `method`, with every string in it safe to print, unless it holds what a guest's program or
    /// file does.
    static func clean(_ value: JSONValue, of method: String) -> JSONValue {
        method == Method.screenshot || method.hasPrefix("exec.") || method.hasPrefix("file.") ? value : clean(value)
    }

    private static func clean(_ value: JSONValue) -> JSONValue {
        switch value {
        case .string(let s): .string(printable(s))
        case .array(let a): .array(a.map(clean))
        case .object(let o): .object(o.mapValues(clean))
        default: value
        }
    }

    /// Whether `data` is a PNG of a size a screen can have, told from its header before anything decodes it.
    public static func isPicture(_ data: Data) -> Bool { pictureSize(data) != nil }

    /// The size in that header; nil for anything but such a PNG.
    public static func pictureSize(_ data: Data) -> (width: Int, height: Int)? {
        let head = [UInt8](data.prefix(24))
        guard head.count == 24, head.starts(with: [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]), head[12..<16].elementsEqual("IHDR".utf8) else { return nil }
        func side(_ at: Int) -> Int { head[at..<(at + 4)].reduce(0) { $0 << 8 | Int($1) } }
        let (width, height) = (side(16), side(20))
        return (1...maxSide).contains(width) && (1...maxSide).contains(height) ? (width, height) : nil
    }

    struct LineTooLong: Error, CustomStringConvertible {
        let limit: Int
        var description: String { "a line over the size limit of \(limit) bytes" }
    }

    /// Reads lines from a descriptor, blocking.
    struct LineReader {
        let fd: Int32
        /// How long to wait for more of a line.
        var timeout: Duration?
        private var buffer: [UInt8] = []

        init(fd: Int32, timeout: Duration? = nil) { self.fd = fd; self.timeout = timeout }

        /// The next line, without its end, or nil once the stream ended.
        @available(*, noasync, message: "blocks on the stream; run it on a thread of its own")
        mutating func next(limit: Int) throws -> Data? {
            var searched = 0
            var chunk = [UInt8](repeating: 0, count: 65536)
            while true {
                let end = buffer.withUnsafeBufferPointer { b -> Int? in
                    guard b.count > searched else { return nil }
                    return memchr(b.baseAddress! + searched, 10, b.count - searched).map { b.baseAddress!.distance(to: $0.assumingMemoryBound(to: UInt8.self)) }
                }
                guard (end ?? buffer.count) <= limit else { throw LineTooLong(limit: limit) }
                if let end {
                    defer { buffer.removeFirst(end + 1) }
                    return Data(buffer[..<end])
                }
                searched = buffer.count
                let n = chunk.withUnsafeMutableBytes { UnixSocket.readWhenReadable(fd, $0, timeout: timeout) }
                if n < 0 && errno == EINTR { continue }
                guard n > 0 else { return nil }
                buffer.append(contentsOf: chunk[..<n])
            }
        }
    }

    // MARK: glov relay

    public struct ServeError: Error, CustomStringConvertible {
        public let description: String
    }

    /// `glov relay` on a Mac: answers the client on `input` and `output` from the glovd of the root the client names, or
    /// else of `home`, until `input` or glovd ends. It starts none, and does not wait for answers under way: the caller
    /// has to exit then. glovd's answers are as `docs/remote.md` has them, so they pass unchanged.
    @available(*, noasync, message: "blocks on its streams; run it on a thread of its own")
    public static func serve(input: Int32, output: Int32, version: String, home: GlovHome) throws {
        var requests = LineReader(fd: input)
        guard let first = try requests.next(limit: maxNoise) else { return }
        guard let request = try? JSONDecoder().decode(RPCRequest.self, from: first), request.method == openMethod,
            let open = try? request.params?.decode(Open.self)
        else { throw ServeError(description: "glov relay is for glov --remote, which begins with \(openMethod)") }
        var hello = Hello(protocol: protocolVersion, version: version, os: "macos")
        func say(_ hello: Hello) throws { _ = UnixSocket.write(fd: output, try line(hello, prefix: marker)) }
        guard open.protocol == protocolVersion else { return try say(hello) }  // the client tells its user
        let glovd: Int32
        var answers: LineReader
        do {
            (glovd, answers, hello.instanceID) = try connect(open.home.map { GlovHome(path: $0) } ?? home)
        } catch {
            hello.error = error as? RPCError ?? RPCError(code: RPCError.failed, message: "\(error)")
            return try say(hello)
        }
        try say(hello)

        // The first of the two threads to end ends the relay.
        final class Ending: @unchecked Sendable {
            private let lock = NSLock(), done = DispatchSemaphore(value: 0)
            private var error: (any Error)?
            private var ended = false
            func end(_ error: (any Error)?) {
                lock.withLock { if !ended { ended = true; self.error = error } }
                done.signal()
            }
            func wait() throws { done.wait(); if let error = lock.withLock({ error }) { throw error } }
        }
        let ending = Ending(), out = NSLock(), reader = requests, daemonReader = answers
        @Sendable func answer(_ line: Data) -> Bool { out.withLock { UnixSocket.write(fd: output, line) } }
        Thread.detachNewThread {
            var answers = daemonReader
            do {
                while let line = try answers.next(limit: maxLine) {
                    guard answer(line + Data("\n".utf8)) else { return ending.end(nil) }
                }
                ending.end(ServeError(description: "glovd ended"))
            } catch { ending.end(ServeError(description: "glovd sent \(error)")) }
        }
        // Of its own, so that a glovd that takes nothing does not keep the relay from seeing its input end.
        let writer = DispatchQueue(label: "org.glov.relay-requests"), room = DispatchSemaphore(value: 64)
        Thread.detachNewThread {
            var requests = reader
            do {
                while let line = try requests.next(limit: maxRequest) {
                    let request = try? JSONDecoder().decode(RPCRequest.self, from: line)
                    if let request, request.jsonrpc == "2.0", let id = request.id, id != .null {
                        if methods.contains(request.method) {
                            guard room.wait(timeout: .now()) == .success else { return ending.end(ServeError(description: "glovd takes no requests")) }
                            writer.async {
                                if UnixSocket.write(fd: glovd, line + Data("\n".utf8)) { room.signal() } else { ending.end(ServeError(description: "glovd ended")) }
                            }
                        } else {
                            let refusal = RPCError(code: RPCError.methodNotFound, message: "glov relay does not pass on \(request.method)")
                            guard answer(try self.line(RPCResponse(id: id, error: refusal))) else { break }
                        }
                    } else {
                        guard answer(try self.line(RPCResponse(id: .null, error: RPCError(code: RPCError.invalidRequest, message: "invalid request")))) else { break }
                    }
                }
                ending.end(nil)
            } catch { ending.end(error) }
        }
        try ending.wait()
    }

    /// Connects to the glovd of `home` and asks which it is, on the connection the relay goes on to use.
    private static func connect(_ home: GlovHome) throws -> (Int32, LineReader, String) {
        let fd: Int32
        do { fd = try UnixSocket.connect(path: home.socketPath) } catch QMPError.connectFailed(_, let e) where e == ENOENT || e == ECONNREFUSED {
            throw RPCError(code: RPCError.notRunning, message: "there is none in \(home.path); start it there with glov host install")
        }
        // A glovd that hangs must not leave relays behind.
        var reader = LineReader(fd: fd, timeout: .seconds(10))
        guard UnixSocket.write(fd: fd, try line(RPCRequest(id: 0, method: Method.daemonInfo))), let line = try reader.next(limit: maxRequest),
            let info = try? JSONDecoder().decode(RPCResponse.self, from: line).result?.decode(Results.DaemonInfo.self),
            info.protocolVersion == DaemonProtocol.version
        else {
            close(fd)
            throw RPCError(code: RPCError.failed, message: "its glovd does not answer, or is not of the same release as its glov: run glov host install there")
        }
        reader.timeout = nil
        return (fd, reader, info.instanceID)
    }
}
