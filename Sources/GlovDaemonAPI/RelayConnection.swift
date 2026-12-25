import Foundation
import GlovCore

/// Why there is no connection to a remote glovd through `glov relay`.
public struct RelayError: Error, Equatable, CustomStringConvertible {
    public enum Reason: Sendable {
        /// ssh or what it ran ended, for a reason the text only quotes.
        case unexplained
        case noSSH
        /// ssh did not connect, trust the host or sign in.
        case sshFailed
        case noGlov, tooOld, incompatible, notRunning
        /// The relay could not serve, for a reason of its own.
        case refused
        /// The connection ended after it was made.
        case lost
        /// `--remote` does not have this operation for a host that is not a Mac.
        case unsupported
    }
    public let reason: Reason
    public let description: String
}

/// A connection to the glovd of a remote host through the `glov relay` ssh runs there. Calls may overlap. Dropping it
/// ends ssh, and with that the relay.
final class RelayConnection: Sendable {
    let host: String
    let hello: Relay.Hello
    /// Another for each connection and each glovd.
    let connectionID: String
    private let ssh: SSHProcess
    private let calls: Calls

    var isAlive: Bool { calls.ending == nil }

    private init(host: String, hello: Relay.Hello, ssh: SSHProcess, calls: Calls) {
        self.host = host; self.hello = hello; self.ssh = ssh; self.calls = calls
        connectionID = UUID().uuidString + ":" + (hello.instanceID ?? "")
    }

    deinit { ssh.stop() }

    /// Runs `glov relay` on `host` and waits for its hello, at most `timeout`.
    static func open(host: String, home: String?, executable: String, options: [String], timeout: Duration, answerTimeout: Duration) async throws -> RelayConnection {
        try await Blocking.run {
            func fail(_ reason: RelayError.Reason, _ text: String) -> RelayError { RelayError(reason: reason, description: text) }
            let ssh: SSHProcess
            do {
                // No forwarding of the user's configuration is of use to a relay, and none opens a port here.
                ssh = try SSHProcess(executable: executable, arguments: ["-a", "-x", "-o", "ClearAllForwardings=yes"] + options + ["--", host, "glov relay"])
            } catch { throw fail(.noSSH, "cannot connect to \(host): \(executable) does not run: \(error)") }
            var connected = false
            defer { if !connected { ssh.stop() } }
            let overdue = ssh.stop(after: timeout)
            defer { overdue.cancel() }

            // If this fails, reading does too, and ssh says why.
            _ = UnixSocket.write(fd: ssh.input, try Relay.line(RPCRequest(method: Relay.openMethod, params: JSONValue(encoding: Relay.Open(protocol: Relay.protocolVersion, home: home)))))
            var reader = Relay.LineReader(fd: ssh.output)
            var found: Relay.Hello?
            var left = Relay.maxNoise
            do {
                while found == nil, let line = try reader.next(limit: left) {
                    found = Relay.parseHello(line)
                    left -= line.count + 1
                    if found == nil, left <= 0 { throw Relay.LineTooLong(limit: Relay.maxNoise) }
                }
            } catch {
                throw fail(.unexplained, "\(host) printed over \(Relay.maxNoise >> 10) KiB before glov relay answered: quiet its shell's profile")
            }
            guard let hello = found else {
                if overdue.fired { throw fail(.unexplained, "no answer from glov relay on \(host) within \(timeout.formatted(.units(allowed: [.seconds])))") }
                let status = ssh.waitForExit(), said = Relay.cleanLines(ssh.errorOutput)
                throw explain(status: status, lines: said, host: host, executable: executable)
            }
            if hello.protocol != Relay.protocolVersion {
                throw fail(.incompatible, "glov \(Relay.clean(hello.version)) on \(host) speaks relay protocol \(hello.protocol), this glov \(Relay.protocolVersion): install the same release on both")
            }
            if let error = hello.error {
                let message = Relay.clean(error.message)
                throw error.code == RPCError.notRunning ? fail(.notRunning, "glovd is not running on \(host): \(message)") : fail(.refused, "\(host): \(message)")
            }
            guard overdue.cancel() else { throw fail(.unexplained, "no answer from glov relay on \(host) in time") }
            connected = true
            let calls = Calls(timeout: answerTimeout)
            calls.read(reader, from: ssh)
            return RelayConnection(host: host, hello: hello, ssh: ssh, calls: calls)
        }
    }

    /// Tells why no hello came.
    static func explain(status: Int32?, lines: [String], host: String, executable: String) -> RelayError {
        let said = lines.joined(separator: "; ")
        let quoted = said.isEmpty ? "" : ": " + said
        guard let status else {
            return RelayError(reason: .unexplained, description: "\(host) closed the connection before glov relay answered\(quoted)")
        }
        if status == 255 {
            return RelayError(reason: .sshFailed, description: "ssh could not connect or sign in to \(host)\(quoted) (ran \(executable))")
        }
        if said.contains("unknown command \"relay\"") || said.contains("Unexpected argument 'relay'") {
            return RelayError(reason: .tooOld, description: "the glov on \(host) is too old for this connection: it has no glov relay; upgrade it there")
        }
        if status == 127 || Relay.names("glov", asNotFoundIn: said) {
            // Without the noise of its profile.
            let line = lines.first { Relay.names("glov", asNotFoundIn: $0) } ?? lines.first
            return RelayError(reason: .noGlov, description: "no glov on the PATH that \(host) gives an SSH command: install it there" + (line.map { ": " + $0 } ?? ""))
        }
        return RelayError(reason: .unexplained, description: "glov relay on \(host) did not answer: ssh ended with status \(status)\(quoted)")
    }

    /// Calls a method of the remote glovd's. A refusal of its is an `RPCError`.
    func call(_ method: String, _ params: JSONValue?) async throws -> JSONValue {
        let ssh = ssh
        do {
            let result = try await calls.call(method, params, ssh)
            return Relay.clean(result, of: method)
        } catch let error as RPCError {
            throw RPCError(code: error.code, message: Relay.clean(error.message))
        } catch let ending as Calls.Ended {
            guard ending.sent else { throw RelayError(reason: .lost, description: "the connection to \(host) ended: \(ending.why); \(method) was not sent") }
            let query = [Method.vmList, Method.vmStatus, Method.screenshot].contains(method)
            throw RelayError(reason: .lost, description: "lost the connection to \(host) during \(method): \(ending.why)" + (query ? "" : "; it may have taken effect"))
        }
    }
}

/// The calls under way on a relay, answered in any order.
private final class Calls: @unchecked Sendable {  // guarded by `lock`
    struct Ended: Error { let why: String, sent: Bool }

    private let lock = NSLock()
    private var waiting: [Int: CheckedContinuation<JSONValue, any Error>] = [:]
    private var last = 0
    private var end: String?
    private let writer = DispatchQueue(label: "org.glov.relay-writer")
    private let timeout: Duration
    private var overdue: String?

    init(timeout: Duration) { self.timeout = timeout }

    /// Why the connection ended, or nil while it is up.
    var ending: String? { lock.withLock { end } }

    func call(_ method: String, _ params: JSONValue?, _ ssh: SSHProcess) async throws -> JSONValue {
        let id = lock.withLock { last += 1; return last }
        let line = try Relay.line(RPCRequest(id: .int(id), method: method, params: params))
        return try await withCheckedThrowingContinuation { c in
            let ended = lock.withLock { () -> String? in
                if end == nil { waiting[id] = c }
                return end
            }
            if let ended { return c.resume(throwing: Ended(why: ended, sent: false)) }
            // If writing fails the reader ends too, and says why.
            writer.async { _ = UnixSocket.write(fd: ssh.input, line) }
            DispatchQueue.global().asyncAfter(deadline: .now() + .milliseconds(Int(timeout / .milliseconds(1)))) { [weak self, weak ssh] in
                if let self, let ssh { giveUp(id, ssh) }
            }
        }
    }

    /// Ends the connection if the call `id` still waits, so that what waits in it is not done later.
    private func giveUp(_ id: Int, _ ssh: SSHProcess) {
        let late = lock.withLock {
            guard waiting[id] != nil else { return false }
            overdue = "no answer within \(timeout.formatted(.units(allowed: [.seconds])))"
            return true
        }
        if late { ssh.stop() }
    }

    /// Answers calls from `reader` on a thread of its own until ssh's output ends.
    func read(_ reader: Relay.LineReader, from ssh: SSHProcess) {
        Thread.detachNewThread { [self] in
            var reader = reader
            var why: String?
            do {
                while let line = try reader.next(limit: Relay.maxLine) {
                    guard let response = try? JSONDecoder().decode(RPCResponse.self, from: line), case .int(let id) = response.id else {
                        why = "glov relay sent something else than an answer"
                        break
                    }
                    guard let c = lock.withLock({ waiting.removeValue(forKey: id) }) else { continue }
                    if let error = response.error { c.resume(throwing: error) } else { c.resume(returning: response.result ?? .null) }
                }
            } catch { why = "glov relay sent \(error)" }
            if why != nil { ssh.stop() }
            let status = ssh.waitForExit()
            // Just now, and the last line: before it may be what the remote shell's profile printed.
            let said = ssh.lastError.duration(to: .now) < .seconds(5) ? Relay.cleanLines(ssh.errorOutput).last.map { ": " + $0 } ?? "" : ""
            let reason = why ?? lock.withLock { overdue } ?? (status.map { "ssh ended with status \($0)" } ?? "it closed the connection") + said
            let left = lock.withLock { end = reason; defer { waiting = [:] }; return waiting }
            for c in left.values { c.resume(throwing: Ended(why: reason, sent: true)) }
        }
    }
}

/// A running ssh with pipes. It ends when its stdin does, so also when this process is killed.
private final class SSHProcess: @unchecked Sendable {  // `process` is started in init; `errors` is guarded by `lock`
    private let process = Process()
    private let stdin = Pipe(), stdout = Pipe(), stderr = Pipe()
    private let exited = DispatchGroup(), drained = DispatchGroup()
    private let lock = NSLock()
    private var errors: [UInt8] = []
    private var errorsAt = ContinuousClock.now
    var input: Int32 { stdin.fileHandleForWriting.fileDescriptor }
    var output: Int32 { stdout.fileHandleForReading.fileDescriptor }

    init(executable: String, arguments: [String]) throws {
        process.executableURL = URL(fileURLWithPath: executable)
        process.arguments = arguments
        process.standardInput = stdin; process.standardOutput = stdout; process.standardError = stderr
        // A write after ssh ended then fails instead of killing glov.
        _ = fcntl(stdin.fileHandleForWriting.fileDescriptor, F_SETNOSIGPIPE, 1)
        exited.enter()
        // Not waitUntilExit, which can miss the exit while other processes start.
        process.terminationHandler = { [exited] _ in exited.leave() }
        do { try process.run() } catch { exited.leave(); throw error }
        drained.enter()
        Thread.detachNewThread { [self] in
            var chunk = [UInt8](repeating: 0, count: 4096)
            while true {
                let n = chunk.withUnsafeMutableBytes { UnixSocket.readWhenReadable(stderr.fileHandleForReading.fileDescriptor, $0) }
                if n < 0 && errno == EINTR { continue }
                guard n > 0 else { break }
                lock.withLock { errors = Array((errors + chunk[..<n]).suffix(4096)); errorsAt = .now }
            }
            drained.leave()
        }
    }

    /// The end of what ssh and what it ran printed as errors.
    var errorOutput: String { lock.withLock { String(decoding: errors, as: UTF8.self) } }

    /// When it last printed one.
    var lastError: ContinuousClock.Instant { lock.withLock { errorsAt } }

    func stop() { if process.isRunning { process.terminate() } }

    /// Gives ssh, whose output ended, time to exit; nil if it does not.
    func waitForExit() -> Int32? {
        guard exited.wait(timeout: .now() + 3) == .success else { return nil }
        _ = drained.wait(timeout: .now() + 1)  // a ProxyCommand may hold it open
        return process.terminationStatus
    }

    final class Overdue: @unchecked Sendable {
        private let lock = NSLock()
        private var cancelled = false, over = false
        var fired: Bool { lock.withLock { over } }
        /// Returns false if it was too late.
        @discardableResult func cancel() -> Bool { lock.withLock { cancelled = true; return !over } }
        func fire() -> Bool { lock.withLock { if !cancelled { over = true }; return over } }
    }

    /// Stops ssh after `timeout` unless that is cancelled first.
    func stop(after timeout: Duration) -> Overdue {
        let overdue = Overdue()
        DispatchQueue.global().asyncAfter(deadline: .now() + .milliseconds(Int(timeout / .milliseconds(1)))) { [weak self] in
            if overdue.fire() { self?.stop() }
        }
        return overdue
    }
}
